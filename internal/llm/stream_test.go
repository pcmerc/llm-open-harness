package llm_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/anthropic"
	"github.com/pcmerc/llm-open-harness/internal/llm/bedrock"
	"github.com/pcmerc/llm-open-harness/internal/llm/ollama"
	"github.com/pcmerc/llm-open-harness/internal/llm/openai"
)

// streamServer replies with body in small writes (to exercise chunking)
// and records the decoded request.
func streamServer(t *testing.T, body string, got *map[string]any) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if got != nil {
			_ = json.Unmarshal(b, got)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		f := w.(http.Flusher)
		for len(body) > 0 {
			n := min(7, len(body))
			_, _ = io.WriteString(w, body[:n])
			f.Flush()
			body = body[n:]
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func collect() (*strings.Builder, llm.DeltaFunc) {
	var b strings.Builder
	return &b, func(d llm.Delta) {
		if d.Reset {
			b.WriteString("<RESET>")
		}
		b.WriteString(d.Text)
	}
}

const anthropicSSE = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":10,"cache_read_input_tokens":900,"cache_creation_input_tokens":50,"output_tokens":1}}}

event: ping
data: {"type":"ping"}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hel"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"lo"}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"tu1","name":"bash","input":{}}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"{\"comm"}}

event: content_block_delta
data: {"type":"content_block_delta","index":1,"delta":{"type":"input_json_delta","partial_json":"and\":\"ls\"}"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":42}}

event: message_stop
data: {"type":"message_stop"}

`

func TestAnthropicStreamAndCache(t *testing.T) {
	var got map[string]any
	srv := streamServer(t, anthropicSSE, &got)
	req := conv
	req.PromptCache = true
	text, fn := collect()
	r, err := anthropic.New("a", srv.URL, "k", nil).Stream(context.Background(), req, fn)
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hello" || r.Message.Text() != "Hello" {
		t.Fatalf("text %q / %q", text, r.Message.Text())
	}
	tu := r.Message.ToolUses()
	if len(tu) != 1 || tu[0].ToolUseID != "tu1" || string(tu[0].ToolInput) != `{"command":"ls"}` || r.StopReason != llm.StopToolUse {
		t.Fatalf("tool use %+v stop %s", tu, r.StopReason)
	}
	if r.Usage.InputTokens != 960 || r.Usage.CacheReadTokens != 900 || r.Usage.CacheWriteTokens != 50 || r.Usage.OutputTokens != 42 {
		t.Fatalf("usage %+v", r.Usage)
	}

	// Request shape: streaming plus three cache breakpoints.
	if got["stream"] != true {
		t.Fatal("stream flag not sent")
	}
	sys := got["system"].([]any)[0].(map[string]any)
	tools := got["tools"].([]any)
	msgs := got["messages"].([]any)
	lastMsg := msgs[len(msgs)-1].(map[string]any)["content"].([]any)
	for name, v := range map[string]any{
		"system": sys["cache_control"], "last tool": tools[len(tools)-1].(map[string]any)["cache_control"],
		"last block": lastMsg[len(lastMsg)-1].(map[string]any)["cache_control"],
	} {
		if cc, _ := v.(map[string]any); cc["type"] != "ephemeral" {
			t.Errorf("no cache_control on %s", name)
		}
	}
	raw, _ := json.Marshal(got["messages"])
	if strings.Count(string(raw), "cache_control") != 1 {
		t.Fatalf("expected exactly one message breakpoint: %s", raw)
	}

	// Without PromptCache the system prompt stays a plain string, no markers.
	plain, _ := json.Marshal(anthropic.BuildRequest(conv))
	if strings.Contains(string(plain), "cache_control") {
		t.Fatalf("cache markers without PromptCache: %s", plain)
	}
}

func TestAnthropicStreamErrors(t *testing.T) {
	// Truncated stream (no message_stop) is a retryable error.
	cut := anthropicSSE[:strings.Index(anthropicSSE, "event: message_delta")]
	srv := streamServer(t, cut, nil)
	_, err := anthropic.New("a", srv.URL, "k", nil).Stream(context.Background(), conv, func(llm.Delta) {})
	if !llm.IsRetryable(err) {
		t.Fatalf("truncated stream: %v", err)
	}
	// In-stream error event.
	srv = streamServer(t, "event: error\ndata: {\"type\":\"error\",\"error\":{\"type\":\"overloaded_error\",\"message\":\"busy\"}}\n\n", nil)
	_, err = anthropic.New("a", srv.URL, "k", nil).Stream(context.Background(), conv, func(llm.Delta) {})
	if !llm.IsRetryable(err) || !strings.Contains(err.Error(), "busy") {
		t.Fatalf("error event: %v", err)
	}
	// Out-of-range block index is rejected, not a panic.
	srv = streamServer(t, "event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":5,\"delta\":{\"type\":\"text_delta\",\"text\":\"x\"}}\n\n", nil)
	if _, err = anthropic.New("a", srv.URL, "k", nil).Stream(context.Background(), conv, func(llm.Delta) {}); err == nil {
		t.Fatal("bad index accepted")
	}
}

func TestOpenAIStream(t *testing.T) {
	chunks := []string{
		`{"choices":[{"delta":{"role":"assistant","content":"Hi"}}]}`,
		`{"choices":[{"delta":{"content":" there"}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"ba","arguments":"{\"com"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"sh","arguments":"mand\":\"pwd\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":100,"completion_tokens":9,"prompt_tokens_details":{"cached_tokens":64}}}`,
		`[DONE]`,
	}
	var sse strings.Builder
	for _, c := range chunks {
		fmt.Fprintf(&sse, "data: %s\n\n", c)
	}
	var got map[string]any
	srv := streamServer(t, sse.String(), &got)
	text, fn := collect()
	r, err := openai.New("o", srv.URL, openai.StaticToken("k"), nil, nil).Stream(context.Background(), conv, fn)
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Hi there" || got["stream"] != true {
		t.Fatalf("text %q, stream %v", text, got["stream"])
	}
	tu := r.Message.ToolUses()
	if len(tu) != 1 || tu[0].ToolName != "bash" || string(tu[0].ToolInput) != `{"command":"pwd"}` || r.StopReason != llm.StopToolUse {
		t.Fatalf("%+v", r)
	}
	if r.Usage.InputTokens != 100 || r.Usage.CacheReadTokens != 64 {
		t.Fatalf("usage %+v", r.Usage)
	}

	srv = streamServer(t, `data: {"choices":[{"delta":{"tool_calls":[{"index":7,"function":{"name":"x"}}]}}]}`+"\n\n", nil)
	if _, err := openai.New("o", srv.URL, nil, nil, nil).Stream(context.Background(), conv, fn); err == nil {
		t.Fatal("sparse tool call index accepted")
	}
}

func TestOllamaStream(t *testing.T) {
	nd := `{"message":{"role":"assistant","content":"Wor"},"done":false}
{"message":{"role":"assistant","content":"ks","tool_calls":[{"function":{"name":"bash","arguments":{"command":"id"}}}]},"done":false}
{"message":{"role":"assistant","content":""},"done":true,"done_reason":"stop","prompt_eval_count":12,"eval_count":3}
`
	var got map[string]any
	srv := streamServer(t, nd, &got)
	text, fn := collect()
	r, err := ollama.New("l", srv.URL, nil).Stream(context.Background(), conv, fn)
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Works" || got["stream"] != true || r.Message.ToolUses()[0].ToolName != "bash" || r.Usage.InputTokens != 12 {
		t.Fatalf("%q %+v", text, r)
	}
}

// flaky fails the first stream mid-way, then succeeds.
type flaky struct{ calls atomic.Int32 }

func (f *flaky) Name() string { return "flaky" }
func (f *flaky) Complete(context.Context, llm.Request) (*llm.Response, error) {
	return nil, errors.New("unused")
}
func (f *flaky) Stream(_ context.Context, _ llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	if f.calls.Add(1) == 1 {
		fn(llm.Delta{Text: "partial"})
		return nil, &llm.APIError{Provider: "flaky", Message: "reset", Retryable: true}
	}
	fn(llm.Delta{Text: "full answer"})
	return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, "full answer"), StopReason: llm.StopEndTurn}, nil
}

func TestRetryingStreamResets(t *testing.T) {
	p := llm.WithRetry(&flaky{}, llm.RetryPolicy{MaxAttempts: 3, BaseDelay: time.Millisecond, MaxDelay: time.Millisecond})
	text, fn := collect()
	r, err := llm.StreamOrComplete(context.Background(), p, conv, fn)
	if err != nil || r.Message.Text() != "full answer" {
		t.Fatalf("%v %+v", err, r)
	}
	if text.String() != "partial<RESET>full answer" {
		t.Fatalf("deltas %q", text)
	}
}

func TestBedrockCachePoints(t *testing.T) {
	var got map[string]any
	srv := serve(t, func(b map[string]any, _ *http.Request) { got = b },
		`{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":5,"outputTokens":2,"cacheReadInputTokens":100,"cacheWriteInputTokens":7}}`)
	p, err := bedrock.New("b", bedrock.Options{Region: "us-east-1", Endpoint: srv.URL, BearerToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	req := conv
	req.PromptCache = true
	r, err := p.Complete(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	if r.Usage.InputTokens != 112 || r.Usage.CacheReadTokens != 100 || r.Usage.CacheWriteTokens != 7 {
		t.Fatalf("usage %+v", r.Usage)
	}
	raw, _ := json.Marshal(got)
	if n := strings.Count(string(raw), `"cachePoint":{"type":"default"}`); n != 3 {
		t.Fatalf("want 3 cache points (system, tools, messages), got %d: %s", n, raw)
	}
	if _, err := p.Complete(context.Background(), conv); err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(got)
	if strings.Contains(string(raw), "cachePoint") {
		t.Fatal("cache points sent without PromptCache")
	}
}
