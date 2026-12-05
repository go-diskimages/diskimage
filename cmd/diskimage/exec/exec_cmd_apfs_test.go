package exec

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-diskimages/diskimage"
	apfs "github.com/go-filesystems/apfs"
)

// buildApfsSalvageImage formats a 32 MiB container holding /Users/alice (a
// file, a symlink, a compressed file, a subdirectory) and /Users/Shared.
func buildApfsSalvageImage(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "salvage.apfs")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := apfs.FormatContainer(path, 1<<25, "Data"); err != nil {
		t.Fatal(err)
	}
	c, err := apfs.OpenContainerRW(path)
	if err != nil {
		t.Fatal(err)
	}
	vol := func() *apfs.Volume {
		v, err := c.OpenVolume(0)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	users, err := vol().CreateDirectory(2, "Users", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	alice, err := vol().CreateDirectory(users, "alice", 0o755)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vol().CreateFile(alice, "hello.txt", []byte("hello salvage")); err != nil {
		t.Fatal(err)
	}
	if _, err := vol().CreateFile(alice, "cache.bin", []byte("cached")); err != nil {
		t.Fatal(err)
	}
	if _, err := vol().CreateSymlink(alice, "link", "hello.txt"); err != nil {
		t.Fatal(err)
	}
	if _, err := vol().CreateDirectory(alice, "sub", 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := vol().CreateDirectory(users, "Shared", 0o755); err != nil {
		t.Fatal(err)
	}
	if err := c.Commit(); err != nil {
		t.Fatal(err)
	}
	c.Close()
	return path
}

func sha(t *testing.T, path string) [32]byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return sha256.Sum256(b)
}

func TestExecApfsSalvageReport(t *testing.T) {
	img := buildApfsSalvageImage(t)
	before := sha(t, img)
	var out, errw bytes.Buffer
	if err := ApfsSalvageReportOnImage(img, ApfsSalvageOptions{Volume: "Data", Limit: 200}, &out, &errw); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"checkpoint xid", "omap intact", "account alice", "unreachable items: 0"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("report lacks %q:\n%s", want, out.String())
		}
	}
	if sha(t, img) != before {
		t.Error("the image changed")
	}
}

func TestExecApfsSalvageReportJSON(t *testing.T) {
	img := buildApfsSalvageImage(t)
	var out, errw bytes.Buffer
	if err := ApfsSalvageReportOnImage(img, ApfsSalvageOptions{Volume: "Data", JSON: true}, &out, &errw); err != nil {
		t.Fatal(err)
	}
	var rep struct {
		Checkpoints []json.RawMessage `json:"checkpoints"`
		Scan        struct{ Volume string }
	}
	if err := json.Unmarshal(out.Bytes(), &rep); err != nil {
		t.Fatalf("stdout is not pure JSON: %v\n%s", err, out.String())
	}
	if len(rep.Checkpoints) == 0 || rep.Scan.Volume != "Data" {
		t.Errorf("unexpected JSON: %+v", rep)
	}
}

func TestExecApfsSalvageExport(t *testing.T) {
	img := buildApfsSalvageImage(t)
	before := sha(t, img)
	to := filepath.Join(t.TempDir(), "out")
	var out bytes.Buffer
	o := ApfsSalvageOptions{Volume: "Data", Path: "/Users/alice", To: to, Exclude: []string{"cache.bin"}}
	if err := ApfsSalvageExportOnImage(img, o, &out); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(to, "hello.txt"))
	if err != nil || string(got) != "hello salvage" {
		t.Errorf("hello.txt: %q %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(to, "cache.bin")); err == nil {
		t.Error("excluded file was exported")
	}
	if !strings.Contains(out.String(), "1 excluded") || !strings.Contains(out.String(), "0 missing") {
		t.Errorf("summary: %s", out.String())
	}
	if sha(t, img) != before {
		t.Error("the image changed")
	}
}

func TestExecApfsSalvageDispatch(t *testing.T) {
	img := buildApfsSalvageImage(t)
	to := filepath.Join(t.TempDir(), "out")
	cmd := Command()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"apfs salvage export --path /Users/alice --to " + to + " --exclude cache.bin", "--file", img})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(filepath.Join(to, "hello.txt")); err != nil {
		t.Error(err)
	}
	out.Reset()
	cmd = Command()
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"apfs salvage report --limit 5", "--file", img})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "checkpoint xid") {
		t.Errorf("report: %s", out.String())
	}
}

func TestExecApfsSalvageRefusals(t *testing.T) {
	img := buildApfsSalvageImage(t)
	dest := t.TempDir()
	for _, tc := range []struct{ name, cmdline, file, want string }{
		{"no subcommand", "apfs", img, "missing subcommand"},
		{"not salvage", "apfs fsck", img, "unexpected argument"},
		{"no verb", "apfs salvage", img, "usage"},
		{"bad verb", "apfs salvage scan", img, "unexpected argument"},
		{"no file", "apfs salvage report", "", "--file is required"},
		{"bad flag", "apfs salvage report --nope", img, "unknown flag"},
		{"export flag on report", "apfs salvage report --path /x", img, "unknown flag"},
		{"stray arg", "apfs salvage report extra", img, "unexpected argument"},
		{"missing path", "apfs salvage export --to " + dest, img, "--path and --to are required"},
		{"bad pattern", "apfs salvage export --path /Users --to " + dest + " --exclude [", img, "syntax"},
		{"bad xid", "apfs salvage report --xid 999999", img, "no checkpoint with xid"},
		{"bad volume", "apfs salvage report --volume Nope", img, "no volume"},
		{"not apfs", "apfs salvage report", os.DevNull, "apfs"},
	} {
		cmd := Command()
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		args := []string{tc.cmdline}
		if tc.file != "" {
			args = append(args, "--file", tc.file)
		}
		cmd.SetArgs(args)
		err := cmd.Execute()
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", tc.name, err, tc.want)
		}
	}
	// A destination inside .git is refused before any read.
	gitDir := filepath.Join(t.TempDir(), ".git", "x")
	if err := ApfsSalvageExportOnImage(img, ApfsSalvageOptions{Path: "/Users", To: gitDir}, &bytes.Buffer{}); err == nil {
		t.Error("export into .git accepted")
	}
}

// Unreadable inputs fail with an error naming the cause, for report and export.
func TestExecApfsSalvageUnreadable(t *testing.T) {
	dir := t.TempDir()
	missing := filepath.Join(dir, "absent.img")
	badQcow := filepath.Join(dir, "bad.qcow2")
	if err := os.WriteFile(badQcow, append([]byte("QFI\xfb"), make([]byte, 64)...), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{missing, badQcow} {
		var out bytes.Buffer
		err := ApfsSalvageReportOnImage(f, ApfsSalvageOptions{Volume: "Data"}, &out, &out)
		if err == nil {
			t.Errorf("report on %s accepted", f)
		}
		err = ApfsSalvageExportOnImage(f, ApfsSalvageOptions{Path: "/", To: filepath.Join(dir, "o-"+filepath.Base(f))}, &out)
		if err == nil {
			t.Errorf("export on %s accepted", f)
		}
	}
	if err := ApfsSalvageReportOnImage(missing, ApfsSalvageOptions{}, &bytes.Buffer{}, &bytes.Buffer{}); err == nil || !strings.Contains(err.Error(), "absent.img") {
		t.Errorf("error does not name the file: %v", err)
	}
}

func TestExecApfsSalvageHelp(t *testing.T) {
	cmd := Command()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"apfs salvage export --help", "--file", "x"})
	if err := cmd.Execute(); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "--exclude") {
		t.Errorf("help lacks --exclude:\n%s", out.String())
	}
}

// A GPT-wrapped DMG (what hdiutil writes) opens through OpenBlockDevice and
// the salvage reader finds the Apple_APFS partition inside it.
func TestExecApfsSalvageDMG(t *testing.T) {
	img := filepath.Join(t.TempDir(), "img.dmg")
	if err := diskimage.Create(diskimage.CreateOptions{Path: img, SizeBytes: 32 << 20, Format: diskimage.FormatDmg, Partition: diskimage.PartGPT, Filesystem: diskimage.FSApfs, Label: "DiskImg"}); err != nil {
		t.Skipf("cannot create an APFS DMG here: %v", err)
	}
	before := sha(t, img)
	var out, errw bytes.Buffer
	if err := ApfsSalvageReportOnImage(img, ApfsSalvageOptions{Volume: "DiskImg", Limit: 10}, &out, &errw); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "checkpoint xid") {
		t.Errorf("report: %s", out.String())
	}
	if sha(t, img) != before {
		t.Error("the DMG changed")
	}
}
