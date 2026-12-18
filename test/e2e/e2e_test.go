//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/scale"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/config"
	"github.com/Trendyol/mlflow-operator/internal/controller"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

const (
	defaultOperatorImage = "mlflow-operator:e2e"
	defaultAppImage      = "mlflow-e2e-app:e2e"
	defaultPostgresImage = "postgres:19-alpine"
	defaultKindCluster   = "mlflow-operator-e2e-local"
)

type e2eEnv struct {
	t           *testing.T
	ctx         context.Context
	restCfg     *rest.Config
	k8sClient   client.Client
	clientset   *kubernetes.Clientset
	scaleClient scale.ScalesGetter
	kubeconfig  string
	appImage    string
	pgImage     string
	namespace   string
}

func TestMLflowOperatorE2E(t *testing.T) {
	ctrl.SetLogger(logr.Discard())
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()

	env := setupE2EEnvironment(ctx, t)

	t.Log("Phase 1/9: Verifying CEL admission guardrails on live Kubernetes API server")
	phaseCELGuardrails(env)

	t.Log("Phase 2/9: Deploying PostgreSQL and MLflowServer with Secret refs, Service, and PDB")
	deployPostgres(env)
	crName := "mlflow-e2e"
	initialCfgHash := phaseDeployMLflowServer(env, crName)

	t.Log("Phase 3/9: Verifying /scale subresource (1 -> 2 -> 0 -> 2)")
	phaseScaleSubresource(env, crName)

	t.Log("Phase 4/9: Verifying RollingUpdate with maxUnavailable=1, minReadySeconds soak gating, and Secret GC")
	afterRolloutHash := phaseRollingUpdateAndSecretGC(env, crName, initialCfgHash)

	t.Log("Phase 5/9: Verifying live PostgreSQL password + Secret rotation triggers automatic rollout")
	phaseSecretRotation(env, crName, afterRolloutHash)

	t.Log("Phase 6/9: Verifying crash recovery and Recreate rollout strategy")
	phaseCrashRecoveryAndRecreate(env, crName)

	t.Log("Phase 7/9: Verifying Pod extensibility (initContainers, extraContainers, secretEnv, Prometheus toggle)")
	phasePodExtensibilityAndMetricsToggle(env, crName)

	t.Log("Phase 8/9: Verifying Model Serving auto-sync, tag overrides, description write-back, and pruning")
	phaseModelServing(env, crName)

	t.Log("Phase 9/9: Deleting MLflowServer and verifying full owner-reference garbage collection")
	phaseCleanupVerification(env, crName)
}

func setupE2EEnvironment(ctx context.Context, t *testing.T) *e2eEnv {
	t.Helper()

	operatorImage := envOrDefault("OPERATOR_IMAGE", defaultOperatorImage)
	appImage := envOrDefault("MLFLOW_TEST_APP_IMAGE", defaultAppImage)
	pgImage := envOrDefault("POSTGRES_IMAGE", defaultPostgresImage)
	skipDeploy := strings.EqualFold(os.Getenv("E2E_SKIP_DEPLOY"), "true")
	kubeconfig := os.Getenv("KUBECONFIG")

	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}

	if !skipDeploy {
		if kubeconfig == "" {
			if _, err := exec.LookPath("kind"); err != nil {
				if strings.EqualFold(os.Getenv("E2E_REQUIRE_CLUSTER"), "true") {
					t.Fatalf("kind binary required when E2E_REQUIRE_CLUSTER=true: %v", err)
				}
				t.Skip("kind not found in PATH and KUBECONFIG not set; skipping KinD E2E")
			}

			clusterName := envOrDefault("KIND_CLUSTER_NAME", defaultKindCluster)
			kubeconfig = filepath.Join(t.TempDir(), "kind-kubeconfig")

			t.Logf("Creating ephemeral KinD cluster %q", clusterName)
			runCmd(t, repoRoot, "kind", "create", "cluster", "--name", clusterName, "--kubeconfig", kubeconfig, "--wait", "120s")
			t.Cleanup(func() {
				t.Logf("Deleting ephemeral KinD cluster %q", clusterName)
				_ = exec.Command("kind", "delete", "cluster", "--name", clusterName).Run()
			})

			t.Log("Building and loading operator and E2E MLflow app images into KinD")
			runCmd(t, repoRoot, "docker", "build", "-t", operatorImage, ".")
			runCmd(t, repoRoot, "docker", "build", "-t", appImage, filepath.Join("test", "e2e", "mlflow-app"))
			runCmd(t, repoRoot, "kind", "load", "docker-image", operatorImage, "--name", clusterName)
			runCmd(t, repoRoot, "kind", "load", "docker-image", appImage, "--name", clusterName)
		}

		t.Log("Deploying operator into cluster via make build-installer + server-side apply")
		runCmd(t, repoRoot, "make", "build-installer", "IMG="+operatorImage)
		runCmd(t, repoRoot, "kubectl", "--kubeconfig", kubeconfig, "apply", "--server-side", "-f", filepath.Join("dist", "install.yaml"))
		runCmd(t, repoRoot, "kubectl", "--kubeconfig", kubeconfig, "-n", "mlflow-operator-system",
			"rollout", "status", "deployment/mlflow-operator-controller-manager", "--timeout=2m")
	}

	restCfg, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
	if err != nil {
		t.Fatalf("build kubeconfig rest.Config: %v", err)
	}

	scheme := runtime.NewScheme()
	_ = clientgoscheme.AddToScheme(scheme)
	_ = mlflowv1alpha1.AddToScheme(scheme)

	k8sClient, err := client.New(restCfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatalf("create controller-runtime client: %v", err)
	}

	clientset, err := kubernetes.NewForConfig(restCfg)
	if err != nil {
		t.Fatalf("create kubernetes clientset: %v", err)
	}

	disc, err := discovery.NewDiscoveryClientForConfig(restCfg)
	if err != nil {
		t.Fatalf("create discovery client: %v", err)
	}
	gr, err := restmapper.GetAPIGroupResources(disc)
	if err != nil {
		t.Fatalf("get api group resources: %v", err)
	}
	mapper := restmapper.NewDiscoveryRESTMapper(gr)
	scaleKindResolver := scale.NewDiscoveryScaleKindResolver(disc)
	scaleClient, err := scale.NewForConfig(restCfg, mapper, dynamic.LegacyAPIPathResolverFunc, scaleKindResolver)
	if err != nil {
		t.Fatalf("create scale client: %v", err)
	}

	nsName := fmt.Sprintf("mlflow-e2e-%d", time.Now().Unix()%100000)
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: nsName}}
	if err := k8sClient.Create(ctx, ns); err != nil {
		t.Fatalf("create test namespace %s: %v", nsName, err)
	}
	t.Cleanup(func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = k8sClient.Delete(cleanupCtx, ns)
	})

	return &e2eEnv{
		t:           t,
		ctx:         ctx,
		restCfg:     restCfg,
		k8sClient:   k8sClient,
		clientset:   clientset,
		scaleClient: scaleClient,
		kubeconfig:  kubeconfig,
		appImage:    appImage,
		pgImage:     pgImage,
		namespace:   nsName,
	}
}

func phaseCELGuardrails(env *e2eEnv) {
	one := intstr.FromInt32(1)
	badObjects := []struct {
		name string
		obj  *mlflowv1alpha1.MLflowServer
	}{
		{
			name: "plaintext password in extraEnv",
			obj: &mlflowv1alpha1.MLflowServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-bad-env", Namespace: env.namespace},
				Spec: mlflowv1alpha1.MLflowServerSpec{
					ExtraEnv: []mlflowv1alpha1.EnvVar{{Name: "DB_PASSWORD", Value: "plain"}},
				},
			},
		},
		{
			name: "embedded credential in host",
			obj: &mlflowv1alpha1.MLflowServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-bad-host", Namespace: env.namespace},
				Spec: mlflowv1alpha1.MLflowServerSpec{
					BackendStore: mlflowv1alpha1.BackendStoreSpec{
						Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
						Host:                 "user:pass@postgres",
						Database:             "mlflow",
						CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "pg"},
					},
				},
			},
		},
		{
			name: "reserved primary container name",
			obj: &mlflowv1alpha1.MLflowServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-bad-ctr", Namespace: env.namespace},
				Spec: mlflowv1alpha1.MLflowServerSpec{
					ExtraContainers: []mlflowv1alpha1.SidecarContainerSpec{{Name: "mlflow", Image: env.appImage}},
				},
			},
		},
		{
			name: "conflicting PDB minAvailable and maxUnavailable",
			obj: &mlflowv1alpha1.MLflowServer{
				ObjectMeta: metav1.ObjectMeta{Name: "cel-bad-pdb", Namespace: env.namespace},
				Spec: mlflowv1alpha1.MLflowServerSpec{
					PodDisruptionBudget: &mlflowv1alpha1.PodDisruptionBudgetSpec{
						Enabled:        true,
						MinAvailable:   &one,
						MaxUnavailable: &one,
					},
				},
			},
		},
	}

	for _, tc := range badObjects {
		if err := env.k8sClient.Create(env.ctx, tc.obj); err == nil {
			_ = env.k8sClient.Delete(env.ctx, tc.obj)
			env.t.Fatalf("expected live apiserver CEL to reject %q", tc.name)
		}
	}

	// Verify controller catches plaintext secret nested inside schemaless spec.config and halts cleanly.
	badCfg := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "controller-bad-config", Namespace: env.namespace},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			Config: &apiextensionsv1.JSON{Raw: []byte(`{"plugin":{"clientSecret":"leaked"}}`)},
		},
	}
	if err := env.k8sClient.Create(env.ctx, badCfg); err != nil {
		env.t.Fatalf("create controller-bad-config: %v", err)
	}
	waitFor(env.t, 30*time.Second, func() bool {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: badCfg.Name}, &cur); err != nil {
			return false
		}
		return cur.Status.Phase == mlflowv1alpha1.PhaseFailed &&
			meta.IsStatusConditionTrue(cur.Status.Conditions, mlflowv1alpha1.ConditionDegraded)
	}, "waiting for controller to reject plaintext secret in spec.config")
	_ = env.k8sClient.Delete(env.ctx, badCfg)
}

func deployPostgres(env *e2eEnv) {
	replicas := int32(1)
	pgDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: env.namespace},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app": "postgres"}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{"app": "postgres"}},
				Spec: corev1.PodSpec{
					Containers: []corev1.Container{
						{
							Name:            "postgres",
							Image:           env.pgImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports:           []corev1.ContainerPort{{ContainerPort: 5432}},
							Env: []corev1.EnvVar{
								{Name: "POSTGRES_USER", Value: "mlflow"},
								{Name: "POSTGRES_PASSWORD", Value: "initial-pg-pass"},
								{Name: "POSTGRES_DB", Value: "mlflow"},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									Exec: &corev1.ExecAction{Command: []string{"pg_isready", "-U", "mlflow", "-d", "mlflow"}},
								},
								InitialDelaySeconds: 2,
								PeriodSeconds:       2,
							},
						},
					},
				},
			},
		},
	}
	if err := env.k8sClient.Create(env.ctx, pgDep); err != nil {
		env.t.Fatalf("create postgres Deployment: %v", err)
	}

	pgSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "postgres", Namespace: env.namespace},
		Spec: corev1.ServiceSpec{
			Selector: map[string]string{"app": "postgres"},
			Ports:    []corev1.ServicePort{{Port: 5432, TargetPort: intstr.FromInt32(5432)}},
		},
	}
	if err := env.k8sClient.Create(env.ctx, pgSvc); err != nil {
		env.t.Fatalf("create postgres Service: %v", err)
	}

	waitFor(env.t, 90*time.Second, func() bool {
		var dep appsv1.Deployment
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: "postgres"}, &dep); err != nil {
			return false
		}
		return dep.Status.ReadyReplicas == 1
	}, "waiting for PostgreSQL Deployment to become Ready")
}

func phaseDeployMLflowServer(env *e2eEnv, crName string) string {
	dbSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "pg-credentials", Namespace: env.namespace},
		StringData: map[string]string{
			"username": "mlflow",
			"password": "initial-pg-pass",
		},
	}
	if err := env.k8sClient.Create(env.ctx, dbSecret); err != nil {
		env.t.Fatalf("create pg-credentials Secret: %v", err)
	}

	extraSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "custom-app-secret", Namespace: env.namespace},
		StringData: map[string]string{"token": "custom-secret-v1"},
	}
	if err := env.k8sClient.Create(env.ctx, extraSec); err != nil {
		env.t.Fatalf("create custom-app-secret: %v", err)
	}

	replicas := int32(1)
	maxUnavail := intstr.FromInt32(1)
	cr := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: env.namespace},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			Replicas:        &replicas,
			Image:           env.appImage,
			ImagePullPolicy: corev1.PullIfNotPresent,
			Port:            5000,
			Workers:         2,
			BackendStore: mlflowv1alpha1.BackendStoreSpec{
				Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
				Host:                 "postgres." + env.namespace + ".svc.cluster.local",
				Port:                 5432,
				Database:             "mlflow",
				QueryParams:          map[string]string{"sslmode": "disable"},
				CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "pg-credentials"},
			},
			ArtifactStore: mlflowv1alpha1.ArtifactStoreSpec{
				Type: mlflowv1alpha1.ArtifactStoreTypeLocal,
			},
			Config: &apiextensionsv1.JSON{Raw: []byte(`{"tier":"e2e","revision":1}`)},
			RolloutStrategy: mlflowv1alpha1.RolloutStrategySpec{
				Type:            mlflowv1alpha1.RolloutStrategyRollingUpdate,
				MaxUnavailable:  &maxUnavail,
				MinReadySeconds: 3,
			},
			PodDisruptionBudget: &mlflowv1alpha1.PodDisruptionBudgetSpec{
				Enabled:        true,
				MaxUnavailable: &maxUnavail,
			},
			Probes: &mlflowv1alpha1.ProbesSpec{
				Readiness: &mlflowv1alpha1.ProbeSpec{InitialDelaySeconds: 1, PeriodSeconds: 2},
				Liveness:  &mlflowv1alpha1.ProbeSpec{InitialDelaySeconds: 2, PeriodSeconds: 5},
			},
		},
	}
	if err := env.k8sClient.Create(env.ctx, cr); err != nil {
		env.t.Fatalf("create MLflowServer: %v", err)
	}

	var observed mlflowv1alpha1.MLflowServer
	waitFor(env.t, 90*time.Second, func() bool {
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &observed); err != nil {
			return false
		}
		return observed.Status.Phase == mlflowv1alpha1.PhaseRunning &&
			observed.Status.ReadyReplicas == 1 &&
			observed.Status.AvailableReplicas == 1 &&
			meta.IsStatusConditionTrue(observed.Status.Conditions, mlflowv1alpha1.ConditionReady)
	}, "waiting for MLflowServer to reach Running/Ready")

	// Verify immutable config Secret exists and Service + PDB exist.
	cfgSec := &corev1.Secret{}
	if err := env.k8sClient.Get(env.ctx, types.NamespacedName{
		Namespace: env.namespace,
		Name:      config.ConfigSecretName(crName, observed.Status.ConfigHash),
	}, cfgSec); err != nil {
		env.t.Fatalf("expected immutable config Secret: %v", err)
	}
	if cfgSec.Immutable == nil || !*cfgSec.Immutable {
		env.t.Fatal("expected config Secret to be immutable")
	}

	var pdb policyv1.PodDisruptionBudget
	if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &pdb); err != nil {
		env.t.Fatalf("expected managed PDB: %v", err)
	}

	// Verify live HTTP /health through Kubernetes Service proxy.
	body := env.proxyGet(crName, "5000", "/health", nil)
	if strings.TrimSpace(string(body)) != "OK" {
		env.t.Fatalf("unexpected /health response: %q", string(body))
	}

	return observed.Status.ConfigHash
}

func phaseScaleSubresource(env *e2eEnv, crName string) {
	gvr := mlflowv1alpha1.GroupVersion.WithResource("mlflowservers").GroupResource()

	scaleTo := func(target int32, expectedPhase mlflowv1alpha1.MLflowServerPhase) {
		sc, err := env.scaleClient.Scales(env.namespace).Get(env.ctx, gvr, crName, metav1.GetOptions{})
		if err != nil {
			env.t.Fatalf("GET /scale: %v", err)
		}
		sc.Spec.Replicas = target
		if _, err := env.scaleClient.Scales(env.namespace).Update(env.ctx, gvr, sc, metav1.UpdateOptions{}); err != nil {
			env.t.Fatalf("UPDATE /scale to %d: %v", target, err)
		}
		waitFor(env.t, 90*time.Second, func() bool {
			var cur mlflowv1alpha1.MLflowServer
			if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
				return false
			}
			return cur.Status.Phase == expectedPhase &&
				cur.Status.Replicas == target &&
				cur.Status.ReadyReplicas == target &&
				cur.Status.AvailableReplicas == target
		}, fmt.Sprintf("waiting for scale to %d (%s)", target, expectedPhase))
	}

	scaleTo(2, mlflowv1alpha1.PhaseRunning)
	scaleTo(0, mlflowv1alpha1.PhaseScaledToZero)
	scaleTo(2, mlflowv1alpha1.PhaseRunning)
}

func phaseRollingUpdateAndSecretGC(env *e2eEnv, crName, oldCfgHash string) string {
	oldSecretName := config.ConfigSecretName(crName, oldCfgHash)

	updateCR(env, crName, func(cr *mlflowv1alpha1.MLflowServer) {
		cr.Spec.Config = &apiextensionsv1.JSON{Raw: []byte(`{"tier":"e2e","revision":2}`)}
	})

	var newCfgHash string
	waitFor(env.t, 90*time.Second, func() bool {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
			return false
		}
		if cur.Status.ConfigHash != "" && cur.Status.ConfigHash != oldCfgHash &&
			cur.Status.Phase == mlflowv1alpha1.PhaseRunning &&
			cur.Status.UpdatedReplicas == 2 &&
			cur.Status.AvailableReplicas == 2 {
			newCfgHash = cur.Status.ConfigHash
			return true
		}
		return false
	}, "waiting for RollingUpdate with minReadySeconds soak to complete")

	// Verify old immutable config Secret was garbage-collected.
	waitFor(env.t, 30*time.Second, func() bool {
		var sec corev1.Secret
		err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: oldSecretName}, &sec)
		return apierrors.IsNotFound(err)
	}, "waiting for stale immutable config Secret garbage collection")

	return newCfgHash
}

func phaseSecretRotation(env *e2eEnv, crName, prevCfgHash string) {
	beforeInfo := env.getServerInfo(crName, "")

	// Rotate password inside real PostgreSQL first, then update the Kubernetes Secret.
	pgPodName := env.findPodName("app=postgres")
	runCmd(env.t, ".", "kubectl", "--kubeconfig", env.kubeconfig, "-n", env.namespace,
		"exec", pgPodName, "--", "psql", "-U", "mlflow", "-d", "mlflow",
		"-c", "ALTER USER mlflow WITH PASSWORD 'rotated-pg-pass-v2';")

	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var sec corev1.Secret
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: "pg-credentials"}, &sec); err != nil {
			return err
		}
		sec.Data["password"] = []byte("rotated-pg-pass-v2")
		return env.k8sClient.Update(env.ctx, &sec)
	}); err != nil {
		env.t.Fatalf("rotate pg-credentials Secret: %v", err)
	}

	oldSecretName := config.ConfigSecretName(crName, prevCfgHash)
	waitFor(env.t, 120*time.Second, func() bool {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
			return false
		}
		return cur.Status.ConfigHash != prevCfgHash &&
			cur.Status.Phase == mlflowv1alpha1.PhaseRunning &&
			cur.Status.UpdatedReplicas == 2 &&
			cur.Status.AvailableReplicas == 2
	}, "waiting for automatic rolling update after PostgreSQL Secret rotation")

	waitFor(env.t, 30*time.Second, func() bool {
		var sec corev1.Secret
		err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: oldSecretName}, &sec)
		return apierrors.IsNotFound(err)
	}, "waiting for pre-rotation config Secret GC")

	afterInfo := env.getServerInfo(crName, "")
	if afterInfo["backendURISHA256"] == beforeInfo["backendURISHA256"] {
		env.t.Fatalf("expected pods to observe rotated backend URI hash, still %v", afterInfo["backendURISHA256"])
	}
}

func phaseCrashRecoveryAndRecreate(env *e2eEnv, crName string) {
	// Crash recovery: delete one active pod and verify operator replaces it cleanly.
	var pods corev1.PodList
	if err := env.k8sClient.List(env.ctx, &pods, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName))); err != nil {
		env.t.Fatalf("list pods: %v", err)
	}
	if len(pods.Items) != 2 {
		env.t.Fatalf("expected 2 pods before crash test, got %d", len(pods.Items))
	}
	victim := pods.Items[0].Name
	if err := env.k8sClient.Delete(env.ctx, &pods.Items[0]); err != nil {
		env.t.Fatalf("delete victim pod: %v", err)
	}

	waitFor(env.t, 90*time.Second, func() bool {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
			return false
		}
		var livePods corev1.PodList
		_ = env.k8sClient.List(env.ctx, &livePods, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName)))
		for _, p := range livePods.Items {
			if p.Name == victim {
				return false
			}
		}
		return cur.Status.Phase == mlflowv1alpha1.PhaseRunning && cur.Status.AvailableReplicas == 2
	}, "waiting for crash recovery replacement pod")

	// Recreate rollout strategy test.
	var beforeHash string
	{
		var cur mlflowv1alpha1.MLflowServer
		_ = env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur)
		beforeHash = cur.Status.PodTemplateHash
	}
	updateCR(env, crName, func(cr *mlflowv1alpha1.MLflowServer) {
		cr.Spec.RolloutStrategy = mlflowv1alpha1.RolloutStrategySpec{
			Type:            mlflowv1alpha1.RolloutStrategyRecreate,
			MinReadySeconds: 2,
		}
		cr.Spec.Workers = 3
	})

	waitFor(env.t, 90*time.Second, func() bool {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
			return false
		}
		return cur.Status.PodTemplateHash != beforeHash &&
			cur.Status.Phase == mlflowv1alpha1.PhaseRunning &&
			cur.Status.UpdatedReplicas == 2 &&
			cur.Status.AvailableReplicas == 2
	}, "waiting for Recreate rollout to complete")
}

func phasePodExtensibilityAndMetricsToggle(env *e2eEnv, crName string) {
	maxUnavail := intstr.FromInt32(1)
	updateCR(env, crName, func(cr *mlflowv1alpha1.MLflowServer) {
		cr.Spec.RolloutStrategy = mlflowv1alpha1.RolloutStrategySpec{
			Type:            mlflowv1alpha1.RolloutStrategyRollingUpdate,
			MaxUnavailable:  &maxUnavail,
			MinReadySeconds: 1,
		}
		cr.Spec.PodLabels = map[string]string{"team": "ml-platform"}
		cr.Spec.PodAnnotations = map[string]string{"custom/note": "e2e"}
		cr.Spec.SecretEnv = []mlflowv1alpha1.SecretEnvVar{
			{
				Name:         "CUSTOM_SECRET",
				SecretKeyRef: mlflowv1alpha1.SecretKeyRef{Name: "custom-app-secret", Key: "token"},
			},
		}
		cr.Spec.Metrics = &mlflowv1alpha1.MetricsSpec{
			Enabled: true,
			Port:    5000,
			Path:    "/metrics",
		}
		nonRootUID := int64(65532)
		cr.Spec.InitContainers = []mlflowv1alpha1.SidecarContainerSpec{
			{
				Name:            "init-check",
				Image:           env.pgImage,
				Command:         []string{"sh", "-c", "echo init-ok"},
				SecurityContext: &corev1.SecurityContext{RunAsUser: &nonRootUID},
			},
		}
		cr.Spec.ExtraContainers = []mlflowv1alpha1.SidecarContainerSpec{
			{
				Name:            "sidecar-sleeper",
				Image:           env.pgImage,
				Command:         []string{"sh", "-c", "trap 'exit 0' TERM; while true; do sleep 1; done"},
				SecurityContext: &corev1.SecurityContext{RunAsUser: &nonRootUID},
			},
		}
	})

	waitFor(env.t, 90*time.Second, func() bool {
		var pods corev1.PodList
		_ = env.k8sClient.List(env.ctx, &pods, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName)))
		if len(pods.Items) != 2 {
			return false
		}
		for i := range pods.Items {
			p := &pods.Items[i]
			if !controller.IsPodReady(p) {
				return false
			}
			if p.Labels["team"] != "ml-platform" ||
				p.Annotations[controller.AnnotationPromScrape] != "true" ||
				len(p.Spec.InitContainers) != 1 ||
				len(p.Spec.Containers) != 2 {
				return false
			}
		}
		return true
	}, "waiting for extensible pods with initContainer, sidecar, secretEnv, and prometheus annotations")

	// Verify CUSTOM_SECRET was injected properly.
	info := env.getServerInfo(crName, "")
	if info["customSecretHash"] == "" {
		env.t.Fatal("expected CUSTOM_SECRET env var injected from Secret")
	}

	// Toggle metrics off -> verify prometheus.io/* annotations are cleanly removed.
	updateCR(env, crName, func(cr *mlflowv1alpha1.MLflowServer) {
		cr.Spec.Metrics.Enabled = false
	})

	waitFor(env.t, 90*time.Second, func() bool {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
			return false
		}
		if cur.Status.Phase != mlflowv1alpha1.PhaseRunning || cur.Status.UpdatedReplicas != 2 {
			return false
		}
		var pods corev1.PodList
		_ = env.k8sClient.List(env.ctx, &pods, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName)))
		if len(pods.Items) != 2 {
			return false
		}
		for i := range pods.Items {
			if _, exists := pods.Items[i].Annotations[controller.AnnotationPromScrape]; exists {
				return false
			}
		}
		return true
	}, "waiting for prometheus.io/* annotations to be removed on metrics toggle-off")
}

func phaseModelServing(env *e2eEnv, crName string) {
	// Register a Production model with operator resource tags in MLflow.
	regBody, _ := json.Marshal(map[string]any{
		"name":    "Fraud_Detector.V1",
		"version": "1",
		"stage":   "Production",
		"tags": []map[string]string{
			{"key": "mlflowOperator-cpuRequest", "value": "50m"},
			{"key": "mlflowOperator-memoryLimit", "value": "128Mi"},
		},
	})
	env.proxyPost(crName, "5000", "/test/models", regBody)

	// Enable modelServing on the CR with fast 5s sync period and description write-back.
	updateCR(env, crName, func(cr *mlflowv1alpha1.MLflowServer) {
		replicas := int32(1)
		cr.Spec.ModelServing = &mlflowv1alpha1.ModelServingSpec{
			Enabled:                true,
			SyncPeriodSeconds:      5,
			Image:                  env.appImage,
			ImagePullPolicy:        corev1.PullIfNotPresent,
			EnvManager:             "local",
			Port:                   5001,
			Replicas:               &replicas,
			Stages:                 []string{"Production"},
			UpdateModelDescription: true,
			DefaultResources: corev1.ResourceRequirements{
				Requests: corev1.ResourceList{corev1.ResourceMemory: resource.MustParse("64Mi")},
			},
			Probes: &mlflowv1alpha1.ProbesSpec{
				Readiness: &mlflowv1alpha1.ProbeSpec{InitialDelaySeconds: 1, PeriodSeconds: 2},
				Liveness:  &mlflowv1alpha1.ProbeSpec{InitialDelaySeconds: 2, PeriodSeconds: 5},
			},
		}
	})

	expectedDepName := mlflow.SanitizeModelDeploymentName(crName, "Fraud_Detector.V1", "1")
	waitFor(env.t, 90*time.Second, func() bool {
		var dep appsv1.Deployment
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: expectedDepName}, &dep); err != nil {
			return false
		}
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: crName}, &cur); err != nil {
			return false
		}
		return dep.Status.ReadyReplicas == 1 &&
			cur.Status.ActiveModelsCount == 1 &&
			meta.IsStatusConditionTrue(cur.Status.Conditions, mlflowv1alpha1.ConditionModelSyncReady)
	}, "waiting for synced model Deployment & Service to become Ready")

	// Verify model container applied tag resource overrides and serves /invocations.
	var modelDep appsv1.Deployment
	if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: expectedDepName}, &modelDep); err != nil {
		env.t.Fatalf("get model deployment: %v", err)
	}
	if got := modelDep.Spec.Template.Spec.Containers[0].Resources.Requests.Cpu().String(); got != "50m" {
		env.t.Fatalf("expected model CPU request 50m from tag, got %s", got)
	}
	if got := modelDep.Spec.Template.Spec.Containers[0].Resources.Limits.Memory().String(); got != "128Mi" {
		env.t.Fatalf("expected model memory limit 128Mi from tag, got %s", got)
	}

	invResp := env.proxyPost(expectedDepName, "5001", "/invocations", []byte(`{"inputs":[1,2,3]}`))
	if !strings.Contains(string(invResp), "models:/Fraud_Detector.V1/1") {
		env.t.Fatalf("unexpected model /invocations response: %s", string(invResp))
	}

	// Verify description write-back occurred in MLflow.
	info := env.getServerInfo(crName, "Fraud_Detector.V1")
	desc, _ := info["modelDescription"].(string)
	if !strings.Contains(desc, expectedDepName) {
		env.t.Fatalf("expected MLflow model description to contain %q, got %q", expectedDepName, desc)
	}

	// Delete model from MLflow -> operator must prune model Deployment and Service.
	env.proxyDelete(crName, "5000", "/test/models", map[string]string{"name": "Fraud_Detector.V1"})

	waitFor(env.t, 60*time.Second, func() bool {
		var dep appsv1.Deployment
		depErr := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: expectedDepName}, &dep)
		var svc corev1.Service
		svcErr := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: expectedDepName}, &svc)
		return apierrors.IsNotFound(depErr) && apierrors.IsNotFound(svcErr)
	}, "waiting for pruned model Deployment & Service after model removal")
}

func phaseCleanupVerification(env *e2eEnv, crName string) {
	cr := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: crName, Namespace: env.namespace},
	}
	if err := env.k8sClient.Delete(env.ctx, cr); err != nil {
		env.t.Fatalf("delete MLflowServer: %v", err)
	}

	waitFor(env.t, 90*time.Second, func() bool {
		var pods corev1.PodList
		_ = env.k8sClient.List(env.ctx, &pods, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName)))
		var svcs corev1.ServiceList
		_ = env.k8sClient.List(env.ctx, &svcs, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName)))
		var pdbs policyv1.PodDisruptionBudgetList
		_ = env.k8sClient.List(env.ctx, &pdbs, client.InNamespace(env.namespace), client.MatchingLabels(controller.ServerSelectorLabels(crName)))
		var secrets corev1.SecretList
		_ = env.k8sClient.List(env.ctx, &secrets, client.InNamespace(env.namespace), client.MatchingLabels{
			controller.LabelAppInstance:  crName,
			config.LabelConfigSecretType: config.SecretTypeConfig,
		})
		return len(pods.Items) == 0 && len(svcs.Items) == 0 && len(pdbs.Items) == 0 && len(secrets.Items) == 0
	}, "waiting for full Kubernetes garbage collection of owned resources")
}

func updateCR(env *e2eEnv, name string, mutate func(*mlflowv1alpha1.MLflowServer)) {
	env.t.Helper()
	if err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur mlflowv1alpha1.MLflowServer
		if err := env.k8sClient.Get(env.ctx, types.NamespacedName{Namespace: env.namespace, Name: name}, &cur); err != nil {
			return err
		}
		mutate(&cur)
		return env.k8sClient.Update(env.ctx, &cur)
	}); err != nil {
		env.t.Fatalf("update MLflowServer %s: %v", name, err)
	}
}

func (e *e2eEnv) proxyGet(svcName, port, path string, params map[string]string) []byte {
	e.t.Helper()
	raw, err := e.clientset.CoreV1().Services(e.namespace).ProxyGet("http", svcName, port, path, params).DoRaw(e.ctx)
	if err != nil {
		e.t.Fatalf("proxy GET %s:%s%s: %v", svcName, port, path, err)
	}
	return raw
}

func (e *e2eEnv) proxyPost(svcName, port, path string, body []byte) []byte {
	e.t.Helper()
	raw, err := e.clientset.CoreV1().RESTClient().Post().
		Namespace(e.namespace).
		Resource("services").
		Name("http:"+svcName+":"+port).
		SubResource("proxy").
		Suffix(strings.TrimPrefix(path, "/")).
		SetHeader("Content-Type", "application/json").
		Body(body).
		DoRaw(e.ctx)
	if err != nil {
		e.t.Fatalf("proxy POST %s:%s%s: %v", svcName, port, path, err)
	}
	return raw
}

func (e *e2eEnv) proxyDelete(svcName, port, path string, params map[string]string) {
	e.t.Helper()
	req := e.clientset.CoreV1().RESTClient().Delete().
		Namespace(e.namespace).
		Resource("services").
		Name("http:" + svcName + ":" + port).
		SubResource("proxy").
		Suffix(strings.TrimPrefix(path, "/"))
	for k, v := range params {
		req = req.Param(k, v)
	}
	if _, err := req.DoRaw(e.ctx); err != nil {
		e.t.Fatalf("proxy DELETE %s:%s%s: %v", svcName, port, path, err)
	}
}

func (e *e2eEnv) getServerInfo(svcName, modelDescName string) map[string]any {
	e.t.Helper()
	var params map[string]string
	if modelDescName != "" {
		params = map[string]string{"modelDescription": modelDescName}
	}
	raw := e.proxyGet(svcName, "5000", "/test/info", params)
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		e.t.Fatalf("unmarshal /test/info: %v (raw=%s)", err, string(raw))
	}
	return out
}

func (e *e2eEnv) findPodName(labelSelector string) string {
	e.t.Helper()
	pods, err := e.clientset.CoreV1().Pods(e.namespace).List(e.ctx, metav1.ListOptions{LabelSelector: labelSelector})
	if err != nil || len(pods.Items) == 0 {
		e.t.Fatalf("find pod %q: err=%v count=%d", labelSelector, err, len(pods.Items))
	}
	return pods.Items[0].Name
}

func waitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("timed out after %s: %s", timeout, msg)
}

func runCmd(t *testing.T, dir, name string, args ...string) {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		t.Fatalf("command %s %v failed: %v\nOutput:\n%s", name, args, err, out.String())
	}
}

func envOrDefault(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}
