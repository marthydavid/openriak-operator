#!/usr/bin/env bash
# Kills nodes of a three-node RiakCluster under write load, twice, and checks that every write that
# was acknowledged can be read through every node afterwards. One node dies by SIGKILL of the Erlang
# VM (as in an out-of-memory kill), another by a forced pod deletion (as after a node failure).
#
#   hack/e2e-crash.sh <riak image>
#
# A killed Riak leaves Bitcask lock files. Images that trusted them came back Ready but without the
# newest data, and refused writes to the partitions concerned (see the entrypoint).
#
# Runs against the current kubeconfig context, in a namespace of its own that it deletes when all is
# well (KEEP=1 keeps it). STORAGE_CLASS and FSGROUP as in e2e-resize.sh.
set -euo pipefail
IMAGE="${1:?usage: $0 <riak image>}"
NS="${NS:-riak-crash}" CLUSTER=crash LOAD="${LOAD:-90}"
STORAGE_CLASS="${STORAGE_CLASS:-standard}" FSGROUP="${FSGROUP-}" AFFINITY="${AFFINITY:-Required}"

k() { kubectl -n "$NS" "$@"; }
status() { k get riakcluster "$CLUSTER" -o jsonpath="$1" 2>/dev/null || true; }
fail() {
  echo "FAIL: $*" >&2
  k get riakcluster "$CLUSTER" -o yaml >&2 || true
  k get pods -o wide >&2 || true
  exit 1
}
wait_ready() {
  local deadline=$((SECONDS + 600))
  until [[ "$(status '{.status.phase}/{.status.readyNodes}')" == Ready/3 &&
    "$(k get pods -l "cluster=$CLUSTER" -o jsonpath='{.items[*].status.containerStatuses[0].ready}')" == "true true true" ]]; do
    ((SECONDS < deadline)) || fail "the cluster did not become Ready"
    sleep 5
  done
}
admin() { # pod, riak-admin arguments...
  local pod="$1"
  shift
  # shellcheck disable=SC2016  # expanded in the pod
  k exec "$pod" -c riak -- sh -c \
    'VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args | tail -1); export VMARGS_PATH; exec riak-admin "$@"' x "$@"
}
# Until the fallback copies are handed back, a node may rightly answer "not found".
wait_handoffs() {
  local deadline=$((SECONDS + 900)) out
  until out="$(admin "$CLUSTER-2" transfers 2>&1)" && ! grep -q 'waiting to handoff' <<<"$out"; do
    ((SECONDS < deadline)) || fail "handoffs did not finish: $(grep waiting <<<"$out")"
    sleep 10
  done
}

kubectl create namespace "$NS" >/dev/null
k apply -f - <<YAML
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: $CLUSTER
spec:
  size: 3
  image: $IMAGE
  podAntiAffinity: $AFFINITY
  podSecurityContext: ${FSGROUP:+{fsGroup: $FSGROUP\}}
  storageClassName: $STORAGE_CLASS
  storageSize: 1Gi
  resources:
    requests: {cpu: 300m, memory: 768Mi}
    limits: {cpu: "2", memory: 2Gi}
YAML
wait_ready
k run client --image="$IMAGE" --image-pull-policy=IfNotPresent --command -- sleep infinity >/dev/null
k wait pod/client --for=condition=Ready --timeout=180s >/dev/null

client() { k exec -i client -- bash -s "$@"; }
load() { # round, seconds: one new key per write; /tmp/acked.<round> lists the acknowledged ones
  client "$1" "$2" "http://$CLUSTER.$NS.svc:8098" <<'SH'
end=$((SECONDS + $2)) n=0; : > "/tmp/acked.$1"
while ((SECONDS < end)); do
  n=$((n + 1))
  curl -sf -m 5 -X PUT -H 'Content-Type: text/plain' --data "v$n" "$3/buckets/r$1/keys/k$n?w=2" && echo "$n" >> "/tmp/acked.$1"
done
echo "round $1: $(wc -l < "/tmp/acked.$1") of $n writes acknowledged"
SH
}
missing() { # round, node: number of acknowledged writes without a copy anywhere, or not found by a quorum
  client "$1" "http://$CLUSTER-$2.$CLUSTER-headless.$NS.svc:8098" <<'SH'
bad=0
for q in 'r=quorum' 'r=1&notfound_ok=false'; do
  while read -r n; do printf 'url = "%s/buckets/r%s/keys/k%s?%s"\noutput = /dev/null\n' "$2" "$1" "$n" "$q"; done < "/tmp/acked.$1" > /tmp/cfg
  bad=$((bad + $(curl -s -m 20 -K /tmp/cfg -w '%{http_code}\n' | grep -vc '^200$')))
done
echo "$bad"
SH
}

for round in 1 2; do
  echo "== round $round"
  load "$round" "$LOAD" &
  loader=$!
  sleep $((LOAD / 5))
  echo "SIGKILL of Riak on $CLUSTER-0"
  k exec "$CLUSTER-0" -c riak -- pkill -9 beam.smp || true
  sleep $((LOAD / 2))
  echo "forced deletion of pod $CLUSTER-1"
  k delete pod "$CLUSTER-1" --grace-period=0 --force >/dev/null 2>&1
  wait "$loader"
  wait_ready
  wait_handoffs
  for node in 0 1 2; do
    locked="$(k logs "$CLUSTER-$node" -c riak | grep -c '{error,locked}' || true)"
    [[ "$locked" == 0 ]] || fail "$CLUSTER-$node refused $locked writes because of stale locks"
    for r in $(seq 1 "$round"); do
      lost="$(missing "$r" "$node")"
      [[ "$lost" == 0 ]] || fail "$lost reads of acknowledged writes of round $r failed through $CLUSTER-$node"
    done
  done
  echo "ok: every acknowledged write is readable through every node, no partition is locked"
done
cleared="$(k logs "$CLUSTER-0" -c riak | grep 'Bitcask lock files' || true)"
[[ -n "$cleared" ]] || fail "$CLUSTER-0 found no lock files to remove: this test tests nothing"
echo "$CLUSTER-0: $cleared"
echo "CRASH OK $IMAGE"
[[ "${KEEP:-}" == 1 ]] || kubectl delete namespace "$NS" --wait=false >/dev/null
