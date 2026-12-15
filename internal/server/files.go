package server

// Workspace file transfer.
//
// Workspace contents are written by the agent and are therefore untrusted.
// Every path goes through archive.CleanName and os.Root, so "..", absolute
// paths and symlinks that point outside the workspace fail at the syscall
// level; downloads only ever serve regular files. Downloads are sent as
// attachments with a generic content type and a sandboxing CSP, so a file
// such as evil.html can never run as a page on this origin. Writes are
// refused while a run is active, are size-capped, and are audited, as are
// downloads.

import (
	"compress/gzip"
	"errors"
	"io"
	"io/fs"
	"mime"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

const (
	maxListEntries = 5000
	maxArchiveEnts = 100_000
	transferWindow = 30 * time.Minute
)

type fileEntry struct {
	Name     string    `json:"name"`
	Path     string    `json:"path"`
	Type     string    `json:"type"` // file | dir | other
	Size     int64     `json:"size"`
	Modified time.Time `json:"modified"`
}

// workspacePath validates ?path=, a workspace-relative path. Empty, "." or
// "/" means the workspace root; other absolute paths are rejected rather than
// silently reinterpreted.
func workspacePath(r *http.Request, param string) (string, error) {
	p := r.URL.Query().Get(param)
	if p == "" || p == "." || p == "/" {
		return ".", nil
	}
	return archive.CleanName(p)
}

// openWorkspace loads the session (with access check) and its workspace,
// optionally descending into a subdirectory.
func (s *Server) openWorkspace(w http.ResponseWriter, r *http.Request, allPerm auth.Permission) (*store.Session, *os.Root, bool) {
	sess, ok := s.loadOwnedSession(w, r, allPerm)
	if !ok {
		return nil, nil, false
	}
	root, _, err := s.Runner.Workspace(sess.ID)
	if err != nil {
		s.internal(w, r, err)
		return nil, nil, false
	}
	return sess, root, true
}

// holdWorkspace takes the session lease for the duration of a workspace
// write, so no run can start while files change under it. It refuses while a
// run is active or a tool call awaits approval (the approver judged the
// workspace as it was). The caller must call release when ok.
func (s *Server) holdWorkspace(w http.ResponseWriter, r *http.Request, sess *store.Session) (release func(), ok bool) {
	if sess.Status == agent.StatusWaiting {
		writeErr(w, 409, "session is waiting for approval; resolve it first")
		return nil, false
	}
	release, err := s.Runner.Hold(r.Context(), sess.ID)
	if err != nil {
		if errors.Is(err, agent.ErrBusy) {
			writeErr(w, 409, "session is running; wait for the run to finish")
			return nil, false
		}
		s.internal(w, r, err)
		return nil, false
	}
	return release, true
}

func fsError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		writeErr(w, 404, "no such file or directory")
	case errors.Is(err, archive.ErrTooLarge):
		writeErr(w, 413, "upload exceeds the size limit")
	default:
		var mbe *http.MaxBytesError
		if errors.As(err, &mbe) {
			writeErr(w, 413, "upload exceeds the size limit")
			return
		}
		// os.Root errors for escapes, bad names, wrong types: don't echo paths.
		writeErr(w, 400, "invalid path or file")
	}
}

// listFiles returns the entries of one workspace directory.
func (s *Server) listFiles(w http.ResponseWriter, r *http.Request) {
	dir, err := workspacePath(r, "path")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	_, root, ok := s.openWorkspace(w, r, auth.PermSessionReadAll)
	if !ok {
		return
	}
	defer root.Close()
	f, err := root.Open(dir)
	if err != nil {
		fsError(w, err)
		return
	}
	defer f.Close()
	ents, err := f.ReadDir(maxListEntries + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		fsError(w, err)
		return
	}
	truncated := len(ents) > maxListEntries
	if truncated {
		ents = ents[:maxListEntries]
	}
	out := make([]fileEntry, 0, len(ents))
	for _, e := range ents {
		fe := fileEntry{Name: e.Name(), Path: path.Join(dir, e.Name()), Type: "other"}
		if info, err := e.Info(); err == nil { // Lstat semantics: symlinks are not followed
			fe.Size, fe.Modified = info.Size(), info.ModTime()
			switch {
			case info.IsDir():
				fe.Type = "dir"
			case info.Mode().IsRegular():
				fe.Type = "file"
			}
		}
		out = append(out, fe)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].Type == "dir") != (out[j].Type == "dir") {
			return out[i].Type == "dir"
		}
		return out[i].Name < out[j].Name
	})
	writeJSON(w, 200, map[string]any{"path": dir, "entries": out, "truncated": truncated})
}

func attachmentHeaders(w http.ResponseWriter, filename, contentType string) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	// Even if a browser ignored the attachment disposition, the response
	// could not run script or be framed.
	h.Set("Content-Security-Policy", "default-src 'none'; sandbox")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
}

// downloadFile streams one regular file.
func (s *Server) downloadFile(w http.ResponseWriter, r *http.Request) {
	name, err := workspacePath(r, "path")
	if err != nil || name == "." {
		writeErr(w, 400, "path must name a file")
		return
	}
	sess, root, ok := s.openWorkspace(w, r, auth.PermSessionReadAll)
	if !ok {
		return
	}
	defer root.Close()
	f, err := root.Open(name)
	if err != nil {
		fsError(w, err)
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		writeErr(w, 400, "not a regular file")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(transferWindow))
	s.audit(r, "workspace.download", sess.ID, map[string]any{"path": name, "bytes": info.Size()})
	attachmentHeaders(w, path.Base(name), "application/octet-stream")
	http.ServeContent(w, r, "", info.ModTime(), f)
}

// uploadFile creates or replaces one file from the raw request body.
func (s *Server) uploadFile(w http.ResponseWriter, r *http.Request) {
	name, err := workspacePath(r, "path")
	if err != nil || name == "." {
		writeErr(w, 400, "path must name a file")
		return
	}
	sess, root, ok := s.openWorkspace(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	defer root.Close()
	release, ok := s.holdWorkspace(w, r, sess)
	if !ok {
		return
	}
	defer release()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferWindow))
	n, err := archive.WriteFile(root, name, r.Body, 0o644, s.Cfg.Server.MaxUploadBytes)
	if err != nil {
		fsError(w, err)
		return
	}
	s.foldIntoBaseline(sess.ID, root, []string{name})
	s.audit(r, "workspace.upload", sess.ID, map[string]any{"path": name, "bytes": n})
	writeJSON(w, 201, map[string]any{"path": name, "size": n})
}

// subRoot returns root itself for ".", else the subdirectory as a root.
func subRoot(root *os.Root, dir string, create bool) (*os.Root, error) {
	if dir == "." {
		return root, nil
	}
	if create {
		if err := root.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	return root.OpenRoot(dir)
}

// downloadArchive streams the workspace (or ?path= subdirectory) as tar.gz.
func (s *Server) downloadArchive(w http.ResponseWriter, r *http.Request) {
	dir, err := workspacePath(r, "path")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sess, root, ok := s.openWorkspace(w, r, auth.PermSessionReadAll)
	if !ok {
		return
	}
	defer root.Close()
	sub, err := subRoot(root, dir, false)
	if err != nil {
		fsError(w, err)
		return
	}
	if sub != root {
		defer sub.Close()
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(transferWindow))
	s.audit(r, "workspace.download_archive", sess.ID, map[string]any{"path": dir})
	name := "workspace-" + sess.ID[:8] + ".tar.gz"
	attachmentHeaders(w, name, "application/gzip")
	w.WriteHeader(200)
	zw := gzip.NewWriter(w)
	if _, err := archive.WriteTar(zw, sub, s.Cfg.Server.MaxWorkspaceBytes); err != nil {
		// Headers are sent; the client sees a truncated, invalid archive.
		s.audit(r, "workspace.download_archive_failed", sess.ID, map[string]any{"error": err.Error()})
		return
	}
	_ = zw.Close()
}

// uploadArchive extracts a tar.gz body into the workspace (or ?path=).
func (s *Server) uploadArchive(w http.ResponseWriter, r *http.Request) {
	dir, err := workspacePath(r, "path")
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sess, root, ok := s.openWorkspace(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	defer root.Close()
	release, ok := s.holdWorkspace(w, r, sess)
	if !ok {
		return
	}
	defer release()
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferWindow))
	sub, err := subRoot(root, dir, true)
	if err != nil {
		fsError(w, err)
		return
	}
	if sub != root {
		defer sub.Close()
	}
	zr, err := gzip.NewReader(r.Body)
	if err != nil {
		writeErr(w, 400, "body must be a gzip-compressed tar archive")
		return
	}
	defer zr.Close()
	files, err := archive.Extract(sub, zr, archive.Limits{MaxBytes: s.Cfg.Server.MaxWorkspaceBytes, MaxEntries: maxArchiveEnts})
	if err != nil {
		s.audit(r, "workspace.upload_archive_failed", sess.ID, map[string]any{"path": dir, "error": err.Error()})
		if errors.Is(err, archive.ErrTooLarge) || isMaxBytes(err) {
			writeErr(w, 413, "archive exceeds the size limit")
			return
		}
		writeErr(w, 400, "invalid archive: "+err.Error())
		return
	}
	uploaded := make([]string, 0, len(files))
	for f := range files {
		uploaded = append(uploaded, path.Join(dir, f))
	}
	s.foldIntoBaseline(sess.ID, root, uploaded)
	s.audit(r, "workspace.upload_archive", sess.ID, map[string]any{"path": dir, "files": len(files)})
	writeJSON(w, 201, map[string]any{"path": dir, "files": len(files)})
}

func isMaxBytes(err error) bool {
	var mbe *http.MaxBytesError
	return errors.As(err, &mbe)
}

// bodyLimit applies the upload limit to upload routes and the general body
// limit everywhere else.
func (s *Server) bodyLimit(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		limit := s.Cfg.Server.MaxBodyBytes
		if (r.Method == http.MethodPut && strings.HasSuffix(r.URL.Path, "/files/content")) ||
			(r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/archive")) ||
			(r.Method == http.MethodPut && r.URL.Path == "/v1/library/files") {
			limit = s.Cfg.Server.MaxUploadBytes
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/skills/import" {
			// A zip of text is smaller than its files; allow some overhead.
			limit = s.Cfg.Skills.MaxBytes + 1<<20
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/voice/transcriptions" {
			limit = s.Cfg.Voice.Transcription.MaxBytes
		}
		if r.Method == http.MethodPost && r.URL.Path == "/v1/chat/attachments" {
			limit = s.Cfg.Chat.Attachments.MaxBytes
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/chat/projects/") && strings.HasSuffix(r.URL.Path, "/files") {
			limit = s.Cfg.Chat.Projects.MaxTotalBytes
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/chat/assistants/") && strings.HasSuffix(r.URL.Path, "/files") {
			// A document is larger than the text read from it.
			limit = max(s.Cfg.Chat.Assistants.MaxTotalBytes, s.Cfg.Chat.Attachments.MaxBytes)
		}
		if r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/v1/chats/") && strings.HasSuffix(r.URL.Path, "/versions") {
			// An artifact edit: JSON escaping can grow text up to six times.
			limit = max(limit, int64(s.Cfg.Chat.Artifacts.MaxBytes)*6+64<<10)
		}
		if strings.HasPrefix(r.URL.Path, "/scim/v2/Groups") && limit < scimGroupBodyBytes {
			// A large group's member list arrives in one request.
			limit = scimGroupBodyBytes
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next.ServeHTTP(w, r)
	})
}
