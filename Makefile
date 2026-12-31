.PHONY: generate generate.proto build build.analyzer build.e2e e2e e2e.container e2e.vm e2e.container.clean run run.analyzer container.run container.stop help tidy tidy-check clean lint format check-format check-generate validate-all image image.analyzer setup-opa-policies clean-opa-policies build-filler-image build.nbd-orchestrator build-inspection-helper-iso test test.fuzz build-local run-local stop-local

PODMAN ?= podman
PLANNER_AGENT_GIT_COMMIT ?= $(shell git rev-list -1 HEAD --abbrev-commit)
APPLIANCE_VERSION ?= DEV

# OPA Policies
OPA_POLICIES_FOLDER ?= $(CURDIR)/policies
FORKLIFT_POLICIES_TMP_DIR ?= /tmp/forklift-policies

AGENT_APPLIANCE_RULES ?= $(CURDIR)/agent/appliance-rules.json

BINARY_NAME=agent
BINARY_PATH=bin/$(BINARY_NAME)
MAIN_PATH=./agent/main.go
ANALYZER_BINARY_PATH ?= bin/rvtools-analyzer
ANALYZER_DATA_FOLDER ?= $(CURDIR)/analyzer/data
ANALYZER_GIT_COMMIT ?= $(PLANNER_AGENT_GIT_COMMIT)
ANALYZER_VERSION ?= $(APPLIANCE_VERSION)
ANALYZER_IMAGE_NAME ?= rvtools-analyzer
ANALYZER_IMAGE_TAG ?= latest

IMAGE_NAME ?= assisted-migration-agent
IMAGE_TAG ?= latest
MIN_UPGRADE_VERSION ?=
AGENT_UI_IMAGE ?= quay.io/redhat-user-workloads/assisted-migration-tenant/migration-planner-agent-ui
ifeq ($(origin AGENT_UI_IMAGE_TAG),undefined)
include build-config/ui-image
endif
OFFLINE_ANALYZER_UI_IMAGE ?= quay.io/redhat-user-workloads/assisted-migration-tenant/oma-rvtool-offline-analyzer-ui
ifeq ($(origin OFFLINE_ANALYZER_UI_IMAGE_TAG),undefined)
OFFLINE_ANALYZER_UI_IMAGE_TAG := $(shell sed -n 's/^OFFLINE_ANALYZER_UI_IMAGE_TAG=//p' build-config/ui-image)
endif

GOBASE=$(shell pwd)
GOBIN=$(GOBASE)/bin
GO_BUILD_FLAGS := ${GO_BUILD_FLAGS}

.EXPORT_ALL_VARIABLES:

help:
	@echo "Targets:"
	@echo "    build:           build the agent binary"
	@echo "    build.analyzer:  build the RVTools Analyzer binary"
	@echo "    image.analyzer:  build the RVTools Analyzer container image"
	@echo "    build.e2e:       build the e2e test binary (v1 API)"
	@echo "    e2e:             run e2e tests (default: container mode, v1 API)"
	@echo "    e2e.container:   run e2e tests in container mode (Podman, v1 API)"
	@echo "    e2e.vm:          run e2e tests in VM mode (externally managed infra, v1 API)"
	@echo "    e2e.container.clean: remove all e2e test containers and volumes"
	@echo "    image:           build container image"
	@echo "    run.image:       run container image locally (requires AGENT_ID and SOURCE_ID)"
	@echo "    run.container:   run container with persistent volume (requires AGENT_ID and SOURCE_ID)"
	@echo "    run:             run the agent locally"
	@echo "    run.analyzer:    run the RVTools Analyzer locally"
	@echo "    run.ui:          start React dev server"
	@echo "    clean:           clean up binaries and tools"
	@echo "    generate:        "
	@echo "    generate.proto:  "
	@echo "    check-generate:  "
	@echo "    validate-all:    run all validations (lint, format check, tidy check)"
	@echo "    lint:            run golangci-lint"
	@echo "    format:          format Go code using gofmt and goimports"
	@echo "    check-format:    check that formatting does not introduce changes"
	@echo "    tidy:            tidy go mod"
	@echo "    tidy-check:      check that go.mod and go.sum are tidy"
	@echo "    test:            run all tests with coverage (profile + HTML in coverage/)"
	@echo "    test.unit:       run unit tests with coverage, without timed fuzzing"
	@echo "    test.fuzz:       run fuzz tests (default 30s, override with FUZZ_TIME=1m)"
	@echo "    setup-opa-policies: download OPA policies from Forklift project"
	@echo "    clean-opa-policies: clean OPA policies directory"
	@echo "    build-filler-image: build Alpine filler image for forecaster (requires qemu-img, guestfish)"
	@echo "    build-inspection-helper-iso: build the deep-inspection helper ISO (root, dnf; see the script)"

# Build the application
UI_GIT_COMMIT ?= unknown
build:
	@echo "Building $(BINARY_NAME)..."
	go build -ldflags="-X main.gitCommit=${PLANNER_AGENT_GIT_COMMIT} -X main.version=${APPLIANCE_VERSION} -X main.uiGitCommit=${UI_GIT_COMMIT}" -o $(BINARY_PATH) $(MAIN_PATH)
	@echo "Build complete: $(BINARY_PATH)"

build.analyzer:
	@echo "Building RVTools Analyzer..."
	go build $(GO_BUILD_FLAGS) -ldflags="-X main.gitCommit=${ANALYZER_GIT_COMMIT} -X main.version=${ANALYZER_VERSION}" -o $(ANALYZER_BINARY_PATH) ./analyzer/main.go
	@echo "Build complete: $(ANALYZER_BINARY_PATH)"

build.e2e:
	@echo "Building e2e binary..."
	go build -tags "exclude_graphdriver_btrfs containers_image_openpgp" -o bin/e2e ./test/e2e-v2
	@echo "Build complete: bin/e2e"

E2E_AGENT_IMAGE ?= $(IMAGE_NAME):$(IMAGE_TAG)
E2E_BACKEND_IMAGE ?= quay.io/kubev2v/migration-planner-api:latest
E2E_ISO_PATH ?= $(CURDIR)
E2E_INFRA_MODE ?= container

e2e: build.e2e
	@echo "🧪 Running e2e tests (infra-mode=$(E2E_INFRA_MODE))..."
	./bin/e2e -infra-mode=$(E2E_INFRA_MODE) -agent-image=$(E2E_AGENT_IMAGE) -backend-image=$(E2E_BACKEND_IMAGE) --ginkgo.v -iso-path=$(E2E_ISO_PATH)

e2e.container: build.e2e e2e.container.clean
	touch $(E2E_ISO_PATH)/rhcos-live-iso.x86_64.iso # In container mode, generating iso is not test for now
	@echo "🧪 Running e2e tests (container mode)..."
	./bin/e2e -infra-mode=container -agent-image=$(E2E_AGENT_IMAGE) -backend-image=$(E2E_BACKEND_IMAGE) --ginkgo.v -iso-path=$(E2E_ISO_PATH)

e2e.vm: build.e2e
	@echo "🧪 Running e2e tests (VM mode)..."
	./bin/e2e -infra-mode=vm --ginkgo.v

e2e.container.clean:
	$(PODMAN) rm --force test-planner || true
	$(PODMAN) rm --force test-planner-db || true
	$(PODMAN) rm --force test-planner-agent || true
	$(PODMAN) rm --force test-vcsim || true
	$(PODMAN) volume rm --force test-agent-data || true

# Build container image
image:
	@echo "📦 Building container image $(IMAGE_NAME):$(IMAGE_TAG)..."
	@echo "   Using UI image: $(AGENT_UI_IMAGE):$(AGENT_UI_IMAGE_TAG)"
	$(PODMAN) build \
		--build-arg-file build-config/ui-image \
		--build-arg-file build-config/min-upgrade-version \
		--build-arg PLANNER_AGENT_GIT_COMMIT=$(PLANNER_AGENT_GIT_COMMIT) \
		--build-arg APPLIANCE_VERSION=$(APPLIANCE_VERSION) \
		$(if $(MIN_UPGRADE_VERSION),--build-arg MIN_UPGRADE_VERSION=$(MIN_UPGRADE_VERSION)) \
		--build-arg AGENT_UI_IMAGE=$(AGENT_UI_IMAGE) \
		--build-arg AGENT_UI_IMAGE_TAG=$(AGENT_UI_IMAGE_TAG) \
		-t $(IMAGE_NAME):$(IMAGE_TAG) \
		-f agent/Containerfile .
	@echo "✅ Image built: $(IMAGE_NAME):$(IMAGE_TAG)"

image.analyzer:
	@echo "Building RVTools Analyzer image $(ANALYZER_IMAGE_NAME):$(ANALYZER_IMAGE_TAG)..."
	@echo "   Using UI image: $(OFFLINE_ANALYZER_UI_IMAGE):$(OFFLINE_ANALYZER_UI_IMAGE_TAG)"
	$(PODMAN) build \
		--build-arg-file build-config/ui-image \
		--build-arg ANALYZER_GIT_COMMIT=$(ANALYZER_GIT_COMMIT) \
		--build-arg ANALYZER_VERSION=$(ANALYZER_VERSION) \
		--build-arg OFFLINE_ANALYZER_UI_IMAGE=$(OFFLINE_ANALYZER_UI_IMAGE) \
		--build-arg OFFLINE_ANALYZER_UI_IMAGE_TAG=$(OFFLINE_ANALYZER_UI_IMAGE_TAG) \
		-t $(ANALYZER_IMAGE_NAME):$(ANALYZER_IMAGE_TAG) \
		-f analyzer/Containerfile .

# Run container image locally
# Usage: make run.image AGENT_ID=<uuid> SOURCE_ID=<uuid>
# Example: make run.image AGENT_ID=550e8400-e29b-41d4-a716-446655440000 SOURCE_ID=6ba7b810-9dad-11d1-80b4-00c04fd430c8
AGENT_ID ?= `uuidgen`
SOURCE_ID ?= `uuidgen`
CONTAINER_NAME ?= migration-planner-agent
AGENT_VOLUME_NAME ?= agent-data
run.container:
	@if [ -z "$(AGENT_ID)" ] || [ -z "$(SOURCE_ID)" ]; then \
		echo "Error: AGENT_ID and SOURCE_ID are required"; \
		echo "Usage: make run.container AGENT_ID=<uuid> SOURCE_ID=<uuid>"; \
		exit 1; \
	fi
	@echo "Stopping existing container if running..."
	@$(PODMAN) stop $(CONTAINER_NAME) 2>/dev/null || true
	@$(PODMAN) rm $(CONTAINER_NAME) 2>/dev/null || true
	@echo "Creating volume $(AGENT_VOLUME_NAME) if not exists..."
	@$(PODMAN) volume create $(AGENT_VOLUME_NAME) 2>/dev/null || true
	@echo "Starting container $(CONTAINER_NAME) with volume..."
	@echo "   Image: $(IMAGE_NAME):$(IMAGE_TAG)"
	@echo "   Agent ID: $(AGENT_ID)"
	@echo "   Source ID: $(SOURCE_ID)"
	@echo "   Volume: $(AGENT_VOLUME_NAME) -> /var/lib/agent"
	@echo "   UI available at: https://localhost:8000"
	$(PODMAN) run -d \
		--name $(CONTAINER_NAME) \
		-p 8000:8000 \
		-v $(AGENT_VOLUME_NAME):/var/lib/agent \
        -e AGENT_SERVER_MODE=prod \
        -e AGENT_OPA_POLICIES_FOLDER=/app/policies \
        -e AGENT_APPLIANCE_RULES=/app/appliance-rules.json \
        -e AGENT_DATA_FOLDER=/var/lib/agent \
        -e AGENT_SERVER_STATICS_FOLDER=/app/static \
        -e AGENT_LEGACY_STATUS_ENABLED=true \
		$(IMAGE_NAME):$(IMAGE_TAG) \
		run \
		--agent-id $(AGENT_ID) \
		--source-id $(SOURCE_ID) \
		--server-mode prod \
		--server-statics-folder /app/static \
		--data-folder /var/lib/agent \
		--console-url http://localhost:7443
	@echo "Container started. View logs with: podman logs -f $(CONTAINER_NAME)"

stop.container:
	$(PODMAN) rm --force $(CONTAINER_NAME)

clean:
	@echo "🗑️ Removing $(BINARY_PATH)..."
	- rm -f $(BINARY_PATH)
	@echo "✅ Clean complete."

run:
	AGENT_APPLIANCE_RULES="$(AGENT_APPLIANCE_RULES)" $(BINARY_PATH) run \
		--opa-policies-folder $(OPA_POLICIES_FOLDER) --agent-id $(AGENT_ID) --source-id $(SOURCE_ID) --data-folder $(CURDIR)

run.analyzer: build.analyzer
	@mkdir -p "$(ANALYZER_DATA_FOLDER)"
	$(ANALYZER_BINARY_PATH) run --opa-policies-folder $(OPA_POLICIES_FOLDER) --data-folder $(ANALYZER_DATA_FOLDER)

AGENT_LOCAL_DATA_DIR ?= $(CURDIR)/.local-data

build-local:
	@$(MAKE) build
	@if [ ! -d "$(OPA_POLICIES_FOLDER)" ] || [ -z "$$(find "$(OPA_POLICIES_FOLDER)" -name '*.rego' 2>/dev/null)" ]; then \
		echo "📥 Setting up OPA policies..."; \
		$(MAKE) setup-opa-policies; \
	fi

run-local: build-local
	@mkdir -p "$(AGENT_LOCAL_DATA_DIR)"
	AGENT_APPLIANCE_RULES="$(AGENT_APPLIANCE_RULES)" $(BINARY_PATH) run --opa-policies-folder "$(OPA_POLICIES_FOLDER)" \
		--agent-id "$(AGENT_ID)" --source-id "$(SOURCE_ID)" \
		--data-folder "$(AGENT_LOCAL_DATA_DIR)" --console-url http://localhost:7443

run.ui:
	cd $(CURDIR)/ui && npm run start

generate:
	@echo "Generating code..."
	go generate ./...
	@$(MAKE) format
	@echo "Code generation complete."

tidy:
	@echo "🧹 Tidying go modules..."
	git ls-files go.mod '**/*go.mod' -z | xargs -0 -I{} bash -xc 'cd $$(dirname {}) && go mod tidy'
	@echo "✅ Go modules tidied successfully."

# Check that go mod tidy does not introduce changes
tidy-check: tidy
	@echo "🔍 Checking if go.mod and go.sum are tidy..."
	@git diff --quiet go.mod go.sum || (echo "❌ Detected uncommitted changes after tidy. Run 'make tidy' and commit the result." && git diff go.mod go.sum && exit 1)
	@echo "✅ go.mod and go.sum are tidy."

##################### "make lint" support start ##########################
GOLANGCI_LINT_VERSION := v2.14.0
GOLANGCI_LINT := $(GOBIN)/golangci-lint

# Reinstall when either the linter version or its build toolchain differs.
# go install with @version otherwise selects the linter module's Go toolchain,
# which can be older than the Go version targeted by this project.
.PHONY: check-golangci-lint-version
check-golangci-lint-version:
	@if [ -f '$(GOLANGCI_LINT)' ]; then \
		version=$$('$(GOLANGCI_LINT)' version 2>/dev/null); \
		installed=$$(echo "$$version" | sed -n 's/.*version \([0-9.]*\).*/\1/p' | head -1); \
		installed_go=$$(echo "$$version" | sed -n 's/.*built with \(go[^ ]*\).*/\1/p' | head -1); \
		required=$$(echo '$(GOLANGCI_LINT_VERSION)' | sed 's/^v//'); \
		required_go=$$(go env GOVERSION) || exit 1; \
		if [ "$$installed" != "$$required" ] || [ "$$installed_go" != "$$required_go" ]; then \
			echo "🔍 Re-installing golangci-lint: require $(GOLANGCI_LINT_VERSION) built with $$required_go; found $$installed built with $$installed_go"; \
			rm -f '$(GOLANGCI_LINT)'; \
		fi; \
	fi

# Download golangci-lint if not present
$(GOLANGCI_LINT):
	@echo "📦 Installing golangci-lint $(GOLANGCI_LINT_VERSION)..."
	@mkdir -p $(GOBIN)
	@GOTOOLCHAIN=$$(go env GOVERSION) GOBIN=$(GOBIN) go install github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)
	@echo "✅ 'golangci-lint' installed successfully."

# Run linter
lint: check-golangci-lint-version $(GOLANGCI_LINT)
	@echo "🔍 Running golangci-lint..."
	@$(GOLANGCI_LINT) run --timeout=5m
	@echo "✅ Lint passed successfully!"
##################### "make lint" support end   ##########################

##################### "make format" support start ##########################
GOIMPORTS := $(GOBIN)/goimports

# Install goimports if not already available
$(GOIMPORTS):
	@echo "📦 Installing goimports..."
	@mkdir -p $(GOBIN)
	@go install golang.org/x/tools/cmd/goimports@latest
	@echo "✅ 'goimports' installed successfully."

# Format Go code using gofmt and goimports
format: $(GOIMPORTS)
	@echo "🧹 Formatting Go code..."
	@gofmt -s -w .
	@$(GOIMPORTS) -local github.com/kubev2v/assisted-migration-agent -w .
	@echo "✅ Format complete."

# Check that formatting does not introduce changes
check-format: format
	@echo "🔍 Checking if formatting is up to date..."
	@git diff --quiet || (echo "❌ Detected uncommitted changes after format. Run 'make format' and commit the result." && git status && exit 1)
	@echo "✅ All formatted files are up to date."
##################### "make format" support end   ##########################

# Check if generate changes the repo
check-generate: generate
	@echo "🔍 Checking if generated files are up to date..."
	@git diff --quiet || (echo "❌ Detected uncommitted changes after generate. Run 'make generate' and commit the result." && git status && exit 1)
	@echo "✅ All generated files are up to date."

validate-all: lint check-format tidy-check check-generate

##################### tests support start ##########################
GINKGO := $(GOBIN)/ginkgo
UNIT_TEST_PACKAGES := ./...
UNIT_TEST_GINKGO_OPTIONS ?= 
VCSIM_CONTAINER_NAME := vcsim-test
VCSIM_PORT := 8989
VCSIM_IMAGE := vmware/vcsim:latest


# Install ginkgo if not already available
$(GINKGO):
	@echo "📦 Installing ginkgo..."
	@go install -v github.com/onsi/ginkgo/v2/ginkgo@v2.27.2
	@echo "✅ 'ginkgo' installed successfully."

FUZZ_TIME ?= 30s

COVERAGE_DIR := $(CURDIR)/coverage
COVERAGE_PROFILE := $(COVERAGE_DIR)/coverage.out
COVERAGE_HTML := $(COVERAGE_DIR)/coverage.html

.PHONY: test test.unit test.fuzz vcsim
test: test.fuzz test.unit

# Run unit tests using ginkgo with coverage
test.unit: $(GINKGO) vcsim
	@echo "🧪 Running Unit tests..."
	@mkdir -p $(COVERAGE_DIR)
	@$(GINKGO) -v --show-node-events --coverprofile=coverage.out --output-dir=$(COVERAGE_DIR) $(UNIT_TEST_GINKGO_OPTIONS) $(UNIT_TEST_PACKAGES)
	@echo "✅ All Unit tests passed successfully."
	@go tool cover -func=$(COVERAGE_PROFILE) | tail -1
	@go tool cover -html=$(COVERAGE_PROFILE) -o $(COVERAGE_HTML)
	@echo "📊 Coverage report: $(COVERAGE_HTML)"

test.fuzz:
	@echo "🧪 Running fuzz tests ($(FUZZ_TIME) each)..."
	@echo "  → FuzzParse"
	@go test -race ./pkg/filter/ -fuzz='^FuzzParse$$' -fuzztime=$(FUZZ_TIME)
	@echo "  → FuzzParseSecurityProperties"
	@go test -race ./pkg/filter/ -fuzz='^FuzzParseSecurityProperties$$' -fuzztime=$(FUZZ_TIME)
	@echo "  → FuzzIdentifierWhitelist"
	@go test -race ./pkg/filter/ -fuzz='^FuzzIdentifierWhitelist$$' -fuzztime=$(FUZZ_TIME)
	@echo "  → FuzzPool2"
	@go test -race ./pkg/work/ -fuzz='^FuzzPool2$$' -fuzztime=$(FUZZ_TIME)
	@echo "✅ All fuzz tests passed."

# Start vcsim container for testing
vcsim:
	@echo "🛑 Stopping vcsim container..."
	@$(PODMAN) stop $(VCSIM_CONTAINER_NAME) 2>/dev/null || true
	@$(PODMAN) rm $(VCSIM_CONTAINER_NAME) 2>/dev/null || true
	@echo "✅ vcsim stopped"

	@echo "🚀 Starting vcsim container using $(PODMAN)..."
	@$(PODMAN) run -d --name $(VCSIM_CONTAINER_NAME) --rm -p $(VCSIM_PORT):$(VCSIM_PORT) \
		$(VCSIM_IMAGE) -l :$(VCSIM_PORT) -dc 1 -cluster 1 -ds 1 -host 1 -vm 3

##################### OPA Policies support start ##########################
setup-opa-policies:
	@echo "Setting up OPA policies for local development..."
	@mkdir -p $(OPA_POLICIES_FOLDER)
	@if [ -z "$$(find $(OPA_POLICIES_FOLDER) -name '*.rego' 2>/dev/null)" ]; then \
		echo "Downloading policies from Forklift GitHub repository..."; \
		mkdir -p $(FORKLIFT_POLICIES_TMP_DIR); \
		curl -L https://github.com/kubev2v/forklift/archive/main.tar.gz \
			| tar -xz -C $(FORKLIFT_POLICIES_TMP_DIR) --strip-components=1; \
		if [ -d "$(FORKLIFT_POLICIES_TMP_DIR)/validation/policies/io/konveyor/forklift/vmware" ]; then \
			find $(FORKLIFT_POLICIES_TMP_DIR)/validation/policies/io/konveyor/forklift/vmware \
				-name "*.rego" ! -name "*_test.rego" -exec cp {} $(OPA_POLICIES_FOLDER)/ \; ; \
			echo "Successfully downloaded VMware policies"; \
		else \
			echo "Failed to download policies from GitHub"; \
			exit 1; \
		fi; \
		rm -rf $(FORKLIFT_POLICIES_TMP_DIR); \
	fi
	@echo "OPA policies ready in $(OPA_POLICIES_FOLDER)"
	@echo "Found $$(find $(OPA_POLICIES_FOLDER) -name '*.rego' | wc -l) .rego files"

clean-opa-policies:
	@echo "Cleaning OPA policies..."
	@rm -rf $(OPA_POLICIES_FOLDER)
	@echo "OPA policies cleaned."
##################### OPA Policies support end   ##########################

##################### Forecaster filler image start ########################
FILLER_ASSETS_DIR ?= $(CURDIR)/pkg/vmware/assets

build-filler-image:
	@echo "Building Alpine filler image for forecaster..."
	@FILLER_OUTPUT_DIR="$(FILLER_ASSETS_DIR)" bash scripts/build-filler-image.sh
	@echo "Filler image ready in $(FILLER_ASSETS_DIR)"
##################### Forecaster filler image end   ########################

##################### Inspection helper ISO start ##########################
NBD_ORCHESTRATOR_PATH ?= $(CURDIR)/bin/nbd-orchestrator

# Guest service of the inspection helper, pinned by the go.mod tool directive
build.nbd-orchestrator:
	CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags "-s -w" -o $(NBD_ORCHESTRATOR_PATH) github.com/kubev2v/forklift/cmd/nbd-orchestrator

build-inspection-helper-iso: build.nbd-orchestrator
	NBD_ORCHESTRATOR=$(NBD_ORCHESTRATOR_PATH) HELPER_OUTPUT_DIR="$(FILLER_ASSETS_DIR)" bash scripts/build-inspection-helper-iso.sh
##################### Inspection helper ISO end   ##########################

################################################################################
# Emoji Legend for Makefile Targets
#
# Action Type        | Emoji | Description
# -------------------|--------|------------------------------------------------
# Install tool        📦     Installing a dependency or binary
# Running task        ⚙️     Executing tasks like generate, build, etc.
# Linting/validation  🔍     Checking format, lint, static analysis, etc.
# Formatting          🧹     Formatting source code
# Success/complete    ✅     Task completed successfully
# Failure/alert       ❌     An error or failure occurred
# Teardown/cleanup    🗑️     Stopping, removing, or cleaning up resources
################################################################################
