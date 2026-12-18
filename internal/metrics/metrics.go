package metrics

import (
	"github.com/prometheus/client_golang/prometheus"
	ctrlmetrics "sigs.k8s.io/controller-runtime/pkg/metrics"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
)

const (
	metricNamespace = "mlflow_operator"
	labelNamespace  = "namespace"
	labelName       = "name"
	labelPhase      = "phase"
	labelReason     = "reason"
)

var (
	allPhases = []mlflowv1alpha1.MLflowServerPhase{
		mlflowv1alpha1.PhasePending,
		mlflowv1alpha1.PhaseProgressing,
		mlflowv1alpha1.PhaseRunning,
		mlflowv1alpha1.PhaseDegraded,
		mlflowv1alpha1.PhaseFailed,
		mlflowv1alpha1.PhaseScaledToZero,
	}

	serverReplicasDesired = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "server_replicas_desired",
		Help:      "Desired number of MLflow tracking server Pods.",
	}, []string{labelNamespace, labelName})

	serverReplicasReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "server_replicas_ready",
		Help:      "Current number of Ready MLflow tracking server Pods.",
	}, []string{labelNamespace, labelName})

	serverReplicasAvailable = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "server_replicas_available",
		Help:      "Current number of Available (soak-verified) MLflow tracking server Pods.",
	}, []string{labelNamespace, labelName})

	serverReplicasUpdated = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "server_replicas_updated",
		Help:      "Current number of MLflow tracking server Pods matching the desired PodTemplateHash.",
	}, []string{labelNamespace, labelName})

	serverPhase = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "server_phase",
		Help:      "Current lifecycle phase of an MLflowServer (1 for active phase, 0 otherwise).",
	}, []string{labelNamespace, labelName, labelPhase})

	reconcileErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: metricNamespace,
		Name:      "reconcile_errors_total",
		Help:      "Total number of MLflowServer reconciliation errors categorized by reason.",
	}, []string{labelNamespace, labelName, labelReason})

	modelSyncModelsActive = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "model_sync_models_active",
		Help:      "Number of managed model serving Deployments synchronized from MLflow.",
	}, []string{labelNamespace, labelName})

	modelSyncModelsReady = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "model_sync_models_ready",
		Help:      "Number of Ready model serving Deployments synchronized from MLflow.",
	}, []string{labelNamespace, labelName})

	modelSyncDurationSeconds = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: metricNamespace,
		Name:      "model_sync_duration_seconds",
		Help:      "Duration in seconds of MLflow model registry sync runs.",
		Buckets:   prometheus.DefBuckets,
	}, []string{labelNamespace, labelName})

	modelSyncErrorsTotal = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: metricNamespace,
		Name:      "model_sync_errors_total",
		Help:      "Total number of MLflow model registry sync errors categorized by reason.",
	}, []string{labelNamespace, labelName, labelReason})

	modelSyncLastSuccessTimestamp = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Namespace: metricNamespace,
		Name:      "model_sync_last_success_timestamp_seconds",
		Help:      "Unix timestamp of the last successful MLflow model registry synchronization.",
	}, []string{labelNamespace, labelName})
)

func init() {
	ctrlmetrics.Registry.MustRegister(
		serverReplicasDesired,
		serverReplicasReady,
		serverReplicasAvailable,
		serverReplicasUpdated,
		serverPhase,
		reconcileErrorsTotal,
		modelSyncModelsActive,
		modelSyncModelsReady,
		modelSyncDurationSeconds,
		modelSyncErrorsTotal,
		modelSyncLastSuccessTimestamp,
	)
}

// ObserveServer updates server replica and phase gauges for an MLflowServer instance.
func ObserveServer(
	namespace, name string,
	desired, ready, available, updated int32,
	phase mlflowv1alpha1.MLflowServerPhase,
) {
	serverReplicasDesired.WithLabelValues(namespace, name).Set(float64(desired))
	serverReplicasReady.WithLabelValues(namespace, name).Set(float64(ready))
	serverReplicasAvailable.WithLabelValues(namespace, name).Set(float64(available))
	serverReplicasUpdated.WithLabelValues(namespace, name).Set(float64(updated))

	for _, p := range allPhases {
		val := 0.0
		if p == phase {
			val = 1.0
		}
		serverPhase.WithLabelValues(namespace, name, string(p)).Set(val)
	}
}

// IncReconcileError increments the reconciliation error counter for a specific reason.
func IncReconcileError(namespace, name, reason string) {
	reconcileErrorsTotal.WithLabelValues(namespace, name, reason).Inc()
}

// ObserveModelSync records a completed model sync cycle.
func ObserveModelSync(namespace, name string, active, ready int, durationSeconds float64, unixSeconds float64) {
	modelSyncModelsActive.WithLabelValues(namespace, name).Set(float64(active))
	modelSyncModelsReady.WithLabelValues(namespace, name).Set(float64(ready))
	modelSyncDurationSeconds.WithLabelValues(namespace, name).Observe(durationSeconds)
	modelSyncLastSuccessTimestamp.WithLabelValues(namespace, name).Set(unixSeconds)
}

// IncModelSyncError increments the model sync error counter for a specific reason.
func IncModelSyncError(namespace, name, reason string) {
	modelSyncErrorsTotal.WithLabelValues(namespace, name, reason).Inc()
}

// PruneModelSync removes model sync metric series when model serving is disabled or server has 0 ready replicas.
func PruneModelSync(namespace, name string) {
	modelSyncModelsActive.DeleteLabelValues(namespace, name)
	modelSyncModelsReady.DeleteLabelValues(namespace, name)
	modelSyncDurationSeconds.DeleteLabelValues(namespace, name)
	modelSyncLastSuccessTimestamp.DeleteLabelValues(namespace, name)
	modelSyncErrorsTotal.DeletePartialMatch(prometheus.Labels{
		labelNamespace: namespace,
		labelName:      name,
	})
}

// PruneServer removes all Prometheus metric series associated with a deleted MLflowServer CR.
func PruneServer(namespace, name string) {
	serverReplicasDesired.DeleteLabelValues(namespace, name)
	serverReplicasReady.DeleteLabelValues(namespace, name)
	serverReplicasAvailable.DeleteLabelValues(namespace, name)
	serverReplicasUpdated.DeleteLabelValues(namespace, name)
	for _, p := range allPhases {
		serverPhase.DeleteLabelValues(namespace, name, string(p))
	}
	reconcileErrorsTotal.DeletePartialMatch(prometheus.Labels{
		labelNamespace: namespace,
		labelName:      name,
	})
	PruneModelSync(namespace, name)
}
