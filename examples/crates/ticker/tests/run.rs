//! ticker run as a program: its lines, its start, its health check, its
//! refusals and its end.

use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::thread;
use std::time::Duration;

use proctest::{free_port, run, Program, SIGHUP, SIGINT, SIGTERM};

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

fn health(path: &Path) -> proctest::Finished {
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

/// The config of the app `ticker` that says `message` every second, with its
/// health check on `port`.
fn saying(message: &str, port: u16) -> String {
    format!(
        "name = \"ticker\"\nmessage = \"{message}\"\ninterval_seconds = 1\nhealth_listen = \"127.0.0.1:{port}\"\n"
    )
}

/// Replaces the config file in one step, as the app agent does.
fn rewrite(path: &Path, text: &str) {
    let new = path.with_extension("new");
    std::fs::write(&new, text).expect("the new config file");
    std::fs::rename(&new, path).expect("the config file in its place");
}

#[test]
fn reads_its_config_again_on_sighup_and_goes_on_as_the_same_process() {
    let (port, other_port) = (free_port(), free_port());
    let (_dir, path) = config(&saying("a", port));
    let mut ticker = start(&path);
    ticker
        .wait_stdout(Duration::from_secs(2), |line| line == "ticker: a")
        .expect("a first line");
    let id = ticker.id();

    // A new name, message and interval, and an address the health check
    // does not move to.
    rewrite(
        &path,
        &format!(
            "name = \"tocker\"\nmessage = \"b\"\ninterval_seconds = 2\nhealth_listen = \"127.0.0.1:{other_port}\"\n"
        ),
    );
    let signalled = ticker.elapsed();
    ticker.signal(SIGHUP);

    let first = ticker
        .wait_stdout(Duration::from_secs(2), |line| line == "tocker: b")
        .unwrap_or_else(|| panic!("no line with the new message: {:?}", ticker.stdout()));
    // Within one interval of the config it had.
    assert!(
        first.at - signalled <= Duration::from_millis(1200),
        "the new message came {:?} after the signal",
        first.at - signalled
    );
    thread::sleep(Duration::from_millis(4500));
    let after: Vec<_> = ticker
        .stdout()
        .into_iter()
        .filter(|line| line.at >= first.at)
        .collect();
    for line in &after {
        assert_eq!(line.text, "tocker: b");
    }
    assert!(
        (3..=4).contains(&after.len()),
        "{} lines in 4.5 s at one every 2 s",
        after.len()
    );

    assert!(ticker.is_running(), "ticker ended");
    assert_eq!(ticker.id(), id);
    let (status, _) = get_healthz(port);
    assert!(status.starts_with("HTTP/1.1 200"), "status line {status:?}");
    assert!(
        refuses_connections(other_port),
        "the health check moved to the new address"
    );
}

#[test]
fn keeps_the_config_it_has_when_the_one_it_is_told_to_read_cannot_be_used() {
    let port = free_port();
    let (_dir, path) = config(&saying("a", port));
    let mut ticker = start(&path);
    ticker
        .wait_stdout(Duration::from_secs(2), |line| line == "ticker: a")
        .expect("a first line");

    rewrite(
        &path,
        &format!(
            "name = \"ticker\"\nmessage = \"b\"\ninterval_seconds = 0\nhealth_listen = \"127.0.0.1:{port}\"\n"
        ),
    );
    ticker.signal(SIGHUP);

    let file = path.to_str().expect("a path");
    let refused = ticker
        .wait_stderr(Duration::from_secs(2), |line| line.contains(file))
        .unwrap_or_else(|| panic!("no refusal on stderr; stdout: {:?}", ticker.stdout()));
    assert!(refused.text.contains(file), "{}", refused.text);
    assert!(
        refused.text.contains("interval_seconds"),
        "{}",
        refused.text
    );

    thread::sleep(Duration::from_millis(2500));
    assert!(ticker.is_running(), "ticker ended");
    // The line of its start, and the one of the refusal.
    assert_eq!(ticker.stderr().len(), 2, "{:?}", ticker.stderr());
    let lines = ticker.stdout();
    for line in &lines {
        assert_eq!(line.text, "ticker: a");
    }
    let since: Vec<_> = lines.iter().filter(|line| line.at > refused.at).collect();
    assert!(
        (2..=3).contains(&since.len()),
        "{} lines in 2.5 s after the signal at one per second",
        since.len()
    );
    let (status, _) = get_healthz(port);
    assert!(status.starts_with("HTTP/1.1 200"), "status line {status:?}");
}

#[test]
fn says_on_stderr_which_version_started_and_where_it_answers() {
    let port = free_port();
    let (_dir, path) = config(&hello(port));
    let ticker = start(&path);
    let started = ticker
        .wait_stderr(Duration::from_secs(2), |_| true)
        .expect("a line of its start");
    // A test build is not built with EXAMPLE_VERSION.
    assert_eq!(
        started.text,
        format!("ticker dev: started, health check on 127.0.0.1:{port}")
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
