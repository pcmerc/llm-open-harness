package server

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/seal"
)

// LibraryReencryptStats counts what ReencryptLibrary did.
type LibraryReencryptStats struct {
	Files     int // library files visited
	Rewritten int // files re-sealed with the current key
	Skipped   int // files no configured key can read
}

func isID(s string) bool {
	return len(s) == 32 && strings.Trim(s, "0123456789abcdef") == ""
}

// ReencryptLibrary seals every library file under root (<root>/<user id>/
// <item id>) that is plaintext or sealed with an older key with the current
// key. Each file is replaced atomically; names that aren't ids (temporary
// uploads, anything foreign) are left alone.
func ReencryptLibrary(ctx context.Context, root string, keys *seal.Keyring) (LibraryReencryptStats, error) {
	var st LibraryReencryptStats
	if keys == nil {
		return st, errors.New("library: no encryption key configured")
	}
	base, err := os.OpenRoot(root)
	if errors.Is(err, fs.ErrNotExist) {
		return st, nil
	}
	if err != nil {
		return st, err
	}
	defer base.Close()
	users, err := fs.ReadDir(base.FS(), ".")
	if err != nil {
		return st, err
	}
	for _, u := range users {
		if !u.IsDir() || !isID(u.Name()) {
			continue
		}
		dir, err := base.OpenRoot(u.Name())
		if err != nil {
			return st, err
		}
		err = reencryptUserLibrary(ctx, dir, u.Name(), keys, &st)
		dir.Close()
		if err != nil {
			return st, err
		}
	}
	return st, nil
}

func reencryptUserLibrary(ctx context.Context, dir *os.Root, uid string, keys *seal.Keyring, st *LibraryReencryptStats) error {
	items, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !e.Type().IsRegular() || !isID(e.Name()) {
			continue
		}
		st.Files++
		done, err := reencryptLibraryFile(dir, uid, e.Name(), keys)
		switch {
		case errors.Is(err, seal.ErrNoKey) || errors.Is(err, seal.ErrCorrupt):
			st.Skipped++
		case err != nil:
			return err
		case done:
			st.Rewritten++
		}
	}
	return nil
}

func reencryptLibraryFile(dir *os.Root, uid, id string, keys *seal.Keyring) (bool, error) {
	f, err := dir.Open(id)
	if err != nil {
		return false, err
	}
	defer f.Close()
	if keys.CurrentStream(f) {
		return false, nil
	}
	info, err := f.Stat()
	if err != nil {
		return false, err
	}
	aad := libraryAAD(uid, id)
	plain, err := keys.OpenStream(aad, f, info.Size())
	if err != nil {
		return false, err
	}
	if _, err := archive.WriteFile(dir, id, keys.EncryptReader(aad, plain), 0o600, keys.SealedStreamSize(plain.Size())); err != nil {
		return false, err
	}
	return true, nil
}
