package server

import (
	"encoding/json"
	"github.com/pcmerc/llm-open-harness/internal/agent"
	"io"
	"net/http"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/policy"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// BuiltinTemplates are starter tasks shown in Explore. Administrators can
// add more under templates: in the config file.
var BuiltinTemplates = []config.Template{
	{Name: "Fix failing tests", Category: "Code", Description: "Run the test suite, find the cause of each failure and fix it.",
		Prompt: "Run the project's tests. For each failure, find the root cause and fix it. Don't skip or delete tests. Finish by running the full suite again and summarizing what you changed."},
	{Name: "Write tests for a module", Category: "Code", Description: "Add table-driven tests that cover edge cases.",
		Prompt: "Pick the least-tested module in this workspace (or the one I name), write focused tests that cover normal cases, edge cases and errors, and run them."},
	{Name: "Explain this codebase", Category: "Understand", Description: "A guided tour: layout, entry points, data flow.",
		Prompt: "Explore the workspace and write ARCHITECTURE-NOTES.md explaining the layout, the entry points, how data flows, and anything surprising. Don't change other files."},
	{Name: "Review a change", Category: "Review", Description: "Look for bugs, security issues and missing tests.",
		Prompt: "Review the code in this workspace for correctness bugs, security issues and missing tests. List findings by severity with file and line, and suggest fixes. Don't edit files."},
	{Name: "Upgrade dependencies", Category: "Maintain", Description: "Update dependencies and keep the build green.",
		Prompt: "Update this project's dependencies to their latest compatible versions, run the build and tests after each change, and report what changed and anything you held back."},
	{Name: "Summarize a data file", Category: "Data", Description: "Profile a CSV or JSON file and report what's in it.",
		Prompt: "Profile the data file I uploaded: row count, columns and types, missing values, outliers and notable patterns. Write the findings to SUMMARY.md."},
}

// toolInfo describes one tool for the Plugins page and the session rail.
type toolInfo struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Source      string `json:"source"` // built-in | mcp | git
	Server      string `json:"server,omitempty"`
	ReadOnly    bool   `json:"read_only"`
	Decision    string `json:"decision"` // allow | ask | deny for a typical call
	Reason      string `json:"reason"`
}

// toolsFor lists the tools role can use with their usual policy decision.
func (s *Server) toolsFor(role string, autoApprove []string) []toolInfo {
	specs := s.Runner.Tools.Specs(role)
	out := make([]toolInfo, 0, len(specs))
	for _, sp := range specs {
		t, _ := s.Runner.Tools.Get(sp.Name, role)
		ti := toolInfo{Name: sp.Name, Description: sp.Description, Source: "built-in", ReadOnly: t.ReadOnly()}
		if rest, ok := strings.CutPrefix(sp.Name, policy.MCPPrefix); ok {
			ti.Source = "mcp"
			ti.Server, _, _ = strings.Cut(rest, "__")
		}
		d := s.Runner.Policy.Decide(policy.Input{Role: role, Tool: sp.Name, ReadOnly: t.ReadOnly(), AutoApprove: autoApprove})
		ti.Decision, ti.Reason = string(d.Decision), d.Reason
		out = append(out, ti)
	}
	if !s.Cfg.Agent.Subagents.Disabled {
		d := s.Runner.Policy.Decide(policy.Input{Role: role, Tool: agent.SubagentToolName, ReadOnly: true, AutoApprove: autoApprove})
		out = append(out, toolInfo{Name: agent.SubagentToolName, Source: "built-in", ReadOnly: true, Decision: string(d.Decision), Reason: d.Reason,
			Description: "Hand a task to a subagent that works in the same workspace and reports back (each of its tool calls follows the same policy)."})
	}
	if s.Runner.Search != nil {
		// Offered only for messages sent with Search on.
		t := agent.WebSearchTool(s.Runner.Search)
		sp := t.Spec()
		d := s.Runner.Policy.Decide(policy.Input{Role: role, Tool: sp.Name, ReadOnly: true, AutoApprove: autoApprove})
		out = append(out, toolInfo{Name: sp.Name, Description: sp.Description, Source: "built-in", ReadOnly: true, Decision: string(d.Decision), Reason: d.Reason})
	}
	return out
}

// gitToolsFor lists the Git tools a session with a repository gets
// (git.enabled), so they can be auto-approved or turned off.
func (s *Server) gitToolsFor(role string, autoApprove []string) []toolInfo {
	var out []toolInfo
	for _, t := range []struct {
		name, desc string
		ro         bool
	}{
		{gitFetchName, "Fetch a branch of the session's repository into the workspace (runs on the server).", true},
		{gitPushName, "Push the workspace's latest commit to the session's own new branch (runs on the server with your Git account).", false},
		{gitPRName, "Open a pull or merge request from the session's pushed branch (runs on the server with your Git account).", false},
	} {
		d := s.Runner.Policy.Decide(policy.Input{Role: role, Tool: t.name, ReadOnly: t.ro, AutoApprove: autoApprove})
		out = append(out, toolInfo{Name: t.name, Description: t.desc, Source: "git", ReadOnly: t.ro, Decision: string(d.Decision), Reason: d.Reason})
	}
	return out
}

// plugins lists tools and MCP servers available to the caller.
func (s *Server) plugins(w http.ResponseWriter, r *http.Request) {
	p := principal(r)
	tools := s.toolsFor(p.User.Role, nil)
	if s.Cfg.Git.Enabled {
		tools = append(tools, s.gitToolsFor(p.User.Role, nil)...)
	}
	counts := map[string]int{}
	for _, t := range tools {
		if t.Server != "" {
			counts[t.Server]++
		}
	}
	type serverInfo struct {
		Name         string   `json:"name"`
		Transport    string   `json:"transport"`
		Status       string   `json:"status"` // connected | unavailable | not available to your role
		Tools        int      `json:"tools"`
		AllowedRoles []string `json:"allowed_roles,omitempty"`
		Network      string   `json:"network,omitempty"`
	}
	servers := []serverInfo{}
	admin := p.Can(auth.PermUsersManage)
	for _, c := range s.Cfg.MCPServers {
		allowed := len(c.AllowedRoles) == 0
		for _, ro := range c.AllowedRoles {
			allowed = allowed || ro == p.User.Role
		}
		if !allowed && !admin {
			continue
		}
		si := serverInfo{Name: c.Name, Transport: c.Transport, Tools: counts[c.Name], Status: "connected"}
		switch {
		case !allowed:
			si.Status = "not available to your role"
		case counts[c.Name] == 0:
			si.Status = "unavailable"
		}
		if admin {
			si.AllowedRoles = c.AllowedRoles
			if c.Transport == "stdio" {
				si.Network = c.Network
			}
		}
		servers = append(servers, si)
	}
	// What sandboxed commands can reach: projects narrow allowed_hosts.
	network := map[string]any{"mode": s.Cfg.Sandbox.Network}
	if s.Cfg.Sandbox.Network == "proxy" {
		network["allowed_hosts"] = s.Cfg.Sandbox.Egress.AllowedHosts
		network["allowed_ports"] = s.Cfg.Sandbox.Egress.AllowedPorts
	}
	// Subagents every session can use; projects add their own.
	subs := []map[string]any{}
	if !s.Cfg.Agent.Subagents.Disabled {
		subs = append(subs,
			map[string]any{"name": agent.SubagentExplore, "description": "Reads, lists and searches files; several run at once.", "built_in": true},
			map[string]any{"name": agent.SubagentGeneral, "description": "All the session's tools, one at a time.", "built_in": true})
		for _, d := range s.Cfg.Agent.Subagents.Definitions {
			subs = append(subs, map[string]any{"name": d.Name, "description": d.Description, "tools": d.Tools, "model": d.Model})
		}
	}
	writeJSON(w, 200, map[string]any{"tools": tools, "servers": servers, "policy_default": s.Cfg.Policy.Default, "sandbox_network": network, "subagents": subs})
}

// explore lists models and starter templates.
func (s *Server) explore(w http.ResponseWriter, r *http.Request) {
	role := principal(r).User.Role
	type modelInfo struct {
		Alias         string   `json:"alias"`
		Provider      string   `json:"provider"`
		Model         string   `json:"model"`
		ContextWindow int      `json:"context_window"`
		PromptCache   bool     `json:"prompt_cache"`
		Efforts       []string `json:"efforts"`
		DefaultEffort string   `json:"default_effort,omitempty"`
	}
	models := []modelInfo{}
	for _, m := range s.Models.Models() {
		if m.AllowedFor(role) {
			models = append(models, modelInfo{m.Alias, m.ModelConfig.Provider, m.Model, m.ContextWindow, m.Cache, orEmpty(m.Efforts), m.DefaultEffort})
		}
	}
	templates := append(append([]config.Template{}, BuiltinTemplates...), s.Cfg.Templates...)
	writeJSON(w, 200, map[string]any{"models": models, "templates": templates, "streaming": !s.Cfg.Agent.DisableStreaming})
}

// search finds the caller's sessions, messages, projects and library items.
func (s *Server) search(w http.ResponseWriter, r *http.Request) {
	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if utf8.RuneCountInString(q) < 2 || len(q) > 200 || !utf8.ValidString(q) {
		writeErr(w, 400, "search text must be 2 to 200 characters")
		return
	}
	p := principal(r)
	uid := p.User.ID
	if r.URL.Query().Get("all") == "true" && p.Can(auth.PermSessionReadAll) {
		uid = ""
	}
	// scope=chats searches only chats. Chats are private: they are always
	// the caller's own, even when an administrator searches all sessions.
	chatsOnly := r.URL.Query().Get("scope") == "chats"
	hits := []store.SearchHit{}
	if !chatsOnly {
		var err error
		if hits, err = s.Store.Search(r.Context(), uid, q, 20); err != nil {
			s.internal(w, r, err)
			return
		}
	}
	if !s.Cfg.Chat.Disabled {
		ch, err := s.Store.SearchChats(r.Context(), p.User.ID, q, 20)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		hits = append(hits, ch...)
	}
	sort.SliceStable(hits, func(i, j int) bool { return hits[i].UpdatedAt.After(hits[j].UpdatedAt) })
	// meaning=true adds related: the caller's own items that match by
	// meaning (embeddings), best first. It is asked for separately because
	// it sends the query to the embedding model.
	res := map[string]any{"query": q, "hits": hits, "meaning": s.Semantic.Allowed(p.User)}
	if r.URL.Query().Get("meaning") == "true" {
		res["related"] = s.related(r.Context(), p.User, q, chatsOnly, hits)
	}
	writeJSON(w, 200, res)
}

const maxPrefsBytes = 16 << 10

func (s *Server) getPrefs(w http.ResponseWriter, r *http.Request) {
	v, err := s.Store.GetPrefs(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	if v == "" {
		v = "{}"
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, v)
}

// putPrefs stores UI preferences: a small JSON object the UI owns.
func (s *Server) putPrefs(w http.ResponseWriter, r *http.Request) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxPrefsBytes+1))
	if err != nil {
		writeErr(w, 400, "invalid body")
		return
	}
	var obj map[string]any
	if len(raw) > maxPrefsBytes || json.Unmarshal(raw, &obj) != nil || obj == nil {
		writeErr(w, 400, "preferences must be a JSON object up to 16 KB")
		return
	}
	clean, _ := json.Marshal(obj) // normalized: no trailing data
	if err := s.Store.PutPrefs(r.Context(), principal(r).User.ID, string(clean)); err != nil {
		s.internal(w, r, err)
		return
	}
	w.WriteHeader(204)
}
