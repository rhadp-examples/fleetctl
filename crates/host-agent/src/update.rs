//! The OS update the host agent was asked for, and how far it got.
//!
//! **Staging.** A stage request names an image. The host agent takes it only
//! when it is pinned by digest, `<repository>@sha256:<64 hex>`, and answers
//! at once; what follows runs beside the requests and shows in every status.
//! It reads the image's label `device.type` with `skopeo inspect --no-tags
//! docker://<image>`: without `--no-tags` skopeo also lists the repository's
//! tags, which a registry that serves pulls alone, as the registry front
//! does, refuses. Only an image built for the device type of the booted one
//! is staged, with `bootc switch <image>`, which pulls it and queues it for
//! the next boot without touching what runs. A label that cannot be read and
//! a switch that fails are each tried [`ATTEMPTS`] times in all, with a wait
//! before the second attempt and twice that before the third. A roll back
//! request queues the rollback image instead, with `bootc rollback`, and
//! nothing is pulled. Either way the state file then names the image as
//! queued: see below.
//!
//! **Dropping.** A drop request takes back what is queued for the next
//! boot, so that the host boots the image it runs. `bootc` has no command
//! for it; `bootc rollback` does it. Run once it undoes a rollback image
//! that is queued; run twice it drops a staged image, as the first run
//! discards the staged image and queues the rollback image, and the second
//! undoes that. A host without a rollback image can therefore not drop a
//! staged image, and the request is refused.
//!
//! **Activating.** An activate request names the digest that is ready. The
//! host agent writes that digest, the booted one and the id of the host's
//! boot to its state file ([`crate::state`]), answers, and only then asks
//! for the reboot. When the reboot cannot be asked for, the image is ready
//! to activate again and the file stays as it is: a reboot that comes all
//! the same is still one into an image that is checked.
//!
//! **After the reboot.** A host agent that starts with a digest it was about
//! to boot looks at the booted image. If it is another one, and the host's
//! boot is the one the file names, the host never rebooted: the image is
//! `ReadyToActivate` again when it is still the one bootc boots next, and
//! nothing is pending. If it is another one in another boot, or in one
//! whose id is not known, the image did not boot and the update is
//! `RolledBack` with the reason `boot-failed`; unless the booted image is
//! not the one from before either, which means another image took the
//! pending one's place before the reboot: then nothing is pending and
//! nothing was left. If it is that one, the host agent checks every [`POLL`], for the time it was
//! given from its start, that QM runs, that the app agent has asked it
//! something since the start, and that the last read status of the app agent
//! named no platform-bound app that is not healthy. Once all three hold the
//! update is `Updated`. If they do not when the time has ended, it queues
//! the image from before with `bootc rollback`, writes the failure to its
//! state file and asks for the reboot, by itself. The image it left is told
//! in every status and is not staged again until another image is `Updated`.
//!
//! **A boot nobody asked for.** A host can reboot with an image queued and
//! no activate request: the host agent did not ask for that boot, and it is
//! one into a new image all the same. A host agent that starts on the image
//! the state file names as queued therefore treats it as one it was about
//! to boot: the same check, and the same way back when it fails. One that
//! starts on another image tells the queued one as `ReadyToActivate` while
//! bootc still boots it next, and forgets it when it does not.
//!
//! Whatever a request says, the programs are run with these arguments and no
//! others, and the image is an argument only after its form was checked
//! here.

use std::future::Future;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, MutexGuard, PoisonError};
use std::time::Duration;

use hostlink::Dropped;
use hostlink::{
    pinned, Credential, Os, OsUpdate, OsUpdateState, Qm, APP_AGENT_NOT_CONNECTED, APP_UNHEALTHY,
    BAD_CREDENTIAL, BOOTC_UNAVAILABLE, BOOT_FAILED, BUSY, DROP_FAILED, HEALTH_CHECK_FAILED,
    NOT_PINNED, NOT_STAGED, NO_ROLLBACK_IMAGE, PULL_FAILED, QM_NOT_RUNNING, ROLLBACK_FAILED,
    ROLLED_BACK, TYPE_MISMATCH,
};
use serde_json::{json, Value};
use tokio::time::Instant;
use up_rust::communication::ServiceInvocationError;
use up_rust::{UCode, UStatus};

use crate::os::{run, Host};
use crate::state::{self, Kept, Pending, RolledBack};

/// How often a label is read, and how often an image is staged, before the
/// host agent gives up.
const ATTEMPTS: u32 = 3;

/// How long `skopeo` has to tell an image's labels.
const INSPECT_LIMIT: Duration = Duration::from_secs(60);

/// The label of an OS image that names the device type it was built for.
const DEVICE_TYPE_LABEL: &str = "device.type";

/// How long the host agent waits between two looks of its check after a
/// reboot, and before it tries again what the host's programs refused then.
const POLL: Duration = Duration::from_secs(2);

/// The name of a platform-bound app that the app agent told without one.
const UNNAMED: &str = "?";

/// The message of the refusal of an activate request whose record could not
/// be written: nothing reboots without it.
const STATE_NOT_WRITTEN: &str = "state-not-written";

/// The operations' names in the log.
const STAGE: &str = "stage";
const ACTIVATE: &str = "activate";
const ROLL_BACK: &str = "roll-back";
const DROP: &str = "drop";

/// What the host agent needs to update the OS, apart from the host's `bootc`
/// and `systemctl`.
pub struct Settings {
    /// The program that reads an image's labels.
    pub skopeo: PathBuf,
    /// The device type of the booted image, if the host holds one.
    pub device_type: Option<String>,
    /// The wait before the second attempt at a label or an image; the one
    /// before the third is twice as long.
    pub pull_retry: Duration,
    /// How long, from the host agent's start, an image has to pass the
    /// check after its reboot.
    pub post_boot: Duration,
    /// The directory of the state file.
    pub state_dir: PathBuf,
    /// The file that holds the id of the host's boot.
    pub boot_id_file: PathBuf,
    /// The file the credential of a stage is written into for as long as
    /// the stage runs: where `bootc` looks for one.
    pub auth_file: PathBuf,
}

/// What the host agent updates the OS with, the update it was last asked
/// for, and what it keeps across a reboot.
#[derive(Clone)]
pub struct Updates {
    inner: Arc<Inner>,
}

struct Inner {
    host: Arc<Host>,
    settings: Settings,
    state: Mutex<State>,
}

/// What changes while the host agent runs.
#[derive(Default)]
struct State {
    /// The update last asked for; `None` until one was.
    update: Option<OsUpdate>,
    /// What the state file holds.
    kept: Kept,
    /// Whether the app agent has asked anything since the start.
    asked: bool,
    /// The platform-bound apps the last read status named, each with
    /// whether it is healthy.
    apps: Vec<(String, bool)>,
    /// Whether a drop request is being answered: until `bootc` has
    /// answered, every request that changes the next boot is refused.
    dropping: bool,
}

/// The reboot an activate request is answered with: it is asked for once the
/// answer was sent.
pub struct Reboot {
    inner: Arc<Inner>,
    digest: String,
}

impl Reboot {
    /// Asks for the reboot. When the host's `systemctl` fails or does not
    /// answer, the image is ready to activate again, so that the next
    /// activate request asks anew. The state file still names the image as
    /// pending: the host may reboot all the same, and only a host agent
    /// that starts and sees what is booted knows what became of it.
    pub async fn ask(self) {
        hostlink::log("info", "rebooting", json!({"digest": self.digest}));
        let Err(why) = self.inner.host.reboot().await else {
            return;
        };
        hostlink::log(
            "error",
            "reboot-failed",
            json!({"digest": self.digest, "reason": why}),
        );
        self.inner.lock().update =
            Some(OsUpdate::new(OsUpdateState::ReadyToActivate, &self.digest));
    }
}

impl Updates {
    /// The updates of `host`, which has nothing to tell before
    /// [`Updates::resume`] has read the state file.
    pub fn new(host: Arc<Host>, settings: Settings) -> Updates {
        Updates {
            inner: Arc::new(Inner {
                host,
                settings,
                state: Mutex::new(State::default()),
            }),
        }
    }

    /// Takes up what the state file holds, at the host agent's start, from
    /// which the time of a check counts: see the module.
    pub async fn resume(&self) {
        let started = Instant::now();
        let kept = state::load(&self.inner.settings.state_dir);
        // The image the host agent was about to boot, or else the one it
        // had queued without being asked to boot it.
        let asked = kept.pending.is_some();
        let named = kept.pending.clone().or_else(|| kept.staged.clone());
        {
            let mut state = self.inner.lock();
            state.update = match &kept.pending {
                Some(pending) => Some(OsUpdate::new(OsUpdateState::Activating, &pending.digest)),
                None => told_of(kept.rolled_back.as_ref()),
            };
            state.kept = kept;
        }
        let Some(named) = named else {
            return;
        };
        let inner = Arc::clone(&self.inner);
        let look = move |inner: &Arc<Inner>, seen: &Seen| {
            if asked {
                inner.booted_with(&named, seen, started);
            } else {
                inner.queued_with(&named, seen, started);
            }
        };
        // Asked once before the first request is answered: a host whose
        // bootc answers tells at once what became of the image.
        if let Some(seen) = inner.seen().await {
            look(&inner, &seen);
            return;
        }
        tokio::spawn(async move {
            loop {
                tokio::time::sleep(POLL).await;
                if let Some(seen) = inner.seen().await {
                    look(&inner, &seen);
                    return;
                }
            }
        });
    }

    /// What a status tells of the OS update: the update last asked for and
    /// how far it got, and the digest of the image the host left again.
    ///
    /// `payload` is the read status request's, which counts as the app
    /// agent's sign of life and may name the platform-bound apps with their
    /// health, as `{"platform_apps": [{"name", "healthy"}]}`: both are read
    /// for the check after a reboot and for nothing else. A request without
    /// the list names no app, and an app that is not told as healthy is not.
    /// The answer is taken before the request counts, so that the request
    /// that lets a check pass is still answered with the check under way.
    pub fn told(&self, payload: Option<&[u8]>) -> (Option<OsUpdate>, Option<String>) {
        let mut state = self.inner.lock();
        let told = (
            state.update.clone(),
            state
                .kept
                .rolled_back
                .as_ref()
                .map(|left| left.digest.clone()),
        );
        state.asked = true;
        state.apps = apps(payload);
        told
    }

    /// Notes that the app agent asked something.
    pub fn asked(&self) {
        self.inner.lock().asked = true;
    }

    /// Answers a stage request with the payload `{"image": "<reference>"}`:
    /// the update as it stands once the request is taken.
    ///
    /// The payload may name a `credential`, `{"username", "password"}`, to
    /// log in at the image's registry with: it is kept in memory for the
    /// stage this request starts, and for nothing else. One that is
    /// neither left out nor null and does not fit an auth file
    /// ([`Credential::fits`]) is refused with `INVALID_ARGUMENT` and
    /// [`BAD_CREDENTIAL`].
    ///
    /// A reference that is not pinned by digest is refused with
    /// `INVALID_ARGUMENT` and [`NOT_PINNED`], and so is a payload that names
    /// no image. The image the host left again is refused with
    /// `FAILED_PRECONDITION` and [`ROLLED_BACK`]. A request for the image
    /// the last update is about is answered with that update and starts
    /// nothing, unless that update failed with [`PULL_FAILED`] or
    /// [`ROLLBACK_FAILED`], which starts it anew. A request for another
    /// image is refused with `ABORTED` and [`BUSY`] while one is being
    /// staged or activated, and otherwise replaces the update. Nothing is
    /// run before the answer.
    pub fn stage(&self, payload: Option<&[u8]>) -> Result<OsUpdate, ServiceInvocationError> {
        let named = named(payload, "image");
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
        let Ok(credential) = credential(payload) else {
            // Nothing of what was sent as a credential is logged.
            hostlink::log(
                "warn",
                "refused",
                json!({"operation": STAGE, "reason": BAD_CREDENTIAL, "image": image}),
            );
            return Err(ServiceInvocationError::InvalidArgument(
                BAD_CREDENTIAL.into(),
            ));
        };

        let staging = OsUpdate::new(OsUpdateState::Staging, digest);
        {
            let mut state = self.inner.lock();
            state.refuse_rolled_back(STAGE, digest)?;
            match state.update.as_ref() {
                Some(last) if last.digest == digest && !tried_in_vain(last) => {
                    return Ok(last.clone());
                }
                _ => state.refuse_while_busy(STAGE, digest)?,
            }
            state.update = Some(staging.clone());
        }
        hostlink::log("info", "staging", json!({"image": image, "digest": digest}));
        let inner = Arc::clone(&self.inner);
        let (image, digest) = (image.to_string(), digest.to_string());
        // Only one such task runs at a time: until it has set the update's
        // end, every other image is refused and this one starts nothing.
        tokio::spawn(async move {
            let ended = inner.stage(&image, &digest, credential.as_ref()).await;
            inner.lock().update = Some(ended);
        });
        Ok(staging)
    }

    /// Answers an activate request with the payload
    /// `{"digest": "<digest>"}`: the update, now `Activating`, and the
    /// reboot to ask for once the answer was sent.
    ///
    /// Only the digest that is `ReadyToActivate` is activated: any other, a
    /// payload that names none, and a request while nothing is ready are
    /// refused with `FAILED_PRECONDITION` and [`NOT_STAGED`]. Before the
    /// answer the state file holds the digest, the booted one and the id of
    /// the host's boot; a host whose `bootc` does not tell the booted image
    /// is refused with `UNAVAILABLE` and [`BOOTC_UNAVAILABLE`], and one
    /// whose file cannot be written with `INTERNAL`, and the image stays
    /// ready. A request for the digest that is already `Activating` is
    /// answered with that update and no second reboot.
    pub async fn activate(
        &self,
        payload: Option<&[u8]>,
    ) -> Result<(OsUpdate, Option<Reboot>), ServiceInvocationError> {
        let named = named(payload, "digest");
        let activating = {
            let mut state = self.inner.lock();
            state.refuse_while_dropping(ACTIVATE)?;
            let last = state
                .update
                .as_ref()
                .filter(|last| Some(last.digest.as_str()) == named.as_deref());
            match last {
                Some(last) if last.state == OsUpdateState::Activating => {
                    return Ok((last.clone(), None));
                }
                Some(last) if last.state == OsUpdateState::ReadyToActivate => {}
                _ => {
                    hostlink::log(
                        "warn",
                        "refused",
                        json!({
                            "operation": ACTIVATE,
                            "reason": NOT_STAGED,
                            "digest": named,
                            "update": state.update,
                        }),
                    );
                    return Err(ServiceInvocationError::FailedPrecondition(
                        NOT_STAGED.into(),
                    ));
                }
            }
            // From here on a second request for the digest starts nothing.
            let activating = OsUpdate::new(
                OsUpdateState::Activating,
                named.as_deref().unwrap_or_default(),
            );
            state.update = Some(activating.clone());
            activating
        };
        let digest = activating.digest.clone();
        let ready = OsUpdate::new(OsUpdateState::ReadyToActivate, &digest);

        let Some(Seen { booted, .. }) = self.inner.seen().await else {
            self.inner.lock().update = Some(ready);
            hostlink::log(
                "warn",
                "refused",
                json!({"operation": ACTIVATE, "reason": BOOTC_UNAVAILABLE, "digest": digest}),
            );
            return Err(ServiceInvocationError::Unavailable(
                BOOTC_UNAVAILABLE.into(),
            ));
        };
        {
            let mut state = self.inner.lock();
            let before = state.kept.clone();
            let kept = Kept {
                pending: Some(Pending {
                    digest: digest.clone(),
                    booted_digest: booted.clone(),
                    boot_id: boot_id(&self.inner.settings.boot_id_file),
                }),
                rolled_back: before.rolled_back.clone(),
                // From here on the image is one the host agent was asked
                // to boot.
                staged: None,
            };
            if !self.inner.keep(&mut state, kept) {
                // Without the record the host agent would not know after
                // the reboot what it had meant to boot. The file is the one
                // from before, and so is what the host agent holds of it.
                state.kept = before;
                state.update = Some(ready);
                return Err(ServiceInvocationError::Internal(STATE_NOT_WRITTEN.into()));
            }
        }
        hostlink::log(
            "info",
            "activating",
            json!({"digest": digest, "booted_digest": booted}),
        );
        let reboot = Reboot {
            inner: Arc::clone(&self.inner),
            digest,
        };
        Ok((activating, Some(reboot)))
    }

    /// Answers a roll back request: the update to the rollback image, which
    /// `bootc rollback` has queued and an activate request boots.
    ///
    /// A host without a rollback image is refused with `FAILED_PRECONDITION`
    /// and [`NO_ROLLBACK_IMAGE`], one whose rollback image is the image it
    /// left again with `FAILED_PRECONDITION` and [`ROLLED_BACK`], and a
    /// request while an image is being staged or activated with `ABORTED`
    /// and [`BUSY`]. A request while the rollback image is already ready to
    /// activate is answered with that update and queues nothing: a second
    /// `bootc rollback` would undo the first. So is one that finds the
    /// rollback image queued in bootc's own status, as after a restart of
    /// the host agent, which has forgotten its update: it is answered
    /// `ReadyToActivate` and nothing is run. A `bootc` that fails leaves
    /// the update `Failed` with [`ROLLBACK_FAILED`], and the next request
    /// tries again.
    pub async fn roll_back(&self) -> Result<OsUpdate, ServiceInvocationError> {
        let (os, queued) = self.inner.host.os_and_queue().await;
        let digest = match os {
            Os::Images {
                rollback: Some(image),
                ..
            } => image.digest,
            Os::Images { rollback: None, .. } => {
                hostlink::log(
                    "warn",
                    "refused",
                    json!({"operation": ROLL_BACK, "reason": NO_ROLLBACK_IMAGE}),
                );
                return Err(ServiceInvocationError::FailedPrecondition(
                    NO_ROLLBACK_IMAGE.into(),
                ));
            }
            Os::Unknown { .. } => {
                hostlink::log(
                    "warn",
                    "refused",
                    json!({"operation": ROLL_BACK, "reason": BOOTC_UNAVAILABLE}),
                );
                return Err(ServiceInvocationError::Unavailable(
                    BOOTC_UNAVAILABLE.into(),
                ));
            }
        };
        {
            let mut state = self.inner.lock();
            state.refuse_while_busy(ROLL_BACK, &digest)?;
            state.refuse_rolled_back(ROLL_BACK, &digest)?;
            match state.update.as_ref() {
                Some(last)
                    if last.digest == digest && last.state == OsUpdateState::ReadyToActivate =>
                {
                    return Ok(last.clone());
                }
                // What a host agent that ran before has queued: this one
                // knows of it from bootc alone.
                _ if queued => {
                    hostlink::log(
                        "info",
                        "rollback-queued",
                        json!({"digest": digest, "already": true}),
                    );
                    let ready = OsUpdate::new(OsUpdateState::ReadyToActivate, &digest);
                    state.update = Some(ready.clone());
                    return Ok(ready);
                }
                // Until bootc has answered, every other request finds the
                // host agent busy with this image.
                _ => state.update = Some(OsUpdate::new(OsUpdateState::Staging, &digest)),
            }
        }
        let ended = match self.inner.host.rollback().await {
            Ok(()) => {
                hostlink::log("info", "rollback-queued", json!({"digest": digest}));
                self.inner.queued(&digest).await;
                OsUpdate::new(OsUpdateState::ReadyToActivate, &digest)
            }
            Err(why) => {
                hostlink::log(
                    "warn",
                    ROLLBACK_FAILED,
                    json!({"digest": digest, "reason": why}),
                );
                OsUpdate::failed(&digest, ROLLBACK_FAILED)
            }
        };
        self.inner.lock().update = Some(ended.clone());
        Ok(ended)
    }

    /// Answers a drop request: the digest of the image that was queued for
    /// the next boot and no longer is, none when nothing was queued.
    ///
    /// A rollback image that is queued is taken back with one
    /// `bootc rollback`, a staged image with two: see the module. A host
    /// with a staged image and no rollback image is refused with
    /// `FAILED_PRECONDITION` and [`NO_ROLLBACK_IMAGE`], and the image stays
    /// queued and named in the state file, so that a boot into it is
    /// checked. A request while an image is being staged or activated, or
    /// while another drop request is being answered, is refused with
    /// `ABORTED` and [`BUSY`]; a host whose `bootc` does not tell its images
    /// with `UNAVAILABLE` and [`BOOTC_UNAVAILABLE`]; and a `bootc rollback`
    /// that fails with `INTERNAL` and [`DROP_FAILED`], after which the state
    /// file names what bootc then boots next. Once the image is dropped,
    /// the update of it, if the host agent told one, is no longer told.
    pub async fn drop_queued(&self) -> Result<Dropped, ServiceInvocationError> {
        {
            let mut state = self.inner.lock();
            state.refuse_while_busy(DROP, "")?;
            state.dropping = true;
        }
        let answer = self.inner.drop_queued().await;
        self.inner.lock().dropping = false;
        answer
    }
}

impl State {
    /// Refuses a request for the image of `digest` while another update is
    /// being staged or activated.
    fn refuse_while_busy(
        &self,
        operation: &str,
        digest: &str,
    ) -> Result<(), ServiceInvocationError> {
        self.refuse_while_dropping(operation)?;
        let Some(last) = self.update.as_ref().filter(|last| {
            matches!(
                last.state,
                OsUpdateState::Staging | OsUpdateState::Activating
            )
        }) else {
            return Ok(());
        };
        hostlink::log(
            "warn",
            "refused",
            json!({
                "operation": operation,
                "reason": BUSY,
                "digest": digest,
                "state": last.state,
                "busy_with": last.digest,
            }),
        );
        Err(ServiceInvocationError::RpcError(UStatus::fail_with_code(
            UCode::ABORTED,
            BUSY,
        )))
    }

    /// Refuses a request while a drop request is being answered.
    fn refuse_while_dropping(&self, operation: &str) -> Result<(), ServiceInvocationError> {
        if !self.dropping {
            return Ok(());
        }
        hostlink::log(
            "warn",
            "refused",
            json!({"operation": operation, "reason": BUSY, "busy_with": DROP}),
        );
        Err(ServiceInvocationError::RpcError(UStatus::fail_with_code(
            UCode::ABORTED,
            BUSY,
        )))
    }

    /// Refuses a request for the image of `digest` when it is the one the
    /// host left again.
    fn refuse_rolled_back(
        &self,
        operation: &str,
        digest: &str,
    ) -> Result<(), ServiceInvocationError> {
        let Some(left) = self
            .kept
            .rolled_back
            .as_ref()
            .filter(|left| left.digest == digest)
        else {
            return Ok(());
        };
        hostlink::log(
            "warn",
            "refused",
            json!({
                "operation": operation,
                "reason": ROLLED_BACK,
                "digest": digest,
                "rolled_back_for": left.reason,
            }),
        );
        Err(ServiceInvocationError::FailedPrecondition(
            ROLLED_BACK.into(),
        ))
    }
}

impl Inner {
    fn lock(&self) -> MutexGuard<'_, State> {
        self.state.lock().unwrap_or_else(PoisonError::into_inner)
    }

    /// Writes `kept` to the state file and holds it from then on, and
    /// returns whether the file was written; a file that was not is logged.
    fn keep(&self, state: &mut State, kept: Kept) -> bool {
        let written = state::save(&self.settings.state_dir, &kept);
        if let Err(err) = &written {
            hostlink::log(
                "error",
                STATE_NOT_WRITTEN,
                json!({"state_dir": self.settings.state_dir, "reason": err.to_string()}),
            );
        }
        state.kept = kept;
        written.is_ok()
    }

    /// What `bootc` tells of the booted image and of the next boot; `None`
    /// while it does not tell.
    async fn seen(&self) -> Option<Seen> {
        match self.host.os_and_queue().await {
            (
                Os::Images {
                    booted,
                    staged,
                    rollback,
                },
                queued,
            ) => Some(Seen {
                booted: booted.map(|image| image.digest),
                next: staged
                    .or(rollback.filter(|_| queued))
                    .map(|image| image.digest),
            }),
            (Os::Unknown { .. }, _) => None,
        }
    }

    /// What became of the image the host agent was about to boot, now that
    /// the booted one is known: it is checked when it is the booted one. It
    /// was never booted when the host's boot is still the one the record
    /// names, and else it did not boot. A boot whose id cannot be read, now
    /// or then, counts as another one: bootc lists an image that failed to
    /// boot as staged too, so that nothing else tells the two apart. In
    /// another boot, a booted image that is neither the pending one nor the
    /// one booted then is a third one that took the pending one's place
    /// before the reboot: an image that fails to boot leaves the host on
    /// the one from before, so the pending one was never booted.
    fn booted_with(self: &Arc<Self>, pending: &Pending, seen: &Seen, started: Instant) {
        let booted = seen.booted.as_deref();
        let same_boot =
            pending.boot_id.is_some() && pending.boot_id == boot_id(&self.settings.boot_id_file);
        if booted == Some(pending.digest.as_str()) {
            hostlink::log(
                "info",
                "post-boot-check",
                json!({
                    "digest": pending.digest,
                    "seconds": self.settings.post_boot.as_secs(),
                }),
            );
            tokio::spawn(Arc::clone(self).check(pending.digest.clone(), started));
        } else if same_boot {
            self.not_rebooted(&pending.digest, seen);
        } else if booted.is_some()
            && pending.booted_digest.is_some()
            && booted != pending.booted_digest.as_deref()
        {
            self.never_booted(&pending.digest, booted);
        } else {
            self.left(&pending.digest, BOOT_FAILED, Vec::new(), booted);
        }
    }

    /// Records that the host never rebooted for the image of `digest`,
    /// which the state file names as pending: nothing is pending any more,
    /// and the image is ready to activate, and named as queued, when it is
    /// still the one bootc boots next. When it is not, another image took
    /// its place, and there is no update of it to tell.
    fn not_rebooted(&self, digest: &str, seen: &Seen) {
        let queued = seen.next.as_deref() == Some(digest);
        hostlink::log(
            "info",
            "not-rebooted",
            json!({"digest": digest, "queued": queued}),
        );
        let mut state = self.lock();
        let kept = Kept {
            pending: None,
            rolled_back: state.kept.rolled_back.clone(),
            staged: queued.then(|| self.record(digest, seen.booted.clone())),
        };
        state.update = if queued {
            Some(OsUpdate::new(OsUpdateState::ReadyToActivate, digest))
        } else {
            told_of(kept.rolled_back.as_ref())
        };
        // A file that could not be written is logged there. It still names
        // the image as pending, and the next start reads it as this one
        // did.
        self.keep(&mut state, kept);
    }

    /// Records that the host booted another image than the one of `digest`,
    /// which the state file names as pending, and than the one it ran then:
    /// nothing is pending any more, and the image was not left, so that it
    /// can be asked for again.
    fn never_booted(&self, digest: &str, booted: Option<&str>) {
        hostlink::log(
            "warn",
            "never-booted",
            json!({"digest": digest, "booted_digest": booted}),
        );
        let mut state = self.lock();
        let kept = Kept {
            pending: None,
            rolled_back: state.kept.rolled_back.clone(),
            staged: None,
        };
        state.update = told_of(kept.rolled_back.as_ref());
        // A file that could not be written is logged there, and the next
        // start reads it as this one did.
        self.keep(&mut state, kept);
    }

    /// The record of the image of `digest` as one the host agent is about
    /// to boot or has queued, in the host's boot as it is now.
    fn record(&self, digest: &str, booted: Option<String>) -> Pending {
        Pending {
            digest: digest.into(),
            booted_digest: booted,
            boot_id: boot_id(&self.settings.boot_id_file),
        }
    }

    /// Records in the state file that the image of `digest` is queued for
    /// the next boot, and nobody asked for that boot. A file that could not
    /// be written is logged there: a boot into the image is then not
    /// checked.
    async fn queued(&self, digest: &str) {
        let booted = self.seen().await.and_then(|seen| seen.booted);
        let mut state = self.lock();
        let kept = Kept {
            staged: Some(self.record(digest, booted)),
            ..state.kept.clone()
        };
        self.keep(&mut state, kept);
    }

    /// What became of the image the state file names as queued, now that a
    /// host agent has started and the booted image is known. When it is the
    /// booted one, the host booted it and nobody had asked: it is checked
    /// as an image the host agent was about to boot, and the file names it
    /// as that from here on. When it is still the one bootc boots next, it
    /// is ready to activate, in this boot. Else it is queued no more, and
    /// the file forgets it. An image that is still queued after a reboot is
    /// not told as one that did not boot: nothing says that the host tried.
    fn queued_with(self: &Arc<Self>, queued: &Pending, seen: &Seen, started: Instant) {
        let digest = queued.digest.as_str();
        if seen.booted.as_deref() == Some(digest) {
            hostlink::log(
                "warn",
                "booted-unasked",
                json!({
                    "digest": digest,
                    "booted_digest": queued.booted_digest,
                    "seconds": self.settings.post_boot.as_secs(),
                }),
            );
            {
                let mut state = self.lock();
                let kept = Kept {
                    pending: Some(queued.clone()),
                    rolled_back: state.kept.rolled_back.clone(),
                    staged: None,
                };
                state.update = Some(OsUpdate::new(OsUpdateState::Activating, digest));
                // A file that could not be written is logged there; it
                // still names the image as queued, and the next start
                // checks it as this one does.
                self.keep(&mut state, kept);
            }
            tokio::spawn(Arc::clone(self).check(digest.to_string(), started));
            return;
        }
        let still = seen.next.as_deref() == Some(digest);
        hostlink::log(
            "info",
            "queued-image",
            json!({"digest": digest, "queued": still}),
        );
        let mut state = self.lock();
        let kept = Kept {
            staged: still.then(|| self.record(digest, seen.booted.clone())),
            ..state.kept.clone()
        };
        if still {
            state.update = Some(OsUpdate::new(OsUpdateState::ReadyToActivate, digest));
        }
        if kept != state.kept {
            self.keep(&mut state, kept);
        }
    }

    /// Takes back what is queued for the next boot: see
    /// [`Updates::drop_queued`].
    async fn drop_queued(&self) -> Result<Dropped, ServiceInvocationError> {
        let refused = |reason: &str, digest: Option<&str>| {
            hostlink::log(
                "warn",
                "refused",
                json!({"operation": DROP, "reason": reason, "digest": digest}),
            );
        };
        let (staged, rollback, rollback_queued) = match self.host.os_and_queue().await {
            (
                Os::Images {
                    staged, rollback, ..
                },
                queued,
            ) => (staged, rollback, queued),
            (Os::Unknown { .. }, _) => {
                refused(BOOTC_UNAVAILABLE, None);
                return Err(ServiceInvocationError::Unavailable(
                    BOOTC_UNAVAILABLE.into(),
                ));
            }
        };
        // One `bootc rollback` undoes a queued rollback image. A staged
        // image goes with the first of two, which queues the rollback
        // image in its place, and the second undoes that.
        let (digest, runs) = match (staged, rollback) {
            (Some(staged), Some(_)) => (staged.digest, 2),
            (Some(staged), None) => {
                refused(NO_ROLLBACK_IMAGE, Some(&staged.digest));
                return Err(ServiceInvocationError::FailedPrecondition(
                    NO_ROLLBACK_IMAGE.into(),
                ));
            }
            (None, Some(rollback)) if rollback_queued => (rollback.digest, 1),
            (None, _) => {
                self.forget_queued(None);
                return Ok(Dropped::default());
            }
        };
        for run in 1..=runs {
            let Err(why) = self.host.rollback().await else {
                continue;
            };
            hostlink::log(
                "error",
                DROP_FAILED,
                json!({"digest": digest, "run": run, "of": runs, "reason": why}),
            );
            // Whatever bootc boots next now is what the file names: after
            // the first of two runs that is the rollback image.
            match self.seen().await.and_then(|seen| seen.next) {
                Some(next) => self.queued(&next).await,
                None => self.forget_queued(None),
            }
            return Err(ServiceInvocationError::Internal(DROP_FAILED.into()));
        }
        hostlink::log("info", "dropped", json!({"digest": digest}));
        self.forget_queued(Some(&digest));
        Ok(Dropped {
            digest: Some(digest),
        })
    }

    /// Forgets the image the state file names as queued, and the update of
    /// the image of `dropped` when that one was ready to activate or had
    /// failed.
    fn forget_queued(&self, dropped: Option<&str>) {
        let mut state = self.lock();
        if state.update.as_ref().is_some_and(|update| {
            Some(update.digest.as_str()) == dropped
                && matches!(
                    update.state,
                    OsUpdateState::ReadyToActivate | OsUpdateState::Failed
                )
        }) {
            state.update = told_of(state.kept.rolled_back.as_ref());
        }
        if state.kept.staged.is_some() {
            let kept = Kept {
                staged: None,
                ..state.kept.clone()
            };
            self.keep(&mut state, kept);
        }
    }

    /// Records that the host left the image of `digest` again, in the state
    /// file and as the update.
    fn left(&self, digest: &str, reason: &str, failed_checks: Vec<String>, booted: Option<&str>) {
        hostlink::log(
            "warn",
            "rolled-back",
            json!({
                "digest": digest,
                "reason": reason,
                "failed_checks": failed_checks,
                "booted_digest": booted,
            }),
        );
        let mut state = self.lock();
        state.update = Some(OsUpdate::rolled_back(digest, reason, &failed_checks));
        let kept = Kept {
            pending: None,
            rolled_back: Some(RolledBack {
                digest: digest.into(),
                reason: reason.into(),
                failed_checks,
            }),
            staged: None,
        };
        // A file that could not be written is logged there, and nothing
        // else can be done: the image is told as left, and refused, for as
        // long as this host agent runs. The file still names it as pending,
        // so that the next start, on the image from before, records it as
        // left once more, then with the reason `boot-failed`.
        self.keep(&mut state, kept);
    }

    /// The check after the reboot into the image of `digest`: looks every
    /// [`POLL`] until nothing fails, which ends the update as `Updated`, or
    /// until the time from `started` has ended, and then leaves the image.
    async fn check(self: Arc<Self>, digest: String, started: Instant) {
        let deadline = started + self.settings.post_boot;
        let failed = loop {
            let failed = self.failed_checks().await;
            if failed.is_empty() {
                hostlink::log("info", "updated", json!({"digest": digest}));
                let mut state = self.lock();
                state.update = Some(OsUpdate::new(OsUpdateState::Updated, &digest));
                // The image the host left before is no longer told: another
                // one has taken. A file that could not be written is logged
                // there; it still names this image as pending, and the next
                // start checks the image again, which it passes again.
                self.keep(&mut state, Kept::default());
                return;
            }
            let left = deadline.saturating_duration_since(Instant::now());
            if left.is_zero() {
                break failed;
            }
            tokio::time::sleep(left.min(POLL)).await;
        };
        hostlink::log(
            "warn",
            "post-boot-check-failed",
            json!({"digest": digest, "failed_checks": failed}),
        );
        // The image from before is queued exactly once, then the failure is
        // recorded, then the host reboots. Neither waits for anybody.
        while let Err(why) = self.host.rollback().await {
            hostlink::log(
                "error",
                ROLLBACK_FAILED,
                json!({"digest": digest, "reason": why}),
            );
            tokio::time::sleep(POLL).await;
        }
        self.left(&digest, HEALTH_CHECK_FAILED, failed, Some(&digest));
        hostlink::log("info", "rebooting", json!({"digest": digest}));
        while let Err(why) = self.host.reboot().await {
            hostlink::log(
                "error",
                "reboot-failed",
                json!({"digest": digest, "reason": why}),
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// The checks of the booted image that fail now: QM does not run, on an
    /// image built with QM, the app agent has asked nothing, a
    /// platform-bound app is not healthy.
    async fn failed_checks(&self) -> Vec<String> {
        let qm = self.host.qm().await;
        let state = self.lock();
        let mut failed = Vec::new();
        if qm != Qm::Running && qm != Qm::Absent {
            failed.push(QM_NOT_RUNNING.to_string());
        }
        if !state.asked {
            failed.push(APP_AGENT_NOT_CONNECTED.to_string());
        }
        failed.extend(
            state
                .apps
                .iter()
                .filter(|(_, healthy)| !healthy)
                .map(|(name, _)| format!("{APP_UNHEALTHY}{name}")),
        );
        failed
    }

    /// Checks the device type of `image` and stages it, and returns the
    /// update as it ends: ready to activate, or failed with the reason.
    ///
    /// With a `credential` the registry is asked with it: the auth file
    /// holds it for the image's registry host from before the label is read
    /// until the stage has ended, however it ends. `skopeo` is pointed at
    /// the file, and `bootc` finds it where it looks for one. An auth file
    /// that cannot be written fails the stage as a pull that failed.
    async fn stage(&self, image: &str, digest: &str, credential: Option<&Credential>) -> OsUpdate {
        // Without a device type of its own no image can be the right one:
        // nothing is asked of the registry.
        let Some(device_type) = self.settings.device_type.as_deref() else {
            return mismatch(digest, None, None);
        };
        // Deleted when this returns.
        let auth = match credential {
            None => None,
            Some(credential) => {
                match AuthFile::write(&self.settings.auth_file, image, credential) {
                    Ok(file) => Some(file),
                    Err(err) => {
                        hostlink::log(
                            "warn",
                            "stage-failed",
                            json!({
                                "step": "write-auth-file",
                                "digest": digest,
                                "why": err.to_string(),
                                "reason": PULL_FAILED,
                            }),
                        );
                        return OsUpdate::failed(digest, PULL_FAILED);
                    }
                }
            }
        };
        let source = format!("docker://{image}");
        let auth_path = auth.as_ref().map(|file| file.0.to_string_lossy());
        // No tag list: the label is all that is read, and a registry that
        // serves pulls alone refuses to list tags.
        let inspect: Vec<&str> = match auth_path.as_deref() {
            Some(path) => vec!["inspect", "--no-tags", "--authfile", path, &source],
            None => vec!["inspect", "--no-tags", &source],
        };
        let read = self
            .attempts("read-label", digest, || async {
                match run(&self.settings.skopeo, &inspect, INSPECT_LIMIT).await {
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
            .attempts("switch", digest, || self.host.switch(image))
            .await;
        if switched.is_none() {
            return OsUpdate::failed(digest, PULL_FAILED);
        }
        hostlink::log("info", "staged", json!({"image": image, "digest": digest}));
        self.queued(digest).await;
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
                tokio::time::sleep(self.settings.pull_retry * made).await;
            }
        }
        None
    }
}

/// What `bootc` tells that decides what became of an image.
struct Seen {
    /// The digest of the booted image; `None` for a host whose booted
    /// deployment is not an image.
    booted: Option<String>,
    /// The digest of the image the host boots next, when one is queued:
    /// the staged one, or the rollback image once `bootc rollback` has
    /// queued it.
    next: Option<String>,
}

/// The id of the host's boot: what `file` holds, without the white space
/// around it. `None`, which is unknown, for a file that cannot be read or
/// holds nothing.
fn boot_id(file: &Path) -> Option<String> {
    let text = std::fs::read_to_string(file).ok()?;
    let id = text.trim();
    (!id.is_empty()).then(|| id.to_string())
}

/// The update a status tells of the image the host left again, when the
/// state file names one.
fn told_of(left: Option<&RolledBack>) -> Option<OsUpdate> {
    left.map(|left| OsUpdate::rolled_back(&left.digest, &left.reason, &left.failed_checks))
}

/// The auth file of a stage, which is deleted when this is dropped: when
/// the stage ends, however it does.
struct AuthFile(PathBuf);

impl AuthFile {
    /// Writes `credential` into the file at `path` as what logs in at the
    /// registry host of `image`, the part of the reference before the first
    /// `/`: `{"auths": {"<host>": {"auth": "<base64 of
    /// username:password>"}}}`. The file is for the host agent alone to
    /// read, and so is its directory when this makes it.
    fn write(path: &Path, image: &str, credential: &Credential) -> std::io::Result<AuthFile> {
        use std::io::Write;
        use std::os::unix::fs::{DirBuilderExt, OpenOptionsExt};
        let host = image.split('/').next().unwrap_or_default();
        let content = credential.auth_file(host);
        if let Some(dir) = path.parent() {
            std::fs::DirBuilder::new()
                .recursive(true)
                .mode(0o700)
                .create(dir)?;
        }
        // One that is there is not written into: it may be open to others.
        match std::fs::remove_file(path) {
            Err(err) if err.kind() != std::io::ErrorKind::NotFound => return Err(err),
            _ => {}
        }
        let mut file = std::fs::OpenOptions::new()
            .write(true)
            .create_new(true)
            .mode(0o600)
            .open(path)?;
        // From here on the file is deleted, written whole or not.
        let written = AuthFile(path.into());
        file.write_all(content.as_bytes())?;
        Ok(written)
    }
}

impl Drop for AuthFile {
    fn drop(&mut self) {
        let _ = std::fs::remove_file(&self.0);
    }
}

/// The credential a stage request's payload names: none when it names none
/// or null.
///
/// # Errors
///
/// When it names anything else that is no credential that fits an auth
/// file.
fn credential(payload: Option<&[u8]>) -> Result<Option<Credential>, ()> {
    let payload: Option<Value> = payload.and_then(|payload| serde_json::from_slice(payload).ok());
    let named = match payload
        .as_ref()
        .and_then(|payload| payload.get("credential"))
    {
        None | Some(Value::Null) => return Ok(None),
        Some(named) => named,
    };
    let text = |key: &str| {
        named
            .get(key)
            .and_then(Value::as_str)
            .map(ToString::to_string)
    };
    let credential = Credential {
        username: text("username").ok_or(())?,
        password: text("password").ok_or(())?,
    };
    if credential.fits() {
        Ok(Some(credential))
    } else {
        Err(())
    }
}

/// The text a request's payload names under `key`, when it is a JSON object
/// that holds one there.
fn named(payload: Option<&[u8]>, key: &str) -> Option<String> {
    let payload: Value = serde_json::from_slice(payload?).ok()?;
    payload.get(key)?.as_str().map(ToString::to_string)
}

/// The platform-bound apps a read status request names, each with whether
/// it is healthy: the entries of `platform_apps`, of which only one told as
/// `"healthy": true` is healthy, and one without a name is [`UNNAMED`]. A
/// request without a payload, or without the list, names none.
fn apps(payload: Option<&[u8]>) -> Vec<(String, bool)> {
    let told = payload.and_then(|payload| serde_json::from_slice::<Value>(payload).ok());
    let Some(list) = told
        .as_ref()
        .and_then(|told| told.get("platform_apps")?.as_array())
    else {
        return Vec::new();
    };
    list.iter()
        .map(|app| {
            let name = app.get("name").and_then(Value::as_str).unwrap_or(UNNAMED);
            let healthy = app.get("healthy") == Some(&Value::Bool(true));
            (name.to_string(), healthy)
        })
        .collect()
}

/// Whether an update ended because a program of the host could not do its
/// part, pulling the image or queuing the rollback image: the ends a request
/// for the same image starts anew from.
fn tried_in_vain(update: &OsUpdate) -> bool {
    update.state == OsUpdateState::Failed
        && matches!(
            update.reason.as_deref(),
            Some(PULL_FAILED | ROLLBACK_FAILED)
        )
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
    fn reads_the_platform_apps_of_a_read_status_and_calls_only_one_told_healthy_healthy() {
        let told = |payload: Value| apps(Some(payload.to_string().as_bytes()));
        assert_eq!(
            told(json!({"platform_apps": [
                {"name": "ticker", "healthy": true},
                {"name": "clock", "healthy": false, "why": "stopped"},
                {"name": "radio"},
                {"name": "map", "healthy": "true"},
                {"healthy": true},
                "ticker",
                null,
            ], "run": "reboot"})),
            [
                ("ticker".to_string(), true),
                ("clock".to_string(), false),
                ("radio".to_string(), false),
                ("map".to_string(), false),
                ("?".to_string(), true),
                ("?".to_string(), false),
                ("?".to_string(), false),
            ]
        );
        // A request that names no list names no app.
        for payload in [
            json!({}),
            json!({"platform_apps": null}),
            json!({"platform_apps": "ticker"}),
            json!({"platform_apps": {"ticker": true}}),
            json!(["platform_apps"]),
            json!({"apps": [{"name": "ticker", "healthy": false}]}),
        ] {
            assert_eq!(told(payload.clone()), [], "{payload}");
        }
        assert_eq!(apps(None), []);
        assert_eq!(apps(Some(b"")), []);
        assert_eq!(apps(Some(b"x")), []);
    }

    #[test]
    fn the_boot_id_is_the_one_line_of_its_file_and_unknown_without_one() {
        let dir = std::env::temp_dir().join(format!("host-agent-boot-id-{}", std::process::id()));
        std::fs::create_dir_all(&dir).expect("the directory");
        let file = dir.join("boot_id");
        assert_eq!(boot_id(&file), None);
        for (text, id) in [
            (
                "6c0b9f0e-1d2c-4b3a-8f4e-5a6b7c8d9e0f\n",
                Some("6c0b9f0e-1d2c-4b3a-8f4e-5a6b7c8d9e0f"),
            ),
            ("6c0b", Some("6c0b")),
            ("", None),
            ("\n", None),
        ] {
            std::fs::write(&file, text).expect("the file");
            assert_eq!(boot_id(&file).as_deref(), id, "{text:?}");
        }
        assert_eq!(boot_id(&dir), None);
        let _ = std::fs::remove_dir_all(&dir);
    }

    #[test]
    fn reads_the_device_type_of_an_image_from_the_labels_skopeo_prints() {
        let printed = |labels: Value| {
            json!({"Name": "ghcr.io/ns/os", "Labels": labels, "Layers": []})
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
        assert_eq!(labelled(br#"{"Name": "ghcr.io/ns/os"}"#), Some(None));
        // What is not skopeo's answer was not read.
        assert_eq!(labelled(&printed(json!(["device.type"]))), None);
        assert_eq!(labelled(&printed(json!({"device.type": 5}))), None);
        assert_eq!(labelled(b""), None);
        assert_eq!(labelled(b"x"), None);
        assert_eq!(labelled(b"[]"), None);
    }
}
