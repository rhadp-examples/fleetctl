//! ticker run as a program: its lines, its health check, its refusals and
//! its end.

use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::thread;
use std::time::Duration;

use testkit::{free_port, run, Program, SIGINT, SIGTERM};

const TICKER: &str = env!("CARGO_BIN_EXE_ticker");

/// A directory with a config file of the given text.
fn config(text: &str) -> (tempfile::TempDir, PathBuf) {
    let dir = tempfile::tempdir().expect("a temporary directory");
    let path = dir.path().join("config.toml");
    std::fs::write(&path, text).expect("the config file");
    (dir, path)
}

/// The config of the app `ticker-extra` that says hello every second, with
/// its health check on `port`.
fn hello(port: u16) -> String {
    format!(
        "name = \"ticker-extra\"\nmessage = \"hello\"\ninterval_seconds = 1\nhealth_listen = \"127.0.0.1:{port}\"\n"
    )
}

fn start(path: &Path) -> Program {
    Program::start(TICKER, [Path::new("--config"), path], &[])
}

fn health(path: &Path) -> testkit::Finished {
    run(
        TICKER,
        [Path::new("health"), Path::new("--config"), path],
        &[],
        Duration::from_secs(5),
    )
}

/// The status line and the body of `GET /healthz` on `port`.
fn get_healthz(port: u16) -> (String, String) {
    let mut stream = TcpStream::connect(("127.0.0.1", port)).expect("ticker listens");
    stream
        .set_read_timeout(Some(Duration::from_secs(2)))
        .expect("a read timeout");
    stream
        .write_all(b"GET /healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n")
        .expect("the request is sent");
    let mut answer = String::new();
    stream.read_to_string(&mut answer).expect("an answer");
    let (head, body) = answer.split_once("\r\n\r\n").expect("a head and a body");
    let status = head.lines().next().unwrap_or_default().to_string();
    (status, body.to_string())
}

fn refuses_connections(port: u16) -> bool {
    TcpStream::connect(("127.0.0.1", port)).is_err()
}

#[test]
fn logs_its_line_at_start_and_once_per_interval() {
    let (_dir, path) = config(&hello(free_port()));
    let ticker = start(&path);
    thread::sleep(Duration::from_millis(3500));
    let lines = ticker.stdout();
    assert!(!lines.is_empty(), "no line after 3.5 s");
    assert!(
        lines[0].at < Duration::from_secs(1),
        "the first line came after {:?}",
        lines[0].at
    );
    for line in &lines {
        assert_eq!(line.text, "ticker-extra: hello");
    }
    assert!(
        (3..=5).contains(&lines.len()),
        "{} lines in 3.5 s at one per second",
        lines.len()
    );
}

#[test]
fn answers_its_health_check_while_it_runs() {
    let port = free_port();
    let (_dir, path) = config(&hello(port));
    let ticker = start(&path);
    ticker
        .wait_stdout(Duration::from_secs(2), |_| true)
        .expect("a first line");

    let (status, body) = get_healthz(port);
    assert!(status.starts_with("HTTP/1.1 200"), "status line {status:?}");
    let body: serde_json::Value = serde_json::from_str(&body).expect("a JSON body");
    assert_eq!(
        body,
        serde_json::json!({"name": "ticker-extra", "status": "ok"})
    );

    let check = health(&path);
    assert_eq!(check.code, Some(0), "stderr: {}", check.stderr);
    assert!(check.took < Duration::from_secs(2));
    assert_eq!(check.stdout, "");
}

#[test]
fn health_reports_a_workload_that_does_not_answer() {
    // Nothing listens.
    let silent = free_port();
    // A listener that accepts and never answers.
    let mute = TcpListener::bind("127.0.0.1:0").expect("a listener");
    // A listener that answers 500.
    let broken = TcpListener::bind("127.0.0.1:0").expect("a listener");
    let broken_port = broken.local_addr().expect("an address").port();
    thread::spawn(move || {
        for mut stream in broken.incoming().flatten() {
            let mut request = [0u8; 512];
            let _ = stream.read(&mut request);
            let _ = stream.write_all(
                b"HTTP/1.1 500 Internal Server Error\r\nContent-Length: 0\r\nConnection: close\r\n\r\n",
            );
        }
    });

    let ports = [
        ("no process on the port", silent),
        (
            "a listener that never answers",
            mute.local_addr().expect("an address").port(),
        ),
        ("a listener that answers 500", broken_port),
    ];
    for (case, port) in ports {
        let (_dir, path) = config(&hello(port));
        let check = health(&path);
        assert_eq!(check.code, Some(1), "{case}: stderr: {}", check.stderr);
        assert!(
            check.took < Duration::from_secs(3),
            "{case}: took {:?}",
            check.took
        );
        let address = format!("127.0.0.1:{port}");
        assert!(
            check.stderr.contains(&address),
            "{case}: stderr does not name {address}: {}",
            check.stderr
        );
        assert_eq!(check.stderr.lines().count(), 1, "{case}: {}", check.stderr);
        assert_eq!(check.stdout, "", "{case}");
    }
}

#[test]
fn refuses_a_config_it_cannot_use() {
    let port = free_port();
    let listen = format!("health_listen = \"127.0.0.1:{port}\"\n");
    let cases = [
        ("not toml", "not toml [".to_string(), None),
        (
            "an unknown key",
            format!("message = \"hi\"\ncolour = \"red\"\n{listen}"),
            Some("colour"),
        ),
        ("no message", listen.clone(), Some("message")),
        (
            "an empty message",
            format!("message = \"\"\n{listen}"),
            Some("message"),
        ),
        (
            "an interval of 0",
            format!("message = \"hi\"\ninterval_seconds = 0\n{listen}"),
            Some("interval_seconds"),
        ),
        (
            "an interval of 3601",
            format!("message = \"hi\"\ninterval_seconds = 3601\n{listen}"),
            Some("interval_seconds"),
        ),
    ];
    for (case, text, key) in cases {
        let (_dir, path) = config(&text);
        let refused = run(
            TICKER,
            [Path::new("--config"), &path],
            &[],
            Duration::from_secs(5),
        );
        assert_eq!(refused.code, Some(2), "{case}: stderr: {}", refused.stderr);
        assert_eq!(refused.stdout, "", "{case}");
        assert_eq!(
            refused.stderr.lines().count(),
            1,
            "{case}: {}",
            refused.stderr
        );
        let file = path.to_str().expect("a path");
        assert!(refused.stderr.contains(file), "{case}: {}", refused.stderr);
        if let Some(key) = key {
            assert!(refused.stderr.contains(key), "{case}: {}", refused.stderr);
        }
        assert!(refuses_connections(port), "{case}: something listens");
    }

    let dir = tempfile::tempdir().expect("a temporary directory");
    let missing = dir.path().join("none.toml");
    let refused = run(
        TICKER,
        [Path::new("--config"), &missing],
        &[],
        Duration::from_secs(5),
    );
    assert_eq!(refused.code, Some(2), "a missing file: {}", refused.stderr);
    assert_eq!(refused.stdout, "");
    assert!(refused.stderr.contains(missing.to_str().expect("a path")));
}

#[test]
fn refuses_to_start_when_the_health_address_is_taken() {
    let taken = TcpListener::bind("127.0.0.1:0").expect("a listener");
    let port = taken.local_addr().expect("an address").port();
    let (_dir, path) = config(&hello(port));
    let refused = run(
        TICKER,
        [Path::new("--config"), &path],
        &[],
        Duration::from_secs(5),
    );
    assert_eq!(refused.code, Some(1), "stderr: {}", refused.stderr);
    assert!(refused.took < Duration::from_secs(2));
    assert!(refused.stderr.contains(&format!("127.0.0.1:{port}")));
    assert_eq!(refused.stderr.lines().count(), 1, "{}", refused.stderr);
    assert_eq!(refused.stdout, "");
}

#[test]
fn ends_on_a_signal() {
    for signal in [SIGTERM, SIGINT] {
        let port = free_port();
        let (_dir, path) = config(&hello(port));
        let mut ticker = start(&path);
        ticker
            .wait_stdout(Duration::from_secs(2), |_| true)
            .expect("a first line");
        ticker.signal(signal);
        assert_eq!(
            ticker.exit_code(Duration::from_secs(2)),
            Some(0),
            "signal {signal}"
        );
        assert!(
            refuses_connections(port),
            "signal {signal}: still listening"
        );
    }
}
