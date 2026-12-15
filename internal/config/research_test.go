package config

import (
	"strings"
	"testing"
	"time"
)

func TestResearchConfig(t *testing.T) {
	search := "chat: {web_search: {provider: searxng, url: 'https://search.example'}, "
	c, err := Parse([]byte(search + "research: {enabled: true}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	rc := c.Chat.Research
	if rc.MaxConcurrent != 4 || rc.Parallel != 3 || rc.PageChars != 12000 || rc.MaxSteps != 6 ||
		rc.Quick != (ResearchDepth{1, 4, 6, 5 * time.Minute}) || rc.Deep != (ResearchDepth{3, 20, 30, 20 * time.Minute}) {
		t.Fatalf("defaults %+v", rc)
	}
	if d, ok := rc.Depth("standard"); !ok || d.Pages != 15 {
		t.Fatalf("standard %+v", d)
	}
	if _, ok := rc.Depth("huge"); ok {
		t.Fatal("unknown depth")
	}
	// Longer than chat.run_timeout is fine: a depth's timeout bounds its runs.
	if _, err := Parse([]byte(search + "research: {enabled: true, deep: {timeout: 1h}}}\n")); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"chat: {research: {enabled: true}}",
		search + "web_fetch: {disabled: true}, research: {enabled: true}}",
		search + "research: {enabled: true, parallel: 20}}",
		search + "research: {enabled: true, page_chars: 10}}",
		search + "research: {enabled: true, max_steps: 50}}",
		search + "research: {enabled: true, quick: {rounds: 9}}}",
		search + "research: {enabled: true, standard: {searches: 500}}}",
		search + "research: {enabled: true, deep: {pages: 1000}}}",
		search + "research: {enabled: true, deep: {timeout: 2h}}}",
		search + "research: {enabled: true, allowed_roles: [wizard]}}",
		"chat: {disabled: true, web_search: {provider: searxng, url: 'https://search.example'}, research: {enabled: true}}",
	} {
		if _, err := Parse([]byte(bad + "\n")); err == nil || !strings.Contains(err.Error(), "chat.research") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
