//! How each side of the link opens its Zenoh session: over the one Unix
//! socket and nothing else. Neither side scouts, by multicast or by gossip,
//! so no session finds a peer the configuration does not name.

use std::path::Path;

use serde_json::json;
use up_rust::{UCode, UStatus};
use zenoh::Config;

/// The Zenoh endpoint of a Unix socket.
fn endpoint(socket: &Path) -> String {
    format!("unixsock-stream/{}", socket.display())
}

/// A configuration with exactly these settings on top of Zenoh's defaults.
fn configure(settings: &[(&str, serde_json::Value)]) -> Result<Config, UStatus> {
    let mut config = Config::default();
    for (key, value) in settings {
        config.insert_json5(key, &value.to_string()).map_err(|e| {
            UStatus::fail_with_code(UCode::INTERNAL, format!("zenoh does not take {key}: {e}"))
        })?;
    }
    Ok(config)
}

/// The configuration of the host agent's session: it listens on `socket`,
/// on no network address, and connects to nothing.
///
/// # Errors
///
/// When Zenoh does not take a setting.
pub fn listening(socket: &Path) -> Result<Config, UStatus> {
    configure(&[
        ("mode", json!("peer")),
        ("listen/endpoints", json!([endpoint(socket)])),
        ("connect/endpoints", json!([])),
        ("scouting/multicast/enabled", json!(false)),
        ("scouting/gossip/enabled", json!(false)),
    ])
}

/// The configuration of the app agent's session: it connects to `socket`,
/// to nothing else, and listens on nothing.
///
/// # Errors
///
/// When Zenoh does not take a setting.
pub fn connecting(socket: &Path) -> Result<Config, UStatus> {
    configure(&[
        ("mode", json!("client")),
        ("connect/endpoints", json!([endpoint(socket)])),
        ("listen/endpoints", json!([])),
        ("scouting/multicast/enabled", json!(false)),
        ("scouting/gossip/enabled", json!(false)),
    ])
}

#[cfg(test)]
mod tests {
    use super::*;

    const SOCKET: &str = "/tmp/x/hostlink.sock";
    const ENDPOINT: &str = "unixsock-stream//tmp/x/hostlink.sock";

    fn setting(config: &Config, key: &str) -> serde_json::Value {
        let json = config
            .get_json(key)
            .unwrap_or_else(|e| panic!("{key}: {e}"));
        serde_json::from_str(&json).unwrap_or_else(|e| panic!("{key}: {json}: {e}"))
    }

    /// The endpoints of one side, whatever the mode they are listed under.
    fn endpoints(config: &Config, key: &str) -> Vec<String> {
        fn collect(value: &serde_json::Value, into: &mut Vec<String>) {
            match value {
                serde_json::Value::String(s) => into.push(s.clone()),
                serde_json::Value::Array(list) => list.iter().for_each(|v| collect(v, into)),
                serde_json::Value::Object(map) => map.values().for_each(|v| collect(v, into)),
                _ => {}
            }
        }
        let mut found = Vec::new();
        collect(&setting(config, key), &mut found);
        found.sort();
        found.dedup();
        found
    }

    #[test]
    fn the_host_agent_listens_on_the_socket_and_on_nothing_else() {
        let config = listening(Path::new(SOCKET)).expect("a configuration");
        assert_eq!(endpoints(&config, "listen/endpoints"), [ENDPOINT]);
        assert!(endpoints(&config, "connect/endpoints").is_empty());
        assert_eq!(setting(&config, "scouting/multicast/enabled"), false);
        assert_eq!(setting(&config, "scouting/gossip/enabled"), false);
    }

    #[test]
    fn the_app_agent_connects_to_the_socket_and_to_nothing_else() {
        let config = connecting(Path::new(SOCKET)).expect("a configuration");
        assert_eq!(endpoints(&config, "connect/endpoints"), [ENDPOINT]);
        assert!(endpoints(&config, "listen/endpoints").is_empty());
        assert_eq!(setting(&config, "scouting/multicast/enabled"), false);
        assert_eq!(setting(&config, "scouting/gossip/enabled"), false);
    }
}
