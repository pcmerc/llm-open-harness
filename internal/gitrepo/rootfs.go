package gitrepo

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/go-git/go-billy/v5"
)

// rootFS is a billy filesystem confined by an *os.Root: every path, and
// every symlink met while resolving it, stays inside the root, even if
// the tree changes while it is used. The workspace is written by the
// sandbox, so the server never touches it through plain paths.
type rootFS struct {
	root *os.Root
	base string // slash path inside root; "" is the root itself
}

func newRootFS(root *os.Root) *rootFS { return &rootFS{root: root} }

// rel maps a billy path (relative, or absolute meaning "from this
// filesystem's root") to a path inside the os.Root.
func (f *rootFS) rel(name string) string {
	p := path.Clean("/" + filepath.ToSlash(name))
	p = path.Join(f.base, strings.TrimPrefix(p, "/"))
	if p == "" || p == "/" {
		return "."
	}
	return strings.TrimPrefix(p, "/")
}

// file adds what billy needs to an *os.File; Name is the billy path, which
// go-git passes back to Rename.
type file struct {
	*os.File
	name string
}

func (f *file) Name() string  { return f.name }
func (f *file) Lock() error   { return nil }
func (f *file) Unlock() error { return nil }

func (f *rootFS) Create(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o666)
}

func (f *rootFS) Open(name string) (billy.File, error) {
	return f.OpenFile(name, os.O_RDONLY, 0)
}

func (f *rootFS) OpenFile(name string, flag int, perm os.FileMode) (billy.File, error) {
	p := f.rel(name)
	if flag&os.O_CREATE != 0 {
		if err := f.mkParent(p); err != nil {
			return nil, err
		}
	}
	h, err := f.root.OpenFile(p, flag, perm&os.ModePerm)
	if err != nil {
		return nil, err
	}
	return &file{File: h, name: name}, nil
}

func (f *rootFS) mkParent(p string) error {
	if d := path.Dir(p); d != "." && d != "/" {
		return f.root.MkdirAll(d, 0o755)
	}
	return nil
}

func (f *rootFS) Stat(name string) (os.FileInfo, error)  { return f.root.Stat(f.rel(name)) }
func (f *rootFS) Lstat(name string) (os.FileInfo, error) { return f.root.Lstat(f.rel(name)) }

func (f *rootFS) Rename(from, to string) error {
	t := f.rel(to)
	if err := f.mkParent(t); err != nil {
		return err
	}
	return f.root.Rename(f.rel(from), t)
}

func (f *rootFS) Remove(name string) error { return f.root.Remove(f.rel(name)) }

func (f *rootFS) Join(elem ...string) string { return path.Join(elem...) }

func (f *rootFS) TempFile(dir, prefix string) (billy.File, error) {
	for range 10 {
		var b [8]byte
		_, _ = rand.Read(b[:])
		name := path.Join(dir, prefix+hex.EncodeToString(b[:]))
		h, err := f.OpenFile(name, os.O_RDWR|os.O_CREATE|os.O_EXCL, 0o600)
		if errors.Is(err, fs.ErrExist) {
			continue
		}
		return h, err
	}
	return nil, errors.New("gitrepo: could not create a temporary file")
}

func (f *rootFS) ReadDir(name string) ([]os.FileInfo, error) {
	d, err := f.root.Open(f.rel(name))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	infos, err := d.Readdir(-1)
	if err != nil {
		return nil, err
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
	return infos, nil
}

func (f *rootFS) MkdirAll(name string, perm os.FileMode) error {
	p := f.rel(name)
	if p == "." {
		return nil
	}
	return f.root.MkdirAll(p, perm&os.ModePerm)
}

// Symlink creates a link whose target is only ever resolved inside the
// root (by this filesystem) or inside the sandbox.
func (f *rootFS) Symlink(target, link string) error {
	l := f.rel(link)
	if err := f.mkParent(l); err != nil {
		return err
	}
	return f.root.Symlink(target, l)
}

func (f *rootFS) Readlink(name string) (string, error) { return f.root.Readlink(f.rel(name)) }

func (f *rootFS) Chmod(name string, mode os.FileMode) error {
	return f.root.Chmod(f.rel(name), mode&os.ModePerm)
}

func (f *rootFS) Chroot(p string) (billy.Filesystem, error) {
	b := f.rel(p)
	if b == "." {
		b = ""
	}
	return &rootFS{root: f.root, base: b}, nil
}

func (f *rootFS) Root() string { return "/" + f.base }
