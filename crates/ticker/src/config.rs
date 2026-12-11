//! ticker's configuration file.

use serde::Deserialize;

/// Where the configuration is read from unless `--config` names a file.
pub const DEFAULT_PATH: &str = "/etc/ticker/config.toml";

/// The shortest and the longest interval between two lines, in seconds.
const INTERVAL: std::ops::RangeInclusive<i64> = 1..=3600;

/// What ticker reads from its TOML file.
#[derive(Debug, PartialEq, Eq)]
pub struct Config {
    /// What every line starts with.
    pub name: String,
    /// What every line says.
    pub message: String,
    /// The time between two lines.
    pub interval_seconds: u64,
    /// The address the health check is answered on.
    pub health_listen: String,
}

/// The file as it is written: every key but `message` has a default, and no
/// other key is allowed.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct File {
    #[serde(default = "default_name")]
    name: String,
    message: String,
    #[serde(default = "default_interval")]
    interval_seconds: i64,
    #[serde(default = "default_health_listen")]
    health_listen: String,
}

fn default_name() -> String {
    "ticker".into()
}

fn default_interval() -> i64 {
    10
}

fn default_health_listen() -> String {
    "127.0.0.1:8080".into()
}

/// Reads a configuration from the text of a TOML file. The error is one
/// line and names the key at fault where one key is.
pub fn parse(text: &str) -> Result<Config, String> {
    let file: File = toml::from_str(text).map_err(|e| one_line(e.message()))?;
    if file.message.is_empty() {
        return Err("message: must not be empty".into());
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
        name: file.name,
        message: file.message,
        interval_seconds,
        health_listen: file.health_listen,
    })
}

/// Reads the configuration file at `path`. The error is one line.
pub fn load(path: &str) -> Result<Config, String> {
    let text = std::fs::read_to_string(path).map_err(|e| e.to_string())?;
    parse(&text)
}

/// Folds a message of several lines into one.
fn one_line(message: &str) -> String {
    message.split_whitespace().collect::<Vec<_>>().join(" ")
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn names_only_a_message_and_gets_the_defaults() {
        let config = parse("message = \"hi\"").expect("a config with only a message");
        assert_eq!(config.name, "ticker");
        assert_eq!(config.message, "hi");
        assert_eq!(config.interval_seconds, 10);
        assert_eq!(config.health_listen, "127.0.0.1:8080");
        assert_eq!(DEFAULT_PATH, "/etc/ticker/config.toml");
    }

    #[test]
    fn accepts_the_shortest_and_the_longest_interval() {
        for seconds in [1, 3600] {
            let text = format!("message = \"hi\"\ninterval_seconds = {seconds}");
            let config = parse(&text).expect("an interval at the boundary");
            assert_eq!(config.interval_seconds, seconds);
        }
    }

    #[test]
    fn refuses_what_it_cannot_use_and_names_the_key() {
        let cases = [
            ("name = \"x\"", "message"),
            ("message = \"\"", "message"),
            ("message = \"hi\"\ninterval_seconds = 0", "interval_seconds"),
            (
                "message = \"hi\"\ninterval_seconds = 3601",
                "interval_seconds",
            ),
            (
                "message = \"hi\"\ninterval_seconds = -1",
                "interval_seconds",
            ),
            ("message = \"hi\"\ncolour = \"red\"", "colour"),
        ];
        for (text, key) in cases {
            let err = parse(text).expect_err(text);
            assert!(err.contains(key), "{text:?}: {err:?} does not name {key}");
        }
        assert!(parse("not toml [").is_err());
    }
}
