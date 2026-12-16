//! The features of a desired state on the state directory and the units
//! directory of one test, with stand-ins for `podman` and `systemctl`: which
//! of them the reconciler installs, which of those it starts, and what the
//! inventory says of each. The tests of the signals run the agent's
//! reconciling as the agent does, on the signals and the desired state the
//! test hands it, with the test in the fleet service's place.

use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use app_agent::approval;
use app_agent::apps::{self, Observer, Reconciler, Report, Update, UpdateState};
use app_agent::desired::{self, DesiredState};
use app_agent::features::{Answer, Asked, Demand, Entry, Fleet, Link, Signals, State};
use app_agent::host::Reading;
use app_agent::{inventory, metrics};
use async_trait::async_trait;
use serde_json::{json, Value};
use tokio::sync::watch;
use tokio::task::JoinHandle;

mod common;
use common::{first, health_check, image, read, sha256, Qm, BOOTED, CONFIG_PATH};

/// The device the inventories of these tests are of.
const DID: &str = "0123456789abcdef0123456789abcdef";

/// A feature of a desired state as the fleet service delivers one: an app
/// of the class `feature-on-demand` with this image and one config file, as
/// the revision `letter`, with the signal that starts it, if it has one,
/// whether an operator asked for it to be pre-staged and whether the device
/// is entitled to it.
fn feature(
    name: &str,
    image: &str,
    letter: char,
    signal: Option<&str>,
    prestage: bool,
    entitled: bool,
) -> Value {
    json!({
        "name": name,
        "class": "feature-on-demand",
        "image": image,
        "config_files": [{"path": CONFIG_PATH, "content": format!("revision = \"{letter}\"\n")}],
        "activation": "restart",
        "min_os_version": null,
        "signal": signal,
        "revision": sha256(letter),
        "config_digest": sha256(letter),
        "prestage": prestage,
        "entitled": entitled,
    })
}

/// The desired state with these apps and these features, as the agent takes
/// one in.
fn desired(update_mode: &str, apps: &[Value], features: &[Value]) -> DesiredState {
    desired_of(1, update_mode, apps, features, &[])
}

/// The desired state of the change `change` with these apps and these
/// features, and with `available` as the features the device could ask for,
/// each a name with its signal.
fn desired_of(
    change: u64,
    update_mode: &str,
    apps: &[Value],
    features: &[Value],
    available: &[(&str, &str)],
) -> DesiredState {
    decided_of(change, update_mode, apps, features, available, &[], false)
}

/// As [`desired_of`], with the operator's decisions, each the id of a
/// change with `approved` or `denied`, and with the operator's force when
/// `force` says so.
fn decided_of(
    change: u64,
    update_mode: &str,
    apps: &[Value],
    features: &[Value],
    available: &[(&str, &str)],
    approvals: &[(&str, &str)],
    force: bool,
) -> DesiredState {
    let available: Vec<Value> = available
        .iter()
        .map(|(name, signal)| json!({"name": name, "signal": signal}))
        .collect();
    let approvals: Vec<Value> = approvals
        .iter()
        .map(|(id, decision)| json!({"id": id, "decision": decision}))
        .collect();
    let mut answer = json!({
        "change": change,
        "release": "r",
        "update_mode": update_mode,
        "os_image": null,
        "apps": apps,
        "approvals": approvals,
        "features": features,
        "available_features": available,
    });
    if force {
        answer["force"] = true.into();
    }
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

/// Reconciles on a device whose word on a change is `device`, and returns
/// what the reconciler reports then.
fn reconcile(qm: &mut Qm, desired: &DesiredState, device: approval::Device) -> Report {
    qm.reconciler.reconcile(desired, Some(BOOTED), &|| device);
    qm.reconciler.reports().borrow().clone()
}

/// The update of a revision that is the one in place.
fn updated(letter: char) -> Option<Update> {
    Some(Update {
        state: UpdateState::Updated,
        reason: None,
        revision: Some(sha256(letter)),
        failed_revision: None,
        forced: false,
    })
}

/// The entry of a feature that is installed as the revision `letter`.
fn installed(name: &str, state: State, signal: Option<&str>, letter: char) -> Entry {
    Entry {
        name: name.into(),
        state,
        reason: None,
        signal: signal.map(Into::into),
        revision: Some(sha256(letter)),
        update: updated(letter),
    }
}

/// The inventory as the agent would make it of `report` now, without the
/// time.
fn inventory_of(qm: &Qm, report: &Report) -> Value {
    let observer = Observer::new(qm.config.clone());
    let desired = inventory::Desired {
        change: report.change,
        update_mode: "safe".into(),
        invalid: false,
    };
    inventory::content(
        DID,
        &desired,
        &Reading::unreachable(),
        None,
        &observer.list(&report.apps),
        &observer.features(&report.features),
        &report.pending,
        &metrics::Entry::default(),
    )
}

/// What `systemctl` is told that starts or stops something.
fn starts_and_stops(qm: &Qm) -> Vec<String> {
    qm.changes()
        .into_iter()
        .filter(|made| made != "systemctl daemon-reload")
        .collect()
}

#[test]
fn installs_and_starts_a_feature_without_a_signal_in_either_mode_and_holds_nothing() {
    for (mode, device) in [
        ("safe", approval::Device::NotSafe),
        ("automatic", approval::Device::Unavailable),
    ] {
        let mut qm = Qm::quick();
        let scent = image("scent", 'a');
        let wanted = desired(
            mode,
            &[],
            &[feature("cabin-scent", &scent, '1', None, false, false)],
        );

        let report = reconcile(&mut qm, &wanted, device);

        let calls = qm.stand_ins.calls();
        assert_eq!(
            qm.calls("podman pull"),
            [format!("podman pull {scent}")],
            "{mode}: {calls:?}"
        );
        let unit = read(&qm.unit("cabin-scent"));
        assert!(
            unit.starts_with("# Written by the app agent"),
            "{mode}: {unit}"
        );
        assert!(unit.contains(&format!("Image={scent}\n")), "{mode}: {unit}");
        assert!(unit.contains("WantedBy=default.target\n"), "{mode}: {unit}");
        assert_eq!(
            read(&qm.config_file("cabin-scent", CONFIG_PATH)),
            "revision = \"1\"\n",
            "{mode}"
        );
        assert_eq!(
            qm.changes(),
            [
                "systemctl daemon-reload",
                "systemctl restart cabin-scent.service"
            ],
            "{mode}: {calls:?}"
        );
        // It is checked as an app is: it runs, and it is healthy.
        assert_eq!(
            qm.calls(&health_check("cabin-scent")).len(),
            1,
            "{mode}: {calls:?}"
        );
        assert_eq!(
            report.features,
            [installed("cabin-scent", State::Active, None, '1')],
            "{mode}"
        );
        // Nothing waits for an approval, and the feature is no app.
        assert_eq!(report.pending, [], "{mode}");
        assert_eq!(report.apps, [], "{mode}");
        let inventory = inventory_of(&qm, &report);
        assert_eq!(inventory["changes"], json!([]), "{mode}");
        assert_eq!(inventory["features"][0]["state"], "active", "{mode}");

        // The same desired state again finds the feature running.
        qm.stand_ins.forget_calls();
        let again = reconcile(&mut qm, &wanted, device);
        assert_eq!(qm.calls("podman pull"), [""; 0], "{mode}");
        assert_eq!(qm.changes(), [""; 0], "{mode}");
        assert_eq!(again, report, "{mode}");
    }
}

#[test]
fn installs_a_feature_with_a_signal_that_is_prestaged_or_entitled_without_starting_it() {
    let mut qm = Qm::quick();
    let (seats, lights, radio) = (
        image("seats", 'a'),
        image("lights", 'b'),
        image("radio", 'c'),
    );
    let wanted = desired(
        "safe",
        &[],
        &[
            feature("heated-seats", &seats, '1', Some("a=1"), true, false),
            feature("mood-lights", &lights, '2', Some("b=1"), false, true),
            feature("web-radio", &radio, '3', Some("c=1"), false, false),
        ],
    );

    let report = reconcile(&mut qm, &wanted, approval::Device::NotSafe);

    let calls = qm.stand_ins.calls();
    assert_eq!(
        qm.calls("podman pull"),
        [
            format!("podman pull {seats}"),
            format!("podman pull {lights}")
        ],
        "{calls:?}"
    );
    for (name, image) in [("heated-seats", &seats), ("mood-lights", &lights)] {
        let unit = read(&qm.unit(name));
        assert!(unit.contains(&format!("Image={image}\n")), "{unit}");
        // Nothing starts the unit but whoever asks systemd to.
        assert!(!unit.contains("WantedBy"), "{unit}");
        assert!(!unit.contains("[Install]"), "{unit}");
        assert!(qm.config_file(name, CONFIG_PATH).exists(), "{name}");
    }
    // systemd has read the units, and was told to start none of them.
    assert!(
        calls.contains(&"systemctl daemon-reload".to_string()),
        "{calls:?}"
    );
    assert_eq!(starts_and_stops(&qm), [""; 0], "{calls:?}");
    assert_eq!(qm.calls("podman healthcheck"), [""; 0], "{calls:?}");
    assert_eq!(
        report.features,
        [
            installed("heated-seats", State::Staged, Some("a=1"), '1'),
            installed("mood-lights", State::Staged, Some("b=1"), '2'),
        ]
    );
    assert_eq!(report.pending, []);
    // The feature nobody pre-staged and the device is not entitled to is
    // left alone: nothing of it is on the device.
    assert!(!qm.unit("web-radio").exists(), "{calls:?}");
    assert!(!qm.app_dir("web-radio").exists(), "{calls:?}");

    // The same desired state again changes nothing, also for an agent that
    // started again: what is installed stays, though no app is named so.
    for time in 1..=2 {
        qm.stand_ins.forget_calls();
        if time == 2 {
            qm.restart();
        }
        let again = reconcile(&mut qm, &wanted, approval::Device::NotSafe);
        assert_eq!(qm.stand_ins.calls(), [""; 0], "time {time}");
        assert_eq!(again, report, "time {time}");
        assert!(qm.unit("heated-seats").exists(), "time {time}");
        assert!(qm.unit("mood-lights").exists(), "time {time}");
    }
}

/// The inventory of a device that reconciled a desired state with one app
/// and three features: `names[0]` without a signal, `names[1]` pre-staged
/// for `signals[0]`, and `names[2]`, which the device is entitled to, for
/// `signals[1]`. The units of the two that are not started are inactive.
fn inventory_with(names: [&str; 3], signals: [&str; 2]) -> Value {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'x');
    let app = json!({
        "name": "ticker-extra",
        "class": "independent",
        "image": extra,
        "config_files": [],
        "activation": "restart",
        "min_os_version": null,
        "revision": sha256('9'),
        "config_digest": sha256('9'),
    });
    let wanted = desired(
        "automatic",
        &[app],
        &[
            feature(names[0], &image("one", 'a'), '1', None, false, false),
            feature(
                names[1],
                &image("two", 'b'),
                '2',
                Some(signals[0]),
                true,
                false,
            ),
            feature(
                names[2],
                &image("three", 'c'),
                '3',
                Some(signals[1]),
                false,
                true,
            ),
        ],
    );
    for name in &names[1..] {
        qm.stand_ins.answer(
            &format!("systemctl is-active {name}.service"),
            3,
            "inactive",
        );
    }
    let report = reconcile(&mut qm, &wanted, approval::Device::Unavailable);
    inventory_of(&qm, &report)
}

#[test]
fn lists_each_feature_in_the_inventory_as_the_desired_state_names_it_and_none_among_the_apps() {
    let inventory = inventory_with(
        ["cabin-scent", "heated-seats", "mood-lights"],
        ["a=1", "b=1"],
    );

    let update = |letter: char| {
        json!({
            "state": "updated",
            "reason": null,
            "revision": sha256(letter),
            "failed_revision": null,
        })
    };
    assert_eq!(
        inventory["features"],
        json!([
            {
                "name": "cabin-scent",
                "state": "active",
                "reason": null,
                "signal": null,
                "revision": sha256('1'),
                "update": update('1'),
                "unit_state": "active",
                "health": "healthy",
            },
            {
                "name": "heated-seats",
                "state": "staged",
                "reason": null,
                "signal": "a=1",
                "revision": sha256('2'),
                "update": update('2'),
                "unit_state": "inactive",
                "health": "none",
            },
            {
                "name": "mood-lights",
                "state": "staged",
                "reason": null,
                "signal": "b=1",
                "revision": sha256('3'),
                "update": update('3'),
                "unit_state": "inactive",
                "health": "none",
            },
        ])
    );
    let apps: Vec<&str> = inventory["apps"]
        .as_array()
        .expect("a list")
        .iter()
        .filter_map(|app| app["name"].as_str())
        .collect();
    assert_eq!(apps, ["ticker-extra"]);

    // Features and signals of other names are listed the same: an entry
    // differs in the name and the signal the desired state gave it, and in
    // nothing else.
    let other = inventory_with(
        ["x", "Y_2.z", "safe-to-update"],
        ["door=open", "apps=features"],
    );
    let mut renamed = other["features"].clone();
    for (entry, (name, signal)) in renamed.as_array_mut().expect("a list").iter_mut().zip([
        ("cabin-scent", Value::Null),
        ("heated-seats", "a=1".into()),
        ("mood-lights", "b=1".into()),
    ]) {
        entry["name"] = name.into();
        entry["signal"] = signal;
    }
    assert_eq!(renamed, inventory["features"], "{:#}", other["features"]);
    assert_eq!(other["apps"], inventory["apps"]);
    let mut keys: Vec<&String> = other.as_object().expect("an object").keys().collect();
    keys.sort();
    assert_eq!(
        keys,
        [
            "apps",
            "changes",
            "desired_change",
            "did",
            "features",
            "metrics",
            "os",
            "os_update",
            "qm",
            "signals",
            "update_mode"
        ]
    );
}

#[test]
fn stops_a_feature_whose_first_revision_is_not_healthy_in_time_and_does_not_try_it_again() {
    // The reconciler gives a revision two seconds to be healthy.
    let mut qm = Qm::quick();
    let scent = image("scent", 'a');
    qm.stand_ins
        .answer(&health_check("cabin-scent"), 1, "unhealthy");
    let wanted = desired(
        "automatic",
        &[],
        &[feature("cabin-scent", &scent, '1', None, false, false)],
    );

    let report = reconcile(&mut qm, &wanted, approval::Device::Unavailable);

    let calls = qm.stand_ins.calls();
    assert!(
        calls.contains(&"systemctl stop cabin-scent.service".to_string()),
        "{calls:?}"
    );
    assert!(!qm.unit("cabin-scent").exists(), "{calls:?}");
    let failed = Entry {
        name: "cabin-scent".into(),
        state: State::Failed,
        reason: Some("health-check-failed".into()),
        signal: None,
        revision: Some(sha256('1')),
        update: None,
    };
    assert_eq!(report.features, std::slice::from_ref(&failed));
    // A feature that is not installed has no update, no unit and no health
    // to tell of.
    assert_eq!(
        inventory_of(&qm, &report)["features"],
        json!([{
            "name": "cabin-scent",
            "state": "failed",
            "reason": "health-check-failed",
            "signal": null,
            "revision": sha256('1'),
        }])
    );

    // The revision is not tried again while the desired state names it,
    // also by an agent that started again.
    for time in 1..=2 {
        qm.stand_ins.forget_calls();
        if time == 2 {
            qm.restart();
        }
        let again = reconcile(&mut qm, &wanted, approval::Device::Unavailable);
        assert_eq!(again.features, std::slice::from_ref(&failed), "time {time}");
        assert_eq!(qm.calls("podman pull"), [""; 0], "time {time}");
        assert_eq!(qm.changes(), [""; 0], "time {time}");
    }

    // Another revision is tried as any.
    qm.stand_ins.answer(&health_check("cabin-scent"), 0, "");
    let next = desired(
        "automatic",
        &[],
        &[feature("cabin-scent", &scent, '2', None, false, false)],
    );
    let report = reconcile(&mut qm, &next, approval::Device::Unavailable);
    assert_eq!(
        report.features,
        [installed("cabin-scent", State::Active, None, '2')]
    );
    assert!(
        qm.changes()
            .contains(&"systemctl restart cabin-scent.service".to_string()),
        "{:?}",
        qm.stand_ins.calls()
    );
}

#[test]
fn brings_an_installed_feature_to_its_next_revision_started_or_not_as_it_is() {
    let mut qm = Qm::quick();
    let wanted = |mode: &str, letter: char| {
        desired(
            mode,
            &[],
            &[
                feature(
                    "cabin-scent",
                    &image("scent", letter),
                    letter,
                    None,
                    false,
                    false,
                ),
                feature(
                    "heated-seats",
                    &image("seats", letter),
                    letter,
                    Some("a=1"),
                    true,
                    false,
                ),
            ],
        )
    };
    reconcile(&mut qm, &wanted("safe", '1'), approval::Device::NotSafe);
    qm.stand_ins.forget_calls();

    // The next revision of the one that is not started replaces it at once,
    // and that of the one that runs waits as the restart of an app does.
    let report = reconcile(&mut qm, &wanted("safe", '2'), approval::Device::NotSafe);

    let calls = qm.stand_ins.calls();
    assert_eq!(
        qm.calls("podman pull"),
        [
            format!("podman pull {}", image("scent", '2')),
            format!("podman pull {}", image("seats", '2'))
        ],
        "{calls:?}"
    );
    assert_eq!(starts_and_stops(&qm), [""; 0], "{calls:?}");
    let seats = read(&qm.unit("heated-seats"));
    assert!(seats.contains(&image("seats", '2')), "{seats}");
    assert_eq!(
        read(&qm.config_file("heated-seats", CONFIG_PATH)),
        "revision = \"2\"\n"
    );
    let scent = read(&qm.unit("cabin-scent"));
    assert!(scent.contains(&image("scent", '1')), "{scent}");
    let held = Update {
        state: UpdateState::AwaitingApproval,
        ..updated('2').expect("an update")
    };
    assert_eq!(
        report.features,
        [
            Entry {
                update: Some(held),
                ..installed("cabin-scent", State::Active, None, '1')
            },
            installed("heated-seats", State::Staged, Some("a=1"), '2'),
        ]
    );
    let waiting: Vec<(&str, &str)> = report
        .pending
        .iter()
        .map(|change| (change.id.as_str(), change.target.as_str()))
        .collect();
    assert_eq!(waiting, [("app-cabin-scent-222222222222", "cabin-scent")]);

    // A device that holds nothing back restarts it.
    qm.stand_ins.forget_calls();
    let report = reconcile(
        &mut qm,
        &wanted("automatic", '2'),
        approval::Device::Unavailable,
    );
    assert_eq!(
        starts_and_stops(&qm),
        ["systemctl restart cabin-scent.service"],
        "{:?}",
        qm.stand_ins.calls()
    );
    assert_eq!(
        report.features,
        [
            installed("cabin-scent", State::Active, None, '2'),
            installed("heated-seats", State::Staged, Some("a=1"), '2'),
        ]
    );
    assert_eq!(report.pending, []);
}

#[test]
fn gives_a_feature_the_other_unit_when_the_desired_state_gives_or_takes_its_signal() {
    let mut qm = Qm::quick();
    let seats = image("seats", 'a');
    let wanted = |signal: Option<&str>| {
        desired(
            "safe",
            &[],
            &[feature("heated-seats", &seats, '1', signal, true, false)],
        )
    };
    reconcile(&mut qm, &wanted(Some("a=1")), approval::Device::NotSafe);
    qm.stand_ins.forget_calls();

    // Without a signal the feature runs whenever it is installed: it is
    // started, which disturbs nothing, and systemd starts it from then on.
    let report = reconcile(&mut qm, &wanted(None), approval::Device::NotSafe);
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart heated-seats.service"
        ]
    );
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert!(read(&qm.unit("heated-seats")).contains("WantedBy=default.target\n"));
    assert_eq!(
        report.features,
        [installed("heated-seats", State::Active, None, '1')]
    );
    assert_eq!(report.pending, []);

    // With a signal again it gets the unit systemd leaves alone. It runs,
    // so the restart that takes waits for the approvals; nothing here stops
    // a feature for its signal.
    qm.stand_ins.forget_calls();
    let report = reconcile(&mut qm, &wanted(Some("a=1")), approval::Device::NotSafe);
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(report.features[0].state, State::Active);
    assert_eq!(
        report.features[0]
            .update
            .as_ref()
            .map(|update| update.state),
        Some(UpdateState::AwaitingApproval)
    );
    assert_eq!(report.pending.len(), 1);
}

/// How long the agent has to act on a signal or on a connection.
const SOON: Duration = Duration::from_secs(10);

/// The pause before the agent of these tests asks again for a feature after
/// a request that was not answered: a device waits seconds.
const ASK_AGAIN: Duration = Duration::from_millis(50);

/// The pause before the agent of these tests starts or stops a feature again
/// after a start or a stop that failed: a device waits seconds.
const SWITCH_RETRY: Duration = Duration::from_millis(50);

/// How long a test watches for something that must not happen: several
/// times [`ASK_AGAIN`], so that a request the agent repeated would show.
const QUIET: Duration = Duration::from_millis(400);

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(10);

/// The fleet side as a test plays it: connected or not, and with one answer
/// to every request for a feature, each of which it records, until the test
/// gives it another.
struct FleetSide {
    connected: AtomicBool,
    connections: watch::Sender<u64>,
    answer: Mutex<Answer>,
    asked: Mutex<Vec<String>>,
}

impl FleetSide {
    /// A fleet side that gives `answer`, with or without a connection.
    fn new(connected: bool, answer: Answer) -> Arc<FleetSide> {
        Arc::new(FleetSide {
            connected: AtomicBool::new(connected),
            connections: watch::Sender::new(u64::from(connected)),
            answer: Mutex::new(answer),
            asked: Mutex::new(Vec::new()),
        })
    }

    /// Gives `answer` to every request from now on.
    fn answers(&self, answer: Answer) {
        *self.answer.lock().expect("the answer") = answer;
    }

    /// Begins a connection, as when the broker is reached.
    fn connect(&self) {
        self.connected.store(true, Ordering::SeqCst);
        self.connections.send_modify(|count| *count += 1);
    }

    /// The features that were asked for so far, in the order of the
    /// requests.
    fn asked(&self) -> Vec<String> {
        self.asked.lock().expect("the requests").clone()
    }
}

#[async_trait]
impl Fleet for FleetSide {
    fn connected(&self) -> bool {
        self.connected.load(Ordering::SeqCst)
    }

    fn connections(&self) -> watch::Receiver<u64> {
        self.connections.subscribe()
    }

    async fn request(&self, feature: &str) -> Result<Answer, String> {
        if !self.connected() {
            return Err("not-connected".into());
        }
        self.asked
            .lock()
            .expect("the requests")
            .push(feature.into());
        Ok(*self.answer.lock().expect("the answer"))
    }
}

/// The agent's reconciling without its links: it runs as in the agent, on
/// the desired state and the signals the test hands it, with stand-ins for
/// `podman` and `systemctl` and a [`FleetSide`].
struct Agent {
    qm: Qm,
    wanted: watch::Sender<Option<DesiredState>>,
    reading: watch::Sender<Reading>,
    reports: watch::Receiver<Report>,
    fleet: Arc<FleetSide>,
    task: JoinHandle<()>,
}

impl Drop for Agent {
    fn drop(&mut self) {
        self.task.abort();
    }
}

impl Agent {
    /// Starts the reconciling of a device without a desired state, whose
    /// host agent has not answered yet.
    fn start(fleet: &Arc<FleetSide>) -> Agent {
        let qm = Qm::configured(|config| config.switch_retry = SWITCH_RETRY);
        let reconciler = Reconciler::new(qm.config.clone());
        let reports = reconciler.reports();
        let (wanted, desired) = watch::channel(None);
        let (reading, host) = watch::channel(Reading::unreachable());
        let link = Link {
            fleet: fleet.clone(),
            ask_again: ASK_AGAIN,
        };
        let task = tokio::spawn(apps::run(reconciler, desired, host, link));
        Agent {
            qm,
            wanted,
            reading,
            reports,
            fleet: fleet.clone(),
            task,
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// Has the host agent answer these signals, each a name and its value.
    fn signals(&self, pairs: &[(&str, &str)]) {
        let values: std::collections::BTreeMap<&str, &str> = pairs.iter().copied().collect();
        self.reading.send_replace(Reading {
            signals: json!({"state": "known", "values": values}),
            ..Reading::unreachable()
        });
    }

    /// Waits until the reconciler reports what `met` accepts, for at most
    /// [`SOON`], and returns it.
    async fn until(&mut self, what: &str, met: impl FnMut(&Report) -> bool) -> Report {
        let reported = tokio::time::timeout(SOON, self.reports.wait_for(met))
            .await
            .map(|report| report.expect("a reconciler").clone());
        match reported {
            Ok(report) => report,
            Err(_) => panic!(
                "{what}: not after {SOON:?}; the report is {:?}, QM was told {:?}, and the fleet service was asked for {:?}",
                self.reports.borrow().clone(),
                self.qm.stand_ins.calls(),
                self.fleet.asked()
            ),
        }
    }

    /// Waits until the feature `name` is reported in `state`, and returns
    /// the report.
    async fn until_in(&mut self, name: &str, state: State) -> Report {
        let what = format!("{name} is {state:?}");
        self.until(&what, |report| state_of(report, name) == Some(state))
            .await
    }

    /// Waits until a stand-in of QM was called with `call`, for at most
    /// [`SOON`].
    async fn until_called(&self, call: &str) {
        let began = Instant::now();
        while self.qm.calls(call).is_empty() {
            assert!(
                began.elapsed() < SOON,
                "no {call:?} after {SOON:?}; the report is {:?}, and QM was told {:?}",
                self.reports.borrow().clone(),
                self.qm.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// Waits until the fleet service was asked `times` times, for at most
    /// [`SOON`], and returns what it was asked for.
    async fn until_asked(&self, times: usize) -> Vec<String> {
        let began = Instant::now();
        loop {
            let asked = self.fleet.asked();
            if asked.len() >= times {
                return asked;
            }
            assert!(
                began.elapsed() < SOON,
                "the fleet service was asked for {asked:?} after {SOON:?}, want {times} requests; the report is {:?}",
                self.reports.borrow().clone()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// Lets the agent be for [`QUIET`], in which it does what it would do
    /// unasked.
    async fn quiet(&self) {
        tokio::time::sleep(QUIET).await;
    }
}

/// The state the report names for the feature `name`, if it lists it.
fn state_of(report: &Report, name: &str) -> Option<State> {
    report
        .features
        .iter()
        .find(|entry| entry.name == name)
        .map(|entry| entry.state)
}

/// The entry of a feature that is not installed and waits in `state`.
fn waiting(
    name: &str,
    state: State,
    reason: Option<&str>,
    signal: &str,
    letter: Option<char>,
) -> Entry {
    Entry {
        name: name.into(),
        state,
        reason: reason.map(Into::into),
        signal: Some(signal.into()),
        revision: letter.map(sha256),
        update: None,
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn starts_a_staged_feature_when_its_signal_turns_on_with_or_without_a_connection() {
    for connected in [false, true] {
        let fleet = FleetSide::new(connected, Answer::NotEntitled);
        let mut agent = Agent::start(&fleet);
        let seats = image("seats", 'a');
        agent.signals(&[("b", "1")]);
        agent.take_in(desired(
            "safe",
            &[],
            &[feature(
                "heated-seats",
                &seats,
                '1',
                Some("a=1"),
                true,
                false,
            )],
        ));
        agent.until_in("heated-seats", State::Staged).await;
        assert_eq!(
            starts_and_stops(&agent.qm),
            [""; 0],
            "connected: {connected}"
        );

        agent.signals(&[("b", "1"), ("a", "1")]);
        agent
            .until_called("systemctl start heated-seats.service")
            .await;
        let report = agent.until_in("heated-seats", State::Active).await;

        assert_eq!(
            report.features,
            [installed("heated-seats", State::Active, Some("a=1"), '1')],
            "connected: {connected}"
        );
        // It is started, once, and nothing waits for an approval, though
        // the device is in safe mode and says nothing of being safe.
        assert_eq!(
            starts_and_stops(&agent.qm),
            ["systemctl start heated-seats.service"],
            "connected: {connected}"
        );
        assert_eq!(report.pending, [], "connected: {connected}");
        if !connected {
            // The inventory of the next connection says so.
            fleet.connect();
        }
        let inventory = inventory_of(&agent.qm, &report);
        assert_eq!(inventory["features"][0]["state"], "active");
        assert_eq!(inventory["changes"], json!([]));
        // Nobody is asked for a feature that is installed.
        agent.quiet().await;
        assert_eq!(fleet.asked(), [""; 0], "connected: {connected}");
        assert_eq!(
            agent.reports.borrow().features,
            report.features,
            "connected: {connected}"
        );
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn stops_a_feature_whose_signal_turns_off_and_keeps_it_staged_in_safe_mode_without_approval()
{
    for (case, off) in [
        (
            "another value",
            &[("safe-to-update", "false"), ("a", "0")][..],
        ),
        ("the name gone", &[("safe-to-update", "false")]),
    ] {
        let fleet = FleetSide::new(true, Answer::NotEntitled);
        let mut agent = Agent::start(&fleet);
        let seats = image("seats", 'a');
        agent.signals(&[("safe-to-update", "false"), ("a", "1")]);
        agent.take_in(desired(
            "safe",
            &[],
            &[feature(
                "heated-seats",
                &seats,
                '1',
                Some("a=1"),
                true,
                false,
            )],
        ));
        agent.until_in("heated-seats", State::Active).await;
        agent.qm.stand_ins.forget_calls();

        agent.signals(off);
        agent
            .until_called("systemctl stop heated-seats.service")
            .await;
        let report = agent.until_in("heated-seats", State::Staged).await;

        assert_eq!(
            report.features,
            [installed("heated-seats", State::Staged, Some("a=1"), '1')],
            "{case}"
        );
        // It is stopped and nothing else: its unit, its config and its
        // image stay, and no change waits for an approval.
        let calls = agent.qm.stand_ins.calls();
        assert_eq!(
            starts_and_stops(&agent.qm),
            ["systemctl stop heated-seats.service"],
            "{case}: {calls:?}"
        );
        assert_eq!(agent.qm.calls("podman rmi"), [""; 0], "{case}: {calls:?}");
        assert_eq!(
            agent.qm.calls("podman volume"),
            [""; 0],
            "{case}: {calls:?}"
        );
        let unit = read(&agent.qm.unit("heated-seats"));
        assert!(unit.contains(&format!("Image={seats}\n")), "{case}: {unit}");
        assert!(
            agent.qm.config_file("heated-seats", CONFIG_PATH).exists(),
            "{case}"
        );
        assert_eq!(report.pending, [], "{case}");
        let inventory = inventory_of(&agent.qm, &report);
        assert_eq!(inventory["changes"], json!([]), "{case}");
        assert_eq!(inventory["features"][0]["state"], "staged", "{case}");

        // The signal turns on again, and the feature runs again.
        agent.signals(&[("safe-to-update", "false"), ("a", "1")]);
        agent
            .until_called("systemctl start heated-seats.service")
            .await;
        agent.until_in("heated-seats", State::Active).await;
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn asks_for_a_feature_that_is_not_installed_when_its_signal_turns_on_and_installs_and_starts_the_granted_one(
) {
    let fleet = FleetSide::new(true, Answer::Granted);
    let mut agent = Agent::start(&fleet);
    let (lights, radio) = (image("lights", 'b'), image("radio", 'c'));
    // An operator added the one without pre-staging it, and the other is a
    // feature of the release the device could ask for.
    let added = feature("mood-lights", &lights, '2', Some("b=1"), false, false);
    agent.signals(&[]);
    agent.take_in(desired_of(
        1,
        "safe",
        &[],
        std::slice::from_ref(&added),
        &[("web-radio", "c=1")],
    ));
    let report = agent.until("taken in", |report| report.change == 1).await;
    assert_eq!(report.features, []);
    agent.quiet().await;
    assert_eq!(fleet.asked(), [""; 0]);
    assert_eq!(agent.qm.stand_ins.calls(), [""; 0]);

    agent.signals(&[("b", "1")]);
    let report = agent.until_in("mood-lights", State::Active).await;
    assert_eq!(fleet.asked(), ["mood-lights"]);
    assert_eq!(
        agent.qm.calls("podman pull"),
        [format!("podman pull {lights}")]
    );
    assert_eq!(
        starts_and_stops(&agent.qm),
        ["systemctl start mood-lights.service"]
    );
    assert_eq!(
        report.features,
        [installed("mood-lights", State::Active, Some("b=1"), '2')]
    );
    assert_eq!(report.pending, []);

    // The other is asked for when its signal turns on, and installed once
    // the desired state the device fetches then names it.
    agent.signals(&[("b", "1"), ("c", "1")]);
    assert_eq!(agent.until_asked(2).await, ["mood-lights", "web-radio"]);
    agent.take_in(desired_of(
        2,
        "safe",
        &[],
        &[
            added,
            feature("web-radio", &radio, '3', Some("c=1"), false, false),
        ],
        &[],
    ));
    let report = agent.until_in("web-radio", State::Active).await;
    assert_eq!(
        report.features,
        [
            installed("mood-lights", State::Active, Some("b=1"), '2'),
            installed("web-radio", State::Active, Some("c=1"), '3'),
        ]
    );
    assert_eq!(
        starts_and_stops(&agent.qm),
        [
            "systemctl start mood-lights.service",
            "systemctl start web-radio.service"
        ]
    );
    // What was granted is not asked for again.
    agent.quiet().await;
    assert_eq!(fleet.asked(), ["mood-lights", "web-radio"]);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn lists_a_refused_feature_as_not_entitled_while_its_signal_is_on_and_asks_once() {
    let fleet = FleetSide::new(true, Answer::NotEntitled);
    let mut agent = Agent::start(&fleet);
    let wanted = |change: u64| desired_of(change, "automatic", &[], &[], &[("web-radio", "c=1")]);
    agent.signals(&[]);
    agent.take_in(wanted(1));
    agent.until("taken in", |report| report.change == 1).await;

    agent.signals(&[("c", "1")]);
    let report = agent.until_in("web-radio", State::NotEntitled).await;

    let refused = waiting("web-radio", State::NotEntitled, None, "c=1", None);
    assert_eq!(report.features, std::slice::from_ref(&refused));
    assert_eq!(
        inventory_of(&agent.qm, &report)["features"],
        json!([{
            "name": "web-radio",
            "state": "not-entitled",
            "reason": null,
            "signal": "c=1",
            "revision": null,
        }])
    );
    // It is asked for once, whatever else the device's signals do, and
    // nothing of it is brought to the device.
    agent.signals(&[("c", "1"), ("door", "open")]);
    agent.signals(&[("c", "1"), ("door", "closed")]);
    agent.quiet().await;
    assert_eq!(fleet.asked(), ["web-radio"]);
    assert_eq!(agent.qm.calls("podman"), [""; 0]);
    assert_eq!(starts_and_stops(&agent.qm), [""; 0]);
    assert_eq!(
        agent.reports.borrow().features,
        std::slice::from_ref(&refused)
    );

    // The entry goes when the signal turns off, and the signal that turns
    // on anew asks again.
    agent.signals(&[("c", "0")]);
    agent
        .until("the entry is gone", |report| report.features.is_empty())
        .await;
    assert_eq!(fleet.asked(), ["web-radio"]);
    agent.signals(&[("c", "1")]);
    agent.until_in("web-radio", State::NotEntitled).await;
    assert_eq!(fleet.asked(), ["web-radio"; 2]);

    // So does another desired state, and not the same one taken in again.
    agent.take_in(wanted(2));
    assert_eq!(agent.until_asked(3).await, ["web-radio"; 3]);
    agent
        .until("refused again", |report| {
            report.change == 2 && report.features == [refused.clone()]
        })
        .await;
    agent.take_in(wanted(2));
    agent.quiet().await;
    assert_eq!(fleet.asked(), ["web-radio"; 3]);
    assert_eq!(agent.qm.calls("podman"), [""; 0]);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn waits_for_the_connection_before_it_asks_for_a_feature_whose_signal_turned_on_offline() {
    let lights = image("lights", 'b');
    let wanted = || {
        desired_of(
            1,
            "automatic",
            &[],
            &[feature(
                "mood-lights",
                &lights,
                '2',
                Some("b=1"),
                false,
                false,
            )],
            &[("web-radio", "c=1")],
        )
    };
    let offline = [
        waiting(
            "mood-lights",
            State::Pending,
            Some("offline"),
            "b=1",
            Some('2'),
        ),
        waiting("web-radio", State::Pending, Some("offline"), "c=1", None),
    ];

    let fleet = FleetSide::new(false, Answer::NotEntitled);
    let mut agent = Agent::start(&fleet);
    agent.signals(&[]);
    agent.take_in(wanted());
    agent.until("taken in", |report| report.change == 1).await;
    agent.signals(&[("b", "1"), ("c", "1")]);
    let report = agent
        .until("both wait", |report| report.features.len() == 2)
        .await;
    assert_eq!(report.features, offline);
    assert_eq!(
        inventory_of(&agent.qm, &report)["features"][0],
        json!({
            "name": "mood-lights",
            "state": "pending",
            "reason": "offline",
            "signal": "b=1",
            "revision": sha256('2'),
        })
    );
    // Without a connection nobody is asked, however long it takes.
    agent.quiet().await;
    assert_eq!(fleet.asked(), [""; 0]);
    assert_eq!(agent.reports.borrow().features, offline);

    // The connection begins, and the device asks for what still waits.
    fleet.connect();
    let mut asked = agent.until_asked(2).await;
    asked.sort();
    assert_eq!(asked, ["mood-lights", "web-radio"]);
    agent
        .until("both are refused", |report| {
            state_of(report, "mood-lights") == Some(State::NotEntitled)
                && state_of(report, "web-radio") == Some(State::NotEntitled)
        })
        .await;
    assert_eq!(agent.qm.calls("podman"), [""; 0]);

    // A signal that turned off before the connection began asks nothing.
    let fleet = FleetSide::new(false, Answer::NotEntitled);
    let mut agent = Agent::start(&fleet);
    agent.signals(&[("b", "1"), ("c", "1")]);
    agent.take_in(wanted());
    agent
        .until("both wait", |report| report.features == offline)
        .await;
    agent.signals(&[("b", "0")]);
    agent
        .until("neither waits", |report| report.features.is_empty())
        .await;
    fleet.connect();
    agent.quiet().await;
    assert_eq!(fleet.asked(), [""; 0]);
    assert_eq!(agent.reports.borrow().features, []);
}

#[test]
fn starts_a_feature_its_signal_calls_for_again_when_the_agent_started_again() {
    let mut qm = Qm::quick();
    let seats = image("seats", 'a');
    let wanted = desired(
        "safe",
        &[],
        &[feature(
            "heated-seats",
            &seats,
            '1',
            Some("a=1"),
            true,
            false,
        )],
    );
    let on = Demand {
        signals: Signals::Known([("a".to_string(), "1".to_string())].into()),
        asked: [("unrelated".to_string(), Asked::Refused)].into(),
    };
    let start = "systemctl start heated-seats.service";
    let reconcile = |qm: &mut Qm, demand: &Demand| {
        qm.stand_ins.forget_calls();
        qm.reconciler
            .reconcile_with(&wanted, Some(BOOTED), &|| approval::Device::NotSafe, demand);
        let report = qm.reconciler.reports().borrow().clone();
        (state_of(&report, "heated-seats"), starts_and_stops(qm))
    };

    // A start that fails leaves the feature as it is, and the next
    // reconcile tries again.
    qm.stand_ins.answer(start, 1, "");
    assert_eq!(
        reconcile(&mut qm, &on),
        (Some(State::Staged), vec![start.to_string()])
    );
    qm.stand_ins.answer(start, 0, "");
    assert_eq!(
        reconcile(&mut qm, &on),
        (Some(State::Active), vec![start.to_string()])
    );
    // What runs is not started again,
    assert_eq!(reconcile(&mut qm, &on), (Some(State::Active), vec![]));
    // but for an agent that started again: QM may have started again with
    // it, and nothing but the agent starts such a unit.
    qm.restart();
    assert_eq!(
        reconcile(&mut qm, &on),
        (Some(State::Active), vec![start.to_string()])
    );
    assert_eq!(reconcile(&mut qm, &on), (Some(State::Active), vec![]));
    // Signals nobody told switch nothing.
    qm.restart();
    assert_eq!(
        reconcile(&mut qm, &Demand::default()),
        (Some(State::Active), vec![])
    );
}

/// The signals of a device that holds `a=1`, or holds `a` with another
/// value.
fn holding(on: bool) -> Demand {
    let value = if on { "1" } else { "0" };
    Demand {
        signals: Signals::Known([("a".to_string(), value.to_string())].into()),
        ..Demand::default()
    }
}

/// The entry of a feature that runs as the revision `letter` while its stop
/// waits for the approvals.
fn held_stop(name: &str, signal: Option<&str>, letter: char) -> Entry {
    Entry {
        update: Some(Update {
            state: UpdateState::AwaitingApproval,
            reason: Some("removal".into()),
            revision: None,
            failed_revision: None,
            forced: false,
        }),
        ..installed(name, State::Active, signal, letter)
    }
}

/// Asserts that nothing of the feature `name` is left in `qm`: its unit,
/// its config files and what the agent kept of it are gone, and QM was told
/// to remove its image and its data.
fn assert_deleted(qm: &Qm, name: &str, image: &str, case: &str) {
    let calls = qm.stand_ins.calls();
    assert!(!qm.unit(name).exists(), "{case}: {calls:?}");
    assert!(!qm.app_dir(name).exists(), "{case}: {calls:?}");
    assert_eq!(
        qm.calls("podman rmi"),
        [format!("podman rmi {image}")],
        "{case}: {calls:?}"
    );
    assert_eq!(
        qm.calls("podman volume"),
        [format!("podman volume rm {name}-data")],
        "{case}: {calls:?}"
    );
}

#[test]
fn removes_a_feature_the_desired_state_names_no_more_with_its_unit_its_config_its_image_and_its_data(
) {
    // One that is installed and not started goes at once in either mode,
    // and one that runs where nothing is held back.
    for (case, mode, on) in [
        ("staged, in safe mode", "safe", false),
        ("running, in automatic mode", "automatic", true),
    ] {
        let mut qm = Qm::quick();
        let seats = image("seats", 'a');
        let device = || approval::Device::NotSafe;
        let demand = holding(on);
        let wanted = desired(
            mode,
            &[],
            &[feature(
                "heated-seats",
                &seats,
                '1',
                Some("a=1"),
                false,
                true,
            )],
        );
        qm.reconciler
            .reconcile_with(&wanted, Some(BOOTED), &device, &demand);
        let state = if on { State::Active } else { State::Staged };
        assert_eq!(
            qm.reconciler.reports().borrow().features,
            [installed("heated-seats", state, Some("a=1"), '1')],
            "{case}"
        );
        assert!(
            qm.config_file("heated-seats", CONFIG_PATH).exists(),
            "{case}"
        );
        qm.stand_ins.forget_calls();

        // The entitlement ended: the release still lists the feature, and
        // the desired state names it no more.
        let without = desired_of(2, mode, &[], &[], &[("heated-seats", "a=1")]);
        qm.reconciler
            .reconcile_with(&without, Some(BOOTED), &device, &demand);
        let report = qm.reconciler.reports().borrow().clone();

        let calls = qm.stand_ins.calls();
        if on {
            // It is stopped before anything of it is deleted.
            let stop = first(&calls, "systemctl stop heated-seats.service");
            assert!(
                stop.is_some() && stop < first(&calls, "podman rmi"),
                "{case}: {calls:?}"
            );
        }
        assert_deleted(&qm, "heated-seats", &seats, case);
        assert_eq!(report.change, 2, "{case}");
        assert_eq!(report.features, [], "{case}");
        assert_eq!(report.pending, [], "{case}");
        assert_eq!(report.apps, [], "{case}");
        let inventory = inventory_of(&qm, &report);
        assert_eq!(inventory["features"], json!([]), "{case}");
        assert_eq!(inventory["changes"], json!([]), "{case}");

        // Nothing is left that a later reconcile would remove again.
        qm.stand_ins.forget_calls();
        qm.reconciler
            .reconcile_with(&without, Some(BOOTED), &device, &demand);
        assert_eq!(qm.stand_ins.calls(), [""; 0], "{case}");
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn holds_the_stop_of_a_running_feature_in_safe_mode_until_both_approve_or_the_operator_forces_it(
) {
    let stop = "feature-heated-seats-stop";
    // The release may still list the feature the device has no right to any
    // more, or not.
    for (case, available, forced) in [
        ("approved", &[("heated-seats", "a=1")][..], false),
        ("forced", &[], true),
    ] {
        let fleet = FleetSide::new(true, Answer::NotEntitled);
        let mut agent = Agent::start(&fleet);
        let seats = image("seats", 'a');
        agent.signals(&[("safe-to-update", "false"), ("a", "1")]);
        agent.take_in(desired(
            "safe",
            &[],
            &[feature(
                "heated-seats",
                &seats,
                '1',
                Some("a=1"),
                false,
                true,
            )],
        ));
        agent.until_in("heated-seats", State::Active).await;
        agent.qm.stand_ins.forget_calls();

        agent.take_in(desired_of(2, "safe", &[], &[], available));
        let report = agent
            .until("the stop waits", |report| {
                report.change == 2 && !report.pending.is_empty()
            })
            .await;

        let inventory = inventory_of(&agent.qm, &report);
        assert_eq!(
            inventory["changes"],
            json!([{
                "id": stop,
                "kind": "feature",
                "target": "heated-seats",
                "summary": "stop heated-seats",
                "state": "awaiting-approval",
                "reason": "device-not-safe",
                "operator": "none",
                "device": "not-safe",
            }]),
            "{case}"
        );
        // The feature keeps running, and is listed as it runs, with its
        // signal while the desired state still tells it.
        let signal = available.first().map(|(_, signal)| *signal);
        assert_eq!(
            report.features,
            [held_stop("heated-seats", signal, '1')],
            "{case}"
        );
        assert_eq!(inventory["features"][0]["state"], "active", "{case}");
        agent.quiet().await;
        assert_eq!(starts_and_stops(&agent.qm), [""; 0], "{case}");
        // Nothing of it is deleted: the inventory alone asked QM of it.
        assert_eq!(agent.qm.calls("podman rmi"), [""; 0], "{case}");
        assert_eq!(agent.qm.calls("podman volume"), [""; 0], "{case}");
        assert!(agent.qm.unit("heated-seats").exists(), "{case}");
        // Nobody is asked for a feature that is still installed.
        assert_eq!(fleet.asked(), [""; 0], "{case}");
        assert_eq!(agent.reports.borrow().clone(), report, "{case}");

        let began = Instant::now();
        if forced {
            // The operator's force needs neither approval.
            agent.take_in(decided_of(2, "safe", &[], &[], available, &[], true));
        } else {
            // The device's approval alone leaves the operator's missing,
            agent.signals(&[("safe-to-update", "true"), ("a", "1")]);
            let report = agent
                .until("the operator's approval is missing", |report| {
                    report.pending.first().map(|change| change.reason.as_str())
                        == Some("operator-approval-missing")
                })
                .await;
            assert_eq!(
                report.features,
                [held_stop("heated-seats", signal, '1')],
                "{case}"
            );
            assert_eq!(starts_and_stops(&agent.qm), [""; 0], "{case}");
            // and the operator's is the second.
            agent.take_in(decided_of(
                2,
                "safe",
                &[],
                &[],
                available,
                &[(stop, "approved")],
                false,
            ));
        }
        agent
            .until_called("systemctl stop heated-seats.service")
            .await;
        let report = agent
            .until("the feature is gone", |report| {
                report.pending.is_empty() && state_of(report, "heated-seats") != Some(State::Active)
            })
            .await;
        assert!(began.elapsed() < SOON, "{case}");
        assert_deleted(&agent.qm, "heated-seats", &seats, case);
        assert_eq!(inventory_of(&agent.qm, &report)["changes"], json!([]));
        if forced {
            assert_eq!(report.features, [], "{case}");
        } else {
            // Its signal is still on, and the release still lists it: the
            // device asks for it as for any feature it does not have.
            let refused = waiting("heated-seats", State::NotEntitled, None, "a=1", None);
            let report = agent.until_in("heated-seats", State::NotEntitled).await;
            assert_eq!(report.features, [refused], "{case}");
            assert_eq!(fleet.asked(), ["heated-seats"], "{case}");
            assert_eq!(agent.qm.calls("podman pull"), [""; 0], "{case}");
        }
    }
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn removes_a_feature_whose_stop_waits_once_its_signal_turned_off_and_stopped_it() {
    let fleet = FleetSide::new(true, Answer::NotEntitled);
    let mut agent = Agent::start(&fleet);
    let seats = image("seats", 'a');
    agent.signals(&[("a", "1")]);
    agent.take_in(desired(
        "safe",
        &[],
        &[feature(
            "heated-seats",
            &seats,
            '1',
            Some("a=1"),
            false,
            true,
        )],
    ));
    agent.until_in("heated-seats", State::Active).await;
    agent.take_in(desired_of(2, "safe", &[], &[], &[("heated-seats", "a=1")]));
    let report = agent
        .until("the stop waits", |report| !report.pending.is_empty())
        .await;
    assert_eq!(report.pending[0].reason, "device-state-unavailable");
    agent.qm.stand_ins.forget_calls();

    // The device's own signal stops it, which needs no approval, and what
    // does not run is removed at once.
    agent.signals(&[("a", "0")]);
    let report = agent
        .until("the feature is gone", |report| {
            report.pending.is_empty() && report.features.is_empty()
        })
        .await;
    assert_eq!(report.change, 2);
    assert_eq!(
        agent.qm.calls("systemctl stop")[0],
        "systemctl stop heated-seats.service"
    );
    assert_deleted(&agent.qm, "heated-seats", &seats, "signal off");
    assert_eq!(fleet.asked(), [""; 0]);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn starts_a_feature_again_whose_start_by_its_signal_failed_until_it_runs() {
    let fleet = FleetSide::new(true, Answer::NotEntitled);
    let mut agent = Agent::start(&fleet);
    let seats = image("seats", 'a');
    agent.signals(&[]);
    agent.take_in(desired(
        "safe",
        &[],
        &[feature(
            "heated-seats",
            &seats,
            '1',
            Some("a=1"),
            true,
            false,
        )],
    ));
    agent.until_in("heated-seats", State::Staged).await;

    // systemd does not start it when the signal turns on, and nothing else
    // changes after that: no signal, no desired state, no connection.
    let start = "systemctl start heated-seats.service";
    agent.qm.stand_ins.answer(start, 1, "");
    agent.signals(&[("a", "1")]);
    agent.until_called(start).await;
    assert_eq!(
        state_of(&agent.reports.borrow(), "heated-seats"),
        Some(State::Staged)
    );
    agent.qm.stand_ins.answer(start, 0, "");
    let report = agent.until_in("heated-seats", State::Active).await;

    assert_eq!(
        report.features,
        [installed("heated-seats", State::Active, Some("a=1"), '1')]
    );
    // What runs is not started again.
    let starts = agent.qm.calls(start).len();
    assert!(starts >= 2, "{:?}", agent.qm.stand_ins.calls());
    agent.quiet().await;
    assert_eq!(agent.qm.calls(start).len(), starts);
}

#[tokio::test(flavor = "multi_thread", worker_threads = 2)]
async fn asks_again_for_a_granted_feature_that_the_next_desired_state_names_no_more() {
    let fleet = FleetSide::new(true, Answer::Granted);
    let mut agent = Agent::start(&fleet);
    let lights = image("lights", 'b');
    // An operator added the feature without pre-staging it, the device was
    // granted it, and its image cannot be pulled.
    agent.qm.stand_ins.answer("podman pull", 1, "");
    agent.signals(&[("b", "1")]);
    agent.take_in(desired_of(
        1,
        "automatic",
        &[],
        &[feature(
            "mood-lights",
            &lights,
            '2',
            Some("b=1"),
            false,
            false,
        )],
        &[],
    ));
    agent.until_in("mood-lights", State::Failed).await;
    assert_eq!(fleet.asked(), ["mood-lights"]);

    // The operator takes the add back: the release still lists the feature,
    // and the grant was for a desired state that named it.
    fleet.answers(Answer::NotEntitled);
    agent.take_in(desired_of(
        2,
        "automatic",
        &[],
        &[],
        &[("mood-lights", "b=1")],
    ));
    let report = agent.until_in("mood-lights", State::NotEntitled).await;

    assert_eq!(
        report.features,
        [waiting(
            "mood-lights",
            State::NotEntitled,
            None,
            "b=1",
            None
        )]
    );
    assert_eq!(fleet.asked(), ["mood-lights"; 2]);
}

#[test]
fn does_not_call_a_feature_staged_whose_unit_systemd_did_not_read() {
    let mut qm = Qm::quick();
    let (seats, newer) = (image("seats", 'a'), image("seats", 'b'));
    let wanted = |image: &str, letter: char| {
        desired(
            "automatic",
            &[],
            &[feature(
                "heated-seats",
                image,
                letter,
                Some("a=1"),
                true,
                false,
            )],
        )
    };

    // systemd cannot read the unit of the first revision: nothing of the
    // feature is in place, and a start would find no unit.
    qm.stand_ins.answer("systemctl daemon-reload", 1, "");
    let report = reconcile(&mut qm, &wanted(&seats, '1'), approval::Device::Approved);
    assert_eq!(report.features.len(), 1, "{:?}", report.features);
    let entry = &report.features[0];
    assert_eq!(
        (entry.state, entry.reason.as_deref()),
        (State::Failed, Some("activation-failed")),
        "{entry:?}"
    );
    assert!(!qm.unit("heated-seats").exists());

    // The next reconcile tries again, and systemd reads the unit.
    qm.stand_ins.answer("systemctl daemon-reload", 0, "");
    let report = reconcile(&mut qm, &wanted(&seats, '1'), approval::Device::Approved);
    assert_eq!(
        report.features,
        [installed("heated-seats", State::Staged, Some("a=1"), '1')]
    );

    // Likewise the next revision: the one in place stays, with its unit.
    qm.stand_ins.answer("systemctl daemon-reload", 1, "");
    let report = reconcile(&mut qm, &wanted(&newer, '2'), approval::Device::Approved);
    let entry = &report.features[0];
    let update = entry.update.as_ref().expect("an update");
    assert_eq!(
        (
            entry.state,
            entry.revision.clone(),
            update.state,
            update.reason.as_deref()
        ),
        (
            State::Staged,
            Some(sha256('1')),
            UpdateState::Failed,
            Some("activation-failed")
        ),
        "{entry:?}"
    );
    let unit = read(&qm.unit("heated-seats"));
    assert!(unit.contains(&format!("Image={seats}\n")), "{unit}");
    qm.stand_ins.answer("systemctl daemon-reload", 0, "");
    let report = reconcile(&mut qm, &wanted(&newer, '2'), approval::Device::Approved);
    assert_eq!(
        report.features,
        [installed("heated-seats", State::Staged, Some("a=1"), '2')]
    );
}

#[test]
fn puts_back_the_units_of_installed_features_lost_with_a_restart_of_the_device() {
    let mut qm = Qm::quick();
    let (scent, seats) = (image("scent", 'a'), image("seats", 'b'));
    let wanted = desired(
        "safe",
        &[],
        &[
            feature("cabin-scent", &scent, '1', None, false, false),
            feature("heated-seats", &seats, '2', Some("a=1"), true, false),
        ],
    );
    let on = holding(true);
    let reconcile = |qm: &mut Qm| {
        qm.stand_ins.forget_calls();
        qm.reconciler
            .reconcile_with(&wanted, Some(BOOTED), &|| approval::Device::NotSafe, &on);
        qm.reconciler.reports().borrow().clone()
    };
    let report = reconcile(&mut qm);
    assert_eq!(state_of(&report, "cabin-scent"), Some(State::Active));
    assert_eq!(state_of(&report, "heated-seats"), Some(State::Active));
    let units = [
        read(&qm.unit("cabin-scent")),
        read(&qm.unit("heated-seats")),
    ];

    // The device restarts: QM's /etc loses the units, and the agent starts
    // again.
    std::fs::remove_file(qm.unit("cabin-scent")).expect("the unit removed");
    std::fs::remove_file(qm.unit("heated-seats")).expect("the unit removed");
    qm.restart();

    let again = reconcile(&mut qm);

    assert_eq!(
        [
            read(&qm.unit("cabin-scent")),
            read(&qm.unit("heated-seats"))
        ],
        units
    );
    // The feature without a signal is started and checked as it ran; the
    // one with a signal is put in place, and its signal starts it.
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart cabin-scent.service",
            "systemctl daemon-reload",
            "systemctl start heated-seats.service",
        ]
    );
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(again.features, report.features);
    assert_eq!(again.pending, []);

    assert_eq!(reconcile(&mut qm).features, report.features);
    assert_eq!(qm.changes(), [""; 0]);
}

#[test]
fn a_features_revision_named_with_another_image_reference_is_the_one_the_agent_holds() {
    let mut qm = Qm::quick();
    let (scent, seats) = (image("scent", 'a'), image("seats", 'b'));
    let of = |scent: &str, seats: &str| {
        desired(
            "safe",
            &[],
            &[
                feature("cabin-scent", scent, '1', None, false, false),
                feature("heated-seats", seats, '2', Some("a=1"), true, false),
            ],
        )
    };
    let on = holding(true);
    let reconcile = |qm: &mut Qm, wanted: &DesiredState| {
        qm.stand_ins.forget_calls();
        qm.reconciler
            .reconcile_with(wanted, Some(BOOTED), &|| approval::Device::NotSafe, &on);
        qm.reconciler.reports().borrow().clone()
    };
    let report = reconcile(&mut qm, &of(&scent, &seats));
    assert_eq!(state_of(&report, "cabin-scent"), Some(State::Active));
    let units = [
        read(&qm.unit("cabin-scent")),
        read(&qm.unit("heated-seats")),
    ];

    // The same revisions, pulled through a registry front from now on.
    let moved = of(
        &format!("reg.example.com/{scent}"),
        &format!("reg.example.com/{seats}"),
    );
    let again = reconcile(&mut qm, &moved);

    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(again.features, report.features);
    assert_eq!(again.pending, []);
    assert_eq!(
        [
            read(&qm.unit("cabin-scent")),
            read(&qm.unit("heated-seats"))
        ],
        units
    );

    // Lost with a restart of the device, the units are put back with the
    // references the agent holds.
    std::fs::remove_file(qm.unit("cabin-scent")).expect("the unit removed");
    std::fs::remove_file(qm.unit("heated-seats")).expect("the unit removed");
    qm.restart();

    let back = reconcile(&mut qm, &moved);

    assert_eq!(
        [
            read(&qm.unit("cabin-scent")),
            read(&qm.unit("heated-seats"))
        ],
        units
    );
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(back.features, report.features);
}

#[test]
fn pulls_a_features_image_of_the_registry_front_with_the_credential_it_asked_for() {
    let pki = common::Pki::new();
    let server = common::CredentialServer::start(&pki);
    server.answer(
        200,
        &common::issued("for-the-feature", common::now() + 24 * 60 * 60),
    );
    let mut qm = Qm::enrolled(&pki);
    qm.record_logins();
    let scent = format!("{}/{}", common::FRONT, image("scent", 'a'));
    let answer = json!({
        "change": 1,
        "release": "r",
        "update_mode": "automatic",
        "os_image": null,
        "apps": [],
        "features": [feature("cabin-scent", &scent, '1', None, false, false)],
        "available_features": [],
        "registry_host": common::FRONT,
        "registry_credential_url": server.url,
    });
    let wanted = desired::parse(answer.to_string().as_bytes()).expect("a desired state");

    let report = reconcile(&mut qm, &wanted, approval::Device::Unavailable);

    assert_eq!(state_of(&report, "cabin-scent"), Some(State::Active));
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {scent}")]);
    let logins = qm.logins();
    assert_eq!(logins.len(), 1);
    let auth = logins[0].auth.as_ref().expect("an auth file");
    assert_eq!(
        auth.content,
        common::auth_for(common::FRONT, common::DID, "for-the-feature")
    );
    assert_eq!(auth.mode, "-rw-------");
    assert_eq!(server.asked().len(), 1);
    assert!(!qm.runtime_dir().join("auth.json").exists());
}
