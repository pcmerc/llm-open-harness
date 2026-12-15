package docs

import (
	"math"
	"testing"
)

func TestHybrid(t *testing.T) {
	ps := []Passage{{Text: "the cat sat on the mat"}, {Text: "dogs chase balls"}, {Text: "felines nap a lot"}, {Text: "unrelated tax forms"}}
	// Words alone find only the first.
	if got := Hybrid(ps, "cat", nil, 10); len(got) != 1 || got[0].Text != ps[0].Text {
		t.Fatalf("words only: %+v", got)
	}
	nan := float32(math.NaN())
	// Meaning adds the felines passage; the tax passage wasn't embedded.
	got := Hybrid(ps, "cat", []float32{0.8, 0.1, 0.9, nan}, 10)
	if len(got) != 3 || got[0].Text != ps[0].Text || got[1].Text != ps[2].Text {
		t.Fatalf("hybrid: %+v", got)
	}
	for _, p := range got {
		if p.Text == ps[3].Text {
			t.Fatal("unembedded, unmatched passage returned")
		}
	}
	if got := Hybrid(ps, "cat", []float32{nan, nan}, 10); len(got) != 1 {
		t.Fatalf("all NaN: %+v", got)
	}
}
