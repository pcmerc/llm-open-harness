// Package auditstream delivers audit entries to external destinations
// (a webhook, syslog over TLS, a file or stdout) in order and at least
// once.
//
// The audit log itself is the outbox: every entry has a sequence number,
// and each configured stream keeps a cursor in the database recording
// the last entry it delivered. One replica at a time holds a stream's
// lease and delivers for it; if the destination is down, entries wait in
// the database (retention keeps them) and are retried with backoff.
package auditstream

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/metrics"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

// Event is an audit entry as streams send it.
type Event struct {
	Seq        int64           `json:"seq"`
	ID         string          `json:"id"`
	Time       time.Time       `json:"time"`
	Action     string          `json:"action"`
	ActorID    string          `json:"actor_id"`
	ActorEmail string          `json:"actor_email,omitempty"`
	Target     string          `json:"target"`
	IP         string          `json:"ip,omitempty"`
	Detail     json.RawMessage `json:"detail"`
	// Chain is the entry's link in the tamper-evident chain; a stream's
	// copy lets you spot entries later removed from the database.
	Chain  string `json:"chain"`
	Source string `json:"source"`
	Host   string `json:"host,omitempty"`
}

// Sink is a destination.
type Sink interface {
	Send(ctx context.Context, events []Event) error
	Close() error
}

// Streamer runs one delivery loop per configured stream.
type Streamer struct {
	Store   *store.Store
	Streams []config.AuditStream
	// Host names this deployment in events (e.g. from server.public_url).
	Host string
	// Owner identifies this replica's leases.
	Owner string

	sinks map[string]Sink
	wake  []chan struct{}
	mu    sync.Mutex
}

// New opens the sinks. It fails if a sink can't be set up (a missing
// secret, an unreadable certificate), so a bad configuration stops the
// server instead of silently dropping events.
func New(st *store.Store, streams []config.AuditStream, host string) (*Streamer, error) {
	s := &Streamer{Store: st, Streams: streams, Host: host, Owner: store.NewID(), sinks: map[string]Sink{}}
	for _, c := range streams {
		sink, err := open(c)
		if err != nil {
			s.Close()
			return nil, fmt.Errorf("audit.streams %s: %w", c.Name, err)
		}
		s.sinks[c.Name] = sink
	}
	return s, nil
}

func open(c config.AuditStream) (Sink, error) {
	switch c.Type {
	case "webhook":
		return newWebhook(c)
	case "syslog":
		return newSyslog(c)
	case "file":
		return newFile(c)
	case "stdout":
		return &writerSink{w: os.Stdout}, nil
	}
	return nil, fmt.Errorf("unknown type %q", c.Type)
}

// Close closes the sinks.
func (s *Streamer) Close() {
	for _, k := range s.sinks {
		k.Close()
	}
}

// Wake tells the loops a new entry was written.
func (s *Streamer) Wake() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, w := range s.wake {
		select {
		case w <- struct{}{}:
		default:
		}
	}
}

// Run delivers until ctx ends.
func (s *Streamer) Run(ctx context.Context) {
	var wg sync.WaitGroup
	for _, c := range s.Streams {
		w := make(chan struct{}, 1)
		s.mu.Lock()
		s.wake = append(s.wake, w)
		s.mu.Unlock()
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.loop(ctx, c, s.sinks[c.Name], w)
		}()
	}
	wg.Wait()
}

const (
	leaseTTL = time.Minute
	idle     = 5 * time.Second
	maxWait  = 5 * time.Minute
)

func (s *Streamer) loop(ctx context.Context, c config.AuditStream, sink Sink, wake chan struct{}) {
	sleep := func(d time.Duration) bool {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		case <-wake:
		}
		return true
	}
	for {
		if err := s.Store.EnsureAuditCursor(ctx, c.Name, c.Backfill); err == nil {
			break
		} else if ctx.Err() == nil {
			slog.Warn("audit stream: can't create its cursor", "stream", c.Name, "err", err)
		}
		if !sleep(idle) {
			return
		}
	}
	backoff := time.Duration(0)
	for ctx.Err() == nil {
		cur, ok, err := s.Store.LeaseAuditCursor(ctx, c.Name, s.Owner, leaseTTL)
		if err != nil || !ok {
			// Another replica delivers for this stream.
			if err != nil && ctx.Err() == nil {
				slog.Warn("audit stream: lease", "stream", c.Name, "err", err)
			}
			if !sleep(leaseTTL / 4) {
				return
			}
			continue
		}
		if h, err := s.Store.GetAuditHead(ctx); err == nil {
			metrics.AuditBacklog.Set(float64(max(h.Seq-cur.Delivered, 0)), c.Name)
		}
		recs, err := s.Store.AuditSince(ctx, cur.Delivered, c.BatchSize)
		if err != nil || len(recs) == 0 {
			if !sleep(idle) {
				return
			}
			continue
		}
		events := make([]Event, len(recs))
		for i, r := range recs {
			events[i] = Event{Seq: r.Seq, ID: r.ID, Time: r.CreatedAt.UTC(), Action: r.Action, ActorID: r.ActorID, ActorEmail: r.ActorEmail,
				Target: r.Target, IP: r.IP, Detail: r.Detail, Chain: r.Chain, Source: "llm-open-harness", Host: s.Host}
		}
		sctx, cancel := context.WithTimeout(ctx, c.Timeout)
		err = sink.Send(sctx, events)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			msg := describe(err)
			metrics.AuditStreamed.Add(float64(len(events)), c.Name, "failed")
			slog.Warn("audit stream: delivery failed; will retry", "stream", c.Name, "events", len(events), "err", msg)
			_ = s.Store.AuditCursorFailed(context.WithoutCancel(ctx), c.Name, s.Owner, msg)
			backoff = min(max(backoff*2, time.Second), maxWait)
			jitter := time.Duration(rand.Int64N(int64(backoff)/4 + 1))
			t := time.NewTimer(backoff + jitter) // a wake-up doesn't cut a backoff short
			select {
			case <-ctx.Done():
				t.Stop()
				return
			case <-t.C:
			}
			continue
		}
		backoff = 0
		metrics.AuditStreamed.Add(float64(len(events)), c.Name, "delivered")
		if err := s.Store.AdvanceAuditCursor(context.WithoutCancel(ctx), c.Name, s.Owner, events[len(events)-1].Seq); err != nil {
			// The lease moved on (this replica stalled): the new holder
			// resends from its cursor, which is allowed (at least once).
			slog.Warn("audit stream: record delivery", "stream", c.Name, "err", err)
		}
	}
}

// describe turns a delivery error into a short message that never holds
// a URL, token or response body.
func describe(err error) string {
	var he *httpError
	var ne net.Error
	var ce *tls.CertificateVerificationError
	var ue x509.UnknownAuthorityError
	switch {
	case errors.As(err, &he):
		return fmt.Sprintf("the destination answered HTTP %d", he.status)
	case errors.As(err, &ce), errors.As(err, &ue):
		return "the destination's TLS certificate isn't trusted"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &ne) && ne.Timeout():
		return "the destination didn't answer in time"
	case errors.Is(err, errRedirect):
		return "the destination answered with a redirect, which isn't followed"
	}
	var de *net.DNSError
	if errors.As(err, &de) {
		return "the destination's host name doesn't resolve"
	}
	var oe *net.OpError
	if errors.As(err, &oe) {
		if strings.Contains(oe.Err.Error(), "refused") {
			return "the destination refused the connection"
		}
		return "can't connect to the destination"
	}
	var pe *os.PathError
	if errors.As(err, &pe) {
		return "can't write the file: " + pe.Err.Error()
	}
	return "delivery failed"
}

// writerSink writes one JSON event per line.
type writerSink struct {
	mu sync.Mutex
	w  io.Writer
}

func (s *writerSink) Send(_ context.Context, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var b strings.Builder
	for _, e := range events {
		line, _ := json.Marshal(struct {
			Log string `json:"log"`
			Event
		}{"audit", e})
		b.Write(line)
		b.WriteByte('\n')
	}
	_, err := io.WriteString(s.w, b.String())
	return err
}

func (s *writerSink) Close() error { return nil }

// tlsConfig builds the client TLS settings shared by webhook and syslog.
func tlsConfig(c config.AuditStream, serverName string) (*tls.Config, error) {
	t := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName}
	if c.CAFile != "" {
		pem, err := os.ReadFile(c.CAFile)
		if err != nil {
			return nil, fmt.Errorf("ca_file: %w", err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil || pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, errors.New("ca_file holds no PEM certificates")
		}
		t.RootCAs = pool
	}
	if c.CertFile != "" {
		cert, err := tls.LoadX509KeyPair(c.CertFile, c.KeyFile)
		if err != nil {
			return nil, fmt.Errorf("cert_file/key_file: %w", err)
		}
		t.Certificates = []tls.Certificate{cert}
	}
	return t, nil
}

// secret reads an env var named in the configuration.
func secret(name, field string) (string, error) {
	if name == "" {
		return "", nil
	}
	v := os.Getenv(name)
	if v == "" {
		return "", fmt.Errorf("the variable named by %s is empty", field)
	}
	return v, nil
}
