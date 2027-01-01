#!/usr/bin/env bash
# Puts nginx in front of krm-foyer, for the suite, with docs/auth-check.md's nginx recipe as the
# document has it. The suite reaches it on a NodePort, under krm-foyer's public name
# (FOYER_NGINX_ADDR and FOYER_CLUSTERS_NGINX_ADDR in foyer-env). Run after front-door.sh, whose
# certificate it serves; safe to rerun.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
[ -f "$E2E_DIR/foyer-env" ] || { echo "krm-foyer is not deployed; run task e2e-deploy first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"
# shellcheck source=recipe.sh
. "$here/recipe.sh"
NGINX_IMAGE="$(sed -n 's/^NGINX_IMAGE="\(.*\)"$/\1/p' "$here/front-door.sh")"

echo "== the nginx recipe, in front of krm-foyer on a NodePort"
# docs/auth-check.md's nginx recipe as the document has it: its nginx block, and its njs
# script, copied out of the document, so a spec of the recipe is a spec of the text.
stage="$E2E_DIR/nginx-door"
mkdir -p "$stage"
for_clusters() { sed 's/krm-foyer\.krm-foyer\.svc/krm-foyer-clusters.krm-foyer.svc/'; }
recipe auth-check.md nginx "nginx, krm-foyer's own prefixes." > "$stage/prefixes.conf"
recipe auth-check.md nginx "nginx, \`auth_request\`." > "$stage/recipe.conf"
recipe auth-check.md js "nginx, \`auth_request\`." > "$stage/foyer.js"
for_clusters < "$stage/prefixes.conf" > "$stage/prefixes-clusters.conf"
recipe auth-check.md nginx "nginx, several clusters." | for_clusters > "$stage/recipe-clusters.conf"
kubectl -n fixture create configmap nginx-door \
  --from-file=nginx.conf="$here/nginx-door.conf" \
  --from-file=prefixes.conf="$stage/prefixes.conf" --from-file=prefixes-clusters.conf="$stage/prefixes-clusters.conf" \
  --from-file=recipe.conf="$stage/recipe.conf" --from-file=recipe-clusters.conf="$stage/recipe-clusters.conf" \
  --from-file=foyer.js="$stage/foyer.js" \
  --from-file=ca.crt="$E2E_DIR/ca.crt" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
config_hash="$(cat "$here"/nginx-door* "$stage"/* "$E2E_DIR/ca.crt" "$E2E_DIR/foyer/tls.crt" | sha256sum | cut -c1-16)"
sed -e "s|NGINX_IMAGE|$NGINX_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" "$here/nginx-door.yaml" \
  | kubectl apply -f - >/dev/null
if ! kubectl -n fixture rollout status deployment/nginx-door --timeout=120s; then
  kubectl -n fixture describe pods -l app=nginx-door >&2
  kubectl -n fixture logs deployment/nginx-door --tail=50 >&2 || true
  exit 1
fi
echo "krm-foyer behind nginx at $FOYER_NGINX_ADDR"
