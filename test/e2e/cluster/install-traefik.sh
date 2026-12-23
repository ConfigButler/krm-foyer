#!/usr/bin/env bash
# Installs Traefik into the e2e fixture as its Gateway API implementation: the official
# chart, with traefik-values.yaml, and the Gateway API CRDs it implements. Run after
# start-cluster.sh; safe to rerun (helm upgrade --install).
#
# k3s ships a Traefik of its own; start-cluster.sh disables it, so the k3s installation
# stays minimal and everything on top of it is installed here, by script, at pinned
# versions.
set -euo pipefail

CHART="oci://ghcr.io/traefik/helm/traefik"
# https://github.com/traefik/traefik-helm-chart/releases/tag/v43.3.1; pinned by digest too.
CHART_VERSION="43.3.1"
CHART_DIGEST="sha256:efd10ce6ddca62bc94c947769229f10b880071e0130592e75d5ce087b5b2c37e"
# The chart does not bring the Gateway API CRDs. Traefik 3.8 implements Gateway API v1.7;
# standard channel, checked against the digest GitHub shows for the release asset.
GATEWAY_API_VERSION="v1.7.1"
GATEWAY_API_SHA256="cf9ea2a1d53aec68bacc6cc47985cdd8143b6fb217ef6e6944693555acb67f54"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== Gateway API CRDs $GATEWAY_API_VERSION"
crds="$(mktemp)"
trap 'rm -f "$crds"' EXIT
curl -fsSL --retry 3 -o "$crds" \
  "https://github.com/kubernetes-sigs/gateway-api/releases/download/$GATEWAY_API_VERSION/standard-install.yaml"
echo "$GATEWAY_API_SHA256  $crds" | sha256sum -c - >/dev/null
# Server-side: the HTTPRoute CRD is too large for the annotation a client-side apply adds.
kubectl apply --server-side -f "$crds" >/dev/null
# The kinds the fixture uses, by name: the file also holds an admission policy, which has no
# such condition to wait for.
for kind in gatewayclasses gateways httproutes backendtlspolicies; do
  kubectl wait --for=condition=Established "crd/$kind.gateway.networking.k8s.io" --timeout=60s >/dev/null
done

echo "== traefik $CHART_VERSION"
helm upgrade --install traefik "$CHART:$CHART_VERSION@$CHART_DIGEST" \
  --namespace traefik-system --create-namespace \
  --values "$here/traefik-values.yaml" \
  --wait --timeout 3m >/dev/null
kubectl wait --for=condition=Accepted gatewayclass/traefik --timeout=60s >/dev/null
echo "traefik ready: GatewayClass traefik"
