// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/defaults"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/planner"
	"github.com/temporalio/temporal-worker-controller/pkg/controller/version"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/flowcontrol"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// executeK8sOperations executes the Kubernetes operations contained in the plan: creating,
// deleting, scaling, and updating Deployments, and deleting the rendered WRT resources of
// sunset, unselected, or orphaned build IDs. It returns the refs from p.DeleteWorkerResources whose
// delete was confirmed this cycle — the delete succeeded or the resource was already gone
// (NotFound). executePlan prunes the WRT status entries matching the returned refs; entries
// for unconfirmed deletes are retained so the planner re-derives and retries the delete on
// the next reconcile. Rendered-resource delete failures are logged rather than returned as
// errors, so the returned slice can be partial even when the error is nil.
func (r *WorkerDeploymentReconciler) executeK8sOperations(ctx context.Context, l logr.Logger, workerDeploy *temporaliov1alpha1.WorkerDeployment, p *plan) ([]planner.WorkerResourceRef, error) {
	// Create deployments
	for _, d := range p.CreateDeployments {
		l.Info("creating deployment", "deployment", d.Name)
		if err := r.Create(ctx, d); err != nil {
			l.Error(err, "unable to create deployment", "deployment", d.Name)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonDeploymentCreateFailed,
				"Failed to create Deployment %q: %v", d.Name, err)
			return nil, err
		}
	}

	// Delete deployments
	for _, d := range slices.Concat(p.DeleteDeployments, p.DeleteWorkerGroupDeployments) {
		l.Info("deleting deployment", "deployment", d.Name)
		if err := r.Delete(ctx, d); err != nil {
			l.Error(err, "unable to delete deployment", "deployment", d.Name)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonDeploymentDeleteFailed,
				"Failed to delete Deployment %q: %v", d.Name, err)
			return nil, err
		}
	}

	// Delete rendered WRT resources whose versioned Deployment is being sunset, whose
	// version status the WRT no longer selects, or whose WRT status entry is orphaned
	// (its build ID has no versioned Deployment anymore).
	// Rendered resources are owned by the WRT (not the Deployment), so k8s GC does not
	// clean them up when the Deployment is deleted; the controller does it here instead.
	// Errors are logged and skipped: the WRT status entry for the build ID is only pruned
	// after a confirmed delete (see executePlan), and the planner re-derives delete refs
	// from surviving entries, so a failed delete is retried on the next reconcile.
	var deletedWorkerResources []planner.WorkerResourceRef
	for _, res := range p.DeleteWorkerResources {
		obj := &unstructured.Unstructured{}
		gv, err := schema.ParseGroupVersion(res.APIVersion)
		if err != nil {
			l.Error(err, "unable to parse APIVersion for worker resource delete",
				"apiVersion", res.APIVersion, "kind", res.Kind, "name", res.Name)
			continue
		}
		obj.SetGroupVersionKind(schema.GroupVersionKind{Group: gv.Group, Version: gv.Version, Kind: res.Kind})
		// Fetch the resource first and only delete it if the WRT controls it, so a same-named
		// resource the controller did not render is never deleted.
		// A NotFound result counts as a successful delete: the resource is confirmed gone.
		if err := r.Get(ctx, types.NamespacedName{Namespace: res.Namespace, Name: res.Name}, obj); err != nil {
			if apierrors.IsNotFound(err) {
				deletedWorkerResources = append(deletedWorkerResources, res)
			} else {
				l.Error(err, "unable to fetch rendered worker resource before delete",
					"apiVersion", res.APIVersion, "kind", res.Kind, "name", res.Name,
					"wrt", res.WRTName, "buildID", res.BuildID)
			}
			continue
		}
		if !controlledByWRT(obj, res) {
			// The resource is not this WRT's copy, so the copy the ref names is gone and its status
			// entry can be pruned. Some refs are planned again every cycle, so this is only logged
			// at debug verbosity.
			deletedWorkerResources = append(deletedWorkerResources, res)
			l.V(1).Info("skipping delete of a resource the WorkerResourceTemplate does not control",
				"apiVersion", res.APIVersion, "kind", res.Kind, "name", res.Name,
				"wrt", res.WRTName, "buildID", res.BuildID)
			continue
		}
		// The UID precondition makes sure the resource checked above is the one deleted.
		uid := obj.GetUID()
		if err := r.Delete(ctx, obj, client.Preconditions{UID: &uid}); client.IgnoreNotFound(err) != nil {
			l.Error(err, "unable to delete rendered worker resource",
				"apiVersion", res.APIVersion, "kind", res.Kind, "name", res.Name,
				"wrt", res.WRTName, "buildID", res.BuildID)
		} else {
			deletedWorkerResources = append(deletedWorkerResources, res)
			// Some copies are deleted in every cycle (see getDeleteWorkerResources), so
			// NotFound is the usual result and is not logged.
			if err == nil {
				l.Info("deleted rendered worker resource",
					"apiVersion", res.APIVersion, "kind", res.Kind, "name", res.Name,
					"wrt", res.WRTName, "buildID", res.BuildID)
			}
		}
	}

	// Scale deployments
	for d, replicas := range p.ScaleDeployments {
		buildID := buildIDForDeployment(workerDeploy, d)
		l.Info(
			"scaling deployment",
			"deployment", d.Name,
			"buildID", buildID,
			"replicas", replicas,
		)
		dep := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{
			Namespace:       d.Namespace,
			Name:            d.Name,
			ResourceVersion: d.ResourceVersion,
			UID:             d.UID,
		}}

		scale := &autoscalingv1.Scale{Spec: autoscalingv1.ScaleSpec{Replicas: int32(replicas)}}
		if err := r.Client.SubResource("scale").Update(ctx, dep, client.WithSubResourceBody(scale)); err != nil {
			l.Error(
				err,
				"unable to scale deployment",
				"deployment", d.Name,
				"buildID", buildID,
				"replicas", replicas,
			)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonDeploymentScaleFailed,
				"Failed to scale Deployment %q for Build ID %q to %d replicas: %v", d.Name, buildID, replicas, err)
			return deletedWorkerResources, fmt.Errorf("unable to scale deployment: %w", err)
		}
	}

	// Update deployments
	for _, d := range p.UpdateDeployments {
		// No point in updating a deleted Deployment...
		if containsDeployment(d, p.DeleteDeployments) || containsDeployment(d, p.DeleteWorkerGroupDeployments) {
			continue
		}
		l.Info("updating deployment", "deployment", d.Name, "namespace", d.Namespace)
		if err := r.Update(ctx, d); err != nil {
			l.Error(err, "unable to update deployment", "deployment", d)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonDeploymentUpdateFailed,
				"Failed to update Deployment %q: %v", d.Name, err)
			return deletedWorkerResources, fmt.Errorf("unable to update deployment: %w", err)
		}
	}

	return deletedWorkerResources, nil
}

func buildIDForDeployment(workerDeploy *temporaliov1alpha1.WorkerDeployment, deployment *corev1.ObjectReference) string {
	matches := func(versionDeployment *corev1.ObjectReference) bool {
		return versionDeployment != nil &&
			deployment != nil &&
			versionDeployment.Namespace == deployment.Namespace &&
			versionDeployment.Name == deployment.Name
	}

	matchesVersion := func(v temporaliov1alpha1.BaseWorkerDeploymentVersion) bool {
		if matches(v.Deployment) {
			return true
		}
		for _, group := range v.WorkerGroups {
			if matches(group.Deployment) {
				return true
			}
		}
		return false
	}

	if matchesVersion(workerDeploy.Status.TargetVersion.BaseWorkerDeploymentVersion) {
		return workerDeploy.Status.TargetVersion.BuildID
	}
	if workerDeploy.Status.CurrentVersion != nil && matchesVersion(workerDeploy.Status.CurrentVersion.BaseWorkerDeploymentVersion) {
		return workerDeploy.Status.CurrentVersion.BuildID
	}
	for _, version := range workerDeploy.Status.DeprecatedVersions {
		if version != nil && matchesVersion(version.BaseWorkerDeploymentVersion) {
			return version.BuildID
		}
	}
	return "unknown"
}

// containsDeployment returns true if the supplied Deployment is contained in
// the supplied slice of Deployments.
func containsDeployment(subject *appsv1.Deployment, search []*appsv1.Deployment) bool {
	for _, d := range search {
		if d.Name == subject.Name && d.Namespace == subject.Namespace {
			return true
		}
	}
	return false
}

func (r *WorkerDeploymentReconciler) startTestWorkflows(ctx context.Context, l logr.Logger, workerDeploy *temporaliov1alpha1.WorkerDeployment, temporalClient sdkclient.Client, p *plan) error {
	for _, wf := range p.startTestWorkflows {
		// Identify the gate workflow on every log line for this iteration, so the call
		// sites below only carry what differs between them. Declared per iteration, so
		// the payload fields added below never carry over to the next gate workflow.
		gl := l.WithValues(
			"workflowType", wf.workflowType,
			"taskQueue", wf.taskQueue,
			"buildID", wf.buildID,
		)

		// Log workflow start details
		if len(wf.input) > 0 {
			// Payload encoding is only meaningful when there is an input to encode, so
			// these fields are attached here rather than for every gate workflow. The
			// message type is omitted unless set, so gates that do not use one are not
			// annotated with a permanently empty field.
			gl = gl.WithValues("encoding", gateInputEncoding(wf))
			if wf.messageType != "" {
				gl = gl.WithValues("messageType", wf.messageType)
			}
			if wf.isInputSecret {
				// Don't log the actual input if it came from a Secret
				gl.Info("starting gate workflow",
					"inputBytes", len(wf.input),
					"inputSource", "SecretRef (contents hidden)",
				)
			} else {
				// For non-secret sources, parse JSON and extract keys
				var inputKeys []string
				if len(wf.input) > 0 {
					var jsonData map[string]interface{}
					if err := json.Unmarshal(wf.input, &jsonData); err == nil {
						for key := range jsonData {
							inputKeys = append(inputKeys, key)
						}
					}
				}

				// Log the input keys for non-secret sources (inline or ConfigMap)
				gl.Info("starting gate workflow",
					"inputBytes", len(wf.input),
					"inputKeys", inputKeys,
				)
			}
		} else {
			gl.Info("starting gate workflow", "inputBytes", 0)
		}
		opts := sdkclient.StartWorkflowOptions{
			ID:                       wf.workflowID,
			TaskQueue:                wf.taskQueue,
			WorkflowExecutionTimeout: time.Hour,
			WorkflowIDReusePolicy:    enumspb.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE,
			WorkflowIDConflictPolicy: enumspb.WORKFLOW_ID_CONFLICT_POLICY_FAIL,
			VersioningOverride: &sdkclient.PinnedVersioningOverride{
				Version: worker.WorkerDeploymentVersion{
					DeploymentName: p.WorkerDeploymentName,
					BuildID:        wf.buildID,
				},
			},
		}
		var err error
		if len(wf.input) > 0 {
			_, err = temporalClient.ExecuteWorkflow(ctx, opts, wf.workflowType, gateWorkflowArg(wf))
		} else {
			_, err = temporalClient.ExecuteWorkflow(ctx, opts, wf.workflowType)
		}
		if err != nil {
			l.Error(err, "unable to start test workflow execution", "workflowType", wf.workflowType, "buildID", wf.buildID, "taskQueue", wf.taskQueue)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonTestWorkflowStartFailed,
				"Failed to start gate workflow %q (buildID %s, taskQueue %s): %v", wf.workflowType, wf.buildID, wf.taskQueue, err)
			return fmt.Errorf("unable to start test workflow execution: %w", err)
		}
	}
	return nil
}

// gateWorkflowArg builds the first argument passed to a gate workflow.
// When no encoding is declared the input is sent as plain JSON.
//
// When an encoding is declared the input bytes are passed through untouched, labelled
// with that encoding. converter.NewRawValue tells the SDK to send the payload exactly
// as constructed instead of running the value through its own converters, so the
// encoding the user asked for is the one the worker sees. The worker then selects its
// decoder from that label.
//
// A message type is recorded only when the user supplied one. The key is omitted rather
// than set to an empty string, matching how the SDK builds payloads for non-protobuf
// values.
func gateWorkflowArg(wf startWorkflowConfig) interface{} {
	if wf.encoding == "" {
		return json.RawMessage(wf.input)
	}
	metadata := map[string][]byte{
		converter.MetadataEncoding: []byte(wf.encoding),
	}
	if wf.messageType != "" {
		metadata[converter.MetadataMessageType] = []byte(wf.messageType)
	}
	return converter.NewRawValue(&commonpb.Payload{
		Metadata: metadata,
		Data:     wf.input,
	})
}

// gateInputEncoding returns the encoding the payload will actually carry, so an unset
// encoding logs as the json/plain the controller falls back to rather than as empty.
func gateInputEncoding(wf startWorkflowConfig) string {
	if wf.encoding == "" {
		return string(temporaliov1alpha1.PayloadMetadataEncodingTypeJSON)
	}
	return wf.encoding
}

// getDeprecatedControllerIdentity is used for smooth identity reclamation when
// rolling forward to the new identity format. It returns the configured identity
// prefix, falling back to the built-in default when no prefix is configured.
func (r *WorkerDeploymentReconciler) getDeprecatedControllerIdentity() string {
	if identity := r.Config.ControllerIdentity; identity != "" {
		return identity
	}
	return defaults.DeprecatedDefaultControllerIdentity
}

func (r *WorkerDeploymentReconciler) shouldClaimManagerIdentity(vcfg *planner.VersionConfig) bool {
	existing := vcfg.ManagerIdentity
	if existing == "" {
		return true // unclaimed
	}

	// Handle Worker Deployments that were controller-managed before we
	// started recording the cluster-UID in the manager identity
	if existing == r.getDeprecatedControllerIdentity() {
		return true
	}
	return false
}

func (r *WorkerDeploymentReconciler) claimManagerIdentity(
	ctx context.Context,
	l logr.Logger,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	deploymentHandler sdkclient.WorkerDeploymentHandle,
	vcfg *planner.VersionConfig,
) error {
	identity := r.Config.GetControllerIdentity()
	if identity == "" {
		// Passing an empty identity to SetManagerIdentity clears the field on the
		// Worker Deployment, leaving it ownerless. Refuse rather than cause that.
		// This should never happen: controller.New validates the identity at
		// construction, and this guard only covers reconcilers constructed
		// directly without going through New.
		return errors.New("controller identity is not set; refusing to call SetManagerIdentity to avoid clearing the manager identity field")
	}
	resp, err := deploymentHandler.SetManagerIdentity(ctx, sdkclient.WorkerDeploymentSetManagerIdentityOptions{
		Self:          true,
		ConflictToken: vcfg.ConflictToken,
		Identity:      identity,
	})
	if err != nil {
		l.Error(err, "unable to claim manager identity")
		r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonManagerIdentityClaimFailed,
			"Failed to claim manager identity: %v", err)
		return err
	}
	l.Info("claimed manager identity", "identity", identity)
	// Use the updated conflict token for the subsequent routing config change.
	vcfg.ConflictToken = resp.ConflictToken
	return nil
}

func (r *WorkerDeploymentReconciler) updateVersionConfig(ctx context.Context, l logr.Logger, workerDeploy *temporaliov1alpha1.WorkerDeployment, deploymentHandler sdkclient.WorkerDeploymentHandle, p *plan) error {
	vcfg := p.UpdateVersionConfig
	if vcfg == nil {
		return nil
	}

	if r.shouldClaimManagerIdentity(vcfg) {
		if err := r.claimManagerIdentity(ctx, l, workerDeploy, deploymentHandler, vcfg); err != nil {
			return fmt.Errorf("unable to claim manager identity: %w", err)
		}
	}

	if vcfg.SetCurrent {
		l.Info("registering new current version", "buildID", vcfg.BuildID)
		if _, err := deploymentHandler.SetCurrentVersion(ctx, sdkclient.WorkerDeploymentSetCurrentVersionOptions{
			BuildID:       vcfg.BuildID,
			ConflictToken: vcfg.ConflictToken,
			Identity:      r.Config.GetControllerIdentity(),
		}); err != nil {
			l.Error(err, "unable to set current deployment version", "buildID", vcfg.BuildID)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonVersionPromotionFailed,
				"Failed to set buildID %q as current version: %v", vcfg.BuildID, err)
			return fmt.Errorf("unable to set current deployment version: %w", err)
		}
		// Update the in-memory status to reflect the promotion. The status was mapped
		// from Temporal state before plan execution, so it is stale at this point.
		// syncConditions (called at end of reconcile) derives Ready/Progressing from
		// TargetVersion.Status, so it must be current to avoid a one-cycle lag.
		workerDeploy.Status.TargetVersion.Status = temporaliov1alpha1.VersionStatusCurrent
	} else {
		if vcfg.RampPercentage > 0 {
			l.Info("applying ramp", "buildID", vcfg.BuildID, "percentage", vcfg.RampPercentage)
		} else {
			l.Info("deleting ramp", "buildID", vcfg.BuildID)
		}

		if _, err := deploymentHandler.SetRampingVersion(ctx, sdkclient.WorkerDeploymentSetRampingVersionOptions{
			BuildID:       vcfg.BuildID,
			Percentage:    float32(vcfg.RampPercentage),
			ConflictToken: vcfg.ConflictToken,
			Identity:      r.Config.GetControllerIdentity(),
		}); err != nil {
			l.Error(err, "unable to set ramping deployment version", "buildID", vcfg.BuildID, "percentage", vcfg.RampPercentage)
			r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonVersionPromotionFailed,
				"Failed to set buildID %q as ramping version (%d%%): %v", vcfg.BuildID, vcfg.RampPercentage, err)
			return fmt.Errorf("unable to set ramping deployment version: %w", err)
		}
		// Same reasoning as the SetCurrent path above: update the in-memory status
		// so syncConditions sees the correct state on this reconcile cycle.
		if vcfg.RampPercentage > 0 {
			workerDeploy.Status.TargetVersion.Status = temporaliov1alpha1.VersionStatusRamping
		}
		// When RampPercentage == 0 we are clearing a stale ramp on a different build ID
		// (see planner: "Reset ramp if needed"). The target version is already Current,
		// so no in-memory status update is needed here.
	}

	if _, err := deploymentHandler.UpdateVersionMetadata(ctx, sdkclient.WorkerDeploymentUpdateVersionMetadataOptions{
		Version: worker.WorkerDeploymentVersion{
			DeploymentName: p.WorkerDeploymentName,
			BuildID:        vcfg.BuildID,
		},
		MetadataUpdate: sdkclient.WorkerDeploymentMetadataUpdate{
			UpsertEntries: map[string]interface{}{
				IdentityMetadataKey: r.Config.GetControllerIdentity(),
				VersionMetadataKey:  version.GetControllerVersion(),
			},
		},
	}); err != nil { // would be cool to do this atomically with the update
		l.Error(err, "unable to update version metadata", "buildID", vcfg.BuildID)
		r.Recorder.Eventf(workerDeploy, corev1.EventTypeWarning, ReasonMetadataUpdateFailed,
			"Failed to update version metadata for buildID %q: %v", vcfg.BuildID, err)
		return fmt.Errorf("unable to update metadata after setting current deployment: %w", err)
	}

	return nil
}

// ensureWRTOwnerRefs patches any WRTs that are missing the owner reference to
// this TWD. Failures are logged but do not block the worker resource template
// apply step below — a WRT may have been deleted between plan generation and
// execution, and applying resources is more important than setting owner
// references.
func (r *WorkerDeploymentReconciler) ensureWRTOwnerRefs(
	ctx context.Context,
	l logr.Logger,
	p *plan,
) {
	for _, ownerPatch := range p.EnsureWRTOwnerRefs {
		if err := r.Patch(ctx, ownerPatch.Patched, client.MergeFrom(ownerPatch.Base)); err != nil {
			l.Error(err, "failed to patch WRT with controller reference",
				"namespace", ownerPatch.Patched.Namespace,
				"name", ownerPatch.Patched.Name,
			)
		}
	}
}

// executeWRTOperations handles the creation, patching and deletion of any
// WorkerResourceTemplates associated with the WorkerDeployment.
//
//nolint:revive // cyclomatic complexity acceptable given breadth of plan execution
func (r *WorkerDeploymentReconciler) executeWRTOperations(
	ctx context.Context,
	l logr.Logger,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	temporalClient sdkclient.Client,
	p *plan,
	deletedWorkerResources []planner.WorkerResourceRef,
) error {
	// Apply worker resource templates via Server-Side Apply.
	// Partial failure isolation: all resources are attempted even if some fail;
	// errors are collected and returned together.
	type wrtKey struct{ namespace, name string }
	type applyResult struct {
		buildID      string
		group        string
		resourceName string
		hash         string // rendered hash recorded on successful apply; "" on error
		err          error
		skipped      bool // true if the apply was skipped because the rendered hash is unchanged
		// renderFailed distinguishes a spec.template render failure from an SSA apply
		// failure. Render failures are always terminal as only a spec change can fix
		// them while apply failures are classified by API error kind.
		renderFailed bool
	}
	wrtResults := make(map[wrtKey][]applyResult)

	for _, apply := range p.ApplyWorkerResources {
		key := wrtKey{apply.WRTNamespace, apply.WRTName}

		// Render failure: record the error in status without attempting an SSA apply.
		if apply.RenderError != nil {
			l.Error(apply.RenderError, "skipping SSA apply due to render failure",
				"wrt", apply.WRTName,
				"buildID", apply.BuildID,
			)
			wrtResults[key] = append(wrtResults[key], applyResult{
				buildID:      apply.BuildID,
				group:        apply.WorkerGroup,
				err:          apply.RenderError,
				renderFailed: true,
			})
			continue
		}

		// Skip the SSA apply if the rendered object is identical to what was last
		// successfully applied. This avoids unnecessary API server load at scale
		// (hundreds of TWDs × hundreds of versions × multiple WRTs).
		// An empty RenderedHash means hashing failed; always apply in that case.
		if apply.RenderedHash != "" && apply.RenderedHash == apply.LastAppliedHash {
			wrtResults[key] = append(wrtResults[key], applyResult{
				buildID:      apply.BuildID,
				group:        apply.WorkerGroup,
				resourceName: apply.Resource.GetName(),
				hash:         apply.RenderedHash,
				skipped:      true,
			})
			continue
		}

		l.Info("applying rendered worker resource template",
			"name", apply.Resource.GetName(),
			"kind", apply.Resource.GetKind(),
			"fieldManager", k8s.FieldManager,
		)
		// client.Apply uses Server-Side Apply, which is a create-or-update operation:
		// if the resource does not yet exist the API server creates it; if it already
		// exists the API server merges only the fields owned by this field manager,
		// leaving fields owned by other managers (e.g. a user patching the resource
		// directly via kubectl) untouched.
		// Note: the HPA controller does not compete with SSA here — it only writes to
		// the status subresource (currentReplicas, desiredReplicas, conditions), which
		// is a separate API endpoint that SSA apply never touches.
		// client.ForceOwnership allows this field manager to claim any fields that were
		// previously owned by a different manager (e.g. after a field manager rename).
		applyErr := r.Client.Patch(
			ctx,
			apply.Resource,
			client.Apply,
			client.ForceOwnership,
			client.FieldOwner(k8s.FieldManager),
		)
		if applyErr != nil {
			l.Error(applyErr, "unable to apply rendered worker resource template",
				"name", apply.Resource.GetName(),
				"kind", apply.Resource.GetKind(),
			)
		}
		// Only record the hash on success so a transient error forces a retry next cycle.
		var appliedHash string
		if applyErr == nil {
			appliedHash = apply.RenderedHash
		}
		wrtResults[key] = append(wrtResults[key], applyResult{
			buildID:      apply.BuildID,
			group:        apply.WorkerGroup,
			resourceName: apply.Resource.GetName(),
			hash:         appliedHash,
			err:          applyErr,
		})
	}

	// Group confirmed rendered-resource deletions by WRT so the matching per-Build-ID
	// status entries can be pruned below. Pruning only after a confirmed delete keeps an
	// entry (and its LastAppliedHash) alive while the resource may still exist: the
	// surviving entry is what makes the planner re-derive the delete next cycle, and
	// pruning it on success is what allows a later redeploy of the same build ID to be
	// re-applied instead of being skipped against a stale hash.
	deletedCopies := make(map[wrtKey]map[k8s.WorkerResourceCopy]struct{})
	for _, ref := range deletedWorkerResources {
		if ref.WRTName == "" || ref.BuildID == "" {
			continue
		}
		key := wrtKey{ref.Namespace, ref.WRTName}
		if deletedCopies[key] == nil {
			deletedCopies[key] = make(map[k8s.WorkerResourceCopy]struct{})
		}
		deletedCopies[key][ref.Copy()] = struct{}{}
	}

	// Write per-Build-ID status back to each WRT that had an apply or a confirmed delete,
	// and to each WRT that renders no copy but has a status that is behind (see below).
	// Done after all applies so a single failed apply does not prevent status
	// updates for the other (WRT, Build ID) pairs.
	// If every result for a WRT was skipped (hash unchanged since last successful
	// apply) and none of its rendered resources were deleted, the status is already
	// correct — skip the status write entirely to avoid unnecessary resourceVersion bumps.
	statusKeys := make(map[wrtKey]struct{}, len(wrtResults)+len(deletedCopies)+len(p.WorkerResourceTemplates))
	for key := range wrtResults {
		statusKeys[key] = struct{}{}
	}
	for key := range deletedCopies {
		statusKeys[key] = struct{}{}
	}
	for i := range p.WorkerResourceTemplates {
		wrt := &p.WorkerResourceTemplates[i]
		statusKeys[wrtKey{wrt.Namespace, wrt.Name}] = struct{}{}
	}
	// A WRT that names a missing group, or still has WorkerGroupNotFound after the group came back,
	// may get no applies, so nothing else would rewrite its Ready condition.
	missingGroups := make(map[wrtKey][]string, len(p.WRTsWithMissingWorkerGroups))
	for name, groups := range p.WRTsWithMissingWorkerGroups {
		missingGroups[wrtKey{workerDeploy.Namespace, name}] = groups
	}
	staleGroup := make(map[wrtKey]bool, len(p.WRTsWithStaleWorkerGroupNotFound))
	for _, name := range p.WRTsWithStaleWorkerGroupNotFound {
		staleGroup[wrtKey{workerDeploy.Namespace, name}] = true
	}

	var applyErrs, statusErrs []error
	for key := range statusKeys {
		results := wrtResults[key]

		wrt := &temporaliov1alpha1.WorkerResourceTemplate{}
		if err := r.Get(ctx, types.NamespacedName{Namespace: key.namespace, Name: key.name}, wrt); err != nil {
			if client.IgnoreNotFound(err) != nil {
				statusErrs = append(statusErrs, fmt.Errorf("get WRT %s/%s for status update: %w", key.namespace, key.name, err))
			}
			continue
		}

		// Some copies are deleted in every cycle (see getDeleteWorkerResources), and a
		// NotFound delete is confirmed too. Only a delete that prunes a status entry
		// changes the status, so count only those.
		deleted := make(map[k8s.WorkerResourceCopy]struct{})
		for _, v := range wrt.Status.Versions {
			if _, ok := deletedCopies[key][k8s.WorkerResourceCopyOf(v)]; ok {
				deleted[k8s.WorkerResourceCopyOf(v)] = struct{}{}
			}
		}
		_, missingGroup := missingGroups[key]

		// While a versioned Deployment has an unknown version status, a WRT that selects
		// by status cannot tell whether it selects that version, and the copy it keeps of
		// the version may be out of date. So the WRT keeps the generation and conditions
		// of its last full evaluation, unless an apply fails.
		statusUnknown := p.UnknownVersionStatus && len(wrt.Spec.VersionStatuses) > 0

		allSkipped := true
		for _, res := range results {
			if !res.skipped {
				allSkipped = false
				break
			}
		}
		if len(results) == 0 && len(deleted) == 0 && !missingGroup {
			// The WRT renders no copy this cycle. Record its generation and Ready
			// condition when they are behind or Ready is not True, for example after
			// markWRTsWDNotFound ran before the WorkerDeployment existed, or after its
			// group was missing. Otherwise kstatus reports the WRT InProgress until a
			// copy is rendered.
			ready := apimeta.FindStatusCondition(wrt.Status.Conditions, temporaliov1alpha1.ConditionReady)
			upToDate := wrt.Status.ObservedGeneration == wrt.Generation &&
				ready != nil && ready.ObservedGeneration == wrt.Generation && ready.Status == metav1.ConditionTrue
			if statusUnknown || upToDate {
				continue
			}
		} else if allSkipped && len(deleted) == 0 && !missingGroup && !staleGroup[key] {
			// Every apply was a no-op and nothing was deleted, so the per-Build-ID
			// status and conditions are already correct. The one thing that can still
			// be stale is status.observedGeneration.
			//
			// metadata.generation tracks any semantic change to the spec, while the
			// skip decision above is made on a hash of the rendered output. Those two
			// can come apart. Switching spec.temporalWorkerDeploymentRef to
			// spec.workerDeploymentRef with the same name is such a case: the webhook
			// permits it (only the effective name is immutable) and it is step 4 of the
			// CRD rename migration, but rendering does not depend on which ref field
			// was used, so the hash is unchanged, every apply is skipped and no status
			// write happens. A stale observedGeneration would make kstatus report
			// InProgress forever.
			//
			// The WRT was already fetched from the informer cache above, and the write
			// only happens when something has actually changed.
			if wrt.Status.ObservedGeneration != wrt.Generation && !statusUnknown {
				wrt.Status.ObservedGeneration = wrt.Generation
				if err := r.Status().Update(ctx, wrt); err != nil {
					statusErrs = append(statusErrs, fmt.Errorf("refresh observedGeneration for WRT %s/%s: %w", key.namespace, key.name, err))
				}
			}
			continue
		}

		// Build the new per-copy version list.
		// For copies whose apply was skipped (rendered hash unchanged), we copy the
		// existing status entry verbatim — the stored LastAppliedHash and
		// LastTransitionTime must not be overwritten with a no-op entry.
		existingByCopy := make(map[k8s.WorkerResourceCopy]temporaliov1alpha1.WorkerResourceTemplateVersionStatus, len(wrt.Status.Versions))
		for _, v := range wrt.Status.Versions {
			existingByCopy[k8s.WorkerResourceCopyOf(v)] = v
		}

		versions := make([]temporaliov1alpha1.WorkerResourceTemplateVersionStatus, 0, len(results))
		coveredByApply := make(map[k8s.WorkerResourceCopy]struct{}, len(results))
		anyFailed := false
		anyTerminal := false
		for _, result := range results {
			c := k8s.WorkerResourceCopy{BuildID: result.buildID, WorkerGroup: cmp.Or(result.group, temporaliov1alpha1.DefaultWorkerGroupName)}
			coveredByApply[c] = struct{}{}
			if result.skipped {
				if existing, ok := existingByCopy[c]; ok {
					versions = append(versions, existing)
				}
				continue
			}
			var applyErr string
			var appliedGeneration int64
			if result.err != nil {
				applyErrs = append(applyErrs, result.err)
				applyErr = result.err.Error()
				anyFailed = true
				if isTerminalWorkerResourceError(result.err, result.renderFailed) {
					anyTerminal = true
				}
				// 0 means "unset" / "not yet successfully applied at current generation".
				// Failure Message and LastTransitionTime are still recorded below.
				appliedGeneration = 0
			} else {
				appliedGeneration = wrt.Generation
			}
			versions = append(versions, k8s.WorkerResourceTemplateVersionStatusForBuildID(
				result.buildID, result.group, result.resourceName, appliedGeneration, result.hash, applyErr,
			))
		}

		// Carry over existing entries not covered by this cycle's applies, pruning the
		// ones whose rendered resource delete was confirmed above. Entries that were
		// neither applied nor confirmed-deleted (e.g. the resource delete failed this
		// cycle) are retained so the planner keeps retrying the delete.
		for _, v := range wrt.Status.Versions {
			if _, ok := coveredByApply[k8s.WorkerResourceCopyOf(v)]; ok {
				continue
			}
			if _, ok := deleted[k8s.WorkerResourceCopyOf(v)]; ok {
				continue
			}
			versions = append(versions, v)
		}

		var condChanged bool
		if anyFailed || !statusUnknown || missingGroup {
			// Compute the top-level Ready condition.
			// True:  all active Build IDs applied at the current generation (or already current —
			//        skipped ones carry a non-zero LastAppliedGeneration from their last successful apply).
			// False: one or more apply calls failed this cycle, or the WRT's group is missing.
			condStatus := metav1.ConditionTrue
			condReason := temporaliov1alpha1.ReasonWRTAllVersionsApplied
			condMessage := ""
			switch {
			case missingGroup:
				condStatus = metav1.ConditionFalse
				condReason = temporaliov1alpha1.ReasonWRTWorkerGroupNotFound
				quoted := make([]string, 0, len(missingGroups[key]))
				for _, group := range missingGroups[key] {
					quoted = append(quoted, strconv.Quote(group))
				}
				condMessage = fmt.Sprintf("WorkerDeployment %q has no group %s", workerDeploy.Name, strings.Join(quoted, ", "))
			case anyFailed:
				condStatus = metav1.ConditionFalse
				condReason = temporaliov1alpha1.ReasonWRTApplyFailed
				// Use the first apply error as the condition message; full per-version details
				// are available in status.versions[*].applyError.
				for _, result := range results {
					if result.err != nil {
						condMessage = result.err.Error()
						break
					}
				}
			}
			condChanged = apimeta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
				Type:               temporaliov1alpha1.ConditionReady,
				Status:             condStatus,
				Reason:             condReason,
				Message:            condMessage,
				ObservedGeneration: wrt.Generation,
			})

			// Translate the same outcome into the kstatus abnormal-true conditions, so
			// Argo Rollouts and Helm --wait can tell a template that will never apply from
			// one that is still being retried. Ready=False alone reads as InProgress to
			// kstatus, which is why a bad template used to hang a deploy until timeout.
			//
			// Both are always written, and at most one of them is True. kstatus scans
			// status.conditions in array order and returns on the first match, so an object
			// carrying both as True would get a verdict decided by insertion order.
			// Writing the inactive one as False rather than removing it keeps every
			// condition this controller owns present on every object.
			//
			// A missing group is Reconciling, not Stalled, for the same reason a missing
			// WorkerDeployment is: the group may be added to the WorkerDeployment later.
			stalledStatus, reconcilingStatus := metav1.ConditionFalse, metav1.ConditionFalse
			switch {
			case anyTerminal:
				stalledStatus = metav1.ConditionTrue
			case anyFailed, missingGroup:
				reconcilingStatus = metav1.ConditionTrue
			}
			condChanged = apimeta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
				Type:               temporaliov1alpha1.ConditionStalled,
				Status:             stalledStatus,
				Reason:             condReason,
				Message:            condMessage,
				ObservedGeneration: wrt.Generation,
			}) || condChanged
			condChanged = apimeta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
				Type:               temporaliov1alpha1.ConditionReconciling,
				Status:             reconcilingStatus,
				Reason:             condReason,
				Message:            condMessage,
				ObservedGeneration: wrt.Generation,
			}) || condChanged

			// Record that this generation was processed, whatever the outcome. kstatus
			// checks this before it looks at any condition, so leaving it behind would
			// mask both of the conditions set above.
			if wrt.Status.ObservedGeneration != wrt.Generation {
				wrt.Status.ObservedGeneration = wrt.Generation
				condChanged = true
			}
		}
		// A WRT with a missing group is visited every cycle, so write only when something changed.
		if allSkipped && len(deleted) == 0 && !condChanged {
			continue
		}

		// Sort the versions by BuildID and group for deterministic status output.
		slices.SortFunc(versions, func(a, b temporaliov1alpha1.WorkerResourceTemplateVersionStatus) int {
			return cmp.Or(strings.Compare(a.BuildID, b.BuildID), strings.Compare(a.WorkerGroup, b.WorkerGroup))
		})
		wrt.Status.Versions = versions
		if err := r.Status().Update(ctx, wrt); err != nil {
			statusErrs = append(statusErrs, fmt.Errorf("update status for WRT %s/%s: %w", key.namespace, key.name, err))
		}
	}

	return errors.Join(append(applyErrs, statusErrs...)...)
}

// pruneWRTStatusEntries removes the WRT status entries of the rendered resources in deleted,
// whose delete was confirmed, and leaves the rest of each WRT status unchanged.
func (r *WorkerDeploymentReconciler) pruneWRTStatusEntries(ctx context.Context, deleted []planner.WorkerResourceRef) error {
	copiesByWRT := make(map[types.NamespacedName]map[k8s.WorkerResourceCopy]struct{})
	for _, ref := range deleted {
		if ref.WRTName == "" || ref.BuildID == "" {
			continue
		}
		key := types.NamespacedName{Namespace: ref.Namespace, Name: ref.WRTName}
		if copiesByWRT[key] == nil {
			copiesByWRT[key] = make(map[k8s.WorkerResourceCopy]struct{})
		}
		copiesByWRT[key][ref.Copy()] = struct{}{}
	}

	var errs []error
	for key, copies := range copiesByWRT {
		wrt := &temporaliov1alpha1.WorkerResourceTemplate{}
		if err := r.Get(ctx, key, wrt); err != nil {
			errs = append(errs, fmt.Errorf("get WRT %s to prune status entries: %w", key, err))
			continue
		}
		n := len(wrt.Status.Versions)
		wrt.Status.Versions = slices.DeleteFunc(wrt.Status.Versions, func(v temporaliov1alpha1.WorkerResourceTemplateVersionStatus) bool {
			_, ok := copies[k8s.WorkerResourceCopyOf(v)]
			return ok
		})
		// Most confirmed deletes are NotFound for a copy that never had an entry.
		if len(wrt.Status.Versions) == n {
			continue
		}
		if err := r.Status().Update(ctx, wrt); err != nil {
			errs = append(errs, fmt.Errorf("prune status entries of WRT %s: %w", key, err))
		}
	}
	return errors.Join(errs...)
}

// isTerminalWorkerResourceError reports whether a WorkerResourceTemplate failure can
// only be resolved by a human changing something, and so should be surfaced through the
// kstatus Stalled condition (making kstatus report Failed) rather than left looking
// like work still in progress.
//
// renderFailed covers a spec.template that could not be rendered at all. This is always
// terminal, since only a spec change can fix it. For SSA apply failures only the API
// server's own outright rejections count: Invalid (the rendered object does not satisfy
// the target schema), Forbidden and Unauthorized (the controller lacks RBAC for the
// templated kind), BadRequest, and the media-type/method rejections.
//
// Everything else (Conflict, timeouts, TooManyRequests, transport errors) is retried
// on the next reconcile and deliberately keeps reporting InProgress, so a blip cannot
// abort a deploy. This mirrors the stalledReasons split in worker_controller.go.
func isTerminalWorkerResourceError(err error, renderFailed bool) bool {
	if err == nil {
		return false
	}
	if renderFailed {
		return true
	}
	return apierrors.IsInvalid(err) ||
		apierrors.IsForbidden(err) ||
		apierrors.IsUnauthorized(err) ||
		apierrors.IsBadRequest(err) ||
		apierrors.IsUnsupportedMediaType(err) ||
		apierrors.IsMethodNotSupported(err)
}

// deleteDeprecatedVersions prunes the Temporal server-side Worker Deployment Version
// record for each k8s Deployment in DeleteDeployments, before executeK8sOperations
// deletes them. It is mutated to remove the k8s Deployments that should not be
// deleted because their Temporal server-side WDV record could not be removed or
// because the k8s Deployment has no build ID label. The removed k8s deployments
// stay in the cluster so that a later reconcile retries the pruning.
//
// Because DeleteVersion does not check to see if there are open workflows using
// pinned execution for Inactive versions, we query the Temporal visibility service
// for open pinned workflows before deleting Inactive versions.
// Like Temporal drainage, visibility is eventually consistent: callers must stop
// sending new pinned overrides to a version being retired. This is not an atomic
// exclusion against concurrent workflow starts or override updates.
//
// The planner only adds a drained version to DeleteDeployments once it is
// EligibleForDeletion (see planner.getDeleteDeployments): drained past the sunset
// delays with no active worker pods. Deleting the Kubernetes Deployment alone would
// leave the server-side version registered forever — the only other cleanup path is
// the CRD-deletion finalizer, which never runs during a normal rollout. This is also
// the only point that can reliably prune it: a version's status entry only exists in
// status.DeprecatedVersions while its Deployment does (see state_mapper.go), so once
// the Deployment is gone there is no way to retry on a later reconcile. Left unpruned,
// these accumulate one per rollout and eventually hit the server's per-deployment
// version cap, after which every new build ID fails to register (#377) if the
// automated delete-oldest-drained-version-when-exceeding-version-limit
// behaviour of temporal server is not working properly
// (temporalio/temporal#10737).
//
// Build IDs are read off the in-memory Deployment objects, so this runs in the Temporal
// phase without reaching back into k8sState. NotRegistered Deployments are also carried
// in DeleteDeployments; they have no server-side version, so they skip DeleteVersion and
// are retained for deletion.
func (r *WorkerDeploymentReconciler) deleteDeprecatedVersions(
	ctx context.Context,
	l logr.Logger,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	depHandle sdkclient.WorkerDeploymentHandle,
	temporalClient sdkclient.Client,
	p *plan,
) {
	identity := r.Config.GetControllerIdentity()
	// A version's group Deployments are pruned together, after one DeleteVersion call.
	var buildIDs []string
	deploymentsByBuildID := make(map[string][]*appsv1.Deployment)
	for _, d := range p.DeleteDeployments {
		buildID, ok := d.GetLabels()[k8s.BuildIDLabel]
		if !ok {
			// No build ID means we cannot specify which version to prune. We should
			// never get here, but one way we could is, if someone stripped the build ID
			// label off the k8s Deployment. If they did, assume the cleanup is intentional
			// and leave the Deployment alone.
			l.Info("deployment has no build ID label, leaving the k8s Deployment alone", "deployment", d.Name)
			continue
		}
		if _, seen := deploymentsByBuildID[buildID]; !seen {
			buildIDs = append(buildIDs, buildID)
		}
		deploymentsByBuildID[buildID] = append(deploymentsByBuildID[buildID], d)
	}

	markedForDeletion := make([]*appsv1.Deployment, 0, len(p.DeleteDeployments))
	for _, buildID := range buildIDs {
		deployments := deploymentsByBuildID[buildID]
		if isVersionNotRegistered(workerDeploy, buildID) {
			markedForDeletion = append(markedForDeletion, deployments...)
			continue
		}
		backoffKey := k8s.ComputeWorkerDeploymentName(workerDeploy) + "/" + buildID
		if r.skipVersionDelete(backoffKey) {
			continue
		}
		if slices.ContainsFunc(workerDeploy.Status.DeprecatedVersions, func(v *temporaliov1alpha1.DeprecatedWorkerDeploymentVersion) bool {
			return v.BuildID == buildID && v.Status == temporaliov1alpha1.VersionStatusInactive
		}) {
			count, err := getOpenPinnedWorkflowExecutions(ctx, temporalClient, p.WorkerDeploymentName, buildID)
			if err != nil || count == nil {
				l.Info("could not confirm inactive version has no running pinned workflows, keeping its Deployment", "buildID", buildID, "error", err)
				continue
			}
			if count.Count != 0 {
				l.Info("inactive version has running pinned workflows, keeping its Deployment", "buildID", buildID, "count", count.Count)
				continue
			}
		}
		_, err := depHandle.DeleteVersion(
			ctx,
			sdkclient.WorkerDeploymentDeleteVersionOptions{
				BuildID:  buildID,
				Identity: identity,
			},
		)
		if err != nil {
			var notFound *serviceerror.NotFound
			if !errors.As(err, &notFound) {
				l.Info("could not delete worker deployment version, keeping its k8s Deployments to reconcile",
					"buildID", buildID, "error", err)
				r.noteVersionDeleteFailure(backoffKey)
				continue
			}
			l.Info("worker deployment version already deleted", "buildID", buildID)
		} else {
			l.Info("deleted deprecated worker deployment version", "buildID", buildID)
		}
		r.noteVersionDeleteSuccess(backoffKey)
		markedForDeletion = append(markedForDeletion, deployments...)
	}
	p.DeleteDeployments = markedForDeletion
}

const (
	// Visibility's TemporalWorkerDeploymentVersion holds either delimiter form.
	legacyDeploymentVersionDelimiter = "."
	deploymentVersionDelimiter       = ":"
)

// getDeploymentVersionStrings returns the legacy (dot) and current (colon) encodings of a
// deployment version, escaped for use inside a single-quoted visibility query literal.
func getDeploymentVersionStrings(deploymentName, buildID string) (legacy, current string) {
	escape := func(s string) string { return strings.ReplaceAll(s, "'", "''") }
	return escape(deploymentName + legacyDeploymentVersionDelimiter + buildID),
		escape(deploymentName + deploymentVersionDelimiter + buildID)
}

func getOpenPinnedWorkflowExecutions(
	ctx context.Context,
	temporalClient sdkclient.Client,
	deploymentName string,
	buildID string,
) (*workflowservice.CountWorkflowExecutionsResponse, error) {
	legacyVersion, version := getDeploymentVersionStrings(deploymentName, buildID)
	qs := fmt.Sprintf(
		"TemporalWorkerDeploymentVersion IN ('%s', '%s') "+
			"AND TemporalWorkflowVersioningBehavior = 'Pinned' "+
			"AND ExecutionStatus = 'Running'",
		legacyVersion, version,
	)
	req := &workflowservice.CountWorkflowExecutionsRequest{Query: qs}
	return temporalClient.CountWorkflow(ctx, req)
}

// versionDeleteBackoff returns the per-version DeleteVersion backoff.
func (r *WorkerDeploymentReconciler) versionDeleteBackoff() *flowcontrol.Backoff {
	r.deleteBackoffOnce.Do(func() {
		if r.deleteBackoff == nil {
			r.deleteBackoff = flowcontrol.NewBackOff(
				defaults.VersionDeleteBaseInterval,
				defaults.VersionDeleteMaxInterval,
			)
		}
	})
	return r.deleteBackoff
}

// skipVersionDelete is true while this version is still inside its DeleteVersion backoff window.
func (r *WorkerDeploymentReconciler) skipVersionDelete(key string) bool {
	b := r.versionDeleteBackoff()
	return b.IsInBackOffSinceUpdate(key, b.Clock.Now())
}

// noteVersionDeleteFailure records a DeleteVersion failure and doubles this version's delay.
func (r *WorkerDeploymentReconciler) noteVersionDeleteFailure(key string) {
	b := r.versionDeleteBackoff()
	b.Next(key, b.Clock.Now())
}

// noteVersionDeleteSuccess clears this version's DeleteVersion backoff so the next failure starts over.
func (r *WorkerDeploymentReconciler) noteVersionDeleteSuccess(key string) {
	r.versionDeleteBackoff().Reset(key)
}

// isVersionNotRegistered checks whether the Temporal server had no record of buildID when
// the status was generated.
func isVersionNotRegistered(workerDeploy *temporaliov1alpha1.WorkerDeployment, buildID string) bool {
	for _, v := range workerDeploy.Status.DeprecatedVersions {
		if v.BuildID == buildID {
			return v.Status == temporaliov1alpha1.VersionStatusNotRegistered
		}
	}
	return false
}

// executePlan performs all required operations in the generated plan.
func (r *WorkerDeploymentReconciler) executePlan(
	ctx context.Context,
	l logr.Logger,
	workerDeploy *temporaliov1alpha1.WorkerDeployment,
	temporalClient sdkclient.Client,
	p *plan,
) error {
	deploymentHandler := temporalClient.WorkerDeploymentClient().GetHandle(p.WorkerDeploymentName)

	// Prune the Temporal server-side version records before their k8s Deployments are
	// deleted, and narrow the plan to the versions the server confirmed gone. A Deployment
	// held back here keeps its version nominated for deletion, so a failed deletion is retried
	// on the next reconcile instead of orphaning the record; see deleteDeprecatedVersions.
	r.deleteDeprecatedVersions(ctx, l, workerDeploy, deploymentHandler, temporalClient, p)
	deletedWorkerResources, err := r.executeK8sOperations(ctx, l, workerDeploy, p)
	// On error, executeWRTOperations does not run, so prune the status entries of the copies
	// deleted above here. If the version of such a copy is selected again before a cycle
	// succeeds, its stale LastAppliedHash would skip the apply that recreates it.
	pruneOnError := func(err error) error {
		return errors.Join(err, r.pruneWRTStatusEntries(ctx, deletedWorkerResources))
	}
	if err != nil {
		return pruneOnError(err)
	}

	if err := r.startTestWorkflows(ctx, l, workerDeploy, temporalClient, p); err != nil {
		return pruneOnError(err)
	}

	if err := r.updateVersionConfig(ctx, l, workerDeploy, deploymentHandler, p); err != nil {
		return pruneOnError(err)
	}

	r.ensureWRTOwnerRefs(ctx, l, p)

	return r.executeWRTOperations(
		ctx, l, workerDeploy, temporalClient, p, deletedWorkerResources,
	)
}

// controlledByWRT reports whether obj's controller owner reference is the WorkerResourceTemplate
// that ref was planned for. Every resource the controller renders carries that reference.
func controlledByWRT(obj client.Object, ref planner.WorkerResourceRef) bool {
	owner := metav1.GetControllerOf(obj)
	return owner != nil &&
		owner.Kind == "WorkerResourceTemplate" &&
		owner.Name == ref.WRTName &&
		owner.UID == ref.WRTUID
}
