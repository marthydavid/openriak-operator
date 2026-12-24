package riak

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// ---------- helpers ----------

func clusterWithMembers(members ...string) *riakv1.RiakCluster {
	c := &riakv1.RiakCluster{
		ObjectMeta: metav1.ObjectMeta{Name: "riak", Namespace: "default"},
		Status:     riakv1.RiakClusterStatus{Phase: riakv1.PhaseReady},
	}
	for _, m := range members {
		c.Status.Members = append(c.Status.Members, riakv1.RiakNodeMember{Pod: m, Name: m})
	}
	return c
}

func emptyCluster() *riakv1.RiakCluster {
	return clusterWithMembers()
}

func newManager(runner func(context.Context, string, ...string) (string, error)) *Manager {
	exec := newTestExecutor(runner)
	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	client := fake.NewClientBuilder().WithScheme(scheme).Build()
	return NewManager(exec, client, logr.Discard())
}

// ---------- GetClusterStatus ----------

func TestGetClusterStatus_noMembers(t *testing.T) {
	m := newManager(func(_ context.Context, _ string, _ ...string) (string, error) {
		return "", nil
	})
	_, err := m.GetClusterStatus(context.Background(), emptyCluster())
	if err == nil || !strings.Contains(err.Error(), "no cluster members") {
		t.Fatalf("expected 'no cluster members' error, got: %v", err)
	}
}

func TestGetClusterStatus_withMember(t *testing.T) {
	runner, _ := mockRunner(map[string]string{"status": "riak is running"}, nil)
	m := newManager(runner)

	out, err := m.GetClusterStatus(context.Background(), clusterWithMembers("pod-0"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(out, "riak is running") {
		t.Errorf("unexpected output: %q", out)
	}
}

// ---------- CreateBucketType ----------

func TestCreateBucketType_noMembers(t *testing.T) {
	m := newManager(func(_ context.Context, _ string, _ ...string) (string, error) {
		return "", nil
	})
	err := m.CreateBucketType(context.Background(), emptyCluster(), "mytype", nil)
	if err == nil || !strings.Contains(err.Error(), "no cluster members") {
		t.Fatalf("expected 'no cluster members' error, got: %v", err)
	}
}

func TestCreateBucketType_withMember(t *testing.T) {
	runner, calls := mockRunner(map[string]string{"bucket-type": ""}, nil)
	m := newManager(runner)

	err := m.CreateBucketType(context.Background(), clusterWithMembers("pod-0"), "mytype", map[string]string{"n_val": "3"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var sawCreate bool
	for _, c := range *calls {
		if strings.Contains(strings.Join(c.args, " "), "bucket-type create") {
			sawCreate = true
		}
	}
	if !sawCreate {
		t.Error("expected bucket-type create to be called")
	}
}

// ---------- GrantUserPermissions ----------

func TestGrantUserPermissions_noMembers(t *testing.T) {
	m := newManager(func(_ context.Context, _ string, _ ...string) (string, error) {
		return "", nil
	})
	grants := []riakv1.Grant{{Resource: "any", Permission: "read"}}
	err := m.GrantUserPermissions(context.Background(), emptyCluster(), "alice", grants)
	if err == nil || !strings.Contains(err.Error(), "no cluster members") {
		t.Fatalf("expected 'no cluster members' error, got: %v", err)
	}
}

func TestGrantUserPermissions_empty(t *testing.T) {
	runner, calls := mockRunner(map[string]string{"print-grants": "ok\n"}, nil)
	m := newManager(runner)
	// No grants and nothing granted in Riak: only the current grants are read.
	if err := m.GrantUserPermissions(context.Background(), clusterWithMembers("pod-0"), "alice", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(*calls) != 1 || !strings.Contains(strings.Join((*calls)[0].args, " "), "print-grants alice") {
		t.Errorf("expected a single print-grants read, got %+v", *calls)
	}
}

func TestGrantUserPermissions_batchesByTarget(t *testing.T) {
	runner, calls := mockRunner(map[string]string{"security grant": ""}, nil)
	m := newManager(runner)

	// Two grants on "any" collapse into one call; a bucket grant is a second.
	grants := []riakv1.Grant{
		{Resource: "any", Permission: "read"},
		{Resource: "any", Permission: "write"},
		{Resource: "bucket", Permission: "read", BucketName: "mytype"},
	}
	if err := m.GrantUserPermissions(context.Background(), clusterWithMembers("pod-0"), "alice", grants); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Two grant calls plus one read of the current grants (to revoke stale ones).
	if len(*calls) != 3 {
		t.Fatalf("expected 3 calls (2 grants + print-grants), got %d", len(*calls))
	}
	anyCall := strings.Join((*calls)[0].args, " ")
	if !strings.Contains(anyCall, "security grant riak_kv.get,riak_kv.put on any to alice") {
		t.Errorf("unexpected 'any' call: %s", anyCall)
	}
	bucketCall := strings.Join((*calls)[1].args, " ")
	if !strings.Contains(bucketCall, "security grant riak_kv.get on mytype to alice") {
		t.Errorf("unexpected bucket call: %s", bucketCall)
	}
}

// ---------- CreateUserForCert ----------

func TestManagerCreateUserForCert_noMembers(t *testing.T) {
	m := newManager(func(_ context.Context, _ string, _ ...string) (string, error) {
		return "", nil
	})
	err := m.CreateUserForCert(context.Background(), emptyCluster(), "certuser")
	if err == nil || !strings.Contains(err.Error(), "no cluster members") {
		t.Fatalf("expected 'no cluster members' error, got: %v", err)
	}
}

func TestManagerCreateUserForCert_withMember(t *testing.T) {
	runner, calls := mockRunner(map[string]string{"security": ""}, nil)
	m := newManager(runner)

	err := m.CreateUserForCert(context.Background(), clusterWithMembers("pod-0"), "certuser")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var sawAddUser bool
	for _, c := range *calls {
		if strings.Contains(strings.Join(c.args, " "), "add-user certuser") {
			sawAddUser = true
		}
	}
	if !sawAddUser {
		t.Error("expected add-user certuser to be called")
	}
}

// ---------- AddSecuritySource ----------

func TestManagerAddSecuritySource_noMembers(t *testing.T) {
	m := newManager(func(_ context.Context, _ string, _ ...string) (string, error) {
		return "", nil
	})
	err := m.AddSecuritySource(context.Background(), emptyCluster(), "certuser")
	if err == nil || !strings.Contains(err.Error(), "no cluster members") {
		t.Fatalf("expected 'no cluster members' error, got: %v", err)
	}
}

func TestManagerAddSecuritySource_withMember(t *testing.T) {
	runner, calls := mockRunner(map[string]string{"security add-source": ""}, nil)
	m := newManager(runner)

	err := m.AddSecuritySource(context.Background(), clusterWithMembers("pod-0"), "certuser")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	joined := strings.Join((*calls)[0].args, " ")
	if !strings.Contains(joined, "security add-source certuser 0.0.0.0/0 certificate") {
		t.Errorf("unexpected call args: %s", joined)
	}
}

// ---------- ConfigureNode ----------

func TestConfigureNode_logsErrorAndContinues(t *testing.T) {
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		return "", errors.New("config set failed")
	}
	m := newManager(runner)

	// Should return nil even when all config set calls fail (errors are logged, not returned).
	err := m.ConfigureNode(context.Background(), "ns", "pod-0", map[string]string{"key": "val"})
	if err != nil {
		t.Fatalf("ConfigureNode should not return an error on config set failure, got: %v", err)
	}
}

func TestConfigureNode_setsEachKey(t *testing.T) {
	runner, calls := mockRunner(map[string]string{"config set": ""}, nil)
	m := newManager(runner)

	cfg := map[string]string{"ring_size": "64", "storage_backend": "bitcask"}
	if err := m.ConfigureNode(context.Background(), "ns", "pod-0", cfg); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Should have one call per config key
	if len(*calls) != 2 {
		t.Errorf("expected 2 config set calls, got %d", len(*calls))
	}
}

// ---------- ReconcileMembership ----------

const (
	seedNode = "riak@riak-0.riak-headless.default.svc.cluster.local"
	soloFmt  = "================================= Membership ==================================\n" +
		"Status     Ring    Pending    Node\n" +
		"-------------------------------------------------------------------------------\n" +
		"valid     100.0%%      --      %s\n" +
		"-------------------------------------------------------------------------------\n" +
		"Valid:1 / Leaving:0 / Exiting:0 / Joining:0 / Down:0\n"
)

func memberTable(nodes ...string) string {
	out := "Status     Ring    Pending    Node\n---------------\n"
	for _, n := range nodes {
		out += "valid      33.3%      --      " + n + "\n"
	}
	return out
}

// planOf is the reply of `riak-admin cluster plan` for the given rows.
func planOf(rows ...string) string {
	rule := strings.Repeat("-", 79) + "\n"
	return "=============================== Staged Changes ================================\n" +
		"Action         Details(s)\n" + rule + strings.Join(rows, "\n") + "\n" + rule +
		"\n\nNOTE: Applying these changes will result in 1 cluster transition\n\n" + memberTable(nodeOf("riak-0"))
}

func newMembershipManager(runner func(context.Context, string, ...string) (string, error)) *Manager {
	return NewManager(newTestExecutor(runner), nil, logr.Discard())
}

func membershipCluster() *riakv1.RiakCluster {
	return &riakv1.RiakCluster{ObjectMeta: metav1.ObjectMeta{Name: "riak", Namespace: "default"}}
}

func nodeOf(pod string) string {
	return "riak@" + pod + ".riak-headless.default.svc.cluster.local"
}

func TestReconcileMembership_joinsStandaloneNodes(t *testing.T) {
	var cmds []string
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		cmds = append(cmds, joined)
		if strings.HasSuffix(joined, "member-status") {
			// every pod is its own ring
			for _, p := range []string{"riak-0", "riak-1", "riak-2"} {
				if strings.Contains(joined, " "+p+" ") {
					return memberTable(nodeOf(p)), nil
				}
			}
		}
		if strings.HasSuffix(joined, "cluster plan") {
			return planOf("join           '"+nodeOf("riak-1")+"'", "join           '"+nodeOf("riak-2")+"'"), nil
		}
		if strings.HasSuffix(joined, "cluster commit") {
			return "Cluster changes committed\n", nil
		}
		return "", nil
	}
	formed, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1", "riak-2"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if formed {
		t.Error("cluster must not be reported formed in the same pass that staged joins")
	}
	var joins, plan, commit int
	for _, c := range cmds {
		switch {
		case strings.Contains(c, "cluster join "+seedNode):
			joins++
			if !strings.Contains(c, " riak-1 ") && !strings.Contains(c, " riak-2 ") {
				t.Errorf("join must run on the joining node, ran: %s", c)
			}
		case strings.HasSuffix(c, "cluster plan"):
			plan++
		case strings.HasSuffix(c, "cluster commit"):
			commit++
		}
	}
	if joins != 2 || plan != 1 || commit != 1 {
		t.Errorf("want 2 joins, 1 plan, 1 commit; got %d/%d/%d\n%s", joins, plan, commit, strings.Join(cmds, "\n"))
	}
}

// fakeRing plays a seed riak-0 and riak-1, which may be standalone or in the seed's ring.
type fakeRing struct {
	seed, peer       string // member-status as seen by riak-0 and riak-1
	plan, commit     []string
	joins, commits   int
	onJoin, onCommit func(*fakeRing)
}

func (f *fakeRing) run(_ context.Context, _ string, args ...string) (string, error) {
	next := func(replies *[]string) string {
		r := (*replies)[0]
		if len(*replies) > 1 {
			*replies = (*replies)[1:]
		}
		return r
	}
	cmd := strings.Join(args, " ")
	switch {
	case strings.Contains(cmd, "cluster join"):
		f.joins++
		if f.onJoin != nil {
			f.onJoin(f)
		}
		return "Success: staged join request\n", nil
	case strings.HasSuffix(cmd, "cluster plan"):
		return next(&f.plan), nil
	case strings.HasSuffix(cmd, "cluster commit"):
		f.commits++
		r := next(&f.commit)
		if f.onCommit != nil && strings.Contains(r, "committed") {
			f.onCommit(f)
		}
		return r, nil
	case strings.Contains(cmd, " riak-1 "):
		return f.peer, nil
	}
	return f.seed, nil
}

func (f *fakeRing) reconcile() (bool, error) {
	return newMembershipManager(f.run).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1"})
}

const committed = "Cluster changes committed\n"

var (
	joinRow      = "join           '" + nodeOf("riak-1") + "'"
	joiningTable = memberTable(nodeOf("riak-0")) + "joining     0.0%      --      " + nodeOf("riak-1") + "\n"
	formedTable  = memberTable(nodeOf("riak-0"), nodeOf("riak-1"))
)

// Riak refuses to plan and commit while the ring still converges from the joins, with exit status 0.
// The nodes then already show up in the seed's ring, so nothing ever committed the joins.
func TestReconcileMembership_retriesUntilRiakCommits(t *testing.T) {
	f := &fakeRing{
		seed: memberTable(nodeOf("riak-0")), peer: memberTable(nodeOf("riak-1")),
		plan:     []string{"Cannot plan until cluster state has converged.\n", planOf(joinRow)},
		commit:   []string{"Cannot commit until cluster state has converged.\n", committed},
		onJoin:   func(f *fakeRing) { f.seed, f.peer = joiningTable, joiningTable },
		onCommit: func(f *fakeRing) { f.seed, f.peer = formedTable, formedTable },
	}
	for pass, wantErr := range []string{"Cannot plan until", "Cannot commit until", "", ""} {
		formed, err := f.reconcile()
		if (err == nil) != (wantErr == "") || err != nil && !strings.Contains(err.Error(), wantErr) {
			t.Errorf("pass %d: want error %q, got %v", pass, wantErr, err)
		}
		if formed != (pass == 3) {
			t.Errorf("pass %d: formed=%v", pass, formed)
		}
	}
	if f.joins != 1 || f.commits != 2 {
		t.Errorf("want 1 join and 2 commits, got %d and %d", f.joins, f.commits)
	}
}

// The seed has not heard of the join yet, or it is committed and shows as joining for a moment.
func TestReconcileMembership_nothingStagedIsNoError(t *testing.T) {
	f := &fakeRing{seed: joiningTable, peer: joiningTable, plan: []string{"There are no staged changes\n"}}
	if formed, err := f.reconcile(); formed || err != nil || f.commits != 0 {
		t.Errorf("want nothing to happen, got formed=%v, %v, %d commits", formed, err, f.commits)
	}
}

// A commit applies the whole plan: changes a person staged, and joins of pods that are gone.
func TestReconcileMembership_commitsOnlyItsOwnJoins(t *testing.T) {
	for _, row := range []string{
		"leave          '" + nodeOf("riak-0") + "'",
		"force-replace  '" + nodeOf("riak-0") + "' with '" + nodeOf("riak-1") + "'",
		"join           '" + nodeOf("riak-4") + "'",
		"join           '" + nodeOf("riak-11") + "'",
		"resize-ring    64 to 128 partitions",
	} {
		f := &fakeRing{seed: joiningTable, peer: joiningTable, plan: []string{planOf(joinRow, row)}, commit: []string{committed}}
		formed, err := f.reconcile()
		if formed || f.commits != 0 || err == nil || !strings.Contains(err.Error(), strings.Fields(row)[0]) ||
			!strings.Contains(err.Error(), "cluster clear") {
			t.Errorf("%s: want a refusal that names it, got formed=%v, %d commits, %v", row, formed, f.commits, err)
		}
	}
}

// A pod that lost its volume while joining is a ring of its own again: committing its old join would
// report a formed cluster with one node outside.
func TestReconcileMembership_joinsAgainAfterDataLoss(t *testing.T) {
	f := &fakeRing{
		seed: joiningTable, peer: memberTable(nodeOf("riak-1")), plan: []string{planOf(joinRow)}, commit: []string{committed},
		onJoin: func(f *fakeRing) { f.peer = joiningTable },
	}
	if formed, err := f.reconcile(); formed || err != nil || f.joins != 1 || f.commits != 1 {
		t.Errorf("want a new join and a commit, got formed=%v, %v, %d joins, %d commits", formed, err, f.joins, f.commits)
	}
}

func TestParseMemberStatus_nodeWithLocation(t *testing.T) {
	got := parseMemberStatus("valid     100.0%      --      " + nodeOf("riak-0") + " (rack 1)\n")
	if len(got) != 1 || got[0].Node != nodeOf("riak-0") {
		t.Errorf("a node with a location is still a member, got %v", got)
	}
}

func TestReconcileMembership_alreadyFormed(t *testing.T) {
	var cmds []string
	all := memberTable(nodeOf("riak-0"), nodeOf("riak-1"), nodeOf("riak-2"))
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		cmds = append(cmds, strings.Join(args, " "))
		return all, nil
	}
	formed, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1", "riak-2"})
	if err != nil || !formed {
		t.Fatalf("want formed=true, got %v err=%v", formed, err)
	}
	for _, c := range cmds {
		if strings.Contains(c, "cluster join") || strings.Contains(c, "cluster plan") || strings.Contains(c, "cluster commit") {
			t.Errorf("an already formed cluster must not be touched, ran: %s", c)
		}
	}
}

func TestReconcileMembership_peerAlreadyInSeedRingIsNotRejoined(t *testing.T) {
	// riak-2 reports a ring of itself, but the seed already lists it as a member
	// (join committed, ring still propagating): it must not be joined again.
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, " riak-2 ") {
			return memberTable(nodeOf("riak-2")), nil
		}
		return memberTable(nodeOf("riak-0"), nodeOf("riak-1"), nodeOf("riak-2")), nil
	}
	formed, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1", "riak-2"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !formed {
		t.Error("riak-2 is already in the seed's ring, cluster is formed")
	}
}

func TestReconcileMembership_seedMemberStatusError(t *testing.T) {
	runner := func(_ context.Context, _ string, _ ...string) (string, error) {
		return "", errors.New("exec failed")
	}
	if _, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1"}); err == nil {
		t.Fatal("expected an error when the seed cannot be queried")
	}
}

func TestReconcileMembership_seedNotInMemberStatus(t *testing.T) {
	runner := func(_ context.Context, _ string, _ ...string) (string, error) {
		return memberTable("riak@other"), nil
	}
	_, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1"})
	if err == nil {
		t.Fatal("expected an error when the seed node is not listed")
	}
	if !strings.Contains(err.Error(), "valid riak@other") {
		t.Errorf("error should list what the seed reported: %v", err)
	}
}

// A seed running under a name riak-admin cannot reach (issue #59: a node that
// came up as riak@<pod> instead of its FQDN) answers member-status with the
// release script's "not responding to pings" and exit 0. That must surface as a
// member-status error naming the node, not as an empty member list.
func TestReconcileMembership_seedNotResponding(t *testing.T) {
	runner := func(_ context.Context, _ string, _ ...string) (string, error) {
		return "Node riak@riak-0 is not responding to pings", nil
	}
	_, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1"})
	if err == nil {
		t.Fatal("expected an error when the seed does not respond")
	}
	if !strings.Contains(err.Error(), "member-status on seed riak-0") ||
		!strings.Contains(err.Error(), "Node riak@riak-0 is not responding to pings") {
		t.Errorf("error should carry riak-admin's reply: %v", err)
	}
}

func TestReconcileMembership_joinError(t *testing.T) {
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "cluster join") {
			return "", errors.New("join failed")
		}
		if strings.Contains(joined, " riak-1 ") {
			return memberTable(nodeOf("riak-1")), nil
		}
		return memberTable(nodeOf("riak-0")), nil
	}
	if _, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1"}); err == nil {
		t.Fatal("expected join error")
	}
}

func TestReconcileMembership_planAndCommitErrors(t *testing.T) {
	for _, failing := range []string{"cluster plan", "cluster commit"} {
		runner := func(_ context.Context, _ string, args ...string) (string, error) {
			joined := strings.Join(args, " ")
			if strings.HasSuffix(joined, failing) {
				return "", errors.New("boom")
			}
			if strings.Contains(joined, " riak-1 ") && strings.HasSuffix(joined, "member-status") {
				return memberTable(nodeOf("riak-1")), nil
			}
			if strings.HasSuffix(joined, "member-status") {
				return memberTable(nodeOf("riak-0")), nil
			}
			return "", nil
		}
		if _, err := newMembershipManager(runner).ReconcileMembership(
			context.Background(), membershipCluster(), []string{"riak-0", "riak-1"}); err == nil {
			t.Errorf("expected error when %q fails", failing)
		}
	}
}

func TestReconcileMembership_peerMemberStatusError(t *testing.T) {
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		if strings.Contains(strings.Join(args, " "), " riak-1 ") {
			return "", errors.New("peer down")
		}
		return memberTable(nodeOf("riak-0")), nil
	}
	if _, err := newMembershipManager(runner).ReconcileMembership(
		context.Background(), membershipCluster(), []string{"riak-0", "riak-1"}); err == nil {
		t.Fatal("expected error when a peer cannot be queried")
	}
}

func TestParseMemberStatus(t *testing.T) {
	out := fmt.Sprintf(soloFmt, "riak@a.b.c")
	got := parseMemberStatus(out)
	if len(got) != 1 || got[0].Status != "valid" || got[0].Node != "riak@a.b.c" {
		t.Fatalf("unexpected parse: %+v", got)
	}
	if got := parseMemberStatus("garbage\nnot riak@x a b\n"); len(got) != 0 {
		t.Fatalf("expected no members, got %+v", got)
	}
}

// ---------- grants reconciliation ----------

const printGrantsTable = `Dedicated permissions (user/u1)

+---------------+----------+----------------------------------------+
|     type      |  bucket  |                 grants                 |
+---------------+----------+----------------------------------------+
|scale-c000-t001|bucket-005|              riak_kv.put               |
|       *       |    *     |              riak_kv.get               |
|scale-c000-t002|    *     |      riak_kv.get, riak_kv.delete,      |
|               |          |         riak_kv.list_buckets,          |
|               |          |     riak_kv.put, riak_kv.list_keys     |
+---------------+----------+----------------------------------------+

Cumulative permissions (user/u1)

+---------------+----------+----------------------------------------+
|     type      |  bucket  |                 grants                 |
+---------------+----------+----------------------------------------+
|ignored        |    *     |              riak_kv.get               |
+---------------+----------+----------------------------------------+
`

func TestParseDedicatedGrants(t *testing.T) {
	got := parseDedicatedGrants(printGrantsTable)
	if len(got) != 3 {
		t.Fatalf("want 3 entries (cumulative section ignored), got %+v", got)
	}
	if got[0].Type != "scale-c000-t001" || got[0].Bucket != "bucket-005" || len(got[0].Tokens) != 1 {
		t.Errorf("unexpected first entry: %+v", got[0])
	}
	if got[1].Type != "*" || got[1].Bucket != "*" {
		t.Errorf("`on any` must parse as * *, got %+v", got[1])
	}
	if len(got[2].Tokens) != 5 {
		t.Errorf("wrapped rows must merge into one entry with 5 tokens, got %+v", got[2])
	}
	if len(parseDedicatedGrants("ok\n")) != 0 {
		t.Error("output without a table must yield no entries")
	}
}

func TestGrantKey(t *testing.T) {
	cases := []struct{ resource, bucket, want string }{
		{"any", "", "* *"},
		{"bucket", "t1", "t1 *"},
		{"bucket", "t1 b1", "t1 b1"},
	}
	for _, c := range cases {
		got, err := grantKey(c.resource, c.bucket)
		if err != nil || got != c.want {
			t.Errorf("grantKey(%q,%q) = %q, %v; want %q", c.resource, c.bucket, got, err, c.want)
		}
	}
	if _, err := grantKey("bucket", "  "); err == nil {
		t.Error("an empty bucket target must be rejected")
	}
}

func TestGrantUserPermissions_revokesStaleGrants(t *testing.T) {
	var cmds []string
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		cmds = append(cmds, joined)
		if strings.Contains(joined, "print-grants") {
			return printGrantsTable, nil
		}
		return "", nil
	}
	// Spec keeps only: read on type scale-c000-t002. Everything else in Riak is stale.
	err := newMembershipManager(runner).GrantUserPermissions(context.Background(), clusterWithMembers("riak-0"), "u1",
		[]riakv1.Grant{{Resource: "bucket", BucketName: "scale-c000-t002", Permission: "read"}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	var revokes []string
	for _, c := range cmds {
		if strings.Contains(c, "security revoke") {
			revokes = append(revokes, c[strings.Index(c, "security revoke"):])
		}
	}
	want := []string{
		"security revoke riak_kv.put on scale-c000-t001 bucket-005 from u1",
		"security revoke riak_kv.get on any from u1",
		"security revoke riak_kv.delete,riak_kv.list_buckets,riak_kv.put,riak_kv.list_keys on scale-c000-t002 from u1",
	}
	if strings.Join(revokes, "\n") != strings.Join(want, "\n") {
		t.Errorf("revokes:\n%s\nwant:\n%s", strings.Join(revokes, "\n"), strings.Join(want, "\n"))
	}
}

func TestGrantUserPermissions_nothingStaleNoRevoke(t *testing.T) {
	var cmds []string
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		cmds = append(cmds, joined)
		if strings.Contains(joined, "print-grants") {
			return printGrantsTable, nil
		}
		return "", nil
	}
	err := newMembershipManager(runner).GrantUserPermissions(context.Background(), clusterWithMembers("riak-0"), "u1",
		[]riakv1.Grant{
			{Resource: "bucket", BucketName: "scale-c000-t001 bucket-005", Permission: "write"},
			{Resource: "any", Permission: "read"},
			{Resource: "bucket", BucketName: "scale-c000-t002", Permission: "admin"},
		})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, c := range cmds {
		if strings.Contains(c, "security revoke") {
			t.Errorf("grants already match the spec, nothing may be revoked: %s", c)
		}
	}
}

func TestGrantUserPermissions_emptySpecRevokesAll(t *testing.T) {
	var revokes int
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "print-grants") {
			return printGrantsTable, nil
		}
		if strings.Contains(joined, "security revoke") {
			revokes++
		}
		return "", nil
	}
	if err := newMembershipManager(runner).GrantUserPermissions(
		context.Background(), clusterWithMembers("riak-0"), "u1", nil); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if revokes != 3 {
		t.Errorf("an empty spec must revoke every grant, got %d revokes", revokes)
	}
}

func TestGrantUserPermissions_errors(t *testing.T) {
	ok := func(_ context.Context, _ string, _ ...string) (string, error) { return "", nil }
	if err := newMembershipManager(ok).GrantUserPermissions(context.Background(), membershipCluster(), "u1", nil); err == nil {
		t.Error("expected an error without cluster members")
	}
	if err := newMembershipManager(ok).GrantUserPermissions(context.Background(), clusterWithMembers("riak-0"), "u1",
		[]riakv1.Grant{{Resource: "bucket", Permission: "read"}}); err == nil {
		t.Error("expected an error for a bucket grant without a target")
	}
	fail := func(cmd string) func(context.Context, string, ...string) (string, error) {
		return func(_ context.Context, _ string, args ...string) (string, error) {
			if strings.Contains(strings.Join(args, " "), cmd) {
				return "", errors.New("boom")
			}
			if strings.Contains(strings.Join(args, " "), "print-grants") {
				return printGrantsTable, nil
			}
			return "", nil
		}
	}
	spec := []riakv1.Grant{{Resource: "any", Permission: "read"}}
	for _, cmd := range []string{"security grant", "print-grants", "security revoke"} {
		if err := newMembershipManager(fail(cmd)).GrantUserPermissions(
			context.Background(), clusterWithMembers("riak-0"), "u1", spec); err == nil {
			t.Errorf("expected an error when %q fails", cmd)
		}
	}
}

func TestDeleteUser(t *testing.T) {
	var got string
	runner := func(_ context.Context, _ string, args ...string) (string, error) {
		got = strings.Join(args, " ")
		return "", nil
	}
	m := newMembershipManager(runner)
	if err := m.DeleteUser(context.Background(), clusterWithMembers("riak-0"), "u1"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(got, "security del-user u1") {
		t.Errorf("expected del-user, ran %q", got)
	}
	if err := m.DeleteUser(context.Background(), membershipCluster(), "u1"); err == nil {
		t.Error("expected an error without cluster members")
	}
}
