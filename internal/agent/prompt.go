package agent

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strconv"
	"strings"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/skills"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

// Prompt is the system prompt, kept in parts so the UI can show what each
// contributes to the context window.
type Prompt struct {
	Base                string
	Network             string // what sandboxed commands can reach (network: proxy)
	ProjectInstructions string
	ProjectMemory       string
	SessionInstructions string
	// Skills lists the user's skills; Invoked is the skill the user
	// started this run with (/name).
	Skills  string
	Invoked string
}

// Text assembles the system prompt. Project memory is user-written notes;
// it is framed as background so it can't silently override the user.
func (p Prompt) Text() string {
	var b strings.Builder
	b.WriteString(p.Base)
	if p.Network != "" {
		b.WriteString("\n\n" + p.Network)
	}
	if p.ProjectInstructions != "" {
		b.WriteString("\n\nProject instructions (from the user):\n")
		b.WriteString(p.ProjectInstructions)
	}
	if p.ProjectMemory != "" {
		b.WriteString("\n\nProject memory (notes the user saved from earlier work; may be out of date):\n")
		b.WriteString(p.ProjectMemory)
	}
	if p.SessionInstructions != "" {
		b.WriteString("\n\nAdditional instructions for this session:\n")
		b.WriteString(p.SessionInstructions)
	}
	if p.Skills != "" {
		b.WriteString("\n\n" + p.Skills)
	}
	if p.Invoked != "" {
		b.WriteString("\n\nThe user started this task with a skill. Follow it:\n" + p.Invoked)
	}
	return b.String()
}

// SystemPrompt builds the prompt for a session (project may be nil).
func (r *Runner) SystemPrompt(project *store.Project, sess *store.Session) Prompt {
	p := Prompt{Base: DefaultSystemPrompt, SessionInstructions: sess.Config.SystemPrompt}
	if r.Cfg.SystemPrompt != "" {
		p.Base = r.Cfg.SystemPrompt
	}
	if project != nil {
		p.ProjectInstructions, p.ProjectMemory = project.Instructions, project.Memory
	}
	p.Network = r.networkNote(project)
	return p
}

// networkNote tells the model what sandboxed commands can reach when the
// egress proxy is on. The hosts are validated patterns from the admin
// config or the project settings.
func (r *Runner) networkNote(project *store.Project) string {
	if r.Egress == nil {
		return ""
	}
	hosts := EgressHosts(project)
	if hosts == nil {
		hosts = r.Sandbox.Egress.AllowedHosts
	}
	if len(hosts) == 0 {
		return "Sandbox network: commands in this project have no network access."
	}
	ports := make([]string, len(r.Sandbox.Egress.AllowedPorts))
	for i, p := range r.Sandbox.Egress.AllowedPorts {
		ports[i] = strconv.Itoa(p)
	}
	return "Sandbox network: commands can reach only these hosts (ports " + strings.Join(ports, ", ") +
		"), through the HTTP(S) proxy already set in the environment: " + strings.Join(hosts, ", ") +
		". Requests to other hosts fail with HTTP 403 from the proxy; don't try to work around it."
}

// DisabledTools merges the session's and the project's disabled tools.
func DisabledTools(project *store.Project, sess *store.Session) map[string]bool {
	out := map[string]bool{}
	for _, t := range sess.Config.DisabledTools {
		out[t] = true
	}
	if project != nil {
		for _, t := range project.Config.DisabledTools {
			out[t] = true
		}
	}
	return out
}

// ToolSpecs returns the tools offered to the model for role, minus disabled.
func (r *Runner) ToolSpecs(role string, disabled map[string]bool) []llm.ToolSpec {
	return slices.DeleteFunc(r.Tools.Specs(role), func(s llm.ToolSpec) bool { return disabled[s.Name] })
}

// ContextCategory is one slice of the estimated context.
type ContextCategory struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// ContextItem is one tool, skill or memory and the tokens it takes.
type ContextItem struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// ContextItems itemizes what the categories hold. Only what the
// session's owner may use is listed, and only names and sizes: never the
// text of prompts, instructions or memory.
type ContextItems struct {
	Tools    []ContextItem `json:"tools"`
	MCPTools []ContextItem `json:"mcp_tools"`
	Skills   []ContextItem `json:"skills"`
	Memory   []ContextItem `json:"memory"`
}

// ContextUsage estimates how full a session's context window is.
type ContextUsage struct {
	Window  int     `json:"window"`
	Tokens  int     `json:"tokens"`
	Percent float64 `json:"percent"`
	// CompactAt is where older messages are summarized (a fraction of the
	// window): the session's own setting or the server's. ServerCompactAt
	// is the server's (agent.compaction_ratio), the highest a session may
	// use, and MinCompactAt the lowest.
	CompactAt       float64 `json:"compact_at"`
	ServerCompactAt float64 `json:"server_compact_at"`
	MinCompactAt    float64 `json:"min_compact_at"`
	// Reserve is room kept for the model's answer (its max_tokens); Free
	// is what is left after the context and the reserve; UntilCompact is
	// how many more tokens fit before automatic compaction.
	Reserve         int               `json:"reserve"`
	Free            int               `json:"free"`
	UntilCompact    int               `json:"until_compact"`
	Categories      []ContextCategory `json:"categories"`
	Items           ContextItems      `json:"items"`
	CompactedBefore bool              `json:"compacted_before"`
	// CanCompact says whether there are messages old enough to summarize.
	CanCompact bool `json:"can_compact"`
	Estimated  bool `json:"estimated"`
}

// MinCompactAt is the lowest compaction point a session may choose.
const MinCompactAt = 0.3

// CompactRatio is the fraction of the window at which a session's older
// messages are summarized: its own setting when lower than the server's.
func (r *Runner) CompactRatio(sess *store.Session) float64 {
	if v := sess.Config.CompactAt; v > 0 && v < r.Cfg.CompactionRatio {
		return max(v, MinCompactAt)
	}
	return r.Cfg.CompactionRatio
}

func est(n int) int { return (n + 3) / 4 }

// Context estimates the context a session's next model call would use.
func (r *Runner) Context(ctx context.Context, sess *store.Session, role string) (*ContextUsage, error) {
	model, ok := r.Models.Model(sess.Model)
	if !ok {
		return nil, errors.New("model is not configured")
	}
	var project *store.Project
	if sess.ProjectID != "" {
		p, err := r.Store.GetProject(ctx, sess.ProjectID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		project = p
	}
	prompt := r.SystemPrompt(project, sess)
	conv, summary, err := loadConversation(ctx, r.Store, sess.ID)
	if err != nil {
		return nil, err
	}
	specList := r.ToolSpecs(role, DisabledTools(project, sess))
	var skillList []skills.Summary
	if r.Skills != nil {
		if skillList, err = r.Skills(sess.UserID).List(ctx); err != nil {
			skillList = nil
		}
	}
	if len(skillList) == 0 {
		specList = slices.DeleteFunc(specList, func(s llm.ToolSpec) bool { return slices.Contains(skillTools, s.Name) })
	}
	if !model.ToolsEnabled() {
		specList = nil // as in run: no tools are offered
	}
	items := ContextItems{Tools: []ContextItem{}, MCPTools: []ContextItem{}, Skills: []ContextItem{}, Memory: []ContextItem{}}
	specTokens := 0
	for _, sp := range specList {
		b, _ := json.Marshal(sp)
		it := ContextItem{sp.Name, est(len(b))}
		specTokens += it.Tokens
		if strings.HasPrefix(sp.Name, "mcp__") {
			items.MCPTools = append(items.MCPTools, it)
		} else {
			items.Tools = append(items.Tools, it)
		}
	}
	skillSection := skills.PromptSection(skillList, model.ToolsEnabled())
	for _, sk := range skillList {
		items.Skills = append(items.Skills, ContextItem{sk.Name, est(len(sk.Name) + len(sk.Description) + 8)})
	}
	if prompt.ProjectMemory != "" {
		items.Memory = append(items.Memory, ContextItem{"Project memory", est(len(prompt.ProjectMemory))})
	}
	var user, assistant, calls, results int
	// Count what the next call sends: older tool output shortened.
	for _, m := range r.shorten(conv.msgs, specList) {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				calls += len(b.ToolName) + len(b.ToolInput) + 16
			case llm.BlockToolResult:
				results += len(b.ToolOutput) + 16
			default:
				if m.Role == llm.RoleUser {
					user += len(b.Text) + 16
				} else {
					assistant += len(b.Text) + 16
				}
			}
		}
	}
	cats := []ContextCategory{
		{"System prompt", est(len(prompt.Base) + len(prompt.Network))},
		{"Instructions", est(len(prompt.ProjectInstructions) + len(prompt.SessionInstructions))},
		{"Memory", est(len(prompt.ProjectMemory))},
		{"Skills", est(len(skillSection))},
		{"Tool definitions", specTokens},
		{"Summary of earlier turns", est(len(summary))},
		{"Your messages", est(user)},
		{"Agent replies", est(assistant)},
		{"Tool calls", est(calls)},
		{"Tool results", est(results)},
	}
	u := &ContextUsage{Window: model.ContextWindow, CompactAt: r.CompactRatio(sess), ServerCompactAt: r.Cfg.CompactionRatio,
		MinCompactAt: min(MinCompactAt, r.Cfg.CompactionRatio), Reserve: model.MaxTokens, Categories: cats, Items: items,
		CompactedBefore: summary != "", Estimated: true,
		CanCompact: compactionCut(conv.msgs, r.Cfg.KeepRecentMessages) > 0 && len(conv.seqs) == len(conv.msgs)}
	for _, c := range cats {
		u.Tokens += c.Tokens
	}
	if u.Window > 0 {
		u.Percent = float64(u.Tokens) * 100 / float64(u.Window)
		u.Free = max(u.Window-u.Tokens-u.Reserve, 0)
		u.UntilCompact = max(int(float64(u.Window)*u.CompactAt)-u.Tokens, 0)
	}
	return u, nil
}

// ErrNothingToCompact means a session has no messages old enough to
// summarize (the newest agent.keep_recent_messages always stay).
var ErrNothingToCompact = errors.New("nothing to compact yet: the most recent messages are always kept")

// CompactNow summarizes a session's older messages on request. It holds
// the session's lease, so it never runs alongside a turn (ErrBusy), and
// goes through the same model, guard and budget as a run.
func (r *Runner) CompactNow(ctx context.Context, sess *store.Session, user *store.User) error {
	release, err := r.Hold(ctx, sess.ID)
	if err != nil {
		return err
	}
	defer release()
	if r.Scope != nil {
		ctx = r.Scope(ctx, user, "session")
	}
	model, ok := r.Models.Model(sess.Model)
	if !ok {
		return errors.New("model is not configured")
	}
	if err := r.checkBudget(ctx, user.ID); err != nil {
		return err
	}
	conv, summary, err := loadConversation(ctx, r.Store, sess.ID)
	if err != nil {
		return err
	}
	if compactionCut(conv.msgs, r.Cfg.KeepRecentMessages) <= 0 || len(conv.seqs) != len(conv.msgs) {
		return ErrNothingToCompact
	}
	return r.compact(ctx, sess.ID, user.ID, model, summary, conv)
}

// skillTools are the tools that only make sense when the user has skills.
var skillTools = []string{skills.ToolUse, skills.ToolRead, skills.ToolScript}

// addSkills lists the user's skills in the prompt and gives the tools
// access to them. With none, the skill tools aren't offered. A message
// that starts with /name puts that skill in the prompt for this run.
func (r *Runner) addSkills(ctx context.Context, env *tools.Env, p *Prompt, userID, userText string, withTools bool, disabled map[string]bool) {
	var list []skills.Summary
	if r.Skills != nil {
		cat := r.Skills(userID)
		var err error
		if list, err = cat.List(ctx); err != nil {
			slog.Warn("skills: list", "err", err)
			list = nil
		}
		env.Skills, env.SkillScripts = cat, r.SkillScripts
	}
	if len(list) == 0 {
		for _, t := range skillTools {
			disabled[t] = true
		}
		return
	}
	p.Skills = skills.PromptSection(list, withTools)
	if name, ok := skills.Invocation(userText); ok {
		b, found, err := env.Skills.Load(ctx, name)
		if err != nil {
			slog.Warn("skills: load", "skill", name, "err", err)
		} else if found {
			p.Invoked = skills.Render(b, !withTools, 48<<10)
		}
	}
}
