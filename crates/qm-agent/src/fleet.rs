//! The fleet service as a device reaches it before it is enrolled: two
//! requests over HTTPS, to a server that is trusted by the seed's CA and by
//! nothing else.
//!
//! The client is ureq on rustls with ring. It is given no root certificate
//! but the seed's, reads no proxy from the environment, follows no redirect
//! and keeps no connection between two requests, so that the agent holds no
//! socket while it waits. rustls verifies the server's certificate before
//! any request is written: a server that does not verify is sent nothing.

use std::sync::Arc;
use std::time::Duration;

use serde_json::{json, Value};
use ureq::tls::{parse_pem, PemItem, RootCerts, TlsConfig, TlsProvider};
use ureq::Agent;

/// How long one request may take, from the connection to the answer's end.
const REQUEST_LIMIT: Duration = Duration::from_secs(30);

/// The largest answer that is read: a certificate with the CA certificates
/// is a few KiB.
const ANSWER_LIMIT: u64 = 1 << 20;

/// The fleet service at the seed's endpoint.
pub struct FleetService {
    endpoint: String,
    agent: Agent,
}

/// The fleet service's answer to a request.
#[derive(Debug)]
pub struct Answer {
    /// The HTTP status.
    pub status: u16,
    /// The body when it is JSON, else `Null`.
    pub body: Value,
}

impl Answer {
    /// The error type of a refusal, from the fleet service's error
    /// envelope.
    pub fn error_type(&self) -> Option<&str> {
        self.body["error"]["error_type"].as_str()
    }

    /// What a refusal says of itself.
    pub fn message(&self) -> Option<&str> {
        self.body["error"]["message"].as_str()
    }
}

/// Why a request got no answer.
#[derive(Debug)]
pub enum Unreachable {
    /// No connection, no TLS session or no whole answer.
    Connect(String),
    /// The server's certificate does not verify under the seed's CA.
    UntrustedCertificate(String),
}

impl Unreachable {
    /// The reason as the log names it.
    pub fn reason(&self) -> &'static str {
        match self {
            Unreachable::Connect(_) => "connect",
            Unreachable::UntrustedCertificate(_) => "untrusted-certificate",
        }
    }

    /// What the client said.
    pub fn detail(&self) -> &str {
        match self {
            Unreachable::Connect(detail) | Unreachable::UntrustedCertificate(detail) => detail,
        }
    }
}

/// What a device sends to ask for its enrollment.
pub struct EnrollmentRequest<'a> {
    pub token: &'a str,
    pub did: &'a str,
    pub device_type: &'a str,
    pub architecture: &'a str,
    /// The PKCS#10 certificate request for the device's key, as PEM.
    pub csr: &'a str,
}

impl FleetService {
    /// The fleet service at `endpoint`, trusted by the certificates of
    /// `ca`, which is PEM.
    ///
    /// # Errors
    ///
    /// The seed's file that cannot be used: `endpoint` when it is not an
    /// `https://` address, `ca.crt` when it holds no certificate.
    pub fn new(endpoint: &str, ca: &str) -> Result<FleetService, &'static str> {
        let host = endpoint.strip_prefix("https://").unwrap_or_default();
        if host.is_empty() || host.contains(['/', '?', '#', ' ']) {
            return Err("endpoint");
        }
        let roots: Vec<_> = parse_pem(ca.as_bytes())
            .filter_map(|item| match item {
                Ok(PemItem::Certificate(certificate)) => Some(certificate),
                _ => None,
            })
            .collect();
        if roots.is_empty() {
            return Err("ca.crt");
        }
        let tls = TlsConfig::builder()
            .provider(TlsProvider::Rustls)
            .root_certs(RootCerts::new_with_certs(&roots))
            .unversioned_rustls_crypto_provider(crypto())
            .build();
        let agent = Agent::config_builder()
            .tls_config(tls)
            .https_only(true)
            .proxy(None)
            .max_redirects(0)
            .max_redirects_will_error(false)
            .max_idle_connections(0)
            .http_status_as_error(false)
            .timeout_global(Some(REQUEST_LIMIT))
            .user_agent("qm-agent")
            .build()
            .new_agent();
        Ok(FleetService {
            endpoint: endpoint.to_string(),
            agent,
        })
    }

    /// Sends an enrollment request, `POST /enroll/requests`.
    ///
    /// # Errors
    ///
    /// [`Unreachable`] when there is no answer.
    pub fn submit(&self, request: &EnrollmentRequest) -> Result<Answer, Unreachable> {
        let body = json!({
            "token": request.token,
            "did": request.did,
            "device_type": request.device_type,
            "architecture": request.architecture,
            "csr": request.csr,
        });
        let sent = self
            .agent
            .post(format!("{}/enroll/requests", self.endpoint))
            .send_json(&body);
        answer(sent)
    }

    /// Asks for the outcome of the enrollment request of `did`,
    /// `GET /enroll/requests/<did>`, with the time of the request and the
    /// device's signature over it.
    ///
    /// # Errors
    ///
    /// [`Unreachable`] when there is no answer.
    pub fn outcome(
        &self,
        did: &str,
        timestamp: &str,
        signature: &str,
    ) -> Result<Answer, Unreachable> {
        let sent = self
            .agent
            .get(format!("{}/enroll/requests/{did}", self.endpoint))
            .header("X-Fleet-Timestamp", timestamp)
            .header("X-Fleet-Signature", signature)
            .call();
        answer(sent)
    }
}

/// The cryptography of the TLS sessions: ring, which Zenoh's TLS builds
/// already and which needs a C compiler and nothing else where the device
/// image is built.
///
/// rustls deprecates this provider since 0.23.48 because it has no
/// post-quantum key exchange, in favour of aws-lc-rs, a second cryptography
/// library that needs `CMake` to build. The sessions here are with the fleet
/// service's Go TLS proxy and stay on the classical key exchanges both
/// sides have.
#[allow(deprecated)]
fn crypto() -> Arc<rustls::crypto::CryptoProvider> {
    Arc::new(rustls::crypto::ring::default_provider())
}

/// What the device signs to ask for its outcome: the request's line, a line
/// feed and the time.
pub fn outcome_message(did: &str, timestamp: &str) -> String {
    format!("GET /enroll/requests/{did}\n{timestamp}")
}

/// Reads the status and the body of what ureq returned.
fn answer(
    sent: Result<ureq::http::Response<ureq::Body>, ureq::Error>,
) -> Result<Answer, Unreachable> {
    let mut response = sent.map_err(unreachable)?;
    let text = response
        .body_mut()
        .with_config()
        .limit(ANSWER_LIMIT)
        .read_to_string()
        .map_err(unreachable)?;
    Ok(Answer {
        status: response.status().as_u16(),
        body: serde_json::from_str(&text).unwrap_or(Value::Null),
    })
}

/// Tells a certificate that did not verify from every other failure. rustls
/// reports it as the handshake's I/O error, which ureq passes on as one.
fn unreachable(err: ureq::Error) -> Unreachable {
    let untrusted = match &err {
        ureq::Error::Rustls(tls) => invalid_certificate(tls),
        ureq::Error::Io(io) => io
            .get_ref()
            .and_then(|inner| inner.downcast_ref::<rustls::Error>())
            .is_some_and(invalid_certificate),
        _ => false,
    };
    if untrusted {
        Unreachable::UntrustedCertificate(err.to_string())
    } else {
        Unreachable::Connect(err.to_string())
    }
}

fn invalid_certificate(err: &rustls::Error) -> bool {
    matches!(err, rustls::Error::InvalidCertificate(_))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn takes_an_https_endpoint_and_a_ca_and_names_the_file_it_cannot_use() {
        // The certificate's content is checked by the TLS library when it
        // verifies a server, not here.
        let ca = "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n";
        assert!(FleetService::new("https://10.0.2.2:8443", ca).is_ok());
        assert!(FleetService::new("https://fleet.example", ca).is_ok());
        for endpoint in [
            "http://10.0.2.2:8080",
            "10.0.2.2:8443",
            "https://",
            "https://h/api",
            "",
        ] {
            assert_eq!(
                FleetService::new(endpoint, ca).err(),
                Some("endpoint"),
                "{endpoint:?}"
            );
        }
        for ca in ["", "not PEM", "-----BEGIN CERTIFICATE-----\n"] {
            assert_eq!(
                FleetService::new("https://h", ca).err(),
                Some("ca.crt"),
                "{ca:?}"
            );
        }
    }

    #[test]
    fn signs_the_request_line_and_the_time() {
        assert_eq!(
            outcome_message("abc", "2026-12-12T10:00:00Z"),
            "GET /enroll/requests/abc\n2026-12-12T10:00:00Z"
        );
    }

    #[test]
    fn reads_the_error_type_of_a_refusal() {
        let refusal = Answer {
            status: 401,
            body: json!({"error": {"code": 401, "message": "m", "error_type": "invalid-enrollment-token"}}),
        };
        assert_eq!(refusal.error_type(), Some("invalid-enrollment-token"));
        let other = Answer {
            status: 502,
            body: Value::Null,
        };
        assert_eq!(other.error_type(), None);
    }
}
