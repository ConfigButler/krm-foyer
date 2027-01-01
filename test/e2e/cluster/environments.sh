#!/usr/bin/env bash
# The environments example's resources and its operator (examples/environments), in the
# namespace "environments", and its pages for the front door's file server. Run after
# start-cluster.sh and before front-door.sh, which serves the pages; safe to rerun.
#
# IMAGE is the operator's image, as `task environments-image` built it, imported under a tag
# derived from its ID, as deploy-foyer.sh does.
set -euo pipefail

: "${IMAGE:?set IMAGE to the environments operator image to deploy}"
here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
example="$repo/examples/environments"
E2E_DIR="${E2E_DIR:-$repo/.e2e}"
[ -f "$E2E_DIR/env" ] || { echo "no fixture; run task e2e-up first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/env" # CLUSTER_NAME, as start-cluster.sh used it
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== the environments example's resources and operator"
id="$(docker image inspect --format '{{.Id}}' "$IMAGE" | cut -d: -f2 | cut -c1-12)"
tag="environments-operator:e2e-$id"
docker tag "$IMAGE" "$tag"
k3d image import --cluster "$CLUSTER_NAME" "$tag" >/dev/null
kubectl apply -f "$example/manifests.yaml" >/dev/null
kubectl wait --for=condition=Established crd/environmentrequests.environments.krm-foyer.example --timeout=60s >/dev/null
sed "s|IMAGE|$tag|" "$example/operator/operator.yaml" | kubectl apply -f - >/dev/null
if ! kubectl -n environments rollout status deployment/environments-operator --timeout=120s; then
  kubectl -n environments describe pods -l app=environments-operator >&2
  kubectl -n environments logs deployment/environments-operator --tail=50 >&2 || true
  exit 1
fi

# At /environments/, with the style and the vendored library it shares with hello.
kubectl -n fixture create configmap environments-web --from-file="$example/web" \
  --from-file="$repo/examples/hello/web/style.css" --from-file="$repo/examples/hello/web/krm-stream.js" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
