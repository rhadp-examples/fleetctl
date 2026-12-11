//! `device-state` run as a program: the service, `set` and `get`.

use std::os::unix::net::UnixListener;
use std::path::{Path, PathBuf};
use std::time::Duration;

use serde_json::{json, Value};
use testkit::{run, Finished, Program, SIGKILL, SIGTERM};

const DEVICE_STATE: &str = env!("CARGO_BIN_EXE_device-state");

/// A directory for one test's socket.
fn socket_dir() -> (tempfile::TempDir, PathBuf) {
    let dir = tempfile::Builder::new()
        .prefix("ds")
        .tempdir_in("/tmp")
        .expect("a temporary directory");
    let socket = dir.path().join("s.sock");
    (dir, socket)
}

/// Starts the service on `socket` and waits until it serves.
fn serve(socket: &Path) -> Program {
    let service = Program::start(
        DEVICE_STATE,
        [Path::new("serve"), Path::new("--socket"), socket],
        &[],
    );
    service
        .wait_stderr(Duration::from_secs(3), |l| l.contains("\"started\""))
        .expect("the service logs its start");
    service
}

fn call(socket: &Path, args: &[&str]) -> Finished {
    let mut all: Vec<&str> = args.to_vec();
    all.extend(["--socket", socket.to_str().expect("a path")]);
    run(DEVICE_STATE, all, &[], Duration::from_secs(6))
}

fn signals(finished: &Finished) -> Value {
    assert_eq!(finished.code, Some(0), "stderr: {}", finished.stderr);
    serde_json::from_str(&finished.stdout).expect("one JSON object on stdout")
}

#[test]
fn set_stores_every_pair_and_prints_every_signal() {
    let (_dir, socket) = socket_dir();
    let _service = serve(&socket);

    let first = call(
        &socket,
        &["set", "safe-to-update=true", "accessory=connected"],
    );
    assert_eq!(
        signals(&first),
        json!({"signals": {"accessory": "connected", "safe-to-update": "true"}})
    );
    let accessory = first.stdout.find("accessory").expect("accessory");
    let safe = first.stdout.find("safe-to-update").expect("safe-to-update");
    assert!(
        accessory < safe,
        "names not in ascending order: {}",
        first.stdout
    );
    assert_eq!(first.stdout.lines().count(), 1);

    let second = call(&socket, &["set", "safe-to-update=false"]);
    assert_eq!(
        signals(&second),
        json!({"signals": {"accessory": "connected", "safe-to-update": "false"}})
    );
}

#[test]
fn get_prints_every_signal() {
    let (_dir, socket) = socket_dir();
    let _service = serve(&socket);

    assert_eq!(signals(&call(&socket, &["get"])), json!({"signals": {}}));

    call(
        &socket,
        &["set", "safe-to-update=true", "accessory=connected"],
    );
    let last = call(&socket, &["set", "safe-to-update=false"]);
    let got = call(&socket, &["get"]);
    assert_eq!(got.code, Some(0));
    assert_eq!(got.stdout, last.stdout);

    let by_env = run(
        DEVICE_STATE,
        ["get"],
        &[("DEVICE_STATE_SOCKET", socket.to_str().expect("a path"))],
        Duration::from_secs(6),
    );
    assert_eq!(by_env.code, Some(0), "stderr: {}", by_env.stderr);
    assert_eq!(by_env.stdout, last.stdout);
}

#[test]
fn set_refuses_a_call_with_an_invalid_argument() {
    let (_dir, socket) = socket_dir();
    let _service = serve(&socket);
    call(&socket, &["set", "accessory=connected"]);

    let long_name = format!("a{}=1", "b".repeat(64));
    let long_value = format!("a={}", "v".repeat(257));
    let cases: [(&[&str], &str); 10] = [
        (&["novalue"], "novalue"),
        (&["=x"], "=x"),
        (&["Upper=1"], "Upper=1"),
        (&["1abc=1"], "1abc=1"),
        (&["a_b=1"], "a_b=1"),
        (&[long_name.as_str()], "abbb"),
        (&["a="], "a="),
        (&[long_value.as_str()], "a=vvv"),
        (&["a=line\nbreak"], "a=line"),
        (&["ok=1", "Bad=2"], "Bad=2"),
    ];
    for (args, at_fault) in cases {
        let mut all = vec!["set"];
        all.extend(args);
        let refused = call(&socket, &all);
        assert_eq!(
            refused.code,
            Some(2),
            "{args:?}: stderr: {}",
            refused.stderr
        );
        assert!(
            refused.stderr.contains(at_fault),
            "{args:?}: stderr does not name the argument: {}",
            refused.stderr
        );
        assert_eq!(refused.stdout, "", "{args:?}");
    }
    let none = call(&socket, &["set"]);
    assert_eq!(none.code, Some(2), "no pair: stderr: {}", none.stderr);
    assert_eq!(none.stdout, "");

    assert_eq!(
        signals(&call(&socket, &["get"])),
        json!({"signals": {"accessory": "connected"}})
    );
}

#[test]
fn reports_a_service_that_does_not_answer() {
    let (_dir, missing) = socket_dir();

    let (_dir2, abandoned) = socket_dir();
    drop(UnixListener::bind(&abandoned).expect("a socket file"));
    assert!(abandoned.exists());

    let (_dir3, mute) = socket_dir();
    let _listener = UnixListener::bind(&mute).expect("a listener that never answers");

    for (case, socket) in [
        ("no socket file", &missing),
        ("a socket file nobody listens on", &abandoned),
        ("a listener that never answers", &mute),
    ] {
        for args in [&["get"][..], &["set", "a=1"]] {
            let failed = call(socket, args);
            assert_eq!(failed.code, Some(1), "{case}, {args:?}: {}", failed.stderr);
            assert!(
                failed.took < Duration::from_secs(3),
                "{case}: took {:?}",
                failed.took
            );
            assert_eq!(
                failed.stderr,
                format!("device-state service unreachable at {}\n", socket.display()),
                "{case}, {args:?}"
            );
            assert_eq!(failed.stdout, "", "{case}, {args:?}");
        }
    }
}

#[test]
fn starts_again_on_a_left_over_socket_with_no_signals() {
    let (_dir, socket) = socket_dir();
    let killed = serve(&socket);
    call(&socket, &["set", "a=1"]);
    killed.signal(SIGKILL);
    drop(killed);
    assert!(socket.exists(), "the killed service's socket file is gone");

    let mut again = serve(&socket);
    assert_eq!(signals(&call(&socket, &["get"])), json!({"signals": {}}));

    again.signal(SIGTERM);
    assert_eq!(again.exit_code(Duration::from_secs(2)), Some(0));
    assert!(!socket.exists(), "the stopped service left its socket file");
}

#[test]
fn a_second_service_on_a_held_socket_is_refused() {
    let (_dir, socket) = socket_dir();
    let _first = serve(&socket);
    call(&socket, &["set", "a=1"]);

    let second = call(&socket, &["serve"]);
    assert_eq!(second.code, Some(1), "stderr: {}", second.stderr);
    assert!(second.took < Duration::from_secs(3));
    assert!(second.stderr.contains(socket.to_str().expect("a path")));
    assert_eq!(second.stderr.lines().count(), 1, "{}", second.stderr);

    assert_eq!(
        signals(&call(&socket, &["get"])),
        json!({"signals": {"a": "1"}})
    );
}

#[test]
fn set_refuses_to_go_above_256_signals() {
    let (_dir, socket) = socket_dir();
    let _service = serve(&socket);
    let pairs: Vec<String> = (0..255).map(|i| format!("s{i}=1")).collect();
    let mut fill = vec!["set"];
    fill.extend(pairs.iter().map(String::as_str));
    assert_eq!(call(&socket, &fill).code, Some(0));

    let full = signals(&call(&socket, &["set", "last=1"]));
    assert_eq!(full["signals"].as_object().expect("signals").len(), 256);
    assert_eq!(call(&socket, &["set", "s0=2"]).code, Some(0));
    let before = call(&socket, &["get"]).stdout;

    let refused = call(&socket, &["set", "s1=9", "more=1"]);
    assert_eq!(refused.code, Some(1), "stderr: {}", refused.stderr);
    assert!(
        refused.stderr.contains("too-many-signals"),
        "{}",
        refused.stderr
    );
    assert!(refused.stderr.contains("256"), "{}", refused.stderr);
    assert_eq!(refused.stdout, "");
    assert_eq!(call(&socket, &["get"]).stdout, before);
}
