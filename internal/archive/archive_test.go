package archive

import (
	"archive/tar"
	"bytes"
	"errors"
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

type entry struct {
	name string
	typ  byte
	body string
	link string
	mode int64
}

func tarOf(t *testing.T, ents ...entry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range ents {
		mode := e.mode
		if mode == 0 {
			mode = 0o644
		}
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: mode, Size: int64(len(e.body)), Linkname: e.link}
		if e.typ != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			_, _ = tw.Write([]byte(e.body))
		}
	}
	_ = tw.Close()
	return &buf
}

func TestRoundTrip(t *testing.T) {
	src, srcDir := openRoot(t)
	_ = os.MkdirAll(filepath.Join(srcDir, "a/b"), 0o755)
	_ = os.WriteFile(filepath.Join(srcDir, "a/b/c.txt"), []byte("hello"), 0o644)
	_ = os.WriteFile(filepath.Join(srcDir, "top"), []byte("x"), 0o755)
	outside := filepath.Join(t.TempDir(), "secret")
	_ = os.WriteFile(outside, []byte("secret"), 0o600)
	_ = os.Symlink(outside, filepath.Join(srcDir, "link"))

	var buf bytes.Buffer
	files, err := WriteTar(&buf, src, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	if !files["a/b/c.txt"] || !files["top"] || files["link"] {
		t.Fatalf("files = %v (symlinks must be skipped)", files)
	}
	if bytes.Contains(buf.Bytes(), []byte("secret")) {
		t.Fatal("symlink target content leaked into the archive")
	}
	dst, dstDir := openRoot(t)
	got, err := Extract(dst, &buf, Limits{MaxBytes: 1 << 20, MaxEntries: 100})
	if err != nil || len(got) != 2 {
		t.Fatalf("extract: %v %v", got, err)
	}
	b, _ := os.ReadFile(filepath.Join(dstDir, "a/b/c.txt"))
	if string(b) != "hello" {
		t.Fatalf("content = %q", b)
	}
	if _, err := WriteTar(&bytes.Buffer{}, src, 3); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("size cap: %v", err)
	}
}

func TestExtractRejectsHostileEntries(t *testing.T) {
	cases := map[string][]entry{
		"dotdot":    {{name: "../evil", typ: tar.TypeReg, body: "x"}},
		"nested":    {{name: "a/../../evil", typ: tar.TypeReg, body: "x"}},
		"absolute":  {{name: "/etc/evil", typ: tar.TypeReg, body: "x"}},
		"backslash": {{name: `..\evil`, typ: tar.TypeReg, body: "x"}},
		"symlink":   {{name: "l", typ: tar.TypeSymlink, link: "/etc"}},
		"hardlink":  {{name: "h", typ: tar.TypeLink, link: "/etc/passwd"}},
		"device":    {{name: "d", typ: tar.TypeChar}},
		"fifo":      {{name: "f", typ: tar.TypeFifo}},
	}
	for name, ents := range cases {
		t.Run(name, func(t *testing.T) {
			root, _ := openRoot(t)
			if _, err := Extract(root, tarOf(t, ents...), Limits{MaxBytes: 1 << 20, MaxEntries: 10}); err == nil {
				t.Fatal("hostile entry accepted")
			}
		})
	}
	root, _ := openRoot(t)
	big := tarOf(t, entry{name: "a", typ: tar.TypeReg, body: strings.Repeat("x", 100)})
	if _, err := Extract(root, big, Limits{MaxBytes: 50, MaxEntries: 10}); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("byte limit: %v", err)
	}
	many := tarOf(t, entry{name: "a", typ: tar.TypeDir}, entry{name: "b", typ: tar.TypeDir}, entry{name: "c", typ: tar.TypeDir})
	if _, err := Extract(root, many, Limits{MaxBytes: 50, MaxEntries: 2}); err == nil {
		t.Fatal("entry limit not enforced")
	}
}

// A symlink already in the workspace (planted by the agent) must not let an
// extraction or upload write outside it.
func TestNoWriteThroughSymlinks(t *testing.T) {
	root, dir := openRoot(t)
	outsideDir := t.TempDir()
	outsideFile := filepath.Join(outsideDir, "target")
	_ = os.WriteFile(outsideFile, []byte("original"), 0o644)
	_ = os.Symlink(outsideFile, filepath.Join(dir, "file-link"))
	_ = os.Symlink(outsideDir, filepath.Join(dir, "dir-link"))

	// Replacing a file symlink swaps the link for a regular file.
	if _, err := WriteFile(root, "file-link", strings.NewReader("new"), 0o644, 100); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outsideFile); string(b) != "original" {
		t.Fatalf("wrote through a symlink: %q", b)
	}
	if fi, _ := os.Lstat(filepath.Join(dir, "file-link")); !fi.Mode().IsRegular() {
		t.Fatal("symlink not replaced")
	}
	// Descending through a directory symlink fails.
	if _, err := WriteFile(root, "dir-link/x", strings.NewReader("x"), 0o644, 100); err == nil {
		t.Fatal("wrote through a directory symlink")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "x")); err == nil {
		t.Fatal("file created outside the root")
	}
	if _, err := Extract(root, tarOf(t, entry{name: "dir-link/y", typ: tar.TypeReg, body: "y"}), Limits{MaxBytes: 100, MaxEntries: 10}); err == nil {
		t.Fatal("extract wrote through a directory symlink")
	}
}

func TestWriteFileModesAndHardLinks(t *testing.T) {
	root, dir := openRoot(t)
	outside := filepath.Join(dir, "..", filepath.Base(dir)+"-outside")
	_ = os.WriteFile(outside, []byte("original"), 0o644)
	t.Cleanup(func() { os.Remove(outside) })
	if err := os.Link(outside, filepath.Join(dir, "hl")); err != nil {
		t.Skip("hard links unsupported:", err)
	}
	if _, err := WriteFile(root, "hl", strings.NewReader("new"), 0o644, 100); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(outside); string(b) != "original" {
		t.Fatalf("wrote through a hard link: %q", b)
	}
	if _, err := WriteFile(root, "suid", strings.NewReader("x"), 0o4777, 100); err != nil {
		t.Fatal(err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "suid"))
	if fi.Mode()&(os.ModeSetuid|0o002) != 0 {
		t.Fatalf("mode not sanitized: %v", fi.Mode())
	}
	// A failed (oversized) write keeps the previous content and leaves no temp file.
	if _, err := WriteFile(root, "hl", strings.NewReader("much too long"), 0o644, 4); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("limit: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "hl")); string(b) != "new" {
		t.Fatalf("previous content lost: %q", b)
	}
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".upload-") {
			t.Fatalf("temp file left behind: %s", e.Name())
		}
	}
}

func TestCleanName(t *testing.T) {
	ok := map[string]string{"a": "a", "a/b/../c": "a/c", "./a//b/": "a/b", "a..b": "a..b", "..a/b": "..a/b"}
	for in, want := range ok {
		if got, err := CleanName(in); err != nil || got != want {
			t.Errorf("CleanName(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"", ".", "..", "../a", "a/../../b", "/etc/passwd", `a\b`, "a\x00b"} {
		if got, err := CleanName(bad); err == nil {
			t.Errorf("CleanName(%q) = %q, want error", bad, got)
		}
	}
}
