package imagegen

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm/bedrock"
	"github.com/pcmerc/llm-open-harness/internal/llm/vertex"
)

// call sends one request and decodes a JSON answer of at most limit
// bytes into out (when out is set) or returns the raw body.
func call(ctx context.Context, c *http.Client, provider, method, u, auth string, body any, out any, limit int64) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		buf, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(buf)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if auth != "" {
		req.Header.Set("Authorization", auth)
	}
	resp, err := c.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("image model %s: %w", provider, ErrUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		// The body is not read: it can echo the prompt.
		return nil, &StatusError{Provider: provider, Code: resp.StatusCode}
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("image model %s: %w", provider, ErrUnavailable)
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("image model %s: answer too large: %w", provider, ErrUnavailable)
	}
	if out != nil {
		if err := json.Unmarshal(data, out); err != nil {
			return nil, fmt.Errorf("image model %s: unreadable answer: %w", provider, ErrUnavailable)
		}
	}
	return data, nil
}

// jsonLimit is the most JSON a request for n base64 images may return.
func jsonLimit(n int, maxBytes int64) int64 { return int64(n)*(maxBytes*4/3+4) + 1<<20 }

// ---- OpenAI Images API ----

type openAI struct {
	name, base, key, model string
	http                   *http.Client
	maxBytes               int64
}

func (o *openAI) generate(ctx context.Context, req Request) (*Result, error) {
	body := map[string]any{"model": o.model, "prompt": req.Prompt, "n": req.N, "size": fmt.Sprintf("%dx%d", req.Width, req.Height)}
	// gpt-image models always answer in base64 and reject the field.
	if !strings.HasPrefix(o.model, "gpt-image") {
		body["response_format"] = "b64_json"
	}
	var resp struct {
		Data []struct {
			B64           string `json:"b64_json"`
			URL           string `json:"url"`
			RevisedPrompt string `json:"revised_prompt"`
		} `json:"data"`
		Usage struct {
			InputTokens  int `json:"input_tokens"`
			OutputTokens int `json:"output_tokens"`
		} `json:"usage"`
	}
	auth := ""
	if o.key != "" {
		auth = "Bearer " + o.key
	}
	if _, err := call(ctx, o.http, o.name, http.MethodPost, o.base+"/images/generations", auth, body, &resp, jsonLimit(req.N, o.maxBytes)); err != nil {
		return nil, err
	}
	out := &Result{InputTokens: resp.Usage.InputTokens, OutputTokens: resp.Usage.OutputTokens}
	for _, d := range resp.Data {
		if d.B64 == "" {
			// A URL is never fetched: it could point anywhere.
			return nil, fmt.Errorf("image model %s answered with a link instead of image data: %w", o.name, ErrUnavailable)
		}
		b, err := decodeB64(d.B64, o.maxBytes)
		if err != nil {
			return nil, err
		}
		out.Images = append(out.Images, Image{Data: b, RevisedPrompt: d.RevisedPrompt})
	}
	return out, nil
}

// ---- Stable Diffusion WebUI (AUTOMATIC1111, Forge, SD.Next) ----

type sdWebUI struct {
	name, base, auth, model string
	steps                   int
	http                    *http.Client
	maxBytes                int64
}

func (s *sdWebUI) generate(ctx context.Context, req Request) (*Result, error) {
	body := map[string]any{
		"prompt": req.Prompt, "negative_prompt": req.Negative, "width": req.Width, "height": req.Height,
		"batch_size": req.N, "n_iter": 1, "send_images": true, "save_images": false, "seed": -1,
	}
	if s.steps > 0 {
		body["steps"] = s.steps
	}
	if s.model != "" {
		body["override_settings"] = map[string]any{"sd_model_checkpoint": s.model}
		body["override_settings_restore_afterwards"] = true
	}
	var resp struct {
		Images []string `json:"images"`
	}
	if _, err := call(ctx, s.http, s.name, http.MethodPost, s.base+"/sdapi/v1/txt2img", s.auth, body, &resp, jsonLimit(req.N+2, s.maxBytes)); err != nil {
		return nil, err
	}
	out := &Result{}
	for _, im := range resp.Images {
		if len(out.Images) == req.N {
			break
		}
		b, err := decodeB64(im, s.maxBytes)
		if err != nil {
			return nil, err
		}
		out.Images = append(out.Images, Image{Data: b})
	}
	return out, nil
}

// ---- ComfyUI ----

type comfyUI struct {
	name, base, auth, model string
	workflow                map[string]any
	http                    *http.Client
	maxBytes                int64
}

// fill returns the workflow with its placeholders replaced. A value that
// is exactly one numeric placeholder becomes a number; text is replaced
// inside the decoded string, so a prompt can't change the JSON around it.
func (c *comfyUI) fill(req Request) map[string]any {
	text := map[string]string{
		"prompt": req.Prompt, "negative_prompt": req.Negative, "model": c.model,
		"width": strconv.Itoa(req.Width), "height": strconv.Itoa(req.Height),
		"seed": strconv.FormatInt(seed(), 10), "batch_size": strconv.Itoa(req.N),
	}
	nums := map[string]bool{"width": true, "height": true, "seed": true, "batch_size": true}
	var walk func(v any) any
	walk = func(v any) any {
		switch t := v.(type) {
		case map[string]any:
			m := make(map[string]any, len(t))
			for k, x := range t {
				m[k] = walk(x)
			}
			return m
		case []any:
			a := make([]any, len(t))
			for i, x := range t {
				a[i] = walk(x)
			}
			return a
		case string:
			if name, ok := strings.CutPrefix(t, "{{"); ok {
				if name, ok = strings.CutSuffix(name, "}}"); ok && nums[name] {
					n, _ := strconv.ParseInt(text[name], 10, 64)
					return n
				}
			}
			// One pass, so a value can't bring in another placeholder.
			var b strings.Builder
			rest := t
			for {
				i := strings.Index(rest, "{{")
				if i < 0 {
					break
				}
				j := strings.Index(rest[i:], "}}")
				if j < 0 {
					break
				}
				b.WriteString(rest[:i])
				b.WriteString(text[rest[i+2:i+j]])
				rest = rest[i+j+2:]
			}
			b.WriteString(rest)
			return b.String()
		}
		return v
	}
	return walk(c.workflow).(map[string]any)
}

type comfyFile struct {
	Filename  string `json:"filename"`
	Subfolder string `json:"subfolder"`
	Type      string `json:"type"`
}

func (c *comfyUI) generate(ctx context.Context, req Request) (*Result, error) {
	var id [16]byte
	_, _ = rand.Read(id[:])
	var queued struct {
		PromptID string `json:"prompt_id"`
	}
	body := map[string]any{"prompt": c.fill(req), "client_id": hex.EncodeToString(id[:])}
	if _, err := call(ctx, c.http, c.name, http.MethodPost, c.base+"/prompt", c.auth, body, &queued, 1<<20); err != nil {
		return nil, err
	}
	if queued.PromptID == "" || len(queued.PromptID) > 128 {
		return nil, fmt.Errorf("image model %s: no prompt id: %w", c.name, ErrUnavailable)
	}
	files, err := c.wait(ctx, queued.PromptID)
	if err != nil {
		return nil, err
	}
	out := &Result{}
	for _, f := range files {
		if len(out.Images) == req.N {
			break
		}
		q := url.Values{"filename": {f.Filename}, "subfolder": {f.Subfolder}, "type": {f.Type}}
		data, err := call(ctx, c.http, c.name, http.MethodGet, c.base+"/view?"+q.Encode(), c.auth, nil, nil, c.maxBytes)
		if err != nil {
			return nil, err
		}
		out.Images = append(out.Images, Image{Data: data})
	}
	return out, nil
}

// wait polls the prompt's history until it finished, and lists its images
// (saved ones first, then previews).
func (c *comfyUI) wait(ctx context.Context, promptID string) ([]comfyFile, error) {
	t := time.NewTicker(pollInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-t.C:
		}
		var hist map[string]struct {
			Outputs map[string]struct {
				Images []comfyFile `json:"images"`
			} `json:"outputs"`
			Status struct {
				StatusStr string `json:"status_str"`
				Completed bool   `json:"completed"`
			} `json:"status"`
		}
		if _, err := call(ctx, c.http, c.name, http.MethodGet, c.base+"/history/"+url.PathEscape(promptID), c.auth, nil, &hist, 4<<20); err != nil {
			return nil, err
		}
		h, ok := hist[promptID]
		if !ok {
			continue // still queued or running
		}
		if h.Status.StatusStr == "error" {
			return nil, fmt.Errorf("image model %s: the workflow failed: %w", c.name, ErrUnavailable)
		}
		if !h.Status.Completed && h.Status.StatusStr != "success" {
			continue
		}
		var saved, previews []comfyFile
		for _, o := range h.Outputs {
			for _, f := range o.Images {
				if f.Filename == "" || strings.ContainsAny(f.Filename, "/\\") || strings.Contains(f.Subfolder, "..") {
					continue
				}
				switch f.Type {
				case "output":
					saved = append(saved, f)
				case "temp":
					previews = append(previews, f)
				}
			}
		}
		return append(saved, previews...), nil
	}
}

// ---- Amazon Bedrock ----

type invoker interface {
	Invoke(ctx context.Context, model string, body, out any) error
}

var _ invoker = (*bedrock.Provider)(nil)

type bedrockImages struct {
	name, model string
	inv         invoker
}

// stabilityRatios are the aspect ratios Stability models on Bedrock take.
var stabilityRatios = []string{"1:1", "16:9", "21:9", "2:3", "3:2", "4:5", "5:4", "9:16", "9:21"}

func (b *bedrockImages) generate(ctx context.Context, req Request) (*Result, error) {
	if strings.Contains(b.model, "stability.") {
		return b.stability(ctx, req)
	}
	// Amazon Titan Image Generator and Nova Canvas.
	limit := 1024
	if strings.Contains(b.model, "titan-image") {
		limit = 512
	}
	params := map[string]any{"text": truncate(req.Prompt, limit)}
	if req.Negative != "" {
		params["negativeText"] = truncate(req.Negative, limit)
	}
	body := map[string]any{
		"taskType":          "TEXT_IMAGE",
		"textToImageParams": params,
		"imageGenerationConfig": map[string]any{
			"numberOfImages": req.N, "width": req.Width, "height": req.Height, "seed": seed() % 858993459,
		},
	}
	var resp struct {
		Images []string `json:"images"`
		Error  string   `json:"error"`
	}
	if err := b.inv.Invoke(ctx, b.model, body, &resp); err != nil {
		return nil, sanitize(b.name, err)
	}
	if resp.Error != "" {
		return nil, fmt.Errorf("image model %s: %w", b.name, ErrRejected)
	}
	out := &Result{}
	for _, s := range resp.Images {
		d, err := decodeB64(s, 50<<20)
		if err != nil {
			return nil, err
		}
		out.Images = append(out.Images, Image{Data: d})
	}
	return out, nil
}

func (b *bedrockImages) stability(ctx context.Context, req Request) (*Result, error) {
	out := &Result{}
	for range req.N {
		body := map[string]any{"prompt": truncate(req.Prompt, 10000), "aspect_ratio": aspect(req.Width, req.Height, stabilityRatios), "output_format": "png"}
		if req.Negative != "" {
			body["negative_prompt"] = truncate(req.Negative, 10000)
		}
		var resp struct {
			Images        []string  `json:"images"`
			FinishReasons []*string `json:"finish_reasons"`
		}
		if err := b.inv.Invoke(ctx, b.model, body, &resp); err != nil {
			return nil, sanitize(b.name, err)
		}
		for i, s := range resp.Images {
			if i < len(resp.FinishReasons) && resp.FinishReasons[i] != nil {
				return nil, fmt.Errorf("image model %s: %w", b.name, ErrRejected)
			}
			d, err := decodeB64(s, 50<<20)
			if err != nil {
				return nil, err
			}
			out.Images = append(out.Images, Image{Data: d})
		}
	}
	return out, nil
}

// ---- Vertex AI Imagen ----

type predictor interface {
	Predict(ctx context.Context, model string, body, out any) error
}

var _ predictor = (*vertex.Predictor)(nil)

type imagen struct {
	name, model string
	pred        predictor
}

// imagenRatios are the aspect ratios Imagen takes.
var imagenRatios = []string{"1:1", "3:4", "4:3", "9:16", "16:9"}

func (v *imagen) generate(ctx context.Context, req Request) (*Result, error) {
	params := map[string]any{"sampleCount": req.N, "aspectRatio": aspect(req.Width, req.Height, imagenRatios)}
	if req.Negative != "" && !strings.Contains(v.model, "imagen-4") {
		params["negativePrompt"] = req.Negative
	}
	body := map[string]any{"instances": []map[string]any{{"prompt": req.Prompt}}, "parameters": params}
	var resp struct {
		Predictions []struct {
			B64             string `json:"bytesBase64Encoded"`
			Prompt          string `json:"prompt"`
			RAIFilterReason string `json:"raiFilteredReason"`
		} `json:"predictions"`
	}
	if err := v.pred.Predict(ctx, v.model, body, &resp); err != nil {
		return nil, sanitize(v.name, err)
	}
	out := &Result{}
	for _, p := range resp.Predictions {
		if p.B64 == "" {
			continue // filtered
		}
		d, err := decodeB64(p.B64, 50<<20)
		if err != nil {
			return nil, err
		}
		out.Images = append(out.Images, Image{Data: d, RevisedPrompt: p.Prompt})
	}
	if len(out.Images) == 0 {
		return nil, fmt.Errorf("image model %s: %w", v.name, ErrRejected)
	}
	return out, nil
}

// UserMessage is what to tell a user about a generation error, without
// details from the provider.
func UserMessage(err error) string {
	switch {
	case errors.Is(err, ErrRejected):
		return "The image model declined this prompt (its content rules, or a size or prompt it doesn't take). Try rewording it."
	case errors.Is(err, context.DeadlineExceeded):
		return "The image model took too long to answer."
	default:
		return "The image model is unavailable right now. Try again later."
	}
}
