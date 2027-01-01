#!/usr/bin/env bash
# Puts the hello example in front of krm-foyer, so a person can use it from a browser: its
# resources and grants, a file server for its pages (hello-web.yaml), which serves the
# environments example's too once environments.sh has run, and the front door, a Gateway with
# two HTTPRoutes (gateway.yaml) on Envoy Gateway. Then port-forward.sh forwards that and Dex to
# this container's loopback, where a browser finds https://foyer.localhost:8443. Run after
# install-envoy-gateway.sh and deploy-foyer.sh; safe to rerun.
set -euo pipefail

# The same nginx as the test issuer in start-cluster.sh.
NGINX_IMAGE="nginx:1.31.11-alpine@sha256:25a0ee122bb000ec1286aa01f6dd34c8e01fb1a2c730e723398c513093cdc2c8"

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
hello="$repo/examples/hello"
E2E_DIR="${E2E_DIR:-$repo/.e2e}"
[ -f "$E2E_DIR/foyer-env" ] || { echo "krm-foyer is not deployed; run task e2e-deploy first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== the hello example's resources"
kubectl apply -f "$hello/manifests.yaml" >/dev/null
kubectl wait --for=condition=Established crd/notes.hello.krm-foyer.example --timeout=60s >/dev/null
# The rehearsal's users (start-cluster.sh) may read the notes, as bob may, so a person
# can sign in to the example as any of them.
rehearsal_users="$(sed -n 's/^REHEARSAL_USERS=//p' "$E2E_DIR/env")"
users=()
for i in $(seq -f '%03g' 1 "${rehearsal_users:-0}"); do users+=("--user=oidc:rehearsal-$i@example.com"); done
if [ "${#users[@]}" -gt 0 ]; then
  kubectl -n hello create rolebinding rehearsal-reads-notes --role=note-reader "${users[@]}" \
    --dry-run=client -o yaml | kubectl apply -f - >/dev/null
fi
# Created only when missing, so a rerun keeps what people wrote.
if ! kubectl create -f "$hello/notes.yaml" >/dev/null 2>"$E2E_DIR/notes.err" \
  && grep -v AlreadyExists "$E2E_DIR/notes.err" | grep -q .; then
  cat "$E2E_DIR/notes.err" >&2
  exit 1
fi

echo "== the example's pages"
# The nginx front door of earlier versions of this script; the Gateway replaced it.
kubectl -n fixture delete deployment,service front-door --ignore-not-found >/dev/null
kubectl -n fixture delete configmap front-door fixture-ca --ignore-not-found >/dev/null
apply() { kubectl -n fixture "$@" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
apply create configmap hello-web-config --from-file=nginx.conf="$here/hello-web-nginx.conf"
apply create configmap hello-web --from-file="$hello/web"
# The oldest krm-stream library a page may use, for the suite (/oldest-client/).
apply create configmap oldest-client --from-file="$here/oldest-client/krm-stream.js"
# The environments example's pages, when environments.sh made them.
environments="$(kubectl -n fixture get configmap environments-web --ignore-not-found -o jsonpath='{.data}')"
# Its certificate is from start-cluster.sh; the Gateway checks it against the fixture CA.
apply create secret tls hello-web-tls --cert "$E2E_DIR/tls/hello-web.crt" --key "$E2E_DIR/tls/hello-web.key"
apply create configmap hello-web-ca --from-file=ca.crt="$E2E_DIR/ca.crt"
config_hash="$(cat "$here/hello-web-nginx.conf" "$hello"/web/* "$here/oldest-client/krm-stream.js" "$E2E_DIR/tls/hello-web.crt" - <<<"$environments" | sha256sum | cut -c1-16)"
sed -e "s|NGINX_IMAGE|$NGINX_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" "$here/hello-web.yaml" \
  | kubectl apply -f - >/dev/null
if ! kubectl -n fixture rollout status deployment/hello-web --timeout=120s; then
  kubectl -n fixture describe pods -l app=hello-web >&2
  kubectl -n fixture logs deployment/hello-web --tail=50 >&2 || true
  exit 1
fi

echo "== front door: Gateway and routes"
# The same certificate as krm-foyer: the Gateway answers for the same public name.
apply create secret tls front-door-tls --cert "$E2E_DIR/foyer/tls.crt" --key "$E2E_DIR/foyer/tls.key"
kubectl apply -f "$here/gateway.yaml" >/dev/null
# The first time, Envoy's image is pulled before the Gateway is Programmed.
if ! kubectl -n fixture wait --for=condition=Programmed gateway/front-door --timeout=180s >/dev/null; then
  kubectl -n fixture describe gateway/front-door >&2
  kubectl -n envoy-gateway-system get pods,services >&2
  kubectl -n envoy-gateway-system logs deployment/envoy-gateway --tail=30 >&2
  exit 1
fi
# Accepted: the Gateway admitted the route. ResolvedRefs: its backends, and their
# BackendTLSPolicies' CAs, were found.
for route in fixture/hello krm-foyer/krm-foyer; do
  for condition in Accepted ResolvedRefs; do
    kubectl -n "${route%/*}" wait --for=jsonpath="{.status.parents[0].conditions[?(@.type==\"$condition\")].status}"=True \
      "httproute/${route#*/}" --timeout=60s >/dev/null
  done
done

echo "== port-forwards"
"$here/port-forward.sh"
# As a browser: the example's page, and /auth/ reaching krm-foyer (which answers 401 to a
# browser with no session).
front() { curl -sS --cacert "$E2E_DIR/ca.crt" --resolve "foyer.localhost:8443:127.0.0.1" "$@"; }
front -f https://foyer.localhost:8443/ | grep -q '<title>Hello, krm-foyer</title>'
if [ -n "$environments" ]; then
  front -f https://foyer.localhost:8443/environments/ | grep -q '<title>Environments</title>'
fi
code="$(front -o /dev/null -w '%{http_code}' https://foyer.localhost:8443/auth/session)"
[ "$code" = 401 ] || { echo "the front door does not reach krm-foyer (/auth/session: $code)" >&2; exit 1; }
echo "the hello example is at $FOYER_URL"
