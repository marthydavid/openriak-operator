#!/usr/bin/env bash
# Upgrades the operator from a released chart to the one in this checkout, with clusters running, and
# checks that
#   - no Riak node restarts,
#   - a cluster gets the operator's NetworkPolicy, unless a policy of the user's already restricts it:
#     policies add up, so the operator's would open the client ports to everyone,
#   - nodes keep their Erlang cookie when their StatefulSet is deleted without them and comes back.
#
#   hack/e2e-operator-upgrade.sh <released chart version> <riak image>
#
# For an empty test cluster only: it installs the operator from GHCR, upgrades it to $IMG (which must
# be on the nodes) and leaves it installed.
set -euo pipefail
FROM="${1:?usage: $0 <released chart version> <riak image>}" IMAGE="${2:?usage: $0 <released chart version> <riak image>}"
IMG="${IMG:?the operator image to upgrade to}"
NS="${NS:-operator-upgrade}" STORAGE_CLASS="${STORAGE_CLASS:-standard}"

k() { kubectl -n "$NS" "$@"; }
fail() {
  echo "FAIL: $*" >&2
  k get riakclusters,statefulsets,pods,networkpolicies,secrets -o wide >&2 || true
  kubectl -n openriak-system logs deploy/openriak-operator --tail=50 >&2 || true
  exit 1
}
eventually() { # description, command...
  local what="$1" deadline=$((SECONDS + 420))
  shift
  until "$@" >/dev/null 2>&1; do
    ((SECONDS < deadline)) || fail "$what"
    sleep 3
  done
  echo "ok: $what"
}
phase_ready() { [[ "$(k get riakcluster "$1" -o jsonpath='{.status.phase}')" == Ready ]]; }
pod_state() { k get pods plain-0 guarded-0 -o jsonpath='{range .items[*]}{.metadata.uid} {.status.containerStatuses[*].restartCount} {.status.containerStatuses[*].ready}{"\n"}{end}'; }
condition() { k get riakcluster "$1" -o jsonpath='{.status.conditions[?(@.type=="NetworkPolicyReady")].reason}'; }
policy_owner() { k get networkpolicy "$1" -o jsonpath='{.metadata.ownerReferences[0].kind}'; }

helm install openriak-operator oci://ghcr.io/marthydavid/charts/openriak-operator --version "$FROM" \
  --namespace openriak-system --create-namespace --wait --timeout 5m >/dev/null
echo "operator $FROM installed"
kubectl create namespace "$NS" >/dev/null
for name in plain guarded; do
  k apply -f - <<YAML
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: $name
spec:
  size: 1
  image: $IMAGE
  storageClassName: $STORAGE_CLASS
  storageSize: 1Gi
  riakConfig:
    ring_size: "8"
  resources:
    requests: {cpu: 200m, memory: 768Mi}
    limits: {cpu: "1", memory: 2Gi}
YAML
done
k apply -f - <<'YAML'
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: only-the-shop
spec:
  podSelector:
    matchLabels: {cluster: guarded}
  policyTypes: [Ingress]
  ingress:
    - from: [{podSelector: {matchLabels: {app: shop}}}]
      ports: [{port: 8098}]
YAML
eventually "plain is Ready on operator $FROM" phase_ready plain
eventually "guarded is Ready on operator $FROM" phase_ready guarded
before="$(pod_state)"
mine="$(k get networkpolicy only-the-shop -o jsonpath='{.metadata.resourceVersion}')"

helm upgrade openriak-operator charts/openriak-operator --namespace openriak-system \
  --set image.tag="${IMG##*:}" --set image.pullPolicy=Never --wait --timeout 3m >/dev/null
echo "operator upgraded to $IMG"
plain_covered() { [[ "$(policy_owner plain)" == RiakCluster ]]; }
guarded_left_alone() { [[ "$(condition guarded)" == OtherPolicyFound ]]; }
eventually "the operator's NetworkPolicy covers plain" plain_covered
eventually "guarded says why it has none" guarded_left_alone
sleep 45 # several reconciles
[[ "$(pod_state)" == "$before" ]] || fail "a Riak node restarted: was $before, is $(pod_state)"
[[ "$(k get networkpolicies -o name | sort | xargs)" == "networkpolicy.networking.k8s.io/only-the-shop networkpolicy.networking.k8s.io/plain" ]] ||
  fail "unexpected NetworkPolicies"
[[ "$(k get networkpolicy only-the-shop -o jsonpath='{.metadata.resourceVersion}')" == "$mine" ]] || fail "the user's policy was changed"
echo "ok: no node restarted and the user's policy is the only one on guarded"

k patch riakcluster guarded --type merge \
  -p '{"spec":{"networkPolicy":{"clientsFrom":[{"podSelector":{"matchLabels":{"app":"shop"}}}]}}}' >/dev/null
guarded_covered() { [[ "$(policy_owner guarded)" == RiakCluster && -z "$(condition guarded)" ]]; }
eventually "guarded gets the operator's policy once spec.networkPolicy is set" guarded_covered

uid="$(k get statefulset plain -o jsonpath='{.metadata.uid}')"
k delete statefulset plain --cascade=orphan >/dev/null
recreated() { local now; now="$(k get statefulset plain -o jsonpath='{.metadata.uid}')" && [[ -n "$now" && "$now" != "$uid" ]]; }
adopted() { [[ "$(k get pod plain-0 -o jsonpath='{.metadata.ownerReferences[0].uid}')" == "$(k get statefulset plain -o jsonpath='{.metadata.uid}')" ]]; }
eventually "the operator recreated the StatefulSet" recreated
eventually "it adopted the running node" adopted
sleep 45
[[ "$(pod_state)" == "$before" ]] || fail "a Riak node restarted: was $before, is $(pod_state)"
! k get secret plain-erlang-cookie >/dev/null 2>&1 || fail "a running node would get a different cookie"
eventually "plain is Ready" phase_ready plain
echo "OPERATOR UPGRADE OK from $FROM"
kubectl delete namespace "$NS" --timeout=5m >/dev/null
