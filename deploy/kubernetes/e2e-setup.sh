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
nodes:
  - role: control-plane
    extraMounts:
      - hostPath: ${WS_ROOT}
        containerPath: /ws
EOF
kind create cluster --name "$CLUSTER" --config "$OUT/kind.yaml" --wait 180s >&2
docker pull -q alpine:3.20 >&2 && kind load docker-image alpine:3.20 --name "$CLUSTER" >&2

# Static RWX volume backed by the shared host directory.
kubectl apply -f - >&2 <<EOF
apiVersion: v1
kind: PersistentVolume
metadata: {name: harness-workspaces}
spec:
  capacity: {storage: 1Gi}
  accessModes: [ReadWriteMany]
  storageClassName: ""
  hostPath: {path: /ws, type: Directory}
  claimRef: {namespace: harness-sandbox, name: harness-workspaces}
EOF
kubectl create namespace harness >&2
kubectl -n harness create serviceaccount harness-server >&2
sed 's|^  # storageClassName:.*|  storageClassName: ""|' "$(dirname "$0")/sandbox.yaml" | kubectl apply -f - >&2

kubectl config view --raw --minify -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$OUT/ca.crt"
echo "export HARNESS_TEST_KUBE_API=$(kubectl config view --minify -o jsonpath='{.clusters[0].cluster.server}')"
echo "export HARNESS_TEST_KUBE_CA=$OUT/ca.crt"
echo "export HARNESS_TEST_KUBE_TOKEN=$(kubectl -n harness create token harness-server --duration=1h)"
echo "export HARNESS_TEST_KUBE_WORKSPACE_ROOT=$WS_ROOT"
