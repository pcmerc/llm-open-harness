#!/usr/bin/env bash
# Creates a kind cluster prepared for TestKubernetesE2E and prints the
# environment variables the test needs. Used by CI; also runnable locally.
#
#   eval "$(deploy/kubernetes/e2e-setup.sh)"
#   go test -run TestKubernetesE2E ./internal/sandbox/
set -euo pipefail

WS_ROOT="${WS_ROOT:-$(mktemp -d)}"
CLUSTER="${CLUSTER:-olh-e2e}"
OUT="$(mktemp -d)"
chmod 755 "$WS_ROOT"

cat > "$OUT/kind.yaml" <<EOF
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
networking:
  # Calico instead of kindnet, which ignores NetworkPolicy.
  disableDefaultCNI: true
  podSubnet: 192.168.0.0/16
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: ${WS_ROOT}
        containerPath: /ws
EOF
kind create cluster --name "$CLUSTER" --config "$OUT/kind.yaml" >&2

# Calico enforces NetworkPolicy and drops a new pod's traffic until its
# policy is in place. Controllers that add a pod after it starts (such as
# kube-network-policies) leave each sandbox pod a short window online.
# Pinned to the v3.33.1 tag's commit; its images come from quay.io.
kubectl apply -f https://raw.githubusercontent.com/projectcalico/calico/d95e175f6be5a0e8ed29645ac8faedf08bd800e7/manifests/calico.yaml >&2
kubectl -n kube-system rollout status ds/calico-node --timeout=300s >&2
kubectl wait --for=condition=Ready nodes --all --timeout=300s >&2
# A pulled multi-platform image can't be loaded into kind (ctr imports every
# platform the index names); a local build is single-platform.
printf 'FROM public.ecr.aws/docker/library/alpine:3.25\n' | docker build -q -t alpine:3.25 - >&2
kind load docker-image alpine:3.25 --name "$CLUSTER" >&2

# Static RWX volume backed by the shared host directory.
kubectl apply -f - >&2 <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: harness-workspaces}
spec:
  capacity: {storage: 100Gi}   # matches the claim in sandbox.yaml; hostPath does not enforce it
  accessModes: [ReadWriteMany]
  storageClassName: ""
  hostPath: {path: /ws, type: Directory}
  claimRef: {namespace: harness-sandbox, name: harness-workspaces}
EOF
kubectl create namespace harness >&2
kubectl -n harness create serviceaccount harness-server >&2
sed 's|^  # storageClassName:.*|  storageClassName: ""|' "$(dirname "$0")/sandbox.yaml" | kubectl apply -f - >&2

# The sandbox's network isolation is the CNI enforcing default-deny-all.
# Wait until it does and fail if it never does, so the e2e test can't pass or fail on timing.
probe() {
  kubectl -n harness-sandbox delete pod netprobe --ignore-not-found --wait >&2
  kubectl apply -f - >&2 <<'PROBE'
apiVersion: v1
kind: Pod
metadata: {name: netprobe, namespace: harness-sandbox}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext: {runAsNonRoot: true, runAsUser: 1001, seccompProfile: {type: RuntimeDefault}}
  containers:
    - name: probe
      image: alpine:3.25
      command: [sh, -c, "wget -q -T 3 -O- http://1.1.1.1 >/dev/null 2>&1 && echo OPEN || echo BLOCKED"]
      securityContext: {allowPrivilegeEscalation: false, readOnlyRootFilesystem: true, capabilities: {drop: [ALL]}}
PROBE
  kubectl -n harness-sandbox wait pod/netprobe --for=jsonpath='{.status.phase}'=Succeeded --timeout=60s >&2 &&
    kubectl -n harness-sandbox logs netprobe
}
blocked=""
for _ in $(seq 1 12); do
  r="$(probe || true)"
  echo "network probe: ${r:-no result}" >&2
  if [ "$r" = BLOCKED ]; then blocked=1; break; fi
  sleep 5
done
kubectl -n harness-sandbox delete pod netprobe --ignore-not-found >&2
if [ -z "$blocked" ]; then
  echo "the cluster's CNI does not enforce the default-deny NetworkPolicy" >&2
  kubectl -n kube-system logs ds/calico-node -c calico-node --tail=100 >&2 || true
  docker exec "$CLUSTER-control-plane" sh -c 'grep -E "nfnetlink_queue|nf_tables" /proc/modules; nft list tables' >&2 || true
  exit 1
fi

kubectl config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$OUT/ca.crt"
echo "export HARNESS_TEST_KUBE_API=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
echo "export HARNESS_TEST_KUBE_CA=$OUT/ca.crt"
echo "export HARNESS_TEST_KUBE_TOKEN=$(kubectl -n harness create token harness-server --duration=1h)"
echo "export HARNESS_TEST_KUBE_WORKSPACE_ROOT=$WS_ROOT"
