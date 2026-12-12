//! The local link between the host agent and the QM agent: uProtocol
//! messages over Zenoh, on one Unix socket that the host agent listens on
//! and the QM agent connects to.
//!
//! Both agents take everything about the link from here: who is who
//! ([`HOST_AUTHORITY`], [`QM_AUTHORITY`]), what can be asked
//! ([`Operation`]), what the answers hold ([`Status`] with its [`Os`] and [`Qm`], [`Signals`]), where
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

/// The QM agent's uProtocol authority on the link.
pub const QM_AUTHORITY: &str = "qm";

/// The QM agent's entity id.
pub const QM_ENTITY: u32 = 2;

/// The major version of both entities.
pub const VERSION: u8 = 1;

/// The socket both agents use unless told otherwise.
pub const DEFAULT_SOCKET: &str = "/run/hostlink/hostlink.sock";

/// The environment variable that names the socket.
pub const SOCKET_ENV: &str = "HOSTLINK_SOCKET";

/// The message of the answer to an operation that is accepted and not
/// implemented yet.
pub const NOT_IMPLEMENTED: &str = "not-implemented";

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

/// The `state` of a part of the device that could not be read.
pub const UNKNOWN: &str = "Unknown";

/// What the QM agent may ask of the host agent. The list is complete: the
/// host agent refuses every other resource of its own.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Operation {
    /// The device's DID, architecture and device type, its OS images and
    /// whether QM runs.
    ReadStatus,
    /// Stage an OS image.
    Stage,
    /// Activate the staged OS image.
    Activate,
    /// Return to the previous OS image.
    RollBack,
    /// Every signal the device-state service holds.
    ReadSignals,
}

impl Operation {
    /// Every operation, in the order of their resource ids.
    pub const ALL: [Operation; 5] = [
        Operation::ReadStatus,
        Operation::Stage,
        Operation::Activate,
        Operation::RollBack,
        Operation::ReadSignals,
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
pub enum Qm {
    /// `qm.service` is active.
    Running,
    /// `qm.service` is anything else.
    Stopped,
    /// Nobody told: what a status without QM's state holds.
    #[default]
    Unknown,
}

impl Qm {
    /// The state's name, as the status and the inventory say it.
    #[must_use]
    pub const fn name(self) -> &'static str {
        match self {
            Qm::Running => "Running",
            Qm::Stopped => "Stopped",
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

/// The host agent as a uProtocol entity.
#[must_use]
pub fn host() -> StaticUriProvider {
    StaticUriProvider::new(HOST_AUTHORITY, HOST_ENTITY, VERSION)
}

/// The QM agent as a uProtocol entity.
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_operations_are_resources_one_to_five() {
        let ids: Vec<u16> = Operation::ALL.iter().map(|op| op.resource_id()).collect();
        assert_eq!(ids, [1, 2, 3, 4, 5]);
        for op in Operation::ALL {
            assert_eq!(Operation::from_resource_id(op.resource_id()), Some(op));
        }
        for id in [0, 6, 0x0100, 0x7FFF, 0x8000, 0xFFFF] {
            assert_eq!(Operation::from_resource_id(id), None, "{id:#06x}");
        }
    }

    #[test]
    fn a_status_is_read_with_and_without_the_os_images_and_qms_state() {
        let old: Status =
            serde_json::from_str(r#"{"did": "d", "architecture": "aarch64"}"#).expect("a status");
        assert_eq!(old.os, Os::unknown(OS_NOT_REPORTED));
        assert_eq!(old.qm, Qm::Unknown);

        let text = r#"{"did": "d", "architecture": "aarch64", "device_type": "demo-a",
            "os": {"booted": {"image": "quay.io/ns/os:1", "digest": "sha256:ab", "version": "1"},
                   "staged": null, "rollback": null},
            "qm": "Running"}"#;
        let new: Status = serde_json::from_str(text).expect("a status");
        let booted = Image {
            image: "quay.io/ns/os:1".into(),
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
        let again: serde_json::Value =
            serde_json::from_str(&serde_json::to_string(&new).expect("JSON")).expect("JSON");
        assert_eq!(
            again,
            serde_json::from_str::<serde_json::Value>(text).expect("JSON")
        );

        let unknown = serde_json::to_value(Os::unknown(BOOTC_UNAVAILABLE)).expect("JSON");
        assert_eq!(
            unknown,
            serde_json::json!({"state": "Unknown", "reason": "bootc-unavailable"})
        );
        assert_eq!(
            serde_json::from_value::<Os>(unknown).expect("an OS part"),
            Os::unknown(BOOTC_UNAVAILABLE)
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
