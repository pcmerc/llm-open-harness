package bedrock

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

func TestEmbedTitanAndCohere(t *testing.T) {
	var paths []string
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.EscapedPath())
		var b map[string]any
		json.NewDecoder(r.Body).Decode(&b)
		bodies = append(bodies, b)
		switch {
		case strings.Contains(r.URL.Path, "titan"):
			io.WriteString(w, `{"embedding":[1,0,0],"inputTextTokenCount":3}`)
		case strings.Contains(r.URL.Path, "embed-v4"):
			io.WriteString(w, `{"embeddings":{"float":[[1,0],[0,1]]}}`)
		default:
			io.WriteString(w, `{"embeddings":[[1,0],[0,1]]}`)
		}
	}))
	defer srv.Close()
	p, err := New("b", Options{Region: "us-east-1", Endpoint: srv.URL, BearerToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	r, err := p.Embed(ctx, llm.EmbedRequest{Model: "amazon.titan-embed-text-v2:0", Texts: []string{"a", "b"}, Dimensions: 256})
	if err != nil || len(r.Vectors) != 2 || r.InputTokens != 6 {
		t.Fatalf("titan: %+v %v", r, err)
	}
	if bodies[0]["inputText"] != "a" || bodies[0]["dimensions"].(float64) != 256 || bodies[0]["normalize"] != true {
		t.Fatalf("titan body %v", bodies[0])
	}
	if paths[0] != "/model/amazon.titan-embed-text-v2%3A0/invoke" {
		t.Fatalf("path %s", paths[0])
	}
	if r, err = p.Embed(ctx, llm.EmbedRequest{Model: "cohere.embed-english-v3", Texts: []string{"a", "b"}, Kind: llm.EmbedQuery}); err != nil || len(r.Vectors) != 2 {
		t.Fatalf("cohere v3: %+v %v", r, err)
	}
	if bodies[2]["input_type"] != "search_query" {
		t.Fatalf("cohere body %v", bodies[2])
	}
	if r, err = p.Embed(ctx, llm.EmbedRequest{Model: "us.cohere.embed-v4:0", Texts: []string{"a", "b"}}); err != nil || len(r.Vectors) != 2 {
		t.Fatalf("cohere v4: %+v %v", r, err)
	}
	if bodies[3]["input_type"] != "search_document" || bodies[3]["embedding_types"] == nil {
		t.Fatalf("cohere v4 body %v", bodies[3])
	}
}
