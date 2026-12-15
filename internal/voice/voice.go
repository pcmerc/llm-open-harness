// Package voice turns speech into text and text into speech through
// OpenAI-compatible audio endpoints (/audio/transcriptions and
// /audio/speech), offered by OpenAI and by local servers such as LocalAI,
// vLLM, Speaches and Kokoro-FastAPI.
//
// Audio passes through memory only: nothing here writes it to disk, logs
// it or keeps it after the request returns.
package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

const (
	maxTranscriptBytes = 1 << 20
	// MaxSpeechBytes caps the audio a speech model may return.
	MaxSpeechBytes = 32 << 20
)

// Client calls one provider's audio API.
type Client struct {
	Provider string // providers[] name, for errors and usage
	Model    string
	Local    bool // the provider runs on this machine or network
	base     string
	key      string
	http     *http.Client
}

// ErrUnavailable means the provider could not be reached or refused the
// request. Its message never includes the provider's response body.
var ErrUnavailable = errors.New("voice: the audio model is unavailable")

// NewClient builds a client for providers[] entry name. It returns an
// error if the provider is missing or has no API key in its variable.
func NewClient(cfg *config.Config, provider, model string, timeout time.Duration) (*Client, error) {
	for _, pc := range cfg.Providers {
		if pc.Name != provider {
			continue
		}
		if !config.AudioProviderType(pc.Type) {
			return nil, fmt.Errorf("voice: provider %s has no OpenAI audio API", pc.Name)
		}
		key := config.Secret(pc.APIKeyEnv)
		if pc.APIKeyEnv != "" && key == "" {
			return nil, fmt.Errorf("voice: provider %s: the variable named by api_key_env is empty", pc.Name)
		}
		base := pc.URL()
		if base == "" {
			base = "https://api.openai.com/v1"
		}
		return &Client{
			Provider: pc.Name, Model: model, Local: pc.IsLocal(),
			base: strings.TrimRight(base, "/"), key: key,
			http: &http.Client{Timeout: timeout, CheckRedirect: noRedirect},
		}, nil
	}
	return nil, fmt.Errorf("voice: provider %q is not configured", provider)
}

// A redirect could carry the API key or the audio somewhere else.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// Transcript is the text of a recording.
type Transcript struct {
	Text string
	// Seconds is the audio's length when the model reports it.
	Seconds float64
	// InputTokens and OutputTokens are set by models that bill in tokens.
	InputTokens, OutputTokens int
}

// Transcribe sends audio (of MIME type contentType) and returns its text.
func (c *Client) Transcribe(ctx context.Context, audio []byte, contentType, language string) (*Transcript, error) {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	h := textproto.MIMEHeader{}
	h.Set("Content-Disposition", `form-data; name="file"; filename="speech`+Extension(contentType)+`"`)
	h.Set("Content-Type", contentType)
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write(audio); err != nil {
		return nil, err
	}
	fields := [][2]string{{"model", c.Model}, {"response_format", "json"}}
	if language != "" {
		fields = append(fields, [2]string{"language", language})
	}
	for _, f := range fields {
		if err := w.WriteField(f[0], f[1]); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, "/audio/transcriptions", w.FormDataContentType(), &body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxTranscriptBytes+1))
	if err != nil || len(raw) > maxTranscriptBytes {
		return nil, ErrUnavailable
	}
	var out struct {
		Text     string  `json:"text"`
		Duration float64 `json:"duration"`
		Usage    struct {
			Type         string  `json:"type"`
			InputTokens  int     `json:"input_tokens"`
			OutputTokens int     `json:"output_tokens"`
			Seconds      float64 `json:"seconds"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, ErrUnavailable
	}
	t := &Transcript{Text: strings.TrimSpace(out.Text), Seconds: out.Duration,
		InputTokens: out.Usage.InputTokens, OutputTokens: out.Usage.OutputTokens}
	if t.Seconds == 0 {
		t.Seconds = out.Usage.Seconds
	}
	return t, nil
}

// Speech is audio read from text.
type Speech struct {
	Audio       []byte
	ContentType string
}

// Speak reads text aloud with voice, returning audio in format (mp3, opus,
// aac, flac or wav).
func (c *Client) Speak(ctx context.Context, text, voice, format string) (*Speech, error) {
	want := config.SpeechFormats[format]
	if want == "" {
		return nil, fmt.Errorf("voice: unknown format %q", format)
	}
	body, err := json.Marshal(map[string]string{"model": c.Model, "input": text, "voice": voice, "response_format": format})
	if err != nil {
		return nil, err
	}
	resp, err := c.do(ctx, "/audio/speech", "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	// Only audio is passed on to the browser, under the type we asked
	// for: a model can't make the UI render HTML or script.
	if mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); mt != "" && !strings.HasPrefix(mt, "audio/") && mt != "application/octet-stream" {
		return nil, ErrUnavailable
	}
	audio, err := io.ReadAll(io.LimitReader(resp.Body, MaxSpeechBytes+1))
	if err != nil || len(audio) > MaxSpeechBytes || len(audio) == 0 {
		return nil, ErrUnavailable
	}
	if !IsAudio(audio) {
		return nil, ErrUnavailable
	}
	return &Speech{Audio: audio, ContentType: want}, nil
}

func (c *Client) do(ctx context.Context, path, contentType string, body io.Reader) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w (%s: request failed)", ErrUnavailable, c.Provider)
	}
	if resp.StatusCode/100 != 2 {
		io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()
		return nil, &StatusError{Provider: c.Provider, Code: resp.StatusCode}
	}
	return resp, nil
}

// StatusError is a non-2xx answer from the provider. The body is not kept:
// providers echo request details there.
type StatusError struct {
	Provider string
	Code     int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("voice: %s answered HTTP %d", e.Provider, e.Code)
}

func (e *StatusError) Unwrap() error { return ErrUnavailable }

// RecordingTypes are the audio types accepted for transcription, with the
// file extension sent to the provider.
var RecordingTypes = map[string]string{
	"audio/webm": ".webm", "audio/ogg": ".ogg", "audio/mp4": ".mp4", "audio/m4a": ".m4a",
	"audio/x-m4a": ".m4a", "audio/mpeg": ".mp3", "audio/mp3": ".mp3", "audio/wav": ".wav",
	"audio/x-wav": ".wav", "audio/wave": ".wav", "audio/flac": ".flac", "audio/x-flac": ".flac",
	"video/webm": ".webm", // some browsers label audio-only MediaRecorder output video/webm
}

// Extension returns the file extension for a recording type.
func Extension(contentType string) string {
	if e := RecordingTypes[contentType]; e != "" {
		return e
	}
	return ".webm"
}

// IsAudio reports whether b starts like a supported audio container:
// WebM/Matroska, Ogg, MP4/M4A, WAV, MP3, FLAC or AAC (ADTS).
func IsAudio(b []byte) bool {
	switch {
	case len(b) < 12:
		return false
	case bytes.HasPrefix(b, []byte{0x1A, 0x45, 0xDF, 0xA3}): // EBML: WebM, Matroska
		return true
	case bytes.HasPrefix(b, []byte("OggS")), bytes.HasPrefix(b, []byte("fLaC")), bytes.HasPrefix(b, []byte("ID3")):
		return true
	case string(b[4:8]) == "ftyp": // ISO base media: MP4, M4A
		return true
	case string(b[0:4]) == "RIFF" && string(b[8:12]) == "WAVE":
		return true
	case b[0] == 0xFF && b[1]&0xE0 == 0xE0: // MPEG audio or ADTS AAC frame sync
		return true
	}
	return false
}
