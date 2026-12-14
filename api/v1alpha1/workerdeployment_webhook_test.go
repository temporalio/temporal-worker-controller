// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package v1alpha1_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/testhelpers"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// wdWithGate returns a WorkerDeployment whose gate declares the given payload encoding
// and protobuf message type. Empty values leave the corresponding field unset. The gate
// has no input source unless an option adds one.
func wdWithGate(
	name string,
	encoding temporaliov1alpha1.PayloadMetadataEncodingType,
	messageType string,
	opts ...func(*temporaliov1alpha1.GateWorkflowConfig),
) *temporaliov1alpha1.WorkerDeployment {
	return testhelpers.ModifyObj(testhelpers.MakeWDWithName(name, ""),
		func(obj *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerDeployment {
			gate := &temporaliov1alpha1.GateWorkflowConfig{
				WorkflowType: "my-gate",
				Encoding:     encoding,
				MessageType:  messageType,
			}
			for _, opt := range opts {
				opt(gate)
			}
			obj.Spec.RolloutStrategy.Gate = gate
			return obj
		})
}

// withSecretInput points the gate at a Secret key: a byte-valued source, and therefore
// one the binary encodings accept.
func withSecretInput(g *temporaliov1alpha1.GateWorkflowConfig) {
	g.InputFrom = &temporaliov1alpha1.GateInputSource{
		SecretKeyRef: &corev1.SecretKeySelector{
			LocalObjectReference: corev1.LocalObjectReference{Name: "gate-input"},
			Key:                  "request.bin",
		},
	}
}

// withInlineInput sets inline JSON input, which cannot carry raw bytes.
func withInlineInput(g *temporaliov1alpha1.GateWorkflowConfig) {
	g.Input = &apiextensionsv1.JSON{Raw: []byte(`{"service":"checkout"}`)}
}

func TestWorkerDeployment_ValidateCreate(t *testing.T) {
	tests := map[string]struct {
		obj      runtime.Object
		errorMsg string
	}{
		// The webhook duplicates the CRD's CEL rules so the constraints still report when
		// the optional webhook is deployed but the CRD is older, and vice versa. The enum
		// itself is schema-only and is therefore not checked here.
		"gate with neither encoding nor messageType": {
			obj: wdWithGate("gate-no-encoding", "", ""),
		},
		"gate with json/protobuf and no messageType": {
			obj: wdWithGate("gate-protojson", temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON, ""),
		},
		"gate with json/protobuf and messageType": {
			obj: wdWithGate("gate-protojson-typed", temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON, "my.package.DeployRequest"),
		},
		"gate with binary/protobuf, messageType and a Secret input": {
			obj: wdWithGate("gate-proto-typed", temporaliov1alpha1.PayloadMetadataEncodingTypeProto, "my.package.DeployRequest", withSecretInput),
		},
		"gate with binary/protobuf and no messageType": {
			obj:      wdWithGate("gate-proto-untyped", temporaliov1alpha1.PayloadMetadataEncodingTypeProto, "", withSecretInput),
			errorMsg: "messageType is required when encoding is binary/protobuf",
		},

		// The binary encodings need a byte-valued source. These cases are webhook-only:
		// gate.input is invisible to CEL, so the CRD cannot carry an equivalent rule.
		"gate with binary/plain and a Secret input": {
			obj: wdWithGate("gate-binary-secret", temporaliov1alpha1.PayloadMetadataEncodingTypeBinary, "", withSecretInput),
		},
		"gate with binary/plain and inline input": {
			obj:      wdWithGate("gate-binary-inline", temporaliov1alpha1.PayloadMetadataEncodingTypeBinary, "", withInlineInput),
			errorMsg: "cannot be used with inline input",
		},
		"gate with binary/protobuf and inline input": {
			obj: wdWithGate("gate-proto-inline", temporaliov1alpha1.PayloadMetadataEncodingTypeProto,
				"my.package.DeployRequest", withInlineInput),
			errorMsg: "cannot be used with inline input",
		},
		"gate with binary/plain and no input at all": {
			obj:      wdWithGate("gate-binary-no-input", temporaliov1alpha1.PayloadMetadataEncodingTypeBinary, ""),
			errorMsg: "require inputFrom",
		},
		"gate with binary/protobuf and no input at all": {
			obj:      wdWithGate("gate-proto-no-input", temporaliov1alpha1.PayloadMetadataEncodingTypeProto, "my.package.DeployRequest"),
			errorMsg: "require inputFrom",
		},

		// The text encodings are unaffected. Inline input stays valid for them, which is
		// the documented way to pass a protobuf message as JSON.
		"gate with json/protobuf and inline input": {
			obj: wdWithGate("gate-protojson-inline", temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON,
				"my.package.DeployRequest", withInlineInput),
		},
		"gate with no encoding and inline input": {
			obj: wdWithGate("gate-plain-inline", "", "", withInlineInput),
		},
		"gate with messageType on a non-protobuf encoding": {
			obj:      wdWithGate("gate-json-typed", temporaliov1alpha1.PayloadMetadataEncodingTypeJSON, "my.package.DeployRequest"),
			errorMsg: "messageType may only be set when encoding is json/protobuf or binary/protobuf",
		},
		"gate with messageType and no encoding": {
			obj:      wdWithGate("gate-typed-no-encoding", "", "my.package.DeployRequest"),
			errorMsg: "messageType may only be set when encoding is json/protobuf or binary/protobuf",
		},
		"valid temporal worker deployment": {
			obj: testhelpers.MakeWDWithName("valid-worker", ""),
		},
		"deploymentLabels with valid keys and values": {
			obj: testhelpers.ModifyObj(testhelpers.MakeWDWithName("valid-deployment-labels", ""), func(obj *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerDeployment {
				obj.Spec.DeploymentLabels = map[string]string{"team": "payments", "example.com/instrumentation": "false", "empty": ""}
				return obj
			}),
		},
		// Without this check the CRD accepts the label and the controller then fails
		// to create the versioned Deployment, which stalls the rollout.
		"deploymentLabels with an invalid value": {
			obj: testhelpers.ModifyObj(testhelpers.MakeWDWithName("invalid-deployment-label-value", ""), func(obj *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerDeployment {
				obj.Spec.DeploymentLabels = map[string]string{"team": "foo bar"}
				return obj
			}),
			errorMsg: `spec.deploymentLabels: Invalid value: "foo bar"`,
		},
		"deploymentLabels with an invalid key": {
			obj: testhelpers.ModifyObj(testhelpers.MakeWDWithName("invalid-deployment-label-key", ""), func(obj *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerDeployment {
				obj.Spec.DeploymentLabels = map[string]string{"-team": "payments"}
				return obj
			}),
			errorMsg: `spec.deploymentLabels: Invalid value: "-team"`,
		},
		"group deploymentLabels with an invalid value": {
			obj: testhelpers.ModifyObj(testhelpers.MakeWDWithName("invalid-group-label-value", ""), func(obj *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerDeployment {
				obj.Spec.WorkerGroups = []temporaliov1alpha1.WorkerGroup{{
					Name:             "activities",
					Deployment:       *obj.Spec.Deployment.DeepCopy(),
					DeploymentLabels: map[string]string{"team": "foo bar"},
				}}
				obj.Spec.Deployment = nil
				return obj
			}),
			errorMsg: `spec.workerGroups[0].deploymentLabels: Invalid value: "foo bar"`,
		},
		"invalid object type": {
			obj: &corev1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Name: "test",
				},
			},
			errorMsg: "expected a WorkerDeployment",
		},
		"ramp value for step <= previous step": {
			obj: testhelpers.ModifyObj(testhelpers.MakeWDWithName("prog-rollout-decreasing-ramps", ""), func(obj *temporaliov1alpha1.WorkerDeployment) *temporaliov1alpha1.WorkerDeployment {
				obj.Spec.RolloutStrategy.Strategy = temporaliov1alpha1.UpdateProgressive
				obj.Spec.RolloutStrategy.Steps = []temporaliov1alpha1.RolloutStep{
					{5, metav1.Duration{Duration: time.Minute}},
					{10, metav1.Duration{Duration: time.Minute}},
					{9, metav1.Duration{Duration: time.Minute}},
					{50, metav1.Duration{Duration: time.Minute}},
					{50, metav1.Duration{Duration: time.Minute}},
					{75, metav1.Duration{Duration: time.Minute}},
				}
				return obj
			}),
			errorMsg: "[spec.rollout.steps[2].rampPercentage: Invalid value: 9: rampPercentage must increase between each step, spec.rollout.steps[4].rampPercentage: Invalid value: 50: rampPercentage must increase between each step]",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			webhook := &temporaliov1alpha1.WorkerDeployment{}

			assertAdmission := func(warnings admission.Warnings, err error) {
				if tc.errorMsg != "" {
					require.Error(t, err)
					assert.Contains(t, err.Error(), tc.errorMsg)
				} else {
					require.NoError(t, err)
				}

				// Warnings should always be nil for this implementation
				assert.Nil(t, warnings)
			}

			// Verify that create and update enforce the same rules
			assertAdmission(webhook.ValidateCreate(ctx, tc.obj))
			assertAdmission(webhook.ValidateUpdate(ctx, nil, tc.obj))
		})
	}
}

func TestWorkerDeployment_DeprecatedFieldEmitsWarning(t *testing.T) {
	ctx := context.Background()
	dep := testhelpers.MakeWDWithName("valid-worker", "")
	replicas := int32(1)
	// deliberately use the deprecated replicas top-level field and set the
	// deployment field to nil to trigger a deprecation warning.
	dep.Spec.Replicas = &replicas
	dep.Spec.Deployment = nil

	webhook := &temporaliov1alpha1.WorkerDeployment{}
	warns, err := webhook.ValidateCreate(ctx, dep)

	require.NoError(t, err)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "spec.replicas is deprecated; use spec.deployment.replicas instead")
}

func TestWorkerDeployment_GroupSelectorEmitsWarning(t *testing.T) {
	ctx := context.Background()
	dep := testhelpers.MakeWDWithName("valid-worker", "")
	dep.Spec.WorkerGroups = []temporaliov1alpha1.WorkerGroup{
		{Name: "plain", Deployment: *dep.Spec.Deployment.DeepCopy()},
		{Name: "selected", Deployment: *dep.Spec.Deployment.DeepCopy()},
	}
	dep.Spec.Deployment = nil
	dep.Spec.WorkerGroups[1].Deployment.Selector = &metav1.LabelSelector{MatchLabels: map[string]string{"app": "worker"}}

	webhook := &temporaliov1alpha1.WorkerDeployment{}
	warns, err := webhook.ValidateCreate(ctx, dep)

	require.NoError(t, err)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "spec.workerGroups[1].deployment.selector is ignored")
}

func TestWorkerDeployment_WorkerGroupsWarnAboutIgnoredFields(t *testing.T) {
	ctx := context.Background()
	dep := testhelpers.MakeWDWithName("valid-worker", "")
	dep.Spec.WorkerGroups = []temporaliov1alpha1.WorkerGroup{{Name: "activities", Deployment: *dep.Spec.Deployment.DeepCopy()}}
	dep.Spec.Deployment = nil
	progressDeadline := int32(600) // the CRD default
	dep.Spec.ProgressDeadlineSeconds = &progressDeadline
	webhook := &temporaliov1alpha1.WorkerDeployment{}

	warns, err := webhook.ValidateCreate(ctx, dep)
	require.NoError(t, err)
	assert.Empty(t, warns, "the defaulted progressDeadlineSeconds is not a user mistake")

	replicas := int32(3)
	dep.Spec.Replicas = &replicas
	dep.Spec.MinReadySeconds = 10
	warns, err = webhook.ValidateCreate(ctx, dep)
	require.NoError(t, err)
	require.Len(t, warns, 2)
	assert.Contains(t, warns[0], "spec.minReadySeconds is ignored with spec.workerGroups")
	assert.Contains(t, warns[1], "spec.replicas is ignored with spec.workerGroups")
}

func TestWorkerDeployment_DrainingReplicasWarning(t *testing.T) {
	drainingReplicas := int32(1)
	deploymentReplicas := int32(3)
	tests := map[string]struct {
		deploymentReplicas *int32
		// deprecatedReplicas sets the deprecated top-level spec.replicas
		// field and leaves spec.deployment nil.
		deprecatedReplicas *int32
		wantWarnings       []string
	}{
		"controller manages replicas": {deploymentReplicas: &deploymentReplicas},
		"controller manages replicas via deprecated field": {
			deprecatedReplicas: &deploymentReplicas,
			wantWarnings:       []string{"spec.replicas is deprecated"},
		},
		"autoscaler manages replicas": {
			wantWarnings: []string{"spec.drainingDeployment.replicas is ignored"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dep := testhelpers.MakeWDWithName("valid-worker", "")
			dep.Spec.Deployment.Replicas = tc.deploymentReplicas
			if tc.deprecatedReplicas != nil {
				dep.Spec.Replicas = tc.deprecatedReplicas
				dep.Spec.Deployment = nil
			}
			dep.Spec.DrainingDeployment = &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: &drainingReplicas}

			webhook := &temporaliov1alpha1.WorkerDeployment{}
			warns, err := webhook.ValidateCreate(context.Background(), dep)

			require.NoError(t, err)
			require.Len(t, warns, len(tc.wantWarnings))
			for i, want := range tc.wantWarnings {
				assert.Contains(t, warns[i], want)
			}
		})
	}
}

func TestWorkerDeployment_ValidateCreate_RollbackWindowWarning(t *testing.T) {
	tests := map[string]struct {
		window            *metav1.Duration
		controllerDefault *time.Duration
		sunset            temporaliov1alpha1.SunsetStrategy
		wantWarnings      []string
	}{
		"default window and sunset delays": {},
		"window within default sunset delays": {
			window: &metav1.Duration{Duration: 24 * time.Hour},
		},
		"window longer than default sunset delays": {
			window:       &metav1.Duration{Duration: 7 * 24 * time.Hour},
			wantWarnings: []string{"spec.rollback.detectionWindowDuration (168h0m0s) is longer than spec.sunset.scaledownDelay + spec.sunset.deleteDelay (25h0m0s)"},
		},
		"window within raised sunset delays": {
			window: &metav1.Duration{Duration: 7 * 24 * time.Hour},
			sunset: temporaliov1alpha1.SunsetStrategy{
				ScaledownDelay: &metav1.Duration{Duration: 24 * time.Hour},
				DeleteDelay:    &metav1.Duration{Duration: 7 * 24 * time.Hour},
			},
		},
		"built-in default window longer than short sunset delays": {
			sunset: temporaliov1alpha1.SunsetStrategy{
				ScaledownDelay: &metav1.Duration{Duration: 10 * time.Minute},
				DeleteDelay:    &metav1.Duration{Duration: 10 * time.Minute},
			},
			wantWarnings: []string{"the default rollback detection window (1h0m0s) is longer than"},
		},
		"controller default window longer than default sunset delays": {
			controllerDefault: durationPtr(7 * 24 * time.Hour),
			wantWarnings:      []string{"the default rollback detection window (168h0m0s) is longer than"},
		},
		"explicit window overrides a long controller default": {
			window:            &metav1.Duration{Duration: time.Hour},
			controllerDefault: durationPtr(7 * 24 * time.Hour),
		},
		"explicit window longer than short sunset delays": {
			window: &metav1.Duration{Duration: time.Hour},
			sunset: temporaliov1alpha1.SunsetStrategy{
				ScaledownDelay: &metav1.Duration{Duration: 10 * time.Minute},
				DeleteDelay:    &metav1.Duration{Duration: 10 * time.Minute},
			},
			wantWarnings: []string{"spec.rollback.detectionWindowDuration (1h0m0s) is longer than"},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			dep := testhelpers.MakeWDWithName("valid-worker", "")
			if tc.window != nil {
				dep.Spec.Rollback = &temporaliov1alpha1.RollbackConfig{DetectionWindowDuration: tc.window}
			}
			dep.Spec.SunsetStrategy = tc.sunset

			validator := &temporaliov1alpha1.WorkerDeploymentValidator{DefaultRollbackDetectionWindow: tc.controllerDefault}
			warns, err := validator.ValidateCreate(context.Background(), dep)

			require.NoError(t, err)
			require.Len(t, warns, len(tc.wantWarnings))
			for i, want := range tc.wantWarnings {
				assert.Contains(t, warns[i], want)
			}
		})
	}
}

func TestWorkerDeployment_ValidateUpdate(t *testing.T) {
	tests := map[string]struct {
		oldObj   runtime.Object
		newObj   runtime.Object
		errorMsg string
	}{
		"valid update": {
			oldObj: nil,
			newObj: testhelpers.MakeWDWithName("valid-worker", ""),
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			webhook := &temporaliov1alpha1.WorkerDeployment{}

			warnings, err := webhook.ValidateUpdate(ctx, tc.oldObj, tc.newObj)

			if tc.errorMsg != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.errorMsg)
			} else {
				require.NoError(t, err)
			}

			// Warnings should always be nil for this implementation
			assert.Nil(t, warnings)
		})
	}
}

func TestWorkerDeployment_ValidateDelete(t *testing.T) {
	ctx := context.Background()
	webhook := &temporaliov1alpha1.WorkerDeployment{}

	obj := &temporaliov1alpha1.WorkerDeployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "worker",
		},
	}

	warnings, err := webhook.ValidateDelete(ctx, obj)

	// ValidateDelete should always return nil, nil
	assert.NoError(t, err)
	assert.Nil(t, warnings)
}

func TestWorkerDeployment_Default(t *testing.T) {
	tests := map[string]struct {
		obj      runtime.Object
		expected func(t *testing.T, obj *temporaliov1alpha1.WorkerDeployment)
	}{
		"sets default sunset strategy delays": {
			obj: testhelpers.MakeWDWithName("default-sunset-delays", ""),
			expected: func(t *testing.T, obj *temporaliov1alpha1.WorkerDeployment) {
				require.NotNil(t, obj.Spec.SunsetStrategy.ScaledownDelay)
				assert.Equal(t, time.Hour, obj.Spec.SunsetStrategy.ScaledownDelay.Duration)
				require.NotNil(t, obj.Spec.SunsetStrategy.DeleteDelay)
				assert.Equal(t, 24*time.Hour, obj.Spec.SunsetStrategy.DeleteDelay.Duration)
			},
		},
		"leaves the rollback detection window unset": {
			obj: testhelpers.MakeWDWithName("default-rollback-window", ""),
			expected: func(t *testing.T, obj *temporaliov1alpha1.WorkerDeployment) {
				assert.Nil(t, obj.Spec.Rollback)
				assert.Equal(t, time.Hour, obj.Spec.Rollback.DetectionWindow(nil))
			},
		},
		"keeps an explicit rollback detection window": {
			obj: func() *temporaliov1alpha1.WorkerDeployment {
				wd := testhelpers.MakeWDWithName("explicit-rollback-window", "")
				wd.Spec.Rollback = &temporaliov1alpha1.RollbackConfig{DetectionWindowDuration: &metav1.Duration{Duration: 0}}
				return wd
			}(),
			expected: func(t *testing.T, obj *temporaliov1alpha1.WorkerDeployment) {
				require.NotNil(t, obj.Spec.Rollback.DetectionWindowDuration)
				assert.Equal(t, time.Duration(0), obj.Spec.Rollback.DetectionWindowDuration.Duration)
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			webhook := &temporaliov1alpha1.WorkerDeployment{}

			err := webhook.Default(ctx, tc.obj)
			require.NoError(t, err)

			obj, ok := tc.obj.(*temporaliov1alpha1.WorkerDeployment)
			require.True(t, ok)

			tc.expected(t, obj)
		})
	}
}

func TestWorkerDeployment_GroupDrainingReplicasWarning(t *testing.T) {
	three, one := int32(3), int32(1)
	dep := testhelpers.MakeWDWithName("valid-worker", "")
	managed := *dep.Spec.Deployment.DeepCopy()
	managed.Replicas = &three
	autoscaled := *dep.Spec.Deployment.DeepCopy()
	autoscaled.Replicas = nil
	draining := &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: &one}
	dep.Spec.WorkerGroups = []temporaliov1alpha1.WorkerGroup{
		{Name: "managed", Deployment: managed, DrainingDeployment: draining},
		{Name: "autoscaled", Deployment: autoscaled, DrainingDeployment: draining},
	}
	dep.Spec.Deployment = nil

	warns, err := (&temporaliov1alpha1.WorkerDeployment{}).ValidateCreate(context.Background(), dep)

	require.NoError(t, err)
	require.Len(t, warns, 1)
	assert.Contains(t, warns[0], "spec.workerGroups[1].drainingDeployment.replicas is ignored because spec.workerGroups[1].deployment.replicas is not set")
}

func TestRollbackConfig_DetectionWindow(t *testing.T) {
	tests := map[string]struct {
		config            *temporaliov1alpha1.RollbackConfig
		controllerDefault *time.Duration
		want              time.Duration
	}{
		"nothing set":                      {want: time.Hour},
		"empty config":                     {config: &temporaliov1alpha1.RollbackConfig{}, want: time.Hour},
		"controller default":               {controllerDefault: durationPtr(24 * time.Hour), want: 24 * time.Hour},
		"zero controller default disables": {controllerDefault: durationPtr(0), want: 0},
		"spec overrides controller default": {
			config:            &temporaliov1alpha1.RollbackConfig{DetectionWindowDuration: &metav1.Duration{Duration: 2 * time.Hour}},
			controllerDefault: durationPtr(24 * time.Hour),
			want:              2 * time.Hour,
		},
		"zero spec window disables": {
			config:            &temporaliov1alpha1.RollbackConfig{DetectionWindowDuration: &metav1.Duration{Duration: 0}},
			controllerDefault: durationPtr(24 * time.Hour),
			want:              0,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, tc.config.DetectionWindow(tc.controllerDefault))
		})
	}
}

func durationPtr(d time.Duration) *time.Duration { return &d }
