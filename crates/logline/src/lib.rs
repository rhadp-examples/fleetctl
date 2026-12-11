//! The log of the device programs: one JSON object per line on stderr, with
//! `level`, `event` and the event's fields.

use serde_json::Value;

/// The line for an event: `fields`, an object, with `level` and `event`
/// added to it.
#[must_use]
pub fn line(level: &str, event: &str, mut fields: Value) -> String {
    if let Some(object) = fields.as_object_mut() {
        object.insert("level".into(), level.into());
        object.insert("event".into(), event.into());
    }
    fields.to_string()
}

/// Writes the line for an event to stderr.
pub fn log(level: &str, event: &str, fields: Value) {
    eprintln!("{}", line(level, event, fields));
}

#[cfg(test)]
mod tests {
    use super::*;
    use serde_json::json;

    #[test]
    fn a_line_is_one_object_with_the_level_the_event_and_the_fields() {
        let text = line("warn", "refused", json!({"resource_id": 6}));
        assert!(!text.contains('\n'));
        let read: Value = serde_json::from_str(&text).expect("a JSON object");
        assert_eq!(
            read,
            json!({"level": "warn", "event": "refused", "resource_id": 6})
        );
    }
}
