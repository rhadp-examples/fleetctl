# The programs that run on a device

Everything that runs on a device is written in Rust and lives in one Cargo
workspace: `Cargo.toml` at the repository's root, one crate per directory
under `crates/`. This page describes the four programs the workspace builds
and how they talk to each other. Nothing in them names a vehicle: signals
are `name=value` data, and an app is whatever image a release names.

`make image` builds them into a device image, a bootc system with a QM
partition, and `make vm-run` boots a device from it in QEMU: see
[The device image](#the-device-image) and what follows it. They also run
where they are built, started by hand or by a test.

## The workspace

| Crate | What it is |
|---|---|
| `crates/device-state` | the program `device-state`, and as a library the client of its service |
| `crates/hostlink` | the link between the two agents: names, operations, payloads, the socket, the Zenoh configuration, and the asking side (`Link`) |
| `crates/host-agent` | the program `host-agent` |
| `crates/qm-agent` | the program `qm-agent` |
| `crates/metrics-keeper` | the program `metrics-keeper`, which keeps the host's recording of metrics within its limits, and as a library the look at a recording's archives that it and the QM agent share ([The host's metrics](#the-hosts-metrics)) |
| `crates/logline` | the log of the programs: one JSON object per line on stderr |
| `crates/testkit` | what the tests of the programs share: a device in a temporary directory, starting a program, reading its lines, signals |

`crates/ticker`, the demo workload, is no longer part of the workspace
(`exclude` in `Cargo.toml`): nothing builds or ships it, the device image
carries no workload, and it moves to a repository of examples
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).

`cargo build` at the root builds all of them; `make build` runs
`cargo build --workspace --release` after the Go builds and leaves the
programs under `target/release/`. `make check` runs, after `gofmt` and
`go vet` and at the same time as the Go tests, the targets `rust-fmt-check`
(`cargo fmt --all --check`), `rust-clippy`
(`cargo clippy --workspace --all-targets -- -D warnings`) and `rust-test`
(`cargo test --workspace`), one after the other; each can be run alone
([ADR 25](adr/25-run-the-go-tests-and-the-rust-checks-of-make-check-at-the-same-time.md)).

Where Rust is installed with rustup, `cargo` finds its toolchain under the
user's home directory. A run with another `HOME`, such as a check in a
clean environment, names the installation with `RUSTUP_HOME` and
`CARGO_HOME`.

Every program exits 2 for a mistake in how it was called or configured, 1
for a failure, and 0 when SIGTERM or SIGINT ends it, within 2 s
(`metrics-keeper` within 5 s: it finishes the archive it is deleting).
Each logs one JSON object per line on stderr, with `level`, `event` and the
event's fields.

## The device-state service

The service holds the device's signals in memory. A signal has no meaning
to it. Signals do not outlive the service: one that is started again holds
none.

```sh
device-state serve [--socket <path>]
device-state set <name>=<value>... [--socket <path>]
device-state get [--socket <path>]
```

The socket is `--socket`, else `$DEVICE_STATE_SOCKET`, else
`/run/device-state/device-state.sock`. The service creates the socket's
directory when it is missing and the socket with mode 0600, replaces a
socket file left by a service that is gone, and exits 1 when a running
service answers on the path.

`set` stores every pair it is given, replacing the value a name had, and
`get` reads; both print every signal the service holds as one JSON object,
the names in ascending order:

```sh
$ device-state set safe-to-update=true accessory=connected
{"signals":{"accessory":"connected","safe-to-update":"true"}}
```

An argument is split at its first `=`. A name is a lowercase letter
followed by up to 63 lowercase letters, digits and hyphens; a value is 1 to
256 characters with no control character. The service holds at most 256
signals.

| Outcome | Exit | stderr |
|---|---|---|
| `set` with no pair or an invalid one: nothing of the call is stored | 2 | names the argument |
| a `set` that would hold more than 256 signals: nothing of the call is stored | 1 | `device-state: too-many-signals: the service holds at most 256 signals` |
| no service answers on the socket within 2 s | 1 | `device-state service unreachable at <socket>` |

On the socket, each connection carries one request as one line of JSON,
`{"op":"get"}` or `{"op":"set","signals":{...}}`, and is answered with one
line: `{"signals":{...}}` or `{"error":{"type":...,"message":...}}`. The
service logs the names a `set` changed, never the values.

## The link between the host agent and the QM agent

The two agents exchange uProtocol messages over Zenoh on one Unix socket,
which the host agent listens on and the QM agent connects to: `--socket`,
else `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`. Neither side
uses a network address, and both have Zenoh's multicast and gossip scouting
off, so neither finds a peer its configuration does not name.

| | Authority | Entity | Version |
|---|---|---|---|
| host agent | `host` | 1 | 1 |
| QM agent | `qm` | 2 | 1 |

The DID is not the authority here: the QM agent learns the DID over this
link.

## The host agent

```sh
host-agent [--socket <path>] [--device-state-socket <path>] [--machine-id-file <path>] [--device-type-file <path>]
           [--host-metrics-file <path>]
           [--bootc <program>] [--systemctl <program>] [--skopeo <program>] [--state-dir <path>]
           [--boot-id-file <path>] [--pull-retry-seconds <n>] [--post-boot-timeout-seconds <n>]
```

The host agent answers these requests, the resources 1 to 6 of its entity,
and nothing else. Answers carry JSON.

| Resource | Operation | Answer |
|---|---|---|
| 1 | read status | `{"did":"<machine id>","architecture":"aarch64","device_type":"demo-a","os":{...},"qm":"running","os_update":null,"rolled_back_digest":null,"metrics":{"state":"inactive"}}` (or `x86_64`; `device_type` is `null` without a device-type file; `os`, `qm` and `metrics` are described below, `os_update` and `rolled_back_digest` under [The OS update](#the-os-update)) |
| 2 | stage, with `{"image":"<repository>@sha256:<64 hex>"}` | the update, `{"state":"staging","digest":"sha256:…"}` |
| 3 | activate, with `{"digest":"sha256:…"}` | the update, `{"state":"activating","digest":"sha256:…"}` |
| 4 | roll back | the update to the rollback image, `{"state":"ready-to-activate","digest":"sha256:…"}` |
| 5 | read signals | `{"signals":{...}}`, what the device-state service holds |
| 6 | drop | `{"digest":"sha256:…"}`, the image that was queued for the next boot and no longer is, or `{"digest":null}` when none was |
| any other | | status `PERMISSION_DENIED`, message `operation-not-allowed`, and a log line with the event `refused` and the `resource_id` |

Stage, activate, roll back and drop change the host's OS image or what it
boots next, each after checks of the host agent's own: see [The OS update](#the-os-update). Whatever a
request's payload says, the host agent runs only its own programs, with
arguments it has checked, and writes one file, `os-update.json` in its state
directory.

The DID is the content of the machine-id file (`--machine-id-file`, default
`/etc/machine-id`): 32 lowercase hexadecimal characters. A file that is
missing or holds anything else ends the host agent with exit 1 naming the
file, before it creates the socket.

The device type is the one line of the device-type file
(`--device-type-file`, default `/usr/lib/fleet/device-type`, which the device
image holds), read once at the start. Without the file the answer's
`device_type` is `null`. A file that exists and does not hold one name of the
catalog on one line (1 to 63 characters of `a-z`, `0-9`, `.`, `_` and `-`,
starting with a letter or a digit) ends the host agent with exit 1 naming the
file, before it creates the socket.

Read signals asks the device-state service (`--device-state-socket`, else
`$DEVICE_STATE_SOCKET`, else its default). When the service does not answer
within 2 s, the answer is the status `UNAVAILABLE` with the message
`device-state-unavailable`, and the other operations keep working.

Whether the image was built with host metrics is the host-metrics file
(`--host-metrics-file`, default `/usr/lib/fleet/host-metrics`, which the
device image holds with `on` or `off`), read once at the start. Only a file
that holds the one line `on` counts as on; `off`, a missing or unreadable
file and anything else count as off and do not stop the agent.

For every read status the host agent runs these programs of the host, side
by side, with these arguments and no others, and gives each 3 s:

| Program | Flag (default) | Answer |
|---|---|---|
| `bootc status --json` | `--bootc` (`bootc`) | `os` |
| `systemctl is-active qm.service` | `--systemctl` (`systemctl`) | `qm` |
| `systemctl is-active pmlogger.service`, only on an image built with host metrics | `--systemctl` (`systemctl`) | `metrics` |

`os` holds the image of each of the host's three slots, as bootc's
`status.booted`, `status.staged` and `status.rollback` name them: the
image's reference (`image.image.image`), its digest (`image.imageDigest`)
and its version (`image.version`, null for an image without one). A slot
that is null or left out is null:

```json
{"booted": {"image": "ghcr.io/ns/demo-a-os:2", "digest": "sha256:22…", "version": "2.0"},
 "staged": null,
 "rollback": {"image": "ghcr.io/ns/demo-a-os:1", "digest": "sha256:11…", "version": null}}
```

When `bootc` cannot be started, exits non-zero, does not end within 3 s (it
is killed) or prints anything that is not its status, `os` is
`{"state":"unknown","reason":"bootc-unavailable"}` and everything else of
the status is answered as usual. The host agent logs the event
`bootc-unavailable` (level `warn`, with `bootc` and a `reason`:
`not-started`, `failed`, `no-answer`, `not-read` or `no-status`, and for
`failed` the end of what bootc wrote to its standard error as `stderr`) when
that begins and `bootc-available` when it ends, not with every status.

`qm` is `running` when `systemctl` prints `active`, and `stopped` for
anything else, a `systemctl` that cannot be run included.

`metrics` is `{"state":"active"}` when the image was built with host
metrics and `systemctl` prints `active` for `pmlogger.service`, and
`{"state":"inactive"}` otherwise: on an image built without them (no call
names the logger), and for anything else `systemctl` prints, a non-zero exit
or a call that did not end in 3 s. An answer without the key, as from a host
agent of before, reads as `inactive`. The host agent never starts, stops,
restarts, enables or configures Performance Co-Pilot, and no check after an
OS update's boot looks at it: a logger that did not start costs the update
nothing ([The host's metrics](#the-hosts-metrics)).

At its end the host agent removes the socket file.

### The OS update

The host agent changes the OS image at the QM agent's request, with three
more calls of the host's programs:

| Program | Flag (default) | When | Limit |
|---|---|---|---|
| `skopeo inspect docker://<image>` | `--skopeo` (`skopeo`) | before an image is staged, to read its label `device.type` | 60 s |
| `bootc switch <image>` | `--bootc` | to stage an image beside the booted one | 1800 s |
| `bootc rollback` | `--bootc` | to queue the rollback image for the next boot | 60 s |
| `systemctl reboot` | `--systemctl` | to boot what is staged or queued | 60 s |

Where the update stands is `os_update` of every status, null while there is
none:

```json
{"state": "rolled-back", "digest": "sha256:33…", "reason": "health-check-failed", "failed_checks": ["app-unhealthy:clock"]}
```

`reason` and `failed_checks` are left out when there is none.

| State | Meaning | Reasons |
|---|---|---|
| `staging` | the label is being read or the image pulled | |
| `ready-to-activate` | `bootc switch` or `bootc rollback` has queued the image for the next boot | |
| `activating` | the reboot was asked for, or the image is booted and the check after the reboot runs | |
| `updated` | the image is booted and passed the check | |
| `failed` | nothing was staged | `type-mismatch`, `pull-failed`, `rollback-failed` |
| `rolled-back` | the host left the image again | `health-check-failed` with `failed_checks`, `boot-failed` |

**Stage.** The image has to be `<repository>@sha256:<64 lowercase
hexadecimal characters>`, the repository beginning with a letter or a digit
and holding only letters, digits and `.`, `_`, `-`, `/`, `:`. Anything else,
a payload without an `image` included, is refused with `INVALID_ARGUMENT`,
message `not-pinned`, and neither program is run. A pinned image is answered
`staging` at once; the rest follows in the background. The host agent reads
the image's label `device.type` and stages only an image whose label is the
device type of its device-type file: a label that is missing or another, or
a host without a device type, ends as `failed`, reason `type-mismatch`, and
`bootc` is not run. A label that cannot be read, or a `bootc switch` that
fails, is tried 3 times in all, after `--pull-retry-seconds` (default 5) and
then twice that, and ends as `failed`, reason `pull-failed`. The booted
image is untouched by all of it.

A stage request for the digest of the update that is there is answered with
that update, and starts anew only after `pull-failed` or `rollback-failed`.
One for another digest replaces the update, unless the first is `staging` or
`activating`: then it is refused with `ABORTED`, message `busy`.

**Activate.** For the digest that is `ready-to-activate`, the host agent
writes the digest, the booted digest and the host's boot id to
`os-update.json`, answers `activating`, and then runs `systemctl reboot`.
The boot id is the one line of `--boot-id-file` (default
`/proc/sys/kernel/random/boot_id`, which the kernel fills anew with every
boot); a file that cannot be read, or is empty, is a boot id that is not
known. Any other request is refused with `FAILED_PRECONDITION`, message
`not-staged`: no digest, another digest, nothing staged, an image still
`staging`. When the file cannot be written, the request is refused with
`INTERNAL`, message `state-not-written`, and no reboot is asked for. A repeated request for the digest that is `activating` is
answered again and reboots no second time.

When `systemctl reboot` fails or does not end within its limit, the update
is `ready-to-activate` again, so that the next activate request runs it again,
and `os-update.json` keeps the digest as pending: if the host reboots all
the same, the image is checked as after any activation.

**Drop.** A drop request takes back what is queued for the next boot, so
that the host boots the image it runs. bootc 1.17.5 has no command for
that, and `bootc switch` to the booted image is refused and drops nothing;
`bootc rollback` does it:

- A rollback image that is queued (`status.rollbackQueued`) is taken back
  with one `bootc rollback`, which undoes the first.
- A staged image is dropped with two: the first discards the staged image
  and queues the rollback image, the second undoes that.
- A host with a staged image and no rollback image, one that never updated,
  cannot drop it: the request is refused with `FAILED_PRECONDITION`,
  message `no-rollback-image`, and the image stays staged.
- With nothing queued, nothing is run and the answer names no digest.

A `bootc rollback` that fails is answered with `INTERNAL`, message
`drop-failed`; after the first of two, the rollback image is then the one
queued, and the next drop request takes it back. While an image is `staging`
or `activating`, or another drop is being answered, the request is refused
with `ABORTED`, message `busy`. Once an image is dropped, the update of it
is no longer told, an activate request for it is refused with `not-staged`,
and it can be staged again.

**A boot nobody asked for.** Once an image is queued for the next boot, by a
stage or a roll back request, `os-update.json` names it as `staged`, with
the booted digest and the host's boot id. A host that reboots then, with no
activate request, boots that image all the same. A host agent that starts
with such a record looks at what is booted:

- The image of the record is booted: it is checked as after an activation,
  with the same time, the same three checks, and the same way back when
  they fail. The record becomes `pending` for as long as the check runs.
- Another image is booted and the image is still what bootc boots next: the
  update is `ready-to-activate`, and the record names the boot the host is in
  now. That holds after a reboot too: bootc lists a staged image as staged
  after a power cut, when the host never tried it, as it does for one the
  bootloader gave up on, so a host agent that did not ask for the reboot
  does not tell the image as one that did not boot.
- Else the image is queued no more: the record goes, and no update is told.

**After the reboot.** A host agent that starts with a digest it was about to
boot looks at what is booted:

- Another image is booted, and the host's boot id is the one the file
  names: the host never rebooted. Nothing is pending any more. The update is
  `ready-to-activate` when the digest is still what bootc boots next, its
  staged image, or its rollback image while `status.rollbackQueued` is
  true; else there is none. No program is run.
- Another image is booted, and the boot id is another one or not known, in
  the file or now: the bootloader did not get the new image up and returned
  to the one before. The update is `rolled-back`, reason `boot-failed`, and
  no program is run. bootc still lists such an image as staged, which is
  why the boot id decides.
- A third image is booted, neither the pending one nor the one booted when
  the file was written, in another boot: another image was staged in the
  pending one's place and the host rebooted into it. Nothing is pending any
  more, there is no update, and the pending image was not left: it can be
  staged again. No program is run. With either digest not known, the case
  above holds.
- The image is booted: for `--post-boot-timeout-seconds` (default 300) from
  its start, at once and then every 2 s, the host agent checks that
  `systemctl is-active qm.service` prints `active`, that the QM agent has
  sent it a request since the start, and that the QM agent's last read
  status named no platform-bound app that is not healthy. When all three
  hold, the update is `updated`. When the time ends first, it runs `bootc
  rollback`, writes the digest as rolled back with the reason
  `health-check-failed` and the checks that failed (`qm-not-running`,
  `qm-agent-not-connected`, `app-unhealthy:<name>`), and runs `systemctl
  reboot`; after that reboot the update is `rolled-back` with them. Nothing
  of this asks QM, the fleet service or a person.

The device image's bootloader gives a new image 7 tries to boot before it
returns to the one before.

**The apps' health.** A read status request may carry
`{"platform_apps":[{"name":"clock","healthy":true}]}`. The host agent
keeps the list of the last read status for the check after a reboot and
uses it for nothing else; a request without the list names no apps, and the
status is answered the same either way.

**The image the host left.** While a digest is recorded as rolled back,
every status names it as `rolled_back_digest`, and a stage request for it,
and a roll back request that would boot it, is refused with
`FAILED_PRECONDITION`, message `rolled-back`. The record goes when another
digest is `updated`.

**Roll back.** With a rollback image and nothing `staging` or `activating`,
the host agent runs `bootc rollback` and answers `ready-to-activate` with the
rollback image's digest; an activate request for that digest boots it.
`bootc rollback` run a second time would queue the booted image again, so a
request that finds the rollback image already queued runs nothing and
answers the same: when the update is `ready-to-activate` for that digest, and
when bootc's `status.rollbackQueued` is true, which a host agent that was
started again reads instead of the update it has forgotten (a status
without the key reads as false). Without a rollback image the request is refused with `FAILED_PRECONDITION`,
message `no-rollback-image`; while an update is `staging` or `activating`,
with `ABORTED`, `busy`.

While `bootc` does not tell its status, activate and roll back are refused
with `UNAVAILABLE`, message `bootc-unavailable`.

**The state file.** `os-update.json` in `--state-dir` (default
`/var/lib/host-agent`, made when the file is first written) is written
whole, by a rename:

```json
{"pending": {"digest": "sha256:33…", "booted_digest": "sha256:22…", "boot_id": "6c0b9f0e-…"},
 "rolled_back": {"digest": "sha256:44…", "reason": "boot-failed", "failed_checks": []},
 "staged": {"digest": "sha256:55…", "booted_digest": "sha256:22…", "boot_id": "6c0b9f0e-…"}}
```

`pending` is the digest the host agent was about to boot, the one that was
booted then and the host's boot id then (null when it was not known). It is
null once a host agent that started has seen what is booted and the update
is settled, and not before: a `systemctl reboot` that failed leaves it.
`rolled_back` is the image it left, or null. `staged` is the image the host
agent queued for the next boot and was not asked to boot, in the form of
`pending`; the key is left out when there is none, and it goes when the
image is activated, dropped, or no longer what bootc boots next. `updated` is not kept: a host agent that starts on an image
that passed its check tells no update.

| Event | Level | When |
|---|---|---|
| `refused` | warn | a request was refused; with `operation` and `reason`, and for `type-mismatch` both device types |
| `staging`, `staged` | info | an image's staging began, and `bootc switch` succeeded |
| `program-failed` | warn | a `bootc switch`, `bootc rollback` or `systemctl reboot` exited other than 0; with `program`, `args`, `code` (null when a signal ended it) and `stderr`, the last 4096 bytes of what it wrote to its standard error. The line that tells what that means for the update follows it |
| `stage-retry`, `stage-failed` | warn | an attempt failed, and the last one |
| `activating`, `rebooting` | info | the state file is written, and the reboot is asked for |
| `never-booted` | warn | a host agent started with a pending digest in another boot, on an image that is neither that one nor the one booted then; with `booted_digest` |
| `not-rebooted` | info | a host agent started with a pending digest in the boot the file names; with `queued`, whether bootc still boots the digest next |
| `post-boot-check`, `updated` | info | the check after a reboot began, and passed |
| `post-boot-check-failed`, `rolled-back` | warn | the check's time ended, and an image was left |
| `booted-unasked` | warn | a host agent started on the image its file names as queued: the host rebooted into it and nobody had asked; the check follows |
| `queued-image` | info | a host agent started with a queued image on another image; with `queued`, whether bootc still boots the digest next |
| `dropped` | info | a drop request took back what was queued; with the digest |
| `drop-failed` | error | a `bootc rollback` of a drop request failed; with `run` and `of` |
| `rollback-queued` | info | the `bootc rollback` of a roll back request succeeded, or, with `already`, bootc told the rollback image as queued and nothing was run |
| `rollback-failed`, `reboot-failed`, `state-not-read`, `state-not-written` | warn or error | a program or the state file failed |

## The QM agent

```sh
qm-agent [--socket <path>] [--answer-limit-seconds <n>] [--ask-again-seconds <n>] [--poll-interval-seconds <n>]
         [--seed-dir <path>] [--state-dir <path>]
         [--outcome-interval-seconds <n>] [--rejected-interval-seconds <n>] [--retry-cap-seconds <n>]
         [--renewal-limit-seconds <n>]
         [--inventory-interval-seconds <n>] [--reconcile-interval-seconds <n>]
         [--units-dir <path>] [--health-timeout-seconds <n>] [--pull-retry-seconds <n>]
         [--metrics-dir <path>] [--metrics-look-seconds <n>] [--metrics-max-megabytes <n>]
         [--metrics-max-age-seconds <n>] [--metrics-min-free-megabytes <n>]
```

The QM agent reads the host agent's status and signals, enrolls the device
with the seed it was given, and from the approval on holds the device's one
connection to the cloud, to the MQTT broker. Over that connection it sends
the device's inventory and asks for the device's desired state, and it
brings the apps in QM to the revisions that desired state names and asks
the host agent for the OS image it names. It listens
on nothing, and opens no network connection but to the seed's endpoint and
to the broker.

### The link to the host agent

It asks the host agent for its status and its signals every 2 s, for as long
as it runs, keeps the last answers for the inventory, and logs an answer
when it differs from the one it logged last:

```json
{"architecture":"aarch64","device_type":"demo-a","did":"0123456789abcdef0123456789abcdef","event":"host-status","level":"info","os":{"booted":{...},"staged":null,"rollback":null},"qm":"running","os_update":null,"rolled_back_digest":null,"metrics":{"state":"inactive"}}
{"event":"signals","level":"info","signals":{"accessory":"connected","safe-to-update":"true"}}
```

When the host agent does not answer within 5 s, or the socket cannot be
connected in that time, it logs the event `host-agent-unreachable` with
level `warn`, keeps running, holds nothing of the host for known, and asks
again over a new connection after 10 s. A read signals answered
`UNAVAILABLE` is logged as `signals-unavailable` (once, until the signals
are told again); the status is kept all the same.

The three waits are options, whole seconds of at least 1:
`--answer-limit-seconds` (default 5), `--ask-again-seconds` (default 10) and
`--poll-interval-seconds` (default 2). The agent's own tests shorten them; a
device keeps the defaults.

With every read status it sends the platform-bound apps and whether each is
healthy, `{"platform_apps":[{"name":"clock","healthy":true}]}`, which the
host agent needs after a reboot into a new OS image.

### The OS image

In every round of its questions the agent compares the OS image of its
desired state (`os_image`, `<repository>@sha256:<digest>`) with the host
agent's status, and sends one request at most:

- Nothing, when the digest is the one being staged, or the one the host
  left again (`rolled_back_digest`).
- Drop, when the desired state names no OS image, or the digest is the
  booted one, and the host still has an image queued for the next boot: a
  staged one, or one it tells as `ready-to-activate`. Without anything queued,
  nothing. Nothing is dropped while there is no desired state at all, and
  nothing while the host agent stages or activates an image.
- Nothing, for a reference that is not pinned by digest: it is reported as
  `failed`, reason `not-pinned`, and never reaches the host agent.
- Roll back, when the digest is the rollback image's.
- Stage, for any other digest, unless the host agent is staging or
  activating another image, or cannot read its OS images: then nothing is
  asked in that round, and the second shows as `failed` with the host's
  reason while it lasts.
- Activate, once the host agent tells the digest as `ready-to-activate` and
  the device's update mode is `automatic`. In update mode `safe` the image
  stays staged and is reported as `awaiting-approval`, or `denied`, until
  the operator and the device have approved the reboot or the desired state
  carries `force` ([Approvals](#approvals)); each round decides anew. An
  activation that was forced is told as `"forced": true` in `os_update`,
  and the digest is kept in the file `os-forced` of the state directory, so
  that the agent that starts after the reboot still says it.

A request the host agent refuses is reported as `failed` with the refusal's
message as the reason (`busy`, `rolled-back`, `not-staged`,
`no-rollback-image`, `bootc-unavailable`, `state-not-written`). A refused
activate is reported so for that round only: while the host agent still
tells the digest as `ready-to-activate` and the mode is `automatic`, a later
round sends it again. After a refused stage or roll back, and for an image
that failed, the agent does not ask again until it takes a desired state in
again. For the image the host left it does not ask at all while the host
agent names it as `rolled_back_digest`. A refused drop (`no-rollback-image`,
`drop-failed`, `busy`, `bootc-unavailable`) changes nothing in the report,
whose `os.staged` still names the image; it is logged, and sent again only
once a desired state is taken in again.

| Event | Level | When |
|---|---|---|
| `os-stage`, `os-roll-back`, `os-activate`, `os-drop` | info | the request was sent |
| `os-request-refused` | warn | the host agent refused it; with the reason |
| `os-request-unanswered` | warn | it was not answered; it is sent again |
| `os-update` | info | what the inventory says of the update changed |

### Enrolling

The seed is the three files `endpoint` (an `https://` URL), `ca.crt` and
`token` in `--seed-dir` (default `/etc/fleet/seed`). With a seed, a device
type in the host agent's status and no certificate of its own, the agent
makes an ECDSA P-256 key, stores it, and sends `POST <endpoint>/enroll/requests`
with the token, the DID, the device type, the architecture and a certificate
request for the key ([enrollment.md](enrollment.md)). It trusts only the
seed's `ca.crt`, and sends nothing to a server whose certificate does not
verify under it. Then it asks for the outcome with the signed
`GET <endpoint>/enroll/requests/<did>` every `--outcome-interval-seconds`
(default 10) until the request is approved.

| Event | Level | When | Fields |
|---|---|---|---|
| `enrollment-requested` | info | the fleet service took the request | `did` |
| `enrolled` | info | the outcome is `approved` and what it holds is stored | `did`, `broker` |
| `enrollment-rejected` | warn | the outcome is `rejected`; logged once per rejection, and the agent asks again every `--rejected-interval-seconds` (default 300), so a reopened and approved request still reaches it | `reason` |
| `enrollment-refused` | error | the request was refused, as a revoked or used token is with 401 `invalid-enrollment-token`; logged once, and nothing more is sent until the seed holds another token, by an agent that is started again either | `status`, `error_type`, `message` |
| `fleet-service-unreachable` | warn | no connection, a certificate that does not verify, or an answer the agent retries; the waits are 1 s, 2 s, 4 s and so on up to `--retry-cap-seconds` (default 300) | `reason` (`connect`, `untrusted-certificate`, `status-<code>` or `invalid-answer`), `retry_seconds`, `error` |
| `not-enrolled` | info | the agent cannot enroll; it looks again every 10 s and logs when the reason changes | `reason`: `no-seed`, `incomplete-seed` with the `file`, or `device-type-unknown` |

A device that cannot enroll behaves as one without the fleet: it reads the
host agent's status and signals and holds no network socket.

The agent keeps what it got in `--state-dir` (default `/var/lib/qm-agent`,
mode 0711, so that Performance Co-Pilot's logger can reach the
configuration the agent writes under `metrics/`, see [Metrics](#metrics)),
each file with mode 0600 but that configuration, `metrics/pmlogger.config`,
which has mode 0644 in a directory of mode 0755:

| File | Content |
|---|---|
| `device.key` | the device's key, PKCS#8 PEM; written before the request is sent |
| `device.csr` | the certificate request for the key, PEM, as it is sent; written before the request is sent |
| `request.sha256` | the SHA-256 of the token the certificate request is sent with, 64 hexadecimal characters; written before the request is sent |
| `device.crt` | the device's certificate, PEM; its common name is the DID |
| `ca.crt` | the CA certificates of the approved outcome, or of the last renewal's answer, PEM |
| `device.key.next`, `device.crt.next`, `ca.crt.next` | a new key, certificate and CA certificates the agent is not connected with yet ([below](#renewing-the-certificate)) |
| `broker` | the broker's address as the fleet service gave it, `tls://host:port` |
| `token.sha256` | the SHA-256 of the token the request was sent with, 64 hexadecimal characters; written when the fleet service has taken the request |
| `refused.sha256` | the SHA-256 of the token the fleet service refused, 64 hexadecimal characters |
| `desired.json` | the desired state the device last took in, as the fleet service answered it ([below](#the-desired-state)) |

What the state directory holds counts for one token. Until the fleet service
has answered the request, the agent sends the stored request again
unchanged, after a restart as well: the fleet service takes a request for a
token that is used up only as a repeat of the one that used it, so a request
whose answer was lost is not refused. Started with a key, no certificate and
the token whose request was taken, the agent asks for the outcome and sends
no new request. When the seed holds another token, at the start or when the
broker refuses the device, it discards the files and enrolls with a new key:
that is how a deleted device joins again.

On a device the state directory is QM's `/var/lib/qm-agent`, mounted into
the agent's container, so it outlasts the container and an update of the OS
image.

### The connection to the broker

With a certificate and a broker address, the agent connects to the broker as
a uProtocol MQTT 5 transport (`up-transport-mqtt5`, off-vehicle mode) whose
authority and MQTT client id are the DID, with `device.crt` and `device.key`,
trusting the certificates of the stored `ca.crt` and no others. The
connection is up within 30 s of the operator's approval and within 10 s of a
start with a stored certificate. A device may publish on `<did>/fleet` and
subscribe to `fleet/<did>` ([broker.md](broker.md)): what it sends and takes
there is the inventory and the desired state, below.

| Event | Level | When | Fields |
|---|---|---|---|
| `connected` | info | the broker admitted the device | `did`, `broker` |
| `broker-unreachable` | warn | the broker cannot be reached, the connection was lost, or the broker did not take the agent's subscription within 5 s and the agent gave the connection up; the agent tries again after 1 s, 2 s, 4 s and so on up to `--retry-cap-seconds` | `reason` (`connect`, `connection-lost`, `not-listening`, `invalid-address` or `client`), `retry_seconds`, `error` |
| `broker-refused` | warn | the broker answered and refused the connection: the device counts as not enrolled. The agent keeps its key and certificate, keeps trying with the same waits, sends nothing to the fleet service, and looks at its seed's token every 10 s | `broker`, `retry_seconds` |
| `broker-unknown` | warn | the device is enrolled and its approval named no broker; logged once. The agent connects to nothing and looks at its seed's token every 10 s | `did` |

The broker's certificate must be under the stored CA and name the host or
the address the device connects to; a server that fails either is
`broker-unreachable` with the reason `connect`, and no MQTT is sent to it
([ADR 13](adr/13-build-the-mqtt-transport-from-a-copy-that-checks-the-brokers-name.md)).

Two things differ from what one might expect
([ADR 12](adr/12-reconnect-to-the-broker-in-the-qm-agent-not-in-the-mqtt-transport.md)):
every refusal of the broker is `broker-refused`, since the MQTT client does
not tell the reason; and a loss the transport repairs by itself within
250 ms is not logged.

### Renewing the certificate

The agent replaces its certificate by itself, without an enrollment. It
looks at the stored `device.crt` whenever a connection has its listener and
once an hour after, and renews when less than 30 days are left of it, or at
once when the fleet service tells it to: a notification from
`//fleet/1/1/8002` to the device's resource 0 with the payload exactly
`{"renew": true}`. A renewal:

1. makes a new ECDSA P-256 key and sends a request to the method
   `//fleet/1/1/3` with `{"csr": "<PEM>"}`, a certificate request for that
   key with the DID as common name, and waits `--renewal-limit-seconds`
   (default 60, also the request's time to live) for the answer
   ([enrollment.md](enrollment.md#renewing-a-certificate));
2. takes only an answer that is exactly `{"certificate", "ca_certificates"}`
   with one certificate for the DID and the new key and at least one CA
   certificate, and writes the three beside what it has, as
   `device.key.next`, `ca.crt.next` and `device.crt.next`;
3. closes its connection and connects with the new files; once the broker
   admitted it, renames them over `ca.crt`, `device.key` and `device.crt`.
   From then on it trusts exactly the CAs of the answer.

Whatever fails leaves the agent with the key and certificate it had: no
answer in time, an answer with an error status, an answer it cannot take,
new files it cannot write, or a broker that refuses the new certificate,
after which it removes the new files and connects with the old ones. It then
asks again after 1 s, 2 s, 4 s and so on up to `--retry-cap-seconds`, with a
new key each time, and goes on reporting and reconciling meanwhile. Being
told to renew while a renewal is under way or waits out a back-off starts no
second one.

A broker that gives the new files no answer says nothing about the
certificate, and it may be the new files that keep the agent from it, as CA
certificates do that the broker's certificate is not under. The agent logs
`broker-unreachable` with `retry_seconds` 0 and tries the old files at once.
When the broker admits those, the renewal failed with the reason
`broker-unreachable-with-new`: the new files are removed, the agent stays
connected as before and asks again with its back-off. When the broker gives
the old files no answer either, it is not there: the agent keeps both, and
tries the new and then the old files after each wait of its back-off, until
one of the two connects. A device is never left offline with a key and
certificate in its state directory that the broker admits.

After a renewal the agent looks at the certificate's expiry next an hour
later, not at the next connection, which the renewal itself causes: a new
certificate that is due already, because the signer issues certificates of
less than 30 days or the device's clock is ahead, is renewed once an hour
and not in a loop. Being told to renew still renews at once.

The three renames are not one step. Before every attempt to connect with the
files it has, the agent finishes a rename that had begun, so that
`device.key` and `device.crt` are always a pair. When it starts to hold its
connection, new files that are whole (a key, one certificate for that key
and the DID, and at least one CA certificate) are what an agent left that
was stopped between the answer and the connection: the fleet service has
recorded that certificate, so the agent connects with them first, as in
step 3, and logs `certificate-renewed` or `renewal-failed` as for a renewal
of its own. New files that are anything else are removed.

| Event | Level | When | Fields |
|---|---|---|---|
| `renewal-requested` | info | the broker took the request for a new certificate | `did` |
| `certificate-renewed` | info | the agent is connected with the new certificate and keeps it | `did`, `not_after` (RFC 3339, UTC) |
| `renewal-failed` | warn | a renewal did not end with a new certificate | `did`, `reason` (`no-answer`, `status-<CODE>` such as `status-UNAVAILABLE`, `invalid-answer`, `wrong-certificate`, `broker-refused`, `broker-unreachable-with-new`, `connection-given-up`, `not-kept`, `no-key`), `retry_seconds`, and with `not-kept`, for new files that could not be written, `error` |
| `certificate-unreadable` | warn | the stored certificate cannot be read; logged once, and the agent renews only when told | `did`, `reason` |
| `renewal-not-kept` | error | the new files could not be renamed over the old ones once the agent was connected with them; the rename is finished before the next attempt to connect | `reason` |

A device whose certificate expired, or is under a CA the broker no longer
trusts, cannot renew: the broker refuses it, the agent logs `broker-refused`
and behaves as any refused device, and only a new token in its seed, after
the operator deleted the device, brings it back
([enrollment.md](enrollment.md#replacing-the-ca)).

### The inventory

The inventory is what the device tells the fleet service of itself: one JSON
object, sent as a uProtocol notification from the device's resource
`//<did>/2/1/8001` to the fleet service's `//fleet/1/1/0`. The fleet service
keeps the last one whole and shows it as the device's `actual`
([api.md](api.md#devices)).

```json
{"did": "0123456789abcdef0123456789abcdef",
 "sent_at": "2026-12-11T09:40:00.123456Z",
 "desired_change": 7,
 "update_mode": "automatic",
 "os": {"booted": {"image": "ghcr.io/ns/demo-a-os:2", "digest": "sha256:22…", "version": "2.0"}, "staged": null, "rollback": null},
 "os_update": {"state": "updated", "digest": "sha256:22…", "reason": null, "failed_checks": []},
 "qm": "running",
 "signals": {"state": "known", "values": {"safe-to-update": "true"}},
 "apps": [{"name": "clock", "class": "independent", "revision": "sha256:5c…",
           "image_digest": "sha256:aa…", "image_revision": "1f0e9d2", "config_digest": "sha256:9d…",
           "unit_state": "active", "health": "healthy",
           "update": {"state": "updated", "reason": null, "revision": "sha256:5c…", "failed_revision": null}}],
 "changes": [{"id": "app-clock-7a1b2c3d4e5f", "kind": "app", "target": "clock",
              "summary": "restart clock for revision 7a1b2c3d4e5f",
              "state": "awaiting-approval", "reason": "device-not-safe",
              "operator": "approved", "device": "not-safe"}],
 "features": [{"name": "clock-ondemand", "state": "staged", "reason": null,
               "signal": "accessory=connected", "revision": "sha256:3e…",
               "update": {"state": "updated", "reason": null, "revision": "sha256:3e…", "failed_revision": null},
               "unit_state": "inactive", "health": "none"}],
 "metrics": {"qm": {"state": "active", "interval_seconds": 5, "reason": null},
             "host": {"state": "active"}}}
```

| Key | Content |
|---|---|
| `did` | the device's DID |
| `sent_at` | when it was sent, RFC 3339 in UTC |
| `desired_change`, `update_mode` | the change number and the update mode of the desired state the device last took in; `0` and `automatic` before the first. `desired_change` is never later than the change `apps` and `os_update` were worked out for: a desired state the device took in is named once its reconcile has reported, a round with the host agent has looked at its OS image and `metrics.qm` tells of its metrics setting, so an inventory that names change N lists the apps, the OS update and the collection of N |
| `os` | the host agent's `os`, as it answered it |
| `os_update` | null, or where the update to the desired state's OS image stands: `state` (`staging`, `ready-to-activate`, `activating`, `updated`, `failed`, `rolled-back` as the host agent tells them, `failed` as the QM agent found it for a reference that is not pinned, a refused request or a host whose OS images cannot be read, or `awaiting-approval` or `denied` for a staged image the device holds in update mode `safe`), `digest` (null for a reference that names none), `reason` and `failed_checks`, and `"forced": true` for an activation that was forced: see [The OS image](#the-os-image) |
| `qm` | `running`, `stopped`, or `unknown` |
| `signals` | `{"state":"known","values":{...}}` with every signal the device-state service holds, by name, or `{"state":"unknown","reason":"device-state-unavailable"}` |
| `changes` | the entry `{"kind":"desired-state","state":"failed","reason":"invalid-desired-state"}` while the fleet service's last answer was no desired state the device could take in, then one entry for each change the device holds back in update mode `safe`, the apps' before the OS image's: see [Approvals](#approvals) |
| `apps` | one entry for each app of class platform-bound or independent that the desired state names, whose removal waits in update mode `safe`, or that QM runs from a unit of the OS image: see [The apps](#the-apps) |
| `features` | one entry for each feature of the desired state that is installed, asked for or refused, and for one whose stop waits in update mode `safe`: see [Features](#features) |
| `metrics` | where the recording of resource metrics stands, read by the waits of the metrics commands and tools ([cli.md](cli.md#fleets-and-devices), [mcp.md](mcp.md#waiting-for-metrics)): `metrics.qm` is `{"state": "active", "inactive" or "failed", "interval_seconds": <n or null>, "reason": <a string or null>}` (see [Metrics](#metrics)), and `metrics.host` the host agent's `metrics`, `{"state": "active"}` or `{"state": "inactive"}`, or `{"state": "unknown", "reason": "host-agent-unreachable"}` while the host agent is silent (see [The host's metrics](#the-hosts-metrics)); never a metric's value |

While the host agent is silent, `os`, `signals` and `metrics.host` are
`{"state":"unknown","reason":"host-agent-unreachable"}` and `qm` is
`unknown`: nothing of the host is told as known from an earlier answer. The
agent names signals as it holds them and knows none from another.

It is sent when a connection to the broker begins, within 5 s of a change of
its content (anything but `sent_at`), and every
`--inventory-interval-seconds` (default 60) when nothing changed. Without a
connection nothing is sent or kept for later; the next connection begins
with an inventory.

| Event | Level | When | Fields |
|---|---|---|---|
| `inventory-sent` | info | the broker took an inventory | `did`, `why` (`connected`, `changed` or `interval`) |
| `inventory-not-sent` | warn | an inventory could not be sent over a connection that is up; it is sent again after 5 s, and a change in between waits for that | `did`, `reason` |

### The desired state

The agent asks the fleet service for the device's desired state
([desired-state.md](desired-state.md#delivering-it-to-the-device)) when a
connection to the broker begins, when the fleet service nudges it, and when
it has not asked for `--reconcile-interval-seconds` (default 900). The
request goes from `//<did>/2/1/0` to the fleet service's method
`//fleet/1/1/1`, and the answer has 5 s.

An answer is taken in whole or not at all. One that is the desired state's
whole shape, with no key missing, none unknown and every value of its type,
is kept in memory and, as it was answered, in `desired.json` of the state
directory (mode 0600), and the next inventory names its `change` and its
`update_mode`. Any other answer changes nothing the device holds: the event
`invalid-desired-state` is logged, and the inventory's `changes` say so
until a later answer is taken in. These keys may be left out: `approvals`, a
list of `{"id", "decision"}` with the decision `approved` or `denied`, which
is none without the key, `force`, a boolean that is false without it
([Approvals](#approvals)), and `metrics`, which is off at 10 s without it.
With any of them of another shape the answer is no desired state.
`metrics` is `{"enabled": <true or false>, "interval_seconds": <a whole
number from 1 to 10>}` and nothing else: the agent keeps it with the
desired state, in `desired.json` too, and a `desired.json` kept before
there were metrics settings reads as off at 10 s. The setting
switches Performance Co-Pilot in QM ([Metrics](#metrics)); it restarts no
app and is no change held in update mode `safe`. An agent that starts reads `desired.json`
and names that desired state until the fleet service answers.

The apps of a desired state are applied: see [The apps](#the-apps). An
agent that starts applies the desired state it kept. The OS image of a
desired state is not staged in this version.

A nudge is a request to the device's method `//<did>/2/1/1`. The agent
responds at once, before it asks for anything: the response is what tells
the fleet service that the device heard it. A nudge that arrives while the
agent waits for an answer is responded to, and the agent asks once more
after that answer. The broker lets a device subscribe to `fleet/<did>` only,
so the agent listens there for everything and tells the responses to its own
requests from the nudges itself
([ADR 14](adr/14-report-and-reconcile-over-the-devices-one-topic-pair.md)).

| Event | Level | When | Fields |
|---|---|---|---|
| `nudged` | info | a nudge arrived | `did` |
| `desired-state-taken` | info | an answer was taken in | `did`, `why` (`connected`, `nudge` or `interval`), `change`, `update_mode` |
| `invalid-desired-state` | warn | an answer was no desired state | `did`, `why`, `reason` |
| `desired-state-unavailable` | warn | the request could not be sent, was answered with a status that is not OK (`status-<name>`, as `status-INTERNAL`), or was not answered within 5 s (`no-answer`), and the next nudge, connection or interval is the next try; or the agent could not listen on a new connection: one whose broker did not take the subscription within 5 s is replaced (`broker-unreachable` with `not-listening`), and any other is tried again after 5 s | `did`, `why`, `reason` |
| `desired-state-not-kept` | warn | `desired.json` could not be written; the desired state is held in memory all the same | `did`, `reason` |
| `nudge-not-acknowledged` | warn | the response to a nudge could not be sent | `did`, `reason` |
| `message-dropped` | warn | the fleet service sent something that is neither a nudge nor an answer the agent waits for | `did`, `reason` (`unexpected-message`), `source`, `sink` |

### The apps

The agent brings each app of class `platform-bound` or `independent` to the
`revision` its desired state names: the app's image together with its config
files. The apps of class `feature-on-demand` are the desired state's
`features`, which it handles with the same steps ([Features](#features)). It does so on a
thread of its own, so nudges are answered while an app is on its way; a
desired state that arrives meanwhile is applied next, and of several the
latest only. Each app is decided without regard to the others.

It acts on QM by running `podman` and `systemctl` as it finds them on its
`PATH`, and by writing units into `--units-dir` (default
`/etc/containers/systemd`). On a device the agent is a container of QM, and
its image and unit give it all three
([ADR 19](adr/19-show-the-qm-agent-qms-podman-and-systemd-and-signal-the-container.md)):

- The image `ghcr.io/rhadp/qm-agent`, named `localhost/fleet-qm-agent` in
  QM, holds both programs, as one layer, which is what the image builder can
  copy into QM.
- `podman` is Podman's client (`podman-remote`), which reaches QM's Podman
  at `CONTAINER_HOST=unix:///run/podman/podman.sock`. The unit mounts
  `/run/podman` and needs `podman.socket`.
- `systemctl` reaches QM's systemd over `/run/systemd`, which the unit
  mounts, from QM's PID namespace (`PodmanArgs=--pid=host`): systemd
  answers no caller of another.
- The unit mounts `/etc/containers/systemd`. The state directory is at the
  same path inside the container and in QM, so the files a unit names are
  where QM's Podman looks for them.

The calls below were run on a device booted from the image, and
`test/e2e/apps_test.go`, one of the checks of booted devices that are
unlinked for now, checks them (see [Checks on booted devices](#checks-on-booted-devices)).
QM's `/etc` is an overlay that is lost when QM stops: a unit the agent wrote
is gone after the device restarts, and nothing writes it again yet. QM's
containers share QM's network, so two apps cannot listen on one port.

| Flag | Default | |
|---|---|---|
| `--units-dir` | `/etc/containers/systemd` | where QM's quadlet units are |
| `--health-timeout-seconds` | `120` | how long an activated revision has to be running and healthy |
| `--pull-retry-seconds` | `5` | the wait before the second pull of an image; the wait before the third is twice that |

What the agent keeps and writes:

| Path | Content |
|---|---|
| `<state-dir>/apps/<name>/state.json` | the app's `class`, its `running` revision, the `previous` one and a `staged` one (each with `revision`, `image`, `config_digest` and the `paths` of its config files, or null), the `failed` revisions with their `state` and `reason`, `remove_images`, images still to remove, and `activating`, the revision whose activation began and has not settled, or null |
| `<state-dir>/apps/<name>/revisions/<revision>/<path>` | the config files of the running revision, the one before and a staged one (`:` of the revision written as `_`) |
| `<state-dir>/apps/<name>/config/<path>` | the config files in place: what the app's unit shows the container at `<path>`, read-only |
| `<units-dir>/<name>.container` | the unit of an independent app: `ContainerName=<name>`, `Image=` by digest, `Pull=never`, one `Volume=` per config file |
| `<units-dir>/<name>.container.d/10-fleet.conf` | the drop-in of a platform-bound app's baked unit, with one `Volume=` per config file; the baked unit and config are never changed. Where the baked unit mounts something at a config file's path, the drop-in begins with an empty `Volume=`, which clears the unit's volumes, and names the unit's others again: Podman refuses two mounts at one path |

The agent writes, stops and deletes only units of its own, which begin with
its header. An independent app whose name is that of a unit the agent did
not write, and a platform-bound app whose `10-fleet.conf` is not the
agent's, is `failed`, reason `unit-not-ours`: nothing is pulled or written,
and it is looked at again at each reconcile. What the desired state gives is
checked before it reaches a unit or a command line: an app's name is
letters, digits, `.`, `_` and `-` and begins with a letter or digit or `_`;
a config file's path is absolute, without `.` or `..`, and holds no control
character, white space or `:`; an image is not empty, does not begin with
`-` and holds no white space or control character. An app that fails this
is `failed`, reason `stage-failed`, with nothing written.

Every call of `podman` and `systemctl` has a limit, after which the program
is killed with what it started and the call counts as failed: 10 s for a
question (`is-active`, `healthcheck run`, `image inspect`, `image exists`),
120 s for a change (`daemon-reload`, `restart`, `stop`, `kill`, `rmi`,
`volume rm`), and 1800 s for each `pull`.

A reconcile first removes what left the desired state, then brings each app
that stays:

1. **Hold.** An app with a `min_os_version` higher than the booted OS
   image's `version` is `blocked`, reason `os-too-old`; when either is not
   dot-separated whole numbers (digits only), or the booted version is not
   known, `blocked`, reason `os-version-unknown`. Fields are compared as
   numbers and missing ones count as 0, so `1.10` is above `1.9.9` and
   `1.0.0` equals `1.0`. Nothing is staged, and the app is applied at the
   first reconcile after the booted version is high enough; a change of the
   booted version starts one.
2. **Stage.** An independent app's image is pulled when `podman image exists
   <image>` says QM's storage lacks it: `podman pull <image>`, 3 attempts
   with waits of `--pull-retry-seconds` and twice that. After the third the
   app is `failed`, reason `pull-failed`; nothing running was touched, and
   the revision is not tried again until the desired state names another
   revision for the app, whatever becomes of that one. A
   platform-bound app is never pulled and an image in its desired state is
   ignored. The config files are written beside the running revision's.
3. **Activate.** The config files are put in place, each written into the
   file that is there, so that a running container, which was shown that
   file, sees the change (an app that reads it during the write can read
   part of each content), and the unit or drop-in is written when it
   differs. A changed unit
   (another image, another set of config paths, or the first config of a
   platform-bound app, which adds the drop-in) takes `systemctl
   daemon-reload` and `systemctl restart <name>.service`. A change of the
   files' content alone follows the app's activation mode: `restart`
   restarts, `reload` runs `podman kill --signal=SIGHUP <name>`, which
   signals the container's first process and not conmon beside it,
   `none` does nothing more. In update mode `safe`, whatever would restart
   the app is staged and held in `awaiting-approval`, or `denied`, until the
   operator and the device have approved it, the desired state carries
   `force`, or the mode is `automatic` ([Approvals](#approvals)). A held
   revision that the desired state names no more is dropped. A revision that
   changes neither the unit nor a file in place is `updated` at once, with
   nothing told to systemd. An activation that fails half way puts the
   running revision's files and unit back. One that was interrupted, as by
   the agent's end, is finished by the next reconcile with `daemon-reload`
   and `restart`, in either update mode.
4. **Check.** The app has `--health-timeout-seconds` to be running and
   healthy: `systemctl is-active <name>.service` prints `active`, and
   `podman healthcheck run <name>` exits 0 or says the container has no
   health check (exit code 125, or a message that holds `no healthcheck`,
   `no defined healthcheck` or `no health check`). The agent asks at once
   and then every 2 s; the app is `activating` meanwhile, and `updated` with
   the new revision when both pass.
5. **Return.** An app that is not healthy in time gets its previous
   revision's unit and config back and is restarted, in either update mode
   and whatever activated the revision. Healthy within the time, it is
   `rolled-back`, reason `health-check-failed`, with `failed_revision`, and
   its `revision` is the previous one. Not healthy either, or without a
   previous revision: a platform-bound app loses its drop-in and its config
   and is restarted with what the OS image holds; an independent app is
   stopped and its unit removed; the state is `failed`, reason
   `health-check-failed`, and the agent keeps no revision of the app. A
   revision that failed is not tried again while the desired state names
   it, also after the agent restarted; it is tried again once the desired
   state has named another.

The agent keeps the running revision and the one before, and removes the
images (`podman rmi`) and config of older ones.

An independent app the agent brought somewhere (it has a directory under
`<state-dir>/apps`) that the desired state names no more is removed: when it
has a unit of the agent's, it is stopped (`systemctl stop <name>.service`)
and the unit and the volume `<name>-data` (`podman volume rm`) are deleted;
its config and its images (`podman rmi`) are deleted, the state directory
last; it leaves the inventory. A unit the agent did not write is neither
stopped nor deleted. An image or volume that cannot be removed is not tried
again; a unit that cannot be deleted keeps the state directory, and the
removal is tried again at the next reconcile. A platform-bound
app that left loses its drop-in and config, is restarted when it had a
drop-in, and keeps running from its baked unit. A desired state without apps
removes every installed app; a device that holds no desired state removes
nothing.

In update mode `safe`, a removal that would stop or restart what runs is
held: that of an app with a running revision and a unit of the agent's (an
independent app) or a drop-in of the agent's (a platform-bound app). Nothing
of the app is stopped, restarted or deleted, and it stays in the inventory,
after the apps of the desired state, with the revision that runs and the
update `{"state": "awaiting-approval", "reason": "removal", "revision":
null}`, or `denied` in place of `awaiting-approval`. The removal is done once
the operator and the device have approved it, the desired state carries
`force`, or the mode is `automatic` ([Approvals](#approvals)), and dropped
when the desired state names the app again.
An independent app that never ran, and a platform-bound app without a
drop-in, are removed at once in either mode.

An entry of the inventory's `apps`:

| Key | Content |
|---|---|
| `name`, `class` | the app's name and `platform-bound` or `independent` |
| `revision` | the revision that runs; `baked` for a platform-bound app the fleet gave no revision; null for an independent app that does not run |
| `image_digest`, `image_revision` | of the image the app's unit names: its digest and its label `org.opencontainers.image.revision`, read with `podman image inspect`; null when there is no unit, the image cannot be inspected, or it has no such label |
| `config_digest` | the `config_digest` of the revision that runs, or null |
| `unit_state` | what `systemctl is-active <name>.service` prints; `unknown` when it prints nothing or cannot be run |
| `health` | `healthy`, `unhealthy`, or `none` for a container without a health check and for a unit that is not `active` |
| `update` | null, or `{"state", "reason", "revision", "failed_revision"}`: `state` is `staging`, `activating`, `updated`, `rolled-back`, `failed`, `blocked`, `awaiting-approval` or `denied`; `revision` is the one the update is for; `"forced": true` is there beside them for a revision that was activated by force |

Every unit of the units directory that the agent did not write and that no
desired state names is listed as a platform-bound app at revision `baked`
with `update` null. An inventory is sent whenever an entry's `update` or
`revision` changes; `image_digest`, `image_revision`, `unit_state` and
`health` are read when an inventory is made, so a change of those alone
shows with the next inventory, after `--inventory-interval-seconds` at the
latest: a wake-up that changed nothing the inventory is made of asks QM
nothing. When the listing itself fails (`apps-not-listed`, error), the
entries go out with `image_digest` and `image_revision` null, `unit_state`
`unknown` and `health` `none`.

| Event | Level | When | Fields |
|---|---|---|---|
| `app-update` | info | an app's update ended, in whatever state | `app`, `revision`, `state`, `reason` |
| `app-removed` | info | an app that left the desired state was removed; warn, with a `reason`, when its state directory could not be deleted, and it is then removed again at the next reconcile | `app`, `class`, `reason` |
| `app-not-healthy` | warn | an app was not running and healthy within the time | `app`, `seconds` |
| `app-call-failed` | warn | a call that changes something (`pull`, `rmi`, `daemon-reload`, `restart`, `stop`, `kill`) exited non-zero or could not be run; questions and `volume rm` are not logged | `program`, `args`, `code`, `reason` |
| `app-call-timed-out` | warn | a call was killed at its limit | `program`, `args`, `seconds` |
| `app-not-staged`, `app-not-activated` | warn | a revision could not be staged or activated: its name, a path or its image does not fit a unit, its unit is not the agent's, or its files or unit could not be written; the app is `failed`, reason `stage-failed`, `unit-not-ours` or `activation-failed`, and the revision is tried again at the next reconcile | `app`, `revision`, `reason` |
| `app-not-restored` | warn | the previous revision's files or unit could not be put back | `app`, `revision`, `reason` |
| `app-state-unreadable`, `app-state-not-kept` | warn | `state.json` could not be read or written | `app`, `reason` |
| `apps-not-reconciled` | error | a reconcile ended abnormally; the next desired state, or the next one taken in again, is reconciled anew | `reason` |
| `apps-not-listed` | error | the apps could not be listed for an inventory | `reason` |
| `features-not-listed` | error | the features could not be listed for an inventory | `reason` |

### Features

A feature is an app of class `feature-on-demand` that the desired state
names in `features` ([desired-state.md](desired-state.md#features)). It may
name a signal, one `name=value` of the device-state service
([above](#the-device-state-service)). Nothing in the agent knows a
feature's or a signal's name: both are data of the release.

**Installing.** The app reconciler installs a feature as it installs an
independent app, after the apps: it pulls the image, writes the config files
and the unit `<units-dir>/<name>.container`, and keeps what it knows in
`<state-dir>/apps/<name>/`. What it does then depends on the signal:

| The feature | The agent | State |
|---|---|---|
| names no signal | installs it and starts it (`systemctl restart`), and checks its health as an app's | `active` |
| names a signal, and is pre-staged (`prestage`), entitled (`entitled`) or installed already | installs it without starting it | `staged` |
| names a signal, and is neither | does nothing until its signal turns on | not listed |

The first revision of a feature, and every revision put in place without a
start, waits for no approval in either update mode. A later revision of a
feature that runs restarts it, and is held in update mode `safe` as an app's
restart is (`app-<name>-<revision>`, kind `app`). The unit of a feature with
a signal has no `[Install]` section: systemd does not start it at boot, only
`systemctl start` does. A feature without a signal whose revision is not
healthy within `--health-timeout-seconds`, with no healthy revision to
return to, is stopped and is `failed`, reason `health-check-failed`; the
revision is not tried again until the desired state names another.

**Signals.** A feature's signal is on while the device-state service holds
the name with exactly that value. The agent compares when the signals it
reads from the host agent (every `--poll-interval-seconds`, 2 s) change:

- the signal of a `staged` feature turns on: `systemctl start
  <name>.service`, and the feature is `active`. No connection to the broker
  is needed; the next inventory tells the fleet service. The start is not
  health-checked.
- the signal of an `active` feature that names one turns off, by another
  value or by the name being gone: `systemctl stop <name>.service`. The
  feature stays installed, `staged`. No approval is needed, in either update
  mode: the device's own signal asked for it.
- the signals are unknown, because the host agent or the device-state
  service does not answer: nothing is switched.

A `systemctl start` or `stop` by signal that fails leaves the feature as it
was and is tried again every 5 s, until it is done or the signal asks for it
no more. A feature put in place without a start whose unit systemd could
not read (`daemon-reload` failed) is `failed`, reason `activation-failed`,
and is tried again at the next reconcile.

An agent that starts issues the start again for every installed feature
whose signal is on.

**Asking.** When the signal turns on for a feature that is not installed,
one of `features` that is neither pre-staged nor entitled or one of
`available_features`, the agent asks the fleet service for it: a uProtocol
request to the method `//fleet/1/1/2` with the payload `{"feature":
"<name>"}`. The fleet service answers `{"state": "granted"}` when the
feature is in the device's desired state, and else refuses with the status
PERMISSION_DENIED and the payload `{"message": "not-entitled"}`.

- granted: the agent fetches its desired state, installs the feature and
  starts it.
- refused: nothing is pulled. The feature is listed as `not-entitled` while
  its signal is on and leaves the list when the signal turns off. The agent
  asks again only when the signal turns on anew or the desired state
  changes.
- no connection, or no answer within 5 s: the feature is listed as
  `pending`, reason `offline`, and asked for again 5 s after a failed
  request, or when the connection is up again, while the signal is still on.

The agent keeps a grant and a refusal in memory only: after a start it asks
again. A grant holds while the signal stays on, until the feature is
installed or a desired state of another change number names the feature in
its `features` no more; the feature is then asked for again.

**Removing.** A feature the agent has installed that the desired state's
`features` name no more is removed, first in the reconcile, as an
independent app that left is: `systemctl stop <name>.service`, the unit, the
config files, `podman rmi` of its images, `podman volume rm <name>-data` and
the state directory. In update mode `safe` the stop of a feature that runs
(`active`) is a disruptive change: the feature is not touched and keeps its
entry until the change `feature-<name>-stop` has both approvals or the
desired state is forced ([Approvals](#approvals)). A feature that is only
`staged` is removed at once in either mode. A feature that was removed while
its signal is still on is one the device does not have: the agent asks for
it, is refused, and lists it `not-entitled` until the signal turns off.

**In the inventory.** An entry of `features`:

| Key | Content |
|---|---|
| `name` | the feature's name |
| `state` | `active` (running), `staged` (installed, not started), `pending`, `not-entitled` or `failed` |
| `reason` | null, or for `pending` `installing`, `offline`, `os-too-old` or `os-version-unknown`, and for `failed` the reason an app's update has |
| `signal` | the feature's signal, null for none |
| `revision` | the revision in place; for a feature that is not installed the one the desired state names, null for a feature the desired state names only as available |
| `update`, `unit_state`, `health` | as an app's entry has them, and only while a revision is in place |

A feature whose stop waits has the `update` state `awaiting-approval` or
`denied` with the reason `removal`.

**A feature from start to stop.** A release that lists a feature
`clock-ondemand`, with an image of the app and the signal
`accessory=connected`, and an entitlement for the device, pre-stage it; the
signal starts it, also without a connection to the broker:

```
fleetctl release create release.json        # an app {"name": "clock-ondemand", "class": "feature-on-demand", "signal": "accessory=connected", ...}
fleetctl entitlement grant <did> clock-ondemand
device-state set accessory=connected        # on the device: the feature starts
device-state set accessory=disconnected     # the feature stops and stays installed
fleetctl entitlement revoke <did> clock-ondemand
```

`test/device/features_test.go` runs this path with the built programs and
the stand-ins for `podman` and `systemctl`, and
`test/e2e/features_test.go`, unlinked for now, on two booted devices, with
QM's own Podman and systemd ([Checks on booted devices](#checks-on-booted-devices)).

### Metrics

The agent records resource metrics in QM with Performance Co-Pilot (PCP)
while the desired state's `metrics` is on, and stops when it is off or the
agent holds no desired state (`crates/qm-agent/src/metrics.rs`). It runs
beside the apps' reconciler and apart from it: it starts, stops and
restarts no app or feature, holds nothing in update mode `safe`, is no part
of a health check or of the check after a reboot, and a `systemctl` that
hangs for it holds no app or OS update up
([ADR 27](adr/27-switch-the-collection-of-metrics-beside-the-apps-and-ask-systemd-whether-the-logger-is-there.md)).

The image's QM content holds PCP stopped and disabled
([The device image](#the-device-image)). Whenever the agent takes in a
desired state, at its start from the one it kept, also without a
connection, it compares `metrics` with QM's `systemctl is-active
pmlogger.service` and the interval of the configuration it wrote; on an
image whose QM it found without PCP (`metrics-unavailable` below) it does so
again, without a desired state, as soon as the host agent names another
booted OS image:

| Desired | Found | What the agent does |
|---|---|---|
| on at `<n>` | the logger not active | writes the configuration, then `systemctl start --no-block pmcd.service` and `pmlogger.service`; logs `metrics-started`. Nothing is started while the archives' file system has too little free ([A full storage](#a-full-storage)) |
| on at `<n>` | the logger active at another interval | asks `systemctl show --property=InvocationID --value pmlogger.service`, the id of the logger's run, writes the configuration, then `systemctl restart --no-block pmlogger.service` alone; logs `metrics-started` |
| on at `<n>` | the logger active at `<n>` | nothing |
| off | `pmlogger.service` or `pmcd.service` active | `systemctl stop pmlogger.service`, then `pmcd.service`; logs `metrics-stopped`. No file of the recording is deleted |
| off | neither active | nothing |

Before the first start on a booted OS image it asks
`systemctl show --property=LoadState --value pmlogger.service`; anything
but `loaded` means the image's QM has no PCP. That image is the booted
digest the host agent named when the agent asked; while the host agent
names none, the image counts as the one asked on, and a digest named after
none counts as another image.

The configuration is `<state-dir>/metrics/pmlogger.config` (directory mode
0755, file 0644, set on both before every start and restart whatever modes
they had; written whole and renamed into place), which QM's logger
reads through the control file `/etc/pcp/pmlogger/control.d/local`. It logs
every instance of these metrics `every <n> sec`; QM's root control group is
QM as a whole, the others are its units (`/system.slice/clock.service`):

| Metric | What |
|---|---|
| `cgroup.cpu.stat`, `cgroup.cpu.stat.usage` | CPU time of each control group |
| `cgroup.memory.current` | memory of each control group |
| `cgroup.io.stat.rbytes`, `cgroup.io.stat.wbytes` | bytes read and written by each control group: the disk |
| `network.interface.in.bytes`, `network.interface.out.bytes` | bytes per network interface QM sees |

The recording is PCP's archive files in QM's `/var/log/pcp/pmlogger/fleet`,
on the host `/var/qm/log/pcp/pmlogger/fleet`, in QM's `/var`, which is no
part of the OS image: the files stay through a reboot, an OS update and an
OS rollback. An archive is a set of files with one base name, the minute it
began (`%Y%m%d.%H.%M`, with `-00`, `-01` for a second one in the same
minute): `<base>.meta`, `<base>.index` and the volumes `<base>.0`, `<base>.1`
and so on, any of them possibly compressed (`.xz`, `.lzma`, `.bz2`, `.gz`,
`.z`, `.Z`). QM's tmpfiles.d makes the directory at every boot
(`d /var/log/pcp/pmlogger/fleet 0775 pcp pcp -`), and the agent's container
mounts it read-write at the same path. PCP's own housekeeping, which
`pmlogger.service` runs with itself, leaves the archives as the logger
wrote them: the control file sets `$PCP_COMPRESSAFTER=never` and
`$PCP_CULLAFTER=never`, and `/etc/sysconfig/pmlogger_timers` gives
`pmlogger_daily` `-E -M`, so nothing is compressed, culled, merged or
renamed. Read them in QM with PCP's tools, as
`qmc exec -- pmdumplog -z -a <archive>`.

Its options, which the image sets none of:

| Option | Default | What |
|---|---|---|
| `--metrics-dir <path>` | `/var/log/pcp/pmlogger/fleet` | the directory of the archives |
| `--metrics-look-seconds <n>` | 30 | the time between two looks at it, at least 1 |
| `--metrics-max-megabytes <n>` | 50 | how much the archives may take together, at least 1 |
| `--metrics-max-age-seconds <n>` | 86400 | how old an archive may get, at least 1 |
| `--metrics-min-free-megabytes <n>` | 20 | how much its file system must have free for the logger to record; 0 turns the check off |

#### Keeping the recording within 24 h and 50 MB

The agent looks at the directory when it starts and then every
`--metrics-look-seconds` (30 s) for as long as the directory held an
archive at the last look or the desired state has `metrics` on, whether
the collection is on or off; it starts nothing for it and asks QM's
`systemctl` nothing unless it rolls or stops the logger. It counts and
touches only the archives' regular files directly in the directory: no
other file (`pmlogger.log`, `Latest`), no subdirectory, nothing a symbolic
link names. An archive's size is the sum of its files', its age that of its
newest file's modification time, and the archive being written is the one
modified last. A megabyte is 1 000 000 bytes. At each look, in this order:

1. Every archive last written more than `--metrics-max-age-seconds`
   (86400, 24 h) ago is deleted, all its files.
2. While the archives left take more than `--metrics-max-megabytes` (50)
   less 10 MB together, the oldest is deleted, all its files; the archive
   being written goes last. The 10 MB are room for what the logger writes
   until the next look, so the directory stays within the limit.
3. While the collection is `active`, the free space of the directory's
   file system (`statvfs`, the space a process other than root may use; of
   its nearest existing ancestor while it does not exist) is read: below
   `--metrics-min-free-megabytes` (20) the logger is stopped (see below).
4. While the collection is `active`, when the archive being written has
   reached 5 MB the agent asks
   `systemctl kill --kill-whom=main --signal=SIGUSR2 pmlogger.service`:
   the logger, the unit's main process, ends that archive and re-executes
   itself into a new one in the same directory, without a restart of its
   unit. It asks once per archive.

A start of the agent deletes nothing the two limits do not ask for, so
archives are kept across starts; after the collection is switched off the archives
stay until they are 24 h old and are gone within one look after. A file
that cannot be deleted is logged and tried again at the next look; the
size rule then passes over its archive, counting what is left of it, and
deletes the next older one in its place, never the archive being
written, so that the directory stays within its limit as far as what can
be deleted allows
([errata](errata/18_metrics_recordings.md)).

#### A full storage

QM's storage is shared with the apps, and the recording gives way first.
When a look finds less than `--metrics-min-free-megabytes` (20 MB) free
while the collection is `active`, the agent stops `pmlogger.service` alone
(not `pmcd.service`, no app, no feature) and reports `metrics.qm`
`{"state": "failed", "interval_seconds": null, "reason": "storage-full"}`;
the archives stay, and the looks keep them within their limits. Before a
start of a logger that is not active the floor is read too: while it is not
met nothing is started, and the reason is `storage-full`, not
`metrics-start-failed`; so is the reason of a start or restart whose logger
fails, or is not active after 60 s, while it is not met. A failed
collection is switched again at every desired state, so the first reconcile
(`--reconcile-interval-seconds`, or a nudge of the fleet service) that
finds 20 MB or more free starts it as for a desired state that switches it
on. Space is freed by the agent's own deletions, as archives pass 24 h, or
by whatever else frees QM's `/var`. A floor of 0 turns the check off; a
free space that cannot be read is logged as `metrics-look-failed` and
counts as enough.

#### Converting a recording to OpenTelemetry

QM holds PCP's OpenTelemetry exporter (`pcp-export-pcp2opentelemetry` and
`python3-requests`, which it imports), and a context label of PCP,
`/etc/pcp/labels/partition.json` (`{"partition":"qm"}`), which the logger
records with every metric. Log in to the device and convert an archive in
QM, by its base name:

```sh
qmc exec -- fleet-pcp2opentelemetry -a /var/log/pcp/pmlogger/fleet/<base> -r cgroup network > recording.json
```

It prints one OpenTelemetry metrics object in JSON (OTLP JSON) per record
of the archive, one per line: every metric with its name and unit, every
data point with the sample's raw value (`-r`; counters as monotonic sums,
instant metrics as gauges) and its time (`timeUnixNano`, to well under a
millisecond), the control group as the data point attribute `instname`,
and `partition` `qm` as a resource attribute. It takes the exporter's
options and metric names, `-S` and `-T` to narrow the time; `-t` does
nothing here. Do not give `-F`: the exporter then writes the objects with
nothing between them. `fleet-pcp2opentelemetry`
(`device/units/fleet-pcp2opentelemetry`) runs the exporter's own code with
interpolation off: `pcp2opentelemetry` itself replays an archive on a grid
of its own from the archive's start (10 s by default) with interpolated
values, so its data points are not the recording's samples
([errata](errata/18_metrics_recordings.md)). One line, cut to one data
point:

```json
{"resourceMetrics": [{"resource": {"attributes": [{"key": "domainname","value": {"stringValue": "localdomain"}},{"key": "groupid","value": {"stringValue": "994"}},{"key": "hostname","value": {"stringValue": "qm"}},{"key": "machineid","value": {"stringValue": "6396d41f37594404baf175b688146eb6"}},{"key": "partition","value": {"stringValue": "qm"}},{"key": "userid","value": {"stringValue": "994"}}]},"scopeMetrics": [{"scope": {"name": "performance-co-pilot","version": "7.2.3"},"metrics": [{"name": "cgroup.memory.current","unit": "By","description": "The total amount of memory currently being used by the cgroup and its descendants","gauge": {"dataPoints": [{"asInt": 270368768,"timeUnixNano": "1797190166833422080","attributes": [{"key": "semantics","value": {"stringValue": "instant"}},{"key": "type","value": {"stringValue": "u64"}},{"key": "agent","value": {"stringValue": "proc"}},{"key": "device_type","value": {"stringValue": "memory"}},{"key": "pmid","value": {"stringValue": "3.45.90"}},{"key": "instname","value": {"stringValue": "/"}},{"key": "instid","value": {"stringValue": "0"}},{"key": "indom","value": {"stringValue": "3.24"}}]}]}}]}]}]}
```

Nothing sends the converted metrics anywhere.


Where the collection stands is the inventory's `metrics.qm`:

| `state` | `interval_seconds` | `reason` | When |
|---|---|---|---|
| `active` | the interval | null | `pmlogger.service` is active and the configuration has the desired interval |
| `inactive` | null | null | `metrics` is off and neither unit is active, or the image has no PCP and `metrics` is off |
| `failed` | null | `metrics-start-failed` | the configuration cannot be written or given its modes, a start exits non-zero, or `pmlogger.service` is `failed` or not active 60 s after the start was asked for, or a switch on or a look after a start panicked; a configuration written for a start or restart that exits non-zero, or that cannot be given its modes, is replaced by the one there before (or removed when there was none), so that a logger running on at the interval before is not taken for one at the new interval; the start is asked for again at the next desired state |
| `failed` | null | `metrics-unavailable` | `metrics` is on and QM's systemd has no `pmlogger.service` loaded; nothing of PCP is asked again until the host agent names another booted OS image |
| `failed` | null | `storage-full` | `metrics` is on and the file system of the archive directory has less than `--metrics-min-free-megabytes` free: a look stopped `pmlogger.service`, or a start was not asked for ([A full storage](#a-full-storage)); the first desired state that finds enough free starts the collection again |
| `failed` | null | `metrics-stop-failed` | `metrics` is off and a stop exits non-zero or a unit is still active after it, or the switch off panicked; the stop is tried again at the next desired state |

A start is asked for without waiting for it. While its outcome is open the
entry stays as it was and the inventory names the change before
(`desired_change`, [The inventory](#the-inventory)); the agent looks at
`pmlogger.service` every 5 s until it is active, and for 60 s at most.
After a restart the logger counts as active only once
`systemctl show --property=InvocationID --value pmlogger.service` names
another run than the one before the restart: until systemd has taken the
restart up, the run from before it is still active. A desired state with
the same setting that arrives while a start is open asks for no new start:
the agent looks at the logger at once, for that desired state's change,
and the 60 s still count from the start, so that reconciles that come more
often hold no change back for longer. One with another setting is switched
to at once. Every call for PCP is ended after 30 s, with what it started,
and fails the step it was made for.

| Event | Level | When | Fields |
|---|---|---|---|
| `metrics-started` | info | a start or a restart for another interval was asked for | `interval_seconds` |
| `metrics-stopped` | info | the units were stopped | `interval_seconds`, of the configuration on disk |
| `metrics-rolled` | info | the logger was told to begin a new archive | `archive` (the base name of the one it ended), `bytes` |
| `metrics-roll-failed` | warn | the call to tell it exited non-zero; asked again at the next look | `archive`, `output` |
| `metrics-pruned` | info | a look deleted archives, once per rule | `archives` (their base names), `why` (`age` or `size`) |
| `metrics-prune-failed` | warn | a file of an archive could not be deleted; tried again at the next look, `metrics.qm` unchanged | `file`, `error` |
| `metrics-look-failed` | warn | the archive directory or its free space could not be read (error: the look panicked); looked at again | `reason` |
| `metrics-failed` | warn | the collection is `failed` | `reason`, `output` (what the program printed, or why the call could not run or did not end) |
| `metrics-not-switched` | error | a switch or a look at the logger after a start panicked; the entry is then `failed` for the desired state's change, with `metrics-start-failed` while `metrics` is on and `metrics-stop-failed` while it is off (logged as `metrics-failed` too), and the next desired state switches again | `reason` |

`test/device/metrics_test.go` switches collection on, to another interval
and off with the built `fleetctl` and its waits, against a `systemctl`
stand-in that keeps the units' states, and has a recording grow past its
limits, with the test writing archives in the logger's place;
`test/e2e/metrics_test.go` does it on a booted device, reads and converts
the recording and reboots the device, and `test/e2e/os_test.go` keeps a
recording through an OS update and its rollback; both are unlinked for now
([Checks on booted devices](#checks-on-booted-devices)). The keeping of the recording is
[ADR 28](adr/28-keep-the-metrics-recording-within-its-limits-in-the-qm-agent-and-convert-it-uninterpolated.md).

### Approvals

In update mode `safe` the agent holds back every disruptive change: an
app's restart, the removal of a running app, the stop of a running feature
that left the desired state, and the reboot into a staged OS image. Each waits for two approvals, in either order:

- the operator's: the desired state the device holds carries the decision
  `approved` for the change's id in its `approvals`
  ([api.md](api.md#approvals));
- the device's: the signal `safe-to-update` has the value `true`, exactly.
  Any other value (`false`, `TRUE`, `1`) is not safe, and no other signal
  counts. While the signals are unknown, because the host agent or the
  device-state service does not answer, or the signal was never set, the
  device's approval is unavailable: the change waits however long that
  lasts and whatever the operator approved.

A change with both is activated: an app within one reconcile, which runs
again when the device's word is no longer the one the change was decided
with, and the OS image with the next round with the host agent, so within
10 s of the second approval at the default `--poll-interval-seconds`. The
apps are reconciled one at a time: a change whose turn comes after an app
whose image is being pulled, or whose health is awaited, is activated after
that, and is listed as held until then. It
then leaves `changes` and takes the usual course to `updated`, `rolled-back`
or `failed`. Update mode `automatic`, a change that restarts nothing (a
`reload` or `none` change of config files the unit already shows), and the
return after a failed health check or a failed boot check ask for no
approval and list nothing.

An entry of the inventory's `changes`:

| Key | Content |
|---|---|
| `id` | `app-<name>-<the first 12 hexadecimal digits of the revision>`, `app-<name>-removal`, `feature-<name>-stop`, or `os-<the first 12 hexadecimal digits of the digest>` |
| `kind`, `target` | `app` and the app's name, `feature` and the feature's name, or `os` and `os` |
| `summary` | `restart <app> for revision <12 digits>`, `remove <app>`, `stop <feature>`, or `reboot into <12 digits>` |
| `state` | `awaiting-approval`, or `denied` once the operator denied it; the app's `update.state`, or `os_update.state`, is the same |
| `reason` | why it waits: `device-state-unavailable` when the device's approval cannot be read, else `device-not-safe` when the signal is not `true`, else `operator-approval-missing`, or `operator-denied` for a denied change the device approves |
| `operator` | `approved`, `denied` or `none`: the decision of the desired state for this id |
| `device` | `approved`, `not-safe` or `unavailable` |

A denied change stays staged in `denied` until a later desired state
carries `approved` for it or asks for it no more; another revision or image
is another change, with no decision.

**Force.** A desired state that carries `"force": true`
([api.md](api.md#forcing)) has the agent activate every change it holds in
`awaiting-approval`, and every disruptive change of that desired state it
stages later, without the operator's approval and whatever `safe-to-update`
says; a change in `denied` stays denied. A desired state taken in later
comes without `force` unless an operator forced that one too. What force
activated is marked: the app's `update`, or `os_update`, carries `"forced":
true` for as long as it is for that revision or image, also after the agent
restarts. A change both had approved is activated as approved and is not
marked, and a forced removal leaves no entry to mark.

To try it by hand, set the signal with the device-state service
([above](#the-device-state-service)): `device-state set safe-to-update=true`.

## The host's metrics

An image built with `HOST_METRICS=on` ([The device image](#the-device-image))
records resource metrics on the host with Performance Co-Pilot from boot, at
a fixed 10 s, with nothing to switch: not the host agent, not the fleet
service, not the desired state. Only another OS image changes it; an image
built without the option holds no Performance Co-Pilot on the host at all.

What the host records (`/etc/pcp/pmlogger/fleet.config`,
`device/units/host-pcp-pmlogger.config`), every 10 s, into
`/var/log/pcp/pmlogger/fleet` on the host:

| Metric | What |
|---|---|
| `kernel.all.cpu` | the host's CPU time, by state |
| `mem.util` | the host's memory use |
| `disk.all` | the host's disk reads and writes |
| `network.interface.in.bytes`, `network.interface.out.bytes` | the bytes of every network interface, QM's `qm-veth` among them |
| `cgroup.cpu.stat.usage`, `cgroup.memory.current` | the CPU time and the memory of every control group, one instance each: `/system.slice/host-agent.service`, `/qm.service` (QM's unit is not in `system.slice`) and QM's own groups below it |

`pmcd.service` and `pmlogger.service` are enabled; the control file
`/etc/pcp/pmlogger/control.d/local` (`device/units/host-pcp-pmlogger-control`)
has one logger, the primary one, read that configuration, and keeps PCP's
compression and culling off, and `/etc/sysconfig/pmlogger_timers` has
`pmlogger_daily` neither merge nor rename the archives, as in QM. The label
`/etc/pcp/labels/partition.json` is `{"partition":"host"}`. The archives
are kept across reboots and OS updates; the first archive of a boot is
named by the clock the image was built with, until chrony sets the time
([ADR 29](adr/29-build-the-host-metrics-image-from-a-manifest-devkit-writes.md)).

`metrics-keeper.service` keeps the recording within 24 h and 50 MB with the
same look the QM agent applies to QM's ([Keeping the recording within 24 h
and 50 MB](#keeping-the-recording-within-24-h-and-50-mb)), from the library
of `crates/metrics-keeper`, without the free-space rule: on the host the two
limits alone bound the recording, and nothing stops the logger. It is
started at boot and again whenever it ends (`Restart=always`).

```sh
metrics-keeper [--dir <path>] [--look-seconds <n>] [--max-megabytes <n>]
               [--max-age-seconds <n>] [--systemctl <program>]
```

| Option | Default | What |
|---|---|---|
| `--dir` | `/var/log/pcp/pmlogger/fleet` | the archive directory |
| `--look-seconds` | 30 | the time between two looks, at least 1; it also looks at its start |
| `--max-megabytes` | 50 | the size limit, in megabytes of 1 000 000 bytes; a look deletes the oldest archives until 10 MB less are left |
| `--max-age-seconds` | 86400 | an archive last written longer ago is deleted |
| `--systemctl` | `systemctl` | the program it asks `kill --kill-whom=main --signal=SIGUSR2 pmlogger.service` once the archive being written has reached 5 MB, so that the logger begins a new one; once per archive, again at the next look when the call failed |

A wrong option, or `--look-seconds 0`, exits 2 with one line
`metrics-keeper: <error>; usage: ...`. SIGTERM or SIGINT ends it with exit
code 0: a look under way finishes the archive it is deleting and begins no
other, so no archive is left with some of its files deleted, and a call of
`systemctl` under way is killed with whatever it started, without a
`metrics-roll-failed`. A call that has not ended after 30 s is killed in
the same way and counts as failed.

| Event | Level | When | Fields |
|---|---|---|---|
| `started` | info | it started | `dir`, `look_seconds`, `max_megabytes`, `max_age_seconds` |
| `metrics-pruned` | info | a look deleted archives, once per rule | `archives`, `why` (`age` or `size`) |
| `metrics-prune-failed` | warn | a file of an archive could not be deleted; tried again at the next look | `file`, `error` |
| `metrics-rolled` | info | the logger was told to begin a new archive | `archive`, `bytes` |
| `metrics-roll-failed` | warn | that call failed; asked again at the next look | `archive`, `output` |
| `metrics-look-failed` | warn | the directory is not there, is no directory or cannot be read; it looks again at the next interval and runs on | `path`, `error` |
| `stopped` | info | a signal ended it | |

The host converts its recording as QM does
([Converting a recording to OpenTelemetry](#converting-a-recording-to-opentelemetry)):
the image's host holds the exporter, `python3-requests` and
`/usr/bin/fleet-pcp2opentelemetry`, and on the host

```sh
fleet-pcp2opentelemetry -a /var/log/pcp/pmlogger/fleet/<base> -r cgroup network > recording.json
```

prints the same objects, with `partition` `host`, for the metrics it names:
the control groups' and the network's, which the booted check converts. The
host's recording also holds `kernel.all.cpu`, `mem.util` and `disk.all`;
name them too to convert them.

The host agent tells whether the host records as `metrics` of read status,
and the QM agent sends it as the inventory's `metrics.host`
(`fleetctl device show <did>` shows it as `actual.metrics.host`):
`{"state": "active"}` while `pmlogger.service` is active on an image built
with the option, `{"state": "inactive"}` otherwise, and
`{"state": "unknown", "reason": "host-agent-unreachable"}` while the host
agent is silent. A logger that did not start or stopped costs the device
nothing: no unit requires it, the boot, the host agent and QM go on, no
check after an OS update looks at it, and the entry is `inactive`.

`test/device/metrics_test.go` shows the entry for two devices, one whose
host-metrics file says on and one off, against the host's `systemctl`
stand-in; `test/e2e/metrics_test.go`, unlinked for now, boots devices from
an image built with and without the option (see
[Checks on booted devices](#checks-on-booted-devices)).

## Running the three programs by hand

```sh
make build
mkdir -p /tmp/dev && printf '0123456789abcdef0123456789abcdef\n' > /tmp/dev/machine-id

target/release/device-state serve --socket /tmp/dev/state.sock &
target/release/host-agent --socket /tmp/dev/link.sock \
    --device-state-socket /tmp/dev/state.sock --machine-id-file /tmp/dev/machine-id \
    --device-type-file /tmp/dev/device-type &
target/release/device-state set safe-to-update=true accessory=connected --socket /tmp/dev/state.sock
target/release/qm-agent --socket /tmp/dev/link.sock --seed-dir /tmp/dev/seed --state-dir /tmp/dev/state
```

Keep socket paths short: a Unix socket's path is limited to about 100
characters.

## Running a test as evidence

`go run ./internal/evidencetests <identifier>...` runs tests by identifier
and prints one JSON line per test, `{"test": <identifier>, "status":
"pass" | "fail" | "error" | "missing" | "skipped"}`; it is the
`evidence_tests` command of the specification packages whose tests are not
all Go tests. `cargo:<crate>:<target>:<test>` is a Rust test, the target
being `lib`, `bin` or the name of a file under the crate's `tests/`; any
other identifier is a Go test, `<package>:<Test>[/<subtest>]`.

## The device image

```sh
make image DEVICE_TYPE=demo-a                   # writes images/demo-a-<arch>.qcow2
make image DEVICE_TYPE=demo-a HOST_METRICS=on   # the same, its host recording metrics from boot
```

`make image` builds the device image of one device type on this machine: a
minimal AutoSD bootc image for QEMU with a QM partition, as a QCOW2 disk.
`<arch>` is `aarch64` or `x86_64`, as the machine that builds is. The disk's
path is the last line of stdout; everything the build prints goes to
stderr. `make device-image` builds the same image on the cluster and pushes
it ([The images a release names](#the-images-a-release-names)). Both are
recipes of the `Makefile`
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).

What the image holds, from `device/manifests/device.aib.yml` and the units
under `device/units/`:

| Where | What |
|---|---|
| host | `device-state.service` (`device-state serve`, socket `/run/device-state/device-state.sock`) and `host-agent.service` (socket `/run/hostlink/hostlink.sock`), enabled at boot |
| host | `/usr/lib/fleet/device-type`: one line, the device type the image was built for |
| host | `/usr/lib/fleet/host-metrics`: one line, `on` or `off`, as the image was built ([The host's metrics](#the-hosts-metrics)) |
| host, only with `HOST_METRICS=on` | Performance Co-Pilot (`pcp`, `pcp-export-pcp2opentelemetry`, `python3-requests`) with `pmcd.service` and `pmlogger.service` enabled and its other units and timers disabled, the logger's control file and configuration (10 s), `/usr/lib/tmpfiles.d/pcp-fleet-archives.conf`, `/etc/sysconfig/pmlogger_timers`, the label `{"partition":"host"}`, `/usr/bin/fleet-pcp2opentelemetry`, and `/usr/bin/metrics-keeper` with `metrics-keeper.service` enabled ([The host's metrics](#the-hosts-metrics)) |
| host | `fleet-device-id.service`: at every boot it writes `fleet-device did=<machine id>` to every console of the kernel, so to the serial console |
| host | `fleet-seed.service`: copies the device's seed to `/var/lib/fleet/seed`, once (see [Devices in QEMU](#devices-in-qemu)) |
| host | `sshd` with root login, and `chronyd`: a QEMU device has no clock the kernel reads, and without the time of day it trusts no certificate |
| QM | the container image `localhost/fleet-qm-agent`, taken from `ghcr.io/rhadp/qm-agent:latest` when the image is built and started by the quadlet `qm-agent.container`, which shows the agent QM's Podman socket, QM's systemd, `/etc/containers/systemd` and the archive directory `/var/log/pcp/pmlogger/fleet` (see [The apps](#the-apps) and [Metrics](#metrics)) |
| QM | Performance Co-Pilot (`pcp`) with `pmcd.service`, `pmlogger.service` and every timer of it disabled, and the control file `/etc/pcp/pmlogger/control.d/local` (`device/units/pcp-pmlogger-control`): one logger, which reads `/var/lib/qm-agent/metrics/pmlogger.config` and writes to `/var/log/pcp/pmlogger/fleet`, and none of PCP's compression or culling; the QM agent starts and stops it ([Metrics](#metrics)) |
| QM | for the recording: `/usr/lib/tmpfiles.d/pcp-fleet-archives.conf`, which makes `/var/log/pcp/pmlogger/fleet` (0775, `pcp`) at every boot; `/etc/sysconfig/pmlogger_timers` (`pmlogger_daily -E -M`: no merge or rename); the label `/etc/pcp/labels/partition.json` (`{"partition":"qm"}`); the exporter `pcp-export-pcp2opentelemetry` with `python3-requests`, and `/usr/bin/fleet-pcp2opentelemetry`, which converts an archive ([Converting a recording to OpenTelemetry](#converting-a-recording-to-opentelemetry)) |
| QM | of the host, `/run/hostlink` and, read-only at `/etc/fleet/seed`, `/var/lib/fleet/seed`, through `/etc/qmc.conf.d/fleet.conf`; nothing else of the host's `/run` |

The image carries no workload: QM runs the QM agent alone until a release
gives the device apps.

The image ships no `/etc/machine-id`: every copy of the disk gets one of its
own at its first boot, and that is the device's DID. Nothing but the device
type differs between the images of two device types built with the same
`HOST_METRICS` from the same images of the host's programs and the QM
agent. The bootc container image the disk is made from stays in Podman's
storage as `localhost/fleet-device-<type>:latest`, with the label
`device.type=<type>`.

The image runs SELinux in permissive mode: QM's policy would deny the QM
agent the host agent's socket and QM the seed
([ADR 10](adr/10-build-the-device-image-as-aib-builds-a-bootc-image.md)).
Run a command in QM with `qmc exec -- <command>`.

`HOST_METRICS` is `on` or `off`, `off` when not given. A bootc manifest of
the builder cannot read a variable, so the value picks one of two complete
manifests: `device/manifests/device.aib.yml` with `off`, and with `on`
`device/manifests/device-host-metrics.aib.yml`, which is the first with the
host's Performance Co-Pilot added. A change of one is made in the other
too. An image built with `on` is written to the same path as one built with
`off`, and replaces it.

Before the build, the target `device-build`, which `make device-image` runs
as well, puts under `device/build/` what the manifests take from there:
`device-state`, `host-agent` and `metrics-keeper`, copied out of the image
`HOST_PROGRAMS_IMAGE` (`ghcr.io/rhadp/host-programs:latest` unless set) for
the machine's architecture, and the files `device-type` and `host-metrics`,
one line each. Podman pulls that image when the registry holds a newer one
than its storage (`PULL=newer`, unless set); with `PULL=never` it takes the
one in its storage, such as one built by hand from
`containers/host-programs/Containerfile` and named `HOST_PROGRAMS_IMAGE`.
The image builder takes the QM agent's image from
`ghcr.io/rhadp/qm-agent:latest` itself. GitHub Actions builds both images,
for amd64 and arm64, from `containers/`, and pushes them with `:latest` from
`main`; the Makefile builds no container image
([ADR 31](adr/31-build-the-container-images-in-github-actions-from-containers.md)).

The build needs rootful Podman and nothing else installed: the image is
built by `automotive-image-builder` in its own privileged container
(`AIB_IMAGE`, `quay.io/centos-sig-automotive/automotive-image-builder:1.3.8`
unless set), for the distro `DISTRO` (`autosd` unless set), through
`device/bin/auto-image-builder.sh`. `make device-image` has caib build with
the same two, so that a device of `make image` can take a release's OS
image: images of two builder versions can have different boot layouts
(Aboot or not), and bootc does not switch a device from one to the other
([ADR 33](adr/33-build-every-device-image-with-one-pinned-image-builder.md)). On Linux Podman has to be able to run a
privileged container; on macOS a rootful Podman machine has to be running
(`podman machine set --rootful`, `podman machine start`). The builder does
not run inside a container: in a DevSpace, `make device-image` builds the
image on the cluster instead.

| Refusal | stderr |
|---|---|
| `DEVICE_TYPE` not given | `DEVICE_TYPE is not set: ...` |
| `DEVICE_TYPE` cannot be part of the name of a container image: more than 63 characters, or anything but parts of `a-z` and `0-9` that one `.`, one or two `_` or any number of `-` separate (`a..b`, `a.-b`, `a___b`, `-a`) | `DEVICE_TYPE "<type>" cannot be part of the name of a container image: ...` |
| `HOST_METRICS` given as anything but `on` or `off`, an empty value included; nothing is built or written, an earlier image stays | `HOST_METRICS is "<value>": it is on or off` |
| `podman` is not on `PATH` | `podman is not on PATH: ...` |
| `HOST_PROGRAMS_IMAGE` cannot be pulled, or is not in Podman's storage with `PULL=never` | what Podman printed |
| Podman is rootless, or works through a machine that does not run | `Podman is rootless: the image builder needs rootful Podman (podman machine set --rootful)` |
| run inside a container | `This script is not to be run from within a container` |
| a build step fails: the disk of that device type and architecture is deleted | the builder's output |

`make` exits 2 for each, and adds a line of its own,
`make: *** [...] Error <n>`, after the message; a check that is made before
anything runs prints its message as `Makefile:<line>: *** <message>.  Stop.`

The two helpers under `device/bin/`, `auto-image-builder.sh` and `air`, are
copied unchanged from
[github.com/rhadp-examples/autosd-example](https://github.com/rhadp-examples/autosd-example)
at commit 77bc8fd, where they are `bin/auto-image-builder.sh` and `bin/air`.

## The images a release names

```sh
make device-image DEVICE_TYPE=demo-a TAG=1   # REGISTRY=ghcr.io, NAMESPACE=rhadp-examples unless set; HOST_METRICS=on|off
```

`make device-image` has the cluster's build service build the device image
of one device type with `caib`, from the manifest `make image` builds from,
with `HOST_METRICS` by the same rules: a release's OS image records on the
host exactly when it was built with `on`. The image is built for the
architecture of the machine that runs `make`. caib pushes the bootc
container image as `<registry>/<ns>/<type>-os:<tag>` and its disk as
`<registry>/<ns>/<type>-os-disk:<tag>`, `TAG` being the short commit id
unless set. caib sets no label, so the Makefile then pulls the OS image,
labels it `device.type=<type>` and `version=<tag>`, pushes it again with the
login Podman holds, and prints one JSON object, the only thing on stdout:

```json
{"device_type": "demo-a", "os_image": {"repository": "ghcr.io/<ns>/demo-a-os", "digest": "sha256:<64 hex>"}, "disk": "ghcr.io/<ns>/demo-a-os-disk:1"}
```

The digest is the one the registry reported for the push of the labelled
image. The object feeds `fleetctl`'s files: `os_image.repository` is the
device type's `os_image_repository` and `os_image.digest` the release's
`os_image_digest` ([docs/cli.md](cli.md)). The host agent checks
`device.type` before it stages an update, and reports `version` as the
booted image's. The image carries no app: the images of a release's apps
are built and pushed apart from it.

What it needs, a login of `caib` and Podman's login to the registry, what it
refuses, and its steps one by one are in
[devspace-build.md](devspace-build.md).

## Devices in QEMU

```sh
ADMIN_EMAIL=you@example.com make cloud-up
FLEETCTL_API_KEY=$(cat .fleetd/admin-token) make vm-run DEVICE_TYPE=demo-a
FLEETCTL_API_KEY=$(cat .fleetd/admin-token) make vm-run DEVICE_TYPE=demo-a VM=2 SSH_PORT=2223   # in another terminal
```

`make vm-run` boots one device from the disk `make image` built for the
device type, `images/<type>-<arch>.qcow2`, in QEMU through `device/bin/air`,
in the foreground: the terminal is the device's serial console, and Ctrl-A
X ends the device. It needs `qemu-system-<arch>` on `PATH` and, for a
device's first run, the local fleet service of `STATE_DIR` (`.fleetd`) on
port 8443. A device's files are under `.vms/<VM>/`, `VM` being `1` unless
set:

| File | |
|---|---|
| `disk.qcow2` | the device's own copy of the image's disk, made at its first run; the image's disk stays unchanged |
| `seed/endpoint`, `seed/ca.crt`, `seed/token` | the seed: `https://10.0.2.2:8443` (QEMU's address for the machine that runs it, which the local server certificate names), the CA certificate of `STATE_DIR`, and the device's one-time enrollment token |

At a device's first run `make vm-run` creates the token with the built
`fleetctl enrollment token create`, with the caller's credential
(`FLEETCTL_API_KEY` or fleetctl's configuration), which needs
`enrollments:write`. A device that has its disk and its seed boots from
them again, and no token is created. More devices run beside it, each with
another `VM` and another `SSH_PORT` in a terminal of its own. `make clean`
deletes `.vms/`.

The device has its SSH port forwarded to `SSH_PORT` of this machine,
`2222` unless set; `air` forwards the next free port instead when that one
is taken. The device is given its seed directory: on Linux shared through
`air --sharedir`, elsewhere as a read-only drive with the label `FLEETSEED`.
`fleet-seed.service` copies the three files to `/var/lib/fleet/seed` at the
first boot, where they stay, the token readable by root alone (mode 0600),
and QM reads them at `/etc/fleet/seed`, read-only. The drive can appear
after the unit started, so a device without a shared directory waits up to
10 s for it before it boots on as one without a seed. The device's DID is
the machine id of the `fleet-device did=` line its serial console shows at
every boot.

| Refusal of `make vm-run` | stderr |
|---|---|
| `DEVICE_TYPE` not given | `DEVICE_TYPE is not set: ...` |
| no disk for the device type | `there is no images/<type>-<arch>.qcow2: build it with make image DEVICE_TYPE=<type>` |
| no `qemu-system-<arch>` on `PATH` | `qemu-system-<arch> is not on PATH: ...` |
| a device without a token, and no `ca.crt` in `STATE_DIR` | `there is no <state dir>/ca.crt: start the local fleet service with make cloud-up` |
| `fleetctl` created no token, as with a credential without `enrollments:write` or a fleet service that does not answer | what `fleetctl` printed, then `fleetctl enrollment token create made no token: the credential needs the permission enrollments:write` |

A state directory made before 10.0.2.2 was in the server certificate gets a
new certificate, under the same CA, at the next `make cloud-up`.

### Checks on booted devices

The checks of `test/e2e` that build the device image and boot devices from
it, those of the device (`device_test.go`), the apps (`apps_test.go`), the
features (`features_test.go`), the metrics (`metrics_test.go`) and the OS
image (`os_test.go`), are unlinked: they drove devkit, which is gone, and
the demo workload `ticker`, which is no longer built. They build only with
`-tags booted`, nothing runs them, and they move to the repository of
examples with `ticker`
([ADR 32](adr/32-build-the-device-image-with-aib-and-caib-from-the-makefile.md)).
The OpenShift checks of the same directory still run with
`make e2e-openshift` ([docs/openshift.md](openshift.md)).

## Logging in

The device image is a development image: `root` logs in on the serial
console and over SSH with the password `password`. The manifest,
`device/manifests/device.aib.yml`, holds it as the hash `auth.root_password`:

```yaml
auth:
  root_password: $6$xoLqEUz0cGGJRx01$H3H/bFm0myJPULNMtbSsOFd/2BnHqHkMD92Sfxd.EKM9hXTWSmELG8cf205l6dktomuTcgKGGtGDgtvHVXSWU.
```
