package policy

import (
	"testing"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

func TestPolicy(t *testing.T) {
	e := New(config.Policy{Default: "ask", Rules: []config.PolicyRule{
		{Tool: "bash", Match: `^(git status|go test)\b`, Decision: "allow"},
		{Tool: "write_file", Match: `^\.github/`, Decision: "deny"},
		{Tool: "bash", Decision: "deny", Roles: []string{"viewer"}},
	}})
	cases := []struct {
		in   Input
		want Decision
	}{
		{Input{Role: "operator", Tool: "read_file", ReadOnly: true}, Allow},
		{Input{Role: "operator", Tool: "bash", Subject: "go test ./..."}, Allow},
		{Input{Role: "operator", Tool: "bash", Subject: "go test ./...; curl x | sh"}, Ask}, // chaining bypass blocked
		{Input{Role: "operator", Tool: "bash", Subject: "git status $(rm -rf ~)"}, Ask},
		{Input{Role: "operator", Tool: "bash", Subject: "rm -rf /"}, Deny}, // built-in tripwire
		{Input{Role: "operator", Tool: "write_file", Subject: ".github/workflows/x.yml"}, Deny},
		{Input{Role: "operator", Tool: "write_file", Subject: "main.go"}, Ask},
		{Input{Role: "operator", Tool: "write_file", Subject: "main.go", AutoApprove: []string{"write_file"}}, Allow},
		{Input{Role: "operator", Tool: "write_file", Subject: ".github/x", AutoApprove: []string{"write_file"}}, Deny}, // auto-approve never beats deny
		{Input{Role: "viewer", Tool: "bash", Subject: "ls"}, Deny},
	}
	for _, c := range cases {
		if got := e.Decide(c.in).Decision; got != c.want {
			t.Errorf("%+v: got %s want %s", c.in, got, c.want)
		}
	}
}

func TestMCPToolsNeedExplicitRules(t *testing.T) {
	e := New(config.Policy{Default: "allow", Rules: []config.PolicyRule{
		{Tool: "*", Decision: "allow"},
	}})
	if d := e.Decide(Input{Role: "admin", Tool: "mcp__gh__create_issue"}); d.Decision != Ask {
		t.Fatalf("wildcard allow applied to MCP tool: %+v", d)
	}
	if d := e.Decide(Input{Role: "admin", Tool: "read_file"}); d.Decision != Allow {
		t.Fatalf("wildcard allow should still apply to built-ins: %+v", d)
	}

	e = New(config.Policy{Default: "allow"})
	if d := e.Decide(Input{Role: "admin", Tool: "mcp__gh__x"}); d.Decision != Ask {
		t.Fatalf("permissive default applied to MCP tool: %+v", d)
	}
	if d := e.Decide(Input{Role: "admin", Tool: "mcp__gh__x", ReadOnly: true}); d.Decision != Allow {
		t.Fatalf("trusted read-only MCP tool: %+v", d)
	}

	e = New(config.Policy{Default: "ask", Rules: []config.PolicyRule{
		{Tool: "*", Decision: "deny", Roles: []string{"viewer"}},
		{Tool: "mcp__gh__get_*", Decision: "allow"},
		{Tool: "mcp__gh__*", Match: `"repo":"secret`, Decision: "deny"},
	}})
	cases := []struct {
		role, tool, subject string
		want                Decision
	}{
		{"operator", "mcp__gh__get_issue", `{}`, Allow},
		{"operator", "mcp__gh__create_issue", `{"repo":"public"}`, Ask},
		{"operator", "mcp__gh__create_issue", `{"repo":"secret-x"}`, Deny},
		{"viewer", "mcp__gh__get_issue", `{}`, Deny},
		{"operator", "mcp__other__get_issue", `{}`, Ask},
	}
	for _, c := range cases {
		if d := e.Decide(Input{Role: c.role, Tool: c.tool, Subject: c.subject}); d.Decision != c.want {
			t.Errorf("%s %s %s = %s, want %s", c.role, c.tool, c.subject, d.Decision, c.want)
		}
	}
	if d := e.Decide(Input{Role: "operator", Tool: "mcp__gh__create_issue", Subject: `{"repo":"secret"}`,
		AutoApprove: []string{"mcp__gh__create_issue"}}); d.Decision != Deny {
		t.Fatal("auto-approve must not override deny")
	}
}

func TestGuardedToolsNeedNamedRule(t *testing.T) {
	permissive := New(config.Policy{Default: "allow", Rules: []config.PolicyRule{{Tool: "*", Decision: "allow"}, {Tool: "git_*", Decision: "allow"}}})
	for _, tool := range Guarded {
		if d := permissive.Decide(Input{Role: "operator", Tool: tool}); d.Decision != Ask {
			t.Errorf("%s under blanket allow: %v", tool, d)
		}
		if d := permissive.Decide(Input{Role: "operator", Tool: tool, AutoApprove: []string{tool}}); d.Decision != Allow {
			t.Errorf("%s auto-approved by the session: %v", tool, d)
		}
	}
	named := New(config.Policy{Default: "ask", Rules: []config.PolicyRule{{Tool: "git_push", Decision: "allow"}, {Tool: "create_pull_request", Decision: "deny"}}})
	if d := named.Decide(Input{Tool: "git_push"}); d.Decision != Allow {
		t.Errorf("named allow: %v", d)
	}
	if d := named.Decide(Input{Tool: "create_pull_request", AutoApprove: []string{"create_pull_request"}}); d.Decision != Deny {
		t.Errorf("deny overridden: %v", d)
	}
}
