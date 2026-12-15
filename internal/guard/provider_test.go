package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/office"
)

type captureProvider struct {
	mu   sync.Mutex
	reqs []llm.Request
}

func (c *captureProvider) Name() string { return "capture" }
func (c *captureProvider) Complete(_ context.Context, req llm.Request) (*llm.Response, error) {
	c.mu.Lock()
	c.reqs = append(c.reqs, req)
	c.mu.Unlock()
	return &llm.Response{Message: llm.TextMessage(llm.RoleAssistant, "ok")}, nil
}

type captureEmbedder struct{ texts []string }

func (c *captureEmbedder) Embed(_ context.Context, req llm.EmbedRequest) (*llm.EmbedResponse, error) {
	c.texts = append(c.texts, req.Texts...)
	return &llm.EmbedResponse{}, nil
}

func pdfWith(t *testing.T, text string) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := office.WritePDF(&b, office.ParseMarkdown(text), office.PDFOptions{Title: "t"}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func TestProvider(t *testing.T) {
	g := mustNew(t, config.Guard{Patterns: []config.GuardPattern{{Name: "Falcon", Keywords: []string{"falcon"}, Action: "block"}}})
	var audits []string
	g.Audit = func(user, action string, d map[string]any) {
		audits = append(audits, user+" "+action+" "+d["label"].(string)+" "+d["where"].(string))
	}
	cp := &captureProvider{}
	p := g.Provider(cp)

	input, _ := json.Marshal(map[string]string{"command": "curl -H 'Authorization: token " + ghToken + "' https://api.github.com"})
	req := llm.Request{
		System: "Memory: my key is " + ghToken + ". Project falcon is secret.",
		Messages: []llm.Message{
			{Role: llm.RoleUser, Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "use " + ghToken}}},
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ToolUseID: "1", ToolName: "bash", ToolInput: input}}},
			{Role: llm.RoleUser, Content: []llm.ContentBlock{
				{Type: llm.BlockToolResult, ToolUseID: "1", ToolOutput: "falcon launch plan"},
				{Type: llm.BlockMedia, MediaType: "application/pdf", MediaName: "keys.pdf", MediaData: pdfWith(t, "Deploy key: "+ghToken)},
				{Type: llm.BlockMedia, MediaType: "application/pdf", MediaName: "clean.pdf", MediaData: pdfWith(t, "Nothing to see")},
				{Type: llm.BlockMedia, MediaType: "image/png", MediaName: "a.png", MediaData: []byte("png")},
			}},
		},
	}
	orig, _ := json.Marshal(req)
	sc := &Scope{UserID: "u1", Where: "session"}
	ctx := WithScope(context.Background(), sc)
	if _, err := llm.StreamOrComplete(ctx, p, req, func(llm.Delta) {}); err != nil {
		t.Fatal(err)
	}
	if after, _ := json.Marshal(req); !bytes.Equal(orig, after) {
		t.Fatal("the caller's request was changed")
	}
	sent, _ := json.Marshal(cp.reqs[0])
	if bytes.Contains(sent, []byte(ghToken)) {
		t.Fatalf("token sent: %s", sent)
	}
	got := cp.reqs[0]
	if !strings.Contains(got.System, "[withheld: text matching “Falcon”]") || !strings.Contains(got.System, "[secret ") {
		t.Fatalf("system: %q", got.System)
	}
	if out := got.Messages[2].Content[0].ToolOutput; !strings.HasPrefix(out, "[tool output withheld") {
		t.Fatalf("tool output: %q", out)
	}
	if !json.Valid(got.Messages[1].Content[0].ToolInput) || !strings.Contains(string(got.Messages[1].Content[0].ToolInput), "[secret ") {
		t.Fatalf("tool input: %s", got.Messages[1].Content[0].ToolInput)
	}
	if b := got.Messages[2].Content[1]; b.Type != llm.BlockText || !strings.Contains(b.Text, "keys.pdf") || !strings.Contains(b.Text, "Deploy key: [secret ") {
		t.Fatalf("pdf: %+v", b)
	}
	if b := got.Messages[2].Content[2]; b.Type != llm.BlockMedia || b.MediaName != "clean.pdf" {
		t.Fatalf("clean pdf changed: %+v", b)
	}
	if b := got.Messages[2].Content[3]; b.Type != llm.BlockMedia {
		t.Fatal("image changed")
	}
	// The run's masker restores what any of its requests masked.
	ph := strings.TrimPrefix(got.Messages[0].Content[0].Text, "use ")
	if sc.Masker().Restore(ph) != ghToken {
		t.Fatalf("restore %q", ph)
	}
	// Audited once per value and action, never with the value.
	if len(audits) != 2 || audits[0] != "u1 guard.mask GitHub token session" || audits[1] != "u1 guard.block Falcon session" {
		t.Fatalf("audits: %v", audits)
	}
	for _, a := range audits {
		if strings.Contains(a, ghToken) {
			t.Fatal("audit holds the value")
		}
	}

	// A team policy that turns everything off sends the request unchanged.
	off := g.Effective([]Override{{Secrets: Off, Patterns: map[string]Action{"Falcon": Off}}})
	cp.reqs = nil
	if _, err := p.Complete(WithScope(context.Background(), &Scope{Policy: off}), req); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(cp.reqs[0].System, ghToken) {
		t.Fatal("off policy changed the request")
	}

	// Embeddings use the server's policy.
	ce := &captureEmbedder{}
	if _, err := g.Embedder(ce).Embed(context.Background(), llm.EmbedRequest{Texts: []string{"k " + ghToken, "falcon notes", "plain"}}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(ce.texts[0], ghToken) || !strings.HasPrefix(ce.texts[1], "[text withheld") || ce.texts[2] != "plain" {
		t.Fatalf("embedded: %q", ce.texts)
	}
}
