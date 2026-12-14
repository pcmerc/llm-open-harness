package server

// The library holds each user's saved prompts and files. Files are kept on
// disk under library.root/<user id>/<item id>, written atomically through
// os.Root, and served only as attachments.

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func (s *Server) loadLibraryItem(w http.ResponseWriter, r *http.Request, allPerm auth.Permission) (*store.LibraryItem, bool) {
	return owned(s, w, r, "library item", allPerm, func(id string) (*store.LibraryItem, error) { return s.Store.GetLibraryItem(r.Context(), id) },
		func(it *store.LibraryItem) string { return it.UserID })
}

// libraryDir opens the caller's (or owner's) library directory.
func (s *Server) libraryDir(userID string) (*os.Root, error) {
	if len(userID) != 32 || strings.Trim(userID, "0123456789abcdef") != "" {
		return nil, errors.New("invalid user id")
	}
	if err := os.MkdirAll(s.Cfg.Library.Root, 0o750); err != nil {
		return nil, err
	}
	base, err := os.OpenRoot(s.Cfg.Library.Root)
	if err != nil {
		return nil, err
	}
	defer base.Close()
	if err := base.MkdirAll(userID, 0o750); err != nil {
		return nil, err
	}
	return base.OpenRoot(userID)
}

// fileName validates a library file's display name (a single path element).
func fileName(n string) (string, bool) {
	n = strings.TrimSpace(n)
	if n == "" || n == "." || n == ".." || strings.ContainsAny(n, "/\\\x00") || !textOK(n, 255) {
		return "", false
	}
	return n, true
}

func (s *Server) libraryRoom(w http.ResponseWriter, r *http.Request, uid string) bool {
	n, err := s.Store.CountLibrary(r.Context(), uid)
	if err != nil {
		s.internal(w, r, err)
		return false
	}
	if n >= s.Cfg.Library.MaxItems {
		writeErr(w, 400, "library is full; delete items first")
		return false
	}
	return true
}

func (s *Server) listLibrary(w http.ResponseWriter, r *http.Request) {
	kind := r.URL.Query().Get("kind")
	if kind != "" && kind != store.LibraryPrompt && kind != store.LibraryFile {
		writeErr(w, 400, "kind must be prompt or file")
		return
	}
	items, err := s.Store.ListLibrary(r.Context(), principal(r).User.ID, kind)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, items)
}

type promptInput struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	Content     *string `json:"content"`
}

func applyPrompt(it *store.LibraryItem, in promptInput) string {
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" || !textOK(n, 120) {
			return "name is required (max 120 bytes)"
		}
		it.Name = n
	}
	if in.Description != nil {
		if !textOK(*in.Description, 2000) {
			return "description too long"
		}
		it.Description = *in.Description
	}
	if in.Content != nil {
		if strings.TrimSpace(*in.Content) == "" || !textOK(*in.Content, 100_000) {
			return "prompt text is required (max 100 KB)"
		}
		it.Content = *in.Content
	}
	return ""
}

func (s *Server) createPrompt(w http.ResponseWriter, r *http.Request) {
	var in promptInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.Name == nil || in.Content == nil {
		writeErr(w, 400, "name and content are required")
		return
	}
	uid := principal(r).User.ID
	if !s.libraryRoom(w, r, uid) {
		return
	}
	it := &store.LibraryItem{UserID: uid, Kind: store.LibraryPrompt}
	if msg := applyPrompt(it, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.CreateLibraryItem(r.Context(), it); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "library.create", it.ID, map[string]any{"kind": it.Kind, "name": it.Name})
	writeJSON(w, 201, it)
}

func (s *Server) updateLibraryItem(w http.ResponseWriter, r *http.Request) {
	it, ok := s.loadLibraryItem(w, r, "")
	if !ok {
		return
	}
	var in promptInput
	if !readJSON(w, r, &in) {
		return
	}
	if it.Kind == store.LibraryFile {
		if in.Content != nil {
			writeErr(w, 400, "file content can't be edited here; upload a new file")
			return
		}
		if in.Name != nil {
			n, ok := fileName(*in.Name)
			if !ok {
				writeErr(w, 400, "invalid file name")
				return
			}
			in.Name = &n
		}
	}
	if msg := applyPrompt(it, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.UpdateLibraryItem(r.Context(), it); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "library.update", it.ID, nil)
	writeJSON(w, 200, it)
}

func (s *Server) deleteLibraryItem(w http.ResponseWriter, r *http.Request) {
	it, ok := s.loadLibraryItem(w, r, "")
	if !ok {
		return
	}
	if err := s.Store.DeleteLibraryItem(r.Context(), it.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	if it.Kind == store.LibraryFile {
		if dir, err := s.libraryDir(it.UserID); err == nil {
			_ = dir.Remove(it.ID)
			dir.Close()
		}
	}
	s.audit(r, "library.delete", it.ID, map[string]any{"kind": it.Kind, "name": it.Name})
	w.WriteHeader(204)
}

// storeLibraryFile writes body as a new library file for uid.
func (s *Server) storeLibraryFile(r *http.Request, uid, name, desc string, body io.Reader) (*store.LibraryItem, error) {
	dir, err := s.libraryDir(uid)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	it := &store.LibraryItem{ID: store.NewID(), UserID: uid, Kind: store.LibraryFile, Name: name, Description: desc}
	h := sha256.New()
	// The size limit and hash apply to the plaintext; with encryption on,
	// the file is sealed as it is written.
	keys := s.Store.Keys
	plain := &countingReader{r: io.TeeReader(io.LimitReader(body, s.Cfg.Library.MaxFileBytes+1), h)}
	if _, err := archive.WriteFile(dir, it.ID, keys.EncryptReader(libraryAAD(uid, it.ID), plain), 0o600,
		keys.SealedStreamSize(s.Cfg.Library.MaxFileBytes)); err != nil {
		return nil, err
	}
	if plain.n > s.Cfg.Library.MaxFileBytes {
		_ = dir.Remove(it.ID)
		return nil, archive.ErrTooLarge
	}
	it.Size, it.SHA256 = plain.n, hex.EncodeToString(h.Sum(nil))
	if err := s.Store.CreateLibraryItem(r.Context(), it); err != nil {
		_ = dir.Remove(it.ID)
		return nil, err
	}
	return it, nil
}

// uploadLibraryFile stores the raw request body as a library file.
func (s *Server) uploadLibraryFile(w http.ResponseWriter, r *http.Request) {
	name, ok := fileName(r.URL.Query().Get("name"))
	if !ok {
		writeErr(w, 400, "?name= must be a file name without slashes")
		return
	}
	uid := principal(r).User.ID
	if !s.libraryRoom(w, r, uid) {
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferWindow))
	it, err := s.storeLibraryFile(r, uid, name, "", r.Body)
	if err != nil {
		if errors.Is(err, archive.ErrTooLarge) || isMaxBytes(err) {
			writeErr(w, 413, "file exceeds the library size limit")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "library.upload", it.ID, map[string]any{"name": it.Name, "bytes": it.Size})
	writeJSON(w, 201, it)
}

func (s *Server) downloadLibraryFile(w http.ResponseWriter, r *http.Request) {
	it, ok := s.loadLibraryItem(w, r, "")
	if !ok {
		return
	}
	if it.Kind != store.LibraryFile {
		writeErr(w, 400, "not a file")
		return
	}
	dir, err := s.libraryDir(it.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer dir.Close()
	f, info, st, err := s.openLibraryFile(dir, it)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fsError(w, err)
			return
		}
		s.internal(w, r, err)
		return
	}
	defer f.Close()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(transferWindow))
	s.audit(r, "library.download", it.ID, nil)
	attachmentHeaders(w, it.Name, "application/octet-stream")
	http.ServeContent(w, r, "", info.ModTime(), st)
}

// saveToLibrary copies a workspace file into the caller's library.
func (s *Server) saveToLibrary(w http.ResponseWriter, r *http.Request) {
	var in struct {
		SessionID   string `json:"session_id"`
		Path        string `json:"path"`
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	p := principal(r)
	sess, err := s.Store.GetSession(r.Context(), in.SessionID)
	if err != nil || (sess.UserID != p.User.ID && !p.Can(auth.PermSessionReadAll)) {
		writeErr(w, 404, "session not found")
		return
	}
	src, err := archive.CleanName(in.Path)
	if err != nil {
		writeErr(w, 400, "invalid path")
		return
	}
	name := in.Name
	if name == "" {
		name = path.Base(src)
	}
	name, ok := fileName(name)
	if !ok || !textOK(in.Description, 2000) {
		writeErr(w, 400, "invalid name or description")
		return
	}
	if !s.libraryRoom(w, r, p.User.ID) {
		return
	}
	root, _, err := s.Runner.Workspace(sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer root.Close()
	f, err := root.Open(src)
	if err != nil {
		fsError(w, err)
		return
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		writeErr(w, 400, "not a regular file")
		return
	}
	it, err := s.storeLibraryFile(r, p.User.ID, name, in.Description, f)
	if err != nil {
		if errors.Is(err, archive.ErrTooLarge) {
			writeErr(w, 413, "file exceeds the library size limit")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "library.save_from_session", it.ID, map[string]any{"session": sess.ID, "path": src, "bytes": it.Size})
	writeJSON(w, 201, it)
}

// copyToSession copies a library file into a session's workspace.
func (s *Server) copyToSession(w http.ResponseWriter, r *http.Request) {
	it, ok := s.loadLibraryItem(w, r, "")
	if !ok {
		return
	}
	if it.Kind != store.LibraryFile {
		writeErr(w, 400, "not a file")
		return
	}
	var in struct {
		SessionID string `json:"session_id"`
		Path      string `json:"path"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	p := principal(r)
	sess, err := s.Store.GetSession(r.Context(), in.SessionID)
	if err != nil || (sess.UserID != p.User.ID && !p.Can(auth.PermSessionAdminAll)) {
		writeErr(w, 404, "session not found")
		return
	}
	if !p.Can(auth.PermSessionRunOwn) {
		writeErr(w, 403, "forbidden")
		return
	}
	dst := in.Path
	if dst == "" {
		dst = it.Name
	}
	dst, err = archive.CleanName(dst)
	if err != nil {
		writeErr(w, 400, "invalid path")
		return
	}
	release, ok := s.holdWorkspace(w, r, sess)
	if !ok {
		return
	}
	defer release()
	lib, err := s.libraryDir(it.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer lib.Close()
	f, _, st, err := s.openLibraryFile(lib, it)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			fsError(w, err)
			return
		}
		s.internal(w, r, err)
		return
	}
	defer f.Close()
	root, _, err := s.Runner.Workspace(sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	defer root.Close()
	n, err := archive.WriteFile(root, dst, st, 0o644, s.Cfg.Library.MaxFileBytes)
	if err != nil {
		fsError(w, err)
		return
	}
	s.foldIntoBaseline(sess.ID, root, []string{dst})
	s.audit(r, "library.copy_to_session", it.ID, map[string]any{"session": sess.ID, "path": dst, "bytes": n})
	writeJSON(w, 201, map[string]any{"path": dst, "size": n})
}

// foldIntoBaseline records user-supplied files so they don't appear as the
// agent's changes.
func (s *Server) foldIntoBaseline(sid string, root *os.Root, paths []string) {
	if s.Runner.Changes != nil {
		_ = s.Runner.Changes.Update(sid, root, paths)
	}
}

// libraryAAD binds a sealed library file to its owner and item.
func libraryAAD(uid, id string) string { return "library|" + uid + "|" + id }

// openLibraryFile opens a library item's bytes, decrypting them when they
// are sealed. A sealed file that fails authentication is an error, never
// served.
func (s *Server) openLibraryFile(dir *os.Root, it *store.LibraryItem) (*os.File, fs.FileInfo, seal.Stream, error) {
	f, err := dir.Open(it.ID)
	if err != nil {
		return nil, nil, nil, err
	}
	info, err := f.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = errors.New("library: not a regular file")
	}
	var st seal.Stream
	if err == nil {
		st, err = s.Store.Keys.OpenStream(libraryAAD(it.UserID, it.ID), f, info.Size())
	}
	if err == nil && seal.IsSealedStream(f) {
		// Authenticate every chunk before anything is sent, so a damaged
		// file is an error rather than a cut-off 200 response.
		if _, err = io.Copy(io.Discard, st); err == nil {
			_, err = st.Seek(0, io.SeekStart)
		}
	}
	if err != nil {
		f.Close()
		return nil, nil, nil, err
	}
	return f, info, st, nil
}

type countingReader struct {
	r io.Reader
	n int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n += int64(n)
	return n, err
}
