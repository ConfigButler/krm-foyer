#!/usr/bin/env bash
# Puts Envoy Gateway in front of the main krm-foyer, with the Gateway API recipe of
# docs/ingress.md and the one for /auth/check, both as the document has them: only the host
# name is changed. The suite reaches it
# on a NodePort, under krm-foyer's public name (FOYER_ENVOY_ADDR in foyer-env). Run after
# deploy-foyer.sh; safe to rerun.
#
# Envoy, because it is what many gateways are built on, and it treats a long response and an
# authorization check differently from Traefik and nginx.
set -euo pipefail

# https://github.com/envoyproxy/gateway/releases/tag/v1.10.1; the charts by digest, which is
# that version. The gateway chart's own Envoy image is pinned by digest inside it.
CHART="oci://docker.io/envoyproxy/gateway-helm@sha256:5f9c690878489c3560d841a73a9d1228ed6616bbb4e40844aee9a853e0fdee9a"
CRDS_CHART="oci://docker.io/envoyproxy/gateway-crds-helm@sha256:731e9ac1052f7b7fd59b3a580344f2b805301f7a1ba152dedef0fb10902fff99"
GATEWAY_IMAGE="docker.io/envoyproxy/gateway:v1.10.1@sha256:2a44052a88f02ae07e693543b19f88a8b800e6487433b9ec63d3eefff05cf9fd"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
[ -f "$E2E_DIR/foyer-env" ] || { echo "krm-foyer is not deployed; run task e2e-deploy first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"
# shellcheck source=recipe.sh
. "$here/recipe.sh"
NGINX_IMAGE="$(sed -n 's/^NGINX_IMAGE="\(.*\)"$/\1/p' "$here/front-door.sh")"

echo "== Envoy Gateway"
# Its own CRDs only: k3s brings Gateway API's, the standard channel, as an adopter's cluster
# has them. Applied, not installed, as the chart's documentation says: they do not fit in
# a Helm release.
helm template eg-crds "$CRDS_CHART" --set crds.gatewayAPI.enabled=false --set crds.envoyGateway.enabled=true \
  | kubectl apply --server-side --force-conflicts -f - >/dev/null
helm upgrade --install eg "$CHART" --namespace envoy-gateway-system --create-namespace \
  --skip-crds --set crds.enabled=false --set-string global.images.envoyGateway.image="$GATEWAY_IMAGE" \
  --wait --timeout 3m >/dev/null

echo "== the Gateway API recipe, on Envoy Gateway"
apply() { kubectl -n krm-foyer "$@" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
apply create secret tls workspaces-frontend-tls \
  --cert "$E2E_DIR/tls/workspaces-frontend.crt" --key "$E2E_DIR/tls/workspaces-frontend.key"
apply create configmap krm-foyer-ca --from-file=ca.crt="$E2E_DIR/ca.crt"
config_hash="$(cat "$here/envoy-door.yaml" "$E2E_DIR/tls/workspaces-frontend.crt" | sha256sum | cut -c1-16)"
sed -e "s|NGINX_IMAGE|$NGINX_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" "$here/envoy-door.yaml" \
  | kubectl apply -f - >/dev/null
# From the document. The host name is the one thing that is the fixture's.
stage="$E2E_DIR/envoy-door-recipe.yaml"
{
  recipe yaml "With Gateway API,"
  echo ---
  recipe yaml "Envoy Gateway, with a \`SecurityPolicy\`."
} | sed 's/workspaces\.example\.com/foyer.localhost/' > "$stage"
kubectl -n krm-foyer apply -f "$stage" >/dev/null

if ! kubectl -n krm-foyer rollout status deployment/workspaces --timeout=120s; then
  kubectl -n krm-foyer describe pods -l app=workspaces >&2
  exit 1
fi
for route in workspaces without-timeouts workspaces-pages workspaces-domain; do
  for condition in Accepted ResolvedRefs; do
    kubectl -n krm-foyer wait --for=jsonpath="{.status.parents[0].conditions[?(@.type==\"$condition\")].status}"=True \
      "httproute/$route" --timeout=60s >/dev/null
  done
done
# A policy that is not accepted would leave its route open, or closed for everyone.
for policy in workspaces-pages workspaces-domain; do
  kubectl -n krm-foyer wait --for=jsonpath='{.status.ancestors[0].conditions[?(@.type=="Accepted")].status}'=True \
    "securitypolicy/$policy" --timeout=60s >/dev/null
done

# A request that arrives is the proof that Envoy runs and has its routes. The Gateway's own
# Programmed is not waited for: it also wants an address, which a NodePort may never give it.
# The two checks have connections to krm-foyer of their own, which Envoy takes up to 15 seconds
# more to set up; until then it refuses what is behind them with a 403.
answers() {
  local path
  for path in /auth/session /admin/ /public/; do
    curl -s -m 5 -o /dev/null -w "$path=%{http_code} " --cacert "$E2E_DIR/ca.crt" \
      --connect-to "foyer.localhost:8443:$FOYER_ENVOY_ADDR" "$FOYER_URL$path" || true
  done
}
want="/auth/session=401 /admin/=302 /public/=401 "
got=""
for _ in $(seq 1 90); do
  got="$(answers)"
  [ "$got" = "$want" ] && break
  sleep 1
done
if [ "$got" != "$want" ]; then
  echo "Envoy does not reach krm-foyer, or its check: $got, want $want" >&2
  kubectl -n krm-foyer describe gateway/public >&2
  kubectl -n krm-foyer describe securitypolicies >&2
  kubectl -n envoy-gateway-system get pods,services >&2
  kubectl -n envoy-gateway-system logs deployment/envoy-gateway --tail=30 >&2
  exit 1
fi
echo "krm-foyer behind Envoy Gateway at $FOYER_ENVOY_ADDR"
