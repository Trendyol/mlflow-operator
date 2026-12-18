# mlflow-operator

[![Build](https://github.com/Trendyol/mlflow-operator/actions/workflows/build.yml/badge.svg)](https://github.com/Trendyol/mlflow-operator/actions/workflows/build.yml)
[![Integration](https://github.com/Trendyol/mlflow-operator/actions/workflows/integration.yml/badge.svg)](https://github.com/Trendyol/mlflow-operator/actions/workflows/integration.yml)
[![Coverage](https://img.shields.io/endpoint?url=https://raw.githubusercontent.com/Trendyol/mlflow-operator/badges/coverage.json)](https://github.com/Trendyol/mlflow-operator/actions/workflows/build.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/Trendyol/mlflow-operator/badge)](https://scorecard.dev/viewer/?uri=github.com/Trendyol/mlflow-operator)

Production-grade Kubernetes Operator for [MLflow](https://mlflow.org/) built with Go and `controller-runtime`.

## Features

- **Typed, CEL-validated `MLflowServer` CRD (`mlflow.trendyol.com/v1alpha1`)** (`shortNames: mlf, mlflow`) with `/scale` subresource for `kubectl scale` / HPA, status `Conditions` (`Ready`, `Progressing`, `Degraded`, `ModelSyncReady`), and printer columns.
- **Strict Secret Hygiene & Automatic Rotation**:
  - Plaintext passwords, API keys, tokens, and URLs with embedded credentials are rejected by both Kubernetes API server CEL rules and controller-side validation (including deep checks on schemaless `spec.config`).
  - Sensitive configuration is rendered into **immutable, hash-versioned owned Secrets** (`0444` for non-root distroless Pods, or `0440` when `podSecurityContext.fsGroup` is set) and stale config Secrets are garbage-collected automatically once rollouts complete.
  - Full Secret caching is disabled (`Client.Cache.DisableFor`), while metadata-only watches (`builder.OnlyMetadata`) + field indexes detect external Secret rotations and trigger rolling updates immediately without caching Secret payloads cluster-wide.
- **Safe Rollout Engine & Pod Extensibility**:
  - Direct Pod management with deterministic `PodTemplateHash`, `RollingUpdate` (`maxUnavailable` + `minReadySeconds` soak-window gating via `IsPodAvailable` with deadlock-free rollback handling), `Recreate`, and `spec.paused`.
  - Extensible Pod template: `initContainers`, `extraContainers`, `extraVolumes`, `extraVolumeMounts`, `secretEnv`, `secretMounts`, scheduling (`nodeSelector`, `tolerations`, `affinity`, `topologySpreadConstraints`, `priorityClassName`), security contexts, configurable HTTP probes, optional managed `Service` and `PodDisruptionBudget`, and toggleable `prometheus.io/{scrape,port,path}` annotations.
- **Opt-in MLflow Model Auto-Sync & Serving (`spec.modelServing`)**:
  - Leader-elected per-CR background synchronizer backed by a hardened MLflow REST API client (pooled transport, bounded timeouts, response size limits, strict JSON decoding, typed permanent vs transient errors).
  - Automatically deploys RFC 1123-safe `Deployment` + `Service` pairs for matched registered model versions, supports `mlflowOperator-*` model version tags for resource/replica overrides, and prunes stale models on removal or disablement.
- **Hardened Operability**:
  - Multi-arch distroless container (`USER 65532:65532`, `readOnlyRootFilesystem: true`, `drop: ["ALL"]`, `RuntimeDefault` seccomp).
  - Native HTTPS authn/authz metrics on `:8443` (`filters.WithAuthenticationAndAuthorization`), custom Prometheus metrics with clean series pruning, and namespace-scoped watch mode (`--watch-namespace` / `WATCH_NAMESPACE`).

## Quickstart

### Install CRDs and Operator (Cluster-Wide)

```sh
# Install the MLflowServer CRD (server-side apply)
make install

# Build and push the operator image
make docker-build docker-push IMG=<registry>/mlflow-operator:<tag>

# Deploy the operator into mlflow-operator-system
make deploy IMG=<registry>/mlflow-operator:<tag>
```

### Namespace-Scoped Deployment

To restrict the operator to one or more namespaces without cluster-wide RBAC:

1. Apply [config/rbac/namespace_role.yaml](config/rbac/namespace_role.yaml) (updating `metadata.namespace` to your target namespace).
2. Pass `--watch-namespace=<ns1,ns2>` (or set `WATCH_NAMESPACE=<ns1,ns2>`) on the manager Deployment.

### Deploy an `MLflowServer`

Minimal quickstart (SQLite + local artifact store):

```sh
kubectl apply -f config/samples/mlflow_v1alpha1_mlflowserver_minimal.yaml
kubectl get mlflowservers
```

Production setup (PostgreSQL + S3 using Kubernetes Secret refs):

```sh
kubectl create secret generic mlflow-db-credentials \
  --from-literal=username=mlflow \
  --from-literal=password='<strong-password>'

kubectl create secret generic mlflow-s3-credentials \
  --from-literal=accessKeyId='<access-key>' \
  --from-literal=secretAccessKey='<secret-key>'

kubectl apply -f config/samples/mlflow_v1alpha1_mlflowserver.yaml
kubectl scale mlf/mlflow-production --replicas=3
```

## `MLflowServer` CRD Reference

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `spec.replicas` | `int32` (`0..100`) | `1` | Desired tracking server Pods (supports `/scale` subresource). |
| `spec.image` | `string` | `ghcr.io/mlflow/mlflow:v3.18.2` | MLflow tracking server container image. |
| `spec.imagePullPolicy` | `PullPolicy` | `IfNotPresent` | Container image pull policy (`Always`, `IfNotPresent`, `Never`). |
| `spec.port` | `int32` | `5000` | Tracking server HTTP port. |
| `spec.workers` | `int32` (`1..64`) | `4` | Gunicorn worker processes (`--workers`). |
| `spec.gunicornOpts` | `string` | `""` | Extra `--gunicorn-opts` (rejects newlines and embedded credentials). |
| `spec.extraArgs` | `[]string` | `[]` | Extra CLI flags (cannot override operator-managed flags or embed credentials). |
| `spec.backendStore` | `BackendStoreSpec` | `type: sqlite` | Typed backend store (`sqlite`, `postgresql`, `mysql`, `mssql`, `custom`) using `credentialsSecretRef` or `uriSecretRef`. |
| `spec.artifactStore` | `ArtifactStoreSpec` | `type: local` | Typed artifact backend (`local`, `s3`, `gcs`, `azure`, `none`) with `serveArtifacts`, `artifactsOnly`, and Secret refs. |
| `spec.auth` | `ServerAuthSpec` | `nil` | Optional `trackingAuthSecretRef` (Basic/Bearer) and `tls.caSecretRef` for MLflow REST API calls. |
| `spec.config` | `JSON` | `nil` | Schemaless JSON object rendered to `/etc/mlflow/config/mlflow-config.json` (plaintext secret keys rejected). |
| `spec.secretEnv` | `[]SecretEnvVar` | `[]` | Typed Secret keys injected into environment variables. |
| `spec.secretMounts` | `[]SecretMount` | `[]` | Typed Secrets mounted read-only outside `/etc/mlflow/config`. |
| `spec.extraEnv` | `[]EnvVar` | `[]` | Non-secret env vars or `valueFrom.{secretKeyRef,configMapKeyRef,fieldRef}`. |
| `spec.rolloutStrategy` | `RolloutStrategySpec` | `RollingUpdate`, `maxUnavailable: 1`, `minReadySeconds: 0` | `RollingUpdate` or `Recreate` rollout controls and soak window. |
| `spec.paused` | `bool` | `false` | Pause Pod template rollouts. |
| `spec.probes` | `ProbesSpec` | HTTP `/health` | Startup, readiness, and liveness probe overrides. |
| `spec.initContainers` / `spec.extraContainers` | `[]SidecarContainerSpec` | `[]` | Init and sidecar containers (reserved name `mlflow` and duplicates rejected). |
| `spec.extraVolumes` / `spec.extraVolumeMounts` | `[]ExtraVolume` / `[]VolumeMount` | `[]` | Additional modern volumes (`emptyDir`, `configMap`, `secret`, `persistentVolumeClaim`, `projected`). |
| `spec.service` | `ServiceSpec` | `enabled: true, type: ClusterIP` | Optional managed Kubernetes `Service`. |
| `spec.podDisruptionBudget` | `PodDisruptionBudgetSpec` | `enabled: false` | Optional managed `PodDisruptionBudget` (`minAvailable` or `maxUnavailable`). |
| `spec.metrics` | `MetricsSpec` | `enabled: false` | Toggle `prometheus.io/{scrape,port,path}` Pod annotations cleanly. |
| `spec.modelServing` | `ModelServingSpec` | `enabled: false` | Opt-in leader-elected model registry auto-sync and Kubernetes serving. |

### Model Serving Tags

When `spec.modelServing.enabled: true`, the operator reads optional tags on each MLflow model version (falling back to `spec.modelServing.defaultResources` and emitting Kubernetes Warning Events for invalid values):

- `mlflowOperator-cpuRequest` (e.g., `100m`)
- `mlflowOperator-cpuLimit` (e.g., `500m`)
- `mlflowOperator-memoryRequest` (e.g., `256Mi`)
- `mlflowOperator-memoryLimit` (e.g., `1Gi`)
- `mlflowOperator-replicas` (integer `0..100`)

## Operator Flags

| Flag | Default | Description |
| --- | --- | --- |
| `--metrics-bind-address` | `:8443` | Metrics bind address (`"0"` disables the metrics endpoint). |
| `--metrics-secure` | `true` | Serve metrics over HTTPS with Kubernetes TokenReview/SubjectAccessReview authn/authz. |
| `--enable-http2` | `false` | Enable HTTP/2 on the metrics server. |
| `--health-probe-bind-address` | `:8081` | Health probe bind address (`/healthz`, `/readyz`). |
| `--leader-elect` | `false` | Enable leader election (`c8d93b2c.trendyol.com`). |
| `--watch-namespace` | `$WATCH_NAMESPACE` | Comma-separated namespace(s) to watch (empty watches all namespaces). |
| `--max-concurrent-reconciles` | `4` | Maximum concurrent reconciliations per controller. |

## Prometheus Metrics

| Metric | Type | Labels | Description |
| --- | --- | --- | --- |
| `mlflow_operator_server_replicas_desired` | Gauge | `namespace`, `name` | Desired tracking server Pods. |
| `mlflow_operator_server_replicas_ready` | Gauge | `namespace`, `name` | Ready tracking server Pods. |
| `mlflow_operator_server_replicas_available` | Gauge | `namespace`, `name` | Available (soak-verified) tracking server Pods. |
| `mlflow_operator_server_replicas_updated` | Gauge | `namespace`, `name` | Pods matching current `PodTemplateHash`. |
| `mlflow_operator_server_phase` | Gauge | `namespace`, `name`, `phase` | Active lifecycle phase indicator (`1` active, `0` inactive). |
| `mlflow_operator_reconcile_errors_total` | Counter | `namespace`, `name`, `reason` | Reconciliation errors by reason. |
| `mlflow_operator_model_sync_models_active` | Gauge | `namespace`, `name` | Active synchronized model serving Deployments. |
| `mlflow_operator_model_sync_models_ready` | Gauge | `namespace`, `name` | Ready synchronized model serving Deployments. |
| `mlflow_operator_model_sync_duration_seconds` | Histogram | `namespace`, `name` | Model sync loop duration. |
| `mlflow_operator_model_sync_errors_total` | Counter | `namespace`, `name`, `reason` | Model sync errors by reason. |
| `mlflow_operator_model_sync_last_success_timestamp_seconds` | Gauge | `namespace`, `name` | Unix timestamp of the last successful model sync. |

All per-CR series are pruned on CR deletion, and model-sync series are pruned whenever `modelServing` is disabled or `readyReplicas == 0`.

## Development & Testing

```sh
# Regenerate CRDs, RBAC, and DeepCopy
make manifests generate

# Format and lint (main module, e2e tagged tests, and E2E workload app)
make fmt
make lint

# Run unit tests with -race
make test

# Run full unit + real Kubernetes API server envtest suite
make test-envtest

# Run live KinD Kubernetes E2E integration suite (creates and tears down an ephemeral KinD cluster)
make test-e2e

# Generate consolidated dist/install.yaml
make build-installer IMG=<registry>/mlflow-operator:<tag>
```

## CI/CD Workflows

- **Build** (`.github/workflows/build.yml`): `golangci-lint` v2 (including `-tags=e2e` and `test/e2e/mlflow-app`), formatting diff check, `make manifests generate` drift verification, GoReleaser v2 config check, Docker build verification, `make test-envtest` with coverage report & badge.
- **Integration** (`.github/workflows/integration.yml`): Ephemeral KinD E2E matrix across PostgreSQL `18-alpine` and `19-alpine` verifying CEL guardrails, deployment, `/scale`, rolling updates with `minReadySeconds`, live PostgreSQL Secret rotation, crash recovery, `Recreate`, Pod extensibility, Prometheus toggle-off, and Model Auto-Sync & Serving.
- **Scorecard** (`.github/workflows/scorecard.yml`): OpenSSF Scorecard supply-chain security analysis.
- **Release** (`.github/workflows/release.yml`): GoReleaser v2 releases triggered on `v*` tags.

## License

MIT License — see [LICENSE](LICENSE).
