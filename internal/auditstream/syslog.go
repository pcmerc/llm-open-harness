package auditstream

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// syslogSink sends RFC 5424 messages over TLS (RFC 5425), framed with
// octet counting. The message is the event as JSON; MSGID is the action.
// The connection is kept open and reopened after an error.
type syslogSink struct {
	addr    string
	tls     *tls.Config
	pri     int
	host    string
	app     string
	procID  string
	timeout time.Duration
	mu      sync.Mutex
	conn    net.Conn
}

func newSyslog(c config.AuditStream) (*syslogSink, error) {
	host, _, _ := net.SplitHostPort(c.Address)
	s := &syslogSink{addr: c.Address, app: c.AppName, timeout: c.Timeout, procID: strconv.Itoa(os.Getpid()),
		pri: config.SyslogFacility(c.Facility)*8 + 5} // severity: notice
	if !c.InsecureTCP {
		tc, err := tlsConfig(c, host)
		if err != nil {
			return nil, err
		}
		s.tls = tc
	}
	h, _ := os.Hostname()
	s.host = printable(h, 255)
	if s.host == "" {
		s.host = "-"
	}
	return s, nil
}

// printable keeps RFC 5424 PRINTUSASCII (33-126), at most n bytes.
func printable(v string, n int) string {
	var b strings.Builder
	for i := 0; i < len(v) && b.Len() < n; i++ {
		if c := v[i]; c >= 33 && c <= 126 {
			b.WriteByte(c)
		}
	}
	return b.String()
}

func (s *syslogSink) message(e Event) []byte {
	msgID := printable(e.Action, 32)
	if msgID == "" {
		msgID = "-"
	}
	body, _ := json.Marshal(e)
	var m bytes.Buffer
	m.WriteString("<" + strconv.Itoa(s.pri) + ">1 ")
	m.WriteString(e.Time.UTC().Format("2006-01-02T15:04:05.000Z") + " ")
	m.WriteString(s.host + " " + s.app + " " + s.procID + " " + msgID + " - ")
	m.Write(body)
	return append([]byte(strconv.Itoa(m.Len())+" "), m.Bytes()...)
}

func (s *syslogSink) dial(ctx context.Context) (net.Conn, error) {
	d := &net.Dialer{Timeout: s.timeout}
	if s.tls == nil {
		return d.DialContext(ctx, "tcp", s.addr)
	}
	td := &tls.Dialer{NetDialer: d, Config: s.tls}
	return td.DialContext(ctx, "tcp", s.addr)
}

func (s *syslogSink) Send(ctx context.Context, events []Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn == nil {
		c, err := s.dial(ctx)
		if err != nil {
			return err
		}
		s.conn = c
	}
	var buf bytes.Buffer
	for _, e := range events {
		buf.Write(s.message(e))
	}
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(s.timeout)
	}
	_ = s.conn.SetWriteDeadline(deadline)
	if _, err := s.conn.Write(buf.Bytes()); err != nil {
		s.conn.Close()
		s.conn = nil
		return err
	}
	return nil
}

func (s *syslogSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conn != nil {
		err := s.conn.Close()
		s.conn = nil
		return err
	}
	return nil
}
