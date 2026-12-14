// Package tools defines the tool interface and built-in tools.
//
// Security model: tool input is model output and is therefore untrusted.
// Every tool validates its input with a strict decoder, file tools are
// confined to the session workspace via os.Root (which rejects "..", absolute
// paths and symlink escapes at the syscall level), and command execution only
// happens through a sandbox.Executor.
package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/sandbox"
	"github.com/pcmerc/llm-open-harness/internal/skills"
)

// Env is the per-session execution context handed to tools.
type Env struct {
	Root      *os.Root // confined workspace handle
	RootPath  string   // absolute host path (for sandbox mounts only)
	Exec      sandbox.Executor
	MaxOutput int
	// ProxyURL, when set, issues the egress proxy URL (with a grant valid
	// for about timeout) for one sandboxed command.
	ProxyURL func(timeout time.Duration) (string, error)
	// ToolOutput, when set, returns the stored output of an earlier tool
	// call in this session by its tool call id (for read_tool_output).
	ToolOutput func(ctx context.Context, id string) (string, bool, error)
	// Skills, when set, are the skills of the user running the session;
	// SkillScripts runs their scripts (nil: scripts are off).
	Skills       skills.Catalog
	SkillScripts *skills.Scripts
}

// Tool is a capability exposed to the model.
type Tool interface {
	Spec() llm.ToolSpec
	// Subject extracts the primary argument (command, path, URL) that policy
	// rules match against. Must not fail; return "" if unparsable.
	Subject(input json.RawMessage) string
	// ReadOnly tools never mutate state; policy may auto-allow them.
	ReadOnly() bool
	Run(ctx context.Context, env *Env, input json.RawMessage) (string, error)
}

// RoleScoped is implemented by tools that only some roles may use (e.g. MCP
// tools restricted by the administrator). Tools without it are available to
// every role.
type RoleScoped interface {
	AllowedFor(role string) bool
}

// Registry holds the tools available to a run. It is safe for concurrent
// use: MCP servers that come up after startup add their tools while runs
// are in progress. Tools are never removed.
type Registry struct {
	mu    sync.RWMutex
	tools map[string]Tool
}

func NewRegistry(ts ...Tool) *Registry {
	r := &Registry{tools: map[string]Tool{}}
	for _, t := range ts {
		r.Add(t)
	}
	return r
}

// Add registers t. Later registrations never replace earlier ones, so an MCP
// server cannot shadow a built-in tool.
func (r *Registry) Add(t Tool) bool {
	name := t.Spec().Name
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.tools[name]; dup {
		return false
	}
	r.tools[name] = t
	return true
}

func allowed(t Tool, role string) bool {
	rs, ok := t.(RoleScoped)
	return !ok || rs.AllowedFor(role)
}

// Get returns the named tool if role may use it.
func (r *Registry) Get(name, role string) (Tool, bool) {
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok || !allowed(t, role) {
		return nil, false
	}
	return t, true
}

// Specs returns the specs of tools role may use, sorted by name (stable
// prompts help caching).
func (r *Registry) Specs(role string) []llm.ToolSpec {
	r.mu.RLock()
	out := make([]llm.ToolSpec, 0, len(r.tools))
	for _, t := range r.tools {
		if allowed(t, role) {
			out = append(out, t.Spec())
		}
	}
	r.mu.RUnlock()
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// decode strictly unmarshals tool input, rejecting unknown fields.
func decode(input json.RawMessage, v any) error {
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(input))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("invalid tool input: %w", err)
	}
	return nil
}

// Truncate caps s to max bytes on a UTF-8 boundary with a marker.
func Truncate(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n…[truncated %d bytes]", len(s)-cut)
}

// TruncateMiddle caps s to about max bytes, keeping its start and its end
// (where errors and summaries usually are), cut on UTF-8 boundaries.
func TruncateMiddle(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	head, tail := runeFloor(s, max*2/5), runeCeil(s, len(s)-(max-max*2/5))
	if tail < head {
		tail = head
	}
	return s[:head] + fmt.Sprintf("\n…[%d bytes omitted]…\n", tail-head) + s[tail:]
}

// runeFloor moves i back to the start of the rune it falls in.
func runeFloor(s string, i int) int {
	if i >= len(s) {
		return len(s)
	}
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

// runeCeil moves i forward to the start of the next rune.
func runeCeil(s string, i int) int {
	if i <= 0 {
		return 0
	}
	for i < len(s) && !utf8.RuneStart(s[i]) {
		i++
	}
	return i
}

func schema(s string) json.RawMessage { return json.RawMessage(s) }

func sandboxReq(env *Env, command string, timeout time.Duration) sandbox.Request {
	return sandbox.Request{Command: command, Workspace: env.RootPath, Timeout: timeout, MaxOutput: env.MaxOutput}
}

// Builtins returns the default tool set. httpAllow enables http_fetch when non-empty.
func Builtins(httpAllow []string) []Tool {
	ts := []Tool{ReadFile{}, WriteFile{}, EditFile{}, ListDir{}, SearchFiles{}, Bash{}, Plan{}, ReadToolOutput{}}
	if len(httpAllow) > 0 {
		ts = append(ts, NewHTTPFetch(httpAllow))
	}
	return ts
}
