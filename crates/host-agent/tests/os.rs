//! `host-agent` asked to stage an OS image, to activate it and to roll
//! back: what it checks before anything is staged, what it runs, what it
//! keeps in its state file before a reboot, what it does with that file when
//! it starts again, and what read status tells of the update meanwhile. The
//! host's `bootc`, `systemctl` and `skopeo` are stand-ins that record their
//! calls, and a reboot is the call of `systemctl reboot`: the test then
//! stops the host agent, changes the id of the host's boot and what
//! `bootc status` names as booted, and starts it again. A stand-in does not
//! change what it prints by itself: after a call that changes the host's
//! slots, the test says what `bootc status` names from then on.

use std::path::Path;
use std::time::{Duration, Instant};

use hostlink::{
    Dropped, Link, MetricsState, Operation, OsUpdate, OsUpdateState, PlatformApp, Status,
};
use serde_json::{json, Value};
use testkit::{
    bootc_slot, bootc_status, calls, demo_a_device, digest, pinned, wait_started, Device, Program,
    BOOTED_DIGEST, BOOTED_IMAGE, BOOTED_VERSION, REPOSITORY, ROLLBACK_DIGEST, ROLLBACK_IMAGE,
    ROLLBACK_VERSION, SIGTERM,
};
use up_rust::communication::ServiceInvocationError;
use up_rust::UCode;

const HOST_AGENT: &str = env!("CARGO_BIN_EXE_host-agent");

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(20);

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
    let host = demo_a_device();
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
    assert_eq!(answer, json!({"state": "staging", "digest": digest('b')}));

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
        json!({"state": "ready-to-activate", "digest": digest('b')})
    );
    assert_eq!(
        read["os"]["booted"],
        json!({"image": BOOTED_IMAGE, "digest": BOOTED_DIGEST, "version": BOOTED_VERSION})
    );
    assert_eq!(read["os"]["staged"]["digest"], digest('b'));

    // The label was read once and the image staged once, each with the
    // reference as it was asked for, and nothing asked for a reboot. The
    // label is read without the repository's tags: a registry that serves
    // pulls alone, as the registry front does, refuses to list them.
    assert_eq!(
        calls(&host, "skopeo"),
        [format!("skopeo inspect --no-tags docker://{}", pinned('b'))]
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

    let host = demo_a_device();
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
            json!({"state": "staging", "digest": digest('b')}),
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
            json!({"state": "failed", "digest": digest('b'), "reason": "type-mismatch"}),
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
            json!({"state": "staging", "digest": digest('c')}),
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
    let host = demo_a_device();
    let stand_ins = host.host_stand_ins();
    stand_ins.answer("bootc switch", 1, "");
    let _agent = agent_that_retries_after_a_second(&host);
    let link = link(&host).await;
    let before = status(&link).await;

    // An image that cannot be pulled.
    let answer = stage(&link, &pinned('b')).await.expect("an answer");
    assert_eq!(answer, json!({"state": "staging", "digest": digest('b')}));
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
    assert_eq!(answer, json!({"state": "staging", "digest": digest('b')}));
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
    assert_eq!(answer, json!({"state": "staging", "digest": digest('b')}));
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

/// The lines the agent logged with this event.
fn logged(agent: &Program, event: &str) -> Vec<Value> {
    agent
        .stderr()
        .iter()
        .filter_map(|line| serde_json::from_str::<Value>(&line.text).ok())
        .filter(|line| line["event"] == event)
        .collect()
}

#[tokio::test(flavor = "multi_thread")]
async fn logs_what_bootc_wrote_to_its_standard_error_when_a_switch_failed() {
    let host = demo_a_device();
    let booted = bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION);
    let error = "error: Switching: Cannot switch between aboot and non-aboot boot layouts";
    host.set_bootc(&format!(
        "#!/bin/sh\nif [ \"$1\" = switch ]; then\n  echo 'Fetching image' >&2\n  echo '{error}' >&2\n  exit 1\nfi\ncat <<'END_OF_ANSWER'\n{}\nEND_OF_ANSWER\n",
        bootc_status(&booted, &Value::Null, &Value::Null)
    ));
    let agent = agent_that_retries_after_a_second(&host);
    let link = link(&host).await;

    stage(&link, &pinned('b')).await.expect("an answer");
    let failed = update_in(&link, OsUpdateState::Failed, Duration::from_secs(8)).await;
    assert_eq!(failed, OsUpdate::failed(&digest('b'), "pull-failed"));

    let failures = logged(&agent, "program-failed");
    assert_eq!(failures.len(), 3, "{:?}", agent.stderr());
    for failure in &failures {
        assert_eq!(failure["level"], "warn");
        assert_eq!(failure["program"], json!(host.bootc()));
        assert_eq!(failure["args"], json!(["switch", pinned('b')]));
        assert_eq!(failure["code"], 1);
        assert_eq!(failure["stderr"], format!("Fetching image\n{error}"));
    }
    // Each comes before the line that tells what became of the attempt.
    let events: Vec<Value> = agent
        .stderr()
        .iter()
        .filter_map(|line| serde_json::from_str::<Value>(&line.text).ok())
        .map(|line| line["event"].clone())
        .filter(|event| {
            event
                .as_str()
                .is_some_and(|e| e.starts_with("stage-") || e == "program-failed")
        })
        .collect();
    assert_eq!(
        events,
        json!([
            "program-failed",
            "stage-retry",
            "program-failed",
            "stage-retry",
            "program-failed",
            "stage-failed"
        ])
        .as_array()
        .expect("an array")
        .clone()
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_a_repeated_stage_request_with_its_state_and_refuses_another_image_while_staging() {
    let host = demo_a_device();
    host.host_stand_ins()
        .answer_after("bootc switch", Duration::from_secs(1), 0, "");
    let agent = host.host_agent();
    let link = link(&host).await;

    let staging = json!({"state": "staging", "digest": digest('b')});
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
        json!({"state": "ready-to-activate", "digest": digest('b')})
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
        json!({"state": "staging", "digest": digest('c')})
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

/// The host agent's state file.
fn state_file(host: &Device) -> std::path::PathBuf {
    host.host_state_dir().join("os-update.json")
}

/// What the state file holds.
fn kept(host: &Device) -> Value {
    let text = std::fs::read_to_string(state_file(host)).expect("the state file");
    serde_json::from_str(&text).expect("JSON")
}

/// Writes the state file, as a host agent that ran before left it.
fn keep(host: &Device, kept: &Value) {
    std::fs::create_dir_all(host.host_state_dir()).expect("the state directory");
    std::fs::write(state_file(host), kept.to_string()).expect("the state file");
}

/// What the state file holds once the host agent was about to boot the
/// image of `digest` from the image a new device has booted, in the boot
/// the device is in now.
fn about_to_boot(host: &Device, digest: &str) -> Value {
    json!({
        "pending": {
            "digest": digest,
            "booted_digest": BOOTED_DIGEST,
            "boot_id": host.boot_id(),
        },
        "rolled_back": null,
    })
}

/// What the state file holds once the host agent has queued the image of
/// `digest` for the next boot, from the image a new device has booted, in
/// the boot the device is in now, and was not asked to boot it.
fn queued_for_the_next_boot(host: &Device, digest: &str) -> Value {
    json!({
        "pending": null,
        "rolled_back": null,
        "staged": {
            "digest": digest,
            "booted_digest": BOOTED_DIGEST,
            "boot_id": host.boot_id(),
        },
    })
}

/// The slot of bootc's status that holds the image a test asked for.
fn asked_slot(of: char) -> Value {
    bootc_slot(&pinned(of), &digest(of), "3.0")
}

/// The slot of bootc's status that holds the image a new device has booted.
fn first_slot() -> Value {
    bootc_slot(BOOTED_IMAGE, BOOTED_DIGEST, BOOTED_VERSION)
}

/// Makes the host's `bootc status` name these two images and none staged:
/// what a reboot changes.
fn boots(host: &Device, booted: &Value, rollback: &Value) {
    host.host_stand_ins().answer(
        "bootc status",
        0,
        &bootc_status(booted, &Value::Null, rollback).to_string(),
    );
}

/// Where [`systemctl_that_copies_the_state_file`] leaves its copy.
fn at_the_reboot(host: &Device) -> Value {
    let text = std::fs::read_to_string(host.path("at-the-reboot.json"))
        .expect("the state file as it was when the reboot was asked for");
    serde_json::from_str(&text).expect("JSON")
}

/// Makes the host's `systemctl` a script that records its calls as the
/// stand-in does, says `said` of QM, and, asked to reboot, first copies the
/// state file as it is at that moment.
fn systemctl_that_copies_the_state_file(host: &Device, said: &str) {
    let code = if said == "active" { 0 } else { 3 };
    host.set_systemctl(&format!(
        "#!/bin/sh\n\
         dir=$(dirname \"$0\")\n\
         if [ \"$1\" = reboot ]; then cp '{}' '{}'; fi\n\
         printf '%s\\n' \"systemctl $*\" >>\"$dir/.calls\"\n\
         if [ \"$1\" = is-active ]; then echo '{said}'; exit {code}; fi\n\
         exit 0\n",
        state_file(host).display(),
        host.path("at-the-reboot.json").display(),
    ));
}

/// Starts the host agent with this many seconds for its check after a
/// reboot.
fn agent_that_checks_for(host: &Device, seconds: u32) -> Program {
    let mut args = host.host_agent_args();
    args.extend([
        "--post-boot-timeout-seconds".into(),
        seconds.to_string().into(),
    ]);
    let agent = Program::start(HOST_AGENT, args, &[]);
    wait_started(&agent);
    agent
}

/// Ends the host agent, as a reboot does.
fn stop(mut agent: Program) {
    agent.signal(SIGTERM);
    assert_eq!(
        agent.exit_code(Duration::from_secs(5)),
        Some(0),
        "{:?}",
        agent.stderr()
    );
}

/// Sends a read status with this payload and returns the answer's JSON.
async fn read(link: &Link, payload: Option<&Value>) -> Value {
    let answer = link
        .request(Operation::ReadStatus.resource_id(), payload, 5_000)
        .await
        .expect("an answer")
        .expect("a payload");
    serde_json::from_slice(&answer.payload()).expect("JSON")
}

fn app(name: &str, healthy: bool) -> PlatformApp {
    PlatformApp {
        name: name.into(),
        healthy,
    }
}

/// Stages the image of `of` and waits until it is ready to activate.
async fn staged(link: &Link, of: char) {
    link.stage(&pinned(of)).await.expect("an answer");
    update_in(link, OsUpdateState::ReadyToActivate, Duration::from_secs(5)).await;
}

/// As [`update_in`], telling `apps` with every read status.
async fn update_in_telling(
    link: &Link,
    apps: &[PlatformApp],
    state: OsUpdateState,
    limit: Duration,
) -> OsUpdate {
    let deadline = Instant::now() + limit;
    loop {
        let update = link
            .read_status_with(apps)
            .await
            .expect("a status")
            .os_update;
        match update {
            Some(update) if update.state == state => return update,
            _ if Instant::now() >= deadline => {
                panic!("the OS update is {update:?} after {limit:?}, not {state:?}")
            }
            _ => tokio::time::sleep(POLL).await,
        }
    }
}

/// Asserts that the answer is the refusal `FAILED_PRECONDITION` with this
/// message.
fn assert_precondition<T: std::fmt::Debug>(
    answer: Result<T, ServiceInvocationError>,
    message: &str,
    case: &str,
) {
    match answer {
        Err(ServiceInvocationError::FailedPrecondition(said)) => {
            assert_eq!(said, message, "{case}");
        }
        other => panic!("{case}: {other:?}"),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn records_the_digest_it_is_about_to_boot_answers_and_then_asks_for_the_reboot() {
    let host = demo_a_device();
    systemctl_that_copies_the_state_file(&host, "active");
    let _agent = host.host_agent();
    let link = link(&host).await;
    staged(&link, 'b').await;
    // Before the activation the file names the image as queued, and not as
    // one the host agent is about to boot.
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));

    let answer = link
        .request(
            Operation::Activate.resource_id(),
            Some(&json!({"digest": digest('b')})),
            5_000,
        )
        .await
        .expect("an answer")
        .expect("a payload");
    let answer: Value = serde_json::from_slice(&answer.payload()).expect("JSON");
    assert_eq!(
        answer,
        json!({"state": "activating", "digest": digest('b')})
    );

    // When the reboot was asked for, the file already named the image to
    // boot and the one booted before.
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    assert_eq!(at_the_reboot(&host), about_to_boot(&host, &digest('b')));
    assert_eq!(kept(&host), about_to_boot(&host, &digest('b')));
    assert_eq!(
        status(&link).await.os_update,
        Some(OsUpdate::new(OsUpdateState::Activating, &digest('b')))
    );

    // Asked again, it answers the same and asks for no second reboot.
    let again = link.activate(&digest('b')).await.expect("an answer");
    assert_eq!(
        again,
        OsUpdate::new(OsUpdateState::Activating, &digest('b'))
    );
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "systemctl reboot"), ["systemctl reboot"]);
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_to_activate_a_digest_that_is_not_ready_and_neither_reboots_nor_writes() {
    let host = demo_a_device();
    host.host_stand_ins()
        .answer_after("bootc switch", Duration::from_secs(1), 0, "");
    let agent = host.host_agent();
    let link = link(&host).await;
    let activate = |payload: Option<Value>| {
        let link = &link;
        async move {
            link.request(Operation::Activate.resource_id(), payload.as_ref(), 5_000)
                .await
        }
    };

    // Nothing is staged.
    assert_precondition(link.activate(&digest('b')).await, "not-staged", "nothing");
    // A request that names no digest names none that is staged.
    for payload in [
        None,
        Some(json!({})),
        Some(json!({"digest": 5})),
        Some(json!({"image": pinned('b')})),
        Some(json!(digest('b'))),
    ] {
        let case = format!("{payload:?}");
        assert_precondition(activate(payload).await, "not-staged", &case);
    }

    // The digest is still being staged.
    link.stage(&pinned('b')).await.expect("an answer");
    seen(&host, "bootc switch", 1, Duration::from_secs(5)).await;
    assert_precondition(link.activate(&digest('b')).await, "not-staged", "staging");
    assert_eq!(
        status(&link).await.os_update,
        Some(OsUpdate::new(OsUpdateState::Staging, &digest('b')))
    );

    // Another digest than the one that is ready.
    let ready = update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    assert_precondition(link.activate(&digest('c')).await, "not-staged", "another");
    assert_precondition(activate(None).await, "not-staged", "no digest while ready");
    assert_eq!(status(&link).await.os_update, Some(ready));

    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
    // The file names the image as queued, which the stage request wrote;
    // no refusal made it one the host agent is about to boot.
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));
    assert_eq!(
        refusals(&agent, "not-staged").len(),
        9,
        "{:?}",
        agent.stderr()
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_updated_once_qm_runs_its_agent_asked_and_every_platform_app_is_healthy() {
    let host = demo_a_device();
    let agent = host.host_agent();
    let asking = link(&host).await;
    staged(&asking, 'b').await;
    asking.activate(&digest('b')).await.expect("an answer");
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    drop(asking);
    stop(agent);

    // The reboot: the new image is the booted one, the one from before the
    // rollback.
    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    host.host_stand_ins().forget_calls();
    let _agent = agent_that_checks_for(&host, 5);
    let link = link(&host).await;

    // Until the check has passed the update is still under way: the answer
    // to the first request, which tells the apps, says so.
    let apps = [app("ticker", true)];
    let first = link.read_status_with(&apps).await.expect("a status");
    assert_eq!(
        first.os_update,
        Some(OsUpdate::new(OsUpdateState::Activating, &digest('b')))
    );
    let updated =
        update_in_telling(&link, &apps, OsUpdateState::Updated, Duration::from_secs(5)).await;
    assert_eq!(updated, OsUpdate::new(OsUpdateState::Updated, &digest('b')));

    // Nothing is pending any more, the image from before is the one to
    // roll back to, and nothing was rolled back or rebooted.
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    let read = read(&link, None).await;
    assert_eq!(
        read["os_update"],
        json!({"state": "updated", "digest": digest('b')})
    );
    assert_eq!(read["os"]["booted"]["digest"], digest('b'));
    assert_eq!(read["os"]["rollback"]["digest"], BOOTED_DIGEST);
    assert_eq!(read["rolled_back_digest"], Value::Null);
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_updated_on_an_image_without_qm_once_its_agent_asked_and_its_apps_are_healthy() {
    // The host agent was about to boot the image, it is the booted one, and
    // the image has no QM: systemctl calls every unit failed.
    let host = demo_a_device();
    host.set_qm("off");
    keep(&host, &about_to_boot(&host, &digest('b')));
    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    systemctl_that_copies_the_state_file(&host, "failed");
    let _agent = agent_that_checks_for(&host, 5);
    let link = link(&host).await;

    let apps = [app("ticker", true)];
    let updated =
        update_in_telling(&link, &apps, OsUpdateState::Updated, Duration::from_secs(5)).await;
    assert_eq!(updated, OsUpdate::new(OsUpdateState::Updated, &digest('b')));
    assert_eq!(read(&link, None).await["qm"], "absent");
    assert_eq!(
        calls(&host, "systemctl is-active qm.service"),
        Vec::<String>::new()
    );
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
}

/// The calls of the host's stand-ins so far that name a unit of Performance
/// Co-Pilot.
fn performance_co_pilot_calls(host: &Device) -> Vec<String> {
    host.host_stand_ins()
        .calls()
        .into_iter()
        .filter(|call| {
            call.split(' ')
                .any(|arg| arg == "pmcd.service" || arg == "pmlogger.service")
        })
        .collect()
}

/// Asserts that the host agent asked the host's systemctl of Performance
/// Co-Pilot's units whether the logger is active, and nothing else.
fn asked_only_whether_the_logger_is_active(host: &Device, case: &str) {
    let asked = performance_co_pilot_calls(host);
    assert!(
        !asked.is_empty(),
        "{case}: the host agent never asked for the logger: {:?}",
        host.host_stand_ins().calls()
    );
    for call in &asked {
        assert_eq!(call, "systemctl is-active pmlogger.service", "{case}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_updated_and_the_hosts_metrics_inactive_when_the_hosts_logger_failed() {
    // An image built with host metrics, whose logger did not start.
    let host = demo_a_device();
    host.set_host_metrics("on");
    host.host_stand_ins()
        .answer("systemctl is-active pmlogger.service", 3, "failed");
    let agent = host.host_agent();
    let asking = link(&host).await;
    staged(&asking, 'b').await;
    asking.activate(&digest('b')).await.expect("an answer");
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    drop(asking);
    stop(agent);

    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    host.host_stand_ins().forget_calls();
    let _agent = agent_that_checks_for(&host, 5);
    let link = link(&host).await;

    // The check after the reboot passes as on an image without host
    // metrics: QM runs, its agent asks, its apps are healthy.
    let apps = [app("ticker", true)];
    let updated =
        update_in_telling(&link, &apps, OsUpdateState::Updated, Duration::from_secs(5)).await;
    assert_eq!(updated, OsUpdate::new(OsUpdateState::Updated, &digest('b')));
    assert!(updated.failed_checks.is_empty(), "{updated:?}");
    let status = link.read_status_with(&apps).await.expect("a status");
    assert_eq!(status.metrics.state, MetricsState::Inactive);
    assert_eq!(status.rolled_back_digest, None);
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
    // What read status says comes of the failed logger.
    asked_only_whether_the_logger_is_active(&host, "after the update");
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_the_hosts_logger_only_whether_it_is_active_across_an_update_a_rollback_and_a_drop() {
    let host = demo_a_device();
    host.set_host_metrics("on");
    host.host_stand_ins()
        .answer("systemctl is-active pmlogger.service", 0, "active");
    let agent = host.host_agent();
    let asking = link(&host).await;

    // A stage, and an activation with its reboot.
    staged(&asking, 'b').await;
    assert_eq!(status(&asking).await.metrics.state, MetricsState::Active);
    asking.activate(&digest('b')).await.expect("an answer");
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    drop(asking);
    stop(agent);

    // The check after the reboot.
    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    let agent = agent_that_checks_for(&host, 5);
    let link = link(&host).await;
    let apps = [app("ticker", true)];
    update_in_telling(&link, &apps, OsUpdateState::Updated, Duration::from_secs(5)).await;

    // A rollback, queued, and dropped again.
    assert_eq!(
        link.roll_back().await.expect("an answer"),
        OsUpdate::new(OsUpdateState::ReadyToActivate, BOOTED_DIGEST)
    );
    let mut queued = bootc_status(&asked_slot('b'), &Value::Null, &first_slot());
    queued["status"]["rollbackQueued"] = json!(true);
    host.host_stand_ins()
        .answer("bootc status", 0, &queued.to_string());
    assert_eq!(
        link.drop_queued().await.expect("an answer"),
        Dropped {
            digest: Some(BOOTED_DIGEST.into())
        }
    );
    assert_eq!(status(&link).await.metrics.state, MetricsState::Active);
    drop(link);
    stop(agent);

    asked_only_whether_the_logger_is_active(&host, "across the update");
    // Of systemctl nothing was asked for but the units' states and the
    // reboot: no unit was started, stopped, restarted or enabled.
    for call in calls(&host, "systemctl") {
        assert!(
            call.starts_with("systemctl is-active ") || call == "systemctl reboot",
            "the host agent ran {call:?}"
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_every_read_status_alike_whatever_its_payload_and_writes_nothing() {
    let host = demo_a_device();
    let _agent = host.host_agent();
    let link = link(&host).await;
    let before = host.files();

    let payloads = [
        None,
        Some(json!({"platform_apps": [
            {"name": "ticker", "healthy": true},
            {"name": "clock", "healthy": false},
        ]})),
        Some(json!({"platform_apps": []})),
        Some(json!({"run": "touch /tmp/owned", "image": pinned('b'), "digest": digest('b')})),
        Some(json!({"platform_apps": "ticker"})),
        Some(json!({"platform_apps": [{"name": 5}, "ticker", null]})),
        Some(json!(["platform_apps"])),
    ];
    let mut answers = Vec::new();
    for payload in &payloads {
        answers.push(read(&link, payload.as_ref()).await);
    }
    for (payload, answer) in payloads.iter().zip(&answers) {
        let keys: Vec<&str> = answer
            .as_object()
            .expect("an object")
            .keys()
            .map(String::as_str)
            .collect();
        assert_eq!(
            keys,
            [
                "architecture",
                "device_type",
                "did",
                "metrics",
                "os",
                "os_update",
                "qm",
                "rolled_back_digest"
            ],
            "{payload:?}"
        );
        assert_eq!(answer, &answers[0], "{payload:?}");
    }
    assert_eq!(answers[0]["os_update"], Value::Null);
    assert_eq!(answers[0]["rolled_back_digest"], Value::Null);

    // No payload made the host agent write a file or run anything but the
    // two questions of a status.
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(host.files(), before, "the agent changed its directory");
    assert!(
        !host.host_state_dir().exists(),
        "a state directory was made"
    );
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json" || call == "systemctl is-active qm.service",
            "the agent ran {call:?}"
        );
    }
}

/// One image that does not pass the check after its reboot: what QM's
/// `systemctl` says, what the app agent tells, if it asks at all, and the one
/// check that fails.
async fn leaves_an_image_that_fails(
    said: &'static str,
    told: Option<Vec<PlatformApp>>,
    check: &'static str,
) {
    // The host agent was about to boot the image, and it is the booted one.
    let host = demo_a_device();
    keep(&host, &about_to_boot(&host, &digest('b')));
    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    systemctl_that_copies_the_state_file(&host, said);
    let started = Instant::now();
    let agent = agent_that_checks_for(&host, 2);
    if let Some(apps) = &told {
        let link = link(&host).await;
        let status = link.read_status_with(apps).await.expect("a status");
        assert_eq!(
            status.os_update,
            Some(OsUpdate::new(OsUpdateState::Activating, &digest('b'))),
            "{check}"
        );
    }

    // When its time has ended it queues the image from before, and only
    // then asks for the reboot, with the failure already in its file.
    let rebooted = seen(&host, "systemctl reboot", 1, Duration::from_secs(10)).await;
    assert!(
        rebooted[0] - started >= Duration::from_secs(2),
        "{check}: rebooted after {:?}",
        rebooted[0] - started
    );
    let rolled_back = json!({
        "pending": null,
        "rolled_back": {
            "digest": digest('b'),
            "reason": "health-check-failed",
            "failed_checks": [check],
        },
    });
    assert_eq!(at_the_reboot(&host), rolled_back, "{check}");
    let made: Vec<String> = host
        .host_stand_ins()
        .calls()
        .into_iter()
        .filter(|call| call == "systemctl reboot" || !call.starts_with("systemctl "))
        .filter(|call| call != "bootc status --json")
        .collect();
    assert_eq!(made, ["bootc rollback", "systemctl reboot"], "{check}");
    stop(agent);

    // The reboot: the image from before is the booted one again.
    host.reboot();
    boots(&host, &first_slot(), &asked_slot('b'));
    host.host_stand_ins().forget_calls();
    let _agent = host.host_agent();
    let link = link(&host).await;
    let read = read(&link, None).await;
    assert_eq!(
        read["os_update"],
        json!({
            "state": "rolled-back",
            "digest": digest('b'),
            "reason": "health-check-failed",
            "failed_checks": [check],
        }),
        "{check}"
    );
    assert_eq!(read["rolled_back_digest"], digest('b'), "{check}");
    assert_eq!(kept(&host), rolled_back, "{check}");
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread")]
async fn rolls_back_and_reboots_when_the_check_after_the_reboot_has_not_passed_in_time() {
    // Each on a device of its own, side by side: each takes the whole time
    // of the check.
    let cases = [
        tokio::spawn(leaves_an_image_that_fails(
            "failed",
            Some(vec![app("ticker", true)]),
            "qm-not-running",
        )),
        tokio::spawn(leaves_an_image_that_fails(
            "active",
            None,
            "app-agent-not-connected",
        )),
        tokio::spawn(leaves_an_image_that_fails(
            "active",
            Some(vec![app("clock", true), app("ticker", false)]),
            "app-unhealthy:ticker",
        )),
    ];
    for case in cases {
        case.await.expect("the case holds");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_an_image_it_was_about_to_boot_and_did_not_as_rolled_back() {
    // The file names the image the host agent was about to boot, the host
    // has rebooted since, and the booted one is the one from before.
    let host = demo_a_device();
    keep(&host, &about_to_boot(&host, &digest('b')));
    host.reboot();
    let _agent = agent_that_checks_for(&host, 2);
    let link = link(&host).await;

    let first = read(&link, None).await;
    assert_eq!(
        first["os_update"],
        json!({"state": "rolled-back", "digest": digest('b'), "reason": "boot-failed"})
    );
    assert_eq!(first["rolled_back_digest"], digest('b'));
    assert_eq!(first["os"]["booted"]["digest"], BOOTED_DIGEST);
    assert_eq!(
        kept(&host),
        json!({
            "pending": null,
            "rolled_back": {"digest": digest('b'), "reason": "boot-failed", "failed_checks": []},
        })
    );

    // Nothing is left to do: not when the time of a check has passed either.
    tokio::time::sleep(Duration::from_millis(2500)).await;
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json" || call == "systemctl is-active qm.service",
            "the agent ran {call:?}"
        );
    }
    assert_eq!(read(&link, None).await["os_update"], first["os_update"]);
}

#[tokio::test(flavor = "multi_thread")]
async fn tells_the_digest_it_rolled_back_and_refuses_to_stage_it_until_another_is_updated() {
    // The host left the image again after its check, and booted the one
    // from before.
    let host = demo_a_device();
    keep(
        &host,
        &json!({
            "pending": null,
            "rolled_back": {
                "digest": digest('b'),
                "reason": "health-check-failed",
                "failed_checks": ["qm-not-running"],
            },
        }),
    );
    boots(&host, &first_slot(), &asked_slot('b'));

    // Every start tells it.
    for _ in 0..2 {
        let agent = host.host_agent();
        let link = link(&host).await;
        assert_eq!(read(&link, None).await["rolled_back_digest"], digest('b'));
        drop(link);
        stop(agent);
    }
    let agent = host.host_agent();
    let asking = link(&host).await;

    // That image is not staged again, by neither way to it.
    host.host_stand_ins().forget_calls();
    assert_precondition(asking.stage(&pinned('b')).await, "rolled-back", "stage");
    assert_precondition(asking.roll_back().await, "rolled-back", "roll back");
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "skopeo"), Vec::<String>::new());
    assert_eq!(calls(&host, "bootc switch"), Vec::<String>::new());
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
    assert_eq!(
        refusals(&agent, "rolled-back").len(),
        2,
        "{:?}",
        agent.stderr()
    );

    // Another image is, and the record stays while it is on its way.
    staged(&asking, 'c').await;
    assert_eq!(read(&asking, None).await["rolled_back_digest"], digest('b'));
    assert_precondition(asking.stage(&pinned('b')).await, "rolled-back", "stage");
    asking.activate(&digest('c')).await.expect("an answer");
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    assert_eq!(kept(&host)["rolled_back"]["digest"], digest('b'));
    drop(asking);
    stop(agent);

    // The reboot into the other image, which passes its check.
    host.reboot();
    boots(&host, &asked_slot('c'), &first_slot());
    let agent = agent_that_checks_for(&host, 5);
    let link = link(&host).await;
    assert_eq!(read(&link, None).await["rolled_back_digest"], digest('b'));
    let updated =
        update_in_telling(&link, &[], OsUpdateState::Updated, Duration::from_secs(5)).await;
    assert_eq!(updated, OsUpdate::new(OsUpdateState::Updated, &digest('c')));
    assert_eq!(read(&link, None).await["rolled_back_digest"], Value::Null);
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    drop(link);
    stop(agent);

    // And it is gone for good.
    let _agent = host.host_agent();
    let link = self::link(&host).await;
    let read = read(&link, None).await;
    assert_eq!(read["rolled_back_digest"], Value::Null);
    assert_eq!(read["os_update"], Value::Null);
}

#[tokio::test(flavor = "multi_thread")]
async fn queues_the_rollback_image_when_asked_to_roll_back_and_boots_it_when_activated() {
    // A new device can roll back to the image from before its booted one.
    let host = demo_a_device();
    let _agent = host.host_agent();
    let link = link(&host).await;
    let ready = OsUpdate::new(OsUpdateState::ReadyToActivate, ROLLBACK_DIGEST);
    assert_eq!(link.roll_back().await.expect("an answer"), ready);
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
    assert_eq!(
        read(&link, None).await["os_update"],
        json!({"state": "ready-to-activate", "digest": ROLLBACK_DIGEST})
    );

    // Asked again, it answers the same and queues nothing a second time:
    // nothing reboots before an activation.
    assert_eq!(link.roll_back().await.expect("an answer"), ready);
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
    assert_eq!(
        kept(&host),
        queued_for_the_next_boot(&host, ROLLBACK_DIGEST)
    );

    let activating = link.activate(ROLLBACK_DIGEST).await.expect("an answer");
    assert_eq!(
        activating,
        OsUpdate::new(OsUpdateState::Activating, ROLLBACK_DIGEST)
    );
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    assert_eq!(kept(&host), about_to_boot(&host, ROLLBACK_DIGEST));
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
    assert_eq!(calls(&host, "skopeo"), Vec::<String>::new());
    assert_eq!(calls(&host, "bootc switch"), Vec::<String>::new());

    // A host without a rollback image has nothing to queue, and while an
    // image is being staged nothing else is queued.
    let host = demo_a_device();
    boots(&host, &first_slot(), &Value::Null);
    host.host_stand_ins()
        .answer_after("bootc switch", Duration::from_secs(1), 0, "");
    let agent = host.host_agent();
    let link = self::link(&host).await;
    assert_precondition(link.roll_back().await, "no-rollback-image", "no image");
    assert_eq!(refusals(&agent, "no-rollback-image").len(), 1);
    assert_eq!(read(&link, None).await["os_update"], Value::Null);

    boots(
        &host,
        &first_slot(),
        &bootc_slot(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION),
    );
    link.stage(&pinned('b')).await.expect("an answer");
    match link.roll_back().await {
        Err(ServiceInvocationError::RpcError(refusal)) => {
            assert_eq!(refusal.get_code(), UCode::ABORTED);
            assert_eq!(refusal.get_message(), "busy");
        }
        other => panic!("a roll back while staging: {other:?}"),
    }
    update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread")]
async fn queues_the_rollback_image_no_second_time_when_asked_again_after_a_restart() {
    let host = demo_a_device();
    let agent = host.host_agent();
    let asking = link(&host).await;
    let ready = OsUpdate::new(OsUpdateState::ReadyToActivate, ROLLBACK_DIGEST);
    assert_eq!(asking.roll_back().await.expect("an answer"), ready);
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
    drop(asking);
    stop(agent);

    // bootc tells from now on that the rollback image is queued; the host
    // agent that starts tells it as ready, from its state file.
    let mut queued = bootc_status(
        &first_slot(),
        &Value::Null,
        &bootc_slot(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION),
    );
    queued["status"]["rollbackQueued"] = json!(true);
    host.host_stand_ins()
        .answer("bootc status", 0, &queued.to_string());
    let _agent = host.host_agent();
    let link = link(&host).await;
    assert_eq!(
        read(&link, None).await["os_update"],
        json!({"state": "ready-to-activate", "digest": ROLLBACK_DIGEST})
    );

    // Asked again, it answers that the image is ready and runs no second
    // `bootc rollback`, which would queue the booted image again.
    assert_eq!(link.roll_back().await.expect("an answer"), ready);
    assert_eq!(
        read(&link, None).await["os_update"],
        json!({"state": "ready-to-activate", "digest": ROLLBACK_DIGEST})
    );
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);

    // An activate request then boots it.
    let activating = link.activate(ROLLBACK_DIGEST).await.expect("an answer");
    assert_eq!(
        activating,
        OsUpdate::new(OsUpdateState::Activating, ROLLBACK_DIGEST)
    );
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
}

#[tokio::test(flavor = "multi_thread")]
async fn keeps_the_record_of_the_image_when_the_reboot_fails_and_reboots_when_asked_again() {
    let host = demo_a_device();
    host.host_stand_ins().answer("systemctl reboot", 1, "");
    let agent = host.host_agent();
    let link = link(&host).await;
    staged(&link, 'b').await;

    let activating = link.activate(&digest('b')).await.expect("an answer");
    assert_eq!(
        activating,
        OsUpdate::new(OsUpdateState::Activating, &digest('b'))
    );
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;

    // The image is ready again, and the file still names it: a reboot that
    // comes all the same is a reboot into an image that is checked.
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
    assert_eq!(kept(&host), about_to_boot(&host, &digest('b')));
    assert!(
        agent
            .stderr()
            .iter()
            .any(|line| line.text.contains("\"reboot-failed\"")),
        "{:?}",
        agent.stderr()
    );

    // Asked again, the host agent asks for the reboot again.
    host.host_stand_ins().answer("systemctl reboot", 0, "");
    let again = link.activate(&digest('b')).await.expect("an answer");
    assert_eq!(again, activating);
    seen(&host, "systemctl reboot", 2, Duration::from_secs(5)).await;
    assert_eq!(kept(&host), about_to_boot(&host, &digest('b')));
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(
        status(&link).await.os_update,
        Some(OsUpdate::new(OsUpdateState::Activating, &digest('b')))
    );
    assert_eq!(calls(&host, "systemctl reboot").len(), 2);
    assert_eq!(calls(&host, "bootc switch").len(), 1);
}

#[tokio::test(flavor = "multi_thread")]
async fn forgets_an_image_it_was_about_to_boot_when_the_host_booted_a_third_one() {
    // The file names the image the host agent was about to boot when the
    // reboot could not be asked for. Another image was staged in its place
    // since, and the host has rebooted into that one: the first was never
    // booted, so it is not an image the host left.
    let host = demo_a_device();
    keep(&host, &about_to_boot(&host, &digest('b')));
    host.reboot();
    boots(&host, &asked_slot('c'), &first_slot());
    let agent = agent_that_checks_for(&host, 2);
    let link = link(&host).await;

    let first = read(&link, None).await;
    assert_eq!(first["os_update"], Value::Null);
    assert_eq!(first["rolled_back_digest"], Value::Null);
    assert_eq!(first["os"]["booted"]["digest"], digest('c'));
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    assert!(
        agent
            .stderr()
            .iter()
            .any(|line| line.text.contains("\"never-booted\"")),
        "{:?}",
        agent.stderr()
    );

    // Nothing is run for it, and the image can be asked for again.
    tokio::time::sleep(Duration::from_millis(2500)).await;
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json" || call == "systemctl is-active qm.service",
            "the agent ran {call:?}"
        );
    }
    assert_eq!(
        link.stage(&pinned('b')).await.expect("an answer"),
        OsUpdate::new(OsUpdateState::Staging, &digest('b'))
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_an_image_it_was_about_to_boot_as_ready_when_the_host_never_rebooted() {
    // The file names the image the host agent was about to boot, in this
    // very boot: the booted image is the one from before, and the image is
    // still the staged one.
    let host = demo_a_device();
    keep(&host, &about_to_boot(&host, &digest('b')));
    host.host_stand_ins().answer(
        "bootc status",
        0,
        &bootc_status(&first_slot(), &asked_slot('b'), &Value::Null).to_string(),
    );
    let agent = agent_that_checks_for(&host, 2);
    let asking = link(&host).await;

    let first = read(&asking, None).await;
    assert_eq!(
        first["os_update"],
        json!({"state": "ready-to-activate", "digest": digest('b')})
    );
    assert_eq!(first["rolled_back_digest"], Value::Null);
    // It is queued still, and no longer one the host agent asked to boot.
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));

    // Nothing is run for it, not when the time of a check has passed
    // either, and an activate request boots it.
    tokio::time::sleep(Duration::from_millis(2500)).await;
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json" || call == "systemctl is-active qm.service",
            "the agent ran {call:?}"
        );
    }
    assert_eq!(read(&asking, None).await["os_update"], first["os_update"]);
    asking.activate(&digest('b')).await.expect("an answer");
    seen(&host, "systemctl reboot", 1, Duration::from_secs(5)).await;
    assert_eq!(kept(&host), about_to_boot(&host, &digest('b')));
    drop(asking);
    stop(agent);

    // After a reboot that left the image from before booted, the same file
    // and the same status of bootc are an image that did not boot.
    host.reboot();
    let _agent = host.host_agent();
    let link = link(&host).await;
    let read = read(&link, None).await;
    assert_eq!(
        read["os_update"],
        json!({"state": "rolled-back", "digest": digest('b'), "reason": "boot-failed"})
    );
    assert_eq!(read["rolled_back_digest"], digest('b'));
}

/// The slot of bootc's status that holds the image a new device can roll
/// back to.
fn rollback_slot() -> Value {
    bootc_slot(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION)
}

/// Makes the host's `bootc status` name the image a new device has booted,
/// these two beside it, and whether the rollback image is queued.
fn slots(host: &Device, staged: &Value, rollback: &Value, rollback_queued: bool) {
    let mut status = bootc_status(&first_slot(), staged, rollback);
    status["status"]["rollbackQueued"] = json!(rollback_queued);
    host.host_stand_ins()
        .answer("bootc status", 0, &status.to_string());
}

/// Asserts that the answer is the refusal `ABORTED` with the message
/// `busy`.
fn assert_busy<T: std::fmt::Debug>(answer: Result<T, ServiceInvocationError>, case: &str) {
    match answer {
        Err(ServiceInvocationError::RpcError(refusal)) => {
            assert_eq!(refusal.get_code(), UCode::ABORTED, "{case}");
            assert_eq!(refusal.get_message(), "busy", "{case}");
        }
        other => panic!("{case}: {other:?}"),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn drops_a_staged_image_with_two_rollbacks_and_tells_no_update_of_it() {
    // A staged image beside the booted one and the one to roll back to.
    let host = demo_a_device();
    host.host_stand_ins()
        .answer_after("bootc switch", Duration::from_millis(500), 0, "");
    let agent = host.host_agent();
    let link = link(&host).await;

    // While the image is being staged nothing is dropped.
    link.stage(&pinned('b')).await.expect("an answer");
    assert_busy(link.drop_queued().await, "a drop while staging");
    update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;
    slots(&host, &asked_slot('b'), &rollback_slot(), false);
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());

    // The first `bootc rollback` discards the staged image and queues the
    // rollback image, the second undoes that: the host boots what it runs.
    let dropped = link.drop_queued().await.expect("an answer");
    assert_eq!(
        dropped,
        Dropped {
            digest: Some(digest('b'))
        }
    );
    assert_eq!(
        calls(&host, "bootc rollback"),
        ["bootc rollback", "bootc rollback"]
    );
    slots(&host, &Value::Null, &rollback_slot(), false);
    let read = read(&link, None).await;
    assert_eq!(read["os_update"], Value::Null);
    assert_eq!(read["rolled_back_digest"], Value::Null);
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    assert!(
        agent
            .stderr()
            .iter()
            .any(|line| line.text.contains("\"dropped\"")),
        "{:?}",
        agent.stderr()
    );

    // The image is no longer one to activate, there is nothing more to
    // drop, and nothing rebooted.
    assert_precondition(link.activate(&digest('b')).await, "not-staged", "dropped");
    assert_eq!(
        link.drop_queued().await.expect("an answer"),
        Dropped { digest: None }
    );
    assert_eq!(calls(&host, "bootc rollback").len(), 2);
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());

    // It can be staged again.
    assert_eq!(
        link.stage(&pinned('b')).await.expect("an answer"),
        OsUpdate::new(OsUpdateState::Staging, &digest('b'))
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn undoes_a_queued_rollback_image_with_one_rollback() {
    let host = demo_a_device();
    let _agent = host.host_agent();
    let link = link(&host).await;
    link.roll_back().await.expect("an answer");
    slots(&host, &Value::Null, &rollback_slot(), true);
    assert_eq!(
        kept(&host),
        queued_for_the_next_boot(&host, ROLLBACK_DIGEST)
    );

    // A second `bootc rollback` undoes the first, and no third is run.
    let dropped = link.drop_queued().await.expect("an answer");
    assert_eq!(
        dropped,
        Dropped {
            digest: Some(ROLLBACK_DIGEST.into())
        }
    );
    assert_eq!(
        calls(&host, "bootc rollback"),
        ["bootc rollback", "bootc rollback"]
    );
    assert_eq!(read(&link, None).await["os_update"], Value::Null);
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_to_drop_a_staged_image_on_a_host_without_a_rollback_image_and_keeps_it_named() {
    // A host that never updated: bootc has nothing to roll back to, and so
    // no way to drop what is staged.
    let host = demo_a_device();
    slots(&host, &Value::Null, &Value::Null, false);
    let agent = host.host_agent();
    let link = link(&host).await;
    staged(&link, 'b').await;
    slots(&host, &asked_slot('b'), &Value::Null, false);

    assert_precondition(link.drop_queued().await, "no-rollback-image", "no image");
    assert_eq!(refusals(&agent, "no-rollback-image").len(), 1);
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());

    // The image is still ready, and still named as queued, so that a boot
    // into it is checked.
    assert_eq!(
        read(&link, None).await["os_update"],
        json!({"state": "ready-to-activate", "digest": digest('b')})
    );
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));
}

#[tokio::test(flavor = "multi_thread")]
async fn answers_drop_failed_when_bootc_does_not_roll_back_and_keeps_the_image_named() {
    let host = demo_a_device();
    let agent = host.host_agent();
    let link = link(&host).await;
    staged(&link, 'b').await;
    slots(&host, &asked_slot('b'), &rollback_slot(), false);
    host.host_stand_ins().answer("bootc rollback", 1, "");

    match link.drop_queued().await {
        Err(ServiceInvocationError::Internal(message)) => assert_eq!(message, "drop-failed"),
        other => panic!("a drop with a bootc that fails: {other:?}"),
    }
    // The first run failed, so no second was made, and what bootc boots
    // next is what the file names.
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));
    assert_eq!(
        read(&link, None).await["os_update"],
        json!({"state": "ready-to-activate", "digest": digest('b')})
    );
    assert!(
        agent
            .stderr()
            .iter()
            .any(|line| line.text.contains("\"drop-failed\"")),
        "{:?}",
        agent.stderr()
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn checks_an_image_the_host_booted_without_being_asked_and_reports_it_updated() {
    // The file names the image as queued, nobody asked for a reboot, and
    // the host has rebooted into it all the same.
    let host = demo_a_device();
    keep(&host, &queued_for_the_next_boot(&host, &digest('b')));
    let boot_id_then = host.boot_id();
    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    let agent = agent_that_checks_for(&host, 5);
    let link = link(&host).await;

    // It is checked as an image the host agent was about to boot, and the
    // file names it as that while the check runs.
    let apps = [app("ticker", true)];
    let first = link.read_status_with(&apps).await.expect("a status");
    assert_eq!(
        first.os_update,
        Some(OsUpdate::new(OsUpdateState::Activating, &digest('b')))
    );
    assert!(
        agent
            .stderr()
            .iter()
            .any(|line| line.text.contains("\"booted-unasked\"")),
        "{:?}",
        agent.stderr()
    );
    let updated =
        update_in_telling(&link, &apps, OsUpdateState::Updated, Duration::from_secs(5)).await;
    assert_eq!(updated, OsUpdate::new(OsUpdateState::Updated, &digest('b')));
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
    assert_ne!(host.boot_id(), boot_id_then);
    tokio::time::sleep(Duration::from_millis(300)).await;
    assert_eq!(calls(&host, "bootc rollback"), Vec::<String>::new());
    assert_eq!(calls(&host, "systemctl reboot"), Vec::<String>::new());
}

#[tokio::test(flavor = "multi_thread")]
async fn leaves_an_image_the_host_booted_without_being_asked_when_its_check_fails() {
    // As above, and QM does not run under the image.
    let host = demo_a_device();
    keep(&host, &queued_for_the_next_boot(&host, &digest('b')));
    host.reboot();
    boots(&host, &asked_slot('b'), &first_slot());
    systemctl_that_copies_the_state_file(&host, "failed");
    let agent = agent_that_checks_for(&host, 2);
    let link = link(&host).await;
    let status = link
        .read_status_with(&[app("ticker", true)])
        .await
        .expect("a status");
    assert_eq!(
        status.os_update,
        Some(OsUpdate::new(OsUpdateState::Activating, &digest('b')))
    );

    // When its time has ended the host agent queues the image from before
    // and reboots, with the failure in its file, as after an activation.
    seen(&host, "systemctl reboot", 1, Duration::from_secs(10)).await;
    assert_eq!(
        at_the_reboot(&host),
        json!({
            "pending": null,
            "rolled_back": {
                "digest": digest('b'),
                "reason": "health-check-failed",
                "failed_checks": ["qm-not-running"],
            },
        })
    );
    assert_eq!(calls(&host, "bootc rollback"), ["bootc rollback"]);
    stop(agent);
}

#[tokio::test(flavor = "multi_thread")]
async fn tells_a_queued_image_as_ready_after_a_restart_and_forgets_one_that_is_queued_no_more() {
    // The host agent starts again, in the same boot or another, and the
    // image its file names as queued is still the one bootc boots next.
    let host = demo_a_device();
    keep(&host, &queued_for_the_next_boot(&host, &digest('b')));
    host.reboot();
    slots(&host, &asked_slot('b'), &rollback_slot(), false);
    let agent = agent_that_checks_for(&host, 1);
    let asking = link(&host).await;
    assert_eq!(
        read(&asking, None).await["os_update"],
        json!({"state": "ready-to-activate", "digest": digest('b')})
    );
    assert_eq!(read(&asking, None).await["rolled_back_digest"], Value::Null);
    // The file names it in the boot the host is in now.
    assert_eq!(kept(&host), queued_for_the_next_boot(&host, &digest('b')));

    // Nothing is run for it, not when the time of a check has passed.
    tokio::time::sleep(Duration::from_millis(1500)).await;
    for call in host.host_stand_ins().calls() {
        assert!(
            call == "bootc status --json" || call == "systemctl is-active qm.service",
            "the agent ran {call:?}"
        );
    }
    drop(asking);
    stop(agent);

    // Once bootc boots it next no more, the host agent that starts forgets
    // it and tells no update.
    slots(&host, &Value::Null, &rollback_slot(), false);
    let _agent = host.host_agent();
    let link = link(&host).await;
    let read = read(&link, None).await;
    assert_eq!(read["os_update"], Value::Null);
    assert_eq!(read["rolled_back_digest"], Value::Null);
    assert_eq!(kept(&host), json!({"pending": null, "rolled_back": null}));
}

/// The registry front's host in the references of these tests.
const FRONT: &str = "reg.example.com";

/// The image of `of` as a device behind a registry front is given it.
fn fronted(of: char) -> String {
    format!("{FRONT}/{}", pinned(of))
}

/// A stage request's payload for `image` with this credential.
fn with_credential(image: &str, username: &str, password: &str) -> Value {
    json!({"image": image, "credential": {"username": username, "password": password}})
}

/// The auth file that logs in at `host` as `username` with `password`.
fn auth_for(host: &str, username: &str, password: &str) -> Value {
    use base64::Engine;
    let auth = base64::engine::general_purpose::STANDARD.encode(format!("{username}:{password}"));
    json!({"auths": {host: {"auth": auth}}})
}

/// Starts the host agent, retrying after a second, with a `skopeo` and a
/// `bootc` that note what the auth file holds when they are asked to
/// inspect or to switch, before the stand-ins answer: see [`logins`].
fn agent_whose_programs_note_the_auth_file(host: &Device) -> Program {
    use std::os::unix::fs::PermissionsExt;
    let dir = host.host_state_dir().with_file_name("noting");
    std::fs::create_dir_all(&dir).expect("a directory");
    let mut args = host.host_agent_args();
    for name in ["skopeo", "bootc"] {
        let flag = format!("--{name}");
        let at = args
            .iter()
            .position(|arg| arg.to_str() == Some(flag.as_str()))
            .expect("the flag")
            + 1;
        let script = format!(
            r#"#!/bin/sh
auth='{auth}'
if [ "$1" != inspect ] && [ "$1" != switch ]; then
    exec '{stand_in}' "$@"
fi
if [ -e "$auth" ]; then
    printf '%s\t%s\t%s\t%s\n' {name} "$(ls -l "$auth" | cut -c1-10)" \
        "$(ls -ld "$(dirname "$auth")" | cut -c1-10)" "$(cat "$auth")" >>'{record}'
else
    printf '%s\tnone\n' {name} >>'{record}'
fi
exec '{stand_in}' "$@"
"#,
            auth = host.auth_file().display(),
            record = dir.join("logins").display(),
            stand_in = args[at].to_string_lossy(),
        );
        let program = dir.join(name);
        std::fs::write(&program, script).expect("the script");
        std::fs::set_permissions(&program, std::fs::Permissions::from_mode(0o755))
            .expect("the script's mode");
        args[at] = program.into();
    }
    args.extend(["--pull-retry-seconds".into(), "1".into()]);
    let agent = Program::start(HOST_AGENT, args, &[]);
    wait_started(&agent);
    agent
}

/// The auth file as a program found it: its mode and its directory's as
/// `ls -l` prints them, and what it holds.
#[derive(Clone, Debug, PartialEq, Eq)]
struct Held {
    mode: String,
    dir_mode: String,
    content: Value,
}

/// What each `skopeo inspect` and `bootc switch` found in the auth file,
/// in order: the program, and the file, or none when there was none.
fn logins(host: &Device) -> Vec<(String, Option<Held>)> {
    let record = host
        .host_state_dir()
        .with_file_name("noting")
        .join("logins");
    std::fs::read_to_string(record)
        .unwrap_or_default()
        .lines()
        .map(|line| {
            let fields: Vec<&str> = line.split('\t').collect();
            let found = (fields[1] != "none").then(|| Held {
                mode: fields[1].into(),
                dir_mode: fields[2].into(),
                content: serde_json::from_str(fields[3]).expect("an auth file"),
            });
            (fields[0].to_string(), found)
        })
        .collect()
}

/// Fails the test when `marker` is in what the agent logged, in a file of
/// its state directory or in an argument of a program it ran.
fn assert_kept_nowhere(host: &Device, agent: &Program, marker: &str) {
    for line in agent.stderr() {
        assert!(!line.text.contains(marker), "logged: {}", line.text);
    }
    fn walk(dir: &Path, marker: &str) {
        let Ok(entries) = std::fs::read_dir(dir) else {
            return;
        };
        for entry in entries {
            let path = entry.expect("an entry").path();
            if path.is_dir() {
                walk(&path, marker);
                continue;
            }
            let content = std::fs::read(&path).expect("a file of the state directory");
            assert!(
                !String::from_utf8_lossy(&content).contains(marker),
                "kept in {}",
                path.display()
            );
        }
    }
    walk(&host.host_state_dir(), marker);
    for call in host.host_stand_ins().calls() {
        assert!(!call.contains(marker), "an argument of {call:?}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn stages_with_the_requests_credential_in_an_auth_file_that_is_gone_when_the_stage_ends() {
    let host = demo_a_device();
    let agent = agent_whose_programs_note_the_auth_file(&host);
    let link = link(&host).await;
    let auth = host.auth_file();
    let image = fronted('b');

    let answer = stage_with(
        &link,
        Some(&with_credential(&image, "device-1", "S3cr3t-marker")),
    )
    .await
    .expect("an answer");
    assert_eq!(answer, json!({"state": "staging", "digest": digest('b')}));
    update_in(
        &link,
        OsUpdateState::ReadyToActivate,
        Duration::from_secs(5),
    )
    .await;

    // skopeo is pointed at the file; bootc is told what it is told without
    // a credential, and reads the file where it always looks.
    assert_eq!(
        calls(&host, "skopeo"),
        [format!(
            "skopeo inspect --no-tags --authfile {} docker://{image}",
            auth.display()
        )]
    );
    assert_eq!(
        calls(&host, "bootc switch"),
        [format!("bootc switch {image}")]
    );
    let held = Some(Held {
        mode: "-rw-------".into(),
        dir_mode: "drwx------".into(),
        content: auth_for(FRONT, "device-1", "S3cr3t-marker"),
    });
    assert_eq!(
        logins(&host),
        [
            ("skopeo".to_string(), held.clone()),
            ("bootc".to_string(), held.clone())
        ]
    );
    assert!(!auth.exists(), "the auth file outlasted the stage");
    assert_kept_nowhere(&host, &agent, "S3cr3t-marker");

    // A stage that fails, after every attempt, leaves no file either.
    let other = fronted('c');
    host.host_stand_ins()
        .answer(&format!("bootc switch {other}"), 1, "");
    stage_with(
        &link,
        Some(&with_credential(&other, "device-1", "S3cr3t-marker")),
    )
    .await
    .expect("an answer");
    let failed = update_in(&link, OsUpdateState::Failed, Duration::from_secs(10)).await;
    assert_eq!(failed, OsUpdate::failed(&digest('c'), "pull-failed"));
    assert_eq!(calls(&host, &format!("bootc switch {other}")).len(), 3);
    // Every attempt found the credential.
    let found = logins(&host);
    assert_eq!(found.len(), 6, "{found:?}");
    assert!(found.iter().all(|(_, login)| *login == held), "{found:?}");
    assert!(!auth.exists(), "the auth file outlasted the failed stage");
    assert_kept_nowhere(&host, &agent, "S3cr3t-marker");
}

#[tokio::test(flavor = "multi_thread")]
async fn stages_without_an_auth_file_when_the_request_carries_no_credential() {
    let host = demo_a_device();
    let _agent = agent_whose_programs_note_the_auth_file(&host);
    let link = link(&host).await;
    // A file that is somebody else's: the agent started without one.
    let auth = host.auth_file();
    std::fs::create_dir_all(auth.parent().expect("a directory")).expect("the directory");
    std::fs::write(&auth, "not the agent's").expect("the file");

    for (of, payload) in [
        ('b', json!({"image": pinned('b')})),
        ('c', json!({"image": pinned('c'), "credential": null})),
    ] {
        stage_with(&link, Some(&payload)).await.expect("an answer");
        let ready = update_in(
            &link,
            OsUpdateState::ReadyToActivate,
            Duration::from_secs(5),
        )
        .await;
        assert_eq!(ready.digest, digest(of));
        assert_eq!(
            calls(&host, "skopeo").last(),
            Some(&format!("skopeo inspect --no-tags docker://{}", pinned(of)))
        );
        assert_eq!(
            std::fs::read_to_string(&auth).expect("the file"),
            "not the agent's"
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn refuses_a_stage_request_whose_credential_is_none_and_runs_nothing() {
    let host = demo_a_device();
    let agent = host.host_agent();
    let link = link(&host).await;
    let credentials = [
        json!("x"),
        json!({}),
        json!(["u", "p"]),
        json!({"username": "u"}),
        json!({"password": "p"}),
        json!({"username": "", "password": "p"}),
        json!({"username": "u", "password": ""}),
        json!({"username": 1, "password": "p"}),
        json!({"username": "a:b", "password": "p"}),
        json!({"username": "u", "password": "p\nq"}),
        json!({"username": "u\rv", "password": "p"}),
    ];
    let before = status(&link).await;
    host.host_stand_ins().forget_calls();

    for credential in &credentials {
        let payload = json!({"image": fronted('b'), "credential": credential});
        match stage_with(&link, Some(&payload)).await {
            Err(ServiceInvocationError::InvalidArgument(message)) => {
                assert_eq!(message, "bad-credential", "{credential}");
            }
            other => panic!("{credential}: {other:?}"),
        }
    }

    // Nothing was run, not even later, and nothing written.
    tokio::time::sleep(Duration::from_millis(200)).await;
    assert_eq!(host.host_stand_ins().calls(), Vec::<String>::new());
    assert!(!host.auth_file().exists());
    assert_eq!(status(&link).await, before);
    assert_eq!(
        refusals(&agent, "bad-credential").len(),
        credentials.len(),
        "{:?}",
        agent.stderr()
    );
    // What was refused is not logged with what it held.
    for line in agent.stderr() {
        assert!(!line.text.contains("a:b"), "{}", line.text);
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn deletes_an_auth_file_it_finds_when_it_starts() {
    let host = demo_a_device();
    let auth = host.auth_file();
    std::fs::create_dir_all(auth.parent().expect("a directory")).expect("the directory");
    std::fs::write(&auth, "left by a stage that was cut short").expect("the file");

    let _agent = host.host_agent();
    let link = link(&host).await;
    status(&link).await;

    assert!(!auth.exists());
}
