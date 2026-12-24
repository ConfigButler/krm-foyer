#!/usr/bin/env bash
# Puts the fixture's API servers behind one host, each at a path, for krm-foyer-path
# (foyer-path-values.yaml) and krm-foyer-clusters (foyer-clusters-values.yaml): nginx, with
# api-path-nginx.conf. deploy-foyer.sh runs this after other-api.sh; safe to rerun.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"
# The front door's nginx, pinned there.
NGINX_IMAGE="$(sed -n 's/^NGINX_IMAGE="\(.*\)"$/\1/p' "$here/front-door.sh")"
[ -n "$NGINX_IMAGE" ] || { echo "no NGINX_IMAGE in front-door.sh" >&2; exit 1; }
[ -f "$E2E_DIR/tls/api-path.crt" ] || { echo "no certificate for api-path; run task e2e-up first" >&2; exit 1; }

apply() { kubectl -n fixture "$@" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
apply create configmap api-path --from-file=nginx.conf="$here/api-path-nginx.conf"
apply create configmap other-api-ca --from-file=ca.crt="$E2E_DIR/other-ca.crt"
# From start-cluster.sh, signed by the fixture CA.
apply create secret tls api-path-tls --cert "$E2E_DIR/tls/api-path.crt" --key "$E2E_DIR/tls/api-path.key"
config_hash="$(cat "$here/api-path-nginx.conf" "$E2E_DIR/tls/api-path.crt" "$E2E_DIR/other-ca.crt" | sha256sum | cut -c1-16)"
sed -e "s|NGINX_IMAGE|$NGINX_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" "$here/api-path.yaml" \
  | kubectl apply -f - >/dev/null
if ! kubectl -n fixture rollout status deployment/api-path --timeout=120s; then
  kubectl -n fixture describe pods -l app=api-path >&2
  kubectl -n fixture logs deployment/api-path --tail=50 >&2 || true
  exit 1
fi
