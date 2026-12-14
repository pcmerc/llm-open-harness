// Package fcproto is the host <-> guest protocol for the Firecracker sandbox.
//
// One connection carries one command:
//
//	host  -> guest: frame(JSON Request), frame(tar of workspace)
//	guest -> host:  frame(JSON Response), frame(tar of workspace after run)
//
// Frames are a 4-byte big-endian length followed by that many bytes, with a
// hard size cap. The guest is treated as hostile by the host: ExtractTar
// accepts only regular files and directories, confines every write to the
// workspace with os.Root, strips special permission bits, and enforces size
// and entry-count limits.
package fcproto

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/archive"
)

// VsockPort is where the guest agent listens.
const VsockPort = 1024

// EgressVsockPort is the host vsock port the guest reaches the egress
// proxy on (sandbox.network: proxy). Firecracker hands guest connections
// to it to the host socket "<uds_path>_1025".
const EgressVsockPort = 1025

// GuestProxyAddr is where the guest agent accepts proxy connections from
// the command and forwards them to the host over vsock.
const GuestProxyAddr = "127.0.0.1:3128"

type Request struct {
	Command   string `json:"command"`
	TimeoutMS int64  `json:"timeout_ms"`
	MaxOutput int    `json:"max_output"`
	// ProxyURL, when set, is the egress proxy URL (with the command's
	// signed grant) at GuestProxyAddr. Empty means no network at all.
	ProxyURL string `json:"proxy_url,omitempty"`
}

// proxyEnvNames are the variables tools read their proxy from.
var proxyEnvNames = []string{"HTTP_PROXY", "HTTPS_PROXY", "http_proxy", "https_proxy"}

// ProxyEnv returns the environment that points a command at the egress
// proxy (empty when url is empty).
func ProxyEnv(url string) []string {
	if url == "" {
		return nil
	}
	env := make([]string, 0, len(proxyEnvNames)+2)
	for _, n := range proxyEnvNames {
		env = append(env, n+"="+url)
	}
	return append(env, "NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1")
}

// ProxyEnvNames lists the proxy variables ProxyEnv sets.
func ProxyEnvNames() []string {
	return append(append([]string{}, proxyEnvNames...), "NO_PROXY", "no_proxy")
}

type Response struct {
	Stdout    string `json:"stdout"`
	Stderr    string `json:"stderr"`
	ExitCode  int    `json:"exit_code"`
	TimedOut  bool   `json:"timed_out"`
	Truncated bool   `json:"truncated"`
	Error     string `json:"error,omitempty"`
}

// Limits bound what a peer may send.
type Limits struct {
	MaxFrame   int64 // bytes per frame
	MaxEntries int   // tar entries
}

var DefaultLimits = Limits{MaxFrame: 256 << 20, MaxEntries: 100_000}

func WriteFrame(w io.Writer, b []byte) error {
	var hdr [4]byte
	if uint64(len(b)) > 0xFFFFFFFF {
		return errors.New("fcproto: frame too large")
	}
	binary.BigEndian.PutUint32(hdr[:], uint32(len(b)))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(b)
	return err
}

func ReadFrame(r io.Reader, max int64) ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return nil, err
	}
	n := int64(binary.BigEndian.Uint32(hdr[:]))
	if n > max {
		return nil, fmt.Errorf("fcproto: frame of %d bytes exceeds limit %d", n, max)
	}
	b := make([]byte, n)
	_, err := io.ReadFull(r, b)
	return b, err
}

func WriteJSON(w io.Writer, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return WriteFrame(w, b)
}

func ReadJSON(r io.Reader, max int64, v any) error {
	b, err := ReadFrame(r, max)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, v)
}

// TarDir archives regular files and directories under root (symlinks and
// special files are skipped). It returns the archive and the set of file
// paths included. maxBytes bounds the total archive size.
func TarDir(root *os.Root, maxBytes int64) ([]byte, map[string]bool, error) {
	var buf bytes.Buffer
	files, err := archive.WriteTar(&buf, root, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return buf.Bytes(), files, nil
}

// ExtractTar unpacks an untrusted archive into root (see package archive).
func ExtractTar(root *os.Root, data []byte, lim Limits) (map[string]bool, error) {
	return archive.Extract(root, bytes.NewReader(data), archive.Limits{MaxBytes: lim.MaxFrame, MaxEntries: lim.MaxEntries})
}

// Sync replaces root's contents with an archive returned by the guest:
// files present before (sent) but missing from the archive are deleted.
func Sync(root *os.Root, data []byte, sent map[string]bool, lim Limits) error {
	got, err := ExtractTar(root, data, lim)
	if err != nil {
		return err
	}
	for p := range sent {
		if !got[p] {
			if err := root.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

// Deadline converts a request timeout to a duration with a sane default.
func (r Request) Deadline() time.Duration {
	if r.TimeoutMS <= 0 {
		return 2 * time.Minute
	}
	return time.Duration(r.TimeoutMS) * time.Millisecond
}
