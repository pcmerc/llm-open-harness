package store

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// The audit log is tamper-evident: each entry carries a sequence number
// and an HMAC over its fields and the previous entry's HMAC. Someone who
// can write to the database but doesn't hold the key (derived from the
// token pepper) can't edit, insert or delete an entry without breaking
// the chain, which VerifyAudit finds. audit_head holds the newest link;
// retention leaves a checkpoint there (base_seq, base_chain) so the chain
// still verifies after old entries are deleted.
//
// Writes are serialized across replicas by locking the head row in the
// same transaction as the insert.

// auditKey is the chain's HMAC key. The server sets Store.AuditKey from
// the token pepper; the fallback only serves tools and tests that write
// no audit entries that matter.
func (s *Store) auditKey() []byte {
	if len(s.AuditKey) > 0 {
		return s.AuditKey
	}
	return []byte("llm-open-harness unkeyed audit chain")
}

// auditLink is the HMAC of an entry, chained to prev. Each field is
// length-prefixed so no two different entries encode the same way.
func auditLink(key []byte, prev string, seq int64, id, actor, action, target, detail, ip string, at int64) string {
	m := hmac.New(sha256.New, key)
	var n [binary.MaxVarintLen64]byte
	for _, f := range []string{"audit-v1", prev, strconv.FormatInt(seq, 10), id, actor, action, target, detail, ip, strconv.FormatInt(at, 10)} {
		m.Write(n[:binary.PutUvarint(n[:], uint64(len(f)))])
		m.Write([]byte(f))
	}
	return hex.EncodeToString(m.Sum(nil))
}

// lockAuditHead locks the chain head row for the rest of tx and returns it.
func (s *Store) lockAuditHead(ctx context.Context, tx *sql.Tx) (AuditHead, error) {
	// An UPDATE takes the row lock on every database (SELECT ... FOR UPDATE
	// isn't portable to SQLite).
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE audit_head SET seq = seq WHERE id = 1`)); err != nil {
		return AuditHead{}, err
	}
	var h AuditHead
	err := tx.QueryRowContext(ctx, s.rebind(`SELECT seq, chain, base_seq, base_chain FROM audit_head WHERE id = 1`)).
		Scan(&h.Seq, &h.Chain, &h.BaseSeq, &h.BaseChain)
	return h, err
}

// Audit records an action in the audit log.
func (s *Store) Audit(ctx context.Context, actorID, action, target, ip string, detail any) error {
	raw, _ := json.Marshal(detail)
	if detail == nil {
		raw = []byte("{}")
	}
	id := NewID()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	h, err := s.lockAuditHead(ctx, tx)
	if err != nil {
		return fmt.Errorf("audit: %w", err)
	}
	// Timed under the lock, so times follow the sequence on each replica.
	seq, at := h.Seq+1, now()
	link := auditLink(s.auditKey(), h.Chain, seq, id, actorID, action, target, string(raw), ip, at)
	if _, err := tx.ExecContext(ctx, s.rebind(`INSERT INTO audit_log (id, actor_id, action, target, detail, ip, created_at, seq, chain) VALUES (?,?,?,?,?,?,?,?,?)`),
		id, actorID, action, target, s.sealCol("audit_log", "detail", id, string(raw)), ip, at, seq, link); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE audit_head SET seq=?, chain=? WHERE id=1`), seq, link); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if s.AuditHook != nil {
		s.AuditHook()
	}
	return nil
}

// AuditHead is the newest link of the chain and the retention checkpoint.
type AuditHead struct {
	Seq       int64  `json:"seq"`
	Chain     string `json:"-"`
	BaseSeq   int64  `json:"base_seq"`
	BaseChain string `json:"-"`
}

func (s *Store) GetAuditHead(ctx context.Context) (AuditHead, error) {
	var h AuditHead
	err := s.queryRow(ctx, `SELECT seq, chain, base_seq, base_chain FROM audit_head WHERE id = 1`).Scan(&h.Seq, &h.Chain, &h.BaseSeq, &h.BaseChain)
	return h, err
}

// ChainLegacyAudit adds entries written before the chain existed to it, in
// the order they were written, the first time the server starts with a
// chained log. It does nothing once the chain has started. It reports how
// many entries it chained.
func (s *Store) ChainLegacyAudit(ctx context.Context) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	h, err := s.lockAuditHead(ctx, tx)
	if err != nil || h.Seq > 0 || h.BaseSeq > 0 {
		return 0, err
	}
	rows, err := tx.QueryContext(ctx, s.rebind(`SELECT id, actor_id, action, target, detail, ip, created_at FROM audit_log WHERE seq = 0 ORDER BY created_at, id`))
	if err != nil {
		return 0, err
	}
	type legacy struct {
		id, actor, action, target, detail, ip string
		at                                    int64
	}
	var all []legacy
	for rows.Next() {
		var l legacy
		if err := rows.Scan(&l.id, &l.actor, &l.action, &l.target, &l.detail, &l.ip, &l.at); err != nil {
			rows.Close()
			return 0, err
		}
		all = append(all, l)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(all) == 0 {
		return 0, err
	}
	prev := ""
	for i, l := range all {
		if err := s.openCols("audit_log", l.id, field{"detail", &l.detail}); err != nil {
			return 0, fmt.Errorf("audit entry %s: %w", l.id, err)
		}
		seq := int64(i + 1)
		prev = auditLink(s.auditKey(), prev, seq, l.id, l.actor, l.action, l.target, l.detail, l.ip, l.at)
		if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE audit_log SET seq=?, chain=? WHERE id=?`), seq, prev, l.id); err != nil {
			return 0, err
		}
	}
	if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE audit_head SET seq=?, chain=? WHERE id=1`), int64(len(all)), prev); err != nil {
		return 0, err
	}
	return len(all), tx.Commit()
}

// AuditVerification is the result of checking the chain.
type AuditVerification struct {
	OK bool `json:"ok"`
	// Checked entries, from FirstSeq to LastSeq.
	Checked  int64 `json:"checked"`
	FirstSeq int64 `json:"first_seq"`
	LastSeq  int64 `json:"last_seq"`
	// BaseSeq is retention's checkpoint: entries up to it were deleted.
	BaseSeq int64 `json:"base_seq"`
	// Unchained counts entries outside the chain (none in a healthy log).
	Unchained int64 `json:"unchained"`
	// BrokenAt is the first entry that fails, and Problem says how.
	BrokenAt  int64     `json:"broken_at,omitempty"`
	Problem   string    `json:"problem,omitempty"`
	CheckedAt time.Time `json:"checked_at"`
}

// VerifyAudit recomputes the chain from the retention checkpoint to the
// head as it was when the check started, and reports the first entry
// that was changed, inserted or deleted.
func (s *Store) VerifyAudit(ctx context.Context) (*AuditVerification, error) {
	h, err := s.GetAuditHead(ctx)
	if err != nil {
		return nil, err
	}
	v := &AuditVerification{BaseSeq: h.BaseSeq, CheckedAt: time.Now().UTC()}
	if err := s.queryRow(ctx, `SELECT COUNT(*) FROM audit_log WHERE seq = 0`).Scan(&v.Unchained); err != nil {
		return nil, err
	}
	prev, want := h.BaseChain, h.BaseSeq+1
	fail := func(seq int64, problem string) (*AuditVerification, error) {
		v.BrokenAt, v.Problem = seq, problem
		return v, nil
	}
	for want <= h.Seq {
		rows, err := s.query(ctx, `SELECT id, actor_id, action, target, detail, ip, created_at, seq, chain FROM audit_log
			WHERE seq >= ? AND seq <= ? ORDER BY seq LIMIT 1000`, want, h.Seq)
		if err != nil {
			return nil, err
		}
		n := 0
		var broken *AuditVerification
		for rows.Next() {
			var id, actor, action, target, detail, ip, chain string
			var at, seq int64
			if err := rows.Scan(&id, &actor, &action, &target, &detail, &ip, &at, &seq, &chain); err != nil {
				rows.Close()
				return nil, err
			}
			n++
			switch {
			case seq < want:
				broken, _ = fail(seq, fmt.Sprintf("entry %d appears more than once", seq))
			case seq > want:
				broken, _ = fail(want, fmt.Sprintf("entries %d to %d are missing", want, seq-1))
			}
			if broken != nil {
				break
			}
			if err := s.openCols("audit_log", id, field{"detail", &detail}); err != nil {
				broken, _ = fail(seq, fmt.Sprintf("entry %d can't be read: its details are encrypted with a key that is not configured", seq))
				break
			}
			link := auditLink(s.auditKey(), prev, seq, id, actor, action, target, detail, ip, at)
			if !hmac.Equal([]byte(link), []byte(chain)) {
				broken, _ = fail(seq, fmt.Sprintf("entry %d was changed, or an entry before it was removed", seq))
				break
			}
			if v.Checked == 0 {
				v.FirstSeq = seq
			}
			v.Checked++
			v.LastSeq, prev, want = seq, link, seq+1
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		if broken != nil {
			return broken, nil
		}
		if n == 0 {
			return fail(want, fmt.Sprintf("entries %d to %d are missing", want, h.Seq))
		}
	}
	if !hmac.Equal([]byte(prev), []byte(h.Chain)) {
		return fail(h.Seq, "the newest link doesn't match the chain head")
	}
	v.OK = true
	return v, nil
}

// DeleteAuditBefore deletes audit entries older than before, except
// entries numbered keepFrom or later (not yet delivered to every audit
// stream; 0 keeps nothing back). It moves the chain's checkpoint past the
// deleted entries so the rest still verifies.
func (s *Store) DeleteAuditBefore(ctx context.Context, before time.Time, keepFrom int64) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	if _, err := s.lockAuditHead(ctx, tx); err != nil {
		return 0, err
	}
	limit := keepFrom
	if limit <= 0 {
		limit = 1 << 62
	}
	var maxSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx, s.rebind(`SELECT MAX(seq) FROM audit_log WHERE created_at < ? AND seq > 0 AND seq < ?`), ms(before), limit).Scan(&maxSeq); err != nil {
		return 0, err
	}
	var total int64
	if maxSeq.Valid {
		var chain string
		if err := tx.QueryRowContext(ctx, s.rebind(`SELECT chain FROM audit_log WHERE seq = ?`), maxSeq.Int64).Scan(&chain); err != nil {
			return 0, err
		}
		res, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM audit_log WHERE seq > 0 AND seq <= ?`), maxSeq.Int64)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		total += n
		if _, err := tx.ExecContext(ctx, s.rebind(`UPDATE audit_head SET base_seq=?, base_chain=? WHERE id=1`), maxSeq.Int64, chain); err != nil {
			return 0, err
		}
	}
	res, err := tx.ExecContext(ctx, s.rebind(`DELETE FROM audit_log WHERE seq = 0 AND created_at < ?`), ms(before))
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return total + n, tx.Commit()
}

// ---------- streaming ----------

// AuditRecord is an entry as audit streams send it.
type AuditRecord struct {
	AuditEntry
	ActorEmail string `json:"actor_email"`
	Chain      string `json:"chain"`
}

// AuditSince returns up to limit entries numbered after seq, in order.
func (s *Store) AuditSince(ctx context.Context, after int64, limit int) ([]AuditRecord, error) {
	rows, err := s.query(ctx, `SELECT a.id, a.actor_id, a.action, a.target, a.detail, a.ip, a.created_at, a.seq, a.chain, COALESCE(u.email, '')
		FROM audit_log a LEFT JOIN users u ON u.id = a.actor_id WHERE a.seq > ? ORDER BY a.seq LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []AuditRecord
	for rows.Next() {
		var r AuditRecord
		var d string
		var c int64
		if err := rows.Scan(&r.ID, &r.ActorID, &r.Action, &r.Target, &d, &r.IP, &c, &r.Seq, &r.Chain, &r.ActorEmail); err != nil {
			return nil, err
		}
		if err := s.openCols("audit_log", r.ID, field{"detail", &d}); err != nil {
			d = `{"error":"details are encrypted with a key that is not configured"}`
		}
		r.Detail, r.CreatedAt = json.RawMessage(d), fromMS(c)
		out = append(out, r)
	}
	return out, rows.Err()
}

// AuditCursor is how far an audit stream has delivered.
type AuditCursor struct {
	Sink       string    `json:"sink"`
	Delivered  int64     `json:"delivered"`
	Failures   int64     `json:"failures"`
	LastError  string    `json:"last_error,omitempty"`
	LastOKAt   time.Time `json:"last_ok_at"`
	UpdatedAt  time.Time `json:"updated_at"`
	LeaseUntil time.Time `json:"-"`
}

// EnsureAuditCursor creates a stream's cursor the first time it is
// configured: at the head (new entries only), or with backfill at the
// oldest entry kept.
func (s *Store) EnsureAuditCursor(ctx context.Context, sink string, backfill bool) error {
	h, err := s.GetAuditHead(ctx)
	if err != nil {
		return err
	}
	from := h.Seq
	if backfill {
		from = h.BaseSeq
	}
	_, err = s.exec(ctx, `INSERT INTO audit_cursors (sink, delivered, updated_at) VALUES (?,?,?)`, sink, from, now())
	if err != nil && isUniqueViolation(err) {
		return nil
	}
	return err
}

// LeaseAuditCursor gives owner the right to deliver for sink until ttl
// from now, unless another replica holds it. It returns the cursor.
func (s *Store) LeaseAuditCursor(ctx context.Context, sink, owner string, ttl time.Duration) (*AuditCursor, bool, error) {
	t := now()
	res, err := s.exec(ctx, `UPDATE audit_cursors SET owner=?, lease_until=? WHERE sink=? AND (owner=? OR lease_until<?)`,
		owner, t+ttl.Milliseconds(), sink, owner, t)
	if err != nil {
		return nil, false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return nil, false, err
	}
	c, err := s.auditCursor(ctx, sink)
	return c, err == nil, err
}

func (s *Store) auditCursor(ctx context.Context, sink string) (*AuditCursor, error) {
	var c AuditCursor
	var ok, up, lease int64
	err := s.queryRow(ctx, `SELECT sink, delivered, failures, last_error, last_ok_at, updated_at, lease_until FROM audit_cursors WHERE sink=?`, sink).
		Scan(&c.Sink, &c.Delivered, &c.Failures, &c.LastError, &ok, &up, &lease)
	if err != nil {
		return nil, notFound(err)
	}
	c.LastOKAt, c.UpdatedAt, c.LeaseUntil = fromMS(ok), fromMS(up), fromMS(lease)
	return &c, nil
}

// AdvanceAuditCursor records delivery up to seq by the lease holder.
func (s *Store) AdvanceAuditCursor(ctx context.Context, sink, owner string, seq int64) error {
	t := now()
	return affected(s.exec(ctx, `UPDATE audit_cursors SET delivered=?, failures=0, last_error='', last_ok_at=?, updated_at=? WHERE sink=? AND owner=? AND delivered<=?`,
		seq, t, t, sink, owner, seq))
}

// AuditCursorFailed records a failed delivery (msg must hold no secrets).
func (s *Store) AuditCursorFailed(ctx context.Context, sink, owner, msg string) error {
	if len(msg) > 300 {
		msg = msg[:300]
	}
	_, err := s.exec(ctx, `UPDATE audit_cursors SET failures=failures+1, last_error=?, updated_at=? WHERE sink=? AND owner=?`, msg, now(), sink, owner)
	return err
}

// AuditCursors lists every stream's cursor.
func (s *Store) AuditCursors(ctx context.Context) ([]AuditCursor, error) {
	rows, err := s.query(ctx, `SELECT sink FROM audit_cursors ORDER BY sink`)
	if err != nil {
		return nil, err
	}
	var names []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			rows.Close()
			return nil, err
		}
		names = append(names, n)
	}
	rows.Close()
	out := []AuditCursor{}
	for _, n := range names {
		c, err := s.auditCursor(ctx, n)
		if err != nil {
			return nil, err
		}
		out = append(out, *c)
	}
	return out, rows.Err()
}

// ---------- job leases ----------

// AcquireJobLease lets one replica at a time run the job called name: it
// reports whether owner now holds it, until ttl from now.
func (s *Store) AcquireJobLease(ctx context.Context, name, owner string, ttl time.Duration) (bool, error) {
	t := now()
	res, err := s.exec(ctx, `UPDATE job_leases SET owner=?, until_at=? WHERE name=? AND (owner=? OR until_at<?)`, owner, t+ttl.Milliseconds(), name, owner, t)
	if err != nil {
		return false, err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		return true, nil
	}
	_, err = s.exec(ctx, `INSERT INTO job_leases (name, owner, until_at) VALUES (?,?,?)`, name, owner, t+ttl.Milliseconds())
	if err != nil {
		if isUniqueViolation(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}

// ReleaseJobLease gives up a job lease owner holds.
func (s *Store) ReleaseJobLease(ctx context.Context, name, owner string) error {
	_, err := s.exec(ctx, `UPDATE job_leases SET until_at=0 WHERE name=? AND owner=?`, name, owner)
	return err
}

// ErrLeaseHeld means another replica holds a job's lease.
var ErrLeaseHeld = errors.New("another server is running this job")

// AuditChainKey derives the audit chain's key from the token pepper, so
// every replica (and the CLI) computes the same links without a new
// secret to manage.
func AuditChainKey(pepper []byte) []byte {
	m := hmac.New(sha256.New, pepper)
	m.Write([]byte("llm-open-harness audit chain v1"))
	return m.Sum(nil)
}
