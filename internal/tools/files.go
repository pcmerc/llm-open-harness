package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
)

const maxFileRead = 2 << 20 // 2 MiB
const maxFileWrite = 4 << 20

// cleanRel normalizes a model-supplied path to a workspace-relative path.
// os.Root enforces confinement; this just gives friendlier errors.
func cleanRel(p string) (string, error) {
	if p == "" {
		return ".", nil
	}
	if strings.ContainsRune(p, 0) {
		return "", errors.New("path contains NUL")
	}
	p = strings.TrimPrefix(p, "/workspace/")
	if p == "/workspace" {
		return ".", nil
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("path %q must be relative to the workspace", p)
	}
	c := path.Clean(filepath.ToSlash(p))
	if c == ".." || strings.HasPrefix(c, "../") {
		return "", fmt.Errorf("path %q escapes the workspace", p)
	}
	return c, nil
}

func pathSubject(input json.RawMessage) string {
	var v struct {
		Path string `json:"path"`
	}
	_ = json.Unmarshal(input, &v)
	return v.Path
}

// ---- read_file ----

type ReadFile struct{}

func (ReadFile) ReadOnly() bool                    { return true }
func (ReadFile) Subject(in json.RawMessage) string { return pathSubject(in) }
func (ReadFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "read_file",
		Description: "Read a UTF-8 text file from the workspace. Returns lines prefixed with line numbers. Use offset/limit for large files.",
		InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","minimum":1,"description":"1-based start line"},"limit":{"type":"integer","minimum":1}},"required":["path"],"additionalProperties":false}`),
	}
}

func (ReadFile) Run(_ context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	p, err := cleanRel(in.Path)
	if err != nil {
		return "", err
	}
	f, err := env.Root.Open(p)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		return "", fmt.Errorf("%s is a directory", p)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxFileRead+1))
	if err != nil {
		return "", err
	}
	truncated := len(data) > maxFileRead
	if truncated {
		data = data[:maxFileRead]
	}
	lines := strings.Split(string(data), "\n")
	start := 1
	if in.Offset > 0 {
		start = in.Offset
	}
	end := len(lines)
	if in.Limit > 0 && start-1+in.Limit < end {
		end = start - 1 + in.Limit
	}
	var b strings.Builder
	for i := start; i <= end && i <= len(lines); i++ {
		fmt.Fprintf(&b, "%6d\t%s\n", i, lines[i-1])
	}
	if truncated {
		b.WriteString("…[file larger than 2 MiB, truncated]\n")
	}
	return b.String(), nil
}

// ---- write_file ----

type WriteFile struct{}

func (WriteFile) ReadOnly() bool                    { return false }
func (WriteFile) Subject(in json.RawMessage) string { return pathSubject(in) }
func (WriteFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "write_file",
		Description: "Create or overwrite a file in the workspace with the given content. Parent directories are created.",
		InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"],"additionalProperties":false}`),
	}
}

func (WriteFile) Run(_ context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		Path    string `json:"path"`
		Content string `json:"content"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	if len(in.Content) > maxFileWrite {
		return "", fmt.Errorf("content exceeds %d bytes", maxFileWrite)
	}
	p, err := cleanRel(in.Path)
	if err != nil {
		return "", err
	}
	if dir := path.Dir(p); dir != "." {
		if err := env.Root.MkdirAll(dir, 0o755); err != nil {
			return "", err
		}
	}
	if err := env.Root.WriteFile(p, []byte(in.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(in.Content), p), nil
}

// ---- edit_file ----

type EditFile struct{}

func (EditFile) ReadOnly() bool                    { return false }
func (EditFile) Subject(in json.RawMessage) string { return pathSubject(in) }
func (EditFile) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "edit_file",
		Description: "Replace an exact string in a file. old_string must occur exactly once unless replace_all is true.",
		InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean"}},"required":["path","old_string","new_string"],"additionalProperties":false}`),
	}
}

func (EditFile) Run(_ context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		Path       string `json:"path"`
		Old        string `json:"old_string"`
		New        string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	if in.Old == "" {
		return "", errors.New("old_string must not be empty")
	}
	p, err := cleanRel(in.Path)
	if err != nil {
		return "", err
	}
	data, err := env.Root.ReadFile(p)
	if err != nil {
		return "", err
	}
	if len(data) > maxFileWrite {
		return "", errors.New("file too large to edit")
	}
	s := string(data)
	n := strings.Count(s, in.Old)
	switch {
	case n == 0:
		return "", errors.New("old_string not found")
	case n > 1 && !in.ReplaceAll:
		return "", fmt.Errorf("old_string occurs %d times; add context or set replace_all", n)
	}
	if in.ReplaceAll {
		s = strings.ReplaceAll(s, in.Old, in.New)
	} else {
		s = strings.Replace(s, in.Old, in.New, 1)
	}
	if err := env.Root.WriteFile(p, []byte(s), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("replaced %d occurrence(s) in %s", map[bool]int{true: n, false: 1}[in.ReplaceAll], p), nil
}

// ---- list_dir ----

type ListDir struct{}

func (ListDir) ReadOnly() bool                    { return true }
func (ListDir) Subject(in json.RawMessage) string { return pathSubject(in) }
func (ListDir) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "list_dir",
		Description: "List entries of a workspace directory (non-recursive). Directories end with '/'.",
		InputSchema: schema(`{"type":"object","properties":{"path":{"type":"string"}},"additionalProperties":false}`),
	}
}

func (ListDir) Run(_ context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		Path string `json:"path"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	p, err := cleanRel(in.Path)
	if err != nil {
		return "", err
	}
	entries, err := fs.ReadDir(env.Root.FS(), p)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	for i, e := range entries {
		if i >= 1000 {
			fmt.Fprintf(&b, "…[%d more entries]\n", len(entries)-i)
			break
		}
		name := e.Name()
		if e.IsDir() {
			name += "/"
		}
		b.WriteString(name + "\n")
	}
	if b.Len() == 0 {
		return "(empty)", nil
	}
	return b.String(), nil
}

// ---- search_files ----

type SearchFiles struct{}

func (SearchFiles) ReadOnly() bool { return true }
func (SearchFiles) Subject(in json.RawMessage) string {
	var v struct {
		Pattern string `json:"pattern"`
	}
	_ = json.Unmarshal(in, &v)
	return v.Pattern
}
func (SearchFiles) Spec() llm.ToolSpec {
	return llm.ToolSpec{
		Name:        "search_files",
		Description: "Search workspace files with a regular expression (RE2). Returns path:line:text matches. Optional glob filters file names (e.g. *.go).",
		InputSchema: schema(`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string"},"glob":{"type":"string"},"max_results":{"type":"integer","minimum":1,"maximum":1000}},"required":["pattern"],"additionalProperties":false}`),
	}
}

func (SearchFiles) Run(ctx context.Context, env *Env, input json.RawMessage) (string, error) {
	var in struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Glob       string `json:"glob"`
		MaxResults int    `json:"max_results"`
	}
	if err := decode(input, &in); err != nil {
		return "", err
	}
	if len(in.Pattern) > 1000 {
		return "", errors.New("pattern too long")
	}
	re, err := regexp.Compile(in.Pattern) // RE2: linear time, no ReDoS
	if err != nil {
		return "", err
	}
	if in.MaxResults == 0 {
		in.MaxResults = 200
	}
	p, err := cleanRel(in.Path)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	count, scanned := 0, 0
	stop := errors.New("stop")
	err = fs.WalkDir(env.Root.FS(), p, func(fp string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "node_modules", "vendor", ".venv":
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if in.Glob != "" {
			if ok, _ := path.Match(in.Glob, d.Name()); !ok {
				return nil
			}
		}
		scanned++
		if scanned > 20000 {
			return stop
		}
		info, err := d.Info()
		if err != nil || info.Size() > maxFileRead {
			return nil
		}
		data, err := fs.ReadFile(env.Root.FS(), fp)
		if err != nil || !isText(data) {
			return nil
		}
		for i, line := range strings.Split(string(data), "\n") {
			if re.MatchString(line) {
				if len(line) > 300 {
					line = line[:300] + "…"
				}
				fmt.Fprintf(&b, "%s:%d:%s\n", fp, i+1, line)
				count++
				if count >= in.MaxResults {
					return stop
				}
			}
		}
		return nil
	})
	if err != nil && err != stop {
		return "", err
	}
	if count == 0 {
		return "no matches", nil
	}
	return b.String(), nil
}

func isText(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	for _, c := range b[:n] {
		if c == 0 {
			return false
		}
	}
	return true
}
