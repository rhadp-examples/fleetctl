//! The apps in QM, brought to the revisions the desired state names.
//!
//! An app's revision is its image together with its config files. For each
//! app of the class `platform-bound` or `independent` whose desired revision
//! is not the one running, the [`Reconciler`] stages the revision, which
//! touches nothing that runs, and then activates it:
//!
//! - **Staging** pulls the image of an independent app unless QM's storage
//!   holds it, [`PULLS`] times at most with a wait of `--pull-retry-seconds`
//!   and then twice that between the attempts, and writes the config files
//!   beside those of the running revision. An app that comes with the OS
//!   image is never pulled, and an image the desired state names for it is
//!   ignored. A staged revision the desired state names no more is dropped
//!   at the next reconcile, its image with it unless a kept revision runs
//!   it.
//! - **Refusing** comes before staging: an app whose name is not letters,
//!   digits, `.`, `_` and `-` with a letter, a digit or `_` first, whose
//!   image holds white space or begins with `-`, or one of whose config
//!   paths is not absolute, has a `.` or `..` on its way or holds a control
//!   character, white space or `:`, is `Failed` for `stage-failed`. An app
//!   whose unit, or drop-in, is a file the agent did not write is `Failed`
//!   for `unit-not-ours`: the agent overwrites, stops and deletes only what
//!   begins as its own files do. Nothing is pulled or written for either.
//! - **Activating** puts the config files in place, each written into the
//!   file that is there, which is the one a running container is shown,
//!   writes the app's unit when it differs from the one there, and
//!   then tells systemd: `daemon-reload` and `restart` when the unit
//!   changed, and otherwise what the app's activation mode says, `restart`,
//!   `reload` (SIGHUP to the container, after every file is written) or
//!   `none`. A device in
//!   the update mode `safe` activates what restarts nothing and holds every
//!   other staged revision until the operator and the device approve the
//!   restart (see [`crate::approval`]): in `AwaitingApproval`, or in
//!   `Denied` once the operator denied it. A held revision is looked at
//!   again with every reconcile, and a device in the mode `automatic` holds
//!   none. A revision that changes neither the unit nor a file in
//!   place is the running one at once: nothing is restarted, signalled,
//!   held or checked. When a file or the unit cannot be written, what the
//!   running revision had in place is put back, and the revision is
//!   `Failed` for `activation-failed`. That an activation began is kept
//!   before anything is put in place and until it settled: a reconcile
//!   that finds it, as after the agent ended in between, takes the unit as
//!   changed and restarts the app, in either update mode.
//!
//! - **Checking** follows every activation, whatever it told systemd: the
//!   app has `--health-timeout-seconds` to be running and healthy (see
//!   `Reconciler::healthy`), asked at once and then every [`HEALTH_POLL`].
//!   One that is not returns to the revision that ran before, which is put
//!   back, unit and config files, and restarted, in either update mode and
//!   without approval: `RolledBack` when that one is healthy in the time.
//!   When it is not either, or there is none, an app that comes with the OS
//!   image loses its drop-in and its config files and is restarted as the
//!   OS image holds it, and any other app is stopped and its unit removed:
//!   `Failed`. A revision that failed is kept as such and not tried again
//!   while the desired state names it; once the desired state names
//!   another revision for the app, whatever comes of that one, it is
//!   forgotten and tried as any other when it is named again.
//!
//! - **Putting back** is for an app whose revision runs and whose unit, or
//!   drop-in, is missing: QM's `/etc` is not kept when the device restarts,
//!   so what the agent wrote there is gone after the restart, while what it
//!   keeps under `/var` stays. Its update is `Staging`, not
//!   `Updated` (see `Reconciler::unless_lost`), and the activation writes
//!   the file again and starts the app as it ran, without an approval in
//!   the update mode `safe`: an app, or a feature without a signal, with a
//!   restart and the check that follows it, and a feature with a signal is
//!   put in place without a start, for its signal to start it. A unit that
//!   is there with another content is left as it is.
//!
//! - **Waiting** is what an app with a `min_os_version` does on an OS image
//!   that is older, `Blocked` for `os-too-old`, or whose version is unknown
//!   or not dot-separated whole numbers, as when the minimum itself is not,
//!   `Blocked` for `os-version-unknown`. Nothing of it is staged; it is
//!   brought to its revision by the first reconcile on an OS image that is
//!   new enough.
//! - **Removing** is for what the agent brought somewhere and the desired
//!   state names no more, which is found in the state directory, so also by
//!   an agent that started again. An independent app is stopped, and its
//!   unit, its config files, its images and its volume `<name>-data` are
//!   deleted: it has no entry any more. One that never got a unit is not
//!   stopped, and a unit of its name that the agent did not write is left
//!   as it is, with the volume. A unit that cannot be deleted keeps the
//!   app's directory, and the removal is done again by the next reconcile.
//!   An app that comes with the OS image
//!   loses its drop-in and its config files, is restarted if it had a
//!   drop-in, and runs on as the OS image holds it. This is done first in a
//!   reconcile, before the entries are told. A desired state without apps
//!   removes every app; without a desired state nothing is reconciled, and
//!   so nothing removed. A device in the update mode `safe` holds a removal
//!   that would stop or restart what runs, that of an app with a revision
//!   running and a unit or a drop-in of the agent's: nothing of the app is
//!   touched, and it keeps an entry, after those of the desired state, in
//!   `AwaitingApproval` or `Denied` for `removal`, until the operator and
//!   the device approve the removal, the mode is `automatic` or the desired
//!   state names the app again.
//!
//! Every change that is held is told with the entries, as the inventory
//! lists it under `changes`: see [`Report`].
//!
//! Each app is decided for itself: one that failed, is blocked or waits
//! holds no other back. An app of another class is left alone and has no
//! entry.
//!
//! # Features
//!
//! The features of the desired state are brought to their revisions after
//! its apps, each as an independent app is, with what [`crate::features`]
//! says differs: which of them are installed at all, that the first
//! revision of one waits for no approval, and that one with a signal gets a
//! unit systemd does not start by itself and is put in place without being
//! started, checked or held. A feature is kept as an app is, under its name
//! in the same directories and with the class `feature-on-demand`, and has
//! its entry among the report's features, never among its apps. One that is
//! installed is not an app that left the desired state: it is removed when
//! the desired state's features name it no more, as an independent app that
//! left is, first in a reconcile. In the update mode `safe` the stop of one
//! that runs is held as the change [`approval::stop_id`] names, and the
//! feature keeps its entry, after those of the desired state, until the
//! operator and the device approve, the desired state is forced, the mode is
//! `automatic`, its signal stops it or the desired state names it again; one
//! that is installed and not started is removed at once in either mode.
//!
//! A feature with a signal is started and stopped by that signal, with
//! `systemctl start` and `systemctl stop`, as [`crate::features`] says:
//! each reconcile is told the signals the device holds and what the fleet
//! service answered for the features that are called for and not installed
//! ([`features::Demand`]), switches what is in place before anything is
//! pulled, and lists a feature that waits for the fleet service or was
//! refused by it. [`run`] reconciles when a signal switches a feature, and
//! asks the fleet service.
//!
//! # What the inventory lists
//!
//! The reconciler says of each app of the desired state where its update
//! stands, an [`Entry`]. The [`Observer`] makes of those what the inventory
//! lists, a [`Listed`] each, by reading of QM what only QM knows, at the
//! time an inventory is made and not while a reconcile runs: the digest and
//! the revision label of the image the app's unit names, the state of its
//! service, and its health. After them it lists every unit of the units
//! directory that the agent did not write and no entry names: an app as the
//! OS image holds it, class `platform-bound`, revision `baked`, no update.
//! That is how an app is listed before a desired state names it, and again
//! after it left one.
//!
//! # Where things are
//!
//! - `<state-dir>/apps/<name>/state.json`: the app's class, the revision
//!   running, the one before it, the one staged, the ones that failed, the
//!   images still to remove, the revision whose activation began and
//!   has not settled (`activating`), and for a feature whether what is in
//!   place was not started (`stopped`).
//! - `<state-dir>/apps/<name>/revisions/<revision>/<path>`: the config files
//!   of the running revision, the one before it and a staged one.
//! - `<state-dir>/apps/<name>/config/<path>`: the config files in place,
//!   which the app's unit shows the container at `<path>`, read-only.
//! - `<units-dir>/<name>.container`: the unit of an independent app or of
//!   a feature, with its image by digest.
//! - `<units-dir>/<name>.container.d/10-fleet.conf`: the drop-in for the
//!   unit of an app that comes with the OS image. The unit itself is never
//!   written. Where the unit mounts something at the path of a config file,
//!   the drop-in clears the unit's volumes and names the others again: see
//!   `Reconciler::taken_over`.
//!
//! # The programs
//!
//! QM is acted on with `podman` and `systemctl`, as [`Programs`] names them.
//! Every command line is in [`call`]. A program that cannot be run is a call
//! that failed, and so is one that has not ended in its time, which is
//! killed with whatever it started: [`QUESTION_LIMIT`] for a call that asks
//! (`is-active`, `healthcheck run`, `image inspect`, `image exists`),
//! [`CHANGE_LIMIT`] for one that changes something (`daemon-reload`,
//! `restart`, `start`, `stop`, `kill`, `rmi`, `volume rm`) and
//! [`PULL_LIMIT`] for a
//! `pull`, unless the [`Config`] says otherwise.

use std::collections::BTreeSet;
use std::ffi::OsStr;
use std::fs;
use std::io::{Read, Write};
use std::os::unix::process::CommandExt;
use std::path::{Component, Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::mpsc;
use std::time::{Duration, Instant};

use hostlink::PlatformApp;
use serde::{Deserialize, Serialize};
use serde_json::json;
use tokio::sync::{mpsc as answers, watch};

use crate::approval::{self, Approval, Approvals, Change, Device};
use crate::desired::{App, DesiredState, Feature, UpdateMode};
use crate::features::{self, Demand, Plan, Signals, Switch};
use crate::host::Reading;
use crate::inventory::{at, changed};
use crate::registry::{self, Credentials, Front, Refusal};
use crate::state::{self, State};

/// How long an activated revision has to be running and healthy, unless
/// `--health-timeout-seconds` says otherwise.
pub const HEALTH_TIMEOUT: Duration = Duration::from_secs(120);

/// The wait between two looks at whether an activated revision is running
/// and healthy; the last one is as long as the time that is left.
pub const HEALTH_POLL: Duration = Duration::from_secs(2);

/// The wait before an image that could not be pulled is pulled again, unless
/// `--pull-retry-seconds` says otherwise. The wait after that is twice it.
pub const PULL_RETRY: Duration = Duration::from_secs(5);

/// The pause before the agent starts or stops a feature again whose start or
/// stop by its signal failed.
pub const SWITCH_RETRY: Duration = Duration::from_secs(5);

/// How long a call that asks QM something has to answer: whether a unit is
/// active, a container healthy, an image in the storage, and what an image
/// is.
pub const QUESTION_LIMIT: Duration = Duration::from_secs(10);

/// How long a call that changes something in QM has, the pull of an image
/// apart: systemd reading its units, a restart, a stop, a signal, and the
/// removal of an image or a volume.
pub const CHANGE_LIMIT: Duration = Duration::from_secs(120);

/// How long one pull of an image has.
pub const PULL_LIMIT: Duration = Duration::from_secs(1800);

/// Where QM's quadlet units are, unless `--units-dir` says otherwise.
pub const UNITS_DIR: &str = "/etc/containers/systemd";

/// How often an image is pulled before the agent gives its revision up.
pub const PULLS: u32 = 3;

/// The directory of the state directory that holds a directory per app.
const APPS: &str = "apps";

/// The file of an app's directory that holds its [`Kept`].
const STATE: &str = "state.json";

/// The directory of an app's directory with the config files in place.
const CONFIG: &str = "config";

/// The directory of an app's directory with a directory per kept revision.
const REVISIONS: &str = "revisions";

/// The drop-in of a baked unit's `.container.d` directory.
const DROP_IN: &str = "10-fleet.conf";

/// How the unit and the drop-in the agent writes begin.
const WRITER: &str = "# Written by the app agent for the revision the fleet service names:\n\
                      # a change made here is overwritten.\n";

/// The longest pause between two looks at whether a program has ended.
const CALL_POLL: Duration = Duration::from_millis(10);

/// How long what a program printed is waited for once it has ended: longer
/// only when something it started still holds its output.
const OUTPUT_GRACE: Duration = Duration::from_secs(1);

/// The revision of an app that runs as the OS image holds it.
const BAKED: &str = "baked";

/// Why an app left a revision that was not running and healthy in time.
const UNHEALTHY: &str = "health-check-failed";

/// What `systemctl is-active` prints for a unit that runs.
const ACTIVE: &str = "active";

/// The state of a unit that `systemctl` did not tell.
pub(crate) const UNKNOWN: &str = "unknown";

/// The class of an app that comes with the OS image.
const PLATFORM_BOUND: &str = "platform-bound";

/// The class of an app whose image is pulled and whose unit the agent
/// writes.
const INDEPENDENT: &str = "independent";

/// The class of a feature: its image is pulled and its unit written, as an
/// independent app's are.
const FEATURE_ON_DEMAND: &str = "feature-on-demand";

/// Why the update of an app that left the desired state waits.
const REMOVAL: &str = "removal";

/// What `podman image inspect` prints of an image: its digest, a space, and
/// its label `org.opencontainers.image.revision`.
const INSPECT_FORMAT: &str = "{{.Digest}} {{index .Labels \"org.opencontainers.image.revision\"}}";

/// The exit code of `podman` for a call it could not do, which
/// `healthcheck run` gives for a container without a health check.
const PODMAN_COULD_NOT: i32 = 125;

/// What `podman healthcheck run` says of a container whose image defines no
/// health check, in small letters.
const NO_HEALTH_CHECK: [&str; 3] = [
    "no defined healthcheck",
    "no healthcheck",
    "no health check",
];

/// The command lines of `podman` and `systemctl`, without the program.
pub(crate) mod call {
    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(ToString::to_string).collect()
    }

    /// Exits 0 when QM's storage holds the image, and 1 when it does not.
    pub fn image_exists(image: &str) -> Vec<String> {
        args(&["image", "exists", image])
    }

    /// Pulls the image, by the reference the desired state gives.
    pub fn pull(image: &str) -> Vec<String> {
        args(&["pull", image])
    }

    /// Removes the image from QM's storage.
    pub fn remove_image(image: &str) -> Vec<String> {
        args(&["rmi", image])
    }

    /// Removes the volume an app keeps its data in.
    pub fn remove_volume(volume: &str) -> Vec<String> {
        args(&["volume", "rm", volume])
    }

    /// Has systemd read the units again.
    pub fn daemon_reload() -> Vec<String> {
        args(&["daemon-reload"])
    }

    /// Restarts a unit, or starts one that does not run.
    pub fn restart(unit: &str) -> Vec<String> {
        args(&["restart", unit])
    }

    /// Tells a container's first process to read its config again. A
    /// signal to the unit would reach conmon too, which ends on it, and
    /// systemd would start the unit again.
    pub fn reload(container: &str) -> Vec<String> {
        args(&["kill", "--signal=SIGHUP", container])
    }

    /// Starts a unit that does not run, and leaves one that runs alone.
    pub fn start(unit: &str) -> Vec<String> {
        args(&["start", unit])
    }

    /// Asks for the start of a unit that does not run, and returns without
    /// waiting for the start to end.
    pub fn start_no_block(unit: &str) -> Vec<String> {
        args(&["start", "--no-block", unit])
    }

    /// Asks for the restart of a unit, and returns without waiting for the
    /// start to end.
    pub fn restart_no_block(unit: &str) -> Vec<String> {
        args(&["restart", "--no-block", unit])
    }

    /// Stops a unit.
    pub fn stop(unit: &str) -> Vec<String> {
        args(&["stop", unit])
    }

    /// Prints the unit's state, `active` for one that runs.
    pub fn is_active(unit: &str) -> Vec<String> {
        args(&["is-active", unit])
    }

    /// Prints whether systemd has loaded the unit: `loaded` when it has
    /// it, `not-found` when it has none. It asks systemd itself, where
    /// `cat` would read the unit's files from the caller's own filesystem.
    pub fn load_state(unit: &str) -> Vec<String> {
        args(&["show", "--property=LoadState", "--value", unit])
    }

    /// Prints the id systemd gave the unit's current run, a new one at each
    /// start and restart, and nothing for a unit it never ran.
    pub fn invocation(unit: &str) -> Vec<String> {
        args(&["show", "--property=InvocationID", "--value", unit])
    }

    /// Runs the health check of a container: exits 0 when it is healthy
    /// and 1 when it is not.
    pub fn health_check(container: &str) -> Vec<String> {
        args(&["healthcheck", "run", container])
    }

    /// Prints one line of an image in QM's storage: what
    /// [`INSPECT_FORMAT`](super::INSPECT_FORMAT) says.
    pub fn inspect(image: &str) -> Vec<String> {
        args(&["image", "inspect", "--format", super::INSPECT_FORMAT, image])
    }
}

/// The directory the agent keeps what must not outlast a start of the
/// device in, as the auth file of a pull.
pub const RUNTIME_DIR: &str = "/run/app-agent";

/// The file of the runtime directory that holds the credential of the pull
/// under way, and is there for no longer.
pub const AUTH_FILE: &str = "auth.json";

/// The programs the reconciler acts on QM with.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Programs {
    pub podman: PathBuf,
    pub systemctl: PathBuf,
}

impl Default for Programs {
    /// The programs by their names, which the system finds on `PATH`.
    fn default() -> Programs {
        Programs {
            podman: "podman".into(),
            systemctl: "systemctl".into(),
        }
    }
}

/// Where and how the reconciler works.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Config {
    /// The agent's state directory.
    pub state_dir: PathBuf,
    /// The directory of QM's quadlet units.
    pub units_dir: PathBuf,
    pub programs: Programs,
    /// How long an activated revision has to be running and healthy.
    pub health_timeout: Duration,
    /// The wait before the second pull of an image; the wait before the
    /// third is twice it.
    pub pull_retry: Duration,
    /// How long a call that asks QM something has to answer.
    pub question_limit: Duration,
    /// How long a call that changes something in QM has, a pull apart.
    pub change_limit: Duration,
    /// How long one pull of an image has.
    pub pull_limit: Duration,
    /// The pause before a feature is started or stopped again by its signal
    /// after a start or a stop that failed.
    pub switch_retry: Duration,
    /// Where the agent asks for the pull credential of a registry front;
    /// none for a reconciler that pulls every image without one.
    pub credentials: Option<Credentials>,
    /// The directory the auth file of a pull is written into.
    pub runtime_dir: PathBuf,
}

impl Config {
    /// A reconciler's config with these directories, the programs as the
    /// system finds them and the waits of a device.
    #[must_use]
    pub fn new(state_dir: &Path, units_dir: &Path) -> Config {
        Config {
            state_dir: state_dir.into(),
            units_dir: units_dir.into(),
            programs: Programs::default(),
            health_timeout: HEALTH_TIMEOUT,
            pull_retry: PULL_RETRY,
            question_limit: QUESTION_LIMIT,
            change_limit: CHANGE_LIMIT,
            pull_limit: PULL_LIMIT,
            switch_retry: SWITCH_RETRY,
            credentials: None,
            runtime_dir: RUNTIME_DIR.into(),
        }
    }

    /// Asks QM something with `podman`, within the time of a question.
    fn ask_podman(&self, args: &[String]) -> Ran {
        ask(&self.programs.podman, args, self.question_limit)
    }

    /// Asks QM something with `systemctl`, within the time of a question.
    fn ask_systemctl(&self, args: &[String]) -> Ran {
        ask(&self.programs.systemctl, args, self.question_limit)
    }

    /// Changes something in QM with `podman`, within the time of a change.
    fn podman(&self, args: &[String]) -> Ran {
        execute(&self.programs.podman, args, self.change_limit)
    }

    /// Changes something in QM with `systemctl`, within the time of a
    /// change.
    fn systemctl(&self, args: &[String]) -> Ran {
        execute(&self.programs.systemctl, args, self.change_limit)
    }
}

/// Where an app's update stands. Each is read under its name of before the
/// names were lowercase too, as an agent of then kept it in [`STATE`].
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
pub enum UpdateState {
    #[serde(alias = "Staging")]
    Staging,
    #[serde(alias = "Activating")]
    Activating,
    #[serde(alias = "Updated")]
    Updated,
    #[serde(alias = "RolledBack")]
    RolledBack,
    #[serde(alias = "Failed")]
    Failed,
    #[serde(alias = "Blocked")]
    Blocked,
    #[serde(alias = "AwaitingApproval")]
    AwaitingApproval,
    /// Held as in `AwaitingApproval`, after an operator denied the change.
    #[serde(alias = "Denied")]
    Denied,
}

impl From<approval::State> for UpdateState {
    /// The state of an update whose change is held back in `state`.
    fn from(state: approval::State) -> UpdateState {
        match state {
            approval::State::AwaitingApproval => UpdateState::AwaitingApproval,
            approval::State::Denied => UpdateState::Denied,
        }
    }
}

/// What the inventory says of an app's update.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Update {
    pub state: UpdateState,
    /// Why the update failed or waits.
    pub reason: Option<String>,
    /// The revision the update is for; none for a removal that waits.
    pub revision: Option<String>,
    /// The revision the app returned from.
    pub failed_revision: Option<String>,
    /// Whether the revision was activated without the approvals it needed,
    /// because an operator forced the desired state. The inventory names
    /// the key only while it is true.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub forced: bool,
}

impl Update {
    /// The update of the revision `revision` in `state`.
    fn of(state: UpdateState, revision: &str) -> Update {
        Update {
            state,
            reason: None,
            revision: Some(revision.into()),
            failed_revision: None,
            forced: false,
        }
    }

    /// The update of the revision `revision` in `state` for `reason`.
    fn because(state: UpdateState, reason: &str, revision: &str) -> Update {
        Update {
            reason: Some(reason.into()),
            ..Update::of(state, revision)
        }
    }

    /// The update of a revision that failed, as it is kept. A revision the
    /// app ran and returned from is named as the one that failed.
    fn of_failed(failed: &Failed) -> Update {
        Update {
            failed_revision: (failed.reason == UNHEALTHY).then(|| failed.revision.clone()),
            ..Update::because(failed.state, &failed.reason, &failed.revision)
        }
    }
}

/// An app's entry in the inventory.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Entry {
    pub name: String,
    pub class: String,
    /// The revision that runs: `baked` for an app that runs as the OS image
    /// holds it, and none for an independent app that does not run yet.
    pub revision: Option<String>,
    /// The digest of the running revision's config files.
    pub config_digest: Option<String>,
    pub update: Option<Update>,
}

/// The apps' entries, the features' entries, the changes of them that the
/// device holds back, and the change of the desired state they were worked
/// out for: 0 before any.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Report {
    pub change: u64,
    pub apps: Vec<Entry>,
    /// The restarts and the removals the device holds back, in the order of
    /// the entries they are of: the apps' first, then the features'.
    pub pending: Vec<Change>,
    /// The features of the desired state that are installed, are being
    /// installed or failed, and those that are called for and wait for the
    /// fleet service or were refused by it: the desired state's features in
    /// its order, then the features the device could ask for. None of them
    /// is among `apps`.
    pub features: Vec<features::Entry>,
}

/// Whether an app is healthy, as the inventory says it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Health {
    /// The health check of the app's container passes.
    Healthy,
    /// It does not, or `podman` could not be asked.
    Unhealthy,
    /// The container has no health check, or the app does not run.
    None,
}

/// An app as the inventory lists it: what the reconciler says of it, and
/// what QM said of it when the inventory was made.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Listed {
    pub name: String,
    pub class: String,
    /// The revision that runs, as in [`Entry`].
    pub revision: Option<String>,
    /// The digest of the image the app's unit names, as QM's storage holds
    /// it; none when the app has no unit or `podman` does not tell.
    pub image_digest: Option<String>,
    /// That image's label `org.opencontainers.image.revision`, if it has
    /// one.
    pub image_revision: Option<String>,
    /// The digest of the running revision's config files.
    pub config_digest: Option<String>,
    /// What `systemctl is-active` prints for the app's service; `unknown`
    /// when it prints nothing or cannot be run.
    pub unit_state: String,
    pub health: Health,
    pub update: Option<Update>,
}

impl Listed {
    /// The app of `entry` with nothing read of QM: no image, a unit in an
    /// unknown state and no health.
    #[must_use]
    pub fn unobserved(entry: Entry) -> Listed {
        Listed {
            name: entry.name,
            class: entry.class,
            revision: entry.revision,
            image_digest: None,
            image_revision: None,
            config_digest: entry.config_digest,
            unit_state: UNKNOWN.into(),
            health: Health::None,
            update: entry.update,
        }
    }
}

/// Reads of QM what the inventory lists of each app beside the reconciler's
/// entries, and finds the apps of the OS image that have none. It changes
/// nothing, in QM or in the state directory.
#[derive(Clone, Debug)]
pub struct Observer {
    config: Config,
}

impl Observer {
    /// An observer of the QM that a reconciler with `config` acts on.
    #[must_use]
    pub fn new(config: Config) -> Observer {
        Observer { config }
    }

    /// The apps as an inventory lists them now: one for each of `entries`,
    /// in their order, and after them, in the order of their names, one for
    /// each unit of the units directory that the agent did not write and
    /// that no entry names, which is an app as the OS image holds it.
    ///
    /// For each app this runs `systemctl is-active` and, for one that is
    /// active, `podman healthcheck run`, and `podman image inspect` for one
    /// whose unit names an image.
    #[must_use]
    pub fn list(&self, entries: &[Entry]) -> Vec<Listed> {
        let baked = self
            .baked()
            .into_iter()
            .filter(|name| entries.iter().all(|entry| &entry.name != name))
            .map(|name| Entry {
                name,
                class: PLATFORM_BOUND.into(),
                revision: Some(BAKED.into()),
                config_digest: None,
                update: None,
            });
        entries
            .iter()
            .cloned()
            .chain(baked)
            .map(|entry| self.look(entry))
            .collect()
    }

    /// The features as an inventory lists them now: one for each of
    /// `entries`, in their order.
    ///
    /// For each feature that is installed this runs `systemctl is-active`
    /// and, for one that is active, `podman healthcheck run`.
    #[must_use]
    pub fn features(&self, entries: &[features::Entry]) -> Vec<features::Listed> {
        entries
            .iter()
            .cloned()
            .map(|entry| {
                let name = entry.name.clone();
                features::Listed::of(entry, || {
                    // A name that can be no unit's has no unit to ask for.
                    if !usable_name(&name) {
                        return (UNKNOWN.into(), Health::None);
                    }
                    let unit_state = unit_state(&self.config, &name);
                    let health = if unit_state == ACTIVE {
                        health(&self.config, &name)
                    } else {
                        Health::None
                    };
                    (unit_state, health)
                })
            })
            .collect()
    }

    /// The platform-bound apps of QM with whether each is healthy, as the
    /// host agent is told them with every status it is asked for: the
    /// platform-bound ones of `entries`, in their order, and after them, in
    /// the order of their names, the apps of the OS image that no entry
    /// names. An app is healthy when its unit is active and the health check
    /// of its container does not fail; one without a health check is healthy
    /// while it runs.
    ///
    /// For each of them this runs `systemctl is-active` and, for one that is
    /// active, `podman healthcheck run`.
    #[must_use]
    pub fn platform_apps(&self, entries: &[Entry]) -> Vec<PlatformApp> {
        let named = entries
            .iter()
            .filter(|entry| entry.class == PLATFORM_BOUND)
            .map(|entry| entry.name.clone());
        let baked = self
            .baked()
            .into_iter()
            .filter(|name| entries.iter().all(|entry| &entry.name != name));
        named
            .chain(baked)
            .map(|name| {
                let healthy = usable_name(&name)
                    && unit_state(&self.config, &name) == ACTIVE
                    && health(&self.config, &name) != Health::Unhealthy;
                PlatformApp { name, healthy }
            })
            .collect()
    }

    /// The names of the units in the units directory that the agent did
    /// not write, sorted.
    fn baked(&self) -> Vec<String> {
        let mut names: Vec<String> = fs::read_dir(&self.config.units_dir)
            .into_iter()
            .flatten()
            .flatten()
            .map(|entry| entry.path())
            .filter(|path| path.extension().is_some_and(|kind| kind == "container"))
            .filter(|path| fs::read_to_string(path).is_ok_and(|unit| !unit.starts_with(WRITER)))
            .filter_map(|path| Some(path.file_stem()?.to_str()?.to_string()))
            .filter(|name| usable_name(name))
            .collect();
        names.sort();
        names
    }

    /// The app of `entry` with what QM says of it now.
    fn look(&self, entry: Entry) -> Listed {
        // A name that can be no unit's has no unit to ask for.
        if !usable_name(&entry.name) {
            return Listed::unobserved(entry);
        }
        let (image_digest, image_revision) =
            self.unit_image(&entry.name).map_or((None, None), |image| {
                let ran = self.config.ask_podman(&call::inspect(&image));
                if ran.succeeded() {
                    inspected(ran.stdout.lines().next().unwrap_or_default())
                } else {
                    (None, None)
                }
            });
        let unit_state = unit_state(&self.config, &entry.name);
        let health = if unit_state == ACTIVE {
            health(&self.config, &entry.name)
        } else {
            Health::None
        };
        Listed {
            image_digest,
            image_revision,
            unit_state,
            health,
            ..Listed::unobserved(entry)
        }
    }

    /// The image the unit of the app `name` names: the one the agent wrote
    /// into the unit of an independent app, and the one of the baked unit
    /// of an app that comes with the OS image. None for an app without a
    /// unit, as an independent one that does not run yet.
    fn unit_image(&self, name: &str) -> Option<String> {
        let unit = self.config.units_dir.join(format!("{name}.container"));
        fs::read_to_string(unit).ok()?.lines().find_map(|line| {
            let image = line.trim().strip_prefix("Image=")?.trim();
            (!image.is_empty()).then(|| image.to_string())
        })
    }
}

/// The digest and the revision label in a line that `podman image inspect`
/// printed as [`INSPECT_FORMAT`] says: the digest is what stands before the
/// first space and the label what stands after it. Either is none when
/// nothing stands there, or something in angle brackets, as the `<no value>`
/// a template prints for a label the image does not have.
fn inspected(line: &str) -> (Option<String>, Option<String>) {
    let (digest, label) = line.split_once(' ').unwrap_or((line, ""));
    let told = |text: &str| {
        let text = text.trim();
        (!text.is_empty() && !text.starts_with('<')).then(|| text.to_string())
    };
    (told(digest), told(label))
}

/// What `systemctl is-active` prints for the service of the app `name`, its
/// first line: `active` for one that runs. [`UNKNOWN`] when it prints
/// nothing, cannot be run or does not answer in time.
fn unit_state(config: &Config, name: &str) -> String {
    let ran = config.ask_systemctl(&call::is_active(&service(name)));
    match ran.stdout.lines().next().map(str::trim) {
        Some(state) if !state.is_empty() => state.into(),
        _ => UNKNOWN.into(),
    }
}

/// The health of the container of the app `name`, which runs: healthy when
/// `podman healthcheck run` exits 0, and none when it says that the
/// container has no health check. It says so with the exit code 125, or
/// with a message, on either output, that holds one of [`NO_HEALTH_CHECK`],
/// whatever the case of its letters. Anything else is unhealthy, also a
/// `podman` that cannot be run or does not answer in time.
fn health(config: &Config, name: &str) -> Health {
    let check = config.ask_podman(&call::health_check(name));
    let said = check.printed.to_lowercase();
    if check.succeeded() {
        Health::Healthy
    } else if check.code == Some(PODMAN_COULD_NOT)
        || NO_HEALTH_CHECK.iter().any(|none| said.contains(none))
    {
        Health::None
    } else {
        Health::Unhealthy
    }
}

/// The classes of apps the reconciler brings to their revisions.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "kebab-case")]
enum Class {
    /// The app's image and unit come with the OS image.
    PlatformBound,
    /// The app's image is pulled and its unit written.
    Independent,
    /// A feature of the desired state: its image is pulled and its unit
    /// written, and it is no app that left when the desired state's apps do
    /// not name it.
    FeatureOnDemand,
}

impl Class {
    /// The class of an app of the desired state's apps that the reconciler
    /// acts on; `None` for any other, as for a feature that is named among
    /// the apps.
    fn of(app: &App) -> Option<Class> {
        match app.class.as_str() {
            PLATFORM_BOUND => Some(Class::PlatformBound),
            INDEPENDENT => Some(Class::Independent),
            _ => None,
        }
    }

    /// The class as a desired state and the inventory name it.
    fn name(self) -> &'static str {
        match self {
            Class::PlatformBound => PLATFORM_BOUND,
            Class::Independent => INDEPENDENT,
            Class::FeatureOnDemand => FEATURE_ON_DEMAND,
        }
    }

    /// Whether the agent pulls the image and writes the unit of an app of
    /// the class: not for one that comes with the OS image, which gets a
    /// drop-in at most.
    fn written(self) -> bool {
        match self {
            Class::PlatformBound => false,
            Class::Independent | Class::FeatureOnDemand => true,
        }
    }
}

/// A revision of an app as the agent keeps it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
struct Revision {
    revision: String,
    /// The image the unit runs; none for an app that comes with the OS
    /// image.
    image: Option<String>,
    config_digest: String,
    /// The paths of its config files, as the app reads them.
    paths: Vec<String>,
    /// Whether its unit is one that systemd does not start by itself: that
    /// of a feature with a signal. It is part of what is in place, so a
    /// feature whose desired state gives or takes its signal is brought to
    /// the other unit though the revision's name stays.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    by_signal: bool,
}

impl Revision {
    /// The revision the desired state names for `app`, with a unit that
    /// systemd starts by itself unless it is `by_signal`.
    fn of(app: &App, class: Class, by_signal: bool) -> Revision {
        Revision {
            revision: app.revision.clone(),
            image: app.image.clone().filter(|_| class.written()),
            config_digest: app.config_digest.clone(),
            paths: app
                .config_files
                .iter()
                .map(|file| file.path.clone())
                .collect(),
            by_signal,
        }
    }

    /// Whether `other` is this revision but for where its image is pulled
    /// from: the same revision, config digest, config paths and kind of
    /// unit, each with an image. The fleet service names one revision under
    /// another reference when the registry the device pulls through
    /// changes, and nothing of what runs is new then.
    fn same_but_image(&self, other: &Revision) -> bool {
        self.image.is_some()
            && other.image.is_some()
            && self.revision == other.revision
            && self.config_digest == other.config_digest
            && self.paths == other.paths
            && self.by_signal == other.by_signal
    }

    /// The name of the revision's directory under [`REVISIONS`].
    fn id(&self) -> String {
        self.revision
            .chars()
            .map(|c| {
                if c.is_ascii_alphanumeric() || c == '-' || c == '.' {
                    c
                } else {
                    '_'
                }
            })
            .collect()
    }
}

/// A revision that failed, which is not tried again while the desired state
/// names it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize, Deserialize)]
struct Failed {
    revision: String,
    state: UpdateState,
    reason: String,
}

/// What the agent keeps of an app, in [`STATE`].
#[derive(Clone, Debug, Default, PartialEq, Eq, Serialize, Deserialize)]
struct Kept {
    /// The class the desired state last gave the app, which says what is
    /// done with it when the desired state names it no more.
    #[serde(default)]
    class: Option<Class>,
    /// The revision that runs; none while the app runs as the OS image
    /// holds it, or not at all.
    running: Option<Revision>,
    /// The revision that ran before it.
    previous: Option<Revision>,
    /// A revision that is staged and not activated.
    staged: Option<Revision>,
    failed: Vec<Failed>,
    /// Images of revisions that are gone, still to remove from the storage.
    remove_images: Vec<String>,
    /// The revision whose activation began and has not settled: what is in
    /// place, config files and unit, may be that revision's in part, and
    /// systemd may not have been told of it. None while nothing is being
    /// activated.
    #[serde(default)]
    activating: Option<String>,
    /// The revision that was activated without the approvals it needed,
    /// because an operator forced the desired state that named it. It is
    /// kept for as long as the desired state names that revision, so that
    /// the inventory says so whichever agent makes it.
    #[serde(default)]
    forced: Option<String>,
    /// Whether the revision that `running` names is in place and was not
    /// started: a feature that waits for its signal. False for an app, and
    /// for a feature that was started.
    #[serde(default, skip_serializing_if = "std::ops::Not::not")]
    stopped: bool,
}

impl Kept {
    /// Whether `wanted` is the revision that runs, with no activation under
    /// way: all that can be left to do for it is to put back what was lost
    /// of it, as its unit after a restart of the device.
    fn settled_on(&self, wanted: &Revision) -> bool {
        self.activating.is_none() && self.running.as_ref() == Some(wanted)
    }

    /// What is in place of a feature, as its entry says it: the revision,
    /// and whether it was started. None while none is.
    fn in_place(&self) -> Option<features::InPlace<'_>> {
        self.running.as_ref().map(|running| features::InPlace {
            revision: &running.revision,
            started: !self.stopped,
        })
    }

    /// The revision `wanted` as the agent holds it: with the image
    /// reference of the kept revision, running, staged or the one before,
    /// that it is but for its image reference, and as it is when there is
    /// none. So the reference an image was pulled under stays the one in
    /// the unit and in what is kept, and nothing is pulled for a revision
    /// only because the desired state names it somewhere else.
    fn held(&self, wanted: Revision) -> Revision {
        let kept = [&self.running, &self.staged, &self.previous]
            .into_iter()
            .flatten()
            .find(|kept| kept.same_but_image(&wanted));
        match kept {
            Some(kept) => kept.clone(),
            None => wanted,
        }
    }

    /// Whether a revision the agent keeps runs this image, so that QM's
    /// storage holds it.
    fn holds_image(&self, image: &str) -> bool {
        [&self.running, &self.previous, &self.staged]
            .into_iter()
            .flatten()
            .any(|revision| revision.image.as_deref() == Some(image))
    }

    /// Every image QM's storage may hold for the app: those of the kept
    /// revisions and those still to remove, each once.
    fn images(&self) -> Vec<String> {
        let mut images: Vec<String> = Vec::new();
        let kept = [&self.running, &self.previous, &self.staged];
        let of_revisions = kept
            .into_iter()
            .flatten()
            .filter_map(|revision| revision.image.as_ref());
        for image in of_revisions.chain(&self.remove_images) {
            if !images.contains(image) {
                images.push(image.clone());
            }
        }
        images
    }

    /// Notes the image of a revision that is gone for removal, unless a
    /// kept revision runs it.
    fn discard_image(&mut self, gone: &Revision) {
        if let Some(image) = &gone.image {
            if !self.holds_image(image) && !self.remove_images.contains(image) {
                self.remove_images.push(image.clone());
            }
        }
    }
}

/// How a staged revision reaches the app.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Activation {
    /// The app is restarted, after systemd has read a changed unit.
    Restart,
    /// The app is told to read its config again.
    Reload,
    /// The app is told nothing.
    Nothing,
}

/// How a revision is put in place where a feature differs from an app, which
/// is put in place as the default says.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
struct Manner {
    /// Whether the unit is one that systemd does not start by itself.
    by_signal: bool,
    /// Whether the revision is put in place without being started: systemd
    /// reads a unit that changed, and nothing is restarted, signalled, held
    /// or checked.
    stopped: bool,
}

impl Manner {
    /// How the reconciler puts a revision of `feature` in place to do what
    /// `plan` says, with what is `kept` of it: without a start when the
    /// plan is to stage it, unless a revision of it is in place and was
    /// started, which is then brought to the next one as it runs.
    fn of(feature: &Feature, plan: Plan, kept: &Kept) -> Manner {
        let runs = kept.running.is_some() && !kept.stopped;
        Manner {
            by_signal: feature.signal.is_some(),
            stopped: plan == Plan::Stage && !runs,
        }
    }
}

/// The file that makes an app's unit what a revision needs, and its content:
/// `None` when the revision needs no such file.
struct Unit {
    path: PathBuf,
    content: Option<String>,
}

impl Unit {
    /// Whether the file is not what the revision needs.
    fn differs(&self) -> bool {
        fs::read_to_string(&self.path).ok() != self.content
    }

    /// Makes the file what the revision needs: written whole, or removed.
    ///
    /// # Errors
    ///
    /// A file there that the agent did not write, which it leaves alone,
    /// and why the file could not be written or removed.
    fn write(&self) -> Result<(), String> {
        if foreign(&self.path) {
            return Err(not_ours(&self.path));
        }
        match &self.content {
            Some(content) => write_file(&self.path, content.as_bytes()),
            None => match fs::remove_file(&self.path) {
                Err(err) if err.kind() != std::io::ErrorKind::NotFound => {
                    Err(format!("{}: {err}", self.path.display()))
                }
                _ => Ok(()),
            },
        }
    }
}

/// The values of `Volume=` in the section `[Container]` of a quadlet unit,
/// in their order. An empty one clears those before it, as quadlet reads it.
fn unit_volumes(unit: &str) -> Vec<String> {
    let mut volumes = Vec::new();
    let mut in_container = false;
    for line in unit.lines().map(str::trim) {
        if line.starts_with('[') {
            in_container = line == "[Container]";
        } else if let Some((key, value)) = line.split_once('=') {
            if in_container && key.trim() == "Volume" {
                match value.trim() {
                    "" => volumes.clear(),
                    value => volumes.push(value.to_string()),
                }
            }
        }
    }
    volumes
}

/// The path in the container that a `Volume=` value mounts at: the second
/// of its parts between colons, or the only one.
fn mounted_at(volume: &str) -> &str {
    let mut parts = volume.split(':');
    let first = parts.next().unwrap_or_default();
    parts.next().unwrap_or(first)
}

/// Whether the file at `path` is one the agent wrote: a unit or a drop-in
/// that begins as its own do.
fn ours(path: &Path) -> bool {
    fs::read(path).is_ok_and(|content| content.starts_with(WRITER.as_bytes()))
}

/// Whether something is at `path` that the agent did not write, or that it
/// cannot read to tell: it is not the agent's to overwrite, stop or delete.
fn foreign(path: &Path) -> bool {
    match fs::read(path) {
        Ok(content) => !content.starts_with(WRITER.as_bytes()),
        Err(err) => err.kind() != std::io::ErrorKind::NotFound,
    }
}

/// Why a unit at `path` that the agent did not write is left alone.
fn not_ours(path: &Path) -> String {
    format!("{}: a unit the agent did not write", path.display())
}

/// What a program that ran left; no exit code when it could not be run, a
/// signal ended it, or it did not end in its time.
pub(crate) struct Ran {
    pub(crate) code: Option<i32>,
    /// What it printed on its output alone, as it printed it.
    pub(crate) stdout: String,
    /// What it printed, on its output and for errors: why it could not be
    /// run when it could not.
    pub(crate) printed: String,
    /// What it printed for errors alone, or why it could not be run.
    reason: String,
    /// Whether it was ended because it had not ended in its time.
    timed_out: bool,
}

impl Ran {
    pub(crate) fn succeeded(&self) -> bool {
        self.code == Some(0)
    }

    /// What a program left that gave no answer, for `reason`.
    fn unanswered(reason: String, timed_out: bool) -> Ran {
        Ran {
            code: None,
            stdout: String::new(),
            printed: reason.clone(),
            reason,
            timed_out,
        }
    }
}

/// Reads `stream` to its end on a thread of its own and hands on what it
/// read: a program that fills one output while the other is read does not
/// wait for ever.
fn read_aside(stream: Option<impl Read + Send + 'static>) -> mpsc::Receiver<Vec<u8>> {
    let (told, read) = mpsc::channel();
    std::thread::spawn(move || {
        let mut content = Vec::new();
        if let Some(mut stream) = stream {
            let _ = stream.read_to_end(&mut content);
        }
        // Nobody waits for it when the program was ended.
        let _ = told.send(content);
    });
    read
}

/// Kills a program that has not ended, and whatever it started: it runs in
/// a process group of its own.
fn end(child: &mut Child) {
    if let Ok(group) = libc::pid_t::try_from(child.id()) {
        // SAFETY: kill takes a process group and a signal number and
        // touches no memory of this process. The child has not been waited
        // for, so the group is still its own.
        unsafe {
            libc::kill(-group, libc::SIGKILL);
        }
    }
    let _ = child.kill();
    let _ = child.wait();
}

/// Runs a program to its end and says nothing of how it ended: for a
/// question whose answer may be no. A program that has not ended after
/// `limit` is killed with whatever it started, which is logged, and counts
/// as one that failed.
pub(crate) fn ask(program: &Path, args: &[String], limit: Duration) -> Ran {
    ask_with(program, args, limit, &[])
}

/// As [`ask`], with the variables `env` in the program's environment
/// beside the agent's own.
fn ask_with(program: &Path, args: &[String], limit: Duration, env: &[(&str, &OsStr)]) -> Ran {
    let started = Command::new(program)
        .args(args)
        .envs(env.iter().copied())
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .process_group(0)
        .spawn();
    let mut child = match started {
        Ok(child) => child,
        Err(err) => return Ran::unanswered(err.to_string(), false),
    };
    let (stdout, stderr) = (
        read_aside(child.stdout.take()),
        read_aside(child.stderr.take()),
    );
    let began = Instant::now();
    let mut pause = Duration::from_micros(500);
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) if began.elapsed() < limit => {
                std::thread::sleep(pause.min(limit.saturating_sub(began.elapsed())));
                pause = (pause * 2).min(CALL_POLL);
            }
            _ => {
                end(&mut child);
                let seconds = limit.as_secs_f64();
                hostlink::log(
                    "warn",
                    "app-call-timed-out",
                    json!({"program": program.display().to_string(), "args": args, "seconds": seconds}),
                );
                return Ran::unanswered(format!("not ended after {seconds} s"), true);
            }
        }
    };
    let printed = |read: mpsc::Receiver<Vec<u8>>| {
        let content = read.recv_timeout(OUTPUT_GRACE).unwrap_or_default();
        String::from_utf8_lossy(&content).into_owned()
    };
    let (stdout, reason) = (printed(stdout), printed(stderr).trim().to_string());
    Ran {
        code: status.code(),
        printed: format!("{}\n{reason}", stdout.trim()),
        stdout,
        reason,
        timed_out: false,
    }
}

/// Runs a program to its end, as [`ask`] does. One that does not exit 0 is
/// logged, once.
pub(crate) fn execute(program: &Path, args: &[String], limit: Duration) -> Ran {
    execute_with(program, args, limit, &[])
}

/// As [`execute`], with the variables `env` in the program's environment
/// beside the agent's own. They are not logged.
fn execute_with(program: &Path, args: &[String], limit: Duration, env: &[(&str, &OsStr)]) -> Ran {
    let ran = ask_with(program, args, limit, env);
    if !ran.succeeded() && !ran.timed_out {
        hostlink::log(
            "warn",
            "app-call-failed",
            json!({"program": program.display().to_string(), "args": args, "code": ran.code, "reason": ran.reason}),
        );
    }
    ran
}

/// The systemd service of an app's unit.
fn service(name: &str) -> String {
    format!("{name}.service")
}

/// Whether an app's name can be a directory's and a unit's, and an argument
/// of `podman` and `systemctl` that is no option: letters, digits, `.`, `_`
/// and `-`, the first of them neither `.` nor `-`.
fn usable_name(name: &str) -> bool {
    !name.is_empty()
        && !name.starts_with(['.', '-'])
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.'))
}

/// Whether a config file's path can stand in a unit's `Volume=` and below a
/// directory of the agent's: absolute, with a name in it, without a `.` or
/// `..` on its way, and without a control character, white space or `:`,
/// each of which would end the path in the unit.
fn usable_path(path: &str) -> bool {
    path.starts_with('/')
        && path.split('/').any(|part| !part.is_empty())
        && path.split('/').all(|part| part != "." && part != "..")
        && !path
            .chars()
            .any(|c| c.is_control() || c.is_whitespace() || c == ':')
}

/// Whether an image's reference can stand in a unit's `Image=` and be an
/// argument of `podman` that is no option: not empty, not beginning with
/// `-`, and without a control character or white space.
fn usable_image(image: &str) -> bool {
    !image.is_empty()
        && !image.starts_with('-')
        && !image.chars().any(|c| c.is_control() || c.is_whitespace())
}

/// Why nothing of `wanted`, the revision the desired state names for `app`,
/// can be written into a unit or handed to a program, if something of it
/// cannot: its name, its image or the path of one of its config files.
fn unfit(app: &App, class: Class, wanted: &Revision) -> Option<String> {
    if !usable_name(&app.name) {
        return Some(format!("{:?}: not the name of a unit", app.name));
    }
    match (class.written(), &wanted.image) {
        (true, None) => return Some("no image".into()),
        (true, Some(image)) if !usable_image(image) => {
            return Some(format!("{image:?}: not the reference of an image"));
        }
        _ => {}
    }
    wanted
        .paths
        .iter()
        .find(|path| !usable_path(path))
        .map(|path| format!("{path:?}: not the path of a config file"))
}

/// A config file's path below a directory of the agent's: the path as the
/// app reads it, without its root.
///
/// # Errors
///
/// A path that is none, or that leads out of the directory.
fn below(path: &str) -> Result<PathBuf, String> {
    let mut relative = PathBuf::new();
    for part in Path::new(path).components() {
        match part {
            Component::RootDir => {}
            Component::Normal(name) => relative.push(name),
            _ => return Err(format!("{path}: not the path of a config file")),
        }
    }
    if relative.as_os_str().is_empty() {
        return Err(format!("{path:?}: not the path of a config file"));
    }
    Ok(relative)
}

/// Writes a file of the agent's that QM reads, a config file or a unit: it
/// appears at `path` only when it is whole and replaces the one there in
/// one step, and the app in its container reads it as whoever it runs as.
fn write_file(path: &Path, content: &[u8]) -> Result<(), String> {
    state::write_whole(path, content, 0o644, 0o777)
}

/// Writes a config file where an app's unit shows it to the container.
/// The unit mounts the file itself, so a running container holds the file
/// that was there when it was created, and one put at the name by a rename
/// never reaches it. A file that is there is therefore written into: the
/// new content, then cut to its length, so that it is never empty. An app
/// that reads it meanwhile can read some of each content. A file that is
/// not there yet is no container's, and appears whole as [`write_file`]
/// writes it.
fn write_shown_file(path: &Path, content: &[u8]) -> Result<(), String> {
    match fs::symlink_metadata(path) {
        Ok(there) if there.is_file() => {}
        _ => return write_file(path, content),
    }
    if fs::read(path).is_ok_and(|placed| placed == content) {
        return Ok(());
    }
    let mut file = fs::OpenOptions::new()
        .write(true)
        .open(path)
        .map_err(|err| format!("{}: {err}", path.display()))?;
    file.write_all(content)
        .and_then(|()| file.set_len(content.len() as u64))
        .and_then(|()| file.sync_all())
        .map_err(|err| format!("{}: {err}", path.display()))
}

/// The files below `dir`, each by its path from there.
fn files_below(dir: &Path) -> Vec<PathBuf> {
    fn walk(dir: &Path, from: &Path, found: &mut Vec<PathBuf>) {
        for entry in fs::read_dir(dir).into_iter().flatten().flatten() {
            let path = entry.path();
            if path.is_dir() {
                walk(&path, from, found);
            } else if let Ok(relative) = path.strip_prefix(from) {
                found.push(relative.into());
            }
        }
    }
    let mut found = Vec::new();
    walk(dir, dir, &mut found);
    found
}

/// The name of the volume an app keeps its data in.
fn data_volume(name: &str) -> String {
    format!("{name}-data")
}

/// A version as dot-separated whole numbers, each of digits alone; `None`
/// for any other text.
fn version(text: &str) -> Option<Vec<u64>> {
    text.split('.')
        .map(|field| {
            field
                .bytes()
                .all(|byte| byte.is_ascii_digit())
                .then(|| field.parse().ok())
                .flatten()
        })
        .collect()
}

/// Whether the version `booted` is lower than `min`, field by field, a
/// missing field counting as 0; `None` when one of them is no version.
fn older(booted: &str, min: &str) -> Option<bool> {
    let (booted, min) = (version(booted)?, version(min)?);
    let fields = booted.len().max(min.len());
    let field = |version: &[u64], index: usize| version.get(index).copied().unwrap_or(0);
    for index in 0..fields {
        if field(&booted, index) != field(&min, index) {
            return Some(field(&booted, index) < field(&min, index));
        }
    }
    Some(false)
}

/// Why an app cannot be brought to its desired revision on the booted OS
/// image, if it cannot.
fn blocked(app: &App, booted_os_version: Option<&str>) -> Option<&'static str> {
    let min = app.min_os_version.as_deref()?;
    match booted_os_version.and_then(|booted| older(booted, min)) {
        Some(false) => None,
        Some(true) => Some("os-too-old"),
        None => Some("os-version-unknown"),
    }
}

/// The entry of an app with what is kept of it: its update is told as
/// forced when it is for the revision kept as that.
fn entry(app: &App, class: Class, kept: &Kept, update: Update) -> Entry {
    let running = kept.running.as_ref();
    Entry {
        name: app.name.clone(),
        class: app.class.clone(),
        revision: match running {
            Some(running) => Some(running.revision.clone()),
            None => (!class.written()).then(|| BAKED.into()),
        },
        config_digest: running.map(|running| running.config_digest.clone()),
        update: Some(told(kept, update)),
    }
}

/// `update` as it is told with what is kept of its app or its feature: as
/// forced when it is for the revision kept as that.
fn told(kept: &Kept, update: Update) -> Update {
    Update {
        forced: kept.forced.is_some() && kept.forced == update.revision,
        ..update
    }
}

/// The entry of a feature with what is kept of it and where its update
/// stands.
fn feature_entry(feature: &Feature, kept: &Kept, update: Update) -> features::Entry {
    features::Entry::of(feature, kept.in_place(), told(kept, update))
}

/// What decides whether a change that disturbs what runs is held back: the
/// update mode, the operator's decisions and the operator's force of a
/// desired state, and where the device's approval is read when a change is
/// ready.
struct Hold<'a> {
    mode: UpdateMode,
    decisions: &'a [Approval],
    force: bool,
    device: &'a dyn Fn() -> Device,
    /// The registry front of the desired state, if it names one: an image
    /// of its host is pulled with the front's credential.
    front: Option<&'a Front>,
}

impl Hold<'_> {
    /// The approvals a change needs, with the device's as it is now; none
    /// in the update mode `automatic`, which holds nothing.
    fn approvals(&self) -> Option<Approvals<'_>> {
        (self.mode == UpdateMode::Safe)
            .then(|| Approvals::new(self.decisions, (self.device)()).forcing(self.force))
    }
}

/// How a staged revision of `app` reaches it. A unit that changed reaches
/// the app only with a restart, whatever the app's activation mode says of
/// its config files.
fn activation(app: &App, unit_changes: bool) -> Activation {
    match app.activation.as_str() {
        "reload" if !unit_changes => Activation::Reload,
        "none" if !unit_changes => Activation::Nothing,
        _ => Activation::Restart,
    }
}

/// The changes that are held back as a report lists them: those of the
/// desired state's apps, in their order, then the removals, of the apps and
/// then of the features that left, and then those of its features, in their
/// order.
fn pending(
    waiting: &[Option<Change>],
    removals: &[Change],
    features: &[Option<Change>],
) -> Vec<Change> {
    let features = features.iter().flatten();
    let apps = waiting.iter().flatten().chain(removals);
    apps.chain(features).cloned().collect()
}

/// Brings the apps in QM to the revisions a desired state names, and says
/// where each stands. It keeps what it knows in the state directory, so one
/// that starts on a directory another left goes on where that one was.
pub struct Reconciler {
    config: Config,
    reports: watch::Sender<Report>,
    /// Whether this reconciler has not reconciled on known signals yet: a
    /// feature it finds kept as started may not run, as after QM started
    /// again, and is started when its signal is on.
    unswitched: bool,
    /// Whether the reconcile under way, or the last one, could not start or
    /// stop a feature as its signal said.
    switch_failed: AtomicBool,
}

/// Where a feature's entry comes from when the features are told.
enum Slot {
    /// The feature is brought to its revision: its place among them.
    Brought(usize),
    /// Nothing of the feature is installed: the entry that says what it
    /// waits for.
    Waiting(features::Entry),
    /// The feature left the desired state and runs on while its stop is
    /// held: the entry that says so.
    Leaving(features::Entry),
}

/// What a reconcile removed nothing of, because its removal or its stop is
/// held: the entries of the apps and of the features, and the changes that
/// are held, those of the apps first.
#[derive(Default)]
struct Left {
    held: Vec<Entry>,
    leaving: Vec<features::Entry>,
    removals: Vec<Change>,
}

/// What a reconcile tells as it goes, for the desired state of `change`: the
/// apps' entries, the restart each app of the desired state waits for, if
/// any, the removals that are held, where each feature's entry comes from,
/// the entries of the features that are brought to their revisions, and the
/// restart each of those waits for, if any.
struct Round {
    change: u64,
    entries: Vec<Entry>,
    waiting: Vec<Option<Change>>,
    removals: Vec<Change>,
    slots: Vec<Slot>,
    listed: Vec<features::Entry>,
    feature_waiting: Vec<Option<Change>>,
}

impl Round {
    /// Tells what the reconcile of `reconciler` stands at to whoever reads
    /// its reports.
    fn tell(&self, reconciler: &Reconciler) {
        reconciler.tell(
            self.change,
            &self.entries,
            &pending(&self.waiting, &self.removals, &self.feature_waiting),
            &told_features(&self.slots, &self.listed),
        );
    }
}

/// The features' entries as a report lists them: one for each of `slots`,
/// in their order, those of the features that are brought to their revisions
/// from `brought`.
fn told_features(slots: &[Slot], brought: &[features::Entry]) -> Vec<features::Entry> {
    slots
        .iter()
        .map(|slot| match slot {
            Slot::Brought(index) => brought[*index].clone(),
            Slot::Waiting(entry) | Slot::Leaving(entry) => entry.clone(),
        })
        .collect()
}

impl Reconciler {
    /// A reconciler that has reported no app yet.
    #[must_use]
    pub fn new(config: Config) -> Reconciler {
        Reconciler {
            config,
            reports: watch::Sender::new(Report::default()),
            unswitched: true,
            switch_failed: AtomicBool::new(false),
        }
    }

    /// Where the apps' entries are read as they change, also while a
    /// reconcile runs.
    #[must_use]
    pub fn reports(&self) -> watch::Receiver<Report> {
        self.reports.subscribe()
    }

    /// Another reconciler on the same directories that tells its entries
    /// where this one does: what goes on when this one is lost.
    fn successor(&self) -> Reconciler {
        Reconciler {
            config: self.config.clone(),
            reports: self.reports.clone(),
            // What the lost one switched is not known.
            unswitched: true,
            switch_failed: AtomicBool::new(false),
        }
    }

    /// Removes what the agent brought somewhere and `desired` names no
    /// more, then brings every app of `desired` that the reconciler acts on
    /// to its revision, as far as the update mode, the approvals and
    /// `booted_os_version`, the version of the OS image the device booted,
    /// allow, and returns
    /// each app's entry, in the order of the desired state, and after them,
    /// in the order of their names, the entries of the apps whose removal
    /// is held. It returns when
    /// every app rests; until then the entries are told to [`reports`] as
    /// they change, with the changes that are held, the first time when the
    /// apps that left are removed and
    /// before anything is done for one that stays.
    ///
    /// In the update mode `safe` a restart and the removal of a running app
    /// wait for the operator's approval, which `desired` carries, and for
    /// the device's, which `device` reads at the time the change is ready:
    /// a revision that took long to stage is not activated on what the
    /// device said before. A desired state that carries force waits for
    /// neither, for a change that is held when it is taken in and for one
    /// that is staged later; only a change the operator denied stays held.
    /// A revision that is restarted so is kept, and told, as forced.
    ///
    /// After the apps, each feature of `desired` that [`features::plan`]
    /// has installed is brought to its revision the same way, started or
    /// not as the plan says. Their entries are not among those returned:
    /// they are told to [`reports`] with the apps', from the first time on.
    /// A feature that is installed and that the desired state's features
    /// name no more is removed with the apps that left, and the stop of one
    /// that runs is held in the update mode `safe` as an app's removal is;
    /// its entry is told after those of the desired state's features.
    ///
    /// The device's signals are taken for unknown, so that no feature is
    /// started or stopped by its signal, and no feature for called for: see
    /// [`reconcile_with`](Reconciler::reconcile_with).
    ///
    /// [`reports`]: Reconciler::reports
    pub fn reconcile(
        &mut self,
        desired: &DesiredState,
        booted_os_version: Option<&str>,
        device: &dyn Fn() -> Device,
    ) -> Vec<Entry> {
        self.reconcile_with(desired, booted_os_version, device, &Demand::default())
    }

    /// As [`reconcile`](Reconciler::reconcile), with what calls for the
    /// features, `demand`: the signals the device holds, and what the fleet
    /// service answered for the features that are called for and not
    /// installed.
    ///
    /// A feature that is in place is started when its signal is on and
    /// stopped when it is off, before the first entries are told and so
    /// before anything is pulled, in either update mode and without an
    /// approval; one that is put in place by this reconcile is started when
    /// that is done. A feature of which nothing is installed, of the
    /// desired state or one the device could ask for, has an entry while
    /// its signal is on and the fleet service could not be asked for it or
    /// refused it ([`features::Entry::waiting`]), and one the fleet service
    /// granted is installed ([`features::plan`]).
    pub fn reconcile_with(
        &mut self,
        desired: &DesiredState,
        booted_os_version: Option<&str>,
        device: &dyn Fn() -> Device,
        demand: &Demand,
    ) -> Vec<Entry> {
        // Taken as a feature that is kept as started and may not run, only
        // for the first reconcile that knows the signals.
        let resumed = self.unswitched;
        self.switch_failed.store(false, Ordering::SeqCst);
        let front = desired.front();
        let hold = Hold {
            mode: desired.update_mode,
            decisions: &desired.approvals,
            force: desired.force,
            device,
            front: front.as_ref(),
        };
        let left = self.remove_left(desired, &hold, demand, resumed);
        let mut apps: Vec<(&App, Class, Kept)> = desired
            .apps
            .iter()
            .filter_map(|app| {
                let class = Class::of(app)?;
                Some((app, class, self.kept_for(app, class)))
            })
            .collect();
        let mut entries: Vec<Entry> = apps
            .iter()
            .map(|(app, class, kept)| {
                let update = standing(app, kept, booted_os_version);
                let update = self.unless_lost(&app.name, *class, kept, update);
                entry(app, *class, kept, update)
            })
            .collect();
        // An activation that was forced and did not settle is staged
        // again as a forced one, so the state alone says what is to do.
        let staging: Vec<bool> = entries
            .iter()
            .map(|entry| {
                entry
                    .update
                    .as_ref()
                    .is_some_and(|update| update.state == UpdateState::Staging)
            })
            .collect();
        // After the apps of the desired state, so that an entry's place is
        // its app's place there.
        entries.extend(left.held);
        let (mut wanted, slots) = self.switch_features(desired, demand, resumed, left.leaving);
        let mut installing: Vec<bool> = Vec::new();
        let mut listed: Vec<features::Entry> = Vec::new();
        for (feature, plan, kept) in &wanted {
            let manner = Manner::of(feature, *plan, kept);
            let update = feature_standing(feature, manner, kept, booted_os_version);
            let class = Class::FeatureOnDemand;
            let update = self.unless_lost(&feature.app.name, class, kept, update);
            installing.push(update.state == UpdateState::Staging);
            listed.push(feature_entry(feature, kept, update));
        }
        let mut round = Round {
            change: desired.change,
            entries,
            waiting: vec![None; apps.len()],
            removals: left.removals,
            slots,
            listed,
            feature_waiting: vec![None; wanted.len()],
        };
        self.note_held(&apps, &staging, &wanted, &installing, &hold, &mut round);
        round.tell(self);
        self.bring_apps(&mut apps, &staging, &hold, &mut round);
        self.bring_features(&mut wanted, &installing, &hold, demand, &mut round);
        if demand.signals != Signals::Unknown {
            self.unswitched = false;
        }
        round.entries
    }

    /// Removes the apps, and after them the features, that the agent keeps
    /// something of and `desired` names no more, but those whose removal or
    /// stop `hold` holds: these keep their entries, and their changes are
    /// listed. A feature whose stop is held is known by the signal the
    /// desired state still tells for it, if it does, and switched by it as
    /// `demand` says ([`held_stop`](Reconciler::held_stop)).
    fn remove_left(
        &self,
        desired: &DesiredState,
        hold: &Hold,
        demand: &Demand,
        resumed: bool,
    ) -> Left {
        let mut left = Left::default();
        for name in self.left(desired) {
            match self.held_removal(&name, hold) {
                Some((entry, change)) => {
                    left.held.push(entry);
                    left.removals.push(change);
                }
                None => self.remove(&name),
            }
        }
        for name in self.left_features(desired) {
            let signal = desired
                .available_features
                .iter()
                .find(|available| available.name == name)
                .and_then(|available| available.signal.as_deref());
            match self.held_stop(&name, signal, hold, demand, resumed) {
                Some((entry, change)) => {
                    left.leaving.push(entry);
                    left.removals.push(change);
                }
                None => self.remove(&name),
            }
        }
        left
    }

    /// The features of `desired` the device is to have something of, each
    /// with what is done for it and what is kept of it, and where the entry
    /// of every feature comes from. What is in place of one is started or
    /// stopped as its signal says in `demand`, before anything else is done
    /// for a feature. The others, and the features the device could ask
    /// for, have an entry only while they are called for and wait; those of
    /// `leaving`, whose stop is held, come last.
    fn switch_features<'a>(
        &self,
        desired: &'a DesiredState,
        demand: &Demand,
        resumed: bool,
        leaving: Vec<features::Entry>,
    ) -> (Vec<(&'a Feature, Plan, Kept)>, Vec<Slot>) {
        let mut wanted: Vec<(&Feature, Plan, Kept)> = Vec::new();
        let mut slots: Vec<Slot> = Vec::new();
        for feature in &desired.features {
            let app = &feature.app;
            // What an app of the same name left in place is no feature.
            let found = self.kept(&app.name);
            let installed = found.class == Some(Class::FeatureOnDemand) && found.running.is_some();
            let plan = features::plan(feature, installed, demand);
            if plan == Plan::Nothing {
                let signal = feature.signal.as_deref();
                let revision = Some(app.revision.as_str());
                let waiting = features::Entry::waiting(&app.name, signal, revision, demand);
                slots.extend(waiting.map(Slot::Waiting));
                continue;
            }
            let mut kept = self.kept_for(app, Class::FeatureOnDemand);
            self.switch(
                &app.name,
                feature.signal.as_deref(),
                &mut kept,
                demand,
                resumed,
            );
            slots.push(Slot::Brought(wanted.len()));
            wanted.push((feature, plan, kept));
        }
        for available in &desired.available_features {
            // The desired state names a feature in one of its lists, and
            // one that runs on until its stop is approved does not wait.
            if desired
                .features
                .iter()
                .any(|feature| feature.app.name == available.name)
                || leaving.iter().any(|entry| entry.name == available.name)
            {
                continue;
            }
            let signal = available.signal.as_deref();
            let waiting = features::Entry::waiting(&available.name, signal, None, demand);
            slots.extend(waiting.map(Slot::Waiting));
        }
        slots.extend(leaving.into_iter().map(Slot::Leaving));
        (wanted, slots)
    }

    /// Notes in `round` the restart of every app of `staging` and every
    /// feature of `installing` that is staged and still held, so that it is
    /// told as held from the first report on, not only when its turn comes:
    /// until then the apps before it may take long.
    fn note_held(
        &self,
        apps: &[(&App, Class, Kept)],
        staging: &[bool],
        wanted: &[(&Feature, Plan, Kept)],
        installing: &[bool],
        hold: &Hold,
        round: &mut Round,
    ) {
        for (index, (app, class, kept)) in apps.iter().enumerate() {
            if !staging[index] {
                continue;
            }
            let manner = Manner::default();
            if let Some(change) = self.staged_and_held(app, *class, manner, hold, kept) {
                let update = Update::of(change.state.into(), &app.revision);
                round.entries[index] = entry(app, *class, kept, update);
                round.waiting[index] = Some(change);
            }
        }
        for (index, (feature, plan, kept)) in wanted.iter().enumerate() {
            if !installing[index] {
                continue;
            }
            let (app, manner) = (&feature.app, Manner::of(feature, *plan, kept));
            let class = Class::FeatureOnDemand;
            if let Some(change) = self.staged_and_held(app, class, manner, hold, kept) {
                let update = Update::of(change.state.into(), &app.revision);
                round.listed[index] = feature_entry(feature, kept, update);
                round.feature_waiting[index] = Some(change);
            }
        }
    }

    /// Brings each of `apps` that `staging` marks to its revision, one after
    /// the other, and tells what `round` holds as each one's update passes
    /// its states and when it rests.
    fn bring_apps(
        &self,
        apps: &mut [(&App, Class, Kept)],
        staging: &[bool],
        hold: &Hold,
        round: &mut Round,
    ) {
        for (index, (app, class, kept)) in apps.iter_mut().enumerate() {
            if !kept.remove_images.is_empty() {
                self.remove_images(kept);
                self.keep(&app.name, kept);
            }
            if !staging[index] {
                continue;
            }
            // Decided again in the app's turn, with the device's approval
            // as it is then. Nothing is told before that decision of an app
            // that is staged already.
            round.waiting[index] = None;
            let mut restart = None;
            let manner = Manner::default();
            let update = self.bring(
                app,
                *class,
                manner,
                hold,
                kept,
                &mut restart,
                &mut |update| {
                    round.entries[index].update = Some(update);
                    round.tell(self);
                },
            );
            round.waiting[index] = restart;
            hostlink::log(
                "info",
                "app-update",
                json!({
                    "app": app.name,
                    "revision": app.revision,
                    "state": update.state,
                    "reason": update.reason,
                }),
            );
            round.entries[index] = entry(app, *class, kept, update);
            round.tell(self);
        }
    }

    /// Brings each feature of `wanted` that `installing` marks to its
    /// revision, as [`bring_apps`](Reconciler::bring_apps) does the apps,
    /// and starts what was put in place without a start when its signal is
    /// on in `demand`.
    fn bring_features(
        &self,
        wanted: &mut [(&Feature, Plan, Kept)],
        installing: &[bool],
        hold: &Hold,
        demand: &Demand,
        round: &mut Round,
    ) {
        for (index, (feature, plan, kept)) in wanted.iter_mut().enumerate() {
            let app = &feature.app;
            if !kept.remove_images.is_empty() {
                self.remove_images(kept);
                self.keep(&app.name, kept);
            }
            if !installing[index] {
                continue;
            }
            // Decided again in the feature's turn, as an app's restart is.
            round.feature_waiting[index] = None;
            let mut restart = None;
            let manner = Manner::of(feature, *plan, kept);
            let update = self.bring(
                app,
                Class::FeatureOnDemand,
                manner,
                hold,
                kept,
                &mut restart,
                &mut |update| {
                    round.listed[index].passing(update);
                    round.tell(self);
                },
            );
            round.feature_waiting[index] = restart;
            // What was put in place without a start runs when its signal
            // is on.
            self.switch(&app.name, feature.signal.as_deref(), kept, demand, false);
            hostlink::log(
                "info",
                "feature-update",
                json!({
                    "feature": app.name,
                    "revision": app.revision,
                    "state": update.state,
                    "reason": update.reason,
                }),
            );
            round.listed[index] = feature_entry(feature, kept, update);
            round.tell(self);
        }
    }

    /// Whether the last reconcile could not start or stop a feature as its
    /// signal said: whoever runs the reconciles has it tried again.
    fn owes_a_switch(&self) -> bool {
        self.switch_failed.load(Ordering::SeqCst)
    }

    /// Starts or stops what is in place of the feature `name` as `signal`,
    /// its signal, says in
    /// `demand`: one that was not started is started when the signal is on,
    /// and one that was started is stopped when it is off. A feature that
    /// is kept as started is started all the same when the reconciler is
    /// `resumed`: its unit may not run. What is `kept` of the feature says
    /// what was done; a start or a stop that fails leaves the feature as
    /// not started or as started and is noted
    /// ([`owes_a_switch`](Reconciler::owes_a_switch)), so that a reconcile
    /// soon after tries again.
    ///
    /// Nothing is done for a feature without a signal, while the signals
    /// are unknown, for one of which nothing is in place or whose
    /// activation has not settled, and for one whose unit is not the
    /// agent's.
    fn switch(
        &self,
        name: &str,
        signal: Option<&str>,
        kept: &mut Kept,
        demand: &Demand,
        resumed: bool,
    ) {
        if kept.running.is_none() || kept.activating.is_some() {
            return;
        }
        let to = match features::switch(signal, &demand.signals) {
            Some(Switch::On) if kept.stopped || resumed => Switch::On,
            Some(Switch::Off) if !kept.stopped => Switch::Off,
            _ => return,
        };
        if !ours(&self.unit_path(name, Class::FeatureOnDemand)) {
            return;
        }
        let unit = service(name);
        let (ran, event) = match to {
            Switch::On => (
                self.config.systemctl(&call::start(&unit)),
                "feature-started",
            ),
            Switch::Off => (self.config.systemctl(&call::stop(&unit)), "feature-stopped"),
        };
        let done = ran.succeeded();
        if !done {
            self.switch_failed.store(true, Ordering::SeqCst);
        }
        // A start that failed leaves nothing running, whatever was kept.
        let stopped = (to == Switch::Off) == done;
        hostlink::log(
            if done { "info" } else { "warn" },
            event,
            json!({
                "feature": name,
                "signal": signal,
                "reason": (!done).then_some(ran.reason),
            }),
        );
        if kept.stopped != stopped {
            kept.stopped = stopped;
            self.keep(name, kept);
        }
    }

    /// Says that the device holds no desired state: no entry, for no
    /// change. What was told before was worked out for a desired state the
    /// device has discarded.
    pub fn forget(&self) {
        self.tell(0, &[], &[], &[]);
    }

    /// Tells the apps' entries, the changes that are held and the features'
    /// entries to whoever reads the reports, when they changed.
    fn tell(
        &self,
        change: u64,
        entries: &[Entry],
        pending: &[Change],
        features: &[features::Entry],
    ) {
        self.reports.send_if_modified(|report| {
            if report.change == change
                && report.apps == entries
                && report.pending == pending
                && report.features == features
            {
                return false;
            }
            *report = Report {
                change,
                apps: entries.to_vec(),
                pending: pending.to_vec(),
                features: features.to_vec(),
            };
            true
        });
    }

    /// The directory of the app `name` in the state directory.
    fn app_dir(&self, name: &str) -> PathBuf {
        self.config.state_dir.join(APPS).join(name)
    }

    /// What is kept of the app `name`: nothing for an app the agent never
    /// brought anywhere.
    fn kept(&self, name: &str) -> Kept {
        if !usable_name(name) {
            return Kept::default();
        }
        let Some(text) = State::new(&self.app_dir(name)).read(STATE) else {
            return Kept::default();
        };
        serde_json::from_str(&text).unwrap_or_else(|err| {
            hostlink::log(
                "warn",
                "app-state-unreadable",
                json!({"app": name, "reason": err.to_string()}),
            );
            Kept::default()
        })
    }

    /// What is kept of `app` once the desired state names its revision:
    /// without the revisions that failed when the desired state names
    /// another one, which may be tried again when it names them again, and
    /// without a staged revision that is another one, whose config files
    /// go and whose image is noted for removal. That another revision was
    /// forced is forgotten too.
    fn kept_for(&self, app: &App, class: Class) -> Kept {
        let mut kept = self.kept(&app.name);
        kept.class = Some(class);
        let found = kept.clone();
        kept.failed.retain(|failed| failed.revision == app.revision);
        kept.forced.take_if(|forced| *forced != app.revision);
        if let Some(stale) = kept
            .staged
            .take_if(|staged| staged.revision != app.revision)
        {
            kept.discard_image(&stale);
        }
        if kept != found {
            self.forget_revisions(&app.name, &kept);
            self.keep(&app.name, &kept);
        }
        kept
    }

    /// Keeps what is known of the app `name`.
    fn keep(&self, name: &str, kept: &Kept) {
        let written = serde_json::to_string_pretty(kept)
            .map_err(|err| err.to_string())
            .and_then(|text| State::new(&self.app_dir(name)).write(STATE, &text));
        if let Err(reason) = written {
            hostlink::log(
                "warn",
                "app-state-not-kept",
                json!({"app": name, "reason": reason}),
            );
        }
    }

    /// `update`, the standing of the app `name` of `class` worked out from
    /// what is kept of it, or `Staging` when that says `Updated` while the
    /// unit or the drop-in its running revision needs is not there. QM's
    /// `/etc`, where the units are, is not kept when the device restarts,
    /// so this is how a revision that runs is put back after a restart:
    /// [`bring`](Reconciler::bring) writes the file again, has systemd read
    /// it, and starts the app as it ran, without the approval a restart
    /// needs in the update mode `safe`. Only a file that is missing is put
    /// back; one with another content is left to what an update does.
    fn unless_lost(&self, name: &str, class: Class, kept: &Kept, update: Update) -> Update {
        if update.state != UpdateState::Updated {
            return update;
        }
        let Some(running) = kept.running.as_ref().filter(|_| kept.activating.is_none()) else {
            return update;
        };
        let Ok(unit) = self.unit(name, class, running) else {
            return update;
        };
        if unit.content.is_none() || fs::symlink_metadata(&unit.path).is_ok() {
            return update;
        }
        hostlink::log(
            "info",
            "unit-lost",
            json!({"app": name, "revision": running.revision, "unit": unit.path}),
        );
        Update {
            state: UpdateState::Staging,
            ..update
        }
    }

    /// The restart of `app` as a change that is held back, when its desired
    /// revision is staged already and all that is left of it is a restart
    /// `hold` holds. None for an app [`bring`] has anything else to do for,
    /// and for a feature whose restart disturbs nothing. It changes
    /// nothing.
    ///
    /// [`bring`]: Reconciler::bring
    fn staged_and_held(
        &self,
        app: &App,
        class: Class,
        manner: Manner,
        hold: &Hold,
        kept: &Kept,
    ) -> Option<Change> {
        let wanted = kept.held(Revision::of(app, class, manner.by_signal));
        if kept.staged.as_ref() != Some(&wanted) || kept.activating.is_some() {
            return None;
        }
        if !disturbs(class, manner, kept) {
            return None;
        }
        if unfit(app, class, &wanted).is_some() || foreign(&self.unit_path(&app.name, class)) {
            return None;
        }
        let unit = self.unit(&app.name, class, &wanted).ok()?;
        let unit_changes = unit.differs();
        if !unit_changes && !self.files_differ(&app.name, &wanted) {
            return None;
        }
        if activation(app, unit_changes) != Activation::Restart {
            return None;
        }
        hold.approvals()?.restart(&app.name, &app.revision)
    }

    /// Brings one app to its desired revision: stages it, activates it
    /// unless `hold` holds the restart it takes, and returns from it when
    /// the app is not running and healthy in time. `told` hears of each state
    /// the update passes before the one returned, in which it rests. A
    /// restart that is held is left in `held`, as the inventory lists it.
    /// A restart that goes on only because the desired state was forced
    /// leaves its revision in `kept` as forced, before anything is put in
    /// place.
    ///
    /// An app whose name, image or config paths do not fit a unit, or whose
    /// unit is one the agent did not write, fails before anything is pulled
    /// or written. A revision that changes neither the unit nor a config
    /// file in place is the running one at once: nothing is restarted,
    /// signalled, held or asked. An activation that began before, and did
    /// not settle, is finished with a restart in either update mode.
    ///
    /// A feature is brought to its revision in the `manner` of its plan:
    /// a revision of one of which nothing runs is held by nothing, and a
    /// revision that is put in place without a start is neither held
    /// nor restarted nor checked, and kept as stopped. systemd reads its
    /// unit when that changed, so that it can be told to start it; when it
    /// cannot, the activation failed, and what was in place before is put
    /// back.
    #[allow(clippy::too_many_arguments)]
    fn bring(
        &self,
        app: &App,
        class: Class,
        manner: Manner,
        hold: &Hold,
        kept: &mut Kept,
        held: &mut Option<Change>,
        told: &mut dyn FnMut(Update),
    ) -> Update {
        let failed =
            |reason: &str| Update::because(UpdateState::Failed, reason, app.revision.as_str());
        let refused = |event: &str, reason: String| {
            hostlink::log(
                "warn",
                event,
                json!({"app": app.name, "revision": app.revision, "reason": reason}),
            );
        };
        let wanted = kept.held(Revision::of(app, class, manner.by_signal));
        // What runs is put back without the approval of a restart: an app
        // and a feature without a signal are started as they ran, and a
        // feature with one is put in place for its signal to start it.
        let restoring = kept.settled_on(&wanted);
        let manner = if restoring {
            Manner {
                stopped: kept.stopped || manner.by_signal,
                ..manner
            }
        } else {
            manner
        };
        if let Some(reason) = unfit(app, class, &wanted) {
            refused("app-not-staged", reason);
            return failed("stage-failed");
        }
        let unit_path = self.unit_path(&app.name, class);
        if foreign(&unit_path) {
            refused("app-not-staged", not_ours(&unit_path));
            return failed("unit-not-ours");
        }

        if kept.staged.as_ref() != Some(&wanted) {
            if let Some(image) = &wanted.image {
                let pulled = if kept.holds_image(image) || self.in_storage(image) {
                    Ok(())
                } else {
                    self.pull(image, hold.front)
                };
                if let Err(reason) = pulled {
                    kept.failed.push(Failed {
                        revision: wanted.revision.clone(),
                        state: UpdateState::Failed,
                        reason: reason.clone(),
                    });
                    self.keep(&app.name, kept);
                    return failed(&reason);
                }
            }
            if let Err(reason) = self.write_revision(app, &wanted) {
                refused("app-not-staged", reason);
                return failed("stage-failed");
            }
            kept.staged = Some(wanted.clone());
            self.keep(&app.name, kept);
        }

        let unit = match self.unit(&app.name, class, &wanted) {
            Ok(unit) => unit,
            Err(reason) => {
                refused("app-not-activated", reason);
                return failed("activation-failed");
            }
        };
        let interrupted = kept.activating.is_some();
        let unit_changes = unit.differs() || interrupted;
        if !unit_changes && !self.files_differ(&app.name, &wanted) {
            self.settle(&app.name, kept);
            return Update::of(UpdateState::Updated, &app.revision);
        }
        let activation = activation(app, unit_changes);
        if activation == Activation::Restart
            && !interrupted
            && !restoring
            && disturbs(class, manner, kept)
        {
            // Asked only now that the revision is staged: what the device
            // said while its image was pulled may be true no more.
            if let Some(approvals) = hold.approvals() {
                if let Some(change) = approvals.restart(&app.name, &app.revision) {
                    let update = Update::of(change.state.into(), &app.revision);
                    *held = Some(change);
                    return update;
                }
                if approvals.forces(&approval::app_id(&app.name, &app.revision)) {
                    kept.forced = Some(wanted.revision.clone());
                }
            }
        }

        told(Update {
            forced: kept.forced.as_ref() == Some(&wanted.revision),
            ..Update::of(UpdateState::Activating, &app.revision)
        });
        kept.activating = Some(wanted.revision.clone());
        self.keep(&app.name, kept);
        if let Err(reason) = self.place(&app.name, &wanted, &unit) {
            refused("app-not-activated", reason);
            if !interrupted {
                // Nothing of the revision was put in place, forced or not.
                kept.forced = None;
                self.keep(&app.name, kept);
            }
            self.put_back(&app.name, class, kept, interrupted);
            return failed("activation-failed");
        }
        if manner.stopped {
            // Nothing of it runs, and nothing is to: systemd learns of the
            // unit, and whoever starts the feature finds it in place.
            // A unit systemd did not read cannot be started: the revision
            // is not in place, as when its files could not be written.
            let unread = unit_changes
                .then(|| self.config.systemctl(&call::daemon_reload()))
                .filter(|ran| !ran.succeeded());
            if let Some(ran) = unread {
                refused("app-not-activated", ran.reason);
                if !interrupted {
                    kept.forced = None;
                    self.keep(&app.name, kept);
                }
                self.put_back(&app.name, class, kept, interrupted);
                return failed("activation-failed");
            }
            kept.stopped = true;
            self.settle(&app.name, kept);
            return Update::of(UpdateState::Updated, &app.revision);
        }
        self.signal(&app.name, activation, unit_changes);

        if self.healthy_in_time(&app.name) {
            kept.stopped = false;
            self.settle(&app.name, kept);
            return Update::of(UpdateState::Updated, &app.revision);
        }
        self.fall_back(&app.name, class, kept, &wanted)
    }

    /// Whether the app `name` is running and healthy: `systemctl is-active`
    /// prints `active` for its service, and then `podman healthcheck run`
    /// exits 0 for its container, or says that the container has no health
    /// check (see [`health`]). `podman` is not asked of an app that is not
    /// active, and one that cannot be run answers no.
    fn healthy(&self, name: &str) -> bool {
        unit_state(&self.config, name) == ACTIVE && health(&self.config, name) != Health::Unhealthy
    }

    /// Whether the app `name` is running and healthy within the health
    /// timeout: it is asked at once, then every [`HEALTH_POLL`], and a last
    /// time when the timeout ends.
    fn healthy_in_time(&self, name: &str) -> bool {
        let began = Instant::now();
        loop {
            if self.healthy(name) {
                return true;
            }
            let left = self.config.health_timeout.saturating_sub(began.elapsed());
            if left.is_zero() {
                hostlink::log(
                    "warn",
                    "app-not-healthy",
                    json!({"app": name, "seconds": self.config.health_timeout.as_secs()}),
                );
                return false;
            }
            std::thread::sleep(HEALTH_POLL.min(left));
        }
    }

    /// Takes the app `name` off the revision `unhealthy`, which was
    /// activated and is not running and healthy in time, and says where the
    /// app rests then: on the revision that ran before, when there is one
    /// and it is healthy in time after a restart with its unit and config
    /// files, and else on what the OS image holds of it, which is nothing
    /// for an independent app and for a feature. The revision is kept as
    /// failed. Either way the app was restarted or nothing of it is in
    /// place: it is not one that is in place and stopped.
    fn fall_back(&self, name: &str, class: Class, kept: &mut Kept, unhealthy: &Revision) -> Update {
        let restored = kept.running.clone().is_some_and(|before| {
            let put_back = self.unit(name, class, &before).and_then(|unit| {
                let unit_changes = unit.differs();
                self.place(name, &before, &unit)?;
                self.signal(name, Activation::Restart, unit_changes);
                Ok(())
            });
            match put_back {
                Ok(()) => self.healthy_in_time(name),
                Err(reason) => {
                    hostlink::log(
                        "warn",
                        "app-not-restored",
                        json!({"app": name, "revision": before.revision, "reason": reason}),
                    );
                    false
                }
            }
        });
        let state = if restored {
            if let Some(gone) = kept.staged.take() {
                kept.discard_image(&gone);
            }
            UpdateState::RolledBack
        } else {
            // A unit that cannot be removed is written again with the next
            // revision the app is brought to.
            let _ = self.leave(name, class);
            let gone = [
                kept.staged.take(),
                kept.running.take(),
                kept.previous.take(),
            ];
            for gone in gone.iter().flatten() {
                kept.discard_image(gone);
            }
            UpdateState::Failed
        };
        let failed = Failed {
            revision: unhealthy.revision.clone(),
            state,
            reason: UNHEALTHY.into(),
        };
        let update = Update::of_failed(&failed);
        kept.failed.push(failed);
        kept.activating = None;
        kept.stopped = false;
        self.forget_revisions(name, kept);
        self.remove_images(kept);
        self.keep(name, kept);
        update
    }

    /// Puts back what was in place before an activation that failed before
    /// systemd was told of it: the config files and the unit of the running
    /// revision, or none of the agent's for an app that runs none. The
    /// activation is then no longer one that began, unless one before it
    /// was `interrupted`, after which systemd may know of anything.
    fn put_back(&self, name: &str, class: Class, kept: &mut Kept, interrupted: bool) {
        let restored = match kept.running.clone() {
            Some(before) => self
                .unit(name, class, &before)
                .and_then(|unit| self.place(name, &before, &unit)),
            None => {
                let _ = fs::remove_dir_all(self.app_dir(name).join(CONFIG));
                let none = Unit {
                    path: self.unit_path(name, class),
                    content: None,
                };
                none.write()
            }
        };
        match restored {
            Ok(()) if !interrupted => {
                kept.activating = None;
                self.keep(name, kept);
            }
            Ok(()) => {}
            Err(reason) => hostlink::log(
                "warn",
                "app-not-restored",
                json!({"app": name, "reason": reason}),
            ),
        }
    }

    /// Leaves the app `name` with nothing of the agent's: one that comes
    /// with the OS image loses its drop-in and its config files and is
    /// restarted as the OS image holds it, and an independent one, or a
    /// feature, is stopped and its unit removed. Only a unit or a drop-in
    /// the agent wrote is touched: an independent app without one is not
    /// stopped, as a unit of its name is somebody else's.
    ///
    /// # Errors
    ///
    /// Why the unit or the drop-in of the agent's is still there.
    fn leave(&self, name: &str, class: Class) -> Result<(), String> {
        let unit = self.unit_path(name, class);
        match class {
            Class::PlatformBound => {
                self.unbind(name);
                self.config.systemctl(&call::restart(&service(name)));
            }
            Class::Independent | Class::FeatureOnDemand => {
                let written = ours(&unit);
                if written {
                    self.config.systemctl(&call::stop(&service(name)));
                    let _ = fs::remove_file(&unit);
                }
                let _ = fs::remove_dir_all(self.app_dir(name).join(CONFIG));
                if written {
                    self.config.systemctl(&call::daemon_reload());
                }
            }
        }
        if ours(&unit) {
            return Err(format!("{}: not removed", unit.display()));
        }
        Ok(())
    }

    /// Takes the drop-in and the config files of the agent's from the app
    /// `name`, which comes with the OS image, has systemd read the units
    /// again when there was a drop-in, and says whether there was: the app
    /// runs as the OS image holds it after its next start. A drop-in the
    /// agent did not write stays.
    fn unbind(&self, name: &str) -> bool {
        let drop_in = self.unit_path(name, Class::PlatformBound);
        let removed = ours(&drop_in) && fs::remove_file(&drop_in).is_ok();
        if let Some(dir) = drop_in.parent() {
            // Only when nothing else is in it.
            let _ = fs::remove_dir(dir);
        }
        let _ = fs::remove_dir_all(self.app_dir(name).join(CONFIG));
        if removed {
            self.config.systemctl(&call::daemon_reload());
        }
        removed
    }

    /// The apps and the features the agent keeps something of that the apps
    /// of `desired` do not name, in the order of their names.
    fn unnamed(&self, desired: &DesiredState) -> Vec<String> {
        let apps = self.config.state_dir.join(APPS);
        let mut unnamed: Vec<String> = fs::read_dir(apps)
            .into_iter()
            .flatten()
            .flatten()
            .filter(|entry| entry.path().is_dir())
            .map(|entry| entry.file_name().to_string_lossy().into_owned())
            .filter(|name| usable_name(name) && desired.apps.iter().all(|app| &app.name != name))
            .collect();
        unnamed.sort();
        unnamed
    }

    /// The apps the agent keeps something of that `desired` does not name,
    /// in the order of their names. An app the desired state names stays,
    /// whatever its class there, and what is kept as a feature is none of
    /// them: the desired state's apps never name one, and it has not left
    /// for that ([`left_features`](Reconciler::left_features)).
    fn left(&self, desired: &DesiredState) -> Vec<String> {
        let mut left = self.unnamed(desired);
        left.retain(|name| self.kept(name).class != Some(Class::FeatureOnDemand));
        left
    }

    /// The features the agent keeps something of that the features of
    /// `desired` name no more, in the order of their names: what is kept as
    /// a feature, whatever the desired state says the device could ask for.
    /// One whose name an app of the desired state has is that app's now.
    fn left_features(&self, desired: &DesiredState) -> Vec<String> {
        let mut left = self.unnamed(desired);
        left.retain(|name| {
            desired
                .features
                .iter()
                .all(|feature| &feature.app.name != name)
                && self.kept(name).class == Some(Class::FeatureOnDemand)
        });
        left
    }

    /// The entry of the feature `name`, which the desired state's features
    /// name no more, when its stop waits, and the stop as the inventory
    /// lists it among the changes that are held: `hold` holds what
    /// disturbs, the feature runs, which is one with a revision in place
    /// that was started and a unit of the agent's, and the operator and the
    /// device have not both approved the stop. It is listed as it runs,
    /// with `signal`, in `AwaitingApproval` or `Denied` for [`REMOVAL`],
    /// and nothing of it is touched. `None` for a feature that is removed
    /// now.
    ///
    /// A feature that is in place and was not started is never held:
    /// nothing of it runs. One that runs is first stopped when `signal`,
    /// the signal the desired state still tells for it, is off in `demand`,
    /// as any feature is and without an approval, and is not held then; for
    /// a reconciler that `resumed` it is started again while that signal is
    /// on, as it runs until its stop is approved.
    fn held_stop(
        &self,
        name: &str,
        signal: Option<&str>,
        hold: &Hold,
        demand: &Demand,
        resumed: bool,
    ) -> Option<(features::Entry, Change)> {
        let approvals = hold.approvals()?;
        let mut kept = self.kept(name);
        if kept.running.is_none() || kept.stopped {
            return None;
        }
        if !ours(&self.unit_path(name, Class::FeatureOnDemand)) {
            return None;
        }
        self.switch(name, signal, &mut kept, demand, resumed);
        if kept.stopped {
            return None;
        }
        let running = kept.running.as_ref()?;
        let change = approvals.stop(name)?;
        let update = Update {
            state: change.state.into(),
            reason: Some(REMOVAL.into()),
            revision: None,
            failed_revision: None,
            forced: false,
        };
        let entry = features::Entry::leaving(name, signal, &running.revision, update);
        Some((entry, change))
    }

    /// The entry of the app `name`, which the desired state names no more,
    /// when its removal waits, and the removal as the inventory lists it
    /// among the changes that are held: `hold` holds what disturbs, the
    /// operator and the device have not both approved the removal, and
    /// removing the app would stop or restart what runs, which is an app
    /// with a revision running and a unit, or a drop-in, of the agent's. It
    /// is listed as it runs, in `AwaitingApproval` or `Denied` for
    /// [`REMOVAL`], and nothing of it is touched. `None` for a removal that
    /// is done now.
    ///
    /// An app with no revision running is never held: nothing of the
    /// agent's runs of it, or a removal of it began and stopped it already.
    fn held_removal(&self, name: &str, hold: &Hold) -> Option<(Entry, Change)> {
        let approvals = hold.approvals()?;
        let kept = self.kept(name);
        let class = kept.class.unwrap_or_else(|| self.class_of(name, &kept));
        let running = kept.running.as_ref()?;
        if !ours(&self.unit_path(name, class)) {
            return None;
        }
        let change = approvals.removal(name)?;
        let entry = Entry {
            name: name.into(),
            class: class.name().into(),
            revision: Some(running.revision.clone()),
            config_digest: Some(running.config_digest.clone()),
            update: Some(Update {
                state: change.state.into(),
                reason: Some(REMOVAL.into()),
                revision: None,
                failed_revision: None,
                forced: false,
            }),
        };
        Some((entry, change))
    }

    /// Removes the app `name`, which the desired state names no more. An
    /// independent app is stopped, and its unit, its config files, every
    /// image of it and its data volume are deleted; a volume that cannot be
    /// removed, as one the app never had, is no failure. An app that comes
    /// with the OS image loses what the agent gave it and is restarted when
    /// that was part of its unit, and runs on. The app's directory goes
    /// last, so a removal that was interrupted is done again.
    ///
    /// A unit the agent did not write is not the app's: nothing of that
    /// name is stopped or deleted, the volume included. A unit or a drop-in
    /// of the agent's that cannot be deleted keeps the app's directory, so
    /// that the next reconcile removes the app again; what is kept of it
    /// then says that nothing of it runs and that its unit is not settled.
    fn remove(&self, name: &str) {
        let kept = self.kept(name);
        let class = kept.class.unwrap_or_else(|| self.class_of(name, &kept));
        let unit = self.unit_path(name, class);
        let theirs = foreign(&unit);
        match class {
            Class::PlatformBound => {
                if self.unbind(name) {
                    self.config.systemctl(&call::restart(&service(name)));
                }
            }
            Class::Independent | Class::FeatureOnDemand => {
                let _ = self.leave(name, class);
                for image in kept.images() {
                    self.config.podman(&call::remove_image(&image));
                }
                if !theirs {
                    let volume = call::remove_volume(&data_volume(name));
                    ask(
                        &self.config.programs.podman,
                        &volume,
                        self.config.change_limit,
                    );
                }
            }
        }
        let forgotten = if ours(&unit) {
            let unsettled = kept.running.map(|running| running.revision);
            let left = Kept {
                class: Some(class),
                activating: kept.activating.or(unsettled),
                ..Kept::default()
            };
            self.keep(name, &left);
            Err(format!("{}: not removed", unit.display()))
        } else {
            fs::remove_dir_all(self.app_dir(name)).map_err(|err| err.to_string())
        };
        hostlink::log(
            if forgotten.is_ok() { "info" } else { "warn" },
            "app-removed",
            json!({"app": name, "class": class, "reason": forgotten.err()}),
        );
    }

    /// The class of an app whose kept state does not say it: independent
    /// when the agent keeps an image for it or wrote its unit, and else one
    /// that comes with the OS image, which loses only what the agent gave
    /// it.
    fn class_of(&self, name: &str, kept: &Kept) -> Class {
        if ours(&self.unit_path(name, Class::Independent)) || !kept.images().is_empty() {
            Class::Independent
        } else {
            Class::PlatformBound
        }
    }

    /// Removes the config files of every revision that is not kept.
    fn forget_revisions(&self, name: &str, kept: &Kept) {
        let ids: BTreeSet<String> = [&kept.running, &kept.previous, &kept.staged]
            .into_iter()
            .flatten()
            .map(Revision::id)
            .collect();
        let revisions = self.app_dir(name).join(REVISIONS);
        for entry in fs::read_dir(&revisions).into_iter().flatten().flatten() {
            if !ids.contains(entry.file_name().to_string_lossy().as_ref()) {
                let _ = fs::remove_dir_all(entry.path());
            }
        }
    }

    /// Whether QM's storage holds the image. That it does not is an answer,
    /// and not logged as a call that failed.
    fn in_storage(&self, image: &str) -> bool {
        self.config
            .ask_podman(&call::image_exists(image))
            .succeeded()
    }

    /// Pulls the image, [`PULLS`] times at most, so that QM's storage
    /// holds it then.
    ///
    /// An image of the host of `front` is pulled with the front's
    /// credential: each attempt gets the credential, which is the one the
    /// agent holds or a new one, and an attempt that cannot get one
    /// failed as a pull that failed. A credential an attempt failed with
    /// is forgotten, so that the next one asks for another. Any other
    /// image is pulled without a credential.
    ///
    /// # Errors
    ///
    /// The reason the update fails with: `pull-failed` after the last
    /// attempt, and at once `registry-<reason>` when the front refuses the
    /// device a credential, which no further attempt changes.
    fn pull(&self, image: &str, front: Option<&Front>) -> Result<(), String> {
        let login = front
            .filter(|front| front.serves(image))
            .zip(self.config.credentials.as_ref());
        let mut wait = self.config.pull_retry;
        for attempt in 1..=PULLS {
            let pulled = match login {
                None => self.pull_once(image, None),
                Some((front, credentials)) => match credentials.get(&front.credential_url) {
                    Ok(credential) => {
                        let pulled = self.pull_once(image, Some((front, &credential)));
                        if !pulled {
                            credentials.forget();
                        }
                        pulled
                    }
                    Err(Refusal::Refused(reason)) => return Err(format!("registry-{reason}")),
                    Err(Refusal::Unavailable) => false,
                },
            };
            if pulled {
                return Ok(());
            }
            if attempt < PULLS {
                std::thread::sleep(wait);
                wait *= 2;
            }
        }
        Err("pull-failed".into())
    }

    /// Pulls the image once, and says whether that went through. With a
    /// credential, `podman` is told the same and finds the credential in
    /// the file `REGISTRY_AUTH_FILE` names, which is there for this call
    /// alone: [`AUTH_FILE`] in the runtime directory, which nobody else
    /// reads.
    fn pull_once(&self, image: &str, login: Option<(&Front, &registry::Credential)>) -> bool {
        let podman = &self.config.programs.podman;
        let limit = self.config.pull_limit;
        let Some((front, credential)) = login else {
            return execute(podman, &call::pull(image), limit).succeeded();
        };
        let file = self.config.runtime_dir.join(AUTH_FILE);
        let content = registry::auth_file(&front.host, credential);
        if let Err(reason) = state::write_whole(&file, content.as_bytes(), 0o600, 0o700) {
            hostlink::log(
                "warn",
                "auth-file-not-written",
                json!({"file": file.display().to_string(), "reason": reason}),
            );
            return false;
        }
        // The file is gone when the pull ends, however it ends.
        struct Removed<'a>(&'a Path);
        impl Drop for Removed<'_> {
            fn drop(&mut self) {
                let _ = std::fs::remove_file(self.0);
            }
        }
        let _removed = Removed(&file);
        let env = [("REGISTRY_AUTH_FILE", file.as_os_str())];
        execute_with(podman, &call::pull(image), limit, &env).succeeded()
    }

    /// The directory of a revision's config files.
    fn revision_dir(&self, name: &str, revision: &Revision) -> PathBuf {
        self.app_dir(name).join(REVISIONS).join(revision.id())
    }

    /// Where a config file of the app `name` is in place.
    fn in_place(&self, name: &str, path: &str) -> Result<PathBuf, String> {
        Ok(self.app_dir(name).join(CONFIG).join(below(path)?))
    }

    /// Writes a revision's config files into its directory, which holds
    /// nothing else then.
    fn write_revision(&self, app: &App, revision: &Revision) -> Result<(), String> {
        let dir = self.revision_dir(&app.name, revision);
        let mut written = BTreeSet::new();
        for file in &app.config_files {
            let relative = below(&file.path)?;
            write_file(&dir.join(&relative), file.content.as_bytes())?;
            written.insert(relative);
        }
        for other in files_below(&dir) {
            if !written.contains(&other) {
                let _ = fs::remove_file(dir.join(other));
            }
        }
        Ok(())
    }

    /// Where the file is that makes the unit of the app `name` what a
    /// revision needs.
    fn unit_path(&self, name: &str, class: Class) -> PathBuf {
        let container = self.config.units_dir.join(format!("{name}.container"));
        if class.written() {
            container
        } else {
            container.with_extension("container.d").join(DROP_IN)
        }
    }

    /// The file that makes the unit of the app `name` what `revision`
    /// needs: the unit of an independent app or of a feature, and the
    /// drop-in of the baked unit of an app that comes with the OS image,
    /// which exists only while the app has config files of the agent's. The
    /// unit of a revision that a signal starts has no `[Install]` section:
    /// systemd starts it only when it is told to.
    ///
    /// # Errors
    ///
    /// A name, an image or a config file's path that does not fit a unit:
    /// nothing of a kept revision is written into one unchecked either.
    fn unit(&self, name: &str, class: Class, revision: &Revision) -> Result<Unit, String> {
        if !usable_name(name) {
            return Err(format!("{name:?}: not the name of a unit"));
        }
        let mut volumes = String::new();
        for path in &revision.paths {
            if !usable_path(path) {
                return Err(format!("{path:?}: not the path of a config file"));
            }
            let shown = self.in_place(name, path)?;
            volumes.push_str(&format!("Volume={}:{path}:ro\n", shown.display()));
        }
        let path = self.unit_path(name, class);
        Ok(match class {
            Class::Independent | Class::FeatureOnDemand => {
                let image = revision.image.as_deref().unwrap_or_default();
                if !usable_image(image) {
                    return Err(format!("{image:?}: not the reference of an image"));
                }
                let install = if revision.by_signal {
                    ""
                } else {
                    "\n[Install]\nWantedBy=default.target\n"
                };
                Unit {
                    path,
                    content: Some(format!(
                        "{WRITER}\n[Unit]\nDescription={name}, as the fleet service names it\n\n\
                         [Container]\nContainerName={name}\nImage={image}\nPull=never\n{volumes}\n\
                         [Service]\nRestart=always\nRestartSec=5\n{install}"
                    )),
                }
            }
            Class::PlatformBound => {
                let taken_over = self.taken_over(name, &revision.paths);
                Unit {
                    path,
                    content: (!volumes.is_empty())
                        .then(|| format!("{WRITER}\n[Container]\n{taken_over}{volumes}")),
                }
            }
        })
    }

    /// What the drop-in of the app `name` says before its own volumes when
    /// the baked unit mounts something at one of `paths`, the paths of the
    /// revision's config files: an empty `Volume=`, which clears the unit's
    /// list, and then the unit's volumes at other paths. Podman refuses a
    /// container with two mounts at one path. It is nothing when the unit
    /// mounts nothing there, or cannot be read.
    fn taken_over(&self, name: &str, paths: &[String]) -> String {
        let baked = self.config.units_dir.join(format!("{name}.container"));
        let volumes = fs::read_to_string(baked)
            .map(|unit| unit_volumes(&unit))
            .unwrap_or_default();
        let at_a_path = |volume: &&String| paths.iter().any(|path| mounted_at(volume) == path);
        if !volumes.iter().any(|volume| at_a_path(&volume)) {
            return String::new();
        }
        let mut lines = String::from("Volume=\n");
        for volume in volumes.iter().filter(|volume| !at_a_path(volume)) {
            lines.push_str(&format!("Volume={volume}\n"));
        }
        lines
    }

    /// Whether the config files in place for the app `name` are not those
    /// of `revision`, which is staged: one of them is missing or has
    /// another content, or a file is in place that is not the revision's.
    fn files_differ(&self, name: &str, revision: &Revision) -> bool {
        let staged = self.revision_dir(name, revision);
        let config = self.app_dir(name).join(CONFIG);
        let mut of_revision = BTreeSet::new();
        for path in &revision.paths {
            let Ok(relative) = below(path) else {
                return true;
            };
            match (
                fs::read(staged.join(&relative)),
                fs::read(config.join(&relative)),
            ) {
                (Ok(wanted), Ok(placed)) if wanted == placed => {}
                _ => return true,
            }
            of_revision.insert(relative);
        }
        files_below(&config)
            .iter()
            .any(|other| !of_revision.contains(other))
    }

    /// Puts a revision in place for the app `name`: its config files, each
    /// written into the file a running container is shown, with no other
    /// file beside them, and then `unit` where
    /// the file there is not what the revision needs. systemd is told
    /// nothing.
    fn place(&self, name: &str, revision: &Revision, unit: &Unit) -> Result<(), String> {
        let staged = self.revision_dir(name, revision);
        let mut placed = BTreeSet::new();
        for path in &revision.paths {
            let relative = below(path)?;
            let from = staged.join(&relative);
            let content = fs::read(&from).map_err(|err| format!("{}: {err}", from.display()))?;
            write_shown_file(&self.in_place(name, path)?, &content)?;
            placed.insert(relative);
        }
        let config = self.app_dir(name).join(CONFIG);
        for other in files_below(&config) {
            if !placed.contains(&other) {
                let _ = fs::remove_file(config.join(other));
            }
        }
        if unit.differs() {
            unit.write()?;
        }
        Ok(())
    }

    /// Tells systemd of what was put in place for the app `name`, as
    /// `activation` says, a restart after it has read the units again when
    /// `unit_changed`. Whether systemd did as it was told shows in the
    /// app's state, not in these calls' exit codes.
    fn signal(&self, name: &str, activation: Activation, unit_changed: bool) {
        match activation {
            Activation::Restart => {
                if unit_changed {
                    self.config.systemctl(&call::daemon_reload());
                }
                self.config.systemctl(&call::restart(&service(name)));
            }
            Activation::Reload => {
                self.config.podman(&call::reload(name));
            }
            Activation::Nothing => {}
        }
    }

    /// Makes the staged revision the running one and the running one the
    /// one before, and removes what is older than that: its config files
    /// and its image. A staged revision that is the running one, activated
    /// again after an interruption, leaves the one before as it is. No
    /// activation is under way then.
    fn settle(&self, name: &str, kept: &mut Kept) {
        let staged = kept.staged.take();
        let again = staged.as_ref().map(|staged| &staged.revision)
            == kept.running.as_ref().map(|running| &running.revision);
        if !again {
            if let Some(gone) = std::mem::replace(&mut kept.previous, kept.running.take()) {
                kept.discard_image(&gone);
            }
        }
        kept.running = staged;
        kept.activating = None;
        self.forget_revisions(name, kept);
        self.remove_images(kept);
        self.keep(name, kept);
    }

    /// Removes the images that are noted for removal from QM's storage. One
    /// that cannot be removed stays noted.
    fn remove_images(&self, kept: &mut Kept) {
        let noted = std::mem::take(&mut kept.remove_images);
        for image in noted {
            if kept.holds_image(&image) {
                continue;
            }
            if !self.config.podman(&call::remove_image(&image)).succeeded() {
                kept.remove_images.push(image);
            }
        }
    }
}

/// Where an app's update stands before anything is done for it: `Updated`
/// when its desired revision runs and no activation is left unsettled, the
/// state of a desired revision that failed, `Blocked` on an OS image that
/// is too old for it, and `Staging` for one that is to be brought to its
/// revision now.
fn standing(app: &App, kept: &Kept, booted_os_version: Option<&str>) -> Update {
    let revision = app.revision.as_str();
    let runs = kept
        .running
        .as_ref()
        .is_some_and(|running| running.revision == revision);
    if runs && kept.activating.is_none() {
        return Update::of(UpdateState::Updated, revision);
    }
    if let Some(failed) = kept
        .failed
        .iter()
        .find(|failed| failed.revision == revision)
    {
        return Update::of_failed(failed);
    }
    if let Some(reason) = blocked(app, booted_os_version) {
        return Update::because(UpdateState::Blocked, reason, revision);
    }
    Update::of(UpdateState::Staging, revision)
}

/// Where a feature's update stands before anything is done for it: as an
/// app's ([`standing`]), and `Staging` too for one whose revision is in
/// place with the other unit than `manner` asks for, as when the desired
/// state gave the feature a signal or took it.
fn feature_standing(
    feature: &Feature,
    manner: Manner,
    kept: &Kept,
    booted_os_version: Option<&str>,
) -> Update {
    let update = standing(&feature.app, kept, booted_os_version);
    let other_unit = kept
        .running
        .as_ref()
        .is_some_and(|running| running.by_signal != manner.by_signal);
    if update.state == UpdateState::Updated && other_unit {
        return Update::of(UpdateState::Staging, &feature.app.revision);
    }
    update
}

/// Whether activating a revision with a restart disturbs something that
/// runs, which a device in the update mode `safe` holds back: always for an
/// app, and for a feature unless nothing of it runs, because nothing of it
/// is in place yet or what is was not started, or its revision is put in
/// place without a start.
fn disturbs(class: Class, manner: Manner, kept: &Kept) -> bool {
    let runs = kept.running.is_some() && !kept.stopped;
    !(manner.stopped || class == Class::FeatureOnDemand && !runs)
}

/// The version of the OS image the device booted, as the host agent last
/// told it.
fn booted_version(host: &Reading) -> Option<String> {
    host.os["booted"]["version"].as_str().map(Into::into)
}

/// Reconciles the apps for as long as the agent runs: with the desired
/// state the agent holds when it starts, with every one it takes in after
/// that, again when the version of the booted OS image changes, again
/// when the device's approval ([`Device::read`] of the host's signals) is
/// no more the one a change that is held was decided with, and again when
/// the signals the host agent tells switch a feature of the desired state
/// another way than the last reconcile was told ([`features::switches`]),
/// and again [`Config::switch_retry`] after a reconcile that could not
/// start or stop a feature as its signal said.
/// No other change of a signal reconciles: a reconcile tries again what
/// could not be staged. The device's approval is read from `host` each time
/// a change is ready, and the signals that switch the features when a
/// reconcile begins. While
/// the agent holds none, as after it discarded the one of an enrollment
/// that ended, the reconciler reports no app, and touches none. A
/// reconcile runs off the threads that serve the broker; a desired state
/// that arrives while one runs is next, and of several the latest only.
///
/// After each reconcile it asks the fleet service, over `link`, for every
/// feature that is called for and not installed ([`features::called_for`]),
/// once: at once while there is a connection, and else when the next one
/// begins. A request that brought no answer is sent again after the link's
/// pause, or with the next connection. What the fleet service answered, and
/// that it could not be asked, is told to the next reconcile, which this
/// begins as soon as either is known. A feature whose signal turns off is
/// asked for no more, and an answer that comes for it then is dropped; a
/// refusal is forgotten when a desired state of another change is taken in,
/// and so is the grant of a feature that desired state does not name among
/// its features.
///
/// A reconcile that panics is logged as `apps-not-reconciled`, and another
/// reconciler goes on with the same directories and reports: it reconciles
/// when the next desired state is taken in, or the booted version changes.
pub async fn run(
    reconciler: Reconciler,
    desired: watch::Receiver<Option<DesiredState>>,
    host: watch::Receiver<Reading>,
    link: features::Link,
) {
    let work: Work = |reconciler, desired, booted_os_version, device, demand| {
        reconciler.reconcile_with(desired, booted_os_version, device, demand);
    };
    run_with(reconciler, desired, host, link, work).await;
}

/// What [`run`] has a reconciler do for a desired state on the booted OS
/// version, with where the device's approval is read and what calls for the
/// features.
type Work = fn(&mut Reconciler, &DesiredState, Option<&str>, &dyn Fn() -> Device, &Demand);

/// The answer to a request for a feature: the feature's name, the number of
/// the request, and what came of it.
type Answered = (String, u64, Result<features::Answer, String>);

/// As [`run`], with `work` as the reconcile.
async fn run_with(
    mut reconciler: Reconciler,
    mut desired: watch::Receiver<Option<DesiredState>>,
    mut host: watch::Receiver<Reading>,
    link: features::Link,
    work: Work,
) {
    let mut booted = booted_version(&host.borrow_and_update());
    let reports = reconciler.reports();
    let mut connections = link.fleet.connections();
    let (answered, mut answers) = answers::unbounded_channel::<Answered>();
    let mut asks = features::Asks::default();
    loop {
        let wanted = desired.borrow_and_update().clone();
        let change = wanted.as_ref().map_or(0, |wanted| wanted.change);
        match &wanted {
            Some(wanted) => asks.taken_in(wanted),
            None => asks.forget(),
        }
        // The signals this reconcile switches the features by, and what the
        // fleet service said so far.
        let demand = Demand {
            signals: Signals::read(&host.borrow().signals),
            asked: asks.told(),
        };
        reconciler = match wanted.clone() {
            Some(wanted) => {
                let (version, demand) = (booted.clone(), demand.clone());
                worked(reconciler, wanted, version, host.clone(), demand, work).await
            }
            None => {
                reconciler.forget();
                reconciler
            }
        };
        // Who is called for now that the reconcile has installed what it
        // could, and how each was switched.
        let called = wanted.as_ref().map_or_else(Vec::new, |wanted| {
            features::called_for(wanted, &demand.signals, &reports.borrow().features)
        });
        let switched = wanted.as_ref().map_or_else(Vec::new, |wanted| {
            features::switches(wanted, &demand.signals)
        });
        request(&mut asks, &called, change, &link, &answered);
        // A start or a stop by signal that failed is tried again, for as
        // long as the signal still asks for it then.
        let switch_again = reconciler
            .owes_a_switch()
            .then(|| tokio::time::Instant::now() + reconciler.config.switch_retry);
        loop {
            // What a reconcile is not told yet shows in its entries.
            if asks.told() != demand.asked {
                break;
            }
            tokio::select! {
                () = changed(&mut desired) => break,
                () = at(switch_again) => break,
                () = changed(&mut host) => {
                    let reading = host.borrow_and_update().clone();
                    let now = booted_version(&reading);
                    let held = &reports.borrow().pending;
                    if now != booted || disturbed(&reading, held, wanted.as_ref(), &switched) {
                        booted = now;
                        break;
                    }
                }
                () = changed(&mut connections) => {
                    asks.connected();
                    request(&mut asks, &called, change, &link, &answered);
                }
                Some((name, number, answer)) = answers.recv() => {
                    if let Err(reason) = &answer {
                        hostlink::log(
                            "warn",
                            "feature-request-unanswered",
                            json!({"feature": name, "reason": reason}),
                        );
                    }
                    let again = tokio::time::Instant::now() + link.ask_again;
                    asks.answered(&name, number, &answer, again);
                }
                () = at(asks.next_try()) => request(&mut asks, &called, change, &link, &answered),
            }
        }
    }
}

/// Has `reconciler` do `work` for `wanted` off the threads that serve the
/// broker, with the device's approval read from `host` whenever a change is
/// ready, and returns it. A reconcile that panics is logged, and the
/// reconciler's successor is returned in its place.
async fn worked(
    mut reconciler: Reconciler,
    wanted: DesiredState,
    booted_os_version: Option<String>,
    host: watch::Receiver<Reading>,
    demand: Demand,
    work: Work,
) -> Reconciler {
    let successor = reconciler.successor();
    let worked = tokio::task::spawn_blocking(move || {
        let device = || Device::read(&host.borrow().signals);
        work(
            &mut reconciler,
            &wanted,
            booted_os_version.as_deref(),
            &device,
            &demand,
        );
        reconciler
    })
    .await;
    worked.unwrap_or_else(|err| {
        hostlink::log(
            "error",
            "apps-not-reconciled",
            json!({"reason": err.to_string()}),
        );
        successor
    })
}

/// Whether the signals of `reading`, what the host agent tells now, ask for
/// another reconcile of `wanted`: the device's word is another than the one
/// a change of `held` was decided with, whichever way it changed, or a
/// feature is switched another way than `switched`, what the last reconcile
/// was told. Signals that are unknown switch nothing.
fn disturbed(
    reading: &Reading,
    held: &[Change],
    wanted: Option<&DesiredState>,
    switched: &[Option<Switch>],
) -> bool {
    let device = Device::read(&reading.signals);
    let decided_otherwise = held.iter().any(|change| change.device != device);
    let signals = Signals::read(&reading.signals);
    let switches = wanted.map_or_else(Vec::new, |wanted| features::switches(wanted, &signals));
    let switched_otherwise = switches
        .iter()
        .zip(switched)
        .any(|(now, before)| now.is_some() && now != before);
    decided_otherwise || switched_otherwise
}

/// Sends the requests that are due for the features `called`, each on a
/// task of its own that tells `answered` what came of it: the fleet service
/// is not waited for where the reconciles are begun.
fn request(
    asks: &mut features::Asks,
    called: &[String],
    change: u64,
    link: &features::Link,
    answered: &answers::UnboundedSender<Answered>,
) {
    for (name, number) in asks.due(called, link.fleet.connected(), change) {
        hostlink::log("info", "feature-requested", json!({"feature": name}));
        let (fleet, answered) = (link.fleet.clone(), answered.clone());
        tokio::spawn(async move {
            let answer = fleet.request(&name).await;
            // Nobody takes it only while the agent ends.
            let _ = answered.send((name, number, answer));
        });
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_the_update_states_an_agent_kept_capitalized_and_keeps_them_lowercase() {
        let kept: Kept = serde_json::from_value(json!({
            "running": null, "previous": null, "staged": null, "remove_images": [],
            "failed": [
                {"revision": "a", "state": "RolledBack", "reason": "health-check-failed"},
                {"revision": "b", "state": "Failed", "reason": "pull-failed"},
                {"revision": "c", "state": "rolled-back", "reason": "health-check-failed"},
            ],
        }))
        .expect("a state file of an earlier agent");
        let states: Vec<_> = kept.failed.iter().map(|f| f.state).collect();
        assert_eq!(
            states,
            [
                UpdateState::RolledBack,
                UpdateState::Failed,
                UpdateState::RolledBack
            ]
        );
        let written = serde_json::to_value(&kept).expect("JSON");
        assert_eq!(written["failed"][0]["state"], "rolled-back");
        assert_eq!(written["failed"][1]["state"], "failed");
    }

    #[test]
    fn compares_versions_field_by_field_as_whole_numbers() {
        for (booted, min, is_older) in [
            ("1.2", "1.10", Some(true)),
            ("2.0", "1.9.9", Some(false)),
            ("1.0.0", "1.0", Some(false)),
            ("1.0", "1.0.1", Some(true)),
            ("10", "9", Some(false)),
            ("latest", "1.0", None),
            ("1.x", "1.0", None),
            ("1.0", "", None),
            ("1..0", "1.0", None),
        ] {
            assert_eq!(older(booted, min), is_older, "{booted} before {min}");
        }
    }

    #[test]
    fn a_version_with_anything_but_digits_in_a_field_is_no_version() {
        for text in [
            "+1.2", "1.+2", "-1.2", " 1.2", "1.2 ", "1. 2", "v1.2", "1.2-rc1",
        ] {
            assert_eq!(version(text), None, "{text:?}");
            assert_eq!(older(text, "1.0"), None, "{text:?} booted");
            assert_eq!(older("2.0", text), None, "{text:?} as the minimum");
        }
        assert_eq!(version("01.002"), Some(vec![1, 2]));
    }

    #[test]
    fn reads_the_digest_and_the_revision_label_of_an_inspected_image() {
        let some = |text: &str| Some(text.to_string());
        for (line, digest, label) in [
            ("sha256:ab 4f2a9c1", some("sha256:ab"), some("4f2a9c1")),
            (
                "sha256:ab v1.2 of main",
                some("sha256:ab"),
                some("v1.2 of main"),
            ),
            ("sha256:ab <no value>", some("sha256:ab"), None),
            ("sha256:ab <nil>", some("sha256:ab"), None),
            ("sha256:ab ", some("sha256:ab"), None),
            ("sha256:ab", some("sha256:ab"), None),
            (" 4f2a9c1", None, some("4f2a9c1")),
            ("", None, None),
        ] {
            assert_eq!(inspected(line), (digest, label), "{line:?}");
        }
    }

    #[test]
    fn keeps_config_files_below_the_directory_they_are_written_to() {
        assert_eq!(
            below("/etc/ticker/config.toml"),
            Ok(PathBuf::from("etc/ticker/config.toml"))
        );
        assert_eq!(below("config.toml"), Ok(PathBuf::from("config.toml")));
        for outside in ["", "/", "/etc/../../passwd", "../x", "./x"] {
            assert!(below(outside).is_err(), "{outside:?}");
        }
        for (name, usable) in [
            ("ticker-extra", true),
            ("a_b.c", true),
            ("", false),
            ("..", false),
            ("a/b", false),
            (".hidden", false),
            ("-rf", false),
            ("a b", false),
            ("a\nb", false),
        ] {
            assert_eq!(usable_name(name), usable, "{name:?}");
        }
        for (path, usable) in [
            ("/etc/ticker/config.toml", true),
            ("/etc//ticker/", true),
            ("config.toml", false),
            ("/", false),
            ("/etc/../passwd", false),
            ("/etc/./passwd", false),
            ("/etc/a b", false),
            ("/etc/a:ro", false),
            ("/etc/a\nVolume=/:/host", false),
        ] {
            assert_eq!(usable_path(path), usable, "{path:?}");
        }
        for (image, usable) in [
            ("ghcr.io/ns/ticker@sha256:ab", true),
            ("", false),
            ("--root=/tmp", false),
            ("ghcr.io/ns/ticker\nPodmanArgs=--privileged", false),
            ("ghcr.io/ns/ticker --privileged", false),
        ] {
            assert_eq!(usable_image(image), usable, "{image:?}");
        }
    }

    /// A fleet side nobody connects: these reconciles ask for no feature.
    fn nobody() -> features::Link {
        features::Link::new(std::sync::Arc::new(features::NoFleet))
    }

    /// A desired state without apps, made by the change `change`.
    fn wanted(change: u64) -> Option<DesiredState> {
        let answer = json!({
            "change": change,
            "release": "r",
            "update_mode": "automatic",
            "os_image": null,
            "apps": [],
        });
        Some(crate::desired::parse(answer.to_string().as_bytes()).expect("a desired state"))
    }

    #[tokio::test]
    async fn a_reconcile_that_panics_does_not_end_the_reconciling_of_later_desired_states() {
        use std::sync::atomic::{AtomicBool, Ordering};
        static PANICKED: AtomicBool = AtomicBool::new(false);
        let work: Work = |reconciler, desired, booted_os_version, device, _| {
            if desired.change == 1 {
                PANICKED.store(true, Ordering::SeqCst);
                panic!("the desired state of change 1 cannot be reconciled");
            }
            reconciler.reconcile(desired, booted_os_version, device);
        };
        let dir = tempfile::tempdir().expect("a directory");
        let config = Config::new(&dir.path().join("state"), &dir.path().join("units"));
        let reconciler = Reconciler::new(config);
        let mut reports = reconciler.reports();
        let (desired, wanted_now) = watch::channel(wanted(1));
        let (_reading, host) = watch::channel(Reading::unreachable());
        let running = tokio::spawn(run_with(reconciler, wanted_now, host, nobody(), work));
        while !PANICKED.load(Ordering::SeqCst) {
            tokio::time::sleep(Duration::from_millis(5)).await;
        }

        desired.send_replace(wanted(2));

        let reported = tokio::time::timeout(
            Duration::from_secs(3),
            reports.wait_for(|report| report.change == 2),
        )
        .await;
        assert!(
            reported.is_ok_and(|report| report.is_ok()),
            "the desired state after the one that panicked was not reconciled"
        );
        running.abort();
    }

    /// What the host agent answered with these signals, known.
    fn reading(signals: serde_json::Value) -> Reading {
        Reading {
            signals: json!({"state": "known", "values": signals}),
            ..Reading::unreachable()
        }
    }

    #[tokio::test]
    async fn reconciles_again_only_when_the_devices_word_is_not_the_one_a_held_change_was_decided_with(
    ) {
        use std::sync::atomic::{AtomicUsize, Ordering};
        static RECONCILES: AtomicUsize = AtomicUsize::new(0);
        // The desired state of change 1 has a restart that no operator
        // approved, and the one of change 2 has nothing to hold.
        let work: Work = |reconciler, desired, _, device, _| {
            RECONCILES.fetch_add(1, Ordering::SeqCst);
            let held: Vec<Change> = Approvals::new(&[], device())
                .restart("ticker-extra", "sha256:22")
                .into_iter()
                .filter(|_| desired.change == 1)
                .collect();
            reconciler.tell(desired.change, &[], &held, &[]);
        };
        let dir = tempfile::tempdir().expect("a directory");
        let config = Config::new(&dir.path().join("state"), &dir.path().join("units"));
        let reconciler = Reconciler::new(config);
        let mut reports = reconciler.reports();
        let (desired, wanted_now) = watch::channel(wanted(1));
        let (told, host) = watch::channel(reading(json!({"safe-to-update": "false"})));
        let running = tokio::spawn(run_with(reconciler, wanted_now, host, nobody(), work));
        let limit = Duration::from_secs(3);
        let quiet = Duration::from_millis(200);
        let mut decided_with = async |device: Device| {
            let held = reports.wait_for(|report| {
                report.pending.first().map(|change| change.device) == Some(device)
            });
            assert!(
                tokio::time::timeout(limit, held).await.is_ok(),
                "no change was decided with {device:?}"
            );
        };
        decided_with(Device::NotSafe).await;
        assert_eq!(RECONCILES.load(Ordering::SeqCst), 1);

        // Another signal, and another value of one, change no word.
        told.send_replace(reading(json!({"safe-to-update": "false", "door": "open"})));
        told.send_replace(reading(
            json!({"safe-to-update": "false", "door": "closed"}),
        ));
        tokio::time::sleep(quiet).await;
        assert_eq!(RECONCILES.load(Ordering::SeqCst), 1);

        // The device's word does, in either direction.
        told.send_replace(reading(json!({"safe-to-update": "true", "door": "closed"})));
        decided_with(Device::Approved).await;
        assert_eq!(RECONCILES.load(Ordering::SeqCst), 2);
        told.send_replace(Reading::unreachable());
        decided_with(Device::Unavailable).await;
        assert_eq!(RECONCILES.load(Ordering::SeqCst), 3);

        // With nothing held it is nobody's reason to reconcile.
        desired.send_replace(wanted(2));
        let reached = reports.wait_for(|report| report.change == 2);
        assert!(
            tokio::time::timeout(limit, reached).await.is_ok(),
            "the desired state of change 2 was not reconciled"
        );
        told.send_replace(reading(json!({"safe-to-update": "true"})));
        tokio::time::sleep(quiet).await;
        assert_eq!(RECONCILES.load(Ordering::SeqCst), 4);
        assert_eq!(reports.borrow_and_update().pending, []);
        running.abort();
    }
}
