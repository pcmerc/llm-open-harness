package server

import (
	"context"
	"net/http"
	"net/url"
	"sync/atomic"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// auditVerifying lets one chain check at a time run on this replica: a
// check reads the whole log, so repeated clicks shouldn't stack up.
var auditVerifying atomic.Bool

func (s *Server) auditRoutes(a func(method, path string, perm auth.Permission, h http.HandlerFunc) route) []route {
	return []route{
		a("POST", "/v1/admin/audit/verify", auth.PermAuditRead, s.adminAuditVerify),
		a("GET", "/v1/admin/audit/streams", auth.PermAuditRead, s.adminAuditStreams),
	}
}

// adminAuditVerify recomputes the audit chain and reports the first entry
// that was changed, inserted or removed. The result is itself audited.
func (s *Server) adminAuditVerify(w http.ResponseWriter, r *http.Request) {
	if !auditVerifying.CompareAndSwap(false, true) {
		writeErr(w, 409, "a check of the audit log is already running")
		return
	}
	defer auditVerifying.Store(false)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 10*time.Minute)
	defer cancel()
	v, err := s.Store.VerifyAudit(ctx)
	if err != nil {
		s.internal(w, r, err)
		return
	}
	detail := map[string]any{"ok": v.OK, "checked": v.Checked, "first_seq": v.FirstSeq, "last_seq": v.LastSeq}
	if !v.OK {
		detail["broken_at"], detail["problem"] = v.BrokenAt, v.Problem
	}
	s.audit(r, "audit.verified", "", detail)
	writeJSON(w, 200, v)
}

// streamStatus is one configured audit stream as the admin page shows it.
type streamStatus struct {
	Name   string `json:"name"`
	Type   string `json:"type"`
	Format string `json:"format,omitempty"`
	// Target says where events go, without credentials or a query string.
	Target    string    `json:"target"`
	Delivered int64     `json:"delivered"`
	Backlog   int64     `json:"backlog"`
	Failures  int64     `json:"failures"`
	LastError string    `json:"last_error,omitempty"`
	LastOKAt  time.Time `json:"last_ok_at,omitzero"`
	UpdatedAt time.Time `json:"updated_at,omitzero"`
	Started   bool      `json:"started"`
}

func (s *Server) adminAuditStreams(w http.ResponseWriter, r *http.Request) {
	head, err := s.Store.GetAuditHead(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	cursors, err := s.Store.AuditCursors(r.Context())
	if err != nil {
		s.internal(w, r, err)
		return
	}
	byName := map[string]store.AuditCursor{}
	for _, c := range cursors {
		byName[c.Sink] = c
	}
	out := []streamStatus{}
	for _, c := range s.Cfg.Audit.Streams {
		st := streamStatus{Name: c.Name, Type: c.Type, Target: streamTarget(c)}
		if c.Type == "webhook" {
			st.Format = c.Format
		}
		if cur, ok := byName[c.Name]; ok {
			st.Started, st.Delivered, st.Failures, st.LastError = true, cur.Delivered, cur.Failures, cur.LastError
			st.Backlog = max(head.Seq-cur.Delivered, 0)
			st.LastOKAt, st.UpdatedAt = cur.LastOKAt, cur.UpdatedAt
		}
		out = append(out, st)
	}
	writeJSON(w, 200, map[string]any{"head": head.Seq, "base": head.BaseSeq, "streams": out})
}

// streamTarget names a stream's destination for display: a webhook's
// scheme, host and path (its query may hold a token), a syslog address or
// a file path.
func streamTarget(c config.AuditStream) string {
	switch c.Type {
	case "webhook":
		u, err := url.Parse(c.URL)
		if err != nil {
			return ""
		}
		return (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
	case "syslog":
		if c.InsecureTCP {
			return "tcp://" + c.Address
		}
		return "tls://" + c.Address
	case "file":
		return c.Path
	}
	return c.Type
}

// auditKeepFrom is the first audit entry some configured stream hasn't
// delivered yet: retention keeps it and everything after. 0 when no
// stream is configured.
func (s *Server) auditKeepFrom(ctx context.Context) int64 {
	if len(s.Cfg.Audit.Streams) == 0 {
		return 0
	}
	cursors, err := s.Store.AuditCursors(ctx)
	if err != nil {
		return 1 // can't tell: keep everything
	}
	byName := map[string]int64{}
	for _, c := range cursors {
		byName[c.Sink] = c.Delivered
	}
	keep := int64(-1)
	for _, c := range s.Cfg.Audit.Streams {
		d, ok := byName[c.Name]
		if !ok {
			return 1 // not started yet: keep everything
		}
		if keep < 0 || d+1 < keep {
			keep = d + 1
		}
	}
	return keep
}
