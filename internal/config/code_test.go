package config

import (
	"strings"
	"testing"
	"time"
)

func TestCodeConfig(t *testing.T) {
	base := "sandbox: {mode: docker, workspace_root: /tmp/ws}\n"
	c, err := Parse([]byte(base))
	if err != nil {
		t.Fatal(err)
	}
	if c.Chat.Code.Enabled {
		t.Fatal("code execution on by default")
	}
	c, err = Parse([]byte(base + "chat: {code: {enabled: true}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	cc := c.Chat.Code
	if cc.Timeout != time.Minute || cc.MaxRuns != 8 || cc.MaxRounds != 3 || cc.MaxFiles != 20 || cc.MaxFileBytes != 20<<20 ||
		cc.MaxWorkspaceBytes != 100<<20 || cc.Approval != CodeApprovalNever || cc.MaxConcurrent != 4 {
		t.Fatalf("defaults %+v", cc)
	}
	for _, bad := range []string{
		"sandbox: {mode: none}\nchat: {code: {enabled: true}}",
		"sandbox: {mode: local}\nchat: {code: {enabled: true}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, rootfs: /x.ext4}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, image: \"--privileged\"}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, memory: lots}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, approval: sometimes}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, allowed_roles: [wizard]}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, timeout: 1h}}",
		"sandbox: {mode: docker}\nchat: {run_timeout: 30s, mcp_approval_timeout: 20s, code: {enabled: true, timeout: 45s}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, max_files: 1000}}",
		"sandbox: {mode: docker}\nchat: {code: {enabled: true, max_workspace_bytes: 3221225472}}",
		"sandbox: {mode: docker}\nchat: {disabled: true, code: {enabled: true}}",
	} {
		if _, err := Parse([]byte(bad + "\n")); err == nil || !strings.Contains(err.Error(), "chat.code") {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := Parse([]byte("sandbox: {mode: local}\nchat: {code: {enabled: true, allow_unsandboxed: true}}\n")); err != nil {
		t.Fatal(err)
	}
	// Runs never get a network, whatever the sandbox has.
	c, err = Parse([]byte("sandbox: {mode: docker, network: bridge, image: tools:1}\nchat: {code: {enabled: true, image: analysis:1, memory: 1g, timeout: 2m}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if s := c.CodeSandbox(); s.Network != "none" || s.Image != "analysis:1" || s.Memory != "1g" || s.Timeout != 2*time.Minute || c.Sandbox.Image != "tools:1" {
		t.Fatalf("code sandbox %+v", s)
	}
}
