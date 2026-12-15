package server

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/websearch"
)

// localSearch returns results on a loopback address, which chat never
// reads: research then works from the chat's files.
type localSearch struct {
	mu      sync.Mutex
	queries []string
}

func (s *localSearch) Name() string { return "LocalSearch" }
func (s *localSearch) Search(_ context.Context, q string, _ int) ([]websearch.Result, error) {
	s.mu.Lock()
	s.queries = append(s.queries, q)
	s.mu.Unlock()
	return []websearch.Result{{Title: "Local", URL: "http://127.0.0.1:9/" + strings.ReplaceAll(q, " ", "-")}}, nil
}

// withResearch turns research on with a loopback search service, and
// scripts the model's research calls.
func withResearch(t *testing.T, e *env, roles ...string) *localSearch {
	t.Helper()
	ls := &localSearch{}
	e.server.Chat.Search = ls
	rc := config.ChatResearch{Enabled: true, AllowedRoles: roles, MaxConcurrent: 2, Parallel: 2, PageChars: 5000, MaxSteps: 3,
		Quick:    config.ResearchDepth{Rounds: 1, Searches: 3, Pages: 3, Timeout: time.Minute},
		Standard: config.ResearchDepth{Rounds: 2, Searches: 6, Pages: 6, Timeout: 2 * time.Minute},
		Deep:     config.ResearchDepth{Rounds: 3, Searches: 9, Pages: 9, Timeout: 3 * time.Minute}}
	e.server.Chat.Research = chat.NewResearch(rc)
	t.Cleanup(func() { e.server.Chat.Search, e.server.Chat.Research = nil, nil })
	e.model.route = func(_ context.Context, req llm.Request) (llm.Message, bool) {
		in := req.Messages[len(req.Messages)-1].Text()
		switch {
		case strings.HasPrefix(req.System, "You plan web research"):
			return llm.TextMessage(llm.RoleAssistant, "STEP: When does the shop open?\nSEARCH: shop hours\nSTEP: Is it open on Sundays?\nSEARCH: shop sunday"), true
		case strings.HasPrefix(req.System, "You take research notes"):
			if strings.Contains(in, "opens at 9") {
				return llm.TextMessage(llm.RoleAssistant, "- Opens at 9 on weekdays."), true
			}
			return llm.TextMessage(llm.RoleAssistant, "NONE"), true
		case strings.HasPrefix(req.System, "You write a research report"):
			return llm.TextMessage(llm.RoleAssistant, "# Shop hours\n\n## Summary\n\nThe shop opens at 9 [1].\n\n## Sundays\n\nUnknown."), true
		}
		return llm.Message{}, false
	}
	return ls
}

type researchPart struct {
	Type     string              `json:"type"`
	Research *chat.ResearchState `json:"research"`
	Kind     string              `json:"kind"`
}

func lastAnswer(t *testing.T, e *env, chatID string) (string, string, []researchPart) {
	t.Helper()
	var d struct {
		Messages []struct {
			ID     string         `json:"id"`
			Status string         `json:"status"`
			Error  string         `json:"error"`
			Parts  []researchPart `json:"parts"`
		} `json:"messages"`
	}
	e.call(t, "alice", "GET", "/v1/chats/"+chatID, nil, &d)
	m := d.Messages[len(d.Messages)-1]
	return m.ID, m.Status + " " + m.Error, m.Parts
}

func TestResearchOff(t *testing.T) {
	e := setup(t)
	var set struct {
		Research map[string]any `json:"research"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if set.Research["enabled"] != false {
		t.Fatalf("settings %v", set.Research)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "q", "research": "quick"}); code != 403 {
		t.Fatalf("research while off: %d", code)
	}
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/research", map[string]any{"message_id": "x", "depth": "quick"}); code != 403 {
		t.Fatalf("start while off: %d", code)
	}
}

func TestResearchFlow(t *testing.T) {
	e := setup(t)
	ls := withResearch(t, e)
	var set struct {
		Research struct {
			Enabled bool             `json:"enabled"`
			Default string           `json:"default"`
			Depths  []map[string]any `json:"depths"`
		} `json:"research"`
	}
	e.call(t, "alice", "GET", "/v1/chat/settings", nil, &set)
	if !set.Research.Enabled || set.Research.Default != "standard" || len(set.Research.Depths) != 3 || set.Research.Depths[0]["searches"] != float64(3) {
		t.Fatalf("settings %+v", set.Research)
	}
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	msgs := "/v1/chats/" + c.ID + "/messages"
	for body, want := range map[string]int{`{"text":"q","research":"huge"}`: 400, `{"text":"q","research":"quick","analyze":true}`: 403} {
		var in map[string]any
		_ = json.Unmarshal([]byte(body), &in)
		if code, _ := e.stream(t, "alice", msgs, in); code != want {
			t.Fatalf("%s: %d", body, code)
		}
	}
	code, info := e.upload(t, "alice", "/v1/chat/attachments?name=hours.txt", []byte("The shop opens at 9 on weekdays."))
	if code != 201 && code != 200 {
		t.Fatalf("upload %d %v", code, info)
	}

	// The plan: no searches yet.
	code, evs := e.stream(t, "alice", msgs, map[string]any{"text": "When is the shop open?", "research": "quick", "attachments": []string{info["id"].(string)}})
	if code != 200 || !strings.Contains(eventNames(evs), "research") {
		t.Fatalf("plan: %d %s", code, eventNames(evs))
	}
	planID, status, parts := lastAnswer(t, e, c.ID)
	if status != "done " || len(parts) != 1 || parts[0].Research.Stage != "plan" || len(parts[0].Research.Plan) != 2 || len(ls.queries) != 0 {
		t.Fatalf("plan: %s %+v %v", status, parts, ls.queries)
	}
	plan := parts[0].Research.Plan
	start := "/v1/chats/" + c.ID + "/research"
	for _, bad := range []struct {
		body map[string]any
		want int
	}{
		{map[string]any{"message_id": planID, "depth": "huge", "plan": plan}, 400},
		{map[string]any{"message_id": planID, "depth": "quick"}, 400},
		{map[string]any{"message_id": planID, "depth": "quick", "plan": append(plan, plan...)}, 400},
		{map[string]any{"message_id": "nope", "depth": "quick", "plan": plan}, 400},
	} {
		if code, _ := e.stream(t, "alice", start, bad.body); code != bad.want {
			t.Fatalf("%v: %d", bad.body, code)
		}
	}
	// Bob can't start Alice's research.
	if code, _ := e.stream(t, "bob", start, map[string]any{"message_id": planID, "depth": "quick", "plan": plan}); code != 404 && code != 403 {
		t.Fatalf("bob: %d", code)
	}

	// Started with an edited plan: searches run (the pages are on a
	// private address, so they aren't read) and the file is the source.
	plan[1].Queries = []string{"shop opening sunday"}
	code, evs = e.stream(t, "alice", start, map[string]any{"message_id": planID, "depth": "quick", "plan": plan})
	if code != 200 || !strings.HasPrefix(eventNames(evs), "chat,start,research") || !strings.HasSuffix(eventNames(evs), "done") {
		t.Fatalf("run: %d %s", code, eventNames(evs))
	}
	id, status, parts := lastAnswer(t, e, c.ID)
	if id != planID || status != "done " {
		t.Fatalf("answer %s %s", id, status)
	}
	rs := parts[0].Research
	if rs.Stage != "done" || len(rs.Sources) != 1 || rs.Sources[0].Kind != "file" || rs.Searches != 2 {
		t.Fatalf("state %+v", rs)
	}
	if strings.Join(ls.queries, "|") != "shop hours|shop opening sunday" && strings.Join(ls.queries, "|") != "shop opening sunday|shop hours" {
		t.Fatalf("queries %v", ls.queries)
	}
	refused := 0
	for _, a := range rs.Activity {
		if a.Kind == "read" && a.Status == "error" && strings.Contains(a.Detail, "private") {
			refused++
		}
	}
	if refused == 0 {
		t.Fatalf("activity %+v", rs.Activity)
	}
	art := false
	for _, p := range parts {
		art = art || p.Type == "artifact"
	}
	if !art {
		t.Fatalf("no report artifact: %+v", parts)
	}
	if a := e.audits(t, "chat.research"); len(a) != 1 {
		t.Fatalf("audits %+v", a)
	}

	// Done: it can't start again.
	if code, _ := e.stream(t, "alice", start, map[string]any{"message_id": planID, "depth": "quick", "plan": plan}); code != 409 {
		t.Fatalf("restart: %d", code)
	}
	// A plan the chat went on from can't start.
	e.stream(t, "alice", msgs, map[string]any{"text": "Sundays too?", "research": "quick", "parent_id": planID})
	plan2, _, _ := lastAnswer(t, e, c.ID)
	e.stream(t, "alice", msgs, map[string]any{"text": "never mind", "parent_id": plan2})
	if code, _ := e.stream(t, "alice", start, map[string]any{"message_id": plan2, "depth": "quick", "plan": plan}); code != 409 {
		t.Fatalf("plan with a reply: %d", code)
	}
}

func TestResearchGuardAndRoles(t *testing.T) {
	e := setup(t)
	withResearch(t, e, "admin")
	var c store.Chat
	e.call(t, "alice", "POST", "/v1/chats", map[string]any{"model": "fake"}, &c)
	if code, _ := e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "q", "research": "quick"}); code != 403 {
		t.Fatalf("role not allowed: %d", code)
	}
	e.server.Chat.Research.Cfg.AllowedRoles = nil
	withGuard(t, e)
	e.stream(t, "alice", "/v1/chats/"+c.ID+"/messages", map[string]any{"text": "When is the shop open?", "research": "quick"})
	planID, _, parts := lastAnswer(t, e, c.ID)
	plan := parts[0].Research.Plan
	plan[0].Queries = []string{"shop hours TCK-1234"}
	var ref guardRefusal
	if code := e.call(t, "alice", "POST", "/v1/chats/"+c.ID+"/research", map[string]any{"message_id": planID, "depth": "quick", "plan": plan}, &ref); code != 422 ||
		!strings.Contains(ref.Error, "web search service") {
		t.Fatalf("search with a ticket number: %d %+v", code, ref)
	}
}
