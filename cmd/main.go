// Unless explicitly stated otherwise all files in this repository are licensed under the MIT License.
//
// This product includes software developed at Datadog (https://www.datadoghq.com/). Copyright 2024 Datadog, Inc.

package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	temporaliov1alpha1 "github.com/temporalio/temporal-worker-controller/api/v1alpha1"
	internalcontroller "github.com/temporalio/temporal-worker-controller/internal/controller"
	"github.com/temporalio/temporal-worker-controller/pkg/controller"
	"github.com/temporalio/temporal-worker-controller/pkg/controller/config"
	"go.temporal.io/sdk/log"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth" // Import all Kubernetes client auth plugins (e.g. Azure, GCP, OIDC, etc.) to ensure that exec-entrypoint and run can make use of them.
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/webhook"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))

	utilruntime.Must(temporaliov1alpha1.AddToScheme(scheme))
	//+kubebuilder:scaffold:scheme
}

func main() {
	var metricsAddr string
	var enableLeaderElection bool
	var probeAddr string
	var webhookPort int
	var watchNamespaces string
	var webhookCertDir string
	var webhookCertName string
	var webhookKeyName string
	wrtHPAMatchLabelsStripTemporalPrefix := config.GetWRTHPAMatchLabelsStripTemporalPrefix()
	var serviceAccountTokenPath string
	serviceAccountTokenPathsByHost := make(map[string]string)
	defaultRollbackDetectionWindow := os.Getenv(config.DefaultRollbackDetectionWindowEnvKey)
	workerEnvVarPrefix := os.Getenv(config.WorkerEnvVarPrefixEnvKey)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8080", "The address the metric endpoint binds to.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the probe endpoint binds to.")
	flag.StringVar(&watchNamespaces, "watch-namespaces", "",
		"Comma-separated list of namespaces the controller watches. "+
			"If empty, the controller watches all namespaces.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false,
		"Enable leader election for controller manager. "+
			"Enabling this will ensure there is only one active controller manager.")
	flag.IntVar(&webhookPort, "webhook-port", 9443, "The port the webhook server binds to (1-65535).")
	flag.StringVar(&webhookCertDir, "webhook-cert-dir", "",
		"Directory containing the webhook server's TLS certificate and key. "+
			"If empty, controller-runtime's default (/tmp/k8s-webhook-server/serving-certs) is used.")
	flag.StringVar(&webhookCertName, "webhook-cert-name", "tls.crt",
		"Name of the TLS certificate file within webhook-cert-dir.")
	flag.StringVar(&webhookKeyName, "webhook-key-name", "tls.key",
		"Name of the TLS private key file within webhook-cert-dir.")
	flag.BoolVar(
		&wrtHPAMatchLabelsStripTemporalPrefix,
		"wrt-hpa-match-labels-strip-temporal-prefix",
		wrtHPAMatchLabelsStripTemporalPrefix,
		"Strip the temporal_ prefix from WorkerResourceTemplate external metric matchLabels and sanitize their values for Temporal Server's default Prometheus reporter.",
	)
	flag.StringVar(&serviceAccountTokenPath, "service-account-token-path", "",
		"Shared controller token file for endpoints without a specific file. "+
			"If neither token flag is set, uses the controller pod's Kubernetes API token.")
	flag.Func("service-account-token-path-for-host",
		"Controller token file for an exact spec.hostPort value, in hostPort=path format. Repeat for each endpoint.",
		func(value string) error {
			hostPort, path, ok := strings.Cut(value, "=")
			if !ok || hostPort == "" || strings.ContainsAny(hostPort, " \t\r\n") || strings.TrimSpace(path) == "" {
				return fmt.Errorf("expected hostPort=path")
			}
			if _, exists := serviceAccountTokenPathsByHost[hostPort]; exists {
				return fmt.Errorf("token file already configured for %q", hostPort)
			}
			serviceAccountTokenPathsByHost[hostPort] = path
			return nil
		},
	)
	flag.StringVar(
		&defaultRollbackDetectionWindow,
		"default-rollback-detection-window",
		defaultRollbackDetectionWindow,
		"Rollback detection window (e.g. 24h) for WorkerDeployments that don't set spec.rollback.detectionWindowDuration. "+
			"Defaults to the "+config.DefaultRollbackDetectionWindowEnvKey+" environment variable; if both are empty, the built-in default of 1h is used.",
	)
	flag.StringVar(
		&workerEnvVarPrefix,
		"worker-env-var-prefix",
		workerEnvVarPrefix,
		"Prefix for the names of the environment variables injected into worker pods, e.g. ACME_ for ACME_TEMPORAL_ADDRESS. "+
			"Defaults to the "+config.WorkerEnvVarPrefixEnvKey+" environment variable; empty keeps the default names.",
	)
	opts := zap.Options{
		Development: true,
	}
	opts.BindFlags(flag.CommandLine)
	flag.Parse()

	if watchNamespaces == "" {
		watchNamespaces = os.Getenv("WATCH_NAMESPACES")
	}
	namespaces := config.ParseWatchNamespaces(watchNamespaces)

	if webhookCertDir == "" {
		webhookCertDir = os.Getenv("WEBHOOK_CERT_DIR")
	}

	//ctrl.SetLogger(zap.New(zap.UseFlagOptions(&opts)))
	ctrl.SetLogger(zap.New(zap.JSONEncoder()))

	namespaceScoped := len(namespaces) > 0
	if namespaceScoped {
		setupLog.Info("running controller in namespace-scoped mode", "namespaces", namespaces)
		setupLog.Info("skipping ClusterConnection watches")
	}

	cacheOptions, err := config.NewCacheOptions(namespaces)
	if err != nil {
		setupLog.Error(err, "unable to build manager cache options")
		os.Exit(1)
	}

	webhookOptions, err := newWebhookOptions(webhookPort, webhookCertDir, webhookCertName, webhookKeyName)
	if err != nil {
		setupLog.Error(err, "invalid webhook port")
		os.Exit(1)
	}

	managerOptions := ctrl.Options{
		Scheme: scheme,
		Cache:  cacheOptions,
		Metrics: metricsserver.Options{
			BindAddress: metricsAddr,
		},
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "98e39f52.temporal.io",
		// LeaderElectionReleaseOnCancel defines if the leader should step down voluntarily
		// when the Manager ends. This requires the binary to immediately end when the
		// Manager is stopped, otherwise, this setting is unsafe. Setting this significantly
		// speeds up voluntary leader transitions as the new leader don't have to wait
		// LeaseDuration time first.
		//
		// In the default scaffold provided, the program ends immediately after
		// the manager stops, so would be fine to enable this option. However,
		// if you are doing or is intended to do any operation such as perform cleanups
		// after the manager stops then its usage might be unsafe.
		// LeaderElectionReleaseOnCancel: true,
	}

	managerOptions.WebhookServer = webhook.NewServer(webhookOptions)

	cfg := ctrl.GetConfigOrDie()
	mgr, err := ctrl.NewManager(cfg, managerOptions)

	if err != nil {
		setupLog.Error(err, "unable to start manager")
		os.Exit(1)
	}

	// Resolve the controller identity up front: the prefix comes from the
	// environment and the suffix from the controller namespace's UID. The
	// identity is injected explicitly via WithControllerIdentity rather than
	// written back to the environment for the reconciler to re-read.
	podNamespace := os.Getenv("POD_NAMESPACE")
	if podNamespace == "" {
		setupLog.Error(nil, "POD_NAMESPACE environment variable must be set")
		os.Exit(1)
	}
	identityPrefix := os.Getenv(config.IdentityEnvKey)
	if identityPrefix == "" {
		setupLog.Error(nil, "CONTROLLER_IDENTITY environment variable must be set")
		os.Exit(1)
	}
	var identityNamespace corev1.Namespace
	if err := mgr.GetAPIReader().Get(context.Background(), types.NamespacedName{Name: podNamespace}, &identityNamespace); err != nil {
		setupLog.Error(err, "unable to fetch namespace UID for controller identity suffix")
		os.Exit(1)
	}

	controllerOpts := []controller.Option{
		controller.WithControllerIdentity(identityPrefix, string(identityNamespace.UID)),
		controller.WithLogger(log.NewStructuredLogger(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
			AddSource:   false,
			Level:       nil,
			ReplaceAttr: nil,
		})))),
		controller.WithDisableClusterConnections(namespaceScoped),
		controller.WithWRTHPAMatchLabelsStripTemporalPrefix(wrtHPAMatchLabelsStripTemporalPrefix),
		controller.WithServiceAccountTokenPath(serviceAccountTokenPath),
		controller.WithServiceAccountTokenPathsByHost(serviceAccountTokenPathsByHost),
		controller.WithWRTAllowedKinds(temporaliov1alpha1.AllowedKindsFromEnv()),
	}
	rollbackWindow, err := config.ParseDefaultRollbackDetectionWindow(defaultRollbackDetectionWindow)
	if err != nil {
		setupLog.Error(err, "invalid default rollback detection window; set --default-rollback-detection-window or "+
			config.DefaultRollbackDetectionWindowEnvKey+" to a non-negative Go duration such as 24h")
		os.Exit(1)
	}
	envVarPrefix, err := config.ParseWorkerEnvVarPrefix(workerEnvVarPrefix)
	if err != nil {
		setupLog.Error(err, "invalid worker env var prefix; set --worker-env-var-prefix or "+
			config.WorkerEnvVarPrefixEnvKey+" to letters, digits and underscores")
		os.Exit(1)
	}
	controllerOpts = append(controllerOpts, controller.WithEnvVarPrefix(envVarPrefix))
	if rollbackWindow != nil {
		controllerOpts = append(controllerOpts, controller.WithDefaultRollbackDetectionWindow(*rollbackWindow))
	}

	c, err := controller.New(mgr, controllerOpts...)
	if err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "WorkerDeployment")
		os.Exit(1)
	}
	if err = c.SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "WorkerDeployment")
		os.Exit(1)
	}
	// These reconcilers self-skip registration when the cluster does not serve their kinds.
	if err = (&internalcontroller.DeprecatedTWDReconciler{
		Client: mgr.GetClient(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TemporalWorkerDeployment")
		os.Exit(1)
	}
	if err = (&internalcontroller.DeprecatedTCReconciler{
		Client: mgr.GetClient(),
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "TemporalConnection")
		os.Exit(1)
	}
	wrtValidator := temporaliov1alpha1.NewWorkerResourceTemplateValidator(mgr)
	wrtValidator.HPAMatchLabelsStripTemporalPrefix = wrtHPAMatchLabelsStripTemporalPrefix
	if err = wrtValidator.SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "WorkerResourceTemplate")
		os.Exit(1)
	}
	wdValidator := &temporaliov1alpha1.WorkerDeploymentValidator{DefaultRollbackDetectionWindow: rollbackWindow}
	if err := wdValidator.SetupWebhookWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create webhook", "webhook", "WorkerDeployment")
		os.Exit(1)
	}
	//+kubebuilder:scaffold:builder

	if err := mgr.AddHealthzCheck("healthz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up health check")
		os.Exit(1)
	}
	if err := mgr.AddReadyzCheck("readyz", healthz.Ping); err != nil {
		setupLog.Error(err, "unable to set up ready check")
		os.Exit(1)
	}

	setupLog.Info("starting manager")
	if err := mgr.Start(ctrl.SetupSignalHandler()); err != nil {
		setupLog.Error(err, "problem running manager")
		os.Exit(1)
	}
}

func newWebhookOptions(port int, certDir, certName, keyName string) (webhook.Options, error) {
	if port < 1 || port > 65535 {
		return webhook.Options{}, fmt.Errorf("webhook port must be between 1 and 65535, got %d", port)
	}

	options := webhook.Options{Port: port}
	if certDir != "" {
		options.CertDir = certDir
		options.CertName = certName
		options.KeyName = keyName
	}
	return options, nil
}
