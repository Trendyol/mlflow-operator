package controller

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	autoscalingv1 "k8s.io/api/autoscaling/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/scale"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/config"
)

func TestEnvtestCRDValidationScaleAndReconciliation(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS not set; run via 'make test-envtest'")
	}

	testEnv := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd", "bases")},
		ErrorIfCRDPathMissing: true,
	}

	cfg, err := testEnv.Start()
	if err != nil {
		t.Fatalf("failed to start envtest: %v", err)
	}
	defer func() {
		if stopErr := testEnv.Stop(); stopErr != nil {
			t.Errorf("failed to stop envtest: %v", stopErr)
		}
	}()

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = mlflowv1alpha1.AddToScheme(scheme)

	k8sClient, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("create k8s client: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 1. Validate CRD OpenAPI defaults & CEL admission rules directly against kube-apiserver.
	t.Run("CRD defaults and CEL guardrails", func(t *testing.T) {
		minimal := &mlflowv1alpha1.MLflowServer{
			ObjectMeta: metav1.ObjectMeta{Name: "defaults-check", Namespace: "default"},
		}
		if err := k8sClient.Create(ctx, minimal); err != nil {
			t.Fatalf("create minimal MLflowServer: %v", err)
		}
		defer func() { _ = k8sClient.Delete(ctx, minimal) }()

		if minimal.Spec.Replicas == nil || *minimal.Spec.Replicas != 1 {
			t.Fatalf("expected default replicas=1, got %v", minimal.Spec.Replicas)
		}
		if minimal.Spec.Image != mlflowv1alpha1.DefaultServerImage {
			t.Fatalf("expected default image %q, got %q", mlflowv1alpha1.DefaultServerImage, minimal.Spec.Image)
		}
		if minimal.Spec.Port != mlflowv1alpha1.DefaultServerPort {
			t.Fatalf("expected default port 5000, got %d", minimal.Spec.Port)
		}
		if minimal.Spec.BackendStore.Type != mlflowv1alpha1.BackendStoreTypeSQLite {
			t.Fatalf("expected default backendStore.type=sqlite, got %q", minimal.Spec.BackendStore.Type)
		}
		if minimal.Spec.ArtifactStore.Type != mlflowv1alpha1.ArtifactStoreTypeLocal {
			t.Fatalf("expected default artifactStore.type=local, got %q", minimal.Spec.ArtifactStore.Type)
		}

		one := intstr.FromInt32(1)
		np := int32(30123)
		invalidCases := []struct {
			name string
			obj  *mlflowv1alpha1.MLflowServer
		}{
			{
				name: "plaintext password in extraEnv",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-env", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						ExtraEnv: []mlflowv1alpha1.EnvVar{{Name: "DB_PASSWORD", Value: "secret123"}},
					},
				},
			},
			{
				name: "embedded credentials in host",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-host", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						BackendStore: mlflowv1alpha1.BackendStoreSpec{
							Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
							Host:                 "user:pass@postgres",
							Database:             "mlflow",
							CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "s"},
						},
					},
				},
			},
			{
				name: "postgresql without credentialsSecretRef",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-pg", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						BackendStore: mlflowv1alpha1.BackendStoreSpec{
							Type:     mlflowv1alpha1.BackendStoreTypePostgreSQL,
							Host:     "postgres",
							Database: "mlflow",
						},
					},
				},
			},
			{
				name: "reserved primary container name",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-ctr", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						ExtraContainers: []mlflowv1alpha1.SidecarContainerSpec{{Name: "mlflow", Image: "busybox"}},
					},
				},
			},
			{
				name: "duplicate container names across init and extra",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-dup-ctr", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						InitContainers:  []mlflowv1alpha1.SidecarContainerSpec{{Name: "side", Image: "busybox"}},
						ExtraContainers: []mlflowv1alpha1.SidecarContainerSpec{{Name: "side", Image: "busybox"}},
					},
				},
			},
			{
				name: "recreate with maxUnavailable",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-recreate", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						RolloutStrategy: mlflowv1alpha1.RolloutStrategySpec{
							Type:           mlflowv1alpha1.RolloutStrategyRecreate,
							MaxUnavailable: &one,
						},
					},
				},
			},
			{
				name: "PDB with both minAvailable and maxUnavailable",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-pdb", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						PodDisruptionBudget: &mlflowv1alpha1.PodDisruptionBudgetSpec{
							Enabled:        true,
							MinAvailable:   &one,
							MaxUnavailable: &one,
						},
					},
				},
			},
			{
				name: "ClusterIP with nodePort",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-svc", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						Service: &mlflowv1alpha1.ServiceSpec{
							Type:     corev1.ServiceTypeClusterIP,
							NodePort: &np,
						},
					},
				},
			},
			{
				name: "reserved podLabel key",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-label", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						PodLabels: map[string]string{"app.kubernetes.io/managed-by": "other"},
					},
				},
			},
			{
				name: "extraArgs overriding backend-store-uri",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-args", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						ExtraArgs: []string{"--backend-store-uri=sqlite:///tmp/x.db"},
					},
				},
			},
			{
				name: "extraArgs overriding port via short flag -p",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-short-arg", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						ExtraArgs: []string{"-p", "9999"},
					},
				},
			},
			{
				name: "modelServing enabled with service disabled",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-ms-nosvc", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						Service:      &mlflowv1alpha1.ServiceSpec{Enabled: new(bool)},
						ModelServing: &mlflowv1alpha1.ModelServingSpec{Enabled: true},
					},
				},
			},
			{
				name: "trackingAuthSecretRef with no key specified",
				obj: &mlflowv1alpha1.MLflowServer{
					ObjectMeta: metav1.ObjectMeta{Name: "bad-auth-empty", Namespace: "default"},
					Spec: mlflowv1alpha1.MLflowServerSpec{
						Auth: &mlflowv1alpha1.ServerAuthSpec{
							TrackingAuthSecretRef: &mlflowv1alpha1.TrackingAuthSecretRef{Name: "auth-sec"},
						},
					},
				},
			},
		}

		for _, tc := range invalidCases {
			t.Run(tc.name, func(t *testing.T) {
				if err := k8sClient.Create(ctx, tc.obj); err == nil {
					_ = k8sClient.Delete(ctx, tc.obj)
					t.Fatalf("expected API server CEL validation to reject %q, but create succeeded", tc.name)
				}
			})
		}
	})

	// 2. Start real manager with uncached Secrets + metadata-only Secret watch + TransformStripManagedFields.
	mgr, err := ctrl.NewManager(cfg, ctrl.Options{
		Scheme:  scheme,
		Metrics: metricsserver.Options{BindAddress: "0"},
		Cache: cache.Options{
			DefaultTransform: cache.TransformStripManagedFields(),
		},
		Client: client.Options{
			Cache: &client.CacheOptions{
				DisableFor: []client.Object{&corev1.Secret{}},
			},
		},
	})
	if err != nil {
		t.Fatalf("create manager: %v", err)
	}

	reconciler := &MLflowServerReconciler{
		Client:                  mgr.GetClient(),
		APIReader:               mgr.GetAPIReader(),
		Scheme:                  mgr.GetScheme(),
		Recorder:                mgr.GetEventRecorder("mlflow-operator-envtest"),
		MaxConcurrentReconciles: 2,
	}
	if err := reconciler.SetupWithManager(mgr); err != nil {
		t.Fatalf("setup controller: %v", err)
	}

	mgrDone := make(chan error, 1)
	go func() {
		mgrDone <- mgr.Start(ctx)
	}()
	defer func() {
		cancel()
		if err := <-mgrDone; err != nil {
			t.Errorf("manager exited with error: %v", err)
		}
	}()

	if !mgr.GetCache().WaitForCacheSync(ctx) {
		t.Fatal("cache failed to sync")
	}

	// 3. Full controller reconciliation, Secret rotation, Secret GC, and /scale subresource.
	t.Run("controller reconciliation, secret rotation, and scale subresource", func(t *testing.T) {
		ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "envtest-ml"}}
		if err := k8sClient.Create(ctx, ns); err != nil {
			t.Fatalf("create namespace: %v", err)
		}

		dbSecret := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "pg-creds", Namespace: ns.Name},
			StringData: map[string]string{"username": "mlflow", "password": "password-v1"},
		}
		if err := k8sClient.Create(ctx, dbSecret); err != nil {
			t.Fatalf("create pg-creds Secret: %v", err)
		}

		replicas := int32(1)
		fsg := int64(2000)
		server := &mlflowv1alpha1.MLflowServer{
			ObjectMeta: metav1.ObjectMeta{Name: "prod-mlflow", Namespace: ns.Name},
			Spec: mlflowv1alpha1.MLflowServerSpec{
				Replicas: &replicas,
				BackendStore: mlflowv1alpha1.BackendStoreSpec{
					Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
					Host:                 "postgres.envtest-ml.svc.cluster.local",
					Database:             "mlflow",
					CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "pg-creds"},
				},
				PodSecurityContext: &corev1.PodSecurityContext{
					FSGroup: &fsg,
				},
				PodDisruptionBudget: &mlflowv1alpha1.PodDisruptionBudgetSpec{
					Enabled: true,
				},
			},
		}
		if err := k8sClient.Create(ctx, server); err != nil {
			t.Fatalf("create MLflowServer: %v", err)
		}

		var (
			firstConfigHash string
			firstPod        corev1.Pod
		)

		waitEventually(t, 15*time.Second, func() bool {
			var cur mlflowv1alpha1.MLflowServer
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: server.Name}, &cur); err != nil {
				return false
			}
			var pods corev1.PodList
			if err := k8sClient.List(ctx, &pods, client.InNamespace(ns.Name), client.MatchingLabels(ServerSelectorLabels(server.Name))); err != nil {
				return false
			}
			var svc corev1.Service
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: server.Name}, &svc); err != nil {
				return false
			}
			var pdb policyv1.PodDisruptionBudget
			if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: server.Name}, &pdb); err != nil {
				return false
			}
			if len(pods.Items) == 1 && cur.Status.ConfigHash != "" && cur.Status.Selector != "" {
				firstConfigHash = cur.Status.ConfigHash
				firstPod = pods.Items[0]
				return true
			}
			return false
		}, "waiting for initial Pod, Service, PDB, and status")

		// Verify mounted secret file mode is 0440 because fsGroup was set, AND hardening defaults preserved.
		if firstPod.Spec.Volumes[0].Secret.DefaultMode == nil || *firstPod.Spec.Volumes[0].Secret.DefaultMode != config.SecretModeFSGroup {
			t.Fatalf("expected 0440 Secret mode with fsGroup, got %v", firstPod.Spec.Volumes[0].Secret.DefaultMode)
		}
		if firstPod.Spec.SecurityContext == nil || firstPod.Spec.SecurityContext.RunAsNonRoot == nil || !*firstPod.Spec.SecurityContext.RunAsNonRoot {
			t.Fatalf("expected RunAsNonRoot=true preserved alongside fsGroup, got %+v", firstPod.Spec.SecurityContext)
		}

		// Mark initial pod Ready so status transitions to Running.
		markPodReady(ctx, t, k8sClient, &firstPod)
		waitEventually(t, 10*time.Second, func() bool {
			var cur mlflowv1alpha1.MLflowServer
			_ = k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: server.Name}, &cur)
			return cur.Status.Phase == mlflowv1alpha1.PhaseRunning &&
				meta.IsStatusConditionTrue(cur.Status.Conditions, mlflowv1alpha1.ConditionReady)
		}, "waiting for Running phase and Ready=True")

		// Exercise /scale subresource directly against kube-apiserver.
		disc, err := discovery.NewDiscoveryClientForConfig(cfg)
		if err != nil {
			t.Fatalf("discovery client: %v", err)
		}
		gr, err := restmapper.GetAPIGroupResources(disc)
		if err != nil {
			t.Fatalf("group resources: %v", err)
		}
		mapper := restmapper.NewDiscoveryRESTMapper(gr)
		scaleKindResolver := scale.NewDiscoveryScaleKindResolver(disc)
		scaleClient, err := scale.NewForConfig(cfg, mapper, dynamic.LegacyAPIPathResolverFunc, scaleKindResolver)
		if err != nil {
			t.Fatalf("scale client: %v", err)
		}

		gvr := mlflowv1alpha1.GroupVersion.WithResource("mlflowservers").GroupResource()
		sc, err := scaleClient.Scales(ns.Name).Get(ctx, gvr, server.Name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("GET /scale: %v", err)
		}
		if sc.Spec.Replicas != 1 || sc.Status.Selector == "" {
			t.Fatalf("unexpected scale response: %+v", sc)
		}
		sc.Spec.Replicas = 2
		if _, err := scaleClient.Scales(ns.Name).Update(ctx, gvr, sc, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("UPDATE /scale to 2: %v", err)
		}
		waitEventually(t, 10*time.Second, func() bool {
			var pods corev1.PodList
			_ = k8sClient.List(ctx, &pods, client.InNamespace(ns.Name), client.MatchingLabels(ServerSelectorLabels(server.Name)))
			return len(pods.Items) == 2
		}, "waiting for scale to 2 pods via /scale subresource")
		_ = autoscalingv1.Scale{}

		// Rotate referenced PostgreSQL Secret -> metadata-only watch must trigger new ConfigHash & rollout!
		var liveSec corev1.Secret
		if err := k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: "pg-creds"}, &liveSec); err != nil {
			t.Fatalf("get pg-creds: %v", err)
		}
		liveSec.Data["password"] = []byte("password-v2-rotated")
		if err := k8sClient.Update(ctx, &liveSec); err != nil {
			t.Fatalf("rotate pg-creds: %v", err)
		}

		waitEventually(t, 15*time.Second, func() bool {
			var cur mlflowv1alpha1.MLflowServer
			_ = k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: server.Name}, &cur)
			return cur.Status.ConfigHash != "" && cur.Status.ConfigHash != firstConfigHash
		}, "waiting for Secret rotation to update ConfigHash automatically")

		// Verify controller halts retry loop cleanly on permanent plaintext secret in spec.config.
		badCfgServer := &mlflowv1alpha1.MLflowServer{
			ObjectMeta: metav1.ObjectMeta{Name: "bad-config-secret", Namespace: ns.Name},
			Spec: mlflowv1alpha1.MLflowServerSpec{
				Config: &apiextensionsv1.JSON{Raw: []byte(`{"auth":{"apiKey":"plaintext-leak"}}`)},
			},
		}
		if err := k8sClient.Create(ctx, badCfgServer); err != nil {
			t.Fatalf("create bad-config-secret CR: %v", err)
		}
		waitEventually(t, 10*time.Second, func() bool {
			var cur mlflowv1alpha1.MLflowServer
			_ = k8sClient.Get(ctx, types.NamespacedName{Namespace: ns.Name, Name: badCfgServer.Name}, &cur)
			return cur.Status.Phase == mlflowv1alpha1.PhaseFailed &&
				meta.IsStatusConditionTrue(cur.Status.Conditions, mlflowv1alpha1.ConditionDegraded)
		}, "waiting for controller to mark plaintext spec.config Failed/Degraded")
		_ = appsv1.Deployment{}
	})
}

func markPodReady(ctx context.Context, t *testing.T, c client.Client, pod *corev1.Pod) {
	t.Helper()
	var live corev1.Pod
	if err := c.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: pod.Name}, &live); err != nil {
		t.Fatalf("get pod for ready update: %v", err)
	}
	live.Status.Phase = corev1.PodRunning
	live.Status.Conditions = []corev1.PodCondition{
		{
			Type:               corev1.PodReady,
			Status:             corev1.ConditionTrue,
			LastTransitionTime: metav1.Now(),
		},
	}
	if err := c.Status().Update(ctx, &live); err != nil {
		t.Fatalf("update pod status to Ready: %v", err)
	}
}

func waitEventually(t *testing.T, timeout time.Duration, fn func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if fn() {
			return
		}
		time.Sleep(150 * time.Millisecond)
	}
	t.Fatalf("timed out after %s: %s", timeout, msg)
}
