//go:build linux

// Command fc-agent is the guest agent for the Firecracker sandbox. It runs as
// /sbin/init inside a microVM with a read-only root filesystem and no network
// interface, serves exactly one command over vsock, then powers the VM off.
//
// With sandbox.network: proxy, the request carries a proxy URL. The agent
// then brings up loopback only, listens on 127.0.0.1:3128 and relays each
// connection to the host's egress proxy over vsock; the command reaches the
// network only through that proxy, which checks every request's grant.
//
// Build statically and place it in the sandbox rootfs image:
//
//	CGO_ENABLED=0 go build -o fc-agent ./cmd/fc-agent
package main

import (
	"context"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/pcmerc/llm-open-harness/internal/sandbox/fcproto"
)

func must(err error, what string) {
	if err != nil {
		log.Printf("fc-agent: %s: %v", what, err)
		poweroff()
	}
}

func poweroff() {
	unix.Sync()
	// With boot arg reboot=k, Firecracker exits when the guest reboots.
	_ = unix.Reboot(unix.LINUX_REBOOT_CMD_RESTART)
	os.Exit(1)
}

func main() {
	log.SetFlags(0)
	if os.Getpid() == 1 {
		must(unix.Mount("proc", "/proc", "proc", unix.MS_NOSUID|unix.MS_NODEV|unix.MS_NOEXEC, ""), "mount /proc")
		must(unix.Mount("tmpfs", "/tmp", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "size=64m,mode=1777"), "mount /tmp")
		must(unix.Mount("tmpfs", "/workspace", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "size=75%,mode=0755,uid=65534,gid=65534"), "mount /workspace")
	}
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	must(err, "vsock socket")
	must(unix.Bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: fcproto.VsockPort}), "vsock bind")
	must(unix.Listen(fd, 1), "vsock listen")
	nfd, _, err := unix.Accept(fd)
	must(err, "vsock accept")
	conn := os.NewFile(uintptr(nfd), "vsock")

	// The command runs as nobody; the agent itself stays root only inside
	// the throwaway VM.
	base := fcproto.ShellRunner(&syscall.Credential{Uid: 65534, Gid: 65534})
	run := func(ctx context.Context, req fcproto.Request, dir string) fcproto.Response {
		// Files were unpacked by root; hand them to the command's user.
		_ = filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err == nil {
				_ = os.Lchown(p, 65534, 65534)
			}
			return nil
		})
		if req.ProxyURL != "" {
			ln, err := startProxyRelay()
			if err != nil {
				return fcproto.Response{ExitCode: -1, Error: "network relay: " + err.Error()}
			}
			defer ln.Close()
		}
		return base(ctx, req, dir)
	}
	if err := fcproto.Serve(conn, "/workspace", run, fcproto.DefaultLimits); err != nil {
		log.Printf("fc-agent: serve: %v", err)
	}
	conn.Close()
	poweroff()
}

// startProxyRelay brings up the loopback interface and relays connections
// on fcproto.GuestProxyAddr to the host's egress port. It is bound by root
// before the command (uid 65534) starts, so the command can't take it.
func startProxyRelay() (net.Listener, error) {
	if err := loopbackUp(); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", fcproto.GuestProxyAddr)
	if err != nil {
		return nil, err
	}
	go fcproto.Forward(ln, dialHostEgress, 64)
	return ln, nil
}

func loopbackUp() error {
	fd, err := unix.Socket(unix.AF_INET, unix.SOCK_DGRAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	ifr, err := unix.NewIfreq("lo")
	if err != nil {
		return err
	}
	if err := unix.IoctlIfreq(fd, unix.SIOCGIFFLAGS, ifr); err != nil {
		return err
	}
	ifr.SetUint16(ifr.Uint16() | unix.IFF_UP)
	return unix.IoctlIfreq(fd, unix.SIOCSIFFLAGS, ifr)
}

// vsockConn is a connected vsock stream that supports half-close.
type vsockConn struct {
	*os.File
	fd int
}

func (v *vsockConn) CloseWrite() error { return unix.Shutdown(v.fd, unix.SHUT_WR) }

func dialHostEgress() (io.ReadWriteCloser, error) {
	fd, err := unix.Socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	if err := unix.Connect(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST, Port: fcproto.EgressVsockPort}); err != nil {
		unix.Close(fd)
		return nil, err
	}
	return &vsockConn{File: os.NewFile(uintptr(fd), "vsock-egress"), fd: fd}, nil
}
