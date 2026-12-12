//! `qm-agent`, the OTA agent in QM.
//!
//! ```text
//! qm-agent [--socket <path>] [--answer-limit-seconds <n>]
//!          [--ask-again-seconds <n>] [--seed-dir <path>] [--state-dir <path>]
//!          [--outcome-interval-seconds <n>] [--rejected-interval-seconds <n>]
//!          [--retry-cap-seconds <n>]
//! ```
//!
//! It connects to the socket shared with the host agent (`--socket`, else
//! `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`), asks the host
//! agent for its status and its signals, and logs both. While the host agent
//! is silent it says so and asks again: it waits `--answer-limit-seconds`
//! (default 5) for an answer and `--ask-again-seconds` (default 10) before
//! the next request.
//!
//! With a seed in `--seed-dir` (default `/etc/fleet/seed`) and a device type
//! in the host agent's status, it enrolls the device with the fleet service
//! the seed names, and keeps the device's key and certificate in
//! `--state-dir` (default `/var/lib/qm-agent`): see [`enroll`]. It asks for
//! the outcome of a pending request every `--outcome-interval-seconds`
//! (default 10) and of a rejected one every `--rejected-interval-seconds`
//! (default 300), and tries a fleet service it cannot reach again after 1 s,
//! 2 s, 4 s and so on, up to `--retry-cap-seconds` (default 300).
//!
//! Once the device is enrolled, it holds the device's connection to the MQTT
//! broker the fleet service named, and connects again, with the same waits,
//! whenever the broker cannot be reached: see [`broker`]. A device the broker
//! refuses enrolls anew when its seed holds a new token.
//!
//! Without a seed or a device type it connects to nothing but the shared
//! socket. It never listens.
//!
//! Exit code 2 is a mistake in how it was called, 0 the end on SIGTERM or
//! SIGINT.

mod broker;
mod enroll;
mod fleet;
mod host;
mod reach;
mod seed;
mod state;

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::process::ExitCode;
use std::time::Duration;

use hostlink::Status;
use serde_json::json;
use tokio::signal::unix::{signal, SignalKind};
use tokio::sync::oneshot;

use enroll::Enrollment;

/// How long the host agent has to answer before it counts as unreachable,
/// unless `--answer-limit-seconds` says otherwise.
const ANSWER_LIMIT: Duration = Duration::from_secs(5);

/// The pause before the host agent is asked again, unless
/// `--ask-again-seconds` says otherwise.
const ASK_AGAIN: Duration = Duration::from_secs(10);

/// Where the seed is unless `--seed-dir` says otherwise.
const SEED_DIR: &str = "/etc/fleet/seed";

/// Where the agent keeps its key and certificate unless `--state-dir` says
/// otherwise.
const STATE_DIR: &str = "/var/lib/qm-agent";

/// The pause between two requests for the outcome of a pending enrollment
/// request, unless `--outcome-interval-seconds` says otherwise.
const OUTCOME_INTERVAL: Duration = Duration::from_secs(10);

/// The pause between two requests for the outcome of a rejected enrollment
/// request, unless `--rejected-interval-seconds` says otherwise.
const REJECTED_INTERVAL: Duration = Duration::from_secs(300);

/// The longest pause before the fleet service is tried again, unless
/// `--retry-cap-seconds` says otherwise.
const RETRY_CAP: Duration = Duration::from_secs(300);

const USAGE: &str = "usage: qm-agent [--socket <path>] [--answer-limit-seconds <n>] \
[--ask-again-seconds <n>] [--seed-dir <path>] [--state-dir <path>] \
[--outcome-interval-seconds <n>] [--rejected-interval-seconds <n>] [--retry-cap-seconds <n>]";

/// The flags that take a path.
const PATH_FLAGS: [&str; 3] = ["--socket", "--seed-dir", "--state-dir"];

/// The flags that take a wait in whole seconds.
const WAIT_FLAGS: [&str; 5] = [
    "--answer-limit-seconds",
    "--ask-again-seconds",
    "--outcome-interval-seconds",
    "--rejected-interval-seconds",
    "--retry-cap-seconds",
];

/// What the command line says.
#[derive(Debug, PartialEq)]
pub struct Options {
    /// The socket the `--socket` flag names, if any.
    socket: Option<String>,
    pub answer_limit: Duration,
    pub ask_again: Duration,
    pub seed_dir: PathBuf,
    pub state_dir: PathBuf,
    pub outcome_interval: Duration,
    pub rejected_interval: Duration,
    pub retry_cap: Duration,
}

/// Reads the command line, without the program's name. Each flag is given
/// at most once; the waits are whole seconds, at least 1.
fn parse_args(args: &[String]) -> Result<Options, String> {
    let mut paths: HashMap<&str, &str> = HashMap::new();
    let mut waits: HashMap<&str, Duration> = HashMap::new();
    let mut rest = args.iter();
    while let Some(flag) = rest.next() {
        let flag = flag.as_str();
        let is_path = PATH_FLAGS.contains(&flag);
        if !is_path && !WAIT_FLAGS.contains(&flag) {
            return Err(format!("unexpected argument {flag:?}"));
        }
        if paths.contains_key(flag) || waits.contains_key(flag) {
            return Err(format!("{flag} is given twice"));
        }
        let Some(value) = rest.next() else {
            let what = if is_path {
                "a path"
            } else {
                "a number of seconds"
            };
            return Err(format!("{flag} needs {what}"));
        };
        if is_path {
            paths.insert(flag, value);
            continue;
        }
        match value.parse::<u64>() {
            Ok(seconds) if seconds >= 1 => waits.insert(flag, Duration::from_secs(seconds)),
            _ => {
                return Err(format!(
                    "{flag} needs a whole number of seconds, at least 1"
                ))
            }
        };
    }
    let path =
        |flag: &str, default: &str| PathBuf::from(paths.get(flag).copied().unwrap_or(default));
    let wait = |flag: &str, default: Duration| waits.get(flag).copied().unwrap_or(default);
    Ok(Options {
        socket: paths.get("--socket").map(ToString::to_string),
        answer_limit: wait("--answer-limit-seconds", ANSWER_LIMIT),
        ask_again: wait("--ask-again-seconds", ASK_AGAIN),
        seed_dir: path("--seed-dir", SEED_DIR),
        state_dir: path("--state-dir", STATE_DIR),
        outcome_interval: wait("--outcome-interval-seconds", OUTCOME_INTERVAL),
        rejected_interval: wait("--rejected-interval-seconds", REJECTED_INTERVAL),
        retry_cap: wait("--retry-cap-seconds", RETRY_CAP),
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

/// The agent's two jobs side by side, each of which ends only with the
/// process: the link to the host agent, and the device's way into the fleet,
/// which starts when the host agent has said what the device is.
async fn run(socket: &Path, options: &Options) {
    let (told, status) = oneshot::channel();
    tokio::join!(
        host::run(socket, options.answer_limit, options.ask_again, told),
        fleet_side(socket, options, status),
    );
}

/// Enrolls the device once the host agent's status is known, and then
/// holds its connection to the broker. A device the broker refuses, whose
/// seed holds a new token, enrolls anew.
async fn fleet_side(socket: &Path, options: &Options, status: oneshot::Receiver<Status>) {
    let Ok(status) = status.await else {
        // Nobody tells the status only while the agent ends.
        return std::future::pending().await;
    };
    let did = status.did.clone();
    let mut enrollment = Enrollment::new(options, socket.into(), status);
    loop {
        enrollment.until_enrolled().await;
        broker::hold(options, &did).await;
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
            seed_dir: "/etc/fleet/seed".into(),
            state_dir: "/var/lib/qm-agent".into(),
            outcome_interval: Duration::from_secs(10),
            rejected_interval: Duration::from_secs(300),
            retry_cap: Duration::from_secs(300),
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
    fn reads_the_seed_and_keeps_its_state_where_it_is_told_and_waits_as_it_is_told() {
        let read = parse_args(&args(&[
            "--seed-dir",
            "/seed",
            "--state-dir",
            "/state",
            "--outcome-interval-seconds",
            "1",
            "--rejected-interval-seconds",
            "2",
            "--retry-cap-seconds",
            "4",
        ]));
        assert_eq!(
            read,
            Ok(Options {
                seed_dir: "/seed".into(),
                state_dir: "/state".into(),
                outcome_interval: Duration::from_secs(1),
                rejected_interval: Duration::from_secs(2),
                retry_cap: Duration::from_secs(4),
                ..options(None, 5, 10)
            })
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
            &["--seed-dir"],
            &["--state-dir", "/a", "--state-dir", "/b"],
            &["--outcome-interval-seconds", "0"],
            &["--rejected-interval-seconds", "often"],
            &["--retry-cap-seconds"],
            &["--retry-cap-seconds", "4", "--retry-cap-seconds", "4"],
        ] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }
}
