package server

// Endpoints behind the session rail (the right-hand panel): Environment,
// Context and Changes. Outputs is built by the UI from the event stream.

import (
	"errors"
	"log/slog"
	"net/http"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/budget"
	"github.com/pcmerc/llm-open-harness/internal/changes"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

var isolation = map[string]string{
	"docker":      "Each command runs in a fresh container: no network unless enabled, read-only root filesystem, no capabilities, non-root.",
	"kubernetes":  "Each command runs in a fresh, locked-down Kubernetes pod with a default-deny network policy.",
	"firecracker": "Each command runs in its own Firecracker microVM with a separate kernel.",
	"local":       "Commands run directly on the server with no isolation (development only).",
	"none":        "Command execution is disabled; the agent can only use file and API tools.",
}

func (s *Server) environment(w http.ResponseWriter, r *http.Request) {
	sess, access, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	owner, err := s.Store.GetUser(r.Context(), sess.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	var project *store.Project
	if sess.ProjectID != "" {
		if project, err = s.Store.GetProject(r.Context(), sess.ProjectID); err != nil && !errors.Is(err, store.ErrNotFound) {
			s.internal(w, r, err)
			return
		}
	}
	sb := s.Cfg.Sandbox
	sandbox := map[string]any{"mode": sb.Mode, "isolation": isolation[sb.Mode], "network": sb.Network, "timeout": sb.Timeout.String()}
	if sb.Mode != "local" && sb.Mode != "none" {
		sandbox["image"], sandbox["cpus"], sandbox["memory"], sandbox["pids_limit"] = sb.Image, sb.CPUs, sb.Memory, sb.PidsLimit
		if sb.Runtime != "" {
			sandbox["runtime"] = sb.Runtime
		}
	}
	model := map[string]any{"alias": sess.Model}
	disabled := agent.DisabledTools(project, sess)
	if m, ok := s.Models.Model(sess.Model); ok {
		model["provider"], model["model"], model["context_window"], model["prompt_cache"] = m.ModelConfig.Provider, m.Model, m.ContextWindow, m.Cache
		// What the composer's paper clip can attach for this model.
		model["attachments"], model["read_by_vision"] = nonNil(m.Media), nonNil(s.Chat.Vision.Kinds(m))
	}
	attach := map[string]any{"max_bytes": s.Cfg.Chat.Attachments.MaxBytes, "max_per_message": s.Cfg.Chat.Attachments.MaxPerMessage}
	search := ""
	if s.Runner.Search != nil && !disabled[agent.WebSearchName] {
		search = s.Runner.Search.Name()
	}
	tools := s.toolsFor(owner.Role, sess.Config.AutoApprove)
	if s.Cfg.Git.Enabled {
		if sr, err := s.Store.GetSessionRepo(r.Context(), sess.ID); err == nil && sr != nil {
			tools = append(tools, s.gitToolsFor(owner.Role, sess.Config.AutoApprove)...)
		}
	}
	type toolState struct {
		toolInfo
		Enabled           bool `json:"enabled"`
		DisabledBySelf    bool `json:"disabled_by_session"`
		DisabledByProject bool `json:"disabled_by_project"`
	}
	ts := make([]toolState, 0, len(tools))
	for _, t := range tools {
		st := toolState{toolInfo: t, Enabled: !disabled[t.Name]}
		for _, d := range sess.Config.DisabledTools {
			st.DisabledBySelf = st.DisabledBySelf || d == t.Name
		}
		if project != nil {
			for _, d := range project.Config.DisabledTools {
				st.DisabledByProject = st.DisabledByProject || d == t.Name
			}
		}
		ts = append(ts, st)
	}
	out := map[string]any{
		"sandbox":     sandbox,
		"workspace":   map[string]any{"path": "/workspace", "session_id": sess.ID},
		"model":       model,
		"session":     map[string]any{"instructions": sess.Config.SystemPrompt, "verify_commands": sess.Config.VerifyCommands, "auto_approve": sess.Config.AutoApprove},
		"tools":       ts,
		"project":     nil,
		"attachments": attach,
		"web_search":  search,
	}
	if project != nil {
		out["project"] = map[string]any{"id": project.ID, "name": project.Name, "instructions": project.Instructions, "memory": project.Memory}
	}
	if access == accessShared {
		// Read-only guests see where the session runs, not the owner's
		// private instructions, project memory or verify commands.
		out["session"] = map[string]any{"auto_approve": sess.Config.AutoApprove}
		if project != nil {
			out["project"] = map[string]any{"name": project.Name}
		}
	}
	out["access"] = access
	writeJSON(w, 200, out)
}

func (s *Server) contextUsage(w http.ResponseWriter, r *http.Request) {
	sess, _, ok := s.loadReadableSession(w, r)
	if !ok {
		return
	}
	owner, err := s.Store.GetUser(r.Context(), sess.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	u, err := s.Runner.Context(r.Context(), sess, owner.Role)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, u)
}

// compactSession summarizes a session's older messages now. Only the
// owner (or an admin) may; it waits for no run: a running session is 409.
func (s *Server) compactSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	owner, err := s.Store.GetUser(r.Context(), sess.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	before, _ := s.Runner.Context(r.Context(), sess, owner.Role)
	err = s.Runner.CompactNow(r.Context(), sess, owner)
	switch {
	case errors.Is(err, agent.ErrBusy):
		writeErr(w, 409, "the session is running; compact it between turns")
		return
	case errors.Is(err, agent.ErrNothingToCompact):
		writeErr(w, 400, err.Error())
		return
	case err != nil:
		if errors.Is(err, agent.ErrBudget) {
			writeErr(w, 429, "your daily token budget is used up")
			return
		}
		if errors.As(err, new(*budget.Exceeded)) {
			writeErr(w, 429, err.Error())
			return
		}
		slog.Warn("compact session", "session", sess.ID, "err", err)
		writeErr(w, 502, "the model couldn't summarize the conversation; try again later")
		return
	}
	after, err := s.Runner.Context(r.Context(), sess, owner.Role)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	detail := map[string]any{"tokens_after": after.Tokens}
	if before != nil {
		detail["tokens_before"] = before.Tokens
	}
	s.audit(r, "session.compact", sess.ID, detail)
	writeJSON(w, 200, after)
}

func (s *Server) listChanges(w http.ResponseWriter, r *http.Request) {
	_, root, ok := s.openReadableWorkspace(w, r)
	if !ok {
		return
	}
	defer root.Close()
	if s.Runner.Changes == nil {
		writeJSON(w, 200, map[string]any{"tracking": false, "files": []any{}})
		return
	}
	sum, err := s.Runner.Changes.Summarize(r.PathValue("id"), root)
	if errors.Is(err, changes.ErrNoBaseline) {
		writeJSON(w, 200, map[string]any{"tracking": true, "baseline": false, "files": []any{}})
		return
	}
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"tracking": true, "baseline": true, "since": sum.Since, "files": sum.Files,
		"added": sum.Added, "removed": sum.Removed, "partial": sum.Partial})
}

func (s *Server) changeDiff(w http.ResponseWriter, r *http.Request) {
	name, err := archive.CleanName(r.URL.Query().Get("path"))
	if err != nil {
		writeErr(w, 400, "invalid path")
		return
	}
	_, root, ok := s.openReadableWorkspace(w, r)
	if !ok {
		return
	}
	defer root.Close()
	if s.Runner.Changes == nil {
		writeErr(w, 404, "change tracking is off")
		return
	}
	d, err := s.Runner.Changes.Diff(r.PathValue("id"), root, name)
	if err != nil {
		if errors.Is(err, changes.ErrNoBaseline) {
			writeErr(w, 404, "no changes recorded yet")
			return
		}
		fsError(w, err)
		return
	}
	writeJSON(w, 200, d)
}

// resetChanges takes a new baseline ("mark as reviewed").
func (s *Server) resetChanges(w http.ResponseWriter, r *http.Request) {
	sess, root, ok := s.openWorkspace(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	defer root.Close()
	if s.Runner.Changes == nil {
		writeErr(w, 404, "change tracking is off")
		return
	}
	if err := s.Runner.Changes.Reset(sess.ID, root); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "session.changes_reviewed", sess.ID, nil)
	w.WriteHeader(204)
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
