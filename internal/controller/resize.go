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
	"reflect"
	"sort"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

// In-place resize of CPU and memory.
//
// A change of spec.resources is a pod-template change like any other, which used to restart every
// Riak node. Kubernetes can change the resources of a running container instead (pods/resize, on by
// default since 1.33, GA in 1.35), so when the resources of the Riak container are the only thing
// the new StatefulSet revision changes, the operator resizes the pods one at a time and then marks
// each as being on the new revision (its controller-revision-hash label, which is then true).
// Whether that is possible is decided for each pod: after a change in the middle of a rollout the
// pods can be on different revisions.
//
// Anything that cannot be done in place (an old API server, a change of QoS class, a node that is
// too small) falls back to the rolling restart.

const riakContainerName = "riak"

// resizeOutcome is what resizeInPlace did about a pending revision.
type resizeOutcome int

const (
	resizeNotPossible resizeOutcome = iota // roll the pods instead
	resizeWaiting                          // a pod is being resized or cannot be yet
	resizeProgressed                       // one more pod is on the new revision
)

func inPlaceResizeEnabled(cluster *riakv1.RiakCluster) bool {
	return cluster.Spec.Rollout == nil || cluster.Spec.Rollout.InPlaceResize == nil || *cluster.Spec.Rollout.InPlaceResize
}

// resizeInPlace moves the pending revision of sts forward by one pod without restarting it, highest
// ordinal first. The message says what it did, is waiting for, or why a restart is needed.
func (r *RiakClusterReconciler) resizeInPlace(
	ctx context.Context, cluster *riakv1.RiakCluster, sts *appsv1.StatefulSet, pods []rolloutPod,
) (resizeOutcome, string, error) {
	if !inPlaceResizeEnabled(cluster) {
		return resizeNotPossible, "", nil
	}
	if sts.Status.ObservedGeneration < sts.Generation {
		// status.updateRevision may still name the revision before the template in the spec.
		return resizeWaiting, "the StatefulSet controller has not seen the change yet", nil
	}
	var pending []rolloutPod
	unwell := ""
	for _, p := range pods {
		switch {
		case p.revision != sts.Status.UpdateRevision:
			pending = append(pending, p)
		case !p.ready && unwell == "":
			unwell = p.name
		}
	}
	if len(pending) == 0 {
		return resizeNotPossible, "", nil
	}
	sort.Slice(pending, func(i, j int) bool { return pending[i].ordinal > pending[j].ordinal })
	next := pending[0]

	same, err := r.revisionsDifferOnlyInResources(ctx, cluster.Namespace, next.revision, sts.Status.UpdateRevision)
	if err != nil {
		return resizeWaiting, "", err
	}
	if !same {
		return resizeNotPossible, "", nil
	}
	if unwell != "" {
		// Do not go on while a node that was already changed is unwell: with less memory the
		// next one could follow it.
		return resizeWaiting, fmt.Sprintf("pod %s is not Ready", unwell), nil
	}

	pod := &corev1.Pod{}
	if err := reader(r.APIReader, r.Client).Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: next.name}, pod); err != nil {
		return resizeWaiting, "", err
	}
	want := containerResources(sts.Spec.Template.Spec.Containers)
	have := riakContainerIn(pod.Spec.Containers)
	if want == nil || have == nil {
		return resizeNotPossible, "", nil
	}
	if !sameResources(have.Resources, *want) {
		have.Resources = *want.DeepCopy()
		if err := r.SubResource("resize").Update(ctx, pod); err != nil {
			if apierrors.IsConflict(err) {
				return resizeWaiting, fmt.Sprintf("pod %s changed meanwhile", next.name), nil
			}
			// NotFound: no resize subresource (before 1.33). Invalid: not resizable, for example
			// because the QoS class would change.
			if apierrors.IsNotFound(err) || apierrors.IsInvalid(err) || apierrors.IsMethodNotSupported(err) || apierrors.IsForbidden(err) {
				log.FromContext(ctx).Info("cannot resize in place, restarting instead", "pod", next.name, "reason", err.Error())
				return resizeNotPossible, err.Error(), nil
			}
			return resizeWaiting, "", err
		}
		log.FromContext(ctx).Info("resizing Riak node in place", "cluster", cluster.Name, "pod", next.name)
		return resizeWaiting, fmt.Sprintf("pod %s is being resized", next.name), nil
	}

	switch state, message := podResizeState(pod, *want); state {
	case resizeNotPossible:
		log.FromContext(ctx).Info("cannot resize in place, restarting instead", "pod", next.name, "reason", message)
		return resizeNotPossible, message, nil
	case resizeWaiting:
		return resizeWaiting, message, nil
	}

	patch := client.MergeFrom(pod.DeepCopy())
	pod.Labels[statefulSetRevisionLabel] = sts.Status.UpdateRevision
	if err := r.Patch(ctx, pod, patch); err != nil {
		return resizeWaiting, "", err
	}
	log.FromContext(ctx).Info("Riak node resized without a restart", "cluster", cluster.Name, "pod", next.name)
	return resizeProgressed, fmt.Sprintf("resized %s in place (%d of %d nodes left)", next.name, len(pending)-1, len(pods)), nil
}

// podResizeState reads from the pod's status whether the kubelet has applied want: resizeProgressed
// when it has, resizeNotPossible when it never will on this node.
func podResizeState(pod *corev1.Pod, want corev1.ResourceRequirements) (resizeOutcome, string) {
	for _, c := range pod.Status.Conditions {
		if c.Status != corev1.ConditionTrue {
			continue
		}
		switch c.Type {
		case corev1.PodResizePending:
			if c.Reason == corev1.PodReasonInfeasible {
				return resizeNotPossible, c.Message
			}
			return resizeWaiting, fmt.Sprintf("the node of pod %s has no room for the resize yet: %s", pod.Name, c.Message)
		case corev1.PodResizeInProgress:
			return resizeWaiting, fmt.Sprintf("pod %s is being resized: %s", pod.Name, c.Message)
		}
	}
	for _, s := range pod.Status.ContainerStatuses {
		if s.Name == riakContainerName && s.Resources != nil && sameResources(*s.Resources, want) {
			return resizeProgressed, ""
		}
	}
	return resizeWaiting, fmt.Sprintf("pod %s is being resized", pod.Name)
}

// revisionsDifferOnlyInResources compares two ControllerRevisions of the StatefulSet. They hold the
// template exactly as the operator wrote it, unlike the pods, which admission may have changed.
func (r *RiakClusterReconciler) revisionsDifferOnlyInResources(ctx context.Context, namespace, from, to string) (bool, error) {
	templates := make([]corev1.PodTemplateSpec, 2)
	for i, name := range []string{from, to} {
		rev := &appsv1.ControllerRevision{}
		if err := reader(r.APIReader, r.Client).Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, rev); err != nil {
			// A revision that is gone tells nothing: restart, as for any unknown change.
			return false, client.IgnoreNotFound(err)
		}
		var data struct {
			Spec struct {
				Template corev1.PodTemplateSpec `json:"template"`
			} `json:"spec"`
		}
		if err := json.Unmarshal(rev.Data.Raw, &data); err != nil {
			return false, fmt.Errorf("read ControllerRevision %s: %w", name, err)
		}
		if c := riakContainerIn(data.Spec.Template.Spec.Containers); c != nil {
			c.Resources = corev1.ResourceRequirements{}
		}
		templates[i] = data.Spec.Template
	}
	return reflect.DeepEqual(templates[0], templates[1]), nil
}

func riakContainerIn(containers []corev1.Container) *corev1.Container {
	for i := range containers {
		if containers[i].Name == riakContainerName {
			return &containers[i]
		}
	}
	return nil
}

func containerResources(containers []corev1.Container) *corev1.ResourceRequirements {
	if c := riakContainerIn(containers); c != nil {
		return &c.Resources
	}
	return nil
}

// sameResources compares requests and limits by value ("1" equals "1000m").
func sameResources(a, b corev1.ResourceRequirements) bool {
	equal := func(x, y corev1.ResourceList) bool {
		if len(x) != len(y) {
			return false
		}
		for name, q := range x {
			if other, ok := y[name]; !ok || q.Cmp(other) != 0 {
				return false
			}
		}
		return true
	}
	return equal(a.Requests, b.Requests) && equal(a.Limits, b.Limits)
}

// reportResize records an in-place resize in the rollout conditions. A resize that waits too long
// is reported as stalled like a restart would be.
func (r *RiakClusterReconciler) reportResize(cluster *riakv1.RiakCluster, outcome resizeOutcome, message string) {
	if outcome == resizeWaiting {
		r.markBlocked(cluster, "ResizingInPlace", message, true)
		return
	}
	setCondition(&cluster.Status.Conditions, conditionUpdateInProgress, true, cluster.Generation, "ResizingInPlace", message)
	meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionRolloutBlocked)
	meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionRolloutStalled)
}
