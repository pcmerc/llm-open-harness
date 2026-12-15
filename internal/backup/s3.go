package backup

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// S3 stores backups in an S3-compatible bucket. Uploads are multipart, so
// a backup of any size streams through a bounded buffer; a failed upload
// is aborted and leaves nothing behind.
type S3 struct {
	Bucket, Prefix, Region string
	endpoint               *url.URL
	pathStyle              bool
	access, secret, token  string
	client                 *http.Client
	now                    func() time.Time
	// partSize is the first parts' size; tests make it small.
	partSize int
}

// NewS3 builds the target from configuration; credentials come from the
// named environment variables.
func NewS3(c config.BackupS3) (*S3, error) {
	s := &S3{Bucket: c.Bucket, Prefix: strings.Trim(c.Prefix, "/"), Region: c.Region, pathStyle: c.PathStyle,
		client: &http.Client{Timeout: 10 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		now:    time.Now, partSize: 16 << 20}
	if s.Region == "" {
		s.Region = "us-east-1"
	}
	ep := c.Endpoint
	if ep == "" {
		ep = "https://s3." + s.Region + ".amazonaws.com"
	}
	u, err := url.Parse(ep)
	if err != nil || u.Host == "" {
		return nil, errors.New("backup.s3.endpoint is not a valid URL")
	}
	s.endpoint = &url.URL{Scheme: u.Scheme, Host: u.Host}
	for _, x := range []struct {
		env, field string
		p          *string
		req        bool
	}{{c.AccessKeyEnv, "access_key_env", &s.access, true}, {c.SecretKeyEnv, "secret_key_env", &s.secret, true}, {c.SessionTokenEnv, "session_token_env", &s.token, false}} {
		if x.env == "" {
			continue
		}
		*x.p = os.Getenv(x.env)
		if *x.p == "" && x.req {
			return nil, fmt.Errorf("backup: the variable named by backup.s3.%s is empty", x.field)
		}
	}
	return s, nil
}

func (s *S3) String() string {
	if s.Prefix == "" {
		return "s3://" + s.Bucket
	}
	return "s3://" + s.Bucket + "/" + s.Prefix
}

func (s *S3) key(name string) string {
	if s.Prefix == "" {
		return name
	}
	return s.Prefix + "/" + name
}

// objectURL addresses a key (or the bucket, for key "") with query q.
func (s *S3) objectURL(key string, q url.Values) *url.URL {
	u := *s.endpoint
	if s.pathStyle {
		u.Path = "/" + s.Bucket + "/" + key
	} else {
		u.Host = s.Bucket + "." + u.Host
		u.Path = "/" + key
	}
	u.RawPath = encodePath(u.Path)
	u.RawQuery = canonicalQuery(q)
	return &u
}

// s3Error is an S3 refusal: its status and error code, never its message
// (which can echo request details).
type s3Error struct {
	Status int
	Code   string
}

func (e *s3Error) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("S3 answered HTTP %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("S3 answered HTTP %d", e.Status)
}

func (s *S3) do(ctx context.Context, method, key string, q url.Values, body []byte, hdr http.Header) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.objectURL(key, q).String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.ContentLength = int64(len(body))
	for k, v := range hdr {
		req.Header[k] = v
	}
	sum := sha256.Sum256(body)
	s.sign(req, hex.EncodeToString(sum[:]), s.now())
	resp, err := s.client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		var e struct{ Code string }
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		_ = xml.Unmarshal(b, &e)
		code := e.Code
		if len(code) > 64 || strings.ContainsFunc(code, func(r rune) bool { return r < 'A' || r > 'z' }) {
			code = ""
		}
		return nil, &s3Error{resp.StatusCode, code}
	}
	return resp, nil
}

func drain(resp *http.Response) {
	io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
}

func (s *S3) Put(ctx context.Context, name string, r io.Reader) (int64, error) {
	if !ValidName(name) {
		return 0, errors.New("backup: invalid name")
	}
	key := s.key(name)
	buf := make([]byte, s.partSize)
	n, err := io.ReadFull(r, buf)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		// Small enough for one request.
		resp, err := s.do(ctx, "PUT", key, nil, buf[:n], http.Header{"Content-Type": {"application/octet-stream"}})
		if err != nil {
			return 0, err
		}
		drain(resp)
		return int64(n), nil
	}
	if err != nil {
		return 0, err
	}
	resp, err := s.do(ctx, "POST", key, url.Values{"uploads": {""}}, nil, http.Header{"Content-Type": {"application/octet-stream"}})
	if err != nil {
		return 0, err
	}
	var start struct{ UploadId string }
	err = xml.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&start)
	drain(resp)
	if err != nil || start.UploadId == "" {
		return 0, errors.New("S3 didn't start the upload")
	}
	abort := func() {
		if resp, err := s.do(context.WithoutCancel(ctx), "DELETE", key, url.Values{"uploadId": {start.UploadId}}, nil, nil); err == nil {
			drain(resp)
		}
	}
	type part struct {
		PartNumber int
		ETag       string
	}
	var parts []part
	var total int64
	for num := 1; ; num++ {
		if num > 10000 {
			abort()
			return 0, errors.New("backup: too large for S3 (more than 10,000 parts)")
		}
		resp, err := s.do(ctx, "PUT", key, url.Values{"partNumber": {strconv.Itoa(num)}, "uploadId": {start.UploadId}}, buf[:n], nil)
		if err != nil {
			abort()
			return 0, err
		}
		parts = append(parts, part{num, resp.Header.Get("ETag")})
		drain(resp)
		total += int64(n)
		// Parts grow so the 10,000-part limit allows very large backups.
		if want := s.partSize * (1 + num/1000); len(buf) < want {
			buf = make([]byte, want)
		}
		n, err = io.ReadFull(r, buf)
		if err == io.EOF {
			break
		}
		if err != nil && err != io.ErrUnexpectedEOF {
			abort()
			return 0, err
		}
		if n == 0 {
			break
		}
	}
	var body bytes.Buffer
	body.WriteString("<CompleteMultipartUpload>")
	for _, p := range parts {
		fmt.Fprintf(&body, "<Part><PartNumber>%d</PartNumber><ETag>", p.PartNumber)
		xml.EscapeText(&body, []byte(p.ETag))
		body.WriteString("</ETag></Part>")
	}
	body.WriteString("</CompleteMultipartUpload>")
	resp, err = s.do(ctx, "POST", key, url.Values{"uploadId": {start.UploadId}}, body.Bytes(), http.Header{"Content-Type": {"application/xml"}})
	if err != nil {
		abort()
		return 0, err
	}
	// S3 can report a failed completion inside a 200 answer.
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	var e struct {
		XMLName xml.Name
		Code    string
	}
	if xml.Unmarshal(b, &e) == nil && e.XMLName.Local == "Error" {
		abort()
		return 0, &s3Error{200, e.Code}
	}
	return total, nil
}

func (s *S3) List(ctx context.Context) ([]Object, error) {
	out := []Object{}
	prefix := ""
	if s.Prefix != "" {
		prefix = s.Prefix + "/"
	}
	token := ""
	for range 1000 {
		q := url.Values{"list-type": {"2"}, "prefix": {prefix}}
		if token != "" {
			q.Set("continuation-token", token)
		}
		resp, err := s.do(ctx, "GET", "", q, nil, nil)
		if err != nil {
			return nil, err
		}
		var page struct {
			Contents []struct {
				Key  string
				Size int64
			}
			IsTruncated           bool
			NextContinuationToken string
		}
		err = xml.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&page)
		drain(resp)
		if err != nil {
			return nil, errors.New("S3 sent a listing that can't be read")
		}
		for _, c := range page.Contents {
			name := strings.TrimPrefix(c.Key, prefix)
			if t, ok := nameTime(name); ok {
				out = append(out, Object{Name: name, Size: c.Size, Time: t})
			}
		}
		if !page.IsTruncated || page.NextContinuationToken == "" {
			break
		}
		token = page.NextContinuationToken
	}
	sortNewest(out)
	return out, nil
}

// Open downloads the backup to a private temporary file (it is
// encrypted), since reading it needs random access.
func (s *S3) Open(ctx context.Context, name string) (File, error) {
	if !ValidName(name) {
		return nil, errors.New("backup: invalid name")
	}
	resp, err := s.do(ctx, "GET", s.key(name), nil, nil, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	f, err := os.CreateTemp("", "harness-restore-*"+ext)
	if err != nil {
		return nil, err
	}
	os.Remove(f.Name()) // gone once closed
	n, err := io.Copy(f, ctxReader{ctx, resp.Body})
	if err != nil {
		f.Close()
		return nil, err
	}
	return osFile{f, n}, nil
}

func (s *S3) Delete(ctx context.Context, name string) error {
	if !ValidName(name) {
		return errors.New("backup: invalid name")
	}
	resp, err := s.do(ctx, "DELETE", s.key(name), nil, nil, nil)
	if err != nil {
		return err
	}
	drain(resp)
	return nil
}

// ---------- AWS Signature Version 4, as S3 uses it ----------

// sign adds the SigV4 Authorization header. It signs host, Range,
// Content-Type, Content-MD5 and every x-amz-* header.
func (s *S3) sign(req *http.Request, payloadHash string, t time.Time) {
	t = t.UTC()
	amzDate := t.Format("20060102T150405Z")
	day := t.Format("20060102")
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)
	if s.token != "" {
		req.Header.Set("X-Amz-Security-Token", s.token)
	}
	hdrs := map[string]string{"host": req.URL.Host}
	for k, v := range req.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || lk == "range" || lk == "content-type" || lk == "content-md5" {
			hdrs[lk] = strings.TrimSpace(strings.Join(v, ","))
		}
	}
	names := make([]string, 0, len(hdrs))
	for k := range hdrs {
		names = append(names, k)
	}
	sort.Strings(names)
	var canonHdrs strings.Builder
	for _, k := range names {
		canonHdrs.WriteString(k + ":" + hdrs[k] + "\n")
	}
	signed := strings.Join(names, ";")
	canon := strings.Join([]string{req.Method, encodePath(req.URL.Path), req.URL.RawQuery, canonHdrs.String(), signed, payloadHash}, "\n")
	scope := day + "/" + s.Region + "/s3/aws4_request"
	sum := sha256.Sum256([]byte(canon))
	toSign := "AWS4-HMAC-SHA256\n" + amzDate + "\n" + scope + "\n" + hex.EncodeToString(sum[:])
	k := hmacSHA([]byte("AWS4"+s.secret), day)
	k = hmacSHA(k, s.Region)
	k = hmacSHA(k, "s3")
	k = hmacSHA(k, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(k, toSign))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+s.access+"/"+scope+", SignedHeaders="+signed+", Signature="+sig)
}

func hmacSHA(key []byte, s string) []byte {
	m := hmac.New(sha256.New, key)
	m.Write([]byte(s))
	return m.Sum(nil)
}

// uriEncode is SigV4's encoding: everything but unreserved characters
// (and '/' in paths) is percent-encoded.
func uriEncode(s string, keepSlash bool) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.' || c == '~' || (keepSlash && c == '/') {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func encodePath(p string) string {
	if p == "" {
		return "/"
	}
	return uriEncode(p, true)
}

// canonicalQuery sorts and encodes a query; the request carries exactly
// this string, so what is signed is what is sent.
func canonicalQuery(q url.Values) string {
	keys := make([]string, 0, len(q))
	for k := range q {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var parts []string
	for _, k := range keys {
		vs := append([]string(nil), q[k]...)
		sort.Strings(vs)
		for _, v := range vs {
			parts = append(parts, uriEncode(k, false)+"="+uriEncode(v, false))
		}
	}
	return strings.Join(parts, "&")
}
