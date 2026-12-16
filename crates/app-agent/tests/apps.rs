//! The app reconciler on a state directory and a units directory of one
//! test, with stand-ins for `podman` and `systemctl`: what it pulls, writes
//! and restarts for a desired state, and what it says of each app. And the
//! agent as a program, which runs it.

use std::thread;
use std::time::{Duration, Instant};

use app_agent::approval;
use app_agent::apps::{Entry, Observer, Update, UpdateState};
use app_agent::desired::{self, DesiredState};
use serde_json::{json, Value};
use testkit::{event, Device};

mod common;
use common::{
    auth_for, calls_of, config_digest, first, health_check, image, issued, now, read, sha256,
    Asked, AuthFile, CredentialServer, Login, Pki, Qm, BOOTED, CONFIG_PATH, DID, FRONT,
};

/// An app of a desired state: the independent `ticker-extra` with an image
/// or the platform-bound `ticker` without one, with one config file of this
/// content, restarted for a config change, as the revision `letter`.
fn app(name: &str, image: Option<&str>, content: &str, letter: char) -> Value {
    json!({
        "name": name,
        "class": if image.is_some() { "independent" } else { "platform-bound" },
        "image": image,
        "config_files": [{"path": CONFIG_PATH, "content": content}],
        "activation": "restart",
        "min_os_version": null,
        "revision": sha256(letter),
        "config_digest": config_digest(letter),
    })
}

/// `app` with the key `key` set to `value`.
fn with(mut app: Value, key: &str, value: Value) -> Value {
    app[key] = value;
    app
}

/// The desired state with these apps, as the agent takes one in.
fn desired(update_mode: &str, apps: &[Value]) -> DesiredState {
    let answer = json!({
        "change": 1,
        "release": "r",
        "update_mode": update_mode,
        "os_image": null,
        "apps": apps,
    });
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

fn automatic(apps: &[Value]) -> DesiredState {
    desired("automatic", apps)
}

/// The entry of the app `name`.
fn entry<'a>(entries: &'a [Entry], name: &str) -> &'a Entry {
    entries
        .iter()
        .find(|entry| entry.name == name)
        .unwrap_or_else(|| panic!("no entry for {name} in {entries:?}"))
}

/// The update of a revision that is the one running.
fn updated(letter: char) -> Option<Update> {
    Some(Update {
        state: UpdateState::Updated,
        reason: None,
        revision: Some(sha256(letter)),
        failed_revision: None,
        forced: false,
    })
}

/// The update of the revision `letter` that was not healthy in time, after
/// which the app is in `state`.
fn unhealthy(state: UpdateState, letter: char) -> Option<Update> {
    Some(Update {
        state,
        reason: Some("health-check-failed".into()),
        revision: Some(sha256(letter)),
        failed_revision: Some(sha256(letter)),
        forced: false,
    })
}

/// The update of the revision `letter` that failed for `reason` before it
/// ran.
fn failed(reason: &str, letter: char) -> Option<Update> {
    Some(Update {
        state: UpdateState::Failed,
        reason: Some(reason.into()),
        revision: Some(sha256(letter)),
        failed_revision: None,
        forced: false,
    })
}

/// The update of the revision `letter` that is staged and held.
fn awaiting(letter: char) -> Option<Update> {
    Some(Update {
        state: UpdateState::AwaitingApproval,
        reason: None,
        revision: Some(sha256(letter)),
        failed_revision: None,
        forced: false,
    })
}

/// Reconciles `desired`, whose revision failed with `entries`, four more
/// times, the last after the agent started again: the entries are the same
/// and nothing is pulled or told to systemd.
fn assert_not_tried_again(qm: &mut Qm, desired: &DesiredState, entries: &[Entry]) {
    qm.stand_ins.forget_calls();
    for time in 1..=4 {
        if time == 4 {
            qm.restart();
        }
        let again = qm.reconcile(desired);
        assert_eq!(again, entries, "time {time}");
        assert_eq!(qm.calls("podman pull"), [""; 0], "time {time}");
        assert_eq!(qm.changes(), [""; 0], "time {time}");
    }
}

/// Makes a directory one that nothing can be written into or deleted from,
/// or one that can again.
fn set_writable(dir: &std::path::Path, writable: bool) {
    use std::os::unix::fs::PermissionsExt;
    let mode = if writable { 0o755 } else { 0o555 };
    std::fs::set_permissions(dir, std::fs::Permissions::from_mode(mode))
        .unwrap_or_else(|err| panic!("{}: {err}", dir.display()));
}

/// Copies the directory `from` with everything below it to `to`.
fn copy_dir(from: &std::path::Path, to: &std::path::Path) {
    std::fs::create_dir_all(to).unwrap_or_else(|err| panic!("{}: {err}", to.display()));
    for entry in std::fs::read_dir(from).unwrap_or_else(|err| panic!("{}: {err}", from.display())) {
        let entry = entry.expect("an entry");
        let (path, copy) = (entry.path(), to.join(entry.file_name()));
        if path.is_dir() {
            copy_dir(&path, &copy);
        } else {
            std::fs::copy(&path, &copy).unwrap_or_else(|err| panic!("{}: {err}", path.display()));
        }
    }
}

#[test]
fn stages_an_independent_app_with_one_pull_before_anything_of_systemd_and_does_nothing_twice() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let wanted = automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "message = \"one\"\n",
        '1',
    )]);

    let entries = qm.reconcile(&wanted);

    let calls = qm.stand_ins.calls();
    assert_eq!(
        qm.calls("podman pull"),
        [format!("podman pull {extra}")],
        "{calls:?}"
    );
    let pulled = first(&calls, "podman pull").expect("a pull");
    let systemd = first(&calls, "systemctl").expect("a call of systemctl");
    assert!(pulled < systemd, "{calls:?}");
    assert_eq!(
        read(&qm.config_file("ticker-extra", CONFIG_PATH)),
        "message = \"one\"\n"
    );
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.class, "independent");
    assert_eq!(extra_entry.revision, Some(sha256('1')));
    assert_eq!(extra_entry.update, updated('1'));

    // The same desired state again finds the revision running.
    qm.stand_ins.forget_calls();
    let again = qm.reconcile(&wanted);
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(again, entries);
}

#[test]
fn gives_up_on_an_image_after_three_pulls_and_leaves_the_running_revision_alone() {
    // The first wait before a retry, as `--pull-retry-seconds 1` sets it.
    let mut qm = Qm::new(Duration::from_secs(1));
    let (one, two, three) = (
        image("ticker-extra", 'a'),
        image("ticker-extra", 'b'),
        image("ticker-extra", 'c'),
    );
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    let unit = read(&qm.unit("ticker-extra"));
    qm.stand_ins.forget_calls();
    qm.stand_ins
        .answer(&format!("podman pull {two}"), 125, "manifest unknown");
    let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);

    // When each pull was first seen in the stand-ins' record.
    let mut seen: Vec<Instant> = Vec::new();
    let stand_ins = qm.stand_ins.clone();
    let reconciler = &mut qm.reconciler;
    let entries = thread::scope(|scope| {
        let run = scope.spawn(|| {
            reconciler.reconcile(&second, Some(BOOTED), &|| approval::Device::Unavailable)
        });
        loop {
            // Asked before the record is read: the look after the reconcile
            // ended sees a pull it made just before.
            let ended = run.is_finished();
            let pulls = calls_of(&stand_ins, "podman pull").len();
            while seen.len() < pulls {
                seen.push(Instant::now());
            }
            if ended {
                break;
            }
            thread::sleep(Duration::from_millis(5));
        }
        run.join().expect("the reconcile")
    });

    let pull = format!("podman pull {two}");
    assert_eq!(qm.calls("podman pull"), vec![pull; 3]);
    assert_eq!(seen.len(), 3, "the pulls were not seen one by one");
    let (first_wait, second_wait) = (seen[1] - seen[0], seen[2] - seen[1]);
    assert!(
        first_wait >= Duration::from_millis(900) && first_wait <= Duration::from_millis(1700),
        "the second pull came {first_wait:?} after the first"
    );
    assert!(
        second_wait >= Duration::from_millis(1900) && second_wait <= Duration::from_millis(2700),
        "the third pull came {second_wait:?} after the second"
    );
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, failed("pull-failed", '2'));
    // What runs is what ran: its unit, its config, and nothing was told to
    // systemd.
    assert_eq!(extra_entry.revision, Some(sha256('1')));
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");

    assert_not_tried_again(&mut qm, &second, &entries);

    // Another revision is tried.
    let third = automatic(&[app("ticker-extra", Some(&three), "three\n", '3')]);
    let entries = qm.reconcile(&third);
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {three}")]);
    assert_eq!(entry(&entries, "ticker-extra").update, updated('3'));
    assert!(read(&qm.unit("ticker-extra")).contains(&three));
}

#[test]
fn keeps_the_running_revision_and_the_one_before_and_removes_what_is_older() {
    let mut qm = Qm::quick();
    let images = [
        image("ticker-extra", 'a'),
        image("ticker-extra", 'b'),
        image("ticker-extra", 'c'),
    ];
    for (image, letter) in images.iter().zip(['1', '2', '3']) {
        let content = format!("revision {letter}\n");
        let entries = qm.reconcile(&automatic(&[app(
            "ticker-extra",
            Some(image),
            &content,
            letter,
        )]));
        assert_eq!(entry(&entries, "ticker-extra").update, updated(letter));
        if letter == '2' {
            assert_eq!(qm.calls("podman rmi"), [""; 0], "after two revisions");
        }
    }

    assert_eq!(
        qm.calls("podman rmi"),
        [format!("podman rmi {}", images[0])]
    );
    assert_eq!(
        qm.kept_configs("ticker-extra", CONFIG_PATH),
        ["revision 2\n", "revision 3\n"]
    );
    assert_eq!(
        read(&qm.config_file("ticker-extra", CONFIG_PATH)),
        "revision 3\n"
    );
}

#[test]
fn decides_each_app_without_regard_to_the_others() {
    let mut qm = Qm::quick();
    let unreachable = image("a", 'a');
    let newer = image("b", 'b');
    qm.stand_ins
        .answer(&format!("podman pull {unreachable}"), 125, "");
    qm.reconcile(&automatic(&[app("ticker", None, "one\n", '1')]));
    qm.stand_ins.forget_calls();

    let entries = qm.reconcile(&automatic(&[
        app("a", Some(&unreachable), "a\n", '4'),
        with(
            app("b", Some(&newer), "b\n", '5'),
            "min_os_version",
            "2.1".into(),
        ),
        app("ticker", None, "two\n", '2'),
    ]));

    let failed = entry(&entries, "a").update.clone().expect("an update");
    assert_eq!(
        (failed.state, failed.reason.as_deref()),
        (UpdateState::Failed, Some("pull-failed"))
    );
    let blocked = entry(&entries, "b").update.clone().expect("an update");
    assert_eq!(blocked.state, UpdateState::Blocked);
    assert_eq!(qm.calls(&format!("podman pull {newer}")), [""; 0]);
    let changed = entry(&entries, "ticker");
    assert_eq!(changed.update, updated('2'));
    assert_eq!(changed.revision, Some(sha256('2')));
    assert_eq!(read(&qm.config_file("ticker", CONFIG_PATH)), "two\n");
    assert_eq!(qm.changes(), ["systemctl restart ticker.service"]);
}

#[test]
fn an_image_change_writes_the_unit_then_reloads_systemd_then_restarts_the_app() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    // The unit of the app the OS image holds, which is not the agent's.
    let baked = "[Container]\nContainerName=ticker\nImage=localhost/fleet-ticker:latest\n";
    std::fs::write(qm.unit("ticker"), baked).expect("the baked unit");
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    assert!(read(&qm.unit("ticker-extra")).contains(&format!("Image={one}\n")));
    qm.stand_ins.forget_calls();

    let unit = qm.unit("ticker-extra");
    let second = automatic(&[
        app("ticker-extra", Some(&two), "one\n", '2'),
        // An image in the desired state of an app the OS image holds.
        with(
            app("ticker", Some(&image("ticker", 'f')), "baked\n", '7'),
            "class",
            "platform-bound".into(),
        ),
    ]);
    let entries = qm.reconcile_and_check_during(&second, "systemctl daemon-reload", |stand_ins| {
        // systemd reads the units again when the new one is written, and
        // nothing was restarted before.
        assert!(read(&unit).contains(&format!("Image={two}\n")));
        assert_eq!(first(&stand_ins.calls(), "systemctl restart"), None);
    });

    let written = read(&unit);
    assert!(written.contains("[Container]\n"), "{written}");
    assert!(
        written.contains("ContainerName=ticker-extra\n"),
        "{written}"
    );
    assert!(!written.contains(&one), "{written}");
    let shown = format!(
        "Volume={}:{CONFIG_PATH}:ro\n",
        qm.config_file("ticker-extra", CONFIG_PATH).display()
    );
    assert!(written.contains(&shown), "{written}");
    let calls = qm.stand_ins.calls();
    let reloaded = first(&calls, "systemctl daemon-reload").expect("a daemon-reload");
    let restarted =
        first(&calls, "systemctl restart ticker-extra.service").expect("a restart of the app");
    assert!(reloaded < restarted, "{calls:?}");
    assert_eq!(entry(&entries, "ticker-extra").update, updated('2'));

    // The app of the OS image keeps its image: nothing is pulled for it and
    // its unit is as it was.
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {two}")]);
    assert_eq!(read(&qm.unit("ticker")), baked);
    assert!(!read(&qm.drop_in("ticker")).contains("Image="));
    assert_eq!(entry(&entries, "ticker").update, updated('7'));
}

#[test]
fn a_change_of_config_files_alone_is_activated_as_the_activation_mode_says() {
    for activation in ["restart", "reload", "none"] {
        for (name, image) in [
            ("ticker", None),
            ("ticker-extra", Some(image("ticker-extra", 'a'))),
        ] {
            let case = format!("{name} with {activation}");
            let mut qm = Qm::quick();
            let revision_of = |content: &str, letter: char| {
                let mut app = with(
                    app(name, image.as_deref(), content, letter),
                    "activation",
                    activation.into(),
                );
                app["config_files"]
                    .as_array_mut()
                    .expect("the config files")
                    .push(json!({"path": "/etc/ticker/more.toml", "content": content}));
                automatic(&[app])
            };
            qm.reconcile(&revision_of("old\n", '1'));
            qm.stand_ins.forget_calls();
            let (config, more) = (
                qm.config_file(name, CONFIG_PATH),
                qm.config_file(name, "/etc/ticker/more.toml"),
            );
            assert_eq!(read(&config), "old\n", "{case}");

            let wanted = revision_of("new\n", '2');
            let entries = if activation == "reload" {
                // The signal comes when every file is written.
                let signal = format!("podman kill --signal=SIGHUP {name}");
                qm.reconcile_and_check_during(&wanted, &signal, |_| {
                    assert_eq!(read(&config), "new\n", "{case}");
                    assert_eq!(read(&more), "new\n", "{case}");
                })
            } else {
                qm.reconcile(&wanted)
            };

            assert_eq!(read(&config), "new\n", "{case}");
            assert_eq!(read(&more), "new\n", "{case}");
            assert_eq!(entry(&entries, name).update, updated('2'), "{case}");
            if name == "ticker" {
                let shown = format!("Volume={}:{CONFIG_PATH}:ro\n", config.display());
                let drop_in = read(&qm.drop_in("ticker"));
                assert!(drop_in.contains("[Container]\n"), "{case}: {drop_in}");
                assert!(drop_in.contains(&shown), "{case}: {drop_in}");
                assert!(!qm.unit("ticker").exists(), "{case}");
            }
            let told: Vec<String> = match activation {
                "restart" => vec![format!("systemctl restart {name}.service")],
                "reload" => vec![format!("podman kill --signal=SIGHUP {name}")],
                _ => vec![],
            };
            assert_eq!(qm.changes(), told, "{case}");
            assert_eq!(qm.calls("podman pull"), [""; 0], "{case}");
        }
    }
}

#[test]
fn a_config_file_changed_without_a_restart_is_the_file_a_running_container_was_shown() {
    for activation in ["reload", "none"] {
        for (name, image) in [
            ("ticker", None),
            ("ticker-extra", Some(image("ticker-extra", 'a'))),
        ] {
            let case = format!("{name} with {activation}");
            let mut qm = Qm::quick();
            let revision_of = |content: &str, letter: char| {
                automatic(&[with(
                    app(name, image.as_deref(), content, letter),
                    "activation",
                    activation.into(),
                )])
            };
            qm.reconcile(&revision_of("a long old message\n", '1'));
            let config = qm.config_file(name, CONFIG_PATH);
            // A container is shown a file by a mount of that file, which
            // holds the file itself and not its name, as a second name of
            // the file does.
            let mounted = qm.dir.path().join("mounted");
            std::fs::hard_link(&config, &mounted).expect("a second name");
            qm.stand_ins.forget_calls();

            let entries = qm.reconcile(&revision_of("new\n", '2'));

            assert_eq!(entry(&entries, name).update, updated('2'), "{case}");
            assert_eq!(read(&config), "new\n", "{case}");
            assert_eq!(read(&mounted), "new\n", "{case}");
            assert_eq!(qm.calls("systemctl restart"), [""; 0], "{case}");
        }
    }
}

#[test]
fn safe_mode_activates_what_does_not_disrupt_and_holds_a_restart_until_the_mode_is_automatic() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    let baked = |content: &str, letter: char| {
        with(
            app("ticker", None, content, letter),
            "activation",
            "none".into(),
        )
    };
    qm.reconcile(&automatic(&[
        app("ticker-extra", Some(&one), "one\n", '1'),
        baked("one\n", '3'),
    ]));
    qm.stand_ins.forget_calls();

    let second = [
        app("ticker-extra", Some(&two), "two\n", '2'),
        baked("two\n", '4'),
    ];
    let entries = qm.reconcile(&desired("safe", &second));

    assert_eq!(entry(&entries, "ticker").update, updated('4'));
    assert_eq!(read(&qm.config_file("ticker", CONFIG_PATH)), "two\n");
    let held = entry(&entries, "ticker-extra");
    assert_eq!(
        held.update,
        Some(Update {
            state: UpdateState::AwaitingApproval,
            reason: None,
            revision: Some(sha256('2')),
            failed_revision: None,
            forced: false,
        })
    );
    // It is staged, and what runs is what ran.
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {two}")]);
    assert_eq!(held.revision, Some(sha256('1')));
    assert_eq!(qm.changes(), [""; 0]);
    assert!(read(&qm.unit("ticker-extra")).contains(&one));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");

    // The same desired state in automatic mode: what was staged is
    // activated, and nothing is pulled again.
    qm.stand_ins.forget_calls();
    let entries = qm.reconcile(&automatic(&second));
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker-extra.service"
        ]
    );
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    let activated = entry(&entries, "ticker-extra");
    assert_eq!(activated.update, updated('2'));
    assert_eq!(activated.revision, Some(sha256('2')));
    assert!(read(&qm.unit("ticker-extra")).contains(&two));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "two\n");
}

#[test]
fn an_activated_revision_is_updated_once_the_app_is_active_and_healthy_where_it_has_a_health_check()
{
    let mut qm = Qm::patient(Duration::from_secs(4));
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    let asked = "systemctl is-active ticker-extra.service";
    qm.stand_ins.answer("systemctl is-active", 3, "activating");
    let first = automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]);

    // The app takes its time to start: it is active a little before the
    // second time the agent asks, 2 s after the first.
    let slow_start = Duration::from_millis(1800);
    let stand_ins = qm.stand_ins.clone();
    let reports = qm.reconciler.reports();
    let reconciler = &mut qm.reconciler;
    let began = Instant::now();
    let entries = thread::scope(|scope| {
        let run = scope.spawn(|| {
            reconciler.reconcile(&first, Some(BOOTED), &|| approval::Device::Unavailable)
        });
        while !stand_ins.calls().iter().any(|made| made == asked) {
            assert!(!run.is_finished(), "nobody asked whether the app is active");
            thread::sleep(Duration::from_millis(5));
        }
        let asked_at = Instant::now();
        while asked_at.elapsed() < slow_start {
            assert!(!run.is_finished(), "updated before the app was active");
            let report = reports.borrow().clone();
            let update = entry(&report.apps, "ticker-extra").update.clone();
            assert_eq!(
                update.map(|update| update.state),
                Some(UpdateState::Activating)
            );
            thread::sleep(Duration::from_millis(50));
        }
        stand_ins.answer("systemctl is-active", 0, "active");
        run.join().expect("the reconcile")
    });

    assert!(
        began.elapsed() < Duration::from_secs(4),
        "{:?}",
        began.elapsed()
    );
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, updated('1'));
    assert_eq!(extra_entry.revision, Some(sha256('1')));
    // It was asked at once and 2 s later, and for its health when it was
    // active.
    assert_eq!(qm.calls(asked).len(), 2, "{:?}", qm.stand_ins.calls());
    assert_eq!(
        qm.calls("podman healthcheck"),
        [health_check("ticker-extra")]
    );

    // An app whose image defines no health check is updated when it is
    // active.
    qm.stand_ins.forget_calls();
    qm.stand_ins.answer(
        "podman healthcheck run",
        125,
        "Error: container ticker-extra has no defined healthcheck",
    );
    let began = Instant::now();
    let entries = qm.reconcile(&automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]));
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, updated('2'));
    assert_eq!(extra_entry.revision, Some(sha256('2')));
    assert_eq!(
        qm.calls("podman healthcheck"),
        [health_check("ticker-extra")]
    );
    assert!(
        began.elapsed() < Duration::from_secs(2),
        "{:?}",
        began.elapsed()
    );
}

#[test]
fn returns_to_the_previous_revision_when_the_new_one_is_not_healthy_in_time() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    let restart = "systemctl restart ticker-extra.service";
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    qm.stand_ins.forget_calls();
    qm.stand_ins
        .answer("podman healthcheck run", 1, "unhealthy");

    // The second revision is never healthy; the first is again, once the
    // app is restarted with it.
    let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);
    let entries = qm.reconcile_and_check_during_the(2, &second, restart, |stand_ins| {
        stand_ins.answer("podman healthcheck run", 0, "");
    });

    let unit = read(&qm.unit("ticker-extra"));
    assert!(unit.contains(&format!("Image={one}\n")), "{unit}");
    assert!(!unit.contains(&two), "{unit}");
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            restart,
            "systemctl daemon-reload",
            restart
        ]
    );
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, unhealthy(UpdateState::RolledBack, '2'));
    assert_eq!(extra_entry.revision, Some(sha256('1')));
}

#[test]
fn returns_to_the_previous_revision_without_approval_in_safe_mode_after_a_reload() {
    let mut qm = Qm::quick();
    let one = image("ticker-extra", 'a');
    let reloaded = |content: &str, letter: char| {
        with(
            app("ticker-extra", Some(&one), content, letter),
            "activation",
            "reload".into(),
        )
    };
    qm.reconcile(&automatic(&[reloaded("one\n", '1')]));
    let unit = read(&qm.unit("ticker-extra"));
    qm.stand_ins.forget_calls();
    qm.stand_ins
        .answer("podman healthcheck run", 1, "unhealthy");

    let restart = "systemctl restart ticker-extra.service";
    let second = desired("safe", &[reloaded("two\n", '2')]);
    let entries = qm.reconcile_and_check_during(&second, restart, |stand_ins| {
        stand_ins.answer("podman healthcheck run", 0, "");
    });

    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");
    assert_eq!(
        qm.changes(),
        ["podman kill --signal=SIGHUP ticker-extra", restart]
    );
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, unhealthy(UpdateState::RolledBack, '2'));
    assert_eq!(extra_entry.revision, Some(sha256('1')));
}

#[test]
fn returns_to_what_the_os_image_holds_when_the_previous_revision_is_not_healthy_either() {
    let mut qm = Qm::quick();
    let restart = "systemctl restart ticker.service";
    qm.reconcile(&automatic(&[app("ticker", None, "one\n", '1')]));
    assert!(qm.drop_in("ticker").exists());
    qm.stand_ins.forget_calls();
    qm.stand_ins
        .answer("podman healthcheck run", 1, "unhealthy");

    // Neither revision is healthy; the app is, as the OS image holds it.
    let second = automatic(&[app("ticker", None, "two\n", '2')]);
    let entries = qm.reconcile_and_check_during_the(3, &second, restart, |stand_ins| {
        stand_ins.answer("podman healthcheck run", 0, "");
    });

    assert!(!qm.drop_in("ticker").exists());
    assert!(!qm.config_file("ticker", CONFIG_PATH).exists());
    assert_eq!(
        qm.changes(),
        [restart, restart, "systemctl daemon-reload", restart]
    );
    let ticker = entry(&entries, "ticker");
    assert_eq!(ticker.update, unhealthy(UpdateState::Failed, '2'));
    assert_eq!(ticker.revision.as_deref(), Some("baked"));
    assert_not_tried_again(&mut qm, &second, &entries);
}

#[test]
fn stops_an_app_that_has_no_revision_to_return_to() {
    let mut qm = Qm::quick();
    let one = image("ticker-extra", 'a');
    qm.stand_ins
        .answer("podman healthcheck run", 1, "unhealthy");

    let entries = qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));

    let changes = qm.changes();
    let stopped = first(&changes, "systemctl stop ticker-extra.service");
    assert!(stopped.is_some(), "{changes:?}");
    assert_eq!(
        qm.calls("systemctl restart"),
        ["systemctl restart ticker-extra.service"]
    );
    assert!(!qm.unit("ticker-extra").exists());
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, unhealthy(UpdateState::Failed, '1'));
    assert_eq!(extra_entry.revision, None);
}

#[test]
fn does_not_try_a_revision_that_failed_again_while_the_desired_state_names_it() {
    let mut qm = Qm::quick();
    let (one, two, three) = (
        image("ticker-extra", 'a'),
        image("ticker-extra", 'b'),
        image("ticker-extra", 'c'),
    );
    let restart = "systemctl restart ticker-extra.service";
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    qm.stand_ins.forget_calls();
    qm.stand_ins
        .answer("podman healthcheck run", 1, "unhealthy");
    let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);
    let entries = qm.reconcile_and_check_during_the(2, &second, restart, |stand_ins| {
        stand_ins.answer("podman healthcheck run", 0, "");
    });
    let rolled_back = unhealthy(UpdateState::RolledBack, '2');
    assert_eq!(entry(&entries, "ticker-extra").update, rolled_back);

    // The same desired state, three more times and once after the agent
    // started again: nothing is pulled or told to systemd.
    assert_not_tried_again(&mut qm, &second, &entries);
    assert!(read(&qm.unit("ticker-extra")).contains(&one));

    // Another revision is staged and activated.
    let third = automatic(&[app("ticker-extra", Some(&three), "three\n", '3')]);
    let entries = qm.reconcile(&third);
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {three}")]);
    assert_eq!(qm.changes(), ["systemctl daemon-reload", restart]);
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, updated('3'));
    assert_eq!(extra_entry.revision, Some(sha256('3')));
    assert!(read(&qm.unit("ticker-extra")).contains(&three));
    assert_eq!(
        read(&qm.config_file("ticker-extra", CONFIG_PATH)),
        "three\n"
    );
}

/// The update of a revision that waits for an OS image, for `reason`.
fn blocked(reason: &str, letter: char) -> Option<Update> {
    Some(Update {
        state: UpdateState::Blocked,
        reason: Some(reason.into()),
        revision: Some(sha256(letter)),
        failed_revision: None,
        forced: false,
    })
}

#[test]
fn removes_every_trace_of_an_independent_app_that_left_the_desired_state() {
    let mut qm = Qm::quick();
    let images = [
        image("ticker-extra", 'a'),
        image("ticker-extra", 'b'),
        image("ticker-extra", 'c'),
        image("ticker-extra", 'd'),
    ];
    // The unit of the app the OS image holds, and one of somebody else's.
    let baked = "[Container]\nContainerName=ticker\nImage=localhost/fleet-ticker:latest\n";
    std::fs::write(qm.unit("ticker"), baked).expect("the baked unit");
    std::fs::write(qm.unit("other"), "[Container]\nImage=localhost/other\n").expect("a unit");
    // Three revisions, the first one's image staying in the storage, and a
    // fourth that is staged and waits.
    qm.stand_ins
        .answer(&format!("podman rmi {}", images[0]), 1, "image is in use");
    for (image, letter) in images.iter().zip(['1', '2', '3']) {
        let entries = qm.reconcile(&automatic(&[app(
            "ticker-extra",
            Some(image),
            "one\n",
            letter,
        )]));
        assert_eq!(entry(&entries, "ticker-extra").update, updated(letter));
    }
    let fourth = [app("ticker-extra", Some(&images[3]), "one\n", '4')];
    let entries = qm.reconcile(&desired("safe", &fourth));
    let waits = entry(&entries, "ticker-extra").update.clone();
    assert_eq!(
        waits.map(|update| update.state),
        Some(UpdateState::AwaitingApproval)
    );
    assert!(qm.unit("ticker-extra").exists());
    assert!(qm.app_dir("ticker-extra").exists());
    qm.stand_ins
        .answer(&format!("podman rmi {}", images[0]), 0, "");
    qm.stand_ins.forget_calls();

    // An agent that started again finds what it installed.
    qm.restart();
    let entries = qm.reconcile(&automatic(&[]));

    let calls = qm.stand_ins.calls();
    assert_eq!(
        qm.calls("systemctl stop"),
        ["systemctl stop ticker-extra.service"],
        "{calls:?}"
    );
    assert!(!qm.unit("ticker-extra").exists());
    assert!(!qm.app_dir("ticker-extra").exists());
    let mut removed = qm.calls("podman rmi");
    removed.sort();
    assert_eq!(
        removed,
        images.clone().map(|image| format!("podman rmi {image}")),
        "{calls:?}"
    );
    assert_eq!(
        qm.calls("podman volume"),
        ["podman volume rm ticker-extra-data"],
        "{calls:?}"
    );
    let stopped = first(&calls, "systemctl stop").expect("a stop");
    let first_removed = first(&calls, "podman rmi").expect("a removed image");
    assert!(stopped < first_removed, "{calls:?}");
    assert_eq!(entries, []);
    assert_eq!(qm.reconciler.reports().borrow().apps, []);

    // What the agent did not install is as it was.
    assert_eq!(read(&qm.unit("ticker")), baked);
    assert!(qm.unit("other").exists());
    assert!(
        !calls
            .iter()
            .any(|made| made.contains("ticker.service") || made.contains("other")),
        "{calls:?}"
    );

    // And nothing is left to remove.
    qm.stand_ins.forget_calls();
    assert_eq!(qm.reconcile(&automatic(&[])), []);
    assert_eq!(qm.stand_ins.calls(), [""; 0]);
}

#[test]
fn an_app_of_the_os_image_that_left_the_desired_state_runs_on_with_its_baked_config() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let baked = "[Container]\nContainerName=ticker\nImage=localhost/fleet-ticker:latest\n";
    std::fs::write(qm.unit("ticker"), baked).expect("the baked unit");
    let independent = app("ticker-extra", Some(&extra), "one\n", '1');
    let entries = qm.reconcile(&automatic(&[
        app("ticker", None, "fleet\n", '2'),
        independent.clone(),
    ]));
    assert_eq!(entry(&entries, "ticker").update, updated('2'));
    assert!(qm.drop_in("ticker").exists());
    let unit = read(&qm.unit("ticker-extra"));
    qm.stand_ins.forget_calls();

    qm.restart();
    let entries = qm.reconcile(&automatic(std::slice::from_ref(&independent)));

    // Nothing of the agent's is between the app and what the OS image holds,
    // and the app was restarted to run with that, not stopped.
    assert!(!qm.drop_in("ticker").exists());
    assert!(!qm.config_file("ticker", CONFIG_PATH).exists());
    assert_eq!(read(&qm.unit("ticker")), baked);
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker.service"
        ]
    );
    assert_eq!(qm.calls("podman rmi"), [""; 0]);
    assert_eq!(qm.calls("podman volume"), [""; 0]);
    // The app that stayed in the desired state is as it was.
    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");

    // An app that runs with its baked config is not restarted again.
    qm.stand_ins.forget_calls();
    qm.reconcile(&automatic(&[independent]));
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(read(&qm.unit("ticker")), baked);
}

/// The update of an app that left the desired state and whose removal is
/// held.
fn removal_held() -> Option<Update> {
    Some(Update {
        state: UpdateState::AwaitingApproval,
        reason: Some("removal".into()),
        revision: None,
        failed_revision: None,
        forced: false,
    })
}

#[test]
fn safe_mode_holds_the_removal_of_a_running_app_until_the_mode_is_automatic() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    std::fs::write(qm.unit("ticker"), BAKED_UNIT).expect("the baked unit");
    qm.reconcile(&automatic(&[
        app("ticker-extra", Some(&extra), "one\n", '1'),
        app("ticker", None, "fleet\n", '2'),
    ]));
    let unit = read(&qm.unit("ticker-extra"));
    let drop_in = read(&qm.drop_in("ticker"));
    qm.stand_ins.forget_calls();

    // Twice, the second time by an agent that started again.
    for time in 1..=2 {
        let entries = qm.reconcile(&desired("safe", &[]));

        // Nothing is stopped, restarted or deleted, and both apps are
        // listed with what runs and what they wait for.
        assert_eq!(qm.changes(), [""; 0], "time {time}");
        assert_eq!(qm.calls("podman rmi"), [""; 0], "time {time}");
        assert_eq!(qm.calls("podman volume"), [""; 0], "time {time}");
        assert_eq!(read(&qm.unit("ticker-extra")), unit, "time {time}");
        assert_eq!(read(&qm.drop_in("ticker")), drop_in, "time {time}");
        assert_eq!(read(&qm.config_file("ticker", CONFIG_PATH)), "fleet\n");
        assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");
        let names: Vec<&str> = entries.iter().map(|entry| entry.name.as_str()).collect();
        assert_eq!(names, ["ticker", "ticker-extra"], "time {time}");
        for (name, class, letter) in [
            ("ticker-extra", "independent", '1'),
            ("ticker", "platform-bound", '2'),
        ] {
            let held = entry(&entries, name);
            assert_eq!(held.class, class);
            assert_eq!(held.revision, Some(sha256(letter)), "time {time}");
            assert_eq!(held.config_digest, Some(config_digest(letter)));
            assert_eq!(held.update, removal_held(), "{name}, time {time}");
        }
        assert_eq!(qm.reconciler.reports().borrow().apps, entries);
        qm.restart();
    }

    // In automatic mode the removal is done.
    let entries = qm.reconcile(&automatic(&[]));
    assert_eq!(entries, []);
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker.service",
            "systemctl stop ticker-extra.service",
            "systemctl daemon-reload",
        ]
    );
    assert_eq!(qm.calls("podman rmi"), [format!("podman rmi {extra}")]);
    assert!(!qm.unit("ticker-extra").exists());
    assert!(!qm.drop_in("ticker").exists());
    assert!(!qm.app_dir("ticker-extra").exists());
    assert!(!qm.app_dir("ticker").exists());
}

#[test]
fn safe_mode_holds_no_removal_that_stops_and_restarts_nothing() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    std::fs::write(qm.unit("ticker"), BAKED_UNIT).expect("the baked unit");
    // An independent app that never ran, and an app of the OS image that
    // the fleet gave no config file, so that its unit has no drop-in.
    qm.stand_ins
        .answer(&format!("podman image exists {extra}"), 1, "");
    qm.stand_ins
        .answer(&format!("podman pull {extra}"), 1, "no such image");
    let entries = qm.reconcile(&automatic(&[
        app("ticker-extra", Some(&extra), "one\n", '1'),
        with(app("ticker", None, "", '2'), "config_files", json!([])),
    ]));
    assert_eq!(
        entry(&entries, "ticker-extra").update,
        failed("pull-failed", '1')
    );
    assert_eq!(entry(&entries, "ticker").update, updated('2'));
    assert!(qm.app_dir("ticker-extra").exists());
    assert!(qm.app_dir("ticker").exists());
    assert!(!qm.drop_in("ticker").exists());
    qm.stand_ins.forget_calls();

    let entries = qm.reconcile(&desired("safe", &[]));

    assert_eq!(entries, []);
    assert_eq!(qm.changes(), [""; 0]);
    assert!(!qm.app_dir("ticker-extra").exists());
    assert!(!qm.app_dir("ticker").exists());
    assert_eq!(read(&qm.unit("ticker")), BAKED_UNIT);
}

#[test]
fn holds_an_app_that_needs_a_newer_os_image_until_the_device_has_booted_one() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let wanted = automatic(&[with(
        app("ticker-extra", Some(&extra), "one\n", '1'),
        "min_os_version",
        "1.10.0".into(),
    )]);

    let entries = qm
        .reconciler
        .reconcile(&wanted, Some("1.2.0"), &|| approval::Device::Unavailable);

    let held = entry(&entries, "ticker-extra");
    assert_eq!(held.update, blocked("os-too-old", '1'));
    assert_eq!(held.revision, None);
    // Nothing is staged: no image and no file.
    assert_eq!(qm.calls("podman"), [""; 0]);
    assert_eq!(qm.changes(), [""; 0]);
    assert!(!qm.app_dir("ticker-extra").exists());
    assert!(!qm.unit("ticker-extra").exists());

    // The first reconcile on the OS image it needs applies it.
    let entries = qm
        .reconciler
        .reconcile(&wanted, Some("1.10.0"), &|| approval::Device::Unavailable);

    assert_eq!(qm.calls("podman pull"), [format!("podman pull {extra}")]);
    let applied = entry(&entries, "ticker-extra");
    assert_eq!(applied.update, updated('1'));
    assert_eq!(applied.revision, Some(sha256('1')));
    assert!(read(&qm.unit("ticker-extra")).contains(&extra));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");
}

#[test]
fn holds_an_app_with_a_minimum_on_an_os_image_whose_version_it_cannot_read_and_applies_the_others()
{
    for booted in [None, Some("latest"), Some("1.x")] {
        let case = format!("booted {booted:?}");
        let mut qm = Qm::quick();
        let extra = image("ticker-extra", 'a');
        let wanted = automatic(&[
            with(
                app("ticker-extra", Some(&extra), "one\n", '1'),
                "min_os_version",
                "1.0".into(),
            ),
            app("ticker", None, "two\n", '2'),
        ]);

        let entries = qm
            .reconciler
            .reconcile(&wanted, booted, &|| approval::Device::Unavailable);

        let held = entry(&entries, "ticker-extra");
        assert_eq!(held.update, blocked("os-version-unknown", '1'), "{case}");
        assert_eq!(held.revision, None, "{case}");
        assert_eq!(qm.calls("podman pull"), [""; 0], "{case}");
        assert_eq!(qm.calls("podman image"), [""; 0], "{case}");
        assert!(!qm.app_dir("ticker-extra").exists(), "{case}");
        assert!(!qm.unit("ticker-extra").exists(), "{case}");
        let applied = entry(&entries, "ticker");
        assert_eq!(applied.update, updated('2'), "{case}");
        assert_eq!(applied.revision, Some(sha256('2')), "{case}");
        assert_eq!(
            read(&qm.config_file("ticker", CONFIG_PATH)),
            "two\n",
            "{case}"
        );
    }
}

/// What `podman` is asked for the digest and the revision label of `image`
/// with.
fn inspect(image: &str) -> String {
    format!(
        "podman image inspect --format {{{{.Digest}}}} \
         {{{{index .Labels \"org.opencontainers.image.revision\"}}}} {image}"
    )
}

/// The apps as the inventory lists them after the reconciler's last report.
fn listed(qm: &Qm, observer: &Observer) -> Value {
    let report = qm.reconciler.reports().borrow().clone();
    serde_json::to_value(observer.list(&report.apps)).expect("JSON")
}

/// The app `name` of `listed`.
fn listed_app<'a>(listed: &'a Value, name: &str) -> &'a Value {
    listed
        .as_array()
        .expect("a list")
        .iter()
        .find(|app| app["name"] == name)
        .unwrap_or_else(|| panic!("no {name} in {listed}"))
}

#[test]
fn the_inventory_lists_each_app_with_its_image_its_unit_its_health_and_its_update() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    // The demo workload as the OS image holds it, which no desired state
    // names yet.
    let baked_image = "localhost/fleet-ticker:latest";
    let baked = format!("[Container]\nContainerName=ticker\nImage={baked_image}\n");
    std::fs::write(qm.unit("ticker"), &baked).expect("the baked unit");
    qm.stand_ins
        .answer(&inspect(&extra), 0, &format!("{} 4f2a9c1", sha256('d')));
    qm.stand_ins.answer(
        &inspect(baked_image),
        0,
        &format!("{} <no value>", sha256('e')),
    );
    qm.stand_ins.answer(
        &health_check("ticker"),
        125,
        "Error: container ticker has no defined healthcheck",
    );
    let independent = app("ticker-extra", Some(&extra), "one\n", '1');
    let observer = Observer::new(qm.config.clone());

    qm.reconcile(&automatic(std::slice::from_ref(&independent)));

    // Each entry has its nine keys and no other; the app the agent updated
    // comes first, and the one found in the units directory after it.
    let extra_entry = json!({
        "name": "ticker-extra",
        "class": "independent",
        "revision": sha256('1'),
        "image_digest": sha256('d'),
        "image_revision": "4f2a9c1",
        "config_digest": config_digest('1'),
        "unit_state": "active",
        "health": "healthy",
        "update": {
            "state": "updated",
            "reason": null,
            "revision": sha256('1'),
            "failed_revision": null,
        },
    });
    let baked_entry = json!({
        "name": "ticker",
        "class": "platform-bound",
        "revision": "baked",
        "image_digest": sha256('e'),
        "image_revision": null,
        "config_digest": null,
        "unit_state": "active",
        "health": "none",
        "update": null,
    });
    assert_eq!(
        listed(&qm, &observer),
        json!([extra_entry.clone(), baked_entry.clone()])
    );

    assert_lists_what_qm_says_when_asked(&qm, &observer, &extra, baked_image);
    assert_lists_nothing_of_qm_without_its_programs(&qm);
}

/// Lists the apps of `qm`, which runs `ticker-extra` from the image `extra`
/// and `ticker` from `baked_image`, after the stand-ins were told other
/// answers, and expects those in the listing.
fn assert_lists_what_qm_says_when_asked(
    qm: &Qm,
    observer: &Observer,
    extra: &str,
    baked_image: &str,
) {
    // What the stand-ins answer at the time of the listing is what is listed:
    // a unit's state as systemd prints it, and no health of an app that does
    // not run, which podman is not asked for.
    qm.stand_ins
        .answer("systemctl is-active ticker.service", 3, "failed");
    qm.stand_ins.answer(&health_check("ticker-extra"), 1, "");
    qm.stand_ins.answer(&inspect(extra), 125, "");
    qm.stand_ins
        .answer(&inspect(baked_image), 0, &format!("{} ", sha256('e')));
    qm.stand_ins.forget_calls();
    let now = listed(qm, observer);
    let ticker = listed_app(&now, "ticker");
    assert_eq!(
        (&ticker["unit_state"], &ticker["health"]),
        (&json!("failed"), &json!("none"))
    );
    assert_eq!(
        (&ticker["image_digest"], &ticker["image_revision"]),
        (&json!(sha256('e')), &Value::Null)
    );
    let asked = qm.stand_ins.calls();
    assert!(!asked.contains(&health_check("ticker")), "{asked:?}");
    assert!(asked.contains(&health_check("ticker-extra")), "{asked:?}");
    let unhealthy = listed_app(&now, "ticker-extra");
    assert_eq!(
        (&unhealthy["unit_state"], &unhealthy["health"]),
        (&json!("active"), &json!("unhealthy"))
    );
    assert_eq!(
        (&unhealthy["image_digest"], &unhealthy["image_revision"]),
        (&Value::Null, &Value::Null)
    );
    // Listing changes nothing of QM, and nothing of what the agent keeps.
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(
        qm.calls("podman")
            .iter()
            .filter(|call| !call.starts_with("podman image inspect")
                && !call.starts_with("podman healthcheck run"))
            .count(),
        0,
        "{:?}",
        qm.stand_ins.calls()
    );
}

/// Lists the apps of `qm`, `ticker-extra` and `ticker`, with an observer
/// that finds neither `podman` nor `systemctl`.
fn assert_lists_nothing_of_qm_without_its_programs(qm: &Qm) {
    // Without the programs nothing is known of the unit or the image.
    let mut blind = qm.config.clone();
    blind.programs.podman = qm.dir.path().join("no-podman");
    blind.programs.systemctl = qm.dir.path().join("no-systemctl");
    let report = qm.reconciler.reports().borrow().clone();
    let unseen = serde_json::to_value(Observer::new(blind).list(&report.apps)).expect("JSON");
    for name in ["ticker", "ticker-extra"] {
        let app = listed_app(&unseen, name);
        assert_eq!(
            (&app["unit_state"], &app["health"], &app["image_digest"]),
            (&json!("unknown"), &json!("none"), &Value::Null),
            "{name}"
        );
    }
}

#[test]
fn an_app_of_the_os_image_is_listed_as_baked_until_and_after_a_desired_state_names_it() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let baked_image = "localhost/fleet-ticker:latest";
    std::fs::write(
        qm.unit("ticker"),
        format!("[Container]\nContainerName=ticker\nImage={baked_image}\n"),
    )
    .expect("the baked unit");
    qm.stand_ins
        .answer(&inspect(baked_image), 0, &format!("{} 1.0.3", sha256('e')));
    let observer = Observer::new(qm.config.clone());
    let baked_entry = json!({
        "name": "ticker",
        "class": "platform-bound",
        "revision": "baked",
        "image_digest": sha256('e'),
        "image_revision": "1.0.3",
        "config_digest": null,
        "unit_state": "active",
        "health": "healthy",
        "update": null,
    });

    // Before the agent took any desired state in.
    assert_eq!(listed(&qm, &observer), json!([baked_entry.clone()]));

    // Named by the desired state, it is listed once, as the reconciler
    // brought it there, with the image its baked unit names.
    let independent = app("ticker-extra", Some(&extra), "one\n", '1');
    qm.reconcile(&automatic(&[
        app("ticker", None, "fleet\n", '2'),
        independent.clone(),
    ]));
    let both = listed(&qm, &observer);
    assert_eq!(both.as_array().map(Vec::len), Some(2), "{both}");
    assert_eq!(
        listed_app(&both, "ticker"),
        &json!({
            "name": "ticker",
            "class": "platform-bound",
            "revision": sha256('2'),
            "image_digest": sha256('e'),
            "image_revision": "1.0.3",
            "config_digest": config_digest('2'),
            "unit_state": "active",
            "health": "healthy",
            "update": {
                "state": "updated",
                "reason": null,
                "revision": sha256('2'),
                "failed_revision": null,
            },
        })
    );
    assert_eq!(listed_app(&both, "ticker-extra")["revision"], sha256('1'));

    // It left the desired state: it runs on as the OS image holds it.
    qm.reconcile(&automatic(std::slice::from_ref(&independent)));
    let after = listed(&qm, &observer);
    assert_eq!(after.as_array().map(Vec::len), Some(2), "{after}");
    assert_eq!(listed_app(&after, "ticker"), &baked_entry);

    // An independent app that left is listed no more, and neither is a
    // unit the agent wrote for one.
    qm.reconcile(&automatic(&[]));
    assert_eq!(listed(&qm, &observer), json!([baked_entry.clone()]));

    // A device that discarded its desired state reports no app of it, for
    // no change, whatever it reported before.
    qm.reconcile(&automatic(&[independent]));
    assert_eq!(qm.reconciler.reports().borrow().change, 1);
    qm.reconciler.forget();
    assert_eq!(qm.reconciler.reports().borrow().change, 0);
    assert_eq!(listed(&qm, &observer), json!([baked_entry]));
}

/// A unit as the OS image holds one, which the agent did not write.
const BAKED_UNIT: &str = "[Container]\nContainerName=ticker\nImage=localhost/fleet-ticker:latest\n";

#[test]
fn an_independent_app_named_as_a_unit_the_agent_did_not_write_fails_and_the_unit_is_left_alone() {
    let mut qm = Qm::quick();
    std::fs::write(qm.unit("ticker"), BAKED_UNIT).expect("the baked unit");
    let taken = app("ticker", Some(&image("ticker", 'a')), "one\n", '1');

    let entries = qm.reconcile(&automatic(&[taken]));

    let refused = entry(&entries, "ticker");
    assert_eq!(refused.update, failed("unit-not-ours", '1'));
    assert_eq!(refused.revision, None);
    // Nothing was pulled, written or told to systemd.
    assert_eq!(read(&qm.unit("ticker")), BAKED_UNIT);
    assert_eq!(qm.stand_ins.calls(), [""; 0]);
    assert!(!qm.app_dir("ticker").exists());

    // When the app leaves the desired state, the unit is still not the
    // agent's to stop or delete.
    assert_eq!(qm.reconcile(&automatic(&[])), []);
    assert_eq!(read(&qm.unit("ticker")), BAKED_UNIT);
    assert_eq!(qm.stand_ins.calls(), [""; 0]);
}

#[test]
fn an_app_that_never_got_a_unit_is_removed_without_touching_a_unit_of_its_name() {
    for theirs in [Some("[Container]\nImage=localhost/other\n"), None] {
        let case = format!("with the unit {theirs:?} of somebody else's");
        let mut qm = Qm::quick();
        qm.stand_ins.answer("podman pull", 125, "manifest unknown");
        let unreachable = app("other", Some(&image("other", 'a')), "one\n", '1');
        let entries = qm.reconcile(&automatic(&[unreachable]));
        assert_eq!(
            entry(&entries, "other").update,
            failed("pull-failed", '1'),
            "{case}"
        );
        assert!(qm.app_dir("other").exists(), "{case}");
        if let Some(theirs) = theirs {
            std::fs::write(qm.unit("other"), theirs).expect("a unit");
        }
        qm.stand_ins.forget_calls();

        assert_eq!(qm.reconcile(&automatic(&[])), [], "{case}");

        assert_eq!(qm.calls("systemctl"), [""; 0], "{case}");
        assert!(!qm.app_dir("other").exists(), "{case}");
        if let Some(theirs) = theirs {
            assert_eq!(read(&qm.unit("other")), theirs, "{case}");
            // Nor is a volume of that name the agent's.
            assert_eq!(qm.stand_ins.calls(), [""; 0], "{case}");
        }
    }
}

#[test]
fn an_app_whose_name_config_path_or_image_does_not_fit_a_unit_fails_with_nothing_written() {
    let good = image("ticker-extra", 'a');
    let at = |name: &str, image: Option<&str>, path: &str| {
        with(
            app(name, image, "one\n", '1'),
            "config_files",
            json!([{"path": path, "content": "one\n"}]),
        )
    };
    let mut cases: Vec<(String, Value)> = Vec::new();
    for name in ["-rf", "--now", ".hidden", "a b", "a\nb", "a/b", "a:b", ""] {
        let named = app(name, Some(&good), "one\n", '1');
        cases.push((format!("the name {name:?}"), named));
    }
    for path in [
        "/etc/c:ro\nPodmanArgs=--privileged\nVolume=/:/host",
        "etc/ticker/config.toml",
        "/etc/../etc/passwd",
        "/etc/./config.toml",
        "/etc/a b",
        "/etc/a\tb",
        "/etc/a:b",
        "/etc/a\u{7f}",
        "/",
        "",
    ] {
        let independent = at("ticker-extra", Some(&good), path);
        cases.push((format!("the path {path:?}"), independent));
        let baked = at("ticker", None, path);
        cases.push((format!("the path {path:?} of a baked app"), baked));
    }
    for image in [
        format!("{good}\nPodmanArgs=--privileged"),
        format!("{good} --privileged"),
        format!("--root=/tmp/{good}"),
    ] {
        let pulled = app("ticker-extra", Some(&image), "one\n", '1');
        cases.push((format!("the image {image:?}"), pulled));
    }

    for (case, app) in cases {
        let mut qm = Qm::quick();
        let name = app["name"].as_str().expect("a name").to_string();

        let entries = qm.reconcile(&automatic(&[app]));

        let refused = entry(&entries, &name).update.clone();
        assert_eq!(refused, failed("stage-failed", '1'), "{case}");
        assert_eq!(qm.stand_ins.calls(), [""; 0], "{case}");
        let units = std::fs::read_dir(&qm.config.units_dir).expect("the units directory");
        assert_eq!(units.count(), 0, "{case}");
        assert!(!qm.config.state_dir.join("apps").exists(), "{case}");
    }
}

#[test]
fn a_revision_whose_pull_failed_is_pulled_again_once_the_desired_state_named_another() {
    for between in ["the running revision", "a revision that is blocked"] {
        let mut qm = Qm::quick();
        let (one, two, three) = (
            image("ticker-extra", 'a'),
            image("ticker-extra", 'b'),
            image("ticker-extra", 'c'),
        );
        let first = automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]);
        let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);
        let other = if between == "the running revision" {
            first.clone()
        } else {
            automatic(&[with(
                app("ticker-extra", Some(&three), "three\n", '3'),
                "min_os_version",
                "9.0".into(),
            )])
        };
        qm.reconcile(&first);
        let pull = format!("podman pull {two}");
        qm.stand_ins.answer(&pull, 125, "manifest unknown");
        let entries = qm.reconcile(&second);
        assert_eq!(
            entry(&entries, "ticker-extra").update,
            failed("pull-failed", '2'),
            "{between}"
        );

        let entries = qm.reconcile(&other);
        let state = entry(&entries, "ticker-extra").update.clone();
        if between == "the running revision" {
            assert_eq!(state, updated('1'), "{between}");
        } else {
            assert_eq!(state, blocked("os-too-old", '3'), "{between}");
        }

        // The desired state names the failed revision again: it is tried
        // as one that never failed.
        qm.stand_ins.answer(&pull, 0, "");
        qm.stand_ins.forget_calls();
        let entries = qm.reconcile(&second);
        assert_eq!(qm.calls("podman pull"), [pull], "{between}");
        let retried = entry(&entries, "ticker-extra");
        assert_eq!(retried.update, updated('2'), "{between}");
        assert_eq!(retried.revision, Some(sha256('2')), "{between}");
    }
}

#[test]
fn a_revision_that_was_not_healthy_is_tried_again_once_the_desired_state_named_another() {
    let mut qm = Qm::patient(Duration::from_millis(300));
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    let restart = "systemctl restart ticker-extra.service";
    let first = automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]);
    let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);
    qm.reconcile(&first);
    qm.stand_ins.forget_calls();
    qm.stand_ins
        .answer("podman healthcheck run", 1, "unhealthy");
    let entries = qm.reconcile_and_check_during_the(2, &second, restart, |stand_ins| {
        stand_ins.answer("podman healthcheck run", 0, "");
    });
    assert_eq!(
        entry(&entries, "ticker-extra").update,
        unhealthy(UpdateState::RolledBack, '2')
    );
    qm.stand_ins.answer(restart, 0, "");

    let entries = qm.reconcile(&first);
    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));

    qm.stand_ins.forget_calls();
    let entries = qm.reconcile(&second);
    assert_eq!(qm.changes(), ["systemctl daemon-reload", restart]);
    let retried = entry(&entries, "ticker-extra");
    assert_eq!(retried.update, updated('2'));
    assert_eq!(retried.revision, Some(sha256('2')));
}

#[test]
fn an_activation_that_fails_leaves_the_running_revision_in_place() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    let unit = read(&qm.unit("ticker-extra"));
    let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);
    qm.stand_ins.forget_calls();

    // The unit of the new revision cannot be written.
    set_writable(&qm.config.units_dir, false);
    let entries = qm.reconcile(&second);
    set_writable(&qm.config.units_dir, true);

    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, failed("activation-failed", '2'));
    assert_eq!(extra_entry.revision, Some(sha256('1')));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");
    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(qm.changes(), [""; 0]);

    // It is tried again, and activated once the unit can be written.
    let entries = qm.reconcile(&second);
    assert_eq!(entry(&entries, "ticker-extra").update, updated('2'));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "two\n");
    assert!(read(&qm.unit("ticker-extra")).contains(&two));
}

#[test]
fn an_activation_that_was_interrupted_before_systemd_was_told_is_finished_by_the_next_reconcile() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    let second = automatic(&[app("ticker-extra", Some(&two), "two\n", '2')]);

    // What the directories hold when the unit is written and systemd is
    // about to be told: an agent that ended then left them so.
    let (state, units) = (qm.config.state_dir.clone(), qm.config.units_dir.clone());
    let interrupted = qm.dir.path().join("interrupted");
    qm.stand_ins.forget_calls();
    qm.reconcile_and_check_during(&second, "systemctl daemon-reload", |_| {
        copy_dir(&state, &interrupted.join("state"));
        copy_dir(&units, &interrupted.join("units"));
    });
    for (dir, name) in [(&state, "state"), (&units, "units")] {
        std::fs::remove_dir_all(dir).expect("the directory removed");
        std::fs::rename(interrupted.join(name), dir).expect("the directory as it was");
    }
    assert!(read(&qm.unit("ticker-extra")).contains(&two));
    qm.stand_ins.answer("systemctl daemon-reload", 0, "");
    qm.stand_ins.forget_calls();

    qm.restart();
    let entries = qm.reconcile(&second);

    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker-extra.service"
        ]
    );
    let finished = entry(&entries, "ticker-extra");
    assert_eq!(finished.update, updated('2'));
    assert_eq!(finished.revision, Some(sha256('2')));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "two\n");

    // Once it is finished there is nothing left to do.
    qm.stand_ins.forget_calls();
    qm.restart();
    assert_eq!(qm.reconcile(&second), entries);
    assert_eq!(qm.changes(), [""; 0]);
}

#[test]
fn a_held_restart_stays_listed_while_a_later_reconcile_brings_another_app() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    let held = app("ticker-extra", Some(&two), "two\n", '2');
    let entries = qm.reconcile(&desired("safe", std::slice::from_ref(&held)));
    assert_eq!(entry(&entries, "ticker-extra").update, awaiting('2'));
    let reports = qm.reconciler.reports();
    let listed = reports.borrow().pending.clone();
    assert_eq!(listed.len(), 1, "the held restart is listed: {listed:?}");

    // The next desired state names an app before it whose image is pulled
    // first: whoever reads the report meanwhile still finds the restart
    // held, and listed as it was.
    let other = image("ticker-more", 'c');
    let both = desired(
        "safe",
        &[app("ticker-more", Some(&other), "more\n", '7'), held],
    );
    qm.reconcile_and_check_during(&both, &format!("podman pull {other}"), |_| {
        let report = reports.borrow().clone();
        assert_eq!(report.pending, listed);
        assert_eq!(entry(&report.apps, "ticker-extra").update, awaiting('2'));
    });
}

#[test]
fn a_forced_activation_that_fails_is_not_told_as_forced() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    let second = {
        let answer = json!({
            "change": 1,
            "release": "r",
            "update_mode": "safe",
            "os_image": null,
            "apps": [app("ticker-extra", Some(&two), "two\n", '2')],
            "force": true,
        });
        desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    };

    // The unit of the new revision cannot be written.
    set_writable(&qm.config.units_dir, false);
    let entries = qm.reconcile(&second);
    set_writable(&qm.config.units_dir, true);

    assert_eq!(
        entry(&entries, "ticker-extra").update,
        failed("activation-failed", '2')
    );
}

#[test]
fn a_forced_activation_that_was_interrupted_is_finished_and_still_told_as_forced() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    qm.reconcile(&automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]));
    // Nobody approves the restart; the desired state carries force.
    let second = {
        let answer = json!({
            "change": 1,
            "release": "r",
            "update_mode": "safe",
            "os_image": null,
            "apps": [app("ticker-extra", Some(&two), "two\n", '2')],
            "force": true,
        });
        desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    };
    let forced = |letter: char| {
        updated(letter).map(|update| Update {
            forced: true,
            ..update
        })
    };

    // The directories as an agent left them that ended while systemd was
    // about to be told.
    let (state, units) = (qm.config.state_dir.clone(), qm.config.units_dir.clone());
    let interrupted = qm.dir.path().join("interrupted");
    qm.stand_ins.forget_calls();
    qm.reconcile_and_check_during(&second, "systemctl daemon-reload", |_| {
        copy_dir(&state, &interrupted.join("state"));
        copy_dir(&units, &interrupted.join("units"));
    });
    for (dir, name) in [(&state, "state"), (&units, "units")] {
        std::fs::remove_dir_all(dir).expect("the directory removed");
        std::fs::rename(interrupted.join(name), dir).expect("the directory as it was");
    }
    qm.stand_ins.answer("systemctl daemon-reload", 0, "");
    qm.stand_ins.forget_calls();

    qm.restart();
    let entries = qm.reconcile(&second);

    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker-extra.service"
        ]
    );
    assert_eq!(entry(&entries, "ticker-extra").update, forced('2'));

    // It stays forced for as long as the desired state names the revision,
    // with or without force, and no longer.
    qm.stand_ins.forget_calls();
    qm.restart();
    let same = desired("safe", &[app("ticker-extra", Some(&two), "two\n", '2')]);
    let entries = qm.reconcile(&same);
    assert_eq!(entry(&entries, "ticker-extra").update, forced('2'));
    let next = desired("safe", &[app("ticker-extra", Some(&two), "three\n", '3')]);
    let entries = qm.reconcile(&next);
    assert_eq!(entry(&entries, "ticker-extra").update, awaiting('3'));
    let entries = qm.reconcile(&same);
    assert_eq!(entry(&entries, "ticker-extra").update, updated('2'));
    assert_eq!(qm.changes(), [""; 0]);
}

#[test]
fn a_revision_that_changes_neither_the_unit_nor_a_file_is_updated_without_telling_systemd() {
    for mode in ["automatic", "safe"] {
        let mut qm = Qm::quick();
        let extra = image("ticker-extra", 'a');
        qm.reconcile(&automatic(&[app(
            "ticker-extra",
            Some(&extra),
            "one\n",
            '2',
        )]));
        qm.stand_ins.forget_calls();

        // An app of the OS image that is named without a config file, and
        // another revision of an app with the image and the files it has.
        let bare = with(app("ticker", None, "", '1'), "config_files", json!([]));
        let same = app("ticker-extra", Some(&extra), "one\n", '3');
        let entries = qm.reconcile(&desired(mode, &[bare, same]));

        let ticker = entry(&entries, "ticker");
        assert_eq!(ticker.update, updated('1'), "{mode}");
        assert_eq!(ticker.revision, Some(sha256('1')), "{mode}");
        let extra_entry = entry(&entries, "ticker-extra");
        assert_eq!(extra_entry.update, updated('3'), "{mode}");
        assert_eq!(extra_entry.revision, Some(sha256('3')), "{mode}");
        // Nothing was activated, so nothing is told to systemd or asked.
        assert_eq!(qm.changes(), [""; 0], "{mode}");
        assert_eq!(qm.calls("podman healthcheck"), [""; 0], "{mode}");
        assert!(!qm.drop_in("ticker").exists(), "{mode}");
    }
}

#[test]
fn the_first_config_file_of_an_app_of_the_os_image_is_a_restart_in_any_activation_mode_and_held_in_safe_mode(
) {
    for activation in ["restart", "reload", "none"] {
        let mut qm = Qm::quick();
        std::fs::write(qm.unit("ticker"), BAKED_UNIT).expect("the baked unit");
        let first = with(
            app("ticker", None, "fleet\n", '1'),
            "activation",
            activation.into(),
        );

        let entries = qm.reconcile(&desired("safe", std::slice::from_ref(&first)));

        let held = entry(&entries, "ticker");
        assert_eq!(held.update, awaiting('1'), "{activation}");
        assert_eq!(held.revision.as_deref(), Some("baked"), "{activation}");
        assert!(!qm.drop_in("ticker").exists(), "{activation}");
        assert!(
            !qm.config_file("ticker", CONFIG_PATH).exists(),
            "{activation}"
        );
        assert_eq!(qm.changes(), [""; 0], "{activation}");

        let entries = qm.reconcile(&automatic(&[first]));

        assert_eq!(
            qm.changes(),
            [
                "systemctl daemon-reload",
                "systemctl restart ticker.service"
            ],
            "{activation}"
        );
        let activated = entry(&entries, "ticker");
        assert_eq!(activated.update, updated('1'), "{activation}");
        assert_eq!(activated.revision, Some(sha256('1')), "{activation}");
        assert!(qm.drop_in("ticker").exists(), "{activation}");
        assert_eq!(
            read(&qm.config_file("ticker", CONFIG_PATH)),
            "fleet\n",
            "{activation}"
        );
        assert_eq!(read(&qm.unit("ticker")), BAKED_UNIT, "{activation}");
    }
}

#[test]
fn the_drop_in_takes_over_a_mount_the_baked_unit_has_at_a_config_files_path_and_keeps_its_others() {
    let mut qm = Qm::quick();
    // A unit as a device image holds it, with its own config at the path
    // the fleet gives a file for: a container with two mounts at one path
    // is refused.
    let baked = format!(
        "[Unit]\nDescription=ticker\n\n[Container]\nContainerName=ticker\n\
         Image=localhost/fleet-ticker:latest\nVolume=ticker-data:/var/lib/ticker\n\
         Volume={CONFIG_PATH}:{CONFIG_PATH}:ro\n Volume = /etc/ticker/keys:/etc/ticker/keys \n\
         HealthCmd=ticker health\n\n[Service]\nRestart=always\n"
    );
    std::fs::write(qm.unit("ticker"), &baked).expect("the baked unit");

    let entries = qm.reconcile(&automatic(&[app("ticker", None, "fleet\n", '1')]));

    assert_eq!(entry(&entries, "ticker").update, updated('1'));
    let drop_in = read(&qm.drop_in("ticker"));
    let (_, container) = drop_in
        .split_once("[Container]\n")
        .unwrap_or_else(|| panic!("no [Container] in {drop_in}"));
    // An empty assignment clears the list of the unit; what the unit had
    // beside the path follows, and then the fleet's file.
    assert_eq!(
        container.lines().collect::<Vec<_>>(),
        [
            "Volume=",
            "Volume=ticker-data:/var/lib/ticker",
            "Volume=/etc/ticker/keys:/etc/ticker/keys",
            &format!(
                "Volume={}:{CONFIG_PATH}:ro",
                qm.config_file("ticker", CONFIG_PATH).display()
            ),
        ],
        "{drop_in}"
    );
    assert_eq!(read(&qm.unit("ticker")), baked);

    // A file at a path the unit mounts nothing at clears nothing.
    let mut other = Qm::quick();
    std::fs::write(other.unit("ticker"), &baked).expect("the baked unit");
    let mut elsewhere = app("ticker", None, "fleet\n", '1');
    elsewhere["config_files"][0]["path"] = "/etc/ticker/more.toml".into();
    other.reconcile(&automatic(&[elsewhere]));
    let drop_in = read(&other.drop_in("ticker"));
    assert!(!drop_in.contains("Volume=\n"), "{drop_in}");
    assert!(!drop_in.contains("ticker-data"), "{drop_in}");
}

#[test]
fn an_image_that_the_storage_holds_is_not_pulled() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let exists = format!("podman image exists {extra}");
    qm.stand_ins.answer(&exists, 0, "");

    let entries = qm.reconcile(&automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "one\n",
        '1',
    )]));

    assert_eq!(qm.calls("podman image exists"), [exists]);
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
    assert!(read(&qm.unit("ticker-extra")).contains(&format!("Image={extra}\n")));
}

#[test]
fn a_question_that_is_not_answered_in_its_time_is_ended_and_counts_as_not_answered() {
    let mut qm = Qm::configured(|config| config.question_limit = Duration::from_secs(1));
    let extra = image("ticker-extra", 'a');
    qm.reconcile(&automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "one\n",
        '1',
    )]));
    let observer = Observer::new(qm.config.clone());
    qm.stand_ins
        .answer_after("systemctl is-active", Duration::from_secs(3), 0, "active");

    let began = Instant::now();
    let now = listed(&qm, &observer);
    let took = began.elapsed();

    let unanswered = listed_app(&now, "ticker-extra");
    assert_eq!(
        (&unanswered["unit_state"], &unanswered["health"]),
        (&json!("unknown"), &json!("none"))
    );
    assert!(
        took >= Duration::from_secs(1) && took < Duration::from_millis(2500),
        "the listing took {took:?}"
    );
}

#[test]
fn a_change_that_does_not_end_in_its_time_is_ended_and_the_reconcile_goes_on() {
    let mut qm = Qm::configured(|config| config.change_limit = Duration::from_secs(1));
    let extra = image("ticker-extra", 'a');
    let restart = "systemctl restart ticker-extra.service";
    qm.stand_ins
        .answer_after(restart, Duration::from_secs(3), 0, "");

    let began = Instant::now();
    let entries = qm.reconcile(&automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "one\n",
        '1',
    )]));
    let took = began.elapsed();

    assert!(
        took >= Duration::from_secs(1) && took < Duration::from_millis(2500),
        "the reconcile took {took:?}"
    );
    // Whether the app runs is asked all the same, and it does.
    let calls = qm.stand_ins.calls();
    let restarted = first(&calls, restart).expect("a restart");
    let asked = first(&calls, "systemctl is-active").expect("a look at the unit");
    assert!(restarted < asked, "{calls:?}");
    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
}

#[test]
fn an_app_whose_unit_cannot_be_deleted_is_removed_by_a_later_reconcile() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    qm.reconcile(&automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "one\n",
        '1',
    )]));

    set_writable(&qm.config.units_dir, false);
    let entries = qm.reconcile(&automatic(&[]));
    set_writable(&qm.config.units_dir, true);

    // The unit is still there, and so is what makes the agent remove it.
    assert_eq!(entries, []);
    assert!(qm.unit("ticker-extra").exists());
    assert!(qm.app_dir("ticker-extra").exists());

    qm.stand_ins.forget_calls();
    qm.restart();
    assert_eq!(qm.reconcile(&automatic(&[])), []);
    assert_eq!(
        qm.calls("systemctl stop"),
        ["systemctl stop ticker-extra.service"]
    );
    assert!(!qm.unit("ticker-extra").exists());
    assert!(!qm.app_dir("ticker-extra").exists());
}

#[test]
fn a_held_revision_is_dropped_when_the_desired_state_returns_to_the_running_one() {
    let mut qm = Qm::quick();
    let (one, two) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    let first = automatic(&[app("ticker-extra", Some(&one), "one\n", '1')]);
    qm.reconcile(&first);
    let state = qm.app_dir("ticker-extra").join("state.json");
    let kept = || -> Value { serde_json::from_str(&read(&state)).expect("JSON") };
    // A held revision of another image, and then one of the running image.
    for (image, content, letter) in [(&two, "two\n", '2'), (&one, "three\n", '3')] {
        let held = [app("ticker-extra", Some(image), content, letter)];
        let entries = qm.reconcile(&desired("safe", &held));
        assert_eq!(entry(&entries, "ticker-extra").update, awaiting(letter));
        assert_eq!(kept()["staged"]["revision"], sha256(letter));
        assert_eq!(
            qm.kept_configs("ticker-extra", CONFIG_PATH),
            ["one\n", content]
        );
        qm.stand_ins.forget_calls();

        let entries = qm.reconcile(&first);

        assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
        assert_eq!(kept()["staged"], Value::Null, "after {letter}");
        assert_eq!(qm.kept_configs("ticker-extra", CONFIG_PATH), ["one\n"]);
        let removed: Vec<String> = if letter == '2' {
            vec![format!("podman rmi {two}")]
        } else {
            vec![]
        };
        assert_eq!(qm.calls("podman rmi"), removed, "after {letter}");
        assert_eq!(qm.changes(), [""; 0], "after {letter}");
    }
}

#[test]
fn the_agent_brings_the_apps_to_the_desired_state_it_kept_when_it_starts() {
    let device = Device::new();
    let extra = image("ticker-extra", 'a');
    let kept = json!({
        "change": 4,
        "release": "r",
        "update_mode": "automatic",
        "os_image": null,
        "apps": [app("ticker-extra", Some(&extra), "one\n", '1')],
    });
    std::fs::create_dir(device.state_dir()).expect("the state directory");
    std::fs::write(device.state_dir().join("desired.json"), kept.to_string())
        .expect("the kept desired state");
    let _host = device.host_agent();

    let qm = device.app_agent();

    let (_, update) = event(&qm, "app-update", Duration::from_secs(10))
        .unwrap_or_else(|| panic!("no app-update in {:?}", qm.stderr()));
    assert_eq!(update["app"], "ticker-extra");
    assert_eq!(update["state"], "updated");
    assert_eq!(update["revision"], sha256('1'));
    // Beside the apps, the agent asks whether Performance Co-Pilot runs,
    // which the collection of metrics does apart from them.
    let calls: Vec<String> = device
        .stand_ins()
        .calls()
        .into_iter()
        .filter(|call| {
            call != "systemctl is-active pmcd.service"
                && call != "systemctl is-active pmlogger.service"
        })
        .collect();
    assert_eq!(
        calls,
        [
            format!("podman image exists {extra}"),
            format!("podman pull {extra}"),
            "systemctl daemon-reload".to_string(),
            "systemctl restart ticker-extra.service".to_string(),
            "systemctl is-active ticker-extra.service".to_string(),
            health_check("ticker-extra"),
        ]
    );
    let unit = read(&device.units_dir().join("ticker-extra.container"));
    assert!(unit.contains(&format!("Image={extra}\n")), "{unit}");
    // An image that is not in the storage yet is no call that failed.
    let warned: Vec<String> = qm
        .stderr()
        .into_iter()
        .map(|line| line.text)
        .filter(|line| line.contains("app-call-failed"))
        .collect();
    assert_eq!(warned, [""; 0]);
}

#[test]
fn a_unit_or_drop_in_lost_with_a_restart_of_the_device_is_put_back_and_the_app_started_without_approval(
) {
    let mut qm = Qm::quick();
    std::fs::write(qm.unit("ticker"), BAKED_UNIT).expect("the baked unit");
    let extra = image("ticker-extra", 'a');
    let apps = [
        app("ticker-extra", Some(&extra), "one\n", '1'),
        app("ticker", None, "fleet\n", '3'),
    ];
    let entries = qm.reconcile(&automatic(&apps));
    let (unit, drop_in) = (read(&qm.unit("ticker-extra")), read(&qm.drop_in("ticker")));

    // The device restarts: QM's /etc loses what the agent wrote there and
    // keeps what the OS image holds, and the agent starts again.
    std::fs::remove_file(qm.unit("ticker-extra")).expect("the unit removed");
    std::fs::remove_dir_all(qm.drop_in("ticker").parent().expect("a directory"))
        .expect("the drop-in removed");
    qm.restart();
    qm.stand_ins.forget_calls();

    // In safe mode too: what is put back is what ran.
    let again = qm.reconcile(&desired("safe", &apps));

    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(read(&qm.drop_in("ticker")), drop_in);
    assert_eq!(read(&qm.unit("ticker")), BAKED_UNIT);
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker-extra.service",
            "systemctl daemon-reload",
            "systemctl restart ticker.service",
        ]
    );
    // Nothing is pulled, and the app is checked as after any activation.
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.calls(&health_check("ticker-extra")).len(), 1);
    assert_eq!(again, entries);
    assert_eq!(entry(&again, "ticker-extra").update, updated('1'));
    assert_eq!(entry(&again, "ticker").update, updated('3'));

    // Once it is back, nothing is done again.
    qm.stand_ins.forget_calls();
    assert_eq!(qm.reconcile(&desired("safe", &apps)), entries);
    assert_eq!(qm.changes(), [""; 0]);
}

#[test]
fn a_unit_that_is_there_with_another_content_is_not_put_back() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let apps = [app("ticker-extra", Some(&extra), "one\n", '1')];
    let entries = qm.reconcile(&automatic(&apps));
    let changed = format!("{}# changed by hand\n", read(&qm.unit("ticker-extra")));
    std::fs::write(qm.unit("ticker-extra"), &changed).expect("the unit changed");
    qm.stand_ins.forget_calls();

    assert_eq!(qm.reconcile(&automatic(&apps)), entries);
    assert_eq!(read(&qm.unit("ticker-extra")), changed);
    assert_eq!(qm.changes(), [""; 0]);
}

/// The reference a device is given for `image` behind a registry front.
fn through_the_front(image: &str) -> String {
    format!("reg.example.com/{image}")
}

#[test]
fn a_revision_named_with_another_image_reference_is_the_one_the_agent_holds() {
    let mut qm = Qm::quick();
    let extra = image("ticker-extra", 'a');
    let apps = [app("ticker-extra", Some(&extra), "one\n", '1')];
    let entries = qm.reconcile(&automatic(&apps));
    let unit = read(&qm.unit("ticker-extra"));
    let state = qm.app_dir("ticker-extra").join("state.json");
    let kept = read(&state);
    qm.stand_ins.forget_calls();

    // The same revision and config, pulled from somewhere else from now
    // on: nothing of it is new, in safe mode either.
    let moved = [app(
        "ticker-extra",
        Some(&through_the_front(&extra)),
        "one\n",
        '1',
    )];
    let again = qm.reconcile(&desired("safe", &moved));

    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(again, entries);
    assert_eq!(entry(&again, "ticker-extra").update, updated('1'));
    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(read(&state), kept);
    assert!(unit.contains(&format!("Image={extra}\n")), "{unit}");

    // The device restarts and loses the unit: it is put back with the
    // reference the agent holds, and nothing is asked of a registry.
    std::fs::remove_file(qm.unit("ticker-extra")).expect("the unit removed");
    qm.restart();
    qm.stand_ins.forget_calls();

    let back = qm.reconcile(&desired("safe", &moved));

    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(
        qm.changes(),
        [
            "systemctl daemon-reload",
            "systemctl restart ticker-extra.service",
        ]
    );
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.calls("podman image exists"), [""; 0]);
    assert_eq!(entry(&back, "ticker-extra").update, updated('1'));
    assert_eq!(read(&state), kept);
}

#[test]
fn a_lost_unit_is_put_back_without_a_credential_when_the_desired_state_names_the_front() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    let mut qm = Qm::enrolled(&pki);
    let extra = image("ticker-extra", 'a');
    qm.reconcile(&automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "one\n",
        '1',
    )]));
    let unit = read(&qm.unit("ticker-extra"));

    // The fleet service is given a front, whose credential endpoint gives
    // nothing, and the device restarts and loses the unit.
    server.answer(503, &json!({"error": "not-ready"}));
    let moved = [app(
        "ticker-extra",
        Some(&through_the_front(&extra)),
        "one\n",
        '1',
    )];
    std::fs::remove_file(qm.unit("ticker-extra")).expect("the unit removed");
    qm.restart();
    qm.stand_ins.forget_calls();

    let back = qm.reconcile(&behind(&server.url, &moved));

    assert_eq!(entry(&back, "ticker-extra").update, updated('1'));
    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(server.asked(), []);
    assert_eq!(
        qm.state_files()
            .iter()
            .filter(|(path, _)| path.ends_with("auth.json"))
            .count(),
        0
    );
}

#[test]
fn a_staged_or_previous_revision_named_with_another_image_reference_is_not_pulled_again() {
    let mut qm = Qm::quick();
    let (first_image, second_image) = (image("ticker-extra", 'a'), image("ticker-extra", 'b'));
    let one = app("ticker-extra", Some(&first_image), "one\n", '1');
    let two = app("ticker-extra", Some(&second_image), "two\n", '2');
    qm.reconcile(&automatic(&[one]));
    // The next revision is staged, and its restart held.
    let held = qm.reconcile(&desired("safe", &[two]));
    assert_eq!(entry(&held, "ticker-extra").update, awaiting('2'));
    qm.stand_ins.forget_calls();

    let two_moved = app(
        "ticker-extra",
        Some(&through_the_front(&second_image)),
        "two\n",
        '2',
    );
    let still = qm.reconcile(&desired("safe", std::slice::from_ref(&two_moved)));

    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(still, held);

    // Activated, it runs the image that was pulled for it.
    qm.reconcile(&automatic(&[two_moved]));
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    let unit = read(&qm.unit("ticker-extra"));
    assert!(unit.contains(&format!("Image={second_image}\n")), "{unit}");

    // The revision that ran before is held too.
    qm.stand_ins.forget_calls();
    let one_moved = app(
        "ticker-extra",
        Some(&through_the_front(&first_image)),
        "one\n",
        '1',
    );
    let returned = qm.reconcile(&automatic(&[one_moved]));

    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(entry(&returned, "ticker-extra").update, updated('1'));
    let unit = read(&qm.unit("ticker-extra"));
    assert!(unit.contains(&format!("Image={first_image}\n")), "{unit}");
}

const DAY: i64 = 24 * 60 * 60;

/// The desired state with these apps as a device behind a registry front
/// is given it, with the front's credential endpoint at `url`.
fn behind(url: &str, apps: &[Value]) -> DesiredState {
    let answer = json!({
        "change": 1,
        "release": "r",
        "update_mode": "automatic",
        "os_image": null,
        "apps": apps,
        "registry_host": FRONT,
        "registry_credential_url": url,
    });
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

/// The one request for a credential the tests' device makes.
fn asked_once() -> Vec<Asked> {
    vec![Asked {
        request: "POST /credential".into(),
        client: Some(DID.into()),
    }]
}

/// What a pull of `image` finds to log in at the front with `password`.
fn logged_in(image: &str, password: &str) -> Login {
    Login {
        image: image.into(),
        auth: Some(AuthFile {
            mode: "-rw-------".into(),
            dir_mode: "drwx------".into(),
            content: auth_for(FRONT, DID, password),
        }),
    }
}

#[test]
fn pulls_an_image_of_the_registry_front_with_the_credential_it_asked_for_and_keeps_it_nowhere() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer(200, &issued("S3cr3t-marker", now() + DAY));
    let mut qm = Qm::enrolled(&pki);
    qm.record_logins();
    let extra = through_the_front(&image("ticker-extra", 'a'));
    // An image of another registry is none the front's credential is for.
    let other = format!("localhost:5000/other@{}", sha256('b'));

    let entries = qm.reconcile(&behind(
        &server.url,
        &[
            app("ticker-extra", Some(&extra), "one\n", '1'),
            app("other", Some(&other), "two\n", '2'),
        ],
    ));

    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
    assert_eq!(entry(&entries, "other").update, updated('2'));
    // Podman is told what it is told without a credential.
    assert_eq!(
        qm.calls("podman pull"),
        [
            format!("podman pull {extra}"),
            format!("podman pull {other}")
        ]
    );
    assert_eq!(
        qm.logins(),
        [
            logged_in(&extra, "S3cr3t-marker"),
            Login {
                image: other,
                auth: None
            }
        ]
    );
    assert_eq!(server.asked(), asked_once());
    assert!(!qm.runtime_dir().join("auth.json").exists());

    // The password is in no file the agent keeps and in no argument.
    for (path, content) in qm.state_files() {
        assert!(
            !String::from_utf8_lossy(&content).contains("S3cr3t-marker"),
            "{}",
            path.display()
        );
    }
    let calls = qm.stand_ins.calls().join("\n");
    assert!(!calls.contains("S3cr3t-marker"), "{calls}");

    // A later pull logs in with the credential the agent holds.
    let next = through_the_front(&image("ticker-extra", 'c'));
    qm.reconcile(&behind(
        &server.url,
        &[app("ticker-extra", Some(&next), "three\n", '3')],
    ));
    assert_eq!(qm.logins().last(), Some(&logged_in(&next, "S3cr3t-marker")));
    assert_eq!(server.asked(), asked_once());
}

#[test]
fn pulls_without_a_credential_while_the_desired_state_names_no_credential_endpoint() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    let mut qm = Qm::enrolled(&pki);
    qm.record_logins();
    let extra = through_the_front(&image("ticker-extra", 'a'));

    let entries = qm.reconcile(&automatic(&[app(
        "ticker-extra",
        Some(&extra),
        "one\n",
        '1',
    )]));

    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
    assert_eq!(
        qm.logins(),
        [Login {
            image: extra,
            auth: None
        }]
    );
    assert_eq!(server.asked(), []);
    assert!(!qm.runtime_dir().join("auth.json").exists());
}

#[test]
fn a_credential_the_front_refuses_fails_the_update_with_its_reason_and_nothing_is_pulled() {
    for error in ["not-enrolled", "untrusted", "expired", "no-certificate"] {
        let pki = Pki::new();
        let server = CredentialServer::start(&pki);
        server.answer(401, &json!({"error": error}));
        let mut qm = Qm::enrolled(&pki);
        let extra = through_the_front(&image("ticker-extra", 'a'));
        let wanted = behind(
            &server.url,
            &[app("ticker-extra", Some(&extra), "one\n", '1')],
        );

        let entries = qm.reconcile(&wanted);

        assert_eq!(
            entry(&entries, "ticker-extra").update,
            failed(&format!("registry-{error}"), '1')
        );
        assert_eq!(qm.calls("podman pull"), [""; 0]);
        // A refusal is no attempt that is made again.
        assert_eq!(server.asked(), asked_once());

        // Nor is it asked again while the desired state names the revision.
        assert_not_tried_again(&mut qm, &wanted, &entries);
        assert_eq!(server.asked(), asked_once());
    }
}

#[test]
fn a_credential_endpoint_that_gives_no_credential_is_a_failed_attempt_of_the_pull() {
    let pki = Pki::new();
    let extra = through_the_front(&image("ticker-extra", 'a'));
    let apps = [app("ticker-extra", Some(&extra), "one\n", '1')];

    // Not ready twice, then it is.
    let server = CredentialServer::start(&pki);
    server.answer_next(503, &json!({"error": "not-ready"}));
    server.answer_next(503, &json!({"error": "not-ready"}));
    let mut qm = Qm::enrolled(&pki);
    let entries = qm.reconcile(&behind(&server.url, &apps));
    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
    assert_eq!(server.asked().len(), 3);
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {extra}")]);

    // Never ready.
    let server = CredentialServer::start(&pki);
    server.answer(503, &json!({"error": "not-ready"}));
    let mut qm = Qm::enrolled(&pki);
    let entries = qm.reconcile(&behind(&server.url, &apps));
    assert_eq!(
        entry(&entries, "ticker-extra").update,
        failed("pull-failed", '1')
    );
    assert_eq!(server.asked().len(), 3);
    assert_eq!(qm.calls("podman pull"), [""; 0]);

    // An endpoint whose certificate another CA issued.
    let server = CredentialServer::start(&Pki::new());
    let mut qm = Qm::enrolled(&pki);
    let entries = qm.reconcile(&behind(&server.url, &apps));
    assert_eq!(
        entry(&entries, "ticker-extra").update,
        failed("pull-failed", '1')
    );
    assert_eq!(server.asked(), []);
    assert_eq!(qm.calls("podman pull"), [""; 0]);
}

#[test]
fn a_pull_that_failed_with_a_credential_is_tried_again_with_a_new_one() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer_next(200, &issued("first", now() + DAY));
    server.answer(200, &issued("second", now() + DAY));
    let mut qm = Qm::enrolled(&pki);
    qm.record_logins();
    qm.fail_pulls(1);
    let extra = through_the_front(&image("ticker-extra", 'a'));

    let entries = qm.reconcile(&behind(
        &server.url,
        &[app("ticker-extra", Some(&extra), "one\n", '1')],
    ));

    assert_eq!(entry(&entries, "ticker-extra").update, updated('1'));
    assert_eq!(
        qm.logins(),
        [logged_in(&extra, "first"), logged_in(&extra, "second")]
    );
    assert_eq!(server.asked().len(), 2);
    assert!(!qm.runtime_dir().join("auth.json").exists());

    // The credential of the pull that went through is kept.
    let next = through_the_front(&image("ticker-extra", 'c'));
    qm.reconcile(&behind(
        &server.url,
        &[app("ticker-extra", Some(&next), "three\n", '3')],
    ));
    assert_eq!(qm.logins().last(), Some(&logged_in(&next, "second")));
    assert_eq!(server.asked().len(), 2);
}
