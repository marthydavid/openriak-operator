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

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	storagev1 "k8s.io/api/storage/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

func memory(request, limit string) corev1.ResourceRequirements {
	r := corev1.ResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(request)}}
	if limit != "" {
		r.Limits = corev1.ResourceList{corev1.ResourceMemory: resource.MustParse(limit)}
	}
	return r
}

var _ = Describe("in-place resize", func() {
	const name, ns = "resize", "default"
	ctx := context.Background()
	var r *RiakClusterReconciler
	var cluster *riakv1.RiakCluster

	template := func(image string, res corev1.ResourceRequirements) corev1.PodTemplateSpec {
		return corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "riak", "cluster": name}},
			Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: riakContainerName, Image: image, Resources: res}}},
		}
	}
	revision := func(rev string, tpl corev1.PodTemplateSpec, number int64) {
		raw, err := json.Marshal(map[string]any{"spec": map[string]any{"template": tpl}})
		Expect(err).NotTo(HaveOccurred())
		cr := &appsv1.ControllerRevision{
			ObjectMeta: metav1.ObjectMeta{Name: rev, Namespace: ns}, Data: runtime.RawExtension{Raw: raw}, Revision: number}
		Expect(k8sClient.Create(ctx, cr)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, cr) })
	}
	getPod := func(i int) *corev1.Pod {
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: fmt.Sprintf("%s-%d", name, i), Namespace: ns}, pod)).To(Succeed())
		return pod
	}
	// start creates a StatefulSet on revision "resize-a" that wants "resize-b" and its two pods.
	start := func(from, to corev1.PodTemplateSpec) *appsv1.StatefulSet {
		revision("resize-a", from, 1)
		revision("resize-b", to, 2)
		sts := &appsv1.StatefulSet{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec:       appsv1.StatefulSetSpec{Selector: &metav1.LabelSelector{MatchLabels: to.Labels}, Template: to},
		}
		Expect(k8sClient.Create(ctx, sts)).To(Succeed())
		DeferCleanup(func() { _ = k8sClient.Delete(ctx, sts) })
		sts.Status.CurrentRevision, sts.Status.UpdateRevision = "resize-a", "resize-b"
		sts.Status.ObservedGeneration = sts.Generation
		for i := 0; i < 2; i++ {
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", name, i), Namespace: ns,
					Labels: map[string]string{"app": "riak", "cluster": name, statefulSetRevisionLabel: "resize-a"}},
				Spec: from.Spec,
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
			pod.Status.Phase = corev1.PodRunning
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		}
		return sts
	}
	step := func(sts *appsv1.StatefulSet) (resizeOutcome, string) {
		pods, err := r.rolloutPods(ctx, cluster)
		Expect(err).NotTo(HaveOccurred())
		outcome, message, err := r.resizeInPlace(ctx, cluster, sts, pods)
		Expect(err).NotTo(HaveOccurred())
		return outcome, message
	}
	// kubelet reports the given resources, and optionally a resize condition, for a pod.
	kubelet := func(i int, res corev1.ResourceRequirements, conditions ...corev1.PodCondition) {
		pod := getPod(i)
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: riakContainerName, Image: "riak", Resources: &res}}
		pod.Status.Conditions = append([]corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}, conditions...)
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}

	BeforeEach(func() {
		r = &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
		cluster = &riakv1.RiakCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: riakv1.RiakClusterSpec{Size: 2}}
	})

	small, big := memory("1Gi", "2Gi"), memory("2Gi", "4Gi")

	It("resizes one running pod at a time and marks it as updated once the kubelet has applied it", func() {
		sts := start(template("riak:1", small), template("riak:1", big))
		uid := getPod(1).UID

		outcome, message := step(sts)
		Expect(outcome).To(Equal(resizeWaiting))
		Expect(message).To(ContainSubstring("resize-1 is being resized"))
		Expect(sameResources(getPod(1).Spec.Containers[0].Resources, big)).To(BeTrue())
		Expect(sameResources(getPod(0).Spec.Containers[0].Resources, small)).To(BeTrue(), "one at a time")

		kubelet(1, small, corev1.PodCondition{Type: corev1.PodResizeInProgress, Status: corev1.ConditionTrue})
		outcome, _ = step(sts)
		Expect(outcome).To(Equal(resizeWaiting))
		Expect(getPod(1).Labels[statefulSetRevisionLabel]).To(Equal("resize-a"))

		kubelet(1, big)
		outcome, message = step(sts)
		Expect(outcome).To(Equal(resizeProgressed))
		Expect(message).To(ContainSubstring("1 of 2 nodes left"))
		Expect(getPod(1).Labels[statefulSetRevisionLabel]).To(Equal("resize-b"))
		Expect(getPod(1).UID).To(Equal(uid), "the pod was not replaced")

		step(sts)
		kubelet(0, big)
		outcome, _ = step(sts)
		Expect(outcome).To(Equal(resizeProgressed))
		Expect(getPod(0).Labels[statefulSetRevisionLabel]).To(Equal("resize-b"))
	})

	It("does not touch the next pod while a resized one is not Ready", func() {
		sts := start(template("riak:1", big), template("riak:1", small))
		pod := getPod(1)
		pod.Labels[statefulSetRevisionLabel] = "resize-b"
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		outcome, message := step(sts)
		Expect(outcome).To(Equal(resizeWaiting))
		Expect(message).To(ContainSubstring("resize-1 is not Ready"))
		Expect(sameResources(getPod(0).Spec.Containers[0].Resources, big)).To(BeTrue())
	})

	It("does not call it a resize when a node that was restarted for another change is not Ready", func() {
		sts := start(template("riak:1", small), template("riak:2", small))
		pod := getPod(1)
		pod.Labels[statefulSetRevisionLabel] = "resize-b"
		Expect(k8sClient.Update(ctx, pod)).To(Succeed())
		pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

		outcome, message := step(sts)
		Expect(outcome).To(Equal(resizeNotPossible))
		Expect(message).To(BeEmpty())
	})

	It("waits for room on the node, but restarts when the node can never fit the pod", func() {
		sts := start(template("riak:1", small), template("riak:1", big))
		step(sts)
		kubelet(1, small, corev1.PodCondition{Type: corev1.PodResizePending, Status: corev1.ConditionTrue,
			Reason: corev1.PodReasonDeferred, Message: "node is full"})
		outcome, message := step(sts)
		Expect(outcome).To(Equal(resizeWaiting))
		Expect(message).To(ContainSubstring("node is full"))

		kubelet(1, small, corev1.PodCondition{Type: corev1.PodResizePending, Status: corev1.ConditionTrue,
			Reason: corev1.PodReasonInfeasible, Message: "node is too small"})
		outcome, message = step(sts)
		Expect(outcome).To(Equal(resizeNotPossible))
		Expect(message).To(ContainSubstring("node is too small"))
	})

	It("restarts when the API server refuses the resize, such as for a change of QoS class", func() {
		sts := start(template("riak:1", corev1.ResourceRequirements{}), template("riak:1", big))
		outcome, _ := step(sts)
		Expect(outcome).To(Equal(resizeNotPossible))
		Expect(getPod(1).Spec.Containers[0].Resources.Requests).To(BeEmpty())
	})

	It("leaves every other change, and clusters that opted out, to the rolling restart", func() {
		sts := start(template("riak:1", small), template("riak:2", big))
		outcome, _ := step(sts)
		Expect(outcome).To(Equal(resizeNotPossible))

		cluster.Spec.Rollout = &riakv1.RolloutConfig{InPlaceResize: ptr(false)}
		outcome, _ = step(sts)
		Expect(outcome).To(Equal(resizeNotPossible))
		Expect(sameResources(getPod(1).Spec.Containers[0].Resources, small)).To(BeTrue())
	})

	It("waits until the StatefulSet status describes the current template", func() {
		sts := start(template("riak:1", small), template("riak:1", big))
		sts.Status.ObservedGeneration = sts.Generation - 1
		outcome, _ := step(sts)
		Expect(outcome).To(Equal(resizeWaiting))
		Expect(sameResources(getPod(1).Spec.Containers[0].Resources, small)).To(BeTrue())
	})
})

var _ = Describe("data volumes", func() {
	const ns = "default"
	ctx := context.Background()
	r := &RiakClusterReconciler{}
	BeforeEach(func() { r = &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()} })

	newCluster := func(name, class, size string) *riakv1.RiakCluster {
		c := &riakv1.RiakCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: riakv1.RiakClusterSpec{Size: 1, StorageClassName: class, StorageSize: ptr(resource.MustParse(size))}}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, c)
			_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}})
		})
		return c
	}
	boundClaim := func(name, class, size string) *corev1.PersistentVolumeClaim {
		sc := &storagev1.StorageClass{ObjectMeta: metav1.ObjectMeta{Name: class}, Provisioner: "example.com/test",
			AllowVolumeExpansion: ptr(class == "grows")}
		Expect(client.IgnoreAlreadyExists(k8sClient.Create(ctx, sc))).To(Succeed())
		pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
			Spec: corev1.PersistentVolumeClaimSpec{StorageClassName: &class, VolumeName: "pv-" + name,
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources:   corev1.VolumeResourceRequirements{Requests: corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}}}}
		Expect(k8sClient.Create(ctx, pvc)).To(Succeed())
		DeferCleanup(func() {
			pvc.Finalizers = nil
			_ = k8sClient.Update(ctx, pvc)
			_ = k8sClient.Delete(ctx, pvc)
		})
		pvc.Status.Phase = corev1.ClaimBound
		pvc.Status.Capacity = corev1.ResourceList{corev1.ResourceStorage: resource.MustParse(size)}
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
		return pvc
	}
	requested := func(pvc *corev1.PersistentVolumeClaim) string {
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(pvc), pvc)).To(Succeed())
		q := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
		return q.String()
	}
	condition := func(c *riakv1.RiakCluster) *metav1.Condition {
		return meta.FindStatusCondition(c.Status.Conditions, conditionStorageResized)
	}

	It("accepts a new storageSize on an existing cluster instead of failing on the immutable template", func() {
		c := newCluster("vol-edit", "grows", "1Gi")
		Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
		c.Spec.StorageSize = ptr(resource.MustParse("2Gi"))
		c.Spec.Image = "riak:other"
		Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), sts)).To(Succeed())
		Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("riak:other"), "other changes go through")
	})

	It("uses the cluster's default StorageClass when none is named", func() {
		c := newCluster("vol-default", "", "1Gi")
		Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), sts)).To(Succeed())
		Expect(sts.Spec.VolumeClaimTemplates[0].Spec.StorageClassName).To(BeNil())
		Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
	})

	It("expands bound volumes and reports until the capacity is there", func() {
		c := newCluster("vol-grow", "grows", "3Gi")
		pvc := boundClaim("data-vol-grow-0", "grows", "1Gi")
		Expect(r.reconcileVolumeSize(ctx, c)).To(Succeed())
		Expect(requested(pvc)).To(Equal("3Gi"))
		Expect(condition(c).Reason).To(Equal("Expanding"))

		Expect(r.reconcileVolumeSize(ctx, c)).To(Succeed())
		Expect(condition(c).Reason).To(Equal("Expanding"), "requested but not grown yet")

		pvc.Status.Capacity[corev1.ResourceStorage] = resource.MustParse("3Gi")
		Expect(k8sClient.Status().Update(ctx, pvc)).To(Succeed())
		Expect(r.reconcileVolumeSize(ctx, c)).To(Succeed())
		Expect(condition(c)).To(BeNil())
	})

	It("reports a class that cannot expand and a smaller size, and changes nothing", func() {
		c := newCluster("vol-fixed", "fixed", "3Gi")
		pvc := boundClaim("data-vol-fixed-0", "fixed", "2Gi")
		Expect(r.reconcileVolumeSize(ctx, c)).To(Succeed())
		Expect(condition(c).Reason).To(Equal("ExpansionRefused"))
		Expect(requested(pvc)).To(Equal("2Gi"))

		c.Spec.StorageSize = ptr(resource.MustParse("1Gi"))
		Expect(r.reconcileVolumeSize(ctx, c)).To(Succeed())
		Expect(condition(c).Reason).To(Equal("ShrinkNotSupported"))
		Expect(requested(pvc)).To(Equal("2Gi"))
	})
})
