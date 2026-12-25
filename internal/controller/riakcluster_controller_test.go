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
	"sort"
	"strings"

	"github.com/go-logr/logr"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
	"github.com/marthydavid/openriak-operator/internal/riak"
)

// reconcileCluster is a helper that creates the reconciler and calls Reconcile.
func reconcileCluster(ctx context.Context, name, namespace string) (*RiakClusterReconciler, error) { //nolint:unparam
	r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
	_, err := r.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: namespace},
	})
	return r, err
}

// reconcileClusterWithImage creates a reconciler with the given DefaultImage and calls Reconcile.
func reconcileClusterWithImage(ctx context.Context, name, namespace, defaultImage string) error {
	r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme(), DefaultImage: defaultImage}
	_, err := r.Reconcile(ctx, reconcile.Request{
		NamespacedName: types.NamespacedName{Name: name, Namespace: namespace},
	})
	return err
}

var _ = Describe("RiakCluster Controller", func() {
	const ns = "default"
	ctx := context.Background()

	// cleanupCluster deletes the cluster and runs a reconcile to drain the finalizer.
	cleanupCluster := func(name string) {
		cluster := &riakv1.RiakCluster{}
		nn := types.NamespacedName{Name: name, Namespace: ns}
		if err := k8sClient.Get(ctx, nn, cluster); err != nil {
			return
		}
		_ = k8sClient.Delete(ctx, cluster)
		_, _ = reconcileCluster(ctx, name, ns)
	}

	Context("basic reconciliation", func() {
		const clusterName = "test-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		BeforeEach(func() {
			existing := &riakv1.RiakCluster{}
			if err := k8sClient.Get(ctx, nn, existing); err != nil && errors.IsNotFound(err) {
				Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
					ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
					Spec:       riakv1.RiakClusterSpec{Size: 3, Image: "basho/riak-kv:latest"},
				})).To(Succeed())
			}
		})

		AfterEach(func() { cleanupCluster(clusterName) })

		It("creates StatefulSet, headless Service and client Service", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(*sts.Spec.Replicas).To(Equal(int32(3)))
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("basho/riak-kv:latest"))

			By("anti-affinity selecting only this cluster's Riak pods")
			terms := sts.Spec.Template.Spec.Affinity.PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution
			Expect(terms).To(HaveLen(1))
			Expect(terms[0].TopologyKey).To(Equal("kubernetes.io/hostname"))
			Expect(terms[0].LabelSelector.MatchLabels).To(Equal(map[string]string{"app": "riak", "cluster": clusterName}))
			sel, err := metav1.LabelSelectorAsSelector(terms[0].LabelSelector)
			Expect(err).NotTo(HaveOccurred())
			Expect(sel.Matches(labels.Set(sts.Spec.Template.Labels))).To(BeTrue(), "Riak pods must match")
			Expect(sel.Matches(labels.Set{"cluster": clusterName})).To(BeFalse(), "an unrelated pod labelled cluster=<name> must not match")
			Expect(sel.Matches(labels.Set{"app": "riak", "cluster": "other"})).To(BeFalse())

			headless := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-headless", Namespace: ns}, headless)).To(Succeed())
			Expect(headless.Spec.ClusterIP).To(Equal(corev1.ClusterIPNone))

			clientSvc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, nn, clientSvc)).To(Succeed())
			Expect(clientSvc.Spec.Type).To(Equal(corev1.ServiceTypeClusterIP))
		})

		It("adds finalizer and sets phase", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			cluster := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, cluster)).To(Succeed())
			Expect(cluster.Finalizers).To(ContainElement(riakClusterFinalizerName))
			Expect(cluster.Status.Phase).NotTo(BeEmpty())
		})

		It("reconcile is idempotent on second call", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("custom spec", func() {
		const clusterName = "custom-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}
		storageSize := resource.MustParse("20Gi")

		BeforeEach(func() {
			existing := &riakv1.RiakCluster{}
			if err := k8sClient.Get(ctx, nn, existing); err != nil && errors.IsNotFound(err) {
				Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
					ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
					Spec: riakv1.RiakClusterSpec{
						Size:        5,
						Image:       "basho/riak-kv:2.9",
						ServicePort: 8087,
						StorageSize: &storageSize,
						RiakConfig: map[string]string{
							"ring_size":                             "64",
							"memory_backend.ttl":                    "60s",
							"multi_backend.mem_ttl.storage_backend": "memory",
						},
						Resources: &corev1.ResourceRequirements{
							Requests: corev1.ResourceList{
								corev1.ResourceCPU:    resource.MustParse("1"),
								corev1.ResourceMemory: resource.MustParse("2Gi"),
							},
						},
					},
				})).To(Succeed())
			}
		})

		AfterEach(func() { cleanupCluster(clusterName) })

		It("honours replica count and custom image", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(*sts.Spec.Replicas).To(Equal(int32(5)))
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("basho/riak-kv:2.9"))

			// riakConfig keys map to the entrypoint's RIAK_CONFIG_* scheme
			// (dot -> double underscore), so any riak.conf key passes through.
			envMap := map[string]string{}
			var configOrder []string
			for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
				envMap[e.Name] = e.Value
				if strings.HasPrefix(e.Name, "RIAK_CONFIG_") {
					configOrder = append(configOrder, e.Name)
				}
			}
			Expect(envMap["RIAK_CONFIG_RING_SIZE"]).To(Equal("64"))
			Expect(envMap["RIAK_CONFIG_MEMORY_BACKEND__TTL"]).To(Equal("60s"))
			Expect(envMap["RIAK_CONFIG_MULTI_BACKEND__MEM_TTL__STORAGE_BACKEND"]).To(Equal("memory"))
			// Sorted deterministically: CreateOrUpdate diffs the pod template, so
			// map-random ordering would roll pods on every reconcile.
			Expect(sort.StringsAreSorted(configOrder)).To(BeTrue(),
				"RIAK_CONFIG_* env vars must be emitted in sorted key order")
		})
	})

	Context("ephemeral storage", func() {
		const clusterName = "ephemeral-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		It("uses an emptyDir data volume and no PVC template", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:             1,
					Image:            "basho/riak-kv:latest",
					EphemeralStorage: true,
				},
			})).To(Succeed())

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())

			// No PVC template is emitted for ephemeral clusters.
			Expect(sts.Spec.VolumeClaimTemplates).To(BeEmpty())

			// An emptyDir "data" volume backs the mount at /var/lib/riak.
			var dataVol *corev1.Volume
			for i := range sts.Spec.Template.Spec.Volumes {
				if sts.Spec.Template.Spec.Volumes[i].Name == "data" {
					dataVol = &sts.Spec.Template.Spec.Volumes[i]
				}
			}
			Expect(dataVol).NotTo(BeNil(), "expected an emptyDir 'data' volume")
			Expect(dataVol.EmptyDir).NotTo(BeNil())
			Expect(sts.Spec.Template.Spec.Containers[0].VolumeMounts).To(ContainElement(
				corev1.VolumeMount{Name: "data", MountPath: "/var/lib/riak"}))
		})

		// StatefulSet.spec.volumeClaimTemplates is immutable, so a storage-mode
		// flip can never take effect; the reconcile must fail fast with a clear
		// error instead of looping on the API server's "Forbidden" rejection.
		It("rejects switching an existing durable cluster to ephemeral storage", func() {
			const name = "durable-to-ephemeral"
			key := types.NamespacedName{Name: name, Namespace: ns}
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:             1,
					Image:            "basho/riak-kv:latest",
					StorageClassName: "standard",
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}})
				_ = k8sClient.Delete(ctx, cluster)
			})

			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileStatefulSet(ctx, cluster)).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(sts.Spec.VolumeClaimTemplates).NotTo(BeEmpty())

			cluster.Spec.EphemeralStorage = true
			err := r.reconcileStatefulSet(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("storage mode is immutable"))
		})

		It("rejects switching an existing ephemeral cluster to durable storage", func() {
			const name = "ephemeral-to-durable"
			key := types.NamespacedName{Name: name, Namespace: ns}
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:             1,
					Image:            "basho/riak-kv:latest",
					EphemeralStorage: true,
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())
			DeferCleanup(func() {
				_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{
					ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}})
				_ = k8sClient.Delete(ctx, cluster)
			})

			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileStatefulSet(ctx, cluster)).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, key, sts)).To(Succeed())
			Expect(sts.Spec.VolumeClaimTemplates).To(BeEmpty())

			cluster.Spec.EphemeralStorage = false
			cluster.Spec.StorageClassName = "standard"
			err := r.reconcileStatefulSet(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("storage mode is immutable"))
		})
	})

	Context("cluster deletion", func() {
		const clusterName = "delete-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		It("removes the finalizer so the object can be deleted", func() {
			By("creating and reconciling the cluster")
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest"},
			})).To(Succeed())

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			cluster := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, cluster)).To(Succeed())
			Expect(cluster.Finalizers).To(ContainElement(riakClusterFinalizerName))

			By("deleting and reconciling again")
			Expect(k8sClient.Delete(ctx, cluster)).To(Succeed())
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			// After deletion reconcile the object should be gone or have no finalizer.
			updated := &riakv1.RiakCluster{}
			err = k8sClient.Get(ctx, nn, updated)
			if err == nil {
				Expect(updated.Finalizers).NotTo(ContainElement(riakClusterFinalizerName))
			} else {
				Expect(errors.IsNotFound(err)).To(BeTrue())
			}
		})
	})

	Context("monitoring enabled", func() {
		const clusterName = "monitored-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		BeforeEach(func() {
			existing := &riakv1.RiakCluster{}
			if err := k8sClient.Get(ctx, nn, existing); err != nil && errors.IsNotFound(err) {
				Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
					ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
					Spec: riakv1.RiakClusterSpec{
						Size:  1,
						Image: "basho/riak-kv:latest",
						Monitoring: &riakv1.MonitoringConfig{
							Enabled: true,
						},
					},
				})).To(Succeed())
			}
		})

		AfterEach(func() { cleanupCluster(clusterName) })

		It("injects the exporter sidecar, ConfigMap, Service port and a PodMonitor (default)", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			By("the exporter ConfigMap holding the riak module")
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: clusterName + "-metrics-exporter", Namespace: ns}, cm)).To(Succeed())
			Expect(cm.Data["config.yml"]).To(ContainSubstring("riak_node_gets"))

			By("the StatefulSet carrying the metrics-exporter sidecar and config volume")
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			var sawSidecar bool
			for _, c := range sts.Spec.Template.Spec.Containers {
				if c.Name == "metrics-exporter" {
					sawSidecar = true
					Expect(c.Ports[0].ContainerPort).To(Equal(riakMetricsPort))
				}
			}
			Expect(sawSidecar).To(BeTrue(), "expected metrics-exporter sidecar")
			var sawVol bool
			for _, v := range sts.Spec.Template.Spec.Volumes {
				if v.Name == "metrics-exporter-config" {
					sawVol = true
				}
			}
			Expect(sawVol).To(BeTrue(), "expected metrics-exporter-config volume")

			By("the client Service exposing the metrics port")
			svc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, nn, svc)).To(Succeed())
			var sawMetricsPort bool
			for _, p := range svc.Spec.Ports {
				if p.Name == riakMetricsPortName && p.Port == riakMetricsPort {
					sawMetricsPort = true
				}
			}
			Expect(sawMetricsPort).To(BeTrue(), "expected metrics Service port")

			By("a PodMonitor (the default scrapeKind) created for the cluster, and no ServiceMonitor")
			pm := newMonitor("PodMonitor")
			Expect(k8sClient.Get(ctx, types.NamespacedName{
				Name: clusterName + "-metrics", Namespace: ns}, pm)).To(Succeed())
			sel, _, _ := unstructured.NestedStringMap(pm.Object, "spec", "selector", "matchLabels")
			Expect(sel).To(Equal(map[string]string{"app": "riak", "cluster": clusterName}))
			eps, _, _ := unstructured.NestedSlice(pm.Object, "spec", "podMetricsEndpoints")
			Expect(eps).To(HaveLen(1))
			Expect(eps[0]).To(HaveKeyWithValue("port", "metrics"))
			Expect(eps[0]).To(HaveKeyWithValue("path", "/probe"))
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{
				Name: clusterName + "-metrics", Namespace: ns}, newMonitor("ServiceMonitor")))).To(BeTrue())

			By("a second reconcile being idempotent (PodMonitor already exists)")
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("scrape kind and custom exporter rules", func() {
		const clusterName = "scrape-kind-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}
		monName := types.NamespacedName{Name: clusterName + "-metrics", Namespace: ns}

		exists := func(kind string) bool {
			err := k8sClient.Get(ctx, monName, newMonitor(kind))
			if err != nil {
				Expect(errors.IsNotFound(err)).To(BeTrue(), "unexpected error: %v", err)
			}
			return err == nil
		}
		setMonitoring := func(m *riakv1.MonitoringConfig) {
			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			c.Spec.Monitoring = m
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
		}

		BeforeEach(func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:       1,
					Image:      "basho/riak-kv:latest",
					Monitoring: &riakv1.MonitoringConfig{Enabled: true},
				},
			})).To(Succeed())
		})
		AfterEach(func() {
			cleanupCluster(clusterName)
			_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "my-rules", Namespace: ns}})
		})

		It("defaults scrapeKind to PodMonitor in the API", func() {
			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			Expect(c.Spec.Monitoring.ScrapeKind).To(Equal(riakv1.ScrapeKindPodMonitor))
		})

		It("switches PodMonitor -> ServiceMonitor -> None without leaving the other behind", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(exists("PodMonitor")).To(BeTrue())
			Expect(exists("ServiceMonitor")).To(BeFalse())

			setMonitoring(&riakv1.MonitoringConfig{Enabled: true, ScrapeKind: riakv1.ScrapeKindServiceMonitor})
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(exists("ServiceMonitor")).To(BeTrue())
			Expect(exists("PodMonitor")).To(BeFalse())
			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			Expect(c.Status.MonitoringStatus.ScrapeKind).To(Equal(riakv1.ScrapeKindServiceMonitor))
			Expect(c.Status.MonitoringStatus.ScrapeObjectReady).To(BeTrue())
			Expect(c.Status.MonitoringStatus.ServiceMonitorReady).To(BeTrue())

			setMonitoring(&riakv1.MonitoringConfig{Enabled: true, ScrapeKind: riakv1.ScrapeKindNone})
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(exists("ServiceMonitor")).To(BeFalse())
			Expect(exists("PodMonitor")).To(BeFalse())
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			Expect(c.Status.MonitoringStatus.ScrapeKind).To(Equal(riakv1.ScrapeKindNone))
			Expect(c.Status.MonitoringStatus.ScrapeObjectReady).To(BeFalse())
			Expect(c.Status.MonitoringStatus.Enabled).To(BeTrue(), "the exporter stays on without a scrape object")
		})

		It("mounts a user-supplied exporter config and skips the generated ConfigMap", func() {
			setMonitoring(&riakv1.MonitoringConfig{
				Enabled: true,
				MetricsConfig: &riakv1.MetricsConfigSource{ConfigMapKeyRef: corev1.ConfigMapKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "my-rules"}, Key: "rules.yml"}},
			})

			By("failing clearly while the ConfigMap is missing")
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).To(MatchError(ContainSubstring(`ConfigMap "my-rules" not found`)))

			By("failing clearly while the key is missing")
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "my-rules", Namespace: ns},
				Data:       map[string]string{"other": "x"},
			}
			Expect(k8sClient.Create(ctx, cm)).To(Succeed())
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).To(MatchError(ContainSubstring(`has no key "rules.yml"`)))

			By("succeeding once the key exists, projecting it as config.yml")
			cm.Data["rules.yml"] = "modules:\n  riak:\n    metrics: []\n"
			Expect(k8sClient.Update(ctx, cm)).To(Succeed())
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			var vol *corev1.Volume
			for i := range sts.Spec.Template.Spec.Volumes {
				if sts.Spec.Template.Spec.Volumes[i].Name == "metrics-exporter-config" {
					vol = &sts.Spec.Template.Spec.Volumes[i]
				}
			}
			Expect(vol).NotTo(BeNil())
			Expect(vol.ConfigMap.Name).To(Equal("my-rules"))
			Expect(vol.ConfigMap.Items).To(Equal([]corev1.KeyToPath{{Key: "rules.yml", Path: "config.yml"}}))

			generated := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-metrics-exporter", Namespace: ns}, generated)
			Expect(errors.IsNotFound(err)).To(BeTrue(), "the built-in mapping must not be generated")
		})
	})

	Context("metrics over HTTPS", func() {
		const clusterName = "metrics-tls-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}
		tlsName := types.NamespacedName{Name: clusterName + "-tls-metrics", Namespace: ns}

		create := func(monitoringTLS *riakv1.MonitoringTLS) {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:       1,
					Image:      "basho/riak-kv:latest",
					TLS:        &riakv1.TLSConfig{Enabled: true, CertManager: &riakv1.CertManagerConfig{IssuerName: "ca"}},
					Monitoring: &riakv1.MonitoringConfig{Enabled: true, TLS: monitoringTLS},
				},
			})).To(Succeed())
		}
		update := func(change func(*riakv1.RiakClusterSpec)) error {
			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			change(&c.Spec)
			return k8sClient.Update(ctx, c)
		}
		// The operator may not list Secrets, so reading one through its cache hangs for good.
		reconcileOnce := func() {
			wc, err := client.NewWithWatch(cfg, client.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			cached := interceptor.NewClient(wc, interceptor.Funcs{
				Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
					if _, ok := obj.(*corev1.Secret); ok {
						return fmt.Errorf("read of Secret %s through the cache", key.Name)
					}
					return c.Get(ctx, key, obj, opts...)
				},
			})
			r := &RiakClusterReconciler{Client: cached, APIReader: k8sClient, Scheme: k8sClient.Scheme()}
			_, err = r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
			Expect(err).NotTo(HaveOccurred())
		}
		statefulSet := func() *appsv1.StatefulSet {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			return sts
		}
		// What the StatefulSet controller, which envtest lacks, would make of it: the revision it wants
		// and three Ready pods on the revision they have.
		rollout := func(have, want string) {
			sts := statefulSet()
			sts.Status.ObservedGeneration, sts.Status.UpdateRevision = sts.Generation, want
			Expect(k8sClient.Status().Update(ctx, sts)).To(Succeed())
			for i := range 3 {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("%s-%d", clusterName, i), Namespace: ns,
						Labels: map[string]string{"app": "riak", "cluster": clusterName, statefulSetRevisionLabel: have}},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "riak", Image: "x"}, {Name: exporterContainerName, Image: "x"}}},
				}
				_ = k8sClient.Delete(ctx, pod.DeepCopy(), client.GracePeriodSeconds(0))
				Expect(k8sClient.Create(ctx, pod)).To(Succeed())
				pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
				Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			}
		}
		hasExporter := func() bool {
			return slices.ContainsFunc(statefulSet().Spec.Template.Spec.Containers,
				func(c corev1.Container) bool { return c.Name == exporterContainerName })
		}
		exporter := func() corev1.Container {
			Expect(hasExporter()).To(BeTrue())
			containers := statefulSet().Spec.Template.Spec.Containers
			return containers[slices.IndexFunc(containers,
				func(c corev1.Container) bool { return c.Name == exporterContainerName })]
		}
		endpoint := func() map[string]interface{} {
			pm := newMonitor("PodMonitor")
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-metrics", Namespace: ns}, pm)).To(Succeed())
			eps, _, _ := unstructured.NestedSlice(pm.Object, "spec", "podMetricsEndpoints")
			Expect(eps).To(HaveLen(1))
			return eps[0].(map[string]interface{})
		}
		expectHTTP := func() {
			Expect(exporter().Args).To(Equal([]string{"--config.file=/config/config.yml"}))
			Expect(exporter().ReadinessProbe.TCPSocket).NotTo(BeNil())
			Expect(endpoint()).NotTo(HaveKey("scheme"))
			Expect(endpoint()).NotTo(HaveKey("tlsConfig"))
		}
		expectHTTPS := func() {
			Expect(exporter().Args).To(ContainElement("--web.config.file=/tls/web.yml"))
			Expect(exporter().ReadinessProbe.TCPSocket).To(BeNil())
			Expect(exporter().ReadinessProbe.HTTPGet.Scheme).To(Equal(corev1.URISchemeHTTPS))
			Expect(endpoint()).To(HaveKeyWithValue("scheme", "https"))
			Expect(endpoint()).To(HaveKeyWithValue("tlsConfig", map[string]interface{}{
				"ca":         map[string]interface{}{"secret": map[string]interface{}{"name": tlsName.Name, "key": "ca.crt"}},
				"serverName": clusterName + "." + ns + ".svc",
			}))
		}
		exporterError := func() string {
			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			return c.Status.MonitoringStatus.ExporterError
		}
		issue := func(keys ...string) {
			secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tlsName.Name, Namespace: ns}, Data: map[string][]byte{}}
			_ = k8sClient.Delete(ctx, secret)
			for _, k := range keys {
				secret.Data[k] = []byte("x")
			}
			Expect(k8sClient.Create(ctx, secret)).To(Succeed())
		}
		AfterEach(func() {
			cleanupCluster(clusterName)
			Expect(k8sClient.DeleteAllOf(ctx, &corev1.Pod{}, client.InNamespace(ns),
				client.MatchingLabels{"cluster": clusterName}, client.GracePeriodSeconds(0))).To(Succeed())
			_ = k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tlsName.Name, Namespace: ns}})
			_ = k8sClient.Delete(ctx, &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: tlsName.Name, Namespace: ns}})
			cert := &unstructured.Unstructured{}
			cert.SetGroupVersionKind(certificateGVK)
			cert.SetName(tlsName.Name)
			cert.SetNamespace(ns)
			_ = k8sClient.Delete(ctx, cert)
			pm := newMonitor("PodMonitor")
			pm.SetName(clusterName + "-metrics")
			pm.SetNamespace(ns)
			_ = k8sClient.Delete(ctx, pm)
			_ = k8sClient.Delete(ctx, &appsv1.StatefulSet{ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns}})
		})

		It("is the default for a new cluster with TLS", func() {
			create(nil)
			reconcileOnce()
			expectHTTPS()
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, tlsName, cm)).To(Succeed())
			Expect(cm.Data["web.yml"]).To(And(ContainSubstring("cert_file: /tls/tls.crt"), ContainSubstring("key_file: /tls/tls.key")))
		})

		It("moves a running cluster only when the certificate is there, and blocks nothing until then", func() {
			create(&riakv1.MonitoringTLS{Enabled: ptr(false)})
			reconcileOnce()
			expectHTTP()
			before := statefulSet().Spec.Template

			By("dropping the opt-out, which is what an operator upgrade looks like")
			Expect(update(func(s *riakv1.RiakClusterSpec) { s.Monitoring.TLS = nil; s.Size = 3 })).To(Succeed())
			reconcileOnce()
			expectHTTP()
			Expect(statefulSet().Spec.Template).To(Equal(before))
			Expect(*statefulSet().Spec.Replicas).To(Equal(int32(3)))

			By("following a corrected issuer")
			Expect(update(func(s *riakv1.RiakClusterSpec) { s.TLS.CertManager.IssuerName = "other" })).To(Succeed())
			reconcileOnce()
			cert := &unstructured.Unstructured{}
			cert.SetGroupVersionKind(certificateGVK)
			Expect(k8sClient.Get(ctx, tlsName, cert)).To(Succeed())
			issuer, _, _ := unstructured.NestedString(cert.Object, "spec", "issuerRef", "name")
			Expect(issuer).To(Equal("other"))
			names, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
			Expect(names).To(ContainElement(clusterName + "." + ns + ".svc"))
			usages, _, _ := unstructured.NestedStringSlice(cert.Object, "spec", "usages")
			Expect(usages).NotTo(ContainElement("client auth"))

			By("staying on HTTP while Prometheus would have no CA to check against")
			rollout("a", "a")
			issue("tls.crt", "tls.key")
			reconcileOnce()
			expectHTTP()

			By("not changing the template in the middle of a rollout")
			issue("tls.crt", "tls.key", "ca.crt")
			rollout("a", "b")
			reconcileOnce()
			expectHTTP()

			By("switching once the Secret is complete and nothing is rolling")
			rollout("b", "b")
			reconcileOnce() // notices that the rollout is finished
			reconcileOnce()
			expectHTTPS()

			By("staying on HTTPS when the Secret is lost")
			Expect(k8sClient.Delete(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: tlsName.Name, Namespace: ns}})).To(Succeed())
			reconcileOnce()
			expectHTTPS()

			By("going back to HTTP on request")
			Expect(update(func(s *riakv1.RiakClusterSpec) { s.Monitoring.TLS = &riakv1.MonitoringTLS{Enabled: ptr(false)} })).To(Succeed())
			reconcileOnce()
			expectHTTP()
			Expect(statefulSet().Spec.Template).To(Equal(before))
		})

		It("adds an exporter to a running cluster in one go", func() {
			create(nil)
			Expect(update(func(s *riakv1.RiakClusterSpec) { s.Monitoring = nil })).To(Succeed())
			reconcileOnce()
			Expect(hasExporter()).To(BeFalse())
			before := statefulSet().Spec.Template
			rollout("a", "a")

			By("waiting for the certificate, not adding it with HTTP first")
			Expect(update(func(s *riakv1.RiakClusterSpec) { s.Monitoring = &riakv1.MonitoringConfig{Enabled: true} })).To(Succeed())
			reconcileOnce()
			Expect(statefulSet().Spec.Template).To(Equal(before))
			Expect(errors.IsNotFound(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-metrics", Namespace: ns},
				newMonitor("PodMonitor")))).To(BeTrue())
			Expect(exporterError()).To(HavePrefix("waiting for the Secret " + tlsName.Name))

			issue("tls.crt", "tls.key", "ca.crt")
			rollout("a", "a")
			reconcileOnce()
			expectHTTPS()
		})

		It("says in the status what it waits for", func() {
			create(&riakv1.MonitoringTLS{Enabled: ptr(false)})
			reconcileOnce()
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName + "-0", Namespace: ns, Labels: map[string]string{"app": "riak", "cluster": clusterName}},
				Spec:       corev1.PodSpec{Containers: []corev1.Container{{Name: "riak", Image: "x"}, {Name: exporterContainerName, Image: "x"}}},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			DeferCleanup(func() { _ = k8sClient.Delete(ctx, pod, client.GracePeriodSeconds(0)) })
			pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "riak", Ready: true}, {Name: exporterContainerName, Ready: true}}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			reconcileOnce()
			Expect(exporterError()).To(BeEmpty())

			Expect(update(func(s *riakv1.RiakClusterSpec) { s.Monitoring.TLS = nil })).To(Succeed())
			reconcileOnce()
			Expect(exporterError()).To(And(ContainSubstring("still serving HTTP"), ContainSubstring(tlsName.Name)))
		})

		It("is refused without TLS on the cluster", func() {
			create(nil)
			Expect(update(func(s *riakv1.RiakClusterSpec) {
				s.TLS = nil
				s.Monitoring.TLS = &riakv1.MonitoringTLS{Enabled: ptr(true)}
			})).To(MatchError(ContainSubstring("requires spec.tls.enabled")))
		})
	})

	Context("monitoring with a custom exporter image", func() {
		const clusterName = "monitored-custom-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		BeforeEach(func() {
			existing := &riakv1.RiakCluster{}
			if err := k8sClient.Get(ctx, nn, existing); err != nil && errors.IsNotFound(err) {
				Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
					ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
					Spec: riakv1.RiakClusterSpec{
						Size:  1,
						Image: "basho/riak-kv:latest",
						Monitoring: &riakv1.MonitoringConfig{
							Enabled:       true,
							ExporterImage: "example.com/custom-json-exporter:v9",
						},
					},
				})).To(Succeed())
			}
		})

		AfterEach(func() { cleanupCluster(clusterName) })

		It("uses the override image for the sidecar", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			var image string
			for _, c := range sts.Spec.Template.Spec.Containers {
				if c.Name == "metrics-exporter" {
					image = c.Image
				}
			}
			Expect(image).To(Equal("example.com/custom-json-exporter:v9"))
		})
	})

	Context("monitoring disabled by default", func() {
		const clusterName = "unmonitored-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		BeforeEach(func() {
			existing := &riakv1.RiakCluster{}
			if err := k8sClient.Get(ctx, nn, existing); err != nil && errors.IsNotFound(err) {
				Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
					ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
					Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest"},
				})).To(Succeed())
			}
		})

		AfterEach(func() { cleanupCluster(clusterName) })

		It("adds no sidecar, ConfigMap or ServiceMonitor", func() {
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			for _, c := range sts.Spec.Template.Spec.Containers {
				Expect(c.Name).NotTo(Equal("metrics-exporter"))
			}
			cm := &corev1.ConfigMap{}
			err = k8sClient.Get(ctx, types.NamespacedName{
				Name: clusterName + "-metrics-exporter", Namespace: ns}, cm)
			Expect(errors.IsNotFound(err)).To(BeTrue())
		})
	})

	Context("status update with ready pods", func() {
		const clusterName = "ready-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		It("sets phase to Ready when all pods are ready", func() {
			By("creating a size-1 cluster")
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest"},
			})).To(Succeed())

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			By("creating a pod with Ready condition")
			pod := &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name:      clusterName + "-0",
					Namespace: ns,
					Labels:    map[string]string{"app": "riak", "cluster": clusterName},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{Name: "riak", Image: "basho/riak-kv:latest"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, pod)).To(Succeed())
			// Update the pod status sub-resource so conditions are persisted.
			pod.Status = corev1.PodStatus{
				Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				},
			}
			Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())

			By("reconciling again to pick up the ready pod")
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			cluster := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, cluster)).To(Succeed())
			Expect(cluster.Status.Phase).To(Equal(riakv1.PhaseReady))
			Expect(cluster.Status.ReadyNodes).To(Equal(int32(1)))
		})
	})

	Context("multi-node cluster formation", func() {
		const clusterName = "formation-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		It("is not Ready until the nodes have joined one ring", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 3, Image: "basho/riak-kv:latest"},
			})).To(Succeed())
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			By("creating three Ready pods")
			for i := 0; i < 3; i++ {
				pod := &corev1.Pod{
					ObjectMeta: metav1.ObjectMeta{
						Name:      fmt.Sprintf("%s-%d", clusterName, i),
						Namespace: ns,
						Labels:    map[string]string{"app": "riak", "cluster": clusterName},
					},
					Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "riak", Image: "basho/riak-kv:latest"}}},
				}
				Expect(k8sClient.Create(ctx, pod)).To(Succeed())
				pod.Status = corev1.PodStatus{Conditions: []corev1.PodCondition{
					{Type: corev1.PodReady, Status: corev1.ConditionTrue},
				}}
				Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
			}

			node := func(i int) string {
				return fmt.Sprintf("riak@%s-%d.%s-headless.%s.svc.cluster.local", clusterName, i, clusterName, ns)
			}
			row := func(i int) string { return "valid 33.3% -- " + node(i) + "\n" }
			formed := false
			runner := func(_ context.Context, _ string, args ...string) (string, error) {
				joined := strings.Join(args, " ")
				if !strings.HasSuffix(joined, "member-status") {
					return "", nil
				}
				if formed {
					return row(0) + row(1) + row(2), nil
				}
				for i := 0; i < 3; i++ {
					if strings.Contains(joined, fmt.Sprintf(" %s-%d ", clusterName, i)) {
						return row(i), nil // every node is its own ring
					}
				}
				return "", nil
			}
			r := &RiakClusterReconciler{
				Client: k8sClient, Scheme: k8sClient.Scheme(),
				Executor: riak.NewExecutorWithRunner(logr.Discard(), runner),
			}
			reconcileOnce := func() {
				_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: nn})
				Expect(err).NotTo(HaveOccurred())
			}

			By("reconciling while every node is still a standalone ring")
			reconcileOnce()
			cluster := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, cluster)).To(Succeed())
			Expect(cluster.Status.ReadyNodes).To(Equal(int32(3)))
			Expect(cluster.Status.Phase).To(Equal(riakv1.PhaseCreating))
			Expect(cluster.Status.Conditions).To(ContainElement(
				HaveField("Reason", "FormingCluster")))

			By("reconciling after the ring has formed")
			formed = true
			reconcileOnce()
			Expect(k8sClient.Get(ctx, nn, cluster)).To(Succeed())
			Expect(cluster.Status.Phase).To(Equal(riakv1.PhaseReady))
		})
	})

	Context("default image fallback", func() {
		const clusterName = "default-image-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		It("uses DefaultImage when spec.image is empty", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1},
			})).To(Succeed())

			Expect(reconcileClusterWithImage(ctx, clusterName, ns, "custom/riak:test")).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("custom/riak:test"))
		})

		It("uses built-in default when DefaultImage and spec.image are both empty", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1},
			})).To(Succeed())

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal(defaultRiakImage))

			By("keeping stdin/tty for backward compatibility with images that run 'riak console'")
			Expect(sts.Spec.Template.Spec.Containers[0].Stdin).To(BeTrue())
			Expect(sts.Spec.Template.Spec.Containers[0].TTY).To(BeTrue())
		})

		It("spec.image takes precedence over DefaultImage", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "explicit/riak:spec"},
			})).To(Succeed())

			Expect(reconcileClusterWithImage(ctx, clusterName, ns, "custom/riak:flag")).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			Expect(sts.Spec.Template.Spec.Containers[0].Image).To(Equal("explicit/riak:spec"))
		})
	})

	Context("TLS enabled", func() {
		const clusterName = "tls-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		It("adds TLS volume, volume mount and SSL env vars to the StatefulSet", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:  1,
					Image: "basho/riak-kv:latest",
					TLS: &riakv1.TLSConfig{
						Enabled:     true,
						CertManager: &riakv1.CertManagerConfig{IssuerName: "test-issuer", IssuerKind: "Issuer"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			// Call reconcileStatefulSet directly to avoid needing cert-manager CRDs in envtest.
			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileStatefulSet(ctx, cluster)).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())

			By("checking TLS Secret volume is present")
			var foundVolume bool
			for _, v := range sts.Spec.Template.Spec.Volumes {
				if v.Name == riakTLSVolumeName {
					foundVolume = true
					Expect(v.VolumeSource.Secret.SecretName).To(Equal(clusterTLSSecretName(clusterName)))
				}
			}
			Expect(foundVolume).To(BeTrue(), "expected riak-tls volume in StatefulSet")

			By("checking TLS volume mount is in the riak container")
			container := sts.Spec.Template.Spec.Containers[0]
			var foundMount bool
			for _, m := range container.VolumeMounts {
				if m.Name == riakTLSVolumeName {
					foundMount = true
					Expect(m.MountPath).To(Equal(riakTLSMountPath))
					Expect(m.ReadOnly).To(BeTrue())
				}
			}
			Expect(foundMount).To(BeTrue(), "expected riak-tls volume mount in riak container")

			By("checking SSL env vars are injected")
			envMap := make(map[string]string)
			for _, e := range container.Env {
				envMap[e.Name] = e.Value
			}
			Expect(envMap["RIAK_CONFIG_SSL__CERTFILE"]).To(Equal(riakTLSCertFile))
			Expect(envMap["RIAK_CONFIG_SSL__KEYFILE"]).To(Equal(riakTLSKeyFile))
			Expect(envMap["RIAK_CONFIG_SSL__CACERTFILE"]).To(Equal(riakTLSCACertFile))
			Expect(envMap["RIAK_CONFIG_LISTENER__HTTPS__INTERNAL"]).To(Equal("0.0.0.0:8443"))
			// Disables Riak's CRL check so cert-manager client certs (no CRL DP) can auth.
			Expect(envMap["RIAK_CONFIG_CHECK_CRL"]).To(Equal("off"))

			By("checking HTTPS container port 8443 is added")
			var foundHTTPSPort bool
			for _, p := range container.Ports {
				if p.Name == riakTLSPortName && p.ContainerPort == riakTLSPort {
					foundHTTPSPort = true
				}
			}
			Expect(foundHTTPSPort).To(BeTrue(), "expected https container port 8443")
		})

		It("sets ERL_AFLAGS and mounts the ssl_dist options only when distribution TLS is enabled", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size: 1, Image: "basho/riak-kv:latest",
					TLS: &riakv1.TLSConfig{
						Enabled:      true,
						CertManager:  &riakv1.CertManagerConfig{IssuerName: "i"},
						Distribution: &riakv1.DistributionTLS{Enabled: true},
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileDistTLSConfigMap(ctx, cluster)).To(Succeed())
			Expect(r.reconcileStatefulSet(ctx, cluster)).To(Succeed())

			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: distTLSConfigMapName(clusterName), Namespace: ns}, cm)).To(Succeed())
			Expect(cm.Data[distTLSConfKey]).To(ContainSubstring("verify_peer"))

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			envMap := map[string]string{}
			for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
				envMap[e.Name] = e.Value
			}
			Expect(envMap["ERL_AFLAGS"]).To(Equal(distTLSErlFlags))

			By("turning it off removes the ConfigMap and the flags")
			cluster.Spec.TLS.Distribution = nil
			Expect(r.reconcileDistTLSConfigMap(ctx, cluster)).To(Succeed())
			err := k8sClient.Get(ctx, types.NamespacedName{Name: distTLSConfigMapName(clusterName), Namespace: ns}, cm)
			Expect(errors.IsNotFound(err)).To(BeTrue())
			Expect(r.reconcileStatefulSet(ctx, cluster)).To(Succeed())
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			for _, e := range sts.Spec.Template.Spec.Containers[0].Env {
				Expect(e.Name).NotTo(Equal("ERL_AFLAGS"))
			}
		})

		It("does not add TLS volume or SSL env vars when TLS is nil", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest"},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileStatefulSet(ctx, cluster)).To(Succeed())

			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())

			for _, v := range sts.Spec.Template.Spec.Volumes {
				Expect(v.Name).NotTo(Equal(riakTLSVolumeName))
			}
			container := sts.Spec.Template.Spec.Containers[0]
			for _, e := range container.Env {
				Expect(e.Name).NotTo(HavePrefix("RIAK_CONFIG_SSL__"))
			}
			for _, p := range container.Ports {
				Expect(p.Name).NotTo(Equal(riakTLSPortName))
			}
		})
	})

	Context("Reconcile with TLS certificate error", func() {
		const clusterName = "tls-reconcile-err"

		AfterEach(func() { cleanupCluster(clusterName) })

		It("sets status to Failed and returns error when issuerName is missing", func() {
			// TLS is enabled but certManager.issuerName is empty, so
			// reconcileTLSCertificate returns an error that propagates through
			// Reconcile's TLS error path (status → Failed, error returned).
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:  1,
					Image: "basho/riak-kv:latest",
					TLS: &riakv1.TLSConfig{
						Enabled:     true,
						CertManager: &riakv1.CertManagerConfig{},
					},
				},
			})).To(Succeed())

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).To(HaveOccurred())

			cluster := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: ns}, cluster)).To(Succeed())
			Expect(cluster.Status.Phase).To(Equal(riakv1.PhaseFailed))
		})
	})

	Context("Reconcile with TLS enabled end to end", func() {
		const clusterName = "tls-reconcile-ok"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		clusterCert := func() *unstructured.Unstructured {
			cert := &unstructured.Unstructured{}
			cert.SetGroupVersionKind(schema.GroupVersionKind{
				Group:   certManagerGroup,
				Version: certManagerVersion,
				Kind:    certManagerKind,
			})
			cert.SetName(clusterCertName(clusterName))
			cert.SetNamespace(ns)
			return cert
		}

		AfterEach(func() {
			cleanupCluster(clusterName)
			_ = k8sClient.Delete(ctx, clusterCert())
		})

		It("creates the cert-manager Certificate along with the StatefulSet", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:  1,
					Image: "basho/riak-kv:latest",
					TLS: &riakv1.TLSConfig{
						Enabled:     true,
						CertManager: &riakv1.CertManagerConfig{IssuerName: "test-issuer", IssuerKind: "ClusterIssuer"},
					},
				},
			})).To(Succeed())

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			// Second reconcile: Certificate already exists — idempotent path.
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())

			By("verifying the Certificate spec")
			cert := clusterCert()
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterCertName(clusterName), Namespace: ns}, cert)).To(Succeed())
			secretName, _, err := unstructured.NestedString(cert.Object, "spec", "secretName")
			Expect(err).NotTo(HaveOccurred())
			Expect(secretName).To(Equal(clusterTLSSecretName(clusterName)))
			issuerKind, _, err := unstructured.NestedString(cert.Object, "spec", "issuerRef", "kind")
			Expect(err).NotTo(HaveOccurred())
			Expect(issuerKind).To(Equal("ClusterIssuer"))
			dnsNames, _, err := unstructured.NestedStringSlice(cert.Object, "spec", "dnsNames")
			Expect(err).NotTo(HaveOccurred())
			Expect(dnsNames).To(ContainElement("*." + clusterName + "-headless." + ns + ".svc.cluster.local"))

			By("verifying the StatefulSet was created too")
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
		})
	})

	Context("reconcileTLSCertificate early-return paths", func() {
		r := &RiakClusterReconciler{Client: nil, Scheme: nil} // no API calls for these paths

		It("returns nil when spec.tls is nil", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "no-tls", Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1},
			}
			Expect(r.reconcileTLSCertificate(ctx, cluster)).To(Succeed())
		})

		It("returns nil when spec.tls.enabled is false", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-disabled", Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					TLS: &riakv1.TLSConfig{Enabled: false},
				},
			}
			Expect(r.reconcileTLSCertificate(ctx, cluster)).To(Succeed())
		})

		It("returns error when tls.enabled but issuerName is empty", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-no-issuer", Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					TLS: &riakv1.TLSConfig{Enabled: true, CertManager: &riakv1.CertManagerConfig{}},
				},
			}
			err := r.reconcileTLSCertificate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("issuerName must be set"))
		})

		It("returns error when tls.enabled but CertManager is nil", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: "tls-no-cm", Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					TLS: &riakv1.TLSConfig{Enabled: true, CertManager: nil},
				},
			}
			err := r.reconcileTLSCertificate(ctx, cluster)
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("issuerName must be set"))
		})
	})

	Context("pod anti-affinity mode", func() {
		const clusterName = "affinity-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		affinityOf := func() *corev1.Affinity {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			return sts.Spec.Template.Spec.Affinity
		}
		create := func(mode string) {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest", PodAntiAffinity: mode},
			})).To(Succeed())
		}

		It("defaults to Required, one Riak pod per node", func() {
			create("")
			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			Expect(c.Spec.PodAntiAffinity).To(Equal(riakv1.PodAntiAffinityRequired), "the API server defaults it")

			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			pa := affinityOf().PodAntiAffinity
			Expect(pa.RequiredDuringSchedulingIgnoredDuringExecution).To(HaveLen(1))
			Expect(pa.PreferredDuringSchedulingIgnoredDuringExecution).To(BeEmpty())
		})

		It("Preferred lets the scheduler put several Riak pods on one node", func() {
			create(riakv1.PodAntiAffinityPreferred)
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			pa := affinityOf().PodAntiAffinity
			Expect(pa.RequiredDuringSchedulingIgnoredDuringExecution).To(BeEmpty(), "a required rule is what blocked scaling")
			Expect(pa.PreferredDuringSchedulingIgnoredDuringExecution).To(HaveLen(1))
			w := pa.PreferredDuringSchedulingIgnoredDuringExecution[0]
			Expect(w.Weight).To(Equal(int32(100)))
			Expect(w.PodAffinityTerm.TopologyKey).To(Equal("kubernetes.io/hostname"))
			Expect(w.PodAffinityTerm.LabelSelector.MatchLabels).To(Equal(map[string]string{"app": "riak", "cluster": clusterName}))
		})

		It("None adds no affinity at all", func() {
			create(riakv1.PodAntiAffinityNone)
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(affinityOf()).To(BeNil())
		})

		It("follows a change of the mode on an existing cluster", func() {
			create(riakv1.PodAntiAffinityRequired)
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(affinityOf().PodAntiAffinity.RequiredDuringSchedulingIgnoredDuringExecution).To(HaveLen(1))

			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			c.Spec.PodAntiAffinity = riakv1.PodAntiAffinityPreferred
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			pa := affinityOf().PodAntiAffinity
			Expect(pa.RequiredDuringSchedulingIgnoredDuringExecution).To(BeEmpty())
			Expect(pa.PreferredDuringSchedulingIgnoredDuringExecution).To(HaveLen(1))
		})

		It("rejects an unknown mode", func() {
			err := k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest", PodAntiAffinity: "Sometimes"},
			})
			Expect(err).To(HaveOccurred())
			Expect(err.Error()).To(ContainSubstring("podAntiAffinity"))
		})
	})

	Context("pod security context", func() {
		const clusterName = "podsc-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		podSC := func() *corev1.PodSecurityContext {
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			return sts.Spec.Template.Spec.SecurityContext
		}

		It("sets only platform-neutral hardening by default", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest"},
			})).To(Succeed())
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			// Hardened but platform-neutral: no UID, GID or fsGroup (OpenShift's SCC assigns them).
			sc := podSC()
			Expect(sc.SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeRuntimeDefault))
			Expect(sc.FSGroup).To(BeNil())
			Expect(sc.RunAsUser).To(BeNil())
			Expect(sc.RunAsGroup).To(BeNil())
			Expect(sc.RunAsNonRoot).To(BeNil())
		})

		It("hardens the Riak container without needing a fixed UID or a writable-root change", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest"},
			})).To(Succeed())
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			csc := sts.Spec.Template.Spec.Containers[0].SecurityContext
			Expect(csc.AllowPrivilegeEscalation).To(HaveValue(BeFalse()))
			Expect(csc.Capabilities.Drop).To(ConsistOf(corev1.Capability("ALL")))
			Expect(csc.Privileged).To(BeNil())
			Expect(csc.RunAsUser).To(BeNil())
			Expect(csc.ReadOnlyRootFilesystem).To(BeNil(), "the entrypoint writes outside the PVC")
		})

		It("makes the root filesystem read-only with scratch emptyDirs when asked", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec:       riakv1.RiakClusterSpec{Size: 1, Image: "basho/riak-kv:latest", ReadOnlyRootFilesystem: true},
			})).To(Succeed())
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			sts := &appsv1.StatefulSet{}
			Expect(k8sClient.Get(ctx, nn, sts)).To(Succeed())
			spec := sts.Spec.Template.Spec
			Expect(spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
			mounts := map[string]string{}
			for _, m := range spec.Containers[0].VolumeMounts {
				mounts[m.MountPath] = m.Name
			}
			Expect(mounts).To(HaveKeyWithValue("/etc/riak", "riak-etc"))
			Expect(mounts).To(HaveKeyWithValue("/var/log/riak", "riak-log"))
			Expect(mounts).To(HaveKeyWithValue("/var/run/riak", "riak-run"))
			Expect(mounts).To(HaveKeyWithValue("/tmp", "riak-tmp"))
			Expect(mounts).To(HaveKeyWithValue("/var/lib/riak", "data"))
			vols := map[string]bool{}
			for _, v := range spec.Volumes {
				vols[v.Name] = v.EmptyDir != nil
			}
			for _, n := range []string{"riak-etc", "riak-log", "riak-run", "riak-tmp"} {
				Expect(vols).To(HaveKeyWithValue(n, true))
			}
			Expect(spec.InitContainers).To(HaveLen(1))
			Expect(spec.InitContainers[0].Command[2]).To(ContainSubstring("cp -R /etc/riak/. /seed/"))
			Expect(spec.InitContainers[0].SecurityContext.ReadOnlyRootFilesystem).To(HaveValue(BeTrue()))
		})

		It("keeps a seccomp profile the user chose", func() {
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size: 1, Image: "basho/riak-kv:latest",
					PodSecurityContext: &corev1.PodSecurityContext{
						SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeUnconfined},
					},
				},
			})).To(Succeed())
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(podSC().SeccompProfile.Type).To(Equal(corev1.SeccompProfileTypeUnconfined))
		})

		It("propagates fsGroup and fsGroupChangePolicy, and follows later changes", func() {
			group := int64(1000)
			policy := corev1.FSGroupChangeOnRootMismatch
			Expect(k8sClient.Create(ctx, &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size: 1, Image: "basho/riak-kv:latest",
					PodSecurityContext: &corev1.PodSecurityContext{FSGroup: &group, FSGroupChangePolicy: &policy},
				},
			})).To(Succeed())
			_, err := reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			sc := podSC()
			Expect(sc.FSGroup).To(HaveValue(Equal(int64(1000))))
			Expect(sc.FSGroupChangePolicy).To(HaveValue(Equal(corev1.FSGroupChangeOnRootMismatch)))

			c := &riakv1.RiakCluster{}
			Expect(k8sClient.Get(ctx, nn, c)).To(Succeed())
			other := int64(2000)
			c.Spec.PodSecurityContext.FSGroup = &other
			Expect(k8sClient.Update(ctx, c)).To(Succeed())
			_, err = reconcileCluster(ctx, clusterName, ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(podSC().FSGroup).To(HaveValue(Equal(int64(2000))))
		})
	})

	Context("reconcileService labels", func() {
		const clusterName = "svc-label-cluster"

		AfterEach(func() { cleanupCluster(clusterName) })

		// The ServiceMonitor selects the client Service by app/cluster labels;
		// without them Prometheus finds no targets. The headless Service must
		// stay unlabelled or every pod would be scraped twice.
		It("labels only the client Service so the ServiceMonitor selects it", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:       1,
					Image:      "basho/riak-kv:latest",
					Monitoring: &riakv1.MonitoringConfig{Enabled: true},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileService(ctx, cluster)).To(Succeed())

			clientSvc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName, Namespace: ns}, clientSvc)).To(Succeed())
			Expect(clientSvc.Labels).To(HaveKeyWithValue("app", "riak"))
			Expect(clientSvc.Labels).To(HaveKeyWithValue("cluster", clusterName))

			headless := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-headless", Namespace: ns}, headless)).To(Succeed())
			Expect(headless.Labels).NotTo(HaveKey("app"))
		})
	})

	Context("reconcileService with TLS", func() {
		const clusterName = "svc-tls-cluster"
		nn := types.NamespacedName{Name: clusterName, Namespace: ns}

		AfterEach(func() { cleanupCluster(clusterName) })

		It("adds https port to both services when TLS is enabled", func() {
			cluster := &riakv1.RiakCluster{
				ObjectMeta: metav1.ObjectMeta{Name: clusterName, Namespace: ns},
				Spec: riakv1.RiakClusterSpec{
					Size:  1,
					Image: "basho/riak-kv:latest",
					TLS: &riakv1.TLSConfig{
						Enabled:     true,
						CertManager: &riakv1.CertManagerConfig{IssuerName: "test-issuer"},
					},
				},
			}
			Expect(k8sClient.Create(ctx, cluster)).To(Succeed())

			r := &RiakClusterReconciler{Client: k8sClient, Scheme: k8sClient.Scheme()}
			Expect(r.reconcileService(ctx, cluster)).To(Succeed())

			headless := &corev1.Service{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: clusterName + "-headless", Namespace: ns}, headless)).To(Succeed())
			var foundHTTPS bool
			for _, p := range headless.Spec.Ports {
				if p.Name == riakTLSPortName && p.Port == riakTLSPort {
					foundHTTPS = true
				}
			}
			Expect(foundHTTPS).To(BeTrue(), "expected https port on headless service")

			clientSvc := &corev1.Service{}
			Expect(k8sClient.Get(ctx, nn, clientSvc)).To(Succeed())
			foundHTTPS = false
			for _, p := range clientSvc.Spec.Ports {
				if p.Name == riakTLSPortName && p.Port == riakTLSPort {
					foundHTTPS = true
				}
			}
			Expect(foundHTTPS).To(BeTrue(), "expected https port on client service")
		})
	})

	Context("non-existent resource", func() {
		It("returns no error for a missing cluster", func() {
			_, err := reconcileCluster(ctx, "does-not-exist", ns)
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("manager registration", func() {
		It("SetupWithManager registers without error", func() {
			mgr, err := ctrl.NewManager(cfg, ctrl.Options{Scheme: k8sClient.Scheme()})
			Expect(err).NotTo(HaveOccurred())
			r := &RiakClusterReconciler{Client: mgr.GetClient(), Scheme: mgr.GetScheme()}
			Expect(r.SetupWithManager(mgr, 2)).To(Succeed())
		})
	})
})

// newMonitor returns an empty Prometheus Operator monitor of the given kind.
func newMonitor(kind string) *unstructured.Unstructured {
	m := &unstructured.Unstructured{}
	m.SetGroupVersionKind(schema.GroupVersionKind{Group: "monitoring.coreos.com", Version: "v1", Kind: kind})
	return m
}
