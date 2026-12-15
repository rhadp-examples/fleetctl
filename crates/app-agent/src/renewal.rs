//! The device's certificate, replaced before it runs out.
//!
//! Whenever a connection to the broker has its listener, and once an hour
//! after that, the agent looks at when the stored certificate expires (but
//! see below for the hour after a renewal). With
//! less than 30 days left, or when the fleet service tells the device to
//! renew, it makes a new ECDSA P-256 key and asks the fleet service's method
//! [`RENEWAL`] for a certificate for it, with `{"csr": <PEM>}`, a
//! certificate request that names the DID. The fleet service has
//! `--renewal-limit-seconds` to answer `{"certificate", "ca_certificates"}`.
//! A request the broker took is logged as `renewal-requested`.
//!
//! The fleet service tells a device to renew with a notification from its
//! resource [`RENEW`] that carries `{"renew": true}`. It arrives where
//! everything the fleet service sends arrives, at the one listener of
//! [`crate::desired`], which hands it on, as it hands on the answer to the
//! request. While a request waits for its answer, or for its next try,
//! being told again starts no other and shortens no wait.
//!
//! A certificate that is for the DID and for the new key is written, with
//! its key and the CA certificates of the answer, beside what the device
//! has, in [`NEXT_KEY`], [`NEXT_CERTIFICATE`] and [`NEXT_CA`]. The agent
//! then has the connection to the broker made anew with those three (see
//! [`crate::broker::Uplink::switch`]). Once that connection is up they take
//! the places of the old ones, and from then on the CA certificates of the
//! answer are the only ones the device trusts the broker by. A broker that
//! refuses the new certificate leaves the device with what it had: the new
//! files are removed, and the agent connects as before.
//!
//! Three files cannot change their names in one step. They change them in a
//! fixed order, and before every connection a change that had begun is
//! finished: see [`mend`]. So the key and the certificate the device
//! connects with are always a pair. An agent that starts with the three new
//! files whole, a key with a certificate for it and for the device, was
//! stopped before it connected with them: it connects with them now, as the
//! agent before it would have, and removes new files that are anything else
//! (see [`settle`]).
//!
//! A broker that gives the new files no answer, as it does when the CA
//! certificates of the answer do not verify its certificate, is tried with
//! the old ones next. When it admits those, the new files are of no use:
//! they are removed, and the device stays connected as before.
//!
//! A request that is not answered in time, or with an error, an answer that
//! holds no certificate for this device and this key, new files that could
//! not be written, a certificate the broker refuses and new files the
//! broker cannot be reached with are each logged as `renewal-failed`, and
//! the device asks again after 1 s, 2 s, 4 s and so on, up to
//! `--retry-cap-seconds`, with a new key each time. A renewal that worked is
//! logged as `certificate-renewed`.
//!
//! After a renewal the certificate is looked at next an hour later, not at
//! the next connection: a new certificate that is due already, because the
//! signer issues short ones or the device's clock is ahead, would otherwise
//! be replaced at the connection that was made with it, and so without end.
//! The fleet service's word to renew is followed at once all the same.
//!
//! A device whose certificate the broker refuses has no connection to ask
//! over: it is a device the broker refuses, and enrolls anew when its seed
//! holds a new token (see [`crate::broker`]).

use std::path::Path;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde::Deserialize;
use serde_json::json;
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;
use tokio::sync::{mpsc, watch};
use tokio::time::Instant;
use up_rust::UCode;
use x509_parser::pem::Pem;

use crate::broker::{Switched, Uplink};
use crate::desired::Unanswered;
use crate::inventory::{at, changed};
use crate::reach::BackOff;
use crate::state::{Key, State, CA, CERTIFICATE, KEY, NEXT_CA, NEXT_CERTIFICATE, NEXT_KEY};
use crate::Options;

/// The fleet service's method a device asks for a new certificate.
pub const RENEWAL: u16 = 3;

/// The fleet service's resource whose notification tells a device to renew.
pub const RENEW: u16 = 0x8002;

/// How long before its end a certificate is replaced.
const AHEAD: Duration = Duration::from_secs(30 * 24 * 60 * 60);

/// The pause between two looks at when the certificate expires, while the
/// connection stays.
const CHECK_EVERY: Duration = Duration::from_secs(60 * 60);

/// The time of now, in seconds since 1970.
pub(crate) type Clock = Arc<dyn Fn() -> i64 + Send + Sync>;

/// The waits of a renewal, and the clock a certificate's end is held
/// against.
#[derive(Clone)]
pub(crate) struct Config {
    /// How long the fleet service has to answer a request.
    pub limit: Duration,
    /// The longest wait before a renewal that failed is tried again.
    pub retry_cap: Duration,
    /// The pause between two looks at when the certificate expires.
    pub check_every: Duration,
    /// How long before its end a certificate is replaced.
    pub ahead: Duration,
    pub clock: Clock,
}

impl Config {
    /// The waits as the command line gives them, with the machine's clock.
    pub(crate) fn new(options: &Options) -> Config {
        Config {
            limit: options.renewal_limit,
            retry_cap: options.retry_cap,
            check_every: CHECK_EVERY,
            ahead: AHEAD,
            clock: Arc::new(|| OffsetDateTime::now_utc().unix_timestamp()),
        }
    }
}

/// The fleet service as a renewal asks it: over the agent's connection to
/// the broker, and in a test whatever stands in for it.
#[async_trait]
pub(crate) trait Fleet: Send + Sync {
    /// A number that changes whenever a connection has its listener: from
    /// then on an answer of the fleet service is heard.
    fn listening(&self) -> watch::Receiver<u64>;

    /// Asks for a certificate for the certificate request `csr`, and returns
    /// the status and the payload of the answer that arrives within `limit`.
    async fn request(&self, csr: &str, limit: Duration) -> Result<(UCode, Vec<u8>), Unanswered>;
}

/// The connection to the broker as a renewal has it made anew.
#[async_trait]
pub(crate) trait Link: Send + Sync {
    /// Has the connection made with the new key, certificate and CA
    /// certificates, and returns what became of it.
    async fn switch(&self) -> Switched;

    /// Returns what became of a connection with new files that nobody of
    /// this agent asked for: the ones an agent before it left whole, which
    /// are tried when the agent starts (see [`settle`]).
    async fn taken_up(&self) -> Switched;
}

/// What the fleet service issued: a certificate for the device and its new
/// key, and the CA certificates it trusts.
#[derive(Debug, PartialEq, Eq)]
pub(crate) struct Issued {
    /// The certificate as PEM.
    pub certificate: String,
    /// The CA certificates as PEM.
    pub cas: String,
    /// When the certificate expires, in seconds since 1970.
    pub not_after: i64,
}

/// The answer to a request for a certificate. An answer with a key that is
/// not here, or without one that is, is none.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct Answer {
    certificate: String,
    ca_certificates: String,
}

/// What the agent reads of a certificate.
struct Read {
    /// When it expires, in seconds since 1970.
    not_after: i64,
    /// Its common name, if it has one that is text.
    common_name: Option<String>,
    /// The public key it is for, as the certificate holds it.
    public_key: Vec<u8>,
}

/// Reads the certificates of `pem`, in their order.
///
/// # Errors
///
/// Why a part of the text is no certificate that can be read. A text
/// without a certificate is no error: it holds none.
fn certificates(pem: &str) -> Result<Vec<Read>, String> {
    let mut found = Vec::new();
    for block in Pem::iter_from_buffer(pem.as_bytes()) {
        let block = block.map_err(|err| err.to_string())?;
        if block.label != "CERTIFICATE" {
            return Err(format!("a PEM block {:?}", block.label));
        }
        let certificate = block.parse_x509().map_err(|err| err.to_string())?;
        let common_name = certificate
            .subject()
            .iter_common_name()
            .next()
            .and_then(|name| name.as_str().ok())
            .map(ToString::to_string);
        found.push(Read {
            not_after: certificate.validity().not_after.timestamp(),
            common_name,
            public_key: certificate.public_key().subject_public_key.data.to_vec(),
        });
    }
    Ok(found)
}

/// When the first certificate of `pem` expires, in seconds since 1970.
///
/// # Errors
///
/// Why the text holds no certificate that can be read.
pub(crate) fn expiry(pem: &str) -> Result<i64, String> {
    certificates(pem)?
        .first()
        .map(|certificate| certificate.not_after)
        .ok_or_else(|| "no certificate".to_string())
}

/// Whether a certificate that expires at `not_after` is to be replaced at
/// the time `now`: with less than `ahead` left of it.
pub(crate) fn due(not_after: i64, now: i64, ahead: Duration) -> bool {
    let ahead = i64::try_from(ahead.as_secs()).unwrap_or(i64::MAX);
    not_after.saturating_sub(now) < ahead
}

/// Reads the answer to a request for a certificate that was made with `key`
/// for the device `did`.
///
/// # Errors
///
/// `invalid-answer` for a payload that is not `{"certificate",
/// "ca_certificates"}` with PEM certificates in both, and
/// `wrong-certificate` for a certificate that is not for `did` and `key`.
pub(crate) fn issued(payload: &[u8], did: &str, key: &Key) -> Result<Issued, &'static str> {
    let answer: Answer = serde_json::from_slice(payload).map_err(|_| INVALID)?;
    let not_after = fits(&answer.certificate, &answer.ca_certificates, did, key)?;
    Ok(Issued {
        not_after,
        certificate: answer.certificate,
        cas: answer.ca_certificates,
    })
}

/// Why an answer is none: see [`issued`].
const INVALID: &str = "invalid-answer";

/// Whether `certificate` is one PEM certificate for the device `did` and
/// for `key`, and `cas` PEM certificates, at least one: when the certificate
/// expires, in seconds since 1970.
///
/// # Errors
///
/// `invalid-answer` for texts that are not that, and `wrong-certificate` for
/// a certificate that is not for `did` and `key`.
fn fits(certificate: &str, cas: &str, did: &str, key: &Key) -> Result<i64, &'static str> {
    let own = certificates(certificate).map_err(|_| INVALID)?;
    let [certificate] = own.as_slice() else {
        return Err(INVALID);
    };
    if certificates(cas).map_err(|_| INVALID)?.is_empty() {
        return Err(INVALID);
    }
    if certificate.common_name.as_deref() != Some(did) || certificate.public_key != key.public_key()
    {
        return Err("wrong-certificate");
    }
    Ok(certificate.not_after)
}

/// Writes the new key and what the fleet service issued for it beside what
/// the device has: the certificate last, with which the three are whole.
///
/// # Errors
///
/// The path of the file that could not be written, and why.
pub(crate) fn keep(state: &State, key: &Key, issued: &Issued) -> Result<(), String> {
    // What an earlier renewal left has nothing to do with this one.
    give_up(state);
    state.write(NEXT_KEY, &key.pem())?;
    state.write(NEXT_CA, &issued.cas)?;
    state.write(NEXT_CERTIFICATE, &issued.certificate)
}

/// Gives the new CA certificates, key and certificate the places of the old
/// ones, in that order: the device is connected with them.
///
/// # Errors
///
/// The path of the file that could not be renamed, and why. What was
/// renamed before it stays, and [`mend`] finishes the rest.
pub(crate) fn promote(state: &State) -> Result<(), String> {
    // The CA certificates first: while they are the only file with its new
    // name, the device has the pair it had and the pair it got, both whole.
    // Then the key: from there to the certificate's change of name the new
    // certificate, still under its own name, says which pair is meant.
    state.rename(NEXT_CA, CA)?;
    state.rename(NEXT_KEY, KEY)?;
    state.rename(NEXT_CERTIFICATE, CERTIFICATE)
}

/// Removes the new key, certificate and CA certificates: the device keeps
/// what it had.
pub(crate) fn give_up(state: &State) {
    // The certificate first: without it the others are leftovers.
    for name in [NEXT_CERTIFICATE, NEXT_KEY, NEXT_CA] {
        state.remove(name);
    }
}

/// Finishes a change of names that had begun: the new certificate is there
/// and the new CA certificates are not, which only [`promote`] leaves, after
/// a connection with them. From then on the key and the certificate are a
/// pair again. Anything else is left as it is.
pub(crate) fn mend(state: &State) {
    let begun = state.holds(NEXT_CERTIFICATE) && !state.holds(NEXT_CA);
    if !begun {
        return;
    }
    let finished = if state.holds(NEXT_KEY) {
        state.rename(NEXT_KEY, KEY)
    } else {
        Ok(())
    }
    .and_then(|()| state.rename(NEXT_CERTIFICATE, CERTIFICATE));
    if let Err(reason) = finished {
        hostlink::log("error", "renewal-not-kept", json!({"reason": reason}));
    }
}

/// Whether the state directory holds the new files of a renewal whole: a
/// key, a certificate for that key and the device `did`, and CA
/// certificates.
fn whole(state: &State, did: &str) -> bool {
    let (Some(key), Some(certificate), Some(cas)) = (
        state.read(NEXT_KEY),
        state.read(NEXT_CERTIFICATE),
        state.read(NEXT_CA),
    ) else {
        return false;
    };
    Key::from_pem(&key).is_ok_and(|key| fits(&certificate, &cas, did, &key).is_ok())
}

/// Brings the state directory of the device `did` to one key and one
/// certificate that are a pair, when an agent starts to hold its connection,
/// and says whether the new files of a renewal are there to connect with.
///
/// A change of names that had begun, and so followed a connection, is
/// finished ([`mend`]). New files that are whole are what an agent left that
/// was stopped between the answer to its request and the connection with
/// it: the fleet service has recorded that certificate as the device's, so
/// the connection is made with them now, as it would have been. New files
/// that are not whole, or not a key with its certificate for this device,
/// are removed.
pub(crate) fn settle(state: &State, did: &str) -> bool {
    mend(state);
    if whole(state, did) {
        return true;
    }
    give_up(state);
    false
}

/// What became of one try to renew the certificate.
enum Outcome {
    /// The device is connected with a certificate that expires at this
    /// time, in seconds since 1970.
    Renewed(i64),
    /// There was no connection to ask over.
    NotConnected,
    /// It did not work: why, as the log's `reason`, and what failed, where
    /// something said so, as its `error`.
    Failed(String, Option<String>),
}

impl Outcome {
    /// A try that did not work for `reason`.
    fn failed(reason: &str) -> Outcome {
        Outcome::Failed(reason.to_string(), None)
    }

    /// What became of a try whose connection with the new files ended as
    /// `switched`, for a certificate that expires at `not_after`.
    fn of(switched: Switched, not_after: i64) -> Outcome {
        match switched {
            Switched::Connected => Outcome::Renewed(not_after),
            Switched::Refused => Outcome::failed("broker-refused"),
            Switched::Unreachable => Outcome::failed("broker-unreachable-with-new"),
            Switched::GivenUp => Outcome::failed("connection-given-up"),
        }
    }
}

/// The renewal of one device's certificate.
struct Renewal<'a, F: Fleet, L: Link> {
    did: &'a str,
    state: State,
    config: &'a Config,
    fleet: &'a F,
    link: &'a L,
    /// Whether the stored certificate was said to be unreadable already.
    unreadable: bool,
}

impl<F: Fleet, L: Link> Renewal<'_, F, L> {
    /// Whether the stored certificate has less left than it is replaced
    /// ahead of its end. One that cannot be read is said so once, and is
    /// replaced only when the fleet service tells the device to.
    fn expiring(&mut self) -> bool {
        let stored = self.state.read(CERTIFICATE).unwrap_or_default();
        match expiry(&stored) {
            Ok(not_after) => {
                self.unreadable = false;
                due(not_after, (self.config.clock)(), self.config.ahead)
            }
            Err(reason) => {
                if !self.unreadable {
                    hostlink::log(
                        "warn",
                        "certificate-unreadable",
                        json!({"did": self.did, "reason": reason}),
                    );
                }
                self.unreadable = true;
                false
            }
        }
    }

    /// Asks once for a certificate for a new key, and connects with it.
    async fn renew(&self) -> Outcome {
        let failed = Outcome::failed;
        let made = Key::generate().and_then(|key| {
            let request = key.certificate_request(self.did)?;
            Ok((key, request))
        });
        let Ok((key, request)) = made else {
            return failed("no-key");
        };
        let payload = match self.fleet.request(&request, self.config.limit).await {
            Ok((UCode::OK, payload)) => payload,
            Ok((code, _)) => return failed(&format!("status-{code:?}")),
            Err(Unanswered::NotConnected) => return Outcome::NotConnected,
            Err(unanswered) => return failed(&unanswered.reason()),
        };
        let issued = match issued(&payload, self.did, &key) {
            Ok(issued) => issued,
            Err(reason) => return failed(reason),
        };
        if let Err(error) = keep(&self.state, &key, &issued) {
            give_up(&self.state);
            return Outcome::Failed("not-kept".into(), Some(error));
        }
        Outcome::of(self.link.switch().await, issued.not_after)
    }

    /// What became of the connection with the new files an agent before
    /// this one left, which ended as `switched`: the certificate the device
    /// is connected with then is the stored one.
    fn taken_up(&self, switched: Switched) -> Outcome {
        let stored = self.state.read(CERTIFICATE).unwrap_or_default();
        Outcome::of(switched, expiry(&stored).unwrap_or_default())
    }
}

/// What makes [`run`] go on.
enum Event {
    /// A moment at which a certificate may be asked for, and whether it is.
    Look(bool),
    /// The connection with the new files an agent before this one left
    /// ended so.
    TakenUp(Switched),
}

/// A time in seconds since 1970 as the log names it, in UTC.
fn named(time: i64) -> String {
    OffsetDateTime::from_unix_timestamp(time)
        .ok()
        .and_then(|time| time.format(&Rfc3339).ok())
        .unwrap_or_else(|| time.to_string())
}

/// Renews the certificate of the device `did` for as long as the agent
/// runs: asks `fleet` for a new one when a connection listens, and every
/// `config.check_every` after, while less than `config.ahead` is left of the
/// stored one, and whenever `told` says the fleet service asked for it; has
/// `link` connect with what it is answered; and asks again, with a back-off,
/// after whatever did not work. After a renewal the stored certificate is
/// looked at next `config.check_every` later, whatever connects meanwhile.
pub(crate) async fn run<F: Fleet, L: Link>(
    did: &str,
    state_dir: &Path,
    config: &Config,
    fleet: &F,
    link: &L,
    mut told: mpsc::UnboundedReceiver<()>,
) {
    let mut renewal = Renewal {
        did,
        state: State::new(state_dir),
        config,
        fleet,
        link,
        unreadable: false,
    };
    let mut listening = fleet.listening();
    let mut back_off = BackOff::new(config.retry_cap);
    // Whether a certificate is owed: the fleet service asked for one, or a
    // try failed, and none has come of it yet.
    let mut owed = false;
    // When a try that failed is made again; until then nothing else asks.
    let mut again: Option<Instant> = None;
    // When the certificate is looked at next: an hour after the last look
    // on a connection, and never before the first connection.
    let mut look: Option<Instant> = None;
    // Whether the certificate was renewed since it was last looked at: the
    // connections until the next hourly look do not look at it.
    let mut renewed = false;
    loop {
        let event = tokio::select! {
            () = changed(&mut listening) => {
                if renewed {
                    Event::Look(again.is_none() && owed)
                } else {
                    look = Some(Instant::now() + config.check_every);
                    Event::Look(again.is_none() && (owed || renewal.expiring()))
                }
            }
            Some(()) = told.recv() => {
                owed = true;
                Event::Look(again.is_none())
            }
            () = at(again) => Event::Look(true),
            () = at(look) => {
                renewed = false;
                look = Some(Instant::now() + config.check_every);
                Event::Look(again.is_none() && renewal.expiring())
            }
            switched = link.taken_up() => Event::TakenUp(switched),
        };
        let outcome = match event {
            Event::Look(false) => continue,
            Event::Look(true) => {
                again = None;
                renewal.renew().await
            }
            Event::TakenUp(switched) => renewal.taken_up(switched),
        };
        match outcome {
            Outcome::Renewed(not_after) => {
                owed = false;
                renewed = true;
                look = Some(Instant::now() + config.check_every);
                back_off.reset();
                hostlink::log(
                    "info",
                    "certificate-renewed",
                    json!({"did": did, "not_after": named(not_after)}),
                );
            }
            // The next connection that listens asks.
            Outcome::NotConnected => owed = true,
            Outcome::Failed(reason, error) => {
                owed = true;
                let wait = back_off.wait();
                let mut fields =
                    json!({"did": did, "reason": reason, "retry_seconds": wait.as_secs()});
                if let Some(error) = error {
                    fields["error"] = error.into();
                }
                hostlink::log("warn", "renewal-failed", fields);
                again = Some(Instant::now() + wait);
            }
        }
        // Told again while it asked: that request was this one.
        while told.try_recv().is_ok() {}
    }
}

#[async_trait]
impl Link for Uplink {
    async fn switch(&self) -> Switched {
        Uplink::switch(self).await
    }

    async fn taken_up(&self) -> Switched {
        Uplink::taken_up(self).await
    }
}

#[cfg(test)]
mod tests {
    use std::collections::VecDeque;
    use std::path::PathBuf;
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::sync::Mutex;

    use rcgen::{
        BasicConstraints, CertificateParams, CertificateSigningRequestParams, DistinguishedName,
        DnType, IsCa, Issuer, KeyPair, PKCS_ECDSA_P256_SHA256,
    };
    use tokio::time::{sleep, timeout};

    use super::*;

    /// The device of the tests.
    const DID: &str = "0123456789abcdef0123456789abcdef";

    const DAY: i64 = 24 * 60 * 60;

    /// The time of the machine, in seconds since 1970.
    fn now() -> i64 {
        OffsetDateTime::now_utc().unix_timestamp()
    }

    /// A CA of a test, and its certificate as PEM.
    fn ca() -> (Issuer<'static, KeyPair>, String) {
        let key = KeyPair::generate_for(&PKCS_ECDSA_P256_SHA256).expect("a key");
        let mut params = CertificateParams::default();
        params.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
        params.distinguished_name = DistinguishedName::new();
        params
            .distinguished_name
            .push(DnType::CommonName, "the tests' CA");
        let pem = params.self_signed(&key).expect("a CA certificate").pem();
        (Issuer::new(params, key), pem)
    }

    /// A certificate under `issuer` for the key of the certificate request
    /// `csr` that expires at `not_after`, with the common name of the
    /// request or with `named`.
    fn certificate_for(
        issuer: &Issuer<'static, KeyPair>,
        csr: &str,
        named: Option<&str>,
        not_after: i64,
    ) -> String {
        let mut request =
            CertificateSigningRequestParams::from_pem(csr).expect("a certificate request");
        request.params.not_after = OffsetDateTime::from_unix_timestamp(not_after).expect("a time");
        if let Some(name) = named {
            request.params.distinguished_name = DistinguishedName::new();
            request
                .params
                .distinguished_name
                .push(DnType::CommonName, name);
        }
        request.signed_by(issuer).expect("a certificate").pem()
    }

    /// The payload of an answer with `certificate` and `cas`.
    fn answer(certificate: &str, cas: &str) -> Vec<u8> {
        json!({"certificate": certificate, "ca_certificates": cas})
            .to_string()
            .into_bytes()
    }

    /// A state directory as an enrolled device has it, with a certificate
    /// that expires at `not_after`: what its key, certificate and CA
    /// certificates hold.
    fn enrolled(dir: &Path, not_after: i64) -> [String; 3] {
        let state = State::new(dir);
        let (issuer, cas) = ca();
        let key = Key::generate().expect("a key");
        let request = key.certificate_request(DID).expect("a request");
        let certificate = certificate_for(&issuer, &request, None, not_after);
        state.write(KEY, &key.pem()).expect("the key");
        state
            .write(CERTIFICATE, &certificate)
            .expect("the certificate");
        state.write(CA, &cas).expect("the CA certificates");
        held(dir)
    }

    /// What the key, the certificate and the CA certificates of `dir` hold.
    fn held(dir: &Path) -> [String; 3] {
        let state = State::new(dir);
        [KEY, CERTIFICATE, CA].map(|name| state.read(name).unwrap_or_default())
    }

    /// Which of the new files `dir` holds.
    fn next(dir: &Path) -> Vec<&'static str> {
        let state = State::new(dir);
        [NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA]
            .into_iter()
            .filter(|name| state.holds(name))
            .collect()
    }

    #[test]
    fn a_certificate_is_due_when_less_than_30_days_are_left_of_it() {
        let dir = tempfile::tempdir().expect("a directory");
        let at = now() + 20 * DAY;
        let [_, certificate, cas] = enrolled(dir.path(), at);
        assert_eq!(expiry(&certificate), Ok(at));
        // The first certificate of several is the device's.
        assert_eq!(expiry(&format!("{certificate}\n{cas}")), Ok(at));
        assert!(expiry("no certificate").is_err());
        assert!(expiry("").is_err());

        let now = at - 20 * DAY;
        assert!(due(at, now, AHEAD), "20 days left");
        assert!(due(at, at + 1, AHEAD), "expired");
        assert!(
            due(now + 30 * DAY - 1, now, AHEAD),
            "a second short of 30 days"
        );
        assert!(!due(now + 30 * DAY, now, AHEAD), "30 days left");
        assert!(!due(now + 40 * DAY, now, AHEAD), "40 days left");
    }

    #[test]
    fn takes_only_a_certificate_for_the_device_and_the_key_it_asked_with() {
        let (issuer, cas) = ca();
        let key = Key::generate().expect("a key");
        let request = key.certificate_request(DID).expect("a request");
        let at = now() + 365 * DAY;
        let certificate = certificate_for(&issuer, &request, None, at);

        assert_eq!(
            issued(&answer(&certificate, &cas), DID, &key),
            Ok(Issued {
                certificate: certificate.clone(),
                cas: cas.clone(),
                not_after: at,
            })
        );

        let other = Key::generate().expect("another key");
        let for_another_key = certificate_for(
            &issuer,
            &other.certificate_request(DID).expect("a request"),
            None,
            at,
        );
        let for_another_device = certificate_for(
            &issuer,
            &request,
            Some("fedcba9876543210fedcba9876543210"),
            at,
        );
        for wrong in [&for_another_key, &for_another_device] {
            assert_eq!(
                issued(&answer(wrong, &cas), DID, &key),
                Err("wrong-certificate")
            );
        }

        for invalid in [
            answer("no certificate", &cas),
            answer(&certificate, "no certificate"),
            answer(&certificate, ""),
            answer(&request, &cas),
            json!({"certificate": certificate}).to_string().into_bytes(),
            json!({"ca_certificates": cas}).to_string().into_bytes(),
            json!({"certificate": certificate, "ca_certificates": cas, "more": 1})
                .to_string()
                .into_bytes(),
            json!({"certificate": 1, "ca_certificates": cas})
                .to_string()
                .into_bytes(),
            b"{".to_vec(),
            Vec::new(),
        ] {
            assert_eq!(
                issued(&invalid, DID, &key),
                Err("invalid-answer"),
                "{}",
                String::from_utf8_lossy(&invalid)
            );
        }
    }

    /// A new key with what the fleet service would issue for it.
    fn renewal() -> (Key, Issued) {
        let (issuer, cas) = ca();
        let key = Key::generate().expect("a key");
        let request = key.certificate_request(DID).expect("a request");
        let not_after = now() + 365 * DAY;
        let certificate = certificate_for(&issuer, &request, None, not_after);
        let issued = Issued {
            certificate,
            cas,
            not_after,
        };
        (key, issued)
    }

    /// What the key, the certificate and the CA certificates hold once the
    /// device is connected with `key` and `issued`.
    fn renewed(key: &Key, issued: &Issued) -> [String; 3] {
        [&key.pem(), &issued.certificate, &issued.cas].map(|text| text.trim().to_string())
    }

    #[test]
    fn keeps_the_new_key_and_certificate_beside_the_old_until_it_is_connected_with_them() {
        let dir = tempfile::tempdir().expect("a directory");
        let state = State::new(dir.path());
        let old = enrolled(dir.path(), now() + 20 * DAY);

        let (key, issued) = renewal();
        keep(&state, &key, &issued).expect("kept");
        assert_eq!(held(dir.path()), old, "the old files changed");
        assert_eq!(
            next(dir.path()),
            [NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA],
            "the new files"
        );
        assert_eq!(
            [NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA].map(|name| state.read(name).unwrap_or_default()),
            renewed(&key, &issued)
        );

        // The broker refused them: the device has what it had.
        give_up(&state);
        assert_eq!(held(dir.path()), old);
        assert!(next(dir.path()).is_empty(), "{:?}", next(dir.path()));

        // The device is connected with them: they are what it has.
        keep(&state, &key, &issued).expect("kept");
        promote(&state).expect("promoted");
        assert_eq!(held(dir.path()), renewed(&key, &issued));
        assert!(next(dir.path()).is_empty(), "{:?}", next(dir.path()));
    }

    #[test]
    fn finishes_or_undoes_a_switch_that_was_interrupted_so_that_key_and_certificate_are_a_pair() {
        let (key, issued) = renewal();
        let new = renewed(&key, &issued);
        // Where the agent ended: the new files it had not written yet, how
        // many of them had the name of an old one, which they get only once
        // the device is connected with them, in the order they get it.
        let names = [(NEXT_CA, CA), (NEXT_KEY, KEY)];
        let cases: [(&str, &[&str], usize); 4] = [
            ("the key alone was written", &[NEXT_CA, NEXT_CERTIFICATE], 0),
            (
                "the certificate was not written yet",
                &[NEXT_CERTIFICATE],
                0,
            ),
            ("the CA certificates had their name", &[], 1),
            ("the key had its name", &[], 2),
        ];
        for (what, unwritten, renamed) in cases {
            let dir = tempfile::tempdir().expect("a directory");
            let state = State::new(dir.path());
            let old = enrolled(dir.path(), now() + 20 * DAY);
            keep(&state, &key, &issued).expect("kept");
            for name in unwritten {
                state.remove(name);
            }
            for (from, to) in &names[..renamed] {
                state.rename(from, to).expect("renamed");
            }
            let connected = renamed > 0;

            assert!(!settle(&state, DID), "{what}: new files to connect with");

            let want = if connected { &new } else { &old };
            assert_eq!(&held(dir.path()), want, "{what}");
            assert!(
                next(dir.path()).is_empty(),
                "{what}: {:?}",
                next(dir.path())
            );
        }

        // A directory with nothing of a switch stays as it is.
        let dir = tempfile::tempdir().expect("a directory");
        let old = enrolled(dir.path(), now() + 20 * DAY);
        assert!(!settle(&State::new(dir.path()), DID));
        assert_eq!(held(dir.path()), old);
    }

    /// A change of names may fail half way while the agent runs, and the
    /// agent goes on: what it connects with next must be a pair as well.
    #[test]
    fn finishes_a_change_of_names_that_had_begun_before_the_next_connection() {
        let (key, issued) = renewal();
        let names = [(NEXT_CA, CA), (NEXT_KEY, KEY)];
        for renamed in 1..=names.len() {
            let dir = tempfile::tempdir().expect("a directory");
            let state = State::new(dir.path());
            enrolled(dir.path(), now() + 20 * DAY);
            keep(&state, &key, &issued).expect("kept");
            for (from, to) in &names[..renamed] {
                state.rename(from, to).expect("renamed");
            }

            mend(&state);

            assert_eq!(
                held(dir.path()),
                renewed(&key, &issued),
                "{renamed} renamed"
            );
            assert!(next(dir.path()).is_empty(), "{:?}", next(dir.path()));
        }
    }

    /// The fleet service records a certificate when it issues it. An agent
    /// that is stopped after it wrote the answer and before it connected
    /// with it must not throw away what the fleet service takes for the
    /// device's certificate.
    #[test]
    fn keeps_new_files_that_are_whole_to_connect_with_them_and_removes_any_others() {
        let (key, issued) = renewal();
        let all = [NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA];

        // The connection was not made yet: it is made by who starts next.
        let dir = tempfile::tempdir().expect("a directory");
        let state = State::new(dir.path());
        let old = enrolled(dir.path(), now() + 20 * DAY);
        keep(&state, &key, &issued).expect("kept");
        assert!(settle(&state, DID), "whole new files were not kept");
        assert_eq!(held(dir.path()), old, "the old files changed");
        assert_eq!(next(dir.path()), all, "the new files");
        assert_eq!(
            all.map(|name| state.read(name).unwrap_or_default()),
            renewed(&key, &issued)
        );
        // Before a later connection they are left alone as well.
        mend(&state);
        assert_eq!(held(dir.path()), old, "the old files changed");
        assert_eq!(next(dir.path()), all, "the new files");

        // New files that are no key with its certificate for the device.
        let (other, for_other) = renewal();
        let wrong: [(&str, &str, String); 5] = [
            (
                "a certificate for another key",
                NEXT_CERTIFICATE,
                for_other.certificate.clone(),
            ),
            ("the key of another certificate", NEXT_KEY, other.pem()),
            ("a key that is none", NEXT_KEY, "no key".into()),
            ("CA certificates that are none", NEXT_CA, "no CA".into()),
            (
                "two certificates",
                NEXT_CERTIFICATE,
                format!("{}\n{}", issued.certificate, issued.certificate),
            ),
        ];
        for (what, name, content) in wrong {
            let dir = tempfile::tempdir().expect("a directory");
            let state = State::new(dir.path());
            let old = enrolled(dir.path(), now() + 20 * DAY);
            keep(&state, &key, &issued).expect("kept");
            state.write(name, &content).expect("written");
            assert!(!settle(&state, DID), "{what}: kept to connect with");
            assert_eq!(held(dir.path()), old, "{what}");
            assert!(
                next(dir.path()).is_empty(),
                "{what}: {:?}",
                next(dir.path())
            );
        }
        // Whole, and for another device.
        let dir = tempfile::tempdir().expect("a directory");
        let state = State::new(dir.path());
        enrolled(dir.path(), now() + 20 * DAY);
        keep(&state, &key, &issued).expect("kept");
        assert!(!settle(&state, "fedcba9876543210fedcba9876543210"));
        assert!(next(dir.path()).is_empty(), "{:?}", next(dir.path()));
    }

    /// What the fleet service does with a request for a certificate.
    enum Reply {
        /// Nothing, for as long as the device waits.
        Silence,
        /// It fails the request with a status.
        Status(UCode),
        /// It issues the certificate, for as long as it issues them.
        Certificate,
        /// It issues a certificate for another key.
        ForAnotherKey,
    }

    /// The fleet service as a test plays it: it notes when it is asked, and
    /// answers each request with the next of its replies, and with silence
    /// when it has none left.
    struct Played {
        listening: watch::Sender<u64>,
        connected: AtomicBool,
        replies: Mutex<VecDeque<Reply>>,
        asked: Mutex<Vec<Instant>>,
        issuer: Mutex<Issuer<'static, KeyPair>>,
        cas: String,
        clock: Clock,
        /// How long the certificates it issues run, in seconds: a year
        /// unless a test says otherwise.
        valid_for: i64,
    }

    impl Played {
        fn new(clock: &Clock, replies: impl IntoIterator<Item = Reply>) -> Played {
            let (issuer, cas) = ca();
            Played {
                listening: watch::Sender::new(0),
                connected: AtomicBool::new(true),
                replies: Mutex::new(replies.into_iter().collect()),
                asked: Mutex::new(Vec::new()),
                issuer: Mutex::new(issuer),
                cas,
                clock: clock.clone(),
                valid_for: 365 * DAY,
            }
        }

        /// The same, issuing certificates that run `seconds`.
        fn issuing_for(mut self, seconds: i64) -> Played {
            self.valid_for = seconds;
            self
        }

        /// A connection has its listener.
        fn listen(&self) {
            self.connected.store(true, Ordering::SeqCst);
            self.listening.send_modify(|count| *count += 1);
        }

        /// When the device asked, in seconds since `began`.
        fn asked(&self, began: Instant) -> Vec<u64> {
            let asked = self.asked.lock().expect("the requests");
            asked
                .iter()
                .map(|at| at.duration_since(began).as_secs())
                .collect()
        }
    }

    #[async_trait]
    impl Fleet for Played {
        fn listening(&self) -> watch::Receiver<u64> {
            self.listening.subscribe()
        }

        async fn request(
            &self,
            csr: &str,
            limit: Duration,
        ) -> Result<(UCode, Vec<u8>), Unanswered> {
            if !self.connected.load(Ordering::SeqCst) {
                return Err(Unanswered::NotConnected);
            }
            self.asked
                .lock()
                .expect("the requests")
                .push(Instant::now());
            let reply = self.replies.lock().expect("the replies").pop_front();
            let not_after = (self.clock)() + self.valid_for;
            let issue = |csr: &str| {
                let issuer = self.issuer.lock().expect("the CA");
                answer(&certificate_for(&issuer, csr, None, not_after), &self.cas)
            };
            match reply.unwrap_or(Reply::Silence) {
                Reply::Silence => {
                    sleep(limit).await;
                    Err(Unanswered::Unavailable("no-answer".into()))
                }
                Reply::Status(code) => Ok((code, br#"{"message":"signer-unavailable"}"#.to_vec())),
                Reply::Certificate => Ok((UCode::OK, issue(csr))),
                Reply::ForAnotherKey => {
                    let other = Key::generate().expect("another key");
                    let request = other.certificate_request(DID).expect("a request");
                    Ok((UCode::OK, issue(&request)))
                }
            }
        }
    }

    /// The connection as a test plays it: what the broker makes of each
    /// connection with new files, and what the state directory held when
    /// the device asked for it. It does with the files what the agent's
    /// connection does.
    struct Switches {
        dir: PathBuf,
        outcomes: Mutex<VecDeque<Switched>>,
        /// For each switch, the old files and the new ones the directory
        /// held.
        found: Mutex<Vec<([String; 3], Vec<&'static str>)>>,
        /// Where a test says what became of a connection with new files
        /// that an agent before this one left.
        left: tokio::sync::Mutex<mpsc::UnboundedReceiver<Switched>>,
        leave: mpsc::UnboundedSender<Switched>,
    }

    impl Switches {
        fn new(dir: &Path, outcomes: impl IntoIterator<Item = Switched>) -> Switches {
            let (leave, left) = mpsc::unbounded_channel();
            Switches {
                dir: dir.into(),
                outcomes: Mutex::new(outcomes.into_iter().collect()),
                found: Mutex::new(Vec::new()),
                left: tokio::sync::Mutex::new(left),
                leave,
            }
        }

        fn found(&self) -> Vec<([String; 3], Vec<&'static str>)> {
            self.found.lock().expect("the switches").clone()
        }
    }

    #[async_trait]
    impl Link for Switches {
        async fn switch(&self) -> Switched {
            self.found
                .lock()
                .expect("the switches")
                .push((held(&self.dir), next(&self.dir)));
            let outcome = self.outcomes.lock().expect("the outcomes").pop_front();
            let outcome = outcome.unwrap_or(Switched::Connected);
            let state = State::new(&self.dir);
            match outcome {
                Switched::Connected => promote(&state).expect("promoted"),
                Switched::Refused | Switched::Unreachable | Switched::GivenUp => give_up(&state),
            }
            outcome
        }

        async fn taken_up(&self) -> Switched {
            match self.left.lock().await.recv().await {
                Some(switched) => switched,
                None => std::future::pending().await,
            }
        }
    }

    /// A clock that begins at the machine's time and goes with the test's.
    fn clock() -> Clock {
        let (began, base) = (Instant::now(), now());
        Arc::new(move || base + i64::try_from(began.elapsed().as_secs()).expect("a time"))
    }

    /// The waits of the tests: 60 s for an answer, at most 4 s before the
    /// next try, and a look at the certificate every hour.
    fn config(clock: &Clock) -> Config {
        Config {
            limit: Duration::from_secs(60),
            retry_cap: Duration::from_secs(4),
            check_every: CHECK_EVERY,
            ahead: AHEAD,
            clock: clock.clone(),
        }
    }

    #[tokio::test(start_paused = true)]
    async fn asks_when_a_connection_listens_with_less_than_30_days_left_and_connects_with_the_answer(
    ) {
        let dir = tempfile::tempdir().expect("a directory");
        let old = enrolled(dir.path(), now() + 20 * DAY);
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Certificate]);
        let link = Switches::new(dir.path(), [Switched::Connected]);
        let (_tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let began = Instant::now();

        // Without a connection there is nobody to ask.
        let _ = timeout(Duration::from_secs(10), &mut running).await;
        assert_eq!(fleet.asked(began), [0u64; 0]);

        fleet.listen();
        let _ = timeout(Duration::from_secs(10), &mut running).await;
        assert_eq!(fleet.asked(began), [10], "when it asked");
        // The old files were there, whole, when it connected with the new.
        assert_eq!(
            link.found(),
            [(old.clone(), vec![NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA])]
        );
        let new = held(dir.path());
        assert!(
            new[0] != old[0] && new[1] != old[1],
            "the key or the certificate stayed"
        );
        assert_eq!(
            new[2],
            fleet.cas.trim(),
            "the CA certificates of the answer"
        );
        let key = Key::from_pem(&new[0]).expect("the new key");
        assert!(
            issued(&answer(&new[1], &new[2]), DID, &key).is_ok(),
            "the certificate is not for the stored key"
        );
        assert!(next(dir.path()).is_empty(), "{:?}", next(dir.path()));

        // The new one has a year: neither a connection nor the hours ask.
        fleet.listen();
        let _ = timeout(Duration::from_secs(3 * 3600), &mut running).await;
        assert_eq!(fleet.asked(began), [10], "asked again with a year left");
    }

    /// A signer may issue certificates that run less than the 30 days a
    /// device renews ahead of, and a device's clock may be ahead: the new
    /// certificate is then due the moment the device has it. The connection
    /// made with it must not be what asks for the next one, or the device
    /// renews without end.
    #[tokio::test(start_paused = true)]
    async fn after_a_renewal_the_expiry_is_looked_at_next_at_the_hour_and_not_at_a_connection() {
        let dir = tempfile::tempdir().expect("a directory");
        enrolled(dir.path(), now() + 20 * DAY);
        let clock = clock();
        let replies = std::iter::repeat_with(|| Reply::Certificate).take(8);
        let fleet = Played::new(&clock, replies).issuing_for(10 * DAY);
        let link = Switches::new(dir.path(), []);
        let (tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        fleet.listen();
        let _ = timeout(Duration::from_secs(1), &mut running).await;
        assert_eq!(fleet.asked(began), [0], "when it asked");
        // The connection it made with the new certificate, and two more.
        for _ in 0..3 {
            fleet.listen();
            let _ = timeout(Duration::from_secs(600), &mut running).await;
        }
        assert_eq!(
            fleet.asked(began),
            [0],
            "asked again at a connection, within the hour after a renewal"
        );

        // The hourly look finds 10 days left, and renews once more.
        let _ = timeout(Duration::from_secs(3600), &mut running).await;
        assert_eq!(fleet.asked(began), [0, 3600], "when it asked");

        // Told to renew, it renews at once, whenever it renewed last.
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_secs(1), &mut running).await;
        assert_eq!(fleet.asked(began).len(), 3, "requests");
    }

    #[tokio::test(start_paused = true)]
    async fn asks_for_no_certificate_with_30_days_or_more_left_until_an_hourly_look_finds_less() {
        let dir = tempfile::tempdir().expect("a directory");
        // 30 days and 90 min: less than 30 days at the second look.
        enrolled(dir.path(), now() + 30 * DAY + 90 * 60);
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Certificate]);
        let link = Switches::new(dir.path(), []);
        let (_tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        fleet.listen();
        let _ = timeout(Duration::from_secs(3600 + 1800), &mut running).await;
        assert_eq!(
            fleet.asked(began),
            [0u64; 0],
            "asked with 30 days or more left"
        );

        let _ = timeout(Duration::from_secs(3600), &mut running).await;
        assert_eq!(fleet.asked(began), [2 * 3600], "when it asked");
        assert_eq!(
            link.found().len(),
            1,
            "connections with the new certificate"
        );
    }

    #[tokio::test(start_paused = true)]
    async fn asks_at_once_when_it_is_told_to_and_starts_no_second_request_meanwhile() {
        let dir = tempfile::tempdir().expect("a directory");
        enrolled(dir.path(), now() + 365 * DAY);
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Silence, Reply::Silence, Reply::Certificate]);
        let link = Switches::new(dir.path(), []);
        let (tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        fleet.listen();
        let _ = timeout(Duration::from_secs(5), &mut running).await;
        assert_eq!(
            fleet.asked(began),
            [0u64; 0],
            "asked with a year left, untold"
        );

        // Told at 5 s. Told again while the request waits, at 15 s, and
        // while the device waits for its next try, at 65.5 s: the next
        // requests come when they would have, at 5 + 60 + 1 and, after
        // another 60 s without an answer, 2 s later.
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_secs(10), &mut running).await;
        assert_eq!(fleet.asked(began), [5]);
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_millis(50_500), &mut running).await;
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_secs(300), &mut running).await;
        assert_eq!(fleet.asked(began), [5, 66, 128], "when it asked");
        assert_eq!(
            link.found().len(),
            1,
            "connections with the new certificate"
        );

        // Told again once it is renewed, it asks again, at once.
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_secs(1), &mut running).await;
        assert_eq!(fleet.asked(began).len(), 4, "requests");
    }

    #[tokio::test(start_paused = true)]
    async fn asks_again_after_1_s_2_s_4_s_up_to_the_cap_and_from_1_s_again_after_a_renewal() {
        let dir = tempfile::tempdir().expect("a directory");
        let old = enrolled(dir.path(), now() + 20 * DAY);
        let clock = clock();
        let fleet = Played::new(
            &clock,
            [
                // Given up after 60 s each; an error is given up at once.
                Reply::Silence,
                Reply::Silence,
                Reply::Status(UCode::UNAVAILABLE),
                Reply::ForAnotherKey,
                Reply::Certificate,
                Reply::Certificate,
                // After the renewal, told to renew again.
                Reply::Status(UCode::INTERNAL),
                Reply::Certificate,
            ],
        );
        // The broker refuses the first certificate it is shown.
        let link = Switches::new(dir.path(), [Switched::Refused, Switched::Connected]);
        let (tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        fleet.listen();
        let _ = timeout(Duration::from_secs(600), &mut running).await;
        // 0; 60 + 1; 61 + 60 + 2; 123 + 4; 127 + 4, at the cap; 131 + 4.
        assert_eq!(
            fleet.asked(began),
            [0, 61, 123, 127, 131, 135],
            "when it asked"
        );
        // Through the certificate for another key, which it never connected
        // with, and the one the broker refused, it kept what it had.
        let found = link.found();
        assert_eq!(found.len(), 2, "connections with a new certificate");
        for (kept, new) in &found {
            assert_eq!(kept, &old, "the old files changed before a connection");
            assert_eq!(new, &[NEXT_KEY, NEXT_CERTIFICATE, NEXT_CA]);
        }
        assert!(held(dir.path()) != old, "the certificate was not renewed");
        assert!(next(dir.path()).is_empty(), "{:?}", next(dir.path()));

        // A renewal that worked is forgotten by the back-off.
        let again = Instant::now();
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_secs(600), &mut running).await;
        assert_eq!(
            fleet.asked(again)[6..],
            [0, 1],
            "when it asked after the renewal"
        );
    }

    #[tokio::test(start_paused = true)]
    async fn a_request_that_found_no_connection_is_made_when_the_next_one_listens() {
        let dir = tempfile::tempdir().expect("a directory");
        enrolled(dir.path(), now() + 365 * DAY);
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Certificate]);
        let link = Switches::new(dir.path(), []);
        let (tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        fleet.connected.store(false, Ordering::SeqCst);
        tell.send(()).expect("told");
        let _ = timeout(Duration::from_secs(30), &mut running).await;
        assert_eq!(fleet.asked(began), [0u64; 0]);

        fleet.listen();
        let _ = timeout(Duration::from_secs(30), &mut running).await;
        assert_eq!(fleet.asked(began), [30], "when it asked");
        assert_eq!(
            link.found().len(),
            1,
            "connections with the new certificate"
        );
    }

    #[tokio::test(start_paused = true)]
    async fn says_what_failed_when_the_new_files_cannot_be_written() {
        let dir = tempfile::tempdir().expect("a directory");
        let old = enrolled(dir.path(), now() + 20 * DAY);
        // Where the new key is to be written there is a directory, which no
        // file takes the name of.
        std::fs::create_dir_all(dir.path().join(NEXT_KEY).join("in the way")).expect("a directory");
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Certificate]);
        let link = Switches::new(dir.path(), []);
        let config = config(&clock);
        let renewal = Renewal {
            did: DID,
            state: State::new(dir.path()),
            config: &config,
            fleet: &fleet,
            link: &link,
            unreadable: false,
        };

        let Outcome::Failed(reason, error) = renewal.renew().await else {
            panic!("the renewal did not fail");
        };
        assert_eq!(reason, "not-kept");
        let error = error.expect("what failed");
        assert!(error.contains(NEXT_KEY), "{error}");
        assert_eq!(held(dir.path()), old, "the old files changed");
        assert!(link.found().is_empty(), "connected with new files");
    }

    #[tokio::test(start_paused = true)]
    async fn asks_again_when_the_broker_gave_the_new_files_no_answer_and_admits_the_old_ones() {
        let dir = tempfile::tempdir().expect("a directory");
        let old = enrolled(dir.path(), now() + 20 * DAY);
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Certificate, Reply::Certificate]);
        let link = Switches::new(dir.path(), [Switched::Unreachable, Switched::Connected]);
        let (_tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        fleet.listen();
        let _ = timeout(Duration::from_millis(500), &mut running).await;
        assert_eq!(fleet.asked(began), [0], "when it asked");
        assert_eq!(held(dir.path()), old, "the old files changed");
        // The connection it has again with the old files asks nothing by
        // itself: the next request comes with the back-off.
        fleet.listen();
        let _ = timeout(Duration::from_secs(10), &mut running).await;
        assert_eq!(fleet.asked(began), [0, 1], "when it asked");
        assert!(held(dir.path()) != old, "the certificate was not renewed");
    }

    #[tokio::test(start_paused = true)]
    async fn takes_a_connection_with_the_new_files_an_agent_before_it_left_for_a_renewal_of_its_own(
    ) {
        let dir = tempfile::tempdir().expect("a directory");
        // What the device is connected with expires in 10 days, as a new
        // certificate of a signer does that issues short ones.
        enrolled(dir.path(), now() + 10 * DAY);
        let clock = clock();
        let fleet = Played::new(&clock, [Reply::Certificate, Reply::Certificate]);
        let link = Switches::new(dir.path(), []);
        let (_tell, told) = mpsc::unbounded_channel();
        let config = config(&clock);
        let running = run(DID, dir.path(), &config, &fleet, &link, told);
        tokio::pin!(running);
        let _ = timeout(Duration::ZERO, &mut running).await;
        let began = Instant::now();

        // Connected with them: the certificate was renewed, and the
        // connection that was made with it asks for no other.
        link.leave.send(Switched::Connected).expect("told");
        let _ = timeout(Duration::ZERO, &mut running).await;
        fleet.listen();
        let _ = timeout(Duration::from_secs(1800), &mut running).await;
        assert_eq!(fleet.asked(began), [0u64; 0], "asked after a renewal");
        let _ = timeout(Duration::from_secs(1800), &mut running).await;
        assert_eq!(fleet.asked(began), [3600], "when it asked");

        // Refused, or not reached, with them: the renewal failed, and the
        // device asks again with its back-off.
        link.leave.send(Switched::Refused).expect("told");
        let again = Instant::now();
        let _ = timeout(Duration::from_secs(10), &mut running).await;
        assert_eq!(fleet.asked(again)[1..], [1], "when it asked");
    }
}
