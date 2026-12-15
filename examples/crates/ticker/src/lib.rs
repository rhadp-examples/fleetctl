//! The engine of the example workloads `ticker` and `tocker`: it reads a
//! TOML config at start, says on stderr which version started and where its
//! health check listens, writes `<name>: <message>` to stdout at the
//! configured interval, and answers a health check. A [`Workload`] gives
//! each program its name, its config file and its defaults.
//!
//! On SIGHUP it reads its config again and goes on, from its next line,
//! with the new name, message and interval. The health check stays at the
//! address it has, and answers with the name the workload started with. A config
//! it cannot use changes nothing: it says so in one line on stderr and goes
//! on with the one it has.
//!
//! ```text
//! <program> [--config <path>]          run
//! <program> health [--config <path>]   exit 0 when the workload of that config answers
//! ```
//!
//! The version is what `EXAMPLE_VERSION` said when the program was built,
//! `dev` without it: the examples' Containerfile sets it to the image's
//! version.
//!
//! Exit code 2 is a mistake in how the program was called or configured, 1
//! a failure, 0 the end on SIGTERM or SIGINT.

pub mod config;
pub mod health;

use std::io::Write;
use std::net::TcpListener;
use std::process::ExitCode;
use std::sync::mpsc;
use std::thread;
use std::time::{Duration, Instant};

use signal_hook::consts::{SIGHUP, SIGINT, SIGTERM};
use signal_hook::iterator::Signals;

use config::Config;

/// One program of this engine: what it is called and what it does unless
/// its config says otherwise.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Workload {
    /// The program's name, in its errors.
    pub program: &'static str,
    /// Where the config is read from unless `--config` names a file.
    pub config_path: &'static str,
    /// What every line starts with unless the config names another.
    pub name: &'static str,
    /// Where the health check listens unless the config names another
    /// address.
    pub health_listen: &'static str,
}

/// ticker: the workload QM runs from the OS image.
pub const TICKER: Workload = Workload {
    program: "ticker",
    config_path: "/etc/ticker/config.toml",
    name: "ticker",
    health_listen: "127.0.0.1:8080",
};

/// The version the program was built as.
#[must_use]
pub fn version() -> &'static str {
    option_env!("EXAMPLE_VERSION").unwrap_or("dev")
}

/// What the command line asks for.
#[derive(Debug, PartialEq, Eq)]
struct Call {
    health: bool,
    config: String,
}

/// Reads the command line, without the program's name.
fn parse_args(workload: &Workload, args: &[String]) -> Result<Call, String> {
    let mut call = Call {
        health: false,
        config: workload.config_path.into(),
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

/// Runs `workload` as its command line asks.
#[must_use]
pub fn main(workload: &Workload) -> ExitCode {
    let program = workload.program;
    let args: Vec<String> = std::env::args().skip(1).collect();
    let call = match parse_args(workload, &args) {
        Ok(call) => call,
        Err(err) => {
            eprintln!("{program}: {err}; usage: {program} [health] [--config <path>]");
            return ExitCode::from(2);
        }
    };
    let config = match config::load(workload, &call.config) {
        Ok(config) => config,
        Err(err) => {
            eprintln!("{program}: {}: {err}", call.config);
            return ExitCode::from(2);
        }
    };
    let outcome = if call.health {
        health::check(&config.health_listen)
    } else {
        run(workload, config, &call.config)
    };
    match outcome {
        Ok(()) => ExitCode::SUCCESS,
        Err(err) => {
            eprintln!("{program}: {err}");
            ExitCode::from(1)
        }
    }
}

/// What a signal asks of the running workload.
enum Asked {
    /// To end.
    Stop,
    /// To read its config again.
    Reload,
}

/// Listens for the health check, says which version started, then writes the
/// line at start and once per interval until SIGTERM or SIGINT. On SIGHUP it
/// reads the config at `path` again and goes on with it, or with the one it
/// has when that one cannot be used.
fn run(workload: &Workload, mut config: Config, path: &str) -> Result<(), String> {
    let program = workload.program;
    let listener = TcpListener::bind(&config.health_listen)
        .map_err(|e| format!("cannot listen on {}: {e}", config.health_listen))?;
    eprintln!(
        "{program} {}: started, health check on {}",
        version(),
        config.health_listen
    );
    let mut signals = Signals::new([SIGTERM, SIGINT, SIGHUP])
        .map_err(|e| format!("cannot wait for signals: {e}"))?;
    let (ask, asked) = mpsc::channel();
    thread::spawn(move || {
        for signal in signals.forever() {
            let what = if signal == SIGHUP {
                Asked::Reload
            } else {
                Asked::Stop
            };
            if ask.send(what).is_err() {
                return;
            }
        }
    });
    let name = config.name.clone();
    thread::spawn(move || health::serve(&listener, &name));

    let mut next = Instant::now();
    loop {
        let mut out = std::io::stdout().lock();
        // A reader that went away is no reason to stop being a workload.
        let _ = writeln!(out, "{}: {}", config.name, config.message);
        let _ = out.flush();
        drop(out);

        next += Duration::from_secs(config.interval_seconds);
        // Until the next line is due: a new config changes what it says and
        // when the one after it comes, not when it comes itself.
        loop {
            let wait = next.saturating_duration_since(Instant::now());
            match asked.recv_timeout(wait) {
                Err(mpsc::RecvTimeoutError::Timeout) => break,
                Ok(Asked::Reload) => match config::load(workload, path) {
                    Ok(read) => {
                        config = Config {
                            // Where the health check listens since the start.
                            health_listen: config.health_listen,
                            ..read
                        };
                    }
                    Err(err) => eprintln!("{program}: {path}: {err}"),
                },
                // A signal to end, or the signal thread is gone: either
                // way, the end.
                Ok(Asked::Stop) | Err(mpsc::RecvTimeoutError::Disconnected) => return Ok(()),
            }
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
        let run = parse_args(&TICKER, &args(&[])).expect("no argument");
        assert_eq!(run.config, "/etc/ticker/config.toml");
        assert!(!run.health);

        let health =
            parse_args(&TICKER, &args(&["health", "--config", "/tmp/c.toml"])).expect("health");
        assert!(health.health);
        assert_eq!(health.config, "/tmp/c.toml");

        for bad in [
            &["--config"][..],
            &["--verbose"],
            &["--config", "c", "health"],
        ] {
            assert!(parse_args(&TICKER, &args(bad)).is_err(), "{bad:?}");
        }
    }
}
