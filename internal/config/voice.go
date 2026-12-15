package config

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Voice is speech input and read-aloud. Recorded audio is only held in
// memory for one transcription request; it is never stored.
type Voice struct {
	// Disabled turns every voice feature off: no microphone or speaker
	// buttons, and the browser's microphone stays blocked.
	Disabled bool `yaml:"disabled"`
	// Transcription turns speech into text on the server. Unset: no
	// server transcription (see BrowserRecognition).
	Transcription Transcription `yaml:"transcription"`
	// Speech reads answers aloud with a server voice model. Unset: the
	// device's own voices are used.
	Speech Speech `yaml:"speech"`
	// BrowserRecognition lets users opt in to the browser's built-in
	// speech recognition when the server has no transcription model.
	// Off by default: some browsers (Chrome, Edge, Safari) send the audio
	// to their vendor's servers.
	BrowserRecognition bool `yaml:"browser_recognition"`
}

// Transcription is a speech-to-text model behind an OpenAI-compatible
// /audio/transcriptions endpoint.
type Transcription struct {
	// Provider names a providers[] entry of type openai or a local
	// preset (vllm, localai, lmstudio, llamacpp, sglang, tgi).
	Provider string `yaml:"provider"`
	// Model is the provider's model id, e.g. gpt-4o-mini-transcribe,
	// whisper-1 or Systran/faster-whisper-small.
	Model string `yaml:"model"`
	// Language is an ISO-639-1 hint ("en", "de"); empty lets the model
	// detect it.
	Language string `yaml:"language"`
	// MaxSeconds caps one recording (default 120, at most 600).
	MaxSeconds int `yaml:"max_seconds"`
	// MaxBytes caps one upload (default 25 MiB, the OpenAI limit).
	MaxBytes int64 `yaml:"max_bytes"`
	// AllowedRoles may use it; empty = all roles that can write messages.
	AllowedRoles []string `yaml:"allowed_roles"`
	// CloudForLocal lets a cloud transcription model hear users of a
	// local chat or session model. Off: their audio stays on your own
	// hardware, so voice input is off for them.
	CloudForLocal bool `yaml:"cloud_for_local"`
	// Timeout is per request (default 60s).
	Timeout time.Duration `yaml:"timeout"`
	// Price per million tokens, for estimated costs. Models that don't
	// report tokens are counted at 10 input tokens per second of audio.
	Price *Price `yaml:"price"`
}

// Speech is a text-to-speech model behind an OpenAI-compatible
// /audio/speech endpoint.
type Speech struct {
	// Provider names a providers[] entry of type openai or a local preset.
	Provider string `yaml:"provider"`
	// Model is the provider's model id, e.g. gpt-4o-mini-tts, tts-1 or kokoro.
	Model string `yaml:"model"`
	// Voice is the model's voice, e.g. alloy or af_heart (default alloy).
	Voice string `yaml:"voice"`
	// Format is mp3 (default), opus, aac, flac or wav.
	Format string `yaml:"format"`
	// MaxChars is the most text read in one request (default 4000).
	MaxChars int `yaml:"max_chars"`
	// AllowedRoles may use it; empty = all roles. Others use the device's voices.
	AllowedRoles []string `yaml:"allowed_roles"`
	// CloudForLocal lets a cloud speech model read answers from local
	// models. Off: those are read by the device's own voices.
	CloudForLocal bool `yaml:"cloud_for_local"`
	// Timeout is per request (default 60s).
	Timeout time.Duration `yaml:"timeout"`
	// Price per million tokens, for estimated costs. Text read aloud is
	// counted at one input token per 4 characters.
	Price *Price `yaml:"price"`
}

// On reports whether server transcription is configured.
func (t Transcription) On() bool { return t.Provider != "" }

// On reports whether a server speech model is configured.
func (s Speech) On() bool { return s.Provider != "" }

// MicrophoneOn reports whether the web UI may use the microphone.
func (v Voice) MicrophoneOn() bool {
	return !v.Disabled && (v.Transcription.On() || v.BrowserRecognition)
}

// AudioProviderType reports whether a provider type offers the OpenAI
// audio endpoints.
func AudioProviderType(t string) bool {
	return slices.Contains([]string{"openai", "vllm", "sglang", "lmstudio", "llamacpp", "localai", "tgi"}, t)
}

// SpeechFormats are the audio formats a speech model may return.
var SpeechFormats = map[string]string{"mp3": "audio/mpeg", "opus": "audio/ogg", "aac": "audio/aac", "flac": "audio/flac", "wav": "audio/wav"}

func (c *Config) defaultVoice() {
	def := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	t := &c.Voice.Transcription
	def(&t.MaxSeconds, 120)
	if t.MaxBytes == 0 {
		t.MaxBytes = 25 << 20
	}
	if t.Timeout == 0 {
		t.Timeout = 60 * time.Second
	}
	s := &c.Voice.Speech
	if s.Voice == "" {
		s.Voice = "alloy"
	}
	if s.Format == "" {
		s.Format = "mp3"
	}
	def(&s.MaxChars, 4000)
	if s.Timeout == 0 {
		s.Timeout = 60 * time.Second
	}
}

func (c *Config) validateVoice() error {
	v := c.Voice
	check := func(field, provider, model string, roles []string, timeout time.Duration, price *Price) error {
		if err := checkPrice(field, price); err != nil {
			return err
		}
		var ptype string
		for _, p := range c.Providers {
			if p.Name == provider {
				ptype = p.Type
			}
		}
		switch {
		case ptype == "":
			return fmt.Errorf("config: %s.provider %q is not a configured provider", field, provider)
		case !AudioProviderType(ptype):
			return fmt.Errorf("config: %s.provider %q: type %s has no OpenAI audio API (use openai or a local preset such as localai or vllm)", field, provider, ptype)
		case strings.TrimSpace(model) == "" || len(model) > 256:
			return fmt.Errorf("config: %s.model is required (at most 256 characters)", field)
		case timeout < time.Second || timeout > 10*time.Minute:
			return fmt.Errorf("config: %s.timeout must be 1s-10m", field)
		}
		for _, r := range roles {
			if !validRoles[r] {
				return fmt.Errorf("config: %s.allowed_roles: unknown role %q", field, r)
			}
		}
		return nil
	}
	if t := v.Transcription; t.On() {
		if err := check("voice.transcription", t.Provider, t.Model, t.AllowedRoles, t.Timeout, t.Price); err != nil {
			return err
		}
		switch {
		case t.MaxSeconds < 5 || t.MaxSeconds > 600:
			return errors.New("config: voice.transcription.max_seconds must be 5-600")
		case t.MaxBytes < 64<<10 || t.MaxBytes > 100<<20:
			return errors.New("config: voice.transcription.max_bytes must be 64 KiB-100 MiB")
		case t.Language != "" && !isLangCode(t.Language):
			return errors.New("config: voice.transcription.language must be a two-letter ISO-639-1 code such as en")
		}
	}
	if s := v.Speech; s.On() {
		if err := check("voice.speech", s.Provider, s.Model, s.AllowedRoles, s.Timeout, s.Price); err != nil {
			return err
		}
		switch {
		case SpeechFormats[s.Format] == "":
			return errors.New("config: voice.speech.format must be mp3, opus, aac, flac or wav")
		case s.MaxChars < 100 || s.MaxChars > 20000:
			return errors.New("config: voice.speech.max_chars must be 100-20000")
		case len(s.Voice) > 64 || strings.ContainsAny(s.Voice, "\"\\\n\r"):
			return errors.New("config: voice.speech.voice: at most 64 characters, no quotes or line breaks")
		}
	}
	return nil
}

func isLangCode(s string) bool {
	if len(s) != 2 {
		return false
	}
	for _, r := range s {
		if r < 'a' || r > 'z' {
			return false
		}
	}
	return true
}
