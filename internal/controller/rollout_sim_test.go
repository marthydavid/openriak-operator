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
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
	"github.com/marthydavid/openriak-operator/internal/riak"
)

const simNS = "rollout-sim"

// clusterSim plays what envtest lacks for one RiakCluster: the StatefulSet controller, the
// disruption controller, the kubelet and Riak. Each call of step does one round of their work, so a
// test decides what happens between two reconciles.
//
// Like the real controller it creates pods in order and stops at the first that is not Ready, and
// with RollingUpdate it removes outdated pods down to the partition as soon as all pods are Ready.
type clusterSim struct {
	name string
	r    *RiakClusterReconciler
	now  time.Time

	busy      int  // rounds until Riak's transfers are finished
	outside   int  // nodes that are not valid ring members
	draining  bool // a node drain uses up the disruption budget
	seen      map[int32]*corev1.Pod
	restarts  []int32  // ordinals in the order in which their pods were removed
	unsettled []string // Ready pods removed while transfers were running
}

// handoffRounds is how long Riak moves data after a node came back.
const handoffRounds = 2

func newClusterSim(name string, spec riakv1.RiakClusterSpec) *clusterSim {
	_ = k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: simNS}})
	s := &clusterSim{name: name, seen: map[int32]*corev1.Pod{}, now: time.Now()}
	s.r = &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(),
		Executor: riak.NewExecutorWithRunner(logr.Discard(), s.riakAdmin),
		clock:    func() time.Time { return s.now }}
	Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: simNS}, Spec: spec})).To(Succeed())
	DeferCleanup(func() {
		_ = k8sClient.Delete(ctx, s.cluster())
		_, _ = s.r.Reconcile(ctx, reconcile.Request{NamespacedName: s.key()})
		_ = k8sClient.Delete(ctx, s.statefulSet())
		Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(simNS), client.GracePeriodSeconds(0))).To(Succeed())
	})
	return s
}

func (s *clusterSim) key() types.NamespacedName {
	return types.NamespacedName{Name: s.name, Namespace: simNS}
}

func (s *clusterSim) cluster() *riakv1.RiakCluster {
	c := &riakv1.RiakCluster{}
	Expect(k8sClient.Get(ctx, s.key(), c)).To(Succeed())
	return c
}

func (s *clusterSim) statefulSet() *appsv1.StatefulSet {
	sts := &appsv1.StatefulSet{}
	Expect(k8sClient.Get(ctx, s.key(), sts)).To(Succeed())
	return sts
}

func (s *clusterSim) change(f func(*riakv1.RiakClusterSpec)) {
	c := s.cluster()
	f(&c.Spec)
	Expect(k8sClient.Update(ctx, c)).To(Succeed())
}

func (s *clusterSim) riakAdmin(_ context.Context, _ string, args ...string) (string, error) {
	switch cmd := args[len(args)-1]; cmd {
	case "member-status":
		out := ""
		for i := range s.seen {
			status := "valid"
			if int(i) < s.outside {
				status = "down"
			}
			out += fmt.Sprintf("%s 33.3%% -- riak@%s-%d.%s-headless.%s.svc.cluster.local\n", status, s.name, i, s.name, simNS)
		}
		return out, nil
	case "transfers":
		if s.busy > 0 {
			return "'riak@x' waiting to handoff 4 partitions\n\nActive Transfers:\n", nil
		}
		return "No transfers active\n\nActive Transfers:\n\n\nok", nil
	}
	return "", nil
}

func templateRevision(sts *appsv1.StatefulSet) string {
	raw, err := json.Marshal(sts.Spec.Template)
	Expect(err).NotTo(HaveOccurred())
	h := fnv.New32a()
	_, _ = h.Write(raw)
	return fmt.Sprintf("%s-%x", sts.Name, h.Sum32())
}

// step is one round of everything around the operator.
func (s *clusterSim) step() {
	sts := s.statefulSet()
	size, rev := *sts.Spec.Replicas, templateRevision(sts)
	raw, err := json.Marshal(map[string]any{"spec": map[string]any{"template": sts.Spec.Template}})
	Expect(err).NotTo(HaveOccurred())
	_ = k8sClient.Create(ctx, &appsv1.ControllerRevision{
		ObjectMeta: metav1.ObjectMeta{Name: rev, Namespace: simNS}, Data: runtime.RawExtension{Raw: raw}, Revision: 1})

	pods := s.pods()
	for ord, was := range s.seen {
		if p := pods[ord]; ord < size && (p == nil || p.UID != was.UID) {
			s.recordRestart(ord, was)
		}
	}
	if s.busy > 0 {
		s.busy--
	}
	for ord, p := range pods {
		if ord >= size {
			Expect(k8sClient.Delete(ctx, p, client.GracePeriodSeconds(0))).To(Succeed())
			delete(pods, ord)
		}
	}
	allReady := true
	for ord := int32(0); ord < size && allReady; ord++ {
		p := pods[ord]
		if p == nil {
			pods[ord] = s.createPod(sts, ord, rev)
			allReady = false
		} else if !podIsReady(p) {
			allReady = false
			s.startPod(p)
		} else {
			s.applyResize(p)
		}
	}
	if ru := sts.Spec.UpdateStrategy; allReady && ru.Type == appsv1.RollingUpdateStatefulSetStrategyType {
		for ord := size - 1; ord >= *ru.RollingUpdate.Partition; ord-- {
			if pods[ord].Labels[statefulSetRevisionLabel] != rev {
				s.recordRestart(ord, pods[ord])
				Expect(k8sClient.Delete(ctx, pods[ord], client.GracePeriodSeconds(0))).To(Succeed())
				delete(pods, ord)
				break
			}
		}
	}
	s.seen = pods

	// As Kubernetes 1.34 does: only a finished RollingUpdate moves currentRevision.
	finished := allReady && len(outdatedSim(pods, rev)) == 0 && int32(len(pods)) == size
	if sts.Status.CurrentRevision == "" ||
		finished && sts.Spec.UpdateStrategy.Type == appsv1.RollingUpdateStatefulSetStrategyType {
		sts.Status.CurrentRevision = rev
	}
	sts.Status.UpdateRevision, sts.Status.ObservedGeneration, sts.Status.Replicas = rev, sts.Generation, int32(len(pods))
	Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
	s.updateBudget(size)
}

func outdatedSim(pods map[int32]*corev1.Pod, rev string) (out []int32) {
	for ord, p := range pods {
		if p.Labels[statefulSetRevisionLabel] != rev {
			out = append(out, ord)
		}
	}
	return out
}

func (s *clusterSim) recordRestart(ord int32, was *corev1.Pod) {
	s.restarts = append(s.restarts, ord)
	if podIsReady(was) && s.busy > 0 {
		s.unsettled = append(s.unsettled, was.Name)
	}
}

func (s *clusterSim) pods() map[int32]*corev1.Pod {
	list := &corev1.PodList{}
	Expect(k8sClient.List(ctx, list, client.InNamespace(simNS), client.MatchingLabels{"cluster": s.name})).To(Succeed())
	out := map[int32]*corev1.Pod{}
	for i := range list.Items {
		ord, _ := podOrdinal(list.Items[i].Name)
		out[ord] = &list.Items[i]
	}
	return out
}

func (s *clusterSim) createPod(sts *appsv1.StatefulSet, ord int32, rev string) *corev1.Pod {
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", s.name, ord), Namespace: simNS,
			Labels: map[string]string{"app": "riak", "cluster": s.name, statefulSetRevisionLabel: rev}},
		Spec: *sts.Spec.Template.Spec.DeepCopy(),
	}
	p.Spec.InitContainers = nil
	for i := range p.Spec.Containers {
		p.Spec.Containers[i].VolumeMounts = nil // of claims that only the real controller adds
	}
	Expect(k8sClient.Create(ctx, p)).To(Succeed())
	return p
}

// startPod is the kubelet: a pod becomes Ready, unless its image is "broken".
func (s *clusterSim) startPod(p *corev1.Pod) {
	p.Status.Phase = corev1.PodRunning
	ready := corev1.ConditionTrue
	if strings.Contains(p.Spec.Containers[0].Image, "broken") {
		ready = corev1.ConditionFalse
	} else {
		s.busy = handoffRounds
	}
	p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}
	p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: riakContainerName, Image: "x",
		Resources: p.Spec.Containers[0].Resources.DeepCopy()}}
	Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
}

func (s *clusterSim) applyResize(p *corev1.Pod) {
	want := p.Spec.Containers[0].Resources
	if !sameResources(*p.Status.ContainerStatuses[0].Resources, want) {
		p.Status.ContainerStatuses[0].Resources = want.DeepCopy()
		Expect(k8sClient.Status().Update(ctx, p)).To(Succeed())
	}
}

func (s *clusterSim) updateBudget(size int32) {
	pdb := &policyv1.PodDisruptionBudget{}
	if k8sClient.Get(ctx, s.key(), pdb) != nil {
		return
	}
	healthy := int32(0)
	for _, p := range s.seen {
		if podIsReady(p) {
			healthy++
		}
	}
	allowed := max(healthy-(size-1), 0)
	if s.draining {
		allowed = 0
	}
	pdb.Status = policyv1.PodDisruptionBudgetStatus{ObservedGeneration: pdb.Generation, ExpectedPods: size,
		CurrentHealthy: healthy, DesiredHealthy: size - 1, DisruptionsAllowed: allowed}
	Expect(k8sClient.Status().Update(ctx, pdb)).To(Succeed())
}

// round is one reconcile and what the rest of the cluster makes of it.
func (s *clusterSim) round() {
	_, err := s.r.Reconcile(ctx, reconcile.Request{NamespacedName: s.key()})
	Expect(err).NotTo(HaveOccurred())
	s.step()
}

func (s *clusterSim) rounds(n int) {
	for range n {
		s.round()
	}
}

func (s *clusterSim) until(what string, done func() bool) {
	GinkgoHelper()
	for range 60 {
		if done() {
			return
		}
		s.round()
	}
	Fail(fmt.Sprintf("never happened: %s (restarts %v, conditions %+v)", what, s.restarts, s.cluster().Status.Conditions))
}

func (s *clusterSim) settled() bool {
	rev := templateRevision(s.statefulSet())
	size := s.cluster().Spec.Size
	for ord := range size {
		if p := s.seen[ord]; p == nil || !podIsReady(p) || p.Labels[statefulSetRevisionLabel] != rev {
			return false
		}
	}
	return int32(len(s.seen)) == size && s.busy == 0 &&
		meta.FindStatusCondition(s.cluster().Status.Conditions, conditionUpdateInProgress) == nil
}

// running starts the cluster and forgets how it got there.
func (s *clusterSim) running() *clusterSim {
	GinkgoHelper()
	s.round()
	s.until("the cluster runs", s.settled)
	s.restarts, s.unsettled = nil, nil
	return s
}

func (s *clusterSim) condition(kind string) *metav1.Condition {
	return meta.FindStatusCondition(s.cluster().Status.Conditions, kind)
}

func image(name string) func(*riakv1.RiakClusterSpec) {
	return func(spec *riakv1.RiakClusterSpec) { spec.Image = name }
}

var _ = Describe("rolling restarts, with a simulated StatefulSet controller", func() {
	three := func() riakv1.RiakClusterSpec { return riakv1.RiakClusterSpec{Size: 3, Image: "riak:a"} }

	It("restarts every node once, seed last, and never while transfers run", func() {
		s := newClusterSim("plain", three()).running()
		s.change(image("riak:b"))
		s.round()
		s.until("the change is rolled out", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 1, 0}))
		Expect(s.unsettled).To(BeEmpty())
		Expect(s.statefulSet().Status.CurrentRevision).NotTo(Equal(s.statefulSet().Status.UpdateRevision),
			"the end of a rollout must not be read from currentRevision")
	})

	It("restarts only the nodes that had the change when it is undone half-way", func() {
		s := newClusterSim("undo", three()).running()
		s.change(image("riak:b"))
		s.until("two nodes have the change", func() bool { return len(s.restarts) == 2 && s.seen[1] != nil && podIsReady(s.seen[1]) })
		s.change(image("riak:a"))
		s.round()
		s.until("the change is undone", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 1, 2, 1}))
		Expect(s.unsettled).To(BeEmpty())
	})

	It("starts again with the highest ordinal when something else changes half-way", func() {
		s := newClusterSim("change", three()).running()
		s.change(image("riak:b"))
		s.until("one node has the change", func() bool { return len(s.restarts) == 1 && s.seen[2] != nil && podIsReady(s.seen[2]) })
		s.change(image("riak:c"))
		s.round()
		s.until("the second change is rolled out", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 2, 1, 0}))
		Expect(s.unsettled).To(BeEmpty())
	})

	It("restarts nothing while paused, whatever changes", func() {
		s := newClusterSim("paused", three()).running()
		s.change(image("riak:b"))
		s.until("one node has the change", func() bool { return len(s.restarts) == 1 && s.seen[2] != nil && podIsReady(s.seen[2]) })
		s.change(func(spec *riakv1.RiakClusterSpec) {
			spec.Rollout = &riakv1.RolloutConfig{Paused: true}
			spec.Image = "riak:c"
		})
		s.rounds(10)
		s.change(image("riak:a"))
		s.rounds(10)
		Expect(s.restarts).To(Equal([]int32{2}))
		Expect(s.condition(conditionRolloutBlocked).Reason).To(Equal("Paused"))

		s.change(func(spec *riakv1.RiakClusterSpec) { spec.Rollout = nil })
		s.round()
		s.until("the change is undone", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 2}))
		Expect(s.unsettled).To(BeEmpty())
	})

	It("replaces a node that a mistake broke, once the mistake is corrected", func() {
		s := newClusterSim("mistake", three()).running()
		s.change(image("riak:broken"))
		s.rounds(12)
		Expect(s.restarts).To(Equal([]int32{2}), "the other nodes keep running")
		Expect(s.condition(conditionRolloutBlocked).Message).To(ContainSubstring("mistake-2 is not Ready"))
		Expect(s.condition(conditionRolloutBlocked).Reason).To(Equal("WaitingForCluster"), "nothing is being resized")

		s.change(image("riak:a"))
		s.rounds(5)
		Expect(s.restarts).To(Equal([]int32{2}), "it could still be starting")
		s.now = s.now.Add(brokenPodAfter + time.Minute)
		s.round()
		s.until("the cluster is back", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 2}), "the healthy nodes are not restarted")
	})

	It("recovers a new cluster whose first node never started", func() {
		s := newClusterSim("stillborn", riakv1.RiakClusterSpec{Size: 3, Image: "riak:broken"})
		s.rounds(5)
		Expect(s.seen).To(HaveLen(1))
		s.change(image("riak:a"))
		s.now = s.now.Add(brokenPodAfter + time.Minute)
		s.round()
		s.until("the cluster runs", s.settled)
		Expect(s.restarts).To(Equal([]int32{0}))
	})

	It("does not take a second node away during a node drain", func() {
		s := newClusterSim("drain", three()).running()
		s.draining = true
		s.step()
		s.change(image("riak:b"))
		s.rounds(5)
		Expect(s.restarts).To(BeEmpty())
		Expect(s.condition(conditionRolloutBlocked).Reason).To(Equal("EvictionRefused"))
		Expect(s.condition(conditionRolloutBlocked).Message).To(ContainSubstring("disruption budget"))
		s.draining = false
		s.step()
		s.until("the change is rolled out", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 1, 0}))
	})

	It("takes over a rollout that an older operator started, without restarting anything twice", func() {
		s := newClusterSim("takeover", three()).running()
		// What 1.4.0 leaves behind: node 2 is done, and the partition would release node 1 next.
		sts := s.statefulSet()
		sts.Spec.UpdateStrategy = appsv1.StatefulSetUpdateStrategy{Type: appsv1.RollingUpdateStatefulSetStrategyType,
			RollingUpdate: &appsv1.RollingUpdateStatefulSetStrategy{Partition: ptr(int32(2))}}
		sts.Spec.Template.Spec.Containers[0].Image = "riak:b"
		Expect(k8sClient.Update(ctx, sts)).To(Succeed())
		s.step()
		s.step()
		s.step()
		Expect(s.restarts).To(Equal([]int32{2}))

		s.change(image("riak:b"))
		s.round()
		strategy := s.statefulSet().Spec.UpdateStrategy
		Expect(strategy.Type).To(Equal(appsv1.OnDeleteStatefulSetStrategyType))
		Expect(strategy.RollingUpdate).To(BeNil(), "it would still decide the revision of new pods")
		s.until("the change is rolled out", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 1, 0}))
		Expect(s.unsettled).To(BeEmpty())
	})

	It("finishes after a scale-down half-way", func() {
		s := newClusterSim("shrink", three()).running()
		s.change(image("riak:b"))
		s.until("one node has the change", func() bool { return len(s.restarts) == 1 && s.seen[2] != nil && podIsReady(s.seen[2]) })
		s.change(func(spec *riakv1.RiakClusterSpec) { spec.Size = 2 })
		s.round()
		s.until("the change is rolled out", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 1, 0}))
	})

	It("restarts a single node, and replaces it when it is broken", func() {
		s := newClusterSim("single", riakv1.RiakClusterSpec{Size: 1, Image: "riak:a"}).running()
		s.change(image("riak:broken"))
		s.rounds(6)
		Expect(s.restarts).To(Equal([]int32{0}))
		s.change(image("riak:a"))
		s.now = s.now.Add(brokenPodAfter + time.Minute)
		s.round()
		s.until("the node is back", s.settled)
		Expect(s.restarts).To(Equal([]int32{0, 0}))
	})

	It("resizes the nodes that differ only in resources and restarts the others", func() {
		s := newClusterSim("mixed", riakv1.RiakClusterSpec{Size: 3, Image: "riak:a", Resources: ptr(memory("1Gi", "2Gi"))}).running()
		s.change(image("riak:b"))
		s.until("one node has the change", func() bool { return len(s.restarts) == 1 && s.seen[2] != nil && podIsReady(s.seen[2]) })
		uid := s.seen[2].UID
		s.change(func(spec *riakv1.RiakClusterSpec) { spec.Resources = ptr(memory("2Gi", "4Gi")) })
		s.round()
		s.until("both changes are rolled out", s.settled)
		Expect(s.restarts).To(Equal([]int32{2, 1, 0}))
		Expect(s.unsettled).To(BeEmpty())
		Expect(s.seen[2].UID).To(Equal(uid), "node 2 needed no second restart")
		Expect(s.seen[2].Spec.Containers[0].Resources.Limits.Memory().Cmp(resource.MustParse("4Gi"))).To(BeZero())
	})

	It("waits while a node is not a valid ring member", func() {
		s := newClusterSim("outside", three()).running()
		s.outside = 1
		s.change(image("riak:b"))
		s.rounds(5)
		Expect(s.restarts).To(BeEmpty())
		Expect(s.condition(conditionRolloutBlocked).Message).To(ContainSubstring("valid ring members"))
	})

	It("does not wait for transfers when spec.rollout.waitForTransfers is false", func() {
		spec := three()
		spec.Rollout = &riakv1.RolloutConfig{WaitForTransfers: ptr(false)}
		s := newClusterSim("nowait", spec).running()
		s.busy = 1000
		s.change(image("riak:b"))
		s.rounds(3)
		Expect(s.restarts).NotTo(BeEmpty())
	})

	It("raises RolloutStalled after spec.rollout.stallTimeout but never forces the restart", func() {
		spec := three()
		spec.Rollout = &riakv1.RolloutConfig{StallTimeout: &metav1.Duration{Duration: time.Nanosecond}}
		s := newClusterSim("stalled", spec).running()
		s.busy = 1000
		s.change(image("riak:b"))
		s.rounds(5)
		Expect(s.condition(conditionRolloutStalled).Status).To(Equal(metav1.ConditionTrue))
		Expect(s.condition(conditionRolloutBlocked).Message).To(ContainSubstring("transfers"))
		Expect(s.restarts).To(BeEmpty(), "a stalled rollout keeps waiting")
	})

	It("picks the pod to replace by who is down, not only by revision", func() {
		now := time.Now()
		pod := func(ord int32, rev string, downFor time.Duration) rolloutPod {
			return rolloutPod{ordinal: ord, revision: rev, ready: downFor == 0, notReadySince: now.Add(-downFor)}
		}
		broken := func(pods ...rolloutPod) int32 {
			slices.Reverse(pods) // the order of the list must not matter
			if p := brokenPod(pods, 3, "new", now); p != nil {
				return p.ordinal
			}
			return -1
		}
		Expect(broken(pod(0, "old", 0), pod(1, "old", time.Hour), pod(2, "old", time.Hour))).To(Equal(int32(1)),
			"node 2 would not be created again before node 1 is Ready")
		Expect(broken(pod(0, "old", 0), pod(1, "old", time.Minute), pod(2, "old", time.Hour))).To(Equal(int32(-1)), "node 1 may be starting")
		Expect(broken(pod(0, "old", 0), pod(1, "new", time.Hour), pod(2, "old", time.Hour))).To(Equal(int32(-1)), "a restart does not help node 1")
		Expect(broken(pod(0, "old", 0), pod(2, "old", time.Hour))).To(Equal(int32(-1)), "node 1 is about to be created")
		Expect(broken(pod(0, "old", 0), pod(1, "old", 0), pod(2, "old", 0))).To(Equal(int32(-1)))
	})
})
