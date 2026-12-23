#!/usr/bin/env bash
# Installs Traefik into the e2e fixture as its Gateway API implementation: the official
# chart, with traefik-values.yaml. Run after start-cluster.sh; safe to rerun (helm
# upgrade --install).
#
# k3s ships a Traefik of its own; start-cluster.sh disables it, so the k3s installation
# stays minimal and everything on top of it is installed here, by script, at pinned
# versions.
set -euo pipefail

CHART="oci://ghcr.io/traefik/helm/traefik"
# https://github.com/traefik/traefik-helm-chart/releases/tag/v43.3.1; pinned by digest too.
CHART_VERSION="43.3.1"
CHART_DIGEST="sha256:efd10ce6ddca62bc94c947769229f10b880071e0130592e75d5ce087b5b2c37e"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"

# k3s installs the Gateway API CRDs (v1.7.1, standard channel, in the pinned image) with a
# job of its own, some seconds after the cluster is up. The chart needs them and does not
# bring them.
echo "== Gateway API CRDs, from k3s"
for kind in gatewayclasses gateways httproutes backendtlspolicies; do
  kubectl wait --for=create "crd/$kind.gateway.networking.k8s.io" --timeout=120s >/dev/null
  kubectl wait --for=condition=Established "crd/$kind.gateway.networking.k8s.io" --timeout=60s >/dev/null
done

echo "== traefik $CHART_VERSION"
# By digest alone, which is the version above: Helm 4.3.3 refuses "tag@digest", because it
# compares the manifest's digest with the archive's (https://github.com/helm/helm/issues/33052).
helm upgrade --install traefik "$CHART@$CHART_DIGEST" \
  --namespace traefik-system --create-namespace \
  --values "$here/traefik-values.yaml" \
  --wait --timeout 3m >/dev/null
kubectl wait --for=condition=Accepted gatewayclass/traefik --timeout=60s >/dev/null
echo "traefik ready: GatewayClass traefik"
