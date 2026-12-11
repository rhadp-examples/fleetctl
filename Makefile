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
	@grep -hE '^[a-zA-Z_-]+:.*##' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*##"}; {printf "  %-12s %s\n", $$1, $$2}'

.PHONY: build
build: ## Build bin/fleetd and bin/fleetctl
	go build -ldflags "$(FLEETD_LDFLAGS)" -o bin/fleetd ./cmd/fleetd
	go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl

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

.PHONY: check
check: fmt-check vet test ## Check formatting, vet and run every test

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
