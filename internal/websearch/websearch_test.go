package websearch

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestProviders(t *testing.T) {
	var got *http.Request
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r
		b, _ := io.ReadAll(r.Body)
		body = string(b)
		switch {
		case r.URL.Path == "/search": // searxng
			w.Write([]byte(`{"results":[{"title":"Go <b>1.27</b> &amp; you","url":"https://go.dev/doc","content":"Release\nnotes"},
				{"title":"bad","url":"javascript:alert(1)"},{"title":"","url":"https://example.org/x"},{"title":"dup","url":"https://go.dev/doc"}]}`))
		case r.URL.Path == "/brave":
			w.Write([]byte(`{"web":{"results":[{"title":"B","url":"https://b.example/","description":"<strong>bold</strong> text​"}]}}`))
		case r.URL.Path == "/tavily":
			w.Write([]byte(`{"results":[{"title":"T","url":"http://t.example/p","content":"c"}]}`))
		}
	}))
	defer srv.Close()
	ctx := context.Background()

	s, err := New(Options{Provider: "searxng", URL: srv.URL + "/", Timeout: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	rs, err := s.Search(ctx, "  go   release ", 5)
	if err != nil || len(rs) != 2 {
		t.Fatalf("searxng: %v %+v", err, rs)
	}
	if rs[0] != (Result{Title: "Go 1.27 & you", URL: "https://go.dev/doc", Snippet: "Release notes"}) || rs[1].Title != "example.org" {
		t.Fatalf("searxng results: %+v", rs)
	}
	if q := got.URL.Query(); q.Get("q") != "go release" || q.Get("format") != "json" || got.Header.Get("Authorization") != "" {
		t.Fatalf("searxng request: %v", got.URL)
	}

	s, _ = New(Options{Provider: "brave", URL: srv.URL + "/brave", APIKey: "k1", Timeout: time.Second})
	rs, err = s.Search(ctx, "x", 3)
	if err != nil || len(rs) != 1 || rs[0].Snippet != "bold text" || got.Header.Get("X-Subscription-Token") != "k1" || got.URL.Query().Get("count") != "3" {
		t.Fatalf("brave: %v %+v %v", err, rs, got.Header)
	}

	s, _ = New(Options{Provider: "tavily", URL: srv.URL + "/tavily", APIKey: "k2", Timeout: time.Second})
	rs, err = s.Search(ctx, "x", 50)
	var in map[string]any
	_ = json.Unmarshal([]byte(body), &in)
	if err != nil || len(rs) != 1 || got.Header.Get("Authorization") != "Bearer k2" || in["max_results"] != float64(maxResults) {
		t.Fatalf("tavily: %v %+v %s", err, rs, body)
	}

	if _, err := s.Search(ctx, "   ", 3); !errors.Is(err, ErrQuery) {
		t.Fatalf("empty query: %v", err)
	}
	if _, err := s.Search(ctx, strings.Repeat("a", maxQueryChars+1), 3); !errors.Is(err, ErrQuery) {
		t.Fatalf("long query: %v", err)
	}
	for _, o := range []Options{{Provider: "brave"}, {Provider: "tavily"}, {Provider: "searxng"}, {Provider: "google"}} {
		if _, err := New(o); err == nil {
			t.Errorf("%+v accepted", o)
		}
	}
}

func TestSearchRefusals(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect/search":
			http.Redirect(w, r, "https://elsewhere.example/steal", http.StatusFound)
		case "/big/search":
			w.Write([]byte(`{"results":[{"content":"` + strings.Repeat("a", maxAnswerBytes) + `"}]}`))
		case "/denied/search":
			w.WriteHeader(403)
		default:
			w.Write([]byte(`not json`))
		}
	}))
	defer srv.Close()
	for path, want := range map[string]string{
		"/redirect": "answered 302", "/big": "too large", "/denied": "answered 403", "/junk": "valid JSON",
	} {
		s, _ := New(Options{Provider: "searxng", URL: srv.URL + path, Timeout: time.Second})
		if _, err := s.Search(context.Background(), "q", 3); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", path, err)
		}
	}
}
