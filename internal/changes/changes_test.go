package changes

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const sid = "0123456789abcdef0123456789abcdef"

func setup(t *testing.T) (*Tracker, *os.Root, string) {
	t.Helper()
	base := t.TempDir()
	ws := filepath.Join(base, sid)
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(ws)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return &Tracker{Dir: filepath.Join(base, ".baselines")}, root, ws
}

func write(t *testing.T, ws, p, s string) {
	t.Helper()
	full := filepath.Join(ws, p)
	_ = os.MkdirAll(filepath.Dir(full), 0o755)
	if err := os.WriteFile(full, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
	// Make mtime differ from the baseline even on coarse clocks.
	future := time.Now().Add(time.Duration(len(s)+1) * time.Second)
	_ = os.Chtimes(full, future, future)
}

func TestSummaryAndDiff(t *testing.T) {
	tr, root, ws := setup(t)
	if _, err := tr.Summarize(sid, root); !errors.Is(err, ErrNoBaseline) {
		t.Fatalf("before baseline: %v", err)
	}
	write(t, ws, "keep.txt", "same\n")
	write(t, ws, "edit.go", "package a\n\nfunc A() int {\n\treturn 1\n}\n")
	write(t, ws, "gone.txt", "bye\nbye\n")
	write(t, ws, "bin.dat", "a\x00b")
	if err := tr.Ensure(sid, root); err != nil {
		t.Fatal(err)
	}
	// Ensure is idempotent: it must not move the baseline forward.
	write(t, ws, "edit.go", "package a\n\nfunc A() int {\n\treturn 2\n}\n\nfunc B() {}\n")
	_ = tr.Ensure(sid, root)
	write(t, ws, "new/added.txt", "one\ntwo\nthree\n")
	_ = os.Remove(filepath.Join(ws, "gone.txt"))
	write(t, ws, "bin.dat", "a\x00c")
	// Touched but identical content is not a change.
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(filepath.Join(ws, "keep.txt"), future, future)
	// Symlinks are never followed or reported.
	_ = os.Symlink("/etc/passwd", filepath.Join(ws, "link"))

	s, err := tr.Summarize(sid, root)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]FileChange{}
	for _, f := range s.Files {
		got[f.Path] = f
	}
	if len(got) != 4 {
		t.Fatalf("changes: %+v", s.Files)
	}
	if f := got["edit.go"]; f.Status != "modified" || f.Added != 3 || f.Removed != 1 {
		t.Fatalf("edit.go: %+v", f)
	}
	if f := got["new/added.txt"]; f.Status != "added" || f.Added != 3 {
		t.Fatalf("added: %+v", f)
	}
	if f := got["gone.txt"]; f.Status != "deleted" || f.Removed != 2 {
		t.Fatalf("deleted: %+v", f)
	}
	if f := got["bin.dat"]; !f.Binary {
		t.Fatalf("binary: %+v", f)
	}
	if s.Added != 6 || s.Removed != 3 {
		t.Fatalf("totals: +%d -%d", s.Added, s.Removed)
	}

	d, err := tr.Diff(sid, root, "edit.go")
	if err != nil {
		t.Fatal(err)
	}
	var plus, minus []string
	for _, o := range d.Ops {
		switch o.Kind {
		case "+":
			plus = append(plus, o.Text)
		case "-":
			minus = append(minus, o.Text)
		}
	}
	if strings.Join(minus, "") != "\treturn 1\n" || !strings.Contains(strings.Join(plus, ""), "func B() {}") {
		t.Fatalf("diff ops: %+v", d.Ops)
	}
	for _, bad := range []string{"../x", "/etc/passwd", "a/../../x", "link"} {
		if _, err := tr.Diff(sid, root, bad); err == nil {
			t.Errorf("diff %q accepted", bad)
		}
	}

	// Uploads are folded into the baseline; Reset clears everything.
	write(t, ws, "uploaded.txt", "from the user\n")
	if err := tr.Update(sid, root, []string{"uploaded.txt", "../escape"}); err != nil {
		t.Fatal(err)
	}
	s, _ = tr.Summarize(sid, root)
	for _, f := range s.Files {
		if f.Path == "uploaded.txt" {
			t.Fatal("upload shown as an agent change")
		}
	}
	if err := tr.Reset(sid, root); err != nil {
		t.Fatal(err)
	}
	if s, _ := tr.Summarize(sid, root); len(s.Files) != 0 {
		t.Fatalf("after reset: %+v", s.Files)
	}
	if err := tr.Remove(sid); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Summarize(sid, root); !errors.Is(err, ErrNoBaseline) {
		t.Fatalf("after remove: %v", err)
	}
	if _, err := tr.Summarize("../../etc", root); err == nil {
		t.Fatal("invalid session id accepted")
	}
}

func TestLineDiffAndHunks(t *testing.T) {
	a := splitLines("1\n2\n3\n4\n5\n6\n7\n8\n9\n10\n")
	b := splitLines("1\n2\n3\n4\nfive\n6\n7\n8\n9\n10\neleven\n")
	ops, ok := LineDiff(a, b)
	if !ok {
		t.Fatal("not ok")
	}
	h := Hunks(ops, 1)
	var kinds string
	for _, o := range h {
		kinds += o.Kind
	}
	if !strings.HasPrefix(kinds, "@") || strings.Count(kinds, "@") != 2 || strings.Count(kinds, "+") != 2 || strings.Count(kinds, "-") != 1 {
		t.Fatalf("hunks: %q", kinds)
	}
	// Too large for an exact diff: counts are still produced.
	big1, big2 := make([]string, 3000), make([]string, 3000)
	for i := range big1 {
		big1[i], big2[i] = string(rune('a'+i%26))+"\n", string(rune('A'+i%26))+"\n"
	}
	if _, ok := LineDiff(big1, big2); ok {
		t.Fatal("expected size cap")
	}
	if ad, rm := Count(big1, big2); ad != 3000 || rm != 3000 {
		t.Fatalf("approx count: %d %d", ad, rm)
	}
}

func TestBaselineStoreIsConfined(t *testing.T) {
	store, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ws, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	outside := filepath.Join(t.TempDir(), "x")
	if err := os.WriteFile(outside, []byte("hi"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, _ := os.Stat(outside)
	var total int64
	for _, p := range []string{"../x", "a/../../x", outside} {
		if _, err := copyIn(nil, "", ws, p, info, store, &total); err == nil {
			t.Errorf("copyIn(%q) succeeded; paths outside the roots must fail", p)
		}
	}
	if _, err := readStored(nil, "", filepath.Dir(outside), "../x"); err == nil {
		t.Error("readStored escaped the baseline")
	}
}
