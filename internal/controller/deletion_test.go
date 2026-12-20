// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"context"
	"errors"
	"testing"

	"github.com/go-logr/logr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/controller/clientpool"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// rejectConnections makes every client creation fail, as an embedder's CreateClient does
// for a Connection it never accepts.
func rejectConnections(r *WorkerDeploymentReconciler) {
	r.TemporalClientPool.CreateClientFn = func(context.Context, temporaliov1alpha1.ConnectionSpec, string, string, string) (clientpool.CachedClient, error) {
		return clientpool.CachedClient{}, errors.New("connection rejected")
	}
}

func TestHandleDeletion_UnreachableTemporal(t *testing.T) {
	const namespace = "default"
	conn := makeNoCredsConnection("my-conn", namespace, "localhost:7233")

	tests := map[string]struct {
		// prepare adjusts the WorkerDeployment and returns the extra objects to create.
		prepare     func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object
		wantSkipped bool
	}{
		"never reconciled and owns no Deployments": {
			prepare:     func(*temporaliov1alpha1.WorkerDeployment) []client.Object { return nil },
			wantSkipped: true,
		},
		"owns a versioned Deployment": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				return []client.Object{makeVersionedDeployment(wd, "v1", 1, conn.Spec)}
			},
		},
		"owns a Deployment without the build ID label": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				d := makeVersionedDeployment(wd, "v1", 1, conn.Spec)
				d.Labels = nil
				return []client.Object{d}
			},
		},
		// A retry after a partial cleanup: the delete path already removed the Deployments,
		// but the versions it observed in Temporal may still be there.
		"Deployments gone but an earlier deletion attempt found Temporal state": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				wd.Annotations = map[string]string{temporalCleanupStartedAnnotation: "true"}
				return nil
			},
		},
		"Deployments gone but the status recorded a successful reconcile": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				wd.Status.ObservedConnectionRef = wd.Spec.WorkerOptions.ConnectionRef.DeepCopy()
				return nil
			},
		},
		"Deployments gone but the status recorded a target version": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				wd.Status.TargetVersion.BuildID = "v1"
				return nil
			},
		},
		"Deployments gone but the status recorded the worker deployment": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				wd.Status.VersionConflictToken = []byte("token")
				return nil
			},
		},
		"Deployments gone but the status recorded a deprecated version": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				wd.Status.DeprecatedVersions = []*temporaliov1alpha1.DeprecatedWorkerDeploymentVersion{{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "v0"},
				}}
				return nil
			},
		},
		"Deployments gone but the status recorded a current version": {
			prepare: func(wd *temporaliov1alpha1.WorkerDeployment) []client.Object {
				wd.Status.CurrentVersion = &temporaliov1alpha1.CurrentWorkerDeploymentVersion{
					BaseWorkerDeploymentVersion: temporaliov1alpha1.BaseWorkerDeploymentVersion{BuildID: "v1"},
				}
				return nil
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			wd := makeWD("my-worker", namespace, conn.Name)
			objs := append([]client.Object{wd, conn}, tc.prepare(wd)...)
			r, recorder := newTestReconciler(objs)
			rejectConnections(r)

			err := r.handleDeletion(context.Background(), logr.Discard(), wd)
			if tc.wantSkipped {
				require.NoError(t, err)
				require.Len(t, recorder.Events, 1)
				assert.Contains(t, <-recorder.Events, "TemporalCleanupSkipped")
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), "connection rejected")
			assert.Empty(t, recorder.Events)
		})
	}
}

// A WorkerDeployment that references a Connection that was never created gets the finalizer on
// its first reconcile and can never reconcile further.
func TestHandleDeletion_MissingConnection(t *testing.T) {
	const namespace = "default"
	wd := makeWD("my-worker", namespace, "no-such-conn")
	r, _ := newTestReconciler([]client.Object{wd})

	require.NoError(t, r.handleDeletion(context.Background(), logr.Discard(), wd))
}

// Only a missing Connection counts as unresolvable; any other lookup error may be transient.
func TestHandleDeletion_ConnectionLookupError(t *testing.T) {
	const namespace = "default"
	conn := makeNoCredsConnection("my-conn", namespace, "localhost:7233")
	wd := makeWD("my-worker", namespace, conn.Name)
	r, _ := newTestReconcilerWithInterceptors([]client.Object{wd, conn}, interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*temporaliov1alpha1.Connection); ok {
				return errors.New("apiserver unavailable")
			}
			return c.Get(ctx, key, obj, opts...)
		},
	})

	err := r.handleDeletion(context.Background(), logr.Discard(), wd)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "apiserver unavailable")
}

// The WorkerDeployment is stuck Terminating unless the finalizer is released.
func TestReconcile_DeletionReleasesFinalizerWhenTemporalUnreachable(t *testing.T) {
	const namespace = "default"
	conn := makeNoCredsConnection("my-conn", namespace, "localhost:7233")

	tests := map[string]struct {
		connectionName string
		objs           []client.Object
	}{
		"Connection rejected": {connectionName: conn.Name, objs: []client.Object{conn}},
		"Connection missing":  {connectionName: "no-such-conn"},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			wd := makeWD("my-worker", namespace, tc.connectionName)
			now := metav1.Now()
			wd.DeletionTimestamp = &now
			wd.Finalizers = []string{finalizerName}
			r, _ := newTestReconciler(append([]client.Object{wd}, tc.objs...))
			rejectConnections(r)

			_, err := r.Reconcile(context.Background(), ctrl.Request{
				NamespacedName: types.NamespacedName{Name: wd.Name, Namespace: namespace},
			})
			require.NoError(t, err)

			// Removing the last finalizer lets the fake client delete the object.
			var got temporaliov1alpha1.WorkerDeployment
			err = r.Get(context.Background(), types.NamespacedName{Name: wd.Name, Namespace: namespace}, &got)
			assert.True(t, apierrors.IsNotFound(err), "expected the WorkerDeployment to be deleted, got %v", err)
		})
	}
}

// A deletion attempt that finds state in Temporal marks the WD before it removes the
// Deployments, so a later attempt that cannot reach Temporal keeps the finalizer.
func TestHandleDeletion_MarksCleanupStarted(t *testing.T) {
	const namespace = "default"
	conn := makeNoCredsConnection("my-conn", namespace, "localhost:7233")
	wd := makeWD("my-worker", namespace, conn.Name)
	versioned := makeVersionedDeployment(wd, "v1", 1, conn.Spec)
	r, _ := newTestReconciler([]client.Object{wd, conn, versioned})
	poolKey := noCredsPoolKey(conn.Spec.HostPort, wd.Spec.WorkerOptions.TemporalNamespace)
	r.TemporalClientPool.SetClientForTesting(poolKey, newStubTemporalClientWithHandle(&stubWDHandle{}))

	require.NoError(t, r.handleDeletion(context.Background(), logr.Discard(), wd))
	assert.False(t, deploymentExists(t, r, namespace, versioned.Name))

	var got temporaliov1alpha1.WorkerDeployment
	require.NoError(t, r.Get(context.Background(), types.NamespacedName{Name: wd.Name, Namespace: namespace}, &got))
	assert.Contains(t, got.Annotations, temporalCleanupStartedAnnotation)

	r.TemporalClientPool.EvictClient(poolKey)
	rejectConnections(r)
	err := r.handleDeletion(context.Background(), logr.Discard(), &got)
	require.Error(t, err, "the Temporal state found by the first attempt must still be cleaned up")
}
