package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/changes"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/policy"
	"github.com/pcmerc/llm-open-harness/internal/ratelimit"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

// scripted is a fake model that returns canned responses in order.
type scripted struct {
	mu    sync.Mutex
	steps []llm.Message
	calls int
	seen  []llm.Request
	// pause, when set, blocks a stream after its first delta until closed.
	pause chan struct{}
	// route, when set, answers requests it recognizes (ok) before the
	// script, without the lock, so concurrent callers can be tested.
	route func(ctx context.Context, req llm.Request) (llm.Message, bool)
}

// Stream emits the scripted text in small pieces, so every server test also
// exercises the streaming path.
func (s *scripted) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	resp, err := s.Complete(ctx, req)
	if err != nil {
		return nil, err
	}
	text := resp.Message.Text()
	for i := 0; i < len(text); i += 3 {
		fn(llm.Delta{Text: text[i:min(i+3, len(text))]})
		if i == 0 && s.pause != nil {
			select {
			case <-s.pause:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
	}
	return resp, nil
}

func (s *scripted) Name() string { return "fake" }
func (s *scripted) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	if s.route != nil {
		if m, ok := s.route(ctx, req); ok {
			stop := llm.StopEndTurn
			if len(m.ToolUses()) > 0 {
				stop = llm.StopToolUse
			}
			return &llm.Response{Message: m, StopReason: stop, Usage: llm.Usage{InputTokens: 7, OutputTokens: 3}}, nil
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seen = append(s.seen, req)
	if s.calls >= len(s.steps) {
		return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, "out of script"), StopReason: llm.StopEndTurn}, nil
	}
	m := s.steps[s.calls]
	s.calls++
	stop := llm.StopEndTurn
	if len(m.ToolUses()) > 0 {
		stop = llm.StopToolUse
	}
	return &llm.Response{Message: m, StopReason: stop, Usage: llm.Usage{InputTokens: 10, OutputTokens: 5}}, nil
}

func toolUse(id, name, input string) llm.Message {
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: id, ToolName: name, ToolInput: json.RawMessage(input)}}}
}

type env struct {
	srv    *httptest.Server
	st     *store.Store
	model  *scripted
	ws     string
	toks   map[string]string // role/name -> token
	srvCfg *config.Config
	runner *agent.Runner
	server *Server
	// mfa holds each person's authenticator secret and unused recovery
	// codes once a browser sign-in set them up (see mfaLogin).
	mfa map[string]*mfaCreds
}

func setup(t *testing.T) *env {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg, err := config.Parse([]byte("sandbox:\n  mode: local\n  workspace_root: " + filepath.Join(dir, "ws") + "\n"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Agent.ApprovalTimeout = 20 * time.Second
	// The tests act as administrators with API keys; MFA tests turn this
	// off to check the default.
	cfg.Auth.APIKeys.AdminActions = true
	// The tests sign in with MFA required (the default is optional).
	cfg.Auth.MFA.Mode = config.MFARequired
	model := &scripted{}
	reg := registry.New([]registry.Model{
		{ModelConfig: config.ModelConfig{Alias: "fake", Provider: "fake", Model: "m", MaxTokens: 100, ContextWindow: 100000}, Provider: model},
		{ModelConfig: config.ModelConfig{Alias: "fake-2", Provider: "fake", Model: "m2", MaxTokens: 100, ContextWindow: 50000,
			Efforts: []string{"low", "high"}, DefaultEffort: "low"}, Provider: model},
		{ModelConfig: config.ModelConfig{Alias: "fake-admin", Provider: "fake", Model: "m3", MaxTokens: 100, ContextWindow: 50000, AllowedRoles: []string{"admin"}}, Provider: model},
	})
	exec, _ := sandbox.New(context.Background(), cfg.Sandbox)
	tokens, err := auth.NewTokens(st, time.Hour, []byte("test-pepper-0123456789abcdef0123456789"))
	if err != nil {
		t.Fatal(err)
	}
	runner := &agent.Runner{Store: st, Models: reg, Tools: tools.NewRegistry(tools.Builtins(nil)...), Policy: policy.New(cfg.Policy),
		Exec: exec, Bus: agent.NewBus(), Cfg: cfg.Agent, Sandbox: cfg.Sandbox, Owner: "test",
		Changes: &changes.Tracker{Dir: filepath.Join(dir, "ws", ".baselines")}}
	cfg.Library.Root = filepath.Join(dir, "library")
	s := &Server{Cfg: cfg, Store: st, Tokens: tokens, Runner: runner, Models: reg, Limiter: ratelimit.NewMemory(ratelimit.Limits{RequestsPerMinute: 10000, Burst: 1000, MaxConcurrent: 4})}
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)

	e := &env{srv: srv, st: st, model: model, ws: cfg.Sandbox.WorkspaceRoot, toks: map[string]string{}, srvCfg: cfg, runner: runner, server: s, mfa: map[string]*mfaCreds{}}
	for _, u := range []struct{ name, role string }{{"admin", "admin"}, {"alice", "operator"}, {"bob", "operator"}, {"viewer", "viewer"}} {
		user := &store.User{Email: u.name + "@example.com", Role: u.role}
		if err := st.CreateUser(ctx, user); err != nil {
			t.Fatal(err)
		}
		tok, _, err := tokens.IssueAPIKey(ctx, user.ID, "t", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		e.toks[u.name] = tok
	}
	return e
}

func (e *env) call(t *testing.T, who, method, path string, body any, out any) int {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, e.srv.URL+path, rd)
	if who != "" {
		req.Header.Set("Authorization", "Bearer "+e.toks[who])
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if out != nil {
		_ = json.NewDecoder(resp.Body).Decode(out)
	}
	return resp.StatusCode
}

func TestAuthAndRBAC(t *testing.T) {
	e := setup(t)
	if c := e.call(t, "", "GET", "/v1/me", nil, nil); c != 401 {
		t.Fatalf("unauthenticated: %d", c)
	}
	e.toks["bogus"] = "olh_k_notarealkey"
	if c := e.call(t, "bogus", "GET", "/v1/me", nil, nil); c != 401 {
		t.Fatalf("bogus token: %d", c)
	}
	if c := e.call(t, "viewer", "POST", "/v1/sessions", map[string]any{"model": "fake"}, nil); c != 403 {
		t.Fatalf("viewer create: %d", c)
	}
	if c := e.call(t, "alice", "GET", "/v1/admin/users", nil, nil); c != 403 {
		t.Fatalf("operator admin: %d", c)
	}
	var s store.Session
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s); c != 201 {
		t.Fatalf("create: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "nope"}, nil); c != 400 {
		t.Fatalf("unknown model: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "extra": 1}, nil); c != 400 {
		t.Fatalf("unknown field: %d", c)
	}
	// Bob cannot see, run, or delete Alice's session (404 hides existence).
	for _, m := range []struct{ method, path string }{{"GET", "/v1/sessions/" + s.ID}, {"POST", "/v1/sessions/" + s.ID + "/messages"}, {"DELETE", "/v1/sessions/" + s.ID}, {"GET", "/v1/sessions/" + s.ID + "/events"}} {
		if c := e.call(t, "bob", m.method, m.path, map[string]string{"text": "x"}, nil); c != 404 {
			t.Errorf("bob %s %s: %d", m.method, m.path, c)
		}
	}
	if c := e.call(t, "admin", "GET", "/v1/sessions/"+s.ID, nil, nil); c != 200 {
		t.Fatalf("admin read: %d", c)
	}
	// Disabling a user revokes their credentials immediately.
	var users []store.User
	e.call(t, "admin", "GET", "/v1/admin/users", nil, &users)
	for _, u := range users {
		if u.Email == "bob@example.com" {
			if c := e.call(t, "admin", "PATCH", "/v1/admin/users/"+u.ID, map[string]any{"disabled": true}, nil); c != 200 {
				t.Fatalf("disable: %d", c)
			}
		}
	}
	if c := e.call(t, "bob", "GET", "/v1/me", nil, nil); c != 401 {
		t.Fatalf("disabled user still authenticated: %d", c)
	}
}

func waitFor(t *testing.T, e *env, sid, typ string, after int64) store.Event {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		var evs []store.Event
		e.call(t, "alice", "GET", "/v1/sessions/"+sid+"/events?after=0", nil, &evs)
		for _, ev := range evs {
			if ev.Type == typ && ev.Seq > after {
				return ev
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", typ)
	return store.Event{}
}

func TestAgentLoopApprovalAndVerify(t *testing.T) {
	e := setup(t)
	e.model.steps = []llm.Message{
		toolUse("t1", "write_file", `{"path":"hello.txt","content":"broken"}`), // needs approval
		toolUse("t2", "bash", `{"command":"cat hello.txt"}`),                   // auto-approved
		llm.TextMessage(llm.RoleAssistant, "done"),                             // verification fails
		toolUse("t3", "edit_file", `{"path":"hello.txt","old_string":"broken","new_string":"fixed"}`),
		llm.TextMessage(llm.RoleAssistant, "fixed it"), // verification passes
	}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake", "config": map[string]any{
		"verify_commands": []string{"grep -q fixed hello.txt"}, "auto_approve": []string{"bash", "edit_file"}}}, &s)
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "make hello.txt"}, nil); c != 202 {
		t.Fatalf("post: %d", c)
	}
	// Concurrent run on the same session is refused by the lease.
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "again"}, nil); c != 409 {
		t.Fatalf("expected 409 for concurrent run, got %d", c)
	}

	ev := waitFor(t, e, s.ID, agent.EvApprovalRequest, 0)
	var ar struct {
		ApprovalID string `json:"approval_id"`
	}
	json.Unmarshal(ev.Data, &ar)
	if c := e.call(t, "bob", "POST", "/v1/approvals/"+ar.ApprovalID, map[string]string{"decision": "approve"}, nil); c != 404 {
		t.Fatalf("bob must not approve alice's tool call: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/approvals/"+ar.ApprovalID, map[string]string{"decision": "approve"}, nil); c != 200 {
		t.Fatalf("approve: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/approvals/"+ar.ApprovalID, map[string]string{"decision": "deny"}, nil); c != 409 {
		t.Fatalf("double decision: %d", c)
	}

	fin := waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	var fd map[string]string
	json.Unmarshal(fin.Data, &fd)
	if fd["status"] != "idle" {
		t.Fatalf("final status %v", fd)
	}
	b, err := os.ReadFile(filepath.Join(e.ws, s.ID, "hello.txt"))
	if err != nil || string(b) != "fixed" {
		t.Fatalf("workspace file: %q %v", b, err)
	}
	var evs []store.Event
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/events", nil, &evs)
	var verifies []bool
	for _, ev := range evs {
		if ev.Type == agent.EvVerify {
			var v struct{ Passed bool }
			json.Unmarshal(ev.Data, &v)
			verifies = append(verifies, v.Passed)
		}
	}
	if len(verifies) != 2 || verifies[0] || !verifies[1] {
		t.Fatalf("verification sequence %v", verifies)
	}
	if e.model.calls != 5 {
		t.Fatalf("model calls = %d", e.model.calls)
	}
	// The verification failure was fed back to the model.
	last := e.model.seen[3].Messages
	if txt := last[len(last)-1].Text(); !bytes.Contains([]byte(txt), []byte("verification failed")) {
		t.Fatalf("model did not see verification failure: %q", txt)
	}
	var sess store.Session
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID, nil, &sess)
	if sess.TokensIn != 50 || sess.TokensOut != 25 {
		t.Fatalf("usage not tracked: %+v", sess)
	}
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit", nil, &audit)
	found := false
	for _, a := range audit {
		found = found || a.Action == "approval.approved"
	}
	if !found {
		t.Fatal("approval not audited")
	}
}

func TestDeniedApproval(t *testing.T) {
	e := setup(t)
	e.model.steps = []llm.Message{
		toolUse("t1", "bash", `{"command":"echo hi > x"}`),
		llm.TextMessage(llm.RoleAssistant, "ok, stopping"),
	}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "go"}, nil)
	ev := waitFor(t, e, s.ID, agent.EvApprovalRequest, 0)
	var ar struct {
		ApprovalID string `json:"approval_id"`
	}
	json.Unmarshal(ev.Data, &ar)
	e.call(t, "alice", "POST", "/v1/approvals/"+ar.ApprovalID, map[string]string{"decision": "deny", "reason": "no"}, nil)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)
	if _, err := os.Stat(filepath.Join(e.ws, s.ID, "x")); !os.IsNotExist(err) {
		t.Fatal("denied command ran")
	}
	res := e.model.seen[1].Messages
	blk := res[len(res)-1].Content[0]
	if !blk.IsError || !bytes.Contains([]byte(blk.ToolOutput), []byte("denied")) {
		t.Fatalf("model not told about denial: %+v", blk)
	}
}

func TestStreamingDeltas(t *testing.T) {
	e := setup(t)
	e.model.pause = make(chan struct{})
	answer := "Streaming answer with several chunks."
	e.model.steps = []llm.Message{llm.TextMessage(llm.RoleAssistant, answer)}
	var s store.Session
	e.call(t, "alice", "POST", "/v1/sessions", map[string]any{"model": "fake"}, &s)
	if c := e.call(t, "alice", "POST", "/v1/sessions/"+s.ID+"/messages", map[string]string{"text": "hi"}, nil); c != 202 {
		t.Fatalf("post: %d", c)
	}
	// The first piece is flushed by the timer while the model is paused.
	ev := waitFor(t, e, s.ID, agent.EvAssistantDelta, 0)
	var d map[string]any
	_ = json.Unmarshal(ev.Data, &d)
	if d["text"] != answer[:3] {
		t.Fatalf("first delta = %v", d)
	}
	close(e.model.pause)
	waitFor(t, e, s.ID, agent.EvRunFinished, 0)

	var evs []store.Event
	e.call(t, "alice", "GET", "/v1/sessions/"+s.ID+"/events?after=0", nil, &evs)
	final, markers := "", 0
	var finalSeq, lastSeq int64
	for _, ev := range evs {
		if ev.Seq <= lastSeq {
			t.Fatalf("event seqs not increasing: %d after %d", ev.Seq, lastSeq)
		}
		lastSeq = ev.Seq
		switch ev.Type {
		case agent.EvAssistantDelta:
			t.Fatalf("delta events should be compacted after the final message: %s", ev.Data)
		case store.EvStreamCompacted:
			markers++
		case agent.EvAssistant:
			final, finalSeq = string(ev.Data), ev.Seq
		}
	}
	if !strings.Contains(final, answer) {
		t.Fatalf("final message missing: %s", final)
	}
	if markers != 1 {
		t.Fatalf("want one compaction marker, got %d", markers)
	}
	// A live client that already received the delta resumes after its seq;
	// it must still see the final message (seqs are never reused).
	if finalSeq <= ev.Seq {
		t.Fatalf("final message seq %d reuses a delta seq (delta was %d)", finalSeq, ev.Seq)
	}
	var tail []store.Event
	e.call(t, "alice", "GET", fmt.Sprintf("/v1/sessions/%s/events?after=%d", s.ID, ev.Seq), nil, &tail)
	seen := map[string]bool{}
	for _, x := range tail {
		seen[x.Type] = true
	}
	if !seen[agent.EvAssistant] || !seen[agent.EvRunFinished] {
		t.Fatalf("client resuming after the delta missed events: %v", seen)
	}
}
