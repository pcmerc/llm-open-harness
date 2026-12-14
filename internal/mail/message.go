// Package mail sends notification emails over SMTP. Messages are plain
// text, built only from fixed wording and links back to the server, so
// nothing a user or model wrote ever ends up in an email.
package mail

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"strings"
	"time"
)

// Message is one email to one recipient.
type Message struct {
	To      string // bare address, e.g. alice@example.com
	Subject string
	Body    string // plain text, "\n" line endings
}

// ErrBadAddress means a recipient cannot be used. It is permanent.
var ErrBadAddress = errors.New("mail: unusable recipient address")

// checkAddress accepts only a bare address that parses to itself, so no
// display name, comment, group or line break can reach a header or an SMTP
// command.
func checkAddress(addr string) (string, error) {
	if addr == "" || len(addr) > 320 || strings.ContainsAny(addr, "\r\n\x00<>,;\" ") {
		return "", ErrBadAddress
	}
	a, err := mail.ParseAddress(addr)
	if err != nil || a.Name != "" || a.Address != addr {
		return "", ErrBadAddress
	}
	return a.Address, nil
}

// build renders the RFC 5322 message with CRLF line endings.
func build(from *mail.Address, m Message, at time.Time) ([]byte, error) {
	to, err := checkAddress(m.To)
	if err != nil {
		return nil, err
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return nil, errors.New("mail: subject contains a line break")
	}
	domain := "localhost"
	if i := strings.LastIndexByte(from.Address, '@'); i >= 0 {
		domain = from.Address[i+1:]
	}
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return nil, err
	}
	var b bytes.Buffer
	h := func(k, v string) { fmt.Fprintf(&b, "%s: %s\r\n", k, v) }
	h("From", from.String()) // String() encodes a non-ASCII name
	h("To", "<"+to+">")
	h("Subject", mime.QEncoding.Encode("utf-8", m.Subject))
	h("Date", at.UTC().Format(time.RFC1123Z))
	h("Message-ID", "<"+hex.EncodeToString(id)+"@"+domain+">")
	h("MIME-Version", "1.0")
	h("Content-Type", `text/plain; charset="utf-8"`)
	h("Content-Transfer-Encoding", "quoted-printable")
	// RFC 3834: automatic mail; out-of-office replies should not answer it.
	h("Auto-Submitted", "auto-generated")
	h("X-Auto-Response-Suppress", "All")
	b.WriteString("\r\n")
	qp := quotedprintable.NewWriter(&b)
	body := strings.ReplaceAll(strings.ReplaceAll(m.Body, "\r\n", "\n"), "\n", "\r\n")
	if _, err := qp.Write([]byte(body)); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}
