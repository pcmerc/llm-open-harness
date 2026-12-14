package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/agent"
	"github.com/pcmerc/llm-open-harness/internal/archive"
	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Files attached to a coding-session message are files in its workspace
// (uploaded with the composer's paper clip, or already there). The agent can
// work on them with its tools; the message also gives the model what it
// can't read with them: a document's text, a picture (or, for models that
// can't see, a vision model's description of it).

// maxAttachedDocChars bounds the text of one attached document in the
// message. Longer text is cut; the file stays in the workspace.
const maxAttachedDocChars = 100_000

// attachError is a problem with an attached file, shown to the user.
type attachError struct{ msg string }

func (e *attachError) Error() string { return e.msg }

// sessionAttachments reads the attached workspace files of a message for
// model m: the blocks to add to the message and the cleaned paths.
func (s *Server) sessionAttachments(ctx context.Context, sess *store.Session, owner *store.User, m registry.Model, paths []string) ([]llm.ContentBlock, []string, error) {
	if max := s.Cfg.Chat.Attachments.MaxPerMessage; len(paths) > max {
		return nil, nil, &attachError{fmt.Sprintf("at most %d files per message", max)}
	}
	root, _, err := s.Runner.Workspace(sess.ID)
	if err != nil {
		return nil, nil, err
	}
	defer root.Close()
	var out []llm.ContentBlock
	var names []string
	seen := map[string]bool{}
	for _, raw := range paths {
		p, err := archive.CleanName(raw)
		if err != nil || p == "." {
			return nil, nil, &attachError{"attachments must be paths of files in the workspace"}
		}
		if seen[p] {
			continue
		}
		seen[p] = true
		f, err := root.Open(p)
		if err != nil {
			return nil, nil, &attachError{p + " isn't in the workspace"}
		}
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			f.Close()
			return nil, nil, &attachError{p + " isn't a file"}
		}
		limit := s.Cfg.Chat.Attachments.MaxBytes
		data, err := io.ReadAll(io.LimitReader(f, limit+1))
		f.Close()
		switch {
		case err != nil:
			return nil, nil, &attachError{p + " couldn't be read"}
		case int64(len(data)) > limit:
			return nil, nil, &attachError{fmt.Sprintf("%s is larger than %d MiB", p, limit>>20)}
		case len(data) == 0:
			return nil, nil, &attachError{p + " is empty"}
		}
		b, err := s.attachedBlock(ctx, sess, owner, m, p, data)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, b)
		names = append(names, p)
	}
	return out, names, nil
}

func (s *Server) attachedBlock(ctx context.Context, sess *store.Session, owner *store.User, m registry.Model, p string, data []byte) (llm.ContentBlock, error) {
	name := p[strings.LastIndex(p, "/")+1:]
	mt := agent.MediaType(data)
	kind := llm.MediaKind(mt)
	if kind != "" && slices.Contains(m.Media, kind) {
		// The model takes it itself; its bytes are read from the workspace
		// for each request, so they aren't stored in the conversation.
		return llm.ContentBlock{Type: llm.BlockMedia, MediaType: mt, MediaName: p}, nil
	}
	if kind == llm.MediaImage {
		if s.Chat == nil || !slices.Contains(s.Chat.Vision.Kinds(m), llm.MediaImage) {
			return llm.ContentBlock{}, &attachError{fmt.Sprintf("%s is a picture, and %s can't see pictures", p, m.Alias)}
		}
		text, usage, err := s.Chat.Vision.Picture(ctx, data, mt, name)
		_ = s.Store.AddSessionUsage(context.WithoutCancel(ctx), sess.ID, usage.InputTokens, usage.OutputTokens)
		_ = s.Store.RecordUsage(context.WithoutCancel(ctx), store.Used(owner.ID, s.Chat.Vision.Model.Alias, store.UsageCode, usage))
		if err != nil {
			return llm.ContentBlock{}, &attachError{"the vision model couldn't read " + p}
		}
		return llm.ContentBlock{Type: llm.BlockText, Text: fmt.Sprintf("<attached_picture path=%q described_by=\"vision model\">\n%s\n</attached_picture>",
			p, escapeAttached(text, "attached_picture"))}, nil
	}
	if mt != "application/pdf" && !docs.Looks(name, data[:min(len(data), 512)]) {
		// Code, data and other files: the agent reads them with its tools.
		return llm.ContentBlock{Type: llm.BlockText, Text: fmt.Sprintf("<attached_file path=%q>The user attached this workspace file; read it with your tools.</attached_file>", p)}, nil
	}
	res, err := s.readDocument(ctx, name, data)
	if err == nil && !docs.HasText(res.Text) {
		err = errors.New("no text found in this document (it may be scanned pages)")
	}
	if err != nil {
		return llm.ContentBlock{}, &attachError{"couldn't read " + p + ": " + err.Error()}
	}
	text, note := res.Text, ""
	if len([]rune(text)) > maxAttachedDocChars {
		text = string([]rune(text)[:maxAttachedDocChars])
		note = fmt.Sprintf(" truncated=\"first %d characters\"", maxAttachedDocChars)
	}
	pages := ""
	if res.Pages > 0 {
		pages = fmt.Sprintf(" pages=\"%d\"", res.Pages)
	}
	return llm.ContentBlock{Type: llm.BlockText, Text: fmt.Sprintf("<attached_document path=%q%s%s>\n%s\n</attached_document>",
		p, pages, note, escapeAttached(text, "attached_document"))}, nil
}

// escapeAttached keeps a closing tag in a file's text from ending its block.
func escapeAttached(s, tag string) string {
	return strings.ReplaceAll(s, "</"+tag, "<\\/"+tag)
}
