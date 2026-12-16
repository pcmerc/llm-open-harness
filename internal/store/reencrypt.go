package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
)

// ReencryptStats counts rows rewritten by Reencrypt.
type ReencryptStats struct {
	Sessions  int `json:"sessions"`
	Rows      int `json:"rows"` // rows of other tables visited
	Rewritten int `json:"rewritten"`
	Skipped   int `json:"skipped"` // changed concurrently; the new value was written with the current key
}

// Reencrypt rewrites every encrypted column that is plaintext or sealed
// with a previous key so it is sealed with the current key. It works one
// session (then 200 rows of each other table) at a time and each update only applies if the row still holds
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
			break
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
	for _, t := range sealedTables {
		if err := s.reencryptTable(ctx, t.table, t.cols, t.batch, &st); err != nil {
			return st, fmt.Errorf("%s: %w", t.table, err)
		}
		if progress != nil {
			progress(st)
		}
	}
	return st, nil
}

// sealedTables lists the columns sealed with aadCol(table, column, id),
// keyed by the table's id column. batch is the rows read at a time (0 =
// 200); tables with large values read fewer.
var sealedTables = []struct {
	table string
	cols  []string
	batch int
}{
	{"sessions", []string{"title", "config", "summary"}, 0},
	{"approvals", []string{"reason"}, 0},
	{"projects", []string{"name", "description", "instructions", "memory", "config"}, 0},
	{"library_items", []string{"name", "description", "content", "sha256"}, 0},
	{"schedules", []string{"name", "prompt", "last_error"}, 0},
	{"audit_log", []string{"detail"}, 0},
	{"chats", []string{"title"}, 0},
	{"chat_messages", []string{"content", "error"}, 50},
	{"chat_attachments", []string{"name", "data", "extracted"}, 4},
	{"chat_projects", []string{"name", "description", "instructions"}, 0},
	{"chat_project_files", []string{"name", "content"}, 20},
	{"chat_memories", []string{"content"}, 0},
	{"chat_approvals", []string{"subject"}, 0},
	{"skills", []string{"name", "description", "files", "origin"}, 10},
	{"git_accounts", []string{"token", "refresh_token"}, 0},
	{"embeddings", []string{"data"}, 10},
	{"chat_artifacts", []string{"title"}, 0},
	{"chat_artifact_versions", []string{"title", "content"}, 20},
	{"chat_summaries", []string{"summary"}, 50},
	{"assistants", []string{"spec", "draft", "review_note"}, 0},
	{"assistant_files", []string{"name", "content"}, 20},
	{"mfa_factors", []string{"name", "secret"}, 0},
	{"mfa_challenges", []string{"data"}, 0},
}

// reencryptTable re-seals cols of every row of table, batch rows at a time.
// Each update applies only if the value is still the one that was read.
func (s *Store) reencryptTable(ctx context.Context, table string, cols []string, batch int, st *ReencryptStats) error {
	if batch <= 0 {
		batch = 200
	}
	sel := "SELECT id"
	for _, c := range cols {
		sel += ", COALESCE(" + c + ", '')"
	}
	sel += " FROM " + table + " WHERE id>? ORDER BY id LIMIT " + strconv.Itoa(batch)
	last := ""
	for {
		rows, err := s.query(ctx, sel, last)
		if err != nil {
			return err
		}
		type cell struct{ id, col, val string }
		var todo []cell
		n := 0
		for rows.Next() {
			vals := make([]string, len(cols))
			dst := []any{&last}
			for i := range vals {
				dst = append(dst, &vals[i])
			}
			if err := rows.Scan(dst...); err != nil {
				rows.Close()
				return err
			}
			n++
			for i, v := range vals {
				if v != "" && !s.Keys.Current(v) {
					todo = append(todo, cell{last, cols[i], v})
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if n == 0 {
			return nil
		}
		st.Rows += n
		for _, c := range todo {
			plain, err := s.openCell(table, c.col, c.id, c.val)
			if err != nil {
				return err
			}
			res, err := s.exec(ctx, "UPDATE "+table+" SET "+c.col+"=? WHERE id=? AND "+c.col+"=?",
				s.sealCol(table, c.col, c.id, plain), c.id, c.val)
			if err := affected(res, err); errors.Is(err, ErrNotFound) {
				st.Skipped++
				continue
			} else if err != nil {
				return err
			}
			st.Rewritten++
		}
	}
}

func (s *Store) openCell(table, col, id, v string) (string, error) {
	return s.Keys.OpenString(aadCol(table, col, id), v)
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
