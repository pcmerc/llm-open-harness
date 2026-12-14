// Package changes tracks what a session has changed in its workspace.
//
// When a session first runs, the tracker snapshots the workspace into a
// baseline directory beside (not inside) the workspace, so sandboxed
// commands can never see or alter it. Changes are the difference between
// the baseline and the workspace now. Files the user uploads are folded
// into the baseline, so only the agent's edits show up, and "mark as
// reviewed" takes a fresh baseline.
//
// Everything read from the workspace is untrusted: the walk uses os.Root,
// skips symlinks and special files, and is bounded in entries and bytes.
//
// With a keyring set, the baseline copies and the manifest are encrypted,
// each bound to its session and path so a copy can't be swapped for
// another. Baselines written without a key still read.
package changes

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/seal"
)

// Limits.
const (
	MaxFileBytes  = 1 << 20   // files above this are compared by size/hash only
	MaxTotalBytes = 256 << 20 // baseline copies per session
	MaxEntries    = 20000     // files walked per workspace
)

// ErrNoBaseline means the session has not run yet.
var ErrNoBaseline = errors.New("changes: no baseline yet")

type entry struct {
	Size   int64  `json:"size"`
	MTime  int64  `json:"mtime"` // unix nanoseconds
	SHA256 string `json:"sha256"`
	Stored bool   `json:"stored"` // a copy is kept for diffs
}

type manifest struct {
	Taken   time.Time         `json:"taken"`
	Files   map[string]*entry `json:"files"`
	Partial bool              `json:"partial"` // limits were hit
}

// FileChange is one changed file.
type FileChange struct {
	Path     string `json:"path"`
	Status   string `json:"status"` // added | modified | deleted
	Added    int    `json:"added"`
	Removed  int    `json:"removed"`
	Binary   bool   `json:"binary,omitempty"`
	TooLarge bool   `json:"too_large,omitempty"`
}

// Summary lists a session's changes.
type Summary struct {
	Since   time.Time    `json:"since"`
	Files   []FileChange `json:"files"`
	Added   int          `json:"added"`
	Removed int          `json:"removed"`
	Partial bool         `json:"partial,omitempty"`
}

// Tracker stores baselines under Dir/<session id>.
type Tracker struct {
	Dir  string
	Keys *seal.Keyring // encrypts baselines at rest; nil stores plaintext

	mu    sync.Mutex
	locks map[string]*sync.Mutex
}

func (t *Tracker) lock(sid string) func() {
	t.mu.Lock()
	if t.locks == nil {
		t.locks = map[string]*sync.Mutex{}
	}
	l, ok := t.locks[sid]
	if !ok {
		l = &sync.Mutex{}
		t.locks[sid] = l
	}
	t.mu.Unlock()
	l.Lock()
	return l.Unlock
}

// safeRel reports whether p is a clean relative slash path inside the tree.
func safeRel(p string) bool {
	return p != "" && p == path.Clean(p) && !path.IsAbs(p) && p != "." && p != ".." &&
		!strings.HasPrefix(p, "../") && !strings.ContainsAny(p, "\\\x00")
}

// fileAAD and manifestAAD bind encrypted baseline data to its session
// and path.
func fileAAD(sid, p string) string  { return "baseline|" + sid + "|file|" + p }
func manifestAAD(sid string) string { return "baseline|" + sid + "|manifest" }

// readStored reads the baseline copy of p through a root, so p can't
// reach outside the baseline's files/ directory.
func readStored(keys *seal.Keyring, sid, dir, p string) ([]byte, error) {
	store, err := os.OpenRoot(filepath.Join(dir, "files"))
	if err != nil {
		return nil, err
	}
	defer store.Close()
	b, err := store.ReadFile(filepath.FromSlash(p))
	if err != nil {
		return nil, err
	}
	return keys.OpenFile(fileAAD(sid, p), b)
}

func validID(sid string) bool {
	return len(sid) == 32 && strings.Trim(sid, "0123456789abcdef") == ""
}

func (t *Tracker) dir(sid string) (string, error) {
	if !validID(sid) {
		return "", errors.New("changes: invalid session id")
	}
	return filepath.Join(t.Dir, sid), nil
}

func (t *Tracker) load(sid, dir string) (*manifest, error) {
	b, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrNoBaseline
	}
	if err != nil {
		return nil, err
	}
	if b, err = t.Keys.OpenFile(manifestAAD(sid), b); err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if m.Files == nil {
		m.Files = map[string]*entry{}
	}
	return &m, nil
}

func (t *Tracker) save(sid, dir string, m *manifest) error {
	b, _ := json.Marshal(m)
	b = t.Keys.SealFile(manifestAAD(sid), b)
	tmp := filepath.Join(dir, "manifest.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dir, "manifest.json"))
}

// Ensure takes a baseline if the session has none yet.
func (t *Tracker) Ensure(sid string, ws *os.Root) error {
	dir, err := t.dir(sid)
	if err != nil {
		return err
	}
	defer t.lock(sid)()
	if _, err := t.load(sid, dir); err == nil {
		return nil
	}
	return t.snapshot(sid, dir, ws)
}

// Reset takes a fresh baseline ("mark as reviewed").
func (t *Tracker) Reset(sid string, ws *os.Root) error {
	dir, err := t.dir(sid)
	if err != nil {
		return err
	}
	defer t.lock(sid)()
	return t.snapshot(sid, dir, ws)
}

// Remove deletes a session's baseline.
func (t *Tracker) Remove(sid string) error {
	dir, err := t.dir(sid)
	if err != nil {
		return err
	}
	defer t.lock(sid)()
	return os.RemoveAll(dir)
}

func (t *Tracker) snapshot(sid, dir string, ws *os.Root) error {
	tmp := dir + ".new"
	if err := os.RemoveAll(tmp); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(tmp, "files"), 0o700); err != nil {
		return err
	}
	store, err := os.OpenRoot(filepath.Join(tmp, "files"))
	if err != nil {
		return err
	}
	defer store.Close()
	m := &manifest{Taken: time.Now().UTC(), Files: map[string]*entry{}}
	var total int64
	err = walk(ws, func(p string, info fs.FileInfo) error {
		if len(m.Files) >= MaxEntries {
			m.Partial = true
			return fs.SkipAll
		}
		e, err := copyIn(t.Keys, sid, ws, p, info, store, &total)
		if err != nil {
			return nil // vanished or unreadable mid-walk: skip
		}
		if !e.Stored && info.Size() <= MaxFileBytes {
			m.Partial = true
		}
		m.Files[p] = e
		return nil
	})
	if err != nil {
		os.RemoveAll(tmp)
		return err
	}
	if err := t.save(sid, tmp, m); err != nil {
		os.RemoveAll(tmp)
		return err
	}
	old := dir + ".old"
	_ = os.RemoveAll(old)
	if err := os.Rename(dir, old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		os.RemoveAll(tmp)
		return err
	}
	if err := os.Rename(tmp, dir); err != nil {
		return err
	}
	return os.RemoveAll(old)
}

// Update folds the given workspace paths (e.g. just-uploaded files) into
// the baseline so they don't show up as the agent's changes. It does
// nothing before the first baseline.
func (t *Tracker) Update(sid string, ws *os.Root, paths []string) error {
	dir, err := t.dir(sid)
	if err != nil {
		return err
	}
	defer t.lock(sid)()
	m, err := t.load(sid, dir)
	if errors.Is(err, ErrNoBaseline) {
		return nil
	}
	if err != nil {
		return err
	}
	var total int64
	for _, e := range m.Files {
		if e.Stored {
			total += e.Size
		}
	}
	store, err := os.OpenRoot(filepath.Join(dir, "files"))
	if err != nil {
		return err
	}
	defer store.Close()
	for _, p := range paths {
		if !safeRel(p) {
			continue
		}
		if old := m.Files[p]; old != nil && old.Stored {
			total -= old.Size
		}
		delete(m.Files, p)
		_ = store.Remove(filepath.FromSlash(p))
		info, err := ws.Lstat(p)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		if e, err := copyIn(t.Keys, sid, ws, p, info, store, &total); err == nil {
			m.Files[p] = e
		}
	}
	return t.save(sid, dir, m)
}

// walk visits regular files under ws (symlinks and special files skipped).
func walk(ws *os.Root, fn func(p string, info fs.FileInfo) error) error {
	return fs.WalkDir(ws.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == "." {
				return err
			}
			return nil
		}
		if d.IsDir() {
			if p != "." && (d.Name() == ".git" || d.Name() == "node_modules") {
				return fs.SkipDir // noisy and large; not useful to review here
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		return fn(p, info)
	})
}

// copyIn hashes p and, when small enough and within the byte budget,
// stores a copy in store (the baseline's files/ directory, opened as a root
// so no path can reach outside it), encrypted when keys is set.
func copyIn(keys *seal.Keyring, sid string, ws *os.Root, p string, info fs.FileInfo, store *os.Root, total *int64) (*entry, error) {
	f, err := ws.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	e := &entry{Size: info.Size(), MTime: info.ModTime().UnixNano()}
	h := sha256.New()
	if info.Size() > MaxFileBytes || *total+info.Size() > MaxTotalBytes {
		if _, err := io.Copy(h, f); err != nil {
			return nil, err
		}
		e.SHA256 = hex.EncodeToString(h.Sum(nil))
		return e, nil
	}
	dst := filepath.FromSlash(p)
	if d := filepath.Dir(dst); d != "." {
		if err := store.MkdirAll(d, 0o700); err != nil {
			return nil, err
		}
	}
	// Read once (bounded), so the hash and the stored copy are of the
	// same bytes even if the file changes meanwhile.
	data, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil {
		return nil, err
	}
	n := int64(len(data))
	if n > MaxFileBytes {
		return nil, errors.New("changes: file grew during copy")
	}
	h.Write(data)
	out, err := store.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, err
	}
	_, err = out.Write(keys.SealFile(fileAAD(sid, p), data))
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		store.Remove(dst)
		return nil, err
	}
	e.Size, e.SHA256, e.Stored = n, hex.EncodeToString(h.Sum(nil)), true
	*total += n
	return e, nil
}

func hashFile(ws *os.Root, p string) (string, error) {
	f, err := ws.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func readSmall(ws *os.Root, p string) ([]byte, bool) {
	f, err := ws.Open(p)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, MaxFileBytes+1))
	if err != nil || len(b) > MaxFileBytes {
		return nil, false
	}
	return b, true
}

func isText(b []byte) bool {
	head := b[:min(len(b), 8192)]
	return !bytes.Contains(head, []byte{0}) && utf8.Valid(b)
}

// Summarize compares the workspace with the baseline.
func (t *Tracker) Summarize(sid string, ws *os.Root) (*Summary, error) {
	dir, err := t.dir(sid)
	if err != nil {
		return nil, err
	}
	defer t.lock(sid)()
	m, err := t.load(sid, dir)
	if err != nil {
		return nil, err
	}
	s := &Summary{Since: m.Taken, Files: []FileChange{}, Partial: m.Partial}
	seen := map[string]bool{}
	n := 0
	err = walk(ws, func(p string, info fs.FileInfo) error {
		if n++; n > MaxEntries {
			s.Partial = true
			return fs.SkipAll
		}
		seen[p] = true
		old := m.Files[p]
		if old != nil && old.Size == info.Size() && old.MTime == info.ModTime().UnixNano() {
			return nil
		}
		if old != nil && old.Size == info.Size() {
			if h, err := hashFile(ws, p); err == nil && h == old.SHA256 {
				return nil // touched, not changed
			}
		}
		fc := FileChange{Path: p, Status: "modified"}
		if old == nil {
			fc.Status = "added"
		}
		t.count(sid, dir, ws, p, old, &fc)
		s.Files = append(s.Files, fc)
		return nil
	})
	if err != nil {
		return nil, err
	}
	for p, old := range m.Files {
		if seen[p] {
			continue
		}
		fc := FileChange{Path: p, Status: "deleted"}
		t.count(sid, dir, ws, p, old, &fc)
		s.Files = append(s.Files, fc)
	}
	sort.Slice(s.Files, func(i, j int) bool { return s.Files[i].Path < s.Files[j].Path })
	for _, f := range s.Files {
		s.Added += f.Added
		s.Removed += f.Removed
	}
	return s, nil
}

// contents returns the baseline and current text of p. ok=false means the
// file can't be diffed (binary or too large); fc is annotated accordingly.
func (t *Tracker) contents(sid, dir string, ws *os.Root, p string, old *entry, status string, fc *FileChange) (a, b string, ok bool) {
	if old != nil {
		if !old.Stored {
			fc.TooLarge = true
			return "", "", false
		}
		raw, err := readStored(t.Keys, sid, dir, p)
		if err != nil {
			fc.TooLarge = true
			return "", "", false
		}
		if !isText(raw) {
			fc.Binary = true
			return "", "", false
		}
		a = string(raw)
	}
	if status != "deleted" {
		raw, ok := readSmall(ws, p)
		if !ok {
			fc.TooLarge = true
			return "", "", false
		}
		if !isText(raw) {
			fc.Binary = true
			return "", "", false
		}
		b = string(raw)
	}
	return a, b, true
}

func (t *Tracker) count(sid, dir string, ws *os.Root, p string, old *entry, fc *FileChange) {
	a, b, ok := t.contents(sid, dir, ws, p, old, fc.Status, fc)
	if ok {
		fc.Added, fc.Removed = Count(splitLines(a), splitLines(b))
	}
}

// FileDiff is the diff of one file.
type FileDiff struct {
	FileChange
	Ops       []Op `json:"ops"`
	Truncated bool `json:"truncated,omitempty"`
}

// Diff returns the changed hunks of one workspace path.
func (t *Tracker) Diff(sid string, ws *os.Root, p string) (*FileDiff, error) {
	dir, err := t.dir(sid)
	if err != nil {
		return nil, err
	}
	if !safeRel(p) {
		return nil, fs.ErrNotExist
	}
	defer t.lock(sid)()
	m, err := t.load(sid, dir)
	if err != nil {
		return nil, err
	}
	old := m.Files[p]
	info, statErr := ws.Lstat(p)
	exists := statErr == nil && info.Mode().IsRegular()
	if old == nil && !exists {
		return nil, fs.ErrNotExist
	}
	d := &FileDiff{FileChange: FileChange{Path: p, Status: "modified"}, Ops: []Op{}}
	switch {
	case old == nil:
		d.Status = "added"
	case !exists:
		d.Status = "deleted"
	}
	a, b, ok := t.contents(sid, dir, ws, p, old, d.Status, &d.FileChange)
	if !ok {
		return d, nil
	}
	ops, exact := LineDiff(splitLines(a), splitLines(b))
	if !exact {
		d.Added, d.Removed = Count(splitLines(a), splitLines(b))
		d.Truncated = true
		return d, nil
	}
	for _, o := range ops {
		switch o.Kind {
		case "+":
			d.Added++
		case "-":
			d.Removed++
		}
	}
	d.Ops = Hunks(ops, 3)
	const maxOps = 5000
	if len(d.Ops) > maxOps {
		d.Ops, d.Truncated = d.Ops[:maxOps], true
	}
	return d, nil
}

// String is for logs.
func (s *Summary) String() string {
	return fmt.Sprintf("%d files, +%d -%d", len(s.Files), s.Added, s.Removed)
}
