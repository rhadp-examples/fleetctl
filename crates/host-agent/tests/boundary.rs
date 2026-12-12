//! `host-agent` run as a program and asked over the shared socket: what it
//! answers, what it refuses, and that the socket is its only way in.

use std::os::unix::net::UnixListener;
use std::time::{Duration, Instant};

use hostlink::{Link, Operation, Signals};
use serde_json::json;
use testkit::{event, network_sockets, run, wait_started, Device, Program, DID, SIGTERM};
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

        // The QM agent logs what it was told, the device type included.
        let qm = host.qm_agent();
        let (_, logged) = event(&qm, "host-status", Duration::from_secs(5))
            .unwrap_or_else(|| panic!("no host-status in {:?}", qm.stderr()));
        assert_eq!(logged["did"], DID);
        assert_eq!(logged["device_type"], json!(device_type));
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
async fn accepts_stage_activate_and_roll_back_without_doing_them() {
    let host = Device::new();
    let _agent = host.host_agent();
    let link = link(&host).await;
    let before = host.files();

    let image = json!({"image": format!("quay.io/x/os@sha256:{}", "ab".repeat(32))});
    let calls = [
        (Operation::Stage, Some(&image)),
        (Operation::Activate, None),
        (Operation::RollBack, None),
    ];
    for (op, payload) in calls {
        match link.request(op.resource_id(), payload, 5_000).await {
            Err(ServiceInvocationError::Unimplemented(message)) => {
                assert_eq!(message, "not-implemented", "{}", op.name());
            }
            other => panic!("{}: {other:?}", op.name()),
        }
    }
    assert_eq!(host.files(), before, "the agent changed its directory");
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_every_resource_that_is_not_one_of_the_five_operations() {
    let host = Device::new();
    let agent = host.host_agent();
    let link = link(&host).await;
    let before = host.files();

    let payload = json!({"run": "touch /tmp/owned"});
    for resource_id in [0x0006u16, 0x0100, 0x7FFF] {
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
