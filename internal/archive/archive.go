// Package archive moves workspace trees in and out as tar streams.
//
// Archives coming in are untrusted (a user upload, or a Firecracker guest's
// output). Extraction therefore goes through os.Root, accepts only regular
// files and directories, rejects absolute, "..", backslash and NUL names,
// never writes through an existing symlink, strips setuid/setgid/sticky and
// world-write bits, and enforces byte and entry limits.
package archive

import (
	"archive/tar"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
)

// Limits bound an extraction.
type Limits struct {
	MaxBytes   int64 // total regular-file content
	MaxEntries int
}

// ErrTooLarge is returned when a size limit is exceeded.
var ErrTooLarge = errors.New("archive: size limit exceeded")

// WriteTar streams regular files and directories under root to w. Symlinks
// and special files are skipped, so a workspace symlink can never pull in
// content from outside it. It returns the set of file paths written.
func WriteTar(w io.Writer, root *os.Root, maxBytes int64) (map[string]bool, error) {
	tw := tar.NewWriter(w)
	files := map[string]bool{}
	var total int64
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
			return tw.WriteHeader(&tar.Header{Typeflag: tar.TypeDir, Name: p + "/", Mode: 0o755, ModTime: info.ModTime()})
		case info.Mode().IsRegular():
			total += info.Size()
			if total > maxBytes {
				return fmt.Errorf("%w: workspace exceeds %d bytes", ErrTooLarge, maxBytes)
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Mode: int64(info.Mode().Perm() & 0o777),
				Size: info.Size(), ModTime: info.ModTime()}); err != nil {
				return err
			}
			f, err := root.Open(p)
			if err != nil {
				return err
			}
			defer f.Close()
			if _, err := io.CopyN(tw, f, info.Size()); err != nil {
				return err
			}
			files[p] = true
		}
		return nil // symlinks, devices, sockets: skipped
	})
	if err != nil {
		return nil, err
	}
	return files, tw.Close()
}

// CleanName validates a relative slash-separated path and returns it clean.
func CleanName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.HasPrefix(name, "/") || strings.Contains(name, `\`) {
		return "", fmt.Errorf("archive: illegal path %q", name)
	}
	c := path.Clean(name)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("archive: path %q escapes the workspace", name)
	}
	return c, nil
}

// WriteFile creates or replaces name under root from r (at most maxBytes),
// creating parent directories. The content is written to a new temporary file
// that is then renamed into place, so an existing symlink or hard link at name
// is replaced rather than written through, and a failed write leaves any
// previous file intact.
func WriteFile(root *os.Root, name string, r io.Reader, perm fs.FileMode, maxBytes int64) (int64, error) {
	dir := path.Dir(name)
	if dir != "." {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return 0, err
		}
	}
	if fi, err := root.Lstat(name); err == nil && fi.IsDir() {
		if err := root.RemoveAll(name); err != nil {
			return 0, err
		}
	}
	perm = perm&0o755 | 0o600 // strip setuid/setgid/sticky and world-write
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	tmp := path.Join(dir, ".upload-"+hex.EncodeToString(rnd[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return 0, err
	}
	n, err := io.Copy(f, io.LimitReader(r, maxBytes+1))
	cerr := f.Close()
	if err == nil && n > maxBytes {
		err = ErrTooLarge
	}
	if err == nil {
		err = cerr
	}
	if err == nil {
		err = root.Chmod(tmp, perm)
	}
	if err == nil {
		err = root.Rename(tmp, name)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return 0, err
	}
	return n, nil
}

// Extract unpacks an untrusted tar stream into root and returns the set of
// regular files written.
func Extract(root *os.Root, r io.Reader, lim Limits) (map[string]bool, error) {
	tr := tar.NewReader(r)
	files := map[string]bool{}
	var total int64
	for n := 0; ; n++ {
		if n >= lim.MaxEntries {
			return nil, errors.New("archive: too many entries")
		}
		h, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		name, err := CleanName(h.Name)
		if err != nil {
			return nil, err
		}
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return nil, err
			}
		case tar.TypeReg:
			total += h.Size
			if h.Size < 0 || total > lim.MaxBytes {
				return nil, ErrTooLarge
			}
			if _, err := WriteFile(root, name, tr, fs.FileMode(h.Mode), h.Size); err != nil {
				return nil, err
			}
			files[name] = true
		default:
			return nil, fmt.Errorf("archive: entry %q has disallowed type %q", h.Name, h.Typeflag)
		}
	}
}
