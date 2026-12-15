package chat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
)

func TestWorkspacePath(t *testing.T) {
	for in, want := range map[string]string{
		"data.csv":               "data.csv",
		"../../etc/passwd":       "etc/passwd",
		"/abs/x.txt":             "abs/x.txt",
		`C:\Users\me\file.xlsx`:  "C_/Users/me/file.xlsx",
		"out/chart.png":          "out/chart.png",
		"..":                     "file",
		"":                       "file",
		"a/./b/../c.txt":         "a/b/c.txt",
		"bad\x00name\n.txt":      "bad_name_.txt",
		"a/b/c/d/e/f/g/h.txt":    "d/e/f/g/h.txt",
		strings.Repeat("é", 150): strings.Repeat("é", 100),
	} {
		if got := workspacePath(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestSplitPython(t *testing.T) {
	before, code, ok := splitPython("Let me check.\n```python\nimport pandas as pd\nprint(1)\n```\nIt says 2.")
	if !ok || before != "Let me check." || code != "import pandas as pd\nprint(1)" {
		t.Fatalf("%q %q %v", before, code, ok)
	}
	if _, code, ok := splitPython("```py\nprint(2)\n```"); !ok || code != "print(2)" {
		t.Fatalf("py: %q %v", code, ok)
	}
	for _, none := range []string{"no code", "```bash\nls\n```", "```python\nunclosed", "inline ```python print(1)```"} {
		if _, _, ok := splitPython(none); ok {
			t.Errorf("%q: found code", none)
		}
	}
}

func TestOutputMediaType(t *testing.T) {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewGray(image.Rect(0, 0, 2, 2)))
	for _, c := range []struct {
		name string
		data []byte
		want string
	}{
		{"chart.png", b.Bytes(), "image/png"},
		{"fake.png", []byte("<svg onload=alert(1)>"), "application/octet-stream"},
		{"page.html", []byte("<script>"), "text/html"},
		{"r.pdf", []byte("%PDF-1.7"), "application/pdf"},
		{"r.pdf", []byte("<html>"), "application/octet-stream"},
		{"t.CSV", []byte("a,b"), "text/csv"},
		{"x.bin", []byte{1, 2}, "application/octet-stream"},
	} {
		if got := outputMediaType(c.name, c.data); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

func TestCollectOutputs(t *testing.T) {
	dir := t.TempDir()
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "secret"), []byte("s3cret"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "in.csv"), []byte("a"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "same.csv"), []byte("same"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "big.bin"), make([]byte, 2048), 0o644)
	_ = os.Symlink(filepath.Join(outside, "secret"), filepath.Join(dir, "link.txt"))
	_ = os.Symlink(outside, filepath.Join(dir, "linkdir"))
	_ = os.MkdirAll(filepath.Join(dir, ".cache"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, ".cache", "x"), []byte("x"), 0o644)
	_ = os.MkdirAll(filepath.Join(dir, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(dir, "sub", "chart.svg"), []byte("<svg/>"), 0o644)
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	copied := map[string]workspaceFile{
		"in.csv":   {path: "in.csv", sum: sha256.Sum256([]byte("before"))},
		"same.csv": {path: "same.csv", sum: sha256.Sum256([]byte("same"))},
	}
	run := &codeRun{}
	outs, err := collectOutputs(root, copied, config.ChatCode{MaxFileBytes: 1024, MaxFiles: 10}, run)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, o := range outs {
		got = append(got, o.path+"="+string(o.data))
		if strings.Contains(string(o.data), "s3cret") {
			t.Fatal("read through a link")
		}
	}
	if strings.Join(got, ",") != "in.csv=a,new.txt=new,sub/chart.svg=<svg/>" {
		t.Fatalf("outputs %v", got)
	}
	if len(run.skipped) != 1 || !strings.HasPrefix(run.skipped[0], "big.bin") {
		t.Fatalf("skipped %v", run.skipped)
	}
	// Past max_files, the rest are named as not kept.
	run = &codeRun{}
	outs, _ = collectOutputs(root, nil, config.ChatCode{MaxFileBytes: 1024, MaxFiles: 1}, run)
	if len(outs) != 1 || len(run.skipped) < 3 {
		t.Fatalf("max files: %d %v", len(outs), run.skipped)
	}
}

func TestTextTurn(t *testing.T) {
	turn := []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockText, Text: "Checking."},
			{Type: llm.BlockToolUse, ToolUseID: "a", ToolName: ToolRunCode, ToolInput: []byte(`{"code":"print(1)"}`)},
			{Type: llm.BlockToolUse, ToolUseID: "b", ToolName: ToolWebFetch, ToolInput: []byte(`{"url":"https://x"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockToolResult, ToolUseID: "a", ToolOutput: "exit code 0\nstdout:\n1"},
			{Type: llm.BlockToolResult, ToolUseID: "b", ToolOutput: "page text"},
		}},
	}
	out := textTurn(turn)
	if len(out) != 2 || out[0].Text() != "Checking.\n```python\nprint(1)\n```" || out[1].Text() != "Output of the code:\nexit code 0\nstdout:\n1" {
		t.Fatalf("%+v", out)
	}
	for _, m := range out {
		for _, b := range m.Content {
			if b.Type != llm.BlockText {
				t.Fatalf("block %v kept", b.Type)
			}
		}
	}
}

// TestCodeCommand runs the fixed command with real Python (when
// installed), as the local sandbox does.
func TestCodeCommand(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(dir, codeDir), 0o755)
	_ = os.WriteFile(filepath.Join(dir, codeDir, "run.py"), []byte("import os\nprint(os.environ['MPLBACKEND'], open('in.txt').read())\nopen('out.txt','w').write('ok')\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "in.txt"), []byte("hello"), 0o644)
	x, err := sandbox.New(context.Background(), config.Sandbox{Mode: "local", Timeout: 20 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	res, err := x.Exec(context.Background(), sandbox.Request{Command: codeCommand, Workspace: dir, MaxOutput: 1024})
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(res.Stdout) != "Agg hello" {
		t.Fatalf("%v %+v", err, res)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "out.txt")); string(b) != "ok" {
		t.Fatal("file not written")
	}
}
