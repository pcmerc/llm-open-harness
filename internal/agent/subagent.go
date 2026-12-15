package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

// SubagentToolName is the tool the agent uses to hand a task to a subagent.
const SubagentToolName = "run_subagent"

// Built-in subagents.
const (
	SubagentExplore = "explore"
	SubagentGeneral = "general"
)

// Subagent events.
const (
	EvSubagentStarted  = "subagent_started"
	EvSubagentFinished = "subagent_finished"
)

const subagentPrompt = `You are a subagent: the main agent handed you one task, which is the first message. You work in the same workspace as the main agent, through tools, and nobody can answer questions: decide for yourself, and say in your report what you assumed.
You can't see the main agent's conversation, and the user doesn't read your messages: only your final reply is returned to the main agent.
When the task is done, or you can't go further, stop calling tools and reply with a concise report: what you found or changed, with file paths and line numbers where useful, how you checked it, and anything left open.`

const exploreNote = `You only have read-only tools: look, don't change anything.`

// toolUseKey carries the id of the tool call being run, so the subagent
// tool can tag its events with it.
type toolUseKey struct{}

func toolUseID(ctx context.Context) string {
	id, _ := ctx.Value(toolUseKey{}).(string)
	return id
}

// subagents is what one run needs to start subagents.
type subagents struct {
	r        *Runner
	sess     *store.Session
	user     *store.User
	env      *tools.Env
	model    registry.Model // the session's
	disabled map[string]bool
	extra    map[string]tools.Tool // this run's extra tools (web search, repository)
	repo     map[string]bool       // names of repository tools: not for parallel subagents
	base     string                // the system prompt without the parent-only parts
	repoNote string
	defs     []config.SubagentDef // admin, then project definitions
	deny     bool                 // DenyApprovals
	started  atomic.Int32
}

type subagentInput struct {
	Agent       string `json:"agent"`
	Description string `json:"description"`
	Task        string `json:"task"`
	Model       string `json:"model"`
}

// def resolves a subagent name to its definition; ok is false for an
// unknown name. Built-ins have no definition.
func (s *subagents) def(name string) (config.SubagentDef, bool) {
	if name == SubagentExplore || name == SubagentGeneral {
		return config.SubagentDef{Name: name}, true
	}
	// Project definitions come last and win over admin ones.
	for i := len(s.defs) - 1; i >= 0; i-- {
		if s.defs[i].Name == name {
			return s.defs[i], true
		}
	}
	return config.SubagentDef{}, false
}

// available lists the tools a subagent could be given: this run's tools
// except the subagent tool itself and the plan, which belongs to the main
// agent.
func (s *subagents) available() map[string]tools.Tool {
	out := map[string]tools.Tool{}
	for _, sp := range s.r.ToolSpecs(s.user.Role, s.disabled) {
		if t, ok := s.r.Tools.Get(sp.Name, s.user.Role); ok {
			out[sp.Name] = t
		}
	}
	for n, t := range s.extra {
		out[n] = t
	}
	delete(out, SubagentToolName)
	delete(out, tools.PlanToolName)
	return out
}

// toolsFor picks a subagent's tools and says whether it only reads, so
// that several can run at once.
func (s *subagents) toolsFor(d config.SubagentDef) (map[string]tools.Tool, bool) {
	all := s.available()
	readOnly := func() map[string]tools.Tool {
		out := map[string]tools.Tool{}
		for n, t := range all {
			if t.ReadOnly() && !s.repo[n] {
				out[n] = t
			}
		}
		return out
	}
	var picked map[string]tools.Tool
	switch {
	case d.Name == SubagentGeneral:
		picked = all
	case d.Name == SubagentExplore || len(d.Tools) == 0:
		picked = readOnly()
	default:
		picked = map[string]tools.Tool{}
		for _, n := range d.Tools {
			if t, ok := all[n]; ok {
				picked[n] = t
			}
		}
	}
	parallel := true
	for n, t := range picked {
		if !t.ReadOnly() || s.repo[n] {
			parallel = false
		}
	}
	return picked, parallel
}

// parallel reports whether a run_subagent call may run beside others.
func (s *subagents) parallel(input json.RawMessage) bool {
	var in subagentInput
	if json.Unmarshal(input, &in) != nil {
		return false
	}
	d, ok := s.def(in.Agent)
	if !ok {
		return false
	}
	_, p := s.toolsFor(d)
	return p
}

// pickModel resolves the model a subagent runs on.
func (s *subagents) pickModel(asked string, d config.SubagentDef) (registry.Model, error) {
	alias := asked
	if alias == "" {
		alias = d.Model
	}
	if alias == "" || alias == s.model.Alias {
		return s.model, nil
	}
	m, ok := s.r.Models.Model(alias)
	switch {
	case !ok:
		return m, fmt.Errorf("unknown model %q", alias)
	case !m.AllowedFor(s.user.Role):
		return m, fmt.Errorf("your role may not use model %q", alias)
	case !m.ToolsEnabled():
		return m, fmt.Errorf("model %q can't call tools", alias)
	}
	return m, nil
}

// toolModels lists the model aliases a subagent may run on.
func (s *subagents) toolModels() []string {
	var out []string
	for _, m := range s.r.Models.Models() {
		if m.AllowedFor(s.user.Role) && m.ToolsEnabled() {
			out = append(out, m.Alias)
		}
	}
	return out
}

// subagentTool is run_subagent for one run.
type subagentTool struct{ s *subagents }

func (t *subagentTool) Spec() llm.ToolSpec {
	var b strings.Builder
	b.WriteString("Hand a self-contained task to a subagent, which works in the same workspace with its own tools and returns a report. ")
	b.WriteString("Use it to explore or check things in parallel, or to keep long investigations out of your own context. ")
	b.WriteString("The subagent sees only the task you write, not this conversation, so include everything it needs: goal, relevant paths, constraints, and what to report.\n\nAgents:\n")
	b.WriteString("- explore: read-only tools (reading, listing and searching files). Several explore calls in one reply run at the same time.\n")
	b.WriteString("- general: all your tools, including running commands and editing files. Runs one at a time.\n")
	names := []string{SubagentExplore, SubagentGeneral}
	seen := map[string]bool{}
	for i := len(t.s.defs) - 1; i >= 0; i-- {
		d := t.s.defs[i]
		if seen[d.Name] {
			continue
		}
		seen[d.Name] = true
		names = append(names, d.Name)
		fmt.Fprintf(&b, "- %s: %s\n", d.Name, oneLine(d.Description, 300))
	}
	if ms := t.s.toolModels(); len(ms) > 1 {
		fmt.Fprintf(&b, "\nmodel (optional) picks another model for the subagent, e.g. a faster one for simple searches: %s. Default: %s.", strings.Join(ms, ", "), t.s.model.Alias)
	}
	type prop struct {
		Type        string   `json:"type"`
		Enum        []string `json:"enum,omitempty"`
		Description string   `json:"description"`
	}
	schema, err := json.Marshal(struct {
		Type       string          `json:"type"`
		Properties map[string]prop `json:"properties"`
		Required   []string        `json:"required"`
	}{
		Type: "object",
		Properties: map[string]prop{
			"agent":       {Type: "string", Enum: names, Description: "Which subagent"},
			"description": {Type: "string", Description: "A short label for the task, 3-8 words"},
			"task":        {Type: "string", Description: "The complete task: goal, context, paths, constraints and what to report"},
			"model":       {Type: "string", Description: "Optional model alias"},
		},
		Required: []string{"agent", "description", "task"},
	})
	if err != nil {
		schema = []byte(`{"type":"object"}`)
	}
	return llm.ToolSpec{Name: SubagentToolName, Description: b.String(), InputSchema: json.RawMessage(schema)}
}

func (t *subagentTool) Subject(input json.RawMessage) string {
	var in subagentInput
	_ = json.Unmarshal(input, &in)
	return in.Agent + ": " + oneLine(in.Description, 120)
}

// ReadOnly: starting a subagent changes nothing by itself; each of its
// tool calls goes through the policy and approvals like the main agent's.
func (t *subagentTool) ReadOnly() bool { return true }

func (t *subagentTool) Run(ctx context.Context, _ *tools.Env, input json.RawMessage) (string, error) {
	var in subagentInput
	if err := json.Unmarshal(input, &in); err != nil {
		return "", fmt.Errorf("invalid input: %w", err)
	}
	return t.s.run(ctx, toolUseID(ctx), in)
}

func oneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return tools.Truncate(s, max)
}

// run runs one subagent to completion and returns its report.
func (s *subagents) run(ctx context.Context, agentID string, in subagentInput) (string, error) {
	r := s.r
	cfg := r.Cfg.Subagents
	d, ok := s.def(in.Agent)
	if !ok {
		return "", fmt.Errorf("unknown subagent %q", in.Agent)
	}
	task := strings.TrimSpace(in.Task)
	if task == "" {
		return "", errors.New("task is required")
	}
	if len(task) > 100000 {
		return "", errors.New("task is too long (max 100000 bytes)")
	}
	model, err := s.pickModel(in.Model, d)
	if err != nil {
		return "", err
	}
	if n := s.started.Add(1); int(n) > cfg.MaxPerRun {
		return "", fmt.Errorf("this run already started %d subagents (agent.subagents.max_per_run); continue without more", cfg.MaxPerRun)
	}
	picked, readOnly := s.toolsFor(d)
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	// Tools the subagent isn't given look unknown to it.
	disabled := map[string]bool{}
	for k, v := range s.disabled {
		disabled[k] = v
	}
	for _, sp := range r.Tools.Specs(s.user.Role) {
		if _, ok := picked[sp.Name]; !ok {
			disabled[sp.Name] = true
		}
	}
	extra := map[string]tools.Tool{}
	var specs []llm.ToolSpec
	for n, t := range picked {
		if _, isExtra := s.extra[n]; isExtra {
			extra[n] = t
		}
		specs = append(specs, t.Spec())
	}
	slices.SortFunc(specs, func(a, b llm.ToolSpec) int { return strings.Compare(a.Name, b.Name) })
	opts := RunOptions{DenyApprovals: s.deny, extra: extra, agent: agentID}

	system := s.base + "\n\n" + subagentPrompt
	if readOnly {
		system += "\n" + exploreNote
	}
	if s.repoNote != "" && !readOnly {
		system += "\n\n" + s.repoNote
	}
	if strings.TrimSpace(d.Instructions) != "" {
		system += "\n\n## Instructions for this subagent\n" + d.Instructions
	}
	effort := model.Effort("")
	if model.Alias == s.model.Alias {
		effort = model.Effort(s.sess.Config.Effort)
	}

	r.emit(ctx, s.sess.ID, EvSubagentStarted, map[string]any{"agent_id": agentID, "agent": d.Name, "model": model.Alias,
		"description": oneLine(in.Description, 120), "task": tools.Truncate(task, 4000), "read_only": readOnly})
	var usage llm.Usage
	steps, status := 0, "done"
	defer func() {
		r.emit(context.WithoutCancel(ctx), s.sess.ID, EvSubagentFinished, map[string]any{"agent_id": agentID, "status": status, "steps": steps,
			"input_tokens": usage.InputTokens, "output_tokens": usage.OutputTokens})
	}()

	msgs := []llm.Message{llm.TextMessage(llm.RoleUser, task)}
	ctxKey := reasoningContext(model.ModelConfig.Provider, system, specs, "")
	var lastText string
	for {
		if err := ctx.Err(); err != nil {
			status = "cancelled"
			if errors.Is(err, context.DeadlineExceeded) {
				status = "timed out"
			}
			msg := "subagent " + status
			if lastText != "" {
				msg += "; its last notes: " + tools.Truncate(lastText, 4000)
			}
			return "", errors.New(msg)
		}
		if err := r.checkBudget(ctx, s.user.ID); err != nil {
			status = "failed"
			return "", err
		}
		final := steps >= cfg.MaxIterations-1 ||
			EstimateTokens(system, msgs) > int(float64(model.ContextWindow)*r.Cfg.CompactionRatio)
		req := llm.Request{Model: model.Model, System: system, MaxTokens: model.MaxTokens, Effort: effort, Tools: specs}
		send := replayableReasoning(msgs, ctxKey)
		if final {
			send = textOnlyHistory(append(send, llm.TextMessage(llm.RoleUser,
				"You are out of steps or context. Don't call tools any more: reply now with your report, including what is unfinished.")))
			req.Tools = nil
		}
		req.Messages = send
		resp, err := model.Provider.Complete(ctx, req)
		steps++
		if err != nil {
			status = "failed"
			return "", fmt.Errorf("subagent model call failed: %w", err)
		}
		r.recordUsage(ctx, s.sess.ID, s.user.ID, resp.ModelOr(model.Alias), resp.Usage)
		usage.InputTokens += resp.Usage.InputTokens
		usage.OutputTokens += resp.Usage.OutputTokens
		if t := strings.TrimSpace(llm.Message{Content: llm.WithoutReasoning(resp.Message.Content)}.Text()); t != "" {
			lastText = t
		}
		uses := resp.Message.ToolUses()
		if final || len(uses) == 0 {
			if !final && resp.StopReason == llm.StopMaxTokens {
				msgs = append(msgs, resp.Message, llm.TextMessage(llm.RoleUser, "Your reply was cut off by the output limit. Continue."))
				continue
			}
			if final {
				status = "stopped"
			}
			if lastText == "" {
				lastText = "(the subagent finished without a report)"
			}
			return fmt.Sprintf("Report from subagent %s (%s):\n\n%s", d.Name, oneLine(in.Description, 120), lastText), nil
		}
		tagReasoning(resp.Message, ctxKey)
		msgs = append(msgs, resp.Message)
		results := make([]llm.ContentBlock, 0, len(uses))
		for _, u := range uses {
			results = append(results, r.executeTool(ctx, s.sess, s.user, s.env, u, disabled, opts))
			if ctx.Err() != nil {
				break
			}
		}
		for _, u := range uses[len(results):] {
			results = append(results, llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: u.ToolUseID, ToolOutput: "not run", IsError: true})
		}
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: results})
	}
}

// runTools runs one model turn's tool calls in order. Consecutive
// run_subagent calls for read-only subagents run at the same time, up to
// agent.subagents.max_parallel; results keep the calls' order.
func (r *Runner) runTools(ctx context.Context, sess *store.Session, user *store.User, env *tools.Env, uses []llm.ContentBlock, disabled map[string]bool, opts RunOptions, sa *subagents) []llm.ContentBlock {
	results := make([]llm.ContentBlock, 0, len(uses))
	canParallel := func(u llm.ContentBlock) bool {
		return sa != nil && u.ToolName == SubagentToolName && !disabled[SubagentToolName] && sa.parallel(u.ToolInput)
	}
	for i := 0; i < len(uses); {
		if ctx.Err() != nil {
			break
		}
		j := i
		for j < len(uses) && canParallel(uses[j]) {
			j++
		}
		if j-i < 2 {
			results = append(results, r.executeTool(ctx, sess, user, env, uses[i], disabled, opts))
			i++
			continue
		}
		batch := make([]llm.ContentBlock, j-i)
		sem := make(chan struct{}, r.Cfg.Subagents.MaxParallel)
		var wg sync.WaitGroup
		for k := i; k < j; k++ {
			wg.Add(1)
			go func(k int) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				batch[k-i] = r.executeTool(ctx, sess, user, env, uses[k], disabled, opts)
			}(k)
		}
		wg.Wait()
		results = append(results, batch...)
		i = j
	}
	return results
}

// Events of one session are numbered MAX(seq)+1, so writes for the same
// session must not overlap (subagents run at the same time). A fixed set of
// locks, picked by session id, keeps that without a lock per session.
var emitLocks [64]sync.Mutex

func emitLock(sessionID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(sessionID))
	return &emitLocks[h.Sum32()%uint32(len(emitLocks))]
}
