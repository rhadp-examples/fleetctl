//! `host-agent` run as a program and asked over the shared socket: what it
//! answers, what it refuses, and that the socket is its only way in.

use std::collections::BTreeSet;
use std::os::unix::net::UnixListener;
use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::{Duration, Instant};

use hostlink::{Link, Operation, Signals};
use serde_json::json;
use testkit::{program, run, Program, SIGTERM};
use up_rust::communication::ServiceInvocationError;

const HOST_AGENT: &str = env!("CARGO_BIN_EXE_host-agent");
const DID: &str = "0123456789abcdef0123456789abcdef";

/// One test's directory: the shared socket, the device-state service's
/// socket and the machine-id file.
struct Host {
    dir: tempfile::TempDir,
}

impl Host {
    fn new() -> Host {
        let dir = tempfile::Builder::new()
            .prefix("ha")
            .tempdir_in("/tmp")
            .expect("a temporary directory");
        std::fs::write(dir.path().join("machine-id"), format!("{DID}\n")).expect("the machine id");
        Host { dir }
    }

    fn path(&self, name: &str) -> PathBuf {
        self.dir.path().join(name)
    }

    fn socket(&self) -> PathBuf {
        self.path("l.sock")
    }

    fn state_socket(&self) -> PathBuf {
        self.path("d.sock")
    }

    fn agent_args(&self) -> Vec<PathBuf> {
        vec![
            "--socket".into(),
            self.socket(),
            "--device-state-socket".into(),
            self.state_socket(),
            "--machine-id-file".into(),
            self.path("machine-id"),
        ]
    }

    /// Starts the host agent and waits until it listens.
    fn agent(&self) -> Program {
        let agent = Program::start(HOST_AGENT, self.agent_args(), &[]);
        wait_started(&agent);
        agent
    }

    /// Starts the device-state service and waits until it serves.
    fn device_state(&self) -> Program {
        let service = Program::start(
            program("device-state", "device-state"),
            [
                Path::new("serve"),
                Path::new("--socket"),
                &self.state_socket(),
            ],
            &[],
        );
        service
            .wait_stderr(Duration::from_secs(3), |l| l.contains("\"started\""))
            .expect("the device-state service logs its start");
        service
    }

    fn set(&self, pairs: &[&str]) {
        let socket = self.state_socket();
        let mut args = vec!["set"];
        args.extend(pairs);
        args.extend(["--socket", socket.to_str().expect("a path")]);
        let set = run(
            program("device-state", "device-state"),
            args,
            &[],
            Duration::from_secs(5),
        );
        assert_eq!(set.code, Some(0), "device-state set: {}", set.stderr);
    }

    async fn link(&self) -> Link {
        Link::connect(&self.socket())
            .await
            .expect("the link connects")
    }

    fn files(&self) -> BTreeSet<String> {
        std::fs::read_dir(self.dir.path())
            .expect("the directory")
            .map(|e| {
                e.expect("an entry")
                    .file_name()
                    .to_string_lossy()
                    .into_owned()
            })
            .collect()
    }
}

fn wait_started(agent: &Program) {
    agent
        .wait_stderr(Duration::from_secs(10), |l| l.contains("\"started\""))
        .unwrap_or_else(|| panic!("the host agent did not start: {:?}", agent.stderr()));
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
async fn answers_read_status_with_the_did_and_the_architecture() {
    let host = Host::new();
    let _agent = host.agent();
    let status = host.link().await.read_status().await.expect("a status");
    assert_eq!(status.did, DID);
    assert_eq!(status.architecture, architecture());
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_read_signals_with_what_the_device_state_service_holds() {
    let host = Host::new();
    let _service = host.device_state();
    let _agent = host.agent();
    let link = host.link().await;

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
    let absent = Host::new();
    // A listener there that never answers.
    let mute = Host::new();
    let _listener = UnixListener::bind(mute.state_socket()).expect("a listener");

    for (case, host) in [
        ("no socket file", &absent),
        ("a listener that never answers", &mute),
    ] {
        let _agent = host.agent();
        let link = host.link().await;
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
    let host = Host::new();
    let _agent = host.agent();
    let link = host.link().await;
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
    let host = Host::new();
    let agent = host.agent();
    let link = host.link().await;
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

/// The network sockets a process holds, as lsof lists them; `None` when lsof
/// is not installed.
fn network_sockets(pid: u32) -> Option<String> {
    let out = Command::new("lsof")
        .args(["-a", "-n", "-P", "-i", "-p", &pid.to_string()])
        .output()
        .ok()?;
    Some(String::from_utf8_lossy(&out.stdout).into_owned())
}

#[tokio::test(flavor = "multi_thread")]
async fn listens_on_the_shared_socket_alone_and_removes_it_at_its_end() {
    let host = Host::new();
    let mut agent = host.agent();
    assert!(
        host.socket().exists(),
        "no socket file once the agent answers"
    );
    let link = host.link().await;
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
    let by_env = Host::new();
    let env_socket = by_env.socket();
    let args = by_env.agent_args().split_off(2);
    let env_agent = Program::start(
        HOST_AGENT,
        args,
        &[("HOSTLINK_SOCKET", env_socket.to_str().expect("a path"))],
    );
    wait_started(&env_agent);
    assert!(env_socket.exists(), "HOSTLINK_SOCKET was not used");

    let by_flag = Host::new();
    let elsewhere = by_flag.path("other.sock");
    let flag_agent = Program::start(
        HOST_AGENT,
        by_flag.agent_args(),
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
        let host = Host::new();
        let file = host.path("machine-id");
        match content {
            Some(text) => std::fs::write(&file, format!("{text}\n")).expect("the machine id"),
            None => std::fs::remove_file(&file).expect("no machine id"),
        }
        let refused = run(HOST_AGENT, host.agent_args(), &[], Duration::from_secs(5));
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
