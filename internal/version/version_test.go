package version

import (
	"strings"
	"testing"
)

func TestString(t *testing.T) {
	Version, Commit, Date = "v1.2.3", "0123456789abcdef0123", "2026-12-14T08:00:00Z"
	defer func() { Version, Commit, Date = "", "", "" }()
	s := String()
	if !strings.HasPrefix(s, "v1.2.3 (commit 0123456789ab, 2026-12-14T08:00:00Z, go") || strings.Contains(s, "dirty") {
		t.Fatalf("%q", s)
	}
}

func TestDevFallback(t *testing.T) {
	if v := Get().Version; v == "" {
		t.Fatal("empty version")
	}
}
