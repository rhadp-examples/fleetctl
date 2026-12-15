//! The look at a recording of Performance Co-Pilot that keeps it within its
//! limits, as the app agent applies it to QM's recording and `metrics-keeper`
//! to the host's: one implementation, so that the limits are the same on
//! both partitions.
//!
//! The logger writes its recording as archives, each a set of files with a
//! common base name (see [`archives`]). A look deletes whole archives, every
//! file of each: first every one last written more than its age limit ago,
//! then, while those left take more than its size limit less [`ROOM_BYTES`]
//! together, the one modified longest ago, so that the archive being
//! written goes last (see [`prune`]). That leaves the logger [`ROOM_BYTES`]
//! to write until the next look without passing the limit. What it deleted
//! is logged as `metrics-pruned`, with the archives' names and why, `age` or
//! `size`; a file it cannot delete as `metrics-prune-failed` at level warn,
//! with the file and the error, and it is tried again at the next look. It
//! deletes nothing but the regular files of archives directly in the
//! directory: no other file, no subdirectory and nothing a link names.
//!
//! A look that finds the archive being written, the one modified last, at
//! [`ROLL_BYTES`] or more has the logger end it and begin a new one beside
//! it (see [`roll_if_due`]): the caller's `systemctl` sends the logger's own
//! process `SIGUSR2`, on which it re-executes itself and opens a new
//! archive. That is asked once for each archive, and again at the next look
//! only when the call failed.

use std::collections::BTreeMap;
use std::fmt;
use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

use serde_json::json;

/// One megabyte, as the limits of the recording count them.
pub const MEGABYTE: u64 = 1_000_000;

/// Where the logger writes its archives, in QM and on the host, unless the
/// config says otherwise.
pub const ARCHIVE_DIR: &str = "/var/log/pcp/pmlogger/fleet";

/// How long between two looks at the archives, unless the config says
/// otherwise.
pub const ARCHIVE_LOOK: Duration = Duration::from_secs(30);

/// The size at which the archive being written is ended and a new one
/// begun.
pub const ROLL_BYTES: u64 = 5 * MEGABYTE;

/// How much the archives may take together, unless the config says
/// otherwise.
pub const MAX_BYTES: u64 = 50 * MEGABYTE;

/// How old an archive may get, unless the config says otherwise.
pub const MAX_AGE: Duration = Duration::from_secs(86_400);

/// How far below the size limit a look that finds the archives above it
/// less this brings them: room for what the logger writes until the next
/// look.
pub const ROOM_BYTES: u64 = 10 * MEGABYTE;

/// The archive logger of Performance Co-Pilot, which records the metrics
/// into files.
const PMLOGGER: &str = "pmlogger.service";

/// The suffixes a file of an archive may carry after it is compressed.
const COMPRESSED: [&str; 6] = [".xz", ".lzma", ".bz2", ".gz", ".z", ".Z"];

/// One archive of the recording: the files with its base name, how much
/// they take together, and when the newest of them was last modified.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Archive {
    pub base: String,
    pub files: Vec<PathBuf>,
    pub bytes: u64,
    pub newest: SystemTime,
}

/// A directory of archives, or a file in it, that cannot be read: its path
/// and why.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Unreadable {
    pub path: PathBuf,
    pub error: String,
}

impl Unreadable {
    fn of(path: &Path, error: &impl fmt::Display) -> Unreadable {
        Unreadable {
            path: path.into(),
            error: error.to_string(),
        }
    }
}

impl fmt::Display for Unreadable {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}: {}", self.path.display(), self.error)
    }
}

/// The base name of the archive a file of the name `name` belongs to: the
/// part before its metadata's `.meta`, its index's `.index` or a volume's
/// number, after any compression suffix is taken off. A name that is none
/// of these, as the logger's own log, is of no archive.
fn base_of(name: &str) -> Option<&str> {
    let name = COMPRESSED
        .iter()
        .find_map(|suffix| name.strip_suffix(suffix))
        .unwrap_or(name);
    let (base, part) = name.rsplit_once('.')?;
    let volume = !part.is_empty() && part.bytes().all(|byte| byte.is_ascii_digit());
    (!base.is_empty() && (volume || part == "meta" || part == "index")).then_some(base)
}

/// The archives in `dir`, the one modified longest ago first: of its
/// regular files directly in it, those [`base_of`] names an archive for.
/// A symbolic link, followed or not, and a subdirectory are of no archive.
/// A directory that does not exist holds none.
///
/// # Errors
///
/// The directory, or a file in it, that cannot be read, and why.
pub fn archives(dir: &Path) -> Result<Vec<Archive>, Unreadable> {
    let entries = match std::fs::read_dir(dir) {
        Ok(entries) => entries,
        Err(err) if err.kind() == std::io::ErrorKind::NotFound => return Ok(Vec::new()),
        Err(err) => return Err(Unreadable::of(dir, &err)),
    };
    let mut found: BTreeMap<String, Archive> = BTreeMap::new();
    for entry in entries {
        let entry = entry.map_err(|err| Unreadable::of(dir, &err))?;
        let path = entry.path();
        let name = entry.file_name();
        let Some(base) = name.to_str().and_then(base_of) else {
            continue;
        };
        let meta = match std::fs::symlink_metadata(&path) {
            Ok(meta) => meta,
            // Deleted since the directory was read.
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => continue,
            Err(err) => return Err(Unreadable::of(&path, &err)),
        };
        if !meta.file_type().is_file() {
            continue;
        }
        let modified = meta.modified().map_err(|err| Unreadable::of(&path, &err))?;
        let archive = found.entry(base.to_string()).or_insert_with(|| Archive {
            base: base.to_string(),
            files: Vec::new(),
            bytes: 0,
            newest: SystemTime::UNIX_EPOCH,
        });
        archive.files.push(path);
        archive.bytes = archive.bytes.saturating_add(meta.len());
        archive.newest = archive.newest.max(modified);
    }
    let mut archives: Vec<Archive> = found.into_values().collect();
    for archive in &mut archives {
        archive.files.sort();
    }
    archives.sort_by(|a, b| a.newest.cmp(&b.newest).then_with(|| a.base.cmp(&b.base)));
    Ok(archives)
}

/// Why archives were deleted, as the event `metrics-pruned` names it.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Why {
    /// They were last written longer ago than the age limit.
    Age,
    /// The archives took more than the size limit less [`ROOM_BYTES`]
    /// together.
    Size,
}

impl Why {
    fn name(self) -> &'static str {
        match self {
            Why::Age => "age",
            Why::Size => "size",
        }
    }
}

/// Deletes the files of `archive`, each of them; a file already gone counts
/// as deleted. Each file that cannot be deleted is logged as
/// `metrics-prune-failed`, with the error, and left for the next look.
/// Returns what is left of the archive: the files that could not be
/// deleted and what they take, none when the archive is gone.
fn delete(archive: Archive) -> Archive {
    let mut files = Vec::new();
    let mut bytes: u64 = 0;
    for file in archive.files {
        match std::fs::remove_file(&file) {
            Ok(()) => {}
            Err(err) if err.kind() == std::io::ErrorKind::NotFound => {}
            Err(err) => {
                logline::log(
                    "warn",
                    "metrics-prune-failed",
                    json!({"file": file.display().to_string(), "error": err.to_string()}),
                );
                // The link itself, never what it names: a file of an
                // archive was a regular file when the directory was read.
                let size = std::fs::symlink_metadata(&file).map_or(0, |meta| meta.len());
                bytes = bytes.saturating_add(size);
                files.push(file);
            }
        }
    }
    Archive {
        files,
        bytes,
        ..archive
    }
}

/// Logs that the archives of the names `deleted` were deleted, for `why`,
/// when any were.
fn pruned(deleted: &[String], why: Why) {
    if !deleted.is_empty() {
        logline::log(
            "info",
            "metrics-pruned",
            json!({"archives": deleted, "why": why.name()}),
        );
    }
}

/// Deletes of `archives`, the one modified longest ago first, as
/// [`archives`] lists them: every archive last written more than `max_age`
/// before `now`, and then, while those left take more than `max_bytes`
/// less [`ROOM_BYTES`] together, the one modified longest ago of them. The
/// archive being written, the one modified last, goes last, and not at all
/// while an older one is kept: the logger writes into it. Returns the
/// archives left, in the same order: those deleted in part with the files
/// left and what they take.
#[must_use]
pub fn prune(
    archives: Vec<Archive>,
    max_age: Duration,
    max_bytes: u64,
    now: SystemTime,
) -> Vec<Archive> {
    prune_until(archives, max_age, max_bytes, now, &|| false)
}

/// As [`prune`], but before each archive it would delete it asks `stop`,
/// and once that says so it deletes no more, and keeps the archives it has
/// not come to: an archive is deleted whole or not begun.
#[must_use]
pub fn prune_until(
    archives: Vec<Archive>,
    max_age: Duration,
    max_bytes: u64,
    now: SystemTime,
    stop: &dyn Fn() -> bool,
) -> Vec<Archive> {
    let mut left = Vec::with_capacity(archives.len());
    let mut deleted = Vec::new();
    for archive in archives {
        let old = now
            .duration_since(archive.newest)
            .is_ok_and(|age| age > max_age);
        if !old || stop() {
            left.push(archive);
            continue;
        }
        let rest = delete(archive);
        if rest.files.is_empty() {
            deleted.push(rest.base);
        } else {
            left.push(rest);
        }
    }
    pruned(&deleted, Why::Age);

    let mark = max_bytes.saturating_sub(ROOM_BYTES);
    let mut total: u64 = left.iter().map(|archive| archive.bytes).sum();
    let last = left.len().saturating_sub(1);
    let mut kept: Vec<Archive> = Vec::with_capacity(left.len());
    let mut deleted = Vec::new();
    for (at, archive) in left.into_iter().enumerate() {
        if total <= mark || (at == last && !kept.is_empty()) || stop() {
            kept.push(archive);
            continue;
        }
        // One that cannot be deleted whole counts with what is left of it,
        // and the next older than the one being written is deleted in its
        // place.
        let before = archive.bytes;
        let rest = delete(archive);
        total = total - before + rest.bytes;
        if rest.files.is_empty() {
            deleted.push(rest.base);
        } else {
            kept.push(rest);
        }
    }
    pruned(&deleted, Why::Size);
    kept
}

/// The arguments of the call that has `systemctl` send the logger's own
/// process, the unit's main one, `SIGUSR2`: the logger ends its archive and
/// re-executes itself, which begins a new one. Without `--kill-whom=main`
/// every process of the unit would get it.
#[must_use]
pub fn roll() -> Vec<String> {
    ["kill", "--kill-whom=main", "--signal=SIGUSR2", PMLOGGER]
        .iter()
        .map(ToString::to_string)
        .collect()
}

/// Has the logger begin a new archive when the one being written, the last
/// of `archives` as [`prune`] leaves them, has reached [`ROLL_BYTES`],
/// unless it was told to for that archive, `rolled`, already: it makes the
/// call [`roll`] names with `ask`, which runs `systemctl` with those
/// arguments and says what went wrong when it did not succeed, or nothing
/// when the call was ended because the caller stops. A request that
/// succeeds is logged as `metrics-rolled`, with the archive and its size;
/// one that fails as `metrics-roll-failed` at level warn, with the archive
/// and what went wrong; one ended by a stop not at all. Returns the archive
/// the logger was last told to end with success: that archive after a
/// request that succeeded, `rolled` otherwise, so that one that failed is
/// asked again at the next look.
pub fn roll_if_due(
    archives: &[Archive],
    rolled: Option<String>,
    ask: impl FnOnce(&[String]) -> Result<(), Option<String>>,
) -> Option<String> {
    let Some(written) = archives.last() else {
        return rolled;
    };
    if written.bytes < ROLL_BYTES || rolled.as_deref() == Some(&written.base) {
        return rolled;
    }
    match ask(&roll()) {
        Ok(()) => {
            logline::log(
                "info",
                "metrics-rolled",
                json!({"archive": written.base, "bytes": written.bytes}),
            );
            Some(written.base.clone())
        }
        Err(None) => rolled,
        Err(Some(output)) => {
            logline::log(
                "warn",
                "metrics-roll-failed",
                json!({"archive": written.base, "output": output}),
            );
            rolled
        }
    }
}

#[cfg(test)]
mod tests {
    use std::os::unix::fs::PermissionsExt;

    use super::*;

    #[test]
    fn names_the_archive_of_its_metadata_index_and_volumes_compressed_or_not_and_of_nothing_else() {
        for (name, base) in [
            ("20261213.10.00.meta", Some("20261213.10.00")),
            ("20261213.10.00.index", Some("20261213.10.00")),
            ("20261213.10.00.0", Some("20261213.10.00")),
            ("20261213.10.00.12", Some("20261213.10.00")),
            ("20261213.10.00-00.0", Some("20261213.10.00-00")),
            ("20261213.10.00.0.xz", Some("20261213.10.00")),
            ("20261213.10.00.meta.xz", Some("20261213.10.00")),
            ("20261213.10.00.1.gz", Some("20261213.10.00")),
            ("20261213.10.00.1.Z", Some("20261213.10.00")),
            ("pmlogger.log", None),
            ("pmlogger.log.prior", None),
            ("Latest", None),
            ("notes.txt", None),
            ("lock", None),
            (".0", None),
            ("20261213.10.00.", None),
            ("20261213.10.00.0a", None),
        ] {
            assert_eq!(base_of(name), base, "{name}");
        }
    }

    /// An archive of the base name `base`, last written at `newest`, of
    /// one file of `bytes` bytes in `dir`.
    fn archive_in(dir: &Path, base: &str, bytes: usize, newest: SystemTime) -> Archive {
        let file = dir.join(format!("{base}.0"));
        std::fs::write(&file, vec![0; bytes]).expect("a volume");
        Archive {
            base: base.into(),
            files: vec![file],
            bytes: bytes as u64,
            newest,
        }
    }

    /// Makes `dir` one whose entries cannot be removed, or can again.
    fn deletable(dir: &Path, can: bool) {
        let mode = if can { 0o755 } else { 0o555 };
        std::fs::set_permissions(dir, std::fs::Permissions::from_mode(mode)).expect("the mode");
    }

    /// Whether the tests run as root, who removes entries of any directory.
    fn root() -> bool {
        // SAFETY: geteuid has no preconditions and cannot fail.
        unsafe { libc::geteuid() == 0 }
    }

    #[test]
    fn keeps_the_archive_being_written_while_an_older_one_cannot_be_deleted() {
        if root() {
            return;
        }
        let dir = tempfile::tempdir().expect("a directory");
        let (stuck, free) = (dir.path().join("stuck"), dir.path().join("free"));
        for each in [&stuck, &free] {
            std::fs::create_dir(each).expect("a directory");
        }
        let now = SystemTime::now();
        let older = archive_in(&stuck, "a", 10, now - Duration::from_secs(60));
        let written = archive_in(&free, "b", 10, now);
        deletable(&stuck, false);

        // A mark of 1 byte: both are over it, and the older cannot go.
        let left = prune(
            vec![older, written],
            Duration::from_secs(3600),
            ROOM_BYTES + 1,
            now,
        );

        deletable(&stuck, true);
        assert!(
            free.join("b.0").exists(),
            "the archive being written is gone"
        );
        let names: Vec<&str> = left.iter().map(|archive| archive.base.as_str()).collect();
        assert_eq!(names, ["a", "b"]);
    }

    #[test]
    fn counts_an_archive_whose_empty_file_cannot_be_deleted_as_left() {
        if root() {
            return;
        }
        let dir = tempfile::tempdir().expect("a directory");
        let now = SystemTime::now();
        let old = archive_in(dir.path(), "a", 0, now - Duration::from_secs(60));
        deletable(dir.path(), false);

        let left = prune(vec![old], Duration::from_secs(10), MAX_BYTES, now);

        deletable(dir.path(), true);
        assert!(dir.path().join("a.0").exists());
        let names: Vec<&str> = left.iter().map(|archive| archive.base.as_str()).collect();
        assert_eq!(names, ["a"], "an archive still there is not left");
    }

    #[test]
    fn deletes_no_archive_once_told_to_stop_and_keeps_those_it_did_not_come_to() {
        let dir = tempfile::tempdir().expect("a directory");
        let now = SystemTime::now();
        let old: Vec<Archive> = ["a", "b", "c"]
            .iter()
            .map(|base| archive_in(dir.path(), base, 10, now - Duration::from_secs(60)))
            .collect();
        let asked = std::cell::Cell::new(0);

        // Told to stop after the first archive.
        let left = prune_until(old, Duration::from_secs(10), MAX_BYTES, now, &|| {
            asked.set(asked.get() + 1);
            asked.get() > 1
        });

        assert!(!dir.path().join("a.0").exists());
        let names: Vec<&str> = left.iter().map(|archive| archive.base.as_str()).collect();
        assert_eq!(names, ["b", "c"]);
        for base in names {
            assert!(dir.path().join(format!("{base}.0")).exists(), "{base}");
        }
    }

    /// An archive of the base name `base`, last written at `newest`, of its
    /// metadata, its index and two volumes of `bytes` bytes each in `dir`.
    fn archive_of_four_in(dir: &Path, base: &str, bytes: usize, newest: SystemTime) -> Archive {
        let files: Vec<PathBuf> = ["meta", "index", "0", "1"]
            .iter()
            .map(|part| dir.join(format!("{base}.{part}")))
            .collect();
        for file in &files {
            std::fs::write(file, vec![0; bytes]).expect("a file of the archive");
        }
        Archive {
            base: base.into(),
            files,
            bytes: 4 * bytes as u64,
            newest,
        }
    }

    #[test]
    fn deletes_the_archive_it_began_whole_once_told_to_stop_and_leaves_every_other_whole() {
        let now = SystemTime::now();
        let hour = Duration::from_secs(3600);
        // Past the age, and past the size with the age far off.
        for (why, max_age, max_bytes) in [
            ("age", Duration::from_secs(10), MAX_BYTES),
            ("size", 2 * hour, ROOM_BYTES),
        ] {
            let dir = tempfile::tempdir().expect("a directory");
            let bases = ["a", "b", "c", "d", "e"];
            let old: Vec<Archive> = bases
                .iter()
                .zip(1u64..)
                .map(|(base, n)| {
                    archive_of_four_in(dir.path(), base, 10, now - hour + Duration::from_secs(n))
                })
                .collect();
            let first: Vec<PathBuf> = old[0].files.clone();
            let asked = std::cell::Cell::new(0);

            // Told to stop once the first archive is gone from the
            // directory, whatever else the look did by then.
            let left = prune_until(old, max_age, max_bytes, now, &|| {
                asked.set(asked.get() + 1);
                first.iter().all(|file| !file.exists())
            });

            for file in &first {
                assert!(!file.exists(), "{why}: {} is left", file.display());
            }
            let names: Vec<&str> = left.iter().map(|archive| archive.base.as_str()).collect();
            assert_eq!(names, bases[1..], "{why}: the archives left");
            for archive in &left {
                assert_eq!(archive.files.len(), 4, "{why}: {archive:?}");
                for file in &archive.files {
                    assert!(file.exists(), "{why}: {} is gone", file.display());
                }
            }
            // Asked again after the first archive: the look stopped there.
            assert!(
                asked.get() > 1,
                "{why}: stop was asked {} times",
                asked.get()
            );
        }
    }

    #[test]
    fn asks_for_a_new_archive_once_for_an_archive_being_written_of_5_mb_and_again_after_a_failure()
    {
        let at = |bytes: u64| Archive {
            base: "w".into(),
            files: Vec::new(),
            bytes,
            newest: SystemTime::now(),
        };
        let mut calls = Vec::new();
        let below = roll_if_due(&[at(ROLL_BYTES - 1)], None, |args| {
            calls.push(args.to_vec());
            Ok(())
        });
        assert_eq!((below, calls.len()), (None, 0));
        let failed = roll_if_due(&[at(ROLL_BYTES)], None, |args| {
            calls.push(args.to_vec());
            Err(Some("refused".into()))
        });
        assert_eq!(failed, None);
        let rolled = roll_if_due(&[at(ROLL_BYTES)], None, |args| {
            calls.push(args.to_vec());
            Ok(())
        });
        assert_eq!(rolled.as_deref(), Some("w"));
        let again = roll_if_due(&[at(ROLL_BYTES + 1)], rolled, |args| {
            calls.push(args.to_vec());
            Ok(())
        });
        assert_eq!(again.as_deref(), Some("w"));
        assert_eq!(calls, [roll(), roll()]);
        assert_eq!(
            roll(),
            [
                "kill",
                "--kill-whom=main",
                "--signal=SIGUSR2",
                "pmlogger.service"
            ]
        );
        assert_eq!(
            roll_if_due(&[], Some("x".into()), |_| Ok(())).as_deref(),
            Some("x")
        );
    }
}
