//! The link to the host agent: the QM agent asks for the device's status
//! and its signals over the shared socket, again and again, logs what is new
//! in the answers, and keeps the last ones as a [`Reading`] for the
//! inventory.
//!
//! A host agent that answers is asked every `--poll-interval-seconds`. One
//! that does not answer within the limit is silent: the agent says so, holds
//! nothing of the host for known, and asks again over a new connection after
//! `--ask-again-seconds`. A host agent whose device-state service is
//! unavailable answers its status all the same, and only the signals are
//! unknown.

use std::path::Path;
use std::time::Duration;

use hostlink::{Link, Signals, Status, DEVICE_STATE_UNAVAILABLE, UNKNOWN};
use serde_json::{json, Value};
use tokio::sync::{oneshot, watch};
use tokio::time::{sleep, timeout, Instant};
use up_rust::communication::ServiceInvocationError;

use crate::Options;

/// The `state` of a part of the inventory that the host agent told.
const KNOWN: &str = "Known";

/// Why a part of the inventory is unknown while the host agent is silent.
const HOST_AGENT_UNREACHABLE: &str = "host-agent-unreachable";

/// What the host agent last answered, as the inventory holds it.
#[derive(Clone, Debug, PartialEq)]
pub struct Reading {
    /// The OS images: the three slots, or `state` and `reason` when they
    /// are unknown.
    pub os: Value,
    /// QM's state: `Running`, `Stopped` or `Unknown`.
    pub qm: &'static str,
    /// The signals: `state` `Known` with `values`, or `state` and `reason`
    /// when they are unknown.
    pub signals: Value,
}

impl Reading {
    /// What is known of the host while its agent does not answer: nothing.
    pub fn unreachable() -> Reading {
        let unknown = json!({"state": UNKNOWN, "reason": HOST_AGENT_UNREACHABLE});
        Reading {
            os: unknown.clone(),
            qm: UNKNOWN,
            signals: unknown,
        }
    }

    /// What the host agent answered: its status, and the signals unless the
    /// device-state service was unavailable to it.
    pub fn answered(status: &Status, signals: Option<&Signals>) -> Reading {
        Reading {
            os: serde_json::to_value(&status.os).unwrap_or(Value::Null),
            qm: status.qm.name(),
            signals: match signals {
                Some(told) => json!({"state": KNOWN, "values": told.signals}),
                None => json!({"state": UNKNOWN, "reason": DEVICE_STATE_UNAVAILABLE}),
            },
        }
    }
}

/// The pause between two tries to connect while the answer limit runs.
const CONNECT_AGAIN: Duration = Duration::from_millis(250);

/// What the log last said of the host agent's answers, so that an answer is
/// logged when it is new and not with every round.
#[derive(Default)]
struct Said {
    status: Option<Status>,
    /// The signals, or `None` for a device-state service that was
    /// unavailable.
    signals: Option<Option<Signals>>,
}

impl Said {
    /// Logs the answers of a round, each unless it is what was logged last.
    fn answers(&mut self, status: &Status, signals: Option<&Signals>) {
        if self.status.as_ref() != Some(status) {
            hostlink::log(
                "info",
                "host-status",
                json!({
                    "did": status.did,
                    "architecture": status.architecture,
                    "device_type": status.device_type,
                    "os": status.os,
                    "qm": status.qm,
                }),
            );
            self.status = Some(status.clone());
        }
        if self.signals.as_ref().map(Option::as_ref) != Some(signals) {
            match signals {
                Some(told) => hostlink::log("info", "signals", json!({"signals": told.signals})),
                None => hostlink::log(
                    "warn",
                    "signals-unavailable",
                    json!({"reason": DEVICE_STATE_UNAVAILABLE}),
                ),
            }
            self.signals = Some(signals.cloned());
        }
    }
}

/// Asks the host agent for its status and its signals, round after round,
/// and keeps what it answered in `reading`. The status goes to `told` when
/// it is first read. It ends only with the process.
pub async fn run(
    socket: &Path,
    options: &Options,
    told: oneshot::Sender<Status>,
    reading: &watch::Sender<Reading>,
) {
    let mut told = Some(told);
    let mut said = Said::default();
    let mut link: Option<Link> = None;
    loop {
        if link.is_none() {
            link = connect(socket, options.answer_limit).await;
        }
        let round = match &link {
            Some(link) => ask(link).await,
            None => Round::Silent(None, "no connection to the shared socket".into()),
        };
        let pause = match round {
            Round::Answered(status, signals) => {
                said.answers(&status, signals.as_ref());
                keep(reading, Reading::answered(&status, signals.as_ref()));
                tell(&mut told, *status);
                options.poll_interval
            }
            Round::Silent(status, reason) => {
                hostlink::log("warn", "host-agent-unreachable", json!({"reason": reason}));
                // A link that carried no answer carries none later: the next
                // round has a new one. What the host agent says then is new.
                link = None;
                said = Said::default();
                keep(reading, Reading::unreachable());
                if let Some(status) = status {
                    tell(&mut told, *status);
                }
                options.ask_again
            }
        };
        sleep(pause).await;
    }
}

/// How a round of questions ended.
enum Round {
    /// The host agent answered: its status, and its signals unless the
    /// device-state service did not give it any.
    Answered(Box<Status>, Option<Signals>),
    /// The host agent is silent: why, with the status if that still came.
    Silent(Option<Box<Status>>, String),
}

/// One round over a link: the status, then the signals.
async fn ask(link: &Link) -> Round {
    let status = match link.read_status().await {
        Ok(status) => Box::new(status),
        Err(err) => return Round::Silent(None, err.to_string()),
    };
    match link.read_signals().await {
        Ok(signals) => Round::Answered(status, Some(signals)),
        Err(ServiceInvocationError::Unavailable(_)) => Round::Answered(status, None),
        Err(err) => Round::Silent(Some(status), err.to_string()),
    }
}

/// Keeps a reading, and wakes who waits for one only when it differs from
/// the one before it.
fn keep(reading: &watch::Sender<Reading>, now: Reading) {
    reading.send_if_modified(|kept| {
        let differs = *kept != now;
        if differs {
            *kept = now;
        }
        differs
    });
}

/// Hands the first status on, once.
fn tell(told: &mut Option<oneshot::Sender<Status>>, status: Status) {
    if let Some(told) = told.take() {
        // Nobody waits for it only while the agent ends.
        let _ = told.send(status);
    }
}

/// Asks the host agent for its status once more, over a connection of its
/// own that ends with the answer. `None` when it does not answer within the
/// limit.
pub async fn status(socket: &Path, answer_limit: Duration) -> Option<Status> {
    let link = connect(socket, answer_limit).await?;
    link.read_status().await.ok()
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
