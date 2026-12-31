.DEFAULT_GOAL := help
# ------------------------------------------------------------------------------
# Vars
# ------------------------------------------------------------------------------

SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# Resolve the Go binary directory only for targets that actually need it. This
# keeps shell-only targets usable without eagerly requiring a Go toolchain.
GOBIN = $(or $(shell go env GOBIN),$(shell go env GOPATH)/bin)

# Auto-detect the container runtime (docker or podman) unless explicitly set.
# Deliberately lazy: the detection only runs the first time CONTAINER_TOOL is
# expanded (i.e. by a recipe that actually needs a runtime), and the result is
# memoized so later expansions are free. An explicit value from the environment
# or command line wins and skips detection entirely.
CONTAINER_TOOL ?= $(eval CONTAINER_TOOL := $(shell python3 -c 'import sys; sys.path.insert(0, "hack"); from lib.container_runtime import detect_container_runtime; print(detect_container_runtime())'))$(CONTAINER_TOOL)

# Validate the runtime. Targets needing a container runtime depend on this.
.PHONY: container-engine-detect
container-engine-detect:
	@case "$(strip $(CONTAINER_TOOL))" in \
		docker|podman) ;; \
		*) echo "CONTAINER_TOOL must be 'docker' or 'podman', got '$(CONTAINER_TOOL)'" >&2; exit 1 ;; \
	esac

# Derive the kind provider from the container runtime so callers only need to
# set CONTAINER_TOOL. The kind binary (used directly by the Go test targets via
# `kind get kubeconfig`, and by cluster.load-images) reads this from the
# environment. An explicit value wins. Prefixed on the recipes that run kind:
# a make-level export would run the runtime detection for every target. Empty
# without KIND_CLUSTER_NAME (an external cluster), so the prefix looks for no
# runtime there.
KIND_ENV = $(if $(KIND_CLUSTER_NAME),$(if $(filter podman,$(CONTAINER_TOOL)),KIND_EXPERIMENTAL_PROVIDER=$${KIND_EXPERIMENTAL_PROVIDER:-podman}))

# KIND_CLUSTER_NAME is used to detect if tests are running locally via kind.
# Use a non-empty default for kind-based integration tests; override or clear
# it when running against an external cluster like OCP.
KIND_CLUSTER_NAME ?= coraza-kubernetes-operator-integration
# Test Gateways get metadata.labels["istio.io/rev"] when non-empty (see test/framework).
# Default coraza matches kind + operator Helm in hack/kind_cluster.py. For OpenShift,
# use openshift-gateway (match operator istio.revision) or empty for default-revision Istio.
ISTIO_GATEWAY_REVISION ?= coraza
ISTIO_VERSION ?= 1.31.1
# Operator namespace (coraza-system on kind/Helm; openshift-waf on OpenShift OLM).
OPERATOR_NAMESPACE ?= coraza-system
# Override Istio's config root namespace when auto-detection does not apply.
ISTIO_ROOT_NAMESPACE ?=
# Override GatewayClass (empty uses framework default istio; OpenShift uses openshift-default).
GATEWAY_CLASS ?=
# Pin kube-prometheus-stack chart version (https://artifacthub.io/packages/helm/prometheus-community/kube-prometheus-stack).
# Override at install time: make observability.prometheus.deploy KUBE_PROM_STACK_VERSION=x.y.z
KUBE_PROM_STACK_VERSION ?= 86.2.3
KUBE_PROM_STACK_RELEASE ?= kube-prometheus-stack
MONITORING_NAMESPACE ?= monitoring
DEMO_NAMESPACE ?= integration-tests
GRAFANA_ADMIN_PASSWORD ?= coraza-demo
# Matches Prometheus bundled in kube-prometheus-stack $(KUBE_PROM_STACK_VERSION).
# Used by promtool in CI and: make observability.promtool.install
PROM_VERSION ?= 3.12.0
PROM_SHA256_LINUX_AMD64 ?= 20da47f8e5303f74aecb78edd7f7e39041dac08ac4939dba75efd7a900ae8867
METALLB_VERSION ?= 0.16.1
METALLB_POOL_SIZE ?= 128 # Defines the size of MetalLB pool, when being used
# OpenTelemetry Operator chart used by make cluster.kind.otel.
OTEL_OPERATOR_VERSION ?= 0.114.0

VERSION ?= v0.0.0-dev
IMAGE_REGISTRY ?= ghcr.io/networking-incubator

HELM_RELEASE_NAME ?= coraza-kubernetes-operator
HELM_RELEASE_NAMESPACE ?= coraza-system
HELM_CHART_DIR ?= charts/coraza-kubernetes-operator
CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE ?= $(IMAGE_REGISTRY)/coraza-kubernetes-operator
CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG ?= $(VERSION)
CONTROLLER_MANAGER_CONTAINER_IMAGE ?= ${CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE}:${CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG}

# OCI image annotations (https://github.com/opencontainers/image-spec/blob/main/annotations.md)
GIT_REVISION = $(shell git rev-parse HEAD 2>/dev/null || echo unknown)
OCI_IMAGE_CREATED = $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
OCI_IMAGE_SOURCE ?= https://github.com/networking-incubator/coraza-kubernetes-operator
OCI_IMAGE_DOCUMENTATION ?= $(OCI_IMAGE_SOURCE)
OCI_IMAGE_VENDOR ?= networking-incubator
OCI_IMAGE_LICENSES ?= Apache-2.0

# Must match the final stage in the root Dockerfile (distroless).
OCI_OPERATOR_BASE_NAME ?= gcr.io/distroless/static:nonroot
OCI_OPERATOR_BASE_DIGEST ?= sha256:25ac8f0c3b2334a9eb05452266bd4697864a8c8ef0ef71e5e6480d7f92868329

OCI_IMAGE_TITLE_OPERATOR ?= Coraza Kubernetes Operator
OCI_IMAGE_DESC_OPERATOR ?= Kubernetes operator for Coraza Web Application Firewall on Gateway API.

OCI_IMAGE_TITLE_BUNDLE ?= Coraza Kubernetes Operator (OLM bundle)
OCI_IMAGE_DESC_BUNDLE ?= OLM bundle for the Coraza Kubernetes Operator.

OCI_IMAGE_TITLE_CATALOG ?= Coraza Kubernetes Operator (OLM catalog)
OCI_IMAGE_DESC_CATALOG ?= OLM index/catalog image for the Coraza Kubernetes Operator.

OPM_VERSION ?= v1.64.0
# Base image for the catalog final stage (see catalog/Dockerfile). When bumping OPM_VERSION, refresh
# OPM_BASE_DIGEST to the manifest list digest for that tag (e.g. quay.io API or skopeo inspect).
OPM_BASE_NAME ?= quay.io/operator-framework/opm:$(OPM_VERSION)
OPM_BASE_DIGEST ?= sha256:a070b901663d00312ccabe06a3c04b961d7326868499fe6c4c6b97025c79f014

OCI_LABELS_COMMON = \
	--label org.opencontainers.image.version="$(VERSION)" \
	--label org.opencontainers.image.revision="$(GIT_REVISION)" \
	--label org.opencontainers.image.created="$(OCI_IMAGE_CREATED)" \
	--label org.opencontainers.image.source="$(OCI_IMAGE_SOURCE)" \
	--label org.opencontainers.image.documentation="$(OCI_IMAGE_DOCUMENTATION)" \
	--label org.opencontainers.image.licenses="$(OCI_IMAGE_LICENSES)" \
	--label org.opencontainers.image.vendor="$(OCI_IMAGE_VENDOR)"

OCI_LABELS_OPERATOR = $(OCI_LABELS_COMMON) \
	--label org.opencontainers.image.title="$(OCI_IMAGE_TITLE_OPERATOR)" \
	--label org.opencontainers.image.description="$(OCI_IMAGE_DESC_OPERATOR)" \
	--label org.opencontainers.image.base.name="$(OCI_OPERATOR_BASE_NAME)" \
	--label org.opencontainers.image.base.digest="$(OCI_OPERATOR_BASE_DIGEST)"

OCI_LABELS_BUNDLE = $(OCI_LABELS_COMMON) \
	--label org.opencontainers.image.title="$(OCI_IMAGE_TITLE_BUNDLE)" \
	--label org.opencontainers.image.description="$(OCI_IMAGE_DESC_BUNDLE)"

OCI_LABELS_CATALOG = $(OCI_LABELS_COMMON) \
	--label org.opencontainers.image.title="$(OCI_IMAGE_TITLE_CATALOG)" \
	--label org.opencontainers.image.description="$(OCI_IMAGE_DESC_CATALOG)" \
	--label org.opencontainers.image.base.name="$(OPM_BASE_NAME)" \
	--label org.opencontainers.image.base.digest="$(OPM_BASE_DIGEST)"

# ------------------------------------------------------------------------------
# General
# ------------------------------------------------------------------------------

.PHONY: help
help: ## Show this help message
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9.-]+:.*?##/ { printf "  \033[36m%-40s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

.PHONY: print-%
print-%:
	@echo $($*)

.PHONY: all
all: build

# ------------------------------------------------------------------------------
# Build
# ------------------------------------------------------------------------------

# coraza.no_memoize: validation compiles untrusted rule text, and a failed parse
# returns a nil WAF that cannot release the memoizer it registered, so it leaks.
# The operator runs no WAF transactions, so nothing benefits from the cache.
# coraza.disabled_operators.validateSchema: envoy-coraza is built without this
# operator, so the operator does not compile it either.
.PHONY: build.binaries
build.binaries:
	go build -o bin/manager -tags 'no_fs_access coraza.no_memoize coraza.disabled_operators.validateSchema' ./cmd/manager
	go build -o bin/kubectl-coraza ./cmd/kubectl-coraza

.PHONY: build
build: manifests generate fmt vet lint build.binaries

.PHONY: build.image
build.image: container-engine-detect ## Build the operator image for the host platform
	CONTAINER_TOOL=$(CONTAINER_TOOL) python3 hack/build_image.py ${CONTROLLER_MANAGER_CONTAINER_IMAGE} $(OCI_LABELS_OPERATOR) .

.PHONY: build.installer
build.installer: manifests generate helm.sync ## Build a single install manifest (CRDs + operator)
	mkdir -p dist
	helm template $(HELM_RELEASE_NAME) $(HELM_CHART_DIR) \
		--namespace $(HELM_RELEASE_NAMESPACE) \
		--include-crds \
		--set tls.generate=false \
		--set image.repository=$(CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE) \
		--set image.tag=$(CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG) \
		> dist/install.yaml
	@if grep -q '^  tls.key:' dist/install.yaml; then \
		echo "ERROR: dist/install.yaml contains a generated serving private key; create the serving Secret separately" >&2; \
		rm -f dist/install.yaml; \
		exit 1; \
	fi

.PHONY: release.manifests
release.manifests: manifests generate helm.sync ## Build release manifest bundles (crds, operator, samples)
	@echo "Building release manifest bundles..."
	@mkdir -p dist
	@echo "Building CRDs bundle..."
	cat $(HELM_CHART_DIR)/crds/*.yaml > dist/crds.yaml
	@echo "Building operator bundle..."
	helm template $(HELM_RELEASE_NAME) $(HELM_CHART_DIR) \
		--namespace $(HELM_RELEASE_NAMESPACE) \
		--set tls.generate=false \
		--set image.repository=$(CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE) \
		--set image.tag=$(VERSION) \
		> dist/operator.yaml
	@if grep -q '^  tls.key:' dist/operator.yaml; then \
		echo "ERROR: dist/operator.yaml contains a generated serving private key; create the serving Secret separately" >&2; \
		rm -f dist/operator.yaml; \
		exit 1; \
	fi
	@echo "Building samples bundle..."
	cat config/samples/gateway.yaml > dist/samples.yaml
	echo "---" >> dist/samples.yaml
	cat config/samples/ruleset.yaml >> dist/samples.yaml
	echo "---" >> dist/samples.yaml
	cat config/samples/engine.yaml >> dist/samples.yaml
	@echo "Packaging Helm chart..."
	helm package $(HELM_CHART_DIR) --version $(VERSION:v%=%) --app-version $(VERSION) --destination dist/
	@echo "Manifest bundles built successfully in dist/"
	@ls -lh dist/

.PHONY: release.kubectl-plugin
release.kubectl-plugin: ## Cross-build kubectl-coraza binaries into dist/ (linux/darwin, amd64/arm64)
	@mkdir -p dist
	GOOS=linux GOARCH=amd64 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o dist/kubectl-coraza-linux-amd64 ./cmd/kubectl-coraza
	GOOS=linux GOARCH=arm64 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o dist/kubectl-coraza-linux-arm64 ./cmd/kubectl-coraza
	GOOS=darwin GOARCH=amd64 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o dist/kubectl-coraza-darwin-amd64 ./cmd/kubectl-coraza
	GOOS=darwin GOARCH=arm64 go build -trimpath -ldflags "-X main.version=$(VERSION)" -o dist/kubectl-coraza-darwin-arm64 ./cmd/kubectl-coraza

.PHONY: release.operatorhub
release.operatorhub: ## Submit OLM bundle to OperatorHub community-operators
	hack/publish_operatorhub.sh --version $(VERSION:v%=%)

# ------------------------------------------------------------------------------
# Bundled WASM assets
# ------------------------------------------------------------------------------

ASSETS_DIR ?= internal/assets
# Raw plugin.wasm to bundle; required by wasm.bundle.
WASM_MODULE ?=
WASM_MODULE_NAME ?= envoy-coraza
# Optional manifest metadata (git SHA and linked versions of the real module).
WASM_GIT_SHA ?= $(CORAZA_RS_VERSION)
WASM_CORAZA_VERSION ?= 0.1.0
WASM_PROXY_WASM_SDK_VERSION ?= 6ceedbbdd07a048a65d197c9bbb1f950884561fb
# Where `make demo` gets the module: the published coraza-rs artifact
# (default) or a local build. WASM_SOURCE=build needs the Rust toolchain.
WASM_SOURCE ?= release
# Embed the pinned OWASP CRS tree in the module (coraza-rs embed-crs feature).
# The release bundle does not embed CRS; the demo and wasm.crs do.
WASM_CRS ?= 0
# WASM_CRS_VERSION is resolved by hack/wasm.sh bundle from the commit being
# bundled, so a checkout on another branch cannot record the wrong release.
WASM_CRS_VERSION ?=

.PHONY: wasm.bundle
wasm.bundle: ## Bundle WASM_MODULE=<path> (raw plugin.wasm) and rewrite its manifest
	@ASSETS_DIR='$(ASSETS_DIR)' \
	 WASM_MODULE='$(WASM_MODULE)' \
	 WASM_CRS='$(WASM_CRS)' \
	 CORAZA_RS_DIR='$(CORAZA_RS_DIR)' \
	 CORAZA_RS_VERSION='$(CORAZA_RS_VERSION)' \
	 WASM_MODULE_NAME='$(WASM_MODULE_NAME)' \
	 WASM_GIT_SHA='$(WASM_GIT_SHA)' \
	 WASM_CORAZA_VERSION='$(WASM_CORAZA_VERSION)' \
	 WASM_PROXY_WASM_SDK_VERSION='$(WASM_PROXY_WASM_SDK_VERSION)' \
	 WASM_CRS_VERSION='$(WASM_CRS_VERSION)' \
	 hack/wasm.sh bundle

.PHONY: wasm.verify
wasm.verify: ## Verify the bundle digest; use WASM_VERIFY_RELEASE=1 for release pins
	@ASSETS_DIR='$(ASSETS_DIR)' \
	 WASM_VERIFY_RELEASE='$(WASM_VERIFY_RELEASE)' \
	 WASM_CRS='$(WASM_CRS)' \
	 WASM_RELEASE_SHA256='$(WASM_RELEASE_SHA256)' \
	 CORAZA_RS_REPO='$(CORAZA_RS_REPO)' \
	 CORAZA_RS_VERSION='$(CORAZA_RS_VERSION)' \
	 WASM_RELEASE_VERSION='$(WASM_RELEASE_VERSION)' \
	 hack/wasm.sh verify

# envoy-coraza built from coraza-rs. The default build has no embedded CRS;
# wasm.crs adds the pinned CRS tree. `make demo` downloads the published
# artifact instead (wasm.release); to build the demo module from source, point
# CORAZA_RS_DIR at a local checkout:
#   make demo WASM_SOURCE=build CORAZA_RS_DIR=/path/to/coraza-rs
# The build runs from an archive of CORAZA_RS_VERSION inside a temporary
# directory, so a user-provided checkout is read-only for this target (no clone,
# fetch, checkout, or new files).
#
# Istio 1.31 ships Envoy 1.39, which does not provide the WASI functions Rust
# std imports. The artifact is therefore linked with hack/wasi-stub.wat using
# the pinned Binaryen release; Envoy 1.40+ ignores the stubs.
CORAZA_RS_REPO ?= https://github.com/networking-incubator/coraza-rs
# Coraza-rs commit used by source builds and the release tag parity check.
CORAZA_RS_VERSION ?= 37b18f18d2779d8ccd01848114b324498a88529c
CORAZA_RS_DIR ?= $(CURDIR)/.cache/coraza-rs
# Raw module produced by wasm.plugin (ignored by git, outside the source repo).
WASM_MODULE_OUT ?= $(CURDIR)/.cache/wasm/envoy_coraza.wasm
WASI_STUB ?= $(CURDIR)/hack/wasi-stub.wat
BINARYEN_VERSION ?= 123
BINARYEN_DIR ?= $(CURDIR)/.cache/binaryen

.PHONY: wasm.plugin
wasm.plugin: ## Build envoy-coraza from the pinned coraza-rs commit (skipped when WASM_MODULE is set)
	@REPO_ROOT='$(CURDIR)' \
	 CORAZA_RS_REPO='$(CORAZA_RS_REPO)' \
	 CORAZA_RS_VERSION='$(CORAZA_RS_VERSION)' \
	 CORAZA_RS_DIR='$(CORAZA_RS_DIR)' \
	 WASM_MODULE='$(WASM_MODULE)' \
	 WASM_MODULE_OUT='$(WASM_MODULE_OUT)' \
	 WASM_CRS='$(WASM_CRS)' \
	 WASI_STUB='$(WASI_STUB)' \
	 BINARYEN_VERSION='$(BINARYEN_VERSION)' \
	 BINARYEN_DIR='$(BINARYEN_DIR)' \
	 hack/wasm.sh plugin

.PHONY: generate-recommended-conf verify-recommended-conf
generate-recommended-conf: ## Regenerate the docs sample from pinned coraza-rs
verify-recommended-conf: ## Check that the docs sample matches pinned coraza-rs
generate-recommended-conf verify-recommended-conf: %-recommended-conf:
	@CORAZA_RS_VERSION='$(CORAZA_RS_VERSION)' \
	 hack/wasm.sh recommended-conf $*

.PHONY: verify-filter-state-paths
verify-filter-state-paths: ## Check the WAF access-log filter-state paths against pinned coraza-rs (after wasm.plugin)
	@CORAZA_RS_VERSION='$(CORAZA_RS_VERSION)' \
	 CORAZA_RS_DIR='$(CORAZA_RS_DIR)' \
	 hack/wasm.sh filter-state-paths

.PHONY: wasm.crs
wasm.crs: ## Build and bundle a CRS-enabled module from source (demo only; the release bundle omits CRS)
	$(MAKE) wasm.plugin WASM_CRS=1
	$(MAKE) wasm.bundle WASM_CRS=1 \
		CORAZA_RS_DIR=$(CORAZA_RS_DIR) CORAZA_RS_VERSION=$(CORAZA_RS_VERSION) \
		WASM_MODULE=$(if $(WASM_MODULE),$(WASM_MODULE),$(WASM_MODULE_OUT))

# Prebuilt envoy-coraza artifacts published by coraza-rs. The release workflow
# and demo download these instead of compiling Rust; source-build targets remain
# available for CI and development. Digests are pinned so a re-uploaded asset
# fails instead of shipping bytes the release did not publish.
WASM_RELEASE_VERSION ?= v0.0.4-rc.2
# Developer override for testing an artifact built from another commit;
# release verification still requires CORAZA_RS_VERSION.
WASM_RELEASE_GIT_SHA ?= $(CORAZA_RS_VERSION)
WASM_RELEASE_BASE ?= https://github.com/networking-incubator/coraza-rs/releases/download/$(WASM_RELEASE_VERSION)
WASM_RELEASE_DIR ?= $(CURDIR)/.cache/coraza-rs-release/$(WASM_RELEASE_VERSION)
WASM_RELEASE_ASSET ?= $(if $(filter 1,$(WASM_CRS)),coraza-rs-crs.wasm,coraza-rs.wasm)
WASM_RELEASE_SHA256 ?= $(if $(filter 1,$(WASM_CRS)),47eacea4bffb08629aab99e75c04d2fdde7bd8056a2e11524f4d3f96d73b840e,74feb0ba060f5419aa63d8cbbd63d2a1d23f908a9a62e0e611246cf12a4168a2)
WASM_RELEASE_CRS_VERSION ?= v4.31.0

.PHONY: wasm.release
wasm.release: ## Download and bundle the published envoy-coraza artifact (no Rust toolchain)
	@ASSETS_DIR='$(ASSETS_DIR)' \
	 WASM_MODULE_NAME='$(WASM_MODULE_NAME)' \
	 WASM_GIT_SHA='$(WASM_RELEASE_GIT_SHA)' \
	 WASM_CORAZA_VERSION='$(WASM_CORAZA_VERSION)' \
	 WASM_PROXY_WASM_SDK_VERSION='$(WASM_PROXY_WASM_SDK_VERSION)' \
	 WASM_CRS_VERSION='$(if $(filter 1,$(WASM_CRS)),$(WASM_RELEASE_CRS_VERSION),none)' \
	 WASM_RELEASE_VERSION='$(WASM_RELEASE_VERSION)' \
	 WASM_RELEASE_BASE='$(WASM_RELEASE_BASE)' \
	 WASM_RELEASE_DIR='$(WASM_RELEASE_DIR)' \
	 WASM_RELEASE_ASSET='$(WASM_RELEASE_ASSET)' \
	 WASM_RELEASE_SHA256='$(WASM_RELEASE_SHA256)' \
	 hack/wasm.sh release

# ------------------------------------------------------------------------------
# Deployment
# ------------------------------------------------------------------------------

HELM_RELEASE_NAME ?= coraza-kubernetes-operator
HELM_RELEASE_NAMESPACE ?= coraza-system
# Extra flags for helm upgrade --install (e.g. HELM_EXTRA_ARGS='--set foo=bar').
HELM_EXTRA_ARGS ?=
# KIND pre-creates coraza-system for Istio; do not let Helm manage that Namespace resource.
HELM_CREATE_NAMESPACE ?= false

.PHONY: install
install: deploy ## Alias for deploy (Helm installs CRDs and operator together)

.PHONY: uninstall
uninstall: undeploy ## Alias for undeploy

.PHONY: deploy
deploy: helm.sync ## Deploy operator into the cluster using Helm (dev logging enabled)
	helm upgrade --install $(HELM_RELEASE_NAME) $(HELM_CHART_DIR) \
		--namespace $(HELM_RELEASE_NAMESPACE) \
		--create-namespace \
		--set createNamespace=$(HELM_CREATE_NAMESPACE) \
		--set image.repository=$(CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE) \
		--set image.tag=$(CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG) \
		--set istio.revision=$(ISTIO_GATEWAY_REVISION) \
		--set logging.development=true \
		$(HELM_EXTRA_ARGS)

.PHONY: undeploy
undeploy: ## Remove operator from the cluster using Helm
	helm uninstall $(HELM_RELEASE_NAME) --namespace $(HELM_RELEASE_NAMESPACE)

.PHONY: run
run: manifests generate fmt vet
	go run ./cmd/manager --operator-name=$(HELM_RELEASE_NAME)

# ------------------------------------------------------------------------------
# Development
# ------------------------------------------------------------------------------

.PHONY: manifests
manifests: controller-gen
	"$(CONTROLLER_GEN)" rbac:roleName=coraza-controller-manager crd paths="./..." output:crd:artifacts:config=config/crd/bases

.PHONY: generate
generate: controller-gen
	"$(CONTROLLER_GEN)" object:headerFile="hack/boilerplate.go.txt" paths="./..."

.PHONY: fmt
fmt:
	go fmt ./...

.PHONY: vet
vet:
	go vet ./...

.PHONY: lint
lint: golangci-lint
	"$(GOLANGCI_LINT)" run --build-tags integration ./...

.PHONY: lint.fix
lint.fix: golangci-lint
	"$(GOLANGCI_LINT)" run --fix --build-tags integration ./...

.PHONY: lint.config
lint.config: golangci-lint
	"$(GOLANGCI_LINT)" config verify

.PHONY: lint.api
lint.api: kube-api-linter
	"$(KUBE_API_LINTER)" run --config .kubeapilinter.yml ./...

# ------------------------------------------------------------------------------
# Test Cluster
# ------------------------------------------------------------------------------

.PHONY: cluster.kind
cluster.kind: container-engine-detect ## Create the KIND test cluster
	ISTIO_VERSION=${ISTIO_VERSION} \
		METALLB_VERSION=${METALLB_VERSION} \
		METALLB_POOL_SIZE=${METALLB_POOL_SIZE} \
		OTEL_OPERATOR_VERSION=${OTEL_OPERATOR_VERSION} \
		CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE=${CONTROLLER_MANAGER_CONTAINER_IMAGE_BASE} \
		CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG=${CONTROLLER_MANAGER_CONTAINER_IMAGE_TAG} \
		python3 hack/kind_cluster.py setup --name ${KIND_CLUSTER_NAME}

# cluster.kind + OpenTelemetry Operator (central collector CRDs). Plain cluster.kind skips OTel.
.PHONY: cluster.kind.otel
cluster.kind.otel: container-engine-detect
	INSTALL_OTEL_OPERATOR=true $(MAKE) cluster.kind

# Separate cluster from cluster.kind, and deliberately without the Helm
# release: the OLMv1 e2e installs the operator from a ClusterExtension, and two
# operators reconciling the same CRDs would fight. Everything else (Gateway API
# and Istio CRDs, which the manager's watches need at startup) is still there.
OLMV1_KIND_CLUSTER_NAME ?= coraza-olmv1
OLMV1_KIND_CONTEXT = kind-$(OLMV1_KIND_CLUSTER_NAME)

.PHONY: cluster.kind.olmv1
cluster.kind.olmv1: container-engine-detect ## Create a KIND cluster running OLMv1, for test.e2e.olmv1
	SKIP_OPERATOR_INSTALL=true $(MAKE) cluster.kind KIND_CLUSTER_NAME=$(OLMV1_KIND_CLUSTER_NAME)
	OLMV1_INSTALL_NAMESPACE=$(OLMV1_INSTALL_NAMESPACE) \
		python3 hack/olmv1_cluster.py install --context $(OLMV1_KIND_CONTEXT)

.PHONY: clean.cluster.kind.olmv1
clean.cluster.kind.olmv1: container-engine-detect ## Delete the OLMv1 KIND cluster
	$(MAKE) clean.cluster.kind KIND_CLUSTER_NAME=$(OLMV1_KIND_CLUSTER_NAME)

.PHONY: cluster.load-images
cluster.load-images: container-engine-detect ## Load the operator image into the KIND test cluster
	@$(CONTAINER_TOOL) exec ${KIND_CLUSTER_NAME}-control-plane crictl rmi ${CONTROLLER_MANAGER_CONTAINER_IMAGE} 2>/dev/null || true
	@if [ "$(strip $(CONTAINER_TOOL))" = "podman" ]; then \
		$(CONTAINER_TOOL) save ${CONTROLLER_MANAGER_CONTAINER_IMAGE} | $(KIND_ENV) $(KIND) load image-archive /dev/stdin --name ${KIND_CLUSTER_NAME}; \
	else \
		set -x; $(KIND) load docker-image ${CONTROLLER_MANAGER_CONTAINER_IMAGE} --name ${KIND_CLUSTER_NAME}; \
	fi

.PHONY: clean.cluster.kind
clean.cluster.kind: container-engine-detect ## Delete the KIND test cluster
	python3 hack/kind_cluster.py delete --name ${KIND_CLUSTER_NAME}

# -------------------------------------------------------------------------------
# Testing
# -------------------------------------------------------------------------------

.PHONY: test
test: generate
	ISTIO_VERSION=${ISTIO_VERSION} go test -v ./...

.PHONY: test.coverage test.coverage.ci
test.coverage: generate
	$(MAKE) test.coverage.ci
test.coverage.ci:
	@echo "Running tests with coverage..."
	@ISTIO_VERSION=${ISTIO_VERSION} go test -v ./... -coverprofile=coverage.out -covermode=atomic
	@echo "Coverage by package:"
	@go tool cover -func=coverage.out | grep -v "total:" || true
	@echo "Total coverage:"
	@total=$$(go tool cover -func=coverage.out | grep total | awk '{print $$3}' | sed 's/%//'); \
	echo "Total: $${total}%"

.PHONY: test.integration
test.integration: $(if $(KIND_CLUSTER_NAME),container-engine-detect)
	go clean -testcache
	$(KIND_ENV) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) ISTIO_VERSION=$(ISTIO_VERSION) \
		ISTIO_GATEWAY_REVISION=$(ISTIO_GATEWAY_REVISION) OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) \
		ISTIO_ROOT_NAMESPACE=$(ISTIO_ROOT_NAMESPACE) GATEWAY_CLASS=$(GATEWAY_CLASS) \
		go test -tags=integration -parallel 1 ./test/integration/... -v

.PHONY: test.e2e
test.e2e: $(if $(KIND_CLUSTER_NAME),container-engine-detect)
	go clean -testcache
	$(KIND_ENV) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) ISTIO_VERSION=$(ISTIO_VERSION) \
		ISTIO_GATEWAY_REVISION=$(ISTIO_GATEWAY_REVISION) OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) \
		ISTIO_ROOT_NAMESPACE=$(ISTIO_ROOT_NAMESPACE) GATEWAY_CLASS=$(GATEWAY_CLASS) \
		go test -tags=e2e ./test/e2e/... -v $(TEST_ARGS)

# Needs a cluster from cluster.kind.olmv1. Runs only TestE2E_OLMv1Install: the
# rest of the e2e suite expects the Helm-installed operator, which that cluster
# deliberately does not have.
.PHONY: test.e2e.olmv1
test.e2e.olmv1: container-engine-detect crane bundle ## Run the OLMv1 ClusterExtension install e2e (needs cluster.kind.olmv1)
	go clean -testcache
	@ref=$$(mktemp) && \
		python3 hack/olmv1_cluster.py publish \
			--context $(OLMV1_KIND_CONTEXT) --version $(VERSION) \
			--container-tool $(CONTAINER_TOOL) --crane $(CRANE) --bundle-dir $(BUNDLE_DIR) \
			--output-ref-file "$$ref" && \
		$(KIND_ENV) KIND_CLUSTER_NAME=$(OLMV1_KIND_CLUSTER_NAME) ISTIO_VERSION=$(ISTIO_VERSION) \
			ISTIO_GATEWAY_REVISION=$(ISTIO_GATEWAY_REVISION) \
			ISTIO_ROOT_NAMESPACE=$(ISTIO_ROOT_NAMESPACE) GATEWAY_CLASS=$(GATEWAY_CLASS) \
			OLMV1_INSTALL_NAMESPACE=$(OLMV1_INSTALL_NAMESPACE) \
			OLMV1_CATALOG_IMAGE="$$(cat "$$ref")" \
			go test -tags=e2e ./test/e2e/... -v -run TestE2E_OLMv1Install -timeout 30m $(TEST_ARGS); \
		status=$$?; rm -f "$$ref"; exit $$status

.PHONY: test.tools
test.tools:
	cd tools/grafana-dashboards && go test -v ./...
	cd hack && python3 -m unittest discover -s . -p 'test_*.py' -v


# -------------------------------------------------------------------------------
# Coraza Coreruleset targets
# -------------------------------------------------------------------------------

CORERULESET_VERSION ?= v4.31.0
LOCALRULES ?= $(CURDIR)/tmp/rules
CORERULESET_DIR ?= $(CURDIR)/tmp/coreruleset
TMP_DOWNLOAD_DIR ?= $(CURDIR)/tmp/download
NAMESPACE ?= default
CORERULESET_EXTRA_FLAGS ?=

$(LOCALRULES):
	mkdir -p "$(LOCALRULES)"

.PHONY: coraza.coreruleset.download
coraza.coreruleset.download:
	@echo "Downloading CoreRuleSet $(CORERULESET_VERSION)..."
	@rm -rf $(CORERULESET_DIR) $(TMP_DOWNLOAD_DIR)
	@mkdir -p $(TMP_DOWNLOAD_DIR)
	@curl -sSL https://github.com/coreruleset/coreruleset/archive/refs/tags/$(CORERULESET_VERSION).tar.gz | tar xz -C $(TMP_DOWNLOAD_DIR)
	@mkdir -p $(CORERULESET_DIR)
	@mv $(TMP_DOWNLOAD_DIR)/coreruleset-$(CORERULESET_VERSION:v%=%)/rules $(CORERULESET_DIR)/
	@mkdir -p $(CORERULESET_DIR)/tests
	@mv $(TMP_DOWNLOAD_DIR)/coreruleset-$(CORERULESET_VERSION:v%=%)/tests/regression/tests $(CORERULESET_DIR)/tests/
	@rm -rf $(TMP_DOWNLOAD_DIR)
	@echo "CoreRuleSet extracted to $(CORERULESET_DIR)"

.PHONY: coraza.generaterules
coraza.generaterules: coraza.coreruleset.download $(LOCALRULES)
	@go run ./cmd/kubectl-coraza generate coreruleset --rules-dir $(CORERULESET_DIR)/rules/ --version $(CORERULESET_VERSION:v%=%) $(CORERULESET_EXTRA_FLAGS) > $(LOCALRULES)/rules.yaml

.PHONY: coraza.coreruleset
coraza.coreruleset: coraza.generaterules
	kubectl delete -n $(NAMESPACE) --ignore-not-found -f $(LOCALRULES)/*.yaml
	kubectl apply -n $(NAMESPACE) --server-side -f $(LOCALRULES)/*.yaml

# -------------------------------------------------------------------------------
# Coraza Coreruleset - Conformance test
# -------------------------------------------------------------------------------
CONFORMANCE_EXTRA_FLAGS ?=
FTW_CONFIG ?= $(CURDIR)/test/conformance/ftw.yml
FTW_OVERRIDES ?= $(CURDIR)/test/conformance/.ftw-overrides.yml

# Verifies generator output for pinned CRS (CORERULESET_VERSION + --include-test-rule + full CRS for parity) against tools/corerulesetgen/testdata/coreruleset_parity.sha256.
# Conformance needs --ignore-unsupported-rules=none so output matches the pre-exclusion golden hash and FTW exercises the full rule set.
.PHONY: coreruleset.verify-parity
coreruleset.verify-parity:
	@$(MAKE) CORERULESET_EXTRA_FLAGS="--include-test-rule --ignore-unsupported-rules=none --skip-validation-rulesource=request-999-common-exceptions-after" coraza.generaterules
	sha256sum -c tools/corerulesetgen/testdata/coreruleset_parity.sha256

.PHONY: test.conformance
test.conformance: coreruleset.verify-parity
	cd test/conformance && \
		$(CONFORMANCE_EXTRA_FLAGS) \
		FTW_CONFIG=$(FTW_CONFIG) \
		FTW_OVERRIDES=$(FTW_OVERRIDES) \
		TESTMANIFESTS_PATH=$(CORERULESET_DIR)/tests/tests \
		RULESET_PATH=$(LOCALRULES)/rules.yaml \
		$(KIND_ENV) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) \
		ISTIO_VERSION=$(ISTIO_VERSION) \
		ISTIO_GATEWAY_REVISION=$(ISTIO_GATEWAY_REVISION) \
		OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) \
		ISTIO_ROOT_NAMESPACE=$(ISTIO_ROOT_NAMESPACE) \
		GATEWAY_CLASS=$(GATEWAY_CLASS) \
		go test -tags=conformance -parallel 1 ./... -v

# -------------------------------------------------------------------------------
# OLM Bundle
# -------------------------------------------------------------------------------

BUNDLE_IMG_BASE ?= $(IMAGE_REGISTRY)/coraza-kubernetes-operator-bundle
BUNDLE_IMG_TAG ?= $(VERSION)
BUNDLE_IMG ?= $(BUNDLE_IMG_BASE):$(BUNDLE_IMG_TAG)

CATALOG_IMG_BASE ?= $(IMAGE_REGISTRY)/coraza-kubernetes-operator-catalog
CATALOG_IMG_TAG ?= $(VERSION)
CATALOG_IMG ?= $(CATALOG_IMG_BASE):$(CATALOG_IMG_TAG)
BUNDLE_DIR ?= bundle
CATALOG_DIR ?= catalog
CATALOG_FILE ?= $(CATALOG_DIR)/coraza-kubernetes-operator/catalog.yaml
OLM_CHANNEL ?= alpha
# Bare semver (no v). Keep in sync with DEFAULT_MIN_KUBE_VERSION in hack/generate_bundle.py.
KUBE_VERSION ?= 1.32.0

.PHONY: bundle bundle.from-committed
bundle: helm.sync ## Generate OLM bundle from Helm chart
	$(MAKE) bundle.from-committed
bundle.from-committed: ## Generate OLM bundle from committed Helm and generated files
	python3 hack/generate_bundle.py \
		--chart-dir $(HELM_CHART_DIR) \
		--bundle-dir $(BUNDLE_DIR) \
		--version $(VERSION) \
		--image $(CONTROLLER_MANAGER_CONTAINER_IMAGE) \
		--channels $(OLM_CHANNEL) \
		--default-channel $(OLM_CHANNEL) \
		--min-kube-version $(KUBE_VERSION)

# `operator-sdk bundle validate` only enforces OLMv0's rules. The OLMv1
# constraints are guarded separately so an OLMv0-valid change cannot break the
# recommended ClusterExtension install path unnoticed.
.PHONY: bundle.validate.olmv1
bundle.validate.olmv1: ## Check the generated bundle against OLMv1 (ClusterExtension) constraints
	python3 hack/validate_bundle_olmv1.py $(BUNDLE_DIR)

.PHONY: bundle.opp
bundle.opp: bundle ## Run OPP kiwi tests against staged bundle (needs docker, ansible, jmespath)
	KIND_KUBE_VERSION=v$(KUBE_VERSION) OPERATOR_VERSION=$(VERSION:v%=%) ./hack/operatorhub_opp_test.sh

# Extra flags for the bundle's build_image.py call, set only by bundle.publish
# through a recursive make. Plain `=`, not `?=`, for the same reason as
# CATALOG_BUILD_FLAGS below: an exported BUNDLE_BUILD_FLAGS=--multi-arch would
# otherwise reach bundle.build and turn a build into a publish. A makefile
# assignment beats the environment, so this closes that path while leaving the
# command line (what the recursive make uses) able to set it.
BUNDLE_BUILD_FLAGS =

.PHONY: bundle.build
bundle.build: container-engine-detect ## Build the OLM bundle image for the host platform
	CONTAINER_TOOL=$(CONTAINER_TOOL) python3 hack/build_image.py $(BUNDLE_BUILD_FLAGS) $(BUNDLE_IMG) $(OCI_LABELS_BUNDLE) \
		-f $(BUNDLE_DIR)/bundle.Dockerfile $(BUNDLE_DIR)

# Publishes a host-platform build, so it must not be pointed at a tag that
# bundle.publish already published: overwriting a manifest list with a
# single-architecture image makes the bundle unpullable on every other
# architecture. Override BUNDLE_IMG_TAG for host-platform pushes.
.PHONY: bundle.push
bundle.push: container-engine-detect ## Push a host-platform OLM bundle image built by bundle.build (never over a released multi-arch tag)
	$(CONTAINER_TOOL) push $(BUNDLE_IMG)

# The bundle image is FROM scratch, so every platform carries identical files.
# The manifest list is not about the contents but about who pulls the tag: OLM
# unpacks it on the cluster's nodes, while `operator-sdk run bundle` pulls the
# same tag onto the maintainer's workstation to render its catalog. A
# single-architecture bundle fails on whichever of the two does not match.
# Build and push are fused here for the reason catalog.publish documents: a
# multi-platform docker build cannot be kept in the local image store.
.PHONY: bundle.publish
bundle.publish: container-engine-detect ## Build and push the multi-arch OLM bundle image (needs QEMU/binfmt)
	$(MAKE) bundle.build BUNDLE_BUILD_FLAGS=--multi-arch

.PHONY: catalog.update
catalog.update: ## Add the current VERSION to the OLM catalog channel
	python3 hack/update_catalog.py $(CATALOG_FILE) $(VERSION) coraza-kubernetes-operator $(OLM_CHANNEL)

# Extra flags for the catalog's build_image.py call, set only by catalog.publish
# through a recursive make. Plain `=`, not `?=`: with `?=` an exported
# CATALOG_BUILD_FLAGS=--multi-arch would reach catalog.build and turn it into a
# publish, which is exactly what keeping build and publish in separate targets
# is meant to prevent. A makefile assignment beats the environment, so this
# closes that path while leaving the command line (what the recursive make uses)
# able to set it.
CATALOG_BUILD_FLAGS =

.PHONY: catalog.build
catalog.build: container-engine-detect ## Build the OLM catalog image for the host platform
	@rm -rf $(CATALOG_DIR)/bundles && mkdir -p $(CATALOG_DIR)/bundles
	@if [ -z "$${BUNDLE_IMGS}" ] && [ -d "$(BUNDLE_DIR)/manifests" ]; then \
		cp -r $(BUNDLE_DIR) $(CATALOG_DIR)/bundles/local; \
	fi
	@if [ -n "$${BUNDLE_IMGS}" ]; then \
		bundle_imgs="$${BUNDLE_IMGS}"; \
	elif [ -d "$(CATALOG_DIR)/bundles/local" ]; then \
		bundle_imgs="/tmp/bundles/local"; \
	else \
		bundle_imgs=$$(python3 hack/list_bundle_images.py $(CATALOG_FILE) $(BUNDLE_IMG_BASE)); \
	fi && \
	CONTAINER_TOOL=$(CONTAINER_TOOL) python3 hack/build_image.py $(CATALOG_BUILD_FLAGS) $(CATALOG_IMG) $(OCI_LABELS_CATALOG) \
		--build-arg OPM_VERSION=$(OPM_VERSION) \
		--build-arg BUNDLE_IMGS="$$bundle_imgs" \
		-f $(CATALOG_DIR)/Dockerfile $(CATALOG_DIR)
	@rm -rf $(CATALOG_DIR)/bundles

# Builds every platform in PLATFORMS and pushes them as one manifest list. Under
# docker the two halves cannot be separated, because its default image store
# cannot hold a manifest list and `buildx --load` rejects several platforms, so
# the registry is the only destination; podman could separate them, but this
# target behaves the same either way. Keeping it apart from catalog.build is
# what lets catalog.build never push.
.PHONY: catalog.publish
catalog.publish: container-engine-detect ## Build and push the multi-arch OLM catalog image (needs QEMU/binfmt)
	$(MAKE) catalog.build CATALOG_BUILD_FLAGS=--multi-arch

# Publishes a host-platform build, so it must not be pointed at a tag that
# catalog.publish already published: overwriting a manifest list with a
# single-architecture image makes the release unpullable on every other
# architecture. Override CATALOG_IMG_TAG for host-platform pushes.
.PHONY: catalog.push
catalog.push: container-engine-detect ## Push a host-platform OLM catalog image built by catalog.build (never over a released multi-arch tag)
	$(CONTAINER_TOOL) push $(CATALOG_IMG)

CATALOG_NAMESPACE ?= olm

.PHONY: catalog.deploy
catalog.deploy: ## Deploy the CatalogSource CR to the cluster
	@printf '%s\n' \
	  'apiVersion: operators.coreos.com/v1alpha1' \
	  'kind: CatalogSource' \
	  'metadata:' \
	  '  name: coraza-kubernetes-operator' \
	  '  namespace: $(CATALOG_NAMESPACE)' \
	  'spec:' \
	  '  sourceType: grpc' \
	  '  image: $(CATALOG_IMG)' \
	  '  displayName: Coraza Kubernetes Operator' \
	  '  updateStrategy:' \
	  '    registryPoll:' \
	  '      interval: 10m' \
	  | kubectl apply -f -
	kubectl -n $(CATALOG_NAMESPACE) wait --for=jsonpath='{.status.connectionState.lastObservedState}'=READY catalogsource/coraza-kubernetes-operator --timeout=60s

.PHONY: catalog.undeploy
catalog.undeploy: ## Remove the CatalogSource CR from the cluster
	kubectl delete catalogsource coraza-kubernetes-operator -n $(CATALOG_NAMESPACE) --ignore-not-found

# OLMv1 equivalents of catalog.deploy / catalog.undeploy. ClusterCatalog and
# ClusterExtension are cluster-scoped, so neither takes a namespace; the
# namespace the operator installs into is OLMV1_INSTALL_NAMESPACE, and OLMv1
# does not create it.
OLMV1_INSTALL_NAMESPACE ?= coraza-system
# OLMv1 before operator-controller v1.12.0 (as on OpenShift 4.18) requires
# spec.serviceAccount and rejects a ClusterExtension without it; newer versions
# deprecate and ignore it. Set this to the name of a ServiceAccount in
# OLMV1_INSTALL_NAMESPACE with permission to apply the bundle's contents when
# targeting such a cluster. Empty omits the field.
OLMV1_INSTALL_SERVICE_ACCOUNT ?=

.PHONY: catalog.deploy.olmv1
catalog.deploy.olmv1: ## Deploy the ClusterCatalog CR to the cluster (OLMv1)
	@printf '%s\n' \
	  'apiVersion: olm.operatorframework.io/v1' \
	  'kind: ClusterCatalog' \
	  'metadata:' \
	  '  name: coraza-kubernetes-operator' \
	  'spec:' \
	  '  priority: 100' \
	  '  source:' \
	  '    type: Image' \
	  '    image:' \
	  '      ref: $(CATALOG_IMG)' \
	  '      pollIntervalMinutes: 10' \
	  | kubectl apply -f -
	kubectl wait --for=condition=Serving clustercatalog/coraza-kubernetes-operator --timeout=300s

.PHONY: catalog.undeploy.olmv1
catalog.undeploy.olmv1: ## Remove the ClusterCatalog CR from the cluster (OLMv1)
	kubectl delete clustercatalog coraza-kubernetes-operator --ignore-not-found

.PHONY: olmv1.install
olmv1.install: ## Install the operator from the ClusterCatalog via a ClusterExtension
	kubectl create namespace $(OLMV1_INSTALL_NAMESPACE) --dry-run=client -o yaml | kubectl apply -f -
	@printf '%s\n' \
	  'apiVersion: olm.operatorframework.io/v1' \
	  'kind: ClusterExtension' \
	  'metadata:' \
	  '  name: coraza-kubernetes-operator' \
	  'spec:' \
	  '  namespace: $(OLMV1_INSTALL_NAMESPACE)' \
	  '  source:' \
	  '    sourceType: Catalog' \
	  '    catalog:' \
	  '      packageName: coraza-kubernetes-operator' \
	  '      selector:' \
	  '        matchLabels:' \
	  '          olm.operatorframework.io/metadata.name: coraza-kubernetes-operator' \
	  $(if $(OLMV1_INSTALL_SERVICE_ACCOUNT),"  serviceAccount:" "    name: $(OLMV1_INSTALL_SERVICE_ACCOUNT)") \
	  | kubectl apply -f -
	kubectl wait --for=condition=Installed clusterextension/coraza-kubernetes-operator --timeout=300s

.PHONY: olmv1.uninstall
olmv1.uninstall: ## Remove the ClusterExtension from the cluster
	kubectl delete clusterextension coraza-kubernetes-operator --ignore-not-found

# -------------------------------------------------------------------------------
# Helm
# -------------------------------------------------------------------------------

.PHONY: helm.lint
helm.lint: ## Lint the Helm chart
	helm lint $(HELM_CHART_DIR)

.PHONY: helm.template
helm.template: ## Render the Helm chart templates locally
	helm template $(HELM_RELEASE_NAME) $(HELM_CHART_DIR) --namespace $(HELM_RELEASE_NAMESPACE)

.PHONY: helm.sync-crds
helm.sync-crds: manifests ## Copy generated CRDs into the Helm chart
	cp config/crd/bases/*.yaml $(HELM_CHART_DIR)/crds/

.PHONY: helm.sync-rbac
helm.sync-rbac: manifests ## Sync generated RBAC rules into the Helm chart ClusterRole and Role
	@GEN=config/rbac/role.yaml; \
	CR_CHART=$(HELM_CHART_DIR)/templates/clusterrole.yaml; \
	sed '/^rules:/q' "$$CR_CHART" > "$$CR_CHART.tmp" && \
	awk '/^kind: ClusterRole/{found=1} found && /^rules:/{start=1; next} start && /^---/{exit} start{print}' "$$GEN" >> "$$CR_CHART.tmp" && \
	mv "$$CR_CHART.tmp" "$$CR_CHART"; \
	R_CHART=$(HELM_CHART_DIR)/templates/role.yaml; \
	sed '/^rules:/q' "$$R_CHART" > "$$R_CHART.tmp" && \
	awk '/^kind: Role/{found=1} found && /^rules:/{start=1; next} start && /^---/{exit} start{print}' "$$GEN" >> "$$R_CHART.tmp" && \
	mv "$$R_CHART.tmp" "$$R_CHART"

.PHONY: helm.sync
helm.sync: helm.sync-crds helm.sync-rbac ## Sync all generated resources into the Helm chart

# -------------------------------------------------------------------------------
# Testing - Helm
# -------------------------------------------------------------------------------

.PHONY: helm.validate
helm.validate: ## Validate Helm templates render correctly for key flag combinations
	hack/test-helm-manifests.sh

.PHONY: crdify.check
crdify.check: ## Check CRDs for breaking changes against CRDIFY_BASE_SHA (requires that git ref)
	hack/verify-crdify.sh

.PHONY: test.metrics
test.metrics: ## Run metrics integration tests (requires KIND cluster)
	go clean -testcache
	$(KIND_ENV) KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) ISTIO_VERSION=$(ISTIO_VERSION) \
		ISTIO_GATEWAY_REVISION=$(ISTIO_GATEWAY_REVISION) OPERATOR_NAMESPACE=$(OPERATOR_NAMESPACE) \
		ISTIO_ROOT_NAMESPACE=$(ISTIO_ROOT_NAMESPACE) GATEWAY_CLASS=$(GATEWAY_CLASS) \
		go test -tags=integration -parallel 1 -run TestCorazaControllerMetrics ./test/integration/... -v

# -------------------------------------------------------------------------------
# Observability demo (KIND + kube-prometheus-stack + Grafana dashboards)
# -------------------------------------------------------------------------------

.PHONY: observability.dashboard.generate
observability.dashboard.generate: ## Regenerate Grafana dashboard JSON via Go Foundation SDK
	cd tools/grafana-dashboards && go run ./cmd/generate

.PHONY: observability.dashboard.test
observability.dashboard.test: ## Run grafana-dashboards unit and golden tests
	cd tools/grafana-dashboards && go test ./...

.PHONY: observability.dashboard.test-update
observability.dashboard.test-update: ## Rewrite the grafana-dashboards golden files from the generator
	cd tools/grafana-dashboards && go test ./internal/dashboards/ -update

.PHONY: observability.dashboard.lint
observability.dashboard.lint: ## Lint committed chart dashboard JSON
	hack/observability/validate-dashboards.sh

.PHONY: observability.dashboard.validate
observability.dashboard.validate: observability.dashboard.test observability.dashboard.lint ## Go tests + lint committed chart dashboard JSON

.PHONY: observability.promtool.install
observability.promtool.install: ## Install promtool (PROM_VERSION) to INSTALL_DIR (default: GOBIN)
	PROM_VERSION=$(PROM_VERSION) PROM_SHA256=$(PROM_SHA256_LINUX_AMD64) \
		INSTALL_DIR=$(or $(INSTALL_DIR),$(GOBIN)) \
		hack/observability/install-promtool.sh

.PHONY: observability.prometheus.deploy
observability.prometheus.deploy: ## Install kube-prometheus-stack on the KIND cluster
	@set -e; \
	ctx="kind-$(KIND_CLUSTER_NAME)"; \
	cfg="$(CURDIR)/config/observability"; \
	kubectl --context "$$ctx" cluster-info >/dev/null; \
	echo "=== Installing $(KUBE_PROM_STACK_RELEASE) ($(KUBE_PROM_STACK_VERSION)) ==="; \
	helm --kube-context "$$ctx" repo add prometheus-community https://prometheus-community.github.io/helm-charts 2>/dev/null || true; \
	helm --kube-context "$$ctx" repo update prometheus-community; \
	kubectl --context "$$ctx" create namespace "$(MONITORING_NAMESPACE)" 2>/dev/null || true; \
	helm --kube-context "$$ctx" upgrade --install "$(KUBE_PROM_STACK_RELEASE)" prometheus-community/kube-prometheus-stack \
		--namespace "$(MONITORING_NAMESPACE)" \
		--version "$(KUBE_PROM_STACK_VERSION)" \
		--values "$$cfg/kube-prometheus-stack-values.yaml" \
		--set-string grafana.adminPassword="$(GRAFANA_ADMIN_PASSWORD)" \
		--wait --timeout 10m; \
	kubectl --context "$$ctx" -n "$(MONITORING_NAMESPACE)" wait --for=condition=Available \
		deployment/"$(KUBE_PROM_STACK_RELEASE)-operator" --timeout=300s; \
	kubectl --context "$$ctx" -n "$(MONITORING_NAMESPACE)" wait --for=condition=Ready \
		pod -l app.kubernetes.io/name=prometheus --timeout=300s; \
	kubectl --context "$$ctx" -n "$(MONITORING_NAMESPACE)" wait --for=condition=Ready \
		pod -l app.kubernetes.io/name=grafana --timeout=300s; \
	sed -e "s/PLACEHOLDER_PROMETHEUS_SA/$(KUBE_PROM_STACK_RELEASE)-prometheus/g" \
		-e "s/PLACEHOLDER_MONITORING_NS/$(MONITORING_NAMESPACE)/g" \
		"$$cfg/prometheus-rbac.yaml" | kubectl --context "$$ctx" apply -f -

.PHONY: observability.prometheus.undeploy
observability.prometheus.undeploy: ## Remove kube-prometheus-stack from the KIND cluster
	@set -e; \
	ctx="kind-$(KIND_CLUSTER_NAME)"; \
	if kubectl --context "$$ctx" cluster-info >/dev/null 2>&1; then \
		helm --kube-context "$$ctx" uninstall "$(KUBE_PROM_STACK_RELEASE)" --namespace "$(MONITORING_NAMESPACE)" 2>/dev/null || true; \
		kubectl --context "$$ctx" delete clusterrolebinding coraza-metrics-reader-prometheus --ignore-not-found; \
		kubectl --context "$$ctx" delete clusterrole coraza-metrics-reader --ignore-not-found; \
		kubectl --context "$$ctx" delete namespace "$(MONITORING_NAMESPACE)" --ignore-not-found --timeout=120s || true; \
	fi

.PHONY: observability.operator.monitoring
observability.operator.monitoring: ## Enable ServiceMonitor, PrometheusRule, and Grafana dashboards on the operator
	@set -e; \
	ctx="kind-$(KIND_CLUSTER_NAME)"; \
	kubectl --context "$$ctx" cluster-info >/dev/null; \
	helm_extra="--reuse-values"; \
	if ! helm --kube-context "$$ctx" status "$(HELM_RELEASE_NAME)" -n "$(HELM_RELEASE_NAMESPACE)" &>/dev/null; then \
		helm_extra=""; \
	fi; \
	echo "=== Enabling operator monitoring ==="; \
	helm --kube-context "$$ctx" upgrade --install "$(HELM_RELEASE_NAME)" "$(HELM_CHART_DIR)" \
		--namespace "$(HELM_RELEASE_NAMESPACE)" \
		--create-namespace \
		$$helm_extra \
		--set metrics.serviceMonitor.enabled=true \
		--set metrics.serviceMonitor.additionalLabels.release="$(KUBE_PROM_STACK_RELEASE)" \
		--set metrics.prometheusRule.enabled=true \
		--set metrics.prometheusRule.additionalLabels.release="$(KUBE_PROM_STACK_RELEASE)" \
		--set metrics.grafanaDashboard.enabled=true \
		--wait --timeout 5m; \
	kubectl --context "$$ctx" -n "$(HELM_RELEASE_NAMESPACE)" wait --for=condition=Available \
		deployment/"$(HELM_RELEASE_NAME)" --timeout=300s

# Server-side apply with forced conflicts keeps the demo idempotent after a
# manual edit of a sample object.
.PHONY: demo.workload
demo.workload: ## Apply the demo CRs (config/samples) and wait for acceptance
	@set -e; \
	ctx="kind-$(KIND_CLUSTER_NAME)"; \
	kubectl --context "$$ctx" cluster-info >/dev/null; \
	echo "=== Applying demo workload (config/samples) to $(DEMO_NAMESPACE) ==="; \
	kubectl --context "$$ctx" create namespace "$(DEMO_NAMESPACE)" 2>/dev/null || true; \
	kubectl --context "$$ctx" apply --server-side --force-conflicts \
		-n "$(DEMO_NAMESPACE)" -k "$(CURDIR)/config/samples"; \
	kubectl --context "$$ctx" -n "$(DEMO_NAMESPACE)" wait --for=condition=Available \
		deployment/echo --timeout=300s; \
	echo "=== Waiting for Engine Ready ==="; \
	ready=""; \
	deadline=$$(($$(date +%s) + 300)); \
	while [ "$$(date +%s)" -lt "$$deadline" ]; do \
		ready=$$(kubectl --context "$$ctx" -n "$(DEMO_NAMESPACE)" get engine coraza \
			-o jsonpath='{.status.conditions[?(@.type=="Ready")].status}' 2>/dev/null || true); \
		if [ "$$ready" = "True" ]; then echo "Engine coraza is Ready"; break; fi; \
		sleep 5; \
	done; \
	if [ "$$ready" != "True" ]; then echo "ERROR: Engine coraza not Ready within timeout" >&2; exit 1; fi; \
	echo "=== Waiting for RuleSet Ready ==="; \
	if ! kubectl --context "$$ctx" -n "$(DEMO_NAMESPACE)" wait --for=condition=Ready \
		ruleset/default-ruleset --timeout=300s 2>/dev/null; then \
		echo "ERROR: RuleSet default-ruleset not Ready within timeout" >&2; exit 1; \
	fi

.PHONY: observability.demo.workload
observability.demo.workload: demo.workload ## Apply demo CRs and seed traffic for dashboard metrics
	KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) DEMO_NAMESPACE=$(DEMO_NAMESPACE) \
		hack/observability/seed-traffic.sh

.PHONY: observability.demo
observability.demo: observability.prometheus.deploy observability.operator.monitoring observability.demo.workload observability.demo.dataplane observability.grafana.url ## Full observability demo on existing KIND cluster

# Feeds the WAF dataplane dashboard on top of observability.demo: the
# OpenTelemetry Operator and the sample WAF collector, the operator's collector
# address, access logs from the demo Engine, a ServiceMonitor for the collector,
# and a demo-only PodMonitor for the Gateway pods' Istio and Envoy stats.
# It seeds traffic twice: rate() reads 0 for a counter that Prometheus first
# scrapes at its final value, so the second batch must follow a scrape. The query
# waits for blocked requests because seed-traffic.sh sends them last.
.PHONY: observability.demo.dataplane
observability.demo.dataplane: ## Feed the WAF dataplane dashboard (collector, Engine access logs, Gateway scrape); run after observability.demo
	@set -e; \
	ctx="kind-$(KIND_CLUSTER_NAME)"; \
	cfg="$(CURDIR)/config/observability"; \
	kubectl --context "$$ctx" cluster-info >/dev/null; \
	if ! kubectl --context "$$ctx" get crd servicemonitors.monitoring.coreos.com >/dev/null 2>&1 || \
		! helm --kube-context "$$ctx" status "$(HELM_RELEASE_NAME)" -n "$(HELM_RELEASE_NAMESPACE)" >/dev/null 2>&1; then \
		echo "ERROR: run make observability.demo first" >&2; exit 1; \
	fi; \
	echo "=== Installing the OpenTelemetry Operator ($(OTEL_OPERATOR_VERSION)) ==="; \
	OTEL_OPERATOR_VERSION=$(OTEL_OPERATOR_VERSION) python3 hack/kind_cluster.py otel-operator --name $(KIND_CLUSTER_NAME); \
	echo "=== Deploying the WAF collector (docs/assets/samples/waf-collector.yaml) ==="; \
	for i in $$(seq 1 12); do \
		if kubectl --context "$$ctx" apply -f "$(CURDIR)/docs/assets/samples/waf-collector.yaml"; then break; fi; \
		if [ "$$i" -eq 12 ]; then echo "ERROR: the OpenTelemetry Operator did not accept the collector" >&2; exit 1; fi; \
		sleep 5; \
	done; \
	kubectl --context "$$ctx" -n coraza-system wait deployment/waf-collector --for=create --timeout=120s; \
	kubectl --context "$$ctx" -n coraza-system rollout status deployment/waf-collector --timeout=180s; \
	echo "=== Pointing the operator at the collector ==="; \
	helm --kube-context "$$ctx" upgrade "$(HELM_RELEASE_NAME)" "$(HELM_CHART_DIR)" \
		--namespace "$(HELM_RELEASE_NAMESPACE)" \
		--reuse-values \
		--set-string observability.collectorAddress=waf-collector.coraza-system.svc.cluster.local:4317 \
		--wait --timeout 5m; \
	echo "=== Enabling observability on Engine coraza ==="; \
	kubectl --context "$$ctx" -n "$(DEMO_NAMESPACE)" patch engine coraza --type=merge \
		-p '{"spec":{"observability":{"mode":"Enabled"}}}'; \
	echo "=== Scraping the collector and the Gateway pods ==="; \
	for f in waf-collector-servicemonitor.yaml istio-gateway-podmonitor.yaml; do \
		sed -e "s/PLACEHOLDER_PROM_RELEASE/$(KUBE_PROM_STACK_RELEASE)/g" \
			-e "s/PLACEHOLDER_MONITORING_NS/$(MONITORING_NAMESPACE)/g" \
			"$$cfg/$$f" | kubectl --context "$$ctx" apply -f -; \
	done; \
	echo "=== Waiting for Engine coraza ObservabilityReady (the restarted operator first waits for its leader-election lease, about 30s) ==="; \
	kubectl --context "$$ctx" -n "$(DEMO_NAMESPACE)" wait engine/coraza --for=condition=ObservabilityReady --timeout=300s; \
	echo "=== Giving the Gateway time to load the access logger ==="; \
	sleep 10; \
	KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) DEMO_NAMESPACE=$(DEMO_NAMESPACE) hack/observability/seed-traffic.sh; \
	echo "=== Waiting for Prometheus to scrape the first requests ==="; \
	query='count(coraza_waf_requests_total{namespace="$(DEMO_NAMESPACE)",outcome="block"}) and count(istio_requests_total{source_workload_namespace="$(DEMO_NAMESPACE)",response_code="403"})'; \
	scraped=""; \
	deadline=$$(($$(date +%s) + 300)); \
	while [ "$$(date +%s)" -lt "$$deadline" ]; do \
		scraped=$$(kubectl --context "$$ctx" -n "$(MONITORING_NAMESPACE)" exec statefulset/prometheus-$(KUBE_PROM_STACK_RELEASE)-prometheus \
			-c prometheus -- promtool query instant http://localhost:9090 "$$query" 2>/dev/null || true); \
		if [ -n "$$scraped" ]; then break; fi; \
		sleep 5; \
	done; \
	if [ -z "$$scraped" ]; then echo "ERROR: Prometheus has no WAF and Istio metrics for the demo traffic; see Troubleshooting in docs/content/howto/observability-demo.md" >&2; exit 1; fi; \
	KIND_CLUSTER_NAME=$(KIND_CLUSTER_NAME) DEMO_NAMESPACE=$(DEMO_NAMESPACE) hack/observability/seed-traffic.sh; \
	echo "WAF dataplane dashboard: /d/coraza-operator-dataplane (panels fill after a scrape or two)"

.PHONY: demo
demo: container-engine-detect ## Single command: get the CRS-enabled WASM module (WASM_SOURCE=release|build), create KIND, deploy the demo
ifeq ($(WASM_SOURCE),build)
	$(MAKE) wasm.crs
else
	$(MAKE) wasm.release WASM_CRS=1
endif
	$(MAKE) wasm.verify
	$(MAKE) cluster.kind
	@# The chart reuses imagePullPolicy IfNotPresent, so restart the operator to run the image just loaded.
	kubectl --context kind-$(KIND_CLUSTER_NAME) -n $(HELM_RELEASE_NAMESPACE) rollout restart deployment/$(HELM_RELEASE_NAME)
	$(MAKE) demo.workload
	$(MAKE) demo.verify
	@echo "note: $(ASSETS_DIR)/plugin.wasm now holds the built module; restore the committed fixture with: git checkout $(ASSETS_DIR)"

.PHONY: demo.verify
demo.verify: container-engine-detect ## Assert the demo Gateway passes normal traffic and blocks the demo attack
	@KIND_CLUSTER_NAME='$(KIND_CLUSTER_NAME)' DEMO_NAMESPACE='$(DEMO_NAMESPACE)' CONTAINER_TOOL='$(CONTAINER_TOOL)' hack/demo-verify.sh


.PHONY: observability.grafana.port-forward
observability.grafana.port-forward: ## Port-forward Grafana to http://localhost:3000
	@echo "Grafana: http://localhost:3000 (admin / $(GRAFANA_ADMIN_PASSWORD))"
	@echo "Press Ctrl+C to stop."
	kubectl --context kind-$(KIND_CLUSTER_NAME) -n $(MONITORING_NAMESPACE) \
		port-forward svc/$(KUBE_PROM_STACK_RELEASE)-grafana 3000:80

.PHONY: observability.grafana.url
observability.grafana.url: ## Print Grafana URL, credentials, and dashboard links
	@echo "Grafana (port-forward):  make observability.grafana.port-forward"
	@echo "URL:      http://localhost:3000"
	@echo "User:     admin"
	@echo "Password: $(GRAFANA_ADMIN_PASSWORD)"
	@echo "Dashboards (folder: Coraza WAF):"
	@echo "  - Coraza Operator — Overview:   /d/coraza-operator-overview"
	@echo "  - Coraza Operator — Resources:  /d/coraza-operator-resources"
	@echo "  - Coraza Operator — WAF dataplane: /d/coraza-operator-dataplane"

# -------------------------------------------------------------------------------
# Documentation
# -------------------------------------------------------------------------------

DOCS_DIR = docs
DOCS_BASE_URL ?= https://networking-incubator.github.io/coraza-kubernetes-operator/
DOCS_IMG = coraza-kubernetes-operator-docs

.PHONY: docs.image
docs.image: container-engine-detect ## Build the documentation container image
	$(CONTAINER_TOOL) build -t $(DOCS_IMG) $(DOCS_DIR)

.PHONY: docs.serve
docs.serve: docs.api ## Serve documentation locally with live reload
	$(CONTAINER_TOOL) run --rm -it $(if $(filter podman,$(CONTAINER_TOOL)),--userns=keep-id) \
		--user "$(shell id -u):$(shell id -g)" \
		-e HOME=/tmp -e GOPATH=/tmp/go -e GOCACHE=/tmp/go-build \
		-v $(CURDIR)/$(DOCS_DIR):/src:z -p 1313:1313 $(DOCS_IMG) \
		hugo server --config hugo.yaml,hugo.container.yaml \
		--bind 0.0.0.0 --baseURL http://localhost:1313/ --buildDrafts --buildFuture

.PHONY: docs.api
docs.api: docs.image container-engine-detect ## Generate CRD API reference from Go types
	$(CONTAINER_TOOL) run --rm --user 0:0 \
		-v $(CURDIR):/repo:z -w /repo $(DOCS_IMG) \
		sh -c 'crd-ref-docs \
			--source-path=api \
			--config=hack/crd-ref-templates/config.yaml \
			--templates-dir=hack/crd-ref-templates \
			--renderer=markdown \
			--output-path=$(DOCS_DIR)/content/reference/api.md \
		&& chown $(shell id -u):$(shell id -g) $(DOCS_DIR)/content/reference/api.md'

.PHONY: docs.build
docs.build: docs.image container-engine-detect ## Build multi-version documentation for production
	CONTAINER_TOOL=$(CONTAINER_TOOL) DOCS_IMG=$(DOCS_IMG) \
		hack/build-versioned-docs.sh --base-url "$(DOCS_BASE_URL)"

.PHONY: docs.serve.versioned
docs.serve.versioned: ## Build and serve multi-version site via static file server
	$(MAKE) DOCS_BASE_URL="http://localhost:1313" docs.build
	@echo "Serving full multi-version site on http://localhost:1313/"
	python3 -m http.server 1313 --directory docs/public

CHROMA_LIGHT_STYLE ?= tango
CHROMA_DARK_STYLE  ?= dracula

.PHONY: docs.chroma
docs.chroma: docs.image container-engine-detect ## Regenerate Chroma syntax highlighting CSS for light and dark modes
	$(CONTAINER_TOOL) run --rm --user 0:0 -v $(CURDIR)/$(DOCS_DIR):/src:z $(DOCS_IMG) \
		sh -c 'hugo gen chromastyles --style=$(CHROMA_LIGHT_STYLE) > /src/assets/scss/_chroma_light.css \
		&& hugo gen chromastyles --style=$(CHROMA_DARK_STYLE) > /src/assets/scss/_chroma_dark.css \
		&& chown $(shell id -u):$(shell id -g) /src/assets/scss/_chroma_light.css /src/assets/scss/_chroma_dark.css'
	@echo "Generated light ($(CHROMA_LIGHT_STYLE)) and dark ($(CHROMA_DARK_STYLE)) Chroma stylesheets."
	@echo "Copy the rules into $(DOCS_DIR)/assets/scss/_styles_project.scss:"
	@echo "  - Light: top-level (replace 'Light mode syntax highlighting' section)"
	@echo "  - Dark: inside [data-bs-theme=\"dark\"] (replace 'Dark mode syntax highlighting' section)"
	@rm -f $(DOCS_DIR)/assets/scss/_chroma_light.css $(DOCS_DIR)/assets/scss/_chroma_dark.css

# -------------------------------------------------------------------------------
# Dependencies
# -------------------------------------------------------------------------------

LOCALBIN ?= $(CURDIR)/bin
$(LOCALBIN):
	mkdir -p "$(LOCALBIN)"

KUBECTL ?= kubectl
KIND ?= kind
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
GOLANGCI_LINT = $(LOCALBIN)/golangci-lint
OPERATOR_SDK ?= $(LOCALBIN)/operator-sdk
CRANE ?= $(LOCALBIN)/crane
KUBE_API_LINTER = $(LOCALBIN)/golangci-lint-kube-api-linter

CONTROLLER_TOOLS_VERSION ?= v0.21.0
GOLANGCI_LINT_VERSION ?= v2.15.0
OPERATOR_SDK_VERSION ?= v1.42.0
CRANE_VERSION ?= v0.22.1
KUBE_API_LINTER_VERSION ?= v0.0.0-20261012124120-79b557aa8c8d

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN)
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: golangci-lint $(GOLANGCI_LINT)
golangci-lint: $(GOLANGCI_LINT)
$(GOLANGCI_LINT): $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))

# Pushes into the OLMv1 e2e's in-cluster registry run through a kubectl
# port-forward. `docker push` cannot be used for that: the Docker Desktop
# daemon runs in a VM, so the port-forward's localhost listener on the host is
# not reachable from it. crane is a plain host process, so it is.
.PHONY: crane
crane: $(CRANE)
$(CRANE): $(LOCALBIN)
	$(call go-install-tool,$(CRANE),github.com/google/go-containerregistry/cmd/crane,$(CRANE_VERSION))

.PHONY: operator-sdk
operator-sdk: $(OPERATOR_SDK)
$(OPERATOR_SDK): $(LOCALBIN)
	@[ -f "$(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION)" ] || { \
	set -e; \
	case "$$(uname -s)" in \
		Linux) os=linux ;; \
		Darwin) os=darwin ;; \
		*) echo "Unsupported operator-sdk OS: $$(uname -s)" >&2; exit 1 ;; \
	esac; \
	case "$$(uname -m)" in \
		x86_64|amd64) arch=amd64 ;; \
		aarch64|arm64) arch=arm64 ;; \
		ppc64le) arch=ppc64le ;; \
		s390x) arch=s390x ;; \
		*) echo "Unsupported operator-sdk architecture: $$(uname -m)" >&2; exit 1 ;; \
	esac; \
	url=https://github.com/operator-framework/operator-sdk/releases/download/$(OPERATOR_SDK_VERSION); \
	echo "Downloading operator-sdk $(OPERATOR_SDK_VERSION)"; \
	curl -fsSLo "$(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION)" "$${url}/operator-sdk_$${os}_$${arch}"; \
	curl -fsSLo /tmp/operator-sdk-checksums.txt "$${url}/checksums.txt"; \
	grep "operator-sdk_$${os}_$${arch}$$" /tmp/operator-sdk-checksums.txt \
		| sed "s|operator-sdk_$${os}_$${arch}|$(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION)|" \
		| sha256sum -c -; \
	chmod +x "$(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION)"; \
	}
	@ln -sf "$$(realpath "$(OPERATOR_SDK)-$(OPERATOR_SDK_VERSION)")" "$(OPERATOR_SDK)"

.PHONY: kube-api-linter
kube-api-linter: $(KUBE_API_LINTER)
$(KUBE_API_LINTER): $(LOCALBIN)
	$(call go-install-tool,$(KUBE_API_LINTER),sigs.k8s.io/kube-api-linter/cmd/golangci-lint-kube-api-linter,$(KUBE_API_LINTER_VERSION))

define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f "$(1)" ;\
n=0 ;\
until GOBIN="$(LOCALBIN)" go install $${package}; do \
	n=$$((n+1)) ;\
	if [ $$n -ge 3 ]; then \
		echo "go install $${package} failed after 3 attempts" ;\
		exit 1 ;\
	fi ;\
	echo "go install $${package} failed (attempt $$n/3), retrying..." ;\
	sleep $$((n*2)) ;\
done ;\
mv "$(LOCALBIN)/$$(basename "$(1)")" "$(1)-$(3)" ;\
} ;\
ln -sf "$$(realpath "$(1)-$(3)")" "$(1)"
endef

define gomodver
$(shell go list -m -f '{{if .Replace}}{{.Replace.Version}}{{else}}{{.Version}}{{end}}' $(1) 2>/dev/null)
endef
