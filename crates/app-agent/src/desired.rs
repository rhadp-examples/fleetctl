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
//! revisions it names and installs the features it names (see
//! [`crate::apps`] and [`crate::features`]) and asks the host agent for the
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
//!
//! The same listener hears the answer to a request for a feature, so those
//! requests are sent from here too: whoever decides of the features hands
//! them in through an [`Asker`] (see [`crate::features`]). The fleet
//! service's method [`FEATURE`] takes `{"feature": <name>}` and answers
//! `{"state": "granted"}` for a feature of the device's desired state, and
//! fails with the status PERMISSION_DENIED for any other. After a grant the
//! agent asks for its desired state at once: that is where the feature is
//! named.
//!
//! So is the answer to the request for a new certificate, and the fleet
//! service's word to renew it, which is a notification and no request:
//! [`crate::renewal`] sends its request through a [`Renewer`], which waits
//! for the answer beside the reconciler, for as long as that request is
//! given, without holding up a nudge or a request of the reconciler's own.

use std::path::Path;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use async_trait::async_trait;
use serde::Deserialize;
use serde_json::json;
use tokio::sync::{mpsc, oneshot, watch};
use tokio::time::{timeout, timeout_at, Instant};
use up_rust::{UCode, UListener, UMessage, UMessageBuilder, UPayloadFormat, UUri, UUID};

use crate::approval::Approval;
use crate::broker::{self, Unsent, Uplink};
use crate::features;
use crate::inventory::{self, at, changed};
use crate::registry::Front;
use crate::renewal;
use crate::state::State;

/// The file of the state directory that holds the desired state the device
/// last took in, as the fleet service answered it.
pub const DESIRED: &str = "desired.json";

/// The fleet service's method that answers a device's desired state.
pub const DESIRED_STATE: u16 = 1;

/// The fleet service's method a device asks for a feature.
pub const FEATURE: u16 = 2;

/// The device's method the fleet service nudges.
pub const RECONCILE: u16 = 1;

/// The device's resource its requests come from and their responses go to.
const REPLIES: u16 = 0;

/// How long the fleet service has to answer a request, for the desired state
/// or for a feature.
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
    /// The features the device should have, in the order the fleet service
    /// names them; none in an answer without the key. None of them is among
    /// `apps`.
    pub features: Vec<Feature>,
    /// The other features of the device's release, which it could ask for;
    /// none in an answer without the key.
    pub available_features: Vec<AvailableFeature>,
    /// Whether resource metrics are recorded in QM and how often; off at
    /// [`DEFAULT_METRICS_INTERVAL`] in an answer without the key.
    pub metrics: Metrics,
    /// The registry front's host as it stands before the image references
    /// that are pulled through it, and where the device asks for its pull
    /// credential; none in an answer without the keys, which is that of a
    /// fleet without a front.
    pub registry_host: Option<String>,
    pub registry_credential_url: Option<String>,
}

/// The bounds of a metrics setting's interval, in seconds.
pub const METRICS_INTERVALS: std::ops::RangeInclusive<u64> = 1..=10;

/// The interval of the metrics setting of an answer that names none.
pub const DEFAULT_METRICS_INTERVAL: u64 = 10;

/// A metrics setting: whether resource metrics are recorded in QM, and the
/// sampling interval in whole seconds. A setting with a key that is not
/// here, without one that is, or with an interval out of
/// [`METRICS_INTERVALS`] is none.
#[derive(Clone, Copy, Debug, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct Metrics {
    pub enabled: bool,
    #[serde(deserialize_with = "metrics_interval")]
    pub interval_seconds: u64,
}

impl Default for Metrics {
    /// Collection off, at the interval of a setting that names none.
    fn default() -> Metrics {
        Metrics {
            enabled: false,
            interval_seconds: DEFAULT_METRICS_INTERVAL,
        }
    }
}

/// Reads a metrics setting's interval: a whole number in
/// [`METRICS_INTERVALS`].
fn metrics_interval<'de, D>(deserializer: D) -> Result<u64, D::Error>
where
    D: serde::Deserializer<'de>,
{
    let seconds = u64::deserialize(deserializer)?;
    if METRICS_INTERVALS.contains(&seconds) {
        Ok(seconds)
    } else {
        Err(serde::de::Error::custom(format!(
            "interval_seconds {seconds} is not from {} to {}",
            METRICS_INTERVALS.start(),
            METRICS_INTERVALS.end()
        )))
    }
}

impl DesiredState {
    /// The registry front the images of this desired state are pulled
    /// through; none unless it names both the front's host and its
    /// credential endpoint.
    #[must_use]
    pub fn front(&self) -> Option<Front> {
        Front::of(
            self.registry_host.as_deref(),
            self.registry_credential_url.as_deref(),
        )
    }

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
    /// The features the device should have and those it could ask for. A
    /// fleet service from before there were features names neither, and
    /// neither does a desired state the device kept from one.
    #[serde(default)]
    features: Vec<Feature>,
    #[serde(default)]
    available_features: Vec<AvailableFeature>,
    /// The fleet service names the key only while it is true, for the
    /// change number an operator forced.
    #[serde(default)]
    force: bool,
    /// A fleet service from before there were metrics settings leaves the
    /// key out, as does a desired state the device kept from one: that is
    /// collection off.
    #[serde(default)]
    metrics: Metrics,
    /// A fleet without a registry front names neither key, as does a
    /// desired state the device kept from before there were fronts.
    #[serde(default)]
    registry_host: Option<String>,
    #[serde(default)]
    registry_credential_url: Option<String>,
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

/// A feature of the desired state: an app the device gets when something
/// calls for it. An entry with a key that is not an app's or one of the
/// three below, or without one of them, is none.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(from = "FeatureAnswer")]
pub struct Feature {
    /// What is installed, as an app of the desired state is named.
    pub app: App,
    /// The signal that starts the feature, `<name>=<value>`: it runs while
    /// the device holds that name with that value. None for a feature that
    /// runs whenever it is installed.
    pub signal: Option<String>,
    /// Whether an operator asked for the feature to be installed before its
    /// signal turns on.
    pub prestage: bool,
    /// Whether the device holds an entitlement for the feature.
    pub entitled: bool,
}

/// A feature as the fleet service answers it: the keys of an app, and
/// among them those of a feature.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct FeatureAnswer {
    name: String,
    class: String,
    #[serde(deserialize_with = "nullable")]
    image: Option<String>,
    config_files: Vec<ConfigFile>,
    activation: String,
    #[serde(deserialize_with = "nullable")]
    min_os_version: Option<String>,
    #[serde(deserialize_with = "nullable")]
    signal: Option<String>,
    revision: String,
    config_digest: String,
    prestage: bool,
    entitled: bool,
}

impl From<FeatureAnswer> for Feature {
    fn from(answer: FeatureAnswer) -> Feature {
        Feature {
            app: App {
                name: answer.name,
                class: answer.class,
                image: answer.image,
                config_files: answer.config_files,
                activation: answer.activation,
                min_os_version: answer.min_os_version,
                revision: answer.revision,
                config_digest: answer.config_digest,
            },
            signal: answer.signal,
            prestage: answer.prestage,
            entitled: answer.entitled,
        }
    }
}

/// A feature of the device's release that is not in its desired state: its
/// name and the signal that would call for it.
#[derive(Clone, Debug, Deserialize, PartialEq, Eq)]
#[serde(deny_unknown_fields)]
pub struct AvailableFeature {
    pub name: String,
    #[serde(deserialize_with = "nullable")]
    pub signal: Option<String>,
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
        features: answer.features,
        available_features: answer.available_features,
        metrics: answer.metrics,
        registry_host: answer.registry_host,
        registry_credential_url: answer.registry_credential_url,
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

/// What the fleet service answered a request for a feature with, when the
/// response did not fail: granted, for the payload `{"state": "granted"}`.
fn granted(payload: &[u8]) -> Result<features::Answer, Unanswered> {
    let answer: serde_json::Value = serde_json::from_slice(payload)
        .map_err(|err| Unanswered::Unavailable(format!("invalid-answer: {err}")))?;
    if answer["state"] == "granted" {
        Ok(features::Answer::Granted)
    } else {
        Err(Unanswered::Unavailable(format!("invalid-answer: {answer}")))
    }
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

/// A request for a feature, and where its answer goes.
pub(crate) struct Ask {
    feature: String,
    answer: oneshot::Sender<Result<features::Answer, String>>,
}

/// The fleet side as the features ask it: over the agent's connection to
/// the broker, through [`run`], which sends the requests and hears their
/// answers.
pub(crate) struct Asker {
    uplink: Uplink,
    asks: mpsc::UnboundedSender<Ask>,
}

/// The fleet side over `uplink`, and where [`run`] takes its requests.
pub(crate) fn asker(uplink: &Uplink) -> (Asker, mpsc::UnboundedReceiver<Ask>) {
    let (asks, taken) = mpsc::unbounded_channel();
    let asker = Asker {
        uplink: uplink.clone(),
        asks,
    };
    (asker, taken)
}

#[async_trait]
impl features::Fleet for Asker {
    fn connected(&self) -> bool {
        self.uplink.connected()
    }

    fn connections(&self) -> watch::Receiver<u64> {
        self.uplink.connections()
    }

    async fn request(&self, feature: &str) -> Result<features::Answer, String> {
        let (answer, answered) = oneshot::channel();
        let ask = Ask {
            feature: feature.into(),
            answer,
        };
        // Nobody takes a request, or answers one, only while the agent ends.
        let ended = || "the agent ends".to_string();
        self.asks.send(ask).map_err(|_| ended())?;
        answered.await.map_err(|_| ended())?
    }
}

/// What [`run`] takes requests from, beside the fleet service's own: the
/// requests for features, and what the listener hears for the renewal of the
/// device's certificate.
pub(crate) struct Asks {
    pub features: mpsc::UnboundedReceiver<Ask>,
    pub renewal: Arc<Beside>,
}

/// Where the status and the payload of an answer go.
type Answered = oneshot::Sender<(UCode, Vec<u8>)>;

/// What the one listener hears that is for the renewal of the device's
/// certificate (see [`crate::renewal`]): the answer to the request for a
/// certificate that waits, and the fleet service's word to renew.
pub(crate) struct Beside {
    /// The id of the request that waits, and where its answer goes.
    awaited: Mutex<Option<(UUID, Answered)>>,
    /// Where the fleet service's word to renew goes.
    told: mpsc::UnboundedSender<()>,
    /// Counts the connections that got their listener.
    listening: watch::Sender<u64>,
}

/// The fleet side as the renewal of the certificate asks it: over the
/// agent's connection to the broker, with the answer heard by the listener
/// of [`run`].
pub(crate) struct Renewer<W: Way> {
    did: String,
    uplink: W,
    beside: Arc<Beside>,
}

/// The fleet side over `uplink` for the renewal of the certificate of the
/// device `did`, what [`run`] needs to hand it what it hears, and where the
/// fleet service's word to renew is read.
pub(crate) fn renewer<W: Way>(
    did: &str,
    uplink: &W,
) -> (Renewer<W>, Arc<Beside>, mpsc::UnboundedReceiver<()>) {
    let (told, tells) = mpsc::unbounded_channel();
    let beside = Arc::new(Beside {
        awaited: Mutex::new(None),
        told,
        listening: watch::Sender::new(0),
    });
    let renewer = Renewer {
        did: did.into(),
        uplink: uplink.clone(),
        beside: beside.clone(),
    };
    (renewer, beside, tells)
}

#[async_trait]
impl<W: Way> renewal::Fleet for Renewer<W> {
    fn listening(&self) -> watch::Receiver<u64> {
        self.beside.listening.subscribe()
    }

    async fn request(&self, csr: &str, limit: Duration) -> Result<(UCode, Vec<u8>), Unanswered> {
        let unavailable = |err: &dyn std::fmt::Display| Unanswered::Unavailable(err.to_string());
        let reply_to = broker::device_uri(&self.did, REPLIES).map_err(|err| unavailable(&err))?;
        // The request lives as long as the device waits for its answer.
        let lives = u32::try_from(limit.as_millis()).unwrap_or(u32::MAX);
        let request =
            UMessageBuilder::request(broker::fleet_uri(renewal::RENEWAL), reply_to, lives)
                .build_with_payload(
                    json!({"csr": csr}).to_string(),
                    UPayloadFormat::UPAYLOAD_FORMAT_JSON,
                )
                .map_err(|err| unavailable(&err))?;
        let Some(id) = request.id().cloned() else {
            return Err(unavailable(&"a request without an id"));
        };
        // Awaited before it is sent: the answer may be heard before the
        // broker's acknowledgement of the request is.
        let (answer, answered) = oneshot::channel();
        self.beside.await_answer(id, answer);
        if let Err(unsent) = self.uplink.send(request).await {
            self.beside.forget();
            return Err(unsent.into());
        }
        hostlink::log("info", "renewal-requested", json!({"did": self.did}));
        if let Ok(Ok(answer)) = timeout(limit, answered).await {
            Ok(answer)
        } else {
            // An answer that comes now is nobody's, and is dropped.
            self.beside.forget();
            Err(Unanswered::Unavailable("no-answer".into()))
        }
    }
}

impl Beside {
    /// Notes the request that waits for its answer, and where the answer
    /// goes.
    fn await_answer(&self, id: UUID, answer: Answered) {
        *self.awaited.lock().unwrap_or_else(PoisonError::into_inner) = Some((id, answer));
    }

    /// Forgets the request that waited.
    fn forget(&self) {
        *self.awaited.lock().unwrap_or_else(PoisonError::into_inner) = None;
    }

    /// Tells the renewal that the connection of now has the listener.
    fn listens(&self) {
        self.listening.send_modify(|count| *count += 1);
    }

    /// Takes a message the fleet service sent the device `did` when it is
    /// for the renewal: the response to the request that waits goes to
    /// whoever sent it, and a notification from the fleet service's
    /// resource [`renewal::RENEW`] that says `{"renew": true}` is passed on
    /// as the word to renew. Any other message is returned.
    fn take(&self, did: &str, message: UMessage) -> Option<UMessage> {
        if message.is_response() {
            let mut awaited = self.awaited.lock().unwrap_or_else(PoisonError::into_inner);
            let answer = match awaited.take() {
                Some((id, answer)) if message.request_id() == Some(&id) => answer,
                other => {
                    *awaited = other;
                    return Some(message);
                }
            };
            let status = message.commstatus().unwrap_or(UCode::OK);
            let payload = message
                .payload
                .map(|payload| payload.to_vec())
                .unwrap_or_default();
            // Whoever asked may have given up a moment ago.
            let _ = answer.send((status, payload));
            return None;
        }
        let renew = broker::fleet_uri(renewal::RENEW);
        let to = broker::device_uri(did, REPLIES).ok();
        let said = message
            .payload
            .as_ref()
            .and_then(|payload| serde_json::from_slice::<serde_json::Value>(payload).ok());
        if message.is_notification()
            && message.source() == Some(&renew)
            && message.sink() == to.as_ref()
            && said == Some(json!({"renew": true}))
        {
            // Nobody reads it only while the agent ends.
            let _ = self.told.send(());
            return None;
        }
        Some(message)
    }
}

/// Why a request to the fleet service brought no answer.
#[derive(Debug, PartialEq, Eq)]
pub(crate) enum Unanswered {
    /// The agent holds no connection: the next one begins with a request.
    NotConnected,
    /// The request failed or was not answered: the reason for the log.
    Unavailable(String),
}

impl Unanswered {
    /// The reason as a line of the log, or whoever asked, takes it.
    pub(crate) fn reason(self) -> String {
        match self {
            Unanswered::NotConnected => "not-connected".into(),
            Unanswered::Unavailable(reason) => reason,
        }
    }
}

impl From<Unsent> for Unanswered {
    fn from(unsent: Unsent) -> Unanswered {
        match unsent {
            Unsent::NotConnected => Unanswered::NotConnected,
            Unsent::Failed(reason) => Unanswered::Unavailable(reason),
        }
    }
}

/// The way to the fleet service as the desired state needs it: the agent's
/// connection to the broker, and in a test whatever stands in for it.
#[async_trait]
pub(crate) trait Way: Clone + Send + Sync + 'static {
    /// A number that changes whenever a connection begins.
    fn connections(&self) -> watch::Receiver<u64>;

    /// Sends a message over the connection of the moment.
    async fn send(&self, message: UMessage) -> Result<(), Unsent>;

    /// Registers `listener` on the connection of the moment for the
    /// messages from `source` to `sink`.
    async fn listen(
        &self,
        source: UUri,
        sink: UUri,
        listener: Arc<dyn UListener>,
    ) -> Result<(), Unsent>;
}

#[async_trait]
impl Way for Uplink {
    fn connections(&self) -> watch::Receiver<u64> {
        Uplink::connections(self)
    }

    async fn send(&self, message: UMessage) -> Result<(), Unsent> {
        Uplink::send(self, message).await
    }

    async fn listen(
        &self,
        source: UUri,
        sink: UUri,
        listener: Arc<dyn UListener>,
    ) -> Result<(), Unsent> {
        Uplink::listen(self, source, sink, listener).await
    }
}

/// The agent's side of the desired state.
struct Reconciler<'a, W: Way> {
    did: &'a str,
    uplink: &'a W,
    /// How long the device waits before it asks without being told to.
    interval: Duration,
    state: State,
    /// Where the inventory reads what the device took in.
    taken_in: &'a watch::Sender<inventory::Desired>,
    /// Where the apps' reconciler reads what the device should run.
    wanted: &'a watch::Sender<Option<DesiredState>>,
    /// What the fleet service sent the device and nothing has looked at.
    received: mpsc::UnboundedReceiver<UMessage>,
    /// The one listener for every connection: a transport that is told of
    /// it twice has it once.
    listener: Arc<dyn UListener>,
    /// What of it is for the renewal of the certificate.
    beside: Arc<Beside>,
    connections: watch::Receiver<u64>,
    /// Whether the connection of now has the listener.
    listening: bool,
    /// When the device asks next without being told to: never while it has
    /// no connection.
    again: Option<Instant>,
    /// Why the device asks at `again` when that is a try it still owes.
    owed: Option<&'static str>,
}

/// Keeps the desired state of the device `did` for as long as the agent
/// runs: listens on every connection of `uplink` for what the fleet service
/// sends, answers its nudges, and asks for the desired state when a
/// connection begins, on a nudge, and when `interval` has passed since it
/// last asked. What it takes in it keeps in `state_dir` and tells
/// `taken_in` and, whole, `wanted`. It sends the requests for features that
/// `asks` hands it, one after the other, tells each what the fleet service
/// answered, and asks for the desired state after one that was granted.
pub(crate) async fn run<W: Way>(
    did: &str,
    interval: Duration,
    state_dir: &Path,
    uplink: &W,
    taken_in: &watch::Sender<inventory::Desired>,
    wanted: &watch::Sender<Option<DesiredState>>,
    asks: Asks,
) {
    let Asks {
        features: mut asks,
        renewal: beside,
    } = asks;
    let mut reconciler =
        Reconciler::new(did, interval, state_dir, uplink, taken_in, wanted, beside);
    loop {
        let (why, ask) = tokio::select! {
            () = changed(&mut reconciler.connections) => {
                reconciler.listening = false;
                ("connected", None)
            }
            Some(message) = reconciler.received.recv() => {
                if !reconciler.nudged(message) {
                    continue;
                }
                ("nudge", None)
            }
            Some(ask) = asks.recv() => ("feature-request", Some(ask)),
            () = at(reconciler.again) => (reconciler.owed.unwrap_or("interval"), None),
        };
        reconciler.round(why, ask).await;
    }
}

/// Tells whoever asked for a feature, if `ask` is such a request, that it
/// was not sent, for `reason`.
fn refuse(ask: Option<Ask>, reason: &str) {
    if let Some(ask) = ask {
        // Whoever asked may have ended.
        let _ = ask.answer.send(Err(reason.into()));
    }
}

impl<'a, W: Way> Reconciler<'a, W> {
    /// The agent's side of the desired state of the device `did`, which has
    /// asked for nothing yet and listens on no connection.
    fn new(
        did: &'a str,
        interval: Duration,
        state_dir: &Path,
        uplink: &'a W,
        taken_in: &'a watch::Sender<inventory::Desired>,
        wanted: &'a watch::Sender<Option<DesiredState>>,
        beside: Arc<Beside>,
    ) -> Reconciler<'a, W> {
        let (inbox, received) = mpsc::unbounded_channel();
        Reconciler {
            did,
            uplink,
            interval,
            state: State::new(state_dir),
            taken_in,
            wanted,
            received,
            listener: Arc::new(Inbox(inbox)),
            beside,
            connections: uplink.connections(),
            listening: false,
            again: None,
            owed: None,
        }
    }

    /// Does what the device was woken for, `why`: sends the request for a
    /// feature, if `ask` is one, and tells whoever asked what the fleet
    /// service answered, and asks for the desired state, for every reason
    /// but a request for a feature that neither was granted, nor had a nudge
    /// arrive while it waited, nor was the first to use a connection. It
    /// registers the listener first on a connection that has none; when
    /// that cannot be done nothing is asked, and a request for a feature is
    /// answered with the reason.
    async fn round(&mut self, why: &'static str, mut ask: Option<Ask>) {
        // A request for a feature leaves the next try for the desired state
        // where it was.
        let unasked = self.again;
        if ask.is_none() {
            self.owed = None;
        }
        let mut why = why;
        // Whether this round is the first to see a connection that began.
        let mut began = false;
        self.again = loop {
            // A connection that began while the agent was busy has no
            // listener either, whatever it is that asks now: the wait for
            // an answer outlasts the connection it began on.
            if self.connections.has_changed().unwrap_or(false) {
                self.connections.borrow_and_update();
                self.listening = false;
                began = true;
            }
            if !self.listening {
                // Before anything is asked: the answer comes where the
                // listener listens.
                match self.listen().await {
                    Ok(()) => {
                        self.listening = true;
                        self.beside.listens();
                    }
                    Err(Unanswered::NotConnected) => {
                        refuse(ask.take(), "not-connected");
                        break None;
                    }
                    Err(Unanswered::Unavailable(reason)) => {
                        self.unavailable(why, &reason);
                        // A request for a feature owes no try for the
                        // desired state, but the connection it found does.
                        if ask.is_none() {
                            self.owed = Some(why);
                        } else if began {
                            self.owed = Some("connected");
                        }
                        refuse(ask.take(), &reason);
                        break Some(Instant::now() + LISTEN_AGAIN.min(self.interval));
                    }
                }
            }
            if let Some(Ask { feature, answer }) = ask.take() {
                let mut nudged = false;
                let answered = self.request(&feature, &mut nudged).await;
                let granted = matches!(answered, Ok(features::Answer::Granted));
                // Whoever asked may have ended.
                let _ = answer.send(answered.map_err(Unanswered::reason));
                // The desired state names what was granted; a nudge that
                // arrived meanwhile asks for it as well, and so does a
                // connection that this request was the first to use.
                if granted {
                    why = "feature-granted";
                } else if nudged {
                    why = "nudge";
                } else if began {
                    why = "connected";
                } else {
                    break unasked;
                }
            }
            // A nudge that arrives while the device waits for an answer may
            // be for a change the answer does not hold yet: another round.
            if !self.reconcile(why).await {
                break Some(Instant::now() + self.interval);
            }
            why = "nudge";
        };
    }

    /// Registers the listener for everything the fleet service sends this
    /// device, on the connection of now.
    async fn listen(&self) -> Result<(), Unanswered> {
        let unavailable = |err: &dyn std::fmt::Display| Unanswered::Unavailable(err.to_string());
        let from = UUri::try_from_parts(broker::FLEET_AUTHORITY, 0xFFFF_FFFF, 0xFF, 0xFFFF)
            .map_err(|err| unavailable(&err))?;
        let to = UUri::try_from_parts(self.did, 0xFFFF_FFFF, 0xFF, 0xFFFF)
            .map_err(|err| unavailable(&err))?;
        Ok(self.uplink.listen(from, to, self.listener.clone()).await?)
    }

    /// Looks at a message the fleet service sent that is no answer the
    /// reconciler waits for. A nudge is answered at once, and `true`; what
    /// is for the renewal of the certificate is handed to it; anything else
    /// is dropped.
    fn nudged(&self, message: UMessage) -> bool {
        let Some(message) = self.beside.take(self.did, message) else {
            return false;
        };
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
        match self.call(DESIRED_STATE, None, nudged).await? {
            (UCode::OK, payload) => Ok(payload),
            (code, _) => Err(Unanswered::Unavailable(format!("status-{code:?}"))),
        }
    }

    /// Asks the fleet service for the feature `feature` and returns its
    /// answer: granted, or not entitled when the request failed with the
    /// status PERMISSION_DENIED. A nudge that arrives meanwhile is
    /// answered, and sets `nudged`.
    async fn request(
        &mut self,
        feature: &str,
        nudged: &mut bool,
    ) -> Result<features::Answer, Unanswered> {
        let asked = json!({"feature": feature}).to_string();
        let answered = self.call(FEATURE, Some(asked), nudged).await;
        let answer = match answered {
            Ok((UCode::OK, payload)) => granted(&payload),
            Ok((UCode::PERMISSION_DENIED, _)) => Ok(features::Answer::NotEntitled),
            Ok((code, _)) => Err(Unanswered::Unavailable(format!("status-{code:?}"))),
            Err(unanswered) => Err(unanswered),
        };
        let said = match &answer {
            Ok(features::Answer::Granted) => "granted",
            Ok(features::Answer::NotEntitled) => "not-entitled",
            Err(Unanswered::NotConnected) => "not-connected",
            Err(Unanswered::Unavailable(reason)) => reason.as_str(),
        };
        hostlink::log(
            if answer.is_ok() { "info" } else { "warn" },
            "feature-answered",
            json!({"did": self.did, "feature": feature, "answer": said}),
        );
        answer
    }

    /// Sends a request to the fleet service's method `method`, with the
    /// JSON `payload` if there is one, and returns the status and the
    /// payload of its response, which it tells from everything else the
    /// fleet service sends by the request's id. A nudge that arrives
    /// meanwhile is answered, and sets `nudged`.
    async fn call(
        &mut self,
        method: u16,
        payload: Option<String>,
        nudged: &mut bool,
    ) -> Result<(UCode, Vec<u8>), Unanswered> {
        let unavailable = |err: &dyn std::fmt::Display| Unanswered::Unavailable(err.to_string());
        let reply_to = broker::device_uri(self.did, REPLIES).map_err(|err| unavailable(&err))?;
        let limit = u32::try_from(ANSWER_LIMIT.as_millis()).unwrap_or(u32::MAX);
        let mut builder = UMessageBuilder::request(broker::fleet_uri(method), reply_to, limit);
        let request = match payload {
            Some(payload) => {
                builder.build_with_payload(payload, UPayloadFormat::UPAYLOAD_FORMAT_JSON)
            }
            None => builder.build(),
        }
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
                let status = message.commstatus().unwrap_or(UCode::OK);
                let payload = message
                    .payload
                    .map(|payload| payload.to_vec())
                    .unwrap_or_default();
                return Ok((status, payload));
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
            "os_image": format!("ghcr.io/ns/os@sha256:{}", "a".repeat(64)),
            "apps": [{
                "name": "gateway",
                "class": "independent",
                "image": format!("ghcr.io/ns/gateway@sha256:{}", "b".repeat(64)),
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

    /// `answered` with one feature and one feature the device could ask
    /// for.
    fn with_features() -> Value {
        let mut whole = answered();
        whole["features"] = json!([{
            "name": "radio",
            "class": "feature-on-demand",
            "image": format!("ghcr.io/ns/radio@sha256:{}", "e".repeat(64)),
            "config_files": [],
            "activation": "restart",
            "min_os_version": null,
            "signal": "band=fm",
            "revision": format!("sha256:{}", "f".repeat(64)),
            "config_digest": format!("sha256:{}", "0".repeat(64)),
            "prestage": true,
            "entitled": false,
        }]);
        whole["available_features"] = json!([{"name": "parking", "signal": null}]);
        whole
    }

    /// `with_features` with the key `key` of its feature replaced, or
    /// removed for `None`.
    fn with_feature(key: &str, value: Option<Value>) -> Value {
        let mut whole = with_features();
        let feature = whole["features"][0].as_object_mut().expect("an object");
        match value {
            Some(value) => feature.insert(key.to_string(), value),
            None => feature.remove(key),
        };
        whole
    }

    /// `with_features` with these features the device could ask for.
    fn with_available(available: Value) -> Value {
        let mut whole = with_features();
        whole["available_features"] = available;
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
    fn reads_the_registry_front_an_answer_names_and_keeps_it_with_the_desired_state() {
        let front = |state: DesiredState| (state.registry_host, state.registry_credential_url);
        let fronted = with(
            &["registry_credential_url"],
            Some(json!("https://cred.example.com")),
        );
        let mut fronted = fronted;
        fronted["registry_host"] = json!("reg.example.com");
        let named = (
            Some("reg.example.com".to_string()),
            Some("https://cred.example.com".to_string()),
        );
        assert_eq!(read(&fronted).map(front), Ok(named.clone()));
        let dir = tempfile::tempdir().expect("a directory");
        State::new(dir.path())
            .write(DESIRED, &fronted.to_string())
            .expect("written");
        assert_eq!(kept(dir.path()).map(front), Some(named));

        // Without the keys, or with null, there is no front.
        assert_eq!(read(&answered()).map(front), Ok((None, None)));
        let null = with(&["registry_host"], Some(Value::Null));
        assert_eq!(read(&null).map(front), Ok((None, None)));
        // A value of another type makes the answer none.
        for key in ["registry_host", "registry_credential_url"] {
            for value in [json!(7), json!(["reg.example.com"]), json!({})] {
                assert!(
                    read(&with(&[key], Some(value.clone()))).is_err(),
                    "{key} {value}"
                );
            }
        }
    }

    #[test]
    fn takes_a_desired_state_of_the_whole_shape_and_nothing_else() {
        assert_eq!(
            read(&answered()),
            Ok(DesiredState {
                change: 12,
                update_mode: UpdateMode::Safe,
                os_image: Some(format!("ghcr.io/ns/os@sha256:{}", "a".repeat(64))),
                apps: vec![App {
                    name: "gateway".into(),
                    class: "independent".into(),
                    image: Some(format!("ghcr.io/ns/gateway@sha256:{}", "b".repeat(64))),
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
                features: vec![],
                available_features: vec![],
                metrics: Metrics {
                    enabled: false,
                    interval_seconds: 10,
                },
                registry_host: None,
                registry_credential_url: None,
            })
        );
        // The metrics setting is taken in with the desired state and read
        // back from the file it is kept in; an answer without the key, as a
        // desired state kept from before there was one, has collection off
        // at 10 s.
        let collecting = with(
            &["metrics"],
            Some(json!({"enabled": true, "interval_seconds": 5})),
        );
        let on_at_five = Metrics {
            enabled: true,
            interval_seconds: 5,
        };
        assert_eq!(read(&collecting).map(|state| state.metrics), Ok(on_at_five));
        let dir = tempfile::tempdir().expect("a directory");
        State::new(dir.path())
            .write(DESIRED, &collecting.to_string())
            .expect("written");
        assert_eq!(
            kept(dir.path()).map(|state| state.metrics),
            Some(on_at_five)
        );
        State::new(dir.path())
            .write(DESIRED, &answered().to_string())
            .expect("written");
        assert_eq!(
            kept(dir.path()).map(|state| state.metrics),
            Some(Metrics {
                enabled: false,
                interval_seconds: 10,
            })
        );
        assert_eq!(
            read(&with(
                &["metrics"],
                Some(json!({"enabled": false, "interval_seconds": 10}))
            )),
            read(&answered())
        );
        for interval in [1, 10] {
            assert_eq!(
                read(&with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": interval}))
                ))
                .map(|state| state.metrics.interval_seconds),
                Ok(interval),
            );
        }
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
        // for are taken with it; without the keys, and with empty lists,
        // there are none.
        let taken = read(&with_features()).expect("a desired state");
        assert_eq!(
            taken.features,
            vec![Feature {
                app: App {
                    name: "radio".into(),
                    class: "feature-on-demand".into(),
                    image: Some(format!("ghcr.io/ns/radio@sha256:{}", "e".repeat(64))),
                    config_files: vec![],
                    activation: "restart".into(),
                    min_os_version: None,
                    revision: format!("sha256:{}", "f".repeat(64)),
                    config_digest: format!("sha256:{}", "0".repeat(64)),
                },
                signal: Some("band=fm".into()),
                prestage: true,
                entitled: false,
            }]
        );
        assert_eq!(
            taken.available_features,
            vec![AvailableFeature {
                name: "parking".into(),
                signal: None,
            }]
        );
        assert_eq!(read(&answered()).map(|state| state.features), Ok(vec![]));
        let mut without = with_features();
        without["features"] = json!([]);
        without["available_features"] = json!([]);
        assert_eq!(read(&without), read(&answered()));
        let mut unsignalled = with_features();
        unsignalled["features"][0]["signal"] = Value::Null;
        assert_eq!(
            read(&unsignalled).map(|state| state.features[0].signal.clone()),
            Ok(None)
        );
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
                "a feature that is a text",
                with(&["features"], Some(json!(["radio"]))),
            ),
            (
                "a feature that is an app alone",
                with(&["features"], Some(json!([answered()["apps"][0]]))),
            ),
            ("a feature without a name", with_feature("name", None)),
            (
                "a feature without the image key",
                with_feature("image", None),
            ),
            (
                "a feature without the signal key",
                with_feature("signal", None),
            ),
            (
                "a feature whose signal is a number",
                with_feature("signal", Some(json!(1))),
            ),
            (
                "a feature without a revision",
                with_feature("revision", None),
            ),
            (
                "a feature without a config digest",
                with_feature("config_digest", None),
            ),
            (
                "a feature that does not say whether it is pre-staged",
                with_feature("prestage", None),
            ),
            (
                "a feature whose pre-staging is a text",
                with_feature("prestage", Some("true".into())),
            ),
            (
                "a feature that does not say whether the device is entitled",
                with_feature("entitled", None),
            ),
            (
                "a feature whose entitlement is null",
                with_feature("entitled", Some(Value::Null)),
            ),
            (
                "a feature with a key nobody knows",
                with_feature("until", Some("2030-01-31".into())),
            ),
            (
                "an available feature that is a text",
                with_available(json!(["parking"])),
            ),
            (
                "an available feature without a name",
                with_available(json!([{"signal": null}])),
            ),
            (
                "an available feature without the signal key",
                with_available(json!([{"name": "parking"}])),
            ),
            (
                "an available feature with a key nobody knows",
                with_available(json!([{"name": "parking", "signal": null, "revision": "r"}])),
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
            (
                "metrics that are null",
                with(&["metrics"], Some(Value::Null)),
            ),
            (
                "metrics that are a text",
                with(&["metrics"], Some("on".into())),
            ),
            (
                "metrics whose enabled is a text",
                with(
                    &["metrics"],
                    Some(json!({"enabled": "on", "interval_seconds": 5})),
                ),
            ),
            (
                "metrics that do not say whether they are enabled",
                with(&["metrics"], Some(json!({"interval_seconds": 5}))),
            ),
            (
                "metrics without an interval",
                with(&["metrics"], Some(json!({"enabled": true}))),
            ),
            (
                "metrics with an interval of 0",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": 0})),
                ),
            ),
            (
                "metrics with an interval of 11",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": 11})),
                ),
            ),
            (
                "metrics with an interval that is negative",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": -5})),
                ),
            ),
            (
                "metrics with an interval with a fraction",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": 2.5})),
                ),
            ),
            (
                "metrics with an interval that is a text",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": "5"})),
                ),
            ),
            (
                "metrics with an interval that is null",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": null})),
                ),
            ),
            (
                "metrics with a key nobody knows",
                with(
                    &["metrics"],
                    Some(json!({"enabled": true, "interval_seconds": 5, "extra": 1})),
                ),
            ),
        ] {
            assert!(read(&broken).is_err(), "took {why}: {broken}");
        }
        assert!(parse(b"").is_err(), "took an empty payload");
        assert!(parse(b"{\"change\": 1").is_err(), "took half an object");
        assert!(parse(&[0xff, 0xfe]).is_err(), "took what is no text");
    }

    /// The device of the tests of the rounds.
    const DID: &str = "0123456789abcdef0123456789abcdef";

    /// What the fleet service sends when it is sent a request: the messages
    /// the device receives then, in their order.
    type Script = Box<dyn FnMut(&UMessage) -> Vec<UMessage> + Send>;

    /// The way to the fleet service as a test plays it: it records what the
    /// device sends, has the fleet service's script answer each request,
    /// and takes or refuses the listener as the test says.
    #[derive(Clone)]
    struct Played(Arc<Play>);

    struct Play {
        connections: watch::Sender<u64>,
        /// Why no listener can be registered, if none can.
        deaf: std::sync::Mutex<Option<fn() -> Unsent>>,
        listened: std::sync::Mutex<Vec<Arc<dyn UListener>>>,
        sent: std::sync::Mutex<Vec<UMessage>>,
        script: std::sync::Mutex<Script>,
    }

    impl Played {
        /// A way on which the fleet service answers as `script` says.
        fn new(script: impl FnMut(&UMessage) -> Vec<UMessage> + Send + 'static) -> Played {
            Played(Arc::new(Play {
                connections: watch::Sender::new(0),
                deaf: std::sync::Mutex::new(None),
                listened: std::sync::Mutex::new(Vec::new()),
                sent: std::sync::Mutex::new(Vec::new()),
                script: std::sync::Mutex::new(Box::new(script)),
            }))
        }

        /// Begins a connection.
        fn connect(&self) {
            self.0.connections.send_modify(|count| *count += 1);
        }

        /// Has every registration of a listener fail with what `why` makes,
        /// or succeed again for `None`.
        fn deafen(&self, why: Option<fn() -> Unsent>) {
            *self.0.deaf.lock().expect("the refusal") = why;
        }

        /// How often a listener was registered.
        fn listeners(&self) -> usize {
            self.0.listened.lock().expect("the listeners").len()
        }

        /// The methods of the fleet service the device sent requests to, in
        /// the order of the requests.
        fn asked(&self) -> Vec<u16> {
            let sent = self.0.sent.lock().expect("what was sent");
            sent.iter()
                .filter(|message| message.is_request())
                .filter_map(|message| u16::try_from(message.sink()?.resource_id).ok())
                .collect()
        }
    }

    #[async_trait]
    impl Way for Played {
        fn connections(&self) -> watch::Receiver<u64> {
            self.0.connections.subscribe()
        }

        async fn send(&self, message: UMessage) -> Result<(), Unsent> {
            let answers = if message.is_request() {
                (self.0.script.lock().expect("the script"))(&message)
            } else {
                Vec::new()
            };
            self.0.sent.lock().expect("what was sent").push(message);
            let listener = self
                .0
                .listened
                .lock()
                .expect("the listeners")
                .last()
                .cloned();
            for answer in answers {
                listener
                    .as_ref()
                    .expect("a listener before a request")
                    .on_receive(answer)
                    .await;
            }
            Ok(())
        }

        async fn listen(
            &self,
            _source: UUri,
            _sink: UUri,
            listener: Arc<dyn UListener>,
        ) -> Result<(), Unsent> {
            if let Some(why) = *self.0.deaf.lock().expect("the refusal") {
                return Err(why());
            }
            self.0
                .listened
                .lock()
                .expect("the listeners")
                .push(listener);
            Ok(())
        }
    }

    /// The fleet service's response to `request` with the status `code` and
    /// the JSON `payload`.
    fn response(request: &UMessage, code: UCode, payload: &Value) -> UMessage {
        UMessageBuilder::response_for_request(request.attributes().expect("attributes"))
            .with_comm_status(code)
            .build_with_payload(payload.to_string(), UPayloadFormat::UPAYLOAD_FORMAT_JSON)
            .expect("a response")
    }

    /// A nudge of the fleet service for the device.
    fn nudge() -> UMessage {
        let to = broker::device_uri(DID, RECONCILE).expect("the device's method");
        UMessageBuilder::request(to, broker::fleet_uri(0), 1000)
            .build()
            .expect("a nudge")
    }

    /// A fleet service that answers the desired state of [`answered`], and a
    /// request for a feature with what `feature` makes of it.
    fn fleet_service(
        mut feature: impl FnMut(&UMessage) -> Vec<UMessage> + Send + 'static,
    ) -> Played {
        Played::new(move |request| {
            let method = request.sink().map(|sink| sink.resource_id);
            if method == Some(u32::from(FEATURE)) {
                feature(request)
            } else {
                vec![response(request, UCode::OK, &answered())]
            }
        })
    }

    /// The refusal of a request for a feature.
    fn not_entitled(request: &UMessage) -> UMessage {
        response(
            request,
            UCode::PERMISSION_DENIED,
            &json!({"message": "not-entitled"}),
        )
    }

    /// A request for the feature `radio`, and where its answer is read.
    fn ask() -> (
        Option<Ask>,
        oneshot::Receiver<Result<features::Answer, String>>,
    ) {
        let (answer, answered) = oneshot::channel();
        let ask = Ask {
            feature: "radio".into(),
            answer,
        };
        (Some(ask), answered)
    }

    /// What a round is run on: a state directory, and where the desired
    /// state that was taken in is told.
    struct Bench {
        dir: tempfile::TempDir,
        taken_in: watch::Sender<inventory::Desired>,
        wanted: watch::Sender<Option<DesiredState>>,
    }

    impl Bench {
        fn new() -> Bench {
            Bench {
                dir: tempfile::tempdir().expect("a directory"),
                taken_in: watch::Sender::new(inventory::Desired::default()),
                wanted: watch::Sender::new(None),
            }
        }

        /// The device's side on `way`, asking every hour unasked.
        fn reconciler<'a>(&'a self, way: &'a Played) -> Reconciler<'a, Played> {
            let hour = Duration::from_secs(3600);
            Reconciler::new(
                DID,
                hour,
                self.dir.path(),
                way,
                &self.taken_in,
                &self.wanted,
                renewer(DID, way).1,
            )
        }

        /// The change of the desired state that was taken in, if one was.
        fn taken(&self) -> Option<u64> {
            self.wanted.borrow().as_ref().map(|state| state.change)
        }
    }

    #[tokio::test]
    async fn a_feature_request_that_is_the_first_on_a_connection_asks_for_the_desired_state_too() {
        let way = fleet_service(|request| vec![not_entitled(request)]);
        let bench = Bench::new();
        let mut reconciler = bench.reconciler(&way);
        way.connect();

        let (first, answered) = ask();
        reconciler.round("feature-request", first).await;

        assert_eq!(answered.await, Ok(Ok(features::Answer::NotEntitled)));
        assert_eq!(way.listeners(), 1);
        assert_eq!(way.asked(), [FEATURE, DESIRED_STATE]);
        assert!(bench.taken().is_some(), "no desired state was taken in");
        let next = reconciler.again;
        assert!(next.is_some(), "the device asks no more unasked");

        // A refused request on a connection that was used before asks for
        // nothing else, and leaves the next try where it was.
        let (second, answered) = ask();
        reconciler.round("feature-request", second).await;

        assert_eq!(answered.await, Ok(Ok(features::Answer::NotEntitled)));
        assert_eq!(way.listeners(), 1);
        assert_eq!(way.asked(), [FEATURE, DESIRED_STATE, FEATURE]);
        assert_eq!(reconciler.again, next);
    }

    #[tokio::test]
    async fn a_granted_feature_and_a_nudge_while_a_request_waits_ask_for_the_desired_state() {
        for (case, granted) in [("granted", true), ("nudged", false)] {
            let way = fleet_service(move |request| {
                if granted {
                    vec![response(request, UCode::OK, &json!({"state": "granted"}))]
                } else {
                    // The nudge arrives before the refusal.
                    vec![nudge(), not_entitled(request)]
                }
            });
            let bench = Bench::new();
            let mut reconciler = bench.reconciler(&way);
            way.connect();
            reconciler.round("connected", None).await;
            assert_eq!(way.asked(), [DESIRED_STATE], "{case}");
            bench.wanted.send_replace(None);

            let (ask, answered) = ask();
            reconciler.round("feature-request", ask).await;

            let want = if granted {
                features::Answer::Granted
            } else {
                features::Answer::NotEntitled
            };
            assert_eq!(answered.await, Ok(Ok(want)), "{case}");
            assert_eq!(
                way.asked(),
                [DESIRED_STATE, FEATURE, DESIRED_STATE],
                "{case}"
            );
            assert!(
                bench.taken().is_some(),
                "{case}: no desired state was taken in"
            );
            assert_eq!(way.listeners(), 1, "{case}");
        }
    }

    #[tokio::test]
    async fn a_feature_request_is_refused_when_the_listener_cannot_be_registered() {
        let way = fleet_service(|request| vec![not_entitled(request)]);
        let bench = Bench::new();
        let mut reconciler = bench.reconciler(&way);

        // Without a connection there is nobody to ask, and no try is owed:
        // the next connection begins with one.
        way.deafen(Some(|| Unsent::NotConnected));
        let (first, answered) = ask();
        reconciler.round("feature-request", first).await;
        assert_eq!(answered.await, Ok(Err("not-connected".into())));
        assert_eq!((reconciler.again, reconciler.owed), (None, None));

        // A broker that does not take the listener on a connection the
        // request was the first to use: the request is refused with the
        // reason, and the connection's try for the desired state is owed.
        way.deafen(Some(|| Unsent::Failed("subscription refused".into())));
        way.connect();
        let (second, answered) = ask();
        reconciler.round("feature-request", second).await;
        assert_eq!(answered.await, Ok(Err("subscription refused".into())));
        assert!(reconciler.again.is_some(), "the device does not try again");
        assert_eq!(reconciler.owed, Some("connected"));

        // On a connection that is not new, a request owes no try of its own
        // and takes none away.
        reconciler.owed = None;
        let (third, answered) = ask();
        reconciler.round("feature-request", third).await;
        assert_eq!(answered.await, Ok(Err("subscription refused".into())));
        assert_eq!(reconciler.owed, None);
        assert_eq!(way.asked(), [0u16; 0]);
        assert_eq!(bench.taken(), None);

        // The try that is owed registers the listener and asks.
        way.deafen(None);
        reconciler.round("connected", None).await;
        assert_eq!(way.asked(), [DESIRED_STATE]);
        assert!(bench.taken().is_some(), "no desired state was taken in");
    }

    /// What the fleet service sends a device to tell it to renew its
    /// certificate, with `payload`.
    fn word_to_renew(payload: &Value) -> UMessage {
        let to = broker::device_uri(DID, REPLIES).expect("the device's resource");
        UMessageBuilder::notification(broker::fleet_uri(renewal::RENEW), to)
            .build_with_payload(payload.to_string(), UPayloadFormat::UPAYLOAD_FORMAT_JSON)
            .expect("a notification")
    }

    /// The renewal of the certificate has no listener of its own: its
    /// request goes out beside the reconciler's, the one listener hears the
    /// answer, and neither waits for the other.
    #[tokio::test(start_paused = true)]
    async fn hands_the_renewal_its_answer_and_the_word_to_renew_while_it_goes_on_reconciling() {
        use renewal::Fleet;

        // The requests for a certificate, as they were sent.
        let asked = Arc::new(std::sync::Mutex::new(Vec::<UMessage>::new()));
        // The first is answered with an error, the second with a
        // certificate, and no later one at all.
        let way = {
            let asked = asked.clone();
            Played::new(move |request| {
                let method = request.sink().map(|sink| sink.resource_id);
                if method != Some(u32::from(renewal::RENEWAL)) {
                    return vec![response(request, UCode::OK, &answered())];
                }
                let mut asked = asked.lock().expect("the requests");
                asked.push(request.clone());
                match asked.len() {
                    1 => vec![response(
                        request,
                        UCode::UNAVAILABLE,
                        &json!({"message": "signer-unavailable"}),
                    )],
                    2 => vec![response(request, UCode::OK, &json!({"certificate": "c"}))],
                    _ => Vec::new(),
                }
            })
        };
        let bench = Bench::new();
        let (renewer, beside, mut told) = renewer(DID, &way);
        let (_features, features) = mpsc::unbounded_channel();
        let asks = Asks {
            features,
            renewal: beside,
        };
        let hour = Duration::from_secs(3600);
        let running = run(
            DID,
            hour,
            bench.dir.path(),
            &way,
            &bench.taken_in,
            &bench.wanted,
            asks,
        );
        tokio::pin!(running);
        let limit = Duration::from_secs(60);

        // It is told when a connection has the listener, and not before.
        let mut listening = renewer.listening();
        let _ = tokio::time::timeout(Duration::ZERO, &mut running).await;
        assert!(!listening.has_changed().expect("the listener's count"));
        way.connect();
        tokio::select! {
            () = &mut running => unreachable!(),
            () = changed(&mut listening) => {}
            () = tokio::time::sleep(Duration::from_secs(5)) => {
                panic!("not told that the connection has its listener")
            }
        }
        assert_eq!(way.listeners(), 1);

        let failed = tokio::select! {
            () = &mut running => unreachable!(),
            answer = renewer.request("a request", limit) => answer,
        };
        assert_eq!(
            failed,
            Ok((
                UCode::UNAVAILABLE,
                br#"{"message":"signer-unavailable"}"#.to_vec()
            ))
        );
        let issued = tokio::select! {
            () = &mut running => unreachable!(),
            answer = renewer.request("a request", limit) => answer,
        };
        assert_eq!(issued, Ok((UCode::OK, br#"{"certificate":"c"}"#.to_vec())));
        {
            let asked = asked.lock().expect("the requests");
            let request = &asked[1];
            assert_eq!(
                request.sink(),
                Some(&broker::fleet_uri(renewal::RENEWAL)),
                "where the request goes"
            );
            assert_eq!(
                request.source(),
                broker::device_uri(DID, REPLIES).ok().as_ref(),
                "where its answer goes"
            );
            assert_eq!(request.ttl(), Some(60_000), "how long it lives");
            let payload = request.payload.clone().expect("a payload");
            let payload: Value = serde_json::from_slice(&payload).expect("JSON");
            assert_eq!(payload, json!({"csr": "a request"}));
        }

        // While a request waits for its answer, the device answers a nudge
        // and asks for its desired state, and hears the word to renew.
        let reconciled = way.asked().iter().filter(|m| **m == DESIRED_STATE).count();
        let listener = way.0.listened.lock().expect("the listeners")[0].clone();
        let began = Instant::now();
        let unanswered = tokio::select! {
            () = &mut running => unreachable!(),
            answer = renewer.request("a request", limit) => answer,
            () = async {
                tokio::time::sleep(Duration::from_secs(10)).await;
                listener.on_receive(nudge()).await;
                listener.on_receive(word_to_renew(&json!({"renew": true}))).await;
                // What says nothing of the kind is not the word.
                listener.on_receive(word_to_renew(&json!({"renew": false}))).await;
                listener.on_receive(word_to_renew(&json!({}))).await;
                std::future::pending().await
            } => unreachable!(),
        };
        assert_eq!(unanswered, Err(Unanswered::Unavailable("no-answer".into())));
        assert_eq!(began.elapsed(), limit, "how long it waited");
        assert_eq!(
            way.asked().iter().filter(|m| **m == DESIRED_STATE).count(),
            reconciled + 1,
            "requests for the desired state after the nudge"
        );
        assert_eq!(told.try_recv(), Ok(()), "the word to renew");
        assert!(told.try_recv().is_err(), "told more than once");

        // Without a connection there is nobody to ask.
        let (alone, _, _) = super::renewer(DID, &Unconnected);
        assert_eq!(
            alone.request("a request", limit).await,
            Err(Unanswered::NotConnected)
        );
    }

    /// A way without a connection.
    #[derive(Clone)]
    struct Unconnected;

    #[async_trait]
    impl Way for Unconnected {
        fn connections(&self) -> watch::Receiver<u64> {
            watch::Sender::new(0).subscribe()
        }

        async fn send(&self, _message: UMessage) -> Result<(), Unsent> {
            Err(Unsent::NotConnected)
        }

        async fn listen(
            &self,
            _source: UUri,
            _sink: UUri,
            _listener: Arc<dyn UListener>,
        ) -> Result<(), Unsent> {
            Err(Unsent::NotConnected)
        }
    }
}
