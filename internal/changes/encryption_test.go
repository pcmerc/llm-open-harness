package changes

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/seal"
)

func keyring(t *testing.T, cur byte, prev ...byte) *seal.Keyring {
	t.Helper()
	mk := func(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }
	var ps [][]byte
	for _, p := range prev {
		ps = append(ps, mk(p))
	}
	k, err := seal.New(mk(cur), ps...)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// grepDir reports whether any file under dir contains needle.
func grepDir(t *testing.T, dir string, needle []byte) bool {
	t.Helper()
	found := false
	_ = filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return nil
		}
		b, _ := os.ReadFile(p)
		if bytes.Contains(b, needle) {
			found = true
		}
		return nil
	})
	return found
}

func TestEncryptedBaselines(t *testing.T) {
	tr, root, ws := setup(t)
	secret := "TOP-SECRET-baseline-line"
	write(t, ws, "a.txt", secret+"\nkeep\n")
	write(t, ws, "dir/b.txt", "other\n")

	// A baseline taken without a key still reads once a key is configured.
	if err := tr.Ensure(sid, root); err != nil {
		t.Fatal(err)
	}
	tr.Keys = keyring(t, 1)
	write(t, ws, "a.txt", secret+"\nchanged\n")
	d, err := tr.Diff(sid, root, "a.txt")
	if err != nil || d.Added != 1 || d.Removed != 1 {
		t.Fatalf("legacy plaintext baseline: %+v %v", d, err)
	}

	// A fresh baseline is sealed: no plaintext content or names on disk.
	if err := tr.Reset(sid, root); err != nil {
		t.Fatal(err)
	}
	if grepDir(t, tr.Dir, []byte(secret)) || grepDir(t, tr.Dir, []byte(`"a.txt"`)) {
		t.Fatal("baseline holds plaintext")
	}
	write(t, ws, "a.txt", secret+"\nagain\n")
	write(t, ws, "dir/b.txt", "other\nmore\n")
	if err := tr.Update(sid, root, []string{"dir/b.txt"}); err != nil {
		t.Fatal(err)
	}
	s, err := tr.Summarize(sid, root)
	if err != nil || len(s.Files) != 1 || s.Files[0].Path != "a.txt" || s.Added != 1 {
		t.Fatalf("summary: %+v %v", s, err)
	}

	// A sealed copy moved to another path fails authentication rather
	// than showing the wrong file's content.
	files := filepath.Join(tr.Dir, sid, "files")
	b, _ := os.ReadFile(filepath.Join(files, "dir", "b.txt"))
	if err := os.WriteFile(filepath.Join(files, "a.txt"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if d, err := tr.Diff(sid, root, "a.txt"); err != nil || !d.TooLarge || len(d.Ops) != 0 {
		t.Fatalf("swapped copy was used: %+v %v", d, err)
	}
	_ = tr.Reset(sid, root)

	// Without the key the baseline can't be read at all.
	if _, err := (&Tracker{Dir: tr.Dir}).Summarize(sid, root); !errors.Is(err, seal.ErrNoKey) {
		t.Fatalf("no key: %v", err)
	}

	// Rotation: the old key reads; Reencrypt moves everything to the new one.
	tr.Keys = keyring(t, 2, 1)
	if _, err := tr.Summarize(sid, root); err != nil {
		t.Fatal(err)
	}
	st, err := tr.Reencrypt(context.Background())
	if err != nil || st.Baselines != 1 || st.Rewritten != 3 || st.Skipped != 0 {
		t.Fatalf("reencrypt: %+v %v", st, err)
	}
	if st, _ := tr.Reencrypt(context.Background()); st.Rewritten != 0 {
		t.Fatalf("second run rewrote %d", st.Rewritten)
	}
	tr.Keys = keyring(t, 2)
	write(t, ws, "a.txt", "replaced\n")
	d, err = tr.Diff(sid, root, "a.txt")
	if err != nil || d.Added != 1 || d.Removed != 2 {
		t.Fatalf("after rotation: %+v %v", d, err)
	}
	// No temporary files left behind.
	if ents, _ := filepath.Glob(filepath.Join(files, "*.reenc-*")); len(ents) != 0 {
		t.Fatalf("leftover temp files: %v", ents)
	}
}
