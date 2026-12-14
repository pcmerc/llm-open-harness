package agent

import (
	"context"
	"encoding/json"
	"fmt"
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

// bigTool prints many numbered lines tagged with its input.
type bigTool struct{}

func (bigTool) Spec() llm.ToolSpec {
	return llm.ToolSpec{Name: "big", InputSchema: json.RawMessage(`{"type":"object","properties":{"tag":{"type":"string"}}}`)}
}
func (bigTool) Subject(json.RawMessage) string { return "" }
func (bigTool) ReadOnly() bool                 { return true }
func (bigTool) Run(_ context.Context, _ *tools.Env, in json.RawMessage) (string, error) {
	var v struct{ Tag string }
	_ = json.Unmarshal(in, &v)
	var b strings.Builder
	for i := 1; i <= 300; i++ {
		fmt.Fprintf(&b, "%s line %d\n", v.Tag, i)
	}
	return b.String(), nil
}

// toolLoop calls big ten times, then reads back the first output, then ends.
type toolLoop struct {
	mu   sync.Mutex
	reqs []llm.Request
}

func (p *toolLoop) Name() string { return "loop" }
func (p *toolLoop) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.reqs)
	p.reqs = append(p.reqs, req)
	use := func(id, name, input string) *llm.Response {
		return &llm.Response{Message: llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ToolUseID: id, ToolName: name, ToolInput: json.RawMessage(input)}}}, StopReason: llm.StopToolUse}
	}
	switch {
	case n < 10:
		return use(fmt.Sprintf("c%d", n), "big", fmt.Sprintf(`{"tag":"out%d"}`, n)), nil
	case n == 10:
		return use("r1", tools.ReadToolOutputName, `{"id":"c0","offset":2,"limit":3}`), nil
	}
	return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, "done"), StopReason: llm.StopEndTurn}, nil
}

func resultFor(req llm.Request, id string) string {
	for _, m := range req.Messages {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && b.ToolUseID == id {
				return b.ToolOutput
			}
		}
	}
	return ""
}

func TestShortenOlderToolOutput(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	cfg, err := config.Parse([]byte("sandbox:\n  mode: none\n  workspace_root: " + filepath.Join(dir, "ws") +
		"\nagent:\n  tool_output_history: {keep_turns: 2, min_bytes: 1000}\n"))
	if err != nil {
		t.Fatal(err)
	}
	p := &toolLoop{}
	reg := registry.New([]registry.Model{{ModelConfig: config.ModelConfig{Alias: "m", Model: "m", MaxTokens: 100, ContextWindow: 1000000}, Provider: p}})
	exec, _ := sandbox.New(ctx, cfg.Sandbox)
	r := &Runner{Store: st, Models: reg, Tools: tools.NewRegistry(bigTool{}, tools.ReadToolOutput{}), Policy: policy.New(cfg.Policy),
		Exec: exec, Bus: NewBus(), Cfg: cfg.Agent, Sandbox: cfg.Sandbox, Owner: "t", LeaseTTL: time.Minute}
	u := &store.User{Email: "shorten@b.c", Role: "operator"}
	st.CreateUser(ctx, u)
	s := &store.Session{UserID: u.ID, Model: "m"}
	st.CreateSession(ctx, s)
	lease, err := r.Start(ctx, s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Run(ctx, lease, u, "go"); err != nil {
		t.Fatal(err)
	}
	if len(p.reqs) != 12 {
		t.Fatalf("got %d model calls", len(p.reqs))
	}

	// Request 10 follows 10 turns: with keep_turns 2 the first 8 are shortened.
	req := p.reqs[10]
	old, recent := resultFor(req, "c0"), resultFor(req, "c9")
	if !strings.Contains(old, `read_tool_output with id "c0"`) || !strings.HasPrefix(strings.SplitN(old, "\n", 2)[1], "out0 line 1\n") ||
		!strings.Contains(old, "out0 line 300") || len(old) > 1200 {
		t.Fatalf("c0 not shortened as expected:\n%s", old)
	}
	if strings.Contains(resultFor(req, "c8"), "shortened") || !strings.Contains(recent, "out9 line 150\n") {
		t.Fatal("recent output was shortened")
	}
	// Requests between cut-off steps share the shortened prefix.
	for i := 0; i < 8; i++ {
		id := fmt.Sprintf("c%d", i)
		if resultFor(p.reqs[8], id) != resultFor(p.reqs[9], id) {
			t.Fatalf("%s differs between requests 8 and 9", id)
		}
	}
	if !strings.Contains(resultFor(p.reqs[8], "c5"), "shortened") || strings.Contains(resultFor(p.reqs[8], "c6"), "shortened") {
		t.Fatal("cut-off at request 8 wrong")
	}

	// read_tool_output returned the requested lines of the stored output.
	got := resultFor(p.reqs[11], "r1")
	if got != "[lines 2-4 of 301]\nout0 line 2\nout0 line 3\nout0 line 4" {
		t.Fatalf("read_tool_output = %q", got)
	}
	// Stored messages keep the full output.
	out, ok, err := findToolOutput(ctx, st, s.ID, "c0")
	if err != nil || !ok || !strings.Contains(out, "out0 line 150\n") {
		t.Fatal("stored output changed")
	}
	// Another session can't read it.
	other := &store.Session{UserID: u.ID, Model: "m"}
	st.CreateSession(ctx, other)
	if _, ok, err := findToolOutput(ctx, st, other.ID, "c0"); err != nil || ok {
		t.Fatal("output found from another session")
	}
}

func TestShortenToolOutputSteps(t *testing.T) {
	big := strings.Repeat("x", 3000)
	var msgs []llm.Message
	for i := 0; i < 7; i++ {
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs,
			llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: id, ToolName: "big"}}},
			llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: id, ToolOutput: big}}})
	}
	for turns, want := range map[int]int{3: 0, 4: 0, 5: 0, 6: 3, 7: 3} {
		in := msgs[:2*turns]
		out, n := shortenToolOutput(in, 3, 2048)
		if n != want {
			t.Errorf("%d turns: shortened %d, want %d", turns, n, want)
		}
		if in[1].Content[0].ToolOutput != big {
			t.Fatal("input modified")
		}
		_ = out
	}
	// Short output, errors without ids and keep_turns 0 are left alone.
	if _, n := shortenToolOutput(msgs, 3, 4000); n != 0 {
		t.Errorf("output under min_bytes shortened")
	}
	if _, n := shortenToolOutput(msgs, 0, 0); n != 0 {
		t.Errorf("keep_turns 0 shortened")
	}
}
