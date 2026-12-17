package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ---------- users ----------

type User struct {
	ID          string    `json:"id"`
	Email       string    `json:"email"`
	Name        string    `json:"name"`
	Role        string    `json:"role"`
	Disabled    bool      `json:"disabled"`
	OIDCIssuer  string    `json:"oidc_issuer,omitempty"`
	OIDCSubject string    `json:"-"`
	CreatedAt   time.Time `json:"created_at"`
	LastLoginAt time.Time `json:"last_login_at"`
	// DeleteAfter is set while the account waits to be deleted: it is
	// disabled and its data is purged after this time unless restored.
	DeleteAfter *time.Time `json:"delete_after,omitempty"`
	// DeleteRequestedBy is the administrator who scheduled the deletion.
	DeleteRequestedBy string `json:"-"`
	// SCIM marks an account the identity provider manages through SCIM;
	// ExternalID is the provider's id for it.
	SCIM       bool   `json:"scim,omitempty"`
	ExternalID string `json:"-"`
}

const userCols = `id, email, name, role, disabled, oidc_issuer, oidc_subject, created_at, last_login_at, delete_after, delete_requested_by, scim, external_id`

func scanUser(sc interface{ Scan(...any) error }) (*User, error) {
	var u User
	var dis, c, l, del, scim int64
	if err := sc.Scan(&u.ID, &u.Email, &u.Name, &u.Role, &dis, &u.OIDCIssuer, &u.OIDCSubject, &c, &l, &del, &u.DeleteRequestedBy, &scim, &u.ExternalID); err != nil {
		return nil, notFound(err)
	}
	u.Disabled, u.CreatedAt, u.LastLoginAt, u.SCIM = dis != 0, fromMS(c), fromMS(l), scim != 0
	if del > 0 {
		t := fromMS(del)
		u.DeleteAfter = &t
	}
	return &u, nil
}

func (s *Store) CreateUser(ctx context.Context, u *User) error {
	if u.ID == "" {
		u.ID = NewID()
	}
	u.CreatedAt = time.Now().UTC()
	_, err := s.exec(ctx, `INSERT INTO users (`+userCols+`) VALUES (?,?,?,?,?,?,?,?,?,0,'',?,?)`,
		u.ID, u.Email, u.Name, u.Role, b2i(u.Disabled), u.OIDCIssuer, u.OIDCSubject, ms(u.CreatedAt), ms(u.LastLoginAt), b2i(u.SCIM), u.ExternalID)
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

func (s *Store) GetUser(ctx context.Context, id string) (*User, error) {
	return scanUser(s.queryRow(ctx, `SELECT `+userCols+` FROM users WHERE id = ?`, id))
}

func (s *Store) GetUserByEmail(ctx context.Context, email string) (*User, error) {
	return scanUser(s.queryRow(ctx, `SELECT `+userCols+` FROM users WHERE email = ?`, email))
}

func (s *Store) ListUsers(ctx context.Context) ([]*User, error) {
	rows, err := s.query(ctx, `SELECT `+userCols+` FROM users ORDER BY email`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

func (s *Store) UpdateUser(ctx context.Context, u *User) error {
	res, err := s.exec(ctx, `UPDATE users SET name=?, role=?, disabled=?, oidc_issuer=?, oidc_subject=?, last_login_at=? WHERE id=?`,
		u.Name, u.Role, b2i(u.Disabled), u.OIDCIssuer, u.OIDCSubject, ms(u.LastLoginAt), u.ID)
	return affected(res, err)
}

func (s *Store) CountUsers(ctx context.Context) (int, error) {
	var n int
	err := s.queryRow(ctx, `SELECT COUNT(*) FROM users`).Scan(&n)
	return n, err
}

// ---------- tokens (login sessions and API keys) ----------

type Token struct {
	ID         string    `json:"id"`
	Hash       string    `json:"-"`
	UserID     string    `json:"user_id"`
	Kind       string    `json:"kind"` // session | api_key
	Name       string    `json:"name"`
	Prefix     string    `json:"prefix"`
	CreatedAt  time.Time `json:"created_at"`
	ExpiresAt  time.Time `json:"expires_at"`
	LastUsedAt time.Time `json:"last_used_at"`
	// MFAAt and MFAMethod: when and how a login session (or the login
	// code it comes from) passed MFA; zero when it didn't.
	MFAAt     time.Time `json:"-"`
	MFAMethod string    `json:"-"`
}

const tokenCols = `hash, id, user_id, kind, name, prefix, created_at, expires_at, last_used_at, mfa_at, mfa_method`

func scanToken(sc interface{ Scan(...any) error }) (*Token, error) {
	var t Token
	var c, e, l, m int64
	if err := sc.Scan(&t.Hash, &t.ID, &t.UserID, &t.Kind, &t.Name, &t.Prefix, &c, &e, &l, &m, &t.MFAMethod); err != nil {
		return nil, notFound(err)
	}
	t.CreatedAt, t.ExpiresAt, t.LastUsedAt, t.MFAAt = fromMS(c), fromMS(e), fromMS(l), fromMS(m)
	return &t, nil
}

func (s *Store) CreateToken(ctx context.Context, t *Token) error {
	if t.ID == "" {
		t.ID = NewID()
	}
	t.CreatedAt = time.Now().UTC()
	_, err := s.exec(ctx, `INSERT INTO tokens (`+tokenCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
		t.Hash, t.ID, t.UserID, t.Kind, t.Name, t.Prefix, ms(t.CreatedAt), ms(t.ExpiresAt), 0, ms(t.MFAAt), t.MFAMethod)
	return err
}

func (s *Store) GetTokenByHash(ctx context.Context, hash string) (*Token, error) {
	return scanToken(s.queryRow(ctx, `SELECT `+tokenCols+` FROM tokens WHERE hash = ?`, hash))
}

func (s *Store) TouchToken(ctx context.Context, hash string) error {
	_, err := s.exec(ctx, `UPDATE tokens SET last_used_at=? WHERE hash=?`, now(), hash)
	return err
}

func (s *Store) ListTokens(ctx context.Context, userID, kind string) ([]*Token, error) {
	rows, err := s.query(ctx, `SELECT `+tokenCols+` FROM tokens WHERE user_id=? AND kind=? ORDER BY created_at DESC`, userID, kind)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Token
	for rows.Next() {
		t, err := scanToken(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// DeleteToken removes a token owned by userID ("" = any owner, admin use).
func (s *Store) DeleteToken(ctx context.Context, id, userID string) error {
	if userID == "" {
		return affected(s.exec(ctx, `DELETE FROM tokens WHERE id=?`, id))
	}
	return affected(s.exec(ctx, `DELETE FROM tokens WHERE id=? AND user_id=?`, id, userID))
}

func (s *Store) DeleteTokenByHash(ctx context.Context, hash string) error {
	_, err := s.exec(ctx, `DELETE FROM tokens WHERE hash=?`, hash)
	return err
}

// DeleteUserTokensOfKind revokes a user's credentials of one kind
// (session, api_key).
func (s *Store) DeleteUserTokensOfKind(ctx context.Context, userID, kind string) error {
	_, err := s.exec(ctx, `DELETE FROM tokens WHERE user_id=? AND kind=?`, userID, kind)
	return err
}

// DeleteUserTokens revokes every credential of a user (on disable/role change).
func (s *Store) DeleteUserTokens(ctx context.Context, userID string) error {
	_, err := s.exec(ctx, `DELETE FROM tokens WHERE user_id=?`, userID)
	return err
}

// ---------- OIDC login state ----------

type OIDCState struct {
	State, Provider, Nonce, Verifier string
	CLIPort                          int
	ExpiresAt                        time.Time
}

func (s *Store) PutOIDCState(ctx context.Context, st *OIDCState) error {
	_, _ = s.exec(ctx, `DELETE FROM oidc_states WHERE expires_at < ?`, now())
	_, err := s.exec(ctx, `INSERT INTO oidc_states (state, provider, nonce, verifier, cli_port, expires_at) VALUES (?,?,?,?,?,?)`,
		st.State, st.Provider, st.Nonce, st.Verifier, st.CLIPort, ms(st.ExpiresAt))
	return err
}

// TakeOIDCState fetches and deletes state atomically (single use).
func (s *Store) TakeOIDCState(ctx context.Context, state string) (*OIDCState, error) {
	var st OIDCState
	var exp int64
	err := s.queryRow(ctx, `SELECT state, provider, nonce, verifier, cli_port, expires_at FROM oidc_states WHERE state=?`, state).
		Scan(&st.State, &st.Provider, &st.Nonce, &st.Verifier, &st.CLIPort, &exp)
	if err != nil {
		return nil, notFound(err)
	}
	res, err := s.exec(ctx, `DELETE FROM oidc_states WHERE state=?`, state)
	if err := affected(res, err); err != nil {
		return nil, ErrNotFound // lost a race: someone else consumed it
	}
	st.ExpiresAt = fromMS(exp)
	if time.Now().After(st.ExpiresAt) {
		return nil, ErrNotFound
	}
	return &st, nil
}

// ---------- agent sessions ----------

type SessionConfig struct {
	VerifyCommands []string `json:"verify_commands,omitempty"`
	SystemPrompt   string   `json:"system_prompt,omitempty"`
	// AutoApprove lists tool names this session auto-allows (still bounded by policy deny rules).
	AutoApprove []string `json:"auto_approve,omitempty"`
	// DisabledTools are hidden from the model for this session.
	DisabledTools []string `json:"disabled_tools,omitempty"`
	// Effort is the reasoning effort picked for this session; empty uses
	// the model's default. Checked against the model's levels when set.
	Effort string `json:"effort,omitempty"`
	// CompactAt lowers where older messages are summarized, as a fraction
	// of the context window (0: the server's agent.compaction_ratio).
	CompactAt float64 `json:"compact_at,omitempty"`
}

type Session struct {
	ID           string        `json:"id"`
	UserID       string        `json:"user_id"`
	Title        string        `json:"title"`
	ProjectID    string        `json:"project_id"`
	Model        string        `json:"model"`
	Status       string        `json:"status"` // idle|running|waiting_approval|failed
	Config       SessionConfig `json:"config"`
	TokensIn     int64         `json:"tokens_in"`
	TokensOut    int64         `json:"tokens_out"`
	LeaseOwner   string        `json:"-"`
	LeaseExpires time.Time     `json:"-"`
	CreatedAt    time.Time     `json:"created_at"`
	UpdatedAt    time.Time     `json:"updated_at"`
}

const sessionCols = `id, user_id, title, project_id, model, status, config, tokens_in, tokens_out, lease_owner, lease_expires, created_at, updated_at`

func (s *Store) scanSession(sc interface{ Scan(...any) error }) (*Session, error) {
	var x Session
	var cfg string
	var le, c, u int64
	if err := sc.Scan(&x.ID, &x.UserID, &x.Title, &x.ProjectID, &x.Model, &x.Status, &cfg, &x.TokensIn, &x.TokensOut, &x.LeaseOwner, &le, &c, &u); err != nil {
		return nil, notFound(err)
	}
	if err := s.openCols("sessions", x.ID, field{"title", &x.Title}, field{"config", &cfg}); err != nil {
		return nil, err
	}
	_ = json.Unmarshal([]byte(cfg), &x.Config)
	x.LeaseExpires, x.CreatedAt, x.UpdatedAt = fromMS(le), fromMS(c), fromMS(u)
	return &x, nil
}

func (s *Store) CreateSession(ctx context.Context, x *Session) error {
	if x.ID == "" {
		x.ID = NewID()
	}
	x.CreatedAt = time.Now().UTC()
	x.UpdatedAt = x.CreatedAt
	if x.Status == "" {
		x.Status = "idle"
	}
	cfg, _ := json.Marshal(x.Config)
	_, err := s.exec(ctx, `INSERT INTO sessions (`+sessionCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		x.ID, x.UserID, s.sealCol("sessions", "title", x.ID, x.Title), x.ProjectID, x.Model, x.Status,
		s.sealCol("sessions", "config", x.ID, string(cfg)), 0, 0, "", 0, ms(x.CreatedAt), ms(x.UpdatedAt))
	return err
}

func (s *Store) GetSession(ctx context.Context, id string) (*Session, error) {
	return s.scanSession(s.queryRow(ctx, `SELECT `+sessionCols+` FROM sessions WHERE id=?`, id))
}

// ListSessions lists a user's sessions ("" = all users).
func (s *Store) ListSessions(ctx context.Context, userID string, limit int) ([]*Session, error) {
	return s.ListSessionsIn(ctx, userID, "", limit)
}

// ListSessionsIn lists sessions, optionally only those in projectID.
// userID "" means all users.
func (s *Store) ListSessionsIn(ctx context.Context, userID, projectID string, limit int) ([]*Session, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	q := `SELECT ` + sessionCols + ` FROM sessions WHERE 1=1`
	var args []any
	if userID != "" {
		q += ` AND user_id=?`
		args = append(args, userID)
	}
	if projectID != "" {
		q += ` AND project_id=?`
		args = append(args, projectID)
	}
	q += ` ORDER BY updated_at DESC LIMIT ?`
	rows, err := s.query(ctx, q, append(args, limit)...)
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

// UpdateSession saves a session's title, project, model and config.
func (s *Store) UpdateSession(ctx context.Context, x *Session) error {
	cfg, _ := json.Marshal(x.Config)
	x.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE sessions SET title=?, project_id=?, model=?, config=?, updated_at=? WHERE id=?`,
		s.sealCol("sessions", "title", x.ID, x.Title), x.ProjectID, x.Model, s.sealCol("sessions", "config", x.ID, string(cfg)), ms(x.UpdatedAt), x.ID))
}

func (s *Store) DeleteSession(ctx context.Context, id string) error {
	// Explicit child deletes: MySQL ignores inline REFERENCES clauses.
	for _, t := range []string{"messages", "events", "approvals", "session_shares", "queued_messages", "session_repos"} {
		if _, err := s.exec(ctx, `DELETE FROM `+t+` WHERE session_id=?`, id); err != nil {
			return err
		}
	}
	if err := s.DeleteTeamShares(ctx, ShareSession, id); err != nil {
		return err
	}
	if err := s.DeleteEmbedding(ctx, EmbedSession, id); err != nil {
		return err
	}
	return affected(s.exec(ctx, `DELETE FROM sessions WHERE id=?`, id))
}

func (s *Store) SetSessionStatus(ctx context.Context, id, status string) error {
	_, err := s.exec(ctx, `UPDATE sessions SET status=?, updated_at=? WHERE id=?`, status, now(), id)
	return err
}

func (s *Store) AddSessionUsage(ctx context.Context, id string, in, out int) error {
	_, err := s.exec(ctx, `UPDATE sessions SET tokens_in=tokens_in+?, tokens_out=tokens_out+?, updated_at=? WHERE id=?`, in, out, now(), id)
	return err
}

// AcquireLease claims exclusive run rights on a session for owner. It
// succeeds if unleased, expired, or already held by owner. This is what lets
// many server replicas share one database safely.
func (s *Store) AcquireLease(ctx context.Context, id, owner string, ttl time.Duration) (bool, error) {
	n := now()
	res, err := s.exec(ctx, `UPDATE sessions SET lease_owner=?, lease_expires=? WHERE id=? AND (lease_owner='' OR lease_expires < ? OR lease_owner=?)`,
		owner, n+ttl.Milliseconds(), id, n, owner)
	if err != nil {
		return false, err
	}
	c, err := res.RowsAffected()
	return c == 1, err
}

func (s *Store) ReleaseLease(ctx context.Context, id, owner string) error {
	_, err := s.exec(ctx, `UPDATE sessions SET lease_owner='', lease_expires=0 WHERE id=? AND lease_owner=?`, id, owner)
	return err
}

// ---------- messages ----------

type StoredMessage struct {
	Seq       int64           `json:"seq"`
	Role      string          `json:"role"`
	Content   json.RawMessage `json:"content"`
	Compacted bool            `json:"compacted"`
	CreatedAt time.Time       `json:"created_at"`
}

func (s *Store) AppendMessage(ctx context.Context, sessionID, role string, content json.RawMessage) (int64, error) {
	var seq int64
	if err := s.queryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM messages WHERE session_id=?`, sessionID).Scan(&seq); err != nil {
		return 0, err
	}
	seq++
	_, err := s.exec(ctx, `INSERT INTO messages (session_id, seq, role, content, compacted, created_at) VALUES (?,?,?,?,0,?)`,
		sessionID, seq, role, s.Keys.SealString(aadMessage(sessionID, seq), string(content)), now())
	return seq, err
}

// ListMessages returns messages; activeOnly skips compacted ones.
func (s *Store) ListMessages(ctx context.Context, sessionID string, activeOnly bool) ([]StoredMessage, error) {
	q := `SELECT seq, role, content, compacted, created_at FROM messages WHERE session_id=?`
	if activeOnly {
		q += ` AND compacted=0`
	}
	rows, err := s.query(ctx, q+` ORDER BY seq`, sessionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []StoredMessage
	for rows.Next() {
		var m StoredMessage
		var content string
		var comp, c int64
		if err := rows.Scan(&m.Seq, &m.Role, &content, &comp, &c); err != nil {
			return nil, err
		}
		if content, err = s.Keys.OpenString(aadMessage(sessionID, m.Seq), content); err != nil {
			return nil, fmt.Errorf("message %d: %w", m.Seq, err)
		}
		m.Content, m.Compacted, m.CreatedAt = json.RawMessage(content), comp != 0, fromMS(c)
		out = append(out, m)
	}
	return out, rows.Err()
}

// MarkCompacted flags messages with seq <= upTo as compacted.
func (s *Store) MarkCompacted(ctx context.Context, sessionID string, upTo int64) error {
	_, err := s.exec(ctx, `UPDATE messages SET compacted=1 WHERE session_id=? AND seq<=?`, sessionID, upTo)
	return err
}

// ---------- events ----------

type Event struct {
	Seq       int64           `json:"seq"`
	Type      string          `json:"type"`
	Data      json.RawMessage `json:"data"`
	CreatedAt time.Time       `json:"created_at"`
}

func (s *Store) AppendEvent(ctx context.Context, sessionID, typ string, data any) (*Event, error) {
	raw, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	var seq int64
	if err := s.queryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id=?`, sessionID).Scan(&seq); err != nil {
		return nil, err
	}
	seq++
	e := &Event{Seq: seq, Type: typ, Data: raw, CreatedAt: time.Now().UTC()}
	_, err = s.exec(ctx, `INSERT INTO events (session_id, seq, type, data, created_at) VALUES (?,?,?,?,?)`,
		sessionID, seq, typ, s.Keys.SealString(aadEvent(sessionID, seq), string(raw)), ms(e.CreatedAt))
	return e, err
}

// EvStreamCompacted marks where transient events were compacted away.
const EvStreamCompacted = "stream_compacted"

// CompactEventsAfter removes events of one type with seq > afterSeq, except
// that the newest is kept as an empty EvStreamCompacted marker. Sequence
// numbers are MAX(seq)+1, so deleting the newest event would let later
// events reuse its number, and live clients that had already seen it would
// skip them.
func (s *Store) CompactEventsAfter(ctx context.Context, sessionID, typ string, afterSeq int64) error {
	var last int64
	if err := s.queryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id=? AND type=? AND seq>?`,
		sessionID, typ, afterSeq).Scan(&last); err != nil {
		return err
	}
	if last == 0 {
		return nil
	}
	if _, err := s.exec(ctx, `DELETE FROM events WHERE session_id=? AND type=? AND seq>? AND seq<?`, sessionID, typ, afterSeq, last); err != nil {
		return err
	}
	_, err := s.exec(ctx, `UPDATE events SET type=?, data=? WHERE session_id=? AND seq=?`, EvStreamCompacted, "{}", sessionID, last)
	return err
}

// LastEventSeq returns the newest event sequence number (0 if none).
func (s *Store) LastEventSeq(ctx context.Context, sessionID string) (int64, error) {
	var seq int64
	err := s.queryRow(ctx, `SELECT COALESCE(MAX(seq), 0) FROM events WHERE session_id=?`, sessionID).Scan(&seq)
	return seq, err
}

func (s *Store) ListEvents(ctx context.Context, sessionID string, afterSeq int64, limit int) ([]Event, error) {
	if limit <= 0 || limit > 1000 {
		limit = 500
	}
	rows, err := s.query(ctx, `SELECT seq, type, data, created_at FROM events WHERE session_id=? AND seq>? ORDER BY seq LIMIT ?`, sessionID, afterSeq, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var data string
		var c int64
		if err := rows.Scan(&e.Seq, &e.Type, &data, &c); err != nil {
			return nil, err
		}
		if data, err = s.Keys.OpenString(aadEvent(sessionID, e.Seq), data); err != nil {
			return nil, fmt.Errorf("event %d: %w", e.Seq, err)
		}
		e.Data, e.CreatedAt = json.RawMessage(data), fromMS(c)
		out = append(out, e)
	}
	return out, rows.Err()
}

// ---------- approvals ----------

type Approval struct {
	ID        string          `json:"id"`
	SessionID string          `json:"session_id"`
	ToolName  string          `json:"tool_name"`
	ToolInput json.RawMessage `json:"tool_input"`
	Subject   string          `json:"subject"`
	Status    string          `json:"status"` // pending|approved|denied|expired
	DecidedBy string          `json:"decided_by,omitempty"`
	Reason    string          `json:"reason,omitempty"`
	CreatedAt time.Time       `json:"created_at"`
	DecidedAt time.Time       `json:"decided_at"`
}

const approvalCols = `id, session_id, tool_name, tool_input, subject, status, decided_by, reason, created_at, decided_at`

func (s *Store) scanApproval(sc interface{ Scan(...any) error }) (*Approval, error) {
	var a Approval
	var in, subj string
	var c, d int64
	if err := sc.Scan(&a.ID, &a.SessionID, &a.ToolName, &in, &subj, &a.Status, &a.DecidedBy, &a.Reason, &c, &d); err != nil {
		return nil, notFound(err)
	}
	var err error
	if in, err = s.Keys.OpenString(aadApproval("tool_input", a.ID), in); err != nil {
		return nil, fmt.Errorf("approval %s: %w", a.ID, err)
	}
	if a.Subject, err = s.Keys.OpenString(aadApproval("subject", a.ID), subj); err != nil {
		return nil, fmt.Errorf("approval %s: %w", a.ID, err)
	}
	if err := s.openCols("approvals", a.ID, field{"reason", &a.Reason}); err != nil {
		return nil, err
	}
	a.ToolInput, a.CreatedAt, a.DecidedAt = json.RawMessage(in), fromMS(c), fromMS(d)
	return &a, nil
}

func (s *Store) CreateApproval(ctx context.Context, a *Approval) error {
	if a.ID == "" {
		a.ID = NewID()
	}
	a.Status, a.CreatedAt = "pending", time.Now().UTC()
	_, err := s.exec(ctx, `INSERT INTO approvals (`+approvalCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.SessionID, a.ToolName, s.Keys.SealString(aadApproval("tool_input", a.ID), string(a.ToolInput)),
		s.Keys.SealString(aadApproval("subject", a.ID), a.Subject), a.Status, "", "", ms(a.CreatedAt), 0)
	if err == nil {
		s.enqueueMailFor(ctx, MailApproval, `SELECT user_id FROM sessions WHERE id=?`, a.SessionID, a.SessionID)
	}
	return err
}

func (s *Store) GetApproval(ctx context.Context, id string) (*Approval, error) {
	return s.scanApproval(s.queryRow(ctx, `SELECT `+approvalCols+` FROM approvals WHERE id=?`, id))
}

func (s *Store) ListApprovals(ctx context.Context, sessionID, status string) ([]*Approval, error) {
	var rows *sql.Rows
	var err error
	if status == "" {
		rows, err = s.query(ctx, `SELECT `+approvalCols+` FROM approvals WHERE session_id=? ORDER BY created_at`, sessionID)
	} else {
		rows, err = s.query(ctx, `SELECT `+approvalCols+` FROM approvals WHERE session_id=? AND status=? ORDER BY created_at`, sessionID, status)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*Approval
	for rows.Next() {
		a, err := s.scanApproval(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DecideApproval transitions a pending approval exactly once.
func (s *Store) DecideApproval(ctx context.Context, id, status, decidedBy, reason string) error {
	if status != "approved" && status != "denied" && status != "expired" {
		return errors.New("invalid approval status")
	}
	res, err := s.exec(ctx, `UPDATE approvals SET status=?, decided_by=?, reason=?, decided_at=? WHERE id=? AND status='pending'`,
		status, decidedBy, s.sealCol("approvals", "reason", id, reason), now(), id)
	if err := affected(res, err); err == ErrNotFound {
		return ErrConflict
	} else if err != nil {
		return err
	}
	return nil
}

// ---------- usage ----------

func Day(t time.Time) string { return t.UTC().Format("2006-01-02") }

func (s *Store) AddUsage(ctx context.Context, userID string, tokens int) error {
	day := Day(time.Now())
	res, err := s.exec(ctx, `UPDATE usage_daily SET tokens=tokens+? WHERE user_id=? AND day=?`, tokens, userID, day)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return nil
	}
	_, err = s.exec(ctx, `INSERT INTO usage_daily (user_id, day, tokens) VALUES (?,?,?)`, userID, day, tokens)
	if isUniqueViolation(err) { // concurrent insert won; retry the update
		_, err = s.exec(ctx, `UPDATE usage_daily SET tokens=tokens+? WHERE user_id=? AND day=?`, tokens, userID, day)
	}
	return err
}

func (s *Store) UsageToday(ctx context.Context, userID string) (int64, error) {
	var n int64
	err := s.queryRow(ctx, `SELECT tokens FROM usage_daily WHERE user_id=? AND day=?`, userID, Day(time.Now())).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

// ---------- audit ----------

type AuditEntry struct {
	ID        string          `json:"id"`
	ActorID   string          `json:"actor_id"`
	Action    string          `json:"action"`
	Target    string          `json:"target"`
	Detail    json.RawMessage `json:"detail"`
	IP        string          `json:"ip"`
	CreatedAt time.Time       `json:"created_at"`
	// Seq numbers entries in the order they were written; 0 for entries
	// written before the audit log was chained.
	Seq int64 `json:"seq"`
}

func (s *Store) ListAudit(ctx context.Context, limit int) ([]AuditEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 200
	}
	rows, err := s.query(ctx, `SELECT id, actor_id, action, target, detail, ip, created_at, seq FROM audit_log ORDER BY seq DESC, created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditEntry
	for rows.Next() {
		var a AuditEntry
		var d string
		var c int64
		if err := rows.Scan(&a.ID, &a.ActorID, &a.Action, &a.Target, &d, &a.IP, &c, &a.Seq); err != nil {
			return nil, err
		}
		if err := s.openCols("audit_log", a.ID, field{"detail", &d}); err != nil {
			// Keep the entry visible (who did what, when) even if its
			// details can't be read, e.g. after a key was retired.
			d = `{"error":"details are encrypted with a key that is not configured"}`
		}
		a.Detail, a.CreatedAt = json.RawMessage(d), fromMS(c)
		out = append(out, a)
	}
	return out, rows.Err()
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func affected(res sql.Result, err error) error {
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// ---------- compaction summary ----------

func (s *Store) GetSessionSummary(ctx context.Context, id string) (string, error) {
	var v sql.NullString
	if err := s.queryRow(ctx, `SELECT summary FROM sessions WHERE id=?`, id).Scan(&v); err != nil {
		return "", notFound(err)
	}
	return s.Keys.OpenString(aadSummary(id), v.String)
}

// ApplyCompaction stores a new rolling summary and marks messages up to seq
// as compacted, atomically.
func (s *Store) ApplyCompaction(ctx context.Context, id, summary string, upTo int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE sessions SET summary=?, updated_at=? WHERE id=?`), s.Keys.SealString(aadSummary(id), summary), now(), id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE messages SET compacted=1 WHERE session_id=? AND seq<=?`), id, upTo); err != nil {
		return err
	}
	return tx.Commit()
}
