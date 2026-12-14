package store

import (
	"context"
	"database/sql"
	"errors"
	"time"
)

// ---------- Git accounts and session repositories ----------

// Git account kinds.
const (
	GitOAuth = "oauth" // connected with a sign-in to the host's app
	GitToken = "token" // a personal access token the user pasted
)

// Session repository states.
const (
	RepoPending = "pending" // cloned at the session's first run
	RepoReady   = "ready"
	RepoFailed  = "failed"
)

// GitAccount is a user's connection to one Git host. Token and
// RefreshToken are sealed at rest and never leave the server.
type GitAccount struct {
	ID           string    `json:"-"`
	UserID       string    `json:"-"`
	Host         string    `json:"host"`
	Kind         string    `json:"kind"`
	Login        string    `json:"login"`
	Token        string    `json:"-"`
	RefreshToken string    `json:"-"`
	ExpiresAt    time.Time `json:"-"` // zero: doesn't expire
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

const gitAccountCols = `id, user_id, host, kind, login, token, refresh_token, expires_at, created_at, updated_at`

func (s *Store) scanGitAccount(sc interface{ Scan(...any) error }) (*GitAccount, error) {
	var a GitAccount
	var exp, c, u int64
	if err := sc.Scan(&a.ID, &a.UserID, &a.Host, &a.Kind, &a.Login, &a.Token, &a.RefreshToken, &exp, &c, &u); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	if exp > 0 {
		a.ExpiresAt = fromMS(exp)
	}
	a.CreatedAt, a.UpdatedAt = fromMS(c), fromMS(u)
	if err := s.openCols("git_accounts", a.ID, field{"token", &a.Token}, field{"refresh_token", &a.RefreshToken}); err != nil {
		return nil, err
	}
	return &a, nil
}

func expMS(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return ms(t)
}

// PutGitAccount connects a user to a host, replacing any earlier
// connection to it.
func (s *Store) PutGitAccount(ctx context.Context, a *GitAccount) error {
	if _, err := s.exec(ctx, `DELETE FROM git_accounts WHERE user_id=? AND host=?`, a.UserID, a.Host); err != nil {
		return err
	}
	a.ID = NewID()
	a.CreatedAt = time.Now().UTC()
	a.UpdatedAt = a.CreatedAt
	_, err := s.exec(ctx, `INSERT INTO git_accounts (`+gitAccountCols+`) VALUES (?,?,?,?,?,?,?,?,?,?)`,
		a.ID, a.UserID, a.Host, a.Kind, a.Login,
		s.sealCol("git_accounts", "token", a.ID, a.Token), s.sealCol("git_accounts", "refresh_token", a.ID, a.RefreshToken),
		expMS(a.ExpiresAt), ms(a.CreatedAt), ms(a.UpdatedAt))
	if isUniqueViolation(err) {
		return ErrConflict // connected concurrently
	}
	return err
}

// GetGitAccount returns a user's connection to host.
func (s *Store) GetGitAccount(ctx context.Context, userID, host string) (*GitAccount, error) {
	return s.scanGitAccount(s.queryRow(ctx, `SELECT `+gitAccountCols+` FROM git_accounts WHERE user_id=? AND host=?`, userID, host))
}

// ListGitAccounts returns a user's connections.
func (s *Store) ListGitAccounts(ctx context.Context, userID string) ([]*GitAccount, error) {
	rows, err := s.query(ctx, `SELECT `+gitAccountCols+` FROM git_accounts WHERE user_id=? ORDER BY host`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*GitAccount{}
	for rows.Next() {
		a, err := s.scanGitAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// DeleteGitAccount disconnects a user from host.
func (s *Store) DeleteGitAccount(ctx context.Context, userID, host string) error {
	return affected(s.exec(ctx, `DELETE FROM git_accounts WHERE user_id=? AND host=?`, userID, host))
}

// UpdateGitTokens stores refreshed tokens, only if the account is still
// the one read (same id and updated_at): of two replicas refreshing at
// once, one wins and the other re-reads. It reports whether it wrote.
func (s *Store) UpdateGitTokens(ctx context.Context, a *GitAccount, token, refresh string, expires time.Time) (bool, error) {
	now := time.Now().UTC()
	res, err := s.exec(ctx, `UPDATE git_accounts SET token=?, refresh_token=?, expires_at=?, updated_at=? WHERE id=? AND updated_at=?`,
		s.sealCol("git_accounts", "token", a.ID, token), s.sealCol("git_accounts", "refresh_token", a.ID, refresh),
		expMS(expires), ms(now), a.ID, ms(a.UpdatedAt))
	if err := affected(res, err); errors.Is(err, ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	a.Token, a.RefreshToken, a.ExpiresAt, a.UpdatedAt = token, refresh, expires, now
	return true, nil
}

// PutGitOAuthState records a pending connect sign-in. stateHash is the
// SHA-256 of the state sent to the host; it expires after ttl.
func (s *Store) PutGitOAuthState(ctx context.Context, stateHash, userID, host, verifier string, ttl time.Duration) error {
	now := time.Now()
	if _, err := s.exec(ctx, `DELETE FROM git_oauth_states WHERE expires_at<?`, ms(now)); err != nil {
		return err
	}
	_, err := s.exec(ctx, `INSERT INTO git_oauth_states (state, user_id, host, verifier, expires_at) VALUES (?,?,?,?,?)`,
		stateHash, userID, host, verifier, ms(now.Add(ttl)))
	return err
}

// TakeGitOAuthState returns and removes a pending sign-in: each state
// works once. ErrNotFound if unknown or expired.
func (s *Store) TakeGitOAuthState(ctx context.Context, stateHash string) (userID, host, verifier string, err error) {
	var exp int64
	err = s.queryRow(ctx, `SELECT user_id, host, verifier, expires_at FROM git_oauth_states WHERE state=?`, stateHash).Scan(&userID, &host, &verifier, &exp)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", "", ErrNotFound
	}
	if err != nil {
		return "", "", "", err
	}
	// Only the request that deletes the row may use it.
	if err := affected(s.exec(ctx, `DELETE FROM git_oauth_states WHERE state=?`, stateHash)); err != nil {
		return "", "", "", err
	}
	if time.Now().After(fromMS(exp)) {
		return "", "", "", ErrNotFound
	}
	return userID, host, verifier, nil
}

// SessionRepo is the repository a Code session works on.
type SessionRepo struct {
	SessionID  string `json:"-"`
	Host       string `json:"host"`
	Repo       string `json:"repo"`        // owner/name (GitLab: group/…/name)
	BaseBranch string `json:"base_branch"` // cloned from, and the pull request's target
	// Branch is the branch the agent pushes to, fixed by its first push.
	Branch string `json:"branch,omitempty"`
	State  string `json:"state"`
	Error  string `json:"error,omitempty"`
	// Head is the commit cloned (then fetched); Pushed the last commit
	// pushed to Branch.
	Head      string    `json:"head,omitempty"`
	Pushed    string    `json:"pushed,omitempty"`
	PRURL     string    `json:"pr_url,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

const sessionRepoCols = `session_id, host, repo, base_branch, branch, state, error, head, pushed, pr_url, created_at, updated_at`

// PutSessionRepo records the repository of a new session.
func (s *Store) PutSessionRepo(ctx context.Context, r *SessionRepo) error {
	r.CreatedAt = time.Now().UTC()
	r.UpdatedAt = r.CreatedAt
	if r.State == "" {
		r.State = RepoPending
	}
	_, err := s.exec(ctx, `INSERT INTO session_repos (`+sessionRepoCols+`) VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.SessionID, r.Host, r.Repo, r.BaseBranch, r.Branch, r.State, r.Error, r.Head, r.Pushed, r.PRURL, ms(r.CreatedAt), ms(r.UpdatedAt))
	if isUniqueViolation(err) {
		return ErrConflict
	}
	return err
}

// GetSessionRepo returns a session's repository; ErrNotFound if it has none.
func (s *Store) GetSessionRepo(ctx context.Context, sessionID string) (*SessionRepo, error) {
	var r SessionRepo
	var c, u int64
	err := s.queryRow(ctx, `SELECT `+sessionRepoCols+` FROM session_repos WHERE session_id=?`, sessionID).
		Scan(&r.SessionID, &r.Host, &r.Repo, &r.BaseBranch, &r.Branch, &r.State, &r.Error, &r.Head, &r.Pushed, &r.PRURL, &c, &u)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	r.CreatedAt, r.UpdatedAt = fromMS(c), fromMS(u)
	return &r, nil
}

// UpdateSessionRepo saves a session repository's branch, state, commits
// and pull request.
func (s *Store) UpdateSessionRepo(ctx context.Context, r *SessionRepo) error {
	r.UpdatedAt = time.Now().UTC()
	return affected(s.exec(ctx, `UPDATE session_repos SET base_branch=?, branch=?, state=?, error=?, head=?, pushed=?, pr_url=?, updated_at=? WHERE session_id=?`,
		r.BaseBranch, r.Branch, r.State, r.Error, r.Head, r.Pushed, r.PRURL, ms(r.UpdatedAt), r.SessionID))
}
