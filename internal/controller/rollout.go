package controller

import (
	"context"
	"fmt"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/config"
)

const minConfigSecretGCAge = 5 * time.Second

// RolloutResult summarizes the observed Pod state and any soak-window requeue delay.
type RolloutResult struct {
	TotalActive         int32
	ReadyActive         int32
	AvailableActive     int32
	UpdatedActive       int32
	UpdatedAvailable    int32
	TerminatingCount    int32
	OutdatedActiveCount int32
	Mutated             bool
	RequeueAfter        time.Duration
}

// IsPodReady reports whether a Pod currently has PodReady=True.
func IsPodReady(pod *corev1.Pod) bool {
	for i := range pod.Status.Conditions {
		cond := &pod.Status.Conditions[i]
		if cond.Type == corev1.PodReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// IsPodAvailable reports whether a Pod is Ready and has remained Ready for at least minReadySeconds.
func IsPodAvailable(pod *corev1.Pod, minReadySeconds int32, now time.Time) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return false
	}
	for i := range pod.Status.Conditions {
		cond := &pod.Status.Conditions[i]
		if cond.Type == corev1.PodReady {
			if cond.Status != corev1.ConditionTrue {
				return false
			}
			if minReadySeconds <= 0 {
				return true
			}
			if cond.LastTransitionTime.IsZero() {
				return false
			}
			readyDuration := now.Sub(cond.LastTransitionTime.Time)
			return readyDuration >= time.Duration(minReadySeconds)*time.Second
		}
	}
	return false
}

// TimeUntilPodAvailable returns the remaining soak-window duration for a Ready-but-not-yet-Available Pod.
func TimeUntilPodAvailable(pod *corev1.Pod, minReadySeconds int32, now time.Time) time.Duration {
	if minReadySeconds <= 0 || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
		return 0
	}
	for i := range pod.Status.Conditions {
		cond := &pod.Status.Conditions[i]
		if cond.Type == corev1.PodReady && cond.Status == corev1.ConditionTrue && !cond.LastTransitionTime.IsZero() {
			remaining := time.Duration(minReadySeconds)*time.Second - now.Sub(cond.LastTransitionTime.Time)
			if remaining > 0 {
				return remaining
			}
		}
	}
	return 0
}

// ReconcilePods reconciles owned MLflow tracking server Pods using RollingUpdate (with minReadySeconds soak gating
// and deadlock-free rollback handling) or Recreate strategy.
func ReconcilePods(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	server *mlflowv1alpha1.MLflowServer,
	template corev1.PodTemplateSpec,
	desiredHash string,
	pods []corev1.Pod,
	now time.Time,
) (RolloutResult, error) {
	desired := int(EffectiveReplicas(&server.Spec))
	minReady := server.Spec.RolloutStrategy.MinReadySeconds

	var (
		terminalPods     []*corev1.Pod
		updatedPods      []*corev1.Pod
		outdatedPods     []*corev1.Pod
		terminatingCount int
	)

	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			terminatingCount++
			continue
		}
		if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
			terminalPods = append(terminalPods, p)
			continue
		}
		if p.Labels[LabelPodTemplateHash] == desiredHash {
			updatedPods = append(updatedPods, p)
		} else {
			outdatedPods = append(outdatedPods, p)
		}
	}

	res := computeRolloutMetrics(updatedPods, outdatedPods, terminatingCount, minReady, now)

	// When paused, freeze all pod mutations so the fleet cannot drift or shrink silently.
	if server.Spec.Paused {
		return res, nil
	}

	// Clean up terminal (Failed/Succeeded) pods first so they never wedge replica counts.
	if len(terminalPods) > 0 {
		for _, p := range terminalPods {
			if err := deletePodIgnoreNotFound(ctx, c, p); err != nil {
				return res, err
			}
			res.Mutated = true
		}
		return res, nil
	}

	// Handle scale-to-zero cleanly regardless of rollout strategy.
	if desired == 0 {
		for _, p := range append(outdatedPods, updatedPods...) {
			if err := deletePodIgnoreNotFound(ctx, c, p); err != nil {
				return res, err
			}
			res.Mutated = true
		}
		return res, nil
	}

	strategyType := server.Spec.RolloutStrategy.Type
	if strategyType == "" {
		strategyType = mlflowv1alpha1.RolloutStrategyRollingUpdate
	}

	if strategyType == mlflowv1alpha1.RolloutStrategyRecreate {
		return reconcileRecreate(ctx, c, scheme, server, template, desired, now, updatedPods, outdatedPods, res)
	}

	return reconcileRollingUpdate(
		ctx, c, scheme, server, template, desired, minReady, now, updatedPods, outdatedPods, res,
	)
}

func reconcileRecreate(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	server *mlflowv1alpha1.MLflowServer,
	template corev1.PodTemplateSpec,
	desired int,
	now time.Time,
	updatedPods []*corev1.Pod,
	outdatedPods []*corev1.Pod,
	res RolloutResult,
) (RolloutResult, error) {
	if len(outdatedPods) > 0 {
		for _, p := range outdatedPods {
			if err := deletePodIgnoreNotFound(ctx, c, p); err != nil {
				return res, err
			}
			res.Mutated = true
		}
		return res, nil
	}

	// Wait for ALL terminating pods (including rollback targets) to exit before spawning replacements.
	if res.TerminatingCount > 0 {
		return res, nil
	}

	return reconcileExactCount(ctx, c, scheme, server, template, desired, now, updatedPods, res)
}

func reconcileRollingUpdate(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	server *mlflowv1alpha1.MLflowServer,
	template corev1.PodTemplateSpec,
	desired int,
	minReadySeconds int32,
	now time.Time,
	updatedPods []*corev1.Pod,
	outdatedPods []*corev1.Pod,
	res RolloutResult,
) (RolloutResult, error) {
	totalActive := len(updatedPods) + len(outdatedPods)

	// Step 1: Scale down excess pods above desired replica count (prefer outdated, then unready, then newest).
	if totalActive > desired {
		excess := totalActive - desired
		victims := selectScaleDownVictims(outdatedPods, updatedPods, minReadySeconds, now, excess)
		for _, v := range victims {
			if err := deletePodIgnoreNotFound(ctx, c, v); err != nil {
				return res, err
			}
			res.Mutated = true
		}
		return res, nil
	}

	// Step 2: Fill missing replica slots with updated pods first so replacement never stalls.
	if totalActive < desired {
		toCreate := desired - totalActive
		for range toCreate {
			pod, err := BuildServerPod(server, template, scheme)
			if err != nil {
				return res, err
			}
			if err := c.Create(ctx, pod); err != nil {
				return res, fmt.Errorf("create MLflow server Pod: %w", err)
			}
			res.Mutated = true
		}
		return res, nil
	}

	// Step 3: All desired replica slots exist; replace outdated pods safely without deadlocking rollbacks
	// or double-penalizing maxUnavailable for not-ready / soaking outdated pods.
	if len(outdatedPods) == 0 {
		return res, nil
	}

	var (
		notReadyOutdated []*corev1.Pod
		readyOutdated    []*corev1.Pod
	)
	for _, p := range outdatedPods {
		if IsPodReady(p) {
			readyOutdated = append(readyOutdated, p)
		} else {
			notReadyOutdated = append(notReadyOutdated, p)
		}
	}

	// Only not-Ready (crashing/pending) outdated pods serve zero traffic and may be deleted immediately
	// without counting against maxUnavailable, guaranteeing deadlock-free rollbacks.
	if len(notReadyOutdated) > 0 {
		sortPodsForDeletion(notReadyOutdated, minReadySeconds, now)
		for _, p := range notReadyOutdated {
			if err := deletePodIgnoreNotFound(ctx, c, p); err != nil {
				return res, err
			}
			res.Mutated = true
		}
		return res, nil
	}

	// Ready outdated pods (both soaking and fully available) actively serve traffic.
	// Only updated pods that have passed minReadySeconds (UpdatedAvailable) earn budget to delete
	// another ready outdated pod, while soaking outdated pods are never double-penalized against maxUnavailable.
	maxUnavail := resolveMaxUnavailable(server.Spec.RolloutStrategy.MaxUnavailable, desired)
	minAvailable := max(0, desired-maxUnavail)
	effectiveHealthy := int(res.UpdatedAvailable) + len(readyOutdated)

	canDelete := effectiveHealthy - minAvailable
	if canDelete <= 0 {
		// Wait for soaking/starting updated pods to become available; RequeueAfter was already computed.
		return res, nil
	}

	sortPodsForDeletion(readyOutdated, minReadySeconds, now)
	if canDelete > len(readyOutdated) {
		canDelete = len(readyOutdated)
	}
	for i := range canDelete {
		if err := deletePodIgnoreNotFound(ctx, c, readyOutdated[i]); err != nil {
			return res, err
		}
		res.Mutated = true
	}

	return res, nil
}

func reconcileExactCount(
	ctx context.Context,
	c client.Client,
	scheme *runtime.Scheme,
	server *mlflowv1alpha1.MLflowServer,
	template corev1.PodTemplateSpec,
	desired int,
	now time.Time,
	updatedPods []*corev1.Pod,
	res RolloutResult,
) (RolloutResult, error) {
	if len(updatedPods) > desired {
		sortPodsForDeletion(updatedPods, server.Spec.RolloutStrategy.MinReadySeconds, now)
		excess := len(updatedPods) - desired
		for i := range excess {
			if err := deletePodIgnoreNotFound(ctx, c, updatedPods[i]); err != nil {
				return res, err
			}
			res.Mutated = true
		}
		return res, nil
	}

	for len(updatedPods) < desired {
		pod, err := BuildServerPod(server, template, scheme)
		if err != nil {
			return res, err
		}
		if err := c.Create(ctx, pod); err != nil {
			return res, fmt.Errorf("create MLflow server Pod: %w", err)
		}
		updatedPods = append(updatedPods, pod)
		res.Mutated = true
	}
	return res, nil
}

func computeRolloutMetrics(
	updatedPods []*corev1.Pod,
	outdatedPods []*corev1.Pod,
	terminatingCount int,
	minReadySeconds int32,
	now time.Time,
) RolloutResult {
	res := RolloutResult{
		TotalActive:         int32(len(updatedPods) + len(outdatedPods)),
		UpdatedActive:       int32(len(updatedPods)),
		OutdatedActiveCount: int32(len(outdatedPods)),
		TerminatingCount:    int32(terminatingCount),
	}

	var shortestSoak time.Duration
	inspect := func(pods []*corev1.Pod, isUpdated bool) {
		for _, p := range pods {
			if IsPodReady(p) {
				res.ReadyActive++
			}
			if IsPodAvailable(p, minReadySeconds, now) {
				res.AvailableActive++
				if isUpdated {
					res.UpdatedAvailable++
				}
			} else if rem := TimeUntilPodAvailable(p, minReadySeconds, now); rem > 0 {
				if shortestSoak == 0 || rem < shortestSoak {
					shortestSoak = rem
				}
			}
		}
	}

	inspect(updatedPods, true)
	inspect(outdatedPods, false)

	if shortestSoak > 0 {
		// Add small buffer so the next reconcile observes elapsed >= minReadySeconds cleanly.
		res.RequeueAfter = shortestSoak + 250*time.Millisecond
	}

	return res
}

func selectScaleDownVictims(
	outdatedPods []*corev1.Pod,
	updatedPods []*corev1.Pod,
	minReadySeconds int32,
	now time.Time,
	count int,
) []*corev1.Pod {
	outdated := append([]*corev1.Pod(nil), outdatedPods...)
	updated := append([]*corev1.Pod(nil), updatedPods...)
	sortPodsForDeletion(outdated, minReadySeconds, now)
	sortPodsForDeletion(updated, minReadySeconds, now)

	victims := make([]*corev1.Pod, 0, count)
	for _, p := range outdated {
		if len(victims) == count {
			return victims
		}
		victims = append(victims, p)
	}
	for _, p := range updated {
		if len(victims) == count {
			return victims
		}
		victims = append(victims, p)
	}
	return victims
}

// sortPodsForDeletion orders pods so not-ready pods are deleted first, then soaking pods,
// then newest pods (preserving longest-running healthy pods).
func sortPodsForDeletion(pods []*corev1.Pod, minReadySeconds int32, now time.Time) {
	sort.Slice(pods, func(i, j int) bool {
		pi, pj := pods[i], pods[j]
		ri, rj := IsPodReady(pi), IsPodReady(pj)
		if ri != rj {
			return !ri
		}
		ai, aj := IsPodAvailable(pi, minReadySeconds, now), IsPodAvailable(pj, minReadySeconds, now)
		if ai != aj {
			return !ai
		}
		if !pi.CreationTimestamp.Equal(&pj.CreationTimestamp) {
			return pj.CreationTimestamp.Before(&pi.CreationTimestamp)
		}
		return pi.Name < pj.Name
	})
}

func resolveMaxUnavailable(v *intstr.IntOrString, desired int) int {
	if desired <= 0 {
		return 0
	}
	if v == nil {
		return min(1, desired)
	}
	scaled, err := intstr.GetScaledValueFromIntOrPercent(v, desired, false)
	if err != nil || scaled < 1 {
		scaled = 1
	}
	return min(scaled, desired)
}

func deletePodIgnoreNotFound(ctx context.Context, c client.Client, pod *corev1.Pod) error {
	if err := c.Delete(ctx, pod); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Pod %s/%s: %w", pod.Namespace, pod.Name, err)
	}
	return nil
}

// GarbageCollectConfigSecrets deletes stale owned immutable config Secrets once no Pod (including terminating) references them.
// Uses PartialObjectMetadataList to avoid caching or reading Secret payloads, and verifies live Pods
// via apiReader (uncached) + a creation grace period to prevent informer-cache races.
func GarbageCollectConfigSecrets(
	ctx context.Context,
	c client.Client,
	apiReader client.Reader,
	server *mlflowv1alpha1.MLflowServer,
	desiredSecretName string,
	pods []corev1.Pod,
	now time.Time,
) (time.Duration, error) {
	logger := log.FromContext(ctx)

	inUse := collectReferencedConfigSecrets(desiredSecretName, pods)

	metaList := &metav1.PartialObjectMetadataList{}
	metaList.SetGroupVersionKind(schema.GroupVersionKind{
		Group:   "",
		Version: "v1",
		Kind:    "SecretList",
	})

	if err := c.List(ctx, metaList,
		client.InNamespace(server.Namespace),
		client.MatchingLabels{
			LabelAppInstance:             server.Name,
			LabelAppManagedBy:            ManagedByOperator,
			config.LabelConfigSecretType: config.SecretTypeConfig,
		},
	); err != nil {
		return 0, fmt.Errorf("list owned config Secrets: %w", err)
	}

	var candidates []*metav1.PartialObjectMetadata
	var shortestGrace time.Duration
	for i := range metaList.Items {
		item := &metaList.Items[i]
		if !metav1.IsControlledBy(item, server) {
			continue
		}
		if _, keep := inUse[item.Name]; keep {
			continue
		}
		if !item.CreationTimestamp.IsZero() {
			age := now.Sub(item.CreationTimestamp.Time)
			if age < minConfigSecretGCAge {
				rem := minConfigSecretGCAge - age + 250*time.Millisecond
				if shortestGrace == 0 || rem < shortestGrace {
					shortestGrace = rem
				}
				continue
			}
		}
		candidates = append(candidates, item)
	}

	if len(candidates) == 0 {
		return shortestGrace, nil
	}

	// Re-verify live Pods directly from the API server before deleting any candidate Secret so
	// recently created Pods not yet in the informer cache can never lose their mounted config Secret.
	if apiReader != nil {
		var livePods corev1.PodList
		if err := apiReader.List(ctx, &livePods,
			client.InNamespace(server.Namespace),
			client.MatchingLabels(ServerSelectorLabels(server.Name)),
		); err != nil {
			return shortestGrace, fmt.Errorf("list live server Pods for Secret GC: %w", err)
		}
		inUse = collectReferencedConfigSecrets(desiredSecretName, livePods.Items)
	}

	for _, item := range candidates {
		if _, keep := inUse[item.Name]; keep {
			continue
		}
		sec := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name:      item.Name,
				Namespace: item.Namespace,
			},
		}
		if err := c.Delete(ctx, sec); err != nil && !apierrors.IsNotFound(err) {
			return shortestGrace, fmt.Errorf("delete stale config Secret %s/%s: %w", item.Namespace, item.Name, err)
		}
		logger.Info("garbage-collected stale immutable config Secret", "secret", item.Name)
	}

	return shortestGrace, nil
}

func collectReferencedConfigSecrets(desiredSecretName string, pods []corev1.Pod) map[string]struct{} {
	inUse := map[string]struct{}{
		desiredSecretName: {},
	}
	for i := range pods {
		if secName := pods[i].Annotations[AnnotationConfigSecret]; secName != "" {
			inUse[secName] = struct{}{}
		}
		for _, v := range pods[i].Spec.Volumes {
			if v.Secret != nil && v.Secret.SecretName != "" {
				inUse[v.Secret.SecretName] = struct{}{}
			}
		}
	}
	return inUse
}
