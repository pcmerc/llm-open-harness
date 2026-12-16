package config

import "fmt"

// ChatAssistants are reusable assistants in Chat: instructions, knowledge
// files, a suggested (or locked) model, conversation starters, which
// modes start on and which MCP tools and skills they may use. Their owner
// shares them with named co-editors and with teams; sharing one with the
// whole organization needs an administrator's approval, and so does each
// later change to one that is shared that way. On by default.
type ChatAssistants struct {
	Disabled bool `yaml:"disabled"`
	// CreateRoles may make assistants; empty = every role that can start
	// chats. Everyone who can chat may use the assistants shared with
	// them.
	CreateRoles []string `yaml:"create_roles"`
	// MaxPerUser bounds the assistants one person owns (default 50).
	MaxPerUser int `yaml:"max_per_user"`
	// MaxFiles and MaxTotalBytes bound an assistant's knowledge files
	// (defaults 20 files and 4 MiB of text).
	MaxFiles      int   `yaml:"max_files"`
	MaxTotalBytes int64 `yaml:"max_total_bytes"`
	// MaxEditors bounds an assistant's co-editors (default 10).
	MaxEditors int `yaml:"max_editors"`
}

// CanCreate reports whether role may make assistants.
func (a ChatAssistants) CanCreate(role string) bool {
	if a.Disabled {
		return false
	}
	if len(a.CreateRoles) == 0 {
		return true
	}
	for _, r := range a.CreateRoles {
		if r == role {
			return true
		}
	}
	return false
}

func (c *Config) defaultAssistants() {
	a := &c.Chat.Assistants
	if a.MaxPerUser == 0 {
		a.MaxPerUser = 50
	}
	if a.MaxFiles == 0 {
		a.MaxFiles = 20
	}
	if a.MaxTotalBytes == 0 {
		a.MaxTotalBytes = 4 << 20
	}
	if a.MaxEditors == 0 {
		a.MaxEditors = 10
	}
}

func (c *Config) validateAssistants() error {
	a := c.Chat.Assistants
	bad := func(f string, v ...any) error { return fmt.Errorf("config: chat.assistants."+f, v...) }
	switch {
	case a.MaxPerUser < 1 || a.MaxPerUser > 1000:
		return bad("max_per_user must be 1-1000")
	case a.MaxFiles < 1 || a.MaxFiles > 200:
		return bad("max_files must be 1-200")
	case a.MaxTotalBytes < 1<<10 || a.MaxTotalBytes > 64<<20:
		return bad("max_total_bytes must be 1 KiB-64 MiB")
	case a.MaxEditors < 1 || a.MaxEditors > 100:
		return bad("max_editors must be 1-100")
	}
	for _, r := range a.CreateRoles {
		if !validRoles[r] {
			return bad("create_roles: unknown role %q", r)
		}
	}
	return nil
}
