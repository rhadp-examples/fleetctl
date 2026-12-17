//! The OS image as the app agent drives it: what it asks the host agent for
//! when a desired state names an image, what it leaves alone, what it says
//! of the update for the inventory, and what it tells the host agent of
//! QM's apps with every status it reads.
//!
//! Where a test counts the requests, a host of the test's own listens on
//! the shared socket in the host agent's place: it records every request
//! and answers as the test tells it. Where a test follows an image to its
//! reboot, the host agent itself runs, on stand-ins for the host's `bootc`,
//! `systemctl` and `skopeo`.

use std::sync::{Arc, Mutex};
use std::time::{Duration, Instant};

use app_agent::approval;
use app_agent::desired::{self, DesiredState};
use app_agent::os::{Driver, Report};
use async_trait::async_trait;
use hostlink::{
    Dropped, Image, Link, Operation, Os, OsUpdate, OsUpdateState, Qm, Signals, Status,
    HOST_AUTHORITY,
};
use serde_json::{json, Value};
use testkit::{
    calls, demo_a_device, digest, pinned, program, wait_started, Device, Program, BOOTED_DIGEST,
    BOOTED_IMAGE, BOOTED_VERSION, DID, REPOSITORY, ROLLBACK_DIGEST, ROLLBACK_IMAGE,
    ROLLBACK_VERSION,
};
use up_rust::{UCode, UListener, UMessage, UMessageBuilder, UPayloadFormat, UStatus, UTransport};
use up_transport_zenoh::UPTransportZenoh;

mod common;
use app_agent::registry::{self, Credentials};
use common::{issued, keep, now, CredentialServer, Pki, FRONT};

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(50);

/// The image of [`REPOSITORY`] pinned by `digest`.
fn at(digest: &str) -> String {
    format!("{REPOSITORY}@{digest}")
}

/// A desired state without apps, made by the change `change`, that names
/// this OS image.
fn desired(change: u64, update_mode: &str, os_image: Option<&str>) -> DesiredState {
    desired::parse(
        kept(change, update_mode, os_image, &[])
            .to_string()
            .as_bytes(),
    )
    .expect("a desired state")
}

/// A desired state as the fleet service answers it and the agent keeps it.
fn kept(change: u64, update_mode: &str, os_image: Option<&str>, apps: &[Value]) -> Value {
    json!({
        "change": change,
        "release": "r",
        "update_mode": update_mode,
        "os_image": os_image,
        "apps": apps,
    })
}

/// What the inventory says of the OS update of `report`.
fn shown(report: &Report) -> Value {
    serde_json::to_value(&report.os_update).expect("JSON")
}

/// What the inventory says of an OS update in `state` of the image `digest`
/// that names no reason and no failed check.
fn update(state: &str, digest: &str) -> Value {
    json!({"state": state, "digest": digest, "reason": null, "failed_checks": []})
}

/// How a host of a test's own answers a request that changes something: the
/// update, or the refusal's code and message.
type Answer = Result<OsUpdate, (UCode, &'static str)>;

/// What a host of a test's own answers.
struct Told {
    status: Status,
    stage: Option<Answer>,
    activate: Option<Answer>,
    roll_back: Option<Answer>,
    /// The refusal of a drop request, when the host refuses it.
    drop: Option<(UCode, &'static str)>,
}

/// A host of a test's own on the shared socket: it records every request,
/// answers read status with the status the test gave it, and a request to
/// stage, activate or roll back as the test told it to, or else as a host
/// agent that takes the request: `Staging` the image, `Activating` the
/// digest, the rollback image `ReadyToActivate`. An update it answers is the
/// status's from then on. A drop request it does not refuse leaves the
/// status with no staged image and no update.
struct RecordingHost {
    device: Device,
    told: Arc<Mutex<Told>>,
    requests: Arc<Mutex<Vec<(Operation, Value)>>>,
    _transport: Arc<UPTransportZenoh>,
}

struct Answering {
    transport: Arc<UPTransportZenoh>,
    told: Arc<Mutex<Told>>,
    requests: Arc<Mutex<Vec<(Operation, Value)>>>,
}

impl Answering {
    fn answer(&self, operation: Operation, payload: &Value) -> Result<Value, UStatus> {
        let mut told = self.told.lock().expect("what the host tells");
        let taken = |told: &mut Told, scripted: Option<Answer>, default: OsUpdate| {
            let update = scripted
                .unwrap_or(Ok(default))
                .map_err(|(code, message)| UStatus::fail_with_code(code, message))?;
            told.status.os_update = Some(update.clone());
            Ok(json!(update))
        };
        match operation {
            Operation::ReadStatus => Ok(json!(told.status)),
            Operation::ReadSignals => Ok(json!(Signals::default())),
            Operation::Stage => {
                let image = payload["image"].as_str().unwrap_or_default();
                let digest = image.split_once('@').map_or("", |(_, digest)| digest);
                let scripted = told.stage.clone();
                taken(
                    &mut told,
                    scripted,
                    OsUpdate::new(OsUpdateState::Staging, digest),
                )
            }
            Operation::Activate => {
                let digest = payload["digest"].as_str().unwrap_or_default();
                let scripted = told.activate.clone();
                taken(
                    &mut told,
                    scripted,
                    OsUpdate::new(OsUpdateState::Activating, digest),
                )
            }
            Operation::RollBack => {
                let scripted = told.roll_back.clone();
                taken(
                    &mut told,
                    scripted,
                    OsUpdate::new(OsUpdateState::ReadyToActivate, ROLLBACK_DIGEST),
                )
            }
            Operation::Drop => {
                if let Some((code, message)) = told.drop {
                    return Err(UStatus::fail_with_code(code, message));
                }
                let mut digest = told.status.os_update.take().map(|update| update.digest);
                if let Os::Images { staged, .. } = &mut told.status.os {
                    digest = staged.take().map(|image| image.digest).or(digest);
                }
                Ok(json!(Dropped { digest }))
            }
        }
    }
}

#[async_trait]
impl UListener for Answering {
    async fn on_receive(&self, msg: UMessage) {
        let Some(attributes) = msg.attributes.as_ref() else {
            return;
        };
        let Some(operation) = attributes
            .sink
            .as_ref()
            .and_then(|sink| Operation::from_resource_id(sink.resource_id()))
        else {
            return;
        };
        // A request without a payload carries none, or an empty one.
        let payload = match msg.payload.as_deref() {
            None | Some([]) => Value::Null,
            Some(payload) => serde_json::from_slice(payload).expect("a JSON payload"),
        };
        self.requests
            .lock()
            .expect("the record")
            .push((operation, payload.clone()));
        let mut response = UMessageBuilder::response_for_request(attributes);
        let message = match self.answer(operation, &payload) {
            Ok(answer) => response
                .build_with_payload(answer.to_string(), UPayloadFormat::UPAYLOAD_FORMAT_JSON),
            Err(status) => response
                .with_comm_status(status.get_code())
                .build_with_protobuf_payload(&status),
        };
        self.transport
            .send(message.expect("an answer"))
            .await
            .expect("the answer is sent");
    }
}

impl RecordingHost {
    /// Listens on the socket of a new device. The status names
    /// [`BOOTED_IMAGE`] as booted, [`ROLLBACK_IMAGE`] as the rollback, a QM
    /// that runs, and no OS update.
    async fn start() -> RecordingHost {
        let device = Device::new();
        let transport = UPTransportZenoh::builder(HOST_AUTHORITY)
            .expect("a builder")
            .with_config(hostlink::config::listening(&device.socket()).expect("a configuration"))
            .build()
            .await
            .map(Arc::new)
            .expect("the host listens");
        let image = |image: &str, digest: &str, version: &str| {
            Some(Image {
                image: image.into(),
                digest: digest.into(),
                version: Some(version.into()),
            })
        };
        let told = Arc::new(Mutex::new(Told {
            status: Status {
                did: DID.into(),
                architecture: "aarch64".into(),
                device_type: Some("demo-a".into()),
                os: Os::Images {
                    booted: image(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION),
                    staged: None,
                    rollback: image(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION),
                },
                qm: Qm::Running,
                os_update: None,
                rolled_back_digest: None,
                metrics: hostlink::Metrics::INACTIVE,
            },
            stage: None,
            activate: None,
            roll_back: None,
            drop: None,
        }));
        let requests = Arc::new(Mutex::new(Vec::new()));
        transport
            .register_listener(
                &up_rust::UUri::any(),
                Some(&hostlink::host_resource(0xFFFF)),
                Arc::new(Answering {
                    transport: transport.clone(),
                    told: told.clone(),
                    requests: requests.clone(),
                }),
            )
            .await
            .expect("the host takes requests");
        RecordingHost {
            device,
            told,
            requests,
            _transport: transport,
        }
    }

    async fn link(&self) -> Link {
        Link::connect(&self.device.socket())
            .await
            .expect("the link connects")
    }

    /// Changes what the host answers from now on.
    fn tell(&self, change: impl FnOnce(&mut Told)) {
        change(&mut self.told.lock().expect("what the host tells"));
    }

    /// Makes the image of `of` the staged one of the status, or none.
    fn tell_staged(&self, of: Option<char>) {
        self.tell(|told| {
            if let Os::Images { staged, .. } = &mut told.status.os {
                *staged = of.map(|of| Image {
                    image: REPOSITORY.into(),
                    digest: digest(of),
                    version: None,
                });
            }
        });
    }

    /// Makes `update` the OS update of the status.
    fn tell_update(&self, update: Option<OsUpdate>) {
        self.tell(|told| told.status.os_update = update);
    }

    /// Every request so far that asked for more than a reading: its
    /// operation and its payload, `null` for none.
    fn asked(&self) -> Vec<(Operation, Value)> {
        self.requests
            .lock()
            .expect("the record")
            .iter()
            .filter(|(operation, _)| {
                !matches!(operation, Operation::ReadStatus | Operation::ReadSignals)
            })
            .cloned()
            .collect()
    }

    /// The payload of every read status request so far.
    fn read_statuses(&self) -> Vec<Value> {
        self.requests
            .lock()
            .expect("the record")
            .iter()
            .filter(|(operation, _)| *operation == Operation::ReadStatus)
            .map(|(_, payload)| payload.clone())
            .collect()
    }
}

/// One look of the driver: it reads the status and is told the desired
/// state, as the agent does with every round of its questions.
async fn round(driver: &mut Driver, link: &Link, desired: Option<&DesiredState>) -> Report {
    let status = link.read_status_with(&[]).await.expect("a status");
    driver
        .drive(link, &status, desired, approval::Device::Unavailable)
        .await
}

/// Looks again and again until the OS update is in `state`, for at most
/// `limit`, and returns the report of that look.
async fn rounds_until(
    driver: &mut Driver,
    link: &Link,
    desired: &DesiredState,
    state: &str,
    limit: Duration,
) -> Report {
    let deadline = Instant::now() + limit;
    loop {
        let report = round(driver, link, Some(desired)).await;
        if shown(&report)["state"] == state {
            return report;
        }
        assert!(
            Instant::now() < deadline,
            "the OS update is {} after {limit:?}, not {state}",
            shown(&report)
        );
        tokio::time::sleep(POLL).await;
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_once_to_stage_a_pinned_image_that_is_not_booted_and_for_nothing_it_need_not_ask() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();
    let reports = driver.reports();
    assert_eq!(*reports.borrow(), Report::default());

    // No desired state, one without an OS image, and one that names the
    // booted image: nothing to ask for, and no update to tell of.
    let nothing = round(&mut driver, &link, None).await;
    assert_eq!(nothing, Report::default());
    for (change, os_image) in [(1, None), (2, Some(at(BOOTED_DIGEST)))] {
        let wanted = desired(change, "automatic", os_image.as_deref());
        let report = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(
            report,
            Report {
                change,
                os_update: None,
                pending: None,
            }
        );
    }
    assert_eq!(host.asked(), []);

    // An image that is neither booted, nor staged, nor rolled back: one
    // stage request with the reference as the desired state names it. The
    // report of that very look names the change with the update in it.
    let wanted = desired(3, "safe", Some(&pinned('b')));
    let first = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(
        host.asked(),
        [(Operation::Stage, json!({"image": pinned('b')}))]
    );
    assert_eq!(first.change, 3);
    assert_eq!(shown(&first), update("staging", &digest('b')));
    assert_eq!(*reports.borrow(), first);

    // While the host agent stages it, and once it is staged, the next looks
    // ask for nothing.
    for _ in 0..2 {
        let again = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(shown(&again), update("staging", &digest('b')));
    }
    host.tell_update(Some(OsUpdate::new(
        OsUpdateState::ReadyToActivate,
        &digest('b'),
    )));
    for _ in 0..2 {
        round(&mut driver, &link, Some(&wanted)).await;
    }
    assert_eq!(host.asked().len(), 1, "{:?}", host.asked());

    // An image whose update failed at the host is not asked for with every
    // look, only when a desired state is taken in again.
    host.tell_update(Some(OsUpdate::failed(&digest('b'), "pull-failed")));
    for _ in 0..3 {
        let failed = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(shown(&failed)["state"], "failed");
    }
    assert_eq!(host.asked().len(), 1, "{:?}", host.asked());
    driver.taken_in();
    let anew = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(shown(&anew), update("staging", &digest('b')));
    round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(
        host.asked(),
        [
            (Operation::Stage, json!({"image": pinned('b')})),
            (Operation::Stage, json!({"image": pinned('b')})),
        ]
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_to_drop_what_the_host_has_queued_once_the_desired_state_names_it_no_more() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();

    // An image is staged and awaits approval in safe mode.
    let wanted = desired(1, "safe", Some(&pinned('b')));
    round(&mut driver, &link, Some(&wanted)).await;
    host.tell_staged(Some('b'));
    host.tell_update(Some(OsUpdate::new(
        OsUpdateState::ReadyToActivate,
        &digest('b'),
    )));
    let held = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(shown(&held), update("awaiting-approval", &digest('b')));
    assert_eq!(
        host.asked(),
        [(Operation::Stage, json!({"image": pinned('b')}))]
    );

    // The desired state names the booted image again: one drop request,
    // and no update to tell of. Nothing more once nothing is queued.
    let back = desired(2, "safe", Some(&at(BOOTED_DIGEST)));
    let report = round(&mut driver, &link, Some(&back)).await;
    assert_eq!(
        report,
        Report {
            change: 2,
            os_update: None,
            pending: None,
        }
    );
    for _ in 0..2 {
        round(&mut driver, &link, Some(&back)).await;
    }
    assert_eq!(host.asked().len(), 2, "{:?}", host.asked());
    assert_eq!(host.asked()[1], (Operation::Drop, Value::Null));

    // The same for a desired state that names no image, with an image the
    // host only tells as ready, as it does of a queued rollback image, and
    // in the update mode automatic.
    host.tell_update(Some(OsUpdate::new(
        OsUpdateState::ReadyToActivate,
        ROLLBACK_DIGEST,
    )));
    let none = desired(3, "automatic", None);
    for _ in 0..2 {
        let report = round(&mut driver, &link, Some(&none)).await;
        assert_eq!(report.os_update, None);
    }
    assert_eq!(host.asked().len(), 3, "{:?}", host.asked());
    assert_eq!(host.asked()[2], (Operation::Drop, Value::Null));

    // Without a desired state nobody knows what is wanted, and while the
    // host agent stages or activates an image nothing is dropped.
    host.tell_staged(Some('c'));
    round(&mut driver, &link, None).await;
    host.tell_update(Some(OsUpdate::new(OsUpdateState::Staging, &digest('c'))));
    let busy = round(&mut driver, &link, Some(&none)).await;
    assert_eq!(shown(&busy), update("staging", &digest('c')));
    host.tell_update(Some(OsUpdate::new(OsUpdateState::Activating, &digest('c'))));
    round(&mut driver, &link, Some(&back)).await;
    assert_eq!(host.asked().len(), 3, "{:?}", host.asked());
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_to_drop_again_only_for_a_desired_state_taken_in_after_a_refusal() {
    // A host that never updated has no way to drop a staged image.
    let host = RecordingHost::start().await;
    host.tell_staged(Some('b'));
    host.tell(|told| told.drop = Some((UCode::FAILED_PRECONDITION, "no-rollback-image")));
    let link = host.link().await;
    let mut driver = Driver::new();

    let back = desired(1, "automatic", Some(&at(BOOTED_DIGEST)));
    for _ in 0..3 {
        let report = round(&mut driver, &link, Some(&back)).await;
        assert_eq!(report.os_update, None);
    }
    assert_eq!(host.asked(), [(Operation::Drop, Value::Null)]);

    // A desired state that is taken in, the same or another, asks anew.
    driver.taken_in();
    for _ in 0..2 {
        round(&mut driver, &link, Some(&back)).await;
    }
    assert_eq!(
        host.asked(),
        [
            (Operation::Drop, Value::Null),
            (Operation::Drop, Value::Null)
        ]
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_to_roll_back_when_the_desired_image_is_the_rollback_image() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();
    let wanted = desired(4, "safe", Some(&at(ROLLBACK_DIGEST)));

    let first = round(&mut driver, &link, Some(&wanted)).await;

    assert_eq!(host.asked(), [(Operation::RollBack, Value::Null)]);
    assert_eq!(first.change, 4);
    // The host agent queued it; in safe mode the reboot is held.
    assert_eq!(shown(&first), update("awaiting-approval", ROLLBACK_DIGEST));
    for _ in 0..2 {
        let again = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(shown(&again), update("awaiting-approval", ROLLBACK_DIGEST));
    }
    assert_eq!(host.asked().len(), 1, "{:?}", host.asked());

    // In automatic mode the queued image is activated as a staged one is.
    let automatic = desired(5, "automatic", Some(&at(ROLLBACK_DIGEST)));
    round(&mut driver, &link, Some(&automatic)).await;
    let activating = round(&mut driver, &link, Some(&automatic)).await;
    assert_eq!(
        host.asked(),
        [
            (Operation::RollBack, Value::Null),
            (Operation::Activate, json!({"digest": ROLLBACK_DIGEST})),
        ]
    );
    assert_eq!(shown(&activating), update("activating", ROLLBACK_DIGEST));
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_a_reference_that_is_not_pinned_as_failed_and_does_not_send_it() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();
    let hex = "ab".repeat(32);
    for (change, image) in [
        format!("{REPOSITORY}:latest"),
        REPOSITORY.to_string(),
        format!("{REPOSITORY}@sha256:abc"),
        format!("{REPOSITORY}@md5:{}", "ab".repeat(16)),
        format!("@sha256:{hex}"),
        format!("{REPOSITORY}@sha256:{}", hex.to_uppercase()),
        format!("{REPOSITORY} x@sha256:{hex}"),
        format!("--help@sha256:{hex}"),
        String::new(),
    ]
    .into_iter()
    .enumerate()
    {
        let change = change as u64 + 1;
        let wanted = desired(change, "automatic", Some(&image));
        for _ in 0..2 {
            let report = round(&mut driver, &link, Some(&wanted)).await;
            assert_eq!(report.change, change, "{image:?}");
            assert_eq!(
                shown(&report),
                json!({"state": "failed", "digest": null, "reason": "not-pinned", "failed_checks": []}),
                "{image:?}"
            );
        }
    }
    assert_eq!(host.asked(), []);
}

#[tokio::test(flavor = "multi_thread")]
async fn does_not_ask_again_for_the_image_the_host_left_until_another_is_desired() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();
    host.tell(|told| {
        told.status.rolled_back_digest = Some(digest('b'));
        told.status.os_update = Some(OsUpdate::rolled_back(&digest('b'), "boot-failed", &[]));
    });
    let wanted = desired(6, "automatic", Some(&pinned('b')));

    for time in 0..3 {
        if time == 2 {
            // Not when the desired state is taken in again either.
            driver.taken_in();
        }
        let report = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(report.change, 6);
        assert_eq!(
            shown(&report),
            json!({"state": "rolled-back", "digest": digest('b'), "reason": "boot-failed", "failed_checks": []})
        );
    }
    assert_eq!(host.asked(), []);

    // A status that tells the digest and no update of it says as much.
    host.tell_update(None);
    let report = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(shown(&report), update("rolled-back", &digest('b')));
    assert_eq!(host.asked(), []);

    let other = desired(7, "automatic", Some(&pinned('c')));
    let staging = round(&mut driver, &link, Some(&other)).await;
    assert_eq!(
        host.asked(),
        [(Operation::Stage, json!({"image": pinned('c')}))]
    );
    assert_eq!(shown(&staging), update("staging", &digest('c')));
}

#[tokio::test(flavor = "multi_thread")]
async fn shows_what_the_host_agent_tells_of_the_update_and_a_refusal_as_failed() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let b = digest('b');
    let checks = vec![
        "qm-not-running".to_string(),
        "app-unhealthy:ticker".to_string(),
    ];
    let of = |state| Some(OsUpdate::new(state, &b));
    // What the host agent tells, the update mode, and what the inventory
    // says of it.
    let table: Vec<(Option<OsUpdate>, &str, Value)> = vec![
        (
            of(OsUpdateState::Staging),
            "automatic",
            update("staging", &b),
        ),
        (of(OsUpdateState::Staging), "safe", update("staging", &b)),
        (
            of(OsUpdateState::ReadyToActivate),
            "automatic",
            update("ready-to-activate", &b),
        ),
        (
            of(OsUpdateState::ReadyToActivate),
            "safe",
            update("awaiting-approval", &b),
        ),
        (
            of(OsUpdateState::Activating),
            "automatic",
            update("activating", &b),
        ),
        (
            Some(OsUpdate::failed(&b, "pull-failed")),
            "automatic",
            json!({"state": "failed", "digest": b, "reason": "pull-failed", "failed_checks": []}),
        ),
        (
            Some(OsUpdate::failed(&b, "type-mismatch")),
            "safe",
            json!({"state": "failed", "digest": b, "reason": "type-mismatch", "failed_checks": []}),
        ),
        (
            Some(OsUpdate::rolled_back(&b, "health-check-failed", &checks)),
            "automatic",
            json!({
                "state": "rolled-back",
                "digest": b,
                "reason": "health-check-failed",
                "failed_checks": ["qm-not-running", "app-unhealthy:ticker"],
            }),
        ),
        (
            of(OsUpdateState::Updated),
            "automatic",
            update("updated", &b),
        ),
    ];
    for (change, (told, mode, want)) in table.into_iter().enumerate() {
        let change = change as u64 + 1;
        let rolled_back = told
            .as_ref()
            .filter(|update| update.state == OsUpdateState::RolledBack)
            .map(|update| update.digest.clone());
        host.tell(|host| {
            host.status.os_update = told.clone();
            host.status.rolled_back_digest = rolled_back;
        });
        let mut driver = Driver::new();
        let wanted = desired(change, mode, Some(&pinned('b')));
        let report = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(report.change, change, "{told:?} in {mode}");
        assert_eq!(shown(&report), want, "{told:?} in {mode}");
        assert_eq!(*driver.reports().borrow(), report);
    }

    // No update at the host, and nothing desired that is not there: null.
    host.tell(|host| {
        host.status.os_update = None;
        host.status.rolled_back_digest = None;
    });
    let mut driver = Driver::new();
    let booted = desired(20, "automatic", Some(&at(BOOTED_DIGEST)));
    let report = round(&mut driver, &link, Some(&booted)).await;
    assert_eq!(shown(&report), Value::Null);
    // Once the host has booted the desired image and passed its check, the
    // update it tells is the device's; after its restart it tells none.
    host.tell_update(Some(OsUpdate::new(OsUpdateState::Updated, BOOTED_DIGEST)));
    let report = round(&mut driver, &link, Some(&booted)).await;
    assert_eq!(shown(&report), update("updated", BOOTED_DIGEST));

    // A stage request the host agent refuses is an update that failed, for
    // the reason the refusal names, and is not asked for with every look.
    for (change, (code, message)) in [
        (UCode::FAILED_PRECONDITION, "rolled-back"),
        (UCode::ABORTED, "busy"),
        (UCode::INVALID_ARGUMENT, "not-pinned"),
    ]
    .into_iter()
    .enumerate()
    {
        let change = change as u64 + 30;
        host.tell(|host| {
            host.status.os_update = None;
            host.stage = Some(Err((code, message)));
        });
        let before = host.asked().len();
        let mut driver = Driver::new();
        let wanted = desired(change, "automatic", Some(&pinned('c')));
        for _ in 0..3 {
            let report = round(&mut driver, &link, Some(&wanted)).await;
            assert_eq!(report.change, change, "{message}");
            assert_eq!(
                shown(&report),
                json!({"state": "failed", "digest": digest('c'), "reason": message, "failed_checks": []})
            );
        }
        assert_eq!(host.asked().len(), before + 1, "{message}");
        assert_eq!(
            host.asked().last(),
            Some(&(Operation::Stage, json!({"image": pinned('c')})))
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_again_to_activate_an_image_whose_activation_the_host_agent_refused_once() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();
    // The image is staged, and the host cannot tell its booted image when
    // it is first asked to activate.
    host.tell(|told| {
        told.status.os_update = Some(OsUpdate::new(OsUpdateState::ReadyToActivate, &digest('b')));
        told.activate = Some(Err((UCode::UNAVAILABLE, "bootc-unavailable")));
    });
    let wanted = desired(40, "automatic", Some(&pinned('b')));
    let activate = (Operation::Activate, json!({"digest": digest('b')}));

    let refused = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(refused.change, 40);
    assert_eq!(
        shown(&refused),
        json!({
            "state": "failed",
            "digest": digest('b'),
            "reason": "bootc-unavailable",
            "failed_checks": [],
        })
    );
    assert_eq!(host.asked(), std::slice::from_ref(&activate));

    // The image is still ready: the next look asks again, with no desired
    // state taken in between, and the update goes on.
    host.tell(|told| told.activate = None);
    let asked_again = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(host.asked(), [activate.clone(), activate.clone()]);
    assert_eq!(
        shown(&asked_again),
        update("ready-to-activate", &digest('b'))
    );
    let activating = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(shown(&activating), update("activating", &digest('b')));
    assert_eq!(host.asked().len(), 2, "{:?}", host.asked());
}

#[tokio::test(flavor = "multi_thread")]
async fn holds_a_staged_image_in_safe_mode_and_activates_it_once_the_mode_is_automatic() {
    let host = demo_a_device();
    let _agent = host.host_agent();
    let link = Link::connect(&host.socket())
        .await
        .expect("the link connects");
    let mut driver = Driver::new();
    let safe = desired(8, "safe", Some(&pinned('b')));

    let held = rounds_until(
        &mut driver,
        &link,
        &safe,
        "awaiting-approval",
        Duration::from_secs(10),
    )
    .await;
    assert_eq!(held.change, 8);
    assert_eq!(shown(&held), update("awaiting-approval", &digest('b')));

    // For 5 s of looks the image stays staged: nothing asks for the reboot.
    let until = Instant::now() + Duration::from_secs(5);
    while Instant::now() < until {
        let report = round(&mut driver, &link, Some(&safe)).await;
        assert_eq!(shown(&report), update("awaiting-approval", &digest('b')));
        tokio::time::sleep(Duration::from_millis(250)).await;
    }
    assert_eq!(calls(&host, "systemctl reboot"), [""; 0]);
    assert_eq!(
        calls(&host, "bootc switch"),
        [format!("bootc switch {}", pinned('b'))]
    );
    // The host agent's file names the image as queued, and none as one it
    // is about to boot.
    let kept = std::fs::read_to_string(host.host_state_dir().join("os-update.json"))
        .expect("the host agent's state file");
    let kept: Value = serde_json::from_str(&kept).expect("JSON");
    assert_eq!(
        kept["pending"],
        Value::Null,
        "the host agent recorded a reboot"
    );
    assert_eq!(kept["staged"]["digest"], digest('b'));

    let automatic = desired(9, "automatic", Some(&pinned('b')));
    let activating = rounds_until(
        &mut driver,
        &link,
        &automatic,
        "activating",
        Duration::from_secs(5),
    )
    .await;
    assert_eq!(activating.change, 9);
    let deadline = Instant::now() + Duration::from_secs(5);
    while calls(&host, "systemctl reboot").is_empty() {
        assert!(Instant::now() < deadline, "no reboot was asked for");
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(calls(&host, "systemctl reboot"), ["systemctl reboot"]);
    assert_eq!(calls(&host, "bootc switch").len(), 1);
}

#[tokio::test(flavor = "multi_thread")]
async fn keeps_which_image_a_forced_desired_state_rebooted_into_for_the_driver_that_starts_after_it(
) {
    let host = demo_a_device();
    let _agent = host.host_agent();
    let link = Link::connect(&host.socket())
        .await
        .expect("the link connects");
    let state_dir = tempfile::tempdir().expect("a directory");
    let mut forcing = kept(8, "safe", Some(&pinned('b')), &[]);
    forcing["force"] = true.into();
    let forcing = desired::parse(forcing.to_string().as_bytes()).expect("a desired state");

    // Nobody approves the reboot, and the desired state carries force.
    let mut driver = Driver::keeping(state_dir.path());
    let deadline = Instant::now() + Duration::from_secs(10);
    let activating = loop {
        let report = look(&mut driver, &link, &forcing, approval::Device::NotSafe).await;
        if shown(&report)["state"] == "activating" {
            break report;
        }
        assert!(
            Instant::now() < deadline,
            "the image is not activated: {report:?}"
        );
        assert_eq!(report.pending, None);
        tokio::time::sleep(POLL).await;
    };
    assert_eq!(shown(&activating)["forced"], true);
    assert_eq!(calls(&host, "systemctl reboot"), ["systemctl reboot"]);
    let kept_file = state_dir.path().join(app_agent::os::FORCED);
    assert_eq!(
        std::fs::read_to_string(&kept_file)
            .expect("the kept digest")
            .trim(),
        digest('b')
    );

    // The driver of the agent that starts after the reboot says the same,
    // and one that keeps nothing does not.
    let mut after = Driver::keeping(state_dir.path());
    let report = look(&mut after, &link, &forcing, approval::Device::NotSafe).await;
    assert_eq!(shown(&report)["digest"], digest('b'));
    assert_eq!(shown(&report)["forced"], true);
    let report = look(
        &mut Driver::new(),
        &link,
        &forcing,
        approval::Device::NotSafe,
    )
    .await;
    assert_eq!(shown(&report)["forced"], Value::Null);

    // A desired state that names another image ends it.
    let other = desired(9, "safe", Some(&pinned('c')));
    let report = look(&mut after, &link, &other, approval::Device::NotSafe).await;
    assert_eq!(shown(&report)["forced"], Value::Null);
    assert!(!kept_file.exists());
    let report = look(&mut after, &link, &forcing, approval::Device::NotSafe).await;
    assert_eq!(shown(&report)["forced"], Value::Null);
}

/// One look of the driver with what the device says of itself: `device`.
async fn look(
    driver: &mut Driver,
    link: &Link,
    desired: &DesiredState,
    device: approval::Device,
) -> Report {
    let status = link.read_status_with(&[]).await.expect("a status");
    driver.drive(link, &status, Some(desired), device).await
}

#[tokio::test(flavor = "multi_thread")]
async fn holds_a_reboot_on_each_looks_approvals_and_keeps_it_held_while_the_host_agent_is_silent() {
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let mut driver = Driver::new();
    host.tell_update(Some(OsUpdate::new(
        OsUpdateState::ReadyToActivate,
        &digest('b'),
    )));
    let decided = |decisions: Value| {
        let mut answer = kept(50, "safe", Some(&pinned('b')), &[]);
        answer["approvals"] = decisions;
        desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    };
    let reboot = format!("os-{}", "b".repeat(12));
    let held = |state: &str, reason: &str, operator: &str, device: &str| {
        json!({
            "id": reboot,
            "kind": "os",
            "target": "os",
            "summary": format!("reboot into {}", "b".repeat(12)),
            "state": state,
            "reason": reason,
            "operator": operator,
            "device": device,
        })
    };
    let pending = |report: &Report| serde_json::to_value(&report.pending).expect("JSON");
    let approved = json!([{"id": reboot, "decision": "approved"}]);
    let denied = json!([{"id": reboot, "decision": "denied"}]);

    // The device approves, and no operator decided.
    let report = look(
        &mut driver,
        &link,
        &decided(json!([])),
        approval::Device::Approved,
    )
    .await;
    assert_eq!(shown(&report), update("awaiting-approval", &digest('b')));
    assert_eq!(
        pending(&report),
        held(
            "awaiting-approval",
            "operator-approval-missing",
            "none",
            "approved"
        )
    );
    // The operator approved, and the device does not.
    let report = look(
        &mut driver,
        &link,
        &decided(approved.clone()),
        approval::Device::NotSafe,
    )
    .await;
    assert_eq!(
        pending(&report),
        held(
            "awaiting-approval",
            "device-not-safe",
            "approved",
            "not-safe"
        )
    );
    // The operator denied.
    let report = look(
        &mut driver,
        &link,
        &decided(denied.clone()),
        approval::Device::Approved,
    )
    .await;
    assert_eq!(shown(&report), update("denied", &digest('b')));
    assert_eq!(
        pending(&report),
        held("denied", "operator-denied", "denied", "approved")
    );
    assert_eq!(host.asked(), []);

    // A silent host agent tells no signals: the reboot stays held, also
    // with the operator's approval, and a denied one stays denied.
    let silent = driver.silent(Some(&decided(approved.clone())));
    assert_eq!(silent.change, 50);
    assert_eq!(shown(&silent), update("awaiting-approval", &digest('b')));
    assert_eq!(
        pending(&silent),
        held(
            "awaiting-approval",
            "device-state-unavailable",
            "approved",
            "unavailable"
        )
    );
    let silent = driver.silent(Some(&decided(denied)));
    assert_eq!(shown(&silent), update("denied", &digest('b')));
    assert_eq!(
        pending(&silent),
        held(
            "denied",
            "device-state-unavailable",
            "denied",
            "unavailable"
        )
    );
    assert_eq!(host.asked(), []);

    // A desired state that carries force lets the reboot go, but nothing
    // can be asked of a silent host agent: the reboot stays listed as it
    // was, and is not told as awaiting approval without its change.
    let forced = {
        let mut answer = kept(50, "safe", Some(&pinned('b')), &[]);
        answer["approvals"] = json!([]);
        answer["force"] = true.into();
        desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    };
    let waiting = look(
        &mut driver,
        &link,
        &decided(json!([])),
        approval::Device::NotSafe,
    )
    .await;
    let silent = driver.silent(Some(&forced));
    assert_eq!(shown(&silent), update("awaiting-approval", &digest('b')));
    assert_eq!(pending(&silent), pending(&waiting));
    assert_ne!(pending(&silent), Value::Null);
    assert_eq!(host.asked(), []);

    // Both approved: the look asks for the reboot, and holds nothing.
    let report = look(
        &mut driver,
        &link,
        &decided(approved),
        approval::Device::Approved,
    )
    .await;
    assert_eq!(pending(&report), Value::Null);
    assert_eq!(shown(&report), update("ready-to-activate", &digest('b')));
    assert_eq!(
        host.asked(),
        [(Operation::Activate, json!({"digest": digest('b')}))]
    );
    // An image that is not staged yet is no change that waits.
    let other = {
        let mut answer = kept(51, "safe", Some(&pinned('c')), &[]);
        answer["approvals"] = json!([]);
        desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    };
    host.tell_update(None);
    let staging = look(&mut driver, &link, &other, approval::Device::Approved).await;
    assert_eq!(shown(&staging), update("staging", &digest('c')));
    assert_eq!(pending(&staging), Value::Null);
}

/// Starts the app agent of `device` with a second between its rounds of
/// questions to the host agent.
fn app_agent_asking_every_second(device: &Device) -> Program {
    let mut args = device.app_agent_args();
    args.extend(["--poll-interval-seconds".into(), "1".into()]);
    Program::start(
        program("app-agent", "app-agent"),
        args,
        &[("PATH", &device.app_agent_path())],
    )
}

#[test]
fn the_agent_stages_the_os_image_of_its_desired_state_and_activates_it_in_automatic_mode() {
    let device = demo_a_device();
    keep(&device, &kept(11, "automatic", Some(&pinned('b')), &[]));
    let host = Program::start(
        program("host-agent", "host-agent"),
        device.host_agent_args(),
        &[],
    );
    wait_started(&host);

    let _qm = app_agent_asking_every_second(&device);

    // The reboot is asked for only once the host agent told the image as
    // ready, and with nothing in between that the agent was not asked for.
    let deadline = Instant::now() + Duration::from_secs(20);
    while calls(&device, "systemctl reboot").is_empty() {
        assert!(
            Instant::now() < deadline,
            "no reboot was asked for: {:?}; the host agent logged {:?}",
            device.host_stand_ins().calls(),
            host.stderr()
        );
        std::thread::sleep(POLL);
    }
    let changing: Vec<String> = device
        .host_stand_ins()
        .calls()
        .into_iter()
        .filter(|call| call != "bootc status --json" && call != "systemctl is-active qm.service")
        .collect();
    assert_eq!(
        changing,
        [
            format!("skopeo inspect --no-tags docker://{}", pinned('b')),
            format!("bootc switch {}", pinned('b')),
            "systemctl reboot".to_string(),
        ]
    );
    let recorded: Value = serde_json::from_slice(
        &std::fs::read(device.host_state_dir().join("os-update.json")).expect("the state file"),
    )
    .expect("JSON");
    assert_eq!(recorded["pending"]["digest"], digest('b'));
}

/// Waits until `host` has taken `count` read status requests, for at most
/// 15 s.
async fn read_statuses(host: &RecordingHost, count: usize) {
    let deadline = Instant::now() + Duration::from_secs(15);
    while host.read_statuses().len() < count {
        assert!(
            Instant::now() < deadline,
            "{} read status requests, not {count}: {:?}",
            host.read_statuses().len(),
            host.read_statuses()
        );
        tokio::time::sleep(POLL).await;
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn tells_the_host_agent_the_platform_bound_apps_and_their_health_with_every_read_status() {
    let host = RecordingHost::start().await;
    let device = &host.device;
    // ticker comes with the OS image, which makes it platform-bound; the
    // desired state brings an independent app beside it.
    std::fs::write(
        device.units_dir().join("ticker.container"),
        "[Container]\nContainerName=ticker\nImage=localhost/fleet-ticker:latest\n",
    )
    .expect("the unit of the OS image");
    let extra = json!({
        "name": "ticker-extra",
        "class": "independent",
        "image": format!("ghcr.io/ns/ticker-extra@{}", digest('a')),
        "config_files": [],
        "activation": "restart",
        "min_os_version": null,
        "revision": digest('1'),
        "config_digest": digest('2'),
    });
    keep(device, &kept(12, "automatic", None, &[extra]));

    let _qm = app_agent_asking_every_second(device);

    let told = |healthy: bool| json!({"platform_apps": [{"name": "ticker", "healthy": healthy}]});
    // Every read status, the first one too, names ticker and nothing else.
    read_statuses(&host, 3).await;
    for payload in host.read_statuses() {
        assert_eq!(payload, told(true));
    }

    // The health check of ticker's container fails from now on.
    device
        .stand_ins()
        .answer("podman healthcheck run ticker", 1, "unhealthy");
    let before = host.read_statuses().len();
    // The request under way may still have read the health from before.
    read_statuses(&host, before + 3).await;
    let later = host.read_statuses();
    assert_eq!(later.last(), Some(&told(false)));
    assert_eq!(later[later.len() - 2], told(false));

    // A unit that does not run is not healthy either, whatever its check.
    device
        .stand_ins()
        .answer("podman healthcheck run ticker", 0, "");
    device
        .stand_ins()
        .answer("systemctl is-active ticker.service", 3, "inactive");
    let before = host.read_statuses().len();
    read_statuses(&host, before + 3).await;
    assert_eq!(host.read_statuses().last(), Some(&told(false)));
    assert_eq!(host.asked(), []);
}

const DAY: i64 = 24 * 60 * 60;

/// The image of `of` as a device behind the registry front is given it.
fn fronted(of: char) -> String {
    format!("{FRONT}/{}", pinned(of))
}

/// A desired state that names this OS image and the registry front whose
/// credential endpoint is at `url`.
fn behind(change: u64, url: &str, os_image: &str) -> DesiredState {
    let mut answer = kept(change, "safe", Some(os_image), &[]);
    answer["registry_host"] = json!(FRONT);
    answer["registry_credential_url"] = json!(url);
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

/// A driver on a device enrolled under `pki`, which asks for pull
/// credentials with the device's certificate, and its state directory.
fn enrolled_driver(pki: &Pki) -> (Driver, tempfile::TempDir) {
    let dir = tempfile::tempdir().expect("a directory");
    pki.enroll(dir.path());
    let credentials = Credentials::new(dir.path(), registry::system_clock());
    (
        Driver::keeping(dir.path()).with_credentials(credentials),
        dir,
    )
}

/// The payload of a stage request for `image` with the credential the
/// tests' device is issued with `password`.
fn staged_with(image: &str, password: &str) -> (Operation, Value) {
    (
        Operation::Stage,
        json!({"image": image, "credential": {"username": common::DID, "password": password}}),
    )
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_to_stage_an_image_of_the_registry_front_with_the_credential_it_asked_for() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer(200, &issued("S3cr3t-marker", now() + DAY));
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let (mut driver, dir) = enrolled_driver(&pki);

    let wanted = behind(1, &server.url, &fronted('b'));
    let first = round(&mut driver, &link, Some(&wanted)).await;

    assert_eq!(shown(&first), update("staging", &digest('b')));
    assert_eq!(host.asked(), [staged_with(&fronted('b'), "S3cr3t-marker")]);
    assert_eq!(server.asked().len(), 1);
    // The password is in no file the agent keeps, as it is or as an auth
    // file holds it.
    let kept = common::files_under(dir.path());
    assert!(!kept.is_empty(), "the agent keeps its certificate");
    let encoded = common::auth_for(FRONT, common::DID, "S3cr3t-marker")["auths"][FRONT]["auth"]
        .as_str()
        .expect("the auth file's form")
        .to_string();
    for (path, content) in kept {
        let content = String::from_utf8_lossy(&content);
        assert!(
            !content.contains("S3cr3t-marker") && !content.contains(&encoded),
            "{}",
            path.display()
        );
    }

    // An image of another registry, and any image of a desired state that
    // names no credential endpoint, is asked for as it always was.
    let elsewhere = behind(2, &server.url, &pinned('c'));
    host.tell_update(None);
    driver.taken_in();
    round(&mut driver, &link, Some(&elsewhere)).await;
    let unfronted = desired(3, "safe", Some(&fronted('d')));
    host.tell_update(None);
    driver.taken_in();
    round(&mut driver, &link, Some(&unfronted)).await;
    assert_eq!(
        host.asked()[1..],
        [
            (Operation::Stage, json!({"image": pinned('c')})),
            (Operation::Stage, json!({"image": fronted('d')})),
        ]
    );
    assert_eq!(server.asked().len(), 1);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_credential_the_front_refuses_fails_the_os_update_and_no_stage_is_asked_for() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer(401, &json!({"error": "not-enrolled"}));
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let (mut driver, _dir) = enrolled_driver(&pki);
    let wanted = behind(1, &server.url, &fronted('b'));

    for _ in 0..3 {
        let report = round(&mut driver, &link, Some(&wanted)).await;
        let said = shown(&report);
        assert_eq!(said["state"], "failed", "{said}");
        assert_eq!(said["reason"], "registry-not-enrolled", "{said}");
    }
    assert_eq!(host.asked(), []);
    // Asked once: only a desired state that is taken in gives it another
    // try.
    assert_eq!(server.asked().len(), 1);
    driver.taken_in();
    server.answer(200, &issued("issued-then", now() + DAY));
    let report = round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(shown(&report), update("staging", &digest('b')));
    assert_eq!(host.asked(), [staged_with(&fronted('b'), "issued-then")]);
    assert_eq!(server.asked().len(), 2);
}

#[tokio::test(flavor = "multi_thread")]
async fn waits_as_staging_for_a_credential_endpoint_that_gives_none_and_asks_it_every_ten_seconds()
{
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer(503, &json!({"error": "not-ready"}));
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let (mut driver, _dir) = enrolled_driver(&pki);
    let wanted = behind(1, &server.url, &fronted('b'));

    // Twelve seconds of looks: the endpoint is asked at the first and ten
    // seconds later, and the update is on its way all the while.
    let began = Instant::now();
    while began.elapsed() < Duration::from_secs(12) {
        let report = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(shown(&report), update("staging", &digest('b')));
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(host.asked(), []);
    assert_eq!(server.asked().len(), 2);

    // Once it gives one, the next time it is asked, the stage is asked for.
    server.answer(200, &issued("issued-late", now() + DAY));
    let deadline = Instant::now() + Duration::from_secs(12);
    while host.asked().is_empty() {
        assert!(Instant::now() < deadline, "no stage request in 12 s");
        round(&mut driver, &link, Some(&wanted)).await;
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(host.asked(), [staged_with(&fronted('b'), "issued-late")]);
    assert_eq!(server.asked().len(), 3);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_failed_stage_is_asked_for_again_once_an_endpoint_that_gave_no_credential_gives_one() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer_next(200, &issued("first", now() + DAY));
    server.answer(503, &json!({"error": "not-ready"}));
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let (mut driver, _dir) = enrolled_driver(&pki);
    let wanted = behind(1, &server.url, &fronted('b'));

    // The stage fails to pull, and the device takes its desired state in
    // again while the endpoint gives no credential.
    round(&mut driver, &link, Some(&wanted)).await;
    host.tell_update(Some(OsUpdate::failed(&digest('b'), "pull-failed")));
    round(&mut driver, &link, Some(&wanted)).await;
    driver.taken_in();

    // The update is on its way for as long as that lasts, not only at the
    // look that asked.
    for _ in 0..3 {
        let report = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(shown(&report), update("staging", &digest('b')));
    }
    assert_eq!(host.asked().len(), 1);
    assert_eq!(server.asked().len(), 2);

    // Once the endpoint gives one, the stage is asked for again.
    server.answer(200, &issued("second", now() + DAY));
    let deadline = Instant::now() + Duration::from_secs(12);
    while host.asked().len() < 2 {
        assert!(Instant::now() < deadline, "no second stage request in 12 s");
        round(&mut driver, &link, Some(&wanted)).await;
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(host.asked()[1], staged_with(&fronted('b'), "second"));
    assert_eq!(server.asked().len(), 3);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_stage_that_failed_to_pull_with_a_credential_is_asked_for_again_with_a_new_one() {
    let pki = Pki::new();
    let server = CredentialServer::start(&pki);
    server.answer_next(200, &issued("first", now() + DAY));
    server.answer(200, &issued("second", now() + DAY));
    let host = RecordingHost::start().await;
    let link = host.link().await;
    let (mut driver, _dir) = enrolled_driver(&pki);
    let wanted = behind(1, &server.url, &fronted('b'));

    round(&mut driver, &link, Some(&wanted)).await;
    host.tell_update(Some(OsUpdate::failed(&digest('b'), "pull-failed")));
    for _ in 0..2 {
        let failed = round(&mut driver, &link, Some(&wanted)).await;
        assert_eq!(shown(&failed)["state"], "failed");
    }
    driver.taken_in();
    round(&mut driver, &link, Some(&wanted)).await;

    assert_eq!(
        host.asked(),
        [
            staged_with(&fronted('b'), "first"),
            staged_with(&fronted('b'), "second"),
        ]
    );
    assert_eq!(server.asked().len(), 2);

    // An update that failed for another reason leaves the credential held.
    host.tell_update(Some(OsUpdate::failed(&digest('b'), "type-mismatch")));
    round(&mut driver, &link, Some(&wanted)).await;
    driver.taken_in();
    round(&mut driver, &link, Some(&wanted)).await;
    assert_eq!(host.asked().len(), 3);
    assert_eq!(host.asked()[2], staged_with(&fronted('b'), "second"));
    assert_eq!(server.asked().len(), 2);
}
