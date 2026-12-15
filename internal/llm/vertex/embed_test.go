package vertex

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/oauth2"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

type fakeDoer struct {
	urls   []string
	bodies []map[string]any
}

func (f *fakeDoer) Do(r *http.Request) (*http.Response, error) {
	f.urls = append(f.urls, r.URL.String())
	var b map[string]any
	json.NewDecoder(r.Body).Decode(&b)
	f.bodies = append(f.bodies, b)
	n := len(b["instances"].([]any))
	preds := make([]string, n)
	for i := range preds {
		preds[i] = `{"embeddings":{"values":[1,0],"statistics":{"token_count":2}}}`
	}
	body := `{"predictions":[` + strings.Join(preds, ",") + `]}`
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}, nil
}

func TestEmbed(t *testing.T) {
	d := &fakeDoer{}
	e := &Embedder{name: "v", project: "p", location: "us-central1", client: d,
		ts: oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "tok"})}
	r, err := e.Embed(context.Background(), llm.EmbedRequest{Model: "text-embedding-005", Texts: []string{"a", "b"}, Kind: llm.EmbedQuery, Dimensions: 256})
	if err != nil || len(r.Vectors) != 2 || r.InputTokens != 4 || len(d.urls) != 1 {
		t.Fatalf("%+v %v %v", r, err, d.urls)
	}
	if d.urls[0] != "https://us-central1-aiplatform.googleapis.com/v1/projects/p/locations/us-central1/publishers/google/models/text-embedding-005:predict" {
		t.Fatal(d.urls[0])
	}
	inst := d.bodies[0]["instances"].([]any)[0].(map[string]any)
	if inst["task_type"] != "RETRIEVAL_QUERY" || d.bodies[0]["parameters"].(map[string]any)["outputDimensionality"].(float64) != 256 {
		t.Fatalf("%v", d.bodies[0])
	}
	// gemini-embedding takes one text per request.
	d2 := &fakeDoer{}
	e.client = d2
	if r, err = e.Embed(context.Background(), llm.EmbedRequest{Model: "gemini-embedding-001", Texts: []string{"a", "b", "c"}}); err != nil || len(r.Vectors) != 3 || len(d2.urls) != 3 {
		t.Fatalf("%+v %v %d", r, err, len(d2.urls))
	}
}
