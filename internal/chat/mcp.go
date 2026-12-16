package chat

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/llm"
	"github.com/pcmerc/llm-open-harness/internal/policy"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/tools"
)

// MCP tools in Chat. Administrators offer an MCP server's tools in Chat
// with mcp_servers[].chat. They go to models with tool calling, scoped by
// role and decided by the same policy as in coding sessions: a call that
// needs approval pauses the answer until the chat's owner approves or
// denies it. Their output is untrusted, so memories can't change later in
// the same answer.

const (
	mcpPrefix       = "mcp__"
	maxMCPPerTurn   = 20
	maxMCPOutput    = 64 << 10
	approvalPoll    = time.Second
	approvalWakeKey = "chat-approval:"
)

// IsMCP reports whether name is an MCP tool.
func IsMCP(name string) bool { return strings.HasPrefix(name, mcpPrefix) }

// mcpServer is the server part of mcp__<server>__<tool>.
func mcpServer(name string) string {
	srv, _, _ := strings.Cut(strings.TrimPrefix(name, mcpPrefix), "__")
	return srv
}

// ApprovalWakeKey is the Wake key for an approval's decision.
func ApprovalWakeKey(id string) string { return approvalWakeKey + id }

// mcpOn reports whether MCP tools can run in Chat at all.
func (r *Runner) mcpOn() bool { return r.Tools != nil && r.Policy != nil && r.MCPChat != nil }

// mcpTool returns an MCP tool offered in Chat that role may use.
func (r *Runner) mcpTool(name, role string) (tools.Tool, bool) {
	if !r.mcpOn() || !IsMCP(name) || !r.MCPChat(mcpServer(name)) {
		return nil, false
	}
	return r.Tools.Get(name, role)
}

// mcpSpecs lists the MCP tools offered in Chat to role.
func (r *Runner) mcpSpecs(role string) []llm.ToolSpec {
	if !r.mcpOn() {
		return nil
	}
	var out []llm.ToolSpec
	for _, sp := range r.Tools.Specs(role) {
		if IsMCP(sp.Name) && r.MCPChat(mcpServer(sp.Name)) {
			out = append(out, sp)
		}
	}
	return out
}

func (t *toolCtx) mcp(ctx context.Context, u llm.ContentBlock) llm.ContentBlock {
	r, uid := t.r, t.req.User.ID
	tool, ok := r.mcpTool(u.ToolName, t.req.User.Role)
	if !ok || !t.req.toolAllowed(u.ToolName) {
		return toolErr(u, "unknown tool "+u.ToolName)
	}
	if t.mcpCalls >= maxMCPPerTurn {
		return toolErr(u, fmt.Sprintf("at most %d MCP tool calls can be made in one answer", maxMCPPerTurn))
	}
	t.mcpCalls++
	subject := tool.Subject(u.ToolInput)
	audit := func(decision string, ok bool) {
		// The tool's name and outcome only: never its arguments or output.
		r.audit(ctx, uid, "chat.mcp", t.req.Chat.ID, map[string]any{"tool": u.ToolName, "decision": decision, "ok": ok})
	}
	dec := r.Policy.Decide(policy.Input{Role: t.req.User.Role, Tool: u.ToolName, Subject: subject, ReadOnly: tool.ReadOnly()})
	decision := "allowed"
	switch dec.Decision {
	case policy.Deny:
		audit("denied by policy", false)
		return toolErr(u, "denied by policy ("+dec.Reason+"). Do not retry this action.")
	case policy.Ask:
		status := t.awaitApproval(ctx, u, subject)
		switch status {
		case store.ApprovalApproved:
			decision = "approved"
		case store.ApprovalDenied:
			audit("denied by user", false)
			return toolErr(u, "The user denied this tool call. Don't retry it; ask the user what they want instead.")
		default:
			audit("expired", false)
			if ctx.Err() != nil {
				return toolErr(u, "the answer was stopped before this tool call was approved")
			}
			return toolErr(u, "Nobody approved this tool call in time, so it didn't run. Tell the user what you wanted to do.")
		}
	}

	out, err := tool.Run(ctx, &tools.Env{}, u.ToolInput)
	// Whatever a third-party server returned is untrusted: memories can't
	// change for the rest of this answer.
	t.readWeb = true
	var exitErr *tools.ExitError
	if err != nil && !errors.As(err, &exitErr) {
		audit(decision, false)
		return toolErr(u, err.Error())
	}
	audit(decision, exitErr == nil)
	return llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: u.ToolUseID, ToolOutput: tools.TruncateMiddle(out, maxMCPOutput), IsError: exitErr != nil}
}

// awaitApproval records a pending approval, shows it to the client and
// waits until the chat's owner decides, the approval times out or the
// answer is stopped. It returns the final status.
func (t *toolCtx) awaitApproval(ctx context.Context, u llm.ContentBlock, subject string) string {
	st := t.r.Store
	a := &store.ChatApproval{ChatID: t.req.Chat.ID, MessageID: t.msgID, UserID: t.req.User.ID, ToolUseID: u.ToolUseID, Tool: u.ToolName, Subject: tools.TruncateMiddle(subject, 4096)}
	if err := st.CreateChatApproval(ctx, a); err != nil {
		return store.ApprovalExpired
	}
	p := toolPart(u, nil)
	p.Status, p.ApprovalID = "approval", a.ID
	t.send("tool", p)

	var wake <-chan struct{}
	if t.r.Wake != nil {
		w, unsub := t.r.Wake(ApprovalWakeKey(a.ID))
		defer unsub()
		wake = w
	}
	timeout := time.NewTimer(t.r.Cfg.MCPApprovalTimeout)
	defer timeout.Stop()
	poll := time.NewTicker(approvalPoll)
	defer poll.Stop()
	expire := func() string {
		// A decision may have landed at the same moment: keep it.
		if err := st.DecideChatApproval(context.WithoutCancel(ctx), a.ChatID, a.ID, store.ApprovalExpired); err != nil {
			if cur, gerr := st.GetChatApproval(context.WithoutCancel(ctx), a.ID); gerr == nil && cur.Status != store.ApprovalPending {
				return cur.Status
			}
		}
		return store.ApprovalExpired
	}
	for {
		if cur, err := st.GetChatApproval(ctx, a.ID); err == nil && cur.Status != store.ApprovalPending {
			return cur.Status
		}
		select {
		case <-ctx.Done():
			expire()
			return store.ApprovalExpired
		case <-timeout.C:
			return expire()
		case <-wake:
		case <-poll.C:
		}
	}
}
