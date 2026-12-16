//! The pull credential the agent asks the registry front for: who it shows
//! itself as, how long it keeps what it was given, and what it makes of an
//! answer that is no credential.

use std::sync::atomic::{AtomicI64, Ordering};
use std::sync::Arc;

use app_agent::registry::{Clock, Credentials, Refusal};
use serde_json::json;

mod common;
use common::{issued, now, Asked, CredentialServer, Pki, DID};

const MINUTE: i64 = 60;
const HOUR: i64 = 60 * MINUTE;

/// Credentials of a device enrolled under `pki`, on a clock the test
/// moves, with the directory that holds its certificate.
fn enrolled(pki: &Pki) -> (Credentials, Arc<AtomicI64>, tempfile::TempDir) {
    let dir = tempfile::tempdir().expect("a directory");
    pki.enroll(dir.path());
    let time = Arc::new(AtomicI64::new(now()));
    let read = time.clone();
    let clock: Clock = Arc::new(move || read.load(Ordering::SeqCst));
    (Credentials::new(dir.path(), clock), time, dir)
}

#[test]
fn asks_with_the_devices_certificate_and_keeps_the_credential_until_an_hour_before_it_expires() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    let (credentials, time, _dir) = enrolled(&pki);
    let began = time.load(Ordering::SeqCst);
    server.answer_next(200, &issued("first", began + 24 * HOUR));
    server.answer_next(200, &issued("second", began + 48 * HOUR));
    server.answer(200, &issued("third", began + 72 * HOUR));

    let first = credentials.get(&server.url).expect("a credential");

    assert_eq!(
        server.asked(),
        [Asked {
            request: "POST /credential".into(),
            client: Some(DID.into()),
        }]
    );
    assert_eq!(
        (first.username.as_str(), first.password.as_str()),
        (DID, "first")
    );
    assert_eq!(first.expires_at, began + 24 * HOUR);

    // Ten minutes later it is the one it holds.
    time.fetch_add(10 * MINUTE, Ordering::SeqCst);
    assert_eq!(credentials.get(&server.url).as_ref(), Ok(&first));
    assert_eq!(server.asked().len(), 1);

    // So it is with a little more than an hour left, and no longer with
    // less.
    time.store(began + 23 * HOUR - MINUTE, Ordering::SeqCst);
    assert_eq!(credentials.get(&server.url).as_ref(), Ok(&first));
    assert_eq!(server.asked().len(), 1);
    time.store(began + 23 * HOUR + MINUTE, Ordering::SeqCst);
    let second = credentials.get(&server.url).expect("a credential");
    assert_eq!(second.password, "second");
    assert_eq!(server.asked().len(), 2);

    // A copy shares what is kept, and what is forgotten is asked for
    // again.
    let copy = credentials.clone();
    assert_eq!(copy.get(&server.url).as_ref(), Ok(&second));
    assert_eq!(server.asked().len(), 2);
    copy.forget();
    let third = credentials.get(&server.url).expect("a credential");
    assert_eq!(third.password, "third");
    assert_eq!(server.asked().len(), 3);
}

#[test]
fn tells_a_refusal_with_its_reason_from_an_endpoint_that_gives_no_answer_to_act_on() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    let (credentials, _time, _dir) = enrolled(&pki);

    for error in ["not-enrolled", "untrusted", "expired", "no-certificate"] {
        server.answer(401, &json!({"error": error}));
        assert_eq!(
            credentials.get(&server.url),
            Err(Refusal::Refused(error.into()))
        );
    }
    for (status, body) in [
        (503, json!({"error": "not-ready"})),
        (401, json!({"message": "no"})),
        (401, json!({"error": 7})),
        (500, json!({})),
        (200, json!({"username": DID})),
        (
            200,
            json!({"username": DID, "password": "p", "expires_at": "tomorrow"}),
        ),
        (
            200,
            json!({"username": DID, "password": "", "expires_at": "2040-01-01T00:00:00Z"}),
        ),
    ] {
        server.answer(status, &body);
        assert_eq!(
            credentials.get(&server.url),
            Err(Refusal::Unavailable),
            "{status} {body}"
        );
    }

    // An endpoint whose certificate another CA issued is not asked, and
    // neither is one nothing listens at.
    let asked = server.asked().len();
    let other = CredentialServer::start(&Pki::new());
    assert_eq!(credentials.get(&other.url), Err(Refusal::Unavailable));
    assert_eq!(other.asked(), []);
    assert_eq!(
        credentials.get("https://127.0.0.1:1"),
        Err(Refusal::Unavailable)
    );
    assert_eq!(server.asked().len(), asked);

    // Nothing of a credential is printed with it.
    server.answer(200, &issued("S3cr3t-marker", now() + 24 * HOUR));
    let held = credentials.get(&server.url).expect("a credential");
    let printed = format!("{held:?} {credentials:?}");
    assert!(!printed.contains("S3cr3t-marker"), "{printed}");
}

#[test]
fn trusts_an_endpoint_under_the_next_ca_and_asks_nothing_without_a_certificate() {
    let (old, new) = (Pki::new(), Pki::new());
    // During a change of the CA the endpoint shows a certificate of the
    // new one, and still knows the devices of the old one.
    let server = CredentialServer::start_trusting(&new, &old);
    let (credentials, _time, dir) = enrolled(&old);

    assert_eq!(credentials.get(&server.url), Err(Refusal::Unavailable));
    assert_eq!(server.asked(), []);
    std::fs::write(dir.path().join("ca.crt.next"), &new.ca_pem).expect("ca.crt.next");
    let held = credentials.get(&server.url).expect("a credential");
    assert_eq!(held.password, "issued");

    // A device without a certificate has nothing to ask with.
    credentials.forget();
    std::fs::remove_file(dir.path().join("device.crt")).expect("device.crt removed");
    assert_eq!(credentials.get(&server.url), Err(Refusal::Unavailable));
    assert_eq!(server.asked().len(), 1);
}
