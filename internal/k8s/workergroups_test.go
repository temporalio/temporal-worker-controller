// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package k8s_test

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func ownedDeployment(name, buildID, group string, age time.Duration) *appsv1.Deployment {
	labels := map[string]string{k8s.BuildIDLabel: buildID}
	if group != "" {
		labels[k8s.WorkerGroupLabel] = group
	}
	controller := true
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			Labels:            labels,
			CreationTimestamp: metav1.NewTime(time.Now().Add(-age)),
			OwnerReferences: []metav1.OwnerReference{{
				APIVersion: "temporal.io/v1alpha1",
				Kind:       "WorkerDeployment",
				Name:       "test-worker",
				UID:        "test-owner-uid",
				Controller: &controller,
			}},
		},
		Spec: appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: maps.Clone(labels)}},
	}
}

func deploymentStateFor(t *testing.T, objs ...client.Object) *k8s.DeploymentState {
	t.Helper()
	scheme := runtime.NewScheme()
	require.NoError(t, appsv1.AddToScheme(scheme))
	require.NoError(t, corev1.AddToScheme(scheme))
	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(objs...).
		WithIndex(&appsv1.Deployment{}, k8s.DeployOwnerKey, func(o client.Object) []string {
			owner := metav1.GetControllerOf(o)
			if owner == nil {
				return nil
			}
			return []string{owner.Name}
		}).
		Build()
	state, err := k8s.GetDeploymentState(context.Background(), c, "default", "test-worker", "test-worker")
	require.NoError(t, err)
	return state
}

func envValue(c corev1.Container, name string) string {
	for _, e := range c.Env {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

func deploymentNames(ds []*appsv1.Deployment) []string {
	names := make([]string, 0, len(ds))
	for _, d := range ds {
		names = append(names, d.Name)
	}
	return names
}

func TestGetDeploymentState_Groups(t *testing.T) {
	state := deploymentStateFor(t,
		ownedDeployment("w-v1", "v1", "", 3*time.Hour),
		ownedDeployment("w-v2", "v2", temporaliov1alpha1.DefaultWorkerGroupName, 2*time.Hour),
		ownedDeployment("w-v2-activities", "v2", "activities", 2*time.Hour),
		ownedDeployment("w-v2-batch", "v2", "batch", 2*time.Hour),
		ownedDeployment("w-v3-activities", "v3", "activities", time.Hour),
	)

	assert.Equal(t, "w-v1", state.Deployments["v1"].Name)
	assert.Equal(t, "w-v2", state.Deployments["v2"].Name, "named groups must not replace the default group")
	assert.NotContains(t, state.Deployments, "v3", "a build with only named groups has no default Deployment")
	assert.Equal(t, "w-v2", state.DeploymentRefs["v2"].Name)
	assert.Len(t, state.DeploymentsByTime, 5)

	assert.Equal(t, []string{"v1", "v2", "v3"}, state.BuildIDs())
	assert.Equal(t, []string{"w-v1"}, deploymentNames(state.VersionDeploymentList("v1")))
	assert.Equal(t, []string{"w-v2-activities", "w-v2-batch", "w-v2"}, deploymentNames(state.VersionDeploymentList("v2")),
		"named groups come first, sorted, and the default group last")
	assert.Equal(t, []string{"w-v3-activities"}, deploymentNames(state.VersionDeploymentList("v3")))
	assert.Empty(t, state.VersionDeploymentList("missing"))

	assert.Equal(t, temporaliov1alpha1.DefaultWorkerGroupName, k8s.WorkerGroupName(state.Deployments["v1"]))
	assert.Equal(t, "activities", k8s.WorkerGroupName(state.VersionDeployments("v2")["activities"]))
}

func TestWorkerGroupName_IgnoresMetadataLabel(t *testing.T) {
	d := ownedDeployment("w-v1", "v1", "", time.Hour)
	d.Labels[k8s.WorkerGroupLabel] = "activities"

	state := k8s.NewDeploymentState(d)

	assert.Equal(t, temporaliov1alpha1.DefaultWorkerGroupName, k8s.WorkerGroupName(d),
		"spec.deploymentLabels or kubectl label can set the label, but not the selector")
	assert.Equal(t, d, state.Deployments["v1"])
	assert.False(t, k8s.HasWorkerGroupLabel(state.VersionDeployments("v1")))
}

func groupsFixture() *temporaliov1alpha1.WorkerDeployment {
	w := identityFixture("")
	w.Spec.Deployment = nil
	w.Spec.WorkerGroups = []temporaliov1alpha1.WorkerGroup{
		{Name: "workflows", Deployment: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](2),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "worker", Image: "registry.example.com/payments/worker:v1.2.3"}},
			}},
		}},
		{Name: "activities", Deployment: appsv1.DeploymentSpec{
			Replicas: ptr.To[int32](4),
			Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
				ServiceAccountName: "activities",
				Containers:         []corev1.Container{{Name: "worker", Image: "registry.example.com/payments/activities:v1.2.4"}},
			}},
		}},
	}
	return w
}

func TestComputeBuildID_Groups(t *testing.T) {
	base := k8s.ComputeBuildID(groupsFixture())
	assert.Regexp(t, `^v1\.2\.4-[0-9a-f]{10}$`, base, "the image prefix comes from the first group by name")

	tests := []struct {
		name   string
		mutate func(*temporaliov1alpha1.WorkerDeployment)
		same   bool
	}{
		{name: "reordered groups", same: true, mutate: func(w *temporaliov1alpha1.WorkerDeployment) {
			w.Spec.WorkerGroups[0], w.Spec.WorkerGroups[1] = w.Spec.WorkerGroups[1], w.Spec.WorkerGroups[0]
		}},
		{name: "group replicas changed", same: true, mutate: func(w *temporaliov1alpha1.WorkerDeployment) {
			w.Spec.WorkerGroups[0].Deployment.Replicas = ptr.To[int32](9)
		}},
		{name: "group template changed", mutate: func(w *temporaliov1alpha1.WorkerDeployment) {
			w.Spec.WorkerGroups[0].Deployment.Template.Spec.Containers[0].Image = "registry.example.com/payments/worker:v1.2.5"
		}},
		{name: "group renamed", mutate: func(w *temporaliov1alpha1.WorkerDeployment) {
			w.Spec.WorkerGroups[1].Name = "jobs"
		}},
		{name: "group removed", mutate: func(w *temporaliov1alpha1.WorkerDeployment) {
			w.Spec.WorkerGroups = w.Spec.WorkerGroups[:1]
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := groupsFixture()
			tt.mutate(w)
			if tt.same {
				assert.Equal(t, base, k8s.ComputeBuildID(w))
			} else {
				assert.NotEqual(t, base, k8s.ComputeBuildID(w))
			}
		})
	}

	t.Run("one group differs from the same template without groups", func(t *testing.T) {
		single := identityFixture("registry.example.com/payments/worker:v1.2.3")
		grouped := identityFixture("registry.example.com/payments/worker:v1.2.3")
		grouped.Spec.WorkerGroups = []temporaliov1alpha1.WorkerGroup{{Name: "workflows", Deployment: *grouped.Spec.Deployment}}
		grouped.Spec.Deployment = nil
		assert.NotEqual(t, k8s.ComputeBuildID(single), k8s.ComputeBuildID(grouped))
	})

	t.Run("custom build ID wins", func(t *testing.T) {
		w := groupsFixture()
		w.Spec.WorkerOptions.UnsafeCustomBuildID = "release-7"
		assert.Equal(t, "release-7", k8s.ComputeBuildID(w))
	})

	t.Run("long image tag fits in a label", func(t *testing.T) {
		w := groupsFixture()
		w.Spec.WorkerGroups[1].Deployment.Template.Spec.Containers[0].Image = "worker:" + strings.Repeat("t", 100)
		id := k8s.ComputeBuildID(w)
		assert.LessOrEqual(t, len(id), k8s.MaxBuildIDLen)
		assert.Regexp(t, `-[0-9a-f]{10}$`, id)
	})
}

func TestComputeWorkerGroupDeploymentName(t *testing.T) {
	name := k8s.ComputeWorkerGroupDeploymentName("payments", "activities", "v1.2.3-abcd")
	assert.Regexp(t, `^payments-activities-v1-2-3-abcd-[0-9a-f]{8}$`, name)

	long := k8s.ComputeWorkerGroupDeploymentName("a-very-long-worker-deployment-name", "document-extraction", "release-2024-01-15-abcdef")
	assert.LessOrEqual(t, len(long), k8s.MaxDeploymentNameLen)
	assert.Regexp(t, `^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`, long)

	assert.NotEqual(t, k8s.ComputeVersionedDeploymentName("wd", "activities-v2"), k8s.ComputeWorkerGroupDeploymentName("wd", "activities", "v2"),
		"a named group never takes a default group's name")
	assert.NotEqual(t, k8s.ComputeWorkerGroupDeploymentName("wd", "a", "b-c"), k8s.ComputeWorkerGroupDeploymentName("wd", "a-b", "c"))
}

func TestNewWorkerGroupDeploymentWithOwnerRef(t *testing.T) {
	w := groupsFixture()
	buildID := k8s.ComputeBuildID(w)
	wdName := k8s.ComputeWorkerDeploymentName(w)

	activities, err := k8s.NewWorkerGroupDeploymentWithOwnerRef(&w.TypeMeta, &w.ObjectMeta, &w.Spec, wdName, buildID, "activities", identityConnection, "")
	require.NoError(t, err)
	workflows, err := k8s.NewWorkerGroupDeploymentWithOwnerRef(&w.TypeMeta, &w.ObjectMeta, &w.Spec, wdName, buildID, "workflows", identityConnection, "")
	require.NoError(t, err)

	assert.Equal(t, k8s.ComputeWorkerGroupDeploymentName(w.Name, "activities", buildID), activities.Name)
	assert.Equal(t, k8s.ComputeWorkerGroupDeploymentName(w.Name, "workflows", buildID), workflows.Name)

	wantSelector := map[string]string{
		k8s.WorkerDeploymentNameLabel: "payment-processor",
		k8s.BuildIDLabel:              buildID,
		k8s.WorkerGroupLabel:          "activities",
	}
	assert.Equal(t, wantSelector, activities.Spec.Selector.MatchLabels)
	assert.Equal(t, wantSelector, activities.Labels)
	assert.Equal(t, "workflows", workflows.Spec.Selector.MatchLabels[k8s.WorkerGroupLabel], "every group selects only its own pods")
	for k, v := range activities.Spec.Selector.MatchLabels {
		assert.Equal(t, v, activities.Spec.Template.Labels[k])
	}

	assert.Equal(t, ptr.To[int32](4), activities.Spec.Replicas)
	assert.Equal(t, "activities", activities.Spec.Template.Spec.ServiceAccountName)
	assert.Equal(t, "registry.example.com/payments/activities:v1.2.4", activities.Spec.Template.Spec.Containers[0].Image)
	assert.Equal(t, temporaliov1alpha1.DefaultDeploymentStrategy(), activities.Spec.Strategy)
	assert.Equal(t, "activities", envValue(activities.Spec.Template.Spec.Containers[0], k8s.EnvTemporalWorkerGroup))
	assert.Equal(t, "workflows", envValue(workflows.Spec.Template.Spec.Containers[0], k8s.EnvTemporalWorkerGroup))
	withoutGroup := func(env []corev1.EnvVar) []corev1.EnvVar {
		return slices.DeleteFunc(slices.Clone(env), func(e corev1.EnvVar) bool { return e.Name == k8s.EnvTemporalWorkerGroup })
	}
	assert.Equal(t, withoutGroup(workflows.Spec.Template.Spec.Containers[0].Env), withoutGroup(activities.Spec.Template.Spec.Containers[0].Env),
		"groups differ only in TEMPORAL_WORKER_GROUP")

	single := identityFixture("")
	d := k8s.NewDeploymentWithOwnerRef(&single.TypeMeta, &single.ObjectMeta, &single.Spec, wdName, buildID, identityConnection, "")
	for _, e := range d.Spec.Template.Spec.Containers[0].Env {
		assert.NotEqual(t, k8s.EnvTemporalWorkerGroup, e.Name, "a spec without groups keeps its pod template unchanged")
	}

	for _, missing := range []string{"missing", temporaliov1alpha1.DefaultWorkerGroupName} {
		_, err = k8s.NewWorkerGroupDeploymentWithOwnerRef(&w.TypeMeta, &w.ObjectMeta, &w.Spec, wdName, buildID, missing, identityConnection, "")
		assert.Error(t, err, missing)
	}
}
