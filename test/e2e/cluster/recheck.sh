#!/usr/bin/env bash
# Has the fixture's main krm-foyer, and the one in front of every kcp workspace, take calls to
# check what is open now (docs/live-access.md), on two pods each. For the specs labelled recheck
# alone: `task test-e2e-recheck` runs this after deploy-foyer.sh and kcp.sh, whose image,
# certificates and Valkey it uses. Safe to rerun. Those two put everything back as it was.
#
# Writes, under E2E_DIR/recheck: the CA of the callers' client certificates and one of those, and
# a certificate of another CA.
set -euo pipefail

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
E2E_DIR="${E2E_DIR:-$repo/.e2e}"
[ -f "$E2E_DIR/kcp/env" ] || { echo "kcp is not in the fixture; run kcp.sh first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"
stage="$E2E_DIR/recheck"
mkdir -p "$stage"
chmod 700 "$stage"

echo "== certificates"
# client NAME: a CA of its own, and a client certificate of it.
client() {
  if [ -f "$stage/$1.crt" ] && openssl x509 -checkend 86400 -noout -in "$stage/$1.crt" >/dev/null 2>&1; then
    return
  fi
  openssl req -x509 -newkey rsa:2048 -nodes -days 30 -subj "/CN=krm-foyer e2e $1 CA" \
    -keyout "$stage/$1-ca.key" -out "$stage/$1-ca.crt" 2>/dev/null
  openssl req -newkey rsa:2048 -nodes -subj "/CN=$1" -keyout "$stage/$1.key" -out "$stage/$1.csr" 2>/dev/null
  openssl x509 -req -in "$stage/$1.csr" -CA "$stage/$1-ca.crt" -CAkey "$stage/$1-ca.key" -CAcreateserial \
    -days 30 -extfile <(printf 'extendedKeyUsage=clientAuth') -out "$stage/$1.crt" 2>/dev/null
}
client operator
client stranger
if ! openssl x509 -checkend 86400 -noout -in "$stage/tls.crt" >/dev/null 2>&1 \
  || ! openssl verify -CAfile "$E2E_DIR/ca.crt" "$stage/tls.crt" >/dev/null 2>&1; then
  openssl req -newkey rsa:2048 -nodes -subj "/CN=krm-foyer-recheck" -keyout "$stage/tls.key" -out "$stage/tls.csr" 2>/dev/null
  # For a client too: a certificate of the CA that krm-foyer serves with must not open it.
  openssl x509 -req -in "$stage/tls.csr" -CA "$E2E_DIR/ca.crt" -CAkey "$E2E_DIR/ca.key" -CAcreateserial -days 30 \
    -extfile <(printf 'subjectAltName=DNS:krm-foyer-recheck.krm-foyer.svc,DNS:krm-foyer-kcp-recheck.krm-foyer.svc\nextendedKeyUsage=serverAuth,clientAuth') \
    -out "$stage/tls.crt" 2>/dev/null
fi
apply() { kubectl -n krm-foyer "$@" --dry-run=client -o yaml | kubectl apply -f - >/dev/null; }
apply create secret tls krm-foyer-recheck-tls --cert "$stage/tls.crt" --key "$stage/tls.key"
apply create configmap krm-foyer-recheck-client-ca --from-file=ca.crt="$stage/operator-ca.crt"

"$here/install-valkey.sh" valkey-recheck-values.yaml

echo "== krm-foyer that takes calls, in front of the API server and of kcp"
# As deploy-foyer.sh and kcp.sh installed them, and one values file more.
config_hash="$(cat "$stage/tls.crt" "$stage/operator-ca.crt" | sha256sum | cut -c1-16)"
install() {
  local release="$1"
  shift
  local values=()
  for v in "$@"; do values+=(-f "$here/$v"); done
  helm upgrade --install "$release" "$repo/charts/krm-foyer" --namespace krm-foyer "${values[@]}" \
    --set-string image.repository="${FOYER_IMAGE%:*}" --set-string image.tag="${FOYER_IMAGE#*:}" \
    --set-string "podAnnotations.krm-foyer\.test/recheck-hash=$config_hash" >/dev/null
}
install krm-foyer foyer-values.yaml foyer-valkey-values.yaml foyer-recheck-values.yaml
install krm-foyer-kcp foyer-values.yaml foyer-kcp-values.yaml foyer-kcp-recheck-values.yaml
for release in krm-foyer krm-foyer-kcp; do
  if ! kubectl -n krm-foyer rollout status "deployment/$release" --timeout=120s >/dev/null; then
    kubectl -n krm-foyer logs "deployment/$release" --all-pods --tail=50 >&2 || true
    exit 1
  fi
done
echo "both take calls to check what is open"
