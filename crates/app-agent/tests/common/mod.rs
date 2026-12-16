//! What the tests of the agent share: QM as one test of the app reconciler
//! has it, a state directory and a units directory with stand-ins for
//! `podman` and `systemctl` and a reconciler on them; the agent's loops on
//! a device, without its way into the fleet; and how the tests name
//! images, revisions, the stand-ins' calls and an app's update, and keep a
//! desired state.

// Each test program uses the part of this it needs.
#![allow(dead_code)]

use std::collections::VecDeque;
use std::io::{Read, Write};
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::sync::{Arc, Mutex};
use std::thread;
use std::time::Duration;

use app_agent::approval;
use app_agent::apps::{self, Config, Entry, Observer, Reconciler};
use app_agent::desired::DesiredState;
use app_agent::host::{self, Reading};
use app_agent::registry::{self, Credentials};
use app_agent::{features, inventory, metrics, os};
use rcgen::{
    BasicConstraints, CertificateParams, DistinguishedName, DnType, IsCa, Issuer, KeyPair,
    PKCS_ECDSA_P256_SHA256,
};
use rustls::pki_types::{CertificateDer, PrivateKeyDer, PrivatePkcs8KeyDer};
use serde_json::{json, Value};
use testkit::{Device, StandIns};
use tokio::sync::{oneshot, watch};
use tokio::task::JoinHandle;

/// The config file of the demo workload, as the app reads it.
pub const CONFIG_PATH: &str = "/etc/ticker/config.toml";

/// The app the tests of the agent's loops change.
pub const EXTRA: &str = "ticker-extra";

/// The version of the OS image the device has booted.
pub const BOOTED: &str = "2.0";

/// QM as one test has it: the agent's state directory, the units directory,
/// the stand-ins, and a reconciler on them.
pub struct Qm {
    pub dir: tempfile::TempDir,
    pub stand_ins: StandIns,
    pub config: Config,
    pub reconciler: Reconciler,
}

impl Qm {
    /// A QM without any app the agent brought, whose reconciler waits
    /// `pull_retry` before it pulls an image again.
    pub fn new(pull_retry: Duration) -> Qm {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(&dir.path().join("bin"));
        let mut config = Config::new(&dir.path().join("state"), &dir.path().join("units"));
        config.programs.podman = stand_ins.program("podman");
        config.programs.systemctl = stand_ins.program("systemctl");
        config.pull_retry = pull_retry;
        config.health_timeout = Duration::from_secs(2);
        std::fs::create_dir_all(&config.units_dir).expect("the units directory");
        Qm {
            dir,
            stand_ins,
            reconciler: Reconciler::new(config.clone()),
            config,
        }
    }

    /// A QM whose reconciler gives an activated revision `health_timeout`
    /// to be running and healthy.
    pub fn patient(health_timeout: Duration) -> Qm {
        Qm::configured(|config| config.health_timeout = health_timeout)
    }

    /// A QM whose failed pulls cost a test no time, with a reconciler on
    /// the config that `change` has changed.
    pub fn configured(change: impl FnOnce(&mut Config)) -> Qm {
        let mut qm = Qm::quick();
        change(&mut qm.config);
        qm.restart();
        qm
    }

    /// Has a new reconciler go on with the directories, as an agent that
    /// started again does.
    pub fn restart(&mut self) {
        self.reconciler = Reconciler::new(self.config.clone());
    }

    /// A QM whose failed pulls cost a test no time, on a device enrolled
    /// under `pki`: its reconciler asks for pull credentials with the
    /// device's certificate, and keeps its auth file in [`Qm::runtime_dir`].
    pub fn enrolled(pki: &Pki) -> Qm {
        let mut qm = Qm::quick();
        pki.enroll(&qm.config.state_dir);
        qm.config.credentials = Some(Credentials::new(
            &qm.config.state_dir,
            registry::system_clock(),
        ));
        qm.config.runtime_dir = qm.runtime_dir();
        qm.restart();
        qm
    }

    /// The directory the reconciler writes its auth file into.
    pub fn runtime_dir(&self) -> PathBuf {
        self.dir.path().join("run")
    }

    /// Has every `podman pull` from now on record what it was given to
    /// log in with, before the stand-in answers it: see [`Qm::logins`].
    pub fn record_logins(&mut self) {
        use std::os::unix::fs::PermissionsExt;
        let bin = self.dir.path().join("bin");
        let wrap = self.dir.path().join("wrap");
        std::fs::create_dir_all(&wrap).expect("a directory");
        let script = format!(
            r#"#!/bin/sh
bin='{bin}'
if [ "$1" = pull ]; then
    if [ -n "${{REGISTRY_AUTH_FILE+set}}" ]; then
        printf '%s\t%s\t%s\t%s\n' "$2" "$(ls -l "$REGISTRY_AUTH_FILE" | cut -c1-10)" \
            "$(ls -ld "$(dirname "$REGISTRY_AUTH_FILE")" | cut -c1-10)" \
            "$(cat "$REGISTRY_AUTH_FILE")" >>"$bin/.logins"
    else
        printf '%s\tunset\n' "$2" >>"$bin/.logins"
    fi
    left=$(cat "$bin/.failing" 2>/dev/null || echo 0)
    if [ "$left" -gt 0 ]; then
        echo $((left - 1)) >"$bin/.failing"
        printf 'podman %s\n' "$*" >>"$bin/.calls"
        exit 125
    fi
fi
exec "$bin/podman" "$@"
"#,
            bin = bin.display()
        );
        let podman = wrap.join("podman");
        std::fs::write(&podman, script).expect("the script");
        std::fs::set_permissions(&podman, std::fs::Permissions::from_mode(0o755))
            .expect("the script's mode");
        self.config.programs.podman = podman;
        self.restart();
    }

    /// Has the next `pulls` pulls fail, whatever the stand-in would
    /// answer. Only after [`Qm::record_logins`].
    pub fn fail_pulls(&self, pulls: u32) {
        std::fs::write(self.dir.path().join("bin/.failing"), pulls.to_string()).expect("the count");
    }

    /// What each pull since [`Qm::record_logins`] was given to log in
    /// with, in order.
    pub fn logins(&self) -> Vec<Login> {
        std::fs::read_to_string(self.dir.path().join("bin/.logins"))
            .unwrap_or_default()
            .lines()
            .map(|line| {
                let fields: Vec<&str> = line.split('\t').collect();
                Login {
                    image: fields[0].into(),
                    auth: (fields[1] != "unset").then(|| AuthFile {
                        mode: fields[1].into(),
                        dir_mode: fields[2].into(),
                        content: serde_json::from_str(fields[3]).expect("an auth file"),
                    }),
                }
            })
            .collect()
    }

    /// Every file under the agent's state directory with its content.
    pub fn state_files(&self) -> Vec<(PathBuf, Vec<u8>)> {
        files_under(&self.config.state_dir)
    }

    /// A QM whose failed pulls cost a test no time.
    pub fn quick() -> Qm {
        Qm::new(Duration::from_millis(20))
    }

    /// Reconciles on a device that has booted [`BOOTED`].
    pub fn reconcile(&mut self, desired: &DesiredState) -> Vec<Entry> {
        self.reconciler
            .reconcile(desired, Some(BOOTED), &|| approval::Device::Unavailable)
    }

    /// Reconciles, and runs `check` while the stand-ins answer the first
    /// call that begins with `call`, which this gives a delay for it.
    pub fn reconcile_and_check_during(
        &mut self,
        desired: &DesiredState,
        call: &str,
        check: impl FnOnce(&StandIns),
    ) -> Vec<Entry> {
        self.reconcile_and_check_during_the(1, desired, call, check)
    }

    /// Reconciles, and runs `check` while the stand-ins answer call number
    /// `nth` of those that begin with `call`, which this gives a delay for
    /// it.
    pub fn reconcile_and_check_during_the(
        &mut self,
        nth: usize,
        desired: &DesiredState,
        call: &str,
        check: impl FnOnce(&StandIns),
    ) -> Vec<Entry> {
        self.stand_ins
            .answer_after(call, Duration::from_millis(500), 0, "");
        let stand_ins = self.stand_ins.clone();
        let reconciler = &mut self.reconciler;
        thread::scope(|scope| {
            let run = scope.spawn(move || {
                reconciler.reconcile(desired, Some(BOOTED), &|| approval::Device::Unavailable)
            });
            loop {
                let made = calls_of(&stand_ins, call).len();
                if made >= nth {
                    check(&stand_ins);
                    break;
                }
                assert!(
                    !run.is_finished(),
                    "the reconcile ended with {made} of {nth} {call:?}"
                );
                thread::sleep(Duration::from_millis(5));
            }
            run.join().expect("the reconcile")
        })
    }

    /// The unit of the app `name` in the units directory.
    pub fn unit(&self, name: &str) -> PathBuf {
        self.dir.path().join(format!("units/{name}.container"))
    }

    /// The drop-in the agent writes for the unit of the app `name`.
    pub fn drop_in(&self, name: &str) -> PathBuf {
        self.dir
            .path()
            .join(format!("units/{name}.container.d/10-fleet.conf"))
    }

    /// Where the app `name` is shown its config file `path` from.
    pub fn config_file(&self, name: &str, path: &str) -> PathBuf {
        self.dir.path().join(format!(
            "state/apps/{name}/config/{}",
            path.trim_start_matches('/')
        ))
    }

    /// The content of each kept revision's file `path` of the app `name`,
    /// sorted.
    pub fn kept_configs(&self, name: &str, path: &str) -> Vec<String> {
        let revisions = self.dir.path().join(format!("state/apps/{name}/revisions"));
        let mut kept: Vec<String> = std::fs::read_dir(&revisions)
            .unwrap_or_else(|err| panic!("{}: {err}", revisions.display()))
            .map(|revision| {
                let file = revision
                    .expect("an entry")
                    .path()
                    .join(path.trim_start_matches('/'));
                read(&file)
            })
            .collect();
        kept.sort();
        kept
    }

    /// The directory the agent keeps what it knows of the app `name` in.
    pub fn app_dir(&self, name: &str) -> PathBuf {
        self.dir.path().join(format!("state/apps/{name}"))
    }

    /// The calls of the stand-ins so far that begin with `call`.
    pub fn calls(&self, call: &str) -> Vec<String> {
        calls_of(&self.stand_ins, call)
    }

    /// The calls so far that change what runs: those of `systemctl` that
    /// ask nothing, and a signal `podman` sends a container.
    pub fn changes(&self) -> Vec<String> {
        self.stand_ins
            .calls()
            .into_iter()
            .filter(|made| {
                made.starts_with("podman kill ")
                    || made.starts_with("systemctl ") && !made.contains(" is-active ")
            })
            .collect()
    }
}

/// What one `podman pull` was given to log in with.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Login {
    pub image: String,
    /// The file `REGISTRY_AUTH_FILE` named; none when it was not set.
    pub auth: Option<AuthFile>,
}

/// An auth file as a pull found it.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct AuthFile {
    /// The file's mode as `ls -l` prints it, and its directory's.
    pub mode: String,
    pub dir_mode: String,
    pub content: Value,
}

/// The auth file that logs in at `host` as `username` with `password`.
pub fn auth_for(host: &str, username: &str, password: &str) -> Value {
    use base64::Engine;
    let auth = base64::engine::general_purpose::STANDARD.encode(format!("{username}:{password}"));
    json!({"auths": {host: {"auth": auth}}})
}

/// Every file under `dir`, however deep, with its content.
pub fn files_under(dir: &Path) -> Vec<(PathBuf, Vec<u8>)> {
    fn walk(dir: &Path, found: &mut Vec<(PathBuf, Vec<u8>)>) {
        for entry in std::fs::read_dir(dir).expect("a directory") {
            let path = entry.expect("an entry").path();
            if path.is_dir() {
                walk(&path, found);
            } else {
                let content = std::fs::read(&path).expect("a file");
                found.push((path, content));
            }
        }
    }
    let mut found = Vec::new();
    walk(dir, &mut found);
    found
}

/// The device the tests enroll.
pub const DID: &str = "0123456789abcdef0123456789abcdef";

/// The registry front's host in the tests' desired states. Nothing is
/// pulled there: the stand-in for `podman` answers.
pub const FRONT: &str = "reg.example.com";

/// A CA as the fleet has one, which issues the certificate of a device and
/// that of a credential endpoint.
pub struct Pki {
    issuer: Issuer<'static, KeyPair>,
    pub ca_pem: String,
}

impl Pki {
    pub fn new() -> Pki {
        let key = KeyPair::generate_for(&PKCS_ECDSA_P256_SHA256).expect("a key");
        let mut params = CertificateParams::default();
        params.is_ca = IsCa::Ca(BasicConstraints::Unconstrained);
        params.distinguished_name = DistinguishedName::new();
        params
            .distinguished_name
            .push(DnType::CommonName, "the tests' CA");
        let ca_pem = params.self_signed(&key).expect("a CA certificate").pem();
        Pki {
            issuer: Issuer::new(params, key),
            ca_pem,
        }
    }

    /// A key and a certificate under the CA with this common name, for
    /// these names or addresses.
    fn issue(&self, common_name: &str, names: &[&str]) -> (KeyPair, rcgen::Certificate) {
        let key = KeyPair::generate_for(&PKCS_ECDSA_P256_SHA256).expect("a key");
        let names: Vec<String> = names.iter().map(ToString::to_string).collect();
        let mut params = CertificateParams::new(names).expect("names");
        params.distinguished_name = DistinguishedName::new();
        params
            .distinguished_name
            .push(DnType::CommonName, common_name);
        let certificate = params.signed_by(&key, &self.issuer).expect("a certificate");
        (key, certificate)
    }

    /// Writes what an enrolled device keeps into `state_dir`: the
    /// certificate of [`DID`], its key and the CA.
    pub fn enroll(&self, state_dir: &Path) {
        let (key, certificate) = self.issue(DID, &[]);
        std::fs::create_dir_all(state_dir).expect("the state directory");
        std::fs::write(state_dir.join("device.crt"), certificate.pem()).expect("device.crt");
        std::fs::write(state_dir.join("device.key"), key.serialize_pem()).expect("device.key");
        std::fs::write(state_dir.join("ca.crt"), &self.ca_pem).expect("ca.crt");
    }
}

/// What a credential endpoint was asked.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Asked {
    /// The request's first line, as `POST /credential`.
    pub request: String,
    /// The common name of the certificate the client showed, if it showed
    /// one.
    pub client: Option<String>,
}

/// A credential endpoint as the registry front has one: it asks for a
/// client certificate, records who asked what, and answers as the test
/// sets it.
pub struct CredentialServer {
    /// Where it is reached, `https://127.0.0.1:<port>`.
    pub url: String,
    asked: Arc<Mutex<Vec<Asked>>>,
    answers: Arc<Mutex<Answers>>,
}

struct Answers {
    /// The answers of the next requests, in order.
    next: VecDeque<(u16, String)>,
    /// The answer of every request after them.
    then: (u16, String),
}

/// The answer of a credential endpoint that issues `password` to [`DID`]
/// until `expires_at`, in seconds since 1970.
pub fn issued(password: &str, expires_at: i64) -> Value {
    let expires = time::OffsetDateTime::from_unix_timestamp(expires_at)
        .expect("a time")
        .format(&time::format_description::well_known::Rfc3339)
        .expect("a time as text");
    json!({"username": DID, "password": password, "expires_at": expires})
}

/// The time of the machine, in seconds since 1970.
pub fn now() -> i64 {
    time::OffsetDateTime::now_utc().unix_timestamp()
}

impl CredentialServer {
    /// A credential endpoint with a certificate of `pki` for 127.0.0.1,
    /// which trusts client certificates of `pki`. It issues the password
    /// `issued` for a day until it is told to answer otherwise.
    pub fn start(pki: &Pki) -> CredentialServer {
        CredentialServer::start_trusting(pki, pki)
    }

    /// As [`CredentialServer::start`], with a certificate of `pki` and
    /// trust in the client certificates of `clients`.
    pub fn start_trusting(pki: &Pki, clients: &Pki) -> CredentialServer {
        let (key, certificate) = pki.issue("the credential endpoint", &["127.0.0.1"]);
        // ring, as the agent's own TLS sessions use it.
        #[allow(deprecated)]
        let provider = Arc::new(rustls::crypto::ring::default_provider());
        let mut roots = rustls::RootCertStore::empty();
        let ca = rustls::pki_types::pem::PemObject::from_pem_slice(clients.ca_pem.as_bytes());
        let ca: CertificateDer<'static> = ca.expect("the CA");
        roots.add(ca).expect("a root");
        let verifier = rustls::server::WebPkiClientVerifier::builder_with_provider(
            Arc::new(roots),
            provider.clone(),
        )
        .allow_unauthenticated()
        .build()
        .expect("a verifier");
        let config = rustls::ServerConfig::builder_with_provider(provider)
            .with_safe_default_protocol_versions()
            .expect("the protocol versions")
            .with_client_cert_verifier(verifier)
            .with_single_cert(
                vec![certificate.der().clone()],
                PrivateKeyDer::Pkcs8(PrivatePkcs8KeyDer::from(key.serialize_der())),
            )
            .expect("a server's config");
        let config = Arc::new(config);

        let listener = TcpListener::bind("127.0.0.1:0").expect("a port");
        let url = format!("https://{}", listener.local_addr().expect("an address"));
        let asked = Arc::new(Mutex::new(Vec::new()));
        let answers = Arc::new(Mutex::new(Answers {
            next: VecDeque::new(),
            then: (200, issued("issued", now() + 24 * 60 * 60).to_string()),
        }));
        let (heard, answering) = (asked.clone(), answers.clone());
        thread::spawn(move || {
            for stream in listener.incoming() {
                let Ok(stream) = stream else { continue };
                // A client that gives up, as one that does not trust the
                // certificate, ends its connection and nothing else.
                let _ = serve(stream, &config, &heard, &answering);
            }
        });
        CredentialServer {
            url,
            asked,
            answers,
        }
    }

    /// Answers every request from now on with this status and body, after
    /// those of [`CredentialServer::answer_next`].
    pub fn answer(&self, status: u16, body: &Value) {
        self.answers.lock().expect("the answers").then = (status, body.to_string());
    }

    /// Answers the next request that has no answer yet with this status
    /// and body.
    pub fn answer_next(&self, status: u16, body: &Value) {
        let mut answers = self.answers.lock().expect("the answers");
        answers.next.push_back((status, body.to_string()));
    }

    /// What it was asked so far, in order.
    pub fn asked(&self) -> Vec<Asked> {
        self.asked.lock().expect("the record").clone()
    }
}

/// Serves one connection of a [`CredentialServer`]: one request.
fn serve(
    mut stream: std::net::TcpStream,
    config: &Arc<rustls::ServerConfig>,
    asked: &Mutex<Vec<Asked>>,
    answers: &Mutex<Answers>,
) -> std::io::Result<()> {
    stream.set_read_timeout(Some(Duration::from_secs(10)))?;
    let mut session =
        rustls::ServerConnection::new(config.clone()).map_err(std::io::Error::other)?;
    let mut tls = rustls::Stream::new(&mut session, &mut stream);
    let mut request = Vec::new();
    let mut buffer = [0_u8; 1024];
    while !request.windows(4).any(|window| window == b"\r\n\r\n") {
        let read = tls.read(&mut buffer)?;
        if read == 0 {
            return Ok(());
        }
        request.extend_from_slice(&buffer[..read]);
    }
    let text = String::from_utf8_lossy(&request);
    let mut line = text.lines().next().unwrap_or_default().split(' ');
    let request = format!(
        "{} {}",
        line.next().unwrap_or_default(),
        line.next().unwrap_or_default()
    );
    let client = tls
        .conn
        .peer_certificates()
        .and_then(|chain| chain.first())
        .and_then(|der| {
            let (_, certificate) = x509_parser::parse_x509_certificate(der).ok()?;
            let name = certificate.subject().iter_common_name().next()?;
            name.as_str().ok().map(ToString::to_string)
        });
    asked
        .lock()
        .expect("the record")
        .push(Asked { request, client });
    let (status, body) = {
        let mut answers = answers.lock().expect("the answers");
        answers.next.pop_front().unwrap_or(answers.then.clone())
    };
    write!(
        tls,
        "HTTP/1.1 {status} Answered\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    )?;
    tls.conn.send_close_notify();
    tls.flush()
}

/// The calls of `stand_ins` so far that begin with `call`.
pub fn calls_of(stand_ins: &StandIns, call: &str) -> Vec<String> {
    stand_ins
        .calls()
        .into_iter()
        .filter(|made| made.starts_with(call))
        .collect()
}

pub fn read(path: &std::path::Path) -> String {
    std::fs::read_to_string(path).unwrap_or_else(|err| panic!("{}: {err}", path.display()))
}

/// An image by the digest of the one letter `letter`.
pub fn image(name: &str, letter: char) -> String {
    format!("ghcr.io/ns/{name}@{}", sha256(letter))
}

/// A SHA-256 of the one letter `letter`, as the fleet service names a
/// revision and a registry an image.
pub fn sha256(letter: char) -> String {
    format!("sha256:{}", letter.to_string().repeat(64))
}

/// The digest the tests give the config files of the revision `letter`.
pub fn config_digest(letter: char) -> String {
    format!("sha256:{}0", letter.to_string().repeat(63))
}

/// What `podman` is asked for the health of the app `name` with.
pub fn health_check(name: &str) -> String {
    format!("podman healthcheck run {name}")
}

/// The index of the first call that begins with `call`.
pub fn first(calls: &[String], call: &str) -> Option<usize> {
    calls.iter().position(|made| made.starts_with(call))
}

/// What the inventory says of the update of [`EXTRA`].
pub fn update(inventory: &Value) -> &Value {
    inventory["apps"]
        .as_array()
        .and_then(|apps| apps.iter().find(|app| app["name"] == EXTRA))
        .map_or(&Value::Null, |app| &app["update"])
}

/// Writes `kept` as the desired state the agent of `device` kept.
pub fn keep(device: &Device, kept: &Value) {
    std::fs::create_dir_all(device.state_dir()).expect("the state directory");
    std::fs::write(device.state_dir().join("desired.json"), kept.to_string())
        .expect("the kept desired state");
}

/// The agent without its way into the fleet: its rounds with the host agent
/// of a device, which drive the OS image, its app reconciler and its
/// collection of metrics, all on the desired state the test hands them.
pub struct Agent {
    pub wanted: watch::Sender<Option<DesiredState>>,
    pub reading: watch::Receiver<Reading>,
    pub apps: watch::Receiver<apps::Report>,
    pub os: watch::Receiver<os::Report>,
    pub collection: watch::Receiver<metrics::Report>,
    pub observer: Observer,
    pub stand_ins: StandIns,
    tasks: Vec<JoinHandle<()>>,
}

impl Drop for Agent {
    fn drop(&mut self) {
        for task in &self.tasks {
            task.abort();
        }
    }
}

impl Agent {
    /// Starts the agent's loops on `device`, with a second between two
    /// rounds with the host agent, before the next try to reach a silent
    /// host agent, and between two looks at a logger that was started.
    pub fn start(device: &Device) -> Agent {
        Agent::starting(device, |_| {})
    }

    /// As [`Agent::start`], with the collection's config as `config` leaves
    /// it.
    pub fn starting(device: &Device, config: impl FnOnce(&mut metrics::Config)) -> Agent {
        let args: Vec<String> = [
            "--poll-interval-seconds",
            "1",
            "--answer-limit-seconds",
            "1",
            "--ask-again-seconds",
            "1",
            "--health-timeout-seconds",
            "2",
            "--pull-retry-seconds",
            "1",
            "--state-dir",
            device.state_dir().to_str().expect("a path"),
            "--units-dir",
            device.units_dir().to_str().expect("a path"),
        ]
        .iter()
        .map(ToString::to_string)
        .collect();
        let options = app_agent::parse_args(&args).expect("the agent's options");
        let mut apps_config = Config::new(&options.state_dir, &options.units_dir);
        apps_config.programs.podman = device.stand_ins().program("podman");
        apps_config.programs.systemctl = device.stand_ins().program("systemctl");
        apps_config.health_timeout = options.health_timeout;
        apps_config.pull_retry = options.pull_retry;
        let observer = Observer::new(apps_config.clone());
        let reconciler = Reconciler::new(apps_config);
        let mut collecting = metrics::Config::new(&options.state_dir);
        collecting.systemctl = device.stand_ins().program("systemctl");
        collecting.look_interval = Duration::from_secs(1);
        collecting.archive_dir = device.archive_dir();
        config(&mut collecting);
        let collector = metrics::Collector::new(collecting);
        let collection = collector.reports();
        let driver = os::Driver::new();
        let (wanted, desired) = watch::channel(None);
        let (kept, reading) = watch::channel(Reading::unreachable());
        let (apps, os) = (reconciler.reports(), driver.reports());
        let qm = host::Qm {
            driver,
            desired: desired.clone(),
            apps: apps.clone(),
            observer: observer.clone(),
            told_apps: watch::Sender::new(Vec::new()),
        };
        let socket = device.socket();
        let rounds = tokio::spawn(async move {
            // Nobody enrolls the device: the first status goes nowhere.
            let (told, _status) = oneshot::channel();
            host::run(&socket, &options, told, &kept, qm).await;
        });
        // Nothing here asks the fleet service for a feature.
        let fleet = features::Link::new(Arc::new(features::NoFleet));
        let reconciling = tokio::spawn(apps::run(
            reconciler,
            desired.clone(),
            reading.clone(),
            fleet,
        ));
        let collecting = tokio::spawn(metrics::run(collector, desired, reading.clone()));
        Agent {
            wanted,
            reading,
            apps,
            os,
            collection,
            observer,
            stand_ins: device.stand_ins().clone(),
            tasks: vec![rounds, reconciling, collecting],
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    pub fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// What the agent's inventory says of the desired state it took in when
    /// it lists `apps`, `os` and `collection`, as the agent's inventory
    /// works it out.
    pub fn desired(
        &self,
        apps: &apps::Report,
        os: &os::Report,
        collection: &metrics::Report,
    ) -> inventory::Desired {
        let taken =
            self.wanted
                .borrow()
                .as_ref()
                .map_or_else(inventory::Desired::default, |desired| inventory::Desired {
                    change: desired.change,
                    update_mode: desired.update_mode.name().into(),
                    invalid: false,
                });
        taken.reached_by(apps, os, collection)
    }
}
