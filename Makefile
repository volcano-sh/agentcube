# Image URL to use all building/pushing image targets
HUB ?= ghcr.io/volcano-sh
TAG ?= latest
PROJECT_DIR := $(shell dirname $(abspath $(lastword $(MAKEFILE_LIST))))

# Get the currently used golang install path (in GOPATH/bin, unless GOBIN is set)
ifeq (,$(shell go env GOBIN))
GOBIN=$(shell go env GOPATH)/bin
else
GOBIN=$(shell go env GOBIN)
endif

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

.PHONY: all
all: build

##@ General

# The help target prints out all targets with their descriptions organized
# beneath their categories. The categories are represented by '##@' and the
# target descriptions by '##'. The awk command is responsible for reading the
# entire set of makefiles included in this invocation, looking for lines of the
# file as xyz: ## something, and then pretty-format the target and help. Then,
# if there's a line with ##@ something, that gets pretty-printed as a category.
# More info on the usage of ANSI control characters for terminal formatting:
# https://en.wikipedia.org/wiki/ANSI_escape_code#SGR_parameters
# More info on the awk command:
# http://linuxcommand.org/lc3_adv_awk.php

.PHONY: help
help: ## Display this help.
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z_0-9-]+:.*?##/ { printf "  \033[36m%-15s\033[0m %s\n", $$1, $$2 } /^##@/ { printf "\n\033[1m%s\033[0m\n", substr($$0, 5) } ' $(MAKEFILE_LIST)

##@ Development

.PHONY: gen-crd
gen-crd: controller-gen ## Generate CRD manifests
	$(CONTROLLER_GEN) crd paths="./pkg/apis/runtime/v1alpha1/..." output:crd:artifacts:config=manifests/charts/base/crds

.PHONY: install-crds
install-crds: gen-crd ## Install CRDs into the current Kubernetes cluster
	kubectl apply -f manifests/charts/base/crds

.PHONY: uninstall-crds
uninstall-crds: ## Remove CRDs from the current Kubernetes cluster
	kubectl delete -f manifests/charts/base/crds --ignore-not-found

.PHONY: generate
generate: controller-gen gen-crd ## Generate code containing DeepCopy, DeepCopyInto, and DeepCopyObject method implementations.
	$(CONTROLLER_GEN) object:headerFile="hack/boilerplate.go.txt" paths="./pkg/apis/..."
	go mod tidy

.PHONY: gen-client
gen-client: ## Generate client-go code for CRDs
	@echo "Generating client-go code..."
	@bash hack/update-codegen.sh
	@go mod tidy

.PHONY: gen-all
gen-all: generate gen-client ## Generate all code (CRDs, DeepCopy methods, and client-go)

.PHONY: gen-check
gen-check: gen-all ## Check if generated code is up to date
	git diff --exit-code

.PHONY: build run clean test deps

# Build targets
build: generate ## Build workloadmanager binary
	@echo "Building workloadmanager..."
	go build -o bin/workloadmanager ./cmd/workload-manager

.PHONY: build-sandbox-proxy
build-sandbox-proxy: ## Build the node-local sandbox TCP proxy
	@echo "Building sandbox proxy..."
	go build -o bin/sandbox-proxy ./cmd/sandbox-proxy

build-router: generate ## Build agentcube-router binary
	@echo "Building agentcube-router..."
	go build -o bin/agentcube-router ./cmd/router

build-all: build build-router build-sandbox-proxy ## Build all binaries

# Run server (development mode)
run:
	@echo "Running workloadmanager..."
	go run ./cmd/workload-manager/main.go \
		--port=8080

# Run server (with kubeconfig)
run-local:
	@echo "Running workloadmanager with local kubeconfig..."
	go run ./cmd/workload-manager/main.go \
		--port=8080

# Run router (development mode)
run-router:
	@echo "Running agentcube-router..."
	go run ./cmd/router/main.go \
		--port=8080 \
		--debug

# Clean build artifacts
clean:
	@echo "Cleaning..."
	rm -rf bin/
	rm -f workloadmanager agentcube-router

# Install dependencies
deps:
	@echo "Downloading dependencies..."
	go mod download
	go mod tidy

# Update dependencies
update-deps:
	@echo "Updating dependencies..."
	go get -u ./...
	go mod tidy

# Run tests
test:
	@echo "Running tests..."
	go test -v ./...

.PHONY: test-coverage
test-coverage: ## Run pkg tests with race detector and coverage
	go test -race -v -coverprofile=coverage.out -coverpkg=./pkg/... ./pkg/...
	go tool cover -func=coverage.out

# Format code
.PHONY: fmt
fmt: ## Format code
	@echo "Formatting code..."
	go fmt ./...

.PHONY: fmt-check
fmt-check: ## Check Go formatting
	@echo "Checking Go formatting..."
	@unformatted="$$(gofmt -l .)"; \
	if [ -n "$$unformatted" ]; then \
		echo "Go files need formatting:"; \
		echo "$$unformatted"; \
		exit 1; \
	fi

.PHONY: vet
vet: ## Run go vet against code.
	go vet ./...

# Run linter
.PHONY: lint
lint: golangci-lint fmt-check ## Validate configuration, check formatting, and run golangci-lint
	$(GOLANGCI_LINT) config verify
	$(GOLANGCI_LINT) run ./...

.PHONY: verify
verify: ## Run local verification before submitting PR
	$(MAKE) gen-check
	$(MAKE) vet
	$(MAKE) lint
	$(MAKE) test

# Generate copyright headers
.PHONY: gen-copyright
gen-copyright:
	@echo "Adding copyright headers..."
	@hack/update-copyright.sh

# Install to system
install: build
	@echo "Installing workloadmanager..."
	sudo cp bin/workloadmanager /usr/local/bin/

# Docker image variables
WORKLOAD_MANAGER_IMAGE ?= workloadmanager:latest
ROUTER_IMAGE ?= agentcube-router:latest
PICOD_IMAGE ?= picod:latest
SANDBOX_PROXY_IMAGE ?= ghcr.io/volcano-sh/agentcube-sandbox-proxy:latest
SANDBOX_NET_INIT_IMAGE ?= ghcr.io/volcano-sh/agentcube-sandbox-net-init:latest
IMAGE_REGISTRY ?= ""

# Docker and Kubernetes targets
docker-build:
	@echo "Building Docker image..."
	docker build -f docker/Dockerfile -t $(WORKLOAD_MANAGER_IMAGE) .

# Multi-architecture build (supports amd64, arm64)
docker-buildx:
	@echo "Building multi-architecture Docker image..."
	docker buildx build -f docker/Dockerfile --platform linux/amd64,linux/arm64 -t $(WORKLOAD_MANAGER_IMAGE) .

# Multi-architecture build and push
docker-buildx-push:
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY not set. Usage: make docker-buildx-push IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@echo "Building and pushing multi-architecture Docker image to $(IMAGE_REGISTRY)/$(WORKLOAD_MANAGER_IMAGE)..."
	docker buildx build -f docker/Dockerfile --platform linux/amd64,linux/arm64 \
		-t $(IMAGE_REGISTRY)/$(WORKLOAD_MANAGER_IMAGE) \
		--push .

docker-push: docker-build
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY not set. Usage: make docker-push IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@echo "Tagging and pushing Docker image to $(IMAGE_REGISTRY)/$(WORKLOAD_MANAGER_IMAGE)..."
	docker tag $(WORKLOAD_MANAGER_IMAGE) $(IMAGE_REGISTRY)/$(WORKLOAD_MANAGER_IMAGE)
	docker push $(IMAGE_REGISTRY)/$(WORKLOAD_MANAGER_IMAGE)

# Load image to kind cluster
kind-load:
	@echo "Loading image to kind..."
	kind load docker-image $(WORKLOAD_MANAGER_IMAGE)

# Router Docker targets
docker-build-router:
	@echo "Building Router Docker image..."
	docker build -f docker/Dockerfile.router -t $(ROUTER_IMAGE) .

# Multi-architecture build for router (supports amd64, arm64)
docker-buildx-router:
	@echo "Building multi-architecture Router Docker image..."
	docker buildx build -f docker/Dockerfile.router --platform linux/amd64,linux/arm64 -t $(ROUTER_IMAGE) .

# Multi-architecture build and push for router
docker-buildx-push-router:
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY not set. Usage: make docker-buildx-push-router IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@echo "Building and pushing multi-architecture Router Docker image to $(IMAGE_REGISTRY)/$(ROUTER_IMAGE)..."
	docker buildx build -f docker/Dockerfile.router --platform linux/amd64,linux/arm64 \
		-t $(IMAGE_REGISTRY)/$(ROUTER_IMAGE) \
		--push .

docker-push-router: docker-build-router
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY not set. Usage: make docker-push-router IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@echo "Tagging and pushing Router Docker image to $(IMAGE_REGISTRY)/$(ROUTER_IMAGE)..."
	docker tag $(ROUTER_IMAGE) $(IMAGE_REGISTRY)/$(ROUTER_IMAGE)
	docker push $(IMAGE_REGISTRY)/$(ROUTER_IMAGE)

# Load router image to kind cluster
kind-load-router:
	@echo "Loading router image to kind..."
	kind load docker-image $(ROUTER_IMAGE)

# Sandbox network init Docker target
.PHONY: docker-build-sandbox-net-init
docker-build-sandbox-net-init:
	@echo "Building sandbox network init image..."
	docker build -f docker/Dockerfile.sandbox-net-init -t $(SANDBOX_NET_INIT_IMAGE) .

.PHONY: containerd-images-arm64
containerd-images-arm64:
	mkdir -p bin
	docker buildx build --platform linux/arm64 --provenance=false \
		-f docker/Dockerfile.sandbox-proxy -t $(SANDBOX_PROXY_IMAGE) \
		--output type=docker,dest=bin/agentcube-sandbox-proxy-linux-arm64.tar .
	docker buildx build --platform linux/arm64 --provenance=false \
		-f docker/Dockerfile.sandbox-net-init -t $(SANDBOX_NET_INIT_IMAGE) \
		--output type=docker,dest=bin/agentcube-sandbox-net-init-linux-arm64.tar .

# Picod Docker targets
docker-build-picod:
	@echo "Building Picod Docker image..."
	docker build -f docker/Dockerfile.picod -t $(PICOD_IMAGE) .

# Multi-architecture build for picod (supports amd64, arm64)
docker-buildx-picod:
	@echo "Building multi-architecture Picod Docker image..."
	docker buildx build -f docker/Dockerfile.picod --platform linux/amd64,linux/arm64 -t $(PICOD_IMAGE) .

# Multi-architecture build and push for picod
docker-buildx-push-picod:
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY not set. Usage: make docker-buildx-push-picod IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@echo "Building and pushing multi-architecture Picod Docker image to $(IMAGE_REGISTRY)/$(PICOD_IMAGE)..."
	docker buildx build -f docker/Dockerfile.picod --platform linux/amd64,linux/arm64 \
		-t $(IMAGE_REGISTRY)/$(PICOD_IMAGE) \
		--push .

docker-push-picod: docker-build-picod
	@if [ -z "$(IMAGE_REGISTRY)" ]; then \
		echo "Error: IMAGE_REGISTRY not set. Usage: make docker-push-picod IMAGE_REGISTRY=your-registry.com"; \
		exit 1; \
	fi
	@echo "Tagging and pushing Picod Docker image to $(IMAGE_REGISTRY)/$(PICOD_IMAGE)..."
	docker tag $(PICOD_IMAGE) $(IMAGE_REGISTRY)/$(PICOD_IMAGE)
	docker push $(IMAGE_REGISTRY)/$(PICOD_IMAGE)

##@ Helm

.PHONY: helm-template
helm-template: ## Render Helm chart locally
	helm template agentcube manifests/charts/base

.PHONY: helm-lint
helm-lint: ## Lint Helm chart
	helm lint manifests/charts/base


##@ Dependencies

## Location to install dependencies to
LOCALBIN ?= $(shell pwd)/bin
$(LOCALBIN):
	mkdir -p $(LOCALBIN)

## Tool Binaries
CONTROLLER_GEN ?= $(LOCALBIN)/controller-gen
GOLANGCI_LINT ?= $(LOCALBIN)/golangci-lint

## Tool Versions
CONTROLLER_TOOLS_VERSION ?= v0.22.0
GOLANGCI_LINT_VERSION ?= v2.15.0

.PHONY: controller-gen
controller-gen: $(CONTROLLER_GEN) ## Download controller-gen locally if necessary.
$(CONTROLLER_GEN): $(LOCALBIN)
	$(call go-install-tool,$(CONTROLLER_GEN),sigs.k8s.io/controller-tools/cmd/controller-gen,$(CONTROLLER_TOOLS_VERSION))

.PHONY: golangci-lint
golangci-lint: ## Install the pinned linter when using the project-managed path.
ifeq ($(GOLANGCI_LINT),$(LOCALBIN)/golangci-lint)
golangci-lint: $(LOCALBIN)
	$(call go-install-tool,$(GOLANGCI_LINT),github.com/golangci/golangci-lint/v2/cmd/golangci-lint,$(GOLANGCI_LINT_VERSION))
endif

# go-install-tool will 'go install' any package with custom target and name of binary, if it doesn't exist
# $1 - target path with name of binary
# $2 - package url which can be installed
# $3 - specific version of package
define go-install-tool
@[ -f "$(1)-$(3)" ] || { \
set -e; \
package=$(2)@$(3) ;\
echo "Downloading $${package}" ;\
rm -f $(1) || true ;\
GOBIN=$(LOCALBIN) go install $${package} ;\
mv $(1) $(1)-$(3) ;\
} ;\
ln -sf $(1)-$(3) $(1)
endef

# E2E Test targets
E2E_CLUSTER_NAME ?= agentcube-e2e
AGENT_SANDBOX_REPO ?= https://github.com/kubernetes-sigs/agent-sandbox.git
AGENT_SANDBOX_VERSION ?= v1.0.9

e2e:
	AGENT_SANDBOX_VERSION=$(AGENT_SANDBOX_VERSION) ./test/e2e/run_e2e.sh

e2e-clean:
	@echo "Cleaning up E2E environment..."
	kind delete cluster --name $(E2E_CLUSTER_NAME)
	rm -rf /tmp/agent-sandbox

# Python SDK targets
.PHONY: build-python-sdk
build-python-sdk: ## Build Python SDK
	@echo "Building Python SDK..."
	@tmp_file="$(PROJECT_DIR)/sdk-python/LICENSE"; \
	trap 'rm -f "$$tmp_file"' EXIT; \
	cp LICENSE "$$tmp_file"; \
	cd sdk-python && python3 -m build
	@echo "Build complete. Artifacts are in sdk-python/dist/"

.PHONY: build-python-cli
build-python-cli: ## Build Python CLI
	@echo "Building Python CLI..."
	@tmp_file="$(PROJECT_DIR)/cmd/cli/LICENSE"; \
	trap 'rm -f "$$tmp_file"' EXIT; \
	cp LICENSE "$$tmp_file"; \
	cd cmd/cli && python3 -m build
	@echo "Build complete. Artifacts are in cmd/cli/dist/"
