package config

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// ChatCode is code execution in Chat: models that call tools get a
// run_code tool, and the Analyze button lets every model run Python by
// writing it in a code block. Code runs in the sandbox (sandbox.mode)
// with no network, on a copy of the chat's files; files a run writes are
// kept with the chat, encrypted like attachments. Off by default.
type ChatCode struct {
	Enabled bool `yaml:"enabled"`
	// Image is the container image runs use with sandbox.mode docker or
	// kubernetes (default: sandbox.image). The published sandbox-analysis
	// image has pandas, numpy, scipy, matplotlib, openpyxl, xlrd, pyarrow
	// and tabulate.
	Image string `yaml:"image"`
	// Rootfs is the root filesystem runs use with sandbox.mode firecracker
	// (default: sandbox.firecracker.rootfs). It needs the guest agent as
	// /sbin/init and python3.
	Rootfs string `yaml:"rootfs"`
	// Memory overrides sandbox.memory for runs, e.g. 1g.
	Memory string `yaml:"memory"`
	// Timeout bounds one run (default 60s, at most 10m and chat.run_timeout).
	Timeout time.Duration `yaml:"timeout"`
	// MaxRuns bounds the runs in one answer (default 8, at most 20).
	MaxRuns int `yaml:"max_runs"`
	// MaxRounds bounds the code blocks a model without tool calling may
	// run in one Analyze answer (default 3, at most 10).
	MaxRounds int `yaml:"max_rounds"`
	// MaxOutputBytes is how much of a run's printed output goes back to
	// the model and the user (default 32 KiB, at most 256 KiB).
	MaxOutputBytes int `yaml:"max_output_bytes"`
	// MaxCodeBytes bounds the code of one run (default 64 KiB, at most 1 MiB).
	MaxCodeBytes int `yaml:"max_code_bytes"`
	// MaxFileBytes bounds one file a run writes that is kept (default 20 MiB,
	// at most 100 MiB); bigger files are left out.
	MaxFileBytes int64 `yaml:"max_file_bytes"`
	// MaxFiles bounds the new or changed files kept from one run (default
	// 20, at most 100).
	MaxFiles int `yaml:"max_files"`
	// MaxWorkspaceBytes bounds the chat's files copied in for a run
	// (default 100 MiB, at most 2 GiB); the newest are copied first.
	MaxWorkspaceBytes int64 `yaml:"max_workspace_bytes"`
	// MaxConcurrent bounds runs at once on this server (default 4).
	MaxConcurrent int `yaml:"max_concurrent"`
	// Approval is never (default: runs start at once, and the code is
	// shown in the chat) or always (the user approves each run).
	Approval string `yaml:"approval"`
	// AllowedRoles may run code; empty = all roles that can write messages.
	AllowedRoles []string `yaml:"allowed_roles"`
	// AllowUnsandboxed allows sandbox.mode local, which runs code on the
	// server itself with no isolation. Development only.
	AllowUnsandboxed bool `yaml:"allow_unsandboxed"`
}

// Code approval modes.
const (
	CodeApprovalNever  = "never"
	CodeApprovalAlways = "always"
)

var memoryRe = regexp.MustCompile(`^[1-9][0-9]*[kKmMgG]?$`)

// CodeSandbox is the sandbox configuration code runs in Chat use: the
// configured sandbox with the code image, memory and timeout, and never
// any network, whatever sandbox.network says.
func (c *Config) CodeSandbox() Sandbox {
	s := c.Sandbox
	cc := c.Chat.Code
	if cc.Image != "" {
		s.Image = cc.Image
	}
	if cc.Rootfs != "" {
		s.Firecracker.Rootfs = cc.Rootfs
	}
	if cc.Memory != "" {
		s.Memory = cc.Memory
	}
	s.Timeout = cc.Timeout
	s.Network = "none"
	return s
}

func (c *Config) defaultCode() {
	cc := &c.Chat.Code
	def := func(p *int, v int) {
		if *p == 0 {
			*p = v
		}
	}
	if cc.Timeout == 0 {
		cc.Timeout = 60 * time.Second
	}
	def(&cc.MaxRuns, 8)
	def(&cc.MaxRounds, 3)
	def(&cc.MaxOutputBytes, 32<<10)
	def(&cc.MaxCodeBytes, 64<<10)
	def(&cc.MaxFiles, 20)
	def(&cc.MaxConcurrent, 4)
	if cc.MaxFileBytes == 0 {
		cc.MaxFileBytes = 20 << 20
	}
	if cc.MaxWorkspaceBytes == 0 {
		cc.MaxWorkspaceBytes = 100 << 20
	}
	if cc.Approval == "" {
		cc.Approval = CodeApprovalNever
	}
}

func (c *Config) validateCode() error {
	cc := c.Chat.Code
	bad := func(f string, a ...any) error { return fmt.Errorf("config: chat.code."+f, a...) }
	if !cc.Enabled {
		return nil
	}
	switch c.Sandbox.Mode {
	case "docker", "kubernetes", "firecracker":
	case "local":
		if !cc.AllowUnsandboxed {
			return bad("enabled: sandbox.mode local runs code on the server with no isolation; use docker, kubernetes or firecracker (or set chat.code.allow_unsandboxed for development)")
		}
	default:
		return bad("enabled needs a sandbox: set sandbox.mode to docker, kubernetes or firecracker")
	}
	if c.Chat.Disabled {
		return bad("enabled: Chat is turned off (chat.disabled)")
	}
	switch {
	case cc.Image != "" && (c.Sandbox.Mode != "docker" && c.Sandbox.Mode != "kubernetes"):
		return bad("image is for sandbox.mode docker or kubernetes")
	case cc.Rootfs != "" && c.Sandbox.Mode != "firecracker":
		return bad("rootfs is for sandbox.mode firecracker")
	case strings.ContainsAny(cc.Image, " \t\r\n") || strings.HasPrefix(cc.Image, "-"):
		return bad("image: not an image reference")
	case cc.Memory != "" && !memoryRe.MatchString(cc.Memory):
		return bad("memory: a size such as 512m or 2g")
	case cc.Timeout < time.Second || cc.Timeout > 10*time.Minute || cc.Timeout > c.Chat.RunTimeout:
		return bad("timeout must be 1s-10m and at most chat.run_timeout")
	case cc.MaxRuns < 1 || cc.MaxRuns > 20:
		return bad("max_runs must be 1-20")
	case cc.MaxRounds < 1 || cc.MaxRounds > 10:
		return bad("max_rounds must be 1-10")
	case cc.MaxOutputBytes < 1<<10 || cc.MaxOutputBytes > 256<<10:
		return bad("max_output_bytes must be 1 KiB-256 KiB")
	case cc.MaxCodeBytes < 1<<10 || cc.MaxCodeBytes > 1<<20:
		return bad("max_code_bytes must be 1 KiB-1 MiB")
	case cc.MaxFileBytes < 1<<10 || cc.MaxFileBytes > 100<<20:
		return bad("max_file_bytes must be 1 KiB-100 MiB")
	case cc.MaxFiles < 1 || cc.MaxFiles > 100:
		return bad("max_files must be 1-100")
	case cc.MaxWorkspaceBytes < 1<<20 || cc.MaxWorkspaceBytes > 2<<30:
		return bad("max_workspace_bytes must be 1 MiB-2 GiB")
	case cc.MaxConcurrent < 1 || cc.MaxConcurrent > 64:
		return bad("max_concurrent must be 1-64")
	case cc.Approval != CodeApprovalNever && cc.Approval != CodeApprovalAlways:
		return bad("approval must be never or always")
	}
	for _, r := range cc.AllowedRoles {
		if !validRoles[r] {
			return bad("allowed_roles: unknown role %q", r)
		}
	}
	return nil
}
