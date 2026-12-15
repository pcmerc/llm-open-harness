package voice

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

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// webm is the start of a WebM recording (EBML header).
var webm = append([]byte{0x1A, 0x45, 0xDF, 0xA3}, []byte("....webm data")...)

func client(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	t.Setenv("VOICE_TEST_KEY", "k-"+"123")
	cfg := &config.Config{Providers: []config.ProviderConfig{{Name: "audio", Type: "openai", BaseURL: srv.URL + "/v1", APIKeyEnv: "VOICE_TEST_KEY"}}}
	c, err := NewClient(cfg, "audio", "whisper-x", 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestTranscribe(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer k-123" {
			t.Errorf("request %s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		f, fh, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(f)
		if string(b) != string(webm) || fh.Filename != "speech.webm" || fh.Header.Get("Content-Type") != "audio/webm" {
			t.Errorf("file %q %q %q", b, fh.Filename, fh.Header.Get("Content-Type"))
		}
		if r.FormValue("model") != "whisper-x" || r.FormValue("language") != "de" || r.FormValue("response_format") != "json" {
			t.Errorf("fields %v", r.MultipartForm.Value)
		}
		json.NewEncoder(w).Encode(map[string]any{"text": "  Hallo Welt ", "usage": map[string]any{"input_tokens": 30, "output_tokens": 4}})
	})
	tr, err := c.Transcribe(context.Background(), webm, "audio/webm", "de")
	if err != nil || tr.Text != "Hallo Welt" || tr.InputTokens != 30 || tr.OutputTokens != 4 {
		t.Fatalf("%+v %v", tr, err)
	}
}

func TestErrorsKeepProviderBodiesOut(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "invalid key k-123 for org secret-org", 401)
	})
	_, err := c.Transcribe(context.Background(), webm, "audio/webm", "")
	var se *StatusError
	if !errors.As(err, &se) || se.Code != 401 || !errors.Is(err, ErrUnavailable) {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(err.Error(), "secret-org") || strings.Contains(err.Error(), "k-123") {
		t.Fatalf("error echoes the provider: %v", err)
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	hit := false
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hit = true }))
	defer other.Close()
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/steal", http.StatusTemporaryRedirect)
	})
	if _, err := c.Transcribe(context.Background(), webm, "audio/webm", ""); err == nil || hit {
		t.Fatalf("redirect followed: %v %v", err, hit)
	}
}

func TestSpeak(t *testing.T) {
	mp3 := append([]byte("ID3"), make([]byte, 64)...)
	answer := func(ct string, body []byte) *Client {
		return client(t, func(w http.ResponseWriter, r *http.Request) {
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			if r.URL.Path != "/v1/audio/speech" || in["input"] != "Hello" || in["voice"] != "nova" || in["response_format"] != "mp3" || in["model"] != "whisper-x" {
				t.Errorf("request %s %v", r.URL.Path, in)
			}
			w.Header().Set("Content-Type", ct)
			w.Write(body)
		})
	}
	sp, err := answer("audio/mpeg", mp3).Speak(context.Background(), "Hello", "nova", "mp3")
	if err != nil || sp.ContentType != "audio/mpeg" || len(sp.Audio) != len(mp3) {
		t.Fatalf("%v %v", sp, err)
	}
	// A provider can't hand the browser HTML or anything that isn't audio.
	for _, c := range []struct {
		ct   string
		body []byte
	}{{"text/html", []byte("<script>alert(1)</script>xxxxxxxx")}, {"audio/mpeg", []byte("<script>alert(1)</script>xxxxxxxx")}, {"audio/mpeg", nil}} {
		if _, err := answer(c.ct, c.body).Speak(context.Background(), "Hello", "nova", "mp3"); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s %q accepted: %v", c.ct, c.body, err)
		}
	}
}

func TestIsAudio(t *testing.T) {
	ok := [][]byte{webm, []byte("OggS\x00\x02........"), []byte("\x00\x00\x00\x20ftypM4A ...."), []byte("RIFF\x00\x00\x00\x00WAVEfmt "),
		[]byte("ID3\x04\x00........."), []byte("fLaC\x00\x00\x00\x22...."), []byte("\xFF\xFB\x90\x64........")}
	for _, b := range ok {
		if !IsAudio(b) {
			t.Errorf("%q not audio", b)
		}
	}
	for _, b := range [][]byte{[]byte("<html><body>hi</body>"), []byte("%PDF-1.7........"), []byte("short"), []byte("PK\x03\x04........")} {
		if IsAudio(b) {
			t.Errorf("%q audio", b)
		}
	}
}

func TestNewClientChecks(t *testing.T) {
	cfg := &config.Config{Providers: []config.ProviderConfig{{Name: "a", Type: "anthropic"}, {Name: "o", Type: "openai", APIKeyEnv: "VOICE_EMPTY_KEY"}}}
	t.Setenv("VOICE_EMPTY_KEY", "")
	for _, p := range []string{"a", "o", "missing"} {
		if _, err := NewClient(cfg, p, "m", time.Second); err == nil {
			t.Errorf("%s accepted", p)
		}
	}
}
