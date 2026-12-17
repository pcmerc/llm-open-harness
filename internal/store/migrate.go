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
	// 9: Chat. Separate from coding sessions: chats hold a tree of messages
	// (edits and regenerations are siblings), attachments, chat projects
	// with knowledge files, and per-user memories.
	`CREATE TABLE chat_projects (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name {{TEXT}} NOT NULL,
		description {{TEXT}} NOT NULL,
		instructions {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_projects_user ON chat_projects(user_id, updated_at);
	CREATE TABLE chat_project_files (
		id {{ID}} PRIMARY KEY,
		project_id {{ID}} NOT NULL REFERENCES chat_projects(id) ON DELETE CASCADE,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name {{TEXT}} NOT NULL,
		content {{TEXT}} NOT NULL,
		size {{BIG}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_project_files_project ON chat_project_files(project_id, created_at);
	CREATE TABLE chats (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		project_id {{ID}} NOT NULL DEFAULT '',
		title {{TEXT}} NOT NULL,
		model {{STR}} NOT NULL DEFAULT '',
		current_leaf {{ID}} NOT NULL DEFAULT '',
		run_until {{BIG}} NOT NULL DEFAULT 0,
		stop_requested {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX chats_user ON chats(user_id, updated_at);
	CREATE INDEX chats_project ON chats(project_id);
	CREATE TABLE chat_messages (
		id {{ID}} PRIMARY KEY,
		chat_id {{ID}} NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
		parent_id {{ID}} NOT NULL DEFAULT '',
		role {{STR}} NOT NULL,
		content {{TEXT}} NOT NULL,
		attachments {{TEXT}} NOT NULL,
		model {{STR}} NOT NULL DEFAULT '',
		status {{STR}} NOT NULL,
		error {{TEXT}} NOT NULL,
		input_tokens {{BIG}} NOT NULL DEFAULT 0,
		output_tokens {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_messages_chat ON chat_messages(chat_id, created_at);
	CREATE TABLE chat_attachments (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		chat_id {{ID}} NOT NULL DEFAULT '',
		message_id {{ID}} NOT NULL DEFAULT '',
		name {{TEXT}} NOT NULL,
		media_type {{STR}} NOT NULL,
		size {{BIG}} NOT NULL,
		data {{TEXT}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_attachments_chat ON chat_attachments(chat_id);
	CREATE INDEX chat_attachments_unbound ON chat_attachments(message_id, created_at);
	CREATE TABLE chat_memories (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		content {{TEXT}} NOT NULL,
		chat_id {{ID}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_memories_user ON chat_memories(user_id, created_at);
	CREATE TABLE chat_settings (
		user_id {{ID}} PRIMARY KEY REFERENCES users(id) ON DELETE CASCADE,
		memory_enabled {{BIG}} NOT NULL DEFAULT 1,
		updated_at {{BIG}} NOT NULL
	)`,
	// 10: Chat attachments keep text read from them (sealed): a document's
	// text, or what a vision model read in a picture or scanned pages, so
	// models that can't take the file itself can still use it.
	`ALTER TABLE chat_attachments ADD COLUMN extracted {{TEXT}};
	ALTER TABLE chat_attachments ADD COLUMN pages {{BIG}} NOT NULL DEFAULT 0;
	ALTER TABLE chat_attachments ADD COLUMN text_source {{STR}} NOT NULL DEFAULT ''`,
	// 11: skills. A skill is a SKILL.md with optional text files, owned by
	// a user and private to them until an administrator shares it. Name,
	// description, files and origin are sealed.
	`CREATE TABLE skills (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		name {{TEXT}} NOT NULL,
		description {{TEXT}} NOT NULL,
		files {{TEXT}} NOT NULL,
		origin {{TEXT}} NOT NULL,
		source {{STR}} NOT NULL,
		size {{BIG}} NOT NULL DEFAULT 0,
		file_count {{BIG}} NOT NULL DEFAULT 0,
		enabled {{BIG}} NOT NULL DEFAULT 1,
		shared {{BIG}} NOT NULL DEFAULT 0,
		shared_by {{ID}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX skills_user ON skills(user_id);
	CREATE INDEX skills_shared ON skills(shared)`,
	// 12: read-only chat sharing. The owner shares a chat with named users;
	// nobody else, administrators included, can read it.
	`CREATE TABLE chat_shares (
		chat_id {{ID}} NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		created_by {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (chat_id, user_id)
	);
	CREATE INDEX chat_shares_user ON chat_shares(user_id, created_at)`,
	// 13: approvals for MCP tool calls in Chat. The answer waits until the
	// chat's owner approves or denies; any replica can record the decision.
	// subject (the tool's arguments) is sealed.
	`CREATE TABLE chat_approvals (
		id {{ID}} PRIMARY KEY,
		chat_id {{ID}} NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
		message_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		tool_use_id {{STR}} NOT NULL,
		tool {{STR}} NOT NULL,
		subject {{TEXT}} NOT NULL,
		status {{STR}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		decided_at {{BIG}} NOT NULL DEFAULT 0
	);
	CREATE INDEX chat_approvals_chat ON chat_approvals(chat_id, status)`,
	// 14: a queued coding-session message remembers whether it was sent
	// with web search on.
	`ALTER TABLE queued_messages ADD COLUMN web_search {{BIG}} NOT NULL DEFAULT 0`,
	// 15: token usage per user, day, model and where it was spent, for the
	// admin usage report. usage_daily still holds the budget totals.
	`CREATE TABLE usage_models (
		user_id {{ID}} NOT NULL REFERENCES users(id) ON DELETE CASCADE,
		day {{ID}} NOT NULL,
		model {{STR}} NOT NULL,
		source {{ID}} NOT NULL,
		requests {{BIG}} NOT NULL DEFAULT 0,
		input_tokens {{BIG}} NOT NULL DEFAULT 0,
		output_tokens {{BIG}} NOT NULL DEFAULT 0,
		cache_read_tokens {{BIG}} NOT NULL DEFAULT 0,
		cache_write_tokens {{BIG}} NOT NULL DEFAULT 0,
		PRIMARY KEY (user_id, day, model, source)
	);
	CREATE INDEX usage_models_day ON usage_models(day)`,
	// 16: offboarding. A user being deleted is disabled at once and purged
	// after delete_after unless an administrator restores them.
	`ALTER TABLE users ADD COLUMN delete_after {{BIG}} NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN delete_requested_by {{ID}} NOT NULL DEFAULT ''`,
	// 17: teams. Administrators make teams by hand or link one to an SSO
	// group, whose members then come from sign-ins (and SCIM). Owners
	// share chats, sessions, chat projects and (administrators) skills
	// read-only with a team: team_shares.kind says which.
	`CREATE TABLE teams (
		id {{ID}} PRIMARY KEY,
		name {{STR}} NOT NULL,
		description {{TEXT}} NOT NULL,
		sso_group {{STR}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE UNIQUE INDEX teams_name ON teams(name);
	CREATE INDEX teams_group ON teams(sso_group);
	CREATE TABLE team_members (
		team_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		source {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (team_id, user_id)
	);
	CREATE INDEX team_members_user ON team_members(user_id);
	CREATE TABLE team_shares (
		kind {{ID}} NOT NULL,
		item_id {{ID}} NOT NULL,
		team_id {{ID}} NOT NULL,
		created_by {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (kind, item_id, team_id)
	);
	CREATE INDEX team_shares_team ON team_shares(team_id, kind)`,
	// 18: SCIM provisioning. users.scim marks accounts the identity
	// provider manages, external_id is its id for them. SCIM groups fill
	// the teams linked to them (teams.sso_group = display name or
	// external id).
	`ALTER TABLE users ADD COLUMN scim {{BIG}} NOT NULL DEFAULT 0;
	ALTER TABLE users ADD COLUMN external_id {{STR}} NOT NULL DEFAULT '';
	CREATE TABLE scim_groups (
		id {{ID}} PRIMARY KEY,
		display_name {{STR}} NOT NULL,
		external_id {{STR}} NOT NULL DEFAULT '',
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX scim_groups_name ON scim_groups(display_name);
	CREATE TABLE scim_group_members (
		group_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		PRIMARY KEY (group_id, user_id)
	);
	CREATE INDEX scim_group_members_user ON scim_group_members(user_id)`,
	// 19: Git repositories in Code sessions. git_accounts holds each
	// user's sealed token per Git host; git_oauth_states the pending
	// "connect" sign-ins (state stored hashed); session_repos the
	// repository a session works on.
	`CREATE TABLE git_accounts (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		host {{ID}} NOT NULL,
		kind {{ID}} NOT NULL,
		login {{STR}} NOT NULL,
		token {{TEXT}} NOT NULL,
		refresh_token {{TEXT}} NOT NULL,
		expires_at {{BIG}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE UNIQUE INDEX git_accounts_user_host ON git_accounts(user_id, host);
	CREATE TABLE git_oauth_states (
		state {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		host {{ID}} NOT NULL,
		verifier {{STR}} NOT NULL,
		expires_at {{BIG}} NOT NULL
	);
	CREATE TABLE session_repos (
		session_id {{ID}} PRIMARY KEY,
		host {{ID}} NOT NULL,
		repo {{STR}} NOT NULL,
		base_branch {{STR}} NOT NULL,
		branch {{STR}} NOT NULL,
		state {{ID}} NOT NULL,
		error {{TEXT}} NOT NULL,
		head {{ID}} NOT NULL,
		pushed {{ID}} NOT NULL,
		pr_url {{STR}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	)`,
	// 20: search by meaning. embeddings holds one row per indexed item
	// (id = kind:item_id), its vectors sealed in data; named_leases lets
	// one replica at a time run a background job such as the indexer.
	`CREATE TABLE embeddings (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		kind {{ID}} NOT NULL,
		item_id {{ID}} NOT NULL,
		model {{ID}} NOT NULL,
		chunks {{BIG}} NOT NULL,
		dims {{BIG}} NOT NULL,
		data {{TEXT}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX embeddings_user ON embeddings(user_id, kind);
	CREATE INDEX embeddings_item ON embeddings(kind, item_id);
	CREATE TABLE named_leases (
		name {{ID}} PRIMARY KEY,
		owner {{ID}} NOT NULL,
		expires_at {{BIG}} NOT NULL
	)`,
	// 21: chat artifacts. Each version is a row; title and content are
	// sealed. message_id ties a version to the branch that made it.
	`CREATE TABLE chat_artifacts (
		id {{ID}} PRIMARY KEY,
		chat_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		kind {{ID}} NOT NULL,
		language {{ID}} NOT NULL,
		title {{TEXT}} NOT NULL,
		versions {{BIG}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_artifacts_chat ON chat_artifacts(chat_id);
	CREATE INDEX chat_artifacts_user ON chat_artifacts(user_id, updated_at);
	CREATE TABLE chat_artifact_versions (
		id {{ID}} PRIMARY KEY,
		artifact_id {{ID}} NOT NULL,
		chat_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		version {{BIG}} NOT NULL,
		message_id {{ID}} NOT NULL,
		source {{ID}} NOT NULL,
		kind {{ID}} NOT NULL,
		language {{ID}} NOT NULL,
		title {{TEXT}} NOT NULL,
		content {{TEXT}} NOT NULL,
		size {{BIG}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE UNIQUE INDEX chat_artifact_versions_n ON chat_artifact_versions(artifact_id, version);
	CREATE INDEX chat_artifact_versions_chat ON chat_artifact_versions(chat_id)`,
	// 22: sensitive-data guard overrides. A team may change the server's
	// actions (guard.*) for its members; policy is a JSON object.
	`CREATE TABLE team_guard (
		team_id {{ID}} PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
		policy {{TEXT}} NOT NULL,
		updated_by {{ID}} NOT NULL DEFAULT '',
		updated_at {{BIG}} NOT NULL
	)`,
	// 23: team budgets. A team's members share a monthly spending limit,
	// in millionths of usage.currency, worked out from models' prices.
	`CREATE TABLE team_budget (
		team_id {{ID}} PRIMARY KEY REFERENCES teams(id) ON DELETE CASCADE,
		monthly_micros {{BIG}} NOT NULL,
		updated_by {{ID}} NOT NULL DEFAULT '',
		updated_at {{BIG}} NOT NULL
	)`,
	// 24: tamper-evident audit log, audit streaming and backups. Each audit
	// entry gets a sequence number and an HMAC chained to the previous
	// entry; audit_head holds the newest link and the checkpoint retention
	// leaves when it deletes old entries. audit_cursors records how far
	// each configured stream has delivered; job_leases lets one replica at
	// a time run a job; backups records backup runs.
	`ALTER TABLE audit_log ADD COLUMN seq {{BIG}} NOT NULL DEFAULT 0;
	ALTER TABLE audit_log ADD COLUMN chain {{ID}} NOT NULL DEFAULT '';
	CREATE INDEX audit_seq ON audit_log(seq);
	CREATE TABLE audit_head (
		id {{BIG}} PRIMARY KEY,
		seq {{BIG}} NOT NULL,
		chain {{ID}} NOT NULL,
		base_seq {{BIG}} NOT NULL,
		base_chain {{ID}} NOT NULL
	);
	INSERT INTO audit_head (id, seq, chain, base_seq, base_chain) VALUES (1, 0, '', 0, '');
	CREATE TABLE audit_cursors (
		sink {{STR}} PRIMARY KEY,
		delivered {{BIG}} NOT NULL,
		owner {{ID}} NOT NULL DEFAULT '',
		lease_until {{BIG}} NOT NULL DEFAULT 0,
		failures {{BIG}} NOT NULL DEFAULT 0,
		last_error {{STR}} NOT NULL DEFAULT '',
		last_ok_at {{BIG}} NOT NULL DEFAULT 0,
		updated_at {{BIG}} NOT NULL
	);
	CREATE TABLE job_leases (
		name {{STR}} PRIMARY KEY,
		owner {{ID}} NOT NULL,
		until_at {{BIG}} NOT NULL
	);
	CREATE TABLE backups (
		id {{ID}} PRIMARY KEY,
		name {{STR}} NOT NULL,
		target {{STR}} NOT NULL,
		status {{STR}} NOT NULL,
		started_by {{ID}} NOT NULL DEFAULT '',
		bytes {{BIG}} NOT NULL DEFAULT 0,
		error {{STR}} NOT NULL DEFAULT '',
		started_at {{BIG}} NOT NULL,
		finished_at {{BIG}} NOT NULL DEFAULT 0
	);
	CREATE INDEX backups_started ON backups(started_at)`,
	// 25: Chat compaction: summaries of a branch's older messages (sent
	// instead of them) and a per-chat compaction point (per mille).
	`ALTER TABLE chats ADD COLUMN compact_at {{BIG}} NOT NULL DEFAULT 0;
	CREATE TABLE chat_summaries (
		id {{ID}} PRIMARY KEY,
		chat_id {{ID}} NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
		through_id {{ID}} NOT NULL,
		summary {{TEXT}} NOT NULL,
		messages {{BIG}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX chat_summaries_chat ON chat_summaries(chat_id)`,
	// 26: Chat assistants. spec (and draft: changes to an assistant
	// shared with the whole organization, waiting for approval) is sealed
	// JSON; org marks an approved organization-wide assistant; review is
	// '' / pending / rejected. Knowledge files carry a state for drafts
	// (live, added, removed). chats.assistant_id ties a chat to one.
	`CREATE TABLE assistants (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		spec {{TEXT}} NOT NULL,
		draft {{TEXT}} NOT NULL,
		org {{BIG}} NOT NULL DEFAULT 0,
		review {{ID}} NOT NULL DEFAULT '',
		review_note {{TEXT}} NOT NULL,
		reviewed_by {{ID}} NOT NULL DEFAULT '',
		reviewed_at {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		updated_at {{BIG}} NOT NULL
	);
	CREATE INDEX assistants_user ON assistants(user_id, updated_at);
	CREATE INDEX assistants_org ON assistants(org);
	CREATE INDEX assistants_review ON assistants(review);
	CREATE TABLE assistant_files (
		id {{ID}} PRIMARY KEY,
		assistant_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		name {{TEXT}} NOT NULL,
		content {{TEXT}} NOT NULL,
		size {{BIG}} NOT NULL,
		state {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX assistant_files_assistant ON assistant_files(assistant_id, created_at);
	CREATE TABLE assistant_editors (
		assistant_id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		added_by {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL,
		PRIMARY KEY (assistant_id, user_id)
	);
	CREATE INDEX assistant_editors_user ON assistant_editors(user_id);
	ALTER TABLE chats ADD COLUMN assistant_id {{ID}} NOT NULL DEFAULT '';
	CREATE INDEX chats_assistant ON chats(assistant_id)`,
	// 27: Multi-factor authentication. mfa_factors holds authenticator
	// apps and passkeys (name and secret sealed); recovery codes are
	// HMACs; mfa_challenges are sign-ins, re-checks and set-ups waiting
	// for a factor (data sealed); mfa_state counts failed checks.
	// tokens.mfa_at and mfa_method record when and how a login session
	// passed MFA.
	`CREATE TABLE mfa_factors (
		id {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		kind {{ID}} NOT NULL,
		name {{TEXT}} NOT NULL,
		secret {{TEXT}} NOT NULL,
		last_step {{BIG}} NOT NULL DEFAULT 0,
		created_at {{BIG}} NOT NULL,
		last_used_at {{BIG}} NOT NULL DEFAULT 0
	);
	CREATE INDEX mfa_factors_user ON mfa_factors(user_id, created_at);
	CREATE TABLE mfa_recovery_codes (
		hash {{ID}} PRIMARY KEY,
		user_id {{ID}} NOT NULL,
		created_at {{BIG}} NOT NULL
	);
	CREATE INDEX mfa_recovery_codes_user ON mfa_recovery_codes(user_id);
	CREATE TABLE mfa_challenges (
		hash {{ID}} PRIMARY KEY,
		id {{ID}} NOT NULL,
		user_id {{ID}} NOT NULL,
		purpose {{ID}} NOT NULL,
		session_hash {{ID}} NOT NULL DEFAULT '',
		source {{STR}} NOT NULL DEFAULT '',
		cli_port {{BIG}} NOT NULL DEFAULT 0,
		data {{TEXT}} NOT NULL,
		attempts {{BIG}} NOT NULL DEFAULT 0,
		expires_at {{BIG}} NOT NULL
	);
	CREATE UNIQUE INDEX mfa_challenges_id ON mfa_challenges(id);
	CREATE INDEX mfa_challenges_user ON mfa_challenges(user_id);
	CREATE TABLE mfa_state (
		user_id {{ID}} PRIMARY KEY,
		failures {{BIG}} NOT NULL DEFAULT 0,
		locked_until {{BIG}} NOT NULL DEFAULT 0
	);
	ALTER TABLE tokens ADD COLUMN mfa_at {{BIG}} NOT NULL DEFAULT 0;
	ALTER TABLE tokens ADD COLUMN mfa_method {{ID}} NOT NULL DEFAULT ''`,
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

func (s *Store) migrate(ctx context.Context) error { return s.migrateTo(ctx, len(migrations)) }

// migrateTo applies the migrations up to version.
func (s *Store) migrateTo(ctx context.Context, version int) error {
	if _, err := s.exec(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (version `+typeMap[s.dialect]["BIG"]+` PRIMARY KEY)`); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	var cur int
	if err := s.queryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&cur); err != nil {
		return fmt.Errorf("migrate: %w", err)
	}
	for i := cur; i < version; i++ {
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
