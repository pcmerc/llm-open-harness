package store

import (
	"context"
	"slices"
)

// ChatSummary stands in for a branch's older messages: the messages from
// the root through ThroughID are sent to the model as this summary. It
// applies to every branch that shares those messages.
type ChatSummary struct {
	ID        string
	ChatID    string
	ThroughID string
	Summary   string
	Messages  int
}

// AddChatSummary stores a summary (sealed like messages).
func (s *Store) AddChatSummary(ctx context.Context, cs *ChatSummary) error {
	cs.ID = NewID()
	_, err := s.exec(ctx, `INSERT INTO chat_summaries (id, chat_id, through_id, summary, messages, created_at) VALUES (?,?,?,?,?,?)`,
		cs.ID, cs.ChatID, cs.ThroughID, s.sealCol("chat_summaries", "summary", cs.ID, cs.Summary), cs.Messages, now())
	return err
}

// ChatSummaryFor returns the summary that covers the most of path (the
// branch's message ids, root first), or nil.
func (s *Store) ChatSummaryFor(ctx context.Context, chatID string, path []string) (*ChatSummary, error) {
	rows, err := s.query(ctx, `SELECT id, through_id, summary, messages FROM chat_summaries WHERE chat_id=?`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var best *ChatSummary
	bestAt := -1
	for rows.Next() {
		cs := &ChatSummary{ChatID: chatID}
		if err := rows.Scan(&cs.ID, &cs.ThroughID, &cs.Summary, &cs.Messages); err != nil {
			return nil, err
		}
		if at := slices.Index(path, cs.ThroughID); at > bestAt {
			best, bestAt = cs, at
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if best != nil {
		if err := s.openCols("chat_summaries", best.ID, field{"summary", &best.Summary}); err != nil {
			return nil, err
		}
	}
	return best, nil
}
