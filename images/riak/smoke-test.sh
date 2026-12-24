#!/usr/bin/env bash
# Starts one node of a Riak operand image and checks what the operator and its users need from it:
# riak-admin run by exec, bucket types with and without a data type, reads and writes, users, that
# all of it survives a restart, and who may read the statistics once Riak security is on.
#
#   images/riak/smoke-test.sh <image>
#
# The container gets the open-file limit containerd gives to pods and little memory: riak-admin once
# hung or got the node OOM-killed there (see the ulimit comment in the Dockerfile).
set -euo pipefail
IMAGE="${1:?usage: $0 <image>}"
MEMORY="${MEMORY:-1536m}"
NAME="riak-smoke-$$"
NOFILE="$(cat /proc/sys/fs/nr_open)"

cleanup() {
  local rc=$?
  if [[ $rc != 0 ]]; then
    echo "FAIL ($IMAGE). Last log lines:" >&2
    docker logs --tail 60 "$NAME" >&2 || true
    docker inspect -f 'state: {{json .State}}' "$NAME" >&2 || true
  fi
  docker rm -fv "$NAME" >/dev/null 2>&1 || true
}
trap cleanup EXIT

fail() { echo "FAIL: $*" >&2; exit 1; }
ok() { echo "ok: $*"; }

# riak-admin the way the operator runs it, minus the operator's own ulimit, within its 30 s timeout.
admin() {
  # shellcheck disable=SC2016  # expanded in the container
  timeout 30 docker exec "$NAME" sh -c \
    'VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args | tail -1) exec riak-admin "$@"' riak-admin "$@"
}

# expect <text> <command...>: the command prints the text within a minute.
expect() {
  local text="$1" out="" deadline=$((SECONDS + 60))
  shift
  until out="$("$@" 2>&1)" && grep -qF -- "$text" <<<"$out"; do
    ((SECONDS < deadline)) || fail "'$*' did not print '$text' but: $out"
    sleep 2
  done
}

create_type() { # <type> <props JSON>
  local out
  out="$(admin bucket-type create "$1" "$2" 2>&1)" || true
  grep -qF "$1 created" <<<"$out" || { echo "$out" >&2; return 1; }
}

url() { echo "http://$(docker port "$NAME" 8098/tcp | head -1)$1"; }
get() { curl -sS --max-time 10 "$(url "$1")"; }

wait_ready() { # number of starts so far
  local deadline=$((SECONDS + 240))
  until [[ "$(docker logs "$NAME" 2>&1 | grep -c '^Riak is ready')" -ge "$1" ]]; do
    [[ "$(docker inspect -f '{{.State.Running}}' "$NAME")" == true ]] || fail "the container exited"
    ((SECONDS < deadline)) || fail "Riak did not become ready"
    sleep 2
  done
}

echo "== $IMAGE on $(uname -m), $MEMORY memory, open-file limit $NOFILE"
docker run -d --name "$NAME" --memory "$MEMORY" --memory-swap "$MEMORY" \
  --ulimit "nofile=$NOFILE:$NOFILE" -p 127.0.0.1::8098 "$IMAGE" >/dev/null
wait_ready 1
ok "the node started"

start=$SECONDS
expect valid admin member-status
ok "riak-admin answered in $((SECONDS - start)) s"
pids=()
for _ in 1 2 3; do admin member-status >/dev/null & pids+=($!); done
for p in "${pids[@]}"; do wait "$p" || fail "one of three simultaneous riak-admin calls failed"; done
ok "three riak-admin calls at once"

create_type smoke_kv '{"props":{"n_val":3,"allow_mult":true}}' ||
  fail "a plain bucket type cannot be created"
expect "has been activated" admin bucket-type activate smoke_kv
expect "n_val: 3" admin bucket-type status smoke_kv
ok "plain bucket type"

create_type smoke_counter '{"props":{"datatype":"counter","allow_mult":true}}' ||
  fail "a counter bucket type cannot be created"
expect "has been activated" admin bucket-type activate smoke_counter
if create_type smoke_bad '{"props":{"datatype":"nonsense","allow_mult":true}}'; then
  fail "a bucket type with an unknown data type was accepted"
fi
ok "counter bucket type; unknown data types are refused"

# A node accepts connections a little before all of its partitions run, and refuses writes until then.
start=$SECONDS
until reply="$(curl -sS --fail-with-body --max-time 10 -X PUT -H 'Content-Type: text/plain' -d hello \
  "$(url /types/smoke_kv/buckets/b/keys/k)" 2>&1)"; do
  echo "write refused after $((SECONDS - start)) s: $reply"
  ((SECONDS - start < 60)) || fail "no write was accepted within a minute"
  sleep 2
done
expect hello get /types/smoke_kv/buckets/b/keys/k
curl -fsS --max-time 10 -X POST -H 'Content-Type: application/json' -d '{"increment":5}' \
  "$(url /types/smoke_counter/buckets/b/datatypes/c)" >/dev/null
expect '"value":5' get /types/smoke_counter/buckets/b/datatypes/c
ok "reads and writes"

admin security add-user smokeuser >/dev/null
expect smokeuser admin security print-users
ok "users"

docker restart --time 60 "$NAME" >/dev/null
wait_ready 2
expect hello get /types/smoke_kv/buckets/b/keys/k
expect '"value":5' get /types/smoke_counter/buckets/b/datatypes/c
expect smokeuser admin security print-users
ok "data, bucket types and users survive a restart"

# A killed node leaves Bitcask's locks behind. It once came back without its newest data and
# refused writes to those partitions, looking healthy all the while.
keys() { # put|get <prefix>: 300 keys, more than two for each of the 128 partitions; prints the failures
  local n bad=0
  for n in $(seq 1 300); do
    if [[ "$1" == put ]]; then
      curl -fsS --max-time 10 -X PUT -H 'Content-Type: text/plain' -d "$2$n" "$(url "/types/smoke_kv/buckets/b/keys/$2$n?w=3")" 2>/dev/null
    else
      [[ "$(get "/types/smoke_kv/buckets/b/keys/$2$n")" == "$2$n" ]]
    fi || bad=$((bad + 1))
  done
  echo "$bad"
}
[[ "$(keys put before)" == 0 ]] || fail "writes failed before the kill"
docker kill --signal KILL "$NAME" >/dev/null
docker start "$NAME" >/dev/null
wait_ready 3
expect hello get /types/smoke_kv/buckets/b/keys/k
[[ "$(docker logs "$NAME" 2>&1 | grep -c 'Bitcask lock files')" == 1 ]] || fail "the killed node left no locks: this test tests nothing"
missing="$(keys get before)" refused="$(keys put after)"
[[ "$missing" == 0 && "$refused" == 0 ]] || fail "after a SIGKILL $missing of 300 keys were missing and $refused of 300 writes refused"
ok "a killed node keeps its data and accepts writes"

# The metrics exporter reads /stats over plain HTTP from the pod's own loopback address, also with Riak
# security on. From 3.4 on nobody else may, and the AAE folds, which can delete data, stay closed to all.
admin security enable >/dev/null
expect Enabled admin security status
code() { curl -s -o /dev/null -w '%{http_code}' --max-time 10 "$@"; }
local_code() { docker exec "$NAME" curl -s -o /dev/null -w '%{http_code}' --max-time 10 "http://127.0.0.1:8098$1"; }
closed="$(code "$(url /types/smoke_kv/buckets/b/keys/k)")"
[[ "$closed" == 426 ]] || fail "security is on, but a read over HTTP got $closed"
local_stats="$(local_code /stats)"
[[ "$local_stats" == 200 ]] || fail "with security on, /stats answers the metrics exporter $local_stats"
docker exec "$NAME" curl -s --max-time 10 http://127.0.0.1:8098/stats | grep -q '"node_gets_total":[0-9]' ||
  fail "/stats contains no statistics"
version="$(docker exec "$NAME" rpm -q --qf '%{VERSION}' riak)"
case "$version" in
  3.0.* | 3.2.*) ok "the exporter can read /stats with security on" ;;
  *)
    outside=(
      "$(code "$(url /stats)")"
      "$(code -H 'X-Forwarded-For: 127.0.0.1' "$(url /stats)")"
      "$(code -H 'Forwarded: for=127.0.0.1:1' "$(url /stats)")" # Riak's own idea of the client falls for this one
      "$(local_code /cachedtrees/nvals/3/root)"
    )
    [[ "${outside[*]}" == "426 426 426 426" ]] ||
      fail "with security on, /stats from outside (plain, X-Forwarded-For, Forwarded) and an AAE fold got ${outside[*]}"
    ok "with security on, only the exporter can read /stats"
    ;;
esac

# Upstream's graviton3 packages may use SVE, which kills them with SIGILL on Apple Silicon, Ampere and
# Graviton 2. The CI runners have SVE, so running the image does not show it.
if [[ "$(uname -m)" == aarch64 ]]; then
  bins="$(mktemp -d)"
  docker cp -q "$NAME:/usr/lib64/riak" "$bins/"
  sve=""
  while read -r f; do
    if objdump -d "$f" 2>/dev/null | grep -qE '[[:space:]](ptrue|whilelo|cnt[bhwd]|ld1[bhwd]|st1[bhwd])[[:space:]]'; then sve+=" ${f#"$bins"/}"; fi
  done < <(find "$bins" -type f \( -name beam.smp -o -name '*.so' \))
  rm -rf "$bins"
  [[ -z "$sve" ]] || fail "SVE instructions, which most arm64 CPUs lack, in:$sve"
  ok "no SVE instructions"
fi

[[ "$(docker inspect -f '{{.State.OOMKilled}} {{.RestartCount}}' "$NAME")" == "false 0" ]] || fail "the node was killed"
peak="$(docker exec "$NAME" cat /sys/fs/cgroup/memory.peak 2>/dev/null || true)"
[[ -z "$peak" ]] || echo "peak memory: $((peak / 1024 / 1024)) MiB"
echo "SMOKE OK $IMAGE"
