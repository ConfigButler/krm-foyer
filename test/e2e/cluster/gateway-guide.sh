#!/usr/bin/env bash
# Follows docs/gateway-api.md, with the document's own manifests and commands: a Gateway in the
# namespace platform, and in the namespace workspaces a krm-foyer and an application behind it.
# What is the fixture's is its host name, its issuer, the image and the application. The suite
# reaches the result on a NodePort (FOYER_GUIDE_ADDR in foyer-env; foyer_guide_test.go). Run
# after envoy-door.sh, which installs Envoy Gateway; safe to rerun.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
E2E_DIR="${E2E_DIR:-$repo/.e2e}"
[ -f "$E2E_DIR/foyer-env" ] || { echo "krm-foyer is not deployed; run task e2e-deploy first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/env"
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"
# shellcheck source=recipe.sh
. "$here/recipe.sh"
NGINX_IMAGE="$(sed -n 's/^NGINX_IMAGE="\(.*\)"$/\1/p' "$here/front-door.sh")"

"$here/cert-manager.sh"

stage="$E2E_DIR/gateway-guide"
mkdir -p "$stage"
cd "$stage"
# guide LANGUAGE HEADING: the first block in LANGUAGE under HEADING, for the fixture's host,
# issuer and chart.
guide() {
  recipe gateway-api.md "$1" "$2" | sed \
    -e "s|https://workspaces\.example\.com|$FOYER_URL|" -e "s|workspaces\.example\.com|foyer.localhost|" \
    -e "s|https://issuer\.example\.com|$DEX_ISSUER|" \
    -e "s|oci://ghcr\.io/configbutler/charts/krm-foyer --version \"\$RELEASE\"|$repo/charts/krm-foyer|" \
    -e "s|--values values\.yaml|--values values.yaml --values fixture.yaml|"
}
apply() { kubectl "$@" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }

echo "== docs/gateway-api.md: the platform team"
apply create namespace platform
# The public certificate, which the document leaves to the platform team.
apply -n platform create secret tls workspaces-example-com \
  --cert "$E2E_DIR/foyer/tls.crt" --key "$E2E_DIR/foyer/tls.key"
guide yaml "## The platform team: a listener for the host" > gateway.yaml
kubectl apply -f gateway.yaml >/dev/null
# On a NodePort of the suite's, as envoy-door.yaml has it for its own Gateway.
kubectl apply -f - >/dev/null <<EOF
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: EnvoyProxy
metadata: {name: public, namespace: platform}
spec:
  provider:
    type: Kubernetes
    kubernetes:
      envoyService:
        type: NodePort
        patch: {type: StrategicMerge, value: {spec: {ports: [{port: 443, nodePort: ${FOYER_GUIDE_ADDR##*:}}]}}}
EOF
kubectl -n platform patch gateway public --type merge \
  -p '{"spec":{"infrastructure":{"parametersRef":{"group":"gateway.envoyproxy.io","kind":"EnvoyProxy","name":"public"}}}}' >/dev/null

echo "== docs/gateway-api.md: the application team"
guide bash "## The application team" > namespace.sh
kubectl get namespace workspaces >/dev/null 2>&1 || bash -e namespace.sh >/dev/null
guide yaml "### Certificates" > certificates.yaml
guide bash "### Certificates" > certificates.sh
guide yaml "### krm-foyer" > values.yaml
guide bash "### krm-foyer" > install.sh
guide yaml "### Routes" > routes.yaml
guide bash "## Check it" > check.sh
# cert-manager's webhook takes a moment to answer after its pods are ready.
for try in $(seq 1 30); do
  kubectl apply -f certificates.yaml >/dev/null 2>certificates.err && break
  [ "$try" -lt 30 ] || { cat certificates.err >&2; exit 1; }
  sleep 1
done
# The document creates these, once; a rerun starts over.
kubectl -n workspaces delete --ignore-not-found \
  configmap/workspaces-ca secret/krm-foyer-oidc secret/krm-foyer-session-keys >/dev/null
bash -e certificates.sh >/dev/null

# cert-manager sometimes issues a new CA twice within a second (two CertificateRequests), and may
# have signed a certificate with the first one, which is gone. Nothing repairs that, and the
# gateway then answers 503. So have such a certificate made again.
ca="$(kubectl -n workspaces get secret workspaces-ca -o jsonpath='{.data.tls\.crt}')"
for name in krm-foyer-tls workspaces-frontend-tls; do
  signer() { kubectl -n workspaces get secret "$name" --ignore-not-found -o jsonpath='{.data.ca\.crt}'; }
  [ "$(signer)" != "$ca" ] || continue
  echo "$name is of a CA that is gone: made again"
  kubectl -n workspaces delete secret "$name" >/dev/null
  for _ in $(seq 1 60); do [ "$(signer)" != "$ca" ] || break; sleep 1; done
done

# The application, which the document leaves to its reader: envoy-door.sh's, here.
config_hash="$(sha256sum "$here/envoy-backend.yaml" | cut -c1-16)"
sed -e "s|NGINX_IMAGE|$NGINX_IMAGE|" -e "s|CONFIG_HASH|$config_hash|" -e "s|BACKEND|workspaces-frontend|" \
  -e "s|namespace: krm-foyer|namespace: workspaces|" "$here/envoy-backend.yaml" | kubectl apply -f - >/dev/null

# The fixture's issuer has a certificate from its own CA, and the image is the one imported
# into the cluster.
apply -n workspaces create configmap issuer-ca --from-file=ca.crt="$E2E_DIR/ca.crt"
cat > fixture.yaml <<EOF
oidc: {caConfigMap: {name: issuer-ca}}
image: {repository: "${FOYER_IMAGE%:*}", tag: "${FOYER_IMAGE#*:}", pullPolicy: Never}
EOF
# The client secret of the static client in dex.yaml.
if ! CLIENT_SECRET=krm-foyer-e2e-secret bash -e install.sh >/dev/null; then
  kubectl -n workspaces describe pods >&2
  kubectl -n workspaces logs deployment/krm-foyer --tail=50 >&2 || true
  exit 1
fi
kubectl -n workspaces rollout status deployment/workspaces-frontend --timeout=120s >/dev/null
# A rerun makes new session keys, which krm-foyer reads when it starts.
kubectl -n workspaces rollout restart deployment/krm-foyer >/dev/null
kubectl -n workspaces rollout status deployment/krm-foyer --timeout=120s >/dev/null
kubectl apply -f routes.yaml >/dev/null

echo "== docs/gateway-api.md: its check"
# Its curl reads where the origin is, and whom to trust, from a .curlrc.
printf 'cacert = "%s"\nconnect-to = "foyer.localhost:8443:%s"\n' "$E2E_DIR/ca.crt" "$FOYER_GUIDE_ADDR" > .curlrc
answered=""
for _ in $(seq 1 90); do
  if said="$(CURL_HOME="$stage" bash check.sh 2>&1)"; then answered=yes; break; fi
  sleep 1
done
echo "$said"
if [ -z "$answered" ]; then
  echo "docs/gateway-api.md does not lead to a krm-foyer that answers" >&2
  kubectl -n platform describe gateway/public >&2
  kubectl -n workspaces describe httproute,backendtlspolicy >&2
  exit 1
fi
echo "docs/gateway-api.md's krm-foyer at $FOYER_GUIDE_ADDR"
