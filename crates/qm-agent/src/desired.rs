//! The device's desired state: what the fleet service says the device should
//! run, as the device asks for it and takes it in.
//!
//! The agent reconciles when a connection to the broker begins, when the
//! fleet service nudges it, and when it has not done so for
//! `--reconcile-interval-seconds`: it asks the fleet service's method
//! [`DESIRED_STATE`] for the desired state of this device, waits at most
//! [`ANSWER_LIMIT`] for the answer, and takes it in. A desired state that
//! was taken in is kept in memory and, as it was answered, in the file
//! [`DESIRED`] of the state directory; from then on the inventory names its
//! change number and its update mode, and the agent brings the apps to the
//! revisions it names (see [`crate::apps`]) and asks the host agent for the
//! OS image it names (see [`crate::os`]).
//!
//! An answer that is no desired state of the whole shape is taken in in no
//! part: the device keeps the one it had, and its inventory says so until a
//! later answer is one. A request that fails, or that is not answered in
//! time, is logged as `desired-state-unavailable`, and the next nudge,
//! connection or interval is the next try.
//!
//! A nudge is a request to the device's method [`RECONCILE`]. The agent
//! answers it at once, before it asks for anything: the response is what
//! tells the fleet service that the device heard it.
//!
//! The broker lets a device subscribe to `fleet/<its DID>` and to nothing
//! else, so the agent has one listener there for everything the fleet
//! service sends it, and tells the responses to its own requests from the
//! nudges itself. The listener is registered again on every connection:
//! each is a new transport.

use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde::Deserialize;
use serde_json::json;
use tokio::sync::{mpsc, watch};
use tokio::time::{timeout_at, Instant};
use up_rust::{UCode, UListener, UMessage, UMessageBuilder, UUri, UUID};

use crate::approval::Approval;
use crate::broker::{self, Unsent, Uplink};
use crate::inventory::{self, at, changed};
use crate::state::State;

/// The file of the state directory that holds the desired state the device
/// last took in, as the fleet service answered it.
pub const DESIRED: &str = "desired.json";

/// The fleet service's method that answers a device's desired state.
pub const DESIRED_STATE: u16 = 1;

/// The device's method the fleet service nudges.
pub const RECONCILE: u16 = 1;

/// The device's resource its requests come from and their responses go to.
const REPLIES: u16 = 0;

/// How long the fleet service has to answer a request for the desired state.
const ANSWER_LIMIT: Duration = Duration::from_secs(5);

/// The pause before a connection the agent could not listen on is tried
/// again: a device that hears nothing is not left so for a whole interval.
const LISTEN_AGAIN: Duration = Duration::from_secs(5);

/// How a device takes an update.
#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(rename_all = "lowercase")]
pub enum UpdateMode {
    Automatic,
    Safe,
}

impl UpdateMode {
    /// The mode as the fleet service and the inventory name it.
    pub fn name(self) -> &'static str {
        match self {
            UpdateMode::Automatic => "automatic",
            UpdateMode::Safe => "safe",
        }
    }
}

/// A desired state the agent took in.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct DesiredState {
    /// The number of the change that made it.
    pub change: u64,
    pub update_mode: UpdateMode,
    /// The OS image the device should run, as the fleet service names it:
    /// a reference pinned by digest. None for a device without a release.
    pub os_image: Option<String>,
    /// The apps the device should run, in the order the fleet service names
    /// them.
    pub apps: Vec<App>,
    /// What an operator decided of the changes the device holds back; none
    /// in an answer without the key.
    pub approvals: Vec<Approval>,
    /// Whether an operator forced this desired state: every change of it
    /// that disturbs the device is activated without an approval, except
    /// one an operator denied. False in an answer without the key.
    pub force: bool,
}

impl DesiredState {
    /// What the inventory says of this desired state.
    fn named(&self) -> inventory::Desired {
        inventory::Desired {
            change: self.change,
            update_mode: self.update_mode.name().into(),
            invalid: false,
        }
    }
}

/// The desired state as the fleet service answers it. An answer with a key
/// that is not here, without one that is, or with a value of another type is
/// none. Nothing reads the release's name, which the agent does not act
/// on: it is here so that an answer is held to its whole shape.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
#[allow(dead_code)]
struct Answer {
    change: u64,
    #[serde(deserialize_with = "nullable")]
    release: Option<String>,
    update_mode: UpdateMode,
    #[serde(deserialize_with = "nullable")]
    os_image: Option<String>,
    apps: Vec<App>,
    /// A fleet service that knows of no decisions leaves the key out, as
    /// does a desired state the device kept from one.
    #[serde(default)]
    approvals: Vec<Approval>,
    /// The features the device should have and those it could ask for. The
    /// agent holds them to being lists and does not act on them yet; a
    /// fleet service from before there were features names neither.
    #[serde(default)]
    features: Vec<serde_json::Value>,
    #[serde(default)]
    available_features: Vec<serde_json::Value>,
    /// The fleet service names the key only while it is true, for the
    /// change number an operator forced.
    #[serde(default)]
    force: bool,
}

/// An app of the desired state.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct App {
    pub name: String,
    /// `platform-bound`, `independent` or `feature-on-demand`.
    pub class: String,
    /// The image by digest; none for an app whose image the OS image holds.
    #[serde(deserialize_with = "nullable")]
    pub image: Option<String>,
    pub config_files: Vec<ConfigFile>,
    /// How a change of the config files alone reaches the app: `restart`,
    /// `reload` or `none`.
    pub activation: String,
    /// The lowest version of the OS image the revision runs on, if any.
    #[serde(deserialize_with = "nullable")]
    pub min_os_version: Option<String>,
    /// The name of the image together with the config files.
    pub revision: String,
    pub config_digest: String,
}

/// A config file of an app.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct ConfigFile {
    /// Where the app reads the file.
    pub path: String,
    pub content: String,
}

/// Reads a value that may be null, and must be there: left to itself, a
/// field that may be null may also be missing.
fn nullable<'de, D, T>(deserializer: D) -> Result<Option<T>, D::Error>
where
    D: serde::Deserializer<'de>,
    T: Deserialize<'de>,
{
    Option::deserialize(deserializer)
}

/// Reads a desired state from the payload of the fleet service's answer.
///
/// # Errors
///
/// What is wrong with a payload that is no desired state.
pub fn parse(payload: &[u8]) -> Result<DesiredState, String> {
    let answer: Answer = serde_json::from_slice(payload).map_err(|err| err.to_string())?;
    Ok(DesiredState {
        change: answer.change,
        update_mode: answer.update_mode,
        os_image: answer.os_image,
        apps: answer.apps,
        approvals: answer.approvals,
        force: answer.force,
    })
}

/// The desired state a device holds when the agent starts: the one it kept
/// in `state_dir`, or none.
pub fn kept(state_dir: &Path) -> Option<DesiredState> {
    State::new(state_dir)
        .read(DESIRED)
        .and_then(|kept| parse(kept.as_bytes()).ok())
}

/// What the inventory says of the desired state a device holds when the
/// agent starts: the one it kept in `state_dir`, or none.
pub fn held(state_dir: &Path) -> inventory::Desired {
    kept(state_dir).map_or_else(inventory::Desired::default, |state| state.named())
}

/// Hands what the fleet service sends the device to [`run`]. It is called
/// where the transport reads, and does nothing else there.
struct Inbox(mpsc::UnboundedSender<UMessage>);

#[async_trait]
impl UListener for Inbox {
    async fn on_receive(&self, message: UMessage) {
        // Nobody receives only while the agent ends.
        let _ = self.0.send(message);
    }
}

/// Why a request for the desired state brought none.
enum Unanswered {
    /// The agent holds no connection: the next one begins with a request.
    NotConnected,
    /// The request failed or was not answered: the reason for the log.
    Unavailable(String),
}

impl From<Unsent> for Unanswered {
    fn from(unsent: Unsent) -> Unanswered {
        match unsent {
            Unsent::NotConnected => Unanswered::NotConnected,
            Unsent::Failed(reason) => Unanswered::Unavailable(reason),
        }
    }
}

/// The agent's side of the desired state.
struct Reconciler<'a> {
    did: &'a str,
    uplink: &'a Uplink,
    state: State,
    /// Where the inventory reads what the device took in.
    taken_in: &'a watch::Sender<inventory::Desired>,
    /// Where the apps' reconciler reads what the device should run.
    wanted: &'a watch::Sender<Option<DesiredState>>,
    /// What the fleet service sent the device and nothing has looked at.
    received: mpsc::UnboundedReceiver<UMessage>,
}

/// Keeps the desired state of the device `did` for as long as the agent
/// runs: listens on every connection of `uplink` for what the fleet service
/// sends, answers its nudges, and asks for the desired state when a
/// connection begins, on a nudge, and when `interval` has passed since it
/// last asked. What it takes in it keeps in `state_dir` and tells
/// `taken_in` and, whole, `wanted`.
pub async fn run(
    did: &str,
    interval: Duration,
    state_dir: &Path,
    uplink: &Uplink,
    taken_in: &watch::Sender<inventory::Desired>,
    wanted: &watch::Sender<Option<DesiredState>>,
) {
    let (inbox, received) = mpsc::unbounded_channel();
    // One listener for every connection: a transport that is told of it
    // twice has it once.
    let listener: Arc<dyn UListener> = Arc::new(Inbox(inbox));
    let mut reconciler = Reconciler {
        did,
        uplink,
        state: State::new(state_dir),
        taken_in,
        wanted,
        received,
    };
    let mut connections = uplink.connections();
    // Whether the connection of now has the listener, and when the device
    // asks next without being told to: never while it has no connection.
    let mut listening = false;
    let mut again: Option<Instant> = None;
    // Why the device asks at `again` when that is a try it still owes.
    let mut owed: Option<&'static str> = None;
    loop {
        let why = tokio::select! {
            () = changed(&mut connections) => {
                listening = false;
                "connected"
            }
            Some(message) = reconciler.received.recv() => {
                if !reconciler.nudged(message) {
                    continue;
                }
                "nudge"
            }
            () = at(again) => owed.unwrap_or("interval"),
        };
        owed = None;
        let mut why = why;
        again = loop {
            // A connection that began while the agent was busy has no
            // listener either, whatever it is that asks now: the wait for
            // an answer outlasts the connection it began on.
            if connections.has_changed().unwrap_or(false) {
                connections.borrow_and_update();
                listening = false;
            }
            if !listening {
                // Before anything is asked: the answer comes where the
                // listener listens.
                match reconciler.listen(&listener).await {
                    Ok(()) => listening = true,
                    Err(Unanswered::NotConnected) => break None,
                    Err(Unanswered::Unavailable(reason)) => {
                        reconciler.unavailable(why, &reason);
                        owed = Some(why);
                        break Some(Instant::now() + LISTEN_AGAIN.min(interval));
                    }
                }
            }
            // A nudge that arrives while the device waits for an answer may
            // be for a change the answer does not hold yet: another round.
            if !reconciler.reconcile(why).await {
                break Some(Instant::now() + interval);
            }
            why = "nudge";
        };
    }
}

impl Reconciler<'_> {
    /// Registers the listener for everything the fleet service sends this
    /// device, on the connection of now.
    async fn listen(&self, listener: &Arc<dyn UListener>) -> Result<(), Unanswered> {
        let unavailable = |err: &dyn std::fmt::Display| Unanswered::Unavailable(err.to_string());
        let from = UUri::try_from_parts(broker::FLEET_AUTHORITY, 0xFFFF_FFFF, 0xFF, 0xFFFF)
            .map_err(|err| unavailable(&err))?;
        let to = UUri::try_from_parts(self.did, 0xFFFF_FFFF, 0xFF, 0xFFFF)
            .map_err(|err| unavailable(&err))?;
        Ok(self.uplink.listen(from, to, listener.clone()).await?)
    }

    /// Looks at a message the fleet service sent while the device waits for
    /// no answer. A nudge is answered at once, and `true`; anything else is
    /// dropped.
    fn nudged(&self, message: UMessage) -> bool {
        let to_reconcile = broker::device_uri(self.did, RECONCILE).ok();
        if !message.is_request() || message.sink() != to_reconcile.as_ref() {
            self.drop(&message, "unexpected-message");
            return false;
        }
        hostlink::log("info", "nudged", json!({"did": self.did}));
        let Some(attributes) = message.attributes() else {
            return true;
        };
        match UMessageBuilder::response_for_request(attributes).build() {
            Ok(response) => {
                // Not waited for: the device asks for its desired state
                // while the broker takes the response.
                let (uplink, did) = (self.uplink.clone(), self.did.to_string());
                tokio::spawn(async move {
                    if let Err(unsent) = uplink.send(response).await {
                        hostlink::log(
                            "warn",
                            "nudge-not-acknowledged",
                            json!({"did": did, "reason": format!("{unsent:?}")}),
                        );
                    }
                });
            }
            Err(err) => hostlink::log(
                "warn",
                "nudge-not-acknowledged",
                json!({"did": self.did, "reason": err.to_string()}),
            ),
        }
        true
    }

    /// Logs the one line of a message the agent does nothing with.
    fn drop(&self, message: &UMessage, reason: &str) {
        hostlink::log(
            "warn",
            "message-dropped",
            json!({
                "did": self.did,
                "reason": reason,
                "source": message.source().map(|uri| uri.to_uri(false)),
                "sink": message.sink().map(|uri| uri.to_uri(false)),
            }),
        );
    }

    /// Logs that the device could not learn its desired state.
    fn unavailable(&self, why: &str, reason: &str) {
        hostlink::log(
            "warn",
            "desired-state-unavailable",
            json!({"did": self.did, "why": why, "reason": reason}),
        );
    }

    /// Asks for the desired state once and takes the answer in. Returns
    /// whether a nudge arrived meanwhile, which asks for another round.
    async fn reconcile(&mut self, why: &str) -> bool {
        let mut nudged = false;
        match self.ask(&mut nudged).await {
            Ok(payload) => self.take_in(why, &payload),
            // Without a connection there is nobody to ask; the next one
            // begins with a request.
            Err(Unanswered::NotConnected) => {}
            Err(Unanswered::Unavailable(reason)) => self.unavailable(why, &reason),
        }
        nudged
    }

    /// Asks the fleet service for this device's desired state and returns
    /// the payload of its answer. A nudge that arrives meanwhile is
    /// answered, and sets `nudged`.
    async fn ask(&mut self, nudged: &mut bool) -> Result<Vec<u8>, Unanswered> {
        let unavailable = |err: &dyn std::fmt::Display| Unanswered::Unavailable(err.to_string());
        let reply_to = broker::device_uri(self.did, REPLIES).map_err(|err| unavailable(&err))?;
        let limit = u32::try_from(ANSWER_LIMIT.as_millis()).unwrap_or(u32::MAX);
        let request = UMessageBuilder::request(broker::fleet_uri(DESIRED_STATE), reply_to, limit)
            .build()
            .map_err(|err| unavailable(&err))?;
        let id: Option<UUID> = request.id().cloned();
        self.uplink.send(request).await?;
        // The limit is the fleet service's, from when the broker has the
        // request.
        let deadline = Instant::now() + ANSWER_LIMIT;
        loop {
            let message = match timeout_at(deadline, self.received.recv()).await {
                Ok(Some(message)) => message,
                // Nobody sends only while the agent ends.
                Ok(None) => return std::future::pending().await,
                Err(_) => return Err(Unanswered::Unavailable("no-answer".into())),
            };
            if message.is_response() && message.request_id() == id.as_ref() {
                return match message.commstatus() {
                    None | Some(UCode::OK) => Ok(message
                        .payload
                        .map(|payload| payload.to_vec())
                        .unwrap_or_default()),
                    Some(code) => Err(Unanswered::Unavailable(format!("status-{code:?}"))),
                };
            }
            *nudged |= self.nudged(message);
        }
    }

    /// Takes the answered desired state in: keeps it, and tells the
    /// inventory and the apps' reconciler. A payload that is none changes nothing but what the
    /// inventory says of it.
    fn take_in(&self, why: &str, payload: &[u8]) {
        let state = match parse(payload) {
            Ok(state) => state,
            Err(reason) => {
                hostlink::log(
                    "warn",
                    "invalid-desired-state",
                    json!({"did": self.did, "why": why, "reason": reason}),
                );
                self.taken_in.send_modify(|held| held.invalid = true);
                return;
            }
        };
        // What parsed as JSON is text.
        let kept = self.state.write(DESIRED, &String::from_utf8_lossy(payload));
        if let Err(reason) = kept {
            // It is held in memory all the same, and asked for again when
            // the agent starts.
            hostlink::log(
                "warn",
                "desired-state-not-kept",
                json!({"did": self.did, "reason": reason}),
            );
        }
        hostlink::log(
            "info",
            "desired-state-taken",
            json!({
                "did": self.did,
                "why": why,
                "change": state.change,
                "update_mode": state.update_mode.name(),
            }),
        );
        self.taken_in.send_replace(state.named());
        self.wanted.send_replace(Some(state));
    }
}

#[cfg(test)]
mod tests {
    use serde_json::{json, Value};

    use super::*;
    use crate::approval::Decision;

    /// A desired state as the fleet service answers one.
    fn answered() -> Value {
        json!({
            "change": 12,
            "release": "r2",
            "update_mode": "safe",
            "os_image": format!("quay.io/ns/os@sha256:{}", "a".repeat(64)),
            "apps": [{
                "name": "gateway",
                "class": "independent",
                "image": format!("quay.io/ns/gateway@sha256:{}", "b".repeat(64)),
                "config_files": [{"path": "/etc/gateway.conf", "content": "level=1\n"}],
                "activation": "restart",
                "min_os_version": null,
                "revision": format!("sha256:{}", "c".repeat(64)),
                "config_digest": format!("sha256:{}", "d".repeat(64)),
            }],
        })
    }

    /// `answered` with the value at `path` replaced, or removed for `None`.
    fn with(path: &[&str], value: Option<Value>) -> Value {
        let mut whole = answered();
        let (last, parents) = path.split_last().expect("a path");
        let mut at = &mut whole;
        for key in parents {
            at = match key.parse::<usize>() {
                Ok(index) => &mut at[index],
                Err(_) => &mut at[*key],
            };
        }
        let object = at.as_object_mut().expect("an object");
        match value {
            Some(value) => object.insert((*last).to_string(), value),
            None => object.remove(*last),
        };
        whole
    }

    fn read(value: &Value) -> Result<DesiredState, String> {
        parse(value.to_string().as_bytes())
    }

    #[test]
    fn an_agent_that_starts_names_the_desired_state_it_kept_or_none() {
        let dir = tempfile::tempdir().expect("a directory");
        let state = State::new(dir.path());
        assert_eq!(held(dir.path()), inventory::Desired::default());

        state
            .write(DESIRED, &answered().to_string())
            .expect("written");
        assert_eq!(
            held(dir.path()),
            inventory::Desired {
                change: 12,
                update_mode: "safe".into(),
                invalid: false,
            }
        );

        // A file that is no desired state is none, and no failure either:
        // the fleet service's next answer says whether there is one.
        state.write(DESIRED, "{\"change\": 12").expect("written");
        assert_eq!(held(dir.path()), inventory::Desired::default());
    }

    #[test]
    fn takes_a_desired_state_of_the_whole_shape_and_nothing_else() {
        assert_eq!(
            read(&answered()),
            Ok(DesiredState {
                change: 12,
                update_mode: UpdateMode::Safe,
                os_image: Some(format!("quay.io/ns/os@sha256:{}", "a".repeat(64))),
                apps: vec![App {
                    name: "gateway".into(),
                    class: "independent".into(),
                    image: Some(format!("quay.io/ns/gateway@sha256:{}", "b".repeat(64))),
                    config_files: vec![ConfigFile {
                        path: "/etc/gateway.conf".into(),
                        content: "level=1\n".into(),
                    }],
                    activation: "restart".into(),
                    min_os_version: None,
                    revision: format!("sha256:{}", "c".repeat(64)),
                    config_digest: format!("sha256:{}", "d".repeat(64)),
                }],
                approvals: vec![],
                force: false,
            })
        );
        // An operator's decisions come as a list, each for the id of a
        // change; without the key, and with an empty list, there are none.
        let decided = with(
            &["approvals"],
            Some(json!([
                {"id": "app-gateway-cccccccccccc", "decision": "approved"},
                {"id": "os-aaaaaaaaaaaa", "decision": "denied"},
            ])),
        );
        assert_eq!(
            read(&decided).map(|state| state.approvals),
            Ok(vec![
                Approval {
                    id: "app-gateway-cccccccccccc".into(),
                    decision: Decision::Approved,
                },
                Approval {
                    id: "os-aaaaaaaaaaaa".into(),
                    decision: Decision::Denied,
                },
            ])
        );
        assert_eq!(
            read(&with(&["approvals"], Some(json!([])))),
            read(&answered())
        );
        // An operator's force is a key that is there while it holds; an
        // answer that says false says what one without the key does.
        assert_eq!(
            read(&with(&["force"], Some(json!(true)))).map(|state| state.force),
            Ok(true)
        );
        assert_eq!(
            read(&with(&["force"], Some(json!(false)))),
            read(&answered())
        );
        // The features of a desired state and those the device could ask
        // for are taken with it, and change nothing of what the agent reads.
        let mut with_features = answered();
        with_features["features"] = json!([{"name": "radio", "signal": "band=fm"}]);
        with_features["available_features"] = json!([{"name": "parking", "signal": null}]);
        assert_eq!(read(&with_features), read(&answered()));
        // A device without a release has no OS image and no apps, and an
        // app that comes with the OS image has no image of its own.
        for whole in [
            json!({"change": 1, "release": null, "update_mode": "automatic", "os_image": null, "apps": []}),
            with(&["apps", "0", "image"], Some(Value::Null)),
            with(&["apps", "0", "min_os_version"], Some("2.0".into())),
            with(&["apps", "0", "config_files"], Some(json!([]))),
        ] {
            assert!(read(&whole).is_ok(), "{whole}: {:?}", read(&whole));
        }

        for (why, broken) in [
            ("a change that is no number", json!({"change": "x"})),
            ("a text", json!("desired")),
            ("a list", json!([])),
            ("nothing", Value::Null),
            ("a negative change", with(&["change"], Some(json!(-1)))),
            (
                "a change with a fraction",
                with(&["change"], Some(json!(1.5))),
            ),
            ("no change", with(&["change"], None)),
            ("no release", with(&["release"], None)),
            (
                "a release that is a number",
                with(&["release"], Some(json!(2))),
            ),
            ("no update mode", with(&["update_mode"], None)),
            (
                "an update mode that is none",
                with(&["update_mode"], Some("manual".into())),
            ),
            (
                "an update mode in capitals",
                with(&["update_mode"], Some("Safe".into())),
            ),
            ("no OS image", with(&["os_image"], None)),
            (
                "an OS image that is an object",
                with(&["os_image"], Some(json!({}))),
            ),
            ("no apps", with(&["apps"], None)),
            ("apps that are null", with(&["apps"], Some(Value::Null))),
            ("a key nobody knows", with(&["forced"], Some(json!(true)))),
            (
                "features that are no list",
                with(&["features"], Some(json!({}))),
            ),
            (
                "available features that are null",
                with(&["available_features"], Some(Value::Null)),
            ),
            (
                "a force that is a text",
                with(&["force"], Some("true".into())),
            ),
            ("a force that is a number", with(&["force"], Some(json!(1)))),
            ("a force that is null", with(&["force"], Some(Value::Null))),
            (
                "approvals that are null",
                with(&["approvals"], Some(Value::Null)),
            ),
            (
                "approvals that are an object",
                with(&["approvals"], Some(json!({"os-a": "approved"}))),
            ),
            (
                "an approval that is a text",
                with(&["approvals"], Some(json!(["os-a"]))),
            ),
            (
                "an approval without an id",
                with(&["approvals"], Some(json!([{"decision": "approved"}]))),
            ),
            (
                "an approval without a decision",
                with(&["approvals"], Some(json!([{"id": "os-a"}]))),
            ),
            (
                "an approval whose id is a number",
                with(
                    &["approvals"],
                    Some(json!([{"id": 7, "decision": "approved"}])),
                ),
            ),
            (
                "a decision nobody knows",
                with(
                    &["approvals"],
                    Some(json!([{"id": "os-a", "decision": "forced"}])),
                ),
            ),
            (
                "a decision in capitals",
                with(
                    &["approvals"],
                    Some(json!([{"id": "os-a", "decision": "Approved"}])),
                ),
            ),
            (
                "an approval with a key nobody knows",
                with(
                    &["approvals"],
                    Some(json!([{"id": "os-a", "decision": "denied", "by": "me"}])),
                ),
            ),
            (
                "an app that is a text",
                with(&["apps"], Some(json!(["gateway"]))),
            ),
            ("an app without a name", with(&["apps", "0", "name"], None)),
            (
                "an app without a class",
                with(&["apps", "0", "class"], None),
            ),
            (
                "an app without the image key",
                with(&["apps", "0", "image"], None),
            ),
            (
                "an app without config files",
                with(&["apps", "0", "config_files"], None),
            ),
            (
                "an app without an activation",
                with(&["apps", "0", "activation"], None),
            ),
            (
                "an app without the OS version key",
                with(&["apps", "0", "min_os_version"], None),
            ),
            (
                "an app without a revision",
                with(&["apps", "0", "revision"], None),
            ),
            (
                "an app whose revision is a number",
                with(&["apps", "0", "revision"], Some(json!(7))),
            ),
            (
                "an app without a config digest",
                with(&["apps", "0", "config_digest"], None),
            ),
            (
                "an app with a key nobody knows",
                with(&["apps", "0", "priority"], Some("high".into())),
            ),
            (
                "a config file without content",
                with(
                    &["apps", "0", "config_files"],
                    Some(json!([{"path": "/p"}])),
                ),
            ),
            (
                "a config file with a key nobody knows",
                with(
                    &["apps", "0", "config_files"],
                    Some(json!([{"path": "/p", "content": "c", "mode": "0600"}])),
                ),
            ),
        ] {
            assert!(read(&broken).is_err(), "took {why}: {broken}");
        }
        assert!(parse(b"").is_err(), "took an empty payload");
        assert!(parse(b"{\"change\": 1").is_err(), "took half an object");
        assert!(parse(&[0xff, 0xfe]).is_err(), "took what is no text");
    }
}
