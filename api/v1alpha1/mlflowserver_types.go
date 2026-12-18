package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

const (
	// PrimaryContainerName is the reserved name of the operator-managed MLflow container.
	PrimaryContainerName = "mlflow"

	// DefaultServerImage is the default container image for the MLflow tracking server.
	DefaultServerImage = "ghcr.io/mlflow/mlflow:v3.18.2"

	// DefaultServerPort is the default listening port of the MLflow tracking server.
	DefaultServerPort int32 = 5000

	// DefaultModelServingPort is the default listening port of served model containers.
	DefaultModelServingPort int32 = 5001

	// DefaultSQLitePath is the default local SQLite database path when using sqlite backend store.
	DefaultSQLitePath = "/mlflow/mlflow.db"

	// DefaultLocalArtifactPath is the default local artifact root path when using local artifact store.
	DefaultLocalArtifactPath = "/mlflow/artifacts"

	// DefaultMetricsPath is the default Prometheus scrape path when metrics annotations are enabled.
	DefaultMetricsPath = "/metrics"

	// DefaultHealthPath is the default HTTP health probe path for MLflow servers and served models.
	DefaultHealthPath = "/health"
)

// BackendStoreType selects the backend metadata store used by MLflow.
// +kubebuilder:validation:Enum=sqlite;postgresql;mysql;mssql;custom
type BackendStoreType string

const (
	BackendStoreTypeSQLite     BackendStoreType = "sqlite"
	BackendStoreTypePostgreSQL BackendStoreType = "postgresql"
	BackendStoreTypeMySQL      BackendStoreType = "mysql"
	BackendStoreTypeMSSQL      BackendStoreType = "mssql"
	BackendStoreTypeCustom     BackendStoreType = "custom"
)

// ArtifactStoreType selects how MLflow stores and serves artifacts.
// +kubebuilder:validation:Enum=local;s3;gcs;azure;none
type ArtifactStoreType string

const (
	ArtifactStoreTypeLocal ArtifactStoreType = "local"
	ArtifactStoreTypeS3    ArtifactStoreType = "s3"
	ArtifactStoreTypeGCS   ArtifactStoreType = "gcs"
	ArtifactStoreTypeAzure ArtifactStoreType = "azure"
	ArtifactStoreTypeNone  ArtifactStoreType = "none"
)

// RolloutStrategyType defines how MLflow server Pods are replaced during updates.
// +kubebuilder:validation:Enum=RollingUpdate;Recreate
type RolloutStrategyType string

const (
	RolloutStrategyRollingUpdate RolloutStrategyType = "RollingUpdate"
	RolloutStrategyRecreate      RolloutStrategyType = "Recreate"
)

// ModelVersionPolicy determines which registered model versions are eligible for serving.
// +kubebuilder:validation:Enum=latest;all
type ModelVersionPolicy string

const (
	ModelVersionPolicyLatest ModelVersionPolicy = "latest"
	ModelVersionPolicyAll    ModelVersionPolicy = "all"
)

// MLflowServerPhase summarizes the high-level lifecycle state of an MLflowServer.
// +kubebuilder:validation:Enum=Pending;Progressing;Running;Degraded;Failed;ScaledToZero
type MLflowServerPhase string

const (
	PhasePending      MLflowServerPhase = "Pending"
	PhaseProgressing  MLflowServerPhase = "Progressing"
	PhaseRunning      MLflowServerPhase = "Running"
	PhaseDegraded     MLflowServerPhase = "Degraded"
	PhaseFailed       MLflowServerPhase = "Failed"
	PhaseScaledToZero MLflowServerPhase = "ScaledToZero"
)

// Condition type constants for MLflowServerStatus.Conditions.
const (
	ConditionReady          = "Ready"
	ConditionProgressing    = "Progressing"
	ConditionDegraded       = "Degraded"
	ConditionModelSyncReady = "ModelSyncReady"
)

// DatabaseCredentialsSecretRef references username and password keys in a Kubernetes Secret.
type DatabaseCredentialsSecretRef struct {
	// Name of the Kubernetes Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key in the Secret storing the database username.
	// +kubebuilder:default="username"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	UsernameKey string `json:"usernameKey,omitempty"`

	// Key in the Secret storing the database password.
	// +kubebuilder:default="password"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`
}

// S3CredentialsSecretRef references S3 access credentials in a Kubernetes Secret.
type S3CredentialsSecretRef struct {
	// Name of the Kubernetes Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key in the Secret storing AWS_ACCESS_KEY_ID.
	// +kubebuilder:default="accessKeyId"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	AccessKeyIDKey string `json:"accessKeyIdKey,omitempty"`

	// Key in the Secret storing AWS_SECRET_ACCESS_KEY.
	// +kubebuilder:default="secretAccessKey"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +optional
	SecretAccessKeyKey string `json:"secretAccessKeyKey,omitempty"`
}

// TrackingAuthSecretRef references credentials used by the operator when calling the MLflow REST API.
// +kubebuilder:validation:XValidation:rule="!(has(self.tokenKey) && size(self.tokenKey) > 0 && ((has(self.usernameKey) && size(self.usernameKey) > 0) || (has(self.passwordKey) && size(self.passwordKey) > 0)))",message="tokenKey cannot be combined with usernameKey or passwordKey"
// +kubebuilder:validation:XValidation:rule="(has(self.tokenKey) && size(self.tokenKey) > 0) || (has(self.usernameKey) && size(self.usernameKey) > 0) || (has(self.passwordKey) && size(self.passwordKey) > 0)",message="trackingAuthSecretRef must specify tokenKey or usernameKey/passwordKey"
type TrackingAuthSecretRef struct {
	// Name of the Kubernetes Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key in the Secret storing the HTTP basic-auth username.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	UsernameKey string `json:"usernameKey,omitempty"`

	// Key in the Secret storing the HTTP basic-auth password.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PasswordKey string `json:"passwordKey,omitempty"`

	// Key in the Secret storing a Bearer token. Mutually exclusive with usernameKey/passwordKey.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	TokenKey string `json:"tokenKey,omitempty"`
}

// TLSConfig configures optional CA certificate verification from a Kubernetes Secret.
type TLSConfig struct {
	// Secret key containing PEM-encoded CA certificate(s).
	CASecretRef *SecretKeyRef `json:"caSecretRef,omitempty"`
}

// SecretKeyRef selects a key from a Kubernetes Secret in the same namespace.
type SecretKeyRef struct {
	// Name of the Kubernetes Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key inside the Secret.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// ConfigMapKeyRef selects a key from a Kubernetes ConfigMap in the same namespace.
type ConfigMapKeyRef struct {
	// Name of the Kubernetes ConfigMap.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`

	// Key inside the ConfigMap.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Key string `json:"key"`
}

// BackendStoreSpec configures the MLflow backend store without accepting plaintext credentials.
// +kubebuilder:validation:XValidation:rule="self.type == 'sqlite' || self.type == 'custom' || (has(self.host) && size(self.host) > 0 && has(self.database) && size(self.database) > 0 && has(self.credentialsSecretRef))",message="host, database, and credentialsSecretRef are required for postgresql, mysql, and mssql backend stores"
// +kubebuilder:validation:XValidation:rule="self.type != 'custom' || (has(self.uriSecretRef) && !has(self.credentialsSecretRef))",message="uriSecretRef is required and credentialsSecretRef is not allowed when backendStore.type is custom"
// +kubebuilder:validation:XValidation:rule="self.type == 'custom' || !has(self.uriSecretRef)",message="uriSecretRef is only valid when backendStore.type is custom"
// +kubebuilder:validation:XValidation:rule="self.type != 'sqlite' || !has(self.credentialsSecretRef)",message="credentialsSecretRef is not allowed when backendStore.type is sqlite"
type BackendStoreSpec struct {
	// Backend store engine type.
	// +kubebuilder:default="sqlite"
	// +optional
	Type BackendStoreType `json:"type,omitempty"`

	// Database host or service DNS name (must not include scheme or embedded credentials).
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == '' || (!self.contains('://') && !self.contains('@') && !self.contains('/') && !self.contains(' ') && !self.contains('\\t') && !self.contains('\\n') && !self.contains('\\r'))",message="host must be a bare hostname or IP without scheme, path, whitespace, or embedded credentials"
	// +optional
	Host string `json:"host,omitempty"`

	// Database TCP port. Defaults per dialect (5432 postgresql, 3306 mysql, 1433 mssql).
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Database name.
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:XValidation:rule="self == '' || (!self.contains('://') && !self.contains('@') && !self.contains(' ') && !self.contains('\\t') && !self.contains('\\n') && !self.contains('\\r'))",message="database must not contain scheme, whitespace, or embedded credentials"
	// +optional
	Database string `json:"database,omitempty"`

	// Optional SQLAlchemy dialect driver (e.g., psycopg2, pymysql, pyodbc).
	// +kubebuilder:validation:MaxLength=64
	// +kubebuilder:validation:Pattern=`^[a-zA-Z0-9_-]*$`
	// +optional
	Driver string `json:"driver,omitempty"`

	// Optional non-sensitive query parameters appended to the SQL connection URI (e.g., sslmode: require).
	// +kubebuilder:validation:MaxProperties=16
	// +kubebuilder:validation:XValidation:rule="self.all(k, !(k in ['password','PASSWORD','Password','passwd','PASSWD','pwd','PWD','secret','SECRET','token','TOKEN','apiKey','api_key','API_KEY','credential','credentials']))",message="queryParams must not contain secret or password keys"
	// +optional
	QueryParams map[string]string `json:"queryParams,omitempty"`

	// Reference to a Kubernetes Secret storing database username and password.
	// +optional
	CredentialsSecretRef *DatabaseCredentialsSecretRef `json:"credentialsSecretRef,omitempty"`

	// File path for the SQLite database when type is sqlite.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	SQLitePath string `json:"sqlitePath,omitempty"`

	// Reference to a Kubernetes Secret key storing the complete backend store URI when type is custom.
	// +optional
	URISecretRef *SecretKeyRef `json:"uriSecretRef,omitempty"`

	// Optional TLS CA configuration for database connections.
	// +optional
	TLS *TLSConfig `json:"tls,omitempty"`
}

// S3ArtifactConfig configures S3 or S3-compatible (MinIO, Ceph, R2) artifact storage.
type S3ArtifactConfig struct {
	// S3 bucket name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="!self.contains('://') && !self.contains('@') && !self.contains(' ')",message="s3.bucket must be a plain bucket name without scheme or credentials"
	Bucket string `json:"bucket"`

	// Optional key prefix inside the bucket.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// Optional S3-compatible endpoint URL (e.g., https://minio.minio.svc.cluster.local:9000).
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self == '' || ((self.startsWith('http://') || self.startsWith('https://')) && !self.contains('@'))",message="s3.endpointURL must use http:// or https:// without embedded credentials"
	// +optional
	EndpointURL string `json:"endpointURL,omitempty"`

	// Optional AWS region.
	// +kubebuilder:validation:MaxLength=64
	// +optional
	Region string `json:"region,omitempty"`

	// Disable TLS certificate verification for S3 endpoint connections.
	// +optional
	IgnoreTLS bool `json:"ignoreTLS,omitempty"`

	// Optional Secret containing S3 access key ID and secret access key (omit for IRSA/Workload Identity).
	// +optional
	CredentialsSecretRef *S3CredentialsSecretRef `json:"credentialsSecretRef,omitempty"`
}

// GCSArtifactConfig configures Google Cloud Storage artifact storage.
type GCSArtifactConfig struct {
	// GCS bucket name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="!self.contains('://') && !self.contains('@') && !self.contains(' ')",message="gcs.bucket must be a plain bucket name without scheme or credentials"
	Bucket string `json:"bucket"`

	// Optional object prefix inside the bucket.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// Optional Secret key storing service-account JSON credentials (mounted as GOOGLE_APPLICATION_CREDENTIALS).
	// +optional
	CredentialsSecretRef *SecretKeyRef `json:"credentialsSecretRef,omitempty"`
}

// AzureArtifactConfig configures Azure Blob Storage artifact storage.
type AzureArtifactConfig struct {
	// Azure Blob container name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Container string `json:"container"`

	// Azure Storage account name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="!self.contains('://') && !self.contains('@') && !self.contains(' ')",message="azure.storageAccount must be a plain account name without scheme or credentials"
	StorageAccount string `json:"storageAccount"`

	// Optional blob path prefix.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Prefix string `json:"prefix,omitempty"`

	// Optional Secret key storing AZURE_STORAGE_CONNECTION_STRING.
	// +optional
	CredentialsSecretRef *SecretKeyRef `json:"credentialsSecretRef,omitempty"`
}

// LocalArtifactConfig configures local filesystem or PVC-backed artifact storage.
type LocalArtifactConfig struct {
	// Directory path inside the container for local artifacts.
	// +kubebuilder:default="/mlflow/artifacts"
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Path string `json:"path,omitempty"`

	// Optional existing PersistentVolumeClaim name in the same namespace. Uses emptyDir when omitted.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ExistingClaim string `json:"existingClaim,omitempty"`
}

// ArtifactStoreSpec configures artifact storage and proxying on the MLflow tracking server.
// +kubebuilder:validation:XValidation:rule="self.type != 's3' || has(self.s3)",message="artifactStore.s3 is required when type is s3"
// +kubebuilder:validation:XValidation:rule="self.type != 'gcs' || has(self.gcs)",message="artifactStore.gcs is required when type is gcs"
// +kubebuilder:validation:XValidation:rule="self.type != 'azure' || has(self.azure)",message="artifactStore.azure is required when type is azure"
type ArtifactStoreSpec struct {
	// Artifact storage backend type.
	// +kubebuilder:default="local"
	// +optional
	Type ArtifactStoreType `json:"type,omitempty"`

	// Enable MLflow artifact proxy serving (--serve-artifacts).
	// +kubebuilder:default=true
	// +optional
	ServeArtifacts *bool `json:"serveArtifacts,omitempty"`

	// Run server in artifacts-only mode (--artifacts-only).
	// +optional
	ArtifactsOnly bool `json:"artifactsOnly,omitempty"`

	// Optional explicit artifact root/destination URI override (must not contain embedded credentials).
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self == '' || !self.contains('@') || ((self.startsWith('wasbs://') || self.startsWith('wasb://') || self.startsWith('abfss://') || self.startsWith('abfs://')) && !self.split('://')[1].split('@')[0].contains(':'))",message="artifactStore.root must not contain embedded credentials"
	// +optional
	Root string `json:"root,omitempty"`

	// S3 artifact backend configuration (required when type is s3).
	// +optional
	S3 *S3ArtifactConfig `json:"s3,omitempty"`

	// GCS artifact backend configuration (required when type is gcs).
	// +optional
	GCS *GCSArtifactConfig `json:"gcs,omitempty"`

	// Azure Blob artifact backend configuration (required when type is azure).
	// +optional
	Azure *AzureArtifactConfig `json:"azure,omitempty"`

	// Local artifact backend configuration (used when type is local).
	// +optional
	Local *LocalArtifactConfig `json:"local,omitempty"`
}

// ServerAuthSpec configures authentication and TLS used by the operator when communicating with the MLflow server.
type ServerAuthSpec struct {
	// Optional Secret containing credentials used by the operator when calling the MLflow tracking API.
	// +optional
	TrackingAuthSecretRef *TrackingAuthSecretRef `json:"trackingAuthSecretRef,omitempty"`

	// Optional TLS CA bundle mounted into server pods and trusted by the operator's MLflow API client.
	// +optional
	TLS *TLSConfig `json:"tls,omitempty"`
}

// SecretEnvVar injects a Kubernetes Secret key as a container environment variable.
type SecretEnvVar struct {
	// Environment variable name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`

	// Kubernetes Secret and key to inject.
	SecretKeyRef SecretKeyRef `json:"secretKeyRef"`
}

// SecretMount mounts a Kubernetes Secret read-only into the MLflow server container.
type SecretMount struct {
	// Unique volume name for this Secret mount.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Name of the Kubernetes Secret in the same namespace.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	SecretName string `json:"secretName"`

	// Absolute container path where the Secret is mounted read-only.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.startsWith('/') && !self.contains('/..') && self != '/etc/mlflow/config' && !self.startsWith('/etc/mlflow/config/')",message="mountPath must be a normalized absolute path outside /etc/mlflow/config"
	MountPath string `json:"mountPath"`

	// Optional subset of Secret keys to project.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Items []corev1.KeyToPath `json:"items,omitempty"`
}

// EnvVarSource defines a non-literal source for an environment variable value.
// +kubebuilder:validation:XValidation:rule="(has(self.secretKeyRef) ? 1 : 0) + (has(self.configMapKeyRef) ? 1 : 0) + (has(self.fieldRef) ? 1 : 0) == 1",message="exactly one of secretKeyRef, configMapKeyRef, or fieldRef must be set"
type EnvVarSource struct {
	// Selects a key of a Secret in the pod's namespace.
	// +optional
	SecretKeyRef *SecretKeyRef `json:"secretKeyRef,omitempty"`

	// Selects a key of a ConfigMap in the pod's namespace.
	// +optional
	ConfigMapKeyRef *ConfigMapKeyRef `json:"configMapKeyRef,omitempty"`

	// Selects a field of the pod (e.g., metadata.name, metadata.namespace).
	// +optional
	FieldRef *corev1.ObjectFieldSelector `json:"fieldRef,omitempty"`
}

// EnvVar defines a container environment variable with strict CEL guardrails against plaintext secrets.
// +kubebuilder:validation:XValidation:rule="!(has(self.value) && size(self.value) > 0 && has(self.valueFrom))",message="value and valueFrom are mutually exclusive"
// +kubebuilder:validation:XValidation:rule="!has(self.value) || size(self.value) == 0 || (!self.name.upperAscii().contains('PASSWORD') && !self.name.upperAscii().contains('PASSWD') && !self.name.upperAscii().contains('PWD') && !self.name.upperAscii().contains('SECRET') && !self.name.upperAscii().contains('TOKEN') && !self.name.upperAscii().contains('API_KEY') && !self.name.upperAscii().contains('APIKEY') && !self.name.upperAscii().contains('PRIVATE_KEY') && !self.name.upperAscii().contains('ACCESS_KEY') && !self.name.upperAscii().contains('CREDENTIAL') && !self.name.upperAscii().contains('CONNECTION_STRING') && !self.name.upperAscii().contains('AUTHORIZATION') && self.name.upperAscii() != 'MLFLOW_BACKEND_STORE_URI')",message="sensitive environment variables must use valueFrom.secretKeyRef or spec.secretEnv instead of plaintext value"
// +kubebuilder:validation:XValidation:rule="!has(self.value) || !(self.value.contains('://') && self.value.contains('@'))",message="plaintext environment variable values must not contain URLs with embedded credentials"
type EnvVar struct {
	// Environment variable name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=128
	// +kubebuilder:validation:Pattern=`^[A-Za-z_][A-Za-z0-9_]*$`
	Name string `json:"name"`

	// Plaintext value for non-sensitive environment variables.
	// +kubebuilder:validation:MaxLength=1024
	// +optional
	Value string `json:"value,omitempty"`

	// Source for the environment variable's value.
	// +optional
	ValueFrom *EnvVarSource `json:"valueFrom,omitempty"`
}

// ProbeSpec configures an HTTP health probe on a managed container.
type ProbeSpec struct {
	// Whether this probe is enabled.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// HTTP path to probe.
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Path string `json:"path,omitempty"`

	// Number of seconds after container start before probes are initiated.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	// +optional
	InitialDelaySeconds int32 `json:"initialDelaySeconds,omitempty"`

	// How often (in seconds) to perform the probe.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=3600
	// +optional
	PeriodSeconds int32 `json:"periodSeconds,omitempty"`

	// Number of seconds after which the probe times out.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=300
	// +optional
	TimeoutSeconds int32 `json:"timeoutSeconds,omitempty"`

	// Minimum consecutive successes for the probe to be considered successful.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	SuccessThreshold int32 `json:"successThreshold,omitempty"`

	// Minimum consecutive failures for the probe to be considered failed.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=100
	// +optional
	FailureThreshold int32 `json:"failureThreshold,omitempty"`
}

// ProbesSpec configures startup, readiness, and liveness probes for the MLflow container.
type ProbesSpec struct {
	// Startup probe configuration.
	// +optional
	Startup *ProbeSpec `json:"startup,omitempty"`

	// Readiness probe configuration.
	// +optional
	Readiness *ProbeSpec `json:"readiness,omitempty"`

	// Liveness probe configuration.
	// +optional
	Liveness *ProbeSpec `json:"liveness,omitempty"`
}

// RolloutStrategySpec controls how MLflow server Pods are replaced when the template changes.
// +kubebuilder:validation:XValidation:rule="self.type != 'Recreate' || !has(self.maxUnavailable)",message="maxUnavailable cannot be set when rolloutStrategy.type is Recreate"
type RolloutStrategySpec struct {
	// Rollout strategy type (RollingUpdate or Recreate).
	// +kubebuilder:default="RollingUpdate"
	// +optional
	Type RolloutStrategyType `json:"type,omitempty"`

	// Maximum number or percentage of pods that can be unavailable during a RollingUpdate. Defaults to 1.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`

	// Minimum number of seconds a newly ready pod must remain healthy before being considered available.
	// +kubebuilder:default=0
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	// +optional
	MinReadySeconds int32 `json:"minReadySeconds,omitempty"`
}

// SidecarContainerSpec defines an initContainer or extraContainer attached to MLflow server Pods.
type SidecarContainerSpec struct {
	// Container name (must be non-empty, unique, and not the reserved "mlflow" name).
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:XValidation:rule="self.trim() != '' && self.trim() != 'mlflow'",message="container name must not be empty/whitespace or reserved name 'mlflow'"
	Name string `json:"name"`

	// Container image reference.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="self.trim() != ''",message="container image must not be empty or whitespace"
	Image string `json:"image"`

	// Image pull policy.
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Entrypoint command array.
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Command []string `json:"command,omitempty"`

	// Arguments to the entrypoint.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=512
	// +optional
	Args []string `json:"args,omitempty"`

	// Container working directory.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	WorkingDir string `json:"workingDir,omitempty"`

	// Container environment variables (validated against plaintext secrets).
	// +kubebuilder:validation:MaxItems=64
	// +optional
	Env []EnvVar `json:"env,omitempty"`

	// Exposed container ports.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	Ports []corev1.ContainerPort `json:"ports,omitempty"`

	// Compute resource requests and limits.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Volume mounts attached to this container.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	VolumeMounts []corev1.VolumeMount `json:"volumeMounts,omitempty"`

	// Container security context.
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`
}

// ExtraVolume defines a modern Kubernetes volume that can be attached to MLflow server Pods.
// +kubebuilder:validation:XValidation:rule="(has(self.emptyDir) ? 1 : 0) + (has(self.configMap) ? 1 : 0) + (has(self.secret) ? 1 : 0) + (has(self.persistentVolumeClaim) ? 1 : 0) + (has(self.projected) ? 1 : 0) == 1",message="exactly one volume source (emptyDir, configMap, secret, persistentVolumeClaim, or projected) must be set"
type ExtraVolume struct {
	// Unique volume name.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=63
	// +kubebuilder:validation:Pattern=`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`
	Name string `json:"name"`

	// Temporary directory sharing a pod's lifetime.
	// +optional
	EmptyDir *corev1.EmptyDirVolumeSource `json:"emptyDir,omitempty"`

	// ConfigMap volume source.
	// +optional
	ConfigMap *corev1.ConfigMapVolumeSource `json:"configMap,omitempty"`

	// Secret volume source.
	// +optional
	Secret *corev1.SecretVolumeSource `json:"secret,omitempty"`

	// PersistentVolumeClaim volume source.
	// +optional
	PersistentVolumeClaim *corev1.PersistentVolumeClaimVolumeSource `json:"persistentVolumeClaim,omitempty"`

	// Projected volume source.
	// +optional
	Projected *corev1.ProjectedVolumeSource `json:"projected,omitempty"`
}

// ServiceSpec configures the optional Kubernetes Service fronting the MLflow tracking server.
// +kubebuilder:validation:XValidation:rule="!has(self.nodePort) || self.type == 'NodePort' || self.type == 'LoadBalancer'",message="nodePort is only valid when service.type is NodePort or LoadBalancer"
type ServiceSpec struct {
	// Whether the operator manages a Service for the MLflow server.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Kubernetes Service type.
	// +kubebuilder:default="ClusterIP"
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +optional
	Type corev1.ServiceType `json:"type,omitempty"`

	// Service port. Defaults to spec.port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Optional static NodePort (30000-32767) when type is NodePort or LoadBalancer.
	// +kubebuilder:validation:Minimum=30000
	// +kubebuilder:validation:Maximum=32767
	// +optional
	NodePort *int32 `json:"nodePort,omitempty"`

	// Additional annotations applied to the managed Service.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`

	// Additional labels applied to the managed Service.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	Labels map[string]string `json:"labels,omitempty"`
}

// PodDisruptionBudgetSpec configures an optional managed PodDisruptionBudget for MLflow server Pods.
// +kubebuilder:validation:XValidation:rule="!(has(self.minAvailable) && has(self.maxUnavailable))",message="minAvailable and maxUnavailable are mutually exclusive"
type PodDisruptionBudgetSpec struct {
	// Whether the operator manages a PodDisruptionBudget.
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Minimum number or percentage of pods that must remain available during voluntary disruptions.
	// +optional
	MinAvailable *intstr.IntOrString `json:"minAvailable,omitempty"`

	// Maximum number or percentage of pods that can be unavailable during voluntary disruptions.
	// +optional
	MaxUnavailable *intstr.IntOrString `json:"maxUnavailable,omitempty"`
}

// MetricsSpec configures optional Prometheus scrape annotations on MLflow server Pods.
type MetricsSpec struct {
	// Whether prometheus.io/{scrape,port,path} annotations are added to MLflow server Pods.
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Scrape port written to prometheus.io/port. Defaults to spec.port.
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Scrape path written to prometheus.io/path. Defaults to /metrics.
	// +kubebuilder:default="/metrics"
	// +kubebuilder:validation:MaxLength=256
	// +optional
	Path string `json:"path,omitempty"`
}

// ModelServiceSpec configures per-model Kubernetes Services created for synced models.
type ModelServiceSpec struct {
	// Whether to create a ClusterIP Service for each served model Deployment.
	// +kubebuilder:default=true
	// +optional
	Enabled *bool `json:"enabled,omitempty"`

	// Kubernetes Service type for served models.
	// +kubebuilder:default="ClusterIP"
	// +kubebuilder:validation:Enum=ClusterIP;NodePort;LoadBalancer
	// +optional
	Type corev1.ServiceType `json:"type,omitempty"`

	// Additional annotations applied to each model Service.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	Annotations map[string]string `json:"annotations,omitempty"`
}

// ModelServingSpec configures optional automatic discovery and Kubernetes serving of registered MLflow models.
type ModelServingSpec struct {
	// Enable automatic syncing and serving of registered models from the MLflow model registry.
	// +kubebuilder:default=false
	// +optional
	Enabled bool `json:"enabled,omitempty"`

	// Polling interval in seconds for synchronizing registered models from MLflow.
	// +kubebuilder:default=60
	// +kubebuilder:validation:Minimum=5
	// +kubebuilder:validation:Maximum=86400
	// +optional
	SyncPeriodSeconds int32 `json:"syncPeriodSeconds,omitempty"`

	// Container image used to run `mlflow models serve`. Defaults to spec.image when omitted.
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// Image pull policy for model serving pods. Defaults to spec.imagePullPolicy.
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// MLflow environment manager passed to --env-manager (local, virtualenv, or conda).
	// +kubebuilder:default="local"
	// +kubebuilder:validation:Enum=local;virtualenv;conda
	// +optional
	EnvManager string `json:"envManager,omitempty"`

	// Listening HTTP port for served model containers.
	// +kubebuilder:default=5001
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Default replica count for each served model Deployment (overridable via mlflowOperator-replicas tag).
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Maximum number of concurrent model Deployments managed for this MLflowServer.
	// +kubebuilder:default=20
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=200
	// +optional
	MaxModels int32 `json:"maxModels,omitempty"`

	// Which versions of each registered model to serve (latest or all).
	// +kubebuilder:default="latest"
	// +optional
	VersionPolicy ModelVersionPolicy `json:"versionPolicy,omitempty"`

	// Optional list of MLflow stages to include (e.g., ["Production"]). Empty matches all stages.
	// +kubebuilder:validation:MaxItems=10
	// +kubebuilder:validation:items:MaxLength=64
	// +optional
	Stages []string `json:"stages,omitempty"`

	// Optional allowlist of registered model names to serve. Empty matches all registered models.
	// +kubebuilder:validation:MaxItems=64
	// +kubebuilder:validation:items:MaxLength=128
	// +optional
	ModelNames []string `json:"modelNames,omitempty"`

	// Write deployment status messages back to MLflow registered model descriptions.
	// +kubebuilder:default=false
	// +optional
	UpdateModelDescription bool `json:"updateModelDescription,omitempty"`

	// Default resource requests and limits for served model containers when not overridden by model tags.
	// +optional
	DefaultResources corev1.ResourceRequirements `json:"defaultResources,omitempty"`

	// Optional Service settings for each served model.
	// +optional
	Service *ModelServiceSpec `json:"service,omitempty"`

	// Optional ServiceAccountName for model serving pods. Defaults to spec.serviceAccountName.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Optional nodeSelector for model serving pods.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Optional extra environment variables for model serving pods (validated against plaintext secrets).
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraEnv []EnvVar `json:"extraEnv,omitempty"`

	// Optional health probes for model serving containers.
	// +optional
	Probes *ProbesSpec `json:"probes,omitempty"`
}

// MLflowServerSpec defines the desired state of an MLflowServer instance.
// +kubebuilder:validation:XValidation:rule="!has(self.initContainers) || self.initContainers.all(a, self.initContainers.filter(b, b.name.trim() == a.name.trim()).size() == 1)",message="initContainers must not contain duplicate container names"
// +kubebuilder:validation:XValidation:rule="!has(self.extraContainers) || self.extraContainers.all(a, self.extraContainers.filter(b, b.name.trim() == a.name.trim()).size() == 1)",message="extraContainers must not contain duplicate container names"
// +kubebuilder:validation:XValidation:rule="!has(self.initContainers) || !has(self.extraContainers) || self.initContainers.all(i, self.extraContainers.all(e, i.name.trim() != e.name.trim()))",message="initContainers and extraContainers must not share container names"
// +kubebuilder:validation:XValidation:rule="!(has(self.modelServing) && self.modelServing.enabled && has(self.service) && has(self.service.enabled) && !self.service.enabled)",message="modelServing.enabled requires service.enabled to be true"
type MLflowServerSpec struct {
	// Number of desired MLflow tracking server Pods.
	// +kubebuilder:default=1
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=100
	// +optional
	Replicas *int32 `json:"replicas,omitempty"`

	// Container image for the MLflow tracking server.
	// +kubebuilder:default="ghcr.io/mlflow/mlflow:v3.18.2"
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=512
	// +optional
	Image string `json:"image,omitempty"`

	// Image pull policy for the MLflow container.
	// +kubebuilder:default="IfNotPresent"
	// +kubebuilder:validation:Enum=Always;IfNotPresent;Never
	// +optional
	ImagePullPolicy corev1.PullPolicy `json:"imagePullPolicy,omitempty"`

	// Image pull secrets used by server and model serving Pods.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ImagePullSecrets []corev1.LocalObjectReference `json:"imagePullSecrets,omitempty"`

	// Optional command override for the MLflow container. Defaults to ["mlflow"].
	// +kubebuilder:validation:MaxItems=16
	// +kubebuilder:validation:items:MaxLength=256
	// +optional
	Command []string `json:"command,omitempty"`

	// HTTP port on which the MLflow tracking server listens.
	// +kubebuilder:default=5000
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=65535
	// +optional
	Port int32 `json:"port,omitempty"`

	// Number of gunicorn worker processes (--workers).
	// +kubebuilder:default=4
	// +kubebuilder:validation:Minimum=1
	// +kubebuilder:validation:Maximum=64
	// +optional
	Workers int32 `json:"workers,omitempty"`

	// Optional extra gunicorn options (--gunicorn-opts).
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:XValidation:rule="!self.contains('\\n') && !(self.contains('://') && self.contains('@'))",message="gunicornOpts must not contain newlines or URLs with embedded credentials"
	// +optional
	GunicornOpts string `json:"gunicornOpts,omitempty"`

	// Optional extra CLI flags appended to `mlflow server` (cannot override managed flags or contain credentials).
	// +kubebuilder:validation:MaxItems=32
	// +kubebuilder:validation:items:MaxLength=256
	// +kubebuilder:validation:XValidation:rule="self.all(a, !(a.contains('://') && a.contains('@')) && !a.trim().startsWith('--backend-store-uri') && !a.trim().startsWith('--host') && !a.trim().startsWith('--port') && !a.trim().startsWith('--workers') && !a.trim().startsWith('--default-artifact-root') && !a.trim().startsWith('--artifacts-destination') && !a.trim().startsWith('--serve-artifacts') && !a.trim().startsWith('--no-serve-artifacts') && !a.trim().startsWith('--artifacts-only') && !a.trim().startsWith('--gunicorn-opts') && !a.trim().startsWith('-h') && !a.trim().startsWith('-p') && !a.trim().startsWith('-w'))",message="extraArgs must not override operator-managed flags or contain embedded credentials"
	// +optional
	ExtraArgs []string `json:"extraArgs,omitempty"`

	// Backend metadata store configuration.
	// +optional
	BackendStore BackendStoreSpec `json:"backendStore,omitempty"`

	// Artifact storage and proxying configuration.
	// +optional
	ArtifactStore ArtifactStoreSpec `json:"artifactStore,omitempty"`

	// Optional authentication and TLS configuration for MLflow API communication.
	// +optional
	Auth *ServerAuthSpec `json:"auth,omitempty"`

	// Optional structured configuration rendered into /etc/mlflow/config/mlflow-config.json (plaintext secret keys rejected).
	// +kubebuilder:pruning:PreserveUnknownFields
	// +kubebuilder:validation:Schemaless
	// +optional
	Config *apiextensionsv1.JSON `json:"config,omitempty"`

	// Typed Kubernetes Secret keys injected as environment variables into the MLflow container.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	SecretEnv []SecretEnvVar `json:"secretEnv,omitempty"`

	// Typed Kubernetes Secrets mounted read-only into the MLflow container.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	SecretMounts []SecretMount `json:"secretMounts,omitempty"`

	// Additional environment variables for the MLflow container (sensitive names must use valueFrom.secretKeyRef).
	// +kubebuilder:validation:MaxItems=64
	// +optional
	ExtraEnv []EnvVar `json:"extraEnv,omitempty"`

	// Optional automatic model discovery and serving configuration.
	// +optional
	ModelServing *ModelServingSpec `json:"modelServing,omitempty"`

	// Pod rollout strategy and soak-window configuration.
	// +optional
	RolloutStrategy RolloutStrategySpec `json:"rolloutStrategy,omitempty"`

	// Pause Pod template rollouts without modifying existing Pods.
	// +optional
	Paused bool `json:"paused,omitempty"`

	// Compute resource requests and limits for the MLflow container.
	// +optional
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Startup, readiness, and liveness probe overrides.
	// +optional
	Probes *ProbesSpec `json:"probes,omitempty"`

	// ServiceAccountName assigned to MLflow server Pods.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	ServiceAccountName string `json:"serviceAccountName,omitempty"`

	// Pod-level security context (defaults to runAsNonRoot: true and RuntimeDefault seccomp).
	// +optional
	PodSecurityContext *corev1.PodSecurityContext `json:"podSecurityContext,omitempty"`

	// Container-level security context (defaults to allowPrivilegeEscalation: false and drop ALL capabilities).
	// +optional
	SecurityContext *corev1.SecurityContext `json:"securityContext,omitempty"`

	// Node selector constraints for MLflow server Pods.
	// +kubebuilder:validation:MaxProperties=32
	// +optional
	NodeSelector map[string]string `json:"nodeSelector,omitempty"`

	// Scheduling tolerations for MLflow server Pods.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	Tolerations []corev1.Toleration `json:"tolerations,omitempty"`

	// Scheduling affinity rules for MLflow server Pods.
	// +optional
	Affinity *corev1.Affinity `json:"affinity,omitempty"`

	// Pod topology spread constraints.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	TopologySpreadConstraints []corev1.TopologySpreadConstraint `json:"topologySpreadConstraints,omitempty"`

	// PriorityClassName assigned to MLflow server Pods.
	// +kubebuilder:validation:MaxLength=253
	// +optional
	PriorityClassName string `json:"priorityClassName,omitempty"`

	// Optional pod termination grace period in seconds.
	// +kubebuilder:validation:Minimum=0
	// +kubebuilder:validation:Maximum=3600
	// +optional
	TerminationGracePeriodSeconds *int64 `json:"terminationGracePeriodSeconds,omitempty"`

	// Init containers prepended to MLflow server Pods.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	InitContainers []SidecarContainerSpec `json:"initContainers,omitempty"`

	// Sidecar containers appended to MLflow server Pods.
	// +kubebuilder:validation:MaxItems=16
	// +optional
	ExtraContainers []SidecarContainerSpec `json:"extraContainers,omitempty"`

	// Additional volumes attached to MLflow server Pods.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraVolumes []ExtraVolume `json:"extraVolumes,omitempty"`

	// Additional volume mounts attached to the primary MLflow container.
	// +kubebuilder:validation:MaxItems=32
	// +optional
	ExtraVolumeMounts []corev1.VolumeMount `json:"extraVolumeMounts,omitempty"`

	// Additional annotations applied to MLflow server Pods.
	// +kubebuilder:validation:MaxProperties=64
	// +optional
	PodAnnotations map[string]string `json:"podAnnotations,omitempty"`

	// Additional labels applied to MLflow server Pods (reserved operator selector keys rejected).
	// +kubebuilder:validation:MaxProperties=64
	// +kubebuilder:validation:XValidation:rule="self.all(k, !(k in ['app.kubernetes.io/name','app.kubernetes.io/instance','app.kubernetes.io/managed-by','app.kubernetes.io/component','mlflow.trendyol.com/pod-template-hash','mlflow.trendyol.com/config-hash']))",message="podLabels must not override operator-managed selector or hash labels"
	// +optional
	PodLabels map[string]string `json:"podLabels,omitempty"`

	// Managed Kubernetes Service configuration.
	// +optional
	Service *ServiceSpec `json:"service,omitempty"`

	// Optional managed PodDisruptionBudget configuration.
	// +optional
	PodDisruptionBudget *PodDisruptionBudgetSpec `json:"podDisruptionBudget,omitempty"`

	// Optional Prometheus scrape annotations on MLflow server Pods.
	// +optional
	Metrics *MetricsSpec `json:"metrics,omitempty"`
}

// ServedModelStatus reports the reconciliation status of a single served MLflow model version.
type ServedModelStatus struct {
	// Registered MLflow model name.
	ModelName string `json:"modelName"`

	// Registered MLflow model version.
	ModelVersion string `json:"modelVersion"`

	// Current MLflow stage of the model version (if any).
	// +optional
	Stage string `json:"stage,omitempty"`

	// Name of the managed Kubernetes Deployment.
	DeploymentName string `json:"deploymentName"`

	// Name of the managed Kubernetes Service (if enabled).
	// +optional
	ServiceName string `json:"serviceName,omitempty"`

	// Desired replica count on the model Deployment.
	Replicas int32 `json:"replicas"`

	// Ready replica count on the model Deployment.
	ReadyReplicas int32 `json:"readyReplicas"`

	// High-level state of this model deployment (Ready, Progressing, Failed).
	State string `json:"state"`

	// Optional diagnostic message.
	// +optional
	Message string `json:"message,omitempty"`
}

// MLflowServerStatus defines the observed state of an MLflowServer.
type MLflowServerStatus struct {
	// High-level lifecycle phase of the MLflowServer.
	// +optional
	Phase MLflowServerPhase `json:"phase,omitempty"`

	// Most recent .metadata.generation observed by the controller.
	// +optional
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`

	// Total number of active (non-terminating) MLflow server Pods.
	// +optional
	Replicas int32 `json:"replicas"`

	// Number of active MLflow server Pods with Ready=True.
	// +optional
	ReadyReplicas int32 `json:"readyReplicas"`

	// Number of active MLflow server Pods that have passed minReadySeconds availability gating.
	// +optional
	AvailableReplicas int32 `json:"availableReplicas"`

	// Number of active MLflow server Pods matching the current podTemplateHash.
	// +optional
	UpdatedReplicas int32 `json:"updatedReplicas"`

	// Label selector string used by the /scale subresource and HorizontalPodAutoscaler.
	// +optional
	Selector string `json:"selector,omitempty"`

	// Deterministic hash of the desired MLflow server Pod template.
	// +optional
	PodTemplateHash string `json:"podTemplateHash,omitempty"`

	// Deterministic hash of the rendered immutable configuration Secret.
	// +optional
	ConfigHash string `json:"configHash,omitempty"`

	// In-cluster HTTP endpoint of the managed MLflow Service (when enabled).
	// +optional
	ServiceEndpoint string `json:"serviceEndpoint,omitempty"`

	// Count of currently managed served model Deployments.
	// +optional
	ActiveModelsCount int32 `json:"activeModelsCount"`

	// Observed status of each managed served MLflow model.
	// +optional
	ActiveModels []ServedModelStatus `json:"activeModels,omitempty"`

	// Timestamp of the last successful model registry synchronization.
	// +optional
	LastModelSyncTime *metav1.Time `json:"lastModelSyncTime,omitempty"`

	// Standard Kubernetes status conditions (Ready, Progressing, Degraded, ModelSyncReady).
	// +listType=map
	// +listMapKey=type
	// +optional
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:subresource:scale:specpath=.spec.replicas,statuspath=.status.replicas,selectorpath=.status.selector
// +kubebuilder:resource:path=mlflowservers,singular=mlflowserver,shortName=mlf;mlflow
// +kubebuilder:printcolumn:name="Phase",type="string",JSONPath=".status.phase"
// +kubebuilder:printcolumn:name="Ready",type="integer",JSONPath=".status.readyReplicas"
// +kubebuilder:printcolumn:name="Desired",type="integer",JSONPath=".spec.replicas"
// +kubebuilder:printcolumn:name="Models",type="integer",JSONPath=".status.activeModelsCount"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// MLflowServer is the Schema for the mlflowservers API.
type MLflowServer struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   MLflowServerSpec   `json:"spec,omitempty"`
	Status MLflowServerStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// MLflowServerList contains a list of MLflowServer resources.
type MLflowServerList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []MLflowServer `json:"items"`
}
