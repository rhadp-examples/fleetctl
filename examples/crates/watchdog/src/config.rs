//! watchdog's configuration file.

use serde::Deserialize;

/// Where the configuration is read from unless `--config` names a file.
pub const DEFAULT_PATH: &str = "/etc/watchdog/config.toml";

/// The shortest and the longest interval between two looks, in seconds.
const INTERVAL: std::ops::RangeInclusive<i64> = 1..=3600;

/// What watchdog reads from its TOML file.
#[derive(Debug, PartialEq, Eq)]
pub struct Config {
    /// The systemd unit watched: QM's.
    pub unit: String,
    /// Where the host's cgroup tree is mounted in the container.
    pub cgroup_root: String,
    /// The time between two looks.
    pub interval_seconds: u64,
    /// The address the health check is answered on.
    pub health_listen: String,
}

/// The file as it is written: every key has a default, and no other key is
/// allowed.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct File {
    #[serde(default = "default_unit")]
    unit: String,
    #[serde(default = "default_cgroup_root")]
    cgroup_root: String,
    #[serde(default = "default_interval")]
    interval_seconds: i64,
    #[serde(default = "default_health_listen")]
    health_listen: String,
}

fn default_unit() -> String {
    "qm.service".into()
}

fn default_cgroup_root() -> String {
    "/run/host-cgroup".into()
}

fn default_interval() -> i64 {
    10
}

fn default_health_listen() -> String {
    "127.0.0.1:8090".into()
}

/// Reads a configuration from the text of a TOML file. The error is one
/// line and names the key at fault where one key is.
pub fn parse(text: &str) -> Result<Config, String> {
    let file: File = toml::from_str(text)
        .map_err(|e| e.message().split_whitespace().collect::<Vec<_>>().join(" "))?;
    if file.unit.is_empty() || file.unit.contains('/') {
        return Err(format!("unit: {:?} is not the name of a unit", file.unit));
    }
    let interval_seconds = u64::try_from(file.interval_seconds)
        .ok()
        .filter(|_| INTERVAL.contains(&file.interval_seconds))
        .ok_or_else(|| {
            format!(
                "interval_seconds: {} is not between {} and {}",
                file.interval_seconds,
                INTERVAL.start(),
                INTERVAL.end()
            )
        })?;
    Ok(Config {
        unit: file.unit,
        cgroup_root: file.cgroup_root,
        interval_seconds,
        health_listen: file.health_listen,
    })
}

/// Reads the configuration file at `path`. The error is one line.
pub fn load(path: &str) -> Result<Config, String> {
    let text = std::fs::read_to_string(path).map_err(|e| e.to_string())?;
    parse(&text)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn an_empty_file_gets_every_default() {
        let config = parse("").expect("an empty config");
        assert_eq!(
            config,
            Config {
                unit: "qm.service".into(),
                cgroup_root: "/run/host-cgroup".into(),
                interval_seconds: 10,
                health_listen: "127.0.0.1:8090".into(),
            }
        );
        assert_eq!(DEFAULT_PATH, "/etc/watchdog/config.toml");
    }

    #[test]
    fn refuses_what_it_cannot_use_and_names_the_key() {
        let cases = [
            ("unit = \"\"", "unit"),
            ("unit = \"a/b.service\"", "unit"),
            ("interval_seconds = 0", "interval_seconds"),
            ("interval_seconds = 3601", "interval_seconds"),
            ("colour = \"red\"", "colour"),
        ];
        for (text, key) in cases {
            let err = parse(text).expect_err(text);
            assert!(err.contains(key), "{text:?}: {err:?} does not name {key}");
        }
    }
}
