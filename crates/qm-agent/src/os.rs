//! The OS image: what the QM agent asks the host agent for when the desired
//! state names one, and what the inventory says of the update.
//!
//! With every round of its questions to the host agent ([`crate::host`]) the
//! agent compares the OS image of the desired state with the host's status:
//! the images `bootc` names, the update the host agent tells, and the image
//! it left again. An image that is not there yet is asked for with one
//! request, stage, or roll back when it is the rollback image; once the host
//! agent tells it as ready, and the device's update mode is `automatic`, the
//! next request is activate. A round sends one request at most, and none for
//! an image that is booted, being staged, or the one the host left again.
//!
//! Nothing reaches the host agent unchecked: a reference that is not pinned
//! by digest ([`pinned`]) is not sent, and is told as `Failed`, reason
//! `not-pinned`. The host agent checks again, and it alone decides what is
//! staged.
//!
//! What a round found is a [`Report`]: the update as the inventory says it,
//! and the change of the desired state it was worked out for, so that an
//! inventory names a change only with the OS update of that change in it.

use hostlink::{Link, Os, OsUpdate, OsUpdateState, Status, NOT_PINNED};
use serde::Serialize;
use serde_json::json;
use tokio::sync::watch;
use up_rust::communication::ServiceInvocationError;

use crate::desired::{DesiredState, UpdateMode};

/// Where the OS update stands, as the inventory says it: the states the
/// host agent tells, and `AwaitingApproval` for an image that is staged
/// while the device holds the reboot.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
pub enum UpdateState {
    Staging,
    ReadyToActivate,
    Activating,
    Updated,
    Failed,
    RolledBack,
    AwaitingApproval,
}

/// What the inventory says of the OS update.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Update {
    pub state: UpdateState,
    /// The image's digest; none for a reference that names none.
    pub digest: Option<String>,
    /// Why the update failed or the host left the image again.
    pub reason: Option<String>,
    /// The checks that failed after the reboot into the image.
    pub failed_checks: Vec<String>,
}

impl Update {
    /// The update as the host agent tells it. An image that is ready is
    /// awaiting approval while the device holds the reboot.
    fn told(update: &OsUpdate, holds: bool) -> Update {
        let state = match update.state {
            OsUpdateState::Staging => UpdateState::Staging,
            OsUpdateState::ReadyToActivate if holds => UpdateState::AwaitingApproval,
            OsUpdateState::ReadyToActivate => UpdateState::ReadyToActivate,
            OsUpdateState::Activating => UpdateState::Activating,
            OsUpdateState::Updated => UpdateState::Updated,
            OsUpdateState::Failed => UpdateState::Failed,
            OsUpdateState::RolledBack => UpdateState::RolledBack,
        };
        Update {
            state,
            digest: Some(update.digest.clone()),
            reason: update.reason.clone(),
            failed_checks: update.failed_checks.clone(),
        }
    }

    /// The update to the image of `digest` in `state`, with no reason.
    fn of(state: UpdateState, digest: &str) -> Update {
        Update {
            state,
            digest: Some(digest.into()),
            reason: None,
            failed_checks: Vec::new(),
        }
    }

    /// An update that failed for `reason` before the host agent took it.
    fn failed(digest: Option<&str>, reason: &str) -> Update {
        Update {
            state: UpdateState::Failed,
            digest: digest.map(Into::into),
            reason: Some(reason.into()),
            failed_checks: Vec::new(),
        }
    }
}

/// The OS update, and the change of the desired state it was worked out
/// for: 0 before any.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Report {
    pub change: u64,
    pub os_update: Option<Update>,
}

/// A request the host agent refused: the image it was for, and the
/// refusal's message.
struct Refused {
    digest: String,
    reason: String,
}

/// Asks the host agent for the OS image a desired state names, one look at
/// its status after the other, and says where the update stands.
pub struct Driver {
    reports: watch::Sender<Report>,
    /// What the host agent refused, until the desired state names another
    /// image or is taken in again.
    refused: Option<Refused>,
    /// Whether a desired state was taken in since the last look.
    anew: bool,
}

impl Default for Driver {
    fn default() -> Driver {
        Driver::new()
    }
}

impl Driver {
    /// A driver that has reported nothing yet.
    #[must_use]
    pub fn new() -> Driver {
        Driver {
            reports: watch::Sender::new(Report::default()),
            refused: None,
            anew: false,
        }
    }

    /// Where the reports are read as they change.
    #[must_use]
    pub fn reports(&self) -> watch::Receiver<Report> {
        self.reports.subscribe()
    }

    /// Notes that a desired state was taken in, the same one or another:
    /// the next look asks anew for an image whose update failed or was
    /// refused. Without it such an image is not asked for with every look.
    pub fn taken_in(&mut self) {
        self.anew = true;
    }

    /// One look: compares the OS image `desired` names with `status`, which
    /// the host agent just answered over `link`, sends the one request that
    /// is due, if any, and reports where the update stands.
    ///
    /// The image is staged, or queued with roll back when it is the
    /// rollback image, unless it is booted, the host agent already tells an
    /// update of it, or it is the image the host left again. An image the
    /// host agent tells as ready is activated in the update mode
    /// `automatic`, and reported as awaiting approval in `safe`. While the
    /// host agent stages or activates another image nothing is asked: that
    /// update is reported until it ends. A request the host agent refuses
    /// is reported as failed with the refusal's message.
    pub async fn drive(
        &mut self,
        link: &Link,
        status: &Status,
        desired: Option<&DesiredState>,
    ) -> Report {
        let anew = std::mem::take(&mut self.anew);
        let report = match desired {
            None => {
                self.refused = None;
                Report {
                    change: 0,
                    os_update: under_way(status),
                }
            }
            Some(desired) => Report {
                change: desired.change,
                os_update: self.work_out(link, status, desired, anew).await,
            },
        };
        self.tell(&report);
        report
    }

    /// What can be said of `desired` while the host agent is silent: that
    /// there is nothing to do for a desired state without an OS image, and
    /// that a reference that is not pinned failed. For any other image the
    /// report stays the one of the last look, with the change it was worked
    /// out for.
    pub fn silent(&mut self, desired: Option<&DesiredState>) -> Report {
        let last = self.reports.borrow().clone();
        let report = match desired {
            None => Report::default(),
            Some(desired) => match desired.os_image.as_deref() {
                None => Report {
                    change: desired.change,
                    os_update: None,
                },
                Some(image) if pinned(image).is_none() => Report {
                    change: desired.change,
                    os_update: Some(Update::failed(None, NOT_PINNED)),
                },
                Some(_) => Report {
                    change: last.change.min(desired.change),
                    os_update: last.os_update,
                },
            },
        };
        self.tell(&report);
        report
    }

    /// Tells the report to whoever reads the reports, and the log, when it
    /// changed.
    fn tell(&self, report: &Report) {
        self.reports.send_if_modified(|told| {
            if told == report {
                return false;
            }
            if told.os_update != report.os_update {
                hostlink::log(
                    "info",
                    "os-update",
                    json!({"change": report.change, "os_update": report.os_update}),
                );
            }
            *told = report.clone();
            true
        });
    }

    /// The look of [`Driver::drive`] for a desired state.
    async fn work_out(
        &mut self,
        link: &Link,
        status: &Status,
        desired: &DesiredState,
        anew: bool,
    ) -> Option<Update> {
        let Some(image) = desired.os_image.as_deref() else {
            self.refused = None;
            return under_way(status);
        };
        let Some(digest) = pinned(image) else {
            self.refused = None;
            return Some(Update::failed(None, NOT_PINNED));
        };
        if anew
            || self
                .refused
                .as_ref()
                .is_some_and(|refused| refused.digest != digest)
        {
            self.refused = None;
        }
        let holds = desired.update_mode == UpdateMode::Safe;
        // What the host agent tells of this image, if anything.
        let told = status
            .os_update
            .as_ref()
            .filter(|update| update.digest == digest);
        let shown = || told.map(|update| Update::told(update, holds));
        let (booted, rollback) = match &status.os {
            Os::Images {
                booted, rollback, ..
            } => (
                booted.as_ref().map(|image| image.digest.as_str()),
                rollback.as_ref().map(|image| image.digest.as_str()),
            ),
            // Without the images nobody knows whether this one is booted:
            // nothing is asked for.
            Os::Unknown { reason, .. } => {
                return shown().or_else(|| Some(Update::failed(Some(digest), reason)));
            }
        };
        if booted == Some(digest) {
            return shown();
        }
        if status.rolled_back_digest.as_deref() == Some(digest) {
            return told
                .filter(|update| update.state == OsUpdateState::RolledBack)
                .map(|update| Update::told(update, holds))
                .or_else(|| Some(Update::of(UpdateState::RolledBack, digest)));
        }
        if let Some(refused) = &self.refused {
            return Some(Update::failed(Some(digest), &refused.reason));
        }
        match told.map(|update| update.state) {
            Some(OsUpdateState::ReadyToActivate) if !holds => {
                hostlink::log("info", "os-activate", json!({"digest": digest}));
                return match link.activate(digest).await {
                    // The host agent tells the reboot with its next status.
                    Ok(_) => shown(),
                    Err(err) => self.refuse("activate", digest, &err).or_else(shown),
                };
            }
            // The host agent gave the image up: it is asked again only for
            // a desired state that was taken in since.
            Some(OsUpdateState::Failed) if anew => {}
            Some(_) => return shown(),
            None => {}
        }
        // One image at a time: the host agent refuses another while it is
        // busy, so it is asked once it is not.
        if let Some(other) = under_way(status) {
            return Some(other);
        }
        let (operation, asked) = if rollback == Some(digest) {
            hostlink::log("info", "os-roll-back", json!({"digest": digest}));
            ("roll-back", link.roll_back().await)
        } else {
            hostlink::log(
                "info",
                "os-stage",
                json!({"image": image, "digest": digest}),
            );
            ("stage", link.stage(image).await)
        };
        match asked {
            Ok(update) => Some(Update::told(&update, holds)),
            // A request that was not answered is sent again with the next
            // look; until then the image is on its way.
            Err(err) => self
                .refuse(operation, digest, &err)
                .or_else(|| Some(Update::of(UpdateState::Staging, digest))),
        }
    }

    /// Takes the host agent's refusal of a request for the image of
    /// `digest`: the update failed, for the reason the refusal names. None
    /// for a request that was not answered at all, which is no refusal.
    fn refuse(
        &mut self,
        operation: &str,
        digest: &str,
        err: &ServiceInvocationError,
    ) -> Option<Update> {
        let Some(reason) = refusal(err) else {
            hostlink::log(
                "warn",
                "os-request-unanswered",
                json!({"operation": operation, "digest": digest}),
            );
            return None;
        };
        hostlink::log(
            "warn",
            "os-request-refused",
            json!({"operation": operation, "digest": digest, "reason": reason}),
        );
        let failed = Update::failed(Some(digest), &reason);
        self.refused = Some(Refused {
            digest: digest.into(),
            reason,
        });
        Some(failed)
    }
}

/// The update the host agent is busy with, whatever image it is of: one it
/// stages or activates.
fn under_way(status: &Status) -> Option<Update> {
    status
        .os_update
        .as_ref()
        .filter(|update| {
            matches!(
                update.state,
                OsUpdateState::Staging | OsUpdateState::Activating
            )
        })
        .map(|update| Update::told(update, false))
}

/// The message of a refusal; none for a request that was not answered in
/// its time.
fn refusal(err: &ServiceInvocationError) -> Option<String> {
    use ServiceInvocationError as E;
    match err {
        E::DeadlineExceeded => None,
        E::AlreadyExists(message)
        | E::FailedPrecondition(message)
        | E::Internal(message)
        | E::InvalidArgument(message)
        | E::NotFound(message)
        | E::PermissionDenied(message)
        | E::ResourceExhausted(message)
        | E::Unavailable(message)
        | E::Unimplemented(message) => Some(message.clone()),
        E::RpcError(status) => Some(status.get_message()),
        E::Unauthenticated => Some("unauthenticated".into()),
    }
}

/// The digest of an image reference that is pinned,
/// `<repository>@sha256:<64 hex>`; `None` for every other reference.
///
/// The repository is letters, digits, `.`, `_`, `-`, `/` and `:`, the first
/// a letter or a digit, and the digest's 64 characters are `0-9` and `a-f`:
/// what the host agent takes, which checks the reference again.
#[must_use]
pub fn pinned(image: &str) -> Option<&str> {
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_reference_is_pinned_only_by_a_whole_sha256_digest_of_a_plain_repository() {
        let hex = "ab".repeat(32);
        let digest = format!("sha256:{hex}");
        for repository in ["quay.io/ns/os", "10.0.2.2:5000/e2e/demo-a-os", "os_1.x-y"] {
            let image = format!("{repository}@{digest}");
            assert_eq!(pinned(&image), Some(digest.as_str()), "{image}");
        }
        for image in [
            "quay.io/ns/os:latest".to_string(),
            "quay.io/ns/os".to_string(),
            String::new(),
            format!("@{digest}"),
            "quay.io/ns/os@sha256:abc".to_string(),
            format!("quay.io/ns/os@sha256:{hex}0"),
            format!("quay.io/ns/os@sha256:{}", hex.to_uppercase()),
            format!("quay.io/ns/os@md5:{hex}"),
            format!("quay.io/ns/os x@{digest}"),
            format!("--help@{digest}"),
            format!("quay.io/ns/os@{digest}@{digest}"),
        ] {
            assert_eq!(pinned(&image), None, "{image:?}");
        }
    }
}
