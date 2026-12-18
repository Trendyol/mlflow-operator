package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"strconv"
	"strings"

	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	policyv1 "k8s.io/api/policy/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/config"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

const (
	LabelAppName         = "app.kubernetes.io/name"
	LabelAppInstance     = "app.kubernetes.io/instance"
	LabelAppComponent    = "app.kubernetes.io/component"
	LabelAppManagedBy    = "app.kubernetes.io/managed-by"
	LabelPodTemplateHash = "mlflow.trendyol.com/pod-template-hash"
	LabelModelOwner      = "mlflow.trendyol.com/owner"
	LabelModelName       = "mlflow.trendyol.com/model-name"
	LabelModelVersion    = "mlflow.trendyol.com/model-version"

	//nolint:gosec // Kubernetes annotation key, not a credential.
	AnnotationConfigSecret = "mlflow.trendyol.com/config-secret"
	AnnotationPromScrape   = "prometheus.io/scrape"
	AnnotationPromPort     = "prometheus.io/port"
	AnnotationPromPath     = "prometheus.io/path"

	appNameMLflow = "mlflow"
	portNameHTTP  = "http"

	ComponentTrackingServer = "tracking-server"
	ComponentModelServing   = "model-serving"
	ManagedByOperator       = "mlflow-operator"

	defaultReadinessInitialDelay int32 = 5
	defaultReadinessPeriod       int32 = 10
	defaultReadinessTimeout      int32 = 5
	defaultReadinessFailure      int32 = 3

	defaultLivenessInitialDelay int32 = 15
	defaultLivenessPeriod       int32 = 20
	defaultLivenessTimeout      int32 = 5
	defaultLivenessFailure      int32 = 3

	defaultStartupPeriod  int32 = 5
	defaultStartupTimeout int32 = 5
	defaultStartupFailure int32 = 30
)

// ServerSelectorLabels returns the stable label selector shared by MLflowServer Pods, Service, PDB, and /scale.
func ServerSelectorLabels(serverName string) map[string]string {
	return map[string]string{
		LabelAppName:      appNameMLflow,
		LabelAppInstance:  serverName,
		LabelAppComponent: ComponentTrackingServer,
		LabelAppManagedBy: ManagedByOperator,
	}
}

// ModelOwnerLabels returns the labels selecting all model-serving resources owned by a specific MLflowServer.
func ModelOwnerLabels(serverName string) map[string]string {
	return map[string]string{
		LabelModelOwner:   serverName,
		LabelAppComponent: ComponentModelServing,
		LabelAppManagedBy: ManagedByOperator,
	}
}

// BuildServerPodTemplate constructs the desired PodTemplateSpec and its deterministic PodTemplateHash.
// Inactive feature flags (e.g. metrics.port/path when metrics.enabled=false) do not affect the template or hash.
func BuildServerPodTemplate(server *mlflowv1alpha1.MLflowServer, rendered *config.RenderedConfig) (corev1.PodTemplateSpec, string, error) {
	spec := &server.Spec
	port := EffectiveServerPort(spec)
	image := EffectiveServerImage(spec)
	pullPolicy := EffectivePullPolicy(spec.ImagePullPolicy)
	secretMode := config.SecretFileMode(spec.PodSecurityContext)

	podSecCtx := effectivePodSecurityContext(spec.PodSecurityContext)
	ctrSecCtx := effectiveContainerSecurityContext(spec.SecurityContext)

	volumes, mounts := buildServerVolumesAndMounts(spec, rendered, secretMode)
	envVars := buildServerEnvVars(spec, rendered)
	args := buildServerArgs(spec, rendered, port)

	command := spec.Command
	if len(command) == 0 {
		command = []string{appNameMLflow}
	}

	primaryContainer := corev1.Container{
		Name:            mlflowv1alpha1.PrimaryContainerName,
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Command:         command,
		Args:            args,
		Ports: []corev1.ContainerPort{
			{
				Name:          portNameHTTP,
				ContainerPort: port,
				Protocol:      corev1.ProtocolTCP,
			},
		},
		Env:             envVars,
		Resources:       spec.Resources,
		VolumeMounts:    mounts,
		SecurityContext: ctrSecCtx,
		StartupProbe:    buildHTTPProbe(probeSpecOrNil(spec.Probes, "startup"), port, defaultStartupProbeDefaults()),
		ReadinessProbe:  buildHTTPProbe(probeSpecOrNil(spec.Probes, "readiness"), port, defaultReadinessProbeDefaults()),
		LivenessProbe:   buildHTTPProbe(probeSpecOrNil(spec.Probes, "liveness"), port, defaultLivenessProbeDefaults()),
	}

	containers := make([]corev1.Container, 0, 1+len(spec.ExtraContainers))
	containers = append(containers, primaryContainer)
	for _, extra := range spec.ExtraContainers {
		containers = append(containers, convertSidecarContainer(extra, pullPolicy, ctrSecCtx))
	}

	initContainers := make([]corev1.Container, 0, len(spec.InitContainers))
	for _, initCtr := range spec.InitContainers {
		initContainers = append(initContainers, convertSidecarContainer(initCtr, pullPolicy, ctrSecCtx))
	}

	labels := make(map[string]string, len(spec.PodLabels)+5)
	maps.Copy(labels, spec.PodLabels)
	maps.Copy(labels, ServerSelectorLabels(server.Name))
	labels[config.LabelConfigHash] = rendered.ConfigHash

	annotations := make(map[string]string, len(spec.PodAnnotations)+4)
	maps.Copy(annotations, spec.PodAnnotations)
	annotations[AnnotationConfigSecret] = rendered.Secret.Name

	if spec.Metrics != nil && spec.Metrics.Enabled {
		metricsPort := spec.Metrics.Port
		if metricsPort == 0 {
			metricsPort = port
		}
		metricsPath := strings.TrimSpace(spec.Metrics.Path)
		if metricsPath == "" {
			metricsPath = mlflowv1alpha1.DefaultMetricsPath
		}
		annotations[AnnotationPromScrape] = "true"
		annotations[AnnotationPromPort] = strconv.Itoa(int(metricsPort))
		annotations[AnnotationPromPath] = metricsPath
	} else {
		delete(annotations, AnnotationPromScrape)
		delete(annotations, AnnotationPromPort)
		delete(annotations, AnnotationPromPath)
	}

	template := corev1.PodTemplateSpec{
		ObjectMeta: metav1.ObjectMeta{
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.PodSpec{
			ServiceAccountName:            spec.ServiceAccountName,
			ImagePullSecrets:              spec.ImagePullSecrets,
			SecurityContext:               podSecCtx,
			InitContainers:                initContainers,
			Containers:                    containers,
			Volumes:                       volumes,
			NodeSelector:                  spec.NodeSelector,
			Tolerations:                   spec.Tolerations,
			Affinity:                      spec.Affinity,
			TopologySpreadConstraints:     spec.TopologySpreadConstraints,
			PriorityClassName:             spec.PriorityClassName,
			TerminationGracePeriodSeconds: spec.TerminationGracePeriodSeconds,
		},
	}

	hash, err := computePodTemplateHash(&template)
	if err != nil {
		return corev1.PodTemplateSpec{}, "", err
	}
	template.Labels[LabelPodTemplateHash] = hash

	return template, hash, nil
}

// BuildServerPod creates a concrete owned Pod object from a PodTemplateSpec.
func BuildServerPod(
	server *mlflowv1alpha1.MLflowServer,
	template corev1.PodTemplateSpec,
	scheme *runtime.Scheme,
) (*corev1.Pod, error) {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			GenerateName: podGenerateNamePrefix(server.Name),
			Namespace:    server.Namespace,
			Labels:       maps.Clone(template.Labels),
			Annotations:  maps.Clone(template.Annotations),
		},
		Spec: *template.Spec.DeepCopy(),
	}

	if scheme != nil {
		if err := controllerutil.SetControllerReference(server, pod, scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on server Pod: %w", err)
		}
	}
	return pod, nil
}

// BuildServerService builds the desired Kubernetes Service fronting the MLflow tracking server.
func BuildServerService(server *mlflowv1alpha1.MLflowServer, scheme *runtime.Scheme) (*corev1.Service, error) {
	targetPort := EffectiveServerPort(&server.Spec)
	svcPort := targetPort
	svcType := corev1.ServiceTypeClusterIP
	var nodePort int32
	labels := ServerSelectorLabels(server.Name)
	var annotations map[string]string

	if server.Spec.Service != nil {
		if server.Spec.Service.Type != "" {
			svcType = server.Spec.Service.Type
		}
		if server.Spec.Service.Port > 0 {
			svcPort = server.Spec.Service.Port
		}
		if server.Spec.Service.NodePort != nil {
			nodePort = *server.Spec.Service.NodePort
		}
		if len(server.Spec.Service.Labels) > 0 {
			merged := make(map[string]string, len(server.Spec.Service.Labels)+len(labels))
			maps.Copy(merged, server.Spec.Service.Labels)
			maps.Copy(merged, labels)
			labels = merged
		}
		if len(server.Spec.Service.Annotations) > 0 {
			annotations = maps.Clone(server.Spec.Service.Annotations)
		}
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        server.Name,
			Namespace:   server.Namespace,
			Labels:      labels,
			Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			Type:     svcType,
			Selector: ServerSelectorLabels(server.Name),
			Ports: []corev1.ServicePort{
				{
					Name:       portNameHTTP,
					Protocol:   corev1.ProtocolTCP,
					Port:       svcPort,
					TargetPort: intstr.FromInt32(targetPort),
					NodePort:   nodePort,
				},
			},
		},
	}

	if scheme != nil {
		if err := controllerutil.SetControllerReference(server, svc, scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on server Service: %w", err)
		}
	}
	return svc, nil
}

// BuildServerPDB builds the desired PodDisruptionBudget when enabled.
func BuildServerPDB(server *mlflowv1alpha1.MLflowServer, scheme *runtime.Scheme) (*policyv1.PodDisruptionBudget, error) {
	pdbSpec := policyv1.PodDisruptionBudgetSpec{
		Selector: &metav1.LabelSelector{
			MatchLabels: ServerSelectorLabels(server.Name),
		},
	}

	if server.Spec.PodDisruptionBudget != nil {
		pdbSpec.MinAvailable = server.Spec.PodDisruptionBudget.MinAvailable
		pdbSpec.MaxUnavailable = server.Spec.PodDisruptionBudget.MaxUnavailable
	}
	if pdbSpec.MinAvailable == nil && pdbSpec.MaxUnavailable == nil {
		defaultMaxUnavail := intstr.FromInt32(1)
		pdbSpec.MaxUnavailable = &defaultMaxUnavail
	}

	pdb := &policyv1.PodDisruptionBudget{
		ObjectMeta: metav1.ObjectMeta{
			Name:      server.Name,
			Namespace: server.Namespace,
			Labels:    ServerSelectorLabels(server.Name),
		},
		Spec: pdbSpec,
	}

	if scheme != nil {
		if err := controllerutil.SetControllerReference(server, pdb, scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on PodDisruptionBudget: %w", err)
		}
	}
	return pdb, nil
}

// BuildModelDeployment builds an owned apps/v1.Deployment for a single synchronized MLflow model version.
func BuildModelDeployment(
	server *mlflowv1alpha1.MLflowServer,
	model mlflow.Model,
	trackingURI string,
	tags mlflow.OperatorTags,
	scheme *runtime.Scheme,
) (*appsv1.Deployment, error) {
	ms := server.Spec.ModelServing
	depName := mlflow.SanitizeModelDeploymentName(server.Name, model.Name, model.Version)
	replicas := effectiveModelReplicas(ms, tags)
	selectorLabels, podLabels := buildModelLabels(server.Name, depName, model)
	container := buildModelContainer(server, model, trackingURI, tags)

	saName := ms.ServiceAccountName
	if saName == "" {
		saName = server.Spec.ServiceAccountName
	}

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      depName,
			Namespace: server.Namespace,
			Labels:    podLabels,
			Annotations: map[string]string{
				LabelModelName:                    model.Name,
				LabelModelVersion:                 model.Version,
				"mlflow.trendyol.com/model-stage": model.Stage,
			},
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: &replicas,
			Selector: &metav1.LabelSelector{MatchLabels: selectorLabels},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: podLabels},
				Spec: corev1.PodSpec{
					ServiceAccountName: saName,
					ImagePullSecrets:   server.Spec.ImagePullSecrets,
					SecurityContext:    effectivePodSecurityContext(server.Spec.PodSecurityContext),
					NodeSelector:       ms.NodeSelector,
					Containers:         []corev1.Container{container},
				},
			},
		},
	}

	if scheme != nil {
		if err := controllerutil.SetControllerReference(server, dep, scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on model Deployment: %w", err)
		}
	}
	return dep, nil
}

func effectiveModelReplicas(ms *mlflowv1alpha1.ModelServingSpec, tags mlflow.OperatorTags) int32 {
	replicas := int32(1)
	if ms.Replicas != nil {
		replicas = *ms.Replicas
	}
	if tags.Replicas != nil {
		replicas = *tags.Replicas
	}
	return replicas
}

func buildModelLabels(serverName, depName string, model mlflow.Model) (map[string]string, map[string]string) {
	labels := ModelOwnerLabels(serverName)
	labels["app.kubernetes.io/part-of"] = depName
	labels[LabelModelName] = sanitizeLabelValue(model.Name)
	labels[LabelModelVersion] = sanitizeLabelValue(model.Version)

	selectorLabels := map[string]string{
		LabelAppName:      "mlflow-model",
		LabelAppInstance:  depName,
		LabelAppComponent: ComponentModelServing,
		LabelAppManagedBy: ManagedByOperator,
		LabelModelOwner:   serverName,
	}

	podLabels := make(map[string]string, len(labels)+len(selectorLabels))
	maps.Copy(podLabels, labels)
	maps.Copy(podLabels, selectorLabels)
	return selectorLabels, podLabels
}

func buildModelContainer(
	server *mlflowv1alpha1.MLflowServer,
	model mlflow.Model,
	trackingURI string,
	tags mlflow.OperatorTags,
) corev1.Container {
	ms := server.Spec.ModelServing
	image := strings.TrimSpace(ms.Image)
	if image == "" {
		image = EffectiveServerImage(&server.Spec)
	}
	pullPolicy := EffectivePullPolicy(ms.ImagePullPolicy)
	if ms.ImagePullPolicy == "" {
		pullPolicy = EffectivePullPolicy(server.Spec.ImagePullPolicy)
	}
	envManager := ms.EnvManager
	if envManager == "" {
		envManager = "local"
	}
	port := ms.Port
	if port == 0 {
		port = mlflowv1alpha1.DefaultModelServingPort
	}

	envVars := make([]corev1.EnvVar, 0, 1+len(ms.ExtraEnv))
	envVars = append(envVars, corev1.EnvVar{Name: "MLFLOW_TRACKING_URI", Value: trackingURI})
	for _, ev := range ms.ExtraEnv {
		envVars = append(envVars, convertEnvVar(ev))
	}

	command := []string{appNameMLflow}
	if strings.TrimSpace(ms.Image) == "" && len(server.Spec.Command) > 0 {
		command = server.Spec.Command
	}

	safeModelName := escapeKubeletVar(model.Name)
	safeModelVersion := escapeKubeletVar(model.Version)

	return corev1.Container{
		Name:            "model",
		Image:           image,
		ImagePullPolicy: pullPolicy,
		Command:         command,
		Args: []string{
			"models", "serve",
			"-m", fmt.Sprintf("models:/%s/%s", safeModelName, safeModelVersion),
			"--host", "0.0.0.0",
			"--port", strconv.Itoa(int(port)),
			"--env-manager", envManager,
		},
		Ports: []corev1.ContainerPort{
			{Name: portNameHTTP, ContainerPort: port, Protocol: corev1.ProtocolTCP},
		},
		Env:             envVars,
		Resources:       mergeModelResources(ms.DefaultResources, tags),
		SecurityContext: effectiveContainerSecurityContext(server.Spec.SecurityContext),
		StartupProbe:    buildHTTPProbe(probeSpecOrNil(ms.Probes, "startup"), port, defaultStartupProbeDefaults()),
		ReadinessProbe:  buildHTTPProbe(probeSpecOrNil(ms.Probes, "readiness"), port, defaultReadinessProbeDefaults()),
		LivenessProbe:   buildHTTPProbe(probeSpecOrNil(ms.Probes, "liveness"), port, defaultLivenessProbeDefaults()),
	}
}

func escapeKubeletVar(raw string) string {
	return strings.ReplaceAll(raw, "$", "$$")
}

// BuildModelService builds an owned Kubernetes Service fronting a served model Deployment.
func BuildModelService(
	server *mlflowv1alpha1.MLflowServer,
	dep *appsv1.Deployment,
	scheme *runtime.Scheme,
) (*corev1.Service, error) {
	ms := server.Spec.ModelServing
	port := ms.Port
	if port == 0 {
		port = mlflowv1alpha1.DefaultModelServingPort
	}

	svcType := corev1.ServiceTypeClusterIP
	var annotations map[string]string
	if ms.Service != nil {
		if ms.Service.Type != "" {
			svcType = ms.Service.Type
		}
		if len(ms.Service.Annotations) > 0 {
			annotations = maps.Clone(ms.Service.Annotations)
		}
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        dep.Name,
			Namespace:   dep.Namespace,
			Labels:      maps.Clone(dep.Labels),
			Annotations: annotations,
		},
		Spec: corev1.ServiceSpec{
			Type:     svcType,
			Selector: maps.Clone(dep.Spec.Selector.MatchLabels),
			Ports: []corev1.ServicePort{
				{
					Name:       portNameHTTP,
					Protocol:   corev1.ProtocolTCP,
					Port:       port,
					TargetPort: intstr.FromInt32(port),
				},
			},
		},
	}

	if scheme != nil {
		if err := controllerutil.SetControllerReference(server, svc, scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on model Service: %w", err)
		}
	}
	return svc, nil
}

// EffectiveServerPort returns the configured server port or the default (5000).
func EffectiveServerPort(spec *mlflowv1alpha1.MLflowServerSpec) int32 {
	if spec.Port > 0 {
		return spec.Port
	}
	return mlflowv1alpha1.DefaultServerPort
}

// EffectiveServerImage returns the configured server image or the default official MLflow image.
func EffectiveServerImage(spec *mlflowv1alpha1.MLflowServerSpec) string {
	if strings.TrimSpace(spec.Image) != "" {
		return strings.TrimSpace(spec.Image)
	}
	return mlflowv1alpha1.DefaultServerImage
}

// EffectivePullPolicy returns the configured ImagePullPolicy or PullIfNotPresent.
func EffectivePullPolicy(p corev1.PullPolicy) corev1.PullPolicy {
	if p != "" {
		return p
	}
	return corev1.PullIfNotPresent
}

// EffectiveReplicas returns the desired replica count (default 1).
func EffectiveReplicas(spec *mlflowv1alpha1.MLflowServerSpec) int32 {
	if spec.Replicas != nil {
		return *spec.Replicas
	}
	return 1
}

// ServiceEnabled reports whether the operator manages a Service for the MLflow tracking server.
func ServiceEnabled(spec *mlflowv1alpha1.MLflowServerSpec) bool {
	return spec.Service == nil || spec.Service.Enabled == nil || *spec.Service.Enabled
}

// EffectiveServiceEndpoint returns the cluster-internal HTTP URL of the managed MLflow Service.
func EffectiveServiceEndpoint(server *mlflowv1alpha1.MLflowServer) string {
	if !ServiceEnabled(&server.Spec) {
		return ""
	}
	svcPort := EffectiveServerPort(&server.Spec)
	if server.Spec.Service != nil && server.Spec.Service.Port > 0 {
		svcPort = server.Spec.Service.Port
	}
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", server.Name, server.Namespace, svcPort)
}

func buildServerArgs(spec *mlflowv1alpha1.MLflowServerSpec, rendered *config.RenderedConfig, port int32) []string {
	workers := spec.Workers
	if workers == 0 {
		workers = 4
	}
	serveArtifacts := true
	if spec.ArtifactStore.ServeArtifacts != nil {
		serveArtifacts = *spec.ArtifactStore.ServeArtifacts
	}

	args := []string{
		"server",
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(int(port)),
		"--workers", strconv.Itoa(int(workers)),
		"--backend-store-uri", "$(" + config.BackendStoreURIKey + ")",
	}

	switch {
	case spec.ArtifactStore.ArtifactsOnly:
		args = append(args, "--artifacts-only")
		if rendered.ArtifactRoot != "" {
			args = append(args, "--artifacts-destination", rendered.ArtifactRoot)
		}
	case serveArtifacts:
		args = append(args, "--serve-artifacts")
		if rendered.ArtifactRoot != "" {
			args = append(args, "--artifacts-destination", rendered.ArtifactRoot)
		}
	default:
		args = append(args, "--no-serve-artifacts")
		if rendered.ArtifactRoot != "" {
			args = append(args, "--default-artifact-root", rendered.ArtifactRoot)
		}
	}

	if strings.TrimSpace(spec.GunicornOpts) != "" {
		args = append(args, "--gunicorn-opts", spec.GunicornOpts)
	}

	args = append(args, spec.ExtraArgs...)
	return args
}

func buildServerEnvVars(spec *mlflowv1alpha1.MLflowServerSpec, rendered *config.RenderedConfig) []corev1.EnvVar {
	secretName := rendered.Secret.Name
	env := []corev1.EnvVar{
		{
			Name:  "MLFLOW_CONFIG_PATH",
			Value: config.ConfigMountPath + "/" + config.ConfigJSONKey,
		},
		{
			Name: config.BackendStoreURIKey,
			ValueFrom: &corev1.EnvVarSource{
				SecretKeyRef: &corev1.SecretKeySelector{
					LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
					Key:                  config.BackendStoreURIKey,
				},
			},
		},
	}

	if spec.ArtifactStore.Type == mlflowv1alpha1.ArtifactStoreTypeS3 && spec.ArtifactStore.S3 != nil {
		if spec.ArtifactStore.S3.EndpointURL != "" {
			env = append(env, corev1.EnvVar{Name: "MLFLOW_S3_ENDPOINT_URL", Value: spec.ArtifactStore.S3.EndpointURL})
		}
		if spec.ArtifactStore.S3.Region != "" {
			env = append(env, corev1.EnvVar{Name: "AWS_DEFAULT_REGION", Value: spec.ArtifactStore.S3.Region})
		}
		if spec.ArtifactStore.S3.IgnoreTLS {
			env = append(env, corev1.EnvVar{Name: "MLFLOW_S3_IGNORE_TLS", Value: "true"})
		}
		if rendered.HasS3Credentials {
			env = append(env,
				secretKeyEnv(config.AWSAccessKeyIDKey, secretName, config.AWSAccessKeyIDKey),
				secretKeyEnv(config.AWSSecretAccessKeyKey, secretName, config.AWSSecretAccessKeyKey),
			)
		}
	}

	if rendered.HasGCPCredentials {
		env = append(env, corev1.EnvVar{
			Name:  "GOOGLE_APPLICATION_CREDENTIALS",
			Value: config.GCPCredentialsMountPath + "/" + config.GCPCredentialsKey,
		})
	}

	if rendered.HasAzureCreds {
		env = append(env, secretKeyEnv(config.AzureConnStringKey, secretName, config.AzureConnStringKey))
	}

	if rendered.HasTLSCA {
		caPath := config.TLSMountPath + "/" + config.TLSCAKey
		env = append(env,
			corev1.EnvVar{Name: "SSL_CERT_FILE", Value: caPath},
			corev1.EnvVar{Name: "REQUESTS_CA_BUNDLE", Value: caPath},
		)
		if spec.BackendStore.Type == mlflowv1alpha1.BackendStoreTypePostgreSQL {
			env = append(env, corev1.EnvVar{Name: "PGSSLROOTCERT", Value: caPath})
		}
	}

	for _, se := range spec.SecretEnv {
		env = append(env, secretKeyEnv(se.Name, se.SecretKeyRef.Name, se.SecretKeyRef.Key))
	}

	for _, ev := range spec.ExtraEnv {
		env = append(env, convertEnvVar(ev))
	}

	return env
}

func buildServerVolumesAndMounts(
	spec *mlflowv1alpha1.MLflowServerSpec,
	rendered *config.RenderedConfig,
	secretMode int32,
) ([]corev1.Volume, []corev1.VolumeMount) {
	volumes := []corev1.Volume{
		secretKeyVolume(config.ConfigVolumeName, rendered.Secret.Name, config.ConfigJSONKey, secretMode),
	}
	mounts := []corev1.VolumeMount{
		{Name: config.ConfigVolumeName, MountPath: config.ConfigMountPath, ReadOnly: true},
	}

	if vol, mountPath, ok := buildDataVolume(spec); ok {
		volumes = append(volumes, vol)
		mounts = append(mounts, corev1.VolumeMount{Name: config.DataVolumeName, MountPath: mountPath})
	}

	if rendered.HasGCPCredentials {
		gcpVol := secretKeyVolume(config.GCPCredentialsVolumeName, rendered.Secret.Name, config.GCPCredentialsKey, secretMode)
		volumes = append(volumes, gcpVol)
		mounts = append(mounts, corev1.VolumeMount{
			Name:      config.GCPCredentialsVolumeName,
			MountPath: config.GCPCredentialsMountPath,
			ReadOnly:  true,
		})
	}

	if rendered.HasTLSCA {
		volumes = append(volumes, secretKeyVolume(config.TLSVolumeName, rendered.Secret.Name, config.TLSCAKey, secretMode))
		mounts = append(mounts, corev1.VolumeMount{
			Name:      config.TLSVolumeName,
			MountPath: config.TLSMountPath,
			ReadOnly:  true,
		})
	}

	mode := secretMode
	for _, sm := range spec.SecretMounts {
		volumes = append(volumes, corev1.Volume{
			Name: sm.Name,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  sm.SecretName,
					DefaultMode: &mode,
					Items:       sm.Items,
				},
			},
		})
		mounts = append(mounts, corev1.VolumeMount{Name: sm.Name, MountPath: sm.MountPath, ReadOnly: true})
	}

	for _, ev := range spec.ExtraVolumes {
		volumes = append(volumes, convertExtraVolume(ev))
	}
	mounts = append(mounts, spec.ExtraVolumeMounts...)

	return volumes, mounts
}

func secretKeyVolume(volName, secretName, key string, mode int32) corev1.Volume {
	m := mode
	return corev1.Volume{
		Name: volName,
		VolumeSource: corev1.VolumeSource{
			Secret: &corev1.SecretVolumeSource{
				SecretName:  secretName,
				DefaultMode: &m,
				Items:       []corev1.KeyToPath{{Key: key, Path: key}},
			},
		},
	}
}

func buildDataVolume(spec *mlflowv1alpha1.MLflowServerSpec) (corev1.Volume, string, bool) {
	backendType := spec.BackendStore.Type
	if backendType == "" {
		backendType = mlflowv1alpha1.BackendStoreTypeSQLite
	}
	artifactType := spec.ArtifactStore.Type
	if artifactType == "" {
		artifactType = mlflowv1alpha1.ArtifactStoreTypeLocal
	}
	if backendType != mlflowv1alpha1.BackendStoreTypeSQLite && artifactType != mlflowv1alpha1.ArtifactStoreTypeLocal {
		return corev1.Volume{}, "", false
	}

	mountPath := config.DataMountPath
	if backendType != mlflowv1alpha1.BackendStoreTypeSQLite &&
		artifactType == mlflowv1alpha1.ArtifactStoreTypeLocal &&
		spec.ArtifactStore.Local != nil &&
		strings.TrimSpace(spec.ArtifactStore.Local.Path) != "" {
		mountPath = path.Clean(strings.TrimSpace(spec.ArtifactStore.Local.Path))
	}

	if artifactType == mlflowv1alpha1.ArtifactStoreTypeLocal &&
		spec.ArtifactStore.Local != nil &&
		strings.TrimSpace(spec.ArtifactStore.Local.ExistingClaim) != "" {
		return corev1.Volume{
			Name: config.DataVolumeName,
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: strings.TrimSpace(spec.ArtifactStore.Local.ExistingClaim),
				},
			},
		}, mountPath, true
	}

	return corev1.Volume{
		Name:         config.DataVolumeName,
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}, mountPath, true
}

func convertExtraVolume(v mlflowv1alpha1.ExtraVolume) corev1.Volume {
	return corev1.Volume{
		Name: v.Name,
		VolumeSource: corev1.VolumeSource{
			EmptyDir:              v.EmptyDir,
			ConfigMap:             v.ConfigMap,
			Secret:                v.Secret,
			PersistentVolumeClaim: v.PersistentVolumeClaim,
			Projected:             v.Projected,
		},
	}
}

func convertSidecarContainer(
	c mlflowv1alpha1.SidecarContainerSpec,
	defaultPull corev1.PullPolicy,
	_ *corev1.SecurityContext,
) corev1.Container {
	pullPolicy := c.ImagePullPolicy
	if pullPolicy == "" {
		pullPolicy = defaultPull
	}
	secCtx := effectiveContainerSecurityContext(c.SecurityContext)

	env := make([]corev1.EnvVar, 0, len(c.Env))
	for _, ev := range c.Env {
		env = append(env, convertEnvVar(ev))
	}

	return corev1.Container{
		Name:            strings.TrimSpace(c.Name),
		Image:           strings.TrimSpace(c.Image),
		ImagePullPolicy: pullPolicy,
		Command:         c.Command,
		Args:            c.Args,
		WorkingDir:      c.WorkingDir,
		Env:             env,
		Ports:           c.Ports,
		Resources:       c.Resources,
		VolumeMounts:    c.VolumeMounts,
		SecurityContext: secCtx,
	}
}

func convertEnvVar(ev mlflowv1alpha1.EnvVar) corev1.EnvVar {
	out := corev1.EnvVar{
		Name:  ev.Name,
		Value: ev.Value,
	}
	if ev.ValueFrom != nil {
		out.ValueFrom = &corev1.EnvVarSource{}
		if ev.ValueFrom.SecretKeyRef != nil {
			out.ValueFrom.SecretKeyRef = &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: ev.ValueFrom.SecretKeyRef.Name},
				Key:                  ev.ValueFrom.SecretKeyRef.Key,
			}
		}
		if ev.ValueFrom.ConfigMapKeyRef != nil {
			out.ValueFrom.ConfigMapKeyRef = &corev1.ConfigMapKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: ev.ValueFrom.ConfigMapKeyRef.Name},
				Key:                  ev.ValueFrom.ConfigMapKeyRef.Key,
			}
		}
		if ev.ValueFrom.FieldRef != nil {
			out.ValueFrom.FieldRef = ev.ValueFrom.FieldRef.DeepCopy()
		}
	}
	return out
}

func secretKeyEnv(name, secretName, key string) corev1.EnvVar {
	return corev1.EnvVar{
		Name: name,
		ValueFrom: &corev1.EnvVarSource{
			SecretKeyRef: &corev1.SecretKeySelector{
				LocalObjectReference: corev1.LocalObjectReference{Name: secretName},
				Key:                  key,
			},
		},
	}
}

func effectivePodSecurityContext(custom *corev1.PodSecurityContext) *corev1.PodSecurityContext {
	var out *corev1.PodSecurityContext
	if custom != nil {
		out = custom.DeepCopy()
	} else {
		out = &corev1.PodSecurityContext{}
	}
	if out.RunAsNonRoot == nil {
		runAsNonRoot := true
		out.RunAsNonRoot = &runAsNonRoot
	}
	if out.SeccompProfile == nil {
		out.SeccompProfile = &corev1.SeccompProfile{
			Type: corev1.SeccompProfileTypeRuntimeDefault,
		}
	}
	return out
}

func effectiveContainerSecurityContext(custom *corev1.SecurityContext) *corev1.SecurityContext {
	var out *corev1.SecurityContext
	if custom != nil {
		out = custom.DeepCopy()
	} else {
		out = &corev1.SecurityContext{}
	}
	if out.AllowPrivilegeEscalation == nil {
		allowPrivEsc := false
		out.AllowPrivilegeEscalation = &allowPrivEsc
	}
	if out.Capabilities == nil {
		out.Capabilities = &corev1.Capabilities{
			Drop: []corev1.Capability{"ALL"},
		}
	}
	return out
}

type probeDefaults struct {
	initialDelay int32
	period       int32
	timeout      int32
	failure      int32
	enabled      bool
}

func defaultReadinessProbeDefaults() probeDefaults {
	return probeDefaults{
		initialDelay: defaultReadinessInitialDelay,
		period:       defaultReadinessPeriod,
		timeout:      defaultReadinessTimeout,
		failure:      defaultReadinessFailure,
		enabled:      true,
	}
}

func defaultLivenessProbeDefaults() probeDefaults {
	return probeDefaults{
		initialDelay: defaultLivenessInitialDelay,
		period:       defaultLivenessPeriod,
		timeout:      defaultLivenessTimeout,
		failure:      defaultLivenessFailure,
		enabled:      true,
	}
}

func defaultStartupProbeDefaults() probeDefaults {
	return probeDefaults{
		period:  defaultStartupPeriod,
		timeout: defaultStartupTimeout,
		failure: defaultStartupFailure,
		enabled: false,
	}
}

func probeSpecOrNil(probes *mlflowv1alpha1.ProbesSpec, kind string) *mlflowv1alpha1.ProbeSpec {
	if probes == nil {
		return nil
	}
	switch kind {
	case "startup":
		return probes.Startup
	case "readiness":
		return probes.Readiness
	case "liveness":
		return probes.Liveness
	default:
		return nil
	}
}

func buildHTTPProbe(p *mlflowv1alpha1.ProbeSpec, port int32, defaults probeDefaults) *corev1.Probe {
	enabled := defaults.enabled
	if p != nil {
		enabled = true
		if p.Enabled != nil {
			enabled = *p.Enabled
		}
	}
	if !enabled {
		return nil
	}

	path := mlflowv1alpha1.DefaultHealthPath
	initialDelay := defaults.initialDelay
	period := defaults.period
	timeout := defaults.timeout
	success := int32(1)
	failure := defaults.failure

	if p != nil {
		if strings.TrimSpace(p.Path) != "" {
			path = strings.TrimSpace(p.Path)
		}
		if p.InitialDelaySeconds > 0 {
			initialDelay = p.InitialDelaySeconds
		}
		if p.PeriodSeconds > 0 {
			period = p.PeriodSeconds
		}
		if p.TimeoutSeconds > 0 {
			timeout = p.TimeoutSeconds
		}
		if p.SuccessThreshold > 0 {
			success = p.SuccessThreshold
		}
		if p.FailureThreshold > 0 {
			failure = p.FailureThreshold
		}
	}

	return &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{
				Path:   path,
				Port:   intstr.FromInt32(port),
				Scheme: corev1.URISchemeHTTP,
			},
		},
		InitialDelaySeconds: initialDelay,
		PeriodSeconds:       period,
		TimeoutSeconds:      timeout,
		SuccessThreshold:    success,
		FailureThreshold:    failure,
	}
}

func mergeModelResources(base corev1.ResourceRequirements, tags mlflow.OperatorTags) corev1.ResourceRequirements {
	out := *base.DeepCopy()
	if tags.CPURequest != nil || tags.MemoryRequest != nil {
		if out.Requests == nil {
			out.Requests = corev1.ResourceList{}
		}
		if tags.CPURequest != nil {
			out.Requests[corev1.ResourceCPU] = *tags.CPURequest
		}
		if tags.MemoryRequest != nil {
			out.Requests[corev1.ResourceMemory] = *tags.MemoryRequest
		}
	}
	if tags.CPULimit != nil || tags.MemoryLimit != nil {
		if out.Limits == nil {
			out.Limits = corev1.ResourceList{}
		}
		if tags.CPULimit != nil {
			out.Limits[corev1.ResourceCPU] = *tags.CPULimit
		}
		if tags.MemoryLimit != nil {
			out.Limits[corev1.ResourceMemory] = *tags.MemoryLimit
		}
	}
	return out
}

func computePodTemplateHash(template *corev1.PodTemplateSpec) (string, error) {
	clone := template.DeepCopy()
	delete(clone.Labels, LabelPodTemplateHash)

	raw, err := json.Marshal(clone)
	if err != nil {
		return "", fmt.Errorf("marshal pod template for hashing: %w", err)
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:5]), nil
}

func podGenerateNamePrefix(serverName string) string {
	// Leave room for 5-char random suffix generated by apiserver + '-'.
	const maxPrefix = 57
	name := serverName
	if len(name) > maxPrefix {
		name = strings.TrimRight(name[:maxPrefix], "-.")
	}
	return name + "-"
}

func sanitizeLabelValue(v string) string {
	var b strings.Builder
	for i := range len(v) {
		ch := v[i]
		ok := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') || (ch >= '0' && ch <= '9') || ch == '-' || ch == '_' || ch == '.'
		if ok {
			b.WriteByte(ch)
		} else {
			b.WriteByte('-')
		}
	}
	res := strings.Trim(b.String(), "-_.")
	if len(res) > 63 {
		res = strings.Trim(res[:63], "-_.")
	}
	return res
}
