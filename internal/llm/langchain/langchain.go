// Package langchain is a fallback backend that delegates to a Python
// LangChain sidecar (bridges/langchain). Any chat model LangChain supports
// via init_chat_model (Mistral, Cohere, Groq, Fireworks, HuggingFace, Azure,
// watsonx, ...) becomes available to the harness without a native adapter.
//
// Wire protocol: POST {base}/v1/complete with the harness-neutral request
// JSON; the response is the harness-neutral response JSON.
package langchain

import (
	"context"
	"net/http"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

type Provider struct {
	name, baseURL, modelProvider, secret string
	client                               llm.HTTPDoer
}

// New creates a bridge provider. modelProvider is the LangChain provider key
// (e.g. "mistralai", "cohere", "groq"). secret is a shared bearer token that
// the sidecar must verify; it should be set whenever the sidecar is not on
// loopback.
func New(name, baseURL, modelProvider, secret string, client llm.HTTPDoer) *Provider {
	if baseURL == "" {
		baseURL = "http://127.0.0.1:8765"
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Provider{name: name, baseURL: strings.TrimRight(baseURL, "/"), modelProvider: modelProvider, secret: secret, client: client}
}

func (p *Provider) Name() string { return p.name }

type wireRequest struct {
	Model         string         `json:"model"`
	ModelProvider string         `json:"model_provider,omitempty"`
	System        string         `json:"system,omitempty"`
	Messages      []llm.Message  `json:"messages"`
	Tools         []llm.ToolSpec `json:"tools,omitempty"`
	MaxTokens     int            `json:"max_tokens,omitempty"`
	Temperature   *float64       `json:"temperature,omitempty"`
}

type wireResponse struct {
	Message    llm.Message    `json:"message"`
	StopReason llm.StopReason `json:"stop_reason"`
	Usage      llm.Usage      `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	headers := map[string]string{}
	if p.secret != "" {
		headers["Authorization"] = "Bearer " + p.secret
	}
	var resp wireResponse
	err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/v1/complete", headers, wireRequest{
		Model: req.Model, ModelProvider: p.modelProvider, System: req.System, Messages: forBridge(req.Messages),
		Tools: req.Tools, MaxTokens: req.MaxTokens, Temperature: req.Temperature,
	}, &resp)
	if err != nil {
		return nil, err
	}
	resp.Message.Role = llm.RoleAssistant
	if resp.StopReason == "" {
		resp.StopReason = llm.StopEndTurn
		if len(resp.Message.ToolUses()) > 0 {
			resp.StopReason = llm.StopToolUse
		}
	}
	return &llm.Response{Message: resp.Message, StopReason: resp.StopReason, Usage: resp.Usage}, nil
}

// forBridge drops reasoning and thought blocks: the bridge only uses text,
// tool use and tool results, and reasoning is never sent back to a model.
// Attached files become a text placeholder.
func forBridge(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range llm.StripReasoning(msgs) {
		blocks := llm.WithoutThoughts(m.Content)
		content := make([]llm.ContentBlock, 0, len(blocks))
		for _, b := range blocks {
			if b.Type == llm.BlockMedia {
				b = llm.ContentBlock{Type: llm.BlockText, Text: llm.MediaPlaceholder(b)}
			}
			content = append(content, b)
		}
		out = append(out, llm.Message{Role: m.Role, Content: content})
	}
	return out
}
