package agent

import (
	"context"
	"encoding/json"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/egress"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/policy"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

func TestRepairDanglingToolUse(t *testing.T) {
	msgs := []llm.Message{
		llm.TextMessage(llm.RoleUser, "go"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ToolUseID: "a", ToolName: "bash"},
			{Type: llm.BlockToolUse, ToolUseID: "b", ToolName: "bash"},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: "a", ToolOutput: "ok"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: "c", ToolName: "bash"}}},
	}
	out := Repair(msgs)
	if len(out) != 5 {
		t.Fatalf("len %d", len(out))
	}
	if len(out[2].Content) != 2 || out[2].Content[0].ToolUseID != "b" || !out[2].Content[0].IsError {
		t.Fatalf("missing result for b not injected: %+v", out[2])
	}
	if out[4].Role != llm.RoleUser || out[4].Content[0].ToolUseID != "c" {
		t.Fatalf("trailing tool_use not answered: %+v", out[4])
	}
}

func TestCompactionCutNeverSplitsToolPairs(t *testing.T) {
	var msgs []llm.Message
	for i := 0; i < 10; i++ {
		msgs = append(msgs,
			llm.TextMessage(llm.RoleUser, "task"),
			llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: "x"}}},
			llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: "x"}}},
			llm.TextMessage(llm.RoleAssistant, "ok"))
	}
	cut := compactionCut(msgs, 5)
	if cut == 0 || msgs[cut].Role != llm.RoleUser || msgs[cut].Content[0].Type != llm.BlockText || len(msgs)-cut < 5 {
		t.Fatalf("bad cut %d", cut)
	}
}

type summarizing struct {
	mu        sync.Mutex
	summaries int
	calls     int
	lastReq   llm.Request
}

func (s *summarizing) Name() string { return "s" }
func (s *summarizing) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if req.System == summarizerPrompt {
		s.summaries++
		return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, "SUMMARY-OF-EARLIER-WORK")}, nil
	}
	s.calls++
	s.lastReq = req
	return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, strings.Repeat("reply ", 200)), StopReason: llm.StopEndTurn}, nil
}

func TestCompactionAcrossTurns(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, _ := config.Parse([]byte("sandbox:\n  mode: none\n  workspace_root: " + filepath.Join(dir, "ws") + "\nagent:\n  keep_recent_messages: 2\n"))
	p := &summarizing{}
	reg := registry.New([]registry.Model{{ModelConfig: config.ModelConfig{Alias: "m", Model: "m", MaxTokens: 100, ContextWindow: 2000}, Provider: p}})
	exec, _ := sandbox.New(context.Background(), cfg.Sandbox)
	r := &Runner{Store: st, Models: reg, Tools: tools.NewRegistry(), Policy: policy.New(cfg.Policy), Exec: exec, Bus: NewBus(),
		Cfg: cfg.Agent, Sandbox: cfg.Sandbox, Owner: "t", LeaseTTL: time.Minute}
	u := &store.User{Email: "a@b.c", Role: "operator"}
	st.CreateUser(ctx, u)
	s := &store.Session{UserID: u.ID, Model: "m"}
	st.CreateSession(ctx, s)

	for i := 0; i < 6; i++ {
		lease, err := r.Start(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Run(ctx, lease, u, strings.Repeat("please do the thing ", 50)); err != nil {
			t.Fatal(err)
		}
	}
	if p.summaries == 0 {
		t.Fatal("compaction never triggered")
	}
	first := p.lastReq.Messages[0]
	if !strings.Contains(first.Text(), "SUMMARY-OF-EARLIER-WORK") {
		t.Fatalf("summary not injected: %q", first.Text())
	}
	if EstimateTokens(p.lastReq.System, p.lastReq.Messages) > 2000 {
		t.Fatal("context still over window after compaction")
	}
	all, _ := st.ListMessages(ctx, s.ID, false)
	active, _ := st.ListMessages(ctx, s.ID, true)
	if len(active) >= len(all) {
		t.Fatal("nothing marked compacted")
	}
	var evs []store.Event
	evs, _ = st.ListEvents(ctx, s.ID, 0, 1000)
	found := false
	for _, e := range evs {
		found = found || e.Type == EvCompacted
	}
	if !found {
		t.Fatal("no compaction event")
	}
	_ = json.Valid
}

func TestLeaseExclusive(t *testing.T) {
	ctx := context.Background()
	st, _ := store.Open(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	defer st.Close()
	u := &store.User{Email: "a@b.c", Role: "operator"}
	st.CreateUser(ctx, u)
	s := &store.Session{UserID: u.ID, Model: "m"}
	st.CreateSession(ctx, s)
	if ok, _ := st.AcquireLease(ctx, s.ID, "replica-a", time.Minute); !ok {
		t.Fatal("a should acquire")
	}
	if ok, _ := st.AcquireLease(ctx, s.ID, "replica-b", time.Minute); ok {
		t.Fatal("b must not steal a live lease")
	}
	st.ReleaseLease(ctx, s.ID, "replica-a")
	if ok, _ := st.AcquireLease(ctx, s.ID, "replica-b", time.Millisecond); !ok {
		t.Fatal("b should acquire after release")
	}
	time.Sleep(5 * time.Millisecond)
	if ok, _ := st.AcquireLease(ctx, s.ID, "replica-a", time.Minute); !ok {
		t.Fatal("a should take over an expired lease")
	}
}

func TestProxyURLGrants(t *testing.T) {
	key := egress.DeriveKey([]byte("k"))
	r := &Runner{Egress: &egress.Issuer{Key: key, Address: "relay:3128"}, Sandbox: config.Sandbox{Timeout: time.Minute}}
	grant := func(p *store.Project) (egress.Grant, string) {
		t.Helper()
		f := r.proxyURL("s1", "u1", p)
		u, err := f(10 * time.Hour) // longer than the sandbox allows: capped
		if err != nil {
			t.Fatal(err)
		}
		if u == "" {
			return egress.Grant{}, ""
		}
		pu, _ := url.Parse(u)
		pw, _ := pu.User.Password()
		g, err := egress.Open(key, pw, time.Now())
		if err != nil {
			t.Fatal(err)
		}
		if g.Exp > time.Now().Add(4*time.Minute).Unix() {
			t.Fatalf("grant outlives the sandbox timeout: %v", time.Until(time.Unix(g.Exp, 0)))
		}
		return g, u
	}
	if g, _ := grant(nil); g.Narrow || g.Session != "s1" || g.User != "u1" {
		t.Fatalf("no project: %+v", g)
	}
	hosts := []string{"pypi.org"}
	if g, _ := grant(&store.Project{Config: store.ProjectConfig{EgressHosts: &hosts}}); !g.Narrow || len(g.Hosts) != 1 {
		t.Fatalf("narrowed: %+v", g)
	}
	none := []string{}
	if _, u := grant(&store.Project{Config: store.ProjectConfig{EgressHosts: &none}}); u != "" {
		t.Fatalf("network off must issue no grant, got %q", u)
	}
	if (&Runner{}).proxyURL("s", "u", nil) != nil {
		t.Fatal("no issuer, no proxy")
	}
}

func TestNetworkNote(t *testing.T) {
	r := &Runner{Sandbox: config.Sandbox{Egress: config.Egress{AllowedHosts: []string{"pypi.org", "*.github.com"}, AllowedPorts: []int{443}}}}
	if r.networkNote(nil) != "" {
		t.Fatal("no proxy, no note")
	}
	r.Egress = &egress.Issuer{}
	if n := r.networkNote(nil); !strings.Contains(n, "pypi.org, *.github.com") || !strings.Contains(n, "ports 443") {
		t.Fatalf("admin list: %q", n)
	}
	h := []string{"pypi.org"}
	if n := r.networkNote(&store.Project{Config: store.ProjectConfig{EgressHosts: &h}}); strings.Contains(n, "github") {
		t.Fatalf("project narrowing: %q", n)
	}
	none := []string{}
	if n := r.networkNote(&store.Project{Config: store.ProjectConfig{EgressHosts: &none}}); !strings.Contains(n, "no network access") {
		t.Fatalf("off: %q", n)
	}
}
