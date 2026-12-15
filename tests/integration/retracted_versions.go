//go:build integration

package integration

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/testhelpers"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	sdkclient "go.temporal.io/sdk/client"
	sdkworker "go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"go.temporal.io/server/common/worker_versioning"
	"go.temporal.io/server/temporaltest"
	appsv1 "k8s.io/api/apps/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// testRetractedVersion retracts a Draining version that has an open pinned workflow, then
// checks that the workflow was moved, terminated or left alone per the strategy, and that
// the version's Deployment and Temporal version were deleted.
func testRetractedVersion(t *testing.T, k8sClient client.Client, ts *temporaltest.TestServer, namespace string, strategy temporaliov1alpha1.OpenWorkflowStrategy) {
	ctx := context.Background()
	name := "retract-" + strings.ToLower(string(strategy))
	tc := testhelpers.NewTestCase().WithInput(testhelpers.NewWorkerDeploymentBuilder().
		WithManualStrategy().WithTargetTemplate("v1.0")).
		BuildWithValues(name, namespace, ts.GetDefaultNamespace())
	twd := tc.GetTWD()
	// Long sunset delays, so only the retraction can retire the version.
	twd.Spec.SunsetStrategy.ScaledownDelay = &metav1.Duration{Duration: time.Hour}
	twd.Spec.SunsetStrategy.DeleteDelay = &metav1.Duration{Duration: time.Hour}
	connection := &temporaliov1alpha1.Connection{
		ObjectMeta: metav1.ObjectMeta{Name: twd.Spec.WorkerOptions.ConnectionRef.Name, Namespace: namespace},
		Spec:       temporaliov1alpha1.ConnectionSpec{HostPort: ts.GetFrontendHostPort()},
	}
	if err := k8sClient.Create(ctx, connection); err != nil {
		t.Fatal(err)
	}
	if err := k8sClient.Create(ctx, twd); err != nil {
		t.Fatal(err)
	}
	deploymentName := k8s.ComputeWorkerDeploymentName(twd)
	buildIDv1 := k8s.ComputeBuildID(twd)
	keyV1 := types.NamespacedName{Namespace: namespace, Name: k8s.ComputeVersionedDeploymentName(twd.Name, buildIDv1)}
	var deploymentV1 appsv1.Deployment
	eventually(t, 30*time.Second, time.Second, func() error { return k8sClient.Get(ctx, keyV1, &deploymentV1) })

	w, stop, err := testhelpers.NewWorker(ctx, deploymentName, buildIDv1, name, ts.GetFrontendHostPort(), ts.GetDefaultNamespace(), true)
	if err != nil {
		t.Fatal(err)
	}
	stopV1 := sync.OnceFunc(stop)
	defer stopV1()
	w.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		return workflow.Await(ctx, func() bool { return false })
	}, workflow.RegisterOptions{Name: "retractedPinnedWorkflow"})
	if err := w.Start(); err != nil {
		t.Fatal(err)
	}
	setHealthyDeploymentStatus(t, ctx, k8sClient, deploymentV1)
	setCurrentVersion(t, ctx, ts, deploymentName, buildIDv1)
	// Version membership can reach matching after the deployment summary, so retry only that error.
	var run sdkclient.WorkflowRun
	eventually(t, 30*time.Second, time.Second, func() error {
		var startErr error
		run, startErr = ts.GetDefaultClient().ExecuteWorkflow(ctx, sdkclient.StartWorkflowOptions{
			ID:        name,
			TaskQueue: name,
			VersioningOverride: &sdkclient.PinnedVersioningOverride{
				Version: sdkworker.WorkerDeploymentVersion{DeploymentName: deploymentName, BuildID: buildIDv1},
			},
		}, "retractedPinnedWorkflow")
		if startErr != nil && !worker_versioning.IsPinnedVersionNotInTaskQueueError(startErr) {
			t.Fatal(startErr)
		}
		return startErr
	})
	defer func() { _ = ts.GetDefaultClient().TerminateWorkflow(ctx, run.GetID(), run.GetRunID(), "test cleanup") }()

	// Roll out v2, which leaves v1 Draining with the pinned workflow.
	key := types.NamespacedName{Name: twd.Name, Namespace: namespace}
	var buildIDv2 string
	updateWorkerDeployment(ctx, t, k8sClient, key, func(w *temporaliov1alpha1.WorkerDeployment) {
		w.Spec.Deployment.Template.Spec.Containers[0].Image = "v2.0"
		buildIDv2 = k8s.ComputeBuildID(w)
	})
	keyV2 := types.NamespacedName{Namespace: namespace, Name: k8s.ComputeVersionedDeploymentName(twd.Name, buildIDv2)}
	eventually(t, 30*time.Second, time.Second, func() error { return k8sClient.Get(ctx, keyV2, &appsv1.Deployment{}) })
	stopV2 := applyDeployment(t, ctx, k8sClient, keyV2.Name, namespace)
	defer handleStopFuncs(stopV2)
	setCurrentVersion(t, ctx, ts, deploymentName, buildIDv2)
	eventually(t, 60*time.Second, time.Second, func() error {
		var wd temporaliov1alpha1.WorkerDeployment
		if err := k8sClient.Get(ctx, key, &wd); err != nil {
			return err
		}
		for _, v := range wd.Status.DeprecatedVersions {
			if v.BuildID == buildIDv1 && v.Status == temporaliov1alpha1.VersionStatusDraining {
				return nil
			}
		}
		return fmt.Errorf("v1 is not yet Draining")
	})

	updateWorkerDeployment(ctx, t, k8sClient, key, func(w *temporaliov1alpha1.WorkerDeployment) {
		w.Spec.RetractedVersions = []temporaliov1alpha1.RetractedVersion{{
			BuildID:      buildIDv1,
			OpenWorkflow: temporaliov1alpha1.OpenWorkflowPolicy{Strategy: strategy},
		}}
	})
	// envtest runs no pods: once the controller scales v1 to zero, stop its worker and
	// report zero replicas, as the Deployment controller would.
	eventually(t, 60*time.Second, time.Second, func() error {
		if err := k8sClient.Get(ctx, keyV1, &deploymentV1); err != nil {
			return err
		}
		if *deploymentV1.Spec.Replicas != 0 {
			return fmt.Errorf("v1 Deployment has %d replicas", *deploymentV1.Spec.Replicas)
		}
		return nil
	})
	stopV1()
	scaleDeploymentToZero(t, ctx, k8sClient, keyV1.Name, namespace)

	handle := ts.GetDefaultClient().WorkerDeploymentClient().GetHandle(deploymentName)
	eventually(t, 90*time.Second, time.Second, func() error {
		if err := k8sClient.Get(ctx, keyV1, &deploymentV1); err == nil {
			return fmt.Errorf("v1 Deployment still exists")
		} else if client.IgnoreNotFound(err) != nil {
			return err
		}
		_, err := handle.DescribeVersion(ctx, sdkclient.WorkerDeploymentDescribeVersionOptions{BuildID: buildIDv1})
		var notFound *serviceerror.NotFound
		if !errors.As(err, &notFound) {
			return fmt.Errorf("expected v1 to be deleted from Temporal, got %v", err)
		}
		return nil
	})

	if err := k8sClient.Get(ctx, keyV2, &appsv1.Deployment{}); err != nil {
		t.Fatalf("v2 Deployment: %v", err)
	}
	if _, err := handle.DescribeVersion(ctx, sdkclient.WorkerDeploymentDescribeVersionOptions{BuildID: buildIDv2}); err != nil {
		t.Fatalf("v2 Temporal version: %v", err)
	}

	desc, err := ts.GetDefaultClient().DescribeWorkflowExecution(ctx, run.GetID(), run.GetRunID())
	if err != nil {
		t.Fatal(err)
	}
	info := desc.GetWorkflowExecutionInfo()
	pinnedTo := info.GetVersioningInfo().GetVersioningOverride().GetPinned().GetVersion().GetBuildId()
	switch strategy {
	case temporaliov1alpha1.OpenWorkflowMove:
		if info.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING || pinnedTo != buildIDv2 {
			t.Fatalf("expected the workflow running and pinned to v2, got %s pinned to %q", info.GetStatus(), pinnedTo)
		}
	case temporaliov1alpha1.OpenWorkflowTerminate:
		if info.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED {
			t.Fatalf("expected the workflow terminated, got %s", info.GetStatus())
		}
	default:
		if info.GetStatus() != enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING || pinnedTo != buildIDv1 {
			t.Fatalf("expected the workflow left running on v1, got %s pinned to %q", info.GetStatus(), pinnedTo)
		}
	}
}
