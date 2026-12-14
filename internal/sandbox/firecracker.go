package sandbox

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
	"github.com/pcmerc/llm-open-harness/internal/sandbox/fcproto"
)

// Firecracker runs every command in a fresh microVM: its own kernel, a
// read-only rootfs, no network device, and only a vsock channel to the
// host. With sandbox.network: proxy, the guest agent relays the command's
// proxy connections over vsock to a per-VM host socket on which the server
// serves its egress proxy; there is still no network device or route. The workspace travels in and out as a tar (see fcproto); the
// returned archive is treated as hostile.
//
// Production deployments should set `jailer`, which chroots the VMM, drops
// it to a dedicated uid/gid, and puts it in its own namespaces and cgroup.
type Firecracker struct {
	cfg config.Sandbox
	fc  config.FirecrackerSandbox
	// dial connects to the guest agent; replaced in tests.
	launch func(ctx context.Context, id string, vmCfg []byte) (vm *runningVM, err error)
	// serveEgress serves the egress proxy on one VM's listener until the
	// listener is closed (network: proxy).
	serveEgress func(net.Listener)
}

// SetEgress sets how the egress proxy is served to a VM (network: proxy).
func (f *Firecracker) SetEgress(serve func(net.Listener)) { f.serveEgress = serve }

type runningVM struct {
	cmd     *exec.Cmd
	vsock   string // host path of the vsock UDS
	cleanup func()
}

func newFirecracker(cfg config.Sandbox) (*Firecracker, error) {
	if cfg.Network != "none" && cfg.Network != "proxy" {
		return nil, errors.New("sandbox: firecracker supports network none or proxy (no tap devices are created)")
	}
	f := &Firecracker{cfg: cfg, fc: cfg.Firecracker}
	if f.fc.Binary == "" {
		f.fc.Binary = "firecracker"
	}
	if _, err := exec.LookPath(f.fc.Binary); err != nil {
		return nil, fmt.Errorf("sandbox: firecracker binary: %w", err)
	}
	if _, err := os.Stat("/dev/kvm"); err != nil {
		return nil, fmt.Errorf("sandbox: firecracker needs /dev/kvm: %w", err)
	}
	for _, p := range []string{f.fc.Kernel, f.fc.Rootfs} {
		if _, err := os.Stat(p); err != nil {
			return nil, fmt.Errorf("sandbox: firecracker: %w", err)
		}
	}
	if f.fc.Jailer == "" {
		slog.Warn("sandbox: firecracker without jailer; the VMM runs unconfined as the server user")
	}
	if f.fc.StateDir == "" {
		f.fc.StateDir = filepath.Join(os.TempDir(), "harness-fc")
	}
	if err := os.MkdirAll(f.fc.StateDir, 0o700); err != nil {
		return nil, err
	}
	f.launch = f.launchVM
	return f, nil
}

func (f *Firecracker) Name() string { return "firecracker" }

// memMiB converts docker-style sizes to MiB for the VM.
func memMiB(s string) int {
	s = strings.ToLower(strings.TrimSpace(s))
	mult := 1
	switch {
	case strings.HasSuffix(s, "g"):
		mult, s = 1024, strings.TrimSuffix(s, "g")
	case strings.HasSuffix(s, "m"):
		s = strings.TrimSuffix(s, "m")
	}
	n, err := strconv.Atoi(s)
	if err != nil || n <= 0 {
		return 512
	}
	return n * mult
}

// VMConfig builds the Firecracker JSON config. Paths are as seen by the VMM
// (inside the chroot when the jailer is used). There is deliberately no
// "network-interfaces" section.
func (f *Firecracker) VMConfig(kernel, rootfs, vsock string) ([]byte, error) {
	vcpus, _ := strconv.ParseFloat(f.cfg.CPUs, 64)
	if vcpus < 1 {
		vcpus = 1
	}
	return json.Marshal(map[string]any{
		"boot-source": map[string]any{
			"kernel_image_path": kernel,
			"boot_args":         "console=ttyS0 reboot=k panic=1 pci=off ro init=/sbin/fc-agent",
		},
		"drives": []any{map[string]any{
			"drive_id": "rootfs", "path_on_host": rootfs, "is_root_device": true, "is_read_only": true,
		}},
		"machine-config": map[string]any{"vcpu_count": int(vcpus), "mem_size_mib": memMiB(f.cfg.Memory), "smt": false},
		"vsock":          map[string]any{"guest_cid": 3, "uds_path": vsock},
	})
}

func (f *Firecracker) launchVM(ctx context.Context, id string, _ []byte) (*runningVM, error) {
	if f.fc.Jailer != "" {
		return f.launchJailed(ctx, id)
	}
	dir := filepath.Join(f.fc.StateDir, id)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return nil, err
	}
	vsock := filepath.Join(dir, "v.sock")
	cfgJSON, err := f.VMConfig(f.fc.Kernel, f.fc.Rootfs, vsock)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(dir, "vm.json"), cfgJSON, 0o600); err != nil {
		return nil, err
	}
	cmd := exec.CommandContext(ctx, f.fc.Binary, "--no-api", "--config-file", filepath.Join(dir, "vm.json"))
	cmd.Env = []string{} // the VMM needs no environment; never leak server secrets
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		os.RemoveAll(dir)
		return nil, err
	}
	return &runningVM{cmd: cmd, vsock: vsock, cleanup: func() { os.RemoveAll(dir) }}, nil
}

// launchJailed starts the VMM under the Firecracker jailer. Kernel and rootfs
// are hard-linked (or copied) into the chroot, which the jailer owns.
func (f *Firecracker) launchJailed(ctx context.Context, id string) (*runningVM, error) {
	base := f.fc.ChrootBase
	if base == "" {
		base = "/srv/jailer"
	}
	chroot := filepath.Join(base, filepath.Base(f.fc.Binary), id, "root")
	if err := os.MkdirAll(chroot, 0o700); err != nil {
		return nil, err
	}
	cleanup := func() { os.RemoveAll(filepath.Dir(chroot)) }
	for src, dst := range map[string]string{f.fc.Kernel: "vmlinux", f.fc.Rootfs: "rootfs.ext4"} {
		if err := linkOrCopy(src, filepath.Join(chroot, dst)); err != nil {
			cleanup()
			return nil, err
		}
	}
	cfgJSON, err := f.VMConfig("/vmlinux", "/rootfs.ext4", "/v.sock")
	if err != nil {
		cleanup()
		return nil, err
	}
	if err := os.WriteFile(filepath.Join(chroot, "vm.json"), cfgJSON, 0o600); err != nil {
		cleanup()
		return nil, err
	}
	for _, p := range []string{"", "vm.json", "vmlinux", "rootfs.ext4"} {
		_ = os.Chown(filepath.Join(chroot, p), f.fc.UID, f.fc.GID)
	}
	cmd := exec.CommandContext(ctx, f.fc.Jailer,
		"--id", id, "--exec-file", f.fc.Binary,
		"--uid", strconv.Itoa(f.fc.UID), "--gid", strconv.Itoa(f.fc.GID),
		"--chroot-base-dir", base, "--new-pid-ns",
		"--", "--no-api", "--config-file", "/vm.json")
	cmd.Env = []string{}
	if err := cmd.Start(); err != nil {
		cleanup()
		return nil, err
	}
	return &runningVM{cmd: cmd, vsock: filepath.Join(chroot, "v.sock"), cleanup: cleanup}, nil
}

func linkOrCopy(src, dst string) error {
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0o400)
}

// dialGuest connects to the agent through Firecracker's vsock UDS bridge,
// retrying while the VM boots.
func dialGuest(ctx context.Context, uds string) (net.Conn, error) {
	var lastErr error
	for {
		d := net.Dialer{Timeout: time.Second}
		c, err := d.DialContext(ctx, "unix", uds)
		if err == nil {
			fmt.Fprintf(c, "CONNECT %d\n", fcproto.VsockPort)
			line, rerr := bufio.NewReader(c).ReadString('\n')
			if rerr == nil && strings.HasPrefix(line, "OK ") {
				return c, nil
			}
			c.Close()
			err = fmt.Errorf("vsock handshake: %q %v", line, rerr)
		}
		lastErr = err
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("sandbox: guest agent unreachable: %v", lastErr)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (f *Firecracker) Exec(ctx context.Context, req Request) (*Result, error) {
	defaults(&req, f.cfg)
	root, err := os.OpenRoot(req.Workspace)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	id := randomName()[len("harness-"):]
	// Boot + transfer allowance on top of the command timeout.
	vctx, cancel := context.WithTimeout(ctx, req.Timeout+30*time.Second)
	defer cancel()
	vm, err := f.launch(vctx, id, nil)
	if err != nil {
		return nil, fmt.Errorf("sandbox: start microVM: %w", err)
	}
	defer func() {
		if vm.cmd != nil && vm.cmd.Process != nil {
			_ = vm.cmd.Process.Kill()
			_ = vm.cmd.Wait()
		}
		vm.cleanup()
	}()

	var proxyURL string
	if req.ProxyURL != "" {
		if f.serveEgress == nil {
			return nil, errors.New("sandbox: firecracker egress proxy is not configured")
		}
		ln, err := f.egressListener(vm.vsock + "_" + strconv.Itoa(fcproto.EgressVsockPort))
		if err != nil {
			return nil, fmt.Errorf("sandbox: egress socket: %w", err)
		}
		defer ln.Close()
		go f.serveEgress(ln)
		proxyURL = req.ProxyURL
	}

	bootCtx, bootCancel := context.WithTimeout(vctx, 15*time.Second)
	conn, err := dialGuest(bootCtx, vm.vsock)
	bootCancel()
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(req.Timeout + 25*time.Second))

	start := time.Now()
	resp, err := fcproto.Exchange(conn, root, fcproto.Request{
		Command: req.Command, TimeoutMS: req.Timeout.Milliseconds(), MaxOutput: req.MaxOutput, ProxyURL: proxyURL,
	}, fcproto.DefaultLimits)
	if err != nil {
		if vctx.Err() != nil {
			return &Result{TimedOut: true, ExitCode: -1, Duration: time.Since(start)}, nil
		}
		return nil, err
	}
	if resp.Error != "" && resp.Stderr == "" {
		resp.Stderr = resp.Error
	}
	return &Result{Stdout: resp.Stdout, Stderr: resp.Stderr, ExitCode: resp.ExitCode, TimedOut: resp.TimedOut,
		Truncated: resp.Truncated, Duration: time.Since(start)}, nil
}

// egressListener listens on the host end of the VM's egress vsock port.
// Only the VMM can reach it (its directory is private to the VM), and it
// accepts at most sandbox.egress.max_connections connections at once.
func (f *Firecracker) egressListener(path string) (net.Listener, error) {
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	err = os.Chmod(path, 0o600)
	if err == nil && f.fc.Jailer != "" {
		// The jailed VMM runs as its own uid and must be able to connect.
		err = os.Chown(path, f.fc.UID, f.fc.GID)
	}
	if err != nil {
		ln.Close()
		return nil, err
	}
	return newLimitListener(ln, max(1, f.cfg.Egress.MaxConnections)), nil
}

// limitListener caps concurrently open accepted connections.
type limitListener struct {
	net.Listener
	sem  chan struct{}
	done chan struct{}
	once sync.Once
}

func newLimitListener(ln net.Listener, n int) *limitListener {
	return &limitListener{Listener: ln, sem: make(chan struct{}, n), done: make(chan struct{})}
}

func (l *limitListener) Accept() (net.Conn, error) {
	select {
	case l.sem <- struct{}{}:
	case <-l.done:
		return nil, net.ErrClosed
	}
	c, err := l.Listener.Accept()
	if err != nil {
		<-l.sem
		return nil, err
	}
	return &limitConn{Conn: c, release: func() { <-l.sem }}, nil
}

func (l *limitListener) Close() error {
	l.once.Do(func() { close(l.done) })
	return l.Listener.Close()
}

type limitConn struct {
	net.Conn
	once    sync.Once
	release func()
}

func (c *limitConn) Close() error {
	err := c.Conn.Close()
	c.once.Do(c.release)
	return err
}

// NewFirecrackerForTest returns an executor whose "VM" is provided by launch.
func NewFirecrackerForTest(cfg config.Sandbox, launch func(ctx context.Context, id string) (vsockPath string, stop func(), err error)) *Firecracker {
	return &Firecracker{cfg: cfg, fc: cfg.Firecracker, launch: func(ctx context.Context, id string, _ []byte) (*runningVM, error) {
		p, stop, err := launch(ctx, id)
		if err != nil {
			return nil, err
		}
		return &runningVM{vsock: p, cleanup: stop}, nil
	}}
}
