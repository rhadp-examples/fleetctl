---
spec_id: "11"
spec_name: "qm_app_updates"
title: "Update the apps in QM to the revisions the desired state names"
status: "active"
created_at: "2026-12-11T18:23:34Z"
intent_hash: "302631b25ec2a64d235a5376acd85b10d12bf597982061440b503ee2ece4d522"
contract_hash:
  requirements.json: "aeb6267f97543ddfaba42a65d5a547a89c7d2ff7e6cf514753cedfc0a0409d2a"
  tasks.json: "7aa01b669c4cde51bcb7acc5941005adba6206f14149d6e661ea4f6f1cd19381"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Update the apps in QM to the revisions the desired state names

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Make the QM agent bring each app in QM to the revision its desired state names. An app's revision is its image together with its config files. The agent stages a new revision without touching the running one, activates it as the change demands (a restart, a reload, or nothing), checks that the app is running and healthy within 120 s, and returns to the last working revision on its own when it is not.

## Goals

- Assigning a release that changes an app's image or config to a fleet in automatic mode brings every online member to that revision without a reboot, and each member's inventory ends in `Updated` for that app.
- A config change with the activation mode `reload` or `none` reaches the app without a restart.
- A revision that is not healthy within 120 s is replaced by the previous one and reported `RolledBack`, reason `health-check-failed`, with no operator action; when the previous one fails too, the app returns to what the OS image holds and is reported `Failed`.
- An image that cannot be pulled is retried 3 times, then reported `Failed`, reason `pull-failed`, and the running revision is untouched.
- An independent app that leaves the desired state is stopped and everything of it is deleted.
- `fleetctl fleet set --wait` returns when every member rests: each app `Updated`, `RolledBack`, `Failed`, `Blocked` or `AwaitingApproval`, or the device `Offline`.

## Non-goals

- The OS image: `os_image_updates`. An app that needs a newer OS waits here in `Blocked` and is applied once the booted version is high enough.
- Approving: `safe_mode_approval`. Here a disruptive change of a device in safe mode is staged and waits in `AwaitingApproval`; nothing in this package approves it.
- Apps of class feature-on-demand: `features_on_demand`. This package leaves them alone.
- Secrets for apps, registry credentials, image signatures, deltas, download windows.
- Changing QM itself or anything on the host.

## Background

- `device_reconcile` delivers the desired state to the QM agent: for each app its name, class, image, config files, activation mode, minimum OS version, `revision` and `config_digest`, with the device's update mode; the agent's inventory has an empty `apps` list and a `changes` list.
- In QM the apps are nested containers started by quadlet units under `/etc/containers/systemd`; `08_device_image` bakes `ticker` there with its config under `/etc/ticker`. Podman and systemd in QM are reached by the programs `podman` and `systemctl`.
- `ticker` reads its config once, at its start (`07_device_components`).
- `fleetctl fleet set --wait` (`internal/cli/wait.go`) waits until every member's desired state has taken the change in.

## Requirements

The requirements are in `requirements.json`: staging a revision, activating it, health and rollback, apps that leave or have to wait, and what the inventory and `--wait` show.

## Design Decisions

1. **How does the agent act on QM?** By running `podman` and `systemctl` as it finds them on `PATH`, and by writing quadlet units into `--units-dir` (default `/etc/containers/systemd`). Why: they are QM's own tools, and stand-ins on `PATH` test every branch without a QM.
2. **Where do an app's config files live?** Under `<state-dir>/apps/<name>/config/`, at their paths; the app's unit shows each file to the container at its path. A platform-bound app gets them through a drop-in of its baked unit, `<name>.container.d/10-fleet.conf`. Why: the baked unit and config stay untouched, so removing the drop-in is the return to the baked state.
3. **What tells an app to reload?** `systemctl kill --signal=SIGHUP <name>.service`. `ticker` learns to read its config again on SIGHUP. Why: a signal needs nothing in the app's image but the app.
4. **What is healthy?** `systemctl is-active <name>.service` prints `active` and `podman healthcheck run <name>` exits 0, or says the container has no health check. Why: the image defines the check, so a release needs no field for it.
5. **What is the previous revision of an app that was never updated?** The baked one for a platform-bound app; none for an independent app, which is then stopped when its first revision fails. Why: an independent app has nothing in the OS image to return to; the PRD's rule for features covers it.
6. **How are versions compared?** `min_os_version` and the booted image's version are compared field by field as dot-separated whole numbers; a version that is not of that form blocks the app with `os-version-unknown`. Why: a string comparison would put 10 before 9.
7. **What does a device in safe mode do before approvals exist?** It stages, activates what is not disruptive, and holds a restart in `AwaitingApproval`. Why: a package that restarted apps in safe mode until the next one landed would break the mode's promise.
8. **How are the waits tested?** `--health-timeout-seconds` (120) and `--pull-retry-seconds` (5, the first back-off) are options. Why: the same reason as for the enrollment waits.
9. **Where is the logic tested?** The crate `qm-agent` gains a library target; its app reconciler is tested in Rust with stand-ins for `podman` and `systemctl`, and one path runs through the real fleet service in `test/device`. Why: every branch in seconds, and the wiring once.

## Dependencies

- `10_device_reconcile` and what it builds on.
- Podman quadlets and health checks inside QM's nested Podman, which nobody tried here.

## Glossary

- **revision**: An app's image together with its config files, named by the `revision` the fleet service works out.
- **baked revision**: The image and config of an app as the OS image holds them.
- **staged**: Pulled and written, not yet activated.
- **disruptive**: A change that restarts the app.
