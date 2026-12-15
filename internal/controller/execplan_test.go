// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/defaults"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/planner"
	"github.com/temporalio/temporal-worker-controller/internal/temporal"
	"github.com/temporalio/temporal-worker-controller/pkg/controller/config"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/worker"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/flowcontrol"
	testingclock "k8s.io/utils/clock/testing"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// ─── WRT lifecycle test helpers ──────────────────────────────────────────────
//
// These tests drive the controller's own plan generation (generatePlan) and plan
// execution (executePlan) across multiple reconcile "cycles" against a fake client,
// asserting on the rendered WRT resources and the WRT status entries the cycles
// leave behind. They are regression tests for the version sunset / rollback
// lifecycle of WorkerResourceTemplate-rendered resources.

// makeExecplanTWD returns a TWD with a fixed UID suitable for driving generatePlan directly.
func makeExecplanTWD(name, namespace string) *temporaliov1alpha1.WorkerDeployment {
	twd := makeWD(name, namespace, "my-conn")
	twd.UID = types.UID("twd-uid-" + name)
	return twd
}

// makeVersionedDeployment builds the versioned Deployment the controller would create for
// the given build ID: deterministic name, build-id label, controller owner ref to the TWD,
// and the connection-spec hash annotation pre-set so plan generation does not schedule an
// update for it.
func makeVersionedDeployment(twd *temporaliov1alpha1.WorkerDeployment, buildID string, replicas int32, connection temporaliov1alpha1.ConnectionSpec) *appsv1.Deployment {
	isController := true
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      k8s.ComputeVersionedDeploymentName(twd.Name, buildID),
			Namespace: twd.Namespace,
			Labels:    map[string]string{k8s.BuildIDLabel: buildID},
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: temporaliov1alpha1.GroupVersion.String(),
				Kind:       "WorkerDeployment",
				Name:       twd.Name,
				UID:        twd.UID,
				Controller: &isController,
			}},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{k8s.BuildIDLabel: buildID}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{k8s.BuildIDLabel: buildID},
					Annotations: map[string]string{
						k8s.ConnectionSpecHashAnnotation: k8s.ComputeConnectionSpecHash(connection),
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "worker", Image: "temporal/worker:v1"}},
				},
			},
			Strategy: temporaliov1alpha1.DefaultDeploymentStrategy(),
		},
	}
}

// makeExecplanWRT builds a WRT (HPA template with scaleTargetRef auto-injection opted in)
// that references the TWD and already carries a controller owner reference to it, so that
// executePlan does not generate owner-ref patches during the test.
func makeExecplanWRT(name string, twd *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerResourceTemplate {
	hpaTemplate := map[string]interface{}{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{}, // opt in to auto-injection
			"minReplicas":    float64(1),
			"maxReplicas":    float64(5),
		},
	}
	raw, _ := json.Marshal(hpaTemplate)
	isController := true
	blockOwnerDeletion := true
	return &temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: twd.Namespace,
			UID:       types.UID("wrt-uid-" + name),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion:         temporaliov1alpha1.GroupVersion.String(),
				Kind:               "WorkerDeployment",
				Name:               twd.Name,
				UID:                twd.UID,
				Controller:         &isController,
				BlockOwnerDeletion: &blockOwnerDeletion,
			}},
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: twd.Name},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
}

// renderWRT renders the WRT for the given deployment/build the same way the planner does,
// returning the rendered object and its hash.
func renderWRT(t *testing.T, wrt *temporaliov1alpha1.WorkerResourceTemplate, dep *appsv1.Deployment, buildID, temporalNamespace string) (*unstructured.Unstructured, string) {
	t.Helper()
	rendered, err := k8s.RenderWorkerResourceTemplate(wrt, dep, buildID, temporalNamespace, false, []string{"HorizontalPodAutoscaler", "PodDisruptionBudget"})
	require.NoError(t, err)
	hash := k8s.ComputeRenderedObjectHash(rendered)
	require.NotEmpty(t, hash)
	return rendered, hash
}

// baseVersion builds a BaseWorkerDeploymentVersion pointing at the given Deployment.
func baseVersion(buildID string, dep *appsv1.Deployment, status temporaliov1alpha1.VersionStatus) temporaliov1alpha1.BaseWorkerDeploymentVersion {
	v := temporaliov1alpha1.BaseWorkerDeploymentVersion{
		BuildID: buildID,
		Status:  status,
	}
	if dep != nil {
		v.Deployment = k8s.NewObjectRef(dep)
	}
	return v
}

// runPlanCycle generates a plan from the given TWD status and executes it, simulating one
// reconcile cycle's k8s-side effects. Returns the generated plan so tests can assert on it.
func runPlanCycle(t *testing.T, r *WorkerDeploymentReconciler, twd *temporaliov1alpha1.WorkerDeployment, connection temporaliov1alpha1.ConnectionSpec, status temporaliov1alpha1.WorkerDeploymentStatus) *plan {
	t.Helper()
	return runPlanCycleWith(t, r, twd, connection, status, newStubTemporalClient(nil))
}

// runPlanCycleWith is runPlanCycle with control over the Temporal client that plan execution
// uses, for tests that assert on the server-side calls executePlan makes.
func runPlanCycleWith(t *testing.T, r *WorkerDeploymentReconciler, twd *temporaliov1alpha1.WorkerDeployment, connection temporaliov1alpha1.ConnectionSpec, status temporaliov1alpha1.WorkerDeploymentStatus, tc sdkclient.Client) *plan {
	t.Helper()
	ctx := context.Background()
	w := twd.DeepCopy()
	w.Status = status
	p, err := r.generatePlan(ctx, logr.Discard(), w, connection, &temporal.TemporalWorkerState{})
	require.NoError(t, err, "generatePlan failed")
	require.NoError(t, r.executePlan(ctx, logr.Discard(), w, tc, p), "executePlan failed")
	return p
}

// getRenderedHPA fetches a rendered HPA copy by name from the fake cluster.
func getRenderedHPA(r *WorkerDeploymentReconciler, namespace, name string) error {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("autoscaling/v2")
	obj.SetKind("HorizontalPodAutoscaler")
	return r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, obj)
}

// getWRTVersionStatuses fetches the WRT from the fake cluster and returns its status entries
// keyed by build ID.
func getWRTVersionStatuses(t *testing.T, r *WorkerDeploymentReconciler, namespace, name string) map[string]temporaliov1alpha1.WorkerResourceTemplateVersionStatus {
	t.Helper()
	wrt := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, wrt))
	byBuildID := make(map[string]temporaliov1alpha1.WorkerResourceTemplateVersionStatus, len(wrt.Status.Versions))
	for _, v := range wrt.Status.Versions {
		byBuildID[v.BuildID] = v
	}
	return byBuildID
}

// ─── Regression tests ────────────────────────────────────────────────────────

// TestExecutePlan_SunsetThenRedeploySameBuildID_ReappliesWorkerResource is a regression
// test for the rollback bug: sunsetting a version deletes its rendered WRT resource, but
// the WRT's per-build status entry (and its LastAppliedHash) survived, so redeploying the
// same build ID later (a rollback) rendered an identical object whose hash matched the
// stale entry — the SSA apply was skipped forever and the resource (e.g. a KEDA
// ScaledObject or HPA) was never recreated.
func TestExecutePlan_SunsetThenRedeploySameBuildID_ReappliesWorkerResource(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
		buildB    = "build-b"
	)
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 0, connection) // drained, scaled to zero
	depB := makeVersionedDeployment(twd, buildB, 1, connection) // current
	wrt := makeExecplanWRT("my-hpa", twd)

	// Render both versions' resources exactly like the planner will, and seed the WRT
	// status as if both were applied in earlier cycles.
	hpaA, hashA := renderWRT(t, wrt, depA, buildA, testTemporalNamespace)
	hpaB, hashB := renderWRT(t, wrt, depB, buildB, testTemporalNamespace)
	wrt.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
		k8s.WorkerResourceTemplateVersionStatusForBuildID(buildA, hpaA.GetName(), 1, hashA, ""),
		k8s.WorkerResourceTemplateVersionStatusForBuildID(buildB, hpaB.GetName(), 1, hashB, ""),
	}

	r, _ := newTestReconciler([]client.Object{twd, depA, depB, wrt, hpaA, hpaB})

	// ── Cycle 1: sunset build-a (drained past delays, scaled to zero) ──
	drainedSince := metav1.NewTime(time.Now().Add(-time.Hour))
	sunsetStatus := temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{
				BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusDrained),
				DrainedSince:                &drainedSince,
				EligibleForDeletion:         true,
			},
		},
	}
	p1 := runPlanCycle(t, r, twd, connection, sunsetStatus)
	require.Len(t, p1.DeleteDeployments, 1, "cycle 1 must delete the drained deployment")
	require.NotEmpty(t, p1.DeleteWorkerResources, "cycle 1 must delete the sunset version's rendered resource")

	// The deployment and its rendered resource are gone; the current version's copy remains.
	require.True(t, apierrors.IsNotFound(r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: depA.Name}, &appsv1.Deployment{})), "deployment for build-a should be deleted")
	require.True(t, apierrors.IsNotFound(getRenderedHPA(r, namespace, hpaA.GetName())), "rendered resource for build-a should be deleted at sunset")
	require.NoError(t, getRenderedHPA(r, namespace, hpaB.GetName()), "rendered resource for build-b must survive the sunset of build-a")

	// The WRT status entry for the sunset build must be pruned together with the resource;
	// a stale entry would poison a future redeploy of the same build ID with a hash skip.
	statuses := getWRTVersionStatuses(t, r, namespace, wrt.Name)
	require.NotContains(t, statuses, buildA, "WRT status entry for the sunset build must be pruned when its rendered resource is deleted")
	require.Contains(t, statuses, buildB, "WRT status entry for the live build must be retained")

	// ── Cycle 2: roll back to build-a (same build ID redeployed) ──
	depA2 := makeVersionedDeployment(twd, buildA, 1, connection)
	require.NoError(t, r.Create(context.Background(), depA2))
	rollbackStatus := temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildA, depA2, temporaliov1alpha1.VersionStatusInactive)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
	}
	p2 := runPlanCycle(t, r, twd, connection, rollbackStatus)
	require.Empty(t, p2.DeleteWorkerResources, "redeployed build must not have its rendered resource scheduled for deletion")

	// The rendered resource for build-a must exist again: this is the core regression.
	require.NoError(t, getRenderedHPA(r, namespace, hpaA.GetName()), "rendered resource for the redeployed build ID must be re-applied after a sunset")

	statuses = getWRTVersionStatuses(t, r, namespace, wrt.Name)
	entry, ok := statuses[buildA]
	require.True(t, ok, "WRT status must have an entry for the redeployed build")
	require.Equal(t, hashA, entry.LastAppliedHash, "re-applied entry must record the rendered hash")
}

// TestExecutePlan_WRTResourceDeleteFailure_RetriedNextCycle is a regression test for the
// mirror bug: when the rendered resource delete at sunset failed after the Deployment
// delete succeeded, nothing retried it — delete candidates were derived only from
// Deployments that still exist, so the rendered resource (e.g. a KEDA ScaledObject
// polling the Temporal API) was orphaned until the WRT itself was deleted.
func TestExecutePlan_WRTResourceDeleteFailure_RetriedNextCycle(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
		buildB    = "build-b"
	)
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 0, connection)
	depB := makeVersionedDeployment(twd, buildB, 1, connection)
	wrt := makeExecplanWRT("my-hpa", twd)

	hpaA, hashA := renderWRT(t, wrt, depA, buildA, testTemporalNamespace)
	hpaB, hashB := renderWRT(t, wrt, depB, buildB, testTemporalNamespace)
	wrt.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
		k8s.WorkerResourceTemplateVersionStatusForBuildID(buildA, hpaA.GetName(), 1, hashA, ""),
		k8s.WorkerResourceTemplateVersionStatusForBuildID(buildB, hpaB.GetName(), 1, hashB, ""),
	}

	// Fail deletes of rendered HPA copies while failHPADeletes is true; Deployment
	// deletes always succeed, reproducing "Deployment gone, rendered resource orphaned".
	failHPADeletes := true
	r, _ := newTestReconcilerWithInterceptors([]client.Object{twd, depA, depB, wrt, hpaA, hpaB}, interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if failHPADeletes && obj.GetObjectKind().GroupVersionKind().Kind == "HorizontalPodAutoscaler" {
				return errors.New("simulated transient delete failure")
			}
			return c.Delete(ctx, obj, opts...)
		},
	})

	// ── Cycle 1: sunset build-a; the rendered resource delete fails ──
	drainedSince := metav1.NewTime(time.Now().Add(-time.Hour))
	sunsetStatus := temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{
				BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusDrained),
				DrainedSince:                &drainedSince,
				EligibleForDeletion:         true,
			},
		},
	}
	p1 := runPlanCycle(t, r, twd, connection, sunsetStatus)
	require.NotEmpty(t, p1.DeleteWorkerResources, "cycle 1 must attempt to delete the sunset version's rendered resource")

	// Deployment is gone, but the rendered resource survived the failed delete.
	require.True(t, apierrors.IsNotFound(r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: depA.Name}, &appsv1.Deployment{})), "deployment for build-a should be deleted")
	require.NoError(t, getRenderedHPA(r, namespace, hpaA.GetName()), "rendered resource for build-a should still exist after the failed delete")

	// The status entry must NOT be pruned on a failed delete — it is what drives the retry.
	statuses := getWRTVersionStatuses(t, r, namespace, wrt.Name)
	require.Contains(t, statuses, buildA, "WRT status entry must be retained while its rendered resource still exists")

	// ── Cycle 2: no Deployment for build-a exists anymore; the delete must be retried ──
	failHPADeletes = false
	steadyStatus := temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
	}
	p2 := runPlanCycle(t, r, twd, connection, steadyStatus)
	require.NotEmpty(t, p2.DeleteWorkerResources, "delete of the orphaned rendered resource must be retried even though its Deployment no longer exists")

	require.True(t, apierrors.IsNotFound(getRenderedHPA(r, namespace, hpaA.GetName())), "orphaned rendered resource must be deleted on retry")

	statuses = getWRTVersionStatuses(t, r, namespace, wrt.Name)
	require.NotContains(t, statuses, buildA, "WRT status entry must be pruned once the rendered resource is deleted")
	require.Contains(t, statuses, buildB, "WRT status entry for the live build must be retained")
}

// TestExecutePlan_AllAppliesSkippedWithoutDeletes_SkipsStatusWrite guards the skip
// optimisation: when every apply for a WRT is a hash-skip and nothing was deleted,
// executePlan must not touch the WRT at all (no status write, no resourceVersion bump).
func TestExecutePlan_AllAppliesSkippedWithoutDeletes_SkipsStatusWrite(t *testing.T) {
	const (
		namespace = "default"
		buildB    = "build-b"
	)
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depB := makeVersionedDeployment(twd, buildB, 1, connection)
	wrt := makeExecplanWRT("my-hpa", twd)

	hpaB, hashB := renderWRT(t, wrt, depB, buildB, testTemporalNamespace)
	wrt.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
		k8s.WorkerResourceTemplateVersionStatusForBuildID(buildB, hpaB.GetName(), 1, hashB, ""),
	}

	r, _ := newTestReconciler([]client.Object{twd, depB, wrt, hpaB})

	before := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: wrt.Name}, before))

	steadyStatus := temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
	}
	p := runPlanCycle(t, r, twd, connection, steadyStatus)
	require.Len(t, p.ApplyWorkerResources, 1)
	require.Empty(t, p.DeleteWorkerResources)

	after := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: wrt.Name}, after))
	require.Equal(t, before.ResourceVersion, after.ResourceVersion, "no-op cycle must not write WRT status")
}

// TestExecutePlan_WRTWithNoCopy_RecordsStatus covers a WRT that selects no live version, so a
// cycle has no apply for it, only a delete of the copy it must not have, which is NotFound. Its
// observedGeneration and Ready condition must still catch up with a spec change, or kstatus
// reports it InProgress until a matching version appears. Once they are current, later cycles
// must not write the status again, although the NotFound delete repeats in each cycle.
func TestExecutePlan_WRTWithNoCopy_RecordsStatus(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
	)
	ctx := context.Background()
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 1, connection)
	wrt := makeExecplanWRT("draining-hpa", twd)
	wrt.Spec.VersionStatuses = []temporaliov1alpha1.VersionStatus{temporaliov1alpha1.VersionStatusDraining}
	wrt.Generation = 3
	wrt.Status.ObservedGeneration = 2

	r, _ := newTestReconciler([]client.Object{twd, depA, wrt})

	w := twd.DeepCopy()
	w.Status = temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusCurrent)},
	}
	temporalState := &temporal.TemporalWorkerState{
		CurrentBuildID: buildA,
		Versions: map[string]*temporal.VersionInfo{
			buildA: {BuildID: buildA, Status: temporaliov1alpha1.VersionStatusCurrent},
		},
	}
	runCycle := func() {
		t.Helper()
		p, err := r.generatePlan(ctx, logr.Discard(), w, connection, temporalState)
		require.NoError(t, err)
		require.Empty(t, p.ApplyWorkerResources)
		require.Len(t, p.DeleteWorkerResources, 1)
		require.NoError(t, r.executePlan(ctx, logr.Discard(), w, newStubTemporalClient(nil), p))
	}

	runCycle()
	got := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wrt.Name}, got))
	require.Equal(t, int64(3), got.Status.ObservedGeneration)
	require.Empty(t, got.Status.Versions)
	ready := apimeta.FindStatusCondition(got.Status.Conditions, temporaliov1alpha1.ConditionReady)
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionTrue, ready.Status)
	require.Equal(t, temporaliov1alpha1.ReasonWRTAllVersionsApplied, ready.Reason)
	require.Equal(t, int64(3), ready.ObservedGeneration)
	require.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, temporaliov1alpha1.ConditionStalled))
	require.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, temporaliov1alpha1.ConditionReconciling))

	runCycle()
	again := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wrt.Name}, again))
	require.Equal(t, got.ResourceVersion, again.ResourceVersion, "a current status must not be written again")
}

// TestExecutePlan_WRTWithNoCopy_ReplacesStaleReadyFalse covers a WRT that renders no copy while
// its generation is recorded but Ready is False, as markWRTsWDNotFound leaves a WRT created before
// its WorkerDeployment. Once the WorkerDeployment exists, the cycle must report the WRT as Ready.
func TestExecutePlan_WRTWithNoCopy_ReplacesStaleReadyFalse(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
	)
	ctx := context.Background()
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 1, connection)
	wrt := makeExecplanWRT("draining-hpa", twd)
	wrt.Spec.VersionStatuses = []temporaliov1alpha1.VersionStatus{temporaliov1alpha1.VersionStatusDraining}
	wrt.Generation = 3
	wrt.Status.ObservedGeneration = 3
	for _, cond := range []struct {
		condType string
		status   metav1.ConditionStatus
	}{
		{temporaliov1alpha1.ConditionReady, metav1.ConditionFalse},
		{temporaliov1alpha1.ConditionStalled, metav1.ConditionFalse},
		{temporaliov1alpha1.ConditionReconciling, metav1.ConditionTrue},
	} {
		apimeta.SetStatusCondition(&wrt.Status.Conditions, metav1.Condition{
			Type:               cond.condType,
			Status:             cond.status,
			Reason:             temporaliov1alpha1.ReasonWRTWDNotFound,
			ObservedGeneration: 3,
		})
	}

	r, _ := newTestReconciler([]client.Object{twd, depA, wrt})

	w := twd.DeepCopy()
	w.Status = temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusCurrent)},
	}
	temporalState := &temporal.TemporalWorkerState{
		CurrentBuildID: buildA,
		Versions: map[string]*temporal.VersionInfo{
			buildA: {BuildID: buildA, Status: temporaliov1alpha1.VersionStatusCurrent},
		},
	}
	p, err := r.generatePlan(ctx, logr.Discard(), w, connection, temporalState)
	require.NoError(t, err)
	require.Empty(t, p.ApplyWorkerResources)
	require.Len(t, p.DeleteWorkerResources, 1)
	require.NoError(t, r.executePlan(ctx, logr.Discard(), w, newStubTemporalClient(nil), p))

	got := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wrt.Name}, got))
	ready := apimeta.FindStatusCondition(got.Status.Conditions, temporaliov1alpha1.ConditionReady)
	require.NotNil(t, ready)
	require.Equal(t, metav1.ConditionTrue, ready.Status)
	require.Equal(t, temporaliov1alpha1.ReasonWRTAllVersionsApplied, ready.Reason)
	require.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, temporaliov1alpha1.ConditionReconciling))
}

// TestExecutePlan_WRTWithNoCopy_UnknownVersionStatus covers a cycle without Temporal state, so no
// version status is known. A WRT with versionStatuses cannot tell whether it selects the live
// version, so it must not record its new generation or report Ready.
func TestExecutePlan_WRTWithNoCopy_UnknownVersionStatus(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
	)
	ctx := context.Background()
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 1, connection)
	wrt := makeExecplanWRT("current-hpa", twd)
	wrt.Spec.VersionStatuses = []temporaliov1alpha1.VersionStatus{temporaliov1alpha1.VersionStatusCurrent}
	wrt.Generation = 3
	wrt.Status.ObservedGeneration = 2

	r, _ := newTestReconciler([]client.Object{twd, depA, wrt})
	before := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wrt.Name}, before))

	w := twd.DeepCopy()
	w.Status = temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusNotRegistered)},
	}
	p, err := r.generatePlan(ctx, logr.Discard(), w, connection, &temporal.TemporalWorkerState{})
	require.NoError(t, err)
	require.True(t, p.UnknownVersionStatus)
	require.Empty(t, p.ApplyWorkerResources)
	require.Empty(t, p.DeleteWorkerResources)
	require.NoError(t, r.executePlan(ctx, logr.Discard(), w, newStubTemporalClient(nil), p))

	after := &temporaliov1alpha1.WorkerResourceTemplate{}
	require.NoError(t, r.Get(ctx, types.NamespacedName{Namespace: namespace, Name: wrt.Name}, after))
	require.Equal(t, before.ResourceVersion, after.ResourceVersion, "a WRT that cannot be evaluated must not be written")
	require.Equal(t, int64(2), after.Status.ObservedGeneration)
}

// TestExecutePlan_UnselectedCopyWithoutStatusEntry_IsDeleted covers a copy that has no status
// entry, because the WRT status write after its apply failed. Once its version has a status the
// WRT does not select, the copy must be deleted although no entry points to it.
func TestExecutePlan_UnselectedCopyWithoutStatusEntry_IsDeleted(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
		buildB    = "build-b"
	)
	ctx := context.Background()
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 1, connection)
	depB := makeVersionedDeployment(twd, buildB, 1, connection)
	wrt := makeExecplanWRT("current-hpa", twd)
	wrt.Spec.VersionStatuses = []temporaliov1alpha1.VersionStatus{temporaliov1alpha1.VersionStatusCurrent}
	hpaA, _ := renderWRT(t, wrt, depA, buildA, testTemporalNamespace)

	r, _ := newTestReconciler([]client.Object{twd, depA, depB, wrt, hpaA})

	w := twd.DeepCopy()
	w.Status = temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusDraining)},
		},
	}
	temporalState := &temporal.TemporalWorkerState{
		CurrentBuildID: buildB,
		Versions: map[string]*temporal.VersionInfo{
			buildA: {BuildID: buildA, Status: temporaliov1alpha1.VersionStatusDraining},
			buildB: {BuildID: buildB, Status: temporaliov1alpha1.VersionStatusCurrent},
		},
	}
	p, err := r.generatePlan(ctx, logr.Discard(), w, connection, temporalState)
	require.NoError(t, err)
	require.NoError(t, r.executePlan(ctx, logr.Discard(), w, newStubTemporalClient(nil), p))

	require.True(t, apierrors.IsNotFound(getRenderedHPA(r, namespace, hpaA.GetName())), "the copy of the Draining version must be deleted")
}

// TestExecutePlan_LaterStepFails_StillPrunesDeletedCopyEntries covers a cycle that deletes a copy
// and then fails before executeWRTOperations, here on a Deployment scale. The status entry of the
// deleted copy must still be pruned. Otherwise its LastAppliedHash skips the apply that recreates
// the copy when the version is selected again before a cycle succeeds.
func TestExecutePlan_LaterStepFails_StillPrunesDeletedCopyEntries(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
		buildB    = "build-b"
	)
	ctx := context.Background()
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 1, connection)
	depB := makeVersionedDeployment(twd, buildB, 1, connection)
	wrt := makeExecplanWRT("my-hpa", twd)
	hpaA, hashA := renderWRT(t, wrt, depA, buildA, testTemporalNamespace)
	wrt.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
		k8s.WorkerResourceTemplateVersionStatusForBuildID(buildA, hpaA.GetName(), 1, hashA, ""),
	}

	r, _ := newTestReconcilerWithInterceptors([]client.Object{twd, depA, depB, wrt, hpaA}, interceptor.Funcs{
		SubResourceUpdate: func(ctx context.Context, c client.Client, subResourceName string, obj client.Object, opts ...client.SubResourceUpdateOption) error {
			if subResourceName == "scale" {
				return errors.New("simulated scale failure")
			}
			return c.SubResource(subResourceName).Update(ctx, obj, opts...)
		},
	})

	// build-a is Inactive and no longer the target, so the controller scales it to zero and
	// deletes its autoscaler copy in the same cycle.
	w := twd.DeepCopy()
	w.Status = temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:  temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: baseVersion(buildB, depB, temporaliov1alpha1.VersionStatusCurrent)},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{BaseWorkerDeploymentVersion: baseVersion(buildA, depA, temporaliov1alpha1.VersionStatusInactive)},
		},
	}
	temporalState := &temporal.TemporalWorkerState{
		CurrentBuildID: buildB,
		Versions: map[string]*temporal.VersionInfo{
			buildA: {BuildID: buildA, Status: temporaliov1alpha1.VersionStatusInactive},
			buildB: {BuildID: buildB, Status: temporaliov1alpha1.VersionStatusCurrent},
		},
	}
	p, err := r.generatePlan(ctx, logr.Discard(), w, connection, temporalState)
	require.NoError(t, err)
	require.NotEmpty(t, p.ScaleDeployments)
	require.ErrorContains(t, r.executePlan(ctx, logr.Discard(), w, newStubTemporalClient(nil), p), "simulated scale failure")

	require.True(t, apierrors.IsNotFound(getRenderedHPA(r, namespace, hpaA.GetName())), "the autoscaler copy of build-a must be deleted")
	require.NotContains(t, getWRTVersionStatuses(t, r, namespace, wrt.Name), buildA, "the status entry of the deleted copy must be pruned")
}

// ─── Version prune regression tests ──────────────────────────────────────────

// drainedVersion builds a drained, deletion eligible DeprecatedVersions entry for buildID.
func drainedVersion(buildID string, dep *appsv1.Deployment, drainedSince metav1.Time) *temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
	return &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
		BaseWorkerDeploymentVersion: baseVersion(buildID, dep, temporaliov1alpha1.VersionStatusDrained),
		DrainedSince:                &drainedSince,
		EligibleForDeletion:         true,
	}
}

// statusWithDeprecated builds a status whose current and target version is currentBuildID,
// with the given deprecated version entries.
func statusWithDeprecated(currentBuildID string, currentDep *appsv1.Deployment, deprecated ...*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion) temporaliov1alpha1.WorkerDeploymentStatus {
	cur := baseVersion(currentBuildID, currentDep, temporaliov1alpha1.VersionStatusCurrent)
	return temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion:      temporaliov1alpha1.TargetWorkerDeploymentVersion{BaseWorkerDeploymentVersion: cur},
		CurrentVersion:     &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: cur},
		DeprecatedVersions: deprecated,
	}
}

// deploymentExists checks whether the named Deployment is still in the fake cluster.
func deploymentExists(t *testing.T, r *WorkerDeploymentReconciler, namespace, name string) bool {
	t.Helper()
	err := r.Get(context.Background(), types.NamespacedName{Namespace: namespace, Name: name}, &appsv1.Deployment{})
	if err == nil {
		return true
	}
	require.True(t, apierrors.IsNotFound(err), "unexpected error getting Deployment %s: %v", name, err)
	return false
}

// newPruneStubHandle returns a handle that behaves like the one newStubTemporalClient builds,
// with DeleteVersion failing with deleteErr.
func newPruneStubHandle(deleteErr error) *stubWDHandle {
	return &stubWDHandle{
		describeErr:      &serviceerror.NotFound{},
		deleteVersionErr: deleteErr,
	}
}

// TestExecutePlan_VersionDeletionFails_KeepsDeploymentAndRetriesAfterBackoff checks that when the
// server refuses to delete a version, its k8s Deployment stays put, the next reconcile inside
// the backoff window does not call DeleteVersion, and a later cycle past the window retries
// and deletes both the version and the k8s Deployment.
func TestExecutePlan_VersionDeletionFails_KeepsDeploymentAndRetriesAfterBackoff(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
		buildB    = "build-b"
	)
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 0, connection) // drained, scaled to zero
	depB := makeVersionedDeployment(twd, buildB, 1, connection) // current
	r, _ := newTestReconciler([]client.Object{twd, depA, depB})
	clk := testingclock.NewFakeClock(time.Now())
	r.deleteBackoff = newFakeVersionDeleteBackoff(clk)

	handle := newPruneStubHandle(errors.New("version cannot be deleted since it has active pollers"))
	tc := newStubTemporalClientWithHandle(handle)

	drainedSince := metav1.NewTime(time.Now().Add(-time.Hour))
	status := statusWithDeprecated(buildB, depB, drainedVersion(buildA, depA, drainedSince))

	// Cycle 1: the prune fails, so the Deployment must be held back
	p1 := runPlanCycleWith(t, r, twd, connection, status, tc)
	require.Equal(t, []string{buildA}, handle.deletedVersions)
	require.Empty(t, p1.DeleteDeployments)
	require.True(t, deploymentExists(t, r, namespace, depA.Name))

	// Cycle 2: still inside the backoff window, so no RPC call is made
	handle.deleteVersionErr = nil
	p2 := runPlanCycleWith(t, r, twd, connection, status, tc)
	require.Equal(t, []string{buildA}, handle.deletedVersions)
	require.Empty(t, p2.DeleteDeployments)
	require.True(t, deploymentExists(t, r, namespace, depA.Name))

	// Cycle 3: past the backoff, the prune is retried and succeeds
	clk.Step(defaults.VersionDeleteBaseInterval)
	p3 := runPlanCycleWith(t, r, twd, connection, status, tc)
	require.Equal(t, []string{buildA, buildA}, handle.deletedVersions)
	require.Len(t, p3.DeleteDeployments, 1)
	require.False(t, deploymentExists(t, r, namespace, depA.Name))
}

func TestShouldClaimManagerIdentity(t *testing.T) {
	// Pin the env var to empty so the reclamation comparison provably comes
	// from the injected Config, not the environment.
	t.Setenv(config.IdentityEnvKey, "")

	testCases := map[string]struct {
		config    config.Config
		existing  string
		wantClaim bool
	}{
		"unclaimed deployment is claimed": {
			config:    config.Config{ControllerIdentity: "my-prefix", ControllerIdentitySuffix: "uid"},
			wantClaim: true,
		},
		"claimed under old prefix-only identity is reclaimed": {
			config:    config.Config{ControllerIdentity: "my-prefix", ControllerIdentitySuffix: "uid"},
			existing:  "my-prefix",
			wantClaim: true,
		},
		"claimed under deprecated default is not reclaimed when a prefix is configured": {
			// The deprecated default only matches controllers whose own
			// prefix IS the default; a controller running its own prefix
			// leaves such claims alone, matching the previous env-based
			// behavior with CONTROLLER_IDENTITY set.
			config:    config.Config{ControllerIdentity: "my-prefix", ControllerIdentitySuffix: "uid"},
			existing:  defaults.DeprecatedDefaultControllerIdentity,
			wantClaim: false,
		},
		"claimed by another controller is not reclaimed": {
			config:    config.Config{ControllerIdentity: "my-prefix", ControllerIdentitySuffix: "uid"},
			existing:  "other-prefix/other-uid",
			wantClaim: false,
		},
		"unset config falls back to deprecated default": {
			config:    config.Config{},
			existing:  defaults.DeprecatedDefaultControllerIdentity,
			wantClaim: true,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			r := &WorkerDeploymentReconciler{Config: tc.config}
			vcfg := &planner.VersionConfig{ManagerIdentity: tc.existing}
			require.Equal(t, tc.wantClaim, r.shouldClaimManagerIdentity(vcfg))
		})
	}
}

// newFakeVersionDeleteBackoff builds a version delete backoff on a fake clock.
func newFakeVersionDeleteBackoff(clk *testingclock.FakeClock) *flowcontrol.Backoff {
	return flowcontrol.NewFakeBackOff(
		defaults.VersionDeleteBaseInterval,
		defaults.VersionDeleteMaxInterval,
		clk,
	)
}

// TestVersionDeleteBackoffSchedule validates the retry backoff ladder.
func TestVersionDeleteBackoffSchedule(t *testing.T) {
	const key = "default/my-worker/build-a"
	clk := testingclock.NewFakeClock(time.Now())
	r := &WorkerDeploymentReconciler{deleteBackoff: newFakeVersionDeleteBackoff(clk)}

	require.False(t, r.skipVersionDelete(key))

	var intervals []time.Duration
	// The 9th failure reaches the 30m cap and the rest show it holds there.
	for range 12 {
		r.noteVersionDeleteFailure(key)
		delay := r.deleteBackoff.Get(key)
		intervals = append(intervals, delay)

		clk.Step(delay - time.Nanosecond)
		require.True(t, r.skipVersionDelete(key))
		clk.Step(time.Nanosecond)
		require.False(t, r.skipVersionDelete(key))
	}

	require.Equal(t, []time.Duration{
		10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second,
		160 * time.Second, 320 * time.Second, 640 * time.Second, 1280 * time.Second,
		30 * time.Minute, 30 * time.Minute, 30 * time.Minute, 30 * time.Minute,
	}, intervals)

	r.noteVersionDeleteSuccess(key)
	r.noteVersionDeleteFailure(key)
	require.Equal(t, defaults.VersionDeleteBaseInterval, r.deleteBackoff.Get(key))
}

// TestExecutePlan_VersionAlreadyDeletedOnServer_DeletesDeployment checks that when the server
// reports the version is already gone, its Deployment is still deleted rather than held back.
func TestExecutePlan_VersionAlreadyDeletedOnServer_DeletesDeployment(t *testing.T) {
	const (
		namespace = "default"
		buildA    = "build-a"
		buildB    = "build-b"
	)
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
	twd := makeExecplanTWD("my-worker", namespace)
	depA := makeVersionedDeployment(twd, buildA, 0, connection)
	depB := makeVersionedDeployment(twd, buildB, 1, connection)
	r, _ := newTestReconciler([]client.Object{twd, depA, depB})

	handle := newPruneStubHandle(&serviceerror.NotFound{})
	tc := newStubTemporalClientWithHandle(handle)

	drainedSince := metav1.NewTime(time.Now().Add(-time.Hour))
	status := statusWithDeprecated(buildB, depB, drainedVersion(buildA, depA, drainedSince))

	p := runPlanCycleWith(t, r, twd, connection, status, tc)
	require.Equal(t, []string{buildA}, handle.deletedVersions)
	require.Len(t, p.DeleteDeployments, 1)
	require.False(t, deploymentExists(t, r, namespace, depA.Name))
}

// ─── gateWorkflowArg tests ───────────────────────────────────────────────────
//
// gateWorkflowArg decides how the gate input is handed to the Temporal SDK. The
// assertions below run the result through the SDK's own default data converter —
// the same path ExecuteWorkflow uses — so they verify the payload the worker
// actually receives rather than just the shape of the intermediate value.

// TestGateWorkflowArg_NoEncoding_ProducesJSONPlain pins the behavior that existed before
// the encoding field: a gate with no declared encoding must still produce a json/plain
// payload carrying the input verbatim. The Go type is what drives that choice, so
// returning the same bytes wrapped differently would silently re-encode every existing
// gate workflow.
func TestGateWorkflowArg_NoEncoding_ProducesJSONPlain(t *testing.T) {
	input := []byte(`{"service":"checkout"}`)

	arg := gateWorkflowArg(startWorkflowConfig{input: input})

	raw, ok := arg.(json.RawMessage)
	require.True(t, ok, "expected json.RawMessage, got %T", arg)
	require.Equal(t, input, []byte(raw))

	payloads, err := converter.GetDefaultDataConverter().ToPayloads(arg)
	require.NoError(t, err)
	require.Len(t, payloads.GetPayloads(), 1)

	p := payloads.GetPayloads()[0]
	require.Equal(t, converter.MetadataEncodingJSON, string(p.Metadata[converter.MetadataEncoding]))
	require.Equal(t, input, p.Data)
	require.NotContains(t, p.Metadata, converter.MetadataMessageType)
}

// A message type with no encoding cannot reach the controller through the CRD (both the
// CEL rules and the webhook reject it), but the helper must not treat it as a reason to
// hand-build a payload: without an encoding there is nothing to declare.
func TestGateWorkflowArg_MessageTypeWithoutEncoding_ProducesJSONPlain(t *testing.T) {
	arg := gateWorkflowArg(startWorkflowConfig{
		input:       []byte(`{"service":"checkout"}`),
		messageType: "my.package.DeployRequest",
	})

	_, ok := arg.(json.RawMessage)
	require.True(t, ok, "expected json.RawMessage, got %T", arg)
}

// Every encoding in the enum must reach the payload untouched, and the input bytes must
// be passed through without transformation — the controller labels the data, it never
// re-encodes it.
func TestGateWorkflowArg_EachEncoding_IsDeclaredVerbatim(t *testing.T) {
	for _, encoding := range []temporaliov1alpha1.PayloadMetadataEncodingType{
		temporaliov1alpha1.PayloadMetadataEncodingTypeBinary,
		temporaliov1alpha1.PayloadMetadataEncodingTypeJSON,
		temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON,
		temporaliov1alpha1.PayloadMetadataEncodingTypeProto,
	} {
		t.Run(string(encoding), func(t *testing.T) {
			input := []byte{0x0a, 0x08, 0x63, 0x68, 0x65, 0x63, 0x6b}

			payloads, err := converter.GetDefaultDataConverter().ToPayloads(
				gateWorkflowArg(startWorkflowConfig{input: input, encoding: string(encoding)}),
			)
			require.NoError(t, err)
			require.Len(t, payloads.GetPayloads(), 1)

			p := payloads.GetPayloads()[0]
			require.Equal(t, string(encoding), string(p.Metadata[converter.MetadataEncoding]))
			require.Equal(t, input, p.Data)
			require.NotContains(t, p.Metadata, converter.MetadataMessageType,
				"messageType key must be absent, not empty, when no message type is set")
		})
	}
}

// When a message type is supplied it is recorded alongside the encoding. Both keys must
// survive the SDK's converter untouched, which is the whole point of using RawValue.
func TestGateWorkflowArg_MessageTypeSet_RecordedAlongsideEncoding(t *testing.T) {
	input := []byte(`{"service":"checkout","replicas":3}`)

	payloads, err := converter.GetDefaultDataConverter().ToPayloads(
		gateWorkflowArg(startWorkflowConfig{
			input:       input,
			encoding:    string(temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON),
			messageType: "my.package.DeployRequest",
		}),
	)
	require.NoError(t, err)
	require.Len(t, payloads.GetPayloads(), 1)

	p := payloads.GetPayloads()[0]
	require.Equal(t, converter.MetadataEncodingProtoJSON, string(p.Metadata[converter.MetadataEncoding]))
	require.Equal(t, "my.package.DeployRequest", string(p.Metadata[converter.MetadataMessageType]))
	require.Equal(t, input, p.Data)
}

// TestGeneratePlan_CarriesEncodingAndMessageType covers the second half of the transport:
// the planner's WorkflowConfig is copied field by field into the controller's own
// startWorkflowConfig, and a missed assignment there would drop the encoding just as
// silently as one in the planner.
func TestGeneratePlan_CarriesEncodingAndMessageType(t *testing.T) {
	namespace := "default"
	twd := makeExecplanTWD("gate-encoding-worker", namespace)
	twd.Spec.RolloutStrategy.Gate = &temporaliov1alpha1.GateWorkflowConfig{
		WorkflowType: "VerifyDeploy",
		Input:        &apiextensionsv1.JSON{Raw: []byte(`{"service":"checkout"}`)},
		Encoding:     temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON,
		MessageType:  "my.package.DeployRequest",
	}

	r, _ := newTestReconcilerWithInterceptors([]client.Object{twd}, interceptor.Funcs{})

	w := twd.DeepCopy()
	w.Status = temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
				BuildID: "build-abc",
				Status:  temporaliov1alpha1.VersionStatusInactive,
				TaskQueues: []temporaliov1alpha1.TaskQueue{
					{Name: "queue1"},
				},
			},
		},
	}

	p, err := r.generatePlan(context.Background(), logr.Discard(), w,
		temporaliov1alpha1.ConnectionSpec{}, &temporal.TemporalWorkerState{})
	require.NoError(t, err)
	require.Len(t, p.startTestWorkflows, 1)

	wf := p.startTestWorkflows[0]
	require.Equal(t, string(temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON), wf.encoding)
	require.Equal(t, "my.package.DeployRequest", wf.messageType)
	require.Equal(t, []byte(`{"service":"checkout"}`), wf.input)
}

// A visibility failure must retain the Deployment so the next reconciliation can retry.
type inactivePruneClient struct {
	*stubTemporalClient
	response *workflowservice.CountWorkflowExecutionsResponse
	err      error
	query    string
}

func (c *inactivePruneClient) CountWorkflow(_ context.Context, request *workflowservice.CountWorkflowExecutionsRequest) (*workflowservice.CountWorkflowExecutionsResponse, error) {
	c.query = request.Query
	return c.response, c.err
}

func TestExecutePlan_InactiveVersionDeletion(t *testing.T) {
	for _, tc := range []struct {
		name        string
		response    *workflowservice.CountWorkflowExecutionsResponse
		countErr    error
		deleteErr   error
		wantAttempt bool
		wantDelete  bool
	}{
		{name: "unused version", response: &workflowservice.CountWorkflowExecutionsResponse{}, wantAttempt: true, wantDelete: true},
		{name: "running pinned workflow", response: &workflowservice.CountWorkflowExecutionsResponse{Count: 1}},
		{name: "visibility failure", countErr: errors.New("visibility unavailable")},
		{name: "missing response"},
		{name: "server rejects deletion", response: &workflowservice.CountWorkflowExecutionsResponse{}, deleteErr: serviceerror.NewFailedPrecondition("active pollers"), wantAttempt: true},
		{name: "Temporal version already deleted", response: &workflowservice.CountWorkflowExecutionsResponse{}, deleteErr: serviceerror.NewNotFound("version"), wantAttempt: true, wantDelete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
			twd := makeExecplanTWD("my-worker", "default")
			old := makeVersionedDeployment(twd, "old", 0, connection)
			current := makeVersionedDeployment(twd, "current", 1, connection)
			r, _ := newTestReconciler([]client.Object{twd, old, current})
			handle := newPruneStubHandle(tc.deleteErr)
			c := &inactivePruneClient{stubTemporalClient: newStubTemporalClientWithHandle(handle), response: tc.response, err: tc.countErr}
			status := statusWithDeprecated("current", current, &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
				BaseWorkerDeploymentVersion: baseVersion("old", old, temporaliov1alpha1.VersionStatusInactive),
			})
			twd.Status = status
			state := &temporal.TemporalWorkerState{Versions: map[string]*temporal.VersionInfo{
				"old":     {Status: temporaliov1alpha1.VersionStatusInactive},
				"current": {Status: temporaliov1alpha1.VersionStatusCurrent},
			}}
			p, err := r.generatePlan(context.Background(), logr.Discard(), twd, connection, state)
			require.NoError(t, err)
			require.NoError(t, r.executePlan(context.Background(), logr.Discard(), twd, c, p))
			require.Equal(t, tc.wantAttempt, len(handle.deletedVersions) == 1)
			require.Equal(t, tc.wantDelete, len(p.DeleteDeployments) == 1)
			require.Equal(t, !tc.wantDelete, deploymentExists(t, r, "default", old.Name))
			require.True(t, deploymentExists(t, r, "default", current.Name))
			require.Contains(t, c.query, "TemporalWorkerDeploymentVersion IN ('default/my-worker.old', 'default/my-worker:old')")
			require.Contains(t, c.query, "TemporalWorkflowVersioningBehavior = 'Pinned'")
			require.Contains(t, c.query, "ExecutionStatus = 'Running'")
		})
	}
}

// retractClient records the calls executePlan makes for a retracted version: it lists one
// open pinned workflow, and CountWorkflow reports open workflows still left.
type retractClient struct {
	*stubTemporalClient
	none       bool // ListWorkflow finds nothing
	open       int64
	moveErr    error
	listQuery  string
	moved      []sdkclient.UpdateWorkflowExecutionOptionsRequest
	terminated []string
}

func (c *retractClient) ListWorkflow(_ context.Context, request *workflowservice.ListWorkflowExecutionsRequest) (*workflowservice.ListWorkflowExecutionsResponse, error) {
	c.listQuery = request.Query
	if c.none {
		return &workflowservice.ListWorkflowExecutionsResponse{}, nil
	}
	return &workflowservice.ListWorkflowExecutionsResponse{Executions: []*workflowpb.WorkflowExecutionInfo{{
		Execution: &commonpb.WorkflowExecution{WorkflowId: "wf", RunId: "run"},
	}}}, nil
}

func (c *retractClient) CountWorkflow(_ context.Context, _ *workflowservice.CountWorkflowExecutionsRequest) (*workflowservice.CountWorkflowExecutionsResponse, error) {
	return &workflowservice.CountWorkflowExecutionsResponse{Count: c.open}, nil
}

func (c *retractClient) UpdateWorkflowExecutionOptions(_ context.Context, request sdkclient.UpdateWorkflowExecutionOptionsRequest) (sdkclient.WorkflowExecutionOptions, error) {
	c.moved = append(c.moved, request)
	return sdkclient.WorkflowExecutionOptions{}, c.moveErr
}

func (c *retractClient) TerminateWorkflow(_ context.Context, workflowID string, runID string, _ string, _ ...interface{}) error {
	c.terminated = append(c.terminated, workflowID+"/"+runID)
	return nil
}

func TestExecutePlan_RetractedVersion(t *testing.T) {
	for _, tc := range []struct {
		name           string
		strategy       temporaliov1alpha1.OpenWorkflowStrategy
		replicas       int32 // of the retracted version's Deployment
		open           int64 // open pinned workflows CountWorkflow still sees
		moveErr        error
		wantMoved      bool
		wantTerminated bool
		wantScaleDown  bool
		wantDelete     bool
		wantEvent      bool
	}{
		{name: "move, then delete once none are left", strategy: temporaliov1alpha1.OpenWorkflowMove, wantMoved: true, wantDelete: true},
		{name: "move keeps the version while some are left", strategy: temporaliov1alpha1.OpenWorkflowMove, open: 1, wantMoved: true},
		{name: "move keeps the workers running", strategy: temporaliov1alpha1.OpenWorkflowMove, replicas: 1, wantMoved: true},
		{name: "failed move is reported", strategy: temporaliov1alpha1.OpenWorkflowMove, open: 1, moveErr: errors.New("not present in task queue"), wantMoved: true, wantEvent: true},
		{name: "terminate, then delete once none are left", strategy: temporaliov1alpha1.OpenWorkflowTerminate, wantTerminated: true, wantDelete: true},
		{name: "terminate keeps the version while some are left", strategy: temporaliov1alpha1.OpenWorkflowTerminate, open: 1, wantTerminated: true},
		{name: "none deletes despite open workflows", strategy: temporaliov1alpha1.OpenWorkflowNone, open: 1, wantDelete: true},
		{name: "none scales down right away", strategy: temporaliov1alpha1.OpenWorkflowNone, open: 1, replicas: 1, wantScaleDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			connection := temporaliov1alpha1.ConnectionSpec{HostPort: "test:7233"}
			twd := makeExecplanTWD("my-worker", "default")
			twd.Spec.RetractedVersions = []temporaliov1alpha1.RetractedVersion{{
				BuildID:      "old",
				OpenWorkflow: temporaliov1alpha1.OpenWorkflowPolicy{Strategy: tc.strategy},
			}}
			old := makeVersionedDeployment(twd, "old", tc.replicas, connection)
			current := makeVersionedDeployment(twd, "current", 1, connection)
			r, recorder := newTestReconciler([]client.Object{twd, old, current})
			handle := newPruneStubHandle(nil)
			c := &retractClient{stubTemporalClient: newStubTemporalClientWithHandle(handle), open: tc.open, moveErr: tc.moveErr}
			twd.Status = statusWithDeprecated("current", current, &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
				BaseWorkerDeploymentVersion: baseVersion("old", old, temporaliov1alpha1.VersionStatusDraining),
				RetractedSince:              &metav1.Time{Time: time.Now()},
			})
			state := &temporal.TemporalWorkerState{Versions: map[string]*temporal.VersionInfo{
				"old":     {Status: temporaliov1alpha1.VersionStatusDraining},
				"current": {Status: temporaliov1alpha1.VersionStatusCurrent},
			}}

			p, err := r.generatePlan(context.Background(), logr.Discard(), twd, connection, state)
			require.NoError(t, err)
			require.NoError(t, r.executePlan(context.Background(), logr.Discard(), twd, c, p))

			if tc.wantMoved {
				require.Len(t, c.moved, 1)
				require.Equal(t, "wf", c.moved[0].WorkflowId)
				require.Equal(t, "run", c.moved[0].RunId)
				require.Equal(t, &sdkclient.PinnedVersioningOverride{Version: worker.WorkerDeploymentVersion{
					DeploymentName: k8s.ComputeWorkerDeploymentName(twd), BuildID: "current",
				}}, c.moved[0].WorkflowExecutionOptionsChanges.VersioningOverride.Value)
			} else {
				require.Empty(t, c.moved)
			}
			if tc.wantTerminated {
				require.Equal(t, []string{"wf/run"}, c.terminated)
			} else {
				require.Empty(t, c.terminated)
			}
			if tc.wantMoved || tc.wantTerminated {
				require.Contains(t, c.listQuery, "TemporalWorkerDeploymentVersion IN ('default/my-worker.old', 'default/my-worker:old')")
				require.Contains(t, c.listQuery, "TemporalWorkflowVersioningBehavior = 'Pinned'")
			}
			scaledDown := false
			for ref, replicas := range p.ScaleDeployments {
				scaledDown = scaledDown || (ref.Name == old.Name && replicas == 0)
			}
			require.Equal(t, tc.wantScaleDown, scaledDown)
			require.Equal(t, tc.wantDelete, len(handle.deleteOptions) == 1)
			if tc.wantDelete {
				require.True(t, handle.deleteOptions[0].SkipDrainage)
			}
			require.Equal(t, !tc.wantDelete, deploymentExists(t, r, "default", old.Name))
			require.True(t, deploymentExists(t, r, "default", current.Name))
			if events := drainEvents(recorder); tc.wantEvent {
				assertEventEmitted(t, events, ReasonRetractedWorkflowsFailed)
			} else {
				assertNoEventEmitted(t, events, ReasonRetractedWorkflowsFailed)
			}
		})
	}
}

// A Drained version retires even with MOVE: with nothing to move, no current version is needed.
func TestHandleOpenWorkflows_NothingToMoveWithoutCurrentVersion(t *testing.T) {
	c := &retractClient{stubTemporalClient: newStubTemporalClient(nil), none: true}
	twd := makeExecplanTWD("my-worker", "default")
	found, err := handleOpenWorkflows(context.Background(), c, twd, "default/my-worker", "old", temporaliov1alpha1.OpenWorkflowMove)
	require.NoError(t, err)
	require.False(t, found)
}
