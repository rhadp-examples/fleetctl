//! The device-state service: the device's signals as `name=value` pairs,
//! held in memory by a service on the host and reached over a Unix socket.
//!
//! [`client`] is what `device-state set`, `device-state get` and the host
//! agent reach the service with; [`service`] is the service itself.

pub mod client;
pub mod protocol;
pub mod service;
pub mod signals;
