---
spec_id: "12"
spec_name: "os_image_updates"
title: "Stage, activate and roll back the OS image through the host agent"
status: "active"
created_at: "2026-12-11T18:32:09Z"
intent_hash: "652a093b60d482e9e57bae011f65560a5b0b89eb099028290e945006c5bd45e3"
contract_hash:
  requirements.json: "c7a134a06ddbf02fc1c4ddb76b2ea7900b4b1eb3cf3210593b0eb044bee2733d"
  tasks.json: "c9d597a9caaed182323ccee85ca2a0af466899b2d4c5f22e18b6b672bc0f90a6"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Stage, activate and roll back the OS image through the host agent

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Make the host agent stage, activate and, when needed, roll back the bootc OS image, at the QM agent's request and after checks of its own. The QM agent asks for the image its desired state names; the host agent accepts only an image pinned by digest whose device type is the booted image's, stages it beside the booted one, reboots into it on activation, and checks after the reboot that QM, the QM agent and the platform-bound apps are well. An image that does not boot or does not pass that check is left again without any help from QM, the cloud or a person.

## Goals

- Assigning a release with a new OS image to a fleet in automatic mode reboots each online member into it, and each member's inventory ends in `Updated` for the OS with the previous image as the rollback image.
- An image named by tag (`not-pinned`) or built for another device type (`type-mismatch`) is refused by the host agent and nothing is staged, whatever the QM agent asked.
- An image that fails the post-boot check within 300 s, or fails to boot 3 times, brings the device back to the previous image, reported `RolledBack` with reason `health-check-failed` or `boot-failed`.
- A digest that was rolled back is not staged again until the desired state names another.
- The booted image is untouched until activation, and an image that cannot be pulled is reported `Failed`, reason `pull-failed`, after 3 attempts.

## Non-goals

- Approving a reboot: `safe_mode_approval`. Here a device in safe mode stages the image and holds the reboot in `AwaitingApproval`.
- Updating apps: `qm_app_updates`. An app that waited in `Blocked` for a newer OS is applied by that package's reconcile after the reboot.
- Changing anything on the host but the OS image, signing images, image deltas, download windows.
- Physical hardware and its bootloaders. The boot counting is what the QEMU image has.
- A registry credential on the device.

## Background

- `07_device_components` gave the host agent the operations stage, activate and roll back, each answered `not-implemented`, and the rule that it answers nothing else.
- `device_reconcile` made the host agent report the booted, staged and rollback images from `bootc status --json` and QM's state, and delivers the desired state with `os_image` as `<repository>@<digest>` to the QM agent; `device_link` made it report the device type from `/usr/lib/fleet/device-type`, and `08_device_image` puts the same type on the image as the label `device.type`.
- `qm_app_updates` gave the inventory an entry per app with an `update` state, made `--wait` rest on those states, and gave testkit stand-in programs.

## Requirements

The requirements are in `requirements.json`: staging, activation and the post-boot check, rolling back, and what the QM agent asks for and reports.

## Design Decisions

1. **How does the host agent change the OS image?** With `bootc switch <reference>` to stage, `systemctl reboot` to activate and `bootc rollback` to queue the previous image, through the programs `--bootc` and `--systemctl` name. Why: bootc is what the image is made of; stand-ins test the branches.
2. **How does it read an image's device type before pulling it?** `skopeo inspect docker://<reference>` and the label `device.type`, through the program `--skopeo` names; the device image gains skopeo. Why: the check has to come before anything is staged.
3. **Does a stage request wait for the pull?** No: it is answered once the reference's form is checked; reading the image's label and the pull follow, and their outcome is the `os_update` of read status. Why: the registry may take longer than a request on the link has.
4. **How does the host agent know after a reboot what it was doing?** From `os-update.json` in its state directory (`--state-dir`, default `/var/lib/host-agent`), written before the reboot. Why: the check after the reboot and the detection of a boot that fell back need the digest that was meant to boot.
5. **How does the host agent learn that the platform-bound apps are healthy?** The QM agent's read status request carries the list of platform-bound apps with their health, and the host agent reads it for the post-boot check only. A read status with no such list is one of an agent that reports no apps. Why: the host agent takes five operations and no sixth; what QM says about its own apps cannot widen what the host does, and a QM that says nothing fails the check.
6. **When is roll back asked for?** When the desired state names the digest of the rollback image: the host agent queues that image and the activation reboots into it. Why: an operator returning to the previous release should not pull it again.
7. **Who remembers a digest that was rolled back?** The host agent, in its state file, and it tells it in read status; the QM agent does not ask for that digest again while the desired state names it. Why: the record survives a restart of QM.
8. **What does the QM agent check before it asks?** That the reference is `<repository>@sha256:<64 hex>`; anything else is reported `Failed`, reason `not-pinned`, and not sent. The host agent checks again. Why: nothing from the cloud reaches the host unchecked, and the host trusts no check but its own.
9. **How are the waits tested?** `--post-boot-timeout-seconds` (300) and `--pull-retry-seconds` (5) are options of the host agent.
10. **What counts the boots?** The device image's bootloader set-up, which `08_device_image` builds on bootc; this package checks it only in `make e2e-device`. Why: nothing in `make check` can fail a boot.

## Dependencies

- `10_device_reconcile`, `11_qm_app_updates` and what they build on.
- bootc, skopeo and the boot counting of an aib-built image, none of which was read here.

## Glossary

- **booted, staged, rollback image**: The image the device runs, the one queued for the next boot, and the one before the booted one, as bootc names them.
- **post-boot check**: What the host agent checks within 300 s of booting a new image: QM runs, the QM agent has asked it something, and every platform-bound app is healthy.
- **pinned**: Named by digest, `<repository>@sha256:<64 hex>`.
