package docs

import (
	"bytes"
	"testing"
)

func TestUnpredictPNG(t *testing.T) {
	// Two rows of three: "None", then "Up" (adds the row above).
	in := []byte{0, 1, 2, 3, 2, 1, 1, 1}
	if got := unpredictPNG(in, 3); !bytes.Equal(got, []byte{1, 2, 3, 2, 3, 4}) {
		t.Errorf("decoded %v", got)
	}
	// Columns comes from the file. One bigger than the data has no whole row,
	// and mustn't size a buffer: 1<<40 would ask for a terabyte.
	for _, cols := range []int{8, 1 << 40, int(^uint(0) >> 1)} {
		if got := unpredictPNG(in, cols); got != nil {
			t.Errorf("cols %d: %v", cols, got)
		}
	}
}

func TestGlyphRuneRange(t *testing.T) {
	for name, want := range map[string]rune{"uni0041": 'A', "u1F600": '😀', "u10FFFF": 0x10FFFF, "u110000": 0, "uFFFFFF": 0} {
		if got := glyphRune(name); got != want {
			t.Errorf("glyphRune(%q) = %U, want %U", name, got, want)
		}
	}
}
