# How the fleet service keeps its state

> **Draft.** This document was written from the code as it stands. It
> describes what `fleetd` stores today, not a schema anyone promised to keep.
> Nothing outside the fleet service may read or write the database directly.

The fleet service keeps everything it knows in **one SQLite file**. There is
no second store, no cache that outlives a restart, and no state on a device
that the service cannot do without. Stop `fleetd`, copy that one file, start
it elsewhere, and the fleet is as it was. This document says what is in the
file, what is deliberately not, and the rules the tables follow. For what the
data *means* — fleets, releases, desired state — read
[architecture.md](architecture.md) and [desired-state.md](desired-state.md)
first; this is the layer underneath them.

## Contents

- [Where the state lives](#where-the-state-lives): the file, how it is opened,
  and what is kept outside it.
- [The resources](#the-resources): every thing the service keeps, and the
  tables it keeps it in.
- [The tables](#the-tables): every column, by owner.
- [Conventions](#conventions): the rules every table follows.
- [Stored or worked out](#stored-or-worked-out): what is a column and what is
  computed on the way out.
- [Change numbers](#change-numbers): the one counter the whole fleet shares.
- [Transactions](#transactions): the invariant that holds the schema together.
- [How the schema is made and changed](#how-the-schema-is-made-and-changed):
  creation, migration, and what that rules out.
- [What grows and what is cleaned up](#what-grows-and-what-is-cleaned-up).
- [Backup and restore](#backup-and-restore).
- [Open points](#open-points).

## Where the state lives

One SQLite file, named by `--db`, else `FLEETD_DB`, else apikit's
`database.path` from `config.toml`. On OpenShift it sits on the
`fleetd-data` volume at `/var/lib/fleetd`
([openshift.md](openshift.md#what-the-manifests-create)).

apikit opens it, and the fleet service takes the handle as it comes:

| Setting | Value | Why it matters |
|---|---|---|
| Driver | `modernc.org/sqlite` | pure Go; no cgo, so the fleet service image needs no SQLite library |
| `journal_mode` | `WAL` | readers do not block the writer; **two sidecar files**, `-wal` and `-shm`, live beside the database |
| `foreign_keys` | `ON` | enforced, but only apikit's own tables declare any (see [Conventions](#conventions)) |
| `busy_timeout` | 5000 ms | a write that meets the lock waits up to 5 s before it fails |
| `_txlock` | `immediate` | a transaction takes the write lock when it begins, not at its first write, so two changes cannot deadlock half-way |
| Pool | 4 connections | SQLite still admits **one writer at a time**: every change is serialized |

The single-writer limit is the shape of the whole design. A change that
touches many devices is one transaction, not many, and the service is one
process: there is no second `fleetd` writing the same file.

### What is *not* in the database

| What | Where it is | Why |
|---|---|---|
| The CA certificate and its private key | PEM files, `FLEETD_CA_CERT_FILE` / `FLEETD_CA_KEY_FILE`, read at each use | a key in the database would be in every backup and every copy |
| The CA certificates the service trusts | the PEM bundle `TrustedCAs`, polled every 60 s | replacing the CA is a file change, not an API call ([enrollment.md](enrollment.md#replacing-the-ca)) |
| The service's own certificates | files, or cert-manager Secrets | issued to the pod, not owned by the fleet |
| The admin token | written once to `admin_token` at the first start, then removed by the operator | `admin_config` holds its hash, never the token |
| The broker's connection, the outbox, the nudges in flight | memory | a nudge is worth nothing after a restart: the device asks for its desired state anyway |
| Metric recordings | the device, in QM | the fleet service stores the metrics **setting**, never a sample |
| Anything the registry front serves | `fleetreg`'s own process | the front reads the fleet service's API; it has no database |

## The resources

| Resource | Tables | Owner package |
|---|---|---|
| Users, API keys, personal access tokens, orgs, admin config | `users`, `api_keys`, `pats`, `orgs`, `org_members`, `admin_config` | apikit |
| Device types and releases — the catalogue of what may run | `device_types`, `releases` | `internal/catalog` |
| Fleets, devices, and the desired state worked out for each | `fleets`, `devices` | `internal/fleets` |
| The registry front the devices were last given | `registry_settings` | `internal/fleets` |
| The fleet-wide change counter | `fleet_changes` | `internal/fleets` |
| Enrollment tokens and enrollment requests | `enrollment_tokens`, `enrollment_requests` | `internal/enrollment` |
| The CA in force, and the overlap while it is replaced | `ca_overlap` | `internal/enrollment` |
| Changes a device holds back, and the decisions on them | `approvals`, `approval_forces`, `approval_forced` | `internal/approvals` |
| Features added to a fleet or a device, and entitlements | `feature_adds`, `entitlements` | `internal/features` |
| The audit log | `audit_entries` | `internal/audit` |
| The readiness probe's write test | `fleetd_health` | `internal/fleetd` |

Each package creates its own tables and is the only one that writes them.
Where one package must read another's rows inside a transaction, it calls an
exported function of the owner (`catalog.DeviceTypeExists`,
`catalog.ReleaseOfType`, `fleets.DeviceExists`) rather than writing the SQL
itself.

## The tables

Columns are given as they are declared. A suffix `_ns` is a time; see
[Conventions](#conventions).

### apikit's own tables

`users`, `api_keys`, `pats`, `orgs`, `org_members`, `admin_config`. The fleet
service does not touch them: apikit creates them when the database is opened
and serves authentication and permissions from them. `pats.permissions` holds
the permissions a personal access token carries, which include the fleet's own
([api.md](api.md#credentials)). These are the only tables with
`REFERENCES` constraints.

### The catalogue

**`device_types`** — a kind of device.

| Column | Type | Meaning |
|---|---|---|
| `name` | TEXT PK | the device type's name |
| `os_image_repository` | TEXT | where its OS images come from |
| `architecture` | TEXT | its one architecture |
| `default_release` | TEXT NULL | the release its devices run when nothing else names one |
| `created_ns` | INTEGER | creation time |

**`releases`** — an OS image and a set of apps, for one device type. A release
is **never changed once created**; a roll-out points a fleet at another one.

| Column | Type | Meaning |
|---|---|---|
| `name` | TEXT PK | unique across all device types, not just within one |
| `device_type` | TEXT | the type this release is for |
| `os_image_digest` | TEXT | the OS image, pinned by digest in the type's repository |
| `apps` | TEXT | JSON array of apps: name, class, image, config files, activation, minimum OS version, and the in-device signal of a feature |
| `created_ns` | INTEGER | creation time |

Index: `releases_device_type (device_type, name)`.

### Fleets and devices

**`fleets`** — a group of devices of one type, chosen by their labels.

| Column | Type | Meaning |
|---|---|---|
| `name` | TEXT PK | the fleet's name |
| `device_type` | TEXT | the one type its members are of |
| `selector` | TEXT | JSON object of label pairs; empty selects every device of the type |
| `release_name` | TEXT NULL | the release its members run; NULL leaves them on the type's default |
| `update_mode` | TEXT | `automatic` or `safe` |
| `config_values` | TEXT | JSON object filled into the apps' config files |
| `metrics_enabled` | INTEGER | 0 or 1 |
| `metrics_interval` | INTEGER | sampling interval, 1–10 seconds |
| `last_change` | INTEGER | the change number of the fleet's last change |
| `created_ns` | INTEGER | creation time |

Index: `fleets_device_type (device_type, name)`.

**`devices`** — one row per enrolled device. This is the widest table and the
centre of the model: it holds what an operator set, what the service worked
out from it, and what the device last reported, side by side.

| Column | Type | Meaning |
|---|---|---|
| `did` | TEXT PK | the device identity |
| `device_type` | TEXT | from its enrollment; never changes |
| `labels` | TEXT | JSON object; what fleet selectors match |
| `state` | TEXT | **always `enrolled`** — see [Stored or worked out](#stored-or-worked-out) |
| `fleet` | TEXT NULL | the fleet it was worked out into, NULL for none |
| `override_release` | TEXT NULL | set for this device alone, in place of its fleet's |
| `override_update_mode` | TEXT NULL | likewise |
| `metrics_enabled`, `metrics_interval` | INTEGER NULL | the device's own metrics setting; NULL while it has none and its fleet's holds |
| `conditions` | TEXT | JSON array of `{type, message}`: why the desired state is not what the fleet says |
| `desired` | TEXT | JSON: the worked-out desired state, with the change number it was worked out under |
| `actual` | TEXT NULL | the device's last report, **stored as it came**; NULL before the first |
| `last_seen_ns` | INTEGER NULL | when that report arrived; NULL before the first |
| `cert_not_after_ns`, `cert_ca` | INTEGER / TEXT NULL | when the certificate last issued to the device expires, and the SHA-256 fingerprint of the CA it is under |
| `last_change` | INTEGER | the change number of the device's last change. A report is **not** a change, and neither is a certificate |
| `created_ns` | INTEGER | when the device was added |

`desired` is stored, not recomputed per request: a device asking for its
desired state is answered from this column, so the answer cannot drift between
two asks. `actual` is kept verbatim, but not unconditionally: an inventory
over 256 KiB (`maxInventory`) is dropped whole and logged as `too-large`, as
is one that is not a JSON object or whose `did` is not the DID it was sent
under. So the column is bounded, and the table's worst case is 256 KiB per
device.

**`registry_settings`** — one row (`id = 1`), or none on a database never
started with a front. It is the registry front the devices were last given
image references for. At start, if the configured front differs from the
remembered one, **every** device gets a new change number, because every
device's image references are written for a particular front
([ADR 41](adr/41-rewrite-image-references-for-the-front-when-a-device-is-given-its-desired-state.md)).

| Column | Type | Meaning |
|---|---|---|
| `id` | INTEGER PK, `CHECK (id = 1)` | the single row |
| `public_url` | TEXT | where devices pull |
| `credential_url` | TEXT | where devices ask for a pull credential |

**`fleet_changes`** — one row (`id = 1`) holding `last`, the highest change
number issued. See [Change numbers](#change-numbers).

### Enrollment

**`enrollment_tokens`** — one-time tokens an operator issues; each admits one
enrollment request.

| Column | Type | Meaning |
|---|---|---|
| `id` | TEXT PK | the token's id, which is what the API shows |
| `token_hash` | TEXT UNIQUE | SHA-256 of the plaintext. **The plaintext is never stored**: it is shown once, at creation |
| `created_ns`, `expires_ns` | INTEGER | issued, and when it stops admitting |
| `revoked_ns` | INTEGER NULL | set when an operator revokes it |
| `used_by` | TEXT NULL | the DID of the request that used it |
| `used_ns` | INTEGER NULL | when it was used |

Index: `enrollment_tokens_created (created_ns, id)`.

**`enrollment_requests`** — **one row per DID**, which is why the primary key
is the DID and not a request id: a DID has one request at a time, and deleting
the device deletes it so the DID can enroll again
([ADR 05](adr/05-keep-one-enrollment-request-per-did-and-remove-it-with-its-device.md)).

| Column | Type | Meaning |
|---|---|---|
| `did` | TEXT PK | the device asking to join |
| `state` | TEXT | `pending`, `approved` or `rejected` |
| `device_type`, `architecture` | TEXT | what the device says it is |
| `csr` | TEXT | the certificate signing request, PEM |
| `token_id` | TEXT | the enrollment token it came with |
| `reason` | TEXT NULL | why an operator rejected it |
| `requested_ns` | INTEGER | when it arrived |
| `decided_ns` | INTEGER NULL | when an operator decided |
| `certificate` | TEXT NULL | the certificate issued on approval, PEM |

Indexes: `enrollment_requests_state (state)`,
`enrollment_requests_requested (requested_ns, did)`. At most `MaxPending`
(1000) requests may be pending at once.

**`ca_overlap`** — one row (`id = 1`): which CA the fleet service recorded as
current, and, while the CA is being replaced, the old one and the overlap's
window. It is in the database and not in memory precisely so that an overlap
survives a restart ([enrollment.md](enrollment.md#replacing-the-ca)).

| Column | Type | Meaning |
|---|---|---|
| `id` | INTEGER PK, `CHECK (id = 1)` | the single row |
| `current_ca` | TEXT | the CA in force |
| `old_ca` | TEXT NULL | the CA still accepted, while an overlap runs |
| `started_ns`, `ends_ns` | INTEGER NULL | the overlap's window |
| `reissue` | INTEGER | 1 while an overlap has ended and the server certificates are still to be issued anew |

### Approvals

What a device in update mode `safe` holds back, and what an operator decided
([ADR 21](adr/21-hold-disruptive-changes-on-the-devices-word-and-the-operators-stored-decision.md)).
The device is the source of truth for *which* changes are held; the service
stores them as reported and adds the decision.

**`approvals`** — PK `(did, change_id)`.

| Column | Type | Meaning |
|---|---|---|
| `did`, `change_id` | TEXT | the device and the held change it named |
| `kind`, `target`, `summary` | TEXT | as the device last reported them |
| `state` | TEXT | `awaiting-approval` or `denied` |
| `reason` | TEXT NULL | why the device holds it |
| `pending` | INTEGER | 1 while the device's **last** report still lists the change |
| `decision` | TEXT NULL | `approved` or `denied` |
| `decided_by` | TEXT NULL | the user, or `admin-token` |
| `decided_at` | TEXT NULL | RFC 3339 in UTC — a string, unlike every other time in the schema |

**`approval_forces`** — PK `did`: the change number of a device's desired state
that an operator forced.
**`approval_forced`** — PK `(did, change_id)`: the changes already reported to
the audit log as forced, so one force is logged once.

### Features and entitlements

**`feature_adds`** — PK `(scope, target, feature)`. `scope` is `fleet` or
`device`, `target` the fleet's name or the DID, and `prestage` 1 when the add
asked for the image to be pulled before it is needed. The rows go when their
fleet or device goes.

**`entitlements`** — PK `(did, feature)`. `until_ns` is when it ends (NULL for
open-ended), with `granted_by` and `granted_ns`. An entitlement past its end is
still a row until the entitlement pass removes it: that pass is the one place
an entitlement ends, so the devices it ends for are always told.

### The audit log

**`audit_entries`** — one entry per change an operator made through the REST
API, kept 90 days.

| Column | Type | Meaning |
|---|---|---|
| `id` | INTEGER PK AUTOINCREMENT | ascends in the order entries were made; the only surrogate key in the schema |
| `time_ns` | INTEGER | when |
| `user_id` | TEXT | who |
| `credential_kind`, `credential_id` | TEXT | `admin_token`, `api_key` or `pat`, and its id (empty for the admin token) |
| `action`, `resource` | TEXT | what was done, to what |
| `request_id` | TEXT | the request that did it |

Index: `audit_entries_time (time_ns)`. Entries are listed newest first, by a
cursor built on `(time_ns, id)`.

### Health

**`fleetd_health`** — one row (`id = 1`) with `checked_at`. The readiness probe
writes it and reads it back, so a database that can be read but **not written**
reports not ready ([api.md](api.md#probes)). It holds no fleet data.

## Conventions

- **Times are integers.** A column ending `_ns` is Unix nanoseconds UTC.
  Values come from an injected clock, never `time.Now` directly, so tests
  control them. The two exceptions are `approvals.decided_at` (RFC 3339) and
  apikit's own tables (RFC 3339 `TEXT`).
- **Natural keys.** A device type, a release, a fleet and a device are keyed by
  their names and DIDs. Only `audit_entries` has a generated id.
- **Lists and maps are JSON in a `TEXT` column** — labels, selectors, config
  values, conditions, a release's apps, a device's desired state and its
  report. Nothing queries inside them; they are read whole and decoded in Go.
- **State values are lowercase and hyphenated** (`enrolled`, `awaiting-approval`),
  and `NewStore` rewrites rows an older version wrote capitalized
  ([errata/lowercase_state_values.md](errata/lowercase_state_values.md)).
- **No foreign keys between the fleet's own tables.** Referential integrity is
  enforced in Go instead: a delete opens a transaction, asks every registered
  reference source whether anything still points at the row, and refuses with
  an `InUseError` naming what does. Deleting a device type checks its releases
  *and* the fleets and devices that name it. This is a deliberate trade — an
  `InUseError` can say *which* fleet is in the way, where a foreign key would
  only say the constraint failed — and it is only sound because the check and
  the delete share one transaction that holds the write lock.

## Stored or worked out

Not everything the API shows is a column, and the differences are deliberate.

| Shown | Stored? | How it is produced |
|---|---|---|
| A device's **state** (`enrolled` / `online` / `offline`) | the column exists but **always holds `enrolled`** | worked out at every read from `last_seen_ns` and the clock: online while the last report arrived under 180 s ago, offline after, enrolled while it has never reported. A device cannot "go offline" without something writing a row, so it is not written at all |
| A device's **fleet** | yes, `devices.fleet` | worked out from the selectors and the device's labels when anything that affects it changes, and written then — not recomputed per read |
| A device's **desired state** | yes, `devices.desired` | likewise. The answer a device is given is a column read, so two asks cannot differ |
| An **enrollment token's** state | no | derived from `used_by`, `revoked_ns` and `expires_ns`, in that order: used or revoked beats expired |
| A **feature's** availability | no | worked out from `feature_adds`, `entitlements` and the release's apps when the desired state is worked out |

The rule behind the table: anything that changes only because **time passed**
is derived at read; anything that changes because **something was written** is
worked out at write and stored. That is why there is no background job marking
devices offline, and why there *is* one ending entitlements — an entitlement
ending must change the devices' desired state, and that is a write.

## Change numbers

`fleet_changes` holds one number, `last`. Every change that could alter some
device's desired state takes the next one, **inside its own transaction**:

```sql
INSERT INTO fleet_changes (id, last) VALUES (1, 1)
ON CONFLICT (id) DO UPDATE SET last = last + 1
RETURNING last
```

Because the number is taken in the transaction that writes the change, a
number is only spent by a change that is actually committed, numbers only
grow, and no two changes share one. The first is 1. It is in the database, not
a counter in memory, so numbers go on growing across a restart.

The number appears in three places: `fleets.last_change`, `devices.last_change`
and the `change` field inside `devices.desired`. A device reports the change
number it has applied, and comparing that with the stored one is how you tell a
device has caught up ([desired-state.md](desired-state.md#change-numbers)). A
change that leaves every device as it is takes no number at all, so an
unchanged apply does not churn the fleet.

## Transactions

One invariant holds the whole schema together:

> **Every change that can affect a device's desired state works the affected
> devices out again, and writes them, in the same transaction as the change
> itself.**

So there is no window in which a fleet names a new release but its devices
still carry the old desired state, and no reconcile loop to fall behind.
Whoever made the change reads devices that already have it.

Three mechanisms serve it:

- **Hooks inside the transaction.** Deleting a device tells everything
  registered with `OnDeviceDelete` — the enrollment request goes with it —
  and an error from a hook undoes the deletion. Changing a device type's
  default release calls the fleets store from inside the catalog's
  transaction. A store that owns rows a working-out rests on, like the
  features store, hands the fleets store a reader rather than writing devices
  itself.
- **Notification after it.** Which devices got a new change number is kept per
  transaction and flushed once it has ended: committed, the `OnDesiredChange`
  functions are told and the broker nudges those devices; rolled back, nothing
  is told. Nudges are never sent from inside a transaction.
- **Catch-up at start.** `NewStore` works in whatever the last stop left
  half-done, before the service serves anything.

## How the schema is made and changed

There is no migration tool, no migration directory, and **no schema version
anywhere in the database**. Each store creates its tables with
`CREATE TABLE IF NOT EXISTS` when it is constructed, so a fresh database and
an existing one go down the same path at every start.

Changes to an existing schema are made in three ways, all of them forward-only
and all of them run at start:

1. **New table** — a new `CREATE TABLE IF NOT EXISTS`, which does nothing on a
   database that has it.
2. **New column** — `addColumns` reads `pragma_table_info`, adds what is
   missing with `ALTER TABLE … ADD COLUMN`, and leaves the rest. The columns
   for a device's report, its certificate and its metrics setting, and a
   fleet's metrics setting, all arrived this way. A column added to a table
   with rows must therefore be nullable or have a default, and the code must
   read the old shape: a device with no recorded certificate is given what its
   approved enrollment request says, the first time it can be worked out.
3. **Data fix-up** — a one-off `UPDATE` at start, such as lowercasing the
   states an older version capitalized. It is written so that running it on an
   already-fixed database does nothing.

What this rules out: **dropping or renaming a column, and downgrading.** An
older `fleetd` opening a newer database finds columns it does not read, which
is harmless, but it will not re-add what it does not know and will write rows a
newer version then reads as incomplete. Upgrade forward only, and take a backup
first.

## What grows and what is cleaned up

| Table | Grows with | Cleaned up |
|---|---|---|
| `audit_entries` | every change through the API | 90 days (`audit.Retention`); a purge runs at start and every 24 h |
| `entitlements` | grants | the entitlement pass, every 60 s, removes those past `until_ns` and works their devices out |
| `approvals` | ids a device reports | a device's rows that are no longer pending are dropped once it has more than 1024 ids |
| `approval_forced` | forced changes | the row goes when the force is logged |
| `enrollment_requests` | one per DID | deleted with the device |
| `devices.actual` | the size of the device's report | overwritten by each report, never appended; an inventory over 256 KiB is refused, so at most 256 KiB per device |
| `enrollment_tokens` | every token issued | **never removed** — see [Open points](#open-points) |
| `devices`, `fleets`, `device_types`, `releases` | operator action | operator action |

Nothing here is tuned for a fleet of a hundred thousand devices; it is tuned
for one writer and a database you can copy.

## Backup and restore

The unit of backup is the **file**, and with WAL on, that means the file *and
its `-wal` and `-shm` sidecars*. Copying only the main file while the service
runs gives you a database missing the most recent commits.

- **Cold:** stop `fleetd`, copy all three files, start it. Simple and exact.
- **Hot:** use SQLite's own backup (`.backup` or `VACUUM INTO`), which is
  consistent against a running writer. Do not `cp` a live database.
- **On OpenShift:** snapshot the `fleetd-data` PVC. Deleting the deployment
  deletes the volume and with it the whole fleet's state
  ([openshift.md](openshift.md#removing-a-deployment)).

**What a restore does not bring back:** the CA key and the trusted-CA bundle
are files outside the database, and the admin token lives in a Secret. A
database restored without them is a fleet whose devices it can no longer issue
certificates to. Back up all four together.

## Open points

These are known, and recorded here rather than in the code:

- **No schema version** ([#68](https://github.com/rhadp/fleetctl/issues/68)).
  Nothing in the database says which `fleetd` wrote it, so nothing can refuse
  a downgrade or warn about one. Adding a version row to a table of its own
  would be a small change and would make the forward-only rule enforceable
  instead of merely documented.
- **`enrollment_tokens` is never pruned**
  ([#69](https://github.com/rhadp/fleetctl/issues/69)). Used, revoked and
  expired tokens stay for ever. They are small and hashed, so this is a
  tidiness problem rather than a risk, but it is the one table with no bound
  and no owner.
- **One writer, one file.** There is no sharding, no read replica and no second
  `fleetd` on the same database. Scale is bounded by what one SQLite writer
  will take, and no measurement of that bound has been recorded.
