//! What the tests of the app reconciler share: QM as one test has it, a
//! state directory and a units directory with stand-ins for `podman` and
//! `systemctl` and a reconciler on them, and how the tests name images,
//! revisions and the stand-ins' calls.

// Each test program uses the part of this it needs.
#![allow(dead_code)]

use std::path::PathBuf;
use std::thread;
use std::time::Duration;

use qm_agent::approval;
use qm_agent::apps::{Config, Entry, Reconciler};
use qm_agent::desired::DesiredState;
use testkit::StandIns;

/// The config file of the demo workload, as the app reads it.
pub const CONFIG_PATH: &str = "/etc/ticker/config.toml";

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
    format!("quay.io/ns/{name}@{}", sha256(letter))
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
