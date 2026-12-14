// Package vertex adds Google Vertex AI backends: Gemini (and other Model
// Garden models) via Vertex's OpenAI-compatible endpoint, and Claude via the
// Anthropic publisher rawPredict endpoint. Auth uses Application Default
// Credentials (service account, workload identity, or gcloud login).
package vertex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/anthropic"
	"github.com/pcmerc/llm-open-harness/internal/llm/openai"
)

const scope = "https://www.googleapis.com/auth/cloud-platform"

func host(location string) string {
	if location == "global" {
		return "https://aiplatform.googleapis.com"
	}
	return "https://" + location + "-aiplatform.googleapis.com"
}

func tokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	ts, err := google.DefaultTokenSource(ctx, scope)
	if err != nil {
		return nil, fmt.Errorf("vertex: application default credentials: %w", err)
	}
	return oauth2.ReuseTokenSource(nil, ts), nil
}

// NewOpenAICompat returns a provider for Gemini / Model Garden models.
// Model names look like "google/gemini-2.5-pro".
func NewOpenAICompat(ctx context.Context, name, project, location string, client *http.Client) (llm.Provider, error) {
	if project == "" || location == "" {
		return nil, fmt.Errorf("vertex %s: project and location are required", name)
	}
	ts, err := tokenSource(ctx)
	if err != nil {
		return nil, err
	}
	base := fmt.Sprintf("%s/v1/projects/%s/locations/%s/endpoints/openapi", host(location), project, location)
	return openai.New(name, base, func(context.Context) (string, error) {
		t, err := ts.Token()
		if err != nil {
			return "", err
		}
		return t.AccessToken, nil
	}, client, nil), nil
}

// ClaudeProvider calls Claude models published on Vertex AI.
type ClaudeProvider struct {
	name, project, location string
	ts                      oauth2.TokenSource
	client                  llm.HTTPDoer
}

func NewClaude(ctx context.Context, name, project, location string, client *http.Client) (*ClaudeProvider, error) {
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
	return &ClaudeProvider{name: name, project: project, location: location, ts: ts, client: c}, nil
}

func (p *ClaudeProvider) Name() string { return p.name }

func (p *ClaudeProvider) prepare(req llm.Request, stream bool, method string) (string, map[string]string, map[string]any, error) {
	tok, err := p.ts.Token()
	if err != nil {
		return "", nil, nil, fmt.Errorf("%s: auth: %w", p.name, err)
	}
	raw, err := json.Marshal(anthropic.BuildRequest(req))
	if err != nil {
		return "", nil, nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return "", nil, nil, err
	}
	delete(body, "model")
	body["anthropic_version"] = "vertex-2023-10-16"
	if stream {
		body["stream"] = true
	}
	endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/publishers/anthropic/models/%s:%s",
		host(p.location), p.project, p.location, url.PathEscape(req.Model), method)
	return endpoint, map[string]string{"Authorization": "Bearer " + tok.AccessToken}, body, nil
}

func (p *ClaudeProvider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return anthropic.RecoverThinking(p.name, req, func(req llm.Request) (*llm.Response, error) {
		u, headers, body, err := p.prepare(req, false, "rawPredict")
		if err != nil {
			return nil, err
		}
		var out json.RawMessage
		if err := llm.DoJSON(ctx, p.client, p.name, u, headers, body, &out); err != nil {
			return nil, err
		}
		return anthropic.ParseResponse(out)
	})
}

// Stream implements llm.Streamer via streamRawPredict (Anthropic SSE format).
func (p *ClaudeProvider) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	return anthropic.RecoverThinking(p.name, req, func(req llm.Request) (*llm.Response, error) {
		u, headers, body, err := p.prepare(req, true, "streamRawPredict")
		if err != nil {
			return nil, err
		}
		sp := anthropic.NewStreamParser(p.name, fn)
		if err := llm.DoStream(ctx, p.client, p.name, u, headers, body, llm.SSE, sp.Handle); err != nil {
			return nil, err
		}
		return sp.Response()
	})
}
