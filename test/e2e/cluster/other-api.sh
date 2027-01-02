#!/usr/bin/env bash
# Runs the fixture's second API server (other-api.yaml), which gives the same tokens other
# usernames. deploy-foyer.sh runs this before api-path.sh, which puts both API servers
# behind one host; safe to rerun.
#
# Writes E2E_DIR/other-kubeconfig, admin access for the suite's own setup, and
# E2E_DIR/other-ca.crt, the CA of its certificate.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"
OTHER_NODE_PORT=30447
# The first API server's image, pinned there.
# shellcheck disable=SC2016 # sed reads the braces, not the shell
K3S_IMAGE="$(sed -n 's/^K3S_IMAGE="${K3S_IMAGE:-\(.*\)}"$/\1/p' "$here/start-cluster.sh")"
[ -n "$K3S_IMAGE" ] || { echo "no K3S_IMAGE in start-cluster.sh" >&2; exit 1; }
[ -f "$E2E_DIR/apiserver/authentication-config.yaml" ] || { echo "no fixture; run task e2e-up first" >&2; exit 1; }
node_ip="$(sed -n 's|^API_SERVER=https://\(.*\):6443$|\1|p' "$E2E_DIR/env")"
[ -n "$node_ip" ] || { echo "no API_SERVER in $E2E_DIR/env" >&2; exit 1; }

# The first one's rules, except for the name they give a browser session's token. This is
# what makes the two tell each other's answers apart, so it must not quietly stop working.
stage="$E2E_DIR/other-api"
mkdir -p "$stage"
sed "s/'krm-foyer': 'oidc:'/'krm-foyer': 'other:'/g" "$E2E_DIR/apiserver/authentication-config.yaml" > "$stage/authentication-config.yaml"
if ! grep -q "'krm-foyer': 'other:'" "$stage/authentication-config.yaml" || grep -q "'krm-foyer': 'oidc:'" "$stage/authentication-config.yaml"; then
  echo "authentication-config.yaml no longer maps krm-foyer's tokens to oidc:; other-api.sh must follow" >&2
  exit 1
fi
cp "$here/audit-policy.yaml" "$stage/"

kubectl -n fixture create configmap other-api --from-file="$stage" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
config_hash="$(cat "$stage"/* | sha256sum | cut -c1-16)"
sed -e "s|K3S_IMAGE|$K3S_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" -e "s|NODE_IP|$node_ip|" "$here/other-api.yaml" \
  | kubectl apply -f - >/dev/null
if ! kubectl -n fixture rollout status deployment/other-api --timeout=150s; then
  kubectl -n fixture describe pods -l app=other-api >&2
  kubectl -n fixture logs deployment/other-api --tail=50 >&2 || true
  exit 1
fi

# Read every time: a new pod has a new CA and a new administrator.
kubectl -n fixture exec deployment/other-api -- cat /etc/rancher/k3s/k3s.yaml \
  | sed "s|server: .*|server: https://$node_ip:$OTHER_NODE_PORT|" > "$E2E_DIR/other-kubeconfig"
chmod 600 "$E2E_DIR/other-kubeconfig"
kubectl --kubeconfig "$E2E_DIR/other-kubeconfig" config view --raw \
  -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$E2E_DIR/other-ca.crt"
# The pod is ready before kube-proxy knows its address, and until then the node refuses the
# connection to the NodePort.
for _ in $(seq 1 30); do
  kubectl --kubeconfig "$E2E_DIR/other-kubeconfig" get --raw /readyz >/dev/null 2>&1 && exit 0
  sleep 1
done
kubectl --kubeconfig "$E2E_DIR/other-kubeconfig" get --raw /readyz >/dev/null
