//! The configuration file of a workload of this engine.

use serde::Deserialize;

use crate::Workload;

/// The shortest and the longest interval between two lines, in seconds.
const INTERVAL: std::ops::RangeInclusive<i64> = 1..=3600;

/// What the workload reads from its TOML file.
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

/// The file as it is written: every key but `message` has a default, the
/// workload's for `name` and `health_listen`, and no other key is allowed.
#[derive(Deserialize)]
#[serde(deny_unknown_fields)]
struct File {
    name: Option<String>,
    message: String,
    #[serde(default = "default_interval")]
    interval_seconds: i64,
    health_listen: Option<String>,
}

fn default_interval() -> i64 {
    10
}

/// Reads a configuration of `workload` from the text of a TOML file. The
/// error is one line and names the key at fault where one key is.
pub fn parse(workload: &Workload, text: &str) -> Result<Config, String> {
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
        name: file.name.unwrap_or_else(|| workload.name.into()),
        message: file.message,
        interval_seconds,
        health_listen: file
            .health_listen
            .unwrap_or_else(|| workload.health_listen.into()),
    })
}

/// Reads the configuration of `workload` from the file at `path`. The error
/// is one line.
pub fn load(workload: &Workload, path: &str) -> Result<Config, String> {
    let text = std::fs::read_to_string(path).map_err(|e| e.to_string())?;
    parse(workload, &text)
}

/// Folds a message of several lines into one.
fn one_line(message: &str) -> String {
    message.split_whitespace().collect::<Vec<_>>().join(" ")
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::TICKER;

    fn parse(text: &str) -> Result<Config, String> {
        super::parse(&TICKER, text)
    }

    #[test]
    fn names_only_a_message_and_gets_the_defaults() {
        let config = parse("message = \"hi\"").expect("a config with only a message");
        assert_eq!(config.name, "ticker");
        assert_eq!(config.message, "hi");
        assert_eq!(config.interval_seconds, 10);
        assert_eq!(config.health_listen, "127.0.0.1:8080");
        assert_eq!(TICKER.config_path, "/etc/ticker/config.toml");
    }

    #[test]
    fn takes_the_defaults_of_its_workload() {
        let other = Workload {
            program: "other",
            config_path: "/etc/other/config.toml",
            name: "other",
            health_listen: "127.0.0.1:9000",
        };
        let config = super::parse(&other, "message = \"hi\"").expect("a config");
        assert_eq!(config.name, "other");
        assert_eq!(config.health_listen, "127.0.0.1:9000");
        let config = super::parse(
            &other,
            "message = \"hi\"\nname = \"x\"\nhealth_listen = \"127.0.0.1:1\"",
        )
        .expect("a config");
        assert_eq!(config.name, "x");
        assert_eq!(config.health_listen, "127.0.0.1:1");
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
