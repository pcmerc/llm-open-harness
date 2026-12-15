package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/guard"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ---------- sensitive-data guard ----------
//
// The guard itself (internal/guard) checks every request to a model. Here
// the server gives it each user's policy (the server's, overridden by their
// teams), audits what it finds, refuses typed text and files that hold
// blocked content before they are stored, and asks before sending text
// with content set to warn.

// guard returns the sensitive-data guard, nil when models were built
// without one (tests).
func (s *Server) guard() *guard.Guard {
	if s.Models == nil {
		return nil
	}
	return s.Models.Guard()
}

// setupGuard connects the guard to the audit log and the runners.
func (s *Server) setupGuard() {
	g := s.guard()
	if g == nil {
		return
	}
	g.Audit = func(userID, action string, detail map[string]any) {
		target, _ := detail["where"].(string)
		if err := s.Store.Audit(context.Background(), userID, action, target, "", detail); err != nil {
			slog.Error("audit write failed", "action", action, "err", err)
		}
	}
	if s.Runner != nil {
		s.Runner.Scope = s.guardScope
	}
	if s.Chat != nil {
		s.Chat.Scope = s.guardScope
	}
}

// guardPolicy is userID's effective policy. If their teams' overrides
// can't be read, the server's policy applies.
func (s *Server) guardPolicy(ctx context.Context, userID string) *guard.Policy {
	g := s.guard()
	if g == nil {
		return nil
	}
	raws, err := s.Store.UserTeamGuards(ctx, userID)
	if err != nil {
		slog.Error("read team sensitive-data overrides; using the server's policy", "user", userID, "err", err)
		return g.Global()
	}
	var os []guard.Override
	for _, raw := range raws {
		var o guard.Override
		if json.Unmarshal([]byte(raw), &o) == nil {
			os = append(os, o)
		}
	}
	return g.Effective(os)
}

// guardScope attaches user's scope to ctx for a run.
func (s *Server) guardScope(ctx context.Context, user *store.User, where string) context.Context {
	if s.guard() == nil || user == nil {
		return ctx
	}
	return guard.WithScope(ctx, &guard.Scope{UserID: user.ID, Where: where, Policy: s.guardPolicy(ctx, user.ID)})
}

// guardText is one piece of what a user is about to send or save.
type guardText struct {
	what string // "message", "file “notes.txt”"
	text string
}

// guardRefusal is the body of a 422 for sensitive content: the error, and
// what was found (never the text itself). Action "warn" means the client
// may ask the user and send again with allow_sensitive.
type guardRefusal struct {
	Error string        `json:"error"`
	Guard guardFindings `json:"guard"`
}

type guardFindings struct {
	Action guard.Action    `json:"action"`
	Found  []guard.Summary `json:"found"`
}

// guardCheck applies userID's policy to texts. Blocked content is refused,
// and content set to warn is refused unless allow is set; either way a 422
// is written and ok is false. Otherwise it returns what will be masked,
// for the client to show.
func (s *Server) guardCheck(w http.ResponseWriter, r *http.Request, userID string, allow, warnable bool, texts ...guardText) (masked []guard.Summary, ok bool) {
	pol := s.guardPolicy(r.Context(), userID)
	if !pol.Active() {
		return nil, true
	}
	var blocked, warned []guard.Finding
	var blockedIn []string
	for _, t := range texts {
		for _, f := range pol.Scan(t.text) {
			switch f.Action {
			case guard.Block:
				blocked = append(blocked, f)
				blockedIn = append(blockedIn, t.what)
			case guard.Warn:
				warned = append(warned, f)
			case guard.Mask:
				masked = append(masked, guard.Summary{Label: f.Label, Action: f.Action, Count: 1})
			}
		}
	}
	if len(blocked) > 0 {
		s.audit(r, "guard.refused", "", map[string]any{"found": guard.Summarize(blocked)})
		writeJSON(w, 422, guardRefusal{
			Error: fmt.Sprintf("This %s contains %s, which this server doesn't send to models. Remove it and try again.", blockedIn[0], guard.Describe(blocked)),
			Guard: guardFindings{Action: guard.Block, Found: guard.Summarize(blocked)}})
		return nil, false
	}
	if len(warned) > 0 && warnable && !allow {
		writeJSON(w, 422, guardRefusal{
			Error: fmt.Sprintf("This contains %s. Send it to the model anyway?", guard.Describe(warned)),
			Guard: guardFindings{Action: guard.Warn, Found: guard.Summarize(warned)}})
		return nil, false
	}
	return mergeSummaries(masked), true
}

func mergeSummaries(in []guard.Summary) []guard.Summary {
	var out []guard.Summary
	for _, x := range in {
		found := false
		for i := range out {
			if out[i].Label == x.Label && out[i].Action == x.Action {
				out[i].Count += x.Count
				found = true
				break
			}
		}
		if !found {
			out = append(out, x)
		}
	}
	return out
}

// ---------- API ----------

// policyView describes a policy for people.
type policyView struct {
	Secrets        guard.Action  `json:"secrets"`
	Patterns       []patternView `json:"patterns"`
	RestoreInFiles bool          `json:"restore_in_files"`
}

type patternView struct {
	Name   string       `json:"name"`
	Action guard.Action `json:"action"`
}

func (s *Server) viewPolicy(p *guard.Policy) policyView {
	g := s.guard()
	v := policyView{Secrets: p.Secrets, Patterns: []patternView{}, RestoreInFiles: g.RestoreInFiles}
	for _, name := range g.PatternNames() {
		v.Patterns = append(v.Patterns, patternView{Name: name, Action: p.Patterns[name]})
	}
	return v
}

// myGuard shows the caller what is checked before text reaches a model.
func (s *Server) myGuard(w http.ResponseWriter, r *http.Request) {
	if s.guard() == nil {
		writeErr(w, 404, "the sensitive-data guard isn't set up")
		return
	}
	writeJSON(w, 200, s.viewPolicy(s.guardPolicy(r.Context(), principal(r).User.ID)))
}

// adminGetTeamGuard shows a team's override beside the server's policy.
func (s *Server) adminGetTeamGuard(w http.ResponseWriter, r *http.Request) {
	g := s.guard()
	if g == nil {
		writeErr(w, 404, "the sensitive-data guard isn't set up")
		return
	}
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	o := guard.Override{}
	if tg, err := s.Store.GetTeamGuard(r.Context(), t.ID); err == nil {
		_ = json.Unmarshal([]byte(tg.Policy), &o)
	} else if !errors.Is(err, store.ErrNotFound) {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, map[string]any{"team_id": t.ID, "override": o, "server": s.viewPolicy(g.Global())})
}

// adminPutTeamGuard sets a team's override. Categories left out keep the
// server's action; an empty override removes it.
func (s *Server) adminPutTeamGuard(w http.ResponseWriter, r *http.Request) {
	g := s.guard()
	if g == nil {
		writeErr(w, 404, "the sensitive-data guard isn't set up")
		return
	}
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	var o guard.Override
	if !readJSON(w, r, &o) {
		return
	}
	if err := g.CheckOverride(o); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	raw := ""
	if o.Secrets != "" || len(o.Patterns) > 0 {
		b, err := json.Marshal(o)
		if err != nil {
			s.internal(w, r, err)
			return
		}
		raw = string(b)
	}
	id := t.ID
	if err := s.Store.SetTeamGuard(r.Context(), id, raw, principal(r).User.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "team.guard", id, o)
	writeJSON(w, 200, map[string]any{"team_id": id, "override": o, "server": s.viewPolicy(g.Global())})
}

func (s *Server) guardRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	return []route{
		a("GET", "/v1/me/guard", "", s.myGuard),
		a("GET", "/v1/admin/teams/{id}/guard", auth.PermUsersManage, s.adminGetTeamGuard),
		a("PUT", "/v1/admin/teams/{id}/guard", auth.PermUsersManage, s.adminPutTeamGuard),
	}
}
