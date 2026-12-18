.DEFAULT_GOAL := help

VERSION    ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
COMMIT     ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo dev)
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)

# Fork of Jumstarter with some patches not yet on upstream
JUMPSTARTER_REPO ?= https://github.com/mickume/jumpstarter
JUMPSTARTER_VERSION ?= develop

# Custom jumpstarter drivers used for this demo
QEMU_EXPORTER_REPO=https://github.com/rhadp/qemu-exporter
QEMU_EXPORTER_VERSION=main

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

.PHONY: local-venv
local-venv: ## Create a local virtual environment with the required packages
	uv venv --clear venv
	source venv/bin/activate && \
	uv pip install "git+${JUMPSTARTER_REPO}@${JUMPSTARTER_VERSION}#subdirectory=python/packages/jumpstarter-all" \
	"git+${QEMU_EXPORTER_REPO}@${QEMU_EXPORTER_VERSION}#subdirectory=packages/rhas-driver-qemu" \
	"git+${QEMU_EXPORTER_REPO}@${QEMU_EXPORTER_VERSION}#subdirectory=packages/rhas-driver-opendal" \
	"git+${QEMU_EXPORTER_REPO}@${QEMU_EXPORTER_VERSION}#subdirectory=packages/rhas-driver-power"

.PHONY: build
build: ## Build bin/fleetd, bin/fleetctl and bin/fleetreg, and the device programs under target/release; install fleetctl in GOBIN too
	go build -ldflags "$(FLEETD_LDFLAGS)" -o bin/fleetd ./cmd/fleetd
	go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl
	go build -ldflags "-X main.version=$(VERSION)" -o bin/fleetreg ./cmd/fleetreg
	go install -ldflags "$(FLEETCTL_LDFLAGS)" ./cmd/fleetctl
	cargo build --workspace --release

# Where `make device-image` pushes: REGISTRY/NAMESPACE, tagged TAG. The
# Makefile builds no container image: GitHub Actions builds them from
# containers/ (docs/adr/31-build-the-container-images-in-github-actions-from-containers.md).
REGISTRY       ?= ghcr.io
NAMESPACE      ?= rhadp-examples
TAG            ?= $(COMMIT)

# The checks that need a cluster: they apply deploy/openshift/overlays/e2e to
# the empty namespace FLEETD_E2E_NAMESPACE of the cluster `oc` is logged in
# to, with the fleet service's image FLEETD_E2E_IMAGE, and delete
# what they applied afterwards. `make check` skips them. The registry front's
# image and the hosts of its two routes have defaults
# (ghcr.io/rhadp/fleetreg:latest, fleetreg-<namespace> and
# fleetreg-credential-<namespace> under the cluster's apps domain), which
# FLEETD_E2E_REGISTRY_IMAGE, FLEETD_E2E_REGISTRY_ROUTE_HOST and
# FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST replace.
E2E_REGISTRY_SETTINGS = \
	$(if $(strip $(FLEETD_E2E_REGISTRY_IMAGE)),FLEETD_E2E_REGISTRY_IMAGE=$(FLEETD_E2E_REGISTRY_IMAGE)) \
	$(if $(strip $(FLEETD_E2E_REGISTRY_ROUTE_HOST)),FLEETD_E2E_REGISTRY_ROUTE_HOST=$(FLEETD_E2E_REGISTRY_ROUTE_HOST)) \
	$(if $(strip $(FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST)),FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST=$(FLEETD_E2E_REGISTRY_CREDENTIAL_ROUTE_HOST))
.PHONY: e2e-openshift
e2e-openshift: ## Run the OpenShift checks in FLEETD_E2E_NAMESPACE (FLEETD_E2E_IMAGE=... too)
	$(if $(strip $(FLEETD_E2E_NAMESPACE)),,$(error FLEETD_E2E_NAMESPACE is not set: make e2e-openshift FLEETD_E2E_NAMESPACE=<empty namespace> FLEETD_E2E_IMAGE=<image>))
	go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl
	FLEETD_E2E_NAMESPACE=$(FLEETD_E2E_NAMESPACE) FLEETD_E2E_FLEETCTL=$(CURDIR)/bin/fleetctl $(strip $(E2E_REGISTRY_SETTINGS)) \
		go test ./test/e2e/ -count=1 -v -timeout 30m

# `make deploy OVERLAY=<overlay>` applies a copy of
# deploy/openshift/overlays/example to the namespace it names, in the cluster
# `oc` is logged in to. Before the apply it makes the registry front's two
# Secrets where they are missing, which no manifest holds and make undeploy
# deletes: fleetreg-signing-key of 32 random bytes, fleetreg-upstream of the
# file UPSTREAM_CREDENTIALS or else with no upstream registry. It never
# replaces one that is there. DRY_RUN=1 asks the cluster and changes nothing
# (deploy/openshift/deploy.sh).
.PHONY: deploy
deploy: ## Apply the overlay OVERLAY, making the registry front's Secrets first where missing (UPSTREAM_CREDENTIALS=<file>, DRY_RUN=1 changes nothing)
	$(if $(strip $(OVERLAY)),,$(error OVERLAY is not set: make deploy OVERLAY=<copy of deploy/openshift/overlays/example> applies that overlay))
	DRY_RUN='$(DRY_RUN)' UPSTREAM_CREDENTIALS='$(UPSTREAM_CREDENTIALS)' deploy/openshift/deploy.sh '$(OVERLAY)'

# `make undeploy OPENSHIFT_NAMESPACE=<namespace>` removes a deployment of
# deploy/openshift from that namespace of the cluster `oc` is logged in to,
# whichever overlay applied it: what the manifests create, the Secrets
# cert-manager, the Job and the operator made beside them, and the
# CertificateRequests the fleet service left. The database on the volume goes
# with it. The namespace stays, with whatever else it holds, and is then
# empty as `make e2e-openshift` wants it. The namespace has no default.
# Workloads go first, then what would make again what is deleted after it: a
# Route its certificate, a Certificate its Secret. DRY_RUN=1 asks the cluster
# what would be deleted and deletes nothing.
UNDEPLOY_WORKLOADS = deployment/fleetd deployment/fleetd-broker deployment/fleetreg job/fleetd-bootstrap
UNDEPLOY_ROUTES    = route/fleetd route/fleetd-broker route/fleetreg route/fleetreg-credential
UNDEPLOY_ISSUING   = certificates.cert-manager.io/fleetd-ca certificates.cert-manager.io/fleetd-broker \
	certificates.cert-manager.io/fleetd-broker-client certificates.cert-manager.io/fleetreg-credential \
	certificates.cert-manager.io/fleetreg-broker-client \
	issuers.cert-manager.io/fleetd-ca issuers.cert-manager.io/fleetd-selfsigned
UNDEPLOY_REST      = service/fleetd service/fleetd-broker service/fleetreg \
	configmap/fleetd-bootstrap configmap/fleetreg-service-ca persistentvolumeclaim/fleetd-data \
	serviceaccount/fleetd serviceaccount/fleetd-bootstrap role/fleetd role/fleetd-bootstrap \
	rolebinding/fleetd rolebinding/fleetd-bootstrap \
	secret/fleetd-admin-token secret/fleetd-ca secret/fleetd-tls secret/fleetd-broker-tls \
	secret/fleetd-broker-client secret/fleetreg-credential-tls secret/fleetreg-broker-client \
	secret/fleetreg-upstream secret/fleetreg-signing-key
UNDEPLOY_OC        = oc delete -n $(OPENSHIFT_NAMESPACE) --ignore-not-found --cascade=foreground --timeout=5m $(if $(filter 1,$(DRY_RUN)),--dry-run=server)
.PHONY: undeploy
undeploy: ## Remove the fleet service's deployment from OPENSHIFT_NAMESPACE, its data too (DRY_RUN=1 deletes nothing)
	$(if $(strip $(OPENSHIFT_NAMESPACE)),,$(error OPENSHIFT_NAMESPACE is not set: make undeploy OPENSHIFT_NAMESPACE=<namespace> removes the deployment in that namespace))
	@command -v oc >/dev/null || { echo "oc is not on PATH: the deployment is removed with oc" >&2; exit 1; }
	@oc get project $(OPENSHIFT_NAMESPACE) -o name >/dev/null || { echo "oc cannot see the project $(OPENSHIFT_NAMESPACE): is oc logged in to the cluster, and does the namespace exist?" >&2; exit 1; }
	$(UNDEPLOY_OC) $(UNDEPLOY_WORKLOADS)
	$(UNDEPLOY_OC) $(UNDEPLOY_ROUTES)
	@if [ -n "$$(oc api-resources --api-group=cert-manager.io -o name)" ]; then \
		echo '$(UNDEPLOY_OC) $(UNDEPLOY_ISSUING)'; $(UNDEPLOY_OC) $(UNDEPLOY_ISSUING) || exit 1; \
		requests=$$(oc get certificaterequests.cert-manager.io -n $(OPENSHIFT_NAMESPACE) -o name | grep -E '/(fleetd|fleetreg)-'); \
		if [ -n "$$requests" ]; then echo $(UNDEPLOY_OC) $$requests; $(UNDEPLOY_OC) $$requests || exit 1; fi; \
	else echo "the cluster has no cert-manager: no Certificate, Issuer or CertificateRequest to delete"; fi
	$(UNDEPLOY_OC) $(UNDEPLOY_REST)
	@if [ '$(DRY_RUN)' != 1 ]; then \
		left=$$(oc get $(UNDEPLOY_WORKLOADS) $(UNDEPLOY_ROUTES) $(UNDEPLOY_REST) -n $(OPENSHIFT_NAMESPACE) --ignore-not-found -o name); \
		if [ -n "$$left" ]; then echo "still in $(OPENSHIFT_NAMESPACE) after the delete:" $$left >&2; exit 1; fi; \
		echo "nothing of the deployment is left in $(OPENSHIFT_NAMESPACE)"; fi

# The device image. One manifest serves every device type:
# device/manifests/device.aib.yml, or device-host-metrics.aib.yml, the same
# with the host's Performance Co-Pilot, with HOST_METRICS=on (off unless
# set), or with QM=off (on unless set) device-noqm.aib.yml, the image
# without QM, whose host runs the app agent and its Performance Co-Pilot
# (docs/adr/39-build-an-image-without-qm-whose-host-runs-the-app-agent.md):
# HOST_METRICS=on is refused with it. Before a build the Makefile puts under device/build what the manifest
# takes from there: the host's programs, copied out of HOST_PROGRAMS_IMAGE,
# and the files that hold the device type, HOST_METRICS and QM; and the
# repository of the device's own RPMs, with the digest of its image. QM's image of the
# app agent the manifests take from ghcr.io/rhadp/app-agent. GitHub Actions
# builds both images from containers/; the Makefile builds no container.
#
# DEVICE_TYPE is required: a name of the catalog that can be part of an
# image's name (docs/adr/11-build-only-device-types-that-are-image-names.md),
# a-z and 0-9 in parts that one ".", one or two "_" or any "-" separate, 63
# characters at most. Each check refuses before anything runs.
HOST_METRICS        ?= off
QM                  ?= on
HOST_PROGRAMS_IMAGE ?= ghcr.io/rhadp/host-programs:latest
HOST_PROGRAMS        = device-state host-agent metrics-keeper
# What Podman does about HOST_PROGRAMS_IMAGE: newer pulls it when the
# registry holds a newer one; never takes the one in Podman's storage, such
# as one built by hand from containers/host-programs/Containerfile.
PULL                ?= newer
MANIFEST             = device/manifests/$(if $(filter off,$(QM)),device-noqm,$(if $(filter on,$(HOST_METRICS)),device-host-metrics,device)).aib.yml
# The device's own RPMs, fleet-selinux among them, come from an RPM
# repository in an image (containers/fleet-rpms,
# docs/adr/38-make-qm-images-enforcing-with-a-policy-module-of-the-fleet.md):
# FLEET_RPMS_IMAGE, which GitHub Actions builds, or with FLEET_RPMS=build the
# one Podman builds from this working tree as localhost/fleet-rpms:latest.
# device-build copies the repository out to device/build/rpms, which `make
# image` gives the image builder; `make device-image` gives caib the image
# itself, pinned by the digest device-build read, and refuses FLEET_RPMS=build,
# an image the cluster cannot pull. SELINUX is SELinux's mode on the device:
# enforcing, or permissive, which logs what the policy would deny and denies
# nothing.
SELINUX             ?= enforcing
FLEET_RPMS          ?= pull
FLEET_RPMS_IMAGE    ?= ghcr.io/rhadp/fleet-rpms:latest
RPMS_IMAGE           = $(if $(filter build,$(FLEET_RPMS)),localhost/fleet-rpms:latest,$(FLEET_RPMS_IMAGE))
# What both builds tell the image builder beside the manifest: SELinux's
# mode, and on an image without QM that the host's quadlet units are made by
# Podman's generator at every boot, as QM's are, not once when the image is
# built: the builder would mask the generator, and the units the app agent
# writes for its apps would never become services.
AIB_DEFINES          = --define selinux_mode=$(SELINUX) $(if $(filter off,$(QM)),--define pregenerate_quadlets=false)
# The image builder and the distro of both builds, `make image` and `make
# device-image`: images of two builder versions can have different boot
# layouts, and bootc does not switch a device from one to the other. 1.3.8
# is what caib runs unless told otherwise.
AIB_IMAGE           ?= quay.io/centos-sig-automotive/automotive-image-builder:1.3.8
DISTRO              ?= autosd
# The device's architecture is the machine's: by the image builder's names
# and by the registry's.
ARCH                := $(shell uname -m | sed -e 's/^arm64$$/aarch64/' -e 's/^amd64$$/x86_64/')
PLATFORM_ARCH        = $(if $(filter aarch64,$(ARCH)),arm64,amd64)
DISK                 = images/$(DEVICE_TYPE)-$(ARCH).qcow2
DEVICE_TYPE_PATTERN  = ^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$$

.PHONY: device-build
device-build:
	$(if $(strip $(DEVICE_TYPE)),,$(error DEVICE_TYPE is not set: give the device type to build the image of, DEVICE_TYPE=<device type>))
	$(if $(filter on off,$(HOST_METRICS)),,$(error HOST_METRICS is "$(HOST_METRICS)": it is on or off))
	$(if $(filter on off,$(QM)),,$(error QM is "$(QM)": it is on or off))
	$(if $(filter off,$(QM)),$(if $(filter on,$(HOST_METRICS)),$(error HOST_METRICS=on with QM=off: an image without QM has one Performance Co-Pilot, the app agent's)))
	$(if $(filter enforcing permissive,$(SELINUX)),,$(error SELINUX is "$(SELINUX)": it is enforcing or permissive))
	$(if $(filter pull build,$(FLEET_RPMS)),,$(error FLEET_RPMS is "$(FLEET_RPMS)": it is pull or build))
	@if [ $$(printf '%s' '$(DEVICE_TYPE)' | wc -c) -gt 63 ] || ! printf '%s\n' '$(DEVICE_TYPE)' | grep -Eq '$(DEVICE_TYPE_PATTERN)'; then \
		echo 'DEVICE_TYPE "$(DEVICE_TYPE)" cannot be part of the name of a container image: a-z and 0-9 in parts that one ".", one or two "_" or any "-" separate, 63 characters at most' >&2; exit 2; fi
	@command -v podman >/dev/null || { echo "podman is not on PATH: the host's programs are copied out of $(HOST_PROGRAMS_IMAGE) with Podman" >&2; exit 1; }
	@mkdir -p device/build
	@id=$$(podman create --pull=$(PULL) --platform linux/$(PLATFORM_ARCH) $(HOST_PROGRAMS_IMAGE) /usr/bin/host-agent) || exit 1; \
		for p in $(HOST_PROGRAMS); do podman cp $$id:/usr/bin/$$p device/build/$$p >&2 || { podman rm $$id >/dev/null; exit 1; }; done; \
		podman rm $$id >/dev/null
	@printf '%s\n' '$(DEVICE_TYPE)' > device/build/device-type
	@printf '%s\n' '$(HOST_METRICS)' > device/build/host-metrics
	@printf '%s\n' '$(QM)' > device/build/qm
	@if [ '$(FLEET_RPMS)' = build ]; then \
		podman build --ignorefile containers/fleet-rpms/Containerfile.dockerignore -f containers/fleet-rpms/Containerfile -t $(RPMS_IMAGE) . >&2 || exit 1; fi
	@rm -rf device/build/rpms && mkdir -p device/build/rpms && \
		id=$$(podman create --pull=$(if $(filter build,$(FLEET_RPMS)),never,$(PULL)) $(RPMS_IMAGE) /none) || exit 1; \
		podman export $$id | tar -x -C device/build/rpms; copied=$$?; podman rm $$id >/dev/null; \
		[ $$copied = 0 ] && [ -f device/build/rpms/repodata/repomd.xml ] || { echo "$(RPMS_IMAGE) holds no RPM repository" >&2; exit 1; }
	@podman image inspect --format '{{.Digest}}' $(RPMS_IMAGE) > device/build/fleet-rpms-digest

# `make image DEVICE_TYPE=<type> [HOST_METRICS=on|off] [QM=on|off] [SELINUX=enforcing|permissive]
# [FLEET_RPMS=pull|build]` builds the device
# image locally, as the bootc container image localhost/fleet-device-<type>,
# labelled device.type=<type>, and its disk DISK, with the image builder
# AIB_IMAGE for DISTRO in a privileged container
# (device/bin/auto-image-builder.sh), which needs rootful Podman and runs
# nowhere inside a container. It prints the disk's
# path as the last line of stdout; everything the build prints goes to
# stderr. A failed build leaves no disk of that device type.
.PHONY: image
image: device-build ## Build the device image images/DEVICE_TYPE-<arch>.qcow2 locally with the image builder (DEVICE_TYPE=... required; HOST_METRICS=on|off, default off; QM=on|off, default on; SELINUX; FLEET_RPMS)
	@[ "$$(podman info --format '{{.Host.Security.Rootless}}')" = false ] || { echo "Podman is rootless: the image builder needs rootful Podman (podman machine set --rootful)" >&2; exit 1; }
	@rm -f $(DISK) && mkdir -p images
	@export AIB_LOCAL_CONTAINER_STORAGE="$$(podman info --format '{{.Store.GraphRoot}}')" && \
		device/bin/auto-image-builder.sh -c $(AIB_IMAGE) build-builder --distro $(DISTRO) --if-needed >&2 && \
		device/bin/auto-image-builder.sh -c $(AIB_IMAGE) build --distro $(DISTRO) --target qemu \
			--extra-repo file:///host/device/build/rpms $(AIB_DEFINES) \
			$(MANIFEST) localhost/fleet-device-$(DEVICE_TYPE):latest $(DISK) >&2 || \
		{ rm -f $(DISK); exit 1; }
	@test -f $(DISK) || { echo "the image builder wrote no $(DISK)" >&2; exit 1; }
	@$(MAKE) --no-print-directory label-image LABEL_IMAGE=localhost/fleet-device-$(DEVICE_TYPE):latest LABELS="device.type=$(DEVICE_TYPE)"
	@echo $(DISK)

# `make device-image DEVICE_TYPE=<type> [HOST_METRICS=on|off] [QM=on|off] [SELINUX=enforcing|permissive] [TAG=<tag>]`
# has the cluster's build service build the device image with caib, with the
# image builder AIB_IMAGE for DISTRO as `make image` does: the OS
# image as OS_IMAGE and its disk as DISK_IMAGE, pushed there. caib sets no
# label of its own, so the OS image is then pulled, labelled with its device
# type and TAG as its version, which the host agent and a release read, and
# pushed again. The version goes into org.opencontainers.image.version, the
# label bootc reports as the image's version, which the image builder sets
# to "unversioned", and into version. It prints the images as one JSON object, the only thing on stdout.
# It needs a login of caib (`caib login`) and Podman's to REGISTRY, from
# AUTH_FILE, which caib is given too; see docs/devspace-build.md.
OS_IMAGE   = $(REGISTRY)/$(NAMESPACE)/$(DEVICE_TYPE)-os:$(TAG)
DISK_IMAGE = $(REGISTRY)/$(NAMESPACE)/$(DEVICE_TYPE)-os-disk:$(TAG)
AUTH_FILE ?= $(firstword $(REGISTRY_AUTH_FILE) $(wildcard $(XDG_RUNTIME_DIR)/containers/auth.json) $(wildcard $(HOME)/.config/containers/auth.json))
AUTH_FLAG  = $(if $(AUTH_FILE),--authfile $(AUTH_FILE))

.PHONY: device-image
device-image: ## Build the device image of DEVICE_TYPE on the cluster with caib and push it (DEVICE_TYPE=... required; NAMESPACE, TAG, HOST_METRICS, QM, SELINUX)
	$(if $(filter build,$(FLEET_RPMS)),$(error FLEET_RPMS=build makes an image the cluster cannot pull: make device-image takes FLEET_RPMS_IMAGE from a registry))
	$(if $(strip $(NAMESPACE)),,$(error NAMESPACE is not set: make device-image DEVICE_TYPE=<device type> NAMESPACE=<namespace> pushes to $(REGISTRY)/<namespace>/<device type>-os:$(TAG)))
	@printf '%s\n' '$(TAG)' | grep -Eq '^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$$' || { echo 'TAG "$(TAG)" is no tag a registry takes: 1 to 128 of A-Z, a-z, 0-9, _, . and -, not starting with . or -' >&2; exit 2; }
	@command -v caib >/dev/null || { echo "caib is not on PATH: the cluster's build service builds the device image through caib" >&2; exit 1; }
	@podman login --get-login $(AUTH_FLAG) $(REGISTRY) >/dev/null 2>&1 || { echo "Podman holds no login to $(REGISTRY)$(if $(AUTH_FILE), in $(AUTH_FILE)): log in with podman login $(REGISTRY) --authfile ~/.config/containers/auth.json" >&2; exit 1; }
	@$(MAKE) --no-print-directory device-build
	@name=$$(printf 'fleet-%s-%s' '$(DEVICE_TYPE)' '$(TAG)' | tr 'A-Z' 'a-z' | sed -e 's/[^a-z0-9-][^a-z0-9-]*/-/g' | cut -c1-48 | sed -e 's/-*$$//')-$$(date -u +%Y%m%d%H%M%S) && \
		caib image build $(MANIFEST) --name "$$name" --target qemu --arch $(PLATFORM_ARCH) --distro $(DISTRO) --aib-image $(AIB_IMAGE) \
			--extra-repo oci:$(FLEET_RPMS_IMAGE)@$$(cat device/build/fleet-rpms-digest) $(AIB_DEFINES) \
			--push $(OS_IMAGE) --disk --format qcow2 --push-disk $(DISK_IMAGE) --follow \
			$(if $(AUTH_FILE),--registry-auth-file $(AUTH_FILE)) >&2
	@podman pull $(AUTH_FLAG) $(OS_IMAGE) >&2
	@$(MAKE) --no-print-directory label-image LABEL_IMAGE=$(OS_IMAGE) LABELS="device.type=$(DEVICE_TYPE) version=$(TAG) org.opencontainers.image.version=$(TAG)"
	@podman push $(AUTH_FLAG) --digestfile device/build/os-image-digest $(OS_IMAGE) >&2
	@printf '{"device_type": "%s", "os_image": {"repository": "%s", "digest": "%s"}, "disk": "%s"}\n' \
		'$(DEVICE_TYPE)' '$(REGISTRY)/$(NAMESPACE)/$(DEVICE_TYPE)-os' "$$(cat device/build/os-image-digest)" '$(DISK_IMAGE)'

# label-image puts LABELS, each key=value, on the image LABEL_IMAGE in
# Podman's storage. No key of a manifest sets a label, so the image is built
# once more from itself, a Containerfile on stdin without a context, which
# changes nothing else in it.
.PHONY: label-image
label-image:
	@printf 'FROM %s\n' '$(LABEL_IMAGE)' | podman build --pull=never $(addprefix --label ,$(LABELS)) --tag $(LABEL_IMAGE) - >&2

# A device on this machine: `make vm-run DEVICE_TYPE=<type> [VM=<name>]
# [SSH_PORT=<port>]` boots the disk `make image` built in QEMU with
# device/bin/air, in the foreground, its serial console on the terminal
# (Ctrl-A X ends it). The device has its own copy of the disk under
# .vms/VM/, and its seed there: the local fleet service's URL as the device
# reaches it, the CA certificate of STATE_DIR and a one-time enrollment
# token, which the built fleetctl creates with the caller's credential
# (FLEETCTL_API_KEY or fleetctl's configuration), which needs
# enrollments:write. A VM that has a disk and a seed boots from them again.
# On Linux air shares the seed with the device; elsewhere QEMU gives it to
# the device as a read-only drive labelled FLEETSEED.
comma    := ,
VM       ?= 1
SSH_PORT ?= 2222
TLS_PORT ?= 8443
VM_DIR    = .vms/$(VM)

.PHONY: vm-run
vm-run: ## Boot a device from images/DEVICE_TYPE-<arch>.qcow2 in QEMU, enrolling with the local fleet service (DEVICE_TYPE=... required; VM, SSH_PORT)
	$(if $(strip $(DEVICE_TYPE)),,$(error DEVICE_TYPE is not set: make vm-run DEVICE_TYPE=<device type> boots the image make image built))
	@test -f $(DISK) || { echo "there is no $(DISK): build it with make image DEVICE_TYPE=$(DEVICE_TYPE)" >&2; exit 1; }
	@command -v qemu-system-$(ARCH) >/dev/null || { echo "qemu-system-$(ARCH) is not on PATH: air starts the device with QEMU" >&2; exit 1; }
	@mkdir -p $(VM_DIR)/seed && chmod 0700 $(VM_DIR)/seed
	@test -f $(VM_DIR)/disk.qcow2 || cp $(DISK) $(VM_DIR)/disk.qcow2
	@if [ ! -s $(VM_DIR)/seed/token ]; then \
		test -f $(STATE_DIR)/ca.crt || { echo "there is no $(STATE_DIR)/ca.crt: start the local fleet service with make cloud-up" >&2; exit 1; }; \
		go build -ldflags "$(FLEETCTL_LDFLAGS)" -o bin/fleetctl ./cmd/fleetctl >&2 && \
		printf 'https://10.0.2.2:%s\n' '$(TLS_PORT)' > $(VM_DIR)/seed/endpoint && \
		cp $(STATE_DIR)/ca.crt $(VM_DIR)/seed/ca.crt && \
		bin/fleetctl enrollment token create --count 1 --endpoint-url https://localhost:$(TLS_PORT) --ca-file $(STATE_DIR)/ca.crt | \
			python3 -c 'import json, sys; print(json.load(sys.stdin)["items"][0]["token"])' > $(VM_DIR)/seed/token.new && \
		chmod 0600 $(VM_DIR)/seed/token.new && mv $(VM_DIR)/seed/token.new $(VM_DIR)/seed/token || \
		{ rm -f $(VM_DIR)/seed/token.new; echo "fleetctl enrollment token create made no token: the credential needs the permission enrollments:write" >&2; exit 1; }; \
	fi
ifeq ($(shell uname -s),Linux)
	device/bin/air --nographics --ssh-port $(SSH_PORT) --sharedir $(abspath $(VM_DIR)/seed) $(VM_DIR)/disk.qcow2
else
	device/bin/air --nographics --ssh-port $(SSH_PORT) $(VM_DIR)/disk.qcow2 \
		-drive if=virtio,format=raw,readonly=on,file.driver=vvfat,file.dir=$(subst $(comma),$(comma)$(comma),$(abspath $(VM_DIR)/seed)),file.label=FLEETSEED
endif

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

# `make clean` resets the local setup. It stops the fleet service of `make
# cloud-up` when STATE_DIR exists, and stops there when that fails, so that
# nothing that still runs loses its files; the devices of `make vm-run` run
# in the foreground and are stopped first. Then it deletes what the builds
# and the local runs leave in the working tree, CLEAN_PATHS and the release
# files of the README's walk-through, and removes from Podman the images
# whose names match CLEAN_IMAGES: the device images `make image` built, the
# OS images `make device-image` labelled for REGISTRY/NAMESPACE, the images
# of the host's programs and of the app agent the builds took, and the image
# builder's image. Without a Podman that
# answers it leaves Podman as it is and says so on stderr. The registry and
# the cluster keep what was pushed to them.
CLEAN_PATHS  = .vms $(STATE_DIR) images device/build bin target
CLEAN_IMAGES = ^localhost/fleet-|^$(subst .,\.,$(REGISTRY)/$(NAMESPACE))/[^/:]+-os:|^ghcr\.io/rhadp/(host-programs|app-agent):|^quay\.io/centos-sig-automotive/automotive-image-builder:

.PHONY: clean
clean: ## Stop the local fleet service, delete its state and the devices', the builds and the images they made
	$(if $(strip $(STATE_DIR)),,$(error STATE_DIR is empty: make clean deletes the state directory it names))
	@if [ -d "$(STATE_DIR)" ]; then { test -x bin/fleetd || go build -o bin/fleetd ./cmd/fleetd; } >&2 && bin/fleetd local down --state-dir "$(STATE_DIR)"; fi
	rm -rf $(CLEAN_PATHS) release-*.json
	@if command -v podman >/dev/null 2>&1 && podman info >/dev/null 2>&1; then \
		refs="$$(podman images --format '{{.Repository}}:{{.Tag}}' | grep -E '$(CLEAN_IMAGES)' || true)"; \
		if [ -n "$$refs" ]; then echo "make clean: removing" $$refs >&2; podman rmi -f $$refs >&2; fi; \
	else \
		echo "make clean: no Podman answers, so its images are left as they are" >&2; \
	fi
