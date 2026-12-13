package config

import (
	"os"
	"strings"
	"testing"
)

func TestExampleConfigIsValid(t *testing.T) {
	c, err := Load("../../harness.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Auth.OIDC) != 3 || len(c.Models) == 0 || c.Sandbox.Network != "none" {
		t.Fatalf("unexpected: %+v", c)
	}
}

func TestValidation(t *testing.T) {
	bad := map[string]string{
		"unknown field":      "bogus: 1\n",
		"bad driver":         "database: {driver: oracle}\n",
		"http issuer":        "server: {public_url: https://x}\nauth: {oidc: [{name: a, issuer: 'http://idp', client_id: c}]}\n",
		"no public url":      "auth: {oidc: [{name: a, issuer: 'https://idp', client_id: c}]}\n",
		"model w/o provider": "models: [{alias: a, provider: nope, model: m}]\n",
		"bad policy":         "policy: {rules: [{tool: bash, decision: maybe}]}\n",
		"bad regex":          "policy: {rules: [{tool: bash, match: '(', decision: deny}]}\n",
		"bad role map":       "server: {public_url: https://x}\nauth: {oidc: [{name: a, issuer: 'https://idp', client_id: c, role_mapping: {g: root}}]}\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDSNExpansion(t *testing.T) {
	os.Setenv("TEST_DB_PW", "s3cret")
	c, err := Parse([]byte("database: {driver: postgres, dsn: 'postgres://u:${TEST_DB_PW}@h/db'}\n"))
	if err != nil || !strings.Contains(c.Database.DSN, "s3cret") {
		t.Fatalf("%v %v", c, err)
	}
}
