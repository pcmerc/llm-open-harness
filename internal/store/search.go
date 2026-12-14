package store

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// SearchHit is one search result.
type SearchHit struct {
	Kind      string    `json:"kind"` // session | message | project | prompt | file
	ID        string    `json:"id"`
	SessionID string    `json:"session_id,omitempty"`
	Title     string    `json:"title"`
	Snippet   string    `json:"snippet,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// likePattern builds a case-insensitive substring pattern. '!' is the
// escape character because it means the same in every supported dialect
// (a backslash is itself an escape inside MySQL string literals).
func likePattern(q string) string {
	r := strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")
	return "%" + r.Replace(strings.ToLower(q)) + "%"
}

// MaxEncryptedSearchScan is how many of the newest messages a search
// decrypts and scans when encryption at rest is on.
const MaxEncryptedSearchScan = 2000

// Search finds sessions, message text, projects and library items owned by
// userID ("" = all users) that contain q, case-insensitively. Substring
// search scans rows; per-kind limits keep it bounded.
func (s *Store) Search(ctx context.Context, userID, q string, perKind int) ([]SearchHit, error) {
	if perKind <= 0 || perKind > 100 {
		perKind = 20
	}
	pat := likePattern(q)
	owner := func(col string) (string, []any) {
		if userID == "" {
			return "", nil
		}
		return " AND " + col + "=?", []any{userID}
	}
	out := []SearchHit{}

	cond, args := owner("user_id")
	rows, err := s.query(ctx, `SELECT id, title, updated_at FROM sessions WHERE LOWER(title) LIKE ? ESCAPE '!'`+cond+` ORDER BY updated_at DESC LIMIT ?`,
		append(append([]any{pat}, args...), perKind)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var h SearchHit
		var u int64
		if err := rows.Scan(&h.ID, &h.Title, &u); err != nil {
			rows.Close()
			return nil, err
		}
		h.Kind, h.SessionID, h.UpdatedAt = "session", h.ID, fromMS(u)
		out = append(out, h)
	}
	rows.Close()

	cond, args = owner("s.user_id")
	if s.Keys != nil {
		// Encrypted content can't be matched in SQL: decrypt and scan the
		// newest messages instead.
		rows, err = s.query(ctx, `SELECT m.session_id, m.seq, m.content, s.title, m.created_at FROM messages m JOIN sessions s ON s.id=m.session_id
			WHERE 1=1`+cond+` ORDER BY m.created_at DESC LIMIT ?`, append(args, MaxEncryptedSearchScan)...)
	} else {
		rows, err = s.query(ctx, `SELECT m.session_id, m.seq, m.content, s.title, m.created_at FROM messages m JOIN sessions s ON s.id=m.session_id
			WHERE LOWER(m.content) LIKE ? ESCAPE '!'`+cond+` ORDER BY m.created_at DESC LIMIT ?`,
			append(append([]any{pat}, args...), perKind*3)...)
	}
	if err != nil {
		return nil, err
	}
	n := 0
	for rows.Next() && n < perKind {
		var sid, content, title string
		var seq, c int64
		if err := rows.Scan(&sid, &seq, &content, &title, &c); err != nil {
			rows.Close()
			return nil, err
		}
		if content, err = s.Keys.OpenString(aadMessage(sid, seq), content); err != nil {
			continue // unreadable (e.g. a retired key): skip rather than fail the search
		}
		// The LIKE ran over the stored JSON; match against the text itself
		// so JSON keys and escapes don't produce false hits.
		snip, ok := messageSnippet(content, q)
		if !ok {
			continue
		}
		out = append(out, SearchHit{Kind: "message", ID: sid + ":" + strconv.FormatInt(seq, 10), SessionID: sid, Title: title, Snippet: snip, UpdatedAt: fromMS(c)})
		n++
	}
	rows.Close()

	cond, args = owner("user_id")
	rows, err = s.query(ctx, `SELECT id, name, description, updated_at FROM projects WHERE (LOWER(name) LIKE ? ESCAPE '!' OR LOWER(description) LIKE ? ESCAPE '!' OR LOWER(instructions) LIKE ? ESCAPE '!')`+cond+` ORDER BY updated_at DESC LIMIT ?`,
		append(append([]any{pat, pat, pat}, args...), perKind)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var h SearchHit
		var u int64
		if err := rows.Scan(&h.ID, &h.Title, &h.Snippet, &u); err != nil {
			rows.Close()
			return nil, err
		}
		h.Kind, h.UpdatedAt, h.Snippet = "project", fromMS(u), clip(h.Snippet, 200)
		out = append(out, h)
	}
	rows.Close()

	cond, args = owner("user_id")
	rows, err = s.query(ctx, `SELECT id, kind, name, description, content, updated_at FROM library_items WHERE (LOWER(name) LIKE ? ESCAPE '!' OR LOWER(description) LIKE ? ESCAPE '!' OR (kind='prompt' AND LOWER(content) LIKE ? ESCAPE '!'))`+cond+` ORDER BY updated_at DESC LIMIT ?`,
		append(append([]any{pat, pat, pat}, args...), perKind)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var h SearchHit
		var desc, content string
		var u int64
		if err := rows.Scan(&h.ID, &h.Kind, &h.Title, &desc, &content, &u); err != nil {
			rows.Close()
			return nil, err
		}
		h.UpdatedAt = fromMS(u)
		if snip, ok := around(content, q); ok {
			h.Snippet = snip
		} else {
			h.Snippet = clip(desc, 200)
		}
		out = append(out, h)
	}
	rows.Close()
	return out, rows.Err()
}

// messageSnippet returns text around q in a stored message's text, tool
// input or tool output blocks.
func messageSnippet(content, q string) (string, bool) {
	var blocks []struct {
		Text       string          `json:"text"`
		ToolInput  json.RawMessage `json:"tool_input"`
		ToolOutput string          `json:"tool_output"`
	}
	if json.Unmarshal([]byte(content), &blocks) != nil {
		return "", false
	}
	for _, b := range blocks {
		for _, t := range []string{b.Text, b.ToolOutput, string(b.ToolInput)} {
			if snip, ok := around(t, q); ok {
				return snip, true
			}
		}
	}
	return "", false
}

// around returns up to ~160 characters of text centred on the first
// case-insensitive occurrence of q.
func around(text, q string) (string, bool) {
	i := strings.Index(strings.ToLower(text), strings.ToLower(q))
	if i < 0 || q == "" {
		return "", false
	}
	start, end := max(0, i-60), min(len(text), i+len(q)+100)
	for start > 0 && !utf8.RuneStart(text[start]) {
		start--
	}
	for end < len(text) && !utf8.RuneStart(text[end]) {
		end++
	}
	snip := strings.Join(strings.Fields(text[start:end]), " ")
	if start > 0 {
		snip = "…" + snip
	}
	if end < len(text) {
		snip += "…"
	}
	return snip, true
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
