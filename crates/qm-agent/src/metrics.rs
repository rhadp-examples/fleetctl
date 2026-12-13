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
//!
//! A collection that cannot be switched is `Failed`, and the event
//! `metrics-failed` is logged with the reason and what went wrong:
//! `metrics-start-failed` when the configuration cannot be written, a start
//! exits non-zero, or the logger is `failed` or still not active at the
//! start limit; `metrics-stop-failed` when a stop exits non-zero or a unit
//! is still active after it; `metrics-unavailable` when QM's systemd has no
//! `pmlogger.service` loaded. A call that has not ended after
//! [`Config::call_limit`] is killed and fails the step it was made for. A
//! start or stop that failed is tried again at the next desired state; a
//! QM without the logger is not asked anything of Performance Co-Pilot
//! again until the host agent names another booted OS image.

use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::time::Duration;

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

/// What `systemctl is-active` prints for a unit that runs, and for one
/// whose start failed.
const ACTIVE: &str = "active";
const FAILED: &str = "failed";

/// What `systemctl show --property=LoadState` prints for a unit systemd
/// has.
const LOADED: &str = "loaded";

/// The reasons of a collection that is `Failed`: its start, or the stop,
/// failed, or QM has no Performance Co-Pilot.
const START_FAILED: &str = "metrics-start-failed";
const STOP_FAILED: &str = "metrics-stop-failed";
const UNAVAILABLE: &str = "metrics-unavailable";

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

    /// Has the logger record at `interval_seconds`: writes the configuration
    /// when the one on disk is another, and starts both units, or restarts
    /// the logger alone when it runs. Before a start on a booted OS image
    /// it has not asked on, it asks whether QM's systemd has the logger.
    fn on(&self, interval_seconds: u64, booted: Option<&str>) -> Switched {
        let wanted = configuration(interval_seconds);
        let running = match self.unit(PMLOGGER) {
            Unit::Active => true,
            Unit::Failed(_) | Unit::Not(_) => false,
            Unit::Unanswered(why) => return Switched::Stands(failure(START_FAILED, &why)),
        };
        let written = self.written().as_deref() == Some(wanted.as_str());
        if running && written {
            return Switched::Stands(Entry::active(interval_seconds));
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
        if !written {
            let path = self.config.configuration();
            if let Err(why) = state::write_whole(&path, wanted.as_bytes(), FILE_MODE, DIR_MODE) {
                // Nothing is started on a configuration that is not there.
                return Switched::Stands(failure(START_FAILED, &why));
            }
        }
        let asked = if running {
            vec![call::restart_no_block(PMLOGGER)]
        } else {
            vec![call::start_no_block(PMCD), call::start_no_block(PMLOGGER)]
        };
        if let Err(output) = self.change(&asked) {
            return Switched::Stands(failure(START_FAILED, &output));
        }
        hostlink::log(
            "info",
            "metrics-started",
            json!({"interval_seconds": interval_seconds}),
        );
        Switched::Started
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
    /// is active and the configuration on disk is the one of that
    /// interval. It blocks on the call it makes.
    fn look(&self, interval_seconds: u64) -> Look {
        match self.unit(PMLOGGER) {
            Unit::Active
                if self.written().as_deref() == Some(configuration(interval_seconds).as_str()) =>
            {
                Look::Records
            }
            Unit::Active => Look::Not(format!("{ACTIVE}, with another configuration")),
            Unit::Not(printed) => Look::Not(printed),
            Unit::Failed(printed) | Unit::Unanswered(printed) => Look::Failed(printed),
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
    /// open.
    Started,
}

/// A start of the logger whose outcome is open: the change of the desired
/// state it was asked for, the interval it is to record at, when it is next
/// looked at, and when the looks end.
struct Open {
    change: u64,
    interval_seconds: u64,
    next: Instant,
    until: Instant,
}

/// What woke the collection.
enum Wake {
    /// A desired state was taken in, or is to be switched to again.
    TakenIn,
    /// A logger that was started is to be looked at.
    Look,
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
/// passed since the start. The looks also end when the next desired state
/// is taken in. A collection that failed is switched again at the next.
///
/// `host` is what the host agent tells: on an image whose QM was found
/// without the logger, the collection is switched again as soon as it
/// names another booted OS image.
pub async fn run(
    collector: Collector,
    mut desired: watch::Receiver<Option<DesiredState>>,
    mut host: watch::Receiver<Reading>,
) {
    let (look_interval, start_limit) =
        (collector.config.look_interval, collector.config.start_limit);
    let mut booted = booted_of(&host.borrow_and_update());
    let mut open: Option<Open> = None;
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
                let (switching, on) = (collector.clone(), booted.clone());
                let switched =
                    tokio::task::spawn_blocking(move || switching.switch(wanted, on.as_deref()))
                        .await;
                open = match switched {
                    Ok(Switched::Stands(entry)) => {
                        collector.tell(change, entry);
                        None
                    }
                    Ok(Switched::Started) => {
                        let now = Instant::now();
                        Some(Open {
                            change,
                            interval_seconds: wanted.interval_seconds,
                            next: now + look_interval,
                            until: now + start_limit,
                        })
                    }
                    Err(err) => {
                        hostlink::log(
                            "error",
                            "metrics-not-switched",
                            json!({"reason": err.to_string()}),
                        );
                        None
                    }
                };
            }
            Wake::Look => {
                if let Some(start) = open.take() {
                    let looking = collector.clone();
                    let interval = start.interval_seconds;
                    match tokio::task::spawn_blocking(move || looking.look(interval)).await {
                        Ok(Look::Records) => collector.tell(start.change, Entry::active(interval)),
                        Ok(Look::Failed(printed)) => {
                            collector.tell(start.change, failure(START_FAILED, &printed));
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
                                collector.tell(start.change, failure(START_FAILED, &late));
                            }
                        }
                        Err(err) => hostlink::log(
                            "error",
                            "metrics-not-switched",
                            json!({"reason": err.to_string()}),
                        ),
                    }
                }
            }
            Wake::Nothing => {}
        }
        wake = tokio::select! {
            () = changed(&mut desired) => Wake::TakenIn,
            () = at(open.as_ref().map(|start| start.next)) => Wake::Look,
            () = changed(&mut host) => {
                let now = booted_of(&host.borrow_and_update());
                let again = collector.unavailable(booted.as_deref())
                    && !collector.unavailable(now.as_deref());
                booted = now;
                if again { Wake::TakenIn } else { Wake::Nothing }
            }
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
}
