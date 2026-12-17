package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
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
		"mcp bad name":       "mcp_servers: [{name: 'a__b', transport: http, url: 'https://x'}]\n",
		"mcp upper name":     "mcp_servers: [{name: 'GH', transport: http, url: 'https://x'}]\n",
		"mcp dup":            "mcp_servers: [{name: a, transport: http, url: 'https://x'}, {name: a, transport: http, url: 'https://y'}]\n",
		"mcp plain http":     "mcp_servers: [{name: a, transport: http, url: 'http://example.com/mcp'}]\n",
		"mcp url creds":      "mcp_servers: [{name: a, transport: http, url: 'https://u:p@x/mcp'}]\n",
		"mcp bad header":     "mcp_servers: [{name: a, transport: http, url: 'https://x', headers_env: {'Bad Header': T}}]\n",
		"mcp stdio no image": "mcp_servers: [{name: a, transport: stdio, command: [srv]}]\n",
		"mcp stdio no cmd":   "mcp_servers: [{name: a, transport: stdio, image: i}]\n",
		"mcp bad network":    "mcp_servers: [{name: a, transport: stdio, image: i, command: [s], network: host}]\n",
		"mcp bad role":       "mcp_servers: [{name: a, transport: http, url: 'https://x', allowed_roles: [root]}]\n",
		"mcp transport":      "mcp_servers: [{name: a, transport: sse, url: 'https://x'}]\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestMFAConfig(t *testing.T) {
	c, err := Parse([]byte("sandbox: {mode: local}\n"))
	if err != nil {
		t.Fatal(err)
	}
	m, k := c.Auth.MFA, c.Auth.APIKeys
	if m.Mode != MFAOptional || m.IsRequired() || m.IsOff() || !m.TOTPOn() || !m.PasskeysOn() || m.Recent != 15*time.Minute || m.Issuer == "" || m.MaxFactors != 10 ||
		k.MaxDays != 90 || k.AdminActions || !k.RoleAllowed("viewer") {
		t.Fatalf("defaults: %+v %+v", m, k)
	}
	sso := "server: {public_url: 'https://h.example.com'}\nauth: {oidc: [{name: a, issuer: 'https://idp', client_id: c%s}]%s}\n"
	good := []string{
		fmt.Sprintf(sso, ", mfa: token", ", mfa: {totp: false, passkeys: false}"), // only the provider's MFA
		fmt.Sprintf(sso, ", mfa: harness, mfa_amr: [mfa, hwk], mfa_acr: [phr]", ", api_keys: {roles: [admin], max_days: 30}"),
		fmt.Sprintf(sso, "", ", api_keys: {disabled: true}"),                          // SSO admins don't need keys
		"server: {public_url: 'https://h.example.com'}\nauth: {mfa: {totp: false}}\n", // passkeys only
		"auth: {mfa: {mode: required}}\n",
		"auth: {mfa: {mode: off, totp: false}}\n", // off needs no factor
	}
	for _, y := range good {
		if _, err := Parse([]byte(y)); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	bad := map[string]string{
		"mode":                   "auth: {mfa: {mode: sometimes}}\n",
		"old required key":       "auth: {mfa: {required: true}}\n",
		"recent too short":       "auth: {mfa: {recent: 10s}}\n",
		"recent too long":        "auth: {mfa: {recent: 48h}}\n",
		"issuer colon":           "auth: {mfa: {issuer: 'a:b'}}\n",
		"max factors":            "auth: {mfa: {max_factors: 99}}\n",
		"no own factor":          "auth: {mfa: {totp: false}}\n", // passkeys need public_url
		"provider mode":          fmt.Sprintf(sso, ", mfa: sometimes", ""),
		"own factors off, auto":  fmt.Sprintf(sso, "", ", mfa: {totp: false, passkeys: false}"),
		"key days":               "auth: {api_keys: {max_days: 5000}}\n",
		"key role":               "auth: {api_keys: {roles: [root]}}\n",
		"keys off without sso":   "auth: {api_keys: {disabled: true}}\n",
		"admin keys off w/o sso": "auth: {api_keys: {roles: [operator]}}\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestMCPConfigValid(t *testing.T) {
	c, err := Parse([]byte(`mcp_servers:
  - {name: gh, transport: http, url: 'https://mcp.example.com/mcp', headers_env: {Authorization: GH_TOKEN}, allowed_roles: [admin]}
  - {name: local, transport: http, url: 'http://127.0.0.1:9000/mcp'}
  - {name: fs-tools, transport: stdio, image: 'example/mcp:1', command: [srv], env_from: {TOKEN: X_TOKEN}}
  - {name: dev, transport: stdio, command: [./srv], allow_unsandboxed: true}
`))
	if err != nil {
		t.Fatal(err)
	}
	if m := c.MCPServers[2]; m.Network != "none" || m.Timeout == 0 || m.Memory == "" {
		t.Fatalf("defaults not applied: %+v", m)
	}
}

func TestDSNExpansion(t *testing.T) {
	os.Setenv("TEST_DB_PW", "s3cret")
	c, err := Parse([]byte("database: {driver: postgres, dsn: 'postgres://u:${TEST_DB_PW}@h/db'}\n"))
	if err != nil || !strings.Contains(c.Database.DSN, "s3cret") {
		t.Fatalf("%v %v", c, err)
	}
}

// A secret pasted into a *_env field is rejected without echoing it, so it
// never reaches the logs.
func TestEnvFieldRejectsPastedSecret(t *testing.T) {
	const secret = "sk-ant-api03-Zx9Q-not-a-variable-name"
	cases := map[string]string{
		"provider": "providers: [{name: a, type: anthropic, api_key_env: '" + secret + "'}]\n",
		"pepper":   "auth: {token_pepper_env: '" + secret + "'}\n",
		"redis":    "rate_limit: {backend: redis, redis_url_env: '" + secret + "'}\n",
		"oidc":     "server: {public_url: https://x}\nauth: {oidc: [{name: a, issuer: 'https://idp', client_id: c, client_secret_env: '" + secret + "'}]}\n",
		"data key": "encryption: {key_env: '" + secret + "'}\n",
		"old key":  "encryption: {key_env: K, previous_key_envs: ['" + secret + "']}\n",
	}
	for name, y := range cases {
		_, err := Parse([]byte(y))
		if err == nil {
			t.Errorf("%s: expected error", name)
			continue
		}
		if strings.Contains(err.Error(), secret) || strings.Contains(err.Error(), "Zx9Q") {
			t.Errorf("%s: error echoes the secret: %v", name, err)
		}
	}
	if _, err := Parse([]byte("providers: [{name: a, type: anthropic, api_key_env: ANTHROPIC_API_KEY}]\n")); err != nil {
		t.Errorf("valid name rejected: %v", err)
	}
}

func TestModelEfforts(t *testing.T) {
	prov := "providers: [{name: c, type: anthropic, api_key_env: K}, {name: o, type: openai}, {name: b, type: bedrock, region: us-east-1}]\n"
	ok := prov + "models: [{alias: a, provider: c, model: m, efforts: [low, high, max], default_effort: high}, {alias: g, provider: o, model: m, efforts: [minimal, high]}]\n"
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("valid efforts rejected: %v", err)
	}
	bad := map[string]string{
		"unknown level":        "models: [{alias: a, provider: c, model: m, efforts: [turbo]}]\n",
		"level of other type":  "models: [{alias: a, provider: c, model: m, efforts: [minimal]}]\n",
		"duplicate":            "models: [{alias: a, provider: c, model: m, efforts: [low, low]}]\n",
		"default not listed":   "models: [{alias: a, provider: c, model: m, efforts: [low], default_effort: high}]\n",
		"default without list": "models: [{alias: a, provider: c, model: m, default_effort: high}]\n",
		"provider without one": "models: [{alias: a, provider: b, model: m, efforts: [low]}]\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(prov + y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestModelAttachments(t *testing.T) {
	prov := "providers: [{name: c, type: anthropic, api_key_env: K}, {name: l, type: ollama}, {name: v, type: vllm}, {name: x, type: langchain, base_url: \"http://127.0.0.1:8001\"}]\n"
	cfg, err := Parse([]byte(prov + "models: [{alias: a, provider: c, model: m}, {alias: off, provider: c, model: m, attachments: []}, {alias: o, provider: l, model: m}, {alias: ov, provider: l, model: m, attachments: [image]}, {alias: vv, provider: v, model: m, attachments: [image]}]\n"))
	if err != nil {
		t.Fatalf("valid attachments rejected: %v", err)
	}
	ptype := map[string]string{"c": "anthropic", "l": "ollama", "v": "vllm"}
	want := map[string]string{"a": "image,pdf", "off": "", "o": "", "ov": "image", "vv": "image"}
	for _, m := range cfg.Models {
		if got := strings.Join(ModelAttachments(m, ptype[m.Provider]), ","); got != want[m.Alias] {
			t.Errorf("%s: attachments %q, want %q", m.Alias, got, want[m.Alias])
		}
	}
	bad := map[string]string{
		"unknown kind":     "models: [{alias: a, provider: c, model: m, attachments: [video]}]\n",
		"duplicate":        "models: [{alias: a, provider: c, model: m, attachments: [pdf, pdf]}]\n",
		"ollama pdf":       "models: [{alias: a, provider: l, model: m, attachments: [pdf]}]\n",
		"local preset pdf": "models: [{alias: a, provider: v, model: m, attachments: [pdf]}]\n",
		"langchain":        "models: [{alias: a, provider: x, model: m, attachments: [image]}]\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(prov + y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestEncryptionConfig(t *testing.T) {
	bad := map[string]string{
		"previous without key": "encryption: {previous_key_envs: [OLD]}\n",
		"repeat current":       "encryption: {key_env: K, previous_key_envs: [K]}\n",
		"repeat previous":      "encryption: {key_env: K, previous_key_envs: [A, A]}\n",
		"empty previous":       "encryption: {key_env: K, previous_key_envs: ['']}\n",
	}
	for name, y := range bad {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}

	off := Encryption{}
	if k, err := off.Keyring(); k != nil || err != nil {
		t.Fatalf("off: %v %v", k, err)
	}
	const hexKey = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"
	t.Setenv("TEST_DATA_KEY", hexKey)
	t.Setenv("TEST_OLD_KEY", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=") // same bytes, base64
	t.Setenv("TEST_BAD_KEY", "not-a-key-Zx9Q")
	e := Encryption{KeyEnv: "TEST_DATA_KEY", PreviousKeyEnvs: []string{"TEST_OLD_KEY"}}
	if k, err := e.Keyring(); err != nil || k == nil || k.KeyID() == "" {
		t.Fatalf("valid keys: %v %v", k, err)
	}
	for name, e := range map[string]Encryption{
		"unset":        {KeyEnv: "TEST_UNSET_KEY"},
		"malformed":    {KeyEnv: "TEST_BAD_KEY"},
		"bad previous": {KeyEnv: "TEST_DATA_KEY", PreviousKeyEnvs: []string{"TEST_BAD_KEY"}},
	} {
		_, err := e.Keyring()
		if err == nil {
			t.Errorf("%s: expected error", name)
			continue
		}
		if strings.Contains(err.Error(), "Zx9Q") || strings.Contains(err.Error(), hexKey) {
			t.Errorf("%s: error echoes the key: %v", name, err)
		}
	}
}

func TestFirecrackerProxyConfig(t *testing.T) {
	// Firecracker reaches the proxy over vsock: no listen address or
	// proxy_address is needed.
	c, err := Parse([]byte("sandbox: {mode: firecracker, network: proxy, firecracker: {kernel: /k, rootfs: /r}, egress: {allowed_hosts: [pypi.org]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Sandbox.Egress.MaxConnections != 32 {
		t.Fatalf("defaults: %+v", c.Sandbox.Egress)
	}
	if _, err := Parse([]byte("sandbox: {mode: firecracker, network: bridge, firecracker: {kernel: /k, rootfs: /r}}\n")); err == nil {
		t.Fatal("bridge networking on firecracker must be refused")
	}
	if _, err := Parse([]byte("sandbox: {mode: local, network: proxy, egress: {allowed_hosts: [pypi.org]}}\n")); err == nil {
		t.Fatal("proxy mode needs docker, kubernetes or firecracker")
	}
}

func TestMailConfig(t *testing.T) {
	const base = "server: {public_url: https://h.example.com}\n"
	c, err := Parse([]byte(base + "mail: {smtp_host: smtp.example.com, from: 'Harness <h@example.com>', username: u, password_env: SMTP_PW}\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Mail
	if !m.Enabled() || m.TLS != "starttls" || m.SMTPPort != 587 || len(m.Events) != len(MailEvents) || m.MaxPerUserHour != 20 || !m.EventEnabled("approval") {
		t.Fatalf("defaults: %+v", m)
	}
	c, err = Parse([]byte(base + "mail: {smtp_host: smtp.example.com, tls: tls, from: h@example.com, events: [invite]}\n"))
	if err != nil || c.Mail.SMTPPort != 465 || c.Mail.EventEnabled("approval") || !c.Mail.EventEnabled("invite") {
		t.Fatalf("tls: %+v %v", c.Mail, err)
	}
	if _, err := Parse([]byte("server: {public_url: http://127.0.0.1:8080}\nmail: {smtp_host: 127.0.0.1, smtp_port: 25, tls: none, from: h@example.com}\n")); err != nil {
		t.Fatalf("loopback relay: %v", err)
	}
	if c, _ := Parse([]byte("{}")); c.Mail.Enabled() || c.Mail.EventEnabled("invite") {
		t.Fatal("mail on by default")
	}
	for name, y := range map[string]string{
		"plaintext remote":    base + "mail: {smtp_host: smtp.example.com, tls: none, from: h@example.com}",
		"bad tls":             base + "mail: {smtp_host: smtp.example.com, tls: maybe, from: h@example.com}",
		"no from":             base + "mail: {smtp_host: smtp.example.com}",
		"header injection":    base + "mail: {smtp_host: smtp.example.com, from: \"h@example.com\\r\\nBcc: x@evil.test\"}",
		"host injection":      base + "mail: {smtp_host: \"smtp.example.com\\r\\nX\", from: h@example.com}",
		"host with port":      base + "mail: {smtp_host: \"smtp.example.com:25\", from: h@example.com}",
		"user without pw":     base + "mail: {smtp_host: smtp.example.com, from: h@example.com, username: u}",
		"inline password":     base + "mail: {smtp_host: smtp.example.com, from: h@example.com, username: u, password_env: \"hunter2!\"}",
		"unknown event":       base + "mail: {smtp_host: smtp.example.com, from: h@example.com, events: [everything]}",
		"no public url":       "mail: {smtp_host: smtp.example.com, from: h@example.com}",
		"http public url":     "server: {public_url: http://h.example.com}\nmail: {smtp_host: smtp.example.com, from: h@example.com}",
		"settings, no host":   base + "mail: {from: h@example.com}",
		"bad port":            base + "mail: {smtp_host: smtp.example.com, smtp_port: 70000, from: h@example.com}",
		"cap too high":        base + "mail: {smtp_host: smtp.example.com, from: h@example.com, max_per_user_hour: 5000}",
		"public url userinfo": "server: {public_url: \"https://u:p@h.example.com\"}\nmail: {smtp_host: smtp.example.com, from: h@example.com}",
	} {
		if _, err := Parse([]byte(y + "\n")); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error echoes the secret: %v", name, err)
		}
	}
	if _, err := Parse([]byte(base + "mail: {smtp_host: \"::1\", tls: none, from: h@example.com}\n")); err != nil {
		t.Errorf("IPv6 loopback: %v", err)
	}
}

func TestProviderConfig(t *testing.T) {
	ok := func(y string) *Config {
		t.Helper()
		c, err := Parse([]byte(y))
		if err != nil {
			t.Fatalf("%s: %v", y, err)
		}
		return c
	}
	c := ok("server: {addr: '127.0.0.1:9000'}\nproviders: [{name: v, type: vllm}, {name: l, type: llamacpp}, {name: o, type: ollama}, {name: s, type: sglang, stream_usage: false}]\n" +
		"models: [{alias: a, provider: v, model: m, tools: false}, {alias: b, provider: o, model: m}]")
	if c.Providers[0].URL() != "http://127.0.0.1:8000/v1" || c.Providers[2].URL() != "http://127.0.0.1:11434" {
		t.Fatalf("preset urls: %q %q", c.Providers[0].URL(), c.Providers[2].URL())
	}
	if c.Providers[0].StreamsUsage() == false || c.Providers[3].StreamsUsage() {
		t.Fatal("stream_usage")
	}
	if c.Models[0].ToolsEnabled() || !c.Models[1].ToolsEnabled() {
		t.Fatal("tools")
	}
	c = ok("providers: [{name: r, type: openai, base_url: 'http://gpu-box.internal:8000/v1', allow_insecure_http: true}]")
	if !c.Providers[0].InsecureRemote() {
		t.Fatal("insecure remote not reported")
	}
	ok("providers: [{name: r, type: vllm, base_url: 'https://gpu-box.internal/v1'}]")
	ok("providers: [{name: r, type: openai, base_url: 'http://localhost:1234/v1'}]")
	ok("providers: [{name: r, type: openai, base_url: 'http://[::1]:1234/v1'}]")

	for name, y := range map[string]string{
		"unknown type":          "providers: [{name: r, type: koboldx}]",
		"remote http":           "providers: [{name: r, type: vllm, base_url: 'http://10.0.0.5:8000/v1'}]",
		"remote http ollama":    "providers: [{name: r, type: ollama, base_url: 'http://gpu-box:11434'}]",
		"insecure with https":   "providers: [{name: r, type: vllm, base_url: 'https://gpu-box/v1', allow_insecure_http: true}]",
		"insecure without url":  "providers: [{name: r, type: anthropic, api_key_env: K, allow_insecure_http: true}]",
		"credentials in url":    "providers: [{name: r, type: openai, base_url: 'https://u:p@gpu-box/v1'}]",
		"query in url":          "providers: [{name: r, type: openai, base_url: 'https://gpu-box/v1?key=x'}]",
		"not http":              "providers: [{name: r, type: openai, base_url: 'file:///etc/passwd'}]",
		"stream_usage on other": "providers: [{name: r, type: ollama, stream_usage: false}]",
		// llama.cpp's default port is the harness's default port.
		"harness port":         "providers: [{name: r, type: llamacpp}]",
		"harness port all ifs": "server: {addr: ':9000'}\nproviders: [{name: r, type: openai, base_url: 'http://127.0.0.1:9000/v1'}]",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		} else {
			t.Logf("%s: %v", name, err)
		}
	}
}

// The configurations shipped under deploy/ must load.
func TestDeployConfigs(t *testing.T) {
	t.Setenv("DB_PASSWORD", "x")
	if _, err := Load("../../deploy/quickstart/harness.yaml"); err != nil {
		t.Fatalf("quickstart: %v", err)
	}
	raw, err := os.ReadFile("../../deploy/kubernetes/harness/configmap.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var cm struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(raw, &cm); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTHROPIC_API_KEY", "x")
	if _, err := Parse([]byte(cm.Data["harness.yaml"])); err != nil {
		t.Fatalf("kubernetes configmap: %v", err)
	}
}

func TestProviderLocal(t *testing.T) {
	yes, no := true, false
	for _, tc := range []struct {
		p    ProviderConfig
		want bool
	}{
		{ProviderConfig{Type: "ollama"}, true},
		{ProviderConfig{Type: "vllm"}, true},
		{ProviderConfig{Type: "openai", BaseURL: "https://gpu-box.internal/v1"}, true},
		{ProviderConfig{Type: "openai", BaseURL: "https://gpu-box/v1"}, true},
		{ProviderConfig{Type: "openai", BaseURL: "http://192.168.1.20:8000/v1"}, true},
		{ProviderConfig{Type: "openai", BaseURL: "http://[fd00::5]:8000/v1"}, true},
		{ProviderConfig{Type: "openai"}, false},
		{ProviderConfig{Type: "openai", BaseURL: "https://api.together.xyz/v1"}, false},
		{ProviderConfig{Type: "ollama", BaseURL: "https://ollama.com"}, false},
		{ProviderConfig{Type: "openai", BaseURL: "https://8.8.8.8/v1"}, false},
		{ProviderConfig{Type: "anthropic"}, false},
		{ProviderConfig{Type: "bedrock", Local: &yes}, true},
		{ProviderConfig{Type: "ollama", Local: &no}, false},
	} {
		if got := tc.p.IsLocal(); got != tc.want {
			t.Errorf("%+v: local %v, want %v", tc.p, got, tc.want)
		}
	}
}

func TestChatVisionConfig(t *testing.T) {
	base := "providers: [{name: o, type: ollama}]\nmodels: [{alias: eyes, provider: o, model: gemma3, attachments: [image]}, {alias: text, provider: o, model: qwen}]\n"
	c, err := Parse([]byte(base + "chat: {vision: {model: eyes}}"))
	if err != nil || c.Chat.Vision.MaxPages != 20 || c.Chat.Vision.Timeout != 2*time.Minute || !c.Chat.Vision.ScannedPDFs() {
		t.Fatalf("defaults: %+v %v", c.Chat.Vision, err)
	}
	for name, y := range map[string]string{
		"unknown model": "chat: {vision: {model: nope}}",
		"blind model":   "chat: {vision: {model: text}}",
		"too many":      "chat: {vision: {model: eyes, max_pages: 500}}",
	} {
		if _, err := Parse([]byte(base + y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestChatWebSearchConfig(t *testing.T) {
	c, err := Parse([]byte("chat: {web_search: {provider: brave, api_key_env: BRAVE_KEY}}"))
	if err != nil || c.Chat.WebSearch.MaxResults != 5 || c.Chat.WebSearch.PagesToRead() != 2 || c.Chat.WebSearch.Timeout != 15*time.Second {
		t.Fatalf("defaults: %+v %v", c.Chat.WebSearch, err)
	}
	for _, y := range []string{
		"chat: {web_search: {provider: searxng, url: 'https://search.example.org'}}",
		"chat: {web_search: {provider: searxng, url: 'http://127.0.0.1:8888'}}",
		"chat: {web_search: {provider: searxng, url: 'http://searx.lan:8080', allow_insecure_http: true}}",
		"chat: {web_search: {provider: tavily, api_key_env: T, read_pages: 0}}",
	} {
		if _, err := Parse([]byte(y)); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	for name, y := range map[string]string{
		"unknown provider": "chat: {web_search: {provider: google}}",
		"searxng no url":   "chat: {web_search: {provider: searxng}}",
		"plain http":       "chat: {web_search: {provider: searxng, url: 'http://searx.lan:8080'}}",
		"key in url":       "chat: {web_search: {provider: searxng, url: 'https://u:p@searx.example.org'}}",
		"query in url":     "chat: {web_search: {provider: searxng, url: 'https://searx.example.org/?token=x'}}",
		"brave no key":     "chat: {web_search: {provider: brave}}",
		"brave with url":   "chat: {web_search: {provider: brave, api_key_env: K, url: 'https://evil.example'}}",
		"too many pages":   "chat: {web_search: {provider: brave, api_key_env: K, read_pages: 9}}",
		"too many results": "chat: {web_search: {provider: brave, api_key_env: K, max_results: 50}}",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSkillsConfig(t *testing.T) {
	c, err := Parse([]byte("{}"))
	if err != nil || c.Skills.MaxPerUser != 100 || c.Skills.MaxBytes != 2<<20 || c.Skills.MaxFiles != 200 ||
		c.Skills.GitHub.MaxArchiveBytes != 50<<20 || c.Skills.Scripts.Enabled || c.Skills.Scripts.Timeout != time.Minute {
		t.Fatalf("defaults: %+v %v", c.Skills, err)
	}
	for _, y := range []string{
		"skills: {disabled: true}",
		"skills: {github: {token_env: GH_TOKEN}}",
		"sandbox: {mode: docker}\nskills: {scripts: {enabled: true}}",
		"sandbox: {mode: docker, network: none}\nskills: {scripts: {enabled: true, timeout: 30s}}",
	} {
		if _, err := Parse([]byte(y)); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	for name, y := range map[string]string{
		"scripts without a sandbox": "sandbox: {mode: none}\nskills: {scripts: {enabled: true}}",
		"scripts in local mode":     "sandbox: {mode: local}\nskills: {scripts: {enabled: true}}",
		"scripts with network":      "sandbox: {mode: docker, network: bridge}\nskills: {scripts: {enabled: true}}",
		"timeout over sandbox":      "sandbox: {mode: docker, timeout: 1m}\nskills: {scripts: {enabled: true, timeout: 5m}}",
		"token in token_env":        "skills: {github: {token_env: 'ghp_abc-123'}}",
		"huge skills":               "skills: {max_bytes: 1073741824}",
		"zero archive":              "skills: {github: {max_archive_bytes: 10}}",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestMetricsAndUsageConfig(t *testing.T) {
	c, err := Parse([]byte("{}"))
	if err != nil || c.Metrics.Enabled || c.Metrics.Addr != "127.0.0.1:9090" || c.Usage.Currency != "USD" {
		t.Fatalf("defaults: %+v %+v %v", c.Metrics, c.Usage, err)
	}
	t.Setenv("METRICS_TOKEN", "0123456789abcdef0123")
	t.Setenv("SHORT_TOKEN", "short")
	for _, y := range []string{
		"metrics: {enabled: true}",
		"metrics: {enabled: true, addr: 'localhost:9100'}",
		"metrics: {enabled: true, addr: '[::1]:9100'}",
		"metrics: {enabled: true, addr: ':9090', token_env: METRICS_TOKEN}",
		"metrics: {addr: ':9090'}", // off: not checked
		"usage: {currency: EUR}",
		"models: [{alias: a, provider: p, model: m, price: {input: 3, output: 15, cache_read: 0.3, cache_write: 0}}]",
	} {
		if _, err := Parse([]byte(y)); err != nil && !strings.Contains(err.Error(), "provider") {
			t.Errorf("%s: %v", y, err)
		}
	}
	for name, y := range map[string]string{
		"open address, no token": "metrics: {enabled: true, addr: '0.0.0.0:9090'}",
		"all interfaces":         "metrics: {enabled: true, addr: ':9090'}",
		"token missing":          "metrics: {enabled: true, addr: ':9090', token_env: NOT_SET_ANYWHERE_X}",
		"token too short":        "metrics: {enabled: true, token_env: SHORT_TOKEN}",
		"secret pasted":          "metrics: {enabled: true, token_env: 'abc-123!'}",
		"same as server":         "server: {addr: '127.0.0.1:9090'}\nmetrics: {enabled: true}",
		"no port":                "metrics: {enabled: true, addr: '127.0.0.1'}",
		"bad currency":           "usage: {currency: \"US\\nD\"}",
		"negative price":         "models: [{alias: a, provider: p, model: m, price: {input: -1, output: 1}}]",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSCIMConfig(t *testing.T) {
	c, err := Parse([]byte("{}"))
	if err != nil || c.SCIM.Enabled || c.SCIM.DefaultRole != "viewer" {
		t.Fatalf("defaults: %+v %v", c.SCIM, err)
	}
	t.Setenv("SCIM_TOKEN_OK", "0123456789abcdef0123456789abcdef")
	t.Setenv("SCIM_TOKEN_SHORT", "0123456789abcdef")
	for _, y := range []string{
		"scim: {enabled: true, token_env: SCIM_TOKEN_OK}",
		"scim: {enabled: true, token_env: SCIM_TOKEN_OK, default_role: operator, role_mapping: {Admins: admin, 'aad-1': operator}}",
		"scim: {token_env: SCIM_TOKEN_SHORT}", // off: not checked
	} {
		if _, err := Parse([]byte(y)); err != nil {
			t.Errorf("%s: %v", y, err)
		}
	}
	for name, y := range map[string]string{
		"no token env":  "scim: {enabled: true}",
		"token missing": "scim: {enabled: true, token_env: NOT_SET_ANYWHERE_X}",
		"token short":   "scim: {enabled: true, token_env: SCIM_TOKEN_SHORT}",
		"secret pasted": "scim: {enabled: true, token_env: 'abc-123!'}",
		"bad default":   "scim: {enabled: true, token_env: SCIM_TOKEN_OK, default_role: root}",
		"bad mapping":   "scim: {enabled: true, token_env: SCIM_TOKEN_OK, role_mapping: {g: superuser}}",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestSubagentsConfig(t *testing.T) {
	c, err := Parse([]byte("{}"))
	sa := c.Agent.Subagents
	if err != nil || sa.Disabled || sa.MaxParallel != 4 || sa.MaxPerRun != 20 || sa.MaxIterations != 30 || sa.Timeout != 20*time.Minute {
		t.Fatalf("defaults: %+v %v", sa, err)
	}
	const models = "providers: [{name: p, type: openai, base_url: 'http://127.0.0.1:1/v1'}]\nmodels: [{alias: small, provider: p, model: m}]\n"
	ok := models + "agent: {subagents: {max_parallel: 2, definitions: [{name: reviewer, description: Reviews, tools: [read_file], model: small}]}}"
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("valid: %v", err)
	}
	for _, y := range []string{
		"agent: {subagents: {max_parallel: -1}}",
		"agent: {subagents: {max_parallel: 17}}",
		"agent: {subagents: {timeout: 1s}}",
		"agent: {subagents: {definitions: [{name: Reviewer, description: x}]}}",
		"agent: {subagents: {definitions: [{name: general, description: x}]}}",
		"agent: {subagents: {definitions: [{name: r, description: ''}]}}",
		"agent: {subagents: {definitions: [{name: r, description: x, tools: ['bad tool']}]}}",
		models + "agent: {subagents: {definitions: [{name: r, description: x, model: nope}]}}",
		"agent: {subagents: {definitions: [{name: r, description: x}, {name: r, description: y}]}}",
	} {
		if _, err := Parse([]byte(y)); err == nil {
			t.Errorf("accepted %q", y)
		}
	}
}

func TestEmbeddingsConfig(t *testing.T) {
	c, err := Parse([]byte("{}"))
	if err != nil || c.Embeddings.On() {
		t.Fatalf("off by default: %+v %v", c.Embeddings, err)
	}
	const prov = "providers: [{name: p, type: openai, base_url: 'http://127.0.0.1:1/v1'}, {name: a, type: anthropic, api_key_env: K}, {name: o, type: ollama}]\n"
	c, err = Parse([]byte(prov + "embeddings: {provider: p, model: text-embedding-3-small, allowed_roles: [operator]}"))
	e := c.Embeddings
	if err != nil || !e.On() || e.BatchSize != 32 || e.MaxChunks != 400 || e.Timeout != time.Minute || e.IndexInterval != time.Minute {
		t.Fatalf("defaults: %+v %v", e, err)
	}
	if _, err := Parse([]byte(prov + "embeddings: {provider: o, model: nomic-embed-text, query_prefix: 'search_query: '}")); err != nil {
		t.Fatalf("ollama: %v", err)
	}
	for _, y := range []string{
		"embeddings: {provider: nope, model: m}",
		"embeddings: {provider: a, model: m}",
		"embeddings: {provider: p}",
		"embeddings: {provider: p, model: m, dimensions: -1}",
		"embeddings: {provider: p, model: m, batch_size: 1000}",
		"embeddings: {provider: p, model: m, index_interval: 1s}",
		"embeddings: {provider: p, model: m, allowed_roles: [root]}",
	} {
		if _, err := Parse([]byte(prov + y)); err == nil {
			t.Errorf("accepted %q", y)
		}
	}
}
