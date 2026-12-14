package sandbox

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

// TestKubernetesE2E runs against a real cluster prepared by
// deploy/kubernetes/e2e-setup.sh (CI uses kind). It is skipped unless
// HARNESS_TEST_KUBE_API is set.
func TestKubernetesE2E(t *testing.T) {
	api := os.Getenv("HARNESS_TEST_KUBE_API")
	if api == "" {
		t.Skip("HARNESS_TEST_KUBE_API not set")
	}
	root := os.Getenv("HARNESS_TEST_KUBE_WORKSPACE_ROOT")
	cfg := config.Sandbox{
		Mode: "kubernetes", Image: "alpine:3.25", Memory: "256m", CPUs: "0.5", Network: "none",
		Timeout: 90 * time.Second, WorkspaceRoot: root,
		Kubernetes: config.KubernetesSandbox{
			Namespace: "harness-sandbox", WorkspacePVC: "harness-workspaces", APIServer: api,
			TokenEnv: "HARNESS_TEST_KUBE_TOKEN", CAFile: os.Getenv("HARNESS_TEST_KUBE_CA"),
		},
	}
	ctx := context.Background()
	ex, err := New(ctx, cfg) // also verifies the default-deny NetworkPolicy exists
	if err != nil {
		t.Fatal(err)
	}
	ws := filepath.Join(root, "e2e"+time.Now().Format("150405"))
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(ws, "in.txt"), []byte("from-host"), 0o644)

	res, err := ex.Exec(ctx, Request{Workspace: ws, Command: `
		cat in.txt; echo
		echo from-pod > out.txt
		id -u
		(touch /etc/x 2>/dev/null && echo ROOTFS_WRITABLE) || echo rootfs-ro
		(wget -q -T 5 -O- http://1.1.1.1 >/dev/null 2>&1 && echo NETWORK_OPEN) || echo net-blocked`})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("exit=%d output:\n%s", res.ExitCode, res.Stdout)
	lines := strings.Split(strings.TrimSpace(res.Stdout), "\n")
	if len(lines) < 4 || lines[0] != "from-host" || lines[1] == "0" || lines[2] != "rootfs-ro" || lines[3] != "net-blocked" {
		t.Fatalf("unexpected sandbox behaviour: %q", res.Stdout)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "out.txt")); string(b) != "from-pod\n" {
		t.Fatalf("pod write not visible on host: %q", b)
	}

	res, err = ex.Exec(ctx, Request{Workspace: ws, Command: "sleep 120", Timeout: 5 * time.Second})
	if err != nil || !res.TimedOut {
		t.Fatalf("timeout not enforced: %+v %v", res, err)
	}
}
