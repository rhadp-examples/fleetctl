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
//! # Signals
//!
//! A feature's signal is `<name>=<value>`, split at its first `=`, and it is
//! on exactly while the pairs the device-state service holds have that name
//! with that value ([`Signals::holds`]); nothing else decides
//! ([`switch`]). Each reconcile takes the signals as the host agent last
//! answered them and, before anything is pulled:
//!
//! - **starts** a feature that is in place and not started when its signal
//!   is on, with `systemctl start`, and has it for started when that
//!   succeeded. One that is put in place by the same reconcile is started
//!   when that is done. Nothing waits for an approval, in either update
//!   mode: nothing of it runs.
//! - **stops** a feature that was started when its signal is off, with
//!   `systemctl stop`, and keeps everything of it in place. That waits for
//!   no approval either: the device's own signal asked for it.
//!
//! While the signals are unknown, because the host agent or the
//! device-state service does not answer, nothing is started and nothing is
//! stopped. A reconciler that has not reconciled on known signals yet, as
//! in an agent that just started, starts every feature whose signal is on,
//! also one it kept as started: QM may have started again with the agent,
//! and nothing but the agent starts the unit of a feature with a signal.
//!
//! # Asking for a feature
//!
//! A feature whose signal is on and of which nothing is installed, because
//! no operator pre-staged it and the device holds no entitlement for it, or
//! because it is only one of the features the device could ask for
//! (`available_features`), is called for ([`called_for`]). The agent asks
//! the fleet service for each such feature once ([`Fleet::request`]), and
//! what came of that is part of what the next reconcile is told
//! ([`Demand`]):
//!
//! - **granted**: a feature of the desired state is installed and started.
//!   The fleet service grants what the device's desired state names there,
//!   so the agent fetches its desired state after the answer, and a feature
//!   it could only ask for is installed once that names it.
//! - **refused**: the feature is listed as `NotEntitled` while its signal
//!   is on, and nothing of it is brought to the device. It is asked for
//!   again when its signal turns on anew, or when the device takes in a
//!   desired state of another change.
//! - **no answer**, or no connection to ask over: the feature is listed as
//!   `Pending` for [`OFFLINE`] while its signal is on, and asked for when
//!   the next connection begins, or after a pause when the request failed
//!   on a connection that is up.
//!
//! A signal that turns off takes the entry, and the question, with it.
//!
//! # Removing
//!
//! A feature that is installed and that the desired state names among its
//! features no more, because an entitlement ended or was revoked or an
//! operator removed it, is removed by the reconciler as an independent app
//! that left is: it is stopped, and its unit, its config files, its images,
//! its data volume and what the agent kept of it are deleted, first in the
//! reconcile, and it has no entry any more. One that is installed and not
//! started goes so in either update mode. In the update mode `safe` the stop
//! of one that runs is a change that waits for the operator's approval and
//! the device's ([`crate::approval::stop_id`]): until both are there, or the
//! operator forces the desired state, the feature keeps running and keeps
//! its entry, `Active`, with an update that waits for `removal`. While the
//! desired state still tells the feature's signal, as one of the features
//! the device could ask for, that signal turning off stops it as it stops
//! any feature, without an approval, and what does not run is removed at
//! once. A feature that is removed while its signal is on, and that the
//! device could ask for, is called for as any feature the device does not
//! have.
//!
//! # What the inventory lists
//!
//! The reconciler says of each feature it has a plan for where it stands,
//! an [`Entry`], in the order of the desired state: `Active` for one that
//! is installed and started, `Staged` for one that is installed and not
//! started, `Pending` for one that is not installed yet, with the reason
//! `installing` while the reconciler is at it, an app's reason while the
//! booted OS image is too old for it and `offline` while the fleet service
//! could not be asked for it, `NotEntitled` for one the fleet service
//! refused, and `Failed` for one that is not installed because its revision
//! failed, with the reason an app's update has then. A feature that is installed says where its update stands as
//! an app does, also when a later revision of it failed or waits. The
//! [`Observer`](crate::apps::Observer) adds what QM says of an installed
//! one when an inventory is made ([`Listed`]).

use std::collections::BTreeMap;
use std::sync::Arc;
use std::time::Duration;

use async_trait::async_trait;
use serde::Serialize;
use serde_json::Value;
use tokio::sync::watch;
use tokio::time::Instant;

use crate::apps::{Health, Update, UpdateState};
use crate::desired::{DesiredState, Feature};

/// Why a feature is `Pending` while the reconciler installs it.
pub const INSTALLING: &str = "installing";

/// Why a feature is `Pending` while the fleet service could not be asked for
/// it.
pub const OFFLINE: &str = "offline";

/// The pause before the fleet service is asked again for a feature after a
/// request that was not answered, on a connection that is still up.
pub const ASK_AGAIN: Duration = Duration::from_secs(5);

/// The `state` of signals the host agent told.
const KNOWN: &str = "known";

/// The signals of the device as a feature is decided by them.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub enum Signals {
    /// The host agent, or the device-state service, did not tell them.
    #[default]
    Unknown,
    /// The pairs the device-state service holds, each a name with its value.
    Known(BTreeMap<String, String>),
}

impl Signals {
    /// The signals in what the host agent last answered, as the inventory
    /// holds them (`host::Reading`): known only while their `state` says
    /// so, with every pair of `values` whose value is a text.
    #[must_use]
    pub fn read(signals: &Value) -> Signals {
        if signals["state"] != KNOWN {
            return Signals::Unknown;
        }
        let pairs = signals["values"].as_object().into_iter().flatten();
        Signals::Known(
            pairs
                .filter_map(|(name, value)| Some((name.clone(), value.as_str()?.to_string())))
                .collect(),
        )
    }

    /// Whether the pairs hold `signal`, a `<name>=<value>` split at its
    /// first `=`: the name with exactly that value. A signal without a `=`
    /// or without a name is held by no pairs. `None` while the signals are
    /// unknown.
    #[must_use]
    pub fn holds(&self, signal: &str) -> Option<bool> {
        let Signals::Known(pairs) = self else {
            return None;
        };
        Some(signal.split_once('=').is_some_and(|(name, value)| {
            !name.is_empty() && pairs.get(name).is_some_and(|held| held == value)
        }))
    }
}

/// What a feature's signal says of it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Switch {
    /// The device holds the signal: the feature runs.
    On,
    /// The device does not hold it: the feature does not run.
    Off,
}

/// What `signals` say of a feature with this signal, which is decided by
/// comparing the two and by nothing else: `None` for a feature without a
/// signal, which no signal switches, and while the signals are unknown.
#[must_use]
pub fn switch(signal: Option<&str>, signals: &Signals) -> Option<Switch> {
    let on = signals.holds(signal?)?;
    Some(if on { Switch::On } else { Switch::Off })
}

/// What each feature of `desired` is switched to by `signals`: those of its
/// features, in their order, then those it could ask for.
#[must_use]
pub fn switches(desired: &DesiredState, signals: &Signals) -> Vec<Option<Switch>> {
    let wanted = desired.features.iter().map(|feature| &feature.signal);
    let available = desired.available_features.iter().map(|one| &one.signal);
    wanted
        .chain(available)
        .map(|signal| switch(signal.as_deref(), signals))
        .collect()
}

/// Where the request for a feature that is called for stands.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Asked {
    /// The fleet service could not be asked, or did not answer.
    Offline,
    /// The fleet service granted the feature.
    Granted,
    /// The fleet service refused the feature.
    Refused,
}

/// What calls for the features of a device beyond its desired state: the
/// signals the device holds, and what came of asking the fleet service for
/// the features that are called for and not installed, by their names. The
/// default calls for nothing: the signals are unknown, and nothing was
/// asked.
#[derive(Clone, Debug, Default, PartialEq, Eq)]
pub struct Demand {
    pub signals: Signals,
    pub asked: BTreeMap<String, Asked>,
}

impl Demand {
    /// Whether the fleet service granted the feature `name` for a signal
    /// that is on.
    fn grants(&self, name: &str, signal: Option<&str>) -> bool {
        self.asked.get(name) == Some(&Asked::Granted)
            && switch(signal, &self.signals) == Some(Switch::On)
    }
}

/// The features of `desired` that are called for with `signals` and that
/// the device has to ask the fleet service for, by their names: every
/// feature whose signal is on and that is not installed for another reason,
/// which is one of the desired state's features that no operator pre-staged,
/// that the device holds no entitlement for and that `entries`, the features
/// as the reconciler last reported them, do not show as installed, and one
/// of the features the device could ask for that they do not show as
/// installed either, as they do while the stop of one that left the desired
/// state waits for its approvals.
#[must_use]
pub fn called_for(desired: &DesiredState, signals: &Signals, entries: &[Entry]) -> Vec<String> {
    let on = |signal: &Option<String>| switch(signal.as_deref(), signals) == Some(Switch::On);
    let installed = |name: &str| {
        entries
            .iter()
            .any(|entry| entry.name == name && entry.update.is_some())
    };
    let named = |name: &str| desired.features.iter().any(|one| one.app.name == name);
    let wanted = desired
        .features
        .iter()
        .filter(|one| {
            on(&one.signal) && !one.prestage && !one.entitled && !installed(&one.app.name)
        })
        .map(|one| one.app.name.clone());
    let available = desired
        .available_features
        .iter()
        .filter(|one| on(&one.signal) && !named(&one.name) && !installed(&one.name))
        .map(|one| one.name.clone());
    wanted.chain(available).collect()
}

/// The fleet service's answer to a request for a feature.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Answer {
    /// The feature is in the device's desired state.
    Granted,
    /// The device holds no entitlement for the feature, and no operator
    /// added it.
    NotEntitled,
}

/// The fleet side as the features need it: whether it can be asked, and
/// the question. The agent asks over its connection to the broker; a test
/// stands in for the fleet service here.
#[async_trait]
pub trait Fleet: Send + Sync {
    /// Whether there is a connection to the fleet service at this moment.
    fn connected(&self) -> bool;

    /// A number that changes whenever a connection begins.
    fn connections(&self) -> watch::Receiver<u64>;

    /// Asks the fleet service for the feature `feature`.
    ///
    /// # Errors
    ///
    /// Why the request brought no answer.
    async fn request(&self, feature: &str) -> Result<Answer, String>;
}

/// A fleet side that is never there: for a reconciler nobody connects.
pub struct NoFleet;

#[async_trait]
impl Fleet for NoFleet {
    fn connected(&self) -> bool {
        false
    }

    fn connections(&self) -> watch::Receiver<u64> {
        watch::Sender::new(0).subscribe()
    }

    async fn request(&self, _feature: &str) -> Result<Answer, String> {
        Err("not-connected".into())
    }
}

/// The fleet side with the waits of whoever asks it.
#[derive(Clone)]
pub struct Link {
    pub fleet: Arc<dyn Fleet>,
    /// The pause before a request that was not answered is sent again while
    /// the connection it was sent over is up.
    pub ask_again: Duration,
}

impl Link {
    /// The fleet side `fleet` with the waits of a device.
    #[must_use]
    pub fn new(fleet: Arc<dyn Fleet>) -> Link {
        Link {
            fleet,
            ask_again: ASK_AGAIN,
        }
    }
}

/// The request for one feature that is called for.
#[derive(Debug)]
struct Ask {
    /// What came of it; none before the first answer.
    asked: Option<Asked>,
    /// The change of the desired state the answer was given for.
    change: u64,
    /// The number of the request that is under way, if one is.
    under_way: Option<u64>,
    /// When the feature is asked for next, after a request that was not
    /// answered; at once when there is no such time.
    not_before: Option<Instant>,
}

/// The requests for the features that are called for: which of them the
/// fleet service was asked for, and what it answered. It sends nothing
/// itself: [`Asks::due`] says what to ask, and [`Asks::answered`] takes what
/// came of it.
#[derive(Debug, Default)]
pub(crate) struct Asks {
    asks: BTreeMap<String, Ask>,
    /// The number of the last request.
    sent: u64,
}

impl Asks {
    /// What came of the requests so far, as a reconcile is told it.
    pub(crate) fn told(&self) -> BTreeMap<String, Asked> {
        self.asks
            .iter()
            .filter_map(|(name, ask)| Some((name.clone(), ask.asked?)))
            .collect()
    }

    /// Forgets what the fleet service answered for another desired state
    /// than `desired` and may answer otherwise now: every refusal, and the
    /// grant of a feature that `desired` does not name among its features.
    /// The feature was granted because a desired state named it; one that
    /// names it no more, as after an operator took an add back, has it asked
    /// for again.
    pub(crate) fn taken_in(&mut self, desired: &DesiredState) {
        let named = |name: &str| desired.features.iter().any(|one| one.app.name == name);
        self.asks.retain(|name, ask| {
            ask.change == desired.change
                || match ask.asked {
                    Some(Asked::Refused) => false,
                    Some(Asked::Granted) => named(name),
                    Some(Asked::Offline) | None => true,
                }
        });
    }

    /// Forgets every request, as when the device holds no desired state.
    pub(crate) fn forget(&mut self) {
        self.asks.clear();
    }

    /// Keeps the requests for the features `called` alone, and returns the
    /// requests to send now, each a feature's name with the number its
    /// answer is told under: one for every feature of `called` that was not
    /// asked for yet, or whose request was not answered and whose time has
    /// come, while the fleet side is `connected`. Without a connection such
    /// a feature waits as [`Asked::Offline`].
    pub(crate) fn due(
        &mut self,
        called: &[String],
        connected: bool,
        change: u64,
    ) -> Vec<(String, u64)> {
        self.asks.retain(|name, _| called.contains(name));
        let now = Instant::now();
        let mut due = Vec::new();
        for name in called {
            let ask = self.asks.entry(name.clone()).or_insert(Ask {
                asked: None,
                change,
                under_way: None,
                not_before: None,
            });
            let waits = matches!(ask.asked, None | Some(Asked::Offline));
            if !waits || ask.under_way.is_some() {
                continue;
            }
            if !connected {
                ask.asked = Some(Asked::Offline);
                ask.not_before = None;
            } else if ask.not_before.is_none_or(|time| time <= now) {
                self.sent += 1;
                ask.under_way = Some(self.sent);
                ask.change = change;
                due.push((name.clone(), self.sent));
            }
        }
        due
    }

    /// Takes the answer to the request number `number` for the feature
    /// `name`: one that was not answered waits as [`Asked::Offline`] and is
    /// not sent again before `again`. The answer to a request nobody waits
    /// for any more, as when the signal turned off meanwhile, is dropped.
    pub(crate) fn answered(
        &mut self,
        name: &str,
        number: u64,
        answer: &Result<Answer, String>,
        again: Instant,
    ) {
        let Some(ask) = self.asks.get_mut(name) else {
            return;
        };
        if ask.under_way != Some(number) {
            return;
        }
        ask.under_way = None;
        ask.not_before = None;
        ask.asked = Some(match answer {
            Ok(Answer::Granted) => Asked::Granted,
            Ok(Answer::NotEntitled) => Asked::Refused,
            Err(_) => {
                ask.not_before = Some(again);
                Asked::Offline
            }
        });
    }

    /// Lets every request that was not answered be sent again at once: a
    /// connection began.
    pub(crate) fn connected(&mut self) {
        for ask in self.asks.values_mut() {
            ask.not_before = None;
        }
    }

    /// When the next request that was not answered may be sent again, if
    /// one waits for its time.
    pub(crate) fn next_try(&self) -> Option<Instant> {
        self.asks
            .values()
            .filter(|ask| ask.under_way.is_none())
            .filter_map(|ask| ask.not_before)
            .min()
    }
}

/// What the reconciler does for a feature of the desired state.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum Plan {
    /// It is installed and started.
    Start,
    /// It is installed, and started and stopped by its signal alone.
    Stage,
    /// Nothing of it is brought to the device.
    Nothing,
}

/// What the reconciler does for `feature`, of which a revision is in place
/// on the device when it is `installed`: a feature without a signal runs
/// whenever it is installed, and one with a signal is installed ahead only
/// when an operator asked for that or the device is entitled to it, is
/// installed when the fleet service granted it for its signal, which
/// `demand` says and which holds only while that signal is on, and is kept
/// at the revision the desired state names once it is installed. Whether
/// one that is installed is started is not part of the plan: its signal
/// says that ([`switch`]).
#[must_use]
pub fn plan(feature: &Feature, installed: bool, demand: &Demand) -> Plan {
    let signal = feature.signal.as_deref();
    match signal {
        None => Plan::Start,
        Some(_)
            if feature.prestage
                || feature.entitled
                || installed
                || demand.grants(&feature.app.name, signal) =>
        {
            Plan::Stage
        }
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
#[serde(rename_all = "kebab-case")]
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
    /// The signal the desired state names for it, as it names it; none also
    /// for a feature that waits to be removed and that the desired state
    /// names nowhere any more.
    pub signal: Option<String>,
    /// The revision in place; for a feature without one, the revision the
    /// desired state names, which is the one that failed for a feature that
    /// is `Failed`, and none for a feature the desired state does not name
    /// among its features.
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

    /// The entry of a feature that is called for and not installed, by its
    /// name, its signal and, for a feature of the desired state, the
    /// revision that names: `Pending` for [`OFFLINE`] while the fleet
    /// service could not be asked for it, and `NotEntitled` once it refused.
    /// None while the signal is not on, and for a feature nobody was asked
    /// for yet or that was granted, which has no entry until it is being
    /// installed.
    #[must_use]
    pub fn waiting(
        name: &str,
        signal: Option<&str>,
        revision: Option<&str>,
        demand: &Demand,
    ) -> Option<Entry> {
        if switch(signal, &demand.signals) != Some(Switch::On) {
            return None;
        }
        let (state, reason) = match demand.asked.get(name)? {
            Asked::Offline => (State::Pending, Some(OFFLINE.to_string())),
            Asked::Refused => (State::NotEntitled, None),
            Asked::Granted => return None,
        };
        Some(Entry {
            name: name.into(),
            state,
            reason,
            signal: signal.map(Into::into),
            revision: revision.map(Into::into),
            update: None,
        })
    }

    /// The entry of the feature `name`, which the desired state names among
    /// its features no more and whose `revision` runs on while its stop
    /// waits: `Active`, with the `signal` the desired state still tells for
    /// it, if any, and with `update` as where its removal stands.
    #[must_use]
    pub fn leaving(name: &str, signal: Option<&str>, revision: &str, update: Update) -> Entry {
        Entry {
            name: name.into(),
            state: State::Active,
            reason: None,
            signal: signal.map(Into::into),
            revision: Some(revision.into()),
            update: Some(update),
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
                image: Some("ghcr.io/ns/f@sha256:1".into()),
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

    /// A desired state of the change `change` that names the features of
    /// `named` among its features and those of `available` among the
    /// features the device could ask for, each with a signal of its own.
    fn desired(change: u64, named: &[&str], available: &[&str]) -> DesiredState {
        let named: Vec<_> = named
            .iter()
            .map(|name| {
                json!({
                    "name": name, "class": "feature-on-demand", "image": "ghcr.io/ns/f@sha256:1",
                    "config_files": [], "activation": "restart", "min_os_version": null,
                    "signal": format!("{name}=on"), "revision": "sha256:2",
                    "config_digest": "sha256:3", "prestage": false, "entitled": false,
                })
            })
            .collect();
        let available: Vec<_> = available
            .iter()
            .map(|name| json!({"name": name, "signal": format!("{name}=on")}))
            .collect();
        let answer = json!({
            "change": change, "release": "r", "update_mode": "automatic", "os_image": null,
            "apps": [], "approvals": [], "features": named, "available_features": available,
        });
        crate::desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    }

    #[test]
    fn another_desired_state_forgets_a_refusal_and_the_grant_of_a_feature_it_names_no_more() {
        let called: Vec<String> = ["added", "left", "refused"].map(Into::into).into();
        let mut asks = Asks::default();
        let sent = asks.due(&called, true, 1);
        assert_eq!(sent.len(), 3);
        let now = Instant::now();
        for (name, number) in &sent {
            let answer = match name.as_str() {
                "refused" => Answer::NotEntitled,
                _ => Answer::Granted,
            };
            asks.answered(name, *number, &Ok(answer), now);
        }
        let told = |asks: &Asks| -> Vec<(String, Asked)> { asks.told().into_iter().collect() };
        let all = [
            ("added".to_string(), Asked::Granted),
            ("left".to_string(), Asked::Granted),
            ("refused".to_string(), Asked::Refused),
        ];
        assert_eq!(told(&asks), all);

        // The desired state the answers were given for, taken in again,
        // forgets nothing, whatever it names.
        asks.taken_in(&desired(1, &["added"], &["left", "refused"]));
        assert_eq!(told(&asks), all);

        // Another one keeps the grant of the feature it names alone, and
        // the others are asked for again.
        asks.taken_in(&desired(2, &["added"], &["left", "refused"]));
        assert_eq!(told(&asks), all[..1]);
        let again: Vec<String> = asks
            .due(&called, true, 2)
            .into_iter()
            .map(|(name, _)| name)
            .collect();
        assert_eq!(again, ["left", "refused"]);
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
                plan(
                    &feature(signal, prestage, entitled),
                    installed,
                    &Demand::default()
                ),
                planned,
                "{signal:?}, pre-staged {prestage}, entitled {entitled}, installed {installed}"
            );
        }
    }

    /// The signals of a device whose device-state service holds `pairs`.
    fn known(pairs: &[(&str, &str)]) -> Signals {
        Signals::Known(
            pairs
                .iter()
                .map(|(name, value)| ((*name).to_string(), (*value).to_string()))
                .collect(),
        )
    }

    #[test]
    fn a_signal_is_on_only_while_the_pairs_hold_its_name_with_its_value() {
        for (pairs, on) in [
            (&[("a", "1")][..], true),
            (&[("a", "10")], false),
            (&[("a", "1 ")], false),
            (&[("A", "1")], false),
            (&[], false),
            (&[("b", "1")], false),
            (&[("b", "1"), ("a", "1")], true),
            (&[("a=1", ""), ("", "a=1"), ("a", "=1")], false),
        ] {
            let signals = known(pairs);
            assert_eq!(signals.holds("a=1"), Some(on), "{pairs:?}");
            let switched = if on { Switch::On } else { Switch::Off };
            assert_eq!(switch(Some("a=1"), &signals), Some(switched), "{pairs:?}");
            // What the host agent answers says the same.
            let values: BTreeMap<&str, &str> = pairs.iter().copied().collect();
            let answered = json!({"state": "known", "values": values});
            assert_eq!(Signals::read(&answered), signals, "{pairs:?}");
            // A feature without a signal is switched by none of them.
            assert_eq!(switch(None, &signals), None, "{pairs:?}");
        }
        // A signal is split at its first `=`, and one without a name or
        // without a `=` is held by no pairs.
        assert_eq!(known(&[("a", "b=c")]).holds("a=b=c"), Some(true));
        assert_eq!(known(&[("a=b", "c")]).holds("a=b=c"), Some(false));
        assert_eq!(known(&[("a", "")]).holds("a="), Some(true));
        assert_eq!(known(&[("a", "")]).holds("a"), Some(false));
        assert_eq!(known(&[("", "1")]).holds("=1"), Some(false));
        // Signals nobody told switch nothing, whatever they held before.
        for unknown in [
            json!({"state": "unknown", "reason": "device-state-unavailable"}),
            json!({"state": "unknown", "reason": "host-agent-unreachable", "values": {"a": "1"}}),
            json!(null),
        ] {
            let signals = Signals::read(&unknown);
            assert_eq!(signals, Signals::Unknown, "{unknown}");
            assert_eq!(signals.holds("a=1"), None, "{unknown}");
            assert_eq!(switch(Some("a=1"), &signals), None, "{unknown}");
            assert_eq!(switch(None, &signals), None, "{unknown}");
        }
    }

    #[test]
    fn plans_what_a_granted_request_calls_for_only_while_the_signal_is_on() {
        let asked = |standing| Demand {
            signals: known(&[("a", "1")]),
            asked: [("f".to_string(), standing)].into(),
        };
        let wanted = feature(Some("a=1"), false, false);
        assert_eq!(plan(&wanted, false, &asked(Asked::Granted)), Plan::Stage);
        assert_eq!(plan(&wanted, false, &asked(Asked::Refused)), Plan::Nothing);
        assert_eq!(plan(&wanted, false, &asked(Asked::Offline)), Plan::Nothing);
        let off = Demand {
            signals: known(&[("a", "0")]),
            ..asked(Asked::Granted)
        };
        assert_eq!(plan(&wanted, false, &off), Plan::Nothing);
        let unknown = Demand {
            signals: Signals::Unknown,
            ..asked(Asked::Granted)
        };
        assert_eq!(plan(&wanted, false, &unknown), Plan::Nothing);
        // What is installed stays, whatever the signal says.
        assert_eq!(plan(&wanted, true, &off), Plan::Stage);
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
                "state": "active",
                "reason": null,
                "signal": null,
                "revision": "sha256:2",
                "update": {
                    "state": "updated",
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
                "state": "failed",
                "reason": "pull-failed",
                "signal": null,
                "revision": "sha256:2",
            })
        );
    }
}
