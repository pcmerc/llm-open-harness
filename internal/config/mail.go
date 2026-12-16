package config

import (
	"fmt"
	"net"
	"net/mail"
	"net/url"
	"slices"
	"strings"
)

// MailEvents are the notifications the server can send by email. Users can
// turn off each one except "invite" and "security" for themselves.
var MailEvents = []string{"invite", "approval", "schedule_failed", "share", "chat_share", "security"}

// Mail sends notification emails through an SMTP server. It is off unless
// smtp_host is set. Emails carry only the kind of event and a link back to
// the server (server.public_url); never prompts, titles, tool input or errors.
type Mail struct {
	SMTPHost string `yaml:"smtp_host"`
	SMTPPort int    `yaml:"smtp_port"` // default 587 (starttls) or 465 (tls)
	// TLS is how the connection is protected: starttls (default; the server
	// must offer STARTTLS), tls (implicit TLS, usually port 465) or none.
	// none is allowed only for an SMTP relay on a loopback address.
	TLS string `yaml:"tls"`
	// Username and PasswordEnv authenticate with SMTP AUTH PLAIN, which is
	// only ever sent over TLS (or to a loopback relay).
	Username    string `yaml:"username"`
	PasswordEnv string `yaml:"password_env"`
	// From is the sender, e.g. "LLM Open Harness <harness@example.com>".
	From string `yaml:"from"`
	// Events limits which notifications are sent. Default: all of MailEvents.
	Events []string `yaml:"events"`
	// MaxPerUserHour caps the emails one user gets in an hour. Default 20.
	MaxPerUserHour int `yaml:"max_per_user_hour"`
}

// Enabled reports whether email is configured.
func (m Mail) Enabled() bool { return m.SMTPHost != "" }

// EventEnabled reports whether the server sends this kind of email.
func (m Mail) EventEnabled(kind string) bool {
	return m.Enabled() && slices.Contains(m.Events, kind)
}

func (m *Mail) applyDefaults() {
	if !m.Enabled() {
		return
	}
	if m.TLS == "" {
		m.TLS = "starttls"
	}
	if m.SMTPPort == 0 {
		m.SMTPPort = 587
		if m.TLS == "tls" {
			m.SMTPPort = 465
		}
	}
	if m.Events == nil {
		m.Events = slices.Clone(MailEvents)
	}
	if m.MaxPerUserHour == 0 {
		m.MaxPerUserHour = 20
	}
}

func (c *Config) validateMail() error {
	m := c.Mail
	if !m.Enabled() {
		if m.SMTPPort != 0 || m.TLS != "" || m.Username != "" || m.PasswordEnv != "" || m.From != "" || len(m.Events) > 0 || m.MaxPerUserHour != 0 {
			return fmt.Errorf("config: mail settings need mail.smtp_host")
		}
		return nil
	}
	bad := func(f string, a ...any) error { return fmt.Errorf("config: mail: "+f, a...) }
	if strings.ContainsAny(m.SMTPHost, " \t\r\n\x00/@[]") || (strings.Contains(m.SMTPHost, ":") && net.ParseIP(m.SMTPHost) == nil) {
		return bad("smtp_host must be a host name or IP address")
	}
	if m.SMTPPort < 1 || m.SMTPPort > 65535 {
		return bad("smtp_port must be 1-65535")
	}
	switch m.TLS {
	case "starttls", "tls":
	case "none":
		if !loopbackHost(m.SMTPHost) {
			return bad("tls: none is only allowed for an SMTP relay on a loopback address; use starttls or tls")
		}
	default:
		return bad("tls must be starttls, tls or none")
	}
	if (m.Username == "") != (m.PasswordEnv == "") {
		return bad("username and password_env must be set together")
	}
	if strings.ContainsAny(m.Username, "\r\n\x00") {
		return bad("username contains a line break")
	}
	if strings.ContainsAny(m.From, "\r\n\x00") {
		return bad("from contains a line break")
	}
	if _, err := mail.ParseAddress(m.From); err != nil {
		return bad("from must be an email address, optionally with a name: %v", err)
	}
	for _, e := range m.Events {
		if !slices.Contains(MailEvents, e) {
			return bad("unknown event %q (known: %s)", e, strings.Join(MailEvents, ", "))
		}
	}
	if m.MaxPerUserHour < 1 || m.MaxPerUserHour > 1000 {
		return bad("max_per_user_hour must be 1-1000")
	}
	// Emails link back to the server, so its address must be known and
	// must not send people to a plain-http page on another host.
	u, err := url.Parse(c.Server.PublicURL)
	if c.Server.PublicURL == "" || err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return bad("server.public_url must be set to the server's address (e.g. https://harness.example.com) for links in emails")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !loopbackHost(u.Hostname())) {
		return bad("server.public_url must be https for links in emails (plain http only on loopback)")
	}
	return nil
}
