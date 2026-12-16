//! A device in a directory of one test: the socket shared with QM, the
//! device-state service's socket, the machine-id file, the device-type file,
//! the host-metrics file, the stand-ins for the host's `bootc`, `systemctl` and `skopeo`, the host
//! agent's state directory, the file with the id of the host's boot, the seed and the app agent's state, QM's units
//! directory and the stand-ins for QM's `podman` and `systemctl`, with the
//! programs started on them.

use std::collections::BTreeSet;
use std::ffi::OsString;
use std::path::PathBuf;
use std::process::Command;
use std::sync::atomic::{AtomicU64, Ordering};
use std::time::Duration;

use serde_json::Value;

use crate::{program, run, Line, Program, StandIns};

/// The DID of every test device.
pub const DID: &str = "0123456789abcdef0123456789abcdef";

/// The image a new device's stand-in for `bootc` names as the booted one.
pub const BOOTED_IMAGE: &str = "ghcr.io/ns/os:2";

/// The digest of [`BOOTED_IMAGE`].
pub const BOOTED_DIGEST: &str =
    "sha256:2222222222222222222222222222222222222222222222222222222222222222";

/// The version of [`BOOTED_IMAGE`].
pub const BOOTED_VERSION: &str = "2.0";

/// The image a new device's stand-in for `bootc` names as the one to roll
/// back to.
pub const ROLLBACK_IMAGE: &str = "ghcr.io/ns/os:1";

/// The digest of [`ROLLBACK_IMAGE`].
pub const ROLLBACK_DIGEST: &str =
    "sha256:1111111111111111111111111111111111111111111111111111111111111111";

/// The version of [`ROLLBACK_IMAGE`].
pub const ROLLBACK_VERSION: &str = "1.0";

/// What `bootc status --json` prints for a slot that holds this image: the
/// part of it a device's programs read, among what else bootc prints there.
#[must_use]
pub fn bootc_slot(image: &str, digest: &str, version: &str) -> Value {
    serde_json::json!({
        "image": {
            "image": {"image": image, "transport": "registry"},
            "version": version,
            "timestamp": "2026-01-01T00:00:00Z",
            "imageDigest": digest,
            "architecture": "arm64",
        },
        "cachedUpdate": null,
        "incompatible": false,
        "pinned": false,
        "store": "ostreeContainer",
        "ostree": {"checksum": "0f", "deploySerial": 0},
    })
}

/// What `bootc status --json` prints for a host with these three slots, each
/// `Value::Null` or a [`bootc_slot`].
#[must_use]
pub fn bootc_status(booted: &Value, staged: &Value, rollback: &Value) -> Value {
    serde_json::json!({
        "apiVersion": "org.containers.bootc/v1",
        "kind": "BootcHost",
        "metadata": {"name": "host"},
        "spec": {"image": null, "bootOrder": "default"},
        "status": {
            "staged": staged,
            "booted": booted,
            "rollback": rollback,
            "rollbackQueued": false,
            "type": "bootcHost",
        },
    })
}

/// The repository of every OS image a test asks a device for.
pub const REPOSITORY: &str = "ghcr.io/ns/os";

/// A digest of 64 times one hexadecimal character.
#[must_use]
pub fn digest(of: char) -> String {
    format!("sha256:{}", of.to_string().repeat(64))
}

/// The image of [`REPOSITORY`] pinned by [`digest`].
#[must_use]
pub fn pinned(of: char) -> String {
    format!("{REPOSITORY}@{}", digest(of))
}

/// The calls of the host's stand-ins of `host` so far that begin with
/// `call`.
#[must_use]
pub fn calls(host: &Device, call: &str) -> Vec<String> {
    host.host_stand_ins()
        .calls()
        .into_iter()
        .filter(|made| made == call || made.starts_with(&format!("{call} ")))
        .collect()
}

/// A device whose image is of the device type `demo-a`, and whose `skopeo`
/// says the same of every image it is asked about.
#[must_use]
pub fn demo_a_device() -> Device {
    let host = Device::new();
    host.set_device_type("demo-a");
    let inspected = serde_json::json!({
        "Name": REPOSITORY,
        "Labels": {"containers.bootc": "1", "device.type": "demo-a"},
    });
    host.host_stand_ins()
        .answer("skopeo inspect", 0, &inspected.to_string());
    host
}

/// A shell script that prints `text` and exits 0: a stand-in for a program
/// whose answer a test chooses.
#[must_use]
pub fn printing(text: &str) -> String {
    format!("#!/bin/sh\ncat <<'END_OF_ANSWER'\n{text}\nEND_OF_ANSWER\n")
}

/// One test's device. Its directory is under `/tmp`, so that the socket
/// paths stay within a Unix socket's limit, and is removed with it.
pub struct Device {
    dir: tempfile::TempDir,
    stand_ins: StandIns,
    host_stand_ins: StandIns,
}

/// An id of a boot that no call returned before, in the form the kernel
/// gives its own.
fn new_boot_id() -> String {
    static NEXT: AtomicU64 = AtomicU64::new(1);
    let next = NEXT.fetch_add(1, Ordering::SeqCst);
    format!("00000000-0000-4000-8000-{next:012x}")
}

/// The programs of the host a device has stand-ins for.
const HOST_PROGRAMS: [&str; 3] = ["bootc", "systemctl", "skopeo"];

impl Default for Device {
    fn default() -> Self {
        Self::new()
    }
}

impl Device {
    /// A new directory with a machine-id file that holds [`DID`], a file
    /// with the id of the host's boot ([`Device::boot_id`]) and stand-ins for the host's `bootc`, `systemctl` and `skopeo`, which
    /// record their calls and answer from a table
    /// ([`Device::host_stand_ins`]): `bootc status` names [`BOOTED_IMAGE`]
    /// as booted, [`ROLLBACK_IMAGE`] as the rollback and no staged image,
    /// `systemctl is-active` calls QM active, and every other call exits 0
    /// and prints nothing. For the app agent it has an empty units directory
    /// and stand-ins for QM's `podman` and `systemctl` that succeed at
    /// everything.
    ///
    /// # Panics
    ///
    /// Panics when the directory or a file cannot be created.
    #[must_use]
    pub fn new() -> Device {
        let dir = tempfile::Builder::new()
            .prefix("dev")
            .tempdir_in("/tmp")
            .expect("a temporary directory");
        std::fs::write(dir.path().join("machine-id"), format!("{DID}\n")).expect("the machine id");
        std::fs::write(dir.path().join("boot-id"), format!("{}\n", new_boot_id()))
            .expect("the boot id");
        let stand_ins = StandIns::new(&dir.path().join("qm"));
        std::fs::create_dir(dir.path().join("units")).expect("the units directory");
        let host_stand_ins = StandIns::of(&dir.path().join("host"), &HOST_PROGRAMS);
        let booted = bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION);
        let rollback = bootc_slot(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION);
        host_stand_ins.answer(
            "bootc status",
            0,
            &bootc_status(&booted, &Value::Null, &rollback).to_string(),
        );
        Device {
            dir,
            stand_ins,
            host_stand_ins,
        }
    }

    /// The stand-in for the host's `bootc`.
    #[must_use]
    pub fn bootc(&self) -> PathBuf {
        self.host_stand_ins.program("bootc")
    }

    /// The stand-in for the host's `systemctl`.
    #[must_use]
    pub fn systemctl(&self) -> PathBuf {
        self.host_stand_ins.program("systemctl")
    }

    /// The stand-in for the host's `skopeo`.
    #[must_use]
    pub fn skopeo(&self) -> PathBuf {
        self.host_stand_ins.program("skopeo")
    }

    /// The stand-ins for the `bootc`, `systemctl` and `skopeo` the host
    /// agent runs: their record and their table. A program that
    /// [`Device::set_bootc`] or [`Device::set_systemctl`] replaced with a
    /// script is no longer one of them.
    #[must_use]
    pub fn host_stand_ins(&self) -> &StandIns {
        &self.host_stand_ins
    }

    /// The directory the host agent keeps its state in, which it makes
    /// itself when it first writes there.
    #[must_use]
    pub fn host_state_dir(&self) -> PathBuf {
        self.path("host-state")
    }

    /// The file the host agent writes the credential of a stage into, as
    /// `/run/ostree/auth.json` on a device; the agent makes its directory.
    #[must_use]
    pub fn auth_file(&self) -> PathBuf {
        self.path("ostree/auth.json")
    }

    /// The file that holds the id of the host's boot, as the kernel's
    /// `/proc/sys/kernel/random/boot_id` does on a device.
    #[must_use]
    pub fn boot_id_file(&self) -> PathBuf {
        self.path("boot-id")
    }

    /// The id of the host's boot: the one line of [`Device::boot_id_file`].
    ///
    /// # Panics
    ///
    /// Panics when the file cannot be read.
    #[must_use]
    pub fn boot_id(&self) -> String {
        std::fs::read_to_string(self.boot_id_file())
            .expect("the boot id")
            .trim_end()
            .to_string()
    }

    /// What a reboot does to the id of the host's boot: it is another one
    /// from now on. The programs of the device are the test's to stop and
    /// to start again, and so is what its `bootc` names as booted.
    ///
    /// # Panics
    ///
    /// Panics when the file cannot be written.
    pub fn reboot(&self) {
        std::fs::write(self.boot_id_file(), format!("{}\n", new_boot_id())).expect("the boot id");
    }

    /// Makes `script` the whole stand-in for `bootc`, which then records
    /// nothing and reads no table: what the host agent runs with
    /// `status --json`.
    ///
    /// # Panics
    ///
    /// Panics when the script cannot be written.
    pub fn set_bootc(&self, script: &str) {
        self.write_script(&self.bootc(), script);
    }

    /// Makes `script` the whole stand-in for `systemctl`, which then records
    /// nothing and reads no table: what the host agent runs with
    /// `is-active qm.service`.
    ///
    /// # Panics
    ///
    /// Panics when the script cannot be written.
    pub fn set_systemctl(&self, script: &str) {
        self.write_script(&self.systemctl(), script);
    }

    /// Writes a script that can be run, and replaces the one at `path` in
    /// one step: a host agent that runs it meanwhile runs the old one or the
    /// new one, never half of either.
    fn write_script(&self, path: &std::path::Path, script: &str) {
        use std::os::unix::fs::PermissionsExt;
        let new = self.dir.path().join(".script");
        std::fs::write(&new, script).expect("a script");
        std::fs::set_permissions(&new, std::fs::Permissions::from_mode(0o755))
            .expect("a script that can be run");
        std::fs::rename(&new, path).expect("the script in its place");
    }

    /// The path of a file in the device's directory.
    #[must_use]
    pub fn path(&self, name: &str) -> PathBuf {
        self.dir.path().join(name)
    }

    /// The socket shared between the host agent and the app agent.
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

    /// The file that says whether the image was built with host metrics,
    /// which a new device does not have.
    #[must_use]
    pub fn host_metrics_file(&self) -> PathBuf {
        self.path("host-metrics")
    }

    /// Writes the file that says whether the image was built with host
    /// metrics as an image holds it: `on` or `off` on one line.
    ///
    /// # Panics
    ///
    /// Panics when the file cannot be written.
    pub fn set_host_metrics(&self, value: &str) {
        std::fs::write(self.host_metrics_file(), format!("{value}\n")).expect("the host metrics");
    }

    /// The file that says whether the image has QM, which a new device does
    /// not have: it has QM.
    #[must_use]
    pub fn qm_file(&self) -> PathBuf {
        self.path("qm-file")
    }

    /// Writes the file that says whether the image has QM as an image holds
    /// it: `on` or `off` on one line.
    ///
    /// # Panics
    ///
    /// Panics when the file cannot be written.
    pub fn set_qm(&self, value: &str) {
        std::fs::write(self.qm_file(), format!("{value}\n")).expect("the QM file");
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

    /// The directory the app agent keeps its key and certificate in, which it
    /// makes itself.
    #[must_use]
    pub fn state_dir(&self) -> PathBuf {
        self.path("state")
    }

    /// The directory the app agent looks at the archives of the recording of
    /// metrics in, in place of the one of QM's Performance Co-Pilot, so that
    /// no test reads or deletes the machine's own. The device does not have
    /// it before a test makes it.
    #[must_use]
    pub fn archive_dir(&self) -> PathBuf {
        self.path("archives")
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

    /// The host agent's arguments for this device: its five paths, the
    /// three stand-ins, its state directory and the file with the id of
    /// the host's boot, so that no test runs the machine's programs, reads
    /// the machine's boot id or host-metrics file, or writes outside the
    /// device's directory.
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
            "--host-metrics-file".into(),
            self.host_metrics_file().into(),
            "--qm-file".into(),
            self.qm_file().into(),
            "--bootc".into(),
            self.bootc().into(),
            "--systemctl".into(),
            self.systemctl().into(),
            "--skopeo".into(),
            self.skopeo().into(),
            "--state-dir".into(),
            self.host_state_dir().into(),
            "--boot-id-file".into(),
            self.boot_id_file().into(),
            "--auth-file".into(),
            self.auth_file().into(),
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

    /// QM's units directory, which is empty on a new device.
    #[must_use]
    pub fn units_dir(&self) -> PathBuf {
        self.path("units")
    }

    /// The app agent's runtime directory, which the agent makes.
    #[must_use]
    pub fn runtime_dir(&self) -> PathBuf {
        self.path("run")
    }

    /// The stand-ins for the `podman` and `systemctl` the app agent runs.
    #[must_use]
    pub fn stand_ins(&self) -> &StandIns {
        &self.stand_ins
    }

    /// The `PATH` of a app agent on this device: the stand-ins for `podman`
    /// and `systemctl` before everything else, so that no test runs the
    /// machine's own.
    #[must_use]
    pub fn app_agent_path(&self) -> String {
        self.stand_ins.path_variable()
    }

    /// The app agent's arguments for this device: the shared socket, the
    /// seed, its state, QM's units directory and the directory of the
    /// recording's archives, so that no test reads or writes outside the
    /// device's directory.
    #[must_use]
    pub fn app_agent_args(&self) -> Vec<OsString> {
        vec![
            "--socket".into(),
            self.socket().into(),
            "--seed-dir".into(),
            self.seed_dir().into(),
            "--state-dir".into(),
            self.state_dir().into(),
            "--units-dir".into(),
            self.units_dir().into(),
            "--runtime-dir".into(),
            self.runtime_dir().into(),
            "--metrics-dir".into(),
            self.archive_dir().into(),
        ]
    }

    /// Starts the app agent on this device's paths, with the device's
    /// stand-ins first on its `PATH`.
    #[must_use]
    pub fn app_agent(&self) -> Program {
        Program::start(
            program("app-agent", "app-agent"),
            self.app_agent_args(),
            &[("PATH", &self.app_agent_path())],
        )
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
