//! Stand-ins for the programs a device program runs, `podman` and
//! `systemctl`: a directory to put first on `PATH`, whose programs record
//! each call and answer from a table the test writes.

use std::path::{Path, PathBuf};
use std::time::Duration;

/// The programs a new directory of stand-ins holds.
const PROGRAMS: [&str; 2] = ["podman", "systemctl"];

/// The file of the directory each call is appended to, one line each.
const CALLS: &str = ".calls";

/// The file of the directory that holds the table of answers.
const ANSWERS: &str = ".answers";

/// What every stand-in is: it appends its name and its arguments to the
/// record, and answers with the row of the table whose call is the longest
/// that begins this one, argument by argument. A row is an exit code, a
/// delay in seconds, the call and a line of output, separated by tabs. A
/// call without a row exits 0 and prints nothing.
const SCRIPT: &str = r#"#!/bin/sh
dir=$(dirname "$0")
call="$(basename "$0") $*"
printf '%s\n' "$call" >>"$dir/.calls"
code=0
delay=0
output=
best=0
if [ -f "$dir/.answers" ]; then
    while IFS='	' read -r c d key out; do
        case "$call" in
        "$key" | "$key "*)
            if [ "${#key}" -ge "$best" ]; then
                best=${#key}
                code=$c
                delay=$d
                output=$out
            fi
            ;;
        esac
    done <"$dir/.answers"
fi
[ "$delay" = 0 ] || sleep "$delay"
[ -z "$output" ] || printf '%s\n' "$output"
exit "$code"
"#;

/// The answers a new directory of stand-ins gives: everything succeeds, a
/// unit is active, and no image is in the storage yet.
const DEFAULTS: [(&str, i32, &str); 2] = [
    ("systemctl is-active", 0, "active"),
    ("podman image exists", 1, ""),
];

/// A directory of stand-ins for `podman` and `systemctl`.
#[derive(Clone, Debug)]
pub struct StandIns {
    dir: PathBuf,
}

impl StandIns {
    /// Makes `dir` a directory of stand-ins: `podman` and `systemctl`, an
    /// empty record, and a table in which every call exits 0 and prints
    /// nothing, but `systemctl is-active`, which prints `active`, and
    /// `podman image exists`, which exits 1.
    ///
    /// # Panics
    ///
    /// Panics when the directory or a file in it cannot be written.
    #[must_use]
    pub fn new(dir: &Path) -> StandIns {
        use std::os::unix::fs::PermissionsExt;
        std::fs::create_dir_all(dir).expect("the stand-ins' directory");
        for name in PROGRAMS {
            let path = dir.join(name);
            std::fs::write(&path, SCRIPT).expect("a stand-in");
            std::fs::set_permissions(&path, std::fs::Permissions::from_mode(0o755))
                .expect("a stand-in that can be run");
        }
        std::fs::write(dir.join(CALLS), "").expect("the record");
        let stand_ins = StandIns { dir: dir.into() };
        stand_ins.write_table(&[]);
        for (call, code, output) in DEFAULTS {
            stand_ins.answer(call, code, output);
        }
        stand_ins
    }

    /// The directory, which goes first on a program's `PATH`.
    #[must_use]
    pub fn dir(&self) -> &Path {
        &self.dir
    }

    /// The path of the stand-in for the program `name`.
    #[must_use]
    pub fn program(&self, name: &str) -> PathBuf {
        self.dir.join(name)
    }

    /// A value for `PATH` with the stand-ins first and the test's own `PATH`
    /// after them.
    #[must_use]
    pub fn path_variable(&self) -> String {
        let rest = std::env::var("PATH").unwrap_or_default();
        format!("{}:{rest}", self.dir.display())
    }

    /// Makes every call that begins with `call`, the program's name and its
    /// leading arguments separated by one space each (`podman pull`), exit
    /// with `code` after printing `output` as one line, or nothing when it
    /// is empty. Of two rows that begin a call the longer one answers it.
    ///
    /// # Panics
    ///
    /// Panics when the table cannot be written, and when `call` or `output`
    /// holds a tab or a line feed.
    pub fn answer(&self, call: &str, code: i32, output: &str) {
        self.answer_after(call, Duration::ZERO, code, output);
    }

    /// As [`StandIns::answer`], with the answer coming `delay` after the
    /// call.
    ///
    /// # Panics
    ///
    /// As [`StandIns::answer`].
    pub fn answer_after(&self, call: &str, delay: Duration, code: i32, output: &str) {
        for text in [call, output] {
            assert!(
                !text.contains(['\t', '\n']),
                "{text:?} does not fit a row of the table"
            );
        }
        let mut rows: Vec<String> = self
            .table()
            .into_iter()
            .filter(|row| row.split('\t').nth(2) != Some(call))
            .collect();
        let delay = if delay.is_zero() {
            "0".to_string()
        } else {
            format!("{:.3}", delay.as_secs_f64())
        };
        rows.push(format!("{code}\t{delay}\t{call}\t{output}"));
        self.write_table(&rows);
    }

    /// The rows of the table.
    fn table(&self) -> Vec<String> {
        std::fs::read_to_string(self.dir.join(ANSWERS))
            .expect("the table")
            .lines()
            .map(ToString::to_string)
            .collect()
    }

    /// Replaces the table in one step: a stand-in that reads it meanwhile
    /// reads the old one or the new one.
    fn write_table(&self, rows: &[String]) {
        let new = self.dir.join(".answers.new");
        let text: String = rows.iter().map(|row| format!("{row}\n")).collect();
        std::fs::write(&new, text).expect("the table");
        std::fs::rename(&new, self.dir.join(ANSWERS)).expect("the table in its place");
    }

    /// Every call so far, in order: the program's name and its arguments,
    /// separated by one space each.
    ///
    /// # Panics
    ///
    /// Panics when the record cannot be read.
    #[must_use]
    pub fn calls(&self) -> Vec<String> {
        std::fs::read_to_string(self.dir.join(CALLS))
            .expect("the record")
            .lines()
            .map(ToString::to_string)
            .collect()
    }

    /// Empties the record.
    ///
    /// # Panics
    ///
    /// Panics when the record cannot be written.
    pub fn forget_calls(&self) {
        std::fs::write(self.dir.join(CALLS), "").expect("the record");
    }
}

#[cfg(test)]
mod tests {
    use std::time::Instant;

    use super::*;
    use crate::run;

    fn call(stand_ins: &StandIns, name: &str, args: &[&str]) -> crate::Finished {
        run(stand_ins.program(name), args, &[], Duration::from_secs(5))
    }

    #[test]
    fn a_stand_in_records_its_calls_and_answers_from_the_longest_row_that_begins_the_call() {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(dir.path());

        let active = call(&stand_ins, "systemctl", &["is-active", "a.service"]);
        assert_eq!((active.code, active.stdout.as_str()), (Some(0), "active\n"));
        let restarted = call(&stand_ins, "systemctl", &["restart", "a.service"]);
        assert_eq!((restarted.code, restarted.stdout.as_str()), (Some(0), ""));
        let exists = call(&stand_ins, "podman", &["image", "exists", "i"]);
        assert_eq!(exists.code, Some(1));

        stand_ins.answer("podman pull", 125, "no such image");
        stand_ins.answer("podman pull quay.io/ns/a@sha256:1", 0, "");
        stand_ins.answer("systemctl is-active", 3, "inactive");
        let refused = call(&stand_ins, "podman", &["pull", "quay.io/ns/b@sha256:2"]);
        assert_eq!(
            (refused.code, refused.stdout.as_str()),
            (Some(125), "no such image\n")
        );
        let pulled = call(&stand_ins, "podman", &["pull", "quay.io/ns/a@sha256:1"]);
        assert_eq!((pulled.code, pulled.stdout.as_str()), (Some(0), ""));
        // A row begins a call argument by argument, not letter by letter.
        let longer = call(&stand_ins, "podman", &["pull", "quay.io/ns/a@sha256:12"]);
        assert_eq!(longer.code, Some(125));
        let inactive = call(&stand_ins, "systemctl", &["is-active", "a.service"]);
        assert_eq!(
            (inactive.code, inactive.stdout.as_str()),
            (Some(3), "inactive\n")
        );

        assert_eq!(
            stand_ins.calls(),
            [
                "systemctl is-active a.service",
                "systemctl restart a.service",
                "podman image exists i",
                "podman pull quay.io/ns/b@sha256:2",
                "podman pull quay.io/ns/a@sha256:1",
                "podman pull quay.io/ns/a@sha256:12",
                "systemctl is-active a.service",
            ]
        );
        stand_ins.forget_calls();
        assert!(stand_ins.calls().is_empty());
    }

    #[test]
    fn a_stand_in_answers_after_the_delay_of_its_row_and_is_found_on_the_path() {
        let dir = tempfile::tempdir().expect("a directory");
        let stand_ins = StandIns::new(dir.path());
        stand_ins.answer_after("podman pull", Duration::from_millis(400), 0, "");

        let started = Instant::now();
        let pulled = run(
            "podman",
            ["pull", "i"],
            &[("PATH", &stand_ins.path_variable())],
            Duration::from_secs(5),
        );
        assert_eq!(pulled.code, Some(0));
        assert!(
            started.elapsed() >= Duration::from_millis(400),
            "{:?}",
            started.elapsed()
        );
        assert_eq!(stand_ins.calls(), ["podman pull i"]);
    }
}
