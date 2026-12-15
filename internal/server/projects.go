package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/egress"
	"github.com/pcmerc/llm-open-harness/internal/gitrepo"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

const maxProjectsPerUser = 200

// owned loads a record by the {id} path value and checks that the caller
// owns it or holds allPerm ("" = owner only). Missing and forbidden both
// give 404.
func owned[T any](s *Server, w http.ResponseWriter, r *http.Request, what string, allPerm auth.Permission,
	get func(id string) (*T, error), owner func(*T) string) (*T, bool) {
	x, err := get(r.PathValue("id"))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			writeErr(w, 404, what+" not found")
		} else {
			s.internal(w, r, err)
		}
		return nil, false
	}
	p := principal(r)
	if owner(x) != p.User.ID && (allPerm == "" || !p.Can(allPerm)) {
		writeErr(w, 404, what+" not found")
		return nil, false
	}
	return x, true
}

func (s *Server) loadProject(w http.ResponseWriter, r *http.Request, allPerm auth.Permission) (*store.Project, bool) {
	return owned(s, w, r, "project", allPerm, func(id string) (*store.Project, error) { return s.Store.GetProject(r.Context(), id) },
		func(p *store.Project) string { return p.UserID })
}

// textOK checks a user-supplied string's length and encoding.
func textOK(v string, maxBytes int) bool {
	return len(v) <= maxBytes && utf8.ValidString(v) && !strings.ContainsRune(v, 0)
}

// validateRunConfig checks verify commands and tool names for role.
func (s *Server) validateRunConfig(role string, verify, autoApprove, disabled []string) string {
	if len(verify) > 10 {
		return "at most 10 verify commands"
	}
	for _, c := range verify {
		if len(c) > 4096 || strings.TrimSpace(c) == "" || !utf8.ValidString(c) {
			return "invalid verify command"
		}
	}
	for _, list := range [][]string{autoApprove, disabled} {
		if len(list) > 200 {
			return "too many tools listed"
		}
		for _, t := range list {
			if s.extraToolName(t) {
				continue
			}
			if _, ok := s.Runner.Tools.Get(t, role); !ok {
				return "unknown tool " + t
			}
		}
	}
	return ""
}

// extraToolName reports whether name is a tool offered per run rather
// than from the registry: web search, subagents and Git.
func (s *Server) extraToolName(name string) bool {
	switch {
	case name == agent.WebSearchName && s.Runner.Search != nil:
		return true
	case name == agent.SubagentToolName && !s.Cfg.Agent.Subagents.Disabled:
		return true
	case s.Cfg.Git.Enabled && slices.Contains(GitToolNames, name):
		return true
	}
	return false
}

// validateSubagents checks a project's subagent definitions: names,
// text, tools the role has and models it may use with tools.
func (s *Server) validateSubagents(role string, defs []config.SubagentDef) string {
	if len(defs) > 20 {
		return "at most 20 subagents"
	}
	modelOK := func(alias string) bool {
		m, ok := s.Models.Model(alias)
		return ok && m.AllowedFor(role) && m.ToolsEnabled()
	}
	seen := map[string]bool{}
	for i := range defs {
		d := &defs[i]
		d.Name = strings.TrimSpace(d.Name)
		d.Description = strings.TrimSpace(d.Description)
		if msg := config.ValidateSubagent(*d, modelOK); msg != "" {
			return msg
		}
		if !textOK(d.Instructions, 20000) || !textOK(d.Description, 300) {
			return "subagent " + d.Name + ": text is not valid"
		}
		if seen[d.Name] {
			return "duplicate subagent " + d.Name
		}
		seen[d.Name] = true
		for _, t := range d.Tools {
			if t == agent.SubagentToolName {
				return "subagents can't start subagents"
			}
			if _, ok := s.Runner.Tools.Get(t, role); !ok && !s.extraToolName(t) {
				return "subagent " + d.Name + ": unknown tool " + t
			}
		}
	}
	return ""
}

// validateProjectRepo checks a project's default repository: a
// configured host and an allowed name. Access is checked when a session
// starts, with the account of whoever starts it.
func (s *Server) validateProjectRepo(r *store.RepoSpec) string {
	if r == nil {
		return ""
	}
	if !s.Cfg.Git.Enabled {
		return "Git repositories are turned off"
	}
	h, ok := s.Cfg.Git.Host(r.Host)
	if !ok {
		return "unknown Git host"
	}
	r.Repo = strings.TrimSuffix(strings.Trim(strings.TrimSpace(r.Repo), "/"), ".git")
	if !gitrepo.ValidRepo(h.Type, r.Repo) {
		return "repo must be owner/name"
	}
	if !h.RepoAllowed(r.Repo) {
		return "this repository isn't allowed on this server"
	}
	if r.Branch != "" && !gitrepo.ValidBranch(r.Branch) {
		return "invalid branch name"
	}
	return ""
}

// validateEgressHosts checks a project's network setting: every host must
// already be allowed by sandbox.egress.allowed_hosts (projects can only
// narrow the admin list). An empty list (network off) is always valid.
func (s *Server) validateEgressHosts(hosts *[]string) string {
	if hosts == nil || len(*hosts) == 0 {
		return ""
	}
	if s.Cfg.Sandbox.Network != "proxy" {
		return "sandbox network access is not enabled on this server"
	}
	if len(*hosts) > 100 {
		return "at most 100 network hosts"
	}
	for _, h := range *hosts {
		if err := egress.ValidPattern(h); err != nil {
			return err.Error()
		}
		if !egress.Covered(h, s.Cfg.Sandbox.Egress.AllowedHosts) {
			return "host " + h + " is not in the server's sandbox network allowlist"
		}
	}
	return ""
}

type projectInput struct {
	Name         *string              `json:"name"`
	Description  *string              `json:"description"`
	Instructions *string              `json:"instructions"`
	Memory       *string              `json:"memory"`
	DefaultModel *string              `json:"default_model"`
	Config       *store.ProjectConfig `json:"config"`
}

// apply validates in and copies set fields into p.
func (s *Server) applyProject(r *http.Request, p *store.Project, in projectInput) string {
	role := principal(r).User.Role
	if in.Name != nil {
		n := strings.TrimSpace(*in.Name)
		if n == "" || !textOK(n, 120) {
			return "name is required (max 120 bytes)"
		}
		p.Name = n
	}
	for _, f := range []struct {
		v   *string
		dst *string
		max int
		nm  string
	}{{in.Description, &p.Description, 2000, "description"}, {in.Instructions, &p.Instructions, 20000, "instructions"}, {in.Memory, &p.Memory, 20000, "memory"}} {
		if f.v != nil {
			if !textOK(*f.v, f.max) {
				return f.nm + " is too long or not valid text"
			}
			*f.dst = *f.v
		}
	}
	if in.DefaultModel != nil {
		if *in.DefaultModel != "" {
			if m, ok := s.Models.Model(*in.DefaultModel); !ok || !m.AllowedFor(role) {
				return "unknown or unauthorized model"
			}
		}
		p.DefaultModel = *in.DefaultModel
	}
	if in.Config != nil {
		if msg := s.validateRunConfig(role, in.Config.VerifyCommands, in.Config.AutoApprove, in.Config.DisabledTools); msg != "" {
			return msg
		}
		if msg := s.validateEgressHosts(in.Config.EgressHosts); msg != "" {
			return msg
		}
		if msg := s.validateProjectRepo(in.Config.Repo); msg != "" {
			return msg
		}
		if len(in.Config.Subagents) > 0 && s.Cfg.Agent.Subagents.Disabled {
			return "subagents are turned off on this server"
		}
		if msg := s.validateSubagents(role, in.Config.Subagents); msg != "" {
			return msg
		}
		p.Config = *in.Config
	}
	return ""
}

func (s *Server) listProjects(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	uid := p.User.ID
	if r.URL.Query().Get("all") == "true" && p.Can(auth.PermSessionReadAll) {
		uid = ""
	}
	ps, err := s.Store.ListProjects(r.Context(), uid)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, ps)
}

func (s *Server) createProject(w http.ResponseWriter, r *http.Request) {
	var in projectInput
	if !readJSON(w, r, &in) {
		return
	}
	if in.Name == nil {
		writeErr(w, 400, "name is required")
		return
	}
	uid := principal(r).User.ID
	if n, err := s.Store.CountProjects(r.Context(), uid); err != nil {
		s.internal(w, r, err)
		return
	} else if n >= maxProjectsPerUser {
		writeErr(w, 400, "project limit reached")
		return
	}
	p := &store.Project{UserID: uid}
	if msg := s.applyProject(r, p, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.CreateProject(r.Context(), p); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "project.create", p.ID, map[string]any{"name": p.Name})
	writeJSON(w, 201, p)
}

func (s *Server) getProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r, auth.PermSessionReadAll)
	if !ok {
		return
	}
	sessions, err := s.Store.ListSessionsIn(r.Context(), p.UserID, p.ID, 200)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"project": p, "sessions": sessions})
}

func (s *Server) updateProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	var in projectInput
	if !readJSON(w, r, &in) {
		return
	}
	if msg := s.applyProject(r, p, in); msg != "" {
		writeErr(w, 400, msg)
		return
	}
	if err := s.Store.UpdateProject(r.Context(), p); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "project.update", p.ID, map[string]any{"instructions_changed": in.Instructions != nil, "memory_changed": in.Memory != nil,
		"config_changed": in.Config != nil})
	writeJSON(w, 200, p)
}

func (s *Server) deleteProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.loadProject(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	if err := s.Store.DeleteProject(r.Context(), p.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "project.delete", p.ID, map[string]any{"name": p.Name})
	w.WriteHeader(204)
}

// ownedProjectFor returns the project if id is empty or owned by userID.
func (s *Server) ownedProjectFor(ctx context.Context, id, userID string) (*store.Project, bool) {
	if id == "" {
		return nil, true
	}
	p, err := s.Store.GetProject(ctx, id)
	if err != nil || p.UserID != userID {
		return nil, false
	}
	return p, true
}

// updateSession edits a session's title, project and settings.
func (s *Server) updateSession(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.loadOwnedSession(w, r, auth.PermSessionAdminAll)
	if !ok {
		return
	}
	var in struct {
		Title     *string `json:"title"`
		ProjectID *string `json:"project_id"`
		Model     *string `json:"model"`
		Config    *struct {
			SystemPrompt   *string   `json:"system_prompt"`
			VerifyCommands *[]string `json:"verify_commands"`
			AutoApprove    *[]string `json:"auto_approve"`
			DisabledTools  *[]string `json:"disabled_tools"`
			Effort         *string   `json:"effort"`
			CompactAt      *float64  `json:"compact_at"`
		} `json:"config"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	owner, err := s.Store.GetUser(r.Context(), sess.UserID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if in.Title != nil {
		if !textOK(*in.Title, 200) {
			writeErr(w, 400, "title too long")
			return
		}
		sess.Title = strings.TrimSpace(*in.Title)
	}
	if in.Model != nil && *in.Model != sess.Model {
		// Checked against the owner's role: the run is billed to the owner.
		if m, ok := s.Models.Model(*in.Model); !ok || !m.AllowedFor(owner.Role) {
			writeErr(w, 400, "unknown or unauthorized model")
			return
		}
		if sess.Status == agent.StatusRunning || sess.Status == agent.StatusWaiting {
			writeErr(w, 409, "session is running; change the model between turns")
			return
		}
		sess.Model = *in.Model
		// A level the new model doesn't offer falls back to its default.
		if m, _ := s.Models.Model(sess.Model); !slices.Contains(m.Efforts, sess.Config.Effort) {
			sess.Config.Effort = ""
		}
	}
	if in.ProjectID != nil {
		if _, ok := s.ownedProjectFor(r.Context(), *in.ProjectID, sess.UserID); !ok {
			writeErr(w, 400, "unknown project")
			return
		}
		sess.ProjectID = *in.ProjectID
	}
	if c := in.Config; c != nil {
		cfg := sess.Config
		if c.SystemPrompt != nil {
			if !textOK(*c.SystemPrompt, 20000) {
				writeErr(w, 400, "instructions too long")
				return
			}
			cfg.SystemPrompt = *c.SystemPrompt
		}
		if c.VerifyCommands != nil {
			cfg.VerifyCommands = *c.VerifyCommands
		}
		if c.AutoApprove != nil {
			cfg.AutoApprove = *c.AutoApprove
		}
		if c.DisabledTools != nil {
			cfg.DisabledTools = *c.DisabledTools
		}
		if c.Effort != nil {
			// Takes effect from the next turn; empty means the model default.
			if m, _ := s.Models.Model(sess.Model); *c.Effort != "" && !slices.Contains(m.Efforts, *c.Effort) {
				writeErr(w, 400, "effort is not offered for this model")
				return
			}
			cfg.Effort = *c.Effort
		}
		if c.CompactAt != nil {
			// 0 is the server's setting; a session may only compact sooner.
			if v := *c.CompactAt; v != 0 && (v < agent.MinCompactAt || v > s.Cfg.Agent.CompactionRatio) {
				writeErr(w, 400, fmt.Sprintf("compact_at must be 0 (the server's setting) or from %.2f to %.2f", agent.MinCompactAt, s.Cfg.Agent.CompactionRatio))
				return
			}
			cfg.CompactAt = *c.CompactAt
		}
		if msg := s.validateRunConfig(owner.Role, cfg.VerifyCommands, cfg.AutoApprove, cfg.DisabledTools); msg != "" {
			writeErr(w, 400, msg)
			return
		}
		sess.Config = cfg
	}
	if err := s.Store.UpdateSession(r.Context(), sess); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "session.update", sess.ID, map[string]any{"title": in.Title != nil, "project": in.ProjectID, "model": in.Model, "config": in.Config != nil,
		"auto_approve": sess.Config.AutoApprove, "disabled_tools": sess.Config.DisabledTools, "effort": sess.Config.Effort, "compact_at": sess.Config.CompactAt})
	writeJSON(w, 200, sess)
}
