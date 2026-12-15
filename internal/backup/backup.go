// Package backup writes and restores encrypted backups of a deployment:
// the database (as portable rows, so it can move between SQLite,
// PostgreSQL and MySQL), the library, the change baselines and,
// optionally, the coding-session workspaces.
//
// A backup is a tar.gz stream encrypted with the backup key (seal's
// chunked AES-GCM stream, authenticated to the last byte). Data that was
// already sealed with the data key stays sealed inside it, so restoring
// needs both keys, and the same token pepper.
package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/version"
)

const (
	formatVersion = 1
	streamAAD     = "llm-open-harness backup v1"
	// chunkBytes is how much of a table is buffered before it is written
	// as one archive entry.
	chunkBytes = 8 << 20
)

// Header opens every backup: what wrote it and what restoring needs.
type Header struct {
	Format        int       `json:"format"`
	Name          string    `json:"name"`
	CreatedAt     time.Time `json:"created_at"`
	AppVersion    string    `json:"app_version"`
	Driver        string    `json:"driver"`
	SchemaVersion int       `json:"schema_version"`
	// DataKeyID is the encryption key sealed data was written with ("" when
	// encryption at rest is off); the restoring server must hold it.
	DataKeyID string `json:"data_key_id,omitempty"`
	// PepperCheck tells whether the restoring server has the same token
	// pepper (API keys and the audit chain depend on it) without
	// revealing it.
	PepperCheck string `json:"pepper_check"`
	Workspaces  bool   `json:"workspaces"`
}

// Manifest closes every backup: what it holds, checked on restore.
type Manifest struct {
	Tables map[string]int64 `json:"tables"`
	Files  map[string]int64 `json:"files"`
	Bytes  int64            `json:"file_bytes"`
	// Skipped counts files left out because they vanished, couldn't be
	// read or changed type while being copied.
	Skipped int64 `json:"skipped,omitempty"`
}

// PepperCheck derives a short check value from the token pepper.
func PepperCheck(pepper []byte) string {
	m := hmac.New(sha256.New, store.AuditChainKey(pepper))
	m.Write([]byte("backup pepper check"))
	return hex.EncodeToString(m.Sum(nil)[:8])
}

// NewKeyring reads the backup key from backup.key_env.
func NewKeyring(c config.Backup) (*seal.Keyring, error) {
	v := os.Getenv(c.KeyEnv)
	if v == "" {
		// Name the setting, never its value: a key pasted there by mistake
		// must not reach the logs.
		return nil, errors.New("backup: the variable named by backup.key_env is empty")
	}
	raw, err := seal.ParseKey(v)
	if err != nil {
		return nil, fmt.Errorf("backup: the variable named by backup.key_env: %w", err)
	}
	return seal.New(raw)
}

// NewTarget builds the configured target.
func NewTarget(c config.Backup) (Target, error) {
	if c.S3.Bucket != "" {
		return NewS3(c.S3)
	}
	if c.Dir != "" {
		return &Dir{Path: c.Dir}, nil
	}
	return nil, errors.New("backup: set backup.dir or backup.s3")
}

// Service takes backups.
type Service struct {
	Store  *store.Store
	Keys   *seal.Keyring // the backup key
	Target Target
	// DataKeys is the encryption-at-rest keyring (nil when off).
	DataKeys    *seal.Keyring
	PepperCheck string
	// LibraryRoot and WorkspaceRoot are library.root and
	// sandbox.workspace_root; baselines live in WorkspaceRoot/.baselines.
	LibraryRoot, WorkspaceRoot string
	IncludeWorkspaces          bool
	KeepLast, KeepDays         int
	Now                        func() time.Time
}

// Result describes a backup that was stored.
type Result struct {
	Name     string   `json:"name"`
	Bytes    int64    `json:"bytes"`
	Manifest Manifest `json:"manifest"`
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// NewName picks the name of a backup taken now.
func (s *Service) NewName() string { return newName(s.now()) }

// Create writes a backup called name (from NewName) to the target.
func (s *Service) Create(ctx context.Context, name string) (*Result, error) {
	hdr := Header{Format: formatVersion, Name: name, CreatedAt: s.now().UTC(), AppVersion: version.String(),
		Driver: s.Store.Dialect(), DataKeyID: s.DataKeys.KeyID(), PepperCheck: s.PepperCheck, Workspaces: s.IncludeWorkspaces}
	pr, pw := io.Pipe()
	var man Manifest
	done := make(chan error, 1)
	go func() {
		err := s.write(ctx, pw, &hdr, &man)
		pw.CloseWithError(err)
		done <- err
	}()
	n, err := s.Target.Put(ctx, name, s.Keys.EncryptReader(streamAAD, pr))
	pr.CloseWithError(errors.New("backup: upload stopped"))
	werr := <-done
	if werr != nil {
		return nil, werr
	}
	if err != nil {
		return nil, err
	}
	return &Result{Name: name, Bytes: n, Manifest: man}, nil
}

func (s *Service) write(ctx context.Context, w io.Writer, hdr *Header, man *Manifest) error {
	gz, _ := gzip.NewWriterLevel(w, gzip.BestSpeed)
	tw := tar.NewWriter(gz)
	*man = Manifest{Tables: map[string]int64{}, Files: map[string]int64{}}
	snap, err := s.Store.Snapshot(ctx)
	if err != nil {
		return err
	}
	hdr.SchemaVersion = snap.Version
	if err := putJSON(tw, "header.json", hdr); err != nil {
		snap.Close()
		return err
	}
	for _, t := range store.BackupTables(snap.Version) {
		if err := s.writeTable(ctx, tw, snap, t, man); err != nil {
			snap.Close()
			return fmt.Errorf("backup table %s: %w", t, err)
		}
	}
	snap.Close()
	areas := []struct {
		name, root string
		tree       bool // keep directories and symlinks
	}{
		{"library", s.LibraryRoot, false},
		{"baselines", filepath.Join(s.WorkspaceRoot, ".baselines"), false},
	}
	if s.IncludeWorkspaces {
		areas = append(areas, struct {
			name, root string
			tree       bool
		}{"workspaces", s.WorkspaceRoot, true})
	}
	for _, a := range areas {
		if a.root == "" || (a.name == "baselines" && s.WorkspaceRoot == "") {
			continue
		}
		if err := s.writeFiles(ctx, tw, a.name, a.root, a.tree, man); err != nil {
			return fmt.Errorf("backup %s: %w", a.name, err)
		}
	}
	if err := putJSON(tw, "manifest.json", man); err != nil {
		return err
	}
	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

func putJSON(tw *tar.Writer, name string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return putBytes(tw, name, b)
}

func putBytes(tw *tar.Writer, name string, b []byte) error {
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(b)), Typeflag: tar.TypeReg, ModTime: time.Unix(0, 0)}); err != nil {
		return err
	}
	_, err := tw.Write(b)
	return err
}

// tableHead starts each chunk of a table: its column names.
type tableHead struct {
	Table   string   `json:"table"`
	Columns []string `json:"columns"`
}

func (s *Service) writeTable(ctx context.Context, tw *tar.Writer, snap *store.Snapshot, table string, man *Manifest) error {
	var buf bytes.Buffer
	var head []byte
	var part int
	var rows, pending int64
	flush := func() error {
		part++
		err := putBytes(tw, fmt.Sprintf("db/%s/%06d.jsonl", table, part), buf.Bytes())
		buf.Reset()
		buf.Write(head)
		pending = 0
		return err
	}
	enc := json.NewEncoder(&buf)
	err := snap.Rows(ctx, table, func(cols []string) error {
		var err error
		head, err = json.Marshal(tableHead{table, cols})
		head = append(head, '\n')
		buf.Write(head)
		return err
	}, func(vals []any) error {
		if err := enc.Encode(vals); err != nil {
			return err
		}
		rows++
		pending++
		if buf.Len() >= chunkBytes {
			return flush()
		}
		return ctx.Err()
	})
	if err != nil {
		return err
	}
	if pending > 0 {
		if err := flush(); err != nil {
			return err
		}
	}
	man.Tables[table] = rows
	return nil
}

// writeFiles adds the files under root. Paths are opened through os.Root
// and checked to be the file that was listed, so a symlink swapped in
// while the backup runs (a workspace is writable by sandboxed commands)
// can't pull in a file from elsewhere.
func (s *Service) writeFiles(ctx context.Context, tw *tar.Writer, area, root string, tree bool, man *Manifest) error {
	r, err := os.OpenRoot(root)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer r.Close()
	skip := func(p string, why error) {
		man.Skipped++
		slog.Warn("backup: file skipped", "area", area, "path", p, "err", why)
	}
	return fs.WalkDir(r.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == "." {
				return err
			}
			skip(p, err)
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if p == "." {
			return nil
		}
		// Workspaces: the workspace root's own dot entries (.baselines,
		// .skill-runs) are not workspaces.
		if tree && !strings.Contains(p, "/") && strings.HasPrefix(p, ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		name := "files/" + area + "/" + p
		info, err := d.Info()
		if err != nil {
			skip(p, err)
			return nil
		}
		switch {
		case d.IsDir():
			if tree {
				return tw.WriteHeader(&tar.Header{Name: name + "/", Typeflag: tar.TypeDir, Mode: int64(info.Mode().Perm()), ModTime: info.ModTime()})
			}
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			if !tree {
				return nil // the library and baselines hold no links
			}
			target, err := r.Readlink(p)
			if err != nil {
				skip(p, err)
				return nil
			}
			return tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target, Mode: 0o777, ModTime: info.ModTime()})
		case d.Type().IsRegular():
			return s.writeFile(tw, r, p, name, info, man, skip)
		}
		return nil
	})
}

func (s *Service) writeFile(tw *tar.Writer, r *os.Root, p, name string, listed fs.FileInfo, man *Manifest, skip func(string, error)) error {
	f, err := r.Open(p)
	if err != nil {
		skip(p, err)
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || !os.SameFile(listed, fi) {
		skip(p, errors.New("the file changed while being backed up"))
		return nil
	}
	size := fi.Size()
	if err := tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: int64(fi.Mode().Perm()), Size: size, ModTime: fi.ModTime()}); err != nil {
		return err
	}
	n, err := io.Copy(tw, io.LimitReader(f, size))
	if err != nil && !errors.Is(err, io.EOF) {
		// A read error mid-file: the entry is already started, so it is
		// padded below and counted as skipped.
		skip(p, err)
	}
	if n < size {
		// Shrank while being read: pad to the size the entry announced.
		if _, err := io.CopyN(tw, zeros{}, size-n); err != nil {
			return err
		}
	}
	man.Files[strings.SplitN(name, "/", 3)[1]]++
	man.Bytes += size
	return nil
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) { clear(p); return len(p), nil }

// Prune deletes old backups: a backup is kept while it is among the
// newest keep_last or younger than keep_days (whichever are set), and the
// newest is always kept. It returns the names it deleted.
func (s *Service) Prune(ctx context.Context) ([]string, error) {
	if d, ok := s.Target.(*Dir); ok {
		d.cleanPartials(24 * time.Hour)
	}
	if s.KeepLast <= 0 && s.KeepDays <= 0 {
		return nil, nil
	}
	objs, err := s.Target.List(ctx)
	if err != nil {
		return nil, err
	}
	cutoff := s.now().Add(-time.Duration(s.KeepDays) * 24 * time.Hour)
	var deleted []string
	for i, o := range objs {
		keep := i == 0 || (s.KeepLast > 0 && i < s.KeepLast) || (s.KeepDays > 0 && o.Time.After(cutoff))
		if keep {
			continue
		}
		if err := s.Target.Delete(ctx, o.Name); err != nil {
			return deleted, err
		}
		deleted = append(deleted, o.Name)
	}
	return deleted, nil
}

func randBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// cleanRel checks an archive path and returns it in OS form.
func cleanRel(p string) (string, bool) {
	if p == "" || strings.Contains(p, "\\") || path.Clean(p) != p {
		return "", false
	}
	rel := filepath.FromSlash(p)
	return rel, filepath.IsLocal(rel)
}
