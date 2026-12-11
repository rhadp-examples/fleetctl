//! The local link between the host agent and the QM agent: uProtocol
//! messages over Zenoh, on one Unix socket that the host agent listens on
//! and the QM agent connects to.
//!
//! Both agents take everything about the link from here: who is who
//! ([`HOST_AUTHORITY`], [`QM_AUTHORITY`]), what can be asked
//! ([`Operation`]), what the answers hold ([`Status`], [`Signals`]), where
//! the socket is ([`socket_path`]) and how each side opens its Zenoh session
//! ([`config`]). [`Link`] is the asking side.

pub mod config;
mod link;

use std::collections::BTreeMap;
use std::path::PathBuf;

use serde::{Deserialize, Serialize};
use up_rust::{StaticUriProvider, UUri};

pub use link::Link;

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

/// What the QM agent may ask of the host agent. The list is complete: the
/// host agent refuses every other resource of its own.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Operation {
    /// The device's DID and architecture.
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

/// Writes one JSON object as one line to stderr: an agent's log. `fields`
/// is an object; `level` and `event` are added to it.
pub fn log(level: &str, event: &str, mut fields: serde_json::Value) {
    if let Some(object) = fields.as_object_mut() {
        object.insert("level".into(), level.into());
        object.insert("event".into(), event.into());
    }
    eprintln!("{fields}");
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
