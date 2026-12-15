package server

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"math"
	"mime"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/pcmerc/llm-open-harness/internal/auth"
	"github.com/pcmerc/llm-open-harness/internal/llm/registry"
	"github.com/pcmerc/llm-open-harness/internal/store"
	"github.com/pcmerc/llm-open-harness/internal/voice"
)

// voiceSlots bounds the recordings held in memory at once.
const voiceSlots = 8

// voiceClients are the server's audio models; nil when not configured.
type voiceClients struct {
	transcribe, speak *voice.Client
	slots             chan struct{}
}

func (s *Server) setupVoice() {
	v := s.Cfg.Voice
	s.voice.slots = make(chan struct{}, voiceSlots)
	if v.Disabled {
		return
	}
	if t := v.Transcription; t.On() && s.voice.transcribe == nil {
		c, err := voice.NewClient(s.Cfg, t.Provider, t.Model, t.Timeout)
		if err != nil {
			slog.Error("voice.transcription can't be used; voice input is off", "err", err)
		}
		s.voice.transcribe = c
	}
	if sp := v.Speech; sp.On() && s.voice.speak == nil {
		c, err := voice.NewClient(s.Cfg, sp.Provider, sp.Model, sp.Timeout)
		if err != nil {
			slog.Error("voice.speech can't be used; answers are read by the device's voices", "err", err)
		}
		s.voice.speak = c
	}
}

func roleIn(roles []string, role string) bool { return len(roles) == 0 || slices.Contains(roles, role) }

// voiceFor reports whether a user of role, talking to model m, may use an
// audio client: their role is allowed, and a cloud audio model only hears
// or reads local models' conversations with cloud_for_local.
func voiceFor(c *voice.Client, roles []string, cloudForLocal bool, role string, m registry.Model) (bool, string) {
	switch {
	case c == nil:
		return false, "not configured"
	case !roleIn(roles, role):
		return false, "not available to your role"
	case m.Local && !c.Local && !cloudForLocal:
		return false, "the voice model is a cloud service and " + m.Alias + " runs on your own servers"
	}
	return true, ""
}

// voiceSettings is what the web UI needs to show voice controls.
type voiceSettings struct {
	// Transcription: the server can turn speech into text for this user.
	Transcription bool `json:"transcription"`
	// Speech: the server can read answers aloud for this user.
	Speech bool `json:"speech"`
	// TranscriptionCloud / SpeechCloud: the audio model is a cloud service.
	TranscriptionCloud bool `json:"transcription_cloud"`
	SpeechCloud        bool `json:"speech_cloud"`
	// BrowserRecognition: users may opt in to the browser's own speech
	// recognition (which may send audio to the browser's vendor).
	BrowserRecognition bool `json:"browser_recognition"`
	MaxSeconds         int  `json:"max_seconds"`
	SpeechMaxChars     int  `json:"speech_max_chars"`
	// NotForLocalTranscription / NotForLocalSpeech: the cloud audio model
	// is refused while talking to a local model (no cloud_for_local).
	NotForLocalTranscription bool `json:"transcription_not_for_local"`
	NotForLocalSpeech        bool `json:"speech_not_for_local"`
}

func (s *Server) voiceSettings(role string) *voiceSettings {
	v := s.Cfg.Voice
	if v.Disabled {
		return nil
	}
	t, sp := s.voice.transcribe, s.voice.speak
	out := &voiceSettings{BrowserRecognition: v.BrowserRecognition, MaxSeconds: v.Transcription.MaxSeconds, SpeechMaxChars: v.Speech.MaxChars}
	if t != nil && roleIn(v.Transcription.AllowedRoles, role) && auth.Can(role, auth.PermSessionRunOwn) {
		out.Transcription = true
		out.TranscriptionCloud = !t.Local
		out.NotForLocalTranscription = !t.Local && !v.Transcription.CloudForLocal
	}
	if sp != nil && roleIn(v.Speech.AllowedRoles, role) {
		out.Speech = true
		out.SpeechCloud = !sp.Local
		out.NotForLocalSpeech = !sp.Local && !v.Speech.CloudForLocal
	}
	if !auth.Can(role, auth.PermSessionRunOwn) {
		out.BrowserRecognition = false // nothing to dictate into
	}
	return out
}

// takeVoiceSlot waits for room to hold one more recording in memory.
func (s *Server) takeVoiceSlot(ctx context.Context) (func(), error) {
	select {
	case s.voice.slots <- struct{}{}:
		return func() { <-s.voice.slots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// voiceChecks runs the checks every voice request shares: the model the
// user is talking to, their daily token budget and their spending budget.
// It writes the refusal and returns false when one fails.
func (s *Server) voiceChecks(w http.ResponseWriter, r *http.Request, c *voice.Client, roles []string, cloudForLocal bool, alias string) (registry.Model, bool) {
	user := principal(r).User
	if alias == "" {
		writeErr(w, 400, "model is required: the model you are talking to")
		return registry.Model{}, false
	}
	m, msg := s.chatModel(user.Role, alias)
	if msg != "" {
		writeErr(w, 400, msg)
		return m, false
	}
	if ok, why := voiceFor(c, roles, cloudForLocal, user.Role, m); !ok {
		writeErr(w, 403, "voice: "+why)
		return m, false
	}
	if per := s.Cfg.RateLimit.TokensPerDay; per > 0 {
		used, err := s.Store.UsageToday(r.Context(), user.ID)
		if err != nil {
			s.internal(w, r, err)
			return m, false
		}
		if used >= int64(per) {
			writeErr(w, 429, "your daily token budget is used up")
			return m, false
		}
	}
	if err := s.checkSpend(r.Context(), user.ID); err != nil {
		if !s.writeBudgetRefusal(w, r, user.ID, err) {
			s.internal(w, r, err)
		}
		return m, false
	}
	return m, true
}

// transcribe turns a recording (the raw request body) into text. The audio
// is held in memory for this request only and is never stored or logged.
func (s *Server) transcribe(w http.ResponseWriter, r *http.Request) {
	cfg := s.Cfg.Voice.Transcription
	if s.Cfg.Voice.Disabled || s.voice.transcribe == nil {
		writeErr(w, 404, "voice input is not configured on this server")
		return
	}
	ct, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if _, ok := voice.RecordingTypes[ct]; !ok {
		writeErr(w, 415, "send the recording as audio/webm, audio/ogg, audio/mp4, audio/mpeg, audio/wav or audio/flac")
		return
	}
	if r.ContentLength > cfg.MaxBytes {
		writeErr(w, 413, "the recording is too large")
		return
	}
	if _, ok := s.voiceChecks(w, r, s.voice.transcribe, cfg.AllowedRoles, cfg.CloudForLocal, r.URL.Query().Get("model")); !ok {
		return
	}
	release, err := s.takeVoiceSlot(r.Context())
	if err != nil {
		return
	}
	defer release()
	audio, err := io.ReadAll(io.LimitReader(r.Body, cfg.MaxBytes+1))
	switch {
	case isMaxBytes(err) || int64(len(audio)) > cfg.MaxBytes:
		writeErr(w, 413, "the recording is too large")
		return
	case err != nil:
		writeErr(w, 400, "the recording couldn't be read")
		return
	case !voice.IsAudio(audio):
		writeErr(w, 415, "that is not a supported audio recording")
		return
	}
	user := principal(r).User
	// Seconds the browser recorded, for the token estimate only.
	secs, _ := strconv.ParseFloat(r.URL.Query().Get("seconds"), 64)
	if secs < 0 || secs != secs || secs > float64(cfg.MaxSeconds)+5 {
		writeErr(w, 400, "the recording is longer than voice.transcription.max_seconds")
		return
	}
	t, err := s.voice.transcribe.Transcribe(r.Context(), audio, ct, cfg.Language)
	clear(audio)
	if err != nil {
		if r.Context().Err() == nil {
			slog.Warn("voice transcription", "provider", s.voice.transcribe.Provider, "err", err)
			writeErr(w, 502, "the transcription model couldn't be reached; try again later")
		}
		return
	}
	in, out := t.InputTokens, t.OutputTokens
	if in == 0 && out == 0 {
		// Models that bill by the minute report no tokens.
		if t.Seconds > 0 {
			secs = t.Seconds
		}
		in = int(math.Ceil(max(secs, 1) * 10))
		out = (len(t.Text) + 3) / 4
	}
	s.recordVoice(r.Context(), user.ID, store.UsageTranscription, in, out)
	writeJSON(w, 200, map[string]any{"text": t.Text})
}

type speechInput struct {
	Text  string `json:"text"`
	Model string `json:"model"`
}

// speak reads text aloud with the server's speech model. The text passes
// the user's sensitive-data policy first, as anything sent to a model does.
func (s *Server) speak(w http.ResponseWriter, r *http.Request) {
	cfg := s.Cfg.Voice.Speech
	if s.Cfg.Voice.Disabled || s.voice.speak == nil {
		writeErr(w, 404, "read-aloud is not configured on this server; the device's voices are used")
		return
	}
	var in speechInput
	if !readJSON(w, r, &in) {
		return
	}
	text := strings.TrimSpace(in.Text)
	switch {
	case text == "" || !utf8.ValidString(text):
		writeErr(w, 400, "text is required")
		return
	case utf8.RuneCountInString(text) > cfg.MaxChars:
		writeErr(w, 413, "text is longer than voice.speech.max_chars; send it in parts")
		return
	}
	if _, ok := s.voiceChecks(w, r, s.voice.speak, cfg.AllowedRoles, cfg.CloudForLocal, in.Model); !ok {
		return
	}
	release, err := s.takeVoiceSlot(r.Context())
	if err != nil {
		return
	}
	defer release()
	user := principal(r).User
	ctx := s.guardScope(r.Context(), user, "read aloud")
	if g := s.guard(); g != nil {
		text = g.Text(ctx, text)
	}
	sp, err := s.voice.speak.Speak(ctx, text, cfg.Voice, cfg.Format)
	if err != nil {
		if r.Context().Err() == nil {
			slog.Warn("voice speech", "provider", s.voice.speak.Provider, "err", err)
			writeErr(w, 502, "the speech model couldn't be reached; try again later")
		}
		return
	}
	s.recordVoice(r.Context(), user.ID, store.UsageSpeech, (len(text)+3)/4, 0)
	h := w.Header()
	h.Set("Content-Type", sp.ContentType)
	h.Set("Content-Length", strconv.Itoa(len(sp.Audio)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", "sandbox; default-src 'none'")
	h.Set("Content-Disposition", "inline")
	w.WriteHeader(200)
	_, _ = w.Write(sp.Audio)
}

func (s *Server) recordVoice(ctx context.Context, userID, model string, in, out int) {
	err := s.Store.RecordUsage(context.WithoutCancel(ctx), store.UsageEvent{UserID: userID, Model: model, Source: store.UsageVoice, Input: in, Output: out})
	if err != nil && !errors.Is(err, context.Canceled) {
		slog.Error("record voice usage", "err", err)
	}
}

func (s *Server) voiceRoutes(a func(method, path string, perm auth.Permission, h http.HandlerFunc) route) []route {
	return []route{
		a("POST", "/v1/voice/transcriptions", auth.PermSessionRunOwn, s.transcribe),
		a("POST", "/v1/voice/speech", auth.PermSessionReadOwn, s.speak),
	}
}
