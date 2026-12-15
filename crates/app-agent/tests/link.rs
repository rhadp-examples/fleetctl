//! `app-agent` and the link to the host agent: a silent host agent, the
//! socket it uses, a start without what enrolling needs, and its end.

use std::io::ErrorKind;
use std::net::TcpListener;
use std::thread;
use std::time::{Duration, Instant};

use serde_json::json;
use testkit::{event, network_sockets, Device, Program, DID, SIGINT, SIGTERM};

const APP_AGENT: &str = env!("CARGO_BIN_EXE_app-agent");

/// The two waits are given as options, so that the test takes seconds: the
/// defaults are checked where the command line is read.
#[test]
fn logs_a_silent_host_agent_keeps_running_and_recovers_when_one_starts() {
    const ANSWER_LIMIT: Duration = Duration::from_secs(1);
    const ASK_AGAIN: Duration = Duration::from_secs(2);

    let device = Device::new();
    let socket = device.socket();
    let mut qm = Program::start(
        APP_AGENT,
        [
            "--socket",
            socket.to_str().expect("a path"),
            "--answer-limit-seconds",
            "1",
            "--ask-again-seconds",
            "2",
        ],
        &[("PATH", &device.app_agent_path())],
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
    assert!(qm.is_running(), "the app agent gave up");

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

    let path = device.app_agent_path();
    let by_env = Program::start(
        APP_AGENT,
        [""; 0],
        &[("HOSTLINK_SOCKET", socket), ("PATH", &path)],
    );
    assert!(
        event(&by_env, "host-status", Duration::from_secs(5)).is_some(),
        "HOSTLINK_SOCKET was not used: {:?}",
        by_env.stderr()
    );

    let nowhere = device.path("none.sock");
    let by_flag = Program::start(
        APP_AGENT,
        ["--socket", socket],
        &[
            ("HOSTLINK_SOCKET", nowhere.to_str().expect("a path")),
            ("PATH", &path),
        ],
    );
    assert!(
        event(&by_flag, "host-status", Duration::from_secs(5)).is_some(),
        "the variable won over the flag: {:?}",
        by_flag.stderr()
    );
}

/// A device that was given no seed, half a seed, or whose host knows no
/// device type must not knock at the fleet service: it says why it does not
/// enroll, and is otherwise the agent that reads the host's status and
/// signals.
#[test]
fn does_not_enroll_without_a_seed_or_a_device_type_and_still_reads_the_host() {
    // A complete seed names this listener as the fleet service: an agent
    // that enrolled against the rule would connect to it.
    let fleet_service = TcpListener::bind("127.0.0.1:0").expect("a listener");
    fleet_service.set_nonblocking(true).expect("non-blocking");
    let endpoint = format!(
        "https://127.0.0.1:{}\n",
        fleet_service.local_addr().expect("an address").port()
    );
    let seed = [
        ("endpoint", endpoint.as_str()),
        ("ca.crt", "-----BEGIN CERTIFICATE-----\n"),
        ("token", "a-token\n"),
    ];

    let cases = [
        (
            "no seed directory",
            None,
            &seed[..0],
            json!({"reason": "no-seed"}),
        ),
        (
            "an empty seed directory",
            Some("demo-a"),
            &seed[..0],
            json!({"reason": "no-seed"}),
        ),
        (
            "a seed without its token",
            Some("demo-a"),
            &seed[..2],
            json!({"reason": "incomplete-seed", "file": "token"}),
        ),
        (
            "a seed without its endpoint",
            Some("demo-a"),
            &seed[1..],
            json!({"reason": "incomplete-seed", "file": "endpoint"}),
        ),
        (
            "a host without a device type",
            None,
            &seed[..],
            json!({"reason": "device-type-unknown"}),
        ),
    ];
    for (index, (case, device_type, files, want)) in cases.into_iter().enumerate() {
        let device = Device::new();
        if let Some(name) = device_type {
            device.set_device_type(name);
        }
        // The first case has no directory at all, as on a machine that is
        // no device; a device's directory is there and may be empty.
        if index > 0 {
            device.write_seed(files);
        }
        let _state = device.device_state();
        let _host = device.host_agent();
        let mut qm = device.app_agent();

        let (_, logged) = event(&qm, "not-enrolled", Duration::from_secs(5))
            .unwrap_or_else(|| panic!("{case}: no not-enrolled in {:?}", qm.stderr()));
        for (field, value) in want.as_object().expect("an object") {
            assert_eq!(&logged[field], value, "{case}: {logged}");
        }

        let (_, status) = event(&qm, "host-status", Duration::from_secs(5))
            .unwrap_or_else(|| panic!("{case}: no host-status in {:?}", qm.stderr()));
        assert_eq!(status["did"], DID, "{case}");
        assert_eq!(status["device_type"], json!(device_type), "{case}");
        assert!(
            event(&qm, "signals", Duration::from_secs(5)).is_some(),
            "{case}: no signals in {:?}",
            qm.stderr()
        );

        // Long enough for a request that was on its way to arrive.
        thread::sleep(Duration::from_millis(500));
        if let Some(sockets) = network_sockets(qm.id()) {
            assert_eq!(sockets, "", "{case}: the app agent holds network sockets");
        }
        match fleet_service.accept() {
            Err(err) if err.kind() == ErrorKind::WouldBlock => {}
            other => panic!("{case}: the app agent connected to the seed's endpoint: {other:?}"),
        }
        assert!(
            !device.state_dir().join("device.key").exists(),
            "{case}: the app agent made a key"
        );
        assert!(qm.is_running(), "{case}: the app agent gave up");
        qm.signal(SIGTERM);
        assert_eq!(qm.exit_code(Duration::from_secs(2)), Some(0), "{case}");
    }
}

/// What keeps a device from enrolling may change while the agent runs: a
/// seed is copied late, or completed. The agent looks again every 10 s.
#[test]
fn looks_again_every_10_s_for_what_kept_it_from_enrolling() {
    let device = Device::new();
    device.set_device_type("demo-a");
    let _host = device.host_agent();
    let qm = device.app_agent();
    let (first, _) = event(&qm, "not-enrolled", Duration::from_secs(5))
        .unwrap_or_else(|| panic!("no not-enrolled in {:?}", qm.stderr()));

    device.write_seed(&[("endpoint", "https://127.0.0.1:9\n")]);
    let incomplete = |line: &str| line.contains("incomplete-seed");
    let again = qm
        .wait_stderr(Duration::from_secs(12), incomplete)
        .unwrap_or_else(|| panic!("the seed was not read again: {:?}", qm.stderr()));
    let waited = again.at.saturating_sub(first.at);
    assert!(
        waited >= Duration::from_secs(9) && waited <= Duration::from_secs(11),
        "looked again after {waited:?}"
    );
    // The reason is logged when it changes, not at every look.
    let said = |reason: &str| {
        qm.stderr()
            .iter()
            .filter(|line| line.text.contains("not-enrolled") && line.text.contains(reason))
            .count()
    };
    assert_eq!((said("no-seed"), said("incomplete-seed")), (1, 1));
}

/// An approval that names no broker leaves an enrolled device with nowhere
/// to connect. It says so, once, instead of waiting without a word.
#[test]
fn says_that_it_was_told_no_broker_and_keeps_running() {
    let fleet_service = TcpListener::bind("127.0.0.1:0").expect("a listener");
    fleet_service.set_nonblocking(true).expect("non-blocking");
    let endpoint = format!(
        "https://127.0.0.1:{}\n",
        fleet_service.local_addr().expect("an address").port()
    );
    let device = Device::new();
    device.set_device_type("demo-a");
    device.write_seed(&[
        ("endpoint", endpoint.as_str()),
        (
            "ca.crt",
            "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n",
        ),
        ("token", "a-token\n"),
    ]);
    // What an approval without a broker's address left: the key, the
    // certificate and the hash of the seed's token.
    let key = rcgen::KeyPair::generate_for(&rcgen::PKCS_ECDSA_P256_SHA256).expect("a key");
    let token_hash: String = ring::digest::digest(&ring::digest::SHA256, b"a-token")
        .as_ref()
        .iter()
        .map(|byte| format!("{byte:02x}"))
        .collect();
    std::fs::create_dir(device.state_dir()).expect("the state directory");
    for (name, content) in [
        ("device.key", key.serialize_pem()),
        ("device.crt", "a certificate\n".to_string()),
        ("ca.crt", "the CA certificates\n".to_string()),
        ("token.sha256", token_hash),
    ] {
        std::fs::write(device.state_dir().join(name), content).expect("a file of the state");
    }
    let _state = device.device_state();
    let _host = device.host_agent();
    let mut qm = device.app_agent();

    let (_, logged) = event(&qm, "broker-unknown", Duration::from_secs(5))
        .unwrap_or_else(|| panic!("no broker-unknown in {:?}", qm.stderr()));
    assert_eq!(logged["level"], "warn", "{logged}");
    assert_eq!(logged["did"], DID, "{logged}");

    // Long enough for a request that was on its way to arrive.
    thread::sleep(Duration::from_millis(500));
    if let Some(sockets) = network_sockets(qm.id()) {
        assert_eq!(sockets, "", "the app agent holds network sockets");
    }
    match fleet_service.accept() {
        Err(err) if err.kind() == ErrorKind::WouldBlock => {}
        other => panic!("the app agent connected to the seed's endpoint: {other:?}"),
    }
    let said = qm
        .stderr()
        .iter()
        .filter(|line| line.text.contains("broker-unknown"))
        .count();
    assert_eq!(said, 1, "{:?}", qm.stderr());
    assert!(qm.is_running(), "the app agent gave up");
    qm.signal(SIGTERM);
    assert_eq!(qm.exit_code(Duration::from_secs(2)), Some(0));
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
                let mut qm = device.app_agent();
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
