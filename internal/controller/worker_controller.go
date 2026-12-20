// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/controller/clientpool"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/planner"
	"github.com/temporalio/temporal-worker-controller/internal/temporal"
	"github.com/temporalio/temporal-worker-controller/pkg/controller/config"
	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
	"google.golang.org/grpc/codes"
	grpcstatus "google.golang.org/grpc/status"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/flowcontrol"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

var (
	apiGVStr = temporaliov1alpha1.GroupVersion.String()
)

const (
	// TODO(jlegrone): add this everywhere
	deployOwnerKey = ".metadata.controller"
	buildIDLabel   = "temporal.io/build-id"

	// wrtWorkerRefKey is the field index key for WorkerResourceTemplate by effective workerDeploymentRef name.
	wrtWorkerRefKey = ".spec.workerDeploymentRef.name"

	// finalizerName is the finalizer added to WorkerDeployment and Connection/ClusterConnection
	// resources to prevent deletion before cleanup actions are taken. On WorkerDeployment
	// resources, it ensures Temporal server-side versioning data is cleaned up. On connection
	// resources, it prevents deletion while any WorkerDeployment still references the connection.
	// Pre-v1.7 controllers also placed it on TemporalWorkerDeployment and TemporalConnection;
	// the deprecated reconcilers remove it from those once migration is confirmed.
	finalizerName = "temporal.io/delete-protection"

	// temporalCleanupStartedAnnotation marks a WorkerDeployment whose deletion found state in
	// Temporal. Once set, the finalizer is only released after that state is cleaned up, even
	// when the delete path has already removed the Deployments.
	temporalCleanupStartedAnnotation = "temporal.io/temporal-cleanup-started"
)

// WorkerDeploymentReconciler reconciles a WorkerDeployment object
type WorkerDeploymentReconciler struct {
	client.Client
	Scheme             *runtime.Scheme
	TemporalClientPool *clientpool.ClientPool
	Recorder           record.EventRecorder
	Config             config.Config

	// deleteBackoff rate-limits repeated DeleteVersion failures per (worker deployment, build ID).
	deleteBackoff     *flowcontrol.Backoff
	deleteBackoffOnce sync.Once
}

// +kubebuilder:rbac:groups=temporal.io,resources=temporalconnections,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=temporal.io,resources=temporalconnections/finalizers,verbs=update
// +kubebuilder:rbac:groups=temporal.io,resources=temporalworkerdeployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=temporal.io,resources=temporalworkerdeployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=temporal.io,resources=temporalworkerdeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups=temporal.io,resources=connections,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=temporal.io,resources=connections/finalizers,verbs=update
// +kubebuilder:rbac:groups=temporal.io,resources=clusterconnections,verbs=get;list;watch;update;patch
// +kubebuilder:rbac:groups=temporal.io,resources=clusterconnections/finalizers,verbs=update
// +kubebuilder:rbac:groups=temporal.io,resources=workerdeployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=temporal.io,resources=workerdeployments/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=temporal.io,resources=workerdeployments/finalizers,verbs=update
// +kubebuilder:rbac:groups=core,resources=namespaces,verbs=get
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments/scale,verbs=update
// +kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
// +kubebuilder:rbac:groups=temporal.io,resources=workerresourcetemplates,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=temporal.io,resources=workerresourcetemplates/status,verbs=get;patch;update
// +kubebuilder:rbac:groups=authorization.k8s.io,resources=subjectaccessreviews,verbs=create

// Reconcile is part of the main kubernetes reconciliation loop which aims to
// move the current state of the cluster closer to the desired state.
// The loop runs on a regular interval, or every time one of the watched resources listed above changes.
//
// For more details, check Reconcile and its Result here:
// - https://pkg.go.dev/sigs.k8s.io/controller-runtime@v0.15.0/pkg/reconcile
//
//nolint:revive // cyclomatic complexity acceptable for a top-level reconcile loop
func (r *WorkerDeploymentReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	// TODO(Shivam): Monitor if the time taken for a successful reconciliation loop is closing in on 5 minutes. If so, we
	// may need to increase the timeout value.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	l := log.FromContext(ctx)

	l.V(1).Info("Running Reconcile loop")

	// Fetch the worker deployment
	var workerDeploy temporaliov1alpha1.WorkerDeployment
	if err := r.Get(ctx, req.NamespacedName, &workerDeploy); err != nil {
		if !apierrors.IsNotFound(err) {
			l.Error(err, "unable to fetch WorkerDeployment")
			return ctrl.Result{}, err
		}
		// WD not found: set Ready=False on any WRTs that reference it so users get a
		// clear signal rather than a silent no-op. No requeue for the not-found itself —
		// the next reconcile fires naturally when the WD is created. If the List or
		// status updates fail (transient API errors), return the error to requeue with backoff.
		return ctrl.Result{}, r.markWRTsWDNotFound(ctx, req.NamespacedName)
	}

	// This is the status currently stored in the API server. It is diffed later against the
	// status computed by this reconcile.
	observedStatus := workerDeploy.Status.DeepCopy()

	// Migration: if a deprecated TemporalWorkerDeployment with the same name/namespace
	// exists and has not yet been migrated, transfer ownership of its child Deployments
	// and WorkerResourceTemplates to this WorkerDeployment.
	if !r.Config.DisableDeprecatedTWD {
		if err := r.migrateFromDeprecatedTWD(ctx, l, &workerDeploy); err != nil {
			return ctrl.Result{}, err
		}
	}

	// Handle deletion: clean up Temporal server-side versioning data before allowing
	// the CRD to be deleted. Without this, stale build ID routing persists in Temporal
	// and prevents unversioned workers from picking up tasks on the same task queue.
	if !workerDeploy.DeletionTimestamp.IsZero() {
		if controllerutil.ContainsFinalizer(&workerDeploy, finalizerName) {
			l.Info("WorkerDeployment is being deleted, running cleanup")
			if err := r.handleDeletion(ctx, l, &workerDeploy); err != nil {
				l.Error(err, "failed to clean up Temporal server-side deployment data, will retry")
				return ctrl.Result{RequeueAfter: 10 * time.Second}, nil
			}

			// Remove our finalizer from the Connection if no other WDs reference it.
			if err := r.releaseConnectionFinalizerIfUnused(ctx, l, workerDeploy.Spec.WorkerOptions.ConnectionRef, workerDeploy.Namespace, workerDeploy.Name); err != nil {
				return ctrl.Result{}, err
			}

			// We use Patch here and not Update here to avoid conflicts during
			// apply where the field manager is different (say, helm versus
			// temporal-worker-controller).
			//
			// Ref: https://github.com/temporalio/temporal-worker-controller/issues/317
			patch := client.MergeFrom(workerDeploy.DeepCopy())

			// Cleanup succeeded, remove the finalizer so K8s can delete the resource
			controllerutil.RemoveFinalizer(&workerDeploy, finalizerName)
			if err := r.Patch(ctx, &workerDeploy, patch); err != nil {
				return ctrl.Result{}, err
			}
			l.Info("Temporal server-side cleanup complete, finalizer removed")
		}
		return ctrl.Result{}, nil
	}

	// This WorkerDeployment can never reconcile. Reported before the finalizer is added so it
	// stays deletable, and without requeueing since only a spec or deployment-mode change can
	// resolve it.
	if r.Config.DisableClusterConnections && workerDeploy.Spec.WorkerOptions.ConnectionRef.IsCluster() {
		msg := fmt.Sprintf(
			"ClusterConnection %q cannot be used because the controller is namespace-scoped",
			workerDeploy.Spec.WorkerOptions.ConnectionRef.ResolvedName(),
		)
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			temporaliov1alpha1.ReasonClusterConnectionUnsupported, msg, msg)
		return ctrl.Result{}, nil
	}

	// Ensure finalizer is present on non-deleted resources
	if !controllerutil.ContainsFinalizer(&workerDeploy, finalizerName) {
		// We use Patch here and not Update here to avoid conflicts during
		// apply where the field manager is different (say, helm versus
		// temporal-worker-controller).
		//
		// Ref: https://github.com/temporalio/temporal-worker-controller/issues/317
		patch := client.MergeFrom(workerDeploy.DeepCopy())
		controllerutil.AddFinalizer(&workerDeploy, finalizerName)
		if err := r.Patch(ctx, &workerDeploy, patch); err != nil {
			return ctrl.Result{}, err
		}
	}

	// TODO(jlegrone): Set defaults via webhook rather than manually
	if err := workerDeploy.Default(ctx, &workerDeploy); err != nil {
		l.Error(err, "WorkerDeployment defaulter failed")
		return ctrl.Result{}, err
	}

	// Fallback validation for spec constraints the CRD schema cannot enforce (rampPercentage
	// ordering, gate input/inputFrom exclusivity). When the optional TWD webhook is disabled
	// these checks would otherwise go unreported; this surfaces them as a condition and event.
	if _, err := workerDeploy.ValidateCreate(ctx, &workerDeploy); err != nil {
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			temporaliov1alpha1.ReasonInvalidSpec,
			fmt.Sprintf("Invalid WorkerDeployment spec: %v", err),
			err.Error())
		return ctrl.Result{}, nil
	}

	// Note: ConnectionRef.Name is validated by webhook due to +kubebuilder:validation:Required

	// Fetch the connection parameters
	connSpec, connObj, err := r.getConnectionByRef(ctx, workerDeploy.Spec.WorkerOptions.ConnectionRef, workerDeploy.Namespace)
	if err != nil {
		l.Error(err, "unable to fetch Connection")
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			temporaliov1alpha1.ReasonConnectionNotFound,
			fmt.Sprintf(
				"Unable to fetch Connection %q: %v",
				workerDeploy.Spec.WorkerOptions.ConnectionRef.ResolvedName(),
				err,
			),
			fmt.Sprintf(
				"Connection %q not found: %v",
				workerDeploy.Spec.WorkerOptions.ConnectionRef.ResolvedName(),
				err,
			),
		)
		return ctrl.Result{}, err
	}

	connection := temporaliov1alpha1.Connection{Spec: connSpec}

	// Ensure the finalizer is on the connection object so it cannot be deleted
	// while this WD still references it.
	if err := r.ensureConnectionFinalizer(ctx, l, connObj); err != nil {
		return ctrl.Result{}, err
	}

	// If connectionRef changed since we last reconciled (name or kind), release the
	// finalizer from the previously-referenced connection if no other WD uses it.
	// The new connection is already protected by ensureConnectionFinalizer above,
	// so the WD is never left unprotected.
	//
	// This compares the observed ref directly rather than first gating on
	// generation != observedGeneration. Blocked reconciles now advance
	// observedGeneration (see recordWarningAndSetBlocked), so a connectionRef change
	// whose first reconcile was blocked (by repointing at a Connection that does not
	// exist yet for example) would otherwise never be noticed again and the old connection
	// would keep the finalizer forever. ObservedConnectionRef is only written on a
	// successful reconcile, so it remains the correct thing to compare against.
	current := workerDeploy.Spec.WorkerOptions.ConnectionRef
	observed := workerDeploy.Status.ObservedConnectionRef
	if observed != nil && !observed.ResolvesTo(current) {
		if err := r.releaseConnectionFinalizerIfUnused(ctx, l, *observed, workerDeploy.Namespace, workerDeploy.Name); err != nil {
			return ctrl.Result{}, err
		}
	}

	temporalClient, clientPoolKey, err := r.TemporalClientPool.GetClient(ctx,
		connection.Spec,
		workerDeploy.Spec.WorkerOptions.TemporalNamespace,
		workerDeploy.Namespace,
		r.Config.GetControllerIdentity(),
	)
	if err != nil {
		var authErr *clientpool.AuthConfigError
		var dialErr *clientpool.DialError
		switch {
		case errors.As(err, &authErr):
			l.Error(err, "invalid Temporal auth secret")
			r.recordWarningAndSetBlocked(ctx, &workerDeploy,
				temporaliov1alpha1.ReasonAuthSecretInvalid,
				fmt.Sprintf("Invalid Temporal auth secret for %s:%s: %v", connection.Spec.HostPort, workerDeploy.Spec.WorkerOptions.TemporalNamespace, err),
				fmt.Sprintf("Invalid auth secret: %v", err))
		case errors.As(err, &dialErr):
			l.Error(err, "unable to create TemporalClient")
			r.recordWarningAndSetBlocked(ctx, &workerDeploy,
				temporaliov1alpha1.ReasonTemporalClientCreationFailed,
				fmt.Sprintf("Unable to create Temporal client for %s:%s: %v", connection.Spec.HostPort, workerDeploy.Spec.WorkerOptions.TemporalNamespace, err),
				fmt.Sprintf("Failed to connect to Temporal: %v", err))
		default:
			l.Error(err, "unable to create TemporalClient")
			r.recordWarningAndSetBlocked(ctx, &workerDeploy,
				temporaliov1alpha1.ReasonTemporalClientCreationFailed,
				fmt.Sprintf("Unable to create Temporal client for %s:%s: %v", connection.Spec.HostPort, workerDeploy.Spec.WorkerOptions.TemporalNamespace, err),
				fmt.Sprintf("Failed to connect to Temporal: %v", err))
		}
		return ctrl.Result{}, err
	}

	workerDeploymentName := k8s.ComputeWorkerDeploymentName(&workerDeploy)
	targetBuildID := k8s.ComputeBuildID(&workerDeploy)

	// Fetch Kubernetes deployment state
	k8sState, err := k8s.GetDeploymentState(
		ctx,
		r.Client,
		req.Namespace,
		req.Name,
		workerDeploymentName,
	)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("unable to get Kubernetes deployment state: %w", err)
	}

	// Fetch Temporal worker deployment state
	temporalState, err := temporal.GetWorkerDeploymentState(
		ctx,
		l,
		temporalClient,
		workerDeploymentName,
		workerDeploy.Spec.WorkerOptions.TemporalNamespace,
		k8sState.BuildIDs(),
		targetBuildID,
		workerDeploy.Spec.RolloutStrategy.Strategy,
		r.Config.GetControllerIdentity(),
	)
	if err != nil {
		if shouldEvictClient(err) {
			r.TemporalClientPool.EvictClient(clientPoolKey)
		}
		var rateLimitErr *serviceerror.ResourceExhausted
		if errors.As(err, &rateLimitErr) {
			r.recordWarningAndSetBlocked(ctx, &workerDeploy,
				temporaliov1alpha1.ReasonTemporalStateFetchFailed,
				fmt.Sprintf("Got ResourceExhausted error fetching worker deployment state from Temporal server: %v", err),
				fmt.Sprintf("Got ResourceExhausted error fetching worker deployment state from Temporal server: %v", err))
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			temporaliov1alpha1.ReasonTemporalStateFetchFailed,
			fmt.Sprintf("Unable to get worker deployment state: %v", err),
			fmt.Sprintf("Failed to query worker deployment state: %v", err))
		return ctrl.Result{}, fmt.Errorf("unable to get worker deployment state: %w", err)
	}

	// Compute a new status from k8s and temporal state
	status, err := r.generateStatus(ctx, l, temporalClient, req, &workerDeploy, temporalState, k8sState)
	if err != nil {
		return ctrl.Result{}, err
	}
	// Preserve conditions that were set during this reconciliation
	status.Conditions = workerDeploy.Status.Conditions
	status.ObservedConnectionRef = workerDeploy.Spec.WorkerOptions.ConnectionRef.DeepCopy()
	status.ObservedGeneration = workerDeploy.Generation
	workerDeploy.Status = *status

	// TODO(jlegrone): Set defaults via webhook rather than manually
	//  (defaults were already set above, but have to be set again after status update)
	if err := workerDeploy.Default(ctx, &workerDeploy); err != nil {
		l.Error(err, "WorkerDeployment defaulter failed")
		return ctrl.Result{}, err
	}

	// Generate a plan to get to desired spec from current status
	plan, err := r.generatePlan(ctx, l, &workerDeploy, connection.Spec, temporalState)
	var invalidSpec *planner.InvalidSpecError
	if errors.As(err, &invalidSpec) {
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			temporaliov1alpha1.ReasonInvalidSpec,
			fmt.Sprintf("Invalid WorkerDeployment spec: %v", invalidSpec),
			invalidSpec.Error())
		return ctrl.Result{}, nil
	}
	if err != nil {
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			ReasonPlanGenerationFailed,
			fmt.Sprintf("Unable to generate reconciliation plan: %v", err),
			fmt.Sprintf("Plan generation failed: %v", err))
		return ctrl.Result{}, err
	}

	// Execute the plan, handling any errors
	if err := r.executePlan(ctx, l, &workerDeploy, temporalClient, plan); err != nil {
		if shouldEvictClient(err) {
			r.TemporalClientPool.EvictClient(clientPoolKey)
		}
		var rateLimitErr *serviceerror.ResourceExhausted
		if errors.As(err, &rateLimitErr) {
			r.recordWarningAndSetBlocked(ctx, &workerDeploy,
				ReasonPlanExecutionFailed,
				fmt.Sprintf("Got ResourceExhausted error executing plan: %v", err),
				fmt.Sprintf("Got ResourceExhausted error executing plan: %v", err))
			return ctrl.Result{RequeueAfter: 30 * time.Second}, nil
		}
		r.recordWarningAndSetBlocked(ctx, &workerDeploy,
			ReasonPlanExecutionFailed,
			fmt.Sprintf("Unable to execute reconciliation plan: %v", err),
			fmt.Sprintf("Plan execution failed: %v", err))
		return ctrl.Result{}, err
	}

	// Derive Ready/Progressing from rollout state before the final write. When the
	// target version has become current, this also factors in whether workers are
	// actively polling Temporal into ConditionProgressing (Ready itself remains
	// about rollout completion only).
	r.syncConditions(&workerDeploy, temporalState)

	// Single status write per reconcile: persists the generated status and
	// conditions set during this loop (Ready, Progressing). Do not send the update
	// when the status has not changed.
	if !equality.Semantic.DeepEqual(observedStatus, &workerDeploy.Status) {
		if err := r.Status().Update(ctx, &workerDeploy); err != nil {
			if apierrors.IsConflict(err) {
				return ctrl.Result{
					Requeue:      true,
					RequeueAfter: time.Second,
				}, nil
			}
			l.Error(err, "unable to update TemporalWorker status")
			return ctrl.Result{}, err
		}
	}

	return ctrl.Result{
		Requeue: true,
		// TODO(jlegrone): Consider increasing this value if the only thing we need to check for is unreachable versions.
		RequeueAfter: 10 * time.Second,
		// For demo purposes only!
		//RequeueAfter: 1 * time.Second,
	}, nil
}

// migrateFromDeprecatedTWD checks for a TemporalWorkerDeployment stub with the
// same name/namespace as wd. If one exists and has not yet been migrated, it
// transfers ownership of child Deployments and WorkerResourceTemplates from the
// deprecated TWD to wd, then labels the TWD as migrated.
func (r *WorkerDeploymentReconciler) migrateFromDeprecatedTWD(ctx context.Context, l logr.Logger, wd *temporaliov1alpha1.WorkerDeployment) error {
	var twd temporaliov1alpha1.TemporalWorkerDeployment
	if err := r.Get(ctx, types.NamespacedName{Name: wd.Name, Namespace: wd.Namespace}, &twd); err != nil {
		if apierrors.IsNotFound(err) {
			return nil // no deprecated TWD, nothing to migrate
		}
		return err
	}
	if twd.Labels[deprecatedTWDMigratedLabel] == "true" {
		return nil // already migrated
	}

	l.Info("migrating ownership from deprecated TemporalWorkerDeployment")

	wdRef := metav1.OwnerReference{
		APIVersion:         temporaliov1alpha1.GroupVersion.String(),
		Kind:               "WorkerDeployment",
		Name:               wd.Name,
		UID:                wd.UID,
		Controller:         ptr(true),
		BlockOwnerDeletion: ptr(true),
	}

	// Patch ownerRefs on child Deployments owned by the deprecated TWD.
	var allDeploys appsv1.DeploymentList
	if err := r.List(ctx, &allDeploys, client.InNamespace(wd.Namespace)); err != nil {
		return err
	}
	for i := range allDeploys.Items {
		dep := &allDeploys.Items[i]
		if !hasTWDOwner(dep.OwnerReferences, twd.UID) {
			continue
		}
		patch := client.MergeFrom(dep.DeepCopy())
		dep.OwnerReferences = replaceOwnerRef(dep.OwnerReferences, twd.UID, wdRef)
		if err := r.Patch(ctx, dep, patch); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("patching Deployment %s ownerRef: %w", dep.Name, err)
		}
	}

	// Patch ownerRefs on WorkerResourceTemplates.
	var wrtList temporaliov1alpha1.WorkerResourceTemplateList
	if err := r.List(ctx, &wrtList, client.InNamespace(wd.Namespace)); err != nil {
		return err
	}
	for i := range wrtList.Items {
		wrt := &wrtList.Items[i]
		if !hasTWDOwner(wrt.OwnerReferences, twd.UID) {
			continue
		}
		patch := client.MergeFrom(wrt.DeepCopy())
		wrt.OwnerReferences = replaceOwnerRef(wrt.OwnerReferences, twd.UID, wdRef)
		if err := r.Patch(ctx, wrt, patch); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("patching WorkerResourceTemplate %s ownerRef: %w", wrt.Name, err)
		}
	}

	// Label the deprecated TWD as migrated.
	twdPatch := client.MergeFrom(twd.DeepCopy())
	if twd.Labels == nil {
		twd.Labels = make(map[string]string)
	}
	twd.Labels[deprecatedTWDMigratedLabel] = "true"
	if err := r.Patch(ctx, &twd, twdPatch); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("labelling deprecated TemporalWorkerDeployment as migrated: %w", err)
	}

	l.Info("migration from deprecated TemporalWorkerDeployment complete")
	return nil
}

func hasTWDOwner(refs []metav1.OwnerReference, uid types.UID) bool {
	for _, r := range refs {
		if r.UID == uid {
			return true
		}
	}
	return false
}

func replaceOwnerRef(refs []metav1.OwnerReference, oldUID types.UID, newRef metav1.OwnerReference) []metav1.OwnerReference {
	out := make([]metav1.OwnerReference, len(refs))
	copy(out, refs)
	for i, r := range out {
		if r.UID == oldUID {
			out[i] = newRef
		}
	}
	return out
}

func ptr[T any](v T) *T { return &v }

// markWRTsWDNotFound sets Ready=False/WDNotFound on all WorkerResourceTemplates that reference
// a WorkerDeployment that could not be found. This covers the case where the WRT is
// created before the WD exists, or where the WD was deleted before the controller set an owner
// reference on the WRT (which would otherwise cause Kubernetes GC to delete the WRT).
// Returns an error if the List or any status update fails so the caller can requeue.
func (r *WorkerDeploymentReconciler) markWRTsWDNotFound(ctx context.Context, wd types.NamespacedName) error {
	l := log.FromContext(ctx)
	var wrtList temporaliov1alpha1.WorkerResourceTemplateList
	if err := r.List(ctx, &wrtList,
		client.InNamespace(wd.Namespace),
		client.MatchingFields{wrtWorkerRefKey: wd.Name},
	); err != nil {
		return fmt.Errorf("list WorkerResourceTemplates referencing missing WorkerDeployment %q: %w", wd.Name, err)
	}
	var errs []error
	for i := range wrtList.Items {
		wrt := &wrtList.Items[i]
		meta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
			Type:               temporaliov1alpha1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             temporaliov1alpha1.ReasonWRTWDNotFound,
			Message:            fmt.Sprintf("WorkerDeployment %q not found", wd.Name),
			ObservedGeneration: wrt.Generation,
		})
		// Reconciling, not Stalled: a WRT that references a WorkerDeployment which does
		// not exist yet is an expected, self-resolving state during creation ordering.
		// Reporting Failed here would abort any install that applies the WRT before the WD.
		meta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
			Type:               temporaliov1alpha1.ConditionStalled,
			Status:             metav1.ConditionFalse,
			Reason:             temporaliov1alpha1.ReasonWRTWDNotFound,
			Message:            fmt.Sprintf("WorkerDeployment %q not found", wd.Name),
			ObservedGeneration: wrt.Generation,
		})
		meta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
			Type:               temporaliov1alpha1.ConditionReconciling,
			Status:             metav1.ConditionTrue,
			Reason:             temporaliov1alpha1.ReasonWRTWDNotFound,
			Message:            fmt.Sprintf("WorkerDeployment %q not found", wd.Name),
			ObservedGeneration: wrt.Generation,
		})
		wrt.Status.ObservedGeneration = wrt.Generation
		if err := r.Status().Update(ctx, wrt); err != nil {
			l.Error(err, "unable to update WorkerResourceTemplate status for missing WorkerDeployment",
				"WorkerResourceTemplate", wrt.Name, "WorkerDeployment", wd.Name)
			errs = append(errs, fmt.Errorf("update status for WorkerResourceTemplate %s/%s: %w", wrt.Namespace, wrt.Name, err))
		}
	}
	return errors.Join(errs...)
}

// handleDeletion cleans up Temporal server-side deployment versioning data when
// a WorkerDeployment CRD is deleted. This prevents stale build ID routing
// from blocking unversioned workers on the same task queue.
//
// The cleanup sequence:
//  1. Clear the ramping version (must happen first to avoid a split-traffic window)
//  2. Set the current version to "unversioned" (empty BuildID) so new tasks route to unversioned workers
//  3. Delete the k8s deployments so their pods stop polling
//  4. Delete all registered versions (with SkipDrainage since the WD is being removed entirely)
//  5. Delete the deployment record itself once all versions are gone
func (r *WorkerDeploymentReconciler) handleDeletion(
	ctx context.Context,
	l logr.Logger,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
) (retErr error) {
	// Resolve Connection. Once the WD has reconciled, the Connection exists because we
	// hold a finalizer on it, but a WD that never reconciled may reference one that
	// was never created.
	connSpec, _, err := r.getConnectionByRef(ctx, workerDeploy.Spec.WorkerOptions.ConnectionRef, workerDeploy.Namespace)
	if err != nil {
		err = fmt.Errorf("unable to fetch Connection: %w", err)
		if apierrors.IsNotFound(err) {
			return r.skipCleanupIfNoTemporalState(ctx, l, workerDeploy, err)
		}
		return err
	}
	connection := temporaliov1alpha1.Connection{Spec: connSpec}

	temporalClient, clientPoolKey, err := r.TemporalClientPool.GetClient(ctx,
		connection.Spec,
		workerDeploy.Spec.WorkerOptions.TemporalNamespace,
		workerDeploy.Namespace,
		r.Config.GetControllerIdentity(),
	)
	if err != nil {
		return r.skipCleanupIfNoTemporalState(ctx, l, workerDeploy, fmt.Errorf("unable to create TemporalClient: %w", err))
	}

	// Evict cached SDK clients on failures that indicate the cached client may
	// no longer be usable. Domain responses such as NotFound are handled as
	// success below and should not churn otherwise healthy clients.
	defer func() {
		if shouldEvictClient(retErr) {
			r.TemporalClientPool.EvictClient(clientPoolKey)
		}
	}()

	workerDeploymentName := k8s.ComputeWorkerDeploymentName(workerDeploy)
	deploymentHandler := temporalClient.WorkerDeploymentClient().GetHandle(workerDeploymentName)

	// Describe the deployment to get current state
	resp, err := deploymentHandler.Describe(ctx, sdkclient.WorkerDeploymentDescribeOptions{})
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			l.Info("Worker Deployment not found on Temporal server, nothing to clean up")
			return nil
		}
		return fmt.Errorf("unable to describe worker deployment: %w", err)
	}

	// Record that Temporal holds state for this WD before any step below removes the Deployments,
	// so a retry that cannot reach Temporal does not mistake the WD for one that never created any.
	if _, marked := workerDeploy.Annotations[temporalCleanupStartedAnnotation]; !marked {
		patch := client.MergeFrom(workerDeploy.DeepCopy())
		if workerDeploy.Annotations == nil {
			workerDeploy.Annotations = map[string]string{}
		}
		workerDeploy.Annotations[temporalCleanupStartedAnnotation] = "true"
		if err := r.Patch(ctx, workerDeploy, patch); err != nil {
			return fmt.Errorf("unable to mark Temporal cleanup as started: %w", err)
		}
	}

	routingConfig := resp.Info.RoutingConfig

	// Step 1: Clear the ramping version first. This must happen before setting
	// current to unversioned to avoid a window where traffic is split between
	// unversioned workers and the ramping version.
	if routingConfig.RampingVersion != nil {
		l.Info("Clearing ramping version", "buildID", routingConfig.RampingVersion.BuildID)
		if _, err := deploymentHandler.SetRampingVersion(ctx, sdkclient.WorkerDeploymentSetRampingVersionOptions{
			BuildID:    "",
			Percentage: 0,
			Identity:   r.Config.GetControllerIdentity(),
		}); err != nil {
			return fmt.Errorf("unable to clear ramping version: %w", err)
		}
		l.Info("Successfully cleared ramping version")

		// Re-describe to get a fresh ConflictToken after the ramping change.
		resp, err = deploymentHandler.Describe(ctx, sdkclient.WorkerDeploymentDescribeOptions{})
		if err != nil {
			return fmt.Errorf("unable to re-describe worker deployment after clearing ramping version: %w", err)
		}
	} else {
		l.Info("No ramping version set, skipping clear ramping version")
	}

	// Step 2: Set current version to unversioned (empty BuildID) so tasks route to unversioned workers.
	// This is the critical step that unblocks task dispatch.
	if routingConfig.CurrentVersion != nil {
		l.Info("Setting current version to unversioned", "previousBuildID", routingConfig.CurrentVersion.BuildID)
		if _, err := deploymentHandler.SetCurrentVersion(ctx, sdkclient.WorkerDeploymentSetCurrentVersionOptions{
			BuildID:                 "", // empty = unversioned
			ConflictToken:           resp.ConflictToken,
			Identity:                r.Config.GetControllerIdentity(),
			IgnoreMissingTaskQueues: true,
		}); err != nil {
			return fmt.Errorf("unable to set current version to unversioned: %w", err)
		}
		l.Info("Successfully set current version to unversioned")
	} else {
		l.Info("No current version set, skipping unversioned redirect")
	}

	// Step 3: Delete the k8s deployments so their pods stop polling. DeleteVersion is
	// rejected while a version still has active pollers.
	k8sState, err := k8s.GetDeploymentState(
		ctx,
		r.Client,
		workerDeploy.Namespace,
		workerDeploy.Name,
		workerDeploymentName)
	if err != nil {
		return fmt.Errorf("unable to list k8s deployments during deletion of worker deployment: %w", err)
	}
	for _, d := range k8sState.DeploymentsByTime {
		l.Info("Deleting k8s worker deployment during cleanup", "deployment", d.Name)
		if err := r.Delete(ctx, d); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("unable to delete k8s deployment %s during deletion of worker deployment (will retry): %w", d.Name, err)
		}
	}

	// Step 4: Delete every registered version. SkipDrainage lets DeleteVersion succeed on
	// versions that are still draining, which is acceptable here since the whole WD is
	// going away. If any version fails to delete, return an error so the reconciler requeues.
	// Pollers linger in the server's cache for matching.PollerHistoryTTL (dynamic config,
	// 5m by default) after the pods terminate, so a later attempt succeeds.
	for _, version := range resp.Info.VersionSummaries {
		buildID := version.Version.BuildID
		l.Info("Deleting worker deployment version", "buildID", buildID)
		if _, err := deploymentHandler.DeleteVersion(ctx, sdkclient.WorkerDeploymentDeleteVersionOptions{
			BuildID:      buildID,
			SkipDrainage: true,
			Identity:     r.Config.GetControllerIdentity(),
		}); err != nil {
			return fmt.Errorf("unable to delete version %s (will retry): %w", buildID, err)
		}
	}

	// Step 5: Delete the worker deployment itself. This only succeeds if all versions are gone.
	l.Info("Attempting to delete worker deployment from Temporal server", "name", workerDeploymentName)
	if _, err := temporalClient.WorkerDeploymentClient().Delete(ctx, sdkclient.WorkerDeploymentDeleteOptions{
		Name:     workerDeploymentName,
		Identity: r.Config.GetControllerIdentity(),
	}); err != nil {
		return fmt.Errorf("unable to delete worker deployment %s (will retry): %w", workerDeploymentName, err)
	}

	return nil
}

// skipCleanupIfNoTemporalState decides what handleDeletion does when it cannot reach Temporal,
// because the Connection is missing or no client can be created for it. If the WD never created
// any Temporal state, there is nothing to clean up, so it returns nil and the finalizer is
// released; otherwise it returns cause, so the deletion is retried. This keeps a WD whose
// Connection can never be resolved from being stuck Terminating.
//
// The WD counts as having created no Temporal state only when all of these hold:
//   - no earlier deletion attempt found state in Temporal (temporalCleanupStartedAnnotation);
//     that attempt removes the Deployments before it deletes the Temporal versions, so a retry
//     would otherwise find none;
//   - the status shows the controller never reconciled it: a successful reconcile records the
//     observed connection and the target version, and the conflict token and versions once it
//     sees the worker deployment in Temporal;
//   - it owns no Deployments, since its workers only run in those.
func (r *WorkerDeploymentReconciler) skipCleanupIfNoTemporalState(
	ctx context.Context,
	l logr.Logger,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	cause error,
) error {
	if _, started := workerDeploy.Annotations[temporalCleanupStartedAnnotation]; started {
		return cause
	}
	status := workerDeploy.Status
	if status.ObservedConnectionRef != nil || status.TargetVersion.BuildID != "" || len(status.VersionConflictToken) > 0 ||
		status.CurrentVersion != nil || len(status.DeprecatedVersions) > 0 {
		return cause
	}
	var owned appsv1.DeploymentList
	if err := r.List(ctx, &owned,
		client.InNamespace(workerDeploy.Namespace),
		client.MatchingFields{k8s.DeployOwnerKey: workerDeploy.Name},
	); err != nil {
		return errors.Join(cause, fmt.Errorf("unable to list k8s deployments: %w", err))
	}
	if len(owned.Items) > 0 {
		return cause
	}
	l.Info("Skipping Temporal cleanup: this WorkerDeployment never reconciled, so it created no Temporal state",
		"error", cause.Error())
	r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, "TemporalCleanupSkipped",
		"Releasing the finalizer without Temporal cleanup: this WorkerDeployment never reconciled, so it created no Temporal state (%v)", cause)
	return nil
}

// setCondition sets the given condition and reports whether it actually changed
// (differed in Status/Reason/Message/ObservedGeneration from what was already set).
func (r *WorkerDeploymentReconciler) setCondition(
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	conditionType string,
	status metav1.ConditionStatus,
	reason, message string,
) bool {
	return meta.SetStatusCondition(&workerDeploy.Status.Conditions, metav1.Condition{
		Type:               conditionType,
		Status:             status,
		ObservedGeneration: workerDeploy.Generation,
		Reason:             reason,
		Message:            message,
	})
}

// syncConditions sets Ready and Progressing based on the current rollout state.
// It must be called at the end of a successful reconcile (no errors) so that
// Progressing/Ready reflect the latest Temporal version status.
func (r *WorkerDeploymentReconciler) syncConditions(
	twd *temporaliov1alpha1.WorkerDeployment,
	temporalState *temporal.TemporalWorkerState,
) {
	// Deprecated: set ConnectionHealthy=True on all successful reconciles for v1.3.x compat.
	r.setCondition(twd, temporaliov1alpha1.ConditionConnectionHealthy, //nolint:staticcheck // backward compat
		metav1.ConditionTrue, temporaliov1alpha1.ReasonConnectionHealthy, //nolint:staticcheck // backward compat
		"Connection is healthy and auth secret is resolved")

	// Reaching this point means the reconcile completed without a blocking error,
	// so nothing is stalled whatever stage the rollout is at. Set above the switch
	// rather than in each arm for the same reason ConnectionHealthy is: the value does
	// not vary by rollout state, and repeating it per arm invites one arm to drift.
	//
	// SetStatusCondition only upserts, so a Stalled=True from an earlier blocked reconcile
	// stays until something sets it False.
	r.setCondition(twd, temporaliov1alpha1.ConditionStalled,
		metav1.ConditionFalse, temporaliov1alpha1.ReasonReconcileSucceeded,
		"Reconcile succeeded")

	switch twd.Status.TargetVersion.Status {
	case temporaliov1alpha1.VersionStatusCurrent:
		// Rollout itself has completed — Ready stays True regardless of poller
		// presence. Poller presence is surfaced on ConditionProgressing instead,
		// mirroring the existing ReasonWaitingForPollers (Progressing=True) /
		// ReasonActivePollers (Progressing=False) pair.
		r.setCondition(twd, temporaliov1alpha1.ConditionReady,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonRolloutComplete,
			fmt.Sprintf("Rollout complete for buildID %s", twd.Status.TargetVersion.BuildID))

		r.setCondition(twd, temporaliov1alpha1.ConditionProgressing,
			metav1.ConditionFalse, temporaliov1alpha1.ReasonRolloutComplete,
			fmt.Sprintf("Target version %s is current", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionReconciling,
			metav1.ConditionFalse, temporaliov1alpha1.ReasonRolloutComplete,
			fmt.Sprintf("Target version %s is current", twd.Status.TargetVersion.BuildID))

		r.setConditionProgressingForCurrent(twd, temporalState)

		// Deprecated: set RolloutComplete=True for v1.3.x compat. This deliberately
		// mirrors rollout completion only, not poller presence, matching its
		// pre-existing (Kubernetes-readiness-only) semantics for v1.3.x compat
		// consumers.
		r.setCondition(twd, temporaliov1alpha1.ConditionRolloutComplete, //nolint:staticcheck // backward compat
			metav1.ConditionTrue, temporaliov1alpha1.ReasonRolloutComplete,
			fmt.Sprintf("Rollout complete for buildID %s", twd.Status.TargetVersion.BuildID))
	case temporaliov1alpha1.VersionStatusRamping:
		r.setCondition(twd, temporaliov1alpha1.ConditionReady,
			metav1.ConditionFalse, temporaliov1alpha1.ReasonRamping,
			fmt.Sprintf("Target version %s is ramping", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionProgressing,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonRamping,
			fmt.Sprintf("Target version %s is receiving a percentage of new workflows", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionReconciling,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonRamping,
			fmt.Sprintf("Target version %s is receiving a percentage of new workflows", twd.Status.TargetVersion.BuildID))
	case temporaliov1alpha1.VersionStatusInactive:
		if pending := pendingTargetGroups(twd); len(pending) > 0 {
			msg := fmt.Sprintf("Target version %s is registered but these groups are not available yet: %s",
				twd.Status.TargetVersion.BuildID, strings.Join(pending, ", "))
			r.setCondition(twd, temporaliov1alpha1.ConditionReady,
				metav1.ConditionFalse, temporaliov1alpha1.ReasonWaitingForPollers, msg)
			r.setCondition(twd, temporaliov1alpha1.ConditionProgressing,
				metav1.ConditionTrue, temporaliov1alpha1.ReasonWaitingForPollers, msg)
			r.setCondition(twd, temporaliov1alpha1.ConditionReconciling,
				metav1.ConditionTrue, temporaliov1alpha1.ReasonWaitingForPollers, msg)
			break
		}
		r.setCondition(twd, temporaliov1alpha1.ConditionReady,
			metav1.ConditionFalse, temporaliov1alpha1.ReasonWaitingForPromotion,
			fmt.Sprintf("Target version %s is registered but not yet promoted", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionProgressing,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonWaitingForPromotion,
			fmt.Sprintf("Target version %s is waiting for promotion to current", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionReconciling,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonWaitingForPromotion,
			fmt.Sprintf("Target version %s is waiting for promotion to current", twd.Status.TargetVersion.BuildID))
	default: // NotRegistered or unset: workers have not started polling yet
		r.setCondition(twd, temporaliov1alpha1.ConditionReady,
			metav1.ConditionFalse, temporaliov1alpha1.ReasonWaitingForPollers,
			fmt.Sprintf("Target version %s is not yet registered with Temporal", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionProgressing,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonWaitingForPollers,
			fmt.Sprintf("Waiting for workers with buildID %s to start polling", twd.Status.TargetVersion.BuildID))
		r.setCondition(twd, temporaliov1alpha1.ConditionReconciling,
			metav1.ConditionTrue, temporaliov1alpha1.ReasonWaitingForPollers,
			fmt.Sprintf("Waiting for workers with buildID %s to start polling", twd.Status.TargetVersion.BuildID))
	}
}

// stalledReasons are the blocking reasons reported through the kstatus Stalled
// condition, which makes kstatus report Failed and lets Argo Rollouts and Helm --wait
// fail fast instead of waiting out their timeout. Reasons absent from this set are
// treated as transient: the controller keeps retrying and kstatus keeps reporting
// InProgress, exactly as it did before this condition existed.
//
// A reason belongs here only when it is decidable from information already in hand.
// Both entries below are settled by the spec the user just applied plus how the
// controller was deployed; nothing arriving later can change the answer, so calling
// them terminal can never be wrong.
//
// Everything else is deliberately excluded, in two groups:
//
//   - Waiting on another object to exist — ReasonConnectionNotFound (a Connection) and
//     ReasonAuthSecretInvalid (a Secret, which this reason also covers when simply
//     absent). Applying a WorkerDeployment alongside its Connection and credentials in
//     one release gives no ordering guarantee, so a missing reference can be a normal
//     few-second gap rather than a mistake. Reporting Failed there would abort a deploy
//     that was about to succeed, and a false failure costs more than a slow one.
//     Distinguishing a real typo would need a grace period — report Stalled only once
//     the reference has been missing for a while — which lastTransitionTime already
//     makes measurable. Until then these keep pre-existing behaviour.
//
//   - Transient infrastructure failures — ReasonTemporalClientCreationFailed and
//     ReasonTemporalStateFetchFailed (server unreachable or rate limited; the
//     ResourceExhausted paths requeue after 30s) and ReasonPlanGenerationFailed /
//     ReasonPlanExecutionFailed (retried with backoff). Marking these Stalled would
//     abort a deploy that is merely being throttled.
//
// WorkerResourceTemplate makes the same call for the same reason: a WRT whose
// WorkerDeployment does not exist yet reports Reconciling, not Stalled. See
// markWRTsWDNotFound.
var stalledReasons = map[string]bool{
	temporaliov1alpha1.ReasonInvalidSpec:                  true,
	temporaliov1alpha1.ReasonClusterConnectionUnsupported: true,
}

// pendingTargetGroups returns the spec's groups that the target version does not have
// available yet, or nil when the target is healthy or has no groups.
func pendingTargetGroups(twd *temporaliov1alpha1.WorkerDeployment) []string {
	if !twd.Spec.HasWorkerGroups() || twd.Status.TargetVersion.HealthySince != nil {
		return nil
	}
	available := make(map[string]bool, len(twd.Status.TargetVersion.WorkerGroups))
	for _, group := range twd.Status.TargetVersion.WorkerGroups {
		available[group.Name] = group.HealthySince != nil
	}
	var pending []string
	for _, group := range twd.Spec.WorkerGroupNames() {
		if !available[group] {
			pending = append(pending, group)
		}
	}
	return pending
}

// recordWarningAndSetBlocked emits a warning event, sets Progressing=False and Ready=False
// with the given reason, sets Stalled=True for reasons in stalledReasons, advances
// status.observedGeneration, and persists the status immediately. Called on all error paths
// that block reconciliation progress.
func (r *WorkerDeploymentReconciler) recordWarningAndSetBlocked(
	ctx context.Context,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	reason string,
	eventMessage string,
	conditionMessage string,
) {
	r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, reason, "%s", eventMessage)
	r.setCondition(workerDeploy, temporaliov1alpha1.ConditionProgressing, metav1.ConditionFalse, reason, conditionMessage)
	r.setCondition(workerDeploy, temporaliov1alpha1.ConditionReady, metav1.ConditionFalse, reason, conditionMessage)

	// Report terminal failures through the kstatus Stalled condition so consumers
	// (Argo Rollouts, Helm --wait) fail fast instead of waiting out their timeout.
	// Progressing=False alone cannot express this: kstatus does not read it.
	//
	// Both are always written, and exactly one of them is True. kstatus scans
	// status.conditions in array order and returns on the first match, so an object
	// carrying both as True would get a verdict that depends on which was inserted
	// first. Writing the other as False rather than removing it keeps every condition
	// this controller owns present on every object, whatever path produced it.
	if stalledReasons[reason] {
		r.setCondition(workerDeploy, temporaliov1alpha1.ConditionStalled, metav1.ConditionTrue, reason, conditionMessage)
		r.setCondition(workerDeploy, temporaliov1alpha1.ConditionReconciling, metav1.ConditionFalse, reason, conditionMessage)
	} else {
		// Transient failure: the controller is still retrying (with backoff, or an
		// explicit RequeueAfter for rate limits), so say so directly instead of
		// leaving kstatus to infer it from the Ready=False fallback.
		r.setCondition(workerDeploy, temporaliov1alpha1.ConditionStalled, metav1.ConditionFalse, reason, conditionMessage)
		r.setCondition(workerDeploy, temporaliov1alpha1.ConditionReconciling, metav1.ConditionTrue, reason, conditionMessage)
	}

	// Record that this generation was observed even though it could not be
	// reconciled: the controller has seen this spec and reached a verdict on it.
	// Without this, status.observedGeneration lags metadata.generation on every
	// error path that returns before generateStatus, and kstatus returns
	// InProgress from its generation check before it ever reads the conditions
	// set above.
	workerDeploy.Status.ObservedGeneration = workerDeploy.Generation

	// Deprecated: set ConnectionHealthy=False for v1.3.x compat, but only for
	// reasons that actually indicate connection/auth issues. Plan generation and execution
	// failures are unrelated to connection health and should not trigger this condition.
	switch reason {
	case temporaliov1alpha1.ReasonConnectionNotFound,
		temporaliov1alpha1.ReasonClusterConnectionUnsupported,
		temporaliov1alpha1.ReasonAuthSecretInvalid,
		temporaliov1alpha1.ReasonTemporalClientCreationFailed,
		temporaliov1alpha1.ReasonTemporalStateFetchFailed:
		r.setCondition(workerDeploy, temporaliov1alpha1.ConditionConnectionHealthy, metav1.ConditionFalse, reason, conditionMessage) //nolint:staticcheck // backward compat
	}
	_ = r.Status().Update(ctx, workerDeploy)
}

// SetupWithManager sets up the controller with the Manager.
func (r *WorkerDeploymentReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &appsv1.Deployment{}, deployOwnerKey, func(rawObj client.Object) []string {
		// grab the job object, extract the owner...
		deploy := rawObj.(*appsv1.Deployment)
		owner := metav1.GetControllerOf(deploy)

		if owner == nil {
			return nil
		}
		// ...make sure it's a WorkerDeployment...
		// TODO(jlegrone): double check apiGVStr has the correct value
		if owner.APIVersion != apiGVStr || owner.Kind != "WorkerDeployment" {
			return nil
		}

		// ...and if so, return it
		return []string{owner.Name}
	}); err != nil {
		return err
	}

	// Index WorkerResourceTemplate by EffectiveWorkerDeploymentName() for efficient listing.
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &temporaliov1alpha1.WorkerResourceTemplate{}, wrtWorkerRefKey, func(rawObj client.Object) []string {
		wrt, ok := rawObj.(*temporaliov1alpha1.WorkerResourceTemplate)
		if !ok {
			mgr.GetLogger().Error(errors.New("error indexing WorkerResourceTemplates"), "could not convert raw object", rawObj)
			return nil
		}
		return []string{wrt.Spec.EffectiveWorkerDeploymentName()}
	}); err != nil {
		return err
	}

	// Auto-detect the deprecated kind unless explicitly disabled; resolving the flag
	// here skips both the watch and the migration when it is absent.
	if !r.Config.DisableDeprecatedTWD {
		if !DeprecatedKindServed(mgr, &temporaliov1alpha1.TemporalWorkerDeployment{}) {
			r.Config.DisableDeprecatedTWD = true
			mgr.GetLogger().Info("skipping deprecated watch: kind not served by the cluster",
				"groupKind", "TemporalWorkerDeployment.temporal.io")
		}
	}

	recoverPanic := !r.Config.DisableRecoverPanic
	builder := ctrl.NewControllerManagedBy(mgr).
		For(&temporaliov1alpha1.WorkerDeployment{}).
		Owns(&appsv1.Deployment{}).
		Watches(&temporaliov1alpha1.Connection{}, handler.EnqueueRequestsFromMapFunc(r.findTWDsUsingConnection)).
		Watches(&temporaliov1alpha1.WorkerResourceTemplate{}, handler.EnqueueRequestsFromMapFunc(r.reconcileRequestForWRT))
	if !r.Config.DisableClusterConnections {
		builder = builder.Watches(&temporaliov1alpha1.ClusterConnection{}, handler.EnqueueRequestsFromMapFunc(r.findTWDsUsingClusterConnection))
	}
	if !r.Config.DisableDeprecatedTWD {
		// Watch deprecated TemporalWorkerDeployments so that any modification to an existing TWD
		// (e.g. a status update before migration completes) triggers a reconcile of the matching WD
		// and causes migrateFromDeprecatedTWD to run.
		builder = builder.Watches(&temporaliov1alpha1.TemporalWorkerDeployment{}, handler.EnqueueRequestsFromMapFunc(func(_ context.Context, obj client.Object) []reconcile.Request {
			return []reconcile.Request{{NamespacedName: types.NamespacedName{Name: obj.GetName(), Namespace: obj.GetNamespace()}}}
		}))
	}
	return builder.
		WithOptions(controller.Options{
			MaxConcurrentReconciles: 100,
			RecoverPanic:            &recoverPanic,
		}).
		Complete(r)
}

// reconcileRequestForWRT returns a reconcile.Request to reconcile the TWD associated with the
// supplied WRT.
func (r *WorkerDeploymentReconciler) reconcileRequestForWRT(ctx context.Context, wrt client.Object) []reconcile.Request {
	wrtObj, ok := wrt.(*temporaliov1alpha1.WorkerResourceTemplate)
	if !ok {
		return nil
	}
	return []reconcile.Request{
		{
			NamespacedName: types.NamespacedName{
				Name:      wrtObj.Spec.EffectiveWorkerDeploymentName(),
				Namespace: wrt.GetNamespace(),
			},
		},
	}
}

func (r *WorkerDeploymentReconciler) findTWDsUsingConnection(ctx context.Context, tc client.Object) []reconcile.Request {
	var requests []reconcile.Request

	// Find all TWDs in same namespace that reference this TC
	var twds temporaliov1alpha1.WorkerDeploymentList
	if err := r.List(ctx, &twds, client.InNamespace(tc.GetNamespace())); err != nil {
		return requests
	}

	// Filter to ones using this connection
	for _, twd := range twds.Items {
		ref := twd.Spec.WorkerOptions.ConnectionRef
		// Only namespaced Connection refs are driven by this (Connection) watch.
		if !ref.IsCluster() && ref.ResolvedName() == tc.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      twd.Name,
					Namespace: twd.Namespace,
				},
			})
		}
	}

	return requests
}

// Note: findTWDsUsingClusterConnection performs a cluster-wide list and O(n) scan of WorkerDeployments
// for each ClusterConnection event. This is expected to be acceptable while
// the number of Workerdeployments isn't large, but may increase the controller load
// as the number of workerdeployments grow.
func (r *WorkerDeploymentReconciler) findTWDsUsingClusterConnection(
	ctx context.Context,
	cc client.Object,
) []reconcile.Request {
	var requests []reconcile.Request
	var twds temporaliov1alpha1.WorkerDeploymentList
	if err := r.List(ctx, &twds); err != nil {
		return requests
	}
	for _, twd := range twds.Items {
		ref := twd.Spec.WorkerOptions.ConnectionRef
		if ref.IsCluster() && ref.ResolvedName() == cc.GetName() {
			requests = append(requests, reconcile.Request{
				NamespacedName: types.NamespacedName{
					Name:      twd.Name,
					Namespace: twd.Namespace,
				},
			})
		}
	}
	return requests
}

func isAccessDeniedErr(err error) bool {
	var permDenied *serviceerror.PermissionDenied
	if errors.As(err, &permDenied) {
		return true
	}
	return grpcstatus.Code(err) == codes.Unauthenticated
}

func shouldEvictClient(err error) bool {
	if err == nil {
		return false
	}
	if isAccessDeniedErr(err) {
		return true
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var unavailable *serviceerror.Unavailable
	return errors.As(err, &unavailable)
}
