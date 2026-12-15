package guard

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/docs"
	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// Scope says whose request is being sent, so the right policy applies and
// findings are audited under the right user. Requests without one (such as
// background indexing) use the server's policy.
type Scope struct {
	UserID string
	// Where names the feature for the audit log: "chat", "session", ...
	Where string
	// Policy is the user's effective policy; nil = the server's.
	Policy *Policy

	mu     sync.Mutex
	masker *Masker
}

// masker is the scope's masker, made on first use: one per run, so every
// request in it, subagents' included, can be restored from it.
func (s *Scope) maskerFor(g *Guard) *Masker {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.masker == nil {
		s.masker = g.NewMasker()
	}
	return s.masker
}

type scopeKey struct{}

// WithScope attaches a scope to ctx.
func WithScope(ctx context.Context, s *Scope) context.Context {
	return context.WithValue(ctx, scopeKey{}, s)
}

// FromContext returns ctx's scope, or nil.
func FromContext(ctx context.Context) *Scope {
	s, _ := ctx.Value(scopeKey{}).(*Scope)
	return s
}

// Masker returns what the scope's requests masked, to put back into tool
// calls. Nil before any request.
func (s *Scope) Masker() *Masker {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.masker
}

// Provider wraps a model provider so every request is checked first.
func (g *Guard) Provider(p llm.Provider) llm.Provider {
	if g == nil {
		return p
	}
	return guarded{Provider: p, g: g}
}

type guarded struct {
	llm.Provider
	g *Guard
}

func (p guarded) Complete(ctx context.Context, req llm.Request) (*llm.Response, error) {
	return p.Provider.Complete(ctx, p.g.Filter(ctx, req))
}

func (p guarded) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	return llm.StreamOrComplete(ctx, p.Provider, p.g.Filter(ctx, req), fn)
}

// Filter applies the scope's policy to a request and returns the request
// to send. The caller's request is not changed.
func (g *Guard) Filter(ctx context.Context, req llm.Request) llm.Request {
	sc := FromContext(ctx)
	pol, user, where := g.global, "", "model request"
	if sc != nil {
		if sc.Policy != nil {
			pol = sc.Policy
		}
		user = sc.UserID
		if sc.Where != "" {
			where = sc.Where
		}
	}
	if !pol.Active() {
		return req
	}
	m := g.NewMasker()
	if sc != nil {
		m = sc.maskerFor(g)
	}
	apply := func(text, what string) (string, bool) {
		r := pol.Apply(text, what, m)
		g.record(user, where, text, r.Findings)
		return r.Text, r.Withheld
	}
	// The system prompt is made of many parts (instructions, memories,
	// project files): blocked text is withheld where it is, not the whole.
	req.System = g.applySpans(pol, req.System, m, user, where)
	msgs := make([]llm.Message, len(req.Messages))
	for i, msg := range req.Messages {
		content := make([]llm.ContentBlock, 0, len(msg.Content))
		for _, b := range msg.Content {
			switch b.Type {
			case llm.BlockText:
				b.Text, _ = apply(b.Text, "text")
			case llm.BlockToolResult:
				b.ToolOutput, _ = apply(b.ToolOutput, "tool output")
			case llm.BlockToolUse:
				if s, withheld := apply(string(b.ToolInput), "tool input"); withheld {
					b.ToolInput, _ = json.Marshal(map[string]string{"note": s})
				} else if json.Valid([]byte(s)) {
					b.ToolInput = json.RawMessage(s)
				}
			case llm.BlockMedia:
				if text, ok := g.pdfText(ctx, b); ok {
					if fs := pol.Scan(text); Strictest(fs).rank() >= Mask.rank() {
						t, _ := apply(text, "PDF "+quote(b.MediaName))
						b = llm.ContentBlock{Type: llm.BlockText, Text: "[PDF " + quote(b.MediaName) + ", sent as text because the sensitive-data policy changed some of it]\n" + t}
					} else {
						g.record(user, where, text, fs)
					}
				}
			}
			content = append(content, b)
		}
		msgs[i] = llm.Message{Role: msg.Role, Content: content}
	}
	req.Messages = msgs
	return req
}

// applySpans masks or withholds only the matches in text.
func (g *Guard) applySpans(pol *Policy, text string, m *Masker, user, where string) string {
	fs := pol.Scan(text)
	if len(fs) == 0 {
		return text
	}
	g.record(user, where, text, fs)
	var out []byte
	last := 0
	for _, f := range fs {
		switch f.Action {
		case Mask:
			out = append(append(out, text[last:f.Start]...), m.placeholder(f, text[f.Start:f.End])...)
		case Block:
			out = append(append(out, text[last:f.Start]...), "[withheld: "+Describe([]Finding{f})+"]"...)
		default:
			continue
		}
		last = f.End
	}
	return string(append(out, text[last:]...))
}

// pdfText extracts a PDF attachment's text so it can be checked; images
// and PDFs without text (scans) can't be.
func (g *Guard) pdfText(ctx context.Context, b llm.ContentBlock) (string, bool) {
	if llm.MediaKind(b.MediaType) != llm.MediaPDF || len(b.MediaData) == 0 {
		return "", false
	}
	key := g.digest(b.MediaData)
	if t, ok := g.pdfs.get(key); ok {
		return t, t != ""
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	r, err := docs.Extract(ctx, "file.pdf", b.MediaData)
	text := ""
	if err == nil {
		text = r.Text
	}
	g.pdfs.put(key, text)
	return text, text != ""
}

func (g *Guard) record(user, where, text string, fs []Finding) {
	for _, f := range fs {
		g.audit(user, where, f, text[f.Start:f.End])
	}
}

func quote(s string) string { return "“" + s + "”" }

// Embedder wraps an embedding model so texts are checked with the server's
// policy before they are embedded.
func (g *Guard) Embedder(e llm.Embedder) llm.Embedder {
	if g == nil {
		return e
	}
	return guardedEmbedder{Embedder: e, g: g}
}

type guardedEmbedder struct {
	llm.Embedder
	g *Guard
}

func (e guardedEmbedder) Embed(ctx context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	pol := e.g.global
	if pol.Active() {
		texts := make([]string, len(req.Texts))
		for i, t := range req.Texts {
			r := pol.Apply(t, "text", e.g.NewMasker())
			e.g.record("", "search index", t, r.Findings)
			texts[i] = r.Text
		}
		req.Texts = texts
	}
	return e.Embedder.Embed(ctx, req)
}

// Text applies the scope's policy to text bound for a model that isn't a
// chat model (speech): masked values are replaced by placeholders and
// blocked ones withheld, where they are.
func (g *Guard) Text(ctx context.Context, text string) string {
	if g == nil {
		return text
	}
	sc := FromContext(ctx)
	pol, user, where := g.global, "", "model request"
	if sc != nil {
		if sc.Policy != nil {
			pol = sc.Policy
		}
		user = sc.UserID
		if sc.Where != "" {
			where = sc.Where
		}
	}
	if !pol.Active() {
		return text
	}
	m := g.NewMasker()
	if sc != nil {
		m = sc.maskerFor(g)
	}
	return g.applySpans(pol, text, m, user, where)
}
