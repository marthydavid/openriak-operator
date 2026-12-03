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
    lower stress throughput with 7-10 % higher p99 latency**, and no measurable difference in the Basho Bench
    run. The 4-hour soak passed with no lost or corrupt data but ran at 3.5 % lower throughput and a higher
    tail latency than the October plain run (not a same-day comparison). These are single runs on a shared
    cluster, so treat differences of a few percent as noise.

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
| Soak: 600 ops/s of 128 KiB objects, 4 h | passed ([earlier run](soak-test-results.md)) | passed, see [Soak](#soak) |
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
| Put p99 (ms) | 47.2 | 50.4 | +6.8 % |
| Get p99 (ms) | 38.9 | 42.7 | +9.7 % |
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
passed" for both. Plain distribution: 232 ops/s, p99 1.68 s, 0.37 % errors. Over TLS: 225 ops/s, p99 1.71 s,
0.13 % errors. Neither run had an OOM kill or a restart. The load generator is the limit here, not the
distribution, so this run says only that TLS did not make it worse.

## Soak

![Soak test](assets/dist-tls/soak-light.svg#only-light)
![Soak test](assets/dist-tls/soak-dark.svg#only-dark)

600 ops/s of 128 KiB objects against 3 nodes for 4 h 12 min, 10 mTLS clients: **passed** (`SOAK OK`). 8.28 M
operations, 32 errors (all client read timeouts, 0.0004 %), **0 lost, 0 corrupt, 0 stale**, 479,970 keys read
back clean, no OOM kill, no restart, and Riak matched the CRs on every node afterwards.

| | Plain ([2026-10-07](soak-test-results.md)) | TLS |
|---|---|---|
| Average throughput (target 600 ops/s) | 595.8 | 575.1 (-3.5 %) |
| Median p99 latency | 516 ms | 842 ms (+63 %) |
| p99 of the p99 samples | 1.2 s | 8.2 s |
| Samples at 95 % of target or better | 96.7 % | 82.1 % |
| Errors | 200 (0.0023 %) | 32 (0.0004 %) |
| Peak Riak memory | 3.33 GiB | 1.86 GiB |

The correctness result is the same; the speed result is **not as clean as in the other suites**. Throughput
and latency were steady for the first 3 h (582, 580 and 573 ops/s per hour, median p99 about 810-850 ms), then
latency rose in the last hour, and about ten sampling windows spread over the run dropped to 290-540 ops/s with
p99 of 3-12 s (12:41, 14:00, 14:14, 15:49 and others). Nothing restarted and no node went down during them. I did
not find the cause. A plain run of the same four hours was **not repeated on the same day**, so the
comparison is against the October run, and the lower memory peak shows the two runs did not see the same
conditions. Read the latency difference as "worse than the October run, cause not isolated" and not as a measured
cost of TLS: the 90 s stress run, done back to back in both modes, differs by 7-10 % at p99.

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
- The plain soak figure is the [recorded run of 2026-10-07](soak-test-results.md), not a fresh one: the same
  parameters and hardware, but a different day and cluster load.
- The stress and Basho Bench loads run over the protobuf mTLS listener in both modes; they exercise the
  distribution only through replica coordination, handoff and the metrics calls, not directly.
