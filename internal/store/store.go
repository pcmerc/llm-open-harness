// Package store persists users, credentials, agent sessions, messages,
// events, approvals, usage and audit records in SQLite, Postgres or MySQL.
//
// Portability choices: string IDs, unix-millisecond integer timestamps, JSON
// stored as text, and queries written with '?' placeholders that are rebound
// for Postgres. All queries are parameterized; no SQL is built from input.
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	_ "github.com/go-sql-driver/mysql"
	_ "github.com/jackc/pgx/v5/stdlib"
	_ "modernc.org/sqlite"

	"github.com/pcmerc/llm-open-harness/internal/seal"
)

var ErrNotFound = errors.New("not found")
var ErrConflict = errors.New("conflict")

// ErrLimit means a per-session limit (shares, queued messages) is reached.
var ErrLimit = errors.New("limit reached")

type Store struct {
	db      *sql.DB
	dialect string
	// Keys, when set, encrypts user-written data at rest: message content,
	// events, approvals, queued messages, compaction summaries, session
	// titles and settings, projects, library items, schedules and audit
	// details. Set it right after Open, before the store is used.
	Keys *seal.Keyring
	// Mail, when set, queues notification emails for events such as
	// pending approvals. Set it right after Open.
	Mail *MailPolicy
	// AuditKey keys the audit log's HMAC chain (derived from the token
	// pepper). Set it right after Open.
	AuditKey []byte
	// AuditHook, when set, is called after each audit entry is written
	// (it wakes the audit streams).
	AuditHook func()
	// restoreVersion is the backup's schema version while a restore
	// imports rows (OpenForRestore); 0 otherwise.
	restoreVersion int
}

// Additional authenticated data binding each sealed value to its row.
func aadMessage(sid string, seq int64) string {
	return "messages|" + sid + "|" + strconv.FormatInt(seq, 10)
}
func aadEvent(sid string, seq int64) string {
	return "events|" + sid + "|" + strconv.FormatInt(seq, 10)
}
func aadApproval(col, id string) string { return aadCol("approvals", col, id) }
func aadQueued(id string) string        { return "queued_messages|" + id }
func aadSummary(sid string) string      { return aadCol("sessions", "summary", sid) }

// aadCol binds a sealed value to its table, column and row id.
func aadCol(table, col, id string) string { return table + "|" + col + "|" + id }

// sealCol seals v for table.col of row id (v unchanged without a key).
func (s *Store) sealCol(table, col, id, v string) string {
	return s.Keys.SealString(aadCol(table, col, id), v)
}

// field is one column value scanned from a row, opened in place.
type field struct {
	col string
	p   *string
}

// openCols opens the sealed columns of one row of table in place. A value
// that can't be opened is an error: data is never shown half-decrypted.
func (s *Store) openCols(table, id string, fs ...field) error {
	for _, f := range fs {
		v, err := s.Keys.OpenString(aadCol(table, f.col, id), *f.p)
		if err != nil {
			return fmt.Errorf("%s %s %s: %w", table, f.col, id, err)
		}
		*f.p = v
	}
	return nil
}

// Open connects and runs migrations.
func Open(ctx context.Context, driver, dsn string) (*Store, error) {
	drv := map[string]string{"sqlite": "sqlite", "postgres": "pgx", "mysql": "mysql"}[driver]
	if drv == "" {
		return nil, fmt.Errorf("store: unsupported driver %q", driver)
	}
	if driver == "sqlite" {
		dsn = sqliteDSN(dsn)
	}
	db, err := sql.Open(drv, dsn)
	if err != nil {
		return nil, err
	}
	if driver == "sqlite" {
		// SQLite allows one writer; serialize to avoid SQLITE_BUSY storms.
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(50)
		db.SetMaxIdleConns(10)
		db.SetConnMaxLifetime(30 * time.Minute)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: connect: %w", err)
	}
	s := &Store{db: db, dialect: driver}
	if err := s.migrate(ctx); err != nil {
		db.Close()
		return nil, err
	}
	return s, nil
}

func sqliteDSN(dsn string) string {
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	return dsn + sep + "_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=busy_timeout(5000)"
}

func (s *Store) Close() error { return s.db.Close() }

// Ping is used by readiness probes.
func (s *Store) Ping(ctx context.Context) error { return s.db.PingContext(ctx) }

// rebind converts '?' placeholders to '$n' for Postgres.
func (s *Store) rebind(q string) string {
	if s.dialect != "postgres" {
		return q
	}
	var b strings.Builder
	n := 0
	for i := 0; i < len(q); i++ {
		if q[i] == '?' {
			n++
			b.WriteString("$" + strconv.Itoa(n))
		} else {
			b.WriteByte(q[i])
		}
	}
	return b.String()
}

func (s *Store) exec(ctx context.Context, q string, args ...any) (sql.Result, error) {
	return s.db.ExecContext(ctx, s.rebind(q), args...)
}

func (s *Store) query(ctx context.Context, q string, args ...any) (*sql.Rows, error) {
	return s.db.QueryContext(ctx, s.rebind(q), args...)
}

func (s *Store) queryRow(ctx context.Context, q string, args ...any) *sql.Row {
	return s.db.QueryRowContext(ctx, s.rebind(q), args...)
}

// NewID returns a 128-bit random hex identifier.
func NewID() string {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

func now() int64 { return time.Now().UnixMilli() }

func ms(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}

func fromMS(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.UnixMilli(v).UTC()
}

func notFound(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	m := strings.ToLower(err.Error())
	return strings.Contains(m, "unique") || strings.Contains(m, "duplicate")
}
