// Package bedrock implements the AWS Bedrock Converse API, which gives a
// single tool-calling interface across Claude, Llama, Mistral, Nova, etc.
package bedrock

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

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

type cachePoint struct {
	Type string `json:"type"`
}

// systemBlock is a text block or a cache point.
type systemBlock struct {
	Text       string      `json:"text,omitempty"`
	CachePoint *cachePoint `json:"cachePoint,omitempty"`
}

var defaultCachePoint = &cachePoint{Type: "default"}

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
	// ReasoningContent is Converse's reasoning block ({"reasoningText":
	// {"text","signature"}} or {"redactedContent": "..."}), kept verbatim.
	ReasoningContent json.RawMessage `json:"reasoningContent,omitempty"`
	Text             *string         `json:"text,omitempty"`
	ToolUse          *toolUse        `json:"toolUse,omitempty"`
	ToolResult       *toolResult     `json:"toolResult,omitempty"`
	CachePoint       *cachePoint     `json:"cachePoint,omitempty"`
	Image            *mediaBlock     `json:"image,omitempty"`
	Document         *mediaBlock     `json:"document,omitempty"`
}

// mediaBlock is a Converse image or document block. Bytes are base64 in JSON.
type mediaBlock struct {
	Format string `json:"format"`
	Name   string `json:"name,omitempty"`
	Source struct {
		Bytes []byte `json:"bytes"`
	} `json:"source"`
}

// mediaToBlock converts an attached image or PDF; anything else becomes a
// text placeholder.
func mediaToBlock(b llm.ContentBlock) block {
	mb := &mediaBlock{}
	mb.Source.Bytes = b.MediaData
	switch llm.MediaKind(b.MediaType) {
	case llm.MediaImage:
		mb.Format = strings.TrimPrefix(b.MediaType, "image/")
		if mb.Format == "jpg" {
			mb.Format = "jpeg"
		}
		return block{Image: mb}
	case llm.MediaPDF:
		mb.Format = "pdf"
		mb.Name = documentName(b.MediaName)
		return block{Document: mb}
	}
	t := llm.MediaPlaceholder(b)
	return block{Text: &t}
}

// documentName makes a Converse document name: letters, digits, single
// spaces, hyphens, parentheses and square brackets only, at most 100 chars.
// The name is also a prompt-injection surface, so nothing else gets through.
func documentName(name string) string {
	name = strings.TrimSuffix(name, ".pdf")
	var sb strings.Builder
	space := false
	for _, r := range name {
		ok := r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("-()[]", r))
		switch {
		case ok:
			sb.WriteRune(r)
			space = false
		case !space && sb.Len() > 0:
			sb.WriteByte(' ')
			space = true
		}
		if sb.Len() >= 100 {
			break
		}
	}
	out := strings.TrimSpace(sb.String())
	if out == "" {
		out = "document"
	}
	return out
}

type message struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

type toolSpec struct {
	CachePoint *cachePoint `json:"cachePoint,omitempty"`
	ToolSpec   *struct {
		Name        string `json:"name"`
		Description string `json:"description"`
		InputSchema struct {
			JSON json.RawMessage `json:"json"`
		} `json:"inputSchema"`
	} `json:"toolSpec"`
}

type request struct {
	Messages        []message      `json:"messages"`
	System          []systemBlock  `json:"system,omitempty"`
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
		InputTokens           int `json:"inputTokens"`
		OutputTokens          int `json:"outputTokens"`
		CacheReadInputTokens  int `json:"cacheReadInputTokens"`
		CacheWriteInputTokens int `json:"cacheWriteInputTokens"`
	} `json:"usage"`
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return llm.RecoverReasoning(p.name, req, func(req llm.Request) (*llm.Response, error) { return p.complete(ctx, req) })
}

// replayable reports whether a reasoningContent value must go back to the
// model: Claude's signed reasoning or redacted content. Unsigned reasoning
// (other model families) isn't bound to anything and isn't sent back.
func replayable(raw json.RawMessage) bool {
	var rc struct {
		ReasoningText *struct {
			Signature string `json:"signature"`
		} `json:"reasoningText"`
		RedactedContent string `json:"redactedContent"`
	}
	if json.Unmarshal(raw, &rc) != nil {
		return false
	}
	return rc.RedactedContent != "" || (rc.ReasoningText != nil && rc.ReasoningText.Signature != "")
}

func (p *Provider) complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	r := request{InferenceConfig: map[string]any{}}
	if req.System != "" {
		r.System = []systemBlock{{Text: req.System}}
		if req.PromptCache {
			r.System = append(r.System, systemBlock{CachePoint: defaultCachePoint})
		}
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
			ts.ToolSpec = &struct {
				Name        string `json:"name"`
				Description string `json:"description"`
				InputSchema struct {
					JSON json.RawMessage `json:"json"`
				} `json:"inputSchema"`
			}{Name: t.Name, Description: t.Description}
			ts.ToolSpec.InputSchema.JSON = t.InputSchema
			r.ToolConfig.Tools = append(r.ToolConfig.Tools, ts)
		}
		if req.PromptCache {
			r.ToolConfig.Tools = append(r.ToolConfig.Tools, toolSpec{CachePoint: defaultCachePoint})
		}
	}
	for _, m := range req.Messages {
		wm := message{Role: string(m.Role)}
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockReasoning:
				// Only Converse's own blocks, only in assistant turns, unchanged.
				if m.Role == llm.RoleAssistant && b.ReasoningFormat == llm.ReasoningBedrock && json.Valid(b.ReasoningRaw) {
					wm.Content = append(wm.Content, block{ReasoningContent: b.ReasoningRaw})
				}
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
			case llm.BlockMedia:
				if m.Role == llm.RoleUser {
					wm.Content = append(wm.Content, mediaToBlock(b))
				}
			}
		}
		if len(wm.Content) > 0 {
			r.Messages = append(r.Messages, wm)
		}
	}

	// Cache point after the final block: the whole prefix is cached.
	// Only enable prompt caching for models that support it (Claude, Nova).
	if req.PromptCache && len(r.Messages) > 0 {
		last := &r.Messages[len(r.Messages)-1]
		last.Content = append(last.Content, block{CachePoint: defaultCachePoint})
	}

	url := p.endpoint + "/model/" + uriEncode(req.Model, true) + "/converse"
	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, url, p.headers, r, &resp); err != nil {
		return nil, err
	}
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	for _, b := range resp.Output.Message.Content {
		switch {
		case len(b.ReasoningContent) > 0:
			if replayable(b.ReasoningContent) {
				out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockReasoning,
					ReasoningFormat: llm.ReasoningBedrock, ReasoningRaw: append(json.RawMessage(nil), b.ReasoningContent...)})
			}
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
	u := resp.Usage
	out.Usage = llm.Usage{
		InputTokens:  u.InputTokens + u.CacheReadInputTokens + u.CacheWriteInputTokens,
		OutputTokens: u.OutputTokens, CacheReadTokens: u.CacheReadInputTokens, CacheWriteTokens: u.CacheWriteInputTokens,
	}
	return out, nil
}

// Invoke calls InvokeModel with a JSON body and decodes the JSON answer
// into out (image models and other non-chat models).
func (p *Provider) Invoke(ctx context.Context, model string, body, out any) error {
	return llm.DoJSON(ctx, p.client, p.name, p.endpoint+"/model/"+uriEncode(model, true)+"/invoke", p.headers, body, out)
}
