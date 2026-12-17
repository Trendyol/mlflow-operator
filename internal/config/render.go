package config

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strconv"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
)

const (
	//nolint:gosec // Kubernetes label key, not a credential.
	LabelConfigSecretType = "mlflow.trendyol.com/secret-type"
	SecretTypeConfig      = "config"
	LabelConfigHash       = "mlflow.trendyol.com/config-hash"

	ConfigJSONKey      = "mlflow-config.json"
	BackendStoreURIKey = "MLFLOW_BACKEND_STORE_URI"
	AWSAccessKeyIDKey  = "AWS_ACCESS_KEY_ID"
	//nolint:gosec // Environment variable key name, not a credential.
	AWSSecretAccessKeyKey = "AWS_SECRET_ACCESS_KEY"
	AzureConnStringKey    = "AZURE_STORAGE_CONNECTION_STRING"
	GCPCredentialsKey     = "gcp-credentials.json"
	TLSCAKey              = "ca.crt"

	// SecretModeNonRoot allows non-root distroless UIDs without a matching fsGroup to read mounted secrets.
	SecretModeNonRoot int32 = 0o444
	// SecretModeFSGroup restricts group-readable mounted secrets when PodSecurityContext.FSGroup is set.
	SecretModeFSGroup int32 = 0o440
)

// SecretNotFoundError indicates a referenced Kubernetes Secret or key is currently absent.
type SecretNotFoundError struct {
	SecretName string
	Key        string
	Err        error
}

func (e *SecretNotFoundError) Error() string {
	if e.Key != "" {
		if e.Err != nil {
			return fmt.Sprintf("referenced Secret %q key %q is invalid: %v", e.SecretName, e.Key, e.Err)
		}
		return fmt.Sprintf("referenced Secret %q is missing key %q", e.SecretName, e.Key)
	}
	return fmt.Sprintf("referenced Secret %q not found: %v", e.SecretName, e.Err)
}

func (e *SecretNotFoundError) Unwrap() error {
	return e.Err
}

// RenderedConfig holds the deterministic immutable config Secret and resolved non-secret metadata.
type RenderedConfig struct {
	Secret            *corev1.Secret
	ConfigHash        string
	ArtifactRoot      string
	HasS3Credentials  bool
	HasGCPCredentials bool
	HasAzureCreds     bool
	HasTLSCA          bool
	SecretFingerHash  string
}

// SecretFileMode returns 0440 when PodSecurityContext.FSGroup is set, or 0444 for non-root distroless pods.
func SecretFileMode(psc *corev1.PodSecurityContext) int32 {
	if psc != nil && psc.FSGroup != nil {
		return SecretModeFSGroup
	}
	return SecretModeNonRoot
}

// ReferencedSecretNames returns the sorted, deduplicated list of Kubernetes Secret names
// referenced anywhere in an MLflowServerSpec (used for metadata-only watch field indexing).
func ReferencedSecretNames(server *mlflowv1alpha1.MLflowServer) []string {
	names := make(map[string]struct{})
	add := func(name string) {
		if trimmed := strings.TrimSpace(name); trimmed != "" {
			names[trimmed] = struct{}{}
		}
	}

	spec := &server.Spec
	collectStoreSecretRefs(spec, add)
	collectWorkloadSecretRefs(spec, add)

	out := make([]string, 0, len(names))
	for name := range names {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

func collectStoreSecretRefs(spec *mlflowv1alpha1.MLflowServerSpec, add func(string)) {
	if spec.BackendStore.CredentialsSecretRef != nil {
		add(spec.BackendStore.CredentialsSecretRef.Name)
	}
	if spec.BackendStore.URISecretRef != nil {
		add(spec.BackendStore.URISecretRef.Name)
	}
	if spec.BackendStore.TLS != nil && spec.BackendStore.TLS.CASecretRef != nil {
		add(spec.BackendStore.TLS.CASecretRef.Name)
	}
	if spec.ArtifactStore.S3 != nil && spec.ArtifactStore.S3.CredentialsSecretRef != nil {
		add(spec.ArtifactStore.S3.CredentialsSecretRef.Name)
	}
	if spec.ArtifactStore.GCS != nil && spec.ArtifactStore.GCS.CredentialsSecretRef != nil {
		add(spec.ArtifactStore.GCS.CredentialsSecretRef.Name)
	}
	if spec.ArtifactStore.Azure != nil && spec.ArtifactStore.Azure.CredentialsSecretRef != nil {
		add(spec.ArtifactStore.Azure.CredentialsSecretRef.Name)
	}
	if spec.Auth != nil {
		if spec.Auth.TrackingAuthSecretRef != nil {
			add(spec.Auth.TrackingAuthSecretRef.Name)
		}
		if spec.Auth.TLS != nil && spec.Auth.TLS.CASecretRef != nil {
			add(spec.Auth.TLS.CASecretRef.Name)
		}
	}
}

func collectWorkloadSecretRefs(spec *mlflowv1alpha1.MLflowServerSpec, add func(string)) {
	for _, se := range spec.SecretEnv {
		add(se.SecretKeyRef.Name)
	}
	for _, sm := range spec.SecretMounts {
		add(sm.SecretName)
	}
	collectEnvSecretRefs(spec.ExtraEnv, add)
	for _, c := range spec.InitContainers {
		collectEnvSecretRefs(c.Env, add)
	}
	for _, c := range spec.ExtraContainers {
		collectEnvSecretRefs(c.Env, add)
	}
	for _, v := range spec.ExtraVolumes {
		if v.Secret != nil {
			add(v.Secret.SecretName)
		}
		if v.Projected != nil {
			for _, src := range v.Projected.Sources {
				if src.Secret != nil {
					add(src.Secret.Name)
				}
			}
		}
	}
	if spec.ModelServing != nil {
		collectEnvSecretRefs(spec.ModelServing.ExtraEnv, add)
	}
}

func collectEnvSecretRefs(vars []mlflowv1alpha1.EnvVar, add func(string)) {
	for _, ev := range vars {
		if ev.ValueFrom != nil && ev.ValueFrom.SecretKeyRef != nil {
			add(ev.ValueFrom.SecretKeyRef.Name)
		}
	}
}

// Render builds the deterministic immutable configuration Secret for an MLflowServer by reading
// referenced Secrets directly via the uncached client.
func Render(ctx context.Context, c client.Reader, scheme *runtime.Scheme, server *mlflowv1alpha1.MLflowServer) (*RenderedConfig, error) {
	secretsCache := make(map[string]*corev1.Secret)
	fetchKey := func(secretName, key string) ([]byte, error) {
		sec, ok := secretsCache[secretName]
		if !ok {
			sec = &corev1.Secret{}
			if err := c.Get(ctx, types.NamespacedName{Namespace: server.Namespace, Name: secretName}, sec); err != nil {
				if apierrors.IsNotFound(err) {
					return nil, &SecretNotFoundError{SecretName: secretName, Err: err}
				}
				return nil, fmt.Errorf("get referenced Secret %s/%s: %w", server.Namespace, secretName, err)
			}
			secretsCache[secretName] = sec
		}
		val, exists := sec.Data[key]
		if !exists {
			return nil, &SecretNotFoundError{SecretName: secretName, Key: key}
		}
		return val, nil
	}

	rendered := &RenderedConfig{}
	secretData := make(map[string][]byte)

	backendURI, err := resolveBackendStoreURI(&server.Spec.BackendStore, fetchKey)
	if err != nil {
		return nil, err
	}
	secretData[BackendStoreURIKey] = []byte(backendURI)

	artifactRoot, err := resolveArtifactStore(&server.Spec.ArtifactStore, fetchKey, secretData, rendered)
	if err != nil {
		return nil, err
	}
	rendered.ArtifactRoot = artifactRoot

	if err := resolveTLSBundle(server, fetchKey, secretData, rendered); err != nil {
		return nil, err
	}

	secretMetadataDigest, err := validateAndFingerprintSecretRefs(ctx, c, server, secretsCache)
	if err != nil {
		return nil, err
	}
	rendered.SecretFingerHash = secretMetadataDigest

	configJSON, err := renderConfigJSON(server, artifactRoot)
	if err != nil {
		return nil, err
	}
	secretData[ConfigJSONKey] = configJSON

	configHash := computeConfigMetadataHash(server, configJSON, secretsCache, secretMetadataDigest)
	rendered.ConfigHash = configHash

	immutable := true
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ConfigSecretName(server.Name, configHash),
			Namespace: server.Namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name":       "mlflow",
				"app.kubernetes.io/instance":   server.Name,
				"app.kubernetes.io/managed-by": "mlflow-operator",
				LabelConfigSecretType:          SecretTypeConfig,
				LabelConfigHash:                configHash,
			},
		},
		Immutable: &immutable,
		Type:      corev1.SecretTypeOpaque,
		Data:      secretData,
	}

	if scheme != nil {
		if err := controllerutil.SetControllerReference(server, sec, scheme); err != nil {
			return nil, fmt.Errorf("set owner reference on config Secret: %w", err)
		}
	}

	rendered.Secret = sec
	return rendered, nil
}

// ConfigSecretName constructs a deterministic DNS-1123 safe Secret name for a given server and config hash.
func ConfigSecretName(serverName, configHash string) string {
	suffix := "-cfg-" + configHash
	maxBase := 63 - len(suffix)
	base := serverName
	if len(base) > maxBase {
		base = strings.TrimRight(base[:maxBase], "-.")
	}
	return base + suffix
}

func resolveBackendStoreURI(b *mlflowv1alpha1.BackendStoreSpec, fetchKey func(string, string) ([]byte, error)) (string, error) {
	backendType := b.Type
	if backendType == "" {
		backendType = mlflowv1alpha1.BackendStoreTypeSQLite
	}

	switch backendType {
	case mlflowv1alpha1.BackendStoreTypeSQLite:
		path := strings.TrimSpace(b.SQLitePath)
		if path == "" {
			path = mlflowv1alpha1.DefaultSQLitePath
		}
		// SQLAlchemy uses 3 slashes for relative paths and 4 slashes (sqlite:////abs/path) for absolute paths.
		return "sqlite:///" + path, nil

	case mlflowv1alpha1.BackendStoreTypeCustom:
		raw, err := fetchKey(b.URISecretRef.Name, b.URISecretRef.Key)
		if err != nil {
			return "", err
		}
		uri := strings.TrimSpace(string(raw))
		if uri == "" {
			return "", &SecretNotFoundError{SecretName: b.URISecretRef.Name, Key: b.URISecretRef.Key, Err: errors.New("empty value")}
		}
		return uri, nil

	case mlflowv1alpha1.BackendStoreTypePostgreSQL, mlflowv1alpha1.BackendStoreTypeMySQL, mlflowv1alpha1.BackendStoreTypeMSSQL:
		userKey := b.CredentialsSecretRef.UsernameKey
		if userKey == "" {
			userKey = "username"
		}
		passKey := b.CredentialsSecretRef.PasswordKey
		if passKey == "" {
			passKey = "password"
		}

		userBytes, err := fetchKey(b.CredentialsSecretRef.Name, userKey)
		if err != nil {
			return "", err
		}
		passBytes, err := fetchKey(b.CredentialsSecretRef.Name, passKey)
		if err != nil {
			return "", err
		}

		scheme := string(backendType)
		if b.Driver != "" {
			scheme = scheme + "+" + b.Driver
		}

		port := b.Port
		if port == 0 {
			port = defaultPortForBackend(backendType)
		}

		u := &url.URL{
			Scheme: scheme,
			User:   url.UserPassword(strings.TrimSpace(string(userBytes)), strings.TrimSpace(string(passBytes))),
			Host:   net.JoinHostPort(b.Host, strconv.Itoa(int(port))),
			Path:   "/" + strings.TrimPrefix(b.Database, "/"),
		}

		if len(b.QueryParams) > 0 {
			q := url.Values{}
			keys := make([]string, 0, len(b.QueryParams))
			for k := range b.QueryParams {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				q.Set(k, b.QueryParams[k])
			}
			u.RawQuery = q.Encode()
		}

		return u.String(), nil

	default:
		return "", fmt.Errorf("unsupported backend store type %q", backendType)
	}
}

func defaultPortForBackend(t mlflowv1alpha1.BackendStoreType) int32 {
	switch t {
	case mlflowv1alpha1.BackendStoreTypeMySQL:
		return 3306
	case mlflowv1alpha1.BackendStoreTypeMSSQL:
		return 1433
	default:
		return 5432
	}
}

func resolveArtifactStore(
	a *mlflowv1alpha1.ArtifactStoreSpec,
	fetchKey func(string, string) ([]byte, error),
	secretData map[string][]byte,
	rendered *RenderedConfig,
) (string, error) {
	artifactType := a.Type
	if artifactType == "" {
		artifactType = mlflowv1alpha1.ArtifactStoreTypeLocal
	}

	switch artifactType {
	case mlflowv1alpha1.ArtifactStoreTypeNone:
		return strings.TrimSpace(a.Root), nil
	case mlflowv1alpha1.ArtifactStoreTypeLocal:
		return resolveLocalArtifactRoot(a), nil
	case mlflowv1alpha1.ArtifactStoreTypeS3:
		return resolveS3ArtifactStore(a, fetchKey, secretData, rendered)
	case mlflowv1alpha1.ArtifactStoreTypeGCS:
		return resolveGCSArtifactStore(a, fetchKey, secretData, rendered)
	case mlflowv1alpha1.ArtifactStoreTypeAzure:
		return resolveAzureArtifactStore(a, fetchKey, secretData, rendered)
	default:
		return "", fmt.Errorf("unsupported artifact store type %q", artifactType)
	}
}

func resolveLocalArtifactRoot(a *mlflowv1alpha1.ArtifactStoreSpec) string {
	if root := strings.TrimSpace(a.Root); root != "" {
		return root
	}
	if a.Local != nil && strings.TrimSpace(a.Local.Path) != "" {
		return strings.TrimSpace(a.Local.Path)
	}
	return mlflowv1alpha1.DefaultLocalArtifactPath
}

func resolveS3ArtifactStore(
	a *mlflowv1alpha1.ArtifactStoreSpec,
	fetchKey func(string, string) ([]byte, error),
	secretData map[string][]byte,
	rendered *RenderedConfig,
) (string, error) {
	if a.S3.CredentialsSecretRef != nil {
		akKey := a.S3.CredentialsSecretRef.AccessKeyIDKey
		if akKey == "" {
			akKey = "accessKeyId"
		}
		skKey := a.S3.CredentialsSecretRef.SecretAccessKeyKey
		if skKey == "" {
			skKey = "secretAccessKey"
		}
		ak, err := fetchKey(a.S3.CredentialsSecretRef.Name, akKey)
		if err != nil {
			return "", err
		}
		sk, err := fetchKey(a.S3.CredentialsSecretRef.Name, skKey)
		if err != nil {
			return "", err
		}
		secretData[AWSAccessKeyIDKey] = []byte(strings.TrimSpace(string(ak)))
		secretData[AWSSecretAccessKeyKey] = []byte(strings.TrimSpace(string(sk)))
		rendered.HasS3Credentials = true
	}

	if root := strings.TrimSpace(a.Root); root != "" {
		return root, nil
	}
	prefix := strings.Trim(a.S3.Prefix, "/")
	if prefix != "" {
		return fmt.Sprintf("s3://%s/%s", a.S3.Bucket, prefix), nil
	}
	return "s3://" + a.S3.Bucket, nil
}

func resolveGCSArtifactStore(
	a *mlflowv1alpha1.ArtifactStoreSpec,
	fetchKey func(string, string) ([]byte, error),
	secretData map[string][]byte,
	rendered *RenderedConfig,
) (string, error) {
	if a.GCS.CredentialsSecretRef != nil {
		creds, err := fetchKey(a.GCS.CredentialsSecretRef.Name, a.GCS.CredentialsSecretRef.Key)
		if err != nil {
			return "", err
		}
		secretData[GCPCredentialsKey] = creds
		rendered.HasGCPCredentials = true
	}
	if root := strings.TrimSpace(a.Root); root != "" {
		return root, nil
	}
	prefix := strings.Trim(a.GCS.Prefix, "/")
	if prefix != "" {
		return fmt.Sprintf("gs://%s/%s", a.GCS.Bucket, prefix), nil
	}
	return "gs://" + a.GCS.Bucket, nil
}

func resolveAzureArtifactStore(
	a *mlflowv1alpha1.ArtifactStoreSpec,
	fetchKey func(string, string) ([]byte, error),
	secretData map[string][]byte,
	rendered *RenderedConfig,
) (string, error) {
	if a.Azure.CredentialsSecretRef != nil {
		connStr, err := fetchKey(a.Azure.CredentialsSecretRef.Name, a.Azure.CredentialsSecretRef.Key)
		if err != nil {
			return "", err
		}
		secretData[AzureConnStringKey] = []byte(strings.TrimSpace(string(connStr)))
		rendered.HasAzureCreds = true
	}
	if root := strings.TrimSpace(a.Root); root != "" {
		return root, nil
	}
	prefix := strings.Trim(a.Azure.Prefix, "/")
	base := fmt.Sprintf("wasbs://%s@%s.blob.core.windows.net", a.Azure.Container, a.Azure.StorageAccount)
	if prefix != "" {
		return base + "/" + prefix, nil
	}
	return base, nil
}

func resolveTLSBundle(
	server *mlflowv1alpha1.MLflowServer,
	fetchKey func(string, string) ([]byte, error),
	secretData map[string][]byte,
	rendered *RenderedConfig,
) error {
	var caParts [][]byte
	if server.Spec.BackendStore.TLS != nil && server.Spec.BackendStore.TLS.CASecretRef != nil {
		ref := server.Spec.BackendStore.TLS.CASecretRef
		pemBytes, err := fetchKey(ref.Name, ref.Key)
		if err != nil {
			return err
		}
		caParts = append(caParts, pemBytes)
	}
	if server.Spec.Auth != nil && server.Spec.Auth.TLS != nil && server.Spec.Auth.TLS.CASecretRef != nil {
		ref := server.Spec.Auth.TLS.CASecretRef
		pemBytes, err := fetchKey(ref.Name, ref.Key)
		if err != nil {
			return err
		}
		caParts = append(caParts, pemBytes)
	}

	if len(caParts) == 0 {
		return nil
	}

	var combined strings.Builder
	for i, part := range caParts {
		if i > 0 {
			combined.WriteByte('\n')
		}
		combined.Write(part)
	}
	secretData[TLSCAKey] = []byte(combined.String())
	rendered.HasTLSCA = true
	return nil
}

// validateAndFingerprintSecretRefs validates all directly mounted/injected Secret references exist
// and hashes only their Kubernetes metadata (Name, UID, ResourceVersion) — never raw secret payloads —
// so rotating any referenced Secret triggers a rollout without exposing secret material in hashes or labels.
func validateAndFingerprintSecretRefs(
	ctx context.Context,
	c client.Reader,
	server *mlflowv1alpha1.MLflowServer,
	cache map[string]*corev1.Secret,
) (string, error) {
	getSecret := func(name string) (*corev1.Secret, error) {
		if sec, ok := cache[name]; ok {
			return sec, nil
		}
		sec := &corev1.Secret{}
		if err := c.Get(ctx, types.NamespacedName{Namespace: server.Namespace, Name: name}, sec); err != nil {
			if apierrors.IsNotFound(err) {
				return nil, &SecretNotFoundError{SecretName: name, Err: err}
			}
			return nil, fmt.Errorf("get referenced Secret %s/%s: %w", server.Namespace, name, err)
		}
		cache[name] = sec
		return sec, nil
	}

	h := sha256.New()
	if err := hashSecretEnvsAndMounts(h, server, getSecret); err != nil {
		return "", err
	}
	if err := hashContainerAndVolumeSecrets(h, server, getSecret); err != nil {
		return "", err
	}

	return hex.EncodeToString(h.Sum(nil))[:16], nil
}

func hashSecretEnvsAndMounts(
	h interface{ Write([]byte) (int, error) },
	server *mlflowv1alpha1.MLflowServer,
	getSecret func(string) (*corev1.Secret, error),
) error {
	for _, se := range server.Spec.SecretEnv {
		sec, err := getSecret(se.SecretKeyRef.Name)
		if err != nil {
			return err
		}
		if _, ok := sec.Data[se.SecretKeyRef.Key]; !ok {
			return &SecretNotFoundError{SecretName: se.SecretKeyRef.Name, Key: se.SecretKeyRef.Key}
		}
		writeSecretMetadataEntry(h, "secretEnv:"+se.Name+":"+se.SecretKeyRef.Key, sec)
	}

	for _, sm := range server.Spec.SecretMounts {
		sec, err := getSecret(sm.SecretName)
		if err != nil {
			return err
		}
		writeSecretMetadataEntry(h, "secretMount:"+sm.Name, sec)
	}

	return hashEnvSecretRefs(h, "extraEnv", server.Spec.ExtraEnv, getSecret)
}

func hashContainerAndVolumeSecrets(
	h interface{ Write([]byte) (int, error) },
	server *mlflowv1alpha1.MLflowServer,
	getSecret func(string) (*corev1.Secret, error),
) error {
	for _, ctr := range server.Spec.InitContainers {
		if err := hashEnvSecretRefs(h, "init:"+ctr.Name, ctr.Env, getSecret); err != nil {
			return err
		}
	}
	for _, ctr := range server.Spec.ExtraContainers {
		if err := hashEnvSecretRefs(h, "extra:"+ctr.Name, ctr.Env, getSecret); err != nil {
			return err
		}
	}
	for _, vol := range server.Spec.ExtraVolumes {
		if err := hashExtraVolumeSecrets(h, vol, getSecret); err != nil {
			return err
		}
	}
	return nil
}

func hashExtraVolumeSecrets(
	h interface{ Write([]byte) (int, error) },
	vol mlflowv1alpha1.ExtraVolume,
	getSecret func(string) (*corev1.Secret, error),
) error {
	if vol.Secret != nil {
		sec, err := getSecret(vol.Secret.SecretName)
		if err != nil {
			var notFound *SecretNotFoundError
			if vol.Secret.Optional != nil && *vol.Secret.Optional && errors.As(err, &notFound) {
				return nil
			}
			return err
		}
		writeSecretMetadataEntry(h, "extraVolume:"+vol.Name, sec)
	}
	if vol.Projected == nil {
		return nil
	}
	for idx, src := range vol.Projected.Sources {
		if src.Secret == nil {
			continue
		}
		sec, err := getSecret(src.Secret.Name)
		if err != nil {
			var notFound *SecretNotFoundError
			if src.Secret.Optional != nil && *src.Secret.Optional && errors.As(err, &notFound) {
				continue
			}
			return err
		}
		writeSecretMetadataEntry(h, fmt.Sprintf("projectedVolume:%s:%d", vol.Name, idx), sec)
	}
	return nil
}

func hashEnvSecretRefs(
	h interface{ Write([]byte) (int, error) },
	scope string,
	vars []mlflowv1alpha1.EnvVar,
	getSecret func(string) (*corev1.Secret, error),
) error {
	for _, ev := range vars {
		if ev.ValueFrom == nil || ev.ValueFrom.SecretKeyRef == nil {
			continue
		}
		ref := ev.ValueFrom.SecretKeyRef
		sec, err := getSecret(ref.Name)
		if err != nil {
			return err
		}
		if _, ok := sec.Data[ref.Key]; !ok {
			return &SecretNotFoundError{SecretName: ref.Name, Key: ref.Key}
		}
		writeSecretMetadataEntry(h, scope+":"+ev.Name+":"+ref.Key, sec)
	}
	return nil
}

func writeSecretMetadataEntry(h interface{ Write([]byte) (int, error) }, scope string, sec *corev1.Secret) {
	keys := make([]string, 0, len(sec.Data))
	for k := range sec.Data {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	metaVal := fmt.Sprintf("%s|%s|%s|%s", sec.Name, sec.UID, sec.ResourceVersion, strings.Join(keys, ","))
	writeHashEntry(h, scope, []byte(metaVal))
}

func writeHashEntry(h interface{ Write([]byte) (int, error) }, key string, val []byte) {
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte("="))
	_, _ = h.Write([]byte(strconv.Itoa(len(val))))
	_, _ = h.Write([]byte(":"))
	_, _ = h.Write(val)
	_, _ = h.Write([]byte("\n"))
}

func renderConfigJSON(server *mlflowv1alpha1.MLflowServer, artifactRoot string) ([]byte, error) {
	port := server.Spec.Port
	if port == 0 {
		port = mlflowv1alpha1.DefaultServerPort
	}
	workers := server.Spec.Workers
	if workers == 0 {
		workers = 4
	}
	serveArtifacts := true
	if server.Spec.ArtifactStore.ServeArtifacts != nil {
		serveArtifacts = *server.Spec.ArtifactStore.ServeArtifacts
	}
	backendType := server.Spec.BackendStore.Type
	if backendType == "" {
		backendType = mlflowv1alpha1.BackendStoreTypeSQLite
	}
	artifactType := server.Spec.ArtifactStore.Type
	if artifactType == "" {
		artifactType = mlflowv1alpha1.ArtifactStoreTypeLocal
	}

	payload := map[string]any{
		"server": map[string]any{
			"name":    server.Name,
			"port":    port,
			"workers": workers,
		},
		"backendStore": map[string]any{
			"type": string(backendType),
		},
		"artifactStore": map[string]any{
			"type":           string(artifactType),
			"root":           artifactRoot,
			"serveArtifacts": serveArtifacts,
			"artifactsOnly":  server.Spec.ArtifactStore.ArtifactsOnly,
		},
	}

	if server.Spec.Config != nil && len(server.Spec.Config.Raw) > 0 {
		var custom map[string]any
		if err := json.Unmarshal(server.Spec.Config.Raw, &custom); err != nil {
			return nil, fmt.Errorf("unmarshal spec.config: %w", err)
		}
		payload["config"] = custom
	}

	return json.Marshal(payload)
}

// computeConfigMetadataHash deterministically hashes non-sensitive config fields and referenced
// Secret metadata (Name, UID, ResourceVersion, key names) without hashing raw secret payloads.
func computeConfigMetadataHash(
	server *mlflowv1alpha1.MLflowServer,
	configJSON []byte,
	secretsCache map[string]*corev1.Secret,
	extraFingerprint string,
) string {
	h := sha256.New()
	writeHashEntry(h, ConfigJSONKey, configJSON)

	if storeSpecBytes, err := json.Marshal(struct {
		BackendStore  mlflowv1alpha1.BackendStoreSpec  `json:"backendStore"`
		ArtifactStore mlflowv1alpha1.ArtifactStoreSpec `json:"artifactStore"`
		Auth          *mlflowv1alpha1.ServerAuthSpec   `json:"auth,omitempty"`
	}{
		BackendStore:  server.Spec.BackendStore,
		ArtifactStore: server.Spec.ArtifactStore,
		Auth:          server.Spec.Auth,
	}); err == nil {
		writeHashEntry(h, "__storeSpec__", storeSpecBytes)
	}

	secretNames := make([]string, 0, len(secretsCache))
	for name := range secretsCache {
		secretNames = append(secretNames, name)
	}
	sort.Strings(secretNames)
	for _, name := range secretNames {
		writeSecretMetadataEntry(h, "secret:"+name, secretsCache[name])
	}

	writeHashEntry(h, "__extra__", []byte(extraFingerprint))
	return hex.EncodeToString(h.Sum(nil))[:10]
}
