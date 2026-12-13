package bedrock

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type capture struct{ req *http.Request }

func (c *capture) Do(r *http.Request) (*http.Response, error) {
	c.req = r
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}"))}, nil
}

// AWS SigV4 test suite vector "get-vanilla".
func TestSigV4Vanilla(t *testing.T) {
	c := &capture{}
	s := &sigV4Signer{
		creds:  Credentials{AccessKeyID: "AKIDEXAMPLE", SecretAccessKey: "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY"},
		region: "us-east-1", service: "service", next: c,
		now: func() time.Time { return time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC) },
	}
	req, _ := http.NewRequest("GET", "https://example.amazonaws.com/", nil)
	if _, err := s.Do(req); err != nil {
		t.Fatal(err)
	}
	want := "AWS4-HMAC-SHA256 Credential=AKIDEXAMPLE/20150830/us-east-1/service/aws4_request, SignedHeaders=host;x-amz-date, Signature=5fa00fa31553b73ebf1942676e86291e8372ff2a2260956d9b8aae1d763fbf31"
	if got := c.req.Header.Get("Authorization"); got != want {
		t.Fatalf("signature mismatch\n got: %s\nwant: %s", got, want)
	}
}

func TestURIEncode(t *testing.T) {
	if got := uriEncode("anthropic.claude:0/x", true); got != "anthropic.claude%3A0%2Fx" {
		t.Fatal(got)
	}
}
