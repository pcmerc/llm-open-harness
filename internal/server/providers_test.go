package server

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
)

func TestAdminProviders(t *testing.T) {
	e := setup(t)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"qwen3"},{"id":"llama3.1"}]}`)
	}))
	defer up.Close()
	down := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(500)
		io.WriteString(w, "internal detail SECRET-UPSTREAM")
	}))
	defer down.Close()
	t.Setenv("TEST_PROVIDER_KEY", "sk-SECRET-KEY")
	reg, err := registry.Build(context.Background(), &config.Config{
		Providers: []config.ProviderConfig{
			{Name: "up", Type: "vllm", BaseURL: up.URL + "/v1", APIKeyEnv: "TEST_PROVIDER_KEY"},
			{Name: "down", Type: "openai", BaseURL: down.URL + "/v1"},
			{Name: "lc", Type: "langchain", BaseURL: "http://127.0.0.1:1"},
		},
		Models: []config.ModelConfig{{Alias: "q", Provider: "up", Model: "qwen3"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	e.server.Models = reg

	var ps []map[string]any
	if c := e.call(t, "alice", "GET", "/v1/admin/providers", nil, nil); c != 403 {
		t.Fatalf("operator: %d", c)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/providers", nil, &ps); c != 200 || len(ps) != 3 || ps[0]["type"] != "vllm" {
		t.Fatalf("list: %d %v", c, ps)
	}
	raw := httpGet(t, e, "/v1/admin/providers")
	if strings.Contains(raw, "SECRET-KEY") || strings.Contains(raw, "TEST_PROVIDER_KEY") {
		t.Fatalf("key leaked: %s", raw)
	}

	var models struct {
		Models []string `json:"models"`
	}
	if c := e.call(t, "alice", "GET", "/v1/admin/providers/up/models", nil, nil); c != 403 {
		t.Fatalf("operator models: %d", c)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/providers/up/models", nil, &models); c != 200 || strings.Join(models.Models, ",") != "llama3.1,qwen3" {
		t.Fatalf("models: %d %v", c, models)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/providers/nope/models", nil, nil); c != 404 {
		t.Fatalf("unknown: %d", c)
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/providers/lc/models", nil, nil); c != 400 {
		t.Fatalf("langchain: %d", c)
	}
	var errBody map[string]any
	if c := e.call(t, "admin", "GET", "/v1/admin/providers/down/models", nil, &errBody); c != 502 {
		t.Fatalf("down: %d", c)
	}
	if b := httpGet(t, e, "/v1/admin/providers/down/models"); strings.Contains(b, "SECRET-UPSTREAM") || !strings.Contains(b, "Internal Server Error") {
		t.Fatalf("upstream body passed through: %s", b)
	}
	evs, _ := e.st.ListAudit(context.Background(), 100)
	n := 0
	for _, a := range evs {
		if a.Action == "provider.list_models" {
			n++
		}
	}
	if n < 2 {
		t.Fatalf("audit entries: %d", n)
	}
}

func httpGet(t *testing.T, e *env, path string) string {
	t.Helper()
	req, _ := http.NewRequest("GET", e.srv.URL+path, nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["admin"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return string(b)
}
