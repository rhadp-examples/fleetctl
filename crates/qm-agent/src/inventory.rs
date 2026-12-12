//! The device's inventory: what it tells the fleet service of itself, and
//! when.
//!
//! An inventory is one JSON object with the keys `did`, `sent_at` (RFC 3339,
//! UTC), `desired_change` and `update_mode` (of the desired state the device
//! last took in), `os`, `qm` and `signals` (what the host agent last
//! answered, see [`Reading`]), `changes`, which holds one entry while the
//! fleet service's last answer was no desired state the device could take
//! in, `apps`, which holds an entry for each app the agent brings to a
//! revision and for each app of the OS image (see [`Listed`]), and
//! `features`, which is an empty list.
//!
//! `desired_change` never runs ahead of `apps`: it is the change of the
//! desired state the device took in only once the apps listed are those the
//! reconciler worked out for that desired state, and the change they were
//! worked out for until then (see [`Desired::reached`]). Whoever reads an
//! inventory that names a change reads where the apps of that change stand.
//!
//! It is a uProtocol notification from the device's
//! resource [`INVENTORY`] to the fleet service's resource [`REPORTS`], sent
//! over whatever connection to the broker the agent holds: see [`run`].

use std::time::Duration;

use serde_json::{json, Value};
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;
use tokio::sync::watch;
use tokio::time::{sleep_until, Instant};
use up_rust::{UMessageBuilder, UPayloadFormat};

use crate::apps::{Listed, Observer, Report};
use crate::broker::{self, Unsent, Uplink};
use crate::host::Reading;

/// The device's resource an inventory comes from.
pub const INVENTORY: u16 = 0x8001;

/// The fleet service's resource that takes the devices' inventories.
pub const REPORTS: u16 = 0;

/// The pause before an inventory the broker did not take is sent again.
const SEND_AGAIN: Duration = Duration::from_secs(5);

/// The key of the time an inventory is sent at.
const SENT_AT: &str = "sent_at";

/// What the inventory says of the desired state the device last took in.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Desired {
    /// The number of the change that made it; 0 before any was taken in.
    pub change: u64,
    /// Its update mode; `automatic` before any was taken in.
    pub update_mode: String,
    /// Whether the fleet service's last answer was no desired state the
    /// device could take in: the one above is then an older one.
    pub invalid: bool,
}

impl Desired {
    /// What an inventory says of this desired state when the apps it lists
    /// were worked out for the desired state of `change`: the earlier of the
    /// two changes, so that it names the one taken in only once its apps
    /// are the ones listed, and none for a device that discarded its
    /// desired state. The update mode and whether the last answer could be
    /// taken in are said as they are.
    #[must_use]
    pub fn reached(&self, change: u64) -> Desired {
        Desired {
            change: self.change.min(change),
            ..self.clone()
        }
    }
}

impl Default for Desired {
    fn default() -> Desired {
        Desired {
            change: 0,
            update_mode: "automatic".into(),
            invalid: false,
        }
    }
}

/// The inventory of the device `did` apart from the time it is sent at: the
/// desired state it took in, what the host agent last answered, where each
/// app stands, whether the last desired state could be taken in, and the
/// list that nothing fills yet.
///
/// Whatever the device holds is named as it holds it: a signal is a name and
/// a value under `signals.values`, and nothing here knows one signal from
/// another.
pub fn content(did: &str, desired: &Desired, host: &Reading, apps: &[Listed]) -> Value {
    json!({
        "did": did,
        "desired_change": desired.change,
        "update_mode": desired.update_mode,
        "os": host.os,
        "qm": host.qm,
        "signals": host.signals,
        "apps": apps,
        "changes": changes(desired),
        "features": [],
    })
}

/// The changes the device has to tell of: none, or that the fleet service's
/// last answer was no desired state it could take in.
fn changes(desired: &Desired) -> Value {
    if desired.invalid {
        json!([{"kind": "desired-state", "state": "Failed", "reason": "invalid-desired-state"}])
    } else {
        json!([])
    }
}

/// The inventory as it is sent: `content` with the time `sent_at`.
pub fn stamped(content: &Value, sent_at: &str) -> Value {
    let mut inventory = content.clone();
    inventory[SENT_AT] = sent_at.into();
    inventory
}

/// Sends the inventory of the device `did` over `uplink` for as long as the
/// agent runs: when a connection to the broker begins, whenever its content
/// differs from the one last sent over the connection, and whenever
/// `interval` has passed since the last one. `host` holds what the host
/// agent last answered, `desired` the desired state last taken in and `apps`
/// where the reconciler says each app stands.
///
/// What QM alone knows of an app is read with `observer` each time an
/// inventory is made, which is when one of the above happens and there is a
/// connection to send it over, and at no other time: a unit that fails
/// between two of them shows in the next one, at the interval at the
/// latest. The inventory names the desired state's change only once `apps`
/// holds the apps of that change ([`Desired::reached`]).
pub async fn run(
    did: &str,
    interval: Duration,
    uplink: &Uplink,
    mut host: watch::Receiver<Reading>,
    mut desired: watch::Receiver<Desired>,
    mut apps: watch::Receiver<Report>,
    observer: Observer,
) {
    let mut connections = uplink.connections();
    // The content last sent over the connection of now, and when it is sent
    // again unchanged: neither while nothing was sent over it.
    let mut sent: Option<Value> = None;
    let mut again: Option<Instant> = None;
    loop {
        let why = tokio::select! {
            () = changed(&mut connections) => {
                sent = None;
                "connected"
            }
            () = changed(&mut host) => "changed",
            () = changed(&mut desired) => "changed",
            () = changed(&mut apps) => "changed",
            () = at(again) => "interval",
        };
        // Without a connection there is nobody to tell, and so nothing to
        // ask QM for; the next one begins with an inventory.
        if !uplink.connected() {
            sent = None;
            again = None;
            continue;
        }
        let report = apps.borrow().clone();
        let listed = {
            let observer = observer.clone();
            let entries = report.apps;
            tokio::task::spawn_blocking(move || observer.list(&entries)).await
        };
        let listed = match listed {
            Ok(listed) => listed,
            Err(err) => {
                hostlink::log(
                    "error",
                    "apps-not-listed",
                    json!({"did": did, "reason": err.to_string()}),
                );
                Vec::new()
            }
        };
        let now = content(
            did,
            &desired.borrow().reached(report.change),
            &host.borrow(),
            &listed,
        );
        if why == "changed" && sent.as_ref() == Some(&now) {
            continue;
        }
        match send(did, &now, uplink).await {
            Ok(()) => {
                hostlink::log("info", "inventory-sent", json!({"did": did, "why": why}));
                sent = Some(now);
                again = Some(Instant::now() + interval);
            }
            // Without a connection there is nobody to tell; the next one
            // begins with an inventory.
            Err(Unsent::NotConnected) => {
                sent = None;
                again = None;
            }
            Err(Unsent::Failed(reason)) => {
                hostlink::log(
                    "warn",
                    "inventory-not-sent",
                    json!({"did": did, "reason": reason}),
                );
                sent = None;
                again = Some(Instant::now() + SEND_AGAIN.min(interval));
            }
        }
    }
}

/// Sends `content` with the time of now as a notification from the device's
/// inventory to the fleet service.
async fn send(did: &str, content: &Value, uplink: &Uplink) -> Result<(), Unsent> {
    let failed = |err: &dyn std::fmt::Display| Unsent::Failed(err.to_string());
    let sent_at = OffsetDateTime::now_utc()
        .format(&Rfc3339)
        .map_err(|err| failed(&err))?;
    let origin = broker::device_uri(did, INVENTORY).map_err(|err| failed(&err))?;
    let message = UMessageBuilder::notification(origin, broker::fleet_uri(REPORTS))
        .build_with_payload(
            stamped(content, &sent_at).to_string(),
            UPayloadFormat::UPAYLOAD_FORMAT_JSON,
        )
        .map_err(|err| failed(&err))?;
    uplink.send(message).await
}

/// Returns when the value of `receiver` has changed. A value nobody can
/// change any more never does.
pub async fn changed<T>(receiver: &mut watch::Receiver<T>) {
    if receiver.changed().await.is_err() {
        std::future::pending::<()>().await;
    }
}

/// Returns at `time`, and never when there is none.
pub async fn at(time: Option<Instant>) {
    match time {
        Some(time) => sleep_until(time).await,
        None => std::future::pending().await,
    }
}

#[cfg(test)]
mod tests {
    use hostlink::{Image, Os, Qm, Signals, Status};

    use super::*;

    const DID: &str = "0123456789abcdef0123456789abcdef";

    fn status() -> Status {
        Status {
            did: DID.into(),
            architecture: "aarch64".into(),
            device_type: Some("demo-a".into()),
            os: Os::Images {
                booted: Some(Image {
                    image: "quay.io/ns/os:2".into(),
                    digest: format!("sha256:{}", "2".repeat(64)),
                    version: Some("2.0".into()),
                }),
                staged: None,
                rollback: None,
            },
            qm: Qm::Running,
        }
    }

    fn signals(pairs: &[(&str, &str)]) -> Signals {
        Signals {
            signals: pairs
                .iter()
                .map(|(name, value)| ((*name).to_string(), (*value).to_string()))
                .collect(),
        }
    }

    /// The keys of the object `text` is.
    fn keys(text: &str) -> Vec<String> {
        let read: Value = serde_json::from_str(text).expect("JSON");
        read.as_object()
            .expect("an object")
            .keys()
            .cloned()
            .collect()
    }

    #[test]
    fn an_inventory_holds_its_ten_keys_and_the_signals_as_the_device_holds_them() {
        // A signal other packages give a meaning, one with a hyphen, and one
        // nobody knows: each is a name and a value here, and nothing more.
        let told = signals(&[("a", "1"), ("safe-to-update", "true"), ("x-y", "z")]);
        let host = Reading::answered(&status(), Some(&told));
        let inventory = stamped(
            &content(DID, &Desired::default(), &host, &[]),
            "2026-12-12T10:00:00.5Z",
        );

        let text = inventory.to_string();
        let mut named = keys(&text);
        named.sort();
        assert_eq!(
            named,
            [
                "apps",
                "changes",
                "desired_change",
                "did",
                "features",
                "os",
                "qm",
                "sent_at",
                "signals",
                "update_mode"
            ]
        );
        assert_eq!(
            inventory["signals"],
            json!({"state": "Known", "values": {"a": "1", "safe-to-update": "true", "x-y": "z"}})
        );
        assert_eq!(
            inventory["signals"]["values"],
            serde_json::to_value(&told.signals).expect("JSON")
        );
        assert_eq!(inventory["did"], DID);
        assert_eq!(inventory["sent_at"], "2026-12-12T10:00:00.5Z");
        assert_eq!(inventory["desired_change"], 0);
        assert_eq!(inventory["update_mode"], "automatic");
        assert_eq!(inventory["qm"], "Running");
        assert_eq!(
            inventory["os"],
            json!({
                "booted": {
                    "image": "quay.io/ns/os:2",
                    "digest": format!("sha256:{}", "2".repeat(64)),
                    "version": "2.0",
                },
                "staged": null,
                "rollback": null,
            })
        );
        for list in ["apps", "changes", "features"] {
            assert_eq!(inventory[list], json!([]), "{list}");
        }

        // Whatever the signals are called and however many there are, the
        // inventory has the same keys, and each signal is in `values` alone.
        for told in [
            signals(&[]),
            signals(&[("did", "x"), ("os", "y"), ("apps", "z")]),
        ] {
            let host = Reading::answered(&status(), Some(&told));
            let other = stamped(&content(DID, &Desired::default(), &host, &[]), "t");
            let mut other_keys = keys(&other.to_string());
            other_keys.sort();
            assert_eq!(other_keys, named);
            assert_eq!(
                other["signals"]["values"],
                serde_json::to_value(&told.signals).expect("JSON")
            );
            assert_eq!(other["did"], DID);
            assert_eq!(other["os"], inventory["os"]);
            assert_eq!(other["apps"], json!([]));
        }

        // The desired state the device took in is named by its change number
        // and its update mode.
        let desired = Desired {
            change: 7,
            update_mode: "manual".into(),
            invalid: false,
        };
        let taken = stamped(&content(DID, &desired, &host, &[]), "t");
        assert_eq!(taken["desired_change"], 7);
        assert_eq!(taken["update_mode"], "manual");
    }

    #[test]
    fn an_inventory_names_no_later_change_than_the_one_its_apps_were_worked_out_for() {
        let taken = Desired {
            change: 8,
            update_mode: "safe".into(),
            invalid: true,
        };
        // The apps still stand as the change before left them: the device
        // has not got to the one it took in.
        let behind = taken.reached(7);
        assert_eq!(behind.change, 7);
        assert_eq!(
            content(DID, &behind, &Reading::unreachable(), &[])["desired_change"],
            7
        );
        // What else is said of the desired state is said of the one taken in.
        assert_eq!(
            (behind.update_mode.as_str(), behind.invalid),
            ("safe", true)
        );
        // Once the apps are worked out for it, it is named.
        assert_eq!(taken.reached(8), taken);
        // A device that discarded its desired state names none, whatever the
        // apps were last worked out for.
        assert_eq!(taken.reached(9), taken);
        assert_eq!(Desired::default().reached(9), Desired::default());
    }

    #[test]
    fn an_inventory_marks_what_the_host_agent_did_not_tell_as_unknown_with_the_reason() {
        let silent = content(DID, &Desired::default(), &Reading::unreachable(), &[]);
        let unknown = json!({"state": "Unknown", "reason": "host-agent-unreachable"});
        assert_eq!(silent["os"], unknown);
        assert_eq!(silent["signals"], unknown);
        assert_eq!(silent["qm"], "Unknown");
        assert_eq!(silent["did"], DID);

        let without_signals = content(
            DID,
            &Desired::default(),
            &Reading::answered(&status(), None),
            &[],
        );
        assert_eq!(
            without_signals["signals"],
            json!({"state": "Unknown", "reason": "device-state-unavailable"})
        );
        assert_eq!(without_signals["qm"], "Running");
        assert_eq!(without_signals["os"]["booted"]["image"], "quay.io/ns/os:2");
    }

    #[test]
    fn an_inventory_says_that_the_last_desired_state_could_not_be_taken_in_until_one_is() {
        let host = Reading::answered(&status(), None);
        let held = Desired {
            change: 7,
            update_mode: "safe".into(),
            invalid: true,
        };
        let failed = content(DID, &held, &host, &[]);
        assert_eq!(
            failed["changes"],
            json!([{"kind": "desired-state", "state": "Failed", "reason": "invalid-desired-state"}])
        );
        // What the device held before is what it still holds.
        assert_eq!(failed["desired_change"], 7);
        assert_eq!(failed["update_mode"], "safe");

        let taken = Desired {
            change: 8,
            invalid: false,
            ..held
        };
        let whole = content(DID, &taken, &host, &[]);
        assert_eq!(whole["changes"], json!([]));
        assert_eq!(whole["desired_change"], 8);
    }
}
