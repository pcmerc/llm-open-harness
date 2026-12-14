package store

import (
	"context"
	"time"
)

// ---------- approvals for MCP tool calls in Chat ----------

// Chat approval statuses.
const (
	ApprovalPending  = "pending"
	ApprovalApproved = "approved"
	ApprovalDenied   = "denied"
	ApprovalExpired  = "expired"
)

// ChatApproval is an MCP tool call in a chat answer waiting for (or
// decided by) the chat's owner. Subject is the call's arguments, sealed.
type ChatApproval struct {
	ID        string    `json:"id"`
	ChatID    string    `json:"chat_id"`
	MessageID string    `json:"message_id"`
	UserID    string    `json:"-"`
	ToolUseID string    `json:"tool_use_id"`
	Tool      string    `json:"tool"`
	Subject   string    `json:"subject"`
	Status    string    `json:"status"`
	CreatedAt time.Time `json:"created_at"`
}

const chatApprovalCols = `id, chat_id, message_id, user_id, tool_use_id, tool, subject, status, created_at`

func (s *Store) scanChatApproval(sc interface{ Scan(...any) error }) (*ChatApproval, error) {
	var a ChatApproval
	var c int64
	if err := sc.Scan(&a.ID, &a.ChatID, &a.MessageID, &a.UserID, &a.ToolUseID, &a.Tool, &a.Subject, &a.Status, &c); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("chat_approvals", a.ID, field{"subject", &a.Subject}); err != nil {
		return nil, err
	}
	a.CreatedAt = fromMS(c)
	return &a, nil
}

// CreateChatApproval records a pending approval.
func (s *Store) CreateChatApproval(ctx context.Context, a *ChatApproval) error {
	a.ID = NewID()
	a.Status = ApprovalPending
	a.CreatedAt = time.Now().UTC()
	_, err := s.exec(ctx, `INSERT INTO chat_approvals (`+chatApprovalCols+`) VALUES (?,?,?,?,?,?,?,?,?)`,
		a.ID, a.ChatID, a.MessageID, a.UserID, a.ToolUseID, a.Tool, s.sealCol("chat_approvals", "subject", a.ID, a.Subject), a.Status, ms(a.CreatedAt))
	return err
}

// GetChatApproval reads one approval.
func (s *Store) GetChatApproval(ctx context.Context, id string) (*ChatApproval, error) {
	return s.scanChatApproval(s.queryRow(ctx, `SELECT `+chatApprovalCols+` FROM chat_approvals WHERE id=?`, id))
}

// DecideChatApproval moves a pending approval of chatID to status. It is
// ErrNotFound when there is no such pending approval (already decided,
// expired, or another chat's), so a decision is only ever made once.
func (s *Store) DecideChatApproval(ctx context.Context, chatID, id, status string) error {
	return affected(s.exec(ctx, `UPDATE chat_approvals SET status=?, decided_at=? WHERE id=? AND chat_id=? AND status=?`,
		status, now(), id, chatID, ApprovalPending))
}

// ListPendingChatApprovals lists a chat's approvals still waiting.
func (s *Store) ListPendingChatApprovals(ctx context.Context, chatID string) ([]*ChatApproval, error) {
	rows, err := s.query(ctx, `SELECT `+chatApprovalCols+` FROM chat_approvals WHERE chat_id=? AND status=? ORDER BY created_at, id LIMIT 50`, chatID, ApprovalPending)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*ChatApproval{}
	for rows.Next() {
		a, err := s.scanChatApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ExpireChatApprovals marks a chat's pending approvals expired, for an
// answer that ended (stopped, timed out or its server went away) while
// one was waiting.
func (s *Store) ExpireChatApprovals(ctx context.Context, chatID string) error {
	_, err := s.exec(ctx, `UPDATE chat_approvals SET status=?, decided_at=? WHERE chat_id=? AND status=?`, ApprovalExpired, now(), chatID, ApprovalPending)
	return err
}
