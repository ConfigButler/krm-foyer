#!/usr/bin/env bash
# Has the fixture's API server, and its kcp, ask krm-foyer whether a token was ended
# (docs/token-webhook.md). For the specs labelled webhook alone: `task test-e2e-webhook` runs this
# after deploy-foyer.sh and kcp.sh, whose image, certificates and Valkey it uses. Safe to rerun.
# start-cluster.sh, deploy-foyer.sh and kcp.sh put everything back as it was.
#
# Writes, under E2E_DIR/webhook: the CA of the API servers' client certificates, and one of those.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
E2E_DIR="${E2E_DIR:-$repo/.e2e}"
[ -f "$E2E_DIR/kcp/env" ] || { echo "kcp is not in the fixture; run kcp.sh first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/env"
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"
stage="$E2E_DIR/webhook"
mkdir -p "$stage"
chmod 700 "$stage"

echo "== certificates"
# A CA for nothing but the API servers' client certificates: whoever has one of its certificates
# may ask about anybody. krm-foyer's own certificate is the fixture CA's, which also signed
# others, such as the applications'. Those must not open the webhook.
expiring() { [ ! -f "$1" ] || ! openssl x509 -checkend 86400 -noout -in "$1" >/dev/null 2>&1; }
if expiring "$stage/client-ca.crt" || expiring "$stage/api-server.crt"; then
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=krm-foyer e2e API servers" \
    -keyout "$stage/client-ca.key" -out "$stage/client-ca.crt" 2>/dev/null
  openssl req -newkey rsa:2048 -nodes -subj "/CN=api-server" -keyout "$stage/api-server.key" -out "$stage/api-server.csr" 2>/dev/null
  openssl x509 -req -in "$stage/api-server.csr" -CA "$stage/client-ca.crt" -CAkey "$stage/client-ca.key" -CAcreateserial \
    -days 30 -extfile <(printf 'extendedKeyUsage=clientAuth') -out "$stage/api-server.crt" 2>/dev/null
fi
if expiring "$stage/tls.crt" || ! openssl verify -CAfile "$E2E_DIR/ca.crt" "$stage/tls.crt" >/dev/null 2>&1; then
  openssl req -newkey rsa:2048 -nodes -subj "/CN=krm-foyer-webhook" -keyout "$stage/tls.key" -out "$stage/tls.csr" 2>/dev/null
  openssl x509 -req -in "$stage/tls.csr" -CA "$E2E_DIR/ca.crt" -CAkey "$E2E_DIR/ca.key" -CAcreateserial -days 30 \
    -extfile <(printf 'subjectAltName=DNS:krm-foyer-webhook.krm-foyer.svc,DNS:krm-foyer-kcp-webhook.krm-foyer.svc') \
    -out "$stage/tls.crt" 2>/dev/null
fi
apply() { kubectl "$@" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
apply -n krm-foyer create secret tls krm-foyer-webhook-tls --cert "$stage/tls.crt" --key "$stage/tls.key"
apply -n krm-foyer create configmap krm-foyer-webhook-client-ca --from-file=ca.crt="$stage/client-ca.crt"
# kubeconfig SERVICE ADDRESS: how an API server asks the krm-foyer behind SERVICE.
kubeconfig() {
  sed -e "s|ADDRESS|$2|" -e "s|krm-foyer-webhook.krm-foyer.svc|$1.krm-foyer.svc|" -e "s|CA_DATA|$(base64 -w0 < "$E2E_DIR/ca.crt")|" \
    -e "s|CERT_DATA|$(base64 -w0 < "$stage/api-server.crt")|" -e "s|KEY_DATA|$(base64 -w0 < "$stage/api-server.key")|" \
    "$here/webhook.kubeconfig"
}

echo "== krm-foyer with the webhook, in front of the API server and of kcp"
# As deploy-foyer.sh and kcp.sh installed them, and one values file more.
config_hash="$(cat "$stage/tls.crt" "$stage/client-ca.crt" | sha256sum | cut -c1-16)"
install() {
  local release="$1"
  shift
  local values=()
  for v in "$@"; do values+=(-f "$here/$v"); done
  helm upgrade --install "$release" "$repo/charts/krm-foyer" --namespace krm-foyer "${values[@]}" \
    --set-string image.repository="${FOYER_IMAGE%:*}" --set-string image.tag="${FOYER_IMAGE#*:}" \
    --set-string "podAnnotations.krm-foyer\.test/webhook-hash=$config_hash" >/dev/null
}
install krm-foyer foyer-values.yaml foyer-valkey-values.yaml foyer-webhook-values.yaml
install krm-foyer-kcp foyer-values.yaml foyer-kcp-values.yaml foyer-kcp-webhook-values.yaml
for release in krm-foyer krm-foyer-kcp; do
  if ! kubectl -n krm-foyer rollout status "deployment/$release" --timeout=120s >/dev/null; then
    kubectl -n krm-foyer logs "deployment/$release" --all-pods --tail=50 >&2 || true
    exit 1
  fi
done

# The specs ask it too, from outside the cluster.
kubectl apply -f - >/dev/null <<'YAML'
apiVersion: v1
kind: Service
metadata:
  name: krm-foyer-kcp-webhook-for-specs
  namespace: krm-foyer
spec:
  type: NodePort
  selector: {app.kubernetes.io/name: krm-foyer, app.kubernetes.io/instance: krm-foyer-kcp}
  ports: [{name: webhook, port: 443, targetPort: webhook, nodePort: 30459}]
YAML

echo "== kcp asks it"
# The whole name, with the dot at its end: then a name that is gone is one question to the DNS.
apply -n kcp create secret generic krm-foyer-webhook \
  --from-file=kubeconfig=<(kubeconfig krm-foyer-kcp-webhook krm-foyer-kcp-webhook.krm-foyer.svc.cluster.local.:8444)
kcp_webhook='{"order":["Webhook","RBAC"],"webhook":{"configSecretName":"krm-foyer-webhook","version":"v1","cacheUnauthorizedTTL":"5s"}}'
"$here/kcp-authorization.sh" "$kcp_webhook"

echo "== the API server asks it"
server() { docker exec -i "$SERVER_CONTAINER" "$@"; }
config=/etc/krm-foyer-e2e/authorization-config.yaml
server cat "$config" >/dev/null || { echo "a fixture from an older script; run task e2e-down" >&2; exit 1; }
kubeconfig krm-foyer-webhook 10.43.0.213 | server sh -c "umask 077; cat > /etc/krm-foyer-e2e/webhook.kubeconfig"
if ! server cat "$config" | cmp -s - "$here/webhook-authorization-config.yaml"; then
  reloads() { kubectl get --raw /metrics | grep '^apiserver_authorization_config_controller_automatic_reloads_total{' | grep "status=\"$1\"" || true; }
  before="$(reloads success)" failed="$(reloads failure)"
  # Moved into place, so the API server never reads half a file. It looks every minute.
  server sh -c "cat > $config.new && mv $config.new $config" < "$here/webhook-authorization-config.yaml"
  for _ in $(seq 1 100); do
    [ "$(reloads failure)" = "$failed" ] || { docker logs --tail=50 "$SERVER_CONTAINER" >&2; exit 1; }
    [ "$(reloads success)" = "$before" ] || break
    sleep 1
  done
  [ "$(reloads success)" != "$before" ] || { echo "the API server did not read its authorization configuration" >&2; exit 1; }
fi
echo "both ask krm-foyer about tokens"
