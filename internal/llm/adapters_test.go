package llm_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/anthropic"
	"github.com/pcmerc/llm-open-harness/internal/llm/ollama"
	"github.com/pcmerc/llm-open-harness/internal/llm/openai"
)

var conv = llm.Request{
	Model: "m", System: "sys", MaxTokens: 100,
	Tools: []llm.ToolSpec{{Name: "bash", Description: "d", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	Messages: []llm.Message{
		llm.TextMessage(llm.RoleUser, "hi"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: "t1", ToolName: "bash", ToolInput: json.RawMessage(`{"command":"ls"}`)}}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockToolResult, ToolUseID: "t1", ToolOutput: "file.txt"}}},
	},
}

func serve(t *testing.T, check func(body map[string]any, r *http.Request), resp string) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m map[string]any
		if err := json.Unmarshal(b, &m); err != nil {
			t.Errorf("bad json: %v", err)
		}
		check(m, r)
		w.Write([]byte(resp))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestAnthropic(t *testing.T) {
	srv := serve(t, func(b map[string]any, r *http.Request) {
		if r.Header.Get("x-api-key") != "k" || r.URL.Path != "/v1/messages" {
			t.Error("bad auth/path")
		}
		if len(b["messages"].([]any)) != 3 || b["system"] != "sys" {
			t.Errorf("bad body %v", b)
		}
	}, `{"content":[{"type":"text","text":"ok"},{"type":"tool_use","id":"t2","name":"bash","input":{"command":"pwd"}}],"stop_reason":"tool_use","usage":{"input_tokens":5,"output_tokens":3}}`)
	r, err := anthropic.New("a", srv.URL, "k", nil).Complete(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	if r.StopReason != llm.StopToolUse || r.Message.ToolUses()[0].ToolName != "bash" || r.Usage.InputTokens != 5 {
		t.Fatalf("%+v", r)
	}
}

func TestOpenAI(t *testing.T) {
	srv := serve(t, func(b map[string]any, r *http.Request) {
		msgs := b["messages"].([]any)
		// system, user, assistant(tool_calls), tool
		if len(msgs) != 4 || msgs[3].(map[string]any)["role"] != "tool" || msgs[3].(map[string]any)["tool_call_id"] != "t1" {
			t.Errorf("bad messages %v", msgs)
		}
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Error("bad auth")
		}
	}, `{"choices":[{"message":{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"pwd\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":7,"completion_tokens":2}}`)
	r, err := openai.New("o", srv.URL, openai.StaticToken("k"), nil, nil).Complete(context.Background(), conv)
	if err != nil {
		t.Fatal(err)
	}
	u := r.Message.ToolUses()
	if r.StopReason != llm.StopToolUse || len(u) != 1 || string(u[0].ToolInput) != `{"command":"pwd"}` {
		t.Fatalf("%+v", r)
	}
}

func TestOllama(t *testing.T) {
	srv := serve(t, func(b map[string]any, r *http.Request) {
		msgs := b["messages"].([]any)
		if msgs[len(msgs)-1].(map[string]any)["tool_name"] != "bash" || b["stream"] != false {
			t.Errorf("bad body %v", b)
		}
	}, `{"message":{"role":"assistant","content":"done"},"done_reason":"stop","prompt_eval_count":3,"eval_count":1}`)
	r, err := ollama.New("l", srv.URL, nil).Complete(context.Background(), conv)
	if err != nil || r.Message.Text() != "done" || r.StopReason != llm.StopEndTurn {
		t.Fatalf("%+v %v", r, err)
	}
}

func TestRetryOn429(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		if n < 3 {
			w.WriteHeader(429)
			w.Write([]byte(`{"error":"slow down"}`))
			return
		}
		w.Write([]byte(`{"message":{"role":"assistant","content":"ok"}}`))
	}))
	defer srv.Close()
	p := llm.WithRetry(ollama.New("l", srv.URL, nil), llm.RetryPolicy{MaxAttempts: 4, BaseDelay: 1, MaxDelay: 10})
	r, err := p.Complete(context.Background(), conv)
	if err != nil || n != 3 || r.Message.Text() != "ok" {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestNoRetryOn400AndNoKeyLeak(t *testing.T) {
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		w.WriteHeader(400)
		w.Write([]byte(`{"error":"bad"}`))
	}))
	defer srv.Close()
	_, err := llm.WithRetry(anthropic.New("a", srv.URL, "sk-secret-key", nil), llm.DefaultRetry).Complete(context.Background(), conv)
	if err == nil || n != 1 || strings.Contains(err.Error(), "sk-secret") {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

// TestEffortWireFormat checks each adapter puts the effort where its API
// reads it, and sends nothing when no effort is set.
func TestEffortWireFormat(t *testing.T) {
	cases := []struct {
		name string
		get  func(b map[string]any) any
		resp string
		run  func(url string, req llm.Request) error
	}{
		{"anthropic", func(b map[string]any) any {
			oc, _ := b["output_config"].(map[string]any)
			return oc["effort"]
		}, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`,
			func(url string, req llm.Request) error {
				_, err := anthropic.New("a", url, "k", nil).Complete(context.Background(), req)
				return err
			}},
		{"openai", func(b map[string]any) any { return b["reasoning_effort"] },
			`{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`,
			func(url string, req llm.Request) error {
				_, err := openai.New("o", url, openai.StaticToken("k"), nil, nil).Complete(context.Background(), req)
				return err
			}},
		{"ollama", func(b map[string]any) any { return b["think"] },
			`{"message":{"role":"assistant","content":"ok"},"done_reason":"stop"}`,
			func(url string, req llm.Request) error {
				_, err := ollama.New("l", url, nil).Complete(context.Background(), req)
				return err
			}},
	}
	for _, c := range cases {
		for _, effort := range []string{"high", ""} {
			var got any
			srv := serve(t, func(b map[string]any, _ *http.Request) { got = c.get(b) }, c.resp)
			req := conv
			req.Effort = effort
			if err := c.run(srv.URL, req); err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			if effort == "" && got != nil {
				t.Errorf("%s: sent effort %v when none was set", c.name, got)
			}
			if effort != "" && got != effort {
				t.Errorf("%s: effort on the wire %v, want %s", c.name, got, effort)
			}
		}
	}
}
