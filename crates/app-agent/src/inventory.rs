//! The device's inventory: what it tells the fleet service of itself, and
//! when.
//!
//! An inventory is one JSON object with the keys `did`, `sent_at` (RFC 3339,
//! UTC), `desired_change` and `update_mode` (of the desired state the device
//! last took in), `os`, `qm` and `signals` (what the host agent last
//! answered, see [`Reading`]), `os_update`, which is null or where the
//! update to the desired OS image stands (see [`crate::os`]), `changes`,
//! which holds one entry while the
//! fleet service's last answer was no desired state the device could take
//! in, and after it one for each change the device holds back until the
//! operator and the device approve it (see [`crate::approval`]), `apps`, which holds an entry for each app the agent brings to a
//! revision and for each app of the OS image (see [`Listed`]),
//! `features`, which holds an entry for each feature of the desired state
//! that is installed, is being installed or failed, and for each feature
//! whose signal is on while the fleet service could not be asked for it or
//! refused it (see [`features::Listed`]), and `metrics`, whose key `qm`
//! says where the collection of metrics in QM stands: `Active` with the
//! interval it records at, `Inactive`, or `Failed` with a reason, and never
//! a metric's value (see [`metrics::Entry`]), and whose key `host` says
//! whether the host records, as the host agent last answered: `Active` or
//! `Inactive`, or `Unknown` while the host agent is silent (see
//! [`Reading`]). A feature is never among `apps`.
//!
//! `desired_change` never runs ahead of `apps`, `os_update` and `metrics`:
//! it is the change of the desired state the device took in only once the
//! apps listed, the OS update and the collection's entry are those worked
//! out for that desired state, and the earliest of the changes they were
//! worked out for until then (see [`Desired::reached_by`]). Whoever reads an
//! inventory that names a change reads where the apps, the OS image and the
//! collection of that change stand.
//!
//! It is a uProtocol notification from the device's
//! resource [`INVENTORY`] to the fleet service's resource [`REPORTS`], sent
//! over whatever connection to the broker the agent holds: see [`run`].

use std::future::Future;
use std::time::Duration;

use serde_json::{json, Value};
use time::format_description::well_known::Rfc3339;
use time::OffsetDateTime;
use tokio::sync::watch;
use tokio::time::{sleep_until, Instant};
use up_rust::{UMessage, UMessageBuilder, UPayloadFormat};

use crate::approval::Change;
use crate::apps::{Entry, Listed, Observer, Report};
use crate::broker::{self, Unsent, Uplink};
use crate::features;
use crate::host::Reading;
use crate::metrics;
use crate::os;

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
    /// What an inventory says of this desired state when what it lists
    /// was worked out for the desired state of `change`, the earliest one
    /// of the apps', the OS update's and the collection's: the earlier of
    /// the two changes, so that it names the one taken in only once its
    /// apps, its OS update and its collection's entry are the ones listed,
    /// and none for a device that discarded its
    /// desired state. The update mode and whether the last answer could be
    /// taken in are said as they are.
    #[must_use]
    pub fn reached(&self, change: u64) -> Desired {
        Desired {
            change: self.change.min(change),
            ..self.clone()
        }
    }

    /// What an inventory says of this desired state when it lists the apps
    /// and the changes of `apps`, the OS update of `os` and the collection's
    /// entry of `metrics`: [`Desired::reached`] at the earliest of the
    /// changes the three were worked out for.
    #[must_use]
    pub fn reached_by(&self, apps: &Report, os: &os::Report, metrics: &metrics::Report) -> Desired {
        self.reached(apps.change.min(os.change).min(metrics.change))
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
/// desired state it took in, what the host agent last answered, where the
/// update to the desired OS image stands, where each app stands, whether
/// the last desired state could be taken in, the changes the device holds
/// back (`pending`), where each feature stands, and where the collection
/// of metrics in QM stands.
///
/// Whatever the device holds is named as it holds it: a signal is a name and
/// a value under `signals.values`, and nothing here knows one signal from
/// another. A feature is named as the desired state names it, and so is its
/// signal: nothing here knows one feature from another either.
#[allow(clippy::too_many_arguments)]
pub fn content(
    did: &str,
    desired: &Desired,
    host: &Reading,
    os_update: Option<&os::Update>,
    apps: &[Listed],
    features: &[features::Listed],
    pending: &[Change],
    metrics: &metrics::Entry,
) -> Value {
    json!({
        "did": did,
        "desired_change": desired.change,
        "update_mode": desired.update_mode,
        "os": host.os,
        "qm": host.qm,
        "signals": host.signals,
        "os_update": os_update,
        "apps": apps,
        "changes": changes(desired, pending),
        "features": features,
        "metrics": {"qm": metrics, "host": host.metrics},
    })
}

/// The changes the device has to tell of: that the fleet service's last
/// answer was no desired state it could take in, when that is so, and then
/// each change it holds back, as `pending` lists them.
fn changes(desired: &Desired, pending: &[Change]) -> Value {
    let invalid = desired.invalid.then(
        || json!({"kind": "desired-state", "state": "failed", "reason": "invalid-desired-state"}),
    );
    invalid
        .into_iter()
        .chain(pending.iter().map(|change| json!(change)))
        .collect()
}

/// The changes the device holds back, as an inventory lists them: the apps'
/// first, in the order of their entries, then the OS image's.
#[must_use]
pub fn pending(apps: &Report, os: &os::Report) -> Vec<Change> {
    apps.pending.iter().chain(&os.pending).cloned().collect()
}

/// The inventory as it is sent: `content` with the time `sent_at`.
pub fn stamped(content: &Value, sent_at: &str) -> Value {
    let mut inventory = content.clone();
    inventory[SENT_AT] = sent_at.into();
    inventory
}

/// Where an inventory's content is read as it changes.
pub struct Sources {
    /// What the host agent last answered.
    pub host: watch::Receiver<Reading>,
    /// The desired state last taken in.
    pub desired: watch::Receiver<Desired>,
    /// Where the reconciler says each app stands.
    pub apps: watch::Receiver<Report>,
    /// Where the update to the desired OS image stands.
    pub os: watch::Receiver<os::Report>,
    /// Where the collection of metrics in QM stands.
    pub metrics: watch::Receiver<metrics::Report>,
}

/// Sends the inventory of the device `did` over `uplink` for as long as the
/// agent runs: when a connection to the broker begins, whenever its content
/// differs from the one last sent over the connection, and whenever
/// `interval` has passed since the last one. What it is made of is read
/// from `sources`.
///
/// What QM alone knows of an app is read with `observer` each time an
/// inventory is made, which is when one of the above happens and there is a
/// connection to send it over, and at no other time: a unit that fails
/// between two of them shows in the next one, at the interval at the
/// latest. The inventory names the desired state's change only once the
/// sources hold the apps of that change, the OS update of that change and
/// the collection's entry of that change ([`Desired::reached`]).
pub async fn run(
    did: &str,
    interval: Duration,
    uplink: &Uplink,
    sources: Sources,
    observer: Observer,
) {
    over(did, interval, uplink, sources, observer).await;
}

/// What [`run`] needs of the device's way to the fleet service.
trait Way {
    /// The number of connections there have been.
    fn connections(&self) -> watch::Receiver<u64>;
    /// Whether there is a connection at this moment.
    fn connected(&self) -> bool;
    /// Sends a message over the connection of the moment.
    fn send(&self, message: UMessage) -> impl Future<Output = Result<(), Unsent>>;
}

impl Way for Uplink {
    fn connections(&self) -> watch::Receiver<u64> {
        Uplink::connections(self)
    }

    fn connected(&self) -> bool {
        Uplink::connected(self)
    }

    fn send(&self, message: UMessage) -> impl Future<Output = Result<(), Unsent>> {
        Uplink::send(self, message)
    }
}

/// [`run`], over `uplink`.
async fn over(
    did: &str,
    interval: Duration,
    uplink: &impl Way,
    sources: Sources,
    observer: Observer,
) {
    let Sources {
        mut host,
        mut desired,
        mut apps,
        mut os,
        mut metrics,
    } = sources;
    let mut connections = uplink.connections();
    // The connection the three below are of, by its number.
    let mut of = 0;
    // What the inventory last sent over the connection of now was made of,
    // its content, and when it is sent again unchanged: none of them while
    // nothing was sent over it.
    let mut sent: Option<(Inputs, Value)> = None;
    let mut again: Option<Instant> = None;
    // Whether the broker did not take the last one: it is owed then, and is
    // sent with whatever changed meanwhile when its time has come, not
    // before. A broker that just refused one is not asked again at once.
    let mut owed = false;
    loop {
        let woke = tokio::select! {
            () = changed(&mut connections) => "connected",
            () = changed(&mut host) => "changed",
            () = changed(&mut desired) => "changed",
            () = changed(&mut apps) => "changed",
            () = changed(&mut os) => "changed",
            () = changed(&mut metrics) => "changed",
            () = at(again) => "interval",
        };
        // Without a connection there is nobody to tell, and so nothing to
        // ask QM for; the next one begins with an inventory.
        if !uplink.connected() {
            sent = None;
            again = None;
            owed = false;
            continue;
        }
        // A connection begins once, whatever woke the agent first: a change
        // that is seen before the connection it came with must not leave the
        // connection to be told of later, when an inventory that its broker
        // refused meanwhile would be sent again at once.
        let connection = *connections.borrow_and_update();
        let why = if connection == of {
            woke
        } else {
            of = connection;
            sent = None;
            owed = false;
            "connected"
        };
        if why == "changed" && owed {
            continue;
        }
        let inputs = Inputs {
            host: host.borrow().clone(),
            desired: desired.borrow().clone(),
            report: apps.borrow().clone(),
            os: os.borrow().clone(),
            metrics: metrics.borrow().clone(),
        };
        if !observes(why, sent.as_ref().map(|(inputs, _)| inputs), &inputs) {
            continue;
        }
        let listed = {
            let observer = observer.clone();
            let entries = inputs.report.apps.clone();
            let list = move |entries: &[Entry]| observer.list(entries);
            listing(did, "apps-not-listed", entries, list, Listed::unobserved).await
        };
        let features = {
            let observer = observer.clone();
            let entries = inputs.report.features.clone();
            let list = move |entries: &[features::Entry]| observer.features(entries);
            listing(
                did,
                "features-not-listed",
                entries,
                list,
                features::Listed::unobserved,
            )
            .await
        };
        let now = content(
            did,
            &inputs
                .desired
                .reached_by(&inputs.report, &inputs.os, &inputs.metrics),
            &inputs.host,
            inputs.os.os_update.as_ref(),
            &listed,
            &features,
            &pending(&inputs.report, &inputs.os),
            &inputs.metrics.entry,
        );
        if why == "changed" && sent.as_ref().map(|(_, content)| content) == Some(&now) {
            continue;
        }
        match send(did, &now, uplink).await {
            Ok(()) => {
                hostlink::log("info", "inventory-sent", json!({"did": did, "why": why}));
                sent = Some((inputs, now));
                again = Some(Instant::now() + interval);
                owed = false;
            }
            // Without a connection there is nobody to tell; the next one
            // begins with an inventory.
            Err(Unsent::NotConnected) => {
                sent = None;
                again = None;
                owed = false;
            }
            Err(Unsent::Failed(reason)) => {
                hostlink::log(
                    "warn",
                    "inventory-not-sent",
                    json!({"did": did, "reason": reason}),
                );
                sent = None;
                again = Some(Instant::now() + SEND_AGAIN.min(interval));
                owed = true;
            }
        }
    }
}

/// What an inventory is made of beside what QM says when it is asked.
#[derive(Clone, Debug, PartialEq)]
struct Inputs {
    host: Reading,
    desired: Desired,
    report: Report,
    os: os::Report,
    metrics: metrics::Report,
}

/// Whether QM is asked for an inventory that is due because of `why`, when
/// the one last sent over the connection was made of `sent` and one made
/// now would be made of `now`: always when a connection began or the
/// interval has passed, and for a change only when one of the five differs.
/// A desired state that was taken in again as it was is no reason to run
/// `podman` and `systemctl` for every app.
fn observes(why: &str, sent: Option<&Inputs>, now: &Inputs) -> bool {
    why != "changed" || sent != Some(now)
}

/// The apps, or the features, as an inventory lists them: what `list` makes
/// of `entries`, which runs off the threads that serve the broker. When it
/// fails, which is logged as `event`, each entry is listed as `unobserved` makes it,
/// with nothing read of QM ([`Listed::unobserved`]): an inventory never
/// lacks an app or a feature the reconciler reported.
async fn listing<E, L>(
    did: &str,
    event: &str,
    entries: Vec<E>,
    list: impl FnOnce(&[E]) -> Vec<L> + Send + 'static,
    unobserved: fn(E) -> L,
) -> Vec<L>
where
    E: Clone + Send + 'static,
    L: Send + 'static,
{
    let not_listed = entries.clone();
    match tokio::task::spawn_blocking(move || list(&entries)).await {
        Ok(listed) => listed,
        Err(err) => {
            hostlink::log(
                "error",
                event,
                json!({"did": did, "reason": err.to_string()}),
            );
            not_listed.into_iter().map(unobserved).collect()
        }
    }
}

/// Sends `content` with the time of now as a notification from the device's
/// inventory to the fleet service.
async fn send(did: &str, content: &Value, uplink: &impl Way) -> Result<(), Unsent> {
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
    use crate::apps::{Update, UpdateState};

    const DID: &str = "0123456789abcdef0123456789abcdef";

    fn status() -> Status {
        Status {
            did: DID.into(),
            architecture: "aarch64".into(),
            device_type: Some("demo-a".into()),
            os: Os::Images {
                booted: Some(Image {
                    image: "ghcr.io/ns/os:2".into(),
                    digest: format!("sha256:{}", "2".repeat(64)),
                    version: Some("2.0".into()),
                }),
                staged: None,
                rollback: None,
            },
            qm: Qm::Running,
            os_update: None,
            rolled_back_digest: None,
            metrics: hostlink::Metrics::INACTIVE,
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

    /// The entry of a collection of metrics that records nothing.
    fn off() -> metrics::Entry {
        metrics::Entry::inactive()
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
    fn an_inventory_holds_its_twelve_keys_and_the_signals_as_the_device_holds_them() {
        // A signal other packages give a meaning, one with a hyphen, and one
        // nobody knows: each is a name and a value here, and nothing more.
        let told = signals(&[("a", "1"), ("safe-to-update", "true"), ("x-y", "z")]);
        let host = Reading::answered(&status(), Some(&told));
        let inventory = stamped(
            &content(DID, &Desired::default(), &host, None, &[], &[], &[], &off()),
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
                "metrics",
                "os",
                "os_update",
                "qm",
                "sent_at",
                "signals",
                "update_mode"
            ]
        );
        assert_eq!(
            inventory["signals"],
            json!({"state": "known", "values": {"a": "1", "safe-to-update": "true", "x-y": "z"}})
        );
        assert_eq!(
            inventory["signals"]["values"],
            serde_json::to_value(&told.signals).expect("JSON")
        );
        assert_eq!(inventory["did"], DID);
        assert_eq!(inventory["sent_at"], "2026-12-12T10:00:00.5Z");
        assert_eq!(inventory["desired_change"], 0);
        assert_eq!(inventory["update_mode"], "automatic");
        assert_eq!(inventory["qm"], "running");
        assert_eq!(
            inventory["os"],
            json!({
                "booted": {
                    "image": "ghcr.io/ns/os:2",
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
        // A device that was asked for no OS image has no OS update.
        assert_eq!(inventory["os_update"], Value::Null);
        // Nor does it record metrics, in QM or on the host.
        assert_eq!(
            inventory["metrics"],
            json!({
                "qm": {"state": "inactive", "interval_seconds": null, "reason": null},
                "host": {"state": "inactive"},
            })
        );

        // Whatever the signals are called and however many there are, the
        // inventory has the same keys, and each signal is in `values` alone.
        for told in [
            signals(&[]),
            signals(&[("did", "x"), ("os", "y"), ("apps", "z")]),
        ] {
            let host = Reading::answered(&status(), Some(&told));
            let other = stamped(
                &content(DID, &Desired::default(), &host, None, &[], &[], &[], &off()),
                "t",
            );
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
        let taken = stamped(
            &content(DID, &desired, &host, None, &[], &[], &[], &off()),
            "t",
        );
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
            content(
                DID,
                &behind,
                &Reading::unreachable(),
                None,
                &[],
                &[],
                &[],
                &off()
            )["desired_change"],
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
    fn an_inventory_names_the_earliest_change_the_apps_the_os_update_and_the_collection_tell_of() {
        let taken = Desired {
            change: 9,
            ..Desired::default()
        };
        let apps = |change| Report {
            change,
            ..Report::default()
        };
        let os = |change| os::Report {
            change,
            ..os::Report::default()
        };
        let collection = |change| metrics::Report {
            change,
            ..metrics::Report::default()
        };
        for (each, earliest) in [((7, 9, 9), 7), ((9, 6, 8), 6), ((8, 9, 5), 5)] {
            let (a, o, m) = each;
            let named = taken.reached_by(&apps(a), &os(o), &collection(m));
            assert_eq!(named.change, earliest, "{each:?}");
        }
        assert_eq!(taken.reached_by(&apps(9), &os(9), &collection(9)), taken);
        // None runs ahead of the desired state taken in.
        assert_eq!(taken.reached_by(&apps(10), &os(11), &collection(12)), taken);
    }

    #[test]
    fn an_inventory_marks_what_the_host_agent_did_not_tell_as_unknown_with_the_reason() {
        let silent = content(
            DID,
            &Desired::default(),
            &Reading::unreachable(),
            None,
            &[],
            &[],
            &[],
            &off(),
        );
        let unknown = json!({"state": "unknown", "reason": "host-agent-unreachable"});
        assert_eq!(silent["os"], unknown);
        assert_eq!(silent["signals"], unknown);
        assert_eq!(silent["qm"], "unknown");
        assert_eq!(silent["did"], DID);

        let without_signals = content(
            DID,
            &Desired::default(),
            &Reading::answered(&status(), None),
            None,
            &[],
            &[],
            &[],
            &off(),
        );
        assert_eq!(
            without_signals["signals"],
            json!({"state": "unknown", "reason": "device-state-unavailable"})
        );
        assert_eq!(without_signals["qm"], "running");
        assert_eq!(without_signals["os"]["booted"]["image"], "ghcr.io/ns/os:2");
    }

    #[test]
    fn an_inventory_says_that_the_last_desired_state_could_not_be_taken_in_until_one_is() {
        let host = Reading::answered(&status(), None);
        let held = Desired {
            change: 7,
            update_mode: "safe".into(),
            invalid: true,
        };
        let failed = content(DID, &held, &host, None, &[], &[], &[], &off());
        assert_eq!(
            failed["changes"],
            json!([{"kind": "desired-state", "state": "failed", "reason": "invalid-desired-state"}])
        );
        // What the device held before is what it still holds.
        assert_eq!(failed["desired_change"], 7);
        assert_eq!(failed["update_mode"], "safe");

        let taken = Desired {
            change: 8,
            invalid: false,
            ..held
        };
        let whole = content(DID, &taken, &host, None, &[], &[], &[], &off());
        assert_eq!(whole["changes"], json!([]));
        assert_eq!(whole["desired_change"], 8);
    }

    #[test]
    fn an_inventory_lists_the_changes_the_device_holds_back_the_apps_before_the_os_images() {
        use crate::approval::{Approvals, Device};

        let host = Reading::answered(&status(), None);
        let approvals = Approvals::new(&[], Device::NotSafe);
        let revision = format!("sha256:{}", "2".repeat(64));
        let digest = format!("sha256:{}", "b".repeat(64));
        let restart = approvals.restart("ticker-extra", &revision);
        let removal = approvals.removal("gateway");
        let reboot = approvals.reboot(&digest);
        let apps = Report {
            change: 7,
            apps: vec![],
            pending: restart.iter().chain(&removal).cloned().collect(),
            features: vec![],
        };
        let os = os::Report {
            change: 7,
            os_update: None,
            pending: reboot.clone(),
        };

        let held = pending(&apps, &os);

        assert_eq!(held.len(), 3);
        let waits = |id: &str, kind: &str, target: &str, summary: &str| {
            json!({
                "id": id,
                "kind": kind,
                "target": target,
                "summary": summary,
                "state": "awaiting-approval",
                "reason": "device-not-safe",
                "operator": "none",
                "device": "not-safe",
            })
        };
        let listed = json!([
            waits(
                "app-ticker-extra-222222222222",
                "app",
                "ticker-extra",
                "restart ticker-extra for revision 222222222222"
            ),
            waits("app-gateway-removal", "app", "gateway", "remove gateway"),
            waits("os-bbbbbbbbbbbb", "os", "os", "reboot into bbbbbbbbbbbb"),
        ]);
        let taken = Desired {
            change: 7,
            update_mode: "safe".into(),
            invalid: false,
        };
        assert_eq!(
            content(DID, &taken, &host, None, &[], &[], &held, &off())["changes"],
            listed
        );
        // An answer that was no desired state is told before them.
        let invalid = Desired {
            invalid: true,
            ..taken
        };
        let mut both = vec![
            json!({"kind": "desired-state", "state": "failed", "reason": "invalid-desired-state"}),
        ];
        both.extend(listed.as_array().expect("a list").iter().cloned());
        assert_eq!(
            content(DID, &invalid, &host, None, &[], &[], &held, &off())["changes"],
            json!(both)
        );
        // A device that holds nothing back lists nothing.
        assert_eq!(
            pending(&Report::default(), &os::Report::default()),
            Vec::new()
        );
    }

    #[test]
    fn an_inventory_names_the_os_update_as_the_driver_reports_it() {
        let host = Reading::answered(&status(), None);
        let update = os::Update {
            state: os::UpdateState::RolledBack,
            digest: Some(format!("sha256:{}", "b".repeat(64))),
            reason: Some("health-check-failed".into()),
            failed_checks: vec!["qm-not-running".into()],
            forced: false,
        };
        let inventory = content(
            DID,
            &Desired::default(),
            &host,
            Some(&update),
            &[],
            &[],
            &[],
            &off(),
        );
        assert_eq!(
            inventory["os_update"],
            json!({
                "state": "rolled-back",
                "digest": format!("sha256:{}", "b".repeat(64)),
                "reason": "health-check-failed",
                "failed_checks": ["qm-not-running"],
            })
        );
        // The image the device holds the reboot of is named so.
        let held = os::Update {
            state: os::UpdateState::AwaitingApproval,
            reason: None,
            failed_checks: vec![],
            ..update
        };
        let inventory = content(
            DID,
            &Desired::default(),
            &host,
            Some(&held),
            &[],
            &[],
            &[],
            &off(),
        );
        assert_eq!(inventory["os_update"]["state"], "awaiting-approval");
        assert_eq!(inventory["os_update"]["reason"], Value::Null);
        assert_eq!(inventory["os_update"]["failed_checks"], json!([]));
        // An update that was forced says so, with a key no other update has.
        let forced = os::Update {
            forced: true,
            ..held
        };
        let inventory = content(
            DID,
            &Desired::default(),
            &host,
            Some(&forced),
            &[],
            &[],
            &[],
            &off(),
        );
        assert_eq!(inventory["os_update"]["forced"], true);
    }

    /// The reconciler's entry of an app that runs its desired revision.
    fn entry(name: &str) -> Entry {
        Entry {
            name: name.into(),
            class: "independent".into(),
            revision: Some("sha256:1".into()),
            config_digest: Some("sha256:2".into()),
            update: Some(Update {
                state: UpdateState::Updated,
                reason: None,
                revision: Some("sha256:1".into()),
                failed_revision: None,
                forced: false,
            }),
        }
    }

    #[tokio::test]
    async fn a_listing_that_fails_lists_the_entries_with_nothing_read_of_qm() {
        let entries = vec![entry("ticker-extra"), entry("gateway")];

        let listed = listing(
            DID,
            "apps-not-listed",
            entries,
            |_| panic!("QM cannot be read"),
            Listed::unobserved,
        )
        .await;

        let unobserved = |name: &str| {
            json!({
                "name": name,
                "class": "independent",
                "revision": "sha256:1",
                "image_digest": null,
                "image_revision": null,
                "config_digest": "sha256:2",
                "unit_state": "unknown",
                "health": "none",
                "update": {
                    "state": "updated",
                    "reason": null,
                    "revision": "sha256:1",
                    "failed_revision": null,
                },
            })
        };
        assert_eq!(
            serde_json::to_value(&listed).expect("JSON"),
            json!([unobserved("ticker-extra"), unobserved("gateway")])
        );
    }

    /// A way to the fleet service whose broker refuses the first inventory
    /// that holds a signal, and notes when each inventory was sent.
    struct Refusing {
        connections: watch::Sender<u64>,
        refused: std::sync::atomic::AtomicBool,
        /// When each inventory with a signal was sent, and whether the
        /// broker took it.
        with_a_signal: std::sync::Mutex<Vec<(Instant, bool)>>,
    }

    impl Way for Refusing {
        fn connections(&self) -> watch::Receiver<u64> {
            self.connections.subscribe()
        }

        fn connected(&self) -> bool {
            *self.connections.borrow() > 0
        }

        async fn send(&self, message: UMessage) -> Result<(), Unsent> {
            let payload = message.payload.expect("a payload");
            let inventory: Value = serde_json::from_slice(&payload).expect("JSON");
            if inventory["signals"]["values"] == json!({}) {
                return Ok(());
            }
            let taken = self.refused.swap(true, std::sync::atomic::Ordering::SeqCst);
            self.with_a_signal
                .lock()
                .expect("the sends")
                .push((Instant::now(), taken));
            if taken {
                Ok(())
            } else {
                Err(Unsent::Failed("not authorized".into()))
            }
        }
    }

    // The agent learns of a connection and of a change on the device from
    // two places, and looks at them in no fixed order: each round here is one
    // draw of that order.
    #[tokio::test(start_paused = true)]
    async fn an_inventory_the_broker_refused_is_sent_again_after_5_s_whichever_of_connection_and_change_is_seen_first(
    ) {
        for round in 0..200 {
            let way = Refusing {
                connections: watch::Sender::new(0),
                refused: false.into(),
                with_a_signal: Vec::new().into(),
            };
            let (host, read) = watch::channel(Reading::answered(&status(), Some(&signals(&[]))));
            let (_desired, desired) = watch::channel(Desired::default());
            let (_apps, apps) = watch::channel(Report::default());
            let (_os, os) = watch::channel(os::Report::default());
            let (_metrics, metrics) = watch::channel(metrics::Report::default());
            let sources = Sources {
                host: read,
                desired,
                apps,
                os,
                metrics,
            };
            let nowhere = std::path::Path::new("/nonexistent");
            let observer = Observer::new(crate::apps::Config::new(nowhere, nowhere));

            tokio::select! {
                () = over(DID, Duration::from_secs(60), &way, sources, observer) => {}
                () = async {
                    // The agent waits, without a connection.
                    tokio::task::yield_now().await;
                    // A connection begins and a signal changes before the
                    // agent looks at either.
                    way.connections.send_replace(1);
                    let changed = signals(&[("accessory", "connected")]);
                    host.send_replace(Reading::answered(&status(), Some(&changed)));
                    tokio::time::sleep(Duration::from_secs(20)).await;
                } => {}
            }

            let sent = way.with_a_signal.lock().expect("the sends").clone();
            let taken: Vec<bool> = sent.iter().map(|(_, taken)| *taken).collect();
            assert_eq!(
                taken,
                [false, true],
                "round {round}: the refused one and the one after it"
            );
            assert_eq!(
                sent[1].0 - sent[0].0,
                SEND_AGAIN,
                "round {round}: the wait before it was sent again"
            );
        }
    }

    /// A way to the fleet service that is connected once the test says so
    /// and whose broker takes every inventory, noting when it was sent.
    struct Collecting {
        connections: watch::Sender<u64>,
        sent: std::sync::Mutex<Vec<(Instant, Value)>>,
    }

    impl Way for Collecting {
        fn connections(&self) -> watch::Receiver<u64> {
            self.connections.subscribe()
        }

        fn connected(&self) -> bool {
            *self.connections.borrow() > 0
        }

        async fn send(&self, message: UMessage) -> Result<(), Unsent> {
            let payload = message.payload.expect("a payload");
            let inventory: Value = serde_json::from_slice(&payload).expect("JSON");
            self.sent
                .lock()
                .expect("the sends")
                .push((Instant::now(), inventory));
            Ok(())
        }
    }

    impl Collecting {
        /// Waits until an inventory that `met` accepts was sent, for at most
        /// 10 s, and returns it with when it was sent.
        async fn until(&self, what: &str, met: impl Fn(&Value) -> bool) -> (Instant, Value) {
            let began = Instant::now();
            loop {
                let sent = self.sent.lock().expect("the sends").clone();
                if let Some(found) = sent.into_iter().find(|(_, inventory)| met(inventory)) {
                    return found;
                }
                assert!(
                    began.elapsed() < Duration::from_secs(10),
                    "{what}: not sent after 10 s; sent {:#?}",
                    self.sent.lock().expect("the sends")
                );
                tokio::time::sleep(Duration::from_millis(20)).await;
            }
        }
    }

    #[tokio::test]
    async fn an_inventory_is_sent_within_5_s_of_the_collection_changing_and_names_no_change_the_collection_does_not_tell_of(
    ) {
        let way = Collecting {
            connections: watch::Sender::new(0),
            sent: Vec::new().into(),
        };
        let taken = |change: u64| Desired {
            change,
            ..Desired::default()
        };
        let apps_of = |change: u64| Report {
            change,
            ..Report::default()
        };
        let os_of = |change: u64| os::Report {
            change,
            ..os::Report::default()
        };
        let (_host, host) = watch::channel(Reading::answered(&status(), None));
        let (desired_now, desired) = watch::channel(taken(7));
        let (apps_now, apps) = watch::channel(apps_of(7));
        let (os_now, os) = watch::channel(os_of(7));
        // The collection still tells of the change before.
        let (collection, metrics) = watch::channel(metrics::Report {
            change: 6,
            entry: metrics::Entry::inactive(),
        });
        let sources = Sources {
            host,
            desired,
            apps,
            os,
            metrics,
        };
        let nowhere = std::path::Path::new("/nonexistent");
        let observer = Observer::new(crate::apps::Config::new(nowhere, nowhere));
        let qm = |inventory: &Value| inventory["metrics"]["qm"].clone();

        tokio::select! {
            () = over(DID, Duration::from_secs(60), &way, sources, observer) => {}
            () = async {
                tokio::task::yield_now().await;
                way.connections.send_replace(1);
                let (_, first) = way.until("the first inventory", |_| true).await;
                assert_eq!(first["desired_change"], 6, "{first:#}");
                assert_eq!(
                    qm(&first),
                    json!({"state": "inactive", "interval_seconds": null, "reason": null})
                );
                assert_eq!(
                    first["metrics"].as_object().map(|keys| keys.len()),
                    Some(2),
                    "{first:#}"
                );
                assert_eq!(first["metrics"]["host"], json!({"state": "inactive"}));

                let changed = Instant::now();
                collection.send_replace(metrics::Report {
                    change: 7,
                    entry: metrics::Entry::active(5),
                });
                let (at, active) = way
                    .until("the inventory of the collection at 5 s", |inventory| {
                        inventory["desired_change"] == 7
                    })
                    .await;
                assert!(at - changed < Duration::from_secs(5), "{:?}", at - changed);
                assert_eq!(
                    qm(&active),
                    json!({"state": "active", "interval_seconds": 5, "reason": null})
                );

                // A desired state whose apps and OS image are worked out at
                // once is named only once the collection tells of it too.
                desired_now.send_replace(taken(8));
                apps_now.send_replace(apps_of(8));
                os_now.send_replace(os_of(8));
                tokio::time::sleep(Duration::from_millis(300)).await;
                let changed = Instant::now();
                collection.send_replace(metrics::Report {
                    change: 8,
                    entry: metrics::Entry::failed("some-reason"),
                });
                let (at, failed) = way
                    .until("the inventory of the collection that failed", |inventory| {
                        inventory["desired_change"] == 8
                    })
                    .await;
                assert!(at - changed < Duration::from_secs(5), "{:?}", at - changed);
                assert_eq!(
                    qm(&failed),
                    json!({"state": "failed", "interval_seconds": null, "reason": "some-reason"})
                );
                let sent = way.sent.lock().expect("the sends").clone();
                for (_, inventory) in &sent {
                    let change = inventory["desired_change"].as_u64().expect("a change");
                    let state = &inventory["metrics"]["qm"]["state"];
                    match change {
                        6 => assert_eq!(state, "inactive", "{inventory:#}"),
                        7 => assert_eq!(state, "active", "{inventory:#}"),
                        8 => assert_eq!(state, "failed", "{inventory:#}"),
                        _ => panic!("an inventory names the change {change}: {inventory:#}"),
                    }
                }
            } => {}
        }
    }

    #[tokio::test]
    async fn an_inventory_is_sent_within_5_s_of_the_hosts_metrics_changing() {
        let way = Collecting {
            connections: watch::Sender::new(0),
            sent: Vec::new().into(),
        };
        let told = |metrics: hostlink::Metrics| {
            Reading::answered(
                &Status {
                    metrics,
                    ..status()
                },
                None,
            )
        };
        let (host_now, host) = watch::channel(told(hostlink::Metrics::ACTIVE));
        let (_desired, desired) = watch::channel(Desired::default());
        let (_apps, apps) = watch::channel(Report::default());
        let (_os, os) = watch::channel(os::Report::default());
        let (_collection, metrics) = watch::channel(metrics::Report {
            change: 0,
            entry: metrics::Entry::inactive(),
        });
        let sources = Sources {
            host,
            desired,
            apps,
            os,
            metrics,
        };
        let nowhere = std::path::Path::new("/nonexistent");
        let observer = Observer::new(crate::apps::Config::new(nowhere, nowhere));
        let qm = json!({"state": "inactive", "interval_seconds": null, "reason": null});

        tokio::select! {
            () = over(DID, Duration::from_secs(60), &way, sources, observer) => {}
            () = async {
                tokio::task::yield_now().await;
                way.connections.send_replace(1);
                let (_, first) = way.until("the first inventory", |_| true).await;
                assert_eq!(
                    first["metrics"],
                    json!({"qm": qm, "host": {"state": "active"}}),
                    "{first:#}"
                );

                for (now, want) in [
                    (told(hostlink::Metrics::INACTIVE), json!({"state": "inactive"})),
                    (
                        Reading::unreachable(),
                        json!({"state": "unknown", "reason": "host-agent-unreachable"}),
                    ),
                    (told(hostlink::Metrics::ACTIVE), json!({"state": "active"})),
                ] {
                    let before = way.sent.lock().expect("the sends").len();
                    let changed = Instant::now();
                    host_now.send_replace(now);
                    // The first inventory sent since the change.
                    let (at, inventory) = loop {
                        let next = way.sent.lock().expect("the sends").get(before).cloned();
                        if let Some(next) = next {
                            break next;
                        }
                        assert!(
                            changed.elapsed() < Duration::from_secs(10),
                            "no inventory after the host's metrics changed to {want}"
                        );
                        tokio::time::sleep(Duration::from_millis(20)).await;
                    };
                    assert!(at - changed < Duration::from_secs(5), "{:?}", at - changed);
                    assert_eq!(inventory["metrics"]["host"], want, "{inventory:#}");
                    assert_eq!(inventory["metrics"]["qm"], qm, "{inventory:#}");
                }
            } => {}
        }
    }

    #[test]
    fn qm_is_asked_on_connect_at_the_interval_and_when_what_the_inventory_is_made_of_changed() {
        let sent = Inputs {
            host: Reading::answered(&status(), None),
            desired: Desired {
                change: 7,
                update_mode: "automatic".into(),
                invalid: false,
            },
            report: Report {
                change: 7,
                apps: vec![entry("ticker-extra")],
                pending: vec![],
                features: vec![],
            },
            os: os::Report {
                change: 7,
                os_update: None,
                pending: None,
            },
            metrics: metrics::Report {
                change: 7,
                entry: metrics::Entry::inactive(),
            },
        };
        // The desired state was taken in again as it was: nothing to ask.
        assert!(!observes("changed", Some(&sent), &sent.clone()));
        // Whatever woke it, the first inventory of a connection is made.
        for why in ["connected", "interval", "changed"] {
            assert!(observes(why, None, &sent), "{why} with nothing sent");
        }
        assert!(observes("connected", Some(&sent), &sent));
        assert!(observes("interval", Some(&sent), &sent));
        // Each of the five it is made of counts.
        let other_host = Inputs {
            host: Reading::unreachable(),
            ..sent.clone()
        };
        let other_desired = Inputs {
            desired: sent.desired.reached(6),
            ..sent.clone()
        };
        let other_report = Inputs {
            report: Report {
                change: 7,
                apps: vec![],
                pending: vec![],
                features: vec![],
            },
            ..sent.clone()
        };
        let other_os = Inputs {
            os: os::Report {
                change: 8,
                os_update: None,
                pending: None,
            },
            ..sent.clone()
        };
        let other_metrics = Inputs {
            metrics: metrics::Report {
                change: 7,
                entry: metrics::Entry::active(5),
            },
            ..sent.clone()
        };
        for (what, now) in [
            ("the host's reading", other_host),
            ("the desired state", other_desired),
            ("the reconciler's report", other_report),
            ("the OS update's report", other_os),
            ("the collection's report", other_metrics),
        ] {
            assert!(observes("changed", Some(&sent), &now), "{what}");
        }
    }
}
