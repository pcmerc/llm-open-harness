package store

import (
	"context"
	"errors"
	"fmt"
)

// ReencryptStats counts rows rewritten by Reencrypt.
type ReencryptStats struct {
	Sessions  int `json:"sessions"`
	Rewritten int `json:"rewritten"`
	Skipped   int `json:"skipped"` // changed concurrently; the new value was written with the current key
}

// Reencrypt rewrites every encrypted column that is plaintext or sealed
// with a previous key so it is sealed with the current key. It works one
// session at a time and each update only applies if the row still holds
// the value that was read, so it is safe to run while servers are serving.
func (s *Store) Reencrypt(ctx context.Context, progress func(ReencryptStats)) (ReencryptStats, error) {
	var st ReencryptStats
	if s.Keys == nil {
		return st, errors.New("reencrypt: no encryption key configured")
	}
	last := ""
	for {
		var ids []string
		rows, err := s.query(ctx, `SELECT id FROM sessions WHERE id>? ORDER BY id LIMIT 200`, last)
		if err != nil {
			return st, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return st, err
			}
			ids = append(ids, id)
		}
		rows.Close()
		if len(ids) == 0 {
			return st, nil
		}
		for _, id := range ids {
			if err := s.reencryptSession(ctx, id, &st); err != nil {
				return st, fmt.Errorf("session %s: %w", id, err)
			}
			st.Sessions++
		}
		last = ids[len(ids)-1]
		if progress != nil {
			progress(st)
		}
	}
}

// column describes one encrypted column of a session's rows.
type column struct {
	sel    string // SELECT key..., value WHERE session
	update string // UPDATE ... SET value=? WHERE key... AND value=?
	aad    func(k1 string, k2 int64) string
	seqKey bool // key is (session_id, seq) rather than id
}

var encryptedColumns = []column{
	{`SELECT session_id, seq, content FROM messages WHERE session_id=?`, `UPDATE messages SET content=? WHERE session_id=? AND seq=? AND content=?`,
		aadMessage, true},
	{`SELECT session_id, seq, data FROM events WHERE session_id=?`, `UPDATE events SET data=? WHERE session_id=? AND seq=? AND data=?`,
		aadEvent, true},
	{`SELECT id, 0, tool_input FROM approvals WHERE session_id=?`, `UPDATE approvals SET tool_input=? WHERE id=? AND tool_input=?`,
		func(id string, _ int64) string { return aadApproval("tool_input", id) }, false},
	{`SELECT id, 0, subject FROM approvals WHERE session_id=?`, `UPDATE approvals SET subject=? WHERE id=? AND subject=?`,
		func(id string, _ int64) string { return aadApproval("subject", id) }, false},
	{`SELECT id, 0, body FROM queued_messages WHERE session_id=?`, `UPDATE queued_messages SET body=? WHERE id=? AND body=?`,
		func(id string, _ int64) string { return aadQueued(id) }, false},
	{`SELECT id, 0, COALESCE(summary, '') FROM sessions WHERE id=?`, `UPDATE sessions SET summary=? WHERE id=? AND summary=?`,
		func(id string, _ int64) string { return aadSummary(id) }, false},
}

func (s *Store) reencryptSession(ctx context.Context, sid string, st *ReencryptStats) error {
	type row struct {
		k1  string
		k2  int64
		val string
	}
	for _, c := range encryptedColumns {
		rows, err := s.query(ctx, c.sel, sid)
		if err != nil {
			return err
		}
		var todo []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.k1, &r.k2, &r.val); err != nil {
				rows.Close()
				return err
			}
			if r.val != "" && !s.Keys.Current(r.val) {
				todo = append(todo, r)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, r := range todo {
			aad := c.aad(r.k1, r.k2)
			plain, err := s.Keys.OpenString(aad, r.val)
			if err != nil {
				return err
			}
			args := []any{s.Keys.SealString(aad, plain), r.k1}
			if c.seqKey {
				args = append(args, r.k2)
			}
			res, err := s.exec(ctx, c.update, append(args, r.val)...)
			if err := affected(res, err); errors.Is(err, ErrNotFound) {
				st.Skipped++
				continue
			} else if err != nil {
				return err
			}
			st.Rewritten++
		}
	}
	return nil
}
