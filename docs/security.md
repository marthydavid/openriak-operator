# Security of the Riak images

Known vulnerabilities in Riak and in the Erlang runtime it ships with, which image has them, and what
to do. Checked 2026-12-23. Container scanners do not know Riak's own CVEs, so a clean scan says
nothing about them.

## Riak: use 3.4.2

Five vulnerabilities published on 21 and 22 December 2026 let a remote client **crash a node** by
sending data that makes it create atoms until the Erlang VM aborts. Every version before 3.4.2 is
affected. Upstream fixed them only in 3.4.2; the 3.0 and 3.2 branches have no fix.

| CVE | Reached through | Needs credentials when Riak security is on? |
|---|---|---|
| [CVE-2026-125713](https://github.com/OpenRiak/riak_kv/security/advisories/GHSA-r56m-699p-cjrc) | `X-Riak-Vclock` header (HTTP), vector clock (protobuf) | **HTTP: no**; protobuf: yes |
| [CVE-2026-127291](https://github.com/OpenRiak/riak_kv/security/advisories/GHSA-2m3x-4x3x-x25g) | secondary index `continuation` | **HTTP: no**; protobuf: yes |
| [CVE-2026-144197](https://github.com/OpenRiak/riak_kv/security/advisories/GHSA-m69j-5p3f-9qhx) | HTTP object of type `application/x-erlang-binary` | yes, with write permission |
| [CVE-2026-77861](https://github.com/OpenRiak/riak_core/security/advisories/GHSA-v95c-4x3r-5g3h) | handoff port 8099 | **no** |
| [CVE-2026-123636](https://github.com/OpenRiak/riak_kv/security/advisories/GHSA-9q8x-3mwx-wfxh) | handoff port 8099 | **no** |

| Image | Status |
|---|---|
| `riak:3.4.2` | fixed |
| `riak:3.4.0` | vulnerable; replaced by 3.4.2 |
| `riak:3.2.6` (the operator's default) | vulnerable, no upstream fix |
| `riak:3.0.16` | vulnerable, no upstream fix; amd64 only |

To move a cluster, set `spec.image: ghcr.io/marthydavid/riak:3.4.2`. The operator restarts one node at a
time and waits for transfers in between. CI upgrades a three-node 3.2.6 cluster (leveldb) with data to
3.4.2 this way on every change.

- **From 3.2.x**: a direct rolling upgrade.
- **From 3.0.x**: go through 3.2.x first. Upstream does not support a rolling upgrade from Erlang/OTP 22
  (our 3.0 image) to OTP 26 (our 3.4 image).
- **Read upstream's [release notes](https://github.com/OpenRiak/riak/blob/openriak-3.4/RELEASE-NOTES.md)
  first.** 3.4.2 blocks MapReduce through the API unless Riak security is on, and treats
  `application/x-erlang-binary` objects as plain data. Upstream also warns that some upgrades break
  leveldb data compressed with snappy, so try yours on a copy.

### Delete endpoints without a login on 3.0 and 3.2

Riak 3.0 and 3.2 serve their AAE fold endpoints over HTTP to anyone, **even with Riak security on**. They
include `/erase` and `/reap`, which delete objects. They work only while Tictac AAE runs
(`tictacaae_active = active`, off by default). Riak 3.4 asks for a valid user, but any user will do: it
checks no grants there.

If you cannot upgrade yet, restrict who can connect, see below. The default already closes the handoff port,
which takes care of CVE-2026-77861 and CVE-2026-123636 for everyone outside the cluster's own pods.

## Network isolation

The operator creates a `NetworkPolicy` for every `RiakCluster`:

| Ports | Who can connect |
|---|---|
| 4369 (epmd), Erlang distribution, 8099 (handoff), everything else | only the cluster's own Riak pods |
| 8087 (protobuf), 8098 (HTTP), 8443 (HTTPS, with `spec.tls.enabled`) | everyone, or `spec.networkPolicy.clientsFrom` |
| 7979 (metrics exporter) | everyone, or `spec.networkPolicy.metricsFrom` |

Name your clients where you can. It is the only protection against flaws Riak exposes before login:

```yaml
spec:
  networkPolicy:
    clientsFrom:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: shop
    metricsFrom:
      - namespaceSelector:
          matchLabels:
            kubernetes.io/metadata.name: monitoring
```

Set both. The exporter fetches any URL its caller names, so an open port 7979 leads to the node's HTTP port.

- It works only if your network plugin enforces NetworkPolicies (OVN-Kubernetes, Calico, Cilium and kind do;
  plain flannel does not).
- NetworkPolicies add up. For legacy `riak_repl` replication between clusters, or a listener on another port
  that you set in `spec.riakConfig`, add your own policy that opens the port on the pods labelled
  `app: riak, cluster: <name>`.
- `spec.networkPolicy.enabled: false` removes it.

### Together with your own policies

Because policies add up, the operator's would open the client ports to everyone even if a policy of yours limits
them. So the operator **leaves its policy out** in two cases, and says so in the `NetworkPolicyReady` condition of
the `RiakCluster`:

- `OtherPolicyFound`: the cluster was created before operator 1.3.0, one of your policies already restricts its
  pods, and `spec.networkPolicy` is not set. Your policy stays the only one. To use the operator's, set `clientsFrom`
  and `metricsFrom` to the clients you allow.
- `NameTaken`: a policy that the operator did not create has the name of the cluster. Rename yours to get the
  operator's.

For a **new** cluster the operator always creates its policy. If your namespaces deny traffic by default, set
`clientsFrom` and `metricsFrom` when you create the cluster.

## Erlang cookie

Whoever reaches a node's distribution port and knows its cookie controls the node completely. The image's
default cookie is `riak`, the same everywhere. The operator now gives each **new** cluster a random cookie in
the Secret `<cluster>-erlang-cookie`. Keep that Secret: if it is lost while the cluster runs, the operator stops
changing the pods and says so in its log, because nodes with different cookies cannot talk to each other.

**Existing clusters keep the cookie they have**, for the same reason; the NetworkPolicy is what protects them.
A cluster that sets `distributed_cookie` in `spec.riakConfig` keeps using that value.

## Erlang/OTP: no Riak release runs on a supported version

Riak 3.4 supports OTP 24 and 26. Erlang/OTP patches only its three newest releases, which leaves 26 out
since May 2026, and vulnerabilities published since then stay open in **every** Riak image, 3.4.2
included. The ones that matter most here:

| CVE | Effect on Riak |
|---|---|
| CVE-2026-75538, CVE-2026-128875 | A client that can connect to a port using length-prefixed packets can corrupt memory and crash the node, before any login. |
| CVE-2026-124286, CVE-2026-89422 | A TLS *client* can accept a server that did not prove its identity. Riak nodes are TLS clients of each other with `spec.tls.distribution`; an attacker needs a position between them. |

No image can fix these today, so [network isolation](#network-isolation) is part of running Riak safely, not an
extra.

## Why 3.4.2 is compiled from source

Upstream tagged 3.4.2 on 18 December 2026, but its package site has no 3.4.2 RPM yet. `images/riak/source`
builds the RPM from the upstream commit with upstream's own `make package`, on OTP 26.2.5.21, natively for
amd64 and arm64. Inputs upstream follows by branch are pinned in `pins.txt`. This also gives Riak 3.4 its
first generic arm64 image: upstream's arm64 RPMs need a Graviton3 CPU.

The build carries one patch, in `images/riak/source/patches`: released 3.4.2 refuses to create a bucket type
without a data type ([riak_kv issue 214](https://github.com/OpenRiak/riak_kv/issues/214)), so with an unpatched
3.4.2 every plain `RiakBucket` fails with `invalid data type`.
