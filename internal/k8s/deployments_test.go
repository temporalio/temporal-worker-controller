// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package k8s_test

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/defaults"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/testhelpers"
	"go.temporal.io/sdk/contrib/envconfig"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestIsDeploymentHealthy(t *testing.T) {
	tests := []struct {
		name            string
		deployment      *appsv1.Deployment
		expectedHealthy bool
		expectedTimeNil bool
	}{
		{
			name: "healthy deployment",
			deployment: &appsv1.Deployment{
				Status: appsv1.DeploymentStatus{
					Conditions: []appsv1.DeploymentCondition{
						{
							Type:               appsv1.DeploymentAvailable,
							Status:             corev1.ConditionTrue,
							LastTransitionTime: metav1.NewTime(time.Now()),
						},
					},
				},
			},
			expectedHealthy: true,
			expectedTimeNil: false,
		},
		{
			name: "unhealthy deployment",
			deployment: &appsv1.Deployment{
				Status: appsv1.DeploymentStatus{
					Conditions: []appsv1.DeploymentCondition{
						{
							Type:   appsv1.DeploymentAvailable,
							Status: corev1.ConditionFalse,
						},
					},
				},
			},
			expectedHealthy: false,
			expectedTimeNil: true,
		},
		{
			name: "no conditions",
			deployment: &appsv1.Deployment{
				Status: appsv1.DeploymentStatus{
					Conditions: []appsv1.DeploymentCondition{},
				},
			},
			expectedHealthy: false,
			expectedTimeNil: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			healthy, healthySince := k8s.IsDeploymentHealthy(tt.deployment)
			assert.Equal(t, tt.expectedHealthy, healthy)
			if tt.expectedTimeNil {
				assert.Nil(t, healthySince)
			} else {
				assert.NotNil(t, healthySince)
			}
		})
	}
}

func TestGetDeploymentState(t *testing.T) {
	ctx := context.Background()

	// Create test WorkerDeployment owner
	owner := &temporaliov1alpha1.WorkerDeployment{
		TypeMeta: metav1.TypeMeta{
			APIVersion: "temporal.io/v1alpha1",
			Kind:       "WorkerDeployment",
		},
		ObjectMeta: metav1.ObjectMeta{
			Name:      "test-worker",
			Namespace: "default",
			UID:       types.UID("test-owner-uid"),
		},
	}

	// Create test deployments with proper owner references
	deploy1 := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-v1",
			Namespace: "default",
			Labels: map[string]string{
				k8s.BuildIDLabel: "v1",
			},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-2 * time.Hour)),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "temporal.io/v1alpha1",
					Kind:       "WorkerDeployment",
					Name:       "test-worker",
					UID:        "test-owner-uid",
					Controller: func() *bool { b := true; return &b }(),
				},
			},
		},
	}

	deploy2 := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-v2",
			Namespace: "default",
			Labels: map[string]string{
				k8s.BuildIDLabel: "v2",
			},
			CreationTimestamp: metav1.NewTime(time.Now().Add(-1 * time.Hour)),
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "temporal.io/v1alpha1",
					Kind:       "WorkerDeployment",
					Name:       "test-worker",
					UID:        "test-owner-uid",
					Controller: func() *bool { b := true; return &b }(),
				},
			},
		},
	}

	// Create deployment without build ID label (should be ignored)
	deployWithoutLabel := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "worker-no-label",
			Namespace: "default",
			OwnerReferences: []metav1.OwnerReference{
				{
					APIVersion: "temporal.io/v1alpha1",
					Kind:       "WorkerDeployment",
					Name:       "test-worker",
					UID:        "test-owner-uid",
					Controller: func() *bool { b := true; return &b }(),
				},
			},
		},
	}

	// Create scheme and fake client with field indexer
	scheme := runtime.NewScheme()
	_ = appsv1.AddToScheme(scheme)
	_ = corev1.AddToScheme(scheme)
	_ = temporaliov1alpha1.AddToScheme(scheme)

	fakeClient := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(owner, deploy1, deploy2, deployWithoutLabel).
		WithIndex(&appsv1.Deployment{}, k8s.DeployOwnerKey, func(rawObj client.Object) []string {
			deploy := rawObj.(*appsv1.Deployment)
			owner := metav1.GetControllerOf(deploy)
			if owner == nil {
				return nil
			}
			if owner.APIVersion != "temporal.io/v1alpha1" || owner.Kind != "WorkerDeployment" {
				return nil
			}
			return []string{owner.Name}
		}).
		Build()

	// Test the GetDeploymentState function
	state, err := k8s.GetDeploymentState(ctx, fakeClient, "default", "test-worker", "test-worker")
	require.NoError(t, err)

	// Verify the state is constructed correctly
	assert.NotNil(t, state)
	assert.Equal(t, 2, len(state.Deployments), "Should have 2 deployments (deployments without build ID label should be ignored)")
	assert.Equal(t, 2, len(state.DeploymentsByTime))
	assert.Equal(t, 2, len(state.DeploymentRefs))

	// Verify the content of the maps
	assert.Equal(t, "worker-v1", state.Deployments["v1"].Name)
	assert.Equal(t, "worker-v2", state.Deployments["v2"].Name)

	// Verify the deployments are sorted by creation time (oldest first)
	assert.Equal(t, "worker-v1", state.DeploymentsByTime[0].Name)
	assert.Equal(t, "worker-v2", state.DeploymentsByTime[1].Name)

	// Verify refs are correctly created
	assert.Equal(t, "worker-v1", state.DeploymentRefs["v1"].Name)
	assert.Equal(t, "worker-v2", state.DeploymentRefs["v2"].Name)
}

func TestGenerateBuildID(t *testing.T) {
	digest := "a428de44a9059f31a59237a5881c2d2cffa93757d99026156e4ea544577ab7f3"
	tests := []struct {
		name            string
		generateInputs  func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment)
		expectedPrefix  string
		expectedHashLen int
		expectEquality  bool // if true, both build ids should be equal
	}{
		{
			name: "same image different pod specs",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				img := "my.test_image"
				pod1 := testhelpers.MakePodSpec([]corev1.Container{{Image: img}}, map[string]string{"pod": "1"}, "")
				pod2 := testhelpers.MakePodSpec([]corev1.Container{{Image: img}}, map[string]string{"pod": "2"}, "")

				twd1 := testhelpers.MakeWD("", "", 1, pod1, nil, nil, nil)
				twd2 := testhelpers.MakeWD("", "", 1, pod2, nil, nil, nil)
				return twd1, twd2
			},
			expectedPrefix:  "my.test_image",
			expectedHashLen: 4,
			expectEquality:  false, // should be different
		},
		{
			name: "same pod specs different TWD spec",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				img := "my.test_image"
				pod := testhelpers.MakePodSpec([]corev1.Container{{Image: img}}, nil, "")
				twd1 := testhelpers.MakeWD("", "", 1, pod, nil, nil, nil)
				twd2 := testhelpers.MakeWD("", "", 2, pod, nil, nil, nil)
				return twd1, twd2
			},
			expectedPrefix:  "my.test_image",
			expectedHashLen: 4,
			expectEquality:  true, // should be the same
		},
		{
			name: "no containers",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				twd := testhelpers.MakeWD("", "", 1, testhelpers.MakePodSpec(nil, nil, ""), nil, nil, nil)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  "",
			expectedHashLen: 10, // expect long hash no prefix
			expectEquality:  false,
		},
		{
			name: "empty image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				twd := testhelpers.MakeWDWithImage("", "", "")
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  "",
			expectedHashLen: 10, // expect long hash no prefix
			expectEquality:  false,
		},
		{
			name: "tagged digest image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				taggedDigestImg := "docker.io/library/busybox:latest@sha256:" + digest
				twd := testhelpers.MakeWDWithImage("", "", taggedDigestImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  "latest",
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "tagged named image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				taggedNamedImg := "docker.io/library/busybox:latest"
				twd := testhelpers.MakeWDWithImage("", "", taggedNamedImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  "latest",
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "digested image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				digestedImg := "docker.io@sha256:" + digest
				twd := testhelpers.MakeWDWithImage("", "", digestedImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  digest[:k8s.MaxBuildIDLen-5],
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "digested named image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				digestedNamedImg := "docker.io/library/busybo@sha256:" + digest
				twd := testhelpers.MakeWDWithImage("", "", digestedNamedImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  digest[:k8s.MaxBuildIDLen-5],
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "named image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				namedImg := "docker.io/library/busybox"
				twd := testhelpers.MakeWDWithImage("", "", namedImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  "library-busybox",
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "illegal chars image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				illegalCharsImg := "this.is.my_weird/image"
				twd := testhelpers.MakeWDWithImage("", "", illegalCharsImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  "this.is.my_weird-image",
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "long image",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				longImg := "ThisIsAVeryLongHumanReadableImage_ThisIsAVeryLongHumanReadableImage_ThisIsAVeryLongHumanReadableImage" // 101 chars
				twd := testhelpers.MakeWDWithImage("", "", longImg)
				return twd, nil // only check 1 result, no need to compare
			},
			expectedPrefix:  k8s.TruncateString("ThisIsAVeryLongHumanReadableImage_ThisIsAVeryLongHumanReadableImage_ThisIsAVeryLongHumanReadableImage"[:k8s.MaxBuildIDLen-5], -1),
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "spec buildID override",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				twd := testhelpers.MakeWDWithImage("", "", "some-image")
				twd.Spec.WorkerOptions.UnsafeCustomBuildID = "manual-override-v1"
				return twd, nil
			},
			expectedPrefix:  "manual-override-v1",
			expectedHashLen: 2, // "v1" is length 2.
			// The override returns cleanBuildID(buildIDValue).
			// If buildID is "manual-override-v1", cleanBuildID returns "manual-override-v1".
			// split by "-" gives ["manual", "override", "v1"]. last element is "v1", len is 2.
			expectEquality: false,
		},
		{
			name: "spec buildID override stability",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				// Two TWDs with DIFFERENT images but SAME buildID
				twd1 := testhelpers.MakeWDWithImage("", "", "image-v1")
				twd1.Spec.WorkerOptions.UnsafeCustomBuildID = "stable-id"

				twd2 := testhelpers.MakeWDWithImage("", "", "image-v2")
				twd2.Spec.WorkerOptions.UnsafeCustomBuildID = "stable-id"
				return twd1, twd2
			},
			expectedPrefix:  "stable-id",
			expectedHashLen: 2, // "id" has len 2
			expectEquality:  true,
		},
		{
			name: "spec buildID override with long value is truncated",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				// 72 char buildID - should be truncated to 63
				longBuildID := "this-is-a-very-long-build-id-value-that-exceeds-63-characters-limit"
				twd := testhelpers.MakeWDWithImage("", "", "some-image")
				twd.Spec.WorkerOptions.UnsafeCustomBuildID = longBuildID
				return twd, nil
			},
			expectedPrefix:  "this-is-a-very-long-build-id-value-that-exceeds-63-characters-l",
			expectedHashLen: 1, // "l" has len 1
			expectEquality:  false,
		},
		{
			name: "spec buildID override with empty value falls back to hash",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				twd := testhelpers.MakeWDWithImage("", "", "fallback-image")
				twd.Spec.WorkerOptions.UnsafeCustomBuildID = "" // empty UnsafeCustomBuildID
				return twd, nil
			},
			expectedPrefix:  "fallback-image", // Falls back to image-based build ID
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "spec buildID override with only invalid chars falls back to hash",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				twd := testhelpers.MakeWDWithImage("", "", "fallback-image2")
				twd.Spec.WorkerOptions.UnsafeCustomBuildID = "###$$$%%%" // all invalid chars
				return twd, nil
			},
			expectedPrefix:  "fallback-image2", // Falls back to image-based build ID
			expectedHashLen: 4,
			expectEquality:  false,
		},
		{
			name: "spec buildID override trims leading and trailing separators",
			generateInputs: func() (*temporaliov1alpha1.WorkerDeployment, *temporaliov1alpha1.WorkerDeployment) {
				twd := testhelpers.MakeWDWithImage("", "", "some-image")
				twd.Spec.WorkerOptions.UnsafeCustomBuildID = "---my-build-id---" // leading/trailing dashes
				return twd, nil
			},
			expectedPrefix:  "my-build-id", // dashes trimmed
			expectedHashLen: 2,             // "id" has len 2
			expectEquality:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			twd1, twd2 := tt.generateInputs()

			var build1, build2 string
			if twd1 != nil {
				build1 = k8s.ComputeBuildID(twd1)
				verifyBuildID(t, build1, tt.expectedPrefix, tt.expectedHashLen)
			}
			if twd2 != nil {
				build2 = k8s.ComputeBuildID(twd2)
				verifyBuildID(t, build2, tt.expectedPrefix, tt.expectedHashLen)
			}

			// Check equality based on test case
			if tt.expectEquality {
				assert.Equal(t, build1, build2, "Build IDs should be equal for same pod spec")
			} else {
				assert.NotEqual(t, build1, build2, "Build IDs should be different for different pod specs")
			}
		})
	}
}

func verifyBuildID(t *testing.T, build, expectedPrefix string, expectedHashLen int) {
	assert.Truef(t, strings.HasPrefix(build, expectedPrefix), "expected prefix %s in build %s", expectedPrefix, build)
	assert.LessOrEqual(t, len(build), k8s.MaxBuildIDLen)
	assert.Equalf(t, k8s.TruncateString(build, -1), build, "expected build %s to be truncated", build)
	split := strings.Split(build, k8s.ResourceNameSeparator)
	assert.Equalf(t, expectedHashLen, len(split[len(split)-1]), "expected build %s to have %d-digit hash suffix", build, expectedHashLen)
}

func TestComputeVersionedDeploymentName(t *testing.T) {
	tests := []struct {
		name         string
		baseName     string
		buildID      string
		expectedName string
	}{
		{
			name:         "simple base and build ID",
			baseName:     "worker-name",
			buildID:      "abc123",
			expectedName: "worker-name-abc123",
		},
		{
			name:         "build ID with dots/dashes",
			baseName:     "worker-name",
			buildID:      "image-v2.1.0-a1b2c3d4",
			expectedName: "worker-name-image-v2-1-0-a1b2c3d4",
		},
		{
			name:         "uppercase characters in build ID are lowercased",
			baseName:     "worker-name",
			buildID:      "master--HEAD",
			expectedName: "worker-name-master--head",
		},
		{
			name:         "exceed max length",
			baseName:     "worker-name-0123456789-0123456789",
			buildID:      "image-v2.1.0-0123456789-0123456789",
			expectedName: "worker-nam-image-v2-1-9c4f60cc97",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := k8s.ComputeVersionedDeploymentName(tt.baseName, tt.buildID)
			assert.Equal(t, tt.expectedName, result)
			assert.LessOrEqual(t, len(result), k8s.MaxDeploymentNameLen)
			assert.Equal(t, result, k8s.CleanStringForDNS(result))

			if name := tt.baseName + k8s.ResourceNameSeparator + tt.buildID; len(name) <= k8s.MaxDeploymentNameLen {
				// Verify it ends with the build ID
				assert.True(t, strings.HasSuffix(result, k8s.ResourceNameSeparator+k8s.CleanStringForDNS(tt.buildID)),
					"versioned deployment name should end with '-cleaned(buildID)'")

				// Verify it starts with the base name
				assert.True(t, strings.HasPrefix(result, tt.baseName),
					"versioned deployment name should start with baseName")
			} else { // we had to truncate the baseName
				// Verify it contains the build ID
				assert.True(t, strings.Contains(result, k8s.ResourceNameSeparator+k8s.CleanStringForDNS(tt.buildID[:10])),
					"versioned deployment name should end with '-cleaned(buildID)'")

				// Verify it starts with the truncated base name
				assert.True(t, strings.HasPrefix(result, k8s.CleanStringForDNS(tt.baseName[:10])),
					"versioned deployment name should start with baseName")

				// Verify it ends with the hash suffix
				assert.True(t, strings.HasSuffix(result, k8s.ResourceNameSeparator+k8s.HashString(name)[:10]),
					fmt.Sprintf("versioned deployment name '%s' should end with hash suffix '%s'",
						result, k8s.HashString(name)))
			}

		})
	}
}

func TestComputeWorkerDeploymentName_Integration_WithVersionedName(t *testing.T) {
	// Integration test showing the naming pipeline from WorkerDeployment to final K8s Deployment name
	twd := &temporaliov1alpha1.WorkerDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "hello-world",
			Namespace: "demo",
		},
		Spec: temporaliov1alpha1.WorkerDeploymentSpec{
			Template: &corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Image: "temporal/hello-world:v1.0.0",
						},
					},
				},
			},
		},
	}

	// Test the full pipeline: WorkerDeployment -> worker deployment name -> versioned deployment name
	workerDeploymentName := k8s.ComputeWorkerDeploymentName(twd)
	buildID := k8s.ComputeBuildID(twd)
	versionedName := k8s.ComputeVersionedDeploymentName(twd.Name, buildID)

	// Verify the expected formats
	assert.Equal(t, "demo"+k8s.WorkerDeploymentNameSeparator+"hello-world", workerDeploymentName)
	assert.True(t, strings.HasPrefix(versionedName, "hello-world-"))
	assert.True(t, strings.Contains(versionedName, k8s.CleanStringForDNS("v1.0.0")), "versioned name should contain cleaned image tag")
}

// TestNewDeploymentWithPodAnnotations tests that every new pod created has a connection spec hash annotation
func TestNewDeploymentWithPodAnnotations(t *testing.T) {
	connection := temporaliov1alpha1.ConnectionSpec{
		HostPort:           "localhost:7233",
		MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "my-secret"},
	}

	deployment := k8s.NewDeploymentWithOwnerRef(
		&metav1.TypeMeta{},
		&metav1.ObjectMeta{Name: "test", Namespace: "default"},
		&temporaliov1alpha1.WorkerDeploymentSpec{},
		"test-deployment",
		"build123",
		connection,
		"",
	)

	expectedHash := k8s.ComputeConnectionSpecHash(connection)
	actualHash := deployment.Spec.Template.Annotations[k8s.ConnectionSpecHashAnnotation]

	assert.Equal(t, expectedHash, actualHash, "Deployment should have correct connection spec hash annotation")
}

func TestNewDeploymentWithOwnerRef_Labels(t *testing.T) {
	deployment := k8s.NewDeploymentWithOwnerRef(
		&metav1.TypeMeta{},
		&metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
		&temporaliov1alpha1.WorkerDeploymentSpec{
			DeploymentLabels: map[string]string{"team": "payments"},
		},
		"test-deployment",
		"build123",
		temporaliov1alpha1.ConnectionSpec{},
		"",
	)

	assert.Equal(t, "test-worker", deployment.Labels[k8s.WorkerDeploymentNameLabel])
	assert.Equal(t, "build123", deployment.Labels[k8s.BuildIDLabel])
	assert.Equal(t, "payments", deployment.Labels["team"])
	assert.NotContains(t, deployment.Spec.Template.Labels, "team", "deployment labels must not leak into pod labels")
	assert.Equal(t, "team", deployment.Annotations[k8s.ManagedDeploymentLabelsAnnotation])
	assert.NotContains(t, deployment.Spec.Template.Annotations, k8s.ManagedDeploymentLabelsAnnotation,
		"a pod template change would roll the pods")
	assert.Equal(t, map[string]string{
		k8s.WorkerDeploymentNameLabel: "test-worker",
		k8s.BuildIDLabel:              "build123",
	}, deployment.Spec.Selector.MatchLabels)
}

func TestNewWorkerGroupDeploymentWithOwnerRef_GroupLabels(t *testing.T) {
	template := corev1.PodTemplateSpec{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Image: "worker:v1"}}}}
	spec := &temporaliov1alpha1.WorkerDeploymentSpec{WorkerGroups: []temporaliov1alpha1.WorkerGroup{
		{Name: "workflows", Deployment: appsv1.DeploymentSpec{Template: template}, DeploymentLabels: map[string]string{"team": "orders"}},
		{Name: "activities", Deployment: appsv1.DeploymentSpec{Template: template}},
	}}
	build := func(group string) *appsv1.Deployment {
		d, err := k8s.NewWorkerGroupDeploymentWithOwnerRef(&metav1.TypeMeta{}, &metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
			spec, "test-deployment", "build123", group, temporaliov1alpha1.ConnectionSpec{}, "")
		require.NoError(t, err)
		return d
	}

	workflows := build("workflows")
	assert.Equal(t, "orders", workflows.Labels["team"])
	assert.Equal(t, "workflows", workflows.Labels[k8s.WorkerGroupLabel])
	assert.Equal(t, "team", workflows.Annotations[k8s.ManagedDeploymentLabelsAnnotation])

	activities := build("activities")
	assert.NotContains(t, activities.Labels, "team")
	assert.NotContains(t, activities.Annotations, k8s.ManagedDeploymentLabelsAnnotation)
}

func TestApplyDeploymentLabels(t *testing.T) {
	selector := map[string]string{
		k8s.WorkerDeploymentNameLabel: "test-worker",
		k8s.BuildIDLabel:              "build123",
	}
	tests := map[string]struct {
		labels      map[string]string
		managed     string
		desired     map[string]string
		wantLabels  map[string]string
		wantManaged string
		wantChanged bool
	}{
		"adds labels to a Deployment created before the field existed": {
			labels:      map[string]string{"argocd": "x"},
			desired:     map[string]string{"team": "payments"},
			wantLabels:  map[string]string{"argocd": "x", "team": "payments"},
			wantManaged: "team",
			wantChanged: true,
		},
		"updates a changed value": {
			labels:      map[string]string{"team": "payments"},
			managed:     "team",
			desired:     map[string]string{"team": "billing"},
			wantLabels:  map[string]string{"team": "billing"},
			wantManaged: "team",
			wantChanged: true,
		},
		"removes a key dropped from the spec and keeps labels other tools added": {
			labels:      map[string]string{"team": "payments", "opt-out": "true", "argocd": "x"},
			managed:     "opt-out,team",
			desired:     map[string]string{"team": "payments"},
			wantLabels:  map[string]string{"team": "payments", "argocd": "x"},
			wantManaged: "team",
			wantChanged: true,
		},
		"removes the annotation when the spec is emptied": {
			labels:      map[string]string{"team": "payments"},
			managed:     "team",
			wantLabels:  map[string]string{},
			wantChanged: true,
		},
		"never overrides or removes selector labels": {
			managed:     k8s.BuildIDLabel,
			desired:     map[string]string{k8s.BuildIDLabel: "user-supplied"},
			wantLabels:  map[string]string{},
			wantChanged: true,
		},
		"reports no change when in sync": {
			labels:      map[string]string{"b": "2", "a": "1"},
			managed:     "a,b",
			desired:     map[string]string{"a": "1", "b": "2"},
			wantLabels:  map[string]string{"a": "1", "b": "2"},
			wantManaged: "a,b",
		},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			labels := maps.Clone(selector)
			maps.Copy(labels, tc.labels)
			deployment := &appsv1.Deployment{
				ObjectMeta: metav1.ObjectMeta{Labels: labels, Annotations: map[string]string{"other": "kept"}},
				Spec:       appsv1.DeploymentSpec{Selector: &metav1.LabelSelector{MatchLabels: maps.Clone(selector)}},
			}
			if tc.managed != "" {
				deployment.Annotations[k8s.ManagedDeploymentLabelsAnnotation] = tc.managed
			}

			changed := k8s.ApplyDeploymentLabels(deployment, tc.desired)

			wantLabels := maps.Clone(selector)
			maps.Copy(wantLabels, tc.wantLabels)
			assert.Equal(t, tc.wantChanged, changed)
			assert.Equal(t, wantLabels, deployment.Labels)
			assert.Equal(t, tc.wantManaged, deployment.Annotations[k8s.ManagedDeploymentLabelsAnnotation])
			assert.Equal(t, "kept", deployment.Annotations["other"])
		})
	}
}

func TestNewDeploymentWithOwnerRef_Strategy(t *testing.T) {
	defaultMaxUnavailable := intstr.FromString(defaults.DeploymentMaxUnavailable)
	defaultMaxSurge := intstr.FromString(defaults.DeploymentMaxSurge)

	t.Run("empty rollout strategy uses RollingUpdate deployment strategy and Kubernetes defaults", func(t *testing.T) {
		deployment := k8s.NewDeploymentWithOwnerRef(
			&metav1.TypeMeta{},
			&metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
			&temporaliov1alpha1.WorkerDeploymentSpec{},
			"test-deployment",
			"build123",
			temporaliov1alpha1.ConnectionSpec{},
			"",
		)

		expected := appsv1.DeploymentStrategy{
			Type: appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{
				MaxUnavailable: &defaultMaxUnavailable,
				MaxSurge:       &defaultMaxSurge,
			},
		}
		assert.Equal(t, expected, deployment.Spec.Strategy)
	})
}

func TestComputeConnectionSpecHash(t *testing.T) {
	t.Run("generates non-empty hash for valid connection spec", func(t *testing.T) {
		spec := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "my-tls-secret"},
		}

		result := k8s.ComputeConnectionSpecHash(spec)
		assert.NotEmpty(t, result, "Hash should not be empty for valid spec")
		assert.Len(t, result, 64, "SHA256 hash should be 64 characters") // hex encoded SHA256
	})

	t.Run("returns empty hash when hostport is empty", func(t *testing.T) {
		spec := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "secret"},
		}

		result := k8s.ComputeConnectionSpecHash(spec)
		assert.Empty(t, result, "Hash should be empty when hostport is empty")
	})

	t.Run("is deterministic - same input produces same hash", func(t *testing.T) {
		spec := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "my-secret"},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec)
		hash2 := k8s.ComputeConnectionSpecHash(spec)

		assert.Equal(t, hash1, hash2, "Same input should produce identical hashes")
	})

	t.Run("different hostports produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "same-secret"},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "different-host:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "same-secret"},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Different hostports should produce different hashes")
	})

	t.Run("different TLS server names produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				ServerName: "server1.example.com",
			},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				ServerName: "server2.example.com",
			},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Different TLS server names should produce different hashes")
	})

	t.Run("different mTLS secrets produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "secret1"},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "secret2"},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Different mTLS secrets should produce different hashes")
	})

	t.Run("empty mTLS secret vs non-empty produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: nil,
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "localhost:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "some-secret"},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Empty vs non-empty mTLS secret should produce different hashes")
		assert.NotEmpty(t, hash1, "Hash should still be generated even with empty mTLS secret")
	})

	t.Run("different API key secrets produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret1"},
				Key:                  "api-key1"},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret2"},
				Key:                  "api-key2"},
		}
		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Different API key secrets should produce different hashes")
	})

	t.Run("empty API key secret vs non-empty produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort:        "localhost:7233",
			APIKeySecretRef: nil,
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
		}
		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Empty vs non-empty API key secret should produce different hashes")
		assert.NotEmpty(t, hash1, "Hash should still be generated even with empty API key secret")
	})

	t.Run("same API key secret name produce the same hash", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.Equal(t, hash1, hash2, "Same API key secret name should produce the same hash")
	})

	t.Run("different CA cert secrets produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: "ca-secret-1"},
			},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: "ca-secret-2"},
			},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Different CA cert secrets should produce different hashes")
	})

	t.Run("empty CA cert secret vs non-empty produce different hashes", func(t *testing.T) {
		spec1 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
		}
		spec2 := temporaliov1alpha1.ConnectionSpec{
			HostPort: "localhost:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "secret"},
				Key:                  "api-key"},
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: "ca-secret"},
			},
		}

		hash1 := k8s.ComputeConnectionSpecHash(spec1)
		hash2 := k8s.ComputeConnectionSpecHash(spec2)

		assert.NotEqual(t, hash1, hash2, "Empty vs non-empty CA cert secret should produce different hashes")
	})

	t.Run("service account token audience and expiration change the hash", func(t *testing.T) {
		base := temporaliov1alpha1.ConnectionSpec{
			HostPort:            "localhost:7233",
			ServiceAccountToken: &temporaliov1alpha1.ServiceAccountTokenAuth{Audience: "temporal"},
		}
		otherAudience := base
		otherAudience.ServiceAccountToken = &temporaliov1alpha1.ServiceAccountTokenAuth{Audience: "other"}
		expiration := int64(7200)
		otherExpiration := base
		otherExpiration.ServiceAccountToken = &temporaliov1alpha1.ServiceAccountTokenAuth{
			Audience:          "temporal",
			ExpirationSeconds: &expiration,
		}
		explicitDefault := base
		defaultExpiration := temporaliov1alpha1.DefaultServiceAccountTokenExpirationSeconds
		explicitDefault.ServiceAccountToken = &temporaliov1alpha1.ServiceAccountTokenAuth{
			Audience:          "temporal",
			ExpirationSeconds: &defaultExpiration,
		}

		assert.NotEqual(t, k8s.ComputeConnectionSpecHash(base), k8s.ComputeConnectionSpecHash(otherAudience))
		assert.NotEqual(t, k8s.ComputeConnectionSpecHash(base), k8s.ComputeConnectionSpecHash(otherExpiration))
		assert.Equal(t, k8s.ComputeConnectionSpecHash(base), k8s.ComputeConnectionSpecHash(explicitDefault))
	})

}

func TestApplyControllerPodSpecModifications(t *testing.T) {
	newPodSpec := func() *corev1.PodSpec {
		return &corev1.PodSpec{
			Containers: []corev1.Container{{Name: "worker"}},
		}
	}
	getEnv := func(c corev1.Container, name string) (corev1.EnvVar, bool) {
		for _, e := range c.Env {
			if e.Name == name {
				return e, true
			}
		}
		return corev1.EnvVar{}, false
	}
	hasMount := func(c corev1.Container, name string) bool {
		for _, m := range c.VolumeMounts {
			if m.Name == name {
				return true
			}
		}
		return false
	}
	hasVolume := func(spec *corev1.PodSpec, name string) (corev1.Volume, bool) {
		for _, v := range spec.Volumes {
			if v.Name == name {
				return v, true
			}
		}
		return corev1.Volume{}, false
	}

	t.Run("API key auth with CA cert mounts the CA secret and sets TLS env vars", func(t *testing.T) {
		podSpec := newPodSpec()
		connection := temporaliov1alpha1.ConnectionSpec{
			HostPort: "temporal.internal:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "api-key-secret"},
				Key:                  "api-key",
			},
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: "my-ca-secret"},
			},
		}

		k8s.ApplyControllerPodSpecModifications(podSpec, connection, "test-namespace", "test-worker", "v1", "", "")
		c := podSpec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok, "TEMPORAL_TLS must be set when a CA cert is configured")
		assert.Equal(t, "true", e.Value)

		e, ok = getEnv(c, "TEMPORAL_TLS_SERVER_CA_CERT_PATH")
		require.True(t, ok, "TEMPORAL_TLS_SERVER_CA_CERT_PATH must be set")
		assert.Equal(t, "/etc/temporal/tls-ca/ca.crt", e.Value)

		assert.True(t, hasMount(c, "temporal-tls-ca"), "worker pod must mount the CA secret")

		vol, ok := hasVolume(podSpec, "temporal-tls-ca")
		require.True(t, ok, "pod spec must have the CA cert volume")
		require.NotNil(t, vol.Secret)
		assert.Equal(t, "my-ca-secret", vol.Secret.SecretName)

		// API key env var must still be present alongside the CA config.
		_, ok = getEnv(c, "TEMPORAL_API_KEY")
		assert.True(t, ok)
	})

	t.Run("no-credentials auth with CA cert still enables TLS", func(t *testing.T) {
		podSpec := newPodSpec()
		connection := temporaliov1alpha1.ConnectionSpec{
			HostPort: "temporal.internal:7233",
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: "my-ca-secret"},
			},
		}

		k8s.ApplyControllerPodSpecModifications(podSpec, connection, "test-namespace", "test-worker", "v1", "", "")
		c := podSpec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok, "NO_CREDENTIALS mode must still get TEMPORAL_TLS=true when a CA cert is configured")
		assert.Equal(t, "true", e.Value)

		_, ok = getEnv(c, "TEMPORAL_TLS_SERVER_CA_CERT_PATH")
		assert.True(t, ok)
		assert.True(t, hasMount(c, "temporal-tls-ca"))
	})

	t.Run("worker group is set only when given", func(t *testing.T) {
		connection := temporaliov1alpha1.ConnectionSpec{HostPort: "temporal.internal:7233"}

		podSpec := newPodSpec()
		k8s.ApplyControllerPodSpecModifications(podSpec, connection, "test-namespace", "test-worker", "v1", "activities", "")
		e, ok := getEnv(podSpec.Containers[0], "TEMPORAL_WORKER_GROUP")
		require.True(t, ok)
		assert.Equal(t, "activities", e.Value)

		podSpec = newPodSpec()
		k8s.ApplyControllerPodSpecModifications(podSpec, connection, "test-namespace", "test-worker", "v1", "", "")
		_, ok = getEnv(podSpec.Containers[0], "TEMPORAL_WORKER_GROUP")
		assert.False(t, ok)
	})

	t.Run("no CA cert configured means no CA volume or mount", func(t *testing.T) {
		podSpec := newPodSpec()
		connection := temporaliov1alpha1.ConnectionSpec{
			HostPort: "temporal.internal:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "api-key-secret"},
				Key:                  "api-key",
			},
		}

		k8s.ApplyControllerPodSpecModifications(podSpec, connection, "test-namespace", "test-worker", "v1", "", "")
		c := podSpec.Containers[0]

		_, ok := getEnv(c, "TEMPORAL_TLS_SERVER_CA_CERT_PATH")
		assert.False(t, ok)
		assert.False(t, hasMount(c, "temporal-tls-ca"))
		_, ok = hasVolume(podSpec, "temporal-tls-ca")
		assert.False(t, ok)
	})

	t.Run("service account token projects a volume and points TEMPORAL_API_KEY_FILE at it", func(t *testing.T) {
		podSpec := newPodSpec()
		expiration := int64(1800)
		connection := temporaliov1alpha1.ConnectionSpec{
			HostPort: "temporal.internal:7233",
			ServiceAccountToken: &temporaliov1alpha1.ServiceAccountTokenAuth{
				Audience:          "temporal",
				ExpirationSeconds: &expiration,
			},
		}

		k8s.ApplyControllerPodSpecModifications(podSpec, connection, "test-namespace", "test-worker", "v1", "", "")
		c := podSpec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_API_KEY_FILE")
		require.True(t, ok)
		assert.Equal(t, "/var/run/secrets/temporal.io/serviceaccount/token", e.Value)
		_, ok = getEnv(c, "TEMPORAL_API_KEY")
		assert.False(t, ok)

		e, ok = getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok)
		assert.Equal(t, "true", e.Value)

		assert.True(t, hasMount(c, "temporal-sa-token"))
		vol, ok := hasVolume(podSpec, "temporal-sa-token")
		require.True(t, ok)
		require.NotNil(t, vol.Projected)
		require.Len(t, vol.Projected.Sources, 1)
		token := vol.Projected.Sources[0].ServiceAccountToken
		require.NotNil(t, token)
		assert.Equal(t, "temporal", token.Audience)
		require.NotNil(t, token.ExpirationSeconds)
		assert.Equal(t, int64(1800), *token.ExpirationSeconds)
		assert.Equal(t, "token", token.Path)
	})
}

func TestComputePodTemplateSpecHash(t *testing.T) {
	t.Run("generates non-empty hash for valid template", func(t *testing.T) {
		template := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "worker", Image: "test:v1"},
				},
			},
		}
		result := k8s.ComputePodTemplateSpecHash(template)
		assert.NotEmpty(t, result)
		assert.Len(t, result, 64) // SHA256 hex encoded
	})

	t.Run("is deterministic - same input produces same hash", func(t *testing.T) {
		template := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "worker", Image: "test:v1"},
				},
			},
		}
		hash1 := k8s.ComputePodTemplateSpecHash(template)
		hash2 := k8s.ComputePodTemplateSpecHash(template)
		assert.Equal(t, hash1, hash2)
	})

	t.Run("different images produce different hashes", func(t *testing.T) {
		template1 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "worker", Image: "test:v1"}},
			},
		}
		template2 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "worker", Image: "test:v2"}},
			},
		}
		hash1 := k8s.ComputePodTemplateSpecHash(template1)
		hash2 := k8s.ComputePodTemplateSpecHash(template2)
		assert.NotEqual(t, hash1, hash2)
	})

	t.Run("different env vars produce different hashes", func(t *testing.T) {
		template1 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "worker", Image: "test:v1", Env: []corev1.EnvVar{{Name: "FOO", Value: "bar"}}},
				},
			},
		}
		template2 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "worker", Image: "test:v1", Env: []corev1.EnvVar{{Name: "FOO", Value: "baz"}}},
				},
			},
		}
		hash1 := k8s.ComputePodTemplateSpecHash(template1)
		hash2 := k8s.ComputePodTemplateSpecHash(template2)
		assert.NotEqual(t, hash1, hash2)
	})

	t.Run("different commands produce different hashes", func(t *testing.T) {
		template1 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "worker", Image: "test:v1", Command: []string{"./old-cmd"}},
				},
			},
		}
		template2 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{Name: "worker", Image: "test:v1", Command: []string{"./new-cmd"}},
				},
			},
		}
		hash1 := k8s.ComputePodTemplateSpecHash(template1)
		hash2 := k8s.ComputePodTemplateSpecHash(template2)
		assert.NotEqual(t, hash1, hash2)
	})

	t.Run("different volumes produce different hashes", func(t *testing.T) {
		template1 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "worker", Image: "test:v1"}},
				Volumes:    []corev1.Volume{{Name: "vol1"}},
			},
		}
		template2 := corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{{Name: "worker", Image: "test:v1"}},
				Volumes:    []corev1.Volume{{Name: "vol2"}},
			},
		}
		hash1 := k8s.ComputePodTemplateSpecHash(template1)
		hash2 := k8s.ComputePodTemplateSpecHash(template2)
		assert.NotEqual(t, hash1, hash2)
	})
}

func TestNewDeploymentWithOwnerRef_EnvironmentVariablesAndVolumes(t *testing.T) {
	tests := map[string]struct {
		connection        temporaliov1alpha1.ConnectionSpec
		expectedEnvVars   map[string]string
		unexpectedEnvVars []string
	}{
		"without mTLS": {
			connection: temporaliov1alpha1.ConnectionSpec{
				HostPort: "localhost:7233",
			},
			expectedEnvVars: map[string]string{
				"TEMPORAL_ADDRESS":         "localhost:7233",
				"TEMPORAL_NAMESPACE":       "test-namespace",
				"TEMPORAL_DEPLOYMENT_NAME": "test-deployment",
				"TEMPORAL_WORKER_BUILD_ID": "test-build-id",
			},
			unexpectedEnvVars: []string{"TEMPORAL_TLS", "TEMPORAL_TLS_CLIENT_KEY_PATH", "TEMPORAL_TLS_CLIENT_CERT_PATH"},
		},
		"with mTLS": {
			connection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           "mtls.localhost:7233",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "my-tls-secret"},
			},
			expectedEnvVars: map[string]string{
				"TEMPORAL_ADDRESS":              "mtls.localhost:7233",
				"TEMPORAL_NAMESPACE":            "test-namespace",
				"TEMPORAL_DEPLOYMENT_NAME":      "test-deployment",
				"TEMPORAL_WORKER_BUILD_ID":      "test-build-id",
				"TEMPORAL_TLS":                  "true",
				"TEMPORAL_TLS_CLIENT_KEY_PATH":  "/etc/temporal/tls/tls.key",
				"TEMPORAL_TLS_CLIENT_CERT_PATH": "/etc/temporal/tls/tls.crt",
			},
			unexpectedEnvVars: []string{},
		},
		"with TLS server name": {
			connection: temporaliov1alpha1.ConnectionSpec{
				HostPort: "temporal-nlb.example.com:443",
				TLS: &temporaliov1alpha1.ConnectionTLSConfig{
					ServerName: "temporal-cloud.example.com",
				},
			},
			expectedEnvVars: map[string]string{
				"TEMPORAL_ADDRESS":         "temporal-nlb.example.com:443",
				"TEMPORAL_NAMESPACE":       "test-namespace",
				"TEMPORAL_DEPLOYMENT_NAME": "test-deployment",
				"TEMPORAL_WORKER_BUILD_ID": "test-build-id",
				"TEMPORAL_TLS_SERVER_NAME": "temporal-cloud.example.com",
			},
			unexpectedEnvVars: []string{},
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &temporaliov1alpha1.WorkerDeploymentSpec{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "worker",
								Image: "temporal/worker:latest",
							},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace: "test-namespace",
				},
			}

			deployment := k8s.NewDeploymentWithOwnerRef(
				&metav1.TypeMeta{},
				&metav1.ObjectMeta{Name: "test", Namespace: "default"},
				spec,
				"test-deployment",
				"test-build-id",
				tt.connection,
				"",
			)

			// Verify expected environment variables are present
			container := deployment.Spec.Template.Spec.Containers[0]
			envMap := make(map[string]string)
			for _, env := range container.Env {
				envMap[env.Name] = env.Value
			}

			for expectedKey, expectedValue := range tt.expectedEnvVars {
				actualValue, exists := envMap[expectedKey]
				assert.True(t, exists, "Environment variable %s should be present", expectedKey)
				assert.Equal(t, expectedValue, actualValue, "Environment variable %s should have correct value", expectedKey)
			}

			// Verify unexpected environment variables are not present
			for _, unexpectedKey := range tt.unexpectedEnvVars {
				value, exists := envMap[unexpectedKey]
				assert.False(t, exists, "Environment variable %s should not be present, but found value: %s", unexpectedKey, value)
			}

			// For mTLS case, verify volume mounts and volumes are configured
			if tt.connection.MutualTLSSecretRef != nil {
				assert.Len(t, container.VolumeMounts, 1)
				assert.Equal(t, "temporal-tls", container.VolumeMounts[0].Name)
				assert.Equal(t, "/etc/temporal/tls", container.VolumeMounts[0].MountPath)

				assert.Len(t, deployment.Spec.Template.Spec.Volumes, 1)
				assert.Equal(t, "temporal-tls", deployment.Spec.Template.Spec.Volumes[0].Name)
				assert.Equal(t, tt.connection.MutualTLSSecretRef.Name, deployment.Spec.Template.Spec.Volumes[0].VolumeSource.Secret.SecretName)
			}
		})
	}
}

// createTestCerts generates a self-signed certificate and private key for testing purposes.
// WARNING: This uses a lighter-weight 1024-bit RSA key for faster test execution.
// DO NOT copy this for production use - use 2048-bit or higher keys for security.
func createTestCerts(t *testing.T) (certPath, keyPath string) {
	t.Helper()

	// Create temp directory for certificate files
	tempDir := t.TempDir()
	certPath = filepath.Join(tempDir, "client.pem")
	keyPath = filepath.Join(tempDir, "client.key")

	// Generate a self-signed certificate for testing (using 2048-bit for security)
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)

	template := x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject: pkix.Name{
			CommonName: "test",
		},
		NotBefore:   time.Now(),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth, x509.ExtKeyUsageClientAuth},
	}

	certDER, err := x509.CreateCertificate(rand.Reader, &template, &template, &privateKey.PublicKey, privateKey)
	require.NoError(t, err)

	// Write certificate file directly
	certFile, err := os.Create(certPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, certFile.Close()) })
	require.NoError(t, pem.Encode(certFile, &pem.Block{Type: "CERTIFICATE", Bytes: certDER}))

	// Write private key file directly
	keyDER, err := x509.MarshalPKCS8PrivateKey(privateKey)
	require.NoError(t, err)
	keyFile, err := os.Create(keyPath)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, keyFile.Close()) })
	require.NoError(t, pem.Encode(keyFile, &pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}))

	return certPath, keyPath
}

func TestNewDeploymentWithOwnerRef_EnvConfigSDKCompatibility(t *testing.T) {
	// Test that the environment variables injected by the controller
	// can be parsed by the official Temporal SDK envconfig package
	tests := map[string]struct {
		connection temporaliov1alpha1.ConnectionSpec
		namespace  string
	}{
		"without TLS": {
			connection: temporaliov1alpha1.ConnectionSpec{
				HostPort: "test.temporal.example:9999",
			},
			namespace: "test-namespace-no-tls",
		},
		"with TLS": {
			connection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           "mtls.temporal.example:8888",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "test-tls-secret"},
			},
			namespace: "test-namespace-with-tls",
		},
		"with API key": {
			connection: temporaliov1alpha1.ConnectionSpec{
				HostPort: "test.temporal.example:9999",
				APIKeySecretRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: "test-api-key-secret"},
					Key:                  "api-key"},
			},
			namespace: "test-namespace-with-api-key",
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			spec := &temporaliov1alpha1.WorkerDeploymentSpec{
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "worker",
								Image: "temporal/worker:latest",
							},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace: tt.namespace,
				},
			}

			deployment := k8s.NewDeploymentWithOwnerRef(
				&metav1.TypeMeta{},
				&metav1.ObjectMeta{Name: "test", Namespace: "default"},
				spec,
				"test-deployment",
				"test-build-id",
				tt.connection,
				"",
			)

			// Extract environment variables from the deployment
			container := deployment.Spec.Template.Spec.Containers[0]

			// Infer whether TLS is expected from connection spec
			expectTLS := tt.connection.MutualTLSSecretRef != nil || tt.connection.APIKeySecretRef != nil

			if expectTLS {
				// Create temporary test certificate files
				certPath, keyPath := createTestCerts(t)

				// First assert that certificate paths match expected volume mount paths.
				// Then override the paths in the spec since we have to use a temp dir in tests.
				for i := range container.Env {
					if container.Env[i].Name == "TEMPORAL_TLS_CLIENT_CERT_PATH" {
						assert.Equal(t, "/etc/temporal/tls/tls.crt", container.Env[i].Value, "Certificate path should match volume mount")
						container.Env[i].Value = certPath
					}
					if container.Env[i].Name == "TEMPORAL_TLS_CLIENT_KEY_PATH" {
						assert.Equal(t, "/etc/temporal/tls/tls.key", container.Env[i].Value, "Key path should match volume mount")
						container.Env[i].Value = keyPath
					}
				}
			} else if tt.connection.APIKeySecretRef != nil {
				for i := range container.Env {
					if container.Env[i].Name == "TEMPORAL_API_KEY" {
						assert.Equal(t, tt.connection.APIKeySecretRef.Name, container.Env[i].ValueFrom.SecretKeyRef.Name, "API key secret name should match")
						assert.Equal(t, "api-key", container.Env[i].ValueFrom.SecretKeyRef.Key, "API key secret key should be 'api-key'")
					}
				}
			}

			// Set environment variables using t.Setenv() to simulate the runtime environment
			for _, env := range container.Env {
				if env.Name == "TEMPORAL_API_KEY" {
					// setting a dummy value here since API values are read from an actual secret object in runtime
					// moreover, env.Value is nil for TEMPORAL_API_KEY since it used the ValueFrom field (check deployments.go)
					t.Setenv(env.Name, "test-api-key-value")
					continue
				}
				t.Setenv(env.Name, env.Value)
			}

			// Use the envconfig package to load client options for TLS case
			clientOptions, err := envconfig.LoadDefaultClientOptions()
			require.NoError(t, err, "envconfig should successfully parse environment variables")

			// Verify that the parsed client options match our expectations
			assert.Equal(t, tt.connection.HostPort, clientOptions.HostPort, "HostPort should be parsed from TEMPORAL_ADDRESS")
			assert.Equal(t, tt.namespace, clientOptions.Namespace, "Namespace should be parsed from TEMPORAL_NAMESPACE")
			if tt.connection.APIKeySecretRef != nil {
				assert.Equal(t, "test-api-key-value", os.Getenv("TEMPORAL_API_KEY"), "API key should be parsed from TEMPORAL_API_KEY")
			}

			// Verify other client option fields that should have default/empty values
			assert.Empty(t, clientOptions.Identity, "Identity should be empty when not set via env vars")
			assert.Nil(t, clientOptions.Logger, "Logger should be nil when not set")
			assert.Nil(t, clientOptions.MetricsHandler, "MetricsHandler should be nil when not set")
			assert.Empty(t, clientOptions.Interceptors, "Interceptors should be empty when not set")

			if expectTLS {
				assert.NotNil(t, clientOptions.ConnectionOptions.TLS, "TLS should be configured for mTLS connection")
			} else if tt.connection.APIKeySecretRef != nil {
				// An empty TLS config is configured when an API key is used without mTLS secrets
				assert.Equal(t, clientOptions.ConnectionOptions.TLS, &tls.Config{}, "Empty TLS config should be configured for API key connection")
			} else {
				assert.Nil(t, clientOptions.ConnectionOptions.TLS, "TLS config should not be configured for non-mTLS connection")
			}

			// Note: TEMPORAL_DEPLOYMENT_NAME and TEMPORAL_WORKER_BUILD_ID are not part of client options
			// but are used by the worker for versioning - they should still be available as env vars
			assert.Equal(t, "test-deployment", os.Getenv("TEMPORAL_DEPLOYMENT_NAME"), "TEMPORAL_DEPLOYMENT_NAME should be set")
			assert.Equal(t, "test-build-id", os.Getenv("TEMPORAL_WORKER_BUILD_ID"), "TEMPORAL_WORKER_BUILD_ID should be set")
		})
	}
}

func TestApplyControllerPodSpecModifications_EnvVarPrefix(t *testing.T) {
	apiKeyRef := &corev1.SecretKeySelector{
		LocalObjectReference: corev1.LocalObjectReference{Name: "api-key-secret"},
		Key:                  "api-key",
	}
	connections := map[string]temporaliov1alpha1.ConnectionSpec{
		"no credentials": {HostPort: "temporal:7233"},
		"mTLS": {
			HostPort:           "temporal:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "mtls"},
		},
		"API key": {HostPort: "temporal:7233", APIKeySecretRef: apiKeyRef},
		"API key with CA cert": {
			HostPort:        "temporal:7233",
			APIKeySecretRef: apiKeyRef,
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: "ca"},
				ServerName:      "temporal.example.com",
			},
		},
		"service account token": {
			HostPort:            "temporal:7233",
			ServiceAccountToken: &temporaliov1alpha1.ServiceAccountTokenAuth{Audience: "temporal"},
		},
	}
	envNames := func(spec *corev1.PodSpec) []string {
		var names []string
		for _, e := range spec.Containers[0].Env {
			names = append(names, e.Name)
		}
		return names
	}

	for name, connection := range connections {
		t.Run(name, func(t *testing.T) {
			defaultSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}}
			k8s.ApplyControllerPodSpecModifications(defaultSpec, connection, "ns", "worker", "v1", "activities", "")
			defaultNames := envNames(defaultSpec)
			require.Contains(t, defaultNames, k8s.EnvTemporalWorkerGroup)
			for _, n := range defaultNames {
				assert.True(t, strings.HasPrefix(n, "TEMPORAL_"), "default name %q", n)
			}

			prefixedSpec := &corev1.PodSpec{Containers: []corev1.Container{{Name: "worker"}}}
			k8s.ApplyControllerPodSpecModifications(prefixedSpec, connection, "ns", "worker", "v1", "activities", "ACME_")
			var want []string
			for _, n := range defaultNames {
				want = append(want, "ACME_"+n)
			}
			assert.Equal(t, want, envNames(prefixedSpec), "every injected name gets the prefix")
			for i := range defaultSpec.Containers[0].Env {
				assert.Equal(t, defaultSpec.Containers[0].Env[i].Value, prefixedSpec.Containers[0].Env[i].Value)
				assert.Equal(t, defaultSpec.Containers[0].Env[i].ValueFrom, prefixedSpec.Containers[0].Env[i].ValueFrom)
			}
			// Volumes and mounts are not renamed.
			assert.Equal(t, defaultSpec.Volumes, prefixedSpec.Volumes)
			assert.Equal(t, defaultSpec.Containers[0].VolumeMounts, prefixedSpec.Containers[0].VolumeMounts)
		})
	}
}

func TestNewDeploymentWithOwnerRef_EnvVarPrefix(t *testing.T) {
	newDeployment := func(prefix string) *appsv1.Deployment {
		return k8s.NewDeploymentWithOwnerRef(
			&metav1.TypeMeta{},
			&metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
			&temporaliov1alpha1.WorkerDeploymentSpec{
				Template: &corev1.PodTemplateSpec{Spec: corev1.PodSpec{
					Containers: []corev1.Container{{Name: "worker", Image: "worker:v1"}},
				}},
			},
			"default/test-worker",
			"build123",
			temporaliov1alpha1.ConnectionSpec{HostPort: "temporal:7233"},
			prefix,
		)
	}

	t.Run("no prefix keeps today's names and adds no annotation", func(t *testing.T) {
		d := newDeployment("")
		_, ok := d.Annotations[k8s.EnvVarPrefixAnnotation]
		assert.False(t, ok)
		assert.Equal(t, "", k8s.EnvVarPrefix(d))
		env := d.Spec.Template.Spec.Containers[0].Env
		require.NotEmpty(t, env)
		assert.Equal(t, k8s.EnvTemporalAddress, env[0].Name)
	})

	t.Run("prefix renames the injected vars and is recorded on the Deployment", func(t *testing.T) {
		d := newDeployment("ACME_")
		assert.Equal(t, "ACME_", k8s.EnvVarPrefix(d))
		got := map[string]string{}
		for _, e := range d.Spec.Template.Spec.Containers[0].Env {
			got[e.Name] = e.Value
		}
		assert.Equal(t, map[string]string{
			"ACME_TEMPORAL_ADDRESS":         "temporal:7233",
			"ACME_TEMPORAL_NAMESPACE":       "",
			"ACME_TEMPORAL_DEPLOYMENT_NAME": "default/test-worker",
			"ACME_TEMPORAL_WORKER_BUILD_ID": "build123",
		}, got)
		// The pod template hash covers only the user's template, so a prefix doesn't change it.
		assert.Equal(t,
			newDeployment("").Spec.Template.Annotations[k8s.PodTemplateSpecHashAnnotation],
			d.Spec.Template.Annotations[k8s.PodTemplateSpecHashAnnotation])
	})
}

func TestNewDeploymentWithOwnerRef_EnvVarPrefixFromTemplate(t *testing.T) {
	newDeployment := func(prefix string, annotations map[string]string, env ...corev1.EnvVar) *appsv1.Deployment {
		return k8s.NewDeploymentWithOwnerRef(
			&metav1.TypeMeta{},
			&metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
			&temporaliov1alpha1.WorkerDeploymentSpec{
				Template: &corev1.PodTemplateSpec{
					ObjectMeta: metav1.ObjectMeta{Annotations: annotations},
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{{Name: "worker", Image: "worker:v1", Env: env}},
					},
				},
			},
			"default/test-worker",
			"build123",
			temporaliov1alpha1.ConnectionSpec{HostPort: "temporal:7233"},
			prefix,
		)
	}

	t.Run("a pod annotation with the prefix key does not set a prefix", func(t *testing.T) {
		d := newDeployment("", map[string]string{k8s.EnvVarPrefixAnnotation: "OTHER_"})
		assert.Equal(t, "", k8s.EnvVarPrefix(d))
		_, ok := d.Annotations[k8s.EnvVarPrefixAnnotation]
		assert.False(t, ok)
		// The pod's own annotation is left as the user wrote it.
		assert.Equal(t, "OTHER_", d.Spec.Template.Annotations[k8s.EnvVarPrefixAnnotation])
	})

	t.Run("a pod annotation with the prefix key is overridden by the configured prefix", func(t *testing.T) {
		d := newDeployment("ACME_", map[string]string{k8s.EnvVarPrefixAnnotation: "OTHER_"})
		assert.Equal(t, "ACME_", k8s.EnvVarPrefix(d))
	})

	for _, prefix := range []string{"", "ACME_"} {
		t.Run("a template var with a managed name is replaced, not duplicated (prefix "+prefix+")", func(t *testing.T) {
			d := newDeployment(prefix, nil,
				corev1.EnvVar{Name: "KEEP_ME", Value: "x"},
				corev1.EnvVar{Name: prefix + k8s.EnvTemporalAddress, Value: "old:7233"},
			)
			var addresses []string
			names := map[string]int{}
			for _, e := range d.Spec.Template.Spec.Containers[0].Env {
				names[e.Name]++
				if e.Name == prefix+k8s.EnvTemporalAddress {
					addresses = append(addresses, e.Value)
				}
			}
			assert.Equal(t, []string{"temporal:7233"}, addresses)
			assert.Equal(t, 1, names["KEEP_ME"])
			for name, n := range names {
				assert.Equal(t, 1, n, name)
			}
		})
	}
}
