//! The health check of the example workloads: the answer to `GET /healthz`,
//! and the command that asks for it.

use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream, ToSocketAddrs};
use std::thread;
use std::time::{Duration, Instant};

/// How long a client has to send its request, and the health command to get
/// its answer.
const LIMIT: Duration = Duration::from_secs(2);

/// The longest request head that is read.
const MAX_HEAD: usize = 8 * 1024;

/// Answers every connection to `listener`, each on a thread of its own, for
/// as long as the process runs.
pub fn serve(listener: &TcpListener, name: &str) {
    for stream in listener.incoming().flatten() {
        let name = name.to_string();
        thread::spawn(move || answer(stream, &name));
    }
}

/// Reads one request and answers it: 200 with the workload's name for
/// `GET /healthz`, 404 for anything else.
fn answer(mut stream: TcpStream, name: &str) {
    let _ = stream.set_read_timeout(Some(LIMIT));
    let _ = stream.set_write_timeout(Some(LIMIT));
    let Some(head) = read_head(&mut stream) else {
        return;
    };
    let (status, body) = if head.starts_with("GET /healthz ") {
        (
            "200 OK",
            serde_json::json!({"name": name, "status": "ok"}).to_string(),
        )
    } else {
        ("404 Not Found", String::new())
    };
    let _ = write!(
        stream,
        "HTTP/1.1 {status}\r\nContent-Type: application/json\r\nContent-Length: {}\r\nConnection: close\r\n\r\n{body}",
        body.len()
    );
}

/// Reads up to the end of the request's head; `None` when the client sent
/// none within the limit.
fn read_head(stream: &mut TcpStream) -> Option<String> {
    let mut head = Vec::new();
    let mut buf = [0u8; 512];
    while !head.windows(4).any(|w| w == b"\r\n\r\n") && head.len() < MAX_HEAD {
        match stream.read(&mut buf) {
            Ok(0) | Err(_) => return None,
            Ok(n) => head.extend_from_slice(&buf[..n]),
        }
    }
    Some(String::from_utf8_lossy(&head).into_owned())
}

/// Asks the workload that listens on `address` for its health: `Ok` when it
/// answers 200 within the limit, else a one-line error naming the address.
pub fn check(address: &str) -> Result<(), String> {
    ask(address).map_err(|why| format!("unhealthy: {address}: {why}"))
}

fn ask(address: &str) -> Result<(), String> {
    let deadline = Instant::now() + LIMIT;
    let remaining = || {
        let left = deadline.saturating_duration_since(Instant::now());
        // A zero timeout means "no timeout" to the socket.
        left.max(Duration::from_millis(1))
    };
    let target = address
        .to_socket_addrs()
        .map_err(|e| e.to_string())?
        .next()
        .ok_or("no such address")?;
    let mut stream = TcpStream::connect_timeout(&target, remaining()).map_err(|e| e.to_string())?;
    stream
        .set_write_timeout(Some(remaining()))
        .and_then(|()| {
            stream.write_all(b"GET /healthz HTTP/1.1\r\nHost: ticker\r\nConnection: close\r\n\r\n")
        })
        .map_err(|e| e.to_string())?;

    let mut answer = Vec::new();
    let mut buf = [0u8; 512];
    while !answer.contains(&b'\n') {
        if Instant::now() >= deadline {
            return Err("no answer within 2 s".into());
        }
        stream
            .set_read_timeout(Some(remaining()))
            .map_err(|e| e.to_string())?;
        match stream.read(&mut buf) {
            Ok(0) => break,
            Ok(n) => answer.extend_from_slice(&buf[..n]),
            Err(_) => return Err("no answer within 2 s".into()),
        }
    }
    let status = String::from_utf8_lossy(&answer);
    let status = status.lines().next().unwrap_or_default();
    if status.split_whitespace().nth(1) == Some("200") {
        Ok(())
    } else if status.is_empty() {
        Err("the connection was closed without an answer".into())
    } else {
        Err(format!("answered {status:?}"))
    }
}
