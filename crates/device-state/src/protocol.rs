//! What goes over the service's socket: each connection carries one request
//! as one line of JSON and is answered with one line of JSON.

use std::collections::BTreeMap;
use std::time::Duration;

use serde::{Deserialize, Serialize};

/// The socket the service listens on unless told otherwise.
pub const DEFAULT_SOCKET: &str = "/run/device-state/device-state.sock";

/// The environment variable that names the socket.
pub const SOCKET_ENV: &str = "DEVICE_STATE_SOCKET";

/// How long the service waits for a request and a client for its answer.
pub const LIMIT: Duration = Duration::from_secs(2);

/// The longest request or answer, in bytes: 256 signals of the longest name
/// and value fit several times.
pub const MAX_LINE: u64 = 1024 * 1024;

/// The error type of a set that would hold too many signals.
pub const TOO_MANY_SIGNALS: &str = "too-many-signals";

/// The error type of a request the service cannot read or will not store.
pub const INVALID_REQUEST: &str = "invalid-request";

/// A request to the service.
#[derive(Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(tag = "op", rename_all = "lowercase", deny_unknown_fields)]
pub enum Request {
    /// Answer with every signal.
    Get,
    /// Store these signals, then answer with every signal.
    Set { signals: BTreeMap<String, String> },
}

/// The service's answer.
#[derive(Debug, Serialize, Deserialize, PartialEq, Eq)]
#[serde(untagged)]
pub enum Answer {
    /// Every signal the service holds, by name.
    Signals { signals: BTreeMap<String, String> },
    /// Why the request was refused.
    Refused { error: Refusal },
}

/// A refusal: its type, and a sentence for a person.
#[derive(Debug, Serialize, Deserialize, PartialEq, Eq)]
pub struct Refusal {
    #[serde(rename = "type")]
    pub kind: String,
    pub message: String,
}
