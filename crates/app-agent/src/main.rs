//! `app-agent`, the OTA agent in QM: the program of the library `app_agent`,
//! which says how it is called and what it does.

use std::process::ExitCode;

use app_agent::{forget_login, parse_args, run, USAGE};
use serde_json::json;
use tokio::signal::unix::{signal, SignalKind};

#[tokio::main]
async fn main() -> ExitCode {
    let args: Vec<String> = std::env::args().skip(1).collect();
    let options = match parse_args(&args) {
        Ok(options) => options,
        Err(err) => {
            eprintln!("app-agent: {err}; {USAGE}");
            return ExitCode::from(2);
        }
    };
    let socket = hostlink::socket_path(options.socket.as_deref());
    let (Ok(mut terminate), Ok(mut interrupt)) = (
        signal(SignalKind::terminate()),
        signal(SignalKind::interrupt()),
    ) else {
        eprintln!("app-agent: cannot wait for signals");
        return ExitCode::from(1);
    };
    hostlink::log("info", "started", json!({"socket": socket}));
    tokio::select! {
        () = run(&socket, &options) => {}
        _ = terminate.recv() => {}
        _ = interrupt.recv() => {}
    }
    // A pull that is cut short here leaves no credential behind.
    forget_login(&options.runtime_dir);
    hostlink::log("info", "stopped", json!({}));
    // The session's own shutdown can take longer than a service manager
    // waits; nothing is left to flush.
    std::process::exit(0);
}
