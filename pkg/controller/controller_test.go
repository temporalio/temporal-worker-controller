// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"k8s.io/utils/ptr"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	internalcontroller "github.com/temporalio/temporal-worker-controller/internal/controller"
	pkgcontroller "github.com/temporalio/temporal-worker-controller/pkg/controller"
	twcconfig "github.com/temporalio/temporal-worker-controller/pkg/controller/config"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
)

const (
	crdDir = "../../helm/temporal-worker-controller-crds/templates"

	deprecatedTWDCRD = "temporal.io_temporalworkerdeployments.yaml"
	deprecatedTCCRD  = "temporal.io_temporalconnections.yaml"
	workerDeployCRD  = "temporal.io_workerdeployments.yaml"
)

// startEnvtestSkipping starts an envtest apiserver with all CRDs from the crds chart except
// the named ones. With no names, every CRD is installed.
func startEnvtestSkipping(t *testing.T, skip ...string) *rest.Config {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("Skipping: KUBEBUILDER_ASSETS not set")
	}
	skipSet := make(map[string]struct{}, len(skip))
	for _, s := range skip {
		skipSet[s] = struct{}{}
	}

	filtered := t.TempDir()
	entries, err := os.ReadDir(crdDir)
	require.NoError(t, err)
	for _, e := range entries {
		if _, ok := skipSet[e.Name()]; ok {
			continue
		}
		require.NoError(t, os.Link(filepath.Join(crdDir, e.Name()), filepath.Join(filtered, e.Name())))
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filtered},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := testEnv.Start()
	require.NoError(t, err)
	t.Cleanup(func() { _ = testEnv.Stop() })
	return cfg
}

func testScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	require.NoError(t, clientgoscheme.AddToScheme(s))
	require.NoError(t, temporaliov1alpha1.AddToScheme(s))
	return s
}

// syncBuffer is a mutex-guarded bytes.Buffer. controller-runtime writes logs from
// concurrent event-source goroutines while tests poll the buffer, so both Write and
// String must hold the lock.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newEnvtestManager(t *testing.T, cfg *rest.Config, logBuf *syncBuffer) ctrl.Manager {
	t.Helper()
	opts := ctrl.Options{
		Scheme:                 testScheme(t),
		Metrics:                metricsserver.Options{BindAddress: "0"},
		HealthProbeBindAddress: "0",
		// Each test builds its own manager with the same controller names; the global
		// name-validation registry would flag duplicates across tests.
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	}
	if logBuf != nil {
		opts.Logger = zap.New(zap.WriteTo(logBuf), zap.UseDevMode(true))
	}
	mgr, err := ctrl.NewManager(cfg, opts)
	require.NoError(t, err)
	return mgr
}

// logTail returns the last chunk of a log buffer for failure messages.
func logTail(s string) string {
	if len(s) > 200 {
		return s[len(s)-200:]
	}
	return s
}

func setupAllControllers(t *testing.T, mgr ctrl.Manager, c *pkgcontroller.Controller) {
	t.Helper()
	require.NoError(t, c.SetupWithManager(mgr))
	require.NoError(t, (&internalcontroller.DeprecatedTWDReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
	require.NoError(t, (&internalcontroller.DeprecatedTCReconciler{Client: mgr.GetClient()}).SetupWithManager(mgr))
}

// runManager starts mgr and runs it until the context deadline. A healthy manager reaches
// "Starting workers" long before the deadline; one stuck waiting for a cache informer that
// can never sync (a watch wired for a kind the cluster does not serve) only logs it during
// shutdown, after the "Stopping and waiting" lines.
func runManager(t *testing.T, mgr ctrl.Manager, logBuf *syncBuffer, window time.Duration) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), window)
	defer cancel()
	_ = mgr.Start(ctx)
	assert.True(t, startedBeforeShutdown(logBuf.String()),
		"manager must become functional within %s; log tail: %s", window, logTail(logBuf.String()))
}

// startedBeforeShutdown reports whether "Starting workers" appears before any shutdown
// activity, i.e. the controller actually ran.
func startedBeforeShutdown(logs string) bool {
	workers := strings.Index(logs, "Starting workers")
	stopping := strings.Index(logs, "Stopping and waiting")
	return workers != -1 && (stopping == -1 || workers < stopping)
}

// A fresh cluster without the deprecated CRDs: the controller auto-detects via the
// manager's RESTMapper during SetupWithManager, resolves DisableDeprecatedTWD, the
// deprecated reconcilers skip registration, the full stack starts cleanly, and the
// skips are logged.
func TestFreshClusterAutoDetectsAndSkipsDeprecatedWatches(t *testing.T) {
	cfg := startEnvtestSkipping(t, deprecatedTWDCRD, deprecatedTCCRD)
	var logBuf syncBuffer
	mgr := newEnvtestManager(t, cfg, &logBuf)

	c, err := pkgcontroller.New(mgr)
	require.NoError(t, err)

	setupAllControllers(t, mgr, c)
	// SetupWithManager auto-detects the deprecated kind against the manager's RESTMapper
	// and resolves the flag when the cluster does not serve it.
	assert.True(t, c.Config.DisableDeprecatedTWD, "deprecated TWD watch must resolve to disabled on a cluster that does not serve the kind")
	runManager(t, mgr, &logBuf, 10*time.Second)

	logs := logBuf.String()
	assert.Contains(t, logs, "skipping deprecated watch")
	assert.Contains(t, logs, "TemporalWorkerDeployment.temporal.io")
	assert.Contains(t, logs, "TemporalConnection.temporal.io")
	// One authoritative skip line per kind: the WorkerDeployment controller's setup probe
	// logs the TWD skip, the deprecated-twd reconciler probes silently, and only the
	// deprecated-tc reconciler probes (and logs) the TemporalConnection kind.
	assert.Equal(t, 1, strings.Count(logs, "TemporalWorkerDeployment.temporal.io"),
		"exactly one skip line for the deprecated TWD kind")
	assert.Equal(t, 1, strings.Count(logs, "TemporalConnection.temporal.io"),
		"exactly one skip line for the deprecated TemporalConnection kind")
	assert.NotContains(t, logs, "kind source: *v1alpha1.TemporalWorkerDeployment")
	assert.NotContains(t, logs, "kind source: *v1alpha1.TemporalConnection")
}

// Explicit force-on: WithDisableDeprecatedTWD(false) wires the deprecated watch even when
// the RESTMapper reports the kind absent. The informer then never syncs and the controller
// never starts — the loud consequence the legacy override opts into.
func TestWithDisableDeprecatedTWDFalseForcesWatchOnAbsentKind(t *testing.T) {
	cfg := startEnvtestSkipping(t, deprecatedTWDCRD, deprecatedTCCRD)
	var logBuf syncBuffer
	mgr := newEnvtestManager(t, cfg, &logBuf)

	c, err := pkgcontroller.New(mgr, pkgcontroller.WithDisableDeprecatedTWD(false))
	require.NoError(t, err)

	require.NoError(t, c.SetupWithManager(mgr))
	assert.False(t, c.Config.DisableDeprecatedTWD, "force-on must keep the deprecated watch wired")
	runCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() { _ = mgr.Start(runCtx) }()

	// The manager must actually run, and the forced deprecated watch must be wired
	// (proving the override beat the auto-detection): its "Starting EventSource" line
	// is logged before the informer blocks on the unservable kind, so it is
	// deterministic now that log writes are serialized.
	require.Eventually(t, func() bool {
		return strings.Contains(logBuf.String(), "kind source: *v1alpha1.TemporalWorkerDeployment")
	}, 30*time.Second, 200*time.Millisecond,
		"force-on must actually wire the deprecated event source")
	// The forced watch cannot sync against a cluster that does not serve the kind, so
	// while the manager runs the controller never starts its workers — the loud
	// consequence the legacy force-on override opts into.
	require.Never(t, func() bool {
		return strings.Contains(logBuf.String(), "Starting workers")
	}, 10*time.Second, 200*time.Millisecond,
		"forcing a watch for an absent kind must keep the controller from becoming functional")
	assert.NotContains(t, logBuf.String(), "skipping deprecated watch")
}

// Explicit force-off: WithDisableDeprecatedTWD(true) skips the deprecated watch on a
// fresh cluster without any probing.
func TestWithDisableDeprecatedTWDTrueSkipsWatch(t *testing.T) {
	cfg := startEnvtestSkipping(t, deprecatedTWDCRD, deprecatedTCCRD)
	var logBuf syncBuffer
	mgr := newEnvtestManager(t, cfg, &logBuf)

	c, err := pkgcontroller.New(mgr, pkgcontroller.WithDisableDeprecatedTWD(true))
	require.NoError(t, err)
	assert.True(t, c.Config.DisableDeprecatedTWD)

	require.NoError(t, c.SetupWithManager(mgr))
	runManager(t, mgr, &logBuf, 10*time.Second)
	assert.NotContains(t, logBuf.String(), "kind source: *v1alpha1.TemporalWorkerDeployment")
	assert.NotContains(t, logBuf.String(), "skipping deprecated watch")
}

// A cluster serving the deprecated kinds: auto-detection keeps the watches wired and the
// deprecated reconcilers act on their resources (migration-guard finalizer added).
func TestDeprecatedWatchesWiredWhenKindsServed(t *testing.T) {
	cfg := startEnvtestSkipping(t)
	var logBuf syncBuffer
	mgr := newEnvtestManager(t, cfg, &logBuf)

	c, err := pkgcontroller.New(mgr)
	require.NoError(t, err)
	assert.True(t, internalcontroller.DeprecatedKindServed(mgr, &temporaliov1alpha1.TemporalWorkerDeployment{}))
	assert.True(t, internalcontroller.DeprecatedKindServed(mgr, &temporaliov1alpha1.TemporalConnection{}))

	setupAllControllers(t, mgr, c)
	// Auto-detection ran in SetupWithManager: a served kind must resolve to keeping the
	// deprecated watch wired.
	assert.False(t, c.Config.DisableDeprecatedTWD, "served kind must keep the deprecated watch wired")

	runCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() { _ = mgr.Start(runCtx) }()
	require.Eventually(t, func() bool {
		return mgr.GetCache().WaitForCacheSync(context.Background())
	}, 10*time.Second, 100*time.Millisecond, "manager cache must sync")

	// The workerdeployment controller itself must keep its deprecated TemporalWorkerDeployment
	// watch wired on a served cluster. Match the controller name on the same line so the
	// deprecated-twd reconciler's identical source line does not satisfy this check.
	require.Eventually(t, func() bool {
		for _, line := range strings.Split(logBuf.String(), "\n") {
			if strings.Contains(line, "kind source: *v1alpha1.TemporalWorkerDeployment") &&
				strings.Contains(line, `"controller": "workerdeployment"`) {
				return true
			}
		}
		return false
	}, 30*time.Second, 200*time.Millisecond,
		"the workerdeployment controller must keep its deprecated TWD watch on a served cluster")

	// Creating deprecated resources must trigger their reconcilers (finalizer added),
	// proving the deprecated watches were wired and are delivering events.
	twd := &temporaliov1alpha1.TemporalWorkerDeployment{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-worker", Namespace: "default"},
		Spec: temporaliov1alpha1.TemporalWorkerDeploymentSpec{
			Template: corev1.PodTemplateSpec{
				Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: "worker", Image: "test:v1"}}},
			},
			RolloutStrategy: temporaliov1alpha1.RolloutStrategy{Strategy: "AllAtOnce"},
			WorkerOptions: temporaliov1alpha1.DeprecatedWorkerOptions{
				TemporalConnectionRef: temporaliov1alpha1.TemporalConnectionReference{Name: "legacy-conn"},
				TemporalNamespace:     "default",
			},
		},
	}
	require.NoError(t, mgr.GetClient().Create(context.Background(), twd))
	require.Eventually(t, func() bool {
		var got temporaliov1alpha1.TemporalWorkerDeployment
		if err := mgr.GetClient().Get(context.Background(), types.NamespacedName{Name: twd.Name, Namespace: twd.Namespace}, &got); err != nil {
			return false
		}
		return len(got.Finalizers) > 0
	}, 10*time.Second, 100*time.Millisecond, "deprecated TWD reconciler must add the migration-guard finalizer")

	tc := &temporaliov1alpha1.TemporalConnection{
		ObjectMeta: metav1.ObjectMeta{Name: "legacy-conn", Namespace: "default"},
		Spec:       temporaliov1alpha1.TemporalConnectionSpec{HostPort: "temporal:7233"},
	}
	require.NoError(t, mgr.GetClient().Create(context.Background(), tc))
	require.Eventually(t, func() bool {
		var got temporaliov1alpha1.TemporalConnection
		if err := mgr.GetClient().Get(context.Background(), types.NamespacedName{Name: tc.Name, Namespace: tc.Namespace}, &got); err != nil {
			return false
		}
		return len(got.Finalizers) > 0
	}, 10*time.Second, 100*time.Millisecond, "deprecated TC reconciler must add the migration-guard finalizer")
}

// Current kinds must keep failing loudly: a cluster missing the WorkerDeployment CRD is
// never auto-skipped (no skip log for it) and leaves the controller unable to start.
func TestCurrentKindAbsenceFailsLoudly(t *testing.T) {
	cfg := startEnvtestSkipping(t, workerDeployCRD)
	var logBuf syncBuffer
	mgr := newEnvtestManager(t, cfg, &logBuf)

	c, err := pkgcontroller.New(mgr)
	require.NoError(t, err)

	require.NoError(t, c.SetupWithManager(mgr))
	assert.False(t, c.Config.DisableDeprecatedTWD, "deprecated kinds are served here; only the current kind is missing")
	runCtx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	go func() { _ = mgr.Start(runCtx) }()

	// The manager must actually run and the current-kind For watch must be wired
	// (never auto-skipped): its "Starting EventSource" line is logged before the
	// informer blocks on the unservable kind, so it is deterministic now that log
	// writes are serialized.
	require.Eventually(t, func() bool {
		return strings.Contains(logBuf.String(), "kind source: *v1alpha1.WorkerDeployment")
	}, 30*time.Second, 200*time.Millisecond,
		"the current-kind watch must be wired, never auto-skipped")
	// While the manager runs, a controller whose WorkerDeployment informer can never
	// sync must never start its workers: the missing current-kind CRD keeps it from
	// becoming functional — loud, not auto-skipped.
	require.Never(t, func() bool {
		return strings.Contains(logBuf.String(), "Starting workers")
	}, 10*time.Second, 200*time.Millisecond,
		"a missing current-kind CRD must keep the controller from becoming functional")
	assert.NotContains(t, logBuf.String(), "skipping deprecated watch",
		"current kinds must never be auto-skipped or logged as skipped")
}

// newTestManager builds a manager against an unreachable API server.
// controller-runtime only contacts the server when Start is called, so a
// freshly-constructed manager is enough to exercise New.
func newTestManager(t *testing.T) ctrl.Manager {
	t.Helper()
	sch := runtime.NewScheme()
	require.NoError(t, corev1.AddToScheme(sch))
	require.NoError(t, clientgoscheme.AddToScheme(sch))
	mgr, err := ctrl.NewManager(&rest.Config{Host: "127.0.0.1:1"}, ctrl.Options{
		Scheme:  sch,
		Metrics: metricsserver.Options{BindAddress: "0"},
	})
	require.NoError(t, err)
	return mgr
}

func TestNewControllerIdentity(t *testing.T) {
	testCases := map[string]struct {
		envPrefix    string
		envSuffix    string
		opts         []pkgcontroller.Option
		wantIdentity string
		wantErr      string
	}{
		"option injects identity without env vars": {
			opts:         []pkgcontroller.Option{pkgcontroller.WithControllerIdentity("opt-prefix", "opt-suffix")},
			wantIdentity: "opt-prefix/opt-suffix",
		},
		"env vars fall back through ConfigFromEnv": {
			envPrefix:    "env-prefix",
			envSuffix:    "env-suffix",
			wantIdentity: "env-prefix/env-suffix",
		},
		"option overrides env vars": {
			envPrefix:    "env-prefix",
			envSuffix:    "env-suffix",
			opts:         []pkgcontroller.Option{pkgcontroller.WithControllerIdentity("opt-prefix", "opt-suffix")},
			wantIdentity: "opt-prefix/opt-suffix",
		},
		"unset identity errors at construction": {
			wantErr: "controller identity is not set",
		},
		"option with empty suffix errors at construction": {
			opts:    []pkgcontroller.Option{pkgcontroller.WithControllerIdentity("opt-prefix", "")},
			wantErr: "controller identity is not set",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			// Pin both env vars so every case is hermetic regardless of the
			// environment the test binary runs in.
			t.Setenv(twcconfig.IdentityEnvKey, tc.envPrefix)
			t.Setenv(twcconfig.IdentitySuffixEnvKey, tc.envSuffix)

			r, err := pkgcontroller.New(newTestManager(t), tc.opts...)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.wantIdentity, r.Config.GetControllerIdentity())
		})
	}
}
