#!/usr/bin/env bash
# Installs Valkey into the e2e fixture, for the sessions of its main krm-foyer
# (docs/session-store.md): the official chart with valkey-values.yaml, in a namespace of its
# own. deploy-foyer.sh runs this, and recheck.sh with the name of a values file to put on top.
# Safe to rerun: what Valkey holds stays.
set -euo pipefail

# The chart gitops-reverser's e2e suite installs. The image is pinned in valkey-values.yaml.
VALKEY_CHART_VERSION="1.1.1"
VALKEY_CHART_SHA256="89b798eca9e9aac3a7cd5e168bd4c79131210fbcffb10a8548f8ac46665bf106"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
[ -f "$E2E_DIR/env" ] || { echo "no fixture; run task e2e-up first" >&2; exit 1; }
export KUBECONFIG="$E2E_DIR/kubeconfig"
stage="$E2E_DIR/valkey"
mkdir -p "$stage"

echo "== Valkey, by its chart $VALKEY_CHART_VERSION"
chart="$stage/valkey-$VALKEY_CHART_VERSION.tgz"
if ! echo "$VALKEY_CHART_SHA256  $chart" | sha256sum -c --status 2>/dev/null; then
  curl -fsSL --retry 3 -o "$chart" \
    "https://github.com/valkey-io/valkey-helm/releases/download/valkey-$VALKEY_CHART_VERSION/valkey-$VALKEY_CHART_VERSION.tgz"
  echo "$VALKEY_CHART_SHA256  $chart" | sha256sum -c --quiet
fi
kubectl create namespace valkey --dry-run=client -o yaml | kubectl apply -f - >/dev/null
# The passwords come before Valkey, which never runs without them. Made once: a redeploy
# changes nobody's. Written to files, as an argument is for every process to read.
if ! kubectl -n valkey get secret valkey-users >/dev/null 2>&1; then
  (
    umask 077
    for user in default krm-foyer admin; do openssl rand -hex 24 | tr -d '\n' > "$stage/$user.password"; done
  )
  kubectl -n valkey create secret generic valkey-users --from-file=default="$stage/default.password" \
    --from-file=krm-foyer="$stage/krm-foyer.password" --from-file=admin="$stage/admin.password" >/dev/null
  rm "$stage"/*.password
fi
# krm-foyer's password, where its pods can mount it.
kubectl -n valkey get secret valkey-users -o jsonpath='{.data.krm-foyer}' | base64 -d \
  | kubectl -n krm-foyer create secret generic krm-foyer-valkey --from-file=password=/dev/stdin --dry-run=client -o yaml \
  | kubectl apply -f - >/dev/null
kubectl -n valkey create secret generic valkey-tls --from-file=server.crt="$E2E_DIR/tls/valkey.crt" \
  --from-file=server.key="$E2E_DIR/tls/valkey.key" --from-file=ca.crt="$E2E_DIR/ca.crt" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
files=("$here/valkey-values.yaml") values=()
for v in "$@"; do files+=("$here/$v"); done
for v in "${files[@]}"; do values+=(-f "$v"); done
# A new certificate restarts it, and so does a user who may do something else.
if ! helm upgrade --install valkey "$chart" --namespace valkey "${values[@]}" \
  --set-string "podAnnotations.krm-foyer\.test/config-hash=$(cat "$E2E_DIR/tls/valkey.crt" "$E2E_DIR/ca.crt" "${files[@]}" | sha256sum | cut -c1-16)" \
  --wait --timeout 3m >/dev/null; then
  kubectl -n valkey get pods,events >&2 || true
  kubectl -n valkey logs deployment/valkey --all-containers --tail=50 >&2 || true
  exit 1
fi
