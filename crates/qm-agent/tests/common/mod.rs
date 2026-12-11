//! What the QM agent's tests share: a device's host side in a directory.

#![allow(dead_code)]

use std::path::{Path, PathBuf};
use std::process::Command;
use std::time::Duration;

use serde_json::Value;
use testkit::{program, run, Line, Program};

pub const QM_AGENT: &str = env!("CARGO_BIN_EXE_qm-agent");
pub const DID: &str = "0123456789abcdef0123456789abcdef";

/// One test's directory: the shared socket, the device-state service's
/// socket and the machine-id file.
pub struct Device {
    dir: tempfile::TempDir,
}

impl Device {
    pub fn new() -> Device {
        let dir = tempfile::Builder::new()
            .prefix("qm")
            .tempdir_in("/tmp")
            .expect("a temporary directory");
        std::fs::write(dir.path().join("machine-id"), format!("{DID}\n")).expect("the machine id");
        Device { dir }
    }

    pub fn path(&self, name: &str) -> PathBuf {
        self.dir.path().join(name)
    }

    pub fn socket(&self) -> PathBuf {
        self.path("l.sock")
    }

    pub fn state_socket(&self) -> PathBuf {
        self.path("d.sock")
    }

    /// Starts the device-state service and waits until it serves.
    pub fn device_state(&self) -> Program {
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

    /// Sets signals with `device-state set`.
    pub fn set(&self, pairs: &[&str]) {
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

    /// Starts the host agent and waits until it listens.
    pub fn host_agent(&self) -> Program {
        let agent = Program::start(
            program("host-agent", "host-agent"),
            [
                Path::new("--socket"),
                &self.socket(),
                Path::new("--device-state-socket"),
                &self.state_socket(),
                Path::new("--machine-id-file"),
                &self.path("machine-id"),
            ],
            &[],
        );
        agent
            .wait_stderr(Duration::from_secs(10), |l| l.contains("\"started\""))
            .unwrap_or_else(|| panic!("the host agent did not start: {:?}", agent.stderr()));
        agent
    }

    /// Starts the QM agent with the shared socket's path.
    pub fn qm_agent(&self) -> Program {
        Program::start(QM_AGENT, [Path::new("--socket"), &self.socket()], &[])
    }
}

/// The first line of the program's stderr that is a JSON object with this
/// event, waiting at most `limit` from now, with the time it arrived.
pub fn event(program: &Program, name: &str, limit: Duration) -> Option<(Line, Value)> {
    let line = program.wait_stderr(limit, |l| {
        serde_json::from_str::<Value>(l).is_ok_and(|line| line["event"] == name)
    })?;
    let value = serde_json::from_str(&line.text).ok()?;
    Some((line, value))
}

/// The network sockets a process holds, as lsof lists them; `None` when lsof
/// is not installed.
pub fn network_sockets(pid: u32) -> Option<String> {
    let out = Command::new("lsof")
        .args(["-a", "-n", "-P", "-i", "-p", &pid.to_string()])
        .output()
        .ok()?;
    Some(String::from_utf8_lossy(&out.stdout).into_owned())
}
