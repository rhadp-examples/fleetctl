//! How the agent switches the collection of resource metrics in QM: it
//! writes Performance Co-Pilot's logger configuration into its state
//! directory and starts, restarts and stops `pmcd.service` and
//! `pmlogger.service` with QM's `systemctl`, here a stand-in. The tests hand
//! the agent its desired state where the fleet service's answer would; each
//! one they hand it is a reconcile, as each answer of the fleet service is.
//! What the inventory says of the collection is read as the agent makes it,
//! from what the collection reports.

use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime};

use qm_agent::apps::{self, Listed, Observer, Reconciler};
use qm_agent::desired::{self, DesiredState};
use qm_agent::host::{self, Reading};
use qm_agent::{features, inventory, metrics, os};
use serde_json::{json, Value};
use testkit::{demo_a_device, digest, event, Device, Program, StandIns, DID};
use tokio::sync::{oneshot, watch};
use tokio::task::JoinHandle;

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(20);

/// How long the agent may take to switch the collection.
const SOON: Duration = Duration::from_secs(10);

/// The two units of Performance Co-Pilot the agent switches.
const PMCD: &str = "pmcd.service";
const PMLOGGER: &str = "pmlogger.service";

/// The metrics the configuration names: of QM as a whole, its control
/// group's CPU, memory and I/O and the network interfaces it sees, and of
/// every control group in QM its CPU and memory.
const METRICS: [&str; 7] = [
    "cgroup.cpu.stat",
    "cgroup.memory.current",
    "cgroup.io.stat.rbytes",
    "cgroup.io.stat.wbytes",
    "network.interface.in.bytes",
    "network.interface.out.bytes",
    "cgroup.cpu.stat.usage",
];

/// The app the test of the update mode `safe` runs.
const EXTRA: &str = "ticker-extra";

/// The config file of the demo workload, as the app reads it.
const CONFIG_PATH: &str = "/etc/ticker/config.toml";

/// The fleet service's answer to a device that asks for its desired state,
/// with this metrics setting, or without the key for none.
fn answer(change: u64, update_mode: &str, apps: &[Value], metrics: Option<(bool, u64)>) -> Value {
    let mut answer = json!({
        "change": change,
        "release": "r",
        "update_mode": update_mode,
        "os_image": null,
        "apps": apps,
    });
    if let Some((enabled, interval)) = metrics {
        answer["metrics"] = json!({"enabled": enabled, "interval_seconds": interval});
    }
    answer
}

/// A desired state as the agent takes one in, of an [`answer`].
fn desired(
    change: u64,
    update_mode: &str,
    apps: &[Value],
    metrics: Option<(bool, u64)>,
) -> DesiredState {
    let answer = answer(change, update_mode, apps, metrics);
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

/// A desired state without apps whose metrics are on at `interval`.
fn on(change: u64, interval: u64) -> DesiredState {
    desired(change, "automatic", &[], Some((true, interval)))
}

/// A desired state without apps whose metrics are off.
fn off(change: u64) -> DesiredState {
    desired(change, "automatic", &[], Some((false, 10)))
}

/// Where the agent writes the logger's configuration below its state
/// directory `state_dir`.
fn configuration(state_dir: &Path) -> PathBuf {
    state_dir.join("metrics/pmlogger.config")
}

/// The calls of `calls` that ask `systemctl` to `verb` the unit `unit`,
/// whatever options they carry.
fn asked<'a>(calls: &'a [String], verb: &str, unit: &str) -> Vec<&'a String> {
    calls
        .iter()
        .filter(|call| {
            let words: Vec<&str> = call.split(' ').collect();
            words.first() == Some(&"systemctl")
                && words.get(1) == Some(&verb)
                && words.last() == Some(&unit)
        })
        .collect()
}

/// Whether `call` asks `systemctl` whether a unit of Performance Co-Pilot is
/// active.
fn asks_whether_active(call: &str) -> bool {
    call == format!("systemctl is-active {PMCD}")
        || call == format!("systemctl is-active {PMLOGGER}")
}

/// Has the stand-ins call a unit of Performance Co-Pilot active, or not.
fn set_active(stand_ins: &StandIns, active: bool) {
    for unit in [PMCD, PMLOGGER] {
        let call = format!("systemctl is-active {unit}");
        if active {
            stand_ins.answer(&call, 0, "active");
        } else {
            stand_ins.answer(&call, 3, "inactive");
        }
    }
}

/// Asserts that `text`, a logger configuration, logs every metric of
/// [`METRICS`] every `interval` seconds, and nothing at another interval.
fn assert_logs_every(text: &str, interval: u64) {
    let every = format!("every {interval} sec");
    assert!(text.contains(&every), "no {every:?} in {text:?}");
    assert_eq!(
        text.matches("every ").count(),
        text.matches(&every).count(),
        "another interval in {text:?}"
    );
    let named: Vec<&str> = text.lines().map(str::trim).collect();
    for metric in METRICS {
        assert!(named.contains(&metric), "no {metric} in {text:?}");
    }
}

/// Lines a stand-in for `systemctl` runs before it answers from its table:
/// a started unit of Performance Co-Pilot is inactive for 3 s and active
/// after them, as one whose start takes that long, and a stopped one is
/// inactive. Its calls are recorded as any other.
const ACTIVE_3_S_AFTER_A_START: &str = r#"dir=$(dirname "$0")
for unit in pmcd.service pmlogger.service; do
    case "$*" in
    "start --no-block $unit" | "restart --no-block $unit") date +%s >"$dir/.started-$unit" ;;
    "stop $unit") rm -f "$dir/.started-$unit" ;;
    "is-active $unit")
        printf '%s\n' "systemctl $*" >>"$dir/.calls"
        if [ -f "$dir/.started-$unit" ] && [ $(($(date +%s) - $(cat "$dir/.started-$unit"))) -ge 3 ]; then
            echo active
            exit 0
        fi
        echo inactive
        exit 3
        ;;
    esac
done
"#;

/// Lines a stand-in for `systemctl` runs before it answers from its table:
/// `is-active pmlogger.service` prints `activating` the first two times and
/// `active` from the third on.
const ACTIVE_FROM_THE_THIRD_LOOK: &str = r#"if [ "$*" = "is-active pmlogger.service" ]; then
    dir=$(dirname "$0")
    printf '%s\n' "systemctl $*" >>"$dir/.calls"
    looks=$(($(cat "$dir/.looks" 2>/dev/null || echo 0) + 1))
    echo "$looks" >"$dir/.looks"
    if [ "$looks" -ge 3 ]; then
        echo active
        exit 0
    fi
    echo activating
    exit 3
fi
"#;

/// Has the stand-in for `systemctl` of `stand_ins` run `lines` before it
/// answers from its table.
fn systemctl_runs_first(stand_ins: &StandIns, lines: &str) {
    let path = stand_ins.program("systemctl");
    let script = std::fs::read_to_string(&path).expect("the stand-in");
    let (shebang, rest) = script.split_once('\n').expect("a script");
    let new = path.with_extension("new");
    std::fs::write(&new, format!("{shebang}\n{lines}{rest}")).expect("the stand-in");
    std::fs::set_permissions(&new, std::fs::Permissions::from_mode(0o755))
        .expect("a stand-in that can be run");
    std::fs::rename(&new, &path).expect("the stand-in in its place");
}

/// The inventory as the agent makes it of the collection's `report`, without
/// the time, on a device that took in the desired state of the change
/// `taken` and whose apps and OS image are worked out for it.
fn inventory_of(taken: u64, report: &metrics::Report) -> Value {
    let desired = inventory::Desired {
        change: taken,
        ..inventory::Desired::default()
    }
    .reached(report.change);
    inventory::content(
        DID,
        &desired,
        &Reading::unreachable(),
        None,
        &[],
        &[],
        &[],
        &report.entry,
    )
}

/// The entry `metrics.qm` an inventory holds in each of its three forms.
fn entry(state: &str, interval: Option<u64>, reason: Option<&str>) -> Value {
    json!({"state": state, "interval_seconds": interval, "reason": reason})
}

/// The modification time of the file at `path`.
fn modified(path: &Path) -> SystemTime {
    std::fs::metadata(path)
        .and_then(|meta| meta.modified())
        .unwrap_or_else(|err| panic!("{}: {err}", path.display()))
}

/// The agent's collection of metrics alone, on a state directory and
/// stand-ins of its own, on the desired state the test hands it.
struct Collection {
    dir: tempfile::TempDir,
    stand_ins: StandIns,
    wanted: watch::Sender<Option<DesiredState>>,
    reports: watch::Receiver<metrics::Report>,
    task: JoinHandle<()>,
}

impl Drop for Collection {
    fn drop(&mut self) {
        self.task.abort();
    }
}

impl Collection {
    /// Starts the collection on a QM in which Performance Co-Pilot does not
    /// run, without a desired state.
    fn start() -> Collection {
        Collection::starting("", |_| {})
    }

    /// As [`Collection::start`], with a stand-in for `systemctl` that runs
    /// `lines` before it answers from its table, and with the config as
    /// `config` leaves it.
    fn starting(lines: &str, config: impl FnOnce(&mut metrics::Config)) -> Collection {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(&dir.path().join("bin"));
        systemctl_runs_first(&stand_ins, lines);
        let mut collecting = metrics::Config::new(&dir.path().join("state"));
        collecting.systemctl = stand_ins.program("systemctl");
        config(&mut collecting);
        let (wanted, desired) = watch::channel(None);
        let collector = metrics::Collector::new(collecting);
        let reports = collector.reports();
        let task = tokio::spawn(metrics::run(collector, desired));
        Collection {
            dir,
            stand_ins,
            wanted,
            reports,
            task,
        }
    }

    /// The inventory as the agent makes it now, on a device that took in
    /// the desired state of the change `taken`.
    fn inventory(&self, taken: u64) -> Value {
        inventory_of(taken, &self.reports.borrow())
    }

    /// Waits until the inventory on a device that took in the change
    /// `taken` is one that `met` accepts, for at most `limit`, and returns
    /// it.
    async fn inventory_until(
        &self,
        taken: u64,
        limit: Duration,
        what: &str,
        met: impl Fn(&Value) -> bool,
    ) -> Value {
        let began = Instant::now();
        loop {
            let inventory = self.inventory(taken);
            if met(&inventory) {
                return inventory;
            }
            assert!(
                began.elapsed() < limit,
                "{what}: not after {limit:?}; the inventory is {inventory:#}, and QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// Hands the agent `desired` and waits until it asked whether a unit of
    /// Performance Co-Pilot is active for it.
    async fn reconcile(&self, desired: DesiredState) {
        let asked = || {
            self.stand_ins
                .calls()
                .iter()
                .filter(|call| asks_whether_active(call))
                .count()
        };
        let before = asked();
        self.take_in(desired);
        let began = Instant::now();
        while asked() == before {
            assert!(
                began.elapsed() < SOON,
                "the reconcile asked nothing after {SOON:?}; QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// The logger's configuration.
    fn configuration(&self) -> PathBuf {
        configuration(&self.dir.path().join("state"))
    }

    /// Waits until the stand-ins' record is one that `met` accepts, for at
    /// most [`SOON`], and returns it.
    async fn until(&self, what: &str, met: impl Fn(&[String]) -> bool) -> Vec<String> {
        until_called(&self.stand_ins, what, met).await
    }

    /// Has the agent start the collection at `interval`, and forgets what
    /// the stand-ins were called for it.
    async fn collects_at(&self, interval: u64) {
        self.take_in(on(1, interval));
        self.until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
        set_active(&self.stand_ins, true);
        self.stand_ins.forget_calls();
    }
}

/// Waits until the record of `stand_ins` is one that `met` accepts, for at
/// most [`SOON`], and returns it.
async fn until_called(
    stand_ins: &StandIns,
    what: &str,
    met: impl Fn(&[String]) -> bool,
) -> Vec<String> {
    let began = Instant::now();
    loop {
        let calls = stand_ins.calls();
        if met(&calls) {
            return calls;
        }
        assert!(
            began.elapsed() < SOON,
            "{what}: not after {SOON:?}; QM was told {calls:?}"
        );
        tokio::time::sleep(POLL).await;
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn writes_the_configuration_and_then_starts_both_units_when_metrics_go_on() {
    let collection = Collection::start();
    // A start is answered late, so that what the agent wrote before it can
    // be read while it waits.
    collection
        .stand_ins
        .answer_after("systemctl start", Duration::from_millis(300), 0, "");

    collection.take_in(on(1, 5));

    let at_the_first_start = {
        collection
            .until("a unit is started", |calls| {
                calls
                    .iter()
                    .any(|call| call.starts_with("systemctl start "))
            })
            .await;
        std::fs::read_to_string(collection.configuration())
    };
    let calls = collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    let written = at_the_first_start.expect("the configuration, written before the first start");
    assert_logs_every(&written, 5);
    assert_eq!(asked(&calls, "start", PMCD).len(), 1, "{calls:?}");
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    // Performance Co-Pilot's user reads the configuration.
    let mode = |path: &Path| std::fs::metadata(path).expect("there").permissions().mode() & 0o777;
    let file = collection.configuration();
    assert_eq!(mode(&file), 0o644);
    assert_eq!(mode(file.parent().expect("its directory")), 0o755);
}

#[tokio::test(flavor = "multi_thread")]
async fn restarts_pmlogger_alone_when_the_interval_changes_while_it_runs() {
    let collection = Collection::start();
    collection.collects_at(5).await;

    collection.take_in(on(2, 2));

    let restarted = |calls: &[String]| !asked(calls, "restart", PMLOGGER).is_empty();
    collection.until("pmlogger is restarted", restarted).await;
    tokio::time::sleep(Duration::from_millis(300)).await;
    let calls = collection.stand_ins.calls();
    assert_logs_every(
        &std::fs::read_to_string(collection.configuration()).expect("the configuration"),
        2,
    );
    assert_eq!(asked(&calls, "restart", PMLOGGER).len(), 1, "{calls:?}");
    let other: Vec<&String> = calls
        .iter()
        .filter(|call| !call.ends_with(&format!(" {PMLOGGER}")))
        .collect();
    assert!(other.is_empty(), "{calls:?}");
    assert!(calls.iter().all(|call| !call.contains(PMCD)), "{calls:?}");
}

#[tokio::test(flavor = "multi_thread")]
async fn stops_both_units_and_leaves_the_recording_when_metrics_go_off() {
    let collection = Collection::start();
    collection.collects_at(5).await;
    let archive = collection.dir.path().join("archive/fleet");
    std::fs::create_dir_all(&archive).expect("the archive directory");
    let recorded = archive.join("20261213.10.00.0");
    std::fs::write(&recorded, "a volume of the recording").expect("a file of the recording");

    collection.take_in(off(2));

    let calls = collection
        .until("both units are stopped", |calls| {
            !asked(calls, "stop", PMCD).is_empty() && !asked(calls, "stop", PMLOGGER).is_empty()
        })
        .await;
    assert!(recorded.exists(), "the recording is gone");
    assert!(
        collection.configuration().exists(),
        "the configuration is gone"
    );
    for verb in ["start", "restart"] {
        for unit in [PMCD, PMLOGGER] {
            assert!(asked(&calls, verb, unit).is_empty(), "{calls:?}");
        }
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_only_whether_the_units_are_active_while_collection_is_as_the_desired_state_says() {
    let collection = Collection::start();
    collection.collects_at(5).await;
    let file = collection.configuration();
    let written = modified(&file);

    for _ in 0..3 {
        collection.reconcile(on(1, 5)).await;
    }
    tokio::time::sleep(Duration::from_millis(300)).await;

    let calls = collection.stand_ins.calls();
    assert!(calls.len() >= 3, "{calls:?}");
    assert!(
        calls.iter().all(|call| asks_whether_active(call)),
        "{calls:?}"
    );
    assert_eq!(modified(&file), written);

    // Off, and neither unit runs.
    collection.take_in(off(2));
    collection
        .until("both units are stopped", |calls| {
            !asked(calls, "stop", PMCD).is_empty() && !asked(calls, "stop", PMLOGGER).is_empty()
        })
        .await;
    set_active(&collection.stand_ins, false);
    tokio::time::sleep(Duration::from_millis(300)).await;
    collection.stand_ins.forget_calls();

    for _ in 0..3 {
        collection.reconcile(off(2)).await;
    }
    tokio::time::sleep(Duration::from_millis(300)).await;

    let calls = collection.stand_ins.calls();
    assert!(calls.len() >= 3, "{calls:?}");
    assert!(
        calls.iter().all(|call| asks_whether_active(call)),
        "{calls:?}"
    );
    assert_eq!(modified(&file), written);
}

/// The agent without its way into the fleet: its rounds with the host agent
/// of a device, its app reconciler and its collection of metrics, all on
/// the desired state the test hands them.
struct Agent {
    wanted: watch::Sender<Option<DesiredState>>,
    reading: watch::Receiver<Reading>,
    apps: watch::Receiver<apps::Report>,
    os: watch::Receiver<os::Report>,
    collection: watch::Receiver<metrics::Report>,
    stand_ins: StandIns,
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
    /// rounds with the host agent and between two looks at a logger that
    /// was started.
    fn start(device: &Device) -> Agent {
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
        let options = qm_agent::parse_args(&args).expect("the agent's options");
        let mut config = apps::Config::new(&options.state_dir, &options.units_dir);
        config.programs.podman = device.stand_ins().program("podman");
        config.programs.systemctl = device.stand_ins().program("systemctl");
        config.health_timeout = options.health_timeout;
        config.pull_retry = options.pull_retry;
        let observer = Observer::new(config.clone());
        let reconciler = Reconciler::new(config);
        let mut collecting = metrics::Config::new(&options.state_dir);
        collecting.systemctl = device.stand_ins().program("systemctl");
        collecting.look_interval = Duration::from_secs(1);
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
            observer,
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
        let collecting = tokio::spawn(metrics::run(collector, desired));
        Agent {
            wanted,
            reading,
            apps,
            os,
            collection,
            stand_ins: device.stand_ins().clone(),
            tasks: vec![rounds, reconciling, collecting],
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// The inventory as the agent would make it now, without the time, and
    /// without asking QM anything of the apps for it.
    fn inventory(&self) -> Value {
        let (apps, os) = (self.apps.borrow().clone(), self.os.borrow().clone());
        let collection = self.collection.borrow().clone();
        let desired = inventory::Desired {
            change: apps.change.min(os.change).min(collection.change),
            update_mode: self
                .wanted
                .borrow()
                .as_ref()
                .map_or("automatic", |desired| desired.update_mode.name())
                .into(),
            invalid: false,
        };
        let listed: Vec<Listed> = apps.apps.iter().cloned().map(Listed::unobserved).collect();
        inventory::content(
            DID,
            &desired,
            &self.reading.borrow().clone(),
            os.os_update.as_ref(),
            &listed,
            &[],
            &inventory::pending(&apps, &os),
            &collection.entry,
        )
    }

    /// Waits until the inventory is one that `met` accepts, for at most
    /// [`SOON`], and returns it.
    async fn until(&self, what: &str, met: impl Fn(&Value) -> bool) -> Value {
        let began = Instant::now();
        loop {
            let inventory = self.inventory();
            if met(&inventory) {
                return inventory;
            }
            assert!(
                began.elapsed() < SOON,
                "{what}: not after {SOON:?}; the inventory is {inventory:#}, and QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }
}

/// [`EXTRA`] in a desired state: an independent app with one config file,
/// restarted for a config change, as the revision `1`.
fn extra() -> Value {
    json!({
        "name": EXTRA,
        "class": "independent",
        "image": format!("quay.io/ns/{EXTRA}@{}", digest('a')),
        "config_files": [{"path": CONFIG_PATH, "content": "one\n"}],
        "activation": "restart",
        "min_os_version": null,
        "revision": digest('1'),
        "config_digest": digest('c'),
    })
}

/// What the inventory says of the update of [`EXTRA`].
fn update(inventory: &Value) -> &Value {
    inventory["apps"]
        .as_array()
        .and_then(|apps| apps.iter().find(|app| app["name"] == EXTRA))
        .map_or(&Value::Null, |app| &app["update"])
}

#[tokio::test(flavor = "multi_thread")]
async fn switches_collection_in_the_update_mode_safe_without_touching_an_app_or_holding_a_change() {
    let device = demo_a_device();
    let _state = device.device_state();
    let _host = device.host_agent();
    device.set(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.take_in(desired(1, "automatic", &[extra()], None));
    agent
        .until("the app runs", |inventory| {
            update(inventory)["state"] == "Updated" && inventory["desired_change"] == 1
        })
        .await;
    // The device's word has reached the agent before anything is switched.
    let began = Instant::now();
    while agent.reading.borrow().signals["values"]["safe-to-update"] != "false" {
        assert!(
            began.elapsed() < SOON,
            "the host agent never told the signal"
        );
        tokio::time::sleep(POLL).await;
    }
    agent.stand_ins.forget_calls();

    agent.take_in(desired(2, "safe", &[extra()], Some((true, 5))));
    until_called(&agent.stand_ins, "collection is switched on", |calls| {
        !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
    })
    .await;
    set_active(&agent.stand_ins, true);
    let unheld = |inventory: &Value| inventory["changes"] == json!([]);
    agent
        .until("the switch on is held by nothing", |inventory| {
            unheld(inventory) && inventory["desired_change"] == 2
        })
        .await;

    agent.take_in(desired(3, "safe", &[extra()], Some((true, 2))));
    until_called(&agent.stand_ins, "collection is switched to 2 s", |calls| {
        !asked(calls, "restart", PMLOGGER).is_empty()
    })
    .await;
    agent
        .until("the switch to 2 s is held by nothing", |inventory| {
            unheld(inventory) && inventory["desired_change"] == 3
        })
        .await;

    agent.take_in(desired(4, "safe", &[extra()], Some((false, 2))));
    until_called(&agent.stand_ins, "collection is switched off", |calls| {
        !asked(calls, "stop", PMCD).is_empty() && !asked(calls, "stop", PMLOGGER).is_empty()
    })
    .await;
    let inventory = agent
        .until("the switch off is held by nothing", |inventory| {
            unheld(inventory) && inventory["desired_change"] == 4
        })
        .await;

    assert_eq!(update(&inventory)["state"], "Updated");
    let calls = agent.stand_ins.calls();
    let of_the_app: Vec<&String> = calls.iter().filter(|call| call.contains(EXTRA)).collect();
    assert!(of_the_app.is_empty(), "{calls:?}");
}

/// Writes a desired state into the state directory of `device`, as the agent
/// keeps the last one it took in.
fn keep(device: &Device, answer: &Value) {
    std::fs::create_dir_all(device.state_dir()).expect("the state directory");
    std::fs::write(device.state_dir().join("desired.json"), answer.to_string())
        .expect("the kept desired state");
}

/// Waits until the agent `qm` has logged `name`, for at most [`SOON`], and
/// returns the line.
fn logged(qm: &Program, name: &str) -> Value {
    event(qm, name, SOON)
        .unwrap_or_else(|| panic!("no {name} in {:?}", qm.stderr()))
        .1
}

#[test]
fn the_agent_starts_the_collection_its_kept_desired_state_has_on_when_it_starts() {
    let device = Device::new();
    keep(&device, &answer(4, "automatic", &[], Some((true, 5))));
    let _host = device.host_agent();

    let qm = device.qm_agent();

    let started = logged(&qm, "metrics-started");
    assert_eq!(started["interval_seconds"], 5, "{started}");
    let calls = device.stand_ins().calls();
    assert_eq!(asked(&calls, "start", PMCD).len(), 1, "{calls:?}");
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    let written =
        std::fs::read_to_string(configuration(&device.state_dir())).expect("the configuration");
    assert_logs_every(&written, 5);
}

#[test]
fn the_agent_stops_active_collection_when_it_starts_without_metrics_in_its_kept_desired_state() {
    // A desired state kept from before there were metrics settings, and
    // none at all.
    for kept in [Some(answer(4, "automatic", &[], None)), None] {
        let device = Device::new();
        if let Some(kept) = &kept {
            keep(&device, kept);
        }
        set_active(device.stand_ins(), true);
        let _host = device.host_agent();

        let qm = device.qm_agent();

        logged(&qm, "metrics-stopped");
        let calls = device.stand_ins().calls();
        assert_eq!(
            asked(&calls, "stop", PMLOGGER).len(),
            1,
            "{kept:?}: {calls:?}"
        );
        assert_eq!(asked(&calls, "stop", PMCD).len(), 1, "{kept:?}: {calls:?}");
        for unit in [PMCD, PMLOGGER] {
            assert!(
                asked(&calls, "start", unit).is_empty(),
                "{kept:?}: {calls:?}"
            );
        }
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn the_inventory_names_the_collection_inactive_while_off_and_active_at_its_interval_while_the_logger_runs(
) {
    let collection = Collection::start();
    let inactive = json!({"qm": entry("Inactive", None, None)});
    // Before any desired state nothing records.
    assert_eq!(collection.inventory(0)["metrics"], inactive);

    collection.take_in(off(1));
    let off = collection
        .inventory_until(1, SOON, "the inventory of change 1", |inventory| {
            inventory["desired_change"] == 1
        })
        .await;
    assert_eq!(off["metrics"], inactive, "{off:#}");

    collection.take_in(on(2, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    set_active(&collection.stand_ins, true);
    let on = collection
        .inventory_until(2, SOON, "the inventory of change 2", |inventory| {
            inventory["desired_change"] == 2
        })
        .await;
    // The collection's entry and nothing else: no metric's value.
    assert_eq!(
        on["metrics"],
        json!({"qm": entry("Active", Some(5), None)}),
        "{on:#}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn names_a_change_only_once_the_collection_tells_of_its_setting_while_a_start_is_open() {
    let collection = Collection::starting(ACTIVE_3_S_AFTER_A_START, |_| {});
    collection.take_in(off(1));
    collection
        .inventory_until(1, SOON, "the inventory of change 1", |inventory| {
            inventory["desired_change"] == 1
        })
        .await;
    // Every report the collection makes from here on, with the change the
    // device took in when it was made.
    let taken = Arc::new(std::sync::atomic::AtomicU64::new(1));
    let seen = Arc::new(std::sync::Mutex::new(Vec::new()));
    let recording = {
        let (taken, seen) = (taken.clone(), seen.clone());
        let mut reports = collection.reports.clone();
        tokio::spawn(async move {
            while reports.changed().await.is_ok() {
                let report = reports.borrow_and_update().clone();
                let change = taken.load(std::sync::atomic::Ordering::SeqCst);
                seen.lock().expect("the reports").push((change, report));
            }
        })
    };

    taken.store(2, std::sync::atomic::Ordering::SeqCst);
    let asked_on = Instant::now();
    collection.take_in(on(2, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    // The start's outcome is open: the inventory names the change before.
    let open = collection.inventory(2);
    assert_eq!(open["desired_change"], 1, "{open:#}");
    assert_eq!(open["metrics"]["qm"], entry("Inactive", None, None));
    let active = collection
        .inventory_until(
            2,
            Duration::from_secs(15),
            "the inventory of change 2",
            |inventory| inventory["desired_change"] == 2,
        )
        .await;
    assert_eq!(active["metrics"]["qm"], entry("Active", Some(5), None));
    assert!(asked_on.elapsed() < Duration::from_secs(15));

    taken.store(3, std::sync::atomic::Ordering::SeqCst);
    collection.take_in(off(3));
    let off = collection
        .inventory_until(3, SOON, "the inventory of change 3", |inventory| {
            inventory["desired_change"] == 3
        })
        .await;
    assert_eq!(off["metrics"]["qm"], entry("Inactive", None, None));
    recording.abort();

    let seen = seen.lock().expect("the reports").clone();
    assert!(!seen.is_empty());
    for (taken, report) in seen {
        let inventory = inventory_of(taken, &report);
        let named = inventory["desired_change"].as_u64().expect("a change");
        let state = inventory["metrics"]["qm"]["state"].clone();
        // The change 2 has metrics on, the changes 1 and 3 off.
        let told = match named {
            2 => ["Active", "Failed"],
            1 | 3 => ["Inactive", "Failed"],
            _ => panic!("an inventory names the change {named}: {inventory:#}"),
        };
        assert!(told.iter().any(|told| state == *told), "{inventory:#}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn looks_at_the_logger_every_5_s_after_a_start_until_it_runs() {
    let collection = Collection::starting(ACTIVE_FROM_THE_THIRD_LOOK, |_| {});
    // The collection is off before any desired state: the calls of that
    // switch are none of the looks.
    collection
        .until("the collection is found off", |calls| {
            calls.contains(&format!("systemctl is-active {PMCD}"))
        })
        .await;
    let _ = std::fs::remove_file(collection.dir.path().join("bin/.looks"));
    collection.stand_ins.forget_calls();
    let looks = |calls: &[String]| {
        calls
            .iter()
            .filter(|call| *call == &format!("systemctl is-active {PMLOGGER}"))
            .count()
    };
    let asked_on = Instant::now();
    collection.take_in(on(1, 5));

    // When each look at the logger is made, as far as a look at the record
    // every few milliseconds tells.
    let mut looked = Vec::new();
    loop {
        let calls = collection.stand_ins.calls();
        while looks(&calls) > looked.len() {
            looked.push(Instant::now());
        }
        if collection.inventory(1)["desired_change"] == 1 {
            break;
        }
        assert!(
            asked_on.elapsed() < Duration::from_secs(20),
            "no inventory of change 1 after 20 s; the inventory is {:#}, and QM was told {calls:?}",
            collection.inventory(1)
        );
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(
        collection.inventory(1)["metrics"]["qm"],
        entry("Active", Some(5), None)
    );
    let calls = collection.stand_ins.calls();
    assert_eq!(looks(&calls), 3, "{calls:?}");
    for pair in looked.windows(2) {
        let apart = pair[1] - pair[0];
        assert!(
            apart >= Duration::from_millis(4500) && apart <= Duration::from_millis(6500),
            "looks {apart:?} apart: {calls:?}"
        );
    }
    assert_eq!(asked(&calls, "start", PMCD).len(), 1, "{calls:?}");
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    // Once the logger runs, nobody looks at it again until the next desired
    // state.
    tokio::time::sleep(Duration::from_secs(6)).await;
    let calls = collection.stand_ins.calls();
    assert_eq!(looks(&calls), 3, "{calls:?}");
}

#[tokio::test(flavor = "multi_thread")]
async fn stops_looking_at_the_logger_once_the_start_limit_has_passed() {
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(300);
        config.start_limit = Duration::from_secs(2);
    });
    let looks = || {
        collection
            .stand_ins
            .calls()
            .iter()
            .filter(|call| *call == &format!("systemctl is-active {PMLOGGER}"))
            .count()
    };
    collection.take_in(on(1, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;

    tokio::time::sleep(Duration::from_millis(2800)).await;
    let within_the_limit = looks();
    tokio::time::sleep(Duration::from_millis(1500)).await;

    // The one before the start, and a look every 300 ms for 2 s.
    assert!(within_the_limit >= 4, "{:?}", collection.stand_ins.calls());
    assert_eq!(
        looks(),
        within_the_limit,
        "{:?}",
        collection.stand_ins.calls()
    );
    assert_eq!(
        asked(&collection.stand_ins.calls(), "start", PMLOGGER).len(),
        1
    );
}
