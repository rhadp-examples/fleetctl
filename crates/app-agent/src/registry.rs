//! The pull credential of the registry front: what the agent logs in with
//! when it pulls an image through the front, for itself with `podman` and
//! for the host agent, which stages the OS image.
//!
//! A fleet with a registry front names it in the desired state: the host
//! that stands before every image reference that goes through it
//! (`registry_host`), and where the device asks for its credential
//! (`registry_credential_url`). The agent asks with `POST
//! <registry_credential_url>/credential`, showing the device's certificate
//! of its state directory as the TLS client certificate and trusting the
//! CA certificates of that directory and no others. The front answers
//! `{"username", "password", "expires_at"}`, or refuses with 401 and
//! `{"error": <reason>}`.
//!
//! The credential is kept in memory alone, until an hour before it
//! expires or until an attempt made with it failed. Its password is
//! written nowhere but into the auth file of the one call it is for (see
//! [`auth_file`]), and is in no argument and no line of the log.

use std::fmt;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex, PoisonError};
use std::time::Duration;

use serde_json::{json, Value};
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;
use ureq::tls::{
    parse_pem, Certificate, ClientCert, PemItem, PrivateKey, RootCerts, TlsConfig, TlsProvider,
};
use ureq::Agent;

use crate::fleet;
use crate::state::{self, State};

/// How long the credential endpoint has to answer.
const REQUEST_LIMIT: Duration = Duration::from_secs(30);

/// The most of an answer that is read: one holds two short strings and a
/// time.
const ANSWER_LIMIT: u64 = 64 * 1024;

/// A credential with less than this left, in seconds, is not used any
/// more: a pull that begins with it may outlast it.
const LEAST_LEFT: i64 = 60 * 60;

/// The time, in seconds since 1970.
pub type Clock = Arc<dyn Fn() -> i64 + Send + Sync>;

/// The clock of the machine.
#[must_use]
pub fn system_clock() -> Clock {
    Arc::new(|| OffsetDateTime::now_utc().unix_timestamp())
}

/// The registry front a desired state names.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Front {
    /// The host that stands before the image references that go through
    /// the front, with its port when it has one.
    pub host: String,
    /// The front's credential endpoint, `https://host[:port]`.
    pub credential_url: String,
}

impl Front {
    /// The front of a desired state that names both its host and its
    /// credential endpoint; none of one that leaves either out.
    #[must_use]
    pub fn of(host: Option<&str>, credential_url: Option<&str>) -> Option<Front> {
        match (host, credential_url) {
            (Some(host), Some(url)) if !host.is_empty() && !url.is_empty() => Some(Front {
                host: host.into(),
                credential_url: url.into(),
            }),
            _ => None,
        }
    }

    /// Whether `image` is pulled through the front: its registry host, the
    /// part of the reference before the first `/`, is the front's.
    #[must_use]
    pub fn serves(&self, image: &str) -> bool {
        image
            .split_once('/')
            .is_some_and(|(host, _)| host == self.host)
    }
}

/// A pull credential.
#[derive(Clone, PartialEq, Eq)]
pub struct Credential {
    pub username: String,
    pub password: String,
    /// When it expires, in seconds since 1970.
    pub expires_at: i64,
}

impl From<Credential> for hostlink::Credential {
    /// The user name and the password of it: what logs in.
    fn from(credential: Credential) -> hostlink::Credential {
        hostlink::Credential {
            username: credential.username,
            password: credential.password,
        }
    }
}

impl fmt::Debug for Credential {
    /// Names the type and nothing a credential holds.
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Credential(..)")
    }
}

/// Why the agent has no credential.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Refusal {
    /// The front refused the device, with this reason: `not-enrolled`,
    /// `untrusted`, `expired` or `no-certificate`. Asking again changes
    /// nothing.
    Refused(String),
    /// The endpoint gave no answer to act on: it could not be reached, its
    /// certificate did not verify, it took too long, or it answered
    /// something that is neither a credential nor a refusal. A later try
    /// may find one.
    Unavailable,
}

impl Refusal {
    /// The reason an update fails with when the front refused the device,
    /// `registry-<reason>`; none when a later try may find a credential.
    #[must_use]
    pub fn failure(&self) -> Option<String> {
        match self {
            Refusal::Refused(reason) => Some(format!("registry-{reason}")),
            Refusal::Unavailable => None,
        }
    }
}

/// The credential the agent holds, and where it gets one. A copy shares
/// what is held.
#[derive(Clone)]
pub struct Credentials {
    state_dir: PathBuf,
    clock: Clock,
    kept: Arc<Mutex<Option<Kept>>>,
}

/// A credential with the endpoint that issued it.
struct Kept {
    url: String,
    credential: Credential,
}

impl fmt::Debug for Credentials {
    /// Names the type and nothing a credential holds.
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str("Credentials(..)")
    }
}

impl PartialEq for Credentials {
    /// Two are the same when they share what they hold.
    fn eq(&self, other: &Credentials) -> bool {
        Arc::ptr_eq(&self.kept, &other.kept)
    }
}

impl Eq for Credentials {}

impl Credentials {
    /// Credentials of the device whose certificate, key and CA
    /// certificates are in `state_dir`, on this clock. None is held yet.
    #[must_use]
    pub fn new(state_dir: &Path, clock: Clock) -> Credentials {
        Credentials {
            state_dir: state_dir.into(),
            clock,
            kept: Arc::new(Mutex::new(None)),
        }
    }

    /// The credential of the front whose credential endpoint is `url`: the
    /// one that is held while more than an hour of it is left, and else a
    /// new one, which is held from then on. Whoever asks meanwhile waits
    /// and is given the same.
    ///
    /// # Errors
    ///
    /// [`Refusal`]; nothing is held then.
    pub fn get(&self, url: &str) -> Result<Credential, Refusal> {
        let mut kept = self.kept.lock().unwrap_or_else(PoisonError::into_inner);
        if let Some(held) = kept.as_ref() {
            if held.url == url && held.credential.expires_at - (self.clock)() > LEAST_LEFT {
                return Ok(held.credential.clone());
            }
        }
        *kept = None;
        let credential = self.ask(url).inspect_err(|refusal| {
            let reason = match refusal {
                Refusal::Refused(reason) => reason.as_str(),
                Refusal::Unavailable => "unavailable",
            };
            hostlink::log(
                "warn",
                "registry-credential-not-given",
                json!({"url": url, "reason": reason}),
            );
        })?;
        *kept = Some(Kept {
            url: url.into(),
            credential: credential.clone(),
        });
        Ok(credential)
    }

    /// Forgets the credential that is held, so that the next
    /// [`Credentials::get`] asks for a new one.
    pub fn forget(&self) {
        *self.kept.lock().unwrap_or_else(PoisonError::into_inner) = None;
    }

    /// Asks the endpoint for a credential.
    fn ask(&self, url: &str) -> Result<Credential, Refusal> {
        let agent = self.agent().ok_or(Refusal::Unavailable)?;
        let mut response = agent
            .post(format!("{url}/credential"))
            .send_empty()
            .map_err(|_| Refusal::Unavailable)?;
        let status = response.status().as_u16();
        let text = response
            .body_mut()
            .with_config()
            .limit(ANSWER_LIMIT)
            .read_to_string()
            .map_err(|_| Refusal::Unavailable)?;
        let body: Value = serde_json::from_str(&text).unwrap_or(Value::Null);
        match status {
            200 => credential(&body).ok_or(Refusal::Unavailable),
            401 => match body["error"].as_str() {
                Some(reason) if !reason.is_empty() => Err(Refusal::Refused(reason.into())),
                _ => Err(Refusal::Unavailable),
            },
            _ => Err(Refusal::Unavailable),
        }
    }

    /// A client that shows the device's certificate and trusts the CA
    /// certificates the device holds, the next ones among them, and no
    /// others; none while the device holds no certificate, key or CA it
    /// can use. The files are read for each request: a renewal replaces
    /// them.
    fn agent(&self) -> Option<Agent> {
        let state = State::new(&self.state_dir);
        let certificate = Certificate::from_pem(state.read(state::CERTIFICATE)?.as_bytes()).ok()?;
        let key = PrivateKey::from_pem(state.read(state::KEY)?.as_bytes()).ok()?;
        let mut cas = state.read(state::CA)?;
        if let Some(next) = state.read(state::NEXT_CA) {
            cas.push('\n');
            cas.push_str(&next);
        }
        let roots: Vec<_> = parse_pem(cas.as_bytes())
            .filter_map(|item| match item {
                Ok(PemItem::Certificate(certificate)) => Some(certificate),
                _ => None,
            })
            .collect();
        if roots.is_empty() {
            return None;
        }
        let tls = TlsConfig::builder()
            .provider(TlsProvider::Rustls)
            .root_certs(RootCerts::new_with_certs(&roots))
            .client_cert(Some(ClientCert::new_with_certs(&[certificate], key)))
            .unversioned_rustls_crypto_provider(fleet::crypto())
            .build();
        Some(
            Agent::config_builder()
                .tls_config(tls)
                .https_only(true)
                .proxy(None)
                .max_redirects(0)
                .max_redirects_will_error(false)
                .max_idle_connections(0)
                .http_status_as_error(false)
                .timeout_global(Some(REQUEST_LIMIT))
                .user_agent("app-agent")
                .build()
                .new_agent(),
        )
    }
}

/// Reads a credential from the endpoint's answer: a user name and a
/// password that fit an auth file, and the time it expires at.
fn credential(body: &Value) -> Option<Credential> {
    let login = hostlink::Credential {
        username: body["username"].as_str()?.into(),
        password: body["password"].as_str()?.into(),
    };
    let expires = OffsetDateTime::parse(body["expires_at"].as_str()?, &Rfc3339).ok()?;
    login.fits().then(|| Credential {
        username: login.username,
        password: login.password,
        expires_at: expires.unix_timestamp(),
    })
}
