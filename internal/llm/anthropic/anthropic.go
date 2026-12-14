// Package anthropic implements the Claude Messages API backend.
package anthropic

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

const defaultBaseURL = "https://api.anthropic.com"
const apiVersion = "2023-06-01"

// Provider talks to the Anthropic Messages API.
type Provider struct {
	name    string
	baseURL string
	apiKey  string
	client  llm.HTTPDoer
}

// New creates an Anthropic provider. apiKey must not be empty.
func New(name, baseURL, apiKey string, client llm.HTTPDoer) *Provider {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Provider{name: name, baseURL: strings.TrimRight(baseURL, "/"), apiKey: apiKey, client: client}
}

func (p *Provider) Name() string { return p.name }

type block struct {
	Type      string          `json:"type"`
	Text      string          `json:"text,omitempty"`
	ID        string          `json:"id,omitempty"`
	Name      string          `json:"name,omitempty"`
	Input     json.RawMessage `json:"input,omitempty"`
	ToolUseID string          `json:"tool_use_id,omitempty"`
	Content   string          `json:"content,omitempty"`
	IsError   bool            `json:"is_error,omitempty"`
}

type message struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

type tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

type request struct {
	Model       string    `json:"model"`
	System      string    `json:"system,omitempty"`
	Messages    []message `json:"messages"`
	Tools       []tool    `json:"tools,omitempty"`
	MaxTokens   int       `json:"max_tokens"`
	Temperature *float64  `json:"temperature,omitempty"`
}

type response struct {
	Content    []block `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      struct {
		InputTokens  int `json:"input_tokens"`
		OutputTokens int `json:"output_tokens"`
	} `json:"usage"`
}

// BuildRequest converts a neutral request into the Anthropic wire format.
// Exported for reuse by the Bedrock/Vertex Claude variants.
func BuildRequest(req llm.Request) any {
	r := request{Model: req.Model, System: req.System, MaxTokens: req.MaxTokens, Temperature: req.Temperature}
	if r.MaxTokens <= 0 {
		r.MaxTokens = 4096
	}
	for _, t := range req.Tools {
		r.Tools = append(r.Tools, tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	for _, m := range req.Messages {
		wm := message{Role: string(m.Role)}
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockText:
				if b.Text != "" {
					wm.Content = append(wm.Content, block{Type: "text", Text: b.Text})
				}
			case llm.BlockToolUse:
				in := b.ToolInput
				if len(in) == 0 {
					in = json.RawMessage(`{}`)
				}
				wm.Content = append(wm.Content, block{Type: "tool_use", ID: b.ToolUseID, Name: b.ToolName, Input: in})
			case llm.BlockToolResult:
				wm.Content = append(wm.Content, block{Type: "tool_result", ToolUseID: b.ToolUseID, Content: b.ToolOutput, IsError: b.IsError})
			}
		}
		if len(wm.Content) > 0 {
			r.Messages = append(r.Messages, wm)
		}
	}
	return r
}

// ParseResponse converts raw Anthropic JSON into a neutral response.
func ParseResponse(data []byte) (*llm.Response, error) {
	var resp response
	if err := json.Unmarshal(data, &resp); err != nil {
		return nil, err
	}
	return convert(resp), nil
}

func convert(resp response) *llm.Response {
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockText, Text: b.Text})
		case "tool_use":
			out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: b.ID, ToolName: b.Name, ToolInput: b.Input})
		}
	}
	switch resp.StopReason {
	case "end_turn", "stop_sequence":
		out.StopReason = llm.StopEndTurn
	case "tool_use":
		out.StopReason = llm.StopToolUse
	case "max_tokens":
		out.StopReason = llm.StopMaxTokens
	default:
		out.StopReason = llm.StopOther
	}
	out.Usage = llm.Usage{InputTokens: resp.Usage.InputTokens, OutputTokens: resp.Usage.OutputTokens}
	return out
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	var resp response
	headers := map[string]string{"x-api-key": p.apiKey, "anthropic-version": apiVersion}
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/v1/messages", headers, BuildRequest(req), &resp); err != nil {
		return nil, err
	}
	return convert(resp), nil
}
