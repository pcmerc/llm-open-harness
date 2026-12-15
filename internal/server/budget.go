package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/budget"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ---------- monthly budgets ----------
//
// Spending is the estimated cost of this month's usage at the models'
// configured prices, the same figure Admin -> Usage shows. A team's
// members share its budget: everyone's spending counts in each of their
// teams, and one team over its budget is enough to stop them. People in
// no team with a budget get budgets.default_monthly each, if set.
// Unpriced models cost nothing here.

// budgetTTL is how stale spending may be: checks run before every model
// call, so they read a snapshot.
const budgetTTL = 30 * time.Second

type budgetCache struct {
	mu    sync.Mutex
	at    time.Time
	month string
	snap  *budgetSnap
	told  map[string]bool // audited budget.warning / budget.exceeded, this month
}

type budgetSnap struct {
	costs  map[string]float64 // user id -> spent this month
	teams  []*store.TeamBudget
	byUser map[string][]*store.TeamBudget
}

func (s *Server) budgetSnap(ctx context.Context) (*budgetSnap, error) {
	b := &s.budgets
	b.mu.Lock()
	defer b.mu.Unlock()
	now := time.Now().UTC()
	month := now.Format("2006-01")
	if b.snap != nil && b.month == month && now.Sub(b.at) < budgetTTL {
		return b.snap, nil
	}
	teams, err := s.Store.ListTeamBudgets(ctx)
	if err != nil {
		return nil, err
	}
	snap := &budgetSnap{costs: map[string]float64{}, teams: teams, byUser: map[string][]*store.TeamBudget{}}
	for _, t := range teams {
		for _, u := range t.Members {
			snap.byUser[u] = append(snap.byUser[u], t)
		}
	}
	if len(teams) > 0 || s.Cfg.Budgets.DefaultMonthly > 0 {
		rows, err := s.Store.UsageReport(ctx, store.UsageQuery{From: store.Day(budget.MonthStart(now)), To: store.Day(now), By: "user"})
		if err != nil {
			return nil, err
		}
		prices := s.prices()
		for _, x := range rows {
			if p := prices[x.Model]; p != nil {
				snap.costs[x.Key] += cost(p, x)
			}
		}
	}
	if b.month != month {
		b.told = map[string]bool{}
	}
	b.at, b.month, b.snap = now, month, snap
	return snap, nil
}

// forgetBudgets makes the next check read spending and budgets afresh.
func (s *Server) forgetBudgets() {
	s.budgets.mu.Lock()
	s.budgets.snap = nil
	s.budgets.mu.Unlock()
}

func (t *budgetSnap) teamSpent(tb *store.TeamBudget) float64 {
	var sum float64
	for _, u := range tb.Members {
		sum += t.costs[u]
	}
	return sum
}

func micros(v float64) int64     { return int64(math.Round(v * 1e6)) }
func fromMicros(v int64) float64 { return float64(v) / 1e6 }

type budgetLine struct {
	Kind   string  `json:"kind"` // "team", or "user" for the server default
	TeamID string  `json:"team_id,omitempty"`
	Name   string  `json:"name,omitempty"`
	Limit  float64 `json:"limit"`
	Spent  float64 `json:"spent"`
}

func (l budgetLine) what() string {
	if l.Kind == "team" {
		return fmt.Sprintf("the monthly budget of team “%s”", l.Name)
	}
	return "your monthly budget"
}

type budgetStatus struct {
	Currency string       `json:"currency"`
	ResetsAt time.Time    `json:"resets_at"`
	WarnAt   float64      `json:"warn_at"`
	Budgets  []budgetLine `json:"budgets"`
	// State is "ok", "warn" (a budget is past warn_at) or "over".
	State string `json:"state"`
}

// budgetStatus is the budgets that apply to userID and how much of each is
// spent.
func (s *Server) budgetStatus(ctx context.Context, userID string) (*budgetStatus, error) {
	snap, err := s.budgetSnap(ctx)
	if err != nil {
		return nil, err
	}
	st := &budgetStatus{Currency: s.Cfg.Usage.Currency, ResetsAt: budget.NextReset(time.Now()), WarnAt: s.Cfg.Budgets.WarnAt, Budgets: []budgetLine{}, State: "ok"}
	for _, t := range snap.byUser[userID] {
		st.Budgets = append(st.Budgets, budgetLine{Kind: "team", TeamID: t.TeamID, Name: t.Name, Limit: fromMicros(t.Micros), Spent: snap.teamSpent(t)})
	}
	if len(st.Budgets) == 0 && s.Cfg.Budgets.DefaultMonthly > 0 {
		st.Budgets = append(st.Budgets, budgetLine{Kind: "user", Limit: s.Cfg.Budgets.DefaultMonthly, Spent: snap.costs[userID]})
	}
	for _, l := range st.Budgets {
		switch {
		case l.Spent >= l.Limit:
			st.State = "over"
		case l.Spent >= l.Limit*st.WarnAt && st.State == "ok":
			st.State = "warn"
		}
	}
	return st, nil
}

// checkSpend refuses model calls for userID once a budget that applies to
// them is used up. It is the runners' Spend hook.
func (s *Server) checkSpend(ctx context.Context, userID string) error {
	st, err := s.budgetStatus(ctx, userID)
	if err != nil {
		return fmt.Errorf("check budget: %w", err)
	}
	var over *budgetLine
	for i, l := range st.Budgets {
		switch {
		case l.Spent >= l.Limit:
			s.budgetAudit(ctx, userID, "budget.exceeded", l)
			if over == nil {
				over = &st.Budgets[i]
			}
		case l.Spent >= l.Limit*st.WarnAt:
			s.budgetAudit(ctx, userID, "budget.warning", l)
		}
	}
	if over != nil {
		return &budget.Exceeded{What: over.what(), Resets: st.ResetsAt}
	}
	return nil
}

// budgetAudit records a budget passing its warning level or running out,
// once a month per budget (per replica).
func (s *Server) budgetAudit(ctx context.Context, userID, action string, l budgetLine) {
	key := action + "|" + l.Kind + "|" + l.TeamID
	if l.Kind == "user" {
		key += userID
	}
	s.budgets.mu.Lock()
	if s.budgets.told == nil {
		s.budgets.told = map[string]bool{}
	}
	done := s.budgets.told[key]
	s.budgets.told[key] = true
	s.budgets.mu.Unlock()
	if done {
		return
	}
	target := l.TeamID
	if l.Kind == "user" {
		target = userID
	}
	detail := map[string]any{"kind": l.Kind, "name": l.Name, "limit": l.Limit, "spent": math.Round(l.Spent*100) / 100, "currency": s.Cfg.Usage.Currency}
	if err := s.Store.Audit(context.WithoutCancel(ctx), userID, action, target, "", detail); err != nil {
		slog.Error("audit write failed", "action", action, "err", err)
	}
}

// writeBudgetRefusal answers 402 with the reason and the budgets when err
// says a budget is used up, and reports whether it did.
func (s *Server) writeBudgetRefusal(w http.ResponseWriter, r *http.Request, userID string, err error) bool {
	var ex *budget.Exceeded
	if !errors.As(err, &ex) {
		return false
	}
	st, _ := s.budgetStatus(r.Context(), userID)
	writeJSON(w, 402, map[string]any{"error": ex.Error(), "budget": st})
	return true
}

func (s *Server) setupBudgets() {
	if s.Runner != nil {
		s.Runner.Spend = s.checkSpend
	}
	if s.Chat != nil {
		s.Chat.Spend = s.checkSpend
	}
}

// ---------- API ----------

func (s *Server) myBudget(w http.ResponseWriter, r *http.Request) {
	st, err := s.budgetStatus(r.Context(), principal(r).User.ID)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, st)
}

type teamBudgetView struct {
	TeamID  string  `json:"team_id"`
	Name    string  `json:"name"`
	Limit   float64 `json:"monthly_limit"`
	Spent   float64 `json:"spent"`
	Members int     `json:"members"`
}

// adminBudgets lists every team budget with this month's spending.
func (s *Server) adminBudgets(w http.ResponseWriter, r *http.Request) {
	snap, err := s.budgetSnap(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	teams := []teamBudgetView{}
	for _, t := range snap.teams {
		teams = append(teams, teamBudgetView{TeamID: t.TeamID, Name: t.Name, Limit: fromMicros(t.Micros), Spent: snap.teamSpent(t), Members: len(t.Members)})
	}
	writeJSON(w, 200, map[string]any{"currency": s.Cfg.Usage.Currency, "resets_at": budget.NextReset(time.Now()),
		"warn_at": s.Cfg.Budgets.WarnAt, "default_monthly": s.Cfg.Budgets.DefaultMonthly, "teams": teams})
}

func (s *Server) teamBudgetView(r *http.Request, t *store.Team) (map[string]any, error) {
	s.forgetBudgets()
	snap, err := s.budgetSnap(r.Context())
	if err != nil {
		return nil, err
	}
	v := map[string]any{"team_id": t.ID, "monthly_limit": 0.0, "spent": 0.0, "currency": s.Cfg.Usage.Currency, "resets_at": budget.NextReset(time.Now())}
	for _, tb := range snap.teams {
		if tb.TeamID == t.ID {
			v["monthly_limit"], v["spent"] = fromMicros(tb.Micros), snap.teamSpent(tb)
		}
	}
	return v, nil
}

func (s *Server) adminGetTeamBudget(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	v, err := s.teamBudgetView(r, t)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}

// adminPutTeamBudget sets a team's monthly limit; 0 removes it.
func (s *Server) adminPutTeamBudget(w http.ResponseWriter, r *http.Request) {
	t, ok := s.loadTeam(w, r)
	if !ok {
		return
	}
	var in struct {
		Limit *float64 `json:"monthly_limit"`
	}
	if !readJSON(w, r, &in) {
		return
	}
	if in.Limit == nil || math.IsNaN(*in.Limit) || *in.Limit < 0 || *in.Limit > 1e9 {
		writeErr(w, 400, "monthly_limit must be a number from 0 (no budget) to 1000000000")
		return
	}
	if err := s.Store.SetTeamBudget(r.Context(), t.ID, micros(*in.Limit), principal(r).User.ID); err != nil {
		s.internal(w, r, err)
		return
	}
	s.audit(r, "team.budget", t.ID, map[string]any{"monthly_limit": *in.Limit, "currency": s.Cfg.Usage.Currency})
	v, err := s.teamBudgetView(r, t)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	writeJSON(w, 200, v)
}

func (s *Server) budgetRoutes(a func(m, p string, perm auth.Permission, h http.HandlerFunc) route) []route {
	return []route{
		a("GET", "/v1/me/budget", "", s.myBudget),
		a("GET", "/v1/admin/budgets", auth.PermUsersManage, s.adminBudgets),
		a("GET", "/v1/admin/teams/{id}/budget", auth.PermUsersManage, s.adminGetTeamBudget),
		a("PUT", "/v1/admin/teams/{id}/budget", auth.PermUsersManage, s.adminPutTeamBudget),
	}
}
