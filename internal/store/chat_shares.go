package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// ---------- read-only chat sharing ----------
//
// A chat's owner can share it with named users, who can then read it
// (every branch and its attachments) but not write in it. Nobody else can
// read a chat, administrators included.

// AddChatShare grants userID read-only access to chatID. Sharing twice is
// a no-op; ErrLimit when the chat is shared with MaxSharesPerSession users.
func (s *Store) AddChatShare(ctx context.Context, chatID, userID, by string) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM chat_shares WHERE chat_id=?`, chatID).Scan(&n); err != nil {
		return err
	}
	if n >= MaxSharesPerSession {
		return ErrLimit
	}
	_, err := s.exec(ctx, `INSERT INTO chat_shares (chat_id, user_id, created_by, created_at) VALUES (?,?,?,?)`,
		chatID, userID, by, now())
	if isUniqueViolation(err) {
		return nil
	}
	if err == nil {
		s.EnqueueMail(ctx, userID, MailChatShare, chatID)
	}
	return err
}

// RemoveChatShare revokes a share. ErrNotFound if there was none.
func (s *Store) RemoveChatShare(ctx context.Context, chatID, userID string) error {
	return affected(s.exec(ctx, `DELETE FROM chat_shares WHERE chat_id=? AND user_id=?`, chatID, userID))
}

// ListChatShares lists who a chat is shared with.
func (s *Store) ListChatShares(ctx context.Context, chatID string) ([]Share, error) {
	rows, err := s.query(ctx, `SELECT sh.user_id, u.email, u.name, sh.created_by, sh.created_at
		FROM chat_shares sh JOIN users u ON u.id = sh.user_id
		WHERE sh.chat_id=? ORDER BY sh.created_at`, chatID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Share{}
	for rows.Next() {
		var x Share
		var c int64
		if err := rows.Scan(&x.UserID, &x.Email, &x.Name, &x.CreatedBy, &c); err != nil {
			return nil, err
		}
		x.CreatedAt = fromMS(c)
		out = append(out, x)
	}
	return out, rows.Err()
}

// IsChatSharedWith reports whether chatID is shared with userID, by name
// or through a team they are in.
func (s *Store) IsChatSharedWith(ctx context.Context, chatID, userID string) (bool, error) {
	if ok, err := s.IsChatSharedWithUser(ctx, chatID, userID); ok || err != nil {
		return ok, err
	}
	return s.IsTeamShared(ctx, ShareChat, chatID, userID)
}

// IsChatSharedWithUser reports whether chatID is shared with userID by name.
func (s *Store) IsChatSharedWithUser(ctx context.Context, chatID, userID string) (bool, error) {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM chat_shares WHERE chat_id=? AND user_id=?`, chatID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListChatsSharedWith lists chats other users have shared with userID, by
// name or with one of their teams, most recently updated first.
func (s *Store) ListChatsSharedWith(ctx context.Context, userID string, limit int) ([]*Chat, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.query(ctx, `SELECT `+prefixed("c.", chatCols)+` FROM chats c
		WHERE c.user_id<>? AND (EXISTS (SELECT 1 FROM chat_shares sh WHERE sh.chat_id = c.id AND sh.user_id=?)
			OR `+teamShared(ShareChat, "c.id")+`)
		ORDER BY c.updated_at DESC LIMIT ?`, userID, userID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Chat{}
	for rows.Next() {
		c, err := s.scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// ---------- chat search ----------

// errNoChatOwner guards SearchChats: chats are private, so there is no
// "every user" chat search.
var errNoChatOwner = errors.New("store: chat search needs a user")

// SearchChats finds userID's own chats whose title, or the text of one of
// their messages (any branch), contains q case-insensitively. Hits are of
// kind "chat" and "chat_message". With encryption on, or to match text
// rather than stored JSON, rows are checked here; the newest
// MaxEncryptedSearchScan chats and messages are scanned when sealed.
func (s *Store) SearchChats(ctx context.Context, userID, q string, perKind int) ([]SearchHit, error) {
	if userID == "" {
		return nil, errNoChatOwner
	}
	if perKind <= 0 || perKind > 100 {
		perKind = 20
	}
	sealed := s.Keys != nil
	// Messages are stored as JSON, which escapes characters such as " and
	// (from encoding/json) & < >: match the query as it can appear there.
	pats := jsonForms(q)
	out := []SearchHit{}

	// Titles. All of the user's chat titles are kept for message hits.
	titles := map[string]string{}
	rows, err := s.query(ctx, `SELECT id, title, updated_at FROM chats WHERE user_id=? ORDER BY updated_at DESC LIMIT ?`, userID, MaxEncryptedSearchScan)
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
		if s.openCols("chats", id, field{"title", &title}) != nil {
			continue
		}
		titles[id] = title
		if n < perKind && strings.Contains(strings.ToLower(title), strings.ToLower(q)) {
			out = append(out, SearchHit{Kind: "chat", ID: id, ChatID: id, Title: title, UpdatedAt: fromMS(u)})
			n++
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Message text. Unsealed rows are narrowed in SQL first; the match is
	// then made on the message's text, not its JSON.
	query := `SELECT m.id, m.chat_id, m.content, m.created_at FROM chat_messages m JOIN chats c ON c.id = m.chat_id WHERE c.user_id=?`
	args := []any{userID}
	if !sealed {
		query += ` AND (LOWER(m.content) LIKE ? ESCAPE '!' OR LOWER(m.content) LIKE ? ESCAPE '!')`
		args = append(args, likePattern(pats[0]), likePattern(pats[1]))
	}
	rows, err = s.query(ctx, query+` ORDER BY m.created_at DESC LIMIT ?`, append(args, MaxEncryptedSearchScan)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	n = 0
	for rows.Next() && n < perKind {
		var id, chatID, content string
		var c int64
		if err := rows.Scan(&id, &chatID, &content, &c); err != nil {
			return nil, err
		}
		if s.openCols("chat_messages", id, field{"content", &content}) != nil {
			continue
		}
		snip, ok := chatSnippet(content, q)
		if !ok {
			continue
		}
		out = append(out, SearchHit{Kind: "chat_message", ID: id, ChatID: chatID, Title: titles[chatID], Snippet: snip, UpdatedAt: fromMS(c)})
		n++
	}
	return out, rows.Err()
}

// jsonForms returns q as it appears inside a JSON string, with and
// without HTML characters escaped.
func jsonForms(q string) [2]string {
	var out [2]string
	for i, html := range []bool{true, false} {
		var b strings.Builder
		enc := json.NewEncoder(&b)
		enc.SetEscapeHTML(html)
		_ = enc.Encode(q)
		v := strings.TrimSpace(b.String())
		out[i] = v[1 : len(v)-1]
	}
	return out
}

// chatSnippet returns text around q in a stored chat message: the user's
// text, or the text the model wrote. Tool input and output (pages read,
// search results) are not searched: they are what others wrote.
func chatSnippet(content, q string) (string, bool) {
	var m struct {
		Text string `json:"text"`
		Turn []struct {
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"turn"`
	}
	if json.Unmarshal([]byte(content), &m) != nil {
		return "", false
	}
	if snip, ok := around(m.Text, q); ok {
		return snip, true
	}
	for _, t := range m.Turn {
		if t.Role != "assistant" {
			continue
		}
		for _, b := range t.Content {
			if b.Type != "text" {
				continue
			}
			if snip, ok := around(b.Text, q); ok {
				return snip, true
			}
		}
	}
	return "", false
}
