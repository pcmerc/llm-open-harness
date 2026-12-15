package server

import (
	"context"
	"fmt"
	"log/slog"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/chat"
	"github.com/pcmerc/llm-open-harness/internal/imagegen"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
)

// setupImages turns on image generation in Chat when images is configured.
func (s *Server) setupImages() {
	ic := s.Cfg.Images
	if !ic.On() || s.Chat == nil || s.Chat.Images != nil || s.Cfg.Chat.Disabled {
		return
	}
	c, err := imagegen.New(context.Background(), s.Cfg)
	if err != nil {
		// The error names settings, never a key's value.
		slog.Error("images can't be used; image generation is off", "err", err)
		return
	}
	s.Chat.Images = chat.NewImageGen(c, ic, func(ctx context.Context, text string) string { return s.guard().Text(ctx, text) })
}

// imageSettings tells the web UI what image generation offers a user.
func (s *Server) imageSettings(role string) map[string]any {
	g := s.Chat.Images
	if g == nil || g.Refusal(role, false) != "" {
		return map[string]any{"enabled": false}
	}
	return map[string]any{
		"enabled":       true,
		"model":         g.Client.Model,
		"local":         g.Client.Local,
		"sizes":         g.Cfg.Sizes,
		"max_images":    g.Cfg.MaxImages,
		"max_chars":     g.Cfg.MaxPromptChars,
		"not_for_local": !g.Client.Local && !g.Cfg.CloudForLocal,
	}
}

// imageInput is what a message or regeneration sent with the Image
// button asks for.
type imageInput struct {
	Image      bool   `json:"image"`
	ImageSize  string `json:"image_size"`
	ImageCount int    `json:"image_count"`
}

// checkImage reports why an Image-button request can't be made, with its
// HTTP status, or 0 when it can.
func (s *Server) checkImage(in imageInput, role string, m registry.Model, text string, files int) (int, string) {
	if !in.Image {
		if in.ImageSize != "" || in.ImageCount != 0 {
			return 400, "image_size and image_count go with image: true"
		}
		return 0, ""
	}
	g := s.Chat.Images
	if why := g.Refusal(role, m.Local); why != "" {
		return 403, "Image generation is off: " + why
	}
	switch {
	case files > 0:
		return 400, "the image model takes text only; remove the files"
	case strings.TrimSpace(text) == "":
		return 400, "describe the image to make"
	case len([]rune(text)) > g.Cfg.MaxPromptChars:
		return 400, fmt.Sprintf("image prompts are limited to %d characters", g.Cfg.MaxPromptChars)
	case in.ImageCount < 0 || in.ImageCount > g.Cfg.MaxImages:
		return 400, fmt.Sprintf("image_count must be 1-%d", g.Cfg.MaxImages)
	}
	if _, _, ok := g.Size(in.ImageSize); !ok {
		return 400, "image_size must be one of " + strings.Join(g.Cfg.Sizes, ", ")
	}
	return 0, ""
}
