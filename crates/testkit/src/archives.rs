//! A recording of Performance Co-Pilot in a directory of a test: writing
//! the files of an archive as the logger begins them, ageing them, reading
//! what is left of them, and the archives a `metrics-pruned` line names.

use std::path::{Path, PathBuf};
use std::time::{Duration, SystemTime};

use serde_json::Value;

/// Writes in `dir` the three files of an archive with the base name `base`
/// as the logger begins them: its metadata and its index, both still
/// empty, and its first volume, of `volume` bytes.
///
/// # Panics
///
/// Panics when the directory or a file cannot be written.
pub fn write_archive(dir: &Path, base: &str, volume: u64) {
    std::fs::create_dir_all(dir).expect("the archive directory");
    for part in ["meta", "index"] {
        std::fs::write(dir.join(format!("{base}.{part}")), "").expect("a file of the archive");
    }
    let file = std::fs::File::create(dir.join(format!("{base}.0"))).expect("the volume");
    file.set_len(volume).expect("the volume's size");
}

/// Has every file of `dir` whose name begins with `base` and a dot been
/// modified `age` ago.
///
/// # Panics
///
/// Panics when the directory cannot be read or a file's time set.
pub fn age_archive(dir: &Path, base: &str, age: Duration) {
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
///
/// # Panics
///
/// Panics when the directory cannot be read.
#[must_use]
pub fn files_of(dir: &Path, base: &str) -> Vec<(PathBuf, Vec<u8>, SystemTime)> {
    let prefix = format!("{base}.");
    files_where(dir, |name| name.starts_with(&prefix))
}

/// The files of `dir` whose names `named` accepts, with their contents and
/// modification times, in the order of their paths; a file deleted while
/// they are read is left out.
///
/// # Panics
///
/// Panics when the directory cannot be read.
#[must_use]
pub fn files_where(
    dir: &Path,
    named: impl Fn(&str) -> bool,
) -> Vec<(PathBuf, Vec<u8>, SystemTime)> {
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
///
/// # Panics
///
/// Panics when the line names no archives.
#[must_use]
pub fn pruned_archives(line: &Value) -> Vec<String> {
    let mut names: Vec<String> = line["archives"]
        .as_array()
        .unwrap_or_else(|| panic!("no archives in {line}"))
        .iter()
        .map(|name| name.as_str().expect("a name").to_string())
        .collect();
    names.sort();
    names
}

/// Whether the tests run as root, for whom no directory's modes keep a
/// file from being deleted or read.
#[must_use]
pub fn as_root() -> bool {
    // SAFETY: geteuid takes nothing and touches no memory.
    unsafe { libc::geteuid() == 0 }
}
