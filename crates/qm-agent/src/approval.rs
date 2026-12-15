//! Who has to agree before a device in the update mode `safe` is disturbed,
//! and what the inventory says of a change that waits for it.
//!
//! A change that restarts an app, removes one that runs, stops a running
//! feature the device is to have no more, or reboots the device into
//! another OS image needs two approvals, in either order: the
//! operator's, which the desired state carries as a decision for the
//! change's id, and the device's, which is the signal [`SIGNAL`] having the
//! value `true` and nothing else. [`decide`] is the whole rule, and
//! [`Approvals`] applies it to the changes of one desired state.
//!
//! A desired state an operator forced needs neither: every change of it is
//! activated, held until then or staged later, but one the operator denied,
//! which takes an approval to take back ([`Approvals::forcing`]).
//!
//! A change is named by an id the device makes of what the change disturbs
//! and of what it brings, so that the fleet service and the device mean the
//! same change without asking each other: [`app_id`], [`removal_id`],
//! [`stop_id`] and [`os_id`].

use serde::{Deserialize, Serialize};
use serde_json::Value;

/// The signal whose value `true` is the device's approval.
pub const SIGNAL: &str = "safe-to-update";

/// What an operator decided of a change.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Deserialize)]
#[serde(rename_all = "lowercase")]
pub enum Decision {
    Approved,
    Denied,
}

/// An operator's decision as the desired state carries it.
#[derive(Clone, Debug, PartialEq, Eq, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct Approval {
    /// The id of the change the decision is for.
    pub id: String,
    pub decision: Decision,
}

/// Where the operator's approval of a change stands.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Operator {
    Approved,
    Denied,
    /// The desired state carries no decision for the change.
    None,
}

/// Where the device's approval stands.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "kebab-case")]
pub enum Device {
    /// The signal is `true`.
    Approved,
    /// The signal has another value.
    NotSafe,
    /// The signals are unknown, or the signal was never set.
    Unavailable,
}

impl Device {
    /// The device's approval in the signals as the inventory holds them
    /// (`host::Reading`): approved only while they are known and hold
    /// [`SIGNAL`] with the value `true`, as it is written here. Any other
    /// value of it is not safe, and signals that are unknown, or that do
    /// not hold it, say nothing.
    #[must_use]
    pub fn read(signals: &Value) -> Device {
        if signals["state"] != KNOWN {
            return Device::Unavailable;
        }
        match &signals["values"][SIGNAL] {
            Value::Null => Device::Unavailable,
            Value::String(value) if value == APPROVES => Device::Approved,
            _ => Device::NotSafe,
        }
    }
}

/// The `state` of signals the host agent told.
const KNOWN: &str = "known";

/// The value of [`SIGNAL`] that approves.
const APPROVES: &str = "true";

/// Why a change waits while the device's approval cannot be read.
pub const DEVICE_STATE_UNAVAILABLE: &str = "device-state-unavailable";

/// Why a change waits while the device says it is not safe to update.
pub const DEVICE_NOT_SAFE: &str = "device-not-safe";

/// Why a change waits that the device approves and no operator decided.
pub const OPERATOR_APPROVAL_MISSING: &str = "operator-approval-missing";

/// Why a change waits that the device approves and an operator denied.
pub const OPERATOR_DENIED: &str = "operator-denied";

/// The state of a change that is held back.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "kebab-case")]
pub enum State {
    AwaitingApproval,
    Denied,
}

/// What a change disturbs.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
#[serde(rename_all = "lowercase")]
pub enum Kind {
    App,
    Os,
    /// The stop of a feature that runs and that the desired state names no
    /// more.
    Feature,
}

/// A change the device holds back, as the inventory lists it.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Change {
    pub id: String,
    pub kind: Kind,
    /// The app's name, the feature's name, or `os`.
    pub target: String,
    /// What the change would do.
    pub summary: String,
    pub state: State,
    /// Why the change waits.
    pub reason: String,
    pub operator: Operator,
    pub device: Device,
}

/// Whether a change is held back with these approvals: its state and the
/// reason it waits, or none for a change that may be activated, which is
/// one both approved.
///
/// A change the operator denied is `Denied`, and any other one that waits
/// `AwaitingApproval`. The reason is the device's first: that its approval
/// cannot be read, else that it is not safe, and only then the operator's
/// part, that the approval is missing or that the change was denied.
#[must_use]
pub fn decide(operator: Operator, device: Device) -> Option<(State, &'static str)> {
    let state = match operator {
        Operator::Denied => State::Denied,
        Operator::Approved | Operator::None => State::AwaitingApproval,
    };
    let reason = match (device, operator) {
        (Device::Unavailable, _) => DEVICE_STATE_UNAVAILABLE,
        (Device::NotSafe, _) => DEVICE_NOT_SAFE,
        (Device::Approved, Operator::None) => OPERATOR_APPROVAL_MISSING,
        (Device::Approved, Operator::Denied) => OPERATOR_DENIED,
        (Device::Approved, Operator::Approved) => return None,
    };
    Some((state, reason))
}

/// How many characters of a revision or a digest name a change.
const SHORT: usize = 12;

/// The first [`SHORT`] characters of a revision or a digest, after the
/// `sha256:` it begins with if it does.
fn short(digest: &str) -> String {
    digest
        .strip_prefix("sha256:")
        .unwrap_or(digest)
        .chars()
        .take(SHORT)
        .collect()
}

/// The id of the change that brings the app `name` to `revision`.
#[must_use]
pub fn app_id(name: &str, revision: &str) -> String {
    format!("app-{name}-{}", short(revision))
}

/// The id of the change that removes the app `name`.
#[must_use]
pub fn removal_id(name: &str) -> String {
    format!("app-{name}-removal")
}

/// The id of the change that stops the feature `name`, which the desired
/// state names no more, to remove it. There is one such change for a
/// feature, whatever its revision.
#[must_use]
pub fn stop_id(name: &str) -> String {
    format!("feature-{name}-stop")
}

/// The id of the change that reboots the device into the image of `digest`.
#[must_use]
pub fn os_id(digest: &str) -> String {
    format!("os-{}", short(digest))
}

/// The `target` of a change of the OS image.
const OS: &str = "os";

/// The approvals a desired state's changes are decided with: the operator's
/// decisions it carries, the device's approval as it was last read, and
/// whether an operator forced the desired state.
#[derive(Clone, Copy, Debug)]
pub struct Approvals<'a> {
    decisions: &'a [Approval],
    device: Device,
    force: bool,
}

impl<'a> Approvals<'a> {
    /// The approvals of a desired state that carries `decisions`, on a
    /// device whose own approval is `device`.
    #[must_use]
    pub fn new(decisions: &'a [Approval], device: Device) -> Approvals<'a> {
        Approvals {
            decisions,
            device,
            force: false,
        }
    }

    /// The same approvals for a desired state an operator forced, when
    /// `force` says so: no change of it is held back but one the operator
    /// denied.
    #[must_use]
    pub fn forcing(self, force: bool) -> Approvals<'a> {
        Approvals { force, ..self }
    }

    /// Whether the change `id` is activated only because the desired state
    /// was forced: the operator did not deny it, and the operator and the
    /// device have not both approved it.
    #[must_use]
    pub fn forces(&self, id: &str) -> bool {
        let operator = self.operator(id);
        self.force && operator != Operator::Denied && decide(operator, self.device).is_some()
    }

    /// The operator's approval of the change `id`: the first decision the
    /// desired state carries for it.
    #[must_use]
    pub fn operator(&self, id: &str) -> Operator {
        match self.decisions.iter().find(|approval| approval.id == id) {
            Some(approval) => match approval.decision {
                Decision::Approved => Operator::Approved,
                Decision::Denied => Operator::Denied,
            },
            None => Operator::None,
        }
    }

    /// The restart of the app `name` for `revision` as a change that is
    /// held back, or none when both approved it or the desired state was
    /// forced and the operator did not deny it.
    #[must_use]
    pub fn restart(&self, name: &str, revision: &str) -> Option<Change> {
        let summary = format!("restart {name} for revision {}", short(revision));
        self.held(app_id(name, revision), Kind::App, name, summary)
    }

    /// The removal of the app `name`, which runs, as a change that is held
    /// back, or none when both approved it or the desired state was forced
    /// and the operator did not deny it.
    #[must_use]
    pub fn removal(&self, name: &str) -> Option<Change> {
        self.held(removal_id(name), Kind::App, name, format!("remove {name}"))
    }

    /// The stop of the feature `name`, which runs and which the desired
    /// state names no more, as a change that is held back, or none when
    /// both approved it or the desired state was forced and the operator
    /// did not deny it.
    #[must_use]
    pub fn stop(&self, name: &str) -> Option<Change> {
        self.held(stop_id(name), Kind::Feature, name, format!("stop {name}"))
    }

    /// The reboot into the OS image of `digest` as a change that is held
    /// back, or none when both approved it or the desired state was forced
    /// and the operator did not deny it.
    #[must_use]
    pub fn reboot(&self, digest: &str) -> Option<Change> {
        let summary = format!("reboot into {}", short(digest));
        self.held(os_id(digest), Kind::Os, OS, summary)
    }

    /// The change `id` as the inventory lists it while it is held back.
    fn held(&self, id: String, kind: Kind, target: &str, summary: String) -> Option<Change> {
        let operator = self.operator(&id);
        if self.force && operator != Operator::Denied {
            return None;
        }
        let (state, reason) = decide(operator, self.device)?;
        Some(Change {
            id,
            kind,
            target: target.into(),
            summary,
            state,
            reason: reason.into(),
            operator,
            device: self.device,
        })
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn a_change_waits_for_the_device_first_then_for_the_operator_and_is_denied_once_the_operator_denied(
    ) {
        use State::{AwaitingApproval, Denied};
        for (operator, device, held) in [
            (
                Operator::None,
                Device::Unavailable,
                Some((AwaitingApproval, "device-state-unavailable")),
            ),
            (
                Operator::None,
                Device::NotSafe,
                Some((AwaitingApproval, "device-not-safe")),
            ),
            (
                Operator::None,
                Device::Approved,
                Some((AwaitingApproval, "operator-approval-missing")),
            ),
            (
                Operator::Approved,
                Device::Unavailable,
                Some((AwaitingApproval, "device-state-unavailable")),
            ),
            (
                Operator::Approved,
                Device::NotSafe,
                Some((AwaitingApproval, "device-not-safe")),
            ),
            // Both approved: nothing is pending, the change is activated.
            (Operator::Approved, Device::Approved, None),
            (
                Operator::Denied,
                Device::Unavailable,
                Some((Denied, "device-state-unavailable")),
            ),
            (
                Operator::Denied,
                Device::NotSafe,
                Some((Denied, "device-not-safe")),
            ),
            (
                Operator::Denied,
                Device::Approved,
                Some((Denied, "operator-denied")),
            ),
        ] {
            assert_eq!(
                decide(operator, device),
                held,
                "the operator {operator:?}, the device {device:?}"
            );
        }
    }

    #[test]
    fn the_device_approves_only_while_the_signals_are_known_and_safe_to_update_is_true() {
        let known = |values: Value| json!({"state": "known", "values": values});
        for (signals, device) in [
            (known(json!({"safe-to-update": "true"})), Device::Approved),
            (
                known(json!({"safe-to-update": "true", "door": "open", "safe": "false"})),
                Device::Approved,
            ),
            (known(json!({"safe-to-update": "false"})), Device::NotSafe),
            (known(json!({"safe-to-update": "TRUE"})), Device::NotSafe),
            (known(json!({"safe-to-update": "True"})), Device::NotSafe),
            (known(json!({"safe-to-update": "1"})), Device::NotSafe),
            (known(json!({"safe-to-update": "yes"})), Device::NotSafe),
            (known(json!({"safe-to-update": " true"})), Device::NotSafe),
            (known(json!({"safe-to-update": ""})), Device::NotSafe),
            (known(json!({})), Device::Unavailable),
            (
                known(json!({"safe": "true", "safe-to-update-now": "true", "update": "true"})),
                Device::Unavailable,
            ),
            (
                json!({"state": "unknown", "reason": "device-state-unavailable"}),
                Device::Unavailable,
            ),
            (
                json!({"state": "unknown", "reason": "host-agent-unreachable"}),
                Device::Unavailable,
            ),
            // Values nobody vouches for are no approval.
            (
                json!({"state": "unknown", "values": {"safe-to-update": "true"}}),
                Device::Unavailable,
            ),
            (Value::Null, Device::Unavailable),
        ] {
            assert_eq!(Device::read(&signals), device, "{signals}");
        }
    }

    #[test]
    fn a_change_is_named_by_what_it_disturbs_and_the_first_twelve_digits_of_what_it_brings() {
        let digest = format!("sha256:{}{}", "0123456789ab", "c".repeat(52));
        assert_eq!(
            app_id("ticker-extra", &digest),
            "app-ticker-extra-0123456789ab"
        );
        assert_eq!(os_id(&digest), "os-0123456789ab");
        assert_eq!(removal_id("ticker-extra"), "app-ticker-extra-removal");
        // A revision that is shorter, or no SHA-256, is named by what it has.
        assert_eq!(app_id("a", "sha256:abc"), "app-a-abc");
        assert_eq!(app_id("a", "0123456789abcdef"), "app-a-0123456789ab");
    }

    #[test]
    fn a_change_is_listed_with_the_first_decision_for_its_id_and_not_at_all_once_both_approved() {
        let decision = |id: &str, decision| Approval {
            id: id.into(),
            decision,
        };
        let revision = format!("sha256:{}", "2".repeat(64));
        let decisions = [
            decision("app-ticker-extra-222222222222", Decision::Denied),
            decision("app-ticker-extra-222222222222", Decision::Approved),
            decision("app-ticker-extra-removal", Decision::Approved),
            decision("os-222222222222", Decision::Approved),
        ];
        let safe = Approvals::new(&decisions, Device::Approved);
        assert_eq!(
            serde_json::to_value(safe.restart("ticker-extra", &revision)).expect("JSON"),
            json!({
                "id": "app-ticker-extra-222222222222",
                "kind": "app",
                "target": "ticker-extra",
                "summary": "restart ticker-extra for revision 222222222222",
                "state": "denied",
                "reason": "operator-denied",
                "operator": "denied",
                "device": "approved",
            })
        );
        assert_eq!(safe.removal("ticker-extra"), None);
        assert_eq!(safe.reboot(&revision), None);
        // A decision for another change is none for this one.
        assert_eq!(safe.operator("app-ticker-222222222222"), Operator::None);
        assert_eq!(safe.operator("os-22222222222"), Operator::None);

        let unsafe_now = Approvals::new(&decisions, Device::NotSafe);
        assert_eq!(
            serde_json::to_value(unsafe_now.reboot(&revision)).expect("JSON"),
            json!({
                "id": "os-222222222222",
                "kind": "os",
                "target": "os",
                "summary": "reboot into 222222222222",
                "state": "awaiting-approval",
                "reason": "device-not-safe",
                "operator": "approved",
                "device": "not-safe",
            })
        );
        // Force lets every change go but the one the operator denied, and is
        // what activates only a change that would wait without it.
        let forced = unsafe_now.forcing(true);
        assert_eq!(forced.reboot(&revision), None);
        assert_eq!(forced.removal("ticker-extra"), None);
        assert_eq!(
            forced.restart("ticker-extra", &revision),
            unsafe_now.restart("ticker-extra", &revision)
        );
        assert_eq!(forced.restart("ticker", &revision), None);
        assert!(forced.forces("os-222222222222"));
        assert!(forced.forces("app-ticker-222222222222"));
        assert!(!forced.forces("app-ticker-extra-222222222222"));
        assert!(!safe.forcing(true).forces("os-222222222222"));
        assert!(safe.forcing(true).forces("app-ticker-222222222222"));
        assert!(!unsafe_now.forces("os-222222222222"));
        assert!(!unsafe_now.forcing(false).forces("os-222222222222"));

        let undecided = Approvals::new(&[], Device::Unavailable);
        assert_eq!(
            serde_json::to_value(undecided.removal("ticker-extra")).expect("JSON"),
            json!({
                "id": "app-ticker-extra-removal",
                "kind": "app",
                "target": "ticker-extra",
                "summary": "remove ticker-extra",
                "state": "awaiting-approval",
                "reason": "device-state-unavailable",
                "operator": "none",
                "device": "unavailable",
            })
        );
    }
}
