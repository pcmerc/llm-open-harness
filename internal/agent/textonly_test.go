package agent

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/policy"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

// thinking answers with reasoning and text, and records requests.
type thinking struct {
	mu   sync.Mutex
	reqs []llm.Request
}

func (p *thinking) Name() string { return "t" }
func (p *thinking) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reqs = append(p.reqs, req)
	return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
		llm.ThoughtBlock("private chain of thought"), {Type: llm.BlockText, Text: "answer"},
	}}, StopReason: llm.StopEndTurn}, nil
}

func TestTextOnlyModel(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, _ := config.Parse([]byte("sandbox:\n  mode: none\n  workspace_root: " + filepath.Join(dir, "ws") + "\n"))
	p := &thinking{}
	off := false
	reg := registry.New([]registry.Model{{ModelConfig: config.ModelConfig{Alias: "m", Model: "m", MaxTokens: 100, ContextWindow: 100000, Tools: &off}, Provider: p}})
	exec, _ := sandbox.New(ctx, cfg.Sandbox)
	r := &Runner{Store: st, Models: reg, Tools: tools.NewRegistry(), Policy: policy.New(cfg.Policy), Exec: exec, Bus: NewBus(),
		Cfg: cfg.Agent, Sandbox: cfg.Sandbox, Owner: "t", LeaseTTL: time.Minute}
	u := &store.User{Email: "textonly@b.c", Role: "operator"}
	st.CreateUser(ctx, u)
	s := &store.Session{UserID: u.ID, Model: "m"}
	st.CreateSession(ctx, s)

	// An earlier turn (e.g. on another model) used a tool.
	call := llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: "c1", ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"ls"}`)}}}
	result := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: "c1", ToolOutput: "main.go"}}}
	for _, m := range []llm.Message{llm.TextMessage(llm.RoleUser, "list files"), call, result, llm.TextMessage(llm.RoleAssistant, "done")} {
		if err := r.appendMessage(ctx, s.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 2; i++ {
		lease, err := r.Start(ctx, s.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Run(ctx, lease, u, "and now?"); err != nil {
			t.Fatal(err)
		}
	}
	if len(p.reqs) != 2 {
		t.Fatalf("%d model calls", len(p.reqs))
	}
	req := p.reqs[1]
	if len(req.Tools) != 0 || !strings.Contains(req.System, "No tools are available") {
		t.Fatalf("tools offered: %d, system: %q", len(req.Tools), req.System)
	}
	var sawCall bool
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolUse || b.Type == llm.BlockToolResult {
				t.Fatalf("tool block sent to a text-only model: %+v", b)
			}
			sawCall = sawCall || strings.Contains(b.Text, "[earlier tool call bash:")
		}
	}
	if !sawCall {
		t.Fatal("earlier tool call not kept as text")
	}
	// The reasoning is stored for display.
	msgs, _ := st.ListMessages(ctx, s.ID, true)
	var stored bool
	for _, m := range msgs {
		stored = stored || strings.Contains(string(m.Content), `"thought"`)
	}
	if !stored {
		t.Fatal("thought not stored")
	}
	if n := EstimateTokens("", []llm.Message{{Content: []llm.ContentBlock{llm.ThoughtBlock(strings.Repeat("x", 10000))}}}); n > 100 {
		t.Fatalf("thought counted toward context: %d", n)
	}
}
