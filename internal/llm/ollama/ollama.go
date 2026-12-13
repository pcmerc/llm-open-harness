// Package ollama implements Ollama's native /api/chat endpoint for local models.
package ollama

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

const defaultBaseURL = "http://127.0.0.1:11434"

// Provider talks to a local or remote Ollama daemon.
type Provider struct {
	name    string
	baseURL string
	client  llm.HTTPDoer
}

func New(name, baseURL string, client llm.HTTPDoer) *Provider {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if client == nil {
		client = http.DefaultClient
	}
	return &Provider{name: name, baseURL: strings.TrimRight(baseURL, "/"), client: client}
}

func (p *Provider) Name() string { return p.name }

type toolCall struct {
	Function struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	} `json:"function"`
}

type message struct {
	Role      string     `json:"role"`
	Content   string     `json:"content"`
	ToolCalls []toolCall `json:"tool_calls,omitempty"`
	ToolName  string     `json:"tool_name,omitempty"`
}

type tool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string          `json:"name"`
		Description string          `json:"description"`
		Parameters  json.RawMessage `json:"parameters"`
	} `json:"function"`
}

type request struct {
	Model    string         `json:"model"`
	Messages []message      `json:"messages"`
	Tools    []tool         `json:"tools,omitempty"`
	Stream   bool           `json:"stream"`
	Options  map[string]any `json:"options,omitempty"`
}

type response struct {
	Message         message `json:"message"`
	DoneReason      string  `json:"done_reason"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	EvalCount       int     `json:"eval_count"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	r := request{Model: req.Model, Stream: false, Options: map[string]any{}}
	if req.MaxTokens > 0 {
		r.Options["num_predict"] = req.MaxTokens
	}
	if req.Temperature != nil {
		r.Options["temperature"] = *req.Temperature
	}
	if req.System != "" {
		r.Messages = append(r.Messages, message{Role: "system", Content: req.System})
	}
	for _, t := range req.Tools {
		var wt tool
		wt.Type = "function"
		wt.Function.Name, wt.Function.Description, wt.Function.Parameters = t.Name, t.Description, t.InputSchema
		r.Tools = append(r.Tools, wt)
	}
	// Ollama has no tool-call IDs; map IDs to names for tool results.
	idToName := map[string]string{}
	for _, m := range req.Messages {
		if m.Role == llm.RoleAssistant {
			am := message{Role: "assistant", Content: m.Text()}
			for _, tu := range m.ToolUses() {
				idToName[tu.ToolUseID] = tu.ToolName
				var tc toolCall
				tc.Function.Name = tu.ToolName
				tc.Function.Arguments = tu.ToolInput
				if len(tc.Function.Arguments) == 0 {
					tc.Function.Arguments = json.RawMessage(`{}`)
				}
				am.ToolCalls = append(am.ToolCalls, tc)
			}
			r.Messages = append(r.Messages, am)
			continue
		}
		var text strings.Builder
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolResult:
				out := b.ToolOutput
				if b.IsError {
					out = "ERROR: " + out
				}
				r.Messages = append(r.Messages, message{Role: "tool", Content: out, ToolName: idToName[b.ToolUseID]})
			case llm.BlockText:
				text.WriteString(b.Text)
			}
		}
		if text.Len() > 0 {
			r.Messages = append(r.Messages, message{Role: "user", Content: text.String()})
		}
	}

	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/api/chat", nil, r, &resp); err != nil {
		return nil, err
	}
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	if resp.Message.Content != "" {
		out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockText, Text: resp.Message.Content})
	}
	for i, tc := range resp.Message.ToolCalls {
		args := tc.Function.Arguments
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		}
		out.Message.Content = append(out.Message.Content, llm.ContentBlock{
			Type: llm.BlockToolUse, ToolUseID: fmt.Sprintf("ollama_%d_%d", len(req.Messages), i),
			ToolName: tc.Function.Name, ToolInput: args,
		})
	}
	switch {
	case len(resp.Message.ToolCalls) > 0:
		out.StopReason = llm.StopToolUse
	case resp.DoneReason == "length":
		out.StopReason = llm.StopMaxTokens
	default:
		out.StopReason = llm.StopEndTurn
	}
	out.Usage = llm.Usage{InputTokens: resp.PromptEvalCount, OutputTokens: resp.EvalCount}
	return out, nil
}
