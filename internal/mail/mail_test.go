package mail

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/mail"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/store"
)

func TestCheckAddress(t *testing.T) {
	for _, ok := range []string{"alice@example.com", "a.b+c@sub.example.org"} {
		if _, err := checkAddress(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "alice", "Alice <alice@example.com>", "a@example.com\r\nBcc: x@evil.test",
		"a@example.com, b@example.com", "a@example.com>", "<a@example.com>", "a b@example.com", "\"a\"@example.com", "a@example.com\x00"} {
		if _, err := checkAddress(bad); !errors.Is(err, ErrBadAddress) {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestBuild(t *testing.T) {
	from, _ := mail.ParseAddress("Hárness Bot <bot@example.com>")
	msg, err := build(from, Message{To: "alice@example.com", Subject: "Hello", Body: "line 1\nline 2 é\n.\n"}, time.Unix(0, 0))
	if err != nil {
		t.Fatal(err)
	}
	s := string(msg)
	head, body, _ := strings.Cut(s, "\r\n\r\n")
	for _, want := range []string{"From: =?utf-8?q?H=C3=A1rness_Bot?= <bot@example.com>", "To: <alice@example.com>", "Subject: Hello",
		"Auto-Submitted: auto-generated", "Content-Transfer-Encoding: quoted-printable", "@example.com>\r\nMIME-Version: 1.0"} {
		if !strings.Contains(head, want) {
			t.Errorf("missing %q in\n%s", want, head)
		}
	}
	if strings.Contains(strings.ReplaceAll(s, "\r\n", ""), "\n") {
		t.Error("bare LF in message")
	}
	if !strings.Contains(body, "line 2 =C3=A9\r\n") {
		t.Errorf("body not quoted-printable: %q", body)
	}
	if _, err := build(from, Message{To: "alice@example.com", Subject: "x\r\nBcc: y@evil.test"}, time.Now()); err == nil {
		t.Error("subject with a line break accepted")
	}
	if _, err := build(from, Message{To: "x@evil.test\r\nRCPT TO:<y@evil.test>"}, time.Now()); !errors.Is(err, ErrBadAddress) {
		t.Error("recipient with a line break accepted")
	}
}

func TestCompose(t *testing.T) {
	for _, k := range []string{store.MailInvite, store.MailApproval, store.MailScheduleFailed, store.MailShare} {
		subj, body, ok := Compose("https://h.example.com/", k, "sid1")
		if !ok || subj == "" || !strings.Contains(body, "https://h.example.com/ui/") {
			t.Errorf("%s: %q %q", k, subj, body)
		}
	}
	_, body, _ := Compose("https://h.example.com", store.MailApproval, "a/../b?x")
	if !strings.Contains(body, "#/s/a%2F..%2Fb%3Fx") {
		t.Errorf("ref not escaped: %s", body)
	}
	if _, _, ok := Compose("https://h", "nope", ""); ok {
		t.Error("unknown kind composed")
	}
}

// fakeSMTP is a minimal SMTP server for tests.
type fakeSMTP struct {
	ln        net.Listener
	tlsConf   *tls.Config
	implicit  bool   // TLS from the first byte
	starttls  bool   // offer STARTTLS
	rcptCode  string // reply to RCPT TO, default 250
	mu        sync.Mutex
	authPlain []string // decoded AUTH PLAIN payloads
	authClear bool     // AUTH arrived before TLS
	data      []string
	rcpts     []string
}

func newFakeSMTP(t *testing.T, implicit, starttls bool) *fakeSMTP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	f := &fakeSMTP{ln: ln, tlsConf: &tls.Config{Certificates: []tls.Certificate{testCert(t)}}, implicit: implicit, starttls: starttls}
	t.Cleanup(func() { ln.Close() })
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go f.serve(c)
		}
	}()
	return f
}

func (f *fakeSMTP) port() int { return f.ln.Addr().(*net.TCPAddr).Port }

func (f *fakeSMTP) serve(c net.Conn) {
	defer c.Close()
	isTLS := false
	if f.implicit {
		tc := tls.Server(c, f.tlsConf)
		if tc.Handshake() != nil {
			return
		}
		c, isTLS = tc, true
	}
	r, w := bufio.NewReader(c), bufio.NewWriter(c)
	say := func(s string) { w.WriteString(s + "\r\n"); w.Flush() }
	say("220 fake ESMTP")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		cmd := strings.ToUpper(line)
		switch {
		case strings.HasPrefix(cmd, "EHLO"):
			ext := []string{"250-fake", "250-AUTH PLAIN"}
			if f.starttls && !isTLS {
				ext = append(ext, "250-STARTTLS")
			}
			ext = append(ext, "250 8BITMIME")
			say(strings.Join(ext, "\r\n"))
		case cmd == "STARTTLS":
			say("220 go ahead")
			tc := tls.Server(c, f.tlsConf)
			if tc.Handshake() != nil {
				return
			}
			c, isTLS = tc, true
			r, w = bufio.NewReader(c), bufio.NewWriter(c)
		case strings.HasPrefix(cmd, "AUTH PLAIN"):
			raw, _ := base64.StdEncoding.DecodeString(strings.TrimSpace(line[len("AUTH PLAIN"):]))
			f.mu.Lock()
			f.authPlain = append(f.authPlain, string(raw))
			f.authClear = f.authClear || !isTLS
			f.mu.Unlock()
			say("235 ok")
		case strings.HasPrefix(cmd, "MAIL FROM:"):
			say("250 ok")
		case strings.HasPrefix(cmd, "RCPT TO:"):
			f.mu.Lock()
			f.rcpts = append(f.rcpts, line[len("RCPT TO:"):])
			f.mu.Unlock()
			if f.rcptCode != "" {
				say(f.rcptCode + " <" + "alice@example.com> no such user")
				continue
			}
			say("250 ok")
		case cmd == "DATA":
			say("354 go")
			var b strings.Builder
			for {
				l, err := r.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" {
					break
				}
				b.WriteString(l)
			}
			f.mu.Lock()
			f.data = append(f.data, b.String())
			f.mu.Unlock()
			say("250 queued")
		case cmd == "QUIT":
			say("221 bye")
			return
		default:
			say("502 unknown")
		}
	}
}

func testCert(t *testing.T) tls.Certificate {
	t.Helper()
	key, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "127.0.0.1"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.ParseIP("127.0.0.1")},
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

func trustOf(c tls.Certificate) *tls.Config {
	pool := x509.NewCertPool()
	leaf, _ := x509.ParseCertificate(c.Certificate[0])
	pool.AddCert(leaf)
	return &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
}

func TestSMTP(t *testing.T) {
	from, _ := mail.ParseAddress("Harness <bot@example.com>")
	msg := Message{To: "alice@example.com", Subject: "Hi", Body: "hello\n.\nbye"}
	ctx := context.Background()

	t.Run("starttls", func(t *testing.T) {
		f := newFakeSMTP(t, false, true)
		s := &SMTP{Host: "127.0.0.1", Port: f.port(), Mode: "starttls", Username: "u", Password: "secret-pw", From: from, TLSConfig: trustOf(f.tlsConf.Certificates[0])}
		if err := s.Send(ctx, msg); err != nil {
			t.Fatal(err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.data) != 1 || !strings.Contains(f.data[0], "\r\n..\r\nbye") || f.authClear || len(f.authPlain) != 1 || !strings.Contains(f.authPlain[0], "secret-pw") {
			t.Fatalf("data=%q auth=%q clear=%v", f.data, f.authPlain, f.authClear)
		}
	})
	t.Run("implicit tls", func(t *testing.T) {
		f := newFakeSMTP(t, true, false)
		s := &SMTP{Host: "127.0.0.1", Port: f.port(), Mode: "tls", From: from, TLSConfig: trustOf(f.tlsConf.Certificates[0])}
		if err := s.Send(ctx, msg); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("untrusted certificate", func(t *testing.T) {
		f := newFakeSMTP(t, false, true)
		s := &SMTP{Host: "127.0.0.1", Port: f.port(), Mode: "starttls", Username: "u", Password: "secret-pw", From: from}
		if err := s.Send(ctx, msg); err == nil {
			t.Fatal("self-signed certificate accepted")
		}
		if len(f.authPlain) != 0 {
			t.Fatal("password sent")
		}
	})
	t.Run("no starttls offered", func(t *testing.T) {
		f := newFakeSMTP(t, false, false)
		s := &SMTP{Host: "127.0.0.1", Port: f.port(), Mode: "starttls", Username: "u", Password: "secret-pw", From: from}
		err := s.Send(ctx, msg)
		var e *Error
		if !errors.As(err, &e) || e.Stage != "starttls" {
			t.Fatalf("err = %v", err)
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		if len(f.authPlain) != 0 || len(f.data) != 0 {
			t.Fatal("sent without TLS")
		}
	})
	t.Run("permanent rejection", func(t *testing.T) {
		f := newFakeSMTP(t, false, false)
		f.rcptCode = "550"
		s := &SMTP{Host: "127.0.0.1", Port: f.port(), Mode: "none", From: from}
		err := s.Send(ctx, msg)
		if !Permanent(err) || strings.Contains(err.Error(), "alice") {
			t.Fatalf("err = %v (permanent %v)", err, Permanent(err))
		}
		f.rcptCode = "451"
		if err := s.Send(ctx, msg); err == nil || Permanent(err) {
			t.Fatalf("4xx: %v", err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		ln, _ := net.Listen("tcp", "127.0.0.1:0")
		defer ln.Close()
		go func() {
			c, err := ln.Accept()
			if err == nil {
				defer c.Close()
				time.Sleep(2 * time.Second) // never greets
			}
		}()
		s := &SMTP{Host: "127.0.0.1", Port: ln.Addr().(*net.TCPAddr).Port, Mode: "none", From: from, Timeout: 200 * time.Millisecond}
		start := time.Now()
		if err := s.Send(ctx, msg); err == nil || time.Since(start) > 1500*time.Millisecond {
			t.Fatalf("err=%v after %v", err, time.Since(start))
		}
	})
}

type fakeSender struct {
	mu   sync.Mutex
	sent []Message
	err  error
}

func (f *fakeSender) Send(_ context.Context, m Message) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.sent = append(f.sent, m)
	return nil
}

func TestDispatcher(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, "sqlite", "file:"+filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	st.Mail = &store.MailPolicy{Kinds: map[string]bool{store.MailApproval: true, store.MailShare: true, store.MailInvite: true, store.MailScheduleFailed: true}, MaxPerUserHour: 50}
	owner := &store.User{Email: "owner@example.com", Role: "operator"}
	reader := &store.User{Email: "reader@example.com", Role: "operator"}
	for _, u := range []*store.User{owner, reader} {
		if err := st.CreateUser(ctx, u); err != nil {
			t.Fatal(err)
		}
	}
	sess := &store.Session{UserID: owner.ID, Model: "m", Title: "TOP-SECRET-TITLE"}
	if err := st.CreateSession(ctx, sess); err != nil {
		t.Fatal(err)
	}
	clock := time.Now()
	fs := &fakeSender{}
	d := &Dispatcher{Store: st, Sender: fs, BaseURL: "https://h.example.com", Now: func() time.Time { return clock }}

	if err := st.AddShare(ctx, sess.ID, reader.ID, owner.ID); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateApproval(ctx, &store.Approval{SessionID: sess.ID, ToolName: "bash", ToolInput: json.RawMessage(`{"cmd":"TOP-SECRET-INPUT"}`), Subject: "TOP-SECRET-SUBJECT"}); err != nil {
		t.Fatal(err)
	}
	clock = time.Now()
	d.Tick(ctx)
	if len(fs.sent) != 1 || fs.sent[0].To != reader.Email || fs.sent[0].Subject != "A session was shared with you" {
		t.Fatalf("first tick: %+v", fs.sent)
	}
	clock = clock.Add(3 * time.Minute) // the approval mail's delay has passed
	d.Tick(ctx)
	if len(fs.sent) != 2 || fs.sent[1].To != owner.Email || !strings.Contains(fs.sent[1].Body, "#/s/"+sess.ID) {
		t.Fatalf("approval: %+v", fs.sent)
	}
	for _, m := range fs.sent {
		if strings.Contains(m.Subject+m.Body, "TOP-SECRET") {
			t.Fatalf("user content in email: %+v", m)
		}
	}

	// Temporary failures back off and retry; then it is delivered.
	if err := st.AddShare(ctx, sess.ID, owner.ID, owner.ID); err != nil { // owner shares with self: just a second mail
		t.Fatal(err)
	}
	fs.err = &Error{Stage: "connect"}
	d.Tick(ctx)
	fs.err = nil
	d.Tick(ctx)
	if len(fs.sent) != 2 {
		t.Fatal("retried before backoff")
	}
	clock = clock.Add(2 * time.Minute)
	d.Tick(ctx)
	if len(fs.sent) != 3 {
		t.Fatalf("not retried: %d", len(fs.sent))
	}

	// Permanent failures stop at once.
	other := &store.User{Email: "x@example.com", Role: "viewer"}
	_ = st.CreateUser(ctx, other)
	st.EnqueueMail(ctx, other.ID, store.MailInvite, other.ID)
	fs.err = &Error{Stage: "rcpt to", Code: 550}
	d.Tick(ctx)
	fs.err = nil
	clock = clock.Add(2 * time.Hour)
	d.Tick(ctx)
	if c, _ := st.MailCounts(ctx); c[store.MailFailed] != 1 || len(fs.sent) != 3 {
		t.Fatalf("permanent failure: %v sent=%d", c, len(fs.sent))
	}

	// Skipped: user disabled, opted out after queueing, kind turned off.
	dis := &store.User{Email: "dis@example.com", Role: "viewer"}
	_ = st.CreateUser(ctx, dis)
	st.EnqueueMail(ctx, dis.ID, store.MailInvite, dis.ID)
	dis.Disabled = true
	_ = st.UpdateUser(ctx, dis)
	sess2 := &store.Session{UserID: owner.ID, Model: "m"}
	_ = st.CreateSession(ctx, sess2)
	_ = st.AddShare(ctx, sess2.ID, reader.ID, owner.ID)
	_ = st.SetMailOptOut(ctx, reader.ID, store.MailShare, true)
	sess3 := &store.Session{UserID: owner.ID, Model: "m"}
	_ = st.CreateSession(ctx, sess3)
	_ = st.AddShare(ctx, sess3.ID, other.ID, owner.ID)
	d.Enabled = func(k string) bool { return k != store.MailShare }
	d.Tick(ctx)
	if c, _ := st.MailCounts(ctx); c[store.MailSkipped] != 3 || len(fs.sent) != 3 {
		t.Fatalf("skips: %v sent=%d", c, len(fs.sent))
	}
}
