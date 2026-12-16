# 41. Rewrite image references for the front when a device is given its desired state

Status: accepted (2026-12-16). The form of the references and the port
parts are replaced by
[ADR 42](42-name-an-image-at-the-front-by-its-path-and-find-its-registry-in-the-devices-image-set.md):
a device is given `<front host>/<path>`, and a registry with a port is
served.

## Context

The registry front ([ADR 40](40-run-the-registry-front-as-a-program-of-its-own.md))
serves a device the images of its desired state for a credential it gives
the device for its certificate. Nothing sent a device there: the desired
state named the registries the images are in, which a device can pull from
only while the packages are public.

Three programs pull on a device, and none of them is ours: Podman in QM for
app and feature images, and on the host skopeo, which reads an OS image's
label, and bootc, which stages it. Each must be given the front's name and
the credential, and the credential must not end up where a device keeps
things.

## Decision

**The fleet service rewrites references at the last step, when it answers a
device's request for its desired state.** With `FLEETD_REGISTRY_PUBLIC_URL`
and `FLEETD_REGISTRY_CREDENTIAL_URL` set, the answer's `os_image` and every
`image` carry the front's host before the reference
(`<front host>/ghcr.io/acme/app@sha256:…`), and the answer names
`registry_host` and `registry_credential_url`. Releases, the stored desired
state, what `fleetctl` prints and what the fleet service publishes for the
front keep the upstream references. So a release does not depend on where a
fleet service's front is, the front is told the repositories it must ask
upstream for, and taking the front away is a setting, not a migration. The
alternative, a registry mirror configured on every device
(`registries.conf`), would put the front's address into the OS image and
leave the fleet service unable to move it.

**A revision is that of the upstream reference.** An app's `revision` is
worked out before the rewrite. Setting, changing or removing the front
therefore gives no app a new revision: nothing is pulled again and nothing
restarts, on any device, for a change that changes no image.

**The agent holds a revision whose image reference alone differs.** The app
agent compares a desired revision with what it keeps by the revision, and
when only the image reference differs it keeps what it holds, reference
included, for the running revision, a staged one and the previous one. The
unit and `state.json` keep the reference the image was pulled with, which
is the name Podman's storage knows it by. Rewriting the unit instead would
mean a restart, or an image that the storage holds under another name.

**Settings that change move every device's change number, once.** The fleet
service remembers the front it last started with. A start with another one,
or none, gives every device a new change number and nudges all connected
devices once the service has reached the broker. A device that was away
asks when it connects, as always.

**An upstream registry with a port is not supported with a front.** A
repository name cannot hold a colon, so `registry.example.com:5000/app` has
no name at the front. A change that would give a device such an image is
held back with the condition `upstream-port`, and the device keeps its
desired state, instead of being sent a reference it cannot pull.

**Each tool is given the credential in an auth file that exists only while
it runs.** The app agent asks the credential endpoint with the device
certificate, keeps the answer in memory and asks again once less than an
hour of its 24 remain.

- Podman reads the file `REGISTRY_AUTH_FILE` names. The app agent writes it
  in `/run/app-agent`, a directory of its own with mode 0700 on a `tmpfs`,
  and deletes it when the pull ends. `podman login` would keep the
  credential in a file that outlives the pull, and `--creds` would show it
  in the process list.
- The OS image is staged by the host agent, which the app agent cannot hand
  a file: they share one socket. The stage request carries the credential,
  and the host agent writes it to `/run/ostree/auth.json`, the first place
  bootc looks for credentials (read in bootc's source at `v1.17.5`), gives
  the same file to `skopeo inspect --authfile`, and deletes it when the
  stage ends. bootc has no flag for an auth file, so the place is bootc's
  to name.

Both agents delete an auth file they find when they start, and neither logs
a credential or passes one as an argument. The host link stays a fixed set
of operations: the stage request gained one optional key, and a credential
that fits no auth file is refused with `bad-credential` before anything
runs.

**A refusal is an answer; a silence is not.** When the front refuses the
device (it is not enrolled, its certificate expired or is untrusted), the
update fails with `registry-<error>`: asking again would not change it.
When the endpoint gives no credential, an app pull counts it as a failed
attempt of its three, and the OS update stays `staging` and asks again
every 10 s, because a stage is not something the host agent should be asked
for and refused in a loop.

## Consequences

- Private images work for apps, features and OS updates with no registry
  credential on any device. What a device holds is a 24-hour credential,
  in memory, good for the images of its own desired state.
- Every device of a fleet must run agents that know the front before the
  two settings are set: an older app agent would pull the front's
  references without a credential and be refused.
- The registry route needs a certificate the device's system trusts, as
  ADR 40 says; the credential endpoint is trusted through the fleet's CA.
- Building an OS image and flashing a device do not go through the front:
  they pull from the upstream registry with whatever login the builder has.
- `/run/ostree/auth.json` belongs to the host agent while a stage runs. An
  operator's own file there would be overwritten and deleted; a login for
  bootc that must stay belongs in `/etc/ostree/auth.json`, which bootc
  reads when the first is absent.
