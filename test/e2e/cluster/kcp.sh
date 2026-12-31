#!/usr/bin/env bash
# Puts kcp in the e2e fixture, with three customers' workspaces, and two krm-foyers in front
# of it. For the specs labelled kcp alone (docs/kcp.md): `task test-e2e-kcp` runs this after
# deploy-foyer.sh, whose image, certificates and session it uses. Safe to rerun.
#
# kcp is installed as gitops-reverser's e2e suite installs it, by kcp-operator, without the
# Flux it does it with: cert-manager, the operator, etcd, and then kcp/instance.yaml.
#
# Writes, under E2E_DIR/kcp:
#   <workspace>.kubeconfig  the administrator's access to each workspace, for the suite's setup
#   ca.crt                  the CA of the front-proxy's certificate
#   env                     where the suite reaches kcp and the two krm-foyers
set -euo pipefail

CERT_MANAGER_CHART="oci://quay.io/jetstack/charts/cert-manager"
# v1.21.3, https://github.com/cert-manager/cert-manager/releases/tag/v1.21.3
CERT_MANAGER_DIGEST="sha256:e482675aec32862d323a9218293ff7de81192337998615e4378c56498473f240"
# The chart's version. It installs operator v0.11.1, the pair gitops-reverser tests with.
KCP_OPERATOR_CHART_VERSION="0.8.1"
KCP_OPERATOR_CHART_SHA256="801bf463b502487d1f612b44b897e91fe84fe102da70cf47ece2b81aa5c5c867"
KCP_OPERATOR_TAG="v0.11.1@sha256:2b23c3e1bcb59d1adf22cb1d20d61e5f4c1cdf637826b9b5bd789b00b064da9b"
KCP_REPOSITORY="ghcr.io/kcp-dev/kcp"
KCP_TAG="v0.34.1@sha256:88541ff096e3252350ea1a663d092ae09460a4a6f47c0dd15d19345835e3d1fe"
ETCD_IMAGE="gcr.io/etcd-development/etcd:v3.6.17@sha256:f84fa13db51b1458a5a51d7eb3fa303c179dd28f5d337935418a5bae4a305e5f"

KCP_HOST="frontproxy-front-proxy.kcp.svc.cluster.local"
KCP_NODE_PORT=30450  # kcp/instance.yaml
SITE_NODE_PORT=30451 # foyer-kcp-site-values.yaml
FOYER_NODE_PORT=30452 # foyer-kcp-values.yaml

here="$(cd "$(dirname "$0")" && pwd)"
repo="$(cd "$here/../../.." && pwd)"
E2E_DIR="${E2E_DIR:-$repo/.e2e}"
[ -f "$E2E_DIR/foyer-env" ] || { echo "krm-foyer is not deployed; run task e2e-deploy first" >&2; exit 1; }
# shellcheck source=/dev/null
. "$E2E_DIR/env"
# shellcheck source=/dev/null
. "$E2E_DIR/foyer-env"
export KUBECONFIG="$E2E_DIR/kubeconfig"
stage="$E2E_DIR/kcp"
mkdir -p "$stage"
chmod 700 "$stage"
node_ip="${API_SERVER#https://}"
node_ip="${node_ip%:*}"

# fail WHAT NAMESPACE: what the pods of NAMESPACE say, and exit.
fail() {
  echo "$1" >&2
  kubectl -n "$2" get pods -o wide >&2 || true
  kubectl -n "$2" get events --sort-by=.lastTimestamp 2>/dev/null | tail -20 >&2 || true
  exit 1
}
rollout() { # NAMESPACE DEPLOYMENT, which its operator may still have to create
  if ! kubectl -n "$1" wait --for=create "deployment/$2" --timeout=120s >/dev/null \
    || ! kubectl -n "$1" rollout status "deployment/$2" --timeout=300s >/dev/null; then
    fail "$1/$2 did not become ready" "$1"
  fi
}

echo "== cert-manager"
# By digest alone, for the reason in install-traefik.sh.
helm upgrade --install cert-manager "$CERT_MANAGER_CHART@$CERT_MANAGER_DIGEST" \
  --namespace cert-manager --create-namespace --set crds.enabled=true \
  --wait --timeout 4m >/dev/null || fail "cert-manager did not become ready" cert-manager

echo "== kcp-operator $KCP_OPERATOR_CHART_VERSION"
chart="$stage/kcp-operator-$KCP_OPERATOR_CHART_VERSION.tgz"
if ! echo "$KCP_OPERATOR_CHART_SHA256  $chart" | sha256sum -c --status 2>/dev/null; then
  curl -fsSL --retry 3 -o "$chart" \
    "https://github.com/kcp-dev/helm-charts/releases/download/kcp-operator-$KCP_OPERATOR_CHART_VERSION/kcp-operator-$KCP_OPERATOR_CHART_VERSION.tgz"
  echo "$KCP_OPERATOR_CHART_SHA256  $chart" | sha256sum -c --quiet
fi
helm upgrade --install kcp-operator "$chart" \
  --namespace kcp-operator --create-namespace --set-string image.tag="$KCP_OPERATOR_TAG" \
  --wait --timeout 4m >/dev/null || fail "kcp-operator did not become ready" kcp-operator
for crd in rootshards frontproxies kubeconfigs; do
  kubectl wait --for=condition=Established "crd/$crd.operator.kcp.io" --timeout=60s >/dev/null
done

echo "== kcp ${KCP_TAG%@*}"
kubectl create namespace kcp --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl -n kcp create configmap kcp-audit-policy --from-file=policy.yaml="$here/kcp/audit-policy.yaml" \
  --dry-run=client -o yaml | kubectl apply -f - >/dev/null
sed "s|ETCD_IMAGE|$ETCD_IMAGE|" "$here/kcp/etcd.yaml" | kubectl apply -f - >/dev/null
rollout kcp etcd
sed -e "s|KCP_REPOSITORY|$KCP_REPOSITORY|" -e "s|KCP_TAG|$KCP_TAG|" "$here/kcp/instance.yaml" | kubectl apply -f - >/dev/null
rollout kcp root-kcp
rollout kcp frontproxy-front-proxy
kubectl -n kcp wait --for=create secret/kcp-admin-kubeconfig --timeout=120s >/dev/null \
  || fail "the operator made no administrator's kubeconfig" kcp

echo "== the workspaces"
kubectl -n kcp get secret kcp-admin-kubeconfig -o jsonpath='{.data.kubeconfig}' | base64 -d > "$stage/admin.kubeconfig"
kubectl --kubeconfig "$stage/admin.kubeconfig" config view --raw \
  -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$stage/ca.crt"
# access WORKSPACE CLUSTER: the administrator's kubeconfig for one, by the node's address, and
# with the certificate still checked for the name it is for.
access() {
  sed -E "s|^( *)server: .*|\1server: https://$node_ip:$KCP_NODE_PORT/clusters/$2\n\1tls-server-name: $KCP_HOST|" \
    "$stage/admin.kubeconfig" > "$stage/$1.kubeconfig"
}
access root root
chmod 600 "$stage"/*.kubeconfig
in_root() { kubectl --kubeconfig "$stage/root.kubeconfig" "$@"; }
# Ready pods are not yet a kcp that takes the administrator's credentials: gitops-reverser saw
# a first request refused a minute after both.
for _ in $(seq 1 60); do
  in_root get workspacetypes universal >/dev/null 2>&1 && break
  sleep 2
done
in_root get workspacetypes universal >/dev/null || fail "kcp does not accept its administrator" kcp

# kcp reads the bait's issuer, this cluster, without credentials (kcp/workspaces.yaml).
kubectl create clusterrolebinding krm-foyer-e2e-issuer-discovery --clusterrole=system:service-account-issuer-discovery \
  --group=system:unauthenticated --dry-run=client -o yaml | kubectl apply -f - >/dev/null
kubectl config view --raw -o jsonpath='{.clusters[0].cluster.certificate-authority-data}' | base64 -d > "$stage/cluster-ca.crt"
awk -v fixture="$E2E_DIR/ca.crt" -v cluster="$stage/cluster-ca.crt" '
  function put(file,   line) { while ((getline line < file) > 0) print "          " line; close(file) }
  $1 == "FIXTURE_CA_PEM" { put(fixture); next }
  $1 == "CLUSTER_CA_PEM" { put(cluster); next }
  { print }
' "$here/kcp/workspaces.yaml" > "$stage/workspaces.yaml"
in_root apply -f "$stage/workspaces.yaml" >/dev/null

env="KCP_SERVER=https://$KCP_HOST:6443
KCP_ADDR=$node_ip:$KCP_NODE_PORT
FOYER_KCP_SITE_ADDR=$node_ip:$SITE_NODE_PORT
FOYER_KCP_ADDR=$node_ip:$FOYER_NODE_PORT"
for w in acme globex initech; do
  in_root wait --for=jsonpath='{.status.phase}'=Ready "workspace/$w" --timeout=120s >/dev/null \
    || { in_root get workspace "$w" -o yaml >&2; exit 1; }
  # The name kcp made up for it, which a URL may have in place of root:<workspace>.
  id="$(in_root get workspace "$w" -o jsonpath='{.spec.cluster}')"
  access "$w" "$id"
  env="$env
KCP_WORKSPACE_$w=$id"
  # The bait's grant (kcp/workspaces.yaml).
  kubectl --kubeconfig "$stage/$w.kubeconfig" create clusterrolebinding krm-foyer-e2e-bait \
    --clusterrole=cluster-admin --user=bait:krm-foyer --dry-run=client -o yaml \
    | kubectl --kubeconfig "$stage/$w.kubeconfig" apply -f - >/dev/null
done
chmod 600 "$stage"/*.kubeconfig

echo "== krm-foyer in front of kcp"
kubectl -n krm-foyer create configmap krm-foyer-kcp-ca --from-file=ca.crt="$stage/ca.crt" --dry-run=client -o yaml \
  | kubectl apply -f - >/dev/null
config_hash="$(cat "$E2E_DIR/foyer/tls.crt" "$E2E_DIR/ca.crt" "$stage/ca.crt" | sha256sum | cut -c1-16)"
for release in krm-foyer-kcp-site krm-foyer-kcp; do
  if ! kubectl -n krm-foyer get secret "$release-session-keys" >/dev/null 2>&1; then
    kubectl -n krm-foyer create secret generic "$release-session-keys" \
      --from-literal=session-keys="$(head -c 32 /dev/urandom | base64)" >/dev/null
  fi
  helm upgrade --install "$release" "$repo/charts/krm-foyer" --namespace krm-foyer \
    -f "$here/foyer-values.yaml" -f "$here/${release#krm-}-values.yaml" \
    --set-string image.repository="${FOYER_IMAGE%:*}" --set-string image.tag="${FOYER_IMAGE#*:}" \
    --set-string "podAnnotations.krm-foyer\.test/config-hash=$config_hash" >/dev/null
  rollout krm-foyer "$release"
done
echo "$env" > "$stage/env"
echo "kcp ready: $KCP_HOST ($node_ip:$KCP_NODE_PORT)"
