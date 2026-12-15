//! `host-agent` run as a program and asked over the shared socket: what it
//! answers, what it refuses, and that the socket is its only way in.

use std::os::unix::net::UnixListener;
use std::time::{Duration, Instant};

use hostlink::{Image, Link, MetricsState, Operation, Os, Qm, Signals};
use serde_json::json;
use testkit::{
    bootc_slot, bootc_status, event, network_sockets, printing, run, wait_started, Device, Program,
    BOOTED_DIGEST, BOOTED_IMAGE, BOOTED_VERSION, DID, ROLLBACK_DIGEST, ROLLBACK_IMAGE,
    ROLLBACK_VERSION, SIGTERM,
};
use up_rust::communication::ServiceInvocationError;

const HOST_AGENT: &str = env!("CARGO_BIN_EXE_host-agent");

async fn link(device: &Device) -> Link {
    Link::connect(&device.socket())
        .await
        .expect("the link connects")
}

fn architecture() -> &'static str {
    if cfg!(target_arch = "aarch64") {
        "aarch64"
    } else {
        "x86_64"
    }
}

fn signals(pairs: &[(&str, &str)]) -> Signals {
    Signals {
        signals: pairs
            .iter()
            .map(|(n, v)| ((*n).to_string(), (*v).to_string()))
            .collect(),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_status_with_the_did_the_architecture_and_the_device_type() {
    // An image holds the device type it was built for; a host without the
    // file has none to tell.
    for device_type in [Some("demo-a"), None] {
        let host = Device::new();
        if let Some(name) = device_type {
            host.set_device_type(name);
        }
        let _agent = host.host_agent();
        let status = link(&host).await.read_status().await.expect("a status");
        assert_eq!(status.did, DID);
        assert_eq!(status.architecture, architecture());
        assert_eq!(status.device_type.as_deref(), device_type);

        // The app agent logs what it was told, the device type included.
        let qm = host.app_agent();
        let (_, logged) = event(&qm, "host-status", Duration::from_secs(5))
            .unwrap_or_else(|| panic!("no host-status in {:?}", qm.stderr()));
        assert_eq!(logged["did"], DID);
        assert_eq!(logged["device_type"], json!(device_type));
    }
}

fn image(image: &str, digest: &str, version: &str) -> Option<Image> {
    Some(Image {
        image: image.into(),
        digest: digest.into(),
        version: Some(version.into()),
    })
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_status_with_the_os_images_bootc_names_and_whether_qm_is_active() {
    // A new device's bootc names a booted image and one to roll back to, and
    // its systemctl calls QM active.
    let host = Device::new();
    let _agent = host.host_agent();
    let link = link(&host).await;
    let status = link.read_status().await.expect("a status");
    assert_eq!(
        status.os,
        Os::Images {
            booted: image(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION),
            staged: None,
            rollback: image(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION),
        }
    );
    assert_eq!(status.qm, Qm::Running);
    assert_eq!(status.did, DID);

    // Both programs are asked for every status: what they say next is what
    // the next status holds. systemctl exits 3 for a unit that is not
    // active.
    let staged_digest = format!("sha256:{}", "3".repeat(64));
    let booted = bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION);
    let staged = bootc_slot("ghcr.io/ns/os:3", &staged_digest, "3.0");
    host.set_bootc(&printing(
        &bootc_status(&booted, &staged, &json!(null)).to_string(),
    ));
    for (said, code) in [("inactive", 3), ("failed", 3), ("activating", 3), ("", 4)] {
        host.set_systemctl(&format!("#!/bin/sh\necho '{said}'\nexit {code}\n"));
        let status = link.read_status().await.expect("a status");
        assert_eq!(status.qm, Qm::Stopped, "systemctl says {said:?}");
        assert_eq!(
            status.os,
            Os::Images {
                booted: image(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION),
                staged: image("ghcr.io/ns/os:3", &staged_digest, "3.0"),
                rollback: None,
            },
            "systemctl says {said:?}"
        );
    }

    // On the link the status is the object the app agent reads: three slots,
    // each null or an image, and QM's state as a word.
    host.set_systemctl(&printing("active"));
    let answer = link
        .request(Operation::ReadStatus.resource_id(), None, 5_000)
        .await
        .expect("an answer")
        .expect("a payload");
    let read: serde_json::Value = serde_json::from_slice(&answer.payload()).expect("JSON");
    assert_eq!(
        read["os"],
        json!({
            "booted": {"image": BOOTED_IMAGE, "digest": BOOTED_DIGEST, "version": BOOTED_VERSION},
            "staged": {"image": "ghcr.io/ns/os:3", "digest": staged_digest, "version": "3.0"},
            "rollback": null,
        })
    );
    assert_eq!(read["qm"], "running");
}

/// Whether a call of the host's stand-ins names the host's logger.
fn names_the_logger(call: &str) -> bool {
    call.split(' ').any(|arg| arg == "pmlogger.service")
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_status_with_whether_the_hosts_logger_records_as_its_image_says() {
    use MetricsState::{Active, Inactive};
    // The image's file, what the host's systemctl answers for the logger
    // (exit code, what it prints, and after how many seconds), and what the
    // status says of the host's metrics.
    let (on, off) = (Some("on"), Some("off"));
    let cases = [
        ("on, active", on, 0, "active", 0, Active),
        ("on, inactive", on, 3, "inactive", 0, Inactive),
        ("on, failed", on, 3, "failed", 0, Inactive),
        ("on, exit 3", on, 3, "", 0, Inactive),
        ("on, hangs", on, 0, "active", 30, Inactive),
        ("off", off, 0, "active", 0, Inactive),
        ("no file", None, 0, "active", 0, Inactive),
        (
            "on and a second line",
            Some("on\nx"),
            0,
            "active",
            0,
            Inactive,
        ),
    ];
    for (case, file, code, said, after, want) in cases {
        let host = Device::new();
        if let Some(value) = file {
            host.set_host_metrics(value);
        }
        host.host_stand_ins().answer_after(
            "systemctl is-active pmlogger.service",
            Duration::from_secs(after),
            code,
            said,
        );
        let _agent = host.host_agent();
        let link = link(&host).await;
        for _ in 0..2 {
            let asked = Instant::now();
            let status = link.read_status().await.expect("a status");
            assert!(
                asked.elapsed() < Duration::from_secs(4),
                "{case}: answered after {:?}",
                asked.elapsed()
            );
            assert_eq!(status.metrics.state, want, "{case}");
            // The rest of the status is as without host metrics.
            assert_eq!(status.qm, Qm::Running, "{case}");
            assert_eq!(status.did, DID, "{case}");
        }
        let asked: Vec<String> = host
            .host_stand_ins()
            .calls()
            .into_iter()
            .filter(|call| names_the_logger(call))
            .collect();
        if file == Some("on") {
            // Asked with every status, and asked nothing else.
            assert_eq!(asked, ["systemctl is-active pmlogger.service"; 2], "{case}");
        } else {
            assert_eq!(asked, Vec::<String>::new(), "{case}");
        }
    }

    // On the link the answer carries the state as an object.
    let host = Device::new();
    host.set_host_metrics("on");
    host.host_stand_ins()
        .answer("systemctl is-active pmlogger.service", 0, "active");
    let _agent = host.host_agent();
    let link = link(&host).await;
    let answer = link
        .request(Operation::ReadStatus.resource_id(), None, 5_000)
        .await
        .expect("an answer")
        .expect("a payload");
    let read: serde_json::Value = serde_json::from_slice(&answer.payload()).expect("JSON");
    assert_eq!(read["metrics"], json!({"state": "active"}));
    host.host_stand_ins()
        .answer("systemctl is-active pmlogger.service", 3, "inactive");
    let answer = link
        .request(Operation::ReadStatus.resource_id(), None, 5_000)
        .await
        .expect("an answer")
        .expect("a payload");
    let read: serde_json::Value = serde_json::from_slice(&answer.payload()).expect("JSON");
    assert_eq!(read["metrics"], json!({"state": "inactive"}));
}

/// What `bootc status --json` printed on a device booted from the image of
/// device type `demo-a`: AutoSD 10 with bootc 1.17.5, on aarch64, with one
/// deployment and an image that names no version.
const BOOTC_ON_A_DEVICE: &str = include_str!("fixtures/bootc-1.17.5-status.json");

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_status_with_the_image_bootc_prints_on_a_booted_device() {
    let host = Device::new();
    host.set_bootc(&printing(BOOTC_ON_A_DEVICE.trim_end()));
    let _agent = host.host_agent();
    let link = link(&host).await;

    let status = link.read_status().await.expect("a status");
    assert_eq!(
        status.os,
        Os::Images {
            booted: Some(Image {
                image: "localhost/fleet-device-demo-a:latest".into(),
                digest: "sha256:0c11e629969cd855977fe4de8a4c014201223d5811c84211a3b5c37558ef08cf"
                    .into(),
                version: None,
            }),
            staged: None,
            rollback: None,
        }
    );
    // The device's systemctl printed `active` for QM once it had started.
    assert_eq!(status.qm, Qm::Running);
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_status_with_an_unknown_os_while_bootc_does_not_tell_its_status() {
    let no_status = json!({"apiVersion": "org.containers.bootc/v1", "kind": "BootcHost"});
    let no_digest = json!({"status": {"booted": {"image": {"image": {"image": "ghcr.io/ns/os"}}}}});
    // Each with what the line that says so holds as bootc's standard error:
    // only a bootc that exited other than 0 adds it.
    let cases = [
        ("no file", None, json!(null)),
        (
            "a script that writes an error and exits 1",
            Some("#!/bin/sh\necho 'error: Status: not booted' >&2\nexit 1\n".to_string()),
            json!("error: Status: not booted"),
        ),
        ("a script that prints x", Some(printing("x")), json!(null)),
        (
            "a script that prints its status and exits 1",
            Some(format!(
                "#!/bin/sh\necho '{}'\nexit 1\n",
                bootc_status(&json!(null), &json!(null), &json!(null))
            )),
            json!(""),
        ),
        (
            "JSON without a status",
            Some(printing(&no_status.to_string())),
            json!(null),
        ),
        (
            "an image without its digest",
            Some(printing(&no_digest.to_string())),
            json!(null),
        ),
    ];
    for (case, script, stderr) in cases {
        let host = Device::new();
        host.set_device_type("demo-a");
        match script {
            Some(script) => host.set_bootc(&script),
            None => std::fs::remove_file(host.bootc()).expect("no bootc"),
        }
        let agent = host.host_agent();
        let link = link(&host).await;
        for _ in 0..3 {
            let status = link.read_status().await.expect("a status");
            assert_eq!(status.os, Os::unknown("bootc-unavailable"), "{case}");
            assert_eq!(status.did, DID, "{case}");
            assert_eq!(status.architecture, architecture(), "{case}");
            assert_eq!(status.device_type.as_deref(), Some("demo-a"), "{case}");
            assert_eq!(status.qm, Qm::Running, "{case}");
        }
        let lines = |event: &str| -> Vec<serde_json::Value> {
            agent
                .stderr()
                .iter()
                .filter_map(|line| serde_json::from_str::<serde_json::Value>(&line.text).ok())
                .filter(|line| line["event"] == event)
                .collect()
        };
        let said = |event: &str| lines(event).len();
        // Said when it begins, not with every status.
        assert_eq!(said("bootc-unavailable"), 1, "{case}: {:?}", agent.stderr());
        assert_eq!(lines("bootc-unavailable")[0]["stderr"], stderr, "{case}");

        // And said again only after bootc told its status in between.
        let booted = bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION);
        host.set_bootc(&printing(
            &bootc_status(&booted, &json!(null), &json!(null)).to_string(),
        ));
        let status = link.read_status().await.expect("a status");
        assert_eq!(
            status.os,
            Os::Images {
                booted: image(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION),
                staged: None,
                rollback: None,
            },
            "{case}"
        );
        host.set_bootc("#!/bin/sh\nexit 1\n");
        let status = link.read_status().await.expect("a status");
        assert_eq!(status.os, Os::unknown("bootc-unavailable"), "{case}");
        assert_eq!(said("bootc-unavailable"), 2, "{case}: {:?}", agent.stderr());
    }
}

/// A bootc that never answers must not keep the status from the app agent,
/// which waits 5 s for it.
#[tokio::test(flavor = "multi_thread")]
async fn answers_read_status_within_its_limit_while_bootc_and_systemctl_hang() {
    let host = Device::new();
    host.set_bootc("#!/bin/sh\nexec sleep 30\n");
    host.set_systemctl("#!/bin/sh\nexec sleep 30\n");
    let _agent = host.host_agent();
    let link = link(&host).await;
    let asked = Instant::now();
    let status = link.read_status().await.expect("a status");
    assert!(
        asked.elapsed() < Duration::from_secs(4),
        "answered after {:?}",
        asked.elapsed()
    );
    assert_eq!(status.os, Os::unknown("bootc-unavailable"));
    assert_eq!(status.qm, Qm::Stopped);
    assert_eq!(status.did, DID);
}

#[tokio::test(flavor = "multi_thread")]
async fn tells_qm_absent_and_asks_systemctl_nothing_of_it_on_an_image_without_qm() {
    // A systemctl that calls every unit active: only the file decides.
    for (file, qm) in [
        (Some("off"), Qm::Absent),
        (Some("on"), Qm::Running),
        (Some("no"), Qm::Running),
        (None, Qm::Running),
    ] {
        let host = Device::new();
        if let Some(file) = file {
            host.set_qm(file);
        }
        let _agent = host.host_agent();
        let link = link(&host).await;
        let status = link.read_status().await.expect("a status");
        assert_eq!(status.qm, qm, "{file:?}");
        let asked = host
            .host_stand_ins()
            .calls()
            .iter()
            .any(|call| call == "systemctl is-active qm.service");
        assert_eq!(asked, qm != Qm::Absent, "{file:?}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_signals_with_what_the_device_state_service_holds() {
    let host = Device::new();
    let _service = host.device_state();
    let _agent = host.host_agent();
    let link = link(&host).await;

    assert_eq!(link.read_signals().await.expect("signals"), signals(&[]));

    host.set(&["safe-to-update=true", "accessory=connected"]);
    assert_eq!(
        link.read_signals().await.expect("signals"),
        signals(&[("accessory", "connected"), ("safe-to-update", "true")])
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_unavailable_while_the_device_state_service_is_silent() {
    // Nothing at the service's socket path.
    let absent = Device::new();
    // A listener there that never answers.
    let mute = Device::new();
    let _listener = UnixListener::bind(mute.state_socket()).expect("a listener");

    for (case, host) in [
        ("no socket file", &absent),
        ("a listener that never answers", &mute),
    ] {
        let _agent = host.host_agent();
        let link = link(host).await;
        let asked = Instant::now();
        match link.read_signals().await {
            Err(ServiceInvocationError::Unavailable(message)) => {
                assert_eq!(message, "device-state-unavailable", "{case}");
            }
            other => panic!("{case}: {other:?}"),
        }
        assert!(
            asked.elapsed() < Duration::from_secs(3),
            "{case}: {:?}",
            asked.elapsed()
        );
        assert_eq!(
            link.read_status().await.expect("a status").did,
            DID,
            "{case}"
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_the_six_operations_refuses_any_other_resource_and_changes_nothing_by_a_refusal() {
    // A host with nothing to roll back to, nothing staged, and no
    // device-state service.
    let host = Device::new();
    let booted = bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION);
    host.host_stand_ins().answer(
        "bootc status",
        0,
        &bootc_status(&booted, &json!(null), &json!(null)).to_string(),
    );
    let _agent = host.host_agent();
    let link = link(&host).await;
    let before = host.files();

    assert_eq!(link.read_status().await.expect("a status").did, DID);
    for op in Operation::ALL {
        let answer = link.request(op.resource_id(), None, 5_000).await;
        let refusal = match (op, answer) {
            (Operation::ReadStatus, Ok(Some(_))) => continue,
            // Nothing is queued for the next boot: there is nothing to
            // drop, and nothing is run for it.
            (Operation::Drop, Ok(Some(answer))) => {
                let dropped: serde_json::Value =
                    serde_json::from_slice(&answer.payload()).expect("JSON");
                assert_eq!(dropped, json!({"digest": null}));
                continue;
            }
            (Operation::ReadSignals, Err(ServiceInvocationError::Unavailable(message))) => {
                (message, "device-state-unavailable")
            }
            (Operation::Stage, Err(ServiceInvocationError::InvalidArgument(message))) => {
                (message, "not-pinned")
            }
            (Operation::Activate, Err(ServiceInvocationError::FailedPrecondition(message))) => {
                (message, "not-staged")
            }
            (Operation::RollBack, Err(ServiceInvocationError::FailedPrecondition(message))) => {
                (message, "no-rollback-image")
            }
            (_, other) => panic!("{}: {other:?}", op.name()),
        };
        assert_eq!(refusal.0, refusal.1, "{}", op.name());
    }
    // A seventh resource is none of the host agent's, whatever it carries.
    let payload = json!({"digest": BOOTED_DIGEST, "image": BOOTED_IMAGE});
    match link.request(0x0007, Some(&payload), 5_000).await {
        Err(ServiceInvocationError::PermissionDenied(message)) => {
            assert_eq!(message, "operation-not-allowed");
        }
        other => panic!("a seventh resource: {other:?}"),
    }

    // The refusals ran nothing but the questions of a status, and wrote
    // nothing.
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json" || call == "systemctl is-active qm.service",
            "the agent ran {call:?}"
        );
    }
    assert_eq!(host.files(), before, "the agent changed its directory");
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_every_resource_that_is_not_one_of_the_six_operations() {
    let host = Device::new();
    let agent = host.host_agent();
    let link = link(&host).await;
    let before = host.files();

    let payload = json!({"run": "touch /tmp/owned"});
    for resource_id in [0x0007u16, 0x0100, 0x7FFF] {
        let asked = Instant::now();
        match link.request(resource_id, Some(&payload), 5_000).await {
            Err(ServiceInvocationError::PermissionDenied(message)) => {
                assert_eq!(message, "operation-not-allowed", "{resource_id:#06x}");
            }
            other => panic!("{resource_id:#06x}: {other:?}"),
        }
        assert!(
            asked.elapsed() < Duration::from_secs(2),
            "{resource_id:#06x}"
        );
        let logged = agent
            .wait_stderr(Duration::from_secs(2), |l| {
                serde_json::from_str::<serde_json::Value>(l).is_ok_and(|line| {
                    line["event"] == "refused" && line["resource_id"] == resource_id
                })
            })
            .is_some();
        assert!(
            logged,
            "{resource_id:#06x}: no refusal in {:?}",
            agent.stderr()
        );
    }
    assert_eq!(host.files(), before, "the agent changed its directory");
    assert_eq!(link.read_status().await.expect("a status").did, DID);
}

#[tokio::test(flavor = "multi_thread")]
async fn listens_on_the_shared_socket_alone_and_removes_it_at_its_end() {
    let host = Device::new();
    let mut agent = host.host_agent();
    assert!(
        host.socket().exists(),
        "no socket file once the agent answers"
    );
    let link = link(&host).await;
    link.read_status().await.expect("a status over the socket");
    if let Some(sockets) = network_sockets(agent.id()) {
        assert_eq!(sockets, "", "the agent holds network sockets");
    }
    drop(link);

    agent.signal(SIGTERM);
    assert_eq!(agent.exit_code(Duration::from_secs(2)), Some(0));
    assert!(
        !host.socket().exists(),
        "the socket file outlived the agent"
    );

    // The variable names the socket when the flag does not, and the flag
    // wins over the variable.
    let by_env = Device::new();
    let env_socket = by_env.socket();
    let args = by_env.host_agent_args().split_off(2);
    let env_agent = Program::start(
        HOST_AGENT,
        args,
        &[("HOSTLINK_SOCKET", env_socket.to_str().expect("a path"))],
    );
    wait_started(&env_agent);
    assert!(env_socket.exists(), "HOSTLINK_SOCKET was not used");

    let by_flag = Device::new();
    let elsewhere = by_flag.path("other.sock");
    let flag_agent = Program::start(
        HOST_AGENT,
        by_flag.host_agent_args(),
        &[("HOSTLINK_SOCKET", elsewhere.to_str().expect("a path"))],
    );
    wait_started(&flag_agent);
    assert!(by_flag.socket().exists(), "--socket was not used");
    assert!(!elsewhere.exists(), "the variable won over the flag");
}

#[test]
fn refuses_to_start_on_a_machine_id_file_it_cannot_use() {
    let uppercase = DID.replacen('a', "A", 1);
    let not_hex = DID.replacen('a', "g", 1);
    let cases = [
        ("a missing file", None),
        ("an empty file", Some("")),
        ("31 characters", Some(&DID[..31])),
        ("an uppercase letter", Some(uppercase.as_str())),
        ("a letter that is not hexadecimal", Some(not_hex.as_str())),
    ];
    for (case, content) in cases {
        let host = Device::new();
        let file = host.machine_id();
        match content {
            Some(text) => std::fs::write(&file, format!("{text}\n")).expect("the machine id"),
            None => std::fs::remove_file(&file).expect("no machine id"),
        }
        let refused = run(
            HOST_AGENT,
            host.host_agent_args(),
            &[],
            Duration::from_secs(5),
        );
        assert_eq!(refused.code, Some(1), "{case}: {}", refused.stderr);
        assert!(
            refused.took < Duration::from_secs(2),
            "{case}: took {:?}",
            refused.took
        );
        assert!(
            refused.stderr.contains(file.to_str().expect("a path")),
            "{case}: stderr does not name the file: {}",
            refused.stderr
        );
        assert_eq!(
            refused.stderr.lines().count(),
            1,
            "{case}: {}",
            refused.stderr
        );
        assert!(!host.socket().exists(), "{case}: a socket was created");
    }
}

#[test]
fn refuses_to_start_on_a_device_type_file_that_does_not_hold_one_name() {
    let too_long = "a".repeat(64);
    let cases = [
        ("an empty file", ""),
        ("a name the catalog does not take", "Demo A\n"),
        ("two lines", "demo-a\ndemo-b\n"),
        ("an empty line before the name", "\ndemo-a\n"),
        ("a name that starts with a hyphen", "-demo\n"),
        ("a name of 64 characters", too_long.as_str()),
    ];
    for (case, content) in cases {
        let host = Device::new();
        let file = host.device_type_file();
        std::fs::write(&file, content).expect("the device type");
        let refused = run(
            HOST_AGENT,
            host.host_agent_args(),
            &[],
            Duration::from_secs(5),
        );
        assert_eq!(refused.code, Some(1), "{case}: {}", refused.stderr);
        assert!(
            refused.stderr.contains(file.to_str().expect("a path")),
            "{case}: stderr does not name the file: {}",
            refused.stderr
        );
        assert_eq!(
            refused.stderr.lines().count(),
            1,
            "{case}: {}",
            refused.stderr
        );
        assert!(!host.socket().exists(), "{case}: a socket was created");
    }
}
