#!/usr/bin/env bash
# Changes the size of a running three-node RiakCluster and checks how it got there:
#   1. more memory and CPU reach the running containers: no pod replaced, no container restarted,
#      and the new limit is in force inside the container,
#   2. a change Kubernetes cannot make in place (another QoS class) still arrives, by restarting,
#   3. a larger spec.storageSize expands the volumes of the running nodes.
#
#   hack/e2e-resize.sh <riak image>
#
# STORAGE_CLASS must allow volume expansion. FSGROUP is the group of the image's riak user; set it
# to "" on OpenShift, where the SCC assigns the group and refuses a fixed one.
# The pods may share a Kubernetes node (podAntiAffinity None), so a one-node cluster will do.
# The namespace riak-resize is left in place.
set -euo pipefail
IMAGE="${1:?usage: $0 <riak image>}"
NS="${NS:-riak-resize}"
CLUSTER=resize
STORAGE_CLASS="${STORAGE_CLASS:-csi-hostpath-sc}"
FSGROUP="${FSGROUP-996}"

k() { kubectl -n "$NS" "$@"; }
status() { k get riakcluster "$CLUSTER" -o jsonpath="$1"; }
change() { k patch riakcluster "$CLUSTER" --type merge -p "$1"; }
pods() {
  k get pods -l "cluster=$CLUSTER" --sort-by=.metadata.name \
    -o jsonpath="{range .items[*]}{.metadata.name} $1{\"\\n\"}{end}"
}
identity() { pods '{.metadata.uid} {.status.containerStatuses[?(@.name=="riak")].restartCount}'; }

wait_for() { # description, timeout in seconds, command...
  local what="$1" deadline=$((SECONDS + $2))
  shift 2
  until "$@"; do
    if ((SECONDS > deadline)); then
      echo "FAIL: timed out waiting until $what" >&2
      k get riakcluster "$CLUSTER" -o yaml >&2
      k get pods -o wide >&2
      k get pvc >&2
      return 1
    fi
    sleep 3
  done
  echo "ok: $what"
}

# The rollout is complete, the cluster is Ready and every pod runs with memory limit $1.
settled() {
  local generation observed revision
  read -r generation observed revision < <(k get statefulset "$CLUSTER" \
    -o jsonpath='{.metadata.generation} {.status.observedGeneration} {.status.updateRevision}{"\n"}')
  [[ "$generation" == "$observed" ]] || return 1
  [[ "$(pods '{.metadata.labels.controller-revision-hash}' | awk '{print $2}' | sort -u)" == "$revision" ]] || return 1
  [[ "$(status '{.status.phase}/{.status.readyNodes}')" == Ready/3 ]] || return 1
  [[ -z "$(status '{.status.conditions[?(@.type=="UpdateInProgress")].status}')" ]] || return 1
  [[ "$(pods '{.status.containerStatuses[?(@.name=="riak")].resources.limits.memory}' | awk '{print $2}' | sort -u)" == "$1" ]]
}

# Every data volume has capacity $1 and the operator has nothing left to report.
expanded() {
  local n
  for n in 0 1 2; do
    [[ "$(k get pvc "data-$CLUSTER-$n" -o jsonpath='{.status.capacity.storage}')" == "$1" ]] || return 1
  done
  [[ -z "$(status '{.status.conditions[?(@.type=="StorageResized")].status}')" ]]
}

kubectl create namespace "$NS"
k apply -f - <<YAML
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: $CLUSTER
spec:
  size: 3
  image: $IMAGE
  podAntiAffinity: None
  podSecurityContext: ${FSGROUP:+{fsGroup: $FSGROUP\}}
  storageClassName: $STORAGE_CLASS
  storageSize: 1Gi
  resources:
    requests: {cpu: 300m, memory: 768Mi}
    limits: {cpu: "1", memory: 1Gi}
YAML
wait_for "the cluster is Ready with a 1Gi limit" 600 settled 1Gi

echo "== more memory and CPU"
before="$(identity)"
start=$SECONDS
change '{"spec":{"resources":{"requests":{"cpu":"400m","memory":"1Gi"},"limits":{"cpu":"1500m","memory":"1536Mi"}}}}'
wait_for "every pod has a 1536Mi limit" 300 settled 1536Mi
echo "resized three nodes in $((SECONDS - start)) s"
if [[ "$(identity)" != "$before" ]]; then
  printf 'FAIL: pods were replaced or restarted\nbefore:\n%s\nafter:\n%s\n' "$before" "$(identity)" >&2
  exit 1
fi
echo "ok: same pods, no container restarted"
for n in 0 1 2; do
  limit="$(k exec "$CLUSTER-$n" -c riak -- cat /sys/fs/cgroup/memory.max)"
  if [[ "$limit" != $((1536 * 1024 * 1024)) ]]; then
    echo "FAIL: $CLUSTER-$n runs with memory.max=$limit" >&2
    exit 1
  fi
done
echo "ok: the containers run with the new limit"

echo "== a change that needs a restart (Burstable to Guaranteed)"
change '{"spec":{"resources":{"requests":{"cpu":"400m","memory":"1Gi"},"limits":{"cpu":"400m","memory":"1Gi"}}}}'
wait_for "every pod has a 1Gi limit again" 900 settled 1Gi
if grep -qF -f <(identity | awk '{print $2}') <<<"$before"; then
  echo "FAIL: a pod changed its QoS class without being replaced" >&2
  exit 1
fi
echo "ok: the pods were replaced"

echo "== more storage"
before="$(identity)"
change '{"spec":{"storageSize":"2Gi"}}'
wait_for "every volume has 2Gi" 300 expanded 2Gi
if [[ "$(identity)" != "$before" || "$(status '{.status.phase}')" != Ready ]]; then
  echo "FAIL: expanding the volumes disturbed the cluster" >&2
  exit 1
fi
echo "ok: same pods, no container restarted"
echo "RESIZE OK"
