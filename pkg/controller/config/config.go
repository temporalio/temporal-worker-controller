// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package config

import (
	"log/slog"
	"maps"
	"os"
	"time"

	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	"github.com/temporalio/temporal-worker-controller/internal/controller/clientpool"
	sdkclient "go.temporal.io/sdk/client"
	"go.temporal.io/sdk/log"
)

// Option configures a controller built by New.
type Option func(*Config)

// Config holds the options for a controller under construction
type Config struct {
	// ControllerIdentity is the identity prefix under which the controller
	// claims Worker Deployments (env: CONTROLLER_IDENTITY).
	ControllerIdentity string
	// ControllerIdentitySuffix disambiguates controllers sharing an identity
	// prefix, by convention the controller namespace's UID (env:
	// CONTROLLER_IDENTITY_SUFFIX). The full identity reported to the Temporal
	// server is "ControllerIdentity/ControllerIdentitySuffix".
	ControllerIdentitySuffix string

	CreateClient        clientpool.CreateClientFunc
	CustomClientOptions func(sdkclient.Options) sdkclient.Options
	DefaultClient       bool
	PoolLogger          log.Logger
	// When a Worker Deployment has the maximum number of versions (100 per
	// Worker Deployment by default), it will delete the oldest eligible
	// version when a worker with the 101st version arrives.  If no versions
	// are eligible for deletion, that worker's poll will fail, which is
	// dangerous.  To protect against this, when a Worker Deployment has too
	// many versions ineligible for deletion, the controller will stop
	// deploying new workers in order to give the user the opportunity to
	// adjust their sunset policy to avoid this situation before it actually
	// blocks deployment of a new worker version on the server side.
	//
	// MaxDeploymentVersionsIneligibleForDeletion is currently defaulted to 75,
	// which is safe for the default server value of
	// `matching.maxVersionsInDeployment=100`.  Users who reduce
	// `matching.maxVersionsInDeployment` in their dynamicconfig should also
	// reduce this value.
	MaxDeploymentVersionsIneligibleForDeletion int32
	DisableDeprecatedTWD                       bool
	// DisableClusterConnections drops ClusterConnection support. Set when the
	// manager is namespace-scoped: ClusterConnection is cluster-scoped, so a
	// namespaced Role can never authorize listing it and the watch would retry
	// forever against a 403.
	DisableClusterConnections bool
	// Disables panic recovery if true
	DisableRecoverPanic bool
	// WRTHPAMatchLabelsStripTemporalPrefix removes the "temporal_" prefix from
	// controller-managed external metric matchLabels in rendered
	// WorkerResourceTemplates and sanitizes the values to match Temporal
	// Server's default Prometheus reporter.
	WRTHPAMatchLabelsStripTemporalPrefix bool
	// EnvVarPrefix is put in front of the names of the environment variables the
	// controller injects into worker pods (TEMPORAL_ADDRESS and the others). Empty
	// keeps the default names.
	EnvVarPrefix string
	// ServiceAccountTokenPath is the shared token file for endpoints without
	// an explicit entry in ServiceAccountTokenPathsByHost.
	ServiceAccountTokenPath string
	// ServiceAccountTokenPathsByHost maps exact spec.hostPort values to token files.
	ServiceAccountTokenPathsByHost map[string]string
	// ServiceAccountTokenSource, when set, supplies controller bearer tokens by
	// Connection audience. File settings are not used.
	ServiceAccountTokenSource clientpool.ServiceAccountTokenSource
	// WRTAllowedKinds is the list of kinds permitted as WorkerResourceTemplate
	// objects; an empty list rejects every kind.
	WRTAllowedKinds []string
	// DefaultRollbackDetectionWindow is the rollback detection window used for
	// WorkerDeployments that don't set spec.rollback.detectionWindowDuration.
	// Nil means the built-in default of one hour.
	DefaultRollbackDetectionWindow *time.Duration
}

// ConfigFromEnv returns a new Config struct popualated with any options read
// from environs variables and default values.
func ConfigFromEnv() Config {
	return Config{
		ControllerIdentity:       os.Getenv(IdentityEnvKey),
		ControllerIdentitySuffix: os.Getenv(IdentitySuffixEnvKey),
		PoolLogger:               defaultPoolLogger(),
		MaxDeploymentVersionsIneligibleForDeletion: GetControllerMaxDeploymentVersionsIneligibleForDeletion(),
		WRTAllowedKinds: temporaliov1alpha1.AllowedKindsFromEnv(),
	}
}

// GetControllerIdentity returns the full identity string
// ("ControllerIdentity/ControllerIdentitySuffix") reported to the Temporal
// server, or the empty string when either part is unset.
func (c Config) GetControllerIdentity() string {
	if c.ControllerIdentity == "" || c.ControllerIdentitySuffix == "" {
		return ""
	}
	return c.ControllerIdentity + "/" + c.ControllerIdentitySuffix
}

// defaultPoolLogger returns the Temporal SDK logger used for the internally-built client pool
// when WithLogger is not supplied.
func defaultPoolLogger() log.Logger {
	return log.NewStructuredLogger(slog.New(slog.NewJSONHandler(os.Stdout, nil)))
}

// WithLogger sets the logger used by the internally-built client pool.
func WithLogger(l log.Logger) Option {
	return func(c *Config) {
		c.PoolLogger = l
	}
}

// WithCreateClient overrides the default client-creation path. The function
// owns the full construction: secret parsing, options, dialing, and health
// check.
func WithCreateClient(fn clientpool.CreateClientFunc) Option {
	return func(c *Config) {
		c.CreateClient = fn
	}
}

// WithDefaultClient uses the built-in client-creation path (parse Secret,
// build options, dial, health-check). Accepts optional CustomizeClientOptions
// to mutate SDK options before dialing.
func WithDefaultClient(customize ...func(sdkclient.Options) sdkclient.Options) Option {
	return func(c *Config) {
		c.DefaultClient = true
		if len(customize) > 0 {
			c.CustomClientOptions = customize[0]
		}
	}
}

// WithControllerIdentity sets the identity the controller reports to the
// Temporal server, as the "prefix/suffix" pair. The prefix identifies the
// deployment; the suffix disambiguates controller instances, by convention the
// controller namespace's UID. When not supplied, the identity falls back to
// CONTROLLER_IDENTITY and CONTROLLER_IDENTITY_SUFFIX from the environment.
func WithControllerIdentity(prefix, suffix string) Option {
	return func(c *Config) {
		c.ControllerIdentity = prefix
		c.ControllerIdentitySuffix = suffix
	}
}

// WithMaxDeploymentVersionsIneligibleForDeletion sets the cap on how many
// worker deployment versions may be ineligible for deletion before the
// controller stops deploying new versions. When unset, the built-in default is
// used.
func WithMaxDeploymentVersionsIneligibleForDeletion(n int32) Option {
	return func(c *Config) {
		c.MaxDeploymentVersionsIneligibleForDeletion = n
	}
}

// WithDisableDeprecatedTWD skips the deprecated TemporalWorkerDeployment watch and
// legacy migration. When unset or false, the watch is wired only if the cluster
// serves the kind. Applies only to New; standalone reconcilers always auto-detect.
func WithDisableDeprecatedTWD(disable bool) Option {
	return func(c *Config) {
		c.DisableDeprecatedTWD = disable
	}
}

// WithDisableClusterConnections drops ClusterConnection support. Set when the
// manager is namespace-scoped (a namespaced Role cannot list the
// cluster-scoped ClusterConnection CRD).
func WithDisableClusterConnections(disable bool) Option {
	return func(c *Config) {
		c.DisableClusterConnections = disable
	}
}

// WithDisableRecoverPanic disables panic recovery in the reconciler.
func WithDisableRecoverPanic(disable bool) Option {
	return func(c *Config) {
		c.DisableRecoverPanic = disable
	}
}

// WithServiceAccountTokenPath sets the shared token file for endpoints without
// an endpoint-specific token file. When neither option is configured, the
// controller uses the pod's default projected token. Ignored when
// WithServiceAccountTokenSource is set.
func WithServiceAccountTokenPath(path string) Option {
	return func(c *Config) {
		c.ServiceAccountTokenPath = path
	}
}

// WithServiceAccountTokenPathsByHost sets token files keyed by exact spec.hostPort
// values. If the map is nonempty, unlisted endpoints require a shared token file.
// Ignored when WithServiceAccountTokenSource is set.
func WithServiceAccountTokenPathsByHost(paths map[string]string) Option {
	return func(c *Config) {
		c.ServiceAccountTokenPathsByHost = maps.Clone(paths)
	}
}

// WithServiceAccountTokenSource supplies controller bearer tokens for each
// Connection audience. The pool caches a token per audience and calls the
// function again after 80% of that token's lifetime. When unset, the controller
// reads token files instead.
func WithServiceAccountTokenSource(source clientpool.ServiceAccountTokenSource) Option {
	return func(c *Config) {
		c.ServiceAccountTokenSource = source
	}
}

// WithWRTHPAMatchLabelsStripTemporalPrefix sets whether to strip the
// "temporal_" prefix from auto-injected WorkerResourceTemplate external
// metric matchLabels and sanitize the values for Temporal Server's default
// Prometheus reporter.
func WithWRTHPAMatchLabelsStripTemporalPrefix(strip bool) Option {
	return func(c *Config) {
		c.WRTHPAMatchLabelsStripTemporalPrefix = strip
	}
}

// WithEnvVarPrefix sets the prefix for the names of the environment variables the
// controller injects into worker pods. It applies to Deployments created afterwards;
// each existing Deployment keeps the names it was created with.
func WithEnvVarPrefix(prefix string) Option {
	return func(c *Config) {
		c.EnvVarPrefix = prefix
	}
}

// WithWRTAllowedKinds sets the kinds permitted as WorkerResourceTemplate objects.
func WithWRTAllowedKinds(kinds []string) Option {
	return func(c *Config) {
		c.WRTAllowedKinds = kinds
	}
}

// WithDefaultRollbackDetectionWindow sets the rollback detection window used for
// WorkerDeployments that don't set spec.rollback.detectionWindowDuration. A zero
// window disables rollback detection for those WorkerDeployments.
func WithDefaultRollbackDetectionWindow(window time.Duration) Option {
	return func(c *Config) {
		c.DefaultRollbackDetectionWindow = &window
	}
}
