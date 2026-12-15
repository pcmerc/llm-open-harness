package vertex

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/oauth2"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// Embedder calls Vertex AI text embedding models (text-embedding-005,
// text-multilingual-embedding-002, gemini-embedding-001) through :predict.
type Embedder struct {
	name, project, location string
	ts                      oauth2.TokenSource
	client                  llm.HTTPDoer
}

// NewEmbedder uses Application Default Credentials, like the chat backends.
func NewEmbedder(ctx context.Context, name, project, location string, client *http.Client) (*Embedder, error) {
	if project == "" || location == "" {
		return nil, fmt.Errorf("vertex %s: project and location are required", name)
	}
	ts, err := tokenSource(ctx)
	if err != nil {
		return nil, err
	}
	var c llm.HTTPDoer = http.DefaultClient
	if client != nil {
		c = client
	}
	return &Embedder{name: name, project: project, location: location, ts: ts, client: c}, nil
}

// Name returns the provider name.
func (e *Embedder) Name() string { return e.name }

type predictInstance struct {
	Content  string `json:"content"`
	TaskType string `json:"task_type"`
}

type predictResponse struct {
	Predictions []struct {
		Embeddings struct {
			Values     []float32 `json:"values"`
			Statistics struct {
				TokenCount float64 `json:"token_count"`
			} `json:"statistics"`
		} `json:"embeddings"`
	} `json:"predictions"`
}

// Embed asks for one vector per text. gemini-embedding models take one text
// per request; the others up to 250.
func (e *Embedder) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	tok, err := e.ts.Token()
	if err != nil {
		return nil, fmt.Errorf("%s: auth: %w", e.name, err)
	}
	model := strings.TrimPrefix(req.Model, "google/")
	endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/google/models/%s:predict",
		host(e.location), url.PathEscape(e.project), url.PathEscape(e.location), url.PathEscape(model))
	headers := map[string]string{"Authorization": "Bearer " + tok.AccessToken}
	task := "RETRIEVAL_DOCUMENT"
	if req.Kind == llm.EmbedQuery {
		task = "RETRIEVAL_QUERY"
	}
	per := 250
	if strings.HasPrefix(model, "gemini-embedding") {
		per = 1
	}
	out := &llm.EmbedResponse{}
	for start := 0; start < len(req.Texts); start += per {
		end := min(start+per, len(req.Texts))
		inst := make([]predictInstance, 0, end-start)
		for _, t := range req.Texts[start:end] {
			inst = append(inst, predictInstance{Content: t, TaskType: task})
		}
		body := map[string]any{"instances": inst}
		params := map[string]any{"autoTruncate": true}
		if req.Dimensions > 0 {
			params["outputDimensionality"] = req.Dimensions
		}
		body["parameters"] = params
		var resp predictResponse
		if err := llm.DoJSON(ctx, e.client, e.name, endpoint, headers, body, &resp); err != nil {
			return nil, err
		}
		for _, p := range resp.Predictions {
			out.Vectors = append(out.Vectors, p.Embeddings.Values)
			out.InputTokens += int(p.Embeddings.Statistics.TokenCount)
		}
	}
	if err := llm.CheckVectors(e.name, len(req.Texts), out.Vectors); err != nil {
		return nil, err
	}
	return out, nil
}
