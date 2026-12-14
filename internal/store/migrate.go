package store

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// Column type macros per dialect. MySQL cannot index unbounded TEXT.
var typeMap = map[string]map[string]string{
	"sqlite":   {"ID": "TEXT", "STR": "TEXT", "TEXT": "TEXT", "BIG": "INTEGER"},
	"postgres": {"ID": "VARCHAR(64)", "STR": "VARCHAR(320)", "TEXT": "TEXT", "BIG": "BIGINT"},
	"mysql":    {"ID": "VARCHAR(64)", "STR": "VARCHAR(320)", "TEXT": "LONGTEXT", "BIG": "BIGINT"},
}

// migrations are append-only. Never edit a shipped migration.
var migrations = []string{
	// 1: core schema
	`CREATE TABLE users (
		id {{ID}} PRIMARY KEY,
		email {{STR}} NOT NULL,
		name {{STR}} NOT NULL DEFAULT '',
		role {{STR}} NOT NULL,
		disabled {{BIG}} NOT NULL DEFAULT 0,
		oidc_issuer {{STR}} NOT NULL DEFAULT '',
		oidc_subject {{STR}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		last_login_at {{BIG}} NOT NULL DEFAULT 0
	);
	CREATE UNIQUE INDEX users_email ON users(email);
	CREATE TABLE tokens (
		hash {{ID}} PRIMARY KEY,
		id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind {{STR}} NOT NULL,
		name {{STR}} NOT NULL DEFAULT '',
		prefix {{STR}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		expires_at {{BIG}} NOT NULL DEFAULT 0,
		last_used_at {{BIG}} NOT NULL DEFAULT 0
	);
	CREATE UNIQUE INDEX tokens_id ON tokens(id);
	CREATE INDEX tokens_user ON tokens(user_id);
	CREATE TABLE oidc_states (
		state {{ID}} PRIMARY KEY,
		provider {{STR}} NOT NULL,
		nonce {{STR}} NOT NULL,
		verifier {{STR}} NOT NULL,
		cli_port {{BIG}} NOT NULL DEFAULT 0,
		expires_at {{BIG}} NOT NULL
	);
	CREATE TABLE sessions (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		title {{STR}} NOT NULL DEFAULT '',
		model {{STR}} NOT NULL,
		status {{STR}} NOT NULL,
		config {{TEXT}} NOT NULL,
		tokens_in {{BIG}} NOT NULL DEFAULT 0,
		tokens_out {{BIG}} NOT NULL DEFAULT 0,
		lease_owner {{STR}} NOT NULL DEFAULT '',
		lease_expires {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX sessions_user ON sessions(user_id, updated_at);
	CREATE TABLE messages (
		session_id {{ID}} NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		seq {{BIG}} NOT NULL,
		role {{STR}} NOT NULL,
		content {{TEXT}} NOT NULL,
		compacted {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (session_id, seq)
	);
	CREATE TABLE events (
		session_id {{ID}} NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		seq {{BIG}} NOT NULL,
		type {{STR}} NOT NULL,
		data {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (session_id, seq)
	);
	CREATE TABLE approvals (
		id {{ID}} PRIMARY KEY,
		session_id {{ID}} NOT NULL REFERENCES sessions(id) ON DELETE CASCADE,
		tool_name {{STR}} NOT NULL,
		tool_input {{TEXT}} NOT NULL,
		subject {{TEXT}} NOT NULL,
		status {{STR}} NOT NULL,
		decided_by {{ID}} NOT NULL DEFAULT '',
		reason {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		decided_at {{BIG}} NOT NULL DEFAULT 0
	);
	CREATE INDEX approvals_session ON approvals(session_id, status);
	CREATE TABLE usage_daily (
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		day {{STR}} NOT NULL,
		tokens {{BIG}} NOT NULL DEFAULT 0,
		PRIMARY KEY (user_id, day)
	);
	CREATE TABLE audit_log (
		id {{ID}} PRIMARY KEY,
		actor_id {{ID}} NOT NULL,
		action {{STR}} NOT NULL,
		target {{STR}} NOT NULL,
		detail {{TEXT}} NOT NULL,
		ip {{STR}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX audit_time ON audit_log(created_at);`,
	// 2: rolling conversation summary produced by context compaction
	`ALTER TABLE sessions ADD COLUMN summary {{TEXT}}`,
	// 3: shared rate limiting (database backend)
	`CREATE TABLE rate_windows (
		rkey {{STR}} NOT NULL,
		win {{BIG}} NOT NULL,
		hits {{BIG}} NOT NULL,
		PRIMARY KEY (rkey, win)
	);
	CREATE TABLE rate_slots (
		id {{ID}} PRIMARY KEY,
		rkey {{STR}} NOT NULL,
		expires_at {{BIG}} NOT NULL
	);
	CREATE INDEX rate_slots_key ON rate_slots(rkey, expires_at);`,
	// 4: tokens are now stored as HMAC-SHA256(pepper, token). Old SHA-256
	// hashes can never match, so remove them; users sign in again and
	// re-create API keys.
	`DELETE FROM tokens`,
	// 5: projects, library, schedules, per-user UI preferences
	`ALTER TABLE sessions ADD COLUMN project_id {{ID}} NOT NULL DEFAULT '';
	CREATE INDEX sessions_project ON sessions(project_id);
	CREATE TABLE projects (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name {{STR}} NOT NULL,
		description {{TEXT}} NOT NULL,
		instructions {{TEXT}} NOT NULL,
		memory {{TEXT}} NOT NULL,
		default_model {{STR}} NOT NULL DEFAULT '',
		config {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX projects_user ON projects(user_id, updated_at);
	CREATE TABLE library_items (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		kind {{STR}} NOT NULL,
		name {{STR}} NOT NULL,
		description {{TEXT}} NOT NULL,
		content {{TEXT}} NOT NULL,
		size {{BIG}} NOT NULL DEFAULT 0,
		sha256 {{STR}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX library_user ON library_items(user_id, kind, updated_at);
	CREATE TABLE schedules (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name {{STR}} NOT NULL,
		cron {{STR}} NOT NULL,
		timezone {{STR}} NOT NULL,
		prompt {{TEXT}} NOT NULL,
		model {{STR}} NOT NULL DEFAULT '',
		project_id {{ID}} NOT NULL DEFAULT '',
		session_id {{ID}} NOT NULL DEFAULT '',
		on_approval {{STR}} NOT NULL,
		enabled {{BIG}} NOT NULL DEFAULT 1,
		next_run_at {{BIG}} NOT NULL DEFAULT 0,
		last_run_at {{BIG}} NOT NULL DEFAULT 0,
		last_status {{STR}} NOT NULL DEFAULT '',
		last_session_id {{ID}} NOT NULL DEFAULT '',
		last_error {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX schedules_user ON schedules(user_id);
	CREATE INDEX schedules_due ON schedules(enabled, next_run_at);
	CREATE TABLE user_prefs (
		user_id {{ID}} PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
		prefs {{TEXT}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	)`,
	// 6: read-only session sharing and queued follow-up messages
	`CREATE TABLE session_shares (
		session_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		created_by {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (session_id, user_id)
	);
	CREATE INDEX session_shares_user ON session_shares(user_id, created_at);
	CREATE TABLE queued_messages (
		id {{ID}} PRIMARY KEY,
		session_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		body {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX queued_session ON queued_messages(session_id, created_at)`,
	// 7: titles and names grow when encrypted at rest (VARCHAR(320) is too
	// small for a sealed 200-character title).
	`{{WIDEN sessions title}};
	{{WIDEN projects name}};
	{{WIDEN library_items name}};
	{{WIDEN schedules name}}`,
	// 8: email notifications. The outbox holds only who and what kind; the
	// address and text are worked out when the email is sent.
	`CREATE TABLE mail_outbox (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		kind {{STR}} NOT NULL,
		ref {{ID}} NOT NULL,
		status {{STR}} NOT NULL,
		attempts {{BIG}} NOT NULL DEFAULT 0,
		next_attempt_at {{BIG}} NOT NULL,
		lease_until {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX mail_outbox_due ON mail_outbox(status, next_attempt_at);
	CREATE INDEX mail_outbox_user ON mail_outbox(user_id, created_at);
	CREATE TABLE mail_optouts (
		user_id {{ID}} NOT NULL,
		kind {{STR}} NOT NULL,
		PRIMARY KEY (user_id, kind)
	)`,
}

// widen turns {{WIDEN table column}} into the dialect's statement that makes
// a NOT NULL string column unbounded text. SQLite text has no length.
var widenRe = regexp.MustCompile(`\{\{WIDEN ([a-z_]+) ([a-z_]+)\}\}`)

func widen(dialect, ddl string) string {
	return widenRe.ReplaceAllStringFunc(ddl, func(m string) string {
		p := widenRe.FindStringSubmatch(m)
		switch dialect {
		case "postgres":
			return "ALTER TABLE " + p[1] + " ALTER COLUMN " + p[2] + " TYPE TEXT"
		case "mysql":
			return "ALTER TABLE " + p[1] + " MODIFY " + p[2] + " TEXT NOT NULL"
		}
		return ""
	})
}

func (s *Store) migrate(ctx context.Context) error {
	if _, err := s.exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version `+typeMap[s.dialect]["BIG"]+` PRIMARY KEY)`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	var cur int
	if err := s.queryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&cur); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	for i := cur; i < len(migrations); i++ {
		ddl := widen(s.dialect, migrations[i])
		for k, v := range typeMap[s.dialect] {
			ddl = strings.ReplaceAll(ddl, "{{"+k+"}}", v)
		}
		tx, err := s.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for _, stmt := range strings.Split(ddl, ";") {
			if strings.TrimSpace(stmt) == "" {
				continue
			}
			if _, err := tx.ExecContext(ctx, stmt); err != nil {
				tx.Rollback()
				return fmt.Errorf("migrate %d: %w", i+1, err)
			}
		}
		if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO schema_migrations(version) VALUES (?)`), i+1); err != nil {
			tx.Rollback()
			return fmt.Errorf("migrate %d: %w", i+1, err)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}
