//! The features of a desired state on the state directory and the units
//! directory of one test, with stand-ins for `podman` and `systemctl`: which
//! of them the reconciler installs, which of those it starts, and what the
//! inventory says of each.

use qm_agent::approval;
use qm_agent::apps::{Observer, Report, Update, UpdateState};
use qm_agent::desired::{self, DesiredState};
use qm_agent::features::{Entry, State};
use qm_agent::host::Reading;
use qm_agent::inventory;
use serde_json::{json, Value};

mod common;
use common::{health_check, image, read, sha256, Qm, BOOTED, CONFIG_PATH};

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
    let answer = json!({
        "change": 1,
        "release": "r",
        "update_mode": update_mode,
        "os_image": null,
        "apps": apps,
        "approvals": [],
        "features": features,
        "available_features": [],
    });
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
            unit.starts_with("# Written by the QM agent"),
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
        assert_eq!(inventory["features"][0]["state"], "Active", "{mode}");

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
            "state": "Updated",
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
                "state": "Active",
                "reason": null,
                "signal": null,
                "revision": sha256('1'),
                "update": update('1'),
                "unit_state": "active",
                "health": "healthy",
            },
            {
                "name": "heated-seats",
                "state": "Staged",
                "reason": null,
                "signal": "a=1",
                "revision": sha256('2'),
                "update": update('2'),
                "unit_state": "inactive",
                "health": "none",
            },
            {
                "name": "mood-lights",
                "state": "Staged",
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
            "state": "Failed",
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
