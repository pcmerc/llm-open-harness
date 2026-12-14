# Firecracker sandbox

`sandbox.mode: firecracker` runs every command in a fresh microVM:

- It boots its own kernel with a read-only rootfs.
- It has **no network device**. Only `network: none` is accepted.
- Its only link to the host is a vsock connection to the guest agent,
  `cmd/fc-agent`, which runs as PID 1. The agent runs the command as UID
  65534, then powers the VM off.
- The workspace is sent in as a tar and synced back out. The host treats
  the returned archive as hostile: it accepts only files and directories,
  writes through `os.Root`, strips special permission bits, and enforces
  size and entry limits.

## Requirements

- Linux with KVM (`/dev/kvm`). Bare metal, or a cloud instance type that
  supports nested virtualization (e.g. AWS `.metal`, GCP with nested virt).
- `firecracker` and `jailer` binaries from a
  [Firecracker release](https://github.com/firecracker-microvm/firecracker/releases).
- An uncompressed guest kernel (`vmlinux`) built with vsock support
  (`CONFIG_VIRTIO_VSOCKETS=y`). The Firecracker CI kernels work.
- A rootfs image containing the tools your agents need, with `fc-agent`
  installed at `/sbin/fc-agent` and empty `/proc`, `/tmp` and `/workspace`
  directories.

## Building the rootfs

```bash
CGO_ENABLED=0 go build -trimpath -o fc-agent ./cmd/fc-agent
```

```bash
docker build -t harness-sandbox:latest sandbox   # same toolchain image as the Docker sandbox
```

```bash
cid=$(docker create harness-sandbox:latest)
mkdir rootfs && docker export "$cid" | tar -C rootfs -x && docker rm "$cid"
sudo install -m 0755 fc-agent rootfs/sbin/fc-agent
mkdir -p rootfs/proc rootfs/tmp rootfs/workspace
truncate -s 2G sandbox-rootfs.ext4 && mkfs.ext4 -d rootfs -F sandbox-rootfs.ext4
```

## Running with the jailer (recommended)

The jailer must start as root. Before it execs Firecracker, it:

- chroots it into `chroot_base/firecracker/<id>/root`,
- drops it to the configured `uid`/`gid` (create a dedicated user, e.g.
  10100), and
- puts it in new namespaces, including a new PID namespace.

The harness hard-links the kernel and rootfs into each chroot (or copies
them, if they're on another filesystem) and removes the chroot afterwards.

Without `jailer`, Firecracker runs unconfined as the server user, and the
server logs a warning at startup. Use that only for development.

## Testing

`internal/sandbox/fcproto` and `TestFirecrackerExecutorFlow` cover the
protocol and executor end to end, with an emulated vsock bridge that runs
the real guest handler. Booting real VMs requires a KVM host.
