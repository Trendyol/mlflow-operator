# Image URL to use for all building/pushing image targets
IMG ?= controller:latest
# ENVTEST_K8S_VERSION refers to the version of kubebuilder assets downloaded by setup-envtest.
ENVTEST_K8S_VERSION ?= 1.37.0

CONTAINER_TOOL ?= docker
PLATFORMS ?= linux/arm64,linux/amd64
BUILDER ?= mlflow-operator-builder

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: manifests
manifests: controller-gen ## Generate ClusterRole and CustomResourceDefinition manifests.
	$(CONTROLLER_GEN) rbac:roleName=manager-role crd:maxDescLen=128 paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen ## Generate DeepCopy implementations.
	$(CONTROLLER_GEN) object paths="./..."

.PHONY: fmt
fmt: golangci-lint ## Format Go source files using golangci-lint fmt.
	$(GOLANGCI_LINT) fmt -c .golangci.yml
	(cd test/e2e/mlflow-app && $(GOLANGCI_LINT) fmt -c ../../../.golangci.yml)

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...
	go vet -tags=e2e ./test/...
	(cd test/e2e/mlflow-app && go vet ./...)

.PHONY: lint
lint: golangci-lint ## Run golangci-lint linter (including e2e build-tagged sources).
	$(GOLANGCI_LINT) run -c .golangci.yml --timeout=5m
	$(GOLANGCI_LINT) run -c .golangci.yml --build-tags=e2e --timeout=5m ./test/...
	(cd test/e2e/mlflow-app && $(GOLANGCI_LINT) run -c ../../../.golangci.yml --timeout=5m ./...)

.PHONY: lint-changed
lint-changed: golangci-lint ## Run golangci-lint on changed code only.
	$(GOLANGCI_LINT) run -c .golangci.yml --new-from-rev=HEAD --timeout=5m

.PHONY: lint-fix
lint-fix: golangci-lint ## Run golangci-lint linter and perform fixes.
	$(GOLANGCI_LINT) run -c .golangci.yml --timeout=5m --fix

.PHONY: test
test: ## Run unit and controller tests with race detector.
	go test -race -count=1 ./...

.PHONY: test-envtest
test-envtest: envtest ## Run full tests including real Kubernetes API server envtest suite.
	assets="$$($(ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(LOCALBIN) -p path)"; \
	test -n "$$assets"; \
	KUBEBUILDER_ASSETS="$$assets" go test -race -count=1 -covermode=atomic -coverprofile=coverage.out ./...
	grep -v 'zz_generated\.deepcopy\.go:' coverage.out > coverage.out.tmp && mv coverage.out.tmp coverage.out

.PHONY: coverage
coverage: test-envtest ## Generate full test coverage report (including envtest).
	go tool cover -func=coverage.out

.PHONY: docker-build-e2e-app
docker-build-e2e-app: ## Build the real E2E MLflow workload container image.
	$(CONTAINER_TOOL) build -t "$(or $(MLFLOW_TEST_APP_IMAGE),mlflow-e2e-app:e2e)" test/e2e/mlflow-app

.PHONY: test-e2e
test-e2e: ## Run Kubernetes E2E tests against a KinD cluster.
	go test -v -race -tags=e2e -count=1 -timeout=15m ./test/e2e/...

.PHONY: tidy
tidy: ## Tidy go.mod and go.sum.
	go mod tidy

.PHONY: clean
clean: ## Clean build and coverage artifacts.
	rm -rf ./bin/manager ./dist coverage.out coverage.out.tmp coverage.txt coverage.html

##@ Build

.PHONY: build
build: manifests generate vet ## Build manager binary.
	go build -o bin/manager ./cmd/main.go

.PHONY: run
run: manifests generate vet ## Run controller locally against configured kubeconfig.
	go run ./cmd/main.go

.PHONY: docker-build
docker-build: ## Build container image with the manager.
	$(CONTAINER_TOOL) build -t ${IMG} .

.PHONY: docker-push
docker-push: ## Push container image with the manager.
	$(CONTAINER_TOOL) push ${IMG}

.PHONY: docker-buildx
docker-buildx: ## Build and push multi-arch container image.
	$(CONTAINER_TOOL) buildx inspect $(BUILDER) >/dev/null 2>&1 || $(CONTAINER_TOOL) buildx create --name $(BUILDER) --driver docker-container
	$(CONTAINER_TOOL) buildx build --builder $(BUILDER) --push --platform=$(PLATFORMS) --tag ${IMG} .

.PHONY: build-installer
build-installer: manifests generate kustomize ## Generate consolidated dist/install.yaml.
	mkdir -p dist
	tmpdir="$$(mktemp -d)"; trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R config "$$tmpdir/config"; \
	(cd "$$tmpdir/config/manager" && $(KUSTOMIZE) edit set image controller=${IMG}); \
	$(KUSTOMIZE) build "$$tmpdir/config/default" > dist/install.yaml

##@ Deployment

ifndef ignore-not-found
  ignore-not-found = false
endif

.PHONY: install
install: manifests kustomize ## Install CRDs into the cluster.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) apply --server-side -f -

.PHONY: uninstall
uninstall: manifests kustomize ## Uninstall CRDs from the cluster.
	$(KUSTOMIZE) build config/crd | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

.PHONY: deploy
deploy: manifests kustomize ## Deploy controller into the cluster.
	tmpdir="$$(mktemp -d)"; trap 'rm -rf "$$tmpdir"' EXIT; \
	cp -R config "$$tmpdir/config"; \
	(cd "$$tmpdir/config/manager" && $(KUSTOMIZE) edit set image controller=${IMG}); \
	$(KUSTOMIZE) build "$$tmpdir/config/default" | $(KUBECTL) apply --server-side -f -

.PHONY: undeploy
undeploy: kustomize ## Undeploy controller from the cluster.
	$(KUSTOMIZE) build config/default | $(KUBECTL) delete --ignore-not-found=$(ignore-not-found) -f -

##@ Dependencies

LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

KUBECTL ?= kubectl
KUSTOMIZE ?= $(LOCALBIN)/kustomize
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
ENVTEST ?= $(LOCALBIN)/setup-envtest
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint

KUSTOMIZE_VERSION ?= v5.8.3
CONTROLLER_TOOLS_VERSION ?= v0.23.0
ENVTEST_VERSION ?= v0.25.3
GOLANGCI_LINT_VERSION ?= v2.16.0

KUSTOMIZE_BIN := $(KUSTOMIZE)-$(KUSTOMIZE_VERSION)
CONTROLLER_GEN_BIN := $(CONTROLLER_GEN)-$(CONTROLLER_TOOLS_VERSION)
ENVTEST_BIN := $(ENVTEST)-$(ENVTEST_VERSION)
GOLANGCI_LINT_BIN := $(GOLANGCI_LINT)-$(GOLANGCI_LINT_VERSION)

.PHONY: kustomize
kustomize: $(KUSTOMIZE_BIN) ## Download kustomize locally if necessary.
$(KUSTOMIZE_BIN): | $(LOCALBIN)
	$(call go-install-tool,$(KUSTOMIZE),sigs.k8s.io/kustomize/kustomize/v5,$(KUSTOMIZE_VERSION))

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN_BIN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN_BIN): | $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: envtest
envtest: $(ENVTEST_BIN) ## Download setup-envtest locally if necessary.
$(ENVTEST_BIN): | $(LOCALBIN)
	$(call go-install-tool,$(ENVTEST),sigs.k8s.io/controller-runtime/tools/setup-envtest,$(ENVTEST_VERSION))

.PHONY: golangci-lint
golangci-lint: $(GOLANGCI_LINT_BIN) ## Download golangci-lint locally if necessary.
$(GOLANGCI_LINT_BIN): | $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOTOOLCHAIN=$$(go env GOVERSION) GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef
