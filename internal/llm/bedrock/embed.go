package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// cohereBatch is the most texts Cohere Embed takes per request on Bedrock.
const cohereBatch = 96

// Embed calls InvokeModel for Amazon Titan or Cohere Embed models.
func (p *Provider) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	url := p.endpoint + "/model/" + uriEncode(req.Model, true) + "/invoke"
	out := &llm.EmbedResponse{}
	if strings.Contains(req.Model, "cohere.embed") {
		for start := 0; start < len(req.Texts); start += cohereBatch {
			end := min(start+cohereBatch, len(req.Texts))
			vs, err := p.cohere(ctx, url, req, req.Texts[start:end])
			if err != nil {
				return nil, err
			}
			out.Vectors = append(out.Vectors, vs...)
		}
	} else {
		for _, t := range req.Texts {
			v, n, err := p.titan(ctx, url, req, t)
			if err != nil {
				return nil, err
			}
			out.Vectors = append(out.Vectors, v)
			out.InputTokens += n
		}
	}
	if err := llm.CheckVectors(p.name, len(req.Texts), out.Vectors); err != nil {
		return nil, err
	}
	return out, nil
}

func (p *Provider) titan(ctx context.Context, url string, req llm.EmbedRequest, text string) ([]float32, int, error) {
	body := map[string]any{"inputText": text}
	if strings.Contains(req.Model, "titan-embed-text-v2") {
		body["normalize"] = true
		if req.Dimensions > 0 {
			body["dimensions"] = req.Dimensions
		}
	}
	var resp struct {
		Embedding  []float32 `json:"embedding"`
		TokenCount int       `json:"inputTextTokenCount"`
	}
	if err := llm.DoJSON(ctx, p.client, p.name, url, p.headers, body, &resp); err != nil {
		return nil, 0, err
	}
	return resp.Embedding, resp.TokenCount, nil
}

func (p *Provider) cohere(ctx context.Context, url string, req llm.EmbedRequest, texts []string) ([][]float32, error) {
	inputType := "search_document"
	if req.Kind == llm.EmbedQuery {
		inputType = "search_query"
	}
	body := map[string]any{"texts": texts, "input_type": inputType, "truncate": "END"}
	v4 := strings.Contains(req.Model, "embed-v4")
	if v4 {
		body["embedding_types"] = []string{"float"}
		if req.Dimensions > 0 {
			body["output_dimension"] = req.Dimensions
		}
	}
	var resp struct {
		Embeddings json.RawMessage `json:"embeddings"`
	}
	if err := llm.DoJSON(ctx, p.client, p.name, url, p.headers, body, &resp); err != nil {
		return nil, err
	}
	// v3 answers with a list of vectors; v4 with {"float": [...]}.
	var vs [][]float32
	if err := json.Unmarshal(resp.Embeddings, &vs); err == nil {
		return vs, nil
	}
	var typed struct {
		Float [][]float32 `json:"float"`
	}
	if err := json.Unmarshal(resp.Embeddings, &typed); err != nil {
		return nil, fmt.Errorf("%s: decode embeddings: %w", p.name, err)
	}
	return typed.Float, nil
}
