//! `host-agent` asked to stage an OS image: what it checks before anything
//! is staged, what it runs, and what read status tells of the update
//! meanwhile. The host's `bootc`, `systemctl` and `skopeo` are stand-ins
//! that record their calls.

use std::time::{Duration, Instant};

use hostlink::{Link, Operation, OsUpdate, OsUpdateState, Status};
use serde_json::{json, Value};
use testkit::{
    bootc_slot, bootc_status, wait_started, Device, Program, BOOTED_DIGEST, BOOTED_IMAGE,
    BOOTED_VERSION, ROLLBACK_DIGEST, ROLLBACK_IMAGE, ROLLBACK_VERSION,
};
use up_rust::communication::ServiceInvocationError;
use up_rust::UCode;

const HOST_AGENT: &str = env!("CARGO_BIN_EXE_host-agent");

/// The repository of every image a test asks for.
const REPOSITORY: &str = "quay.io/ns/os";

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(20);

/// A digest of 64 times one hexadecimal character.
fn digest(of: char) -> String {
    format!("sha256:{}", of.to_string().repeat(64))
}

/// The image of [`REPOSITORY`] pinned by [`digest`].
fn pinned(of: char) -> String {
    format!("{REPOSITORY}@{}", digest(of))
}

/// What `skopeo inspect` prints, on one line, for an image with these
/// labels.
fn inspected(labels: &Value) -> String {
    json!({
        "Name": REPOSITORY,
        "Architecture": "arm64",
        "Os": "linux",
        "Labels": labels,
        "Layers": ["sha256:0f"],
    })
    .to_string()
}

/// What `skopeo inspect` prints for an image built for `device_type`.
fn built_for(device_type: &str) -> String {
    inspected(&json!({"containers.bootc": "1", "device.type": device_type}))
}

/// A device whose image is of the device type `demo-a`, and whose `skopeo`
/// says the same of every image it is asked about.
fn device() -> Device {
    let host = Device::new();
    host.set_device_type("demo-a");
    host.host_stand_ins()
        .answer("skopeo inspect", 0, &built_for("demo-a"));
    host
}

/// Starts the host agent with a wait of one second before it tries a label
/// or an image again.
fn agent_that_retries_after_a_second(host: &Device) -> Program {
    let mut args = host.host_agent_args();
    args.extend(["--pull-retry-seconds".into(), "1".into()]);
    let agent = Program::start(HOST_AGENT, args, &[]);
    wait_started(&agent);
    agent
}

async fn link(device: &Device) -> Link {
    Link::connect(&device.socket())
        .await
        .expect("the link connects")
}

/// Sends a stage request with this payload and returns the answer's JSON.
async fn stage_with(link: &Link, payload: Option<&Value>) -> Result<Value, ServiceInvocationError> {
    let answer = link
        .request(Operation::Stage.resource_id(), payload, 5_000)
        .await?
        .expect("a payload");
    Ok(serde_json::from_slice(&answer.payload()).expect("JSON"))
}

/// Sends a stage request for `image`.
async fn stage(link: &Link, image: &str) -> Result<Value, ServiceInvocationError> {
    stage_with(link, Some(&json!({"image": image}))).await
}

async fn status(link: &Link) -> Status {
    link.read_status().await.expect("a status")
}

/// Reads the status until its OS update is in `state`, for at most `limit`,
/// and returns that update.
async fn update_in(link: &Link, state: OsUpdateState, limit: Duration) -> OsUpdate {
    let deadline = Instant::now() + limit;
    loop {
        let update = status(link).await.os_update;
        match update {
            Some(update) if update.state == state => return update,
            _ if Instant::now() >= deadline => {
                panic!("the OS update is {update:?} after {limit:?}, not {state:?}")
            }
            _ => tokio::time::sleep(POLL).await,
        }
    }
}

/// The calls of the host's stand-ins so far that begin with `call`.
fn calls(host: &Device, call: &str) -> Vec<String> {
    host.host_stand_ins()
        .calls()
        .into_iter()
        .filter(|made| made == call || made.starts_with(&format!("{call} ")))
        .collect()
}

/// When each of the first `count` calls that begin with `call` was seen,
/// waiting at most `limit` for them.
async fn seen(host: &Device, call: &str, count: usize, limit: Duration) -> Vec<Instant> {
    let deadline = Instant::now() + limit;
    let mut seen = Vec::new();
    while seen.len() < count {
        let made = calls(host, call).len();
        while seen.len() < made.min(count) {
            seen.push(Instant::now());
        }
        assert!(
            Instant::now() < deadline,
            "{} calls of {call:?} after {limit:?}, not {count}",
            seen.len()
        );
        tokio::time::sleep(POLL).await;
    }
    seen
}

/// The lines the agent logged with the event `refused` and this reason.
fn refusals(agent: &Program, reason: &str) -> Vec<Value> {
    agent
        .stderr()
        .iter()
        .filter_map(|line| serde_json::from_str::<Value>(&line.text).ok())
        .filter(|line| line["event"] == "refused" && line["reason"] == reason)
        .collect()
}

#[tokio::test(flavor = "multi_thread")]
async fn stages_a_pinned_image_of_the_booted_device_type_beside_the_booted_one() {
    let host = device();
    host.host_stand_ins()
        .answer_after("bootc switch", Duration::from_secs(1), 0, "");
    let _agent = host.host_agent();
    let link = link(&host).await;
    let before = status(&link).await;
    assert_eq!(before.os_update, None);

    let asked = Instant::now();
    let answer = stage(&link, &pinned('b')).await.expect("an answer");
    assert!(
        asked.elapsed() < Duration::from_secs(1),
        "answered after {:?}",
        asked.elapsed()
    );
    assert_eq!(answer, json!({"state": "Staging", "digest": digest('b')}));

    // While the image is pulled the status says so, and the OS images are
    // the ones from before.
    let staging = status(&link).await;
    assert_eq!(
        staging.os_update,
        Some(OsUpdate::new(OsUpdateState::Staging, &digest('b')))
    );
    assert_eq!(staging.os, before.os);

    let ready = update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    assert_eq!(
        ready,
        OsUpdate::new(OsUpdateState::ReadyToActivate, &digest('b'))
    );

    // bootc now names the image as the staged one, beside the booted one.
    let booted = bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION);
    let staged = bootc_slot(&pinned('b'), &digest('b'), "3.0");
    let rollback = bootc_slot(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION);
    host.host_stand_ins().answer(
        "bootc status",
        0,
        &bootc_status(&booted, &staged, &rollback).to_string(),
    );
    let answer = link
        .request(Operation::ReadStatus.resource_id(), None, 5_000)
        .await
        .expect("an answer")
        .expect("a payload");
    let read: Value = serde_json::from_slice(&answer.payload()).expect("JSON");
    assert_eq!(
        read["os_update"],
        json!({"state": "ReadyToActivate", "digest": digest('b')})
    );
    assert_eq!(
        read["os"]["booted"],
        json!({"image": BOOTED_IMAGE, "digest": BOOTED_DIGEST, "version": BOOTED_VERSION})
    );
    assert_eq!(read["os"]["staged"]["digest"], digest('b'));

    // The label was read once and the image staged once, each with the
    // reference as it was asked for, and nothing asked for a reboot.
    assert_eq!(
        calls(&host, "skopeo"),
        [format!("skopeo inspect docker://{}", pinned('b'))]
    );
    assert_eq!(
        calls(&host, "bootc switch"),
        [format!("bootc switch {}", pinned('b'))]
    );
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json"
                || call == "systemctl is-active qm.service"
                || call.starts_with("skopeo inspect ")
                || call.starts_with("bootc switch "),
            "the agent ran {call:?}"
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_a_stage_request_whose_image_is_not_pinned_by_digest_and_runs_nothing() {
    let hex = "ab".repeat(32);
    let images = [
        format!("{REPOSITORY}:latest"),
        REPOSITORY.to_string(),
        format!("{REPOSITORY}@sha256:abc"),
        format!("{REPOSITORY}@md5:{}", "ab".repeat(16)),
        String::new(),
        format!("@sha256:{hex}"),
        format!("{REPOSITORY}@sha256:{}g", &hex[1..]),
        format!("{REPOSITORY}@sha256:{hex}0"),
        format!("{REPOSITORY}@sha256:{}", hex.to_uppercase()),
        format!("{REPOSITORY}:1@sha256:{hex} --help"),
        format!("{REPOSITORY} x@sha256:{hex}"),
        // What a program would read as an option of its own.
        format!("--help@sha256:{hex}"),
    ];
    let mut payloads: Vec<Option<Value>> = images
        .iter()
        .map(|image| Some(json!({"image": image})))
        .collect();
    // A payload that names no image names none that is pinned.
    payloads.extend([
        None,
        Some(json!({})),
        Some(json!({"image": 5})),
        Some(json!({"image": null})),
        Some(json!(pinned('b'))),
        Some(json!([pinned('b')])),
    ]);

    let host = device();
    let agent = host.host_agent();
    let link = link(&host).await;

    // Once before anything was staged, and once with an image staged.
    for staged_before in [false, true] {
        if staged_before {
            stage(&link, &pinned('b')).await.expect("an answer");
            update_in(
                &link,
                OsUpdateState::ReadyToActivate,
                Duration::from_secs(5),
            )
            .await;
        }
        let before = status(&link).await;
        let refused_before = refusals(&agent, "not-pinned").len();
        host.host_stand_ins().forget_calls();

        for payload in &payloads {
            match stage_with(&link, payload.as_ref()).await {
                Err(ServiceInvocationError::InvalidArgument(message)) => {
                    assert_eq!(message, "not-pinned", "{payload:?}");
                }
                other => panic!("{payload:?}: {other:?}"),
            }
        }
        // Nothing was run, not even later.
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert_eq!(
            host.host_stand_ins().calls(),
            Vec::<String>::new(),
            "staged before: {staged_before}"
        );
        assert_eq!(
            refusals(&agent, "not-pinned").len() - refused_before,
            payloads.len(),
            "{:?}",
            agent.stderr()
        );
        assert_eq!(
            status(&link).await,
            before,
            "staged before: {staged_before}"
        );
        assert_eq!(before.os_update.is_some(), staged_before);
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn fails_an_image_that_is_not_of_the_booted_device_type_without_staging_it() {
    let cases = [
        (
            "an image of another device type",
            Some("demo-a"),
            built_for("demo-b"),
            json!("demo-b"),
        ),
        (
            "an image without the label",
            Some("demo-a"),
            inspected(&json!({"containers.bootc": "1"})),
            json!(null),
        ),
        (
            "an image without labels",
            Some("demo-a"),
            inspected(&json!(null)),
            json!(null),
        ),
        (
            "a host that does not know its own device type",
            None,
            built_for("demo-a"),
            json!(null),
        ),
    ];
    for (case, device_type, skopeo_prints, image_device_type) in cases {
        let host = Device::new();
        if let Some(name) = device_type {
            host.set_device_type(name);
        }
        host.host_stand_ins()
            .answer("skopeo inspect", 0, &skopeo_prints);
        let agent = host.host_agent();
        let link = link(&host).await;
        let before = status(&link).await;

        let answer = stage(&link, &pinned('b')).await.expect("an answer");
        assert_eq!(
            answer,
            json!({"state": "Staging", "digest": digest('b')}),
            "{case}"
        );
        let failed = update_in(&link, OsUpdateState::Failed, Duration::from_secs(5)).await;
        assert_eq!(
            failed,
            OsUpdate::failed(&digest('b'), "type-mismatch"),
            "{case}"
        );
        assert_eq!(calls(&host, "bootc switch"), Vec::<String>::new(), "{case}");
        assert_eq!(status(&link).await.os, before.os, "{case}");

        // The refusal names both device types.
        let logged = refusals(&agent, "type-mismatch");
        assert_eq!(logged.len(), 1, "{case}: {:?}", agent.stderr());
        assert_eq!(logged[0]["device_type"], json!(device_type), "{case}");
        assert_eq!(logged[0]["image_device_type"], image_device_type, "{case}");
        assert_eq!(logged[0]["digest"], digest('b'), "{case}");

        // Asked for the same image again, it answers what it found and
        // does not look at the image again.
        let looked = calls(&host, "skopeo").len();
        let again = stage(&link, &pinned('b')).await.expect("an answer");
        assert_eq!(
            again,
            json!({"state": "Failed", "digest": digest('b'), "reason": "type-mismatch"}),
            "{case}"
        );
        tokio::time::sleep(Duration::from_millis(200)).await;
        assert_eq!(calls(&host, "skopeo").len(), looked, "{case}");
        assert_eq!(calls(&host, "bootc switch"), Vec::<String>::new(), "{case}");
        assert_eq!(refusals(&agent, "type-mismatch").len(), 1, "{case}");

        // Another image is looked at.
        let other = stage(&link, &pinned('c')).await.expect("an answer");
        assert_eq!(
            other,
            json!({"state": "Staging", "digest": digest('c')}),
            "{case}"
        );
        let failed = update_in(&link, OsUpdateState::Failed, Duration::from_secs(5)).await;
        assert_eq!(
            failed,
            OsUpdate::failed(&digest('c'), "type-mismatch"),
            "{case}"
        );
        assert_eq!(calls(&host, "bootc switch"), Vec::<String>::new(), "{case}");
    }
}

/// Asserts that three calls came one wait and then two waits of a second
/// apart.
fn assert_a_second_and_two_apart(seen: &[Instant], what: &str) {
    let first = seen[1] - seen[0];
    let second = seen[2] - seen[1];
    assert!(
        (Duration::from_millis(900)..Duration::from_millis(1900)).contains(&first),
        "the second {what} came {first:?} after the first"
    );
    assert!(
        (Duration::from_millis(1900)..Duration::from_millis(3500)).contains(&second),
        "the third {what} came {second:?} after the second"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn gives_up_on_an_image_after_three_attempts_and_starts_anew_when_asked_again() {
    let host = device();
    let stand_ins = host.host_stand_ins();
    stand_ins.answer("bootc switch", 1, "");
    let _agent = agent_that_retries_after_a_second(&host);
    let link = link(&host).await;
    let before = status(&link).await;

    // An image that cannot be pulled.
    let answer = stage(&link, &pinned('b')).await.expect("an answer");
    assert_eq!(answer, json!({"state": "Staging", "digest": digest('b')}));
    let switches = seen(&host, "bootc switch", 3, Duration::from_secs(8)).await;
    assert_a_second_and_two_apart(&switches, "bootc switch");
    let failed = update_in(&link, OsUpdateState::Failed, Duration::from_secs(3)).await;
    assert_eq!(failed, OsUpdate::failed(&digest('b'), "pull-failed"));
    assert_eq!(
        calls(&host, "bootc switch"),
        vec![format!("bootc switch {}", pinned('b')); 3]
    );
    assert_eq!(calls(&host, "skopeo").len(), 1);
    assert_eq!(status(&link).await.os, before.os);

    // The same image, asked for again, is tried anew; now its label cannot
    // be read, and nothing is pulled.
    stand_ins.answer("skopeo inspect", 1, "");
    stand_ins.forget_calls();
    let answer = stage(&link, &pinned('b')).await.expect("an answer");
    assert_eq!(answer, json!({"state": "Staging", "digest": digest('b')}));
    let inspections = seen(&host, "skopeo inspect", 3, Duration::from_secs(8)).await;
    assert_a_second_and_two_apart(&inspections, "skopeo inspect");
    let failed = update_in(&link, OsUpdateState::Failed, Duration::from_secs(3)).await;
    assert_eq!(failed, OsUpdate::failed(&digest('b'), "pull-failed"));
    assert_eq!(calls(&host, "skopeo").len(), 3);
    assert_eq!(calls(&host, "bootc switch"), Vec::<String>::new());
    assert_eq!(status(&link).await.os, before.os);

    // Once the registry answers, the same image is staged.
    stand_ins.answer("skopeo inspect", 0, &built_for("demo-a"));
    stand_ins.answer("bootc switch", 0, "");
    stand_ins.forget_calls();
    let answer = stage(&link, &pinned('b')).await.expect("an answer");
    assert_eq!(answer, json!({"state": "Staging", "digest": digest('b')}));
    let ready = update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    assert_eq!(
        ready,
        OsUpdate::new(OsUpdateState::ReadyToActivate, &digest('b'))
    );
    assert_eq!(calls(&host, "skopeo").len(), 1);
    assert_eq!(calls(&host, "bootc switch").len(), 1);
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_a_repeated_stage_request_with_its_state_and_refuses_another_image_while_staging() {
    let host = device();
    host.host_stand_ins()
        .answer_after("bootc switch", Duration::from_secs(1), 0, "");
    let agent = host.host_agent();
    let link = link(&host).await;

    let staging = json!({"state": "Staging", "digest": digest('b')});
    assert_eq!(
        stage(&link, &pinned('b')).await.expect("an answer"),
        staging
    );
    seen(&host, "bootc switch", 1, Duration::from_secs(5)).await;

    // While bootc pulls: the same image is answered with where it stands,
    // another one is refused.
    for _ in 0..2 {
        assert_eq!(
            stage(&link, &pinned('b')).await.expect("an answer"),
            staging
        );
    }
    match stage(&link, &pinned('c')).await {
        Err(ServiceInvocationError::RpcError(refusal)) => {
            assert_eq!(refusal.get_code(), UCode::ABORTED);
            assert_eq!(refusal.get_message(), "busy");
        }
        other => panic!("another image while staging: {other:?}"),
    }
    assert_eq!(refusals(&agent, "busy").len(), 1, "{:?}", agent.stderr());
    assert_eq!(
        status(&link).await.os_update,
        Some(OsUpdate::new(OsUpdateState::Staging, &digest('b')))
    );

    update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    assert_eq!(
        stage(&link, &pinned('b')).await.expect("an answer"),
        json!({"state": "ReadyToActivate", "digest": digest('b')})
    );
    tokio::time::sleep(Duration::from_millis(200)).await;
    assert_eq!(
        calls(&host, "bootc switch"),
        [format!("bootc switch {}", pinned('b'))]
    );
    assert_eq!(calls(&host, "skopeo").len(), 1);

    // Once the image is staged, another one is accepted and takes its
    // place.
    assert_eq!(
        stage(&link, &pinned('c')).await.expect("an answer"),
        json!({"state": "Staging", "digest": digest('c')})
    );
    let ready = update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    assert_eq!(
        ready,
        OsUpdate::new(OsUpdateState::ReadyToActivate, &digest('c'))
    );
    assert_eq!(
        calls(&host, "bootc switch"),
        [
            format!("bootc switch {}", pinned('b')),
            format!("bootc switch {}", pinned('c'))
        ]
    );
}
