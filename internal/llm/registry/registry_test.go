package registry

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
)

func TestPromptCacheOptIn(t *testing.T) {
	t.Setenv("TEST_ANTHROPIC_KEY", "k")
	t.Setenv("TEST_BEDROCK_KEY", "k")
	off := false
	on := true
	cfg := &config.Config{
		Providers: []config.ProviderConfig{
			{Name: "a", Type: "anthropic", APIKeyEnv: "TEST_ANTHROPIC_KEY"},
			{Name: "b", Type: "bedrock", Region: "us-east-1", APIKeyEnv: "TEST_BEDROCK_KEY"},
			{Name: "o", Type: "openai", BaseURL: "http://127.0.0.1:1/v1"},
		},
		Models: []config.ModelConfig{
			{Alias: "claude", Provider: "a", Model: "m"},
			{Alias: "claude-cache", Provider: "a", Model: "m", PromptCache: &on},
			{Alias: "claude-nocache", Provider: "a", Model: "m", PromptCache: &off},
			{Alias: "bedrock", Provider: "b", Model: "m"},
			{Alias: "bedrock-cache", Provider: "b", Model: "m", PromptCache: &on},
			{Alias: "gpt", Provider: "o", Model: "m"},
		},
	}
	r, err := Build(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Off unless the model turns it on.
	want := map[string]bool{"claude": false, "claude-cache": true, "claude-nocache": false, "bedrock": false, "bedrock-cache": true, "gpt": false}
	for alias, w := range want {
		if m, _ := r.Model(alias); m.Cache != w {
			t.Errorf("%s: cache = %v, want %v", alias, m.Cache, w)
		}
	}
}

func TestLocalPresetsAndDiscovery(t *testing.T) {
	var gotStreamOpts bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/models":
			// Junk ids are dropped; the rest come back sorted and unique.
			io.WriteString(w, `{"data":[{"id":"zeta"},{"id":""},{"id":"alpha"},{"id":"zeta"},{"id":"bad\u0007id"},{"id":"`+strings.Repeat("x", 300)+`"}]}`)
		case "/v1/chat/completions":
			b, _ := io.ReadAll(r.Body)
			gotStreamOpts = strings.Contains(string(b), "stream_options")
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}
	}))
	defer srv.Close()
	off := false
	cfg := &config.Config{
		Providers: []config.ProviderConfig{
			{Name: "vl", Type: "vllm", BaseURL: srv.URL + "/v1", StreamUsage: &off},
			{Name: "ol", Type: "ollama"},
			{Name: "lc", Type: "langchain", BaseURL: "http://127.0.0.1:1"},
		},
		Models: []config.ModelConfig{
			{Alias: "q", Provider: "vl", Model: "zeta"},
			{Alias: "l", Provider: "ol", Model: "llama3.1"},
			{Alias: "c", Provider: "lc", Model: "x"},
		},
	}
	r, err := Build(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	ps := r.Providers()
	if len(ps) != 3 || ps[0].Type != "vllm" || !ps[0].CanList || ps[0].Models[0] != "zeta" {
		t.Fatalf("providers: %+v", ps)
	}
	if ps[1].URL != "http://127.0.0.1:11434" || !ps[1].CanList || ps[1].Insecure {
		t.Fatalf("ollama default: %+v", ps[1])
	}
	if ps[2].CanList {
		t.Fatal("langchain can't list")
	}
	ids, err := r.ListModels(context.Background(), "vl")
	if err != nil || strings.Join(ids, ",") != "alpha,zeta" {
		t.Fatalf("ids %q %v", ids, err)
	}
	if _, err := r.ListModels(context.Background(), "lc"); !errors.Is(err, ErrNoListing) {
		t.Fatalf("langchain: %v", err)
	}
	// stream_usage: false leaves out stream_options.
	m, _ := r.Model("q")
	if _, err := m.Provider.(llm.Streamer).Stream(context.Background(), llm.Request{Model: "zeta"}, func(llm.Delta) {}); err != nil {
		t.Fatal(err)
	}
	if gotStreamOpts {
		t.Fatal("stream_options sent with stream_usage: false")
	}
}
