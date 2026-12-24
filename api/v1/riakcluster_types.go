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

package v1

import (
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// RiakClusterSpec defines the desired state of RiakCluster.
// +kubebuilder:validation:XValidation:rule="!has(self.monitoring) || !has(self.monitoring.tls) || !has(self.monitoring.tls.enabled) || !self.monitoring.tls.enabled || (has(self.tls) && has(self.tls.enabled) && self.tls.enabled)",message="spec.monitoring.tls.enabled requires spec.tls.enabled"
type RiakClusterSpec struct {
	// Size is the number of nodes in the cluster.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=999
	Size int32 `json:"size"`

	// Image is the Riak Docker image to use (e.g., ghcr.io/marthydavid/riak:3.2.6).
	// When omitted, the operator's --riak-image flag value is used as the default.
	// +kubebuilder:validation:MinLength=1
	Image string `json:"image,omitempty"`

	// ImagePullPolicy defines how the image should be pulled.
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Resources specifies compute resources for each Riak node.
	Resources *corev1.ResourceRequirements `json:"resources,omitempty"`

	// StorageClassName for persistent volumes. The cluster's default StorageClass is used when
	// it is empty. It cannot be changed on an existing cluster.
	StorageClassName string `json:"storageClassName,omitempty"`

	// StorageSize is the size of storage for each Riak node (e.g., 10Gi). Raising it expands the
	// volumes of a running cluster if their StorageClass has allowVolumeExpansion; volumes cannot
	// shrink. The StorageResized condition reports progress and problems.
	StorageSize *resource.Quantity `json:"storageSize,omitempty"`

	// EphemeralStorage, when true, backs each Riak node's data directory with an
	// emptyDir volume instead of a PersistentVolumeClaim. Data does NOT survive
	// pod restarts. Intended for testing/CI on clusters without a dynamic storage
	// provisioner; not for production. When set, StorageClassName and StorageSize
	// are ignored for data-volume provisioning.
	// +optional
	EphemeralStorage bool `json:"ephemeralStorage,omitempty"`

	// RiakConfig sets arbitrary riak.conf keys on all nodes. Any key from the
	// Riak configuration reference works, e.g.:
	//   storage_backend: memory
	//   memory_backend.ttl: 60s
	//   memory_backend.max_memory_per_vnode: 128MB
	//   multi_backend.mem_ttl.storage_backend: memory
	// Changing values rolls the StatefulSet so nodes restart with the new
	// configuration. WARNING: changing storage_backend (or a bucket's backend
	// binding) on a cluster with data does NOT migrate that data — objects
	// written to the previous backend become unreachable. Plan a backup or
	// migration before switching backends on a live cluster.
	// Bind buckets to a multi_backend entry via
	// RiakBucket.spec.properties ("backend": "<name>").
	RiakConfig map[string]string `json:"riakConfig,omitempty"`

	// TLS configuration for inter-node communication.
	TLS *TLSConfig `json:"tls,omitempty"`

	// Monitoring configures Prometheus metrics for the Riak nodes.
	Monitoring *MonitoringConfig `json:"monitoring,omitempty"`

	// ServicePort is the port for the Riak protocol service.
	// +kubebuilder:validation:Minimum=1024
	// +kubebuilder:validation:Maximum=65535
	ServicePort int32 `json:"servicePort,omitempty"`

	// NodeSelector for node affinity.
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// PodAntiAffinity controls how the Riak pods of this cluster are spread over Kubernetes nodes.
	// Required (the default) allows at most one Riak pod per node, so the cluster can never have
	// more pods than there are schedulable nodes. Preferred still spreads the pods when it can
	// but lets the scheduler put several on one node, which is what lets a cluster grow past the
	// node count (test and small clusters). None adds no rule. With Preferred or None the loss of
	// one Kubernetes node can take out several Riak nodes at once, and with them more than one
	// replica of some data: do not use it where that matters.
	// +kubebuilder:validation:Enum=Required;Preferred;None
	// +kubebuilder:default=Required
	// +optional
	PodAntiAffinity string `json:"podAntiAffinity,omitempty"`

	// PodSecurityContext is applied to the generated Riak pods. Leave it unset to keep the
	// image's own user and the volume's ownership as they are. A freshly provisioned PVC replaces
	// the image's /var/lib/riak, so a non-root image needs an fsGroup it can write through (the
	// group must match the image and the storage driver; there is no universal value).
	// +optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// ReadOnlyRootFilesystem makes the root filesystem of the Riak container read-only. The
	// paths Riak writes outside the data volume (/etc/riak, /var/log/riak, /var/run/riak, /tmp)
	// become emptyDir volumes, and an init container seeds /etc/riak from the image. Log files and
	// the generated riak.conf are then lost when a pod restarts, which is fine: the entrypoint
	// regenerates riak.conf and the console log is on the container's stdout. Off by default;
	// enabling it on an existing cluster rolls the pods once.
	// +optional
	ReadOnlyRootFilesystem bool `json:"readOnlyRootFilesystem,omitempty"`

	// Rollout controls how the Riak nodes are restarted when the pod template changes (an
	// operator upgrade, a new image, spec.riakConfig, ...). The operator restarts one node at a
	// time, highest ordinal first (the seed pod <name>-0 last), and only when the cluster is
	// settled: every node Ready and a valid ring member and, unless disabled, no handoff or
	// ownership transfers running. This is what Riak needs to keep its replicas in place while a
	// node is away.
	// +optional
	Rollout *RolloutConfig `json:"rollout,omitempty"`

	// TerminationGracePeriodSeconds is how long a Riak pod gets to stop cleanly (`riak stop`,
	// flushing the vnodes) before it is killed. A killed node needs crash recovery on its next
	// start, which is slow on large nodes, so raise it for big data sets.
	// +kubebuilder:validation:Minimum=30
	// +kubebuilder:default=300
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// PodDisruptionBudget creates a PodDisruptionBudget allowing one Riak pod of this cluster to
	// be unavailable at a time, so node drains and cluster upgrades cannot take down two Riak
	// nodes at once. Enabled by default.
	// +optional
	PodDisruptionBudget *PodDisruptionBudgetConfig `json:"podDisruptionBudget,omitempty"`

	// NetworkPolicy controls who can connect to the Riak pods. By default the operator creates a
	// NetworkPolicy that leaves the client ports open and closes the node-to-node ports (Erlang
	// distribution, epmd, handoff) to everything but the cluster's own pods. It has an effect only
	// on clusters whose network plugin enforces NetworkPolicies. If this is not set and another
	// NetworkPolicy already restricts the pods, the operator's does not open the client ports.
	// +optional
	NetworkPolicy *NetworkPolicyConfig `json:"networkPolicy,omitempty"`
}

// NetworkPolicyConfig configures the NetworkPolicy of a RiakCluster.
type NetworkPolicyConfig struct {
	// Enabled creates the NetworkPolicy. Defaults to true. To open another port (for example 9080
	// for riak_repl multi-datacenter replication), set this to true explicitly and add a
	// NetworkPolicy of your own that selects the same pods. Without spec.networkPolicy the operator
	// stops opening the client ports as soon as another policy restricts the pods.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// ClientsFrom lists who may connect to the client ports: protobuf (8087), HTTP (8098) and
	// HTTPS (8443). Everyone may when it is empty. Restricting it is the only protection against
	// vulnerabilities that Riak exposes before authentication.
	// +optional
	ClientsFrom []networkingv1.NetworkPolicyPeer `json:"clientsFrom,omitempty"`

	// MetricsFrom lists who may connect to the metrics exporter (7979), normally Prometheus.
	// Everyone may when it is empty. Set it together with ClientsFrom: the exporter fetches
	// whatever URL its caller asks for, so it can be used to reach the node's HTTP port.
	// +optional
	MetricsFrom []networkingv1.NetworkPolicyPeer `json:"metricsFrom,omitempty"`
}

// RolloutConfig tunes the operator-driven rolling restart.
type RolloutConfig struct {
	// WaitForTransfers makes the operator wait, before it restarts the next node, until
	// `riak-admin transfers` reports no active or pending transfers. Turn it off only on clusters
	// where a transfer may never finish and a node going away with replicas still moving is
	// acceptable. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	WaitForTransfers *bool `json:"waitForTransfers,omitempty"`

	// InPlaceResize lets the operator apply a change of spec.resources to the running pods
	// instead of restarting them, on Kubernetes 1.33 and later. It restarts them after all when
	// that is not possible, for example when the change would alter the pods' QoS class. Riak and
	// Erlang size some things only at start (scheduler threads, the leveldb cache), so set this
	// to false if a change must reach those. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	InPlaceResize *bool `json:"inPlaceResize,omitempty"`

	// Paused stops the rollout after the node being restarted: no further node is restarted until
	// it is set back to false.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// StallTimeout is how long the rollout may wait for the cluster to settle before the
	// RolloutStalled condition is set to True. The rollout keeps waiting; it never forces a
	// restart. Defaults to 30m.
	// +optional
	StallTimeout *metav1.Duration `json:"stallTimeout,omitempty"`
}

// PodDisruptionBudgetConfig configures the PodDisruptionBudget of a RiakCluster.
type PodDisruptionBudgetConfig struct {
	// Enabled creates the PodDisruptionBudget. Defaults to true.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// Pod anti-affinity modes for RiakClusterSpec.PodAntiAffinity.
const (
	PodAntiAffinityRequired  = "Required"
	PodAntiAffinityPreferred = "Preferred"
	PodAntiAffinityNone      = "None"
)

// TLSConfig defines TLS settings for the cluster.
// MonitoringConfig enables a Prometheus metrics sidecar on every Riak pod.
// The sidecar translates Riak's JSON /stats endpoint into Prometheus metrics
// (served on port 7979). What is exported (metricsConfig) and who scrapes it
// (scrapeKind) are independent: the operator can create a PodMonitor or a
// ServiceMonitor for the Prometheus Operator, or nothing at all.
type MonitoringConfig struct {
	// Enabled turns on the metrics exporter sidecar.
	Enabled bool `json:"enabled"`

	// ExporterImage overrides the json_exporter sidecar image.
	ExporterImage string `json:"exporterImage,omitempty"`

	// MetricsConfig supplies your own json_exporter configuration (which of
	// Riak's /stats fields become which metrics) from a ConfigMap, replacing the
	// built-in mapping. The module must be named "riak". The exporter reads the
	// file at start-up, so restart the Riak pods after changing the ConfigMap.
	// +optional
	MetricsConfig *MetricsConfigSource `json:"metricsConfig,omitempty"`

	// ScrapeKind selects the Prometheus Operator object the operator creates to
	// scrape the exporter: a PodMonitor (default; selects the Riak pods directly),
	// a ServiceMonitor (selects the client Service), or None (bring your own, see
	// examples/metrics). It is skipped, not an error, when the Prometheus
	// Operator CRDs are not installed.
	// +kubebuilder:validation:Enum=PodMonitor;ServiceMonitor;None
	// +kubebuilder:default=PodMonitor
	// +optional
	ScrapeKind string `json:"scrapeKind,omitempty"`

	// TLS configures HTTPS for the metrics. On by default for clusters with spec.tls.
	// +optional
	TLS *MonitoringTLS `json:"tls,omitempty"`
}

// MonitoringTLS configures HTTPS for the metrics exporter.
type MonitoringTLS struct {
	// Enabled makes the exporter serve HTTPS instead of HTTP. Defaults to spec.tls.enabled.
	// cert-manager issues its certificate into the Secret <cluster>-tls-metrics, from the
	// issuer in spec.tls.certManager, and the PodMonitor or ServiceMonitor checks it against
	// the CA in that Secret. A change restarts the Riak nodes one at a time.
	// +optional
	Enabled *bool `json:"enabled,omitempty"`
}

// Scrape object kinds for MonitoringConfig.ScrapeKind.
const (
	ScrapeKindPodMonitor     = "PodMonitor"
	ScrapeKindServiceMonitor = "ServiceMonitor"
	ScrapeKindNone           = "None"
)

// MetricsConfigSource points at a ConfigMap key holding json_exporter rules.
type MetricsConfigSource struct {
	// ConfigMapKeyRef selects the key of a ConfigMap in the cluster's namespace.
	ConfigMapKeyRef corev1.ConfigMapKeySelector `json:"configMapKeyRef"`
}

// +kubebuilder:validation:XValidation:rule="!has(self.distribution) || !self.distribution.enabled || self.enabled",message="spec.tls.distribution.enabled requires spec.tls.enabled"
type TLSConfig struct {
	// Enabled specifies if TLS should be used.
	Enabled bool `json:"enabled,omitempty"`

	// Distribution secures the Erlang distribution channel (the node-to-node
	// protocol Riak uses for clustering, handoff and riak-admin) with mutual TLS.
	// +optional
	Distribution *DistributionTLS `json:"distribution,omitempty"`

	// CertManager enables cert-manager integration.
	CertManager *CertManagerConfig `json:"certManager,omitempty"`

	// AdditionalClientCAs lists extra certificate authorities Riak trusts for
	// client certificates, besides the CA of the cluster's own certificate. Use it
	// for RiakUsers whose certificates come from an external CA (spec.certificateRef.
	// externalSecretName). The operator merges them with the cluster CA into the
	// Secret <cluster>-tls-trust, which Riak uses as its ssl.cacertfile.
	// +optional
	AdditionalClientCAs []TrustedCASource `json:"additionalClientCAs,omitempty"`
}

// DistributionTLS configures Erlang distribution over TLS (-proto_dist inet_tls).
// Every node presents the cluster certificate and verifies its peer's certificate
// against the cluster CA only: spec.tls.additionalClientCAs is deliberately NOT
// trusted here, because a client certificate from an external CA must never be
// enough to join the cluster as a node.
//
// Turning this on or off changes the protocol every node speaks, so nodes of the
// two kinds cannot talk to each other: the rolling update that applies the change
// leaves the cluster split until it completes. Plan it as a short outage.
type DistributionTLS struct {
	// Enabled switches the Erlang distribution to TLS with mutual authentication.
	// Requires spec.tls.enabled.
	Enabled bool `json:"enabled,omitempty"`
}

// TrustedCASource references a Secret or ConfigMap key holding one or more PEM
// CA certificates, in the cluster's namespace. Set exactly one of the two.
// +kubebuilder:validation:XValidation:rule="has(self.secretRef) != has(self.configMapRef)",message="set exactly one of secretRef or configMapRef"
type TrustedCASource struct {
	// SecretRef selects a key of a Secret.
	// +optional
	SecretRef *corev1.SecretKeySelector `json:"secretRef,omitempty"`

	// ConfigMapRef selects a key of a ConfigMap (for example one published by
	// trust-manager).
	// +optional
	ConfigMapRef *corev1.ConfigMapKeySelector `json:"configMapRef,omitempty"`
}

// CertManagerConfig specifies cert-manager configuration.
type CertManagerConfig struct {
	// IssuerName is the cert-manager issuer to use.
	IssuerName string `json:"issuerName,omitempty"`

	// IssuerKind is the kind of issuer (Issuer or ClusterIssuer).
	IssuerKind string `json:"issuerKind,omitempty"`
}

// RiakClusterStatus defines the observed state of RiakCluster.
type RiakClusterStatus struct {
	// Phase is the current phase of the cluster (Creating, Ready, Updating, Failed).
	Phase ClusterPhase `json:"phase,omitempty"`

	// ReadyNodes is the number of ready nodes.
	ReadyNodes int32 `json:"readyNodes,omitempty"`

	// TotalNodes is the desired number of nodes (spec.size), so readyNodes out of
	// totalNodes reads as progress towards the spec.
	TotalNodes int32 `json:"totalNodes,omitempty"`

	// Conditions represent the latest observed conditions.
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// LastUpdateTime is the last time the cluster was updated.
	LastUpdateTime *metav1.Time `json:"lastUpdateTime,omitempty"`

	// Members is a list of current cluster members.
	Members []RiakNodeMember `json:"members,omitempty"`

	// SecurityEnabled records that Riak security has been enabled on the cluster.
	// It is enabled once (when the first cert-auth user is created), not per user:
	// repeatedly running `riak-admin security enable` on a live node bounces its
	// client listeners and destabilises it under load.
	// +optional
	SecurityEnabled bool `json:"securityEnabled,omitempty"`

	// StorageClassName is the storage class backing the node data volumes. Empty for
	// ephemeral clusters, which use an emptyDir instead.
	StorageClassName string `json:"storageClassName,omitempty"`

	// StorageSize is the size of each node's data volume, including the operator's
	// default when spec.storageSize is unset. Empty for ephemeral clusters.
	StorageSize string `json:"storageSize,omitempty"`

	// EphemeralStorage indicates if ephemeral storage is in use.
	EphemeralStorage bool `json:"ephemeralStorage,omitempty"`

	// TLSStatus indicates the TLS configuration status.
	TLSStatus TLSStatus `json:"tlsStatus,omitempty"`

	// MonitoringStatus indicates the monitoring configuration status.
	MonitoringStatus MonitoringStatus `json:"monitoringStatus,omitempty"`

	// Buckets lists the RiakBuckets targeting this cluster, by resource name.
	Buckets []RiakBucketRef `json:"buckets,omitempty"`

	// Users lists the RiakUsers targeting this cluster, by resource name.
	Users []RiakUserRef `json:"users,omitempty"`

	// NodeConditions contains detailed conditions for each node.
	NodeConditions []NodeCondition `json:"nodeConditions,omitempty"`
}

// TLSStatus indicates the TLS configuration status.
type TLSStatus struct {
	// Enabled indicates if TLS is enabled.
	Enabled bool `json:"enabled,omitempty"`

	// CertManagerReady indicates if cert-manager has issued the cluster certificate.
	CertManagerReady bool `json:"certManagerReady,omitempty"`

	// CertManagerError explains why the certificate is not ready.
	CertManagerError string `json:"certManagerError,omitempty"`

	// InterNodeReady indicates if inter-node TLS is ready, i.e. the certificate has
	// been issued and every node is running with it.
	InterNodeReady bool `json:"interNodeReady,omitempty"`

	// ClientReady indicates if client TLS is ready. Riak serves client and
	// inter-node TLS from the same certificate, so the two become ready together.
	ClientReady bool `json:"clientReady,omitempty"`

	// TrustedClientCAs is the number of distinct CA certificates Riak trusts for
	// client certificates (the cluster CA plus spec.tls.additionalClientCAs).
	TrustedClientCAs int32 `json:"trustedClientCAs,omitempty"`

	// DistributionReady indicates that Erlang distribution runs over mutual TLS on
	// every node (spec.tls.distribution.enabled, certificate issued, all nodes up).
	DistributionReady bool `json:"distributionReady,omitempty"`

	// TrustBundleError explains why the trust bundle could not be built from
	// spec.tls.additionalClientCAs (missing Secret/ConfigMap/key, no PEM CA).
	TrustBundleError string `json:"trustBundleError,omitempty"`
}

// MonitoringStatus indicates the monitoring configuration status.
type MonitoringStatus struct {
	// Enabled indicates if monitoring is enabled.
	Enabled bool `json:"enabled,omitempty"`

	// ExporterReady indicates if every node's metrics exporter sidecar is ready.
	ExporterReady bool `json:"exporterReady,omitempty"`

	// ScrapeKind is the Prometheus Operator object the operator manages
	// (PodMonitor, ServiceMonitor or None).
	ScrapeKind string `json:"scrapeKind,omitempty"`

	// ScrapeObjectReady indicates if that PodMonitor/ServiceMonitor exists (it is
	// skipped on clusters without the Prometheus Operator CRDs). Always false
	// when ScrapeKind is None.
	ScrapeObjectReady bool `json:"scrapeObjectReady,omitempty"`

	// ServiceMonitorReady indicates if the ServiceMonitor exists. Deprecated: use
	// ScrapeObjectReady; kept for compatibility, true only for ScrapeKind
	// ServiceMonitor.
	ServiceMonitorReady bool `json:"serviceMonitorReady,omitempty"`

	// ExporterError names the first node whose exporter is not ready, and why.
	ExporterError string `json:"exporterError,omitempty"`
}

// RiakBucketRef references a RiakBucket belonging to a cluster.
type RiakBucketRef struct {
	// Name is the bucket name.
	Name string `json:"name,omitempty"`

	// Ready indicates if the bucket is ready.
	Ready bool `json:"ready,omitempty"`
}

// RiakUserRef references a RiakUser belonging to a cluster.
type RiakUserRef struct {
	// Name is the user name.
	Name string `json:"name,omitempty"`

	// Ready indicates if the user is ready.
	Ready bool `json:"ready,omitempty"`
}

// NodeCondition represents the observed condition of a single node, including the
// storage backing it.
type NodeCondition struct {
	// Name is the node name.
	Name string `json:"name,omitempty"`

	// Ready indicates if the node's pod reports the Ready condition.
	Ready bool `json:"ready,omitempty"`

	// Health is the health status of the node: Healthy, Unhealthy or Unknown.
	Health string `json:"health,omitempty"`

	// Phase is the phase of the node's pod, e.g. Running or Pending.
	Phase string `json:"phase,omitempty"`

	// PodName is the Kubernetes Pod name.
	PodName string `json:"podName,omitempty"`

	// StorageReady indicates if the node's data volume is available: its PVC is
	// Bound, or its emptyDir exists on an ephemeral cluster.
	StorageReady bool `json:"storageReady,omitempty"`

	// StorageClassName is the storage class backing the node's data volume.
	StorageClassName string `json:"storageClassName,omitempty"`

	// StorageSize is the size of the node's data volume.
	StorageSize string `json:"storageSize,omitempty"`

	// Conditions contains the node's Ready and StorageReady conditions.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RiakNodeMember represents a cluster member node.
type RiakNodeMember struct {
	// Name is the member name.
	Name string `json:"name,omitempty"`

	// Pod is the Kubernetes Pod name.
	Pod string `json:"pod,omitempty"`

	// Ready indicates if the node's pod reports the Ready condition.
	Ready bool `json:"ready,omitempty"`

	// Health is the health status of the node: Healthy, Unhealthy or Unknown.
	Health string `json:"health,omitempty"`

	// Phase is the phase of the node's pod, e.g. Running or Pending.
	Phase string `json:"phase,omitempty"`

	// StorageReady indicates if the node's data volume is available.
	StorageReady bool `json:"storageReady,omitempty"`

	// Conditions contains the node's Ready and StorageReady conditions.
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// ClusterPhase is the phase of cluster lifecycle.
type ClusterPhase string

const (
	PhaseCreating ClusterPhase = "Creating"
	PhaseReady    ClusterPhase = "Ready"
	PhaseUpdating ClusterPhase = "Updating"
	PhaseFailed   ClusterPhase = "Failed"
)

// NodeHealth values reported in RiakNodeMember.Health and NodeCondition.Health.
const (
	// NodeHealthy means the node's pod is Running and its containers are ready.
	NodeHealthy = "Healthy"
	// NodeUnhealthy means the pod exists but is not serving (not ready, or in a
	// non-Running phase such as Failed).
	NodeUnhealthy = "Unhealthy"
	// NodeHealthUnknown means the pod's health could not be determined yet.
	NodeHealthUnknown = "Unknown"
)

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:printcolumn:name="Phase",type=string,JSONPath=`.status.phase`
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=`.status.conditions[?(@.type=="Ready")].status`
// +kubebuilder:printcolumn:name="Nodes",type=string,JSONPath=`.status.readyNodes`
// +kubebuilder:printcolumn:name="Total",type=integer,JSONPath=`.status.totalNodes`
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=`.metadata.creationTimestamp`

// RiakCluster is the Schema for the riakclusters API.
type RiakCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   RiakClusterSpec   `json:"spec,omitempty"`
	Status RiakClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// RiakClusterList contains a list of RiakCluster.
type RiakClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RiakCluster `json:"items"`
}

func init() {
	SchemeBuilder.Register(&RiakCluster{}, &RiakClusterList{})
}
