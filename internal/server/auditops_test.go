package server

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestAuditVerifyAndStreams(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	for range 3 {
		if err := e.st.Audit(ctx, "", "test.event", "x", "", nil); err != nil {
			t.Fatal(err)
		}
	}

	// Verification is for those who can read the audit log.
	if c := e.call(t, "alice", "POST", "/v1/admin/audit/verify", nil, nil); c != 403 {
		t.Fatalf("operator verify: %d", c)
	}
	var v store.AuditVerification
	if c := e.call(t, "admin", "POST", "/v1/admin/audit/verify", nil, &v); c != 200 || !v.OK || v.Checked < 3 {
		t.Fatalf("verify: %d %+v", c, v)
	}
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit", nil, &audit)
	if audit[0].Action != "audit.verified" || audit[0].Seq != v.LastSeq+1 {
		t.Fatalf("verify not audited: %+v", audit[0])
	}

	// Streams: none configured.
	var st struct {
		Head    int64
		Streams []streamStatus
	}
	if c := e.call(t, "admin", "GET", "/v1/admin/audit/streams", nil, &st); c != 200 || len(st.Streams) != 0 || st.Head != v.LastSeq+1 {
		t.Fatalf("streams: %d %+v", c, st)
	}
	if k := e.server.auditKeepFrom(ctx); k != 0 {
		t.Fatalf("keep from with no streams: %d", k)
	}

	// A configured stream that hasn't started keeps every entry; once
	// started, entries after its cursor are kept.
	e.srvCfg.Audit.Streams = []config.AuditStream{
		{Name: "siem", Type: "webhook", Format: "json", URL: "https://user:pw@siem.example.com/in?token=s3cret"},
		{Name: "local", Type: "file", Path: filepath.Join(t.TempDir(), "audit.jsonl")},
	}
	if k := e.server.auditKeepFrom(ctx); k != 1 {
		t.Fatalf("keep from before start: %d", k)
	}
	if err := e.st.EnsureAuditCursor(ctx, "siem", true); err != nil {
		t.Fatal(err)
	}
	if err := e.st.EnsureAuditCursor(ctx, "local", false); err != nil {
		t.Fatal(err)
	}
	if k := e.server.auditKeepFrom(ctx); k != 1 {
		t.Fatalf("keep from with a backfilling stream: %d", k)
	}
	e.call(t, "admin", "GET", "/v1/admin/audit/streams", nil, &st)
	if len(st.Streams) != 2 || st.Streams[0].Target != "https://siem.example.com/in" || st.Streams[0].Backlog != st.Head ||
		!st.Streams[1].Started || st.Streams[1].Backlog != 0 {
		t.Fatalf("stream status: %+v", st)
	}
}
