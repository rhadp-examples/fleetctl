//! The OS update the host agent was asked for, and how far it got.
//!
//! A stage request names an image. The host agent takes it only when it is
//! pinned by digest, `<repository>@sha256:<64 hex>`, and answers at once;
//! what follows runs beside the requests and shows in every status. It reads
//! the image's label `device.type` with `skopeo inspect docker://<image>`,
//! and only an image built for the device type of the booted one is staged,
//! with `bootc switch <image>`, which pulls it and queues it for the next
//! boot without touching what runs. A label that cannot be read and a switch
//! that fails are each tried [`ATTEMPTS`] times in all, with a wait before
//! the second attempt and twice that before the third.
//!
//! Whatever a request says, the two programs are run with these arguments
//! and no others, and the image is an argument only after its form was
//! checked here.

use std::future::Future;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use hostlink::{OsUpdate, OsUpdateState, BUSY, NOT_PINNED, PULL_FAILED, TYPE_MISMATCH};
use serde_json::{json, Value};
use up_rust::communication::ServiceInvocationError;
use up_rust::{UCode, UStatus};

use crate::os::run;

/// How often a label is read, and how often an image is staged, before the
/// host agent gives up.
const ATTEMPTS: u32 = 3;

/// How long `skopeo` has to tell an image's labels.
const INSPECT_LIMIT: Duration = Duration::from_secs(60);

/// How long `bootc` has to pull and stage an image.
const SWITCH_LIMIT: Duration = Duration::from_secs(1800);

/// The label of an OS image that names the device type it was built for.
const DEVICE_TYPE_LABEL: &str = "device.type";

/// The operation's name in the log.
const STAGE: &str = "stage";

/// What the host agent stages images with, and the update it was last asked
/// for.
#[derive(Clone)]
pub struct Updates {
    inner: Arc<Inner>,
}

struct Inner {
    bootc: PathBuf,
    skopeo: PathBuf,
    /// The device type of the booted image, if the host holds one.
    device_type: Option<String>,
    /// The wait before the second attempt; the one before the third is
    /// twice as long.
    retry: Duration,
    /// The update last asked for; `None` until a stage request was taken.
    update: Mutex<Option<OsUpdate>>,
}

impl Updates {
    /// The updates of a host whose `bootc` and `skopeo` are these programs,
    /// paths or names to find on `PATH`, and whose booted image is of
    /// `device_type`.
    pub fn new(
        bootc: PathBuf,
        skopeo: PathBuf,
        device_type: Option<String>,
        retry: Duration,
    ) -> Updates {
        Updates {
            inner: Arc::new(Inner {
                bootc,
                skopeo,
                device_type,
                retry,
                update: Mutex::new(None),
            }),
        }
    }

    /// The update last asked for and how far it got, for a status.
    pub fn current(&self) -> Option<OsUpdate> {
        self.inner.current()
    }

    /// Answers a stage request with the payload `{"image": "<reference>"}`:
    /// the update as it stands once the request is taken.
    ///
    /// A reference that is not pinned by digest is refused with
    /// `INVALID_ARGUMENT` and [`NOT_PINNED`], and so is a payload that names
    /// no image. A request for the image the last update is about is
    /// answered with that update and starts nothing, unless that update
    /// failed with [`PULL_FAILED`], which starts it anew. A request for
    /// another image is refused with `ABORTED` and [`BUSY`] while one is
    /// being staged, and otherwise replaces the update. Nothing is run
    /// before the answer.
    pub fn stage(&self, payload: Option<&[u8]>) -> Result<OsUpdate, ServiceInvocationError> {
        let named = payload
            .and_then(|payload| serde_json::from_slice::<Value>(payload).ok())
            .and_then(|payload| payload.get("image")?.as_str().map(ToString::to_string));
        let Some((image, digest)) = named
            .as_deref()
            .and_then(|image| Some((image, pinned(image)?)))
        else {
            hostlink::log(
                "warn",
                "refused",
                json!({"operation": STAGE, "reason": NOT_PINNED, "image": named}),
            );
            return Err(ServiceInvocationError::InvalidArgument(NOT_PINNED.into()));
        };

        let staging = OsUpdate::new(OsUpdateState::Staging, digest);
        {
            let mut update = self.inner.lock();
            match update.as_ref() {
                Some(last) if last.digest == digest && !pull_failed(last) => {
                    return Ok(last.clone());
                }
                Some(last) if last.state == OsUpdateState::Staging => {
                    hostlink::log(
                        "warn",
                        "refused",
                        json!({
                            "operation": STAGE,
                            "reason": BUSY,
                            "digest": digest,
                            "staging": last.digest,
                        }),
                    );
                    return Err(ServiceInvocationError::RpcError(UStatus::fail_with_code(
                        UCode::ABORTED,
                        BUSY,
                    )));
                }
                _ => *update = Some(staging.clone()),
            }
        }
        hostlink::log("info", "staging", json!({"image": image, "digest": digest}));
        let inner = Arc::clone(&self.inner);
        let (image, digest) = (image.to_string(), digest.to_string());
        // Only one such task runs at a time: until it has set the update's
        // end, every other image is refused and this one starts nothing.
        tokio::spawn(async move {
            let ended = inner.stage(&image, &digest).await;
            *inner.lock() = Some(ended);
        });
        Ok(staging)
    }
}

impl Inner {
    fn lock(&self) -> std::sync::MutexGuard<'_, Option<OsUpdate>> {
        self.update.lock().unwrap_or_else(PoisonError::into_inner)
    }

    fn current(&self) -> Option<OsUpdate> {
        self.lock().clone()
    }

    /// Checks the device type of `image` and stages it, and returns the
    /// update as it ends: ready to activate, or failed with the reason.
    async fn stage(&self, image: &str, digest: &str) -> OsUpdate {
        // Without a device type of its own no image can be the right one:
        // nothing is asked of the registry.
        let Some(device_type) = self.device_type.as_deref() else {
            return mismatch(digest, None, None);
        };
        let source = format!("docker://{image}");
        let read = self
            .attempts("read-label", digest, || async {
                match run(&self.skopeo, &["inspect", &source], INSPECT_LIMIT).await {
                    Ok((true, printed)) => labelled(&printed).ok_or("not-read"),
                    Ok((false, _)) => Err("failed"),
                    Err(why) => Err(why),
                }
            })
            .await;
        let Some(image_device_type) = read else {
            return OsUpdate::failed(digest, PULL_FAILED);
        };
        if image_device_type.as_deref() != Some(device_type) {
            return mismatch(digest, Some(device_type), image_device_type.as_deref());
        }

        let switched = self
            .attempts("switch", digest, || async {
                match run(&self.bootc, &["switch", image], SWITCH_LIMIT).await {
                    Ok((true, _)) => Ok(()),
                    Ok((false, _)) => Err("failed"),
                    Err(why) => Err(why),
                }
            })
            .await;
        if switched.is_none() {
            return OsUpdate::failed(digest, PULL_FAILED);
        }
        hostlink::log("info", "staged", json!({"image": image, "digest": digest}));
        OsUpdate::new(OsUpdateState::ReadyToActivate, digest)
    }

    /// Makes up to [`ATTEMPTS`] attempts at one step of staging the image of
    /// `digest`, with the wait before the second and twice the wait before
    /// the third, and returns what the first one that succeeded returned:
    /// `None` when none did, which is logged.
    async fn attempts<T, F, Fut>(&self, step: &str, digest: &str, attempt: F) -> Option<T>
    where
        F: Fn() -> Fut,
        Fut: Future<Output = Result<T, &'static str>>,
    {
        for made in 1..=ATTEMPTS {
            let why = match attempt().await {
                Ok(done) => return Some(done),
                Err(why) => why,
            };
            let last = made == ATTEMPTS;
            hostlink::log(
                "warn",
                if last { "stage-failed" } else { "stage-retry" },
                json!({
                    "step": step,
                    "digest": digest,
                    "attempt": made,
                    "why": why,
                    "reason": last.then_some(PULL_FAILED),
                }),
            );
            if !last {
                tokio::time::sleep(self.retry * made).await;
            }
        }
        None
    }
}

/// Whether an update ended because the image could not be pulled: the one
/// end a request for the same image starts anew from.
fn pull_failed(update: &OsUpdate) -> bool {
    update.state == OsUpdateState::Failed && update.reason.as_deref() == Some(PULL_FAILED)
}

/// The update to the image of `digest` that failed because the image is not
/// of the booted image's device type, which is logged with both types.
fn mismatch(digest: &str, device_type: Option<&str>, image_device_type: Option<&str>) -> OsUpdate {
    hostlink::log(
        "warn",
        "refused",
        json!({
            "operation": STAGE,
            "reason": TYPE_MISMATCH,
            "digest": digest,
            "device_type": device_type,
            "image_device_type": image_device_type,
        }),
    );
    OsUpdate::failed(digest, TYPE_MISMATCH)
}

/// The digest of an image reference that is pinned,
/// `<repository>@sha256:<64 hex>`; `None` for every other reference.
///
/// The repository is letters, digits, `.`, `_`, `-`, `/` and `:`, the first
/// a letter or a digit, so that no program reads the reference as an option
/// or as more than one argument; the digest's 64 characters are `0-9` and
/// `a-f`, as bootc prints a digest.
fn pinned(image: &str) -> Option<&str> {
    let (repository, digest) = image.split_once('@')?;
    let hex = digest.strip_prefix("sha256:")?;
    let plain = |c: char| c.is_ascii_alphanumeric();
    let named = repository.starts_with(plain)
        && repository
            .chars()
            .all(|c| plain(c) || matches!(c, '.' | '_' | '-' | '/' | ':'));
    let hashed = hex.len() == 64
        && hex
            .chars()
            .all(|c| c.is_ascii_digit() || ('a'..='f').contains(&c));
    (named && hashed).then_some(digest)
}

/// The device type an image names in its labels, of what `skopeo inspect`
/// printed: the label [`DEVICE_TYPE_LABEL`] of `Labels`, `Some(None)` for an
/// image without it or without labels. `None` when it is not what skopeo
/// prints for an image.
fn labelled(printed: &[u8]) -> Option<Option<String>> {
    let read: Value = serde_json::from_slice(printed).ok()?;
    let labels = match read.as_object()?.get("Labels") {
        None | Some(Value::Null) => return Some(None),
        Some(labels) => labels.as_object()?,
    };
    match labels.get(DEVICE_TYPE_LABEL) {
        None | Some(Value::Null) => Some(None),
        Some(device_type) => Some(Some(device_type.as_str()?.to_string())),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn only_a_repository_with_a_sha256_digest_of_64_characters_is_pinned() {
        let hex = "0123456789abcdef".repeat(4);
        let digest = format!("sha256:{hex}");
        for repository in [
            "quay.io/ns/os",
            "localhost:5000/fleet-device-demo-a",
            "registry.example.com/a_b/c-d:1.0",
            "R",
        ] {
            let image = format!("{repository}@{digest}");
            assert_eq!(pinned(&image), Some(digest.as_str()), "{image}");
        }
        for image in [
            String::new(),
            "quay.io/ns/os".into(),
            "quay.io/ns/os:latest".into(),
            "quay.io/ns/os@sha256:abc".into(),
            format!("quay.io/ns/os@md5:{}", &hex[..32]),
            format!("quay.io/ns/os@sha512:{hex}{hex}"),
            format!("quay.io/ns/os@{hex}"),
            format!("@{digest}"),
            format!("quay.io/ns/os@{digest}0"),
            format!("quay.io/ns/os@sha256:{}", hex.to_uppercase()),
            format!("quay.io/ns/os@sha256:{}g", &hex[1..]),
            format!("quay.io/ns/os@{digest}@{digest}"),
            format!("-quay.io/ns/os@{digest}"),
            format!("--authfile=/etc/shadow@{digest}"),
            format!("quay.io/ns/os x@{digest}"),
            format!("quay.io/ns/os\n@{digest}"),
            format!("docker://quay.io/ns/ös@{digest}"),
            format!("quay.io/ns/os@{digest} "),
        ] {
            assert_eq!(pinned(&image), None, "{image:?}");
        }
    }

    #[test]
    fn reads_the_device_type_of_an_image_from_the_labels_skopeo_prints() {
        let printed = |labels: Value| {
            json!({"Name": "quay.io/ns/os", "Labels": labels, "Layers": []})
                .to_string()
                .into_bytes()
        };
        assert_eq!(
            labelled(&printed(
                json!({"device.type": "demo-a", "containers.bootc": "1"})
            )),
            Some(Some("demo-a".into()))
        );
        // An image without the label, or without labels, names no type.
        assert_eq!(
            labelled(&printed(json!({"containers.bootc": "1"}))),
            Some(None)
        );
        assert_eq!(labelled(&printed(json!(null))), Some(None));
        assert_eq!(labelled(br#"{"Name": "quay.io/ns/os"}"#), Some(None));
        // What is not skopeo's answer was not read.
        assert_eq!(labelled(&printed(json!(["device.type"]))), None);
        assert_eq!(labelled(&printed(json!({"device.type": 5}))), None);
        assert_eq!(labelled(b""), None);
        assert_eq!(labelled(b"x"), None);
        assert_eq!(labelled(b"[]"), None);
    }
}
