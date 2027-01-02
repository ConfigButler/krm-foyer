#!/usr/bin/env bash
# Gives the fixture's kcp the authorization AUTHORIZATION, the JSON of the RootShard's
# spec.authorization, or null for none, and waits until kcp runs with it. Without a change it
# does nothing.
set -euo pipefail
: "${1:?give the authorization}"
E2E_DIR="${E2E_DIR:-$(cd "$(dirname "$0")/../../.." && pwd)/.e2e}"
export KUBECONFIG="$E2E_DIR/kubeconfig"
set_to() { kubectl -n kcp patch rootshard root --type=merge -p "{\"spec\":{\"authorization\":$1}}"; }
generation() { kubectl -n kcp get deployment root-kcp -o jsonpath='{.metadata.generation}'; }
before="$(generation)"
case "$(set_to "$1")" in *"(no change)") exit 0 ;; esac
# The operator takes a moment to change the deployment.
for _ in $(seq 1 60); do
  [ "$(generation)" != "$before" ] && break
  sleep 1
done
[ "$(generation)" != "$before" ] || { echo "the operator left kcp's authorization as it was" >&2; exit 1; }
kubectl -n kcp rollout status deployment/root-kcp --timeout=300s >/dev/null
# Ready pods are not yet a kcp that takes the administrator's credentials (kcp.sh).
for _ in $(seq 1 90); do
  kubectl --kubeconfig "$E2E_DIR/kcp/acme.kubeconfig" get namespaces >/dev/null 2>&1 \
    && kubectl --kubeconfig "$E2E_DIR/kcp/initech.kubeconfig" get namespaces >/dev/null 2>&1 && exit 0
  sleep 1
done
echo "kcp does not answer its administrator" >&2
exit 1
