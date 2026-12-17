package controller

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/tools/events"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/metrics"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

const (
	modelSyncTickInterval = 5 * time.Second
	defaultSyncPeriod     = 60 * time.Second
)

// MLflowClientFactory constructs an MLflow REST API client for a specific MLflowServer instance.
type MLflowClientFactory func(ctx context.Context, server *mlflowv1alpha1.MLflowServer) (*mlflow.Client, error)

type syncState struct {
	lastRun    time.Time
	generation int64
	configHash string
}

// ModelSyncManager is a leader-elected background runnable that periodically synchronizes
// registered MLflow models into Kubernetes Deployments and Services for ready MLflowServer CRs.
type ModelSyncManager struct {
	Client        client.Client
	APIReader     client.Reader
	Scheme        *runtime.Scheme
	Recorder      events.EventRecorder
	ClientFactory MLflowClientFactory
	TickInterval  time.Duration
	Now           func() time.Time

	triggerCh  chan types.NamespacedName
	mu         sync.Mutex
	states     map[types.NamespacedName]syncState
	transports map[string]*http.Transport
}

// NewModelSyncManager constructs a ModelSyncManager wired to the Kubernetes manager client.
func NewModelSyncManager(
	c client.Client,
	apiReader client.Reader,
	scheme *runtime.Scheme,
	recorder events.EventRecorder,
) *ModelSyncManager {
	m := &ModelSyncManager{
		Client:       c,
		APIReader:    apiReader,
		Scheme:       scheme,
		Recorder:     recorder,
		TickInterval: modelSyncTickInterval,
		Now:          time.Now,
		triggerCh:    make(chan types.NamespacedName, 64),
		states:       make(map[types.NamespacedName]syncState),
		transports:   make(map[string]*http.Transport),
	}
	m.ClientFactory = m.defaultClientFactory
	return m
}

// NeedLeaderElection ensures model syncing only runs on the active leader replica.
func (m *ModelSyncManager) NeedLeaderElection() bool {
	return true
}

// Notify requests a model sync check for a specific MLflowServer (non-blocking).
// Immediate sync only fires if never synced before, or if Generation/ConfigHash changed.
func (m *ModelSyncManager) Notify(key types.NamespacedName) {
	if m == nil || m.triggerCh == nil {
		return
	}
	select {
	case m.triggerCh <- key:
	default:
	}
}

// Start runs the leader-elected sync loop until ctx is cancelled, ignoring shutdown cancellation cleanly.
func (m *ModelSyncManager) Start(ctx context.Context) error {
	logger := ctrl.Log.WithName("model-sync")
	interval := m.TickInterval
	if interval <= 0 {
		interval = modelSyncTickInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer m.closeAllTransports()

	logger.Info("starting leader-elected MLflow model sync manager", "tickInterval", interval.String())

	for {
		select {
		case <-ctx.Done():
			logger.Info("stopping MLflow model sync manager")
			return nil
		case key := <-m.triggerCh:
			m.syncKey(ctx, key)
		case <-ticker.C:
			m.syncAllDue(ctx)
		}
	}
}

func (m *ModelSyncManager) syncAllDue(ctx context.Context) {
	logger := ctrl.Log.WithName("model-sync")

	var list mlflowv1alpha1.MLflowServerList
	if err := m.Client.List(ctx, &list); err != nil {
		if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.Error(err, "failed to list MLflowServer objects during model sync tick")
		}
		return
	}

	liveKeys := make(map[types.NamespacedName]struct{}, len(list.Items))
	now := m.now()

	for i := range list.Items {
		server := &list.Items[i]
		key := types.NamespacedName{Namespace: server.Namespace, Name: server.Name}
		liveKeys[key] = struct{}{}

		if !isEligibleForModelSync(server) {
			if server.Spec.ModelServing == nil || !server.Spec.ModelServing.Enabled {
				m.clearKey(key)
			}
			metrics.PruneModelSync(server.Namespace, server.Name)
			continue
		}

		if !m.shouldSync(key, server, now) {
			continue
		}

		if err := m.SyncOne(ctx, server); err != nil && !errors.Is(err, context.Canceled) {
			logger.Error(err, "model sync failed", "namespace", server.Namespace, "name", server.Name)
		}
	}

	m.pruneDeadKeys(liveKeys)
}

func (m *ModelSyncManager) syncKey(ctx context.Context, key types.NamespacedName) {
	logger := ctrl.Log.WithName("model-sync")
	var server mlflowv1alpha1.MLflowServer
	if err := m.reader().Get(ctx, key, &server); err != nil {
		if apierrors.IsNotFound(err) {
			m.clearKey(key)
			metrics.PruneModelSync(key.Namespace, key.Name)
			return
		}
		if !errors.Is(err, context.Canceled) {
			logger.Error(err, "failed to fetch MLflowServer for triggered model sync", "key", key)
		}
		return
	}

	if !isEligibleForModelSync(&server) {
		if server.Spec.ModelServing == nil || !server.Spec.ModelServing.Enabled {
			m.clearKey(key)
		}
		metrics.PruneModelSync(server.Namespace, server.Name)
		return
	}

	if !m.shouldSync(key, &server, m.now()) {
		return
	}

	if err := m.SyncOne(ctx, &server); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error(err, "triggered model sync failed", "key", key)
	}
}

// SyncOne synchronizes registered models for a single MLflowServer instance, reconciling owned
// model Deployments and Services, pruning removed models, and updating status + Prometheus metrics.
func (m *ModelSyncManager) SyncOne(ctx context.Context, server *mlflowv1alpha1.MLflowServer) error {
	if !isEligibleForModelSync(server) {
		metrics.PruneModelSync(server.Namespace, server.Name)
		return nil
	}

	start := m.now()
	key := types.NamespacedName{Namespace: server.Namespace, Name: server.Name}
	m.markRun(key, start, server.Generation, server.Status.ConfigHash)

	factory := m.ClientFactory
	if factory == nil {
		factory = m.defaultClientFactory
	}

	apiClient, err := factory(ctx, server)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return m.recordSyncFailure(ctx, server, err)
	}

	candidates, err := apiClient.ListModelVersions(ctx, server.Spec.ModelServing.ModelNames...)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return m.recordSyncFailure(ctx, server, err)
	}

	// Re-fetch live CR after potentially slow external HTTP calls so we never re-create workloads
	// or overwrite status on a CR that was just disabled, scaled to 0, failed, or deleted.
	var liveServer mlflowv1alpha1.MLflowServer
	if err := m.reader().Get(ctx, key, &liveServer); err != nil {
		if apierrors.IsNotFound(err) || errors.Is(err, context.Canceled) {
			metrics.PruneModelSync(server.Namespace, server.Name)
			return nil
		}
		return m.recordSyncFailure(ctx, server, err)
	}
	if !isEligibleForModelSync(&liveServer) {
		metrics.PruneModelSync(liveServer.Namespace, liveServer.Name)
		return nil
	}

	selected := mlflow.FilterAndSelectModels(candidates, liveServer.Spec.ModelServing)
	servedStatuses, readyCount, err := m.reconcileSelectedModels(ctx, &liveServer, apiClient, selected)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil
		}
		return m.recordSyncFailure(ctx, &liveServer, err)
	}

	finished := m.now()
	duration := finished.Sub(start).Seconds()
	metrics.ObserveModelSync(liveServer.Namespace, liveServer.Name, len(servedStatuses), readyCount, duration, float64(finished.Unix()))

	err = m.updateModelSyncStatus(ctx, key, servedStatuses, &finished, metav1.Condition{
		Type:               mlflowv1alpha1.ConditionModelSyncReady,
		Status:             metav1.ConditionTrue,
		Reason:             "Synced",
		Message:            fmt.Sprintf("Synchronized %d model(s) (%d ready)", len(servedStatuses), readyCount),
		ObservedGeneration: liveServer.Generation,
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func (m *ModelSyncManager) reconcileSelectedModels(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	apiClient *mlflow.Client,
	selected []mlflow.Model,
) ([]mlflowv1alpha1.ServedModelStatus, int, error) {
	trackingURI := EffectiveServiceEndpoint(server)
	if trackingURI == "" {
		trackingURI = fmt.Sprintf(
			"http://%s.%s.svc.cluster.local:%d",
			server.Name, server.Namespace, EffectiveServerPort(&server.Spec),
		)
	}

	desiredDeployments := make(map[string]struct{}, len(selected))
	desiredServices := make(map[string]struct{}, len(selected))
	servedStatuses := make([]mlflowv1alpha1.ServedModelStatus, 0, len(selected))
	readyCount := 0

	serviceEnabled := server.Spec.ModelServing.Service == nil ||
		server.Spec.ModelServing.Service.Enabled == nil ||
		*server.Spec.ModelServing.Service.Enabled

	for _, model := range selected {
		status, depName, svcName, err := m.reconcileSingleModel(ctx, server, apiClient, model, trackingURI, serviceEnabled)
		if err != nil {
			return nil, 0, err
		}
		desiredDeployments[depName] = struct{}{}
		if svcName != "" {
			desiredServices[svcName] = struct{}{}
		}
		if status.State == "Ready" {
			readyCount++
		}
		servedStatuses = append(servedStatuses, status)
	}

	sort.Slice(servedStatuses, func(i, j int) bool {
		return servedStatuses[i].DeploymentName < servedStatuses[j].DeploymentName
	})

	if err := PruneModelWorkloads(ctx, m.Client, server, desiredDeployments, desiredServices); err != nil {
		return nil, 0, err
	}

	return servedStatuses, readyCount, nil
}

func (m *ModelSyncManager) reconcileSingleModel(
	ctx context.Context,
	server *mlflowv1alpha1.MLflowServer,
	apiClient *mlflow.Client,
	model mlflow.Model,
	trackingURI string,
	serviceEnabled bool,
) (mlflowv1alpha1.ServedModelStatus, string, string, error) {
	tags, warnings := mlflow.ParseOperatorTags(model.Tags)
	for _, w := range warnings {
		m.emitEvent(server, corev1.EventTypeWarning, "InvalidModelTag", fmt.Sprintf("model %s/%s: %s", model.Name, model.Version, w))
	}

	desiredDep, err := BuildModelDeployment(server, model, trackingURI, tags, m.Scheme)
	if err != nil {
		return mlflowv1alpha1.ServedModelStatus{}, "", "", err
	}

	liveDep, err := reconcileModelDeployment(ctx, m.Client, server, desiredDep)
	if err != nil {
		if server.Spec.ModelServing.UpdateModelDescription && !errors.Is(err, context.Canceled) {
			msg := fmt.Sprintf("MLflow operator failed to deploy version %s at %s", model.Version, m.now().UTC().Format(time.RFC3339))
			_ = apiClient.UpdateRegisteredModelDescription(ctx, model.Name, msg)
		}
		return mlflowv1alpha1.ServedModelStatus{}, "", "", err
	}

	var svcName string
	if serviceEnabled {
		desiredSvc, err := BuildModelService(server, desiredDep, m.Scheme)
		if err != nil {
			return mlflowv1alpha1.ServedModelStatus{}, "", "", err
		}
		if err := reconcileService(ctx, m.Client, server, desiredSvc); err != nil {
			return mlflowv1alpha1.ServedModelStatus{}, "", "", err
		}
		svcName = desiredSvc.Name
	}

	if server.Spec.ModelServing.UpdateModelDescription {
		msg := fmt.Sprintf(
			"MLflow operator deployed version %s as %s at %s",
			model.Version, desiredDep.Name, m.now().UTC().Format(time.RFC3339),
		)
		_ = apiClient.UpdateRegisteredModelDescription(ctx, model.Name, msg)
	}

	desiredReplicas := int32(1)
	if liveDep.Spec.Replicas != nil {
		desiredReplicas = *liveDep.Spec.Replicas
	}
	state := "Progressing"
	if liveDep.Status.ReadyReplicas >= desiredReplicas && desiredReplicas > 0 {
		state = "Ready"
	} else if desiredReplicas == 0 {
		state = reasonScaledToZero
	}

	return mlflowv1alpha1.ServedModelStatus{
		ModelName:      model.Name,
		ModelVersion:   model.Version,
		Stage:          model.Stage,
		DeploymentName: liveDep.Name,
		ServiceName:    svcName,
		Replicas:       desiredReplicas,
		ReadyReplicas:  liveDep.Status.ReadyReplicas,
		State:          state,
	}, desiredDep.Name, svcName, nil
}

func (m *ModelSyncManager) recordSyncFailure(ctx context.Context, server *mlflowv1alpha1.MLflowServer, syncErr error) error {
	if errors.Is(syncErr, context.Canceled) {
		return nil
	}
	reason := "SyncError"
	if mlflow.IsNonRetryable(syncErr) {
		reason = mlflow.NonRetryableReason(syncErr)
	}
	metrics.IncModelSyncError(server.Namespace, server.Name, reason)
	m.emitEvent(server, corev1.EventTypeWarning, "ModelSyncFailed", syncErr.Error())

	key := types.NamespacedName{Namespace: server.Namespace, Name: server.Name}
	_ = m.updateModelSyncStatus(ctx, key, nil, nil, metav1.Condition{
		Type:               mlflowv1alpha1.ConditionModelSyncReady,
		Status:             metav1.ConditionFalse,
		Reason:             reason,
		Message:            syncErr.Error(),
		ObservedGeneration: server.Generation,
	})
	return syncErr
}

func (m *ModelSyncManager) updateModelSyncStatus(
	ctx context.Context,
	key types.NamespacedName,
	models []mlflowv1alpha1.ServedModelStatus,
	syncTime *time.Time,
	cond metav1.Condition,
) error {
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		var current mlflowv1alpha1.MLflowServer
		if err := m.reader().Get(ctx, key, &current); err != nil {
			if apierrors.IsNotFound(err) {
				return nil
			}
			return err
		}

		// Guard against overwriting status after modelServing was disabled, CR deleted, or scaled to 0.
		if !isEligibleForModelSync(&current) {
			metrics.PruneModelSync(current.Namespace, current.Name)
			return nil
		}

		if models != nil {
			current.Status.ActiveModels = models
			current.Status.ActiveModelsCount = int32(len(models))
		}
		if syncTime != nil {
			t := metav1.NewTime(*syncTime)
			current.Status.LastModelSyncTime = &t
		}
		cond.ObservedGeneration = current.Generation
		meta.SetStatusCondition(&current.Status.Conditions, cond)

		return m.Client.Status().Update(ctx, &current)
	})
}

func (m *ModelSyncManager) defaultClientFactory(ctx context.Context, server *mlflowv1alpha1.MLflowServer) (*mlflow.Client, error) {
	endpoint := EffectiveServiceEndpoint(server)
	if endpoint == "" {
		return nil, mlflow.NewNonRetryableError(
			"ServiceDisabled",
			errors.New("modelServing requires spec.service.enabled=true so the operator can reach the MLflow tracking API"),
		)
	}

	opts := mlflow.ClientOptions{
		BaseURL: endpoint + "/api/2.0/mlflow",
	}

	var (
		caPEM      []byte
		caCacheKey string
	)
	if server.Spec.Auth != nil {
		if server.Spec.Auth.TrackingAuthSecretRef != nil {
			auth, err := loadTrackingAuth(ctx, m.Client, server.Namespace, server.Spec.Auth.TrackingAuthSecretRef)
			if err != nil {
				return nil, err
			}
			opts.Auth = auth
		}
		if server.Spec.Auth.TLS != nil && server.Spec.Auth.TLS.CASecretRef != nil {
			ref := server.Spec.Auth.TLS.CASecretRef
			var err error
			caPEM, caCacheKey, err = loadSecretKey(ctx, m.Client, server.Namespace, ref.Name, ref.Key)
			if err != nil {
				return nil, err
			}
		}
	}

	transport, err := m.getOrCreateTransport(caCacheKey, caPEM)
	if err != nil {
		return nil, err
	}
	opts.Transport = transport
	return mlflow.NewClient(opts)
}

func (m *ModelSyncManager) getOrCreateTransport(cacheKey string, caPEM []byte) (*http.Transport, error) {
	key := "default"
	if len(caPEM) > 0 {
		key = cacheKey
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if m.transports == nil {
		m.transports = make(map[string]*http.Transport)
	}
	if tr, ok := m.transports[key]; ok {
		return tr, nil
	}
	tr, err := mlflow.NewPooledTransport(caPEM)
	if err != nil {
		return nil, err
	}
	m.transports[key] = tr
	return tr, nil
}

func (m *ModelSyncManager) closeAllTransports() {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, tr := range m.transports {
		tr.CloseIdleConnections()
	}
	m.transports = make(map[string]*http.Transport)
}

func loadTrackingAuth(
	ctx context.Context,
	c client.Reader,
	namespace string,
	ref *mlflowv1alpha1.TrackingAuthSecretRef,
) (*mlflow.AuthCredentials, error) {
	var sec corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: ref.Name}, &sec); err != nil {
		return nil, fmt.Errorf("fetch tracking auth Secret %s/%s: %w", namespace, ref.Name, err)
	}

	if strings.TrimSpace(ref.TokenKey) != "" {
		tok, ok := sec.Data[ref.TokenKey]
		if !ok {
			return nil, mlflow.NewNonRetryableError(
				"SecretKeyNotFound",
				fmt.Errorf("secret %q missing token key %q", ref.Name, ref.TokenKey),
			)
		}
		return &mlflow.AuthCredentials{BearerToken: strings.TrimSpace(string(tok))}, nil
	}

	userKey := ref.UsernameKey
	if userKey == "" {
		userKey = "username"
	}
	passKey := ref.PasswordKey
	if passKey == "" {
		passKey = "password"
	}
	user, ok := sec.Data[userKey]
	if !ok {
		return nil, mlflow.NewNonRetryableError("SecretKeyNotFound", fmt.Errorf("secret %q missing username key %q", ref.Name, userKey))
	}
	pass, ok := sec.Data[passKey]
	if !ok {
		return nil, mlflow.NewNonRetryableError("SecretKeyNotFound", fmt.Errorf("secret %q missing password key %q", ref.Name, passKey))
	}
	return &mlflow.AuthCredentials{
		Username: strings.TrimSpace(string(user)),
		Password: strings.TrimSpace(string(pass)),
	}, nil
}

func loadSecretKey(ctx context.Context, c client.Reader, namespace, secretName, key string) ([]byte, string, error) {
	var sec corev1.Secret
	if err := c.Get(ctx, types.NamespacedName{Namespace: namespace, Name: secretName}, &sec); err != nil {
		return nil, "", fmt.Errorf("fetch Secret %s/%s: %w", namespace, secretName, err)
	}
	val, ok := sec.Data[key]
	if !ok {
		return nil, "", mlflow.NewNonRetryableError("SecretKeyNotFound", fmt.Errorf("secret %q missing key %q", secretName, key))
	}
	cacheKey := fmt.Sprintf("%s/%s:%s:%s:%s", namespace, secretName, key, sec.UID, sec.ResourceVersion)
	return val, cacheKey, nil
}

// PruneModelWorkloads deletes owned model Deployments and Services not present in desiredDeployments/desiredServices.
func PruneModelWorkloads(
	ctx context.Context,
	c client.Client,
	server *mlflowv1alpha1.MLflowServer,
	desiredDeployments map[string]struct{},
	desiredServices map[string]struct{},
) error {
	var depList appsv1.DeploymentList
	if err := c.List(ctx, &depList,
		client.InNamespace(server.Namespace),
		client.MatchingLabels(ModelOwnerLabels(server.Name)),
	); err != nil {
		return fmt.Errorf("list model Deployments: %w", err)
	}
	for i := range depList.Items {
		dep := &depList.Items[i]
		if !metav1.IsControlledBy(dep, server) {
			continue
		}
		if _, keep := desiredDeployments[dep.Name]; keep {
			continue
		}
		if err := c.Delete(ctx, dep); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale model Deployment %s/%s: %w", dep.Namespace, dep.Name, err)
		}
	}

	var svcList corev1.ServiceList
	if err := c.List(ctx, &svcList,
		client.InNamespace(server.Namespace),
		client.MatchingLabels(ModelOwnerLabels(server.Name)),
	); err != nil {
		return fmt.Errorf("list model Services: %w", err)
	}
	for i := range svcList.Items {
		svc := &svcList.Items[i]
		if !metav1.IsControlledBy(svc, server) {
			continue
		}
		if _, keep := desiredServices[svc.Name]; keep {
			continue
		}
		if err := c.Delete(ctx, svc); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete stale model Service %s/%s: %w", svc.Namespace, svc.Name, err)
		}
	}

	return nil
}

func reconcileModelDeployment(
	ctx context.Context,
	c client.Client,
	owner *mlflowv1alpha1.MLflowServer,
	desired *appsv1.Deployment,
) (*appsv1.Deployment, error) {
	var existing appsv1.Deployment
	key := types.NamespacedName{Namespace: desired.Namespace, Name: desired.Name}
	if err := c.Get(ctx, key, &existing); err != nil {
		if apierrors.IsNotFound(err) {
			if err := c.Create(ctx, desired); err != nil {
				return nil, fmt.Errorf("create model Deployment %s: %w", desired.Name, err)
			}
			return desired, nil
		}
		return nil, err
	}

	if !metav1.IsControlledBy(&existing, owner) {
		return nil, mlflow.NewNonRetryableError(
			"ResourceOwnershipConflict",
			fmt.Errorf("existing Deployment %s/%s is not controlled by MLflowServer %s", existing.Namespace, existing.Name, owner.Name),
		)
	}

	if modelDeploymentNeedsUpdate(&existing, desired) {
		existing.Labels = maps.Clone(desired.Labels)
		if existing.Annotations == nil {
			existing.Annotations = make(map[string]string, len(desired.Annotations))
		}
		// Merge managed annotations without wiping deployment.kubernetes.io/revision.
		maps.Copy(existing.Annotations, desired.Annotations)
		existing.Spec.Replicas = desired.Spec.Replicas
		existing.Spec.Template = desired.Spec.Template
		if err := c.Update(ctx, &existing); err != nil {
			return nil, fmt.Errorf("update model Deployment %s: %w", desired.Name, err)
		}
	}
	return &existing, nil
}

func modelDeploymentNeedsUpdate(existing, desired *appsv1.Deployment) bool {
	if !equality.Semantic.DeepEqual(existing.Spec.Replicas, desired.Spec.Replicas) ||
		!maps.Equal(existing.Labels, desired.Labels) {
		return true
	}
	for k, v := range desired.Annotations {
		if existing.Annotations[k] != v {
			return true
		}
	}
	ep := &existing.Spec.Template.Spec
	dp := &desired.Spec.Template.Spec
	if ep.ServiceAccountName != dp.ServiceAccountName ||
		!maps.Equal(ep.NodeSelector, dp.NodeSelector) ||
		!equality.Semantic.DeepEqual(ep.ImagePullSecrets, dp.ImagePullSecrets) ||
		!equality.Semantic.DeepEqual(ep.SecurityContext, dp.SecurityContext) ||
		len(ep.Containers) != len(dp.Containers) || len(dp.Containers) == 0 {
		return true
	}
	return modelContainerChanged(&ep.Containers[0], &dp.Containers[0])
}

func modelContainerChanged(ec, dc *corev1.Container) bool {
	return ec.Image != dc.Image ||
		ec.ImagePullPolicy != dc.ImagePullPolicy ||
		!equality.Semantic.DeepEqual(ec.Command, dc.Command) ||
		!equality.Semantic.DeepEqual(ec.Args, dc.Args) ||
		!equality.Semantic.DeepEqual(ec.Env, dc.Env) ||
		!equality.Semantic.DeepEqual(ec.Ports, dc.Ports) ||
		!equality.Semantic.DeepEqual(ec.Resources, dc.Resources) ||
		!equality.Semantic.DeepEqual(ec.SecurityContext, dc.SecurityContext) ||
		!probesEqual(ec.StartupProbe, dc.StartupProbe) ||
		!probesEqual(ec.ReadinessProbe, dc.ReadinessProbe) ||
		!probesEqual(ec.LivenessProbe, dc.LivenessProbe)
}

func probesEqual(a, b *corev1.Probe) bool {
	if (a == nil) != (b == nil) {
		return false
	}
	if a == nil {
		return true
	}
	return equality.Semantic.DeepDerivative(b, a) && equality.Semantic.DeepEqual(a.ProbeHandler, b.ProbeHandler)
}

func isEligibleForModelSync(server *mlflowv1alpha1.MLflowServer) bool {
	return server.DeletionTimestamp.IsZero() &&
		server.Spec.ModelServing != nil &&
		server.Spec.ModelServing.Enabled &&
		server.Status.Phase != mlflowv1alpha1.PhaseFailed &&
		server.Status.ReadyReplicas > 0
}

func (m *ModelSyncManager) shouldSync(key types.NamespacedName, server *mlflowv1alpha1.MLflowServer, now time.Time) bool {
	period := time.Duration(server.Spec.ModelServing.SyncPeriodSeconds) * time.Second
	if period <= 0 {
		period = defaultSyncPeriod
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	st, ok := m.states[key]
	if !ok {
		return true
	}
	if st.generation != server.Generation || st.configHash != server.Status.ConfigHash {
		return true
	}
	return now.Sub(st.lastRun) >= period
}

func (m *ModelSyncManager) markRun(key types.NamespacedName, ts time.Time, generation int64, configHash string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.states == nil {
		m.states = make(map[types.NamespacedName]syncState)
	}
	m.states[key] = syncState{
		lastRun:    ts,
		generation: generation,
		configHash: configHash,
	}
}

func (m *ModelSyncManager) clearKey(key types.NamespacedName) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.states, key)
}

func (m *ModelSyncManager) pruneDeadKeys(live map[types.NamespacedName]struct{}) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for k := range m.states {
		if _, ok := live[k]; !ok {
			delete(m.states, k)
			metrics.PruneModelSync(k.Namespace, k.Name)
		}
	}
}

func (m *ModelSyncManager) reader() client.Reader {
	if m.APIReader != nil {
		return m.APIReader
	}
	return m.Client
}

func (m *ModelSyncManager) now() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

func (m *ModelSyncManager) emitEvent(server *mlflowv1alpha1.MLflowServer, eventType, reason, message string) {
	if m.Recorder != nil {
		m.Recorder.Eventf(server, nil, eventType, reason, "ModelSync", message)
	}
}
