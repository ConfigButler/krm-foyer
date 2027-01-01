#!/usr/bin/env bash
# Installs cert-manager into the e2e fixture, for what issues certificates with it: kcp
# (kcp.sh) and docs/gateway-api.md (gateway-guide.sh). Safe to rerun.
set -euo pipefail

CHART="oci://quay.io/jetstack/charts/cert-manager"
# v1.21.3, https://github.com/cert-manager/cert-manager/releases/tag/v1.21.3
DIGEST="sha256:e482675aec32862d323a9218293ff7de81192337998615e4378c56498473f240"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== cert-manager"
# By digest alone, for the reason in install-traefik.sh.
if ! helm upgrade --install cert-manager "$CHART@$DIGEST" \
  --namespace cert-manager --create-namespace --set crds.enabled=true \
  --wait --timeout 4m >/dev/null; then
  echo "cert-manager did not become ready" >&2
  kubectl -n cert-manager get pods -o wide >&2 || true
  kubectl -n cert-manager get events --sort-by=.lastTimestamp 2>/dev/null | tail -20 >&2 || true
  exit 1
fi
