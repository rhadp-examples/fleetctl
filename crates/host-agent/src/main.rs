//! `host-agent`, the OTA agent on the host.
//!
//! ```text
//! host-agent [--socket <path>] [--device-state-socket <path>] [--machine-id-file <path>]
//! ```
//!
//! It listens on the socket shared with QM (`--socket`, else
//! `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`) and on nothing
//! else, and answers the operations of [`hostlink::Operation`]; a request
//! for anything else is refused. Exit code 2 is a mistake in how it was
//! called, 1 a failure, 0 the end on SIGTERM or SIGINT.

mod requests;

use std::path::{Path, PathBuf};
use std::process::ExitCode;
use std::sync::Arc;

use serde_json::json;
use tokio::signal::unix::{signal, SignalKind};
use up_rust::{UTransport, UUri};
use up_transport_zenoh::UPTransportZenoh;

use requests::Requests;

/// The file the DID is read from unless `--machine-id-file` names another.
const MACHINE_ID_FILE: &str = "/etc/machine-id";

const USAGE: &str =
    "usage: host-agent [--socket <path>] [--device-state-socket <path>] [--machine-id-file <path>]";

/// What the command line names.
#[derive(Debug, Default, PartialEq, Eq)]
struct Call {
    socket: Option<String>,
    device_state_socket: Option<String>,
    machine_id_file: Option<String>,
}

/// Reads the command line, without the program's name.
fn parse_args(args: &[String]) -> Result<Call, String> {
    let mut call = Call::default();
    let mut args = args.iter();
    while let Some(arg) = args.next() {
        let slot = match arg.as_str() {
            "--socket" => &mut call.socket,
            "--device-state-socket" => &mut call.device_state_socket,
            "--machine-id-file" => &mut call.machine_id_file,
            other => return Err(format!("unexpected argument {other:?}")),
        };
        *slot = Some(args.next().ok_or(format!("{arg} needs a path"))?.clone());
    }
    Ok(call)
}

/// Reads the device's id from the machine-id file: 32 lowercase hexadecimal
/// characters, with or without one trailing newline.
fn read_did(file: &Path) -> Result<String, String> {
    let text = std::fs::read_to_string(file).map_err(|e| e.to_string())?;
    let did = text.strip_suffix('\n').unwrap_or(&text);
    let hex = |c: char| c.is_ascii_digit() || ('a'..='f').contains(&c);
    if did.len() == 32 && did.chars().all(hex) {
        Ok(did.to_string())
    } else {
        Err("it does not hold 32 lowercase hexadecimal characters".into())
    }
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let call = match parse_args(&args) {
        Ok(call) => call,
        Err(err) => {
            eprintln!("host-agent: {err}; {USAGE}");
            return ExitCode::from(2);
        }
    };
    let socket = hostlink::socket_path(call.socket.as_deref());
    let device_state = device_state::client::socket_path(call.device_state_socket.as_deref());
    let machine_id = PathBuf::from(call.machine_id_file.as_deref().unwrap_or(MACHINE_ID_FILE));

    // Before anything is created: without a DID there is no device to
    // answer for.
    let did = match read_did(&machine_id) {
        Ok(did) => did,
        Err(err) => {
            eprintln!("host-agent: {}: {err}", machine_id.display());
            return ExitCode::from(1);
        }
    };
    match serve(&socket, device_state, did).await {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            eprintln!("host-agent: {err}");
            ExitCode::from(1)
        }
    }
}

/// Listens on the shared socket and answers requests until SIGTERM or
/// SIGINT, then removes the socket.
async fn serve(socket: &Path, device_state: PathBuf, did: String) -> Result<(), String> {
    let mut terminate =
        signal(SignalKind::terminate()).map_err(|e| format!("cannot wait for SIGTERM: {e}"))?;
    let mut interrupt =
        signal(SignalKind::interrupt()).map_err(|e| format!("cannot wait for SIGINT: {e}"))?;

    if let Some(dir) = socket.parent().filter(|d| !d.as_os_str().is_empty()) {
        std::fs::create_dir_all(dir)
            .map_err(|e| format!("cannot create {}: {e}", dir.display()))?;
    }
    let listen = |e: up_rust::UStatus| format!("cannot listen on {}: {e}", socket.display());
    let transport = UPTransportZenoh::builder(hostlink::HOST_AUTHORITY)
        .map_err(listen)?
        .with_config(hostlink::config::listening(socket).map_err(listen)?)
        .build()
        .await
        .map(Arc::new)
        .map_err(listen)?;

    // One listener for every request to any resource of the host agent: the
    // five operations are answered, and so is everything else, with a
    // refusal.
    let requests = Arc::new(Requests::new(transport.clone(), did.clone(), device_state));
    transport
        .register_listener(
            &UUri::any(),
            Some(&hostlink::host_resource(0xFFFF)),
            requests,
        )
        .await
        .map_err(listen)?;
    hostlink::log("info", "started", json!({"socket": socket, "did": did}));

    tokio::select! {
        _ = terminate.recv() => {}
        _ = interrupt.recv() => {}
    }
    remove_socket(socket);
    hostlink::log("info", "stopped", json!({"socket": socket}));
    // The session's own shutdown can take longer than a service manager
    // waits; nothing is left to flush.
    std::process::exit(0);
}

/// Removes the socket file and the lock file Zenoh keeps beside it.
fn remove_socket(socket: &Path) {
    let _ = std::fs::remove_file(socket);
    let mut lock = socket.as_os_str().to_owned();
    lock.push(".lock");
    let _ = std::fs::remove_file(lock);
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(ToString::to_string).collect()
    }

    #[test]
    fn reads_the_command_line() {
        assert_eq!(parse_args(&args(&[])), Ok(Call::default()));
        let call = parse_args(&args(&[
            "--machine-id-file",
            "/m",
            "--socket",
            "/s",
            "--device-state-socket",
            "/d",
        ]))
        .expect("three paths");
        assert_eq!(call.socket.as_deref(), Some("/s"));
        assert_eq!(call.device_state_socket.as_deref(), Some("/d"));
        assert_eq!(call.machine_id_file.as_deref(), Some("/m"));
        for bad in [&["--socket"][..], &["serve"], &["--verbose", "x"]] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }
}
