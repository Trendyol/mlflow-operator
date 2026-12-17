package main

import (
	"crypto/tls"
	"flag"
	"os"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	_ "k8s.io/client-go/plugin/pkg/client/auth"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/log/zap"
	"sigs.k8s.io/controller-runtime/pkg/metrics/filters"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/controller"
)

var (
	scheme   = runtime.NewScheme()
	setupLog = ctrl.Log.WithName("setup")
)

func init() {
	utilruntime.Must(clientgoscheme.AddToScheme(scheme))
	utilruntime.Must(mlflowv1alpha1.AddToScheme(scheme))
}

func main() {
	var (
		metricsAddr             string
		secureMetrics           bool
		enableHTTP2             bool
		probeAddr               string
		enableLeaderElection    bool
		watchNamespace          string
		maxConcurrentReconciles int
	)

	flag.StringVar(&metricsAddr, "metrics-bind-address", ":8443", "The address the metrics endpoint binds to (use \"0\" to disable).")
	flag.BoolVar(&secureMetrics, "metrics-secure", true, "Serve the metrics endpoint over HTTPS with Kubernetes authn/authz.")
	flag.BoolVar(&enableHTTP2, "enable-http2", false, "Enable HTTP/2 for the metrics server.")
	flag.StringVar(&probeAddr, "health-probe-bind-address", ":8081", "The address the health probe endpoint binds to.")
	flag.BoolVar(&enableLeaderElection, "leader-elect", false, "Enable leader election for controller manager.")
	flag.StringVar(
		&watchNamespace,
		"watch-namespace",
		os.Getenv("WATCH_NAMESPACE"),
		"Comma-separated namespace(s) to watch (empty watches all namespaces).",
	)
	flag.IntVar(&maxConcurrentReconciles, "max-concurrent-reconciles", 4, "Maximum concurrent reconciliations for MLflowServer.")

	zapOpts := zap.Options{
		Development: false,
	}
	zapOpts.BindFlags(flag.CommandLine)
	flag.Parse()

	ctrl.SetLogger(zap.New(zap.UseFlagOptions(&zapOpts)))

	var tlsOpts []func(*tls.Config)
	if !enableHTTP2 {
		tlsOpts = append(tlsOpts, func(c *tls.Config) {
			c.NextProtos = []string{"http/1.1"}
		})
	}

	metricsOpts := metricsserver.Options{
		BindAddress:   metricsAddr,
		SecureServing: secureMetrics,
		TLSOpts:       tlsOpts,
	}
	if secureMetrics {
		metricsOpts.FilterProvider = filters.WithAuthenticationAndAuthorization
	}

	cacheOpts := cache.Options{
		DefaultTransform: cache.TransformStripManagedFields(),
	}
	if namespaces := parseWatchNamespaces(watchNamespace); len(namespaces) > 0 {
		cacheOpts.DefaultNamespaces = namespaces
		setupLog.Info("restricting controller watch scope to namespaces", "namespaces", watchNamespace)
	}

	mgr, err := ctrl.NewManager(ctrl.GetConfigOrDie(), ctrl.Options{
		Scheme:                 scheme,
		Metrics:                metricsOpts,
		HealthProbeBindAddress: probeAddr,
		LeaderElection:         enableLeaderElection,
		LeaderElectionID:       "c8d93b2c.trendyol.com",
		Cache:                  cacheOpts,
		Client: client.Options{
			Cache: &client.CacheOptions{
				// Never cache Secret payloads cluster-wide; metadata-only watches detect rotations.
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
	})
	if err != nil {
		setupLog.Error(err, "unable to create manager")
		os.Exit(1)
	}

	recorder := mgr.GetEventRecorder("mlflow-operator")
	modelSyncer := controller.NewModelSyncManager(mgr.GetClient(), mgr.GetAPIReader(), mgr.GetScheme(), recorder)
	if err := mgr.Add(modelSyncer); err != nil {
		setupLog.Error(err, "unable to add model sync manager")
		os.Exit(1)
	}

	if err := (&controller.MLflowServerReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Recorder:                recorder,
		ModelSyncer:             modelSyncer,
		MaxConcurrentReconciles: maxConcurrentReconciles,
	}).SetupWithManager(mgr); err != nil {
		setupLog.Error(err, "unable to create controller", "controller", "MLflowServer")
		os.Exit(1)
	}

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

func parseWatchNamespaces(raw string) map[string]cache.Config {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	out := make(map[string]cache.Config)
	for part := range strings.SplitSeq(trimmed, ",") {
		ns := strings.TrimSpace(part)
		if ns != "" {
			out[ns] = cache.Config{}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
