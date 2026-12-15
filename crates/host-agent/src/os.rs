//! What the host agent asks of the host's own programs, and what it has
//! them do.
//!
//! For a status it reads the OS images from `bootc status --json`, and
//! whether QM runs from `systemctl is-active qm.service`; on an image built
//! without QM it asks nothing of QM, which is `absent`. On an image built
//! with host metrics it also asks `systemctl is-active pmlogger.service`
//! whether the host's logger runs; on one built without it asks nothing of
//! the kind. Each program is run for every status, with these arguments and
//! no others, and each has [`LIMIT`] to answer. Nothing of Performance
//! Co-Pilot is ever started, stopped or changed here. A `bootc` that cannot be run, fails, or prints
//! something that is not its status leaves the OS images unknown, which is
//! logged when it begins and when it ends, not with every status; a `bootc`
//! that failed adds what it wrote to its standard error.
//!
//! For an OS update it stages an image with `bootc switch <image>`, queues
//! the rollback image with `bootc rollback`, and reboots with
//! `systemctl reboot`: see [`crate::update`], which decides when. Each of
//! these that exits other than 0 is logged as `program-failed`, with what it
//! wrote to its standard error, before the caller logs what that means for
//! the update. [`run`] is how the host agent runs every program of the host.

use std::path::{Path, PathBuf};
use std::process::{Output, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use hostlink::{Image, Metrics, Os, Qm, BOOTC_UNAVAILABLE};
use serde_json::{json, Value};
use tokio::process::Command;
use tokio::time::timeout;

/// How long each program has to answer a question for a status.
const LIMIT: Duration = Duration::from_secs(3);

/// How long `bootc` has to pull and stage an image.
const SWITCH_LIMIT: Duration = Duration::from_secs(1800);

/// How long `bootc` has to queue the rollback image, and `systemctl` to take
/// the request for a reboot.
const CHANGE_LIMIT: Duration = Duration::from_secs(60);

/// The unit whose state is QM's.
const QM_UNIT: &str = "qm.service";

/// The unit of the host's logger of metrics, whose state is the host's
/// collection's.
const LOGGER_UNIT: &str = "pmlogger.service";

/// What `systemctl is-active` prints for a unit that runs.
const ACTIVE: &str = "active";

/// The most of a failed program's standard error that is logged: its end,
/// where bootc puts the cause of an error.
const STDERR_LOGGED: usize = 4096;

/// The host's two programs, whether its image was built with host metrics
/// and with QM, and whether `bootc` last told its status.
pub struct Host {
    bootc: PathBuf,
    systemctl: PathBuf,
    host_metrics: bool,
    qm: bool,
    bootc_unavailable: AtomicBool,
}

impl Host {
    /// The host whose `bootc` and `systemctl` are these programs: paths, or
    /// names to find on `PATH`, and whose image was built with host metrics
    /// or not, and with QM or not.
    pub fn new(bootc: PathBuf, systemctl: PathBuf, host_metrics: bool, qm: bool) -> Host {
        Host {
            bootc,
            systemctl,
            host_metrics,
            qm,
            bootc_unavailable: AtomicBool::new(false),
        }
    }

    /// Asks the programs, side by side, and returns the OS images, QM's
    /// state and the host's metrics as they tell them now.
    pub async fn read(&self) -> (Os, Qm, Metrics) {
        tokio::join!(self.os(), self.qm(), self.metrics())
    }

    /// The OS images as `bootc` tells them, or unknown with the reason
    /// [`BOOTC_UNAVAILABLE`].
    pub async fn os(&self) -> Os {
        self.os_and_queue().await.0
    }

    /// The OS images as [`Host::os`] tells them, and whether `bootc` says
    /// that the rollback image is queued for the next boot, which is its
    /// `status.rollbackQueued`. The host agent keeps that to itself: it is
    /// no part of a status.
    pub async fn os_and_queue(&self) -> (Os, bool) {
        // What bootc wrote to its standard error, when it exited other than 0.
        let mut stderr = None;
        let told = match ran(&self.bootc, &["status", "--json"], LIMIT).await {
            Ok(output) if output.status.success() => images(&output.stdout)
                .map(|os| (os, rollback_queued(&output.stdout)))
                .ok_or("no-status"),
            Ok(output) => {
                stderr = Some(end_of(&output.stderr));
                Err("failed")
            }
            Err(why) => Err(why),
        };
        let unavailable = told.is_err();
        let changed = self.bootc_unavailable.swap(unavailable, Ordering::SeqCst) != unavailable;
        match told {
            Ok(told) => {
                if changed {
                    hostlink::log("info", "bootc-available", json!({"bootc": self.bootc}));
                }
                told
            }
            Err(why) => {
                if changed {
                    let mut fields = json!({"bootc": self.bootc, "reason": why});
                    if let Some(stderr) = stderr {
                        fields["stderr"] = stderr.into();
                    }
                    hostlink::log("warn", BOOTC_UNAVAILABLE, fields);
                }
                (Os::unknown(BOOTC_UNAVAILABLE), false)
            }
        }
    }

    /// Whether QM runs: only a `systemctl` that prints `active` says so. On
    /// an image built without QM nothing is asked, and QM is `Absent`.
    pub async fn qm(&self) -> Qm {
        if !self.qm {
            return Qm::Absent;
        }
        match run(&self.systemctl, &["is-active", QM_UNIT], LIMIT).await {
            // systemctl exits 0 exactly when it prints `active`; what it
            // prints is what counts.
            Ok((_, printed)) if printed.trim_ascii() == ACTIVE.as_bytes() => Qm::Running,
            _ => Qm::Stopped,
        }
    }

    /// Whether the host records metrics: only on an image built with them,
    /// and only when `systemctl` prints `active` for the logger. An image
    /// built without them asks nothing.
    pub async fn metrics(&self) -> Metrics {
        if !self.host_metrics {
            return Metrics::INACTIVE;
        }
        match run(&self.systemctl, &["is-active", LOGGER_UNIT], LIMIT).await {
            Ok((_, printed)) if printed.trim_ascii() == ACTIVE.as_bytes() => Metrics::ACTIVE,
            _ => Metrics::INACTIVE,
        }
    }

    /// Pulls `image` and stages it for the next boot, with `bootc switch`.
    /// The caller has checked that the reference is pinned by digest.
    pub async fn switch(&self, image: &str) -> Result<(), &'static str> {
        done(&self.bootc, &["switch", image], SWITCH_LIMIT).await
    }

    /// Queues the rollback image for the next boot, with `bootc rollback`.
    /// Run a second time it would queue the booted image again.
    pub async fn rollback(&self) -> Result<(), &'static str> {
        done(&self.bootc, &["rollback"], CHANGE_LIMIT).await
    }

    /// Asks for the reboot of the host, with `systemctl reboot`.
    pub async fn reboot(&self) -> Result<(), &'static str> {
        done(&self.systemctl, &["reboot"], CHANGE_LIMIT).await
    }
}

/// Runs a program that changes the host and returns whether it did what it
/// was asked: it exited 0. Else why not; a program that exited other than 0
/// is logged as `program-failed`, with its exit code (null when a signal
/// ended it) and the end of what it wrote to its standard error.
async fn done(program: &Path, args: &[&str], limit: Duration) -> Result<(), &'static str> {
    let output = ran(program, args, limit).await?;
    if output.status.success() {
        return Ok(());
    }
    hostlink::log(
        "warn",
        "program-failed",
        json!({
            "program": program,
            "args": args,
            "code": output.status.code(),
            "stderr": end_of(&output.stderr),
        }),
    );
    Err("failed")
}

/// The last [`STDERR_LOGGED`] bytes of what a program wrote, as text,
/// without the white space around it.
fn end_of(written: &[u8]) -> String {
    let start = written.len().saturating_sub(STDERR_LOGGED);
    String::from_utf8_lossy(&written[start..])
        .trim()
        .to_string()
}

/// Runs a program with `args` and returns whether it exited 0 and what it
/// printed, or why there is no answer: it could not be started, or it had
/// not ended when `limit` had passed, and was killed.
pub(crate) async fn run(
    program: &Path,
    args: &[&str],
    limit: Duration,
) -> Result<(bool, Vec<u8>), &'static str> {
    let output = ran(program, args, limit).await?;
    Ok((output.status.success(), output.stdout))
}

/// Runs a program with `args` and returns how it ended, what it printed and
/// what it wrote to its standard error, or why there is no answer, as
/// [`run`] does.
async fn ran(program: &Path, args: &[&str], limit: Duration) -> Result<Output, &'static str> {
    let mut command = Command::new(program);
    command
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .kill_on_drop(true);
    let child = command.spawn().map_err(|_| "not-started")?;
    match timeout(limit, child.wait_with_output()).await {
        Ok(Ok(output)) => Ok(output),
        Ok(Err(_)) => Err("not-read"),
        Err(_) => Err("no-answer"),
    }
}

/// The OS images of what `bootc status --json` printed: the image of each
/// of `status.booted`, `status.staged` and `status.rollback`. `None` when
/// it is not bootc's status.
fn images(printed: &[u8]) -> Option<Os> {
    let read: Value = serde_json::from_slice(printed).ok()?;
    let status = read.get("status")?.as_object()?;
    Some(Os::Images {
        booted: slot(status.get("booted"))?,
        staged: slot(status.get("staged"))?,
        rollback: slot(status.get("rollback"))?,
    })
}

/// Whether what `bootc status --json` printed says that the rollback image
/// is queued for the next boot: its `status.rollbackQueued` is `true`. A
/// status without the key, or with anything else there, says it is not.
fn rollback_queued(printed: &[u8]) -> bool {
    serde_json::from_slice::<Value>(printed)
        .ok()
        .and_then(|read| read.get("status")?.get("rollbackQueued")?.as_bool())
        .unwrap_or(false)
}

/// The image of one slot of bootc's status: its reference
/// (`image.image.image`), its digest (`image.imageDigest`) and its version
/// (`image.version`), which an image need not have. A slot that is `null`
/// or missing, or that holds a deployment without an image, has none:
/// `Some(None)`. `None` when the slot is not as bootc prints one.
fn slot(entry: Option<&Value>) -> Option<Option<Image>> {
    let image = match entry.filter(|entry| !entry.is_null()) {
        None => return Some(None),
        Some(entry) => entry.as_object()?.get("image"),
    };
    let image = match image.filter(|image| !image.is_null()) {
        None => return Some(None),
        Some(image) => image.as_object()?,
    };
    let version = match image.get("version").filter(|version| !version.is_null()) {
        None => None,
        Some(version) => Some(version.as_str()?.to_string()),
    };
    Some(Some(Image {
        image: image.get("image")?.get("image")?.as_str()?.to_string(),
        digest: image.get("imageDigest")?.as_str()?.to_string(),
        version,
    }))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn logs_the_end_of_a_failed_programs_standard_error_as_text() {
        assert_eq!(end_of(b"\nerror: Cannot switch\n"), "error: Cannot switch");
        assert_eq!(end_of(b""), "");
        let long = [b"x".repeat(10), b"y".repeat(STDERR_LOGGED)].concat();
        assert_eq!(end_of(&long), "y".repeat(STDERR_LOGGED));
        assert_eq!(end_of(b"bad \xff byte"), "bad \u{fffd} byte");
    }

    fn slot_of(image: &str, digest: &str, version: Value) -> Value {
        json!({
            "image": {
                "image": {"image": image, "transport": "registry"},
                "version": version,
                "timestamp": "2026-01-01T00:00:00Z",
                "imageDigest": digest,
            },
            "cachedUpdate": null,
            "incompatible": false,
            "pinned": false,
            "ostree": {"checksum": "0f", "deploySerial": 0},
        })
    }

    #[test]
    fn reads_the_image_of_each_slot_of_bootcs_status() {
        let printed = json!({
            "apiVersion": "org.containers.bootc/v1",
            "kind": "BootcHost",
            "spec": {"image": null},
            "status": {
                "booted": slot_of("ghcr.io/ns/os:2", "sha256:22", json!("2.0")),
                "staged": null,
                "rollback": slot_of("ghcr.io/ns/os:1", "sha256:11", json!(null)),
                "rollbackQueued": false,
            },
        });
        assert_eq!(
            images(printed.to_string().as_bytes()),
            Some(Os::Images {
                booted: Some(Image {
                    image: "ghcr.io/ns/os:2".into(),
                    digest: "sha256:22".into(),
                    version: Some("2.0".into()),
                }),
                staged: None,
                rollback: Some(Image {
                    image: "ghcr.io/ns/os:1".into(),
                    digest: "sha256:11".into(),
                    version: None,
                }),
            })
        );
    }

    #[test]
    fn the_rollback_image_is_queued_only_when_bootcs_status_says_so() {
        let printed = |status: Value| json!({"status": status}).to_string().into_bytes();
        assert!(rollback_queued(&printed(json!({"rollbackQueued": true}))));
        for status in [
            json!({"rollbackQueued": false}),
            json!({}),
            json!({"rollbackQueued": null}),
            json!({"rollbackQueued": "true"}),
            json!({"rollbackQueued": 1}),
            json!(null),
        ] {
            assert!(!rollback_queued(&printed(status.clone())), "{status}");
        }
        assert!(!rollback_queued(b"{}"));
        assert!(!rollback_queued(b"x"));
        assert!(!rollback_queued(b""));
        // What a booted device's bootc printed, which queued nothing.
        assert!(!rollback_queued(include_bytes!(
            "../tests/fixtures/bootc-1.17.5-status.json"
        )));
    }

    #[test]
    fn a_slot_without_an_image_has_none_and_a_status_may_leave_slots_out() {
        // A deployment that was not made from an image has no image to name.
        let printed = json!({"status": {
            "booted": {"image": null, "ostree": {"checksum": "0f"}},
            "rollback": {"ostree": {"checksum": "0e"}},
        }});
        assert_eq!(
            images(printed.to_string().as_bytes()),
            Some(Os::Images {
                booted: None,
                staged: None,
                rollback: None
            })
        );
    }

    #[test]
    fn what_is_not_bootcs_status_is_no_status() {
        for printed in [
            json!("x"),
            json!({}),
            json!({"status": null}),
            json!({"status": []}),
            json!({"status": {"booted": "ghcr.io/ns/os"}}),
            json!({"status": {"booted": {"image": "ghcr.io/ns/os"}}}),
            json!({"status": {"booted": {"image": {"image": {"image": "ghcr.io/ns/os"}}}}}),
            json!({"status": {"booted": {"image": {"imageDigest": "sha256:22"}}}}),
            json!({"status": {"staged": {"image": {
                "image": {"image": "ghcr.io/ns/os"}, "imageDigest": "sha256:22", "version": 2,
            }}}}),
        ] {
            assert_eq!(images(printed.to_string().as_bytes()), None, "{printed}");
        }
        assert_eq!(images(b"x"), None);
        assert_eq!(images(b""), None);
    }
}
