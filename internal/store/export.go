package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Backups copy the database table by table, as rows of plain values, so
// a backup taken on one database (say SQLite) can be restored into
// another (say PostgreSQL). Sealed columns stay sealed: a restore needs
// the same encryption keys.

// skipTables are not backed up: leases, rate-limit windows and login
// states only matter while the server that wrote them runs.
var skipTables = map[string]bool{
	"schema_migrations": true, "job_leases": true, "named_leases": true,
	"rate_windows": true, "rate_slots": true, "oidc_states": true, "git_oauth_states": true,
}

var createTable = regexp.MustCompile(`CREATE TABLE (?:IF NOT EXISTS )?(\w+)`)
var dropTable = regexp.MustCompile(`DROP TABLE (?:IF EXISTS )?(\w+)`)

// SchemaVersion is the newest schema this build knows.
func SchemaVersion() int { return len(migrations) }

// BackupTables lists the tables a backup holds at schema version v, in
// the order they were created, which is an order foreign keys allow.
func BackupTables(v int) []string {
	var out []string
	for _, m := range migrations[:min(v, len(migrations))] {
		for _, x := range createTable.FindAllStringSubmatch(m, -1) {
			if !skipTables[x[1]] && !slices.Contains(out, x[1]) {
				out = append(out, x[1])
			}
		}
		for _, x := range dropTable.FindAllStringSubmatch(m, -1) {
			out = slices.DeleteFunc(out, func(t string) bool { return t == x[1] })
		}
	}
	return out
}

// Dialect is the database driver: sqlite, postgres or mysql.
func (s *Store) Dialect() string { return s.dialect }

// AppliedVersion is the schema version of the open database.
func (s *Store) AppliedVersion(ctx context.Context) (int, error) {
	var v int
	err := s.queryRow(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&v)
	return v, err
}

// Snapshot is a consistent, read-only view of the database for a backup.
type Snapshot struct {
	Version int
	q       interface {
		QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
	}
	close func()
}

// Snapshot starts a consistent read of the whole database. SQLite is
// copied first (VACUUM INTO a private temporary file), so the server's
// single connection is held only for the copy; PostgreSQL and MySQL read
// in one repeatable-read transaction.
func (s *Store) Snapshot(ctx context.Context) (*Snapshot, error) {
	v, err := s.AppliedVersion(ctx)
	if err != nil {
		return nil, err
	}
	if s.dialect != "sqlite" {
		tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
		if err != nil {
			return nil, err
		}
		return &Snapshot{Version: v, q: tx, close: func() { tx.Rollback() }}, nil
	}
	dir, err := os.MkdirTemp("", "harness-snapshot-")
	if err != nil {
		return nil, err
	}
	path := filepath.Join(dir, "snapshot.db")
	if _, err := s.db.ExecContext(ctx, `VACUUM INTO ?`, path); err != nil {
		os.RemoveAll(dir)
		return nil, fmt.Errorf("snapshot: %w", err)
	}
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro")
	if err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	db.SetMaxOpenConns(1)
	return &Snapshot{Version: v, q: db, close: func() { db.Close(); os.RemoveAll(dir) }}, nil
}

// Close ends the read and removes any temporary copy.
func (sn *Snapshot) Close() { sn.close() }

// Rows calls fn with the columns of table, then once per row with its
// values: int64, string or nil.
func (sn *Snapshot) Rows(ctx context.Context, table string, cols func([]string) error, fn func([]any) error) error {
	if !slices.Contains(BackupTables(sn.Version), table) {
		return fmt.Errorf("snapshot: unknown table %q", table)
	}
	rows, err := sn.q.QueryContext(ctx, `SELECT * FROM `+table)
	if err != nil {
		return err
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return err
	}
	names := make([]string, len(types))
	isInt := make([]bool, len(types))
	for i, t := range types {
		names[i] = strings.ToLower(t.Name())
		isInt[i] = strings.Contains(strings.ToUpper(t.DatabaseTypeName()), "INT")
	}
	if err := cols(names); err != nil {
		return err
	}
	dest := make([]any, len(types))
	for i := range dest {
		if isInt[i] {
			dest[i] = new(sql.NullInt64)
		} else {
			dest[i] = new(sql.NullString)
		}
	}
	vals := make([]any, len(types))
	for rows.Next() {
		if err := rows.Scan(dest...); err != nil {
			return err
		}
		for i, d := range dest {
			switch d := d.(type) {
			case *sql.NullInt64:
				vals[i] = nil
				if d.Valid {
					vals[i] = d.Int64
				}
			case *sql.NullString:
				vals[i] = nil
				if d.Valid {
					vals[i] = d.String
				}
			}
		}
		if err := fn(vals); err != nil {
			return err
		}
	}
	return rows.Err()
}

// ErrNotEmpty means a restore was pointed at a database already in use.
var ErrNotEmpty = errors.New("the database isn't empty: restore only into a new, empty database")

// OpenForRestore connects to a new, empty database and creates the
// schema up to version (the backup's), so rows import as they were
// written. FinishRestore applies the newer migrations afterwards, which
// also upgrades the restored data.
func OpenForRestore(ctx context.Context, driver, dsn string, version int) (*Store, error) {
	if version < 1 || version > len(migrations) {
		return nil, fmt.Errorf("the backup's schema version %d is newer than this server (%d): restore it with the same or a newer release", version, len(migrations))
	}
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
		db.SetMaxOpenConns(1)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: connect: %w", err)
	}
	s := &Store{db: db, dialect: driver}
	var n int
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM schema_migrations`).Scan(&n); err == nil && n > 0 {
		db.Close()
		return nil, ErrNotEmpty
	}
	if err := s.migrateTo(ctx, version); err != nil {
		db.Close()
		return nil, err
	}
	// Migrations may seed rows (the audit chain's head); the backup's
	// rows replace them.
	for _, t := range BackupTables(version) {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM `+t); err != nil {
			db.Close()
			return nil, err
		}
	}
	s.restoreVersion = version
	return s, nil
}

// ImportRows inserts rows of table during a restore. Table and column
// names are checked against the schema, so a backup can't inject SQL.
func (s *Store) ImportRows(ctx context.Context, table string, cols []string, rows [][]any) error {
	if s.restoreVersion == 0 {
		return errors.New("store: import outside a restore")
	}
	if !slices.Contains(BackupTables(s.restoreVersion), table) {
		return fmt.Errorf("the backup holds an unknown table %q", table)
	}
	have, err := s.columns(ctx, table)
	if err != nil {
		return err
	}
	for _, c := range cols {
		if !slices.Contains(have, c) {
			return fmt.Errorf("the backup holds an unknown column %s.%q", table, c)
		}
	}
	if len(cols) == 0 || len(rows) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	one := "(" + strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",") + ")"
	per := max(1, min(200, 30000/len(cols)))
	for len(rows) > 0 {
		batch := rows[:min(per, len(rows))]
		rows = rows[len(batch):]
		args := make([]any, 0, len(batch)*len(cols))
		for _, r := range batch {
			if len(r) != len(cols) {
				return fmt.Errorf("the backup holds a malformed row in %s", table)
			}
			for _, v := range r {
				switch x := v.(type) {
				case json.Number:
					n, err := x.Int64()
					if err != nil {
						return fmt.Errorf("the backup holds a malformed number in %s", table)
					}
					v = n
				case string, int64, nil:
				default:
					return fmt.Errorf("the backup holds a malformed value in %s", table)
				}
				args = append(args, v)
			}
		}
		q := `INSERT INTO ` + table + ` (` + strings.Join(cols, ",") + `) VALUES ` + strings.TrimSuffix(strings.Repeat(one+",", len(batch)), ",")
		if _, err := tx.ExecContext(ctx, s.rebind(q), args...); err != nil {
			return fmt.Errorf("restore %s: %w", table, err)
		}
	}
	return tx.Commit()
}

func (s *Store) columns(ctx context.Context, table string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT * FROM `+table+` WHERE 1=0`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cs, err := rows.Columns()
	for i := range cs {
		cs[i] = strings.ToLower(cs[i])
	}
	return cs, err
}

// FinishRestore applies the migrations newer than the backup.
func (s *Store) FinishRestore(ctx context.Context) error {
	s.restoreVersion = 0
	return s.migrate(ctx)
}

// BackupRun is one backup attempt, as the admin page lists it.
type BackupRun struct {
	ID         string    `json:"id"`
	Name       string    `json:"name"`
	Target     string    `json:"target"`
	Status     string    `json:"status"` // running, ok, failed or interrupted
	StartedBy  string    `json:"started_by,omitempty"`
	Bytes      int64     `json:"bytes"`
	Error      string    `json:"error,omitempty"`
	StartedAt  time.Time `json:"started_at"`
	FinishedAt time.Time `json:"finished_at,omitzero"`
}

// StartBackupRun records a backup that is starting. Called while holding
// the backup job lease, so any other run still marked running was cut
// short (its replica stopped) and is marked interrupted.
func (s *Store) StartBackupRun(ctx context.Context, name, target, startedBy string) (*BackupRun, error) {
	if _, err := s.exec(ctx, `UPDATE backups SET status='interrupted', finished_at=? WHERE status='running'`, now()); err != nil {
		return nil, err
	}
	r := &BackupRun{ID: NewID(), Name: name, Target: target, Status: "running", StartedBy: startedBy, StartedAt: fromMS(now())}
	_, err := s.exec(ctx, `INSERT INTO backups (id, name, target, status, started_by, started_at) VALUES (?,?,?,?,?,?)`,
		r.ID, name, target, r.Status, startedBy, r.StartedAt.UnixMilli())
	return r, err
}

// FinishBackupRun records how a backup ended.
func (s *Store) FinishBackupRun(ctx context.Context, id, status string, bytes int64, msg string) error {
	if len(msg) > 300 {
		msg = msg[:300]
	}
	_, err := s.exec(ctx, `UPDATE backups SET status=?, bytes=?, error=?, finished_at=? WHERE id=?`, status, bytes, msg, now(), id)
	return err
}

// BackupRuns lists the newest backup attempts.
func (s *Store) BackupRuns(ctx context.Context, limit int) ([]BackupRun, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	rows, err := s.query(ctx, `SELECT id, name, target, status, started_by, bytes, error, started_at, finished_at FROM backups
		ORDER BY started_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []BackupRun{}
	for rows.Next() {
		var r BackupRun
		var st, fin int64
		if err := rows.Scan(&r.ID, &r.Name, &r.Target, &r.Status, &r.StartedBy, &r.Bytes, &r.Error, &st, &fin); err != nil {
			return nil, err
		}
		r.StartedAt, r.FinishedAt = fromMS(st), fromMS(fin)
		out = append(out, r)
	}
	return out, rows.Err()
}

// LastBackupStart is when the newest backup attempt started (zero if
// none), so a scheduled slot isn't run twice by two replicas.
func (s *Store) LastBackupStart(ctx context.Context) (time.Time, error) {
	var at int64
	err := s.queryRow(ctx, `SELECT COALESCE(MAX(started_at), 0) FROM backups`).Scan(&at)
	return fromMS(at), err
}
