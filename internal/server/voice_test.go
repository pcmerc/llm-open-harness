package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/voice"
)

var (
	testWebM = append([]byte{0x1A, 0x45, 0xDF, 0xA3}, []byte("....recording")...)
	testMP3  = append([]byte("ID3"), make([]byte, 64)...)
)

// audioMock is an OpenAI-compatible audio server that records what it got.
type audioMock struct {
	mu    sync.Mutex
	files [][]byte
	said  []string
}

// withVoice points e at a cloud audio provider (a local httptest server
// marked local: false) for transcription and speech.
func withVoice(t *testing.T, e *env) *audioMock {
	t.Helper()
	m := &audioMock{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		switch r.URL.Path {
		case "/v1/audio/transcriptions":
			f, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "no file", 400)
				return
			}
			b, _ := io.ReadAll(f)
			m.files = append(m.files, b)
			json.NewEncoder(w).Encode(map[string]string{"text": "hello from the microphone"})
		case "/v1/audio/speech":
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			m.said = append(m.said, in["input"])
			w.Header().Set("Content-Type", "audio/mpeg")
			w.Write(testMP3)
		}
	}))
	t.Cleanup(srv.Close)
	cloud := false
	cfg := e.srvCfg
	cfg.Providers = append(cfg.Providers, config.ProviderConfig{Name: "audio", Type: "openai", BaseURL: srv.URL + "/v1", Local: &cloud})
	cfg.Voice.Transcription = config.Transcription{Provider: "audio", Model: "whisper", MaxSeconds: 120, MaxBytes: 1 << 20, Timeout: 5 * time.Second}
	cfg.Voice.Speech = config.Speech{Provider: "audio", Model: "tts", Voice: "alloy", Format: "mp3", MaxChars: 200, Timeout: 5 * time.Second}
	var err error
	if e.server.voice.transcribe, err = voice.NewClient(cfg, "audio", "whisper", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	if e.server.voice.speak, err = voice.NewClient(cfg, "audio", "tts", 5*time.Second); err != nil {
		t.Fatal(err)
	}
	// One local model, which a cloud audio model may not hear by default.
	models := e.server.Models.Models()
	models = append(models, registry.Model{ModelConfig: config.ModelConfig{Alias: "local", Provider: "fake", Model: "l", MaxTokens: 100, ContextWindow: 8000}, Provider: e.model, Local: true})
	e.server.Models = registry.New(models)
	return m
}

func (e *env) post(t *testing.T, who, path, contentType string, body []byte) (int, http.Header, []byte) {
	t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+e.toks[who])
	req.Header.Set("Content-Type", contentType)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, out
}

func micPolicy(t *testing.T, e *env, path string) string {
	t.Helper()
	resp, err := http.Get(e.srv.URL + path)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.Header.Get("Permissions-Policy")
}

type meVoice struct {
	Voice *voiceSettings `json:"voice"`
}

func TestVoiceOff(t *testing.T) {
	e := setup(t)
	if code, _, _ := e.post(t, "alice", "/v1/voice/transcriptions?model=fake", "audio/webm", testWebM); code != 404 {
		t.Errorf("transcription without a model: %d", code)
	}
	if code := e.call(t, "alice", "POST", "/v1/voice/speech", map[string]string{"text": "hi", "model": "fake"}, nil); code != 404 {
		t.Errorf("speech without a model: %d", code)
	}
	if p := micPolicy(t, e, "/ui/"); !strings.Contains(p, "microphone=()") {
		t.Errorf("microphone allowed with voice off: %q", p)
	}
	var me meVoice
	e.call(t, "alice", "GET", "/v1/me", nil, &me)
	if me.Voice == nil || me.Voice.Transcription || me.Voice.Speech || me.Voice.BrowserRecognition {
		t.Errorf("me %+v", me.Voice)
	}
	e.srvCfg.Voice.BrowserRecognition = true
	if p := micPolicy(t, e, "/ui/"); !strings.Contains(p, "microphone=(self)") {
		t.Errorf("browser recognition on, microphone blocked: %q", p)
	}
	e.srvCfg.Voice.Disabled = true
	e.call(t, "alice", "GET", "/v1/me", nil, &me)
	if me.Voice != nil || !strings.Contains(micPolicy(t, e, "/ui/"), "microphone=()") {
		t.Errorf("voice.disabled: %+v", me.Voice)
	}
}

func TestTranscription(t *testing.T) {
	e := setup(t)
	m := withVoice(t, e)
	path := "/v1/voice/transcriptions?model=fake&seconds=3"
	if p := micPolicy(t, e, "/ui/"); !strings.Contains(p, "microphone=(self)") {
		t.Errorf("policy %q", p)
	}
	if p := micPolicy(t, e, "/ui/frame/diagram.html"); !strings.Contains(p, "microphone=()") {
		t.Errorf("frame policy %q", p)
	}
	var me meVoice
	e.call(t, "alice", "GET", "/v1/me", nil, &me)
	if !me.Voice.Transcription || !me.Voice.TranscriptionCloud || !me.Voice.NotForLocalTranscription || me.Voice.MaxSeconds != 120 {
		t.Errorf("me %+v", me.Voice)
	}
	e.call(t, "viewer", "GET", "/v1/me", nil, &me)
	if me.Voice.Transcription || !me.Voice.Speech {
		t.Errorf("viewer %+v", me.Voice)
	}
	for _, c := range []struct {
		name, who, path, ct string
		body                []byte
		code                int
	}{
		{"viewer", "viewer", path, "audio/webm", testWebM, 403},
		{"not audio type", "alice", path, "text/html", testWebM, 415},
		{"not audio bytes", "alice", path, "audio/webm", []byte("<html><script>x</script></html>"), 415},
		{"no model", "alice", "/v1/voice/transcriptions", "audio/webm", testWebM, 400},
		{"unknown model", "alice", "/v1/voice/transcriptions?model=nope", "audio/webm", testWebM, 400},
		{"model not allowed", "alice", "/v1/voice/transcriptions?model=fake-admin", "audio/webm", testWebM, 400},
		{"cloud for local", "alice", "/v1/voice/transcriptions?model=local", "audio/webm", testWebM, 403},
		{"too long", "alice", "/v1/voice/transcriptions?model=fake&seconds=900", "audio/webm", testWebM, 400},
		{"too large", "alice", path, "audio/webm", append(bytes.Clone(testWebM), make([]byte, 1<<20)...), 413},
	} {
		if code, _, body := e.post(t, c.who, c.path, c.ct, c.body); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.name, code, body, c.code)
		}
	}
	if len(m.files) != 0 {
		t.Fatalf("refused audio reached the model: %d", len(m.files))
	}
	code, _, body := e.post(t, "alice", path, "audio/webm;codecs=opus", testWebM)
	if code != 200 || !strings.Contains(string(body), "hello from the microphone") {
		t.Fatalf("transcribe: %d %s", code, body)
	}
	if len(m.files) != 1 || !bytes.Equal(m.files[0], testWebM) {
		t.Fatalf("model got %q", m.files)
	}
	used, _ := e.st.UsageToday(context.Background(), e.userID(t, "alice"))
	if used != 30+7 { // 3 s at 10 tokens a second; 25 characters of text at 4 a token
		t.Errorf("usage %d", used)
	}
	e.srvCfg.Voice.Transcription.CloudForLocal = true
	if code, _, body := e.post(t, "alice", "/v1/voice/transcriptions?model=local", "audio/webm", testWebM); code != 200 {
		t.Errorf("cloud_for_local: %d %s", code, body)
	}
	e.srvCfg.Voice.Transcription.AllowedRoles = []string{"admin"}
	if code, _, _ := e.post(t, "alice", path, "audio/webm", testWebM); code != 403 {
		t.Errorf("allowed_roles: %d", code)
	}
	if code, _, _ := e.post(t, "admin", path, "audio/webm", testWebM); code != 200 {
		t.Errorf("admin: %d", code)
	}
	e.srvCfg.RateLimit.TokensPerDay = 10
	if code, _, _ := e.post(t, "admin", path, "audio/webm", testWebM); code != 429 {
		t.Errorf("daily budget: %d", code)
	}
}

func TestSpeech(t *testing.T) {
	e := setup(t)
	m := withVoice(t, e)
	withGuard(t, e)
	code, h, body := e.raw(t, "viewer", "POST", "/v1/voice/speech", []byte(`{"text":"The Project Falcon plan is ready.","model":"fake"}`))
	if code != 200 || !bytes.Equal(body, testMP3) {
		t.Fatalf("speech: %d %q", code, body)
	}
	if h.Get("Content-Type") != "audio/mpeg" || h.Get("Cache-Control") != "no-store" || h.Get("X-Content-Type-Options") != "nosniff" || !strings.Contains(h.Get("Content-Security-Policy"), "sandbox") {
		t.Errorf("headers %v", h)
	}
	if len(m.said) != 1 || strings.Contains(m.said[0], "Project Falcon") || !strings.Contains(m.said[0], "withheld") {
		t.Errorf("speech model got %q", m.said)
	}
	for _, c := range []struct {
		body string
		code int
	}{
		{`{"text":"","model":"fake"}`, 400},
		{`{"text":"` + strings.Repeat("a", 201) + `","model":"fake"}`, 413},
		{`{"text":"hi","model":"local"}`, 403},
		{`{"text":"hi"}`, 400},
		{`{"text":"hi","model":"fake","extra":1}`, 400},
	} {
		if code, _, b := e.raw(t, "alice", "POST", "/v1/voice/speech", []byte(c.body)); code != c.code {
			t.Errorf("%s: %d %s, want %d", c.body, code, b, c.code)
		}
	}
	if len(m.said) != 1 {
		t.Errorf("refused text reached the model: %q", m.said)
	}
}
