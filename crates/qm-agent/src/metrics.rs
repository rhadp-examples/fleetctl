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

use std::path::{Path, PathBuf};
use std::time::Duration;

use serde::Serialize;
use serde_json::json;
use tokio::sync::watch;
use tokio::time::Instant;

use crate::apps::{ask, call, execute};
use crate::desired::{DesiredState, Metrics};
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

/// What `systemctl is-active` prints for a unit that runs.
const ACTIVE: &str = "active";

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
}

impl Collector {
    /// A collector with `config`.
    #[must_use]
    pub fn new(config: Config) -> Collector {
        Collector {
            config,
            reports: watch::Sender::new(Report::default()),
        }
    }

    /// Where the collection's report is read as it changes.
    #[must_use]
    pub fn reports(&self) -> watch::Receiver<Report> {
        self.reports.subscribe()
    }

    /// Brings the collection in line with `wanted`, returns when what it
    /// asked QM's systemd for was asked, as a start is not waited for, and
    /// says what came of it. It blocks on the calls it makes.
    pub fn switch(&self, wanted: Metrics) -> Switched {
        if wanted.enabled {
            self.on(wanted.interval_seconds)
        } else {
            self.off()
        }
    }

    /// Has the logger record at `interval_seconds`: writes the configuration
    /// when the one on disk is another, and starts both units, or restarts
    /// the logger alone when it runs.
    fn on(&self, interval_seconds: u64) -> Switched {
        let wanted = configuration(interval_seconds);
        let running = self.active(PMLOGGER);
        let written = self.written().as_deref() == Some(wanted.as_str());
        if running && written {
            return Switched::Stands(Entry::active(interval_seconds));
        }
        if !written {
            let path = self.config.configuration();
            if let Err(reason) = state::write_whole(&path, wanted.as_bytes(), FILE_MODE, DIR_MODE) {
                // Nothing is started on a configuration that is not there:
                // the next desired state tries again.
                hostlink::log("warn", "metrics-failed", json!({"reason": reason}));
                return Switched::Untold;
            }
        }
        let asked = if running {
            vec![call::restart_no_block(PMLOGGER)]
        } else {
            vec![call::start_no_block(PMCD), call::start_no_block(PMLOGGER)]
        };
        if !self.change(&asked) {
            return Switched::Untold;
        }
        hostlink::log(
            "info",
            "metrics-started",
            json!({"interval_seconds": interval_seconds}),
        );
        Switched::Started
    }

    /// Stops both units when either runs. The recording's files, and the
    /// configuration, stay where they are.
    fn off(&self) -> Switched {
        if !self.active(PMLOGGER) && !self.active(PMCD) {
            return Switched::Stands(Entry::inactive());
        }
        let asked = [call::stop(PMLOGGER), call::stop(PMCD)];
        if !self.change(&asked) {
            return Switched::Untold;
        }
        let interval = self.written().as_deref().and_then(interval_of);
        hostlink::log(
            "info",
            "metrics-stopped",
            json!({"interval_seconds": interval}),
        );
        Switched::Stands(Entry::inactive())
    }

    /// Whether the logger records at `interval_seconds`: it is active, and
    /// the configuration on disk is the one of that interval. It blocks on
    /// the call it makes.
    #[must_use]
    pub fn records_at(&self, interval_seconds: u64) -> bool {
        self.active(PMLOGGER)
            && self.written().as_deref() == Some(configuration(interval_seconds).as_str())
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

    /// Whether QM's systemd says `unit` is active.
    fn active(&self, unit: &str) -> bool {
        let ran = ask(
            &self.config.systemctl,
            &call::is_active(unit),
            self.config.call_limit,
        );
        ran.stdout.trim() == ACTIVE
    }

    /// Makes each of the calls `asked` of `systemctl`, in order, and says
    /// whether every one succeeded. One that fails is logged.
    fn change(&self, asked: &[Vec<String>]) -> bool {
        let mut succeeded = true;
        for args in asked {
            let ran = execute(&self.config.systemctl, args, self.config.call_limit);
            succeeded &= ran.succeeded();
        }
        succeeded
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
    /// A step of the switch did not succeed: where the collection stands is
    /// not told.
    Untold,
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
/// tells of the change once the logger records at the desired interval.
/// The looks end then, when [`Config::start_limit`] has passed since the
/// start, or when the next desired state is taken in.
pub async fn run(collector: Collector, mut desired: watch::Receiver<Option<DesiredState>>) {
    let (look_interval, start_limit) =
        (collector.config.look_interval, collector.config.start_limit);
    let mut open: Option<Open> = None;
    let mut taken_in = true;
    loop {
        if taken_in {
            let (change, wanted) = desired
                .borrow_and_update()
                .as_ref()
                .map_or((0, Metrics::default()), |desired| {
                    (desired.change, desired.metrics)
                });
            let switching = collector.clone();
            open = match tokio::task::spawn_blocking(move || switching.switch(wanted)).await {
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
                Ok(Switched::Untold) => None,
                Err(err) => {
                    hostlink::log(
                        "error",
                        "metrics-not-switched",
                        json!({"reason": err.to_string()}),
                    );
                    None
                }
            };
        } else if let Some(start) = open.take() {
            let looking = collector.clone();
            let interval = start.interval_seconds;
            match tokio::task::spawn_blocking(move || looking.records_at(interval)).await {
                Ok(true) => collector.tell(start.change, Entry::active(interval)),
                Ok(false) => {
                    let now = Instant::now();
                    if now < start.until {
                        open = Some(Open {
                            next: now + look_interval,
                            ..start
                        });
                    }
                }
                Err(err) => hostlink::log(
                    "error",
                    "metrics-not-switched",
                    json!({"reason": err.to_string()}),
                ),
            }
        }
        taken_in = tokio::select! {
            () = changed(&mut desired) => true,
            () = at(open.as_ref().map(|start| start.next)) => false,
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
