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
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

var _ = Describe("isolation of the node-to-node ports", func() {
	ctx := context.Background()
	newCluster := func(name string, spec riakv1.RiakClusterSpec) (*RiakClusterReconciler, *riakv1.RiakCluster) {
		spec.Size = 3
		c := &riakv1.RiakCluster{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: spec}
		Expect(k8sClient.Create(ctx, c)).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(ctx, c)
			for _, o := range []client.Object{
				&appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}},
				&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: erlangCookieSecretName(name), Namespace: "default"}},
			} {
				_ = k8sClient.Delete(ctx, o)
			}
		})
		return &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}, c
	}
	cookieEnv := func(name string) *corev1.EnvVar {
		sts := &appsv1.StatefulSet{}
		Expect(k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: "default"}, sts)).To(Succeed())
		for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
			if e.Name == erlangCookieEnv {
				return &e
			}
		}
		return nil
	}
	secretKey := func(name string) client.ObjectKey {
		return client.ObjectKey{Name: erlangCookieSecretName(name), Namespace: "default"}
	}

	Describe("Erlang cookie", func() {
		It("gives a new cluster a random cookie and never changes it", func() {
			r, c := newCluster("cookie-new", riakv1.RiakClusterSpec{})
			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())

			first := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, secretKey(c.Name), first)).To(Succeed())
			Expect(first.Data[erlangCookieKey]).To(HaveLen(64))
			Expect(metav1.IsControlledBy(first, c)).To(BeTrue())
			Expect(cookieEnv(c.Name).ValueFrom.SecretKeyRef.Name).To(Equal(first.Name))

			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
			again := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, secretKey(c.Name), again)).To(Succeed())
			Expect(again.Data).To(Equal(first.Data))
		})

		It("leaves a cluster from an older operator on the cookie it runs with", func() {
			r, c := newCluster("cookie-old", riakv1.RiakClusterSpec{})
			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), sts)).To(Succeed())
			env := sts.Spec.Template.Spec.Containers[0].Env
			kept := env[:0:0]
			for _, e := range env {
				if e.Name != erlangCookieEnv {
					kept = append(kept, e)
				}
			}
			sts.Spec.Template.Spec.Containers[0].Env = kept
			Expect(k8sClient.Update(ctx, sts)).To(Succeed())
			Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: erlangCookieSecretName(c.Name), Namespace: "default"}})).To(Succeed())

			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
			Expect(cookieEnv(c.Name)).To(BeNil())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey(c.Name), &corev1.Secret{}))).To(BeTrue())
		})

		It("refuses to touch a running cluster whose cookie Secret is gone or empty", func() {
			r, c := newCluster("cookie-lost", riakv1.RiakClusterSpec{})
			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
			secret := &corev1.Secret{}
			Expect(k8sClient.Get(ctx, secretKey(c.Name), secret)).To(Succeed())

			secret.Data = nil
			Expect(k8sClient.Update(ctx, secret)).To(Succeed())
			Expect(r.reconcileStatefulSet(ctx, c)).To(MatchError(ContainSubstring("has no key")))

			Expect(k8sClient.Delete(ctx, secret)).To(Succeed())
			Expect(r.reconcileStatefulSet(ctx, c)).To(MatchError(ContainSubstring("is missing")))
			Expect(cookieEnv(c.Name)).NotTo(BeNil(), "the pod template must stay as it is")
		})

		It("keeps the cookie of nodes that run without their StatefulSet", func() {
			r, c := newCluster("cookie-orphan", riakv1.RiakClusterSpec{})
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: c.Name + "-0", Namespace: "default", Labels: riakPodLabels(c)},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "riak", Image: "riak"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })

			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
			Expect(cookieEnv(c.Name)).To(BeNil())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey(c.Name), &corev1.Secret{}))).To(BeTrue())
		})

		It("takes over the Secret of a deleted cluster of the same name, but nobody else's", func() {
			for kind, taken := range map[string]bool{"RiakCluster": true, "ExternalSecret": false} {
				r, c := newCluster("cookie-"+strings.ToLower(kind), riakv1.RiakClusterSpec{})
				secret := &corev1.Secret{
					ObjectMeta: metav1.ObjectMeta{Name: erlangCookieSecretName(c.Name), Namespace: "default",
						OwnerReferences: []metav1.OwnerReference{{APIVersion: riakv1.GroupVersion.String(), Kind: kind,
							Name: c.Name, UID: "other", Controller: ptr(true)}}},
					Data: map[string][]byte{erlangCookieKey: []byte("cookie")},
				}
				Expect(k8sClient.Create(ctx, secret)).To(Succeed())
				Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
				Expect(k8sClient.Get(ctx, secretKey(c.Name), secret)).To(Succeed())
				Expect(metav1.IsControlledBy(secret, c)).To(Equal(taken))
				Expect(secret.OwnerReferences).To(HaveLen(1))
				Expect(secret.Data).To(HaveKeyWithValue(erlangCookieKey, []byte("cookie")))
				Expect(cookieEnv(c.Name)).NotTo(BeNil())
			}
		})

		It("stays out of the way when riakConfig sets distributed_cookie", func() {
			r, c := newCluster("cookie-own", riakv1.RiakClusterSpec{RiakConfig: map[string]string{distributedCookieConf: "mine"}})
			Expect(r.reconcileStatefulSet(ctx, c)).To(Succeed())
			Expect(cookieEnv(c.Name)).To(BeNil())
			Expect(apierrors.IsNotFound(k8sClient.Get(ctx, secretKey(c.Name), &corev1.Secret{}))).To(BeTrue())
		})
	})

	Describe("NetworkPolicy", func() {
		get := func(name string) (*networkingv1.NetworkPolicy, error) {
			np := &networkingv1.NetworkPolicy{}
			return np, k8sClient.Get(ctx, client.ObjectKey{Name: name, Namespace: "default"}, np)
		}
		portsOf := func(rule networkingv1.NetworkPolicyIngressRule) []int {
			out := make([]int, 0, len(rule.Ports))
			for _, p := range rule.Ports {
				out = append(out, p.Port.IntValue())
			}
			return out
		}

		It("opens every port to the cluster's pods and only the client ports to others", func() {
			r, c := newCluster("np-default", riakv1.RiakClusterSpec{})
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err := get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.Spec.PolicyTypes).To(ConsistOf(networkingv1.PolicyTypeIngress))
			Expect(np.Spec.Ingress).To(HaveLen(2))
			Expect(np.Spec.Ingress[0].Ports).To(BeEmpty())
			Expect(np.Spec.Ingress[0].From).To(HaveLen(1))
			Expect(np.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(Equal(
				map[string]string{"app": "riak", "cluster": c.Name}))
			Expect(np.Spec.Ingress[1].From).To(BeEmpty())
			Expect(portsOf(np.Spec.Ingress[1])).To(Equal([]int{8087, 8098}))

			before := np.ResourceVersion
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err = get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.ResourceVersion).To(Equal(before), "an unchanged policy must not be rewritten every 10 s")
		})

		It("adds the HTTPS and metrics ports and limits them to clientsFrom and metricsFrom", func() {
			peer := networkingv1.NetworkPolicyPeer{PodSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "shop"}}}
			prometheus := networkingv1.NetworkPolicyPeer{NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{"name": "monitoring"}}}
			r, c := newCluster("np-clients", riakv1.RiakClusterSpec{
				TLS:        &riakv1.TLSConfig{Enabled: true},
				Monitoring: &riakv1.MonitoringConfig{Enabled: true},
				NetworkPolicy: &riakv1.NetworkPolicyConfig{
					ClientsFrom: []networkingv1.NetworkPolicyPeer{peer},
					MetricsFrom: []networkingv1.NetworkPolicyPeer{prometheus},
				},
			})
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err := get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.Spec.Ingress).To(HaveLen(3))
			Expect(portsOf(np.Spec.Ingress[1])).To(Equal([]int{8087, 8098, 8443}))
			Expect(np.Spec.Ingress[1].From).To(Equal([]networkingv1.NetworkPolicyPeer{peer}))
			Expect(portsOf(np.Spec.Ingress[2])).To(Equal([]int{7979}))
			Expect(np.Spec.Ingress[2].From).To(Equal([]networkingv1.NetworkPolicyPeer{prometheus}))
		})

		foreign := func(name string, selector map[string]string) *networkingv1.NetworkPolicy {
			np := &networkingv1.NetworkPolicy{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"},
				Spec: networkingv1.NetworkPolicySpec{
					PodSelector: metav1.LabelSelector{MatchLabels: selector},
					PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
				},
			}
			Expect(k8sClient.Create(ctx, np)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, np) })
			return np
		}
		condition := func(c *riakv1.RiakCluster) *metav1.Condition {
			return meta.FindStatusCondition(c.Status.Conditions, conditionNetworkPolicyReady)
		}

		It("neither changes nor deletes a policy of the same name that is not the operator's", func() {
			r, c := newCluster("np-taken", riakv1.RiakClusterSpec{})
			before := foreign(c.Name, map[string]string{"cluster": c.Name})
			c.Spec.NetworkPolicy = &riakv1.NetworkPolicyConfig{}
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			Expect(condition(c).Reason).To(Equal("NameTaken"))

			c.Spec.NetworkPolicy.Enabled = ptr(false)
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			Expect(condition(c)).To(BeNil())
			np, err := get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.ResourceVersion).To(Equal(before.ResourceVersion))
		})

		It("does not open ports that another policy closes, unless the spec says so", func() {
			r, c := newCluster("np-guarded", riakv1.RiakClusterSpec{Monitoring: &riakv1.MonitoringConfig{Enabled: true}})
			foreign("np-guarded-other-pods", map[string]string{"app": "shop"})
			mine := foreign("np-guarded-mine", map[string]string{"cluster": c.Name})
			nodesOnly := func() {
				GinkgoHelper()
				Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
				np, err := get(c.Name)
				Expect(err).NotTo(HaveOccurred())
				Expect(np.Spec.Ingress).To(HaveLen(1))
				Expect(np.Spec.Ingress[0].From[0].PodSelector.MatchLabels).To(Equal(riakPodLabels(c)))
				Expect(condition(c).Reason).To(Equal("OtherPolicyFound"))
				Expect(condition(c).Message).To(ContainSubstring(mine.Name))
			}
			nodesOnly()

			c.Spec.NetworkPolicy = &riakv1.NetworkPolicyConfig{Enabled: ptr(true)}
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err := get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.Spec.Ingress).To(HaveLen(3))
			Expect(condition(c)).To(BeNil())

			c.Spec.NetworkPolicy = nil
			nodesOnly()

			Expect(k8sClient.Delete(ctx, mine)).To(Succeed())
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err = get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.Spec.Ingress).To(HaveLen(3))
			Expect(condition(c)).To(BeNil())
		})

		It("sees a policy for a single Riak pod, and names the first of several", func() {
			r, c := newCluster("np-pod", riakv1.RiakClusterSpec{})
			foreign("np-pod-b", map[string]string{appsv1.StatefulSetPodNameLabel: c.Name + "-2"})
			foreign("np-pod-a", map[string]string{appsv1.PodIndexLabel: "1"})
			foreign("np-pod-0", map[string]string{appsv1.PodIndexLabel: "3"})
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			Expect(condition(c).Message).To(ContainSubstring("np-pod-a "))
		})

		It("is written even when TLS is misconfigured", func() {
			r, c := newCluster("np-tls-broken", riakv1.RiakClusterSpec{TLS: &riakv1.TLSConfig{Enabled: true}})
			DeferCleanup(func() {
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c)).To(Succeed())
				c.Finalizers = nil
				Expect(k8sClient.Update(ctx, c)).To(Succeed())
			})
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)})
			Expect(err).To(HaveOccurred())
			_, err = get(c.Name)
			Expect(err).NotTo(HaveOccurred())
		})

		It("takes back its own policy when that lost its owner", func() {
			r, c := newCluster("np-restored", riakv1.RiakClusterSpec{})
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err := get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			np.OwnerReferences = nil
			Expect(k8sClient.Update(ctx, np)).To(Succeed())
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			np, err = get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(metav1.IsControlledBy(np, c)).To(BeTrue())
			Expect(condition(c)).To(BeNil())
		})

		It("reports a peer the API server rejects and goes on with the rest", func() {
			r, c := newCluster("np-invalid", riakv1.RiakClusterSpec{NetworkPolicy: &riakv1.NetworkPolicyConfig{
				ClientsFrom: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "10.0.0.5"}}},
			}})
			DeferCleanup(func() { // the reconcile adds a finalizer
				Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c)).To(Succeed())
				c.Finalizers = nil
				Expect(k8sClient.Update(ctx, c)).To(Succeed())
			})
			_, err := r.Reconcile(ctx, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(c)})
			Expect(err).NotTo(HaveOccurred())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), &appsv1.StatefulSet{})).To(Succeed())
			Expect(k8sClient.Get(ctx, client.ObjectKeyFromObject(c), c)).To(Succeed())
			Expect(condition(c).Reason).To(Equal("Failed"))
			Expect(condition(c).Message).To(ContainSubstring("10.0.0.5"))
			np, err := get(c.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(np.Spec.Ingress).To(HaveLen(1), "a mistake must not leave the ports open")
		})

		It("is removed when disabled", func() {
			r, c := newCluster("np-off", riakv1.RiakClusterSpec{})
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			c.Spec.NetworkPolicy = &riakv1.NetworkPolicyConfig{Enabled: ptr(false)}
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed())
			_, err := get(c.Name)
			Expect(apierrors.IsNotFound(err)).To(BeTrue())
			Expect(r.reconcileNetworkPolicy(ctx, c)).To(Succeed(), "removing it twice is fine")
		})
	})
})
