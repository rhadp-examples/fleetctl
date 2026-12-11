//! Signals: what a valid pair is, and the store that holds them.
//!
//! A signal is data. No name has a meaning here: `safe-to-update` is held
//! like any other.

use std::collections::BTreeMap;
use std::fmt;

/// The longest name, in characters.
pub const MAX_NAME: usize = 64;

/// The longest value, in characters.
pub const MAX_VALUE: usize = 256;

/// How many signals a service holds at most.
pub const MAX_SIGNALS: usize = 256;

/// Checks a signal's name: one lowercase letter, then up to 63 lowercase
/// letters, digits and hyphens.
pub fn check_name(name: &str) -> Result<(), String> {
    let mut chars = name.chars();
    let starts = chars.next().is_some_and(|c| c.is_ascii_lowercase());
    let rest = chars.all(|c| c.is_ascii_lowercase() || c.is_ascii_digit() || c == '-');
    if starts && rest && name.len() <= MAX_NAME {
        Ok(())
    } else {
        Err(format!(
            "a name is a lowercase letter followed by up to {} lowercase letters, digits and hyphens",
            MAX_NAME - 1
        ))
    }
}

/// Checks a signal's value: 1 to 256 characters, none a control character.
pub fn check_value(value: &str) -> Result<(), String> {
    let length = value.chars().count();
    if length == 0 {
        Err("the value is empty".into())
    } else if length > MAX_VALUE {
        Err(format!("the value is longer than {MAX_VALUE} characters"))
    } else if value.chars().any(char::is_control) {
        Err("the value holds a control character".into())
    } else {
        Ok(())
    }
}

/// Splits an argument `name=value` at its first `=` and checks both halves.
pub fn parse_pair(arg: &str) -> Result<(String, String), String> {
    let (name, value) = arg.split_once('=').ok_or("it is not name=value")?;
    check_name(name)?;
    check_value(value)?;
    Ok((name.to_string(), value.to_string()))
}

/// A set that would bring the store above [`MAX_SIGNALS`].
#[derive(Debug, PartialEq, Eq)]
pub struct TooManySignals;

impl fmt::Display for TooManySignals {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "the service holds at most {MAX_SIGNALS} signals")
    }
}

/// The signals a service holds.
#[derive(Default)]
pub struct Store {
    signals: BTreeMap<String, String>,
}

impl Store {
    /// Every signal, by name.
    #[must_use]
    pub fn all(&self) -> &BTreeMap<String, String> {
        &self.signals
    }

    /// Stores every pair, replacing the value a name already had, or none of
    /// them when the store would then hold too many signals.
    ///
    /// # Errors
    ///
    /// [`TooManySignals`] when the set is refused.
    pub fn apply(&mut self, pairs: Vec<(String, String)>) -> Result<(), TooManySignals> {
        let mut next = self.signals.clone();
        next.extend(pairs);
        if next.len() > MAX_SIGNALS {
            return Err(TooManySignals);
        }
        self.signals = next;
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn holds_any_valid_pair_as_it_was_given() {
        let long_name = format!("a{}", "b".repeat(63));
        let long_value = "v".repeat(256);
        let cases = [
            ("a=1".to_string(), "a", "1"),
            ("safe-to-update=true".to_string(), "safe-to-update", "true"),
            ("accessory=connected".to_string(), "accessory", "connected"),
            (format!("{long_name}=1"), long_name.as_str(), "1"),
            (format!("x={long_value}"), "x", long_value.as_str()),
            ("x=a b=c".to_string(), "x", "a b=c"),
            ("x=grün".to_string(), "x", "grün"),
            ("x9-y=0".to_string(), "x9-y", "0"),
        ];
        for (arg, name, value) in &cases {
            let pair = parse_pair(arg).unwrap_or_else(|e| panic!("{arg:?}: {e}"));
            assert_eq!(pair, ((*name).to_string(), (*value).to_string()));
            let mut store = Store::default();
            store.apply(vec![pair]).expect("one signal");
            let held: Vec<(&str, &str)> = store
                .all()
                .iter()
                .map(|(n, v)| (n.as_str(), v.as_str()))
                .collect();
            assert_eq!(held, [(*name, *value)]);
        }
    }

    #[test]
    fn refuses_an_invalid_pair() {
        let long_name = format!("a{}=1", "b".repeat(64));
        let long_value = format!("x={}", "v".repeat(257));
        let cases = [
            "novalue",
            "=x",
            "Upper=1",
            "1abc=1",
            "a_b=1",
            "-a=1",
            "a=",
            "a=line\nbreak",
            "a=tab\there",
            long_name.as_str(),
            long_value.as_str(),
        ];
        for arg in cases {
            assert!(parse_pair(arg).is_err(), "{arg:?} was accepted");
        }
    }

    #[test]
    fn applies_a_set_wholly_or_not_at_all() {
        let mut store = Store::default();
        let pairs = (0..255).map(|i| (format!("s{i}"), "1".to_string()));
        store.apply(pairs.collect()).expect("255 signals");
        store
            .apply(vec![("last".into(), "1".into())])
            .expect("the 256th signal");
        store
            .apply(vec![("s0".into(), "2".into())])
            .expect("a new value for a name it holds");
        let refused = store.apply(vec![("s1".into(), "9".into()), ("more".into(), "1".into())]);
        assert!(refused.is_err());
        assert_eq!(store.all().len(), 256);
        assert_eq!(store.all()["s1"], "1", "a refused set changed a value");
        assert_eq!(store.all()["s0"], "2");
    }
}
