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
//!   ignored.
//! - **Activating** puts the config files in place, each replaced in one
//!   step, writes the app's unit when it differs from the one there, and
//!   then tells systemd: `daemon-reload` and `restart` when the unit
//!   changed, and otherwise what the app's activation mode says, `restart`,
//!   `reload` (SIGHUP, after every file is written) or `none`. A device in
//!   the update mode `safe` activates what restarts nothing and holds every
//!   other staged revision in `AwaitingApproval` until its mode is
//!   `automatic`.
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
//!   while the desired state names it.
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
//!   deleted: it has no entry any more. An app that comes with the OS image
//!   loses its drop-in and its config files, is restarted if it had a
//!   drop-in, and runs on as the OS image holds it. This is done first in a
//!   reconcile, before the entries are told. A desired state without apps
//!   removes every app; without a desired state nothing is reconciled, and
//!   so nothing removed.
//!
//! Each app is decided for itself: one that failed, is blocked or waits
//! holds no other back. An app of another class is left alone and has no
//! entry.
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
//!   running, the one before it, the one staged, the ones that failed and
//!   the images still to remove.
//! - `<state-dir>/apps/<name>/revisions/<revision>/<path>`: the config files
//!   of the running revision, the one before it and a staged one.
//! - `<state-dir>/apps/<name>/config/<path>`: the config files in place,
//!   which the app's unit shows the container at `<path>`, read-only.
//! - `<units-dir>/<name>.container`: the unit of an independent app, with
//!   its image by digest.
//! - `<units-dir>/<name>.container.d/10-fleet.conf`: the drop-in for the
//!   unit of an app that comes with the OS image. The unit itself is never
//!   written.
//!
//! # The programs
//!
//! QM is acted on with `podman` and `systemctl`, as [`Programs`] names them.
//! Every command line is in [`call`]. A program that cannot be run is a call
//! that failed.

use std::collections::BTreeSet;
use std::fs;
use std::io::Write;
use std::os::unix::fs::OpenOptionsExt;
use std::path::{Component, Path, PathBuf};
use std::process::{Command, Stdio};
use std::time::{Duration, Instant};

use serde::{Deserialize, Serialize};
use serde_json::json;
use tokio::sync::watch;

use crate::desired::{App, DesiredState, UpdateMode};
use crate::host::Reading;
use crate::inventory::changed;
use crate::state::State;

/// How long an activated revision has to be running and healthy, unless
/// `--health-timeout-seconds` says otherwise.
pub const HEALTH_TIMEOUT: Duration = Duration::from_secs(120);

/// The wait between two looks at whether an activated revision is running
/// and healthy; the last one is as long as the time that is left.
pub const HEALTH_POLL: Duration = Duration::from_secs(2);

/// The wait before an image that could not be pulled is pulled again, unless
/// `--pull-retry-seconds` says otherwise. The wait after that is twice it.
pub const PULL_RETRY: Duration = Duration::from_secs(5);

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
const WRITER: &str = "# Written by the QM agent for the revision the fleet service names:\n\
                      # a change made here is overwritten.\n";

/// The revision of an app that runs as the OS image holds it.
const BAKED: &str = "baked";

/// Why an app left a revision that was not running and healthy in time.
const UNHEALTHY: &str = "health-check-failed";

/// What `systemctl is-active` prints for a unit that runs.
const ACTIVE: &str = "active";

/// The state of a unit that `systemctl` did not tell.
const UNKNOWN: &str = "unknown";

/// The class of an app that comes with the OS image.
const PLATFORM_BOUND: &str = "platform-bound";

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
mod call {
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

    /// Tells a unit's processes to read their config again.
    pub fn reload(unit: &str) -> Vec<String> {
        args(&["kill", "--signal=SIGHUP", unit])
    }

    /// Stops a unit.
    pub fn stop(unit: &str) -> Vec<String> {
        args(&["stop", unit])
    }

    /// Prints the unit's state, `active` for one that runs.
    pub fn is_active(unit: &str) -> Vec<String> {
        args(&["is-active", unit])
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
        }
    }
}

/// Where an app's update stands.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize, Deserialize)]
pub enum UpdateState {
    Staging,
    Activating,
    Updated,
    RolledBack,
    Failed,
    Blocked,
    AwaitingApproval,
}

/// What the inventory says of an app's update.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Update {
    pub state: UpdateState,
    /// Why the update failed or waits.
    pub reason: Option<String>,
    /// The revision the update is for.
    pub revision: Option<String>,
    /// The revision the app returned from.
    pub failed_revision: Option<String>,
}

impl Update {
    /// The update of the revision `revision` in `state`.
    fn of(state: UpdateState, revision: &str) -> Update {
        Update {
            state,
            reason: None,
            revision: Some(revision.into()),
            failed_revision: None,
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

/// The apps' entries, and the change of the desired state they were worked
/// out for: 0 before any.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Report {
    pub change: u64,
    pub apps: Vec<Entry>,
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
        let programs = &self.config.programs;
        // A name that can be no unit's has no unit to ask for.
        let named = usable_name(&entry.name);
        let (image_digest, image_revision) = named
            .then(|| self.unit_image(&entry.name))
            .flatten()
            .map_or((None, None), |image| {
                let ran = ask(&programs.podman, &call::inspect(&image));
                if ran.succeeded() {
                    inspected(ran.stdout.lines().next().unwrap_or_default())
                } else {
                    (None, None)
                }
            });
        let unit_state = if named {
            unit_state(programs, &entry.name)
        } else {
            UNKNOWN.into()
        };
        let health = if unit_state == ACTIVE {
            health(programs, &entry.name)
        } else {
            Health::None
        };
        Listed {
            name: entry.name,
            class: entry.class,
            revision: entry.revision,
            image_digest,
            image_revision,
            config_digest: entry.config_digest,
            unit_state,
            health,
            update: entry.update,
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
/// nothing or cannot be run.
fn unit_state(programs: &Programs, name: &str) -> String {
    let ran = ask(&programs.systemctl, &call::is_active(&service(name)));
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
/// `podman` that cannot be run.
fn health(programs: &Programs, name: &str) -> Health {
    let check = ask(&programs.podman, &call::health_check(name));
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
}

impl Class {
    /// The class of an app the reconciler acts on; `None` for any other.
    fn of(app: &App) -> Option<Class> {
        match app.class.as_str() {
            "platform-bound" => Some(Class::PlatformBound),
            "independent" => Some(Class::Independent),
            _ => None,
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
}

impl Revision {
    /// The revision the desired state names for `app`.
    fn of(app: &App, class: Class) -> Revision {
        Revision {
            revision: app.revision.clone(),
            image: match class {
                Class::Independent => app.image.clone(),
                Class::PlatformBound => None,
            },
            config_digest: app.config_digest.clone(),
            paths: app
                .config_files
                .iter()
                .map(|file| file.path.clone())
                .collect(),
        }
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
}

impl Kept {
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
}

/// What a program that ran left; no exit code when it could not be run or a
/// signal ended it.
struct Ran {
    code: Option<i32>,
    /// What it printed on its output alone, as it printed it.
    stdout: String,
    /// What it printed, on its output and for errors: why it could not be
    /// run when it could not.
    printed: String,
    /// What it printed for errors alone, or why it could not be run.
    reason: String,
}

impl Ran {
    fn succeeded(&self) -> bool {
        self.code == Some(0)
    }
}

/// Runs a program to its end and says nothing of how it ended: for a
/// question whose answer may be no.
fn ask(program: &Path, args: &[String]) -> Ran {
    match Command::new(program)
        .args(args)
        .stdin(Stdio::null())
        .output()
    {
        Ok(output) => {
            let reason = String::from_utf8_lossy(&output.stderr).trim().to_string();
            let printed = String::from_utf8_lossy(&output.stdout);
            Ran {
                code: output.status.code(),
                printed: format!("{}\n{reason}", printed.trim()),
                stdout: printed.into_owned(),
                reason,
            }
        }
        Err(err) => Ran {
            code: None,
            stdout: String::new(),
            printed: err.to_string(),
            reason: err.to_string(),
        },
    }
}

/// Runs a program to its end. One that does not exit 0 is logged.
fn execute(program: &Path, args: &[String]) -> Ran {
    let ran = ask(program, args);
    if !ran.succeeded() {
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

/// Whether an app's name can be a directory's and a unit's.
fn usable_name(name: &str) -> bool {
    !name.is_empty()
        && !name.starts_with('.')
        && name
            .chars()
            .all(|c| c.is_ascii_alphanumeric() || matches!(c, '-' | '_' | '.'))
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

/// Writes a file that appears at `path` only when it is whole, and replaces
/// the one there in one step: a reader has the old content or the new.
fn write_whole(path: &Path, content: &[u8]) -> Result<(), String> {
    let failed = |err: std::io::Error| format!("{}: {err}", path.display());
    let (Some(dir), Some(name)) = (path.parent(), path.file_name()) else {
        return Err(format!("{}: not the path of a file", path.display()));
    };
    fs::create_dir_all(dir).map_err(failed)?;
    let unfinished = dir.join(format!(".{}.new", name.to_string_lossy()));
    // One that an earlier, interrupted write left.
    let _ = fs::remove_file(&unfinished);
    let mut file = fs::OpenOptions::new()
        .write(true)
        .create_new(true)
        // The app in its container reads it as whoever it runs as.
        .mode(0o644)
        .open(&unfinished)
        .map_err(failed)?;
    file.write_all(content)
        .and_then(|()| file.sync_all())
        .and_then(|()| fs::rename(&unfinished, path))
        .map_err(failed)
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

/// The entry of an app with what is kept of it.
fn entry(app: &App, class: Class, kept: &Kept, update: Update) -> Entry {
    let running = kept.running.as_ref();
    Entry {
        name: app.name.clone(),
        class: app.class.clone(),
        revision: match (running, class) {
            (Some(running), _) => Some(running.revision.clone()),
            (None, Class::PlatformBound) => Some(BAKED.into()),
            (None, Class::Independent) => None,
        },
        config_digest: running.map(|running| running.config_digest.clone()),
        update: Some(update),
    }
}

/// Brings the apps in QM to the revisions a desired state names, and says
/// where each stands. It keeps what it knows in the state directory, so one
/// that starts on a directory another left goes on where that one was.
pub struct Reconciler {
    config: Config,
    reports: watch::Sender<Report>,
}

impl Reconciler {
    /// A reconciler that has reported no app yet.
    #[must_use]
    pub fn new(config: Config) -> Reconciler {
        Reconciler {
            config,
            reports: watch::Sender::new(Report::default()),
        }
    }

    /// Where the apps' entries are read as they change, also while a
    /// reconcile runs.
    #[must_use]
    pub fn reports(&self) -> watch::Receiver<Report> {
        self.reports.subscribe()
    }

    /// Removes what the agent brought somewhere and `desired` names no
    /// more, then brings every app of `desired` that the reconciler acts on
    /// to its revision, as far as the update mode and `booted_os_version`,
    /// the version of the OS image the device booted, allow, and returns
    /// each app's entry, in the order of the desired state. It returns when
    /// every app rests; until then the entries are told to [`reports`] as
    /// they change, the first time when the apps that left are removed and
    /// before anything is done for one that stays.
    ///
    /// [`reports`]: Reconciler::reports
    pub fn reconcile(
        &mut self,
        desired: &DesiredState,
        booted_os_version: Option<&str>,
    ) -> Vec<Entry> {
        for name in self.left(desired) {
            self.remove(&name);
        }
        let mut apps: Vec<(&App, Class, Kept)> = desired
            .apps
            .iter()
            .filter_map(|app| {
                let class = Class::of(app)?;
                let mut kept = self.kept(&app.name);
                kept.class = Some(class);
                Some((app, class, kept))
            })
            .collect();
        let mut entries: Vec<Entry> = apps
            .iter()
            .map(|(app, class, kept)| {
                entry(app, *class, kept, standing(app, kept, booted_os_version))
            })
            .collect();
        self.tell(desired.change, &entries);
        for (index, (app, class, kept)) in apps.iter_mut().enumerate() {
            if !kept.remove_images.is_empty() {
                self.remove_images(kept);
                self.keep(&app.name, kept);
            }
            let staging = Update::of(UpdateState::Staging, &app.revision);
            if entries[index].update.as_ref() != Some(&staging) {
                continue;
            }
            let update = self.bring(app, *class, desired.update_mode, kept, &mut |state| {
                entries[index].update = Some(Update::of(state, &app.revision));
                self.tell(desired.change, &entries);
            });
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
            entries[index] = entry(app, *class, kept, update);
            self.tell(desired.change, &entries);
        }
        entries
    }

    /// Says that the device holds no desired state: no entry, for no
    /// change. What was told before was worked out for a desired state the
    /// device has discarded.
    pub fn forget(&self) {
        self.tell(0, &[]);
    }

    /// Tells the entries to whoever reads the reports, when they changed.
    fn tell(&self, change: u64, entries: &[Entry]) {
        self.reports.send_if_modified(|report| {
            if report.change == change && report.apps == entries {
                return false;
            }
            *report = Report {
                change,
                apps: entries.to_vec(),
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

    /// Brings one app to its desired revision: stages it, activates it
    /// unless the device's update mode holds it, and returns from it when
    /// the app is not running and healthy in time. `told` hears of each state
    /// the update passes before the one returned, in which it rests.
    fn bring(
        &self,
        app: &App,
        class: Class,
        mode: UpdateMode,
        kept: &mut Kept,
        told: &mut dyn FnMut(UpdateState),
    ) -> Update {
        let failed =
            |reason: &str| Update::because(UpdateState::Failed, reason, app.revision.as_str());
        let wanted = Revision::of(app, class);
        if !usable_name(&app.name) || (class == Class::Independent && wanted.image.is_none()) {
            return failed("stage-failed");
        }
        // The desired state names another revision than the ones that
        // failed: they may be tried again when it names them again.
        kept.failed.clear();

        if kept.staged.as_ref().map(|staged| &staged.revision) != Some(&wanted.revision) {
            if let Some(stale) = kept.staged.take() {
                kept.discard_image(&stale);
            }
            if let Some(image) = &wanted.image {
                if !kept.holds_image(image) && !self.in_storage(image) && !self.pull(image) {
                    kept.failed.push(Failed {
                        revision: wanted.revision.clone(),
                        state: UpdateState::Failed,
                        reason: "pull-failed".into(),
                    });
                    self.keep(&app.name, kept);
                    return failed("pull-failed");
                }
            }
            if let Err(reason) = self.write_revision(app, &wanted) {
                hostlink::log(
                    "warn",
                    "app-not-staged",
                    json!({"app": app.name, "revision": app.revision, "reason": reason}),
                );
                return failed("stage-failed");
            }
            kept.staged = Some(wanted.clone());
            self.keep(&app.name, kept);
        }

        let unit = match self.unit(&app.name, class, &wanted) {
            Ok(unit) => unit,
            Err(reason) => {
                hostlink::log(
                    "warn",
                    "app-not-activated",
                    json!({"app": app.name, "revision": app.revision, "reason": reason}),
                );
                return failed("activation-failed");
            }
        };
        let unit_differs = unit.differs();
        // A unit that changed reaches the app only with a restart, whatever
        // the app's activation mode says of its config files.
        let activation = match app.activation.as_str() {
            "reload" if !unit_differs => Activation::Reload,
            "none" if !unit_differs => Activation::Nothing,
            _ => Activation::Restart,
        };
        if mode == UpdateMode::Safe && activation == Activation::Restart {
            return Update::of(UpdateState::AwaitingApproval, &app.revision);
        }

        told(UpdateState::Activating);
        let unit = unit_differs.then_some(&unit);
        if let Err(reason) = self.activate(&app.name, &wanted, unit, activation) {
            hostlink::log(
                "warn",
                "app-not-activated",
                json!({"app": app.name, "revision": app.revision, "reason": reason}),
            );
            return failed("activation-failed");
        }

        if self.healthy_in_time(&app.name) {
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
        let programs = &self.config.programs;
        unit_state(programs, name) == ACTIVE && health(programs, name) != Health::Unhealthy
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
    /// for an independent app. The revision is kept as failed.
    fn fall_back(&self, name: &str, class: Class, kept: &mut Kept, unhealthy: &Revision) -> Update {
        let restored = kept.running.clone().is_some_and(|before| {
            let put_back = self.unit(name, class, &before).and_then(|unit| {
                let unit = unit.differs().then_some(&unit);
                self.activate(name, &before, unit, Activation::Restart)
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
            self.leave(name, class);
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
        self.forget_revisions(name, kept);
        self.remove_images(kept);
        self.keep(name, kept);
        update
    }

    /// Leaves the app `name` with nothing of the agent's: one that comes
    /// with the OS image loses its drop-in and its config files and is
    /// restarted as the OS image holds it, and an independent one is
    /// stopped and its unit removed.
    fn leave(&self, name: &str, class: Class) {
        let systemctl = &self.config.programs.systemctl;
        match class {
            Class::PlatformBound => {
                self.unbind(name);
                execute(systemctl, &call::restart(&service(name)));
            }
            Class::Independent => {
                execute(systemctl, &call::stop(&service(name)));
                let _ = fs::remove_file(self.unit_path(name, class));
                let _ = fs::remove_dir_all(self.app_dir(name).join(CONFIG));
                execute(systemctl, &call::daemon_reload());
            }
        }
    }

    /// Takes the drop-in and the config files of the agent's from the app
    /// `name`, which comes with the OS image, has systemd read the units
    /// again when there was a drop-in, and says whether there was: the app
    /// runs as the OS image holds it after its next start.
    fn unbind(&self, name: &str) -> bool {
        let drop_in = self.unit_path(name, Class::PlatformBound);
        let removed = fs::remove_file(&drop_in).is_ok();
        if let Some(dir) = drop_in.parent() {
            // Only when nothing else is in it.
            let _ = fs::remove_dir(dir);
        }
        let _ = fs::remove_dir_all(self.app_dir(name).join(CONFIG));
        if removed {
            execute(&self.config.programs.systemctl, &call::daemon_reload());
        }
        removed
    }

    /// The apps the agent keeps something of that `desired` does not name,
    /// in the order of their names. An app the desired state names stays,
    /// whatever its class there.
    fn left(&self, desired: &DesiredState) -> Vec<String> {
        let apps = self.config.state_dir.join(APPS);
        let mut left: Vec<String> = fs::read_dir(apps)
            .into_iter()
            .flatten()
            .flatten()
            .filter(|entry| entry.path().is_dir())
            .map(|entry| entry.file_name().to_string_lossy().into_owned())
            .filter(|name| usable_name(name) && desired.apps.iter().all(|app| &app.name != name))
            .collect();
        left.sort();
        left
    }

    /// Removes the app `name`, which the desired state names no more. An
    /// independent app is stopped, and its unit, its config files, every
    /// image of it and its data volume are deleted; a volume that cannot be
    /// removed, as one the app never had, is no failure. An app that comes
    /// with the OS image loses what the agent gave it and is restarted when
    /// that was part of its unit, and runs on. The app's directory goes
    /// last, so a removal that was interrupted is done again.
    fn remove(&self, name: &str) {
        let kept = self.kept(name);
        let class = kept.class.unwrap_or_else(|| self.class_of(name, &kept));
        let programs = &self.config.programs;
        match class {
            Class::PlatformBound => {
                if self.unbind(name) {
                    execute(&programs.systemctl, &call::restart(&service(name)));
                }
            }
            Class::Independent => {
                self.leave(name, class);
                for image in kept.images() {
                    execute(&programs.podman, &call::remove_image(&image));
                }
                ask(&programs.podman, &call::remove_volume(&data_volume(name)));
            }
        }
        let dir = self.app_dir(name);
        let forgotten = fs::remove_dir_all(&dir).map_err(|err| err.to_string());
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
        let unit = self.unit_path(name, Class::Independent);
        let written = fs::read_to_string(unit).is_ok_and(|unit| unit.starts_with(WRITER));
        if written || !kept.images().is_empty() {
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

    /// Whether QM's storage holds the image.
    fn in_storage(&self, image: &str) -> bool {
        execute(&self.config.programs.podman, &call::image_exists(image)).succeeded()
    }

    /// Pulls the image, [`PULLS`] times at most, and says whether QM's
    /// storage holds it then.
    fn pull(&self, image: &str) -> bool {
        let mut wait = self.config.pull_retry;
        for attempt in 1..=PULLS {
            if execute(&self.config.programs.podman, &call::pull(image)).succeeded() {
                return true;
            }
            if attempt < PULLS {
                std::thread::sleep(wait);
                wait *= 2;
            }
        }
        false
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
            write_whole(&dir.join(&relative), file.content.as_bytes())?;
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
        match class {
            Class::Independent => container,
            Class::PlatformBound => container.with_extension("container.d").join(DROP_IN),
        }
    }

    /// The file that makes the unit of the app `name` what `revision`
    /// needs: the unit of an independent app, and the drop-in of the baked
    /// unit of an app that comes with the OS image, which exists only while
    /// the app has config files of the agent's.
    fn unit(&self, name: &str, class: Class, revision: &Revision) -> Result<Unit, String> {
        let mut volumes = String::new();
        for path in &revision.paths {
            let shown = self.in_place(name, path)?;
            volumes.push_str(&format!("Volume={}:{path}:ro\n", shown.display()));
        }
        let path = self.unit_path(name, class);
        Ok(match class {
            Class::Independent => {
                let image = revision.image.as_deref().unwrap_or_default();
                Unit {
                    path,
                    content: Some(format!(
                        "{WRITER}\n[Unit]\nDescription={name}, as the fleet service names it\n\n\
                         [Container]\nContainerName={name}\nImage={image}\nPull=never\n{volumes}\n\
                         [Service]\nRestart=always\nRestartSec=5\n\n\
                         [Install]\nWantedBy=default.target\n"
                    )),
                }
            }
            Class::PlatformBound => Unit {
                path,
                content: (!volumes.is_empty()).then(|| format!("{WRITER}\n[Container]\n{volumes}")),
            },
        })
    }

    /// Activates a staged revision: puts its config files in place, each
    /// in one step, writes `unit` if there is one to write, and then tells
    /// systemd what `activation` says.
    fn activate(
        &self,
        name: &str,
        revision: &Revision,
        unit: Option<&Unit>,
        activation: Activation,
    ) -> Result<(), String> {
        let staged = self.revision_dir(name, revision);
        let mut placed = BTreeSet::new();
        for path in &revision.paths {
            let relative = below(path)?;
            let from = staged.join(&relative);
            let content = fs::read(&from).map_err(|err| format!("{}: {err}", from.display()))?;
            write_whole(&self.in_place(name, path)?, &content)?;
            placed.insert(relative);
        }
        let config = self.app_dir(name).join(CONFIG);
        for other in files_below(&config) {
            if !placed.contains(&other) {
                let _ = fs::remove_file(config.join(other));
            }
        }
        if let Some(unit) = unit {
            match &unit.content {
                Some(content) => write_whole(&unit.path, content.as_bytes())?,
                None => {
                    let _ = fs::remove_file(&unit.path);
                }
            }
        }
        // Whether systemd did as it was told shows in the app's state, not
        // in these calls' exit codes.
        let systemctl = &self.config.programs.systemctl;
        match activation {
            Activation::Restart => {
                if unit.is_some() {
                    execute(systemctl, &call::daemon_reload());
                }
                execute(systemctl, &call::restart(&service(name)));
            }
            Activation::Reload => {
                execute(systemctl, &call::reload(&service(name)));
            }
            Activation::Nothing => {}
        }
        Ok(())
    }

    /// Makes the staged revision the running one and the running one the
    /// one before, and removes what is older than that: its config files
    /// and its image.
    fn settle(&self, name: &str, kept: &mut Kept) {
        let gone = kept.previous.take();
        kept.previous = kept.running.take();
        kept.running = kept.staged.take();
        if let Some(gone) = gone {
            kept.discard_image(&gone);
        }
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
            if !execute(&self.config.programs.podman, &call::remove_image(&image)).succeeded() {
                kept.remove_images.push(image);
            }
        }
    }
}

/// Where an app's update stands before anything is done for it: `Updated`
/// when its desired revision runs, the state of a desired revision that
/// failed, `Blocked` on an OS image that is too old for it, and `Staging`
/// for one that is to be brought to its revision now.
fn standing(app: &App, kept: &Kept, booted_os_version: Option<&str>) -> Update {
    let revision = app.revision.as_str();
    if kept
        .running
        .as_ref()
        .map(|running| running.revision.as_str())
        == Some(revision)
    {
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

/// The version of the OS image the device booted, as the host agent last
/// told it.
fn booted_version(host: &Reading) -> Option<String> {
    host.os["booted"]["version"].as_str().map(Into::into)
}

/// Reconciles the apps for as long as the agent runs: with the desired
/// state the agent holds when it starts, with every one it takes in after
/// that, and again when the version of the booted OS image changes. While
/// the agent holds none, as after it discarded the one of an enrollment
/// that ended, the reconciler reports no app, and touches none. A
/// reconcile runs off the threads that serve the broker; a desired state
/// that arrives while one runs is next, and of several the latest only.
pub async fn run(
    mut reconciler: Reconciler,
    mut desired: watch::Receiver<Option<DesiredState>>,
    mut host: watch::Receiver<Reading>,
) {
    let mut booted = booted_version(&host.borrow_and_update());
    loop {
        let wanted = desired.borrow_and_update().clone();
        if let Some(wanted) = wanted {
            let version = booted.clone();
            let worked = tokio::task::spawn_blocking(move || {
                reconciler.reconcile(&wanted, version.as_deref());
                reconciler
            })
            .await;
            reconciler = match worked {
                Ok(reconciler) => reconciler,
                Err(err) => {
                    hostlink::log(
                        "error",
                        "apps-not-reconciled",
                        json!({"reason": err.to_string()}),
                    );
                    return std::future::pending().await;
                }
            };
        } else {
            reconciler.forget();
        }
        loop {
            tokio::select! {
                () = changed(&mut desired) => break,
                () = changed(&mut host) => {
                    let now = booted_version(&host.borrow_and_update());
                    if now != booted {
                        booted = now;
                        break;
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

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
        ] {
            assert_eq!(usable_name(name), usable, "{name:?}");
        }
    }
}
