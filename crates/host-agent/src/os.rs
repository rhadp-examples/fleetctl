//! What the host agent reads from the host's own programs for a status: the
//! OS images from `bootc status --json`, and whether QM runs from
//! `systemctl is-active qm.service`.
//!
//! Both programs are run for every status, with these arguments and no
//! others, and each has [`LIMIT`] to answer. [`run`] is how the host agent
//! runs every program of the host, those of an OS update included. A `bootc` that cannot be run,
//! fails, or prints something that is not its status leaves the OS images
//! unknown, which is logged when it begins and when it ends, not with every
//! status.

use std::path::{Path, PathBuf};
use std::process::Stdio;
use std::sync::atomic::{AtomicBool, Ordering};
use std::time::Duration;

use hostlink::{Image, Os, Qm, BOOTC_UNAVAILABLE};
use serde_json::{json, Value};
use tokio::process::Command;
use tokio::time::timeout;

/// How long each program has to answer a question for a status.
const LIMIT: Duration = Duration::from_secs(3);

/// The unit whose state is QM's.
const QM_UNIT: &str = "qm.service";

/// What `systemctl is-active` prints for a unit that runs.
const ACTIVE: &str = "active";

/// The host's two programs, and whether `bootc` last told its status.
pub struct Host {
    bootc: PathBuf,
    systemctl: PathBuf,
    bootc_unavailable: AtomicBool,
}

impl Host {
    /// The host whose `bootc` and `systemctl` are these programs: paths, or
    /// names to find on `PATH`.
    pub fn new(bootc: PathBuf, systemctl: PathBuf) -> Host {
        Host {
            bootc,
            systemctl,
            bootc_unavailable: AtomicBool::new(false),
        }
    }

    /// Asks both programs, side by side, and returns the OS images and QM's
    /// state as they tell them now.
    pub async fn read(&self) -> (Os, Qm) {
        tokio::join!(self.os(), self.qm())
    }

    /// The OS images as `bootc` tells them, or unknown with the reason
    /// [`BOOTC_UNAVAILABLE`].
    async fn os(&self) -> Os {
        let told = match run(&self.bootc, &["status", "--json"], LIMIT).await {
            Ok((true, printed)) => images(&printed).ok_or("no-status"),
            Ok((false, _)) => Err("failed"),
            Err(why) => Err(why),
        };
        let unavailable = told.is_err();
        let changed = self.bootc_unavailable.swap(unavailable, Ordering::SeqCst) != unavailable;
        match told {
            Ok(os) => {
                if changed {
                    hostlink::log("info", "bootc-available", json!({"bootc": self.bootc}));
                }
                os
            }
            Err(why) => {
                if changed {
                    hostlink::log(
                        "warn",
                        BOOTC_UNAVAILABLE,
                        json!({"bootc": self.bootc, "reason": why}),
                    );
                }
                Os::unknown(BOOTC_UNAVAILABLE)
            }
        }
    }

    /// Whether QM runs: only a `systemctl` that prints `active` says so.
    async fn qm(&self) -> Qm {
        match run(&self.systemctl, &["is-active", QM_UNIT], LIMIT).await {
            // systemctl exits 0 exactly when it prints `active`; what it
            // prints is what counts.
            Ok((_, printed)) if printed.trim_ascii() == ACTIVE.as_bytes() => Qm::Running,
            _ => Qm::Stopped,
        }
    }
}

/// Runs a program with `args` and returns whether it exited 0 and what it
/// printed, or why there is no answer: it could not be started, or it had
/// not ended when `limit` had passed, and was killed.
pub(crate) async fn run(
    program: &Path,
    args: &[&str],
    limit: Duration,
) -> Result<(bool, Vec<u8>), &'static str> {
    let mut command = Command::new(program);
    command
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::null())
        .kill_on_drop(true);
    let child = command.spawn().map_err(|_| "not-started")?;
    match timeout(limit, child.wait_with_output()).await {
        Ok(Ok(output)) => Ok((output.status.success(), output.stdout)),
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
                "booted": slot_of("quay.io/ns/os:2", "sha256:22", json!("2.0")),
                "staged": null,
                "rollback": slot_of("quay.io/ns/os:1", "sha256:11", json!(null)),
                "rollbackQueued": false,
            },
        });
        assert_eq!(
            images(printed.to_string().as_bytes()),
            Some(Os::Images {
                booted: Some(Image {
                    image: "quay.io/ns/os:2".into(),
                    digest: "sha256:22".into(),
                    version: Some("2.0".into()),
                }),
                staged: None,
                rollback: Some(Image {
                    image: "quay.io/ns/os:1".into(),
                    digest: "sha256:11".into(),
                    version: None,
                }),
            })
        );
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
            json!({"status": {"booted": "quay.io/ns/os"}}),
            json!({"status": {"booted": {"image": "quay.io/ns/os"}}}),
            json!({"status": {"booted": {"image": {"image": {"image": "quay.io/ns/os"}}}}}),
            json!({"status": {"booted": {"image": {"imageDigest": "sha256:22"}}}}),
            json!({"status": {"staged": {"image": {
                "image": {"image": "quay.io/ns/os"}, "imageDigest": "sha256:22", "version": 2,
            }}}}),
        ] {
            assert_eq!(images(printed.to_string().as_bytes()), None, "{printed}");
        }
        assert_eq!(images(b"x"), None);
        assert_eq!(images(b""), None);
    }
}
