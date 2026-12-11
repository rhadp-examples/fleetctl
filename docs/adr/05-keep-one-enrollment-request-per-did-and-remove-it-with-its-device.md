# 05. Keep one enrollment request per DID, and remove it with its device

Status: accepted (2026-12-11, package `04_enrollment`)

## Context

A DID may enroll only while no request for it is `Pending` or `Rejected` and
no device has it; a deleted device must be able to enroll again with a new
token. Approval must leave either a complete device or nothing. The device
store (`internal/fleets`) owns devices and their transactions, and must not
import the enrollment package, which builds on it.

## Decision

- The table `enrollment_requests` holds at most one request per DID (the DID
  is its key). A new request for a DID that has one, in any state, is 409
  `did-in-use`, unless it is a repeat of that request.
- Deleting a device removes the enrollment request of its DID in the
  delete's own transaction: `fleets.Store.DeleteDevice` runs in a
  transaction and calls every hook registered with
  `fleets.Store.OnDeviceDelete`; the enrollment store registers one that
  deletes the row (`internal/enrollment/store.go`, `deviceDeleted`). An error
  of a hook undoes the delete.
- Approval adds the device with `fleets.Store.AddDeviceIn(ctx, tx, d)` inside
  the transaction that sets the request `Approved`; the certificate is issued
  before that transaction, so a signer that fails leaves nothing behind.

## Consequences

- After a device is deleted, its DID has no enrollment history in the fleet
  service; its token stays listed as `used` by the DID.
- A later package that refuses the DID of a deleted device has to keep that
  refusal elsewhere than in the enrollment request.
