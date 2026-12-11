//! `qm-agent`, the OTA agent in QM.
//!
//! ```text
//! qm-agent [--socket <path>] [--answer-limit-seconds <n>]
//!          [--ask-again-seconds <n>]
//! ```
//!
//! In this version it proves the link to the host agent: it connects to the
//! shared socket (`--socket`, else `$HOSTLINK_SOCKET`, else
//! `/run/hostlink/hostlink.sock`), listens on nothing and connects to
//! nothing else, asks the host agent for its status and its signals, and
//! logs both. While the host agent is silent it says so and asks again:
//! it waits `--answer-limit-seconds` (default 5) for an answer and
//! `--ask-again-seconds` (default 10) before the next request.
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

/// How long the host agent has to answer before it counts as unreachable,
/// unless `--answer-limit-seconds` says otherwise.
const ANSWER_LIMIT: Duration = Duration::from_secs(5);

/// The pause before the host agent is asked again, unless
/// `--ask-again-seconds` says otherwise.
const ASK_AGAIN: Duration = Duration::from_secs(10);

/// The pause between two tries to connect while the answer limit runs.
const CONNECT_AGAIN: Duration = Duration::from_millis(250);

const USAGE: &str =
    "usage: qm-agent [--socket <path>] [--answer-limit-seconds <n>] [--ask-again-seconds <n>]";

/// What the command line says.
#[derive(Debug, PartialEq)]
struct Options {
    /// The socket the `--socket` flag names, if any.
    socket: Option<String>,
    answer_limit: Duration,
    ask_again: Duration,
}

/// Reads the command line, without the program's name. Each flag is given
/// at most once; the two waits are whole seconds, at least 1.
fn parse_args(args: &[String]) -> Result<Options, String> {
    let mut socket = None;
    let mut answer_limit = None;
    let mut ask_again = None;
    let mut rest = args.iter();
    while let Some(flag) = rest.next() {
        let seen = match flag.as_str() {
            "--socket" => socket.is_some(),
            "--answer-limit-seconds" => answer_limit.is_some(),
            "--ask-again-seconds" => ask_again.is_some(),
            _ => return Err(format!("unexpected argument {flag:?}")),
        };
        if seen {
            return Err(format!("{flag} is given twice"));
        }
        let Some(value) = rest.next() else {
            let what = if flag == "--socket" {
                "a path"
            } else {
                "a number of seconds"
            };
            return Err(format!("{flag} needs {what}"));
        };
        if flag == "--socket" {
            socket = Some(value.clone());
            continue;
        }
        let wait = match value.parse::<u64>() {
            Ok(seconds) if seconds >= 1 => Duration::from_secs(seconds),
            _ => {
                return Err(format!(
                    "{flag} needs a whole number of seconds, at least 1"
                ))
            }
        };
        if flag == "--answer-limit-seconds" {
            answer_limit = Some(wait);
        } else {
            ask_again = Some(wait);
        }
    }
    Ok(Options {
        socket,
        answer_limit: answer_limit.unwrap_or(ANSWER_LIMIT),
        ask_again: ask_again.unwrap_or(ASK_AGAIN),
    })
}

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let options = match parse_args(&args) {
        Ok(options) => options,
        Err(err) => {
            eprintln!("qm-agent: {err}; {USAGE}");
            return ExitCode::from(2);
        }
    };
    let socket = hostlink::socket_path(options.socket.as_deref());
    let (Ok(mut terminate), Ok(mut interrupt)) = (
        signal(SignalKind::terminate()),
        signal(SignalKind::interrupt()),
    ) else {
        eprintln!("qm-agent: cannot wait for signals");
        return ExitCode::from(1);
    };
    hostlink::log("info", "started", json!({"socket": socket}));
    tokio::select! {
        () = run(&socket, &options) => {}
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
async fn run(socket: &Path, options: &Options) {
    let mut status_logged = false;
    let _link = loop {
        if let Some(link) = ask(socket, options.answer_limit, &mut status_logged).await {
            break link;
        }
        sleep(options.ask_again).await;
    };
    std::future::pending::<()>().await;
}

/// One round: connect, read the status unless it is logged already, read
/// the signals. Returns the link when both answers are logged, and `None`,
/// having logged why, when the host agent has to be asked again.
async fn ask(socket: &Path, answer_limit: Duration, status_logged: &mut bool) -> Option<Link> {
    let Some(link) = connect(socket, answer_limit).await else {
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
async fn connect(socket: &Path, answer_limit: Duration) -> Option<Link> {
    let deadline = Instant::now() + answer_limit;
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

    fn options(socket: Option<&str>, answer_limit: u64, ask_again: u64) -> Options {
        Options {
            socket: socket.map(Into::into),
            answer_limit: Duration::from_secs(answer_limit),
            ask_again: Duration::from_secs(ask_again),
        }
    }

    #[test]
    fn waits_5_s_for_an_answer_and_10_s_before_asking_again_unless_told_otherwise() {
        assert_eq!(parse_args(&args(&[])), Ok(options(None, 5, 10)));
        assert_eq!(
            parse_args(&args(&["--socket", "/s"])),
            Ok(options(Some("/s"), 5, 10))
        );
        assert_eq!(
            parse_args(&args(&["--answer-limit-seconds", "1"])),
            Ok(options(None, 1, 10))
        );
        assert_eq!(
            parse_args(&args(&[
                "--ask-again-seconds",
                "2",
                "--socket",
                "/s",
                "--answer-limit-seconds",
                "3"
            ])),
            Ok(options(Some("/s"), 3, 2))
        );
    }

    #[test]
    fn refuses_a_command_line_it_cannot_read() {
        for bad in [
            &["--socket"][..],
            &["serve"],
            &["--socket", "/s", "more"],
            &["--socket", "/s", "--socket", "/t"],
            &["--answer-limit-seconds"],
            &["--answer-limit-seconds", "0"],
            &["--answer-limit-seconds", "1.5"],
            &["--answer-limit-seconds", "1", "--answer-limit-seconds", "2"],
            &["--ask-again-seconds", "-1"],
            &["--ask-again-seconds", "soon"],
        ] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }
}
