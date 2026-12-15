package ollama

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

func TestEmbed(t *testing.T) {
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/embed" {
			http.NotFound(w, r)
			return
		}
		json.NewDecoder(r.Body).Decode(&got)
		io.WriteString(w, `{"embeddings":[[0.5,0.5],[1,0]],"prompt_eval_count":4}`)
	}))
	defer srv.Close()
	resp, err := New("ol", srv.URL, nil).Embed(context.Background(), llm.EmbedRequest{Model: "nomic-embed-text", Texts: []string{"a", "b"}})
	if err != nil {
		t.Fatal(err)
	}
	if len(resp.Vectors) != 2 || resp.Vectors[1][0] != 1 || resp.InputTokens != 4 || got["model"] != "nomic-embed-text" {
		t.Fatalf("%+v %v", resp, got)
	}
	if _, ok := got["dimensions"]; ok {
		t.Fatal("dimensions sent when not set")
	}
}
