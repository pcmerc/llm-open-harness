package chat

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// ContextItem is one tool, skill, memory or file and the tokens it takes.
type ContextItem struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// ContextItems itemizes what the categories hold: names and sizes only,
// never the text of prompts, memories or files.
type ContextItems struct {
	Tools    []ContextItem `json:"tools"`
	MCPTools []ContextItem `json:"mcp_tools"`
	Skills   []ContextItem `json:"skills"`
	Memory   []ContextItem `json:"memory"`
	Files    []ContextItem `json:"files"`
}

// ContextCategory is one slice of the estimated context.
type ContextCategory struct {
	Name   string `json:"name"`
	Tokens int    `json:"tokens"`
}

// ContextUsage estimates how full a chat's context window is on the
// branch shown. It has the same shape as a Code session's.
type ContextUsage struct {
	Window          int               `json:"window"`
	Tokens          int               `json:"tokens"`
	Percent         float64           `json:"percent"`
	CompactAt       float64           `json:"compact_at"`
	ServerCompactAt float64           `json:"server_compact_at"`
	MinCompactAt    float64           `json:"min_compact_at"`
	Reserve         int               `json:"reserve"`
	Free            int               `json:"free"`
	UntilCompact    int               `json:"until_compact"`
	Categories      []ContextCategory `json:"categories"`
	Items           ContextItems      `json:"items"`
	CompactedBefore bool              `json:"compacted_before"`
	// SummarizedMessages is how many messages the summary stands in for.
	SummarizedMessages int  `json:"summarized_messages"`
	CanCompact         bool `json:"can_compact"`
	Estimated          bool `json:"estimated"`
}

func est(n int) int { return (n + 3) / 4 }

// branch returns the messages of the branch shown and a request for an
// answer after it (Parent is its last user message).
func (r *Runner) branch(ctx context.Context, c *store.Chat, user *store.User, model registry.Model, a *store.Assistant) ([]*store.ChatMessage, Request, error) {
	all, err := r.Store.ListChatMessages(ctx, c.ID)
	if err != nil {
		return nil, Request{}, err
	}
	path := Path(all, c.CurrentLeaf)
	req := Request{Chat: c, User: user, Model: model, Assistant: a, Parent: &store.ChatMessage{ChatID: c.ID, Content: Stored{}.Encode()}}
	for i := len(path) - 1; i >= 0; i-- {
		if path[i].Role == store.ChatUser {
			req.Parent = path[i]
			break
		}
	}
	return path, req, nil
}

// Context estimates the context the next answer on the branch shown would
// start from (before the new message and anything read for it).
func (r *Runner) Context(ctx context.Context, c *store.Chat, user *store.User, model registry.Model, a *store.Assistant) (*ContextUsage, error) {
	path, req, err := r.branch(ctx, c, user, model, a)
	if err != nil {
		return nil, err
	}
	pp, err := r.prepare(ctx, req, path, &turnState{msg: &store.ChatMessage{ChatID: c.ID}})
	if err != nil {
		return nil, err
	}
	summary, hist, err := r.summaryFor(ctx, c.ID, path)
	if err != nil {
		return nil, err
	}
	var ex []exchange
	if len(hist) > 0 {
		room := pp.room
		if pp.pidx != nil {
			room -= room / 4
		}
		// No retriever: estimating never calls the embedding service.
		if ex, err = r.history(ctx, req, hist, pp.tools, room, nil); err != nil {
			return nil, err
		}
	}
	items := ContextItems{Tools: []ContextItem{}, MCPTools: []ContextItem{}, Skills: []ContextItem{}, Memory: []ContextItem{}, Files: []ContextItem{}}
	specTokens := 0
	for _, sp := range pp.specs {
		b, _ := json.Marshal(sp)
		it := ContextItem{sp.Name, est(len(b))}
		specTokens += it.Tokens
		if IsMCP(sp.Name) {
			items.MCPTools = append(items.MCPTools, it)
		} else {
			items.Tools = append(items.Tools, it)
		}
	}
	for _, sk := range pp.skillList {
		items.Skills = append(items.Skills, ContextItem{sk.Name, est(len(sk.Name) + len(sk.Description) + 8)})
	}
	for i, m := range pp.memories {
		items.Memory = append(items.Memory, ContextItem{"Memory " + strconv.Itoa(i+1), est(len(m.Content) + 30)})
	}
	if !pp.pin.FilesExcerpted {
		for _, f := range pp.files {
			items.Files = append(items.Files, ContextItem{f.Name, est(len(f.Content) + len(f.Name) + 40)})
		}
	}
	// The system prompt's parts: take each section out in turn.
	pin := pp.pin
	pin.Memories = nil
	noMem := SystemPrompt(pin)
	pin.Skills = ""
	noSkills := SystemPrompt(pin)
	pin.Files, pin.FilesExcerpted = nil, false
	base := SystemPrompt(pin)

	var userText, answers, calls, results, attach int
	for _, e := range ex {
		for _, m := range e {
			for _, b := range m.Content {
				switch {
				case b.Type == llm.BlockMedia:
					attach += estimate([]llm.Message{{Content: []llm.ContentBlock{b}}}) * 4
				case b.Type == llm.BlockToolUse:
					calls += len(b.ToolName) + len(b.ToolInput) + 16
				case b.Type == llm.BlockToolResult:
					results += len(b.ToolOutput) + 16
				case strings.HasPrefix(b.Text, documentIntro):
					attach += len(b.Text)
				case m.Role == llm.RoleUser:
					userText += len(b.Text) + 16
				default:
					answers += len(b.Text) + 16
				}
			}
		}
	}
	artifacts := 0
	if pp.arts != nil {
		artifacts = len(pp.arts.contextBlock(max(minDocChars, pp.room/3)))
	}
	sumLen := 0
	if summary != nil {
		sumLen = len(summary.Summary) + 220
	}
	cats := []ContextCategory{
		{"System prompt", est(len(base))},
		{"Project files", est(len(noSkills) - len(base))},
		{"Memory", est(len(noMem) - len(noSkills))},
		{"Skills", est(len(pp.system) - len(noMem))},
		{"Tool definitions", specTokens},
		{"Summary of earlier messages", est(sumLen)},
		{"Your messages", est(userText)},
		{"Attachments", est(attach)},
		{"Artifacts", est(artifacts)},
		{"Answers", est(answers)},
		{"Tool calls", est(calls)},
		{"Tool results", est(results)},
	}
	srv := r.ServerRatio()
	u := &ContextUsage{Window: model.ContextWindow, CompactAt: r.CompactRatio(c), ServerCompactAt: srv, MinCompactAt: min(MinCompactAt, srv),
		Reserve: model.MaxTokens, Categories: cats, Items: items, CompactedBefore: summary != nil, Estimated: true,
		CanCompact: len(ex) > keepExchanges && len(exchangeStarts(hist)) == len(ex)}
	if summary != nil {
		u.SummarizedMessages = summary.Messages
	}
	for _, cat := range cats {
		u.Tokens += max(cat.Tokens, 0)
	}
	if u.Window > 0 {
		u.Percent = float64(u.Tokens) * 100 / float64(u.Window)
		u.Free = max(u.Window-u.Tokens-u.Reserve, 0)
		u.UntilCompact = max(int(float64(u.Window)*u.CompactAt)-u.Tokens, 0)
	}
	return u, nil
}

// CompactNow summarizes the older exchanges of the branch shown on
// request. It takes the chat's run lease, so it never runs alongside an
// answer (store.ErrChatBusy), can be stopped like one, and goes through
// the same model, guard and budget as an answer.
func (r *Runner) CompactNow(ctx context.Context, c *store.Chat, user *store.User, model registry.Model, a *store.Assistant) (*store.ChatSummary, error) {
	if r.Scope != nil {
		ctx = r.Scope(ctx, user, "chat")
	}
	if err := r.checkBudget(ctx, user.ID); err != nil {
		return nil, err
	}
	if err := r.Store.StartChatRun(ctx, c.ID, time.Now().Add(r.leaseTTL())); err != nil {
		return nil, err
	}
	defer func() { _ = r.Store.EndChatRun(context.WithoutCancel(ctx), c.ID) }()
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	go func() {
		t := time.NewTicker(r.leaseTTL() / 6)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				if stop, err := r.Store.ExtendChatRun(ctx, c.ID, time.Now().Add(r.leaseTTL())); err == nil && stop {
					cancel(errStopped)
					return
				}
			}
		}
	}()
	path, req, err := r.branch(ctx, c, user, model, a)
	if err != nil {
		return nil, err
	}
	prev, hist, err := r.summaryFor(ctx, c.ID, path)
	if err != nil {
		return nil, err
	}
	if len(hist) == 0 {
		return nil, ErrNothingToCompact
	}
	room := docRoom(model.ContextWindow, model.MaxTokens)
	ex, err := r.history(ctx, req, hist, model.ToolsEnabled(), room, nil)
	if err != nil {
		return nil, err
	}
	sum, _, err := r.compactExchanges(ctx, req, hist, ex, prev)
	if err != nil && context.Cause(ctx) == errStopped {
		return nil, errStopped
	}
	return sum, err
}

// ErrStopped is returned when the user stopped a compaction.
var ErrStopped = errStopped
