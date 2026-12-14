package server

import (
	"testing"
)

func TestProjectEgressHosts(t *testing.T) {
	e := setup(t)
	var p struct {
		ID     string `json:"id"`
		Config struct {
			EgressHosts *[]string `json:"egress_hosts"`
		} `json:"config"`
	}
	// Without sandbox.network: proxy only "off" may be stored.
	if c := e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "a", "config": map[string]any{"egress_hosts": []string{"pypi.org"}}}, nil); c != 400 {
		t.Fatalf("hosts without proxy mode: %d", c)
	}
	if c := e.call(t, "alice", "POST", "/v1/projects", map[string]any{"name": "a", "config": map[string]any{"egress_hosts": []string{}}}, &p); c != 201 || p.Config.EgressHosts == nil || len(*p.Config.EgressHosts) != 0 {
		t.Fatalf("network off: %d %+v", c, p.Config.EgressHosts)
	}

	e.srvCfg.Sandbox.Network = "proxy"
	e.srvCfg.Sandbox.Egress.AllowedHosts = []string{"*.github.com", "pypi.org"}
	for _, bad := range [][]string{{"evil.com"}, {"*.com"}, {"github.com"}, {"PyPI.org"}, {"*"}} {
		if c := e.call(t, "alice", "PATCH", "/v1/projects/"+p.ID, map[string]any{"config": map[string]any{"egress_hosts": bad}}, nil); c != 400 {
			t.Errorf("%v: got %d, want 400 (projects may only narrow)", bad, c)
		}
	}
	if c := e.call(t, "alice", "PATCH", "/v1/projects/"+p.ID, map[string]any{"config": map[string]any{"egress_hosts": []string{"api.github.com", "pypi.org"}}}, &p); c != 200 || len(*p.Config.EgressHosts) != 2 {
		t.Fatalf("narrowing: %d", c)
	}
	p.Config.EgressHosts = nil // omitempty: a decode would leave the old value
	if c := e.call(t, "alice", "PATCH", "/v1/projects/"+p.ID, map[string]any{"config": map[string]any{}}, &p); c != 200 || p.Config.EgressHosts != nil {
		t.Fatalf("inherit: %d %+v", c, p.Config.EgressHosts)
	}

	var plugins struct {
		Network struct {
			Mode  string   `json:"mode"`
			Hosts []string `json:"allowed_hosts"`
		} `json:"sandbox_network"`
	}
	if c := e.call(t, "viewer", "GET", "/v1/plugins", nil, &plugins); c != 200 || plugins.Network.Mode != "proxy" || len(plugins.Network.Hosts) != 2 {
		t.Fatalf("plugins network: %d %+v", c, plugins.Network)
	}
}
