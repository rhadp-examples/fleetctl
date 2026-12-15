//! What the tests of the agent share: QM as one test of the app reconciler
//! has it, a state directory and a units directory with stand-ins for
//! `podman` and `systemctl` and a reconciler on them; the agent's loops on
//! a device, without its way into the fleet; and how the tests name
//! images, revisions, the stand-ins' calls and an app's update, and keep a
//! desired state.

// Each test program uses the part of this it needs.
#![allow(dead_code)]

use std::path::PathBuf;
use std::sync::Arc;
use std::thread;
use std::time::Duration;

use app_agent::approval;
use app_agent::apps::{self, Config, Entry, Observer, Reconciler};
use app_agent::desired::DesiredState;
use app_agent::host::{self, Reading};
use app_agent::{features, inventory, metrics, os};
use serde_json::Value;
use testkit::{Device, StandIns};
use tokio::sync::{oneshot, watch};
use tokio::task::JoinHandle;

/// The config file of the demo workload, as the app reads it.
pub const CONFIG_PATH: &str = "/etc/ticker/config.toml";

/// The app the tests of the agent's loops change.
pub const EXTRA: &str = "ticker-extra";

/// The version of the OS image the device has booted.
pub const BOOTED: &str = "2.0";

/// QM as one test has it: the agent's state directory, the units directory,
/// the stand-ins, and a reconciler on them.
pub struct Qm {
    pub dir: tempfile::TempDir,
    pub stand_ins: StandIns,
    pub config: Config,
    pub reconciler: Reconciler,
}

impl Qm {
    /// A QM without any app the agent brought, whose reconciler waits
    /// `pull_retry` before it pulls an image again.
    pub fn new(pull_retry: Duration) -> Qm {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(&dir.path().join("bin"));
        let mut config = Config::new(&dir.path().join("state"), &dir.path().join("units"));
        config.programs.podman = stand_ins.program("podman");
        config.programs.systemctl = stand_ins.program("systemctl");
        config.pull_retry = pull_retry;
        config.health_timeout = Duration::from_secs(2);
        std::fs::create_dir_all(&config.units_dir).expect("the units directory");
        Qm {
            dir,
            stand_ins,
            reconciler: Reconciler::new(config.clone()),
            config,
        }
    }

    /// A QM whose reconciler gives an activated revision `health_timeout`
    /// to be running and healthy.
    pub fn patient(health_timeout: Duration) -> Qm {
        Qm::configured(|config| config.health_timeout = health_timeout)
    }

    /// A QM whose failed pulls cost a test no time, with a reconciler on
    /// the config that `change` has changed.
    pub fn configured(change: impl FnOnce(&mut Config)) -> Qm {
        let mut qm = Qm::quick();
        change(&mut qm.config);
        qm.restart();
        qm
    }

    /// Has a new reconciler go on with the directories, as an agent that
    /// started again does.
    pub fn restart(&mut self) {
        self.reconciler = Reconciler::new(self.config.clone());
    }

    /// A QM whose failed pulls cost a test no time.
    pub fn quick() -> Qm {
        Qm::new(Duration::from_millis(20))
    }

    /// Reconciles on a device that has booted [`BOOTED`].
    pub fn reconcile(&mut self, desired: &DesiredState) -> Vec<Entry> {
        self.reconciler
            .reconcile(desired, Some(BOOTED), &|| approval::Device::Unavailable)
    }

    /// Reconciles, and runs `check` while the stand-ins answer the first
    /// call that begins with `call`, which this gives a delay for it.
    pub fn reconcile_and_check_during(
        &mut self,
        desired: &DesiredState,
        call: &str,
        check: impl FnOnce(&StandIns),
    ) -> Vec<Entry> {
        self.reconcile_and_check_during_the(1, desired, call, check)
    }

    /// Reconciles, and runs `check` while the stand-ins answer call number
    /// `nth` of those that begin with `call`, which this gives a delay for
    /// it.
    pub fn reconcile_and_check_during_the(
        &mut self,
        nth: usize,
        desired: &DesiredState,
        call: &str,
        check: impl FnOnce(&StandIns),
    ) -> Vec<Entry> {
        self.stand_ins
            .answer_after(call, Duration::from_millis(500), 0, "");
        let stand_ins = self.stand_ins.clone();
        let reconciler = &mut self.reconciler;
        thread::scope(|scope| {
            let run = scope.spawn(move || {
                reconciler.reconcile(desired, Some(BOOTED), &|| approval::Device::Unavailable)
            });
            loop {
                let made = calls_of(&stand_ins, call).len();
                if made >= nth {
                    check(&stand_ins);
                    break;
                }
                assert!(
                    !run.is_finished(),
                    "the reconcile ended with {made} of {nth} {call:?}"
                );
                thread::sleep(Duration::from_millis(5));
            }
            run.join().expect("the reconcile")
        })
    }

    /// The unit of the app `name` in the units directory.
    pub fn unit(&self, name: &str) -> PathBuf {
        self.dir.path().join(format!("units/{name}.container"))
    }

    /// The drop-in the agent writes for the unit of the app `name`.
    pub fn drop_in(&self, name: &str) -> PathBuf {
        self.dir
            .path()
            .join(format!("units/{name}.container.d/10-fleet.conf"))
    }

    /// Where the app `name` is shown its config file `path` from.
    pub fn config_file(&self, name: &str, path: &str) -> PathBuf {
        self.dir.path().join(format!(
            "state/apps/{name}/config/{}",
            path.trim_start_matches('/')
        ))
    }

    /// The content of each kept revision's file `path` of the app `name`,
    /// sorted.
    pub fn kept_configs(&self, name: &str, path: &str) -> Vec<String> {
        let revisions = self.dir.path().join(format!("state/apps/{name}/revisions"));
        let mut kept: Vec<String> = std::fs::read_dir(&revisions)
            .unwrap_or_else(|err| panic!("{}: {err}", revisions.display()))
            .map(|revision| {
                let file = revision
                    .expect("an entry")
                    .path()
                    .join(path.trim_start_matches('/'));
                read(&file)
            })
            .collect();
        kept.sort();
        kept
    }

    /// The directory the agent keeps what it knows of the app `name` in.
    pub fn app_dir(&self, name: &str) -> PathBuf {
        self.dir.path().join(format!("state/apps/{name}"))
    }

    /// The calls of the stand-ins so far that begin with `call`.
    pub fn calls(&self, call: &str) -> Vec<String> {
        calls_of(&self.stand_ins, call)
    }

    /// The calls so far that change what runs: those of `systemctl` that
    /// ask nothing, and a signal `podman` sends a container.
    pub fn changes(&self) -> Vec<String> {
        self.stand_ins
            .calls()
            .into_iter()
            .filter(|made| {
                made.starts_with("podman kill ")
                    || made.starts_with("systemctl ") && !made.contains(" is-active ")
            })
            .collect()
    }
}

/// The calls of `stand_ins` so far that begin with `call`.
pub fn calls_of(stand_ins: &StandIns, call: &str) -> Vec<String> {
    stand_ins
        .calls()
        .into_iter()
        .filter(|made| made.starts_with(call))
        .collect()
}

pub fn read(path: &std::path::Path) -> String {
    std::fs::read_to_string(path).unwrap_or_else(|err| panic!("{}: {err}", path.display()))
}

/// An image by the digest of the one letter `letter`.
pub fn image(name: &str, letter: char) -> String {
    format!("ghcr.io/ns/{name}@{}", sha256(letter))
}

/// A SHA-256 of the one letter `letter`, as the fleet service names a
/// revision and a registry an image.
pub fn sha256(letter: char) -> String {
    format!("sha256:{}", letter.to_string().repeat(64))
}

/// The digest the tests give the config files of the revision `letter`.
pub fn config_digest(letter: char) -> String {
    format!("sha256:{}0", letter.to_string().repeat(63))
}

/// What `podman` is asked for the health of the app `name` with.
pub fn health_check(name: &str) -> String {
    format!("podman healthcheck run {name}")
}

/// The index of the first call that begins with `call`.
pub fn first(calls: &[String], call: &str) -> Option<usize> {
    calls.iter().position(|made| made.starts_with(call))
}

/// What the inventory says of the update of [`EXTRA`].
pub fn update(inventory: &Value) -> &Value {
    inventory["apps"]
        .as_array()
        .and_then(|apps| apps.iter().find(|app| app["name"] == EXTRA))
        .map_or(&Value::Null, |app| &app["update"])
}

/// Writes `kept` as the desired state the agent of `device` kept.
pub fn keep(device: &Device, kept: &Value) {
    std::fs::create_dir_all(device.state_dir()).expect("the state directory");
    std::fs::write(device.state_dir().join("desired.json"), kept.to_string())
        .expect("the kept desired state");
}

/// The agent without its way into the fleet: its rounds with the host agent
/// of a device, which drive the OS image, its app reconciler and its
/// collection of metrics, all on the desired state the test hands them.
pub struct Agent {
    pub wanted: watch::Sender<Option<DesiredState>>,
    pub reading: watch::Receiver<Reading>,
    pub apps: watch::Receiver<apps::Report>,
    pub os: watch::Receiver<os::Report>,
    pub collection: watch::Receiver<metrics::Report>,
    pub observer: Observer,
    pub stand_ins: StandIns,
    tasks: Vec<JoinHandle<()>>,
}

impl Drop for Agent {
    fn drop(&mut self) {
        for task in &self.tasks {
            task.abort();
        }
    }
}

impl Agent {
    /// Starts the agent's loops on `device`, with a second between two
    /// rounds with the host agent, before the next try to reach a silent
    /// host agent, and between two looks at a logger that was started.
    pub fn start(device: &Device) -> Agent {
        Agent::starting(device, |_| {})
    }

    /// As [`Agent::start`], with the collection's config as `config` leaves
    /// it.
    pub fn starting(device: &Device, config: impl FnOnce(&mut metrics::Config)) -> Agent {
        let args: Vec<String> = [
            "--poll-interval-seconds",
            "1",
            "--answer-limit-seconds",
            "1",
            "--ask-again-seconds",
            "1",
            "--health-timeout-seconds",
            "2",
            "--pull-retry-seconds",
            "1",
            "--state-dir",
            device.state_dir().to_str().expect("a path"),
            "--units-dir",
            device.units_dir().to_str().expect("a path"),
        ]
        .iter()
        .map(ToString::to_string)
        .collect();
        let options = app_agent::parse_args(&args).expect("the agent's options");
        let mut apps_config = Config::new(&options.state_dir, &options.units_dir);
        apps_config.programs.podman = device.stand_ins().program("podman");
        apps_config.programs.systemctl = device.stand_ins().program("systemctl");
        apps_config.health_timeout = options.health_timeout;
        apps_config.pull_retry = options.pull_retry;
        let observer = Observer::new(apps_config.clone());
        let reconciler = Reconciler::new(apps_config);
        let mut collecting = metrics::Config::new(&options.state_dir);
        collecting.systemctl = device.stand_ins().program("systemctl");
        collecting.look_interval = Duration::from_secs(1);
        collecting.archive_dir = device.archive_dir();
        config(&mut collecting);
        let collector = metrics::Collector::new(collecting);
        let collection = collector.reports();
        let driver = os::Driver::new();
        let (wanted, desired) = watch::channel(None);
        let (kept, reading) = watch::channel(Reading::unreachable());
        let (apps, os) = (reconciler.reports(), driver.reports());
        let qm = host::Qm {
            driver,
            desired: desired.clone(),
            apps: apps.clone(),
            observer: observer.clone(),
            told_apps: watch::Sender::new(Vec::new()),
        };
        let socket = device.socket();
        let rounds = tokio::spawn(async move {
            // Nobody enrolls the device: the first status goes nowhere.
            let (told, _status) = oneshot::channel();
            host::run(&socket, &options, told, &kept, qm).await;
        });
        // Nothing here asks the fleet service for a feature.
        let fleet = features::Link::new(Arc::new(features::NoFleet));
        let reconciling = tokio::spawn(apps::run(
            reconciler,
            desired.clone(),
            reading.clone(),
            fleet,
        ));
        let collecting = tokio::spawn(metrics::run(collector, desired, reading.clone()));
        Agent {
            wanted,
            reading,
            apps,
            os,
            collection,
            observer,
            stand_ins: device.stand_ins().clone(),
            tasks: vec![rounds, reconciling, collecting],
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    pub fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// What the agent's inventory says of the desired state it took in when
    /// it lists `apps`, `os` and `collection`, as the agent's inventory
    /// works it out.
    pub fn desired(
        &self,
        apps: &apps::Report,
        os: &os::Report,
        collection: &metrics::Report,
    ) -> inventory::Desired {
        let taken =
            self.wanted
                .borrow()
                .as_ref()
                .map_or_else(inventory::Desired::default, |desired| inventory::Desired {
                    change: desired.change,
                    update_mode: desired.update_mode.name().into(),
                    invalid: false,
                });
        taken.reached_by(apps, os, collection)
    }
}
