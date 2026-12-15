package store

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestAuditChain(t *testing.T) {
	for driver, dsn := range dialects(t) {
		t.Run(driver, func(t *testing.T) {
			ctx := context.Background()
			s, err := Open(ctx, driver, dsn)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			s.Keys = keyring(t, 1)
			s.AuditKey = []byte("audit-key-0123456789abcdef0123456789")
			// Other tests may share a server database: start from a clean
			// log and leave one behind.
			clean := func() {
				s.exec(ctx, `DELETE FROM audit_log`)
				s.exec(ctx, `UPDATE audit_head SET seq=0, chain='', base_seq=0, base_chain='' WHERE id=1`)
				s.exec(ctx, `DELETE FROM audit_cursors`)
				s.exec(ctx, `DELETE FROM job_leases`)
			}
			clean()
			defer clean()

			// Entries written before the chain existed are chained in order.
			for i, a := range []string{"old.one", "old.two"} {
				s.exec(ctx, `INSERT INTO audit_log (id, actor_id, action, target, detail, ip, created_at) VALUES (?,?,?,?,?,?,?)`,
					NewID(), "u1", a, "t", `{"n":1}`, "", int64(1000+i))
			}
			if n, err := s.ChainLegacyAudit(ctx); err != nil || n != 2 {
				t.Fatalf("legacy: %d %v", n, err)
			}
			if n, _ := s.ChainLegacyAudit(ctx); n != 0 {
				t.Fatal("legacy chained twice")
			}

			// Concurrent writers get consecutive numbers.
			hooks := 0
			var mu sync.Mutex
			s.AuditHook = func() { mu.Lock(); hooks++; mu.Unlock() }
			var wg sync.WaitGroup
			for i := range 20 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					if err := s.Audit(ctx, "u2", "thing.done", "x", "10.0.0.1", map[string]any{"i": i}); err != nil {
						t.Error(err)
					}
				}()
			}
			wg.Wait()
			if hooks != 20 {
				t.Fatalf("hook called %d times", hooks)
			}
			v, err := s.VerifyAudit(ctx)
			if err != nil || !v.OK || v.Checked != 22 || v.FirstSeq != 1 || v.LastSeq != 22 || v.Unchained != 0 {
				t.Fatalf("verify: %+v %v", v, err)
			}
			list, _ := s.ListAudit(ctx, 5)
			if list[0].Seq != 22 || string(list[0].Detail) == "" {
				t.Fatalf("list: %+v", list[0])
			}

			broken := func(change, undo string, args []any, want string) {
				t.Helper()
				if _, err := s.exec(ctx, change, args...); err != nil {
					t.Fatal(err)
				}
				v, err := s.VerifyAudit(ctx)
				if err != nil || v.OK || !strings.Contains(v.Problem, want) {
					t.Errorf("after %q: %+v %v", change, v, err)
				}
				if undo != "" {
					s.exec(ctx, undo, args...)
				}
			}
			// An edited entry.
			broken(`UPDATE audit_log SET target='changed' WHERE seq=?`, `UPDATE audit_log SET target='x' WHERE seq=?`, []any{5}, "entry 5 was changed")
			// A deleted entry in the middle.
			var row struct{ id, chain string }
			s.queryRow(ctx, `SELECT id, chain FROM audit_log WHERE seq=7`).Scan(&row.id, &row.chain)
			var raw string
			var at int64
			s.queryRow(ctx, `SELECT detail, created_at FROM audit_log WHERE seq=7`).Scan(&raw, &at)
			broken(`DELETE FROM audit_log WHERE seq=?`, "", []any{7}, "entries 7 to 7 are missing")
			s.exec(ctx, `INSERT INTO audit_log (id, actor_id, action, target, detail, ip, created_at, seq, chain) VALUES (?,?,?,?,?,?,?,?,?)`,
				row.id, "u2", "thing.done", "x", raw, "10.0.0.1", at, 7, row.chain)
			// An entry slipped in, renumbering the rest, can't carry a valid link.
			broken(`UPDATE audit_log SET actor_id='intruder' WHERE seq=?`, `UPDATE audit_log SET actor_id='u2' WHERE seq=?`, []any{20}, "entry 20")
			// The newest entries removed.
			s.queryRow(ctx, `SELECT id, chain, detail, created_at FROM audit_log WHERE seq=22`).Scan(&row.id, &row.chain, &raw, &at)
			broken(`DELETE FROM audit_log WHERE seq=?`, "", []any{22}, "entries 22 to 22 are missing")
			s.exec(ctx, `INSERT INTO audit_log (id, actor_id, action, target, detail, ip, created_at, seq, chain) VALUES (?,?,?,?,?,?,?,?,?)`,
				row.id, "u2", "thing.done", "x", raw, "10.0.0.1", at, 22, row.chain)
			if v, _ := s.VerifyAudit(ctx); !v.OK {
				t.Fatalf("restored: %+v", v)
			}

			// Streams: a new cursor starts at the head; leases are exclusive.
			if err := s.EnsureAuditCursor(ctx, "siem", false); err != nil {
				t.Fatal(err)
			}
			if err := s.EnsureAuditCursor(ctx, "siem", false); err != nil {
				t.Fatal(err)
			}
			if err := s.EnsureAuditCursor(ctx, "archive", true); err != nil {
				t.Fatal(err)
			}
			c, ok, err := s.LeaseAuditCursor(ctx, "siem", "a", time.Minute)
			if err != nil || !ok || c.Delivered != 22 {
				t.Fatalf("lease: %+v %v %v", c, ok, err)
			}
			if _, ok, _ := s.LeaseAuditCursor(ctx, "siem", "b", time.Minute); ok {
				t.Fatal("second replica got the lease")
			}
			c, _, _ = s.LeaseAuditCursor(ctx, "archive", "b", time.Minute)
			if c.Delivered != 0 {
				t.Fatalf("backfill cursor: %+v", c)
			}
			recs, err := s.AuditSince(ctx, 0, 3)
			if err != nil || len(recs) != 3 || recs[0].Seq != 1 || recs[0].Action != "old.one" || recs[2].Chain == "" {
				t.Fatalf("since: %+v %v", recs, err)
			}
			if err := s.AuditCursorFailed(ctx, "archive", "b", "HTTP 503"); err != nil {
				t.Fatal(err)
			}
			if err := s.AdvanceAuditCursor(ctx, "archive", "a", 3); err == nil {
				t.Fatal("a replica without the lease advanced the cursor")
			}
			if err := s.AdvanceAuditCursor(ctx, "archive", "b", 3); err != nil {
				t.Fatal(err)
			}
			cs, _ := s.AuditCursors(ctx)
			if len(cs) != 2 || cs[0].Sink != "archive" || cs[0].Delivered != 3 || cs[0].Failures != 0 || cs[0].LastOKAt.IsZero() {
				t.Fatalf("cursors: %+v", cs)
			}

			// Retention keeps what a stream hasn't delivered, and the rest
			// still verifies from the checkpoint.
			s.exec(ctx, `UPDATE audit_log SET created_at=? WHERE seq<=10`, int64(5))
			n, err := s.DeleteAuditBefore(ctx, time.UnixMilli(100), 6)
			if err != nil || n != 5 {
				t.Fatalf("retention: %d %v", n, err)
			}
			if n, _ := s.DeleteAuditBefore(ctx, time.UnixMilli(100), 0); n != 5 {
				t.Fatalf("retention after delivery: %d", n)
			}
			v, _ = s.VerifyAudit(ctx)
			if !v.OK || v.BaseSeq != 10 || v.FirstSeq != 11 || v.Checked != 12 {
				t.Fatalf("after retention: %+v", v)
			}
			if err := s.Audit(ctx, "u2", "after.retention", "", "", nil); err != nil {
				t.Fatal(err)
			}
			if v, _ := s.VerifyAudit(ctx); !v.OK || v.LastSeq != 23 {
				t.Fatalf("after a new entry: %+v", v)
			}
			// A different key can't produce the same chain.
			s.AuditKey = []byte("someone-else-0123456789abcdef0123456")
			if v, _ := s.VerifyAudit(ctx); v.OK || v.BrokenAt != 11 {
				t.Fatalf("wrong key verified: %+v", v)
			}

			// Job leases.
			if ok, err := s.AcquireJobLease(ctx, "backup", "a", time.Minute); !ok || err != nil {
				t.Fatalf("job lease: %v %v", ok, err)
			}
			if ok, _ := s.AcquireJobLease(ctx, "backup", "b", time.Minute); ok {
				t.Fatal("job lease taken twice")
			}
			s.ReleaseJobLease(ctx, "backup", "a")
			if ok, _ := s.AcquireJobLease(ctx, "backup", "b", time.Minute); !ok {
				t.Fatal("released lease not free")
			}
		})
	}
}
