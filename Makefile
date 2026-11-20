# vm-api-provider-kubevirt

SHELL := /usr/bin/env bash
.DEFAULT_GOAL := help

GOHOSTOS   := $(shell go env GOHOSTOS)
GOHOSTARCH := $(shell go env GOHOSTARCH)
TOOLS_BIN  := $(abspath hack/tools/bin/$(GOHOSTOS)_$(GOHOSTARCH))
export PATH := $(TOOLS_BIN):$(PATH)

# The VM API checkout this provider builds against (see the replace
# directives in go.mod). Its generated CRD is vendored for tests and deploys.
VM_API_DIR ?= ../vm-api_feature-kubevirt-provider

CONTROLLER_TOOLS_VERSION ?= v0.21.0
GOLANGCI_LINT_VERSION    ?= v2.6.2
ENVTEST_K8S_VERSION      ?= 1.34.1
CONTROLLER_GEN := $(TOOLS_BIN)/controller-gen
SETUP_ENVTEST  := $(TOOLS_BIN)/setup-envtest
GOLANGCI_LINT  := $(TOOLS_BIN)/golangci-lint

IMG ?= localhost/vm-api-provider-kubevirt:dev
CONTAINER_TOOL ?= $(shell command -v podman 2>/dev/null || command -v docker)
PROFILE ?= local-arm64
# kind v0.33 or newer; the VM API checkout pins one.
KIND ?= $(firstword $(wildcard $(VM_API_DIR)/hack/tools/bin/$(GOHOSTOS)_$(GOHOSTARCH)/kind) kind)

help: ## Display this help
	@awk 'BEGIN {FS = ":.*##"; printf "\nUsage:\n  make \033[36m<target>\033[0m\n"} /^[a-zA-Z0-9_-]+:.*?##/ { printf "  \033[36m%-16s\033[0m %s\n", $$1, $$2 } ' $(MAKEFILE_LIST)

$(CONTROLLER_GEN):
	GOBIN=$(TOOLS_BIN) go install sigs.k8s.io/controller-tools/cmd/controller-gen@$(CONTROLLER_TOOLS_VERSION)

$(SETUP_ENVTEST):
	GOBIN=$(TOOLS_BIN) go install sigs.k8s.io/controller-runtime/tools/setup-envtest@release-0.24

$(GOLANGCI_LINT):
	GOBIN=$(TOOLS_BIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

.PHONY: generate
generate: $(CONTROLLER_GEN) ## Generate deepcopy, CRD and RBAC; vendor the vm-api CRD
	$(CONTROLLER_GEN) object:headerFile=hack/boilerplate.go.txt paths=./api/...
	$(CONTROLLER_GEN) crd paths=./api/... output:crd:artifacts:config=config/crd/bases
	$(CONTROLLER_GEN) rbac:roleName=vm-api-provider-kubevirt paths=./controllers/... output:rbac:artifacts:config=config/rbac
	cp $(VM_API_DIR)/config/crd/bases/vm-api.io_virtualmachines.yaml config/crd/vm-api/

.PHONY: verify
verify: generate ## Verify generated files are up to date
	@git diff --exit-code -- api config || (echo "generated files are out of date; run make generate" && exit 1)

.PHONY: build
build: ## Build the manager
	go build -o bin/manager ./cmd/manager

.PHONY: lint
lint: $(GOLANGCI_LINT) ## Lint
	go vet ./...
	$(GOLANGCI_LINT) run ./...

.PHONY: test
test: $(SETUP_ENVTEST) ## Unit and envtest tests
	KUBEBUILDER_ASSETS="$$($(SETUP_ENVTEST) use $(ENVTEST_K8S_VERSION) --bin-dir $(TOOLS_BIN) -p path)" go test ./api/... ./controllers/... ./internal/... -count=1

IMAGE_ARCH ?= $(GOHOSTARCH)

.PHONY: image-build
image-build: ## Build the manager image for IMAGE_ARCH (default: the host's)
	CGO_ENABLED=0 GOOS=linux GOARCH=$(IMAGE_ARCH) go build -trimpath -o bin/manager-linux-$(IMAGE_ARCH) ./cmd/manager
	$(CONTAINER_TOOL) build --platform linux/$(IMAGE_ARCH) --build-arg TARGETARCH=$(IMAGE_ARCH) -t $(IMG) -f Dockerfile .

.PHONY: e2e-up
e2e-up: ## Create a kind cluster with KubeVirt, CDI, Multus and storage (PROFILE=full|local-arm64)
	PROFILE=$(PROFILE) IMG=$(IMG) KIND=$(KIND) hack/e2e/up.sh

.PHONY: e2e-reload
e2e-reload: image-build ## Rebuild the provider image and restart it in the e2e cluster
	IMG=$(IMG) KIND=$(KIND) hack/e2e/reload.sh

.PHONY: demo-record
demo-record: ## Record hack/demo.sh against the e2e cluster into docs/demo/ (needs asciinema, agg)
	mkdir -p docs/demo
	asciinema rec --overwrite --headless --window-size 120x34 --idle-time-limit 2 \
	  --title "VM API: KubeVirt provider" -c hack/demo.sh docs/demo/demo.cast
	agg --speed 1.5 --font-size 16 docs/demo/demo.cast docs/demo/demo.gif
	ffmpeg -y -loglevel error -i docs/demo/demo.gif -movflags faststart -pix_fmt yuv420p \
	  -vf "scale=trunc(iw/2)*2:trunc(ih/2)*2" docs/demo/demo.mp4

.PHONY: e2e-down
e2e-down: ## Delete the e2e kind cluster
	KIND=$(KIND) hack/e2e/down.sh

.PHONY: e2e
e2e: ## Run the e2e suite against the e2e cluster
	PROFILE=$(PROFILE) go test -tags e2e ./test/e2e/... -count=1 -timeout 120m -v
