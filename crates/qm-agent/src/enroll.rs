//! Enrolling: how a device joins the fleet by itself from its seed.
//!
//! With a seed and a device type, and without a certificate, the agent makes
//! a key, stores it, and sends the fleet service an enrollment request for
//! it with the seed's token. From then on it asks for the request's outcome,
//! signed with the key, until the request is approved, and stores what the
//! approval answers: the device's certificate, the CA certificates and the
//! broker's address.
//!
//! What the state directory holds counts for one token only, the one whose
//! SHA-256 `token.sha256` holds, which is written when the fleet service has
//! taken the request. An agent that starts with a key and that token's hash
//! asks for the outcome and sends no second request; with another token in
//! the seed, or a key without a hash, it discards what it holds and enrolls
//! anew with a new key.
//!
//! Every wait is one step of [`Enrollment::until_enrolled`]: the seed is
//! read again at each, so that a seed that appears, or changes, is seen at
//! the next.

use std::path::PathBuf;
use std::sync::Arc;
use std::time::Duration;

use hostlink::Status;
use serde_json::json;
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;
use tokio::time::{sleep_until, Instant};

use crate::fleet::{outcome_message, Answer, EnrollmentRequest, FleetService, Unreachable};
use crate::seed::{self, Missing, Seed};
use crate::state::{sha256_hex, Key, State, BROKER, CA, CERTIFICATE, KEY, TOKEN_HASH};
use crate::{host, Options};

/// The pause before a device that does not enroll looks again at what kept
/// it from enrolling: its seed, its device type, or the token that was
/// refused.
pub const CHECK_AGAIN: Duration = Duration::from_secs(10);

/// The first wait after the fleet service could not be reached; each later
/// one is twice the one before, up to the cap.
const FIRST_RETRY: Duration = Duration::from_secs(1);

/// What one step leaves to do.
enum Next {
    /// The state directory holds the device's certificate.
    Enrolled,
    /// Take the next step this long after this one began.
    After(Duration),
}

/// A device's way to its certificate.
pub struct Enrollment<'a> {
    options: &'a Options,
    socket: PathBuf,
    state: State,
    /// What the host agent last said of the device.
    status: Status,
    /// The fleet service of the seed last read, with the endpoint and the
    /// CA it was made for.
    fleet: Option<(String, String, Arc<FleetService>)>,
    /// Why the device did not enroll at the last step, as it was logged.
    not_enrolled: Option<(&'static str, Option<&'static str>)>,
    /// The hash of a token, and the key made for a request with it that the
    /// fleet service has not taken yet.
    unsent: Option<(String, Key)>,
    /// The hash of the token the fleet service refused.
    refused: Option<String>,
    /// The reason of the rejection that was logged last.
    rejected: Option<String>,
    /// The wait after the next failure to reach the fleet service.
    retry: Duration,
}

impl<'a> Enrollment<'a> {
    /// The enrollment of the device `status` describes, with the seed, the
    /// state directory and the waits of `options`; `socket` is where the
    /// host agent is asked again for a device type it did not know.
    pub fn new(options: &'a Options, socket: PathBuf, status: Status) -> Enrollment<'a> {
        Enrollment {
            options,
            socket,
            state: State::new(&options.state_dir),
            status,
            fleet: None,
            not_enrolled: None,
            unsent: None,
            refused: None,
            rejected: None,
            retry: FIRST_RETRY.min(options.retry_cap),
        }
    }

    /// Returns when the state directory holds the device's certificate for
    /// the seed's token: at once when it does already, and otherwise after
    /// however many requests and waits the enrollment takes.
    pub async fn until_enrolled(&mut self) {
        loop {
            let began = Instant::now();
            match self.step().await {
                Next::Enrolled => return,
                Next::After(wait) => sleep_until(began + wait).await,
            }
        }
    }

    /// One look at the seed and the state directory, and at most one
    /// request to the fleet service.
    async fn step(&mut self) -> Next {
        let seed = match seed::read(&self.options.seed_dir) {
            Ok(seed) => seed,
            Err(Missing::NoSeed) => return self.does_not_enroll("no-seed", None),
            Err(Missing::File(file)) => return self.does_not_enroll("incomplete-seed", Some(file)),
        };
        if self.status.device_type.is_none() && self.not_enrolled.is_some() {
            // The host agent reads the device type when it starts: one that
            // was started again since may know it now.
            if let Some(status) = host::status(&self.socket, self.options.answer_limit).await {
                self.status = status;
            }
        }
        let Some(device_type) = self.status.device_type.clone() else {
            // A guess would enroll the device under the wrong type.
            return self.does_not_enroll("device-type-unknown", None);
        };
        let fleet = match self.fleet_service(&seed) {
            Ok(fleet) => fleet,
            Err(file) => return self.does_not_enroll("incomplete-seed", Some(file)),
        };
        self.not_enrolled = None;

        let token_hash = sha256_hex(&seed.token);
        if self.refused.as_deref() == Some(token_hash.as_str()) {
            // Not before the seed holds another token.
            return Next::After(CHECK_AGAIN);
        }
        self.refused = None;

        if self.state.read(TOKEN_HASH).as_deref() == Some(token_hash.as_str()) {
            let stored = self.state.read(KEY).map(|pem| Key::from_pem(&pem));
            if let Some(Ok(key)) = stored {
                if self.state.holds(CERTIFICATE) {
                    return Next::Enrolled;
                }
                return self.ask_outcome(fleet, key).await;
            }
        }
        self.send_request(fleet, &seed.token, token_hash, &device_type)
            .await
    }

    /// Logs why the device does not enroll, once for as long as the reason
    /// stays, and looks again later.
    fn does_not_enroll(&mut self, reason: &'static str, file: Option<&'static str>) -> Next {
        if self.not_enrolled != Some((reason, file)) {
            let mut fields = json!({"reason": reason});
            if let Some(file) = file {
                fields["file"] = file.into();
            }
            hostlink::log("info", "not-enrolled", fields);
            self.not_enrolled = Some((reason, file));
        }
        Next::After(CHECK_AGAIN)
    }

    /// The fleet service of the seed: the one made before while the seed
    /// names the same endpoint and CA.
    fn fleet_service(&mut self, seed: &Seed) -> Result<Arc<FleetService>, &'static str> {
        if let Some((endpoint, ca, fleet)) = &self.fleet {
            if *endpoint == seed.endpoint && *ca == seed.ca {
                return Ok(Arc::clone(fleet));
            }
        }
        let fleet = Arc::new(FleetService::new(&seed.endpoint, &seed.ca)?);
        self.fleet = Some((seed.endpoint.clone(), seed.ca.clone(), Arc::clone(&fleet)));
        Ok(fleet)
    }

    /// Sends the enrollment request for a new key, which is stored before
    /// anything is sent. A request the fleet service could not be reached
    /// for is sent again with the same key.
    async fn send_request(
        &mut self,
        fleet: Arc<FleetService>,
        token: &str,
        token_hash: String,
        device_type: &str,
    ) -> Next {
        let did = self.status.did.clone();
        let made = match self.unsent.take() {
            Some((hash, key)) if hash == token_hash => Ok(key),
            _ => self.new_key(),
        };
        let request = made.and_then(|key| Ok((key.certificate_request(&did)?, key)));
        let (csr, key) = match request {
            Ok(request) => request,
            Err(reason) => {
                hostlink::log("error", "key-not-stored", json!({"reason": reason}));
                return Next::After(CHECK_AGAIN);
            }
        };
        self.unsent = Some((token_hash.clone(), key));

        let (token, device_type) = (token.to_string(), device_type.to_string());
        let architecture = self.status.architecture.clone();
        let sent = {
            let did = did.clone();
            blocking(move || {
                fleet.submit(&EnrollmentRequest {
                    token: &token,
                    did: &did,
                    device_type: &device_type,
                    architecture: &architecture,
                    csr: &csr,
                })
            })
            .await
        };
        let answer = match sent {
            Ok(answer) => answer,
            Err(unreachable) => {
                return self.unreachable(unreachable.reason(), unreachable.detail())
            }
        };
        match answer.status {
            202 => {
                if let Err(reason) = self.state.write(TOKEN_HASH, &token_hash) {
                    hostlink::log("error", "state-not-written", json!({"reason": reason}));
                }
                self.unsent = None;
                self.reached();
                hostlink::log("info", "enrollment-requested", json!({"did": did}));
                Next::After(self.options.outcome_interval)
            }
            // The fleet service holds as many pending requests as it takes:
            // an operator's decision makes room.
            429 => self.unreachable("status-429", ""),
            400..=499 => {
                // The token admits no request, or the request is one the
                // fleet service does not take: the same request again would
                // be answered the same.
                self.refused = Some(token_hash);
                self.reached();
                hostlink::log(
                    "error",
                    "enrollment-refused",
                    json!({
                        "status": answer.status,
                        "error_type": answer.error_type(),
                        "message": answer.message(),
                    }),
                );
                Next::After(CHECK_AGAIN)
            }
            status => self.unreachable(&format!("status-{status}"), ""),
        }
    }

    /// Discards what the state directory holds and stores a new key.
    fn new_key(&self) -> Result<Key, String> {
        self.state.discard();
        let key = Key::generate()?;
        self.state.write(KEY, &key.pem())?;
        Ok(key)
    }

    /// Asks for the outcome of the request that was sent with `key`.
    async fn ask_outcome(&mut self, fleet: Arc<FleetService>, key: Key) -> Next {
        let did = self.status.did.clone();
        let signed = timestamp().and_then(|timestamp| {
            let signature = key.sign(&outcome_message(&did, &timestamp))?;
            Ok((timestamp, signature))
        });
        let (timestamp, signature) = match signed {
            Ok(signed) => signed,
            Err(reason) => {
                hostlink::log("error", "request-not-signed", json!({"reason": reason}));
                return Next::After(CHECK_AGAIN);
            }
        };
        let asked = {
            let did = did.clone();
            blocking(move || fleet.outcome(&did, &timestamp, &signature)).await
        };
        let answer = match asked {
            Ok(answer) => answer,
            Err(unreachable) => {
                return self.unreachable(unreachable.reason(), unreachable.detail())
            }
        };
        if answer.status != 200 {
            return self.unreachable(&format!("status-{}", answer.status), "");
        }
        match answer.body["state"].as_str() {
            Some("Pending") => {
                self.reached();
                self.rejected = None;
                Next::After(self.options.outcome_interval)
            }
            Some("Rejected") => {
                self.reached();
                let reason = answer.body["reason"].as_str().unwrap_or_default();
                if self.rejected.as_deref() != Some(reason) {
                    hostlink::log("warn", "enrollment-rejected", json!({"reason": reason}));
                    self.rejected = Some(reason.to_string());
                }
                // An operator may reopen the request and approve it.
                Next::After(self.options.rejected_interval)
            }
            Some("Approved") => match self.store(&answer) {
                Ok(broker) => {
                    self.reached();
                    hostlink::log("info", "enrolled", json!({"did": did, "broker": broker}));
                    Next::Enrolled
                }
                Err(reason) => self.unreachable("invalid-answer", &reason),
            },
            _ => self.unreachable("invalid-answer", "the answer names no state"),
        }
    }

    /// Stores what an approval answers: the CA certificates and the broker's
    /// address, then the certificate, whose file says that the device is
    /// enrolled. Returns the broker's address, if the answer names one.
    fn store(&self, answer: &Answer) -> Result<Option<String>, String> {
        let pem = |field: &str| {
            answer.body[field]
                .as_str()
                .filter(|text| text.contains("-----BEGIN CERTIFICATE-----"))
                .ok_or(format!("the approved answer holds no {field}"))
        };
        let (certificate, ca) = (pem("certificate")?, pem("ca_certificates")?);
        let broker = answer.body["broker_url"]
            .as_str()
            .filter(|url| !url.is_empty());
        self.state.write(CA, ca)?;
        match broker {
            Some(url) => self.state.write(BROKER, url)?,
            None => self.state.remove(BROKER),
        }
        self.state.write(CERTIFICATE, certificate)?;
        Ok(broker.map(ToString::to_string))
    }

    /// The fleet service answered: the next failure waits the first wait
    /// again.
    fn reached(&mut self) {
        self.retry = FIRST_RETRY.min(self.options.retry_cap);
    }

    /// Logs that the fleet service gave no answer the device can use, and
    /// waits before the next attempt: twice as long after each failure, up
    /// to the cap.
    fn unreachable(&mut self, reason: &str, detail: &str) -> Next {
        let wait = self.retry;
        self.retry = (wait * 2).min(self.options.retry_cap);
        let mut fields = json!({"reason": reason, "retry_seconds": wait.as_secs()});
        if !detail.is_empty() {
            fields["error"] = detail.into();
        }
        hostlink::log("warn", "fleet-service-unreachable", fields);
        Next::After(wait)
    }
}

/// The time now as RFC 3339 in UTC, to the second.
fn timestamp() -> Result<String, String> {
    OffsetDateTime::now_utc()
        .replace_nanosecond(0)
        .map_err(|e| e.to_string())?
        .format(&Rfc3339)
        .map_err(|e| e.to_string())
}

/// Runs a request to the fleet service off the runtime's threads: the HTTPS
/// client blocks until the answer.
async fn blocking<T: Send + 'static>(
    request: impl FnOnce() -> Result<T, Unreachable> + Send + 'static,
) -> Result<T, Unreachable> {
    tokio::task::spawn_blocking(request)
        .await
        .unwrap_or_else(|err| Err(Unreachable::Connect(err.to_string())))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn the_time_of_a_request_is_utc_to_the_second() {
        let stamp = timestamp().expect("a time");
        assert_eq!(stamp.len(), "2026-12-12T10:00:00Z".len(), "{stamp}");
        assert!(
            stamp.ends_with('Z') && stamp.as_bytes()[10] == b'T',
            "{stamp}"
        );
    }
}
