package bedrock

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// Credentials are AWS static or temporary credentials.
type Credentials struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
}

// sigV4Signer is an HTTPDoer that signs requests with AWS Signature V4.
type sigV4Signer struct {
	creds   Credentials
	region  string
	service string
	next    interface {
		Do(*http.Request) (*http.Response, error)
	}
	now func() time.Time
}

func hmacSHA256(key []byte, data string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(data))
	return h.Sum(nil)
}

func sha256Hex(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

// uriEncode implements AWS's RFC 3986 encoding (unreserved chars kept).
func uriEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' || (c == '/' && !encodeSlash) {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func (s *sigV4Signer) Do(req *http.Request) (*http.Response, error) {
	var body []byte
	if req.Body != nil {
		var err error
		body, err = io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		req.Body.Close()
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	amzDate := now.Format("20060102T150405Z")
	date := now.Format("20060102")
	payloadHash := sha256Hex(body)

	req.Header.Set("X-Amz-Date", amzDate)
	if s.creds.SessionToken != "" {
		req.Header.Set("X-Amz-Security-Token", s.creds.SessionToken)
	}
	req.Header.Set("Host", req.URL.Host)

	// Canonical URI: non-S3 services double-encode the already-escaped path.
	canonicalURI := uriEncode(req.URL.EscapedPath(), false)
	if canonicalURI == "" {
		canonicalURI = "/"
	}

	// Canonical query.
	q := req.URL.Query()
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var qparts []string
	for _, k := range keys {
		vs := q[k]
		sort.Strings(vs)
		for _, v := range vs {
			qparts = append(qparts, uriEncode(k, true)+"="+uriEncode(v, true))
		}
	}

	// Canonical headers: sign host, content-type, and all x-amz-* headers.
	signed := []string{"host"}
	hdrVals := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if lk == "content-type" || strings.HasPrefix(lk, "x-amz-") {
			signed = append(signed, lk)
			hdrVals[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	sort.Strings(signed)
	var ch strings.Builder
	for _, k := range signed {
		ch.WriteString(k + ":" + hdrVals[k] + "\n")
	}
	signedHeaders := strings.Join(signed, ";")

	canonicalRequest := strings.Join([]string{
		req.Method, canonicalURI, strings.Join(qparts, "&"), ch.String(), signedHeaders, payloadHash,
	}, "\n")
	scope := date + "/" + s.region + "/" + s.service + "/aws4_request"
	stringToSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + sha256Hex([]byte(canonicalRequest))

	k := hmacSHA256([]byte("AWS4"+s.creds.SecretAccessKey), date)
	k = hmacSHA256(k, s.region)
	k = hmacSHA256(k, s.service)
	k = hmacSHA256(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA256(k, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf("AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		s.creds.AccessKeyID, scope, signedHeaders, sig))
	return s.next.Do(req)
}
