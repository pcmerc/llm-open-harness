// Package openai implements the OpenAI Chat Completions API, which is also
// spoken by vLLM, llama.cpp server, LM Studio, OpenRouter, Together, Groq and
// Google Vertex AI's OpenAI-compatible endpoint.
package openai

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

const defaultBaseURL = "https://api.openai.com/v1"

// TokenSource yields a bearer token per request (static key or OAuth).
type TokenSource func(ctx context.Context) (string, error)

// StaticToken returns a TokenSource for a fixed API key ("" = no auth header).
func StaticToken(key string) TokenSource {
	return func(context.Context) (string, error) { return key, nil }
}

// Provider is an OpenAI-compatible chat completions client.
type Provider struct {
	name    string
	baseURL string
	token   TokenSource
	client  llm.HTTPDoer
	headers map[string]string
}

// New creates a provider. baseURL should include the version path (e.g. .../v1).
func New(name, baseURL string, token TokenSource, client llm.HTTPDoer, extraHeaders map[string]string) *Provider {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	if token == nil {
		token = StaticToken("")
	}
	return &Provider{name: name, baseURL: strings.TrimRight(baseURL, "/"), token: token, client: client, headers: extraHeaders}
}

func (p *Provider) Name() string { return p.name }

type toolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type message struct {
	Role       string     `json:"role"`
	Content    *string    `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
}

type function struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type tool struct {
	Type     string   `json:"type"`
	Function function `json:"function"`
}

type request struct {
	Model       string    `json:"model"`
	Messages    []message `json:"messages"`
	Tools       []tool    `json:"tools,omitempty"`
	MaxTokens   int       `json:"max_tokens,omitempty"`
	Temperature *float64  `json:"temperature,omitempty"`
}

type response struct {
	Choices []struct {
		Message      message `json:"message"`
		FinishReason string  `json:"finish_reason"`
	} `json:"choices"`
	Usage struct {
		PromptTokens     int `json:"prompt_tokens"`
		CompletionTokens int `json:"completion_tokens"`
	} `json:"usage"`
}

func strp(s string) *string { return &s }

func buildRequest(req llm.Request) request {
	r := request{Model: req.Model, MaxTokens: req.MaxTokens, Temperature: req.Temperature}
	if req.System != "" {
		r.Messages = append(r.Messages, message{Role: "system", Content: strp(req.System)})
	}
	for _, t := range req.Tools {
		r.Tools = append(r.Tools, tool{Type: "function", Function: function{Name: t.Name, Description: t.Description, Parameters: t.InputSchema}})
	}
	for _, m := range req.Messages {
		switch m.Role {
		case llm.RoleAssistant:
			am := message{Role: "assistant"}
			if t := m.Text(); t != "" {
				am.Content = strp(t)
			}
			for _, tu := range m.ToolUses() {
				tc := toolCall{ID: tu.ToolUseID, Type: "function"}
				tc.Function.Name = tu.ToolName
				args := string(tu.ToolInput)
				if args == "" {
					args = "{}"
				}
				tc.Function.Arguments = args
				am.ToolCalls = append(am.ToolCalls, tc)
			}
			r.Messages = append(r.Messages, am)
		case llm.RoleUser:
			// Tool results become role=tool messages; text stays role=user.
			var text strings.Builder
			for _, b := range m.Content {
				switch b.Type {
				case llm.BlockToolResult:
					out := b.ToolOutput
					if b.IsError {
						out = "ERROR: " + out
					}
					r.Messages = append(r.Messages, message{Role: "tool", ToolCallID: b.ToolUseID, Content: strp(out)})
				case llm.BlockText:
					text.WriteString(b.Text)
				}
			}
			if text.Len() > 0 {
				r.Messages = append(r.Messages, message{Role: "user", Content: strp(text.String())})
			}
		}
	}
	return r
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	tok, err := p.token(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: auth: %w", p.name, err)
	}
	headers := map[string]string{}
	for k, v := range p.headers {
		headers[k] = v
	}
	if tok != "" {
		headers["Authorization"] = "Bearer " + tok
	}
	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/chat/completions", headers, buildRequest(req), &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, &llm.APIError{Provider: p.name, StatusCode: 200, Message: "no choices in response", Retryable: true}
	}
	ch := resp.Choices[0]
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	if ch.Message.Content != nil && *ch.Message.Content != "" {
		out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockText, Text: *ch.Message.Content})
	}
	for i, tc := range ch.Message.ToolCalls {
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i)
		}
		args := json.RawMessage(tc.Function.Arguments)
		if !json.Valid(args) {
			// Keep malformed args as a JSON string so the tool layer reports a clean error.
			b, _ := json.Marshal(tc.Function.Arguments)
			args = b
		}
		out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: id, ToolName: tc.Function.Name, ToolInput: args})
	}
	switch ch.FinishReason {
	case "tool_calls", "function_call":
		out.StopReason = llm.StopToolUse
	case "length":
		out.StopReason = llm.StopMaxTokens
	case "stop", "":
		out.StopReason = llm.StopEndTurn
		if len(ch.Message.ToolCalls) > 0 {
			out.StopReason = llm.StopToolUse
		}
	default:
		out.StopReason = llm.StopOther
	}
	out.Usage = llm.Usage{InputTokens: resp.Usage.PromptTokens, OutputTokens: resp.Usage.CompletionTokens}
	return out, nil
}
