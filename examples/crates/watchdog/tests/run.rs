//! watchdog run as a program: its lines as QM's unit starts and stops, its
//! health check and its end.

use std::path::{Path, PathBuf};
use std::time::Duration;

use proctest::{free_port, run, Program, SIGTERM};

const WATCHDOG: &str = env!("CARGO_BIN_EXE_watchdog");

/// A cgroup tree with QM's unit below a slice, whether it has processes or
/// not, and a config that watches it every second with the health check on
/// `port`.
struct Host {
    dir: tempfile::TempDir,
    config: PathBuf,
}

impl Host {
    fn new(port: u16) -> Self {
        let dir = tempfile::tempdir().expect("a temporary directory");
        let config = dir.path().join("config.toml");
        let root = dir.path().join("cgroup");
        std::fs::create_dir_all(root.join("system.slice")).expect("a slice");
        std::fs::write(
            &config,
            format!(
                "cgroup_root = \"{}\"\ninterval_seconds = 1\nhealth_listen = \"127.0.0.1:{port}\"\n",
                root.display()
            ),
        )
        .expect("the config");
        Host { dir, config }
    }

    fn qm(&self, populated: bool) {
        let unit = self.dir.path().join("cgroup/system.slice/qm.service");
        std::fs::create_dir_all(&unit).expect("QM's cgroup");
        let events = format!("populated {}\nfrozen 0\n", u8::from(populated));
        std::fs::write(unit.join("cgroup.events"), events).expect("cgroup.events");
    }
}

#[test]
fn says_once_per_interval_whether_qm_runs() {
    let host = Host::new(free_port());
    let watchdog = Program::start(WATCHDOG, [Path::new("--config"), &host.config], &[]);
    watchdog
        .wait_stdout(Duration::from_secs(2), |line| {
            line == "watchdog dev: qm.service has no cgroup: it has not run since boot"
        })
        .unwrap_or_else(|| panic!("no line of a missing QM: {:?}", watchdog.stdout()));

    host.qm(true);
    watchdog
        .wait_stdout(Duration::from_secs(3), |line| {
            line == "watchdog dev: qm.service is running"
        })
        .unwrap_or_else(|| panic!("no line of a running QM: {:?}", watchdog.stdout()));

    host.qm(false);
    watchdog
        .wait_stdout(Duration::from_secs(3), |line| {
            line == "watchdog dev: qm.service is not running"
        })
        .unwrap_or_else(|| panic!("no line of a stopped QM: {:?}", watchdog.stdout()));
}

#[test]
fn answers_its_health_check_and_ends_on_sigterm() {
    let port = free_port();
    let host = Host::new(port);
    let mut watchdog = Program::start(WATCHDOG, [Path::new("--config"), &host.config], &[]);
    watchdog
        .wait_stderr(Duration::from_secs(2), |line| {
            line.starts_with("watchdog dev: started, watching qm.service below ")
        })
        .unwrap_or_else(|| panic!("no line of its start: {:?}", watchdog.stderr()));

    let check = run(
        WATCHDOG,
        [Path::new("health"), Path::new("--config"), &host.config],
        &[],
        Duration::from_secs(5),
    );
    assert_eq!(check.code, Some(0), "stderr: {}", check.stderr);

    watchdog.signal(SIGTERM);
    assert_eq!(watchdog.exit_code(Duration::from_secs(3)), Some(0));
    let check = run(
        WATCHDOG,
        [Path::new("health"), Path::new("--config"), &host.config],
        &[],
        Duration::from_secs(5),
    );
    assert_eq!(check.code, Some(1), "a health check after the end");
    assert!(
        check.stderr.contains(&format!("127.0.0.1:{port}")),
        "{}",
        check.stderr
    );
}

#[test]
fn refuses_a_config_it_cannot_use() {
    let dir = tempfile::tempdir().expect("a temporary directory");
    let path = dir.path().join("config.toml");
    std::fs::write(&path, "interval_seconds = 0\n").expect("the config");
    let refused = run(
        WATCHDOG,
        [Path::new("--config"), &path],
        &[],
        Duration::from_secs(5),
    );
    assert_eq!(refused.code, Some(2), "stderr: {}", refused.stderr);
    assert!(
        refused.stderr.contains("interval_seconds"),
        "{}",
        refused.stderr
    );
    assert_eq!(refused.stdout, "");
}
