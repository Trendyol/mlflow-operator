package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcontroller "sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/config"
	"github.com/Trendyol/mlflow-operator/internal/metrics"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

const (
	// SecretRefIndexField indexes all Kubernetes Secret names referenced by an MLflowServer.
	SecretRefIndexField = "spec.referencedSecrets"

	missingSecretRequeueDelay = 15 * time.Second

	reasonScaledToZero = "ScaledToZero"
	reasonHealthy      = "Healthy"
	reasonPaused       = "Paused"
)

// MLflowServerReconciler reconciles an MLflowServer custom resource.
type MLflowServerReconciler struct {
	Client                  client.Client
	APIReader               client.Reader
	Scheme                  *runtime.Scheme
	Recorder                events.EventRecorder
	ModelSyncer             *ModelSyncManager
	MaxConcurrentReconciles int
	Now                     func() time.Time
}

// +kubebuilder:rbac:groups=mlflow.trendyol.com,resources=mlflowservers,verbs=get;list;watch
// +kubebuilder:rbac:groups=mlflow.trendyol.com,resources=mlflowservers/status,verbs=get;update;patch
// +kubebuilder:rbac:groups=core,resources=pods,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;delete
// +kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=policy,resources=poddisruptionbudgets,verbs=get;list;watch;create;update;patch;delete
// +kubebuilder:rbac:groups=core;events.k8s.io,resources=events,verbs=create;patch

// Reconcile drives the observed Kubernetes state toward the desired MLflowServer specification.
func (r *MLflowServerReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx)

	var server mlflowv1alpha1.MLflowServer
	if err := r.Client.Get(ctx, req.NamespacedName, &server); err != nil {
		if apierrors.IsNotFound(err) {
			metrics.PruneServer(req.Namespace, req.Name)
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, err
	}

	// Never recreate owned resources while the CR is terminating under Kubernetes GC / external finalizers.
	if !server.DeletionTimestamp.IsZero() {
		metrics.PruneServer(server.Namespace, server.Name)
		return ctrl.Result{}, nil
	}

	if err := config.ValidateSpec(&server.Spec); err != nil {
		return r.handlePermanentFailure(ctx, &server, err)
	}

	rendered, err := config.Render(ctx, r.Client, r.Scheme, &server)
	if err != nil {
		return r.handleRenderError(ctx, &server, err)
	}

	if err := r.reconcileDependentResources(ctx, &server, rendered.Secret); err != nil {
		if mlflow.IsNonRetryable(err) || apierrors.IsInvalid(err) {
			return r.handlePermanentFailure(ctx, &server, err)
		}
		return ctrl.Result{}, err
	}

	template, desiredHash, err := BuildServerPodTemplate(&server, rendered)
	if err != nil {
		metrics.IncReconcileError(server.Namespace, server.Name, "TemplateBuildError")
		return ctrl.Result{}, err
	}

	rollout, gcRequeue, err := r.reconcileWorkloads(ctx, &server, template, desiredHash, rendered.Secret.Name)
	if err != nil {
		if mlflow.IsNonRetryable(err) || apierrors.IsInvalid(err) {
			return r.handlePermanentFailure(ctx, &server, err)
		}
		logger.Error(err, "failed to reconcile MLflowServer workloads")
		return ctrl.Result{}, err
	}

	modelServingEnabled := server.Spec.ModelServing != nil && server.Spec.ModelServing.Enabled
	if err := r.reconcileModelServingState(ctx, &server, modelServingEnabled, rollout.ReadyActive); err != nil {
		return ctrl.Result{}, err
	}

	phase, err := r.computeAndUpdateStatus(ctx, &server, rendered.ConfigHash, desiredHash, rollout, modelServingEnabled)
	if err != nil {
		return ctrl.Result{}, err
	}

	metrics.ObserveServer(
		server.Namespace,
		server.Name,
		EffectiveReplicas(&server.Spec),
		rollout.ReadyActive,
		rollout.AvailableActive,
		rollout.UpdatedActive,
		phase,
	)

	if modelServingEnabled && rollout.ReadyActive > 0 && r.ModelSyncer != nil {
		r.ModelSyncer.Notify(req.NamespacedName)
	}

	requeue := shortestPositiveDuration(rollout.RequeueAfter, gcRequeue)
	if requeue > 0 {
		return ctrl.Result{RequeueAfter: requeue}, nil
	}
	return ctrl.Result{}, nil
}

func (r *MLflowServerReconciler) reconcileDependentResources(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	cfgSecret *corev1.Secret,
) error {
	if err := ensureImmutableConfigSecret(ctx, r.Client, cfgSecret); err != nil {
		metrics.IncReconcileError(server.Namespace, server.Name, "ConfigSecretError")
		r.emitWarning(server, "ConfigSecretError", err.Error())
		return err
	}
	if err := r.reconcileServerService(ctx, server); err != nil {
		metrics.IncReconcileError(server.Namespace, server.Name, "ServiceError")
		r.emitWarning(server, "ServiceError", err.Error())
		return err
	}
	if err := r.reconcileServerPDB(ctx, server); err != nil {
		metrics.IncReconcileError(server.Namespace, server.Name, "PDBError")
		r.emitWarning(server, "PDBError", err.Error())
		return err
	}
	return nil
}

func (r *MLflowServerReconciler) reconcileWorkloads(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	template corev1.PodTemplateSpec,
	desiredHash string,
	desiredSecretName string,
) (RolloutResult, time.Duration, error) {
	pods, err := r.listOwnedServerPods(ctx, server)
	if err != nil {
		return RolloutResult{}, 0, err
	}

	now := r.now()
	rollout, err := ReconcilePods(ctx, r.Client, r.Scheme, server, template, desiredHash, pods, now)
	if err != nil {
		metrics.IncReconcileError(server.Namespace, server.Name, "PodRolloutError")
		r.emitWarning(server, "RolloutFailed", err.Error())
		return rollout, 0, err
	}

	if rollout.Mutated {
		pods, err = r.listOwnedServerPods(ctx, server)
		if err != nil {
			return rollout, 0, err
		}
		rollout = computeCurrentRolloutSnapshot(pods, desiredHash, server.Spec.RolloutStrategy.MinReadySeconds, now)
	}

	gcRequeue, err := GarbageCollectConfigSecrets(ctx, r.Client, r.apiReader(), server, desiredSecretName, pods, now)
	if err != nil {
		return rollout, 0, err
	}
	return rollout, gcRequeue, nil
}

func (r *MLflowServerReconciler) reconcileModelServingState(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	enabled bool,
	readyActive int32,
) error {
	if !enabled {
		if err := PruneModelWorkloads(ctx, r.Client, server, nil, nil); err != nil {
			metrics.IncReconcileError(server.Namespace, server.Name, "ModelPruneError")
			return err
		}
		metrics.PruneModelSync(server.Namespace, server.Name)
		return nil
	}
	if readyActive == 0 {
		metrics.PruneModelSync(server.Namespace, server.Name)
	}
	return nil
}

// SetupWithManager configures watches, Secret metadata-only indexing, and concurrency limits.
func (r *MLflowServerReconciler) SetupWithManager(mgr ctrl.Manager) error {
	if err := mgr.GetFieldIndexer().IndexField(
		context.Background(),
		&mlflowv1alpha1.MLflowServer{},
		SecretRefIndexField,
		func(obj client.Object) []string {
			server, ok := obj.(*mlflowv1alpha1.MLflowServer)
			if !ok {
				return nil
			}
			return config.ReferencedSecretNames(server)
		},
	); err != nil {
		return fmt.Errorf("register %s field index: %w", SecretRefIndexField, err)
	}

	concurrency := r.MaxConcurrentReconciles
	if concurrency <= 0 {
		concurrency = 4
	}

	return ctrl.NewControllerManagedBy(mgr).
		For(&mlflowv1alpha1.MLflowServer{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Owns(&corev1.Pod{}).
		Owns(&corev1.Service{}).
		Owns(&policyv1.PodDisruptionBudget{}).
		Owns(&appsv1.Deployment{}).
		Watches(
			&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.mapSecretToMLflowServers),
			builder.OnlyMetadata,
		).
		WithOptions(ctrlcontroller.Options{
			MaxConcurrentReconciles: concurrency,
		}).
		Complete(r)
}

func (r *MLflowServerReconciler) mapSecretToMLflowServers(ctx context.Context, obj client.Object) []reconcile.Request {
	seen := make(map[types.NamespacedName]struct{})

	// 1. Enqueue owning MLflowServer if this is an owned immutable config Secret.
	if owner := metav1.GetControllerOf(obj); owner != nil &&
		owner.APIVersion == mlflowv1alpha1.GroupVersion.String() &&
		owner.Kind == "MLflowServer" {
		seen[types.NamespacedName{Namespace: obj.GetNamespace(), Name: owner.Name}] = struct{}{}
	}

	// 2. Enqueue any MLflowServer referencing this Secret via the field index.
	var list mlflowv1alpha1.MLflowServerList
	if err := r.Client.List(ctx, &list,
		client.InNamespace(obj.GetNamespace()),
		client.MatchingFields{SecretRefIndexField: obj.GetName()},
	); err == nil {
		for i := range list.Items {
			seen[types.NamespacedName{Namespace: list.Items[i].Namespace, Name: list.Items[i].Name}] = struct{}{}
		}
	}

	requests := make([]reconcile.Request, 0, len(seen))
	for nn := range seen {
		requests = append(requests, reconcile.Request{NamespacedName: nn})
	}
	return requests
}

func (r *MLflowServerReconciler) handlePermanentFailure(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	valErr error,
) (ctrl.Result, error) {
	reason := mlflow.NonRetryableReason(valErr)
	metrics.IncReconcileError(server.Namespace, server.Name, reason)
	metrics.ObserveServer(
		server.Namespace,
		server.Name,
		EffectiveReplicas(&server.Spec),
		server.Status.ReadyReplicas,
		server.Status.AvailableReplicas,
		server.Status.UpdatedReplicas,
		mlflowv1alpha1.PhaseFailed,
	)
	r.emitWarning(server, reason, valErr.Error())
	if err := r.setErrorStatus(
		ctx,
		server,
		mlflowv1alpha1.PhaseFailed,
		reason,
		valErr.Error(),
		"Reconciliation halted until invalid specification is corrected",
	); err != nil {
		return ctrl.Result{}, err
	}

	// Permanent validation/API 422 error: do not spin controller-runtime's error retry backoff.
	return ctrl.Result{}, nil
}

func (r *MLflowServerReconciler) handleRenderError(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	renderErr error,
) (ctrl.Result, error) {
	var secretMissing *config.SecretNotFoundError
	if errors.As(renderErr, &secretMissing) {
		reason := "SecretNotFound"
		if secretMissing.Key != "" {
			reason = "SecretKeyNotFound"
		}
		metrics.IncReconcileError(server.Namespace, server.Name, reason)
		metrics.ObserveServer(
			server.Namespace,
			server.Name,
			EffectiveReplicas(&server.Spec),
			server.Status.ReadyReplicas,
			server.Status.AvailableReplicas,
			server.Status.UpdatedReplicas,
			mlflowv1alpha1.PhaseDegraded,
		)
		r.emitWarning(server, reason, renderErr.Error())
		if err := r.setErrorStatus(
			ctx,
			server,
			mlflowv1alpha1.PhaseDegraded,
			reason,
			renderErr.Error(),
			"Waiting for referenced Secret to exist with required keys",
		); err != nil {
			return ctrl.Result{}, err
		}

		return ctrl.Result{RequeueAfter: missingSecretRequeueDelay}, nil
	}

	if mlflow.IsNonRetryable(renderErr) {
		return r.handlePermanentFailure(ctx, server, renderErr)
	}

	metrics.IncReconcileError(server.Namespace, server.Name, "ConfigRenderError")
	return ctrl.Result{}, renderErr
}

func (r *MLflowServerReconciler) setErrorStatus(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	phase mlflowv1alpha1.MLflowServerPhase,
	reason string,
	errMsg string,
	progressMsg string,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur mlflowv1alpha1.MLflowServer
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: server.Namespace, Name: server.Name}, &cur); err != nil {
			return client.IgnoreNotFound(err)
		}
		before := cur.Status.DeepCopy()
		cur.Status.Phase = phase
		cur.Status.ObservedGeneration = cur.Generation
		cur.Status.Selector = labels.SelectorFromSet(ServerSelectorLabels(cur.Name)).String()
		meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
			Type:               mlflowv1alpha1.ConditionReady,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            errMsg,
			ObservedGeneration: cur.Generation,
		})
		meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
			Type:               mlflowv1alpha1.ConditionProgressing,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            progressMsg,
			ObservedGeneration: cur.Generation,
		})
		meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
			Type:               mlflowv1alpha1.ConditionDegraded,
			Status:             metav1.ConditionTrue,
			Reason:             reason,
			Message:            errMsg,
			ObservedGeneration: cur.Generation,
		})
		if equality.Semantic.DeepEqual(before, &cur.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, &cur)
	})
}

func (r *MLflowServerReconciler) reconcileServerService(ctx context.Context, server *mlflowv1alpha1.MLflowServer) error {
	key := types.NamespacedName{Namespace: server.Namespace, Name: server.Name}
	if !ServiceEnabled(&server.Spec) {
		var existing corev1.Service
		if err := r.Client.Get(ctx, key, &existing); err != nil {
			return client.IgnoreNotFound(err)
		}
		if metav1.IsControlledBy(&existing, server) {
			return client.IgnoreNotFound(r.Client.Delete(ctx, &existing))
		}
		return nil
	}

	desired, err := BuildServerService(server, r.Scheme)
	if err != nil {
		return err
	}
	return reconcileService(ctx, r.Client, server, desired)
}

func (r *MLflowServerReconciler) reconcileServerPDB(ctx context.Context, server *mlflowv1alpha1.MLflowServer) error {
	key := types.NamespacedName{Namespace: server.Namespace, Name: server.Name}
	if server.Spec.PodDisruptionBudget == nil || !server.Spec.PodDisruptionBudget.Enabled {
		var existing policyv1.PodDisruptionBudget
		if err := r.Client.Get(ctx, key, &existing); err != nil {
			return client.IgnoreNotFound(err)
		}
		if metav1.IsControlledBy(&existing, server) {
			return client.IgnoreNotFound(r.Client.Delete(ctx, &existing))
		}
		return nil
	}

	desired, err := BuildServerPDB(server, r.Scheme)
	if err != nil {
		return err
	}

	var existing policyv1.PodDisruptionBudget
	if err := r.Client.Get(ctx, key, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return r.Client.Create(ctx, desired)
		}
		return err
	}

	if !metav1.IsControlledBy(&existing, server) {
		return mlflow.NewNonRetryableError(
			"ResourceOwnershipConflict",
			fmt.Errorf(
				"existing PodDisruptionBudget %s/%s is not controlled by MLflowServer %s",
				existing.Namespace, existing.Name, server.Name,
			),
		)
	}

	if !equality.Semantic.DeepEqual(existing.Spec, desired.Spec) || !maps.Equal(existing.Labels, desired.Labels) {
		existing.Labels = maps.Clone(desired.Labels)
		existing.Spec = desired.Spec
		return r.Client.Update(ctx, &existing)
	}
	return nil
}

func (r *MLflowServerReconciler) listOwnedServerPods(ctx context.Context, server *mlflowv1alpha1.MLflowServer) ([]corev1.Pod, error) {
	var podList corev1.PodList
	if err := r.Client.List(ctx, &podList,
		client.InNamespace(server.Namespace),
		client.MatchingLabels(ServerSelectorLabels(server.Name)),
	); err != nil {
		return nil, fmt.Errorf("list MLflow server Pods: %w", err)
	}

	owned := make([]corev1.Pod, 0, len(podList.Items))
	for i := range podList.Items {
		if metav1.IsControlledBy(&podList.Items[i], server) {
			owned = append(owned, podList.Items[i])
		}
	}
	return owned, nil
}

func (r *MLflowServerReconciler) computeAndUpdateStatus(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	configHash string,
	podTemplateHash string,
	rollout RolloutResult,
	modelServingEnabled bool,
) (mlflowv1alpha1.MLflowServerPhase, error) {
	desired := EffectiveReplicas(&server.Spec)
	phase, readyCond, progCond, degradedCond := deriveStatusConditions(server, desired, rollout)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var cur mlflowv1alpha1.MLflowServer
		if err := r.apiReader().Get(ctx, types.NamespacedName{Namespace: server.Namespace, Name: server.Name}, &cur); err != nil {
			return client.IgnoreNotFound(err)
		}

		before := cur.Status.DeepCopy()

		cur.Status.Phase = phase
		cur.Status.ObservedGeneration = cur.Generation
		cur.Status.Replicas = rollout.TotalActive
		cur.Status.ReadyReplicas = rollout.ReadyActive
		cur.Status.AvailableReplicas = rollout.AvailableActive
		cur.Status.UpdatedReplicas = rollout.UpdatedActive
		cur.Status.Selector = labels.SelectorFromSet(ServerSelectorLabels(cur.Name)).String()
		cur.Status.PodTemplateHash = podTemplateHash
		cur.Status.ConfigHash = configHash
		cur.Status.ServiceEndpoint = EffectiveServiceEndpoint(&cur)

		readyCond.ObservedGeneration = cur.Generation
		progCond.ObservedGeneration = cur.Generation
		degradedCond.ObservedGeneration = cur.Generation
		meta.SetStatusCondition(&cur.Status.Conditions, readyCond)
		meta.SetStatusCondition(&cur.Status.Conditions, progCond)
		meta.SetStatusCondition(&cur.Status.Conditions, degradedCond)

		if !modelServingEnabled {
			cur.Status.ActiveModels = nil
			cur.Status.ActiveModelsCount = 0
			meta.RemoveStatusCondition(&cur.Status.Conditions, mlflowv1alpha1.ConditionModelSyncReady)
		} else if rollout.ReadyActive == 0 {
			meta.SetStatusCondition(&cur.Status.Conditions, metav1.Condition{
				Type:               mlflowv1alpha1.ConditionModelSyncReady,
				Status:             metav1.ConditionFalse,
				Reason:             "ServerNotReady",
				Message:            "Waiting for at least one MLflow tracking server Pod to become Ready before syncing models",
				ObservedGeneration: cur.Generation,
			})
		}

		if equality.Semantic.DeepEqual(before, &cur.Status) {
			return nil
		}
		return r.Client.Status().Update(ctx, &cur)
	})

	return phase, err
}

func deriveStatusConditions(
	server *mlflowv1alpha1.MLflowServer,
	desired int32,
	rollout RolloutResult,
) (mlflowv1alpha1.MLflowServerPhase, metav1.Condition, metav1.Condition, metav1.Condition) {
	if server.Spec.Paused {
		return derivePausedConditions(desired, rollout)
	}
	if desired == 0 {
		return deriveScaleZeroConditions(rollout)
	}

	fullyRolledOut := rollout.TotalActive == desired &&
		rollout.UpdatedActive == desired &&
		rollout.UpdatedAvailable == desired &&
		rollout.OutdatedActiveCount == 0 &&
		rollout.TerminatingCount == 0

	if fullyRolledOut {
		msg := fmt.Sprintf("%d/%d MLflow server Pods are available", rollout.AvailableActive, desired)
		return mlflowv1alpha1.PhaseRunning,
			makeCond(mlflowv1alpha1.ConditionReady, metav1.ConditionTrue, "AllReplicasAvailable", msg),
			makeCond(mlflowv1alpha1.ConditionProgressing, metav1.ConditionFalse, "Complete", "Rollout complete"),
			makeCond(mlflowv1alpha1.ConditionDegraded, metav1.ConditionFalse, reasonHealthy, "All desired replicas are healthy")
	}

	phase := mlflowv1alpha1.PhaseProgressing
	if rollout.ReadyActive == 0 {
		phase = mlflowv1alpha1.PhasePending
	}
	readyMsg := fmt.Sprintf("%d/%d Pods available (%d/%d updated)", rollout.AvailableActive, desired, rollout.UpdatedActive, desired)
	progMsg := fmt.Sprintf(
		"Reconciling MLflow server Pods (%d/%d updated, %d/%d available)",
		rollout.UpdatedActive, desired, rollout.AvailableActive, desired,
	)
	return phase,
		makeCond(mlflowv1alpha1.ConditionReady, metav1.ConditionFalse, "ReplicasNotReady", readyMsg),
		makeCond(mlflowv1alpha1.ConditionProgressing, metav1.ConditionTrue, "RollingOut", progMsg),
		makeCond(mlflowv1alpha1.ConditionDegraded, metav1.ConditionFalse, reasonHealthy, "Rollout in progress")
}

func derivePausedConditions(
	desired int32,
	rollout RolloutResult,
) (mlflowv1alpha1.MLflowServerPhase, metav1.Condition, metav1.Condition, metav1.Condition) {
	readyStatus := metav1.ConditionFalse
	if (desired == 0 && rollout.TotalActive == 0) || (desired > 0 && rollout.AvailableActive >= desired) {
		readyStatus = metav1.ConditionTrue
	}

	phase := mlflowv1alpha1.PhaseProgressing
	switch {
	case desired == 0 && rollout.TotalActive == 0:
		phase = mlflowv1alpha1.PhaseScaledToZero
	case desired > 0 && rollout.AvailableActive >= desired && rollout.OutdatedActiveCount == 0:
		phase = mlflowv1alpha1.PhaseRunning
	case desired > 0 && rollout.ReadyActive == 0:
		phase = mlflowv1alpha1.PhasePending
	}

	msg := fmt.Sprintf("Rollout paused (%d/%d available)", rollout.AvailableActive, desired)
	return phase,
		makeCond(mlflowv1alpha1.ConditionReady, readyStatus, reasonPaused, msg),
		makeCond(mlflowv1alpha1.ConditionProgressing, metav1.ConditionFalse, reasonPaused, "Rollout is paused by spec.paused"),
		makeCond(mlflowv1alpha1.ConditionDegraded, metav1.ConditionFalse, reasonPaused, "Rollout is paused")
}

func deriveScaleZeroConditions(
	rollout RolloutResult,
) (mlflowv1alpha1.MLflowServerPhase, metav1.Condition, metav1.Condition, metav1.Condition) {
	if rollout.TotalActive == 0 && rollout.TerminatingCount == 0 {
		return mlflowv1alpha1.PhaseScaledToZero,
			makeCond(mlflowv1alpha1.ConditionReady, metav1.ConditionTrue, reasonScaledToZero, "MLflowServer scaled to 0 replicas"),
			makeCond(mlflowv1alpha1.ConditionProgressing, metav1.ConditionFalse, reasonScaledToZero, "Desired replica count is 0"),
			makeCond(mlflowv1alpha1.ConditionDegraded, metav1.ConditionFalse, reasonHealthy, "No errors detected")
	}
	return mlflowv1alpha1.PhaseProgressing,
		makeCond(mlflowv1alpha1.ConditionReady, metav1.ConditionFalse, "ScalingDown", "Terminating remaining MLflow server Pods"),
		makeCond(mlflowv1alpha1.ConditionProgressing, metav1.ConditionTrue, "ScalingDown", "Scaling down to 0 replicas"),
		makeCond(mlflowv1alpha1.ConditionDegraded, metav1.ConditionFalse, reasonHealthy, "No errors detected")
}

func makeCond(condType string, status metav1.ConditionStatus, reason, msg string) metav1.Condition {
	return metav1.Condition{
		Type:    condType,
		Status:  status,
		Reason:  reason,
		Message: msg,
	}
}

func computeCurrentRolloutSnapshot(pods []corev1.Pod, desiredHash string, minReadySeconds int32, now time.Time) RolloutResult {
	var (
		updated     []*corev1.Pod
		outdated    []*corev1.Pod
		terminating int
	)
	for i := range pods {
		p := &pods[i]
		if p.DeletionTimestamp != nil {
			terminating++
			continue
		}
		if p.Status.Phase == corev1.PodFailed || p.Status.Phase == corev1.PodSucceeded {
			continue
		}
		if p.Labels[LabelPodTemplateHash] == desiredHash {
			updated = append(updated, p)
		} else {
			outdated = append(outdated, p)
		}
	}
	return computeRolloutMetrics(updated, outdated, terminating, minReadySeconds, now)
}

func ensureImmutableConfigSecret(ctx context.Context, c client.Client, desired *corev1.Secret) error {
	if err := c.Create(ctx, desired); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return nil
		}
		return fmt.Errorf("create immutable config Secret %s/%s: %w", desired.Namespace, desired.Name, err)
	}
	return nil
}

func reconcileService(
	ctx context.Context,
	c client.Client,
	owner *mlflowv1alpha1.MLflowServer,
	desired *corev1.Service,
) error {
	var existing corev1.Service
	key := types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}
	if err := c.Get(ctx, key, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			return c.Create(ctx, desired)
		}
		return err
	}

	if !metav1.IsControlledBy(&existing, owner) {
		return mlflow.NewNonRetryableError(
			"ResourceOwnershipConflict",
			fmt.Errorf("existing Service %s/%s is not controlled by MLflowServer %s", existing.Namespace, existing.Name, owner.Name),
		)
	}

	// Preserve immutable ClusterIP and assigned NodePorts unless explicitly specified.
	desiredCopy := desired.DeepCopy()
	desiredCopy.Spec.ClusterIP = existing.Spec.ClusterIP
	desiredCopy.Spec.ClusterIPs = existing.Spec.ClusterIPs
	if desiredCopy.Spec.Type == existing.Spec.Type && len(desiredCopy.Spec.Ports) == len(existing.Spec.Ports) {
		for i := range desiredCopy.Spec.Ports {
			if desiredCopy.Spec.Ports[i].NodePort == 0 {
				desiredCopy.Spec.Ports[i].NodePort = existing.Spec.Ports[i].NodePort
			}
		}
	}

	needsUpdate := !equality.Semantic.DeepDerivative(desiredCopy.Spec, existing.Spec) ||
		existing.Spec.Type != desiredCopy.Spec.Type ||
		!maps.Equal(existing.Labels, desiredCopy.Labels) ||
		!maps.Equal(existing.Annotations, desiredCopy.Annotations)
	if needsUpdate {
		existing.Labels = maps.Clone(desiredCopy.Labels)
		existing.Annotations = maps.Clone(desiredCopy.Annotations)
		existing.Spec.Type = desiredCopy.Spec.Type
		existing.Spec.Selector = maps.Clone(desiredCopy.Spec.Selector)
		existing.Spec.Ports = desiredCopy.Spec.Ports
		return c.Update(ctx, &existing)
	}
	return nil
}

func shortestPositiveDuration(a, b time.Duration) time.Duration {
	if a <= 0 {
		return b
	}
	if b <= 0 {
		return a
	}
	return min(a, b)
}

func (r *MLflowServerReconciler) apiReader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}
	return r.Client
}

func (r *MLflowServerReconciler) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *MLflowServerReconciler) emitWarning(server *mlflowv1alpha1.MLflowServer, reason, message string) {
	if r.Recorder != nil {
		r.Recorder.Eventf(server, nil, corev1.EventTypeWarning, reason, "Reconcile", message)
	}
}
