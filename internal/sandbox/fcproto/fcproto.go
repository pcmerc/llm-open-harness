// Package fcproto is the host <-> guest protocol for the Firecracker sandbox.
//
// One connection carries one command:
//
//	host  -> guest: frame(JSON Request), frame(tar of workspace)
//	guest -> host:  frame(JSON Response), frame(tar of workspace after run)
//
// Frames are a 4-byte big-endian length followed by that many bytes, with a
// hard size cap. The guest is treated as hostile by the host: ExtractTar
// accepts only regular files and directories, confines every write to the
// workspace with os.Root, strips special permission bits, and enforces size
// and entry-count limits.
package fcproto

import (
	"archive/tar"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"time"
)

// VsockPort is where the guest agent listens.
const VsockPort = 1024

type Request struct {
	Command   string `json:"command"`
	TimeoutMS int64  `json:"timeout_ms"`
	MaxOutput int    `json:"max_output"`
}

type Response struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

// Limits bound what a peer may send.
type Limits struct {
	MaxFrame   int64 // bytes per frame
	MaxEntries int   // tar entries
}

var DefaultLimits = Limits{MaxFrame: 256 << 20, MaxEntries: 100_000}

func WriteFrame(w io.Writer, b []byte) error {
	var hdr [4]byte
	if uint64(len(b)) > 0xFFFFFFFF {
		return errors.New("fcproto: frame too large")
	}
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

func ReadFrame(r io.Reader, max int64) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int64(binary.BigEndian.Uint32(hdr[:]))
	if n > max {
		return nil, fmt.Errorf("fcproto: frame of %d bytes exceeds limit %d", n, max)
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

func WriteJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, b)
}

func ReadJSON(r io.Reader, max int64, v any) error {
	b, err := ReadFrame(r, max)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// TarDir archives regular files and directories under root (symlinks and
// special files are skipped). It returns the archive and the set of file
// paths included. maxBytes bounds the total archive size.
func TarDir(root *os.Root, maxBytes int64) ([]byte, map[string]bool, error) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	files := map[string]bool{}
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
			if int64(buf.Len())+info.Size() > maxBytes {
				return fmt.Errorf("fcproto: workspace exceeds %d bytes", maxBytes)
			}
			if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeReg, Name: p, Mode: int64(info.Mode().Perm() & 0o777), Size: info.Size(), ModTime: info.ModTime()}); err != nil {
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
		return nil, nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), files, nil
}

// cleanName validates a tar entry name and returns it relative and clean.
func cleanName(name string) (string, error) {
	if name == "" || strings.ContainsRune(name, 0) || strings.HasPrefix(name, "/") || strings.Contains(name, `\`) {
		return "", fmt.Errorf("fcproto: illegal tar entry %q", name)
	}
	c := path.Clean(name)
	if c == "." || c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("fcproto: tar entry %q escapes the workspace", name)
	}
	return c, nil
}

// ExtractTar unpacks an untrusted archive into root and returns the set of
// regular files written. Anything other than files and directories is
// rejected.
func ExtractTar(root *os.Root, data []byte, lim Limits) (map[string]bool, error) {
	tr := tar.NewReader(bytes.NewReader(data))
	files := map[string]bool{}
	var total int64
	for n := 0; ; n++ {
		if n >= lim.MaxEntries {
			return nil, errors.New("fcproto: too many tar entries")
		}
		h, err := tr.Next()
		if err == io.EOF {
			return files, nil
		}
		if err != nil {
			return nil, err
		}
		name, err := cleanName(h.Name)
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
			if h.Size < 0 || total > lim.MaxFrame {
				return nil, errors.New("fcproto: archive content too large")
			}
			if dir := path.Dir(name); dir != "." {
				if err := root.MkdirAll(dir, 0o755); err != nil {
					return nil, err
				}
			}
			// Never write through an existing symlink or into a directory.
			if fi, err := root.Lstat(name); err == nil && !fi.Mode().IsRegular() {
				if err := root.RemoveAll(name); err != nil {
					return nil, err
				}
			}
			perm := fs.FileMode(h.Mode) & 0o755 // strip setuid/setgid/sticky and world-write
			f, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm|0o600)
			if err != nil {
				return nil, err
			}
			_, err = io.CopyN(f, tr, h.Size)
			cerr := f.Close()
			if err != nil {
				return nil, err
			}
			if cerr != nil {
				return nil, cerr
			}
			_ = root.Chmod(name, perm|0o600)
			files[name] = true
		default:
			return nil, fmt.Errorf("fcproto: tar entry %q has disallowed type %q", h.Name, h.Typeflag)
		}
	}
}

// Sync replaces root's contents with an archive returned by the guest:
// files present before (sent) but missing from the archive are deleted.
func Sync(root *os.Root, data []byte, sent map[string]bool, lim Limits) error {
	got, err := ExtractTar(root, data, lim)
	if err != nil {
		return err
	}
	for p := range sent {
		if !got[p] {
			if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// Deadline converts a request timeout to a duration with a sane default.
func (r Request) Deadline() time.Duration {
	if r.TimeoutMS <= 0 {
		return 2 * time.Minute
	}
	return time.Duration(r.TimeoutMS) * time.Millisecond
}
