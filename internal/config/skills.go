package config

import (
	"fmt"
	"time"
)

// Skills are reusable instructions: a SKILL.md, with optional text files,
// that users write or import and models load when a task calls for them.
// A user's skills are private until an administrator shares them.
type Skills struct {
	// Disabled hides Skills and refuses their API.
	Disabled bool `yaml:"disabled"`
	// MaxPerUser bounds the skills one user owns. Default 100.
	MaxPerUser int `yaml:"max_per_user"`
	// MaxBytes bounds the files of one skill together. Default 2 MiB,
	// at most 16 MiB.
	MaxBytes int64 `yaml:"max_bytes"`
	// MaxFiles bounds the files of one skill. Default 200.
	MaxFiles int          `yaml:"max_files"`
	GitHub   SkillsGitHub `yaml:"github"`
	Scripts  SkillScripts `yaml:"scripts"`
}

// SkillsGitHub lets administrators install skills from a GitHub repository
// at a pinned commit (Claude Code plugin layout or any folder of skills).
type SkillsGitHub struct {
	// Disabled turns installing from GitHub off.
	Disabled bool `yaml:"disabled"`
	// TokenEnv names an environment variable holding a GitHub token, for
	// private repositories or a higher rate limit. Optional.
	TokenEnv string `yaml:"token_env"`
	// MaxArchiveBytes bounds the downloaded archive and what it unpacks
	// to. Default 50 MiB, at most 500 MiB.
	MaxArchiveBytes int64 `yaml:"max_archive_bytes"`
}

// SkillScripts lets models run the scripts a skill bundles. Off by
// default. Scripts run in the sandbox with no network, only for roles that
// may run code.
type SkillScripts struct {
	Enabled bool `yaml:"enabled"`
	// Timeout bounds one script. Default 60s, at most sandbox.timeout.
	Timeout time.Duration `yaml:"timeout"`
}

func (s *Skills) applyDefaults() {
	if s.MaxPerUser == 0 {
		s.MaxPerUser = 100
	}
	if s.MaxBytes == 0 {
		s.MaxBytes = 2 << 20
	}
	if s.MaxFiles == 0 {
		s.MaxFiles = 200
	}
	if s.GitHub.MaxArchiveBytes == 0 {
		s.GitHub.MaxArchiveBytes = 50 << 20
	}
	if s.Scripts.Timeout == 0 {
		s.Scripts.Timeout = time.Minute
	}
}

func (c *Config) validateSkills() error {
	s := c.Skills
	if s.MaxPerUser < 1 || s.MaxPerUser > 10000 {
		return fmt.Errorf("config: skills.max_per_user must be 1-10000")
	}
	if s.MaxBytes < 1<<10 || s.MaxBytes > 16<<20 {
		return fmt.Errorf("config: skills.max_bytes must be 1 KiB-16 MiB")
	}
	if s.MaxFiles < 1 || s.MaxFiles > 2000 {
		return fmt.Errorf("config: skills.max_files must be 1-2000")
	}
	if s.GitHub.MaxArchiveBytes < 1<<20 || s.GitHub.MaxArchiveBytes > 500<<20 {
		return fmt.Errorf("config: skills.github.max_archive_bytes must be 1 MiB-500 MiB")
	}
	if s.GitHub.TokenEnv != "" && !envName.MatchString(s.GitHub.TokenEnv) {
		return fmt.Errorf("config: skills.github.token_env must name an environment variable (letters, digits, underscore), not hold the secret itself")
	}
	if !s.Scripts.Enabled {
		return nil
	}
	// Scripts must run isolated and offline: a real sandbox whose
	// commands get no network unless the egress proxy grants it (and
	// skill scripts never get a grant).
	switch c.Sandbox.Mode {
	case "docker", "kubernetes", "firecracker":
	default:
		return fmt.Errorf("config: skills.scripts needs sandbox.mode docker, kubernetes or firecracker (local gives no isolation)")
	}
	if c.Sandbox.Network != "none" && c.Sandbox.Network != "proxy" {
		return fmt.Errorf("config: skills.scripts needs sandbox.network none or proxy, so scripts run without network")
	}
	if s.Scripts.Timeout < time.Second || s.Scripts.Timeout > c.Sandbox.Timeout {
		return fmt.Errorf("config: skills.scripts.timeout must be between 1s and sandbox.timeout")
	}
	return nil
}
