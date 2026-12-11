//! `qm-agent` and the link to the host agent: a silent host agent, the
//! socket it uses, and its end.

mod common;

use std::time::{Duration, Instant};

use common::{event, Device, DID, QM_AGENT};
use testkit::{Program, SIGINT, SIGTERM};

#[test]
fn logs_a_silent_host_agent_keeps_running_and_recovers_when_one_starts() {
    let device = Device::new();
    let mut qm = device.qm_agent();

    let (line, unreachable) = event(&qm, "host-agent-unreachable", Duration::from_secs(8))
        .unwrap_or_else(|| panic!("no host-agent-unreachable in {:?}", qm.stderr()));
    assert_eq!(unreachable["level"], "warn");
    assert!(
        line.at >= Duration::from_secs(5) && line.at <= Duration::from_secs(7),
        "logged after {:?}",
        line.at
    );
    assert!(qm.is_running(), "the QM agent gave up");

    let _host = device.host_agent();
    let started = Instant::now();
    let (_, status) = event(&qm, "host-status", Duration::from_secs(15))
        .unwrap_or_else(|| panic!("no host-status in {:?}", qm.stderr()));
    assert!(started.elapsed() <= Duration::from_secs(15));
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
    for with_host in [true, false] {
        for signal in [SIGTERM, SIGINT] {
            let device = Device::new();
            let _host = with_host.then(|| device.host_agent());
            let mut qm = device.qm_agent();
            std::thread::sleep(Duration::from_secs(1));
            assert!(qm.is_running(), "host agent {with_host}: ended by itself");
            qm.signal(signal);
            assert_eq!(
                qm.exit_code(Duration::from_secs(2)),
                Some(0),
                "host agent {with_host}, signal {signal}"
            );
        }
    }
}
