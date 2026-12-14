package docs

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"
)

// Office converts Word, Excel and PowerPoint 97-2003 files to their
// current formats with headless LibreOffice, for better fidelity than the
// built-in readers. An administrator turns it on; it is off by default
// because a large program then parses uploaded files. Each conversion runs
// one at a time, in a private temporary folder with its own LibreOffice
// profile, without the server's environment (no API keys), under a time
// limit that kills the whole process group.
type Office struct {
	bin     string
	timeout time.Duration
	sem     chan struct{}
}

// NewOffice finds LibreOffice (soffice) on PATH; nil when it isn't there.
func NewOffice(timeout time.Duration) *Office {
	for _, name := range []string{"soffice", "libreoffice"} {
		if p, err := exec.LookPath(name); err == nil {
			return &Office{bin: p, timeout: timeout, sem: make(chan struct{}, 1)}
		}
	}
	return nil
}

var officeTargets = map[string]string{"doc": "docx", "xls": "xlsx", "ppt": "pptx"}

// cfbKind says which Office 97-2003 kind a compound file is ("" if none).
func cfbKind(data []byte) string {
	c, err := openCFB(data)
	if err != nil {
		return ""
	}
	switch {
	case c.has("EncryptedPackage"):
		return ""
	case c.has("WordDocument"):
		return "doc"
	case c.has("Workbook"):
		return "xls"
	case c.has("PowerPoint Document"):
		return "ppt"
	}
	return ""
}

// convert returns the file in its current format (docx, xlsx or pptx).
func (o *Office) convert(ctx context.Context, data []byte, kind string) ([]byte, error) {
	target, ok := officeTargets[kind]
	if !ok {
		return nil, ErrNotDocument
	}
	select {
	case o.sem <- struct{}{}:
		defer func() { <-o.sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	dir, err := os.MkdirTemp("", "harness-office-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in."+kind)
	if err := os.WriteFile(in, data, 0o600); err != nil {
		return nil, err
	}
	out := filepath.Join(dir, "out")
	ctx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.bin, "--headless", "--norestore", "--nolockcheck", "--nodefault", "--nologo",
		"-env:UserInstallation=file://"+filepath.Join(dir, "profile"), "--convert-to", target, "--outdir", out, in)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/local/bin", "HOME=" + dir, "TMPDIR=" + dir, "SAL_USE_VCLPLUGIN=svp"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, errors.New("LibreOffice took too long to convert the file")
		}
		return nil, fmt.Errorf("LibreOffice couldn't convert the file: %w", err)
	}
	f := filepath.Join(out, "in."+target)
	st, err := os.Stat(f)
	if err != nil || st.Size() == 0 || st.Size() > MaxFile*4 {
		return nil, errors.New("LibreOffice didn't produce a usable file")
	}
	return os.ReadFile(f)
}

// ExtractLooseWith is ExtractLoose, but reads Office 97-2003 files through
// LibreOffice when office is set, falling back to the built-in readers.
func ExtractLooseWith(ctx context.Context, name string, data []byte, office *Office) (Result, error) {
	if office != nil && len(data) <= MaxFile {
		if kind := cfbKind(data); kind != "" {
			if conv, err := office.convert(ctx, data, kind); err == nil {
				if r, err := extractZip(conv, officeTargets[kind]); err == nil && HasText(r.Text) {
					r.Kind = kind
					return clip(r), nil
				}
			}
		}
	}
	return ExtractLoose(ctx, name, data)
}
