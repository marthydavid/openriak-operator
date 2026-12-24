package riak

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Manager handles Riak cluster management operations.
type Manager struct {
	executor  *Executor
	k8sClient client.Client
	log       logr.Logger
}

// NewManager creates a new Riak cluster manager.
func NewManager(executor *Executor, k8sClient client.Client, log logr.Logger) *Manager {
	return &Manager{
		executor:  executor,
		k8sClient: k8sClient,
		log:       log,
	}
}

// GetClusterStatus retrieves the status of a Riak cluster.
func (m *Manager) GetClusterStatus(ctx context.Context, cluster *riakv1.RiakCluster) (string, error) {
	if len(cluster.Status.Members) == 0 {
		return "", fmt.Errorf("no cluster members available")
	}

	pod := cluster.Status.Members[0].Pod
	return m.executor.GetStatus(ctx, cluster.Namespace, pod, "riak")
}

// ReconcileMembership joins every standalone node into the ring of the seed
// pod <cluster>-0 and reports whether all of podNames are now valid members.
//
// A freshly started Riak node is its own one-member ring, so nothing forms a
// multi-node cluster until the operator runs `riak-admin cluster join` on each
// joining node and then plans and commits once. Node names are read from
// member-status rather than built from the pod name, so the cluster DNS domain
// never has to be guessed. It is idempotent: a pod already in the seed's ring is
// left alone, so it is safe to call on every reconcile. A join that was staged but
// not committed is committed by a later call.
func (m *Manager) ReconcileMembership(ctx context.Context, cluster *riakv1.RiakCluster, podNames []string) (bool, error) {
	seed := cluster.Name + "-0"
	seedMembers, err := m.executor.MemberStatus(ctx, cluster.Namespace, seed, "riak")
	if err != nil {
		return false, fmt.Errorf("member-status on seed %s: %w", seed, err)
	}

	seedNode := ""
	inSeedRing := make(map[string]string, len(seedMembers)) // node name -> status
	valid := 0
	for _, mem := range seedMembers {
		inSeedRing[mem.Node] = mem.Status
		if mem.Status == memberStatusValid {
			valid++
		}
		if isNodeOf(mem.Node, seed) {
			seedNode = mem.Node
		}
	}
	if seedNode == "" {
		// Name what the seed did report: a node that lists only other members, or
		// none, is not one the operator can join peers to (issue #59).
		seen := make([]string, 0, len(seedMembers))
		for _, mem := range seedMembers {
			seen = append(seen, mem.Status+" "+mem.Node)
		}
		return false, fmt.Errorf("seed node for %s not found in member-status (members: [%s])",
			seed, strings.Join(seen, ", "))
	}

	uncommitted := false
	for _, pod := range podNames {
		if pod == seed {
			continue
		}
		members, err := m.executor.MemberStatus(ctx, cluster.Namespace, pod, "riak")
		if err != nil {
			return false, fmt.Errorf("member-status on %s: %w", pod, err)
		}
		if len(members) != 1 {
			// It sees other members: either it is in the seed's ring, perhaps with its join still
			// to be committed, or in a stray ring that needs a person and is left alone.
			for _, mem := range members {
				if isNodeOf(mem.Node, pod) && inSeedRing[mem.Node] == memberStatusJoining {
					uncommitted = true
				}
			}
			continue
		}
		// A standalone node (a ring of exactly itself) is joined. If the seed has it as joining, it
		// lost its data since: committing that join would leave it outside the ring it is counted in.
		// Any other status is a committed join the node has not heard of yet.
		if status := inSeedRing[members[0].Node]; status != "" && status != memberStatusJoining {
			continue
		}
		m.log.Info("joining node to cluster", "cluster", cluster.Name, "pod", pod, "target", seedNode)
		if err := m.executor.JoinCluster(ctx, cluster.Namespace, pod, "riak", seedNode); err != nil {
			return false, fmt.Errorf("join %s: %w", pod, err)
		}
		uncommitted = true
	}

	if uncommitted {
		// Re-check on the next reconcile once the ring settles.
		return false, m.commitJoins(ctx, cluster.Namespace, seed, podNames)
	}
	return valid == len(podNames), nil
}

// isNodeOf reports whether an Erlang node name (riak@<pod>[.<domain>]) belongs to the pod.
func isNodeOf(node, pod string) bool {
	return strings.HasPrefix(node+".", "riak@"+pod+".")
}

// commitJoins plans and commits the staged joins of podNames. Riak refuses both while the ring has
// not converged, which is likely right after a join, and riak-admin exits 0 all the same: only its
// reply tells. The caller tries again on the next reconcile.
//
// A commit applies everything that is staged. It must not carry out what someone else staged, nor
// add a node whose pod is gone: Riak would give it partitions and never settle again.
func (m *Manager) commitJoins(ctx context.Context, namespace, seed string, podNames []string) error {
	plan, err := m.executor.ExecuteRiakAdmin(ctx, namespace, seed, "riak", "cluster", "plan")
	if err != nil {
		return fmt.Errorf("cluster plan: %w", err)
	}
	if strings.Contains(plan, "There are no staged changes") {
		return nil // the seed has not heard of the join yet, or it is committed already
	}
	changes, ok := stagedChanges(plan)
	if !ok {
		return fmt.Errorf("riak has not planned the joins yet, trying again: %s", compactOutput(plan))
	}
	for _, change := range changes {
		f := strings.Fields(change)
		if len(f) != 2 || f[0] != "join" || !slices.ContainsFunc(podNames, func(pod string) bool {
			return isNodeOf(strings.Trim(f[1], "'"), pod)
		}) {
			return fmt.Errorf("not committing the joins, because this is staged as well: %q; "+
				"commit it yourself, or drop everything staged with riak-admin cluster clear", strings.Join(f, " "))
		}
	}
	reply, err := m.executor.ExecuteRiakAdmin(ctx, namespace, seed, "riak", "cluster", "commit")
	if err != nil {
		return fmt.Errorf("cluster commit: %w", err)
	}
	if !strings.Contains(reply, "Cluster changes committed") {
		return fmt.Errorf("riak has not committed the joins yet, trying again: %s", compactOutput(reply))
	}
	return nil
}

// stagedChanges returns the rows of the first table of `riak-admin cluster plan`, or false if the
// reply has none:
//
//	=============================== Staged Changes ================================
//	Action         Details(s)
//	-------------------------------------------------------------------------------
//	join           'riak@riak-1.riak-headless.ns.svc.cluster.local'
//	-------------------------------------------------------------------------------
func stagedChanges(plan string) ([]string, bool) {
	_, table, found := strings.Cut(plan, "Staged Changes")
	if !found {
		return nil, false
	}
	var rows []string
	rules := 0
	for _, line := range strings.Split(table, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "---"):
			if rules++; rules == 2 {
				return rows, len(rows) > 0
			}
		case rules == 1 && line != "":
			rows = append(rows, line)
		}
	}
	return nil, false
}

// ConfigureNode sets Riak configuration for a specific node.
func (m *Manager) ConfigureNode(ctx context.Context, namespace, podName string, config map[string]string) error {
	m.log.V(2).Info("configuring node", "pod", podName, "config", config)

	for key, value := range config {
		_, err := m.executor.ExecuteRiakAdmin(ctx, namespace, podName, "riak",
			"config", "set", key, value)
		if err != nil {
			m.log.Error(err, "failed to set config", "key", key, "value", value)
		}
	}

	return nil
}

// CreateBucketType creates a bucket type in the cluster.
func (m *Manager) CreateBucketType(ctx context.Context, cluster *riakv1.RiakCluster, bucketType string, properties map[string]string) error {
	if len(cluster.Status.Members) == 0 {
		return fmt.Errorf("no cluster members available")
	}

	pod := cluster.Status.Members[0].Pod
	return m.executor.CreateBucket(ctx, cluster.Namespace, pod, "riak", bucketType, "", properties)
}

// grantKey is the identity of a grant target as Riak reports it (type, bucket),
// with "*" for "any" and for a whole bucket type.
func grantKey(resource, bucket string) (string, error) {
	target, err := grantTarget(resource, bucket)
	if err != nil {
		return "", err
	}
	switch {
	case target[0] == resourceAny:
		return "* *", nil
	case len(target) == 1:
		return target[0] + " *", nil
	default:
		return target[0] + " " + target[1], nil
	}
}

// GrantUserPermissions makes the user's Riak grants equal the spec: it applies
// every desired grant (batched by target: one riak-admin call per distinct
// resource/bucket) and then revokes anything Riak holds that the spec no longer
// lists, so removing a grant from the RiakUser actually removes the access.
func (m *Manager) GrantUserPermissions(ctx context.Context, cluster *riakv1.RiakCluster, username string, grants []riakv1.Grant) error {
	if len(cluster.Status.Members) == 0 {
		return fmt.Errorf("no cluster members available")
	}
	pod := cluster.Status.Members[0].Pod

	type target struct{ resource, bucket string }
	var order []target
	perms := map[target][]string{}
	for _, g := range grants {
		t := target{g.Resource, g.BucketName}
		if _, ok := perms[t]; !ok {
			order = append(order, t)
		}
		perms[t] = append(perms[t], g.Permission)
	}

	desired := map[string]map[string]bool{} // grantKey -> permission tokens
	for _, t := range order {
		if err := m.executor.GrantPermissions(ctx, cluster.Namespace, pod, "riak",
			username, t.resource, t.bucket, perms[t]); err != nil {
			return err
		}
		key, err := grantKey(t.resource, t.bucket)
		if err != nil {
			return err
		}
		if desired[key] == nil {
			desired[key] = map[string]bool{}
		}
		for _, tok := range permissionTokens(perms[t]) {
			desired[key][tok] = true
		}
	}

	current, err := m.executor.GetUserGrants(ctx, cluster.Namespace, pod, "riak", username)
	if err != nil {
		return fmt.Errorf("read current grants: %w", err)
	}
	for _, entry := range current {
		var stale []string
		for _, tok := range entry.Tokens {
			if !desired[entry.Type+" "+entry.Bucket][tok] {
				stale = append(stale, tok)
			}
		}
		if len(stale) == 0 {
			continue
		}
		m.log.Info("revoking grants no longer in spec", "user", username,
			"type", entry.Type, "bucket", entry.Bucket, "permissions", stale)
		resource, bucket := "bucket", entry.Type
		switch {
		case entry.Type == "*":
			resource, bucket = resourceAny, ""
		case entry.Bucket != "*":
			bucket = entry.Type + " " + entry.Bucket
		}
		if err := m.executor.RevokePermissions(ctx, cluster.Namespace, pod, "riak",
			username, resource, bucket, stale); err != nil {
			return err
		}
	}
	return nil
}

// DeleteUser removes the user (and with it its grants and sources) from Riak.
func (m *Manager) DeleteUser(ctx context.Context, cluster *riakv1.RiakCluster, username string) error {
	if len(cluster.Status.Members) == 0 {
		return fmt.Errorf("no cluster members available")
	}
	return m.executor.DeleteUser(ctx, cluster.Namespace, cluster.Status.Members[0].Pod, "riak", username)
}

// CreateUserForCert creates a Riak user configured for certificate-based authentication.
func (m *Manager) CreateUserForCert(ctx context.Context, cluster *riakv1.RiakCluster, username string) error {
	if len(cluster.Status.Members) == 0 {
		return fmt.Errorf("no cluster members available")
	}

	pod := cluster.Status.Members[0].Pod
	return m.executor.CreateUserForCert(ctx, cluster.Namespace, pod, "riak", username)
}

// EnableSecurity enables Riak's security subsystem on the cluster. It is run once
// per cluster (guarded by RiakCluster.Status.SecurityEnabled), not per user,
// because repeatedly toggling security on a live node bounces its client listeners
// and destabilises it under load.
func (m *Manager) EnableSecurity(ctx context.Context, cluster *riakv1.RiakCluster) error {
	if len(cluster.Status.Members) == 0 {
		return fmt.Errorf("no cluster members available")
	}

	pod := cluster.Status.Members[0].Pod
	return m.executor.EnableSecurity(ctx, cluster.Namespace, pod, "riak")
}

// AddSecuritySource registers the certificate security source for a user.
func (m *Manager) AddSecuritySource(ctx context.Context, cluster *riakv1.RiakCluster, username string) error {
	if len(cluster.Status.Members) == 0 {
		return fmt.Errorf("no cluster members available")
	}

	pod := cluster.Status.Members[0].Pod
	return m.executor.AddSecuritySource(ctx, cluster.Namespace, pod, "riak", username)
}
