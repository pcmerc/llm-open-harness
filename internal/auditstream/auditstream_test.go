package auditstream

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/store"
)

func caFile(t *testing.T, srv *httptest.Server) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ca.pem")
	pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
	if err := os.WriteFile(p, pemBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// stream applies the defaults the configuration loader would.
func stream(s config.AuditStream) config.AuditStream {
	if s.Type == "" {
		s.Type = "webhook"
	}
	if s.Format == "" {
		s.Format = "json"
	}
	if s.TokenHeader == "" {
		s.TokenHeader = "Authorization"
		if s.TokenPrefix == "" {
			s.TokenPrefix = "Bearer"
		}
	}
	if s.Facility == "" {
		s.Facility = "local0"
	}
	if s.AppName == "" {
		s.AppName = "harness"
	}
	if s.BatchSize == 0 {
		s.BatchSize = 100
	}
	if s.Timeout == 0 {
		s.Timeout = 5 * time.Second
	}
	if s.MaxFiles == 0 {
		s.MaxFiles = 5
	}
	return s
}

var sample = []Event{
	{Seq: 1, ID: "a", Time: time.Unix(1700000000, 0).UTC(), Action: "apikey.create", ActorID: "u1", ActorEmail: "a@example.com", Target: "k1", Detail: json.RawMessage(`{"name":"ci"}`), Chain: "c1", Source: "llm-open-harness"},
	{Seq: 2, ID: "b", Time: time.Unix(1700000001, 0).UTC(), Action: "session.run", ActorID: "u1", Target: "s1", Detail: json.RawMessage(`{}`), Chain: "c2", Source: "llm-open-harness"},
}

func TestWebhook(t *testing.T) {
	var mu sync.Mutex
	var got []*http.Request
	var bodies [][]byte
	status := 200
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got, bodies = append(got, r), append(bodies, b)
		code := status
		mu.Unlock()
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "https://elsewhere.example/", http.StatusFound)
			return
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()
	t.Setenv("WH_TOKEN", "tok-"+"123")
	t.Setenv("WH_SECRET", "sign-"+"key")

	// Without the CA the certificate isn't trusted.
	w, err := newWebhook(stream(config.AuditStream{Name: "x", URL: srv.URL, TokenEnv: "WH_TOKEN"}))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send(context.Background(), sample); err == nil || describe(err) != "the destination's TLS certificate isn't trusted" {
		t.Fatalf("untrusted: %v (%s)", err, describe(err))
	}

	ca := caFile(t, srv)
	w, err = newWebhook(stream(config.AuditStream{Name: "x", URL: srv.URL + "/in", TokenEnv: "WH_TOKEN", SecretEnv: "WH_SECRET", CAFile: ca}))
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Send(context.Background(), sample); err != nil {
		t.Fatal(err)
	}
	r, body := got[len(got)-1], bodies[len(bodies)-1]
	if r.Header.Get("Authorization") != "Bearer tok-123" || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("headers: %v", r.Header)
	}
	m := hmac.New(sha256.New, []byte("sign-key"))
	m.Write([]byte(r.Header.Get("X-Harness-Timestamp") + "."))
	m.Write(body)
	if r.Header.Get("X-Harness-Signature") != "sha256="+hex.EncodeToString(m.Sum(nil)) {
		t.Fatal("bad signature")
	}
	var batch struct{ Events []Event }
	if err := json.Unmarshal(body, &batch); err != nil || len(batch.Events) != 2 || batch.Events[0].ActorEmail != "a@example.com" || batch.Events[1].Chain != "c2" {
		t.Fatalf("body: %s", body)
	}

	// Splunk HEC: its own token scheme and envelope.
	w, _ = newWebhook(stream(config.AuditStream{Name: "x", URL: srv.URL, TokenEnv: "WH_TOKEN", TokenPrefix: "Splunk", Format: "splunk", CAFile: ca}))
	if err := w.Send(context.Background(), sample); err != nil {
		t.Fatal(err)
	}
	r, body = got[len(got)-1], bodies[len(bodies)-1]
	lines := strings.Split(strings.TrimSpace(string(body)), "\n")
	var hec struct {
		Time       float64
		Sourcetype string
		Event      Event
	}
	json.Unmarshal([]byte(lines[0]), &hec)
	if r.Header.Get("Authorization") != "Splunk tok-123" || len(lines) != 2 || hec.Time != 1700000000 || hec.Event.Action != "apikey.create" || hec.Sourcetype != "llm-open-harness:audit" {
		t.Fatalf("splunk: %s %v", body, r.Header)
	}
	// ndjson with the token in a custom header.
	w, _ = newWebhook(stream(config.AuditStream{Name: "x", URL: srv.URL, TokenEnv: "WH_TOKEN", TokenHeader: "X-Api-Key", Format: "ndjson", CAFile: ca}))
	w.Send(context.Background(), sample)
	r = got[len(got)-1]
	if r.Header.Get("X-Api-Key") != "tok-123" || r.Header.Get("Authorization") != "" || r.Header.Get("Content-Type") != "application/x-ndjson" {
		t.Fatalf("ndjson headers: %v", r.Header)
	}

	// Errors never carry the URL or response body.
	mu.Lock()
	status = 503
	mu.Unlock()
	if err := w.Send(context.Background(), sample); describe(err) != "the destination answered HTTP 503" {
		t.Fatalf("503: %v", err)
	}
	n := len(got)
	w, _ = newWebhook(stream(config.AuditStream{Name: "x", URL: srv.URL + "/moved", TokenEnv: "WH_TOKEN", CAFile: ca}))
	if err := w.Send(context.Background(), sample); describe(err) != "the destination answered with a redirect, which isn't followed" || len(got) != n+1 {
		t.Fatalf("redirect: %v %d", err, len(got)-n)
	}
	if _, err := newWebhook(stream(config.AuditStream{Name: "x", URL: srv.URL, TokenEnv: "WH_MISSING"})); err == nil {
		t.Fatal("missing token env accepted")
	}
}

func TestSyslogTLS(t *testing.T) {
	srv := httptest.NewUnstartedServer(nil)
	srv.StartTLS() // only for its certificate
	cert := srv.TLS.Certificates[0]
	srv.Close()
	ln, err := tls.Listen("tcp", "127.0.0.1:0", &tls.Config{Certificates: []tls.Certificate{cert}})
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	msgs := make(chan string, 10)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		rd := bufio.NewReader(c)
		for {
			ls, err := rd.ReadString(' ')
			if err != nil {
				return
			}
			n, _ := strconv.Atoi(strings.TrimSpace(ls))
			b := make([]byte, n)
			if _, err := io.ReadFull(rd, b); err != nil {
				return
			}
			msgs <- string(b)
		}
	}()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Certificate[0]}), 0o600)
	s, err := newSyslog(stream(config.AuditStream{Name: "x", Type: "syslog", Address: ln.Addr().String(), CAFile: ca, Facility: "authpriv"}))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err := s.Send(context.Background(), sample); err != nil {
		t.Fatal(err)
	}
	first := <-msgs
	// authpriv (10) * 8 + notice (5) = 85
	if !strings.HasPrefix(first, "<85>1 2023-11-14T22:13:20.000Z ") || !strings.Contains(first, " harness ") ||
		!strings.Contains(first, " apikey.create - {") || !strings.Contains(first, `"actor_email":"a@example.com"`) {
		t.Fatalf("message: %q", first)
	}
	if second := <-msgs; !strings.Contains(second, " session.run - ") {
		t.Fatalf("second: %q", second)
	}
}

func TestFileRotation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "logs", "audit.jsonl")
	f, err := newFile(stream(config.AuditStream{Name: "x", Type: "file", Path: p, MaxSizeMB: 1, MaxFiles: 2}))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	f.maxBytes = 600 // small, for the test
	for range 5 {
		if err := f.Send(context.Background(), sample); err != nil {
			t.Fatal(err)
		}
	}
	st, _ := os.Stat(p)
	if st.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", st.Mode())
	}
	if _, err := os.Stat(p + ".1"); err != nil {
		t.Fatal("not rotated")
	}
	if _, err := os.Stat(p + ".3"); err == nil {
		t.Fatal("kept more than max_files")
	}
	b, _ := os.ReadFile(p)
	var e Event
	if err := json.Unmarshal([]byte(strings.SplitN(string(b), "\n", 2)[0]), &e); err != nil || e.Action == "" {
		t.Fatalf("line: %s", b)
	}
	// A symlink planted at the path isn't followed.
	f.Close()
	target := filepath.Join(t.TempDir(), "elsewhere")
	os.Remove(p)
	os.Symlink(target, p)
	if _, err := newFile(stream(config.AuditStream{Name: "x", Type: "file", Path: p, MaxSizeMB: 1, MaxFiles: 2})); err == nil {
		t.Fatal("followed a symlink")
	}
}

func TestStreamerDelivers(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.Audit(ctx, "u", "before.stream", "", "", nil)

	var mu sync.Mutex
	var seqs []int64
	fail := 2
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b struct{ Events []Event }
		json.NewDecoder(r.Body).Decode(&b)
		mu.Lock()
		defer mu.Unlock()
		if fail > 0 {
			fail--
			w.WriteHeader(502)
			return
		}
		for _, e := range b.Events {
			seqs = append(seqs, e.Seq)
		}
	}))
	defer srv.Close()
	// Two replicas: only one delivers at a time.
	cfg := []config.AuditStream{stream(config.AuditStream{Name: "siem", URL: srv.URL, BatchSize: 3})}
	a, err := New(st, cfg, "harness.example.com")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := New(st, cfg, "harness.example.com")
	st.AuditHook = func() { a.Wake(); b.Wake() }
	go a.Run(ctx)
	go b.Run(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if c, _ := st.AuditCursors(ctx); len(c) == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	for i := range 7 {
		st.Audit(ctx, "u", "thing."+strconv.Itoa(i), "", "", nil)
	}
	deadline = time.Now().Add(15 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(seqs)
		mu.Unlock()
		if n >= 7 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	// The entry written before the stream existed isn't sent (no backfill);
	// the rest arrive once each, in order, after two failures.
	want := []int64{2, 3, 4, 5, 6, 7, 8}
	if len(seqs) != len(want) {
		t.Fatalf("delivered %v", seqs)
	}
	for i := range want {
		if seqs[i] != want[i] {
			t.Fatalf("delivered %v", seqs)
		}
	}
	// The receiver sees a batch before the streamer saves its cursor after
	// the response, so wait for the cursor to catch up.
	var cs []store.AuditCursor
	for deadline = time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if cs, _ = st.AuditCursors(ctx); len(cs) == 1 && cs[0].Delivered == 8 {
			break
		}
	}
	if cs[0].Delivered != 8 || cs[0].Failures != 0 || cs[0].LastError != "" {
		t.Fatalf("cursor: %+v", cs[0])
	}
}
