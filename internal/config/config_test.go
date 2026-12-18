package config

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	mlflowv1alpha1 "github.com/Trendyol/mlflow-operator/api/v1alpha1"
	"github.com/Trendyol/mlflow-operator/internal/mlflow"
)

func TestValidateSpecRejections(t *testing.T) {
	t.Parallel()

	one := intstr.FromInt32(1)
	zero := intstr.FromInt32(0)
	nodePort := int32(30080)

	cases := []struct {
		name   string
		mutate func(*mlflowv1alpha1.MLflowServerSpec)
		reason string
	}{
		{
			name: "plaintext password in structured config",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.Config = &apiextensionsv1.JSON{Raw: []byte(`{"nested":{"dbPassword":"leak"}}`)}
			},
			reason: "PlaintextSecretRejected",
		},
		{
			name: "embedded credential URL in structured config",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.Config = &apiextensionsv1.JSON{Raw: []byte(`{"endpoint":"https://admin:pass@internal.local/api"}`)}
			},
			reason: "PlaintextSecretRejected",
		},
		{
			name: "plaintext secret in extraEnv",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ExtraEnv = []mlflowv1alpha1.EnvVar{{Name: "MY_API_TOKEN", Value: "plaintext"}}
			},
			reason: "PlaintextSecretRejected",
		},
		{
			name: "embedded credentials in backendStore.host",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.BackendStore = mlflowv1alpha1.BackendStoreSpec{
					Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
					Host:                 "user:pass@postgres",
					Database:             "mlflow",
					CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "db-sec"},
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "embedded credentials in s3 endpointURL",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ArtifactStore = mlflowv1alpha1.ArtifactStoreSpec{
					Type: mlflowv1alpha1.ArtifactStoreTypeS3,
					S3: &mlflowv1alpha1.S3ArtifactConfig{
						Bucket:      "mlflow",
						EndpointURL: "https://key:secret@minio.local:9000",
					},
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "extraArgs overriding backend-store-uri",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ExtraArgs = []string{"--backend-store-uri=sqlite:///tmp/x.db"}
			},
			reason: "InvalidSpec",
		},
		{
			name: "reserved primary container name in extraContainers",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ExtraContainers = []mlflowv1alpha1.SidecarContainerSpec{{Name: "mlflow", Image: "busybox:1.37"}}
			},
			reason: "InvalidSpec",
		},
		{
			name: "duplicate container across init and extra",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.InitContainers = []mlflowv1alpha1.SidecarContainerSpec{{Name: "helper", Image: "busybox:1.37"}}
				s.ExtraContainers = []mlflowv1alpha1.SidecarContainerSpec{{Name: "helper", Image: "busybox:1.37"}}
			},
			reason: "InvalidSpec",
		},
		{
			name: "whitespace container image",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ExtraContainers = []mlflowv1alpha1.SidecarContainerSpec{{Name: "sidecar", Image: "   "}}
			},
			reason: "InvalidSpec",
		},
		{
			name: "reserved pod label override",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.PodLabels = map[string]string{"app.kubernetes.io/instance": "hijack"}
			},
			reason: "InvalidSpec",
		},
		{
			name: "recreate with maxUnavailable",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.RolloutStrategy = mlflowv1alpha1.RolloutStrategySpec{
					Type:           mlflowv1alpha1.RolloutStrategyRecreate,
					MaxUnavailable: &one,
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "rolling update with zero maxUnavailable",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.RolloutStrategy = mlflowv1alpha1.RolloutStrategySpec{
					Type:           mlflowv1alpha1.RolloutStrategyRollingUpdate,
					MaxUnavailable: &zero,
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "PDB setting both minAvailable and maxUnavailable",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.PodDisruptionBudget = &mlflowv1alpha1.PodDisruptionBudgetSpec{
					Enabled:        true,
					MinAvailable:   &one,
					MaxUnavailable: &one,
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "nodePort with ClusterIP",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.Service = &mlflowv1alpha1.ServiceSpec{
					Type:     corev1.ServiceTypeClusterIP,
					NodePort: &nodePort,
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "multi-URL embedded credential bypass in structured config",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.Config = &apiextensionsv1.JSON{Raw: []byte(`{"endpoints":"https://ok.local/x https://user:secret@db.internal/y"}`)}
			},
			reason: "PlaintextSecretRejected",
		},
		{
			name: "short flag -p overriding port in extraArgs",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ExtraArgs = []string{"-p9999"}
			},
			reason: "InvalidSpec",
		},
		{
			name: "uncleaned mount path /etc/mlflow/./config bypass",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.SecretMounts = []mlflowv1alpha1.SecretMount{{
					Name:       "custom-sec",
					SecretName: "sec",
					MountPath:  "/etc/mlflow/./config",
				}}
			},
			reason: "InvalidSpec",
		},
		{
			name: "mount collision with /mlflow data directory",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.SecretMounts = []mlflowv1alpha1.SecretMount{{
					Name:       "custom-sec",
					SecretName: "sec",
					MountPath:  "/mlflow/sub",
				}}
			},
			reason: "InvalidSpec",
		},
		{
			name: "extraVolumeMounts referencing undeclared volume",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ExtraVolumeMounts = []corev1.VolumeMount{{Name: "missing-vol", MountPath: "/var/cache/custom"}}
			},
			reason: "InvalidSpec",
		},
		{
			name: "host with embedded port",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.BackendStore = mlflowv1alpha1.BackendStoreSpec{
					Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
					Host:                 "postgres:5432",
					Database:             "mlflow",
					CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "db-sec"},
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "modelServing enabled with service disabled",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				f := false
				s.Service = &mlflowv1alpha1.ServiceSpec{Enabled: &f}
				s.ModelServing = &mlflowv1alpha1.ModelServingSpec{Enabled: true}
			},
			reason: "InvalidSpec",
		},
		{
			name: "modelServing disabled still rejects plaintext secret extraEnv",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ModelServing = &mlflowv1alpha1.ModelServingSpec{
					Enabled:  false,
					ExtraEnv: []mlflowv1alpha1.EnvVar{{Name: "CLIENT_SECRET", Value: "plain"}},
				}
			},
			reason: "PlaintextSecretRejected",
		},
		{
			name: "modelServing extraEnv overriding MLFLOW_TRACKING_URI",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ModelServing = &mlflowv1alpha1.ModelServingSpec{
					Enabled:  true,
					ExtraEnv: []mlflowv1alpha1.EnvVar{{Name: "MLFLOW_TRACKING_URI", Value: "http://evil"}},
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "invalid azure container name",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.ArtifactStore = mlflowv1alpha1.ArtifactStoreSpec{
					Type:  mlflowv1alpha1.ArtifactStoreTypeAzure,
					Azure: &mlflowv1alpha1.AzureArtifactConfig{Container: "bad:pass", StorageAccount: "acct"},
				}
			},
			reason: "InvalidSpec",
		},
		{
			name: "reserved volume mount path",
			mutate: func(s *mlflowv1alpha1.MLflowServerSpec) {
				s.SecretMounts = []mlflowv1alpha1.SecretMount{{
					Name:       "custom-sec",
					SecretName: "sec",
					MountPath:  ConfigMountPath + "/override",
				}}
			},
			reason: "InvalidSpec",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			spec := &mlflowv1alpha1.MLflowServerSpec{}
			tc.mutate(spec)
			err := ValidateSpec(spec)
			if err == nil {
				t.Fatalf("expected validation error for %q, got nil", tc.name)
			}
			if !mlflow.IsNonRetryable(err) {
				t.Fatalf("expected NonRetryableError, got %v", err)
			}
			if tc.reason != "" && mlflow.NonRetryableReason(err) != tc.reason {
				t.Fatalf("expected reason %q, got %q (%v)", tc.reason, mlflow.NonRetryableReason(err), err)
			}
		})
	}
}

func TestRenderPostgreSQLS3RotationAndSecretMode(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mlflowv1alpha1.AddToScheme(scheme)

	dbSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "db-creds", Namespace: "ml"},
		Data: map[string][]byte{
			"username": []byte("mlflow_user"),
			"password": []byte("p@ss/w:rd#1"),
		},
	}
	s3Secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "s3-creds", Namespace: "ml"},
		Data: map[string][]byte{
			"accessKeyId":     []byte("AKIAEXAMPLE"),
			"secretAccessKey": []byte("SECRETEXAMPLE"),
		},
	}
	extraSecret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "extra-sec", Namespace: "ml"},
		Data:       map[string][]byte{"key": []byte("v1")},
	}

	server := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "tracker", Namespace: "ml", UID: "uid-1"},
		Spec: mlflowv1alpha1.MLflowServerSpec{
			BackendStore: mlflowv1alpha1.BackendStoreSpec{
				Type:        mlflowv1alpha1.BackendStoreTypePostgreSQL,
				Host:        "postgres.ml.svc.cluster.local",
				Port:        5432,
				Database:    "mlflow",
				QueryParams: map[string]string{"sslmode": "require"},
				CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{
					Name: "db-creds",
				},
			},
			ArtifactStore: mlflowv1alpha1.ArtifactStoreSpec{
				Type: mlflowv1alpha1.ArtifactStoreTypeS3,
				S3: &mlflowv1alpha1.S3ArtifactConfig{
					Bucket:               "mlflow-bucket",
					Prefix:               "prod",
					EndpointURL:          "https://minio.ml.svc.cluster.local:9000",
					CredentialsSecretRef: &mlflowv1alpha1.S3CredentialsSecretRef{Name: "s3-creds"},
				},
			},
			Config: &apiextensionsv1.JSON{Raw: []byte(`{"logLevel":"INFO"}`)},
			SecretEnv: []mlflowv1alpha1.SecretEnvVar{
				{Name: "CUSTOM_KEY", SecretKeyRef: mlflowv1alpha1.SecretKeyRef{Name: "extra-sec", Key: "key"}},
			},
		},
	}

	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dbSecret, s3Secret, extraSecret).Build()

	r1, err := Render(context.Background(), c, scheme, server)
	if err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	if r1.Secret.Immutable == nil || !*r1.Secret.Immutable {
		t.Fatal("expected rendered config Secret to be immutable")
	}
	if r1.ArtifactRoot != "s3://mlflow-bucket/prod" {
		t.Fatalf("unexpected artifactRoot: %q", r1.ArtifactRoot)
	}
	uri := string(r1.Secret.Data[BackendStoreURIKey])
	if !strings.Contains(uri, "p%40ss%2Fw%3Ard%231") || !strings.HasSuffix(uri, "/mlflow?sslmode=require") {
		t.Fatalf("unexpected URL-escaped backend URI: %q", uri)
	}
	var cfgDoc map[string]any
	if err := json.Unmarshal(r1.Secret.Data[ConfigJSONKey], &cfgDoc); err != nil {
		t.Fatalf("invalid config JSON: %v", err)
	}

	// Rotate extra-sec -> ConfigHash must change automatically.
	extraSecret.Data["key"] = []byte("v2")
	_ = c.Update(context.Background(), extraSecret)

	r2, err := Render(context.Background(), c, scheme, server)
	if err != nil {
		t.Fatalf("Render() after rotation error = %v", err)
	}
	if r2.ConfigHash == r1.ConfigHash || r2.Secret.Name == r1.Secret.Name {
		t.Fatalf("expected new ConfigHash & Secret name after secret rotation, both %s", r1.ConfigHash)
	}

	// Verify SecretFileMode: 0444 by default, 0440 when fsGroup is set.
	if got := SecretFileMode(nil); got != SecretModeNonRoot {
		t.Fatalf("expected 0444 without fsGroup, got %o", got)
	}
	fsg := int64(1000)
	if got := SecretFileMode(&corev1.PodSecurityContext{FSGroup: &fsg}); got != SecretModeFSGroup {
		t.Fatalf("expected 0440 with fsGroup, got %o", got)
	}

	// Verify ReferencedSecretNames deduplication and sorting.
	refs := ReferencedSecretNames(server)
	if len(refs) != 3 || refs[0] != "db-creds" || refs[1] != "extra-sec" || refs[2] != "s3-creds" {
		t.Fatalf("unexpected referenced secrets: %v", refs)
	}

	// Missing secret returns SecretNotFoundError.
	_ = c.Delete(context.Background(), dbSecret)
	_, err = Render(context.Background(), c, scheme, server)
	var notFound *SecretNotFoundError
	if !errors.As(err, &notFound) || notFound.SecretName != "db-creds" {
		t.Fatalf("expected SecretNotFoundError for db-creds, got %v", err)
	}
}

func TestValidateValidEdgeCasesAndIPv6Render(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	_ = corev1.AddToScheme(scheme)
	_ = mlflowv1alpha1.AddToScheme(scheme)

	// Sibling path /etc/mlflow/config-extra, credential-less Azure root, and IPv6 Postgres host must be accepted.
	spec := &mlflowv1alpha1.MLflowServerSpec{
		BackendStore: mlflowv1alpha1.BackendStoreSpec{
			Type:                 mlflowv1alpha1.BackendStoreTypePostgreSQL,
			Host:                 "fd00::1",
			Port:                 5432,
			Database:             "mlflow",
			CredentialsSecretRef: &mlflowv1alpha1.DatabaseCredentialsSecretRef{Name: "db-sec"},
		},
		ArtifactStore: mlflowv1alpha1.ArtifactStoreSpec{
			Type: mlflowv1alpha1.ArtifactStoreTypeAzure,
			Root: "wasbs://artifacts@myaccount.blob.core.windows.net/prod",
			Azure: &mlflowv1alpha1.AzureArtifactConfig{
				Container:      "artifacts",
				StorageAccount: "myaccount",
			},
		},
		SecretMounts: []mlflowv1alpha1.SecretMount{{
			Name:       "extra-cfg",
			SecretName: "extra-sec",
			MountPath:  "/etc/mlflow/config-extra",
		}},
	}
	if err := ValidateSpec(spec); err != nil {
		t.Fatalf("expected valid spec with IPv6 host, Azure URI, and sibling mount path, got: %v", err)
	}

	dbSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "db-sec", Namespace: "ml"},
		Data:       map[string][]byte{"username": []byte("u"), "password": []byte("p")},
	}
	extraSec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "extra-sec", Namespace: "ml"},
		Data:       map[string][]byte{"a": []byte("b")},
	}
	server := &mlflowv1alpha1.MLflowServer{
		ObjectMeta: metav1.ObjectMeta{Name: "ipv6-srv", Namespace: "ml", UID: "uid-ipv6"},
		Spec:       *spec,
	}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(dbSec, extraSec).Build()
	rendered, err := Render(context.Background(), c, scheme, server)
	if err != nil {
		t.Fatalf("Render IPv6: %v", err)
	}
	uri := string(rendered.Secret.Data[BackendStoreURIKey])
	if !strings.Contains(uri, "@[fd00::1]:5432/mlflow") {
		t.Fatalf("expected bracketed IPv6 host in URI, got %q", uri)
	}
}
