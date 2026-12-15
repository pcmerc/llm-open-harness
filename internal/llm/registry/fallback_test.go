package registry

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
)

// fake answers with its name, or fails with err; partial streams text
// before failing.
type fake struct {
	name    string
	err     error
	partial bool
	got     []llm.Request
}

func (f *fake) Name() string { return f.name }
func (f *fake) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	f.got = append(f.got, req)
	if f.err != nil {
		return nil, f.err
	}
	return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, "from "+f.name), StopReason: llm.StopEndTurn}, nil
}
func (f *fake) Stream(ctx context.Context, req llm.Request, fn llm.DeltaFunc) (*llm.Response, error) {
	if f.partial {
		fn(llm.Delta{Text: "half an ans"})
	}
	resp, err := f.Complete(ctx, req)
	if err == nil {
		fn(llm.Delta{Text: resp.Message.Text()})
	}
	return resp, err
}

var overloaded = &llm.APIError{Provider: "p", StatusCode: 529, Message: "overloaded", Retryable: true}

func models(ps map[string]*fake, cfgs ...config.ModelConfig) *Registry {
	var ms []Model
	for _, c := range cfgs {
		ms = append(ms, Model{ModelConfig: c, Provider: ps[c.Alias], Media: []string{"image"}})
	}
	return New(ms)
}

func TestFallback(t *testing.T) {
	no := false
	ps := map[string]*fake{"main": {name: "main", err: overloaded}, "notools": {name: "notools"}, "backup": {name: "backup"}}
	r := models(ps,
		config.ModelConfig{Alias: "main", Model: "m-1", MaxTokens: 100, Fallbacks: []string{"notools", "backup"}},
		config.ModelConfig{Alias: "notools", Model: "n-1", Tools: &no},
		config.ModelConfig{Alias: "backup", Model: "b-1", MaxTokens: 50, Efforts: []string{"low"}, DefaultEffort: "low"},
	)
	m, _ := r.Model("main")
	var notes []string
	ctx := WithFallbackNotice(context.Background(), func(from, to, reason string) { notes = append(notes, from+">"+to+":"+reason) })
	req := llm.Request{Model: "m-1", MaxTokens: 100, Effort: "high", Tools: []llm.ToolSpec{{Name: "bash"}},
		Messages: []llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockReasoning, Text: "secret thoughts"}, {Type: llm.BlockText, Text: "hi"}}}}}
	var streamed strings.Builder
	resp, err := llm.StreamOrComplete(ctx, m.Provider, req, func(d llm.Delta) { streamed.WriteString(d.Text) })
	if err != nil || resp.Fallback != "backup" || resp.Message.Text() != "from backup" || resp.ModelOr("main") != "backup" {
		t.Fatalf("fallback: %v %+v", err, resp)
	}
	if len(ps["notools"].got) != 0 {
		t.Fatal("a model without tools got a request with tools")
	}
	got := ps["backup"].got[0]
	if got.Model != "b-1" || got.MaxTokens != 50 || got.Effort != "low" || len(got.Messages[0].Content) != 1 || got.Messages[0].Content[0].Text != "hi" {
		t.Fatalf("adapted request: %+v", got)
	}
	if req.Messages[0].Content[0].Type != llm.BlockReasoning {
		t.Fatal("the caller's request was changed")
	}
	if strings.Join(notes, ",") != "main>backup:unavailable" || streamed.String() != "from backup" {
		t.Fatalf("notes %v, streamed %q", notes, streamed.String())
	}

	// Errors that aren't outages, a stream that already showed text, and a
	// caller that gave up are returned as they are.
	for name, c := range map[string]struct {
		err     error
		partial bool
		ctx     func() context.Context
	}{
		"bad request": {err: &llm.APIError{StatusCode: 400, Message: "bad"}},
		"auth":        {err: &llm.APIError{StatusCode: 401, Message: "no"}},
		"mid-stream":  {err: overloaded, partial: true},
		"cancelled":   {err: overloaded, ctx: func() context.Context { c, cancel := context.WithCancel(context.Background()); cancel(); return c }},
	} {
		ps["main"].err, ps["main"].partial = c.err, c.partial
		ps["backup"].got = nil
		cx := context.Background()
		if c.ctx != nil {
			cx = c.ctx()
		}
		_, err := llm.StreamOrComplete(cx, m.Provider, req, func(llm.Delta) {})
		if !errors.Is(err, c.err) || len(ps["backup"].got) != 0 {
			t.Errorf("%s: err %v, fallback called %d times", name, err, len(ps["backup"].got))
		}
	}

	// Unreachable counts as an outage; when every fallback fails too, the
	// first error is returned.
	ps["main"].err, ps["main"].partial = fmt.Errorf("dial: %w", syscall.ECONNREFUSED), false
	ps["backup"].err, ps["notools"].err = overloaded, overloaded
	if _, err := m.Provider.Complete(context.Background(), llm.Request{}); !errors.Is(err, syscall.ECONNREFUSED) {
		t.Fatalf("all down: %v", err)
	}
	if len(ps["notools"].got) != 1 {
		t.Fatal("without tools in the request, the tool-less fallback should be tried")
	}

	// Pictures need a fallback that reads them; long conversations one
	// with room.
	small := Model{ModelConfig: config.ModelConfig{Alias: "s", ContextWindow: 10}}
	if small.unfit(llm.Request{System: strings.Repeat("x", 100)}) == "" {
		t.Error("context too small")
	}
	if (Model{}).unfit(llm.Request{Messages: []llm.Message{{Content: []llm.ContentBlock{{Type: llm.BlockMedia, MediaType: "image/png"}}}}}) == "" {
		t.Error("no image input")
	}
}

func TestFallbackConfig(t *testing.T) {
	base := "providers:\n  - {name: local, type: ollama, base_url: http://127.0.0.1:11434}\n  - {name: cloud, type: anthropic, api_key_env: K}\n"
	for name, c := range map[string]struct{ models, want string }{
		"ok":          {"  - {alias: a, provider: cloud, model: x, fallbacks: [b]}\n  - {alias: b, provider: local, model: y}\n", ""},
		"unknown":     {"  - {alias: a, provider: cloud, model: x, fallbacks: [zz]}\n", "not a model alias"},
		"self":        {"  - {alias: a, provider: cloud, model: x, fallbacks: [a]}\n", "itself"},
		"twice":       {"  - {alias: a, provider: cloud, model: x, fallbacks: [b, b]}\n  - {alias: b, provider: cloud, model: y}\n", "twice"},
		"local→cloud": {"  - {alias: a, provider: local, model: x, fallbacks: [b]}\n  - {alias: b, provider: cloud, model: y}\n", "fallback_to_cloud"},
		"allowed":     {"  - {alias: a, provider: local, model: x, fallbacks: [b], fallback_to_cloud: true}\n  - {alias: b, provider: cloud, model: y}\n", ""},
		"roles":       {"  - {alias: a, provider: cloud, model: x, fallbacks: [b]}\n  - {alias: b, provider: cloud, model: y, allowed_roles: [admin]}\n", "open to every role"},
		"role subset": {"  - {alias: a, provider: cloud, model: x, allowed_roles: [operator], fallbacks: [b]}\n  - {alias: b, provider: cloud, model: y, allowed_roles: [admin]}\n", "role \"operator\""},
	} {
		t.Setenv("K", "test-key")
		_, err := config.Parse([]byte(base + "models:\n" + c.models))
		if (c.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), c.want)) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}
