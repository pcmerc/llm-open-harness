package chat

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/imagegen"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ToolRunCode runs Python in the sandbox on the chat's files.
const ToolRunCode = "run_code"

// codeDir is the hidden folder in a run's workspace that holds the code;
// files in hidden folders aren't kept.
const codeDir = ".harness"

// codeCommand runs the code. It is fixed: the code itself goes in a file,
// never on a command line.
const codeCommand = "MPLBACKEND=Agg MPLCONFIGDIR=/tmp/matplotlib exec python3 -B " + codeDir + "/run.py"

// Walk limits for finding the files a run wrote.
const (
	maxWalkEntries = 5000
	maxWalkDepth   = 6
	maxFileName    = 200
)

// Code is code execution in Chat: the run_code tool and the Analyze
// button (Request.Analyze).
type Code struct {
	Exec sandbox.Executor
	Cfg  config.ChatCode
	// Workdir is where run workspaces are made; it must be a path the
	// sandbox can mount (under sandbox.workspace_root).
	Workdir string
	slots   chan struct{}
}

// NewCode wraps an executor for the runner.
func NewCode(exec sandbox.Executor, cfg config.ChatCode, workdir string) *Code {
	return &Code{Exec: exec, Cfg: cfg, Workdir: workdir, slots: make(chan struct{}, max(cfg.MaxConcurrent, 1))}
}

// Refusal says why a user with role may not run code, or "" when they may.
func (c *Code) Refusal(role string) string {
	switch {
	case c == nil || c.Exec == nil:
		return "code execution is not set up on this server"
	case len(c.Cfg.AllowedRoles) > 0 && !slices.Contains(c.Cfg.AllowedRoles, role):
		return "your role can't run code"
	}
	return ""
}

// codeError is a run that couldn't start, with a message for the model.
type codeError struct{ msg string }

func (e *codeError) Error() string { return e.msg }

// codeRun is one finished run.
type codeRun struct {
	res     *sandbox.Result
	files   []AttachmentInfo // new or changed files kept
	skipped []string         // files the run wrote that weren't kept, with why
	missing []string         // chat files not copied in (workspace limit)
}

// workspaceFile is a chat file copied into a run.
type workspaceFile struct {
	path string
	sum  [32]byte
}

// chatFiles lists the files of the answer being written on path, newest
// first: the user's attachments and files earlier answers (and this one)
// made. A later file with the same name hides an earlier one.
func chatFiles(path []*store.ChatMessage, cur *store.ChatMessage) []string {
	var ids []string
	if cur != nil {
		ids = append(ids, reversed(cur.Attachments)...)
	}
	for i := len(path) - 1; i >= 0; i-- {
		ids = append(ids, reversed(path[i].Attachments)...)
	}
	return ids
}

func reversed(s []string) []string {
	out := slices.Clone(s)
	slices.Reverse(out)
	return out
}

// workspacePath turns a file's name into a relative path in the
// workspace: each segment is cleaned, and nothing can climb out.
func workspacePath(name string) string {
	var segs []string
	for _, seg := range strings.FieldsFunc(name, func(r rune) bool { return r == '/' || r == '\\' }) {
		seg = strings.Map(func(r rune) rune {
			if unicode.IsControl(r) || r == ':' || r == '*' || r == '?' || r == '"' || r == '<' || r == '>' || r == '|' {
				return '_'
			}
			return r
		}, strings.TrimSpace(seg))
		if seg == "" || seg == "." || seg == ".." {
			continue
		}
		if len(seg) > maxFileName {
			cut := maxFileName
			for cut > 0 && !utf8.RuneStart(seg[cut]) {
				cut--
			}
			seg = seg[:cut]
		}
		segs = append(segs, seg)
	}
	if len(segs) == 0 {
		return "file"
	}
	if len(segs) > maxWalkDepth-1 {
		segs = segs[len(segs)-(maxWalkDepth-1):]
	}
	return strings.Join(segs, "/")
}

// hidden reports whether a relative path is in a hidden file or folder,
// which runs may use for caches and which aren't kept.
func hidden(rel string) bool {
	for _, seg := range strings.Split(rel, "/") {
		if strings.HasPrefix(seg, ".") {
			return true
		}
	}
	return false
}

// listFiles describes the chat's files for the prompt: what a run finds
// in its working directory.
func (r *Runner) listFiles(ctx context.Context, req Request, path []*store.ChatMessage) []string {
	seen := map[string]bool{}
	var out []string
	for _, id := range chatFiles(path, nil) {
		a, err := r.Store.GetChatAttachment(ctx, id)
		if err != nil || a.ChatID != req.Chat.ID && a.UserID != req.User.ID {
			continue
		}
		p := workspacePath(a.Name)
		if seen[p] {
			continue
		}
		seen[p] = true
		out = append(out, fmt.Sprintf("%q (%s, %s)", p, a.MediaType, byteSize(a.Size)))
		if len(out) >= 50 {
			break
		}
	}
	return out
}

func byteSize(n int64) string {
	switch {
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%.0f KB", float64(n)/(1<<10))
	}
	return fmt.Sprintf("%d bytes", n)
}

func (c *Code) acquire(ctx context.Context) error {
	select {
	case c.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return context.Cause(ctx)
	}
}

func (c *Code) release() { <-c.slots }

// runCode runs code for req's answer on a copy of the chat's files, in
// the sandbox with no network, and keeps the files it writes as
// attachments of the answer.
func (r *Runner) runCode(ctx context.Context, req Request, st *turnState, send Emit, path []*store.ChatMessage, code string) (*codeRun, error) {
	c := r.Code
	if why := c.Refusal(req.User.Role); why != "" {
		return nil, &codeError{"Code execution is off: " + why + "."}
	}
	switch {
	case strings.TrimSpace(code) == "":
		return nil, &codeError{"There is no code to run."}
	case len(code) > c.Cfg.MaxCodeBytes:
		return nil, &codeError{fmt.Sprintf("The code is longer than %s; split it into smaller runs.", byteSize(int64(c.Cfg.MaxCodeBytes)))}
	case strings.IndexByte(code, 0) >= 0:
		return nil, &codeError{"The code holds a NUL byte."}
	}
	if err := c.acquire(ctx); err != nil {
		return nil, err
	}
	defer c.release()

	if err := os.MkdirAll(c.Workdir, 0o750); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp(c.Workdir, "code-")
	if err != nil {
		return nil, err
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Warn("chat: remove code workspace", "err", err)
		}
	}()
	if err := os.Chmod(dir, 0o755); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	st.mu.Lock()
	cur := *st.msg
	st.mu.Unlock()
	run := &codeRun{}
	copied, err := r.copyFiles(ctx, req, root, chatFiles(path, &cur), run)
	if err != nil {
		return nil, err
	}
	if err := root.Mkdir(codeDir, 0o755); err != nil {
		return nil, err
	}
	if err := root.WriteFile(codeDir+"/run.py", []byte(code), 0o644); err != nil {
		return nil, err
	}
	start := time.Now()
	res, err := c.Exec.Exec(ctx, sandbox.Request{Command: codeCommand, Workspace: dir, Timeout: c.Cfg.Timeout, MaxOutput: c.Cfg.MaxOutputBytes})
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		// The sandbox's error can name hosts and paths: log it, tell the model less.
		slog.Warn("chat: code run failed to start", "chat", req.Chat.ID, "err", err)
		r.audit(ctx, req.User.ID, "chat.code.run", req.Chat.ID, map[string]any{"ok": false, "error": "sandbox"})
		return nil, &codeError{"The sandbox couldn't run the code. Tell the user code execution isn't working right now."}
	}
	run.res = res
	outs, err := collectOutputs(root, copied, c.Cfg, run)
	if err != nil {
		slog.Warn("chat: read code outputs", "chat", req.Chat.ID, "err", err)
	}
	if err := r.keepOutputs(ctx, req, st, send, outs, run); err != nil {
		return run, err
	}
	r.audit(ctx, req.User.ID, "chat.code.run", req.Chat.ID, map[string]any{
		"ok": res.ExitCode == 0 && !res.TimedOut, "exit_code": res.ExitCode, "timed_out": res.TimedOut,
		"ms": time.Since(start).Milliseconds(), "files": len(run.files), "code_bytes": len(code),
	})
	return run, nil
}

// copyFiles writes the chat's files (ids, newest first) into root and
// returns what was written, by path.
func (r *Runner) copyFiles(ctx context.Context, req Request, root *os.Root, ids []string, run *codeRun) (map[string]workspaceFile, error) {
	c := r.Code
	copied := map[string]workspaceFile{}
	room := c.Cfg.MaxWorkspaceBytes
	for _, id := range ids {
		a, err := r.Store.GetChatAttachment(ctx, id)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, err
		}
		// Only this chat's files and the user's own uploads.
		if a.ChatID != req.Chat.ID && a.UserID != req.User.ID {
			continue
		}
		p := workspacePath(a.Name)
		if _, ok := copied[p]; ok {
			continue // a newer file has this name
		}
		if int64(len(a.Data)) > room {
			run.missing = append(run.missing, p)
			continue
		}
		if dir := path.Dir(p); dir != "." {
			if err := root.MkdirAll(dir, 0o755); err != nil {
				run.missing = append(run.missing, p)
				continue
			}
		}
		if err := root.WriteFile(p, a.Data, 0o644); err != nil {
			run.missing = append(run.missing, p)
			continue
		}
		room -= int64(len(a.Data))
		copied[p] = workspaceFile{path: p, sum: sha256.Sum256(a.Data)}
	}
	return copied, nil
}

// output is a file a run wrote that is kept.
type output struct {
	path string
	data []byte
}

// collectOutputs finds the regular files the run added or changed,
// outside hidden folders. Links are never followed, and every read goes
// through root, so a run can't point the server at files outside it.
func collectOutputs(root *os.Root, copied map[string]workspaceFile, cfg config.ChatCode, run *codeRun) ([]output, error) {
	var outs []output
	entries := 0
	err := fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable: skip it
		}
		if p == "." {
			return nil
		}
		entries++
		if entries > maxWalkEntries {
			run.skipped = append(run.skipped, "(more files than can be checked)")
			return fs.SkipAll
		}
		// Paths keep at most maxWalkDepth-1 segments (as workspacePath does).
		depth := strings.Count(p, "/") + 1
		if d.IsDir() && (hidden(p) || depth >= maxWalkDepth-1) {
			return fs.SkipDir
		}
		if hidden(p) || depth > maxWalkDepth-1 {
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		if info.Size() > cfg.MaxFileBytes {
			// A large file that was copied in is taken to be unchanged.
			if _, ok := copied[p]; !ok {
				run.skipped = append(run.skipped, p+" (larger than "+byteSize(cfg.MaxFileBytes)+")")
			}
			return nil
		}
		data, err := readRegular(root, p, cfg.MaxFileBytes)
		if err != nil {
			return nil
		}
		if w, ok := copied[p]; ok && w.sum == sha256.Sum256(data) {
			return nil // unchanged
		}
		if len(outs) >= cfg.MaxFiles {
			run.skipped = append(run.skipped, p+fmt.Sprintf(" (more than %d files)", cfg.MaxFiles))
			return nil
		}
		outs = append(outs, output{path: p, data: data})
		return nil
	})
	return outs, err
}

// readRegular reads a regular file through root, refusing anything else
// (the run may have swapped it for a link since the walk).
func readRegular(root *os.Root, p string, limit int64) ([]byte, error) {
	f, err := root.Open(p)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("too large")
	}
	return data, nil
}

// outputTypes names the media types of files runs commonly write;
// anything else is application/octet-stream. Pictures are checked before
// they are called pictures.
var outputTypes = map[string]string{
	".csv": "text/csv", ".tsv": "text/tab-separated-values", ".txt": "text/plain", ".md": "text/markdown",
	".json": "application/json", ".html": "text/html", ".svg": "image/svg+xml", ".pdf": "application/pdf",
	".xlsx": "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	".docx": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	".pptx": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	".xls":  "application/vnd.ms-excel", ".parquet": "application/vnd.apache.parquet", ".zip": "application/zip",
}

func outputMediaType(name string, data []byte) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".png", ".jpg", ".jpeg", ".webp":
		if mt, err := imagegen.Check(data, int64(len(data))+1); err == nil {
			return mt
		}
		return "application/octet-stream"
	case ".pdf":
		if !bytes.HasPrefix(data, []byte("%PDF-")) {
			return "application/octet-stream"
		}
	}
	if mt, ok := outputTypes[ext]; ok {
		return mt
	}
	return "application/octet-stream"
}

// keepOutputs stores the files a run wrote as attachments of the answer.
// A file an earlier run in the same answer wrote is replaced.
func (r *Runner) keepOutputs(ctx context.Context, req Request, st *turnState, send Emit, outs []output, run *codeRun) error {
	if len(outs) == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	st.mu.Lock()
	msg := *st.msg
	made := map[string]int{}
	for i, a := range st.images {
		made[a.Name] = i
	}
	st.mu.Unlock()
	for _, o := range outs {
		a := &store.ChatAttachment{UserID: req.User.ID, Name: o.path, MediaType: outputMediaType(o.path, o.data), Data: o.data, MessageID: msg.ID}
		st.mu.Lock()
		i, again := made[o.path]
		if again {
			a.ID = st.images[i].ID
		}
		st.mu.Unlock()
		var err error
		if again {
			err = r.Store.ReplaceGeneratedChatAttachment(ctx, a)
		} else {
			err = r.Store.AddGeneratedChatAttachment(ctx, &msg, a)
		}
		if err != nil {
			return err
		}
		info := AttachmentInfo{ID: a.ID, Name: a.Name, MediaType: a.MediaType, Size: a.Size}
		st.mu.Lock()
		if again {
			st.images[i] = info
		} else {
			made[o.path] = len(st.images)
			st.images = append(st.images, info)
			st.msg.Attachments = msg.Attachments
		}
		st.mu.Unlock()
		run.files = append(run.files, info)
	}
	st.mu.Lock()
	all := slices.Clone(st.images)
	st.mu.Unlock()
	send("attachments", map[string]any{"message_id": msg.ID, "attachments": all})
	return nil
}

// savedPrefix introduces the files a run saved, in what the model is told.
const savedPrefix = "Files saved; the user sees them below your answer and they stay available to later runs: "

// codeResultText is what the model is told about a run.
func codeResultText(run *codeRun) string {
	var b strings.Builder
	res := run.res
	fmt.Fprintf(&b, "exit code %d", res.ExitCode)
	if res.TimedOut {
		b.WriteString(" (timed out and was stopped)")
	}
	if res.Duration > 0 {
		fmt.Fprintf(&b, ", %.1fs", res.Duration.Seconds())
	}
	if res.Stdout != "" {
		b.WriteString("\nstdout:\n" + strings.TrimRight(res.Stdout, "\n"))
	}
	if res.Stderr != "" {
		b.WriteString("\nstderr:\n" + strings.TrimRight(res.Stderr, "\n"))
	}
	if res.Truncated {
		b.WriteString("\n[output cut off at the size limit: print less]")
	}
	if res.Stdout == "" && res.Stderr == "" {
		b.WriteString("\n(no output: print the results you need)")
	}
	if len(run.files) > 0 {
		var names []string
		for _, f := range run.files {
			names = append(names, fmt.Sprintf("%s (%s)", f.Name, byteSize(f.Size)))
		}
		b.WriteString("\n" + savedPrefix + strings.Join(names, ", "))
	}
	if len(run.skipped) > 0 {
		b.WriteString("\nNot kept: " + strings.Join(run.skipped, ", "))
	}
	if len(run.missing) > 0 {
		b.WriteString("\nNot copied in (the chat's files exceed the workspace limit): " + strings.Join(run.missing, ", "))
	}
	return b.String()
}

func codeSpec(cfg config.ChatCode) llm.ToolSpec {
	schema, _ := json.Marshal(map[string]any{
		"type": "object",
		"properties": map[string]any{
			"code": map[string]any{"type": "string", "description": "A complete Python 3 program"},
		},
		"required":             []string{"code"},
		"additionalProperties": false,
	})
	return llm.ToolSpec{
		Name: ToolRunCode,
		Description: "Run Python 3 in a sandbox with no network access, to analyse data, calculate, or make charts and files. " +
			"The working directory holds the chat's files (attachments and files earlier runs saved). Each run is a new process: " +
			"variables don't carry over, but files you save do. Print the results you need; output is cut off past " + byteSize(int64(cfg.MaxOutputBytes)) + ". " +
			"Save charts with matplotlib (savefig, e.g. chart.png) and tables or other results as files (e.g. summary.csv): " +
			"files you save are shown to the user below your answer, so don't write links or markdown images for them. " +
			"Common data libraries (pandas, numpy, matplotlib, openpyxl) are usually installed; if an import fails, use the standard library. " +
			fmt.Sprintf("A run stops after %s; at most %d runs per answer.", cfg.Timeout, cfg.MaxRuns),
		InputSchema: schema,
	}
}

// codePrompt adds code execution to the system prompt: the files a run
// sees and, for Analyze answers by models without tools, how to ask for
// a run.
func codePrompt(files []string, analyze, tools bool, cfg config.ChatCode) string {
	var b strings.Builder
	b.WriteString("\n\n## Running code\n")
	switch {
	case tools && analyze:
		b.WriteString("The user turned on Analyze: use the run_code tool to work with their data and to check calculations, rather than estimating.\n")
	case tools:
		b.WriteString("You can run Python with the run_code tool when calculating, analysing data or making a chart or file helps.\n")
	default:
		fmt.Fprintf(&b, "The user turned on Analyze, so you can run Python. To run code, write one fenced code block marked python (```python) and end your message right after it. "+
			"The app runs it in a sandbox with no network and replies with its output; then continue. Each run is a new process: variables don't carry over, but files saved in the working directory do. "+
			"Print the results you need. Save charts with matplotlib (savefig, e.g. chart.png) and tables as files (e.g. summary.csv): the user sees saved files below your answer. "+
			"Common data libraries (pandas, numpy, matplotlib, openpyxl) are usually installed. You can run code %d times in this answer; when you have what you need, answer without a python code block.\n", cfg.MaxRounds)
	}
	if len(files) == 0 {
		b.WriteString("The working directory has no files yet.")
	} else {
		b.WriteString("Files in the working directory: " + strings.Join(files, ", ") + ".")
	}
	return b.String()
}

// pythonBlockRe finds a fenced Python block in an answer.
var pythonBlockRe = regexp.MustCompile("(?s)(?:^|\n)[ \t]*```[ \t]*(?:python3?|py)[ \t]*\r?\n(.*?)\n[ \t]*```")

// splitPython finds the first Python block in text and returns the text
// before it and its code; ok is false when there is none.
func splitPython(text string) (before, code string, ok bool) {
	m := pythonBlockRe.FindStringSubmatchIndex(text)
	if m == nil {
		return "", "", false
	}
	return strings.TrimRight(text[:m[0]], " \t\r\n"), text[m[2]:m[3]], true
}

// textTurn rewrites run_code calls and their results as text, for a
// model without tool calling; other tool calls and results are left out.
func textTurn(turn []llm.Message) []llm.Message {
	runs := map[string]bool{}
	out := make([]llm.Message, 0, len(turn))
	for _, m := range turn {
		var blocks []llm.ContentBlock
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				if b.ToolName == ToolRunCode {
					runs[b.ToolUseID] = true
					blocks = append(blocks, llm.ContentBlock{Type: llm.BlockText, Text: "\n```python\n" + codeOf(b) + "\n```"})
				}
			case llm.BlockToolResult:
				if runs[b.ToolUseID] {
					blocks = append(blocks, llm.ContentBlock{Type: llm.BlockText, Text: "Output of the code:\n" + b.ToolOutput})
				}
			default:
				blocks = append(blocks, b)
			}
		}
		if len(blocks) > 0 {
			out = append(out, llm.Message{Role: m.Role, Content: blocks})
		}
	}
	return dropEmptyText(out)
}

// analyzeCall turns a Python block that the last answer of a model
// without tools wrote into a run_code call: the block becomes the call,
// and anything written after it (output the model imagined) is dropped.
// It returns false when there is no block, or no runs are left.
func (t *toolCtx) analyzeCall() (llm.ContentBlock, bool) {
	if t.r.Code == nil || t.codeRuns >= t.r.Code.Cfg.MaxRounds {
		return llm.ContentBlock{}, false
	}
	t.st.mu.Lock()
	defer t.st.mu.Unlock()
	n := len(t.st.turn)
	if n == 0 || t.st.turn[n-1].Role != llm.RoleAssistant {
		return llm.ContentBlock{}, false
	}
	last := t.st.turn[n-1]
	before, code, ok := splitPython(last.Text())
	if !ok {
		return llm.ContentBlock{}, false
	}
	input, _ := json.Marshal(map[string]string{"code": code})
	u := llm.ContentBlock{Type: llm.BlockToolUse, ToolUseID: "call_" + store.NewID(), ToolName: ToolRunCode, ToolInput: input}
	var blocks []llm.ContentBlock
	for _, b := range last.Content {
		if b.Type == llm.BlockThought {
			blocks = append(blocks, b)
		}
	}
	if before != "" {
		blocks = append(blocks, llm.ContentBlock{Type: llm.BlockText, Text: before})
	}
	t.st.turn[n-1] = llm.Message{Role: llm.RoleAssistant, Content: append(blocks, u)}
	t.st.dirty = true
	return u, true
}

func codeOf(u llm.ContentBlock) string {
	var in struct {
		Code string `json:"code"`
	}
	_ = json.Unmarshal(u.ToolInput, &in)
	return in.Code
}

// codeTool runs run_code for a model that calls tools, or a code block an
// Analyze answer wrote (as a run_code call).
func (t *toolCtx) codeTool(ctx context.Context, u llm.ContentBlock) llm.ContentBlock {
	if t.st == nil || t.r.Code == nil {
		return toolErr(u, "code execution is not available")
	}
	var in struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(u.ToolInput, &in); err != nil {
		return toolErr(u, "invalid input: "+err.Error())
	}
	cfg := t.r.Code.Cfg
	if t.codeRuns >= cfg.MaxRuns {
		return toolErr(u, fmt.Sprintf("At most %d runs can be made in one answer. Answer with what you have.", cfg.MaxRuns))
	}
	if cfg.Approval == config.CodeApprovalAlways {
		switch status := t.awaitApproval(ctx, u, in.Code); status {
		case store.ApprovalApproved:
		case store.ApprovalDenied:
			return toolErr(u, "The user declined to run this code. Ask what they want instead.")
		default:
			if ctx.Err() != nil {
				return toolErr(u, "the answer was stopped before the code was approved")
			}
			return toolErr(u, "Nobody approved running this code in time, so it didn't run. Tell the user what you wanted to do.")
		}
	}
	t.codeRuns++
	run, err := t.r.runCode(ctx, t.req, t.st, t.send, t.path, in.Code)
	var ce *codeError
	switch {
	case errors.As(err, &ce):
		return toolErr(u, ce.msg)
	case err != nil && run == nil:
		if ctx.Err() != nil {
			return toolErr(u, "the answer was stopped while the code ran")
		}
		slog.Warn("chat: code run", "chat", t.req.Chat.ID, "err", err)
		return toolErr(u, "The code couldn't be run.")
	case err != nil:
		slog.Warn("chat: keep code outputs", "chat", t.req.Chat.ID, "err", err)
	}
	out := codeResultText(run)
	if t.analyzeText && t.codeRuns >= cfg.MaxRounds {
		out += "\nThat was the last run for this answer: answer now, without a python code block."
	}
	return llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: u.ToolUseID, ToolOutput: out, IsError: run.res.ExitCode != 0 || run.res.TimedOut}
}
