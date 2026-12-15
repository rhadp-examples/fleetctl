//! tocker run as a program: ticker's engine under tocker's own name and
//! defaults. ticker's tests cover the engine itself.

use std::net::TcpListener;
use std::path::Path;
use std::time::Duration;

use proctest::{run, Program};

const TOCKER: &str = env!("CARGO_BIN_EXE_tocker");

#[test]
fn logs_under_its_own_name_and_answers_on_its_own_port_by_default() {
    // tocker's default address is a fixed port: on a machine where it is
    // taken, there is nothing to see.
    if TcpListener::bind("127.0.0.1:8081").is_err() {
        eprintln!("127.0.0.1:8081 is taken: tocker's default address is not checked");
        return;
    }
    let dir = tempfile::tempdir().expect("a temporary directory");
    let path = dir.path().join("config.toml");
    // No name and no address: tocker's defaults.
    std::fs::write(&path, "message = \"tock\"\ninterval_seconds = 1\n").expect("the config");
    let tocker = Program::start(TOCKER, [Path::new("--config"), &path], &[]);

    let started = tocker
        .wait_stderr(Duration::from_secs(2), |_| true)
        .expect("a line of its start");
    assert_eq!(
        started.text,
        "tocker dev: started, health check on 127.0.0.1:8081"
    );
    tocker
        .wait_stdout(Duration::from_secs(2), |line| line == "tocker: tock")
        .unwrap_or_else(|| panic!("no line of tocker: {:?}", tocker.stdout()));

    let check = run(
        TOCKER,
        [Path::new("health"), Path::new("--config"), &path],
        &[],
        Duration::from_secs(5),
    );
    assert_eq!(check.code, Some(0), "stderr: {}", check.stderr);
}

#[test]
fn reads_its_own_config_file_and_names_itself_in_its_errors() {
    let refused = run(TOCKER, ["--verbose"], &[], Duration::from_secs(5));
    assert_eq!(refused.code, Some(2));
    assert!(
        refused
            .stderr
            .starts_with("tocker: unexpected argument \"--verbose\"; usage: tocker"),
        "{}",
        refused.stderr
    );

    // Without --config: /etc/tocker/config.toml, which this machine lacks.
    if !Path::new("/etc/tocker/config.toml").exists() {
        let refused = run(TOCKER, Vec::<&str>::new(), &[], Duration::from_secs(5));
        assert_eq!(refused.code, Some(2));
        assert!(
            refused
                .stderr
                .starts_with("tocker: /etc/tocker/config.toml: "),
            "{}",
            refused.stderr
        );
    }
}
