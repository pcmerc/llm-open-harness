package config

import (
	"strings"
	"testing"
	"time"
)

func TestVoiceConfig(t *testing.T) {
	base := "sandbox: {mode: local, workspace_root: /tmp/ws}\nproviders:\n  - {name: audio, type: localai, base_url: \"http://127.0.0.1:9090/v1\"}\n  - {name: claude, type: anthropic, api_key_env: X}\n"
	c, err := Parse([]byte(base + "voice:\n  transcription: {provider: audio, model: whisper-1}\n  speech: {provider: audio, model: kokoro}\n"))
	if err != nil {
		t.Fatal(err)
	}
	v := c.Voice
	if v.Transcription.MaxSeconds != 120 || v.Transcription.MaxBytes != 25<<20 || v.Transcription.Timeout != time.Minute ||
		v.Speech.Voice != "alloy" || v.Speech.Format != "mp3" || v.Speech.MaxChars != 4000 || !v.MicrophoneOn() {
		t.Fatalf("defaults %+v", v)
	}
	if c, _ := Parse([]byte(base)); c.Voice.MicrophoneOn() {
		t.Error("microphone on without voice input")
	}
	for _, bad := range []string{
		"voice: {transcription: {provider: nope, model: m}}",
		"voice: {transcription: {provider: claude, model: m}}",
		"voice: {transcription: {provider: audio}}",
		"voice: {transcription: {provider: audio, model: m, max_seconds: 1000}}",
		"voice: {transcription: {provider: audio, model: m, language: english}}",
		"voice: {transcription: {provider: audio, model: m, allowed_roles: [boss]}}",
		"voice: {transcription: {provider: audio, model: m, price: {input: -1}}}",
		"voice: {speech: {provider: audio, model: m, format: ogg}}",
		"voice: {speech: {provider: audio, model: m, voice: \"a\\\"b\"}}",
		"voice: {speech: {provider: audio, model: m, max_chars: 50}}",
	} {
		if _, err := Parse([]byte(base + bad + "\n")); err == nil || !strings.Contains(err.Error(), "voice") {
			t.Errorf("%s: %v", bad, err)
		}
	}
}
