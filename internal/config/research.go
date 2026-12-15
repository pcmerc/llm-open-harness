package config

import (
	"fmt"
	"time"
)

// ChatResearch is deep research in Chat: the user turns on Research for a
// message, the model drafts a plan (questions and searches) the user can
// edit, and once started the app searches the web, reads the pages and
// the chat's and project's files, takes notes on each with the chat's
// model, and has it write a report with numbered citations, saved as an
// artifact. It works with every model: the app drives the steps, so no
// tool calling is needed. Needs chat.web_search. Off by default.
type ChatResearch struct {
	Enabled bool `yaml:"enabled"`
	// AllowedRoles may run research; empty = all roles that can write
	// messages.
	AllowedRoles []string `yaml:"allowed_roles"`
	// MaxConcurrent bounds research runs at once on this server (default
	// 4); later ones wait for a free slot.
	MaxConcurrent int `yaml:"max_concurrent"`
	// Parallel is how many pages one run reads and takes notes on at once
	// (default 3, at most 8).
	Parallel int `yaml:"parallel"`
	// PageChars bounds the text of one page or file the model takes notes
	// on (default 12000, 1000-100000; smaller for models with small
	// context windows).
	PageChars int `yaml:"page_chars"`
	// MaxSteps bounds the questions in a plan (default 6, at most 12).
	MaxSteps int `yaml:"max_steps"`
	// Quick, Standard and Deep are the depths the user picks from.
	Quick    ResearchDepth `yaml:"quick"`
	Standard ResearchDepth `yaml:"standard"`
	Deep     ResearchDepth `yaml:"deep"`
}

// ResearchDepth bounds one research run.
type ResearchDepth struct {
	// Rounds of searching: the plan's searches, then follow-up searches
	// the model asks for to fill gaps (1-5).
	Rounds int `yaml:"rounds"`
	// Searches bounds the web searches of a run, follow-ups included (1-50).
	Searches int `yaml:"searches"`
	// Pages bounds the web pages read (1-100).
	Pages int `yaml:"pages"`
	// Timeout bounds the whole run, report included (1m-1h).
	Timeout time.Duration `yaml:"timeout"`
}

// Research depth names.
const (
	ResearchQuick    = "quick"
	ResearchStandard = "standard"
	ResearchDeep     = "deep"
)

// ResearchDepths names the depths in order.
var ResearchDepths = []string{ResearchQuick, ResearchStandard, ResearchDeep}

// Depth returns a depth by name.
func (c ChatResearch) Depth(name string) (ResearchDepth, bool) {
	switch name {
	case ResearchQuick:
		return c.Quick, true
	case ResearchStandard:
		return c.Standard, true
	case ResearchDeep:
		return c.Deep, true
	}
	return ResearchDepth{}, false
}

func (c *Config) defaultResearch() {
	rc := &c.Chat.Research
	def := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	def(&rc.MaxConcurrent, 4)
	def(&rc.Parallel, 3)
	def(&rc.PageChars, 12000)
	def(&rc.MaxSteps, 6)
	depth := func(d *ResearchDepth, rounds, searches, pages int, timeout time.Duration) {
		def(&d.Rounds, rounds)
		def(&d.Searches, searches)
		def(&d.Pages, pages)
		if d.Timeout == 0 {
			d.Timeout = timeout
		}
	}
	depth(&rc.Quick, 1, 4, 6, 5*time.Minute)
	depth(&rc.Standard, 2, 10, 15, 10*time.Minute)
	depth(&rc.Deep, 3, 20, 30, 20*time.Minute)
}

func (c *Config) validateResearch() error {
	rc := c.Chat.Research
	bad := func(f string, a ...any) error { return fmt.Errorf("config: chat.research."+f, a...) }
	if !rc.Enabled {
		return nil
	}
	switch {
	case c.Chat.Disabled:
		return bad("enabled: Chat is turned off (chat.disabled)")
	case c.Chat.WebSearch.Provider == "":
		return bad("enabled needs web search: set chat.web_search.provider")
	case c.Chat.WebFetch.Disabled:
		return bad("enabled needs reading web pages: chat.web_fetch.disabled is set")
	case rc.MaxConcurrent < 1 || rc.MaxConcurrent > 64:
		return bad("max_concurrent must be 1-64")
	case rc.Parallel < 1 || rc.Parallel > 8:
		return bad("parallel must be 1-8")
	case rc.PageChars < 1000 || rc.PageChars > 100000:
		return bad("page_chars must be 1000-100000")
	case rc.MaxSteps < 1 || rc.MaxSteps > 12:
		return bad("max_steps must be 1-12")
	}
	for _, name := range ResearchDepths {
		d, _ := rc.Depth(name)
		switch {
		case d.Rounds < 1 || d.Rounds > 5:
			return bad("%s.rounds must be 1-5", name)
		case d.Searches < 1 || d.Searches > 50:
			return bad("%s.searches must be 1-50", name)
		case d.Pages < 1 || d.Pages > 100:
			return bad("%s.pages must be 1-100", name)
		case d.Timeout < time.Minute || d.Timeout > time.Hour:
			return bad("%s.timeout must be 1m-1h", name)
		}
	}
	for _, r := range rc.AllowedRoles {
		if !validRoles[r] {
			return bad("allowed_roles: unknown role %q", r)
		}
	}
	return nil
}
