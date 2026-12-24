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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

const (
	certManagerGroup   = "cert-manager.io"
	certManagerVersion = "v1"
	certManagerKind    = "Certificate"

	usageDigitalSignature = "digital signature"
	usageKeyEncipherment  = "key encipherment"

	riakTLSPortName   = "https"
	riakTLSPort       = int32(8443)
	riakTLSVolumeName = "riak-tls"
	riakTLSMountPath  = "/etc/riak/certs"
	riakTLSCertFile   = "/etc/riak/certs/tls.crt"
	riakTLSKeyFile    = "/etc/riak/certs/tls.key"
	riakTLSCACertFile = "/etc/riak/certs/ca.crt"

	// Erlang distribution over TLS (spec.tls.distribution). The CA file holds the
	// cluster CA only, never the additional client CAs of the trust bundle.
	caCertSecretKey   = "ca.crt"
	distTLSConfKey    = "ssl_dist.conf"
	distTLSCAFileName = "dist-ca.crt"
	distTLSConfFile   = riakTLSMountPath + "/" + distTLSConfKey
	distTLSCAFile     = riakTLSMountPath + "/" + distTLSCAFileName
)

// certificateGVK identifies the cert-manager Certificate resource the operator
// manages as an unstructured object.
var certificateGVK = schema.GroupVersionKind{
	Group:   certManagerGroup,
	Version: certManagerVersion,
	Kind:    certManagerKind,
}

// clusterTLSSecretName returns the name of the Secret cert-manager creates for cluster TLS.
func clusterTLSSecretName(clusterName string) string {
	return clusterName + "-tls"
}

// userClientTLSSecretName returns the default Secret name for a user's client certificate.
func userClientTLSSecretName(riakUserName string) string {
	return riakUserName + "-client-tls"
}

// clusterCertName returns the name of the cert-manager Certificate for a cluster.
func clusterCertName(clusterName string) string {
	return clusterName + "-tls"
}

// userCertName returns the name of the cert-manager Certificate for a user.
func userCertName(riakUserName string) string {
	return riakUserName + "-client-tls"
}

// clusterDNSNames lists the DNS SANs of the cluster certificate: the wildcard over
// every pod FQDN plus the service names, and, with Erlang distribution TLS, one
// explicit entry per pod. The distribution client checks the peer's certificate
// against the node's host name (the FQDN in its Erlang node name) and OTP 24's
// default matching does not honour wildcard SANs, so each pod's FQDN must appear
// literally. The pods are listed for spec.size; the Certificate is updated before
// the StatefulSet scales, so a new pod normally starts with a certificate that
// already names it.
func clusterDNSNames(cluster *riakv1.RiakCluster) []string {
	headless := fmt.Sprintf("%s-headless.%s.svc.cluster.local", cluster.Name, cluster.Namespace)
	names := []string{
		// Wildcard covering every pod FQDN via the headless service
		"*." + headless,
		headless,
		// Client-facing service
		fmt.Sprintf("%s.%s.svc.cluster.local", cluster.Name, cluster.Namespace),
		// Short names for in-cluster resolution
		cluster.Name + "-headless",
		cluster.Name,
	}
	if distTLSEnabled(cluster) {
		for i := int32(0); i < cluster.Spec.Size; i++ {
			names = append(names, fmt.Sprintf("%s-%d.%s", cluster.Name, i, headless))
		}
	}
	return names
}

// buildClusterCertificate constructs a cert-manager Certificate unstructured object for
// inter-node and client-facing TLS. The certificate covers wildcard SANs for all pods in
// the StatefulSet's headless service.
func buildClusterCertificate(cluster *riakv1.RiakCluster) *unstructured.Unstructured {
	cm := cluster.Spec.TLS.CertManager
	issuerKind := cm.IssuerKind
	if issuerKind == "" {
		issuerKind = "Issuer"
	}

	names := clusterDNSNames(cluster)
	dnsNames := make([]interface{}, 0, len(names))
	for _, n := range names {
		dnsNames = append(dnsNames, n)
	}

	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": certManagerGroup + "/" + certManagerVersion,
			"kind":       certManagerKind,
			"metadata": map[string]interface{}{
				"name":      clusterCertName(cluster.Name),
				"namespace": cluster.Namespace,
			},
			"spec": map[string]interface{}{
				"secretName": clusterTLSSecretName(cluster.Name),
				"issuerRef": map[string]interface{}{
					"name": cm.IssuerName,
					"kind": issuerKind,
				},
				"dnsNames": dnsNames,
				"usages": []interface{}{
					"server auth",
					"client auth",
					usageDigitalSignature,
					usageKeyEncipherment,
				},
			},
		},
	}
}

// buildUserCertificate constructs a cert-manager Certificate unstructured object for a
// RiakUser's client certificate. The CommonName is set to the Riak username so that Riak's
// certificate security source can match it.
func buildUserCertificate(riakUserName, namespace, riakUsername string, certRef *riakv1.UserCertificateRef) *unstructured.Unstructured {
	// Only called for cert-manager issued certificates (issuerRef set).
	issuerKind := certRef.IssuerRef.Kind
	if issuerKind == "" {
		issuerKind = "Issuer"
	}

	secretName := certRef.SecretName
	if secretName == "" {
		secretName = userClientTLSSecretName(riakUserName)
	}

	return &unstructured.Unstructured{
		Object: map[string]interface{}{
			"apiVersion": certManagerGroup + "/" + certManagerVersion,
			"kind":       certManagerKind,
			"metadata": map[string]interface{}{
				"name":      userCertName(riakUserName),
				"namespace": namespace,
			},
			"spec": map[string]interface{}{
				"secretName": secretName,
				// CN must match the Riak username for certificate-based auth
				"commonName": riakUsername,
				"issuerRef": map[string]interface{}{
					"name": certRef.IssuerRef.Name,
					"kind": issuerKind,
				},
				"usages": []interface{}{
					"client auth",
					usageDigitalSignature,
					usageKeyEncipherment,
				},
			},
		},
	}
}

// distTLSEnabled reports whether the Erlang distribution runs over mutual TLS.
func distTLSEnabled(cluster *riakv1.RiakCluster) bool {
	t := cluster.Spec.TLS
	return t != nil && t.Enabled && t.Distribution != nil && t.Distribution.Enabled
}

// distTLSConfigMapName returns the name of the ConfigMap holding the ssl_dist options.
func distTLSConfigMapName(clusterName string) string {
	return clusterName + "-dist-tls"
}

// distTLSErlFlags are the Erlang VM flags for the distribution over TLS. They go
// through ERL_AFLAGS, which every `erl` started in the pod honours, so the node and
// the riak-admin the operator runs with kubectl exec (it joins the distribution as a
// hidden node) use the same protocol without touching vm.args.
//
// `-riak_core enable_dist_mon false` is required: riak_core_dist_mon calls
// inet:setopts/2 on every distribution connection to enlarge the socket buffers.
// With inet_tls the connection is a process, not a port, so that call raises
// function_clause, the supervisor gives up and the node stops. The monitor only
// tunes buffers of the TCP distribution socket, which does not exist under TLS.
const distTLSErlFlags = "-proto_dist inet_tls -ssl_dist_optfile " + distTLSConfFile +
	" -riak_core enable_dist_mon false"

// distTLSConf renders the ssl_dist_optfile: both directions present the node
// certificate and require a valid peer certificate chaining to the cluster CA.
func distTLSConf() string {
	opts := fmt.Sprintf(`{cacertfile, %q},
   {certfile, %q},
   {keyfile, %q},
   {verify, verify_peer},
   {secure_renegotiate, true}`, distTLSCAFile, riakTLSCertFile, riakTLSKeyFile)
	return fmt.Sprintf(`%% Managed by the openriak operator: Erlang distribution over mutual TLS.
[{server, [
   %s,
   {fail_if_no_peer_cert, true}]},
 {client, [
   %s]}].
`, opts, opts)
}

// reconcileDistTLSConfigMap creates or updates the ssl_dist options ConfigMap when
// spec.tls.distribution is enabled, and removes it once it is turned off.
func (r *RiakClusterReconciler) reconcileDistTLSConfigMap(ctx context.Context, cluster *riakv1.RiakCluster) error {
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: distTLSConfigMapName(cluster.Name), Namespace: cluster.Namespace}}
	if !distTLSEnabled(cluster) {
		return client.IgnoreNotFound(r.Delete(ctx, cm))
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Data = map[string]string{distTLSConfKey: distTLSConf()}
		return controllerutil.SetControllerReference(cluster, cm, r.Scheme)
	})
	return err
}

// tlsVolume returns the volume mounted at riakTLSMountPath. Normally it is the
// cert-manager Secret as is. With spec.tls.additionalClientCAs or
// spec.tls.distribution it is a projected volume taking tls.crt and tls.key from
// that Secret and ca.crt from the operator-owned trust bundle (cluster CA +
// additional CAs) when there is one, so Riak's ssl.cacertfile trusts both while
// the file names stay the same. For the distribution it also carries dist-ca.crt
// (the cluster CA alone, so an external client CA cannot join the cluster as a
// node) and the ssl_dist options file.
func tlsVolume(cluster *riakv1.RiakCluster) corev1.Volume {
	dist := distTLSEnabled(cluster)
	if !hasAdditionalClientCAs(cluster) && !dist {
		return corev1.Volume{
			Name: riakTLSVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{SecretName: clusterTLSSecretName(cluster.Name)},
			},
		}
	}
	secretItems := []corev1.KeyToPath{
		{Key: "tls.crt", Path: "tls.crt"},
		{Key: "tls.key", Path: "tls.key"},
	}
	var sources []corev1.VolumeProjection
	if hasAdditionalClientCAs(cluster) {
		sources = append(sources, corev1.VolumeProjection{Secret: &corev1.SecretProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: clusterTrustSecretName(cluster.Name)},
			Items:                []corev1.KeyToPath{{Key: trustBundleKey, Path: caCertSecretKey}},
		}})
	} else {
		secretItems = append(secretItems, corev1.KeyToPath{Key: caCertSecretKey, Path: caCertSecretKey})
	}
	if dist {
		secretItems = append(secretItems, corev1.KeyToPath{Key: caCertSecretKey, Path: distTLSCAFileName})
		sources = append(sources, corev1.VolumeProjection{ConfigMap: &corev1.ConfigMapProjection{
			LocalObjectReference: corev1.LocalObjectReference{Name: distTLSConfigMapName(cluster.Name)},
			Items:                []corev1.KeyToPath{{Key: distTLSConfKey, Path: distTLSConfKey}},
		}})
	}
	sources = append([]corev1.VolumeProjection{{Secret: &corev1.SecretProjection{
		LocalObjectReference: corev1.LocalObjectReference{Name: clusterTLSSecretName(cluster.Name)},
		Items:                secretItems,
	}}}, sources...)
	return corev1.Volume{
		Name:         riakTLSVolumeName,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{Sources: sources}},
	}
}
