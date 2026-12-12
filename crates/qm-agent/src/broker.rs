//! The device's one connection to the fleet: to the MQTT broker whose
//! address the fleet service gave with the certificate.
//!
//! The connection is a uProtocol MQTT 5 transport in its off-vehicle mode,
//! with the DID as the device's authority and as its MQTT client id. The
//! agent shows the stored certificate with the stored key, and trusts the
//! broker by the stored CA certificates and by nothing else, and only when
//! its certificate names the address the agent connects to. Nothing is sent
//! and nothing is subscribed to here.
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

use std::path::Path;
use std::time::Duration;

use serde_json::json;
use tokio::runtime::{Builder, Runtime};
use tokio::time::{sleep, sleep_until, Instant};
use up_transport_mqtt5::{
    Mqtt5Transport, Mqtt5TransportOptions, MqttClientOptions, SslOptions, TransportMode,
};

use crate::enroll::CHECK_AGAIN;
use crate::reach::{self, BackOff};
use crate::seed;
use crate::state::{sha256_hex, State, BROKER, CA, CERTIFICATE, KEY, TOKEN_HASH};
use crate::Options;

/// The pause between two looks at whether the connection is still up.
const LOOK_AGAIN: Duration = Duration::from_millis(250);

/// How long a transport that is done is kept before it is freed: longer
/// than the 10 s the transport gives an attempt to connect.
const RETIRED: Duration = Duration::from_secs(30);

/// What the transport says before the client's own error when a connection
/// could not be made.
const CONNECT_FAILED: &str = "Failed to connect to MQTT broker: ";

/// The client's error for a connection the broker answered and refused.
///
/// The transport gives the client's error as text only, and the client has
/// no name for an MQTT 5 reason code in a CONNACK: every refusal, Not
/// authorized among them, is its general failure, while a broker that could
/// not be reached, a TLS session that could not be made and a time-out each
/// have a name of their own.
const REFUSED: &str = "Failure";

/// Why a connection could not be made.
#[derive(Debug, PartialEq, Eq)]
enum Failure {
    /// The broker answered, and refused the connection.
    Refused,
    /// The broker gave no answer: the reason as the log names it, and what
    /// the client said.
    Unreachable(&'static str, String),
}

/// A connection to the broker, or what an attempt at one left, with the
/// runtime everything of it runs on.
struct Connection {
    /// Ended first, and with it the tasks the transport started.
    _runtime: Own,
    transport: Mqtt5Transport,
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

impl Connection {
    /// Connects to the broker at `uri` as the device `did`, with the key
    /// and the certificates of `state_dir`.
    async fn open(state_dir: &Path, uri: String, did: &str) -> Result<Connection, Failure> {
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
                // agent subscribes to nothing.
                clean_start: true,
                ssl_options: Some(SslOptions {
                    ca_path: None,
                    // With a trust store the client loads no other
                    // certificate, the system's included.
                    trust_store_path: Some(state_dir.join(CA)),
                    key_store_path: Some(state_dir.join(CERTIFICATE)),
                    private_key_path: Some(state_dir.join(KEY)),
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
        let runtime = Own(Some(runtime));
        let (transport, connected) = match attempt.await {
            Ok(made) => made?,
            Err(err) => return Err(client(&err)),
        };
        let connection = Connection {
            _runtime: runtime,
            transport,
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
    /// connection was lost, and after an attempt that failed.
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
    /// whenever the other connects.
    fn retire(self) {
        let Connection {
            _runtime: runtime,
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
    if cause == REFUSED {
        Failure::Refused
    } else {
        Failure::Unreachable("connect", cause.to_string())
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

/// Holds the connection of the enrolled device `did` to the broker the state
/// directory names. Returns when the broker has refused the device and the
/// seed holds another token than the one the device enrolled with: the
/// device has to enroll anew. A device that was told no broker says so and
/// connects to nothing; it returns when the seed holds another token as well.
pub async fn hold(options: &Options, did: &str) {
    let state = State::new(&options.state_dir);
    let Some(address) = state.read(BROKER) else {
        hostlink::log("warn", "broker-unknown", json!({"did": did}));
        loop {
            sleep(CHECK_AGAIN).await;
            if token_changed(options, &state) {
                return;
            }
        }
    };
    let mut back_off = BackOff::new(options.retry_cap);
    // When the seed is looked at next, while the broker refuses the device.
    let mut look_at_seed: Option<Instant> = None;
    loop {
        let attempt = match client_uri(&address) {
            Some(uri) => Connection::open(&options.state_dir, uri, did).await,
            None => Err(Failure::Unreachable("invalid-address", address.clone())),
        };
        let wait = match attempt {
            Ok(connection) => {
                back_off.reset();
                look_at_seed = None;
                hostlink::log("info", "connected", json!({"did": did, "broker": address}));
                connection.lost().await;
                connection.retire();
                unreachable(&mut back_off, "connection-lost", "")
            }
            Err(Failure::Refused) => {
                let wait = back_off.wait();
                hostlink::log(
                    "warn",
                    "broker-refused",
                    json!({"broker": address, "retry_seconds": wait.as_secs()}),
                );
                if token_changed(options, &state) {
                    return;
                }
                look_at_seed.get_or_insert(Instant::now() + CHECK_AGAIN);
                wait
            }
            Err(Failure::Unreachable(reason, detail)) => {
                unreachable(&mut back_off, reason, &detail)
            }
        };
        // Until the next attempt, look at the seed whenever it is time to.
        let next_attempt = Instant::now() + wait;
        while let Some(look) = look_at_seed.filter(|look| *look <= next_attempt) {
            sleep_until(look).await;
            if token_changed(options, &state) {
                return;
            }
            look_at_seed = Some(look + CHECK_AGAIN);
        }
        sleep_until(next_attempt).await;
    }
}

/// Logs that the broker gave no answer, or that the connection to it was
/// lost, and returns the wait before the next attempt.
fn unreachable(back_off: &mut BackOff, reason: &str, detail: &str) -> Duration {
    let wait = back_off.wait();
    let mut fields = json!({"reason": reason, "retry_seconds": wait.as_secs()});
    if !detail.is_empty() {
        fields["error"] = detail.into();
    }
    hostlink::log("warn", "broker-unreachable", fields);
    wait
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
            failure("Failed to connect to MQTT broker: Failure"),
            Failure::Refused
        );
        for (said, cause) in [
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
            seed_dir: dir.path().join("seed"),
            state_dir: dir.path().join("state"),
            outcome_interval: Duration::from_secs(10),
            rejected_interval: Duration::from_secs(300),
            retry_cap: Duration::from_secs(300),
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

        let held = hold(&options, "0123456789abcdef0123456789abcdef");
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
