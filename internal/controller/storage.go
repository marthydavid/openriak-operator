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
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

// conditionStorageResized reports a change of spec.storageSize: False while volumes still have to
// grow or cannot, absent when every volume has the requested size.
const conditionStorageResized = "StorageResized"

// dataVolumeClaimTemplates returns the volumeClaimTemplates to write. They are immutable on a
// StatefulSet, so an existing one keeps what it has, whatever spec.storageSize or storageClassName
// say now; reconcileVolumeSize grows the volumes themselves.
func dataVolumeClaimTemplates(cluster *riakv1.RiakCluster, existing *appsv1.StatefulSet) []corev1.PersistentVolumeClaim {
	if existing.UID != "" {
		return existing.Spec.VolumeClaimTemplates
	}
	if cluster.Spec.EphemeralStorage {
		return nil
	}
	// Unset must stay unset: an empty class name means "no dynamic provisioning", not "the default
	// StorageClass".
	var class *string
	if cluster.Spec.StorageClassName != "" {
		class = &cluster.Spec.StorageClassName
	}
	return []corev1.PersistentVolumeClaim{{
		ObjectMeta: metav1.ObjectMeta{Name: "data"},
		Spec: corev1.PersistentVolumeClaimSpec{
			AccessModes:      []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
			StorageClassName: class,
			Resources: corev1.VolumeResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceStorage: requestedStorage(cluster)},
			},
		},
	}}
}

func requestedStorage(cluster *riakv1.RiakCluster) resource.Quantity {
	if cluster.Spec.StorageSize != nil {
		return *cluster.Spec.StorageSize
	}
	return resource.MustParse(defaultStorageSize)
}

// reconcileVolumeSize grows the data volumes to spec.storageSize, online where the storage driver
// can. The nodes keep running whatever happens here: a class that cannot expand volumes and a
// smaller size, which Kubernetes does not support, are only reported.
func (r *RiakClusterReconciler) reconcileVolumeSize(ctx context.Context, cluster *riakv1.RiakCluster) error {
	if cluster.Spec.EphemeralStorage {
		return nil
	}
	want := requestedStorage(cluster)
	var growing, larger, failed []string
	for i := int32(0); i < cluster.Spec.Size; i++ {
		pvc := &corev1.PersistentVolumeClaim{}
		name := fmt.Sprintf("data-%s-%d", cluster.Name, i)
		if err := r.Get(ctx, client.ObjectKey{Namespace: cluster.Namespace, Name: name}, pvc); err != nil {
			if apierrors.IsNotFound(err) {
				continue // the StatefulSet has not created it yet
			}
			return err
		}
		if pvc.Status.Phase != corev1.ClaimBound {
			continue // only bound claims can be resized
		}
		request, capacity := pvc.Spec.Resources.Requests[corev1.ResourceStorage], pvc.Status.Capacity[corev1.ResourceStorage]
		switch request.Cmp(want) {
		case 1:
			larger = append(larger, fmt.Sprintf("%s (%s)", name, request.String()))
			continue
		case -1:
			patch := client.MergeFrom(pvc.DeepCopy())
			pvc.Spec.Resources.Requests[corev1.ResourceStorage] = want
			if err := r.Patch(ctx, pvc, patch); err != nil {
				if !apierrors.IsForbidden(err) && !apierrors.IsInvalid(err) {
					return err
				}
				failed = append(failed, fmt.Sprintf("%s: %v", name, err))
				continue
			}
			log.FromContext(ctx).Info("expanding data volume", "cluster", cluster.Name, "claim", name,
				"from", request.String(), "to", want.String())
			growing = append(growing, name)
		default:
			if capacity.Cmp(want) < 0 {
				growing = append(growing, name)
			}
		}
	}

	report := func(reason, message string) {
		setCondition(&cluster.Status.Conditions, conditionStorageResized, false, cluster.Generation, reason, message)
	}
	switch {
	case len(failed) > 0:
		report("ExpansionRefused", "cannot expand "+strings.Join(failed, "; "))
	case len(larger) > 0:
		report("ShrinkNotSupported", fmt.Sprintf("volumes cannot be made smaller than they are; spec.storageSize is %s but %s",
			want.String(), strings.Join(larger, ", ")))
	case len(growing) > 0:
		report("Expanding", fmt.Sprintf("waiting for %s to grow to %s", strings.Join(growing, ", "), want.String()))
	default:
		meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionStorageResized)
	}
	return nil
}
