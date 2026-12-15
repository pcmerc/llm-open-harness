package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Chat artifacts: documents, code and diagrams kept beside a chat with
// their versions. Whoever can read the chat (its owner, and people it is
// shared with) can read its artifacts; only the owner edits or saves them.

const maxArtifactsListed = 500

// chatArtifact is an artifact with its versions, without their content.
type chatArtifact struct {
	*store.ChatArtifact
	VersionList []*store.ArtifactVersion `json:"version_list"`
}

func (s *Server) chatArtifacts(ctx context.Context, chatID string) ([]chatArtifact, error) {
	arts, err := s.Store.ListChatArtifacts(ctx, chatID)
	if err != nil {
		return nil, err
	}
	vs, err := s.Store.ListArtifactVersions(ctx, chatID, false)
	if err != nil {
		return nil, err
	}
	by := map[string][]*store.ArtifactVersion{}
	for _, v := range vs {
		by[v.ArtifactID] = append(by[v.ArtifactID], v)
	}
	out := make([]chatArtifact, 0, len(arts))
	for _, a := range arts {
		list := by[a.ID]
		if list == nil {
			list = []*store.ArtifactVersion{}
		}
		out = append(out, chatArtifact{a, list})
	}
	return out, nil
}

// loadArtifactVersion loads {aid} version {n} of a chat the caller can read.
func (s *Server) loadArtifactVersion(w http.ResponseWriter, r *http.Request) (*store.Chat, *store.ArtifactVersion, bool) {
	c, _, ok := s.loadReadableChat(w, r)
	if !ok {
		return nil, nil, false
	}
	n, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || n < 1 {
		writeErr(w, 400, "version must be a positive number")
		return nil, nil, false
	}
	a, err := s.Store.GetArtifact(r.Context(), r.PathValue("aid"))
	if err == nil && a.ChatID != c.ID {
		err = store.ErrNotFound
	}
	var v *store.ArtifactVersion
	if err == nil {
		v, err = s.Store.GetArtifactVersion(r.Context(), a.ID, n)
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "artifact version not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, nil, false
	}
	return c, v, true
}

func (s *Server) getArtifactVersion(w http.ResponseWriter, r *http.Request) {
	if _, v, ok := s.loadArtifactVersion(w, r); ok {
		writeJSON(w, 200, v)
	}
}

// downloadArtifactVersion serves a version as a file: its source, or with
// ?format= a Word, Excel, PowerPoint, PDF or CSV file made from it.
func (s *Server) downloadArtifactVersion(w http.ResponseWriter, r *http.Request) {
	_, v, ok := s.loadArtifactVersion(w, r)
	if !ok {
		return
	}
	sheet, ok := sheetParam(r)
	if !ok {
		writeErr(w, 400, "sheet must be a sheet's number, counted from 0")
		return
	}
	f, err := s.convertArtifact(r.Context(), v, r.URL.Query().Get("format"), sheet)
	if err != nil {
		s.convertErr(w, r, err)
		return
	}
	attachmentHeaders(w, f.name, f.ctype)
	w.Header().Set("Cache-Control", "private, no-store")
	_, _ = w.Write(f.body)
}

// editArtifact stores the owner's edit as a new version, on the branch the
// chat is showing.
func (s *Server) editArtifact(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in struct {
		Content string `json:"content"`
		Title   string `json:"title"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if c.Running {
		writeErr(w, 409, "an answer is still being written")
		return
	}
	a, err := s.Store.GetArtifact(r.Context(), r.PathValue("aid"))
	if err != nil || a.ChatID != c.ID {
		writeErr(w, 404, "artifact not found")
		return
	}
	title := in.Title
	if strings.TrimSpace(title) == "" {
		title = a.Title
	}
	cfg := s.Cfg.Chat.Artifacts
	title, lang, err := chat.CleanArtifact(title, a.Kind, a.Language, in.Content, cfg.MaxBytes)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	v := &store.ArtifactVersion{MessageID: c.CurrentLeaf, Source: store.ArtifactByUser, Kind: a.Kind, Language: lang, Title: title, Content: in.Content}
	if err := s.Store.AddArtifactVersion(r.Context(), a, v, cfg.MaxVersions); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.artifact.edit", a.ID, map[string]any{"chat": c.ID, "version": v.Version, "bytes": v.Size})
	writeJSON(w, 201, v)
}

// saveArtifact copies a version into the owner's library or one of their
// chat projects.
func (s *Server) saveArtifact(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in struct {
		Target    string `json:"target"`
		Version   int    `json:"version"`
		ProjectID string `json:"project_id"`
		Name      string `json:"name"`
		Format    string `json:"format"`
		Sheet     int    `json:"sheet"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	a, err := s.Store.GetArtifact(r.Context(), r.PathValue("aid"))
	if err != nil || a.ChatID != c.ID {
		writeErr(w, 404, "artifact not found")
		return
	}
	if in.Version == 0 {
		in.Version = a.Versions
	}
	v, err := s.Store.GetArtifactVersion(r.Context(), a.ID, in.Version)
	if err != nil {
		writeErr(w, 404, "artifact version not found")
		return
	}
	if in.Target != "library" && in.Target != "project" {
		writeErr(w, 400, `target must be "library" or "project"`)
		return
	}
	if in.Target == "project" && in.Format != "" && in.Format != "source" {
		writeErr(w, 400, "projects keep an artifact's source text; save other formats to the library")
		return
	}
	f, err := s.convertArtifact(r.Context(), v, in.Format, in.Sheet)
	if err != nil {
		s.convertErr(w, r, err)
		return
	}
	name := in.Name
	if name == "" {
		name = f.name
	}
	name, ok = fileName(name)
	if !ok {
		writeErr(w, 400, "name must be a file name without slashes")
		return
	}
	content := string(f.body)
	uid := principal(r).User.ID
	detail := map[string]any{"chat": c.ID, "version": v.Version, "target": in.Target}
	if in.Format != "" {
		detail["format"] = in.Format
	}
	switch in.Target {
	case "library":
		if !s.libraryRoom(w, r, uid) {
			return
		}
		it, err := s.storeLibraryFile(r, uid, name, "From a chat", strings.NewReader(content))
		if err != nil {
			s.saveErr(w, r, err)
			return
		}
		detail["item"] = it.ID
		s.audit(r, "chat.artifact.save", a.ID, detail)
		writeJSON(w, 201, map[string]any{"target": "library", "item": it})
	case "project":
		p, err := s.Store.GetChatProject(r.Context(), in.ProjectID)
		if err != nil || p.UserID != uid {
			writeErr(w, 404, "project not found")
			return
		}
		lim := s.Cfg.Chat.Projects
		n, size, err := s.Store.ChatProjectFilesSize(r.Context(), p.ID)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		if n >= lim.MaxFiles {
			writeErr(w, 400, fmt.Sprintf("projects hold at most %d files", lim.MaxFiles))
			return
		}
		if size+int64(len(content)) > lim.MaxTotalBytes {
			writeErr(w, 413, "the project's files would exceed its size limit")
			return
		}
		f := &store.ChatProjectFile{ProjectID: p.ID, UserID: uid, Name: name, Content: content}
		if err := s.Store.CreateChatProjectFile(r.Context(), f); err != nil {
			s.internal(w, r, err)
			return
		}
		s.Semantic.IndexSoon(principal(r).User, store.EmbedChatProjectFile, f.ID)
		f.Content = ""
		detail["project"], detail["file"] = p.ID, f.ID
		s.audit(r, "chat.artifact.save", a.ID, detail)
		writeJSON(w, 201, map[string]any{"target": "project", "file": f})
	default:
		writeErr(w, 400, `target must be "library" or "project"`)
	}
}

func (s *Server) saveErr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, archive.ErrTooLarge) {
		writeErr(w, 413, "the artifact exceeds the library size limit")
		return
	}
	s.internal(w, r, err)
}

// listArtifacts lists the caller's own artifacts across their chats,
// newest first, optionally filtered by words in the title.
func (s *Server) listArtifacts(w http.ResponseWriter, r *http.Request) {
	uid := principal(r).User.ID
	arts, err := s.Store.ListUserArtifacts(r.Context(), uid, maxArtifactsListed)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	q := strings.ToLower(strings.TrimSpace(r.URL.Query().Get("q")))
	titles := map[string]string{}
	type item struct {
		*store.ChatArtifact
		ChatTitle string `json:"chat_title"`
	}
	out := []item{}
	for _, a := range arts {
		if q != "" && !strings.Contains(strings.ToLower(a.Title), q) {
			continue
		}
		t, seen := titles[a.ChatID]
		if !seen {
			if c, err := s.Store.GetChat(r.Context(), a.ChatID); err == nil {
				t = c.Title
			} else {
				slog.Debug("artifact's chat not readable", "chat", a.ChatID, "err", err)
			}
			titles[a.ChatID] = t
		}
		out = append(out, item{a, t})
	}
	writeJSON(w, 200, out)
}
