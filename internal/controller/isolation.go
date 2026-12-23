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
	"fmt"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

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
	if exists && !usesErlangCookieSecret(sts) {
		return nil, nil // created before the operator managed cookies
	}

	secret := &corev1.Secret{}
	switch err := rd.Get(ctx, key, secret); {
	case err == nil:
		if len(secret.Data[erlangCookieKey]) == 0 {
			return nil, fmt.Errorf("the Secret %s has no key %q with the Erlang cookie", key.Name, erlangCookieKey)
		}
		return env, nil
	case !apierrors.IsNotFound(err):
		return nil, err
	case exists:
		return nil, fmt.Errorf("the Secret %s with the Erlang cookie of this running cluster is missing; "+
			"restore it with the cookie the nodes use (distributed_cookie in /etc/riak/riak.conf of a running pod)", key.Name)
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

// usesErlangCookieSecret reports whether the StatefulSet's Riak container reads its cookie from a Secret.
func usesErlangCookieSecret(sts *appsv1.StatefulSet) bool {
	for _, c := range sts.Spec.Template.Spec.Containers {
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
func (r *RiakClusterReconciler) reconcileNetworkPolicy(ctx context.Context, cluster *riakv1.RiakCluster) error {
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: cluster.Name, Namespace: cluster.Namespace},
	}
	cfg := cluster.Spec.NetworkPolicy
	if cfg != nil && cfg.Enabled != nil && !*cfg.Enabled {
		return client.IgnoreNotFound(r.Delete(ctx, np))
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, np, func() error {
		np.Spec = riakNetworkPolicySpec(cluster)
		return controllerutil.SetControllerReference(cluster, np, r.Scheme)
	})
	return err
}

func riakNetworkPolicySpec(cluster *riakv1.RiakCluster) networkingv1.NetworkPolicySpec {
	nodes := metav1.LabelSelector{MatchLabels: map[string]string{"app": "riak", "cluster": cluster.Name}}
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
