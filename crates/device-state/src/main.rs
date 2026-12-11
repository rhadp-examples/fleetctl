//! `device-state`: the service that holds the device's signals, and the
//! commands that set and read them.
//!
//! ```text
//! device-state serve [--socket <path>]
//! device-state set <name>=<value>... [--socket <path>]
//! device-state get [--socket <path>]
//! ```
//!
//! The socket is `--socket`, else `$DEVICE_STATE_SOCKET`, else
//! `/run/device-state/device-state.sock`. `set` and `get` print
//! `{"signals": {...}}`. Exit code 2 is a mistake in how the command was
//! called, 1 a failure.

use std::path::Path;
use std::process::ExitCode;

use device_state::client::{self, Signals};
use device_state::{service, signals};
use serde_json::json;

const USAGE: &str = "usage: device-state serve | set <name>=<value>... | get  [--socket <path>]";

/// A mistake in how the command was called.
fn usage(message: &str) -> ExitCode {
    eprintln!("device-state: {message}; {USAGE}");
    ExitCode::from(2)
}

/// A failure, with the line that says which.
fn failure(message: &str) -> ExitCode {
    eprintln!("{message}");
    ExitCode::from(1)
}

fn print(signals: &Signals) -> ExitCode {
    println!("{}", json!({"signals": signals}));
    ExitCode::SUCCESS
}

fn report(err: &client::Error) -> ExitCode {
    match err {
        client::Error::Unreachable(_) => failure(&err.to_string()),
        _ => failure(&format!("device-state: {err}")),
    }
}

fn main() -> ExitCode {
    let mut args = std::env::args().skip(1);
    let Some(command) = args.next() else {
        return usage("no command");
    };
    // --socket may stand anywhere after the command; the rest are operands.
    let mut socket_flag = None;
    let mut operands = Vec::new();
    while let Some(arg) = args.next() {
        if arg == "--socket" {
            match args.next() {
                Some(path) => socket_flag = Some(path),
                None => return usage("--socket needs a path"),
            }
        } else {
            operands.push(arg);
        }
    }
    let socket = client::socket_path(socket_flag.as_deref());

    match command.as_str() {
        "serve" if operands.is_empty() => serve(&socket),
        "get" if operands.is_empty() => match client::get(&socket) {
            Ok(signals) => print(&signals),
            Err(err) => report(&err),
        },
        "set" => set(&socket, &operands),
        "serve" | "get" => usage(&format!("unexpected argument {:?}", operands[0])),
        other => usage(&format!("unknown command {other:?}")),
    }
}

fn serve(socket: &Path) -> ExitCode {
    match service::serve(socket) {
        Ok(never) => match never {},
        Err(why) => failure(&format!("device-state: {why}")),
    }
}

/// Checks every pair before anything is sent, so that one bad argument
/// stores nothing.
fn set(socket: &Path, pairs: &[String]) -> ExitCode {
    if pairs.is_empty() {
        return usage("set needs at least one <name>=<value>");
    }
    let mut wanted = Signals::new();
    for arg in pairs {
        match signals::parse_pair(arg) {
            Ok((name, value)) => {
                wanted.insert(name, value);
            }
            Err(why) => return usage(&format!("{arg:?}: {why}")),
        }
    }
    match client::set(socket, wanted) {
        Ok(signals) => print(&signals),
        Err(err) => report(&err),
    }
}
