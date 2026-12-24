# Operator Configuration

The operator binary accepts the following flags. In a standard deployment they are
set in the manager container args (`config/manager/manager.yaml`).

| Flag | Default | Description |
|------|---------|-------------|
| `--riak-image` | `ghcr.io/marthydavid/riak:3.2.6` | Default Riak operand image used when `spec.image` is not set on a RiakCluster |
| `--max-concurrent-reconciles` | `1` | Max concurrent reconciles per controller; raise to speed up provisioning at scale (see [scaling.md](scaling.md)). A value below `1` falls back to the controller-runtime default (1) |
| `--leader-elect` | `false` | Enable leader election (required when running more than one replica) |
| `--health-probe-bind-address` | `:8081` | Address for the liveness/readiness probe endpoint |
| `--metrics-bind-address` | `0` (disabled) | Address for the metrics endpoint; `:8443` for HTTPS, `:8080` for HTTP |
| `--metrics-secure` | `true` | Serve metrics over HTTPS; set `--metrics-secure=false` for plain HTTP |
| `--enable-http2` | `false` | Enable HTTP/2 on the metrics and webhook servers (disabled by default to mitigate CVE-2023-44487 and CVE-2023-39325) |

Standard [controller-runtime zap flags](https://sdk.operatorframework.io/docs/building-operators/golang/references/logging/)
(`--zap-log-level`, `--zap-encoder`, …) are also available.

## Choosing the Riak operand image

The image for Riak pods is resolved in this order:

1. `spec.image` on the individual `RiakCluster` — always wins when set
2. The operator's `--riak-image` flag
3. The built-in default (`ghcr.io/marthydavid/riak:3.2.6`)

Published operand variants, amd64 + arm64: `riak:3.0.16` (amd64 only), `riak:3.2.6` (the default) and
`riak:3.4.2`. Only 3.4.2 has the fixes for the December 2026 Riak CVEs, see
[Security of the Riak images](security.md). Minor aliases `3.0`/`3.2`/`3.4` exist. amd64
images are RHEL-UBI-based; arm64 images use Amazon Linux with upstream's Graviton builds, or UBI for 3.4.2.
Any of them works with `--riak-image` or `spec.image`.

Use `--riak-image` to pin the fleet-wide default — for example an internal registry
mirror — without editing every `RiakCluster`:

```yaml
# config/manager/manager.yaml
args:
  - --leader-elect
  - --health-probe-bind-address=:8081
  - --riak-image=registry.example.com/mirrors/riak:3.2.6
```

Individual clusters can still override it:

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: canary
spec:
  size: 1
  image: registry.example.com/mirrors/riak:3.3.0-rc1
```

Changing `--riak-image` (or `spec.image`) triggers a rolling update of the
StatefulSet on the next reconcile of each affected cluster.

## Riak configuration (`spec.riakConfig`)

`RiakCluster.spec.riakConfig` passes **any riak.conf key** to every node — the operator maps
each key to the entrypoint's `RIAK_CONFIG_*` environment scheme and nodes render them into
`riak.conf` at startup. Changing values rolls the StatefulSet automatically.

> **Warning:** changing `storage_backend` (or a bucket type's `backend` binding) on a
> cluster that already holds data does **not** migrate the data — objects stored in the
> previous backend become unreachable. Take a backup or plan a migration before switching
> backends on a live cluster; pick the backend layout up front where possible.

### Memory backend with TTL

```yaml
spec:
  riakConfig:
    storage_backend: memory
    memory_backend.ttl: 60s
    memory_backend.max_memory_per_vnode: 128MB
```

### Multi-backend: durable default + TTL'd cache buckets

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: my-cluster
spec:
  size: 3
  riakConfig:
    storage_backend: multi
    multi_backend.default: bitcask_data
    multi_backend.bitcask_data.storage_backend: bitcask
    multi_backend.mem_ttl.storage_backend: memory
    multi_backend.mem_ttl.memory_backend.ttl: 60s
    multi_backend.mem_ttl.memory_backend.max_memory_per_vnode: 32MB
---
# Buckets of this type live on the memory backend and expire after 60s.
apiVersion: riak.openriak.io/v1
kind: RiakBucket
metadata:
  name: cache-bucket
spec:
  clusterName: my-cluster
  bucketName: cache
  bucketType: cache
  properties:
    backend: mem_ttl
```

Any other riak.conf key works the same way (bitcask/leveldb tuning, AAE, limits, …) — see the
[Riak configuration reference](https://www.tiot.jp/riak-docs/riak/kv/latest/configuring/reference/).

## Prometheus metrics (`spec.monitoring`)

Riak has no native Prometheus endpoint — it exposes a JSON document at `GET /stats` on the HTTP
port (~470 numeric fields). Enabling monitoring adds a `json_exporter` **sidecar** to every Riak
pod that translates `/stats` into Prometheus metrics on port 7979, exposes that port on the
cluster Service, and (when the Prometheus Operator CRDs are present) creates a **PodMonitor**.
What is exported and who scrapes it are independent settings, see
[Choosing the scrape object](#choosing-the-scrape-object) and
[Custom exporter rules](#custom-exporter-rules). Clusters without the Prometheus Operator are
supported: the scrape object is skipped, and Prometheus can scrape the exporter directly at
`http://<pod>:7979/probe?module=riak&target=http://127.0.0.1:8098/stats`, or with `https://` on clusters with
`spec.tls` ([Metrics over HTTPS](#metrics-over-https)) (the exporter's own
`/metrics` path serves only json_exporter's internal metrics, not Riak's).

!!! note "Riak 3.4 with Riak security on needs our image"
    Creating the first `RiakUser` turns Riak security on, and from then on Riak 3.4 refuses `/stats` over
    plain HTTP. Our `3.4.2` image makes one exception, for connections from inside the pod, so that the
    exporter keeps working. The first build of that image (digest `sha256:61eb9c58…`) and Riak 3.4 packages from
    elsewhere do not: there the exporter answers 503 and the `riak_*` series stop.
    [Get the current build](release-notes.md#riak-image-342-rebuilt).

    Do not use upstream's `permit_insecure_http_ops` for this. It also opens Riak's AAE fold endpoints, which can
    delete data, to anyone who can reach port 8098 or 7979.

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: my-cluster
spec:
  size: 3
  monitoring:
    enabled: true
    # exporterImage: quay.io/prometheuscommunity/json-exporter:v0.8.0  # override optional
```

Exported series are prefixed `riak_` and cover throughput (`riak_node_gets`, `riak_node_puts`,
`riak_vnode_*`), GET/PUT latency percentiles (`riak_node_get_fsm_time_95`/`_99`), read repairs,
coordinator redirects, protocol-buffer connections, object sizes, and Erlang VM internals
(`riak_memory_processes`, `riak_sys_process_count`, `riak_ring_num_partitions`). The mapping
lives in a ConfigMap the operator generates; scrape metrics from the exporter's `/probe` endpoint
(`/probe?module=riak&target=http://127.0.0.1:8098/stats`), which is what the generated scrape object
does. Keep `127.0.0.1` in the target: Riak 3.4 with security on refuses the pod's other addresses. These names map directly onto the community Riak Grafana dashboards.

### Checking the metrics by hand

```bash
kubectl port-forward pod/my-cluster-0 7979:7979 &
curl -s 'localhost:7979/probe?module=riak&target=http://127.0.0.1:8098/stats' | grep '^riak_'
```

With [HTTPS](#metrics-over-https), use `curl -sk https://localhost:7979/...` instead, or `<pod>` as `https:<pod>` in the next command.

Or without a port-forward, through the apiserver:
`kubectl get --raw '/api/v1/namespaces/<ns>/pods/<pod>:7979/proxy/probe?module=riak&target=http://127.0.0.1:8098/stats'`.
`status.monitoringStatus.exporterReady` is true once every node's sidecar is ready. The
[scale test](scaling.md#verifying-riak-metrics) automates this check across a whole fleet.

### Metrics over HTTPS

On a cluster with `spec.tls`, the exporter serves its metrics over HTTPS. Other clusters serve plain HTTP.

- cert-manager issues a certificate for the exporter into the Secret `<cluster>-tls-metrics`, from the issuer in
  `spec.tls.certManager`. A renewed certificate needs no restart.
- The PodMonitor or ServiceMonitor of the operator uses HTTPS and checks the certificate against `ca.crt` in that Secret.
- **If you scrape the exporter yourself**, use HTTPS, trust `ca.crt` from the Secret and expect the server name
  `<cluster>.<namespace>.svc`:

  ```yaml
  scheme: https
  tlsConfig:
    ca:
      secret:
        name: my-cluster-tls-metrics
        key: ca.crt
    serverName: my-cluster.my-namespace.svc
  ```

- A running cluster moves to HTTPS once the Secret has `tls.crt`, `tls.key` and `ca.crt` and no other rolling update is
  running; the nodes then restart one at a time. Until then an exporter on HTTP stays there, a new one is not added yet,
  and `status.monitoringStatus.exporterError` says what the operator waits for. While the nodes restart, Prometheus
  cannot scrape those that still serve HTTP.
- `spec.monitoring.exporterImage` must be json_exporter 0.6.0 or later.
- `spec.monitoring.tls.enabled: false` keeps plain HTTP.

This encrypts the way from Prometheus to the exporter and proves which exporter answers. It does not limit who can
read the metrics; `spec.networkPolicy.metricsFrom` [does that](security.md#network-isolation). The exporter reads Riak's
statistics inside the pod, over HTTP and without a login. It gets no Riak user on purpose: any user of Riak 3.4 can call
the endpoints that delete data, and the exporter fetches every URL its callers name.

### Choosing the scrape object

`spec.monitoring.scrapeKind` selects what the operator creates for the Prometheus Operator:

| Value | Creates | Selects |
|-------|---------|---------|
| `PodMonitor` (default) | `<cluster>-metrics` PodMonitor | the Riak pods (`app=riak,cluster=<name>`), port `metrics` |
| `ServiceMonitor` | `<cluster>-metrics` ServiceMonitor | the client Service (labelled `app=riak,cluster=<name>`) |
| `None` | nothing | bring your own, see `examples/metrics` |

A PodMonitor needs no Service labels or endpoints, so it is the default; the exporter is a pod
sidecar anyway. Both kinds copy the pod's `cluster` label onto the series. Changing `scrapeKind`
removes the previous kind's object, so a cluster is never scraped twice. `status.monitoringStatus`
reports `scrapeKind` and `scrapeObjectReady`. Clusters created before this field existed move to a
PodMonitor on the next reconcile after the operator upgrade.

### Custom exporter rules

The built-in mapping covers about 30 of Riak's ~470 `/stats` fields. To export others, supply your
own `json_exporter` configuration from a ConfigMap in the cluster's namespace:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: my-riak-rules
data:
  rules.yml: |
    modules:
      riak:
        metrics:
          - name: riak_node_gets_total
            path: "{.node_gets_total}"
            help: Total GETs coordinated by this node
          - name: riak_leveldb_read_block_error
            path: "{.leveldb_read_block_error}"
            help: LevelDB block read errors
---
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: my-cluster
spec:
  size: 3
  monitoring:
    enabled: true
    metricsConfig:
      configMapKeyRef:
        name: my-riak-rules
        key: rules.yml
```

The module must be named `riak`, since the scrape object requests `module=riak`. Your config
replaces the built-in mapping (the operator then does not generate its own ConfigMap). The
operator fails the reconcile with a clear message if the ConfigMap or key does not exist, rather
than leaving the Riak pods stuck on a missing volume. The exporter reads the file at start-up, so
restart the Riak pods after you change the ConfigMap.

## Operator metrics

The operator's own `/metrics` endpoint (separate from the per-node `riak_*` series above) also
exports the state of the custom resources it manages. No extra Deployment is involved: the
values are computed on every scrape from the manager's cache, so deleted resources never leave
stale series behind.

The endpoint is off unless `--metrics-bind-address` is set (`:8443` for HTTPS, `:8080` with
`--metrics-secure=false`). The Helm chart enables it by default (`metrics.enabled`) and creates a
`ServiceMonitor` for it when `metrics.serviceMonitor.enabled=true` (needs the Prometheus Operator
CRDs). The scraper's ServiceAccount needs the `metrics-reader` role, as for any controller-runtime
metrics endpoint.

| Metric | Labels | Meaning |
|---|---|---|
| `openriak_riakcluster_phase` | `namespace`, `name`, `phase` | 1 for the cluster's current phase (`Creating`, `Ready`, `Updating`, `Failed`), 0 for the others |
| `openriak_riakcluster_nodes` | `namespace`, `name`, `state` | Node count; `state` is `ready` or `total` |
| `openriak_riakcluster_monitoring_ready` | `namespace`, `name` | 1 when monitoring is enabled and every exporter sidecar is ready |
| `openriak_riakcluster_tls_ready` | `namespace`, `name` | 1 when TLS is enabled and client TLS is ready |
| `openriak_riakbuckets` | `namespace`, `cluster`, `phase` | RiakBuckets per target cluster and phase |
| `openriak_riakusers` | `namespace`, `cluster`, `phase` | RiakUsers per target cluster and phase |
| `openriak_riakuser_certificates` | `namespace`, `cluster`, `ready` | RiakUsers by whether the mTLS client certificate is issued (`true`/`false`) |
| `openriak_resources` | `kind`, `phase` | Fleet-wide count per kind (`RiakCluster`, `RiakBucket`, `RiakUser`) and phase |

Only RiakClusters get per-object series. Buckets and users are aggregated per
(namespace, cluster, phase) so cardinality stays flat when a fleet has hundreds of users. A
resource whose controller has not written a status yet counts under phase `Pending`.

```promql
# Clusters that are not Ready
openriak_riakcluster_phase{phase="Ready"} == 0

# Clusters with nodes down
openriak_riakcluster_nodes{state="ready"} < ignoring(state) openriak_riakcluster_nodes{state="total"}

# Failed users / buckets anywhere
sum(openriak_resources{kind=~"RiakUser|RiakBucket", phase="Failed"}) > 0

# Users still waiting for cert-manager to issue a client certificate
sum by (namespace, cluster) (openriak_riakuser_certificates{ready="false"})
```
