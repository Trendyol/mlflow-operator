package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"path"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/intstr"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

const (
	ConfigMountPath     = "/etc/mlflow/config"
	ConfigVolumeName    = "mlflow-config"
	DataVolumeName      = "mlflow-data"
	ArtifactsVolumeName = "mlflow-artifacts"
	TLSVolumeName       = "mlflow-tls"
	//nolint:gosec // Volume name identifier, not a credential.
	GCPCredentialsVolumeName = "mlflow-gcp-creds"
	TLSMountPath             = "/etc/mlflow/tls"
	//nolint:gosec // Filesystem mount path constant, not a credential.
	GCPCredentialsMountPath = "/etc/mlflow/gcp"
	DataMountPath           = "/mlflow"
)

var (
	reservedVolumeNames = map[string]struct{}{
		ConfigVolumeName:         {},
		DataVolumeName:           {},
		ArtifactsVolumeName:      {},
		TLSVolumeName:            {},
		GCPCredentialsVolumeName: {},
	}

	reservedOperatorEnvNames = map[string]struct{}{
		"MLFLOW_BACKEND_STORE_URI":        {},
		"MLFLOW_CONFIG_PATH":              {},
		"MLFLOW_S3_ENDPOINT_URL":          {},
		"MLFLOW_S3_IGNORE_TLS":            {},
		"AWS_DEFAULT_REGION":              {},
		"AWS_ACCESS_KEY_ID":               {},
		"AWS_SECRET_ACCESS_KEY":           {},
		"GOOGLE_APPLICATION_CREDENTIALS":  {},
		"AZURE_STORAGE_CONNECTION_STRING": {},
		"SSL_CERT_FILE":                   {},
		"REQUESTS_CA_BUNDLE":              {},
	}

	reservedPodLabelKeys = map[string]struct{}{
		"app.kubernetes.io/name":                {},
		"app.kubernetes.io/instance":            {},
		"app.kubernetes.io/managed-by":          {},
		"app.kubernetes.io/component":           {},
		"mlflow.trendyol.com/pod-template-hash": {},
		"mlflow.trendyol.com/config-hash":       {},
	}

	reservedExtraArgPrefixes = []string{
		"--backend-store-uri",
		"--host",
		"--port",
		"--workers",
		"--default-artifact-root",
		"--artifacts-destination",
		"--serve-artifacts",
		"--no-serve-artifacts",
		"--artifacts-only",
		"--gunicorn-opts",
	}

	reservedShortFlags = []string{
		"-h",
		"-p",
		"-w",
	}

	azureContainerPattern = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

	sensitiveKeyTokens = []string{
		"password",
		"passwd",
		"pwd",
		"secret",
		"token",
		"api_key",
		"apikey",
		"private_key",
		"privatekey",
		"access_key",
		"accesskey",
		"credential",
		"connection_string",
		"connectionstring",
		"client_secret",
		"clientsecret",
		"authorization",
	}
)

// ValidateSpec performs thorough controller-side validation of an MLflowServerSpec,
// returning a NonRetryableError on permanent spec errors.
func ValidateSpec(spec *mlflowv1alpha1.MLflowServerSpec) error {
	if err := validateServerBasics(spec); err != nil {
		return err
	}
	if err := validateBackendStore(&spec.BackendStore); err != nil {
		return err
	}
	if err := validateArtifactStore(&spec.ArtifactStore); err != nil {
		return err
	}
	if err := validateStructuredConfig(spec); err != nil {
		return err
	}
	if err := validateEnvAndSecrets(spec); err != nil {
		return err
	}
	if err := validateContainersAndVolumes(spec); err != nil {
		return err
	}
	if err := validateRolloutAndNetworking(spec); err != nil {
		return err
	}
	return validateModelServing(spec)
}

func validateServerBasics(spec *mlflowv1alpha1.MLflowServerSpec) error {
	if spec.Replicas != nil && (*spec.Replicas < 0 || *spec.Replicas > 100) {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("spec.replicas must be between 0 and 100, got %d", *spec.Replicas))
	}

	if spec.Image != "" && strings.TrimSpace(spec.Image) == "" {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("spec.image must not be whitespace-only"))
	}

	if spec.Port != 0 && (spec.Port < 1 || spec.Port > 65535) {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("spec.port must be in 1..65535, got %d", spec.Port))
	}

	if strings.ContainsAny(spec.GunicornOpts, "\r\n") || hasEmbeddedCredentials(spec.GunicornOpts) {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("spec.gunicornOpts must not contain newlines or embedded credentials"))
	}

	for _, arg := range spec.ExtraArgs {
		trimmed := strings.TrimSpace(arg)
		if hasEmbeddedCredentials(trimmed) {
			return mlflow.NewNonRetryableError("InvalidSpec", errors.New("spec.extraArgs must not contain URLs with embedded credentials"))
		}
		if err := validateExtraArgFlag(trimmed); err != nil {
			return err
		}
	}

	for key := range spec.PodLabels {
		if _, reserved := reservedPodLabelKeys[key]; reserved {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("spec.podLabels must not override reserved label %q", key))
		}
	}

	return nil
}

func validateExtraArgFlag(trimmed string) error {
	for _, prefix := range reservedExtraArgPrefixes {
		if trimmed == prefix || strings.HasPrefix(trimmed, prefix+"=") {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.extraArgs must not override operator-managed flag %q", prefix),
			)
		}
	}
	for _, short := range reservedShortFlags {
		if trimmed == short || strings.HasPrefix(trimmed, short) && !strings.HasPrefix(trimmed, "--") {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.extraArgs must not override operator-managed short flag %q", short),
			)
		}
	}
	return nil
}

func validateBackendStore(b *mlflowv1alpha1.BackendStoreSpec) error {
	backendType := b.Type
	if backendType == "" {
		backendType = mlflowv1alpha1.BackendStoreTypeSQLite
	}

	switch backendType {
	case mlflowv1alpha1.BackendStoreTypeSQLite:
		return validateSQLiteBackend(b)
	case mlflowv1alpha1.BackendStoreTypePostgreSQL, mlflowv1alpha1.BackendStoreTypeMySQL, mlflowv1alpha1.BackendStoreTypeMSSQL:
		return validateSQLBackend(b)
	case mlflowv1alpha1.BackendStoreTypeCustom:
		if b.CredentialsSecretRef != nil {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("backendStore.credentialsSecretRef is not allowed when type is custom"),
			)
		}
		if b.URISecretRef == nil || strings.TrimSpace(b.URISecretRef.Name) == "" || strings.TrimSpace(b.URISecretRef.Key) == "" {
			return mlflow.NewNonRetryableError("InvalidSpec", errors.New("backendStore.uriSecretRef is required when type is custom"))
		}
		return nil
	default:
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("unsupported backendStore.type %q", backendType))
	}
}

func validateSQLiteBackend(b *mlflowv1alpha1.BackendStoreSpec) error {
	if b.CredentialsSecretRef != nil {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("backendStore.credentialsSecretRef is not allowed for sqlite"))
	}
	if b.URISecretRef != nil {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("backendStore.uriSecretRef is only valid for custom backendStore"))
	}
	return nil
}

func validateSQLBackend(b *mlflowv1alpha1.BackendStoreSpec) error {
	if b.URISecretRef != nil {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("backendStore.uriSecretRef is only valid for custom backendStore"))
	}
	if strings.TrimSpace(b.Host) == "" {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("backendStore.host is required for SQL backend stores"))
	}
	if strings.Contains(b.Host, "://") || strings.ContainsAny(b.Host, "@/ \t\r\n") {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("backendStore.host must be a bare hostname without scheme, path, or credentials"),
		)
	}
	if strings.Contains(b.Host, ":") && net.ParseIP(b.Host) == nil {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("backendStore.host must not embed a port; use backendStore.port instead"),
		)
	}
	if strings.TrimSpace(b.Database) == "" || strings.Contains(b.Database, "://") || strings.ContainsAny(b.Database, "@ \t\r\n") {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("backendStore.database is required and must not contain credentials or whitespace"),
		)
	}
	if b.CredentialsSecretRef == nil || strings.TrimSpace(b.CredentialsSecretRef.Name) == "" {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("backendStore.credentialsSecretRef is required for SQL backend stores"),
		)
	}
	for k, v := range b.QueryParams {
		if isSensitiveKey(k) {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("backendStore.queryParams must not contain secret key %q", k))
		}
		if hasEmbeddedCredentials(v) {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("backendStore.queryParams[%q] must not contain embedded credentials", k),
			)
		}
	}
	return nil
}

func validateArtifactStore(a *mlflowv1alpha1.ArtifactStoreSpec) error {
	if hasEmbeddedCredentials(a.Root) || hasDisallowedAtInArtifactRoot(a.Root) {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("artifactStore.root must not contain embedded credentials"))
	}

	artifactType := a.Type
	if artifactType == "" {
		artifactType = mlflowv1alpha1.ArtifactStoreTypeLocal
	}

	switch artifactType {
	case mlflowv1alpha1.ArtifactStoreTypeLocal, mlflowv1alpha1.ArtifactStoreTypeNone:
		return nil
	case mlflowv1alpha1.ArtifactStoreTypeS3:
		return validateS3ArtifactStore(a.S3)
	case mlflowv1alpha1.ArtifactStoreTypeGCS:
		return validateGCSArtifactStore(a.GCS)
	case mlflowv1alpha1.ArtifactStoreTypeAzure:
		return validateAzureArtifactStore(a.Azure)
	default:
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("unsupported artifactStore.type %q", artifactType))
	}
}

func validateS3ArtifactStore(s3 *mlflowv1alpha1.S3ArtifactConfig) error {
	if s3 == nil || strings.TrimSpace(s3.Bucket) == "" {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("artifactStore.s3.bucket is required when artifactStore.type is s3"),
		)
	}
	if strings.Contains(s3.Bucket, "://") || strings.ContainsAny(s3.Bucket, "@ \t\r\n") {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("artifactStore.s3.bucket must not contain scheme or credentials"))
	}
	if s3.EndpointURL != "" {
		u, err := url.Parse(s3.EndpointURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("artifactStore.s3.endpointURL must be a valid http(s) URL without embedded credentials"),
			)
		}
	}
	return nil
}

func validateGCSArtifactStore(gcs *mlflowv1alpha1.GCSArtifactConfig) error {
	if gcs == nil || strings.TrimSpace(gcs.Bucket) == "" {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("artifactStore.gcs.bucket is required when artifactStore.type is gcs"),
		)
	}
	if strings.Contains(gcs.Bucket, "://") || strings.ContainsAny(gcs.Bucket, "@ \t\r\n") {
		return mlflow.NewNonRetryableError("InvalidSpec", errors.New("artifactStore.gcs.bucket must not contain scheme or credentials"))
	}
	return nil
}

func validateAzureArtifactStore(az *mlflowv1alpha1.AzureArtifactConfig) error {
	if az == nil || strings.TrimSpace(az.Container) == "" || strings.TrimSpace(az.StorageAccount) == "" {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("artifactStore.azure.container and storageAccount are required when type is azure"),
		)
	}
	if !azureContainerPattern.MatchString(az.Container) {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("artifactStore.azure.container must be a lowercase alphanumeric/hyphen container name"),
		)
	}
	if strings.Contains(az.StorageAccount, "://") || strings.ContainsAny(az.StorageAccount, "@/ \t\r\n:") {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("artifactStore.azure.storageAccount must not contain scheme or credentials"),
		)
	}
	return nil
}

func hasDisallowedAtInArtifactRoot(root string) bool {
	if !strings.Contains(root, "@") {
		return false
	}
	// Azure Blob URIs legitimately use wasbs://<container>@<account>.blob.core.windows.net without credentials.
	u, err := url.Parse(root)
	if err != nil {
		return true
	}
	switch strings.ToLower(u.Scheme) {
	case "wasbs", "wasb", "abfss", "abfs":
		if u.User == nil {
			return false
		}
		_, hasPass := u.User.Password()
		return hasPass
	default:
		return true
	}
}

func validateStructuredConfig(spec *mlflowv1alpha1.MLflowServerSpec) error {
	if spec.Config == nil || len(spec.Config.Raw) == 0 {
		return nil
	}

	var parsed any
	if err := json.Unmarshal(spec.Config.Raw, &parsed); err != nil {
		return mlflow.NewNonRetryableError("InvalidConfig", fmt.Errorf("spec.config is not valid JSON: %w", err))
	}

	obj, ok := parsed.(map[string]any)
	if !ok {
		return mlflow.NewNonRetryableError("InvalidConfig", errors.New("spec.config must be a JSON object"))
	}

	return rejectPlaintextSecretsInJSON("spec.config", obj)
}

func rejectPlaintextSecretsInJSON(path string, value any) error {
	switch typed := value.(type) {
	case map[string]any:
		for k, v := range typed {
			childPath := path + "." + k
			if isSensitiveKey(k) {
				return mlflow.NewNonRetryableError(
					"PlaintextSecretRejected",
					fmt.Errorf("%s cannot store plaintext secret key %q; use spec.secretEnv or spec.secretMounts", childPath, k),
				)
			}
			if err := rejectPlaintextSecretsInJSON(childPath, v); err != nil {
				return err
			}
		}
	case []any:
		for i, item := range typed {
			if err := rejectPlaintextSecretsInJSON(fmt.Sprintf("%s[%d]", path, i), item); err != nil {
				return err
			}
		}
	case string:
		if hasEmbeddedCredentials(typed) {
			return mlflow.NewNonRetryableError(
				"PlaintextSecretRejected",
				fmt.Errorf("%s must not contain URLs with embedded credentials", path),
			)
		}
	}
	return nil
}

func validateEnvAndSecrets(spec *mlflowv1alpha1.MLflowServerSpec) error {
	seenEnv := make(map[string]struct{}, len(spec.SecretEnv)+len(spec.ExtraEnv))

	for _, se := range spec.SecretEnv {
		name := strings.TrimSpace(se.Name)
		if name == "" {
			return mlflow.NewNonRetryableError("InvalidSpec", errors.New("spec.secretEnv entry name must not be empty"))
		}
		if _, reserved := reservedOperatorEnvNames[strings.ToUpper(name)]; reserved {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("spec.secretEnv must not override operator-managed env %q", name))
		}
		if _, dup := seenEnv[name]; dup {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("duplicate environment variable %q in spec.secretEnv", name))
		}
		seenEnv[name] = struct{}{}
	}

	if err := validateEnvVarSlice("spec.extraEnv", spec.ExtraEnv, seenEnv, true); err != nil {
		return err
	}

	if spec.Auth != nil && spec.Auth.TrackingAuthSecretRef != nil {
		ref := spec.Auth.TrackingAuthSecretRef
		if strings.TrimSpace(ref.Name) == "" {
			return mlflow.NewNonRetryableError("InvalidSpec", errors.New("spec.auth.trackingAuthSecretRef.name must not be empty"))
		}
		hasToken := strings.TrimSpace(ref.TokenKey) != ""
		hasBasic := strings.TrimSpace(ref.UsernameKey) != "" || strings.TrimSpace(ref.PasswordKey) != ""
		if hasToken && hasBasic {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("spec.auth.trackingAuthSecretRef.tokenKey cannot be combined with usernameKey/passwordKey"),
			)
		}
		if !hasToken && !hasBasic {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("spec.auth.trackingAuthSecretRef must specify either tokenKey or usernameKey/passwordKey"),
			)
		}
	}

	return nil
}

func validateEnvVarSlice(fieldPath string, vars []mlflowv1alpha1.EnvVar, seen map[string]struct{}, blockReserved bool) error {
	if seen == nil {
		seen = make(map[string]struct{}, len(vars))
	}

	for _, ev := range vars {
		name := strings.TrimSpace(ev.Name)
		if name == "" {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s entry name must not be empty", fieldPath))
		}
		if blockReserved {
			if _, reserved := reservedOperatorEnvNames[strings.ToUpper(name)]; reserved {
				return mlflow.NewNonRetryableError(
					"InvalidSpec",
					fmt.Errorf("%s must not override operator-managed env %q", fieldPath, name),
				)
			}
		}
		if _, dup := seen[name]; dup {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("duplicate environment variable %q in %s", name, fieldPath))
		}
		seen[name] = struct{}{}

		if ev.Value != "" && ev.ValueFrom != nil {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s[%q] cannot set both value and valueFrom", fieldPath, name))
		}
		if ev.Value != "" {
			if isSensitiveKey(name) || strings.EqualFold(name, "MLFLOW_BACKEND_STORE_URI") {
				return mlflow.NewNonRetryableError(
					"PlaintextSecretRejected",
					fmt.Errorf("%s[%q] must use valueFrom.secretKeyRef instead of plaintext value", fieldPath, name),
				)
			}
			if hasEmbeddedCredentials(ev.Value) {
				return mlflow.NewNonRetryableError(
					"PlaintextSecretRejected",
					fmt.Errorf("%s[%q] must not contain a URL with embedded credentials", fieldPath, name),
				)
			}
		}
	}

	return nil
}

func validateContainersAndVolumes(spec *mlflowv1alpha1.MLflowServerSpec) error {
	seenContainers := map[string]struct{}{
		mlflowv1alpha1.PrimaryContainerName: {},
	}

	for _, c := range spec.InitContainers {
		if err := validateSidecarContainer("spec.initContainers", c, seenContainers); err != nil {
			return err
		}
	}
	for _, c := range spec.ExtraContainers {
		if err := validateSidecarContainer("spec.extraContainers", c, seenContainers); err != nil {
			return err
		}
	}

	seenVolumes := make(map[string]struct{}, len(reservedVolumeNames)+len(spec.SecretMounts)+len(spec.ExtraVolumes))
	for k := range reservedVolumeNames {
		seenVolumes[k] = struct{}{}
	}
	availableVolumes := activeOperatorVolumeSet(spec)
	reservedPaths := activeReservedMountPaths(spec)
	seenMountPaths := make(map[string]struct{}, len(reservedPaths)+len(spec.SecretMounts)+len(spec.ExtraVolumeMounts))
	for _, p := range reservedPaths {
		seenMountPaths[p] = struct{}{}
	}

	for _, sm := range spec.SecretMounts {
		name := strings.TrimSpace(sm.Name)
		if _, exists := seenVolumes[name]; exists {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.secretMounts name %q conflicts with an existing or reserved volume", name),
			)
		}
		seenVolumes[name] = struct{}{}
		availableVolumes[name] = struct{}{}

		cleanPath := path.Clean(sm.MountPath)
		if !strings.HasPrefix(sm.MountPath, "/") || isUnderAnyPath(cleanPath, reservedPaths) {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.secretMounts[%q].mountPath must be absolute and outside operator-managed paths", name),
			)
		}
		if _, dup := seenMountPaths[cleanPath]; dup {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("duplicate mountPath %q in spec.secretMounts", sm.MountPath))
		}
		seenMountPaths[cleanPath] = struct{}{}
	}

	for _, v := range spec.ExtraVolumes {
		name := strings.TrimSpace(v.Name)
		if _, exists := seenVolumes[name]; exists {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.extraVolumes name %q conflicts with an existing or reserved volume", name),
			)
		}
		seenVolumes[name] = struct{}{}
		availableVolumes[name] = struct{}{}
	}

	for _, vm := range spec.ExtraVolumeMounts {
		if _, ok := availableVolumes[vm.Name]; !ok {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.extraVolumeMounts references undeclared volume %q", vm.Name),
			)
		}
		cleanPath := path.Clean(vm.MountPath)
		if !strings.HasPrefix(vm.MountPath, "/") || isUnderAnyPath(cleanPath, reservedPaths) {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				fmt.Errorf("spec.extraVolumeMounts mountPath %q conflicts with operator-managed paths", vm.MountPath),
			)
		}
		if _, dup := seenMountPaths[cleanPath]; dup {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("duplicate mountPath %q in spec.extraVolumeMounts", vm.MountPath))
		}
		seenMountPaths[cleanPath] = struct{}{}
	}

	return nil
}

func activeOperatorVolumeSet(spec *mlflowv1alpha1.MLflowServerSpec) map[string]struct{} {
	vols := map[string]struct{}{ConfigVolumeName: {}}
	bt := spec.BackendStore.Type
	if bt == "" {
		bt = mlflowv1alpha1.BackendStoreTypeSQLite
	}
	at := spec.ArtifactStore.Type
	if at == "" {
		at = mlflowv1alpha1.ArtifactStoreTypeLocal
	}
	if bt == mlflowv1alpha1.BackendStoreTypeSQLite || at == mlflowv1alpha1.ArtifactStoreTypeLocal {
		vols[DataVolumeName] = struct{}{}
	}
	if at == mlflowv1alpha1.ArtifactStoreTypeGCS && spec.ArtifactStore.GCS != nil && spec.ArtifactStore.GCS.CredentialsSecretRef != nil {
		vols[GCPCredentialsVolumeName] = struct{}{}
	}
	if (spec.BackendStore.TLS != nil && spec.BackendStore.TLS.CASecretRef != nil) ||
		(spec.Auth != nil && spec.Auth.TLS != nil && spec.Auth.TLS.CASecretRef != nil) {
		vols[TLSVolumeName] = struct{}{}
	}
	return vols
}

func activeReservedMountPaths(spec *mlflowv1alpha1.MLflowServerSpec) []string {
	paths := []string{ConfigMountPath}
	bt := spec.BackendStore.Type
	if bt == "" {
		bt = mlflowv1alpha1.BackendStoreTypeSQLite
	}
	at := spec.ArtifactStore.Type
	if at == "" {
		at = mlflowv1alpha1.ArtifactStoreTypeLocal
	}
	if bt == mlflowv1alpha1.BackendStoreTypeSQLite || at == mlflowv1alpha1.ArtifactStoreTypeLocal {
		paths = append(paths, DataMountPath)
		if at == mlflowv1alpha1.ArtifactStoreTypeLocal && spec.ArtifactStore.Local != nil &&
			strings.TrimSpace(spec.ArtifactStore.Local.Path) != "" {
			paths = append(paths, path.Clean(strings.TrimSpace(spec.ArtifactStore.Local.Path)))
		}
	}
	if at == mlflowv1alpha1.ArtifactStoreTypeGCS && spec.ArtifactStore.GCS != nil && spec.ArtifactStore.GCS.CredentialsSecretRef != nil {
		paths = append(paths, GCPCredentialsMountPath)
	}
	if (spec.BackendStore.TLS != nil && spec.BackendStore.TLS.CASecretRef != nil) ||
		(spec.Auth != nil && spec.Auth.TLS != nil && spec.Auth.TLS.CASecretRef != nil) {
		paths = append(paths, TLSMountPath)
	}
	return paths
}

func isUnderAnyPath(cleanPath string, reserved []string) bool {
	for _, r := range reserved {
		cr := path.Clean(r)
		if cleanPath == cr || strings.HasPrefix(cleanPath, cr+"/") {
			return true
		}
	}
	return false
}

func validateSidecarContainer(fieldPath string, c mlflowv1alpha1.SidecarContainerSpec, seen map[string]struct{}) error {
	name := strings.TrimSpace(c.Name)
	if name == "" {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s container name must not be empty or whitespace", fieldPath))
	}
	if name == mlflowv1alpha1.PrimaryContainerName {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			fmt.Errorf("%s container name %q is reserved for the primary MLflow container", fieldPath, mlflowv1alpha1.PrimaryContainerName),
		)
	}
	if _, dup := seen[name]; dup {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("duplicate container name %q in %s", name, fieldPath))
	}
	seen[name] = struct{}{}

	if strings.TrimSpace(c.Image) == "" {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s[%q] image must not be empty or whitespace", fieldPath, name))
	}

	return validateEnvVarSlice(fmt.Sprintf("%s[%q].env", fieldPath, name), c.Env, nil, false)
}

func validateRolloutAndNetworking(spec *mlflowv1alpha1.MLflowServerSpec) error {
	strategyType := spec.RolloutStrategy.Type
	if strategyType == "" {
		strategyType = mlflowv1alpha1.RolloutStrategyRollingUpdate
	}

	switch strategyType {
	case mlflowv1alpha1.RolloutStrategyRecreate:
		if spec.RolloutStrategy.MaxUnavailable != nil {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("rolloutStrategy.maxUnavailable cannot be set when type is Recreate"),
			)
		}
	case mlflowv1alpha1.RolloutStrategyRollingUpdate:
		if spec.RolloutStrategy.MaxUnavailable != nil {
			if err := validatePositiveIntOrPercent("rolloutStrategy.maxUnavailable", spec.RolloutStrategy.MaxUnavailable); err != nil {
				return err
			}
		}
	default:
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("unsupported rolloutStrategy.type %q", strategyType))
	}

	if spec.PodDisruptionBudget != nil && spec.PodDisruptionBudget.Enabled {
		pdb := spec.PodDisruptionBudget
		if pdb.MinAvailable != nil && pdb.MaxUnavailable != nil {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("podDisruptionBudget cannot specify both minAvailable and maxUnavailable"),
			)
		}
		if pdb.MinAvailable != nil {
			if err := validateNonNegativeIntOrPercent("podDisruptionBudget.minAvailable", pdb.MinAvailable); err != nil {
				return err
			}
		}
		if pdb.MaxUnavailable != nil {
			if err := validateNonNegativeIntOrPercent("podDisruptionBudget.maxUnavailable", pdb.MaxUnavailable); err != nil {
				return err
			}
		}
	}

	if spec.Service != nil && spec.Service.NodePort != nil {
		svcType := spec.Service.Type
		if svcType == "" {
			svcType = "ClusterIP"
		}
		if svcType != "NodePort" && svcType != "LoadBalancer" {
			return mlflow.NewNonRetryableError(
				"InvalidSpec",
				errors.New("service.nodePort is only allowed for NodePort or LoadBalancer services"),
			)
		}
	}

	return nil
}

func validateModelServing(spec *mlflowv1alpha1.MLflowServerSpec) error {
	ms := spec.ModelServing
	if ms == nil {
		return nil
	}
	if ms.Enabled && spec.Service != nil && spec.Service.Enabled != nil && !*spec.Service.Enabled {
		return mlflow.NewNonRetryableError(
			"InvalidSpec",
			errors.New("spec.modelServing.enabled requires spec.service.enabled to be true"),
		)
	}
	seen := map[string]struct{}{
		"MLFLOW_TRACKING_URI": {},
	}
	return validateEnvVarSlice("spec.modelServing.extraEnv", ms.ExtraEnv, seen, false)
}

func validatePositiveIntOrPercent(field string, v *intstr.IntOrString) error {
	if v.Type == intstr.Int {
		if v.IntVal < 1 {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s must be >= 1, got %d", field, v.IntVal))
		}
		return nil
	}
	val, err := intstr.GetScaledValueFromIntOrPercent(v, 100, true)
	if err != nil || val < 1 || val > 100 {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s percentage %q must be between 1%% and 100%%", field, v.StrVal))
	}
	return nil
}

func validateNonNegativeIntOrPercent(field string, v *intstr.IntOrString) error {
	if v.Type == intstr.Int {
		if v.IntVal < 0 {
			return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s must be >= 0, got %d", field, v.IntVal))
		}
		return nil
	}
	val, err := intstr.GetScaledValueFromIntOrPercent(v, 100, true)
	if err != nil || val < 0 || val > 100 {
		return mlflow.NewNonRetryableError("InvalidSpec", fmt.Errorf("%s percentage %q must be between 0%% and 100%%", field, v.StrVal))
	}
	return nil
}

func isSensitiveKey(key string) bool {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, token := range sensitiveKeyTokens {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func hasEmbeddedCredentials(raw string) bool {
	remaining := raw
	for {
		idx := strings.Index(remaining, "://")
		if idx < 0 {
			return false
		}
		scheme := extractSchemeBefore(remaining[:idx])
		rest := remaining[idx+3:]
		end := strings.IndexAny(rest, "/?# \t\r\n")
		authority := rest
		if end >= 0 {
			authority = rest[:end]
		}
		if strings.Contains(authority, "@") {
			userInfo, _, _ := strings.Cut(authority, "@")
			// Allow credential-less Azure container@account URIs only when userInfo has no ':' password separator.
			isAzureScheme := scheme == "wasbs" || scheme == "wasb" || scheme == "abfss" || scheme == "abfs"
			if !isAzureScheme || strings.Contains(userInfo, ":") {
				return true
			}
		}
		if end < 0 {
			return false
		}
		remaining = rest[end:]
	}
}

func extractSchemeBefore(prefix string) string {
	end := len(prefix)
	start := end
	for start > 0 {
		ch := prefix[start-1]
		isSchemeChar := (ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z') ||
			(ch >= '0' && ch <= '9') || ch == '+' || ch == '-' || ch == '.'
		if !isSchemeChar {
			break
		}
		start--
	}
	return strings.ToLower(prefix[start:end])
}
