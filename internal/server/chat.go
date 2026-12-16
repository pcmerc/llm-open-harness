package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/budget"
	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/guard"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/websearch"
)

// Chat API. Chats, chat projects, attachments and memories belong to one
// user: other users, administrators included, can't read them.

const (
	maxChatsListed         = 500
	maxUnsentAttachments   = 50
	unsentAttachmentMaxAge = 24 * time.Hour
)

func (s *Server) newChatRunner() *chat.Runner {
	c := s.Cfg.Chat
	r := &chat.Runner{Store: s.Store, Cfg: c, Budget: s.Cfg.RateLimit.TokensPerDay, Semantic: s.Semantic,
		CompactionRatio: s.Cfg.Agent.CompactionRatio,
		Audit: func(ctx context.Context, actor, action, target string, detail any) {
			if err := s.Store.Audit(ctx, actor, action, target, "", detail); err != nil {
				slog.Error("audit write failed", "action", action, "err", err)
			}
		}}
	if !c.WebFetch.Disabled {
		r.Fetcher = chat.NewFetcher(c.WebFetch.MaxBytes, c.WebFetch.MaxChars, c.WebFetch.Timeout)
	}
	// MCP servers with chat: true are offered in Chat, through the same
	// tool registry, roles and policy as coding sessions.
	inChat := map[string]bool{}
	for _, m := range s.Cfg.MCPServers {
		if m.Chat {
			inChat[m.Name] = true
		}
	}
	if len(inChat) > 0 && s.Runner != nil {
		r.Tools, r.Policy = s.Runner.Tools, s.Runner.Policy
		r.MCPChat = func(name string) bool { return inChat[name] }
		if s.Runner.Bus != nil {
			r.Wake = s.Runner.Bus.Subscribe
		}
	}
	if w := c.WebSearch; w.Provider != "" {
		key := ""
		if w.APIKeyEnv != "" {
			key = os.Getenv(w.APIKeyEnv)
		}
		// The log line names neither api_key_env's value nor the error, so
		// a key pasted into the setting by mistake never reaches the log.
		// Config validation leaves an empty key variable as the only cause.
		if srch, err := websearch.New(websearch.Options{Provider: w.Provider, URL: w.URL, APIKey: key, Timeout: w.Timeout}); err != nil {
			slog.Error("chat.web_search is off: the environment variable named in chat.web_search.api_key_env is empty", "provider", w.Provider)
		} else {
			r.Search = srch
		}
	}
	if c.Research.Enabled {
		if r.Search != nil && r.Fetcher != nil {
			r.Research = chat.NewResearch(c.Research)
		} else {
			slog.Error("chat.research is enabled but web search isn't available; research is off")
		}
	}
	if v := c.Vision; v.Model != "" {
		if m, ok := s.Models.Model(v.Model); ok {
			d := &chat.Describer{Model: m, CloudForLocal: v.CloudForLocal, MaxPages: v.MaxPages, Timeout: v.Timeout}
			if v.ScannedPDFs() {
				if d.Render = chat.PDFRenderer(); d.Render == nil {
					slog.Warn("chat.vision: pdftoppm (poppler-utils) isn't installed, so scanned PDFs can't be read; pictures still can")
				}
			}
			r.Vision = d
		}
	}
	return r
}

// chatOn wraps chat handlers: with chat.disabled they answer 404.
func (s *Server) chatOn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Cfg.Chat.Disabled {
			writeErr(w, 404, "chat is turned off")
			return
		}
		h(w, r)
	}
}

func (s *Server) loadChat(w http.ResponseWriter, r *http.Request) (*store.Chat, bool) {
	return owned(s, w, r, "chat", "", func(id string) (*store.Chat, error) { return s.Store.GetChat(r.Context(), id) },
		func(c *store.Chat) string { return c.UserID })
}

func (s *Server) loadChatProject(w http.ResponseWriter, r *http.Request) (*store.ChatProject, bool) {
	return owned(s, w, r, "project", "", func(id string) (*store.ChatProject, error) { return s.Store.GetChatProject(r.Context(), id) },
		func(p *store.ChatProject) string { return p.UserID })
}

// loadReadableChatProject loads a chat project the caller owns or that is
// shared with a team they are in. Anything else is a 404.
func (s *Server) loadReadableChatProject(w http.ResponseWriter, r *http.Request) (*store.ChatProject, string, bool) {
	p, err := s.Store.GetChatProject(r.Context(), r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "project not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, "", false
	}
	uid := principal(r).User.ID
	if p.UserID == uid {
		return p, accessOwner, true
	}
	shared, err := s.Store.IsChatProjectSharedWith(r.Context(), p.ID, uid)
	if err != nil {
		s.internal(w, r, err)
		return nil, "", false
	}
	if !shared {
		writeErr(w, 404, "project not found")
		return nil, "", false
	}
	return p, accessShared, true
}

// chatModel picks the model for an answer: the one asked for, else the
// chat's, else the first the user may use.
func (s *Server) chatModel(role, alias string) (registry.Model, string) {
	if alias != "" {
		m, ok := s.Models.Model(alias)
		if !ok || !m.AllowedFor(role) {
			return registry.Model{}, "unknown model " + alias
		}
		return m, ""
	}
	for _, m := range s.Models.Models() {
		if m.AllowedFor(role) {
			return m, ""
		}
	}
	return registry.Model{}, "no model is available to you"
}

// ---------- chats ----------

func (s *Server) listChats(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 || limit > maxChatsListed {
		limit = maxChatsListed
	}
	var chats []*store.Chat
	var err error
	if r.URL.Query().Get("scope") == "shared" {
		chats, err = s.Store.ListChatsSharedWith(r.Context(), principal(r).User.ID, limit)
	} else {
		chats, err = s.Store.ListChats(r.Context(), principal(r).User.ID, r.URL.Query().Get("project_id"), limit)
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, chats)
}

type chatInput struct {
	Title     *string `json:"title"`
	ProjectID *string `json:"project_id"`
	Model     *string `json:"model"`
	// CompactAt: the chat's own compaction point, lower than the
	// server's; 0 uses the server's.
	CompactAt *float64 `json:"compact_at"`
	// AssistantID starts the chat with an assistant the user can use. Set
	// only when the chat is created.
	AssistantID *string `json:"assistant_id"`
}

func (s *Server) applyChat(r *http.Request, c *store.Chat, in chatInput) string {
	if in.Title != nil {
		if !textOK(*in.Title, 1000) {
			return "invalid title"
		}
		c.Title = store.SanitizeChatTitle(*in.Title)
	}
	if in.ProjectID != nil {
		if *in.ProjectID != "" {
			p, err := s.Store.GetChatProject(r.Context(), *in.ProjectID)
			if err != nil || p.UserID != c.UserID {
				return "project not found"
			}
		}
		c.ProjectID = *in.ProjectID
	}
	if in.Model != nil {
		if *in.Model != "" {
			if _, msg := s.chatModel(principal(r).User.Role, *in.Model); msg != "" {
				return msg
			}
		}
		c.Model = *in.Model
	}
	if in.CompactAt != nil {
		v, srv := *in.CompactAt, s.Chat.ServerRatio()
		if v != 0 && (v < min(chat.MinCompactAt, srv) || v > srv) {
			return fmt.Sprintf("compact_at must be 0 (the server's) or from %.2f to %.2f", min(chat.MinCompactAt, srv), srv)
		}
		c.CompactAt = v
	}
	return ""
}

func (s *Server) createChat(w http.ResponseWriter, r *http.Request) {
	var in chatInput
	if !readJSON(w, r, &in) {
		return
	}
	user := principal(r).User
	c := &store.Chat{UserID: user.ID}
	if msg := s.applyChat(r, c, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if in.AssistantID != nil && *in.AssistantID != "" {
		if s.Cfg.Chat.Assistants.Disabled {
			writeErr(w, 400, "assistants are turned off")
			return
		}
		a, err := s.Store.GetAssistant(r.Context(), *in.AssistantID)
		var access store.AssistantAccess
		if err == nil {
			access, err = s.Store.AssistantAccessFor(r.Context(), a, user.ID)
		}
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			s.internal(w, r, err)
			return
		}
		if err != nil || access == store.AssistantNone {
			writeErr(w, 400, "assistant not found")
			return
		}
		c.AssistantID = a.ID
		// The assistant's model, unless the request named one or the
		// user's role can't use it.
		if in.Model == nil && a.Spec.Model != "" {
			if _, msg := s.chatModel(user.Role, a.Spec.Model); msg == "" {
				c.Model = a.Spec.Model
			}
		}
	}
	if err := s.Store.CreateChat(r.Context(), c); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 201, c)
}

// chatDetail returns a chat with every message (all branches).
func (s *Server) chatDetail(ctx context.Context, c *store.Chat) (map[string]any, error) {
	msgs, err := s.Store.ListChatMessages(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	atts, err := s.Store.ListChatAttachments(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	infos := map[string]chat.AttachmentInfo{}
	for _, a := range atts {
		infos[a.ID] = attachmentInfo(a)
	}
	views := make([]chat.View, 0, len(msgs))
	for _, m := range msgs {
		views = append(views, chat.MakeView(m, infos))
	}
	arts, err := s.chatArtifacts(ctx, c.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"chat": c, "messages": views, "artifacts": arts}, nil
}

// decideChatApproval approves or denies an MCP tool call waiting in one of
// the caller's chats. Only the chat's owner decides.
func (s *Server) decideChatApproval(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in struct {
		Approve *bool `json:"approve"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Approve == nil {
		writeErr(w, 400, "approve (true or false) is required")
		return
	}
	a, err := s.Store.GetChatApproval(r.Context(), r.PathValue("aid"))
	if err != nil || a.ChatID != c.ID {
		writeErr(w, 404, "no such approval in this chat")
		return
	}
	status := store.ApprovalDenied
	if *in.Approve {
		status = store.ApprovalApproved
	}
	switch err := s.Store.DecideChatApproval(r.Context(), c.ID, a.ID, status); {
	case errors.Is(err, store.ErrNotFound):
		writeErr(w, 409, "this tool call was already decided or is no longer waiting")
		return
	case err != nil:
		s.internal(w, r, err)
		return
	}
	if s.Runner != nil && s.Runner.Bus != nil {
		s.Runner.Bus.Notify(chat.ApprovalWakeKey(a.ID))
	}
	s.audit(r, "chat.approval", c.ID, map[string]any{"tool": a.Tool, "status": status})
	writeJSON(w, 200, map[string]string{"status": status})
}

func (s *Server) getChat(w http.ResponseWriter, r *http.Request) {
	c, access, ok := s.loadReadableChat(w, r)
	if !ok {
		return
	}
	out, err := s.chatDetail(r.Context(), c)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	out["access"] = access
	// Tool calls waiting for the owner's decision (none for shared readers).
	out["approvals"] = []*store.ChatApproval{}
	if access == accessOwner {
		ap, err := s.Store.ListPendingChatApprovals(r.Context(), c.ID)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		out["approvals"] = ap
	}
	if access == accessShared {
		// Who shared it: their name, or email when they have none.
		if u, err := s.Store.GetUser(r.Context(), c.UserID); err == nil {
			out["owner"] = map[string]string{"name": u.Name, "email": u.Email}
		}
	}
	writeJSON(w, 200, out)
}

func (s *Server) updateChat(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in chatInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.AssistantID != nil {
		writeErr(w, 400, "a chat's assistant is set when it is created; start a new chat")
		return
	}
	if msg := s.applyChat(r, c, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.UpdateChat(r.Context(), c); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, c)
}

func (s *Server) deleteChat(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	if c.Running {
		writeErr(w, 409, "stop the answer before deleting the chat")
		return
	}
	if err := s.Store.DeleteChat(r.Context(), c.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.delete", c.ID, nil)
	w.WriteHeader(204)
}

type chatMessageInput struct {
	ParentID    string   `json:"parent_id"`
	Text        string   `json:"text"`
	Attachments []string `json:"attachments"`
	Model       string   `json:"model"`
	Effort      string   `json:"effort"`
	WebSearch   bool     `json:"web_search"`
	imageInput
	codeInput
	researchInput
	// AllowSensitive sends text the sensitive-data policy warns about,
	// after the user was asked.
	AllowSensitive bool `json:"allow_sensitive"`
}

// postChatMessage adds a user message (a new one, or an edit: a sibling
// of the edited message) and streams the answer as server-sent events.
func (s *Server) postChatMessage(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in chatMessageInput
	if !readJSON(w, r, &in) {
		return
	}
	cfg := s.Cfg.Chat
	if !textOK(in.Text, cfg.MaxMessageChars*4) || utf8.RuneCountInString(in.Text) > cfg.MaxMessageChars {
		writeErr(w, 400, fmt.Sprintf("messages are limited to %d characters", cfg.MaxMessageChars))
		return
	}
	if strings.TrimSpace(in.Text) == "" && len(in.Attachments) == 0 {
		writeErr(w, 400, "the message is empty")
		return
	}
	if len(in.Attachments) > cfg.Attachments.MaxPerMessage {
		writeErr(w, 400, fmt.Sprintf("at most %d files per message", cfg.Attachments.MaxPerMessage))
		return
	}
	if c.Running {
		writeErr(w, 409, "an answer is still being written")
		return
	}
	user := principal(r).User
	asst, model, effort, ok := s.answerSetup(w, r, c, in.Model, in.Effort)
	if !ok {
		return
	}
	if code, msg := checkAssistantModes(asst, in.WebSearch, in.imageInput, in.codeInput, in.researchInput); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if code, msg := s.checkImage(in.imageInput, user.Role, model, in.Text, len(in.Attachments)); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if code, msg := s.checkCode(in.codeInput, in.imageInput, user.Role); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if code, msg := s.checkResearch(in.researchInput, in.imageInput, in.codeInput, user.Role); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if in.ParentID != "" {
		p, err := s.Store.GetChatMessage(r.Context(), in.ParentID)
		if err != nil || p.ChatID != c.ID || p.Role != store.ChatAssistant {
			writeErr(w, 400, "parent_id must be an answer in this chat")
			return
		}
	}
	seen := map[string]bool{}
	checks := []guardText{{"message", in.Text}}
	for _, id := range in.Attachments {
		if seen[id] {
			writeErr(w, 400, "duplicate attachment")
			return
		}
		seen[id] = true
		a, err := s.Store.GetChatAttachment(r.Context(), id)
		if err != nil || a.UserID != user.ID || a.MessageID != "" {
			writeErr(w, 400, "attachment not found or already sent")
			return
		}
		checks = append(checks, guardText{"file “" + a.Name + "”", a.Text})
		// Text read from a file works with every model; otherwise the
		// model has to take the file itself.
		// Pictures and scanned PDFs may be read by the vision model.
		if kind := llm.MediaKind(a.MediaType); a.Text == "" && !slices.Contains(model.Media, kind) && !slices.Contains(s.Chat.Vision.Kinds(model), kind) {
			msg := fmt.Sprintf("%s can't read %s files; pick another model or remove %q", model.Alias, kindName(kind), a.Name)
			if kind == llm.MediaPDF {
				msg = fmt.Sprintf("no text was found in %q (it may be scanned pages) and %s can't read PDF files; pick another model or remove it", a.Name, model.Alias)
			}
			writeErr(w, 400, msg)
			return
		}
	}
	masked, ok := s.guardCheck(w, r, user.ID, in.AllowSensitive, true, checks...)
	if !ok {
		return
	}
	n, err := s.Store.CountChatMessages(r.Context(), c.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if n >= 4000 {
		writeErr(w, 400, "this chat is full; start a new one")
		return
	}
	m := &store.ChatMessage{ChatID: c.ID, ParentID: in.ParentID, Role: store.ChatUser, Content: chat.Stored{Text: in.Text}.Encode(),
		Status: store.ChatDone, Attachments: in.Attachments}
	if err := s.Store.AddChatMessage(r.Context(), user.ID, m); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 400, "attachment not found or already sent")
			return
		}
		s.internal(w, r, err)
		return
	}
	if n == 0 && (c.Title == "" || c.Title == "New chat") {
		c.Title = chat.Title(in.Text)
	}
	c.Model = model.Alias
	if err := s.Store.UpdateChat(r.Context(), c); err != nil {
		s.internal(w, r, err)
		return
	}
	s.streamAnswer(w, r, c, m, model, effort, in.WebSearch, in.imageInput, answerMode{analyze: in.Analyze, research: in.Research, assistant: asst}, true, masked)
}

// searchName is the web search service's name, "" when search is off.
func searchName(c *chat.Runner) string {
	if c == nil || c.Search == nil {
		return ""
	}
	return c.Search.Name()
}

func kindName(k string) string {
	if k == llm.MediaPDF {
		return "PDF"
	}
	if k == llm.MediaImage {
		return "image"
	}
	return "these"
}

// chatRunModel resolves the model and effort for an answer.
func (s *Server) chatRunModel(c *store.Chat, role, alias, effort string) (registry.Model, string, string) {
	if alias == "" {
		alias = c.Model
	}
	m, msg := s.chatModel(role, alias)
	if msg != "" && alias == c.Model && c.Model != "" {
		// The chat's model was removed or is no longer allowed: fall back.
		m, msg = s.chatModel(role, "")
	}
	if msg != "" {
		return m, "", msg
	}
	if effort != "" && !slices.Contains(m.Efforts, effort) {
		return m, "", "effort " + effort + " is not offered for " + m.Alias
	}
	return m, effort, ""
}

type regenerateInput struct {
	MessageID string `json:"message_id"`
	Model     string `json:"model"`
	Effort    string `json:"effort"`
	WebSearch bool   `json:"web_search"`
	imageInput
	codeInput
	researchInput
}

// regenerateChat writes another answer to a user message, as a sibling of
// the answers it already has.
func (s *Server) regenerateChat(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in regenerateInput
	if !readJSON(w, r, &in) {
		return
	}
	if c.Running {
		writeErr(w, 409, "an answer is still being written")
		return
	}
	m, err := s.Store.GetChatMessage(r.Context(), in.MessageID)
	if err != nil || m.ChatID != c.ID || m.Role != store.ChatUser {
		writeErr(w, 400, "message_id must be a user message in this chat")
		return
	}
	asst, model, effort, ok := s.answerSetup(w, r, c, in.Model, in.Effort)
	if !ok {
		return
	}
	if code, msg := checkAssistantModes(asst, in.WebSearch, in.imageInput, in.codeInput, in.researchInput); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if code, msg := s.checkImage(in.imageInput, principal(r).User.Role, model, chat.Decode(m.Content).Text, len(m.Attachments)); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if code, msg := s.checkCode(in.codeInput, in.imageInput, principal(r).User.Role); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if code, msg := s.checkResearch(in.researchInput, in.imageInput, in.codeInput, principal(r).User.Role); code != 0 {
		writeErr(w, code, msg)
		return
	}
	if model.Alias != c.Model {
		c.Model = model.Alias
		if err := s.Store.UpdateChat(r.Context(), c); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	s.streamAnswer(w, r, c, m, model, effort, in.WebSearch, in.imageInput, answerMode{analyze: in.Analyze, research: in.Research, assistant: asst}, false, nil)
}

// streamAnswer writes the answer as server-sent events. Generation goes on
// if the client goes away; the answer is saved as it streams, and another
// page can load it with GET /v1/chats/{id}.
func (s *Server) streamAnswer(w http.ResponseWriter, r *http.Request, c *store.Chat, parent *store.ChatMessage, model registry.Model, effort string, search bool, img imageInput, mode answerMode, sendUser bool, masked []guard.Summary) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, 500, "streaming unsupported")
		return
	}
	if s.closing.Load() {
		writeErr(w, 503, "server is shutting down")
		return
	}
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	var gone atomic.Bool
	emit := func(event string, data any) {
		if gone.Load() {
			return
		}
		b, err := json.Marshal(data)
		if err != nil {
			return
		}
		if _, err := fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b); err != nil {
			gone.Store(true)
			return
		}
		flusher.Flush()
	}
	if sendUser {
		atts, _ := s.Store.ListChatAttachments(r.Context(), c.ID)
		infos := map[string]chat.AttachmentInfo{}
		for _, a := range atts {
			infos[a.ID] = attachmentInfo(a)
		}
		emit("user", chat.MakeView(parent, infos))
	}
	if len(masked) > 0 {
		// What the sensitive-data policy masks in the new message.
		emit("guard", map[string]any{"masked": masked})
	}
	emit("chat", c)

	ctx, cancel := context.WithCancel(context.WithoutCancel(r.Context()))
	key := "chat:" + c.ID + ":" + store.NewID()
	s.mu.Lock()
	s.cancels[key] = cancel
	s.mu.Unlock()
	s.runs.Add(1)
	defer func() {
		s.mu.Lock()
		delete(s.cancels, key)
		s.mu.Unlock()
		cancel()
		s.runs.Done()
	}()
	_, err := s.Chat.Answer(ctx, chat.Request{Chat: c, User: principal(r).User, Parent: parent, Model: model, Effort: effort,
		Search: search && s.Chat.Search != nil, Image: img.Image, ImageSize: img.ImageSize, ImageCount: img.ImageCount,
		Analyze: mode.analyze, Research: mode.research, ResearchRun: mode.run, Assistant: mode.assistant}, emit)
	switch {
	case errors.Is(err, store.ErrChatBusy):
		emit("error", map[string]string{"error": "an answer is still being written"})
	case errors.Is(err, chat.ErrBudget):
		emit("error", map[string]string{"error": "Your daily token budget is used up. It resets at midnight UTC."})
	case errors.As(err, new(*budget.Exceeded)):
		emit("error", map[string]string{"error": err.Error()})
	case err != nil:
		slog.Error("chat answer", "chat", c.ID, "err", err)
		emit("error", map[string]string{"error": "internal error"})
	}
}

type leafInput struct {
	MessageID string `json:"message_id"`
}

// setChatLeaf shows another branch: the newest path below message_id.
func (s *Server) setChatLeaf(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	var in leafInput
	if !readJSON(w, r, &in) {
		return
	}
	all, err := s.Store.ListChatMessages(r.Context(), c.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	leaf := chat.LeafFrom(all, in.MessageID)
	if leaf == "" {
		writeErr(w, 400, "message not in this chat")
		return
	}
	if err := s.Store.SetChatLeaf(r.Context(), c.ID, leaf); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]string{"current_leaf": leaf})
}

func (s *Server) stopChat(w http.ResponseWriter, r *http.Request) {
	c, ok := s.loadChat(w, r)
	if !ok {
		return
	}
	if err := s.Store.RequestChatStop(r.Context(), c.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(204)
}

// ---------- attachments ----------

// imageTypes are the pictures Chat accepts, by sniffed content type. Other
// files are accepted when internal/docs can read them as documents.
var imageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// docReadTimeout bounds reading one uploaded document.
const docReadTimeout = time.Minute

// readDocument extracts a document's text in the background, within
// docReadTimeout. PDFs without text (scans) are accepted with no text.
func (s *Server) readDocument(ctx context.Context, name string, data []byte) (docs.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, docReadTimeout)
	defer cancel()
	type out struct {
		r   docs.Result
		err error
	}
	ch := make(chan out, 1)
	go func() {
		r, err := docs.ExtractLooseWith(ctx, name, data, s.office)
		if err == nil && r.Kind != "pdf" && !docs.HasText(r.Text) {
			err = errors.New("no text found in this document")
		}
		ch <- out{r, err}
	}()
	select {
	case o := <-ch:
		return o.r, o.err
	case <-ctx.Done():
		return docs.Result{}, errors.New("reading this document took too long")
	}
}

func attachmentInfo(a *store.ChatAttachment) chat.AttachmentInfo {
	return chat.AttachmentInfo{ID: a.ID, Name: a.Name, MediaType: a.MediaType, Size: a.Size, Pages: a.Pages, Read: a.TextSource}
}

var lastAttachmentPrune atomic.Int64

func (s *Server) uploadChatAttachment(w http.ResponseWriter, r *http.Request) {
	name, ok := fileName(r.URL.Query().Get("name"))
	if !ok {
		writeErr(w, 400, "?name= must be a file name without slashes")
		return
	}
	uid := principal(r).User.ID
	if now := time.Now().Unix(); now-lastAttachmentPrune.Load() > 600 {
		lastAttachmentPrune.Store(now)
		if _, err := s.Store.PruneChatAttachments(r.Context(), time.Now().Add(-unsentAttachmentMaxAge)); err != nil {
			slog.Warn("prune chat attachments", "err", err)
		}
	}
	if n, err := s.Store.CountUnboundChatAttachments(r.Context(), uid); err != nil {
		s.internal(w, r, err)
		return
	} else if n >= maxUnsentAttachments {
		writeErr(w, 400, "too many files waiting to be sent; send or remove some")
		return
	}
	_ = http.NewResponseController(w).SetReadDeadline(time.Now().Add(transferWindow))
	data, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytes(err) {
			writeErr(w, 413, fmt.Sprintf("files are limited to %d MiB", s.Cfg.Chat.Attachments.MaxBytes>>20))
			return
		}
		writeErr(w, 400, "upload failed")
		return
	}
	if len(data) == 0 {
		writeErr(w, 400, "empty file")
		return
	}
	// The type comes from the bytes, not from what the client claims.
	mt := http.DetectContentType(data)
	if mt == "image/jpg" {
		mt = "image/jpeg"
	}
	a := &store.ChatAttachment{UserID: uid, Name: name, MediaType: mt, Data: data}
	if !imageTypes[mt] {
		if mt != "application/pdf" && !docs.Looks(name, data[:min(len(data), 512)]) {
			writeErr(w, 415, "only images (PNG, JPEG, GIF, WebP) and documents (PDF, Word, Excel, PowerPoint, OpenDocument, EPUB, email, web pages and text files) can be attached")
			return
		}
		res, err := s.readDocument(r.Context(), name, data)
		if err != nil {
			writeErr(w, 415, "couldn't read "+name+": "+err.Error())
			return
		}
		a.MediaType = docs.Type(res.Kind)
		if res.Kind == "pdf" {
			a.MediaType = "application/pdf"
		}
		if docs.HasText(res.Text) {
			a.Text, a.Pages, a.TextSource = res.Text, res.Pages, store.TextFromDocument
		} else {
			a.Pages = res.Pages // a scan: pages without text, for a vision model to read
		}
	}
	// Blocked content is refused now; masked and warned content is
	// reported when the message is sent.
	if _, ok := s.guardCheck(w, r, a.UserID, false, false, guardText{"file", a.Text}); !ok {
		return
	}
	if err := s.Store.CreateChatAttachment(r.Context(), a); err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 201, attachmentInfo(a))
}

func (s *Server) downloadChatAttachment(w http.ResponseWriter, r *http.Request) {
	a, err := s.Store.GetChatAttachment(r.Context(), r.PathValue("id"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.internal(w, r, err)
		return
	}
	ok := false
	if err == nil {
		if ok, err = s.chatAttachmentReadable(r, a); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	if !ok {
		writeErr(w, 404, "attachment not found")
		return
	}
	// Pictures show inline; everything else downloads, and documents that a
	// browser could render (HTML, text) are sent as plain bytes.
	disp, ct := "inline", a.MediaType
	if !imageTypes[a.MediaType] {
		disp = "attachment"
		if ct != "application/pdf" {
			ct = "application/octet-stream"
		}
	}
	w.Header().Set("Content-Type", ct)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disp, map[string]string{"filename": a.Name}))
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Header().Set("Content-Length", strconv.Itoa(len(a.Data)))
	_, _ = w.Write(a.Data)
}

func (s *Server) deleteChatAttachment(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteUnboundChatAttachment(r.Context(), principal(r).User.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "attachment not found or already sent")
			return
		}
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(204)
}

// ---------- chat projects ----------

type chatProjectInput struct {
	Name         *string `json:"name"`
	Description  *string `json:"description"`
	Instructions *string `json:"instructions"`
}

func applyChatProject(p *store.ChatProject, in chatProjectInput) string {
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" || !textOK(n, 200) {
			return "name must be 1-200 bytes"
		}
		p.Name = n
	}
	if in.Description != nil {
		if !textOK(*in.Description, 2000) {
			return "description is limited to 2000 bytes"
		}
		p.Description = *in.Description
	}
	if in.Instructions != nil {
		if !textOK(*in.Instructions, 50000) {
			return "instructions are limited to 50000 bytes"
		}
		p.Instructions = *in.Instructions
	}
	return ""
}

func (s *Server) listChatProjects(w http.ResponseWriter, r *http.Request) {
	list := s.Store.ListChatProjects
	if r.URL.Query().Get("scope") == "shared" {
		list = s.Store.ListChatProjectsSharedWith
	}
	ps, err := list(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, ps)
}

func (s *Server) createChatProject(w http.ResponseWriter, r *http.Request) {
	var in chatProjectInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.Name == nil {
		writeErr(w, 400, "name is required")
		return
	}
	uid := principal(r).User.ID
	if n, err := s.Store.CountChatProjects(r.Context(), uid); err != nil {
		s.internal(w, r, err)
		return
	} else if n >= s.Cfg.Chat.Projects.MaxProjects {
		writeErr(w, 400, "project limit reached")
		return
	}
	p := &store.ChatProject{UserID: uid}
	if msg := applyChatProject(p, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.CreateChatProject(r.Context(), p); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat_project.create", p.ID, nil)
	writeJSON(w, 201, p)
}

func (s *Server) getChatProject(w http.ResponseWriter, r *http.Request) {
	p, access, ok := s.loadReadableChatProject(w, r)
	if !ok {
		return
	}
	files, err := s.Store.ListChatProjectFiles(r.Context(), p.ID, false)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	// A team sees the project's instructions and files, never the owner's
	// chats in it.
	chats := []*store.Chat{}
	if access == accessOwner {
		if chats, err = s.Store.ListChats(r.Context(), p.UserID, p.ID, maxChatsListed); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	writeJSON(w, 200, map[string]any{"project": p, "files": files, "chats": chats, "access": access})
}

func (s *Server) updateChatProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadChatProject(w, r)
	if !ok {
		return
	}
	var in chatProjectInput
	if !readJSON(w, r, &in) {
		return
	}
	if msg := applyChatProject(p, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.UpdateChatProject(r.Context(), p); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat_project.update", p.ID, nil)
	writeJSON(w, 200, p)
}

func (s *Server) deleteChatProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadChatProject(w, r)
	if !ok {
		return
	}
	if err := s.Store.DeleteChatProject(r.Context(), p.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat_project.delete", p.ID, nil)
	w.WriteHeader(204)
}

// uploadChatProjectFile adds a text knowledge file (body: the file).
func (s *Server) uploadChatProjectFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadChatProject(w, r)
	if !ok {
		return
	}
	name, ok := fileName(r.URL.Query().Get("name"))
	if !ok {
		writeErr(w, 400, "?name= must be a file name without slashes")
		return
	}
	lim := s.Cfg.Chat.Projects
	data, err := io.ReadAll(r.Body)
	if err != nil {
		if isMaxBytes(err) {
			writeErr(w, 413, "the file exceeds the project's size limit")
			return
		}
		writeErr(w, 400, "upload failed")
		return
	}
	if !utf8.Valid(data) || strings.ContainsRune(string(data), 0) {
		writeErr(w, 415, "knowledge files must be text (UTF-8), such as .txt, .md, .csv or source code")
		return
	}
	n, size, err := s.Store.ChatProjectFilesSize(r.Context(), p.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if n >= lim.MaxFiles {
		writeErr(w, 400, fmt.Sprintf("projects hold at most %d files", lim.MaxFiles))
		return
	}
	if size+int64(len(data)) > lim.MaxTotalBytes {
		writeErr(w, 413, "the project's files would exceed its size limit")
		return
	}
	f := &store.ChatProjectFile{ProjectID: p.ID, UserID: p.UserID, Name: name, Content: string(data)}
	if _, ok := s.guardCheck(w, r, p.UserID, false, false, guardText{"file", f.Content}); !ok {
		return
	}
	if err := s.Store.CreateChatProjectFile(r.Context(), f); err != nil {
		s.internal(w, r, err)
		return
	}
	if u := principal(r).User; u.ID == f.UserID {
		s.Semantic.IndexSoon(u, store.EmbedChatProjectFile, f.ID)
	}
	f.Content = ""
	writeJSON(w, 201, f)
}

func (s *Server) getChatProjectFile(w http.ResponseWriter, r *http.Request) {
	p, _, ok := s.loadReadableChatProject(w, r)
	if !ok {
		return
	}
	files, err := s.Store.ListChatProjectFiles(r.Context(), p.ID, true)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	for _, f := range files {
		if f.ID == r.PathValue("fid") {
			writeJSON(w, 200, f)
			return
		}
	}
	writeErr(w, 404, "file not found")
}

func (s *Server) deleteChatProjectFile(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadChatProject(w, r)
	if !ok {
		return
	}
	if err := s.Store.DeleteChatProjectFile(r.Context(), p.ID, r.PathValue("fid")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "file not found")
			return
		}
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(204)
}

// ---------- memories and settings ----------

func (s *Server) getChatSettings(w http.ResponseWriter, r *http.Request) {
	on, err := s.Store.ChatMemoryEnabled(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	c := s.Cfg.Chat
	writeJSON(w, 200, map[string]any{
		"memory_enabled":    on,
		"memory_available":  !c.Memory.Disabled,
		"memory_max_chars":  c.Memory.MaxChars,
		"web_fetch":         !c.WebFetch.Disabled,
		"web_fetch_hosts":   orEmpty(c.WebFetch.AllowedHosts),
		"max_message_chars": c.MaxMessageChars,
		"attachments":       map[string]any{"max_bytes": c.Attachments.MaxBytes, "max_per_message": c.Attachments.MaxPerMessage},
		"document_types":    docs.Extensions(),
		"web_search":        searchName(s.Chat),
		"images":            s.imageSettings(principal(r).User.Role),
		"code":              s.codeSettings(principal(r).User.Role),
		"research":          s.researchSettings(principal(r).User.Role),
		"project_limits":    map[string]any{"max_files": c.Projects.MaxFiles, "max_total_bytes": c.Projects.MaxTotalBytes},
		"assistants": map[string]any{"enabled": !c.Assistants.Disabled, "can_create": !c.Assistants.Disabled && c.Assistants.CanCreate(principal(r).User.Role),
			"max_files": c.Assistants.MaxFiles, "max_total_bytes": c.Assistants.MaxTotalBytes, "max_starters": maxAssistantStarters,
			"max_editors": c.Assistants.MaxEditors},
	})
}

type chatSettingsInput struct {
	MemoryEnabled *bool `json:"memory_enabled"`
}

func (s *Server) putChatSettings(w http.ResponseWriter, r *http.Request) {
	var in chatSettingsInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.MemoryEnabled != nil {
		if err := s.Store.SetChatMemoryEnabled(r.Context(), principal(r).User.ID, *in.MemoryEnabled); err != nil {
			s.internal(w, r, err)
			return
		}
		s.audit(r, "chat.memory.settings", principal(r).User.ID, map[string]bool{"enabled": *in.MemoryEnabled})
	}
	s.getChatSettings(w, r)
}

func (s *Server) listChatMemories(w http.ResponseWriter, r *http.Request) {
	ms, err := s.Store.ListChatMemories(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, ms)
}

type memoryInput struct {
	Content string `json:"content"`
}

func (s *Server) memoryText(w http.ResponseWriter, in memoryInput) (string, bool) {
	c := strings.Join(strings.Fields(in.Content), " ")
	if c == "" || !textOK(c, s.Cfg.Chat.Memory.MaxChars*4) || utf8.RuneCountInString(c) > s.Cfg.Chat.Memory.MaxChars {
		writeErr(w, 400, fmt.Sprintf("a memory is 1-%d characters", s.Cfg.Chat.Memory.MaxChars))
		return "", false
	}
	return c, true
}

func (s *Server) createChatMemory(w http.ResponseWriter, r *http.Request) {
	var in memoryInput
	if !readJSON(w, r, &in) {
		return
	}
	content, ok := s.memoryText(w, in)
	if !ok {
		return
	}
	uid := principal(r).User.ID
	if _, ok := s.guardCheck(w, r, uid, false, false, guardText{"memory", content}); !ok {
		return
	}
	if n, err := s.Store.CountChatMemories(r.Context(), uid); err != nil {
		s.internal(w, r, err)
		return
	} else if n >= s.Cfg.Chat.Memory.MaxItems {
		writeErr(w, 400, "memory is full; delete some first")
		return
	}
	m := &store.ChatMemory{UserID: uid, Content: content}
	if err := s.Store.CreateChatMemory(r.Context(), m); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.memory.save", m.ID, map[string]string{"by": "user"})
	writeJSON(w, 201, m)
}

func (s *Server) updateChatMemory(w http.ResponseWriter, r *http.Request) {
	var in memoryInput
	if !readJSON(w, r, &in) {
		return
	}
	content, ok := s.memoryText(w, in)
	if !ok {
		return
	}
	if _, ok := s.guardCheck(w, r, principal(r).User.ID, false, false, guardText{"memory", content}); !ok {
		return
	}
	if err := s.Store.UpdateChatMemory(r.Context(), principal(r).User.ID, r.PathValue("id"), content); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "memory not found")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.memory.update", r.PathValue("id"), map[string]string{"by": "user"})
	w.WriteHeader(204)
}

func (s *Server) deleteChatMemory(w http.ResponseWriter, r *http.Request) {
	if err := s.Store.DeleteChatMemory(r.Context(), principal(r).User.ID, r.PathValue("id")); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, "memory not found")
			return
		}
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.memory.delete", r.PathValue("id"), map[string]string{"by": "user"})
	w.WriteHeader(204)
}

func (s *Server) deleteChatMemories(w http.ResponseWriter, r *http.Request) {
	uid := principal(r).User.ID
	if err := s.Store.DeleteChatMemories(r.Context(), uid); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "chat.memory.clear", uid, nil)
	w.WriteHeader(204)
}

// chatRoutes are the Chat API routes, all off when chat.disabled is set.
func (s *Server) chatRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	rs := []route{
		a("GET", "/v1/chats", auth.PermSessionReadOwn, s.listChats),
		a("POST", "/v1/chats", auth.PermSessionCreate, s.createChat),
		a("GET", "/v1/chats/{id}", auth.PermSessionReadOwn, s.getChat),
		a("PATCH", "/v1/chats/{id}", auth.PermSessionRunOwn, s.updateChat),
		a("DELETE", "/v1/chats/{id}", auth.PermSessionDelete, s.deleteChat),
		a("POST", "/v1/chats/{id}/messages", auth.PermSessionRunOwn, s.postChatMessage),
		a("POST", "/v1/chats/{id}/regenerate", auth.PermSessionRunOwn, s.regenerateChat),
		a("POST", "/v1/chats/{id}/research", auth.PermSessionRunOwn, s.startResearch),
		a("POST", "/v1/chats/{id}/leaf", auth.PermSessionReadOwn, s.setChatLeaf),
		a("POST", "/v1/chats/{id}/stop", auth.PermSessionRunOwn, s.stopChat),
		a("GET", "/v1/chats/{id}/context", auth.PermSessionReadOwn, s.chatContext),
		a("POST", "/v1/chats/{id}/compact", auth.PermSessionRunOwn, s.compactChat),
		a("POST", "/v1/chats/{id}/approvals/{aid}", auth.PermSessionRunOwn, s.decideChatApproval),
		a("GET", "/v1/chats/{id}/artifacts/{aid}/versions/{n}", auth.PermSessionReadOwn, s.getArtifactVersion),
		a("GET", "/v1/chats/{id}/artifacts/{aid}/versions/{n}/download", auth.PermSessionReadOwn, s.downloadArtifactVersion),
		a("POST", "/v1/chats/{id}/artifacts/{aid}/versions", auth.PermSessionRunOwn, s.editArtifact),
		a("POST", "/v1/chats/{id}/artifacts/{aid}/save", auth.PermSessionCreate, s.saveArtifact),
		a("GET", "/v1/artifacts", auth.PermSessionReadOwn, s.listArtifacts),
		a("GET", "/v1/chats/{id}/shares", auth.PermSessionReadOwn, s.listChatShares),
		a("POST", "/v1/chats/{id}/shares", auth.PermSessionRunOwn, s.addChatShare),
		a("DELETE", "/v1/chats/{id}/shares/{user_id}", auth.PermSessionReadOwn, s.removeChatShare),
		a("POST", "/v1/chat/attachments", auth.PermSessionRunOwn, s.uploadChatAttachment),
		a("GET", "/v1/chat/attachments/{id}", auth.PermSessionReadOwn, s.downloadChatAttachment),
		a("DELETE", "/v1/chat/attachments/{id}", auth.PermSessionRunOwn, s.deleteChatAttachment),
		a("GET", "/v1/chat/projects", auth.PermSessionReadOwn, s.listChatProjects),
		a("POST", "/v1/chat/projects", auth.PermSessionCreate, s.createChatProject),
		a("GET", "/v1/chat/projects/{id}", auth.PermSessionReadOwn, s.getChatProject),
		a("PATCH", "/v1/chat/projects/{id}", auth.PermSessionCreate, s.updateChatProject),
		a("DELETE", "/v1/chat/projects/{id}", auth.PermSessionCreate, s.deleteChatProject),
		a("POST", "/v1/chat/projects/{id}/files", auth.PermSessionCreate, s.uploadChatProjectFile),
		a("GET", "/v1/chat/projects/{id}/files/{fid}", auth.PermSessionReadOwn, s.getChatProjectFile),
		a("DELETE", "/v1/chat/projects/{id}/files/{fid}", auth.PermSessionCreate, s.deleteChatProjectFile),
		a("GET", "/v1/chat/settings", auth.PermSessionReadOwn, s.getChatSettings),
		a("PUT", "/v1/chat/settings", auth.PermSessionRunOwn, s.putChatSettings),
		a("GET", "/v1/chat/memories", auth.PermSessionReadOwn, s.listChatMemories),
		a("POST", "/v1/chat/memories", auth.PermSessionRunOwn, s.createChatMemory),
		a("DELETE", "/v1/chat/memories", auth.PermSessionRunOwn, s.deleteChatMemories),
		a("PATCH", "/v1/chat/memories/{id}", auth.PermSessionRunOwn, s.updateChatMemory),
		a("DELETE", "/v1/chat/memories/{id}", auth.PermSessionRunOwn, s.deleteChatMemory),
	}
	for i := range rs {
		rs[i].h = s.chatOn(rs[i].h)
	}
	return rs
}
