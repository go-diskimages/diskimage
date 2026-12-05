package exec

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	apfs "github.com/go-filesystems/apfs"
)

type fakeRaw struct {
	statErr error
	closed  int
}

func (f *fakeRaw) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (f *fakeRaw) Stat() (os.FileInfo, error) {
	if f.statErr != nil {
		return fakeInfo{}, f.statErr
	}
	return fakeInfo{}, nil
}
func (f *fakeRaw) Close() error { f.closed++; return nil }

type fakeInfo struct{}

func (fakeInfo) Name() string       { return "x" }
func (fakeInfo) Size() int64        { return 4096 }
func (fakeInfo) Mode() fs.FileMode  { return 0 }
func (fakeInfo) ModTime() time.Time { return time.Time{} }
func (fakeInfo) IsDir() bool        { return false }
func (fakeInfo) Sys() any           { return nil }

type fakeDev struct{ closed int }

func (d *fakeDev) ReadAt([]byte, int64) (int, error) { return 0, io.EOF }
func (d *fakeDev) Size() int64                       { return 8192 }
func (d *fakeDev) Close() error                      { d.closed++; return nil }

type fakeSalvager struct {
	cps      []*apfs.SalvageCheckpoint
	byXID    map[uint64]*apfs.SalvageCheckpoint
	def      *apfs.SalvageCheckpoint
	scanErr  error
	expErr   error
	res      *apfs.ExportResult
	closed   int
	gotSrc   string
	gotDest  string
	exported int
}

func (s *fakeSalvager) Close() error                           { s.closed++; return nil }
func (s *fakeSalvager) Checkpoints() []*apfs.SalvageCheckpoint { return s.cps }
func (s *fakeSalvager) Checkpoint(x uint64) *apfs.SalvageCheckpoint {
	return s.byXID[x]
}
func (s *fakeSalvager) DefaultCheckpoint(string) *apfs.SalvageCheckpoint { return s.def }
func (s *fakeSalvager) Scan(*apfs.SalvageCheckpoint, *apfs.SalvageVolume) (*apfs.ScanReport, error) {
	if s.scanErr != nil {
		return &apfs.ScanReport{}, s.scanErr
	}
	return &apfs.ScanReport{}, nil
}
func (s *fakeSalvager) ExportWith(_ *apfs.SalvageCheckpoint, _ *apfs.SalvageVolume, src, dest string, _ apfs.ExportOptions) (*apfs.ExportResult, error) {
	s.exported++
	s.gotSrc, s.gotDest = src, dest
	if s.expErr != nil {
		return &apfs.ExportResult{}, s.expErr
	}
	if s.res != nil {
		return s.res, nil
	}
	return &apfs.ExportResult{}, nil
}

func goodCP(xid uint64) *apfs.SalvageCheckpoint {
	return &apfs.SalvageCheckpoint{XID: xid, Volumes: []apfs.SalvageVolume{{Name: "Data"}}}
}

// seams installs fakes for the unexported seams and restores them.
func seams(t *testing.T, raw *fakeRaw, s *fakeSalvager) {
	t.Helper()
	oR, oD, oS, oW, oP := apfsOpenRaw, apfsOpenDevice, apfsOpenSalvage, apfsWriteFile, apfsPick
	t.Cleanup(func() {
		apfsOpenRaw, apfsOpenDevice, apfsOpenSalvage, apfsWriteFile, apfsPick = oR, oD, oS, oW, oP
	})
	apfsOpenRaw = func(string) (apfsRawFile, error) { return raw, nil }
	apfsOpenSalvage = func(io.ReaderAt, int64) (apfsSalvager, error) { return s, nil }
}

// A crash inside the command becomes an error the caller's assertion reports,
// so a missing guard fails by assertion, not by panic.
func runReport(file string, o ApfsSalvageOptions) (so string, se string, err error) {
	var out, errw bytes.Buffer
	defer func() {
		if r := recover(); r != nil {
			so, se, err = out.String(), errw.String(), fmt.Errorf("crashed: %v", r)
		}
	}()
	err = ApfsSalvageReportOnImage(file, o, &out, &errw)
	return out.String(), errw.String(), err
}

// The real open wrapper returns a nil interface on failure, not a typed nil.
func TestExecApfsSalvageOpenWrapperNilOnError(t *testing.T) {
	s, err := apfsOpenSalvage(bytes.NewReader(make([]byte, 8192)), 8192)
	if err == nil {
		t.Fatal("zeros opened as an APFS image")
	}
	if s != nil {
		t.Errorf("returned %T with an error", s)
	}
}

func wantErr(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || err.Error() != want {
		t.Fatalf("error = %v, want %q", err, want)
	}
}

func TestExecApfsSalvageFileRequired(t *testing.T) {
	for _, sub := range []string{"report", "export"} {
		cmd := newApfsCommand("")
		cmd.SetArgs([]string{"salvage", sub})
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		wantErr(t, cmd.Execute(), "--file is required for 'apfs salvage "+sub+"'")
		if out.Len() != 0 {
			t.Errorf("%s printed %q", sub, out.String())
		}
	}
}

func TestExecApfsSalvageOpenFailures(t *testing.T) {
	boom := errors.New("boom")
	t.Run("open", func(t *testing.T) {
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenRaw = func(string) (apfsRawFile, error) { return &fakeRaw{}, boom }
		_, _, err := runReport("img", ApfsSalvageOptions{})
		wantErr(t, err, "apfs salvage: boom")
	})
	t.Run("stat", func(t *testing.T) {
		raw := &fakeRaw{statErr: boom}
		seams(t, raw, &fakeSalvager{})
		_, _, err := runReport("img", ApfsSalvageOptions{})
		wantErr(t, err, "apfs salvage: boom")
		if raw.closed != 1 {
			t.Errorf("file closed %d times", raw.closed)
		}
	})
	t.Run("salvage on raw", func(t *testing.T) {
		raw := &fakeRaw{}
		seams(t, raw, &fakeSalvager{})
		var gotSize int64
		apfsOpenSalvage = func(_ io.ReaderAt, size int64) (apfsSalvager, error) {
			gotSize = size
			return &fakeSalvager{}, boom
		}
		_, _, err := runReport("img", ApfsSalvageOptions{})
		wantErr(t, err, "boom")
		if raw.closed != 1 || gotSize != 4096 {
			t.Errorf("closed %d, size %d", raw.closed, gotSize)
		}
	})
	qcow := filepath.Join(t.TempDir(), "x.qcow2")
	if err := os.WriteFile(qcow, append([]byte("QFI\xfb"), make([]byte, 64)...), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Run("device open", func(t *testing.T) {
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenDevice = func(string) (apfsDevice, error) { return &fakeDev{}, boom }
		_, _, err := runReport(qcow, ApfsSalvageOptions{})
		wantErr(t, err, "boom")
	})
	t.Run("salvage on device", func(t *testing.T) {
		dev := &fakeDev{}
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenDevice = func(string) (apfsDevice, error) { return dev, nil }
		var gotSize int64
		apfsOpenSalvage = func(_ io.ReaderAt, size int64) (apfsSalvager, error) {
			gotSize = size
			return &fakeSalvager{}, boom
		}
		_, _, err := runReport(qcow, ApfsSalvageOptions{})
		wantErr(t, err, "boom")
		if dev.closed != 1 || gotSize != 8192 {
			t.Errorf("closed %d, size %d", dev.closed, gotSize)
		}
	})
	t.Run("device success closes both", func(t *testing.T) {
		dev := &fakeDev{}
		s := &fakeSalvager{def: goodCP(3), cps: []*apfs.SalvageCheckpoint{goodCP(3)}}
		seams(t, &fakeRaw{}, s)
		apfsOpenDevice = func(string) (apfsDevice, error) { return dev, nil }
		out, _, err := runReport(qcow, ApfsSalvageOptions{Volume: "Data", Limit: -1})
		if err != nil {
			t.Fatal(err)
		}
		if dev.closed != 1 || s.closed != 1 || !strings.Contains(out, "checkpoint xid 3") {
			t.Errorf("closed dev %d salvage %d\n%s", dev.closed, s.closed, out)
		}
	})
}

// safePick turns a crash inside apfsPick into a test failure that names the
// case, so a missing guard is reported by an assertion, not by a panic.
func safePick(t *testing.T, name string, s apfsSalvager, o ApfsSalvageOptions) (cp *apfs.SalvageCheckpoint, vol *apfs.SalvageVolume, err error) {
	t.Helper()
	defer func() {
		if r := recover(); r != nil {
			t.Errorf("%s: apfsPick crashed: %v", name, r)
			err = errors.New("crashed")
		}
	}()
	return apfsPick(s, o)
}

func TestExecApfsSalvagePick(t *testing.T) {
	cp5 := goodCP(5)
	bare := &apfs.SalvageCheckpoint{XID: 9}
	cases := []struct {
		name string
		s    *fakeSalvager
		o    ApfsSalvageOptions
		want string // error text, "" = success
		xid  uint64 // expected cp.XID on success
	}{
		{"unknown xid", &fakeSalvager{}, ApfsSalvageOptions{Volume: "Data", HaveXID: true, XID: 7}, "no checkpoint with xid 7", 0},
		{"xid ok", &fakeSalvager{byXID: map[uint64]*apfs.SalvageCheckpoint{7: goodCP(7)}}, ApfsSalvageOptions{Volume: "Data", HaveXID: true, XID: 7}, "", 7},
		{"none usable", &fakeSalvager{}, ApfsSalvageOptions{Volume: "Data"}, "no usable checkpoint", 0},
		{"default", &fakeSalvager{def: cp5, cps: []*apfs.SalvageCheckpoint{bare}}, ApfsSalvageOptions{Volume: "Data"}, "", 5},
		{"fallback to first", &fakeSalvager{cps: []*apfs.SalvageCheckpoint{goodCP(8), cp5}}, ApfsSalvageOptions{Volume: "Data"}, "", 8},
		{"no such volume", &fakeSalvager{def: bare}, ApfsSalvageOptions{Volume: "Data"}, `checkpoint xid 9 has no volume "Data"`, 0},
	}
	for _, c := range cases {
		cp, vol, err := safePick(t, c.name, c.s, c.o)
		if c.want != "" {
			wantErr(t, err, c.want)
			if cp != nil || vol != nil {
				t.Errorf("%s: returned %v %v with an error", c.name, cp, vol)
			}
			continue
		}
		if err != nil || cp == nil || vol == nil || cp.XID != c.xid || vol.Name != "Data" {
			t.Errorf("%s: %v %v %v", c.name, cp, vol, err)
		}
	}
}

func TestExecApfsSalvageReportErrors(t *testing.T) {
	boom := errors.New("scan boom")
	t.Run("pick", func(t *testing.T) {
		s := &fakeSalvager{}
		seams(t, &fakeRaw{}, s)
		out, errw, err := runReport("img", ApfsSalvageOptions{Volume: "Data"})
		wantErr(t, err, "no usable checkpoint")
		if out != "" || errw != "" || s.closed != 1 {
			t.Errorf("out %q err %q closed %d", out, errw, s.closed)
		}
	})
	t.Run("scan", func(t *testing.T) {
		raw := &fakeRaw{}
		s := &fakeSalvager{def: goodCP(1), scanErr: boom}
		seams(t, raw, s)
		out, errw, err := runReport("img", ApfsSalvageOptions{Volume: "Data", JSON: true})
		wantErr(t, err, "scan boom")
		if out != "" || errw != "" || s.closed != 1 || raw.closed != 1 {
			t.Errorf("out %q err %q closed %d/%d", out, errw, s.closed, raw.closed)
		}
	})
}

func TestExecApfsSalvageExportErrors(t *testing.T) {
	run := func(o ApfsSalvageOptions) (so string, err error) {
		var out bytes.Buffer
		defer func() {
			if r := recover(); r != nil {
				so, err = out.String(), fmt.Errorf("crashed: %v", r)
			}
		}()
		err = ApfsSalvageExportOnImage("img", o, &out)
		return out.String(), err
	}
	t.Run("path and to required", func(t *testing.T) {
		opened := false
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenRaw = func(string) (apfsRawFile, error) { opened = true; return &fakeRaw{}, nil }
		dir := filepath.Join(t.TempDir(), "o")
		for _, o := range []ApfsSalvageOptions{{To: dir}, {Path: "/"}, {}} {
			_, err := run(o)
			wantErr(t, err, "--path and --to are required")
		}
		if opened {
			t.Error("image opened before the options were checked")
		}
	})
	t.Run("bad exclude", func(t *testing.T) {
		opened := false
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenRaw = func(string) (apfsRawFile, error) { opened = true; return &fakeRaw{}, nil }
		_, err := run(ApfsSalvageOptions{Path: "/", To: filepath.Join(t.TempDir(), "o"), Exclude: []string{"["}})
		if err == nil || opened {
			t.Errorf("err %v, opened %v", err, opened)
		}
	})
	t.Run("bad destination", func(t *testing.T) {
		opened := false
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenRaw = func(string) (apfsRawFile, error) { opened = true; return &fakeRaw{}, nil }
		nonEmpty := t.TempDir()
		if err := os.WriteFile(filepath.Join(nonEmpty, "f"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := run(ApfsSalvageOptions{Path: "/", To: nonEmpty})
		if err == nil || opened {
			t.Errorf("err %v, opened %v", err, opened)
		}
	})
	t.Run("open", func(t *testing.T) {
		seams(t, &fakeRaw{}, &fakeSalvager{})
		apfsOpenRaw = func(string) (apfsRawFile, error) { return &fakeRaw{}, errors.New("nope") }
		_, err := run(ApfsSalvageOptions{Path: "/", To: filepath.Join(t.TempDir(), "o")})
		wantErr(t, err, "apfs salvage: nope")
	})
	t.Run("pick", func(t *testing.T) {
		s := &fakeSalvager{}
		seams(t, &fakeRaw{}, s)
		out, err := run(ApfsSalvageOptions{Path: "/", To: filepath.Join(t.TempDir(), "o")})
		wantErr(t, err, "no usable checkpoint")
		if out != "" || s.exported != 0 || s.closed != 1 {
			t.Errorf("out %q exported %d closed %d", out, s.exported, s.closed)
		}
	})
	t.Run("export", func(t *testing.T) {
		s := &fakeSalvager{def: goodCP(1), expErr: errors.New("export boom")}
		seams(t, &fakeRaw{}, s)
		wrote := false
		apfsWriteFile = func(string, []byte, os.FileMode) error { wrote = true; return nil }
		out, err := run(ApfsSalvageOptions{Path: "/Users", To: filepath.Join(t.TempDir(), "o"), Volume: "Data"})
		wantErr(t, err, "export boom")
		if out != "" || wrote || s.gotSrc != "/Users" {
			t.Errorf("out %q wrote %v src %q", out, wrote, s.gotSrc)
		}
	})
	t.Run("missing list written", func(t *testing.T) {
		s := &fakeSalvager{def: goodCP(1), res: &apfs.ExportResult{Files: 2, Missing: []string{"a", "b"}}}
		seams(t, &fakeRaw{}, s)
		var gotPath string
		var gotData []byte
		apfsWriteFile = func(p string, d []byte, _ os.FileMode) error { gotPath, gotData = p, d; return nil }
		dest := filepath.Join(t.TempDir(), "o")
		out, err := run(ApfsSalvageOptions{Path: "/", To: dest, Volume: "Data"})
		if err != nil {
			t.Fatal(err)
		}
		mf := filepath.Join(dest, "missing-files.txt")
		if gotPath != mf || string(gotData) != "a\nb\n" {
			t.Errorf("wrote %q %q", gotPath, gotData)
		}
		if !strings.Contains(out, "exported 2 files, 0 dirs, 0 symlinks, 0 bytes; 2 missing; 0 excluded\n") || !strings.HasSuffix(out, "missing files list: "+mf+"\n") {
			t.Errorf("out %q", out)
		}
	})
	t.Run("no missing, nothing written", func(t *testing.T) {
		s := &fakeSalvager{def: goodCP(1)}
		seams(t, &fakeRaw{}, s)
		wrote := false
		apfsWriteFile = func(string, []byte, os.FileMode) error { wrote = true; return nil }
		out, err := run(ApfsSalvageOptions{Path: "/", To: filepath.Join(t.TempDir(), "o"), Volume: "Data"})
		if err != nil || wrote || strings.Contains(out, "missing files list") {
			t.Errorf("err %v wrote %v out %q", err, wrote, out)
		}
	})
	t.Run("write failure", func(t *testing.T) {
		s := &fakeSalvager{def: goodCP(1), res: &apfs.ExportResult{Missing: []string{"a"}}}
		seams(t, &fakeRaw{}, s)
		apfsWriteFile = func(string, []byte, os.FileMode) error { return errors.New("disk full") }
		out, err := run(ApfsSalvageOptions{Path: "/", To: filepath.Join(t.TempDir(), "o"), Volume: "Data"})
		wantErr(t, err, "disk full")
		if strings.Contains(out, "missing files list") {
			t.Errorf("announced a list that was not written: %q", out)
		}
	})
}
