#!/usr/bin/env bash
# Checks the isolation of a running three-node RiakCluster from a pod in another namespace:
#   - with the operator's NetworkPolicy only the client ports answer, and peers still reach
#     each other's epmd and handoff ports,
#   - without it the node-to-node ports do answer (so the test can tell the difference),
#   - spec.networkPolicy.clientsFrom closes the client ports to others,
#   - all nodes share one random Erlang cookie that is not the image's default.
#
#   hack/e2e-isolation.sh <namespace> <cluster> <riak image>
#
# Needs a network plugin that enforces NetworkPolicies (kind's does since v0.24).
set -euo pipefail
NS="${1:?usage: $0 <namespace> <cluster> <riak image>}" CLUSTER="${2:?cluster}" IMAGE="${3:?riak image}"
OUT=riak-outsider
EPMD=4369 HANDOFF=8099 PB=8087 HTTP=8098

cleanup() { kubectl delete namespace "$OUT" --wait=false --ignore-not-found >/dev/null; }
trap cleanup EXIT
kubectl create namespace "$OUT" >/dev/null
kubectl -n "$OUT" run outsider --image="$IMAGE" --image-pull-policy=IfNotPresent --command -- sleep 3600 >/dev/null
kubectl -n "$OUT" wait pod/outsider --for=condition=Ready --timeout=120s >/dev/null
IP="$(kubectl -n "$NS" get pod "$CLUSTER-0" -o jsonpath='{.status.podIP}')"

outsider() { kubectl -n "$OUT" exec outsider -- timeout 3 bash -c "</dev/tcp/$IP/$1" 2>/dev/null; }
peer() { kubectl -n "$NS" exec "$CLUSTER-1" -c riak -- timeout 3 bash -c "</dev/tcp/$IP/$1" 2>/dev/null; }
expect() { # open|closed, who, port: the policy takes a moment to reach the nodes
  local state
  for _ in $(seq 1 20); do
    if "$2" "$3"; then state=open; else state=closed; fi
    if [[ "$state" == "$1" ]]; then echo "ok: port $3 is $1 to the $2"; return 0; fi
    sleep 3
  done
  echo "FAIL: port $3 is $state to the $2, expected $1" >&2
  return 1
}
configure() { kubectl -n "$NS" patch riakcluster "$CLUSTER" --type merge -p "{\"spec\":{\"networkPolicy\":$1}}" >/dev/null; }

echo "== default policy"
for p in $EPMD $HANDOFF; do expect closed outsider "$p"; expect open peer "$p"; done
for p in $PB $HTTP; do expect open outsider "$p"; done

echo "== policy off"
configure '{"enabled":false}'
for p in $EPMD $HANDOFF; do expect open outsider "$p"; done

echo "== only labelled clients"
configure '{"enabled":true,"clientsFrom":[{"namespaceSelector":{},"podSelector":{"matchLabels":{"riak-client":"yes"}}}]}'
for p in $EPMD $HANDOFF $PB $HTTP; do expect closed outsider "$p"; done
kubectl -n "$OUT" label pod outsider riak-client=yes >/dev/null
for p in $PB $HTTP; do expect open outsider "$p"; done
expect closed outsider $HANDOFF
configure null

echo "== Erlang cookie"
cookies="$(for n in 0 1 2; do kubectl -n "$NS" exec "$CLUSTER-$n" -c riak -- sed -n 's/^distributed_cookie = //p' /etc/riak/riak.conf; done | sort -u)"
if [[ "$(wc -l <<<"$cookies")" != 1 || "$cookies" == riak || ${#cookies} -lt 32 ]]; then
  echo "FAIL: the nodes do not share one random Erlang cookie" >&2
  exit 1
fi
echo "ok: one random cookie on all nodes"
echo "ISOLATION OK"
