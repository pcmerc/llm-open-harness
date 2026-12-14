package chat

import (
	"bytes"
	"context"
	"errors"
	"os"
	"testing"
)

func TestPDFRenderer(t *testing.T) {
	render := PDFRenderer()
	if render == nil {
		t.Skip("pdftoppm isn't installed")
	}
	pdf, err := os.ReadFile("../docs/testdata/scanned.pdf")
	if err != nil {
		t.Fatal(err)
	}
	img, err := render(context.Background(), pdf, 1)
	if err != nil || !bytes.HasPrefix(img, []byte{0xFF, 0xD8, 0xFF}) {
		t.Fatalf("page 1: %v (%d bytes)", err, len(img))
	}
	if _, err := render(context.Background(), pdf, 999); !errors.Is(err, errRender) {
		t.Fatalf("past the last page: %v", err)
	}
	if _, err = render(context.Background(), []byte("not a pdf"), 1); !errors.Is(err, errRender) {
		t.Fatalf("garbage: %v", err)
	}
	if got := visionErrorText(err); got != "its pages couldn't be turned into pictures" {
		t.Fatalf("error text: %q", got)
	}
}
