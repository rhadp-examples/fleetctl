//! How the agent switches the collection of resource metrics in QM: it
//! writes Performance Co-Pilot's logger configuration into its state
//! directory and starts, restarts and stops `pmcd.service` and
//! `pmlogger.service` with QM's `systemctl`, here a stand-in. The tests hand
//! the agent its desired state where the fleet service's answer would; each
//! one they hand it is a reconcile, as each answer of the fleet service is.
//! What the inventory says of the collection is read as the agent makes it,
//! from what the collection reports.

use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::sync::Arc;
use std::time::{Duration, Instant, SystemTime};

use qm_agent::apps::{self, Listed};
use qm_agent::desired::{self, DesiredState};
use qm_agent::host::Reading;
use qm_agent::{inventory, metrics, os};
use serde_json::{json, Value};
use testkit::{
    bootc_slot, bootc_status, calls, demo_a_device, digest, event, pinned, Device, Program,
    StandIns, BOOTED_DIGEST, BOOTED_IMAGE, DID, ROLLBACK_DIGEST, ROLLBACK_IMAGE, ROLLBACK_VERSION,
};
use tokio::sync::watch;
use tokio::task::JoinHandle;

mod common;
use common::{keep, read, update, Agent, CONFIG_PATH, EXTRA};

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(20);

/// How long the agent may take to switch the collection.
const SOON: Duration = Duration::from_secs(10);

/// The two units of Performance Co-Pilot the agent switches.
const PMCD: &str = "pmcd.service";
const PMLOGGER: &str = "pmlogger.service";

/// The metrics the configuration names: of QM as a whole, its control
/// group's CPU, memory and I/O and the network interfaces it sees, and of
/// every control group in QM its CPU and memory.
const METRICS: [&str; 7] = [
    "cgroup.cpu.stat",
    "cgroup.memory.current",
    "cgroup.io.stat.rbytes",
    "cgroup.io.stat.wbytes",
    "network.interface.in.bytes",
    "network.interface.out.bytes",
    "cgroup.cpu.stat.usage",
];

/// The fleet service's answer to a device that asks for its desired state,
/// with this metrics setting, or without the key for none.
fn answer(change: u64, update_mode: &str, apps: &[Value], metrics: Option<(bool, u64)>) -> Value {
    let mut answer = json!({
        "change": change,
        "release": "r",
        "update_mode": update_mode,
        "os_image": null,
        "apps": apps,
    });
    if let Some((enabled, interval)) = metrics {
        answer["metrics"] = json!({"enabled": enabled, "interval_seconds": interval});
    }
    answer
}

/// A desired state as the agent takes one in, of an [`answer`].
fn desired(
    change: u64,
    update_mode: &str,
    apps: &[Value],
    metrics: Option<(bool, u64)>,
) -> DesiredState {
    let answer = answer(change, update_mode, apps, metrics);
    desired::parse(answer.to_string().as_bytes()).expect("a desired state")
}

/// A desired state without apps whose metrics are on at `interval`.
fn on(change: u64, interval: u64) -> DesiredState {
    desired(change, "automatic", &[], Some((true, interval)))
}

/// A desired state without apps whose metrics are off.
fn off(change: u64) -> DesiredState {
    desired(change, "automatic", &[], Some((false, 10)))
}

/// Where the agent writes the logger's configuration below its state
/// directory `state_dir`.
fn configuration(state_dir: &Path) -> PathBuf {
    state_dir.join("metrics/pmlogger.config")
}

/// The calls of `calls` that ask `systemctl` to `verb` the unit `unit`,
/// whatever options they carry.
fn asked<'a>(calls: &'a [String], verb: &str, unit: &str) -> Vec<&'a String> {
    calls
        .iter()
        .filter(|call| {
            let words: Vec<&str> = call.split(' ').collect();
            words.first() == Some(&"systemctl")
                && words.get(1) == Some(&verb)
                && words.last() == Some(&unit)
        })
        .collect()
}

/// Whether `call` asks `systemctl` whether a unit of Performance Co-Pilot is
/// active.
fn asks_whether_active(call: &str) -> bool {
    call == format!("systemctl is-active {PMCD}")
        || call == format!("systemctl is-active {PMLOGGER}")
}

/// Has the stand-ins call a unit of Performance Co-Pilot active, or not.
fn set_active(stand_ins: &StandIns, active: bool) {
    for unit in [PMCD, PMLOGGER] {
        let call = format!("systemctl is-active {unit}");
        if active {
            stand_ins.answer(&call, 0, "active");
        } else {
            stand_ins.answer(&call, 3, "inactive");
        }
    }
}

/// Asserts that `text`, a logger configuration, logs every metric of
/// [`METRICS`] every `interval` seconds, and nothing at another interval.
fn assert_logs_every(text: &str, interval: u64) {
    let every = format!("every {interval} sec");
    assert!(text.contains(&every), "no {every:?} in {text:?}");
    assert_eq!(
        text.matches("every ").count(),
        text.matches(&every).count(),
        "another interval in {text:?}"
    );
    let named: Vec<&str> = text.lines().map(str::trim).collect();
    for metric in METRICS {
        assert!(named.contains(&metric), "no {metric} in {text:?}");
    }
}

/// Lines a stand-in for `systemctl` runs before it answers from its table:
/// a started unit of Performance Co-Pilot is inactive for 3 s and active
/// after them, as one whose start takes that long, and a stopped one is
/// inactive. Its calls are recorded as any other.
const ACTIVE_3_S_AFTER_A_START: &str = r#"dir=$(dirname "$0")
for unit in pmcd.service pmlogger.service; do
    case "$*" in
    "start --no-block $unit" | "restart --no-block $unit") date +%s >"$dir/.started-$unit" ;;
    "stop $unit") rm -f "$dir/.started-$unit" ;;
    "is-active $unit")
        printf '%s\n' "systemctl $*" >>"$dir/.calls"
        if [ -f "$dir/.started-$unit" ] && [ $(($(date +%s) - $(cat "$dir/.started-$unit"))) -ge 3 ]; then
            echo active
            exit 0
        fi
        echo inactive
        exit 3
        ;;
    esac
done
"#;

/// Lines a stand-in for `systemctl` runs before it answers from its table:
/// `is-active pmlogger.service` prints `activating` the first two times and
/// `active` from the third on.
const ACTIVE_FROM_THE_THIRD_LOOK: &str = r#"if [ "$*" = "is-active pmlogger.service" ]; then
    dir=$(dirname "$0")
    printf '%s\n' "systemctl $*" >>"$dir/.calls"
    looks=$(($(cat "$dir/.looks" 2>/dev/null || echo 0) + 1))
    echo "$looks" >"$dir/.looks"
    if [ "$looks" -ge 3 ]; then
        echo active
        exit 0
    fi
    echo activating
    exit 3
fi
"#;

/// Lines a stand-in for `systemctl` runs before it answers from its table:
/// it keeps the state of each unit of Performance Co-Pilot in a file beside
/// it, active after a start or a restart and inactive after a stop, as
/// QM's systemd does for a unit that starts at once, and answers
/// `is-active` from it. Each start of a unit that is not active, and each
/// restart, gives the unit's run a new id, which it answers the question
/// for the unit's `InvocationID` with. While the file `.stop-fails` is
/// beside it, a stop leaves the unit as it was. Every call is recorded as
/// any other.
const UNITS_KEEP_THEIR_STATES: &str = r#"dir=$(dirname "$0")
case "$1" in
start | restart | stop | is-active | show)
    for unit; do :; done
    case "$unit" in
    pmcd.service | pmlogger.service)
        case "$1" in
        start | restart)
            if [ "$1" = restart ] || [ ! -f "$dir/.active-$unit" ]; then
                echo $(($(cat "$dir/.invocation-$unit" 2>/dev/null || echo 0) + 1)) >"$dir/.invocation-$unit"
            fi
            touch "$dir/.active-$unit"
            ;;
        stop) [ -f "$dir/.stop-fails" ] || rm -f "$dir/.active-$unit" ;;
        show)
            if [ "$2" = --property=InvocationID ]; then
                printf '%s\n' "systemctl $*" >>"$dir/.calls"
                cat "$dir/.invocation-$unit" 2>/dev/null
                exit 0
            fi
            ;;
        is-active)
            printf '%s\n' "systemctl $*" >>"$dir/.calls"
            if [ -f "$dir/.active-$unit" ]; then
                echo active
                exit 0
            fi
            echo inactive
            exit 3
            ;;
        esac
        ;;
    esac
    ;;
esac
"#;

/// Has the stand-in for `systemctl` of `stand_ins` keep the states of the
/// units of Performance Co-Pilot ([`UNITS_KEEP_THEIR_STATES`]), both of
/// them active, each in its first run, from the start or both inactive.
fn units_keep_their_states(stand_ins: &StandIns, active: bool) {
    systemctl_runs_first(stand_ins, UNITS_KEEP_THEIR_STATES);
    if active {
        let dir = stand_ins.program("systemctl");
        let dir = dir.parent().expect("the stand-ins' directory");
        for unit in [PMCD, PMLOGGER] {
            std::fs::write(dir.join(format!(".active-{unit}")), "").expect("the unit's state");
            std::fs::write(dir.join(format!(".invocation-{unit}")), "1\n").expect("the unit's run");
        }
    }
}

/// Has the stand-in for `systemctl` of `stand_ins` run `lines` before it
/// answers from its table.
fn systemctl_runs_first(stand_ins: &StandIns, lines: &str) {
    let path = stand_ins.program("systemctl");
    let script = std::fs::read_to_string(&path).expect("the stand-in");
    let (shebang, rest) = script.split_once('\n').expect("a script");
    let new = path.with_extension("new");
    std::fs::write(&new, format!("{shebang}\n{lines}{rest}")).expect("the stand-in");
    std::fs::set_permissions(&new, std::fs::Permissions::from_mode(0o755))
        .expect("a stand-in that can be run");
    std::fs::rename(&new, &path).expect("the stand-in in its place");
}

/// The inventory as the agent makes it of the collection's `report`, without
/// the time, on a device that took in the desired state of the change
/// `taken` and whose apps and OS image are worked out for it.
fn inventory_of(taken: u64, report: &metrics::Report) -> Value {
    let apps = apps::Report {
        change: taken,
        ..apps::Report::default()
    };
    let os = os::Report {
        change: taken,
        ..os::Report::default()
    };
    let desired = inventory::Desired {
        change: taken,
        ..inventory::Desired::default()
    }
    .reached_by(&apps, &os, report);
    inventory::content(
        DID,
        &desired,
        &Reading::unreachable(),
        None,
        &[],
        &[],
        &[],
        &report.entry,
    )
}

/// The entry `metrics.qm` an inventory holds in each of its three forms.
fn entry(state: &str, interval: Option<u64>, reason: Option<&str>) -> Value {
    json!({"state": state, "interval_seconds": interval, "reason": reason})
}

/// The modification time of the file at `path`.
fn modified(path: &Path) -> SystemTime {
    std::fs::metadata(path)
        .and_then(|meta| meta.modified())
        .unwrap_or_else(|err| panic!("{}: {err}", path.display()))
}

/// The agent's collection of metrics alone, on a state directory and
/// stand-ins of its own, on the desired state the test hands it.
struct Collection {
    dir: tempfile::TempDir,
    stand_ins: StandIns,
    wanted: watch::Sender<Option<DesiredState>>,
    reports: watch::Receiver<metrics::Report>,
    task: JoinHandle<()>,
}

impl Drop for Collection {
    fn drop(&mut self) {
        self.task.abort();
    }
}

impl Collection {
    /// Starts the collection on a QM in which Performance Co-Pilot does not
    /// run, without a desired state.
    fn start() -> Collection {
        Collection::starting("", |_| {})
    }

    /// As [`Collection::start`], with a stand-in for `systemctl` that runs
    /// `lines` before it answers from its table, and with the config as
    /// `config` leaves it.
    fn starting(lines: &str, config: impl FnOnce(&mut metrics::Config)) -> Collection {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(&dir.path().join("bin"));
        systemctl_runs_first(&stand_ins, lines);
        let (wanted, reports, task) = collecting(dir.path(), &stand_ins, None, config);
        Collection {
            dir,
            stand_ins,
            wanted,
            reports,
            task,
        }
    }

    /// Stops the collection and starts it again, as when the agent is
    /// started again: on the same state directory, stand-ins and archives,
    /// holding the desired state it was handed last, and with the config as
    /// `config` leaves it.
    async fn start_again(&mut self, config: impl FnOnce(&mut metrics::Config)) {
        self.task.abort();
        // Cancelled, as it was asked to be.
        let _ = (&mut self.task).await;
        let kept = self.wanted.borrow().clone();
        let (wanted, reports, task) = collecting(self.dir.path(), &self.stand_ins, kept, config);
        self.wanted = wanted;
        self.reports = reports;
        self.task = task;
    }

    /// The inventory as the agent makes it now, on a device that took in
    /// the desired state of the change `taken`.
    fn inventory(&self, taken: u64) -> Value {
        inventory_of(taken, &self.reports.borrow())
    }

    /// Waits until the inventory on a device that took in the change
    /// `taken` is one that `met` accepts, for at most `limit`, and returns
    /// it.
    async fn inventory_until(
        &self,
        taken: u64,
        limit: Duration,
        what: &str,
        met: impl Fn(&Value) -> bool,
    ) -> Value {
        let began = Instant::now();
        loop {
            let inventory = self.inventory(taken);
            if met(&inventory) {
                return inventory;
            }
            assert!(
                began.elapsed() < limit,
                "{what}: not after {limit:?}; the inventory is {inventory:#}, and QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// Hands the agent a desired state, as when it takes one in.
    fn take_in(&self, desired: DesiredState) {
        self.wanted.send_replace(Some(desired));
    }

    /// Hands the agent `desired` and waits until it asked whether a unit of
    /// Performance Co-Pilot is active for it.
    async fn reconcile(&self, desired: DesiredState) {
        let asked = || {
            self.stand_ins
                .calls()
                .iter()
                .filter(|call| asks_whether_active(call))
                .count()
        };
        let before = asked();
        self.take_in(desired);
        let began = Instant::now();
        while asked() == before {
            assert!(
                began.elapsed() < SOON,
                "the reconcile asked nothing after {SOON:?}; QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// The logger's configuration.
    fn configuration(&self) -> PathBuf {
        configuration(&self.dir.path().join("state"))
    }

    /// The directory the agent looks at the archives in.
    fn archives(&self) -> PathBuf {
        archives_below(self.dir.path())
    }

    /// Waits until the stand-ins' record is one that `met` accepts, for at
    /// most [`SOON`], and returns it.
    async fn until(&self, what: &str, met: impl Fn(&[String]) -> bool) -> Vec<String> {
        until_called(&self.stand_ins, what, met).await
    }

    /// Has the agent start the collection at `interval`, and forgets what
    /// the stand-ins were called for it.
    async fn collects_at(&self, interval: u64) {
        self.take_in(on(1, interval));
        self.until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
        set_active(&self.stand_ins, true);
        self.stand_ins.forget_calls();
    }
}

/// Runs the collection on the state directory and archives below `dir`,
/// with the stand-in for `systemctl` of `stand_ins`, holding the desired
/// state `kept` when it starts and with the config as `config` leaves it:
/// where desired states are handed to it, where its reports are read, and
/// its task.
fn collecting(
    dir: &Path,
    stand_ins: &StandIns,
    kept: Option<DesiredState>,
    config: impl FnOnce(&mut metrics::Config),
) -> (
    watch::Sender<Option<DesiredState>>,
    watch::Receiver<metrics::Report>,
    JoinHandle<()>,
) {
    let mut collecting = metrics::Config::new(&dir.join("state"));
    collecting.systemctl = stand_ins.program("systemctl");
    collecting.archive_dir = archives_below(dir);
    config(&mut collecting);
    let (wanted, desired) = watch::channel(kept);
    let collector = metrics::Collector::new(collecting);
    let reports = collector.reports();
    // Nothing is known of the host: no host agent answers.
    let (_, host) = watch::channel(Reading::unreachable());
    let task = tokio::spawn(metrics::run(collector, desired, host));
    (wanted, reports, task)
}

/// Waits until the record of `stand_ins` is one that `met` accepts, for at
/// most [`SOON`], and returns it.
async fn until_called(
    stand_ins: &StandIns,
    what: &str,
    met: impl Fn(&[String]) -> bool,
) -> Vec<String> {
    called_within(stand_ins, SOON, what, met).await
}

/// Waits until the record of `stand_ins` is one that `met` accepts, for at
/// most `limit`, and returns it.
async fn called_within(
    stand_ins: &StandIns,
    limit: Duration,
    what: &str,
    met: impl Fn(&[String]) -> bool,
) -> Vec<String> {
    let began = Instant::now();
    loop {
        let calls = stand_ins.calls();
        if met(&calls) {
            return calls;
        }
        assert!(
            began.elapsed() < limit,
            "{what}: not after {limit:?}; QM was told {calls:?}"
        );
        tokio::time::sleep(POLL).await;
    }
}

/// The directory of the archives below a test's directory `dir`.
fn archives_below(dir: &Path) -> PathBuf {
    dir.join("archive/fleet")
}

/// The call that tells the logger to end its archive and begin a new one:
/// the signal for it, to the logger's own process alone.
const ROLL: &str = "systemctl kill --kill-whom=main --signal=SIGUSR2 pmlogger.service";

/// The calls of `calls` that tell the logger to begin a new archive.
fn rolls(calls: &[String]) -> Vec<&String> {
    calls.iter().filter(|call| *call == ROLL).collect()
}

/// Writes in `dir` the three files of an archive with the base name `base`
/// as the logger begins them: its metadata and its index, both still
/// empty, and its first volume, of `volume` bytes.
fn write_archive(dir: &Path, base: &str, volume: u64) {
    std::fs::create_dir_all(dir).expect("the archive directory");
    for part in ["meta", "index"] {
        std::fs::write(dir.join(format!("{base}.{part}")), "").expect("a file of the archive");
    }
    let file = std::fs::File::create(dir.join(format!("{base}.0"))).expect("the volume");
    file.set_len(volume).expect("the volume's size");
}

/// Has every file of `dir` whose name begins with `base` and a dot been
/// modified `age` ago.
fn age_archive(dir: &Path, base: &str, age: Duration) {
    let when = SystemTime::now() - age;
    for entry in std::fs::read_dir(dir).expect("the archive directory") {
        let path = entry.expect("an entry").path();
        let name = path
            .file_name()
            .and_then(|name| name.to_str())
            .unwrap_or("");
        if name.starts_with(&format!("{base}.")) {
            std::fs::File::options()
                .write(true)
                .open(&path)
                .and_then(|file| file.set_modified(when))
                .unwrap_or_else(|err| panic!("{}: {err}", path.display()));
        }
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn has_the_logger_begin_a_new_archive_once_the_one_it_writes_reaches_5_mb_and_stops_nothing()
{
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(200);
        config.archive_look = Duration::from_secs(1);
    });
    collection.collects_at(5).await;
    let active = entry("Active", Some(5), None);
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == active
        })
        .await;
    let archives = collection.archives();
    // An archive the logger wrote before, past 5 MB, and the one it writes,
    // whose volume is the archive's whole size while its metadata and
    // index are empty.
    write_archive(&archives, "20261213.09.00", 6_000_000);
    age_archive(&archives, "20261213.09.00", Duration::from_secs(3600));
    let written = "20261213.10.00";
    write_archive(&archives, written, 4_999_999);
    collection.stand_ins.forget_calls();

    // Three looks and more find the archive it writes below 5 MB.
    tokio::time::sleep(Duration::from_millis(3500)).await;
    let calls = collection.stand_ins.calls();
    assert!(rolls(&calls).is_empty(), "below 5 MB: {calls:?}");

    // The logger writes on, past 5 MB.
    std::fs::File::options()
        .write(true)
        .open(archives.join(format!("{written}.0")))
        .and_then(|file| file.set_len(5_000_001))
        .expect("the volume grown");

    called_within(
        &collection.stand_ins,
        Duration::from_secs(3),
        "the logger is told to begin a new archive",
        |calls| !rolls(calls).is_empty(),
    )
    .await;
    // Two looks more find the same archive: it is not asked for again.
    tokio::time::sleep(Duration::from_millis(2500)).await;
    let calls = collection.stand_ins.calls();
    assert_eq!(rolls(&calls).len(), 1, "{calls:?}");
    for verb in ["stop", "restart", "start"] {
        for unit in [PMCD, PMLOGGER] {
            assert!(asked(&calls, verb, unit).is_empty(), "{calls:?}");
        }
    }
    assert_eq!(collection.inventory(1)["metrics"]["qm"], active);
}

/// Every file in `dir`, with its content and its modification time, in the
/// order of their paths.
fn archive_files(dir: &Path) -> Vec<(PathBuf, Vec<u8>, SystemTime)> {
    files_where(dir, |_| true)
}

/// Starts the QM agent of `device`, which looks at the archives every
/// second.
fn qm_agent_looking_every_second(device: &Device) -> Program {
    qm_agent_looking_every_second_with(device, &[])
}

/// As [`qm_agent_looking_every_second`], with `more` after the agent's
/// arguments: the limits of the recording a test shortens.
fn qm_agent_looking_every_second_with(device: &Device, more: &[&str]) -> Program {
    let mut args = device.qm_agent_args();
    args.extend(["--metrics-look-seconds".into(), "1".into()]);
    args.extend(more.iter().map(Into::into));
    Program::start(
        testkit::program("qm-agent", "qm-agent"),
        args,
        &[("PATH", &device.qm_agent_path())],
    )
}

/// The files of `dir` whose names begin with `base` and a dot, with their
/// contents and modification times, in the order of their paths: the files
/// of the archive `base`, none when it is gone.
fn files_of(dir: &Path, base: &str) -> Vec<(PathBuf, Vec<u8>, SystemTime)> {
    let prefix = format!("{base}.");
    files_where(dir, |name| name.starts_with(&prefix))
}

/// The files of `dir` whose names `named` accepts, with their contents and
/// modification times, in the order of their paths; a file deleted while
/// they are read is left out.
fn files_where(dir: &Path, named: impl Fn(&str) -> bool) -> Vec<(PathBuf, Vec<u8>, SystemTime)> {
    let mut files: Vec<(PathBuf, Vec<u8>, SystemTime)> = std::fs::read_dir(dir)
        .unwrap_or_else(|err| panic!("{}: {err}", dir.display()))
        .map(|entry| entry.expect("an entry").path())
        .filter(|path| {
            path.file_name()
                .and_then(|name| name.to_str())
                .is_some_and(&named)
        })
        .filter_map(|path| {
            // Deleted since the directory was read.
            let content = std::fs::read(&path).ok()?;
            let when = std::fs::metadata(&path)
                .and_then(|meta| meta.modified())
                .ok()?;
            Some((path, content, when))
        })
        .collect();
    files.sort();
    files
}

/// How many bytes the files directly in `dir` take together.
fn bytes_in(dir: &Path) -> u64 {
    std::fs::read_dir(dir)
        .unwrap_or_else(|err| panic!("{}: {err}", dir.display()))
        .filter_map(|entry| std::fs::symlink_metadata(entry.ok()?.path()).ok())
        .filter(std::fs::Metadata::is_file)
        .map(|meta| meta.len())
        .sum()
}

/// The archives a `metrics-pruned` line names, in the order of their names.
fn pruned_archives(line: &Value) -> Vec<String> {
    let mut names: Vec<String> = line["archives"]
        .as_array()
        .unwrap_or_else(|| panic!("no archives in {line}"))
        .iter()
        .map(|name| name.as_str().expect("a name").to_string())
        .collect();
    names.sort();
    names
}

#[test]
fn deletes_every_archive_past_the_age_with_all_its_files_and_keeps_a_younger_one_whole() {
    let device = Device::new();
    let archives = device.archive_dir();
    // Archives last written 5 s, 11 s and 60 s ago, each with its three
    // files, against an age limit of 10 s.
    let (young, older, oldest) = ("20261213.11.59", "20261213.11.58", "20261213.11.50");
    for (base, age) in [(young, 5), (older, 11), (oldest, 60)] {
        write_archive(&archives, base, 1000);
        age_archive(&archives, base, Duration::from_secs(age));
    }
    let kept = files_of(&archives, young);
    assert_eq!(kept.len(), 3);
    let _host = device.host_agent();
    // Collection on: the limit holds whether it is on or off.
    keep(&device, &answer(4, "automatic", &[], Some((true, 5))));

    let qm = qm_agent_looking_every_second_with(&device, &["--metrics-max-age-seconds", "10"]);

    let (_, pruned) = event(&qm, "metrics-pruned", Duration::from_secs(3))
        .unwrap_or_else(|| panic!("no metrics-pruned within 3 s: {:?}", qm.stderr()));
    assert_eq!(pruned["why"], "age", "{pruned}");
    assert_eq!(pruned["level"], "info", "{pruned}");
    assert_eq!(
        pruned_archives(&pruned),
        vec![oldest.to_string(), older.to_string()],
        "{pruned}"
    );
    for base in [older, oldest] {
        assert!(files_of(&archives, base).is_empty(), "{base} is left");
    }
    assert_eq!(files_of(&archives, young), kept, "the younger archive");
}

#[test]
fn deletes_the_oldest_archives_down_to_the_limit_less_10_mb_and_never_holds_more_than_the_limit() {
    let device = Device::new();
    let archives = device.archive_dir();
    // Five archives of 1 MB, last written one after the other, against a
    // limit of 12 MB: at most 2 MB are left after a look.
    let first: Vec<String> = (0..5).map(|n| format!("20261213.10.0{n}")).collect();
    for (base, age) in first.iter().zip([50, 40, 30, 20, 10]) {
        write_archive(&archives, base, 1_000_000);
        age_archive(&archives, base, Duration::from_secs(age));
    }
    let youngest: Vec<_> = first[3..]
        .iter()
        .map(|base| files_of(&archives, base))
        .collect();
    let _host = device.host_agent();

    let qm = qm_agent_looking_every_second_with(&device, &["--metrics-max-megabytes", "12"]);

    let (_, pruned) = event(&qm, "metrics-pruned", Duration::from_secs(3))
        .unwrap_or_else(|| panic!("no metrics-pruned within 3 s: {:?}", qm.stderr()));
    assert_eq!(pruned["why"], "size", "{pruned}");
    assert_eq!(pruned_archives(&pruned), first[..3].to_vec(), "{pruned}");
    for base in &first[..3] {
        assert!(files_of(&archives, base).is_empty(), "{base} is left");
    }
    for (base, files) in first[3..].iter().zip(&youngest) {
        assert_eq!(&files_of(&archives, base), files, "{base}");
    }

    // The logger writes on: an archive of 1 MB every second for 10 s.
    let mut written = first.clone();
    for n in 0..10 {
        let base = format!("20261213.11.{n:02}");
        write_archive(&archives, &base, 1_000_000);
        written.push(base);
        for _ in 0..10 {
            let bytes = bytes_in(&archives);
            assert!(bytes <= 12_000_000, "the directory holds {bytes} bytes");
            std::thread::sleep(Duration::from_millis(100));
        }
    }
    // What is left are the youngest archives.
    let left: Vec<&String> = written
        .iter()
        .filter(|base| !files_of(&archives, base).is_empty())
        .collect();
    assert!(!left.is_empty());
    let youngest_left: Vec<&String> = written[written.len() - left.len()..].iter().collect();
    assert_eq!(left, youngest_left, "the archives left");
    assert!(qm
        .stderr()
        .iter()
        .all(|line| !line.text.contains("metrics-prune-failed")));
}

#[test]
fn the_agent_and_the_hosts_metrics_keeper_each_keep_their_own_directory_and_touch_nothing_of_the_other(
) {
    let device = Device::new();
    let (qm_dir, host_dir) = (device.archive_dir(), device.path("host-archives"));
    let hour = Duration::from_secs(3600);
    // QM's limits are 12 MB and an hour, the host's 50 MB and 30 s: each
    // directory holds an archive past its own limits, and one within them
    // that the limits of the other would delete.
    let (qm_stale, qm_minute) = ("20261213.08.00", "20261213.09.00");
    write_archive(&qm_dir, qm_stale, 1000);
    age_archive(&qm_dir, qm_stale, 2 * hour);
    write_archive(&qm_dir, qm_minute, 1000);
    age_archive(&qm_dir, qm_minute, Duration::from_secs(60));
    let host_stale = "20261213.07.00";
    write_archive(&host_dir, host_stale, 1000);
    age_archive(&host_dir, host_stale, Duration::from_secs(60));
    let host_five: Vec<String> = (0..5).map(|n| format!("20261213.10.0{n}")).collect();
    for (base, age) in host_five.iter().zip([5, 4, 3, 2, 1]) {
        write_archive(&host_dir, base, 1_000_000);
        age_archive(&host_dir, base, Duration::from_secs(age));
    }
    let qm_kept = files_of(&qm_dir, qm_minute);
    let host_kept: Vec<_> = host_five
        .iter()
        .map(|base| files_of(&host_dir, base))
        .collect();
    let host_stand_ins = StandIns::of(&device.path("host-bin"), &["systemctl"]);
    let _host = device.host_agent();

    let qm = qm_agent_looking_every_second_with(
        &device,
        &[
            "--metrics-max-megabytes",
            "12",
            "--metrics-max-age-seconds",
            "3600",
        ],
    );
    let keeper = Program::start(
        testkit::program("metrics-keeper", "metrics-keeper"),
        [
            "--dir".into(),
            host_dir.clone().into_os_string(),
            "--look-seconds".into(),
            "1".into(),
            "--max-age-seconds".into(),
            "30".into(),
            "--systemctl".into(),
            host_stand_ins.program("systemctl").into_os_string(),
        ],
        &[],
    );

    let (_, qm_pruned) = event(&qm, "metrics-pruned", Duration::from_secs(3))
        .unwrap_or_else(|| panic!("no metrics-pruned of QM within 3 s: {:?}", qm.stderr()));
    let (_, host_pruned) =
        event(&keeper, "metrics-pruned", Duration::from_secs(3)).unwrap_or_else(|| {
            panic!(
                "no metrics-pruned of the host within 3 s: {:?}",
                keeper.stderr()
            )
        });
    assert_eq!(pruned_archives(&qm_pruned), [qm_stale], "{qm_pruned}");
    assert_eq!(pruned_archives(&host_pruned), [host_stale], "{host_pruned}");
    assert!(files_of(&qm_dir, qm_stale).is_empty(), "{qm_stale} is left");
    assert!(
        files_of(&host_dir, host_stale).is_empty(),
        "{host_stale} is left"
    );

    // Two looks more of each leave what is within each one's own limits.
    std::thread::sleep(Duration::from_millis(2500));
    assert_eq!(
        files_of(&qm_dir, qm_minute),
        qm_kept,
        "QM's archive of a minute"
    );
    for (base, files) in host_five.iter().zip(&host_kept) {
        assert_eq!(&files_of(&host_dir, base), files, "the host's {base}");
    }
    for (program, name) in [(&qm, "QM agent"), (&keeper, "metrics-keeper")] {
        let pruned: Vec<_> = program
            .stderr()
            .into_iter()
            .filter(|line| line.text.contains("metrics-pruned"))
            .collect();
        assert_eq!(pruned.len(), 1, "{name}: {pruned:?}");
    }
    // No archive reached 5 MB: neither asks its systemctl for a new one.
    assert!(
        host_stand_ins.calls().is_empty(),
        "{:?}",
        host_stand_ins.calls()
    );
    assert!(rolls(&device.stand_ins().calls()).is_empty());
}

#[tokio::test(flavor = "multi_thread")]
async fn goes_on_looking_while_collection_is_off_and_deletes_an_archive_once_it_passes_the_age() {
    let collection = Collection::starting(UNITS_KEEP_THEIR_STATES, |config| {
        config.look_interval = Duration::from_millis(200);
        config.archive_look = Duration::from_secs(1);
        config.max_age = Duration::from_secs(6);
    });
    collection.take_in(on(1, 5));
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
    let archives = collection.archives();
    let base = "20261213.12.00";
    write_archive(&archives, base, 1000);
    let written = Instant::now();
    let files = files_of(&archives, base);
    collection.stand_ins.forget_calls();

    collection.take_in(off(2));
    let inactive = entry("Inactive", None, None);
    collection
        .inventory_until(2, SOON, "the collection is inactive", |inventory| {
            inventory["metrics"]["qm"] == inactive
        })
        .await;

    loop {
        let now = files_of(&archives, base);
        assert_eq!(collection.inventory(2)["metrics"]["qm"], inactive);
        if written.elapsed() < Duration::from_secs(5) {
            assert_eq!(now, files, "after {:?}", written.elapsed());
        }
        if now.is_empty() {
            break;
        }
        assert!(
            written.elapsed() < Duration::from_secs(9),
            "the archive is left after 9 s: {:?}",
            now.iter().map(|(path, _, _)| path).collect::<Vec<_>>()
        );
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    let calls = collection.stand_ins.calls();
    for unit in [PMCD, PMLOGGER] {
        assert!(asked(&calls, "start", unit).is_empty(), "{calls:?}");
        assert!(asked(&calls, "restart", unit).is_empty(), "{calls:?}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn deletes_only_the_files_of_archives_directly_in_its_directory_and_follows_no_link() {
    let collection = Collection::starting("", |config| {
        config.archive_look = Duration::from_secs(1);
        config.max_age = Duration::from_secs(10);
    });
    collection.collects_at(5).await;
    let archives = collection.archives();
    let hour = Duration::from_secs(3600);
    let old = ["20261212.10.00", "20261212.11.00"];
    for base in old {
        write_archive(&archives, base, 1000);
        age_archive(&archives, base, hour);
    }
    // Beside them, as old: a file of no archive, and a subdirectory named
    // as a volume with a file of an archive in it.
    std::fs::write(archives.join("notes.txt"), "a note").expect("a file");
    age_archive(&archives, "notes", hour);
    let below = archives.join("20261212.09.00.0");
    write_archive(&below, "20261212.09.00", 1000);
    age_archive(&below, "20261212.09.00", hour);
    // An old archive in a directory beside it.
    let beside = archives.parent().expect("its parent").join("other");
    write_archive(&beside, "20261212.08.00", 1000);
    age_archive(&beside, "20261212.08.00", hour);
    // A link named as a volume, to an old file of an archive elsewhere.
    let elsewhere = collection.dir.path().join("elsewhere");
    write_archive(&elsewhere, "20261212.07.00", 1000);
    age_archive(&elsewhere, "20261212.07.00", hour);
    let link = archives.join("20261212.07.00.0");
    std::os::unix::fs::symlink(elsewhere.join("20261212.07.00.0"), &link).expect("a link");
    let others = |what: &str| -> Vec<(PathBuf, Vec<u8>, SystemTime)> {
        let mut files = archive_files(&below);
        files.extend(archive_files(&beside));
        files.extend(archive_files(&elsewhere));
        files.extend(files_of(&archives, "notes"));
        assert_eq!(files.len(), 10, "{what}: {files:?}");
        files
    };
    let before = others("before");

    let began = Instant::now();
    while old.iter().any(|base| !files_of(&archives, base).is_empty()) {
        assert!(
            began.elapsed() < Duration::from_secs(3),
            "the old archives are left after 3 s"
        );
        tokio::time::sleep(POLL).await;
    }
    // A look more.
    tokio::time::sleep(Duration::from_millis(1200)).await;

    assert_eq!(others("after"), before);
    assert!(below.is_dir());
    match std::fs::symlink_metadata(&link) {
        Ok(meta) => assert!(meta.file_type().is_symlink(), "{meta:?}"),
        Err(err) => assert_eq!(err.kind(), std::io::ErrorKind::NotFound, "{err}"),
    }
}

/// Whether the tests run as root, for whom no directory's modes keep a
/// file from being deleted.
fn as_root() -> bool {
    // SAFETY: geteuid takes nothing and touches no memory.
    unsafe { libc::geteuid() == 0 }
}

/// A directory whose entries cannot be deleted while this is held, as its
/// modes are read-only; dropping it makes them deletable again.
struct Undeletable(PathBuf);

impl Undeletable {
    fn new(dir: &Path) -> Undeletable {
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o555))
            .expect("a read-only directory");
        Undeletable(dir.into())
    }
}

impl Drop for Undeletable {
    fn drop(&mut self) {
        let _ = std::fs::set_permissions(&self.0, std::fs::Permissions::from_mode(0o755));
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn logs_a_file_it_cannot_delete_leaves_the_collection_as_it_is_and_deletes_it_at_a_later_look(
) {
    if as_root() {
        eprintln!("skipped: root deletes the files of a read-only directory");
        return;
    }
    let base = "20261212.10.00";
    let hour = Duration::from_secs(3600);

    // What the agent logs of it.
    let device = Device::new();
    let archives = device.archive_dir();
    write_archive(&archives, base, 1000);
    age_archive(&archives, base, hour);
    let paths: Vec<String> = files_of(&archives, base)
        .into_iter()
        .map(|(path, _, _)| path.to_str().expect("a path").to_string())
        .collect();
    let undeletable = Undeletable::new(&archives);
    let _host = device.host_agent();
    let qm = qm_agent_looking_every_second_with(&device, &["--metrics-max-age-seconds", "10"]);
    let (_, failed) = event(&qm, "metrics-prune-failed", Duration::from_secs(3))
        .unwrap_or_else(|| panic!("no metrics-prune-failed within 3 s: {:?}", qm.stderr()));
    assert_eq!(failed["level"], "warn", "{failed}");
    assert!(
        paths.contains(&failed["file"].as_str().unwrap_or("").to_string()),
        "{failed} names none of {paths:?}"
    );
    assert!(
        !failed["error"].as_str().unwrap_or("").is_empty(),
        "{failed}"
    );
    assert_eq!(files_of(&archives, base).len(), 3);
    drop(undeletable);
    let (_, pruned) = event(&qm, "metrics-pruned", Duration::from_secs(3))
        .unwrap_or_else(|| panic!("no metrics-pruned within 3 s: {:?}", qm.stderr()));
    assert_eq!(pruned_archives(&pruned), vec![base.to_string()], "{pruned}");
    assert!(files_of(&archives, base).is_empty());
    drop(qm);

    // What it makes of the collection: nothing.
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(200);
        config.archive_look = Duration::from_secs(1);
        config.max_age = Duration::from_secs(10);
    });
    collection.collects_at(5).await;
    let active = entry("Active", Some(5), None);
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == active
        })
        .await;
    let archives = collection.archives();
    write_archive(&archives, base, 1000);
    age_archive(&archives, base, hour);
    let undeletable = Undeletable::new(&archives);
    collection.stand_ins.forget_calls();
    // Looks enough to have tried it twice.
    tokio::time::sleep(Duration::from_millis(2500)).await;
    assert_eq!(files_of(&archives, base).len(), 3);
    assert_eq!(collection.inventory(1)["metrics"]["qm"], active);
    let calls = collection.stand_ins.calls();
    assert!(calls.is_empty(), "{calls:?}");

    drop(undeletable);
    let began = Instant::now();
    while !files_of(&archives, base).is_empty() {
        assert!(
            began.elapsed() < Duration::from_secs(3),
            "the archive is left 3 s after it could be deleted"
        );
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(collection.inventory(1)["metrics"]["qm"], active);
}

#[test]
fn the_agent_leaves_every_archive_in_place_when_it_starts_with_metrics_on_and_with_them_off() {
    let device = Device::new();
    let archives = device.archive_dir();
    std::fs::create_dir_all(&archives).expect("the archive directory");
    // Archives of a minute, an hour and 23 hours, each with its three
    // files, the newest well below 5 MB.
    for (base, age) in [
        ("20261213.11.59", 60),
        ("20261213.11.00", 3600),
        ("20261212.13.00", 23 * 3600),
    ] {
        for part in ["meta", "index", "0"] {
            let name = format!("{base}.{part}");
            std::fs::write(archives.join(&name), name.repeat(100)).expect("a file of the archive");
        }
        age_archive(&archives, base, Duration::from_secs(age));
    }
    let before = archive_files(&archives);
    assert_eq!(before.len(), 9);
    let _host = device.host_agent();
    // Two looks, the first at the start, and time to spare.
    let two_looks = Duration::from_millis(2500);

    keep(&device, &answer(4, "automatic", &[], Some((true, 5))));
    let mut qm = qm_agent_looking_every_second(&device);
    logged(&qm, "metrics-started");
    std::thread::sleep(two_looks);
    assert!(qm.is_running(), "{:?}", qm.stderr());
    assert_eq!(
        archive_files(&archives),
        before,
        "after a start with metrics on"
    );

    qm.signal(libc::SIGTERM);
    assert!(qm.exit_code(SOON).is_some(), "the agent does not stop");
    keep(&device, &answer(5, "automatic", &[], Some((false, 5))));
    let mut qm = qm_agent_looking_every_second(&device);
    std::thread::sleep(two_looks);
    assert!(qm.is_running(), "{:?}", qm.stderr());
    assert_eq!(
        archive_files(&archives),
        before,
        "after a start with metrics off"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn writes_the_configuration_and_then_starts_both_units_when_metrics_go_on() {
    let collection = Collection::start();
    // A start is answered late, so that what the agent wrote before it can
    // be read while it waits.
    collection
        .stand_ins
        .answer_after("systemctl start", Duration::from_millis(300), 0, "");

    collection.take_in(on(1, 5));

    let at_the_first_start = {
        collection
            .until("a unit is started", |calls| {
                calls
                    .iter()
                    .any(|call| call.starts_with("systemctl start "))
            })
            .await;
        std::fs::read_to_string(collection.configuration())
    };
    let calls = collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    let written = at_the_first_start.expect("the configuration, written before the first start");
    assert_logs_every(&written, 5);
    assert_eq!(asked(&calls, "start", PMCD).len(), 1, "{calls:?}");
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    // Performance Co-Pilot's user reads the configuration.
    let mode = |path: &Path| std::fs::metadata(path).expect("there").permissions().mode() & 0o777;
    let file = collection.configuration();
    assert_eq!(mode(&file), 0o644);
    assert_eq!(mode(file.parent().expect("its directory")), 0o755);
}

#[tokio::test(flavor = "multi_thread")]
async fn writes_the_configuration_readable_by_the_logger_whatever_modes_it_and_its_directory_had() {
    // A configuration already as wanted, and one of another interval.
    for before in [5, 2] {
        let collection = Collection::start();
        let file = collection.configuration();
        let dir = file.parent().expect("its directory");
        std::fs::create_dir_all(dir).expect("the directory");
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(0o700))
            .expect("the directory's mode");
        std::fs::write(&file, metrics::configuration(before)).expect("the configuration");
        std::fs::set_permissions(&file, std::fs::Permissions::from_mode(0o600))
            .expect("the file's mode");

        collection.take_in(on(1, 5));

        collection
            .until("both units are started", |calls| {
                !asked(calls, "start", PMCD).is_empty()
                    && !asked(calls, "start", PMLOGGER).is_empty()
            })
            .await;
        let mode =
            |path: &Path| std::fs::metadata(path).expect("there").permissions().mode() & 0o777;
        assert_eq!(mode(&file), 0o644, "a configuration at {before} s before");
        assert_eq!(mode(dir), 0o755, "a configuration at {before} s before");
        assert_logs_every(&read(&file), 5);
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn restarts_pmlogger_alone_when_the_interval_changes_while_it_runs() {
    let collection = Collection::start();
    collection.collects_at(5).await;

    collection.take_in(on(2, 2));

    let restarted = |calls: &[String]| !asked(calls, "restart", PMLOGGER).is_empty();
    collection.until("pmlogger is restarted", restarted).await;
    tokio::time::sleep(Duration::from_millis(300)).await;
    let calls = collection.stand_ins.calls();
    assert_logs_every(
        &std::fs::read_to_string(collection.configuration()).expect("the configuration"),
        2,
    );
    assert_eq!(asked(&calls, "restart", PMLOGGER).len(), 1, "{calls:?}");
    let other: Vec<&String> = calls
        .iter()
        .filter(|call| !call.ends_with(&format!(" {PMLOGGER}")))
        .collect();
    assert!(other.is_empty(), "{calls:?}");
    assert!(calls.iter().all(|call| !call.contains(PMCD)), "{calls:?}");
}

#[tokio::test(flavor = "multi_thread")]
async fn counts_a_restarted_logger_only_once_systemd_runs_it_anew() {
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(200);
    });
    collection.collects_at(5).await;
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
    let invocation = format!("systemctl show --property=InvocationID --value {PMLOGGER}");
    collection
        .stand_ins
        .answer(&invocation, 0, "5a0d6c1e0a8b4f7c9d3e2f1a0b9c8d7e");

    collection.take_in(on(2, 2));
    collection
        .until("pmlogger is restarted", |calls| {
            !asked(calls, "restart", PMLOGGER).is_empty()
        })
        .await;

    // Systemd has not run the restart yet: the logger from before it is
    // still active, while the configuration on disk is already the new one.
    let held = Instant::now();
    while held.elapsed() < Duration::from_secs(1) {
        let inventory = collection.inventory(2);
        assert_eq!(inventory["desired_change"], 1, "{inventory:#}");
        assert_eq!(
            inventory["metrics"]["qm"],
            entry("Active", Some(5), None),
            "{inventory:#}"
        );
        tokio::time::sleep(POLL).await;
    }
    // Systemd runs the logger anew.
    collection
        .stand_ins
        .answer(&invocation, 0, "c3b2a1f0e9d84c7b6a5f4e3d2c1b0a9f");
    let inventory = collection
        .inventory_until(2, SOON, "the inventory of change 2", |inventory| {
            inventory["desired_change"] == 2
        })
        .await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Active", Some(2), None),
        "{inventory:#}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn counts_no_logger_active_at_an_interval_whose_restart_failed_and_asks_for_the_restart_again(
) {
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(200);
    });
    collection.collects_at(5).await;
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
    let restart = format!("systemctl restart --no-block {PMLOGGER}");
    collection.stand_ins.answer(
        &restart,
        1,
        "Job for pmlogger.service failed because the control process exited with error code.",
    );
    let restarts = || asked(&collection.stand_ins.calls(), "restart", PMLOGGER).len();
    let failed = entry("Failed", None, Some(START_FAILED));

    // The restart for another interval fails, and so does the one the next
    // desired state with the same setting asks for: the logger that runs
    // still records at the interval before.
    for change in [2, 3] {
        collection.take_in(on(change, 2));
        let inventory = collection
            .inventory_until(
                change,
                SOON,
                &format!("the inventory of change {change}"),
                |inventory| inventory["desired_change"] == change,
            )
            .await;
        assert_eq!(inventory["metrics"]["qm"], failed, "{inventory:#}");
        assert_eq!(restarts(), usize::try_from(change - 1).expect("a count"));
    }

    // The restart succeeds, and systemd takes it up a while later.
    let invocation = format!("systemctl show --property=InvocationID --value {PMLOGGER}");
    collection.stand_ins.answer(&restart, 0, "");
    collection
        .stand_ins
        .answer(&invocation, 0, "5a0d6c1e0a8b4f7c9d3e2f1a0b9c8d7e");
    collection.take_in(on(4, 2));
    collection
        .until("pmlogger is restarted again", |calls| {
            asked(calls, "restart", PMLOGGER).len() == 3
        })
        .await;
    let held = Instant::now();
    while held.elapsed() < Duration::from_secs(1) {
        let inventory = collection.inventory(4);
        assert_eq!(inventory["desired_change"], 3, "{inventory:#}");
        tokio::time::sleep(POLL).await;
    }
    collection
        .stand_ins
        .answer(&invocation, 0, "c3b2a1f0e9d84c7b6a5f4e3d2c1b0a9f");
    let inventory = collection
        .inventory_until(4, SOON, "the inventory of change 4", |inventory| {
            inventory["desired_change"] == 4
        })
        .await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Active", Some(2), None),
        "{inventory:#}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn stops_both_units_and_leaves_the_recording_when_metrics_go_off() {
    let collection = Collection::start();
    collection.collects_at(5).await;
    let archive = collection.dir.path().join("archive/fleet");
    std::fs::create_dir_all(&archive).expect("the archive directory");
    let recorded = archive.join("20261213.10.00.0");
    std::fs::write(&recorded, "a volume of the recording").expect("a file of the recording");
    // The agent's own directory of the collection holds, beside the
    // configuration, a file it did not write.
    let own = collection
        .configuration()
        .parent()
        .expect("its directory")
        .to_path_buf();
    std::fs::write(own.join("pmlogger.log"), "what the logger logged").expect("a file");
    let before = files_below(&own);

    collection.take_in(off(2));

    collection
        .until("both units are stopped", |calls| {
            !asked(calls, "stop", PMCD).is_empty() && !asked(calls, "stop", PMLOGGER).is_empty()
        })
        .await;
    // Whatever the switch does after the stops.
    tokio::time::sleep(Duration::from_millis(300)).await;
    let calls = collection.stand_ins.calls();
    assert!(recorded.exists(), "the recording is gone");
    assert!(
        collection.configuration().exists(),
        "the configuration is gone"
    );
    assert_eq!(files_below(&own), before);
    for verb in ["start", "restart"] {
        for unit in [PMCD, PMLOGGER] {
            assert!(asked(&calls, verb, unit).is_empty(), "{calls:?}");
        }
    }
    // Nothing but questions of QM's systemd and the two stops.
    for unit in [PMCD, PMLOGGER] {
        assert_eq!(asked(&calls, "stop", unit).len(), 1, "{calls:?}");
    }
    let other: Vec<&String> = calls
        .iter()
        .filter(|call| {
            !asks_whether_active(call)
                && **call != load_state(PMLOGGER)
                && **call != format!("systemctl stop {PMLOGGER}")
                && **call != format!("systemctl stop {PMCD}")
        })
        .collect();
    assert!(other.is_empty(), "{calls:?}");
}

/// Every file below `dir`, with its content, in the order of their paths.
fn files_below(dir: &Path) -> Vec<(PathBuf, String)> {
    let mut files = Vec::new();
    for entry in std::fs::read_dir(dir).unwrap_or_else(|err| panic!("{}: {err}", dir.display())) {
        let path = entry.expect("an entry").path();
        if path.is_dir() {
            files.extend(files_below(&path));
        } else {
            let content = read(&path);
            files.push((path, content));
        }
    }
    files.sort();
    files
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_only_whether_the_units_are_active_while_collection_is_as_the_desired_state_says() {
    let collection = Collection::start();
    collection.collects_at(5).await;
    let file = collection.configuration();
    let written = modified(&file);

    for _ in 0..3 {
        collection.reconcile(on(1, 5)).await;
    }
    tokio::time::sleep(Duration::from_millis(300)).await;

    let calls = collection.stand_ins.calls();
    assert!(calls.len() >= 3, "{calls:?}");
    assert!(
        calls.iter().all(|call| asks_whether_active(call)),
        "{calls:?}"
    );
    assert_eq!(modified(&file), written);

    // Off, and neither unit runs.
    collection.take_in(off(2));
    collection
        .until("both units are stopped", |calls| {
            !asked(calls, "stop", PMCD).is_empty() && !asked(calls, "stop", PMLOGGER).is_empty()
        })
        .await;
    set_active(&collection.stand_ins, false);
    tokio::time::sleep(Duration::from_millis(300)).await;
    collection.stand_ins.forget_calls();

    for _ in 0..3 {
        collection.reconcile(off(2)).await;
    }
    tokio::time::sleep(Duration::from_millis(300)).await;

    let calls = collection.stand_ins.calls();
    assert!(calls.len() >= 3, "{calls:?}");
    assert!(
        calls.iter().all(|call| asks_whether_active(call)),
        "{calls:?}"
    );
    assert_eq!(modified(&file), written);
}

impl Agent {
    /// The inventory as the agent would make it now, without the time, and
    /// without asking QM anything of the apps for it.
    fn inventory(&self) -> Value {
        let (apps, os) = (self.apps.borrow().clone(), self.os.borrow().clone());
        let collection = self.collection.borrow().clone();
        let listed: Vec<Listed> = apps.apps.iter().cloned().map(Listed::unobserved).collect();
        inventory::content(
            DID,
            &self.desired(&apps, &os, &collection),
            &self.reading.borrow().clone(),
            os.os_update.as_ref(),
            &listed,
            &[],
            &inventory::pending(&apps, &os),
            &collection.entry,
        )
    }

    /// Waits until the inventory is one that `met` accepts, for at most
    /// [`SOON`], and returns it.
    async fn until(&self, what: &str, met: impl Fn(&Value) -> bool) -> Value {
        let began = Instant::now();
        loop {
            let inventory = self.inventory();
            if met(&inventory) {
                return inventory;
            }
            assert!(
                began.elapsed() < SOON,
                "{what}: not after {SOON:?}; the inventory is {inventory:#}, and QM was told {:?}",
                self.stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
    }
}

/// [`EXTRA`] in a desired state: an independent app with one config file,
/// restarted for a config change, as the revision `1`.
fn extra() -> Value {
    json!({
        "name": EXTRA,
        "class": "independent",
        "image": format!("quay.io/ns/{EXTRA}@{}", digest('a')),
        "config_files": [{"path": CONFIG_PATH, "content": "one\n"}],
        "activation": "restart",
        "min_os_version": null,
        "revision": digest('1'),
        "config_digest": digest('c'),
    })
}

#[tokio::test(flavor = "multi_thread")]
async fn switches_collection_in_the_update_mode_safe_without_touching_an_app_or_holding_a_change() {
    let device = demo_a_device();
    let _state = device.device_state();
    let _host = device.host_agent();
    device.set(&["safe-to-update=false"]);
    let agent = Agent::start(&device);
    agent.take_in(desired(1, "automatic", &[extra()], None));
    agent
        .until("the app runs", |inventory| {
            update(inventory)["state"] == "Updated" && inventory["desired_change"] == 1
        })
        .await;
    // The device's word has reached the agent before anything is switched.
    let began = Instant::now();
    while agent.reading.borrow().signals["values"]["safe-to-update"] != "false" {
        assert!(
            began.elapsed() < SOON,
            "the host agent never told the signal"
        );
        tokio::time::sleep(POLL).await;
    }
    agent.stand_ins.forget_calls();

    agent.take_in(desired(2, "safe", &[extra()], Some((true, 5))));
    until_called(&agent.stand_ins, "collection is switched on", |calls| {
        !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
    })
    .await;
    set_active(&agent.stand_ins, true);
    let unheld = |inventory: &Value| inventory["changes"] == json!([]);
    agent
        .until("the switch on is held by nothing", |inventory| {
            unheld(inventory) && inventory["desired_change"] == 2
        })
        .await;

    agent.take_in(desired(3, "safe", &[extra()], Some((true, 2))));
    until_called(&agent.stand_ins, "collection is switched to 2 s", |calls| {
        !asked(calls, "restart", PMLOGGER).is_empty()
    })
    .await;
    agent
        .until("the switch to 2 s is held by nothing", |inventory| {
            unheld(inventory) && inventory["desired_change"] == 3
        })
        .await;

    agent.take_in(desired(4, "safe", &[extra()], Some((false, 2))));
    until_called(&agent.stand_ins, "collection is switched off", |calls| {
        !asked(calls, "stop", PMCD).is_empty() && !asked(calls, "stop", PMLOGGER).is_empty()
    })
    .await;
    let inventory = agent
        .until("the switch off is held by nothing", |inventory| {
            unheld(inventory) && inventory["desired_change"] == 4
        })
        .await;

    assert_eq!(update(&inventory)["state"], "Updated");
    let calls = agent.stand_ins.calls();
    let of_the_app: Vec<&String> = calls.iter().filter(|call| call.contains(EXTRA)).collect();
    assert!(of_the_app.is_empty(), "{calls:?}");
}

/// Waits until the agent `qm` has logged `name`, for at most [`SOON`], and
/// returns the line.
fn logged(qm: &Program, name: &str) -> Value {
    event(qm, name, SOON)
        .unwrap_or_else(|| panic!("no {name} in {:?}", qm.stderr()))
        .1
}

#[test]
fn the_agent_starts_the_collection_its_kept_desired_state_has_on_when_it_starts() {
    let device = Device::new();
    keep(&device, &answer(4, "automatic", &[], Some((true, 5))));
    let _host = device.host_agent();

    let qm = device.qm_agent();

    let started = logged(&qm, "metrics-started");
    assert_eq!(started["interval_seconds"], 5, "{started}");
    let calls = device.stand_ins().calls();
    assert_eq!(asked(&calls, "start", PMCD).len(), 1, "{calls:?}");
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    let written =
        std::fs::read_to_string(configuration(&device.state_dir())).expect("the configuration");
    assert_logs_every(&written, 5);
}

#[test]
fn the_agent_stops_active_collection_when_it_starts_without_metrics_in_its_kept_desired_state() {
    // A desired state kept from before there were metrics settings, and
    // none at all.
    for kept in [Some(answer(4, "automatic", &[], None)), None] {
        let device = Device::new();
        if let Some(kept) = &kept {
            keep(&device, kept);
        }
        units_keep_their_states(device.stand_ins(), true);
        let _host = device.host_agent();

        let qm = device.qm_agent();

        logged(&qm, "metrics-stopped");
        let calls = device.stand_ins().calls();
        assert_eq!(
            asked(&calls, "stop", PMLOGGER).len(),
            1,
            "{kept:?}: {calls:?}"
        );
        assert_eq!(asked(&calls, "stop", PMCD).len(), 1, "{kept:?}: {calls:?}");
        for unit in [PMCD, PMLOGGER] {
            assert!(
                asked(&calls, "start", unit).is_empty(),
                "{kept:?}: {calls:?}"
            );
        }
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn the_inventory_names_the_collection_inactive_while_off_and_active_at_its_interval_while_the_logger_runs(
) {
    let collection = Collection::start();
    // No host agent answers these inventories: the host's entry is unknown.
    let inactive = json!({"qm": entry("Inactive", None, None), "host": host_entry("Unknown")});
    // Before any desired state nothing records.
    assert_eq!(collection.inventory(0)["metrics"], inactive);

    collection.take_in(off(1));
    let off = collection
        .inventory_until(1, SOON, "the inventory of change 1", |inventory| {
            inventory["desired_change"] == 1
        })
        .await;
    assert_eq!(off["metrics"], inactive, "{off:#}");

    collection.take_in(on(2, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    set_active(&collection.stand_ins, true);
    let on = collection
        .inventory_until(2, SOON, "the inventory of change 2", |inventory| {
            inventory["desired_change"] == 2
        })
        .await;
    // The collection's entry and nothing else: no metric's value.
    assert_eq!(
        on["metrics"],
        json!({"qm": entry("Active", Some(5), None), "host": host_entry("Unknown")}),
        "{on:#}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn names_a_change_only_once_the_collection_tells_of_its_setting_while_a_start_is_open() {
    let collection = Collection::starting(ACTIVE_3_S_AFTER_A_START, |_| {});
    collection.take_in(off(1));
    collection
        .inventory_until(1, SOON, "the inventory of change 1", |inventory| {
            inventory["desired_change"] == 1
        })
        .await;
    // Every report the collection makes from here on, with the change the
    // device took in when it was made.
    let taken = Arc::new(std::sync::atomic::AtomicU64::new(1));
    let seen = Arc::new(std::sync::Mutex::new(Vec::new()));
    let recording = {
        let (taken, seen) = (taken.clone(), seen.clone());
        let mut reports = collection.reports.clone();
        tokio::spawn(async move {
            while reports.changed().await.is_ok() {
                let report = reports.borrow_and_update().clone();
                let change = taken.load(std::sync::atomic::Ordering::SeqCst);
                seen.lock().expect("the reports").push((change, report));
            }
        })
    };

    taken.store(2, std::sync::atomic::Ordering::SeqCst);
    let asked_on = Instant::now();
    collection.take_in(on(2, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    // The start's outcome is open: the inventory names the change before.
    let open = collection.inventory(2);
    assert_eq!(open["desired_change"], 1, "{open:#}");
    assert_eq!(open["metrics"]["qm"], entry("Inactive", None, None));
    let active = collection
        .inventory_until(
            2,
            Duration::from_secs(15),
            "the inventory of change 2",
            |inventory| inventory["desired_change"] == 2,
        )
        .await;
    assert_eq!(active["metrics"]["qm"], entry("Active", Some(5), None));
    assert!(asked_on.elapsed() < Duration::from_secs(15));

    taken.store(3, std::sync::atomic::Ordering::SeqCst);
    collection.take_in(off(3));
    let off = collection
        .inventory_until(3, SOON, "the inventory of change 3", |inventory| {
            inventory["desired_change"] == 3
        })
        .await;
    assert_eq!(off["metrics"]["qm"], entry("Inactive", None, None));
    recording.abort();

    let seen = seen.lock().expect("the reports").clone();
    assert!(!seen.is_empty());
    for (taken, report) in seen {
        let inventory = inventory_of(taken, &report);
        let named = inventory["desired_change"].as_u64().expect("a change");
        let state = inventory["metrics"]["qm"]["state"].clone();
        // The change 2 has metrics on, the changes 1 and 3 off.
        let told = match named {
            2 => ["Active", "Failed"],
            1 | 3 => ["Inactive", "Failed"],
            _ => panic!("an inventory names the change {named}: {inventory:#}"),
        };
        assert!(told.iter().any(|told| state == *told), "{inventory:#}");
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn looks_at_the_logger_every_5_s_after_a_start_until_it_runs() {
    let collection = Collection::starting(ACTIVE_FROM_THE_THIRD_LOOK, |_| {});
    // The collection is off before any desired state: the calls of that
    // switch are none of the looks.
    collection
        .until("the collection is found off", |calls| {
            calls.contains(&format!("systemctl is-active {PMCD}"))
        })
        .await;
    let _ = std::fs::remove_file(collection.dir.path().join("bin/.looks"));
    collection.stand_ins.forget_calls();
    let looks = |calls: &[String]| {
        calls
            .iter()
            .filter(|call| *call == &format!("systemctl is-active {PMLOGGER}"))
            .count()
    };
    let asked_on = Instant::now();
    collection.take_in(on(1, 5));

    // When each look at the logger is made, as far as a look at the record
    // every few milliseconds tells.
    let mut looked = Vec::new();
    loop {
        let calls = collection.stand_ins.calls();
        while looks(&calls) > looked.len() {
            looked.push(Instant::now());
        }
        if collection.inventory(1)["desired_change"] == 1 {
            break;
        }
        assert!(
            asked_on.elapsed() < Duration::from_secs(20),
            "no inventory of change 1 after 20 s; the inventory is {:#}, and QM was told {calls:?}",
            collection.inventory(1)
        );
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(
        collection.inventory(1)["metrics"]["qm"],
        entry("Active", Some(5), None)
    );
    let calls = collection.stand_ins.calls();
    assert_eq!(looks(&calls), 3, "{calls:?}");
    for pair in looked.windows(2) {
        let apart = pair[1] - pair[0];
        assert!(
            apart >= Duration::from_millis(4500) && apart <= Duration::from_millis(6500),
            "looks {apart:?} apart: {calls:?}"
        );
    }
    assert_eq!(asked(&calls, "start", PMCD).len(), 1, "{calls:?}");
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    // Once the logger runs, nobody looks at it again until the next desired
    // state.
    tokio::time::sleep(Duration::from_secs(6)).await;
    let calls = collection.stand_ins.calls();
    assert_eq!(looks(&calls), 3, "{calls:?}");
}

#[tokio::test(flavor = "multi_thread")]
async fn stops_looking_at_the_logger_once_the_start_limit_has_passed() {
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(300);
        config.start_limit = Duration::from_secs(2);
    });
    let looks = || {
        collection
            .stand_ins
            .calls()
            .iter()
            .filter(|call| *call == &format!("systemctl is-active {PMLOGGER}"))
            .count()
    };
    collection.take_in(on(1, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;

    tokio::time::sleep(Duration::from_millis(2800)).await;
    let within_the_limit = looks();
    tokio::time::sleep(Duration::from_millis(1500)).await;

    // The one before the start, and a look every 300 ms for 2 s.
    assert!(within_the_limit >= 4, "{:?}", collection.stand_ins.calls());
    assert_eq!(
        looks(),
        within_the_limit,
        "{:?}",
        collection.stand_ins.calls()
    );
    assert_eq!(
        asked(&collection.stand_ins.calls(), "start", PMLOGGER).len(),
        1
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_a_start_that_never_runs_failed_at_its_limit_however_often_the_same_setting_comes_again(
) {
    let limit = Duration::from_secs(1);
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(200);
        config.start_limit = limit;
    });
    collection
        .stand_ins
        .answer(&format!("systemctl is-active {PMLOGGER}"), 3, "activating");
    let failed = metrics::Entry::failed(START_FAILED);

    // The same setting again every 300 ms, as reconciles that come more
    // often than the start limit.
    let began = Instant::now();
    let mut change = 0;
    let mut failed_at = None;
    while began.elapsed() < limit * 3 {
        change += 1;
        collection.take_in(on(change, 5));
        let sent = Instant::now();
        while sent.elapsed() < Duration::from_millis(300) {
            let report = collection.reports.borrow().clone();
            if failed_at.is_none() && report.entry == failed {
                assert!(report.change >= 1, "{report:?}");
                failed_at = Some(began.elapsed());
            }
            tokio::time::sleep(POLL).await;
        }
    }
    let failed_at = failed_at.unwrap_or_else(|| {
        panic!(
            "never Failed in {:?}; the report is {:?}, and QM was told {:?}",
            limit * 3,
            collection.reports.borrow(),
            collection.stand_ins.calls()
        )
    });
    assert!(
        failed_at < limit + Duration::from_secs(1),
        "Failed {failed_at:?} after the first start"
    );

    // Once no other desired state comes, the inventory names the last one.
    let inventory = collection
        .inventory_until(
            change,
            limit + Duration::from_secs(1),
            &format!("the inventory of change {change}"),
            |inventory| inventory["desired_change"] == change,
        )
        .await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Failed", None, Some(START_FAILED)),
        "{inventory:#}"
    );
}

/// The reasons of a collection that is `Failed`.
const START_FAILED: &str = "metrics-start-failed";
const STOP_FAILED: &str = "metrics-stop-failed";
const UNAVAILABLE: &str = "metrics-unavailable";

/// The ways a start of the collection fails, each with what the log of the
/// failure holds of what went wrong: `systemctl start` exits 1, the logger
/// is `failed` after its start, it is still `activating` when the start
/// limit has passed, and the configuration cannot be written.
const START_FAILS: [(&str, &str); 4] = [
    ("start-exits-1", "Job for pmlogger.service failed"),
    ("logger-failed", "failed"),
    ("logger-activating", "activating"),
    ("directory-is-a-file", "pmlogger.config"),
];

/// The environment variable that has the test of the failed start run one
/// of its ways alone: the agent logs to its process's stderr, so each way
/// runs in a process of its own, the test's own program again, whose
/// stderr the test reads.
const ONE_WAY: &str = "QM_AGENT_METRICS_START_FAILS";

/// The name of the test of the failed start, which its process for one way
/// runs alone.
const START_FAILS_TEST: &str =
    "reports_a_start_that_fails_in_each_of_its_ways_logs_it_and_asks_for_it_again_at_every_reconcile";

#[tokio::test(flavor = "multi_thread")]
async fn reports_a_start_that_fails_in_each_of_its_ways_logs_it_and_asks_for_it_again_at_every_reconcile(
) {
    if let Ok(way) = std::env::var(ONE_WAY) {
        return start_fails(&way).await;
    }
    let runs: Vec<_> = START_FAILS
        .iter()
        .map(|(way, _)| {
            let way = (*way).to_string();
            std::thread::spawn(move || {
                let ran = std::process::Command::new(std::env::current_exe().expect("this test"))
                    .args([START_FAILS_TEST, "--exact", "--nocapture"])
                    .env(ONE_WAY, &way)
                    .output()
                    .expect("the test runs one way");
                (way, ran)
            })
        })
        .collect();
    for run in runs {
        let (way, ran) = run.join().expect("the run of one way");
        let (stdout, stderr) = (
            String::from_utf8_lossy(&ran.stdout),
            String::from_utf8_lossy(&ran.stderr),
        );
        assert!(ran.status.success(), "{way}:\n{stdout}\n{stderr}");
        let printed = START_FAILS
            .iter()
            .find(|(each, _)| *each == way)
            .map(|(_, printed)| *printed)
            .expect("a way");
        let failed: Vec<Value> = stderr
            .lines()
            .filter_map(|line| serde_json::from_str::<Value>(line).ok())
            .filter(|line| line["event"] == "metrics-failed")
            .collect();
        // Once for each of the two desired states whose start failed.
        assert!(failed.len() >= 2, "{way}: {stderr}");
        for line in failed {
            assert_eq!(line["level"], "warn", "{way}: {line}");
            assert_eq!(line["reason"], START_FAILED, "{way}: {line}");
            assert!(
                line["output"]
                    .as_str()
                    .is_some_and(|output| output.contains(printed)),
                "{way}: {line}"
            );
        }
    }
}

/// The test of the failed start for its one way `way`: the entry is
/// `Failed`, the next reconcile asks for the start again, and once it
/// succeeds and the logger runs, the entry is `Active`.
async fn start_fails(way: &str) {
    let collection = Collection::starting("", |config| {
        config.look_interval = Duration::from_millis(200);
        config.start_limit = Duration::from_secs(1);
    });
    let stand_ins = &collection.stand_ins;
    let state_dir = collection.dir.path().join("state");
    match way {
        "start-exits-1" => stand_ins.answer(
            "systemctl start",
            1,
            "Job for pmlogger.service failed because the control process exited with error code.",
        ),
        "logger-failed" => {
            stand_ins.answer(&format!("systemctl is-active {PMLOGGER}"), 3, "failed")
        }
        "logger-activating" => {
            stand_ins.answer(&format!("systemctl is-active {PMLOGGER}"), 3, "activating");
        }
        "directory-is-a-file" => {
            std::fs::create_dir_all(&state_dir).expect("the state directory");
            std::fs::write(state_dir.join("metrics"), "not a directory").expect("a file");
        }
        _ => panic!("no way {way}"),
    }
    // Each start asks for the collector's first.
    let starts = || asked(&stand_ins.calls(), "start", PMCD).len();
    let failed = entry("Failed", None, Some(START_FAILED));

    for change in [1, 2] {
        collection.take_in(on(change, 5));
        let inventory = collection
            .inventory_until(
                change,
                SOON,
                &format!("{way}: the inventory of change {change}"),
                |inventory| inventory["desired_change"] == change,
            )
            .await;
        assert_eq!(inventory["metrics"]["qm"], failed, "{way}: {inventory:#}");
    }
    // The second desired state, a reconcile, asked for the start again.
    let calls = stand_ins.calls();
    if way == "directory-is-a-file" {
        assert_eq!(starts(), 0, "{way}: {calls:?}");
    } else {
        assert_eq!(starts(), 2, "{way}: {calls:?}");
    }

    // The start succeeds, and the logger runs.
    match way {
        "start-exits-1" => stand_ins.answer("systemctl start", 0, ""),
        "directory-is-a-file" => std::fs::remove_file(state_dir.join("metrics")).expect("the file"),
        _ => set_active(stand_ins, false),
    }
    let before = asked(&stand_ins.calls(), "start", PMLOGGER).len();
    collection.take_in(on(3, 5));
    collection
        .until(&format!("{way}: the start is asked for"), |calls| {
            asked(calls, "start", PMLOGGER).len() > before
        })
        .await;
    set_active(stand_ins, true);
    let inventory = collection
        .inventory_until(
            3,
            SOON,
            &format!("{way}: the inventory of change 3"),
            |inventory| inventory["desired_change"] == 3,
        )
        .await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Active", Some(5), None),
        "{way}: {inventory:#}"
    );
}

/// The call that asks QM's systemd whether it has loaded `unit`.
fn load_state(unit: &str) -> String {
    format!("systemctl show --property=LoadState --value {unit}")
}

/// Whether `call` names a unit of Performance Co-Pilot.
fn names_pcp(call: &str) -> bool {
    call.contains(PMCD) || call.contains(PMLOGGER)
}

/// What `bootc status` prints on a device that booted the image of
/// `digest`, with no image staged.
fn booted(digest: &str) -> String {
    let booted = bootc_slot(BOOTED_IMAGE, digest, "3.0");
    let rollback = bootc_slot(ROLLBACK_IMAGE, ROLLBACK_DIGEST, ROLLBACK_VERSION);
    bootc_status(&booted, &Value::Null, &rollback).to_string()
}

impl Agent {
    /// Waits until the host agent has told the booted OS image's digest
    /// `digest`.
    async fn booted(&self, digest: &str) {
        let began = Instant::now();
        while self.reading.borrow().os["booted"]["digest"] != digest {
            assert!(
                began.elapsed() < SOON,
                "the host agent never told the booted digest {digest}: {:#}",
                self.reading.borrow().os
            );
            tokio::time::sleep(POLL).await;
        }
    }

    /// Hands the agent `desired` and waits until the inventory names its
    /// change, and returns it.
    async fn reconcile(&self, desired: DesiredState) -> Value {
        let change = desired.change;
        self.take_in(desired);
        self.until(&format!("the inventory of change {change}"), |inventory| {
            inventory["desired_change"] == change
        })
        .await
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_an_image_without_the_collector_unavailable_and_asks_nothing_of_it_until_another_image_is_booted(
) {
    let device = Device::new();
    let _host = device.host_agent();
    device
        .stand_ins()
        .answer(&load_state(PMLOGGER), 0, "not-found");
    let agent = Agent::start(&device);
    agent.booted(BOOTED_DIGEST).await;

    let inventory = agent.reconcile(on(1, 5)).await;
    let unavailable = entry("Failed", None, Some(UNAVAILABLE));
    assert_eq!(inventory["metrics"]["qm"], unavailable, "{inventory:#}");
    let calls = agent.stand_ins.calls();
    assert!(calls.contains(&load_state(PMLOGGER)), "{calls:?}");
    for unit in [PMCD, PMLOGGER] {
        assert!(asked(&calls, "start", unit).is_empty(), "{calls:?}");
    }
    agent.stand_ins.forget_calls();

    // Three reconciles, and the device's metrics off and on again.
    for change in [2, 3, 4] {
        let inventory = agent.reconcile(on(change, 5)).await;
        assert_eq!(inventory["metrics"]["qm"], unavailable, "{inventory:#}");
    }
    let inventory = agent.reconcile(off(5)).await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Inactive", None, None),
        "{inventory:#}"
    );
    let inventory = agent.reconcile(on(6, 5)).await;
    assert_eq!(inventory["metrics"]["qm"], unavailable, "{inventory:#}");
    let calls = agent.stand_ins.calls();
    let of_pcp: Vec<&String> = calls.iter().filter(|call| names_pcp(call)).collect();
    assert!(of_pcp.is_empty(), "{calls:?}");

    // The host boots another image, which holds the collector.
    device
        .stand_ins()
        .answer(&load_state(PMLOGGER), 0, "loaded");
    device
        .host_stand_ins()
        .answer("bootc status", 0, &booted(&digest('e')));
    until_called(&agent.stand_ins, "the start is asked for", |calls| {
        !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
    })
    .await;
    set_active(&agent.stand_ins, true);
    agent
        .until("the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
}

/// What the host agent tells of a device that booted the OS image of
/// `digest`.
fn booting(digest: &str) -> Reading {
    Reading {
        os: json!({"booted": {"digest": digest}}),
        qm: "Running",
        signals: json!({"state": "Known", "values": {}}),
        metrics: json!({"state": "Inactive"}),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_once_whether_qm_has_the_logger_when_the_booted_image_and_a_desired_state_arrive_together(
) {
    // Whichever of the two the collection takes in first, the image the
    // desired state is switched on is the one the host agent named: QM is
    // asked once whether it has the logger, and not again for a digest
    // that only came later than the desired state.
    for round in 0..8 {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(&dir.path().join("bin"));
        systemctl_runs_first(&stand_ins, "");
        stand_ins.answer(&load_state(PMLOGGER), 0, "not-found");
        // The switch at the start, which finds both units inactive, takes
        // long enough for both to arrive while it runs.
        for unit in [PMCD, PMLOGGER] {
            stand_ins.answer_after(
                &format!("systemctl is-active {unit}"),
                Duration::from_millis(300),
                3,
                "inactive",
            );
        }
        let mut config = metrics::Config::new(&dir.path().join("state"));
        config.systemctl = stand_ins.program("systemctl");
        config.archive_dir = archives_below(dir.path());
        let collector = metrics::Collector::new(config);
        let reports = collector.reports();
        let (wanted, desired) = watch::channel(None);
        let (host, told) = watch::channel(Reading::unreachable());
        let task = tokio::spawn(metrics::run(collector, desired, told));
        until_called(&stand_ins, "the switch at the start", |calls| {
            calls.iter().any(|call| asks_whether_active(call))
        })
        .await;

        host.send_replace(booting(BOOTED_DIGEST));
        wanted.send_replace(Some(on(1, 5)));

        let began = Instant::now();
        while reports.borrow().entry != metrics::Entry::failed(UNAVAILABLE) {
            assert!(
                began.elapsed() < SOON,
                "round {round}: the collection is {:?}; QM was told {:?}",
                reports.borrow(),
                stand_ins.calls()
            );
            tokio::time::sleep(POLL).await;
        }
        // Whatever the collection does after it.
        tokio::time::sleep(Duration::from_millis(1500)).await;
        task.abort();
        let calls = stand_ins.calls();
        let asked = calls
            .iter()
            .filter(|call| **call == load_state(PMLOGGER))
            .count();
        assert_eq!(asked, 1, "round {round}: {calls:?}");
        assert_eq!(
            reports.borrow().entry,
            metrics::Entry::failed(UNAVAILABLE),
            "round {round}"
        );
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_storage_full_for_a_restart_whose_logger_fails_while_too_little_is_free() {
    let collection = Collection::starting("", |config| {
        config.min_free_bytes = u64::MAX / 2;
        config.look_interval = Duration::from_millis(200);
    });
    // The switch at the start, without a desired state, finds nothing
    // running.
    collection
        .until("the switch at the start", |calls| {
            calls.iter().any(|call| asks_whether_active(call))
        })
        .await;
    tokio::time::sleep(Duration::from_millis(300)).await;
    // The logger records at 2 s; the desired state asks for 5 s, which is a
    // restart, and the restarted logger fails.
    let file = collection.configuration();
    std::fs::create_dir_all(file.parent().expect("its directory")).expect("the directory");
    std::fs::write(&file, metrics::configuration(2)).expect("the configuration");
    set_active(&collection.stand_ins, true);
    collection.take_in(on(1, 5));
    collection
        .until("the logger is restarted", |calls| {
            !asked(calls, "restart", PMLOGGER).is_empty()
        })
        .await;
    collection
        .stand_ins
        .answer(&format!("systemctl is-active {PMLOGGER}"), 3, "failed");

    let inventory = collection
        .inventory_until(1, SOON, "the collection failed", |inventory| {
            inventory["metrics"]["qm"]["state"] == "Failed"
        })
        .await;

    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Failed", None, Some("storage-full")),
        "{inventory:#}"
    );
}

#[tokio::test(flavor = "multi_thread")]
async fn takes_a_look_interval_longer_than_the_clock_holds_without_ending() {
    let collection = Collection::starting("", |config| {
        config.archive_look = Duration::from_secs(u64::MAX);
    });

    collection.take_in(on(1, 5));
    collection
        .until("both units are started", |calls| {
            !asked(calls, "start", PMCD).is_empty() && !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    tokio::time::sleep(Duration::from_millis(300)).await;

    assert!(!collection.task.is_finished(), "the collection ended");
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_a_stop_that_fails_and_asks_for_it_again_at_the_next_reconcile() {
    let collection = Collection::starting(UNITS_KEEP_THEIR_STATES, |config| {
        config.look_interval = Duration::from_millis(200);
    });
    collection.take_in(on(1, 5));
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
    let stop_fails = collection.dir.path().join("bin/.stop-fails");
    std::fs::write(&stop_fails, "").expect("the stop fails");
    collection.stand_ins.answer(
        &format!("systemctl stop {PMLOGGER}"),
        1,
        "Failed to stop pmlogger.service: Access denied",
    );
    let stops = || asked(&collection.stand_ins.calls(), "stop", PMLOGGER).len();
    let failed = entry("Failed", None, Some(STOP_FAILED));

    collection.take_in(off(2));
    let inventory = collection
        .inventory_until(2, SOON, "the inventory of change 2", |inventory| {
            inventory["desired_change"] == 2
        })
        .await;
    assert_eq!(inventory["metrics"]["qm"], failed, "{inventory:#}");
    assert_eq!(stops(), 1);

    // The next reconcile stops it again: the stop exits 0, and the logger
    // still runs.
    collection
        .stand_ins
        .answer(&format!("systemctl stop {PMLOGGER}"), 0, "");
    collection.take_in(off(3));
    let inventory = collection
        .inventory_until(3, SOON, "the inventory of change 3", |inventory| {
            inventory["desired_change"] == 3
        })
        .await;
    assert_eq!(inventory["metrics"]["qm"], failed, "{inventory:#}");
    assert_eq!(stops(), 2);

    // And the one after it stops it.
    std::fs::remove_file(&stop_fails).expect("the stop works");
    collection.take_in(off(4));
    let inventory = collection
        .inventory_until(4, SOON, "the inventory of change 4", |inventory| {
            inventory["desired_change"] == 4
        })
        .await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Inactive", None, None),
        "{inventory:#}"
    );
    assert_eq!(stops(), 3);
}

/// The reason of a collection stopped, or not started, because the file
/// system of its archives has too little free.
const STORAGE_FULL: &str = "storage-full";

/// A floor of free space, in megabytes, that no test's file system meets.
const BEYOND_ANY_DISK_MEGABYTES: &str = "1000000000000";

/// The calls of `calls` that stop, kill or restart a unit, whichever.
fn stopping(calls: &[String]) -> Vec<&String> {
    calls
        .iter()
        .filter(|call| {
            let words: Vec<&str> = call.split(' ').collect();
            words.first() == Some(&"systemctl")
                && matches!(words.get(1), Some(&("stop" | "kill" | "restart")))
        })
        .collect()
}

/// A collection that recorded at 5 s while there was room, with an archive
/// of 1000 bytes beside the logger, which the agent, started again on a
/// storage that has filled meanwhile, found recording at that interval,
/// then stopped for want of space: the collection, the archive's base name
/// and its files, and the record from the start again on.
async fn stopped_on_a_full_storage() -> (
    Collection,
    &'static str,
    Vec<(PathBuf, Vec<u8>, SystemTime)>,
) {
    let fast = |config: &mut metrics::Config| {
        config.look_interval = Duration::from_millis(200);
        config.archive_look = Duration::from_secs(1);
    };
    let mut collection = Collection::starting(UNITS_KEEP_THEIR_STATES, fast);
    collection.take_in(on(1, 5));
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
    let archives = collection.archives();
    let base = "20261213.10.00";
    write_archive(&archives, base, 1000);
    let files = files_of(&archives, base);
    collection.stand_ins.forget_calls();

    collection
        .start_again(|config| {
            fast(config);
            config.min_free_bytes = u64::MAX / 2;
        })
        .await;

    // Two looks, the first at the start, and time to spare.
    called_within(
        &collection.stand_ins,
        Duration::from_secs(3),
        "the logger is stopped",
        |calls| !asked(calls, "stop", PMLOGGER).is_empty(),
    )
    .await;
    collection
        .inventory_until(
            1,
            SOON,
            "the collection failed for want of space",
            |inventory| inventory["metrics"]["qm"] == entry("Failed", None, Some(STORAGE_FULL)),
        )
        .await;
    (collection, base, files)
}

#[tokio::test(flavor = "multi_thread")]
async fn stops_the_logger_alone_and_reports_storage_full_when_a_look_finds_too_little_free_while_collection_is_active(
) {
    // What the agent logs of it.
    let device = Device::new();
    keep(&device, &answer(4, "automatic", &[], Some((true, 5))));
    // The logger records at 5 s, as the agent left it before it stopped.
    units_keep_their_states(device.stand_ins(), true);
    let written = configuration(&device.state_dir());
    std::fs::create_dir_all(written.parent().expect("its directory")).expect("the directory");
    std::fs::write(&written, metrics::configuration(5)).expect("the configuration");
    let _host = device.host_agent();
    let qm = qm_agent_looking_every_second_with(
        &device,
        &["--metrics-min-free-megabytes", BEYOND_ANY_DISK_MEGABYTES],
    );
    let failed = logged(&qm, "metrics-failed");
    assert_eq!(failed["level"], "warn", "{failed}");
    assert_eq!(failed["reason"], STORAGE_FULL, "{failed}");
    let calls = device.stand_ins().calls();
    let stop = format!("systemctl stop {PMLOGGER}");
    assert_eq!(stopping(&calls), vec![&stop], "{calls:?}");
    drop(qm);

    // What it makes of the collection, and what it asks of QM's systemd.
    let (collection, base, files) = stopped_on_a_full_storage().await;
    // A look more.
    tokio::time::sleep(Duration::from_millis(1200)).await;
    let calls = collection.stand_ins.calls();
    assert_eq!(stopping(&calls), vec![&stop], "{calls:?}");
    for unit in [PMCD, PMLOGGER] {
        assert!(asked(&calls, "start", unit).is_empty(), "{calls:?}");
    }
    let of_pmcd: Vec<&String> = calls.iter().filter(|call| call.contains(PMCD)).collect();
    assert!(of_pmcd.is_empty(), "{calls:?}");
    assert_eq!(
        collection.inventory(1)["metrics"]["qm"],
        entry("Failed", None, Some(STORAGE_FULL))
    );
    assert_eq!(files_of(&collection.archives(), base), files, "the archive");
}

#[tokio::test(flavor = "multi_thread")]
async fn asks_for_no_start_while_too_little_is_free_and_starts_the_collection_at_the_first_reconcile_that_finds_enough(
) {
    let (mut collection, _, _) = stopped_on_a_full_storage().await;
    let storage_full = entry("Failed", None, Some(STORAGE_FULL));

    // Three reconciles, and still too little free.
    for _ in 0..3 {
        collection.reconcile(on(1, 5)).await;
        tokio::time::sleep(Duration::from_millis(300)).await;
        assert_eq!(collection.inventory(1)["metrics"]["qm"], storage_full);
    }
    let calls = collection.stand_ins.calls();
    for verb in ["start", "restart"] {
        for unit in [PMCD, PMLOGGER] {
            assert!(asked(&calls, verb, unit).is_empty(), "{calls:?}");
        }
    }
    collection.stand_ins.forget_calls();

    // The agent starts again with no floor, which stands for space that was
    // freed, and its first reconcile, of the desired state it holds, starts
    // the collection.
    collection
        .start_again(|config| {
            config.look_interval = Duration::from_millis(200);
            config.archive_look = Duration::from_secs(1);
            config.min_free_bytes = 0;
        })
        .await;
    let calls = collection
        .until("the logger is started", |calls| {
            !asked(calls, "start", PMLOGGER).is_empty()
        })
        .await;
    assert_eq!(asked(&calls, "start", PMLOGGER).len(), 1, "{calls:?}");
    collection
        .inventory_until(1, SOON, "the collection is active", |inventory| {
            inventory["metrics"]["qm"] == entry("Active", Some(5), None)
        })
        .await;
}

#[tokio::test(flavor = "multi_thread")]
async fn reports_storage_full_and_asks_for_no_start_when_the_logger_is_not_active_and_too_little_is_free(
) {
    // The logger's start failed before, or it does not run.
    for printed in ["failed", "inactive"] {
        let collection = Collection::starting("", |config| {
            config.look_interval = Duration::from_millis(200);
            config.min_free_bytes = u64::MAX / 2;
        });
        collection
            .stand_ins
            .answer(&format!("systemctl is-active {PMLOGGER}"), 3, printed);

        collection.take_in(on(1, 5));
        let inventory = collection
            .inventory_until(
                1,
                SOON,
                &format!("{printed}: the inventory of change 1"),
                |inventory| inventory["desired_change"] == 1,
            )
            .await;
        let storage_full = entry("Failed", None, Some(STORAGE_FULL));
        assert_eq!(
            inventory["metrics"]["qm"], storage_full,
            "{printed}: {inventory:#}"
        );
        // And at the next reconcile.
        collection.reconcile(on(1, 5)).await;
        tokio::time::sleep(Duration::from_millis(300)).await;
        assert_eq!(
            collection.inventory(1)["metrics"]["qm"],
            storage_full,
            "{printed}"
        );

        let calls = collection.stand_ins.calls();
        for verb in ["start", "restart"] {
            for unit in [PMCD, PMLOGGER] {
                assert!(asked(&calls, verb, unit).is_empty(), "{printed}: {calls:?}");
            }
        }
    }
}

/// Lines a stand-in for `systemctl` runs before it answers from its table:
/// the start of `pmlogger.service` is recorded and never returns, and the
/// stand-in's process and the one it started write their ids to `.hung`
/// beside it.
const THE_LOGGER_START_HANGS: &str = r#"if [ "$*" = "start --no-block pmlogger.service" ]; then
    dir=$(dirname "$0")
    printf '%s\n' "systemctl $*" >>"$dir/.calls"
    sleep 60 &
    printf '%s %s\n' "$$" "$!" >"$dir/.hung"
    wait
fi
"#;

/// Whether the process `pid` is gone.
fn gone(pid: &str) -> bool {
    !std::process::Command::new("kill")
        .args(["-0", pid])
        .stderr(std::process::Stdio::null())
        .status()
        .expect("kill runs")
        .success()
}

#[tokio::test(flavor = "multi_thread")]
async fn ends_a_call_that_hangs_after_its_limit_reports_the_start_failed_and_brings_the_app_to_its_revision(
) {
    let device = demo_a_device();
    let _state = device.device_state();
    let _host = device.host_agent();
    systemctl_runs_first(device.stand_ins(), THE_LOGGER_START_HANGS);
    let limit = Duration::from_secs(1);
    let agent = Agent::starting(&device, |config| config.call_limit = limit);

    let asked_on = Instant::now();
    agent.take_in(desired(1, "automatic", &[extra()], Some((true, 5))));
    let inventory = agent
        .until("the app runs and the collection failed", |inventory| {
            update(inventory)["state"] == "Updated"
                && inventory["desired_change"] == 1
                && inventory["metrics"]["qm"]["state"] == "Failed"
        })
        .await;
    assert_eq!(
        inventory["metrics"]["qm"],
        entry("Failed", None, Some(START_FAILED)),
        "{inventory:#}"
    );
    assert!(asked_on.elapsed() >= limit);

    // The stand-in that hung, and what it started, are gone.
    let hung = device
        .stand_ins()
        .program("systemctl")
        .with_file_name(".hung");
    let hung = std::fs::read_to_string(&hung).expect("the hung stand-in's ids");
    let began = Instant::now();
    for pid in hung.split_whitespace() {
        while !gone(pid) {
            assert!(
                began.elapsed() < Duration::from_secs(3),
                "the process {pid} still runs"
            );
            tokio::time::sleep(POLL).await;
        }
    }
}

/// Every call of `systemctl` that names a unit of Performance Co-Pilot.
const PCP_CALLS: [&str; 6] = [
    "is-active",
    "show --property=LoadState --value",
    "show --property=InvocationID --value",
    "start --no-block",
    "restart --no-block",
    "stop",
];

/// [`extra`] at the revision `revision` of the image `image`.
fn extra_at(revision: char, image: char) -> Value {
    let mut app = extra();
    app["revision"] = digest(revision).into();
    app["image"] = format!("quay.io/ns/{EXTRA}@{}", digest(image)).into();
    app
}

#[tokio::test(flavor = "multi_thread")]
async fn brings_the_app_and_the_os_image_to_the_desired_state_while_every_call_for_the_collection_fails(
) {
    let device = demo_a_device();
    let _state = device.device_state();
    let _host = device.host_agent();
    for verb in PCP_CALLS {
        for unit in [PMCD, PMLOGGER] {
            device.stand_ins().answer(
                &format!("systemctl {verb} {unit}"),
                1,
                "Failed to connect to bus",
            );
        }
    }
    let agent = Agent::start(&device);
    let with = |change: u64, app: Value, os_image: Option<String>| {
        let mut answer = answer(change, "automatic", &[app], Some((true, 5)));
        answer["os_image"] = os_image.into();
        desired::parse(answer.to_string().as_bytes()).expect("a desired state")
    };
    agent.take_in(with(1, extra(), None));
    agent
        .until("the app runs", |inventory| {
            update(inventory)["state"] == "Updated" && inventory["desired_change"] == 1
        })
        .await;

    // A new revision of the app and a new OS image, with metrics on.
    agent.take_in(with(2, extra_at('2', 'b'), Some(pinned('b'))));
    agent
        .until("the app's new revision runs", |inventory| {
            update(inventory)["state"] == "Updated" && update(inventory)["revision"] == digest('2')
        })
        .await;
    let began = Instant::now();
    while calls(&device, "bootc switch").is_empty() {
        assert!(
            began.elapsed() < SOON,
            "the host agent was never asked to stage the image: {:?}",
            device.host_stand_ins().calls()
        );
        tokio::time::sleep(POLL).await;
    }
    assert_eq!(
        calls(&device, "bootc switch"),
        [format!("bootc switch {}", pinned('b'))]
    );
    let inventory = agent
        .until("the collection failed for change 2", |inventory| {
            agent.collection.borrow().change == 2
                && inventory["metrics"]["qm"]["state"] == "Failed"
                && update(inventory)["state"] == "Updated"
                && update(inventory)["revision"] == digest('2')
        })
        .await;
    // Nothing but the collection's own entry names it.
    let mut rest = inventory.clone();
    rest.as_object_mut().expect("an object").remove("metrics");
    assert!(!rest.to_string().contains("metrics"), "{inventory:#}");
}

/// What the inventory says of the host's metrics in each of its states.
fn host_entry(state: &str) -> Value {
    if state == "Unknown" {
        json!({"state": "Unknown", "reason": "host-agent-unreachable"})
    } else {
        json!({"state": state})
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn the_inventory_names_the_hosts_metrics_as_the_host_agent_answers_beside_the_collection_in_qm(
) {
    // An image built with host metrics, whose logger runs.
    let device = Device::new();
    device.set_host_metrics("on");
    device
        .host_stand_ins()
        .answer("systemctl is-active pmlogger.service", 0, "active");
    let mut host = device.host_agent();
    let agent = Agent::start(&device);
    let qm = entry("Inactive", None, None);

    let active = agent
        .until("the host's metrics are active", |inventory| {
            inventory["metrics"]["host"] == host_entry("Active")
        })
        .await;
    assert_eq!(
        active["metrics"],
        json!({"qm": qm, "host": host_entry("Active")}),
        "{active:#}"
    );

    // The logger stops: the next inventory says so within 5 s.
    device
        .host_stand_ins()
        .answer("systemctl is-active pmlogger.service", 3, "inactive");
    let changed = Instant::now();
    let inactive = agent
        .until("the host's metrics are inactive", |inventory| {
            inventory["metrics"]["host"] == host_entry("Inactive")
        })
        .await;
    assert!(
        changed.elapsed() < Duration::from_secs(5),
        "after {:?}",
        changed.elapsed()
    );
    assert_eq!(
        inactive["metrics"],
        json!({"qm": qm, "host": host_entry("Inactive")}),
        "{inactive:#}"
    );

    // The host agent is silent: nothing of the host is known.
    host.signal(testkit::SIGTERM);
    assert_eq!(host.exit_code(Duration::from_secs(5)), Some(0));
    let silent = agent
        .until("the host's metrics are unknown", |inventory| {
            inventory["metrics"]["host"] == host_entry("Unknown")
        })
        .await;
    assert_eq!(
        silent["metrics"],
        json!({"qm": qm, "host": host_entry("Unknown")}),
        "{silent:#}"
    );

    // A host agent from before answers without the key: the host does not
    // record.
    let old: hostlink::Status =
        serde_json::from_value(json!({"did": DID, "architecture": "aarch64", "qm": "Running"}))
            .expect("a status");
    let inventory = inventory::content(
        DID,
        &inventory::Desired::default(),
        &Reading::answered(&old, None),
        None,
        &[],
        &[],
        &[],
        &metrics::Entry::inactive(),
    );
    assert_eq!(
        inventory["metrics"],
        json!({"qm": qm, "host": host_entry("Inactive")}),
        "{inventory:#}"
    );
}
