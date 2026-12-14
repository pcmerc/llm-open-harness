package sandbox

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/egress"
)

func TestCheckEgressNetwork(t *testing.T) {
	ok := `{"Driver":"bridge","Internal":true,"EnableIPv6":false,"Options":{"com.docker.network.bridge.inhibit_ipv4":"true"}}`
	if err := CheckEgressNetwork("n", []byte(ok)); err != nil {
		t.Fatal(err)
	}
	for name, bad := range map[string]string{
		"not internal": `{"Driver":"bridge","Internal":false,"Options":{"com.docker.network.bridge.inhibit_ipv4":"true"}}`,
		"host gateway": `{"Driver":"bridge","Internal":true,"Options":{}}`,
		"ipv6":         `{"Driver":"bridge","Internal":true,"EnableIPv6":true,"Options":{"com.docker.network.bridge.inhibit_ipv4":"true"}}`,
		"driver":       `{"Driver":"macvlan","Internal":true,"Options":{"com.docker.network.bridge.inhibit_ipv4":"true"}}`,
		"garbage":      `nope`,
	} {
		if CheckEgressNetwork("n", []byte(bad)) == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDockerProxyArgs(t *testing.T) {
	d := &Docker{cfg: config.Sandbox{Image: "alpine:3.25", Network: "proxy", Egress: config.Egress{DockerNetwork: "harness-egress"}}}
	secret := "http://harness:SECRET-GRANT@egress-relay:3128"
	args := strings.Join(d.Args("x", Request{Workspace: "/w", Command: "true", ProxyURL: secret}), " ")
	if !strings.Contains(args, "--network harness-egress") || !strings.Contains(args, "--env HTTPS_PROXY ") {
		t.Fatalf("args: %s", args)
	}
	if strings.Contains(args, "SECRET-GRANT") {
		t.Fatal("the grant must not appear on the docker command line")
	}
	args = strings.Join(d.Args("x", Request{Workspace: "/w", Command: "true"}), " ")
	if !strings.Contains(args, "--network none") || strings.Contains(args, "PROXY") {
		t.Fatalf("no grant must mean no network: %s", args)
	}
}

// TestDockerEgressProxy runs real sandboxes on an internal network whose
// only exit is a relay container forwarding to an in-test egress proxy.
func TestDockerEgressProxy(t *testing.T) {
	if testing.Short() || runtime.GOOS != "linux" {
		t.Skip("needs docker on linux")
	}
	if err := exec.Command("docker", "info").Run(); err != nil {
		t.Skip("docker not available")
	}
	ctx := context.Background()
	docker := func(args ...string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, "docker", args...).CombinedOutput()
		if err != nil {
			t.Fatalf("docker %v: %v\n%s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	suffix := fmt.Sprint(time.Now().UnixNano())
	netName := "olh-egress-test-" + suffix
	docker("network", "create", "--internal", "-o", "com.docker.network.bridge.inhibit_ipv4=true", netName)
	t.Cleanup(func() { _ = exec.Command("docker", "network", "rm", netName).Run() })

	// The proxy listens on the default bridge's gateway, where the relay
	// container (but not the sandboxes) can reach it.
	gw := docker("network", "inspect", "bridge", "--format", "{{(index .IPAM.Config 0).Gateway}}")
	ln, err := net.Listen("tcp", net.JoinHostPort(gw, "0"))
	if err != nil {
		t.Skipf("cannot listen on the docker bridge gateway %s: %v", gw, err)
	}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "hello-egress")
	}))
	defer upstream.Close()
	key := egress.DeriveKey([]byte("test-pepper"))
	p := &egress.Proxy{Key: key, Allowed: []string{"allowed.example.com"}, Ports: []int{80},
		Lookup: func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("93.184.215.14")}, nil
		},
		Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, network, upstream.Listener.Addr().String())
		}}
	ps := egress.NewServer("", p)
	go ps.Serve(ln)
	defer ps.Close()

	// The relay is the harness binary's egress-relay subcommand.
	bin := filepath.Join(t.TempDir(), "harness-server")
	build := exec.Command("go", "build", "-o", bin, "../../cmd/harness-server")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build relay: %v\n%s", err, out)
	}
	relayName := "olh-relay-" + suffix
	docker("run", "-d", "--rm", "--name", relayName, "--network", "bridge", "-v", bin+":/relay:ro", "alpine:3.25",
		"/relay", "egress-relay", "-listen", ":3128", "-to", ln.Addr().String())
	t.Cleanup(func() { _ = exec.Command("docker", "rm", "-f", relayName).Run() })
	docker("network", "connect", "--alias", "egress-relay", netName, relayName)

	inspect := docker("network", "inspect", "--format", "{{json .}}", netName)
	if err := CheckEgressNetwork(netName, []byte(inspect)); err != nil {
		t.Fatal(err)
	}
	d := &Docker{cfg: config.Sandbox{Image: "alpine:3.25", Memory: "128m", CPUs: "0.5", PidsLimit: 64, Network: "proxy", Timeout: 60 * time.Second,
		Egress: config.Egress{DockerNetwork: netName}}}
	iss := &egress.Issuer{Key: key, Address: "egress-relay:3128"}
	url, err := iss.ProxyURL("sess", "user", nil, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	res, err := d.Exec(ctx, Request{Workspace: t.TempDir(), ProxyURL: url, Command: `
		echo "allowed: $(wget -q -T 10 -O- http://allowed.example.com/ 2>&1)"
		echo "blocked: $(wget -q -T 10 -O- http://evil.example.com/ 2>&1 || echo refused)"
		echo "direct: $(wget -Y off -q -T 3 -O- http://1.1.1.1/ >/dev/null 2>&1 && echo REACHED || echo refused)"
		echo "proxy-host: $(wget -Y off -q -T 3 -O- http://` + ln.Addr().String() + `/ >/dev/null 2>&1 && echo REACHED || echo refused)"
		echo "dns: $(nslookup -timeout=3 example.com >/dev/null 2>&1 && echo resolved || echo refused)"`})
	if err != nil {
		t.Fatal(err)
	}
	out := res.Stdout
	t.Log(out, res.Stderr)
	if !strings.Contains(out, "allowed: hello-egress") {
		t.Fatalf("allowed host not reachable through the proxy:\n%s", out)
	}
	// Without the proxy nothing is reachable: not the internet, not the
	// proxy's host, not services on the docker host, and no DNS.
	for _, line := range strings.Split(out, "\n") {
		for _, k := range []string{"direct:", "proxy-host:", "dns:"} {
			if strings.HasPrefix(line, k) && !strings.HasSuffix(strings.TrimSpace(line), "refused") {
				t.Errorf("sandbox reached the network directly: %s", line)
			}
		}
		if strings.HasPrefix(line, "blocked:") && strings.Contains(line, "hello-egress") {
			t.Errorf("blocked host reached: %s", line)
		}
	}
	if !strings.Contains(out, "blocked: wget: server returned error: HTTP/1.1 403") {
		t.Errorf("blocked host should get the proxy's 403:\n%s", out)
	}

	// Without a grant (project turned network off) there is no network.
	res, err = d.Exec(ctx, Request{Workspace: t.TempDir(), Command: `ls /sys/class/net | tr '\n' ' '`})
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(res.Stdout) != "lo" {
		t.Fatalf("expected only loopback without a grant, got %q", res.Stdout)
	}
}
