//! `metrics-keeper`, which keeps the host's recording of Performance
//! Co-Pilot within its limits.
//!
//! ```text
//! metrics-keeper [--dir <path>] [--look-seconds <n>] [--max-megabytes <n>]
//!                [--max-age-seconds <n>] [--systemctl <program>]
//! ```
//!
//! It looks at the archive directory `--dir` (default
//! `/var/log/pcp/pmlogger/fleet`) when it starts and then every
//! `--look-seconds` (default 30, at least 1), with the look the app agent
//! applies to QM's recording (see the library [`metrics_keeper`]): it
//! deletes every archive last written more than `--max-age-seconds` ago
//! (default 86400), then the oldest while the archives take more than
//! `--max-megabytes` (default 50, of 1 000 000 bytes) less 10 MB together,
//! and has the logger begin a new archive once the one being written has
//! reached 5 MB, with `<systemctl> kill --kill-whom=main --signal=SIGUSR2
//! pmlogger.service`. `--systemctl` names the program (default `systemctl`,
//! found on `PATH`). What it does is logged as one JSON object per line on
//! stderr. Nothing is asked of the free space of the file system: on the
//! host the two limits alone bound the recording.
//!
//! A directory that is not there or cannot be read at a look is logged as
//! `metrics-look-failed` at level warn, with the path and the error, and is
//! looked at again at the next interval.
//!
//! On SIGTERM or SIGINT it ends with exit code 0: a look under way finishes
//! the archive it is deleting and deletes no other, and a call of
//! `systemctl` under way is ended with whatever it started, which is not
//! logged as a failed request. Exit code 2 is a mistake in how it was
//! called, 1 a failure.

use std::io::Read;
use std::os::unix::process::CommandExt;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, ExitCode, Stdio};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{mpsc, Arc};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

use metrics_keeper::{
    archives, prune_until, roll_if_due, ARCHIVE_DIR, ARCHIVE_LOOK, MAX_AGE, MAX_BYTES, MEGABYTE,
};
use serde_json::json;
use signal_hook::consts::{SIGINT, SIGTERM};
use signal_hook::iterator::Signals;

const USAGE: &str = "usage: metrics-keeper [--dir <path>] [--look-seconds <n>] \
[--max-megabytes <n>] [--max-age-seconds <n>] [--systemctl <program>]";

/// The program that has the logger begin a new archive unless
/// `--systemctl` names another.
const SYSTEMCTL: &str = "systemctl";

/// How long a call of `systemctl` has before it is ended.
const CALL_LIMIT: Duration = Duration::from_secs(30);

/// How often a call of `systemctl` is looked at while it runs.
const CALL_POLL: Duration = Duration::from_millis(20);

/// What the command line asks for.
#[derive(Debug, PartialEq, Eq)]
struct Options {
    /// The directory of the archives.
    dir: PathBuf,
    /// How long between two looks.
    look: Duration,
    /// How much the archives may take together.
    max_bytes: u64,
    /// How old an archive may get.
    max_age: Duration,
    /// The program the logger is asked for a new archive with.
    systemctl: PathBuf,
}

/// Reads the command line, without the program's name.
fn parse_args(args: &[String]) -> Result<Options, String> {
    let mut options = Options {
        dir: ARCHIVE_DIR.into(),
        look: ARCHIVE_LOOK,
        max_bytes: MAX_BYTES,
        max_age: MAX_AGE,
        systemctl: SYSTEMCTL.into(),
    };
    let mut args = args.iter();
    while let Some(arg) = args.next() {
        let value = |args: &mut std::slice::Iter<'_, String>| {
            args.next()
                .cloned()
                .ok_or_else(|| format!("{arg} needs a value"))
        };
        let number = |args: &mut std::slice::Iter<'_, String>| {
            let text = value(args)?;
            text.parse::<u64>()
                .map_err(|_| format!("{arg} needs a whole number, not {text:?}"))
        };
        match arg.as_str() {
            "--dir" => options.dir = value(&mut args)?.into(),
            "--systemctl" => options.systemctl = value(&mut args)?.into(),
            "--look-seconds" => match number(&mut args)? {
                0 => return Err(format!("{arg} needs at least 1")),
                seconds => options.look = Duration::from_secs(seconds),
            },
            "--max-megabytes" => {
                options.max_bytes = number(&mut args)?.saturating_mul(MEGABYTE);
            }
            "--max-age-seconds" => options.max_age = Duration::from_secs(number(&mut args)?),
            other => return Err(format!("unexpected argument {other:?}")),
        }
    }
    Ok(options)
}

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let options = match parse_args(&args) {
        Ok(options) => options,
        Err(err) => {
            eprintln!("metrics-keeper: {err}; {USAGE}");
            return ExitCode::from(2);
        }
    };
    let mut signals = match Signals::new([SIGTERM, SIGINT]) {
        Ok(signals) => signals,
        Err(err) => {
            eprintln!("metrics-keeper: cannot wait for signals: {err}");
            return ExitCode::from(1);
        }
    };
    let stop = Arc::new(AtomicBool::new(false));
    let (wake, woken) = mpsc::channel();
    let stopping = Arc::clone(&stop);
    thread::spawn(move || {
        for _ in signals.forever() {
            stopping.store(true, Ordering::SeqCst);
            if wake.send(()).is_err() {
                return;
            }
        }
    });
    logline::log(
        "info",
        "started",
        json!({
            "dir": options.dir.display().to_string(),
            "look_seconds": options.look.as_secs(),
            "max_megabytes": options.max_bytes / MEGABYTE,
            "max_age_seconds": options.max_age.as_secs(),
        }),
    );
    let mut rolled = None;
    while !stop.load(Ordering::SeqCst) {
        let began = Instant::now();
        rolled = look(&options, rolled, &stop);
        // A look interval longer than the clock holds is one look.
        let wait = began
            .checked_add(options.look)
            .map(|next| next.saturating_duration_since(Instant::now()));
        // Until the next look, or a signal.
        match wait {
            Some(wait) => drop(woken.recv_timeout(wait)),
            None => drop(woken.recv()),
        }
    }
    logline::log("info", "stopped", json!({}));
    ExitCode::SUCCESS
}

/// One look at the archives of `options.dir`, which deletes those past the
/// limits and has the logger begin a new archive when the one it writes
/// has reached 5 MB, unless it was told to for that archive, `rolled`,
/// already. Returns the archive the logger was last told to end. Once
/// `stop` is set it deletes no other archive and asks nothing more.
fn look(options: &Options, rolled: Option<String>, stop: &AtomicBool) -> Option<String> {
    let dir = &options.dir;
    let listed = match std::fs::metadata(dir) {
        Ok(meta) if meta.is_dir() => {
            archives(dir).map_err(|unreadable| (unreadable.path, unreadable.error))
        }
        Ok(_) => Err((dir.clone(), "not a directory".to_string())),
        Err(err) => Err((dir.clone(), err.to_string())),
    };
    let found = match listed {
        Ok(found) => found,
        Err((path, error)) => {
            logline::log(
                "warn",
                "metrics-look-failed",
                json!({"path": path.display().to_string(), "error": error}),
            );
            return rolled;
        }
    };
    let stopped = || stop.load(Ordering::SeqCst);
    let left = prune_until(
        found,
        options.max_age,
        options.max_bytes,
        SystemTime::now(),
        &stopped,
    );
    if stopped() {
        return rolled;
    }
    roll_if_due(&left, rolled, |args| call(&options.systemctl, args, stop))
}

/// Runs `program` with `args` and says what went wrong when it does not
/// exit 0: what it printed, or that it could not be started, or that it was
/// ended because it had not ended after [`CALL_LIMIT`]; nothing when it was
/// ended because `stop` was set. A program that is ended is killed with
/// whatever it started: it runs in a process group of its own.
fn call(program: &Path, args: &[String], stop: &AtomicBool) -> Result<(), Option<String>> {
    let called = format!("{} {}", program.display(), args.join(" "));
    let mut child = Command::new(program)
        .args(args)
        .stdin(Stdio::null())
        .stdout(Stdio::piped())
        .stderr(Stdio::piped())
        .process_group(0)
        .spawn()
        .map_err(|err| Some(format!("{called}: {err}")))?;
    let outputs = [
        read_aside(child.stdout.take()),
        read_aside(child.stderr.take()),
    ];
    let until = Instant::now() + CALL_LIMIT;
    let status = loop {
        match child.try_wait() {
            Ok(Some(status)) => break status,
            Ok(None) if Instant::now() < until && !stop.load(Ordering::SeqCst) => {
                thread::sleep(CALL_POLL);
            }
            ended => {
                end(&mut child);
                return Err(match ended {
                    Err(err) => Some(format!("{called}: {err}")),
                    Ok(_) if stop.load(Ordering::SeqCst) => None,
                    Ok(_) => Some(format!(
                        "{called}: no answer after {} s",
                        CALL_LIMIT.as_secs()
                    )),
                });
            }
        }
    };
    if status.success() {
        return Ok(());
    }
    // What a program that exited printed, as far as it came within a
    // moment: a process it left behind may hold its output open.
    let printed: String = outputs
        .iter()
        .filter_map(|output| output.recv_timeout(Duration::from_secs(1)).ok())
        .map(|bytes| String::from_utf8_lossy(&bytes).trim().to_string())
        .filter(|text| !text.is_empty())
        .collect::<Vec<_>>()
        .join("; ");
    Err(Some(format!("{called}: {status}: {printed}")))
}

/// Kills a program that has not ended, and its process group with it.
fn end(child: &mut Child) {
    if let Ok(group) = libc::pid_t::try_from(child.id()) {
        // SAFETY: kill takes a process group and a signal number and
        // touches no memory of this process. The child has not been waited
        // for, so the group is still its own.
        unsafe {
            libc::kill(-group, libc::SIGKILL);
        }
    }
    let _ = child.kill();
    let _ = child.wait();
}

/// Reads `stream` to its end on a thread of its own and hands on what it
/// read.
fn read_aside(stream: Option<impl Read + Send + 'static>) -> mpsc::Receiver<Vec<u8>> {
    let (told, read) = mpsc::channel();
    thread::spawn(move || {
        let mut content = Vec::new();
        if let Some(mut stream) = stream {
            let _ = stream.read_to_end(&mut content);
        }
        let _ = told.send(content);
    });
    read
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(of: &[&str]) -> Vec<String> {
        of.iter().map(ToString::to_string).collect()
    }

    #[test]
    fn looks_at_the_hosts_recording_every_30_s_within_50_mb_and_a_day_unless_told_otherwise() {
        assert_eq!(
            parse_args(&[]),
            Ok(Options {
                dir: "/var/log/pcp/pmlogger/fleet".into(),
                look: Duration::from_secs(30),
                max_bytes: 50_000_000,
                max_age: Duration::from_secs(86_400),
                systemctl: "systemctl".into(),
            })
        );
        assert_eq!(
            parse_args(&args(&[
                "--dir",
                "/a",
                "--look-seconds",
                "2",
                "--max-megabytes",
                "12",
                "--max-age-seconds",
                "10",
                "--systemctl",
                "/b",
            ])),
            Ok(Options {
                dir: "/a".into(),
                look: Duration::from_secs(2),
                max_bytes: 12_000_000,
                max_age: Duration::from_secs(10),
                systemctl: "/b".into(),
            })
        );
    }
}
