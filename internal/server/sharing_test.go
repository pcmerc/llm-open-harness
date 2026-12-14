package server

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestSessionSharing(t *testing.T) {
	e := setup(t)
	s, _ := newSession(t, e, "alice")
	e.call(t, "alice", "PATCH", "/v1/sessions/"+s.ID, map[string]any{"config": map[string]any{"system_prompt": "private owner notes"}}, nil)
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, "hello")}
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "hi"}, nil)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	base := "/v1/sessions/" + s.ID

	if c := e.call(t, "bob", "GET", base, nil, nil); c != 404 {
		t.Fatalf("bob before share: %d", c)
	}
	if c := e.call(t, "bob", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil); c != 404 {
		t.Fatalf("bob shares alice's session: %d", c)
	}
	if c := e.call(t, "viewer", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil); c != 403 {
		t.Fatalf("viewer shares: %d", c)
	}
	for email, want := range map[string]int{"nobody@example.com": 404, "alice@example.com": 400, "": 400} {
		if c := e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": email}, nil); c != want {
			t.Errorf("share with %q: %d, want %d", email, c, want)
		}
	}
	var shares []store.Share
	if c := e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": " BOB@example.com "}, &shares); c != 201 || len(shares) != 1 || shares[0].Email != "bob@example.com" {
		t.Fatalf("share: %d %+v", c, shares)
	}
	// Sharing twice is a no-op.
	e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, &shares)
	if len(shares) != 1 {
		t.Fatalf("duplicate share: %+v", shares)
	}

	// Bob can read...
	var got struct {
		store.Session
		Access string `json:"access"`
	}
	if c := e.call(t, "bob", "GET", base, nil, &got); c != 200 || got.Access != "shared" {
		t.Fatalf("bob read: %d %q", c, got.Access)
	}
	for _, p := range []string{"/events", "/messages", "/plan", "/changes", "/context", "/queue", "/approvals"} {
		if c := e.call(t, "bob", "GET", base+p, nil, nil); c != 200 {
			t.Errorf("bob GET %s: %d", p, c)
		}
	}
	var env map[string]any
	e.call(t, "bob", "GET", base+"/environment", nil, &env)
	if strings.Contains(mustJSON(env), "private owner notes") || env["access"] != "shared" {
		t.Fatalf("environment leaks owner instructions to a guest: %v", env)
	}
	var mine []store.Session
	e.call(t, "bob", "GET", "/v1/sessions?scope=shared", nil, &mine)
	if len(mine) != 1 || mine[0].ID != s.ID {
		t.Fatalf("shared list: %+v", mine)
	}
	e.call(t, "bob", "GET", "/v1/sessions", nil, &mine)
	if len(mine) != 0 {
		t.Fatalf("shared session listed as bob's own: %+v", mine)
	}

	// ...but not change anything, see raw files, or manage sharing.
	for _, req := range []struct{ m, p string }{
		{"POST", "/messages"}, {"POST", "/queue"}, {"POST", "/queue/next"}, {"POST", "/cancel"}, {"PATCH", ""}, {"DELETE", ""},
		{"GET", "/files"}, {"GET", "/archive"}, {"GET", "/files/content?path=a"}, {"POST", "/changes/reset"},
		{"GET", "/shares"}, {"POST", "/shares"},
	} {
		body := map[string]string{"text": "x", "email": "admin@example.com", "title": "x"}
		if c := e.call(t, "bob", req.m, base+req.p, body, nil); c != 404 {
			t.Errorf("bob %s %s: %d, want 404", req.m, req.p, c)
		}
	}
	// Bob can't remove someone else's share, but can leave.
	e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": "viewer@example.com"}, nil)
	viewerID := e.userID(t, "viewer")
	if c := e.call(t, "bob", "DELETE", base+"/shares/"+viewerID, nil, nil); c != 404 {
		t.Fatalf("bob removes viewer: %d", c)
	}
	if c := e.call(t, "bob", "DELETE", base+"/shares/"+e.userID(t, "bob"), nil, nil); c != 204 {
		t.Fatalf("bob leaves: %d", c)
	}
	if c := e.call(t, "bob", "GET", base, nil, nil); c != 404 {
		t.Fatalf("bob after leaving: %d", c)
	}
	if c := e.call(t, "alice", "DELETE", base+"/shares/"+viewerID, nil, nil); c != 204 {
		t.Fatalf("alice revokes: %d", c)
	}
	if c := e.call(t, "viewer", "GET", base, nil, nil); c != 404 {
		t.Fatalf("viewer after revoke: %d", c)
	}
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit", nil, &audit)
	seen := map[string]bool{}
	for _, a := range audit {
		seen[a.Action] = true
	}
	if !seen["session.share"] || !seen["session.unshare"] {
		t.Fatalf("share actions not audited: %v", seen)
	}
	// Deleting the session removes its shares.
	e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil)
	e.call(t, "alice", "DELETE", base, nil, nil)
	if sh, _ := e.st.ListSharedWith(t.Context(), e.userID(t, "bob"), 10); len(sh) != 0 {
		t.Fatalf("shares outlive the session: %+v", sh)
	}
}

func TestPlanTool(t *testing.T) {
	e := setup(t)
	s, _ := newSession(t, e, "alice")
	e.model.steps = []llm.Message{
		toolUse("p1", "update_plan", `{"steps":[{"title":"Read  the code","status":"completed"},{"title":"Fix it","status":"in_progress"},{"title":"Test","status":"pending"}]}`),
		toolUse("p2", "update_plan", `{"steps":[{"title":"x","status":"maybe"}]}`),
		llm.TextMessage(llm.RoleAssistant, "done"),
	}
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	var plan struct {
		Steps []struct{ Title, Status string } `json:"steps"`
		Seq   int64                            `json:"seq"`
	}
	if c := e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/plan", nil, &plan); c != 200 || len(plan.Steps) != 3 || plan.Seq == 0 {
		t.Fatalf("plan: %d %+v", c, plan)
	}
	if plan.Steps[0].Title != "Read the code" || plan.Steps[1].Status != "in_progress" {
		t.Fatalf("plan steps: %+v", plan.Steps)
	}
	// The invalid update was an error for the model and left the plan alone.
	e.model.mu.Lock()
	last := e.model.seen[2].Messages
	e.model.mu.Unlock()
	res := last[len(last)-1].Content[0]
	if !res.IsError || !strings.Contains(res.ToolOutput, "status") {
		t.Fatalf("bad plan accepted: %+v", res)
	}
	if c := e.call(t, "bob", "GET", "/v1/sessions/"+s.ID+"/plan", nil, nil); c != 404 {
		t.Fatalf("bob plan: %d", c)
	}
	var empty map[string]any
	s2, _ := newSession(t, e, "alice")
	e.call(t, "alice", "GET", "/v1/sessions/"+s2.ID+"/plan", nil, &empty)
	if steps, _ := empty["steps"].([]any); steps == nil || len(steps) != 0 {
		t.Fatalf("empty plan: %v", empty)
	}
}

func TestMessageQueue(t *testing.T) {
	e := setup(t)
	s, _ := newSession(t, e, "alice")
	base := "/v1/sessions/" + s.ID
	e.model.steps = []llm.Message{
		llm.TextMessage(llm.RoleAssistant, "first answer"),
		llm.TextMessage(llm.RoleAssistant, "second answer"),
		llm.TextMessage(llm.RoleAssistant, "third answer"),
		llm.TextMessage(llm.RoleAssistant, "fourth answer"),
	}
	e.model.pause = make(chan struct{})
	e.call(t, "alice", "POST", base+"/messages", map[string]string{"text": "one"}, nil)
	waitFor(t, e, s.ID, agent.EvAssistantDelta, 0)

	// While the turn runs, messages queue instead of failing.
	if c := e.call(t, "alice", "POST", base+"/messages", map[string]string{"text": "busy"}, nil); c != 409 {
		t.Fatalf("direct send while running: %d", c)
	}
	var q struct {
		Queued  store.QueuedMessage `json:"queued"`
		Started bool                `json:"started"`
	}
	if c := e.call(t, "alice", "POST", base+"/queue", map[string]string{"text": "two"}, &q); c != 201 || q.Started {
		t.Fatalf("queue: %d %+v", c, q)
	}
	var drop struct {
		Queued store.QueuedMessage `json:"queued"`
	}
	e.call(t, "alice", "POST", base+"/queue", map[string]string{"text": "never"}, &drop)
	if c := e.call(t, "alice", "DELETE", base+"/queue/"+drop.Queued.ID, nil, nil); c != 204 {
		t.Fatalf("remove queued: %d", c)
	}
	if c := e.call(t, "bob", "POST", base+"/queue", map[string]string{"text": "x"}, nil); c != 404 {
		t.Fatalf("bob queues: %d", c)
	}
	if c := e.call(t, "alice", "POST", base+"/queue", map[string]string{"text": " "}, nil); c != 400 {
		t.Fatalf("empty queued text: %d", c)
	}
	var list []store.QueuedMessage
	e.call(t, "alice", "GET", base+"/queue", nil, &list)
	if len(list) != 1 || list[0].Text != "two" {
		t.Fatalf("queue list: %+v", list)
	}
	close(e.model.pause)
	first := waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	waitFor(t, e, s.ID, agent.EvRunFinished, first.Seq)
	if !e.modelSaw("two") || e.modelSaw("never") {
		t.Fatal("queued message did not run (or a removed one did)")
	}
	e.call(t, "alice", "GET", base+"/queue", nil, &list)
	if len(list) != 0 {
		t.Fatalf("queue after drain: %+v", list)
	}

	// A stopped turn pauses the queue until Run next.
	e.model.pause = make(chan struct{})
	ev, _ := e.st.LatestEvent(t.Context(), s.ID, agent.EvRunFinished)
	e.call(t, "alice", "POST", base+"/messages", map[string]string{"text": "three"}, nil)
	waitFor(t, e, s.ID, agent.EvAssistantDelta, ev.Seq)
	e.call(t, "alice", "POST", base+"/queue", map[string]string{"text": "four"}, nil)
	e.call(t, "alice", "POST", base+"/cancel", nil, nil)
	waitFor(t, e, s.ID, agent.EvRunFinished, ev.Seq)
	e.model.pause = nil
	deadline := time.Now().Add(5 * time.Second)
	for {
		var sess store.Session
		e.call(t, "alice", "GET", base, nil, &sess)
		if sess.Status != agent.StatusRunning && sess.Status != agent.StatusCancelling {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("session did not stop")
		}
		time.Sleep(20 * time.Millisecond)
	}
	time.Sleep(100 * time.Millisecond)
	e.call(t, "alice", "GET", base+"/queue", nil, &list)
	if len(list) != 1 || e.modelSaw("four") {
		t.Fatalf("queue ran after a stopped turn: %+v", list)
	}
	if c := e.call(t, "alice", "POST", base+"/queue/next", nil, nil); c != 202 {
		t.Fatalf("run next: %d", c)
	}
	last, _ := e.st.LatestEvent(t.Context(), s.ID, agent.EvRunFinished)
	waitFor(t, e, s.ID, agent.EvRunFinished, last.Seq)
	if !e.modelSaw("four") {
		t.Fatal("Run next did not run the queued message")
	}
	if c := e.call(t, "alice", "POST", base+"/queue/next", nil, nil); c != 404 {
		t.Fatalf("run next on empty queue: %d", c)
	}
}

// modelSaw reports whether any model request's last user message was text.
func (e *env) modelSaw(text string) bool {
	e.model.mu.Lock()
	defer e.model.mu.Unlock()
	for _, req := range e.model.seen {
		for _, m := range req.Messages {
			if m.Role == llm.RoleUser && m.Text() == text {
				return true
			}
		}
	}
	return false
}

func (e *env) userID(t *testing.T, name string) string {
	t.Helper()
	u, err := e.st.GetUserByEmail(t.Context(), name+"@example.com")
	if err != nil {
		t.Fatal(err)
	}
	return u.ID
}

func TestSwitchModel(t *testing.T) {
	e := setup(t)
	s, _ := newSession(t, e, "alice")
	base := "/v1/sessions/" + s.ID
	var got store.Session
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"model": "fake-2"}, &got); c != 200 || got.Model != "fake-2" {
		t.Fatalf("switch: %d %+v", c, got)
	}
	for _, m := range []string{"fake-admin", "nope"} {
		if c := e.call(t, "alice", "PATCH", base, map[string]any{"model": m}, nil); c != 400 {
			t.Errorf("switch to %s: %d", m, c)
		}
	}
	// An admin acting on alice's session is still bound by alice's role.
	if c := e.call(t, "admin", "PATCH", base, map[string]any{"model": "fake-admin"}, nil); c != 400 {
		t.Fatalf("admin switches alice to an admin-only model: %d", c)
	}
	e.call(t, "alice", "GET", base, nil, &got)
	if got.Model != "fake-2" {
		t.Fatalf("model after rejected switches: %s", got.Model)
	}
	var cu agent.ContextUsage
	e.call(t, "alice", "GET", base+"/context", nil, &cu)
	if cu.Window != 50000 {
		t.Fatalf("context window follows the model: %d", cu.Window)
	}
}

// lastEffort runs one turn and returns the effort the model was sent.
func (e *env) lastEffort(t *testing.T, sid, text string) string {
	t.Helper()
	var after int64
	if ev, err := e.st.LatestEvent(t.Context(), sid, agent.EvRunFinished); err == nil && ev != nil {
		after = ev.Seq
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+sid+"/messages", map[string]string{"text": text}, nil); c != 202 {
		t.Fatalf("send %q: %d", text, c)
	}
	waitFor(t, e, sid, agent.EvRunFinished, after)
	e.model.mu.Lock()
	defer e.model.mu.Unlock()
	return e.model.seen[len(e.model.seen)-1].Effort
}

func TestSessionEffort(t *testing.T) {
	e := setup(t)
	var models []struct {
		Alias         string   `json:"alias"`
		Efforts       []string `json:"efforts"`
		DefaultEffort string   `json:"default_effort"`
	}
	e.call(t, "alice", "GET", "/v1/models", nil, &models)
	if len(models) != 2 || len(models[0].Efforts) != 0 || models[0].Efforts == nil ||
		strings.Join(models[1].Efforts, ",") != "low,high" || models[1].DefaultEffort != "low" {
		t.Fatalf("models list: %+v", models)
	}

	// Creating with a level the model doesn't offer is refused.
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake-2", "config": map[string]any{"effort": "max"}}, nil); c != 400 {
		t.Fatalf("create with unknown effort: %d", c)
	}
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake-2"}, &s); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if err := os.MkdirAll(filepath.Join(e.ws, s.ID), 0o750); err != nil {
		t.Fatal(err)
	}
	base := "/v1/sessions/" + s.ID
	if got := e.lastEffort(t, s.ID, "one"); got != "low" {
		t.Fatalf("model default effort: %q", got)
	}
	var got store.Session
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"effort": "high"}}, &got); c != 200 || got.Config.Effort != "high" {
		t.Fatalf("set effort: %d %+v", c, got.Config)
	}
	if got := e.lastEffort(t, s.ID, "two"); got != "high" {
		t.Fatalf("picked effort: %q", got)
	}
	for _, bad := range []string{"max", "HIGH", "high; rm -rf /"} {
		if c := e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"effort": bad}}, nil); c != 400 {
			t.Errorf("effort %q: %d", bad, c)
		}
	}
	// A read-only guest cannot change it.
	e.call(t, "alice", "POST", base+"/shares", map[string]string{"email": "bob@example.com"}, nil)
	if c := e.call(t, "bob", "PATCH", base, map[string]any{"config": map[string]any{"effort": "low"}}, nil); c != 404 {
		t.Fatalf("guest sets effort: %d", c)
	}
	// Switching to a model without effort levels drops the pick.
	got = store.Session{}
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"model": "fake"}, &got); c != 200 || got.Config.Effort != "" {
		t.Fatalf("switch model: %d %+v", c, got.Config)
	}
	if got := e.lastEffort(t, s.ID, "three"); got != "" {
		t.Fatalf("effort sent to a model without levels: %q", got)
	}
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"effort": "low"}}, nil); c != 400 {
		t.Fatalf("effort on a model without levels: %d", c)
	}
	// Clearing is always allowed.
	if c := e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"effort": ""}}, nil); c != 200 {
		t.Fatalf("clear effort: %d", c)
	}
}

// TestReasoningReplay: a model's reasoning block is stored, replayed on the
// next turn while the prefix is unchanged, dropped once the session's
// instructions change, and never sent to clients.
func TestReasoningReplay(t *testing.T) {
	e := setup(t)
	raw := json.RawMessage(`{"type":"thinking","thinking":"","signature":"c2ln"}`)
	e.model.steps = []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		{Type: llm.BlockReasoning, ReasoningFormat: llm.ReasoningAnthropic, ReasoningRaw: raw}, {Type: llm.BlockText, Text: "first"}}}}
	s, _ := newSession(t, e, "alice")
	base := "/v1/sessions/" + s.ID
	sent := func(t *testing.T, text string) int {
		t.Helper()
		e.lastEffort(t, s.ID, text)
		e.model.mu.Lock()
		defer e.model.mu.Unlock()
		n := 0
		for _, m := range e.model.seen[len(e.model.seen)-1].Messages {
			for _, b := range m.Content {
				if b.Type == llm.BlockReasoning {
					n++
				}
			}
		}
		return n
	}
	if n := sent(t, "one"); n != 0 {
		t.Fatalf("first turn sent %d reasoning blocks", n)
	}
	if n := sent(t, "two"); n != 1 {
		t.Fatalf("unchanged prefix: replayed %d reasoning blocks, want 1", n)
	}
	e.call(t, "alice", "PATCH", base, map[string]any{"config": map[string]any{"system_prompt": "be brief"}}, nil)
	if n := sent(t, "three"); n != 0 {
		t.Fatalf("after the system prompt changed: replayed %d stale reasoning blocks", n)
	}

	stored, _ := e.st.ListMessages(t.Context(), s.ID, false)
	var tagged bool
	for _, m := range stored {
		if strings.Contains(string(m.Content), `"reasoning_context"`) {
			tagged = true
		}
	}
	if !tagged {
		t.Fatal("reasoning stored without its context")
	}
	var listed []store.StoredMessage
	e.call(t, "alice", "GET", base+"/messages", nil, &listed)
	evs, _ := e.st.ListEvents(t.Context(), s.ID, 0, 1000)
	for _, m := range listed {
		if strings.Contains(string(m.Content), "reasoning") || strings.Contains(string(m.Content), "c2ln") {
			t.Fatalf("message API exposes reasoning: %s", m.Content)
		}
	}
	for _, ev := range evs {
		if strings.Contains(string(ev.Data), "c2ln") {
			t.Fatalf("event %s exposes reasoning: %s", ev.Type, ev.Data)
		}
	}
	if len(listed) == 0 || !strings.Contains(string(listed[1].Content), "first") {
		t.Fatalf("assistant text lost: %+v", listed)
	}
}
