package server

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/chat"
)

// codeRunsDir holds the workspaces of code runs in Chat, under
// sandbox.workspace_root so every sandbox backend can mount them.
const codeRunsDir = ".code-runs"

// staleCodeRun is how old a leftover run workspace (from a server that
// stopped mid-run) must be before it is removed.
const staleCodeRun = time.Hour

// setupCode turns on code execution in Chat when chat.code is enabled
// and main made the code sandbox (s.CodeExec).
func (s *Server) setupCode() {
	cc := s.Cfg.Chat.Code
	if !cc.Enabled || s.Chat == nil || s.Chat.Code != nil || s.Cfg.Chat.Disabled {
		return
	}
	if s.CodeExec == nil {
		slog.Error("chat.code is enabled but there is no sandbox for it; code execution is off")
		return
	}
	dir := filepath.Join(s.Cfg.Sandbox.WorkspaceRoot, codeRunsDir)
	removeStaleRuns(dir, time.Now().Add(-staleCodeRun))
	s.Chat.Code = chat.NewCode(s.CodeExec, cc, dir)
}

// removeStaleRuns deletes run workspaces left behind by a server that
// stopped during a run: they hold copies of chat files.
func removeStaleRuns(dir string, before time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "code-") {
			continue
		}
		info, err := e.Info()
		if err != nil || info.ModTime().After(before) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, e.Name())); err != nil {
			slog.Warn("chat: remove stale code workspace", "err", err)
		}
	}
}

// codeSettings tells the web UI what code execution offers a user.
func (s *Server) codeSettings(role string) map[string]any {
	c := s.Chat.Code
	if c == nil || c.Refusal(role) != "" {
		return map[string]any{"enabled": false}
	}
	return map[string]any{
		"enabled":         true,
		"approval":        c.Cfg.Approval,
		"max_runs":        c.Cfg.MaxRuns,
		"max_rounds":      c.Cfg.MaxRounds,
		"timeout_seconds": int(c.Cfg.Timeout.Seconds()),
	}
}

// codeInput is what a message or regeneration sent with Analyze on asks for.
type codeInput struct {
	Analyze bool `json:"analyze"`
}

// checkCode reports why an Analyze request can't be made, with its HTTP
// status, or 0 when it can.
func (s *Server) checkCode(in codeInput, img imageInput, role string) (int, string) {
	if !in.Analyze {
		return 0, ""
	}
	if img.Image {
		return 400, "analyze and image can't be used together"
	}
	if why := s.Chat.Code.Refusal(role); why != "" {
		return 403, "Code execution is off: " + why
	}
	return 0, ""
}
