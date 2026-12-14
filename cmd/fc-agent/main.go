//go:build linux

// Command fc-agent is the guest agent for the Firecracker sandbox. It runs as
// /sbin/init inside a microVM with a read-only root filesystem and no network
// interface, serves exactly one command over vsock, then powers the VM off.
//
// Build statically and place it in the sandbox rootfs image:
//
//	CGO_ENABLED=0 go build -o fc-agent ./cmd/fc-agent
package main

import (
	"context"
	"io/fs"
	"log"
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
		return base(ctx, req, dir)
	}
	if err := fcproto.Serve(conn, "/workspace", run, fcproto.DefaultLimits); err != nil {
		log.Printf("fc-agent: serve: %v", err)
	}
	conn.Close()
	poweroff()
}
