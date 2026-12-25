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
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	policyv1 "k8s.io/api/policy/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

var _ = Describe("rollout settings of a RiakCluster", func() {
	const (
		ns          = "default"
		clusterName = "rollout-cluster"
	)
	nn := types.NamespacedName{Name: clusterName, Namespace: ns}

	reconcileOnce := func() {
		_, err := reconcileCluster(ctx, clusterName, ns)
		Expect(err).NotTo(HaveOccurred())
	}
	getSTS := func() *appsv1.StatefulSet {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		return sts
	}
	getCluster := func() *riakv1.RiakCluster {
		c := &riakv1.RiakCluster{}
		Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
		return c
	}

	BeforeEach(func() {
		Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
			ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
			Spec:       riakv1.RiakClusterSpec{Size: 3, Image: "basho/riak-kv:latest"},
		})).To(Succeed())
		reconcileOnce()
	})
	AfterEach(func() {
		_ = k8sClient.Delete(ctx, getCluster())
		_, _ = reconcileCluster(ctx, clusterName, ns)
	})

	It("parses pod ordinals", func() {
		o, ok := podOrdinal("my-cluster-12")
		Expect(ok).To(BeTrue())
		Expect(o).To(Equal(int32(12)))
		_, ok = podOrdinal("no-ordinal-x")
		Expect(ok).To(BeFalse())
	})

	It("keeps the pods' termination grace period configurable, 300 s by default", func() {
		Expect(*getSTS().Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(300)))

		c := getCluster()
		grace := int64(900)
		c.Spec.TerminationGracePeriodSeconds = &grace
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		reconcileOnce()
		Expect(*getSTS().Spec.Template.Spec.TerminationGracePeriodSeconds).To(Equal(int64(900)))
	})

	It("creates a PodDisruptionBudget allowing one unavailable pod, and removes it when disabled", func() {
		pdb := &policyv1.PodDisruptionBudget{}
		Expect(k8sClient.Get(ctx, nn, pdb)).To(Succeed())
		Expect(pdb.Spec.MaxUnavailable.IntValue()).To(Equal(1))
		Expect(pdb.Spec.Selector.MatchLabels).To(Equal(map[string]string{"app": "riak", "cluster": clusterName}))

		c := getCluster()
		off := false
		c.Spec.PodDisruptionBudget = &riakv1.PodDisruptionBudgetConfig{Enabled: &off}
		Expect(k8sClient.Update(ctx, c)).To(Succeed())
		reconcileOnce()
		Expect(apierrors.IsNotFound(k8sClient.Get(ctx, nn, &policyv1.PodDisruptionBudget{}))).To(BeTrue())
	})
})
