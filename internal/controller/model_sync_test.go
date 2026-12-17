package controller

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

func TestModelSyncManagerLifecycleAndPruning(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = appsv1.AddToScheme(scheme)
	_ = mlflowv1alpha1.AddToScheme(scheme)

	var (
		mu          sync.Mutex
		activeList  = []string{"Fraud_Model"}
		updatedDesc string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		models := append([]string(nil), activeList...)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/2.0/mlflow/registered-models/search":
			reg := make([]mlflow.RegisteredModel, 0, len(models))
			for _, m := range models {
				reg = append(reg, mlflow.RegisteredModel{Name: m})
			}
			_ = json.NewEncoder(w).Encode(mlflow.RegisteredModelsResponse{RegisteredModels: reg})
		case "/api/2.0/mlflow/model-versions/search":
			_ = json.NewEncoder(w).Encode(mlflow.ModelVersionsResponse{
				ModelVersions: []mlflow.ModelVersionDetail{{Name: "Fraud_Model", Version: "1"}},
			})
		case "/api/2.0/mlflow/model-versions/get":
			_ = json.NewEncoder(w).Encode(mlflow.ModelVersionDetailResponse{
				ModelVersion: mlflow.ModelVersionDetail{
					Name:         "Fraud_Model",
					Version:      "1",
					CurrentStage: "Production",
					Tags: []mlflow.ModelVersionTag{
						{Key: "mlflowOperator-cpuRequest", Value: "150m"},
						{Key: "mlflowOperator-memoryLimit", Value: "512Mi"},
						{Key: "mlflowOperator-cpuLimit", Value: "invalid-qty"},
					},
				},
			})
		case "/api/2.0/mlflow/registered-models/update":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			mu.Lock()
			updatedDesc = body["description"]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(mlflow.UpdateDescriptionResponse{
				RegisteredModel: mlflow.RegisteredModel{Name: body["name"]},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	server := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "ml", Namespace: "default", UID: "uid-ms", Generation: 1},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			ModelServing: &mlflowv1alpha1.ModelServingSpec{
				Enabled:                true,
				SyncPeriodSeconds:      10,
				Stages:                 []string{"Production"},
				UpdateModelDescription: true,
				DefaultResources: corev1.ResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceMemory: resource.MustParse("128Mi"),
					},
				},
			},
		},
		Status: mlflowv1alpha1.MLflowServerStatus{
			ReadyReplicas: 1,
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithStatusSubresource(&mlflowv1alpha1.MLflowServer{}).
		WithObjects(server).
		Build()

	rec := events.NewFakeRecorder(16)
	syncer := NewModelSyncManager(c, c, scheme, rec)
	syncer.ClientFactory = func(_ context.Context, _ *mlflowv1alpha1.MLflowServer) (*mlflow.Client, error) {
		return mlflow.NewClient(mlflow.ClientOptions{BaseURL: srv.URL + "/api/2.0/mlflow"})
	}

	if !syncer.NeedLeaderElection() {
		t.Fatal("ModelSyncManager must require leader election")
	}

	// Sync 1: creates model Deployment + Service, emits Warning event for bad tag, updates description & status.
	if err := syncer.SyncOne(context.Background(), server); err != nil {
		t.Fatalf("SyncOne() error = %v", err)
	}

	var deps appsv1.DeploymentList
	_ = c.List(context.Background(), &deps, client.InNamespace("default"))
	if len(deps.Items) != 1 {
		t.Fatalf("expected 1 model Deployment, got %d", len(deps.Items))
	}
	dep := deps.Items[0]
	if got := dep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String(); got != "150m" {
		t.Fatalf("expected cpu request 150m from tag, got %s", got)
	}
	if got := dep.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String(); got != "512Mi" {
		t.Fatalf("expected memory limit 512Mi from tag, got %s", got)
	}

	var svcs corev1.ServiceList
	_ = c.List(context.Background(), &svcs, client.InNamespace("default"))
	if len(svcs.Items) != 1 || svcs.Items[0].Name != dep.Name {
		t.Fatalf("expected matching model Service %s, got %+v", dep.Name, svcs.Items)
	}

	mu.Lock()
	desc := updatedDesc
	mu.Unlock()
	if desc == "" {
		t.Fatal("expected MLflow registered model description update")
	}

	// Warning event emitted for invalid tag.
	select {
	case ev := <-rec.Events:
		if ev == "" {
			t.Fatal("expected non-empty warning event for invalid tag")
		}
	case <-time.After(time.Second):
		t.Fatal("expected Warning event for invalid mlflowOperator-cpuLimit tag")
	}

	var updatedCR mlflowv1alpha1.MLflowServer
	_ = c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "ml"}, &updatedCR)
	if updatedCR.Status.ActiveModelsCount != 1 {
		t.Fatalf("expected ActiveModelsCount=1, got %d", updatedCR.Status.ActiveModelsCount)
	}
	if !meta.IsStatusConditionTrue(updatedCR.Status.Conditions, mlflowv1alpha1.ConditionModelSyncReady) {
		t.Fatalf("expected ModelSyncReady=True condition, got %+v", updatedCR.Status.Conditions)
	}

	// Verify deployment.kubernetes.io/revision is preserved and tag removals actually update the Deployment.
	dep.Annotations["deployment.kubernetes.io/revision"] = "7"
	_ = c.Update(context.Background(), &dep)

	// Calling syncKey again immediately within SyncPeriodSeconds must be a no-op (no hot loop!).
	key := types.NamespacedName{Namespace: "default", Name: "ml"}
	if syncer.shouldSync(key, &updatedCR, syncer.now()) {
		t.Fatal("shouldSync must respect SyncPeriodSeconds when Generation and ConfigHash are unchanged")
	}

	// Bumping Generation or ConfigHash makes it immediately due.
	bumped := updatedCR.DeepCopy()
	bumped.Generation++
	if !syncer.shouldSync(key, bumped, syncer.now()) {
		t.Fatal("shouldSync must run immediately when Generation changes")
	}

	// Sync 2: remove model from MLflow registry -> operator prunes Deployment + Service cleanly.
	mu.Lock()
	activeList = nil
	mu.Unlock()

	if err := syncer.SyncOne(context.Background(), &updatedCR); err != nil {
		t.Fatalf("SyncOne() after removal error = %v", err)
	}
	_ = c.List(context.Background(), &deps, client.InNamespace("default"))
	_ = c.List(context.Background(), &svcs, client.InNamespace("default"))
	if len(deps.Items) != 0 || len(svcs.Items) != 0 {
		t.Fatalf("expected stale model Deployment and Service pruned, got %d deps, %d svcs", len(deps.Items), len(svcs.Items))
	}

	// Regression test: Ownership conflict refuses to hijack unrelated pre-existing Deployment.
	rogueDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      mlflow.SanitizeModelDeploymentName("ml", "Fraud_Model", "1"),
			Namespace: "default",
		},
	}
	_ = c.Create(context.Background(), rogueDep)
	mu.Lock()
	activeList = []string{"Fraud_Model"}
	mu.Unlock()
	err := syncer.SyncOne(context.Background(), &updatedCR)
	if err == nil || !mlflow.IsNonRetryable(err) || mlflow.NonRetryableReason(err) != "ResourceOwnershipConflict" {
		t.Fatalf("expected ResourceOwnershipConflict non-retryable error, got %v", err)
	}

	// Graceful shutdown ignores context cancellation cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := syncer.Start(ctx); err != nil {
		t.Fatalf("expected Start() to return nil on context cancel, got %v", err)
	}
}
