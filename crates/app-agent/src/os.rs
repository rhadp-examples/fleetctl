//! The OS image: what the app agent asks the host agent for when the desired
//! state names one, and what the inventory says of the update.
//!
//! With every round of its questions to the host agent ([`crate::host`]) the
//! agent compares the OS image of the desired state with the host's status:
//! the images `bootc` names, the update the host agent tells, and the image
//! it left again. An image that is not there yet is asked for with one
//! request, stage, or roll back when it is the rollback image; once the host
//! agent tells it as ready, the next request is activate, which is sent
//! again with a later round when the host agent refused it and still tells
//! the image as ready. A device in the update mode `safe` holds that request
//! until the operator and the device approve the reboot (see
//! [`crate::approval`]): the image stays staged, in `AwaitingApproval`, or in
//! `Denied` once the operator denied it, and each round decides anew with
//! the desired state and the signals of that round. A round sends
//! one request at most, and none for an image that is booted, being staged,
//! or the one the host left again.
//!
//! A desired state that names no image, or the booted one, wants nothing
//! queued for the next boot. While the host still has an image queued then,
//! one it staged or the rollback image, for a desired state from before, the
//! request of the round is drop: a reboot would else boot an image nobody
//! asks for any more.
//!
//! Nothing reaches the host agent unchecked: a reference that is not pinned
//! by digest ([`hostlink::pinned`]) is not sent, and is told as `Failed`,
//! reason `not-pinned`. The host agent checks again, and it alone decides
//! what is staged.
//!
//! A desired state an operator forced holds nothing back but a reboot the
//! operator denied. The image whose reboot was asked for so is kept in the
//! file [`FORCED`] of the state directory, and its update is told as forced
//! for as long as the desired state names it, also by the agent that starts
//! after the reboot.
//!
//! What a round found is a [`Report`]: the update as the inventory says it,
//! the reboot the device holds back, if it holds one, as the inventory lists
//! it under `changes`, and the change of the desired state it was worked out
//! for, so that an inventory names a change only with the OS update of that
//! change in it.

use std::path::Path;
use std::time::{Duration, Instant};

use hostlink::{pinned, Link, Os, OsUpdate, OsUpdateState, Status, NOT_PINNED, PULL_FAILED};
use serde::Serialize;
use serde_json::json;
use tokio::sync::watch;
use up_rust::communication::ServiceInvocationError;

use crate::approval::{self, Approvals, Change, Device};
use crate::desired::{DesiredState, UpdateMode};
use crate::registry::{Credentials, Refusal};
use crate::state::State;

/// Where the OS update stands, as the inventory says it: the states the
/// host agent tells, and `AwaitingApproval` or, after an operator denied the
/// reboot, `Denied` for an image that is staged while the device holds the
/// reboot.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "kebab-case")]
pub enum UpdateState {
    Staging,
    ReadyToActivate,
    Activating,
    Updated,
    Failed,
    RolledBack,
    AwaitingApproval,
    Denied,
}

impl From<approval::State> for UpdateState {
    /// The state of an update whose reboot is held back in `state`.
    fn from(state: approval::State) -> UpdateState {
        match state {
            approval::State::AwaitingApproval => UpdateState::AwaitingApproval,
            approval::State::Denied => UpdateState::Denied,
        }
    }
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
    /// Whether the reboot into the image was asked for without the
    /// approvals it needed, because an operator forced the desired state.
    /// The inventory names the key only while it is true.
    #[serde(skip_serializing_if = "std::ops::Not::not")]
    pub forced: bool,
}

impl Update {
    /// The update as the host agent tells it. An image that is ready is in
    /// the state `holds` names while the device holds the reboot.
    fn told(update: &OsUpdate, holds: Option<approval::State>) -> Update {
        let state = match update.state {
            OsUpdateState::Staging => UpdateState::Staging,
            OsUpdateState::ReadyToActivate => {
                holds.map_or(UpdateState::ReadyToActivate, Into::into)
            }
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
            forced: false,
        }
    }

    /// Whether the update is of an image whose reboot the device holds.
    fn waits(&self) -> bool {
        matches!(
            self.state,
            UpdateState::AwaitingApproval | UpdateState::Denied
        )
    }

    /// The update to the image of `digest` in `state`, with no reason.
    fn of(state: UpdateState, digest: &str) -> Update {
        Update {
            state,
            digest: Some(digest.into()),
            reason: None,
            failed_checks: Vec::new(),
            forced: false,
        }
    }

    /// An update that failed for `reason` before the host agent took it.
    fn failed(digest: Option<&str>, reason: &str) -> Update {
        Update {
            state: UpdateState::Failed,
            digest: digest.map(Into::into),
            reason: Some(reason.into()),
            failed_checks: Vec::new(),
            forced: false,
        }
    }
}

/// The OS update, the reboot the device holds back, and the change of the
/// desired state they were worked out for: 0 before any.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Report {
    pub change: u64,
    pub os_update: Option<Update>,
    /// The reboot into the image of the update, while the image is staged
    /// and the device holds the reboot back.
    pub pending: Option<Change>,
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
    /// The stage or roll back request the host agent refused, until the
    /// desired state names another image or is taken in again. A refused
    /// activate request is not kept.
    refused: Option<Refused>,
    /// Whether a desired state was taken in since the last look.
    anew: bool,
    /// Whether the host agent refused to drop what it has queued, until a
    /// desired state is taken in again.
    not_dropped: bool,
    /// The digest of the image whose reboot was asked for without the
    /// approvals it needed, because an operator forced the desired state,
    /// for as long as the desired state names that image.
    forced: Option<String>,
    /// Where `forced` is kept, so that the agent that starts after the
    /// reboot still says it; nowhere for a driver that keeps nothing.
    kept: Option<State>,
    /// Where the pull credential of a registry front is asked for; nowhere
    /// for a driver that stages every image without one.
    credentials: Option<Credentials>,
    /// When the credential endpoint last gave no answer to act on, until
    /// it gives one.
    not_given: Option<Instant>,
    /// The digest of the image whose stage was last asked for with a
    /// credential, until that stage is known to have failed to pull.
    logged_in: Option<String>,
}

/// The least time between two requests to a credential endpoint that gave
/// no answer to act on.
const ASK_AGAIN: Duration = Duration::from_secs(10);

/// The file of the state directory that holds the digest of the OS image
/// whose reboot was forced.
pub const FORCED: &str = "os-forced";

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
            not_dropped: false,
            forced: None,
            kept: None,
            credentials: None,
            not_given: None,
            logged_in: None,
        }
    }

    /// A driver that has reported nothing yet and keeps in `state_dir`
    /// which image's reboot was forced: it starts with what a driver before
    /// it kept there.
    #[must_use]
    pub fn keeping(state_dir: &Path) -> Driver {
        let kept = State::new(state_dir);
        let forced = kept
            .read(FORCED)
            .map(|digest| digest.trim().to_string())
            .filter(|digest| !digest.is_empty());
        Driver {
            forced,
            kept: Some(kept),
            ..Driver::new()
        }
    }

    /// The driver with where it asks for the pull credential of a registry
    /// front: an image of the front a desired state names is staged with
    /// it.
    #[must_use]
    pub fn with_credentials(self, credentials: Credentials) -> Driver {
        Driver {
            credentials: Some(credentials),
            ..self
        }
    }

    /// The credential a stage request for `image` carries: that of the
    /// front `desired` names, when the image is the front's, and none
    /// otherwise, as for a driver without credentials.
    ///
    /// # Errors
    ///
    /// What the look reports instead of asking for the stage. A front that
    /// refuses the device a credential fails the update with the reason
    /// `registry-<error>`, and is asked no more until a desired state is
    /// taken in. An endpoint that gives no answer to act on leaves the
    /// update on its way: the next look asks it again, once [`ASK_AGAIN`]
    /// has passed since this one did.
    async fn login(
        &mut self,
        desired: &DesiredState,
        image: &str,
        digest: &str,
    ) -> Result<Option<hostlink::Credential>, Update> {
        let Some((front, credentials)) = desired
            .front()
            .filter(|front| front.serves(image))
            .zip(self.credentials.clone())
        else {
            self.not_given = None;
            return Ok(None);
        };
        let staging = || Update::of(UpdateState::Staging, digest);
        if self.not_given.is_some_and(|at| at.elapsed() < ASK_AGAIN) {
            return Err(staging());
        }
        // The request waits for the network, for 30 s at most: beside the
        // agent's other work, not in its way.
        let url = front.credential_url;
        let asked = tokio::task::spawn_blocking(move || credentials.get(&url)).await;
        match asked {
            Ok(Ok(credential)) => {
                self.not_given = None;
                self.logged_in = Some(digest.into());
                Ok(Some(hostlink::Credential {
                    username: credential.username,
                    password: credential.password,
                }))
            }
            Ok(Err(Refusal::Refused(reason))) => {
                self.not_given = None;
                let reason = format!("registry-{reason}");
                hostlink::log(
                    "warn",
                    "os-stage-refused",
                    json!({"digest": digest, "reason": reason}),
                );
                let update = Update::failed(Some(digest), &reason);
                self.refused = Some(Refused {
                    digest: digest.into(),
                    reason,
                });
                Err(update)
            }
            Ok(Err(Refusal::Unavailable)) | Err(_) => {
                self.not_given = Some(Instant::now());
                Err(staging())
            }
        }
    }

    /// Notes the image whose reboot was forced, or that none is any more,
    /// and keeps it.
    fn note_forced(&mut self, digest: Option<&str>) {
        if self.forced.as_deref() == digest {
            return;
        }
        self.forced = digest.map(Into::into);
        let Some(kept) = &self.kept else {
            return;
        };
        match digest {
            Some(digest) => {
                if let Err(reason) = kept.write(FORCED, digest) {
                    hostlink::log("warn", "os-forced-not-kept", json!({"reason": reason}));
                }
            }
            None => kept.remove(FORCED),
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
    /// `automatic`. In `safe` it is activated once the operator, in
    /// `desired`, and the device, whose approval in the signals of this
    /// round is `device`, both approve the reboot, and until then reported
    /// as awaiting approval, or as denied, with the reboot as the change
    /// that is held. While the
    /// host agent stages or activates another image nothing is asked: that
    /// update is reported until it ends. A request the host agent refuses
    /// is reported as failed with the refusal's message. A refused stage or
    /// roll back request is reported so, and not sent again, until a
    /// desired state is taken in; a refused activate request is reported so
    /// by this look alone, and sent again by the next one that finds the
    /// image still ready. A desired state that carries force has the image
    /// activated without either approval, unless the operator denied the
    /// reboot; the update of an image that was activated so is reported as
    /// forced for as long as the desired state names the image.
    ///
    /// For a desired state that names no image, or the booted one, the host
    /// agent is asked to drop what it still has queued for the next boot. A
    /// refused drop request is logged, and not sent again until a desired
    /// state is taken in.
    pub async fn drive(
        &mut self,
        link: &Link,
        status: &Status,
        desired: Option<&DesiredState>,
        device: Device,
    ) -> Report {
        let anew = std::mem::take(&mut self.anew);
        let report = match desired {
            None => {
                self.refused = None;
                Report {
                    change: 0,
                    os_update: under_way(status),
                    pending: None,
                }
            }
            Some(desired) => {
                let wanted = desired.os_image.as_deref().and_then(pinned);
                if self.forced.is_some() && self.forced.as_deref() != wanted {
                    self.note_forced(None);
                }
                let (held, forces) = held(desired, device);
                let mut os_update = self
                    .work_out(link, status, desired, anew, held.as_ref(), forces)
                    .await;
                if let Some(update) = &mut os_update {
                    update.forced = self.forced.is_some() && update.digest == self.forced;
                }
                // The reboot is pending only once the image is staged.
                let waits = os_update.as_ref().is_some_and(Update::waits);
                Report {
                    change: desired.change,
                    os_update,
                    pending: held.filter(|_| waits),
                }
            }
        };
        self.tell(&report);
        report
    }

    /// What can be said of `desired` while the host agent is silent: that
    /// there is nothing to do for a desired state without an OS image, and
    /// that a reference that is not pinned failed. For any other image the
    /// report stays the one of the last look, with the change it was worked
    /// out for. A reboot that look held stays held, whatever `desired`
    /// carries of the operator, force included: the device's approval cannot
    /// be read, and the host agent cannot be asked for the reboot.
    pub fn silent(&mut self, desired: Option<&DesiredState>) -> Report {
        let last = self.reports.borrow().clone();
        let report = match desired {
            None => Report::default(),
            Some(desired) => match desired.os_image.as_deref() {
                None => Report {
                    change: desired.change,
                    os_update: None,
                    pending: None,
                },
                Some(image) if pinned(image).is_none() => Report {
                    change: desired.change,
                    os_update: Some(Update::failed(None, NOT_PINNED)),
                    pending: None,
                },
                Some(image) => {
                    let (now, forced) = held(desired, Device::Unavailable);
                    let same = pinned(image).map(approval::os_id);
                    let pending = last.pending.and_then(|was| match now {
                        Some(now) => Some(now).filter(|now| now.id == was.id),
                        // Force lets the reboot go, but nobody can be asked
                        // for it: it stays listed as the last look left it.
                        None if forced && same.as_deref() == Some(was.id.as_str()) => Some(was),
                        None => None,
                    });
                    let os_update = match (&pending, last.os_update) {
                        (Some(change), Some(update)) => Some(Update {
                            state: change.state.into(),
                            ..update
                        }),
                        (_, update) => update,
                    };
                    Report {
                        change: last.change.min(desired.change),
                        os_update,
                        pending,
                    }
                }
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

    /// The look of [`Driver::drive`] for a desired state, with the reboot
    /// into its image as it is `held` back, if it is, and whether it goes
    /// on only because the desired state `forces` it: an image that is
    /// activated then is noted as forced.
    async fn work_out(
        &mut self,
        link: &Link,
        status: &Status,
        desired: &DesiredState,
        anew: bool,
        held: Option<&Change>,
        forces: bool,
    ) -> Option<Update> {
        if anew {
            self.not_dropped = false;
        }
        let Some(image) = desired.os_image.as_deref() else {
            self.refused = None;
            self.drop_queued(link, status).await;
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
        let holds = held.map(|change| change.state);
        // What the host agent tells of this image, if anything.
        let told = status
            .os_update
            .as_ref()
            .filter(|update| update.digest == digest);
        // A stage that was asked for with a credential and failed to pull
        // may have failed for the credential: the next one asks for
        // another.
        if self.logged_in.as_deref() == Some(digest)
            && told.is_some_and(|update| {
                update.state == OsUpdateState::Failed
                    && update.reason.as_deref() == Some(PULL_FAILED)
            })
        {
            self.logged_in = None;
            if let Some(credentials) = &self.credentials {
                credentials.forget();
            }
        }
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
            self.drop_queued(link, status).await;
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
            Some(OsUpdateState::ReadyToActivate) if holds.is_none() => {
                hostlink::log("info", "os-activate", json!({"digest": digest}));
                return match link.activate(digest).await {
                    // The host agent tells the reboot with its next status.
                    Ok(_) => {
                        if forces {
                            self.note_forced(Some(digest));
                        }
                        shown()
                    }
                    // A refusal to activate is told for this look only:
                    // while the image stays ready the next look asks again.
                    Err(err) => refused("activate", digest, &err)
                        .map(|refused| Update::failed(Some(digest), &refused.reason))
                        .or_else(shown),
                };
            }
            // The host agent gave the image up: it is asked again only for
            // a desired state that was taken in since, and then for as long
            // as the front's credential endpoint gives none to ask with.
            Some(OsUpdateState::Failed) if anew || self.not_given.is_some() => {}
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
            let credential = match self.login(desired, image, digest).await {
                Ok(credential) => credential,
                Err(update) => return Some(update),
            };
            ("stage", link.stage_with(image, credential.as_ref()).await)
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

    /// Asks the host agent to drop what it has queued for the next boot,
    /// when its status names something: a staged image, or an image it
    /// tells as ready to activate, which is the rollback image once that is
    /// queued. Nothing is asked while the host agent stages or activates an
    /// image, and nothing after a refusal, until a desired state is taken
    /// in again; a request that was not answered is sent again with the
    /// next look.
    async fn drop_queued(&mut self, link: &Link, status: &Status) {
        if self.not_dropped || under_way(status).is_some() {
            return;
        }
        let staged = match &status.os {
            Os::Images {
                staged: Some(image),
                ..
            } => Some(image.digest.as_str()),
            _ => None,
        };
        let ready = status
            .os_update
            .as_ref()
            .filter(|update| update.state == OsUpdateState::ReadyToActivate)
            .map(|update| update.digest.as_str());
        let Some(digest) = staged.or(ready) else {
            return;
        };
        hostlink::log("info", "os-drop", json!({"digest": digest}));
        if let Err(err) = link.drop_queued().await {
            self.not_dropped = refused("drop", digest, &err).is_some();
        }
    }

    /// Takes the host agent's refusal of a request to stage the image of
    /// `digest` or to roll back to it, and keeps it: the update failed, for
    /// the reason the refusal names, and the image is not asked for again
    /// with every look. None for a request that was not answered at all,
    /// which is no refusal.
    fn refuse(
        &mut self,
        operation: &str,
        digest: &str,
        err: &ServiceInvocationError,
    ) -> Option<Update> {
        let refused = refused(operation, digest, err)?;
        let failed = Update::failed(Some(digest), &refused.reason);
        self.refused = Some(refused);
        Some(failed)
    }
}

/// The host agent's refusal of a request for the image of `digest`, which
/// is logged. None for a request that was not answered at all, which is no
/// refusal, and is logged as that.
fn refused(operation: &str, digest: &str, err: &ServiceInvocationError) -> Option<Refused> {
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
    Some(Refused {
        digest: digest.into(),
        reason,
    })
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
        .map(|update| Update::told(update, None))
}

/// The reboot into the OS image `desired` names as a change the device
/// holds back, when it does: its update mode is `safe`, and the operator, in
/// `desired`, and the device, as `device` says, have not both approved it,
/// and `desired` does not carry force, or the operator denied the reboot.
/// None in the update mode `automatic`, and for a desired state that names
/// no image pinned by digest. Beside it, whether the reboot is not held only
/// because `desired` carries force.
fn held(desired: &DesiredState, device: Device) -> (Option<Change>, bool) {
    if desired.update_mode != UpdateMode::Safe {
        return (None, false);
    }
    let Some(digest) = desired.os_image.as_deref().and_then(pinned) else {
        return (None, false);
    };
    let approvals = Approvals::new(&desired.approvals, device).forcing(desired.force);
    (
        approvals.reboot(digest),
        approvals.forces(&approval::os_id(digest)),
    )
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
