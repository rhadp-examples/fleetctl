# 31. Build the container images in GitHub Actions from containers/

Status: accepted (2026-12-15)

## Context

The fleet service's image was built by `make images` from
`deploy/Containerfile`, on the operator's machine, for the one platform
`PLATFORM` named, and pushed to `ghcr.io/rhadp-examples/fleetd` with the
login the container tool held (package `06_fleet_service_openshift`).

The project moved to the `rhadp` organization
([ADR 30](30-name-the-go-module-after-the-organization-the-project-moves-to.md)),
whose GitHub Actions already have a reusable multi-arch build and the
organization's registry, `ghcr.io/rhadp`, with its login. An image built
there is built the same way every time, for amd64 and arm64 at once, from a
revision of the repository, with a provenance attestation.

## Decision

**Each container image has a directory of its own under `containers/`.**
`containers/<name>/Containerfile` builds the image `<name>`, from the
repository's root as its context, so that it can copy the Go module or the
Rust workspace.

**GitHub Actions builds them.** `.github/workflows/build.yaml` is a reusable
workflow that takes the image's name: it builds
`containers/<name>/Containerfile` natively on an amd64 and an arm64 runner,
pushes `ghcr.io/rhadp/<name>:<version>-<arch>`, and then a manifest
`ghcr.io/rhadp/<name>:<version>` over both, with `:latest` from `main`.
`.github/workflows/main.yaml` calls it for each image. The registry's path
is the organization's variable `REGISTRY_ORG`, which holds the host too.

**The Makefile builds no container image.** `make images` and
`deploy/Containerfile` are removed; an image is built by hand with
`podman build -f containers/<name>/Containerfile .` where that is wanted.

**The fleet service's image is the first:** `containers/fleetd/Containerfile`
builds `fleetd` and `fleetctl` with Red Hat's Go toolset (`ubi10/go-toolset`)
onto `ubi10/ubi-minimal`, with the Makefile's link flags, and the example
overlay deploys `ghcr.io/rhadp/fleetd:latest` under both of the base's image
names, which stay as [ADR 07](07-give-the-bootstrap-job-an-image-of-its-own.md)
has them.

## Consequences

- An operator no longer builds or pushes the fleet service's image; one that
  needs it in another registry copies `ghcr.io/rhadp/fleetd`.
- Nothing in `make check` builds the image any more: the workflow's run is
  where a broken Containerfile shows.
- The images of the device's programs, ticker and the QM agent, are still
  built by devkit from the stages of `device/Containerfile`, for `make image`,
  `make device-images` and `make devspace-image`. They move to `containers/`
  in a change of their own, which also decides how a local build of the
  device image gets them.
- [The errata of package 06](../errata/06_fleet_service_image.md) say what
  of the package's text no longer holds.
