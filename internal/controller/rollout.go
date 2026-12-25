/*
Copyright 2026 OpenRiak Contributors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
	"github.com/marthydavid/openriak-operator/internal/riak"
)

// Rolling restart of the Riak nodes.
//
// The StatefulSet's own rolling update moves on as soon as a restarted pod is Ready, which for
// Riak only means the protobuf port accepts connections: handoff to the node that just came back
// may still be running, so restarting the next node would take a second replica of some
// partitions away. Like Strimzi (brokers only restart when partitions are in sync) and CNPG (one
// instance at a time, only when the others are healthy), the operator therefore restarts the nodes
// itself. The StatefulSet has the update strategy OnDelete: it creates every pod from the latest
// template but never removes one because the template changed. reconcileRollout removes the pods
// that are not on the latest revision, one at a time, highest ordinal first (the seed <name>-0
// last), and only when the cluster is settled (clusterSettled).
//
// Which pods are outdated is read from the pods. status.currentRevision of the StatefulSet does not
// help: with OnDelete some Kubernetes versions never update it.
const (
	conditionUpdateInProgress = "UpdateInProgress"
	conditionRolloutBlocked   = "RolloutBlocked"
	conditionRolloutStalled   = "RolloutStalled"

	statefulSetRevisionLabel = "controller-revision-hash"
	defaultRolloutStall      = 30 * time.Minute

	// brokenPodAfter is how long a pod is not Ready before the rollout takes it for broken rather
	// than for starting.
	brokenPodAfter = 5 * time.Minute
)

// rolloutPod is what the rollout needs to know about one Riak pod.
type rolloutPod struct {
	ordinal       int32
	name          string
	revision      string
	ready         bool
	notReadySince time.Time
	pod           *corev1.Pod
}

// revisionKnown reports whether status.updateRevision describes the template in the spec.
func revisionKnown(sts *appsv1.StatefulSet) bool {
	return sts.Status.UpdateRevision != "" && sts.Status.ObservedGeneration >= sts.Generation
}

// outdatedPods returns the pods that are not on the revision, highest ordinal first.
func outdatedPods(pods []rolloutPod, revision string) []rolloutPod {
	var out []rolloutPod
	for _, p := range pods {
		if p.revision != revision {
			out = append(out, p)
		}
	}
	slices.SortFunc(out, func(a, b rolloutPod) int { return int(b.ordinal - a.ordinal) })
	return out
}

// brokenPod returns the outdated pod to replace although the cluster is not settled, if there is one:
// it is down already, and the cluster cannot settle without it, for example because of a mistake in
// the configuration that has been corrected since. Only the lowest ordinal that is down qualifies,
// because the StatefulSet creates no pod while one with a lower ordinal is not Ready.
func brokenPod(pods []rolloutPod, size int32, revision string, now time.Time) *rolloutPod {
	for ord := int32(0); ord < size; ord++ {
		i := slices.IndexFunc(pods, func(p rolloutPod) bool { return p.ordinal == ord })
		if i < 0 {
			return nil // about to be created
		}
		if p := pods[i]; !p.ready {
			if p.revision != revision && now.Sub(p.notReadySince) >= brokenPodAfter {
				return &p
			}
			return nil
		}
	}
	return nil
}

func podOrdinal(name string) (int32, bool) {
	i := strings.LastIndex(name, "-")
	if i < 0 {
		return 0, false
	}
	n, err := strconv.ParseInt(name[i+1:], 10, 32)
	if err != nil || n < 0 {
		return 0, false
	}
	return int32(n), true
}

// rolloutInProgress reports whether nodes are still to be restarted or not back yet.
func (r *RiakClusterReconciler) rolloutInProgress(ctx context.Context, cluster *riakv1.RiakCluster, sts *appsv1.StatefulSet) (bool, error) {
	if !revisionKnown(sts) || meta.IsStatusConditionTrue(cluster.Status.Conditions, conditionUpdateInProgress) {
		return true, nil
	}
	pods, err := r.rolloutPods(ctx, cluster)
	return len(outdatedPods(pods, sts.Status.UpdateRevision)) > 0, err
}

// reconcileRollout moves a pending pod-template change forward by one node when the cluster is
// settled, and reports where it stands in the UpdateInProgress, RolloutBlocked and
// RolloutStalled conditions. Errors are not fatal for the reconcile: it is retried on the next
// requeue, and nothing restarts while it fails.
func (r *RiakClusterReconciler) reconcileRollout(ctx context.Context, cluster *riakv1.RiakCluster) error {
	// Not from the cache, which may still have the StatefulSet as it was before this reconcile
	// changed its template: pods would be compared with a revision that is history.
	sts := &appsv1.StatefulSet{}
	key := client.ObjectKey{Name: cluster.Name, Namespace: cluster.Namespace}
	if err := reader(r.APIReader, r.Client).Get(ctx, key, sts); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !revisionKnown(sts) {
		return nil // the StatefulSet controller is about to look at the change
	}
	pods, err := r.rolloutPods(ctx, cluster)
	if err != nil {
		return err
	}
	outdated := outdatedPods(pods, sts.Status.UpdateRevision)
	if len(outdated) == 0 {
		r.finishRollout(cluster, pods)
		return nil
	}
	if cluster.Spec.Rollout != nil && cluster.Spec.Rollout.Paused {
		r.markBlocked(cluster, "Paused", "the rollout is paused (spec.rollout.paused)", false)
		return nil
	}
	if broken := brokenPod(pods, cluster.Spec.Size, sts.Status.UpdateRevision, r.now()); broken != nil {
		return r.restartNode(ctx, cluster, broken, len(outdated))
	}
	// A change of CPU or memory alone may need no restart at all. It does not wait for a settled
	// cluster, because more memory may be what a node needs to recover.
	outcome, message, err := r.resizeInPlace(ctx, cluster, sts, pods)
	if err != nil {
		return err
	}
	if outcome != resizeNotPossible {
		r.reportResize(cluster, outcome, message)
		return nil
	}
	if settled, why := r.clusterSettled(ctx, cluster, pods); !settled {
		r.markBlocked(cluster, "WaitingForCluster", why, true)
		return nil
	}
	return r.restartNode(ctx, cluster, &outdated[0], len(outdated))
}

func (r *RiakClusterReconciler) now() time.Time {
	if r.clock != nil {
		return r.clock()
	}
	return time.Now()
}

// finishRollout clears the conditions once every pod is on the latest revision, and back.
func (r *RiakClusterReconciler) finishRollout(cluster *riakv1.RiakCluster, pods []rolloutPod) {
	back := 0
	for _, p := range pods {
		if p.ready {
			back++
		}
	}
	if back < int(cluster.Spec.Size) && meta.IsStatusConditionTrue(cluster.Status.Conditions, conditionUpdateInProgress) {
		setCondition(&cluster.Status.Conditions, conditionUpdateInProgress, true, cluster.Generation, "Finishing",
			"all nodes are on the new revision, waiting for the last one to be Ready")
		clearBlocked(cluster)
		return
	}
	clearRolloutConditions(cluster)
}

// restartNode removes a pod; the StatefulSet creates it again from the latest template.
//
// A Ready pod is evicted, so that a node drain at the same moment cannot take a second Riak node
// away. A pod that is not Ready is deleted: it counts as disrupted already, and the budget of a
// single-node cluster would never let it go.
func (r *RiakClusterReconciler) restartNode(ctx context.Context, cluster *riakv1.RiakCluster, p *rolloutPod, left int) error {
	var err error
	if p.ready {
		err = r.SubResource("eviction").Create(ctx, p.pod, &policyv1.Eviction{
			ObjectMeta:    metav1.ObjectMeta{Name: p.name, Namespace: cluster.Namespace},
			DeleteOptions: &metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &p.pod.UID}},
		})
	} else {
		err = r.Delete(ctx, p.pod, client.Preconditions{UID: &p.pod.UID, ResourceVersion: &p.pod.ResourceVersion})
	}
	switch {
	case apierrors.IsNotFound(err), apierrors.IsConflict(err):
		return nil // it changed meanwhile: look again on the next reconcile
	case apierrors.IsTooManyRequests(err), p.ready && apierrors.IsInternalError(err):
		// The budget is used up, or two budgets cover the pod, which eviction does not support.
		r.markBlocked(cluster, "EvictionRefused", fmt.Sprintf("pod %s cannot be evicted: %v", p.name, err), true)
		return nil
	case apierrors.IsForbidden(err):
		r.markBlocked(cluster, "Forbidden", fmt.Sprintf("the operator may not remove pod %s: %v", p.name, err), true)
		return nil
	case err != nil:
		return fmt.Errorf("remove pod %s for the rolling restart: %w", p.name, err)
	}
	log.FromContext(ctx).Info("rolling update: restarting next Riak node", "cluster", cluster.Name,
		"pod", p.name, "ready", p.ready, "outdated", left)
	setCondition(&cluster.Status.Conditions, conditionUpdateInProgress, true, cluster.Generation, "Restarting",
		fmt.Sprintf("restarting %s (%d of %d nodes still on the old revision)", p.name, left, cluster.Spec.Size))
	clearBlocked(cluster)
	return nil
}

// rolloutPods lists the cluster's pods with their ordinal, revision and readiness, without those
// that are being removed.
func (r *RiakClusterReconciler) rolloutPods(ctx context.Context, cluster *riakv1.RiakCluster) ([]rolloutPod, error) {
	list := &corev1.PodList{}
	if err := r.List(ctx, list, client.InNamespace(cluster.Namespace),
		client.MatchingLabels{"app": "riak", "cluster": cluster.Name}); err != nil {
		return nil, err
	}
	out := make([]rolloutPod, 0, len(list.Items))
	for i := range list.Items {
		pod := &list.Items[i]
		ord, ok := podOrdinal(pod.Name)
		if !ok || ord >= cluster.Spec.Size || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		p := rolloutPod{ordinal: ord, name: pod.Name, pod: pod,
			revision: pod.Labels[statefulSetRevisionLabel], ready: podIsReady(pod), notReadySince: pod.CreationTimestamp.Time}
		for _, c := range pod.Status.Conditions {
			if c.Type == corev1.PodReady && c.LastTransitionTime.After(p.notReadySince) {
				p.notReadySince = c.LastTransitionTime.Time
			}
		}
		out = append(out, p)
	}
	return out, nil
}

// clusterSettled reports whether it is safe to restart another node: every pod is Ready, every
// node is a valid member of one ring and (unless spec.rollout.waitForTransfers is false) no
// handoff or ownership transfer is running. The reason names what is being waited for.
func (r *RiakClusterReconciler) clusterSettled(ctx context.Context, cluster *riakv1.RiakCluster, pods []rolloutPod) (bool, string) {
	if int32(len(pods)) < cluster.Spec.Size {
		return false, fmt.Sprintf("%d of %d pods exist", len(pods), cluster.Spec.Size)
	}
	probe := ""
	for _, p := range pods {
		if !p.ready {
			return false, fmt.Sprintf("pod %s is not Ready", p.name)
		}
		if probe == "" || p.ordinal < podOrdinalOrMax(probe) {
			probe = p.name
		}
	}
	if cluster.Spec.Size == 1 || probe == "" {
		return true, ""
	}

	executor := r.Executor
	if executor == nil {
		executor = riak.NewExecutor(log.FromContext(ctx), r.RESTConfig)
	}
	members, err := executor.MemberStatus(ctx, cluster.Namespace, probe, "riak")
	if err != nil {
		return false, fmt.Sprintf("member-status on %s failed: %v", probe, err)
	}
	valid := int32(0)
	for _, m := range members {
		if m.Status == "valid" {
			valid++
		}
	}
	if valid != cluster.Spec.Size || int32(len(members)) != cluster.Spec.Size {
		return false, fmt.Sprintf("%d of %d nodes are valid ring members", valid, cluster.Spec.Size)
	}

	if cluster.Spec.Rollout == nil || cluster.Spec.Rollout.WaitForTransfers == nil || *cluster.Spec.Rollout.WaitForTransfers {
		idle, detail, err := executor.TransfersIdle(ctx, cluster.Namespace, probe, "riak")
		if err != nil {
			return false, fmt.Sprintf("riak-admin transfers on %s failed: %v", probe, err)
		}
		if !idle {
			return false, "waiting for handoff and ownership transfers to finish: " + detail
		}
	}
	return true, ""
}

func podOrdinalOrMax(name string) int32 {
	if o, ok := podOrdinal(name); ok {
		return o
	}
	return 1<<31 - 1
}

// markBlocked records why the rollout is waiting and, once it has waited longer than
// spec.rollout.stallTimeout, raises RolloutStalled. It never forces the restart.
func (r *RiakClusterReconciler) markBlocked(cluster *riakv1.RiakCluster, reason, message string, canStall bool) {
	gen := cluster.Generation
	setCondition(&cluster.Status.Conditions, conditionUpdateInProgress, true, gen, "Waiting", message)
	setCondition(&cluster.Status.Conditions, conditionRolloutBlocked, true, gen, reason, message)
	stalled := false
	if canStall {
		if c := meta.FindStatusCondition(cluster.Status.Conditions, conditionRolloutBlocked); c != nil {
			timeout := defaultRolloutStall
			if cluster.Spec.Rollout != nil && cluster.Spec.Rollout.StallTimeout != nil {
				timeout = cluster.Spec.Rollout.StallTimeout.Duration
			}
			stalled = time.Since(c.LastTransitionTime.Time) > timeout
		}
	}
	if stalled {
		setCondition(&cluster.Status.Conditions, conditionRolloutStalled, true, gen, "StallTimeout",
			"the rollout has been waiting longer than spec.rollout.stallTimeout: "+message)
	} else {
		setCondition(&cluster.Status.Conditions, conditionRolloutStalled, false, gen, "Progressing", "")
	}
}

func clearBlocked(cluster *riakv1.RiakCluster) {
	meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionRolloutBlocked)
	meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionRolloutStalled)
}

func clearRolloutConditions(cluster *riakv1.RiakCluster) {
	meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionUpdateInProgress)
	clearBlocked(cluster)
}

// reconcilePodDisruptionBudget keeps a PodDisruptionBudget allowing one unavailable Riak pod,
// so a node drain or a cluster upgrade cannot take two Riak nodes down together. It is removed
// when spec.podDisruptionBudget.enabled is false.
func (r *RiakClusterReconciler) reconcilePodDisruptionBudget(ctx context.Context, cluster *riakv1.RiakCluster) error {
	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace},
	}
	enabled := cluster.Spec.PodDisruptionBudget == nil || cluster.Spec.PodDisruptionBudget.Enabled == nil ||
		*cluster.Spec.PodDisruptionBudget.Enabled
	if !enabled {
		return client.IgnoreNotFound(r.Delete(ctx, pdb))
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, pdb, func() error {
		maxUnavailable := intstr.FromInt32(1)
		pdb.Spec.MaxUnavailable = &maxUnavailable
		pdb.Spec.Selector = &metav1.LabelSelector{
			MatchLabels: map[string]string{"app": "riak", "cluster": cluster.Name},
		}
		return controllerutil.SetControllerReference(cluster, pdb, r.Scheme)
	})
	return err
}
