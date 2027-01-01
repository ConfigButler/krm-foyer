#!/usr/bin/env bash
# Installs Envoy Gateway into the e2e fixture, and its GatewayClass, envoy: the Gateway API
# implementation behind the front door (gateway.yaml), and of envoy-door.sh and
# gateway-guide.sh. Run after start-cluster.sh; safe to rerun.
set -euo pipefail

# https://github.com/envoyproxy/gateway/releases/tag/v1.10.1; the charts by digest, which is
# that version. The gateway chart's own Envoy image is pinned by digest inside it.
CHART="oci://docker.io/envoyproxy/gateway-helm@sha256:5f9c690878489c3560d841a73a9d1228ed6616bbb4e40844aee9a853e0fdee9a"
CRDS_CHART="oci://docker.io/envoyproxy/gateway-crds-helm@sha256:731e9ac1052f7b7fd59b3a580344f2b805301f7a1ba152dedef0fb10902fff99"
GATEWAY_IMAGE="docker.io/envoyproxy/gateway:v1.10.1@sha256:2a44052a88f02ae07e693543b19f88a8b800e6487433b9ec63d3eefff05cf9fd"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== Envoy Gateway"
# Its own CRDs only: k3s brings Gateway API's, the standard channel, as an adopter's cluster
# has them. Applied, not installed, as the chart's documentation says: they do not fit in
# a Helm release.
helm template eg-crds "$CRDS_CHART" --set crds.gatewayAPI.enabled=false --set crds.envoyGateway.enabled=true \
  | kubectl apply --server-side --force-conflicts -f - >/dev/null
helm upgrade --install eg "$CHART" --namespace envoy-gateway-system --create-namespace \
  --skip-crds --set crds.enabled=false --set-string global.images.envoyGateway.image="$GATEWAY_IMAGE" \
  --wait --timeout 3m >/dev/null
kubectl apply -f - >/dev/null <<EOF
apiVersion: gateway.networking.k8s.io/v1
kind: GatewayClass
metadata:
  name: envoy
spec:
  controllerName: gateway.envoyproxy.io/gatewayclass-controller
EOF
kubectl wait --for=condition=Accepted gatewayclass/envoy --timeout=60s >/dev/null
echo "Envoy Gateway ready: GatewayClass envoy"
