//! The local link between the host agent and the app agent: uProtocol
//! messages over Zenoh, on one Unix socket that the host agent listens on
//! and the app agent connects to.
//!
//! Both agents take everything about the link from here: who is who
//! ([`HOST_AUTHORITY`], [`QM_AUTHORITY`]), what can be asked
//! ([`Operation`]), what a read status request may carry ([`ReadStatus`]),
//! what the answers hold ([`Status`] with its [`Os`], [`Qm`] and
//! [`OsUpdate`], [`Signals`]), where
//! the socket is ([`socket_path`]) and how each side opens its Zenoh session
//! ([`config`]). [`Link`] is the asking side.

pub mod config;
mod link;

use std::collections::BTreeMap;
use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use up_rust::{StaticUriProvider, UUri};

pub use link::Link;
pub use logline::log;

/// The host agent's uProtocol authority on the link.
pub const HOST_AUTHORITY: &str = "host";

/// The host agent's entity id.
pub const HOST_ENTITY: u32 = 1;

/// The app agent's uProtocol authority on the link.
pub const QM_AUTHORITY: &str = "qm";

/// The app agent's entity id.
pub const QM_ENTITY: u32 = 2;

/// The major version of both entities.
pub const VERSION: u8 = 1;

/// The socket both agents use unless told otherwise.
pub const DEFAULT_SOCKET: &str = "/run/hostlink/hostlink.sock";

/// The environment variable that names the socket.
pub const SOCKET_ENV: &str = "HOSTLINK_SOCKET";

/// The message of the refusal of anything that is not an [`Operation`].
pub const OPERATION_NOT_ALLOWED: &str = "operation-not-allowed";

/// The message of the answer to read signals while the device-state service
/// does not answer.
pub const DEVICE_STATE_UNAVAILABLE: &str = "device-state-unavailable";

/// Why the OS images are unknown while `bootc` cannot be run, fails, or
/// prints something that is not its status.
pub const BOOTC_UNAVAILABLE: &str = "bootc-unavailable";

/// Why the OS images are unknown when the status holds none: the answer of a
/// host agent that does not tell them.
pub const OS_NOT_REPORTED: &str = "not-reported";

/// The message of the refusal of a stage request whose image is not pinned
/// by digest, `<repository>@sha256:<64 hex>`.
pub const NOT_PINNED: &str = "not-pinned";

/// The message of the refusal of a stage request whose `credential` is
/// neither left out, nor null, nor a [`Credential`] that
/// [`Credential::fits`].
pub const BAD_CREDENTIAL: &str = "bad-credential";

/// The credential a stage request carries for an image of a registry that
/// asks for one: the host agent logs in with it while it stages that image,
/// and keeps it no longer.
#[derive(Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct Credential {
    pub username: String,
    pub password: String,
}

impl Credential {
    /// Whether the credential fits an auth file: a user name and a
    /// password that are not empty and hold no line break, and a user name
    /// without a colon, which separates the two there.
    #[must_use]
    pub fn fits(&self) -> bool {
        let whole = |text: &str| !text.is_empty() && !text.contains(['\n', '\r']);
        whole(&self.username) && whole(&self.password) && !self.username.contains(':')
    }

    /// The auth file that logs the credential in at the registry `host`,
    /// as `podman` and `skopeo` read the one `REGISTRY_AUTH_FILE` names:
    /// `{"auths": {"<host>": {"auth": "<base64 of username:password>"}}}`.
    #[must_use]
    pub fn auth_file(&self, host: &str) -> String {
        use base64::Engine;
        let login = format!("{}:{}", self.username, self.password);
        let auth = base64::engine::general_purpose::STANDARD.encode(login);
        serde_json::json!({"auths": {host: {"auth": auth}}}).to_string()
    }
}

impl std::fmt::Debug for Credential {
    /// Names the type and nothing a credential holds.
    fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
        f.write_str("Credential(..)")
    }
}

/// The message of the refusal of a stage request for another image while
/// one is being staged.
pub const BUSY: &str = "busy";

/// Why an OS update failed when the image was built for another device type
/// than the booted one, or names none, or the booted one is not known.
pub const TYPE_MISMATCH: &str = "type-mismatch";

/// Why an OS update failed when the image's label could not be read or the
/// image could not be staged, after every attempt.
pub const PULL_FAILED: &str = "pull-failed";

/// The message of the refusal of an activate request that names no digest,
/// or one that is not ready to activate.
pub const NOT_STAGED: &str = "not-staged";

/// The message of the refusal of a request for the image the host left
/// again, which it tells in every status as `rolled_back_digest`.
pub const ROLLED_BACK: &str = "rolled-back";

/// The message of the refusal of a roll back request on a host that has no
/// rollback image.
pub const NO_ROLLBACK_IMAGE: &str = "no-rollback-image";

/// Why an OS update failed when the rollback image could not be queued.
pub const ROLLBACK_FAILED: &str = "rollback-failed";

/// The message of the refusal of a drop request when `bootc` did not drop
/// what is queued for the next boot.
pub const DROP_FAILED: &str = "drop-failed";

/// Why the host left an image again that it had booted: the check after the
/// reboot had not passed when its time ended.
pub const HEALTH_CHECK_FAILED: &str = "health-check-failed";

/// Why the host is not on the image it was about to boot: the image from
/// before is the booted one.
pub const BOOT_FAILED: &str = "boot-failed";

/// The failed check of an image under which QM did not run.
pub const QM_NOT_RUNNING: &str = "qm-not-running";

/// The failed check of an image under which the app agent asked the host
/// agent nothing.
pub const APP_AGENT_NOT_CONNECTED: &str = "app-agent-not-connected";

/// What the failed check of an image under which a platform-bound app was
/// not healthy begins with; the app's name follows.
pub const APP_UNHEALTHY: &str = "app-unhealthy:";

/// The `state` of a part of the device that could not be read.
pub const UNKNOWN: &str = "unknown";

/// What the app agent may ask of the host agent. The list is complete: the
/// host agent refuses every other resource of its own.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Operation {
    /// The device's DID, architecture and device type, its OS images and
    /// whether QM runs. Its payload, when it has one, is a [`ReadStatus`].
    ReadStatus,
    /// Stage an OS image: the payload is `{"image": "<reference>"}`, with
    /// `"credential": {"username": "…", "password": "…"}` beside it when
    /// the image's registry asks for one (see [`Credential`]).
    Stage,
    /// Reboot into the OS image that is ready to activate: the payload is
    /// `{"digest": "<digest>"}`.
    Activate,
    /// Queue the rollback image, to be booted by an activate request.
    RollBack,
    /// Every signal the device-state service holds.
    ReadSignals,
    /// Drop what is queued for the next boot, a staged image or the
    /// rollback image, so that the host boots the image it runs. The answer
    /// is a [`Dropped`].
    Drop,
}

impl Operation {
    /// Every operation, in the order of their resource ids.
    pub const ALL: [Operation; 6] = [
        Operation::ReadStatus,
        Operation::Stage,
        Operation::Activate,
        Operation::RollBack,
        Operation::ReadSignals,
        Operation::Drop,
    ];

    /// The operation's resource id of the host agent.
    #[must_use]
    pub const fn resource_id(self) -> u16 {
        match self {
            Operation::ReadStatus => 1,
            Operation::Stage => 2,
            Operation::Activate => 3,
            Operation::RollBack => 4,
            Operation::ReadSignals => 5,
            Operation::Drop => 6,
        }
    }

    /// The operation a resource id of the host agent stands for, if any.
    #[must_use]
    pub fn from_resource_id(id: u16) -> Option<Operation> {
        Operation::ALL.into_iter().find(|op| op.resource_id() == id)
    }

    /// The operation's name, as the logs say it.
    #[must_use]
    pub const fn name(self) -> &'static str {
        match self {
            Operation::ReadStatus => "read-status",
            Operation::Stage => "stage",
            Operation::Activate => "activate",
            Operation::RollBack => "roll-back",
            Operation::ReadSignals => "read-signals",
            Operation::Drop => "drop",
        }
    }
}

/// The answer to read status.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct Status {
    /// The device's id: the host's machine id, 32 lowercase hexadecimal
    /// characters.
    pub did: String,
    /// `aarch64` or `x86_64`.
    pub architecture: String,
    /// The device type of the booted image, a name of the catalog; `None`,
    /// which is `null` on the link, when the host holds no device-type file.
    #[serde(default)]
    pub device_type: Option<String>,
    /// The OS images of the host, as `bootc` tells them.
    #[serde(default)]
    pub os: Os,
    /// Whether QM runs, as `systemctl` tells it.
    #[serde(default)]
    pub qm: Qm,
    /// The OS update the host agent was last asked for and how far it got;
    /// `None`, which is `null` on the link, when it was asked for none.
    #[serde(default)]
    pub os_update: Option<OsUpdate>,
    /// The digest of the image the host left again, after its check or
    /// because it did not boot, until another image is the updated one: a
    /// stage request for it is refused with [`ROLLED_BACK`]. `None`, which
    /// is `null` on the link, when there is none.
    #[serde(default)]
    pub rolled_back_digest: Option<String>,
    /// Whether the host records metrics: `Active` when its image was built
    /// with them and the host's logger runs. A status without it, as of a
    /// host agent from before, is one of a host that does not record.
    #[serde(default)]
    pub metrics: Metrics,
}

/// Whether the host records metrics, as read status tells it.
#[derive(Clone, Copy, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Metrics {
    /// `Active` or `Inactive`.
    pub state: MetricsState,
}

impl Metrics {
    /// The host records.
    pub const ACTIVE: Metrics = Metrics {
        state: MetricsState::Active,
    };

    /// The host does not record.
    pub const INACTIVE: Metrics = Metrics {
        state: MetricsState::Inactive,
    };
}

/// Whether the host's collection of metrics records.
#[derive(Clone, Copy, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "kebab-case")]
pub enum MetricsState {
    /// The image was built with host metrics and its logger runs.
    Active,
    /// Anything else: an image without host metrics, or a logger that does
    /// not run.
    #[default]
    Inactive,
}

/// An OS update: the image the host agent was asked to stage, by its digest,
/// and how far it got. It is the answer to a stage request too.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct OsUpdate {
    /// How far the update got.
    pub state: OsUpdateState,
    /// The image's digest, `sha256:` and 64 hexadecimal characters.
    pub digest: String,
    /// Why, for an update that failed, [`TYPE_MISMATCH`], [`PULL_FAILED`] or
    /// [`ROLLBACK_FAILED`], and for one that was rolled back,
    /// [`HEALTH_CHECK_FAILED`] or [`BOOT_FAILED`].
    #[serde(default, skip_serializing_if = "Option::is_none")]
    pub reason: Option<String>,
    /// The checks that failed, for an update that was rolled back after the
    /// check that follows the reboot: [`QM_NOT_RUNNING`],
    /// [`APP_AGENT_NOT_CONNECTED`], [`APP_UNHEALTHY`] with the app's name.
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    pub failed_checks: Vec<String>,
}

impl OsUpdate {
    /// The update to the image of `digest` in `state`, with no reason.
    #[must_use]
    pub fn new(state: OsUpdateState, digest: &str) -> OsUpdate {
        OsUpdate {
            state,
            digest: digest.into(),
            reason: None,
            failed_checks: Vec::new(),
        }
    }

    /// The update to the image of `digest` that failed for `reason`.
    #[must_use]
    pub fn failed(digest: &str, reason: &str) -> OsUpdate {
        OsUpdate {
            reason: Some(reason.into()),
            ..OsUpdate::new(OsUpdateState::Failed, digest)
        }
    }

    /// The update to the image of `digest` that the host left again for
    /// `reason`, [`HEALTH_CHECK_FAILED`] with the checks that failed or
    /// [`BOOT_FAILED`] with none.
    #[must_use]
    pub fn rolled_back(digest: &str, reason: &str, failed_checks: &[String]) -> OsUpdate {
        OsUpdate {
            reason: Some(reason.into()),
            failed_checks: failed_checks.to_vec(),
            ..OsUpdate::new(OsUpdateState::RolledBack, digest)
        }
    }
}

/// The answer to a drop request.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Dropped {
    /// The digest of the image that was queued for the next boot and no
    /// longer is; `None`, which is `null` on the link, when none was.
    #[serde(default)]
    pub digest: Option<String>,
}

/// What a read status request may carry: what the app agent tells the host
/// agent about itself. The host agent reads it for the check after a reboot
/// into a new OS image and for nothing else.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct ReadStatus {
    /// Every platform-bound app of QM with its health. A request without the
    /// list is one of an agent that has no such app.
    #[serde(default)]
    pub platform_apps: Vec<PlatformApp>,
}

/// A platform-bound app of QM, as the app agent tells it to the host agent.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct PlatformApp {
    /// The app's name.
    pub name: String,
    /// Whether the app is healthy.
    pub healthy: bool,
}

/// How far an OS update got.
#[derive(Clone, Copy, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "kebab-case")]
pub enum OsUpdateState {
    /// The image is being checked and pulled.
    Staging,
    /// The image is staged beside the booted one.
    ReadyToActivate,
    /// The host reboots into the image.
    Activating,
    /// The host runs the image.
    Updated,
    /// The update ended without the image: see the reason.
    Failed,
    /// The host left the image again for the one before it.
    RolledBack,
}

/// The OS images of the host, or why they are not known.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(untagged)]
pub enum Os {
    /// The images could not be read: `state` is [`UNKNOWN`], and `reason`
    /// says why. It is read first: a
    /// part with a `state` and a `reason` names no slot.
    Unknown {
        /// Always [`UNKNOWN`].
        state: String,
        /// Why, for example [`BOOTC_UNAVAILABLE`].
        reason: String,
    },
    /// The image of each of the host's three slots, `None`, which is `null`
    /// on the link, for a slot that holds none.
    Images {
        /// The image the host runs.
        booted: Option<Image>,
        /// The image the host boots into next, when one is staged.
        staged: Option<Image>,
        /// The image the host can return to.
        rollback: Option<Image>,
    },
}

impl Os {
    /// The OS images that are unknown for `reason`.
    #[must_use]
    pub fn unknown(reason: &str) -> Os {
        Os::Unknown {
            state: UNKNOWN.into(),
            reason: reason.into(),
        }
    }
}

impl Default for Os {
    /// What a status without the OS images holds.
    fn default() -> Os {
        Os::unknown(OS_NOT_REPORTED)
    }
}

/// One OS image, as `bootc status` names it.
#[derive(Clone, Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct Image {
    /// The image's reference, a repository with or without a tag.
    pub image: String,
    /// The image's digest, `sha256:` and 64 hexadecimal characters.
    pub digest: String,
    /// The version the image names for itself, when it names one.
    #[serde(default)]
    pub version: Option<String>,
}

/// Whether QM runs.
#[derive(Clone, Copy, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "kebab-case")]
pub enum Qm {
    /// `qm.service` is active.
    Running,
    /// `qm.service` is anything else.
    Stopped,
    /// The image has no QM: its `/usr/lib/fleet/qm` says `off`.
    Absent,
    /// Nobody told: what a status without QM's state holds.
    #[default]
    Unknown,
}

impl Qm {
    /// The state's name, as the status and the inventory say it.
    #[must_use]
    pub const fn name(self) -> &'static str {
        match self {
            Qm::Running => "running",
            Qm::Stopped => "stopped",
            Qm::Absent => "absent",
            Qm::Unknown => UNKNOWN,
        }
    }
}

/// The answer to read signals.
#[derive(Clone, Debug, Default, Serialize, Deserialize, PartialEq, Eq)]
pub struct Signals {
    /// Every signal of the device, by name.
    pub signals: BTreeMap<String, String>,
}

/// The app agent as a uProtocol entity.
#[must_use]
pub fn qm() -> StaticUriProvider {
    StaticUriProvider::new(QM_AUTHORITY, QM_ENTITY, VERSION)
}

/// The URI of a resource of the host agent.
///
/// # Panics
///
/// Never: the host agent's authority is a valid one.
#[must_use]
pub fn host_resource(resource_id: u16) -> UUri {
    UUri::try_from_parts(HOST_AUTHORITY, HOST_ENTITY, VERSION, resource_id)
        .expect("the host agent's authority is valid")
}

/// The socket to use: `flag` when given, else `$HOSTLINK_SOCKET`, else the
/// default.
#[must_use]
pub fn socket_path(flag: Option<&str>) -> PathBuf {
    socket_path_from(flag, std::env::var_os(SOCKET_ENV))
}

fn socket_path_from(flag: Option<&str>, env: Option<std::ffi::OsString>) -> PathBuf {
    match flag {
        Some(path) => PathBuf::from(path),
        None => env
            .filter(|v| !v.is_empty())
            .map_or_else(|| PathBuf::from(DEFAULT_SOCKET), PathBuf::from),
    }
}

/// The digest of an image reference that is pinned,
/// `<repository>@sha256:<64 hex>`; `None` for every other reference.
///
/// The repository is letters, digits, `.`, `_`, `-`, `/` and `:`, the first
/// a letter or a digit, so that no program reads the reference as an option
/// or as more than one argument; the digest's 64 characters are `0-9` and
/// `a-f`, as bootc prints a digest. Both agents check a reference with this,
/// each for itself: the app agent before it sends one, the host agent before
/// it stages one.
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
    fn only_a_repository_with_a_sha256_digest_of_64_characters_is_pinned() {
        let hex = "0123456789abcdef".repeat(4);
        let digest = format!("sha256:{hex}");
        for repository in [
            "ghcr.io/ns/os",
            "localhost:5000/fleet-device-demo-a",
            "10.0.2.2:5000/e2e/demo-a-os",
            "registry.example.com/a_b/c-d:1.0",
            "os_1.x-y",
            "R",
        ] {
            let image = format!("{repository}@{digest}");
            assert_eq!(pinned(&image), Some(digest.as_str()), "{image}");
        }
        for image in [
            String::new(),
            "ghcr.io/ns/os".into(),
            "ghcr.io/ns/os:latest".into(),
            "ghcr.io/ns/os@sha256:abc".into(),
            format!("ghcr.io/ns/os@md5:{}", &hex[..32]),
            format!("ghcr.io/ns/os@md5:{hex}"),
            format!("ghcr.io/ns/os@sha512:{hex}{hex}"),
            format!("ghcr.io/ns/os@{hex}"),
            format!("@{digest}"),
            format!("ghcr.io/ns/os@{digest}0"),
            format!("ghcr.io/ns/os@sha256:{}", hex.to_uppercase()),
            format!("ghcr.io/ns/os@sha256:{}g", &hex[1..]),
            format!("ghcr.io/ns/os@{digest}@{digest}"),
            format!("-ghcr.io/ns/os@{digest}"),
            format!("--help@{digest}"),
            format!("--authfile=/etc/shadow@{digest}"),
            format!("ghcr.io/ns/os x@{digest}"),
            format!("ghcr.io/ns/os\n@{digest}"),
            format!("docker://ghcr.io/ns/ös@{digest}"),
            format!("ghcr.io/ns/os@{digest} "),
        ] {
            assert_eq!(pinned(&image), None, "{image:?}");
        }
    }

    #[test]
    fn the_operations_are_resources_one_to_six() {
        let ids: Vec<u16> = Operation::ALL.iter().map(|op| op.resource_id()).collect();
        assert_eq!(ids, [1, 2, 3, 4, 5, 6]);
        for op in Operation::ALL {
            assert_eq!(Operation::from_resource_id(op.resource_id()), Some(op));
        }
        for id in [0, 7, 0x0100, 0x7FFF, 0x8000, 0xFFFF] {
            assert_eq!(Operation::from_resource_id(id), None, "{id:#06x}");
        }
    }

    #[test]
    fn a_status_is_read_with_and_without_the_os_images_and_qms_state() {
        let old: Status =
            serde_json::from_str(r#"{"did": "d", "architecture": "aarch64"}"#).expect("a status");
        assert_eq!(old.os, Os::unknown(OS_NOT_REPORTED));
        assert_eq!(old.qm, Qm::Unknown);
        // A host agent from before tells nothing of the host's metrics.
        assert_eq!(old.metrics, Metrics::INACTIVE);

        let text = r#"{"did": "d", "architecture": "aarch64", "device_type": "demo-a",
            "os": {"booted": {"image": "ghcr.io/ns/os:1", "digest": "sha256:ab", "version": "1"},
                   "staged": null, "rollback": null},
            "qm": "running", "os_update": null, "rolled_back_digest": null,
            "metrics": {"state": "active"}}"#;
        let new: Status = serde_json::from_str(text).expect("a status");
        let booted = Image {
            image: "ghcr.io/ns/os:1".into(),
            digest: "sha256:ab".into(),
            version: Some("1".into()),
        };
        assert_eq!(
            new.os,
            Os::Images {
                booted: Some(booted),
                staged: None,
                rollback: None
            }
        );
        assert_eq!(new.qm, Qm::Running);
        assert_eq!(new.metrics, Metrics::ACTIVE);
        assert_eq!(
            serde_json::to_value(Metrics::INACTIVE).expect("JSON"),
            serde_json::json!({"state": "inactive"})
        );
        assert_eq!(new.os_update, None);
        assert_eq!(old.os_update, None);
        assert_eq!(old.rolled_back_digest, None);
        let again: serde_json::Value =
            serde_json::from_str(&serde_json::to_string(&new).expect("JSON")).expect("JSON");
        assert_eq!(
            again,
            serde_json::from_str::<serde_json::Value>(text).expect("JSON")
        );

        let unknown = serde_json::to_value(Os::unknown(BOOTC_UNAVAILABLE)).expect("JSON");
        assert_eq!(
            unknown,
            serde_json::json!({"state": "unknown", "reason": "bootc-unavailable"})
        );
        assert_eq!(
            serde_json::from_value::<Os>(unknown).expect("an OS part"),
            Os::unknown(BOOTC_UNAVAILABLE)
        );
    }

    #[test]
    fn an_os_update_names_its_state_and_digest_and_a_reason_only_when_it_has_one() {
        let staging = OsUpdate::new(OsUpdateState::Staging, "sha256:ab");
        let text = serde_json::json!({"state": "staging", "digest": "sha256:ab"});
        assert_eq!(serde_json::to_value(&staging).expect("JSON"), text);
        assert_eq!(
            serde_json::from_value::<OsUpdate>(text).expect("an update"),
            staging
        );

        let failed = OsUpdate::failed("sha256:ab", TYPE_MISMATCH);
        let text = serde_json::json!(
            {"state": "failed", "digest": "sha256:ab", "reason": "type-mismatch"}
        );
        assert_eq!(serde_json::to_value(&failed).expect("JSON"), text);

        let checked = serde_json::json!({
            "state": "rolled-back", "digest": "sha256:ab", "reason": "health-check-failed",
            "failed_checks": ["qm-not-running"],
        });
        let read: OsUpdate = serde_json::from_value(checked.clone()).expect("an update");
        assert_eq!(read.state, OsUpdateState::RolledBack);
        assert_eq!(read.failed_checks, ["qm-not-running"]);
        assert_eq!(serde_json::to_value(&read).expect("JSON"), checked);

        assert_eq!(
            read,
            OsUpdate::rolled_back(
                "sha256:ab",
                HEALTH_CHECK_FAILED,
                &[QM_NOT_RUNNING.to_string()]
            )
        );
        let fell_back = OsUpdate::rolled_back("sha256:ab", BOOT_FAILED, &[]);
        assert_eq!(
            serde_json::to_value(&fell_back).expect("JSON"),
            serde_json::json!(
                {"state": "rolled-back", "digest": "sha256:ab", "reason": "boot-failed"}
            )
        );

        // In a status it is null until the host agent was asked for one.
        let status: Status = serde_json::from_value(serde_json::json!({
            "did": "d", "architecture": "aarch64",
            "os_update": {"state": "ready-to-activate", "digest": "sha256:ab"},
        }))
        .expect("a status");
        assert_eq!(
            status.os_update,
            Some(OsUpdate::new(OsUpdateState::ReadyToActivate, "sha256:ab"))
        );
    }

    #[test]
    fn a_read_status_request_tells_the_platform_apps_or_none() {
        let told = ReadStatus {
            platform_apps: vec![PlatformApp {
                name: "ticker".into(),
                healthy: true,
            }],
        };
        let text = serde_json::json!({"platform_apps": [{"name": "ticker", "healthy": true}]});
        assert_eq!(serde_json::to_value(&told).expect("JSON"), text);
        assert_eq!(
            serde_json::from_value::<ReadStatus>(text).expect("a request"),
            told
        );
        // A request without the list is one of an agent without such apps.
        assert_eq!(
            serde_json::from_str::<ReadStatus>("{}").expect("a request"),
            ReadStatus::default()
        );
    }

    #[test]
    fn the_socket_is_the_flag_then_the_variable_then_the_default() {
        let env = Some("/env/s.sock".into());
        assert_eq!(
            socket_path_from(Some("/flag/s.sock"), env.clone()),
            PathBuf::from("/flag/s.sock")
        );
        assert_eq!(socket_path_from(None, env), PathBuf::from("/env/s.sock"));
        assert_eq!(
            socket_path_from(None, None),
            PathBuf::from("/run/hostlink/hostlink.sock")
        );
        assert_eq!(
            socket_path_from(None, Some("".into())),
            PathBuf::from("/run/hostlink/hostlink.sock")
        );
    }
}
