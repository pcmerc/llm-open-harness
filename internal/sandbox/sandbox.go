// Package sandbox executes untrusted shell commands produced by the model.
//
// The Docker executor is the production default: no network, read-only root
// filesystem, all capabilities dropped, no-new-privileges, pid/memory/cpu
// limits, non-root user, and only the session workspace mounted. The local
// executor provides no isolation and exists for development only.
package sandbox

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// Request is one command execution.
type Request struct {
	Command   string
	Workspace string // absolute host path of the session workspace
	Timeout   time.Duration
	MaxOutput int
	// ProxyURL is the egress proxy URL, carrying this command's grant, when
	// sandbox.network is proxy. Empty means no network at all.
	ProxyURL string
}

// proxyEnvNames are the variables tools read their proxy from.
var proxyEnvNames = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"}

// ProxyEnv returns the environment that points a sandbox at the egress
// proxy (empty when url is empty).
func ProxyEnv(url string) []string {
	if url == "" {
		return nil
	}
	env := make([]string, 0, len(proxyEnvNames)+2)
	for _, n := range proxyEnvNames {
		env = append(env, n+"="+url)
	}
	return append(env, "NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1")
}

// Result of an execution.
type Result struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Truncated bool   `json:"truncated"`
	Duration  time.Duration
}

// Executor runs commands in some isolation boundary.
type Executor interface {
	Exec(ctx context.Context, req Request) (*Result, error)
	Name() string
}

// ErrDisabled is returned when command execution is turned off.
var ErrDisabled = errors.New("command execution is disabled (sandbox.mode=none)")

// New picks an executor from config.
func New(ctx context.Context, cfg config.Sandbox) (Executor, error) {
	switch cfg.Mode {
	case "kubernetes":
		return newKubernetes(ctx, cfg)
	case "firecracker":
		return newFirecracker(cfg)
	case "docker":
		if _, err := exec.LookPath("docker"); err != nil {
			return nil, fmt.Errorf("sandbox: docker mode selected but docker CLI not found: %w", err)
		}
		d := &Docker{cfg: cfg}
		if cfg.Network == "proxy" {
			if err := d.checkEgressNetwork(ctx); err != nil {
				return nil, err
			}
		}
		return d, nil
	case "local":
		slog.Warn("sandbox.mode=local provides NO isolation; use only for trusted development")
		return &Local{cfg: cfg}, nil
	default:
		return disabled{}, nil
	}
}

type disabled struct{}

func (disabled) Name() string { return "none" }
func (disabled) Exec(context.Context, Request) (*Result, error) {
	return nil, ErrDisabled
}

// capped is a writer that keeps at most n bytes.
type capped struct {
	buf       bytes.Buffer
	n         int
	truncated bool
}

func (c *capped) Write(p []byte) (int, error) {
	room := c.n - c.buf.Len()
	if room <= 0 {
		c.truncated = true
		return len(p), nil
	}
	if len(p) > room {
		c.buf.Write(p[:room])
		c.truncated = true
		return len(p), nil
	}
	return c.buf.Write(p)
}

func defaults(req *Request, cfg config.Sandbox) {
	if req.Timeout <= 0 || req.Timeout > cfg.Timeout {
		req.Timeout = cfg.Timeout
	}
	if req.MaxOutput <= 0 {
		req.MaxOutput = 64 << 10
	}
}

// Docker runs each command in a fresh, locked-down container.
type Docker struct{ cfg config.Sandbox }

func (d *Docker) Name() string { return "docker" }

func randomName() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "harness-" + hex.EncodeToString(b)
}

// containerUser avoids running as root inside the container. When the
// server itself is non-root its uid is reused so bind-mounted files keep
// sane ownership.
func containerUser() string {
	uid, gid := os.Getuid(), os.Getgid()
	if uid == 0 {
		return "65534:65534"
	}
	return strconv.Itoa(uid) + ":" + strconv.Itoa(gid)
}

// network returns the docker network for req.
func (d *Docker) network(req Request) string {
	if d.cfg.Network != "proxy" {
		return d.cfg.Network
	}
	if req.ProxyURL == "" {
		return "none"
	}
	return d.cfg.Egress.DockerNetwork
}

// Args builds the docker argv; exported for tests/auditing. Proxy variables
// are passed by name only, so the grant never appears in a command line
// (which other users on the host could read); Exec puts the values in the
// docker CLI's own environment.
func (d *Docker) Args(name string, req Request) []string {
	args := []string{
		"run", "--rm", "-i", "--name", name,
		"--network", d.network(req),
		"--read-only",
		"--tmpfs", "/tmp:rw,noexec,nosuid,nodev,size=64m",
		"--cap-drop", "ALL",
		"--security-opt", "no-new-privileges",
		"--pids-limit", strconv.Itoa(d.cfg.PidsLimit),
		"--memory", d.cfg.Memory,
		"--memory-swap", d.cfg.Memory,
		"--cpus", d.cfg.CPUs,
		"--ulimit", "nofile=1024:1024",
		"--user", containerUser(),
		"--env", "HOME=/workspace",
		"--mount", "type=bind,source=" + req.Workspace + ",target=/workspace",
		"--workdir", "/workspace",
	}
	if d.cfg.Runtime != "" {
		args = append(args, "--runtime", d.cfg.Runtime)
	}
	for _, kv := range ProxyEnv(req.ProxyURL) {
		n, _, _ := strings.Cut(kv, "=")
		args = append(args, "--env", n)
	}
	// Command goes through stdin-free `sh -c` argv: no host shell involved.
	return append(args, d.cfg.Image, "sh", "-c", req.Command)
}

func (d *Docker) Exec(ctx context.Context, req Request) (*Result, error) {
	defaults(&req, d.cfg)
	if os.Getuid() == 0 {
		// Root server: the container runs as nobody, so hand it the workspace.
		// Safe against symlink tricks: Lchown never follows links, WalkDir does
		// not descend into them, and no container for this session is running
		// during the walk (runs are serialized by the session lease and each
		// container is removed before Exec returns).
		if err := chownTree(req.Workspace, 65534, 65534); err != nil {
			return nil, fmt.Errorf("sandbox: prepare workspace: %w", err)
		}
	}
	name := randomName()
	ctx2, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx2, "docker", d.Args(name, req)...)
	// The docker CLI itself gets a minimal env; the container gets none of ours.
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir()}
	if v := os.Getenv("DOCKER_HOST"); v != "" {
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+v)
	}
	if d.network(req) != "none" {
		cmd.Env = append(cmd.Env, ProxyEnv(req.ProxyURL)...)
	}
	res, err := run(ctx2, cmd, req)
	if res != nil && res.TimedOut {
		// Killing the CLI does not stop the container; do it explicitly.
		kctx, kcancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = exec.CommandContext(kctx, "docker", "rm", "-f", name).Run()
		kcancel()
	}
	return res, err
}

// checkEgressNetwork refuses to start unless the egress network exists, is
// internal (no route out) and gives the host no address on it, so
// sandboxes can reach neither the internet nor services on the host.
func (d *Docker) checkEgressNetwork(ctx context.Context) error {
	name := d.cfg.Egress.DockerNetwork
	ictx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ictx, "docker", "network", "inspect", "--format", "{{json .}}", name)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.TempDir()}
	if v := os.Getenv("DOCKER_HOST"); v != "" {
		cmd.Env = append(cmd.Env, "DOCKER_HOST="+v)
	}
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("sandbox: network: proxy needs docker network %q (%v); create it with: %s", name, err, egressNetworkCmd(name))
	}
	return CheckEgressNetwork(name, out)
}

func egressNetworkCmd(name string) string {
	return "docker network create --internal -o com.docker.network.bridge.inhibit_ipv4=true " + name
}

// CheckEgressNetwork validates `docker network inspect` output for the
// egress network; exported for tests.
func CheckEgressNetwork(name string, inspect []byte) error {
	var n struct {
		Driver     string            `json:"Driver"`
		Internal   bool              `json:"Internal"`
		EnableIPv6 bool              `json:"EnableIPv6"`
		Options    map[string]string `json:"Options"`
	}
	if err := json.Unmarshal(inspect, &n); err != nil {
		return fmt.Errorf("sandbox: inspect docker network %q: %w", name, err)
	}
	switch {
	case n.Driver != "bridge":
		return fmt.Errorf("sandbox: docker network %q must use the bridge driver; recreate it with: %s", name, egressNetworkCmd(name))
	case !n.Internal:
		return fmt.Errorf("sandbox: docker network %q is not internal, so sandboxes could bypass the egress proxy; recreate it with: %s", name, egressNetworkCmd(name))
	case n.EnableIPv6:
		return fmt.Errorf("sandbox: docker network %q has IPv6 enabled, which gives the host an address on it; recreate it with: %s", name, egressNetworkCmd(name))
	case n.Options["com.docker.network.bridge.inhibit_ipv4"] != "true":
		return fmt.Errorf("sandbox: docker network %q gives the host an address, so sandboxes could reach services on the host; recreate it with: %s", name, egressNetworkCmd(name))
	}
	return nil
}

func chownTree(root string, uid, gid int) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Lchown(p, uid, gid)
	})
}

// Local runs commands directly on the host. NOT a security boundary.
type Local struct{ cfg config.Sandbox }

func (l *Local) Name() string { return "local" }

func (l *Local) Exec(ctx context.Context, req Request) (*Result, error) {
	defaults(&req, l.cfg)
	ctx2, cancel := context.WithTimeout(ctx, req.Timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx2, "/bin/sh", "-c", req.Command)
	cmd.Dir = req.Workspace
	// Scrub environment: never leak server secrets (API keys, DB DSN).
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + req.Workspace, "LANG=C.UTF-8"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		// Kill the whole process group, not just sh.
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	return run(ctx2, cmd, req)
}

func run(ctx context.Context, cmd *exec.Cmd, req Request) (*Result, error) {
	stdout := &capped{n: req.MaxOutput}
	stderr := &capped{n: req.MaxOutput}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	cmd.WaitDelay = 5 * time.Second
	start := time.Now()
	err := cmd.Run()
	res := &Result{
		Stdout: stdout.buf.String(), Stderr: stderr.buf.String(),
		Truncated: stdout.truncated || stderr.truncated, Duration: time.Since(start),
	}
	if ctx.Err() == context.DeadlineExceeded {
		res.TimedOut = true
		res.ExitCode = -1
		return res, nil
	}
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			res.ExitCode = ee.ExitCode()
			return res, nil
		}
		return res, fmt.Errorf("sandbox: %w", err)
	}
	return res, nil
}
