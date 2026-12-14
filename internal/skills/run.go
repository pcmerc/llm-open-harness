package skills

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
)

// Summary is a skill as listed to a model and in the app.
type Summary struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Shared      bool   `json:"shared"`
}

// Catalog gives the skills one user may use (their own and shared ones).
type Catalog interface {
	List(ctx context.Context) ([]Summary, error)
	// Load returns the named skill; ok is false when there is none.
	Load(ctx context.Context, name string) (b *Bundle, ok bool, err error)
}

// Tool names, the same in Chat and in coding sessions.
const (
	ToolUse    = "use_skill"
	ToolRead   = "read_skill_file"
	ToolScript = "run_skill_script"
)

// Tool specs.
var (
	UseSpec = llm.ToolSpec{
		Name:        ToolUse,
		Description: "Load a skill's instructions by name. Use it when a skill listed in the system prompt fits the task, before you start the task, and follow what it says.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The skill's name"}},"required":["name"],"additionalProperties":false}`),
	}
	ReadSpec = llm.ToolSpec{
		Name:        ToolRead,
		Description: "Read one of the files a skill bundles (listed when you load the skill), such as a reference or a template.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The skill's name"},"path":{"type":"string","description":"The file's path in the skill, e.g. reference/forms.md"}},"required":["name","path"],"additionalProperties":false}`),
	}
	ScriptSpec = llm.ToolSpec{
		Name:        ToolScript,
		Description: "Run a script a skill bundles (.py, .sh or .js) in an isolated sandbox without network. The skill's files are in .skills/<name>/ and the script runs from the folder above it. Returns its output.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string","description":"The skill's name"},"script":{"type":"string","description":"The script's path in the skill, e.g. scripts/fill_form.py"},"args":{"type":"array","items":{"type":"string"},"maxItems":20,"description":"Arguments passed to the script"}},"required":["name","script"],"additionalProperties":false}`),
	}
)

// Input is the input of the skill tools.
type Input struct {
	Name   string   `json:"name"`
	Path   string   `json:"path,omitempty"`
	Script string   `json:"script,omitempty"`
	Args   []string `json:"args,omitempty"`
}

// escape keeps text from closing or opening the tags it is put in.
func escape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\"", "&quot;").Replace(s)
}

// closeTag neutralises a closing tag inside a block of text.
func closeTag(s, tag string) string {
	return strings.ReplaceAll(s, "</"+tag, "<\\/"+tag)
}

// maxListed bounds the skills listed in a system prompt.
const maxListed = 100

// PromptSection lists the skills for a system prompt. withTools says the
// model can load them with use_skill; otherwise the user starts one by
// typing /name, or the app picks one.
func PromptSection(list []Summary, withTools bool) string {
	if len(list) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Skills\n")
	if withTools {
		b.WriteString("Skills are instructions for particular tasks, written by the user or their organization. When one below fits the user's request, load it with use_skill before you start, then follow it. Don't load skills that don't fit.\n")
	} else {
		b.WriteString("Skills are instructions for particular tasks, written by the user or their organization. When the app gives you one with a message, follow it for that request.\n")
	}
	for i, s := range list {
		if i == maxListed {
			fmt.Fprintf(&b, "(%d more not listed)\n", len(list)-maxListed)
			break
		}
		fmt.Fprintf(&b, "- %s: %s\n", s.Name, escape(s.Description))
	}
	return b.String()
}

// Render is a loaded skill as a model reads it: its instructions and the
// list of its other files. inline adds the other text files too while
// they fit in budget bytes (for models that can't call read_skill_file).
func Render(b *Bundle, inline bool, budget int) string {
	var s strings.Builder
	fmt.Fprintf(&s, "<skill name=\"%s\">\n%s\n</skill>\n", b.Name, closeTag(strings.TrimSpace(b.Body), "skill"))
	others := b.Paths()[1:]
	if len(others) == 0 {
		return s.String()
	}
	used := s.Len()
	var listed []string
	for _, p := range others {
		c := b.Files[p]
		if inline && used+len(c)+100 <= budget {
			fmt.Fprintf(&s, "<skill_file skill=\"%s\" path=\"%s\">\n%s\n</skill_file>\n", b.Name, escape(p), closeTag(c, "skill_file"))
			used += len(c) + 100
			continue
		}
		listed = append(listed, p)
	}
	if len(listed) > 0 {
		s.WriteString("Other files in this skill: " + strings.Join(listed, ", ") + "\n")
		if !inline {
			s.WriteString("Read them with read_skill_file when the instructions call for them.\n")
		}
	}
	return s.String()
}

// ReadFile returns one file of a skill for read_skill_file.
func ReadFile(b *Bundle, p string) (string, error) {
	cp, err := CleanPath(strings.TrimPrefix(p, "./"))
	if err != nil {
		return "", err
	}
	c, ok := b.Files[cp]
	if !ok {
		return "", fmt.Errorf("the skill %s has no file %s (it has: %s)", b.Name, cp, strings.Join(b.Paths(), ", "))
	}
	return fmt.Sprintf("<skill_file skill=\"%s\" path=\"%s\">\n%s\n</skill_file>", b.Name, escape(cp), closeTag(c, "skill_file")), nil
}

// interpreters run scripts by extension.
var interpreters = map[string]string{".py": "python3", ".sh": "sh", ".js": "node"}

// Interpreters lists the script types that can run.
func Interpreters() []string {
	out := make([]string, 0, len(interpreters))
	for e := range interpreters {
		out = append(out, e)
	}
	sort.Strings(out)
	return out
}

// quote makes s one shell word.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

const (
	maxArgs     = 20
	maxArgBytes = 4000
)

// Command is the shell command that runs script of skill name, copied to
// .skills/<name>/, with args. Every part is quoted; nothing comes from
// the model unquoted.
func Command(b *Bundle, script string, args []string) (string, error) {
	cp, err := CleanPath(strings.TrimPrefix(script, "./"))
	if err != nil {
		return "", err
	}
	if _, ok := b.Files[cp]; !ok {
		return "", fmt.Errorf("the skill %s has no file %s", b.Name, cp)
	}
	interp, ok := interpreters[path.Ext(cp)]
	if !ok {
		return "", fmt.Errorf("only %s scripts can run", strings.Join(Interpreters(), ", "))
	}
	if len(args) > maxArgs {
		return "", fmt.Errorf("at most %d arguments", maxArgs)
	}
	parts := []string{interp, quote(".skills/" + b.Name + "/" + cp)}
	for _, a := range args {
		if len(a) > maxArgBytes || strings.IndexByte(a, 0) >= 0 {
			return "", errors.New("an argument is too long or holds a NUL byte")
		}
		parts = append(parts, quote(a))
	}
	return strings.Join(parts, " "), nil
}

// Install writes a skill's files to .skills/<name>/ in root, replacing an
// earlier copy. os.Root confines every write to root.
func Install(root *os.Root, b *Bundle) error {
	if !ValidName(b.Name) {
		return errors.New("invalid skill name")
	}
	dir := ".skills/" + b.Name
	if err := root.RemoveAll(dir); err != nil {
		return err
	}
	for _, p := range b.Paths() {
		full := dir + "/" + p
		if err := root.MkdirAll(path.Dir(full), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if _, ok := interpreters[path.Ext(p)]; ok {
			mode = 0o755
		}
		if err := root.WriteFile(full, []byte(b.Files[p]), mode); err != nil {
			return err
		}
	}
	return nil
}

// Scripts runs skill scripts in the sandbox.
type Scripts struct {
	Exec      sandbox.Executor
	Timeout   time.Duration
	MaxOutput int
	// Workdir is where runs without a workspace (Chat) get a scratch
	// folder; it must be a path the sandbox can mount.
	Workdir string
}

// Run copies the skill into root (a workspace at rootPath) and runs the
// script there, with no network: the request carries no egress grant.
func (s *Scripts) Run(ctx context.Context, root *os.Root, rootPath string, b *Bundle, script string, args []string) (string, bool, error) {
	cmd, err := Command(b, script, args)
	if err != nil {
		return "", false, err
	}
	if err := Install(root, b); err != nil {
		return "", false, fmt.Errorf("copying the skill: %v", err)
	}
	res, err := s.Exec.Exec(ctx, sandbox.Request{Command: cmd, Workspace: rootPath, Timeout: s.Timeout, MaxOutput: s.MaxOutput})
	if err != nil {
		return "", false, err
	}
	var out strings.Builder
	fmt.Fprintf(&out, "exit code %d", res.ExitCode)
	if res.TimedOut {
		out.WriteString(" (timed out)")
	}
	if res.Stdout != "" {
		out.WriteString("\nstdout:\n" + res.Stdout)
	}
	if res.Stderr != "" {
		out.WriteString("\nstderr:\n" + res.Stderr)
	}
	if res.Truncated {
		out.WriteString("\n[output cut off at the size limit]")
	}
	return out.String(), res.ExitCode == 0 && !res.TimedOut, nil
}

// RunScratch runs a script in a scratch workspace that is removed after.
func (s *Scripts) RunScratch(ctx context.Context, b *Bundle, script string, args []string) (string, bool, error) {
	if err := os.MkdirAll(s.Workdir, 0o750); err != nil {
		return "", false, err
	}
	dir, err := os.MkdirTemp(s.Workdir, "skill-")
	if err != nil {
		return "", false, err
	}
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o755); err != nil {
		return "", false, err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", false, err
	}
	defer root.Close()
	return s.Run(ctx, root, dir, b, script, args)
}

// Invocation reads a skill invocation at the start of a message: "/name",
// alone or followed by whitespace and the request.
func Invocation(text string) (string, bool) {
	rest, ok := strings.CutPrefix(strings.TrimLeft(text, " \t\r\n"), "/")
	if !ok {
		return "", false
	}
	end := strings.IndexAny(rest, " \t\r\n")
	if end < 0 {
		end = len(rest)
	}
	name := rest[:end]
	return name, ValidName(name)
}
