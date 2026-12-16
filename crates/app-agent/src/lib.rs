//! `app-agent`, the OTA agent in QM.
//!
//! ```text
//! app-agent [--socket <path>] [--answer-limit-seconds <n>]
//!          [--ask-again-seconds <n>] [--poll-interval-seconds <n>]
//!          [--seed-dir <path>] [--state-dir <path>]
//!          [--outcome-interval-seconds <n>] [--rejected-interval-seconds <n>]
//!          [--retry-cap-seconds <n>] [--inventory-interval-seconds <n>]
//!          [--reconcile-interval-seconds <n>] [--units-dir <path>]
//!          [--health-timeout-seconds <n>] [--pull-retry-seconds <n>]
//!          [--renewal-limit-seconds <n>] [--metrics-dir <path>]
//!          [--metrics-look-seconds <n>] [--metrics-max-megabytes <n>]
//!          [--metrics-max-age-seconds <n>] [--metrics-min-free-megabytes <n>]
//! ```
//!
//! It connects to the socket shared with the host agent (`--socket`, else
//! `$HOSTLINK_SOCKET`, else `/run/hostlink/hostlink.sock`), asks the host
//! agent for its status and its signals every `--poll-interval-seconds`
//! (default 2), and logs what is new in them: see [`host`]. With every
//! request for the status it tells the host agent the platform-bound apps
//! of QM and whether each is healthy. While the host
//! agent is silent it says so and asks again: it waits
//! `--answer-limit-seconds` (default 5) for an answer and
//! `--ask-again-seconds` (default 10) before the next request.
//!
//! With a seed in `--seed-dir` (default `/etc/fleet/seed`) and a device type
//! in the host agent's status, it enrolls the device with the fleet service
//! the seed names, and keeps the device's key and certificate in
//! `--state-dir` (default `/var/lib/app-agent`): see [`enroll`]. It asks for
//! the outcome of a pending request every `--outcome-interval-seconds`
//! (default 10) and of a rejected one every `--rejected-interval-seconds`
//! (default 300), and tries a fleet service it cannot reach again after 1 s,
//! 2 s, 4 s and so on, up to `--retry-cap-seconds` (default 300).
//!
//! Once the device is enrolled, it holds the device's connection to the MQTT
//! broker the fleet service named, and connects again, with the same waits,
//! whenever the broker cannot be reached: see [`broker`]. A device the broker
//! refuses enrolls anew when its seed holds a new token.
//!
//! Over that connection it asks the fleet service for a new certificate,
//! for a new key, when the one it holds has less than 30 days left and when
//! the fleet service tells it to, waits `--renewal-limit-seconds` (default
//! 60) for the answer, and connects with what it is answered; it keeps the
//! certificate it had when that does not work, and asks again after 1 s,
//! 2 s, 4 s and so on, up to `--retry-cap-seconds`: see [`renewal`]. A
//! device whose certificate the broker refuses, because it ran out or its
//! CA is not trusted any more, cannot ask: it enrolls anew, as every device
//! the broker refuses, when its seed holds a new token.
//!
//! Over that connection it sends the fleet service the device's inventory:
//! when the connection begins, whenever the inventory's content changes, and
//! every `--inventory-interval-seconds` (default 60) while it does not: see
//! [`inventory`]. What the host agent does not answer is unknown in it.
//!
//! Over the same connection it asks the fleet service for the device's
//! desired state and takes it in: when the connection begins, when the fleet
//! service nudges it, and every `--reconcile-interval-seconds` (default 900)
//! all the same: see [`desired`]. The inventory names the change number and
//! the update mode of what it took in.
//!
//! It brings the apps in QM to the revisions the desired state names, with
//! `podman` and `systemctl` as it finds them on `PATH` and the quadlet units
//! in `--units-dir` (default `/etc/containers/systemd`): see [`apps`]. An
//! image that cannot be pulled is pulled again after `--pull-retry-seconds`
//! (default 5) and then after twice that, and a revision has
//! `--health-timeout-seconds` (default 120) to be running and healthy. The
//! inventory names each app with where its update stands.
//!
//! It asks the host agent for the OS image the desired state names: to
//! stage it, or to roll back when it is the rollback image, and to activate
//! it once it is staged: see [`os`].
//! A reference that is not pinned by digest is not sent. The inventory
//! names where that update stands as `os_update`.
//!
//! It installs the features the desired state names, starts and stops each
//! that has a signal as the device holds that signal, also without a
//! connection, and asks the fleet service over the connection for a feature
//! whose signal turns on and that is not installed: see [`features`].
//!
//! It records resource metrics in QM with Performance Co-Pilot while the
//! desired state has `metrics` on, at the interval it names, and stops
//! when it has them off or when the agent holds no desired state, also
//! without a connection: see [`metrics`]. It disturbs no app for it, and
//! holds nothing of it back in the update mode `safe`. The inventory names
//! where the collection stands as `metrics.qm`. It looks at the logger's
//! archives in `--metrics-dir` (default `/var/log/pcp/pmlogger/fleet`) when
//! it starts and then every `--metrics-look-seconds` (default 30) while the
//! directory holds an archive or `metrics` is on, and has the logger begin a
//! new archive once the one it writes has reached 5 MB. The limits of the
//! recording are `--metrics-max-megabytes` (default 50) for the archives
//! together and `--metrics-max-age-seconds` (default 86400) for each, and
//! `--metrics-min-free-megabytes` (default 20; 0 is none) is what their file
//! system must have free for the logger. A megabyte is 1 000 000 bytes.
//!
//! In the update mode `safe` it holds back what would disturb the device, a
//! restart or the removal of an app that runs and the reboot into an OS
//! image, until the operator, whose decisions the desired state carries,
//! and the device, whose signal `safe-to-update` is `true`, both approve
//! it: see [`approval`]. The inventory lists what waits under `changes`.
//!
//! Without a seed or a device type it connects to nothing but the shared
//! socket. It never listens.
//!
//! Exit code 2 is a mistake in how it was called, 0 the end on SIGTERM or
//! SIGINT.

pub mod approval;
pub mod apps;
mod broker;
pub mod desired;
mod enroll;
pub mod features;
mod fleet;
pub mod host;
pub mod inventory;
pub mod metrics;
pub mod os;
mod reach;
pub mod registry;
mod renewal;
mod seed;
mod state;

use std::collections::HashMap;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::Duration;

use hostlink::{PlatformApp, Status};
use tokio::sync::{oneshot, watch};

use broker::Uplink;
use desired::DesiredState;
use enroll::Enrollment;
use host::Reading;
use inventory::Desired;
use registry::Credentials;

/// How long the host agent has to answer before it counts as unreachable,
/// unless `--answer-limit-seconds` says otherwise.
const ANSWER_LIMIT: Duration = Duration::from_secs(5);

/// The pause before the host agent is asked again, unless
/// `--ask-again-seconds` says otherwise.
const ASK_AGAIN: Duration = Duration::from_secs(10);

/// The pause between two rounds of questions to a host agent that answers,
/// unless `--poll-interval-seconds` says otherwise.
const POLL_INTERVAL: Duration = Duration::from_secs(2);

/// How long an inventory that did not change stands before it is sent again,
/// unless `--inventory-interval-seconds` says otherwise.
const INVENTORY_INTERVAL: Duration = Duration::from_secs(60);

/// How long the device goes without asking for its desired state, unless
/// `--reconcile-interval-seconds` says otherwise.
const RECONCILE_INTERVAL: Duration = Duration::from_secs(900);

/// Where the seed is unless `--seed-dir` says otherwise.
const SEED_DIR: &str = "/etc/fleet/seed";

/// Where the agent keeps its key and certificate unless `--state-dir` says
/// otherwise.
const STATE_DIR: &str = "/var/lib/app-agent";

/// The pause between two requests for the outcome of a pending enrollment
/// request, unless `--outcome-interval-seconds` says otherwise.
const OUTCOME_INTERVAL: Duration = Duration::from_secs(10);

/// The pause between two requests for the outcome of a rejected enrollment
/// request, unless `--rejected-interval-seconds` says otherwise.
const REJECTED_INTERVAL: Duration = Duration::from_secs(300);

/// The longest pause before the fleet service is tried again, unless
/// `--retry-cap-seconds` says otherwise.
const RETRY_CAP: Duration = Duration::from_secs(300);

/// How long the fleet service has to answer a request for a new certificate,
/// unless `--renewal-limit-seconds` says otherwise.
const RENEWAL_LIMIT: Duration = Duration::from_secs(60);

/// How the agent is called.
pub const USAGE: &str = "usage: app-agent [--socket <path>] [--answer-limit-seconds <n>] \
[--ask-again-seconds <n>] [--poll-interval-seconds <n>] [--seed-dir <path>] [--state-dir <path>] \
[--outcome-interval-seconds <n>] [--rejected-interval-seconds <n>] [--retry-cap-seconds <n>] \
[--inventory-interval-seconds <n>] [--reconcile-interval-seconds <n>] [--units-dir <path>] \
[--health-timeout-seconds <n>] [--pull-retry-seconds <n>] [--renewal-limit-seconds <n>] \
[--metrics-dir <path>] [--metrics-look-seconds <n>] [--metrics-max-megabytes <n>] \
[--metrics-max-age-seconds <n>] [--metrics-min-free-megabytes <n>] [--runtime-dir <path>]";

/// The flags that take a path.
const PATH_FLAGS: [&str; 6] = [
    "--socket",
    "--seed-dir",
    "--state-dir",
    "--units-dir",
    "--metrics-dir",
    "--runtime-dir",
];

/// The flags that take a wait in whole seconds.
const WAIT_FLAGS: [&str; 13] = [
    "--answer-limit-seconds",
    "--ask-again-seconds",
    "--poll-interval-seconds",
    "--inventory-interval-seconds",
    "--reconcile-interval-seconds",
    "--outcome-interval-seconds",
    "--rejected-interval-seconds",
    "--retry-cap-seconds",
    "--health-timeout-seconds",
    "--pull-retry-seconds",
    "--renewal-limit-seconds",
    "--metrics-look-seconds",
    "--metrics-max-age-seconds",
];

/// The flags that take an amount in whole megabytes, each with the least it
/// may be.
const MEGABYTE_FLAGS: [(&str, u64); 2] = [
    ("--metrics-max-megabytes", 1),
    ("--metrics-min-free-megabytes", 0),
];

/// What the command line says.
#[derive(Debug, PartialEq)]
pub struct Options {
    /// The socket the `--socket` flag names, if any.
    pub socket: Option<String>,
    pub answer_limit: Duration,
    pub ask_again: Duration,
    pub poll_interval: Duration,
    pub seed_dir: PathBuf,
    pub state_dir: PathBuf,
    pub outcome_interval: Duration,
    pub rejected_interval: Duration,
    pub retry_cap: Duration,
    pub inventory_interval: Duration,
    pub reconcile_interval: Duration,
    pub units_dir: PathBuf,
    pub health_timeout: Duration,
    pub pull_retry: Duration,
    pub renewal_limit: Duration,
    /// Where the logger of Performance Co-Pilot writes its archives.
    pub metrics_dir: PathBuf,
    /// How long between two looks at them.
    pub metrics_look: Duration,
    /// How many megabytes they may take together.
    pub metrics_max_megabytes: u64,
    /// How old one may get.
    pub metrics_max_age: Duration,
    /// How many megabytes their file system must have free for the logger
    /// to record.
    pub metrics_min_free_megabytes: u64,
    /// Where the agent writes what must not outlast a start of the device:
    /// the auth file of a pull through a registry front, for as long as the
    /// pull runs.
    pub runtime_dir: PathBuf,
}

/// Reads the command line, without the program's name. Each flag is given
/// at most once; the waits are whole seconds, at least 1, and the amounts
/// whole megabytes, at least 1 but for the free space, which may be 0.
///
/// # Errors
///
/// What is wrong with a command line that cannot be read.
pub fn parse_args(args: &[String]) -> Result<Options, String> {
    let mut paths: HashMap<&str, &str> = HashMap::new();
    let mut waits: HashMap<&str, Duration> = HashMap::new();
    let mut amounts: HashMap<&str, u64> = HashMap::new();
    let mut rest = args.iter();
    while let Some(flag) = rest.next() {
        let flag = flag.as_str();
        let is_path = PATH_FLAGS.contains(&flag);
        let least = MEGABYTE_FLAGS
            .iter()
            .find(|(megabytes, _)| *megabytes == flag)
            .map(|&(_, least)| least);
        if !is_path && least.is_none() && !WAIT_FLAGS.contains(&flag) {
            return Err(format!("unexpected argument {flag:?}"));
        }
        if paths.contains_key(flag) || waits.contains_key(flag) || amounts.contains_key(flag) {
            return Err(format!("{flag} is given twice"));
        }
        let Some(value) = rest.next() else {
            let what = if is_path {
                "a path"
            } else if least.is_some() {
                "a number of megabytes"
            } else {
                "a number of seconds"
            };
            return Err(format!("{flag} needs {what}"));
        };
        if is_path {
            paths.insert(flag, value);
            continue;
        }
        if let Some(least) = least {
            match value.parse::<u64>() {
                Ok(megabytes) if megabytes >= least => amounts.insert(flag, megabytes),
                _ => {
                    return Err(format!(
                        "{flag} needs a whole number of megabytes, at least {least}"
                    ))
                }
            };
            continue;
        }
        match value.parse::<u64>() {
            Ok(seconds) if seconds >= 1 => waits.insert(flag, Duration::from_secs(seconds)),
            _ => {
                return Err(format!(
                    "{flag} needs a whole number of seconds, at least 1"
                ))
            }
        };
    }
    let path =
        |flag: &str, default: &str| PathBuf::from(paths.get(flag).copied().unwrap_or(default));
    let wait = |flag: &str, default: Duration| waits.get(flag).copied().unwrap_or(default);
    let amount = |flag: &str, default: u64| amounts.get(flag).copied().unwrap_or(default);
    Ok(Options {
        socket: paths.get("--socket").map(ToString::to_string),
        answer_limit: wait("--answer-limit-seconds", ANSWER_LIMIT),
        ask_again: wait("--ask-again-seconds", ASK_AGAIN),
        poll_interval: wait("--poll-interval-seconds", POLL_INTERVAL),
        seed_dir: path("--seed-dir", SEED_DIR),
        state_dir: path("--state-dir", STATE_DIR),
        outcome_interval: wait("--outcome-interval-seconds", OUTCOME_INTERVAL),
        rejected_interval: wait("--rejected-interval-seconds", REJECTED_INTERVAL),
        retry_cap: wait("--retry-cap-seconds", RETRY_CAP),
        inventory_interval: wait("--inventory-interval-seconds", INVENTORY_INTERVAL),
        reconcile_interval: wait("--reconcile-interval-seconds", RECONCILE_INTERVAL),
        units_dir: path("--units-dir", apps::UNITS_DIR),
        health_timeout: wait("--health-timeout-seconds", apps::HEALTH_TIMEOUT),
        pull_retry: wait("--pull-retry-seconds", apps::PULL_RETRY),
        renewal_limit: wait("--renewal-limit-seconds", RENEWAL_LIMIT),
        metrics_dir: path("--metrics-dir", metrics::ARCHIVE_DIR),
        metrics_look: wait("--metrics-look-seconds", metrics::ARCHIVE_LOOK),
        metrics_max_megabytes: amount(
            "--metrics-max-megabytes",
            metrics::MAX_BYTES / metrics::MEGABYTE,
        ),
        metrics_max_age: wait("--metrics-max-age-seconds", metrics::MAX_AGE),
        runtime_dir: path("--runtime-dir", apps::RUNTIME_DIR),
        metrics_min_free_megabytes: amount(
            "--metrics-min-free-megabytes",
            metrics::MIN_FREE_BYTES / metrics::MEGABYTE,
        ),
    })
}

/// Removes the auth file of a pull from the runtime directory, and one whose
/// writing was cut short: what an agent that ends during a pull would leave
/// there.
pub fn forget_login(runtime_dir: &Path) {
    let _ = std::fs::remove_file(runtime_dir.join(apps::AUTH_FILE));
    let _ = std::fs::remove_file(runtime_dir.join(format!(".{}.new", apps::AUTH_FILE)));
}

/// Makes the runtime directory, for the agent alone to read, and removes
/// the auth file an agent that was stopped during a pull left there. A
/// directory that cannot be made is logged: a pull that needs it fails
/// then, as a pull that failed.
fn make_private(runtime_dir: &Path) {
    use std::os::unix::fs::{DirBuilderExt, PermissionsExt};
    let made = std::fs::DirBuilder::new()
        .recursive(true)
        .mode(0o700)
        .create(runtime_dir)
        .and_then(|()| {
            std::fs::set_permissions(runtime_dir, std::fs::Permissions::from_mode(0o700))
        });
    if let Err(err) = made {
        hostlink::log(
            "warn",
            "runtime-dir-not-made",
            serde_json::json!({"dir": runtime_dir.display().to_string(), "reason": err.to_string()}),
        );
    }
    forget_login(runtime_dir);
}

/// The agent's three jobs side by side, each of which ends only with the
/// process: the link to the host agent, over which it also asks for the OS
/// image of the desired state it holds, the device's way into the fleet,
/// which starts when the host agent has said what the device is, and the
/// collection of metrics in QM, which follows the desired state it holds
/// from the start, whatever the host agent and the fleet service answer.
pub async fn run(socket: &Path, options: &Options) {
    let (told, status) = oneshot::channel();
    let (reading, host) = watch::channel(Reading::unreachable());
    // The desired state the device holds, the one it kept until the fleet
    // service answers the next: for the apps, for the OS image and for the
    // collection of metrics.
    let (wanted, apps_wanted) = watch::channel(desired::kept(&options.state_dir));
    let collector = metrics::Collector::new(metrics::Config {
        archive_dir: options.metrics_dir.clone(),
        archive_look: options.metrics_look,
        max_bytes: options
            .metrics_max_megabytes
            .saturating_mul(metrics::MEGABYTE),
        max_age: options.metrics_max_age,
        min_free_bytes: options
            .metrics_min_free_megabytes
            .saturating_mul(metrics::MEGABYTE),
        ..metrics::Config::new(&options.state_dir)
    });
    let collection = collector.reports();
    let metrics_wanted = apps_wanted.clone();
    make_private(&options.runtime_dir);
    // The one credential the agent holds: a pull of an app's image and a
    // request to stage the OS image ask for it when they need one.
    let credentials = Credentials::new(&options.state_dir, registry::system_clock());
    let config = apps::Config {
        health_timeout: options.health_timeout,
        pull_retry: options.pull_retry,
        credentials: Some(credentials.clone()),
        runtime_dir: options.runtime_dir.clone(),
        ..apps::Config::new(&options.state_dir, &options.units_dir)
    };
    let observer = apps::Observer::new(config.clone());
    let reconciler = apps::Reconciler::new(config);
    let driver = os::Driver::keeping(&options.state_dir).with_credentials(credentials);
    let (told_apps, platform_apps) = watch::channel(Vec::new());
    let fleet = Fleet {
        host,
        wanted,
        apps_wanted: apps_wanted.clone(),
        observer: observer.clone(),
        os: driver.reports(),
        collection,
        platform_apps,
    };
    let qm = host::Qm {
        driver,
        desired: apps_wanted,
        apps: reconciler.reports(),
        observer,
        told_apps,
    };
    tokio::join!(
        host::run(socket, options, told, &reading, qm),
        fleet_side(socket, options, status, fleet, reconciler),
        metrics::run(collector, metrics_wanted, reading.subscribe()),
    );
}

/// What the device's way into the fleet shares with the link to the host
/// agent.
struct Fleet {
    /// What the host agent last answered.
    host: watch::Receiver<Reading>,
    /// Where a desired state that was taken in is told, whole.
    wanted: watch::Sender<Option<DesiredState>>,
    /// Where the apps' reconciler reads it.
    apps_wanted: watch::Receiver<Option<DesiredState>>,
    /// Reads of QM what an inventory lists of each app.
    observer: apps::Observer,
    /// Where the update to the desired OS image stands.
    os: watch::Receiver<os::Report>,
    /// Where the collection of metrics in QM stands.
    collection: watch::Receiver<metrics::Report>,
    /// The platform-bound apps as the host agent was last told them.
    platform_apps: watch::Receiver<Vec<PlatformApp>>,
}

/// Enrolls the device once the host agent's status is known, and then
/// holds its connection to the broker, over which the inventory goes, with
/// what the host agent last answered from `host`, and over which the device
/// asks for its desired state and, before its certificate runs out, for a
/// new one. A device the broker
/// refuses, whose seed holds a new token, enrolls anew. Beside that it
/// brings the apps to the desired state it holds, the one it kept until the
/// fleet service answers the next, with `reconciler`.
async fn fleet_side(
    socket: &Path,
    options: &Options,
    status: oneshot::Receiver<Status>,
    fleet: Fleet,
    reconciler: apps::Reconciler,
) {
    let Ok(status) = status.await else {
        // Nobody tells the status only while the agent ends.
        return std::future::pending().await;
    };
    let did = status.did.clone();
    let uplink = Uplink::new();
    // The desired state the device last took in, which the inventory names:
    // the one it kept, until the fleet service answers the next.
    let (taken_in, held): (watch::Sender<Desired>, _) =
        watch::channel(desired::held(&options.state_dir));
    let Fleet {
        host,
        wanted,
        apps_wanted,
        observer,
        os,
        collection,
        platform_apps,
    } = fleet;
    // Where each of the apps stands.
    let reports = reconciler.reports();
    // The fleet service as the features ask it, over the same connection.
    let (asker, asks) = desired::asker(&uplink);
    let asker: Arc<dyn features::Fleet> = Arc::new(asker);
    // The fleet service as the renewal of the certificate asks it, and its
    // word to renew, both through the listener of the desired state.
    let (renewer, beside, told) = desired::renewer(&did, &uplink);
    let renewing = renewal::Config::new(options);
    let connection = async {
        let mut enrollment = Enrollment::new(options, socket.into(), status, platform_apps);
        loop {
            enrollment.until_enrolled().await;
            // A device that enrolled anew discarded the desired state it
            // kept: what the device before it took in is not this one's.
            if desired::held(&options.state_dir) == Desired::default() {
                taken_in.send_if_modified(|held| {
                    let other = *held != Desired::default();
                    *held = Desired::default();
                    other
                });
                wanted.send_replace(None);
            }
            broker::hold(options, &did, &uplink).await;
        }
    };
    tokio::join!(
        connection,
        inventory::run(
            &did,
            options.inventory_interval,
            &uplink,
            inventory::Sources {
                host: host.clone(),
                desired: held,
                apps: reports,
                os,
                metrics: collection,
            },
            observer,
        ),
        desired::run(
            &did,
            options.reconcile_interval,
            &options.state_dir,
            &uplink,
            &taken_in,
            &wanted,
            desired::Asks {
                features: asks,
                renewal: beside,
            },
        ),
        apps::run(reconciler, apps_wanted, host, features::Link::new(asker)),
        renewal::run(&did, &options.state_dir, &renewing, &renewer, &uplink, told),
    );
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(ToString::to_string).collect()
    }

    fn options(socket: Option<&str>, answer_limit: u64, ask_again: u64) -> Options {
        Options {
            socket: socket.map(Into::into),
            answer_limit: Duration::from_secs(answer_limit),
            ask_again: Duration::from_secs(ask_again),
            poll_interval: Duration::from_secs(2),
            seed_dir: "/etc/fleet/seed".into(),
            state_dir: "/var/lib/app-agent".into(),
            outcome_interval: Duration::from_secs(10),
            rejected_interval: Duration::from_secs(300),
            retry_cap: Duration::from_secs(300),
            inventory_interval: Duration::from_secs(60),
            reconcile_interval: Duration::from_secs(900),
            units_dir: "/etc/containers/systemd".into(),
            health_timeout: Duration::from_secs(120),
            pull_retry: Duration::from_secs(5),
            renewal_limit: Duration::from_secs(60),
            metrics_dir: "/var/log/pcp/pmlogger/fleet".into(),
            metrics_look: Duration::from_secs(30),
            metrics_max_megabytes: 50,
            metrics_max_age: Duration::from_secs(86_400),
            metrics_min_free_megabytes: 20,
            runtime_dir: "/run/app-agent".into(),
        }
    }

    #[test]
    fn writes_what_must_not_outlast_a_start_into_run_unless_told_another_directory() {
        let read = parse_args(&args(&["--runtime-dir", "/tmp/run"]));
        assert_eq!(
            read,
            Ok(Options {
                runtime_dir: "/tmp/run".into(),
                ..options(None, 5, 10)
            })
        );
        assert!(parse_args(&args(&["--runtime-dir"])).is_err());
    }

    #[test]
    fn makes_the_runtime_directory_its_own_and_empties_it_of_an_auth_file() {
        use std::os::unix::fs::PermissionsExt;
        let dir = tempfile::tempdir().expect("a directory");
        let runtime = dir.path().join("run/app-agent");
        let mode = |path: &Path| {
            std::fs::metadata(path)
                .expect("the directory")
                .permissions()
                .mode()
                & 0o777
        };

        make_private(&runtime);
        assert_eq!(mode(&runtime), 0o700);

        // One that is there for all to read, with the file an agent that
        // was stopped during a pull left.
        std::fs::set_permissions(&runtime, std::fs::Permissions::from_mode(0o755))
            .expect("the mode");
        std::fs::write(runtime.join(apps::AUTH_FILE), "{}").expect("a file");
        // And one whose writing was cut short.
        let unfinished = runtime.join(format!(".{}.new", apps::AUTH_FILE));
        std::fs::write(&unfinished, "{}").expect("a file");
        make_private(&runtime);
        assert_eq!(mode(&runtime), 0o700);
        assert!(!runtime.join(apps::AUTH_FILE).exists());
        assert!(!unfinished.exists());
    }

    #[test]
    fn waits_5_s_for_an_answer_and_10_s_before_asking_again_unless_told_otherwise() {
        assert_eq!(parse_args(&args(&[])), Ok(options(None, 5, 10)));
        assert_eq!(
            parse_args(&args(&["--socket", "/s"])),
            Ok(options(Some("/s"), 5, 10))
        );
        assert_eq!(
            parse_args(&args(&["--answer-limit-seconds", "1"])),
            Ok(options(None, 1, 10))
        );
        assert_eq!(
            parse_args(&args(&[
                "--ask-again-seconds",
                "2",
                "--socket",
                "/s",
                "--answer-limit-seconds",
                "3"
            ])),
            Ok(options(Some("/s"), 3, 2))
        );
    }

    #[test]
    fn reads_the_seed_and_keeps_its_state_where_it_is_told_and_waits_as_it_is_told() {
        let read = parse_args(&args(&[
            "--seed-dir",
            "/seed",
            "--state-dir",
            "/state",
            "--outcome-interval-seconds",
            "1",
            "--rejected-interval-seconds",
            "2",
            "--retry-cap-seconds",
            "4",
            "--poll-interval-seconds",
            "5",
            "--inventory-interval-seconds",
            "6",
            "--reconcile-interval-seconds",
            "7",
            "--units-dir",
            "/units",
            "--health-timeout-seconds",
            "8",
            "--pull-retry-seconds",
            "9",
            "--renewal-limit-seconds",
            "3",
        ]));
        assert_eq!(
            read,
            Ok(Options {
                seed_dir: "/seed".into(),
                state_dir: "/state".into(),
                outcome_interval: Duration::from_secs(1),
                rejected_interval: Duration::from_secs(2),
                retry_cap: Duration::from_secs(4),
                poll_interval: Duration::from_secs(5),
                inventory_interval: Duration::from_secs(6),
                reconcile_interval: Duration::from_secs(7),
                units_dir: "/units".into(),
                health_timeout: Duration::from_secs(8),
                pull_retry: Duration::from_secs(9),
                renewal_limit: Duration::from_secs(3),
                ..options(None, 5, 10)
            })
        );
    }

    #[test]
    fn keeps_the_recording_of_metrics_in_its_directory_and_limits_as_it_is_told_or_by_default() {
        let defaults = parse_args(&args(&[])).expect("the defaults");
        assert_eq!(
            defaults.metrics_dir,
            PathBuf::from("/var/log/pcp/pmlogger/fleet")
        );
        assert_eq!(defaults.metrics_look, Duration::from_secs(30));
        assert_eq!(defaults.metrics_max_megabytes, 50);
        assert_eq!(defaults.metrics_max_age, Duration::from_secs(86_400));
        assert_eq!(defaults.metrics_min_free_megabytes, 20);

        let read = parse_args(&args(&[
            "--metrics-dir",
            "/archives",
            "--metrics-look-seconds",
            "1",
            "--metrics-max-megabytes",
            "12",
            "--metrics-max-age-seconds",
            "20",
            "--metrics-min-free-megabytes",
            "0",
        ]));
        assert_eq!(
            read,
            Ok(Options {
                metrics_dir: "/archives".into(),
                metrics_look: Duration::from_secs(1),
                metrics_max_megabytes: 12,
                metrics_max_age: Duration::from_secs(20),
                metrics_min_free_megabytes: 0,
                ..options(None, 5, 10)
            })
        );
    }

    #[test]
    fn refuses_a_command_line_it_cannot_read() {
        for bad in [
            &["--socket"][..],
            &["serve"],
            &["--socket", "/s", "more"],
            &["--socket", "/s", "--socket", "/t"],
            &["--answer-limit-seconds"],
            &["--answer-limit-seconds", "0"],
            &["--answer-limit-seconds", "1.5"],
            &["--answer-limit-seconds", "1", "--answer-limit-seconds", "2"],
            &["--ask-again-seconds", "-1"],
            &["--ask-again-seconds", "soon"],
            &["--seed-dir"],
            &["--state-dir", "/a", "--state-dir", "/b"],
            &["--outcome-interval-seconds", "0"],
            &["--rejected-interval-seconds", "often"],
            &["--retry-cap-seconds"],
            &["--retry-cap-seconds", "4", "--retry-cap-seconds", "4"],
            &["--poll-interval-seconds", "0"],
            &["--poll-interval-seconds"],
            &["--inventory-interval-seconds", "0.5"],
            &["--reconcile-interval-seconds", "0"],
            &["--reconcile-interval-seconds"],
            &["--units-dir"],
            &["--units-dir", "/a", "--units-dir", "/b"],
            &["--health-timeout-seconds", "0"],
            &["--health-timeout-seconds", "soon"],
            &["--pull-retry-seconds", "0"],
            &["--pull-retry-seconds"],
            &["--renewal-limit-seconds", "0"],
            &["--renewal-limit-seconds"],
            &[
                "--inventory-interval-seconds",
                "1",
                "--inventory-interval-seconds",
                "1",
            ],
            &["--metrics-dir"],
            &["--metrics-dir", "/a", "--metrics-dir", "/b"],
            &["--metrics-look-seconds", "0"],
            &["--metrics-look-seconds"],
            &["--metrics-max-age-seconds", "0"],
            &["--metrics-max-age-seconds", "a day"],
            &["--metrics-max-megabytes", "0"],
            &["--metrics-max-megabytes", "1.5"],
            &["--metrics-max-megabytes"],
            &[
                "--metrics-max-megabytes",
                "5",
                "--metrics-max-megabytes",
                "5",
            ],
            &["--metrics-min-free-megabytes", "-1"],
            &["--metrics-min-free-megabytes", "some"],
            &["--metrics-min-free-megabytes"],
        ] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }
}
