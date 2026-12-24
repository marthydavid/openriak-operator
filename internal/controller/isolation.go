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
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

// Isolation of the ports Riak nodes use among themselves.
//
// The Erlang distribution (epmd on 4369 plus a random port) gives whoever knows the cookie full
// control of a node, and the handoff listener (8099) processes frames from anyone before it knows
// who sent them (CVE-2026-77861, CVE-2026-123636). Nothing but the cluster's own nodes needs
// either, so a NetworkPolicy closes them to everyone else and each new cluster gets its own
// random cookie instead of the image's well-known default.

const (
	erlangCookieEnv = "RIAK_COOKIE" // read by the image's entrypoint
	erlangCookieKey = "cookie"
	// conditionNetworkPolicyReady is False when the operator's NetworkPolicy is missing or leaves the
	// client ports to somebody else's policy, absent otherwise.
	conditionNetworkPolicyReady = "NetworkPolicyReady"
	managedByLabel              = "app.kubernetes.io/managed-by"
	managedByValue              = "openriak-operator"
	// distributedCookieConf is the riak.conf key; a cluster that sets it keeps managing its own cookie.
	distributedCookieConf = "distributed_cookie"
)

func erlangCookieSecretName(cluster string) string { return cluster + "-erlang-cookie" }

// reconcileErlangCookie makes sure a new cluster has a Secret with a random Erlang cookie and
// returns the environment variable that hands it to the nodes, or nil when the cluster does not
// use one. A running cluster is never given a different cookie: nodes with different cookies
// cannot talk to each other, so a rolling restart would split the ring.
func (r *RiakClusterReconciler) reconcileErlangCookie(ctx context.Context, cluster *riakv1.RiakCluster) (*corev1.EnvVar, error) {
	if _, ok := cluster.Spec.RiakConfig[distributedCookieConf]; ok {
		return nil, nil
	}
	key := client.ObjectKey{Namespace: cluster.Namespace, Name: erlangCookieSecretName(cluster.Name)}
	env := &corev1.EnvVar{
		Name: erlangCookieEnv,
		ValueFrom: &corev1.EnvVarSource{SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: key.Name}, Key: erlangCookieKey,
		}},
	}
	rd := reader(r.APIReader, r.Client)

	sts := &appsv1.StatefulSet{}
	stsErr := rd.Get(ctx, client.ObjectKeyFromObject(cluster), sts)
	if client.IgnoreNotFound(stsErr) != nil {
		return nil, stsErr
	}
	exists := stsErr == nil
	if exists && !usesErlangCookieSecret(sts.Spec.Template.Spec) {
		return nil, nil // created before the operator managed cookies
	}

	missing := fmt.Errorf("the Secret %s with the Erlang cookie of this running cluster is missing; "+
		"restore it with the cookie the nodes use (distributed_cookie in /etc/riak/riak.conf of a running pod)", key.Name)
	secret := &corev1.Secret{}
	switch err := rd.Get(ctx, key, secret); {
	case err == nil:
		// Left by a deleted cluster of the same name: take it over, as SetControllerReference does with
		// that cluster's StatefulSet, before the garbage collector removes it.
		if owner := metav1.GetControllerOf(secret); owner != nil && owner.Kind == "RiakCluster" && owner.UID != cluster.UID {
			if err := controllerutil.SetControllerReference(cluster, secret, r.Scheme); err != nil {
				return nil, err
			}
			if err := r.Update(ctx, secret); err != nil {
				return nil, err
			}
		}
		if len(secret.Data[erlangCookieKey]) == 0 {
			return nil, fmt.Errorf("the Secret %s has no key %q with the Erlang cookie", key.Name, erlangCookieKey)
		}
		return env, nil
	case !apierrors.IsNotFound(err):
		return nil, err
	case exists:
		return nil, missing
	}

	// The nodes may be running although the StatefulSet is gone (kubectl delete --cascade=orphan).
	pods := &corev1.PodList{}
	if err := rd.List(ctx, pods, client.InNamespace(cluster.Namespace), client.MatchingLabels(riakPodLabels(cluster))); err != nil {
		return nil, err
	}
	for i := range pods.Items {
		pod := &pods.Items[i]
		if metav1.GetControllerOf(pod) != nil || !pod.DeletionTimestamp.IsZero() {
			continue
		}
		if usesErlangCookieSecret(pod.Spec) {
			return nil, missing
		}
		return nil, nil
	}

	random := make([]byte, 32)
	if _, err := rand.Read(random); err != nil {
		return nil, fmt.Errorf("generate the Erlang cookie: %w", err)
	}
	secret = &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace},
		Data:       map[string][]byte{erlangCookieKey: []byte(hex.EncodeToString(random))},
	}
	if err := controllerutil.SetControllerReference(cluster, secret, r.Scheme); err != nil {
		return nil, err
	}
	return env, r.Create(ctx, secret)
}

// riakPodLabels are the labels that identify the Riak pods of a cluster.
func riakPodLabels(cluster *riakv1.RiakCluster) map[string]string {
	return map[string]string{"app": "riak", "cluster": cluster.Name}
}

// usesErlangCookieSecret reports whether the Riak container reads its cookie from a Secret.
func usesErlangCookieSecret(pod corev1.PodSpec) bool {
	for _, c := range pod.Containers {
		for _, e := range c.Env {
			if e.Name == erlangCookieEnv && e.ValueFrom != nil && e.ValueFrom.SecretKeyRef != nil {
				return true
			}
		}
	}
	return false
}

// reconcileNetworkPolicy keeps the NetworkPolicy that lets only the cluster's own pods reach the
// node-to-node ports, and spec.networkPolicy.clientsFrom and metricsFrom (everyone when empty) the
// client ports and the metrics exporter.
// It is removed when spec.networkPolicy.enabled is false.
//
// Policies add up, so opening the client ports to everyone would undo another policy that restricts
// the pods. Unless spec.networkPolicy asks for it, the operator's then covers only the nodes
// themselves. A policy of the same name that somebody else made is never touched.
func (r *RiakClusterReconciler) reconcileNetworkPolicy(ctx context.Context, cluster *riakv1.RiakCluster) error {
	cfg := cluster.Spec.NetworkPolicy
	disabled := cfg != nil && cfg.Enabled != nil && !*cfg.Enabled
	key := client.ObjectKeyFromObject(cluster)

	np := &networkingv1.NetworkPolicy{}
	err := r.Get(ctx, key, np)
	if apierrors.IsNotFound(err) && !disabled {
		err = reader(r.APIReader, r.Client).Get(ctx, key, np) // the cache may lag behind
	}
	if client.IgnoreNotFound(err) != nil {
		return err
	}
	exists := err == nil
	foreign := exists && !ownsNetworkPolicy(cluster, np)

	if disabled {
		if exists && !foreign {
			if err := r.Delete(ctx, np); client.IgnoreNotFound(err) != nil {
				return err
			}
		}
		meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionNetworkPolicyReady)
		return nil
	}
	if foreign {
		reportNetworkPolicy(ctx, cluster, "NameTaken", fmt.Sprintf("the NetworkPolicy %s was not created by the operator, "+
			"which leaves it alone and has none of its own; give yours another name, or set spec.networkPolicy.enabled to false", np.Name))
		return nil
	}

	other := ""
	if cfg == nil {
		if other, err = r.otherNetworkPolicy(ctx, cluster); err != nil {
			return err
		}
	}
	spec := riakNetworkPolicySpec(cluster)
	if other != "" {
		spec.Ingress = spec.Ingress[:1] // the nodes among themselves
	}
	write := func() error {
		np := &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
		_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
			if np.Labels == nil {
				np.Labels = map[string]string{}
			}
			np.Labels[managedByLabel] = managedByValue
			np.Spec = spec
			return controllerutil.SetControllerReference(cluster, np, r.Scheme)
		})
		return err
	}
	if err := write(); err != nil {
		if apierrors.IsInvalid(err) && !exists {
			// A mistake in clientsFrom or metricsFrom must not leave every port open.
			spec.Ingress = spec.Ingress[:1]
			return errors.Join(err, write())
		}
		return err
	}
	if other != "" {
		reportNetworkPolicy(ctx, cluster, "OtherPolicyFound", fmt.Sprintf("the NetworkPolicy %s restricts the Riak pods, so the "+
			"operator does not open the client and metrics ports; set spec.networkPolicy.clientsFrom and metricsFrom to open "+
			"them to the peers you name, or spec.networkPolicy.enabled to true for everyone", other))
		return nil
	}
	meta.RemoveStatusCondition(&cluster.Status.Conditions, conditionNetworkPolicyReady)
	return nil
}

func reportNetworkPolicy(ctx context.Context, cluster *riakv1.RiakCluster, reason, message string) {
	if setCondition(&cluster.Status.Conditions, conditionNetworkPolicyReady, false, cluster.Generation, reason, message) {
		log.FromContext(ctx).Info("NetworkPolicy", "cluster", cluster.Name, "reason", reason, "message", message)
	}
}

// ownsNetworkPolicy reports whether the operator made the policy for this cluster. One restored from
// a backup may have lost its owner; the label tells.
func ownsNetworkPolicy(cluster *riakv1.RiakCluster, np *networkingv1.NetworkPolicy) bool {
	return metav1.IsControlledBy(np, cluster) ||
		(metav1.GetControllerOf(np) == nil && np.Labels[managedByLabel] == managedByValue)
}

// otherNetworkPolicy returns the name of a NetworkPolicy other than the operator's that restricts who
// can connect to any of the Riak pods (the first by name), or "" when there is none.
func (r *RiakClusterReconciler) otherNetworkPolicy(ctx context.Context, cluster *riakv1.RiakCluster) (string, error) {
	policies := &networkingv1.NetworkPolicyList{}
	if err := r.List(ctx, policies, client.InNamespace(cluster.Namespace)); err != nil {
		return "", err
	}
	pods := make([]labels.Set, 0, cluster.Spec.Size)
	for i := range cluster.Spec.Size {
		pod := labels.Set(riakPodLabels(cluster))
		pod[appsv1.StatefulSetPodNameLabel] = fmt.Sprintf("%s-%d", cluster.Name, i)
		pod[appsv1.PodIndexLabel] = fmt.Sprint(i)
		pods = append(pods, pod)
	}
	first := ""
	for _, np := range policies.Items {
		if np.Name == cluster.Name || (first != "" && np.Name > first) ||
			!slices.Contains(np.Spec.PolicyTypes, networkingv1.PolicyTypeIngress) {
			continue
		}
		selector, err := metav1.LabelSelectorAsSelector(&np.Spec.PodSelector)
		if err != nil {
			return "", err
		}
		if slices.ContainsFunc(pods, func(pod labels.Set) bool { return selector.Matches(pod) }) {
			first = np.Name
		}
	}
	return first, nil
}

func riakNetworkPolicySpec(cluster *riakv1.RiakCluster) networkingv1.NetworkPolicySpec {
	nodes := metav1.LabelSelector{MatchLabels: riakPodLabels(cluster)}
	ports := func(numbers ...int32) []networkingv1.NetworkPolicyPort {
		out := make([]networkingv1.NetworkPolicyPort, 0, len(numbers))
		for _, n := range numbers {
			out = append(out, networkingv1.NetworkPolicyPort{Protocol: ptr(corev1.ProtocolTCP), Port: ptr(intstr.FromInt32(n))})
		}
		return out
	}

	clientPorts := []int32{8087, 8098}
	if cluster.Spec.TLS != nil && cluster.Spec.TLS.Enabled {
		clientPorts = append(clientPorts, riakTLSPort)
	}
	clients := networkingv1.NetworkPolicyIngressRule{Ports: ports(clientPorts...)}
	if cluster.Spec.NetworkPolicy != nil {
		clients.From = cluster.Spec.NetworkPolicy.ClientsFrom
	}

	spec := networkingv1.NetworkPolicySpec{
		PodSelector: nodes,
		PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeIngress},
		Ingress: []networkingv1.NetworkPolicyIngressRule{
			{From: []networkingv1.NetworkPolicyPeer{{PodSelector: &nodes}}},
			clients,
		},
	}
	if monitoringEnabled(cluster) {
		metrics := networkingv1.NetworkPolicyIngressRule{Ports: ports(riakMetricsPort)}
		if cluster.Spec.NetworkPolicy != nil {
			metrics.From = cluster.Spec.NetworkPolicy.MetricsFrom
		}
		spec.Ingress = append(spec.Ingress, metrics)
	}
	return spec
}
