//! `watchdog`, the example workload of the host: a container of the root
//! partition, outside QM, that looks at QM from the outside. Once per
//! interval it reads whether QM's unit has processes, from the host's
//! cgroup tree that its container is given read-only, and writes what it
//! saw to stdout:
//!
//! ```text
//! watchdog <version>: qm.service is running
//! ```
//!
//! It answers a health check, as ticker does, on its own address.
//!
//! ```text
//! watchdog [--config <path>]          run
//! watchdog health [--config <path>]   exit 0 when the watchdog of that config answers
//! ```
//!
//! The version is what `EXAMPLE_VERSION` said when it was built, `dev`
//! without it. Exit code 2 is a mistake in how it was called or configured,
//! 1 a failure, 0 the end on SIGTERM or SIGINT.

mod config;
mod watch;

use std::io::Write;
use std::net::TcpListener;
use std::path::Path;
use std::process::ExitCode;
use std::sync::mpsc;
use std::thread;
use std::time::{Duration, Instant};

use signal_hook::consts::{SIGINT, SIGTERM};
use signal_hook::iterator::Signals;

use config::Config;
use watch::Seen;

/// The version the program was built as.
fn version() -> &'static str {
    option_env!("EXAMPLE_VERSION").unwrap_or("dev")
}

/// What the command line asks for.
#[derive(Debug, PartialEq, Eq)]
struct Call {
    health: bool,
    config: String,
}

/// Reads the command line, without the program's name.
fn parse_args(args: &[String]) -> Result<Call, String> {
    let mut call = Call {
        health: false,
        config: config::DEFAULT_PATH.into(),
    };
    let mut args = args.iter();
    let mut first = true;
    while let Some(arg) = args.next() {
        match arg.as_str() {
            "health" if first => call.health = true,
            "--config" => {
                call.config = args
                    .next()
                    .ok_or("--config needs the path of a config file")?
                    .clone();
            }
            other => return Err(format!("unexpected argument {other:?}")),
        }
        first = false;
    }
    Ok(call)
}

fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let call = match parse_args(&args) {
        Ok(call) => call,
        Err(err) => {
            eprintln!("watchdog: {err}; usage: watchdog [health] [--config <path>]");
            return ExitCode::from(2);
        }
    };
    let config = match config::load(&call.config) {
        Ok(config) => config,
        Err(err) => {
            eprintln!("watchdog: {}: {err}", call.config);
            return ExitCode::from(2);
        }
    };
    let outcome = if call.health {
        ticker::health::check(&config.health_listen)
    } else {
        run(&config)
    };
    match outcome {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            eprintln!("watchdog: {err}");
            ExitCode::from(1)
        }
    }
}

/// What the watchdog writes for what it saw.
fn line(unit: &str, seen: &Seen) -> String {
    let what = match seen {
        Seen::Running => "is running".to_string(),
        Seen::Stopped => "is not running".to_string(),
        Seen::Missing => "has no cgroup: it has not run since boot".to_string(),
        Seen::Unreadable(why) => format!("cannot be read: {why}"),
    };
    format!("watchdog {}: {unit} {what}", version())
}

/// Listens for the health check, then looks at the unit at start and once
/// per interval until SIGTERM or SIGINT.
fn run(config: &Config) -> Result<(), String> {
    let listener = TcpListener::bind(&config.health_listen)
        .map_err(|e| format!("cannot listen on {}: {e}", config.health_listen))?;
    let mut signals =
        Signals::new([SIGTERM, SIGINT]).map_err(|e| format!("cannot wait for signals: {e}"))?;
    let (stop, stopped) = mpsc::channel();
    thread::spawn(move || {
        if signals.forever().next().is_some() {
            let _ = stop.send(());
        }
    });
    thread::spawn(move || ticker::health::serve(&listener, "watchdog"));
    eprintln!(
        "watchdog {}: started, watching {} below {}, health check on {}",
        version(),
        config.unit,
        config.cgroup_root,
        config.health_listen
    );

    let root = Path::new(&config.cgroup_root);
    let mut next = Instant::now();
    loop {
        let seen = watch::look(root, &config.unit);
        let mut out = std::io::stdout().lock();
        // A reader that went away is no reason to stop watching.
        let _ = writeln!(out, "{}", line(&config.unit, &seen));
        let _ = out.flush();
        drop(out);

        next += Duration::from_secs(config.interval_seconds);
        match stopped.recv_timeout(next.saturating_duration_since(Instant::now())) {
            Err(mpsc::RecvTimeoutError::Timeout) => {}
            Ok(()) | Err(mpsc::RecvTimeoutError::Disconnected) => return Ok(()),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn args(list: &[&str]) -> Vec<String> {
        list.iter().map(ToString::to_string).collect()
    }

    #[test]
    fn reads_the_command_line() {
        let run = parse_args(&args(&[])).expect("no argument");
        assert_eq!(run.config, "/etc/watchdog/config.toml");
        assert!(!run.health);

        let health = parse_args(&args(&["health", "--config", "/tmp/c.toml"])).expect("health");
        assert!(health.health);
        assert_eq!(health.config, "/tmp/c.toml");

        for bad in [
            &["--config"][..],
            &["--verbose"],
            &["--config", "c", "health"],
        ] {
            assert!(parse_args(&args(bad)).is_err(), "{bad:?}");
        }
    }

    #[test]
    fn says_what_it_saw_in_one_line() {
        assert_eq!(
            line("qm.service", &Seen::Running),
            "watchdog dev: qm.service is running"
        );
        assert_eq!(
            line("qm.service", &Seen::Stopped),
            "watchdog dev: qm.service is not running"
        );
        assert!(
            line("qm.service", &Seen::Unreadable("x: y".into())).ends_with("cannot be read: x: y")
        );
    }
}
