//! What the agent's two ways out of the device share: how a server's
//! address is read, and how long the agent waits before it tries again a
//! server it could not reach.

use std::time::Duration;

/// The first wait after a server could not be reached; each later one is
/// twice the one before, up to the cap.
const FIRST_RETRY: Duration = Duration::from_secs(1);

/// The host of `address`, with its port when it names one: what follows one
/// of `schemes`, each of which ends in `://`. `None` when the address begins
/// with none of them, names no host, or names more than a host.
pub fn host<'a>(address: &'a str, schemes: &[&str]) -> Option<&'a str> {
    schemes
        .iter()
        .find_map(|scheme| address.strip_prefix(scheme))
        .filter(|host| !host.is_empty() && !host.contains(['/', '?', '#', ' ']))
}

/// The waits between attempts: 1 s, 2 s, 4 s and so on, up to the cap.
pub struct BackOff {
    next: Duration,
    cap: Duration,
}

impl BackOff {
    /// The waits up to `cap`, beginning with the first.
    pub fn new(cap: Duration) -> BackOff {
        BackOff {
            next: FIRST_RETRY.min(cap),
            cap,
        }
    }

    /// The wait after a failure; the one after the next is twice as long.
    pub fn wait(&mut self) -> Duration {
        let wait = self.next;
        self.next = (wait * 2).min(self.cap);
        wait
    }

    /// The server was reached: the next failure waits the first wait again.
    pub fn reset(&mut self) {
        self.next = FIRST_RETRY.min(self.cap);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_the_host_after_one_of_the_schemes_and_nothing_more_than_a_host() {
        assert_eq!(
            host("https://10.0.2.2:8443", &["https://"]),
            Some("10.0.2.2:8443")
        );
        assert_eq!(
            host("ssl://broker.example:443", &["tls://", "ssl://"]),
            Some("broker.example:443")
        );
        for bad in [
            "http://10.0.2.2:8080",
            "10.0.2.2:8443",
            "https://",
            "https://h/api",
            "https://h?x",
            "https://h#x",
            "https://h h",
            "",
        ] {
            assert_eq!(host(bad, &["https://"]), None, "{bad:?}");
        }
    }

    #[test]
    fn waits_twice_as_long_after_each_failure_up_to_the_cap() {
        let mut back_off = BackOff::new(Duration::from_secs(5));
        let waits: Vec<u64> = (0..5).map(|_| back_off.wait().as_secs()).collect();
        assert_eq!(waits, [1, 2, 4, 5, 5]);
        back_off.reset();
        assert_eq!(back_off.wait().as_secs(), 1);
    }
}
