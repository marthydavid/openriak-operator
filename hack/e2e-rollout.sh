#!/usr/bin/env bash
# Rolling restarts of a three-node cluster with data, when things do not go to plan:
#   - the operator is upgraded from a released chart in the middle of one: every node restarts once,
#   - a change is undone in the middle of one, and spec.rollout.paused is set: only the node that had
#     the change restarts again, and none while paused,
#   - a mistake takes a node down: it comes back by itself once the mistake is corrected.
# All along at most one node may be away, and no object may be lost.
#
#   hack/e2e-rollout.sh <released chart version> <riak image>
#
# Installs the operator from GHCR and upgrades it to $IMG (which must be on the nodes). Set INSTALL and
# UPGRADE to other commands where the operator is installed differently (INSTALL="" skips it). Needs
# three nodes. STORAGE_CLASS and FSGROUP as in e2e-resize.sh.
set -euo pipefail
FROM="${1:?usage: $0 <released chart version> <riak image>}" IMAGE="${2:?usage: $0 <released chart version> <riak image>}"
NS="${NS:-riak-rollout}" CLUSTER=rollout KEYS="${KEYS:-300}"
STORAGE_CLASS="${STORAGE_CLASS:-standard}" FSGROUP="${FSGROUP-}"
INSTALL="${INSTALL-helm install openriak-operator oci://ghcr.io/marthydavid/charts/openriak-operator --version $FROM --namespace openriak-system --create-namespace --wait --timeout 5m}"
UPGRADE="${UPGRADE:-helm upgrade openriak-operator charts/openriak-operator --namespace openriak-system --set image.tag=${IMG##*:} --set image.pullPolicy=Never --wait --timeout 3m}"
WATCH="$(mktemp)"

k() { kubectl -n "$NS" "$@"; }
status() { k get riakcluster "$CLUSTER" -o jsonpath="$1" 2>/dev/null || true; }
change() { k patch riakcluster "$CLUSTER" --type merge -p "$1" >/dev/null; }
uid() { k get pod "$CLUSTER-$1" -o jsonpath='{.metadata.uid}' 2>/dev/null || true; }
fail() {
  echo "FAIL: $*" >&2
  k get riakcluster "$CLUSTER" -o yaml >&2 || true
  k get pods -o wide >&2 || true
  kubectl -n openriak-system logs deploy/openriak-operator --tail=60 >&2 || true
  exit 1
}
eventually() { # description, timeout in seconds, command...
  local what="$1" deadline=$((SECONDS + $2)) start=$SECONDS
  shift 2
  until "$@"; do
    ((SECONDS < deadline)) || fail "timed out waiting until $what"
    sleep 2
  done
  echo "ok: $what ($((SECONDS - start)) s)"
}

pod_ready() { [[ "$(k get pod "$CLUSTER-$1" -o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null)" == True ]]; }
replaced() { local now; now="$(uid "$1")" && [[ -n "$now" && "$now" != "$2" ]]; }
back() { replaced "$1" "$2" && pod_ready "$1"; }
# Every pod is on the latest revision and Ready, and the operator has nothing left to do.
settled() {
  local generation observed revision
  read -r generation observed revision < <(k get statefulset "$CLUSTER" \
    -o jsonpath='{.metadata.generation} {.status.observedGeneration} {.status.updateRevision}{"\n"}' 2>/dev/null) || return 1
  [[ "$generation" == "$observed" ]] &&
    [[ "$(k get pods -l "cluster=$CLUSTER" -o jsonpath='{range .items[*]}{.metadata.labels.controller-revision-hash}{"\n"}{end}' | sort | uniq -c | tr -s ' ')" == " 3 $revision" ]] &&
    [[ "$(status '{.status.phase}/{.status.readyNodes}')" == Ready/3 ]] &&
    [[ -z "$(status '{.status.conditions[?(@.type=="UpdateInProgress")].status}')" ]]
}
# Restarts of node $1 since line $2 of the record: how many different pods there were, less one.
restarts() { tail -n "+$2" "$WATCH" | awk -v p="$CLUSTER-$1" '$2 == p && !($3 in seen) {seen[$3]; n++} END {print n - 1}'; }
expect_restarts() { # description, first line of the record, restarts of nodes 0, 1 and 2
  local got
  got="$(restarts 0 "$2") $(restarts 1 "$2") $(restarts 2 "$2")"
  [[ "$got" == "$3" ]] || fail "$1: nodes 0, 1 and 2 restarted $got times instead of $3"
  echo "ok: $1: nodes 0, 1 and 2 restarted $3 times"
}
here() { echo $(($(wc -l <"$WATCH") + 1)); }
record() { # one line per pod and second: round, name, uid, Ready
  local n=0
  while :; do
    n=$((n + 1))
    k get pods -l "cluster=$CLUSTER" --no-headers \
      -o custom-columns='N:.metadata.name,U:.metadata.uid,R:.status.conditions[?(@.type=="Ready")].status' 2>/dev/null |
      sed "s/^/$n /" >>"$WATCH" || true
    sleep 1
  done
}
objects() { # put|get, node
  k exec -i "$CLUSTER-$2" -c riak -- bash -s "$1" "$KEYS" <<'SH'
bad=0
for i in $(seq 1 "$2"); do
  url="http://127.0.0.1:8098/buckets/rollout/keys/k$i"
  if [[ $1 == put ]]; then
    curl -sf -m 10 -X PUT -H 'Content-Type: text/plain' --data "v$i" "$url?w=3" || bad=$((bad + 1))
  else
    [[ "$(curl -sf -m 10 "$url")" == "v$i" ]] || bad=$((bad + 1))
  fi
done
echo "$bad"
SH
}

if [[ -n "$INSTALL" ]]; then
  $INSTALL >/dev/null
  echo "operator $FROM installed"
fi
kubectl create namespace "$NS" >/dev/null
k apply -f - <<YAML
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: $CLUSTER
spec:
  size: 3
  image: $IMAGE
  podSecurityContext: ${FSGROUP:+{fsGroup: $FSGROUP\}}
  storageClassName: $STORAGE_CLASS
  storageSize: 1Gi
  riakConfig:
    transfer_limit: "4"
  resources:
    requests: {cpu: 300m, memory: 768Mi}
    limits: {cpu: "2", memory: 2Gi}
YAML
eventually "the cluster runs on operator $FROM" 600 settled
[[ "$(objects put 0)" == 0 ]] || fail "writing $KEYS objects"
record &
trap 'kill %1 2>/dev/null || true' EXIT
eventually "the record has started" 30 test -s "$WATCH"

echo "== the operator is upgraded in the middle of a rolling restart"
mark="$(here)" old="$(uid 2)"
change '{"spec":{"riakConfig":{"transfer_limit":"5"}}}'
eventually "node 2 has the change" 600 back 2 "$old"
$UPGRADE >/dev/null
echo "operator upgraded"
eventually "the change is rolled out" 1500 settled
expect_restarts "upgrade in the middle" "$mark" "1 1 1"
[[ "$(k get statefulset "$CLUSTER" -o jsonpath='{.spec.updateStrategy}')" == '{"type":"OnDelete"}' ]] || fail "the update strategy is not OnDelete"

echo "== a change is undone in the middle, and the rollout is paused"
mark="$(here)" old="$(uid 2)"
change '{"spec":{"riakConfig":{"transfer_limit":"6"}}}'
eventually "node 2 is restarted" 600 replaced 2 "$old"
change '{"spec":{"rollout":{"paused":true}}}'
eventually "node 2 is back" 600 pod_ready 2
change '{"spec":{"riakConfig":{"transfer_limit":"5"}}}'
sleep 60
expect_restarts "paused" "$mark" "0 0 1"
change '{"spec":{"rollout":{"paused":false}}}'
eventually "the change is undone" 900 settled
expect_restarts "undone in the middle" "$mark" "0 0 2"

echo "== a mistake takes a node down"
mark="$(here)"
change "{\"spec\":{\"image\":\"${IMAGE%%@*}-does-not-exist\"}}"
broken() { [[ "$(k get pod "$CLUSTER-2" -o jsonpath='{.status.containerStatuses[?(@.name=="riak")].state.waiting.reason}' 2>/dev/null)" == *Image* ]]; }
eventually "node 2 cannot start" 900 broken
sleep 60
change "{\"spec\":{\"image\":\"$IMAGE\"}}"
eventually "the cluster is back without any help" 1200 settled
expect_restarts "mistake corrected" "$mark" "0 0 2"

# Nodes that were missing or not Ready in the same round of the record.
away="$(awk '$4 == "True" {up[$1]++} {seen[$1]} END {for (r in seen) if (3 - up[r] > most) most = 3 - up[r]; print most + 0}' "$WATCH")"
((away <= 1)) || fail "$away nodes were away at the same time"
echo "ok: never more than one node away"
for n in 0 1 2; do
  bad="$(objects get "$n")"
  [[ "$bad" == 0 ]] || fail "$bad of $KEYS objects missing or wrong on node $n"
done
echo "ok: all $KEYS objects are on every node"
echo "ROLLOUT OK $IMAGE"
[[ "${KEEP:-}" == 1 ]] || kubectl delete namespace "$NS" --wait=false >/dev/null
