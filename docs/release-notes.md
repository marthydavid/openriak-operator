# Release notes

## Operator 1.5.1 / chart 1.5.1

A small fix for the status of a rolling restart. The upgrade restarts no Riak node, the CRDs keep their schema, and you can
go back to 1.5.0 with `helm rollback`. If you come from 1.4.0 or earlier, read the breaking changes of
[1.5.0](#operator-150-chart-150) first.

### Fixes

- During a rolling restart the `RolloutBlocked` condition had the reason `ResizingInPlace` while the restarted node came
  back, although nothing was resized. It is `WaitingForCluster` now
  ([#132](https://github.com/marthydavid/openriak-operator/issues/132)). Only the reported reason was wrong.

### Changes you may notice

- If an alert or a script of yours matches the reason `ResizingInPlace`, it now matches only real changes of CPU or memory.

## Operator 1.5.0 / chart 1.5.0

Only the operator restarts Riak nodes now, so a rolling restart stays safe when something changes half-way
([#129](https://github.com/marthydavid/openriak-operator/issues/129)).

!!! danger "Breaking changes: read this before you upgrade"
    The upgrade restarts no node, also in the middle of a rolling restart, and no field of the `RiakCluster` changes. But:

    - **You cannot simply roll back.** Going back to 1.4.0 needs [extra steps](#going-back-to-140). Without them 1.4.0 can
      restart **all nodes without waiting for Riak's transfers**. This includes `helm rollback`.
    - **The operator needs more permissions:** `delete` on `pods` and `create` on `pods/eviction`. `helm upgrade` adds them.
      With `rbac.create=false`, add them **before** the upgrade, or no change that needs a restart is rolled out
      (`RolloutBlocked` with the reason `Forbidden`).
    - **PodDisruptionBudgets now apply to the operator too.** If a budget of your own covers the Riak pods, remove it or set
      `spec.podDisruptionBudget.enabled: false`: Kubernetes evicts no pod that has two budgets.
    - **A pod that Kubernetes creates again during a rolling restart**, after a crash of its machine or a node drain, gets
      the new template, also while `spec.rollout.paused` is set. Before, it could come back with the old one.
    - **`kubectl rollout status` does not work** for the StatefulSet of a `RiakCluster` any more, and its
      `status.currentRevision` can stay behind. Wait for the `RiakCluster` to be `Ready` without an `UpdateInProgress`
      condition instead.

### Fixes

- When something changed again during a rolling restart, for example because you undid the change, nodes that had
  restarted already did so again **without waiting for Riak's transfers and despite `spec.rollout.paused`**. This affects 1.2.0 to
  1.4.0.
- A node that could not start because of a mistake in the `RiakCluster` stayed down after the mistake was corrected, until
  somebody deleted the pod. The operator now replaces it once it has been down for five minutes. This includes new clusters
  whose first node never started.
- A rolling restart no longer takes a node away while a node drain has another one down.

### Going back to 1.4.0

1. Wait until no `RiakCluster` has an `UpdateInProgress` condition.
2. Stop the operator:

    ```bash
    kubectl -n openriak-system scale deployment/openriak-operator --replicas=0
    ```

3. For each cluster, give the restarts back to the StatefulSet. The partition is the `spec.size` of the cluster:

    ```bash
    kubectl -n <namespace> patch statefulset <cluster> --type merge \
      -p '{"spec":{"updateStrategy":{"type":"RollingUpdate","rollingUpdate":{"partition":3}}}}'
    ```

4. Wait until both revisions are the same:

    ```bash
    kubectl -n <namespace> get statefulset <cluster> -o jsonpath='{.status.currentRevision} {.status.updateRevision}{"\n"}'
    ```

5. Install 1.4.0 with `helm rollback` or `helm upgrade --version 1.4.0`.

## Operator 1.4.0 / chart 1.4.0

Metrics are encrypted on clusters with TLS, and a cluster no longer gets stuck while its nodes join. For metrics on Riak
3.4 with Riak security on, you also need the [rebuilt image](#riak-image-342-rebuilt).

!!! warning "Metrics move to HTTPS on clusters with TLS"
    Clusters with both `spec.tls` and `spec.monitoring` now serve their metrics over HTTPS. After the operator upgrade
    their nodes restart once, one at a time, as soon as cert-manager has issued the certificate. The PodMonitor or
    ServiceMonitor of the operator follows by itself.

    - **If you scrape the exporter with a configuration of your own, change it to HTTPS.**
      [What to configure](operator-configuration.md#metrics-over-https)
    - **If you set `spec.monitoring.exporterImage`**, it must be json_exporter 0.6.0 or later. Older ones do not start
      with HTTPS.

**To keep plain HTTP** on a cluster, hold its nodes while you upgrade, because the setting exists only in the new CRD:

1. Set `spec.rollout.paused: true`.
2. Upgrade the operator.
3. Set `spec.monitoring.tls.enabled: false`, then `spec.rollout.paused: false`. No node restarts.

The `RiakCluster` CRD has the new optional field `spec.monitoring.tls.enabled`; `helm upgrade` applies it. If you manage
the CRDs yourself, apply them before the operator.

### Fixes

- A new or growing cluster could stay in `Creating` for good. Riak refuses to commit joins while its ring still settles;
  the operator ignored that and never tried again. It now does, and logs Riak's reply. A cluster stuck this way recovers
  after the upgrade, unless something else is staged as well, such as a change of yours or a node that no longer exists.
  The log then names it.
- A cluster whose nodes have a location (`riak-admin cluster location`) was never `Ready`.

### Good to know

- **Going back to 1.3.0** works. Clusters with both TLS and monitoring then restart once more, and their metrics are on
  HTTP again.
  Wait until the restart for HTTPS has finished first. Otherwise the nodes that were already restarted do so again without
  waiting for transfers.

## Riak image 3.4.2, rebuilt

**Metrics work on Riak 3.4 with Riak security on.** Riak 3.4 refused the metrics exporter as soon as the first
`RiakUser` turned security on. The image now lets connections from inside the pod read `/stats`, and only that,
without a login ([details](security.md#why-342-is-compiled-from-source)). Everyone else still needs HTTPS and a user.
The other images did not change, and it works with every operator version.

The tag is the same, and Kubernetes nodes keep using the image they already have. Ask the registry for the digest and
name it in `spec.image`; the operator then restarts the nodes one at a time:

```bash
docker buildx imagetools inspect ghcr.io/marthydavid/riak:3.4.2 --format '{{.Manifest.Digest}}'
```

If you set `permit_insecure_http_ops` in `spec.riakConfig` to get the metrics back, remove it afterwards. It lets anyone
who reaches port 8098 use endpoints that delete data.

## Operator 1.3.0 / chart 1.3.0

Riak 3.4.2 fixes five vulnerabilities that let a remote client crash a node, a killed node no longer hides its newest
data, and CPU, memory and volumes of a running cluster can be changed. **The first two are fixes in the Riak images,
which your clusters do not get by upgrading the operator**: see [below](#get-the-rebuilt-riak-images).

!!! warning "What upgrading the operator does to existing clusters"
    - **Each cluster gets a NetworkPolicy**, without a restart. The client and metrics ports stay open to everyone;
      all other ports are closed to everything but the cluster's own pods. If something outside the cluster uses
      another port, for example `riak_repl` on 9080 or a listener you set in `spec.riakConfig`, set
      `spec.networkPolicy.enabled: true` after the upgrade and add a NetworkPolicy for that port, or set it to `false`.
    - **If a NetworkPolicy of yours already restricts the Riak pods, the operator's opens nothing to clients** and only
      lets the nodes reach each other. The `NetworkPolicyReady` condition says so.
      [What to do then](security.md#together-with-your-own-policies).
    - **Clusters with `spec.monitoring.enabled` restart once**, one node at a time, for the new exporter sidecar
      (`quay.io/prometheuscommunity/json-exporter:v0.8.0`; mirror it if your cluster is offline).
    - **A cluster that is `Failed` because its `spec.storageSize` was changed works again**. If the size was
      raised, the volumes grow, which cannot be undone. Changes made since then are applied too, which can restart the
      nodes.
    - Other clusters do not restart.

The `RiakCluster` CRD has new optional fields and the operator needs more permissions; `helm upgrade` applies both.
If you manage the CRDs yourself, apply `config/crd/bases` from the `v1.3.0` tag **before** the operator, otherwise
`spec.networkPolicy` cannot be set. With `rbac.create=false`, copy the new rules from the chart's `rbac.yaml` first.

### Get the rebuilt Riak images

| Image | Platforms | Digest |
|---|---|---|
| `ghcr.io/marthydavid/riak:3.4.2` | amd64, arm64 | `sha256:61eb9c58aef63295c81788604d83649916f5ca5dfc163916d977e6536e26ad5b` |
| `ghcr.io/marthydavid/riak:3.2.6` (default) | amd64, arm64 | `sha256:6065fa91aff487352f2f0baa63abe1902cec7337965562d907b31c272c7aed79` |
| `ghcr.io/marthydavid/riak:3.0.16` | amd64 | `sha256:82a073ac52a3a35a8e44fadad58a4845de9110e9c81f75059c9bdff3cfc0b6e2` |

- **Only `3.4.2` fixes CVE-2026-125713, CVE-2026-127291, CVE-2026-144197, CVE-2026-77861 and CVE-2026-123636.** Two of
  them need no login over HTTP, even with Riak security on. **The default is still `3.2.6`, which has all five**, so that
  no cluster changes its Riak version by itself. Set `spec.image` to move: from 3.2 directly, from 3.0 through 3.2. Read
  [Security of the Riak images](security.md) first.
- **All three stop a killed node from hiding its newest data.** After an out-of-memory kill, a node failure or a forced
  pod deletion, Riak believed the Bitcask lock files of the dead process: it skipped its newest data and refused writes
  to those partitions, while the pod and the `RiakCluster` were `Ready`. The data was still on disk and is
  back after a start with the new image.
- `riak-admin` no longer takes over 1 GB of memory, or hangs on 3.0, where the container runtime allows a very high
  number of open files.

`3.2.6` and `3.0.16` were rebuilt **under the same tag**, and Kubernetes nodes keep using the image they already have.
To be sure, name the digest; the operator then restarts the nodes one at a time:

```yaml
spec:
  image: ghcr.io/marthydavid/riak:3.2.6@sha256:6065fa91aff487352f2f0baa63abe1902cec7337965562d907b31c272c7aed79
```

`3.0.16` no longer has an arm64 image. It never became ready, and with TLS between the nodes it stalled under load.
`3.4.0` is replaced by `3.4.2`; the tag `3.4` now means `3.4.2`.

### New

- **CPU and memory can change without a restart.** A change of `spec.resources` alone is applied to the running pods, one
  at a time, on Kubernetes 1.33 and later. Where that is not possible the nodes restart as before.
  `spec.rollout.inPlaceResize: false` turns it off. [Details](crds/riakcluster.md#changing-cpu-and-memory)
- **Volumes can grow.** Raise `spec.storageSize`; the `StorageResized` condition reports progress or refusal.
- **`spec.networkPolicy.clientsFrom` and `metricsFrom`** limit who can connect to Riak and its metrics.
- **New clusters get a random Erlang cookie** in the Secret `<cluster>-erlang-cookie`. Keep that Secret. Existing
  clusters keep the cookie they have.
- **`image.digest`** in the chart pins the operator image.

### Fixes

- Changing `spec.storageSize` left the cluster `Failed` for good and blocked every other change.
- Leaving out `spec.storageClassName` did not use the default StorageClass. New clusters only; volumes keep their class.
- A `RiakUser` could wait forever for Riak security to be recorded as enabled.
- `riak-admin` calls were refused over WebSockets and repeated over the deprecated SPDY protocol, because the ClusterRole
  lacked `get` on `pods/exec`.
- The operator is built with Go 1.27 and updated modules. The previous build contained 22 known vulnerabilities that its
  code could reach; none are left. Its image no longer contains `kubectl` or a shell.

### Good to know

- **Going back to 1.2.1** works for clusters created there whose `storageSize` did not change. Delete their NetworkPolicy
  by hand; those with monitoring restart once more. Do not go back with clusters created on 1.3.0: their nodes would restart with another Erlang cookie and lose
  each other.
- **If you run your own CA** as in the examples, set `privateKey.rotationPolicy: Never` on the CA certificate
  ([mTLS](mtls.md)). Otherwise cert-manager can renew the CA with a new key at the same moment as the certificates it signs.
- **Do not lower `spec.size` on a cluster with data.** The operator does not move the data off the removed nodes. The
  documentation said otherwise.
- On Riak 3.4 the metrics exporter stops working once Riak security is on. Fixed since by a
  [rebuilt image](#riak-image-342-rebuilt).

## Operator 1.2.1 / chart 1.2.1

Fixes editing users and buckets on Riak 3.0. No CRD or chart template changes, and no pod template change, so
existing clusters do not restart on upgrade. Verified on OKD 4.22 with the `3.0.16` and `3.2.6` operand images,
both with distribution TLS on.

### Fixes

- **Changing a `RiakUser` or `RiakBucket` failed on Riak 3.0** ([#119](https://github.com/marthydavid/openriak-operator/issues/119)).
  On 3.0 `riak-admin` exits 1 when a command fails and prints Riak's reply on stdout (3.2 exits 0), and the
  operator dropped that reply. Re-running `security add-user` for an existing user or `bucket-type create`
  for an active type then failed instead of being recognised as "already there", so any edit of an existing
  user's grants or a bucket's properties left it `Failed`. The reply is now kept whatever the exit status,
  and 3.0's wording (`This name is already in use`, `User not recognized`) is understood. Errors from
  `riak-admin` now include Riak's reply instead of only `exit status 1`.
- On Riak 3.0 the built-in `default` bucket type cannot be changed (`no_default_update`); a `RiakBucket` that
  sets properties on it now fails with a message saying so. Use a named bucket type.

## Operator 1.2.0 / chart 1.2.0

Rolling updates now wait for Riak's data transfers, the pod termination grace period is longer, and the
Erlang distribution between the nodes can run over mutual TLS. This release changes the `RiakCluster` CRD
(new optional fields, see below) and adds a `PodDisruptionBudget` permission to the chart's RBAC, so
`helm upgrade` applies a new schema; if you manage CRDs yourself, apply `config/crd/bases` from the `v1.2.0`
tag first.

!!! warning "Existing clusters roll once on upgrade"
    The new default `terminationGracePeriodSeconds` (300, was 60) changes the pod template, so each existing
    `RiakCluster` restarts its pods once after the operator is upgraded. The restart runs one pod at a time,
    each only after the previous node is Ready and `riak-admin transfers` is idle.

### Transfer-aware rolling updates ([#108](https://github.com/marthydavid/openriak-operator/issues/108), [#109](https://github.com/marthydavid/openriak-operator/pull/109))

- The operator drives the StatefulSet rollout itself. A template change restarts nothing on its own; the
  operator lowers `rollingUpdate.partition` one ordinal at a time (seed pod last), and only when every pod is
  Ready and a valid ring member and `riak-admin transfers` shows no active or pending transfers. Progress and
  the reason for waiting are reported in the `UpdateInProgress`, `RolloutBlocked` and `RolloutStalled`
  conditions; a stalled rollout keeps waiting and never forces a restart.
- New optional fields: `spec.rollout.{waitForTransfers,paused,stallTimeout}`,
  `spec.terminationGracePeriodSeconds` (default 300, was 60) and `spec.podDisruptionBudget.enabled`
  (default true, `maxUnavailable: 1`).
- Fixed in the same line: an idle node prints an empty `Active Transfers:` header, which the first parser
  version read as busy, so a rollout waited forever (it failed safe, nothing restarted). Only content under
  the header or a `waiting to handoff` line now means busy.

### New: Erlang distribution over mutual TLS

- **Erlang distribution over mutual TLS** ([#113](https://github.com/marthydavid/openriak-operator/issues/113),
  [#114](https://github.com/marthydavid/openriak-operator/pull/114)). The new optional
  **`spec.tls.distribution.enabled`** runs the node-to-node channel (clustering, ring gossip, handoff and the
  `riak-admin` tool) over TLS (`-proto_dist inet_tls`) with mutual authentication. Until now `spec.tls` secured
  only the HTTPS and protobuf listeners and the distribution was plain TCP behind the cookie. The operator
  creates a `<cluster>-dist-tls` ConfigMap with the `ssl_dist_optfile`, mounts it with a cluster-CA-only
  `dist-ca.crt` (`spec.tls.additionalClientCAs` is never trusted by the distribution), and reports
  `status.tlsStatus.distributionReady`. Requires `spec.tls.enabled`. Measured cost and the checks that were run:
  [Distribution TLS test results](dist-tls-test-results.md); how it works and its limits:
  [Erlang distribution over mutual TLS](mtls.md#erlang-distribution-over-mutual-tls).
- **`test/scale -dist-tls`**: runs every cluster of the scale, stress and soak harness with distribution TLS and
  verifies on every node that it runs `inet_tls` and is connected to every peer.

!!! warning "Turning it on or off restarts the cluster into a split"
    A TLS node and a plain node cannot talk to each other, so the rolling update that applies the change leaves
    the cluster split until the last pod restarts. Enable it on a new cluster or in a maintenance window.

### Fixes

- Kubernetes client libraries updated to v0.35.10.
- The cluster `Certificate` was only ever created: its `dnsNames` are now kept in step with the cluster (they
  change when distribution TLS is on and `spec.size` changes).

### Things the live tests found (all fixed in the same change)

- **OTP 24 does not match wildcard SANs.** The distribution client checks the peer against the node's host name,
  always sent as the SNI name, and matches it literally, so the wildcard `*.<cluster>-headless...` never matched
  (`{bad_cert,hostname_check_failed}`) and every node crash-looped. With distribution TLS the certificate now
  lists every pod FQDN.
- **`riak_core_dist_mon` cannot run over TLS.** It calls `inet:setopts/2` on each distribution connection,
  which is a process, not a port, under `inet_tls`; the call raises `function_clause` and the node stops. The
  operator sets `riak_core.enable_dist_mon=false` (the monitor only enlarged TCP socket buffers).

## Operator 1.1.0 / chart 1.1.0

Riak pods can now start on a freshly provisioned volume under a non-root image, and the Riak container is
hardened by default. This release changes the `RiakCluster` CRD (two new optional fields), so
`helm upgrade` applies a new schema; if you manage CRDs yourself, apply `config/crd/bases` from the `v1.1.0`
tag first.

!!! warning "Existing clusters roll once on upgrade"
    The always-on hardening below changes the pod template, so each existing `RiakCluster` restarts its
    pods once (one at a time, as for any StatefulSet change) after the operator is upgraded.

### Fixes

- **Non-root Riak could not write a fresh PVC** ([#105](https://github.com/marthydavid/openriak-operator/issues/105),
  [#106](https://github.com/marthydavid/openriak-operator/pull/106)). On a CSI driver that creates root-owned
  volumes the pod exited during startup. New optional **`spec.podSecurityContext`** (a standard
  `PodSecurityContext`) is applied to the Riak pods; set `fsGroup` (and usually
  `fsGroupChangePolicy: OnRootMismatch`) to the `riak` group of your image. Nothing is defaulted for UID, GID or
  `fsGroup`: they depend on the image and the storage driver, and on OpenShift the SCC assigns them, so leave
  the field unset there. See
  [Pod security and volume ownership](crds/riakcluster.md#pod-security-and-volume-ownership).

### New

- **`spec.readOnlyRootFilesystem`** (default `false`): read-only root filesystem for the Riak container, with
  `emptyDir` volumes for `/etc/riak`, `/var/log/riak`, `/var/run/riak` and `/tmp`, and a read-only,
  unprivileged init container that seeds `/etc/riak` from the image. Enabling it on an existing cluster rolls
  the pods once. Run on OpenShift, k3s and kind as a plain pod; not yet run through the operator with
  `spec.tls`.
- **`hack/verify-fsgroup.sh`** checks a StorageClass with the hardened pod, with and without `fsGroup`, so you
  can verify a platform (AKS, RKE2, ...) yourself.

### Changes you may notice

- Riak pods always get seccomp `RuntimeDefault` (unless you set your own profile in `podSecurityContext`), and
  the Riak container gets `allowPrivilegeEscalation: false` and all capabilities dropped. This is why existing
  clusters roll once. No fixed UID or group is set, so OpenShift's `restricted-v2` SCC keeps working without
  grants.
- Verified: OpenShift/OKD 4 (`restricted-v2`, LVMS), k3s 1.35 and kind 1.37 (`local-path`), and the original
  failure and its `fsGroup` fix on a root-owned volume. **Not run:** AKS (Azure Disk CSI) and RKE2 with a CSI
  storage class; their `fsGroup` guidance rests on platform behaviour.

## Operator 1.0.0 / chart 1.0.0

The first stable release. It adds client certificates from an **external CA**, lets a cluster have more Riak
nodes than Kubernetes nodes, and documents the load and soak tests that the operator has been run against.

!!! warning "First upgrade from an earlier chart: adopt the CRDs"
    From this release the chart renders the CRDs from its templates, so `helm upgrade` updates them (Helm never
    upgraded the old `crds/` directory). CRDs installed by an earlier chart are not owned by the Helm release, so
    the first upgrade must adopt them:

    ```bash
    # Helm 3.17 or later
    helm upgrade openriak-operator oci://ghcr.io/marthydavid/charts/openriak-operator --version 1.0.0 \
      -n openriak-system --take-ownership
    ```

    On older Helm 3, label and annotate the three CRDs for the release first; see the
    [chart README](https://github.com/marthydavid/openriak-operator/blob/main/charts/openriak-operator/README.md#upgrading-from-an-earlier-chart).
    Two CRDs changed in this release (`RiakCluster` and `RiakUser`), so the upgrade applies new schemas. If you
    manage CRDs yourself, set `crds.install=false` and apply `config/crd/bases` from the `v1.0.0` tag first.

    The chart also gains RBAC for Secrets (see below). **Existing clusters are not restarted by the upgrade**:
    `spec.podAntiAffinity` defaults to `Required` (today's behaviour) and TLS clusters without
    `additionalClientCAs` keep the same certificate volume. Setting either one later rolls the pods once.

### New

- **CRDs ship in the chart's templates** ([#97](https://github.com/marthydavid/openriak-operator/pull/97),
  [#96](https://github.com/marthydavid/openriak-operator/issues/96)). `helm upgrade` now updates the CRDs, and
  `helm uninstall` leaves them (and every Riak resource) in place through `helm.sh/resource-policy: keep`.
  Values `crds.install` (default `true`) and `crds.keep` (default `true`); with `crds.keep=false` an uninstall
  deletes the CRDs and everything built on them. CI checks that the chart copy matches `config/crd/bases`.
- **Client certificates from an external CA** ([#70](https://github.com/marthydavid/openriak-operator/pull/70),
  [#69](https://github.com/marthydavid/openriak-operator/issues/69)). `spec.tls.additionalClientCAs` lists extra
  CA certificates (a Secret or ConfigMap key) that Riak trusts next to the cluster CA; the operator merges them
  into `<cluster>-tls-trust` and reports problems in `status.tlsStatus.trustBundleError`. A `RiakUser`'s
  `certificateRef` now takes exactly one of `issuerRef` (cert-manager issues the certificate, as before) or
  `externalSecretName` (you bring the certificate; the operator checks that the common name matches the
  username, the certificate is currently valid, allows client authentication and chains to a trusted CA). New
  RBAC: `get` on Secrets, and `create`/`update` for the trust bundle. Restart the Riak pods after changing the
  trusted CAs: whether a running node re-reads `ca.crt` was not verified. Guide: [mTLS](mtls.md).
- **`spec.podAntiAffinity`** ([#92](https://github.com/marthydavid/openriak-operator/pull/92),
  [#91](https://github.com/marthydavid/openriak-operator/issues/91)): `Required` (default), `Preferred` or
  `None`, so a 5-node cluster can run on a 3-node Kubernetes cluster. With `Preferred` or `None`, losing one
  Kubernetes node can take out more than one replica: for test and small clusters, not production.
- **Soak test** (`test/scale -soak`, `make soak-test`): holds a constant load on one TLS cluster for hours,
  watches for OOM kills, restarts, memory, disk and client throughput, scales memory or nodes when needed, and
  saves its time series for charts. See [Soak test results](soak-test-results.md).
- **Basho Bench against an mTLS cluster**: a published image (`ghcr.io/marthydavid/basho-bench`), the TLS fix
  its protobuf driver needs, and a run shaped like the soak test. See [Basho Bench](basho-bench.md).

### Changes you may notice

- Go 1.25, controller-runtime v0.23.3, Kubernetes client libraries 0.35.9 (OpenShift/OKD 4.22 runs
  Kubernetes 1.35, 4.21 runs 1.34), golangci-lint v2.
- The operator and Riak 3.0 fixes of 0.0.12 are included (the `3.0.16` image has a `riak-admin` wrapper).

### Tests

What this release was checked with, and what it was not.

| Test | Result |
|---|---|
| Unit and envtest (real etcd and kube-apiserver 1.35) | 95 controller specs and 160 further Go test cases pass |
| Coverage | `internal/controller` 91.8 %, `internal/riak` 97.2 % of statements (target 85 %) |
| Lifecycle | scale up 3 to 5 nodes (only the new nodes are joined, one plan and commit), bucket add, update and delete, user add and delete |
| Static checks | golangci-lint v2.14.0 0 issues, `helm lint` clean |
| e2e on kind | passes in CI on every pull request |
| Scale test on OKD 4.22, Riak `3.0`, `3.2` and `3.4` | a 3-node TLS cluster with 3 users and 3 buckets is Ready in 1m37s to 1m41s, users and buckets in under 2 minutes, and Riak holds exactly what the CRs declare on every node (51 facts); no operator restarts |
| Soak, 4 hours on OKD | 600 ops/s of 128 KiB objects, 10 mTLS users: average 595.8 ops/s (99.3 % of target), 8,579,991 operations, 200 read timeouts (0.0023 %), no OOM kill, no restart, no lost or corrupt value. [Details](soak-test-results.md) |
| Basho Bench, 28 minutes, soak constraints | mTLS authentication works; the run reached 175 ops/s of the 600 target (29 %) with 0.52 % timeouts and no restart. The cause of the lower throughput is not established. [Details](basho-bench.md) |

Not covered: AKS and OpenShift 4.21 were not run, so their support rests on the Kubernetes client-library
version, not on a test. The scale test used the operator build of the previous release candidate, not the
`1.0.0` image itself. The soak test ran on Riak 3.2.6 only.

## Operator 0.0.12 / chart 0.1.10

Moves the operator to **Go 1.25, controller-runtime v0.23 and Kubernetes client libraries 0.35**, so it matches
OpenShift/OKD 4.22 (Kubernetes 1.35) exactly and stays within one minor version of OpenShift 4.21 (1.34) and
AKS (1.34 and later). It also fixes Riak 3.0 clusters never becoming Ready. No behaviour change for existing
clusters; a plain `helm upgrade` is enough.

### Fixes

- **Riak 3.0 clusters never left `Creating`.** The `3.0.16` operand image has no `riak-admin` script (in Riak
  3.0 the admin CLI is `riak admin ...`), so the entrypoint readiness check never succeeded and pods restarted
  every 120 seconds, and the operator's `riak-admin` calls could not run either. The image now ships a
  `riak-admin` wrapper where the RPM lacks one ([#64](https://github.com/marthydavid/openriak-operator/pull/64)).
  The existing `3.0.16` tag was rebuilt: pin it by digest or set `spec.imagePullPolicy: Always` to pick it up.

### Changes you may notice

- **Platform support is verified on the new stack**: the scale test (3-node cluster, users and buckets, verified
  against Riak on every node) passes on OKD 4.22 for the `3.0`, `3.2` and `3.4` operand images with this release.
- The CRDs were regenerated with controller-gen v0.20.1; the schema is unchanged apart from a reworded
  field description.
- Build and development: the module requires Go 1.25, golangci-lint moved to v2, envtest uses Kubernetes 1.35.
  New lifecycle tests cover scaling a cluster up and adding and deleting buckets and users
  ([#68](https://github.com/marthydavid/openriak-operator/pull/68)).
- The README roadmap no longer lists Riak search integration.

## Operator 0.0.11 / chart 0.1.9

Fixes an intermittent **Riak crash-loop on first start**, and stops the Riak pod anti-affinity from keeping
unrelated pods off your nodes. **Upgrading restarts every existing RiakCluster once** (see below).

!!! warning "Upgrading rolls every RiakCluster once"
    The Riak pod anti-affinity is part of the StatefulSet pod template, so changing it makes every
    existing cluster restart its pods **one at a time** (StatefulSet rolling update, highest ordinal first,
    so the seed node `<cluster>-0` goes last) when the operator is upgraded. Restarted pods keep their data
    volumes and rejoin the ring. On OpenShift (3-node clusters under constant client load) this took about
    80 seconds per cluster, the rings stayed complete, no container crashed and a final read-back of every
    written key found nothing lost or corrupt. Reads that arrive while a node is restarting can return a
    value that is briefly missing or stale: that is Riak's normal behavior under node loss with the default
    quorum settings. Plan the upgrade for a quiet period if a cluster is sensitive to a node restart
    ([#58](https://github.com/marthydavid/openriak-operator/issues/58)). No CRD changes: a plain
    `helm upgrade` is enough.

!!! note "Pick up the rebuilt Riak image"
    The entrypoint fix below ships in the Riak image, and the existing tags (`3.0.16`, `3.2.6`, `3.4.0`) were
    rebuilt with it. A pod only gets it when it pulls the image: with the default `imagePullPolicy:
    IfNotPresent` a node that already has `3.2.6` cached keeps using the old one. Pin the image by digest, or
    set `spec.imagePullPolicy: Always`, and let the pods restart.

### Fixes

- **A Riak node could name itself after its short host name and then crash-loop forever**
  ([#59](https://github.com/marthydavid/openriak-operator/issues/59)). The kubelet rewrites a pod's
  `/etc/hosts` each time it creates another container of the pod, and with `spec.monitoring` the
  `metrics-exporter` sidecar is created right after the `riak` container starts. The entrypoint read the
  file once, could see it empty, fell back to `riak@<pod>`, and the ring that node then persisted on its
  volume under that name made every later start (under the real name) crash with
  `riak_core_capability ... orddict:fetch`. The entrypoint now retries the lookup, falls back to the pod's name
  in the headless Service and the DNS search domain, and **refuses to start** rather than use a short name.
  Before starting it checks that the persisted ring lists this node: a one-member ring of another name is moved
  aside to `ring.stale-<time>` (the vnode data is kept and Riak starts a fresh ring under the right name), and a
  ring with several members is refused with recovery instructions. The logs of the last five failed starts are
  kept under `/var/lib/riak/crash-logs/` and printed on the next start, so the first failure is no longer
  overwritten. See [Troubleshooting](troubleshooting.md).
- **`riak-admin` answers "Node ... is not responding to pings" with exit status 0**, and the operator took
  that for success (for example an empty member list). It is now treated as a failure, so these problems
  surface instead of passing silently.
- **Riak pods no longer keep unrelated pods off their nodes**
  ([#58](https://github.com/marthydavid/openriak-operator/issues/58)). The required anti-affinity selected
  every pod labelled `cluster=<name>`; it now selects only Riak pods (`app=riak,cluster=<name>`). Clusters
  created by older operators keep the old selector until they roll, which this upgrade does.

### Changes you may notice

- When you run `riak-admin` by hand in a pod, set `VMARGS_PATH` to the newest generated `vm.args`; a bare
  `riak-admin` reports "not responding to pings" even on a healthy node. The README and the troubleshooting page
  show the command.

### Test tooling and docs

- `test/scale` has a `-stress` option and ships an example application (`examples/stressapp`, a stdlib-only
  Python client speaking the Riak protocol over mTLS). It checks the clients' results and Riak's own metrics
  against each other, and that nothing restarted. See [Stress-testing Riak](scaling.md#stress-testing-riak)
  and [Scale test results](scale-test-results.md) ([#60](https://github.com/marthydavid/openriak-operator/pull/60)).
- New [Test environment](test-environment.md) page describing the cluster the scale tests run on.

### Images

| Image | Tag |
|---|---|
| Operator | `ghcr.io/marthydavid/openriak-operator:0.0.11` |
| Helm chart | `oci://ghcr.io/marthydavid/charts/openriak-operator` `0.1.9` |
| Riak KV | `ghcr.io/marthydavid/riak:3.0.16`, `3.2.6`, `3.4.0` (rebuilt with the new entrypoint) |

## Operator 0.0.10 / chart 0.1.8

Fixes the operator being **OOMKilled** at its old default memory limit, and adds a choice of Prometheus
scrape object, metrics about the operator's own view of your fleet, and ready-made alerts and a Grafana
dashboard.

!!! warning "Upgrade the CRDs first"
    This release adds fields to the RiakCluster CRD (`spec.monitoring.scrapeKind`,
    `spec.monitoring.metricsConfig`, and new `status.monitoringStatus` fields). Helm does not upgrade
    CRDs shipped in a chart's `crds/` directory, so apply them before upgrading the operator:

    ```bash
    kubectl apply --server-side -f charts/openriak-operator/crds/
    ```

### Fixes

- **The operator is no longer OOMKilled at its default memory limit.** With the old 128Mi limit the
  operator crash-looped (`OOMKilled`) while resyncing a small fleet (3 clusters, 9 nodes, 60 users, 60
  buckets; it peaks around 180Mi right after a start), which stalled every cluster. The default is now a
  **512Mi limit and a 128Mi request**, in both the kustomize manifest and the Helm chart. If you set
  `resources` in your Helm values, check that the limit is not still 128Mi
  ([#48](https://github.com/marthydavid/openriak-operator/issues/48)).

### New

- **Choose what Prometheus scrapes: `spec.monitoring.scrapeKind`** (`PodMonitor` is the new default,
  `ServiceMonitor`, or `None` to bring your own). The operator creates the selected kind and removes the
  other, so a cluster is never scraped twice. `status.monitoringStatus` reports `scrapeKind` and
  `scrapeObjectReady`. See [Choosing the scrape object](operator-configuration.md#choosing-the-scrape-object)
  ([#52](https://github.com/marthydavid/openriak-operator/pull/52)).
- **Custom exporter rules: `spec.monitoring.metricsConfig.configMapKeyRef`** replaces the built-in
  metric mapping with your own `json_exporter` rules. A missing ConfigMap or key fails the reconcile with
  a clear error instead of leaving pods stuck on a volume mount.
- **Operator metrics on `/metrics`:** `openriak_riakcluster_phase`, `openriak_riakcluster_nodes{state}`,
  `openriak_riakcluster_monitoring_ready`, `openriak_riakcluster_tls_ready`, plus buckets and users
  aggregated by namespace, cluster and phase (`openriak_riakbuckets`, `openriak_riakusers`,
  `openriak_riakuser_certificates`), and a fleet-wide `openriak_resources{kind,phase}`. They are computed from the operator's cache on each scrape, so there
  are no stale series ([#51](https://github.com/marthydavid/openriak-operator/pull/51)).
- **Metrics examples and a Grafana dashboard:** a `PodMonitor`, a `PrometheusRule` with alerts and a
  dashboard in `examples/metrics/`, described in [Metrics examples](metrics-examples.md). The Helm chart
  can ship the dashboard as a ConfigMap for Grafana's sidecar with `dashboard.enabled: true`
  ([#50](https://github.com/marthydavid/openriak-operator/pull/50)).

### Changes you may notice

- **Monitored clusters move from a `ServiceMonitor` to a `PodMonitor`** on the first reconcile after the
  operator upgrade, because `PodMonitor` is the new default. To keep the `ServiceMonitor`, set
  `spec.monitoring.scrapeKind: ServiceMonitor`. `status.monitoringStatus.serviceMonitorReady` is
  deprecated; it is still set for the `ServiceMonitor` kind.
- The operator needs permission on `podmonitors.monitoring.coreos.com`. The chart and the kustomize
  manifests include it; if you manage RBAC yourself, add it.

### Images

| Image | Tag |
|---|---|
| Operator | `ghcr.io/marthydavid/openriak-operator:0.0.10` |
| Helm chart | `oci://ghcr.io/marthydavid/charts/openriak-operator` `0.1.8` |

The Riak image is unchanged (`ghcr.io/marthydavid/riak:3.2.6`).

### Test tooling

- `test/scale` now checks the Riak metrics after a real write on every cluster (counters on the node
  that took it, and replication across the vnodes), and **fails the run if the operator restarts or is
  OOMKilled**. Results and the cluster they ran on: [Scale test results](scale-test-results.md),
  [Test environment](test-environment.md).

## Operator 0.0.9 / chart 0.1.7

Fixes Prometheus scraping: with `spec.monitoring.enabled`, Prometheus showed **0 targets** even
though the exporter sidecar was running.

### Fixes

- **The ServiceMonitor now selects a Service.** It matches `app=riak,cluster=<name>`, but the
  operator created its Services without labels, so nothing matched. The client Service now carries
  those labels. The headless Service stays unlabelled so each pod is scraped only once
  ([#42](https://github.com/marthydavid/openriak-operator/issues/42)). Existing clusters pick the
  labels up on the next reconcile after the operator is upgraded; no CRD change is needed.

### Changes you may notice

- The [scale test](scaling.md#verifying-riak-metrics) gained `-monitoring`
  (`make scale-test MONITORING=true`): it enables monitoring on every cluster and verifies the
  `riak_*` metrics on every node, and that the ServiceMonitor selects a Service.
- Releases are now described in a `release` skill (`.claude/skills/release`).

## Operator 0.0.8 / chart 0.1.6

Multi-node clusters now actually form, and what Riak holds is kept equal to what the custom
resources declare. This release comes out of the [scale test](scale-test-results.md), which now
verifies Riak itself on every node instead of trusting `status`.

### Fixes

- **Multi-node clusters form a ring.** Previously `size: 3` produced three pods that each formed a
  one-member ring while the cluster reported `Ready 3/3`. The operator now joins the nodes and
  only reports `Ready` once every node is a valid ring member (condition reason `FormingCluster`
  until then). See [Multi-node clusters](crds/riakcluster.md#multi-node-clusters).
- **Riak pods no longer crash-loop.** The Riak entrypoint waited for `riak ping`, which never
  succeeds in the image, and exited with code 1 after about 2m17s. The probes only checked TCP,
  so pods looked healthy until then.
- **Failed `riak-admin` commands are no longer treated as success.** `riak-admin` exits 0 even
  when a command fails and reports the error in its reply. The operator now reads the reply.
  Editing a RiakBucket (for example `n_val` or `allow_mult`) now reaches Riak: existing bucket
  types are changed with `bucket-type update`.
- **Grants follow the spec.** Grants removed from a RiakUser are revoked in Riak (an empty list
  revokes everything).
- **Deleting a RiakUser deletes the Riak user** (best effort, and abandoned after two minutes
  if the cluster cannot be reached, so it never blocks deletion).

### Changes you may notice

- The Riak image's default `ring_size` is now **128** (was 64). It only applies to clusters you
  create from now on; `ring_size` cannot be changed on an existing cluster.
- Riak nodes are named by their pod FQDN. If you run `riak-admin` by hand, set `VMARGS_PATH` as
  shown under [Multi-node clusters](crds/riakcluster.md#multi-node-clusters).
- Pods of a multi-node cluster need the rebuilt `ghcr.io/marthydavid/riak:3.2.6` image; roll your
  clusters after pulling it.

### Images

| Image | Tag |
|---|---|
| Operator | `ghcr.io/marthydavid/openriak-operator:0.0.8` |
| Riak KV 3.2 | `ghcr.io/marthydavid/riak:3.2.6` (rebuilt) |
| Helm chart | `oci://ghcr.io/marthydavid/charts/openriak-operator` `0.1.6` |

### Test tooling

- `test/scale` verifies Riak against the CRs on every node: ring membership and balance, bucket
  types and properties, users and certificate sources, and exact grants. It also supports
  `-verify-only`, `-mutate` and `-delete-users-every`, and requires `-ring-size` of at least 128.
