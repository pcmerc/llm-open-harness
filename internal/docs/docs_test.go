package docs

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
)

func read(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestExtract(t *testing.T) {
	for _, tc := range []struct {
		file, kind string
		pages      int
		want       []string
	}{
		{"handbook.docx", "docx", 0, []string{"Employee Handbook", "15 days of paid leave", "Plan\tGold"}},
		{"stock.xlsx", "xlsx", 1, []string{"Sheet: Stock", "gear\t12", "bolt\t300"}},
		{"deck.pptx", "pptx", 1, []string{"Slide 1", "Quarterly results", "Revenue grew 12 percent", "Notes: Mention the new office"}},
		{"notes.odt", "odt", 0, []string{"launch is on Friday"}},
		{"page.html", "html", 0, []string{"Warranty terms", "two years — ünïcode ✓"}},
	} {
		r, err := Extract(context.Background(), tc.file, read(t, tc.file))
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		if r.Kind != tc.kind || r.Pages != tc.pages {
			t.Errorf("%s: kind %s pages %d", tc.file, r.Kind, r.Pages)
		}
		for _, w := range tc.want {
			if !strings.Contains(r.Text, w) {
				t.Errorf("%s: no %q in %q", tc.file, w, r.Text)
			}
		}
	}
}

// The built-in PDF reader, on PDFs from three different makers.
func TestBuiltinPDF(t *testing.T) {
	for _, tc := range []struct {
		file  string
		pages int
		want  []string
	}{
		{"simple.pdf", 2, []string{"Refund policy: customers may return items within 30 days.", "Café receipts aren't needed", "shipping takes 5 business days"}},
		{"objstm.pdf", 2, []string{"within 30 days", "shipping takes"}},
		{"chrome.pdf", 2, []string{"Warranty terms", "parts and labour for two years", "ünïcode", "batteries are covered"}},
		{"libreoffice.pdf", 1, []string{"Employee Handbook", "15 days of paid leave"}},
	} {
		pages, err := readPDF(read(t, tc.file))
		if err != nil {
			t.Fatalf("%s: %v", tc.file, err)
		}
		all := strings.Join(pages, "\f")
		if len(pages) != tc.pages {
			t.Errorf("%s: %d pages: %q", tc.file, len(pages), all)
		}
		for _, w := range tc.want {
			if !strings.Contains(all, w) {
				t.Errorf("%s: no %q in %q", tc.file, w, all)
			}
		}
	}
	if !strings.Contains(strings.Join(must(readPDF(read(t, "simple.pdf"))), ""), "\n") {
		t.Error("lines not separated")
	}
}

func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}

func TestRefuses(t *testing.T) {
	ctx := context.Background()
	if _, err := Extract(ctx, "x.exe", []byte("MZ\x00\x00binary")); err == nil {
		t.Error("binary accepted")
	}
	if _, err := Extract(ctx, "x.txt", []byte("a\x00b")); err == nil {
		t.Error("NUL text accepted")
	}
	if _, err := Extract(ctx, "x.txt", []byte("   ")); err == nil {
		t.Error("empty accepted")
	}
	// A zip bomb: a docx whose document.xml unpacks past the limit.
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	w, _ := zw.Create("word/document.xml")
	chunk := bytes.Repeat([]byte("A"), 1<<20)
	for i := 0; i < 70; i++ {
		if _, err := w.Write(chunk); err != nil {
			t.Fatalf("w.Write: %v", err)
		}
	}
	zw.Close()
	if _, err := Extract(ctx, "bomb.docx", buf.Bytes()); err == nil {
		t.Error("zip bomb read")
	}
	// Text that hides itself with direction overrides loses them.
	r, err := Extract(ctx, "x.txt", []byte("pay\u202eevil"))
	if err != nil || strings.ContainsRune(r.Text, '\u202e') {
		t.Errorf("%q %v", r.Text, err)
	}
	if !Looks("a.PDF", nil) || Looks("a.png", []byte("\x89PNG")) || !Looks("x", []byte("%PDF-1.7")) {
		t.Error("Looks")
	}
}

func TestChunkAndSearch(t *testing.T) {
	text := "Intro page about nothing in particular." + PageBreak +
		strings.Repeat("Filler sentence about the weather and lunch. ", 60) +
		"The refund window is thirty days from delivery. " + strings.Repeat("More filler about meetings. ", 40)
	ps := Chunk("d1", "policy.pdf", text, true)
	if len(ps) < 3 || ps[0].Page != 1 || ps[len(ps)-1].Page != 2 {
		t.Fatalf("%d passages %+v", len(ps), ps[0])
	}
	for _, p := range ps {
		if len(p.Text) > chunkSize+10 {
			t.Fatalf("passage of %d bytes", len(p.Text))
		}
	}
	hits := Search(ps, "How long is the refund window?", 2)
	if len(hits) == 0 || !strings.Contains(hits[0].Text, "refund window is thirty days") || hits[0].Page != 2 {
		t.Fatalf("%+v", hits)
	}
	if got := Search(ps, "xylophone", 3); len(got) != 0 {
		t.Fatalf("unrelated: %+v", got)
	}
}
