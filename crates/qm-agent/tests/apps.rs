//! The app reconciler on a state directory and a units directory of one
//! test, with stand-ins for `podman` and `systemctl`: what it pulls, writes
//! and restarts for a desired state, and what it says of each app. And the
//! agent as a program, which runs it.

use std::path::PathBuf;
use std::thread;
use std::time::{Duration, Instant};

use qm_agent::apps::{Config, Entry, Reconciler, Update, UpdateState};
use qm_agent::desired::{self, DesiredState};
use serde_json::{json, Value};
use testkit::{event, Device, StandIns};

/// The config file of the demo workload, as the app reads it.
const CONFIG_PATH: &str = "/etc/ticker/config.toml";

/// The version of the OS image the device has booted.
const BOOTED: &str = "2.0";

/// QM as one test has it: the agent's state directory, the units directory,
/// the stand-ins, and a reconciler on them.
struct Qm {
    dir: tempfile::TempDir,
    stand_ins: StandIns,
    reconciler: Reconciler,
}

impl Qm {
    /// A QM without any app the agent brought, whose reconciler waits
    /// `pull_retry` before it pulls an image again.
    fn new(pull_retry: Duration) -> Qm {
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
            reconciler: Reconciler::new(config),
        }
    }

    /// A QM whose failed pulls cost a test no time.
    fn quick() -> Qm {
        Qm::new(Duration::from_millis(20))
    }

    /// Reconciles on a device that has booted [`BOOTED`].
    fn reconcile(&mut self, desired: &DesiredState) -> Vec<Entry> {
        self.reconciler.reconcile(desired, Some(BOOTED))
    }

    /// Reconciles, and runs `check` while the stand-ins answer the first
    /// call that begins with `call`, which this gives a delay for it.
    fn reconcile_and_check_during(
        &mut self,
        desired: &DesiredState,
        call: &str,
        check: impl FnOnce(&StandIns),
    ) -> Vec<Entry> {
        self.stand_ins
            .answer_after(call, Duration::from_millis(500), 0, "");
        let stand_ins = self.stand_ins.clone();
        let reconciler = &mut self.reconciler;
        thread::scope(|scope| {
            let run = scope.spawn(move || reconciler.reconcile(desired, Some(BOOTED)));
            loop {
                if stand_ins.calls().iter().any(|made| made.starts_with(call)) {
                    check(&stand_ins);
                    break;
                }
                assert!(!run.is_finished(), "the reconcile ended without {call:?}");
                thread::sleep(Duration::from_millis(5));
            }
            run.join().expect("the reconcile")
        })
    }

    /// The unit of the app `name` in the units directory.
    fn unit(&self, name: &str) -> PathBuf {
        self.dir.path().join(format!("units/{name}.container"))
    }

    /// The drop-in the agent writes for the unit of the app `name`.
    fn drop_in(&self, name: &str) -> PathBuf {
        self.dir
            .path()
            .join(format!("units/{name}.container.d/10-fleet.conf"))
    }

    /// Where the app `name` is shown its config file `path` from.
    fn config_file(&self, name: &str, path: &str) -> PathBuf {
        self.dir.path().join(format!(
            "state/apps/{name}/config/{}",
            path.trim_start_matches('/')
        ))
    }

    /// The content of each kept revision's file `path` of the app `name`,
    /// sorted.
    fn kept_configs(&self, name: &str, path: &str) -> Vec<String> {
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

    /// The calls of the stand-ins so far that begin with `call`.
    fn calls(&self, call: &str) -> Vec<String> {
        self.stand_ins
            .calls()
            .into_iter()
            .filter(|made| made.starts_with(call))
            .collect()
    }

    /// The calls of `systemctl` so far that change something.
    fn changes(&self) -> Vec<String> {
        self.stand_ins
            .calls()
            .into_iter()
            .filter(|made| made.starts_with("systemctl ") && !made.contains(" is-active "))
            .collect()
    }
}

fn read(path: &std::path::Path) -> String {
    std::fs::read_to_string(path).unwrap_or_else(|err| panic!("{}: {err}", path.display()))
}

/// An image by a digest of the one letter `digest`.
fn image(name: &str, digest: char) -> String {
    format!("quay.io/ns/{name}@sha256:{}", digest.to_string().repeat(64))
}

/// The revision the fleet service would name with the letter `letter`.
fn revision(letter: char) -> String {
    format!("sha256:{}", letter.to_string().repeat(64))
}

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
        "revision": revision(letter),
        "config_digest": format!("sha256:{}", letter.to_string().repeat(63) + "0"),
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
        revision: Some(revision(letter)),
        failed_revision: None,
    })
}

/// The index of the first call that begins with `call`.
fn first(calls: &[String], call: &str) -> Option<usize> {
    calls.iter().position(|made| made.starts_with(call))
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
    assert_eq!(extra_entry.revision, Some(revision('1')));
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
        let run = scope.spawn(|| reconciler.reconcile(&second, Some(BOOTED)));
        while !run.is_finished() {
            let pulls = stand_ins
                .calls()
                .iter()
                .filter(|made| made.starts_with("podman pull"))
                .count();
            while seen.len() < pulls {
                seen.push(Instant::now());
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
    let failed = Some(Update {
        state: UpdateState::Failed,
        reason: Some("pull-failed".into()),
        revision: Some(revision('2')),
        failed_revision: None,
    });
    let extra_entry = entry(&entries, "ticker-extra");
    assert_eq!(extra_entry.update, failed);
    // What runs is what ran: its unit, its config, and nothing was told to
    // systemd.
    assert_eq!(extra_entry.revision, Some(revision('1')));
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(read(&qm.unit("ticker-extra")), unit);
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "one\n");

    // The revision that failed is not tried again.
    qm.stand_ins.forget_calls();
    let again = qm.reconcile(&second);
    assert_eq!(qm.calls("podman pull"), [""; 0]);
    assert_eq!(qm.changes(), [""; 0]);
    assert_eq!(entry(&again, "ticker-extra").update, failed);

    // Another one is.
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
    assert_eq!(changed.revision, Some(revision('2')));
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
                let signal = format!("systemctl kill --signal=SIGHUP {name}.service");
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
                "reload" => vec![format!("systemctl kill --signal=SIGHUP {name}.service")],
                _ => vec![],
            };
            assert_eq!(qm.changes(), told, "{case}");
            assert_eq!(qm.calls("podman pull"), [""; 0], "{case}");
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
            revision: Some(revision('2')),
            failed_revision: None,
        })
    );
    // It is staged, and what runs is what ran.
    assert_eq!(qm.calls("podman pull"), [format!("podman pull {two}")]);
    assert_eq!(held.revision, Some(revision('1')));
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
    assert_eq!(activated.revision, Some(revision('2')));
    assert!(read(&qm.unit("ticker-extra")).contains(&two));
    assert_eq!(read(&qm.config_file("ticker-extra", CONFIG_PATH)), "two\n");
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

    let qm = device.qm_agent();

    let (_, update) = event(&qm, "app-update", Duration::from_secs(10))
        .unwrap_or_else(|| panic!("no app-update in {:?}", qm.stderr()));
    assert_eq!(update["app"], "ticker-extra");
    assert_eq!(update["state"], "Updated");
    assert_eq!(update["revision"], revision('1'));
    assert_eq!(
        device.stand_ins().calls(),
        [
            format!("podman image exists {extra}"),
            format!("podman pull {extra}"),
            "systemctl daemon-reload".to_string(),
            "systemctl restart ticker-extra.service".to_string(),
        ]
    );
    let unit = read(&device.units_dir().join("ticker-extra.container"));
    assert!(unit.contains(&format!("Image={extra}\n")), "{unit}");
}
