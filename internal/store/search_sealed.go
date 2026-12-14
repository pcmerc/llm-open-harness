package store

import (
	"context"
	"strconv"
	"strings"
)

// MaxEncryptedSearchScan is how many of the newest rows of each kind
// (sessions, messages, projects, library items) a search decrypts and scans
// when encryption at rest is on.
const MaxEncryptedSearchScan = 2000

// searchSealed is Search over encrypted data: sealed values can't be matched
// in SQL, so it decrypts the newest rows of each kind and matches in Go.
// Rows that can't be opened (e.g. a retired key) are skipped.
func (s *Store) searchSealed(ctx context.Context, userID, q string, perKind int) ([]SearchHit, error) {
	lq := strings.ToLower(q)
	has := func(v string) bool { return strings.Contains(strings.ToLower(v), lq) }
	where, args := "", []any{}
	if userID != "" {
		where, args = " WHERE user_id=?", []any{userID}
	}
	scan := append(append([]any{}, args...), MaxEncryptedSearchScan)
	out := []SearchHit{}

	// Session titles. Titles are also kept for message hits below.
	titles := map[string]string{}
	rows, err := s.query(ctx, `SELECT id, title, updated_at FROM sessions`+where+` ORDER BY updated_at DESC LIMIT ?`, scan...)
	if err != nil {
		return nil, err
	}
	n := 0
	for rows.Next() {
		var id, title string
		var u int64
		if err := rows.Scan(&id, &title, &u); err != nil {
			rows.Close()
			return nil, err
		}
		if s.openCols("sessions", id, field{"title", &title}) != nil {
			continue
		}
		titles[id] = title
		if n < perKind && has(title) {
			out = append(out, SearchHit{Kind: "session", ID: id, SessionID: id, Title: title, UpdatedAt: fromMS(u)})
			n++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Message text.
	mwhere := strings.Replace(where, "user_id", "s.user_id", 1)
	rows, err = s.query(ctx, `SELECT m.session_id, m.seq, m.content, s.title, m.created_at FROM messages m JOIN sessions s ON s.id=m.session_id`+
		mwhere+` ORDER BY m.created_at DESC LIMIT ?`, scan...)
	if err != nil {
		return nil, err
	}
	n = 0
	for rows.Next() && n < perKind {
		var sid, content, title string
		var seq, c int64
		if err := rows.Scan(&sid, &seq, &content, &title, &c); err != nil {
			rows.Close()
			return nil, err
		}
		if content, err = s.Keys.OpenString(aadMessage(sid, seq), content); err != nil {
			continue
		}
		snip, ok := messageSnippet(content, q)
		if !ok {
			continue
		}
		t, ok := titles[sid]
		if !ok && s.openCols("sessions", sid, field{"title", &title}) == nil {
			t = title
		}
		out = append(out, SearchHit{Kind: "message", ID: sid + ":" + strconv.FormatInt(seq, 10), SessionID: sid, Title: t, Snippet: snip, UpdatedAt: fromMS(c)})
		n++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Projects: name, description and instructions.
	rows, err = s.query(ctx, `SELECT id, name, description, instructions, updated_at FROM projects`+where+` ORDER BY updated_at DESC LIMIT ?`, scan...)
	if err != nil {
		return nil, err
	}
	n = 0
	for rows.Next() && n < perKind {
		var id, name, desc, instr string
		var u int64
		if err := rows.Scan(&id, &name, &desc, &instr, &u); err != nil {
			rows.Close()
			return nil, err
		}
		if s.openCols("projects", id, field{"name", &name}, field{"description", &desc}, field{"instructions", &instr}) != nil {
			continue
		}
		if has(name) || has(desc) || has(instr) {
			out = append(out, SearchHit{Kind: "project", ID: id, Title: name, Snippet: clip(desc, 200), UpdatedAt: fromMS(u)})
			n++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Library: names, descriptions and prompt text.
	rows, err = s.query(ctx, `SELECT id, kind, name, description, content, updated_at FROM library_items`+where+` ORDER BY updated_at DESC LIMIT ?`, scan...)
	if err != nil {
		return nil, err
	}
	n = 0
	for rows.Next() && n < perKind {
		var h SearchHit
		var desc, content string
		var u int64
		if err := rows.Scan(&h.ID, &h.Kind, &h.Title, &desc, &content, &u); err != nil {
			rows.Close()
			return nil, err
		}
		if s.openCols("library_items", h.ID, field{"name", &h.Title}, field{"description", &desc}, field{"content", &content}) != nil {
			continue
		}
		if h.Kind != LibraryPrompt {
			content = ""
		}
		if !has(h.Title) && !has(desc) && !has(content) {
			continue
		}
		h.UpdatedAt = fromMS(u)
		if snip, ok := around(content, q); ok {
			h.Snippet = snip
		} else {
			h.Snippet = clip(desc, 200)
		}
		out = append(out, h)
		n++
	}
	rows.Close()
	return out, rows.Err()
}
