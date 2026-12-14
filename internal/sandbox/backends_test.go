package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/sandbox/fcproto"
)

// fakeKube is a minimal pod API: pods "run" by executing the command locally
// in the workspace so the whole executor flow is exercised.
type fakeKube struct {
	mu      sync.Mutex
	root    string
	created []map[string]any
	deleted []string
	logs    map[string]string
	exit    map[string]int
	authOK  bool
}

func (f *fakeKube) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("Authorization") != "Bearer test-token" {
		f.authOK = false
		w.WriteHeader(401)
		return
	}
	p := r.URL.Path
	switch {
	case r.Method == "POST" && strings.HasSuffix(p, "/pods"):
		var pod map[string]any
		json.NewDecoder(r.Body).Decode(&pod)
		f.created = append(f.created, pod)
		name := "harness-sbx-" + string(rune('a'+len(f.created)))
		c := pod["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
		cmd := c["command"].([]any)[2].(string)
		sub := c["volumeMounts"].([]any)[0].(map[string]any)["subPath"].(string)
		res, _ := (&Local{cfg: config.Sandbox{Timeout: 10 * time.Second}}).Exec(context.Background(),
			Request{Command: cmd, Workspace: filepath.Join(f.root, sub), MaxOutput: 1 << 20})
		f.logs[name], f.exit[name] = res.Stdout+res.Stderr, res.ExitCode
		json.NewEncoder(w).Encode(map[string]any{"metadata": map[string]any{"name": name}})
	case r.Method == "GET" && strings.HasSuffix(p, "/log"):
		io.WriteString(w, f.logs[strings.Split(p, "/")[6]])
	case r.Method == "GET" && strings.Contains(p, "/pods/"):
		name := strings.Split(p, "/")[6]
		json.NewEncoder(w).Encode(map[string]any{"status": map[string]any{"phase": "Succeeded",
			"containerStatuses": []any{map[string]any{"state": map[string]any{"terminated": map[string]any{"exitCode": f.exit[name]}}}}}})
	case r.Method == "DELETE":
		f.deleted = append(f.deleted, p)
	case strings.HasSuffix(p, "/networkpolicies"):
		json.NewEncoder(w).Encode(map[string]any{"items": []any{}})
	default:
		w.WriteHeader(404)
	}
}

func TestKubernetesExecutor(t *testing.T) {
	root := t.TempDir()
	fk := &fakeKube{root: root, logs: map[string]string{}, exit: map[string]int{}, authOK: true}
	srv := httptest.NewTLSServer(fk)
	defer srv.Close()
	cfg := config.Sandbox{Image: "alpine:3.25", Memory: "512m", CPUs: "1", Network: "none", Timeout: 30 * time.Second,
		WorkspaceRoot: root, Runtime: "gvisor",
		Kubernetes: config.KubernetesSandbox{Namespace: "sbx", WorkspacePVC: "ws"}}
	k := NewKubernetesForTest(cfg, srv.URL, srv.Client(), "test-token")

	ws := filepath.Join(root, "0123abcd")
	os.MkdirAll(ws, 0o755)
	res, err := k.Exec(context.Background(), Request{Command: "echo hi > f; cat f; exit 4", Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 4 || strings.TrimSpace(res.Stdout) != "hi" {
		t.Fatalf("result %+v", res)
	}
	if len(fk.deleted) != 1 {
		t.Fatal("pod not deleted after run")
	}

	// Security properties of the pod spec.
	spec := fk.created[0]["spec"].(map[string]any)
	c := spec["containers"].([]any)[0].(map[string]any)
	sc := c["securityContext"].(map[string]any)
	psc := spec["securityContext"].(map[string]any)
	checks := map[string]bool{
		"no SA token":        spec["automountServiceAccountToken"] == false,
		"no service links":   spec["enableServiceLinks"] == false,
		"no host network":    spec["hostNetwork"] == false,
		"runtime class":      spec["runtimeClassName"] == "gvisor",
		"deadline":           spec["activeDeadlineSeconds"] != nil,
		"non-root":           psc["runAsNonRoot"] == true && psc["runAsUser"].(float64) > 0,
		"seccomp":            psc["seccompProfile"].(map[string]any)["type"] == "RuntimeDefault",
		"no priv escalation": sc["allowPrivilegeEscalation"] == false && sc["privileged"] == false,
		"read-only rootfs":   sc["readOnlyRootFilesystem"] == true,
		"drop all caps":      sc["capabilities"].(map[string]any)["drop"].([]any)[0] == "ALL",
		"memory limit (Mi)":  c["resources"].(map[string]any)["limits"].(map[string]any)["memory"] == "512Mi",
		"workspace subPath":  c["volumeMounts"].([]any)[0].(map[string]any)["subPath"] == "0123abcd",
		"sandbox label":      fk.created[0]["metadata"].(map[string]any)["labels"].(map[string]any)[sandboxLabel] == "true",
	}
	for name, ok := range checks {
		if !ok {
			t.Errorf("pod spec: %s", name)
		}
	}

	// Workspaces outside workspace_root are refused (no subPath escape).
	if _, err := k.Exec(context.Background(), Request{Command: "true", Workspace: filepath.Dir(root)}); err == nil {
		t.Fatal("workspace outside root accepted")
	}
	// network=none requires a default-deny policy; the fake has none.
	if err := k.checkNetworkPolicy(context.Background()); err == nil || !strings.Contains(err.Error(), "NetworkPolicy") {
		t.Fatalf("missing NetworkPolicy not detected: %v", err)
	}
	if !fk.authOK {
		t.Fatal("request without bearer token")
	}
}

// fakeVsockBridge emulates Firecracker's host-side vsock UDS: accept,
// answer the CONNECT handshake, then run the real guest handler.
func fakeVsockBridge(t *testing.T) (string, func()) {
	dir, _ := os.MkdirTemp("", "fc")
	sock := filepath.Join(dir, "v.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	guestWS := filepath.Join(dir, "guest-ws")
	os.Mkdir(guestWS, 0o755)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		br := bufio.NewReader(c)
		line, _ := br.ReadString('\n')
		if line != "CONNECT 1024\n" {
			return
		}
		io.WriteString(c, "OK 1073741824\n")
		fcproto.Serve(struct {
			io.Reader
			io.Writer
		}{br, c}, guestWS, fcproto.ShellRunner(nil), fcproto.DefaultLimits)
	}()
	return sock, func() { ln.Close(); os.RemoveAll(dir) }
}

func TestFirecrackerExecutorFlow(t *testing.T) {
	cfg := config.Sandbox{Network: "none", Memory: "512m", CPUs: "1", Timeout: 30 * time.Second}
	fc := NewFirecrackerForTest(cfg, func(ctx context.Context, id string) (string, func(), error) {
		s, stop := fakeVsockBridge(t)
		return s, stop, nil
	})
	ws := t.TempDir()
	os.WriteFile(filepath.Join(ws, "in.txt"), []byte("data"), 0o644)
	res, err := fc.Exec(context.Background(), Request{Command: "cat in.txt; echo out > out.txt", Workspace: ws})
	if err != nil {
		t.Fatal(err)
	}
	if res.ExitCode != 0 || res.Stdout != "data" {
		t.Fatalf("%+v", res)
	}
	if b, _ := os.ReadFile(filepath.Join(ws, "out.txt")); string(b) != "out\n" {
		t.Fatal("workspace changes not synced back")
	}
}

func TestFirecrackerVMConfigHasNoNetwork(t *testing.T) {
	f := &Firecracker{cfg: config.Sandbox{CPUs: "2", Memory: "1g"}}
	b, _ := f.VMConfig("/k", "/r", "/v.sock")
	var m map[string]any
	json.Unmarshal(b, &m)
	if _, ok := m["network-interfaces"]; ok {
		t.Fatal("VM must have no network interfaces")
	}
	d := m["drives"].([]any)[0].(map[string]any)
	mc := m["machine-config"].(map[string]any)
	if d["is_read_only"] != true || mc["mem_size_mib"].(float64) != 1024 || mc["vcpu_count"].(float64) != 2 {
		t.Fatalf("config %s", b)
	}
	if _, err := newFirecracker(config.Sandbox{Network: "bridge"}); err == nil {
		t.Fatal("bridge networking must be refused")
	}
}

func TestKubernetesProxyEnv(t *testing.T) {
	k := NewKubernetesForTest(config.Sandbox{Image: "alpine:3.25", Memory: "128m", CPUs: "1", Network: "proxy", WorkspaceRoot: "/ws",
		Kubernetes: config.KubernetesSandbox{Namespace: "sbx", WorkspacePVC: "pvc"}}, "http://unused", nil, "")
	spec, err := k.PodSpec(Request{Workspace: "/ws/s1", Command: "true", ProxyURL: "http://harness:g@10.0.0.9:3128", Timeout: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(spec)
	if !strings.Contains(string(b), `"name":"HTTPS_PROXY","value":"http://harness:g@10.0.0.9:3128"`) {
		t.Fatalf("pod env lacks the proxy: %s", b)
	}
	spec, _ = k.PodSpec(Request{Workspace: "/ws/s1", Command: "true", Timeout: time.Minute})
	if b, _ := json.Marshal(spec); strings.Contains(string(b), "PROXY") {
		t.Fatalf("no grant, no proxy env: %s", b)
	}
}
