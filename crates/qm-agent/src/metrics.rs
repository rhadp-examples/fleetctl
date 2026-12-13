//! Resource metrics in QM, recorded by Performance Co-Pilot as the desired
//! state says.
//!
//! The image's QM content holds Performance Co-Pilot stopped and disabled,
//! with a control file that has its archive logger read the configuration
//! at [`Config::configuration`] and write to `/var/log/pcp/pmlogger/fleet`.
//! With the desired state's `metrics` on, the agent writes that
//! configuration, every metric at the desired interval, and starts
//! `pmcd.service` and `pmlogger.service` with QM's `systemctl`; for another
//! interval it writes it again and restarts `pmlogger.service` alone; with
//! `metrics` off it stops both and deletes nothing. A collection that is as
//! the desired state says is left alone: the agent only asks whether the
//! units are active.
//!
//! The collection is switched beside the apps' reconciler and apart from
//! it: it disturbs no app, is no change the update mode `safe` holds back,
//! and a `systemctl` that hangs for it holds no app up.
//!
//! Where it stands is the inventory's entry `metrics.qm` (see [`Entry`]),
//! which the collection reports with the change of the desired state it
//! tells of (see [`Report`]). A start, or a restart for another interval,
//! is asked for without waiting for it: while its outcome is open the
//! report stays as it was, and the logger is looked at every
//! [`Config::look_interval`] until it is active, when the entry is
//! `Active` for the new change, or until [`Config::start_limit`] has passed.
//! After a restart a logger counts as active only once QM's systemd names
//! another run of it than the one before the restart. A desired state with
//! the same setting while a start is open is no new start: the logger is
//! looked at at once, for that desired state's change, and the start keeps
//! its limit.
//!
//! A collection that cannot be switched is `Failed`, and the event
//! `metrics-failed` is logged with the reason and what went wrong:
//! `metrics-start-failed` when the configuration cannot be written, a start
//! exits non-zero, or the logger is `failed` or still not active at the
//! start limit; `metrics-stop-failed` when a stop exits non-zero or a unit
//! is still active after it; `metrics-unavailable` when QM's systemd has no
//! `pmlogger.service` loaded; `storage-full` when the file system of the
//! archives has too little free, as below. A call that has not ended after
//! [`Config::call_limit`] is killed and fails the step it was made for. A
//! switch or a look that panics fails as a start does while `metrics` is
//! on and as a stop does while it is off. When a start or a restart exits
//! non-zero, or the configuration cannot be given its modes, the
//! configuration that was there before is put back, whole, or the new one
//! removed: a logger that runs on at the interval before is then not taken
//! for one at the new interval. A start or stop that failed is
//! tried again at the next desired state; a QM without the logger is not
//! asked anything of Performance Co-Pilot again until the host agent names
//! another booted OS image.
//!
//! The logger writes its recording as archives, each a set of files with a
//! common base name (see [`archives`]), to [`Config::archive_dir`]. The
//! agent looks at them when it starts and then every
//! [`Config::archive_look`], for as long as the directory held an archive at
//! the last look or the desired state has `metrics` on. While the
//! collection is `Active`, a look that finds the archive being written, the
//! one modified last, at [`ROLL_BYTES`] or more has the logger end it and
//! begin a new one beside it: QM's systemd sends the logger's own process
//! `SIGUSR2`, on which it re-executes itself and opens a new archive, and
//! neither unit is stopped. That is asked once for each archive, and again
//! at the next look only when the call failed.
//!
//! Before that, a look deletes whole archives, every file of each: first
//! every one last written more than [`Config::max_age`] ago, then, while
//! those left take more than [`Config::max_bytes`] less [`ROOM_BYTES`]
//! together, the one modified longest ago, so that the archive being
//! written goes last. That leaves the logger [`ROOM_BYTES`] to write until
//! the next look without passing the limit. What it deleted is logged as
//! `metrics-pruned`, with the archives' names and why, `age` or `size`; a
//! file it cannot delete as `metrics-prune-failed` at level warn, with the
//! file and the error, and it is tried again at the next look. Neither
//! changes the collection's entry. It deletes nothing but the regular files
//! of archives directly in the directory: no other file, no subdirectory
//! and nothing a link names. The looks go on while collection is off, for
//! as long as an archive is left, and start nothing.
//!
//! The logger gives way to QM's apps when their storage fills up. A look
//! that finds, after its deletions, less than [`Config::min_free_bytes`]
//! free on the file system of the archive directory, or of its nearest
//! ancestor while it does not exist, while the collection is `Active`,
//! stops `pmlogger.service` alone, and no other unit: the collection is
//! `Failed` with the reason `storage-full`, logged as `metrics-failed` with
//! what is free. While too little is free, no start is asked for: a
//! desired state with `metrics` on that finds the logger not active, the
//! start before failed or not, is `Failed` with `storage-full` too. Since
//! a collection that failed is switched again at every desired state, the
//! first reconcile that finds enough free starts it as usual. A file system
//! that cannot be asked how much it has free is logged as
//! `metrics-look-failed` and counts as one with room.

use std::collections::BTreeMap;
use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime};

use serde::Serialize;
use serde_json::json;
use tokio::sync::watch;
use tokio::time::Instant;

use crate::apps::{ask, call, execute};
use crate::desired::{DesiredState, Metrics};
use crate::host::Reading;
use crate::inventory::{at, changed};
use crate::state;

/// How long a call of `systemctl` for Performance Co-Pilot has, unless the
/// config says otherwise.
pub const CALL_LIMIT: Duration = Duration::from_secs(30);

/// How long after a start the logger is looked at again while it is not
/// active yet, unless the config says otherwise.
pub const LOOK_INTERVAL: Duration = Duration::from_secs(5);

/// How long after a start the logger is looked at, at most, unless the
/// config says otherwise.
pub const START_LIMIT: Duration = Duration::from_secs(60);

/// One megabyte, as the limits of the recording count them.
pub const MEGABYTE: u64 = 1_000_000;

/// Where the logger writes its archives, as the image's control file names
/// it, unless the config says otherwise.
pub const ARCHIVE_DIR: &str = "/var/log/pcp/pmlogger/fleet";

/// How long between two looks at the archives, unless the config says
/// otherwise.
pub const ARCHIVE_LOOK: Duration = Duration::from_secs(30);

/// The size at which the archive being written is ended and a new one
/// begun.
pub const ROLL_BYTES: u64 = 5 * MEGABYTE;

/// How much the archives may take together, unless the config says
/// otherwise.
pub const MAX_BYTES: u64 = 50 * MEGABYTE;

/// How old an archive may get, unless the config says otherwise.
pub const MAX_AGE: Duration = Duration::from_secs(86_400);

/// How much the file system of the archives must have free for the logger
/// to record, unless the config says otherwise.
pub const MIN_FREE_BYTES: u64 = 20 * MEGABYTE;

/// How far below [`Config::max_bytes`] a look that finds the archives above
/// it less this brings them: room for what the logger writes until the next
/// look.
pub const ROOM_BYTES: u64 = 10 * MEGABYTE;

/// The collector daemon of Performance Co-Pilot.
const PMCD: &str = "pmcd.service";

/// Its archive logger, which records the metrics into files.
const PMLOGGER: &str = "pmlogger.service";

/// The directory below the state directory the configuration is written
/// to, and the file's name, as the image's control file names them.
const DIR: &str = "metrics";
const FILE: &str = "pmlogger.config";

/// The modes of the configuration and of its directory: Performance
/// Co-Pilot's user, which is not the agent's, reads them.
const FILE_MODE: u32 = 0o644;
const DIR_MODE: u32 = 0o755;

/// How the configuration's one group of metrics begins, before its
/// interval.
const LOGGED_AT: &str = "log mandatory on every ";

/// The suffixes a file of an archive may carry after it is compressed.
const COMPRESSED: [&str; 6] = [".xz", ".lzma", ".bz2", ".gz", ".z", ".Z"];

/// What `systemctl is-active` prints for a unit that runs, and for one
/// whose start failed.
const ACTIVE: &str = "active";
const FAILED: &str = "failed";

/// What `systemctl show --property=LoadState` prints for a unit systemd
/// has.
const LOADED: &str = "loaded";

/// The reasons of a collection that is `Failed`: its start, or the stop,
/// failed, QM has no Performance Co-Pilot, or the file system of the
/// archives has less than [`Config::min_free_bytes`] free.
const START_FAILED: &str = "metrics-start-failed";
const STOP_FAILED: &str = "metrics-stop-failed";
const UNAVAILABLE: &str = "metrics-unavailable";
const STORAGE_FULL: &str = "storage-full";

/// The metrics the logger records, each with all its instances. QM is a
/// container, so the control group at QM's root is QM as a whole: its CPU,
/// memory and I/O, and the network interfaces QM sees; and every control
/// group below it, each unit's among them, has its CPU and memory.
const RECORDED: [&str; 7] = [
    "cgroup.cpu.stat",
    "cgroup.memory.current",
    "cgroup.io.stat.rbytes",
    "cgroup.io.stat.wbytes",
    "network.interface.in.bytes",
    "network.interface.out.bytes",
    "cgroup.cpu.stat.usage",
];

/// Where and how the collection is switched.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Config {
    /// The agent's state directory, the one path QM and the agent's
    /// container both see.
    pub state_dir: PathBuf,
    /// The program QM's systemd is asked with.
    pub systemctl: PathBuf,
    /// How long a call of it has.
    pub call_limit: Duration,
    /// How long after a start the logger is looked at again while it is
    /// not active yet.
    pub look_interval: Duration,
    /// How long after a start it is looked at, at most.
    pub start_limit: Duration,
    /// The directory the logger writes its archives to.
    pub archive_dir: PathBuf,
    /// How long between two looks at the archives.
    pub archive_look: Duration,
    /// How much the archives may take together.
    pub max_bytes: u64,
    /// How old an archive may get.
    pub max_age: Duration,
    /// How much the file system of the archives must have free.
    pub min_free_bytes: u64,
}

impl Config {
    /// The config of a device with this state directory: `systemctl` as the
    /// system finds it on `PATH`, and the limits of a device.
    #[must_use]
    pub fn new(state_dir: &Path) -> Config {
        Config {
            state_dir: state_dir.into(),
            systemctl: "systemctl".into(),
            call_limit: CALL_LIMIT,
            look_interval: LOOK_INTERVAL,
            start_limit: START_LIMIT,
            archive_dir: ARCHIVE_DIR.into(),
            archive_look: ARCHIVE_LOOK,
            max_bytes: MAX_BYTES,
            max_age: MAX_AGE,
            min_free_bytes: MIN_FREE_BYTES,
        }
    }

    /// The logger's configuration, which the image's control file names.
    #[must_use]
    pub fn configuration(&self) -> PathBuf {
        self.state_dir.join(DIR).join(FILE)
    }
}

/// The logger's configuration for the interval `interval_seconds`: every
/// metric of the collection, at that interval.
#[must_use]
pub fn configuration(interval_seconds: u64) -> String {
    let metrics: String = RECORDED
        .iter()
        .map(|metric| format!("    {metric}\n"))
        .collect();
    format!(
        "# Written by the QM agent: the resource metrics of QM as a whole and of\n\
         # each control group in it, at the interval the desired state names.\n\
         {LOGGED_AT}{interval_seconds} sec {{\n{metrics}}}\n"
    )
}

/// The interval a logger's configuration `text` names, if it names one.
fn interval_of(text: &str) -> Option<u64> {
    let (_, after) = text.split_once(LOGGED_AT)?;
    let (seconds, _) = after.split_once(" sec")?;
    seconds.parse().ok()
}

/// One archive of the recording: the files with its base name, how much
/// they take together, and when the newest of them was last modified.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Archive {
    pub base: String,
    pub files: Vec<PathBuf>,
    pub bytes: u64,
    pub newest: SystemTime,
}

/// The base name of the archive a file of the name `name` belongs to: the
/// part before its metadata's `.meta`, its index's `.index` or a volume's
/// number, after any compression suffix is taken off. A name that is none
/// of these, as the logger's own log, is of no archive.
fn base_of(name: &str) -> Option<&str> {
    let name = COMPRESSED
        .iter()
        .find_map(|suffix| name.strip_suffix(suffix))
        .unwrap_or(name);
    let (base, part) = name.rsplit_once('.')?;
    let volume = !part.is_empty() && part.bytes().all(|byte| byte.is_ascii_digit());
    (!base.is_empty() && (volume || part == "meta" || part == "index")).then_some(base)
}

/// The archives in `dir`, the one modified longest ago first: of its
/// regular files directly in it, those [`base_of`] names an archive for.
/// A symbolic link, followed or not, and a subdirectory are of no archive.
/// A directory that does not exist holds none.
///
/// # Errors
///
/// Why the directory, or a file in it, cannot be read.
pub fn archives(dir: &Path) -> Result<Vec<Archive>, String> {
    let entries = match std::fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(Vec::new()),
        Err(err) => return Err(format!("{}: {err}", dir.display())),
    };
    let mut found: BTreeMap<String, Archive> = BTreeMap::new();
    for entry in entries {
        let entry = entry.map_err(|err| format!("{}: {err}", dir.display()))?;
        let path = entry.path();
        let name = entry.file_name();
        let Some(base) = name.to_str().and_then(base_of) else {
            continue;
        };
        let meta = match std::fs::symlink_metadata(&path) {
            Ok(meta) => meta,
            // Deleted since the directory was read.
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
            Err(err) => return Err(format!("{}: {err}", path.display())),
        };
        if !meta.file_type().is_file() {
            continue;
        }
        let modified = meta
            .modified()
            .map_err(|err| format!("{}: {err}", path.display()))?;
        let archive = found.entry(base.to_string()).or_insert_with(|| Archive {
            base: base.to_string(),
            files: Vec::new(),
            bytes: 0,
            newest: SystemTime::UNIX_EPOCH,
        });
        archive.files.push(path);
        archive.bytes = archive.bytes.saturating_add(meta.len());
        archive.newest = archive.newest.max(modified);
    }
    let mut archives: Vec<Archive> = found.into_values().collect();
    for archive in &mut archives {
        archive.files.sort();
    }
    archives.sort_by(|a, b| a.newest.cmp(&b.newest).then_with(|| a.base.cmp(&b.base)));
    Ok(archives)
}

/// Why archives were deleted, as the event `metrics-pruned` names it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Why {
    /// They were last written longer ago than [`Config::max_age`].
    Age,
    /// The archives took more than [`Config::max_bytes`] less
    /// [`ROOM_BYTES`] together.
    Size,
}

impl Why {
    fn name(self) -> &'static str {
        match self {
            Why::Age => "age",
            Why::Size => "size",
        }
    }
}

/// Deletes the files of `archive`, each of them; a file already gone counts
/// as deleted. Each file that cannot be deleted is logged as
/// `metrics-prune-failed`, with the error, and left for the next look.
/// Returns what is left of the archive: the files that could not be
/// deleted and what they take, none when the archive is gone.
fn delete(archive: Archive) -> Archive {
    let mut files = Vec::new();
    let mut bytes: u64 = 0;
    for file in archive.files {
        match std::fs::remove_file(&file) {
            Ok(()) => {}
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => {}
            Err(err) => {
                hostlink::log(
                    "warn",
                    "metrics-prune-failed",
                    json!({"file": file.display().to_string(), "error": err.to_string()}),
                );
                // The link itself, never what it names: a file of an
                // archive was a regular file when the directory was read.
                let size = std::fs::symlink_metadata(&file).map_or(0, |meta| meta.len());
                bytes = bytes.saturating_add(size);
                files.push(file);
            }
        }
    }
    Archive {
        files,
        bytes,
        ..archive
    }
}

/// Logs that the archives of the names `deleted` were deleted, for `why`,
/// when any were.
fn pruned(deleted: &[String], why: Why) {
    if !deleted.is_empty() {
        hostlink::log(
            "info",
            "metrics-pruned",
            json!({"archives": deleted, "why": why.name()}),
        );
    }
}

/// Deletes of `archives`, the one modified longest ago first, as
/// [`archives`] lists them: every archive last written more than `max_age`
/// before `now`, and then, while those left take more than `max_bytes`
/// less [`ROOM_BYTES`] together, the one modified longest ago of them. The
/// archive being written, the one modified last, goes last, and not at all
/// while an older one is kept: the logger writes into it. Returns the
/// archives left, in the same order: those deleted in part with the files
/// left and what they take.
fn prune(
    archives: Vec<Archive>,
    max_age: Duration,
    max_bytes: u64,
    now: SystemTime,
) -> Vec<Archive> {
    let mut left = Vec::with_capacity(archives.len());
    let mut deleted = Vec::new();
    for archive in archives {
        let old = now
            .duration_since(archive.newest)
            .is_ok_and(|age| age > max_age);
        if !old {
            left.push(archive);
            continue;
        }
        let rest = delete(archive);
        if rest.files.is_empty() {
            deleted.push(rest.base);
        } else {
            left.push(rest);
        }
    }
    pruned(&deleted, Why::Age);

    let mark = max_bytes.saturating_sub(ROOM_BYTES);
    let mut total: u64 = left.iter().map(|archive| archive.bytes).sum();
    let last = left.len().saturating_sub(1);
    let mut kept: Vec<Archive> = Vec::with_capacity(left.len());
    let mut deleted = Vec::new();
    for (at, archive) in left.into_iter().enumerate() {
        if total <= mark || (at == last && !kept.is_empty()) {
            kept.push(archive);
            continue;
        }
        // One that cannot be deleted whole counts with what is left of it,
        // and the next older than the one being written is deleted in its
        // place.
        let before = archive.bytes;
        let rest = delete(archive);
        total = total - before + rest.bytes;
        if rest.files.is_empty() {
            deleted.push(rest.base);
        } else {
            kept.push(rest);
        }
    }
    pruned(&deleted, Why::Size);
    kept
}

/// How many bytes the file system of `dir` has free for a process that is
/// not root's, or of its nearest ancestor that exists while `dir` does not.
///
/// # Errors
///
/// Why the file system cannot be asked.
fn free_bytes(dir: &Path) -> Result<u64, String> {
    use std::os::unix::ffi::OsStrExt;

    let at = dir.ancestors().find(|each| each.exists()).unwrap_or(dir);
    let path = std::ffi::CString::new(at.as_os_str().as_bytes())
        .map_err(|err| format!("{}: {err}", at.display()))?;
    let mut stat = std::mem::MaybeUninit::<libc::statvfs>::uninit();
    // SAFETY: `path` is a string ended by NUL that outlives the call, and
    // statvfs writes one `struct statvfs` to `stat`, which is read only
    // after it said it did.
    let stat = unsafe {
        if libc::statvfs(path.as_ptr(), stat.as_mut_ptr()) != 0 {
            return Err(format!(
                "{}: {}",
                at.display(),
                std::io::Error::last_os_error()
            ));
        }
        stat.assume_init()
    };
    // The fields' types are not the same on every system.
    #[allow(clippy::useless_conversion)]
    let free = u64::from(stat.f_bavail).saturating_mul(u64::from(stat.f_frsize));
    Ok(free)
}

/// The call that has QM's systemd send the logger's own process, the
/// unit's main one, `SIGUSR2`: the logger ends its archive and re-executes
/// itself, which begins a new one. Without `--kill-whom=main` every process
/// of the unit would get it.
fn roll() -> Vec<String> {
    ["kill", "--kill-whom=main", "--signal=SIGUSR2", PMLOGGER]
        .iter()
        .map(ToString::to_string)
        .collect()
}

/// What a look at the archives found and did.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
struct Looked {
    /// Whether the directory held an archive.
    held: bool,
    /// The archive the logger was last told to end, with success.
    rolled: Option<String>,
    /// The entry of the collection the look stopped, or tried to, because
    /// the file system of the archives had too little free.
    stopped: Option<Entry>,
}

/// Where the collection stands, as the inventory names it.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
pub enum State {
    /// The logger records, at the desired interval.
    Active,
    /// Nothing records.
    Inactive,
    /// The collection is not as the desired state says, for a reason.
    Failed,
}

/// The inventory's entry of the collection in QM: where it stands, the
/// interval it records at while it is active, and why it failed when it
/// did. It holds no metric's value.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Entry {
    pub state: State,
    pub interval_seconds: Option<u64>,
    pub reason: Option<String>,
}

impl Entry {
    /// The entry of a logger that records every `interval_seconds`.
    #[must_use]
    pub fn active(interval_seconds: u64) -> Entry {
        Entry {
            state: State::Active,
            interval_seconds: Some(interval_seconds),
            reason: None,
        }
    }

    /// The entry of a collection that records nothing.
    #[must_use]
    pub fn inactive() -> Entry {
        Entry {
            state: State::Inactive,
            interval_seconds: None,
            reason: None,
        }
    }

    /// The entry of a collection that is not as the desired state says, for
    /// `reason`.
    #[must_use]
    pub fn failed(reason: &str) -> Entry {
        Entry {
            state: State::Failed,
            interval_seconds: None,
            reason: Some(reason.into()),
        }
    }
}

impl Default for Entry {
    /// Nothing records, as before the agent was given any desired state.
    fn default() -> Entry {
        Entry::inactive()
    }
}

/// What the collection tells the inventory: its entry, and the change of
/// the desired state whose setting the entry tells of. Before any desired
/// state, change 0 and nothing records.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Report {
    pub change: u64,
    pub entry: Entry,
}

/// Switches the collection as a desired state's metrics setting says.
#[derive(Clone, Debug)]
pub struct Collector {
    config: Config,
    reports: watch::Sender<Report>,
    /// Whether QM's systemd had the logger when it was last asked, and on
    /// which booted OS image: none before the first start.
    found: Arc<Mutex<Option<Found>>>,
}

/// Whether QM's systemd has the logger, and the digest of the booted OS
/// image it was asked on, as far as the host agent had named one.
#[derive(Clone, Debug)]
struct Found {
    booted: Option<String>,
    there: bool,
}

/// Whether `booted`, the digest the host agent names now, is another image
/// than the one of `asked_on`. While the host agent names none, the image
/// is taken to be the same.
fn another(asked_on: Option<&str>, booted: Option<&str>) -> bool {
    booted.is_some_and(|booted| asked_on != Some(booted))
}

/// The digest of the booted OS image the host agent's `reading` names, if
/// it names one.
fn booted_of(reading: &Reading) -> Option<String> {
    reading.os["booted"]["digest"].as_str().map(str::to_string)
}

/// The entry of a collection that failed for `reason`, after logging it
/// with what went wrong, `output`: what the program printed, or why it
/// could not be run or did not end.
fn failure(reason: &str, output: &str) -> Entry {
    hostlink::log(
        "warn",
        "metrics-failed",
        json!({"reason": reason, "output": output.trim()}),
    );
    Entry::failed(reason)
}

/// What QM's systemd says of a unit when it is asked whether it is active.
enum Unit {
    /// It runs.
    Active,
    /// Its start failed, as it printed.
    Failed(String),
    /// It does not run, or not yet, as it printed: `inactive`,
    /// `activating` and the like.
    Not(String),
    /// It gave no answer in its time, or could not be asked: why.
    Unanswered(String),
}

/// What a look at the logger after its start found.
enum Look {
    /// It records at the interval it was started for.
    Records,
    /// It does not, or not yet, as the call printed.
    Not(String),
    /// Its start failed, or the look had no answer, as the call printed.
    Failed(String),
}

impl Collector {
    /// A collector with `config`.
    #[must_use]
    pub fn new(config: Config) -> Collector {
        Collector {
            config,
            reports: watch::Sender::new(Report::default()),
            found: Arc::new(Mutex::new(None)),
        }
    }

    /// Where the collection's report is read as it changes.
    #[must_use]
    pub fn reports(&self) -> watch::Receiver<Report> {
        self.reports.subscribe()
    }

    /// Brings the collection in line with `wanted` on the booted OS image
    /// of the digest `booted`, as far as the host agent names one, returns
    /// when what it asked QM's systemd for was asked, as a start is not
    /// waited for, and says what came of it. It blocks on the calls it
    /// makes, each of which has [`Config::call_limit`].
    ///
    /// On an image whose QM was found without the logger, nothing of
    /// Performance Co-Pilot is asked for until the host agent names
    /// another: the collection is `Failed` while `metrics` is on, and
    /// `Inactive` while it is off.
    pub fn switch(&self, wanted: Metrics, booted: Option<&str>) -> Switched {
        if self.unavailable(booted) {
            return Switched::Stands(if wanted.enabled {
                Entry::failed(UNAVAILABLE)
            } else {
                Entry::inactive()
            });
        }
        if wanted.enabled {
            self.on(wanted.interval_seconds, booted)
        } else {
            self.off()
        }
    }

    /// Whether QM was found without the logger on the booted OS image of
    /// the digest `booted`.
    fn unavailable(&self, booted: Option<&str>) -> bool {
        self.found()
            .is_some_and(|found| !found.there && !another(found.booted.as_deref(), booted))
    }

    /// What was last found of the logger.
    fn found(&self) -> Option<Found> {
        self.found
            .lock()
            .unwrap_or_else(std::sync::PoisonError::into_inner)
            .clone()
    }

    /// Whether the file system of the archives has less than
    /// [`Config::min_free_bytes`] free, and if so, how much it has. One that
    /// cannot be asked is logged as `metrics-look-failed` and counts as one
    /// with room.
    fn full(&self) -> Option<String> {
        let floor = self.config.min_free_bytes;
        if floor == 0 {
            return None;
        }
        let dir = &self.config.archive_dir;
        match free_bytes(dir) {
            Ok(free) if free < floor => Some(format!(
                "{free} bytes free on the file system of {}, less than {floor}",
                dir.display()
            )),
            Ok(_) => None,
            Err(why) => {
                hostlink::log("warn", "metrics-look-failed", json!({"reason": why}));
                None
            }
        }
    }

    /// Has the logger record at `interval_seconds`: writes the configuration
    /// when the one on disk is another, and starts both units, or restarts
    /// the logger alone when it runs. Before a start on a booted OS image
    /// it has not asked on, it asks whether QM's systemd has the logger.
    /// Nothing is started while the file system of the archives has too
    /// little free (see [`Collector::full`]): the collection is `Failed`
    /// with `storage-full`, whether the logger's last start failed or not.
    fn on(&self, interval_seconds: u64, booted: Option<&str>) -> Switched {
        let wanted = configuration(interval_seconds);
        let running = match self.unit(PMLOGGER) {
            Unit::Active => true,
            Unit::Failed(_) | Unit::Not(_) => false,
            Unit::Unanswered(why) => return Switched::Stands(failure(START_FAILED, &why)),
        };
        let on_disk = self.written();
        let written = on_disk.as_deref() == Some(wanted.as_str());
        if running && written {
            return Switched::Stands(Entry::active(interval_seconds));
        }
        // A logger that is not active is not started on a storage too full
        // for it, whatever kept it from running.
        if !running {
            if let Some(why) = self.full() {
                return Switched::Stands(failure(STORAGE_FULL, &why));
            }
        }
        let looked_for = self
            .found()
            .is_some_and(|found| !another(found.booted.as_deref(), booted));
        if !running && !looked_for {
            let ran = ask(
                &self.config.systemctl,
                &call::load_state(PMLOGGER),
                self.config.call_limit,
            );
            // A call that fails says nothing of the unit: the start failed,
            // and the next desired state asks again.
            if !ran.succeeded() {
                return Switched::Stands(failure(START_FAILED, &ran.printed));
            }
            let there = ran.stdout.trim() == LOADED;
            *self
                .found
                .lock()
                .unwrap_or_else(std::sync::PoisonError::into_inner) = Some(Found {
                booted: booted.map(str::to_string),
                there,
            });
            if !there {
                return Switched::Stands(failure(UNAVAILABLE, &ran.printed));
            }
        }
        // The run a restart replaces, asked before anything is written: a
        // look after the restart counts only a logger systemd ran anew.
        let replacing = if running {
            match self.invocation() {
                Ok(invocation) => invocation,
                Err(output) => return Switched::Stands(failure(START_FAILED, &output)),
            }
        } else {
            None
        };
        let asked = if running {
            vec![call::restart_no_block(PMLOGGER)]
        } else {
            vec![call::start_no_block(PMCD), call::start_no_block(PMLOGGER)]
        };
        // Nothing is started on a configuration the logger cannot read. A
        // logger that was not started or restarted reads the configuration
        // it had: the one written for it is taken back, so that the next
        // switch does not take a logger that runs at the interval before
        // for one at this.
        if let Err(output) = self
            .place(&wanted, written)
            .and_then(|()| self.change(&asked))
        {
            let output = match (written, self.put_back(on_disk.as_deref())) {
                (true, _) | (false, Ok(())) => output,
                (false, Err(why)) => {
                    format!("{output}; the configuration before could not be put back: {why}")
                }
            };
            return Switched::Stands(failure(START_FAILED, &output));
        }
        hostlink::log(
            "info",
            "metrics-started",
            json!({"interval_seconds": interval_seconds}),
        );
        Switched::Started { replacing }
    }

    /// Writes `wanted` as the configuration unless it is `written` there
    /// already, and gives the file and its directory the modes Performance
    /// Co-Pilot's user reads them with, whatever modes they had before.
    fn place(&self, wanted: &str, written: bool) -> Result<(), String> {
        let path = self.config.configuration();
        if !written {
            state::write_whole(&path, wanted.as_bytes(), FILE_MODE, DIR_MODE)?;
        }
        let dir = self.config.state_dir.join(DIR);
        for (each, mode) in [(dir.as_path(), DIR_MODE), (path.as_path(), FILE_MODE)] {
            std::fs::set_permissions(each, std::fs::Permissions::from_mode(mode))
                .map_err(|err| format!("{}: {err}", each.display()))?;
        }
        Ok(())
    }

    /// Puts the configuration `before` back in place, whole, or removes the
    /// one there when there was none before.
    fn put_back(&self, before: Option<&str>) -> Result<(), String> {
        let path = self.config.configuration();
        match before {
            Some(text) => state::write_whole(&path, text.as_bytes(), FILE_MODE, DIR_MODE),
            None if path.exists() => {
                std::fs::remove_file(&path).map_err(|err| format!("{}: {err}", path.display()))
            }
            None => Ok(()),
        }
    }

    /// The id of the logger's current run, as QM's systemd names it, or
    /// none when it names none; what the call printed when it failed.
    fn invocation(&self) -> Result<Option<String>, String> {
        let ran = ask(
            &self.config.systemctl,
            &call::invocation(PMLOGGER),
            self.config.call_limit,
        );
        if !ran.succeeded() {
            return Err(ran.printed.trim().to_string());
        }
        let id = ran.stdout.trim();
        Ok((!id.is_empty()).then(|| id.to_string()))
    }

    /// Stops both units when either runs, and finds both stopped after it.
    /// The recording's files, and the configuration, stay where they are.
    fn off(&self) -> Switched {
        let mut running = false;
        for unit in [PMLOGGER, PMCD] {
            match self.unit(unit) {
                Unit::Active => running = true,
                Unit::Failed(_) | Unit::Not(_) => {}
                Unit::Unanswered(why) => return Switched::Stands(failure(STOP_FAILED, &why)),
            }
        }
        if !running {
            return Switched::Stands(Entry::inactive());
        }
        let asked = [call::stop(PMLOGGER), call::stop(PMCD)];
        if let Err(output) = self.change(&asked) {
            return Switched::Stands(failure(STOP_FAILED, &output));
        }
        for unit in [PMLOGGER, PMCD] {
            match self.unit(unit) {
                Unit::Active => {
                    let still = format!("{unit} is still active after its stop");
                    return Switched::Stands(failure(STOP_FAILED, &still));
                }
                Unit::Failed(_) | Unit::Not(_) => {}
                Unit::Unanswered(why) => return Switched::Stands(failure(STOP_FAILED, &why)),
            }
        }
        let interval = self.written().as_deref().and_then(interval_of);
        hostlink::log(
            "info",
            "metrics-stopped",
            json!({"interval_seconds": interval}),
        );
        Switched::Stands(Entry::inactive())
    }

    /// Looks at the logger after a start for `interval_seconds`: whether it
    /// is active and the configuration on disk is the one of that interval,
    /// and, after a restart that replaced the run whose id is `replacing`,
    /// whether systemd runs it anew: until systemd has taken the restart
    /// up, the run from before it is still active. It blocks on the calls
    /// it makes.
    fn look(&self, interval_seconds: u64, replacing: Option<&str>) -> Look {
        match self.unit(PMLOGGER) {
            Unit::Active
                if self.written().as_deref() != Some(configuration(interval_seconds).as_str()) =>
            {
                Look::Not(format!("{ACTIVE}, with another configuration"))
            }
            Unit::Active => match replacing.map(|before| (before, self.invocation())) {
                None => Look::Records,
                Some((_, Err(printed))) => Look::Failed(printed),
                Some((before, Ok(now))) if now.as_deref() == Some(before) => {
                    Look::Not(format!("{ACTIVE}, still the run from before its restart"))
                }
                Some((_, Ok(_))) => Look::Records,
            },
            Unit::Not(printed) => Look::Not(printed),
            Unit::Failed(printed) | Unit::Unanswered(printed) => Look::Failed(printed),
        }
    }

    /// Looks at the archives: deletes those past [`Config::max_age`], and
    /// the oldest while they take more than [`Config::max_bytes`] less
    /// [`ROOM_BYTES`] (see [`prune`]); then, when the collection is `Active`
    /// and the archive being written has reached [`ROLL_BYTES`], has the
    /// logger begin a new one, unless it was told to for that archive,
    /// `rolled`, already. It blocks on what it deletes and the call it
    /// makes. Whatever it deletes or fails to, the collection's entry stays
    /// as it is.
    ///
    /// When the collection is `Active` and, after the deletions, the file
    /// system of the archives has less than [`Config::min_free_bytes`]
    /// free, it stops `pmlogger.service` alone, and nothing else, instead of
    /// a new archive, and says so with the entry of a collection that failed
    /// with `storage-full`, which it logs as `metrics-failed`.
    fn look_at_archives(&self, rolled: Option<String>) -> Looked {
        let archives = match archives(&self.config.archive_dir) {
            Ok(archives) => prune(
                archives,
                self.config.max_age,
                self.config.max_bytes,
                SystemTime::now(),
            ),
            Err(why) => {
                hostlink::log("warn", "metrics-look-failed", json!({"reason": why}));
                // Looked at again, as a directory that holds archives.
                return Looked {
                    held: true,
                    rolled,
                    ..Looked::default()
                };
            }
        };
        let held = !archives.is_empty();
        let active = self.reports.borrow().entry.state == State::Active;
        if !active {
            return Looked {
                held,
                rolled,
                ..Looked::default()
            };
        }
        if let Some(why) = self.full() {
            // A stop that fails leaves the logger running: the collection is
            // still told failed for want of space, and the next desired
            // state, which finds the logger active, has the look after it
            // stop it again.
            let output = match self.change(&[call::stop(PMLOGGER)]) {
                Ok(()) => why,
                Err(output) => format!("{why}; {output}"),
            };
            return Looked {
                held,
                rolled,
                stopped: Some(failure(STORAGE_FULL, &output)),
            };
        }
        let Some(written) = archives.last() else {
            return Looked {
                held,
                rolled,
                ..Looked::default()
            };
        };
        if written.bytes < ROLL_BYTES || rolled.as_deref() == Some(&written.base) {
            return Looked {
                held,
                rolled,
                ..Looked::default()
            };
        }
        match self.change(&[roll()]) {
            Ok(()) => {
                hostlink::log(
                    "info",
                    "metrics-rolled",
                    json!({"archive": written.base, "bytes": written.bytes}),
                );
                Looked {
                    held,
                    rolled: Some(written.base.clone()),
                    ..Looked::default()
                }
            }
            Err(output) => {
                hostlink::log(
                    "warn",
                    "metrics-roll-failed",
                    json!({"archive": written.base, "output": output}),
                );
                Looked {
                    held,
                    rolled,
                    ..Looked::default()
                }
            }
        }
    }

    /// Tells the inventory that the collection stands as `entry` says for
    /// the desired state of `change`, when that is news.
    fn tell(&self, change: u64, entry: Entry) {
        let report = Report { change, entry };
        self.reports.send_if_modified(|told| {
            let news = *told != report;
            if news {
                *told = report;
            }
            news
        });
    }

    /// What QM's systemd says of `unit`.
    fn unit(&self, unit: &str) -> Unit {
        let ran = ask(
            &self.config.systemctl,
            &call::is_active(unit),
            self.config.call_limit,
        );
        let printed = ran.printed.trim().to_string();
        if ran.code.is_none() {
            return Unit::Unanswered(printed);
        }
        match ran.stdout.trim() {
            ACTIVE => Unit::Active,
            FAILED => Unit::Failed(printed),
            _ => Unit::Not(printed),
        }
    }

    /// Makes each of the calls `asked` of `systemctl`, in order, until one
    /// does not succeed: then it says which, with what it printed.
    fn change(&self, asked: &[Vec<String>]) -> Result<(), String> {
        for args in asked {
            let ran = execute(&self.config.systemctl, args, self.config.call_limit);
            if !ran.succeeded() {
                return Err(format!(
                    "systemctl {}: {}",
                    args.join(" "),
                    ran.printed.trim()
                ));
            }
        }
        Ok(())
    }

    /// The configuration on disk, if there is one.
    fn written(&self) -> Option<String> {
        std::fs::read_to_string(self.config.configuration()).ok()
    }
}

/// What a switch made of the collection.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Switched {
    /// The collection stands as the entry says.
    Stands(Entry),
    /// A start or a restart of the logger was asked for, and its outcome is
    /// open. A restart names the id of the run it replaces, as far as QM's
    /// systemd named one.
    Started { replacing: Option<String> },
}

/// A start of the logger whose outcome is open: the change of the latest
/// desired state it stands for, the interval it is to record at, the run a
/// restart replaces, when it is next looked at, and when the looks end.
struct Open {
    change: u64,
    interval_seconds: u64,
    replacing: Option<String>,
    next: Instant,
    until: Instant,
}

impl Open {
    /// Whether the start is the one `wanted` asks for: on, at its interval.
    fn for_setting(&self, wanted: Metrics) -> bool {
        wanted.enabled && wanted.interval_seconds == self.interval_seconds
    }
}

/// The entry of a start that failed as `output` says: `storage-full` while
/// the file system of the archives has too little free, as a start that
/// was not asked for then is, and `metrics-start-failed` otherwise.
fn start_failed(collector: &Collector, output: &str) -> Entry {
    match collector.full() {
        Some(why) => failure(STORAGE_FULL, &format!("{why}; {output}")),
        None => failure(START_FAILED, output),
    }
}

/// Logs that a switch or a look at the logger panicked, as `err` says, and
/// tells the inventory that the collection failed for the desired state of
/// `change`, for `reason`.
fn not_switched(collector: &Collector, change: u64, reason: &str, err: &tokio::task::JoinError) {
    let why = err.to_string();
    hostlink::log("error", "metrics-not-switched", json!({"reason": why}));
    collector.tell(change, failure(reason, &why));
}

/// What woke the collection.
enum Wake {
    /// A desired state was taken in, or is to be switched to again.
    TakenIn,
    /// A logger that was started is to be looked at.
    Look,
    /// The archives are to be looked at.
    Archives,
    /// Nothing that changes the collection.
    Nothing,
}

/// Switches the collection with `collector` for as long as the agent runs:
/// as the desired state the agent holds when it starts says, and again for
/// every desired state it takes in, the same one again included, since the
/// agent takes one in at every reconcile. While the agent holds none, as
/// before the first or after it discarded the one of an enrollment that
/// ended, the collection is off. The switch runs off the threads that
/// serve the broker; a desired state that arrives meanwhile is next, and of
/// several the latest only.
///
/// After each switch the collection's report tells where it stands for that
/// desired state's change, except while a start's outcome is open: then the
/// logger is looked at every [`Config::look_interval`], and the report
/// tells of the change once the logger records at the desired interval, or
/// that the start failed once it is `failed` or [`Config::start_limit`] has
/// passed since the start. A desired state taken in meanwhile with the same
/// setting has the logger looked at at once, and the report then tells of
/// that desired state's change, within the same limit; one with another
/// setting ends the looks and is switched to. A collection that failed is
/// switched again at the next desired state. A switch or a look that
/// panics is logged as `metrics-not-switched` and told as a start or a stop
/// that failed.
///
/// `host` is what the host agent tells: on an image whose QM was found
/// without the logger, the collection is switched again as soon as it
/// names another booted OS image.
///
/// Beside that, the archives are looked at, and those past the limits
/// deleted, when it starts and then every [`Config::archive_look`] while
/// the directory held an archive at the last look or the desired state
/// taken in last has `metrics` on; when neither, the next look is the one
/// [`Config::archive_look`] after a desired state turns `metrics` on. A
/// look that stops the logger for want of space tells the collection
/// failed with `storage-full` for the latest desired state, and ends the
/// looks of a start that is still open.
pub async fn run(
    collector: Collector,
    mut desired: watch::Receiver<Option<DesiredState>>,
    mut host: watch::Receiver<Reading>,
) {
    let (look_interval, start_limit, archive_look) = (
        collector.config.look_interval,
        collector.config.start_limit,
        collector.config.archive_look,
    );
    let mut booted = booted_of(&host.borrow_and_update());
    let mut open: Option<Open> = None;
    // The next look at the archives, the first at once, whether the
    // desired state taken in last has metrics on, and the archive the
    // logger was last told to end.
    let mut archive_next = Some(Instant::now());
    let mut metrics_on = false;
    let mut rolled: Option<String> = None;
    let mut wake = Wake::TakenIn;
    loop {
        match wake {
            Wake::TakenIn => {
                let (change, wanted) = desired
                    .borrow_and_update()
                    .as_ref()
                    .map_or((0, Metrics::default()), |desired| {
                        (desired.change, desired.metrics)
                    });
                metrics_on = wanted.enabled;
                if metrics_on && archive_next.is_none() {
                    archive_next = Instant::now().checked_add(archive_look);
                }
                if let Some(start) = open.as_mut().filter(|start| start.for_setting(wanted)) {
                    // The start this setting asked for is still open: it now
                    // stands for this change too, is looked at at once and
                    // keeps its limit, so that desired states that come more
                    // often than the limit do not hold the change back.
                    start.change = change;
                    start.next = Instant::now();
                } else {
                    let (switching, on) = (collector.clone(), booted.clone());
                    let switched = tokio::task::spawn_blocking(move || {
                        switching.switch(wanted, on.as_deref())
                    })
                    .await;
                    open = match switched {
                        Ok(Switched::Stands(entry)) => {
                            collector.tell(change, entry);
                            None
                        }
                        Ok(Switched::Started { replacing }) => {
                            let now = Instant::now();
                            Some(Open {
                                change,
                                interval_seconds: wanted.interval_seconds,
                                replacing,
                                next: now + look_interval,
                                until: now + start_limit,
                            })
                        }
                        Err(err) => {
                            // A switch that panicked is told as one that
                            // failed in its direction, so that the change is
                            // not held back until the next desired state.
                            let reason = if wanted.enabled {
                                START_FAILED
                            } else {
                                STOP_FAILED
                            };
                            not_switched(&collector, change, reason, &err);
                            None
                        }
                    };
                }
            }
            Wake::Look => {
                if let Some(start) = open.take() {
                    let looking = collector.clone();
                    let interval = start.interval_seconds;
                    let replacing = start.replacing.clone();
                    match tokio::task::spawn_blocking(move || {
                        looking.look(interval, replacing.as_deref())
                    })
                    .await
                    {
                        Ok(Look::Records) => collector.tell(start.change, Entry::active(interval)),
                        Ok(Look::Failed(printed)) => {
                            collector.tell(start.change, start_failed(&collector, &printed));
                        }
                        Ok(Look::Not(printed)) => {
                            let now = Instant::now();
                            if now < start.until {
                                open = Some(Open {
                                    next: now + look_interval,
                                    ..start
                                });
                            } else {
                                let seconds = start_limit.as_secs_f64();
                                let late = format!(
                                    "{PMLOGGER} not active {seconds} s after its start: {printed}"
                                );
                                collector.tell(start.change, start_failed(&collector, &late));
                            }
                        }
                        Err(err) => not_switched(&collector, start.change, START_FAILED, &err),
                    }
                }
            }
            Wake::Archives => {
                let looking = collector.clone();
                let before = rolled.clone();
                let held =
                    match tokio::task::spawn_blocking(move || looking.look_at_archives(before))
                        .await
                    {
                        Ok(looked) => {
                            rolled = looked.rolled;
                            if let Some(entry) = looked.stopped {
                                // A start still open is over: the logger
                                // was stopped. The entry tells of the
                                // latest desired state.
                                let change = open.take().map_or_else(
                                    || collector.reports.borrow().change,
                                    |start| start.change,
                                );
                                collector.tell(change, entry);
                            }
                            looked.held
                        }
                        Err(err) => {
                            let why = err.to_string();
                            hostlink::log("error", "metrics-look-failed", json!({"reason": why}));
                            true
                        }
                    };
                // A look interval longer than the clock holds is one look.
                archive_next = (held || metrics_on)
                    .then(|| Instant::now().checked_add(archive_look))
                    .flatten();
            }
            Wake::Nothing => {}
        }
        // What the host agent tells is taken in first: a desired state that
        // arrived with the booted image's digest is switched on that image,
        // not on none, after which the digest would count as another image
        // and QM be asked again whether it has the logger.
        wake = tokio::select! {
            biased;
            () = changed(&mut host) => {
                let now = booted_of(&host.borrow_and_update());
                let again = collector.unavailable(booted.as_deref())
                    && !collector.unavailable(now.as_deref());
                booted = now;
                if again { Wake::TakenIn } else { Wake::Nothing }
            }
            () = changed(&mut desired) => Wake::TakenIn,
            () = at(open.as_ref().map(|start| start.next)) => Wake::Look,
            () = at(archive_next) => Wake::Archives,
        };
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_configuration_names_every_metric_at_its_interval_and_the_interval_is_read_back() {
        for interval in [1, 5, 10] {
            let text = configuration(interval);
            assert!(text.contains(&format!("log mandatory on every {interval} sec {{\n")));
            for metric in RECORDED {
                assert!(text.contains(&format!("    {metric}\n")), "{metric}");
            }
            assert_eq!(interval_of(&text), Some(interval));
        }
        assert_eq!(interval_of("log mandatory on once { a }"), None);
        assert_eq!(interval_of(""), None);
    }

    #[test]
    fn names_the_archive_of_its_metadata_index_and_volumes_compressed_or_not_and_of_nothing_else() {
        for (name, base) in [
            ("20261213.10.00.meta", Some("20261213.10.00")),
            ("20261213.10.00.index", Some("20261213.10.00")),
            ("20261213.10.00.0", Some("20261213.10.00")),
            ("20261213.10.00.12", Some("20261213.10.00")),
            ("20261213.10.00-00.0", Some("20261213.10.00-00")),
            ("20261213.10.00.0.xz", Some("20261213.10.00")),
            ("20261213.10.00.meta.xz", Some("20261213.10.00")),
            ("20261213.10.00.1.gz", Some("20261213.10.00")),
            ("20261213.10.00.1.Z", Some("20261213.10.00")),
            ("pmlogger.log", None),
            ("pmlogger.log.prior", None),
            ("Latest", None),
            ("notes.txt", None),
            ("lock", None),
            (".0", None),
            ("20261213.10.00.", None),
            ("20261213.10.00.0a", None),
        ] {
            assert_eq!(base_of(name), base, "{name}");
        }
    }

    /// An archive of the base name `base`, last written at `newest`, of
    /// one file of `bytes` bytes in `dir`.
    fn archive_in(dir: &Path, base: &str, bytes: usize, newest: SystemTime) -> Archive {
        let file = dir.join(format!("{base}.0"));
        std::fs::write(&file, vec![0; bytes]).expect("a volume");
        Archive {
            base: base.into(),
            files: vec![file],
            bytes: bytes as u64,
            newest,
        }
    }

    /// Makes `dir` one whose entries cannot be removed, or can again.
    fn deletable(dir: &Path, can: bool) {
        let mode = if can { 0o755 } else { 0o555 };
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(mode)).expect("the mode");
    }

    /// Whether the tests run as root, who removes entries of any directory.
    fn root() -> bool {
        // SAFETY: geteuid has no preconditions and cannot fail.
        unsafe { libc::geteuid() == 0 }
    }

    #[test]
    fn keeps_the_archive_being_written_while_an_older_one_cannot_be_deleted() {
        if root() {
            return;
        }
        let dir = tempfile::tempdir().expect("a directory");
        let (stuck, free) = (dir.path().join("stuck"), dir.path().join("free"));
        for each in [&stuck, &free] {
            std::fs::create_dir(each).expect("a directory");
        }
        let now = SystemTime::now();
        let older = archive_in(&stuck, "a", 10, now - Duration::from_secs(60));
        let written = archive_in(&free, "b", 10, now);
        deletable(&stuck, false);

        // A mark of 1 byte: both are over it, and the older cannot go.
        let left = prune(
            vec![older, written],
            Duration::from_secs(3600),
            ROOM_BYTES + 1,
            now,
        );

        deletable(&stuck, true);
        assert!(
            free.join("b.0").exists(),
            "the archive being written is gone"
        );
        let names: Vec<&str> = left.iter().map(|archive| archive.base.as_str()).collect();
        assert_eq!(names, ["a", "b"]);
    }

    #[test]
    fn counts_an_archive_whose_empty_file_cannot_be_deleted_as_left() {
        if root() {
            return;
        }
        let dir = tempfile::tempdir().expect("a directory");
        let now = SystemTime::now();
        let old = archive_in(dir.path(), "a", 0, now - Duration::from_secs(60));
        deletable(dir.path(), false);

        let left = prune(vec![old], Duration::from_secs(10), MAX_BYTES, now);

        deletable(dir.path(), true);
        assert!(dir.path().join("a.0").exists());
        let names: Vec<&str> = left.iter().map(|archive| archive.base.as_str()).collect();
        assert_eq!(names, ["a"], "an archive still there is not left");
    }

    #[test]
    fn reads_the_free_space_of_the_nearest_directory_that_exists() {
        let dir = std::env::temp_dir();
        let free = free_bytes(&dir).expect("the free space of the temporary directory");
        assert!(free > 0);
        let missing = free_bytes(&dir.join("no/such/directory")).expect("the free space above it");
        assert!(missing > 0);
    }
}
