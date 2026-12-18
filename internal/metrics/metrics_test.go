package metrics

import (
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
)

func TestMetricsObserveAndPrune(t *testing.T) {
	const (
		ns   = "metrics-test-ns"
		name = "metrics-test-cr"
	)

	ObserveServer(ns, name, 3, 2, 2, 3, mlflowv1alpha1.PhaseProgressing)
	IncReconcileError(ns, name, "TestError")
	ObserveModelSync(ns, name, 2, 1, 0.5, 1700000000)
	IncModelSyncError(ns, name, "HTTPStatus503")

	if got := testutil.ToFloat64(serverReplicasDesired.WithLabelValues(ns, name)); got != 3 {
		t.Fatalf("expected desired=3, got %v", got)
	}
	if got := testutil.ToFloat64(serverPhase.WithLabelValues(ns, name, string(mlflowv1alpha1.PhaseProgressing))); got != 1 {
		t.Fatalf("expected Progressing=1, got %v", got)
	}
	if got := testutil.ToFloat64(serverPhase.WithLabelValues(ns, name, string(mlflowv1alpha1.PhaseRunning))); got != 0 {
		t.Fatalf("expected Running=0, got %v", got)
	}
	if got := testutil.ToFloat64(modelSyncModelsActive.WithLabelValues(ns, name)); got != 2 {
		t.Fatalf("expected active models=2, got %v", got)
	}

	PruneModelSync(ns, name)
	if count := testutil.CollectAndCount(modelSyncModelsActive); count != 0 {
		t.Fatalf("expected modelSyncModelsActive series pruned completely, got count=%d", count)
	}
	if count := testutil.CollectAndCount(modelSyncErrorsTotal); count != 0 {
		t.Fatalf("expected modelSyncErrorsTotal series pruned completely, got count=%d", count)
	}

	PruneServer(ns, name)
	if count := testutil.CollectAndCount(serverReplicasDesired); count != 0 {
		t.Fatalf("expected serverReplicasDesired series pruned completely, got count=%d", count)
	}
	if count := testutil.CollectAndCount(serverPhase); count != 0 {
		t.Fatalf("expected serverPhase series pruned completely, got count=%d", count)
	}
	if count := testutil.CollectAndCount(reconcileErrorsTotal); count != 0 {
		t.Fatalf("expected reconcileErrorsTotal series pruned completely, got count=%d", count)
	}
}
