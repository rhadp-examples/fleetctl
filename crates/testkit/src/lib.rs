//! What the tests of the device programs share: building another crate's
//! program, starting a program, reading what it writes line by line with the
//! time each line arrived, sending it a signal and waiting for its end, and
//! stand-ins for the programs a device program runs, and the archives of a
//! recording of Performance Co-Pilot in a directory of a test.
//!
//! A test finds the programs of its own crate in `CARGO_BIN_EXE_<name>`;
//! [`program`] builds and finds those of the other crates.

use std::collections::HashSet;
use std::ffi::OsStr;
use std::io::{BufRead, BufReader, Read};
use std::net::TcpListener;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::{Arc, Mutex, OnceLock};
use std::thread;
use std::time::{Duration, Instant, SystemTime};

pub use libc::{SIGHUP, SIGINT, SIGKILL, SIGTERM};

mod archives;
mod device;
mod standins;

pub use archives::{age_archive, as_root, files_of, files_where, pruned_archives, write_archive};
pub use device::{
    bootc_slot, bootc_status, calls, demo_a_device, digest, event, network_sockets, pinned,
    printing, wait_started, Device, BOOTED_DIGEST, BOOTED_IMAGE, BOOTED_VERSION, DID, REPOSITORY,
    ROLLBACK_DIGEST, ROLLBACK_IMAGE, ROLLBACK_VERSION,
};
pub use standins::StandIns;

/// How often a wait looks again.
const POLL: Duration = Duration::from_millis(20);

/// The workspace's root, two directories above this crate.
fn workspace_root() -> PathBuf {
    Path::new(env!("CARGO_MANIFEST_DIR"))
        .join("../..")
        .canonicalize()
        .expect("the workspace root exists")
}

/// When the newest source of the workspace's crates was changed: every
/// `Cargo.toml` and every file under a crate's `src/`.
fn newest_source(root: &Path) -> Option<SystemTime> {
    fn newest_in(dir: &Path, newest: &mut Option<SystemTime>) {
        let Ok(entries) = std::fs::read_dir(dir) else {
            return;
        };
        for entry in entries.flatten() {
            let path = entry.path();
            if path.is_dir() {
                newest_in(&path, newest);
            } else if let Ok(changed) = entry.metadata().and_then(|m| m.modified()) {
                *newest = (*newest).max(Some(changed));
            }
        }
    }
    let mut newest = std::fs::metadata(root.join("Cargo.toml"))
        .and_then(|m| m.modified())
        .ok();
    for krate in std::fs::read_dir(root.join("crates")).ok()?.flatten() {
        if let Ok(changed) =
            std::fs::metadata(krate.path().join("Cargo.toml")).and_then(|m| m.modified())
        {
            newest = newest.max(Some(changed));
        }
        newest_in(&krate.path().join("src"), &mut newest);
    }
    newest
}

/// The path of the program `name` of the workspace crate `krate`, built as
/// the tests' own profile builds it.
///
/// `cargo test --workspace` has built every program before a test runs, and
/// that build is used as it is. Only when the program is missing, or older
/// than a source of the workspace, as after `cargo test -p <one crate>`, is
/// it built here, once per test process. That build runs without the
/// variables cargo sets for the test: with them it would not match the
/// build that started the test, and each would undo the other's work.
///
/// # Panics
///
/// Panics when cargo cannot build the program.
pub fn program(krate: &str, name: &str) -> PathBuf {
    static CHECKED: OnceLock<Mutex<HashSet<String>>> = OnceLock::new();
    let root = workspace_root();
    let binary = std::env::var_os("CARGO_TARGET_DIR")
        .map_or_else(|| root.join("target"), PathBuf::from)
        .join("debug")
        .join(name);
    let mut checked = CHECKED
        .get_or_init(|| Mutex::new(HashSet::new()))
        .lock()
        .unwrap_or_else(std::sync::PoisonError::into_inner);
    if !checked.insert(format!("{krate}/{name}")) {
        return binary;
    }
    let built = std::fs::metadata(&binary).and_then(|m| m.modified()).ok();
    if built.is_some() && built >= newest_source(&root) {
        return binary;
    }
    let cargo = std::env::var_os("CARGO").unwrap_or_else(|| "cargo".into());
    let mut build = Command::new(cargo);
    build
        .args(["build", "--quiet", "-p", krate, "--bin", name])
        .current_dir(&root);
    for (variable, _) in std::env::vars_os() {
        let text = variable.to_string_lossy();
        let cargos =
            text.starts_with("CARGO") && text != "CARGO_HOME" && text != "CARGO_TARGET_DIR";
        let rustcs = text.starts_with("RUSTC") || text == "RUSTFLAGS" || text == "RUSTDOCFLAGS";
        if cargos || rustcs {
            build.env_remove(&variable);
        }
    }
    let status = build.status().expect("cargo runs");
    assert!(
        status.success(),
        "cargo build -p {krate} --bin {name} failed"
    );
    binary
}

/// A port of 127.0.0.1 nothing listens on at the time of the call.
///
/// # Panics
///
/// Panics when no port can be bound.
#[must_use]
pub fn free_port() -> u16 {
    TcpListener::bind("127.0.0.1:0")
        .and_then(|l| l.local_addr())
        .expect("a free port")
        .port()
}

/// One line a program wrote, and how long after the program's start it
/// arrived.
#[derive(Clone, Debug)]
pub struct Line {
    pub at: Duration,
    pub text: String,
}

type Lines = Arc<Mutex<Vec<Line>>>;

fn collect(stream: impl Read + Send + 'static, started: Instant) -> Lines {
    let lines: Lines = Arc::default();
    let sink = Arc::clone(&lines);
    thread::spawn(move || {
        for text in BufReader::new(stream).lines().map_while(Result::ok) {
            let line = Line {
                at: started.elapsed(),
                text,
            };
            sink.lock().expect("lines").push(line);
        }
    });
    lines
}

/// A running program. Dropping it kills the program.
pub struct Program {
    child: Child,
    started: Instant,
    stdout: Lines,
    stderr: Lines,
}

impl Program {
    /// Starts `path` with `args` and the environment variables `envs` added
    /// to the test's own.
    ///
    /// # Panics
    ///
    /// Panics when the program cannot be started.
    pub fn start<I, S>(path: impl AsRef<OsStr>, args: I, envs: &[(&str, &str)]) -> Self
    where
        I: IntoIterator<Item = S>,
        S: AsRef<OsStr>,
    {
        let mut cmd = Command::new(path);
        cmd.args(args)
            .stdin(Stdio::null())
            .stdout(Stdio::piped())
            .stderr(Stdio::piped());
        for (name, value) in envs {
            cmd.env(name, value);
        }
        let mut child = cmd.spawn().expect("the program starts");
        let started = Instant::now();
        let stdout = collect(child.stdout.take().expect("stdout"), started);
        let stderr = collect(child.stderr.take().expect("stderr"), started);
        Program {
            child,
            started,
            stdout,
            stderr,
        }
    }

    /// The program's process id.
    #[must_use]
    pub fn id(&self) -> u32 {
        self.child.id()
    }

    /// How long ago the program was started.
    #[must_use]
    pub fn elapsed(&self) -> Duration {
        self.started.elapsed()
    }

    /// The lines written to stdout so far.
    ///
    /// # Panics
    ///
    /// Panics when the reader thread panicked.
    #[must_use]
    pub fn stdout(&self) -> Vec<Line> {
        self.stdout.lock().expect("lines").clone()
    }

    /// The lines written to stderr so far.
    ///
    /// # Panics
    ///
    /// Panics when the reader thread panicked.
    #[must_use]
    pub fn stderr(&self) -> Vec<Line> {
        self.stderr.lock().expect("lines").clone()
    }

    fn wait_line(lines: &Lines, limit: Duration, want: impl Fn(&str) -> bool) -> Option<Line> {
        let deadline = Instant::now() + limit;
        loop {
            let found = lines
                .lock()
                .expect("lines")
                .iter()
                .find(|l| want(&l.text))
                .cloned();
            if found.is_some() || Instant::now() >= deadline {
                return found;
            }
            thread::sleep(POLL);
        }
    }

    /// The first line of stdout that `want` accepts, waiting at most `limit`
    /// from now for it.
    pub fn wait_stdout(&self, limit: Duration, want: impl Fn(&str) -> bool) -> Option<Line> {
        Self::wait_line(&self.stdout, limit, want)
    }

    /// The first line of stderr that `want` accepts, waiting at most `limit`
    /// from now for it.
    pub fn wait_stderr(&self, limit: Duration, want: impl Fn(&str) -> bool) -> Option<Line> {
        Self::wait_line(&self.stderr, limit, want)
    }

    /// Sends the program a signal.
    ///
    /// # Panics
    ///
    /// Panics when the process id does not fit the system's type.
    pub fn signal(&self, signal: i32) {
        let pid = libc::pid_t::try_from(self.child.id()).expect("a process id");
        // SAFETY: kill takes a process id and a signal number and touches no
        // memory of this process.
        unsafe {
            libc::kill(pid, signal);
        }
    }

    /// The program's exit code, waiting at most `limit` for its end: `None`
    /// when it still runs then, and -1 when a signal ended it.
    ///
    /// # Panics
    ///
    /// Panics when the program's state cannot be read.
    pub fn exit_code(&mut self, limit: Duration) -> Option<i32> {
        let deadline = Instant::now() + limit;
        loop {
            if let Some(status) = self.child.try_wait().expect("the program's state") {
                // Give the reader threads the last lines.
                thread::sleep(POLL);
                return Some(status.code().unwrap_or(-1));
            }
            if Instant::now() >= deadline {
                return None;
            }
            thread::sleep(POLL);
        }
    }

    /// Whether the program still runs.
    pub fn is_running(&mut self) -> bool {
        self.exit_code(Duration::ZERO).is_none()
    }
}

impl Drop for Program {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

/// What a program that ran to its end left.
#[derive(Debug)]
pub struct Finished {
    /// The exit code; -1 when a signal ended the program, and `None` when it
    /// had not ended after the limit and was killed.
    pub code: Option<i32>,
    pub stdout: String,
    pub stderr: String,
    pub took: Duration,
}

/// Runs `path` with `args` and `envs` to its end, for at most `limit`.
pub fn run<I, S>(
    path: impl AsRef<OsStr>,
    args: I,
    envs: &[(&str, &str)],
    limit: Duration,
) -> Finished
where
    I: IntoIterator<Item = S>,
    S: AsRef<OsStr>,
{
    let mut program = Program::start(path, args, envs);
    let code = program.exit_code(limit);
    let took = program.elapsed();
    let join = |lines: Vec<Line>| lines.into_iter().map(|l| l.text + "\n").collect::<String>();
    Finished {
        code,
        stdout: join(program.stdout()),
        stderr: join(program.stderr()),
        took,
    }
}
