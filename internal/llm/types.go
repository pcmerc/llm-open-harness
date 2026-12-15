// Package llm defines the provider-neutral model interface used by the harness.
//
// Every backend (Anthropic, OpenAI-compatible, Ollama, Bedrock, Vertex,
// LangChain bridge) translates to and from these types so the agent loop
// never depends on a vendor wire format.
package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

// Role of a message author.
type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

// BlockType discriminates ContentBlock.
type BlockType string

const (
	BlockText       BlockType = "text"
	BlockToolUse    BlockType = "tool_use"
	BlockToolResult BlockType = "tool_result"
	// BlockReasoning is a provider's reasoning block (Claude's thinking and
	// redacted_thinking), kept so it can be sent back unchanged.
	BlockReasoning BlockType = "reasoning"
	// BlockMedia is an image or a PDF the user attached. It is only built
	// for a request (the bytes are not stored in message content) and only
	// in user messages.
	BlockMedia BlockType = "media"
)

// Kinds of media a model accepts (models[].attachments).
const (
	MediaImage = "image"
	MediaPDF   = "pdf"
)

// MediaKind returns MediaImage or MediaPDF for a supported media type, or "".
func MediaKind(mediaType string) string {
	switch mediaType {
	case "image/png", "image/jpeg", "image/gif", "image/webp":
		return MediaImage
	case "application/pdf":
		return MediaPDF
	}
	return ""
}

// MediaPlaceholder is the text an adapter sends instead of media it can't
// pass to its API.
func MediaPlaceholder(b ContentBlock) string {
	return fmt.Sprintf("[attached file %q (%s) can't be shown to this model]", b.MediaName, b.MediaType)
}

// ReasoningAnthropic marks reasoning in the Messages API format, as returned
// by the Claude API and Vertex AI. Other adapters don't send it.
const ReasoningAnthropic = "anthropic"

// ReasoningBedrock marks a Bedrock Converse reasoningContent value (Claude
// on Bedrock): signed reasoning text or redacted content.
const ReasoningBedrock = "bedrock-converse"

// ContentBlock is one part of a message.
type ContentBlock struct {
	Type BlockType `json:"type"`

	// Text block.
	Text string `json:"text,omitempty"`

	// Tool use (assistant -> harness).
	ToolUseID string          `json:"tool_use_id,omitempty"`
	ToolName  string          `json:"tool_name,omitempty"`
	ToolInput json.RawMessage `json:"tool_input,omitempty"`

	// Tool result (harness -> assistant). ToolUseID links back to the call.
	ToolOutput string `json:"tool_output,omitempty"`
	IsError    bool   `json:"is_error,omitempty"`

	// Reasoning (assistant). Raw is the provider's block exactly as
	// returned: its signature binds it to the conversation, so it is replayed
	// byte for byte and never edited. Format says which adapters may send it.
	ReasoningFormat string          `json:"reasoning_format,omitempty"`
	ReasoningRaw    json.RawMessage `json:"reasoning_raw,omitempty"`
	// ReasoningContext fingerprints the request prefix the block was produced
	// under (provider, system prompt, tools, summary); set by the agent.
	ReasoningContext string `json:"reasoning_context,omitempty"`

	// Media (user). MediaType is one MediaKind accepts.
	MediaType string `json:"media_type,omitempty"`
	MediaName string `json:"media_name,omitempty"`
	MediaData []byte `json:"media_data,omitempty"`
}

// Message is a single conversational turn.
type Message struct {
	Role    Role           `json:"role"`
	Content []ContentBlock `json:"content"`
}

// TextMessage builds a single-text-block message.
func TextMessage(role Role, text string) Message {
	return Message{Role: role, Content: []ContentBlock{{Type: BlockText, Text: text}}}
}

// Text concatenates all text blocks in the message.
func (m Message) Text() string {
	var s string
	for _, b := range m.Content {
		if b.Type == BlockText {
			s += b.Text
		}
	}
	return s
}

// ToolUses returns all tool-use blocks.
func (m Message) ToolUses() []ContentBlock {
	var out []ContentBlock
	for _, b := range m.Content {
		if b.Type == BlockToolUse {
			out = append(out, b)
		}
	}
	return out
}

// WithoutReasoning returns the blocks other than reasoning blocks.
func WithoutReasoning(blocks []ContentBlock) []ContentBlock {
	out := make([]ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type != BlockReasoning {
			out = append(out, b)
		}
	}
	return out
}

// StripReasoning returns msgs with every reasoning block removed.
func StripReasoning(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, Message{Role: m.Role, Content: WithoutReasoning(m.Content)})
	}
	return out
}

// HasReasoning reports whether any message carries a reasoning block.
func HasReasoning(msgs []Message) bool {
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == BlockReasoning {
				return true
			}
		}
	}
	return false
}

// ReasoningRejected reports a provider refusing a replayed reasoning block,
// e.g. "Invalid `signature` in `thinking` block": the history it was bound
// to changed, or it came from another account. Such a 400 comes before any
// output, so retrying is safe.
func ReasoningRejected(err error) bool {
	var ae *APIError
	if !errors.As(err, &ae) || ae.StatusCode != 400 {
		return false
	}
	m := strings.ToLower(ae.Message)
	return (strings.Contains(m, "thinking") || strings.Contains(m, "reasoning")) && strings.Contains(m, "signature")
}

// RecoverReasoning runs call, and if the provider rejects a replayed
// reasoning block, retries once without any reasoning blocks: the documented
// recovery, where the turn proceeds without the earlier reasoning. The agent
// avoids the edits that cause it, so this is a safety net.
func RecoverReasoning(provider string, req Request, call func(Request) (*Response, error)) (*Response, error) {
	resp, err := call(req)
	if err == nil || !ReasoningRejected(err) || !HasReasoning(req.Messages) {
		return resp, err
	}
	slog.Warn("provider rejected replayed reasoning blocks; retrying without them", "provider", provider)
	req.Messages = StripReasoning(req.Messages)
	return call(req)
}

// ToolSpec describes a tool to the model. InputSchema is JSON Schema.
type ToolSpec struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
}

// Request is a provider-neutral completion request.
type Request struct {
	Model       string
	System      string
	Messages    []Message
	Tools       []ToolSpec
	MaxTokens   int
	Temperature *float64
	// PromptCache asks providers with explicit caching (Anthropic, Bedrock)
	// to mark cache breakpoints. Providers with automatic caching ignore it.
	PromptCache bool
	// Effort is the reasoning effort level, already checked against the
	// model's configured levels. Empty leaves the provider's default.
	Effort string
}

// StopReason explains why generation ended.
type StopReason string

const (
	StopEndTurn   StopReason = "end_turn"
	StopToolUse   StopReason = "tool_use"
	StopMaxTokens StopReason = "max_tokens"
	StopOther     StopReason = "other"
)

// Usage reports token consumption.
type Usage struct {
	// InputTokens is the whole prompt, cached or not, normalized across
	// providers so budgets count the same thing everywhere.
	InputTokens  int `json:"input_tokens"`
	OutputTokens int `json:"output_tokens"`
	// Prompt-cache breakdown of InputTokens, when the provider reports it.
	CacheReadTokens  int `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens int `json:"cache_write_tokens,omitempty"`
}

// Response is a provider-neutral completion response.
type Response struct {
	Message    Message
	StopReason StopReason
	Usage      Usage
	// Fallback is the alias of the model that answered when the one asked
	// for had an outage (see models[].fallbacks); empty otherwise.
	Fallback string
}

// ModelOr is the alias of the model that answered: the fallback's, or
// alias when the model asked for answered itself.
func (r *Response) ModelOr(alias string) string {
	if r != nil && r.Fallback != "" {
		return r.Fallback
	}
	return alias
}

// Provider is implemented by every model backend.
type Provider interface {
	// Name is the configured provider name (e.g. "claude", "local-llama").
	Name() string
	// Complete performs one non-streaming completion.
	Complete(ctx context.Context, req Request) (*Response, error)
}

// ModelLister is implemented by providers that can list the models their
// server offers (OpenAI-compatible /models, Ollama /api/tags).
type ModelLister interface {
	ListModels(ctx context.Context) ([]string, error)
}

// APIError is a backend error with retry classification.
type APIError struct {
	Provider   string
	StatusCode int
	Message    string
	Retryable  bool
	RetryAfter time.Duration
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s: HTTP %d: %s", e.Provider, e.StatusCode, e.Message)
}

// IsRetryable reports whether err is a transient provider error.
func IsRetryable(err error) bool {
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.Retryable
	}
	return false
}

// ClassifyStatus marks the HTTP statuses that are safe to retry.
func ClassifyStatus(code int) bool {
	return code == 408 || code == 409 || code == 425 || code == 429 || code >= 500
}
