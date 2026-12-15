package backup

import (
	"archive/tar"
	"bufio"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// RestoreOptions says where a backup goes and what the restoring server
// holds.
type RestoreOptions struct {
	Driver, DSN                string
	LibraryRoot, WorkspaceRoot string
	DataKeys                   *seal.Keyring
	PepperCheck                string
}

// Restored is a finished restore; Store is open on the restored database.
type Restored struct {
	Header   Header
	Manifest Manifest
	Store    *store.Store
}

// ReadHeader decrypts a backup's header, to check it before restoring.
func ReadHeader(keys *seal.Keyring, f File) (*Header, error) {
	tr, _, err := openArchive(keys, f)
	if err != nil {
		return nil, err
	}
	return readHeader(tr)
}

func openArchive(keys *seal.Keyring, f File) (*tar.Reader, io.Closer, error) {
	st, err := keys.OpenStream(streamAAD, f, f.Size())
	if err != nil {
		if errors.Is(err, seal.ErrNoKey) || errors.Is(err, seal.ErrCorrupt) {
			return nil, nil, errors.New("the backup can't be decrypted: it was written with another backup key, or it was changed or cut short")
		}
		return nil, nil, err
	}
	gz, err := gzip.NewReader(bufio.NewReaderSize(st, 256<<10))
	if err != nil {
		return nil, nil, errors.New("the backup can't be read: it is not a backup of this server")
	}
	return tar.NewReader(gz), gz, nil
}

func readHeader(tr *tar.Reader) (*Header, error) {
	h, err := tr.Next()
	if err != nil || h.Name != "header.json" || h.Size > 1<<20 {
		return nil, errors.New("the backup can't be read: its header is missing")
	}
	var hdr Header
	if err := json.NewDecoder(tr).Decode(&hdr); err != nil {
		return nil, errors.New("the backup can't be read: its header is malformed")
	}
	if hdr.Format != formatVersion {
		return nil, fmt.Errorf("the backup's format %d isn't supported by this release", hdr.Format)
	}
	return &hdr, nil
}

// Restore checks that the backup fits this server, then restores it into
// an empty database and empty library and workspace directories. If it
// fails part way, drop the database and empty the directories before
// trying again.
func Restore(ctx context.Context, keys *seal.Keyring, f File, o RestoreOptions) (_ *Restored, err error) {
	tr, closer, err := openArchive(keys, f)
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	hdr, err := readHeader(tr)
	if err != nil {
		return nil, err
	}
	if hdr.SchemaVersion > store.SchemaVersion() {
		return nil, fmt.Errorf("the backup was written by a newer release (%s, schema %d): restore it with that release or a newer one", hdr.AppVersion, hdr.SchemaVersion)
	}
	if hdr.DataKeyID != "" && !o.DataKeys.HasKey(hdr.DataKeyID) {
		return nil, fmt.Errorf("the backup's data is encrypted with key %s, which this server doesn't hold: set encryption.key_env (or previous_key_envs) to that key", hdr.DataKeyID)
	}
	if hdr.PepperCheck != o.PepperCheck {
		return nil, errors.New("the backup was written with another token pepper: set auth.token_pepper_env to the pepper of the server that wrote it (API keys, sessions and the audit chain depend on it)")
	}
	roots := map[string]string{"library": o.LibraryRoot, "baselines": filepath.Join(o.WorkspaceRoot, ".baselines"), "workspaces": o.WorkspaceRoot}
	for _, dir := range []string{o.LibraryRoot, o.WorkspaceRoot} {
		if dir == "" {
			continue
		}
		if has, err := hasFiles(dir); err != nil {
			return nil, err
		} else if has {
			return nil, fmt.Errorf("%s already holds files: restore only into empty directories", dir)
		}
	}
	st, err := store.OpenForRestore(ctx, o.Driver, o.DSN, hdr.SchemaVersion)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			st.Close()
			err = fmt.Errorf("%w (the restore stopped part way: drop and recreate the database and empty the directories before trying again)", err)
		}
	}()
	got := Manifest{Tables: map[string]int64{}, Files: map[string]int64{}}
	opened := map[string]*os.Root{}
	defer func() {
		for _, r := range opened {
			r.Close()
		}
	}()
	root := func(area string) (*os.Root, error) {
		if r := opened[area]; r != nil {
			return r, nil
		}
		dir := roots[area]
		if dir == "" || (area != "library" && o.WorkspaceRoot == "") {
			return nil, fmt.Errorf("the backup holds %s files but no directory is configured for them", area)
		}
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return nil, err
		}
		r, err := os.OpenRoot(dir)
		if err != nil {
			return nil, err
		}
		opened[area] = r
		return r, nil
	}
	var want *Manifest
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the backup can't be read: %w", err)
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if want != nil {
			return nil, errors.New("the backup can't be read: entries follow its manifest")
		}
		switch {
		case h.Name == "manifest.json":
			want = &Manifest{}
			if err := json.NewDecoder(io.LimitReader(tr, 16<<20)).Decode(want); err != nil {
				return nil, errors.New("the backup can't be read: its manifest is malformed")
			}
		case strings.HasPrefix(h.Name, "db/"):
			if err := importChunk(ctx, st, tr, h, &got); err != nil {
				return nil, err
			}
		case strings.HasPrefix(h.Name, "files/"):
			parts := strings.SplitN(h.Name, "/", 3)
			if len(parts) != 3 {
				return nil, fmt.Errorf("the backup holds an unexpected entry %q", h.Name)
			}
			if _, known := roots[parts[1]]; !known {
				return nil, fmt.Errorf("the backup holds an unexpected entry %q", h.Name)
			}
			r, err := root(parts[1])
			if err != nil {
				return nil, err
			}
			if err := extract(r, parts[1], strings.TrimSuffix(parts[2], "/"), h, tr, &got); err != nil {
				return nil, fmt.Errorf("restore %s: %w", h.Name, err)
			}
		default:
			return nil, fmt.Errorf("the backup holds an unexpected entry %q", h.Name)
		}
	}
	if want == nil {
		return nil, errors.New("the backup is incomplete: its manifest is missing")
	}
	for t, n := range want.Tables {
		if got.Tables[t] != n {
			return nil, fmt.Errorf("the backup is incomplete: table %s has %d rows, expected %d", t, got.Tables[t], n)
		}
	}
	for a, n := range want.Files {
		if got.Files[a] != n {
			return nil, fmt.Errorf("the backup is incomplete: %d %s files, expected %d", got.Files[a], a, n)
		}
	}
	if err := st.FinishRestore(ctx); err != nil {
		return nil, err
	}
	ok = true
	got.Bytes, got.Skipped = want.Bytes, want.Skipped
	return &Restored{Header: *hdr, Manifest: got, Store: st}, nil
}

func importChunk(ctx context.Context, st *store.Store, tr *tar.Reader, h *tar.Header, got *Manifest) error {
	dec := json.NewDecoder(tr)
	dec.UseNumber()
	var head tableHead
	if err := dec.Decode(&head); err != nil || head.Table == "" || !strings.HasPrefix(h.Name, "db/"+head.Table+"/") {
		return fmt.Errorf("the backup can't be read: malformed entry %q", h.Name)
	}
	var batch [][]any
	for {
		var row []any
		err := dec.Decode(&row)
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("the backup can't be read: malformed entry %q", h.Name)
		}
		batch = append(batch, row)
		if len(batch) == 1000 {
			if err := st.ImportRows(ctx, head.Table, head.Columns, batch); err != nil {
				return err
			}
			got.Tables[head.Table] += int64(len(batch))
			batch = batch[:0]
		}
	}
	if err := st.ImportRows(ctx, head.Table, head.Columns, batch); err != nil {
		return err
	}
	got.Tables[head.Table] += int64(len(batch))
	return nil
}

// extract writes one archive entry through os.Root, which refuses paths
// (and symlinks) that lead outside the area's directory. Only workspaces
// hold directories and symlinks; set-id and sticky bits are dropped.
func extract(r *os.Root, area, p string, h *tar.Header, tr io.Reader, got *Manifest) error {
	rel, ok := cleanRel(p)
	if !ok {
		return errors.New("unsafe path")
	}
	tree := area == "workspaces"
	if tree && strings.HasPrefix(rel, ".") {
		// The workspace root's own dot entries (.baselines) aren't
		// workspaces.
		return errors.New("unexpected path")
	}
	if dir := filepath.Dir(rel); dir != "." {
		if err := r.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	switch h.Typeflag {
	case tar.TypeDir:
		if !tree {
			return errors.New("unexpected directory")
		}
		return r.MkdirAll(rel, fs.FileMode(h.Mode)&0o777|0o700)
	case tar.TypeSymlink:
		if !tree {
			return errors.New("unexpected symlink")
		}
		return r.Symlink(h.Linkname, rel)
	case tar.TypeReg:
		mode := fs.FileMode(0o600)
		if tree {
			mode = fs.FileMode(h.Mode)&0o777 | 0o600
		}
		f, err := r.OpenFile(rel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		if n != h.Size {
			return errors.New("short file")
		}
		got.Files[area]++
		return nil
	}
	return errors.New("unexpected entry type")
}

// hasFiles reports whether dir holds anything but empty directories.
func hasFiles(dir string) (bool, error) {
	found := false
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) && p == dir {
				return fs.SkipAll
			}
			return err
		}
		if !d.IsDir() {
			found = true
			return fs.SkipAll
		}
		return nil
	})
	return found, err
}
