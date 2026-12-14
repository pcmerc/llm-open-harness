package changes

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/pcmerc/llm-open-harness/internal/seal"
)

// ReencryptStats counts what Reencrypt did.
type ReencryptStats struct {
	Baselines int // session baselines visited
	Rewritten int // files (copies and manifests) re-sealed
	Skipped   int // files that could not be read with any configured key
}

// Reencrypt rewrites every baseline file that is plaintext or sealed with
// an older key so it is sealed with the current key. Run it after adding
// a key or rotating; files already current are left alone. Each file is
// replaced atomically, under the session's lock.
func (t *Tracker) Reencrypt(ctx context.Context) (ReencryptStats, error) {
	var st ReencryptStats
	if t.Keys == nil {
		return st, errors.New("changes: no encryption key configured")
	}
	ents, err := os.ReadDir(t.Dir)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	for _, d := range ents {
		if err := ctx.Err(); err != nil {
			return st, err
		}
		sid := d.Name()
		if !d.IsDir() || !validID(sid) {
			continue // .new/.old leftovers and anything foreign
		}
		st.Baselines++
		if err := t.reencryptOne(sid, &st); err != nil {
			return st, err
		}
	}
	return st, nil
}

func (t *Tracker) reencryptOne(sid string, st *ReencryptStats) error {
	dir, err := t.dir(sid)
	if err != nil {
		return err
	}
	defer t.lock(sid)()
	before, _ := os.ReadFile(filepath.Join(dir, "manifest.json"))
	m, err := t.load(sid, dir)
	if errors.Is(err, ErrNoBaseline) {
		return nil
	}
	if errors.Is(err, seal.ErrNoKey) || errors.Is(err, seal.ErrCorrupt) {
		st.Skipped++
		return nil
	}
	if err != nil {
		return err
	}
	store, err := os.OpenRoot(filepath.Join(dir, "files"))
	if err != nil {
		return err
	}
	defer store.Close()
	for p, e := range m.Files {
		if !e.Stored || !safeRel(p) {
			continue
		}
		name := filepath.FromSlash(p)
		raw, err := store.ReadFile(name)
		if err != nil {
			continue // vanished: Diff already treats it as unavailable
		}
		if t.Keys.CurrentFile(raw) {
			continue
		}
		plain, err := t.Keys.OpenFile(fileAAD(sid, p), raw)
		if err != nil {
			st.Skipped++
			continue
		}
		if err := writeAtomic(store, m, name, t.Keys.SealFile(fileAAD(sid, p), plain)); err != nil {
			return err
		}
		st.Rewritten++
	}
	raw, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if err != nil {
		return err
	}
	if !bytes.Equal(raw, before) {
		// Another process (a running server) replaced the baseline
		// meanwhile; it wrote the new manifest with its own key setting.
		return nil
	}
	if !t.Keys.CurrentFile(raw) {
		if err := t.save(sid, dir, m); err != nil {
			return err
		}
		st.Rewritten++
	}
	return nil
}

// writeAtomic replaces name in root via a temporary file and rename. The
// temporary name is random and checked against the manifest, so it can't
// clobber another stored copy.
func writeAtomic(root *os.Root, m *manifest, name string, data []byte) error {
	var tmp string
	for {
		tmp = name + ".reenc-" + rand.Text()[:12]
		if m.Files[filepath.ToSlash(tmp)] == nil {
			break
		}
	}
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
	}
	return err
}
