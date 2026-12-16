//! `host-agent`, the OTA agent on the host.
//!
//! ```text
//! host-agent [--socket <path>] [--device-state-socket <path>] [--machine-id-file <path>]
//!            [--device-type-file <path>] [--host-metrics-file <path>] [--qm-file <path>]
//!            [--bootc <program>] [--systemctl <program>]
//!            [--skopeo <program>] [--state-dir <path>] [--boot-id-file <path>]
//!            [--pull-retry-seconds <n>] [--post-boot-timeout-seconds <n>]
//!            [--auth-file <path>]
//! ```
//!
//! With every status it tells the OS images of the host, the booted, the
//! staged and the rollback one, as `bootc status --json` names them, and
//! whether QM runs, which is whether `systemctl is-active qm.service` prints
//! `active`. `--bootc` and `--systemctl` name the two programs (default
//! `bootc` and `systemctl`, found on `PATH`). While `bootc` cannot tell its
//! status the OS images are unknown, with the reason `bootc-unavailable`:
//! see [`os`].
//!
//! It tells the app agent the device type of the booted image, the one line of
//! the file `--device-type-file` names (default `/usr/lib/fleet/device-type`);
//! a host without that file has none to tell, and a file that holds anything
//! but one name of the catalog ends the start.
//!
//! With every status it tells too whether the host records metrics: the file
//! `--host-metrics-file` names (default `/usr/lib/fleet/host-metrics`), read
//! once at the start, says whether the image was built with them. When it
//! holds `on`, each status asks `systemctl is-active pmlogger.service`, and
//! the host records (`Active`) only when that prints `active` within the
//! limit of a status's questions; else, and on a host whose file holds
//! anything else or that has none, it does not (`Inactive`), and nothing is
//! asked. The host agent never starts, stops or changes Performance
//! Co-Pilot, and the check after an OS update's reboot does not look at it.
//!
//! Whether the image has QM is read once at the start too, from the file
//! `--qm-file` names (default `/usr/lib/fleet/qm`): only `off` on one line
//! says that it has none, and then no status asks `systemctl` about QM,
//! whose state is `absent`, and the check after an OS update's reboot does
//! not look at it. A host without the file, or whose file holds anything
//! else, has QM: an image whose QM failed is never taken for one without.
//!
//! Asked to stage an OS image, it takes only one that is pinned by digest
//! and whose label `device.type`, which `skopeo inspect` reads from the
//! registry, is the device type of the booted image, and stages it with
//! `bootc switch`; how far that got is the `os_update` of every status: see
//! [`update`]. `--skopeo` names the program (default `skopeo`), and
//! `--pull-retry-seconds` (default 5) the wait before a label or an image
//! that could not be read is tried again, twice that before the third and
//! last attempt.
//!
//! Asked to activate the image that is ready, it writes what it is about to
//! boot to the file `os-update.json` of the directory `--state-dir` names
//! (default `/var/lib/host-agent`, made when it is first written to),
//! answers, and reboots the host with `systemctl reboot`. With the image it
//! writes the id of the host's boot, the one line of the file
//! `--boot-id-file` names (default `/proc/sys/kernel/random/boot_id`): a host
//! agent that starts again in the same boot knows that the host did not
//! reboot, and does not take the image for one that failed to boot. When it
//! starts again on that image it checks, for `--post-boot-timeout-seconds` (default
//! 300) from its start, that QM runs, that the app agent asks it something,
//! and that the app agent names no platform-bound app that is not healthy;
//! an image that does not pass in that time is left again, with
//! `bootc rollback` and another reboot, and is not staged a second time.
//! Asked to roll back, it queues the rollback image with `bootc rollback`,
//! for an activate request to boot. See [`update`] and [`state`].
//!
//! It listens on the socket shared with QM (`--socket`, else
//! `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`) and on nothing
//! else, and answers the operations of [`hostlink::Operation`]; a request
//! for anything else is refused. Exit code 2 is a mistake in how it was
//! called, 1 a failure, 0 the end on SIGTERM or SIGINT.

mod os;
mod requests;
mod state;
mod update;

use std::path::{Path, PathBuf};
use std::process::ExitCode;
use std::sync::Arc;
use std::time::Duration;

use serde_json::json;
use tokio::signal::unix::{signal, SignalKind};
use up_rust::{UTransport, UUri};
use up_transport_zenoh::UPTransportZenoh;

use requests::{Device, Requests};

/// The file the DID is read from unless `--machine-id-file` names another.
const MACHINE_ID_FILE: &str = "/etc/machine-id";

/// The file the device type is read from unless `--device-type-file` names
/// another: the image holds it.
const DEVICE_TYPE_FILE: &str = "/usr/lib/fleet/device-type";

/// The file that says whether the image was built with host metrics unless
/// `--host-metrics-file` names another: the image holds it.
const HOST_METRICS_FILE: &str = "/usr/lib/fleet/host-metrics";

/// The file that says whether the image has QM unless `--qm-file` names
/// another: the image holds it.
const QM_FILE: &str = "/usr/lib/fleet/qm";

/// The program that tells the OS images unless `--bootc` names another.
const BOOTC: &str = "bootc";

/// The program that tells whether QM runs unless `--systemctl` names another.
const SYSTEMCTL: &str = "systemctl";

/// The program that reads an image's labels unless `--skopeo` names another.
const SKOPEO: &str = "skopeo";

/// The directory the host agent keeps its state in unless `--state-dir`
/// names another.
const STATE_DIR: &str = "/var/lib/host-agent";

/// The file the id of the host's boot is read from unless `--boot-id-file`
/// names another: the kernel makes a new id with every boot.
const BOOT_ID_FILE: &str = "/proc/sys/kernel/random/boot_id";

/// The file the credential of a stage is written into unless `--auth-file`
/// names another: the first place `bootc` looks for registry credentials
/// when it pulls an image as root.
const AUTH_FILE: &str = "/run/ostree/auth.json";

/// How many seconds the host agent waits before it tries again to read an
/// image's label or to stage the image, unless `--pull-retry-seconds` says
/// otherwise.
const PULL_RETRY_SECONDS: u64 = 5;

/// How many seconds, from its start, the host agent gives an image it was
/// about to boot to pass the check after the reboot, unless
/// `--post-boot-timeout-seconds` says otherwise.
const POST_BOOT_TIMEOUT_SECONDS: u64 = 300;

const USAGE: &str = "usage: host-agent [--socket <path>] [--device-state-socket <path>] \
[--machine-id-file <path>] [--device-type-file <path>] [--host-metrics-file <path>] \
[--qm-file <path>] \
[--bootc <program>] [--systemctl <program>] [--skopeo <program>] [--state-dir <path>] \
[--boot-id-file <path>] [--pull-retry-seconds <n>] [--post-boot-timeout-seconds <n>] \
[--auth-file <path>]";

/// What the command line names.
#[derive(Debug, Default, PartialEq, Eq)]
struct Call {
    socket: Option<String>,
    device_state_socket: Option<String>,
    machine_id_file: Option<String>,
    device_type_file: Option<String>,
    host_metrics_file: Option<String>,
    qm_file: Option<String>,
    bootc: Option<String>,
    systemctl: Option<String>,
    skopeo: Option<String>,
    state_dir: Option<String>,
    boot_id_file: Option<String>,
    pull_retry_seconds: Option<String>,
    post_boot_timeout_seconds: Option<String>,
    auth_file: Option<String>,
}

impl Call {
    /// The wait before another attempt to read a label or to stage an image:
    /// what `--pull-retry-seconds` names, a whole number of seconds, at
    /// least 1.
    fn pull_retry(&self) -> Result<Duration, String> {
        seconds(
            self.pull_retry_seconds.as_deref(),
            PULL_RETRY_SECONDS,
            "--pull-retry-seconds",
        )
    }

    /// The time an image has to pass the check after its reboot: what
    /// `--post-boot-timeout-seconds` names, a whole number of seconds, at
    /// least 1.
    fn post_boot_timeout(&self) -> Result<Duration, String> {
        seconds(
            self.post_boot_timeout_seconds.as_deref(),
            POST_BOOT_TIMEOUT_SECONDS,
            "--post-boot-timeout-seconds",
        )
    }
}

/// The time the option `flag` names, a whole number of seconds, at least 1,
/// or `default` seconds when the option was not given.
fn seconds(named: Option<&str>, default: u64, flag: &str) -> Result<Duration, String> {
    let Some(named) = named else {
        return Ok(Duration::from_secs(default));
    };
    match named.parse::<u64>() {
        Ok(seconds) if seconds >= 1 => Ok(Duration::from_secs(seconds)),
        _ => Err(format!(
            "{flag} needs a whole number of seconds, at least 1"
        )),
    }
}

/// Reads the command line, without the program's name.
fn parse_args(args: &[String]) -> Result<Call, String> {
    let mut call = Call::default();
    let mut args = args.iter();
    while let Some(arg) = args.next() {
        let slot = match arg.as_str() {
            "--socket" => &mut call.socket,
            "--device-state-socket" => &mut call.device_state_socket,
            "--machine-id-file" => &mut call.machine_id_file,
            "--device-type-file" => &mut call.device_type_file,
            "--host-metrics-file" => &mut call.host_metrics_file,
            "--qm-file" => &mut call.qm_file,
            "--bootc" => &mut call.bootc,
            "--systemctl" => &mut call.systemctl,
            "--skopeo" => &mut call.skopeo,
            "--state-dir" => &mut call.state_dir,
            "--boot-id-file" => &mut call.boot_id_file,
            "--auth-file" => &mut call.auth_file,
            "--pull-retry-seconds" => &mut call.pull_retry_seconds,
            "--post-boot-timeout-seconds" => &mut call.post_boot_timeout_seconds,
            other => return Err(format!("unexpected argument {other:?}")),
        };
        *slot = Some(args.next().ok_or(format!("{arg} needs a value"))?.clone());
    }
    Ok(call)
}

/// Reads the device's id from the machine-id file: 32 lowercase hexadecimal
/// characters, with or without one trailing newline.
fn read_did(file: &Path) -> Result<String, String> {
    let text = std::fs::read_to_string(file).map_err(|e| e.to_string())?;
    let did = text.strip_suffix('\n').unwrap_or(&text);
    let hex = |c: char| c.is_ascii_digit() || ('a'..='f').contains(&c);
    if did.len() == 32 && did.chars().all(hex) {
        Ok(did.to_string())
    } else {
        Err("it does not hold 32 lowercase hexadecimal characters".into())
    }
}

/// Whether `name` is a name of the fleet service's catalog, which a device
/// type is: 1 to 63 characters of `a-z`, `0-9`, `.`, `_` and `-`, the first a
/// letter or a digit.
fn is_catalog_name(name: &str) -> bool {
    let plain = |c: char| c.is_ascii_lowercase() || c.is_ascii_digit();
    (1..=63).contains(&name.len())
        && name.starts_with(plain)
        && name
            .chars()
            .all(|c| plain(c) || matches!(c, '.' | '_' | '-'))
}

/// Reads the device type of the booted image from its file: one name of the
/// catalog on one line, with or without the trailing newline. A host without
/// the file has no device type, which is `None`.
fn read_device_type(file: &Path) -> Result<Option<String>, String> {
    let text = match std::fs::read_to_string(file) {
        Ok(text) => text,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(None),
        Err(err) => return Err(err.to_string()),
    };
    let name = text.strip_suffix('\n').unwrap_or(&text);
    if is_catalog_name(name) {
        Ok(Some(name.to_string()))
    } else {
        Err("it does not hold one device type, a name of the catalog, on one line".into())
    }
}

/// Whether the image was built with host metrics: its file holds `on` on
/// one line, with or without the trailing newline. A host without the file,
/// or whose file holds anything else or cannot be read, does not record.
fn read_host_metrics(file: &Path) -> bool {
    std::fs::read_to_string(file).is_ok_and(|text| text.strip_suffix('\n').unwrap_or(&text) == "on")
}

/// Whether the image has QM: unless its file holds `off` on one line, with
/// or without the trailing newline. A host without the file, or whose file
/// holds anything else or cannot be read, has QM.
fn read_qm(file: &Path) -> bool {
    std::fs::read_to_string(file).map_or(true, |text| {
        text.strip_suffix('\n').unwrap_or(&text) != "off"
    })
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let parsed = parse_args(&args)
        .and_then(|call| Ok((call.pull_retry()?, call.post_boot_timeout()?, call)));
    let (pull_retry, post_boot, call) = match parsed {
        Ok(parsed) => parsed,
        Err(err) => {
            eprintln!("host-agent: {err}; {USAGE}");
            return ExitCode::from(2);
        }
    };
    let socket = hostlink::socket_path(call.socket.as_deref());
    let device_state = device_state::client::socket_path(call.device_state_socket.as_deref());
    let machine_id = PathBuf::from(call.machine_id_file.as_deref().unwrap_or(MACHINE_ID_FILE));
    let device_type_file =
        PathBuf::from(call.device_type_file.as_deref().unwrap_or(DEVICE_TYPE_FILE));

    // Before anything is created: without a DID there is no device to
    // answer for.
    let did = match read_did(&machine_id) {
        Ok(did) => did,
        Err(err) => {
            eprintln!("host-agent: {}: {err}", machine_id.display());
            return ExitCode::from(1);
        }
    };
    // A device type the catalog cannot hold would enroll the device as
    // something it is not: better no agent than that one.
    let device_type = match read_device_type(&device_type_file) {
        Ok(device_type) => device_type,
        Err(err) => {
            eprintln!("host-agent: {}: {err}", device_type_file.display());
            return ExitCode::from(1);
        }
    };
    let host_metrics = read_host_metrics(Path::new(
        call.host_metrics_file
            .as_deref()
            .unwrap_or(HOST_METRICS_FILE),
    ));
    let host = Arc::new(os::Host::new(
        PathBuf::from(call.bootc.as_deref().unwrap_or(BOOTC)),
        PathBuf::from(call.systemctl.as_deref().unwrap_or(SYSTEMCTL)),
        host_metrics,
        read_qm(Path::new(call.qm_file.as_deref().unwrap_or(QM_FILE))),
    ));
    let state_dir = PathBuf::from(call.state_dir.as_deref().unwrap_or(STATE_DIR));
    // A stage that was cut short, as by the host agent's stop, left its
    // credential behind: nothing answers before it is gone.
    let auth_file = PathBuf::from(call.auth_file.as_deref().unwrap_or(AUTH_FILE));
    if std::fs::remove_file(&auth_file).is_ok() {
        hostlink::log(
            "info",
            "auth-file-removed",
            serde_json::json!({"file": auth_file.display().to_string()}),
        );
    }
    let updates = update::Updates::new(
        host.clone(),
        update::Settings {
            skopeo: PathBuf::from(call.skopeo.as_deref().unwrap_or(SKOPEO)),
            device_type: device_type.clone(),
            pull_retry,
            post_boot,
            state_dir: state_dir.clone(),
            boot_id_file: PathBuf::from(call.boot_id_file.as_deref().unwrap_or(BOOT_ID_FILE)),
            auth_file: auth_file.clone(),
        },
    );
    // Before the first request is answered: what the host agent was about
    // to boot when it last ran decides what it tells and does now.
    updates.resume().await;
    let device = Device {
        did,
        device_type,
        device_state,
        host,
        updates,
        state_dir,
    };
    match serve(&socket, device, &auth_file).await {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            eprintln!("host-agent: {err}");
            ExitCode::from(1)
        }
    }
}

/// Listens on the shared socket and answers requests until SIGTERM or
/// SIGINT, then removes the socket and the auth file of a stage that this
/// cuts short.
async fn serve(socket: &Path, device: Device, auth_file: &Path) -> Result<(), String> {
    let mut terminate =
        signal(SignalKind::terminate()).map_err(|e| format!("cannot wait for SIGTERM: {e}"))?;
    let mut interrupt =
        signal(SignalKind::interrupt()).map_err(|e| format!("cannot wait for SIGINT: {e}"))?;

    if let Some(dir) = socket.parent().filter(|d| !d.as_os_str().is_empty()) {
        std::fs::create_dir_all(dir)
            .map_err(|e| format!("cannot create {}: {e}", dir.display()))?;
    }
    let listen = |e: up_rust::UStatus| format!("cannot listen on {}: {e}", socket.display());
    let transport = UPTransportZenoh::builder(hostlink::HOST_AUTHORITY)
        .map_err(listen)?
        .with_config(hostlink::config::listening(socket).map_err(listen)?)
        .build()
        .await
        .map(Arc::new)
        .map_err(listen)?;

    // One listener for every request to any resource of the host agent: the
    // six operations are answered, and so is everything else, with a
    // refusal.
    let started = json!({
        "socket": socket,
        "did": device.did,
        "device_type": device.device_type,
        "state_dir": device.state_dir,
    });
    let requests = Arc::new(Requests::new(transport.clone(), device));
    transport
        .register_listener(
            &UUri::any(),
            Some(&hostlink::host_resource(0xFFFF)),
            requests,
        )
        .await
        .map_err(listen)?;
    hostlink::log("info", "started", started);

    tokio::select! {
        _ = terminate.recv() => {}
        _ = interrupt.recv() => {}
    }
    remove_socket(socket);
    // The process ends below without unwinding: a stage under way would
    // leave its credential where bootc reads it.
    let _ = std::fs::remove_file(auth_file);
    hostlink::log("info", "stopped", json!({"socket": socket}));
    // The session's own shutdown can take longer than a service manager
    // waits; nothing is left to flush.
    std::process::exit(0);
}

/// Removes the socket file and the lock file Zenoh keeps beside it.
fn remove_socket(socket: &Path) {
    let _ = std::fs::remove_file(socket);
    let mut lock = socket.as_os_str().to_owned();
    lock.push(".lock");
    let _ = std::fs::remove_file(lock);
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(ToString::to_string).collect()
    }

    #[test]
    fn reads_the_command_line() {
        assert_eq!(parse_args(&args(&[])), Ok(Call::default()));
        let call = parse_args(&args(&[
            "--machine-id-file",
            "/m",
            "--socket",
            "/s",
            "--device-state-socket",
            "/d",
            "--device-type-file",
            "/t",
            "--host-metrics-file",
            "/h",
            "--qm-file",
            "/q",
            "--bootc",
            "/b",
            "--systemctl",
            "/c",
            "--skopeo",
            "/k",
            "--state-dir",
            "/v",
            "--boot-id-file",
            "/i",
            "--auth-file",
            "/a",
            "--pull-retry-seconds",
            "7",
            "--post-boot-timeout-seconds",
            "9",
        ]))
        .expect("seven paths, three programs, a wait and a time");
        assert_eq!(call.post_boot_timeout(), Ok(Duration::from_secs(9)));
        assert_eq!(
            Call::default().post_boot_timeout(),
            Ok(Duration::from_secs(300))
        );
        assert_eq!(call.skopeo.as_deref(), Some("/k"));
        assert_eq!(call.state_dir.as_deref(), Some("/v"));
        assert_eq!(call.boot_id_file.as_deref(), Some("/i"));
        assert_eq!(call.auth_file.as_deref(), Some("/a"));
        assert_eq!(call.pull_retry(), Ok(Duration::from_secs(7)));
        assert_eq!(Call::default().pull_retry(), Ok(Duration::from_secs(5)));
        for bad in ["0", "-1", "1.5", "soon", ""] {
            let call = parse_args(&args(&["--pull-retry-seconds", bad])).expect("a value");
            assert!(call.pull_retry().is_err(), "{bad:?}");
            let call = parse_args(&args(&["--post-boot-timeout-seconds", bad])).expect("a value");
            assert!(call.post_boot_timeout().is_err(), "{bad:?}");
        }
        assert_eq!(call.bootc.as_deref(), Some("/b"));
        assert_eq!(call.systemctl.as_deref(), Some("/c"));
        assert_eq!(call.device_type_file.as_deref(), Some("/t"));
        assert_eq!(call.host_metrics_file.as_deref(), Some("/h"));
        assert_eq!(call.qm_file.as_deref(), Some("/q"));
        assert_eq!(call.socket.as_deref(), Some("/s"));
        assert_eq!(call.device_state_socket.as_deref(), Some("/d"));
        assert_eq!(call.machine_id_file.as_deref(), Some("/m"));
        for bad in [
            &["--socket"][..],
            &["serve"],
            &["--verbose", "x"],
            &["--bootc"],
            &["--host-metrics-file"],
            &["--qm-file"],
            &["--skopeo"],
            &["--boot-id-file"],
            &["--pull-retry-seconds"],
            &["--post-boot-timeout-seconds"],
        ] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }

    #[test]
    fn an_image_has_qm_unless_its_file_says_off() {
        let file = std::env::temp_dir().join(format!("host-agent-qm-{}", std::process::id()));
        let _ = std::fs::remove_file(&file);
        assert!(read_qm(&file), "no file");
        for (text, qm) in [
            ("off\n", false),
            ("off", false),
            ("on\n", true),
            ("off\n\n", true),
            (" off\n", true),
            ("", true),
        ] {
            std::fs::write(&file, text).expect("the file");
            assert_eq!(read_qm(&file), qm, "{text:?}");
        }
        std::fs::remove_file(&file).expect("the file removed");
    }

    #[test]
    fn a_device_type_is_a_name_of_the_catalog() {
        let longest = "a".repeat(63);
        for name in ["demo-a", "a", "0", "rpi4.rev_2-b", longest.as_str()] {
            assert!(is_catalog_name(name), "{name:?}");
        }
        let too_long = "a".repeat(64);
        for name in [
            "",
            "Demo",
            "demo a",
            "-demo",
            ".demo",
            "_demo",
            "demo\n",
            "démo",
            "demo/a",
            too_long.as_str(),
        ] {
            assert!(!is_catalog_name(name), "{name:?}");
        }
    }
}
