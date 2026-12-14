// Package anthropic implements the Claude Messages API backend.
package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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
	// thinking / redacted_thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`
	Data      string `json:"data,omitempty"`

	// raw holds a thinking or redacted_thinking block exactly as received;
	// it is sent back verbatim because its signature binds it.
	raw json.RawMessage
}

func isThinking(t string) bool { return t == "thinking" || t == "redacted_thinking" }

func (b block) MarshalJSON() ([]byte, error) {
	if len(b.raw) > 0 {
		return b.raw, nil
	}
	type plain block
	return json.Marshal(plain(b))
}

func (b *block) UnmarshalJSON(d []byte) error {
	type plain block
	var p plain
	if err := json.Unmarshal(d, &p); err != nil {
		return err
	}
	*b = block(p)
	if isThinking(b.Type) {
		b.raw = append(json.RawMessage(nil), d...)
	}
	return nil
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
			case llm.BlockReasoning:
				// Only Claude's own blocks, only in assistant turns, unchanged.
				if m.Role == llm.RoleAssistant && b.ReasoningFormat == llm.ReasoningAnthropic && json.Valid(b.ReasoningRaw) {
					wm.Content = append(wm.Content, block{raw: b.ReasoningRaw})
				}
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
		// Thinking blocks can't carry cache_control; mark the last other block.
		last := &r.Messages[len(r.Messages)-1]
		for i := len(last.Content) - 1; i >= 0; i-- {
			if last.Content[i].raw == nil {
				last.Content[i].CacheControl = ephemeral
				break
			}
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
		case "thinking", "redacted_thinking":
			if len(b.raw) > 0 {
				out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockReasoning,
					ReasoningFormat: llm.ReasoningAnthropic, ReasoningRaw: b.raw})
			}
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
	return RecoverThinking(p.name, req, func(req llm.Request) (*llm.Response, error) {
		var resp response
		if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/v1/messages", p.headers(), BuildRequest(req), &resp); err != nil {
			return nil, err
		}
		return convert(resp), nil
	})
}

// Stream implements llm.Streamer.
func (p *Provider) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	return RecoverThinking(p.name, req, func(req llm.Request) (*llm.Response, error) {
		body := BuildRequest(req).(request)
		body.Stream = true
		sp := NewStreamParser(p.name, fn)
		if err := llm.DoStream(ctx, p.client, p.name, p.baseURL+"/v1/messages", p.headers(), body, llm.SSE, sp.Handle); err != nil {
			return nil, err
		}
		return sp.Response()
	})
}

// ThinkingRejected reports the API refusing a replayed thinking block, e.g.
// "Invalid `signature` in `thinking` block": the history it was bound to
// changed, or it came from another account. The 400 comes before any output.
func ThinkingRejected(err error) bool {
	var ae *llm.APIError
	if !errors.As(err, &ae) || ae.StatusCode != http.StatusBadRequest {
		return false
	}
	m := strings.ToLower(ae.Message)
	return strings.Contains(m, "thinking") && strings.Contains(m, "signature")
}

// RecoverThinking runs call, and if the API rejects a replayed thinking
// block, retries once without any reasoning blocks. That is the documented
// recovery: the turn proceeds without the earlier reasoning. The agent avoids
// the edits that cause it, so this is a safety net, not the normal path.
func RecoverThinking(provider string, req llm.Request, call func(llm.Request) (*llm.Response, error)) (*llm.Response, error) {
	resp, err := call(req)
	if err == nil || !ThinkingRejected(err) || !llm.HasReasoning(req.Messages) {
		return resp, err
	}
	slog.Warn("provider rejected replayed thinking blocks; retrying without them", "provider", provider)
	req.Messages = llm.StripReasoning(req.Messages)
	return call(req)
}

// StreamParser accumulates a Messages API event stream into a response.
type StreamParser struct {
	provider string
	fn       llm.DeltaFunc
	resp     response
	partial  map[int]*strings.Builder // tool input JSON per block index
	thinking map[int]*thinkingParts   // thinking text and signature per block index
	done     bool
}

type thinkingParts struct{ text, signature strings.Builder }

func NewStreamParser(provider string, fn llm.DeltaFunc) *StreamParser {
	return &StreamParser{provider: provider, fn: fn, partial: map[int]*strings.Builder{}, thinking: map[int]*thinkingParts{}}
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
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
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
		switch ev.ContentBlock.Type {
		case "tool_use":
			s.partial[ev.Index] = &strings.Builder{}
		case "thinking":
			s.thinking[ev.Index] = &thinkingParts{}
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
		case "thinking_delta":
			if t := s.thinking[ev.Index]; t != nil {
				t.text.WriteString(ev.Delta.Thinking)
			}
		case "signature_delta":
			if t := s.thinking[ev.Index]; t != nil {
				t.signature.WriteString(ev.Delta.Signature)
			}
		}
	case "content_block_stop":
		if t := s.thinking[ev.Index]; t != nil && validIndex() {
			raw, err := finishThinking(s.resp.Content[ev.Index].raw, t)
			if err != nil {
				return fmt.Errorf("%s: bad thinking block: %w", s.provider, err)
			}
			s.resp.Content[ev.Index].raw = raw
			delete(s.thinking, ev.Index)
		}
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

// finishThinking folds streamed deltas into the block from content_block_start,
// keeping any other fields the API sent with it.
func finishThinking(start json.RawMessage, t *thinkingParts) (json.RawMessage, error) {
	fields := map[string]json.RawMessage{}
	if len(start) > 0 {
		if err := json.Unmarshal(start, &fields); err != nil {
			return nil, err
		}
	}
	text, _ := json.Marshal(t.text.String())
	sig, _ := json.Marshal(t.signature.String())
	fields["type"] = json.RawMessage(`"thinking"`)
	if t.text.Len() > 0 || fields["thinking"] == nil {
		fields["thinking"] = text
	}
	if t.signature.Len() > 0 || fields["signature"] == nil {
		fields["signature"] = sig
	}
	return json.Marshal(fields)
}

// Response returns the accumulated response once the stream completed.
func (s *StreamParser) Response() (*llm.Response, error) {
	if !s.done {
		return nil, &llm.APIError{Provider: s.provider, StatusCode: 200, Message: llm.ErrStreamIncomplete.Error(), Retryable: true}
	}
	return convert(s.resp), nil
}
