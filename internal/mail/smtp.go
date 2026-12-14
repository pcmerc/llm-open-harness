package mail

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"strconv"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// Sender delivers one message.
type Sender interface {
	Send(ctx context.Context, m Message) error
}

// SMTP sends through an SMTP server. TLS is required unless the server is a
// loopback relay configured with tls: none; with starttls, a server that
// does not offer STARTTLS is refused rather than used in the clear.
type SMTP struct {
	Host     string
	Port     int
	Mode     string // starttls | tls | none
	Username string
	Password string
	From     *mail.Address
	HELO     string        // name sent in EHLO; default "localhost"
	Timeout  time.Duration // whole conversation; default 60s
	// TLSConfig overrides certificate checks (tests only). The server's
	// certificate is otherwise verified against the system roots.
	TLSConfig *tls.Config
}

// NewSMTP builds a sender from configuration.
func NewSMTP(c config.Mail, helo string) (*SMTP, error) {
	from, err := mail.ParseAddress(c.From)
	if err != nil {
		return nil, fmt.Errorf("mail.from: %w", err)
	}
	s := &SMTP{Host: c.SMTPHost, Port: c.SMTPPort, Mode: c.TLS, Username: c.Username, From: from, HELO: helo}
	if c.Username != "" {
		s.Password = config.Secret(c.PasswordEnv)
		if s.Password == "" {
			return nil, fmt.Errorf("mail: the variable named by mail.password_env is empty")
		}
	}
	return s, nil
}

// Error is a failed send. Stage says where it failed; Code is the SMTP
// reply code when the server answered with an error (0 otherwise). Its text
// never includes the server's reply, which can echo the recipient address.
type Error struct {
	Stage string
	Code  int
	err   error
}

func (e *Error) Error() string {
	if e.Code != 0 {
		return "smtp " + e.Stage + ": server replied " + strconv.Itoa(e.Code)
	}
	return "smtp " + e.Stage + " failed"
}

func (e *Error) Unwrap() error { return e.err }

// Permanent reports whether retrying cannot help: a 5xx reply or an
// unusable address.
func Permanent(err error) bool {
	if errors.Is(err, ErrBadAddress) {
		return true
	}
	var e *Error
	return errors.As(err, &e) && e.Code >= 500 && e.Code < 600
}

func wrap(stage string, err error) error {
	if err == nil {
		return nil
	}
	e := &Error{Stage: stage, err: err}
	var tp *textproto.Error
	if errors.As(err, &tp) {
		e.Code = tp.Code
	}
	return e
}

func (s *SMTP) tlsConfig() *tls.Config {
	if s.TLSConfig != nil {
		c := s.TLSConfig.Clone()
		if c.ServerName == "" {
			c.ServerName = s.Host
		}
		return c
	}
	return &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12}
}

// Send delivers m. It does not retry.
func (s *SMTP) Send(ctx context.Context, m Message) error {
	msg, err := build(s.From, m, time.Now())
	if err != nil {
		return err
	}
	timeout := s.Timeout
	if timeout <= 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return wrap("connect", err)
	}
	defer conn.Close()
	deadline, _ := ctx.Deadline()
	_ = conn.SetDeadline(deadline)
	stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Now()) })
	defer stop()

	if s.Mode == "tls" {
		tc := tls.Client(conn, s.tlsConfig())
		if err := tc.HandshakeContext(ctx); err != nil {
			return wrap("tls", err)
		}
		conn = tc
	}
	c, err := smtp.NewClient(conn, s.Host)
	if err != nil {
		return wrap("greeting", err)
	}
	defer c.Close()
	helo := s.HELO
	if helo == "" {
		helo = "localhost"
	}
	if err := c.Hello(helo); err != nil {
		return wrap("hello", err)
	}
	if s.Mode == "starttls" {
		if ok, _ := c.Extension("STARTTLS"); !ok {
			return &Error{Stage: "starttls", err: errors.New("server does not offer STARTTLS")}
		}
		if err := c.StartTLS(s.tlsConfig()); err != nil {
			return wrap("starttls", err)
		}
	}
	if s.Username != "" {
		// PlainAuth itself refuses to send the password without TLS,
		// except to localhost.
		if err := c.Auth(smtp.PlainAuth("", s.Username, s.Password, s.Host)); err != nil {
			return wrap("auth", err)
		}
	}
	if err := c.Mail(s.From.Address); err != nil {
		return wrap("mail from", err)
	}
	if err := c.Rcpt(m.To); err != nil {
		return wrap("rcpt to", err)
	}
	w, err := c.Data()
	if err != nil {
		return wrap("data", err)
	}
	if _, err := w.Write(msg); err != nil {
		return wrap("data", err)
	}
	if err := w.Close(); err != nil {
		return wrap("data", err)
	}
	_ = c.Quit()
	return nil
}
