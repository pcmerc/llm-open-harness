package config

import (
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"
)

// LocalPresets are provider types for popular self-hosted servers. Each
// speaks the OpenAI Chat Completions API; the preset only supplies the
// server's usual local address. Others (llamafile, Jan, KoboldCpp, ...) work
// with type openai and a base_url.
var LocalPresets = map[string]string{
	"vllm":     "http://127.0.0.1:8000/v1",
	"sglang":   "http://127.0.0.1:30000/v1",
	"lmstudio": "http://127.0.0.1:1234/v1",
	"llamacpp": "http://127.0.0.1:8080/v1",
	"localai":  "http://127.0.0.1:8080/v1",
	"tgi":      "http://127.0.0.1:8080/v1",
}

// ProviderTypes lists every supported provider type.
func ProviderTypes() []string {
	t := []string{"anthropic", "openai", "ollama", "bedrock", "vertex", "vertex-claude", "langchain"}
	for k := range LocalPresets {
		t = append(t, k)
	}
	slices.Sort(t)
	return t
}

// OpenAICompatible reports whether a provider type uses the OpenAI Chat
// Completions adapter (openai and the local presets).
func OpenAICompatible(typ string) bool {
	_, preset := LocalPresets[typ]
	return typ == "openai" || preset
}

// URL returns the provider's base URL: base_url, or the preset's default.
func (p ProviderConfig) URL() string {
	if p.BaseURL != "" {
		return p.BaseURL
	}
	if u, ok := LocalPresets[p.Type]; ok {
		return u
	}
	if p.Type == "ollama" {
		return "http://127.0.0.1:11434"
	}
	return ""
}

// StreamsUsage reports whether streamed requests ask for token usage
// (stream_options.include_usage). Default on; turn off for a server that
// rejects it. Without usage, token budgets can't count streamed calls.
func (p ProviderConfig) StreamsUsage() bool { return p.StreamUsage == nil || *p.StreamUsage }

// InsecureRemote reports whether the provider sends requests over plain
// http to a host other than loopback (allowed only with allow_insecure_http).
func (p ProviderConfig) InsecureRemote() bool {
	u, err := url.Parse(p.URL())
	return err == nil && u.Scheme == "http" && !loopbackHost(u.Hostname())
}

// cloudTypes are hosted APIs: never local unless local: true says so.
var cloudTypes = map[string]bool{"anthropic": true, "bedrock": true, "vertex": true, "vertex-claude": true, "langchain": true}

// IsLocal reports whether the provider runs on your own hardware or
// network: local when set, else worked out from its type and address.
func (p ProviderConfig) IsLocal() bool {
	if p.Local != nil {
		return *p.Local
	}
	if cloudTypes[p.Type] {
		return false
	}
	u, err := url.Parse(p.URL())
	if err != nil || u.Hostname() == "" {
		return false // openai without base_url: api.openai.com
	}
	return localHost(u.Hostname())
}

// localHost reports whether a host name or address is on this machine or
// a private network.
func localHost(h string) bool {
	h = strings.ToLower(strings.TrimSuffix(h, "."))
	if ip := net.ParseIP(h); ip != nil {
		return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast()
	}
	if h == "localhost" || !strings.Contains(h, ".") {
		return true
	}
	for _, suf := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa"} {
		if strings.HasSuffix(h, suf) {
			return true
		}
	}
	return false
}

// ToolsEnabled reports whether the model is offered tools. Default on.
func (m ModelConfig) ToolsEnabled() bool { return m.Tools == nil || *m.Tools }

func (c *Config) validateProvider(p ProviderConfig) error {
	bad := func(f string, a ...any) error {
		return fmt.Errorf("config: provider %q: "+f, append([]any{p.Name}, a...)...)
	}
	if !slices.Contains(ProviderTypes(), p.Type) {
		return bad("unknown type %q (supported: %s)", p.Type, strings.Join(ProviderTypes(), ", "))
	}
	if p.StreamUsage != nil && !OpenAICompatible(p.Type) {
		return bad("stream_usage applies only to OpenAI-compatible types")
	}
	raw := p.URL()
	if raw == "" {
		if p.AllowInsecureHTTP {
			return bad("allow_insecure_http needs a base_url")
		}
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || (u.Scheme != "https" && u.Scheme != "http") {
		return bad("base_url must be an http(s) URL with a host")
	}
	if u.User != nil {
		return bad("base_url must not contain credentials; use api_key_env")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return bad("base_url must not have a query or fragment")
	}
	if u.Scheme == "http" && !loopbackHost(u.Hostname()) && !p.AllowInsecureHTTP {
		return bad("base_url %s is plain http to another host: prompts, code and API keys would cross the network unencrypted. "+
			"Use https (e.g. a TLS reverse proxy in front of the server), or set allow_insecure_http: true for a trusted private network", u.Host)
	}
	if u.Scheme == "https" && p.AllowInsecureHTTP {
		return bad("allow_insecure_http is set but base_url is https; remove it")
	}
	// A preset's default port can be the harness's own (8080).
	if loopbackHost(u.Hostname()) && sameLoopbackPort(u, c.Server.Addr) {
		return bad("base_url %s points at this harness server (server.addr %s); set base_url to the model server's address", u.Host, c.Server.Addr)
	}
	return nil
}

// sameLoopbackPort reports whether a loopback URL targets the port the
// harness listens on, when it listens on loopback or all interfaces.
func sameLoopbackPort(u *url.URL, addr string) bool {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	up := u.Port()
	if up == "" {
		up = map[string]string{"http": "80", "https": "443"}[u.Scheme]
	}
	if up != port {
		return false
	}
	return host == "" || host == "0.0.0.0" || host == "::" || loopbackHost(host)
}
