// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"context"
	"fmt"

	"github.com/go-logr/logr"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/planner"
	"github.com/temporalio/temporal-worker-controller/internal/temporal"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// plan holds the actions to execute during reconciliation
type plan struct {
	// Where to take actions
	TemporalNamespace    string
	WorkerDeploymentName string

	// Which actions to take
	DeleteDeployments []*appsv1.Deployment
	// DeleteWorkerGroupDeployments are Deployments of groups removed from the target version.
	// Deleting them never deletes the version in Temporal.
	DeleteWorkerGroupDeployments []*appsv1.Deployment
	CreateDeployments            []*appsv1.Deployment
	ScaleDeployments             map[*corev1.ObjectReference]uint32
	UpdateDeployments            []*appsv1.Deployment
	// BlockedReason explains a spec change the controller refuses to apply.
	BlockedReason string
	// Register new versions as current or with ramp
	UpdateVersionConfig *planner.VersionConfig

	// Start a workflow
	startTestWorkflows []startWorkflowConfig

	// WorkerResourceTemplates to apply via Server-Side Apply, one per (WRT × Build ID) pair.
	ApplyWorkerResources []planner.WorkerResourceApply

	// Rendered WRT resource copies to delete explicitly, on version sunset, for each live
	// build ID whose version status a WRT does not select, or as a retry for a previously
	// unconfirmed delete (derived from WRT status entries whose build ID has no
	// Deployment). Rendered resources are owned by the WRT (not the Deployment), so
	// they are not GC'd when the Deployment is deleted; the controller deletes them
	// here instead.
	DeleteWorkerResources []planner.WorkerResourceRef

	// WRTs that need a controller owner reference added, as (base, patched) pairs
	// ready for client.MergeFrom patching in executePlan.
	EnsureWRTOwnerRefs []planner.WRTOwnerRefPatch

	// WRTsWithMissingWorkerGroups maps WRTs that list a group no version has and the spec does not
	// declare to those groups.
	WRTsWithMissingWorkerGroups map[string][]string
	// WRTsWithStaleWorkerGroupNotFound names WRTs still marked WorkerGroupNotFound whose group is known again.
	WRTsWithStaleWorkerGroupNotFound []string

	// All WRTs that reference the WorkerDeployment, so executePlan can record the status
	// of a WRT that renders no copy this cycle.
	WorkerResourceTemplates []temporaliov1alpha1.WorkerResourceTemplate

	// See planner.Plan.UnknownVersionStatus.
	UnknownVersionStatus bool
}

// startWorkflowConfig defines a workflow to be started
type startWorkflowConfig struct {
	workflowType  string
	workflowID    string
	buildID       string
	taskQueue     string
	input         []byte
	isInputSecret bool // indicates if input should be treated as sensitive
	// encoding is the payload encoding to declare for input when starting the
	// workflow. Empty means the input is sent as plain JSON.
	encoding string
	// messageType is the fully-qualified protobuf message name to record alongside
	// input. Empty means no message type is declared.
	messageType string
}

// generatePlan creates a plan for the controller to execute
//
//nolint:revive // cognitive complexity acceptable given breadth of plan logic
func (r *WorkerDeploymentReconciler) generatePlan(
	ctx context.Context,
	l logr.Logger,
	w *temporaliov1alpha1.WorkerDeployment,
	connection temporaliov1alpha1.ConnectionSpec,
	temporalState *temporal.TemporalWorkerState,
) (*plan, error) {
	workerDeploymentName := k8s.ComputeWorkerDeploymentName(w)
	targetBuildID := k8s.ComputeBuildID(w)

	// Fetch Kubernetes deployment state
	k8sState, err := k8s.GetDeploymentState(
		ctx,
		r.Client,
		w.Namespace,
		w.Name,
		workerDeploymentName,
	)
	if err != nil {
		return nil, fmt.Errorf("unable to get Kubernetes deployment state: %w", err)
	}

	// Create a simple plan structure
	plan := &plan{
		TemporalNamespace:    w.Spec.WorkerOptions.TemporalNamespace,
		WorkerDeploymentName: workerDeploymentName,
		ScaleDeployments:     make(map[*corev1.ObjectReference]uint32),
	}

	rolloutStrategy := w.Spec.RolloutStrategy

	// Resolve gate input if gate is configured
	var gateInput []byte
	var isGateInputSecret bool
	if rolloutStrategy.Gate != nil {
		// Fetch ConfigMap or Secret data if needed
		var configMapData map[string]string
		var configMapBinaryData map[string][]byte
		var secretData map[string][]byte

		if rolloutStrategy.Gate.InputFrom != nil {
			if cmRef := rolloutStrategy.Gate.InputFrom.ConfigMapKeyRef; cmRef != nil {
				cm := &corev1.ConfigMap{}
				if err := r.Client.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: cmRef.Name}, cm); err != nil {
					return nil, fmt.Errorf("failed to get ConfigMap %s/%s: %w", w.Namespace, cmRef.Name, err)
				}
				configMapData = cm.Data
				configMapBinaryData = cm.BinaryData
			}
			if secRef := rolloutStrategy.Gate.InputFrom.SecretKeyRef; secRef != nil {
				sec := &corev1.Secret{}
				if err := r.Client.Get(ctx, types.NamespacedName{Namespace: w.Namespace, Name: secRef.Name}, sec); err != nil {
					return nil, fmt.Errorf("failed to get Secret %s/%s: %w", w.Namespace, secRef.Name, err)
				}
				secretData = sec.Data
			}
		}

		gateInput, isGateInputSecret, err = planner.ResolveGateInput(rolloutStrategy.Gate, w.Namespace, configMapData, configMapBinaryData, secretData)
		if err != nil {
			return nil, fmt.Errorf("unable to resolve gate input: %w", err)
		}
	}

	// Generate the plan using the planner package
	plannerConfig := &planner.Config{
		RolloutStrategy:                      rolloutStrategy,
		WRTHPAMatchLabelsStripTemporalPrefix: r.Config.WRTHPAMatchLabelsStripTemporalPrefix,
		WRTAllowedKinds:                      r.Config.WRTAllowedKinds,
	}

	// Fetch all WorkerResourceTemplates that reference this TWD so that the planner
	// can render one apply action per (WRT × active Build ID) pair.
	var wrtList temporaliov1alpha1.WorkerResourceTemplateList
	if err := r.List(ctx, &wrtList,
		client.InNamespace(w.Namespace),
		client.MatchingFields{wrtWorkerRefKey: w.Name},
	); err != nil {
		return nil, fmt.Errorf("unable to list WorkerResourceTemplates: %w", err)
	}

	planResult, err := planner.GeneratePlan(
		l,
		k8sState,
		&w.Status,
		&w.Spec,
		temporalState,
		connection,
		plannerConfig,
		workerDeploymentName,
		r.Config.MaxDeploymentVersionsIneligibleForDeletion,
		gateInput,
		isGateInputSecret,
		wrtList.Items,
		w.Name,
		w.UID,
	)
	if err != nil {
		return nil, fmt.Errorf("error generating plan: %w", err)
	}

	// Convert planner result to controller plan
	plan.DeleteDeployments = planResult.DeleteDeployments
	plan.DeleteWorkerGroupDeployments = planResult.DeleteWorkerGroupDeployments
	plan.ScaleDeployments = planResult.ScaleDeployments
	plan.UpdateDeployments = planResult.UpdateDeployments
	plan.BlockedReason = planResult.BlockedReason

	// Convert version config
	plan.UpdateVersionConfig = planResult.VersionConfig

	plan.ApplyWorkerResources = planResult.ApplyWorkerResources
	plan.DeleteWorkerResources = planResult.DeleteWorkerResources
	plan.EnsureWRTOwnerRefs = planResult.EnsureWRTOwnerRefs
	plan.WRTsWithMissingWorkerGroups = planResult.WRTsWithMissingWorkerGroups
	plan.WRTsWithStaleWorkerGroupNotFound = planResult.WRTsWithStaleWorkerGroupNotFound

	plan.WorkerResourceTemplates = wrtList.Items
	plan.UnknownVersionStatus = planResult.UnknownVersionStatus

	// Convert test workflows
	for _, wf := range planResult.TestWorkflows {
		plan.startTestWorkflows = append(plan.startTestWorkflows, startWorkflowConfig{
			workflowType:  wf.WorkflowType,
			workflowID:    wf.WorkflowID,
			buildID:       wf.BuildID,
			taskQueue:     wf.TaskQueue,
			input:         []byte(wf.GateInput),
			isInputSecret: wf.IsInputSecret,
			encoding:      wf.GateEncoding,
			messageType:   wf.GateMessageType,
		})
	}

	// Handle deployment creation if needed
	for _, group := range planResult.CreateDeploymentWorkerGroups {
		d, err := k8s.NewWorkerGroupDeploymentWithControllerRef(w, targetBuildID, group, connection, r.Scheme)
		if err != nil {
			return nil, err
		}
		plan.CreateDeployments = append(plan.CreateDeployments, d)
	}

	return plan, nil
}
