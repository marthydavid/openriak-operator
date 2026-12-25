# Claude Code Guidance for OpenRiak Operator

## Build and Test

```bash
go build ./...                         # verify it compiles
go test ./internal/... -timeout 180s   # run all unit tests (envtest + riak package)
go test ./internal/... -coverprofile cover.out -timeout 180s && go tool cover -func cover.out
```

Coverage target: **≥85%** on `internal/controller` and `internal/riak`.

The `test/e2e` package requires a live Kubernetes cluster; expected to fail locally.

### Linting locally

CI runs golangci-lint v2.16.0 (`.github/workflows/lint.yml`; the config is golangci-lint v2 format).
Run the same pinned version, or it reports nothing useful:

```bash
make lint                            # installs the pinned v2.16.0 into bin/ and runs it
hack/pre-push.sh                     # gofmt + vet + pinned lint + unit tests: run before EVERY push
```

A globally installed `golangci-lint` may be a different major version that cannot read
`.golangci.yml`; do not use it. See `.claude/skills/pre-push/SKILL.md`.

The module needs Go 1.26+ (`go.mod`); CI and the image build with Go 1.27 (1.25 is end of life). Targeted platforms: OpenShift/OKD 4.21 (Kubernetes 1.34) and
4.22 (1.35) and AKS (1.34+); controller-runtime v0.23 / k8s libraries 0.35 / envtest 1.35.

Watch `gocyclo` in particular: `RiakUserReconciler.Reconcile` sits near the limit of 30, so a
couple of added branches trip it. Extract into a helper rather than raising the threshold.

## Testability Patterns

### Executor injection

`internal/riak.Executor` holds a `runnerFn` field (the real kubectl shell runner).  
Both `RiakBucketReconciler` and `RiakUserReconciler` have an `Executor *riak.Executor` field:

- `nil` → a real executor is created on each reconcile (production behaviour)
- non-nil → injected executor is used (test behaviour)

Use `riak.NewExecutorWithRunner(logr.Discard(), noopRunner)` to inject a no-op runner in tests:

```go
noopRunner := func(_ context.Context, _ string, _ ...string) (string, error) { return "", nil }
r := &RiakBucketReconciler{
    Client:   k8sClient,
    Scheme:   k8sClient.Scheme(),
    Executor: riak.NewExecutorWithRunner(logr.Discard(), noopRunner),
}
```

### Controller unit tests use envtest

`internal/controller/suite_test.go` starts a real etcd + kube-apiserver via `envtest.Environment`.  
Use `k8sClient` (type `client.Client`) and `cfg` (`*rest.Config`) provided by the suite.

Pattern for each controller:
1. Create the resource via `k8sClient.Create`
2. Call `Reconcile` directly (not via manager watch loop)
3. Inspect status with `k8sClient.Get`

### Pod creation in envtest requires Spec.Containers

envtest validates Pod specs. Always include at least one container:

```go
pod := &corev1.Pod{
    ...
    Spec: corev1.PodSpec{
        Containers: []corev1.Container{{Name: "riak", Image: "basho/riak-kv:latest"}},
    },
}
```

Update pod status separately via `k8sClient.Status().Update(ctx, pod)`.

### Cluster status must be forced in tests

`Status().Update` is required to set `cluster.Status.Phase = riakv1.PhaseReady` because the status
subresource is separate from the main resource:

```go
c.Status.Phase = riakv1.PhaseReady
c.Status.Members = []riakv1.RiakNodeMember{{Pod: clusterName + "-0", Name: clusterName + "-0"}}
Expect(k8sClient.Status().Update(ctx, c)).To(Succeed())
```

## CRD Validation Constraints

These enum constraints are enforced by the API server — do not write controller code that handles
values outside these ranges, as it becomes dead code:

| Field | Valid values |
|-------|-------------|
| `RiakUser.spec.grants[].resource` | `"bucket"`, `"any"` |
| `RiakUser.spec.grants[].permission` | `"read"`, `"write"`, `"delete"`, `"list"`, `"admin"` |

## Riak CLI Format

`riak-admin bucket-type create` requires JSON, not key=value:

```bash
riak-admin bucket-type create mytype '{"props":{"n_val":3}}'
```

The executor's `CreateBucket` method handles this serialisation. String values that parse as a
JSON literal (number, bool) are sent as their native type. An already-active type (or Riak's
built-in `default`) cannot be created, so `CreateBucket` falls back to `bucket-type update`.

**riak-admin exits 0 when a command fails.** Riak's reply is printed instead: a trailing
`error` line (bucket-type commands) or an `{error,Reason}` term (security commands).
`ExecuteRiakAdmin` turns such replies into an error carrying the reason (`riakAdminFailed`);
idempotent callers match the specific reason they tolerate (`role_exists` for add-user,
`unknown_user` for del-user, `already_active`/`default_type` for bucket-type create). Test mocks
should return real riak-admin output rather than a Go error to exercise this path.

### Reconciled Riak state

- `spec.grants` is reconciled: `GrantUserPermissions` grants the spec, reads `print-grants`, and
  revokes anything not in the spec (empty spec revokes all).
- Deleting a RiakUser runs `security del-user` (best effort; skipped when the cluster is
  missing/deleting/not Ready; gives up after `userDeleteGracePeriod`).
- `test/scale` verifies Riak against the CRs on every node (`-verify`, `-verify-only`, `-mutate`,
  `-delete-users-every`); see `docs/scaling.md`.
- `test/scale -soak` (`make soak-test`) holds a constant load for hours, watches for OOM kills, restarts,
  memory and disk, and scales memory/nodes by a unit-tested policy (`soak_policy.go`). Things learned the
  hard way: size the load for the **network** first (`1.04 x ops/s x object size` per node must stay under
  the link, ~90 MB/s on 1 GbE; check `/sys/class/net/*/speed`); load-client and Riak CPU are *requests*, not
  limits, and a nearly full request budget leaves clients `Pending`; run it detached
  (`nohup setsid ... > log &`) because a tool or terminal timeout kills a 4 h run; use `-soak-artifacts`
  to keep the time series and logs, and `hack/soak-report.py` (`make test-soak-report`) to chart them; a
  write that times out may still land, so the client counts it as `landed`, not `corrupt`.

## Container Images

All images are published to **GitHub Container Registry** under `ghcr.io/marthydavid/`:

| Image | Registry path | Base |
|-------|--------------|------|
| Operator | `ghcr.io/marthydavid/openriak-operator:<tag>` | Go 1.27 / distroless static |
| Riak KV 3.0 | `ghcr.io/marthydavid/riak:3.0.16` (alias `3.0`) | amd64 only: UBI8/el8 OTP22.3 |
| Riak KV 3.2 (default, `latest`) | `ghcr.io/marthydavid/riak:3.2.6` (alias `3.2`) | amd64: UBI8/el8 OTP24; arm64: AL2023/graviton2 OTP24 |
| Riak KV 3.4 | `ghcr.io/marthydavid/riak:3.4.2` (alias `3.4`) | UBI9 OTP26, both architectures; RPM compiled from source (`images/riak/source`) because upstream has no 3.4.2 package yet |

The Riak image is built from `images/riak/Dockerfile`, **multi-arch**: amd64 uses a Red Hat UBI
base with the RHEL x86_64 RPM, arm64 uses an Amazon Linux base with the Graviton aarch64 RPM
(installed `--nodeps` with a bundled-ERTS escript symlink). Only RPM-based distributions are
used. 3.4.0's upstream aarch64 RPMs were graviton3/SVE builds that SIGILL on other arm64 CPUs. 3.4.2 is
compiled from the pinned upstream commit instead (`source_commit` in `images/riak/versions.json`, inputs that
upstream follows by branch pinned in `images/riak/source/pins.txt`, unreleased fixes in `images/riak/source/patches`).
Go back to upstream RPMs only once they contain those patches: plain 3.4.2 cannot create a bucket type without a data type
and gives the metrics exporter nothing once Riak security is on.
`images/riak/build.sh <version>` builds any version locally. `images/riak/versions.json` is the single list of
published versions, read by the build, e2e and security workflows. 3.0.18 is ubuntu-only upstream, hence 3.0.16.
3.0.16 has no arm64 image: with `tls.distribution` two of its nodes stop answering each other under load, every time
(`test/scale -dist-tls -stress`; its Graviton package has OTP 22.3.4, the amd64 one 22.3). To publish an architecture,
add it to `platforms`; every workflow follows. amzn2 (3.0.x arm64) needs
openssl11-libs for the libcrypto.so.1.1 the Graviton build links.
Publishing: `build-riak.yml` and `build-operator.yml` build natively per architecture, run the image, push that same
image and only then create the multi-arch tags (`publish` job, needs all of them). Never add a step that rebuilds for
publishing: what is published must be what was tested.
`images/riak/smoke-test.sh <image>` runs one node of an image the way the operator uses it, under containerd's open-file
limit; CI does so for every version and architecture. Do not drop the `ulimit -n 65536` lines (Dockerfile, executor):
an exec'd `riak-admin` otherwise inherits a limit of up to 2^30, which hangs OTP 22 and costs the others over 1 GB.
The operator image is built from the root `Dockerfile` (multi-arch amd64+arm64).

Build locally:

```bash
make docker-build-riak                        # ghcr.io/marthydavid/riak:3.2.6
make docker-push-riak
make docker-build IMG=ghcr.io/marthydavid/openriak-operator:dev
make docker-push  IMG=ghcr.io/marthydavid/openriak-operator:dev
```

### CI workflows

| Workflow | File | Triggers | Pushes to |
|----------|------|----------|-----------|
| Build Operator Image | `.github/workflows/build-operator.yml` | push `main`, tags `v*`, PRs | `ghcr.io/marthydavid/openriak-operator` |
| Build Riak Image | `.github/workflows/build-riak.yml` | push `main`/tags `riak-*` when `images/riak/**` changes, PRs | `ghcr.io/marthydavid/riak` |

Operator tags: semver on `v*` tags, short-SHA on every push, `latest` on `main`.  
Riak tags: patch + minor alias per matrix entry (`3.0.16`/`3.0`, `3.2.6`/`3.2`, `3.4.2`/`3.4`); `latest` follows the 3.2.x default on `main`.  
Same-repo PRs also push **non-production** tags only: `openriak-operator:pr-<N>` (+ short SHA) and `riak:<version>-pr-<N>`. They never write the production tags (`3.2.6`, `3.2`, `latest`). Fork PRs build without pushing (no write token).

The controller's fallback image (when `spec.image` is omitted) is `ghcr.io/marthydavid/riak:3.2.6`.

## Security Notes

### Known False Positive Patterns (do not re-flag these)

| Pattern | Why it's safe |
|---------|--------------|
| Command injection via kubectl exec | `executor.go` uses `exec.CommandContext` with argument array — no shell is invoked; metacharacters are literal |
| `RIAK_CONFIG_*` env var injection | Requires Kubernetes RBAC write access to RiakCluster; env vars are a trusted boundary |
| Config key-value logging in `SetConfig` | Logged Riak node config params contain no credential material; authentication uses mTLS client certificates, which never pass through `SetConfig` |

### Resolved: hardcoded default password

Password authentication was removed entirely: `RiakUser.spec.certificateRef` is required and
users authenticate by mTLS client certificate (CN == username). There is no password field,
no password executor path, and therefore no default password.

## Erlang distribution over TLS (`spec.tls.distribution`)

Implemented in `internal/controller/tls.go` (ConfigMap `<cluster>-dist-tls`, projected volume, `ERL_AFLAGS`,
`clusterDNSNames`). Things that only a live cluster showed, so do not "simplify" them away:

- The distribution client always sends the node's FQDN as SNI and OTP 24 (Riak 3.0/3.2 images) matches SANs
  **literally**, ignoring wildcards. The certificate must therefore list every pod FQDN
  (`<cluster>-<n>.<cluster>-headless.<ns>.svc.cluster.local`); the wildcard alone gives
  `{bad_cert,hostname_check_failed}` and every node crash-loops. `server_name_indication` in the optfile is
  ignored (OTP puts its own first), so it cannot be worked around there.
- `riak_core_dist_mon` crashes on a TLS distribution connection (`inet:setopts` on a process), so
  `ERL_AFLAGS` carries `-riak_core enable_dist_mon false`. `advanced.config` is not an option: the image ships
  one that sets other keys.
- `dist-ca.crt` is the cluster CA only. Never point the distribution at the trust bundle
  (`additionalClientCAs`): an external user CA must not be able to join the cluster as a node.
- `test/scale -dist-tls` (works with `-stress`, `-soak`) verifies `inet_tls` on every node (`DIST-TLS OK`).
  `hack/dist-tls-report.py` draws the plain-vs-TLS charts for `docs/dist-tls-test-results.md`.

### Testing on metal1 (OKD) with a PR build

CI publishes `ghcr.io/marthydavid/openriak-operator:pr-<N>`. **Deploy it by digest, not by tag**: the cluster's
Nexus mirror caches tags and kept serving an older `pr-<N>` after new commits were pushed, so the operator
silently ran old code. Get the digest from the registry (`Accept: application/vnd.oci.image.index.v1+json` against
`ghcr.io/v2/marthydavid/openriak-operator/manifests/pr-<N>`, `docker-content-digest` header) and
`kubectl -n openriak-system set image deploy/openriak-operator '*=ghcr.io/marthydavid/openriak-operator@sha256:...'`.
Apply the CRD from `config/crd/bases` first (server-side apply). A harness run that shows
`clusters 0/3` for minutes is not slow: look at the pods, a crash loop shows within 2-3 minutes.

## Changes that must not restart or split a cluster

- `internal/controller/resize.go`: a revision that changes only the Riak container's resources is applied through
  `pods/resize`, and the pod's `controller-revision-hash` label is then set to the new revision so the StatefulSet
  controller completes the rollout. Never relabel a pod before its status shows the new resources.
- `internal/controller/storage.go`: `volumeClaimTemplates` are immutable. Always write back the existing ones; the
  size is changed on the PVCs.
- `internal/controller/isolation.go`: the Erlang cookie of a running cluster must never change (nodes with different
  cookies split the ring), so only a cluster without a StatefulSet gets a generated one.
- The exporter must not get a Riak user: Riak checks no grants on the AAE fold endpoints (`/erase`), and the
  exporter fetches any URL its caller names.
- `images/riak/scripts/entrypoint.sh`: the stale-lock cleanup must run before Riak starts and only under the volume's flock.
- Only the operator restarts Riak nodes (`internal/controller/rollout.go`): the StatefulSet has `OnDelete`. Never read the end of a rollout
  from `status.currentRevision`. `rollout_sim_test.go` simulates the StatefulSet controller; add interrupted rollouts there.
- Live checks for these: `hack/e2e-rollout.sh`, `hack/e2e-resize.sh`, `hack/e2e-isolation.sh`, `hack/e2e-upgrade.sh`, `hack/e2e-crash.sh`; CI runs them all.
- Never run `go test ./...` or `./test/...` blindly with a real cluster selected: `test/e2e` manages CRDs. It skips unless
  the context is a kind cluster; keep that guard.

## Finalizer Pattern

Every controller follows this order in Reconcile:

1. Get the resource; ignore NotFound
2. **Handle deletion first** (`if !DeletionTimestamp.IsZero()`)
3. Add finalizer if absent
4. Initialise status if empty
5. Do business logic

## Status Reporting

`internal/controller/status.go` holds the shared status helpers. Rules the controllers follow:

- **Status describes what was applied, not what was requested.** `RiakBucket.status.properties`
  is the exact property set sent to `riak-admin`, i.e. `spec.properties` with the typed fields
  (`nVal`/`replicationFactor` → `n_val`, `allowMulti` → `allow_mult`) layered on top by
  `effectiveBucketProperties`. Typed fields win over the same key in `spec.properties`;
  `allow_mult` is only written when `spec.allowMulti` is true, because a plain `false` cannot be
  told apart from "unset".
- **Conditions go through `setCondition`**, which wraps `meta.SetStatusCondition` so
  LastTransitionTime survives unchanged states. It returns whether anything changed — use that to
  skip status writes on paths that requeue every few seconds (`failBucket`, `failUser`, the
  "cluster not ready" waits), otherwise every pending resource writes status continuously.
- **Certificate readiness is not part of the phase.** `RiakUser.status.phase: Ready` means the
  Riak-side identity exists; cert-manager issuance is asynchronous and is reported in
  `certificateReady` / `certificateError` plus the `CertificateReady` condition. The user reconcile
  requeues (30s) until the certificate is observed issued.
- **Cluster status is recomputed from live objects on every reconcile** (10s requeue): pods for
  node health, PVCs (`data-<pod>`) for `storageReady`, the cert-manager Certificate for
  `tlsStatus`, pod container statuses plus the ServiceMonitor for `monitoringStatus`, and the
  namespace's RiakBuckets/RiakUsers for `buckets`/`users`. Lists are sorted by name so the status
  does not churn on map/list ordering.

## Ring size

Use `ring_size` >= 128 (a power of two). A ring is split into whole partitions, so a small ring
cannot be balanced across a few nodes (8 partitions over 3 nodes is 4/2/2 = 50/25/25 %). The Riak
entrypoint defaults to 128, and `test/scale` refuses `-ring-size` below 128 and fails verification
when any node owns more or fewer partitions than `ring_size/nodes` rounded down/up. `ring_size`
cannot be changed on an existing cluster; recreate it.

## Releasing

Releases (operator `v*` tag + chart `chart-v*` tag, version bumps across all references, release
notes, CI verification) are described in the `release` skill: `.claude/skills/release/SKILL.md`.
Ask Claude to "cut a release" and it follows that skill. Always release from `main`.

## graphify

This project has a knowledge graph at graphify-out/ with god nodes, community structure, and cross-file relationships.

Setup: `uv tool install graphifyy` (PyPI name has two y's; or `pipx install graphifyy`), then `make graph`
(`graphify update .`; tree-sitter AST only, no API key, a few seconds). `graphify-out/` is gitignored, so each
checkout builds its own; `graphify hook install` adds git hooks that rebuild it on commit/checkout/merge.
`.graphifyignore` keeps CI workflows, generated CRDs/RBAC and `.claude/` out of the graph. The PreToolUse
hooks in `.claude/settings.json` no-op when graphify is not installed.

Rules:
- When graphify-out/graph.json exists, run `graphify query "<question>"` before your first grep, search or source-file read for a codebase question, and put this rule in every subagent prompt that explores code. Read raw files only for lines the graph or an earlier read already located. Use `graphify path "<A>" "<B>"` for relationships and `graphify explain "<concept>"` for focused concepts. These return a scoped subgraph, usually much smaller than GRAPH_REPORT.md or raw grep output.
- If graphify-out/wiki/index.md exists, use it for broad navigation instead of raw source browsing.
- Read graphify-out/GRAPH_REPORT.md only for broad architecture review or when query/path/explain do not surface enough context.
- After modifying code, run `graphify update .` to keep the graph current (AST-only, no API cost).
- If graphify-out/graph.json is missing, run `make graph` first (or fall back to grep when graphify is not installed).
- Check freshness with the "Built from commit" line in GRAPH_REPORT.md against `git rev-parse HEAD`.
