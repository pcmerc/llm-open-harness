package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// server answers /chat/completions with body and records the request.
func server(t *testing.T, contentType, body string, got *map[string]any) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" {
			io.WriteString(w, `{"data":[{"id":"qwen3"},{"id":"llama3.1"}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if got != nil {
			_ = json.Unmarshal(b, got)
		}
		w.Header().Set("Content-Type", contentType)
		io.WriteString(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func blocks(m llm.Message) (thought, text string) {
	for _, b := range m.Content {
		switch b.Type {
		case llm.BlockThought:
			thought += b.Text
		case llm.BlockText:
			text += b.Text
		}
	}
	return
}

func TestCompleteReasoning(t *testing.T) {
	cases := map[string]struct{ body, thought, text string }{
		"reasoning_content": {`{"choices":[{"message":{"role":"assistant","content":"4","reasoning_content":"2+2"},"finish_reason":"stop"}]}`, "2+2", "4"},
		"reasoning":         {`{"choices":[{"message":{"role":"assistant","content":"4","reasoning":"add"},"finish_reason":"stop"}]}`, "add", "4"},
		"think tag":         {`{"choices":[{"message":{"role":"assistant","content":"<think>hmm</think>\n\n4"},"finish_reason":"stop"}]}`, "hmm", "4"},
		"plain":             {`{"choices":[{"message":{"role":"assistant","content":"4"},"finish_reason":"stop"}]}`, "", "4"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := server(t, "application/json", c.body, nil)
			resp, err := New("p", srv.URL+"/v1", nil, srv.Client(), nil).Complete(context.Background(), llm.Request{Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			thought, text := blocks(resp.Message)
			if thought != c.thought || text != c.text {
				t.Fatalf("thought %q text %q", thought, text)
			}
			if c.thought != "" && resp.Message.Content[0].Type != llm.BlockThought {
				t.Fatal("thought must come first")
			}
		})
	}
}

func sse(chunks ...string) string {
	var b strings.Builder
	for _, c := range chunks {
		b.WriteString("data: " + c + "\n\n")
	}
	return b.String() + "data: [DONE]\n\n"
}

func TestStreamReasoning(t *testing.T) {
	body := sse(
		`{"choices":[{"delta":{"reasoning_content":"step one, "}}]}`,
		`{"choices":[{"delta":{"reasoning_content":"step two"}}]}`,
		`{"choices":[{"delta":{"content":"The answer"}}]}`,
		`{"choices":[{"delta":{"content":" is 4."},"finish_reason":"stop"}]}`,
		`{"choices":[],"usage":{"prompt_tokens":3,"completion_tokens":5}}`,
	)
	var req map[string]any
	srv := server(t, "text/event-stream", body, &req)
	var deltaThought, deltaText string
	resp, err := New("p", srv.URL+"/v1", nil, srv.Client(), nil).Stream(context.Background(), llm.Request{Model: "m"}, func(d llm.Delta) {
		deltaThought += d.Reasoning
		deltaText += d.Text
	})
	if err != nil {
		t.Fatal(err)
	}
	thought, text := blocks(resp.Message)
	if thought != "step one, step two" || text != "The answer is 4." {
		t.Fatalf("thought %q text %q", thought, text)
	}
	if deltaThought != "step one, step two" || deltaText != "The answer is 4." {
		t.Fatalf("deltas: %q %q", deltaThought, deltaText)
	}
	if resp.Usage.InputTokens != 3 || resp.Usage.OutputTokens != 5 {
		t.Fatalf("usage %+v", resp.Usage)
	}
	if so, _ := req["stream_options"].(map[string]any); so["include_usage"] != true {
		t.Fatalf("stream_options: %v", req["stream_options"])
	}
}

func TestStreamThinkTag(t *testing.T) {
	// The tag split across chunks, as servers send it.
	body := sse(
		`{"choices":[{"delta":{"content":"<thi"}}]}`,
		`{"choices":[{"delta":{"content":"nk>plan</th"}}]}`,
		`{"choices":[{"delta":{"content":"ink>\n\nDone"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	)
	srv := server(t, "text/event-stream", body, nil)
	var deltaText string
	resp, err := New("p", srv.URL+"/v1", nil, srv.Client(), nil).Stream(context.Background(), llm.Request{Model: "m"}, func(d llm.Delta) { deltaText += d.Text })
	if err != nil {
		t.Fatal(err)
	}
	thought, text := blocks(resp.Message)
	if thought != "plan" || text != "Done" || deltaText != "Done" {
		t.Fatalf("thought %q text %q delta %q", thought, text, deltaText)
	}
}

func TestNoStreamUsage(t *testing.T) {
	var req map[string]any
	srv := server(t, "text/event-stream", sse(`{"choices":[{"delta":{"content":"hi"},"finish_reason":"stop"}]}`), &req)
	p := New("p", srv.URL+"/v1", nil, srv.Client(), nil)
	p.NoStreamUsage = true
	if _, err := p.Stream(context.Background(), llm.Request{Model: "m"}, func(llm.Delta) {}); err != nil {
		t.Fatal(err)
	}
	if _, ok := req["stream_options"]; ok {
		t.Fatalf("stream_options sent: %v", req)
	}
}

func TestStreamReasoningCap(t *testing.T) {
	big, _ := json.Marshal(strings.Repeat("x", 4*llm.MaxThoughtBytes+1))
	srv := server(t, "text/event-stream", sse(`{"choices":[{"delta":{"reasoning_content":`+string(big)+`}}]}`), nil)
	_, err := New("p", srv.URL+"/v1", nil, srv.Client(), nil).Stream(context.Background(), llm.Request{Model: "m"}, func(llm.Delta) {})
	if err == nil || !strings.Contains(err.Error(), "reasoning too long") {
		t.Fatalf("err = %v", err)
	}
}

// Reasoning is display-only: it is never sent back to a model.
func TestThoughtNotReplayed(t *testing.T) {
	r := buildRequest(llm.Request{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "q"}}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ThoughtBlock("SECRET-REASONING"), {Type: llm.BlockText, Text: "a"}}},
	}})
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "SECRET-REASONING") || strings.Contains(string(b), "reasoning") {
		t.Fatalf("reasoning sent: %s", b)
	}
}

func TestListModels(t *testing.T) {
	srv := server(t, "", "", nil)
	ids, err := New("p", srv.URL+"/v1", nil, srv.Client(), nil).ListModels(context.Background())
	if err != nil || strings.Join(ids, ",") != "qwen3,llama3.1" {
		t.Fatalf("%v %v", ids, err)
	}
}
