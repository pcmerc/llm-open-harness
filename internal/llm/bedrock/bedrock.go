// Package bedrock implements the AWS Bedrock Converse API, which gives a
// single tool-calling interface across Claude, Llama, Mistral, Nova, etc.
package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// Provider calls bedrock-runtime Converse.
type Provider struct {
	name     string
	endpoint string
	client   llm.HTTPDoer
	headers  map[string]string
}

// Options configure authentication. Either BearerToken (Bedrock API key) or
// Credentials (SigV4) must be set.
type Options struct {
	Region      string
	Endpoint    string // optional override (VPC endpoint)
	BearerToken string
	Credentials Credentials
	Client      *http.Client
}

func New(name string, o Options) (*Provider, error) {
	if o.Region == "" {
		return nil, fmt.Errorf("bedrock %s: region is required", name)
	}
	base := o.Client
	if base == nil {
		base = http.DefaultClient
	}
	p := &Provider{name: name, endpoint: o.Endpoint, headers: map[string]string{}}
	if p.endpoint == "" {
		p.endpoint = "https://bedrock-runtime." + o.Region + ".amazonaws.com"
	}
	switch {
	case o.BearerToken != "":
		p.client = base
		p.headers["Authorization"] = "Bearer " + o.BearerToken
	case o.Credentials.AccessKeyID != "" && o.Credentials.SecretAccessKey != "":
		p.client = &sigV4Signer{creds: o.Credentials, region: o.Region, service: "bedrock", next: base}
	default:
		return nil, fmt.Errorf("bedrock %s: no credentials (set AWS_BEARER_TOKEN_BEDROCK or AWS_ACCESS_KEY_ID/AWS_SECRET_ACCESS_KEY)", name)
	}
	return p, nil
}

func (p *Provider) Name() string { return p.name }

type textBlock struct {
	Text string `json:"text"`
}

type toolUse struct {
	ToolUseID string          `json:"toolUseId"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

type toolResult struct {
	ToolUseID string      `json:"toolUseId"`
	Content   []textBlock `json:"content"`
	Status    string      `json:"status,omitempty"`
}

type block struct {
	Text       *string     `json:"text,omitempty"`
	ToolUse    *toolUse    `json:"toolUse,omitempty"`
	ToolResult *toolResult `json:"toolResult,omitempty"`
}

type message struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

type toolSpec struct {
	ToolSpec struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			JSON json.RawMessage `json:"json"`
		} `json:"inputSchema"`
	} `json:"toolSpec"`
}

type request struct {
	Messages        []message      `json:"messages"`
	System          []textBlock    `json:"system,omitempty"`
	InferenceConfig map[string]any `json:"inferenceConfig,omitempty"`
	ToolConfig      *struct {
		Tools []toolSpec `json:"tools"`
	} `json:"toolConfig,omitempty"`
}

type response struct {
	Output struct {
		Message message `json:"message"`
	} `json:"output"`
	StopReason string `json:"stopReason"`
	Usage      struct {
		InputTokens  int `json:"inputTokens"`
		OutputTokens int `json:"outputTokens"`
	} `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	r := request{InferenceConfig: map[string]any{}}
	if req.System != "" {
		r.System = []textBlock{{Text: req.System}}
	}
	if req.MaxTokens > 0 {
		r.InferenceConfig["maxTokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		r.InferenceConfig["temperature"] = *req.Temperature
	}
	if len(req.Tools) > 0 {
		r.ToolConfig = &struct {
			Tools []toolSpec `json:"tools"`
		}{}
		for _, t := range req.Tools {
			var ts toolSpec
			ts.ToolSpec.Name, ts.ToolSpec.Description = t.Name, t.Description
			ts.ToolSpec.InputSchema.JSON = t.InputSchema
			r.ToolConfig.Tools = append(r.ToolConfig.Tools, ts)
		}
	}
	for _, m := range req.Messages {
		wm := message{Role: string(m.Role)}
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockText:
				if b.Text != "" {
					t := b.Text
					wm.Content = append(wm.Content, block{Text: &t})
				}
			case llm.BlockToolUse:
				in := b.ToolInput
				if len(in) == 0 {
					in = json.RawMessage(`{}`)
				}
				wm.Content = append(wm.Content, block{ToolUse: &toolUse{ToolUseID: b.ToolUseID, Name: b.ToolName, Input: in}})
			case llm.BlockToolResult:
				tr := &toolResult{ToolUseID: b.ToolUseID, Content: []textBlock{{Text: b.ToolOutput}}}
				if b.IsError {
					tr.Status = "error"
				}
				wm.Content = append(wm.Content, block{ToolResult: tr})
			}
		}
		if len(wm.Content) > 0 {
			r.Messages = append(r.Messages, wm)
		}
	}

	url := p.endpoint + "/model/" + uriEncode(req.Model, true) + "/converse"
	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, url, p.headers, r, &resp); err != nil {
		return nil, err
	}
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	for _, b := range resp.Output.Message.Content {
		switch {
		case b.Text != nil:
			out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockText, Text: *b.Text})
		case b.ToolUse != nil:
			out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: b.ToolUse.ToolUseID, ToolName: b.ToolUse.Name, ToolInput: b.ToolUse.Input})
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
	return out, nil
}
