// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package planner

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/defaults"
	"github.com/temporalio/temporal-worker-controller/internal/k8s"
	"github.com/temporalio/temporal-worker-controller/internal/temporal"
	"github.com/temporalio/temporal-worker-controller/internal/testhelpers"
	"github.com/temporalio/temporal-worker-controller/internal/testhelpers/testlogr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
)

func TestGeneratePlan(t *testing.T) {
	testCases := []struct {
		name                             string
		k8sState                         *k8s.DeploymentState
		status                           *temporaliov1alpha1.WorkerDeploymentStatus
		spec                             *temporaliov1alpha1.WorkerDeploymentSpec
		state                            *temporal.TemporalWorkerState
		config                           *Config
		expectDelete                     int
		expectCreate                     bool
		expectScale                      int
		expectUpdate                     int
		expectWorkflow                   int
		expectConfig                     bool
		expectConfigSetCurrent           *bool   // pointer so we can test nil
		expectConfigRampPercent          *int32  // pointer so we can test nil, in percentage (0-100)
		expectManagerIdentity            *string // pointer so nil means "don't assert"
		maxVersionsIneligibleForDeletion *int32  // set by env if non-nil, else default 75
		wrts                             []temporaliov1alpha1.WorkerResourceTemplate
		expectWorkerResourceApplies      int
	}{
		{
			name: "empty state creates new deployment",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments:       map[string]*appsv1.Deployment{},
				DeploymentsByTime: []*appsv1.Deployment{},
				DeploymentRefs:    map[string]*corev1.ObjectReference{},
			}),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectCreate: true,
		},
		{
			name: "drained version gets deleted",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(0),
					"456": createDeploymentWithDefaultConnectionSpecHash(1),
				},
				DeploymentsByTime: []*appsv1.Deployment{
					createDeploymentWithDefaultConnectionSpecHash(0),
					createDeploymentWithDefaultConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "123",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-123"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-24 * time.Hour),
						},
						EligibleForDeletion: true,
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: 0},
					DeleteDelay:    &metav1.Duration{Duration: 0},
				},
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectDelete: 1,
		},
		{
			name: "deployment needs to be scaled",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
				},
				DeploymentsByTime: []*appsv1.Deployment{
					createDeploymentWithDefaultConnectionSpecHash(1),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"123": {Name: "test-123"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(2); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectScale: 1,
		},
		{
			name: "rollback scenario - target equals current but deprecated version is ramping",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(3),
					"456": createDeploymentWithDefaultConnectionSpecHash(3),
				},
				DeploymentsByTime: []*appsv1.Deployment{
					createDeploymentWithDefaultConnectionSpecHash(3),
					createDeploymentWithDefaultConnectionSpecHash(3),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"123": {Name: "test-123"},
					"456": {Name: "test-456"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-2 * time.Hour),
						},
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-2 * time.Hour),
						},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "456",
							Status:     temporaliov1alpha1.VersionStatusRamping,
							Deployment: &corev1.ObjectReference{Name: "test-456"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			state: &temporal.TemporalWorkerState{
				RampingBuildID: "456", // This is what triggers the reset
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				},
			},
			expectCreate:            false,
			expectScale:             0,
			expectConfig:            true,                                         // Should generate config to reset ramp
			expectConfigSetCurrent:  func() *bool { b := false; return &b }(),     // Should NOT set current (already current)
			expectConfigRampPercent: func() *int32 { f := int32(0); return &f }(), // Should reset ramp to 0
		},
		{
			name: "should not create deployment when version limit (ineligible for deletion) is reached",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments:       map[string]*appsv1.Deployment{},
				DeploymentsByTime: []*appsv1.Deployment{},
				DeploymentRefs:    map[string]*corev1.ObjectReference{},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusNotRegistered,
						Deployment: nil,
					},
				},
				DeprecatedVersions: func() []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
					// default is NOT eligible for deletion, so 5 empty Deprecated Versions should block rollout
					r := make([]*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion, 5)
					for i := range r {
						r[i] = &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{}
					}
					return r
				}(),
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectCreate:                     false,
			maxVersionsIneligibleForDeletion: func() *int32 { i := int32(5); return &i }(),
		},
		{
			name: "should create deployment when version limit (ineligible for deletion) is not reached",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments:       map[string]*appsv1.Deployment{},
				DeploymentsByTime: []*appsv1.Deployment{},
				DeploymentRefs:    map[string]*corev1.ObjectReference{},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				VersionCount: 5,
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusNotRegistered,
						Deployment: nil,
					},
				},
				DeprecatedVersions: func() []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
					r := make([]*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion, 4)
					for i := range r {
						r[i] = &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{}
					}
					return r
				}(),
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectCreate:                     true,
			maxVersionsIneligibleForDeletion: func() *int32 { i := int32(5); return &i }(),
		},
		{
			name: "update deployment when target version, with an existing deployment, has an expired connection spec hash",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithExpiredConnectionSpecHash(1),
					"456": createDeploymentWithDefaultConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusRamping,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectUpdate: 1,
		},
		{
			name: "update deployment when a deprecated version has an expired connection spec hash",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
					"456": createDeploymentWithDefaultConnectionSpecHash(1),
					"789": createDeploymentWithExpiredConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusRamping,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "789",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-789"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectUpdate: 0,
		},
		{
			name: "connection change updates target and current but not deprecated (pinned)",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithExpiredConnectionSpecHash(1),
					"456": createDeploymentWithExpiredConnectionSpecHash(1),
					"789": createDeploymentWithExpiredConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusRamping,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "789",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-789"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectUpdate: 2,
		},
		{
			name: "multiple deprecated versions with expired hashes are all pinned",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
					"456": createDeploymentWithDefaultConnectionSpecHash(1),
					"789": createDeploymentWithExpiredConnectionSpecHash(1),
					"101": createDeploymentWithExpiredConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusRamping,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "789",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-789"},
						},
					},
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "101",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-101"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectUpdate: 0,
		},
		{
			name: "update deployment when current version has an expired connection spec hash",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
					"456": createDeploymentWithExpiredConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusRamping,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "456",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-456"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectUpdate: 1,
		},
		{
			name: "one WRT with two deployments produces two worker resource applies",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
					"build-b": createDeploymentWithUID("worker-build-b", "uid-b"),
				},
				DeploymentsByTime: []*appsv1.Deployment{},
				DeploymentRefs:    map[string]*corev1.ObjectReference{},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "build-a",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "worker-build-a"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
			},
			expectScale:                 1,
			expectWorkerResourceApplies: 2,
		},
		{
			name: "no WRTs produces no worker resource applies",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
				},
				DeploymentsByTime: []*appsv1.Deployment{},
				DeploymentRefs:    map[string]*corev1.ObjectReference{},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "build-a",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "worker-build-a"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state:                       &temporal.TemporalWorkerState{},
			config:                      &Config{RolloutStrategy: temporaliov1alpha1.RolloutStrategy{}},
			wrts:                        nil,
			expectScale:                 1,
			expectWorkerResourceApplies: 0,
		},
		{
			// VersionConfig is non-nil because a new healthy target needs to be promoted.
			// With empty ManagerIdentity the controller should claim before promoting.
			name: "claims manager identity when ManagerIdentity is empty and a version config change is pending",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"oldbuild": createDeploymentWithDefaultConnectionSpecHash(1),
					"newbuild": createDeploymentWithDefaultConnectionSpecHash(1),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"oldbuild": {Name: "test-oldbuild"},
					"newbuild": {Name: "test-newbuild"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "newbuild",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-newbuild"},
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour),
						},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "oldbuild",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-oldbuild"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{
				ManagerIdentity: "", // empty → controller should claim
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				},
			},
			expectConfig:           true,
			expectConfigSetCurrent: func() *bool { b := true; return &b }(),
			expectManagerIdentity:  func() *string { s := ""; return &s }(),
		},
		{
			// Same routing change scenario but ManagerIdentity is already set — no claim.
			name: "does not claim manager identity when ManagerIdentity is already set",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"oldbuild": createDeploymentWithDefaultConnectionSpecHash(1),
					"newbuild": createDeploymentWithDefaultConnectionSpecHash(1),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"oldbuild": {Name: "test-oldbuild"},
					"newbuild": {Name: "test-newbuild"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "newbuild",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-newbuild"},
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour),
						},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "oldbuild",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-oldbuild"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			state: &temporal.TemporalWorkerState{
				ManagerIdentity: "some-other-client",
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				},
			},
			expectConfig:           true,
			expectConfigSetCurrent: func() *bool { b := true; return &b }(),
			expectManagerIdentity:  func() *string { s := "some-other-client"; return &s }(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status == nil {
				tc.status = &temporaliov1alpha1.WorkerDeploymentStatus{}
			}
			maxV := defaults.MaxVersionsIneligibleForDeletion
			if tc.maxVersionsIneligibleForDeletion != nil {
				maxV = *tc.maxVersionsIneligibleForDeletion
			}

			spec := tc.spec

			plan, err := GeneratePlan(logr.Discard(), tc.k8sState, tc.status, spec, tc.state, createDefaultConnectionSpec(), tc.config, "test/namespace", maxV, nil, false, tc.wrts, "test-twd", types.UID("test-twd-uid"))
			require.NoError(t, err)

			assert.Equal(t, tc.expectDelete, len(plan.DeleteDeployments), "unexpected number of deletions")
			assert.Equal(t, tc.expectScale, len(plan.ScaleDeployments), "unexpected number of scales")
			assert.Equal(t, tc.expectCreate, len(plan.CreateDeploymentWorkerGroups) > 0, "unexpected create flag")
			assert.Equal(t, tc.expectUpdate, len(plan.UpdateDeployments), "unexpected number of updates")
			assert.Equal(t, tc.expectWorkflow, len(plan.TestWorkflows), "unexpected number of test workflows")
			assert.Equal(t, tc.expectConfig, plan.VersionConfig != nil, "unexpected version config presence")
			assert.Equal(t, tc.expectWorkerResourceApplies, len(plan.ApplyWorkerResources), "unexpected number of worker resource applies")
			if tc.expectManagerIdentity != nil {
				require.NotNil(t, plan.VersionConfig, "expected VersionConfig to be non-nil when asserting ManagerIdentity")
				assert.Equal(t, *tc.expectManagerIdentity, plan.VersionConfig.ManagerIdentity, "unexpected ManagerIdentity")
			}

			if tc.expectConfig {
				assert.NotNil(t, plan.VersionConfig, "expected version config")
				if tc.expectConfigSetCurrent != nil {
					assert.Equal(t, *tc.expectConfigSetCurrent, plan.VersionConfig.SetCurrent, "unexpected SetCurrent value")
				}
				if tc.expectConfigRampPercent != nil {
					assert.Equal(t, *tc.expectConfigRampPercent, plan.VersionConfig.RampPercentage, "unexpected RampPercentage value")
				}
			}
		})
	}
}

func TestGetDeleteDeployments(t *testing.T) {
	testCases := []struct {
		name                      string
		k8sState                  *k8s.DeploymentState
		status                    *temporaliov1alpha1.WorkerDeploymentStatus
		spec                      *temporaliov1alpha1.WorkerDeploymentSpec
		config                    *Config
		expectDeletes             int
		foundDeploymentInTemporal bool
	}{
		{
			name: "drained version should be deleted",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "123",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-123"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-24 * time.Hour),
						},
						EligibleForDeletion: true,
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					DeleteDelay: &metav1.Duration{Duration: 4 * time.Hour},
				},
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectDeletes:             1,
			foundDeploymentInTemporal: true,
		},
		{
			// Drained past the sunset delays and scaled to zero in spec, but not yet
			// EligibleForDeletion: worker pods have not fully terminated (Status.Replicas > 0),
			// so versioned pollers may still be registered and the Temporal-side DeleteVersion
			// would fail. Deleting the Deployment now would strand that server-side version
			// record with no way to retry (see execplan.deleteDeprecatedVersions), so hold off.
			name: "drained long enough and scaled to zero in spec, but not eligible for deletion - not deleted",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"789": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "789",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-789"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-24 * time.Hour),
						},
						// EligibleForDeletion left false: pods not fully drained yet.
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					DeleteDelay: &metav1.Duration{Duration: 4 * time.Hour},
				},
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectDeletes:             0,
			foundDeploymentInTemporal: true,
		},
		{
			name: "not yet drained long enough",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"456": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "456",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-456"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour),
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					DeleteDelay: &metav1.Duration{Duration: 4 * time.Hour},
				},
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectDeletes:             0,
			foundDeploymentInTemporal: true,
		},
		{
			name: "not registered version should be deleted",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
					"456": createDeploymentWithDefaultConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "456",
							Status:     temporaliov1alpha1.VersionStatusNotRegistered,
							Deployment: &corev1.ObjectReference{Name: "test-456"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectDeletes:             1,
			foundDeploymentInTemporal: true,
		},
		{
			name: "not registered version should NOT be deleted, deployment not found in temporal",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
					"456": createDeploymentWithDefaultConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "456",
							Status:     temporaliov1alpha1.VersionStatusNotRegistered,
							Deployment: &corev1.ObjectReference{Name: "test-456"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectDeletes:             0,
			foundDeploymentInTemporal: false,
		},
		{
			// A drained version that was scaled to zero and then became Draining again
			// (e.g. workflows moved onto it with a Versioning Override) must not be deleted,
			// even if a DrainedSince from its earlier drain is older than the sunset delays.
			name: "draining version at 0 replicas with stale DrainedSince is not deleted",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "123",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-123"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-24 * time.Hour),
						},
						EligibleForDeletion: true,
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: time.Hour},
					DeleteDelay:    &metav1.Duration{Duration: 4 * time.Hour},
				},
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectDeletes:             0,
			foundDeploymentInTemporal: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.spec.Default(context.Background())
			require.NoError(t, err)
			deletes := getDeleteDeployments(tc.k8sState, tc.status, tc.spec, tc.foundDeploymentInTemporal)
			assert.Equal(t, tc.expectDeletes, len(deletes), "unexpected number of deletes")
		})
	}
}

func TestGetScaleDeployments(t *testing.T) {
	testCases := []struct {
		name     string
		k8sState *k8s.DeploymentState
		status   *temporaliov1alpha1.WorkerDeploymentStatus
		spec     *temporaliov1alpha1.WorkerDeploymentSpec
		state    *temporal.TemporalWorkerState
		wrts     []temporaliov1alpha1.WorkerResourceTemplate
		// map of build id to scaled replicas
		expectScales map[string]uint32
	}{
		{
			name: "current version needs scaling",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(2); return &r }(),
			},
			expectScales: map[string]uint32{"test-123": 2},
		},
		{
			name: "drained version needs scaling down",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"123": createDeploymentWithDefaultConnectionSpecHash(1),
					"456": createDeploymentWithDefaultConnectionSpecHash(2),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "456",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-456"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-24 * time.Hour),
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: 0},
				},
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectScales: map[string]uint32{"test-456": 0},
		},
		{
			name: "draining version at 0 replicas is scaled back up",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "old",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-old"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(3); return &r }(), // controller managed
			},
			expectScales: map[string]uint32{"test-old": 3},
		},
		{
			name: "draining version at 0 replicas is scaled to 1 when a scaler manages replicas",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "old",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-old"},
						},
					},
				},
			},
			spec:         &temporaliov1alpha1.WorkerDeploymentSpec{}, // scaler managed
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name: "draining version at 0 replicas is scaled back up to spec.deployment.replicas",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "old",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-old"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment: &appsv1.DeploymentSpec{Replicas: func() *int32 { r := int32(3); return &r }()},
			},
			expectScales: map[string]uint32{"test-old": 3},
		},
		{
			name:     "draining version at 0 replicas is left at 0 when KEDA scales from 0",
			k8sState: drainingOldAtZeroState(),
			status:   drainingOldAtZeroStatus(),
			spec:     &temporaliov1alpha1.WorkerDeploymentSpec{},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestScaledObjectWRT("keda", "test-worker", int32Ptr(0)),
			},
			expectScales: map[string]uint32{},
		},
		{
			name:     "draining version at 0 replicas is left at 0 when KEDA leaves minReplicaCount unset",
			k8sState: drainingOldAtZeroState(),
			status:   drainingOldAtZeroStatus(),
			spec:     &temporaliov1alpha1.WorkerDeploymentSpec{},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestScaledObjectWRT("keda", "test-worker", nil),
			},
			expectScales: map[string]uint32{},
		},
		{
			name:     "draining version at 0 replicas is scaled to 1 when KEDA keeps a minimum of 1",
			k8sState: drainingOldAtZeroState(),
			status:   drainingOldAtZeroStatus(),
			spec:     &temporaliov1alpha1.WorkerDeploymentSpec{},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestScaledObjectWRT("keda", "test-worker", int32Ptr(1)),
			},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name:     "draining version at 0 replicas is scaled to 1 when an HPA manages replicas",
			k8sState: drainingOldAtZeroState(),
			status:   drainingOldAtZeroStatus(),
			spec:     &temporaliov1alpha1.WorkerDeploymentSpec{},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("hpa", "test-worker"),
			},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name:     "draining version at 0 replicas is scaled to 1 when KEDA does not select Draining",
			k8sState: drainingOldAtZeroState(),
			status:   drainingOldAtZeroStatus(),
			spec:     &temporaliov1alpha1.WorkerDeploymentSpec{},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{withVersionStatuses(
				createTestScaledObjectWRT("keda", "test-worker", int32Ptr(0)),
				temporaliov1alpha1.VersionStatusCurrent, temporaliov1alpha1.VersionStatusRamping,
			)},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name:     "draining version at 0 replicas is scaled to spec.replicas when the controller manages replicas",
			k8sState: drainingOldAtZeroState(),
			status:   drainingOldAtZeroStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(2),
			},
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestScaledObjectWRT("keda", "test-worker", int32Ptr(0)),
			},
			expectScales: map[string]uint32{"test-old": 2},
		},
		{
			name: "draining version with pollers is left untouched",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					// Intentionally different from spec.Replicas. If the count was overwritten
					// but is not 0, the draining version is left at that count.
					"old": createDeploymentWithDefaultConnectionSpecHash(2),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "old",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-old"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			expectScales: map[string]uint32{},
		},
		{
			name: "draining version at 0 is left alone when the WD is scaled to 0",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "old",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-old"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(0); return &r }(),
			},
			expectScales: map[string]uint32{},
		},
		{
			name: "draining version at 0 replicas is scaled back up to deployment.replicas",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment: &appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
			},
			expectScales: map[string]uint32{"test-old": 3},
		},
		{
			name: "draining version at 0 is left alone when deployment.replicas is 0",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment: &appsv1.DeploymentSpec{Replicas: int32Ptr(0)},
			},
			expectScales: map[string]uint32{},
		},
		{
			name: "draining version is scaled to drainingDeployment.replicas",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"new": createDeploymentWithDefaultConnectionSpecHash(3),
					"old": createDeploymentWithDefaultConnectionSpecHash(3),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment:         &appsv1.DeploymentSpec{Replicas: int32Ptr(3)},
				DrainingDeployment: &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: int32Ptr(1)},
			},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name: "draining version is scaled to drainingDeployment.replicas with deprecated spec.replicas",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(3),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas:           int32Ptr(3),
				DrainingDeployment: &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: int32Ptr(1)},
			},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name: "draining version stays at drainingDeployment.replicas when the WD is scaled to 0",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(1),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment:         &appsv1.DeploymentSpec{Replicas: int32Ptr(0)},
				DrainingDeployment: &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: int32Ptr(1)},
			},
			expectScales: map[string]uint32{},
		},
		{
			name: "drainingDeployment.replicas is ignored when a scaler manages replicas",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(4),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment:         &appsv1.DeploymentSpec{},
				DrainingDeployment: &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: int32Ptr(1)},
			},
			expectScales: map[string]uint32{},
		},
		{
			// drainingDeployment.replicas must not turn off the scale-from-0 repair
			// when a scaler manages replicas.
			name: "draining version at 0 is scaled to 1 when a scaler manages replicas and drainingDeployment.replicas is set",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			status: drainingVersionStatus(),
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Deployment:         &appsv1.DeploymentSpec{},
				DrainingDeployment: &temporaliov1alpha1.DrainingDeploymentSpec{Replicas: int32Ptr(2)},
			},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name: "inactive non-target version needs scaling down",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"a": createDeploymentWithDefaultConnectionSpecHash(1),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"a": {Name: "test-a"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "a",
							Status:     temporaliov1alpha1.VersionStatusInactive,
							Deployment: &corev1.ObjectReference{Name: "test-a"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			expectScales: map[string]uint32{"test-a": 0},
		},
		{
			name: "ramping version needs scaling up",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"b": createDeploymentWithDefaultConnectionSpecHash(0),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"b": {Name: "test-b"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "b",
						Status:     temporaliov1alpha1.VersionStatusRamping,
						Deployment: &corev1.ObjectReference{Name: "test-b"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			state: &temporal.TemporalWorkerState{
				RampingBuildID: "b",
			},
			expectScales: map[string]uint32{"test-b": 3},
		},
		{
			name: "inactive target version needs scaling up",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"a": createDeploymentWithDefaultConnectionSpecHash(0),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"a": {Name: "test-a"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "a",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-a"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "b",
							Status:     temporaliov1alpha1.VersionStatusInactive,
							Deployment: &corev1.ObjectReference{Name: "test-b"},
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			expectScales: map[string]uint32{"test-a": 3},
		},
		{
			name: "HPA mode: rolled-back target was drained to zero, scale it back to 1",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					// The rolled-back target: exists, Spec.Replicas was explicitly set to 0 by drain
					"old": createDeploymentWithDefaultConnectionSpecHash(0),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"old": {Name: "test-old"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "old",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-old"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
			},
			// spec.Replicas == nil means HPA controls replicas
			spec:         &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectScales: map[string]uint32{"test-old": 1},
		},
		{
			name: "HPA mode: target deployment is brand-new (Spec.Replicas nil), no explicit scale needed",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					// New deployment created with nil replicas — Deployment controller defaults to 1.
					// Spec.Replicas is nil, so the condition d.Spec.Replicas != nil && *d.Spec.Replicas == 0 is false.
					"new": {
						ObjectMeta: metav1.ObjectMeta{Name: "test-new"},
						Spec:       appsv1.DeploymentSpec{Replicas: nil},
					},
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"new": {Name: "test-new"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
			},
			spec:         &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectScales: map[string]uint32{},
		},
		{
			name: "HPA mode: target has positive Spec.Replicas already (HPA managing), no explicit scale",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"old": createDeploymentWithDefaultConnectionSpecHash(3),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"old": {Name: "test-old"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "old",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-old"},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusCurrent,
						Deployment: &corev1.ObjectReference{Name: "test-new"},
					},
				},
			},
			spec:         &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectScales: map[string]uint32{},
		},
		{
			name: "don't scale down drained deployment before delay",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"b": createDeploymentWithDefaultConnectionSpecHash(3),
				},
				DeploymentRefs: map[string]*corev1.ObjectReference{
					"b": {Name: "test-b"},
				},
			}),
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "a",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-a"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "b",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-b"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour), // Recently drained
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{
						Duration: 4 * time.Hour, // Longer than 1 hour
					},
				},
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			expectScales: map[string]uint32{}, // No scaling yet because not enough time passed
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			scales := getScaleDeployments(logr.Discard(), tc.k8sState, tc.status, tc.spec, tc.wrts)
			assert.Equal(t, len(tc.expectScales), len(scales), "unexpected number of scales")
			actualScaleDeploymentNames := make([]string, 0)
			for deploymentRef, actualReplicas := range scales {
				expectedReplicas, ok := tc.expectScales[deploymentRef.Name]
				actualScaleDeploymentNames = append(actualScaleDeploymentNames, deploymentRef.Name)
				assert.True(t, ok, "did not expect to find Deployment %s in ScaleDeployments, but found it", deploymentRef.Name)
				assert.Equal(t, expectedReplicas, actualReplicas, "unexpected scale replicas")
			}
			for expectedName := range tc.expectScales {
				if !slices.Contains(actualScaleDeploymentNames, expectedName) {
					t.Errorf("expected to find Deployment %s in ScaleDeployments, but did not find it", expectedName)
				}
			}
		})
	}
}

// TestUpdateDeploymentInPlace_ReplicasNil verifies that updateDeploymentInPlace does not
// overwrite spec.replicas when spec.Replicas is nil (external autoscaler mode).
// Patching spec.replicas to nil would be a no-op anyway (Deployment defaulter resets nil→1),
// so the controller must simply stop writing the field when it doesn't own replicas.
func TestUpdateDeploymentWithPodTemplateSpec_ReplicasNilPreserved(t *testing.T) {
	five := int32(5)
	dep := &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{
			Replicas: &five, // HPA previously set to 5
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{}},
		},
	}
	spec := &temporaliov1alpha1.WorkerDeploymentSpec{} // spec.Replicas == nil
	updateDeploymentWithPodTemplateSpec(dep, spec.DeploymentSpec(), spec.WorkerOptions.TemporalNamespace, temporaliov1alpha1.ConnectionSpec{})
	require.NotNil(t, dep.Spec.Replicas)
	assert.Equal(t, int32(5), *dep.Spec.Replicas, "replicas must be preserved when spec.Replicas is nil")
}

func TestUpdateDeploymentWithPodTemplateSpec_StrategyApplied(t *testing.T) {
	maxUnavailable := intstr.FromString("5%")
	maxSurge := intstr.FromInt32(0)
	dep := &appsv1.Deployment{
		Spec: appsv1.DeploymentSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{}},
		},
	}
	spec := &temporaliov1alpha1.WorkerDeploymentSpec{
		Deployment: &appsv1.DeploymentSpec{
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxUnavailable: &maxUnavailable,
					MaxSurge:       &maxSurge,
				},
			},
		},
	}
	updateDeploymentWithPodTemplateSpec(dep, spec.DeploymentSpec(), spec.WorkerOptions.TemporalNamespace, temporaliov1alpha1.ConnectionSpec{})
	assert.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, dep.Spec.Strategy.Type)
	require.NotNil(t, dep.Spec.Strategy.RollingUpdate)
	assert.Equal(t, maxUnavailable, *dep.Spec.Strategy.RollingUpdate.MaxUnavailable)
	assert.Equal(t, maxSurge, *dep.Spec.Strategy.RollingUpdate.MaxSurge)
}

func TestGetUpdateDeployments_StrategyReconcile(t *testing.T) {
	maxUnavailable := intstr.FromString("5%")
	maxSurge := intstr.FromInt32(0)
	desiredDeploymentStrategy := appsv1.DeploymentStrategy{
		Type: appsv1.RollingUpdateDeploymentStrategyType,
		RollingUpdate: &appsv1.RollingUpdateDeployment{
			MaxUnavailable: &maxUnavailable,
			MaxSurge:       &maxSurge,
		},
	}
	desiredSpec := &temporaliov1alpha1.WorkerDeploymentSpec{
		Deployment: &appsv1.DeploymentSpec{
			Strategy: desiredDeploymentStrategy,
		},
	}

	currentDefault := intstr.FromString("25%")
	deployment := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "worker-v1"},
		Spec: appsv1.DeploymentSpec{
			Strategy: appsv1.DeploymentStrategy{
				Type: appsv1.RollingUpdateDeploymentStrategyType,
				RollingUpdate: &appsv1.RollingUpdateDeployment{
					MaxUnavailable: &currentDefault,
					MaxSurge:       &currentDefault,
				},
			},
		},
	}

	status := &temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "v1"},
		},
		CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "v1"},
		},
	}
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{"v1": deployment},
	})

	t.Run("updates when strategy differs", func(t *testing.T) {
		updates := getUpdateDeployments(k8sState, status, desiredSpec, temporaliov1alpha1.ConnectionSpec{})
		require.Len(t, updates, 1)
		assert.Equal(t, appsv1.RollingUpdateDeploymentStrategyType, updates[0].Spec.Strategy.Type)
		require.NotNil(t, updates[0].Spec.Strategy.RollingUpdate)
		assert.Equal(t, maxUnavailable, *updates[0].Spec.Strategy.RollingUpdate.MaxUnavailable)
		assert.Equal(t, maxSurge, *updates[0].Spec.Strategy.RollingUpdate.MaxSurge)
	})

	t.Run("no update when strategy same", func(t *testing.T) {
		deployment.Spec.Strategy = desiredDeploymentStrategy
		updates := getUpdateDeployments(k8sState, status, desiredSpec, temporaliov1alpha1.ConnectionSpec{})
		assert.Empty(t, updates)
	})
}

func TestShouldCreateDeployment(t *testing.T) {
	testCases := []struct {
		name                             string
		status                           *temporaliov1alpha1.WorkerDeploymentStatus
		spec                             *temporaliov1alpha1.WorkerDeploymentSpec
		expectCreates                    bool
		maxVersionsIneligibleForDeletion *int32 // set by env if non-nil, else default 75
	}{
		{
			name: "existing deployment should not create",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-123"},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectCreates: false,
		},
		{
			name: "target version without deployment should create",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "b",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: nil,
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectCreates: true,
		},
		{
			name: "should not create when version limit ineligible for deletion is reached (default limit)",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusNotRegistered,
						Deployment: nil,
					},
				},
				DeprecatedVersions: func() []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
					// default is NOT eligible for deletion, so 75 empty Deprecated Versions should block rollout
					r := make([]*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion, 75)
					for i := range r {
						r[i] = &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{}
					}
					return r
				}(),
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectCreates:                    false,
			maxVersionsIneligibleForDeletion: nil, // MaxVersions is nil, so uses default of 75
		},
		{
			name: "should not create when version limit ineligible for deletion is reached (custom limit)",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusNotRegistered,
						Deployment: nil,
					},
				},
				DeprecatedVersions: func() []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
					// default is NOT eligible for deletion, so 5 empty Deprecated Versions should block rollout
					r := make([]*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion, 5)
					for i := range r {
						r[i] = &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{}
					}
					return r
				}(),
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectCreates:                    false,
			maxVersionsIneligibleForDeletion: func() *int32 { i := int32(5); return &i }(),
		},
		{
			name: "should create when below version limit",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				VersionCount: 4,
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "new",
						Status:     temporaliov1alpha1.VersionStatusNotRegistered,
						Deployment: nil,
					},
				},
				DeprecatedVersions: func() []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
					r := make([]*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion, 4)
					for i := range r {
						r[i] = &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{}
					}
					return r
				}(),
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			},
			expectCreates:                    true,
			maxVersionsIneligibleForDeletion: func() *int32 { i := int32(5); return &i }(),
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			maxV := defaults.MaxVersionsIneligibleForDeletion
			if tc.maxVersionsIneligibleForDeletion != nil {
				maxV = *tc.maxVersionsIneligibleForDeletion
			}
			creates := shouldCreateDeployment(tc.status, maxV)
			assert.Equal(t, tc.expectCreates, creates, "unexpected create decision")
		})
	}
}

func TestGetTestWorkflows(t *testing.T) {
	testCases := []struct {
		name            string
		status          *temporaliov1alpha1.WorkerDeploymentStatus
		config          *Config
		expectWorkflows int
	}{
		{
			name: "gate workflow needed",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusInactive,
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
							{Name: "queue2"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusRunning,
						},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "456",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Gate: &temporaliov1alpha1.GateWorkflowConfig{
						WorkflowType: "TestWorkflow",
					},
				},
			},
			expectWorkflows: 1, // Only queue2 needs a workflow
		},
		{
			name: "no gate workflow",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusInactive,
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
							{Name: "queue2"},
						},
					},
				},
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			expectWorkflows: 0,
		},
		{
			name: "created version is not ready for gate workflows",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCreated,
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
						},
					},
				},
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Gate: &temporaliov1alpha1.GateWorkflowConfig{WorkflowType: "TestWorkflow"},
				},
			},
			expectWorkflows: 0,
		},
		{
			name: "gate workflow with empty task queues",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "123",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						TaskQueues: []temporaliov1alpha1.TaskQueue{},
					},
				},
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Gate: &temporaliov1alpha1.GateWorkflowConfig{
						WorkflowType: "TestWorkflow",
					},
				},
			},
			expectWorkflows: 0,
		},
		{
			name: "all test workflows already running",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusInactive,
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
							{Name: "queue2"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusRunning,
						},
						{
							TaskQueue: "queue2",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusCompleted,
						},
					},
				},
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Gate: &temporaliov1alpha1.GateWorkflowConfig{
						WorkflowType: "TestWorkflow",
					},
				},
			},
			expectWorkflows: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			workflows := getTestWorkflows(tc.status, tc.config, "test/namespace", nil, false)
			assert.Equal(t, tc.expectWorkflows, len(workflows), "unexpected number of test workflows")
		})
	}
}

func TestGetVersionConfigDiff(t *testing.T) {
	testCases := []struct {
		name              string
		strategy          temporaliov1alpha1.RolloutStrategy
		status            *temporaliov1alpha1.WorkerDeploymentStatus
		spec              *temporaliov1alpha1.WorkerDeploymentSpec
		state             *temporal.TemporalWorkerState
		expectConfig      bool
		expectSetCurrent  bool
		expectRampPercent *int32
	}{
		{
			name: "all at once strategy",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.123",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "456",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
			},
			spec:             &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectConfig:     true,
			expectSetCurrent: true,
		},
		{
			name: "created version waits for pollers",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.123",
						Status:       temporaliov1alpha1.VersionStatusCreated,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "456",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
			},
			spec:         &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectConfig: false,
		},
		{
			name: "progressive strategy",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{
						RampPercentage: 25,
						PauseDuration: metav1.Duration{
							Duration: 1 * time.Hour,
						},
					},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-30 * time.Minute),
						},
					},
					RampPercentage: nil,
					RampLastModifiedAt: &metav1.Time{
						Time: time.Now().Add(-30 * time.Minute),
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "456",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
			},
			spec:              &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectConfig:      true,
			expectSetCurrent:  false,
			expectRampPercent: int32Ptr(25),
		},
		{
			name: "rollback scenario - target equals current but different version is ramping",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour),
						},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID: "456",
							Status:  temporaliov1alpha1.VersionStatusRamping,
							HealthySince: &metav1.Time{
								Time: time.Now().Add(-30 * time.Minute),
							},
						},
					},
				},
			},
			spec:             &temporaliov1alpha1.WorkerDeploymentSpec{},
			state:            &temporal.TemporalWorkerState{RampingBuildID: "456"},
			expectConfig:     true,
			expectSetCurrent: false,
		},
		{
			name: "roll-forward scenario - target differs from current but different version is ramping",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "789",
						Status:  temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour),
						},
					},
				},
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID: "456",
							Status:  temporaliov1alpha1.VersionStatusRamping,
						},
					},
				},
			},
			spec:              &temporaliov1alpha1.WorkerDeploymentSpec{},
			expectConfig:      true,
			expectSetCurrent:  true,
			expectRampPercent: func() *int32 { f := int32(0); return &f }(),
		},
		{
			name: "gate configured with no current version should set current immediately",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Gate:     &temporaliov1alpha1.GateWorkflowConfig{WorkflowType: "TestWorkflow"},
				Steps: []temporaliov1alpha1.RolloutStep{
					{RampPercentage: 1, PauseDuration: metav1Duration(30 * time.Second)},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "123",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now()},
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusCompleted,
						},
					},
				},
				CurrentVersion: nil,
			},
			state: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"123": {BuildID: "123", AllTaskQueuesHaveUnversionedPoller: false},
				},
			},
			expectConfig:     true,
			expectSetCurrent: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := &Config{
				RolloutStrategy: tc.strategy,
			}
			versionConfig := getVersionConfigDiff(logr.Discard(), tc.status, tc.state, config)
			assert.Equal(t, tc.expectConfig, versionConfig != nil, "unexpected version config presence")
			if tc.expectConfig {
				assert.NotNil(t, versionConfig, "expected version config")
				assert.Equal(t, tc.expectSetCurrent, versionConfig.SetCurrent, "unexpected set current value")
				if tc.expectRampPercent != nil {
					assert.Equal(t, *tc.expectRampPercent, versionConfig.RampPercentage, "unexpected ramp percentage")
				}
			}
		})
	}
}

func TestGetVersionConfig_ProgressiveRolloutEdgeCases(t *testing.T) {
	testCases := map[string]struct {
		strategy          temporaliov1alpha1.RolloutStrategy
		status            *temporaliov1alpha1.WorkerDeploymentStatus
		state             *temporal.TemporalWorkerState
		expectConfig      bool
		expectSetCurrent  bool
		expectRampPercent int32
	}{
		"progressive rollout completes last step": {
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{RampPercentage: 25, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
					{RampPercentage: 50, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
					{RampPercentage: 75, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "456",
						Status:  temporaliov1alpha1.VersionStatusRamping,
						HealthySince: &metav1.Time{
							Time: time.Now().Add(-1 * time.Hour),
						},
					},
					RampingSince: &metav1.Time{
						Time: time.Now().Add(-4 * time.Hour), // Past all steps
					},
					RampPercentage: float32Ptr(75.0),
					RampLastModifiedAt: &metav1.Time{
						Time: time.Now().Add(-4 * time.Hour), // Past all steps
					},
				},
			},
			expectConfig:     true,
			expectSetCurrent: true,
		},
		"progressive rollout with nil RampingSince": {
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{RampPercentage: 25, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now()},
					},
					RampingSince:       nil,
					RampLastModifiedAt: nil,
				},
			},
			expectConfig:      true,
			expectRampPercent: 25, // First step
			expectSetCurrent:  false,
		},
		"progressive rollout at exact step boundary": {
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{RampPercentage: 25, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
					{RampPercentage: 50, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusRamping,
						HealthySince: &metav1.Time{Time: time.Now()},
					},
					RampingSince: &metav1.Time{
						Time: time.Now().Add(-4 * time.Hour),
					},
					RampPercentage: float32Ptr(25.0),
					RampLastModifiedAt: &metav1.Time{
						Time: time.Now().Add(-1 * time.Hour), // Exactly at step boundary
					},
				},
			},
			expectConfig:      true,
			expectRampPercent: 50, // When set as current, ramp is 0
			expectSetCurrent:  false,
		},
		"progressive rollout with zero ramp percentage step": {
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{RampPercentage: 25, PauseDuration: metav1.Duration{Duration: 30 * time.Minute}},
					{RampPercentage: 0, PauseDuration: metav1.Duration{Duration: 30 * time.Minute}},
					{RampPercentage: 50, PauseDuration: metav1.Duration{Duration: 30 * time.Minute}},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusRamping,
						HealthySince: &metav1.Time{Time: time.Now()},
					},
					RampingSince: &metav1.Time{
						Time: time.Now().Add(-45 * time.Minute), // In second step
					},
					RampLastModifiedAt: &metav1.Time{
						Time: time.Now().Add(-45 * time.Minute), // In second step
					},
				},
			},
			expectConfig:      true,
			expectRampPercent: 25, // Should maintain previous ramp value
			expectSetCurrent:  false,
		},
		"progressive rollout just past exact boundary": {
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{RampPercentage: 25, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
					{RampPercentage: 50, PauseDuration: metav1.Duration{Duration: 1 * time.Hour}},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusRamping,
						HealthySince: &metav1.Time{Time: time.Now()},
					},
					RampingSince: &metav1.Time{
						Time: time.Now().Add(-2*time.Hour - 1*time.Second), // Just past boundary
					},
					RampPercentage: float32Ptr(50.0),
					RampLastModifiedAt: &metav1.Time{
						Time: time.Now().Add(-2*time.Hour - 1*time.Second), // Just past boundary
					},
				},
			},
			expectConfig:      true,
			expectRampPercent: 0,
			expectSetCurrent:  true,
		},
		"nil rampLastModifiedAt should not cause a panic": {
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateProgressive,
				Steps: []temporaliov1alpha1.RolloutStep{
					{
						RampPercentage: 10,
						PauseDuration:  metav1.Duration{Duration: 30 * time.Second},
					},
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusRamping,
						HealthySince: &metav1.Time{Time: time.Now()},
					},
					RampingSince: &metav1.Time{
						Time: time.Now().Add(-2*time.Hour - 1*time.Second),
					},
					RampPercentage:     float32Ptr(10.0),
					RampLastModifiedAt: nil, // nil rampLastModifiedAt should not cause a panic!
				},
			},
			expectConfig:      false,
			expectRampPercent: 0,
			expectSetCurrent:  false,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			config := &Config{
				RolloutStrategy: tc.strategy,
			}
			versionConfig := getVersionConfigDiff(testlogr.New(t), tc.status, tc.state, config)
			assert.Equal(t, tc.expectConfig, versionConfig != nil, "unexpected version config presence")
			if tc.expectConfig {
				assert.Equal(t, tc.expectSetCurrent, versionConfig.SetCurrent, "unexpected set default value")
				if !tc.expectSetCurrent {
					assert.Equal(t, tc.expectRampPercent, versionConfig.RampPercentage, "unexpected ramp percentage")
				}
			}
		})
	}
}

func TestGetVersionConfig_ProgressiveRolloutOverTime(t *testing.T) {
	testCases := map[string]struct {
		steps                 []temporaliov1alpha1.RolloutStep
		reconcileFreq         time.Duration
		initialRamp           *int32
		expectRamps           []float32
		expectRolloutDuration time.Duration
	}{
		"no steps, no ramps": {
			steps:                 []temporaliov1alpha1.RolloutStep{},
			reconcileFreq:         time.Second,
			expectRamps:           nil,
			expectRolloutDuration: 5*time.Minute - time.Second, // should reach test timeout with zero ramps
		},
		"controller keeping up": {
			steps: []temporaliov1alpha1.RolloutStep{
				rolloutStep(25, 5*time.Second),
				rolloutStep(50, 10*time.Second),
				rolloutStep(75, 30*time.Second),
			},
			reconcileFreq:         time.Second,
			expectRamps:           []float32{25, 50, 75, 100},
			expectRolloutDuration: 5*time.Second + 10*time.Second + 30*time.Second + 3*time.Second,
		},
		"controller reconciles slower than step durations": {
			steps: []temporaliov1alpha1.RolloutStep{
				rolloutStep(25, 5*time.Second),
				rolloutStep(50, 10*time.Second),
				rolloutStep(75, 30*time.Second),
			},
			reconcileFreq:         time.Minute,
			expectRamps:           []float32{25, 50, 75, 100},
			expectRolloutDuration: 3 * time.Minute,
		},
		"pick up ramping from last step that is <= current ramp": {
			steps: []temporaliov1alpha1.RolloutStep{
				rolloutStep(5, 10*time.Second),
				rolloutStep(10, 10*time.Second),
				rolloutStep(25, 10*time.Second),
				rolloutStep(50, 10*time.Second),
			},
			reconcileFreq: time.Second,
			// Simulate a ramp value set manually via Temporal CLI
			initialRamp:           int32Ptr(20),
			expectRamps:           []float32{10, 25, 50, 100},
			expectRolloutDuration: 30*time.Second + 3*time.Second,
		},
		"pick up ramping from first step if current ramp less than all steps": {
			steps: []temporaliov1alpha1.RolloutStep{
				rolloutStep(10, 10*time.Second),
				rolloutStep(25, 10*time.Second),
				rolloutStep(50, 10*time.Second),
			},
			reconcileFreq: time.Second,
			// Simulate a ramp value set manually via Temporal CLI
			initialRamp:           int32Ptr(1),
			expectRamps:           []float32{10, 25, 50, 100},
			expectRolloutDuration: 30*time.Second + 3*time.Second,
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			var (
				diffs                 []float32
				testStart             = time.Now()
				testTimeout           = testStart.Add(5 * time.Minute)
				currentRampPercentage *float32
				now                   time.Time
				rampLastModified      *metav1.Time
			)

			// Simulate an initial ramping value that is different from existing steps in the rollout.
			// This could happen if the progressive rollout spec was updated, or if the user modified
			// the current ramp value externally, e.g. via the Temporal CLI/UI.
			if tc.initialRamp != nil {
				ramp := float32(*tc.initialRamp) // Already in percentage
				currentRampPercentage = &ramp
				// Imitate the "worst case" of ramp having just been updated.
				rampLastModified = &metav1.Time{Time: now}
			}

			for ct := testStart; ct.Before(testTimeout); ct = ct.Add(tc.reconcileFreq) {
				now = ct
				currentTime := metav1.NewTime(ct)

				config := handleProgressiveRollout(
					tc.steps,
					currentTime.Time,
					rampLastModified,
					currentRampPercentage,
					&VersionConfig{},
				)
				if config == nil {
					continue
				}

				// Keep track of the diff
				if config.SetCurrent {
					diffs = append(diffs, 100)
				} else {
					diffs = append(diffs, float32(config.RampPercentage))
				}

				// Set ramp value and last modified time if it was updated (simulates what Temporal server would return on next reconcile loop)
				if float32(config.RampPercentage) != 0 {
					rampLastModified = &currentTime
					rampPercentage := float32(config.RampPercentage)
					currentRampPercentage = &rampPercentage
				}

				// Exit early if ramping is complete
				if config.SetCurrent {
					break
				}
			}

			assert.Equal(t, tc.expectRamps, diffs)
			assert.Equal(t, tc.expectRolloutDuration, now.Sub(testStart))
		})
	}
}

func TestGetVersionConfig_GateWorkflowValidation(t *testing.T) {
	testCases := []struct {
		name         string
		strategy     temporaliov1alpha1.RolloutStrategy
		status       *temporaliov1alpha1.WorkerDeploymentStatus
		state        *temporal.TemporalWorkerState
		expectConfig bool
	}{
		{
			name: "gate workflow with failed test",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				Gate: &temporaliov1alpha1.GateWorkflowConfig{
					WorkflowType: "TestWorkflow",
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusFailed,
						},
					},
				},
			},
			expectConfig: false, // Should not proceed with failed test
		},
		{
			name: "gate workflow with cancelled test",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				Gate: &temporaliov1alpha1.GateWorkflowConfig{
					WorkflowType: "TestWorkflow",
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusCanceled,
						},
					},
				},
			},
			expectConfig: false, // Should not proceed with cancelled test
		},
		{
			name: "gate workflow with terminated test",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				Gate: &temporaliov1alpha1.GateWorkflowConfig{
					WorkflowType: "TestWorkflow",
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusTerminated,
						},
					},
				},
			},
			expectConfig: false, // Should not proceed with terminated test
		},
		{
			name: "gate workflow with incomplete tests",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				Gate: &temporaliov1alpha1.GateWorkflowConfig{
					WorkflowType: "TestWorkflow",
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
							{Name: "queue2"},
						},
					},
					TestWorkflows: []temporaliov1alpha1.WorkflowExecution{
						{
							TaskQueue: "queue1",
							Status:    temporaliov1alpha1.WorkflowExecutionStatusCompleted,
						},
						// Missing workflow for queue2
					},
				},
			},
			expectConfig: false, // Should not proceed with incomplete tests
		},
		{
			name: "gate workflow with empty task queues",
			strategy: temporaliov1alpha1.RolloutStrategy{
				Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				Gate: &temporaliov1alpha1.GateWorkflowConfig{
					WorkflowType: "TestWorkflow",
				},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusCurrent,
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "test/namespace.456",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: time.Now().Add(-1 * time.Hour)},
						TaskQueues:   []temporaliov1alpha1.TaskQueue{}, // Empty
					},
				},
			},
			expectConfig: false, // Should not proceed with no task queues
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			config := &Config{
				RolloutStrategy: tc.strategy,
			}
			versionConfig := getVersionConfigDiff(logr.Discard(), tc.status, tc.state, config)
			if tc.expectConfig {
				assert.NotNil(t, versionConfig, "expected version config")
			} else {
				assert.Nil(t, versionConfig, "expected no version config")
			}
		})
	}
}

func TestComplexVersionStateScenarios(t *testing.T) {
	testCases := []struct {
		name           string
		k8sState       *k8s.DeploymentState
		config         *Config
		status         *temporaliov1alpha1.WorkerDeploymentStatus
		spec           *temporaliov1alpha1.WorkerDeploymentSpec
		state          *temporal.TemporalWorkerState
		expectDeletes  int
		expectScales   int
		expectVersions []string
	}{
		{
			name: "multiple deprecated versions in different states",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"a": createDeploymentWithDefaultConnectionSpecHash(5),
					"b": createDeploymentWithDefaultConnectionSpecHash(3),
					"c": createDeploymentWithDefaultConnectionSpecHash(3),
					"d": createDeploymentWithDefaultConnectionSpecHash(1),
					"e": createDeploymentWithDefaultConnectionSpecHash(0),
				},
			}),
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "a",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-a"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "b",
							Status:     temporaliov1alpha1.VersionStatusInactive,
							Deployment: &corev1.ObjectReference{Name: "test-b"},
						},
					},
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "c",
							Status:     temporaliov1alpha1.VersionStatusDraining,
							Deployment: &corev1.ObjectReference{Name: "test-c"},
						},
					},
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "d",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-d"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-2 * time.Hour), // Recently drained
						},
					},
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "e",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-e"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-48 * time.Hour), // Long time drained
						},
						EligibleForDeletion: true,
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: 1 * time.Hour},
					DeleteDelay:    &metav1.Duration{Duration: 24 * time.Hour},
				},
				Replicas: func() *int32 { r := int32(5); return &r }(),
			},
			expectDeletes:  1, // Only e should be deleted (drained long enough and scaled to 0)
			expectScales:   2, // b needs scaling up, d needs scaling down
			expectVersions: []string{"b", "d"},
		},
		{
			name: "draining version not scaled down before delay",
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"a": createDeploymentWithDefaultConnectionSpecHash(3),
				},
			}),
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{},
			},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:    "a",
						Status:     temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "test-a"},
					},
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "a",
							Status:     temporaliov1alpha1.VersionStatusDrained,
							Deployment: &corev1.ObjectReference{Name: "test-a"},
						},
						DrainedSince: &metav1.Time{
							Time: time.Now().Add(-30 * time.Minute), // Not long enough
						},
					},
				},
			},
			spec: &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: 2 * time.Hour},
					DeleteDelay:    &metav1.Duration{Duration: 24 * time.Hour},
				},
				Replicas: func() *int32 { r := int32(3); return &r }(),
			},
			expectDeletes: 0,
			expectScales:  0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := GeneratePlan(logr.Discard(), tc.k8sState, tc.status, tc.spec, tc.state, createDefaultConnectionSpec(), tc.config, "test/namespace", defaults.MaxVersionsIneligibleForDeletion, nil, false, nil, "test-twd", types.UID("test-twd-uid"))
			require.NoError(t, err)

			assert.Equal(t, tc.expectDeletes, len(plan.DeleteDeployments), "unexpected number of deletes")
			assert.Equal(t, tc.expectScales, len(plan.ScaleDeployments), "unexpected number of scales")

			if tc.expectVersions != nil {
				scaledVersions := make([]string, 0, len(plan.ScaleDeployments))
				for ref := range plan.ScaleDeployments {
					// Extract build ID by looking up in status
					for _, v := range tc.status.DeprecatedVersions {
						if v.Deployment != nil && v.Deployment.Name == ref.Name {
							scaledVersions = append(scaledVersions, v.BuildID)
							break
						}
					}
					if tc.status.CurrentVersion != nil &&
						tc.status.CurrentVersion.Deployment != nil &&
						tc.status.CurrentVersion.Deployment.Name == ref.Name {
						scaledVersions = append(scaledVersions, tc.status.CurrentVersion.BuildID)
					}
				}
				// Sort for consistent comparison
				assert.ElementsMatch(t, tc.expectVersions, scaledVersions, "unexpected versions being scaled")
			}
		})
	}
}

func TestGetTestWorkflowID(t *testing.T) {
	testCases := []struct {
		name           string
		deploymentName string
		buildID        string
		taskQueue      string
		expectID       string
	}{
		{
			name:           "basic workflow ID generation",
			deploymentName: "test/namespace",
			buildID:        "123",
			taskQueue:      "my-queue",
			expectID:       "test-test/namespace:123-my-queue",
		},
		{
			name:           "workflow ID with special characters in queue name",
			deploymentName: "test/namespace",
			buildID:        "456",
			taskQueue:      "queue-with-dashes-and_underscores",
			expectID:       "test-test/namespace:456-queue-with-dashes-and_underscores",
		},
		{
			name:           "workflow ID with dots in version",
			deploymentName: "test/namespace",
			buildID:        "1.2.3",
			taskQueue:      "queue",
			expectID:       "test-test/namespace:1.2.3-queue",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			id := temporal.GetTestWorkflowID(tc.deploymentName, tc.buildID, tc.taskQueue)
			assert.Equal(t, tc.expectID, id, "unexpected workflow ID")
		})
	}
}

func TestCheckAndUpdateDeploymentConnectionSpec(t *testing.T) {
	tests := []struct {
		name                 string
		buildID              string
		existingDeployment   *appsv1.Deployment
		newConnection        temporaliov1alpha1.ConnectionSpec
		expectUpdate         bool
		expectSecretName     string
		expectHostPortEnv    string
		expectTLSServerName  string
		expectConnectionHash string
	}{
		{
			name:               "non-existing deployment does not result in an update",
			buildID:            "non-existent",
			existingDeployment: nil,
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           "new-host:7233",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "new-secret"},
			},
			expectUpdate: false,
		},
		{
			name:    "same connection spec hash does not update the existing deployment",
			buildID: "v1",
			existingDeployment: createTestDeploymentWithConnection(
				"test-worker", "v1",
				temporaliov1alpha1.ConnectionSpec{
					HostPort:           defaultHostPort(),
					MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
				},
			),
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           defaultHostPort(),
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
			},
			expectUpdate: false,
		},
		{
			name:    "different secret name triggers update",
			buildID: "v2",
			existingDeployment: createTestDeploymentWithConnection(
				"test-worker", "v2",
				temporaliov1alpha1.ConnectionSpec{
					HostPort:           defaultHostPort(),
					MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
				},
			),
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           defaultHostPort(),
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "new-secret"},
			},
			expectUpdate:      true,
			expectSecretName:  "new-secret",
			expectHostPortEnv: defaultHostPort(),
			expectConnectionHash: k8s.ComputeConnectionSpecHash(temporaliov1alpha1.ConnectionSpec{
				HostPort:           defaultHostPort(),
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "new-secret"},
			}),
		},
		{
			name:    "different host port triggers update",
			buildID: "v3",
			existingDeployment: createTestDeploymentWithConnection(
				"test-worker", "v3",
				temporaliov1alpha1.ConnectionSpec{
					HostPort:           defaultHostPort(),
					MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
				},
			),
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           "new-host:7233",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
			},
			expectUpdate:      true,
			expectSecretName:  defaultMutualTLSSecret(),
			expectHostPortEnv: "new-host:7233",
			expectConnectionHash: k8s.ComputeConnectionSpecHash(temporaliov1alpha1.ConnectionSpec{
				HostPort:           "new-host:7233",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
			}),
		},
		{
			name:    "both hostport and secret change triggers update",
			buildID: "v4",
			existingDeployment: createTestDeploymentWithConnection(
				"test-worker", "v4",
				temporaliov1alpha1.ConnectionSpec{
					HostPort:           defaultHostPort(),
					MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
				},
			),
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           "new-host:7233",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "new-secret"},
			},
			expectUpdate:      true,
			expectSecretName:  "new-secret",
			expectHostPortEnv: "new-host:7233",
			expectConnectionHash: k8s.ComputeConnectionSpecHash(temporaliov1alpha1.ConnectionSpec{
				HostPort:           "new-host:7233",
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "new-secret"},
			}),
		},
		{
			name:    "different TLS server name triggers env update",
			buildID: "v5",
			existingDeployment: createTestDeploymentWithConnection(
				"test-worker", "v5",
				temporaliov1alpha1.ConnectionSpec{
					HostPort: defaultHostPort(),
					TLS: &temporaliov1alpha1.ConnectionTLSConfig{
						ServerName: "old-server.example.com",
					},
					MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
				},
			),
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort: defaultHostPort(),
				TLS: &temporaliov1alpha1.ConnectionTLSConfig{
					ServerName: "new-server.example.com",
				},
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
			},
			expectUpdate:        true,
			expectSecretName:    defaultMutualTLSSecret(),
			expectHostPortEnv:   defaultHostPort(),
			expectTLSServerName: "new-server.example.com",
			expectConnectionHash: k8s.ComputeConnectionSpecHash(temporaliov1alpha1.ConnectionSpec{
				HostPort: defaultHostPort(),
				TLS: &temporaliov1alpha1.ConnectionTLSConfig{
					ServerName: "new-server.example.com",
				},
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
			}),
		},
		{
			name:    "empty mutual tls secret updates correctly",
			buildID: "v6",
			existingDeployment: createTestDeploymentWithConnection(
				"test-worker", "v6",
				temporaliov1alpha1.ConnectionSpec{
					HostPort:           defaultHostPort(),
					MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
				},
			),
			newConnection: temporaliov1alpha1.ConnectionSpec{
				HostPort:           defaultHostPort(),
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: ""},
			},
			expectUpdate:      true,
			expectSecretName:  "", // Should not update secret volume when empty
			expectHostPortEnv: defaultHostPort(),
			expectConnectionHash: k8s.ComputeConnectionSpecHash(temporaliov1alpha1.ConnectionSpec{
				HostPort:           defaultHostPort(),
				MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: ""},
			}),
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sState := &k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{},
			}

			buildID := tt.buildID
			if tt.existingDeployment != nil {
				k8sState.Deployments[buildID] = tt.existingDeployment
			}

			var result *appsv1.Deployment
			if d, ok := k8sState.Deployments[buildID]; ok && updateDeploymentConnectionIfStale(d, tt.newConnection) {
				result = d
			}

			if !tt.expectUpdate {
				assert.Nil(t, result, "Expected no update, but got deployment")
				return
			}

			require.NotNil(t, result, "Expected deployment update, but got nil")

			// Check that the connection hash annotation was updated
			actualHash := result.Spec.Template.Annotations[k8s.ConnectionSpecHashAnnotation]
			assert.Equal(t, tt.expectConnectionHash, actualHash, "Connection spec hash should be updated")

			// Check secret volume update (only if mTLS secret is not empty)
			if tt.newConnection.MutualTLSSecretRef.Name != "" {
				found := false
				for _, volume := range result.Spec.Template.Spec.Volumes {
					if volume.Name == "temporal-tls" && volume.Secret != nil {
						assert.Equal(t, tt.expectSecretName, volume.Secret.SecretName, "Secret name should be updated")
						found = true
						break
					}
				}
				assert.True(t, found, "Should find temporal-tls volume with updated secret")
			}

			// Check environment variable update
			found := false
			for _, container := range result.Spec.Template.Spec.Containers {
				for _, env := range container.Env {
					if env.Name == "TEMPORAL_ADDRESS" {
						assert.Equal(t, tt.expectHostPortEnv, env.Value, "TEMPORAL_ADDRESS should be updated")
						found = true
						break
					}
				}
			}
			assert.True(t, found, "Should find TEMPORAL_ADDRESS environment variable")

			if tt.expectTLSServerName != "" {
				found = false
				for _, container := range result.Spec.Template.Spec.Containers {
					for _, env := range container.Env {
						if env.Name == "TEMPORAL_TLS_SERVER_NAME" {
							assert.Equal(t, tt.expectTLSServerName, env.Value, "TEMPORAL_TLS_SERVER_NAME should be updated")
							found = true
							break
						}
					}
				}
				assert.True(t, found, "Should find TEMPORAL_TLS_SERVER_NAME environment variable")
			}
		})
	}
}

func TestUpdateDeploymentWithConnection_AuthModeTransitions(t *testing.T) {
	mtlsConn := func(host, secret string) temporaliov1alpha1.ConnectionSpec {
		return temporaliov1alpha1.ConnectionSpec{
			HostPort:           host,
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: secret},
		}
	}
	apiKeyConn := func(host, secret, key string) temporaliov1alpha1.ConnectionSpec {
		return temporaliov1alpha1.ConnectionSpec{
			HostPort: host,
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secret},
				Key:                  key,
			},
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
	hasVolume := func(d *appsv1.Deployment, name string) bool {
		for _, v := range d.Spec.Template.Spec.Volumes {
			if v.Name == name {
				return true
			}
		}
		return false
	}
	tlsSecretName := func(d *appsv1.Deployment) string {
		for _, v := range d.Spec.Template.Spec.Volumes {
			if v.Name == "temporal-tls" && v.Secret != nil {
				return v.Secret.SecretName
			}
		}
		return ""
	}
	hasMount := func(c corev1.Container, name string) bool {
		for _, m := range c.VolumeMounts {
			if m.Name == name {
				return true
			}
		}
		return false
	}
	run := func(existing temporaliov1alpha1.ConnectionSpec, newConn temporaliov1alpha1.ConnectionSpec, image string) *appsv1.Deployment {
		dep := createTestDeploymentWithConnection("test-worker", "v1", existing)
		dep.Spec.Template.Spec.Containers[0].Image = image
		require.True(t, updateDeploymentConnectionIfStale(dep, newConn), "connection change should trigger an update")
		return dep
	}

	t.Run("mTLS to API key", func(t *testing.T) {
		res := run(mtlsConn(defaultHostPort(), defaultMutualTLSSecret()), apiKeyConn("regional:7233", "api-secret", "key"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_API_KEY")
		require.True(t, ok, "TEMPORAL_API_KEY must be present")
		require.NotNil(t, e.ValueFrom)
		require.NotNil(t, e.ValueFrom.SecretKeyRef)
		assert.Equal(t, "api-secret", e.ValueFrom.SecretKeyRef.Name)

		_, ok = getEnv(c, "TEMPORAL_TLS")
		assert.False(t, ok, "TEMPORAL_TLS must be removed")
		_, ok = getEnv(c, "TEMPORAL_TLS_CLIENT_KEY_PATH")
		assert.False(t, ok)
		_, ok = getEnv(c, "TEMPORAL_TLS_CLIENT_CERT_PATH")
		assert.False(t, ok)
		assert.False(t, hasVolume(res, "temporal-tls"), "temporal-tls volume must be removed")
		assert.False(t, hasMount(c, "temporal-tls"), "temporal-tls mount must be removed")

		e, _ = getEnv(c, "TEMPORAL_ADDRESS")
		assert.Equal(t, "regional:7233", e.Value)
		assert.Equal(t, "v1-image:pinned", c.Image, "image must not be clobbered")
	})

	t.Run("API key to mTLS", func(t *testing.T) {
		res := run(apiKeyConn(defaultHostPort(), "old-api", "key"), mtlsConn("mtls-host:7233", "tls-secret"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok)
		assert.Equal(t, "true", e.Value)
		_, ok = getEnv(c, "TEMPORAL_TLS_CLIENT_KEY_PATH")
		assert.True(t, ok)
		_, ok = getEnv(c, "TEMPORAL_TLS_CLIENT_CERT_PATH")
		assert.True(t, ok)
		assert.True(t, hasVolume(res, "temporal-tls"))
		assert.Equal(t, "tls-secret", tlsSecretName(res))
		assert.True(t, hasMount(c, "temporal-tls"))

		_, ok = getEnv(c, "TEMPORAL_API_KEY")
		assert.False(t, ok, "TEMPORAL_API_KEY must be removed")
		assert.Equal(t, "v1-image:pinned", c.Image)
	})

	t.Run("API key to API key secret rename", func(t *testing.T) {
		res := run(apiKeyConn(defaultHostPort(), "old-api", "key"), apiKeyConn(defaultHostPort(), "new-api", "key"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]
		e, ok := getEnv(c, "TEMPORAL_API_KEY")
		require.True(t, ok)
		require.NotNil(t, e.ValueFrom)
		require.NotNil(t, e.ValueFrom.SecretKeyRef)
		assert.Equal(t, "new-api", e.ValueFrom.SecretKeyRef.Name)
		assert.False(t, hasVolume(res, "temporal-tls"))
	})

	t.Run("same-mode mTLS secret rename (regression)", func(t *testing.T) {
		res := run(mtlsConn(defaultHostPort(), defaultMutualTLSSecret()), mtlsConn(defaultHostPort(), "rotated-secret"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]
		assert.True(t, hasVolume(res, "temporal-tls"))
		assert.Equal(t, "rotated-secret", tlsSecretName(res))
		_, ok := getEnv(c, "TEMPORAL_TLS")
		assert.True(t, ok)
		_, ok = getEnv(c, "TEMPORAL_API_KEY")
		assert.False(t, ok)
		assert.Equal(t, "v1-image:pinned", c.Image)
	})

	caCertConn := func(host, apiSecret, caSecret string) temporaliov1alpha1.ConnectionSpec {
		return temporaliov1alpha1.ConnectionSpec{
			HostPort: host,
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: apiSecret},
				Key:                  "key",
			},
			TLS: &temporaliov1alpha1.ConnectionTLSConfig{
				CACertSecretRef: &temporaliov1alpha1.SecretReference{Name: caSecret},
			},
		}
	}
	caVolumeSecretName := func(d *appsv1.Deployment) string {
		for _, v := range d.Spec.Template.Spec.Volumes {
			if v.Name == "temporal-tls-ca" && v.Secret != nil {
				return v.Secret.SecretName
			}
		}
		return ""
	}

	t.Run("API key to API key with CA cert", func(t *testing.T) {
		res := run(apiKeyConn(defaultHostPort(), "api-secret", "key"), caCertConn("private-ca-host:7233", "api-secret", "ca-secret"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok, "TEMPORAL_TLS must be set once a CA cert is configured")
		assert.Equal(t, "true", e.Value)

		e, ok = getEnv(c, "TEMPORAL_TLS_SERVER_CA_CERT_PATH")
		require.True(t, ok, "TEMPORAL_TLS_SERVER_CA_CERT_PATH must be set")
		assert.Equal(t, "/etc/temporal/tls-ca/ca.crt", e.Value)

		assert.True(t, hasMount(c, "temporal-tls-ca"))
		assert.True(t, hasVolume(res, "temporal-tls-ca"))
		assert.Equal(t, "ca-secret", caVolumeSecretName(res))

		// API key must still be present alongside the CA config.
		_, ok = getEnv(c, "TEMPORAL_API_KEY")
		assert.True(t, ok)
	})

	t.Run("API key with CA cert back to plain API key removes the CA volume and mount", func(t *testing.T) {
		res := run(caCertConn(defaultHostPort(), "api-secret", "ca-secret"), apiKeyConn(defaultHostPort(), "api-secret", "key"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		_, ok := getEnv(c, "TEMPORAL_TLS")
		assert.False(t, ok, "TEMPORAL_TLS must be removed once the CA cert is unset")
		_, ok = getEnv(c, "TEMPORAL_TLS_SERVER_CA_CERT_PATH")
		assert.False(t, ok)
		assert.False(t, hasMount(c, "temporal-tls-ca"))
		assert.False(t, hasVolume(res, "temporal-tls-ca"))
	})

	t.Run("same-mode CA cert secret rotation", func(t *testing.T) {
		res := run(caCertConn(defaultHostPort(), "api-secret", "old-ca-secret"), caCertConn(defaultHostPort(), "api-secret", "new-ca-secret"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		assert.True(t, hasVolume(res, "temporal-tls-ca"))
		assert.Equal(t, "new-ca-secret", caVolumeSecretName(res))
		assert.True(t, hasMount(c, "temporal-tls-ca"))
	})

	saTokenConn := func(host, audience string, expiration int64) temporaliov1alpha1.ConnectionSpec {
		spec := temporaliov1alpha1.ConnectionSpec{
			HostPort:            host,
			ServiceAccountToken: &temporaliov1alpha1.ServiceAccountTokenAuth{Audience: audience},
		}
		if expiration != 0 {
			spec.ServiceAccountToken.ExpirationSeconds = &expiration
		}
		return spec
	}
	saTokenAudience := func(d *appsv1.Deployment) string {
		for _, v := range d.Spec.Template.Spec.Volumes {
			if v.Name == "temporal-sa-token" && v.Projected != nil && len(v.Projected.Sources) == 1 && v.Projected.Sources[0].ServiceAccountToken != nil {
				return v.Projected.Sources[0].ServiceAccountToken.Audience
			}
		}
		return ""
	}

	t.Run("API key to service account token", func(t *testing.T) {
		res := run(apiKeyConn(defaultHostPort(), "api-secret", "key"), saTokenConn("sa-host:7233", "temporal", 3600), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		e, ok := getEnv(c, "TEMPORAL_API_KEY_FILE")
		require.True(t, ok, "TEMPORAL_API_KEY_FILE must be present")
		assert.Equal(t, "/var/run/secrets/temporal.io/serviceaccount/token", e.Value)
		_, ok = getEnv(c, "TEMPORAL_API_KEY")
		assert.False(t, ok, "TEMPORAL_API_KEY must be removed")
		e, ok = getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok)
		assert.Equal(t, "true", e.Value)
		assert.True(t, hasVolume(res, "temporal-sa-token"))
		assert.Equal(t, "temporal", saTokenAudience(res))
		assert.True(t, hasMount(c, "temporal-sa-token"))
		assert.False(t, hasVolume(res, "temporal-tls"))
		assert.Equal(t, "v1-image:pinned", c.Image)
	})

	t.Run("service account token to mTLS", func(t *testing.T) {
		res := run(saTokenConn(defaultHostPort(), "temporal", 0), mtlsConn("mtls-host:7233", "tls-secret"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		assert.True(t, hasVolume(res, "temporal-tls"))
		assert.Equal(t, "tls-secret", tlsSecretName(res))
		_, ok := getEnv(c, "TEMPORAL_API_KEY_FILE")
		assert.False(t, ok, "TEMPORAL_API_KEY_FILE must be removed")
		assert.False(t, hasVolume(res, "temporal-sa-token"))
		assert.False(t, hasMount(c, "temporal-sa-token"))
	})

	t.Run("service account token audience change updates the projected volume", func(t *testing.T) {
		res := run(saTokenConn(defaultHostPort(), "temporal", 3600), saTokenConn(defaultHostPort(), "other-aud", 7200), "v1-image:pinned")
		assert.Equal(t, "other-aud", saTokenAudience(res))
		_, ok := getEnv(res.Spec.Template.Spec.Containers[0], "TEMPORAL_API_KEY_FILE")
		assert.True(t, ok)
	})

	t.Run("service account token to no credentials removes the token volume", func(t *testing.T) {
		res := run(saTokenConn(defaultHostPort(), "temporal", 3600), temporaliov1alpha1.ConnectionSpec{HostPort: defaultHostPort()}, "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]
		_, ok := getEnv(c, "TEMPORAL_API_KEY_FILE")
		assert.False(t, ok)
		_, ok = getEnv(c, "TEMPORAL_TLS")
		assert.False(t, ok)
		assert.False(t, hasVolume(res, "temporal-sa-token"))
		assert.False(t, hasMount(c, "temporal-sa-token"))
	})

	t.Run("mTLS to CA cert (auth mode switch)", func(t *testing.T) {
		res := run(mtlsConn(defaultHostPort(), defaultMutualTLSSecret()), caCertConn("private-ca-host:7233", "api-secret", "ca-secret"), "v1-image:pinned")
		c := res.Spec.Template.Spec.Containers[0]

		// mTLS artifacts must be fully removed.
		_, ok := getEnv(c, "TEMPORAL_TLS_CLIENT_KEY_PATH")
		assert.False(t, ok)
		_, ok = getEnv(c, "TEMPORAL_TLS_CLIENT_CERT_PATH")
		assert.False(t, ok)
		assert.False(t, hasMount(c, "temporal-tls"))
		assert.False(t, hasVolume(res, "temporal-tls"))

		// CA-cert artifacts must be present, and TEMPORAL_TLS stays true across the switch.
		e, ok := getEnv(c, "TEMPORAL_TLS")
		require.True(t, ok)
		assert.Equal(t, "true", e.Value)
		assert.True(t, hasMount(c, "temporal-tls-ca"))
		assert.Equal(t, "ca-secret", caVolumeSecretName(res))
	})

}

func TestCheckAndUpdateDeploymentPodTemplateSpec(t *testing.T) {
	tests := []struct {
		name               string
		buildID            string
		existingDeployment *appsv1.Deployment
		newSpec            *temporaliov1alpha1.WorkerDeploymentSpec
		connection         temporaliov1alpha1.ConnectionSpec
		expectUpdate       bool
		expectImage        string
	}{
		{
			name:               "non-existing deployment does not result in an update",
			buildID:            "non-existent",
			existingDeployment: nil,
			newSpec:            createWorkerSpecWithBuildID("stable-build-id"),
			connection:         createDefaultConnectionSpec(),
			expectUpdate:       false,
		},
		{
			name:               "no update when buildID is not explicitly set (auto-generated buildID)",
			buildID:            "v1",
			existingDeployment: createDeploymentForDriftTest(1, "v1", "old-image:v1"),
			newSpec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(1),
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "worker", Image: "new-image:v2"},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace: "test-namespace",
					// BuildID not set - means auto-generated
				},
			},
			connection:   createDefaultConnectionSpec(),
			expectUpdate: false, // No update because BuildID is not explicitly set
		},
		{
			name:               "same image does not trigger update when buildID is set",
			buildID:            "stable-build-id",
			existingDeployment: createDeploymentForDriftTest(1, "stable-build-id", "my-image:v1"),
			newSpec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(1),
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "worker", Image: "my-image:v1"},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace:   "test-namespace",
					UnsafeCustomBuildID: "stable-build-id",
				},
			},
			connection:   createDefaultConnectionSpec(),
			expectUpdate: false, // No update because image is the same
		},
		{
			name:               "different image triggers update when buildID is set",
			buildID:            "stable-build-id",
			existingDeployment: createDeploymentForDriftTest(1, "stable-build-id", "old-image:v1"),
			newSpec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(1),
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "worker", Image: "new-image:v2"},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace:   "test-namespace",
					UnsafeCustomBuildID: "stable-build-id",
				},
			},
			connection:   createDefaultConnectionSpec(),
			expectUpdate: true,
			expectImage:  "new-image:v2",
		},
		{
			name:               "replicas-only change does not trigger update (handled by scaling logic)",
			buildID:            "stable-build-id",
			existingDeployment: createDeploymentForDriftTest(1, "stable-build-id", "my-image:v1"),
			newSpec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(3), // Changed from 1 to 3
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							// Same image as stored - hash will match
							{Name: "worker", Image: "my-image:v1"},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace:   "test-namespace",
					UnsafeCustomBuildID: "stable-build-id",
				},
			},
			connection: createDefaultConnectionSpec(),
			// Replicas are not part of PodTemplateSpec, so hash won't change.
			// Replicas changes are handled by getScaleDeployments() instead.
			expectUpdate: false,
		},
		{
			name:    "env var change triggers update when buildID is set",
			buildID: "stable-build-id",
			existingDeployment: createDeploymentForDriftTestWithEnv(1, "stable-build-id", "my-image:v1",
				[]corev1.EnvVar{{Name: "MY_VAR", Value: "old-value"}}),
			newSpec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(1),
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{
								Name:  "worker",
								Image: "my-image:v1",
								Env:   []corev1.EnvVar{{Name: "MY_VAR", Value: "new-value"}},
							},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace:   "test-namespace",
					UnsafeCustomBuildID: "stable-build-id",
				},
			},
			connection:   createDefaultConnectionSpec(),
			expectUpdate: true,
			expectImage:  "my-image:v1",
		},
		{
			name:               "backwards compat: no hash annotation means no update",
			buildID:            "stable-build-id",
			existingDeployment: createDeploymentWithoutHashAnnotation(1, "stable-build-id", "old-image:v1"),
			newSpec: &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: int32Ptr(1),
				Template: &corev1.PodTemplateSpec{
					Spec: corev1.PodSpec{
						Containers: []corev1.Container{
							{Name: "worker", Image: "new-image:v2"},
						},
					},
				},
				WorkerOptions: temporaliov1alpha1.WorkerOptions{
					TemporalNamespace:   "test-namespace",
					UnsafeCustomBuildID: "stable-build-id",
				},
			},
			connection: createDefaultConnectionSpec(),
			// Legacy deployment without hash annotation should not trigger update
			// to maintain backwards compatibility
			expectUpdate: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			k8sState := &k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{},
			}

			buildID := tt.buildID
			if tt.existingDeployment != nil {
				k8sState.Deployments[buildID] = tt.existingDeployment
			}

			originalSpec := tt.newSpec.DeepCopy()
			var result *appsv1.Deployment
			if d, ok := k8sState.Deployments[buildID]; ok && checkAndUpdateGroupPodTemplateSpec(d, tt.newSpec, tt.connection) {
				result = d
			}
			assert.Equal(t, originalSpec, tt.newSpec, "Controller modifications must not mutate the worker spec")

			if !tt.expectUpdate {
				assert.Nil(t, result, "Expected no update, but got deployment")
				return
			}

			require.NotNil(t, result, "Expected deployment update, but got nil")

			// Check container image was updated
			if tt.expectImage != "" {
				require.Len(t, result.Spec.Template.Spec.Containers, 1, "Should have one container")
				assert.Equal(t, tt.expectImage, result.Spec.Template.Spec.Containers[0].Image, "Container image should be updated")
			}

			// Check that controller-injected env vars are present
			found := false
			for _, container := range result.Spec.Template.Spec.Containers {
				for _, env := range container.Env {
					if env.Name == "TEMPORAL_WORKER_BUILD_ID" {
						assert.Equal(t, buildID, env.Value, "TEMPORAL_WORKER_BUILD_ID should be set")
						found = true
						break
					}
				}
			}
			assert.True(t, found, "Should find TEMPORAL_WORKER_BUILD_ID environment variable")

			assert.False(t, checkAndUpdateGroupPodTemplateSpec(result, tt.newSpec, tt.connection),
				"An unchanged pod template should not trigger another update")
		})
	}
}

// Helper function to create a deployment with the specified replicas and the default connection spec hash
func createDeploymentWithDefaultConnectionSpecHash(replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-deployment",
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8s.ConnectionSpecHashAnnotation: k8s.ComputeConnectionSpecHash(createDefaultConnectionSpec()),
					},
				},
			},
			Strategy: temporaliov1alpha1.DefaultDeploymentStrategy(),
		},
	}
}

// Helper function to create a deployment with the specified replicas and with a non-default connection spec hash
func createDeploymentWithExpiredConnectionSpecHash(replicas int32) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-deployment",
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8s.ConnectionSpecHashAnnotation: k8s.ComputeConnectionSpecHash(createOutdatedConnectionSpec()),
					},
				},
			},
			Strategy: temporaliov1alpha1.DefaultDeploymentStrategy(),
		},
	}
}

// Helper function to create a deployment for drift testing
func createDeploymentForDriftTest(replicas int32, buildID string, image string) *appsv1.Deployment {
	r := replicas
	// Create the user-provided pod template spec (without controller modifications)
	userTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "worker",
					Image: image,
				},
			},
		},
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-deployment",
			Labels: map[string]string{
				k8s.BuildIDLabel: buildID,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &r,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					k8s.BuildIDLabel: buildID,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8s.ConnectionSpecHashAnnotation:  k8s.ComputeConnectionSpecHash(createDefaultConnectionSpec()),
						k8s.PodTemplateSpecHashAnnotation: k8s.ComputePodTemplateSpecHash(userTemplate),
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "worker",
							Image: image,
							Env: []corev1.EnvVar{
								{Name: "TEMPORAL_DEPLOYMENT_NAME", Value: "test/my-worker"},
							},
						},
					},
				},
			},
			Strategy: temporaliov1alpha1.DefaultDeploymentStrategy(),
		},
	}
}

// createDeploymentForDriftTestWithEnv creates a deployment for drift testing with custom env vars
func createDeploymentForDriftTestWithEnv(replicas int32, buildID string, image string, envVars []corev1.EnvVar) *appsv1.Deployment {
	r := replicas
	// Create the user-provided pod template spec (without controller modifications)
	userTemplate := corev1.PodTemplateSpec{
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:  "worker",
					Image: image,
					Env:   envVars,
				},
			},
		},
	}
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-deployment",
			Labels: map[string]string{
				k8s.BuildIDLabel: buildID,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &r,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					k8s.BuildIDLabel: buildID,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8s.ConnectionSpecHashAnnotation:  k8s.ComputeConnectionSpecHash(createDefaultConnectionSpec()),
						k8s.PodTemplateSpecHashAnnotation: k8s.ComputePodTemplateSpecHash(userTemplate),
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "worker",
							Image: image,
							Env: append(envVars, corev1.EnvVar{
								Name: "TEMPORAL_DEPLOYMENT_NAME", Value: "test/my-worker",
							}),
						},
					},
				},
			},
			Strategy: temporaliov1alpha1.DefaultDeploymentStrategy(),
		},
	}
}

// createDeploymentWithoutHashAnnotation creates a deployment without the pod template spec hash (for backwards compat testing)
func createDeploymentWithoutHashAnnotation(replicas int32, buildID string, image string) *appsv1.Deployment {
	r := replicas
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name: "test-deployment",
			Labels: map[string]string{
				k8s.BuildIDLabel: buildID,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &r,
			Selector: &metav1.LabelSelector{
				MatchLabels: map[string]string{
					k8s.BuildIDLabel: buildID,
				},
			},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						// Only connection spec hash, no pod template spec hash
						k8s.ConnectionSpecHashAnnotation: k8s.ComputeConnectionSpecHash(createDefaultConnectionSpec()),
					},
				},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:  "worker",
							Image: image,
							Env: []corev1.EnvVar{
								{Name: "TEMPORAL_DEPLOYMENT_NAME", Value: "test/my-worker"},
							},
						},
					},
				},
			},
		},
	}
}

func int32Ptr(v int32) *int32 {
	return &v
}

// drainingVersionStatus returns a status with current version "new" and
// draining version "old".
func drainingVersionStatus() *temporaliov1alpha1.WorkerDeploymentStatus {
	return &temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
				BuildID:    "new",
				Status:     temporaliov1alpha1.VersionStatusCurrent,
				Deployment: &corev1.ObjectReference{Name: "test-new"},
			},
		},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{
				BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
					BuildID:    "old",
					Status:     temporaliov1alpha1.VersionStatusDraining,
					Deployment: &corev1.ObjectReference{Name: "test-old"},
				},
			},
		},
	}
}

func float32Ptr(v float32) *float32 {
	return &v
}

func metav1Duration(d time.Duration) metav1.Duration {
	return metav1.Duration{Duration: d}
}

func rolloutStep(ramp int32, d time.Duration) temporaliov1alpha1.RolloutStep {
	return temporaliov1alpha1.RolloutStep{
		RampPercentage: int(ramp),
		PauseDuration:  metav1Duration(d),
	}
}

// Helper function to create a default ConnectionSpec used for testing purposes
func createDefaultConnectionSpec() temporaliov1alpha1.ConnectionSpec {
	return temporaliov1alpha1.ConnectionSpec{
		HostPort:           defaultHostPort(),
		MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: defaultMutualTLSSecret()},
	}
}

// Helper function to create a ConnectionSpec with an outdated secret
func createOutdatedConnectionSpec() temporaliov1alpha1.ConnectionSpec {
	return temporaliov1alpha1.ConnectionSpec{
		HostPort:           defaultHostPort(),
		MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "outdated-secret"},
	}
}

func defaultHostPort() string {
	return "default-host:7233"
}

func defaultMutualTLSSecret() string {
	return "default-secret"
}

// createDefaultWorkerSpec creates a default WorkerDeploymentSpec for testing
func createDefaultWorkerSpec() *temporaliov1alpha1.WorkerDeploymentSpec {
	return &temporaliov1alpha1.WorkerDeploymentSpec{
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "worker",
						Image: "test-image:latest",
					},
				},
			},
		},
		WorkerOptions: temporaliov1alpha1.WorkerOptions{
			TemporalNamespace: "test-namespace",
		},
	}
}

// createWorkerSpecWithBuildID creates a worker spec with an explicit UnsafeCustomBuildID set
func createWorkerSpecWithBuildID(buildID string) *temporaliov1alpha1.WorkerDeploymentSpec {
	return &temporaliov1alpha1.WorkerDeploymentSpec{
		Replicas: int32Ptr(1),
		Template: &corev1.PodTemplateSpec{
			Spec: corev1.PodSpec{
				Containers: []corev1.Container{
					{
						Name:  "worker",
						Image: "test-image:latest",
					},
				},
			},
		},
		WorkerOptions: temporaliov1alpha1.WorkerOptions{
			TemporalNamespace:   "test-namespace",
			UnsafeCustomBuildID: buildID,
		},
	}
}

// createTestDeploymentWithConnection creates a test deployment with the specified connection spec
func createTestDeploymentWithConnection(deploymentName, buildID string, connection temporaliov1alpha1.ConnectionSpec) *appsv1.Deployment {
	return k8s.NewDeploymentWithOwnerRef(
		&metav1.TypeMeta{},
		&metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
		createDefaultWorkerSpec(),
		deploymentName,
		buildID,
		connection,
		"",
	)
}

func TestResolveGateInput(t *testing.T) {
	testCases := []struct {
		name                string
		gate                *temporaliov1alpha1.GateWorkflowConfig
		namespace           string
		configMapData       map[string]string
		configMapBinaryData map[string][]byte
		secretData          map[string][]byte
		expected            []byte
		expectedIsSecret    bool
		expectedError       string
	}{
		{
			name:      "nil gate returns nil",
			gate:      nil,
			namespace: "test-ns",
			expected:  nil,
		},
		{
			name: "inline input returns raw bytes",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				Input: &apiextensionsv1.JSON{
					Raw: []byte(`{"key": "value"}`),
				},
			},
			namespace: "test-ns",
			expected:  []byte(`{"key": "value"}`),
		},
		{
			name: "both input and inputFrom set returns error",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				Input: &apiextensionsv1.JSON{
					Raw: []byte(`{"key": "value"}`),
				},
				InputFrom: &temporaliov1alpha1.GateInputSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-cm"},
						Key:                  "test-key",
					},
				},
			},
			namespace:     "test-ns",
			expectedError: "both spec.rollout.gate.input and spec.rollout.gate.inputFrom are set",
		},
		{
			name:      "nil inputFrom returns nil",
			gate:      &temporaliov1alpha1.GateWorkflowConfig{},
			namespace: "test-ns",
			expected:  nil,
		},
		{
			name: "both configMapKeyRef and secretKeyRef set returns error",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-cm"},
						Key:                  "test-key",
					},
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-secret"},
						Key:                  "test-key",
					},
				},
			},
			namespace:     "test-ns",
			expectedError: "spec.rollout.gate.inputFrom must set exactly one of configMapKeyRef or secretKeyRef",
		},
		{
			name: "neither configMapKeyRef nor secretKeyRef set returns error",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{},
			},
			namespace:     "test-ns",
			expectedError: "spec.rollout.gate.inputFrom must set exactly one of configMapKeyRef or secretKeyRef",
		},
		{
			name: "configMapKeyRef with data returns value",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-cm"},
						Key:                  "test-key",
					},
				},
			},
			namespace: "test-ns",
			configMapData: map[string]string{
				"test-key": `{"config": "from-cm"}`,
			},
			expected: []byte(`{"config": "from-cm"}`),
		},
		{
			name: "configMapKeyRef with binary data returns value",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-cm"},
						Key:                  "test-key",
					},
				},
			},
			namespace: "test-ns",
			configMapBinaryData: map[string][]byte{
				"test-key": []byte(`{"config": "from-cm-binary"}`),
			},
			expected: []byte(`{"config": "from-cm-binary"}`),
		},
		{
			name: "configMapKeyRef with missing key returns error",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{
					ConfigMapKeyRef: &corev1.ConfigMapKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-cm"},
						Key:                  "missing-key",
					},
				},
			},
			namespace: "test-ns",
			configMapData: map[string]string{
				"other-key": `{"config": "value"}`,
			},
			expectedError: `key "missing-key" not found in ConfigMap test-ns/test-cm`,
		},
		{
			name: "secretKeyRef with data returns value",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-secret"},
						Key:                  "test-key",
					},
				},
			},
			namespace: "test-ns",
			secretData: map[string][]byte{
				"test-key": []byte(`{"secret": "data"}`),
			},
			expected:         []byte(`{"secret": "data"}`),
			expectedIsSecret: true,
		},
		{
			name: "secretKeyRef with missing key returns error",
			gate: &temporaliov1alpha1.GateWorkflowConfig{
				InputFrom: &temporaliov1alpha1.GateInputSource{
					SecretKeyRef: &corev1.SecretKeySelector{
						LocalObjectReference: corev1.LocalObjectReference{Name: "test-secret"},
						Key:                  "missing-key",
					},
				},
			},
			namespace: "test-ns",
			secretData: map[string][]byte{
				"other-key": []byte(`{"secret": "value"}`),
			},
			expectedError: `key "missing-key" not found in Secret test-ns/test-secret`,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, isSecret, err := ResolveGateInput(tc.gate, tc.namespace, tc.configMapData, tc.configMapBinaryData, tc.secretData)

			if tc.expectedError != "" {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), tc.expectedError)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expected, result)
				assert.Equal(t, tc.expectedIsSecret, isSecret)
			}
		})
	}
}

func TestGetWorkerResourceApplies(t *testing.T) {
	testCases := []struct {
		name              string
		wrts              []temporaliov1alpha1.WorkerResourceTemplate
		k8sState          *k8s.DeploymentState
		deleteDeployments []*appsv1.Deployment
		expectCount       int
	}{
		{
			name: "no WRTs produces no applies",
			wrts: nil,
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
				},
			}),
			expectCount: 0,
		},
		{
			name: "no deployments produces no applies",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{},
			}),
			expectCount: 0,
		},
		{
			name: "1 WRT × 1 deployment produces 1 apply",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
				},
			}),
			expectCount: 1,
		},
		{
			name: "1 WRT × 2 deployments produces 2 applies",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
					"build-b": createDeploymentWithUID("worker-build-b", "uid-b"),
				},
			}),
			expectCount: 2,
		},
		{
			name: "2 WRTs × 1 deployment produces 2 applies",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
				createTestWRT("my-pdb", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
				},
			}),
			expectCount: 2,
		},
		{
			name: "2 WRTs × 2 deployments produces 4 applies",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
				createTestWRT("my-pdb", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
					"build-b": createDeploymentWithUID("worker-build-b", "uid-b"),
				},
			}),
			expectCount: 4,
		},
		{
			name: "WRT with nil Raw is skipped without blocking others",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				{
					ObjectMeta: metav1.ObjectMeta{Name: "nil-raw", Namespace: "default"},
					Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
						WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
						Template:            runtime.RawExtension{Raw: nil},
					},
				},
				createTestWRT("my-hpa", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
				},
			}),
			expectCount: 1, // only the valid WRT
		},
		{
			name: "WRT with invalid template produces a RenderError entry without blocking others",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRTWithInvalidTemplate("bad-template", "my-worker"),
				createTestWRT("my-hpa", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
				},
			}),
			expectCount: 2, // 1 render-error entry + 1 valid apply
		},
		{
			name: "deployments in delete list are skipped",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				createTestWRT("my-hpa", "my-worker"),
			},
			k8sState: testhelpers.DefaultGroupState(&k8s.DeploymentState{
				Deployments: map[string]*appsv1.Deployment{
					"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
					"build-b": createDeploymentWithUID("worker-build-b", "uid-b"),
				},
			}),
			deleteDeployments: []*appsv1.Deployment{
				createDeploymentWithUID("worker-build-b", "uid-b"),
			},
			expectCount: 1, // only build-a; build-b is being deleted
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			applies := getWorkerResourceApplies(logr.Discard(), tc.wrts, tc.k8sState, "test-temporal-ns", tc.deleteDeployments, nil, nil, false, testWRTAllowedKinds)
			assert.Equal(t, tc.expectCount, len(applies), "unexpected number of worker resource applies")
		})
	}
}

func TestGetWorkerResourceApplies_RenderError(t *testing.T) {
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
		},
	})
	wrts := []temporaliov1alpha1.WorkerResourceTemplate{
		createTestWRTWithInvalidTemplate("bad-template", "my-worker"),
		createTestWRT("my-hpa", "my-worker"),
	}

	applies := getWorkerResourceApplies(logr.Discard(), wrts, k8sState, "test-temporal-ns", nil, nil, nil, false, testWRTAllowedKinds)
	require.Len(t, applies, 2)

	var errEntry, okEntry *WorkerResourceApply
	for i := range applies {
		if applies[i].RenderError != nil {
			errEntry = &applies[i]
		} else {
			okEntry = &applies[i]
		}
	}
	require.NotNil(t, errEntry, "expected an entry with RenderError set")
	assert.Equal(t, "build-a", errEntry.BuildID)
	assert.Equal(t, "bad-template", errEntry.WRTName)
	assert.Nil(t, errEntry.Resource)

	require.NotNil(t, okEntry, "expected a valid apply entry")
	assert.Equal(t, "build-a", okEntry.BuildID)
	assert.Equal(t, "my-hpa", okEntry.WRTName)
	assert.NotNil(t, okEntry.Resource)
	assert.Nil(t, okEntry.RenderError)
}

func TestGetWorkerResourceApplies_ApplyContents(t *testing.T) {
	wrt := createTestWRT("my-hpa", "my-worker")
	deployment := createDeploymentWithUID("my-worker-build-abc", "uid-abc")
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-abc": deployment,
		},
	})

	applies := getWorkerResourceApplies(logr.Discard(), []temporaliov1alpha1.WorkerResourceTemplate{wrt}, k8sState, "test-temporal-ns", nil, nil, nil, false, testWRTAllowedKinds)
	require.Len(t, applies, 1)

	apply := applies[0]

	// Resource kind and apiVersion must come from the template
	assert.Equal(t, "HorizontalPodAutoscaler", apply.Resource.GetKind())
	assert.Equal(t, "autoscaling/v2", apply.Resource.GetAPIVersion())

	// Resource must be owned by the WRT (not the Deployment)
	ownerRefs := apply.Resource.GetOwnerReferences()
	require.Len(t, ownerRefs, 1)
	assert.Equal(t, wrt.Name, ownerRefs[0].Name)
	assert.Equal(t, "WorkerResourceTemplate", ownerRefs[0].Kind)
	assert.Equal(t, wrt.UID, ownerRefs[0].UID)

	// Resource name must be deterministic
	assert.Equal(t, k8s.ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-abc"), apply.Resource.GetName())
}

// testWRTAllowedKinds mirrors the Helm chart's default ALLOWED_KINDS list.
var testWRTAllowedKinds = []string{"HorizontalPodAutoscaler", "PodDisruptionBudget"}

// createTestDPAWRT builds a WorkerResourceTemplate embedding a Datadog DatadogPodAutoscaler,
// which names its target in spec.targetRef instead of scaleTargetRef.
func createTestDPAWRT(name, workerDeploymentRefName string) temporaliov1alpha1.WorkerResourceTemplate {
	dpaSpec := map[string]interface{}{
		"apiVersion": "datadoghq.com/v1alpha2",
		"kind":       "DatadogPodAutoscaler",
		"spec": map[string]interface{}{
			"targetRef":   map[string]interface{}{}, // opt in to auto-injection
			"owner":       "Local",
			"constraints": map[string]interface{}{"minReplicas": float64(1), "maxReplicas": float64(5)},
		},
	}
	raw, _ := json.Marshal(dpaSpec)
	return temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: workerDeploymentRefName},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
}

// createTestWRT builds a minimal valid WorkerResourceTemplate for use in tests.
// The embedded object is a stub HPA with scaleTargetRef opted in for auto-injection.
func createTestWRT(name, workerDeploymentRefName string) temporaliov1alpha1.WorkerResourceTemplate {
	hpaSpec := map[string]interface{}{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"spec": map[string]interface{}{
			"scaleTargetRef": map[string]interface{}{}, // opt in to auto-injection
			"minReplicas":    float64(1),
			"maxReplicas":    float64(5),
		},
	}
	raw, _ := json.Marshal(hpaSpec)
	return temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: workerDeploymentRefName},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
}

// createTestScaledObjectWRT returns a WRT whose template is a KEDA ScaledObject.
func createTestScaledObjectWRT(name, workerDeploymentRefName string, minReplicaCount *int32) temporaliov1alpha1.WorkerResourceTemplate {
	spec := map[string]interface{}{
		"scaleTargetRef":  map[string]interface{}{}, // opt in to auto-injection
		"maxReplicaCount": float64(10),
	}
	if minReplicaCount != nil {
		spec["minReplicaCount"] = float64(*minReplicaCount)
	}
	raw, _ := json.Marshal(map[string]interface{}{
		"apiVersion": "keda.sh/v1alpha1",
		"kind":       "ScaledObject",
		"spec":       spec,
	})
	wrt := createTestWRT(name, workerDeploymentRefName)
	wrt.Spec.Template = runtime.RawExtension{Raw: raw}
	return wrt
}

// drainingOldAtZeroState and drainingOldAtZeroStatus describe a Draining version "old" whose
// Deployment is at 0 replicas, next to the Current version "new".
func drainingOldAtZeroState() *k8s.DeploymentState {
	return testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"old": createDeploymentWithDefaultConnectionSpecHash(0),
		},
	})
}

func drainingOldAtZeroStatus() *temporaliov1alpha1.WorkerDeploymentStatus {
	return &temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
				BuildID:    "new",
				Status:     temporaliov1alpha1.VersionStatusCurrent,
				Deployment: &corev1.ObjectReference{Name: "test-new"},
			},
		},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{
				BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
					BuildID:    "old",
					Status:     temporaliov1alpha1.VersionStatusDraining,
					Deployment: &corev1.ObjectReference{Name: "test-old"},
				},
			},
		},
	}
}

// createDeploymentWithUID builds a Deployment with the given name and UID, with the default
// connection spec hash annotation pre-set so it does not trigger an update during plan generation.
func createDeploymentWithUID(name, uid string) *appsv1.Deployment {
	return &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
			UID:       types.UID(uid),
		},
		Spec: appsv1.DeploymentSpec{
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						k8s.ConnectionSpecHashAnnotation: k8s.ComputeConnectionSpecHash(createDefaultConnectionSpec()),
					},
				},
			},
			Strategy: temporaliov1alpha1.DefaultDeploymentStrategy(),
		},
	}
}

func TestGetWorkerResourceApplies_MatchLabelsInjection(t *testing.T) {
	// PDB with matchLabels opted in for auto-injection via empty-object sentinel.
	pdbSpec := map[string]interface{}{
		"apiVersion": "policy/v1",
		"kind":       "PodDisruptionBudget",
		"spec": map[string]interface{}{
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{}, // {} = opt in to auto-injection
			},
			"minAvailable": float64(1),
		},
	}
	raw, _ := json.Marshal(pdbSpec)
	wrt := temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "my-pdb", Namespace: "default"},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}

	deployment := createDeploymentWithUID("my-worker-build-abc", "uid-abc")
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{"build-abc": deployment},
	})

	applies := getWorkerResourceApplies(logr.Discard(), []temporaliov1alpha1.WorkerResourceTemplate{wrt}, k8sState, "test-temporal-ns", nil, nil, nil, false, testWRTAllowedKinds)
	require.Len(t, applies, 1)

	spec, ok := applies[0].Resource.Object["spec"].(map[string]interface{})
	require.True(t, ok)
	selector, ok := spec["selector"].(map[string]interface{})
	require.True(t, ok)
	matchLabels, ok := selector["matchLabels"].(map[string]interface{})
	require.True(t, ok, "matchLabels should have been auto-injected")

	// The injected labels must equal ComputeSelectorLabels(temporalWorkerDeploymentRef, buildID).
	expected := k8s.ComputeSelectorLabels("my-worker", "build-abc")
	for k, v := range expected {
		assert.Equal(t, v, matchLabels[k], "injected matchLabels[%q]", k)
	}
	assert.Len(t, matchLabels, len(expected), "no extra keys should be injected")
}

func TestGetWorkerResourceApplies_StripsTemporalMetricLabelPrefix(t *testing.T) {
	hpaSpec := map[string]interface{}{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"spec": map[string]interface{}{
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metric": map[string]interface{}{
							"name":     "approximate_backlog_count",
							"selector": map[string]interface{}{"matchLabels": map[string]interface{}{}},
						},
					},
				},
			},
		},
	}
	raw, err := json.Marshal(hpaSpec)
	require.NoError(t, err)
	wrt := temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "my-hpa", Namespace: "default"},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-abc": createDeploymentWithUID("my-worker-build-abc", "uid-abc"),
		},
	})

	applies := getWorkerResourceApplies(
		logr.Discard(),
		[]temporaliov1alpha1.WorkerResourceTemplate{wrt},
		k8sState,
		"test-temporal-ns",
		nil,
		nil,
		nil,
		true,
		testWRTAllowedKinds,
	)

	require.Len(t, applies, 1)
	metrics := applies[0].Resource.Object["spec"].(map[string]interface{})["metrics"].([]interface{})
	matchLabels := metrics[0].(map[string]interface{})["external"].(map[string]interface{})["metric"].(map[string]interface{})["selector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
	assert.Equal(t, "default_my_worker", matchLabels["worker_deployment_name"])
	assert.Equal(t, "build_abc", matchLabels["worker_build_id"])
	assert.Equal(t, "test_temporal_ns", matchLabels["namespace"])
	assert.NotContains(t, matchLabels, "temporal_worker_deployment_name")
	assert.NotContains(t, matchLabels, "temporal_worker_build_id")
	assert.NotContains(t, matchLabels, "temporal_namespace")
}

func TestGetWorkerResourceApplies_WPAMetricSelectorInjection(t *testing.T) {
	// Watermark Pod Autoscaler (datadoghq.com/v1alpha1) shaped WRT: the label selector
	// lives at spec.metrics[*].external.metricSelector instead of the HPA's
	// external.metric.selector.
	wpaSpec := map[string]interface{}{
		"apiVersion": "datadoghq.com/v1alpha1",
		"kind":       "WatermarkPodAutoscaler",
		"spec": map[string]interface{}{
			"metrics": []interface{}{
				map[string]interface{}{
					"type": "External",
					"external": map[string]interface{}{
						"metricName":     "approximate_backlog_count",
						"metricSelector": map[string]interface{}{"matchLabels": map[string]interface{}{}}, // {} = opt in to auto-injection
					},
				},
			},
		},
	}
	raw, err := json.Marshal(wpaSpec)
	require.NoError(t, err)
	wrt := temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "my-wpa", Namespace: "default"},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-abc": createDeploymentWithUID("my-worker-build-abc", "uid-abc"),
		},
	})

	tests := []struct {
		name        string
		stripPrefix bool
		matchLabels map[string]string
	}{
		{
			name:        "temporal_ prefix kept",
			stripPrefix: false,
			matchLabels: map[string]string{
				"temporal_worker_deployment_name": "default_my-worker",
				"temporal_worker_build_id":        "build-abc",
				"temporal_namespace":              "test-temporal-ns",
			},
		},
		{
			name:        "temporal_ prefix stripped",
			stripPrefix: true,
			matchLabels: map[string]string{
				"worker_deployment_name": "default_my_worker",
				"worker_build_id":        "build_abc",
				"namespace":              "test_temporal_ns",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			applies := getWorkerResourceApplies(
				logr.Discard(),
				[]temporaliov1alpha1.WorkerResourceTemplate{wrt},
				k8sState,
				"test-temporal-ns",
				nil,
				nil,
				nil,
				tc.stripPrefix,
				[]string{"WatermarkPodAutoscaler"},
			)
			require.Len(t, applies, 1)
			metrics := applies[0].Resource.Object["spec"].(map[string]interface{})["metrics"].([]interface{})
			matchLabels := metrics[0].(map[string]interface{})["external"].(map[string]interface{})["metricSelector"].(map[string]interface{})["matchLabels"].(map[string]interface{})
			for k, v := range tc.matchLabels {
				assert.Equal(t, v, matchLabels[k], "injected matchLabels[%q]", k)
			}
			assert.Len(t, matchLabels, len(tc.matchLabels), "no extra keys should be injected")
		})
	}
}

// createTestWRTWithInvalidTemplate builds a WRT whose spec.template contains invalid json
// template, causing RenderWorkerResourceTemplate to return an error.
func createTestWRTWithInvalidTemplate(name, workerDeploymentRefName string) temporaliov1alpha1.WorkerResourceTemplate {
	raw, _ := json.Marshal([]byte("invalid json"))
	return temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: workerDeploymentRefName},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
}

func TestGetDeleteWorkerResources(t *testing.T) {
	hpaRaw, _ := json.Marshal(map[string]interface{}{
		"apiVersion": "autoscaling/v2",
		"kind":       "HorizontalPodAutoscaler",
		"spec":       map[string]interface{}{"minReplicas": 1},
	})
	wrt := temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{Name: "my-hpa", Namespace: "default"},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
			Template:            runtime.RawExtension{Raw: hpaRaw},
		},
	}

	makeDeployment := func(name, buildID string) *appsv1.Deployment {
		d := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{k8s.BuildIDLabel: buildID},
			},
		}
		return d
	}

	t.Run("no delete deployments and no status entries produces no refs", func(t *testing.T) {
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{wrt}, nil, k8s.NewDeploymentState(), nil, nil)
		assert.Nil(t, refs)
	})

	t.Run("no wrts produces no refs", func(t *testing.T) {
		dep := makeDeployment("worker-abc", "abc")
		refs := getDeleteWorkerResources(nil, []*appsv1.Deployment{dep}, k8s.NewDeploymentState(dep), nil, nil)
		assert.Nil(t, refs)
	})

	t.Run("resource name computed deterministically without status entry", func(t *testing.T) {
		// The resource name must be computable even when wrt.Status.Versions is empty —
		// i.e. the WRT was never applied for this buildID before the Deployment was deleted.
		dep := makeDeployment("worker-build-abc", "build-abc")
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{wrt}, []*appsv1.Deployment{dep}, k8s.NewDeploymentState(dep), nil, nil)
		require.Len(t, refs, 1)
		expectedName := k8s.ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-abc")
		assert.Equal(t, expectedName, refs[0].Name)
		assert.Equal(t, "default", refs[0].Namespace)
		assert.Equal(t, "autoscaling/v2", refs[0].APIVersion)
		assert.Equal(t, "HorizontalPodAutoscaler", refs[0].Kind)
		// The ref must identify its WRT and build ID so the controller can prune the
		// WRT status entry once the delete succeeds.
		assert.Equal(t, "my-hpa", refs[0].WRTName)
		assert.Equal(t, "build-abc", refs[0].BuildID)
	})

	t.Run("multiple WRTs × single deployment produces one ref per WRT", func(t *testing.T) {
		pdbRaw, _ := json.Marshal(map[string]interface{}{
			"apiVersion": "policy/v1",
			"kind":       "PodDisruptionBudget",
			"spec":       map[string]interface{}{"minAvailable": 1},
		})
		wrt2 := temporaliov1alpha1.WorkerResourceTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "my-pdb", Namespace: "default"},
			Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
				WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
				Template:            runtime.RawExtension{Raw: pdbRaw},
			},
		}
		dep := makeDeployment("worker-build-abc", "build-abc")
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{wrt, wrt2}, []*appsv1.Deployment{dep}, k8s.NewDeploymentState(dep), nil, nil)
		require.Len(t, refs, 2)
		kinds := map[string]bool{refs[0].Kind: true, refs[1].Kind: true}
		assert.True(t, kinds["HorizontalPodAutoscaler"], "expected HPA ref")
		assert.True(t, kinds["PodDisruptionBudget"], "expected PDB ref")
	})

	t.Run("single WRT × multiple deployments produces one ref per deployment", func(t *testing.T) {
		dep1 := makeDeployment("worker-abc", "build-abc")
		dep2 := makeDeployment("worker-def", "build-def")
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{wrt}, []*appsv1.Deployment{dep1, dep2}, k8s.NewDeploymentState(dep1, dep2), nil, nil)
		require.Len(t, refs, 2)
		names := map[string]bool{refs[0].Name: true, refs[1].Name: true}
		assert.True(t, names[k8s.ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-abc")])
		assert.True(t, names[k8s.ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-def")])
	})

	t.Run("deployment with missing build-id label is skipped", func(t *testing.T) {
		dep := &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: "worker-no-label"},
		}
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{wrt}, []*appsv1.Deployment{dep}, k8s.NewDeploymentState(dep), nil, nil)
		assert.Nil(t, refs)
	})

	t.Run("wrt with unparseable template is skipped", func(t *testing.T) {
		badWRT := temporaliov1alpha1.WorkerResourceTemplate{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-wrt", Namespace: "default"},
			Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
				WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: "my-worker"},
				Template:            runtime.RawExtension{Raw: []byte(`not json`)},
			},
		}
		dep := makeDeployment("worker-abc", "build-abc")
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{badWRT, wrt}, []*appsv1.Deployment{dep}, k8s.NewDeploymentState(dep), nil, nil)
		require.Len(t, refs, 1) // only the valid WRT
		assert.Equal(t, "HorizontalPodAutoscaler", refs[0].Kind)
	})

	t.Run("orphaned status entry with no live deployment produces a retry ref", func(t *testing.T) {
		// A status entry whose build ID has no Deployment means the version was sunset
		// (or the Deployment was removed) but the rendered resource's deletion has not
		// been confirmed — e.g. the delete failed after the Deployment was already gone.
		// The delete must be re-derived from the entry so it is retried until it succeeds.
		orphanWRT := *wrt.DeepCopy()
		orphanWRT.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
			{BuildID: "build-gone", LastAppliedHash: "somehash", ResourceName: "stale-resource"},
		}
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{orphanWRT}, nil, k8s.NewDeploymentState(), nil, nil)
		require.Len(t, refs, 1)
		assert.Equal(t, k8s.ComputeWorkerResourceTemplateName("my-worker", "my-hpa", "build-gone"), refs[0].Name)
		assert.Equal(t, "autoscaling/v2", refs[0].APIVersion)
		assert.Equal(t, "HorizontalPodAutoscaler", refs[0].Kind)
		assert.Equal(t, "my-hpa", refs[0].WRTName)
		assert.Equal(t, "build-gone", refs[0].BuildID)
	})

	t.Run("status entry with live deployment produces no ref", func(t *testing.T) {
		liveWRT := *wrt.DeepCopy()
		liveWRT.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
			{BuildID: "build-abc", LastAppliedHash: "somehash"},
		}
		dep := makeDeployment("worker-build-abc", "build-abc")
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{liveWRT}, nil, k8s.NewDeploymentState(dep), nil, nil)
		assert.Nil(t, refs)
	})

	t.Run("status entry for deployment being deleted produces exactly one ref", func(t *testing.T) {
		// A build being sunset this cycle can appear both via deleteDeployments and via
		// its status entry; it must not produce duplicate delete refs.
		entryWRT := *wrt.DeepCopy()
		entryWRT.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
			{BuildID: "build-abc", LastAppliedHash: "somehash"},
		}
		dep := makeDeployment("worker-build-abc", "build-abc")
		refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{entryWRT}, []*appsv1.Deployment{dep}, k8s.NewDeploymentState(dep), nil, nil)
		require.Len(t, refs, 1)
		assert.Equal(t, "build-abc", refs[0].BuildID)
	})
}

func TestGetWRTOwnerRefPatches(t *testing.T) {
	const twdName = "my-worker"
	const twdUID = types.UID("twd-uid-123")

	newWRT := func(name string, ownerRefs ...metav1.OwnerReference) temporaliov1alpha1.WorkerResourceTemplate {
		return temporaliov1alpha1.WorkerResourceTemplate{
			ObjectMeta: metav1.ObjectMeta{
				Name:            name,
				Namespace:       "default",
				OwnerReferences: ownerRefs,
			},
		}
	}

	t.Run("all WRTs need owner ref", func(t *testing.T) {
		wrts := []temporaliov1alpha1.WorkerResourceTemplate{
			newWRT("wrt-a"),
			newWRT("wrt-b"),
		}
		patches := getWRTOwnerRefPatches(wrts, twdName, twdUID)
		require.Len(t, patches, 2)

		// Base should be unchanged
		assert.Empty(t, patches[0].Base.OwnerReferences)
		assert.Empty(t, patches[1].Base.OwnerReferences)

		// Patched should have the owner ref appended
		require.Len(t, patches[0].Patched.OwnerReferences, 1)
		assert.Equal(t, twdUID, patches[0].Patched.OwnerReferences[0].UID)
		assert.Equal(t, true, *patches[0].Patched.OwnerReferences[0].Controller)
	})

	t.Run("WRT already owned by this TWD is skipped", func(t *testing.T) {
		wrts := []temporaliov1alpha1.WorkerResourceTemplate{
			newWRT("already-owned", metav1.OwnerReference{
				APIVersion: "temporal.io/v1alpha1", Kind: "WorkerDeployment",
				Name: twdName, UID: twdUID, Controller: func() *bool { b := true; return &b }(),
			}),
			newWRT("needs-ref"),
		}
		patches := getWRTOwnerRefPatches(wrts, twdName, twdUID)
		require.Len(t, patches, 1)
		assert.Equal(t, "needs-ref", patches[0].Patched.Name)
	})

	t.Run("WRT with different controller owner still gets patched", func(t *testing.T) {
		otherUID := types.UID("other-uid")
		otherController := true
		otherRef := metav1.OwnerReference{UID: otherUID, Controller: &otherController}
		wrts := []temporaliov1alpha1.WorkerResourceTemplate{
			newWRT("other-owner", otherRef),
		}
		patches := getWRTOwnerRefPatches(wrts, twdName, twdUID)
		// The other controller has a different UID so we still add our ref
		require.Len(t, patches, 1)
		require.Len(t, patches[0].Patched.OwnerReferences, 2)
	})

	t.Run("empty WRT list returns nil", func(t *testing.T) {
		patches := getWRTOwnerRefPatches(nil, twdName, twdUID)
		assert.Nil(t, patches)
	})

	t.Run("non-controller owner ref with same UID does not skip", func(t *testing.T) {
		notController := false
		nonControllerRef := metav1.OwnerReference{
			UID:        twdUID,
			Controller: &notController,
		}
		wrts := []temporaliov1alpha1.WorkerResourceTemplate{
			newWRT("non-controller-ref", nonControllerRef),
		}
		patches := getWRTOwnerRefPatches(wrts, twdName, twdUID)
		// controller=false with matching UID should still get the controller ref added
		require.Len(t, patches, 1)
	})
}

func TestIsRollbackScenario(t *testing.T) {
	recentLastCurrentTime := time.Now().Add(-5 * time.Minute)
	oldLastCurrentTime := time.Now().Add(-2 * time.Hour)
	futureLastCurrentTime := time.Now().Add(5 * time.Second)
	longAgoLastCurrentTime := time.Now().Add(-30 * 24 * time.Hour)
	threeHoursAgo := time.Now().Add(-3 * time.Hour)

	defaultConfig := &Config{
		RolloutStrategy:         temporaliov1alpha1.RolloutStrategy{Strategy: temporaliov1alpha1.UpdateAllAtOnce},
		RollbackDetectionWindow: defaults.RollbackDetectionWindow,
	}

	testCases := []struct {
		name           string
		status         *temporaliov1alpha1.WorkerDeploymentStatus
		temporalState  *temporal.TemporalWorkerState
		config         *Config
		expectedResult bool
	}{
		{
			name: "rollback detected via LastCurrentTime within the default detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &recentLastCurrentTime,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: true,
		},
		{
			name: "rollout when LastCurrentTime is nil",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v2",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v2": {
						BuildID:         "build-v2",
						LastCurrentTime: nil,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: false,
		},
		{
			name: "rollout when target version not in temporal state",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v3",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &recentLastCurrentTime,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: false,
		},
		{
			name: "rollout when temporalState is nil",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState:  nil,
			config:         defaultConfig,
			expectedResult: false,
		},
		{
			name: "rollout when version age exceeds the default detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &oldLastCurrentTime,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: false,
		},
		{
			name: "rollback detected when a long-current version was deactivated within the detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:              "build-v1",
						LastCurrentTime:      &longAgoLastCurrentTime,
						LastDeactivationTime: &recentLastCurrentTime,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: true,
		},
		{
			name: "rollout when the version was deactivated outside the detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:              "build-v1",
						LastCurrentTime:      &threeHoursAgo,
						LastDeactivationTime: &oldLastCurrentTime,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: false,
		},
		{
			name: "rollout when a never-current version was deactivated within the detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:              "build-v1",
						LastDeactivationTime: &recentLastCurrentTime,
					},
				},
			},
			config:         defaultConfig,
			expectedResult: false,
		},
		{
			name: "rollback skipped when rollout strategy is Manual",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &recentLastCurrentTime,
					},
				},
			},
			config: &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateManual,
				},
			},
			expectedResult: false,
		},
		{
			name: "rollback detected when version age is within a custom detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &oldLastCurrentTime,
					},
				},
			},
			config: &Config{
				RolloutStrategy:         temporaliov1alpha1.RolloutStrategy{Strategy: temporaliov1alpha1.UpdateAllAtOnce},
				RollbackDetectionWindow: 7 * 24 * time.Hour,
			},
			expectedResult: true,
		},
		{
			name: "rollout when version age exceeds a custom detection window",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &recentLastCurrentTime,
					},
				},
			},
			config: &Config{
				RolloutStrategy:         temporaliov1alpha1.RolloutStrategy{Strategy: temporaliov1alpha1.UpdateAllAtOnce},
				RollbackDetectionWindow: time.Minute,
			},
			expectedResult: false,
		},
		{
			name: "rollout when the detection window is zero, even if the server clock is ahead",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "build-v1",
					},
				},
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &futureLastCurrentTime,
					},
				},
			},
			config: &Config{
				RolloutStrategy:         temporaliov1alpha1.RolloutStrategy{Strategy: temporaliov1alpha1.UpdateAllAtOnce},
				RollbackDetectionWindow: 0,
			},
			expectedResult: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			logger := logr.Discard()
			result := isRollbackScenario(logger, tc.status, tc.temporalState, tc.config)
			assert.Equal(t, tc.expectedResult, result)
		})
	}
}

func TestGetVersionConfigDiff_RollbackScenario(t *testing.T) {
	logger := logr.Discard()
	now := time.Now()

	testCases := []struct {
		name             string
		status           *temporaliov1alpha1.WorkerDeploymentStatus
		temporalState    *temporal.TemporalWorkerState
		config           *Config
		expectSetCurrent bool
		description      string
	}{
		{
			name: "rollback with default AllAtOnce strategy",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "build-v2",
						Status:       temporaliov1alpha1.VersionStatusCurrent,
						HealthySince: &metav1.Time{Time: now},
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "build-v1",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: now},
					},
				},
				VersionConflictToken: []byte("token123"),
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &now,
						Status:          temporaliov1alpha1.VersionStatusInactive,
					},
					"build-v2": {
						BuildID:         "build-v2",
						LastCurrentTime: nil,
						Status:          temporaliov1alpha1.VersionStatusCurrent,
					},
				},
			},
			config: &Config{
				RollbackDetectionWindow: defaults.RollbackDetectionWindow,
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateProgressive,
					Steps: []temporaliov1alpha1.RolloutStep{
						{RampPercentage: 25, PauseDuration: metav1.Duration{Duration: 5 * time.Minute}},
						{RampPercentage: 50, PauseDuration: metav1.Duration{Duration: 5 * time.Minute}},
					},
				},
			},
			expectSetCurrent: true,
			description:      "Rollback should immediately set version as current regardless of configured rollout strategy",
		},
		{
			name: "normal rollout when LastCurrentTime is nil",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "build-v1",
						Status:       temporaliov1alpha1.VersionStatusCurrent,
						HealthySince: &metav1.Time{Time: now},
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "build-v2",
						Status:       temporaliov1alpha1.VersionStatusInactive,
						HealthySince: &metav1.Time{Time: now},
					},
				},
				VersionConflictToken: []byte("token456"),
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &now,
						Status:          temporaliov1alpha1.VersionStatusCurrent,
					},
					"build-v2": {
						BuildID:         "build-v2",
						LastCurrentTime: nil,
						Status:          temporaliov1alpha1.VersionStatusInactive,
					},
				},
			},
			config: &Config{
				RollbackDetectionWindow: defaults.RollbackDetectionWindow,
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateProgressive,
					Steps: []temporaliov1alpha1.RolloutStep{
						{RampPercentage: 50, PauseDuration: metav1.Duration{Duration: time.Minute}},
					},
				},
			},
			expectSetCurrent: false,
			description:      "New version (nil LastCurrentTime) should use RolloutStrategy, not rollback AllAtOnce",
		},
		{
			name: "rollback when target version is drained",
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "build-v2",
						Status:       temporaliov1alpha1.VersionStatusCurrent,
						HealthySince: &metav1.Time{Time: now},
					},
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID:      "build-v1",
						Status:       temporaliov1alpha1.VersionStatusDrained,
						HealthySince: &metav1.Time{Time: now},
					},
				},
				VersionConflictToken: []byte("token789"),
			},
			temporalState: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-v1": {
						BuildID:         "build-v1",
						LastCurrentTime: &now,
						Status:          temporaliov1alpha1.VersionStatusDrained,
					},
					"build-v2": {
						BuildID:         "build-v2",
						LastCurrentTime: nil,
						Status:          temporaliov1alpha1.VersionStatusCurrent,
					},
				},
			},
			config: &Config{
				RollbackDetectionWindow: defaults.RollbackDetectionWindow,
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Strategy: temporaliov1alpha1.UpdateAllAtOnce,
				},
			},
			expectSetCurrent: true,
			description:      "Rollback to a previously-drained version should be detected via LastCurrentTime and immediately set as current",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result := getVersionConfigDiff(logger, tc.status, tc.temporalState, tc.config)

			if result == nil {
				t.Fatal("expected non-nil VersionConfig")
			}

			assert.Equal(t, tc.expectSetCurrent, result.SetCurrent, tc.description)
			assert.Equal(t, tc.status.VersionConflictToken, result.ConflictToken)
		})
	}
}

// TestGetTestWorkflows_CarriesEncodingAndMessageType verifies the payload encoding and
// protobuf message type reach every generated workflow config. These fields are pure
// pass-through, so the failure mode is not bad logic but a dropped assignment — which
// would silently downgrade the gate input to plain JSON rather than erroring.
func TestGetTestWorkflows_CarriesEncodingAndMessageType(t *testing.T) {
	testCases := []struct {
		name            string
		encoding        temporaliov1alpha1.PayloadMetadataEncodingType
		messageType     string
		wantEncoding    string
		wantMessageType string
	}{
		{
			name:            "encoding and message type",
			encoding:        temporaliov1alpha1.PayloadMetadataEncodingTypeProtoJSON,
			messageType:     "my.package.DeployRequest",
			wantEncoding:    "json/protobuf",
			wantMessageType: "my.package.DeployRequest",
		},
		{
			name:         "encoding without message type",
			encoding:     temporaliov1alpha1.PayloadMetadataEncodingTypeBinary,
			wantEncoding: "binary/plain",
		},
		{
			// A gate authored before these fields existed must still produce workflow
			// configs that fall through to the controller's plain JSON path.
			name: "neither set",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			status := &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "123",
						Status:  temporaliov1alpha1.VersionStatusInactive,
						TaskQueues: []temporaliov1alpha1.TaskQueue{
							{Name: "queue1"},
							{Name: "queue2"},
						},
					},
				},
			}
			config := &Config{
				RolloutStrategy: temporaliov1alpha1.RolloutStrategy{
					Gate: &temporaliov1alpha1.GateWorkflowConfig{
						WorkflowType: "TestWorkflow",
						Encoding:     tc.encoding,
						MessageType:  tc.messageType,
					},
				},
			}

			workflows := getTestWorkflows(status, config, "test/namespace", []byte(`{"key":"value"}`), false)

			// Assigned inside the per-task-queue loop, so every workflow must carry it.
			require.Len(t, workflows, 2, "expected one workflow per task queue")
			for _, wf := range workflows {
				assert.Equal(t, tc.wantEncoding, wf.GateEncoding, "task queue %q", wf.TaskQueue)
				assert.Equal(t, tc.wantMessageType, wf.GateMessageType, "task queue %q", wf.TaskQueue)
			}
		})
	}
}

// TestGetWorkerResourceApplies_SunsetBuildIDs covers the sunset skip. Once the controller
// starts holding a drained version's replicas at zero, that version's autoscaler must stop
// being rendered, or the next reconcile re-applies the resource the delete path just removed.
// Resources that do not drive replicas are unaffected and keep being applied until their
// k8s Deployment is deleted.
func TestGetWorkerResourceApplies_SunsetBuildIDs(t *testing.T) {
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
			"build-b": createDeploymentWithUID("worker-build-b", "uid-b"),
		},
	})
	hpa := createTestWRT("my-hpa", "my-worker")
	pdb := createTestPDBWRT("my-pdb", "my-worker")
	dpa := createTestDPAWRT("my-dpa", "my-worker")
	// DatadogPodAutoscaler is not in the chart's default list, so allow it for this test.
	allowedKinds := append([]string{"DatadogPodAutoscaler"}, testWRTAllowedKinds...)

	applyKeys := func(applies []WorkerResourceApply) []string {
		keys := make([]string, 0, len(applies))
		for _, a := range applies {
			keys = append(keys, a.WRTName+"/"+a.BuildID)
		}
		return keys
	}

	testCases := []struct {
		name           string
		wrts           []temporaliov1alpha1.WorkerResourceTemplate
		sunsetBuildIDs map[string]struct{}
		expectKeys     []string
	}{
		{
			name:           "autoscaler WRT is withheld for the sunsetting build ID only",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{hpa},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectKeys:     []string{"my-hpa/build-a"},
		},
		{
			name:           "DatadogPodAutoscaler WRT is withheld for the sunsetting build ID only",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{dpa},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectKeys:     []string{"my-dpa/build-a"},
		},
		{
			name:           "non-autoscaler WRT is still applied for the sunsetting build ID",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{pdb},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectKeys:     []string{"my-pdb/build-a", "my-pdb/build-b"},
		},
		{
			name:           "only the autoscaler is withheld when both WRT kinds target the same build ID",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{hpa, pdb},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectKeys:     []string{"my-hpa/build-a", "my-pdb/build-a", "my-pdb/build-b"},
		},
		{
			name:           "no build IDs sunsetting leaves every apply in place",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{hpa},
			sunsetBuildIDs: map[string]struct{}{},
			expectKeys:     []string{"my-hpa/build-a", "my-hpa/build-b"},
		},
		{
			name:           "every build ID sunsetting withholds the autoscaler entirely",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{hpa},
			sunsetBuildIDs: map[string]struct{}{"build-a": {}, "build-b": {}},
			expectKeys:     nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			applies := getWorkerResourceApplies(logr.Discard(), tc.wrts, k8sState, "test-temporal-ns", nil, tc.sunsetBuildIDs, nil, false, allowedKinds)
			assert.ElementsMatch(t, tc.expectKeys, applyKeys(applies))
		})
	}
}

// createTestPDBWRT builds a WRT whose template is a PodDisruptionBudget and has no scaleTargetRef
func createTestPDBWRT(name, workerDeploymentRefName string) temporaliov1alpha1.WorkerResourceTemplate {
	pdbSpec := map[string]interface{}{
		"apiVersion": "policy/v1",
		"kind":       "PodDisruptionBudget",
		"spec": map[string]interface{}{
			"minAvailable": float64(1),
			"selector": map[string]interface{}{
				"matchLabels": map[string]interface{}{}, // opt in to auto-injection
			},
		},
	}
	raw, _ := json.Marshal(pdbSpec)
	return temporaliov1alpha1.WorkerResourceTemplate{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: "default",
		},
		Spec: temporaliov1alpha1.WorkerResourceTemplateSpec{
			WorkerDeploymentRef: &temporaliov1alpha1.WorkerDeploymentReference{Name: workerDeploymentRefName},
			Template:            runtime.RawExtension{Raw: raw},
		},
	}
}

// TestGetDeleteWorkerResources_SunsetBuildIDs covers the deletion path of drained autoscalers.
// Normally a build ID with a live k8s Deployment is skipped, but autoscalers are the exception.
// Once the controller holds a drained version at zero, its autoscaler has to go, even though
// k8s the Deployment lives on for another deleteDelay
func TestGetDeleteWorkerResources_SunsetBuildIDs(t *testing.T) {
	makeDeployment := func(name, buildID string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{k8s.BuildIDLabel: buildID},
			},
		}
	}
	withStatus := func(wrt temporaliov1alpha1.WorkerResourceTemplate, buildIDs ...string) temporaliov1alpha1.WorkerResourceTemplate {
		out := *wrt.DeepCopy()
		for _, bid := range buildIDs {
			out.Status.Versions = append(out.Status.Versions, temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
				BuildID:         bid,
				LastAppliedHash: "somehash",
			})
		}
		return out
	}
	hpaRef := func(buildID string) WorkerResourceRef {
		return WorkerResourceRef{
			Namespace:   "default",
			Name:        k8s.ComputeWorkerResourceTemplateName("my-worker", "my-hpa", buildID),
			APIVersion:  "autoscaling/v2",
			Kind:        "HorizontalPodAutoscaler",
			WRTName:     "my-hpa",
			BuildID:     buildID,
			WorkerGroup: temporaliov1alpha1.DefaultWorkerGroupName,
		}
	}

	dpaRef := func(buildID string) WorkerResourceRef {
		return WorkerResourceRef{
			Namespace:   "default",
			Name:        k8s.ComputeWorkerResourceTemplateName("my-worker", "my-dpa", buildID),
			APIVersion:  "datadoghq.com/v1alpha2",
			Kind:        "DatadogPodAutoscaler",
			WRTName:     "my-dpa",
			BuildID:     buildID,
			WorkerGroup: temporaliov1alpha1.DefaultWorkerGroupName,
		}
	}

	hpa := createTestWRT("my-hpa", "my-worker")
	pdb := createTestPDBWRT("my-pdb", "my-worker")
	dpa := createTestDPAWRT("my-dpa", "my-worker")
	depA := makeDeployment("worker-build-a", "build-a")
	depB := makeDeployment("worker-build-b", "build-b")

	testCases := []struct {
		name              string
		wrts              []temporaliov1alpha1.WorkerResourceTemplate
		deleteDeployments []*appsv1.Deployment
		sunsetBuildIDs    map[string]struct{}
		expectRefs        []WorkerResourceRef
	}{
		{
			name:           "autoscaler for a live sunsetting build ID is deleted",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withStatus(hpa, "build-a", "build-b")},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectRefs:     []WorkerResourceRef{hpaRef("build-b")},
		},
		{
			name:           "DatadogPodAutoscaler for a live sunsetting build ID is deleted",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withStatus(dpa, "build-a", "build-b")},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectRefs:     []WorkerResourceRef{dpaRef("build-b")},
		},
		{
			name:           "non-autoscaler for a live sunsetting build ID is kept",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withStatus(pdb, "build-a", "build-b")},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectRefs:     nil,
		},
		{
			name:           "only the autoscaler is deleted when both WRT kinds cover the sunsetting build ID",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withStatus(hpa, "build-b"), withStatus(pdb, "build-b")},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectRefs:     []WorkerResourceRef{hpaRef("build-b")},
		},
		{
			// The copy exists without an entry when the status write after its apply failed.
			name:           "autoscaler with no status entry is still deleted",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{hpa},
			sunsetBuildIDs: map[string]struct{}{"build-b": {}},
			expectRefs:     []WorkerResourceRef{hpaRef("build-b")},
		},
		{
			name:           "sunsetting build ID without a Deployment is not deleted again",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{hpa},
			sunsetBuildIDs: map[string]struct{}{"build-gone": {}},
			expectRefs:     nil,
		},
		{
			name:           "no build IDs sunsetting leaves every live autoscaler in place",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withStatus(hpa, "build-a", "build-b")},
			sunsetBuildIDs: map[string]struct{}{},
			expectRefs:     nil,
		},
		{
			name:              "build ID both sunsetting and being deleted produces exactly one ref",
			wrts:              []temporaliov1alpha1.WorkerResourceTemplate{withStatus(hpa, "build-b")},
			deleteDeployments: []*appsv1.Deployment{depB},
			sunsetBuildIDs:    map[string]struct{}{"build-b": {}},
			expectRefs:        []WorkerResourceRef{hpaRef("build-b")},
		},
		{
			name:           "every build ID sunsetting deletes every autoscaler",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withStatus(hpa, "build-a", "build-b")},
			sunsetBuildIDs: map[string]struct{}{"build-a": {}, "build-b": {}},
			expectRefs:     []WorkerResourceRef{hpaRef("build-a"), hpaRef("build-b")},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			refs := getDeleteWorkerResources(tc.wrts, tc.deleteDeployments, k8s.NewDeploymentState(depA, depB), tc.sunsetBuildIDs, nil)
			assert.ElementsMatch(t, tc.expectRefs, refs)
		})
	}
}

// TestGetSunsetScaleDownBuildIDs covers which versions the controller forces to zero: drained
// versions after the scale-down delay, and inactive versions that are not the rollout target.
func TestGetSunsetScaleDownBuildIDs(t *testing.T) {
	const (
		drained  = temporaliov1alpha1.VersionStatusDrained
		draining = temporaliov1alpha1.VersionStatusDraining
		inactive = temporaliov1alpha1.VersionStatusInactive
		ramping  = temporaliov1alpha1.VersionStatusRamping
		current  = temporaliov1alpha1.VersionStatusCurrent
	)

	ago := func(d time.Duration) *metav1.Time {
		return &metav1.Time{Time: time.Now().Add(-d)}
	}
	ver := func(buildID string, status temporaliov1alpha1.VersionStatus, drainedSince *metav1.Time) *temporaliov1alpha1.DeprecatedWorkerDeploymentVersion {
		return &temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
				BuildID:    buildID,
				Status:     status,
				Deployment: &corev1.ObjectReference{Name: "test-" + buildID},
			},
			DrainedSince: drainedSince,
		}
	}

	noDeployment := ver("build-nodep", drained, ago(2*time.Hour))
	noDeployment.Deployment = nil

	testCases := []struct {
		name           string
		versions       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion
		targetBuildID  string
		scaledownDelay time.Duration
		expect         []string
	}{
		{
			name:           "drained past the delay is included",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-a", drained, ago(2*time.Hour))},
			scaledownDelay: time.Hour,
			expect:         []string{"build-a"},
		},
		{
			name:           "drained within the delay is excluded",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-a", drained, ago(30*time.Minute))},
			scaledownDelay: time.Hour,
			expect:         nil,
		},
		{
			// A missing timestamp must not read as "drained forever ago".
			name:           "drained with no DrainedSince is excluded",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-a", drained, nil)},
			scaledownDelay: time.Hour,
			expect:         nil,
		},
		{
			// What the integration tests configure, so a version sunsets immediately.
			name:           "a zero delay includes a drained version right away",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-a", drained, ago(time.Second))},
			scaledownDelay: 0,
			expect:         []string{"build-a"},
		},
		{
			name: "draining, ramping and current statuses are excluded however old the timestamp",
			versions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
				ver("build-draining", draining, ago(24*time.Hour)),
				ver("build-ramping", ramping, ago(24*time.Hour)),
				ver("build-current", current, ago(24*time.Hour)),
			},
			scaledownDelay: time.Hour,
			expect:         nil,
		},
		{
			// A newer build replaced it before promotion, and getScaleDeployments scales it to zero.
			name:           "inactive version that is not the target is included",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-inactive", inactive, nil)},
			targetBuildID:  "build-new",
			scaledownDelay: time.Hour,
			expect:         []string{"build-inactive"},
		},
		{
			name:           "inactive target is excluded",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-inactive", inactive, nil)},
			targetBuildID:  "build-inactive",
			scaledownDelay: time.Hour,
			expect:         nil,
		},
		{
			// A version that drained, was sunset, and is now Draining again must have its
			// autoscalers restored, so it must not stay in the sunset set.
			name:           "draining again after a drain is excluded even with a stale DrainedSince",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{ver("build-a", draining, ago(24*time.Hour))},
			scaledownDelay: time.Hour,
			expect:         nil,
		},
		{
			name: "only the qualifying versions of a mixed set",
			versions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
				ver("build-old", drained, ago(2*time.Hour)),
				ver("build-recent", drained, ago(30*time.Minute)),
				ver("build-inactive", inactive, ago(24*time.Hour)),
				ver("build-no-ts", drained, nil),
				ver("build-older", drained, ago(48*time.Hour)),
			},
			targetBuildID:  "build-new",
			scaledownDelay: time.Hour,
			expect:         []string{"build-old", "build-older", "build-inactive"},
		},
		{
			name:           "drained version with no Deployment is still included",
			versions:       []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{noDeployment},
			scaledownDelay: time.Hour,
			expect:         []string{"build-nodep"},
		},
		{
			name:           "no deprecated versions produces an empty set",
			versions:       nil,
			scaledownDelay: time.Hour,
			expect:         nil,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			status := &temporaliov1alpha1.WorkerDeploymentStatus{DeprecatedVersions: tc.versions}
			status.TargetVersion.BuildID = tc.targetBuildID
			spec := &temporaliov1alpha1.WorkerDeploymentSpec{
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: tc.scaledownDelay},
				},
			}

			got := getSunsetScaleDownBuildIDs(status, spec)

			buildIDs := make([]string, 0, len(got))
			for id := range got {
				buildIDs = append(buildIDs, id)
			}
			assert.ElementsMatch(t, tc.expect, buildIDs)
		})
	}
}

// withVersionStatuses returns a copy of wrt that selects only the given version statuses.
func withVersionStatuses(wrt temporaliov1alpha1.WorkerResourceTemplate, statuses ...temporaliov1alpha1.VersionStatus) temporaliov1alpha1.WorkerResourceTemplate {
	out := *wrt.DeepCopy()
	out.Spec.VersionStatuses = statuses
	return out
}

// TestGetWorkerResourceApplies_VersionStatuses covers spec.versionStatuses: a WRT renders a
// copy only for versions whose status it selects, and an unset selector keeps rendering a
// copy for every version.
func TestGetWorkerResourceApplies_VersionStatuses(t *testing.T) {
	const (
		current  = temporaliov1alpha1.VersionStatusCurrent
		ramping  = temporaliov1alpha1.VersionStatusRamping
		draining = temporaliov1alpha1.VersionStatusDraining
		drained  = temporaliov1alpha1.VersionStatusDrained
	)
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-cur":     createDeploymentWithUID("worker-build-cur", "uid-cur"),
			"build-ramp":    createDeploymentWithUID("worker-build-ramp", "uid-ramp"),
			"build-drain":   createDeploymentWithUID("worker-build-drain", "uid-drain"),
			"build-drained": createDeploymentWithUID("worker-build-drained", "uid-drained"),
		},
	})
	versionStatuses := map[string]temporaliov1alpha1.VersionStatus{
		"build-cur":     current,
		"build-ramp":    ramping,
		"build-drain":   draining,
		"build-drained": drained,
	}
	hpa := createTestWRT("my-hpa", "my-worker")
	pdb := createTestPDBWRT("my-pdb", "my-worker")

	applyKeys := func(applies []WorkerResourceApply) []string {
		keys := make([]string, 0, len(applies))
		for _, a := range applies {
			keys = append(keys, a.WRTName+"/"+a.BuildID)
		}
		return keys
	}

	testCases := []struct {
		name           string
		wrts           []temporaliov1alpha1.WorkerResourceTemplate
		sunsetBuildIDs map[string]struct{}
		expectKeys     []string
	}{
		{
			name:       "unset selector renders every version",
			wrts:       []temporaliov1alpha1.WorkerResourceTemplate{pdb},
			expectKeys: []string{"my-pdb/build-cur", "my-pdb/build-ramp", "my-pdb/build-drain", "my-pdb/build-drained"},
		},
		{
			name:       "Current and Ramping selector skips past versions",
			wrts:       []temporaliov1alpha1.WorkerResourceTemplate{withVersionStatuses(pdb, current, ramping)},
			expectKeys: []string{"my-pdb/build-cur", "my-pdb/build-ramp"},
		},
		{
			name:       "Draining selector renders only the draining version",
			wrts:       []temporaliov1alpha1.WorkerResourceTemplate{withVersionStatuses(hpa, draining)},
			expectKeys: []string{"my-hpa/build-drain"},
		},
		{
			name:       "selector that matches no version renders nothing",
			wrts:       []temporaliov1alpha1.WorkerResourceTemplate{withVersionStatuses(hpa, temporaliov1alpha1.VersionStatusInactive)},
			expectKeys: nil,
		},
		{
			name: "two WRTs split the versions between them",
			wrts: []temporaliov1alpha1.WorkerResourceTemplate{
				withVersionStatuses(createTestWRT("current-hpa", "my-worker"), current, ramping),
				withVersionStatuses(createTestWRT("past-hpa", "my-worker"), draining, drained),
			},
			expectKeys: []string{"current-hpa/build-cur", "current-hpa/build-ramp", "past-hpa/build-drain", "past-hpa/build-drained"},
		},
		{
			name:           "selected autoscaler is still withheld for a build ID held at zero for sunset",
			wrts:           []temporaliov1alpha1.WorkerResourceTemplate{withVersionStatuses(hpa, draining, drained)},
			sunsetBuildIDs: map[string]struct{}{"build-drained": {}},
			expectKeys:     []string{"my-hpa/build-drain"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			applies := getWorkerResourceApplies(logr.Discard(), tc.wrts, k8sState, "test-temporal-ns", nil, tc.sunsetBuildIDs, versionStatuses, false, testWRTAllowedKinds)
			assert.ElementsMatch(t, tc.expectKeys, applyKeys(applies))
		})
	}
}

// TestGetDeleteWorkerResources_VersionStatuses covers the deletion path of spec.versionStatuses.
// When a live version changes to a status the WRT does not select, the copy rendered while the
// status was selected must be deleted. Unlike the sunset case this applies to every kind, not
// only autoscalers.
func TestGetDeleteWorkerResources_VersionStatuses(t *testing.T) {
	const (
		current  = temporaliov1alpha1.VersionStatusCurrent
		ramping  = temporaliov1alpha1.VersionStatusRamping
		draining = temporaliov1alpha1.VersionStatusDraining
	)
	makeDeployment := func(name, buildID string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{
				Name:   name,
				Labels: map[string]string{k8s.BuildIDLabel: buildID},
			},
		}
	}
	depCur := makeDeployment("worker-build-cur", "build-cur")
	depDrain := makeDeployment("worker-build-drain", "build-drain")
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-cur":     depCur,
			"build-drain":   depDrain,
			"build-unknown": makeDeployment("worker-build-unknown", "build-unknown"),
		},
	})
	versionStatuses := map[string]temporaliov1alpha1.VersionStatus{
		"build-cur":   current,
		"build-drain": draining,
	}
	withStatus := func(wrt temporaliov1alpha1.WorkerResourceTemplate, buildIDs ...string) temporaliov1alpha1.WorkerResourceTemplate {
		out := *wrt.DeepCopy()
		for _, bid := range buildIDs {
			out.Status.Versions = append(out.Status.Versions, temporaliov1alpha1.WorkerResourceTemplateVersionStatus{
				BuildID:         bid,
				LastAppliedHash: "somehash",
			})
		}
		return out
	}
	pdbRef := func(buildID string) WorkerResourceRef {
		return WorkerResourceRef{
			Namespace:   "default",
			Name:        k8s.ComputeWorkerResourceTemplateName("my-worker", "my-pdb", buildID),
			APIVersion:  "policy/v1",
			Kind:        "PodDisruptionBudget",
			WRTName:     "my-pdb",
			BuildID:     buildID,
			WorkerGroup: temporaliov1alpha1.DefaultWorkerGroupName,
		}
	}
	pdb := createTestPDBWRT("my-pdb", "my-worker")

	testCases := []struct {
		name              string
		wrt               temporaliov1alpha1.WorkerResourceTemplate
		deleteDeployments []*appsv1.Deployment
		expectRefs        []WorkerResourceRef
	}{
		{
			name:       "copy of a version that left the selected statuses is deleted",
			wrt:        withStatus(withVersionStatuses(pdb, current, ramping), "build-cur", "build-drain"),
			expectRefs: []WorkerResourceRef{pdbRef("build-drain")},
		},
		{
			name:       "unset selector keeps every live copy",
			wrt:        withStatus(pdb, "build-cur", "build-drain"),
			expectRefs: nil,
		},
		{
			// The CRD rejects an empty list, but Go code can still build one.
			name:       "empty selector keeps every live copy, like an unset one",
			wrt:        withStatus(withVersionStatuses(pdb, []temporaliov1alpha1.VersionStatus{}...), "build-cur", "build-drain"),
			expectRefs: nil,
		},
		{
			// The copy exists without an entry when the status write after its apply failed.
			name:       "unselected version with no status entry is still deleted",
			wrt:        withStatus(withVersionStatuses(pdb, current, ramping), "build-cur"),
			expectRefs: []WorkerResourceRef{pdbRef("build-drain")},
		},
		{
			name:       "unknown version status keeps the copy",
			wrt:        withStatus(withVersionStatuses(pdb, current, ramping), "build-cur", "build-unknown"),
			expectRefs: []WorkerResourceRef{pdbRef("build-drain")},
		},
		{
			name:              "unselected version that is also being deleted produces exactly one ref",
			wrt:               withStatus(withVersionStatuses(pdb, current, ramping), "build-drain"),
			deleteDeployments: []*appsv1.Deployment{depDrain},
			expectRefs:        []WorkerResourceRef{pdbRef("build-drain")},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			refs := getDeleteWorkerResources([]temporaliov1alpha1.WorkerResourceTemplate{tc.wrt}, tc.deleteDeployments, k8sState, nil, versionStatuses)
			assert.ElementsMatch(t, tc.expectRefs, refs)
		})
	}
}

func TestGetVersionStatusByBuildID(t *testing.T) {
	base := func(buildID string, status temporaliov1alpha1.VersionStatus) temporaliov1alpha1.BaseWorkerDeploymentVersion {
		return temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: buildID, Status: status}
	}

	testCases := []struct {
		name   string
		status *temporaliov1alpha1.WorkerDeploymentStatus
		state  *temporal.TemporalWorkerState
		expect map[string]temporaliov1alpha1.VersionStatus
	}{
		{
			name:  "current, target, and deprecated versions",
			state: &temporal.TemporalWorkerState{CurrentBuildID: "build-cur", RampingBuildID: "build-ramp"},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-cur", temporaliov1alpha1.VersionStatusCurrent),
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-ramp", temporaliov1alpha1.VersionStatusRamping),
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{BaseWorkerDeploymentVersion: base("build-drain", temporaliov1alpha1.VersionStatusDraining)},
					{BaseWorkerDeploymentVersion: base("build-drained", temporaliov1alpha1.VersionStatusDrained)},
				},
			},
			expect: map[string]temporaliov1alpha1.VersionStatus{
				"build-cur":     temporaliov1alpha1.VersionStatusCurrent,
				"build-ramp":    temporaliov1alpha1.VersionStatusRamping,
				"build-drain":   temporaliov1alpha1.VersionStatusDraining,
				"build-drained": temporaliov1alpha1.VersionStatusDrained,
			},
		},
		{
			name:  "target that is also current",
			state: &temporal.TemporalWorkerState{CurrentBuildID: "build-cur"},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-cur", temporaliov1alpha1.VersionStatusCurrent),
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-cur", temporaliov1alpha1.VersionStatusCurrent),
				},
			},
			expect: map[string]temporaliov1alpha1.VersionStatus{
				"build-cur": temporaliov1alpha1.VersionStatusCurrent,
			},
		},
		{
			name:  "bootstrap with no current version",
			state: &temporal.TemporalWorkerState{},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-new", temporaliov1alpha1.VersionStatusNotRegistered),
				},
			},
			expect: map[string]temporaliov1alpha1.VersionStatus{
				"build-new": temporaliov1alpha1.VersionStatusNotRegistered,
			},
		},
		{
			name:   "empty status",
			state:  &temporal.TemporalWorkerState{},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{},
			expect: map[string]temporaliov1alpha1.VersionStatus{},
		},
		{
			// Right after a promotion the summaries can still show the old Current version.
			name:  "routing config decides Current when the summaries lag",
			state: &temporal.TemporalWorkerState{CurrentBuildID: "build-new"},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-new", temporaliov1alpha1.VersionStatusRamping),
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-new", temporaliov1alpha1.VersionStatusRamping),
				},
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
					{BaseWorkerDeploymentVersion: base("build-old", temporaliov1alpha1.VersionStatusCurrent)},
					{BaseWorkerDeploymentVersion: base("build-drain", temporaliov1alpha1.VersionStatusDraining)},
				},
			},
			expect: map[string]temporaliov1alpha1.VersionStatus{
				"build-new":   temporaliov1alpha1.VersionStatusCurrent,
				"build-drain": temporaliov1alpha1.VersionStatusDraining,
			},
		},
		{
			name:  "summary that still says Ramping after the ramp ended is unknown",
			state: &temporal.TemporalWorkerState{CurrentBuildID: "build-cur"},
			status: &temporaliov1alpha1.WorkerDeploymentStatus{
				CurrentVersion: &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-cur", temporaliov1alpha1.VersionStatusCurrent),
				},
				TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: base("build-ramp", temporaliov1alpha1.VersionStatusRamping),
				},
			},
			expect: map[string]temporaliov1alpha1.VersionStatus{
				"build-cur": temporaliov1alpha1.VersionStatusCurrent,
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expect, getVersionStatusByBuildID(tc.status, tc.state))
		})
	}
}

// TestGeneratePlan_VersionStatusesWithoutTemporalState covers a reconcile where Temporal returns
// no worker deployment state, so every version reads as NotRegistered. A WRT with
// versionStatuses must keep its copies instead of deleting them, and a WRT without it keeps
// rendering a copy for every version.
func TestGeneratePlan_VersionStatusesWithoutTemporalState(t *testing.T) {
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
		},
		DeploymentsByTime: []*appsv1.Deployment{},
		DeploymentRefs:    map[string]*corev1.ObjectReference{},
	})
	// The status the controller generates for build-a when Temporal has no state for it.
	status := &temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
				BuildID:    "build-a",
				Status:     temporaliov1alpha1.VersionStatusNotRegistered,
				Deployment: &corev1.ObjectReference{Name: "worker-build-a"},
			},
		},
	}
	pdb := withVersionStatuses(createTestPDBWRT("my-pdb", "my-worker"), temporaliov1alpha1.VersionStatusCurrent)
	pdb.Status.Versions = []temporaliov1alpha1.WorkerResourceTemplateVersionStatus{{BuildID: "build-a", LastAppliedHash: "somehash"}}
	hpa := createTestWRT("my-hpa", "my-worker")

	testCases := []struct {
		name          string
		state         *temporal.TemporalWorkerState
		expectApplies []string
		expectDeletes []string
		expectUnknown bool
	}{
		{
			name:          "empty Temporal state keeps the copy of a WRT with versionStatuses",
			state:         &temporal.TemporalWorkerState{},
			expectApplies: []string{"my-hpa/build-a"},
			expectDeletes: nil,
			expectUnknown: true,
		},
		{
			name: "NotRegistered read from Temporal state deletes the copy",
			state: &temporal.TemporalWorkerState{
				Versions: map[string]*temporal.VersionInfo{
					"build-other": {BuildID: "build-other", Status: temporaliov1alpha1.VersionStatusDrained},
				},
			},
			expectApplies: []string{"my-hpa/build-a"},
			expectDeletes: []string{"my-pdb/build-a"},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			spec := &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: func() *int32 { r := int32(1); return &r }(),
			}
			config := &Config{RolloutStrategy: temporaliov1alpha1.RolloutStrategy{}, WRTAllowedKinds: testWRTAllowedKinds}
			plan, err := GeneratePlan(logr.Discard(), k8sState, status, spec, tc.state, createDefaultConnectionSpec(), config, "test/namespace",
				defaults.MaxVersionsIneligibleForDeletion, nil, false, []temporaliov1alpha1.WorkerResourceTemplate{pdb, hpa}, "test-twd", types.UID("test-twd-uid"))
			require.NoError(t, err)

			var applies, deletes []string
			for _, a := range plan.ApplyWorkerResources {
				applies = append(applies, a.WRTName+"/"+a.BuildID)
			}
			for _, d := range plan.DeleteWorkerResources {
				deletes = append(deletes, d.WRTName+"/"+d.BuildID)
			}
			assert.ElementsMatch(t, tc.expectApplies, applies)
			assert.ElementsMatch(t, tc.expectDeletes, deletes)
			assert.Equal(t, tc.expectUnknown, plan.UnknownVersionStatus)
		})
	}
}

// TestDrainedVersionRevivedWhenDrainingAgain walks a version through the sunset lifecycle:
// it drains, is scaled to zero after scaledownDelay, and then becomes Draining again before
// deleteDelay expires (e.g. workflows are moved onto it with a Versioning Override). The
// retained Deployment must be scaled back up, kept, and have its autoscalers restored.
func TestDrainedVersionRevivedWhenDrainingAgain(t *testing.T) {
	const (
		buildID        = "old"
		deploymentName = "test-old"
	)

	for _, tc := range []struct {
		name            string
		specReplicas    *int32
		initialReplicas int32
		revivedReplicas uint32
	}{
		{
			name:            "controller-managed replicas",
			specReplicas:    func() *int32 { r := int32(3); return &r }(),
			initialReplicas: 3,
			revivedReplicas: 3,
		},
		{
			name:            "scaler-managed replicas",
			specReplicas:    nil,
			initialReplicas: 2,
			revivedReplicas: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := &temporaliov1alpha1.WorkerDeploymentSpec{
				Replicas: tc.specReplicas,
				SunsetStrategy: temporaliov1alpha1.SunsetStrategy{
					ScaledownDelay: &metav1.Duration{Duration: time.Hour},
					DeleteDelay:    &metav1.Duration{Duration: 4 * time.Hour},
				},
			}

			k8sStateWith := func(replicas int32) *k8s.DeploymentState {
				return testhelpers.DefaultGroupState(&k8s.DeploymentState{
					Deployments: map[string]*appsv1.Deployment{
						buildID: createDeploymentWithDefaultConnectionSpecHash(replicas),
					},
				})
			}
			statusWith := func(versionStatus temporaliov1alpha1.VersionStatus, drainedSince *metav1.Time) *temporaliov1alpha1.WorkerDeploymentStatus {
				return &temporaliov1alpha1.WorkerDeploymentStatus{
					TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
						BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
							BuildID:    "new",
							Status:     temporaliov1alpha1.VersionStatusCurrent,
							Deployment: &corev1.ObjectReference{Name: "test-new"},
						},
					},
					DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
						{
							BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
								BuildID:    buildID,
								Status:     versionStatus,
								Deployment: &corev1.ObjectReference{Name: deploymentName},
							},
							DrainedSince:        drainedSince,
							EligibleForDeletion: true,
						},
					},
				}
			}
			scalesByName := func(k8sState *k8s.DeploymentState, status *temporaliov1alpha1.WorkerDeploymentStatus) map[string]uint32 {
				out := map[string]uint32{}
				for ref, replicas := range getScaleDeployments(logr.Discard(), k8sState, status, spec, nil) {
					out[ref.Name] = replicas
				}
				return out
			}
			assertNotDeleted := func(k8sState *k8s.DeploymentState, status *temporaliov1alpha1.WorkerDeploymentStatus) {
				assert.Empty(t, getDeleteDeployments(k8sState, status, spec, true), "deployment must not be deleted")
			}
			inSunsetSet := func(status *temporaliov1alpha1.WorkerDeploymentStatus) bool {
				_, ok := getSunsetScaleDownBuildIDs(status, spec)[buildID]
				return ok
			}

			// 1. Drained past scaledownDelay: the controller scales the Deployment to zero.
			drainedAt := &metav1.Time{Time: time.Now().Add(-2 * time.Hour)}
			k8sState := k8sStateWith(tc.initialReplicas)
			status := statusWith(temporaliov1alpha1.VersionStatusDrained, drainedAt)
			assert.Equal(t, map[string]uint32{deploymentName: 0}, scalesByName(k8sState, status))
			assertNotDeleted(k8sState, status)
			assert.True(t, inSunsetSet(status), "drained version past scaledownDelay should be held at zero")

			// 2. Retained at zero replicas, still within deleteDelay: nothing changes.
			k8sState = k8sStateWith(0)
			assert.Empty(t, scalesByName(k8sState, status))
			assertNotDeleted(k8sState, status)

			// 3. The version becomes Draining again. DrainedSince is only reported for Drained
			//    versions, so it is cleared. The Deployment is scaled back up and kept.
			status = statusWith(temporaliov1alpha1.VersionStatusDraining, nil)
			assert.Equal(t, map[string]uint32{deploymentName: tc.revivedReplicas}, scalesByName(k8sState, status))
			assertNotDeleted(k8sState, status)
			assert.False(t, inSunsetSet(status), "draining version must have its autoscalers restored")

			// Even a stale DrainedSince past every delay must not cause scale-down or deletion.
			staleStatus := statusWith(temporaliov1alpha1.VersionStatusDraining, &metav1.Time{Time: time.Now().Add(-24 * time.Hour)})
			assert.Equal(t, map[string]uint32{deploymentName: tc.revivedReplicas}, scalesByName(k8sState, staleStatus))
			assertNotDeleted(k8sState, staleStatus)
			assert.False(t, inSunsetSet(staleStatus))

			// 4. Once scaled up and drained again, the sunset delays restart from the new drain.
			k8sState = k8sStateWith(int32(tc.revivedReplicas))
			status = statusWith(temporaliov1alpha1.VersionStatusDrained, &metav1.Time{Time: time.Now()})
			assert.Empty(t, scalesByName(k8sState, status))
			assertNotDeleted(k8sState, status)
			assert.False(t, inSunsetSet(status))
		})
	}
}

func TestGetDeleteDeployments_Inactive(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mutate     func(*appsv1.Deployment, *temporaliov1alpha1.WorkerDeploymentStatus)
		wantDelete bool
	}{
		{name: "superseded and fully scaled down", wantDelete: true},
		{name: "scale down requested but pods remain", mutate: func(d *appsv1.Deployment, _ *temporaliov1alpha1.WorkerDeploymentStatus) { d.Status.Replicas = 1 }},
		{name: "terminating pods remain", mutate: func(d *appsv1.Deployment, _ *temporaliov1alpha1.WorkerDeploymentStatus) {
			n := int32(1)
			d.Status.TerminatingReplicas = &n
		}},
		{name: "scale down not observed", mutate: func(d *appsv1.Deployment, _ *temporaliov1alpha1.WorkerDeploymentStatus) { d.Generation = 1 }},
		{name: "replicas unspecified", mutate: func(d *appsv1.Deployment, _ *temporaliov1alpha1.WorkerDeploymentStatus) { d.Spec.Replicas = nil }},
		{name: "replicas positive", mutate: func(d *appsv1.Deployment, _ *temporaliov1alpha1.WorkerDeploymentStatus) { *d.Spec.Replicas = 1 }},
		{name: "target retained", mutate: func(_ *appsv1.Deployment, s *temporaliov1alpha1.WorkerDeploymentStatus) {
			s.TargetVersion.BuildID = "old"
		}},
		{name: "current retained", mutate: func(_ *appsv1.Deployment, s *temporaliov1alpha1.WorkerDeploymentStatus) {
			s.CurrentVersion = &temporaliov1alpha1.CurrentWorkerDeploymentVersion{BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "old"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := createDeploymentWithDefaultConnectionSpecHash(0)
			s := &temporaliov1alpha1.WorkerDeploymentStatus{
				DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{
						BuildID: "old", Status: temporaliov1alpha1.VersionStatusInactive,
						Deployment: &corev1.ObjectReference{Name: "old"},
					},
				}},
			}
			if tc.mutate != nil {
				tc.mutate(d, s)
			}
			state := testhelpers.DefaultGroupState(&k8s.DeploymentState{Deployments: map[string]*appsv1.Deployment{"old": d}})
			deleted := getDeleteDeployments(state, s, &temporaliov1alpha1.WorkerDeploymentSpec{}, true)
			assert.Equal(t, tc.wantDelete, len(deleted) == 1)
			assert.Empty(t, getDeleteDeployments(state, s, &temporaliov1alpha1.WorkerDeploymentSpec{}, false))
		})
	}
}

func TestGetUpdateDeployments_DeploymentLabelsReconcile(t *testing.T) {
	spec := &temporaliov1alpha1.WorkerDeploymentSpec{
		DeploymentLabels: map[string]string{"team": "payments"},
	}
	newDeployment := func(name string) *appsv1.Deployment {
		return &appsv1.Deployment{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: appsv1.DeploymentSpec{
				Strategy: spec.DeploymentSpec().Strategy,
				Template: corev1.PodTemplateSpec{ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{}}},
			},
		}
	}
	target := newDeployment("worker-v2")
	deprecated := newDeployment("worker-v1")

	status := &temporaliov1alpha1.WorkerDeploymentStatus{
		TargetVersion: temporaliov1alpha1.TargetWorkerDeploymentVersion{
			BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "v2"},
		},
		DeprecatedVersions: []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{
			{BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "v1"}},
		},
	}
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{"v1": deprecated, "v2": target},
	})

	// A connection change queues the target Deployment first; its labels must land in the same write.
	connection := temporaliov1alpha1.ConnectionSpec{HostPort: "temporal:7233"}
	updates := getUpdateDeployments(k8sState, status, spec, connection)
	require.Len(t, updates, 2)
	assert.Equal(t, map[string]string{"team": "payments"}, target.Labels)
	assert.Equal(t, map[string]string{"team": "payments"}, deprecated.Labels)

	assert.Empty(t, getUpdateDeployments(k8sState, status, spec, connection), "no update once labels are in sync")

	// A strategy change and a label change on the same Deployment go out in one update.
	maxSurge := intstr.FromInt32(0)
	changed := &temporaliov1alpha1.WorkerDeploymentSpec{
		DeploymentLabels: map[string]string{"team": "billing"},
		Deployment: &appsv1.DeploymentSpec{Strategy: appsv1.DeploymentStrategy{
			Type:          appsv1.RollingUpdateDeploymentStrategyType,
			RollingUpdate: &appsv1.RollingUpdateDeployment{MaxSurge: &maxSurge},
		}},
	}
	updates = getUpdateDeployments(k8sState, status, changed, connection)
	require.Len(t, updates, 2)
	for _, d := range updates {
		assert.Equal(t, "billing", d.Labels["team"], d.Name)
		require.NotNil(t, d.Spec.Strategy.RollingUpdate, d.Name)
		assert.Equal(t, maxSurge, *d.Spec.Strategy.RollingUpdate.MaxSurge, d.Name)
	}
}

func TestGetWorkerResourceApplies_WRTAllowedKindsRejection(t *testing.T) {
	wrt := createTestWRT("my-hpa", "my-worker")
	k8sState := testhelpers.DefaultGroupState(&k8s.DeploymentState{
		Deployments: map[string]*appsv1.Deployment{
			"build-a": createDeploymentWithUID("worker-build-a", "uid-a"),
		},
	})

	applies := getWorkerResourceApplies(logr.Discard(), []temporaliov1alpha1.WorkerResourceTemplate{wrt}, k8sState, "test-temporal-ns", nil, nil, nil, false, []string{"PodDisruptionBudget"})
	require.Len(t, applies, 1)
	require.Error(t, applies[0].RenderError)
	assert.Nil(t, applies[0].Resource)
	assert.Contains(t, applies[0].RenderError.Error(), "not in the allowed list")

	applies = getWorkerResourceApplies(logr.Discard(), []temporaliov1alpha1.WorkerResourceTemplate{wrt}, k8sState, "test-temporal-ns", nil, nil, nil, false, testWRTAllowedKinds)
	require.Len(t, applies, 1)
	assert.NoError(t, applies[0].RenderError)
	assert.NotNil(t, applies[0].Resource)
}

func TestEnvVarPrefixKeptOnUpdates(t *testing.T) {
	envByName := func(d *appsv1.Deployment) map[string]corev1.EnvVar {
		got := map[string]corev1.EnvVar{}
		for _, e := range d.Spec.Template.Spec.Containers[0].Env {
			got[e.Name] = e
		}
		return got
	}
	assertNoDefaultNames := func(t *testing.T, d *appsv1.Deployment) {
		t.Helper()
		for name := range envByName(d) {
			assert.True(t, strings.HasPrefix(name, "ACME_TEMPORAL_"), "unexpected env var %q", name)
		}
	}
	newPrefixed := func(spec *temporaliov1alpha1.WorkerDeploymentSpec, connection temporaliov1alpha1.ConnectionSpec) *appsv1.Deployment {
		return k8s.NewDeploymentWithOwnerRef(
			&metav1.TypeMeta{},
			&metav1.ObjectMeta{Name: "test-worker", Namespace: "default"},
			spec,
			"default/test-worker",
			"v1",
			connection,
			"ACME_",
		)
	}

	t.Run("pod template drift keeps the prefix and the deployment name", func(t *testing.T) {
		connection := temporaliov1alpha1.ConnectionSpec{HostPort: "temporal:7233"}
		dep := newPrefixed(createWorkerSpecWithBuildID("v1"), connection)
		k8sState := &k8s.DeploymentState{Deployments: map[string]*appsv1.Deployment{"v1": dep}}

		changed := createWorkerSpecWithBuildID("v1")
		changed.Template.Spec.Containers[0].Image = "test-image:v2"
		result := k8sState.Deployments["v1"]
		require.True(t, checkAndUpdateGroupPodTemplateSpec(result, changed, connection), "a pod template change should trigger an update")

		env := envByName(result)
		assert.Equal(t, "default/test-worker", env["ACME_TEMPORAL_DEPLOYMENT_NAME"].Value)
		assert.Equal(t, "v1", env["ACME_TEMPORAL_WORKER_BUILD_ID"].Value)
		assert.Equal(t, "temporal:7233", env["ACME_TEMPORAL_ADDRESS"].Value)
		assert.Equal(t, "test-namespace", env["ACME_TEMPORAL_NAMESPACE"].Value)
		assertNoDefaultNames(t, result)
		assert.Equal(t, "ACME_", k8s.EnvVarPrefix(result))
	})

	t.Run("connection change sets and removes the prefixed vars", func(t *testing.T) {
		mtls := temporaliov1alpha1.ConnectionSpec{
			HostPort:           "temporal:7233",
			MutualTLSSecretRef: &temporaliov1alpha1.SecretReference{Name: "mtls"},
		}
		dep := newPrefixed(createDefaultWorkerSpec(), mtls)
		require.Contains(t, envByName(dep), "ACME_TEMPORAL_TLS_CLIENT_KEY_PATH")
		k8sState := &k8s.DeploymentState{Deployments: map[string]*appsv1.Deployment{"v1": dep}}

		apiKey := temporaliov1alpha1.ConnectionSpec{
			HostPort: "regional:7233",
			APIKeySecretRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: "api-secret"},
				Key:                  "key",
			},
		}
		result := k8sState.Deployments["v1"]
		require.True(t, updateDeploymentConnectionIfStale(result, apiKey), "a connection change should trigger an update")

		env := envByName(result)
		assert.Equal(t, "regional:7233", env["ACME_TEMPORAL_ADDRESS"].Value)
		require.Contains(t, env, "ACME_TEMPORAL_API_KEY")
		assert.Equal(t, apiKey.APIKeySecretRef, env["ACME_TEMPORAL_API_KEY"].ValueFrom.SecretKeyRef)
		assert.NotContains(t, env, "ACME_TEMPORAL_TLS_CLIENT_KEY_PATH")
		assert.NotContains(t, env, "ACME_TEMPORAL_TLS_CLIENT_CERT_PATH")
		assert.NotContains(t, env, "ACME_TEMPORAL_TLS")
		assertNoDefaultNames(t, result)
	})
}
