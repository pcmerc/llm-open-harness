package docs

// Emails (.eml): who, when and the subject, the text of the message (its
// plain text, or its HTML as text), and the text of attached documents this
// package reads (one level deep; nested emails aren't opened). Attachments
// it can't read are listed by name.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"mime/quotedprintable"
	"net/mail"
	"strings"
)

const maxEmailParts = 100

func extractEmail(ctx context.Context, data []byte) (Result, error) {
	msg, err := mail.ReadMessage(bytes.NewReader(data))
	if err != nil {
		return Result{}, errors.New("this doesn't look like an email")
	}
	dec := new(mime.WordDecoder)
	header := func(k string) string {
		v := msg.Header.Get(k)
		if d, err := dec.DecodeHeader(v); err == nil {
			return d
		}
		return v
	}
	var sb strings.Builder
	for _, k := range []string{"From", "To", "Cc", "Date", "Subject"} {
		if v := strings.TrimSpace(header(k)); v != "" {
			fmt.Fprintf(&sb, "%s: %s\n", k, v)
		}
	}
	sb.WriteString("\n")
	w := &emailWalker{ctx: ctx}
	w.part(msg.Header.Get("Content-Type"), msg.Header.Get("Content-Transfer-Encoding"), "", msg.Body, 0)
	body := w.plain
	if strings.TrimSpace(body) == "" {
		body = w.html
	}
	sb.WriteString(strings.TrimSpace(body))
	for _, a := range w.attached {
		fmt.Fprintf(&sb, "%s\nAttachment: %s\n\n%s", PageBreak, a.name, a.text)
	}
	if len(w.skipped) > 0 {
		fmt.Fprintf(&sb, "\n\nOther attachments (not read): %s", strings.Join(w.skipped, ", "))
	}
	return Result{Kind: "eml", Text: sb.String(), Pages: 1 + len(w.attached)}, nil
}

type emailWalker struct {
	ctx         context.Context
	plain, html string
	attached    []struct{ name, text string }
	skipped     []string
	parts       int
}

func (w *emailWalker) part(ctype, enc, disp string, r io.Reader, depth int) {
	w.parts++
	if w.parts > maxEmailParts || depth > 5 {
		return
	}
	media, params, err := mime.ParseMediaType(ctype)
	if err != nil {
		media = "text/plain"
	}
	if strings.HasPrefix(media, "multipart/") {
		mr := multipart.NewReader(r, params["boundary"])
		for {
			p, err := mr.NextRawPart()
			if err != nil {
				return
			}
			w.part(p.Header.Get("Content-Type"), p.Header.Get("Content-Transfer-Encoding"), p.Header.Get("Content-Disposition"), p, depth+1)
		}
	}
	body, err := io.ReadAll(io.LimitReader(decodeTransfer(enc, r), MaxFile+1))
	if err != nil || len(body) > MaxFile {
		return
	}
	_, dparams, _ := mime.ParseMediaType(disp)
	name := dparams["filename"]
	if name == "" {
		name = params["name"]
	}
	if d, err := new(mime.WordDecoder).DecodeHeader(name); err == nil {
		name = d
	}
	attachment := name != "" || strings.HasPrefix(strings.ToLower(disp), "attachment")
	switch {
	case !attachment && media == "text/plain":
		if t, err := decodeText(body); err == nil {
			w.plain += t + "\n"
		}
	case !attachment && media == "text/html":
		if t, err := decodeText(body); err == nil {
			w.html += htmlText(t) + "\n"
		}
	case attachment && depth <= 3:
		if name == "" {
			name = "attachment"
		}
		ext := strings.ToLower(strings.TrimPrefix(fileExt(name), "."))
		if ext == "eml" || media == "message/rfc822" {
			w.skipped = append(w.skipped, name)
			return
		}
		r, err := ExtractLoose(w.ctx, name, body)
		if err != nil || strings.TrimSpace(strings.ReplaceAll(r.Text, PageBreak, "")) == "" {
			w.skipped = append(w.skipped, name)
			return
		}
		w.attached = append(w.attached, struct{ name, text string }{name, r.Text})
	}
}

func decodeTransfer(enc string, r io.Reader) io.Reader {
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "base64":
		return base64.NewDecoder(base64.StdEncoding, &stripSpaces{r: r})
	case "quoted-printable":
		return quotedprintable.NewReader(r)
	}
	return r
}

// stripSpaces drops line breaks and spaces, which base64 in emails has.
type stripSpaces struct{ r io.Reader }

func (s *stripSpaces) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	j := 0
	for _, c := range p[:n] {
		if c != '\r' && c != '\n' && c != ' ' && c != '\t' {
			p[j] = c
			j++
		}
	}
	if j == 0 && err == nil && n > 0 {
		return s.Read(p)
	}
	return j, err
}

func fileExt(name string) string {
	if i := strings.LastIndexByte(name, '.'); i >= 0 {
		return name[i:]
	}
	return ""
}
