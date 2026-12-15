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

func TestEmbed(t *testing.T) {
	var got map[string]any
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/embeddings" {
			http.NotFound(w, r)
			return
		}
		auth = r.Header.Get("Authorization")
		json.NewDecoder(r.Body).Decode(&got)
		// Out of order on purpose: index decides the position.
		io.WriteString(w, `{"data":[{"index":1,"embedding":[0,1]},{"index":0,"embedding":[1,0]}],"usage":{"prompt_tokens":7}}`)
	}))
	defer srv.Close()
	p := New("o", srv.URL+"/v1", StaticToken("k"), nil, nil)
	resp, err := p.Embed(context.Background(), llm.EmbedRequest{Model: "m", Texts: []string{"a", "b"}, Dimensions: 2})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Vectors[0][0] != 1 || resp.Vectors[1][1] != 1 || resp.InputTokens != 7 || auth != "Bearer k" {
		t.Fatalf("%+v %q", resp, auth)
	}
	if got["model"] != "m" || got["dimensions"].(float64) != 2 || got["encoding_format"] != "float" {
		t.Fatalf("request %v", got)
	}
}

func TestEmbedRejectsBadAnswers(t *testing.T) {
	for _, body := range []string{
		`{"data":[{"index":0,"embedding":[1]}]}`,                               // one vector for two texts
		`{"data":[{"index":0,"embedding":[1]},{"index":0,"embedding":[1]}]}`,   // duplicate index
		`{"data":[{"index":0,"embedding":[1]},{"index":5,"embedding":[1]}]}`,   // out of range
		`{"data":[{"index":0,"embedding":[1]},{"index":1,"embedding":[1,2]}]}`, // lengths differ
		`{"data":[{"index":0,"embedding":[]},{"index":1,"embedding":[]}]}`,     // empty
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }))
		p := New("o", srv.URL, nil, nil, nil)
		if _, err := p.Embed(context.Background(), llm.EmbedRequest{Model: "m", Texts: []string{"a", "b"}}); err == nil {
			t.Errorf("accepted %s", body)
		}
		srv.Close()
	}
	if err := llm.CheckVectors("x", 1, [][]float32{{float32(nan())}}); err == nil || !strings.Contains(err.Error(), "finite") {
		t.Fatal("NaN accepted")
	}
}

func nan() float64 { var z float64; return z / z }
