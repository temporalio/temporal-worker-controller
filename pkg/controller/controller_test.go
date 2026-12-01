// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package controller

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	"github.com/temporalio/temporal-worker-controller/pkg/controller/config"
)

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
		opts         []Option
		wantIdentity string
		wantErr      string
	}{
		"option injects identity without env vars": {
			opts:         []Option{WithControllerIdentity("opt-prefix", "opt-suffix")},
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
			opts:         []Option{WithControllerIdentity("opt-prefix", "opt-suffix")},
			wantIdentity: "opt-prefix/opt-suffix",
		},
		"unset identity errors at construction": {
			wantErr: "controller identity is not set",
		},
		"option with empty suffix errors at construction": {
			opts:    []Option{WithControllerIdentity("opt-prefix", "")},
			wantErr: "controller identity is not set",
		},
	}

	for name, tc := range testCases {
		t.Run(name, func(t *testing.T) {
			// Pin both env vars so every case is hermetic regardless of the
			// environment the test binary runs in.
			t.Setenv(config.IdentityEnvKey, tc.envPrefix)
			t.Setenv(config.IdentitySuffixEnvKey, tc.envSuffix)

			r, err := New(newTestManager(t), tc.opts...)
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
