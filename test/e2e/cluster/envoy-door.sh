#!/usr/bin/env bash
# Puts Envoy Gateway in front of the main krm-foyer, with the Gateway API recipe of
# docs/ingress.md and the one for /auth/check of docs/auth-check.md, both as the documents
# have them: only the host name is changed. The suite reaches it on a NodePort, under
# krm-foyer's public name (FOYER_ENVOY_ADDR in foyer-env). Run after deploy-foyer.sh; safe to
# rerun.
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
apply create configmap krm-foyer-ca --from-file=ca.crt="$E2E_DIR/ca.crt"
# The second API server's (other-api.sh), which signed nothing of krm-foyer's.
apply create configmap another-ca --from-file=ca.crt="$E2E_DIR/other-ca.crt"
# The one backend of earlier versions of this script, in place of the two below.
kubectl -n krm-foyer delete deployment,configmap workspaces --ignore-not-found >/dev/null
for backend in workspaces-api workspaces-frontend; do
  apply create secret tls "$backend-tls" --cert "$E2E_DIR/tls/$backend.crt" --key "$E2E_DIR/tls/$backend.key"
  config_hash="$(cat "$here/envoy-backend.yaml" "$E2E_DIR/tls/$backend.crt" | sha256sum | cut -c1-16)"
  sed -e "s|NGINX_IMAGE|$NGINX_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" -e "s|BACKEND|$backend|" \
    "$here/envoy-backend.yaml" | kubectl apply -f - >/dev/null
done
kubectl apply -f "$here/envoy-door.yaml" >/dev/null
# From the documents. The host name is the one thing that is the fixture's.
stage="$E2E_DIR/envoy-door-recipe.yaml"
{
  recipe ingress.md yaml "With Gateway API,"
  echo ---
  recipe auth-check.md yaml "Envoy Gateway, with a \`SecurityPolicy\`."
} | sed 's/workspaces\.example\.com/foyer.localhost/' > "$stage"
kubectl -n krm-foyer apply -f "$stage" >/dev/null

for backend in workspaces-api workspaces-frontend; do
  if ! kubectl -n krm-foyer rollout status "deployment/$backend" --timeout=120s; then
    kubectl -n krm-foyer describe pods -l "app=$backend" >&2
    exit 1
  fi
done
for route in workspaces workspaces-pages workspaces-domain without-timeouts with-cookie backend-tls; do
  for condition in Accepted ResolvedRefs; do
    kubectl -n krm-foyer wait --for=jsonpath="{.status.parents[0].conditions[?(@.type==\"$condition\")].status}"=True \
      "httproute/$route" --timeout=60s >/dev/null
  done
done
for policy in workspaces-api workspaces-frontend krm-foyer-verified krm-foyer-wrong-name krm-foyer-wrong-ca; do
  for condition in Accepted ResolvedRefs; do
    kubectl -n krm-foyer wait --for=jsonpath="{.status.ancestors[0].conditions[?(@.type==\"$condition\")].status}"=True \
      "backendtlspolicy/$policy" --timeout=60s >/dev/null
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
#
# The check is the document's own, for the fixture's origin. Its curl reads where that is, and
# whom to trust, from a .curlrc, so the text needs no change for it.
check="$E2E_DIR/envoy-door-check"
mkdir -p "$check"
printf 'cacert = "%s"\nconnect-to = "foyer.localhost:8443:%s"\n' "$E2E_DIR/ca.crt" "$FOYER_ENVOY_ADDR" > "$check/.curlrc"
recipe auth-check.md bash "Ask each route once without signing in, before anyone relies on it, and after every change:" \
  | sed "s|https://workspaces\.example\.com|$FOYER_URL|" > "$check/check.sh"
# Two of the specs' own, for what it does not ask: the domain backend, which its network policy
# admits Envoy to, and krm-foyer under another name.
cat >> "$check/check.sh" <<'EOF'
[ "$(curl -sS -m 10 -o /dev/null -w '%{http_code}' "$origin/api/")" = 200 ]
[ "$(curl -sS -m 10 -o /dev/null -w '%{http_code}' -H 'X-Fixture-Route: verified' "$origin/k8s/api")" = 401 ]
EOF
answered=""
for _ in $(seq 1 90); do
  if said="$(CURL_HOME="$check" bash -e "$check/check.sh" 2>&1)"; then answered=yes; break; fi
  sleep 1
done
echo "$said"
if [ -z "$answered" ]; then
  echo "Envoy does not reach krm-foyer, or its check" >&2
  kubectl -n krm-foyer describe gateway/public >&2
  kubectl -n krm-foyer describe securitypolicies >&2
  kubectl -n envoy-gateway-system get pods,services >&2
  kubectl -n envoy-gateway-system logs deployment/envoy-gateway --tail=30 >&2
  exit 1
fi
echo "krm-foyer behind Envoy Gateway at $FOYER_ENVOY_ADDR"
