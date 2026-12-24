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

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

// TLS for the metrics endpoint (spec.monitoring.tls): the hop from Prometheus to the exporter is the
// only one that leaves the pod. The exporter gets a certificate of its own rather than the cluster's,
// whose key also opens the Erlang distribution.

const (
	exporterTLSVolumeName = "metrics-exporter-tls"
	exporterTLSMountPath  = "/tls"
	exporterWebConfigKey  = "web.yml"

	// exporterWebConfig is read again on every connection, so a renewed certificate needs no restart.
	exporterWebConfig = `tls_server_config:
  cert_file: ` + exporterTLSMountPath + "/" + corev1.TLSCertKey + `
  key_file: ` + exporterTLSMountPath + "/" + corev1.TLSPrivateKeyKey + `
`
)

// exporterTLSWanted: a cluster with TLS serves its metrics over HTTPS too, unless told not to.
func exporterTLSWanted(cluster *riakv1.RiakCluster) bool {
	t := cluster.Spec.TLS
	if !monitoringEnabled(cluster) || t == nil || !t.Enabled || t.CertManager == nil {
		return false
	}
	m := cluster.Spec.Monitoring.TLS
	return m == nil || m.Enabled == nil || *m.Enabled
}

// exporterTLSName names the exporter's Certificate, its Secret and the ConfigMap with its web
// configuration. Not <cluster>-metrics-tls: that is the certificate of a cluster called <cluster>-metrics.
func exporterTLSName(clusterName string) string { return clusterName + "-tls-metrics" }

// exporterServerName is the name Prometheus, which connects to pod IPs, checks the certificate for.
func exporterServerName(cluster *riakv1.RiakCluster) string {
	return fmt.Sprintf("%s.%s.svc", cluster.Name, cluster.Namespace)
}

func buildExporterCertificate(cluster *riakv1.RiakCluster) *unstructured.Unstructured {
	cert := buildClusterCertificate(cluster)
	name := exporterTLSName(cluster.Name)
	cert.SetName(name)
	spec := cert.Object["spec"].(map[string]interface{})
	spec["secretName"] = name
	spec["dnsNames"] = []interface{}{
		exporterServerName(cluster),
		exporterServerName(cluster) + ".cluster.local",
		fmt.Sprintf("*.%s-headless.%s.svc.cluster.local", cluster.Name, cluster.Namespace),
	}
	spec["usages"] = []interface{}{"server auth", usageDigitalSignature, usageKeyEncipherment}
	return cert
}

// reconcileExporterTLS provides the certificate and the web configuration of the exporter.
func (r *RiakClusterReconciler) reconcileExporterTLS(ctx context.Context, cluster *riakv1.RiakCluster) error {
	if !exporterTLSWanted(cluster) {
		return nil
	}
	if err := r.applyCertificate(ctx, cluster, buildExporterCertificate(cluster), "dnsNames", "issuerRef"); err != nil {
		return err
	}
	cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Name: exporterTLSName(cluster.Name), Namespace: cluster.Namespace}}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, cm, func() error {
		cm.Data = map[string]string{exporterWebConfigKey: exporterWebConfig}
		return controllerutil.SetControllerReference(cluster, cm, r.Scheme)
	})
	return err
}

// exporterMode is how the pod template has the exporter.
type exporterMode int

const (
	exporterOff exporterMode = iota
	exporterHTTP
	exporterHTTPS
)

// exporterMode decides how the pod template has the exporter, and why it is not on HTTPS yet although
// it should be.
//
// A pod that mounts a missing Secret does not start, so a running cluster changes only once its
// certificate is there: an exporter on HTTP stays so, and a new one is not added before, which would
// restart the nodes twice. Nor does it change during a rollout, because the remaining nodes would
// then restart without waiting for transfers (see stsPartition). Pods that get TLS for the first
// time wait for the cluster's own certificate from the same issuer anyway.
func (r *RiakClusterReconciler) exporterMode(ctx context.Context, cluster *riakv1.RiakCluster) (exporterMode, string, error) {
	if !monitoringEnabled(cluster) {
		return exporterOff, "", nil
	}
	if !exporterTLSWanted(cluster) {
		return exporterHTTP, "", nil
	}
	sts := &appsv1.StatefulSet{}
	if err := r.Get(ctx, client.ObjectKeyFromObject(cluster), sts); apierrors.IsNotFound(err) {
		return exporterHTTPS, "", nil
	} else if err != nil {
		return exporterOff, "", err
	}
	pod := sts.Spec.Template.Spec
	mounts := func(volume string) bool {
		return slices.ContainsFunc(pod.Volumes, func(v corev1.Volume) bool { return v.Name == volume })
	}
	if mounts(exporterTLSVolumeName) || !mounts(riakTLSVolumeName) {
		return exporterHTTPS, "", nil
	}
	current, waiting := exporterOff, "waiting for "
	if slices.ContainsFunc(pod.Containers, func(c corev1.Container) bool { return c.Name == exporterContainerName }) {
		current, waiting = exporterHTTP, "still serving HTTP: waiting for "
	}
	issued, err := r.exporterCertificateIssued(ctx, cluster)
	switch {
	case err != nil:
		return current, "", err
	case !issued:
		return current, waiting + "the Secret " + exporterTLSName(cluster.Name) + " with tls.crt, tls.key and ca.crt", nil
	case rolloutInProgress(sts) || sts.Status.ObservedGeneration < sts.Generation:
		return current, waiting + "the running rollout to finish", nil
	}
	return exporterHTTPS, "", nil
}

func (r *RiakClusterReconciler) exporterCertificateIssued(ctx context.Context, cluster *riakv1.RiakCluster) (bool, error) {
	secret := &corev1.Secret{}
	key := client.ObjectKey{Name: exporterTLSName(cluster.Name), Namespace: cluster.Namespace}
	if err := reader(r.APIReader, r.Client).Get(ctx, key, secret); err != nil {
		return false, client.IgnoreNotFound(err)
	}
	for _, k := range []string{corev1.TLSCertKey, corev1.TLSPrivateKeyKey, caCertSecretKey} {
		if len(secret.Data[k]) == 0 {
			return false, nil
		}
	}
	return true, nil
}

// addExporterTLS makes the exporter serve HTTPS only.
func addExporterTLS(c *corev1.Container) {
	c.Args = append(c.Args, "--web.config.file="+exporterTLSMountPath+"/"+exporterWebConfigKey)
	c.VolumeMounts = append(c.VolumeMounts,
		corev1.VolumeMount{Name: exporterTLSVolumeName, MountPath: exporterTLSMountPath, ReadOnly: true})
	// Not a TCP probe: the exporter would log a failed handshake for each.
	c.ReadinessProbe.ProbeHandler = corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{
		Path: "/", Port: intstr.FromInt32(riakMetricsPort), Scheme: corev1.URISchemeHTTPS,
	}}
}

func exporterTLSVolume(cluster *riakv1.RiakCluster) corev1.Volume {
	name := corev1.LocalObjectReference{Name: exporterTLSName(cluster.Name)}
	return corev1.Volume{
		Name: exporterTLSVolumeName,
		VolumeSource: corev1.VolumeSource{Projected: &corev1.ProjectedVolumeSource{
			Sources: []corev1.VolumeProjection{
				{Secret: &corev1.SecretProjection{LocalObjectReference: name, Items: []corev1.KeyToPath{
					{Key: corev1.TLSCertKey, Path: corev1.TLSCertKey},
					{Key: corev1.TLSPrivateKeyKey, Path: corev1.TLSPrivateKeyKey},
				}}},
				{ConfigMap: &corev1.ConfigMapProjection{LocalObjectReference: name}},
			},
		}},
	}
}
