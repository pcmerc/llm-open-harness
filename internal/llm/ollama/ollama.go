// Package ollama implements Ollama's native /api/chat endpoint for local models.
package ollama

import (
	"context"
	"encoding/base64"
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
	// Images holds base64 images for vision models (user messages only).
	Images []string `json:"images,omitempty"`
	// Thinking is the reasoning of thinking models (read only; never sent).
	Thinking string `json:"thinking,omitempty"`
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
	Think    string         `json:"think,omitempty"` // reasoning effort for models that take one
	Options  map[string]any `json:"options,omitempty"`
}

type response struct {
	Message         message `json:"message"`
	Done            bool    `json:"done"`
	DoneReason      string  `json:"done_reason"`
	PromptEvalCount int     `json:"prompt_eval_count"`
	EvalCount       int     `json:"eval_count"`
	Error           string  `json:"error"`
}

func buildRequest(req llm.Request) request {
	r := request{Model: req.Model, Stream: false, Think: req.Effort, Options: map[string]any{}}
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
		var images []string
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
			case llm.BlockMedia:
				// Ollama takes images only; other files become a note.
				if llm.MediaKind(b.MediaType) == llm.MediaImage {
					images = append(images, base64.StdEncoding.EncodeToString(b.MediaData))
				} else {
					if text.Len() > 0 {
						text.WriteString("\n")
					}
					text.WriteString(llm.MediaPlaceholder(b))
				}
			}
		}
		if text.Len() > 0 || len(images) > 0 {
			r.Messages = append(r.Messages, message{Role: "user", Content: text.String(), Images: images})
		}
	}

	return r
}

func (p *Provider) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	var resp response
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/api/chat", nil, buildRequest(req), &resp); err != nil {
		return nil, err
	}
	return convert(req, resp), nil
}

// Stream implements llm.Streamer (Ollama streams NDJSON).
func (p *Provider) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	body := buildRequest(req)
	body.Stream = true
	var final response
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
	err := llm.DoStream(ctx, p.client, p.name, p.baseURL+"/api/chat", nil, body, llm.NDJSON, func(_ string, line []byte) error {
		var chunk response
		if err := json.Unmarshal(line, &chunk); err != nil {
			return fmt.Errorf("%s: bad stream line: %w", p.name, err)
		}
		if chunk.Error != "" {
			return &llm.APIError{Provider: p.name, StatusCode: 200, Message: chunk.Error, Retryable: false}
		}
		if chunk.Message.Thinking != "" {
			if thought.Len()+len(chunk.Message.Thinking) > 4*llm.MaxThoughtBytes {
				return fmt.Errorf("%s: reasoning too long", p.name)
			}
			emit(chunk.Message.Thinking, "")
		}
		if chunk.Message.Content != "" {
			emit(think.Write(chunk.Message.Content))
		}
		if len(final.Message.ToolCalls)+len(chunk.Message.ToolCalls) > 128 {
			return fmt.Errorf("%s: too many tool calls in stream", p.name)
		}
		final.Message.ToolCalls = append(final.Message.ToolCalls, chunk.Message.ToolCalls...)
		if chunk.Done {
			final.Done, final.DoneReason = true, chunk.DoneReason
			final.PromptEvalCount, final.EvalCount = chunk.PromptEvalCount, chunk.EvalCount
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !final.Done {
		return nil, &llm.APIError{Provider: p.name, StatusCode: 200, Message: llm.ErrStreamIncomplete.Error(), Retryable: true}
	}
	emit(think.Flush())
	final.Message.Content = text.String()
	final.Message.Thinking = strings.TrimSpace(thought.String())
	return convert(req, final), nil
}

func convert(req llm.Request, resp response) *llm.Response {
	out := &llm.Response{Message: llm.Message{Role: llm.RoleAssistant}}
	// Older servers, and models run without "think", put the reasoning at
	// the start of the text in <think> tags.
	thought := resp.Message.Thinking
	if th, answer := llm.SplitThink(resp.Message.Content); th != "" || answer != resp.Message.Content {
		if thought != "" && th != "" {
			th = "\n\n" + th
		}
		thought, resp.Message.Content = thought+th, answer
	}
	if thought != "" {
		out.Message.Content = append(out.Message.Content, llm.ThoughtBlock(thought))
	}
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
	return out
}

// ListModels returns the models pulled on the server (GET /api/tags).
func (p *Provider) ListModels(ctx context.Context) ([]string, error) {
	var out struct {
		Models []struct {
			Name string `json:"name"`
		} `json:"models"`
	}
	if err := llm.GetJSON(ctx, p.client, p.name, p.baseURL+"/api/tags", nil, &out); err != nil {
		return nil, err
	}
	ids := make([]string, 0, len(out.Models))
	for _, m := range out.Models {
		ids = append(ids, m.Name)
	}
	return ids, nil
}

type embedRequest struct {
	Model      string   `json:"model"`
	Input      []string `json:"input"`
	Dimensions int      `json:"dimensions,omitempty"`
}

type embedResponse struct {
	Embeddings      [][]float32 `json:"embeddings"`
	PromptEvalCount int         `json:"prompt_eval_count"`
}

// Embed calls Ollama's /api/embed.
func (p *Provider) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	var resp embedResponse
	body := embedRequest{Model: req.Model, Input: req.Texts, Dimensions: req.Dimensions}
	if err := llm.DoJSON(ctx, p.client, p.name, p.baseURL+"/api/embed", nil, body, &resp); err != nil {
		return nil, err
	}
	if err := llm.CheckVectors(p.name, len(req.Texts), resp.Embeddings); err != nil {
		return nil, err
	}
	return &llm.EmbedResponse{Vectors: resp.Embeddings, InputTokens: resp.PromptEvalCount}, nil
}
