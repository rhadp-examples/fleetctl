//! What the watchdog looks at: whether a systemd unit of the host has
//! processes, as its cgroup tells.
//!
//! systemd gives every service a cgroup named after the unit, somewhere
//! below the root of the cgroup tree (`system.slice/qm.service`, or below a
//! slice of its own). cgroup v2 writes `populated 1` to the cgroup's
//! `cgroup.events` while any process runs in it or below it. Reading that
//! needs no systemd and no rights beyond reading the tree, which the
//! container is given read-only.

use std::fs;
use std::path::{Path, PathBuf};

/// How deep below the root the unit's cgroup is looked for: slices nest,
/// but not deeply.
const DEPTH: usize = 4;

/// What one look found.
#[derive(Debug, PartialEq, Eq)]
pub enum Seen {
    /// The unit's cgroup has processes.
    Running,
    /// The unit's cgroup exists and has none.
    Stopped,
    /// No cgroup of that name below the root: the unit never ran since
    /// boot, or the tree is not mounted where the config says.
    Missing,
    /// The cgroup's `cgroup.events` could not be read or understood.
    Unreadable(String),
}

/// Looks for the cgroup of `unit` below `root` and reads whether it has
/// processes.
pub fn look(root: &Path, unit: &str) -> Seen {
    let Some(dir) = find(root, unit, DEPTH) else {
        return Seen::Missing;
    };
    let events = dir.join("cgroup.events");
    match fs::read_to_string(&events) {
        Ok(text) => match populated(&text) {
            Some(true) => Seen::Running,
            Some(false) => Seen::Stopped,
            None => Seen::Unreadable(format!("{}: no line populated", events.display())),
        },
        Err(err) => Seen::Unreadable(format!("{}: {err}", events.display())),
    }
}

/// The first directory named `name` at most `depth` levels below `dir`,
/// breadth first, so that the shallowest one wins.
fn find(dir: &Path, name: &str, depth: usize) -> Option<PathBuf> {
    let mut level = vec![dir.to_path_buf()];
    for _ in 0..depth {
        let mut next = Vec::new();
        for dir in &level {
            let Ok(entries) = fs::read_dir(dir) else {
                continue;
            };
            let mut dirs: Vec<PathBuf> = entries
                .flatten()
                .filter(|entry| entry.file_type().is_ok_and(|t| t.is_dir()))
                .map(|entry| entry.path())
                .collect();
            dirs.sort();
            if let Some(found) = dirs
                .iter()
                .find(|d| d.file_name().is_some_and(|n| n == name))
            {
                return Some(found.clone());
            }
            next.extend(dirs);
        }
        level = next;
    }
    None
}

/// The value of the line `populated` of a `cgroup.events`.
fn populated(events: &str) -> Option<bool> {
    events.lines().find_map(
        |line| match line.split_whitespace().collect::<Vec<_>>().as_slice() {
            ["populated", "1"] => Some(true),
            ["populated", "0"] => Some(false),
            _ => None,
        },
    )
}

#[cfg(test)]
mod tests {
    use super::*;

    fn cgroup(root: &Path, path: &str, events: &str) {
        let dir = root.join(path);
        fs::create_dir_all(&dir).expect("the cgroup");
        fs::write(dir.join("cgroup.events"), events).expect("cgroup.events");
    }

    #[test]
    fn finds_the_units_cgroup_below_a_slice_and_reads_whether_it_runs() {
        let root = tempfile::tempdir().expect("a temporary directory");
        cgroup(
            root.path(),
            "system.slice/qm.service",
            "populated 1\nfrozen 0\n",
        );
        assert_eq!(look(root.path(), "qm.service"), Seen::Running);

        cgroup(
            root.path(),
            "system.slice/qm.service",
            "populated 0\nfrozen 0\n",
        );
        assert_eq!(look(root.path(), "qm.service"), Seen::Stopped);
    }

    #[test]
    fn the_shallowest_cgroup_of_that_name_wins() {
        let root = tempfile::tempdir().expect("a temporary directory");
        cgroup(root.path(), "a.slice/b.slice/qm.service", "populated 0\n");
        cgroup(root.path(), "qm.slice/qm.service", "populated 1\n");
        assert_eq!(look(root.path(), "qm.service"), Seen::Running);
    }

    #[test]
    fn tells_a_missing_cgroup_from_one_it_cannot_read() {
        let root = tempfile::tempdir().expect("a temporary directory");
        assert_eq!(look(root.path(), "qm.service"), Seen::Missing);
        assert_eq!(look(&root.path().join("none"), "qm.service"), Seen::Missing);

        cgroup(root.path(), "system.slice/qm.service", "frozen 0\n");
        assert!(matches!(
            look(root.path(), "qm.service"),
            Seen::Unreadable(why) if why.contains("populated")
        ));

        fs::create_dir_all(root.path().join("x.slice/other.service")).expect("a cgroup");
        fs::remove_file(root.path().join("system.slice/qm.service/cgroup.events"))
            .expect("cgroup.events removed");
        assert!(matches!(
            look(root.path(), "qm.service"),
            Seen::Unreadable(_)
        ));
    }

    #[test]
    fn looks_no_deeper_than_its_limit() {
        let root = tempfile::tempdir().expect("a temporary directory");
        cgroup(root.path(), "a/b/c/d/qm.service", "populated 1\n");
        assert_eq!(look(root.path(), "qm.service"), Seen::Missing);
    }
}
