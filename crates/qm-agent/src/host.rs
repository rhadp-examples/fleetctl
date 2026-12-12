//! The link to the host agent: the QM agent asks for the device's status
//! and its signals over the shared socket, logs both, and keeps the link.

use std::path::Path;
use std::time::Duration;

use hostlink::{Link, Status};
use serde_json::json;
use tokio::sync::oneshot;
use tokio::time::{sleep, timeout, Instant};
use up_rust::communication::ServiceInvocationError;

/// The pause between two tries to connect while the answer limit runs.
const CONNECT_AGAIN: Duration = Duration::from_millis(250);

/// Asks the host agent until its status and its signals are logged, then
/// keeps the link and waits. The status goes to `told` when it is first
/// read. It ends only with the process.
pub async fn run(
    socket: &Path,
    answer_limit: Duration,
    ask_again: Duration,
    told: oneshot::Sender<Status>,
) {
    let mut told = Some(told);
    let _link = loop {
        if let Some(link) = ask(socket, answer_limit, &mut told).await {
            break link;
        }
        sleep(ask_again).await;
    };
    std::future::pending::<()>().await;
}

/// One round: connect, read the status unless it is logged already, read
/// the signals. Returns the link when both answers are logged, and `None`,
/// having logged why, when the host agent has to be asked again.
async fn ask(
    socket: &Path,
    answer_limit: Duration,
    told: &mut Option<oneshot::Sender<Status>>,
) -> Option<Link> {
    let Some(link) = connect(socket, answer_limit).await else {
        unreachable_host_agent("no connection to the shared socket");
        return None;
    };
    if told.is_some() {
        match link.read_status().await {
            Ok(status) => {
                hostlink::log(
                    "info",
                    "host-status",
                    json!({
                        "did": status.did,
                        "architecture": status.architecture,
                        "device_type": status.device_type,
                    }),
                );
                if let Some(told) = told.take() {
                    // Nobody waits for it only while the agent ends.
                    let _ = told.send(status);
                }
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

/// Asks the host agent for its status once more, over a connection of its
/// own that ends with the answer. `None` when it does not answer within the
/// limit.
pub async fn status(socket: &Path, answer_limit: Duration) -> Option<Status> {
    let link = connect(socket, answer_limit).await?;
    link.read_status().await.ok()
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
