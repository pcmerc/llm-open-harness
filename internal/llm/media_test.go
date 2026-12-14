package llm_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/anthropic"
	"github.com/pcmerc/llm-open-harness/internal/llm/bedrock"
	"github.com/pcmerc/llm-open-harness/internal/llm/ollama"
	"github.com/pcmerc/llm-open-harness/internal/llm/openai"
)

const (
	pngB64 = "UE5HREFUQQ==" // "PNGDATA"
	pdfB64 = "UERGREFUQQ==" // "PDFDATA"
)

var mediaReq = llm.Request{
	Model: "m", MaxTokens: 10,
	Messages: []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockText, Text: "look"},
			{Type: llm.BlockMedia, MediaType: "image/png", MediaName: "a.png", MediaData: []byte("PNGDATA")},
			{Type: llm.BlockMedia, MediaType: "application/pdf", MediaName: `evil "name"` + "\n.pdf", MediaData: []byte("PDFDATA")},
			{Type: llm.BlockMedia, MediaType: "text/x-unknown", MediaName: "x.bin", MediaData: []byte("SECRETBYTES")},
		}},
		// Media in an assistant turn is never sent.
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockText, Text: "ok"},
			{Type: llm.BlockMedia, MediaType: "image/png", MediaData: []byte("ASSISTANTIMG")},
		}},
		llm.TextMessage(llm.RoleUser, "and?"),
	},
}

func captureBody(t *testing.T, resp string) (*httptest.Server, *string) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		_, _ = io.WriteString(w, resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &body
}

func mustContain(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("body lacks %s:\n%s", w, body)
		}
	}
}

func mustNotContain(t *testing.T, body string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(body, b) {
			t.Errorf("body has %s:\n%s", b, body)
		}
	}
}

// Neither unsupported bytes nor media in assistant turns reach a provider.
var neverSent = []string{"U0VDUkVUQllURVM", "QVNTSVNUQU5USU1H"}

func TestMediaAnthropic(t *testing.T) {
	srv, body := captureBody(t, `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`)
	if _, err := anthropic.New("a", srv.URL, "k", nil).Complete(context.Background(), mediaReq); err != nil {
		t.Fatal(err)
	}
	mustContain(t, *body,
		`{"type":"image","source":{"type":"base64","media_type":"image/png","data":"`+pngB64+`"}}`,
		`"type":"document","source":{"type":"base64","media_type":"application/pdf","data":"`+pdfB64+`"}`,
		`can't be shown to this model`)
	mustNotContain(t, *body, neverSent...)
}

func TestMediaOpenAI(t *testing.T) {
	srv, body := captureBody(t, `{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}]}`)
	r, err := openai.New("o", srv.URL, nil, nil, nil).Complete(context.Background(), mediaReq)
	if err != nil || r.Message.Text() != "ok" {
		t.Fatalf("%+v %v", r, err)
	}
	mustContain(t, *body,
		`{"role":"user","content":[{"type":"text","text":"look"},{"type":"image_url","image_url":{"url":"data:image/png;base64,`+pngB64+`"}}`,
		`{"type":"file","file":{"filename":"evil \"name\"\n.pdf","file_data":"data:application/pdf;base64,`+pdfB64+`"}}`,
		// Plain user turns keep string content for servers that only take strings.
		`{"role":"user","content":"and?"}`)
	mustNotContain(t, *body, neverSent...)
}

func TestMediaOllama(t *testing.T) {
	srv, body := captureBody(t, `{"message":{"role":"assistant","content":"ok"},"done_reason":"stop"}`)
	if _, err := ollama.New("l", srv.URL, nil).Complete(context.Background(), mediaReq); err != nil {
		t.Fatal(err)
	}
	mustContain(t, *body, `"images":["`+pngB64+`"]`, `can't be shown to this model`)
	// Ollama takes images only: the PDF becomes a note.
	mustNotContain(t, *body, append([]string{pdfB64}, neverSent...)...)
}

func TestMediaBedrock(t *testing.T) {
	srv, body := captureBody(t, `{"output":{"message":{"role":"assistant","content":[{"text":"ok"}]}},"stopReason":"end_turn"}`)
	p, err := bedrock.New("b", bedrock.Options{Region: "us-east-1", Endpoint: srv.URL, BearerToken: "t"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Complete(context.Background(), mediaReq); err != nil {
		t.Fatal(err)
	}
	mustContain(t, *body,
		`{"image":{"format":"png","source":{"bytes":"`+pngB64+`"}}}`,
		// Document names are reduced to the characters Converse allows.
		`{"document":{"format":"pdf","name":"evil name","source":{"bytes":"`+pdfB64+`"}}}`)
	mustNotContain(t, *body, neverSent...)
}

func TestMediaKind(t *testing.T) {
	for in, want := range map[string]string{
		"image/png": llm.MediaImage, "image/jpeg": llm.MediaImage, "image/gif": llm.MediaImage, "image/webp": llm.MediaImage,
		"application/pdf": llm.MediaPDF, "image/svg+xml": "", "text/html": "", "": "",
	} {
		if got := llm.MediaKind(in); got != want {
			t.Errorf("MediaKind(%q) = %q, want %q", in, got, want)
		}
	}
}
