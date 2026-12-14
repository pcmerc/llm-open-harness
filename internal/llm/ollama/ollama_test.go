package ollama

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

func server(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			io.WriteString(w, `{"models":[{"name":"qwen3:8b"},{"name":"llama3.1:latest"}]}`)
			return
		}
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

func TestCompleteThinking(t *testing.T) {
	cases := map[string]struct{ body, thought, text string }{
		"thinking field": {`{"message":{"role":"assistant","content":"4","thinking":"2+2"},"done":true}`, "2+2", "4"},
		"think tag":      {`{"message":{"role":"assistant","content":"<think>hmm</think>4"},"done":true}`, "hmm", "4"},
		"plain":          {`{"message":{"role":"assistant","content":"4"},"done":true}`, "", "4"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			srv := server(t, c.body)
			resp, err := New("o", srv.URL, srv.Client()).Complete(context.Background(), llm.Request{Model: "m"})
			if err != nil {
				t.Fatal(err)
			}
			if thought, text := blocks(resp.Message); thought != c.thought || text != c.text {
				t.Fatalf("thought %q text %q", thought, text)
			}
		})
	}
}

func TestStreamThinking(t *testing.T) {
	body := strings.Join([]string{
		`{"message":{"role":"assistant","content":"","thinking":"let me "}}`,
		`{"message":{"role":"assistant","content":"","thinking":"see"}}`,
		`{"message":{"role":"assistant","content":"It is "}}`,
		`{"message":{"role":"assistant","content":"4."},"done":true,"done_reason":"stop","prompt_eval_count":2,"eval_count":3}`,
	}, "\n") + "\n"
	srv := server(t, body)
	var dThought, dText string
	resp, err := New("o", srv.URL, srv.Client()).Stream(context.Background(), llm.Request{Model: "m"}, func(d llm.Delta) {
		dThought += d.Reasoning
		dText += d.Text
	})
	if err != nil {
		t.Fatal(err)
	}
	if thought, text := blocks(resp.Message); thought != "let me see" || text != "It is 4." {
		t.Fatalf("thought %q text %q", thought, text)
	}
	if dThought != "let me see" || dText != "It is 4." {
		t.Fatalf("deltas %q %q", dThought, dText)
	}
	if resp.Usage.InputTokens != 2 || resp.Usage.OutputTokens != 3 {
		t.Fatalf("usage %+v", resp.Usage)
	}
}

func TestThoughtNotReplayed(t *testing.T) {
	r := buildRequest(llm.Request{Model: "m", Messages: []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.ThoughtBlock("SECRET-REASONING"), {Type: llm.BlockText, Text: "a"}}},
	}})
	b, _ := json.Marshal(r)
	if strings.Contains(string(b), "SECRET-REASONING") || strings.Contains(string(b), "thinking") {
		t.Fatalf("reasoning sent: %s", b)
	}
}

func TestListModels(t *testing.T) {
	srv := server(t, "")
	ids, err := New("o", srv.URL, srv.Client()).ListModels(context.Background())
	if err != nil || strings.Join(ids, ",") != "qwen3:8b,llama3.1:latest" {
		t.Fatalf("%v %v", ids, err)
	}
}
