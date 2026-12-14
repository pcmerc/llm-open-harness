// Package anthropic implements the Claude Messages API backend.
package anthropic

import (
	"context"
	"encoding/json"
	"fmt"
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

type cacheControl struct {
	Type string `json:"type"`
}

var ephemeral = &cacheControl{Type: "ephemeral"}

type block struct {
	Type         string          `json:"type"`
	Text         string          `json:"text,omitempty"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	Content      string          `json:"content,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
}

type message struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

type tool struct {
	Name         string          `json:"name"`
	Description  string          `json:"description"`
	InputSchema  json.RawMessage `json:"input_schema"`
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
}

type request struct {
	Model        string        `json:"model,omitempty"`
	System       any           `json:"system,omitempty"` // string, or []block when caching
	Messages     []message     `json:"messages"`
	Tools        []tool        `json:"tools,omitempty"`
	MaxTokens    int           `json:"max_tokens"`
	Temperature  *float64      `json:"temperature,omitempty"`
	OutputConfig *outputConfig `json:"output_config,omitempty"`
	Stream       bool          `json:"stream,omitempty"`
}

type outputConfig struct {
	Effort string `json:"effort,omitempty"`
}

type usage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
}

type response struct {
	Content    []block `json:"content"`
	StopReason string  `json:"stop_reason"`
	Usage      usage   `json:"usage"`
}

// BuildRequest converts a neutral request into the Anthropic wire format.
// Exported for reuse by the Vertex Claude variant.
//
// With req.PromptCache, cache breakpoints go on the last tool, the system
// prompt and the final content block. The prefix up to each breakpoint is
// cached, so every agent iteration re-reads the previous one's prefix.
func BuildRequest(req llm.Request) any {
	r := request{Model: req.Model, MaxTokens: req.MaxTokens, Temperature: req.Temperature}
	if r.MaxTokens <= 0 {
		r.MaxTokens = 4096
	}
	if req.Effort != "" {
		r.OutputConfig = &outputConfig{Effort: req.Effort}
	}
	if req.System != "" {
		if req.PromptCache {
			r.System = []block{{Type: "text", Text: req.System, CacheControl: ephemeral}}
		} else {
			r.System = req.System
		}
	}
	for _, t := range req.Tools {
		r.Tools = append(r.Tools, tool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	if req.PromptCache && len(r.Tools) > 0 {
		r.Tools[len(r.Tools)-1].CacheControl = ephemeral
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
	if req.PromptCache && len(r.Messages) > 0 {
		last := &r.Messages[len(r.Messages)-1]
		last.Content[len(last.Content)-1].CacheControl = ephemeral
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

func stopReason(s string) llm.StopReason {
	switch s {
	case "end_turn", "stop_sequence":
		return llm.StopEndTurn
	case "tool_use":
		return llm.StopToolUse
	case "max_tokens":
		return llm.StopMaxTokens
	default:
		return llm.StopOther
	}
}

func convertUsage(u usage) llm.Usage {
	return llm.Usage{
		InputTokens:      u.InputTokens + u.CacheCreationInputTokens + u.CacheReadInputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

func convert(resp response) *llm.Response {
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	for _, b := range resp.Content {
		switch b.Type {
		case "text":
			out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockText, Text: b.Text})
		case "tool_use":
			in := b.Input
			if len(in) == 0 {
				in = json.RawMessage(`{}`)
			}
			out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: b.ID, ToolName: b.Name, ToolInput: in})
		}
	}
	out.StopReason = stopReason(resp.StopReason)
	out.Usage = convertUsage(resp.Usage)
	return out
}

func (p *Provider) headers() map[string]string {
	return map[string]string{"x-api-key": p.apiKey, "anthropic-version": apiVersion}
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/v1/messages", p.headers(), BuildRequest(req), &resp); err != nil {
		return nil, err
	}
	return convert(resp), nil
}

// Stream implements llm.Streamer.
func (p *Provider) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	body := BuildRequest(req).(request)
	body.Stream = true
	sp := NewStreamParser(p.name, fn)
	if err := llm.DoStream(ctx, p.client, p.name, p.baseURL+"/v1/messages", p.headers(), body, llm.SSE, sp.Handle); err != nil {
		return nil, err
	}
	return sp.Response()
}

// StreamParser accumulates a Messages API event stream into a response.
type StreamParser struct {
	provider string
	fn       llm.DeltaFunc
	resp     response
	partial  map[int]*strings.Builder // tool input JSON per block index
	done     bool
}

func NewStreamParser(provider string, fn llm.DeltaFunc) *StreamParser {
	return &StreamParser{provider: provider, fn: fn, partial: map[int]*strings.Builder{}}
}

// maxBlocks bounds the number of content blocks a stream may create.
const maxBlocks = 1024

// Handle processes one SSE event.
func (s *StreamParser) Handle(event string, data []byte) error {
	var ev struct {
		Type    string `json:"type"`
		Index   int    `json:"index"`
		Message struct {
			Usage usage `json:"usage"`
		} `json:"message"`
		ContentBlock block `json:"content_block"`
		Delta        struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage *usage `json:"usage"`
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(data, &ev); err != nil {
		return fmt.Errorf("%s: bad stream event: %w", s.provider, err)
	}
	if ev.Type == "" {
		ev.Type = event
	}
	validIndex := func() bool { return ev.Index >= 0 && ev.Index < len(s.resp.Content) }
	switch ev.Type {
	case "message_start":
		s.resp.Usage = ev.Message.Usage
	case "content_block_start":
		if ev.Index != len(s.resp.Content) || ev.Index >= maxBlocks {
			return fmt.Errorf("%s: out-of-order stream block %d", s.provider, ev.Index)
		}
		s.resp.Content = append(s.resp.Content, ev.ContentBlock)
		if ev.ContentBlock.Type == "tool_use" {
			s.partial[ev.Index] = &strings.Builder{}
		}
	case "content_block_delta":
		if !validIndex() {
			return fmt.Errorf("%s: delta for unknown block %d", s.provider, ev.Index)
		}
		switch ev.Delta.Type {
		case "text_delta":
			s.resp.Content[ev.Index].Text += ev.Delta.Text
			if ev.Delta.Text != "" {
				s.fn(llm.Delta{Text: ev.Delta.Text})
			}
		case "input_json_delta":
			if b := s.partial[ev.Index]; b != nil {
				b.WriteString(ev.Delta.PartialJSON)
			}
		}
	case "content_block_stop":
		if b := s.partial[ev.Index]; b != nil && validIndex() {
			s.resp.Content[ev.Index].Input = json.RawMessage(b.String())
			if b.Len() == 0 {
				s.resp.Content[ev.Index].Input = json.RawMessage(`{}`)
			} else if !json.Valid(s.resp.Content[ev.Index].Input) {
				raw, _ := json.Marshal(b.String()) // tool layer reports a clean error
				s.resp.Content[ev.Index].Input = raw
			}
			delete(s.partial, ev.Index)
		}
	case "message_delta":
		if ev.Delta.StopReason != "" {
			s.resp.StopReason = ev.Delta.StopReason
		}
		if ev.Usage != nil {
			s.resp.Usage.OutputTokens = ev.Usage.OutputTokens
		}
	case "message_stop":
		s.done = true
	case "error":
		retry := ev.Error.Type == "overloaded_error" || ev.Error.Type == "api_error" || ev.Error.Type == "rate_limit_error"
		return &llm.APIError{Provider: s.provider, StatusCode: 200, Message: ev.Error.Type + ": " + ev.Error.Message, Retryable: retry}
	}
	return nil
}

// Response returns the accumulated response once the stream completed.
func (s *StreamParser) Response() (*llm.Response, error) {
	if !s.done {
		return nil, &llm.APIError{Provider: s.provider, StatusCode: 200, Message: llm.ErrStreamIncomplete.Error(), Retryable: true}
	}
	return convert(s.resp), nil
}
