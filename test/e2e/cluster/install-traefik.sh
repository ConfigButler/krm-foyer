#!/usr/bin/env bash
# Installs Traefik into the e2e fixture, for the specs of its recipes (traefik-door.sh) and
# for Room Pass (room-pass.sh): the official chart, with traefik-values.yaml. Run after start-cluster.sh; safe to rerun (helm
# upgrade --install).
#
# k3s ships a Traefik of its own; start-cluster.sh disables it, so the k3s installation
# stays minimal and everything on top of it is installed here, by script, at pinned
# versions.
set -euo pipefail

CHART="oci://ghcr.io/traefik/helm/traefik"
# https://github.com/traefik/traefik-helm-chart/releases/tag/v43.4.0; pinned by digest too.
CHART_VERSION="43.4.0"
CHART_DIGEST="sha256:c3c9be48ef522fe06d82ae4c00556c8702be4a7149c6be2e0530f884358bbba0"

here="$(cd "$(dirname "$0")" && pwd)"
E2E_DIR="${E2E_DIR:-$(cd "$here/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"

echo "== traefik $CHART_VERSION"
# By digest alone, which is the version above: Helm 4.3.3 refuses "tag@digest", because it
# compares the manifest's digest with the archive's (https://github.com/helm/helm/issues/33052).
helm upgrade --install traefik "$CHART@$CHART_DIGEST" \
  --namespace traefik-system --create-namespace \
  --values "$here/traefik-values.yaml" \
  --wait --timeout 3m >/dev/null
kubectl wait --for=condition=Accepted gatewayclass/traefik --timeout=60s >/dev/null
echo "traefik ready: GatewayClass traefik"
