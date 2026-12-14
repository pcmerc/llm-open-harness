package fcproto

import (
	"archive/tar"
	"bytes"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func openRoot(t *testing.T) (*os.Root, string) {
	t.Helper()
	dir := t.TempDir()
	r, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Close() })
	return r, dir
}

// TestRoundTrip runs the real guest handler over an in-memory connection.
func TestRoundTrip(t *testing.T) {
	host, hostDir := openRoot(t)
	os.WriteFile(filepath.Join(hostDir, "keep.txt"), []byte("keep"), 0o644)
	os.WriteFile(filepath.Join(hostDir, "delete-me.txt"), []byte("x"), 0o644)
	os.MkdirAll(filepath.Join(hostDir, "src"), 0o755)
	os.WriteFile(filepath.Join(hostDir, "src", "a.go"), []byte("package a"), 0o644)

	guestDir := t.TempDir()
	hc, gc := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- Serve(gc, guestDir, ShellRunner(nil), DefaultLimits) }()

	resp, err := Exchange(hc, host, Request{
		Command:   "cat src/a.go; echo new > made.txt; rm delete-me.txt; echo oops >&2; exit 3",
		MaxOutput: 1000,
	}, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if resp.ExitCode != 3 || resp.Stdout != "package a" || strings.TrimSpace(resp.Stderr) != "oops" {
		t.Fatalf("resp %+v", resp)
	}
	if b, _ := os.ReadFile(filepath.Join(hostDir, "made.txt")); string(b) != "new\n" {
		t.Fatalf("created file not synced: %q", b)
	}
	if _, err := os.Stat(filepath.Join(hostDir, "delete-me.txt")); !os.IsNotExist(err) {
		t.Fatal("deletion not synced")
	}
	if b, _ := os.ReadFile(filepath.Join(hostDir, "keep.txt")); string(b) != "keep" {
		t.Fatal("unchanged file lost")
	}
}

func mkTar(t *testing.T, hdrs ...*tar.Header) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range hdrs {
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write(bytes.Repeat([]byte("x"), int(h.Size)))
		}
	}
	tw.Close()
	return buf.Bytes()
}

// A compromised guest must not be able to write outside the workspace or
// plant special files.
func TestHostileArchives(t *testing.T) {
	cases := map[string]*tar.Header{
		"dotdot":    {Typeflag: tar.TypeReg, Name: "../escape", Size: 1},
		"nested":    {Typeflag: tar.TypeReg, Name: "a/../../escape", Size: 1},
		"absolute":  {Typeflag: tar.TypeReg, Name: "/etc/passwd", Size: 1},
		"symlink":   {Typeflag: tar.TypeSymlink, Name: "link", Linkname: "/etc/passwd"},
		"hardlink":  {Typeflag: tar.TypeLink, Name: "hl", Linkname: "/etc/passwd"},
		"device":    {Typeflag: tar.TypeChar, Name: "dev", Devmajor: 1, Devminor: 3},
		"fifo":      {Typeflag: tar.TypeFifo, Name: "fifo"},
		"backslash": {Typeflag: tar.TypeReg, Name: `..\escape`, Size: 1},
	}
	for name, h := range cases {
		t.Run(name, func(t *testing.T) {
			r, dir := openRoot(t)
			if _, err := ExtractTar(r, mkTar(t, h), DefaultLimits); err == nil {
				t.Fatal("hostile entry accepted")
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(dir), "escape")); err == nil {
				t.Fatal("file written outside workspace")
			}
		})
	}
}

func TestSymlinkInWorkspaceNotFollowed(t *testing.T) {
	r, dir := openRoot(t)
	outside := filepath.Join(t.TempDir(), "target")
	os.WriteFile(outside, []byte("orig"), 0o644)
	os.Symlink(outside, filepath.Join(dir, "f"))
	// Guest returns a regular file named like the host-side symlink.
	if _, err := ExtractTar(r, mkTar(t, &tar.Header{Typeflag: tar.TypeReg, Name: "f", Size: 3, Mode: 0o644}), DefaultLimits); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "orig" {
		t.Fatal("write followed a symlink out of the workspace")
	}
}

func TestSpecialBitsStrippedAndLimits(t *testing.T) {
	r, dir := openRoot(t)
	if _, err := ExtractTar(r, mkTar(t, &tar.Header{Typeflag: tar.TypeReg, Name: "suid", Size: 1, Mode: 0o4777}), DefaultLimits); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "suid"))
	if fi.Mode()&(os.ModeSetuid|os.ModeSetgid) != 0 || fi.Mode().Perm()&0o002 != 0 {
		t.Fatalf("mode not sanitized: %v", fi.Mode())
	}
	small := Limits{MaxFrame: 10, MaxEntries: 2}
	if _, err := ExtractTar(r, mkTar(t, &tar.Header{Typeflag: tar.TypeReg, Name: "big", Size: 11}), small); err == nil {
		t.Fatal("size limit not enforced")
	}
	many := mkTar(t, &tar.Header{Typeflag: tar.TypeDir, Name: "a/"}, &tar.Header{Typeflag: tar.TypeDir, Name: "b/"}, &tar.Header{Typeflag: tar.TypeDir, Name: "c/"})
	if _, err := ExtractTar(r, many, small); err == nil {
		t.Fatal("entry limit not enforced")
	}
	var buf bytes.Buffer
	WriteFrame(&buf, make([]byte, 100))
	if _, err := ReadFrame(&buf, 50); err == nil {
		t.Fatal("frame limit not enforced")
	}
}
