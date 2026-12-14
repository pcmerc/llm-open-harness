package chat

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// A Describer is a vision model that reads pictures and scanned PDF pages
// for chat models that can't take them, so text-only models (often local
// ones) can use them too. What it reads is stored with the file (sealed,
// like the file) and reused by later turns and other models.
type Describer struct {
	Model registry.Model
	// CloudForLocal lets a cloud describer read files from chats with a
	// local model. Without it, files sent to a local model stay local.
	CloudForLocal bool
	MaxPages      int           // scanned PDF pages read per file
	Timeout       time.Duration // per picture or page
	// Render returns a JPEG of one page (1-based) of a PDF; nil when
	// scanned PDFs aren't read.
	Render func(ctx context.Context, pdf []byte, page int) ([]byte, error)
}

// ToolReadFile names the "read by a vision model" line in an answer.
const ToolReadFile = "read_file"

const (
	// maxDescribedPerTurn bounds the files read for one answer; the rest
	// are read by later answers.
	maxDescribedPerTurn = 6
	// maxDescriptionTokens bounds one reading.
	maxDescriptionTokens = 4096
)

const (
	describePicture = "Describe this picture for someone who can't see it, so they can answer questions about it: " +
		"what it shows, how it is laid out, and every piece of readable text, copied exactly (tables as Markdown). " +
		"Give only the description, with no preamble."
	describePage = "This is page %d of a scanned document. Copy all of its text exactly, in reading order, keeping " +
		"headings, lists and tables (tables as Markdown). Describe any picture or chart in one sentence in square " +
		"brackets. Give only the page's content, with no preamble."
)

// Kinds lists the file kinds d reads for chat model m: those m can't take
// itself. None when d would be a cloud model reading a local chat's files
// without permission.
func (d *Describer) Kinds(m registry.Model) []string {
	if d == nil || d.Model.Provider == nil {
		return nil
	}
	if m.Local && !d.Model.Local && !d.CloudForLocal {
		return nil
	}
	var out []string
	if !slices.Contains(m.Media, llm.MediaImage) {
		out = append(out, llm.MediaImage)
	}
	if d.Render != nil && d.MaxPages > 0 && !slices.Contains(m.Media, llm.MediaPDF) {
		out = append(out, llm.MediaPDF)
	}
	return out
}

// look asks the vision model about one picture.
func (d *Describer) look(ctx context.Context, data []byte, mediaType, name, ask string) (string, llm.Usage, error) {
	ctx, cancel := context.WithTimeout(ctx, d.Timeout)
	defer cancel()
	maxTok := maxDescriptionTokens
	if d.Model.MaxTokens > 0 {
		maxTok = min(maxTok, d.Model.MaxTokens)
	}
	resp, err := d.Model.Provider.Complete(ctx, llm.Request{
		Model: d.Model.Model, MaxTokens: maxTok, Effort: d.Model.Effort(""),
		Messages: []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockMedia, MediaType: mediaType, MediaName: name, MediaData: data},
			{Type: llm.BlockText, Text: ask},
		}}},
	})
	if err != nil {
		return "", llm.Usage{}, err
	}
	text := strings.TrimSpace(resp.Message.Text())
	if text == "" {
		return "", resp.Usage, errors.New("the vision model gave no answer")
	}
	return text, resp.Usage, nil
}

// describe has the vision model read the pictures and scanned PDFs in the
// chat that the answering model can't take and that weren't read before.
// Each is shown as it is read and audited; the text is stored with the
// file, so history() gives it to the model like a document's.
func (r *Runner) describe(ctx context.Context, req Request, path []*store.ChatMessage, st *turnState, send Emit) []Source {
	kinds := r.Vision.Kinds(req.Model)
	if len(kinds) == 0 {
		return nil
	}
	var todo []*store.ChatAttachment
	for i := len(path) - 1; i >= 0; i-- { // newest first
		for _, id := range path[i].Attachments {
			if len(todo) == maxDescribedPerTurn {
				break
			}
			a, err := r.Store.GetChatAttachment(ctx, id)
			if err == nil && a.UserID == req.User.ID && a.Text == "" && slices.Contains(kinds, llm.MediaKind(a.MediaType)) {
				todo = append(todo, a)
			}
		}
	}
	var out []Source
	for i, a := range todo {
		if ctx.Err() != nil {
			break
		}
		s := Source{ID: fmt.Sprintf("file-%d", i+1), Kind: SourceFile, Title: a.Name}
		send("tool", Part{Type: "tool", ToolID: s.ID, Name: ToolReadFile, Content: a.Name, Status: "running"})
		text, pages, err := r.readFile(ctx, req, a, st)
		r.audit(ctx, req.User.ID, "chat.vision", req.Chat.ID, map[string]any{
			"model": r.Vision.Model.Alias, "kind": llm.MediaKind(a.MediaType), "pages": pages, "ok": err == nil})
		if err == nil {
			err = r.Store.SetChatAttachmentText(context.WithoutCancel(ctx), a.ID, text, store.TextFromVision, max(a.Pages, pages))
		}
		if err != nil {
			s.Error = visionErrorText(err)
		}
		send("tool", sourcePart(s))
		out = append(out, s)
	}
	return out
}

// readFile reads one picture, or the pages of a scanned PDF.
func (r *Runner) readFile(ctx context.Context, req Request, a *store.ChatAttachment, st *turnState) (string, int, error) {
	d := r.Vision
	count := func(u llm.Usage) {
		_ = r.Store.RecordUsage(context.WithoutCancel(ctx), store.Used(req.User.ID, d.Model.Alias, store.UsageChat, u))
		st.mu.Lock()
		st.msg.InputTokens += int64(u.InputTokens)
		st.msg.OutputTokens += int64(u.OutputTokens)
		st.mu.Unlock()
	}
	if err := r.checkBudget(ctx, req.User.ID); err != nil {
		return "", 0, err
	}
	if llm.MediaKind(a.MediaType) == llm.MediaImage {
		text, u, err := d.look(ctx, a.Data, a.MediaType, a.Name, describePicture)
		count(u)
		return text, 0, err
	}
	last := d.MaxPages
	if a.Pages > 0 {
		last = min(last, a.Pages)
	}
	var pages []string
	for p := 1; p <= last; p++ {
		if err := r.checkBudget(ctx, req.User.ID); err != nil {
			return "", 0, err
		}
		img, err := d.Render(ctx, a.Data, p)
		if err != nil {
			if p > 1 && a.Pages == 0 {
				break // past the last page
			}
			return "", 0, err
		}
		text, u, err := d.look(ctx, img, "image/jpeg", fmt.Sprintf("%s, page %d", a.Name, p), fmt.Sprintf(describePage, p))
		count(u)
		if err != nil {
			return "", 0, err
		}
		pages = append(pages, text)
	}
	text := strings.Join(pages, docs.PageBreak)
	if a.Pages > len(pages) {
		text += fmt.Sprintf("\n\n[Only the first %d of %d pages were read.]", len(pages), a.Pages)
	}
	return text, len(pages), nil
}

// visionErrorText says why a file couldn't be read, without server details.
func visionErrorText(err error) string {
	switch {
	case errors.Is(err, ErrBudget):
		return "your daily token budget is used up"
	case errors.Is(err, errRender):
		return "its pages couldn't be turned into pictures"
	case errors.Is(err, context.DeadlineExceeded):
		return "the vision model took too long"
	case errors.Is(err, context.Canceled):
		return "stopped"
	}
	return "the vision model couldn't read it"
}

// errRender wraps page-rendering failures.
var errRender = errors.New("render")

const (
	renderTimeout   = time.Minute
	renderPixels    = 1400     // longest side of a page picture
	maxRenderOutput = 20 << 20 // bytes of one page picture
)

// PDFRenderer returns a Render function that runs pdftoppm (poppler-utils)
// for one page at a time, or nil when pdftoppm isn't installed. pdftoppm
// gets the PDF in a private temporary directory, a minimal environment
// (no API keys) and a time limit.
func PDFRenderer() func(ctx context.Context, pdf []byte, page int) ([]byte, error) {
	bin, err := exec.LookPath("pdftoppm")
	if err != nil {
		return nil
	}
	return func(ctx context.Context, pdf []byte, page int) ([]byte, error) {
		dir, err := os.MkdirTemp("", "harness-pages-")
		if err != nil {
			return nil, fmt.Errorf("%w: %v", errRender, err)
		}
		defer os.RemoveAll(dir)
		in := filepath.Join(dir, "in.pdf")
		if err := os.WriteFile(in, pdf, 0o600); err != nil {
			return nil, fmt.Errorf("%w: %v", errRender, err)
		}
		out := filepath.Join(dir, "page")
		cctx, cancel := context.WithTimeout(ctx, renderTimeout)
		defer cancel()
		n := strconv.Itoa(page)
		cmd := exec.CommandContext(cctx, bin, "-q", "-jpeg", "-jpegopt", "quality=85",
			"-scale-to", strconv.Itoa(renderPixels), "-f", n, "-l", n, "-singlefile", in, out)
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + dir}
		cmd.Dir = dir
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("%w: page %d: %v", errRender, page, err)
		}
		f, err := os.Open(out + ".jpg")
		if err != nil {
			return nil, fmt.Errorf("%w: page %d: %v", errRender, page, err)
		}
		defer f.Close()
		if fi, err := f.Stat(); err != nil || fi.Size() > maxRenderOutput || fi.Size() == 0 {
			return nil, fmt.Errorf("%w: page %d: bad picture", errRender, page)
		}
		return os.ReadFile(out + ".jpg")
	}
}

// Picture has the vision model describe one picture; coding sessions use
// it for pictures attached for models that can't see them.
func (d *Describer) Picture(ctx context.Context, data []byte, mediaType, name string) (string, llm.Usage, error) {
	return d.look(ctx, data, mediaType, name, describePicture)
}
