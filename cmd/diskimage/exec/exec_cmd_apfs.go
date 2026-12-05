package exec

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/go-diskimages/diskimage"
	disk_dmg "github.com/go-diskimages/dmg"
	image_qcow2 "github.com/go-diskimages/qcow2"
	apfs "github.com/go-filesystems/apfs"
	hcobra "github.com/go-hamadryad/hamadryad/cobra"
	"github.com/spf13/cobra"
)

// ApfsSalvageOptions are the flags of `apfs salvage report|export`.
type ApfsSalvageOptions struct {
	Volume  string   // volume name or role, default "Data"
	XID     uint64   // checkpoint xid, honoured only when HaveXID
	HaveXID bool     // --xid was given
	Limit   int      // unreachable items printed in text mode (-1 = all)
	JSON    bool     // report: JSON on stdout, notes on stderr
	Path    string   // export: source path inside the volume
	To      string   // export: destination directory
	Exclude []string // export: patterns skipped, relative to Path
}

// apfsSalvageReport is the --json shape of `apfs salvage report`.
type apfsSalvageReport struct {
	Checkpoints []*apfs.SalvageCheckpoint `json:"checkpoints"`
	Scan        *apfs.ScanReport          `json:"scan"`
}

// noArgs refuses stray positional arguments with a plain message.
func noArgs(cmd *hcobra.Command, args []string) error {
	if len(args) > 0 {
		return fmt.Errorf("%s: unexpected argument %q", cmd.CommandPath(), args[0])
	}
	return nil
}

// newApfsCommand builds the `apfs salvage report|export` tree. The exec
// string is tokenised by the caller; this tree parses flags for real, so an
// unknown flag is an error and --help works.
func newApfsCommand(file string) *hcobra.Command {
	addCommon := func(c *hcobra.Command, o *ApfsSalvageOptions, xid *uint64) {
		c.Flags().StringVar(&o.Volume, "volume", "Data", "volume name or role")
		c.Flags().Uint64Var(xid, "xid", 0, "checkpoint xid (default: newest with an intact omap)")
	}
	finish := func(c *hcobra.Command, o *ApfsSalvageOptions, xid uint64) error {
		if file == "" {
			return fmt.Errorf("--file is required for '%s'", c.CommandPath())
		}
		if c.Flags().Changed("xid") {
			o.XID, o.HaveXID = xid, true
		}
		return nil
	}

	root := &hcobra.Command{
		Use:           "apfs",
		Short:         "APFS tools (salvage)",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          noArgs,
		RunE: func(*hcobra.Command, []string) error {
			return fmt.Errorf("apfs: missing subcommand (salvage report|export)")
		},
	}
	salvage := &hcobra.Command{
		Use:           "salvage",
		Short:         "Read a damaged APFS image strictly read-only",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          noArgs,
		RunE: func(*hcobra.Command, []string) error {
			return fmt.Errorf("usage: apfs salvage report|export [flags]")
		},
	}

	var ro ApfsSalvageOptions
	var rxid uint64
	report := &hcobra.Command{
		Use:           "report",
		Short:         "List checkpoints and scan a volume tolerantly",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          noArgs,
		RunE: func(c *hcobra.Command, _ []string) error {
			if err := finish(c, &ro, rxid); err != nil {
				return err
			}
			return ApfsSalvageReportOnImage(file, ro, c.OutOrStdout(), c.ErrOrStderr())
		},
	}
	addCommon(report, &ro, &rxid)
	report.Flags().BoolVar(&ro.JSON, "json", false, "JSON on stdout, notes on stderr")
	report.Flags().IntVar(&ro.Limit, "limit", 200, "unreachable items printed in text mode (-1 = all)")

	var eo ApfsSalvageOptions
	var exid uint64
	export := &hcobra.Command{
		Use:           "export",
		Short:         "Copy a path out of the image",
		SilenceUsage:  true,
		SilenceErrors: true,
		Args:          noArgs,
		RunE: func(c *hcobra.Command, _ []string) error {
			if err := finish(c, &eo, exid); err != nil {
				return err
			}
			return ApfsSalvageExportOnImage(file, eo, c.OutOrStdout())
		},
	}
	addCommon(export, &eo, &exid)
	export.Flags().StringVar(&eo.Path, "path", "", "source path inside the volume, e.g. /Users/name")
	export.Flags().StringVar(&eo.To, "to", "", "destination directory (must be new or empty, never under .git)")
	export.Flags().StringArrayVar(&eo.Exclude, "exclude", nil, "skip entries matching this pattern, relative to --path (path.Match; no slash = base name at any depth; repeatable; excluded directories are not read)")

	salvage.AddCommand(report, export)
	root.AddCommand(salvage)
	return root
}

// handleApfs runs `apfs salvage report|export [flags]` through a cobra tree
// bound to the parent command's streams. argv[0] is "apfs".
func handleApfs(cmd *cobra.Command, argv []string, file string) error {
	root := newApfsCommand(file)
	root.SetArgs(argv[1:])
	root.SetOut(cmd.OutOrStdout())
	root.SetErr(cmd.ErrOrStderr())
	return root.Execute()
}

// apfsSalvageOpen opens the image strictly for reading. A raw image is opened
// O_RDONLY; QCOW2 and uncompressed DMG go through diskimage.OpenBlockDevice,
// whose WriteAt is never called here, so nothing is ever written (a DMG
// rewrites its checksums on Close only after a WriteAt).
//
// The returned close function releases the image; the caller also closes the
// Salvage.
func apfsSalvageOpen(file string) (apfsSalvager, func() error, error) {
	if !image_qcow2.IsQCOW2File(file) && !disk_dmg.IsUDIF(file) {
		f, err := apfsOpenRaw(file)
		if err != nil {
			return nil, nil, fmt.Errorf("apfs salvage: %w", err)
		}
		fi, err := f.Stat()
		if err != nil {
			f.Close()
			return nil, nil, fmt.Errorf("apfs salvage: %w", err)
		}
		s, err := apfsOpenSalvage(f, fi.Size())
		if err != nil {
			f.Close()
			return nil, nil, err
		}
		return s, f.Close, nil
	}
	dev, err := apfsOpenDevice(file)
	if err != nil {
		return nil, nil, err
	}
	s, err := apfsOpenSalvage(dev, dev.Size())
	if err != nil {
		dev.Close()
		return nil, nil, err
	}
	return s, dev.Close, nil
}

// apfsSalvager is the part of *apfs.Salvage the commands use.
type apfsSalvager interface {
	Close() error
	Checkpoints() []*apfs.SalvageCheckpoint
	Checkpoint(xid uint64) *apfs.SalvageCheckpoint
	DefaultCheckpoint(volSel string) *apfs.SalvageCheckpoint
	Scan(cp *apfs.SalvageCheckpoint, vol *apfs.SalvageVolume) (*apfs.ScanReport, error)
	ExportWith(cp *apfs.SalvageCheckpoint, vol *apfs.SalvageVolume, srcPath, dest string, opts apfs.ExportOptions) (*apfs.ExportResult, error)
}

// apfsRawFile is a raw image opened for reading.
type apfsRawFile interface {
	io.ReaderAt
	Stat() (os.FileInfo, error)
	Close() error
}

// apfsDevice is a QCOW2 or DMG block device.
type apfsDevice interface {
	io.ReaderAt
	Size() int64
	Close() error
}

// Unexported seams, defaulted to the real calls; tests substitute failing
// fakes to reach the error paths.
var (
	apfsOpenRaw     = func(name string) (apfsRawFile, error) { return os.Open(name) }
	apfsOpenDevice  = func(name string) (apfsDevice, error) { return diskimage.OpenBlockDevice(name) }
	apfsOpenSalvage = func(r io.ReaderAt, size int64) (apfsSalvager, error) {
		s, err := apfs.OpenSalvageDevice(r, size)
		if err != nil {
			return nil, err
		}
		return s, nil
	}
	apfsWriteFile = os.WriteFile
)

// apfsPick selects the checkpoint and volume to walk. It is a variable so a
// test can hand report and export a volume that cannot be read.
var apfsPick = func(s apfsSalvager, o ApfsSalvageOptions) (*apfs.SalvageCheckpoint, *apfs.SalvageVolume, error) {
	var cp *apfs.SalvageCheckpoint
	if o.HaveXID {
		cp = s.Checkpoint(o.XID)
		if cp == nil {
			return nil, nil, fmt.Errorf("no checkpoint with xid %d", o.XID)
		}
	} else {
		cp = s.DefaultCheckpoint(o.Volume)
		if cp == nil {
			if cps := s.Checkpoints(); len(cps) > 0 {
				cp = cps[0]
			}
		}
		if cp == nil {
			return nil, nil, fmt.Errorf("no usable checkpoint")
		}
	}
	vol := cp.FindVolume(o.Volume)
	if vol == nil {
		return nil, nil, fmt.Errorf("checkpoint xid %d has no volume %q", cp.XID, o.Volume)
	}
	return cp, vol, nil
}

func writeApfsJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

// ApfsSalvageReportOnImage lists every checkpoint that verifies with the
// state of each volume object map, then scans the chosen volume tolerantly:
// per-account sizes, largest files and unreachable items. The image is only
// ever read. With o.JSON, out carries JSON only and notes go to errw.
func ApfsSalvageReportOnImage(file string, o ApfsSalvageOptions, out, errw io.Writer) error {
	s, closeImg, err := apfsSalvageOpen(file)
	if err != nil {
		return err
	}
	defer closeImg()
	defer s.Close()
	cps := s.Checkpoints()
	cp, vol, err := apfsPick(s, o)
	if err != nil {
		return err
	}
	rep, err := s.Scan(cp, vol)
	if err != nil {
		return err
	}
	if o.JSON {
		for _, n := range rep.Notes {
			fmt.Fprintln(errw, "note:", n)
		}
		return writeApfsJSON(out, apfsSalvageReport{Checkpoints: cps, Scan: rep})
	}
	for _, c := range cps {
		fmt.Fprintf(out, "checkpoint xid %d  block %d", c.XID, c.Block)
		if c.Err != "" {
			fmt.Fprintf(out, "  ERROR: %s", c.Err)
		}
		fmt.Fprintln(out)
		for _, b := range c.ContainerBad {
			fmt.Fprintf(out, "  container omap bad node paddr %d (%s)\n", b.Paddr, b.Reason)
		}
		for _, v := range c.Volumes {
			state := "omap intact"
			if !v.OmapIntact {
				state = "OMAP DAMAGED"
			}
			if v.Err != "" {
				state = "ERROR: " + v.Err
			}
			fmt.Fprintf(out, "  vol %d %-24q role %-9s %s (omap nodes %d, entries %d)\n",
				v.Index, v.Name, v.RoleName, state, v.OmapNodes, v.OmapEntries)
			for _, b := range v.BadNodes {
				fmt.Fprintf(out, "    bad node paddr %d oid range [%d..%d]: %s\n", b.Paddr, b.FromOID, b.ToOID, b.Reason)
			}
		}
	}
	fmt.Fprintf(out, "volume %q (role %s) at checkpoint xid %d (block %d); omap intact: %v\n",
		rep.Volume, rep.Role, rep.XID, rep.CheckpointBlock, rep.OmapIntact)
	for _, b := range rep.OmapBadNodes {
		fmt.Fprintf(out, "  omap bad node paddr %d: %s\n", b.Paddr, b.Reason)
	}
	fmt.Fprintf(out, "inodes %d; unreadable fs-tree nodes %d; nodes rescued from other checkpoints %d\n",
		rep.Inodes, rep.ProblemCount, rep.Rescued)
	for _, n := range rep.Notes {
		fmt.Fprintln(out, "note:", n)
	}
	for _, a := range rep.Accounts {
		fmt.Fprintf(out, "account %-20s %14d bytes  files %d  dirs %d  symlinks %d  other %d  unresolved %d\n",
			a.Name, a.Bytes, a.Files, a.Dirs, a.Symlinks, a.Special, a.Unresolved)
		fmt.Fprintf(out, "  logical bytes (regular files, each inode once) %d; allocated bytes %d\n", a.Bytes, a.AllocBytes)
		for _, f := range a.Folders {
			fmt.Fprintf(out, "  folder %-28s logical %16d  alloc %16d  files %d  dirs %d  symlinks %d  other %d  unresolved %d\n",
				f.Name, f.Bytes, f.AllocBytes, f.Files, f.Dirs, f.Symlinks, f.Special, f.Unresolved)
		}
		for _, b := range a.Largest {
			fmt.Fprintf(out, "  largest %16d (alloc %d)\tinode %d\t%s\n", b.Size, b.Alloc, b.InodeID, b.Path)
		}
	}
	fmt.Fprintf(out, "unreachable items: %d\n", rep.UnreachableCount)
	for i, u := range rep.Unreachable {
		if o.Limit >= 0 && i >= o.Limit {
			fmt.Fprintf(out, "  ... %d more (use --limit -1 or --json)\n", len(rep.Unreachable)-i)
			break
		}
		fmt.Fprintf(out, "  %s\tinode %d\t%d bytes\t%s\n", u.Path, u.InodeID, u.Size, u.Reason)
	}
	return nil
}

// ApfsSalvageExportOnImage copies o.Path out of the image into o.To (new or
// empty, never under a .git directory), skipping o.Exclude, and lists what
// could not be read in o.To/missing-files.txt. The image is only ever read.
func ApfsSalvageExportOnImage(file string, o ApfsSalvageOptions, out io.Writer) error {
	if o.Path == "" || o.To == "" {
		return fmt.Errorf("--path and --to are required")
	}
	if _, err := apfs.CompileExcludes(o.Exclude); err != nil {
		return err
	}
	if err := apfs.ExportCheckDest(o.To); err != nil {
		return err
	}
	s, closeImg, err := apfsSalvageOpen(file)
	if err != nil {
		return err
	}
	defer closeImg()
	defer s.Close()
	cp, vol, err := apfsPick(s, o)
	if err != nil {
		return err
	}
	res, err := s.ExportWith(cp, vol, o.Path, o.To, apfs.ExportOptions{Exclude: o.Exclude})
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "exported %d files, %d dirs, %d symlinks, %d bytes; %d missing; %d excluded\n",
		res.Files, res.Dirs, res.Symlinks, res.Bytes, len(res.Missing), res.Excluded)
	if len(res.Missing) > 0 {
		mf := filepath.Join(o.To, "missing-files.txt")
		if err := apfsWriteFile(mf, []byte(strings.Join(res.Missing, "\n")+"\n"), 0o644); err != nil {
			return err
		}
		fmt.Fprintln(out, "missing files list:", mf)
	}
	return nil
}
