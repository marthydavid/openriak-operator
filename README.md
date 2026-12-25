# OpenRiak Operator

📖 **Documentation: <https://marthydavid.github.io/openriak-operator/>**

A production-ready Kubernetes operator for managing Riak clusters with full lifecycle automation, user management, and bucket provisioning.

> [!CAUTION]
> ## ⚠️ 1.5.0 has breaking changes. Read this before you upgrade
>
> The upgrade restarts no Riak node, but:
>
> - **You cannot simply roll back.** Going back to 1.4.0 without the
>   [extra steps](https://marthydavid.github.io/openriak-operator/release-notes/#going-back-to-140) can restart **all Riak nodes without waiting for
>   data transfers**. This includes `helm rollback`.
> - **The operator needs new permissions:** `delete` on `pods` and `create` on `pods/eviction`. With `rbac.create=false`, add
>   them **before** the upgrade.
> - **PodDisruptionBudgets now apply to the operator.** If a budget of your own covers the Riak pods, restarts are blocked until
>   you remove it or set `spec.podDisruptionBudget.enabled: false`.
> - **`kubectl rollout status` no longer works** on the Riak StatefulSets.
>
> [All breaking changes](https://marthydavid.github.io/openriak-operator/release-notes/#operator-150-chart-150)

## ✨ Features

- **Cluster Lifecycle Management**: Automatic creation and management of Riak clusters using StatefulSets
- **Configuration Management**: Dynamic Riak configuration through RiakCluster CRDs
- **User & ACL Management**: Create users and manage granular access grants via RiakUser resources
- **Bucket Management**: Automated bucket type and bucket provisioning via RiakBucket resources
- **mTLS authentication**: Enable TLS on a cluster (`spec.tls`; cert-manager issues the node
  certificate) and authenticate users with client certificates (`spec.certificateRef`), issued
  either by cert-manager or by an external CA you bring (`spec.tls.additionalClientCAs`). The
  certificate's CommonName is the Riak username ([full guide](docs/mtls.md))
- **Erlang distribution over mutual TLS**: `spec.tls.distribution.enabled` runs the node-to-node channel
  (clustering, handoff, `riak-admin`) over `inet_tls`, trusting the cluster CA only
  ([guide](docs/mtls.md#erlang-distribution-over-mutual-tls), [test results](docs/dist-tls-test-results.md))
- **Configurable Operand Image**: Set a fleet-wide default Riak image via the operator's
  `--riak-image` flag, overridable per cluster with `spec.image` ([config reference](docs/operator-configuration.md))
- **Health Checks**: Lightweight TCP liveness/readiness probes on the protobuf port
- **Graceful Scaling**: Support for rolling updates and node scaling with pod affinity
- **Operator Framework**: Built with kubebuilder following Kubernetes best practices

## Prerequisites

- Kubernetes 1.34 or later (what CI tests)
- kubectl configured to access your cluster
- Helm 3.8+ (for the recommended install path; OCI registry support)
- A storage class available for persistent volumes
- (Optional) cert-manager for TLS support

## Installation

### Option 1: Helm (recommended)

```bash
helm install openriak-operator oci://ghcr.io/marthydavid/charts/openriak-operator \
  --namespace openriak-system --create-namespace
```

Or from a checkout: `helm install openriak-operator charts/openriak-operator ...`.
See [charts/openriak-operator](charts/openriak-operator/README.md) for all values
(operator image, default operand image, metrics, ServiceMonitor, RBAC toggles).

### Option 2: Deploy to Local Kind Cluster

```bash
# Create Kind cluster
kind create cluster --name riak-dev

# Build and load operator image into Kind
make docker-build IMG=riak-operator:latest
kind load docker-image riak-operator:latest --name riak-dev

# Install CRDs
make install

# Deploy operator
make deploy IMG=riak-operator:latest
```

### Option 3: Deploy to Production Cluster

```bash
# Build and push to registry
make docker-build docker-push IMG=registry.example.com/riak-operator:v0.1.0

# Install CRDs
make install

# Deploy operator
make deploy IMG=registry.example.com/riak-operator:v0.1.0
```

## Quick Start

### 1. Create a Development Cluster

```bash
kubectl apply -f examples/1-dev-cluster.yaml
```

Watch cluster status:
```bash
watch kubectl get riakclusters
kubectl describe riakcluster riak-cluster-dev
```

Wait until `Status.Phase` shows `Ready` and `ReadyNodes` equals the desired size.

### 2. Access the Cluster

```bash
# Port-forward to access Riak
kubectl port-forward svc/riak-cluster-dev 8087:8087 8098:8098 &

# Test connection (install riak-client if needed)
echo "ping" | nc localhost 8087
```

### 3. Create Buckets

```bash
kubectl apply -f examples/4-buckets.yaml

# Verify
kubectl get riakbuckets
kubectl describe riakbucket app-data-bucket
```

### 4. Create Users with Grants

```bash
kubectl apply -f examples/3-user-with-grants.yaml

# Verify
kubectl get riakusers
kubectl describe riakuser app-user
```

## CRD Reference

### RiakCluster

The main resource that defines a complete Riak cluster deployment.

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakCluster
metadata:
  name: my-cluster
  namespace: default
spec:
  # Number of Riak nodes
  size: 3

  # Container image (optional; defaults to ghcr.io/marthydavid/riak:3.2.6).
  # Published variants (minor aliases 3.0/3.2/3.4 also exist):
  #   3.0.16 (amd64), 3.2.6 and 3.4.2 (amd64+arm64). Only 3.4.2 has the fixes for
  #   the December 2026 Riak CVEs, see docs/security.md.
  image: ghcr.io/marthydavid/riak:3.2.6
  imagePullPolicy: IfNotPresent

  # Compute resources per node
  resources:
    requests:
      cpu: 500m
      memory: 1Gi
    limits:
      cpu: 1000m
      memory: 2Gi

  # Storage configuration
  storageClassName: standard
  storageSize: 10Gi

  # Riak configuration (riak.conf settings)
  riakConfig:
    "ring_size": "128"
    "transfer_limit": "2"
    "handoff_port": "8099"

  # Protocol buffer port
  servicePort: 8087

  # Pod scheduling constraints
  nodeSelector:
    disktype: ssd

  # TLS configuration (cert-manager integration). When enabled, the operator has
  # cert-manager issue the node's server certificate and turns on protobuf STARTTLS.
  # Use an internal CA issuer (client certs for mTLS users must chain to the same CA).
  tls:
    enabled: false
    certManager:
      issuerName: riak-ca-issuer
      issuerKind: Issuer   # Issuer or ClusterIssuer

status:
  phase: Ready
  readyNodes: 3
  totalNodes: 3            # desired size, so readyNodes/totalNodes reads as progress
  storageClassName: fast   # empty when ephemeralStorage is true
  storageSize: 10Gi
  ephemeralStorage: false
  members:
    - name: my-cluster-0
      pod: my-cluster-0
      ready: true
      health: Healthy      # Healthy | Unhealthy | Unknown
      phase: Running       # the node pod's phase
      storageReady: true   # the node's PVC is Bound (or its emptyDir exists)
  nodeConditions:          # per-node detail, including the storage backing it
    - name: my-cluster-0
      podName: my-cluster-0
      ready: true
      health: Healthy
      storageReady: true
      storageClassName: fast
      storageSize: 10Gi
  tlsStatus:
    enabled: true
    certManagerReady: true # cert-manager reports the cluster Certificate issued
    interNodeReady: true
    clientReady: true
  monitoringStatus:
    enabled: true
    exporterReady: true    # every node's metrics sidecar is ready
    serviceMonitorReady: true
  buckets:                 # RiakBuckets targeting this cluster
    - name: mydata-bucket
      ready: true
  users:                   # RiakUsers targeting this cluster
    - name: appuser
      ready: true
  conditions:
    - type: Ready
      status: "True"
      reason: ClusterReady
      message: Riak cluster is ready
```

### RiakBucket

Creates and manages buckets in a Riak cluster.

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakBucket
metadata:
  name: mydata-bucket
  namespace: default
spec:
  # Reference to target cluster
  clusterName: my-cluster

  # Bucket name in Riak
  bucketName: mydata

  # Bucket type
  bucketType: default

  # Replication factor (n_val)
  replicationFactor: 3
  nVal: 3

  # Allow sibling values (conflicts)
  allowMulti: false

  # Custom bucket properties. The typed fields above win over the same key here
  # (set allow_mult here to force it off, since allowMulti: false means "unset").
  properties:
    "search_index": "_dont_index_"
    "consistent": "false"

status:
  phase: Ready
  created: true
  lastUpdateTime: "2024-05-18T10:30:00Z"
  bucketName: mydata
  bucketType: default
  nVal: 3                  # the n_val actually applied
  replicationFactor: 3     # same value: Riak's replication factor is n_val
  properties:              # the full property set sent to riak-admin
    "search_index": "_dont_index_"
    "consistent": "false"
    "n_val": "3"
  nodes:                   # cluster nodes serving the bucket, as of the last reconcile
    - name: my-cluster-0
      pod: my-cluster-0
      ready: true
      health: Healthy
  conditions:
    - type: Ready
      status: "True"
      reason: BucketCreated
      message: bucket type "default" is active on cluster my-cluster
```

Edits are applied to Riak: a bucket type that already exists (including Riak's built-in `default`
type) is updated with `riak-admin bucket-type update`, so changing `nVal`, `allowMulti` or
`properties` changes the live type. Riak rejects some changes (for example `consistent` or
`datatype` on an existing type); the bucket then goes `Failed` with Riak's reason in
`status.error`. Changing `n_val` on a type that already holds data is allowed by Riak but leaves
existing objects under-/over-replicated until read repair or AAE catches up.

### RiakUser

Creates users and grants permissions in a Riak cluster.

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakUser
metadata:
  name: appuser
  namespace: default
spec:
  # Reference to target cluster
  clusterName: my-cluster

  # Riak username
  username: appuser

  # mTLS client-certificate authentication (required — the only auth mode).
  # Set exactly one of issuerRef (cert-manager issues a certificate with
  # CommonName == spec.username) or externalSecretName (a Secret holding a
  # certificate from an external CA; trust the CA via spec.tls.additionalClientCAs).
  certificateRef:
    issuerRef:
      name: my-ca-issuer
      kind: Issuer

  # Access grants
  grants:
    # Read on all buckets
    - resource: any
      permission: read

    # Write on specific bucket
    - resource: bucket
      bucketName: mydata
      permission: write

    # Admin access (use with caution)
    - resource: any
      permission: admin

status:
  phase: Ready             # the Riak-side identity is provisioned
  created: true
  lastUpdateTime: "2024-05-18T10:30:00Z"
  username: appuser
  clusterName: my-cluster
  certificateReady: true   # the client certificate is issued (or, for an external one, valid and trusted)
  # certificateError: ...  # why it has not been issued yet, when it has not
  grants:                  # the grants applied to Riak
    - resource: any
      permission: read
  conditions:
    - type: Ready
      status: "True"
      reason: UserProvisioned
      message: Riak user "appuser" is provisioned on cluster my-cluster
    - type: CertificateReady
      status: "True"
      reason: CertificateIssued
      message: the client certificate has been issued
```

`phase: Ready` covers the Riak-side identity (user, security source, grants). Certificate issuance
is asynchronous with cert-manager and is re-checked for external certificates, so it is reported separately in
`certificateReady` / `certificateError` and the `CertificateReady` condition; the operator re-checks
until the certificate is issued.

#### Certificate-based (mTLS) authentication

Users authenticate exclusively with mTLS client certificates — `certificateRef` is required.
The client certificate's **CommonName must equal `spec.username`**, which is what Riak matches for
certificate auth. With `issuerRef` the operator asks cert-manager to issue it; with
`externalSecretName` you supply a certificate from your own CA and the operator validates it. The
cluster must have TLS enabled (`spec.tls.enabled: true`), and the certificate must chain to a CA the
node trusts: the cluster issuer's CA, or one listed in `spec.tls.additionalClientCAs`.

```yaml
apiVersion: riak.openriak.io/v1
kind: RiakUser
metadata:
  name: appuser
  namespace: default
spec:
  clusterName: my-cluster
  username: appuser

  # mTLS client-certificate authentication (required)
  certificateRef:
    issuerRef:
      name: my-ca-issuer
      kind: Issuer            # Issuer or ClusterIssuer
    # secretName is optional; defaults to <riakuser-name>-client-tls
    secretName: appuser-client-tls

  grants:
    - resource: bucket
      bucketName: mydata
      permission: read
    - resource: bucket
      bucketName: mydata
      permission: write
```

Clients then connect over the protobuf port using the issued certificate (`tls.crt` / `tls.key` /
`ca.crt` from the secret) and authenticate as the user matching the certificate CommonName. A
minimal, dependency-free reference client that performs a STARTTLS write/read is at
`test/e2e/scripts/pb_cert_auth_check.py`.

> **Note:** grant `permission` values (`read`/`write`/`delete`/`list`/`admin`) map to Riak KV
> permissions (`riak_kv.get`, `riak_kv.put`, …). A grant with `resource: bucket` applies to the
> named bucket **type** (`bucketName: mytype`) or one bucket in it (`bucketName: "mytype mybucket"`).
>
> `spec.grants` is reconciled, not just applied: permissions removed from the spec are revoked in
> Riak, and deleting a RiakUser deletes the Riak user (with its grants and certificate source).

## Monitoring and Troubleshooting

### Check Cluster Health

```bash
# List all clusters
kubectl get riakclusters

# Detailed status
kubectl describe riakcluster my-cluster

# View individual nodes
kubectl get pods -l app=riak,cluster=my-cluster

# Check node logs
kubectl logs my-cluster-0 -c riak

# Follow logs in real-time
kubectl logs -f my-cluster-0 -c riak
```

### Common Issues

**Cluster stuck in "Creating" phase**
```bash
# Check pod events
kubectl describe pod my-cluster-0

# Check PVC status
kubectl get pvc

# Check operator logs
kubectl logs -n openriak-system -l app.kubernetes.io/name=openriak-operator -c manager

# Check that storage class exists
kubectl get storageclass
```

**User creation failed**
```bash
# Verify cluster is Ready
kubectl get riakcluster my-cluster

# Check RiakUser status
kubectl describe riakuser appuser
```

**Bucket creation failed**
```bash
# Verify all nodes are ready
kubectl get pods -l cluster=my-cluster

# Check RiakBucket status and error
kubectl describe riakbucket mydata-bucket

# Verify bucket type name
kubectl describe riakbucket mydata-bucket | grep -A 5 "Status"
```

### Debug Commands

Nodes are named after the pod FQDN, so `riak-admin` must be pointed at the node's generated
`vm.args` (a bare `riak-admin` answers `Node riak@<pod> is not responding to pings`):

```bash
ra() { kubectl exec "$1" -c riak -- sh -c \
  'VMARGS_PATH=$(ls -1 /var/lib/riak/generated.conf/vm.*.args | tail -1) exec riak-admin "$@"' riak-admin "${@:2}"; }

ra my-cluster-0 status          # node stats
ra my-cluster-0 member-status   # cluster members
ra my-cluster-0 ring-status     # ring status
ra my-cluster-0 bucket-type list
```

See [Troubleshooting](docs/troubleshooting.md) for symptoms and fixes.

## Performance Tuning

### Scaling

Running the operator at fleet scale (dozens of clusters, hundreds of users/buckets)? See [docs/scaling.md](docs/scaling.md) for behaviour notes and a load-test harness (`make scale-test`, `MONITORING=true` to also verify Riak's Prometheus metrics). For long, constant-load runs (OOM watching, scaling decisions, saved metrics and logs) see the soak test in the same page and its [results with charts](docs/soak-test-results.md) (`make soak-test`).

## Development Setup

```yaml
spec:
  size: 3
  storageSize: 10Gi
  resources:
    requests:
      cpu: 500m
      memory: 1Gi
```

### Production Setup

```yaml
spec:
  size: 5
  storageSize: 100Gi
  storageClassName: fast-ssd
  resources:
    requests:
      cpu: 2
      memory: 4Gi
    limits:
      cpu: 4
      memory: 8Gi
  riakConfig:
    "ring_size": "256"
    "transfer_limit": "4"
    "anti_entropy": "on"
    "handoff_port": "8099"
  nodeSelector:
    disktype: ssd
```

### Tuning Recommendations

- **Ring Size**: at least 128 (a power of two); 256+ for larger clusters. A small ring cannot be spread evenly over a few nodes (8 partitions over 3 nodes is 4/2/2)
- **Transfer Limit**: Number of concurrent handoffs (2-4 typical)
- **Anti-Entropy**: Enable for production clusters
- **Backend**: Choose LevelDB for modern deployments
- **Replication**: Always set n_val >= 3 for fault tolerance

## Development

### Building from Source

```bash
# Download dependencies
go mod download

# Generate CRDs and RBAC manifests
make generate manifests

# Run tests
make test

# Build operator binary
make build

# Build Docker image
make docker-build IMG=riak-operator:dev

# Run locally (requires cluster access)
make run
```

### Project Structure

```
.
├── api/v1/              # CRD type definitions
├── internal/
│   ├── controller/      # Reconciliation logic
│   └── riak/           # Riak management (shell execution)
├── config/
│   ├── crd/            # CRD manifests
│   ├── rbac/           # RBAC definitions
│   ├── manager/        # Operator deployment
│   └── samples/        # Example resources
├── examples/           # End-to-end example manifests
├── Dockerfile          # Operator container image
└── Makefile           # Build automation
```

### Key Modules

- **api/v1/riakcluster_types.go**: RiakCluster CRD definition
- **api/v1/riakbucket_types.go**: RiakBucket CRD definition
- **api/v1/riakuser_types.go**: RiakUser CRD definition
- **internal/controller/riakcluster_controller.go**: Cluster reconciliation logic
- **internal/riak/executor.go**: Shell command execution to Riak nodes
- **internal/riak/manager.go**: Riak cluster operations (join nodes, create buckets, etc.)

## Contributing

Contributions are welcome! Please:

1. Fork the repository
2. Create a feature branch
3. Add tests for new functionality
4. Update documentation
5. Submit a pull request with a clear description

## License

Apache License 2.0 - See LICENSE file for details

## Support

For issues, questions, or feature requests:
- Open an issue on GitHub
- Check documentation for common problems
- Review operator logs: `kubectl logs -n openriak-system -l app.kubernetes.io/name=openriak-operator`

## Roadmap

- [x] TLS/cert-manager integration (server TLS + mTLS client-certificate user auth)
- [ ] Automated backups
- [x] Cluster monitoring and metrics
- [x] Helm chart
- [ ] Multi-datacenter support
