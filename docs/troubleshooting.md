# Troubleshooting

On OpenShift replace `kubectl` with `oc`.

## First look

```bash
kubectl get riakclusters,riakusers,riakbuckets
kubectl describe riakcluster <name>
kubectl -n <operator-namespace> logs deploy/<operator-deployment>
```

The `PHASE` and `READY` columns come from `status`; the `Ready` condition's message says why not.

## Cluster

| Symptom | Cause / fix |
|---------|-------------|
| Pods `Pending`, "didn't match pod anti-affinity" | Fewer schedulable nodes than `spec.size`: by default each Riak node needs its own Kubernetes node. Reduce size, add nodes, or on a test cluster set `spec.podAntiAffinity: Preferred` ([details](crds/riakcluster.md#running-more-riak-nodes-than-kubernetes-nodes)) |
| Your own pod in the same namespace stays `Pending` with "didn't satisfy existing pods anti-affinity rules" | Clusters created by operator versions before 0.0.11 select pods by `cluster=<riak cluster name>` alone, so any pod with that label is repelled from nodes hosting a Riak node. Upgrade the operator (the cluster rolls once and gets the narrower `app=riak,cluster=<name>` selector), or use another label key, e.g. `riak-target` |
| After an OOM kill, a node failure or a forced pod deletion, reads miss recently written keys, handoffs never finish and the log repeats `failed to store handoff obj: {error,locked}` | Operand images built before 24 December 2026 believed the Bitcask lock files of the killed Riak. The data is still on the volume. Get an image that has the fix: `3.2.6` and `3.0.16` were rebuilt under the same tags, so [pin the new one by digest](release-notes.md#get-the-rebuilt-riak-images). Or for each affected node delete the lock files that are older than its container (`/var/lib/riak/bitcask/*/bitcask.write.lock`) and then restart the pod; the restart is needed for the data to be loaded |
| The `riak_*` metrics stop after the first `RiakUser` on Riak 3.4, and the exporter answers 503 | Riak 3.4 refuses `/stats` over plain HTTP once Riak security is on. The current `riak:3.4.2` image answers the exporter; its first build and other Riak 3.4 packages do not. [Pin the current build by digest](release-notes.md#riak-image-342-rebuilt) |
| Pods `Pending`, unbound PVC | StorageClass missing or cannot provision. `kubectl get pvc`; set `storageClassName` or use `ephemeralStorage: true` for tests |
| A rolling update is stuck on one node (`RolloutBlocked` / `RolloutStalled` condition) | The operator restarts the next node only when every node is a valid ring member and no handoff or ownership transfer is running. Read the condition message; on a pod run `riak-admin transfers` and `riak-admin member-status`. Raise `riakConfig.transfer_limit` to move data faster, wait, or as a last resort set `spec.rollout.waitForTransfers: false` ([details](crds/riakcluster.md#rolling-updates)) |
| A rolling update waits with the reason `EvictionRefused` | A PodDisruptionBudget does not let the pod go: a node drain is running, or a budget of your own covers the Riak pods as well. Kubernetes evicts no pod that has two budgets: remove yours, or turn off the operator's with `spec.podDisruptionBudget.enabled: false` |
| One node does not start after a change (wrong image, invalid `riakConfig`, ...) | Correct the `RiakCluster`. Once the pod has not been Ready for five minutes, the operator replaces it; the other nodes keep running ([details](crds/riakcluster.md#rolling-updates)) |
| `Permission denied` on `/var/lib/riak/sys.config` with a durable cluster (AKS, RKE2, vanilla) | The fresh PVC is not writable by the non-root Riak user. Set `spec.podSecurityContext.fsGroup` ([details](crds/riakcluster.md#pod-security-and-volume-ownership)); on OpenShift leave it unset |
| `CrashLoopBackOff` on OpenShift, permission denied on `/etc/riak` | Custom operand image without group-0 writable dirs — see [OpenShift](platforms/openshift.md#security-context-constraints) |
| `ImagePullBackOff` | Registry access; on mirrored clusters pin by digest ([Image mirrors](platforms/openshift.md#image-mirrors)) |
| A freshly pushed `pr-<N>` or `latest` operator tag still runs old code on a mirrored cluster | A registry mirror (for example a Nexus proxy) caches tags and can serve a stale one. Compare `kubectl get pod -o jsonpath='{.status.containerStatuses[0].imageID}'` with the digest the registry reports for the tag, and deploy by digest |
| Certificates created but no TLS volume | `spec.tls.enabled` must be `true` |
| With `spec.tls.distribution.enabled` every node crash-loops and the log shows `TLS server: ... CLIENT ALERT: Fatal - Handshake Failure` | The client side says why: run a throwaway Erlang VM in the pod, or read the node's `console.log`, for `{bad_cert,hostname_check_failed}`. The distribution client matches the node's FQDN literally (OTP 24 ignores wildcard SANs), so the certificate must list that pod. Check `kubectl get certificate <cluster>-tls -o jsonpath='{.spec.dnsNames}'` has `<cluster>-<n>.<cluster>-headless.<ns>.svc.cluster.local` for every pod, and that the Secret behind it was reissued (the pod reads it at start) |
| Node exits shortly after "Riak is ready" with `riak_core_dist_mon terminating ... prim_inet:setopts` | `riak_core_dist_mon` cannot run on a TLS distribution connection. The operator disables it with `-riak_core enable_dist_mon false` in the `ERL_AFLAGS` it sets on the Riak container; if you changed that variable on the StatefulSet by hand, restore the operator's value |
| Phase flaps between Ready and Creating | Check pod restarts and exec errors in the operator log; see [Scaling](scaling.md) |
| Changing `ephemeralStorage` is rejected | Storage mode is immutable; recreate the cluster |
| A node crash-loops with `{function_clause,[{orddict,fetch,['riak@<pod>...',[]]}` from `riak_core_capability`, often next to `Hostname <pod> is illegal` | The ring on the node's volume belongs to another node name: the node once started under a short name (`riak@<pod>`) and later under its FQDN ([#59](https://github.com/marthydavid/openriak-operator/issues/59)). Older operand images could pick the short name on a pod's first start when they read `/etc/hosts` while the kubelet was rewriting it for the metrics sidecar. Fixed operand images retry that read and never start under a short name, and on start move a standalone ring of another name aside (keeping the data). A ring that has other members is refused with instructions instead; replace the node (`riak-admin cluster force-replace`) or delete its PVC and pod |
| Pod stays in `CrashLoopBackOff` with `cannot determine this pod's FQDN` | Neither `/etc/hosts` nor `/etc/resolv.conf` gave the pod's DNS name; the node refuses to start under a short name. The log prints both files |
| Running `riak-admin` inside a pod prints `Node riak@<pod> is not responding to pings` although Riak is clearly running | A bare `riak-admin` addresses the short name; the node runs under its FQDN. Use the `VMARGS_PATH` form in [Debug commands](#debug-commands) |
| Operator logs `member-status on seed ...: Node riak@<name> is not responding to pings` | riak-admin cannot reach the node under that name: the node is down, still starting, or runs under another name (check the first line of the pod log, `Starting Riak node: ...`) |
| The previous failure's log was overwritten by later restarts | The operand keeps the logs of its last failed runs on the data volume: `kubectl exec <pod> -c riak -- ls /var/lib/riak/crash-logs` (each run has a `reason` file, the Riak logs and a gzipped crash dump) |

## RiakUser

| Symptom | Cause / fix |
|---------|-------------|
| Waits, never starts | Cluster not `Ready` yet — the user retries automatically |
| `Ready` but `Cert` column is `false` | Read `status.certificateError`. cert-manager users: `kubectl describe certificate <riakuser>-client-tls`. External-CA users: the error names the problem (CN, usage, expiry, untrusted CA) |
| `certificate verify failed` | The user certificate must chain to a CA the cluster trusts: the same CA as the cluster issuer, or one listed in `spec.tls.additionalClientCAs` |
| Auth fails with a valid cert | CN must equal `spec.username`: inspect the cert with `openssl x509 -noout -subject` |

More in [mTLS authentication](mtls.md#troubleshooting).

## RiakBucket

| Symptom | Cause / fix |
|---------|-------------|
| `Failed` with an `error` | `kubectl get riakbucket <name> -o jsonpath='{.status.error}'` |
| Property ignored | Typed fields (`nVal`, `allowMulti`, …) override the same key in `properties`; `status.properties` shows what was sent |

## Debug commands

Riak nodes are named after the pod FQDN, which a bare `riak-admin` does not know: on its own it
addresses `riak@<pod>` and answers `Node riak@<pod> is not responding to pings` even for a healthy
node. Point it at the node's generated `vm.args`, as the operator does:

```bash
ra() { kubectl exec "$1" -c riak -- sh -c \
  'VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args | tail -1) exec riak-admin "$@"' riak-admin "${@:2}"; }

ra <cluster>-0 member-status
ra <cluster>-0 ring-status
ra <cluster>-0 security print-users
ra <cluster>-0 bucket-type list
```

## Load and soak tests

What the [soak test](scaling.md#soak-test-a-constant-load-for-hours) and the load clients show, and what it usually means:

| Symptom | Cause / fix |
|---------|-------------|
| Load clients stay `Pending`, `0/3 nodes are available: 3 Insufficient cpu` | The nodes' *requested* CPU is full, not their usage. Lower `-soak-cpu` / `-soak-client-cpu` (they are requests; there is no CPU limit), or free reservations from idle platform add-ons. `kubectl describe nodes` shows the requested totals |
| Throughput stops at a ceiling, p99 latency climbs, and neither Riak nor the clients are busy (CPU low) | The network. With `n_val` 3 each operation moves about 1.04 x the object size through every node's NIC; on 1 GbE that is about 90 MB/s per direction per node. Adding connections or Riak nodes does not help; use smaller objects, a lower rate, or faster links. See [Sizing a load for your network](scaling.md#sizing-a-load-for-your-network) and check `/sys/class/net/<nic>/speed` |
| `pr_val_unsatisfied` / `pw_val_unsatisfied` errors for a minute or two while a node restarts | With `pr`/`pw` 2 and only 3 nodes some partitions have a single live primary during the restart. Expected on 3 nodes; the soak report leaves restart windows out of its steady-state check |
| `TimeoutError: The read operation timed out` under heavy load | The cluster is saturated (see the ceiling above), not broken. A timed-out *write* may still have reached Riak: the client counts that as `landed`, not as corruption |
| Report says `stale` or `ahead` | `stale` is an older version than was acknowledged (a lost update); `ahead` is a newer version nobody can account for. Both fail the run. `corrupt` means wrong bytes. Check the client logs in the saved `logs/` and Riak's `error.log` |
| A scale-out to a 4th node stays `Pending`, `didn't match pod anti-affinity rules` | Default `Required` anti-affinity: one Riak node per Kubernetes node. See [Running more Riak nodes than Kubernetes nodes](crds/riakcluster.md#running-more-riak-nodes-than-kubernetes-nodes) |
| `df` in the pod shows far more used space than the clients wrote, then drops | bitcask keeps overwritten data until it merges, and (probably) XFS preallocates blocks past the end of growing files. Compare `du --apparent-size` with `du` and `df`; the soak chart shows the merge sawtooth |
| The run stops early with `a data volume reached 9x%` | The `-soak-max-disk` safeguard: big objects can fill a volume within minutes. Raise `-soak-storage`, lower the rate or object size, or shrink `-soak-keyspace` |
