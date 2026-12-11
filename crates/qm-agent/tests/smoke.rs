//! The three device programs together: an operator sets signals on the
//! host, and the QM agent reads them through the host agent.

mod common;

use std::time::Duration;

use common::{event, network_sockets, Device, DID};
use serde_json::json;
use testkit::SIGTERM;

#[test]
fn the_qm_agent_reads_the_signals_an_operator_set_through_the_host_agent() {
    let device = Device::new();
    let mut state = device.device_state();
    let mut host = device.host_agent();
    device.set(&["safe-to-update=true", "accessory=connected"]);

    let mut qm = device.qm_agent();
    let (status_line, status) = event(&qm, "host-status", Duration::from_secs(5))
        .unwrap_or_else(|| panic!("no host-status in {:?}", qm.stderr()));
    let (signals_line, signals) = event(&qm, "signals", Duration::from_secs(5))
        .unwrap_or_else(|| panic!("no signals in {:?}", qm.stderr()));
    assert!(
        status_line.at <= Duration::from_secs(5),
        "{:?}",
        status_line.at
    );
    assert!(
        signals_line.at <= Duration::from_secs(5),
        "{:?}",
        signals_line.at
    );

    assert_eq!(status["did"], DID);
    let architecture = if cfg!(target_arch = "aarch64") {
        "aarch64"
    } else {
        "x86_64"
    };
    assert_eq!(status["architecture"], architecture);
    assert_eq!(
        signals["signals"],
        json!({"accessory": "connected", "safe-to-update": "true"})
    );

    if let Some(sockets) = network_sockets(qm.id()) {
        assert_eq!(sockets, "", "the QM agent holds network sockets");
    }

    for (name, program) in [
        ("qm-agent", &mut qm),
        ("host-agent", &mut host),
        ("device-state", &mut state),
    ] {
        program.signal(SIGTERM);
        assert_eq!(program.exit_code(Duration::from_secs(2)), Some(0), "{name}");
    }
}
