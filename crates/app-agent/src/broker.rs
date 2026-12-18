//! The device's one connection to the fleet: to the MQTT broker whose
//! address the fleet service gave with the certificate.
//!
//! The connection is a uProtocol MQTT 5 transport in its off-vehicle mode,
//! with the DID as the device's authority and as its MQTT client id. The
//! agent shows the stored certificate with the stored key, and trusts the
//! broker by the stored CA certificates and by nothing else, and only when
//! its certificate names the address the agent connects to.
//!
//! [`hold`] is the one owner of the connection, also when the device
//! replaces its certificate: [`Uplink::switch`] asks it to give the
//! connection up and to make the next one with the new key, certificate and
//! CA certificates, which become the stored ones once that connection is
//! up (see [`crate::renewal`]). A broker that refuses them, or that gives
//! them no answer while it admits the old ones, leaves the device connected
//! with what it had.
//!
//! What the agent sends the fleet service, and what it hears from it, goes
//! through an [`Uplink`], which [`hold`] gives the connection of the moment
//! and takes it from again: neither a sender nor a listener holds a
//! connection of its own, and each learns from [`Uplink::connections`] that
//! there is a new one, which knows no listener of the one before. The broker
//! lets a device subscribe to `fleet/<its DID>` alone, so that is the one
//! thing a listener can be registered for: see [`Uplink::listen`]. A
//! connection on which that could not be done in time is given up and
//! replaced, as one that was lost is.
//!
//! [`hold`] connects, and connects again whenever the broker cannot be
//! reached or the connection is lost, after 1 s, 2 s, 4 s and so on, up to
//! `--retry-cap-seconds`. A broker that answers and refuses the connection
//! tells a device that it is not enrolled any more: the agent keeps its key
//! and its certificate, keeps trying, and looks at its seed every 10 s, where
//! a token other than the one it enrolled with ends [`hold`], so that the
//! device enrolls anew. A device whose approval named no broker says so once
//! and looks at its seed in the same way.
//!
//! The transport tries by itself to connect again when its connection is
//! lost, with waits of its own and without saying why it fails. The agent
//! therefore gives every connection a runtime of its own, and ends that
//! runtime with the connection: what the transport started ends with it. The
//! MQTT client under the transport must not be freed while an attempt of its
//! own may still end, so a transport that is done is kept for a while: see
//! [`Connection::retire`].

use std::future::Future;
use std::path::PathBuf;
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use serde_json::json;
use tokio::runtime::{Builder, Handle, Runtime};
use tokio::sync::{mpsc, oneshot, watch, Notify};
use tokio::time::{sleep, sleep_until, timeout, Instant};
use up_rust::{UListener, UMessage, UStatus, UTransport, UUri, UUriError};
use up_transport_mqtt5::{
    Mqtt5Transport, Mqtt5TransportOptions, MqttClientOptions, SslOptions, TransportMode,
};

use crate::enroll::CHECK_AGAIN;
use crate::reach::{self, BackOff};
use crate::renewal;
use crate::seed;
use crate::state::{
    sha256_hex, State, BROKER, CA, CERTIFICATE, KEY, NEXT_CA, NEXT_CERTIFICATE, NEXT_KEY,
    TOKEN_HASH,
};
use crate::Options;

/// The pause between two looks at whether the connection is still up.
const LOOK_AGAIN: Duration = Duration::from_millis(250);

/// How long a transport that is done is kept before it is freed: longer
/// than the 10 s the transport gives an attempt to connect.
const RETIRED: Duration = Duration::from_secs(30);

/// How long the broker has to take a message.
const SEND_LIMIT: Duration = Duration::from_secs(5);

/// The fleet service's uProtocol authority, its entity id and its major
/// version.
pub const FLEET_AUTHORITY: &str = "fleet";
const FLEET_ENTITY: u32 = 1;
const FLEET_VERSION: u8 = 1;

/// The URI of a resource of the fleet service.
///
/// # Panics
///
/// Never: the fleet service's authority is a valid one.
pub fn fleet_uri(resource_id: u16) -> UUri {
    UUri::try_from_parts(FLEET_AUTHORITY, FLEET_ENTITY, FLEET_VERSION, resource_id)
        .expect("the fleet service's authority is valid")
}

/// The URI of a resource of the app agent of the device `did`, which is the
/// entity it is on the link to the host agent, under the device's DID as
/// its authority.
///
/// # Errors
///
/// A DID that is no authority.
pub fn device_uri(did: &str, resource_id: u16) -> Result<UUri, UUriError> {
    UUri::try_from_parts(did, hostlink::QM_ENTITY, hostlink::VERSION, resource_id)
}

/// Why a message was not sent.
#[derive(Debug, PartialEq, Eq)]
pub enum Unsent {
    /// The agent holds no connection to the broker.
    NotConnected,
    /// The connection did not take the message: what it said.
    Failed(String),
}

/// The device's way to the fleet service: the connection to the broker that
/// [`hold`] holds at the moment, if it holds one.
///
/// Every connection is a new transport, so nothing that sends or listens
/// keeps one: it sends and registers its listener through here, and takes
/// [`Uplink::connections`] to learn that a connection began. A message is
/// sent, and a listener registered, on the runtime of its connection, and
/// the work ends with it.
#[derive(Clone)]
pub struct Uplink {
    live: Arc<Mutex<Option<Live>>>,
    connections: watch::Sender<u64>,
    /// Where [`Uplink::switch`] asks for a connection with the new files of
    /// a renewal, and where [`hold`] takes those requests, one [`hold`] at a
    /// time.
    switches: mpsc::UnboundedSender<Switch>,
    asked: Arc<tokio::sync::Mutex<mpsc::UnboundedReceiver<Switch>>>,
    /// Where [`hold`] tells what became of a connection with new files that
    /// nobody asked it for, and where [`Uplink::taken_up`] hears it.
    outcomes: mpsc::UnboundedSender<Switched>,
    left: Arc<tokio::sync::Mutex<mpsc::UnboundedReceiver<Switched>>>,
}

/// A request for a connection with the new files of a renewal: where what
/// became of it is told.
type Switch = oneshot::Sender<Switched>;

/// The connection of the moment: its transport, the runtime the
/// transport's work runs on, and where [`hold`] is told to give it up.
struct Live {
    transport: Arc<Mqtt5Transport>,
    runtime: Handle,
    given_up: Arc<Notify>,
}

/// Why work over a connection was not done.
enum Undone {
    Unsent(Unsent),
    /// The work was cut off at [`SEND_LIMIT`]: where the connection it ran
    /// on is given up.
    CutOff(Arc<Notify>),
}

impl Undone {
    /// What the caller is told of a message that was cut off.
    fn unsent(self) -> Unsent {
        match self {
            Undone::Unsent(unsent) => unsent,
            Undone::CutOff(_) => Unsent::Failed("the broker did not take it in time".into()),
        }
    }
}

impl Uplink {
    /// A way to the fleet service that has no connection yet.
    pub fn new() -> Uplink {
        let (switches, asked) = mpsc::unbounded_channel();
        let (outcomes, left) = mpsc::unbounded_channel();
        Uplink {
            live: Arc::new(Mutex::new(None)),
            connections: watch::Sender::new(0),
            switches,
            asked: Arc::new(tokio::sync::Mutex::new(asked)),
            outcomes,
            left: Arc::new(tokio::sync::Mutex::new(left)),
        }
    }

    /// Has [`hold`] give up the connection of the moment and make one with
    /// the new key, certificate and CA certificates of the state directory,
    /// and returns what became of it: connected, and the new files are the
    /// device's from then on; or refused by the broker, and the new files
    /// are gone and the device connects with what it had. A broker that
    /// gives the new files no answer says nothing of the certificate, and is
    /// tried with the old files next: when it admits those, the new ones
    /// are gone and the device is connected with what it had; when it gives
    /// them no answer either, it is tried with the new and the old in turn
    /// until it answers.
    pub async fn switch(&self) -> Switched {
        let (tell, told) = oneshot::channel();
        if self.switches.send(tell).is_err() {
            return Switched::GivenUp;
        }
        told.await.unwrap_or(Switched::GivenUp)
    }

    /// Returns what became of a connection [`hold`] made with new files
    /// that [`Uplink::switch`] did not ask it for: those an agent before
    /// this one left whole, which [`hold`] connects with when it starts.
    pub async fn taken_up(&self) -> Switched {
        match self.left.lock().await.recv().await {
            Some(switched) => switched,
            // Never: the uplink itself holds where they are told.
            None => std::future::pending().await,
        }
    }

    /// The number of connections there have been: it changes whenever a
    /// connection to the broker begins.
    pub fn connections(&self) -> watch::Receiver<u64> {
        self.connections.subscribe()
    }

    /// Whether there is a connection to the broker at this moment.
    pub fn connected(&self) -> bool {
        self.live
            .lock()
            .unwrap_or_else(PoisonError::into_inner)
            .is_some()
    }

    /// Sends a message over the connection of the moment and returns when
    /// the broker has taken it.
    ///
    /// # Errors
    ///
    /// [`Unsent::NotConnected`] without a connection, and [`Unsent::Failed`]
    /// when the connection did not take the message within [`SEND_LIMIT`]
    /// or ended first.
    pub async fn send(&self, message: UMessage) -> Result<(), Unsent> {
        self.over(|transport| async move { transport.send(message).await })
            .await
            .map_err(Undone::unsent)
    }

    /// Registers `listener` on the connection of the moment for the
    /// messages from `source` to `sink`, and returns when the broker has
    /// taken the subscription. A listener is registered for one connection:
    /// the next one knows nothing of it.
    ///
    /// A connection whose broker did not take the subscription in time is
    /// given up, and [`hold`] makes another. The transport notes a listener
    /// before the broker has acknowledged the subscription, and a
    /// registration that is cut off leaves that note behind: the transport
    /// would take the next registration for done without subscribing, and
    /// the agent would hear nothing on a connection it counts as good.
    ///
    /// # Errors
    ///
    /// [`Unsent::NotConnected`] without a connection, and [`Unsent::Failed`]
    /// when the broker did not take the subscription within [`SEND_LIMIT`],
    /// refused it, or the connection ended first.
    pub async fn listen(
        &self,
        source: UUri,
        sink: UUri,
        listener: Arc<dyn UListener>,
    ) -> Result<(), Unsent> {
        self.over(|transport| async move {
            transport
                .register_listener(&source, Some(&sink), listener)
                .await
        })
        .await
        .map_err(|undone| {
            if let Undone::CutOff(given_up) = &undone {
                // Kept until `hold` looks, should it not be looking now.
                given_up.notify_one();
            }
            undone.unsent()
        })
    }

    /// Runs `work` with the transport of the connection of the moment, and
    /// returns what it did within [`SEND_LIMIT`].
    async fn over<W, F>(&self, work: W) -> Result<(), Undone>
    where
        W: FnOnce(Arc<Mqtt5Transport>) -> F,
        F: Future<Output = Result<(), UStatus>> + Send + 'static,
    {
        let (mut working, given_up) = {
            let live = self.live.lock().unwrap_or_else(PoisonError::into_inner);
            let Some(live) = live.as_ref() else {
                return Err(Undone::Unsent(Unsent::NotConnected));
            };
            // On the connection's own runtime: work that is under way when
            // the connection is retired ends with that runtime, and with
            // it the work's hold on the transport.
            (
                live.runtime.spawn(work(live.transport.clone())),
                live.given_up.clone(),
            )
        };
        let failed = |reason: String| Err(Undone::Unsent(Unsent::Failed(reason)));
        match timeout(SEND_LIMIT, &mut working).await {
            Ok(Ok(Ok(()))) => Ok(()),
            Ok(Ok(Err(status))) => failed(status.get_message()),
            Ok(Err(_)) => failed("the connection ended".into()),
            Err(_) => {
                working.abort();
                Err(Undone::CutOff(given_up))
            }
        }
    }

    /// Makes `connection` the connection of the moment, and tells who
    /// follows [`Uplink::connections`]. Returns where the caller is told
    /// that this connection is to be given up: see [`Uplink::listen`].
    fn open(&self, connection: &Connection) -> Arc<Notify> {
        let given_up = Arc::new(Notify::new());
        let mut live = self.live.lock().unwrap_or_else(PoisonError::into_inner);
        *live = Some(Live {
            transport: connection.transport.clone(),
            runtime: connection.handle.clone(),
            given_up: given_up.clone(),
        });
        // Counted before anybody can see it: whoever finds a connection
        // reads its number, not the one before's.
        self.connections.send_modify(|count| *count += 1);
        drop(live);
        given_up
    }

    /// Lets go of the connection of the moment, before it is retired.
    fn close(&self) {
        *self.live.lock().unwrap_or_else(PoisonError::into_inner) = None;
    }
}

/// What became of a connection that was to be made with the new key,
/// certificate and CA certificates of a renewal.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Switched {
    /// The device is connected with them, and they are what it keeps.
    Connected,
    /// The broker refused them: they are removed, and the device connects
    /// with what it had.
    Refused,
    /// The broker gave them no answer and admits what the device had: they
    /// are removed, and the device is connected with what it had.
    Unreachable,
    /// Nobody holds a connection for the device any more, or the new files
    /// are gone: nothing was tried.
    GivenUp,
}

/// What the transport says before the client's own error when a connection
/// could not be made.
const CONNECT_FAILED: &str = "Failed to connect to MQTT broker: ";

/// What the transport says, before the CONNACK's reason code and a closing
/// parenthesis, of a connection the broker answered and refused.
///
/// The client has no name for an MQTT 5 reason code in a CONNACK: a refusal,
/// Not authorized among them, is its general failure, as is an attempt that
/// failed on the device before any broker answered. The workspace's copy of
/// the transport tells them apart by the code the client's failure callback
/// is given, and names a refusal so (ADR 44).
const REFUSED: &str = "Refused(";

/// The client's general failure when it is no refusal: the attempt failed on
/// the device, as when the broker's name could not be looked up.
const FAILED_HERE: &str = "Failure";

/// Why a connection could not be made.
#[derive(Debug, PartialEq, Eq)]
enum Failure {
    /// The broker answered, and refused the connection, with this reason
    /// code in its CONNACK.
    Refused(u8),
    /// The broker gave no answer: the reason as the log names it, and what
    /// the client said.
    Unreachable(&'static str, String),
}

/// A connection to the broker, or what an attempt at one left, with the
/// runtime everything of it runs on.
struct Connection {
    /// Ended first, and with it the tasks the transport started and every
    /// send that is under way.
    _runtime: Own,
    /// Where a send over this connection runs.
    handle: Handle,
    /// Shared with the [`Uplink`] and its sends, all of which let go of it
    /// before it is freed: see [`Connection::retire`].
    transport: Arc<Mqtt5Transport>,
}

/// A runtime that ends, without waiting, when it is dropped: a runtime must
/// not be waited for where the agent's own tasks run.
struct Own(Option<Runtime>);

impl Drop for Own {
    fn drop(&mut self) {
        if let Some(runtime) = self.0.take() {
            runtime.shutdown_background();
        }
    }
}

/// The files a connection is made with: the CA certificates the broker is
/// trusted by, and the certificate and the key the device shows.
struct Files {
    ca: PathBuf,
    certificate: PathBuf,
    key: PathBuf,
}

impl Files {
    /// The files the device has.
    fn kept(state: &State) -> Files {
        Files {
            ca: state.path(CA),
            certificate: state.path(CERTIFICATE),
            key: state.path(KEY),
        }
    }

    /// The files of a renewal, which stand beside them until a connection
    /// was made with them.
    fn next(state: &State) -> Files {
        Files {
            ca: state.path(NEXT_CA),
            certificate: state.path(NEXT_CERTIFICATE),
            key: state.path(NEXT_KEY),
        }
    }
}

impl Connection {
    /// Connects to the broker at `uri` as the device `did`, with the key
    /// and the certificates of `files`.
    async fn open(files: Files, uri: String, did: &str) -> Result<Connection, Failure> {
        let client = |err: &dyn std::fmt::Display| Failure::Unreachable("client", err.to_string());
        let runtime = Builder::new_multi_thread()
            .worker_threads(1)
            .thread_name("broker")
            .enable_time()
            .build()
            .map_err(|err| client(&err))?;
        let options = Mqtt5TransportOptions {
            mode: TransportMode::OffVehicle,
            mqtt_client_options: MqttClientOptions {
                client_id: Some(did.to_string()),
                broker_uri: uri,
                // Nothing of an earlier connection is worth keeping: the
                // agent subscribes again on every connection, and what it
                // sends it sends again.
                clean_start: true,
                ssl_options: Some(SslOptions {
                    ca_path: None,
                    // With a trust store the client loads no other
                    // certificate, the system's included.
                    trust_store_path: Some(files.ca),
                    key_store_path: Some(files.certificate),
                    private_key_path: Some(files.key),
                    private_key_pwd: None,
                    // The client verifies the broker's certificate under
                    // the trust store and compares its names with the
                    // address. The transport as published does the first
                    // only: the workspace builds its own copy, which does
                    // both.
                    enable_hostname_verification: true,
                }),
                ..MqttClientOptions::default()
            },
            ..Mqtt5TransportOptions::default()
        };
        let did = did.to_string();
        // The transport starts its tasks on the runtime it is made on.
        let attempt = runtime.spawn(async move {
            let transport = Mqtt5Transport::new(options, did)
                .await
                .map_err(|status| client(&status.get_message()))?;
            let connected = transport
                .connect()
                .await
                .map_err(|status| failure(&status.get_message()));
            Ok((transport, connected))
        });
        let handle = runtime.handle().clone();
        let runtime = Own(Some(runtime));
        let (transport, connected) = match attempt.await {
            Ok(made) => made?,
            Err(err) => return Err(client(&err)),
        };
        let connection = Connection {
            _runtime: runtime,
            handle,
            transport: Arc::new(transport),
        };
        match connected {
            Ok(()) => Ok(connection),
            Err(failure) => {
                connection.retire();
                Err(failure)
            }
        }
    }

    /// Returns when the connection is lost.
    async fn lost(&self) {
        while self.transport.is_connected() {
            sleep(LOOK_AGAIN).await;
        }
    }

    /// Ends what the transport does, and frees the transport later: after a
    /// connection was lost or given up, and after an attempt that failed.
    ///
    /// The MQTT client under the transport is freed with the last reference
    /// to it, and each of its attempts to connect holds one until the
    /// client's own thread has told how the attempt ended. Freed there, the
    /// client waits for its own thread for ever, and so does every later
    /// connection of the process. A transport dropped at once can leave
    /// that reference the last: the moment a connection is lost the
    /// transport begins to connect again, and ending its runtime keeps it
    /// from a second attempt, not from ending the first; and an attempt
    /// that failed is told a moment before the client's thread lets go of
    /// it. Kept until every attempt has ended, the client is freed here
    /// instead. Should the transport's own attempt connect, the broker has
    /// two connections of the device until then, and closes the older one
    /// whenever the other connects. So it does with a connection that was
    /// given up while it was up: nothing of the transport is left running
    /// that would connect again.
    ///
    /// The transport is shared with the [`Uplink`], which let go of it
    /// before, and with the sends over it, which run on the connection's
    /// runtime and end with it, long before the transport is freed: the
    /// reference that is dropped here is the last.
    fn retire(self) {
        let Connection {
            _runtime: runtime,
            handle: _,
            transport,
        } = self;
        drop(runtime);
        tokio::spawn(async move {
            sleep(RETIRED).await;
            // Freeing the client waits for its threads.
            let _ = tokio::task::spawn_blocking(move || drop(transport)).await;
        });
    }
}

/// Tells a broker that refused the connection from one that gave no answer,
/// by what the transport says of a failed connection.
fn failure(message: &str) -> Failure {
    let cause = message.strip_prefix(CONNECT_FAILED).unwrap_or(message);
    let refused = cause
        .strip_prefix(REFUSED)
        .and_then(|rest| rest.strip_suffix(')'))
        .and_then(|code| code.parse().ok());
    match refused {
        Some(code) => Failure::Refused(code),
        None if cause == FAILED_HERE => Failure::Unreachable(
            "connect",
            format!("{FAILED_HERE}: the attempt failed on the device, before any broker answered"),
        ),
        None => Failure::Unreachable("connect", cause.to_string()),
    }
}

/// The broker's address as the MQTT client takes it. The fleet service
/// names the broker as `tls://host:port`, which the client calls `ssl://`.
/// An address without TLS is no broker of a fleet: `None`.
///
/// An IPv6 address before a port is named without its brackets: the client
/// takes what follows the last colon for the port either way, and compares
/// the certificate's names with what stands before it, brackets included.
fn client_uri(address: &str) -> Option<String> {
    let host = reach::host(address, &["tls://", "ssl://", "mqtts://"])?;
    let bare = host
        .strip_prefix('[')
        .and_then(|rest| rest.split_once("]:"))
        .filter(|(_, port)| !port.is_empty() && port.bytes().all(|b| b.is_ascii_digit()));
    Some(match bare {
        Some((ip, port)) => format!("ssl://{ip}:{port}"),
        None => format!("ssl://{host}"),
    })
}

/// A connection with the new files of a renewal that is to be made.
struct Switching {
    /// Who is told what became of it: whoever asked with
    /// [`Uplink::switch`], or, for the files an agent before this one left,
    /// whoever listens to [`Uplink::taken_up`].
    tell: Option<Switch>,
    /// Whether the broker gave the new files no answer at the last attempt:
    /// the next one is made with the old files.
    with_old: bool,
}

/// What [`hold`] keeps from one attempt to connect to the next.
struct Holding<'a> {
    options: &'a Options,
    did: &'a str,
    uplink: &'a Uplink,
    state: State,
    /// The broker's address as the fleet service gave it.
    address: String,
    back_off: BackOff,
    /// When the seed is looked at next, while the broker refuses the device.
    look_at_seed: Option<Instant>,
    /// The connection with the new files of a renewal, while that is the
    /// connection to make.
    switching: Option<Switching>,
}

impl Holding<'_> {
    /// Takes a request for a connection with the new files of a renewal, if
    /// the state directory holds them; a request without them is told that
    /// nothing was tried.
    fn take(&mut self, tell: Switch) {
        if self.state.holds(NEXT_CERTIFICATE) {
            self.switching = Some(Switching {
                tell: Some(tell),
                with_old: false,
            });
        } else {
            // Whoever asked may have ended.
            let _ = tell.send(Switched::GivenUp);
        }
    }

    /// Tells what became of the connection with the new files.
    fn tell(&self, switching: Switching, outcome: Switched) {
        // Whoever asked, or listens, may have ended.
        match switching.tell {
            Some(tell) => {
                let _ = tell.send(outcome);
            }
            None => {
                let _ = self.uplink.outcomes.send(outcome);
            }
        }
    }

    /// Whether the next attempt is made with the new files of a renewal.
    fn with_new(&self) -> bool {
        self.switching
            .as_ref()
            .is_some_and(|switching| !switching.with_old)
    }

    /// After an attempt with the old files that failed while the new ones
    /// wait: the next one is made with the new files again.
    fn new_next(&mut self) {
        if let Some(switching) = &mut self.switching {
            switching.with_old = false;
        }
    }

    /// Tries once to connect: with the new files of a renewal while that is
    /// the connection to make and they were not just tried, and with the
    /// files the device has otherwise.
    async fn attempt(&self) -> Result<Connection, Failure> {
        let files = if self.with_new() {
            Files::next(&self.state)
        } else {
            // A change of names that the last connection with new files
            // left unfinished is finished first: the key and the
            // certificate the device shows are a pair.
            renewal::mend(&self.state);
            Files::kept(&self.state)
        };
        match client_uri(&self.address) {
            Some(uri) => Connection::open(files, uri, self.did).await,
            None => Err(Failure::Unreachable(
                "invalid-address",
                self.address.clone(),
            )),
        }
    }

    /// Holds a connection that was made until it is lost, given up or to be
    /// replaced by one with new files, and returns the wait before the next
    /// attempt. A connection that was made with the new files of a renewal
    /// gives them the places of the old ones; one that was made with the
    /// old files after the broker gave the new ones no answer has the new
    /// ones removed.
    async fn connected(
        &mut self,
        connection: Connection,
        asked: &mut mpsc::UnboundedReceiver<Switch>,
    ) -> Duration {
        self.back_off.reset();
        self.look_at_seed = None;
        let switched = self.switching.take().map(|switching| {
            let outcome = if switching.with_old {
                // The broker is there, and admits what the device had: it
                // is the new files it cannot be reached with.
                renewal::give_up(&self.state);
                Switched::Unreachable
            } else {
                // The device is connected with the new files: now, and not
                // before, they take the places of the old ones.
                if let Err(reason) = renewal::promote(&self.state) {
                    // Finished before the next attempt to connect.
                    hostlink::log("error", "renewal-not-kept", json!({"reason": reason}));
                }
                Switched::Connected
            };
            (switching, outcome)
        });
        hostlink::log(
            "info",
            "connected",
            json!({"did": self.did, "broker": self.address}),
        );
        let given_up = self.uplink.open(&connection);
        if let Some((switching, outcome)) = switched {
            self.tell(switching, outcome);
        }
        let reason = loop {
            tokio::select! {
                () = connection.lost() => break Some("connection-lost"),
                () = given_up.notified() => break Some("not-listening"),
                Some(tell) = asked.recv() => {
                    self.take(tell);
                    if self.switching.is_some() {
                        break None;
                    }
                }
            }
        };
        self.uplink.close();
        connection.retire();
        match reason {
            Some(reason) => unreachable(&mut self.back_off, reason, ""),
            // Given up for the connection with the new files, which is made
            // at once.
            None => Duration::ZERO,
        }
    }

    /// Takes in an attempt that failed, and returns the wait before the
    /// next one; `None` when the broker refused the device and the seed
    /// holds another token than the one the device enrolled with.
    fn failed(&mut self, failure: Failure) -> Option<Duration> {
        let with_new = self.with_new();
        match failure {
            Failure::Refused(_) if with_new => {
                // The broker does not take the new certificate. The device
                // keeps what it had, and connects with it at once.
                renewal::give_up(&self.state);
                if let Some(switching) = self.switching.take() {
                    self.tell(switching, Switched::Refused);
                }
                Some(Duration::ZERO)
            }
            Failure::Refused(reason_code) => {
                self.new_next();
                let wait = self.back_off.wait();
                hostlink::log(
                    "warn",
                    "broker-refused",
                    json!({
                        "broker": self.address,
                        "reason_code": reason_code,
                        "retry_seconds": wait.as_secs(),
                    }),
                );
                if token_changed(self.options, &self.state) {
                    return None;
                }
                self.look_at_seed
                    .get_or_insert(Instant::now() + CHECK_AGAIN);
                Some(wait)
            }
            Failure::Unreachable(reason, detail) if with_new => {
                // No answer says nothing of the certificate, and it may be
                // the new files that keep the device from the broker, as CA
                // certificates do that its certificate is not under. The
                // files the device has are tried at once: a device is not
                // left without a connection that it could have.
                if let Some(switching) = &mut self.switching {
                    switching.with_old = true;
                }
                said_unreachable(reason, &detail, Duration::ZERO);
                Some(Duration::ZERO)
            }
            Failure::Unreachable(reason, detail) => {
                // Without an answer for the old files either, the broker is
                // not there: both are kept, and tried in turn.
                self.new_next();
                Some(unreachable(&mut self.back_off, reason, &detail))
            }
        }
    }

    /// Waits `wait` for the next attempt, and looks at the seed meanwhile
    /// whenever it is time to. Returns whether the device is still enrolled
    /// with the token of its seed.
    async fn wait(&mut self, wait: Duration) -> bool {
        let next_attempt = Instant::now() + wait;
        while let Some(look) = self.look_at_seed.filter(|look| *look <= next_attempt) {
            sleep_until(look).await;
            if token_changed(self.options, &self.state) {
                return false;
            }
            self.look_at_seed = Some(look + CHECK_AGAIN);
        }
        sleep_until(next_attempt).await;
        true
    }
}

/// Holds the connection of the enrolled device `did` to the broker the state
/// directory names. Returns when the broker has refused the device and the
/// seed holds another token than the one the device enrolled with: the
/// device has to enroll anew. A device that was told no broker says so and
/// connects to nothing; it returns when the seed holds another token as well.
///
/// While it holds a connection, `uplink` sends over it. When
/// [`Uplink::switch`] asks for it, the connection is given up and the next
/// one is made with the new files of a renewal: once it is up they take the
/// places of the old ones, and a broker that refuses them has them removed,
/// and the device connects with what it had, at once. That refusal says
/// nothing of the device's enrollment, so the seed is not looked at for it.
/// A broker that gives the new files no answer is tried with the old ones
/// at once. When it admits those, the new files are removed and whoever
/// asked is told [`Switched::Unreachable`]; when it gives them no answer
/// either, both are kept and tried in turn, with the waits of any broker
/// that cannot be reached.
///
/// New files that an agent before this one left whole are connected with in
/// the same way when this begins, and [`Uplink::taken_up`] tells what became
/// of that.
pub async fn hold(options: &Options, did: &str, uplink: &Uplink) {
    let state = State::new(&options.state_dir);
    let mut asked = uplink.asked.lock().await;
    // A request nobody took belongs to an enrollment that is over.
    while let Ok(tell) = asked.try_recv() {
        let _ = tell.send(Switched::GivenUp);
    }
    let taken_up = renewal::settle(&state, did).then_some(Switching {
        tell: None,
        with_old: false,
    });
    let Some(address) = state.read(BROKER) else {
        hostlink::log("warn", "broker-unknown", json!({"did": did}));
        loop {
            sleep(CHECK_AGAIN).await;
            if token_changed(options, &state) {
                return;
            }
        }
    };
    let mut holding = Holding {
        options,
        did,
        uplink,
        state,
        address,
        back_off: BackOff::new(options.retry_cap),
        look_at_seed: None,
        switching: taken_up,
    };
    loop {
        if let Ok(tell) = asked.try_recv() {
            holding.take(tell);
        }
        let wait = match holding.attempt().await {
            Ok(connection) => holding.connected(connection, &mut asked).await,
            Err(failure) => match holding.failed(failure) {
                Some(wait) => wait,
                None => return,
            },
        };
        // Until the next attempt, look at the seed whenever it is time to.
        if !holding.wait(wait).await {
            return;
        }
    }
}

/// Logs that the broker gave no answer, or that the connection to it was
/// lost, and returns the wait before the next attempt.
fn unreachable(back_off: &mut BackOff, reason: &str, detail: &str) -> Duration {
    let wait = back_off.wait();
    said_unreachable(reason, detail, wait);
    wait
}

/// Logs that the broker gave no answer, or that the connection to it was
/// lost, with the wait before the next attempt.
fn said_unreachable(reason: &str, detail: &str, wait: Duration) {
    let mut fields = json!({"reason": reason, "retry_seconds": wait.as_secs()});
    if !detail.is_empty() {
        fields["error"] = detail.into();
    }
    hostlink::log("warn", "broker-unreachable", fields);
}

/// Whether the seed holds a token other than the one the device enrolled
/// with. A seed that cannot be read holds no other token.
fn token_changed(options: &Options, state: &State) -> bool {
    let Ok(seed) = seed::read(&options.seed_dir) else {
        return false;
    };
    state.read(TOKEN_HASH).as_deref() != Some(sha256_hex(&seed.token).as_str())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names_the_broker_as_the_client_takes_it_and_only_with_tls() {
        assert_eq!(
            client_uri("tls://10.0.2.2:8883").as_deref(),
            Some("ssl://10.0.2.2:8883")
        );
        assert_eq!(
            client_uri("ssl://broker.example:443").as_deref(),
            Some("ssl://broker.example:443")
        );
        assert_eq!(
            client_uri("mqtts://broker:8883").as_deref(),
            Some("ssl://broker:8883")
        );
        assert_eq!(
            client_uri("tls://[fd00::2]:8883").as_deref(),
            Some("ssl://fd00::2:8883")
        );
        for bad in [
            "tcp://broker:1883",
            "mqtt://broker:1883",
            "broker:8883",
            "tls://",
            "tls://broker:8883/path",
            "",
        ] {
            assert_eq!(client_uri(bad), None, "{bad:?}");
        }
    }

    #[test]
    fn tells_a_refusal_from_a_broker_that_gave_no_answer() {
        assert_eq!(
            failure("Failed to connect to MQTT broker: Refused(135)"),
            Failure::Refused(135)
        );
        assert_eq!(
            failure("Failed to connect to MQTT broker: Refused(137)"),
            Failure::Refused(137)
        );
        for (said, cause) in [
            // The client's general failure without a reason code is its own:
            // no broker answered, as when the broker's name was not found.
            (
                "Failed to connect to MQTT broker: Failure",
                "Failure: the attempt failed on the device, before any broker answered",
            ),
            (
                "Failed to connect to MQTT broker: Refused(nothing)",
                "Refused(nothing)",
            ),
            (
                "Failed to connect to MQTT broker: TcpTlsConnectFailure",
                "TcpTlsConnectFailure",
            ),
            (
                "Failed to connect to MQTT broker: SocketError(-1)",
                "SocketError(-1)",
            ),
            (
                "Failed to connect to MQTT broker: TcpConnectTimeout",
                "TcpConnectTimeout",
            ),
            ("something else", "something else"),
        ] {
            assert_eq!(
                failure(said),
                Failure::Unreachable("connect", cause.to_string())
            );
        }
    }

    /// An approval may name no broker. The device then has nowhere to
    /// connect, and a new token in its seed is the one thing that changes
    /// that: it must be seen as a refused device sees it.
    #[tokio::test(start_paused = true)]
    async fn a_device_that_was_told_no_broker_looks_at_its_seed_every_10_s_for_a_new_token() {
        let dir = tempfile::tempdir().expect("a directory");
        let options = Options {
            socket: None,
            answer_limit: Duration::from_secs(5),
            ask_again: Duration::from_secs(10),
            poll_interval: Duration::from_secs(2),
            seed_dir: dir.path().join("seed"),
            state_dir: dir.path().join("state"),
            outcome_interval: Duration::from_secs(10),
            rejected_interval: Duration::from_secs(300),
            retry_cap: Duration::from_secs(300),
            inventory_interval: Duration::from_secs(60),
            reconcile_interval: Duration::from_secs(900),
            units_dir: dir.path().join("units"),
            health_timeout: Duration::from_secs(120),
            pull_retry: Duration::from_secs(5),
            renewal_limit: Duration::from_secs(60),
            metrics_dir: dir.path().join("archives"),
            metrics_look: Duration::from_secs(30),
            metrics_max_megabytes: 50,
            metrics_max_age: Duration::from_secs(86_400),
            metrics_min_free_megabytes: 20,
            runtime_dir: dir.path().join("run"),
        };
        std::fs::create_dir(&options.seed_dir).expect("the seed's directory");
        for (name, content) in [
            ("endpoint", "https://h"),
            ("ca.crt", "c"),
            ("token", "first"),
        ] {
            std::fs::write(options.seed_dir.join(name), content).expect("a file of the seed");
        }
        State::new(&options.state_dir)
            .write(TOKEN_HASH, &sha256_hex("first"))
            .expect("the token's hash");

        let uplink = Uplink::new();
        let held = hold(&options, "0123456789abcdef0123456789abcdef", &uplink);
        tokio::pin!(held);
        let with_its_token = tokio::time::timeout(Duration::from_secs(25), &mut held).await;
        assert!(
            with_its_token.is_err(),
            "ended with the token it enrolled with"
        );

        std::fs::write(options.seed_dir.join("token"), "second").expect("a new token");
        let began = Instant::now();
        tokio::time::timeout(Duration::from_secs(60), &mut held)
            .await
            .expect("the device does not see the new token");
        assert!(
            began.elapsed() <= CHECK_AGAIN,
            "saw the new token after {:?}",
            began.elapsed()
        );
    }
}
