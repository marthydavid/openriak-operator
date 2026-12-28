# RiakCluster

A `RiakCluster` is a set of Riak nodes. The operator reconciles it into:

| Object | Name | Notes |
|--------|------|-------|
| StatefulSet | `<cluster>` | One pod per node (`<cluster>-0`, `-1`, …), container `riak` |
| Service | `<cluster>` | Client-facing: `protobuf` (8087, or `spec.servicePort`), `http` (8098), `https` (8443 with TLS), `metrics` (7979 with monitoring) |
| Headless Service | `<cluster>-headless` | Node-to-node traffic and stable pod DNS |
| ConfigMap | — | Exporter mapping, when monitoring is enabled |
| `Certificate` | `<cluster>-tls` | When TLS is enabled |
| `Certificate` and ConfigMap | `<cluster>-tls-metrics` | With `spec.tls` and monitoring, for [metrics over HTTPS](../operator-configuration.md#metrics-over-https) |
| `PodMonitor` or `ServiceMonitor` | — | When monitoring is enabled and the Prometheus Operator CRDs exist (`spec.monitoring.scrapeKind`) |
| `NetworkPolicy` | `<cluster>` | Closes the node-to-node ports, see [Network isolation](../security.md#network-isolation) |
| `PodDisruptionBudget` | `<cluster>` | Node drains take down one Riak node at a time |
| Secret | `<cluster>-erlang-cookie` | Clusters created with operator 1.3.0 or later, see [Erlang cookie](../security.md#erlang-cookie) |

By default the pods of one cluster have a **required** anti-affinity on `kubernetes.io/hostname`: each
Riak node runs on a different Kubernetes node, so `spec.size` cannot exceed the number of schedulable
nodes (further pods stay `Pending`). The anti-affinity selects only the cluster's Riak pods
(`app=riak,cluster=<name>`); other pods are not affected by it. `spec.podAntiAffinity` changes that, see
[Running more Riak nodes than Kubernetes nodes](#running-more-riak-nodes-than-kubernetes-nodes).

## Running more Riak nodes than Kubernetes nodes

With the default `podAntiAffinity: Required` a cluster can never be larger than the number of
schedulable Kubernetes nodes: on a 3-node Kubernetes cluster `size: 4` leaves the 4th pod `Pending` with
`didn't match pod anti-affinity rules`. On a test or small cluster that is the limit you hit first. Set the
mode to `Preferred` and the scheduler still spreads the Riak pods over the nodes when it can, but puts
several on one node when it has to:

```yaml
spec:
  size: 5
  podAntiAffinity: Preferred   # or None for no rule at all
```

| Mode | Behaviour |
|------|-----------|
| `Required` (default) | at most one Riak pod per Kubernetes node; `size` is capped by the node count |
| `Preferred` | spread when possible (weight 100), double up when not |
| `None` | no rule; the scheduler decides |

!!! warning "Not for clusters where a node loss must not cost data"
    With `Preferred` or `None` several Riak nodes can share one Kubernetes node. Losing that node then
    takes out more than one Riak node at once, and so more than one replica of some data. With `n_val` 3
    that can mean losing the quorum or the data. Use it for test and development clusters, or where the
    storage is not node-local; keep `Required` for production.

Changing the mode changes the pod template, so the StatefulSet **rolls every pod once**. The default is the
previous behaviour, so existing clusters are not rolled by upgrading the operator. More Riak nodes also
help the failure mode of a very small cluster: with fewer than about five nodes Riak cannot keep all
three replicas of every partition on different nodes, so a node restart makes `pr=2`/`pw=2` requests fail
for some keys (seen in the soak test of the scale harness).

## Minimal example

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: demo
spec:
  size: 3
```

## Spec reference

| Field | Type | Default | Description |
|-------|------|---------|-------------|
| `size` | int, 1–999 | **required** | Number of Riak nodes |
| `image` | string | operator `--riak-image` (`ghcr.io/marthydavid/riak:3.2.6`) | Riak image. Changing it rolls the StatefulSet |
| `imagePullPolicy` | string | `IfNotPresent` | `Always`, `IfNotPresent`, `Never` |
| `resources` | ResourceRequirements | operator default (1 CPU / 2Gi requests) | Per-node CPU/memory. Changed without a restart where possible, see [Changing CPU and memory](#changing-cpu-and-memory) |
| `storageClassName` | string | cluster default class | StorageClass of the data PVCs |
| `storageSize` | quantity | `10Gi` | Size of each node's data volume. Can be raised later, see [Storage](#storage) |
| `ephemeralStorage` | bool | `false` | Use an `emptyDir` instead of a PVC. **Data is lost on pod restart** |
| `riakConfig` | map[string]string | — | Any `riak.conf` key; see [below](#riak-configuration) |
| `tls.enabled` | bool | `false` | Enable TLS (HTTPS + protobuf TLS). The node certificate comes from cert-manager |
| `tls.certManager.issuerName` | string | — | cert-manager Issuer/ClusterIssuer name |
| `tls.certManager.issuerKind` | string | `Issuer` | `Issuer` or `ClusterIssuer` |
| `tls.additionalClientCAs[]` | `{secretRef \| configMapRef: {name, key}}` | — | Extra CAs Riak trusts for client certificates (external CA users). See [External CA](../mtls.md#client-certificates-from-an-external-ca) |
| `tls.distribution.enabled` | bool | `false` | Run the Erlang distribution (node-to-node, `riak-admin`) over mutual TLS (`inet_tls`), trusting the cluster CA only. Requires `tls.enabled`; changing it restarts every node into a split cluster. See [Erlang distribution](../mtls.md#erlang-distribution-over-mutual-tls) |
| `monitoring.enabled` | bool | `false` | Add a Prometheus exporter sidecar (and a scrape object, see `scrapeKind`) |
| `monitoring.exporterImage` | string | operator default | Override the json_exporter image; 0.6.0 or later for metrics over HTTPS |
| `monitoring.scrapeKind` | enum | `PodMonitor` | Prometheus Operator object the operator creates: `PodMonitor`, `ServiceMonitor` or `None` (bring your own) |
| `monitoring.tls.enabled` | bool | same as `tls.enabled` | Serve the metrics over [HTTPS](../operator-configuration.md#metrics-over-https), with a certificate from the issuer in `tls.certManager` |
| `monitoring.metricsConfig.configMapKeyRef` | `{name, key}` | built-in mapping | Your own json_exporter rules, from a ConfigMap in the cluster's namespace |
| `servicePort` | int, 1024–65535 | `8087` | Port of the protobuf service |
| `nodeSelector` | map | — | Restrict nodes the pods can schedule on |
| `podAntiAffinity` | `Required` \| `Preferred` \| `None` | `Required` | How Riak pods spread over Kubernetes nodes; see [below](#running-more-riak-nodes-than-kubernetes-nodes) |
| `rollout.waitForTransfers` | bool | `true` | Wait for `riak-admin transfers` to report no active or pending transfers before restarting the next node; see [Rolling updates](#rolling-updates) |
| `rollout.inPlaceResize` | bool | `true` | Apply a change of `resources` to the running pods instead of restarting them |
| `rollout.paused` | bool | `false` | Stop the rollout after the node being restarted |
| `rollout.stallTimeout` | duration | `30m` | After this long waiting, the `RolloutStalled` condition is set (the rollout keeps waiting) |
| `terminationGracePeriodSeconds` | int, ≥ 30 | `300` | How long a Riak pod gets to stop cleanly before it is killed |
| `podDisruptionBudget.enabled` | bool | `true` | A PodDisruptionBudget allowing one unavailable Riak pod |
| `networkPolicy.enabled` | bool | `true` | A NetworkPolicy that closes the node-to-node ports to everything but the cluster's own pods, see [Network isolation](../security.md#network-isolation). Set it to `true` explicitly if you [add policies of your own](../security.md#together-with-your-own-policies) |
| `networkPolicy.clientsFrom` | list of NetworkPolicy peers | everyone | Who may connect to protobuf, HTTP and HTTPS |
| `networkPolicy.metricsFrom` | list of NetworkPolicy peers | everyone | Who may connect to the metrics exporter |
| `readOnlyRootFilesystem` | bool | `false` | Read-only root filesystem for the Riak container, with `emptyDir` scratch volumes; see [below](#readonlyrootfilesystem) |
| `podSecurityContext` | Kubernetes `PodSecurityContext` | seccomp `RuntimeDefault` only | Pod security context of the Riak pods, mainly `fsGroup` for a fresh PVC; see [Pod security](#pod-security-and-volume-ownership) |

## Pod security and volume ownership

A freshly provisioned PVC replaces the image's `/var/lib/riak`, so the Riak user must be able to
write to the volume. Without that the pod fails at startup with
`cp: cannot create regular file '/var/lib/riak/sys.config': Permission denied`.

What the operator always sets on the Riak pods (no UID, GID or `fsGroup`, so it works on every
platform): pod `seccompProfile: RuntimeDefault`, and on the Riak container
`allowPrivilegeEscalation: false` and `capabilities.drop: [ALL]`. Riak never runs privileged or as root.

`spec.podSecurityContext` is merged in as the pod security context; use it for `fsGroup`:

| Platform | What to set |
|----------|-------------|
| **OpenShift / OKD** (`restricted-v2`) | **Nothing.** The SCC assigns a UID and an `fsGroup` from the namespace range. A fixed `fsGroup` or `runAsUser` outside that range is not allowed by `restricted-v2` for ordinary service accounts (needs another SCC). |
| **AKS** (Azure Disk CSI, `managed-csi`) | `fsGroup: <riak gid>`. Azure Disk honours `fsGroup`. Azure Files ignores it: use a StorageClass with `uid=`/`gid=` mount options. |
| **RKE2 / k3s** | Rancher `local-path` (the default) creates world-writable volumes, so a fresh PVC works with no `fsGroup`; setting one is honoured and harmless. For CSI drivers (Longhorn, Ceph, ...) set `fsGroup: <riak gid>`. |
| **Other (EKS, GKE, kind, ...)** | `fsGroup: <riak gid>` when the driver advertises `fsGroupPolicy: File` or `ReadWriteOnceWithFSType`. |

The group is that of the `riak` user in the image you run. It is not the same for every base, so
read it from the image instead of guessing:

```bash
kubectl run riak-id --rm -it --restart=Never --image=ghcr.io/marthydavid/riak:3.2.6 --command -- id riak
```

```yaml
spec:
  podSecurityContext:
    fsGroup: <gid from above>
    fsGroupChangePolicy: OnRootMismatch   # skips the recursive chown on restarts of big volumes
```

For namespaces enforcing the Pod Security `restricted` level, also set a numeric non-root user,
because the image's `USER riak` is a name and the kubelet cannot verify a name for `runAsNonRoot`:
`runAsNonRoot: true`, `runAsUser: <uid of riak>`, `runAsGroup`/`fsGroup: <gid>`. This is not the
default because it would break OpenShift's UID assignment.

### `readOnlyRootFilesystem`

Off by default, because it changes where Riak writes and rolls the pods once. Set
`spec.readOnlyRootFilesystem: true` to make the Riak container's root filesystem read-only. Riak
writes `/etc/riak/riak.conf`, `/var/log/riak`, `/var/run/riak` and `/tmp` outside the data volume, so the
operator then mounts those four as `emptyDir` volumes and adds an init container (`seed-etc-riak`, same
image, also read-only and unprivileged) that copies the image's `/etc/riak` defaults into the
`/etc/riak` volume, since mounting over it would hide them. Riak data stays on the PVC.

Consequences: the generated `riak.conf` and the files in `/var/log/riak` do not survive a pod restart.
The entrypoint regenerates the config at every start and the console log goes to the container's stdout,
so nothing is lost that Riak needs. Do not enable it through an admission policy that mutates the pod
instead of this field: without the scratch volumes Riak will not start.

Tested as a plain pod with exactly these mounts (not yet through the operator, and not with `spec.tls`) on
OpenShift/OKD 4 (`restricted-v2`, LVMS), k3s 1.35 (`local-path`) and Kubernetes 1.37 (kind): it started,
wrote its data directories to the PVC and rejected a write to `/usr` ("Read-only file system"). AKS and
RKE2 with a CSI class were not run.

!!! success "Verified"
    Each run was a Riak 3.2.6 pod with exactly the security settings above on a fresh PVC; Riak started
    and wrote to `/var/lib/riak`.

    | Platform | Storage | Result |
    |----------|---------|--------|
    | OpenShift/OKD 4 (Kubernetes 1.35, `restricted-v2`) | LVMS | Works with no `podSecurityContext`; the SCC assigned UID and `fsGroup` |
    | k3s 1.35 (the RKE2 family), amd64 | `local-path` | Works with and without `fsGroup` (996 here) |
    | Kubernetes 1.37 (kind), arm64 | `local-path` | Works with and without `fsGroup` (999 here; it was not applied) |
    | Kubernetes 1.37 (kind), arm64 | `local` PV on a root-owned `0755` directory (what a CSI block volume looks like) | **Without `fsGroup`: Riak exits during startup** (`Cuttlefish failed`, `ERROR: Riak exited during startup`). **With `fsGroup: 999`: starts**; the kubelet made the volume `root:riak` setgid |

    The `riak` group differs by image build (996 vs 999 above), so always read it from your image.
    To check your own platform or StorageClass, run `hack/verify-fsgroup.sh --context <ctx> --storage-class <sc>`
    (add `--openshift` on OpenShift); it creates and removes a throwaway namespace.
    `local-path` creates world-writable volumes, so those runs do not need `fsGroup`; the `local` PV row is
    the one that reproduces the failure and its fix. **AKS was not run:** its `fsGroup` guidance is
    documented from how Azure Disk and the kubelet behave, not from a cluster.

## Storage

- **Durable (default):** each pod gets a PVC `data-<pod>` from `storageClassName`/`storageSize`,
  mounted at `/var/lib/riak`.
- **Ephemeral:** `ephemeralStorage: true` uses an `emptyDir`; `storageClassName` and `storageSize`
  are ignored. Meant for tests, CI and clusters without a provisioner.
- **Growing:** raise `storageSize` and the operator expands the volumes of the running nodes, if their
  StorageClass has `allowVolumeExpansion: true`. Volumes cannot shrink. While volumes are growing, or when
  they cannot, the `StorageResized` condition is `False` and says why; it disappears once every volume has
  the requested size. Nodes added later start with the original size and are expanded right away.
- `storageClassName` cannot be changed on an existing cluster; the volumes keep their class.
- **The mode is immutable.** Flipping an existing cluster between durable and ephemeral is rejected
  to protect your data — recreate the cluster instead.

## Riak configuration

`riakConfig` entries become `riak.conf` settings on every node. Changing them rolls the StatefulSet.

```yaml
spec:
  riakConfig:
    ring_size: "128"
    transfer_limit: "2"
    anti_entropy: "on"
```

!!! warning "Backends do not migrate data"
    Changing `storage_backend` (or a bucket's `backend`) on a cluster that holds data does not
    move that data. Plan a backup before switching. Multi-backend and memory/TTL recipes are in
    [Operator configuration](../operator-configuration.md#riak-configuration-specriakconfig).

`ring_size` must be a power of two and is fixed when the cluster is first formed.

!!! tip "Use a ring size of at least 128"
    A ring is divided into whole partitions, so a small ring cannot be spread evenly over a few
    nodes: 8 partitions over 3 nodes is 4/2/2 (50/25/25 %). With 128 partitions, 3 nodes own
    43/42/43. The Riak image defaults to 128 when `ring_size` is not set.

## Multi-node clusters

For `size` greater than 1 the operator forms the ring itself:

1. Nodes are named by their pod FQDN (`riak@<pod>.<cluster>-headless.<ns>.svc.<domain>`), so
   they can reach each other.
2. Once every pod is Ready, the operator joins each standalone node to `<cluster>-0`, then plans
   and commits once.
3. The cluster only reports `Ready` when **every** node is a valid ring member. Until then
   `status.phase` stays `Creating` with the condition reason `FormingCluster`.

!!! note "Operand image"
    Multi-node formation needs the Riak image from operator `0.0.8` or later
    (`ghcr.io/marthydavid/riak:3.2.6` was rebuilt for it). Older images name nodes by the bare pod
    name, which Erlang refuses for remote nodes.

To inspect the ring, run `riak-admin` against the generated `vm.args`:

```bash
kubectl exec my-cluster-0 -c riak -- sh -c \
  'VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args | tail -1) riak-admin member-status'
```

## TLS

```yaml
spec:
  tls:
    enabled: true
    certManager:
      issuerName: riak-ca-issuer
      issuerKind: Issuer
```

`enabled: true` is required; setting only `certManager` has no effect. The operator requests the
certificate `<cluster>-tls`, mounts the Secret at `/etc/riak/certs` and configures Riak's HTTPS
listener. Details and rotation: [mTLS authentication](../mtls.md). User certificates can come from
cert-manager or an external CA (`tls.additionalClientCAs`).

## Monitoring

```yaml
spec:
  monitoring:
    enabled: true
```

Adds a `json_exporter` sidecar translating Riak's `/stats` into Prometheus metrics on port 7979.
See [Operator configuration](../operator-configuration.md#prometheus-metrics-specmonitoring).

## Status

```bash
kubectl get riakcluster
# NAME   PHASE   READY   NODES   TOTAL   AGE
```

| Field | Meaning |
|-------|---------|
| `phase` | `Creating`, `Ready`, `Updating`, `Failed` |
| `readyNodes` / `totalNodes` | Ready pods out of `spec.size` |
| `conditions` | `Ready` with reason and message; during a rolling update also `UpdateInProgress`, `RolloutBlocked` (why the next node is not restarted yet) and `RolloutStalled`; `StorageResized` while volumes grow or cannot; `NetworkPolicyReady` when [another policy](../security.md#together-with-your-own-policies) is in the way or the API server rejects a peer |
| `members[]`, `nodeConditions[]` | Per node: `ready`, `health` (`Healthy`/`Unhealthy`/`Unknown`), `phase`, `storageReady`, storage class/size |
| `securityEnabled` | Riak security has been enabled (done once, when the first user is created) |
| `storageClassName`, `storageSize`, `ephemeralStorage` | The storage the spec asks for. `StorageResized` and the PVCs say what the volumes have |
| `tlsStatus` | `enabled`, `certManagerReady`, `certManagerError`, `interNodeReady`, `clientReady`, `trustedClientCAs`, `trustBundleError` |
| `monitoringStatus` | `enabled`, `exporterReady`, `scrapeKind`, `scrapeObjectReady`, `exporterError` (`serviceMonitorReady` is deprecated) |
| `buckets[]`, `users[]` | The RiakBuckets / RiakUsers targeting this cluster and whether they are ready |

Status is recomputed from live pods, PVCs and certificates about every 10 seconds.

## Scaling and updates

- Raise `spec.size` to add nodes; the operator joins them to the ring.
- **Do not lower `spec.size` on a cluster with data.** The operator does not run `riak-admin cluster leave`,
  so the removed nodes never hand over their partitions and the ring keeps waiting for them. Running it by
  hand first does not help while the operator runs: it joins a node that has left again, as long as
  `spec.size` includes it. To end up with fewer nodes, move the data to a new, smaller cluster.
- Changing `image`, `riakConfig`, `tls` or anything else in the pod template triggers a
  [rolling update](#rolling-updates).
- Changing only `resources` usually [needs no restart](#changing-cpu-and-memory).
- At fleet scale see [Scaling](../scaling.md).

## Changing CPU and memory

When `spec.resources` is the only thing that changed, the operator resizes the running pods (Kubernetes
[in-place pod resize](https://kubernetes.io/docs/tasks/configure-pod-container/resize-container-resources/), on by default
since 1.33 and stable in 1.35). No node restarts and no data moves. It works one node at a time and does not
wait for a settled ring, because more memory may be just what a struggling node needs.

The operator [restarts the nodes](#rolling-updates) instead when a resize is not possible: the change would
alter the pods' QoS class (for example requests become equal to limits), the Kubernetes node can never fit the
pod, or the API server is older than 1.33. If the node is only full for now, the operator waits and says so in
`RolloutBlocked`.

Know what a running Riak does with the new size:

- **Memory limit:** in force at once, so raising it helps against OOM kills immediately. Caches that Riak sizes
  at start, such as leveldb's, keep their size until the next restart.
- **CPU:** the container may use more at once, but Erlang fixes its number of scheduler threads at start. A node
  started with a limit of 2 CPUs does not make full use of 8 until it restarts.
- **Less memory** can get a node OOM-killed. The operator stops at the first node that is not Ready.

Set `spec.rollout.inPlaceResize: false` to always restart.

## Rolling updates

A pod-template change (an operator upgrade that changes the pods, a new image, `riakConfig`, ...) restarts
the Riak nodes **one at a time, and only when the cluster is settled**, the way Strimzi and CloudNativePG
restart their members. Kubernetes' own rolling update moves on as soon as a pod is Ready, which for Riak only
means port 8087 accepts connections: handoff to the node that just came back may still be running, and
restarting the next node would take a second replica of some partitions away.

The StatefulSet therefore has the update strategy `OnDelete`: Kubernetes creates every pod from the latest template,
but only the operator removes pods because of a change. It looks for pods that are not on the latest template and
restarts the next one when the cluster is settled:

1. every pod is Ready and every node is a `valid` member of one ring (`riak-admin member-status`), and
2. unless `spec.rollout.waitForTransfers` is `false`, `riak-admin transfers` reports no active or pending
   handoff or ownership transfers (output it cannot read counts as busy).

You can change or undo something at any time. The operator compares each pod with the latest template again, so only
nodes that differ restart, under the same rules.

**A node that is down goes first.** If a pod is not on the latest template and has not been Ready for five minutes, the
operator replaces it without waiting for the ring or for transfers. The node is away already, and the cluster cannot
settle without it. So if a mistake in the configuration keeps a node from starting, correct the `RiakCluster`; you
do not have to delete the pod.

The highest ordinal is restarted first and the seed pod `<name>-0` last. A pod gets
`spec.terminationGracePeriodSeconds` (300 s by default) to run `riak stop`; a node that is killed instead needs
crash recovery on its next start. A PodDisruptionBudget (`maxUnavailable: 1`) stops node drains from taking
down a second Riak node while one is already away. The operator evicts healthy pods, so it respects the budget as well.

Watch it in the status conditions:

```bash
kubectl get riakcluster my-cluster -o jsonpath='{range .status.conditions[*]}{.type}={.status} {.reason}: {.message}{"\n"}{end}'
```

- `UpdateInProgress`: a rollout is running (`Restarting`, `Waiting` or `Finishing`).
- `RolloutBlocked`: the next node is not restarted yet. The message says why (for example
  `waiting for handoff and ownership transfers to finish: 'riak@...' waiting to handoff 4 partitions`). The reason is
  `WaitingForCluster` for a restart and `ResizingInPlace` for a change of CPU or memory without one. The reason
  `EvictionRefused` means that a PodDisruptionBudget does not allow it now, for example during a node drain. If it stays,
  look for a second budget that covers the Riak pods: Kubernetes evicts no pod that has two.
- `RolloutStalled`: it has been blocked longer than `spec.rollout.stallTimeout`. The operator **keeps waiting
  and never forces a restart**: look at `riak-admin transfers` and `member-status` on the cluster. If a
  transfer will never finish and you accept the risk, set `spec.rollout.waitForTransfers: false`.

Set `spec.rollout.paused: true` to stop after the node being restarted, for example to check the new
version before the rest of the cluster follows. A pod that Kubernetes has to create again meanwhile, after a crash of its
machine or a node drain, gets the latest template even so.

`kubectl rollout status` does not support this update strategy, and depending on the Kubernetes version
`status.currentRevision` of the StatefulSet stays behind. To wait for the end of a rollout, wait until the `RiakCluster`
is `Ready` and has no `UpdateInProgress` condition.

Tune how fast transfers finish with `riakConfig.transfer_limit` (see [Riak configuration](#riak-configuration)).

## Deleting

Delete the `RiakUser` and `RiakBucket` objects of a cluster first, then the cluster. PVCs created
from the StatefulSet's volume claim template follow your StorageClass reclaim policy and Kubernetes'
StatefulSet PVC retention rules.
