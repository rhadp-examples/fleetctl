---
spec_id: "14"
spec_name: "features_on_demand"
title: "Install features on demand by operator, entitlement or in-device signal"
status: "active"
created_at: "2026-12-11T18:29:32Z"
intent_hash: "992f43847b06044a138f0f3f65ed4ae1c81b1576671957aa93eb5a1f09e405f8"
contract_hash:
  requirements.json: "1389ab80dffdf69dd2b5967347443600423f93fc4ba794ae64effc1c77844d92"
  tasks.json: "0baab232d489025f66bff82a54b9155b76b7facdb52f1604b49d66a39b9b0842"
schema_version: 3
source: ".specs/prd/02-device-ota.md"
---

# Install features on demand by operator, entitlement or in-device signal

## Intent

Note: Fleetctl targets device ECUs running Red Hat AutoSD/RHIVOS. To keep the option of using the same solution in other domains, eg. robotics or drones, this package talks about "devices" and not "vehicles".

Give devices apps they do not have yet, when something calls for them. A release lists features, each an app of class feature-on-demand that may name an in-device signal. A feature becomes part of a device's desired state when an operator adds it to the device or its fleet, or when the device holds an entitlement for it. A feature without a signal is installed and started; one with a signal is pre-staged and started by the QM agent when the signal turns on, also without a cloud connection, and stopped when it turns off. When a feature leaves the desired state, everything of it is deleted.

## Goals

- Turning on an in-device signal starts the pre-staged, entitled feature that names it within 10 s, also while the device has no cloud connection, and the device reports it at its next connection.
- `fleetctl feature add <feature> --fleet <fleet> | --device <did> [--prestage]` and `fleetctl entitlement grant <did> <feature> [--until <date>]` put a feature into the desired state of the devices concerned; `feature remove`, `entitlement revoke` and an entitlement's end take it out.
- A feature a device is not entitled to and no operator added is not installed when its signal turns on; it is shown `NotEntitled`.
- A removed feature is stopped and its unit, config, image and data are deleted within one reconcile; in safe mode the stop of a running feature waits for both approvals, and a feature that is only staged is removed at once.
- The demo's `ticker-ondemand` starts when `device-state set accessory=connected` is run on the device.
- Nothing in the agents knows a feature's or a signal's name: both are data of the release.

## Non-goals

- Payment, licences, or any meaning of an entitlement beyond the device's right to a feature until a date.
- Conditions over several signals, and rules that set signals. A feature names at most one `name=value`.
- Secrets and registry credentials for a feature's image.
- Features outside QM, and anything on the host.
- Staged rollouts of a feature.

## Background

- `02_fleet_catalog` lets a release name apps of the class `feature-on-demand` (`internal/catalog`), with an image pinned by digest, config files and an activation mode; a release never changes once created.
- `03_fleets_and_devices` works out a device's desired state from its fleet, its override and its device type's default release; `device_reconcile` delivers it with each app's `revision`, and nudges the device when its change number changes.
- `qm_app_updates` installs, activates, checks and removes independent apps and leaves apps of class feature-on-demand alone; `safe_mode_approval` holds disruptive changes in safe mode behind two approvals and names them `app-...` and `os-...`.
- The QM agent reads the device's signals from the host agent every 2 s; the inventory has an empty `features` list.

## Requirements

The requirements are in `requirements.json`: features in a release and in the desired state, the operator's add and remove, entitlements, installing and staging on the device, signals, and removal.

## Design Decisions

1. **How does a release say that a feature has a signal?** An app of class feature-on-demand may carry `signal`, one `name=value` under the device-state service's rules for names and values. Why: releases already hold the feature as an app; one optional field is all that is new.
2. **Which features does a device hear of?** Those in its desired state, in full, and the names and signals of every other feature of its release, as `available_features`. Why: the device must know which signal belongs to a feature it does not have, to ask for it.
3. **When is a feature with a signal installed ahead?** When the operator added it with `--prestage` or the device is entitled to it. One the operator added without `--prestage` is installed when its signal first turns on. Why: the PRD's rule; pre-staging is what makes the start work offline.
4. **What does the device ask when a signal turns on for a feature it has not staged?** It sends the fleet service a feature request; the answer is `granted` when the feature is in the device's desired state (the operator added it or an entitlement holds), else the refusal `not-entitled`. Why: one question covers the operator's add and the entitlement, and the cloud stays the one that decides.
5. **Does stopping a feature because its signal turned off need approval?** No. Why: the device's own signal asked for it; the approvals guard changes the cloud asks for.
6. **How is a feature's stop named as a pending change?** `feature-<name>-stop`, kind `feature`. Why: there is one such change per feature, whatever its revision.
7. **When does an entitlement end?** At its `until`, an RFC 3339 time or a date, which then means the end of that day in UTC; the fleet service works out the desired state again within 60 s of it. Why: an end nobody acts on would leave the feature running.
8. **Is a grant checked against a release?** No: an entitlement is the device's right, and it takes effect for whichever release of the device lists the feature. `feature add` is checked against the release in force. Why: the PRD names `unknown-feature` for adding, and an entitlement may precede the release.
9. **What are a feature's states on the device?** `Active` (running), `Staged` (installed, not started), `Pending` with a reason, `NotEntitled`, and `Failed`. Why: the PRD's words, plus the failure every app can have.

## Dependencies

- `02_fleet_catalog`, `10_device_reconcile`, `11_qm_app_updates`, `13_safe_mode_approval` and what they build on.

## Glossary

- **feature**: An app of class feature-on-demand that a release lists.
- **signal**: A `name=value` pair of the device-state service; a feature's signal is on while the service holds that name with that value.
- **entitlement**: A device's right to a feature, granted by an operator, optionally until a date.
- **pre-staged**: Installed on the device and not started.
