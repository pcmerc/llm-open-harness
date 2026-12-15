package chat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/imagegen"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ToolGenerateImage makes pictures with the image model.
const ToolGenerateImage = "generate_image"

// maxImageCallsPerTurn bounds generate_image calls in one answer.
const maxImageCallsPerTurn = 4

// imageSlots bounds image requests running at once on this server.
const imageSlots = 4

// ImageGen is image generation in Chat: the generate_image tool and the
// Image button (Request.Image).
type ImageGen struct {
	Client *imagegen.Client
	Cfg    config.Images
	// Guard applies the user's sensitive-data policy to a prompt (nil:
	// prompts go as written).
	Guard func(ctx context.Context, text string) string
	slots chan struct{}
}

// NewImageGen wraps a client for the runner.
func NewImageGen(c *imagegen.Client, cfg config.Images, guard func(context.Context, string) string) *ImageGen {
	return &ImageGen{Client: c, Cfg: cfg, Guard: guard, slots: make(chan struct{}, imageSlots)}
}

// ImageTurn records an answer the Image button made (Stored.Image).
type ImageTurn struct {
	Count   int    `json:"count"`
	Revised string `json:"revised,omitempty"`
}

// Refusal says why a user may not generate images in a chat whose model
// is local (localModel), or "" when they may.
func (g *ImageGen) Refusal(role string, localModel bool) string {
	switch {
	case g == nil || g.Client == nil:
		return "image generation is not set up on this server"
	case len(g.Cfg.AllowedRoles) > 0 && !slices.Contains(g.Cfg.AllowedRoles, role):
		return "your role can't generate images"
	case localModel && !g.Client.Local && !g.Cfg.CloudForLocal:
		return "image generation uses a cloud model, which isn't used for chats with a local model"
	}
	return ""
}

// Size returns the configured size s as width and height; "" is the
// first configured size.
func (g *ImageGen) Size(s string) (int, int, bool) {
	if s == "" {
		s = g.Cfg.Sizes[0]
	}
	if !slices.Contains(g.Cfg.Sizes, s) {
		return 0, 0, false
	}
	return config.Size(s)
}

func (g *ImageGen) acquire(ctx context.Context) error {
	select {
	case g.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (g *ImageGen) release() { <-g.slots }

// imageError is a generation failure with a message for the user.
type imageError struct{ msg string }

func (e *imageError) Error() string { return e.msg }

// generateImages makes images for req's answer, stores them as
// attachments of the answer and returns how many were made and the
// prompt the model used, when it revised it.
func (r *Runner) generateImages(ctx context.Context, req Request, st *turnState, send Emit, prompt, negative, size string, n int) (int, string, error) {
	g := r.Images
	if why := g.Refusal(req.User.Role, req.Model.Local); why != "" {
		return 0, "", &imageError{"Image generation is off: " + why + "."}
	}
	prompt = strings.TrimSpace(prompt)
	negative = strings.TrimSpace(negative)
	switch {
	case prompt == "":
		return 0, "", &imageError{"Describe the image to make."}
	case len([]rune(prompt)) > g.Cfg.MaxPromptChars || len([]rune(negative)) > g.Cfg.MaxPromptChars:
		return 0, "", &imageError{fmt.Sprintf("Image prompts are limited to %d characters.", g.Cfg.MaxPromptChars)}
	}
	w, h, ok := g.Size(size)
	if !ok {
		return 0, "", &imageError{"Size " + size + " isn't offered; use one of " + strings.Join(g.Cfg.Sizes, ", ") + "."}
	}
	n = min(max(n, 1), g.Cfg.MaxImages)
	if err := r.checkBudget(ctx, req.User.ID); err != nil {
		return 0, "", err
	}
	if g.Guard != nil {
		prompt, negative = g.Guard(ctx, prompt), g.Guard(ctx, negative)
	}
	if err := g.acquire(ctx); err != nil {
		return 0, "", err
	}
	res, err := g.Client.Generate(ctx, imagegen.Request{Prompt: prompt, Negative: negative, Width: w, Height: h, N: n})
	g.release()
	r.audit(ctx, req.User.ID, "chat.image.generate", req.Chat.ID, map[string]any{
		"backend": g.Client.Backend, "model": g.Client.Model, "size": fmt.Sprintf("%dx%d", w, h), "images": imageCount(res), "ok": err == nil,
	})
	if err != nil {
		if ctx.Err() != nil {
			return 0, "", context.Cause(ctx)
		}
		// Only the status reaches the log; a provider's answer can echo the prompt.
		slog.Warn("chat: image generation failed", "chat", req.Chat.ID, "backend", g.Client.Backend, "err", err)
		return 0, "", &imageError{imagegen.UserMessage(err)}
	}
	in, out := res.InputTokens, res.OutputTokens
	if in == 0 && out == 0 {
		in, out = len(prompt)/4+1, 1000*len(res.Images)
	}
	if err := r.Store.RecordUsage(context.WithoutCancel(ctx), store.UsageEvent{UserID: req.User.ID, Model: store.UsageImages, Source: store.UsageChat, Input: in, Output: out}); err != nil {
		slog.Warn("chat: record image usage", "err", err)
	}
	st.mu.Lock()
	msg := *st.msg
	st.mu.Unlock()
	var infos []AttachmentInfo
	revised := ""
	for i, im := range res.Images {
		a := &store.ChatAttachment{UserID: req.User.ID, Name: imageName(len(msg.Attachments)+1, im.MediaType), MediaType: im.MediaType, Data: im.Data}
		if err := r.Store.AddGeneratedChatAttachment(context.WithoutCancel(ctx), &msg, a); err != nil {
			return i, revised, err
		}
		infos = append(infos, AttachmentInfo{ID: a.ID, Name: a.Name, MediaType: a.MediaType, Size: a.Size})
		if revised == "" && im.RevisedPrompt != "" && im.RevisedPrompt != prompt {
			revised = firstLine(im.RevisedPrompt, 2000)
		}
	}
	st.mu.Lock()
	st.msg.Attachments = msg.Attachments
	st.images = append(st.images, infos...)
	all := slices.Clone(st.images)
	st.mu.Unlock()
	send("attachments", map[string]any{"message_id": msg.ID, "attachments": all})
	return len(res.Images), revised, nil
}

func imageCount(res *imagegen.Result) int {
	if res == nil {
		return 0
	}
	return len(res.Images)
}

func imageName(i int, mediaType string) string {
	ext := map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/webp": ".webp"}[mediaType]
	return fmt.Sprintf("image-%d%s", i, ext)
}

func imageSpec(cfg config.Images) llm.ToolSpec {
	type prop map[string]any
	props := map[string]prop{
		"prompt":          {"type": "string", "description": "A detailed description of the picture: subject, setting, style, composition, colors, lighting"},
		"negative_prompt": {"type": "string", "description": "Optional: what the picture should not show (ignored by some models)"},
		"size":            {"type": "string", "enum": cfg.Sizes, "description": "WIDTHxHEIGHT; default " + cfg.Sizes[0]},
	}
	if cfg.MaxImages > 1 {
		props["n"] = prop{"type": "integer", "minimum": 1, "maximum": cfg.MaxImages, "description": "How many pictures (default 1)"}
	}
	schema, _ := json.Marshal(map[string]any{"type": "object", "properties": props, "required": []string{"prompt"}, "additionalProperties": false})
	return llm.ToolSpec{
		Name: ToolGenerateImage,
		Description: "Make pictures from a text description with the image model, when the user asks for an image, drawing, photo, logo or illustration. " +
			"The pictures are shown to the user below your answer: don't write links or markdown images for them, and don't claim details you can't see. " +
			"Each call costs time and money, so make one call per request unless the user asks for variations.",
		InputSchema: schema,
	}
}

// imageTool runs generate_image.
func (t *toolCtx) imageTool(ctx context.Context, u llm.ContentBlock) llm.ContentBlock {
	if t.st == nil || t.r.Images == nil {
		return toolErr(u, "image generation is not available")
	}
	var in struct {
		Prompt   string `json:"prompt"`
		Negative string `json:"negative_prompt"`
		Size     string `json:"size"`
		N        int    `json:"n"`
	}
	if err := json.Unmarshal(u.ToolInput, &in); err != nil {
		return toolErr(u, "invalid input: "+err.Error())
	}
	if t.imageCalls >= maxImageCallsPerTurn {
		return toolErr(u, fmt.Sprintf("at most %d image requests can be made in one answer", maxImageCallsPerTurn))
	}
	t.imageCalls++
	n, revised, err := t.r.generateImages(ctx, t.req, t.st, t.send, in.Prompt, in.Negative, in.Size, in.N)
	var ie *imageError
	switch {
	case errors.As(err, &ie):
		return toolErr(u, ie.msg)
	case errors.Is(err, ErrBudget):
		return toolErr(u, "The user's daily token budget is used up, so no image was made.")
	case err != nil && n == 0:
		if ctx.Err() == nil {
			slog.Warn("chat: store generated image", "err", err)
		}
		return toolErr(u, "The image couldn't be made.")
	}
	out := fmt.Sprintf("Made %d image%s; the user sees %s below your answer.", n, plural(n), map[bool]string{true: "it", false: "them"}[n == 1])
	if revised != "" {
		out += "\nThe image model rewrote the prompt as: " + revised
	}
	return llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: u.ToolUseID, ToolOutput: out}
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// imageRun answers with the image model alone (the Image button): the
// user's message is the prompt.
func (r *Runner) imageRun(ctx context.Context, req Request, st *turnState, send Emit) error {
	if r.Images == nil {
		return errors.New("image generation is not available")
	}
	n, revised, err := r.generateImages(ctx, req, st, send, Decode(req.Parent.Content).Text, "", req.ImageSize, req.ImageCount)
	var ie *imageError
	if errors.As(err, &ie) {
		return ie
	}
	if n > 0 {
		st.mu.Lock()
		st.image = &ImageTurn{Count: n, Revised: revised}
		st.msg.Model = imageModelName(r.Images)
		st.dirty = true
		st.mu.Unlock()
	}
	return err
}

func imageModelName(g *ImageGen) string {
	if g.Client.Model != "" {
		return g.Client.Model
	}
	return g.Client.Backend
}

// imageNote stands in for an answer the Image button made, in later prompts.
func imageNote(it *ImageTurn) []llm.Message {
	text := fmt.Sprintf("(The image model made %d image%s from the message above; the user sees %s.)", it.Count, plural(it.Count), map[bool]string{true: "it", false: "them"}[it.Count == 1])
	return []llm.Message{llm.TextMessage(llm.RoleAssistant, text)}
}
