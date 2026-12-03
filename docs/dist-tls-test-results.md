# Distribution TLS test results

What it costs, and what it takes, to run the Erlang distribution over mutual TLS
(`spec.tls.distribution.enabled`, added in [PR #114](https://github.com/marthydavid/openriak-operator/pull/114), issue [#113](https://github.com/marthydavid/openriak-operator/issues/113)). Every suite that has been
run on the test OKD cluster ([Test environment](test-environment.md)) was run twice against the same operator
build: once with the distribution in plain TCP (the default) and once over TLS. All correctness checks
passed in both modes; the differences are in speed and are small except for how long users take to become
Ready.

!!! success "Verdict"
    With distribution TLS on, Riak clusters form, serve load and verify against their CRs exactly as without
    it: **0 errors, 0 lost and 0 corrupt values** in the stress test, Riak matched the CRs on every node at
    every stage, no Riak pod and not the operator restarted. The price is **roughly 18-42 % longer
    convergence** (the `riak-admin` calls the operator makes now do a TLS handshake each), **about 6 %
    lower stress throughput with 21-27 % higher p95 and 7-10 % higher p99 latency**, and no measurable difference in the Basho Bench
    run. The 4-hour soak passed in both modes with no lost or corrupt data and 1.4 % lower average
    throughput with TLS and about 30 % higher median latency (+11-15 ms), but the TLS run had 13 short windows of 3-12 s p99 that the plain run did not. These
    are single runs on a shared cluster, so treat differences of a few percent as noise.

## Change per metric

How the TLS run differs from the plain run, as a percentage of the plain value. Green is better, red is
worse, grey is inside a 5 % noise band.

![Change per metric](assets/dist-tls/diff-light.svg#only-light)
![Change per metric](assets/dist-tls/diff-dark.svg#only-dark)

## What was run

| Suite | Plain distribution | Distribution over TLS |
|-------|--------------------|-----------------------|
| Scale test: 3 clusters x 3 nodes, 60 users, 60 buckets, mutate and delete stages, monitoring | passed | passed |
| Scale test, both certificate patterns (3 cert-manager and 3 external-CA users per cluster) | passed | passed |
| Stress test: 2 clients x 16 threads per cluster, 90 s, metrics cross-check | passed | passed |
| Basho Bench: 10 mTLS clients, 128 KiB objects, 28 minutes | 232 ops/s, not at target | 225 ops/s, not at target |
| Soak: 600 ops/s of 128 KiB objects, 4 h | passed | passed, see [Soak](#soak) |
| fsgroup check on `lvms-vg1` (OpenShift) | passed | not affected (no operator involved) |
| Offline: stress client (22 tests), soak report (12 tests), operator unit tests and envtest suite | passed | passed |

The TLS runs use `test/scale -dist-tls`, which in addition to the usual checks verifies on every node that
the Erlang VM runs `inet_tls` and is connected to every other node (`DIST-TLS OK`).

| | |
|---|---|
| Operator | PR [#114](https://github.com/marthydavid/openriak-operator/pull/114), image pinned by digest (see [Troubleshooting](troubleshooting.md)) |
| Riak | `ghcr.io/marthydavid/riak:3.2.6` (Erlang/OTP 24), `ring_size` 128 |
| Cluster | OKD 4.22, 3 schedulable control-plane nodes, 1 GbE, LVM Storage `lvms-vg1`, shared with other workloads |
| Method | one run per suite and mode, plain and TLS back to back on the same day, harness defaults otherwise |

## Convergence

![Convergence time](assets/dist-tls/scale-light.svg#only-light)
![Convergence time](assets/dist-tls/scale-dark.svg#only-dark)

| Time until Ready | Plain | TLS | Change |
|------------------|-------|-----|--------|
| 3 RiakClusters (9 nodes, rings formed) | 1m48s | 2m07s | +17.6 % |
| 60 RiakBuckets | 2m48s | 3m34s | +27.4 % |
| 60 RiakUsers (whole scenario) | 4m50s | 6m51s | +41.7 % |
| Both certificate patterns, all Ready | 2m42s | 3m17s | +21.6 % |

Users are the slow part in both modes, and the one that grows most. The operator creates each user with
several `riak-admin` calls over `kubectl exec`, and every `riak-admin` starts an Erlang VM that joins the
distribution as a hidden node; with TLS each of those does a handshake with the node. That is the likely
cause, it was not isolated. The direction is the same in all four rows, so the cost looks real, but there is
one run per cell.

## Stress

![Stress test](assets/dist-tls/stress-light.svg#only-light)
![Stress test](assets/dist-tls/stress-dark.svg#only-dark)

| Mean over 3 clusters | Plain | TLS | Change |
|----------------------|-------|-----|--------|
| Throughput (ops/s) | 5,384 | 5,048 | -6.2 % |
| Put p50 / p95 / p99 (ms) | 4.6 / 21.3 / 47.2 | 4.7 / 25.7 / 50.4 | +2 % / +21 % / +7 % |
| Get p50 / p95 / p99 (ms) | 2.8 / 16.1 / 38.9 | 3.0 / 20.4 / 42.7 | +7 % / +27 % / +10 % |
| Errors, lost, corrupt | 0, 0, 0 | 0, 0, 0 | |

Per cluster the throughput was 5,491 / 5,511 / 5,151 ops/s plain and 5,544 / 4,187 / 5,414 ops/s with TLS: two
of the three TLS clusters were within 1 % of plain, the third was 24 % lower, which accounts for most of the
mean difference. In both modes Riak's own counters matched the clients' (`node_puts` exactly equal to the
writes, `node_gets` to the reads, `vnode_puts` at least a write quorum).

## Basho Bench

![Basho Bench](assets/dist-tls/bench-light.svg#only-light)
![Basho Bench](assets/dist-tls/bench-dark.svg#only-dark)

The [soak-shaped Basho Bench run](basho-bench.md) (600 ops/s targeted, closed loop). It does not reach its
target in either mode, as in the [earlier run](basho-bench.md#results); the harness verdict stays "not
passed" for both. Plain distribution: 232 ops/s, p99 1.68 s, 0.37 % errors. Over TLS: 225 ops/s, p99 1.71 s (the load tool reports only p99 per window),
0.13 % errors. Neither run had an OOM kill or a restart. The load generator is the limit here, not the
distribution, so this run says only that TLS did not make it worse.

## Soak

![Soak test](assets/dist-tls/soak-light.svg#only-light)
![Soak test](assets/dist-tls/soak-dark.svg#only-dark)

Both soaks ran back to back on the same day with the same parameters: 600 ops/s of 128 KiB objects against 3
nodes for 4 h 12 min, 10 mTLS clients. **Both passed** (`SOAK OK`): 0 lost, 0 corrupt, 0 stale, about 480,000
keys read back clean, no OOM kill, no restart, and Riak matched the CRs on every node afterwards.

| | Plain | TLS | Change |
|---|---|---|---|
| Operations | 8.40 M | 8.28 M | |
| Average throughput (target 600 ops/s) | 583.4 | 575.1 | -1.4 % |
| Put p50 / p95 / p99 (ms) | 49.1 / 542 / 831 | 63.9 / 647 / 826 | +30 % / +19 % / -1 % |
| Get p50 / p95 / p99 (ms) | 38.0 / 457 / 711 | 49.1 / 617 / 758 | +29 % / +35 % / +7 % |
| Median of the 30 s p99 windows | 808 ms | 842 ms | +4.3 % |
| Windows at p99 above 3 s | 0 | 13 (worst 11.8 s) | |
| Lowest throughput window | 522 ops/s | 287 ops/s | |
| Errors (client read timeouts) | 495 (0.006 %) | 32 (0.0004 %) | |
| Peak Riak memory | 2.16 GiB | 1.86 GiB | |

Over the whole run TLS cost little throughput (1.4 %) but it is visible in the body of the latency
distribution, not only in the tail: median put and get latency are about 30 % higher (+15 ms and +11 ms),
p95 is 19-35 % higher, and p99 is within a few percent. The same shape shows in the stress run (p50 +2-7 %,
p95 +21-27 %, p99 +7-10 %). Both runs sagged in the same way, from about 590 ops/s in the first hour to 567 in the last as
the data volumes filled to 80 GiB per node. The difference is in the tail: the TLS run had 13 sampling windows
(30 s each, spread over the run, none with a restart or a node down) where p99 was 3-12 s and throughput fell to
290-540 ops/s, and the plain run had none. The plain run instead had about 15 times more client read timeouts.
The cause of the TLS excursions was not found; a single run per mode cannot say whether they belong to TLS or
to the shared cluster. Per-pod data volume and memory were alike in both runs.

!!! warning "The first attempt"
    A first 4-hour run was cut short at 2 h 07 min by a platform event, not by the operator or TLS: a new
    rendered MachineConfig made the Machine Config Operator reboot the three control-plane nodes (which also
    host the Riak pods and the load clients). Until then it ran clean at 590-600 ops/s with 0.00 % errors.
    It is not counted; the run above was repeated from scratch.

## What the tests found

The first live run of distribution TLS failed, and the unit tests had not caught it. Both causes are fixed in
the change and described in the guide that ships with the feature (PR #114):

1. **`hostname_check_failed`.** The distribution client verifies the peer against the node's host name, always
   sent as the SNI name, and OTP 24 matches SANs literally, so the cluster certificate's wildcard never
   matched. Every node crash-looped with `Handshake Failure`. The certificate now lists every pod FQDN, and
   the operator keeps its `dnsNames` in step with `spec.size`.
2. **`riak_core_dist_mon` crash.** After the handshakes worked, `riak_core_dist_mon` raised `function_clause`
   from `inet:setopts/2` (a TLS distribution connection is a process, not a port) and the node stopped. The
   operator sets `riak_core.enable_dist_mon=false`; the monitor only enlarged TCP socket buffers.

A third finding is about the test setup, not the operator: the cluster's registry mirror served an **older
operator image** for a tag that had just been rebuilt, so one run exercised stale code. The operator is now
deployed by digest.

## Reproduce

```bash
# TLS runs: add -dist-tls to any scale, stress or soak run; plain runs: leave it out
go run ./test/scale -clusters 3 -users 20 -buckets 20 -replicas 3 -ring-size 128 -monitoring -dist-tls \
  -operator-namespace openriak-system -storage-class lvms-vg1 -mutate -delete-users-every 4
go run ./test/scale -clusters 3 -users 5 -buckets 5 -replicas 3 -ring-size 128 -monitoring -dist-tls \
  -stress -stress-duration 90s -operator-namespace openriak-system -storage-class lvms-vg1
go run ./test/scale -soak -dist-tls -soak-rate 600 -soak-value-size 131072 -soak-keyspace 300 \
  -soak-threads 16 -soak-cpu 4 -soak-memory 16Gi -soak-max-memory 64Gi -soak-artifacts ./soak-run \
  -storage-class lvms-vg1 -operator-namespace openriak-system -timeout 30m -verify-timeout 20m

# draw the charts on this page from docs/assets/dist-tls/results.json
python3 hack/dist-tls-report.py docs/assets/dist-tls/results.json docs/assets/dist-tls
```

`results.json` holds the numbers parsed from the harness logs (`clusters Ready`, the stress table, the soak
and Basho Bench artifacts); each pair is a plain and a TLS run.

## Caveats

- One run per suite and mode. The cluster is shared, so other workloads and a platform event (see the soak)
  add noise; differences under about 5 % are not meaningful, and the convergence figures would need repeats
  to give a confidence interval.
- The soak is the one suite where the two modes differ in the tail (13 TLS windows above 3 s p99, none plain) while
  the averages agree; one run each cannot separate TLS from cluster noise.
- The stress and Basho Bench loads run over the protobuf mTLS listener in both modes; they exercise the
  distribution only through replica coordination, handoff and the metrics calls, not directly.
