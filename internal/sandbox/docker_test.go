package sandbox

import (
	"context"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

func dockerOrSkip(t *testing.T) *Docker {
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker not available")
	}
	return &Docker{cfg: config.Sandbox{Image: "alpine:3.20", Memory: "128m", CPUs: "0.5", PidsLimit: 64, Network: "none", Timeout: 60 * time.Second}}
}

func TestDockerIsolation(t *testing.T) {
	d := dockerOrSkip(t)
	ws := t.TempDir()
	res, err := d.Exec(context.Background(), Request{Workspace: ws, Command: `
		echo ok > /workspace/out.txt && cat out.txt
		id -u
		(touch /etc/x 2>/dev/null && echo ROOTFS_WRITABLE) || echo rootfs-ro
		(wget -q -T 3 -O- http://1.1.1.1 >/dev/null 2>&1 && echo NETWORK_OPEN) || echo net-blocked
		env | grep -ci api_key || true`})
	if err != nil {
		t.Fatal(err)
	}
	out := res.Stdout
	t.Log(out, res.Stderr)
	for _, bad := range []string{"ROOTFS_WRITABLE", "NETWORK_OPEN"} {
		if strings.Contains(out, bad) {
			t.Errorf("sandbox weakness: %s", bad)
		}
	}
	lines := strings.Split(out, "\n")
	if len(lines) < 5 || lines[0] != "ok" || lines[1] == "0" || lines[4] != "0" {
		t.Errorf("unexpected output %q (want workspace writable, non-root uid, no API keys in env)", out)
	}
}

func TestDockerTimeout(t *testing.T) {
	d := dockerOrSkip(t)
	res, err := d.Exec(context.Background(), Request{Workspace: t.TempDir(), Command: "sleep 30", Timeout: 2 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if !res.TimedOut {
		t.Fatal("expected timeout")
	}
}

func TestLocalScrubsEnv(t *testing.T) {
	t.Setenv("ANTHROPIC_API_KEY", "sk-should-not-leak")
	l := &Local{cfg: config.Sandbox{Timeout: 10 * time.Second}}
	res, err := l.Exec(context.Background(), Request{Workspace: t.TempDir(), Command: "env"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(res.Stdout, "sk-should-not-leak") {
		t.Fatal("server secret leaked into tool environment")
	}
}

func TestOutputCap(t *testing.T) {
	l := &Local{cfg: config.Sandbox{Timeout: 10 * time.Second}}
	res, _ := l.Exec(context.Background(), Request{Workspace: t.TempDir(), Command: "yes | head -c 100000", MaxOutput: 1000})
	if len(res.Stdout) != 1000 || !res.Truncated {
		t.Fatalf("len=%d truncated=%v", len(res.Stdout), res.Truncated)
	}
}
