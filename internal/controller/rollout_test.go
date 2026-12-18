package controller

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/config"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

func newTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatalf("add corev1: %v", err)
	}
	if err := mlflowv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add mlflowv1alpha1: %v", err)
	}
	return s
}

func makeOwnedPod(
	t *testing.T,
	scheme *runtime.Scheme,
	server *mlflowv1alpha1.MLflowServer,
	name string,
	hash string,
	cfgSecret string,
	ready bool,
	readySince time.Time,
) *corev1.Pod {
	t.Helper()
	status := corev1.ConditionFalse
	if ready {
		status = corev1.ConditionTrue
	}
	labels := ServerSelectorLabels(server.Name)
	labels[LabelPodTemplateHash] = hash

	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         server.Namespace,
			Labels:            labels,
			Annotations:       map[string]string{AnnotationConfigSecret: cfgSecret},
			CreationTimestamp: metav1.NewTime(readySince.Add(-time.Minute)),
		},
		Status: corev1.PodStatus{
			Phase: corev1.PodRunning,
			Conditions: []corev1.PodCondition{
				{
					Type:               corev1.PodReady,
					Status:             status,
					LastTransitionTime: metav1.NewTime(readySince),
				},
			},
		},
	}
	if err := controllerutil.SetControllerReference(server, p, scheme); err != nil {
		t.Fatalf("set controller ref: %v", err)
	}
	return p
}

func TestPodTemplateHashIgnoresInactiveMetricsAndTogglesAnnotations(t *testing.T) {
	t.Parallel()

	rendered := &config.RenderedConfig{
		ConfigHash:   "abc1234567",
		ArtifactRoot: "/mlflow/artifacts",
		Secret: &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "srv-cfg-abc1234567", Namespace: "default"},
		},
	}

	srvA := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "srv", Namespace: "default"},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			Metrics: &mlflowv1alpha1.MetricsSpec{Enabled: false, Port: 5000, Path: "/metrics"},
		},
	}
	srvB := srvA.DeepCopy()
	srvB.Spec.Metrics.Port = 9090
	srvB.Spec.Metrics.Path = "/custom-metrics"

	tplA, hashA, err := BuildServerPodTemplate(srvA, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate A: %v", err)
	}
	tplB, hashB, err := BuildServerPodTemplate(srvB, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate B: %v", err)
	}
	if hashA != hashB {
		t.Fatalf("changing inactive metrics port/path must not change PodTemplateHash: %s != %s", hashA, hashB)
	}
	if _, exists := tplA.Annotations[AnnotationPromScrape]; exists {
		t.Fatalf("prometheus scrape annotation must not be present when disabled")
	}

	// Enable metrics -> adds annotations and changes hash.
	srvC := srvB.DeepCopy()
	srvC.Spec.Metrics.Enabled = true
	tplC, hashC, err := BuildServerPodTemplate(srvC, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate C: %v", err)
	}
	if hashC == hashA {
		t.Fatalf("enabling metrics should change PodTemplateHash")
	}
	if tplC.Annotations[AnnotationPromScrape] != "true" ||
		tplC.Annotations[AnnotationPromPort] != "9090" ||
		tplC.Annotations[AnnotationPromPath] != "/custom-metrics" {
		t.Fatalf("unexpected prometheus annotations: %v", tplC.Annotations)
	}

	// Toggle off even if user left stray prometheus annotations in podAnnotations -> cleanly removed.
	srvD := srvC.DeepCopy()
	srvD.Spec.Metrics.Enabled = false
	srvD.Spec.PodAnnotations = map[string]string{
		"custom/keep":        "yes",
		AnnotationPromScrape: "true",
	}
	tplD, _, err := BuildServerPodTemplate(srvD, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate D: %v", err)
	}
	if _, exists := tplD.Annotations[AnnotationPromScrape]; exists {
		t.Fatalf("expected prometheus.io/scrape annotation removed on toggle-off")
	}
	if tplD.Annotations["custom/keep"] != "yes" {
		t.Fatalf("expected custom annotation preserved, got %v", tplD.Annotations)
	}
	_ = tplB
}

func TestRollingUpdateSoakWindowAndNoDeadlockRollback(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	replicas := int32(2)
	maxUnavail := intstr.FromInt32(1)

	server := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "srv", Namespace: "ml", UID: "uid-rollout"},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			Replicas: &replicas,
			RolloutStrategy: mlflowv1alpha1.RolloutStrategySpec{
				Type:            mlflowv1alpha1.RolloutStrategyRollingUpdate,
				MaxUnavailable:  &maxUnavail,
				MinReadySeconds: 30,
			},
		},
	}

	rendered := &config.RenderedConfig{
		ConfigHash: "newcfg1234",
		Secret:     &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "srv-cfg-newcfg1234", Namespace: "ml"}},
	}
	tpl, newHash, err := BuildServerPodTemplate(server, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate: %v", err)
	}

	t.Run("soak window blocks second deletion until updated pod passes minReadySeconds", func(t *testing.T) {
		t.Parallel()
		srv := server.DeepCopy()
		// 1 available outdated pod + 1 newly ready updated pod still soaking (only 10s < 30s).
		pOld := makeOwnedPod(t, scheme, srv, "srv-old-1", "oldhash000", "srv-cfg-old", true, now.Add(-2*time.Minute))
		pNew := makeOwnedPod(t, scheme, srv, "srv-new-1", newHash, "srv-cfg-newcfg1234", true, now.Add(-10*time.Second))

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srv, pOld, pNew).Build()
		res, err := ReconcilePods(context.Background(), c, scheme, srv, tpl, newHash, []corev1.Pod{*pOld, *pNew}, now)
		if err != nil {
			t.Fatalf("ReconcilePods: %v", err)
		}
		if res.Mutated {
			t.Fatal("must not delete last available outdated pod while updated pod is still soaking")
		}
		if res.RequeueAfter <= 0 {
			t.Fatal("expected positive RequeueAfter for remaining soak duration")
		}

		// Advance clock past minReadySeconds -> updated pod is now Available -> old pod deleted!
		later := now.Add(25 * time.Second)
		res2, err := ReconcilePods(context.Background(), c, scheme, srv, tpl, newHash, []corev1.Pod{*pOld, *pNew}, later)
		if err != nil {
			t.Fatalf("ReconcilePods after soak: %v", err)
		}
		if !res2.Mutated {
			t.Fatal("expected outdated pod to be deleted once updated pod passed soak window")
		}
		var remaining corev1.PodList
		_ = c.List(context.Background(), &remaining, client.InNamespace("ml"))
		if len(remaining.Items) != 1 || remaining.Items[0].Name != "srv-new-1" {
			t.Fatalf("expected only srv-new-1 to remain, got %+v", remaining.Items)
		}
	})

	t.Run("soaking or crashing outdated pod never deadlocks rollback or double-penalizes maxUnavailable", func(t *testing.T) {
		t.Parallel()
		srv := server.DeepCopy()
		// 1 available outdated pod + 1 crashing (unready) outdated pod.
		// Deleting the crashing outdated pod must happen immediately while keeping the healthy outdated pod intact.
		pHealthyOld := makeOwnedPod(t, scheme, srv, "srv-old-ok", "badhash000", "srv-cfg-old", true, now.Add(-5*time.Minute))
		pCrashOld := makeOwnedPod(t, scheme, srv, "srv-old-crash", "badhash000", "srv-cfg-old", false, now.Add(-10*time.Second))

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srv, pHealthyOld, pCrashOld).Build()
		res, err := ReconcilePods(context.Background(), c, scheme, srv, tpl, newHash, []corev1.Pod{*pHealthyOld, *pCrashOld}, now)
		if err != nil {
			t.Fatalf("ReconcilePods: %v", err)
		}
		if !res.Mutated {
			t.Fatal("expected unready outdated pod to be deleted immediately")
		}
		var remaining corev1.PodList
		_ = c.List(context.Background(), &remaining, client.InNamespace("ml"))
		if len(remaining.Items) != 1 || remaining.Items[0].Name != "srv-old-ok" {
			t.Fatalf("expected healthy outdated pod preserved and crashing pod removed, got %d pods", len(remaining.Items))
		}
	})

	t.Run("all outdated pods crashing still allows immediate rollback", func(t *testing.T) {
		t.Parallel()
		srv := server.DeepCopy()
		pBad1 := makeOwnedPod(t, scheme, srv, "srv-bad-1", "badhash000", "srv-cfg-bad", false, now)
		pBad2 := makeOwnedPod(t, scheme, srv, "srv-bad-2", "badhash000", "srv-cfg-bad", false, now)

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srv, pBad1, pBad2).Build()
		res, err := ReconcilePods(context.Background(), c, scheme, srv, tpl, newHash, []corev1.Pod{*pBad1, *pBad2}, now)
		if err != nil {
			t.Fatalf("ReconcilePods: %v", err)
		}
		if !res.Mutated {
			t.Fatal("expected crashing outdated pods deleted on rollback without deadlock")
		}
	})

	t.Run("ready-but-soaking outdated pods respect maxUnavailable and never wipe out fleet", func(t *testing.T) {
		t.Parallel()
		five := int32(5)
		srv := server.DeepCopy()
		srv.Spec.Replicas = &five
		srv.Spec.RolloutStrategy.MinReadySeconds = 60

		objs := make([]client.Object, 0, 6)
		objs = append(objs, srv)
		pods := make([]corev1.Pod, 0, 5)
		for i := range 5 {
			p := makeOwnedPod(
				t, scheme, srv,
				"srv-soak-"+string(rune('a'+i)),
				"oldhash000", "srv-cfg-old",
				true, now.Add(-20*time.Second),
			)
			objs = append(objs, p)
			pods = append(pods, *p)
		}

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objs...).Build()
		res, err := ReconcilePods(context.Background(), c, scheme, srv, tpl, newHash, pods, now)
		if err != nil {
			t.Fatalf("ReconcilePods: %v", err)
		}
		if !res.Mutated {
			t.Fatal("expected exactly 1 soaking outdated pod deleted within maxUnavailable=1 budget")
		}
		var remaining corev1.PodList
		_ = c.List(context.Background(), &remaining, client.InNamespace("ml"))
		if len(remaining.Items) != 4 {
			t.Fatalf("expected 4 serving soaking pods preserved (deleted 1), got %d remaining", len(remaining.Items))
		}
	})

	t.Run("paused with soaking outdated pod still schedules RequeueAfter and freezes terminal pods", func(t *testing.T) {
		t.Parallel()
		srv := server.DeepCopy()
		srv.Spec.Paused = true
		pSoakOld := makeOwnedPod(t, scheme, srv, "srv-soak-old", "oldhash000", "srv-cfg-old", true, now.Add(-10*time.Second))
		pFailed := makeOwnedPod(t, scheme, srv, "srv-failed", "oldhash000", "srv-cfg-old", false, now.Add(-10*time.Second))
		pFailed.Status.Phase = corev1.PodFailed

		c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(srv, pSoakOld, pFailed).Build()
		res, err := ReconcilePods(context.Background(), c, scheme, srv, tpl, newHash, []corev1.Pod{*pSoakOld, *pFailed}, now)
		if err != nil {
			t.Fatalf("ReconcilePods paused: %v", err)
		}
		if res.Mutated {
			t.Fatal("paused CR must not delete failed pods without replacing them")
		}
		if res.RequeueAfter <= 0 {
			t.Fatal("expected positive RequeueAfter for soaking outdated pod when paused")
		}

		// Paused + desired=0 must report Reason=Paused, not ScalingDown.
		phase, readyCond, progCond, _ := deriveStatusConditions(srv, 0, res)
		if progCond.Reason != reasonPaused || readyCond.Reason != reasonPaused {
			t.Fatalf("expected Paused reason when paused+desired=0, got phase=%s ready=%s prog=%s", phase, readyCond.Reason, progCond.Reason)
		}
	})
}

func TestRecreateWaitsForTerminatingPodsAndSecretGC(t *testing.T) {
	t.Parallel()

	scheme := newTestScheme(t)
	now := time.Now()
	replicas := int32(1)
	server := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "srv", Namespace: "ml", UID: "uid-recreate"},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			Replicas:        &replicas,
			RolloutStrategy: mlflowv1alpha1.RolloutStrategySpec{Type: mlflowv1alpha1.RolloutStrategyRecreate},
		},
	}

	rendered := &config.RenderedConfig{
		ConfigHash: "newcfg9999",
		Secret:     &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "srv-cfg-newcfg9999", Namespace: "ml"}},
	}
	tpl, newHash, err := BuildServerPodTemplate(server, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate: %v", err)
	}

	// Terminating pod matching desiredHash (rollback scenario) must STILL block Recreate spawning.
	termPod := makeOwnedPod(t, scheme, server, "srv-old-term", newHash, "srv-cfg-old1", true, now.Add(-time.Minute))
	delTime := metav1.NewTime(now)
	termPod.DeletionTimestamp = &delTime
	termPod.Finalizers = []string{"test/hold"}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(server, termPod).Build()
	res, err := ReconcilePods(context.Background(), c, scheme, server, tpl, newHash, []corev1.Pod{*termPod}, now)
	if err != nil {
		t.Fatalf("ReconcilePods recreate: %v", err)
	}
	if res.Mutated {
		t.Fatal("Recreate must not create new pods while any pod (even matching desiredHash on rollback) is terminating")
	}

	// Secret GC must preserve desiredSecret, in-use secret, AND brand-new secrets within grace age,
	// while deleting aged orphaned secrets.
	makeCfgSecret := func(name string, created time.Time) *corev1.Secret {
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:              name,
				Namespace:         "ml",
				CreationTimestamp: metav1.NewTime(created),
				Labels: map[string]string{
					LabelAppInstance:             server.Name,
					LabelAppManagedBy:            ManagedByOperator,
					config.LabelConfigSecretType: config.SecretTypeConfig,
				},
			},
		}
		_ = controllerutil.SetControllerReference(server, sec, scheme)
		return sec
	}

	secDesired := makeCfgSecret("srv-cfg-newcfg9999", now.Add(-time.Minute))
	secInUse := makeCfgSecret("srv-cfg-old1", now.Add(-time.Minute))
	secYoungOrphan := makeCfgSecret("srv-cfg-young", now.Add(-1*time.Second))
	secAgedOrphan := makeCfgSecret("srv-cfg-orphan", now.Add(-time.Minute))

	c2 := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		server.DeepCopy(), termPod.DeepCopy(), secDesired, secInUse, secYoungOrphan, secAgedOrphan,
	).Build()
	requeue, err := GarbageCollectConfigSecrets(context.Background(), c2, c2, server, secDesired.Name, []corev1.Pod{*termPod}, now)
	if err != nil {
		t.Fatalf("GarbageCollectConfigSecrets: %v", err)
	}
	if requeue <= 0 {
		t.Fatal("expected positive requeue duration for young orphan config Secret still in grace window")
	}

	var secList corev1.SecretList
	_ = c2.List(context.Background(), &secList, client.InNamespace("ml"))
	if len(secList.Items) != 3 {
		t.Fatalf("expected 3 secrets retained (desired + in-use + young), got %d", len(secList.Items))
	}
	for _, s := range secList.Items {
		if s.Name == "srv-cfg-orphan" {
			t.Fatal("expected aged orphaned stale config Secret to be garbage-collected")
		}
	}
}

func TestHardeningDefaultsMergingAndModelArgEscaping(t *testing.T) {
	t.Parallel()

	fsg := int64(2000)
	ro := true
	rendered := &config.RenderedConfig{
		ConfigHash:   "h123456789",
		ArtifactRoot: "s3://bucket/artifacts",
		HasTLSCA:     true,
		Secret:       &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "srv-cfg-h123456789", Namespace: "ml"}},
	}
	server := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "srv", Namespace: "ml", UID: "uid-hard"},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			BackendStore: mlflowv1alpha1.BackendStoreSpec{
				Type: mlflowv1alpha1.BackendStoreTypePostgreSQL,
			},
			ArtifactStore: mlflowv1alpha1.ArtifactStoreSpec{
				Type:          mlflowv1alpha1.ArtifactStoreTypeS3,
				ArtifactsOnly: true,
			},
			PodSecurityContext: &corev1.PodSecurityContext{FSGroup: &fsg},
			SecurityContext:    &corev1.SecurityContext{ReadOnlyRootFilesystem: &ro},
			ExtraContainers: []mlflowv1alpha1.SidecarContainerSpec{
				{
					Name:            "helper",
					Image:           "busybox:1.37",
					SecurityContext: &corev1.SecurityContext{ReadOnlyRootFilesystem: &ro},
				},
			},
			ModelServing: &mlflowv1alpha1.ModelServingSpec{
				Enabled: true,
				Image:   "custom-serve:v1",
				Probes: &mlflowv1alpha1.ProbesSpec{
					Startup: &mlflowv1alpha1.ProbeSpec{Path: "/health", PeriodSeconds: 3, FailureThreshold: 20},
				},
			},
		},
	}

	tpl, _, err := BuildServerPodTemplate(server, rendered)
	if err != nil {
		t.Fatalf("BuildServerPodTemplate: %v", err)
	}
	// PodSecurityContext with fsGroup must preserve RunAsNonRoot=true and RuntimeDefault seccomp.
	if tpl.Spec.SecurityContext.RunAsNonRoot == nil || !*tpl.Spec.SecurityContext.RunAsNonRoot {
		t.Fatal("expected RunAsNonRoot=true preserved when only fsGroup is set")
	}
	if tpl.Spec.SecurityContext.SeccompProfile == nil || tpl.Spec.SecurityContext.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatal("expected RuntimeDefault seccomp preserved when only fsGroup is set")
	}
	// Container SecurityContext with ReadOnlyRootFilesystem must preserve AllowPrivilegeEscalation=false & drop ALL.
	for _, ctr := range tpl.Spec.Containers {
		if ctr.SecurityContext.AllowPrivilegeEscalation == nil || *ctr.SecurityContext.AllowPrivilegeEscalation {
			t.Fatalf("container %s lost AllowPrivilegeEscalation=false", ctr.Name)
		}
		if ctr.SecurityContext.Capabilities == nil || len(ctr.SecurityContext.Capabilities.Drop) != 1 || ctr.SecurityContext.Capabilities.Drop[0] != "ALL" {
			t.Fatalf("container %s lost Capabilities.Drop ALL", ctr.Name)
		}
	}
	// ArtifactsOnly must still pass --artifacts-destination and Postgres TLS must inject PGSSLROOTCERT.
	joinedArgs := strings.Join(tpl.Spec.Containers[0].Args, " ")
	if !strings.Contains(joinedArgs, "--artifacts-only") || !strings.Contains(joinedArgs, "--artifacts-destination s3://bucket/artifacts") {
		t.Fatalf("expected --artifacts-only and --artifacts-destination in args, got %q", joinedArgs)
	}
	foundPGCert := false
	for _, ev := range tpl.Spec.Containers[0].Env {
		if ev.Name == "PGSSLROOTCERT" && ev.Value == config.TLSMountPath+"/"+config.TLSCAKey {
			foundPGCert = true
		}
	}
	if !foundPGCert {
		t.Fatal("expected PGSSLROOTCERT env var for PostgreSQL with TLS CA")
	}

	// BuildModelDeployment must escape $(VAR) injection and wire StartupProbe.
	dep, err := BuildModelDeployment(server, mlflow.Model{Name: "$(LEAK_SECRET)", Version: "1"}, "http://srv.ml.svc.cluster.local:5000", mlflow.OperatorTags{}, nil)
	if err != nil {
		t.Fatalf("BuildModelDeployment: %v", err)
	}
	modelCtr := dep.Spec.Template.Spec.Containers[0]
	if modelCtr.StartupProbe == nil {
		t.Fatal("expected StartupProbe wired on model serving container")
	}
	if !strings.Contains(strings.Join(modelCtr.Args, " "), "models:/$$(LEAK_SECRET)/1") {
		t.Fatalf("expected kubelet $ escaping in model args, got %v", modelCtr.Args)
	}
}
