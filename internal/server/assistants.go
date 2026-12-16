package server

// Chat assistants: reusable setups for chats (instructions, knowledge
// files, a suggested or locked model, conversation starters, the modes
// that start on, and the MCP tools and skills they may use). The owner
// edits one with named co-editors and shares it with teams they are in.
// Sharing with the whole organization needs an administrator's approval,
// and so does every later change to such an assistant: the approved
// version stays live while the change waits as a draft. Approval names the
// exact version reviewed (a hash of the spec and files), so nothing changed
// after the administrator looked at it can slip through.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

const (
	maxAssistantStarters    = 6
	maxAssistantStarterLen  = 300
	maxAssistantToolNames   = 200
	maxAssistantReviewNote  = 2000
	maxAssistantInstruction = 50000
)

func (s *Server) assistantRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	on := s.assistantsOn
	owner := func(w http.ResponseWriter, r *http.Request) (string, bool) {
		x, ok := s.loadOwnedAssistant(w, r)
		if !ok {
			return "", false
		}
		return x.ID, true
	}
	return []route{
		a("GET", "/v1/chat/assistants", auth.PermSessionReadOwn, on(s.listAssistants)),
		a("POST", "/v1/chat/assistants", auth.PermSessionCreate, on(s.createAssistant)),
		a("GET", "/v1/chat/assistants/options", auth.PermSessionCreate, on(s.assistantOptions)),
		a("GET", "/v1/chat/assistants/{id}", auth.PermSessionReadOwn, on(s.getAssistant)),
		a("PATCH", "/v1/chat/assistants/{id}", auth.PermSessionCreate, on(s.updateAssistant)),
		a("DELETE", "/v1/chat/assistants/{id}", auth.PermSessionCreate, on(s.deleteAssistant)),
		a("DELETE", "/v1/chat/assistants/{id}/draft", auth.PermSessionCreate, on(s.discardAssistantDraft)),
		a("POST", "/v1/chat/assistants/{id}/files", auth.PermSessionCreate, on(s.uploadAssistantFile)),
		a("GET", "/v1/chat/assistants/{id}/files/{fid}", auth.PermSessionCreate, on(s.getAssistantFile)),
		a("DELETE", "/v1/chat/assistants/{id}/files/{fid}", auth.PermSessionCreate, on(s.deleteAssistantFile)),
		a("GET", "/v1/chat/assistants/{id}/editors", auth.PermSessionCreate, on(s.listAssistantEditors)),
		a("POST", "/v1/chat/assistants/{id}/editors", auth.PermSessionCreate, on(s.addAssistantEditor)),
		a("DELETE", "/v1/chat/assistants/{id}/editors/{user_id}", auth.PermSessionCreate, on(s.removeAssistantEditor)),
		a("GET", "/v1/chat/assistants/{id}/team-shares", auth.PermSessionCreate, on(s.listTeamShares(store.ShareAssistant, owner))),
		a("POST", "/v1/chat/assistants/{id}/team-shares", auth.PermSessionCreate, on(s.addTeamShare(store.ShareAssistant, owner))),
		a("DELETE", "/v1/chat/assistants/{id}/team-shares/{team_id}", auth.PermSessionCreate, on(s.removeTeamShare(store.ShareAssistant, owner))),
		a("POST", "/v1/chat/assistants/{id}/publish", auth.PermSessionCreate, on(s.requestAssistantPublish)),
		a("DELETE", "/v1/chat/assistants/{id}/publish", auth.PermSessionCreate, on(s.unpublishAssistant)),
		a("GET", "/v1/chat/assistants/{id}/usage", auth.PermSessionCreate, on(s.assistantUsage)),

		a("GET", "/v1/admin/assistants", auth.PermUsersManage, on(s.adminListAssistants)),
		a("GET", "/v1/admin/assistants/{id}", auth.PermUsersManage, on(s.adminGetAssistant)),
		a("GET", "/v1/admin/assistants/{id}/files/{fid}", auth.PermUsersManage, on(s.adminGetAssistantFile)),
		a("POST", "/v1/admin/assistants/{id}/approve", auth.PermUsersManage, on(s.adminApproveAssistant)),
		a("POST", "/v1/admin/assistants/{id}/reject", auth.PermUsersManage, on(s.adminRejectAssistant)),
		a("POST", "/v1/admin/assistants/{id}/unpublish", auth.PermUsersManage, on(s.adminUnpublishAssistant)),
	}
}

// assistantsOn answers 404 while Chat or assistants are off.
func (s *Server) assistantsOn(h http.HandlerFunc) http.HandlerFunc {
	return s.chatOn(func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Chat.Assistants.Disabled {
			writeErr(w, 404, "assistants are turned off")
			return
		}
		h(w, r)
	})
}

// ---------- loading and access ----------

// loadAssistant returns an assistant the caller may use, and how they
// reach it. Unknown and unreachable both answer 404.
func (s *Server) loadAssistant(w http.ResponseWriter, r *http.Request) (*store.Assistant, store.AssistantAccess, bool) {
	a, err := s.Store.GetAssistant(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "assistant not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, store.AssistantNone, false
	}
	access, err := s.Store.AssistantAccessFor(r.Context(), a, principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return nil, store.AssistantNone, false
	}
	if access == store.AssistantNone {
		writeErr(w, 404, "assistant not found")
		return nil, store.AssistantNone, false
	}
	return a, access, true
}

// loadEditableAssistant returns an assistant the caller owns or co-edits,
// when their role may make assistants.
func (s *Server) loadEditableAssistant(w http.ResponseWriter, r *http.Request) (*store.Assistant, store.AssistantAccess, bool) {
	a, access, ok := s.loadAssistant(w, r)
	if !ok {
		return nil, access, false
	}
	if !access.CanEdit() {
		writeErr(w, 403, "only the assistant's owner and co-editors can change it")
		return nil, access, false
	}
	if !s.Cfg.Chat.Assistants.CanCreate(principal(r).User.Role) {
		writeErr(w, 403, "your role can't change assistants")
		return nil, access, false
	}
	return a, access, true
}

// loadOwnedAssistant returns an assistant the caller owns.
func (s *Server) loadOwnedAssistant(w http.ResponseWriter, r *http.Request) (*store.Assistant, bool) {
	a, access, ok := s.loadAssistant(w, r)
	if !ok {
		return nil, false
	}
	if access != store.AssistantOwner {
		writeErr(w, 403, "only the assistant's owner can do this")
		return nil, false
	}
	return a, true
}

// ---------- views ----------

// assistantView is what users see of an assistant. Instructions are shown
// to everyone who may use it; knowledge file contents only to its editors
// (and to administrators reviewing it).
type assistantView struct {
	ID          string                 `json:"id"`
	Spec        store.AssistantSpec    `json:"spec"`
	Draft       *store.AssistantSpec   `json:"draft,omitempty"`
	Access      store.AssistantAccess  `json:"access"`
	Org         bool                   `json:"org"`
	Review      string                 `json:"review,omitempty"`
	ReviewNote  string                 `json:"review_note,omitempty"`
	Owner       string                 `json:"owner"`
	OwnerID     string                 `json:"owner_id,omitempty"`
	Files       []*store.AssistantFile `json:"files,omitempty"`
	CreatedAt   time.Time              `json:"created_at"`
	UpdatedAt   time.Time              `json:"updated_at"`
	ModelUsable bool                   `json:"model_usable"`
}

// ownerName is a user's name, or their email when they have none.
func (s *Server) ownerName(ctx context.Context, cache map[string]string, id string) string {
	if v, ok := cache[id]; ok {
		return v
	}
	v := ""
	if u, err := s.Store.GetUser(ctx, id); err == nil {
		v = u.Name
		if v == "" {
			v = u.Email
		}
	}
	cache[id] = v
	return v
}

func (s *Server) viewAssistant(ctx context.Context, a *store.Assistant, access store.AssistantAccess, role string, names map[string]string) assistantView {
	v := assistantView{ID: a.ID, Spec: a.Spec, Access: access, Org: a.Org, Owner: s.ownerName(ctx, names, a.UserID),
		CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt}
	if access.CanEdit() {
		v.Draft, v.Review, v.ReviewNote, v.OwnerID = a.Draft, a.Review, a.ReviewNote, a.UserID
	}
	if a.Spec.Model != "" {
		if m, ok := s.Models.Model(a.Spec.Model); ok && m.AllowedFor(role) {
			v.ModelUsable = true
		}
	}
	return v
}

// ---------- input ----------

type assistantInput struct {
	Name         *string            `json:"name"`
	Description  *string            `json:"description"`
	Instructions *string            `json:"instructions"`
	Starters     *[]string          `json:"starters"`
	Model        *string            `json:"model"`
	ModelLocked  *bool              `json:"model_locked"`
	Modes        *map[string]string `json:"modes"`
	ToolsAll     *bool              `json:"tools_all"`
	Tools        *[]string          `json:"tools"`
	SkillsAll    *bool              `json:"skills_all"`
	Skills       *[]string          `json:"skills"`
	// FromProject copies a chat project's instructions and knowledge files
	// into a new assistant.
	FromProject string `json:"from_project"`
}

// oneLine checks a single line of text of at most max runes.
func assistantLine(v string, max int) (string, bool) {
	v = strings.TrimSpace(v)
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > max {
		return "", false
	}
	for _, r := range v {
		if unicode.IsControl(r) {
			return "", false
		}
	}
	return v, true
}

func cleanNames(in []string, max int, ok func(string) bool) ([]string, bool) {
	if len(in) > maxAssistantToolNames {
		return nil, false
	}
	out := []string{}
	for _, n := range in {
		n = strings.TrimSpace(n)
		if n == "" || len(n) > max || !ok(n) {
			return nil, false
		}
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out, true
}

// apply validates the input and copies it into sp, for a user of role.
func (s *Server) applyAssistant(sp *store.AssistantSpec, in assistantInput, role string) string {
	if in.Name != nil {
		v, ok := assistantLine(*in.Name, 100)
		if !ok || v == "" {
			return "name must be 1 to 100 characters on one line"
		}
		sp.Name = v
	}
	if in.Description != nil {
		v := strings.TrimSpace(*in.Description)
		if !textOK(v, 2000) {
			return "description is limited to 2000 bytes"
		}
		sp.Description = v
	}
	if in.Instructions != nil {
		if !textOK(*in.Instructions, maxAssistantInstruction) {
			return fmt.Sprintf("instructions are limited to %d bytes", maxAssistantInstruction)
		}
		sp.Instructions = *in.Instructions
	}
	if in.Starters != nil {
		if len(*in.Starters) > maxAssistantStarters {
			return fmt.Sprintf("at most %d conversation starters", maxAssistantStarters)
		}
		out := []string{}
		for _, st := range *in.Starters {
			v, ok := assistantLine(st, maxAssistantStarterLen)
			if !ok {
				return fmt.Sprintf("each conversation starter is one line of at most %d characters", maxAssistantStarterLen)
			}
			if v != "" {
				out = append(out, v)
			}
		}
		sp.Starters = out
	}
	if in.Model != nil {
		if *in.Model != "" {
			m, ok := s.Models.Model(*in.Model)
			if !ok || !m.AllowedFor(role) {
				return "unknown model " + *in.Model
			}
		}
		sp.Model = *in.Model
	}
	if in.ModelLocked != nil {
		sp.ModelLocked = *in.ModelLocked
	}
	if sp.ModelLocked && sp.Model == "" {
		return "pick a model to lock the assistant to"
	}
	if in.Modes != nil {
		modes := map[string]string{}
		for k, v := range *in.Modes {
			if !slices.Contains(store.AssistantModes, k) {
				return "unknown mode " + k + " (search, analyze, image or research)"
			}
			if v != store.ModeOn && v != store.ModeOff && v != store.ModeHidden {
				return "mode " + k + " must be on, off or hidden"
			}
			modes[k] = v
		}
		sp.Modes = modes
	}
	if in.ToolsAll != nil {
		sp.ToolsAll = *in.ToolsAll
	}
	if in.Tools != nil {
		v, ok := cleanNames(*in.Tools, 200, chat.IsMCP)
		if !ok {
			return fmt.Sprintf("tools must be at most %d MCP tool names", maxAssistantToolNames)
		}
		sp.Tools = v
	}
	if in.SkillsAll != nil {
		sp.SkillsAll = *in.SkillsAll
	}
	if in.Skills != nil {
		v, ok := cleanNames(*in.Skills, 64, func(string) bool { return true })
		if !ok {
			return fmt.Sprintf("skills must be at most %d skill names", maxAssistantToolNames)
		}
		sp.Skills = v
	}
	return ""
}

// guardSpec checks an assistant's text against the sensitive-data policy:
// blocked content is refused before it is saved.
func (s *Server) guardSpec(w http.ResponseWriter, r *http.Request, ownerID string, sp store.AssistantSpec) bool {
	_, ok := s.guardCheck(w, r, ownerID, false, false, guardText{"instructions", sp.Name + "\n" + sp.Description + "\n" + sp.Instructions + "\n" + strings.Join(sp.Starters, "\n")})
	return ok
}

// ---------- handlers ----------

func (s *Server) listAssistants(w http.ResponseWriter, r *http.Request) {
	u := principal(r).User
	ctx := r.Context()
	var list []*store.Assistant
	var err error
	access := store.AssistantOwner
	switch r.URL.Query().Get("scope") {
	case "", "mine":
		list, err = s.Store.ListAssistantsEditable(ctx, u.ID)
	case "shared":
		list, err = s.Store.ListAssistantsSharedWith(ctx, u.ID)
		access = store.AssistantTeam
	case "org":
		list, err = s.Store.ListOrgAssistants(ctx)
		access = store.AssistantOrg
	default:
		writeErr(w, 400, "scope must be mine, shared or org")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	names := map[string]string{}
	out := make([]assistantView, 0, len(list))
	for _, a := range list {
		x := access
		if x == store.AssistantOwner && a.UserID != u.ID {
			x = store.AssistantEditor
		}
		if x == store.AssistantOrg {
			// The caller may reach it more closely.
			if x, err = s.Store.AssistantAccessFor(ctx, a, u.ID); err != nil {
				s.internal(w, r, err)
				return
			}
		}
		v := s.viewAssistant(ctx, a, x, u.Role, names)
		v.Spec.Instructions = "" // lists stay short; open one to read it
		if v.Draft != nil {
			d := *v.Draft
			d.Instructions = ""
			v.Draft = &d
		}
		out = append(out, v)
	}
	writeJSON(w, 200, out)
}

func (s *Server) createAssistant(w http.ResponseWriter, r *http.Request) {
	u := principal(r).User
	cfg := s.Cfg.Chat.Assistants
	if !cfg.CanCreate(u.Role) {
		writeErr(w, 403, "your role can't make assistants")
		return
	}
	var in assistantInput
	if !readJSON(w, r, &in) {
		return
	}
	ctx := r.Context()
	if n, err := s.Store.CountAssistants(ctx, u.ID); err != nil {
		s.internal(w, r, err)
		return
	} else if n >= cfg.MaxPerUser {
		writeErr(w, 400, fmt.Sprintf("you can own at most %d assistants", cfg.MaxPerUser))
		return
	}
	// New assistants offer every tool and skill the user's role may use,
	// like a plain chat, unless the input says otherwise.
	sp := store.AssistantSpec{ToolsAll: true, SkillsAll: true, Modes: map[string]string{}}
	var files []*store.ChatProjectFile
	if in.FromProject != "" {
		p, err := s.Store.GetChatProject(ctx, in.FromProject)
		if err != nil || p.UserID != u.ID {
			writeErr(w, 400, "project not found")
			return
		}
		sp.Name, sp.Description, sp.Instructions = p.Name, p.Description, p.Instructions
		if files, err = s.Store.ListChatProjectFiles(ctx, p.ID, true); err != nil {
			s.internal(w, r, err)
			return
		}
		if len(files) > cfg.MaxFiles {
			writeErr(w, 400, fmt.Sprintf("the project has more files than an assistant holds (%d)", cfg.MaxFiles))
			return
		}
		var total int64
		for _, f := range files {
			total += int64(len(f.Content))
		}
		if total > cfg.MaxTotalBytes {
			writeErr(w, 413, "the project's files exceed an assistant's size limit")
			return
		}
	}
	if in.Name == nil && sp.Name == "" {
		writeErr(w, 400, "name is required")
		return
	}
	if msg := s.applyAssistant(&sp, in, u.Role); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if !s.guardSpec(w, r, u.ID, sp) {
		return
	}
	a := &store.Assistant{UserID: u.ID, Spec: sp}
	if err := s.Store.CreateAssistant(ctx, a); err != nil {
		s.internal(w, r, err)
		return
	}
	for _, f := range files {
		af := &store.AssistantFile{AssistantID: a.ID, UserID: u.ID, Name: f.Name, Content: f.Content}
		if err := s.Store.CreateAssistantFile(ctx, af); err != nil {
			s.internal(w, r, err)
			return
		}
		s.Semantic.IndexSoon(u, store.EmbedAssistantFile, af.ID)
	}
	detail := map[string]any{"name": sp.Name}
	if in.FromProject != "" {
		detail["from_project"] = in.FromProject
	}
	s.audit(r, "assistant.create", a.ID, detail)
	writeJSON(w, 201, s.viewAssistant(ctx, a, store.AssistantOwner, u.Role, map[string]string{}))
}

func (s *Server) getAssistant(w http.ResponseWriter, r *http.Request) {
	a, access, ok := s.loadAssistant(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	files, err := s.Store.ListAssistantFiles(ctx, a.ID, false)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	v := s.viewAssistant(ctx, a, access, principal(r).User.Role, map[string]string{})
	if access.CanEdit() {
		v.Files = files
	} else {
		v.Files = store.LiveFiles(files)
	}
	if v.Files == nil {
		v.Files = []*store.AssistantFile{}
	}
	out := map[string]any{"assistant": v, "can_create": s.Cfg.Chat.Assistants.CanCreate(principal(r).User.Role),
		"limits": map[string]any{"max_files": s.Cfg.Chat.Assistants.MaxFiles, "max_total_bytes": s.Cfg.Chat.Assistants.MaxTotalBytes}}
	writeJSON(w, 200, out)
}

// startDraft makes an organization-wide assistant's changes a draft that
// waits for approval; other assistants change at once.
func startDraft(a *store.Assistant) {
	if !a.Org {
		return
	}
	if a.Draft == nil {
		d := a.Spec
		d.Starters = slices.Clone(d.Starters)
		d.Tools = slices.Clone(d.Tools)
		d.Skills = slices.Clone(d.Skills)
		m := map[string]string{}
		for k, v := range d.Modes {
			m[k] = v
		}
		d.Modes = m
		a.Draft = &d
	}
	a.Review, a.ReviewNote = store.ReviewPending, ""
}

func (s *Server) updateAssistant(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadEditableAssistant(w, r)
	if !ok {
		return
	}
	var in assistantInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.FromProject != "" {
		writeErr(w, 400, "from_project only applies when an assistant is made")
		return
	}
	sp := a.Editing()
	if msg := s.applyAssistant(&sp, in, principal(r).User.Role); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if !s.guardSpec(w, r, a.UserID, sp) {
		return
	}
	startDraft(a)
	if a.Draft != nil {
		*a.Draft = sp
	} else {
		a.Spec = sp
	}
	if err := s.Store.UpdateAssistant(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.update", a.ID, map[string]any{"draft": a.Draft != nil})
	s.getAssistant(w, r)
}

func (s *Server) deleteAssistant(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadOwnedAssistant(w, r)
	if !ok {
		return
	}
	if err := s.Store.DeleteAssistant(r.Context(), a.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.delete", a.ID, map[string]any{"name": a.Spec.Name, "org": a.Org})
	w.WriteHeader(204)
}

// discardAssistantDraft drops the changes waiting for approval.
func (s *Server) discardAssistantDraft(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadEditableAssistant(w, r)
	if !ok {
		return
	}
	if !a.Org || (a.Draft == nil && a.Review != store.ReviewPending && a.Review != store.ReviewRejected) {
		writeErr(w, 409, "there are no changes waiting for approval")
		return
	}
	if err := s.Store.DiscardAssistantFileDraft(r.Context(), a.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	a.Draft, a.Review, a.ReviewNote = nil, store.ReviewNone, ""
	if err := s.Store.UpdateAssistant(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.draft_discard", a.ID, nil)
	s.getAssistant(w, r)
}

// knowledgeText is the text of an uploaded knowledge file: UTF-8 text as
// it is, documents (PDF, Office, OpenDocument, RTF, EPUB, email, web
// pages) read to text.
func (s *Server) knowledgeText(ctx context.Context, name string, data []byte) (string, string) {
	if len(data) == 0 {
		return "", "empty file"
	}
	isText := utf8.Valid(data) && !strings.ContainsRune(string(data), 0)
	isDoc := http.DetectContentType(data) == "application/pdf" || docs.Looks(name, data[:min(len(data), 512)])
	switch {
	case !isDoc && isText:
		return string(data), ""
	case !isDoc:
		return "", "knowledge files must be text or documents (PDF, Word, Excel, PowerPoint, OpenDocument, RTF, EPUB, email, web pages)"
	}
	res, err := s.readDocument(ctx, name, data)
	if err != nil {
		return "", "couldn't read " + name + ": " + err.Error()
	}
	if !docs.HasText(res.Text) {
		return "", "no text was found in " + name + " (it may be scanned pages)"
	}
	return res.Text, ""
}

func (s *Server) uploadAssistantFile(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadEditableAssistant(w, r)
	if !ok {
		return
	}
	name, ok := fileName(r.URL.Query().Get("name"))
	if !ok {
		writeErr(w, 400, "?name= must be a file name without slashes")
		return
	}
	cfg := s.Cfg.Chat.Assistants
	data, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytes(err) {
			writeErr(w, 413, "the file exceeds the assistant's size limit")
			return
		}
		writeErr(w, 400, "upload failed")
		return
	}
	text, msg := s.knowledgeText(r.Context(), name, data)
	if msg != "" {
		writeErr(w, 415, msg)
		return
	}
	ctx := r.Context()
	files, err := s.Store.ListAssistantFiles(ctx, a.ID, false)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	files = store.DraftFiles(files)
	var size int64
	for _, f := range files {
		size += f.Size
	}
	if len(files) >= cfg.MaxFiles {
		writeErr(w, 400, fmt.Sprintf("assistants hold at most %d files", cfg.MaxFiles))
		return
	}
	if size+int64(len(text)) > cfg.MaxTotalBytes {
		writeErr(w, 413, "the assistant's files would exceed its size limit")
		return
	}
	if _, ok := s.guardCheck(w, r, a.UserID, false, false, guardText{"file", text}); !ok {
		return
	}
	f := &store.AssistantFile{AssistantID: a.ID, UserID: a.UserID, Name: name, Content: text}
	if a.Org {
		f.State = store.AssistantFileAdded
	}
	if err := s.Store.CreateAssistantFile(ctx, f); err != nil {
		s.internal(w, r, err)
		return
	}
	startDraft(a)
	if err := s.Store.UpdateAssistant(ctx, a); err != nil {
		s.internal(w, r, err)
		return
	}
	if owner, err := s.Store.GetUser(ctx, a.UserID); err == nil {
		s.Semantic.IndexSoon(owner, store.EmbedAssistantFile, f.ID)
	}
	s.audit(r, "assistant.update", a.ID, map[string]any{"file": "added", "draft": a.Draft != nil})
	f.Content = ""
	writeJSON(w, 201, f)
}

func (s *Server) getAssistantFile(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadEditableAssistant(w, r)
	if !ok {
		return
	}
	f, err := s.Store.GetAssistantFile(r.Context(), r.PathValue("fid"))
	if err != nil || f.AssistantID != a.ID {
		writeErr(w, 404, "file not found")
		return
	}
	writeJSON(w, 200, f)
}

func (s *Server) deleteAssistantFile(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadEditableAssistant(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	f, err := s.Store.GetAssistantFile(ctx, r.PathValue("fid"))
	if err != nil || f.AssistantID != a.ID || f.State == store.AssistantFileRemoved {
		writeErr(w, 404, "file not found")
		return
	}
	if a.Org && f.State == store.AssistantFileLive {
		// Live files of an organization assistant go when the change is
		// approved.
		err = s.Store.SetAssistantFileState(ctx, a.ID, f.ID, store.AssistantFileRemoved)
	} else {
		err = s.Store.DeleteAssistantFile(ctx, a.ID, f.ID)
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	startDraft(a)
	if err := s.Store.UpdateAssistant(ctx, a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.update", a.ID, map[string]any{"file": "removed", "draft": a.Draft != nil})
	w.WriteHeader(204)
}

// ---------- co-editors ----------

func (s *Server) listAssistantEditors(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadEditableAssistant(w, r)
	if !ok {
		return
	}
	eds, err := s.Store.ListAssistantEditors(r.Context(), a.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, eds)
}

func (s *Server) addAssistantEditor(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadOwnedAssistant(w, r)
	if !ok {
		return
	}
	var in struct {
		Email string `json:"email"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	email := strings.ToLower(strings.TrimSpace(in.Email))
	if email == "" || len(email) > 320 || !utf8.ValidString(email) {
		writeErr(w, 400, "email is required")
		return
	}
	ctx := r.Context()
	u, err := s.Store.GetUserByEmail(ctx, email)
	if err == nil && u.Disabled {
		err = store.ErrNotFound
	}
	if errors.Is(err, store.ErrNotFound) {
		writeErr(w, 404, "no active user has that email address")
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if u.ID == a.UserID {
		writeErr(w, 400, "the owner can already edit the assistant")
		return
	}
	eds, err := s.Store.ListAssistantEditors(ctx, a.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if len(eds) >= s.Cfg.Chat.Assistants.MaxEditors {
		writeErr(w, 409, fmt.Sprintf("an assistant has at most %d co-editors", s.Cfg.Chat.Assistants.MaxEditors))
		return
	}
	if err := s.Store.AddAssistantEditor(ctx, a.ID, u.ID, principal(r).User.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.editor_add", a.ID, map[string]any{"user": u.ID, "email": u.Email})
	s.listAssistantEditors(w, r)
}

// removeAssistantEditor: the owner removes a co-editor, or a co-editor
// removes themselves.
func (s *Server) removeAssistantEditor(w http.ResponseWriter, r *http.Request) {
	a, access, ok := s.loadAssistant(w, r)
	if !ok {
		return
	}
	uid := r.PathValue("user_id")
	me := principal(r).User.ID
	if access != store.AssistantOwner && !(access == store.AssistantEditor && uid == me) {
		writeErr(w, 403, "only the assistant's owner can remove co-editors")
		return
	}
	if err := s.Store.RemoveAssistantEditor(r.Context(), a.ID, uid); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "not a co-editor")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.editor_remove", a.ID, map[string]any{"user": uid})
	w.WriteHeader(204)
}

// ---------- organization-wide sharing ----------

// requestAssistantPublish asks administrators to share the assistant with
// the whole organization.
func (s *Server) requestAssistantPublish(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadOwnedAssistant(w, r)
	if !ok {
		return
	}
	if !s.Cfg.Chat.Assistants.CanCreate(principal(r).User.Role) {
		writeErr(w, 403, "your role can't share assistants")
		return
	}
	switch {
	case a.Org:
		writeErr(w, 409, "the assistant is already shared with the organization")
		return
	case a.Review == store.ReviewPending:
		writeErr(w, 409, "the assistant is already waiting for approval")
		return
	}
	a.Review, a.ReviewNote = store.ReviewPending, ""
	if err := s.Store.UpdateAssistant(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.publish_request", a.ID, map[string]any{"name": a.Spec.Name})
	s.getAssistant(w, r)
}

// takeOutOfOrg stops sharing an assistant with the organization (or
// withdraws the request). Changes waiting for approval apply at once:
// without organization-wide sharing they need none.
func (s *Server) takeOutOfOrg(ctx context.Context, a *store.Assistant) error {
	if a.Org {
		if a.Draft != nil {
			a.Spec = *a.Draft
		}
		if err := s.Store.ApplyAssistantFileDraft(ctx, a.ID); err != nil {
			return err
		}
	}
	a.Org, a.Draft, a.Review, a.ReviewNote = false, nil, store.ReviewNone, ""
	return s.Store.UpdateAssistant(ctx, a)
}

func (s *Server) unpublishAssistant(w http.ResponseWriter, r *http.Request) {
	a, ok := s.loadOwnedAssistant(w, r)
	if !ok {
		return
	}
	if !a.Org && a.Review != store.ReviewPending {
		writeErr(w, 409, "the assistant isn't shared with the organization")
		return
	}
	wasOrg := a.Org
	if err := s.takeOutOfOrg(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	action := "assistant.publish_withdraw"
	if wasOrg {
		action = "assistant.unpublish"
	}
	s.audit(r, action, a.ID, nil)
	s.getAssistant(w, r)
}

func (s *Server) assistantUsage(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.loadAssistant(w, r)
	if !ok {
		return
	}
	if acc, _ := s.Store.AssistantAccessFor(r.Context(), a, principal(r).User.ID); !acc.CanEdit() {
		writeErr(w, 403, "only the assistant's owner and co-editors see its usage")
		return
	}
	u, err := s.Store.GetAssistantUsage(r.Context(), a.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, u)
}

// assistantOptions lists what an assistant can be given: the MCP tools in
// Chat and the skills the caller may use.
func (s *Server) assistantOptions(w http.ResponseWriter, r *http.Request) {
	u := principal(r).User
	type opt struct {
		Name        string `json:"name"`
		Description string `json:"description"`
	}
	tools, skills := []opt{}, []opt{}
	if s.Chat != nil {
		for _, sp := range s.Chat.MCPToolSpecs(u.Role) {
			tools = append(tools, opt{sp.Name, cutText(sp.Description, 300)})
		}
		if s.Chat.Skills != nil {
			if cat := s.Chat.Skills(u.ID); cat != nil {
				if list, err := cat.List(r.Context()); err == nil {
					for _, sk := range list {
						skills = append(skills, opt{sk.Name, cutText(sk.Description, 300)})
					}
				}
			}
		}
	}
	// The modes this server offers the caller.
	modes := []string{}
	if s.Chat != nil {
		on := map[string]bool{"search": s.Chat.Search != nil, "analyze": s.codeSettings(u.Role)["enabled"] == true,
			"image": s.imageSettings(u.Role)["enabled"] == true, "research": s.researchSettings(u.Role)["enabled"] == true}
		for _, m := range store.AssistantModes {
			if on[m] {
				modes = append(modes, m)
			}
		}
	}
	writeJSON(w, 200, map[string]any{"tools": tools, "skills": skills, "modes": modes})
}

func cutText(v string, n int) string {
	v = strings.Join(strings.Fields(v), " ")
	if utf8.RuneCountInString(v) <= n {
		return v
	}
	return string([]rune(v)[:n-1]) + "…"
}

// ---------- in chats ----------

// chatAssistant returns the assistant of a chat when the user may still
// use it. code is non-zero when the chat can't be answered.
func (s *Server) chatAssistant(ctx context.Context, c *store.Chat, u *store.User) (*store.Assistant, int, string) {
	if c.AssistantID == "" {
		return nil, 0, ""
	}
	if s.Cfg.Chat.Assistants.Disabled {
		return nil, 0, "" // assistants were turned off: plain chat
	}
	a, err := s.Store.GetAssistant(ctx, c.AssistantID)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, ""
	}
	if err == nil {
		var access store.AssistantAccess
		if access, err = s.Store.AssistantAccessFor(ctx, a, u.ID); err == nil && access == store.AssistantNone {
			return nil, 403, "this chat's assistant is no longer shared with you; start a new chat"
		}
	}
	if err != nil {
		slog.Error("chat assistant", "chat", c.ID, "err", err)
		return nil, 500, "internal error"
	}
	return a, 0, ""
}

// checkAssistantModes refuses modes the assistant hides.
func checkAssistantModes(a *store.Assistant, search bool, img imageInput, code codeInput, rs researchInput) (int, string) {
	if a == nil {
		return 0, ""
	}
	for _, m := range []struct {
		name, label string
		on          bool
	}{{"search", "web search", search}, {"analyze", "Analyze", code.Analyze}, {"image", "Image", img.Image}, {"research", "Research", rs.Research != ""}} {
		if m.on && a.Spec.Mode(m.name) == store.ModeHidden {
			return 403, m.label + " isn't offered with the assistant " + a.Spec.Name
		}
	}
	return 0, ""
}

// answerSetup finds what an answer in a chat runs with: the chat's
// assistant, when it is still shared with the user, and the model and
// effort. An assistant's locked model is used whatever the request names
// (the web UI doesn't offer a choice). It writes the error and returns
// false when the answer can't be written.
func (s *Server) answerSetup(w http.ResponseWriter, r *http.Request, c *store.Chat, alias, effort string) (*store.Assistant, registry.Model, string, bool) {
	user := principal(r).User
	a, code, msg := s.chatAssistant(r.Context(), c, user)
	if code != 0 {
		writeErr(w, code, msg)
		return nil, registry.Model{}, "", false
	}
	if a != nil && a.Spec.ModelLocked && a.Spec.Model != "" {
		m, msg := s.chatModel(user.Role, a.Spec.Model)
		if msg != "" {
			writeErr(w, 403, "the assistant "+a.Spec.Name+" uses "+a.Spec.Model+", which isn't available to you")
			return nil, m, "", false
		}
		if effort != "" && !slices.Contains(m.Efforts, effort) {
			writeErr(w, 400, "effort "+effort+" is not offered for "+m.Alias)
			return nil, m, "", false
		}
		return a, m, effort, true
	}
	m, effort, msg := s.chatRunModel(c, user.Role, alias, effort)
	if msg != "" {
		writeErr(w, 400, msg)
		return nil, m, "", false
	}
	return a, m, effort, true
}

// ---------- administration ----------

type adminAssistantRow struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Owner      string    `json:"owner"`
	OwnerID    string    `json:"owner_id"`
	Org        bool      `json:"org"`
	Review     string    `json:"review"`
	HasDraft   bool      `json:"has_draft"`
	UpdatedAt  time.Time `json:"updated_at"`
	ReviewedAt time.Time `json:"reviewed_at,omitzero"`
}

func (s *Server) adminListAssistants(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	pending, err := s.Store.ListAssistantsInReview(ctx)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	org, err := s.Store.ListOrgAssistants(ctx)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	names := map[string]string{}
	rows := func(list []*store.Assistant) []adminAssistantRow {
		out := make([]adminAssistantRow, 0, len(list))
		for _, a := range list {
			name := a.Spec.Name
			if a.Draft != nil {
				name = a.Draft.Name
			}
			out = append(out, adminAssistantRow{ID: a.ID, Name: name, Owner: s.ownerName(ctx, names, a.UserID), OwnerID: a.UserID,
				Org: a.Org, Review: a.Review, HasDraft: a.Draft != nil, UpdatedAt: a.UpdatedAt, ReviewedAt: a.ReviewedAt})
		}
		return out
	}
	writeJSON(w, 200, map[string]any{"pending": rows(pending), "org": rows(org)})
}

// reviewable loads an assistant an administrator may look into: one
// waiting for approval or shared with the organization. Private and team
// assistants stay private, also from administrators.
func (s *Server) reviewable(w http.ResponseWriter, r *http.Request) (*store.Assistant, []*store.AssistantFile, bool) {
	a, err := s.Store.GetAssistant(r.Context(), r.PathValue("id"))
	if err == nil && !a.Org && a.Review != store.ReviewPending {
		err = store.ErrNotFound
	}
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "no assistant waiting for approval or shared with the organization has that id")
		} else {
			s.internal(w, r, err)
		}
		return nil, nil, false
	}
	files, err := s.Store.ListAssistantFiles(r.Context(), a.ID, false)
	if err != nil {
		s.internal(w, r, err)
		return nil, nil, false
	}
	return a, files, true
}

// reviewed is what an approval would make live, and its hash.
func reviewed(a *store.Assistant, files []*store.AssistantFile) (store.AssistantSpec, []*store.AssistantFile, string) {
	sp, fs := a.Spec, store.LiveFiles(files)
	if a.Org {
		sp, fs = a.Editing(), store.DraftFiles(files)
	}
	if fs == nil {
		fs = []*store.AssistantFile{}
	}
	return sp, fs, store.AssistantReviewHash(sp, fs)
}

func (s *Server) adminGetAssistant(w http.ResponseWriter, r *http.Request) {
	a, files, ok := s.reviewable(w, r)
	if !ok {
		return
	}
	ctx := r.Context()
	sp, fs, hash := reviewed(a, files)
	out := map[string]any{"id": a.ID, "owner": s.ownerName(ctx, map[string]string{}, a.UserID), "owner_id": a.UserID,
		"org": a.Org, "review": a.Review, "review_note": a.ReviewNote, "live": a.Spec, "live_files": orEmptyList(store.LiveFiles(files)),
		"reviewed": sp, "reviewed_files": fs, "hash": hash, "updated_at": a.UpdatedAt}
	if u, err := s.Store.GetAssistantUsage(ctx, a.ID); err == nil {
		out["usage"] = u
	}
	if ts, err := s.Store.ListTeamShares(ctx, store.ShareAssistant, a.ID); err == nil {
		out["teams"] = ts
	}
	s.audit(r, "assistant.review_view", a.ID, nil)
	writeJSON(w, 200, out)
}

func (s *Server) adminGetAssistantFile(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.reviewable(w, r)
	if !ok {
		return
	}
	f, err := s.Store.GetAssistantFile(r.Context(), r.PathValue("fid"))
	if err != nil || f.AssistantID != a.ID {
		writeErr(w, 404, "file not found")
		return
	}
	writeJSON(w, 200, f)
}

func (s *Server) adminApproveAssistant(w http.ResponseWriter, r *http.Request) {
	a, files, ok := s.reviewable(w, r)
	if !ok {
		return
	}
	var in struct {
		Hash string `json:"hash"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if a.Review != store.ReviewPending {
		writeErr(w, 409, "nothing is waiting for approval")
		return
	}
	if _, _, hash := reviewed(a, files); in.Hash == "" || in.Hash != hash {
		writeErr(w, 409, "the assistant changed since you opened it; look at it again before approving")
		return
	}
	ctx := r.Context()
	wasOrg := a.Org
	if a.Org {
		if a.Draft != nil {
			a.Spec = *a.Draft
		}
		if err := s.Store.ApplyAssistantFileDraft(ctx, a.ID); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	a.Org, a.Draft, a.Review, a.ReviewNote = true, nil, store.ReviewNone, ""
	a.ReviewedBy, a.ReviewedAt = principal(r).User.ID, time.Now().UTC()
	if err := s.Store.UpdateAssistant(ctx, a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.approve", a.ID, map[string]any{"name": a.Spec.Name, "change": wasOrg, "hash": in.Hash})
	writeJSON(w, 200, map[string]any{"org": true})
}

func (s *Server) adminRejectAssistant(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.reviewable(w, r)
	if !ok {
		return
	}
	var in struct {
		Note string `json:"note"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	note := strings.TrimSpace(in.Note)
	if !textOK(note, maxAssistantReviewNote) {
		writeErr(w, 400, fmt.Sprintf("the note is limited to %d bytes", maxAssistantReviewNote))
		return
	}
	if a.Review != store.ReviewPending {
		writeErr(w, 409, "nothing is waiting for approval")
		return
	}
	a.Review, a.ReviewNote = store.ReviewRejected, note
	a.ReviewedBy, a.ReviewedAt = principal(r).User.ID, time.Now().UTC()
	if err := s.Store.UpdateAssistant(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.reject", a.ID, map[string]any{"name": a.Editing().Name, "change": a.Org})
	writeJSON(w, 200, map[string]any{"review": a.Review})
}

func (s *Server) adminUnpublishAssistant(w http.ResponseWriter, r *http.Request) {
	a, _, ok := s.reviewable(w, r)
	if !ok {
		return
	}
	if !a.Org {
		writeErr(w, 409, "the assistant isn't shared with the organization")
		return
	}
	// Changes waiting for approval are dropped: taking an assistant down
	// doesn't approve them. The owner keeps the live version.
	if err := s.Store.DiscardAssistantFileDraft(r.Context(), a.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	a.Org, a.Draft, a.Review, a.ReviewNote = false, nil, store.ReviewNone, ""
	a.ReviewedBy, a.ReviewedAt = principal(r).User.ID, time.Now().UTC()
	if err := s.Store.UpdateAssistant(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "assistant.unpublish", a.ID, map[string]any{"name": a.Spec.Name, "by_admin": true})
	writeJSON(w, 200, map[string]any{"org": false})
}
