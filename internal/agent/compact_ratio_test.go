package agent

import (
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestCompactRatio(t *testing.T) {
	r := &Runner{}
	r.Cfg.CompactionRatio = 0.75
	for _, c := range []struct{ own, want float64 }{{0, 0.75}, {0.5, 0.5}, {0.9, 0.75}, {0.1, 0.3}, {0.75, 0.75}} {
		s := &store.Session{}
		s.Config.CompactAt = c.own
		if got := r.CompactRatio(s); got != c.want {
			t.Errorf("own %v: got %v, want %v", c.own, got, c.want)
		}
	}
}
