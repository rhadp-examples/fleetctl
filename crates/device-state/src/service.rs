//! The service: the signals in memory, answered on a Unix socket.

use std::fs;
use std::io::{BufRead, BufReader, Read, Write};
use std::os::unix::fs::PermissionsExt;
use std::os::unix::net::{UnixListener, UnixStream};
use std::path::Path;
use std::sync::{Arc, Mutex, PoisonError};
use std::thread;

use serde_json::json;
use signal_hook::consts::{SIGINT, SIGTERM};
use signal_hook::iterator::Signals;

use crate::client;
use crate::protocol::{
    Answer, Refusal, Request, INVALID_REQUEST, LIMIT, MAX_LINE, TOO_MANY_SIGNALS,
};
use crate::signals::{check_name, check_value, Store};

/// Writes one JSON object as one line to stderr: the service's log.
fn log(level: &str, event: &str, mut fields: serde_json::Value) {
    if let Some(object) = fields.as_object_mut() {
        object.insert("level".into(), level.into());
        object.insert("event".into(), event.into());
    }
    eprintln!("{fields}");
}

/// Serves the signals on `socket` until SIGTERM or SIGINT, which end the
/// process with exit code 0. It returns only with the reason it could not
/// start.
///
/// # Errors
///
/// One line saying why the service did not start: a running service
/// answers on the socket, or the socket cannot be created.
pub fn serve(socket: &Path) -> Result<std::convert::Infallible, String> {
    let listener = listen(socket)?;
    let mut signals =
        Signals::new([SIGTERM, SIGINT]).map_err(|e| format!("cannot wait for signals: {e}"))?;
    let path = socket.to_path_buf();
    thread::spawn(move || {
        if signals.forever().next().is_some() {
            let _ = fs::remove_file(&path);
            log("info", "stopped", json!({"socket": path}));
            std::process::exit(0);
        }
    });

    log("info", "started", json!({"socket": socket}));
    let store = Arc::new(Mutex::new(Store::default()));
    loop {
        // An accept that fails is one client lost, never the service.
        if let Ok((stream, _)) = listener.accept() {
            let store = Arc::clone(&store);
            thread::spawn(move || answer(stream, &store));
        }
    }
}

/// Creates the socket, in a directory that may not exist yet, for its owner
/// only. A file left by a service that is gone is replaced; a service that
/// answers is left alone.
fn listen(socket: &Path) -> Result<UnixListener, String> {
    let name = socket.display();
    if fs::symlink_metadata(socket).is_ok() {
        if client::get(socket).is_ok() {
            return Err(format!("a device-state service already answers on {name}"));
        }
        fs::remove_file(socket).map_err(|e| format!("cannot replace {name}: {e}"))?;
    }
    if let Some(dir) = socket.parent().filter(|d| !d.as_os_str().is_empty()) {
        fs::create_dir_all(dir).map_err(|e| format!("cannot create {}: {e}", dir.display()))?;
    }
    let listener =
        UnixListener::bind(socket).map_err(|e| format!("cannot listen on {name}: {e}"))?;
    fs::set_permissions(socket, fs::Permissions::from_mode(0o600))
        .map_err(|e| format!("cannot restrict {name}: {e}"))?;
    Ok(listener)
}

/// Reads one request from the connection and answers it. A client that
/// sends nothing in time, or goes away, is dropped.
fn answer(stream: UnixStream, store: &Mutex<Store>) {
    let _ = stream.set_read_timeout(Some(LIMIT));
    let _ = stream.set_write_timeout(Some(LIMIT));
    let mut line = String::new();
    let mut reader = BufReader::new((&stream).take(MAX_LINE));
    if !matches!(reader.read_line(&mut line), Ok(n) if n > 0) {
        return;
    }
    let answer = handle(&line, store);
    if let Ok(mut out) = serde_json::to_string(&answer) {
        out.push('\n');
        let _ = (&stream).write_all(out.as_bytes());
    }
}

fn refusal(kind: &str, message: impl Into<String>) -> Answer {
    Answer::Refused {
        error: Refusal {
            kind: kind.into(),
            message: message.into(),
        },
    }
}

/// Does what one request line asks and returns the answer.
fn handle(line: &str, store: &Mutex<Store>) -> Answer {
    let request: Request = match serde_json::from_str(line) {
        Ok(request) => request,
        Err(err) => return refusal(INVALID_REQUEST, err.to_string()),
    };
    let mut store = store.lock().unwrap_or_else(PoisonError::into_inner);
    if let Request::Set { signals } = request {
        // The command line checks its arguments; the service checks again,
        // whoever the client is.
        for (name, value) in &signals {
            if let Err(why) = check_name(name).and_then(|()| check_value(value)) {
                return refusal(INVALID_REQUEST, format!("{name}: {why}"));
            }
        }
        let names: Vec<String> = signals.keys().cloned().collect();
        if let Err(err) = store.apply(signals.into_iter().collect()) {
            log(
                "warn",
                "set-refused",
                json!({"reason": TOO_MANY_SIGNALS, "names": names}),
            );
            return refusal(TOO_MANY_SIGNALS, err.to_string());
        }
        // The names, never the values.
        log("info", "set", json!({"names": names}));
    }
    Answer::Signals {
        signals: store.all().clone(),
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn signals(answer: &Answer) -> Vec<(&str, &str)> {
        match answer {
            Answer::Signals { signals } => signals
                .iter()
                .map(|(n, v)| (n.as_str(), v.as_str()))
                .collect(),
            Answer::Refused { error } => panic!("refused: {}", error.message),
        }
    }

    fn kind(answer: &Answer) -> &str {
        match answer {
            Answer::Refused { error } => &error.kind,
            Answer::Signals { .. } => panic!("not refused"),
        }
    }

    #[test]
    fn answers_a_request_line() {
        let store = Mutex::new(Store::default());
        assert!(signals(&handle(r#"{"op":"get"}"#, &store)).is_empty());
        let set = handle(r#"{"op":"set","signals":{"b":"2","a":"1"}}"#, &store);
        assert_eq!(signals(&set), [("a", "1"), ("b", "2")]);
        assert_eq!(
            signals(&handle(r#"{"op":"get"}"#, &store)),
            [("a", "1"), ("b", "2")]
        );
    }

    #[test]
    fn refuses_what_it_cannot_read_or_will_not_store() {
        let store = Mutex::new(Store::default());
        for line in [
            "not json",
            r#"{"op":"stop"}"#,
            r#"{"op":"set","signals":{"Bad":"1"}}"#,
            r#"{"op":"set","signals":{"a":""}}"#,
            r#"{"op":"set","signals":{"ok":"1","a":"x\ny"}}"#,
        ] {
            assert_eq!(kind(&handle(line, &store)), INVALID_REQUEST, "{line}");
        }
        assert!(signals(&handle(r#"{"op":"get"}"#, &store)).is_empty());
    }
}
