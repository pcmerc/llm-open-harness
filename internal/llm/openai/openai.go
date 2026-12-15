// Package openai implements the OpenAI Chat Completions API, which is also
// spoken by vLLM, llama.cpp server, LM Studio, LocalAI, Text Generation
// Inference, SGLang, OpenRouter, Together, Groq and Google Vertex AI's
// OpenAI-compatible endpoint.
//
// Reasoning that local servers return separately (reasoning_content, or
// reasoning) or at the start of the text in <think> tags becomes a
// llm.BlockThought block, which is never sent back.
package openai

import (
	"context"
	"encoding/base64"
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
	// NoStreamUsage leaves out stream_options.include_usage, which a few
	// servers reject. Token usage is then not reported for streamed calls.
	NoStreamUsage bool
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
	Role string `json:"role"`
	// Content is a *string, or []contentPart for a user message with media.
	Content    any        `json:"content"`
	ToolCalls  []toolCall `json:"tool_calls,omitempty"`
	ToolCallID string     `json:"tool_call_id,omitempty"`
	// Reasoning as returned by vLLM, llama.cpp, SGLang and DeepSeek
	// (reasoning_content) or LM Studio and OpenRouter (reasoning). Read
	// only: never sent back.
	ReasoningContent *string `json:"reasoning_content,omitempty"`
	Reasoning        *string `json:"reasoning,omitempty"`
}

// reasoningText returns whichever reasoning field a server filled in.
func reasoningText(rc, r *string) string {
	if rc != nil && *rc != "" {
		return *rc
	}
	if r != nil {
		return *r
	}
	return ""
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

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type request struct {
	Model         string         `json:"model"`
	Messages      []message      `json:"messages"`
	Tools         []tool         `json:"tools,omitempty"`
	MaxTokens     int            `json:"max_tokens,omitempty"`
	Temperature   *float64       `json:"temperature,omitempty"`
	ReasonEffort  string         `json:"reasoning_effort,omitempty"`
	Stream        bool           `json:"stream,omitempty"`
	StreamOptions *streamOptions `json:"stream_options,omitempty"`
}

type usage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
}

func (u usage) neutral() llm.Usage {
	// OpenAI caches automatically; prompt_tokens already includes cached ones.
	return llm.Usage{InputTokens: u.PromptTokens, OutputTokens: u.CompletionTokens, CacheReadTokens: u.PromptTokensDetails.CachedTokens}
}

type response struct {
	Choices []struct {
		Message      respMessage `json:"message"`
		FinishReason string      `json:"finish_reason"`
	} `json:"choices"`
	Usage usage `json:"usage"`
}

// respMessage is a message in a response; its content is always text.
type respMessage struct {
	Content          *string    `json:"content"`
	ToolCalls        []toolCall `json:"tool_calls,omitempty"`
	ReasoningContent *string    `json:"reasoning_content,omitempty"`
	Reasoning        *string    `json:"reasoning,omitempty"`
}

func strp(s string) *string { return &s }

// contentPart is one part of a multi-part user message.
type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
	File     *filePart `json:"file,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type filePart struct {
	Filename string `json:"filename"`
	FileData string `json:"file_data"`
}

func dataURL(b llm.ContentBlock) string {
	return "data:" + b.MediaType + ";base64," + base64.StdEncoding.EncodeToString(b.MediaData)
}

// mediaPart converts an attached image (image_url) or PDF (file).
func mediaPart(b llm.ContentBlock) contentPart {
	switch llm.MediaKind(b.MediaType) {
	case llm.MediaImage:
		return contentPart{Type: "image_url", ImageURL: &imageURL{URL: dataURL(b)}}
	case llm.MediaPDF:
		return contentPart{Type: "file", File: &filePart{Filename: b.MediaName, FileData: dataURL(b)}}
	}
	return contentPart{Type: "text", Text: llm.MediaPlaceholder(b)}
}

func buildRequest(req llm.Request) request {
	r := request{Model: req.Model, MaxTokens: req.MaxTokens, Temperature: req.Temperature, ReasonEffort: req.Effort}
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
			// With media the user message is a list of parts.
			var text strings.Builder
			var parts []contentPart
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
				case llm.BlockMedia:
					parts = append(parts, mediaPart(b))
				}
			}
			switch {
			case len(parts) > 0:
				if text.Len() > 0 {
					parts = append([]contentPart{{Type: "text", Text: text.String()}}, parts...)
				}
				r.Messages = append(r.Messages, message{Role: "user", Content: parts})
			case text.Len() > 0:
				r.Messages = append(r.Messages, message{Role: "user", Content: strp(text.String())})
			}
		}
	}
	return r
}

func (p *Provider) authHeaders(ctx context.Context) (map[string]string, error) {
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
	return headers, nil
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	headers, err := p.authHeaders(ctx)
	if err != nil {
		return nil, err
	}
	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/chat/completions", headers, buildRequest(req), &resp); err != nil {
		return nil, err
	}
	if len(resp.Choices) == 0 {
		return nil, &llm.APIError{Provider: p.name, StatusCode: 200, Message: "no choices in response", Retryable: true}
	}
	ch := resp.Choices[0]
	text := ""
	if ch.Message.Content != nil {
		text = *ch.Message.Content
	}
	thought := reasoningText(ch.Message.ReasoningContent, ch.Message.Reasoning)
	if th, answer := llm.SplitThink(text); th != "" || answer != text {
		thought, text = joinThought(thought, th), answer
	}
	return finish(thought, text, ch.Message.ToolCalls, ch.FinishReason, resp.Usage), nil
}

func joinThought(a, b string) string {
	if a == "" || b == "" {
		return a + b
	}
	return a + "\n\n" + b
}

// maxToolCalls bounds how many tool calls one streamed response may create.
const maxToolCalls = 128

// Stream implements llm.Streamer.
func (p *Provider) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	headers, err := p.authHeaders(ctx)
	if err != nil {
		return nil, err
	}
	body := buildRequest(req)
	body.Stream = true
	if !p.NoStreamUsage {
		body.StreamOptions = &streamOptions{IncludeUsage: true}
	}

	var text, thought strings.Builder
	var think llm.ThinkSplitter
	emit := func(th, tx string) {
		if th == "" && tx == "" {
			return
		}
		thought.WriteString(th)
		text.WriteString(tx)
		fn(llm.Delta{Reasoning: th, Text: tx})
	}
	var calls []toolCall
	var finishReason string
	var u usage
	done := false
	err = llm.DoStream(ctx, p.client, p.name, p.baseURL+"/chat/completions", headers, body, llm.SSE, func(_ string, data []byte) error {
		if string(data) == "[DONE]" {
			done = true
			return nil
		}
		var chunk struct {
			Choices []struct {
				Delta struct {
					Content          *string `json:"content"`
					ReasoningContent *string `json:"reasoning_content"`
					Reasoning        *string `json:"reasoning"`
					ToolCalls        []struct {
						Index    int    `json:"index"`
						ID       string `json:"id"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *usage `json:"usage"`
			Error *struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(data, &chunk); err != nil {
			return fmt.Errorf("%s: bad stream chunk: %w", p.name, err)
		}
		if chunk.Error != nil {
			return &llm.APIError{Provider: p.name, StatusCode: 200, Message: chunk.Error.Message, Retryable: true}
		}
		if chunk.Usage != nil {
			u = *chunk.Usage
		}
		if len(chunk.Choices) == 0 {
			return nil
		}
		ch := chunk.Choices[0]
		if r := reasoningText(ch.Delta.ReasoningContent, ch.Delta.Reasoning); r != "" {
			if thought.Len()+len(r) > 4*llm.MaxThoughtBytes {
				return fmt.Errorf("%s: reasoning too long", p.name)
			}
			emit(r, "")
		}
		if ch.Delta.Content != nil && *ch.Delta.Content != "" {
			emit(think.Write(*ch.Delta.Content))
		}
		for _, tc := range ch.Delta.ToolCalls {
			if tc.Index < 0 || tc.Index >= maxToolCalls || tc.Index > len(calls) {
				return fmt.Errorf("%s: bad tool call index %d in stream", p.name, tc.Index)
			}
			if tc.Index == len(calls) {
				calls = append(calls, toolCall{Type: "function"})
			}
			c := &calls[tc.Index]
			if tc.ID != "" {
				c.ID = tc.ID
			}
			c.Function.Name += tc.Function.Name
			c.Function.Arguments += tc.Function.Arguments
		}
		if ch.FinishReason != nil && *ch.FinishReason != "" {
			finishReason = *ch.FinishReason
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !done && finishReason == "" {
		return nil, &llm.APIError{Provider: p.name, StatusCode: 200, Message: llm.ErrStreamIncomplete.Error(), Retryable: true}
	}
	emit(think.Flush())
	return finish(strings.TrimSpace(thought.String()), text.String(), calls, finishReason, u), nil
}

func finish(thought, text string, calls []toolCall, finishReason string, u usage) *llm.Response {
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	if thought != "" {
		out.Message.Content = append(out.Message.Content, llm.ThoughtBlock(thought))
	}
	if text != "" {
		out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockText, Text: text})
	}
	for i, tc := range calls {
		id := tc.ID
		if id == "" {
			id = fmt.Sprintf("call_%d", i)
		}
		args := json.RawMessage(tc.Function.Arguments)
		if len(args) == 0 {
			args = json.RawMessage(`{}`)
		} else if !json.Valid(args) {
			// Keep malformed args as a JSON string so the tool layer reports a clean error.
			b, _ := json.Marshal(tc.Function.Arguments)
			args = b
		}
		out.Message.Content = append(out.Message.Content, llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: id, ToolName: tc.Function.Name, ToolInput: args})
	}
	switch finishReason {
	case "tool_calls", "function_call":
		out.StopReason = llm.StopToolUse
	case "length":
		out.StopReason = llm.StopMaxTokens
	case "stop", "":
		out.StopReason = llm.StopEndTurn
		if len(calls) > 0 {
			out.StopReason = llm.StopToolUse
		}
	default:
		out.StopReason = llm.StopOther
	}
	out.Usage = u.neutral()
	return out
}

// ListModels returns the model ids the server offers (GET /models).
func (p *Provider) ListModels(ctx context.Context) ([]string, error) {
	headers, err := p.authHeaders(ctx)
	if err != nil {
		return nil, err
	}
	var out struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := llm.GetJSON(ctx, p.client, p.name, p.baseURL+"/models", headers, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		ids = append(ids, m.ID)
	}
	return ids, nil
}

type embedRequest struct {
	Model          string   `json:"model"`
	Input          []string `json:"input"`
	EncodingFormat string   `json:"encoding_format"`
	Dimensions     int      `json:"dimensions,omitempty"`
}

type embedResponse struct {
	Data []struct {
		Index     int       `json:"index"`
		Embedding []float32 `json:"embedding"`
	} `json:"data"`
	Usage struct {
		PromptTokens int `json:"prompt_tokens"`
	} `json:"usage"`
}

// Embed calls /embeddings (OpenAI, Azure, vLLM, LM Studio, llama.cpp, TEI,
// LocalAI and other OpenAI-compatible servers).
func (p *Provider) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	headers, err := p.authHeaders(ctx)
	if err != nil {
		return nil, err
	}
	var resp embedResponse
	body := embedRequest{Model: req.Model, Input: req.Texts, EncodingFormat: "float", Dimensions: req.Dimensions}
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/embeddings", headers, body, &resp); err != nil {
		return nil, err
	}
	out := make([][]float32, len(req.Texts))
	for _, d := range resp.Data {
		if d.Index < 0 || d.Index >= len(out) || out[d.Index] != nil {
			return nil, fmt.Errorf("%s: embedding index %d out of range", p.name, d.Index)
		}
		out[d.Index] = d.Embedding
	}
	if err := llm.CheckVectors(p.name, len(req.Texts), out); err != nil {
		return nil, err
	}
	return &llm.EmbedResponse{Vectors: out, InputTokens: resp.Usage.PromptTokens}, nil
}
