package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Target stores backup files.
type Target interface {
	// Put stores r as name, all or nothing, and returns its size.
	Put(ctx context.Context, name string, r io.Reader) (int64, error)
	// List returns the stored backups, newest first.
	List(ctx context.Context) ([]Object, error)
	// Open returns a backup for reading; Close releases it.
	Open(ctx context.Context, name string) (File, error)
	Delete(ctx context.Context, name string) error
	// String says where backups go, without credentials.
	String() string
}

// File is a stored backup opened for reading.
type File interface {
	io.ReaderAt
	io.Closer
	Size() int64
}

// Object is one stored backup.
type Object struct {
	Name string    `json:"name"`
	Size int64     `json:"size"`
	Time time.Time `json:"time"` // when it was taken, from its name
}

// Backup names carry the time they were taken, so listing needs no
// metadata: harness-backup-20261215T071000Z-k3x9q2.olhbak.
var nameRe = regexp.MustCompile(`^harness-backup-(\d{8}T\d{6}Z)-[a-z0-9]{6}\.olhbak$`)

const ext = ".olhbak"

// ValidName reports whether name is a backup's name.
func ValidName(name string) bool { return nameRe.MatchString(name) }

func nameTime(name string) (time.Time, bool) {
	m := nameRe.FindStringSubmatch(name)
	if m == nil {
		return time.Time{}, false
	}
	t, err := time.Parse("20060102T150405Z", m[1])
	return t, err == nil
}

func newName(t time.Time) string {
	const abc = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 6)
	r := randBytes(6)
	for i := range b {
		b[i] = abc[int(r[i])%len(abc)]
	}
	return "harness-backup-" + t.UTC().Format("20060102T150405Z") + "-" + string(b) + ext
}

func sortNewest(objs []Object) {
	sort.Slice(objs, func(i, j int) bool {
		if !objs[i].Time.Equal(objs[j].Time) {
			return objs[i].Time.After(objs[j].Time)
		}
		return objs[i].Name > objs[j].Name
	})
}

// ---------- directory ----------

// Dir stores backups as files in a directory (mode 0600).
type Dir struct{ Path string }

func (d *Dir) String() string { return d.Path }

func (d *Dir) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	if !ValidName(name) {
		return 0, errors.New("backup: invalid name")
	}
	if err := os.MkdirAll(d.Path, 0o700); err != nil {
		return 0, err
	}
	final := filepath.Join(d.Path, name)
	tmp := final + ".partial"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, ctxReader{ctx, r})
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, final)
	}
	if err != nil {
		os.Remove(tmp)
		return 0, err
	}
	if dir, err := os.Open(d.Path); err == nil {
		dir.Sync()
		dir.Close()
	}
	return n, nil
}

func (d *Dir) List(ctx context.Context) ([]Object, error) {
	ents, err := os.ReadDir(d.Path)
	if errors.Is(err, os.ErrNotExist) {
		return []Object{}, nil
	}
	if err != nil {
		return nil, err
	}
	out := []Object{}
	for _, e := range ents {
		t, ok := nameTime(e.Name())
		if !ok || !e.Type().IsRegular() {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, Object{Name: e.Name(), Size: info.Size(), Time: t})
	}
	sortNewest(out)
	return out, nil
}

type osFile struct {
	*os.File
	size int64
}

func (f osFile) Size() int64 { return f.size }

func (d *Dir) Open(ctx context.Context, name string) (File, error) {
	if !ValidName(name) {
		return nil, errors.New("backup: invalid name")
	}
	return OpenFile(filepath.Join(d.Path, name))
}

// OpenFile opens a backup file at any path (restore -file).
func OpenFile(path string) (File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("backup: %s is not a regular file", path)
	}
	return osFile{f, info.Size()}, nil
}

func (d *Dir) Delete(ctx context.Context, name string) error {
	if !ValidName(name) {
		return errors.New("backup: invalid name")
	}
	return os.Remove(filepath.Join(d.Path, name))
}

// cleanPartials removes uploads a stopped server left behind.
func (d *Dir) cleanPartials(older time.Duration) {
	ents, _ := os.ReadDir(d.Path)
	for _, e := range ents {
		n := e.Name()
		if !strings.HasSuffix(n, ext+".partial") || !ValidName(strings.TrimSuffix(n, ".partial")) {
			continue
		}
		if info, err := e.Info(); err == nil && time.Since(info.ModTime()) > older {
			os.Remove(filepath.Join(d.Path, n))
		}
	}
}

// ctxReader stops a copy when ctx ends.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}
