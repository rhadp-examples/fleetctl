//! `qm-agent`, the OTA agent in QM.
//!
//! ```text
//! qm-agent [--socket <path>]
//! ```
//!
//! In this version it proves the link to the host agent: it connects to the
//! shared socket (`--socket`, else `$HOSTLINK_SOCKET`, else
//! `/run/hostlink/hostlink.sock`), listens on nothing and connects to
//! nothing else, asks the host agent for its status and its signals, and
//! logs both. While the host agent is silent it says so and asks again.
//! Exit code 2 is a mistake in how it was called, 0 the end on SIGTERM or
//! SIGINT.

use std::path::Path;
use std::process::ExitCode;
use std::time::Duration;

use hostlink::Link;
use serde_json::json;
use tokio::signal::unix::{signal, SignalKind};
use tokio::time::{sleep, timeout, Instant};
use up_rust::communication::ServiceInvocationError;

/// How long the host agent has to answer before it counts as unreachable.
const ANSWER_LIMIT: Duration = Duration::from_secs(5);

/// The pause before the host agent is asked again.
const ASK_AGAIN: Duration = Duration::from_secs(10);

/// The pause between two tries to connect while the answer limit runs.
const CONNECT_AGAIN: Duration = Duration::from_millis(250);

const USAGE: &str = "usage: qm-agent [--socket <path>]";

/// Reads the command line, without the program's name: the socket the
/// `--socket` flag names, if any.
fn parse_args(args: &[String]) -> Result<Option<String>, String> {
    match args {
        [] => Ok(None),
        [flag, path] if flag == "--socket" => Ok(Some(path.clone())),
        [flag] if flag == "--socket" => Err("--socket needs a path".into()),
        [other, ..] => Err(format!("unexpected argument {other:?}")),
    }
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let socket = match parse_args(&args) {
        Ok(flag) => hostlink::socket_path(flag.as_deref()),
        Err(err) => {
            eprintln!("qm-agent: {err}; {USAGE}");
            return ExitCode::from(2);
        }
    };
    let (Ok(mut terminate), Ok(mut interrupt)) = (
        signal(SignalKind::terminate()),
        signal(SignalKind::interrupt()),
    ) else {
        eprintln!("qm-agent: cannot wait for signals");
        return ExitCode::from(1);
    };
    hostlink::log("info", "started", json!({"socket": socket}));
    tokio::select! {
        () = run(&socket) => {}
        _ = terminate.recv() => {}
        _ = interrupt.recv() => {}
    }
    hostlink::log("info", "stopped", json!({}));
    // The session's own shutdown can take longer than a service manager
    // waits; nothing is left to flush.
    std::process::exit(0);
}

/// Asks the host agent until its status and its signals are logged, then
/// keeps the link and waits. It ends only with the process.
async fn run(socket: &Path) {
    let mut status_logged = false;
    let _link = loop {
        if let Some(link) = ask(socket, &mut status_logged).await {
            break link;
        }
        sleep(ASK_AGAIN).await;
    };
    std::future::pending::<()>().await;
}

/// One round: connect, read the status unless it is logged already, read
/// the signals. Returns the link when both answers are logged, and `None`,
/// having logged why, when the host agent has to be asked again.
async fn ask(socket: &Path, status_logged: &mut bool) -> Option<Link> {
    let Some(link) = connect(socket).await else {
        unreachable_host_agent("no connection to the shared socket");
        return None;
    };
    if !*status_logged {
        match link.read_status().await {
            Ok(status) => {
                hostlink::log(
                    "info",
                    "host-status",
                    json!({"did": status.did, "architecture": status.architecture}),
                );
                *status_logged = true;
            }
            Err(err) => {
                unreachable_host_agent(&err.to_string());
                return None;
            }
        }
    }
    match link.read_signals().await {
        Ok(signals) => {
            hostlink::log("info", "signals", json!({"signals": signals.signals}));
            Some(link)
        }
        Err(ServiceInvocationError::Unavailable(reason)) => {
            hostlink::log("warn", "signals-unavailable", json!({"reason": reason}));
            None
        }
        Err(err) => {
            unreachable_host_agent(&err.to_string());
            None
        }
    }
}

fn unreachable_host_agent(reason: &str) {
    hostlink::log("warn", "host-agent-unreachable", json!({"reason": reason}));
}

/// Connects to the shared socket, trying again until the answer limit has
/// passed: a host agent that is not listening yet is one that has not
/// answered yet.
async fn connect(socket: &Path) -> Option<Link> {
    let deadline = Instant::now() + ANSWER_LIMIT;
    loop {
        let left = deadline.saturating_duration_since(Instant::now());
        if left.is_zero() {
            return None;
        }
        if socket.exists() {
            if let Ok(Ok(link)) = timeout(left, Link::connect(socket)).await {
                return Some(link);
            }
        }
        sleep(CONNECT_AGAIN.min(deadline.saturating_duration_since(Instant::now()))).await;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(ToString::to_string).collect()
    }

    #[test]
    fn reads_the_command_line() {
        assert_eq!(parse_args(&args(&[])), Ok(None));
        assert_eq!(
            parse_args(&args(&["--socket", "/s"])),
            Ok(Some("/s".into()))
        );
        for bad in [&["--socket"][..], &["serve"], &["--socket", "/s", "more"]] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }
}
