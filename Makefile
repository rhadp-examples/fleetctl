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
build: ## Build bin/fleetd, bin/fleetctl and bin/devkit, and the device programs under target/release; install fleetctl in GOBIN too
	go build -ldflags "$(FLEETD_LDFLAGS)" -o bin/fleetd ./cmd/fleetd
	go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl
	go install -ldflags "$(FLEETCTL_LDFLAGS)" ./cmd/fleetctl
	go build -o bin/devkit ./cmd/devkit
	cargo build --workspace --release

# The fleet service's image: `make images [NAMESPACE=<namespace>]` builds it
# with CONTAINER_TOOL for PLATFORM, the platform of the cluster's nodes, tagged
# as IMAGE and as LATEST_IMAGE, pushes IMAGE and then LATEST_IMAGE, so that
# latest moves only once the revision is in the registry, and prints IMAGE as
# the last line of stdout; everything the tool prints goes to stderr. With
# TAG=latest the two are one, pushed once.
REGISTRY       ?= ghcr.io
NAMESPACE      ?= rhadp-examples
TAG            ?= $(COMMIT)
CONTAINER_TOOL ?= podman
PLATFORM       ?= linux/arm64
IMAGE           = $(REGISTRY)/$(NAMESPACE)/fleetd:$(TAG)
LATEST_IMAGE    = $(REGISTRY)/$(NAMESPACE)/fleetd:latest

.PHONY: images
images: ## Build the fleet service's image and push it to REGISTRY/NAMESPACE as TAG and latest (default ghcr.io/rhadp-examples)
	$(if $(strip $(NAMESPACE)),,$(error NAMESPACE is not set: make images NAMESPACE=<namespace> pushes to $(REGISTRY)/<namespace>/fleetd:$(TAG)))
	$(CONTAINER_TOOL) build --platform $(PLATFORM) -f deploy/Containerfile \
		--build-arg "FLEETD_LDFLAGS=$(FLEETD_LDFLAGS)" \
		--build-arg "FLEETCTL_LDFLAGS=$(FLEETCTL_LDFLAGS)" \
		-t $(IMAGE) -t $(LATEST_IMAGE) . >&2
	$(CONTAINER_TOOL) push $(IMAGE) >&2
	$(if $(filter-out $(IMAGE),$(LATEST_IMAGE)),$(CONTAINER_TOOL) push $(LATEST_IMAGE) >&2)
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

# Whether the host of a device image records metrics: HOST_METRICS=on gives it
# Performance Co-Pilot, recording from boot, and off, the default, none of it.
# The variable reaches devkit only when it was given, so that devkit takes off
# when it was not and refuses any value but on or off, an empty one too, with
# `devkit: invalid-host-metrics: ...` and exit code 2 before anything is built.
HOST_METRICS_FLAG = $(if $(filter undefined,$(origin HOST_METRICS)),,--host-metrics "$(HOST_METRICS)")

# The device image: `make image DEVICE_TYPE=<type> [HOST_METRICS=on|off]`
# builds the device programs for Linux in a container and, from
# device/manifests/device.aib.yml, the bootc image of that device type, with
# Podman as the only tool installed. With HOST_METRICS=on devkit adds
# device/manifests/host-metrics.aib.yml to the host's content and builds from
# the manifest that results. It prints the image's path,
# images/<type>-<arch>.qcow2, as the last line of stdout; everything the build
# prints goes to stderr. devkit refuses a DEVICE_TYPE that is missing or not a
# name of the catalog.
.PHONY: image
image: ## Build the device image images/DEVICE_TYPE-<arch>.qcow2 (DEVICE_TYPE=... required; HOST_METRICS=on|off, default off)
	@go build -o bin/devkit ./cmd/devkit >&2
	@bin/devkit image --device-type "$(DEVICE_TYPE)" $(HOST_METRICS_FLAG)

# The images a release names: `make device-images DEVICE_TYPE=<type>
# VERSION=<version> [NAMESPACE=<namespace>] [HOST_METRICS=on|off]` builds the OS
# image of that device type as a bootc container image, its host recording
# metrics with HOST_METRICS=on as `make image` builds it, and the image of
# ticker, pushes them to
# REGISTRY/NAMESPACE as <type>-os:<version> and ticker:<version> with the
# login Podman holds, and prints their repositories and digests as one JSON
# object, the only thing on stdout. VERSION has a value of its own above, for
# the programs' builds, so it counts here only when the caller gave it, on
# the command line or in the environment, with `make -e` too: its origin is
# then `command line`, `environment` or `environment override`, and the
# check takes the first word of each.
.PHONY: device-images
device-images: ## Build and push the OS image of DEVICE_TYPE and ticker's (DEVICE_TYPE=... VERSION=... required; NAMESPACE default rhadp-examples; HOST_METRICS=on|off, default off)
	$(if $(and $(filter command environment,$(origin VERSION)),$(strip $(VERSION))),,$(error VERSION is not set: make device-images DEVICE_TYPE=<device type> VERSION=<version> NAMESPACE=<namespace> pushes to $(REGISTRY)/<namespace>/<device type>-os:<version>))
	$(if $(strip $(NAMESPACE)),,$(error NAMESPACE is not set: make device-images DEVICE_TYPE=<device type> VERSION=<version> NAMESPACE=<namespace> pushes to $(REGISTRY)/<namespace>/<device type>-os:<version>))
	@go build -o bin/devkit ./cmd/devkit >&2
	@bin/devkit device-images --device-type "$(DEVICE_TYPE)" --version "$(VERSION)" --namespace "$(NAMESPACE)" --registry "$(REGISTRY)" $(HOST_METRICS_FLAG)

# The device image built on OpenShift: `make devspace-image
# DEVICE_TYPE=<type> [HOST_METRICS=on|off]`, run in an OpenShift Dev Spaces
# workspace, builds the device programs and QM's images with Podman, pushes
# QM's images to REGISTRY/NAMESPACE, has the cluster's build service build
# the OS image and its disk with caib from a copy of the manifest that takes
# QM's images from there, labels the OS image with its device type and
# prints the images as one JSON object, the only thing on stdout. The images
# are tagged TAG, the short commit id unless set. It needs a login of caib
# (`caib login`) and of Podman to the registry (`podman login`); see
# docs/devspace-build.md.
.PHONY: devspace-image
devspace-image: ## From a DevSpace, build the device image of DEVICE_TYPE on the cluster with caib (DEVICE_TYPE=... required; NAMESPACE, TAG, HOST_METRICS)
	$(if $(strip $(NAMESPACE)),,$(error NAMESPACE is not set: make devspace-image DEVICE_TYPE=<device type> NAMESPACE=<namespace> pushes to $(REGISTRY)/<namespace>/fleet-device-<device type>:$(TAG)))
	@go build -o bin/devkit ./cmd/devkit >&2
	@bin/devkit devspace-image --device-type "$(DEVICE_TYPE)" --namespace "$(NAMESPACE)" --registry "$(REGISTRY)" --tag "$(TAG)" $(HOST_METRICS_FLAG)

# Devices on this machine: `make vm-up N=<count> DEVICE_TYPE=<type>` starts
# up to 8 devices in QEMU from the image `make image` built for that device
# type, against the fleet service `make cloud-up` started in STATE_DIR. Each
# device has its files under .vms/<index>/, the index counting from 1: its own
# copy of the image, its serial log, and the fleet service's URL, its CA
# certificate and a one-time enrollment token, which the built fleetctl
# creates with the caller's credential (FLEETCTL_API_KEY or fleetctl's
# configuration), which needs enrollments:write. devkit finds that fleetctl
# on PATH. It ends by printing the devices as `make vm-list` does.
.PHONY: vm-up
vm-up: ## Start N devices of DEVICE_TYPE in QEMU against the local fleet service (N=... DEVICE_TYPE=... required)
	@go build -o bin/devkit ./cmd/devkit >&2
	@go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl >&2
	@PATH="$(CURDIR)/bin:$$PATH" bin/devkit vm up --count "$(N)" --device-type "$(DEVICE_TYPE)" --state-dir "$(STATE_DIR)"

# `make vm-list` prints the devices under .vms/ as one JSON array, the only
# thing on stdout: each one's index, its DID once its serial log names it,
# whether it is Running or Stopped, its SSH port and the path of its serial
# log. Without devices it prints [].
.PHONY: vm-list
vm-list: ## Print the devices `make vm-up` started as JSON: index, DID, state, SSH port and serial log
	@go build -o bin/devkit ./cmd/devkit >&2
	@bin/devkit vm list

# `make vm-down` stops every device, with SIGKILL for one that has not ended
# 10 s after SIGTERM, and deletes .vms/ with every disk, serial log and seed.
# The images and the enrollment tokens stay. A .vms/ that holds no device it
# leaves as it is, unless it holds nothing, or nothing but its lock file.
.PHONY: vm-down
vm-down: ## Stop the devices `make vm-up` started and delete their disks, logs and seeds
	@go build -o bin/devkit ./cmd/devkit >&2
	@bin/devkit vm down

# The checks that build a device image and boot devices from it in QEMU: they
# need rootful Podman, QEMU and tens of minutes, up to the 90 the check gives
# a first build of the image, which the timeout leaves room for. HOST_METRICS,
# when given, reaches the checks as FLEETD_E2E_HOST_METRICS. `make check`
# skips them.
.PHONY: e2e-device
e2e-device: ## Build the image of DEVICE_TYPE and check devices booted from it (DEVICE_TYPE=... required; HOST_METRICS=on|off)
	$(if $(strip $(DEVICE_TYPE)),,$(error DEVICE_TYPE is not set: make e2e-device DEVICE_TYPE=<device type> builds its image and boots devices from it))
	$(MAKE) --no-print-directory build
	$(if $(filter undefined,$(origin HOST_METRICS)),,FLEETD_E2E_HOST_METRICS="$(HOST_METRICS)") FLEETD_E2E_DEVICE_TYPE="$(DEVICE_TYPE)" go test ./test/e2e/ -count=1 -v -timeout 120m

# `make check` runs the Go tests and the Rust checks at the same time, as two
# jobs of one more make: the Go tests in one, and in the other the Rust
# checks, one after the other. Each suite spends most of its time waiting for
# the programs it started, so together they take as long as the longer one.
# The lines the two print come mixed. It fails when either job fails.
.PHONY: check
check: fmt-check vet ## Check formatting, lint and run every test, the Go tests beside the Rust checks
	@$(MAKE) --no-print-directory -f $(firstword $(MAKEFILE_LIST)) -j2 test rust-checks

.PHONY: rust-checks
rust-checks:
	@$(MAKE) --no-print-directory -f $(firstword $(MAKEFILE_LIST)) rust-fmt-check
	@$(MAKE) --no-print-directory -f $(firstword $(MAKEFILE_LIST)) rust-clippy
	@$(MAKE) --no-print-directory -f $(firstword $(MAKEFILE_LIST)) rust-test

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

# `make clean` resets the local setup. It stops the devices of `make vm-up`
# when .vms/ exists and the fleet service of `make cloud-up` when STATE_DIR
# exists, and stops there when either fails, so that nothing that still runs
# loses its files. Then it deletes what the builds and the local runs leave
# in the working tree, CLEAN_PATHS and the release files of the README's
# walk-through, and removes from Podman the images whose names match
# CLEAN_IMAGES: the device image's parts, the images `make device-images`,
# `make devspace-image` and `make images` tagged for REGISTRY/NAMESPACE, and the image builder's
# image. Without a Podman that answers it leaves Podman as it is and says so
# on stderr. The registry and the cluster keep what was pushed to them.
CLEAN_PATHS  = .vms $(STATE_DIR) images device/build bin target
CLEAN_IMAGES = ^localhost/fleet-|^$(subst .,\.,$(REGISTRY)/$(NAMESPACE))/(fleetd|ticker|fleet-[^/:]+|[^/:]+-os):|^quay\.io/centos-sig-automotive/automotive-image-builder:

.PHONY: clean
clean: ## Stop the local devices and fleet service, delete their state, the builds and the images they made
	$(if $(strip $(STATE_DIR)),,$(error STATE_DIR is empty: make clean deletes the state directory it names))
	@if [ -d .vms ]; then { test -x bin/devkit || go build -o bin/devkit ./cmd/devkit; } >&2 && bin/devkit vm down; fi
	@if [ -d "$(STATE_DIR)" ]; then { test -x bin/fleetd || go build -o bin/fleetd ./cmd/fleetd; } >&2 && bin/fleetd local down --state-dir "$(STATE_DIR)"; fi
	rm -rf $(CLEAN_PATHS) release-*.json
	@if command -v podman >/dev/null 2>&1 && podman info >/dev/null 2>&1; then \
		refs="$$(podman images --format '{{.Repository}}:{{.Tag}}' | grep -E '$(CLEAN_IMAGES)' || true)"; \
		if [ -n "$$refs" ]; then echo "make clean: removing" $$refs >&2; podman rmi -f $$refs >&2; fi; \
	else \
		echo "make clean: no Podman answers, so its images are left as they are" >&2; \
	fi
