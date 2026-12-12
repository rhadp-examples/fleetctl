//! A device in a directory of one test: the socket shared with QM, the
//! device-state service's socket, the machine-id file, the device-type file,
//! the seed and the QM agent's state, with the programs started on them.

use std::collections::BTreeSet;
use std::ffi::OsString;
use std::path::PathBuf;
use std::process::Command;
use std::time::Duration;

use serde_json::Value;

use crate::{program, run, Line, Program};

/// The DID of every test device.
pub const DID: &str = "0123456789abcdef0123456789abcdef";

/// One test's device. Its directory is under `/tmp`, so that the socket
/// paths stay within a Unix socket's limit, and is removed with it.
pub struct Device {
    dir: tempfile::TempDir,
}

impl Default for Device {
    fn default() -> Self {
        Self::new()
    }
}

impl Device {
    /// A new directory with a machine-id file that holds [`DID`].
    ///
    /// # Panics
    ///
    /// Panics when the directory or the file cannot be created.
    #[must_use]
    pub fn new() -> Device {
        let dir = tempfile::Builder::new()
            .prefix("dev")
            .tempdir_in("/tmp")
            .expect("a temporary directory");
        std::fs::write(dir.path().join("machine-id"), format!("{DID}\n")).expect("the machine id");
        Device { dir }
    }

    /// The path of a file in the device's directory.
    #[must_use]
    pub fn path(&self, name: &str) -> PathBuf {
        self.dir.path().join(name)
    }

    /// The socket shared between the host agent and the QM agent.
    #[must_use]
    pub fn socket(&self) -> PathBuf {
        self.path("l.sock")
    }

    /// The device-state service's socket.
    #[must_use]
    pub fn state_socket(&self) -> PathBuf {
        self.path("d.sock")
    }

    /// The machine-id file.
    #[must_use]
    pub fn machine_id(&self) -> PathBuf {
        self.path("machine-id")
    }

    /// The device-type file, which a new device does not have.
    #[must_use]
    pub fn device_type_file(&self) -> PathBuf {
        self.path("device-type")
    }

    /// Writes the device-type file as an image of the device type `name`
    /// holds it: the name on one line.
    ///
    /// # Panics
    ///
    /// Panics when the file cannot be written.
    pub fn set_device_type(&self, name: &str) {
        std::fs::write(self.device_type_file(), format!("{name}\n")).expect("the device type");
    }

    /// The directory of the seed, which a new device does not have.
    #[must_use]
    pub fn seed_dir(&self) -> PathBuf {
        self.path("seed")
    }

    /// Writes files of the seed, each a name and its content, making the
    /// seed's directory first.
    ///
    /// # Panics
    ///
    /// Panics when the directory or a file cannot be written.
    pub fn write_seed(&self, files: &[(&str, &str)]) {
        std::fs::create_dir_all(self.seed_dir()).expect("the seed's directory");
        for (name, content) in files {
            std::fs::write(self.seed_dir().join(name), content).expect("a file of the seed");
        }
    }

    /// The directory the QM agent keeps its key and certificate in, which it
    /// makes itself.
    #[must_use]
    pub fn state_dir(&self) -> PathBuf {
        self.path("state")
    }

    /// The names of the files in the device's directory.
    ///
    /// # Panics
    ///
    /// Panics when the directory cannot be read.
    #[must_use]
    pub fn files(&self) -> BTreeSet<String> {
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

    /// Starts the device-state service and waits until it serves.
    ///
    /// # Panics
    ///
    /// Panics when the service does not log its start within 3 s.
    #[must_use]
    pub fn device_state(&self) -> Program {
        let service = Program::start(
            program("device-state", "device-state"),
            [
                OsString::from("serve"),
                "--socket".into(),
                self.state_socket().into(),
            ],
            &[],
        );
        service
            .wait_stderr(Duration::from_secs(3), |l| l.contains("\"started\""))
            .expect("the device-state service logs its start");
        service
    }

    /// Sets signals with `device-state set`.
    ///
    /// # Panics
    ///
    /// Panics when the command does not exit 0.
    pub fn set(&self, pairs: &[&str]) {
        let mut args: Vec<OsString> = vec!["set".into()];
        args.extend(pairs.iter().map(OsString::from));
        args.extend(["--socket".into(), self.state_socket().into()]);
        let set = run(
            program("device-state", "device-state"),
            args,
            &[],
            Duration::from_secs(5),
        );
        assert_eq!(set.code, Some(0), "device-state set: {}", set.stderr);
    }

    /// The host agent's arguments for this device: its four paths.
    #[must_use]
    pub fn host_agent_args(&self) -> Vec<OsString> {
        vec![
            "--socket".into(),
            self.socket().into(),
            "--device-state-socket".into(),
            self.state_socket().into(),
            "--machine-id-file".into(),
            self.machine_id().into(),
            "--device-type-file".into(),
            self.device_type_file().into(),
        ]
    }

    /// Starts the host agent and waits until it listens.
    ///
    /// # Panics
    ///
    /// Panics when the agent does not log its start within 10 s.
    #[must_use]
    pub fn host_agent(&self) -> Program {
        let agent = Program::start(
            program("host-agent", "host-agent"),
            self.host_agent_args(),
            &[],
        );
        wait_started(&agent);
        agent
    }

    /// The QM agent's arguments for this device: the shared socket, the seed
    /// and its state, so that no test reads or writes outside the device's
    /// directory.
    #[must_use]
    pub fn qm_agent_args(&self) -> Vec<OsString> {
        vec![
            "--socket".into(),
            self.socket().into(),
            "--seed-dir".into(),
            self.seed_dir().into(),
            "--state-dir".into(),
            self.state_dir().into(),
        ]
    }

    /// Starts the QM agent on this device's paths.
    #[must_use]
    pub fn qm_agent(&self) -> Program {
        Program::start(program("qm-agent", "qm-agent"), self.qm_agent_args(), &[])
    }
}

/// Waits until a host agent has logged its start.
///
/// # Panics
///
/// Panics when it has not within 10 s.
pub fn wait_started(agent: &Program) {
    assert!(
        event(agent, "started", Duration::from_secs(10)).is_some(),
        "the host agent did not start: {:?}",
        agent.stderr()
    );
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
#[must_use]
pub fn network_sockets(pid: u32) -> Option<String> {
    let out = Command::new("lsof")
        .args(["-a", "-n", "-P", "-i", "-p", &pid.to_string()])
        .output()
        .ok()?;
    Some(String::from_utf8_lossy(&out.stdout).into_owned())
}
