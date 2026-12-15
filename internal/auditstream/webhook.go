package auditstream

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// webhook POSTs batches of events over HTTPS.
//
// Each request carries X-Harness-Timestamp (Unix seconds) and, with
// secret_env, X-Harness-Signature: sha256=<hex HMAC-SHA256 of
// "<timestamp>.<body>">, so the receiver can reject forged or replayed
// requests. Redirects are not followed: the token and signature go only
// to the configured URL.
type webhook struct {
	url, format   string
	header, token string
	secret        []byte
	client        *http.Client
}

type httpError struct{ status int }

func (e *httpError) Error() string { return fmt.Sprintf("HTTP %d", e.status) }

var errRedirect = errors.New("redirect not followed")

func newWebhook(c config.AuditStream) (*webhook, error) {
	u, err := url.Parse(c.URL)
	if err != nil {
		return nil, err
	}
	tok, err := secret(c.TokenEnv, "token_env")
	if err != nil {
		return nil, err
	}
	sec, err := secret(c.SecretEnv, "secret_env")
	if err != nil {
		return nil, err
	}
	tc, err := tlsConfig(c, u.Hostname())
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tc
	w := &webhook{url: c.URL, format: c.Format, header: c.TokenHeader, secret: []byte(sec),
		client: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return errRedirect }}}
	if tok != "" {
		w.token = tok
		if c.TokenPrefix != "" {
			w.token = c.TokenPrefix + " " + tok
		}
	}
	return w, nil
}

// body encodes a batch in the configured format.
func (w *webhook) body(events []Event) ([]byte, string) {
	var b bytes.Buffer
	switch w.format {
	case "ndjson":
		for _, e := range events {
			line, _ := json.Marshal(e)
			b.Write(line)
			b.WriteByte('\n')
		}
		return b.Bytes(), "application/x-ndjson"
	case "splunk":
		// Splunk HTTP Event Collector: concatenated event objects.
		for _, e := range events {
			line, _ := json.Marshal(map[string]any{"time": float64(e.Time.UnixMilli()) / 1000, "host": e.Host,
				"source": "llm-open-harness", "sourcetype": "llm-open-harness:audit", "event": e})
			b.Write(line)
			b.WriteByte('\n')
		}
		return b.Bytes(), "application/json"
	}
	out, _ := json.Marshal(map[string]any{"events": events})
	return out, "application/json"
}

func (w *webhook) Send(ctx context.Context, events []Event) error {
	body, ctype := w.body(events)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	req.Header.Set("Content-Type", ctype)
	req.Header.Set("User-Agent", "llm-open-harness-audit/1")
	req.Header.Set("X-Harness-Timestamp", ts)
	if len(w.secret) > 0 {
		m := hmac.New(sha256.New, w.secret)
		m.Write([]byte(ts + "."))
		m.Write(body)
		req.Header.Set("X-Harness-Signature", "sha256="+hex.EncodeToString(m.Sum(nil)))
	}
	if w.token != "" {
		req.Header.Set(w.header, w.token)
	}
	resp, err := w.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &httpError{resp.StatusCode}
	}
	return nil
}

func (w *webhook) Close() error {
	w.client.CloseIdleConnections()
	return nil
}
