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
	"time"

	"github.com/marthydavid/openriak-operator/internal/riak"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"

	riakv1 "github.com/marthydavid/openriak-operator/api/v1"
)

const riakUserFinalizerName = "riak.openriak.io/user-finalizer"

// RiakUserReconciler reconciles a RiakUser object
type RiakUserReconciler struct {
	client.Client
	Scheme   *runtime.Scheme
	Executor *riak.Executor // if nil, one using RESTConfig is created per reconcile
	// RESTConfig is the API server connection used to exec riak-admin in the Riak pods.
	RESTConfig *rest.Config
	// APIReader reads Secrets and ConfigMaps uncached; nil falls back to Client.
	APIReader client.Reader
}

// +kubebuilder:rbac:groups=riak.openriak.io,resources=riakusers,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=riak.openriak.io,resources=riakusers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=riak.openriak.io,resources=riakusers/finalizers,verbs=update
// +kubebuilder:rbac:groups=riak.openriak.io,resources=riakclusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=riak.openriak.io,resources=riakclusters/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=pods/exec,verbs=create
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get
// +kubebuilder:rbac:groups=cert-manager.io,resources=certificates,verbs=get;list;watch;create;update;patch;delete

// userDeleteGracePeriod bounds how long a RiakUser deletion waits for the Riak
// side cleanup before giving up, so an unreachable cluster can never wedge
// deletion (and with it the namespace) forever.
const userDeleteGracePeriod = 2 * time.Minute

// deleteRiakUser removes the user from Riak so a deleted RiakUser does not leave
// a working identity behind. It is best effort where the cluster cannot be
// asked: a missing, deleting or not-Ready cluster has nothing to clean up (or no
// way to), and after userDeleteGracePeriod it gives up rather than block.
func (r *RiakUserReconciler) deleteRiakUser(ctx context.Context, user *riakv1.RiakUser) error {
	if !user.Status.Created {
		return nil // never provisioned in Riak
	}
	cluster := &riakv1.RiakCluster{}
	if err := r.Get(ctx, client.ObjectKey{Namespace: user.Namespace, Name: user.Spec.ClusterName}, cluster); err != nil {
		return client.IgnoreNotFound(err)
	}
	if !cluster.DeletionTimestamp.IsZero() || cluster.Status.Phase != riakv1.PhaseReady || len(cluster.Status.Members) == 0 {
		return nil
	}
	executor := r.Executor
	if executor == nil {
		executor = riak.NewExecutor(log.FromContext(ctx), r.RESTConfig)
	}
	err := riak.NewManager(executor, r.Client, log.FromContext(ctx)).DeleteUser(ctx, cluster, user.Spec.Username)
	if err != nil && time.Since(user.DeletionTimestamp.Time) > userDeleteGracePeriod {
		log.FromContext(ctx).Error(err, "giving up deleting Riak user", "user", user.Spec.Username)
		return nil
	}
	return err
}

// Reconcile creates and manages Riak users in a cluster.
func (r *RiakUserReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	log := log.FromContext(ctx)

	user := &riakv1.RiakUser{}
	if err := r.Get(ctx, req.NamespacedName, user); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}

	// Handle deletion
	if !user.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(user, riakUserFinalizerName) {
			if err := r.deleteRiakUser(ctx, user); err != nil {
				log.Error(err, "failed to delete Riak user; will retry", "user", user.Spec.Username)
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}
			controllerutil.RemoveFinalizer(user, riakUserFinalizerName)
			if err := r.Update(ctx, user); err != nil {
				return ctrl.Result{}, err
			}
		}
		return ctrl.Result{}, nil
	}

	// Add finalizer if not present
	if !controllerutil.ContainsFinalizer(user, riakUserFinalizerName) {
		controllerutil.AddFinalizer(user, riakUserFinalizerName)
		if err := r.Update(ctx, user); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Initialize status
	if user.Status.Phase == "" {
		user.Status.Phase = riakv1.UserPhaseCreating
		if err := r.Status().Update(ctx, user); err != nil {
			return ctrl.Result{}, err
		}
	}

	// certificateRef is required by the CRD, but admission validation only
	// applies to new writes — RiakUsers stored before the field became required
	// can still lack it. Fail those explicitly instead of panicking, and do so
	// before any cluster dependency so the terminal state is reached even when
	// the referenced cluster is missing or not Ready. A failed status write is
	// returned so the update is retried rather than leaving the user Creating.
	if user.Spec.CertificateRef == nil {
		user.Status.Phase = riakv1.UserPhaseFailed
		user.Status.Error = "certificateRef is required: password authentication was removed; " +
			"recreate the user with spec.certificateRef"
		user.Status.LastUpdateTime = &metav1.Time{Time: time.Now()}
		setCondition(&user.Status.Conditions, conditionReady, false, user.Generation,
			"CertificateRefMissing", user.Status.Error)
		if updateErr := r.Status().Update(ctx, user); updateErr != nil {
			log.Error(updateErr, "failed to update user status")
			return ctrl.Result{}, updateErr
		}
		return ctrl.Result{}, nil
	}

	// Get the cluster
	cluster := &riakv1.RiakCluster{}
	if err := r.Get(ctx, client.ObjectKey{
		Namespace: user.Namespace,
		Name:      user.Spec.ClusterName,
	}, cluster); err != nil {
		// Only a genuinely absent cluster is the user's problem. Any other lookup
		// failure (API server unavailable, RBAC, timeout) is returned so
		// controller-runtime retries it with backoff, instead of reporting the
		// cluster as missing.
		if !apierrors.IsNotFound(err) {
			return ctrl.Result{}, err
		}
		log.Error(err, "failed to get cluster", "cluster", user.Spec.ClusterName)
		r.failUser(ctx, user, "ClusterNotFound", fmt.Sprintf("cluster not found: %v", err))
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	// Wait for cluster to be ready
	if cluster.Status.Phase != riakv1.PhaseReady {
		log.V(2).Info("cluster not ready yet", "cluster", cluster.Name, "phase", cluster.Status.Phase)
		// Written only when the condition actually changes: this path requeues
		// every few seconds until the cluster comes up.
		if setCondition(&user.Status.Conditions, conditionReady, false, user.Generation,
			"ClusterNotReady", fmt.Sprintf("cluster %s is in phase %q", cluster.Name, cluster.Status.Phase)) {
			if err := r.Status().Update(ctx, user); err != nil {
				log.Error(err, "failed to update user status")
			}
		}
		return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
	}

	executor := r.Executor
	if executor == nil {
		executor = riak.NewExecutor(log, r.RESTConfig)
	}
	manager := riak.NewManager(executor, r.Client, log)

	// Create the cert-manager Certificate for the user's client certificate.
	if err := r.reconcileUserCertificate(ctx, user); err != nil {
		log.Error(err, "failed to reconcile user certificate")
		user.Status.CertificateReady = false
		user.Status.CertificateError = err.Error()
		setCondition(&user.Status.Conditions, conditionCertificateReady, false, user.Generation,
			"CertificateRequestFailed", err.Error())
		r.failUser(ctx, user, "CertificateFailed", fmt.Sprintf("failed to reconcile certificate: %v", err))
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Enable Riak security once per cluster, not per user. Repeatedly running
	// `riak-admin security enable` on a live node bounces its client listeners and
	// destabilises it under load, so guard it with the cluster's status flag.
	if !cluster.Status.SecurityEnabled {
		if err := manager.EnableSecurity(ctx, cluster); err != nil {
			log.Error(err, "failed to enable cluster security", "cluster", cluster.Name)
			r.failUser(ctx, user, "SecurityEnableFailed", fmt.Sprintf("failed to enable security: %v", err))
			return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
		}
		// A patch of this one field, not an Update of the object read before the enable:
		// that takes seconds, the cluster controller writes the status every 10s, and
		// with both on a 10s cycle the Update could conflict on every single retry.
		before := cluster.DeepCopy()
		cluster.Status.SecurityEnabled = true
		if err := r.Status().Patch(ctx, cluster, client.MergeFrom(before)); err != nil {
			// The enable succeeded; only the flag write failed. Requeue to retry —
			// EnableSecurity is idempotent, so re-running it once is harmless.
			log.Error(err, "failed to record cluster SecurityEnabled; requeuing")
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
	}

	if err := manager.CreateUserForCert(ctx, cluster, user.Spec.Username); err != nil {
		log.Error(err, "failed to create cert-auth user", "user", user.Spec.Username)
		r.failUser(ctx, user, "CreateUserFailed", fmt.Sprintf("failed to create user: %v", err))
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	if err := manager.AddSecuritySource(ctx, cluster, user.Spec.Username); err != nil {
		log.Error(err, "failed to set certificate security source", "user", user.Spec.Username)
		r.failUser(ctx, user, "SecuritySourceFailed", fmt.Sprintf("failed to set security source: %v", err))
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Grant permissions, batched by target (one riak-admin call per distinct
	// resource/bucket rather than one per grant). A failed grant means the user
	// would silently lack the access the spec requested, so surface it as a
	// reconcile failure rather than reporting Ready.
	if err := manager.GrantUserPermissions(ctx, cluster, user.Spec.Username, user.Spec.Grants); err != nil {
		log.Error(err, "failed to grant permissions", "user", user.Spec.Username)
		r.failUser(ctx, user, "GrantFailed", fmt.Sprintf("failed to grant permissions: %v", err))
		return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
	}

	// Certificate issuance is cert-manager's job and completes asynchronously, so
	// it is reported separately from the phase: Ready means the Riak-side identity
	// is provisioned, while certificateReady tells clients whether the client
	// certificate they authenticate with actually exists yet.
	certReady, certReason, notAfter := r.userCertificateReadiness(ctx, user, cluster)

	// The Riak-side identity exists now, so a failed status write is retried
	// rather than swallowed: every call above is idempotent.
	if err := r.markUserReady(ctx, user, cluster.Name, certReady, certReason); err != nil {
		log.Error(err, "failed to update user status")
		return ctrl.Result{}, err
	}

	// Requeue until the certificate is observed issued so status.certificateReady
	// converges; every Riak-side call above is idempotent, and the requeue stops
	// as soon as cert-manager reports the certificate Ready.
	return certRequeue(user, certReady, notAfter), nil
}

// userCertificateReadiness reports whether the user's client certificate is
// usable: the cert-manager Certificate is Ready, or, for an external
// certificate (spec.certificateRef.externalSecretName), the Secret holds a
// certificate with CN == username that chains to a CA the cluster trusts. The
// expiry is only set for external certificates.
func (r *RiakUserReconciler) userCertificateReadiness(
	ctx context.Context, user *riakv1.RiakUser, cluster *riakv1.RiakCluster,
) (bool, string, time.Time) {
	if user.Spec.CertificateRef.IssuerRef == nil {
		return externalCertificateReadiness(ctx, reader(r.APIReader, r.Client), user, cluster, time.Now())
	}
	ready, reason := fetchCertificateReadiness(ctx, r.Client, userCertName(user.Name), user.Namespace)
	return ready, reason, time.Time{}
}

// certRequeue decides when to look at the certificate again. A pending one is
// polled every 30s. A cert-manager certificate that is Ready needs nothing more
// (cert-manager renews it). An external one is re-validated periodically, and
// sooner when it is about to expire, so rotation or expiry reaches the status.
func certRequeue(user *riakv1.RiakUser, ready bool, notAfter time.Time) ctrl.Result {
	if !ready {
		return ctrl.Result{RequeueAfter: 30 * time.Second}
	}
	if user.Spec.CertificateRef.IssuerRef != nil {
		return ctrl.Result{}
	}
	after := externalCertRecheck
	if until := time.Until(notAfter); until > 0 && until < after {
		after = until
	}
	return ctrl.Result{RequeueAfter: after}
}

// markUserReady records the provisioned Riak identity on the user's status: the
// phase, the applied username/cluster/grants, and the certificate's readiness.
//
// Nothing is written when the recorded state already matches: while the
// certificate is pending the caller re-enters this every 30s, and rewriting an
// identical status on every poll is the churn setCondition's change result exists
// to prevent.
func (r *RiakUserReconciler) markUserReady(ctx context.Context, user *riakv1.RiakUser,
	clusterName string, certReady bool, certReason string) error {

	unchanged := user.Status.Phase == riakv1.UserPhaseReady &&
		user.Status.Created &&
		user.Status.Error == "" &&
		user.Status.Username == user.Spec.Username &&
		user.Status.ClusterName == clusterName &&
		user.Status.CertificateReady == certReady &&
		user.Status.CertificateError == certReason &&
		equalGrants(user.Status.Grants, user.Spec.Grants)

	user.Status.Phase = riakv1.UserPhaseReady
	user.Status.Created = true
	user.Status.Error = ""
	user.Status.Username = user.Spec.Username
	user.Status.ClusterName = clusterName
	user.Status.Grants = append([]riakv1.Grant(nil), user.Spec.Grants...)
	user.Status.CertificateReady = certReady
	user.Status.CertificateError = certReason

	condReason, condMessage := "CertificatePending", certReason
	if certReady {
		condReason, condMessage = "CertificateIssued", "the client certificate has been issued"
	}
	certChanged := setCondition(&user.Status.Conditions, conditionCertificateReady, certReady,
		user.Generation, condReason, condMessage)
	readyChanged := setCondition(&user.Status.Conditions, conditionReady, true, user.Generation,
		"UserProvisioned", fmt.Sprintf("Riak user %q is provisioned on cluster %s", user.Spec.Username, clusterName))

	if unchanged && !certChanged && !readyChanged {
		return nil
	}

	user.Status.LastUpdateTime = &metav1.Time{Time: time.Now()}
	return r.Status().Update(ctx, user)
}

// equalGrants reports whether two grant lists are identical, element for element.
func equalGrants(a, b []riakv1.Grant) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// failUser records a failure on the user: phase, error message and the Ready
// condition, written in one status update. Repeating the same failure across
// requeues writes nothing, so a user blocked on e.g. a missing cluster does not
// generate a status update every few seconds.
func (r *RiakUserReconciler) failUser(ctx context.Context, user *riakv1.RiakUser, reason, message string) {
	same := user.Status.Phase == riakv1.UserPhaseFailed && user.Status.Error == message

	user.Status.Phase = riakv1.UserPhaseFailed
	user.Status.Error = message
	changed := setCondition(&user.Status.Conditions, conditionReady, false, user.Generation, reason, message)
	if same && !changed {
		return
	}
	user.Status.LastUpdateTime = &metav1.Time{Time: time.Now()}

	if err := r.Status().Update(ctx, user); err != nil {
		log.FromContext(ctx).Error(err, "failed to update user status")
	}
}

// SetupWithManager sets up the controller with the Manager. maxConcurrent sets
// MaxConcurrentReconciles; values < 1 fall back to controller-runtime's default.
func (r *RiakUserReconciler) SetupWithManager(mgr ctrl.Manager, maxConcurrent int) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&riakv1.RiakUser{}).
		WithEventFilter(predicate.GenerationChangedPredicate{}).
		WithOptions(controllerOptions(maxConcurrent)).
		Named("riakuser").
		Complete(r)
}

// reconcileUserCertificate creates a cert-manager Certificate for the RiakUser's client
// certificate when spec.certificateRef is set. It is idempotent: a second call does nothing
// if the Certificate already exists.
func (r *RiakUserReconciler) reconcileUserCertificate(ctx context.Context, user *riakv1.RiakUser) error {
	if user.Spec.CertificateRef.IssuerRef == nil {
		return nil // externally issued: nothing for cert-manager to do
	}
	cert := buildUserCertificate(user.Name, user.Namespace, user.Spec.Username, user.Spec.CertificateRef)

	if err := controllerutil.SetControllerReference(user, cert, r.Scheme); err != nil {
		return fmt.Errorf("setting controller reference on user certificate: %w", err)
	}

	existing := &unstructured.Unstructured{}
	existing.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   certManagerGroup,
		Version: certManagerVersion,
		Kind:    certManagerKind,
	})

	err := r.Get(ctx, client.ObjectKey{Name: cert.GetName(), Namespace: cert.GetNamespace()}, existing)
	if apierrors.IsNotFound(err) {
		return r.Create(ctx, cert)
	}
	return err
}
