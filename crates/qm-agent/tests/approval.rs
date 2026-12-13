//! What a device in the update mode `safe` holds back, and when it lets go:
//! the agent's rounds with the host agent and its app reconciler run as in
//! the agent, on a host agent and a device-state service of the test's
//! device, with stand-ins for QM's `podman` and `systemctl` and for the
//! host's `bootc`, `systemctl` and `skopeo`. The test hands the agent its
//! desired state where the fleet service's answer would, and reads what an
//! inventory made at that moment says.

use std::sync::Arc;
use std::time::{Duration, Instant};

use qm_agent::apps::{self, Observer, Reconciler};
use qm_agent::desired::{self, DesiredState};
use qm_agent::host::{self, Reading};
use qm_agent::{features, inventory, metrics, os};
use serde_json::{json, Value};
use testkit::{calls, demo_a_device, digest, pinned, Device, Program, StandIns, DID};
use tokio::sync::{oneshot, watch};
use tokio::task::JoinHandle;

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(100);

/// How long the second approval may take to disturb the device.
const SOON: Duration = Duration::from_secs(10);

/// The app the tests change.
const EXTRA: &str = "ticker-extra";

/// A second app, which the tests of a forced desired state bring in.
const MORE: &str = "ticker-more";

/// What restarts [`EXTRA`].
const RESTART: &str = "systemctl restart ticker-extra.service";

/// The config file of the demo workload, as the app reads it.
const CONFIG_PATH: &str = "/etc/ticker/config.toml";

/// The agent without its way into the fleet: its rounds with the host agent
/// of a device, which drive the OS image, and its app reconciler, both on
/// the desired state the test hands them.
struct Agent {
    wanted: watch::Sender<Option<DesiredState>>,
    reading: watch::Receiver<Reading>,
    apps: watch::Receiver<apps::Report>,
    os: watch::Receiver<os::Report>,
    observer: Observer,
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
    /// Starts the agent's two loops on `device`, with a second between two
    /// rounds, and before the next try to reach a silent host agent.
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
        let reconciling = tokio::spawn(apps::run(reconciler, desired, reading.clone(), fleet));
        Agent {
            wanted,
            reading,
            apps,
            os,
            observer,
            stand_ins: device.stand_ins().clone(),
            tasks: vec![rounds, reconciling],
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// The inventory as the agent would make it now, without the time.
    fn inventory(&self) -> Value {
        let (apps, os) = (self.apps.borrow().clone(), self.os.borrow().clone());
        let desired = inventory::Desired {
            change: apps.change.min(os.change),
            update_mode: self
                .wanted
                .borrow()
                .as_ref()
                .map_or("automatic", |desired| desired.update_mode.name())
                .into(),
            invalid: false,
        };
        inventory::content(
            DID,
            &desired,
            &self.reading.borrow().clone(),
            os.os_update.as_ref(),
            &self.observer.list(&apps.apps),
            &self.observer.features(&apps.features),
            &inventory::pending(&apps, &os),
            &metrics::Entry::default(),
        )
    }

    /// Waits until the inventory is one that `met` accepts, for at most
    /// `limit`, and returns it.
    async fn until(
        &self,
        what: &str,
        limit: Duration,
        mut met: impl FnMut(&Value) -> bool,
    ) -> Value {
        let deadline = Instant::now() + limit;
        loop {
            let inventory = self.inventory();
            if met(&inventory) {
                return inventory;
            }
            assert!(
                Instant::now() < deadline,
                "{what}: not after {limit:?}; the inventory is {inventory:#}, and QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// Has the device run [`EXTRA`] as the revision `1`, in the update mode
    /// `automatic`, and forgets what the stand-ins were called for it.
    async fn runs_the_first_revision(&self) {
        self.take_in(desired(1, "automatic", None, &[extra('a', "one\n", '1')]));
        self.until("the first revision runs", SOON, |inventory| {
            update(inventory)["state"] == "Updated" && update(inventory)["revision"] == sha256('1')
        })
        .await;
        self.stand_ins.forget_calls();
    }

    /// The calls of QM's stand-ins so far that begin with `call`.
    fn called(&self, call: &str) -> Vec<String> {
        self.stand_ins
            .calls()
            .into_iter()
            .filter(|made| made.starts_with(call))
            .collect()
    }

    /// Waits until a stand-in of QM was called with `call`, for at most
    /// `limit`, and returns how long that took.
    async fn until_called(&self, call: &str, limit: Duration) -> Duration {
        let began = Instant::now();
        while self.called(call).is_empty() {
            assert!(
                began.elapsed() < limit,
                "no {call:?} after {limit:?}; the inventory is {:#}, and QM was told {:?}",
                self.inventory(),
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
        began.elapsed()
    }
}

/// A SHA-256 of the one letter `letter`, as the fleet service names a
/// revision.
fn sha256(letter: char) -> String {
    digest(letter)
}

/// The first twelve digits of [`sha256`].
fn short(letter: char) -> String {
    letter.to_string().repeat(12)
}

/// [`EXTRA`] in a desired state: an independent app with the image `image`
/// and one config file of this content, restarted for a config change, as
/// the revision `letter`.
fn extra(image: char, content: &str, letter: char) -> Value {
    json!({
        "name": EXTRA,
        "class": "independent",
        "image": format!("quay.io/ns/{EXTRA}@{}", sha256(image)),
        "config_files": [{"path": CONFIG_PATH, "content": content}],
        "activation": "restart",
        "min_os_version": null,
        "revision": sha256(letter),
        "config_digest": sha256('c'),
    })
}

/// The fleet service's answer to a device that asks for its desired state:
/// with these decisions of the operator, or, for none, as a fleet service
/// answers that knows of no decisions.
fn answer(
    change: u64,
    update_mode: &str,
    os_image: Option<&str>,
    apps: &[Value],
    approvals: Option<&[(&str, &str)]>,
) -> Value {
    let mut answer = json!({
        "change": change,
        "release": "r",
        "update_mode": update_mode,
        "os_image": os_image,
        "apps": apps,
    });
    if let Some(approvals) = approvals {
        answer["approvals"] = approvals
            .iter()
            .map(|(id, decision)| json!({"id": id, "decision": decision}))
            .collect();
    }
    answer
}

/// A desired state as the agent takes one in, of an [`answer`].
fn decided(
    change: u64,
    update_mode: &str,
    os_image: Option<&str>,
    apps: &[Value],
    approvals: Option<&[(&str, &str)]>,
) -> DesiredState {
    let answer = answer(change, update_mode, os_image, apps, approvals);
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

/// A desired state as the agent takes one in after an operator forced it:
/// an [`answer`] with these decisions that carries `force`.
fn forcing(
    change: u64,
    update_mode: &str,
    os_image: Option<&str>,
    apps: &[Value],
    approvals: &[(&str, &str)],
) -> DesiredState {
    let mut answer = answer(change, update_mode, os_image, apps, Some(approvals));
    answer["force"] = true.into();
    desired::parse(answer.to_string().as_bytes()).expect("a desired state that carries force")
}

/// A desired state without a decision of the operator.
fn desired(change: u64, update_mode: &str, os_image: Option<&str>, apps: &[Value]) -> DesiredState {
    decided(change, update_mode, os_image, apps, None)
}

/// The id of the change that brings [`EXTRA`] to the revision `letter`.
fn restart_of(letter: char) -> String {
    format!("app-{EXTRA}-{}", short(letter))
}

/// The id of the change that reboots into the OS image `letter`.
fn reboot_into(letter: char) -> String {
    format!("os-{}", short(letter))
}

/// What the inventory says of the update of [`EXTRA`].
fn update(inventory: &Value) -> &Value {
    inventory["apps"]
        .as_array()
        .and_then(|apps| apps.iter().find(|app| app["name"] == EXTRA))
        .map_or(&Value::Null, |app| &app["update"])
}

/// What the inventory says of the update of the app `name`.
fn update_of<'a>(inventory: &'a Value, name: &str) -> &'a Value {
    inventory["apps"]
        .as_array()
        .and_then(|apps| apps.iter().find(|app| app["name"] == name))
        .map_or(&Value::Null, |app| &app["update"])
}

/// A second app of a desired state, [`MORE`]: an independent app with the
/// image `image` and no config file, as the revision `letter`.
fn more(image: char, letter: char) -> Value {
    json!({
        "name": MORE,
        "class": "independent",
        "image": format!("quay.io/ns/{MORE}@{}", sha256(image)),
        "config_files": [],
        "activation": "restart",
        "min_os_version": null,
        "revision": sha256(letter),
        "config_digest": sha256('c'),
    })
}

/// The entry of the inventory's `changes` with the id `id`, or null.
fn change<'a>(inventory: &'a Value, id: &str) -> &'a Value {
    inventory["changes"]
        .as_array()
        .and_then(|changes| changes.iter().find(|change| change["id"] == id))
        .unwrap_or(&Value::Null)
}

/// The entry of a restart of [`EXTRA`] for the revision `letter` that waits.
fn held_restart(letter: char, state: &str, reason: &str, operator: &str, device: &str) -> Value {
    json!({
        "id": restart_of(letter),
        "kind": "app",
        "target": EXTRA,
        "summary": format!("restart {EXTRA} for revision {}", short(letter)),
        "state": state,
        "reason": reason,
        "operator": operator,
        "device": device,
    })
}

/// The entry of a reboot into the OS image `letter` that waits.
fn held_reboot(letter: char, state: &str, reason: &str, operator: &str, device: &str) -> Value {
    json!({
        "id": reboot_into(letter),
        "kind": "os",
        "target": "os",
        "summary": format!("reboot into {}", short(letter)),
        "state": state,
        "reason": reason,
        "operator": operator,
        "device": device,
    })
}

/// A device with its host agent and its device-state service, which holds
/// `signals`.
fn device_with(signals: &[&str]) -> (Device, Program, Program) {
    let device = demo_a_device();
    let state = device.device_state();
    let host = device.host_agent();
    if !signals.is_empty() {
        device.set(signals);
    }
    (device, state, host)
}

#[tokio::test(flavor = "multi_thread")]
async fn lists_a_held_restart_and_a_held_reboot_with_what_each_would_do_and_why_it_waits() {
    let (device, _state, _host) = device_with(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;

    agent.take_in(desired(
        2,
        "safe",
        Some(&pinned('b')),
        &[extra('b', "two\n", '2')],
    ));

    let inventory = agent
        .until(
            "the restart and the reboot wait",
            Duration::from_secs(20),
            |inventory| {
                inventory["changes"].as_array().map(Vec::len) == Some(2)
                    && inventory["desired_change"] == 2
            },
        )
        .await;
    assert_eq!(
        inventory["changes"],
        json!([
            held_restart(
                '2',
                "AwaitingApproval",
                "device-not-safe",
                "none",
                "not-safe"
            ),
            held_reboot(
                'b',
                "AwaitingApproval",
                "device-not-safe",
                "none",
                "not-safe"
            ),
        ])
    );
    // The app's update and the OS update say the same.
    assert_eq!(
        update(&inventory),
        &json!({
            "state": "AwaitingApproval",
            "reason": null,
            "revision": sha256('2'),
            "failed_revision": null,
        })
    );
    assert_eq!(
        inventory["os_update"],
        json!({
            "state": "AwaitingApproval",
            "digest": digest('b'),
            "reason": null,
            "failed_checks": [],
        })
    );
    // Both are staged, and neither disturbs the device.
    assert_eq!(agent.called("podman pull").len(), 1);
    assert_eq!(agent.called("systemctl restart"), [""; 0]);
    assert_eq!(
        calls(&device, "bootc switch"),
        [format!("bootc switch {}", pinned('b'))]
    );
    assert_eq!(calls(&device, "systemctl reboot"), [""; 0]);
}

#[tokio::test(flavor = "multi_thread")]
async fn lists_the_held_removal_of_a_running_app_and_removes_it_once_both_approved() {
    let (device, _state, _host) = device_with(&["safe-to-update=true"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;
    let removal = format!("app-{EXTRA}-removal");

    agent.take_in(desired(2, "safe", None, &[]));

    let inventory = agent
        .until("the removal waits", SOON, |inventory| {
            !change(inventory, &removal).is_null()
        })
        .await;
    assert_eq!(
        inventory["changes"],
        json!([{
            "id": removal,
            "kind": "app",
            "target": EXTRA,
            "summary": format!("remove {EXTRA}"),
            "state": "AwaitingApproval",
            "reason": "operator-approval-missing",
            "operator": "none",
            "device": "approved",
        }])
    );
    assert_eq!(
        update(&inventory),
        &json!({
            "state": "AwaitingApproval",
            "reason": "removal",
            "revision": null,
            "failed_revision": null,
        })
    );
    assert_eq!(agent.called("systemctl stop"), [""; 0]);

    agent.take_in(decided(
        2,
        "safe",
        None,
        &[],
        Some(&[(&removal, "approved")]),
    ));

    let took = agent
        .until_called("systemctl stop ticker-extra.service", SOON)
        .await;
    assert!(took <= SOON, "stopped after {took:?}");
    let inventory = agent
        .until("the app is gone", SOON, |inventory| {
            inventory["apps"] == json!([])
        })
        .await;
    assert_eq!(inventory["changes"], json!([]));
}

#[tokio::test(flavor = "multi_thread")]
async fn a_forced_desired_state_removes_a_running_app_whose_removal_nobody_approved() {
    let (device, _state, _host) = device_with(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;
    let removal = format!("app-{EXTRA}-removal");

    // Nobody approves: the operator decided nothing, and the device says it
    // is not safe.
    agent.take_in(desired(2, "safe", None, &[]));
    let inventory = agent
        .until("the removal waits", SOON, |inventory| {
            !change(inventory, &removal).is_null()
        })
        .await;
    assert_eq!(
        change(&inventory, &removal),
        &json!({
            "id": removal,
            "kind": "app",
            "target": EXTRA,
            "summary": format!("remove {EXTRA}"),
            "state": "AwaitingApproval",
            "reason": "device-not-safe",
            "operator": "none",
            "device": "not-safe",
        })
    );
    assert_eq!(agent.called("systemctl stop"), [""; 0]);
    let unit = device.units_dir().join(format!("{EXTRA}.container"));
    assert!(unit.exists(), "the unit {unit:?} of the app that runs");

    // The same desired state with force: the app is stopped and removed,
    // whatever the device says.
    agent.take_in(forcing(2, "safe", None, &[], &[]));

    let took = agent
        .until_called("systemctl stop ticker-extra.service", SOON)
        .await;
    assert!(took <= SOON, "stopped after {took:?}");
    let inventory = agent
        .until("the app is gone", SOON, |inventory| {
            inventory["apps"] == json!([])
        })
        .await;
    assert_eq!(inventory["changes"], json!([]));
    assert_eq!(inventory["signals"]["values"]["safe-to-update"], "false");
    assert!(!unit.exists(), "the unit {unit:?} is still there");
}

#[tokio::test(flavor = "multi_thread")]
async fn takes_the_devices_approval_from_safe_to_update_being_true_and_from_no_other_signal() {
    // Each on a device of its own, all at the same time.
    tokio::join!(
        takes_the_devices_word(&["safe-to-update=true"], "approved"),
        takes_the_devices_word(
            &["safe-to-update=true", "door=open", "safe=false"],
            "approved",
        ),
        takes_the_devices_word(&["safe-to-update=TRUE"], "not-safe"),
        takes_the_devices_word(&["safe-to-update=1"], "not-safe"),
        takes_the_devices_word(
            &["safe=true", "safe-to-update-now=true", "update=true"],
            "unavailable",
        ),
        // The last one, which the device approves later.
        takes_the_devices_word(&["safe-to-update=false"], "not-safe"),
    );
}

/// Has a device whose device-state service holds `signals` stage a change
/// the operator approved, and checks that the device `says` so of it: that
/// it restarts the app when it approves, and holds the change back when it
/// does not, until `safe-to-update` is true.
async fn takes_the_devices_word(signals: &[&str], says: &str) {
    let approved = [(restart_of('2'), "approved")];
    let approved: Vec<(&str, &str)> = approved
        .iter()
        .map(|(id, said)| (id.as_str(), *said))
        .collect();
    let wanted = || {
        decided(
            2,
            "safe",
            None,
            &[extra('b', "two\n", '2')],
            Some(&approved),
        )
    };
    let case = format!("with {signals:?}");
    let (device, _state, _host) = device_with(signals);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;

    agent.take_in(wanted());

    if says == "approved" {
        // The operator approved already: nothing is left to wait for.
        agent.until_called(RESTART, SOON).await;
        let inventory = agent
            .until(&case, SOON, |inventory| {
                update(inventory)["state"] == "Updated"
            })
            .await;
        assert_eq!(update(&inventory)["revision"], sha256('2'), "{case}");
        assert_eq!(inventory["changes"], json!([]), "{case}");
        return;
    }
    let reason = if says == "not-safe" {
        "device-not-safe"
    } else {
        "device-state-unavailable"
    };
    let held = held_restart('2', "AwaitingApproval", reason, "approved", says);
    agent
        .until(&case, SOON, |inventory| {
            inventory["changes"] == json!([held])
        })
        .await;
    // Two rounds with the host agent later it still waits.
    tokio::time::sleep(Duration::from_secs(2)).await;
    assert_eq!(agent.inventory()["changes"], json!([held]), "{case}");
    assert_eq!(agent.called("systemctl restart"), [""; 0], "{case}");
    if signals != ["safe-to-update=false"] {
        return;
    }

    // No other signal's name or value is taken for the device's word.
    device.set(&["door=open", "safe=true", "ok-to-update=true", "update=true"]);
    agent
        .until(&case, SOON, |inventory| {
            inventory["signals"]["values"]["ok-to-update"] == "true"
        })
        .await;
    tokio::time::sleep(Duration::from_secs(2)).await;
    assert_eq!(agent.inventory()["changes"], json!([held]), "{case}");
    assert_eq!(agent.called("systemctl restart"), [""; 0], "{case}");

    // Its own, set to true, is the second approval.
    device.set(&["safe-to-update=true"]);
    let took = agent.until_called(RESTART, SOON).await;
    assert!(took <= SOON, "restarted after {took:?}");
    let inventory = agent
        .until(&case, SOON, |inventory| {
            update(inventory)["state"] == "Updated"
        })
        .await;
    assert_eq!(update(&inventory)["revision"], sha256('2'));
    assert_eq!(inventory["changes"], json!([]));
}

/// A device whose agent holds a change, with the programs of it that run.
struct Waiting {
    case: &'static str,
    device: Device,
    state: Option<Program>,
    host: Option<Program>,
    agent: Agent,
}

#[tokio::test(flavor = "multi_thread")]
async fn keeps_a_change_waiting_while_the_signals_are_unknown_or_safe_to_update_was_never_set() {
    let approved = [(restart_of('2'), "approved")];
    let approved: Vec<(&str, &str)> = approved
        .iter()
        .map(|(id, said)| (id.as_str(), *said))
        .collect();
    let held = held_restart(
        '2',
        "AwaitingApproval",
        "device-state-unavailable",
        "approved",
        "unavailable",
    );

    // A device whose device-state service stopped, one whose service holds
    // no signal, and one whose host agent does not answer at all.
    let stopped = {
        let (device, state, host) = device_with(&[]);
        drop(state);
        (device, None, Some(host))
    };
    let never_set = {
        let (device, state, host) = device_with(&[]);
        (device, Some(state), Some(host))
    };
    let silent = (demo_a_device(), None, None);
    // The three at the same time: each stages the change the operator
    // approved, and holds it back.
    let holds_back =
        async |case: &'static str,
               (device, state, host): (Device, Option<Program>, Option<Program>)| {
            let agent = Agent::start(&device);
            agent.runs_the_first_revision().await;
            agent.take_in(decided(
                2,
                "safe",
                None,
                &[extra('b', "two\n", '2')],
                Some(&approved),
            ));
            agent
                .until(case, SOON, |inventory| {
                    inventory["changes"] == json!([held])
                })
                .await;
            Waiting {
                case,
                device,
                state,
                host,
                agent,
            }
        };
    let (stopped, never_set, silent) = tokio::join!(
        holds_back("the service stopped", stopped),
        holds_back("never set", never_set),
        holds_back("a silent host agent", silent),
    );
    let mut devices = [stopped, never_set, silent];

    // Through four rounds with the host agent, two tries to reach the silent
    // one, and whatever the operator approved.
    let until = Instant::now() + Duration::from_secs(4);
    while Instant::now() < until {
        for Waiting { case, agent, .. } in &devices {
            assert_eq!(agent.called("systemctl restart"), [""; 0], "{case}");
        }
        tokio::time::sleep(POLL).await;
    }
    for Waiting { case, agent, .. } in &devices {
        let inventory = agent.inventory();
        assert_eq!(inventory["changes"], json!([held]), "{case}");
        assert_eq!(update(&inventory)["state"], "AwaitingApproval", "{case}");
        // A service that holds no signal is known, and says nothing.
        let signals = match *case {
            "never set" => json!({"state": "Known", "values": {}}),
            "the service stopped" => {
                json!({"state": "Unknown", "reason": "device-state-unavailable"})
            }
            _ => json!({"state": "Unknown", "reason": "host-agent-unreachable"}),
        };
        assert_eq!(inventory["signals"], signals, "{case}");
    }

    // Once the signal is there and true, the change is activated, on the
    // three at the same time again.
    let lets_go = async |waiting: &mut Waiting| {
        let Waiting {
            case,
            device,
            state,
            host,
            agent,
        } = waiting;
        if state.is_none() {
            *state = Some(device.device_state());
        }
        if host.is_none() {
            *host = Some(device.host_agent());
        }
        device.set(&["safe-to-update=true"]);
        agent.until_called(RESTART, SOON).await;
        let inventory = agent
            .until(case, SOON, |inventory| {
                update(inventory)["state"] == "Updated"
            })
            .await;
        assert_eq!(inventory["changes"], json!([]), "{case}");
        assert_eq!(update(&inventory)["revision"], sha256('2'), "{case}");
    };
    let [stopped, never_set, silent] = &mut devices;
    tokio::join!(lets_go(stopped), lets_go(never_set), lets_go(silent));
}

#[tokio::test(flavor = "multi_thread")]
async fn activates_a_change_within_ten_seconds_of_the_second_approval_whichever_came_first() {
    // Each order on a device of its own, both at the same time.
    tokio::join!(
        activates_on_the_second_approval("the device's"),
        activates_on_the_second_approval("the operator's"),
    );
}

/// Has a device hold a restart and a reboot with one approval, and checks
/// that both are activated within ten seconds of the other one, which is
/// `second`: "the device's" or "the operator's".
async fn activates_on_the_second_approval(second: &str) {
    let approved = [
        (restart_of('2'), "approved"),
        (reboot_into('b'), "approved"),
    ];
    let approved: Vec<(&str, &str)> = approved
        .iter()
        .map(|(id, said)| (id.as_str(), *said))
        .collect();
    let apps = [extra('b', "two\n", '2')];
    let os_image = pinned('b');
    let with_decisions = || decided(2, "safe", Some(&os_image), &apps, Some(&approved));
    let without = || decided(2, "safe", Some(&os_image), &apps, Some(&[]));

    let signal = if second == "the device's" {
        "safe-to-update=false"
    } else {
        "safe-to-update=true"
    };
    let (device, _state, _host) = device_with(&[signal]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;

    // The first approval alone moves nothing.
    let (reason, operator, says) = if second == "the device's" {
        agent.take_in(with_decisions());
        ("device-not-safe", "approved", "not-safe")
    } else {
        agent.take_in(without());
        ("operator-approval-missing", "none", "approved")
    };
    let waiting = json!([
        held_restart('2', "AwaitingApproval", reason, operator, says),
        held_reboot('b', "AwaitingApproval", reason, operator, says),
    ]);
    agent
        .until(second, Duration::from_secs(20), |inventory| {
            inventory["changes"] == waiting
        })
        .await;
    tokio::time::sleep(Duration::from_secs(2)).await;
    assert_eq!(agent.inventory()["changes"], waiting, "{second}");
    assert_eq!(agent.called("systemctl restart"), [""; 0], "{second}");
    assert_eq!(calls(&device, "systemctl reboot"), [""; 0], "{second}");

    // The second one does, in either order.
    let began = Instant::now();
    if second == "the device's" {
        device.set(&["safe-to-update=true"]);
    } else {
        agent.take_in(with_decisions());
    }
    agent.until_called(RESTART, SOON).await;
    while calls(&device, "systemctl reboot").is_empty() {
        assert!(
            began.elapsed() < SOON,
            "{second}: no reboot after {SOON:?}; the inventory is {:#}",
            agent.inventory()
        );
        tokio::time::sleep(POLL).await;
    }
    assert!(began.elapsed() <= SOON, "{second}: {:?}", began.elapsed());

    // Neither is pending any more, and each takes its usual course.
    let inventory = agent
        .until(second, SOON, |inventory| {
            inventory["changes"] == json!([])
                && update(inventory)["state"] == "Updated"
                && inventory["os_update"]["state"] == "Activating"
        })
        .await;
    assert_eq!(update(&inventory)["revision"], sha256('2'), "{second}");
    assert_eq!(inventory["os_update"]["digest"], digest('b'), "{second}");
    assert_eq!(agent.called(RESTART).len(), 1, "{second}");
    assert_eq!(calls(&device, "systemctl reboot").len(), 1, "{second}");
}

#[tokio::test(flavor = "multi_thread")]
async fn a_denied_change_stays_staged_until_it_is_approved_or_leaves_the_desired_state() {
    let (device, _state, _host) = device_with(&["safe-to-update=true"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;
    let second = [extra('b', "two\n", '2')];
    let decision = |change: u64, apps: &[Value], of: char, decision: &str| {
        let id = restart_of(of);
        decided(change, "safe", None, apps, Some(&[(&id, decision)]))
    };

    agent.take_in(decision(2, &second, '2', "denied"));

    let denied = held_restart('2', "Denied", "operator-denied", "denied", "approved");
    let inventory = agent
        .until("the change is denied", SOON, |inventory| {
            inventory["changes"] == json!([denied])
        })
        .await;
    assert_eq!(
        update(&inventory),
        &json!({
            "state": "Denied",
            "reason": null,
            "revision": sha256('2'),
            "failed_revision": null,
        })
    );
    // It stays staged and denied, with the device's approval given.
    let until = Instant::now() + Duration::from_secs(5);
    while Instant::now() < until {
        assert_eq!(agent.called("systemctl restart"), [""; 0]);
        tokio::time::sleep(POLL).await;
    }
    let inventory = agent.inventory();
    assert_eq!(inventory["changes"], json!([denied]));
    assert_eq!(update(&inventory)["state"], "Denied");
    assert_eq!(agent.called("podman pull").len(), 1);

    // An approval takes the denial back.
    agent.take_in(decision(2, &second, '2', "approved"));
    agent.until_called(RESTART, SOON).await;
    let inventory = agent
        .until("the approved change runs", SOON, |inventory| {
            update(inventory)["state"] == "Updated"
        })
        .await;
    assert_eq!(update(&inventory)["revision"], sha256('2'));
    assert_eq!(inventory["changes"], json!([]));
    agent.stand_ins.forget_calls();

    // A denied change the desired state asks for no more is gone, and the
    // revision named in its place is a change nobody decided yet.
    let third = [extra('d', "three\n", '3')];
    agent.take_in(decision(3, &third, '3', "denied"));
    let denied = held_restart('3', "Denied", "operator-denied", "denied", "approved");
    agent
        .until("the next change is denied", SOON, |inventory| {
            inventory["changes"] == json!([denied])
        })
        .await;

    let fourth = [extra('e', "four\n", '4')];
    agent.take_in(decision(4, &fourth, '3', "denied"));

    let undecided = held_restart(
        '4',
        "AwaitingApproval",
        "operator-approval-missing",
        "none",
        "approved",
    );
    let inventory = agent
        .until("another revision waits undecided", SOON, |inventory| {
            inventory["changes"] == json!([undecided])
        })
        .await;
    assert_eq!(update(&inventory)["state"], "AwaitingApproval");
    assert_eq!(update(&inventory)["revision"], sha256('4'));
    assert_eq!(agent.called("systemctl restart"), [""; 0]);
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_for_no_approval_in_automatic_mode_for_what_restarts_nothing_and_for_a_return() {
    let (device, _state, _host) = device_with(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;
    let reloaded = |content: &str, letter: char| {
        let mut app = extra('b', content, letter);
        app["activation"] = "reload".into();
        app
    };

    // In automatic mode an image change restarts the app at once, whatever
    // the device says of itself.
    agent.take_in(desired(2, "automatic", None, &[reloaded("two\n", '2')]));
    agent.until_called(RESTART, SOON).await;
    let inventory = agent
        .until("the image change runs", SOON, |inventory| {
            update(inventory)["state"] == "Updated" && update(inventory)["revision"] == sha256('2')
        })
        .await;
    assert_eq!(inventory["changes"], json!([]));
    assert_eq!(inventory["signals"]["values"]["safe-to-update"], "false");
    agent.stand_ins.forget_calls();

    // In safe mode a change that restarts nothing proceeds.
    agent.take_in(desired(3, "safe", None, &[reloaded("three\n", '3')]));
    let inventory = agent
        .until("the config change is reloaded", SOON, |inventory| {
            assert_eq!(inventory["changes"], json!([]));
            update(inventory)["state"] == "Updated" && update(inventory)["revision"] == sha256('3')
        })
        .await;
    assert_eq!(inventory["update_mode"], "safe");
    assert_eq!(
        agent.called("podman kill"),
        [format!("podman kill --signal=SIGHUP {EXTRA}")]
    );
    assert_eq!(agent.called("systemctl restart"), [""; 0]);
    agent.stand_ins.forget_calls();

    // And so does the return from a revision that is not healthy, with the
    // restart it takes: the health check fails until the app is restarted.
    device
        .stand_ins()
        .answer("podman healthcheck run", 1, "unhealthy");
    agent.take_in(desired(4, "safe", None, &[reloaded("four\n", '4')]));
    let mut restarted = false;
    let inventory = agent
        .until(
            "the app returned to the revision before",
            Duration::from_secs(20),
            |inventory| {
                assert_eq!(inventory["changes"], json!([]));
                if !restarted && !agent.called(RESTART).is_empty() {
                    restarted = true;
                    device.stand_ins().answer("podman healthcheck run", 0, "");
                }
                update(inventory)["state"] == "RolledBack"
            },
        )
        .await;
    assert_eq!(update(&inventory)["failed_revision"], sha256('4'));
    assert_eq!(agent.called(RESTART).len(), 1);
    assert_eq!(inventory["changes"], json!([]));
}

#[tokio::test(flavor = "multi_thread")]
async fn activates_every_held_and_later_change_of_a_desired_state_that_carries_force_and_marks_each_as_forced(
) {
    let (device, _state, _host) = device_with(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;

    // Nobody approves: the operator decided nothing, and the device says it
    // is not safe.
    agent.take_in(desired(2, "safe", None, &[extra('b', "two\n", '2')]));
    let waiting = held_restart(
        '2',
        "AwaitingApproval",
        "device-not-safe",
        "none",
        "not-safe",
    );
    agent
        .until("the restart waits", SOON, |inventory| {
            inventory["changes"] == json!([waiting])
        })
        .await;
    assert_eq!(agent.called("systemctl restart"), [""; 0]);

    // The next desired state carries force, and names a second app whose
    // image takes seconds to pull: that one is staged after the first was
    // activated.
    let pull_more = format!("podman pull quay.io/ns/{MORE}@{}", sha256('d'));
    let restart_more = format!("systemctl restart {MORE}.service");
    device
        .stand_ins()
        .answer_after(&pull_more, Duration::from_secs(3), 0, "");
    let both = [extra('b', "two\n", '2'), more('d', '7')];
    agent.take_in(forcing(3, "safe", None, &both, &[]));

    let took = agent.until_called(RESTART, SOON).await;
    assert!(took <= SOON, "restarted after {took:?}");
    let inventory = agent
        .until("the forced change runs", SOON, |inventory| {
            update(inventory)["state"] == "Updated" && update(inventory)["revision"] == sha256('2')
        })
        .await;
    assert_eq!(
        update(&inventory),
        &json!({
            "state": "Updated",
            "reason": null,
            "revision": sha256('2'),
            "failed_revision": null,
            "forced": true,
        })
    );
    assert_eq!(change(&inventory, &restart_of('2')), &Value::Null);
    assert_eq!(inventory["signals"]["values"]["safe-to-update"], "false");

    // The second app never waits: it is restarted as soon as it is staged.
    let more_change = format!("app-{MORE}-{}", short('7'));
    let inventory = agent
        .until(
            "the app that was staged later runs",
            Duration::from_secs(20),
            |inventory| {
                assert_eq!(change(inventory, &more_change), &Value::Null);
                let state = &update_of(inventory, MORE)["state"];
                assert!(
                    state != "AwaitingApproval" && state != "Denied",
                    "{inventory:#}"
                );
                state == "Updated"
            },
        )
        .await;
    assert_eq!(
        update_of(&inventory, MORE),
        &json!({
            "state": "Updated",
            "reason": null,
            "revision": sha256('7'),
            "failed_revision": null,
            "forced": true,
        })
    );
    assert_eq!(inventory["changes"], json!([]));
    assert_eq!(update(&inventory)["forced"], true);
    let made = agent.stand_ins.calls();
    let at = |call: &str| made.iter().position(|made| made == call);
    assert!(
        at(RESTART) < at(&pull_more) || at(RESTART) < at(&restart_more),
        "{made:?}"
    );
    assert!(at(&pull_more) < at(&restart_more), "{made:?}");
    assert_eq!(agent.called(RESTART).len(), 1);
    assert_eq!(agent.called(&restart_more).len(), 1);

    // An agent that starts again on what this one kept says the same of
    // both, and restarts neither.
    drop(agent);
    let agent = Agent::start(&device);
    agent.stand_ins.forget_calls();
    agent.take_in(forcing(3, "safe", None, &both, &[]));
    let inventory = agent
        .until("the agent that started again reports", SOON, |inventory| {
            update(inventory)["state"] == "Updated"
                && update_of(inventory, MORE)["state"] == "Updated"
        })
        .await;
    assert_eq!(update(&inventory)["forced"], true);
    assert_eq!(update_of(&inventory, MORE)["forced"], true);
    assert_eq!(agent.called("systemctl restart"), [""; 0]);

    // The desired state after it comes without force: its change waits, and
    // is not forced. The app it leaves alone is still the one that was.
    agent.take_in(desired(
        4,
        "safe",
        None,
        &[extra('e', "three\n", '3'), more('d', '7')],
    ));
    let waiting = held_restart(
        '3',
        "AwaitingApproval",
        "device-not-safe",
        "none",
        "not-safe",
    );
    let inventory = agent
        .until("the next change waits", SOON, |inventory| {
            inventory["changes"] == json!([waiting])
        })
        .await;
    assert_eq!(
        update(&inventory),
        &json!({
            "state": "AwaitingApproval",
            "reason": null,
            "revision": sha256('3'),
            "failed_revision": null,
        })
    );
    assert_eq!(update_of(&inventory, MORE)["forced"], true);
    tokio::time::sleep(Duration::from_secs(3)).await;
    assert_eq!(agent.inventory()["changes"], json!([waiting]));
    assert_eq!(agent.called("systemctl restart"), [""; 0]);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_forced_desired_state_reboots_into_a_held_image_marks_the_os_update_and_leaves_a_denied_change_denied(
) {
    let (device, _state, _host) = device_with(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.runs_the_first_revision().await;
    let restart = restart_of('2');
    let decisions = [(restart.as_str(), "denied")];
    let apps = [extra('b', "two\n", '2')];
    let os_image = pinned('b');

    agent.take_in(decided(2, "safe", Some(&os_image), &apps, Some(&decisions)));
    let denied = held_restart('2', "Denied", "device-not-safe", "denied", "not-safe");
    let waiting = json!([
        denied,
        held_reboot(
            'b',
            "AwaitingApproval",
            "device-not-safe",
            "none",
            "not-safe"
        ),
    ]);
    agent
        .until(
            "the restart is denied and the reboot waits",
            Duration::from_secs(20),
            |inventory| inventory["changes"] == waiting,
        )
        .await;
    assert_eq!(calls(&device, "systemctl reboot"), [""; 0]);

    // The same desired state with force: the reboot nobody approved is
    // issued, and the restart an operator denied is not.
    let began = Instant::now();
    agent.take_in(forcing(2, "safe", Some(&os_image), &apps, &decisions));
    while calls(&device, "systemctl reboot").is_empty() {
        assert!(
            began.elapsed() < SOON,
            "no reboot after {SOON:?}; the inventory is {:#}",
            agent.inventory()
        );
        tokio::time::sleep(POLL).await;
    }
    let inventory = agent
        .until("the reboot is under way", SOON, |inventory| {
            inventory["os_update"]["state"] == "Activating"
                && inventory["changes"] == json!([denied])
        })
        .await;
    assert_eq!(inventory["os_update"]["digest"], digest('b'));
    assert_eq!(inventory["os_update"]["forced"], true);
    assert_eq!(
        update(&inventory),
        &json!({
            "state": "Denied",
            "reason": null,
            "revision": sha256('2'),
            "failed_revision": null,
        })
    );
    tokio::time::sleep(Duration::from_secs(3)).await;
    let inventory = agent.inventory();
    assert_eq!(inventory["changes"], json!([denied]));
    assert_eq!(inventory["os_update"]["forced"], true);
    assert_eq!(agent.called("systemctl restart"), [""; 0]);
    assert_eq!(calls(&device, "systemctl reboot").len(), 1);
}
