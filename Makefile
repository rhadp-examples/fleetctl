.DEFAULT_GOAL := help

VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# fleetctl is apikit's CLI with the token prefix fleetctl: FLEETCTL_* and
# ~/.fleetctl hold only in a binary linked with these flags. Tests that build
# fleetctl use the same ones.
FLEETCTL_LDFLAGS = -X github.com/txsvc/apikit/internal/cli.TokenPrefix=fleetctl \
	-X github.com/txsvc/apikit/internal/cli.Version=$(VERSION) \
	-X github.com/txsvc/apikit/internal/cli.Build=$(COMMIT)

# fleetd reports these on /version.
FLEETD_LDFLAGS = -X github.com/txsvc/apikit.Version=$(VERSION) \
	-X github.com/txsvc/apikit.Commit=$(COMMIT) \
	-X github.com/txsvc/apikit.BuildTime=$(BUILD_TIME)

.PHONY: help
help: ## Show this help
	@grep -hE '^[a-zA-Z0-9_-]+:.*##' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*##"}; {printf "  %-14s %s\n", $$1, $$2}'

.PHONY: build
build: ## Build bin/fleetd and bin/fleetctl, and the device programs under target/release
	go build -ldflags "$(FLEETD_LDFLAGS)" -o bin/fleetd ./cmd/fleetd
	go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl
	cargo build --workspace --release

# The fleet service's image: `make images NAMESPACE=<namespace>` builds it
# with CONTAINER_TOOL for PLATFORM, the platform of the cluster's nodes, pushes
# it to IMAGE and prints IMAGE as the last line of stdout; everything the tool
# prints goes to stderr.
REGISTRY       ?= quay.io
TAG            ?= $(COMMIT)
CONTAINER_TOOL ?= podman
PLATFORM       ?= linux/amd64
IMAGE           = $(REGISTRY)/$(NAMESPACE)/fleetd:$(TAG)

.PHONY: images
images: ## Build the fleet service's image and push it to REGISTRY/NAMESPACE (NAMESPACE=... required)
	$(if $(strip $(NAMESPACE)),,$(error NAMESPACE is not set: make images NAMESPACE=<namespace> pushes to $(REGISTRY)/<namespace>/fleetd:$(TAG)))
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f deploy/Containerfile \
		--build-arg "FLEETD_LDFLAGS=$(FLEETD_LDFLAGS)" \
		--build-arg "FLEETCTL_LDFLAGS=$(FLEETCTL_LDFLAGS)" \
		-t $(IMAGE) . >&2
	$(CONTAINER_TOOL) push $(IMAGE) >&2
	@echo $(IMAGE)

# The checks that need a cluster: they apply deploy/openshift/overlays/e2e to
# the empty namespace FLEETD_E2E_NAMESPACE of the cluster `oc` is logged in
# to, with the image FLEETD_E2E_IMAGE that `make images` pushed, and delete
# what they applied afterwards. `make check` skips them.
.PHONY: e2e-openshift
e2e-openshift: ## Run the OpenShift checks in FLEETD_E2E_NAMESPACE (FLEETD_E2E_IMAGE=... too)
	$(if $(strip $(FLEETD_E2E_NAMESPACE)),,$(error FLEETD_E2E_NAMESPACE is not set: make e2e-openshift FLEETD_E2E_NAMESPACE=<empty namespace> FLEETD_E2E_IMAGE=<image>))
	go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl
	FLEETD_E2E_NAMESPACE=$(FLEETD_E2E_NAMESPACE) FLEETD_E2E_FLEETCTL=$(CURDIR)/bin/fleetctl \
		go test ./test/e2e/ -count=1 -v -timeout 30m

.PHONY: check
check: fmt-check vet test rust-fmt-check rust-clippy rust-test ## Check formatting, lint and run every test, Go then Rust

.PHONY: fmt-check
fmt-check: ## Fail when gofmt would change a file
	@files="$$(gofmt -l .)"; \
	if [ -n "$$files" ]; then echo "gofmt would change these files:"; echo "$$files"; exit 1; fi

.PHONY: vet
vet: ## go vet ./...
	go vet ./...

.PHONY: test
test: ## Run every test
	go test ./... -count=1

# The Rust workspace's part of `make check`, each a target of its own so that
# it can be run alone.
.PHONY: rust-fmt-check
rust-fmt-check: ## Fail when cargo fmt would change a file
	cargo fmt --all --check

.PHONY: rust-clippy
rust-clippy: ## cargo clippy on every crate and target, warnings as errors
	cargo clippy --workspace --all-targets -- -D warnings

.PHONY: rust-test
rust-test: ## Run every Rust test
	cargo test --workspace

# The state directory of the local fleet service: database, admin token, CA,
# server certificate, process ids and logs.
STATE_DIR ?= .fleetd

.PHONY: cloud-up
cloud-up: ## Start the fleet service locally behind the TLS proxy (first run: ADMIN_EMAIL=...)
	@$(MAKE) --no-print-directory build >&2
	@bin/fleetd local up --state-dir $(STATE_DIR)

.PHONY: cloud-down
cloud-down: ## Stop the local fleet service and its TLS proxy, keeping the state directory
	@test -x bin/fleetd || $(MAKE) --no-print-directory build >&2
	@bin/fleetd local down --state-dir $(STATE_DIR)
