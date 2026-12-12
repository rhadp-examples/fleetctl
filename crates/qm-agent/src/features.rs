//! The features of the desired state: apps the device gets when something
//! calls for them, and what the inventory says of each.
//!
//! A feature is an app whose image is pulled and whose unit the agent
//! writes, as an independent app's are, and it is installed, checked and
//! kept by the apps' reconciler (see [`crate::apps`]), in the state
//! directory and the units directory the apps have theirs in. What differs
//! is decided here, for each feature of the desired state by itself
//! ([`plan`]):
//!
//! - A feature **without a signal** is installed and started, and has the
//!   health timeout to be running and healthy, as an independent app has.
//!   Its first revision is activated in either update mode without an
//!   approval: nothing of it runs that a start could disturb. A later
//!   revision restarts what runs, and waits in the update mode `safe` as
//!   the restart of an app does.
//! - A feature **with a signal** is installed and not started when an
//!   operator asked for it to be pre-staged, when the device is entitled to
//!   it, or when it is installed already: its image is pulled, its config
//!   files and its unit are put in place, and systemd reads the unit, which
//!   has no `[Install]` section, so that nothing starts it but a
//!   `systemctl start`. No approval is asked for, and nothing is checked:
//!   nothing runs. A later revision of it replaces what is in place the
//!   same way.
//! - Any other feature with a signal is left alone: nothing of it is on the
//!   device, and it has no entry.
//!
//! Nothing here, and nothing in the reconciler, knows a feature or a signal
//! by its name: both are what the desired state says.
//!
//! # What the inventory lists
//!
//! The reconciler says of each feature it has a plan for where it stands,
//! an [`Entry`], in the order of the desired state: `Active` for one that
//! is installed and started, `Staged` for one that is installed and not
//! started, `Pending` for one that is not installed yet, with the reason
//! `installing` while the reconciler is at it and an app's reason while the
//! booted OS image is too old for it, and `Failed` for one that is not
//! installed because its revision failed, with the reason an app's update
//! has then. A feature that is installed says where its update stands as
//! an app does, also when a later revision of it failed or waits. The
//! [`Observer`](crate::apps::Observer) adds what QM says of an installed
//! one when an inventory is made ([`Listed`]).

use serde::Serialize;

use crate::apps::{Health, Update, UpdateState};
use crate::desired::Feature;

/// Why a feature is `Pending` while the reconciler installs it.
pub const INSTALLING: &str = "installing";

/// What the reconciler does for a feature of the desired state.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Plan {
    /// It is installed and started.
    Start,
    /// It is installed, and started by nothing here.
    Stage,
    /// Nothing of it is brought to the device.
    Nothing,
}

/// What the reconciler does for `feature`, of which a revision is in place
/// on the device when it is `installed`: a feature without a signal runs
/// whenever it is installed, and one with a signal is installed ahead only
/// when an operator asked for that or the device is entitled to it, and is
/// kept at the revision the desired state names once it is installed.
#[must_use]
pub fn plan(feature: &Feature, installed: bool) -> Plan {
    match feature.signal {
        None => Plan::Start,
        Some(_) if feature.prestage || feature.entitled || installed => Plan::Stage,
        Some(_) => Plan::Nothing,
    }
}

/// What the reconciler has in place of a feature.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct InPlace<'a> {
    /// The revision in place.
    pub revision: &'a str,
    /// Whether it was started.
    pub started: bool,
}

/// Where a feature stands on the device.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Serialize)]
pub enum State {
    /// Installed and started.
    Active,
    /// Installed and not started.
    Staged,
    /// Not installed yet, for the reason beside it.
    Pending,
    /// Asked for, and refused by the fleet service.
    NotEntitled,
    /// Not installed, after a revision of it failed.
    Failed,
}

/// What the reconciler says of a feature.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Entry {
    pub name: String,
    pub state: State,
    /// Why the feature is `Pending` or `Failed`.
    pub reason: Option<String>,
    /// The signal the desired state names for it, as it names it.
    pub signal: Option<String>,
    /// The revision in place; for a feature without one, the revision the
    /// desired state names, which is the one that failed for a feature that
    /// is `Failed`.
    pub revision: Option<String>,
    /// Where its update stands, as an app's does: for a feature that is
    /// installed, and for no other.
    pub update: Option<Update>,
}

impl Entry {
    /// The entry of `feature` with what is `in_place` of it, if anything,
    /// and where its update stands.
    #[must_use]
    pub fn of(feature: &Feature, in_place: Option<InPlace>, update: Update) -> Entry {
        let (state, reason, revision, update) = match in_place {
            Some(InPlace { revision, started }) => {
                let state = if started {
                    State::Active
                } else {
                    State::Staged
                };
                (state, None, Some(revision.to_string()), Some(update))
            }
            None => {
                let (state, reason) = match update.state {
                    UpdateState::Failed => (State::Failed, update.reason),
                    UpdateState::Blocked => (State::Pending, update.reason),
                    _ => (State::Pending, Some(INSTALLING.into())),
                };
                (state, reason, update.revision, None)
            }
        };
        Entry {
            name: feature.app.name.clone(),
            state,
            reason,
            signal: feature.signal.clone(),
            revision,
            update,
        }
    }

    /// Takes in a state the update of the feature passes, which shows only
    /// in the update of one that is installed.
    pub fn passing(&mut self, update: Update) {
        if self.update.is_some() {
            self.update = Some(update);
        }
    }
}

/// What the inventory adds to a feature that is installed.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Installed {
    pub update: Update,
    /// What `systemctl is-active` prints for the feature's service;
    /// `unknown` when it prints nothing or cannot be run.
    pub unit_state: String,
    pub health: Health,
}

/// A feature as the inventory lists it: what the reconciler says of it and,
/// for one that is installed, what QM said of it when the inventory was
/// made. An entry of a feature that is not installed has no `update`, no
/// `unit_state` and no `health`.
#[derive(Clone, Debug, PartialEq, Eq, Serialize)]
pub struct Listed {
    pub name: String,
    pub state: State,
    pub reason: Option<String>,
    pub signal: Option<String>,
    pub revision: Option<String>,
    #[serde(flatten)]
    pub installed: Option<Installed>,
}

impl Listed {
    /// The feature of `entry`, with what was `observed` of its unit and its
    /// health if it is installed.
    #[must_use]
    pub fn of(entry: Entry, observed: impl FnOnce() -> (String, Health)) -> Listed {
        let installed = entry.update.map(|update| {
            let (unit_state, health) = observed();
            Installed {
                update,
                unit_state,
                health,
            }
        });
        Listed {
            name: entry.name,
            state: entry.state,
            reason: entry.reason,
            signal: entry.signal,
            revision: entry.revision,
            installed,
        }
    }

    /// The feature of `entry` with nothing read of QM: a unit in an unknown
    /// state and no health, for one that is installed.
    #[must_use]
    pub fn unobserved(entry: Entry) -> Listed {
        Listed::of(entry, || (crate::apps::UNKNOWN.into(), Health::None))
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;
    use crate::desired::App;

    /// A feature of a desired state with this signal.
    fn feature(signal: Option<&str>, prestage: bool, entitled: bool) -> Feature {
        Feature {
            app: App {
                name: "f".into(),
                class: "feature-on-demand".into(),
                image: Some("quay.io/ns/f@sha256:1".into()),
                config_files: vec![],
                activation: "restart".into(),
                min_os_version: None,
                revision: "sha256:2".into(),
                config_digest: "sha256:3".into(),
            },
            signal: signal.map(Into::into),
            prestage,
            entitled,
        }
    }

    /// An update of the feature's revision in `state` for `reason`.
    fn update(state: UpdateState, reason: Option<&str>) -> Update {
        Update {
            state,
            reason: reason.map(Into::into),
            revision: Some("sha256:2".into()),
            failed_revision: None,
            forced: false,
        }
    }

    #[test]
    fn plans_a_start_without_a_signal_and_staging_only_for_who_asked_or_has_it() {
        for (signal, prestage, entitled, installed, planned) in [
            (None, false, false, false, Plan::Start),
            (None, true, true, true, Plan::Start),
            (Some("a=1"), true, false, false, Plan::Stage),
            (Some("a=1"), false, true, false, Plan::Stage),
            (Some("a=1"), true, true, false, Plan::Stage),
            (Some("a=1"), false, false, true, Plan::Stage),
            (Some("a=1"), false, false, false, Plan::Nothing),
            // A signal is a text here, whatever it says.
            (Some(""), false, false, false, Plan::Nothing),
            (Some("safe-to-update=true"), false, true, false, Plan::Stage),
        ] {
            assert_eq!(
                plan(&feature(signal, prestage, entitled), installed),
                planned,
                "{signal:?}, pre-staged {prestage}, entitled {entitled}, installed {installed}"
            );
        }
    }

    #[test]
    fn says_of_a_feature_what_is_in_place_and_else_why_nothing_is() {
        let wanted = feature(Some("a=1"), true, false);
        let in_place = |started| {
            Some(InPlace {
                revision: "sha256:1",
                started,
            })
        };
        let held = update(UpdateState::AwaitingApproval, None);
        for (in_place, update, state, reason, revision, told) in [
            (
                in_place(true),
                held.clone(),
                State::Active,
                None,
                "sha256:1",
                true,
            ),
            (
                in_place(false),
                update(UpdateState::Failed, Some("pull-failed")),
                State::Staged,
                None,
                "sha256:1",
                true,
            ),
            (
                None,
                update(UpdateState::Staging, None),
                State::Pending,
                Some("installing"),
                "sha256:2",
                false,
            ),
            (
                None,
                update(UpdateState::Blocked, Some("os-too-old")),
                State::Pending,
                Some("os-too-old"),
                "sha256:2",
                false,
            ),
            (
                None,
                update(UpdateState::Failed, Some("pull-failed")),
                State::Failed,
                Some("pull-failed"),
                "sha256:2",
                false,
            ),
        ] {
            let entry = Entry::of(&wanted, in_place, update.clone());
            assert_eq!(
                entry,
                Entry {
                    name: "f".into(),
                    state,
                    reason: reason.map(Into::into),
                    signal: Some("a=1".into()),
                    revision: Some(revision.into()),
                    update: told.then_some(update),
                }
            );
        }

        // Only a feature that is installed has an update to pass a state.
        let mut installed = Entry::of(&wanted, in_place(true), held.clone());
        installed.passing(update(UpdateState::Activating, None));
        assert_eq!(
            installed.update.map(|update| update.state),
            Some(UpdateState::Activating)
        );
        let mut absent = Entry::of(&wanted, None, update(UpdateState::Staging, None));
        absent.passing(update(UpdateState::Activating, None));
        assert_eq!(absent.update, None);
    }

    #[test]
    fn lists_what_qm_says_only_of_a_feature_that_is_installed() {
        let wanted = feature(None, false, false);
        let in_place = InPlace {
            revision: "sha256:2",
            started: true,
        };
        let installed = Entry::of(&wanted, Some(in_place), update(UpdateState::Updated, None));
        assert_eq!(
            serde_json::to_value(Listed::unobserved(installed)).expect("JSON"),
            json!({
                "name": "f",
                "state": "Active",
                "reason": null,
                "signal": null,
                "revision": "sha256:2",
                "update": {
                    "state": "Updated",
                    "reason": null,
                    "revision": "sha256:2",
                    "failed_revision": null,
                },
                "unit_state": "unknown",
                "health": "none",
            })
        );
        let absent = Entry::of(
            &wanted,
            None,
            update(UpdateState::Failed, Some("pull-failed")),
        );
        let listed = Listed::of(absent, || {
            panic!("QM is not asked of what is not installed")
        });
        assert_eq!(
            serde_json::to_value(listed).expect("JSON"),
            json!({
                "name": "f",
                "state": "Failed",
                "reason": "pull-failed",
                "signal": null,
                "revision": "sha256:2",
            })
        );
    }
}
