package llm_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/anthropic"
	"github.com/pcmerc/llm-open-harness/internal/llm/bedrock"
)

// sameJSON compares two JSON documents by value.
func sameJSON(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ax, _ := json.Marshal(x)
	by, _ := json.Marshal(y)
	return string(ax) == string(by)
}

const thinkingBlock = `{"type":"thinking","thinking":"","signature":"c2lnLTE=","future_field":{"k":1}}`
const redactedBlock = `{"type":"redacted_thinking","data":"ZW5jcnlwdGVk"}`

// TestAnthropicThinkingRoundTrip checks thinking and redacted_thinking come
// back as reasoning blocks and are replayed unchanged, in order, in the
// assistant turn, and never sent to other formats or in user turns.
func TestAnthropicThinkingRoundTrip(t *testing.T) {
	var mu sync.Mutex
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(b, &m)
		mu.Lock()
		bodies = append(bodies, m)
		mu.Unlock()
		_, _ = io.WriteString(w, `{"content":[`+thinkingBlock+`,`+redactedBlock+`,{"type":"text","text":"ok"},{"type":"tool_use","id":"t9","name":"bash","input":{}}],"stop_reason":"tool_use","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	p := anthropic.New("a", srv.URL, "k", nil)
	r, err := p.Complete(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Message.Content
	if len(c) != 4 || c[0].Type != llm.BlockReasoning || c[1].Type != llm.BlockReasoning || c[0].ReasoningFormat != llm.ReasoningAnthropic {
		t.Fatalf("content: %+v", c)
	}
	if !sameJSON(t, c[0].ReasoningRaw, []byte(thinkingBlock)) || !sameJSON(t, c[1].ReasoningRaw, []byte(redactedBlock)) {
		t.Fatalf("raw changed: %s %s", c[0].ReasoningRaw, c[1].ReasoningRaw)
	}
	if r.Message.Text() != "ok" || len(r.Message.ToolUses()) != 1 {
		t.Fatalf("text/tool use lost: %+v", r.Message)
	}

	// Replay: the assistant turn goes back with its blocks unchanged.
	next := conv
	next.PromptCache = true
	next.Messages = append(append([]llm.Message{}, conv.Messages...), r.Message,
		llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: "t9", ToolOutput: "x"},
			{Type: llm.BlockReasoning, ReasoningFormat: llm.ReasoningAnthropic, ReasoningRaw: json.RawMessage(thinkingBlock)}}},
		llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockReasoning, ReasoningFormat: "other", ReasoningRaw: json.RawMessage(`{"type":"x"}`)}, {Type: llm.BlockText, Text: "hm"}}},
		llm.TextMessage(llm.RoleUser, "go on"))
	if _, err := p.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	msgs := bodies[1]["messages"].([]any)
	asst := msgs[3].(map[string]any)["content"].([]any)
	if len(asst) != 4 {
		t.Fatalf("assistant blocks: %v", asst)
	}
	for i, want := range []string{thinkingBlock, redactedBlock} {
		got, _ := json.Marshal(asst[i])
		if !sameJSON(t, got, []byte(want)) {
			t.Errorf("replayed block %d: %s", i, got)
		}
	}
	for _, i := range []int{4, 5} {
		for _, b := range msgs[i].(map[string]any)["content"].([]any) {
			if ty := b.(map[string]any)["type"]; ty == "thinking" || ty == "x" {
				t.Errorf("message %d carries a block it must not: %v", i, b)
			}
		}
	}
}

func TestAnthropicCacheBreakpointSkipsThinking(t *testing.T) {
	req := llm.Request{Model: "m", PromptCache: true, Messages: []llm.Message{
		llm.TextMessage(llm.RoleUser, "hi"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "a"},
			{Type: llm.BlockReasoning, ReasoningFormat: llm.ReasoningAnthropic, ReasoningRaw: json.RawMessage(thinkingBlock)}}},
	}}
	raw, _ := json.Marshal(anthropic.BuildRequest(req))
	var body struct {
		Messages []struct {
			Content []map[string]any `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal(raw, &body)
	last := body.Messages[1].Content
	if last[0]["cache_control"] == nil || last[1]["cache_control"] != nil {
		t.Fatalf("breakpoint placement: %v", last)
	}
}

const thinkingSSE = `event: message_start
data: {"type":"message_start","message":{"usage":{"input_tokens":3,"output_tokens":0}}}

event: content_block_start
data: {"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me "}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"check."}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"c2ln"}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"LTI="}}

event: content_block_stop
data: {"type":"content_block_stop","index":0}

event: content_block_start
data: {"type":"content_block_start","index":1,"content_block":{"type":"redacted_thinking","data":"ZW5j"}}

event: content_block_stop
data: {"type":"content_block_stop","index":1}

event: content_block_start
data: {"type":"content_block_start","index":2,"content_block":{"type":"text","text":""}}

event: content_block_delta
data: {"type":"content_block_delta","index":2,"delta":{"type":"text_delta","text":"Done"}}

event: content_block_stop
data: {"type":"content_block_stop","index":2}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":9}}

event: message_stop
data: {"type":"message_stop"}

`

func TestAnthropicStreamThinking(t *testing.T) {
	srv := streamServer(t, thinkingSSE, nil)
	text, fn := collect()
	r, err := anthropic.New("a", srv.URL, "k", nil).Stream(context.Background(), conv, fn)
	if err != nil {
		t.Fatal(err)
	}
	if text.String() != "Done" {
		t.Fatalf("thinking leaked into the text stream: %q", text.String())
	}
	c := r.Message.Content
	if len(c) != 3 || c[0].Type != llm.BlockReasoning || c[1].Type != llm.BlockReasoning || c[2].Text != "Done" {
		t.Fatalf("content: %+v", c)
	}
	if !sameJSON(t, c[0].ReasoningRaw, []byte(`{"type":"thinking","thinking":"Let me check.","signature":"c2lnLTI="}`)) {
		t.Fatalf("assembled thinking: %s", c[0].ReasoningRaw)
	}
	if !sameJSON(t, c[1].ReasoningRaw, []byte(`{"type":"redacted_thinking","data":"ZW5j"}`)) {
		t.Fatalf("redacted: %s", c[1].ReasoningRaw)
	}
}

// TestAnthropicThinkingRecovery: a rejected replayed block is retried once
// without reasoning; other 400s and requests without reasoning are not.
func TestAnthropicThinkingRecovery(t *testing.T) {
	withThinking := conv
	withThinking.Messages = append(append([]llm.Message{}, conv.Messages...),
		llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockReasoning, ReasoningFormat: llm.ReasoningAnthropic, ReasoningRaw: json.RawMessage(thinkingBlock)}, {Type: llm.BlockText, Text: "a"}}},
		llm.TextMessage(llm.RoleUser, "b"))
	rejected := `{"type":"error","error":{"type":"invalid_request_error","message":"messages.3.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block. The block is bound to a different conversation."}}`
	cases := []struct {
		name      string
		req       llm.Request
		firstErr  string
		wantCalls int
		wantOK    bool
	}{
		{"rejected thinking", withThinking, rejected, 2, true},
		{"other 400", withThinking, `{"type":"error","error":{"type":"invalid_request_error","message":"max_tokens too large"}}`, 1, false},
		{"no reasoning to strip", conv, rejected, 1, false},
	}
	for _, c := range cases {
		var calls int
		var lastHadThinking bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			calls++
			lastHadThinking = strings.Contains(string(b), `"thinking"`)
			if calls == 1 {
				w.WriteHeader(400)
				_, _ = io.WriteString(w, c.firstErr)
				return
			}
			_, _ = io.WriteString(w, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
		}))
		_, err := anthropic.New("a", srv.URL, "k", nil).Complete(context.Background(), c.req)
		srv.Close()
		if calls != c.wantCalls || (err == nil) != c.wantOK {
			t.Errorf("%s: calls=%d err=%v", c.name, calls, err)
		}
		if c.wantOK && lastHadThinking {
			t.Errorf("%s: retry still carried thinking", c.name)
		}
	}
}

const bedrockSigned = `{"reasoningText":{"text":"","signature":"c2lnLWI="}}`
const bedrockRedacted = `{"redactedContent":"ZW5jLWI="}`

// TestBedrockReasoningRoundTrip: Claude's signed and redacted reasoning on
// Bedrock is kept and replayed unchanged; unsigned reasoning (other model
// families) is not kept; a rejected block is retried once without reasoning.
func TestBedrockReasoningRoundTrip(t *testing.T) {
	var bodies []string
	reject := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(b))
		if reject && strings.Contains(string(b), "reasoningContent") {
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"message":"messages.1.content.0: Invalid `+"`signature`"+` in `+"`thinking`"+` block"}`)
			return
		}
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[`+
			`{"reasoningContent":`+bedrockSigned+`},{"reasoningContent":`+bedrockRedacted+`},`+
			`{"reasoningContent":{"reasoningText":{"text":"unsigned"}}},{"text":"ok"}]}},"stopReason":"end_turn","usage":{"inputTokens":1,"outputTokens":1}}`)
	}))
	t.Cleanup(srv.Close)
	p, err := bedrock.New("b", bedrock.Options{Region: "us-east-1", Endpoint: srv.URL, BearerToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	r, err := p.Complete(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	c := r.Message.Content
	if len(c) != 3 || c[0].ReasoningFormat != llm.ReasoningBedrock || c[2].Text != "ok" {
		t.Fatalf("content: %+v", c)
	}
	if !sameJSON(t, c[0].ReasoningRaw, []byte(bedrockSigned)) || !sameJSON(t, c[1].ReasoningRaw, []byte(bedrockRedacted)) {
		t.Fatalf("raw changed: %s %s", c[0].ReasoningRaw, c[1].ReasoningRaw)
	}

	next := conv
	next.Messages = append(append([]llm.Message{}, conv.Messages...), r.Message,
		llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockReasoning, ReasoningFormat: llm.ReasoningAnthropic, ReasoningRaw: json.RawMessage(thinkingBlock)}, {Type: llm.BlockText, Text: "x"}}},
		llm.TextMessage(llm.RoleUser, "go on"))
	if _, err := p.Complete(context.Background(), next); err != nil {
		t.Fatal(err)
	}
	var body struct {
		Messages []struct {
			Content []map[string]json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	_ = json.Unmarshal([]byte(bodies[1]), &body)
	asst := body.Messages[3].Content
	if len(asst) != 3 || !sameJSON(t, asst[0]["reasoningContent"], []byte(bedrockSigned)) || !sameJSON(t, asst[1]["reasoningContent"], []byte(bedrockRedacted)) {
		t.Fatalf("replayed assistant turn: %s", bodies[1])
	}
	if strings.Contains(bodies[1], `"thinking"`) {
		t.Fatal("Messages API reasoning sent to Bedrock")
	}

	reject = true
	n := len(bodies)
	if _, err := p.Complete(context.Background(), next); err != nil {
		t.Fatalf("recovery: %v", err)
	}
	if len(bodies) != n+2 || strings.Contains(bodies[n+1], "reasoningContent") {
		t.Fatalf("expected one retry without reasoning: %d calls", len(bodies)-n)
	}
}
