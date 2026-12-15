package server

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/backup"
	"github.com/pcmerc/llm-open-harness/internal/seal"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestBackupAPI(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var off map[string]any
	if c := e.call(t, "admin", "GET", "/v1/admin/backups", nil, &off); c != 200 || off["enabled"] != false {
		t.Fatalf("off: %d %v", c, off)
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/backups", nil, nil); c != 400 {
		t.Fatalf("start while off: %d", c)
	}

	keys, _ := seal.New(bytes.Repeat([]byte{3}, 32))
	dir := &backup.Dir{Path: t.TempDir()}
	e.server.Backups = &backup.Service{Store: e.st, Keys: keys, Target: dir, PepperCheck: "x",
		LibraryRoot: e.srvCfg.Library.Root, WorkspaceRoot: e.srvCfg.Sandbox.WorkspaceRoot}
	e.server.StartBackups(ctx, nil)

	if c := e.call(t, "alice", "POST", "/v1/admin/backups", nil, nil); c != 403 {
		t.Fatalf("operator start: %d", c)
	}
	// Another replica holds the lease: refused.
	if ok, _ := e.st.AcquireJobLease(ctx, "backup", "other", time.Minute); !ok {
		t.Fatal("lease")
	}
	if c := e.call(t, "admin", "POST", "/v1/admin/backups", nil, nil); c != 409 {
		t.Fatalf("while running: %d", c)
	}
	e.st.ReleaseJobLease(ctx, "backup", "other")

	var run store.BackupRun
	if c := e.call(t, "admin", "POST", "/v1/admin/backups", nil, &run); c != 202 || run.Status != "running" || !backup.ValidName(run.Name) {
		t.Fatalf("start: %d %+v", c, run)
	}
	var st struct {
		Enabled bool
		Target  string
		Runs    []store.BackupRun
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.call(t, "admin", "GET", "/v1/admin/backups", nil, &st)
		if len(st.Runs) == 1 && st.Runs[0].Status != "running" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("backup didn't finish: %+v", st)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !st.Enabled || st.Target != dir.Path || st.Runs[0].Status != "ok" || st.Runs[0].Bytes == 0 {
		t.Fatalf("status: %+v", st)
	}
	objs, _ := dir.List(ctx)
	if len(objs) != 1 || objs[0].Name != run.Name {
		t.Fatalf("stored: %+v", objs)
	}
	var audit []store.AuditEntry
	e.call(t, "admin", "GET", "/v1/admin/audit", nil, &audit)
	if audit[0].Action != "backup.created" || audit[0].Target != run.Name {
		t.Fatalf("audit: %+v", audit[0])
	}
}
