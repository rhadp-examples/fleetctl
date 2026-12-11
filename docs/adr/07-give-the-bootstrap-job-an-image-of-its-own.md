# 07. Give the bootstrap Job an image of its own

Status: accepted (2026-12-11, package `06_fleet_service_openshift`)

## Context

On OpenShift the fleet service's first start is a one-time Job,
`fleetd-bootstrap`, which runs `fleetd bootstrap` and leaves the admin token
in the Secret `fleetd-admin-token`. The Deployment `fleetd` and the Job come
from the same Kustomize manifests (`deploy/openshift`), applied with
`oc apply -k`.

Applying the manifests again, unchanged or with another image, has to keep
the fleet service's state, change only what differs, and not run the Job a
second time. But a Job's pod template is immutable: once the Job exists, an
apply that changes anything in its template (the image, an environment
variable) is refused, and the whole upgrade fails. Deleting the Job after it
completed (`ttlSecondsAfterFinished`) or giving it a new name per apply would
let the apply through, but would run the Job again at every apply.

## Decision

- The base names two images: `fleetd`, the Deployment's, and
  `fleetd-bootstrap`, the Job's. An overlay sets both, to the same image at
  the first apply. An upgrade changes `fleetd` only; `fleetd-bootstrap` stays
  as the first apply set it.
- Nothing else an operator changes is in the Job's pod template: the Job reads
  `ADMIN_EMAIL` from the ConfigMap `fleetd-bootstrap`, generated without a
  hash suffix, so a changed address changes the ConfigMap and leaves the Job
  as it is.
- The Job has no `ttlSecondsAfterFinished` and a fixed name. It stays,
  completed, so that the next apply finds it unchanged and it does not run
  again.
- To change the Job anyway (another bootstrap image, another setting in its
  template), an operator deletes it first. The Job the next apply creates
  finds the Secret `fleetd-admin-token` and does nothing, so no second admin
  token is made.

## Consequences

- An upgrade is one `oc apply -k` with a new `fleetd` image: the Deployment
  rolls out, and the Job, the Secret and the database are left as they were.
- The overlay holds two image entries where one image is meant; the example
  overlay says which one an upgrade changes. A `fleetd-bootstrap` changed by
  mistake makes `oc apply` refuse the Job and exit non-zero; it still applies
  the other objects, the Deployment's new image included.
- The Job keeps running an old image's `fleetd bootstrap` if it is ever
  deleted and recreated without updating `fleetd-bootstrap`; since it then
  does nothing while the Secret exists, the old image does no harm.
- The rule is checked offline: `test/e2e/openshift_test.go` renders the e2e
  overlay with two images and asserts that only the Deployment differs.
