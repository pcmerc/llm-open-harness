package fcproto

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
)

// Exchange is the host side: send the workspace and command, receive the
// result, and sync the (untrusted) returned workspace back into root.
func Exchange(conn io.ReadWriter, root *os.Root, req Request, lim Limits) (*Response, error) {
	archive, sent, err := TarDir(root, lim.MaxFrame)
	if err != nil {
		return nil, err
	}
	if err := WriteJSON(conn, req); err != nil {
		return nil, fmt.Errorf("fcproto: send request: %w", err)
	}
	if err := WriteFrame(conn, archive); err != nil {
		return nil, fmt.Errorf("fcproto: send workspace: %w", err)
	}
	var resp Response
	if err := ReadJSON(conn, 1<<20+int64(2*req.MaxOutput), &resp); err != nil {
		return nil, fmt.Errorf("fcproto: read response: %w", err)
	}
	// Never trust guest-reported sizes: re-apply the output cap.
	if req.MaxOutput > 0 {
		if len(resp.Stdout) > req.MaxOutput {
			resp.Stdout, resp.Truncated = resp.Stdout[:req.MaxOutput], true
		}
		if len(resp.Stderr) > req.MaxOutput {
			resp.Stderr, resp.Truncated = resp.Stderr[:req.MaxOutput], true
		}
	}
	back, err := ReadFrame(conn, lim.MaxFrame)
	if err != nil {
		return nil, fmt.Errorf("fcproto: read workspace: %w", err)
	}
	if err := Sync(root, back, sent, lim); err != nil {
		return nil, fmt.Errorf("fcproto: sync workspace: %w", err)
	}
	return &resp, nil
}

// Runner executes a command inside the guest.
type Runner func(ctx context.Context, req Request, dir string) Response

// Serve is the guest side for one connection: receive workspace into dir
// (which must be empty or disposable), run, send results back.
func Serve(conn io.ReadWriter, dir string, run Runner, lim Limits) error {
	var req Request
	if err := ReadJSON(conn, 1<<20, &req); err != nil {
		return err
	}
	archive, err := ReadFrame(conn, lim.MaxFrame)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	var resp Response
	if _, err := ExtractTar(root, archive, lim); err != nil {
		resp = Response{ExitCode: -1, Error: "unpack workspace: " + err.Error()}
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), req.Deadline())
		resp = run(ctx, req, dir)
		cancel()
	}
	if err := WriteJSON(conn, resp); err != nil {
		return err
	}
	out, _, err := TarDir(root, lim.MaxFrame)
	if err != nil {
		out = nil // send an empty archive rather than a partial one
	}
	return WriteFrame(conn, out)
}

type capWriter struct {
	buf       bytes.Buffer
	n         int
	truncated bool
}

func (c *capWriter) Write(p []byte) (int, error) {
	if room := c.n - c.buf.Len(); room < len(p) {
		c.truncated = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

// ShellRunner runs `sh -c` in dir as cred (nil = current user), killing the
// whole process group on timeout.
func ShellRunner(cred *syscall.Credential) Runner {
	return func(ctx context.Context, req Request, dir string) Response {
		max := req.MaxOutput
		if max <= 0 {
			max = 64 << 10
		}
		out, errw := &capWriter{n: max}, &capWriter{n: max}
		cmd := exec.CommandContext(ctx, "/bin/sh", "-c", req.Command)
		cmd.Dir = dir
		cmd.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=" + dir, "LANG=C.UTF-8"}, ProxyEnv(req.ProxyURL)...)
		cmd.Stdout, cmd.Stderr = out, errw
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Credential: cred}
		cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
		err := cmd.Run()
		resp := Response{Stdout: out.buf.String(), Stderr: errw.buf.String(), Truncated: out.truncated || errw.truncated}
		var ee *exec.ExitError
		switch {
		case ctx.Err() == context.DeadlineExceeded:
			resp.TimedOut, resp.ExitCode = true, -1
		case errors.As(err, &ee):
			resp.ExitCode = ee.ExitCode()
		case err != nil:
			resp.ExitCode, resp.Error = -1, err.Error()
		}
		return resp
	}
}
