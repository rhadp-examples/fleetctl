//! `qm-agent` and the link to the host agent: a silent host agent, the
//! socket it uses, and its end.

use std::thread;
use std::time::{Duration, Instant};

use testkit::{event, Device, Program, DID, SIGINT, SIGTERM};

const QM_AGENT: &str = env!("CARGO_BIN_EXE_qm-agent");

/// The two waits are given as options, so that the test takes seconds: the
/// defaults are checked where the command line is read.
#[test]
fn logs_a_silent_host_agent_keeps_running_and_recovers_when_one_starts() {
    const ANSWER_LIMIT: Duration = Duration::from_secs(1);
    const ASK_AGAIN: Duration = Duration::from_secs(2);

    let device = Device::new();
    let socket = device.socket();
    let mut qm = Program::start(
        QM_AGENT,
        [
            "--socket",
            socket.to_str().expect("a path"),
            "--answer-limit-seconds",
            "1",
            "--ask-again-seconds",
            "2",
        ],
        &[],
    );

    // The second round would log at the earliest after both waits and the
    // answer limit again; the first line must come well before that.
    let (line, unreachable) = event(&qm, "host-agent-unreachable", ANSWER_LIMIT + ASK_AGAIN)
        .unwrap_or_else(|| panic!("no host-agent-unreachable in {:?}", qm.stderr()));
    assert_eq!(unreachable["level"], "warn");
    assert!(
        line.at >= ANSWER_LIMIT && line.at <= ANSWER_LIMIT + Duration::from_secs(1),
        "logged after {:?}",
        line.at
    );
    assert!(qm.is_running(), "the QM agent gave up");

    let _host = device.host_agent();
    let started = Instant::now();
    let (_, status) = event(&qm, "host-status", ANSWER_LIMIT + ASK_AGAIN)
        .unwrap_or_else(|| panic!("no host-status in {:?}", qm.stderr()));
    assert!(started.elapsed() <= ANSWER_LIMIT + ASK_AGAIN);
    assert_eq!(status["did"], DID);
    assert!(qm.is_running());
}

#[test]
fn takes_the_socket_from_the_flag_then_from_the_variable() {
    let device = Device::new();
    let _host = device.host_agent();
    let socket = device.socket();
    let socket = socket.to_str().expect("a path");

    let by_env = Program::start(QM_AGENT, [""; 0], &[("HOSTLINK_SOCKET", socket)]);
    assert!(
        event(&by_env, "host-status", Duration::from_secs(5)).is_some(),
        "HOSTLINK_SOCKET was not used: {:?}",
        by_env.stderr()
    );

    let nowhere = device.path("none.sock");
    let by_flag = Program::start(
        QM_AGENT,
        ["--socket", socket],
        &[("HOSTLINK_SOCKET", nowhere.to_str().expect("a path"))],
    );
    assert!(
        event(&by_flag, "host-status", Duration::from_secs(5)).is_some(),
        "the variable won over the flag: {:?}",
        by_flag.stderr()
    );
}

#[test]
fn ends_on_a_signal_whether_or_not_the_host_agent_is_reachable() {
    // The four cases wait a second each; they share nothing, so they run
    // side by side.
    let cases: Vec<_> = [true, false]
        .into_iter()
        .flat_map(|with_host| [SIGTERM, SIGINT].map(|signal| (with_host, signal)))
        .map(|(with_host, signal)| {
            thread::spawn(move || {
                let device = Device::new();
                let _host = with_host.then(|| device.host_agent());
                let mut qm = device.qm_agent();
                thread::sleep(Duration::from_secs(1));
                assert!(qm.is_running(), "host agent {with_host}: ended by itself");
                qm.signal(signal);
                assert_eq!(
                    qm.exit_code(Duration::from_secs(2)),
                    Some(0),
                    "host agent {with_host}, signal {signal}"
                );
            })
        })
        .collect();
    for case in cases {
        case.join().expect("the case passes");
    }
}
