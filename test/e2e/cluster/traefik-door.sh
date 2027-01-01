#!/usr/bin/env bash
# Puts Traefik in front of krm-foyer and the examples' file server, for the suite: the front
# door's routes once more (traefik-gateway.yaml), and the Traefik recipe of docs/auth-check.md
# (traefik-routes.yaml). The suite reaches it on a NodePort, under krm-foyer's public name
# (FOYER_TRAEFIK_ADDR in foyer-env). Run after install-traefik.sh and front-door.sh, which
# makes the backends, their BackendTLSPolicies and the certificate; safe to rerun.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
[ -f "$E2E_DIR/foyer-env" ] || { echo "krm-foyer is not deployed; run task e2e-deploy first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== Traefik: Gateway and routes"
kubectl apply -f "$here/traefik-gateway.yaml" >/dev/null
kubectl -n fixture wait --for=condition=Programmed gateway/traefik --timeout=60s >/dev/null
for route in fixture/hello-traefik krm-foyer/krm-foyer-traefik; do
  for condition in Accepted ResolvedRefs; do
    kubectl -n "${route%/*}" wait --for=jsonpath="{.status.parents[0].conditions[?(@.type==\"$condition\")].status}"=True \
      "httproute/${route#*/}" --timeout=60s >/dev/null
  done
done

echo "== Traefik: routes behind /auth/check"
# ForwardAuth verifies krm-foyer by the fixture CA. Both keys, as Traefik reads either.
kubectl -n fixture create secret generic foyer-check-ca \
  --from-file=ca.crt="$E2E_DIR/ca.crt" --from-file=tls.ca="$E2E_DIR/ca.crt" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl apply -f "$here/traefik-routes.yaml" >/dev/null

traefik() { curl -sS --cacert "$E2E_DIR/ca.crt" --connect-to "foyer.localhost:8443:$FOYER_TRAEFIK_ADDR" "$@"; }
# Traefik's routes ask krm-foyer first: a signed-out fetch is its 401, a page load its
# redirect to the login. Anything else is a route or a ForwardAuth that does not work.
# Traefik takes a moment to load new routes, and until then the Gateway's catch-all
# answers, so this waits up to 30 seconds for each.
expect_code() {
  local path="$1" want="$2" what="$3" code=""
  for _ in $(seq 1 30); do
    code="$(traefik -o /dev/null -w '%{http_code}' "https://foyer.localhost:8443$path" || true)"
    [ "$code" = "$want" ] && return 0
    sleep 1
  done
  echo "$path is not $what (signed out: $code, want $want)" >&2
  exit 1
}
expect_code /public/whoami 401 "behind /auth/check"
expect_code /members/ 302 "behind the login gate"
expect_code /teams/e2e/whoami 401 "behind /auth/check for the cluster e2e"
expect_code /teams/other/whoami 401 "behind /auth/check for the cluster other"
expect_code / 200 "the example's page"
expect_code /auth/session 401 "krm-foyer"
echo "krm-foyer behind Traefik at $FOYER_TRAEFIK_ADDR"
