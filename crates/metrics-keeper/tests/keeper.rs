//! How `metrics-keeper` keeps a recording of Performance Co-Pilot within its
//! limits: the built program looks at a directory of the test, with limits
//! the test shortens, and asks a stand-in `systemctl` that records its calls
//! for a new archive.

use std::os::unix::fs::PermissionsExt;
use std::path::{Path, PathBuf};
use std::time::{Duration, Instant, SystemTime};

use serde_json::Value;
use testkit::{event, Program, StandIns, SIGINT, SIGTERM};

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(20);

/// How long the keeper has for the first look, which it makes at its start.
const FIRST_LOOK: Duration = Duration::from_secs(3);

/// The call that tells the logger to end its archive and begin a new one:
/// the signal for it, to the logger's own process alone.
const ROLL: &str = "systemctl kill --kill-whom=main --signal=SIGUSR2 pmlogger.service";

/// A directory of the test with the stand-in `systemctl` and the archive
/// directory the keeper looks at, which does not exist before a test makes
/// it.
struct Host {
    dir: tempfile::TempDir,
    stand_ins: StandIns,
}

impl Host {
    fn new() -> Host {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::of(&dir.path().join("bin"), &["systemctl"]);
        Host { dir, stand_ins }
    }

    /// The directory of the archives.
    fn archives(&self) -> PathBuf {
        self.dir.path().join("archives")
    }

    /// Starts the keeper on the archive directory, looking every second, with
    /// `more` after its arguments.
    fn keeper(&self, more: &[&str]) -> Program {
        let mut args: Vec<String> = vec![
            "--dir".into(),
            self.archives().display().to_string(),
            "--look-seconds".into(),
            "1".into(),
            "--systemctl".into(),
            self.stand_ins.program("systemctl").display().to_string(),
        ];
        args.extend(more.iter().map(ToString::to_string));
        Program::start(env!("CARGO_BIN_EXE_metrics-keeper"), args, &[])
    }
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

/// The lines of the program's stderr that are JSON objects with this event.
fn events(program: &Program, name: &str) -> Vec<Value> {
    program
        .stderr()
        .iter()
        .filter_map(|line| serde_json::from_str::<Value>(&line.text).ok())
        .filter(|line| line["event"] == name)
        .collect()
}

/// The calls of the stand-in that tell the logger to begin a new archive.
fn rolls(stand_ins: &StandIns) -> usize {
    stand_ins
        .calls()
        .iter()
        .filter(|call| *call == ROLL)
        .count()
}

/// Waits at most `limit` until `met` holds, and fails with `what` when it
/// does not.
fn until(limit: Duration, what: &str, met: impl Fn() -> bool) {
    let began = Instant::now();
    while !met() {
        assert!(began.elapsed() < limit, "{what}: not within {limit:?}");
        std::thread::sleep(POLL);
    }
}

/// Whether the tests run as root, for whom no directory's modes keep a
/// file from being deleted or read.
fn as_root() -> bool {
    // SAFETY: geteuid takes nothing and touches no memory.
    unsafe { libc::geteuid() == 0 }
}

/// Sets the modes of `dir`.
fn set_mode(dir: &Path, mode: u32) {
    std::fs::set_permissions(dir, std::fs::Permissions::from_mode(mode)).expect("the mode");
}

#[test]
fn deletes_an_archive_past_the_age_with_all_its_files_and_keeps_a_younger_one_whole() {
    let host = Host::new();
    let archives = host.archives();
    let (young, old) = ("20261213.11.59", "20261213.11.50");
    for (base, age) in [(young, 5), (old, 60)] {
        write_archive(&archives, base, 1000);
        age_archive(&archives, base, Duration::from_secs(age));
    }
    let kept = files_of(&archives, young);
    assert_eq!(kept.len(), 3);

    let keeper = host.keeper(&["--max-age-seconds", "10", "--max-megabytes", "12"]);

    let (_, pruned) = event(&keeper, "metrics-pruned", FIRST_LOOK)
        .unwrap_or_else(|| panic!("no metrics-pruned within 3 s: {:?}", keeper.stderr()));
    assert_eq!(pruned["why"], "age", "{pruned}");
    assert_eq!(pruned["level"], "info", "{pruned}");
    assert_eq!(pruned_archives(&pruned), [old], "{pruned}");
    assert!(files_of(&archives, old).is_empty(), "{old} is left");
    assert_eq!(files_of(&archives, young), kept, "the younger archive");
}

#[test]
fn deletes_the_oldest_archives_down_to_the_limit_less_10_mb() {
    let host = Host::new();
    let archives = host.archives();
    // Five archives of 1 MB, last written one after the other, against a
    // limit of 12 MB: at most 2 MB are left after a look.
    let five: Vec<String> = (0..5).map(|n| format!("20261213.10.0{n}")).collect();
    for (base, age) in five.iter().zip([50, 40, 30, 20, 10]) {
        write_archive(&archives, base, 1_000_000);
        age_archive(&archives, base, Duration::from_secs(age));
    }
    let youngest: Vec<_> = five[3..]
        .iter()
        .map(|base| files_of(&archives, base))
        .collect();

    let keeper = host.keeper(&["--max-age-seconds", "3600", "--max-megabytes", "12"]);

    let (_, pruned) = event(&keeper, "metrics-pruned", FIRST_LOOK)
        .unwrap_or_else(|| panic!("no metrics-pruned within 3 s: {:?}", keeper.stderr()));
    assert_eq!(pruned["why"], "size", "{pruned}");
    assert_eq!(pruned_archives(&pruned), five[..3].to_vec(), "{pruned}");
    for base in &five[..3] {
        assert!(files_of(&archives, base).is_empty(), "{base} is left");
    }
    // A look more leaves the two youngest as they are.
    std::thread::sleep(Duration::from_millis(1500));
    for (base, files) in five[3..].iter().zip(&youngest) {
        assert_eq!(&files_of(&archives, base), files, "{base}");
    }
    assert!(events(&keeper, "metrics-prune-failed").is_empty());
}

#[test]
fn asks_the_logger_once_for_a_new_archive_when_the_one_being_written_passes_5_mb() {
    let host = Host::new();
    let archives = host.archives();
    // An archive written before, past 5 MB, and the one being written.
    write_archive(&archives, "20261213.09.00", 6_000_000);
    age_archive(&archives, "20261213.09.00", Duration::from_secs(60));
    let written = "20261213.10.00";
    write_archive(&archives, written, 4_999_999);

    let keeper = host.keeper(&[]);
    assert!(event(&keeper, "started", FIRST_LOOK).is_some());

    // Three looks and more find the archive being written below 5 MB.
    std::thread::sleep(Duration::from_millis(3500));
    assert_eq!(rolls(&host.stand_ins), 0, "{:?}", host.stand_ins.calls());

    // The logger writes on, past 5 MB.
    std::fs::File::options()
        .write(true)
        .open(archives.join(format!("{written}.0")))
        .and_then(|file| file.set_len(5_000_001))
        .expect("the volume grown");
    until(Duration::from_secs(3), "a new archive is asked for", || {
        rolls(&host.stand_ins) == 1
    });
    let (_, rolled) = event(&keeper, "metrics-rolled", Duration::from_secs(1))
        .unwrap_or_else(|| panic!("no metrics-rolled: {:?}", keeper.stderr()));
    assert_eq!(rolled["archive"], written, "{rolled}");

    // Two looks more find the same archive: it is not asked for again, and
    // nothing else is asked of systemctl.
    std::thread::sleep(Duration::from_millis(2500));
    assert_eq!(host.stand_ins.calls(), [ROLL]);
}

#[test]
fn asks_for_a_new_archive_again_at_the_next_look_when_the_request_failed() {
    let host = Host::new();
    host.stand_ins
        .answer("systemctl kill", 1, "Failed to kill unit pmlogger.service");
    let archives = host.archives();
    let written = "20261213.10.00";
    write_archive(&archives, written, 5_000_001);

    let keeper = host.keeper(&[]);

    until(Duration::from_secs(5), "the request is made twice", || {
        rolls(&host.stand_ins) >= 2
    });
    let (_, failed) = event(&keeper, "metrics-roll-failed", Duration::from_secs(1))
        .unwrap_or_else(|| panic!("no metrics-roll-failed: {:?}", keeper.stderr()));
    assert_eq!(failed["level"], "warn", "{failed}");
    assert_eq!(failed["archive"], written, "{failed}");

    // Once the request succeeds it is not made again.
    host.stand_ins.answer("systemctl kill", 0, "");
    until(Duration::from_secs(3), "the request succeeds", || {
        !events(&keeper, "metrics-rolled").is_empty()
    });
    let asked = rolls(&host.stand_ins);
    std::thread::sleep(Duration::from_millis(2500));
    assert_eq!(
        rolls(&host.stand_ins),
        asked,
        "{:?}",
        host.stand_ins.calls()
    );
}

#[test]
fn deletes_only_the_files_of_archives_directly_in_its_directory_and_follows_no_link() {
    let host = Host::new();
    let archives = host.archives();
    let hour = Duration::from_secs(3600);
    let old = "20261212.10.00";
    write_archive(&archives, old, 1000);
    age_archive(&archives, old, hour);
    // Beside it, as old: a file of no archive, a subdirectory named as a
    // volume with a file of an archive in it, and a link named as a volume
    // to an old file of an archive elsewhere.
    std::fs::write(archives.join("notes.txt"), "a note").expect("a file");
    age_archive(&archives, "notes", hour);
    let below = archives.join("20261212.09.00.0");
    write_archive(&below, "20261212.09.00", 1000);
    age_archive(&below, "20261212.09.00", hour);
    let elsewhere = host.dir.path().join("elsewhere");
    write_archive(&elsewhere, "20261212.07.00", 1000);
    age_archive(&elsewhere, "20261212.07.00", hour);
    let link = archives.join("20261212.07.00.0");
    std::os::unix::fs::symlink(elsewhere.join("20261212.07.00.0"), &link).expect("a link");
    let others = || {
        let mut files = files_where(&below, |_| true);
        files.extend(files_where(&elsewhere, |_| true));
        files.extend(files_of(&archives, "notes"));
        assert_eq!(files.len(), 7, "{files:?}");
        files
    };
    let before = others();

    let _keeper = host.keeper(&["--max-age-seconds", "10"]);

    until(FIRST_LOOK, "the old archive is deleted", || {
        files_of(&archives, old).is_empty()
    });
    // A look more.
    std::thread::sleep(Duration::from_millis(1500));
    assert_eq!(others(), before);
    assert!(below.is_dir());
    match std::fs::symlink_metadata(&link) {
        Ok(meta) => assert!(meta.file_type().is_symlink(), "{meta:?}"),
        Err(err) => assert_eq!(err.kind(), std::io::ErrorKind::NotFound, "{err}"),
    }
}

#[test]
fn logs_a_file_it_cannot_delete_and_deletes_it_at_a_later_look() {
    if as_root() {
        return;
    }
    let host = Host::new();
    let archives = host.archives();
    let old = "20261212.10.00";
    write_archive(&archives, old, 1000);
    age_archive(&archives, old, Duration::from_secs(3600));
    set_mode(&archives, 0o555);

    let mut keeper = host.keeper(&["--max-age-seconds", "10"]);

    let found = event(&keeper, "metrics-prune-failed", FIRST_LOOK);
    set_mode(&archives, 0o755);
    let (_, failed) =
        found.unwrap_or_else(|| panic!("no metrics-prune-failed: {:?}", keeper.stderr()));
    assert_eq!(failed["level"], "warn", "{failed}");
    let file = failed["file"].as_str().expect("the file");
    assert!(
        file.starts_with(&archives.join(old).display().to_string()),
        "{failed}"
    );
    assert!(
        failed["error"]
            .as_str()
            .is_some_and(|error| !error.is_empty()),
        "{failed}"
    );

    until(
        Duration::from_secs(3),
        "the archive is deleted later",
        || files_of(&archives, old).is_empty(),
    );
    assert!(keeper.is_running());
}

#[test]
fn logs_a_directory_that_is_not_there_at_every_look_runs_on_and_prunes_once_it_holds_an_old_archive(
) {
    let host = Host::new();
    let archives = host.archives();

    let mut keeper = host.keeper(&["--max-age-seconds", "10"]);

    until(Duration::from_secs(5), "two looks fail", || {
        events(&keeper, "metrics-look-failed").len() >= 2
    });
    let failed = events(&keeper, "metrics-look-failed");
    for line in &failed {
        assert_eq!(line["level"], "warn", "{line}");
        assert_eq!(line["path"], archives.display().to_string(), "{line}");
        assert!(
            line["error"]
                .as_str()
                .is_some_and(|error| !error.is_empty()),
            "{line}"
        );
    }
    // Once per look: a look a second, for as long as it ran.
    let ran = keeper.elapsed().as_secs_f64();
    assert!(
        failed.len() as f64 <= ran + 1.0,
        "{} failed looks in {ran} s",
        failed.len()
    );
    assert!(keeper.is_running());

    let old = "20261212.10.00";
    write_archive(&archives, old, 1000);
    age_archive(&archives, old, Duration::from_secs(3600));
    until(Duration::from_secs(3), "the old archive is deleted", || {
        files_of(&archives, old).is_empty()
    });
    assert!(keeper.is_running());
}

#[test]
fn logs_a_directory_it_cannot_read_and_runs_on() {
    if as_root() {
        return;
    }
    let host = Host::new();
    let archives = host.archives();
    std::fs::create_dir_all(&archives).expect("the archive directory");
    set_mode(&archives, 0o000);

    let mut keeper = host.keeper(&[]);

    let found = event(&keeper, "metrics-look-failed", FIRST_LOOK);
    let running = keeper.is_running();
    set_mode(&archives, 0o755);
    let (_, failed) =
        found.unwrap_or_else(|| panic!("no metrics-look-failed: {:?}", keeper.stderr()));
    assert_eq!(failed["level"], "warn", "{failed}");
    assert_eq!(failed["path"], archives.display().to_string(), "{failed}");
    assert!(running);
}

#[test]
fn refuses_an_unknown_option_and_a_look_interval_of_zero_with_exit_code_2_and_a_usage_line() {
    let host = Host::new();
    for args in [
        &["--no-such-option"][..],
        &["--look-seconds", "0"],
        &["--look-seconds", "soon"],
        &["--max-megabytes", "-1"],
        &["--max-age-seconds", ""],
        &["--dir"],
    ] {
        let dir = host.archives().display().to_string();
        let mut all = vec!["--dir", dir.as_str()];
        all.extend(args);
        let ran = testkit::run(
            env!("CARGO_BIN_EXE_metrics-keeper"),
            &all,
            &[],
            Duration::from_secs(5),
        );
        assert_eq!(ran.code, Some(2), "{args:?}: {ran:?}");
        assert!(
            ran.stderr.starts_with("metrics-keeper: ")
                && ran.stderr.contains("usage: metrics-keeper"),
            "{args:?}: {ran:?}"
        );
        assert_eq!(ran.stderr.lines().count(), 1, "{args:?}: {ran:?}");
    }
}

#[test]
fn ends_with_exit_code_0_within_5_s_on_sigterm_and_on_sigint() {
    for signal in [SIGTERM, SIGINT] {
        let host = Host::new();
        write_archive(&host.archives(), "20261213.10.00", 1000);
        let mut keeper = host.keeper(&[]);
        assert!(
            event(&keeper, "started", FIRST_LOOK).is_some(),
            "{:?}",
            keeper.stderr()
        );

        keeper.signal(signal);

        assert_eq!(
            keeper.exit_code(Duration::from_secs(5)),
            Some(0),
            "signal {signal}: {:?}",
            keeper.stderr()
        );
    }
}

#[test]
fn ends_on_sigterm_during_a_look_without_leaving_an_archive_deleted_in_part() {
    let host = Host::new();
    let archives = host.archives();
    // 2000 files: twenty old archives of a hundred files each.
    let bases: Vec<String> = (0..20).map(|n| format!("20261212.10.{n:02}")).collect();
    for base in &bases {
        write_archive(&archives, base, 0);
        for volume in 1..98 {
            std::fs::write(archives.join(format!("{base}.{volume}")), "").expect("a volume");
        }
        age_archive(&archives, base, Duration::from_secs(3600));
    }
    let count = || files_where(&archives, |_| true).len();
    assert_eq!(count(), 2000);

    let mut keeper = host.keeper(&["--max-age-seconds", "10"]);
    until(FIRST_LOOK, "the look begins", || count() < 2000);
    keeper.signal(SIGTERM);

    assert_eq!(
        keeper.exit_code(Duration::from_secs(5)),
        Some(0),
        "{:?}",
        keeper.stderr()
    );
    for base in &bases {
        let left = files_of(&archives, base).len();
        assert!(
            left == 0 || left == 100,
            "{base}: {left} of its 100 files are left"
        );
    }
}
