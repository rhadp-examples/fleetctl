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

use std::path::{Path, PathBuf};
use std::time::Duration;

use serde_json::json;
use tokio::sync::watch;

use crate::apps::{ask, call, execute};
use crate::desired::{DesiredState, Metrics};
use crate::inventory::changed;
use crate::state;

/// How long a call of `systemctl` for Performance Co-Pilot has, unless the
/// config says otherwise.
pub const CALL_LIMIT: Duration = Duration::from_secs(30);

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

/// Switches the collection as a desired state's metrics setting says.
#[derive(Clone, Debug)]
pub struct Collector {
    config: Config,
}

impl Collector {
    /// A collector with `config`.
    #[must_use]
    pub fn new(config: Config) -> Collector {
        Collector { config }
    }

    /// Brings the collection in line with `wanted`, and returns when what
    /// it asked QM's systemd for was asked: a start is not waited for. It
    /// blocks on the calls it makes.
    pub fn switch(&self, wanted: Metrics) {
        if wanted.enabled {
            self.on(wanted.interval_seconds);
        } else {
            self.off();
        }
    }

    /// Has the logger record at `interval_seconds`: writes the configuration
    /// when the one on disk is another, and starts both units, or restarts
    /// the logger alone when it runs.
    fn on(&self, interval_seconds: u64) {
        let wanted = configuration(interval_seconds);
        let running = self.active(PMLOGGER);
        let written = self.written().as_deref() == Some(wanted.as_str());
        if running && written {
            return;
        }
        if !written {
            let path = self.config.configuration();
            if let Err(reason) = state::write_whole(&path, wanted.as_bytes(), FILE_MODE, DIR_MODE) {
                // Nothing is started on a configuration that is not there:
                // the next desired state tries again.
                hostlink::log("warn", "metrics-failed", json!({"reason": reason}));
                return;
            }
        }
        let asked = if running {
            vec![call::restart_no_block(PMLOGGER)]
        } else {
            vec![call::start_no_block(PMCD), call::start_no_block(PMLOGGER)]
        };
        if self.change(&asked) {
            hostlink::log(
                "info",
                "metrics-started",
                json!({"interval_seconds": interval_seconds}),
            );
        }
    }

    /// Stops both units when either runs. The recording's files, and the
    /// configuration, stay where they are.
    fn off(&self) {
        if !self.active(PMLOGGER) && !self.active(PMCD) {
            return;
        }
        let asked = [call::stop(PMLOGGER), call::stop(PMCD)];
        if self.change(&asked) {
            let interval = self.written().as_deref().and_then(interval_of);
            hostlink::log(
                "info",
                "metrics-stopped",
                json!({"interval_seconds": interval}),
            );
        }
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

/// Switches the collection with `collector` for as long as the agent runs:
/// as the desired state the agent holds when it starts says, and again for
/// every desired state it takes in, the same one again included, since the
/// agent takes one in at every reconcile. While the agent holds none, as
/// before the first or after it discarded the one of an enrollment that
/// ended, the collection is off. The switch runs off the threads that
/// serve the broker; a desired state that arrives meanwhile is next, and of
/// several the latest only.
pub async fn run(collector: Collector, mut desired: watch::Receiver<Option<DesiredState>>) {
    loop {
        let wanted = desired
            .borrow_and_update()
            .as_ref()
            .map_or_else(Metrics::default, |desired| desired.metrics);
        let switching = collector.clone();
        if let Err(err) = tokio::task::spawn_blocking(move || switching.switch(wanted)).await {
            hostlink::log(
                "error",
                "metrics-not-switched",
                json!({"reason": err.to_string()}),
            );
        }
        changed(&mut desired).await;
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
