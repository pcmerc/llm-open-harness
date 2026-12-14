package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ---------- read-only session sharing ----------

// Share grants one user read-only access to another user's session.
type Share struct {
	UserID    string    `json:"user_id"`
	Email     string    `json:"email"`
	Name      string    `json:"name"`
	CreatedBy string    `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// MaxSharesPerSession bounds how widely one session can be shared.
const MaxSharesPerSession = 50

// AddShare grants userID read-only access to sessionID. Sharing twice is a
// no-op.
func (s *Store) AddShare(ctx context.Context, sessionID, userID, by string) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM session_shares WHERE session_id=?`, sessionID).Scan(&n); err != nil {
		return err
	}
	if n >= MaxSharesPerSession {
		return ErrLimit
	}
	_, err := s.exec(ctx, `INSERT INTO session_shares (session_id, user_id, created_by, created_at) VALUES (?,?,?,?)`,
		sessionID, userID, by, now())
	if isUniqueViolation(err) {
		return nil
	}
	if err == nil {
		s.EnqueueMail(ctx, userID, MailShare, sessionID)
	}
	return err
}

// RemoveShare revokes a share. ErrNotFound if there was none.
func (s *Store) RemoveShare(ctx context.Context, sessionID, userID string) error {
	return affected(s.exec(ctx, `DELETE FROM session_shares WHERE session_id=? AND user_id=?`, sessionID, userID))
}

// ListShares lists who a session is shared with.
func (s *Store) ListShares(ctx context.Context, sessionID string) ([]Share, error) {
	rows, err := s.query(ctx, `SELECT sh.user_id, u.email, u.name, sh.created_by, sh.created_at
		FROM session_shares sh JOIN users u ON u.id = sh.user_id
		WHERE sh.session_id=? ORDER BY sh.created_at`, sessionID)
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

// IsSharedWith reports whether sessionID is shared with userID, by name
// or through a team they are in.
func (s *Store) IsSharedWith(ctx context.Context, sessionID, userID string) (bool, error) {
	if ok, err := s.IsSharedWithUser(ctx, sessionID, userID); ok || err != nil {
		return ok, err
	}
	return s.IsTeamShared(ctx, ShareSession, sessionID, userID)
}

// IsSharedWithUser reports whether sessionID is shared with userID by name.
func (s *Store) IsSharedWithUser(ctx context.Context, sessionID, userID string) (bool, error) {
	var one int
	err := s.queryRow(ctx, `SELECT 1 FROM session_shares WHERE session_id=? AND user_id=?`, sessionID, userID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ListSharedWith lists sessions other users have shared with userID, by
// name or with one of their teams, newest activity first.
func (s *Store) ListSharedWith(ctx context.Context, userID string, limit int) ([]*Session, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.query(ctx, `SELECT `+prefixed("s.", sessionCols)+` FROM sessions s
		WHERE s.user_id<>? AND (EXISTS (SELECT 1 FROM session_shares sh WHERE sh.session_id = s.id AND sh.user_id=?)
			OR `+teamShared(ShareSession, "s.id")+`)
		ORDER BY s.updated_at DESC LIMIT ?`, userID, userID, userID, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Session{}
	for rows.Next() {
		x, err := s.scanSession(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, x)
	}
	return out, rows.Err()
}

// prefixed qualifies a comma-separated column list with a table alias.
func prefixed(alias, cols string) string {
	parts := strings.Split(cols, ",")
	for i, c := range parts {
		parts[i] = alias + strings.TrimSpace(c)
	}
	return strings.Join(parts, ", ")
}

// ---------- queued follow-up messages ----------

// QueuedMessage is a message waiting to run after the current turn.
type QueuedMessage struct {
	ID        string    `json:"id"`
	SessionID string    `json:"session_id"`
	UserID    string    `json:"user_id"`
	Text      string    `json:"text"`
	WebSearch bool      `json:"web_search,omitempty"`
	CreatedAt time.Time `json:"created_at"`
}

// MaxQueuedMessages bounds a session's queue.
const MaxQueuedMessages = 20

// EnqueueMessage appends a message to a session's queue.
func (s *Store) EnqueueMessage(ctx context.Context, q *QueuedMessage) error {
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM queued_messages WHERE session_id=?`, q.SessionID).Scan(&n); err != nil {
		return err
	}
	if n >= MaxQueuedMessages {
		return ErrLimit
	}
	q.ID = NewID()
	q.CreatedAt = time.Now().UTC()
	_, err := s.exec(ctx, `INSERT INTO queued_messages (id, session_id, user_id, body, web_search, created_at) VALUES (?,?,?,?,?,?)`,
		q.ID, q.SessionID, q.UserID, s.Keys.SealString(aadQueued(q.ID), q.Text), b2i(q.WebSearch), ms(q.CreatedAt))
	return err
}

// RequeueMessage puts back a message PopQueued removed, keeping its place.
func (s *Store) RequeueMessage(ctx context.Context, q *QueuedMessage) error {
	_, err := s.exec(ctx, `INSERT INTO queued_messages (id, session_id, user_id, body, web_search, created_at) VALUES (?,?,?,?,?,?)`,
		q.ID, q.SessionID, q.UserID, s.Keys.SealString(aadQueued(q.ID), q.Text), b2i(q.WebSearch), ms(q.CreatedAt))
	return err
}

// ListQueue lists a session's queued messages, oldest first.
func (s *Store) ListQueue(ctx context.Context, sessionID string) ([]QueuedMessage, error) {
	rows, err := s.query(ctx, `SELECT id, session_id, user_id, body, web_search, created_at FROM queued_messages
		WHERE session_id=? ORDER BY created_at, id`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []QueuedMessage{}
	for rows.Next() {
		var q QueuedMessage
		var c, ws int64
		if err := rows.Scan(&q.ID, &q.SessionID, &q.UserID, &q.Text, &ws, &c); err != nil {
			return nil, err
		}
		var err error
		if q.Text, err = s.Keys.OpenString(aadQueued(q.ID), q.Text); err != nil {
			return nil, fmt.Errorf("queued message %s: %w", q.ID, err)
		}
		q.WebSearch = ws != 0
		q.CreatedAt = fromMS(c)
		out = append(out, q)
	}
	return out, rows.Err()
}

// DeleteQueued removes one queued message from a session.
func (s *Store) DeleteQueued(ctx context.Context, sessionID, id string) error {
	return affected(s.exec(ctx, `DELETE FROM queued_messages WHERE session_id=? AND id=?`, sessionID, id))
}

// PopQueued removes and returns the oldest queued message, or nil if the
// queue is empty. Safe across replicas: only the caller whose DELETE removes
// the row gets it.
func (s *Store) PopQueued(ctx context.Context, sessionID string) (*QueuedMessage, error) {
	for range 5 {
		q, err := s.ListQueue(ctx, sessionID)
		if err != nil || len(q) == 0 {
			return nil, err
		}
		err = s.DeleteQueued(ctx, sessionID, q[0].ID)
		if err == nil {
			return &q[0], nil
		}
		if !errors.Is(err, ErrNotFound) {
			return nil, err
		}
		// Another replica took it; try the next one.
	}
	return nil, nil
}

// ---------- plan ----------

// LatestEvent returns the newest event of type typ, or nil.
func (s *Store) LatestEvent(ctx context.Context, sessionID, typ string) (*Event, error) {
	var e Event
	var data string
	var c int64
	err := s.queryRow(ctx, `SELECT seq, type, data, created_at FROM events WHERE session_id=? AND type=? ORDER BY seq DESC LIMIT 1`,
		sessionID, typ).Scan(&e.Seq, &e.Type, &data, &c)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if data, err = s.Keys.OpenString(aadEvent(sessionID, e.Seq), data); err != nil {
		return nil, fmt.Errorf("event %d: %w", e.Seq, err)
	}
	e.Data, e.CreatedAt = json.RawMessage(data), fromMS(c)
	return &e, nil
}
