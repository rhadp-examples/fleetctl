//! The service's client: one request, one answer, within two seconds.

use std::collections::BTreeMap;
use std::fmt;
use std::io::{BufRead, BufReader, Read, Write};
use std::os::unix::net::UnixStream;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant};

use crate::protocol::{
    Answer, Request, DEFAULT_SOCKET, LIMIT, MAX_LINE, SOCKET_ENV, TOO_MANY_SIGNALS,
};

/// The signals of a device, by name.
pub type Signals = BTreeMap<String, String>;

/// Why a call to the service failed.
#[derive(Debug, PartialEq, Eq)]
pub enum Error {
    /// No service answered on the socket in time.
    Unreachable(PathBuf),
    /// The set would bring the service above its limit.
    TooManySignals(String),
    /// The service refused the request for another reason.
    Refused(String),
}

impl fmt::Display for Error {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        match self {
            Error::Unreachable(socket) => {
                write!(
                    f,
                    "device-state service unreachable at {}",
                    socket.display()
                )
            }
            Error::TooManySignals(message) => write!(f, "{TOO_MANY_SIGNALS}: {message}"),
            Error::Refused(message) => write!(f, "{message}"),
        }
    }
}

impl std::error::Error for Error {}

/// The socket to use: `flag` when given, else `$DEVICE_STATE_SOCKET`, else
/// the default.
#[must_use]
pub fn socket_path(flag: Option<&str>) -> PathBuf {
    match flag {
        Some(path) => PathBuf::from(path),
        None => std::env::var_os(SOCKET_ENV)
            .filter(|v| !v.is_empty())
            .map_or_else(|| PathBuf::from(DEFAULT_SOCKET), PathBuf::from),
    }
}

/// Asks the service on `socket` for every signal.
///
/// # Errors
///
/// [`Error::Unreachable`] when no service answers within two seconds.
pub fn get(socket: &Path) -> Result<Signals, Error> {
    call(socket, &Request::Get)
}

/// Has the service on `socket` store `signals`, and returns every signal it
/// then holds.
///
/// # Errors
///
/// [`Error::Unreachable`] when no service answers within two seconds, and
/// the service's refusal when it stores nothing.
pub fn set(socket: &Path, signals: Signals) -> Result<Signals, Error> {
    call(socket, &Request::Set { signals })
}

fn call(socket: &Path, request: &Request) -> Result<Signals, Error> {
    let unreachable = || Error::Unreachable(socket.to_path_buf());
    let line = exchange(socket, request).ok_or_else(unreachable)?;
    match serde_json::from_str(&line).map_err(|_| unreachable())? {
        Answer::Signals { signals } => Ok(signals),
        Answer::Refused { error } if error.kind == TOO_MANY_SIGNALS => {
            Err(Error::TooManySignals(error.message))
        }
        Answer::Refused { error } => Err(Error::Refused(error.message)),
    }
}

/// Sends the request and reads the answer's line; `None` when the service
/// did not answer with one in time.
fn exchange(socket: &Path, request: &Request) -> Option<String> {
    let deadline = Instant::now() + LIMIT;
    // A zero timeout means "no timeout" to the socket.
    let remaining = || {
        deadline
            .saturating_duration_since(Instant::now())
            .max(Duration::from_millis(1))
    };
    let mut stream = UnixStream::connect(socket).ok()?;
    stream.set_write_timeout(Some(remaining())).ok()?;
    let mut line = serde_json::to_string(request).ok()?;
    line.push('\n');
    stream.write_all(line.as_bytes()).ok()?;

    stream.set_read_timeout(Some(remaining())).ok()?;
    let mut answer = String::new();
    let mut reader = BufReader::new(stream.take(MAX_LINE));
    while !answer.ends_with('\n') {
        if Instant::now() >= deadline {
            return None;
        }
        reader
            .get_ref()
            .get_ref()
            .set_read_timeout(Some(remaining()))
            .ok()?;
        match reader.read_line(&mut answer) {
            Ok(0) | Err(_) => return None,
            Ok(_) => {}
        }
    }
    Some(answer)
}
