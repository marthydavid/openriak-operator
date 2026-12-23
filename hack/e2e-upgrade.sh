#!/usr/bin/env bash
# Upgrades a running three-node cluster from one Riak version to another and checks that
#   - the operator rolls it one node at a time and it ends Ready on the new image,
#   - every object written before the upgrade is still there, and new writes work,
#   - the new version no longer creates atoms from a client-supplied index continuation
#     (CVE-2026-127291). The probe names 200 atoms, far from the 1,048,576 that would hurt a node.
#
#   hack/e2e-upgrade.sh <from image> <to image>
#
# Runs against the current kubeconfig context; the operator and both images must be available.
set -euo pipefail
FROM="${1:?usage: $0 <from image> <to image>}" TO="${2:?usage: $0 <from image> <to image>}"
NS="${NS:-riak-upgrade}" CLUSTER=upgrade KEYS="${KEYS:-300}" STORAGE_CLASS="${STORAGE_CLASS:-standard}"

k() { kubectl -n "$NS" "$@"; }
in_pod() { local pod="$1"; shift; k exec "$pod" -c riak -- "$@"; }
status() { k get riakcluster "$CLUSTER" -o jsonpath="$1"; }
atoms() {
  in_pod "$CLUSTER-0" sh -c 'VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args | tail -1) exec riak eval "erlang:system_info(atom_count)."' |
    grep -oE '[0-9]+' | tail -1
}
wait_ready() { # image, timeout in seconds
  local deadline=$((SECONDS + $2)) sts
  while ((SECONDS < deadline)); do
    sts="$(k get statefulset "$CLUSTER" -o jsonpath='{.status.currentRevision} {.status.updateRevision}' 2>/dev/null || true)"
    if [[ "$(status '{.status.phase}/{.status.readyNodes}' 2>/dev/null || true)" == Ready/3 && "${sts% *}" == "${sts#* }" ]] &&
      [[ "$(k get pods -l app=riak -o jsonpath='{.items[*].spec.containers[?(@.name=="riak")].image}' | tr ' ' '\n' | sort | uniq -c | tr -s ' ')" == " 3 $1" ]]; then
      return 0
    fi
    sleep 5
  done
  echo "cluster not Ready on $1 after $2 s" >&2
  k get riakcluster "$CLUSTER" -o yaml >&2
  k get pods -o wide >&2
  return 1
}
# How many new atoms one continuation naming 200 unknown atoms ($1 = name prefix) creates.
continuation_atoms() {
  local before after token
  token="$(python3 -c '
import base64, struct, sys, urllib.parse
names = [f"{sys.argv[1]}{i:03}".encode() for i in range(200)]
term = b"\x83l" + struct.pack(">I", len(names)) + b"".join(b"\x77" + bytes([len(n)]) + n for n in names) + b"j"
print(urllib.parse.quote(base64.b64encode(term).decode(), safe=""))' "$1")"
  before="$(atoms)"
  in_pod "$CLUSTER-0" curl -s -o /dev/null -w 'index query with a forged continuation: HTTP %{http_code}\n' \
    "http://127.0.0.1:8098/buckets/upgrade/index/\$bucket/_?max_results=1&continuation=$token" >&2
  after="$(atoms)"
  echo $((after - before))
}

kubectl create namespace "$NS" --dry-run=client -o yaml | kubectl apply -f - >/dev/null
k apply -f - <<YAML
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: $CLUSTER
spec:
  size: 3
  image: $FROM
  storageClassName: $STORAGE_CLASS
  storageSize: 1Gi
  riakConfig:
    storage_backend: leveldb
YAML
echo "== waiting for the cluster on $FROM"
wait_ready "$FROM" 600

echo "== writing $KEYS objects"
in_pod "$CLUSTER-0" bash -c "for i in \$(seq 1 $KEYS); do curl -sf -X PUT -H 'Content-Type: text/plain' \
  --data \"value-\$i\" \"http://127.0.0.1:8098/buckets/upgrade/keys/k\$i?w=3\" || exit 1; done"
echo "atoms created by a forged continuation on $FROM: $(continuation_atoms upg_a_)"

echo "== upgrading to $TO"
start=$SECONDS
k patch riakcluster "$CLUSTER" --type merge -p "{\"spec\":{\"image\":\"$TO\"}}"
wait_ready "$TO" 1200
echo "upgraded in $((SECONDS - start)) s"

echo "== reading every object back from every node"
for n in 0 1 2; do
  in_pod "$CLUSTER-$n" bash -c "bad=0; for i in \$(seq 1 $KEYS); do
      [[ \"\$(curl -sf \"http://127.0.0.1:8098/buckets/upgrade/keys/k\$i\")\" == \"value-\$i\" ]] || bad=\$((bad+1)); done
    echo \"$CLUSTER-$n: \$bad of $KEYS objects missing or wrong\"; [[ \$bad == 0 ]]"
done
in_pod "$CLUSTER-0" curl -sf -X PUT -H 'Content-Type: text/plain' --data new http://127.0.0.1:8098/buckets/upgrade/keys/new

created="$(continuation_atoms upg_b_)"
echo "atoms created by a forged continuation on $TO: $created"
if ((created >= 200)); then
  echo "FAIL: $TO still decodes client-supplied terms unsafely (CVE-2026-127291)" >&2
  exit 1
fi
echo "UPGRADE OK: $FROM -> $TO"
[[ "${KEEP:-}" == 1 ]] || kubectl delete namespace "$NS" --wait=false >/dev/null
