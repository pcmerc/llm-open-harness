package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestWrite(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("t_requests_total", "Requests.\nSecond line.", "route", "code")
	c.Inc("/v1/x", "200")
	c.Add(2, "/v1/x", "200")
	c.Add(-5, "/v1/x", "200") // ignored
	c.Inc(`we"ird\`+"\n", "500")
	g := r.Gauge("t_active", "Active.", "kind")
	g.Add(3, "code")
	g.Add(-1, "code")
	h := r.Histogram("t_seconds", "Time.", []float64{1, 0.1}, "route")
	h.Observe(0.05, "/a")
	h.Observe(0.5, "/a")
	h.Observe(5, "/a")
	r.Counter("t_unused_total", "Never used.")

	var b strings.Builder
	if err := r.Write(&b); err != nil {
		t.Fatal(err)
	}
	out := b.String()
	for _, want := range []string{
		"# HELP t_requests_total Requests.\\nSecond line.\n# TYPE t_requests_total counter\n",
		`t_requests_total{route="/v1/x",code="200"} 3` + "\n",
		`t_requests_total{route="we\"ird\\\n",code="500"} 1` + "\n",
		"# TYPE t_active gauge\nt_active{kind=\"code\"} 2\n",
		`t_seconds_bucket{route="/a",le="0.1"} 1`,
		`t_seconds_bucket{route="/a",le="1"} 2`,
		`t_seconds_bucket{route="/a",le="+Inf"} 3`,
		`t_seconds_sum{route="/a"} 5.55`,
		`t_seconds_count{route="/a"} 3`,
		"go_goroutines ",
		"process_start_time_seconds ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in\n%s", want, out)
		}
	}
	if strings.Contains(out, "t_unused_total") {
		t.Error("a metric with no series should not be written")
	}
}

func TestSeriesCap(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("t_total", "x", "k")
	for i := 0; i < maxSeries+50; i++ {
		c.Inc(strings.Repeat("a", i%7) + string(rune('A'+i%26)) + strings.Repeat("b", i/26))
	}
	if n := len(c.m.series); n > maxSeries+1 {
		t.Fatalf("%d series kept, want at most %d", n, maxSeries+1)
	}
	if c.m.series["other"] == nil || c.m.series["other"].value != 50 {
		t.Fatal("series past the cap should be counted as other")
	}
}

func TestToolLabel(t *testing.T) {
	for _, c := range []struct {
		name  string
		known bool
		want  string
	}{
		{"bash", true, "bash"},
		{"mcp__github__create_issue", true, "mcp:github"},
		{"made_up_tool_" + strings.Repeat("x", 100), false, "unknown"},
	} {
		if got := ToolLabel(c.name, c.known); got != c.want {
			t.Errorf("ToolLabel(%q) = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestHandler(t *testing.T) {
	Runs.Inc("code", "ok")
	get := func(h http.Handler, method, path, auth string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	open := Handler("")
	if w := get(open, "GET", "/metrics", ""); w.Code != 200 || !strings.Contains(w.Body.String(), "harness_runs_total") {
		t.Fatalf("open handler: %d %s", w.Code, w.Body.String())
	}
	if w := get(open, "GET", "/other", ""); w.Code != 404 {
		t.Fatalf("other path: %d", w.Code)
	}
	if w := get(open, "POST", "/metrics", ""); w.Code != 405 {
		t.Fatalf("POST: %d", w.Code)
	}
	tok := Handler("s3cret-token-0123456789")
	for _, auth := range []string{"", "Bearer wrong", "s3cret-token-0123456789", "Basic s3cret-token-0123456789"} {
		if w := get(tok, "GET", "/metrics", auth); w.Code != 401 || strings.Contains(w.Body.String(), "harness_") {
			t.Fatalf("auth %q: %d", auth, w.Code)
		}
	}
	if w := get(tok, "GET", "/metrics", "Bearer s3cret-token-0123456789"); w.Code != 200 || !strings.HasPrefix(w.Header().Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("good token: %d %s", w.Code, w.Header().Get("Content-Type"))
	}
}
