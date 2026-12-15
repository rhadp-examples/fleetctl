//! `tocker`, ticker's variant: the example workload that a release installs
//! in QM, as an independent app or as a feature on demand. It is ticker's
//! engine with a name, a config file and a health check of its own, so that
//! it runs in QM beside ticker: QM's containers share one network, and two
//! of them cannot listen on one port.

use ticker::Workload;

/// tocker's name and defaults.
const TOCKER: Workload = Workload {
    program: "tocker",
    config_path: "/etc/tocker/config.toml",
    name: "tocker",
    health_listen: "127.0.0.1:8081",
};

fn main() -> std::process::ExitCode {
    ticker::main(&TOCKER)
}
