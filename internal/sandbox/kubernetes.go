package sandbox

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/pcmerc/llm-open-harness/internal/config"
)

const (
	inClusterTokenFile = "/var/run/secrets/kubernetes.io/serviceaccount/token"
	inClusterCAFile    = "/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"
	sandboxLabel       = "llm-open-harness/sandbox"
)

// Kubernetes runs each command as a short-lived, locked-down pod. It talks
// to the API server directly (no client-go) and needs only: pods
// create/get/list/delete, pods/log get, and networkpolicies list in its
// namespace (see deploy/kubernetes/sandbox.yaml).
//
// Network isolation for network=none (and proxy) is enforced by a default-deny
// NetworkPolicy in the namespace (pod specs cannot disable networking);
// New refuses to start if it can see that no such policy exists.
type Kubernetes struct {
	cfg       config.Sandbox
	k         config.KubernetesSandbox
	api       string
	client    *http.Client
	tokenFile string
	token     string
	root      string // absolute workspace_root on the server (same PVC)
}

func newKubernetes(ctx context.Context, cfg config.Sandbox) (*Kubernetes, error) {
	k := cfg.Kubernetes
	ex := &Kubernetes{cfg: cfg, k: k, api: strings.TrimRight(k.APIServer, "/")}
	if ex.api == "" {
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" {
			return nil, errors.New("sandbox: kubernetes.api_server not set and not running in-cluster")
		}
		ex.api = "https://" + host + ":" + port
	}
	if !strings.HasPrefix(ex.api, "https://") {
		return nil, errors.New("sandbox: kubernetes.api_server must be https")
	}
	switch {
	case k.TokenEnv != "":
		ex.token = os.Getenv(k.TokenEnv)
		if ex.token == "" {
			return nil, errors.New("sandbox: the variable named by kubernetes.token_env is empty")
		}
	case k.TokenFile != "":
		ex.tokenFile = k.TokenFile
	default:
		ex.tokenFile = inClusterTokenFile
	}
	caFile := k.CAFile
	if caFile == "" {
		caFile = inClusterCAFile
	}
	pem, err := os.ReadFile(caFile)
	if err != nil {
		return nil, fmt.Errorf("sandbox: read kubernetes CA: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(pem) {
		return nil, errors.New("sandbox: kubernetes CA file has no certificates")
	}
	ex.client = &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12},
		Proxy:           http.ProxyFromEnvironment,
	}}
	if ex.root, err = filepath.Abs(cfg.WorkspaceRoot); err != nil {
		return nil, err
	}
	if err := ex.checkNetworkPolicy(ctx); err != nil {
		return nil, err
	}
	go ex.reaper()
	return ex, nil
}

// NewKubernetesForTest builds an executor against a test API server.
func NewKubernetesForTest(cfg config.Sandbox, api string, client *http.Client, token string) *Kubernetes {
	root, _ := filepath.Abs(cfg.WorkspaceRoot)
	return &Kubernetes{cfg: cfg, k: cfg.Kubernetes, api: api, client: client, token: token, root: root}
}

func (k *Kubernetes) Name() string { return "kubernetes" }

func (k *Kubernetes) bearer() (string, error) {
	if k.token != "" {
		return k.token, nil
	}
	// Re-read each time: projected service account tokens rotate.
	b, err := os.ReadFile(k.tokenFile)
	if err != nil {
		return "", fmt.Errorf("sandbox: read kubernetes token: %w", err)
	}
	return strings.TrimSpace(string(b)), nil
}

type apiStatusError struct {
	Code int
	Msg  string
}

func (e *apiStatusError) Error() string {
	return fmt.Sprintf("kubernetes API: HTTP %d: %s", e.Code, e.Msg)
}

func (k *Kubernetes) do(ctx context.Context, method, path string, body any, out any, maxBytes int64) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, k.api+path, rd)
	if err != nil {
		return nil, err
	}
	tok, err := k.bearer()
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if maxBytes <= 0 {
		maxBytes = 4 << 20
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 300 {
		msg := string(data)
		var st struct{ Message string }
		if json.Unmarshal(data, &st) == nil && st.Message != "" {
			msg = st.Message
		}
		if len(msg) > 500 {
			msg = msg[:500]
		}
		return nil, &apiStatusError{resp.StatusCode, msg}
	}
	if out != nil {
		return data, json.Unmarshal(data, out)
	}
	return data, nil
}

func (k *Kubernetes) ns() string { return url.PathEscape(k.k.Namespace) }

// checkNetworkPolicy verifies a default-deny egress policy exists when the
// sandbox is configured without network access, or with access only
// through the egress proxy.
func (k *Kubernetes) checkNetworkPolicy(ctx context.Context) error {
	if k.cfg.Network != "none" && k.cfg.Network != "proxy" {
		return nil
	}
	var list struct {
		Items []struct {
			Metadata struct{ Name string } `json:"metadata"`
			Spec     struct {
				PodSelector struct {
					MatchLabels map[string]string `json:"matchLabels"`
				} `json:"podSelector"`
				PolicyTypes []string          `json:"policyTypes"`
				Egress      []json.RawMessage `json:"egress"`
			} `json:"spec"`
		} `json:"items"`
	}
	_, err := k.do(ctx, "GET", "/apis/networking.k8s.io/v1/namespaces/"+k.ns()+"/networkpolicies", nil, &list, 0)
	var ae *apiStatusError
	if errors.As(err, &ae) && ae.Code == 403 {
		slog.Warn("sandbox: cannot verify a default-deny NetworkPolicy (no list permission); ensure one exists in the sandbox namespace", "namespace", k.k.Namespace)
		return nil
	}
	if err != nil {
		return fmt.Errorf("sandbox: list network policies: %w", err)
	}
	for _, p := range list.Items {
		selectsAll := len(p.Spec.PodSelector.MatchLabels) == 0 || p.Spec.PodSelector.MatchLabels[sandboxLabel] == "true"
		denyEgress := len(p.Spec.Egress) == 0
		hasEgressType := false
		for _, t := range p.Spec.PolicyTypes {
			hasEgressType = hasEgressType || t == "Egress"
		}
		if selectsAll && hasEgressType && denyEgress {
			return nil
		}
	}
	return fmt.Errorf("sandbox: network=%s but namespace %q has no default-deny egress NetworkPolicy; apply deploy/kubernetes/sandbox.yaml", k.cfg.Network, k.k.Namespace)
}

// subPath maps a workspace host path to its sub-path on the shared volume.
func (k *Kubernetes) subPath(ws string) (string, error) {
	abs, err := filepath.Abs(ws)
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(k.root, abs)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") || filepath.IsAbs(rel) {
		return "", fmt.Errorf("sandbox: workspace %q is outside workspace_root", ws)
	}
	return filepath.ToSlash(rel), nil
}

func sandboxUID() int64 {
	if uid := os.Getuid(); uid > 0 {
		return int64(uid)
	}
	return 65534
}

// PodSpec builds the pod manifest; exported for tests and auditing.
func (k *Kubernetes) PodSpec(req Request) (map[string]any, error) {
	sub, err := k.subPath(req.Workspace)
	if err != nil {
		return nil, err
	}
	uid := sandboxUID()
	if k.k.RunAsUser > 0 {
		uid = k.k.RunAsUser
	}
	f := false
	t := true
	env := []any{map[string]string{"name": "HOME", "value": "/workspace"}}
	if k.cfg.Network == "proxy" {
		for _, kv := range ProxyEnv(req.ProxyURL) {
			n, v, _ := strings.Cut(kv, "=")
			env = append(env, map[string]string{"name": n, "value": v})
		}
	}
	resources := map[string]any{"cpu": k.cfg.CPUs, "memory": k8sQuantity(k.cfg.Memory), "ephemeral-storage": "256Mi"}
	spec := map[string]any{
		"restartPolicy":                 "Never",
		"automountServiceAccountToken":  f,
		"enableServiceLinks":            f,
		"hostNetwork":                   f,
		"hostPID":                       f,
		"hostIPC":                       f,
		"activeDeadlineSeconds":         int64(req.Timeout.Seconds()) + 30,
		"terminationGracePeriodSeconds": 0,
		"securityContext": map[string]any{
			"runAsNonRoot":   t,
			"runAsUser":      uid,
			"runAsGroup":     uid,
			"seccompProfile": map[string]any{"type": "RuntimeDefault"},
		},
		"containers": []any{map[string]any{
			"name":       "sandbox",
			"image":      k.cfg.Image,
			"command":    []string{"sh", "-c", req.Command},
			"workingDir": "/workspace",
			"env":        env,
			"securityContext": map[string]any{
				"allowPrivilegeEscalation": f,
				"privileged":               f,
				"readOnlyRootFilesystem":   t,
				"capabilities":             map[string]any{"drop": []string{"ALL"}},
			},
			"resources": map[string]any{"limits": resources, "requests": resources},
			"volumeMounts": []any{
				map[string]any{"name": "workspace", "mountPath": "/workspace", "subPath": sub},
				map[string]any{"name": "tmp", "mountPath": "/tmp"},
			},
		}},
		"volumes": []any{
			map[string]any{"name": "workspace", "persistentVolumeClaim": map[string]any{"claimName": k.k.WorkspacePVC}},
			map[string]any{"name": "tmp", "emptyDir": map[string]any{"medium": "Memory", "sizeLimit": "64Mi"}},
		},
	}
	if k.cfg.Runtime != "" {
		spec["runtimeClassName"] = k.cfg.Runtime
	}
	if len(k.k.NodeSelector) > 0 {
		spec["nodeSelector"] = k.k.NodeSelector
	}
	if k.k.ServiceAccount != "" {
		spec["serviceAccountName"] = k.k.ServiceAccount
	}
	return map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"generateName": "harness-sbx-",
			"namespace":    k.k.Namespace,
			"labels":       map[string]string{sandboxLabel: "true", "app.kubernetes.io/managed-by": "llm-open-harness"},
		},
		"spec": spec,
	}, nil
}

// k8sQuantity converts docker-style sizes (512m, 1g) to Kubernetes (512Mi, 1Gi).
func k8sQuantity(s string) string {
	s = strings.TrimSpace(strings.ToLower(s))
	for suf, k := range map[string]string{"g": "Gi", "m": "Mi", "k": "Ki"} {
		if strings.HasSuffix(s, suf) {
			return strings.TrimSuffix(s, suf) + k
		}
	}
	return s
}

type podStatus struct {
	Metadata struct {
		Name string `json:"name"`
	} `json:"metadata"`
	Status struct {
		Phase             string `json:"phase"`
		Reason            string `json:"reason"`
		ContainerStatuses []struct {
			State struct {
				Terminated *struct {
					ExitCode int    `json:"exitCode"`
					Reason   string `json:"reason"`
				} `json:"terminated"`
				Waiting *struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

func (k *Kubernetes) Exec(ctx context.Context, req Request) (*Result, error) {
	defaults(&req, k.cfg)
	manifest, err := k.PodSpec(req)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	var created podStatus
	if _, err := k.do(ctx, "POST", "/api/v1/namespaces/"+k.ns()+"/pods", manifest, &created, 0); err != nil {
		return nil, fmt.Errorf("sandbox: create pod: %w", err)
	}
	name := created.Metadata.Name
	podPath := "/api/v1/namespaces/" + k.ns() + "/pods/" + url.PathEscape(name)
	defer func() {
		dctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_, _ = k.do(dctx, "DELETE", podPath+"?gracePeriodSeconds=0", nil, nil, 0)
	}()

	deadline := time.NewTimer(req.Timeout)
	defer deadline.Stop()
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	res := &Result{}
	for {
		var st podStatus
		if _, err := k.do(ctx, "GET", podPath, nil, &st, 0); err != nil {
			return nil, fmt.Errorf("sandbox: get pod: %w", err)
		}
		if st.Status.Phase == "Succeeded" || st.Status.Phase == "Failed" {
			res.ExitCode = -1
			if len(st.Status.ContainerStatuses) > 0 && st.Status.ContainerStatuses[0].State.Terminated != nil {
				res.ExitCode = st.Status.ContainerStatuses[0].State.Terminated.ExitCode
			}
			if st.Status.Reason == "DeadlineExceeded" {
				res.TimedOut = true
			}
			break
		}
		// Surface unrecoverable startup errors instead of waiting for the timeout.
		for _, cs := range st.Status.ContainerStatuses {
			if w := cs.State.Waiting; w != nil {
				switch w.Reason {
				case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError":
					return nil, fmt.Errorf("sandbox: pod failed to start: %s: %s", w.Reason, w.Message)
				}
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			res.TimedOut, res.ExitCode = true, -1
			res.Duration = time.Since(start)
			return res, nil
		case <-tick.C:
		}
	}
	// Pod logs interleave stdout and stderr; they are returned as Stdout.
	logs, err := k.do(ctx, "GET", podPath+"/log?container=sandbox&limitBytes="+strconv.Itoa(req.MaxOutput+1), nil, nil, int64(req.MaxOutput)+1)
	if err != nil {
		return nil, fmt.Errorf("sandbox: read logs: %w", err)
	}
	if len(logs) > req.MaxOutput {
		logs, res.Truncated = logs[:req.MaxOutput], true
	}
	res.Stdout = string(logs)
	res.Duration = time.Since(start)
	return res, nil
}

// reaper deletes sandbox pods orphaned by a crashed replica.
func (k *Kubernetes) reaper() {
	t := time.NewTicker(10 * time.Minute)
	defer t.Stop()
	for range t.C {
		k.reapOnce(context.Background())
	}
}

func (k *Kubernetes) reapOnce(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	var list struct {
		Items []struct {
			Metadata struct {
				Name              string    `json:"name"`
				CreationTimestamp time.Time `json:"creationTimestamp"`
			} `json:"metadata"`
			Status struct {
				Phase string `json:"phase"`
			} `json:"status"`
		} `json:"items"`
	}
	sel := url.QueryEscape(sandboxLabel + "=true")
	if _, err := k.do(ctx, "GET", "/api/v1/namespaces/"+k.ns()+"/pods?labelSelector="+sel, nil, &list, 16<<20); err != nil {
		slog.Warn("sandbox reaper: list pods", "err", err)
		return
	}
	for _, p := range list.Items {
		old := time.Since(p.Metadata.CreationTimestamp) > k.cfg.Timeout+10*time.Minute
		if old || ((p.Status.Phase == "Succeeded" || p.Status.Phase == "Failed") && time.Since(p.Metadata.CreationTimestamp) > 10*time.Minute) {
			_, _ = k.do(ctx, "DELETE", "/api/v1/namespaces/"+k.ns()+"/pods/"+url.PathEscape(p.Metadata.Name)+"?gracePeriodSeconds=0", nil, nil, 0)
		}
	}
}
