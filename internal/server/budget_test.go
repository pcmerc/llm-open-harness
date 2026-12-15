package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// spend records tokens for who on model "fake", which costs 1 per token.
func (e *env) spend(t *testing.T, who string, tokens int) {
	t.Helper()
	if err := e.st.RecordUsage(context.Background(), store.Used(e.userID(t, who), "fake", store.UsageChat, llm.Usage{InputTokens: tokens})); err != nil {
		t.Fatal(err)
	}
	e.server.forgetBudgets()
}

func TestBudgets(t *testing.T) {
	e := setup(t)
	one := 1e6 // per million tokens: 1 per token
	e.srvCfg.Models = []config.ModelConfig{{Alias: "fake", Price: &config.Price{Input: one, Output: one}}}
	e.srvCfg.Usage.Currency = "EUR"

	var st budgetStatus
	if c := e.call(t, "alice", "GET", "/v1/me/budget", nil, &st); c != 200 || st.State != "ok" || len(st.Budgets) != 0 || st.Currency != "EUR" || st.WarnAt != 0.8 {
		t.Fatalf("no budgets: %d %+v", c, st)
	}

	var team store.Team
	e.call(t, "admin", "POST", "/v1/admin/teams", map[string]any{"name": "Red"}, &team)
	if c := e.call(t, "admin", "POST", "/v1/admin/teams/"+team.ID+"/members", map[string]any{"email": "alice@example.com"}, nil); c >= 300 {
		t.Fatalf("add member: %d", c)
	}
	path := "/v1/admin/teams/" + team.ID + "/budget"
	for _, bad := range []map[string]any{{}, {"monthly_limit": -1}, {"monthly_limit": 2e9}, {"monthly_limit": "10"}} {
		if c := e.call(t, "admin", "PUT", path, bad, nil); c != 400 {
			t.Errorf("PUT %v: %d", bad, c)
		}
	}
	if c := e.call(t, "alice", "PUT", path, map[string]any{"monthly_limit": 1000}, nil); c != 403 {
		t.Fatalf("operator sets budget: %d", c)
	}
	if c := e.call(t, "admin", "PUT", "/v1/admin/teams/nope/budget", map[string]any{"monthly_limit": 1}, nil); c != 404 {
		t.Fatalf("unknown team: %d", c)
	}
	var tb map[string]any
	if c := e.call(t, "admin", "PUT", path, map[string]any{"monthly_limit": 20}, &tb); c != 200 || tb["monthly_limit"] != 20.0 || tb["spent"] != 0.0 {
		t.Fatalf("set: %d %v", c, tb)
	}
	if n := len(e.audits(t, "team.budget")); n != 1 {
		t.Fatalf("team.budget audits: %d", n)
	}

	// Past warn_at: still allowed, audited once.
	e.spend(t, "alice", 17)
	e.call(t, "alice", "GET", "/v1/me/budget", nil, &st)
	if st.State != "warn" || len(st.Budgets) != 1 || st.Budgets[0].Name != "Red" || st.Budgets[0].Spent != 17 || st.Budgets[0].Limit != 20 {
		t.Fatalf("warn: %+v", st)
	}
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "ok")}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "hi"}, nil); c != 202 {
		t.Fatalf("warned run: %d", c)
	}
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	if n := len(e.audits(t, "budget.warning")); n != 1 {
		t.Fatalf("budget.warning audits: %d", n)
	}

	// Used up (the run's 15 tokens took it to 32): runs and chats are refused.
	e.server.forgetBudgets()
	var refused struct {
		Error  string       `json:"error"`
		Budget budgetStatus `json:"budget"`
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "again"}, &refused); c != 402 ||
		!strings.Contains(refused.Error, "monthly budget of team “Red” is used up") || refused.Budget.State != "over" || refused.Budget.Budgets[0].Spent != 32 {
		t.Fatalf("over: %d %+v", c, refused)
	}
	var ch store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{}, &ch)
	code, evs := e.stream(t, "alice", "/v1/chats/"+ch.ID+"/messages", map[string]any{"text": "hi", "model": "fake"})
	if code != 200 || evs[len(evs)-1].name != "error" || !strings.Contains(evs[len(evs)-1].data, "team “Red”") || !strings.Contains(evs[len(evs)-1].data, "resets on") {
		t.Fatalf("chat over budget: %d %v", code, evs)
	}
	if n := len(e.audits(t, "budget.exceeded")); n != 1 {
		t.Fatalf("budget.exceeded audits: %d", n)
	}
	// Bob isn't in the team and there's no default budget.
	e.call(t, "bob", "POST", "/v1/chats", map[string]any{}, &ch)
	e.model.steps = append(e.model.steps, llm.TextMessage(llm.RoleAssistant, "hello bob"))
	if code, evs := e.stream(t, "bob", "/v1/chats/"+ch.ID+"/messages", map[string]any{"text": "hi", "model": "fake"}); code != 200 || evs[len(evs)-1].name != "done" {
		t.Fatalf("bob: %d %s", code, eventNames(evs))
	}

	var all struct {
		Currency string           `json:"currency"`
		Teams    []teamBudgetView `json:"teams"`
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/budgets", nil, &all); c != 200 || all.Currency != "EUR" || len(all.Teams) != 1 ||
		all.Teams[0].Name != "Red" || all.Teams[0].Spent != 32 || all.Teams[0].Members != 1 {
		t.Fatalf("admin budgets: %d %+v", c, all)
	}
	if c := e.call(t, "alice", "GET", "/v1/admin/budgets", nil, nil); c != 403 {
		t.Fatalf("operator lists budgets: %d", c)
	}

	// The server default applies to people in no budgeted team.
	e.srvCfg.Budgets.DefaultMonthly = 5
	e.spend(t, "bob", 5)
	if c := e.call(t, "bob", "GET", "/v1/me/budget", nil, &st); c != 200 || st.State != "over" || st.Budgets[0].Kind != "user" {
		t.Fatalf("default: %+v", st)
	}
	var bs store.Session
	e.call(t, "bob", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &bs)
	if c := e.call(t, "bob", "POST", "/v1/sessions/"+bs.ID+"/messages", map[string]string{"text": "x"}, &refused); c != 402 || !strings.Contains(refused.Error, "Your monthly budget is used up") {
		t.Fatalf("default refused: %d %+v", c, refused)
	}
	// A team budget replaces the default for its members.
	st = budgetStatus{}
	e.call(t, "alice", "GET", "/v1/me/budget", nil, &st)
	if len(st.Budgets) != 1 || st.Budgets[0].Kind != "team" {
		t.Fatalf("alice with default: %+v", st)
	}

	// 0 removes the budget; alice can work again.
	if c := e.call(t, "admin", "PUT", path, map[string]any{"monthly_limit": 0}, &tb); c != 200 || tb["monthly_limit"] != 0.0 {
		t.Fatalf("remove: %d %v", c, tb)
	}
	// Alice is now in no budgeted team, so the server default applies.
	st = budgetStatus{}
	e.call(t, "alice", "GET", "/v1/me/budget", nil, &st)
	if st.State != "over" || len(st.Budgets) != 1 || st.Budgets[0].Kind != "user" || st.Budgets[0].TeamID != "" {
		t.Fatalf("removed: %+v", st)
	}
	e.srvCfg.Budgets.DefaultMonthly = 0
	e.server.forgetBudgets()
	st = budgetStatus{}
	e.call(t, "alice", "GET", "/v1/me/budget", nil, &st)
	if st.State != "ok" || len(st.Budgets) != 0 {
		t.Fatalf("no limits: %+v", st)
	}

	// Deleting a team deletes its budget.
	e.call(t, "admin", "PUT", path, map[string]any{"monthly_limit": 7}, nil)
	if c := e.call(t, "admin", "DELETE", "/v1/admin/teams/"+team.ID, nil, nil); c >= 300 {
		t.Fatalf("delete team: %d", c)
	}
	if _, err := e.st.GetTeamBudget(context.Background(), team.ID); err != store.ErrNotFound {
		t.Fatalf("budget survives its team: %v", err)
	}
}

// flaky is a model whose provider is down.
type flaky struct{}

func (flaky) Name() string { return "down" }
func (flaky) Complete(context.Context, llm.Request) (*llm.Response, error) {
	return nil, &llm.APIError{Provider: "down", StatusCode: 529, Message: "overloaded", Retryable: true}
}

func TestModelFallback(t *testing.T) {
	e := setup(t)
	reg := registry.New([]registry.Model{
		{ModelConfig: config.ModelConfig{Alias: "flaky", Provider: "down", Model: "x", MaxTokens: 100, ContextWindow: 100000, Fallbacks: []string{"fake"}}, Provider: flaky{}},
		{ModelConfig: config.ModelConfig{Alias: "fake", Provider: "fake", Model: "m", MaxTokens: 100, ContextWindow: 100000}, Provider: e.model},
	})
	e.server.Models, e.runner.Models = reg, reg

	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "from the backup"), llm.TextMessage(llm.RoleAssistant, "chat backup")}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "flaky"}, &s)
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "hi"}, nil); c != 202 {
		t.Fatalf("post: %d", c)
	}
	ev := waitFor(t, e, s.ID, agent.EvModelFallback, 0)
	var note map[string]string
	_ = json.Unmarshal(ev.Data, &note)
	if note["from"] != "flaky" || note["to"] != "fake" || note["reason"] != "unavailable" {
		t.Fatalf("fallback event: %s", ev.Data)
	}
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)

	var ch store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{}, &ch)
	code, evs := e.stream(t, "alice", "/v1/chats/"+ch.ID+"/messages", map[string]any{"text": "hi", "model": "flaky"})
	if code != 200 || !strings.Contains(eventNames(evs), "fallback") || evs[len(evs)-1].name != "done" {
		t.Fatalf("chat: %d %s", code, eventNames(evs))
	}
	var d chatDetailResp
	e.call(t, "alice", "GET", "/v1/chats/"+ch.ID, nil, &d)
	if len(d.Messages) != 2 || d.Messages[1].Model != "fake" {
		t.Fatalf("stored model: %+v", d.Messages)
	}

	// Usage counts against the model that answered.
	day := store.Day(time.Now())
	rows, err := e.st.UsageReport(context.Background(), store.UsageQuery{From: day, To: day, By: "model"})
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Key == "flaky" {
			t.Fatalf("usage recorded for the model that was down: %+v", rows)
		}
	}
}
