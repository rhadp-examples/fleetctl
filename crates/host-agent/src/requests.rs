//! What the host agent answers to a request over the shared socket.

use std::path::PathBuf;
use std::sync::Arc;

use async_trait::async_trait;
use hostlink::{
    Operation, Signals, Status, DEVICE_STATE_UNAVAILABLE, NOT_IMPLEMENTED, OPERATION_NOT_ALLOWED,
};
use serde_json::json;
use up_rust::communication::ServiceInvocationError;
use up_rust::{UListener, UMessage, UMessageBuilder, UPayloadFormat, UStatus, UTransport};

use crate::os::Host;

/// What the host agent knows of its device when it starts.
pub struct Device {
    /// The device's id.
    pub did: String,
    /// The device type of the booted image, if the host holds one.
    pub device_type: Option<String>,
    /// The socket of the device-state service, which holds the signals.
    pub device_state: PathBuf,
    /// The host's `bootc` and `systemctl`, which tell the OS images and
    /// whether QM runs.
    pub host: Host,
}

/// The listener for every request addressed to the host agent.
pub struct Requests {
    transport: Arc<dyn UTransport>,
    device: Device,
}

impl Requests {
    /// A listener that answers over `transport` for `device`, and reads the
    /// signals from its device-state service and the OS images and QM's
    /// state from its two programs.
    pub fn new(transport: Arc<dyn UTransport>, device: Device) -> Requests {
        Requests { transport, device }
    }

    /// The answer to a request for the resource `resource_id`: a JSON
    /// payload, or the status the caller gets instead.
    ///
    /// Whatever the request's payload says, nothing here writes a file, and
    /// the only processes started are the device's own `bootc` and
    /// `systemctl`, for a status, with arguments that are fixed.
    async fn answer(&self, resource_id: u16) -> Result<serde_json::Value, ServiceInvocationError> {
        let Some(operation) = Operation::from_resource_id(resource_id) else {
            hostlink::log(
                "warn",
                "refused",
                json!({"resource_id": resource_id, "reason": OPERATION_NOT_ALLOWED}),
            );
            return Err(ServiceInvocationError::PermissionDenied(
                OPERATION_NOT_ALLOWED.into(),
            ));
        };
        match operation {
            Operation::ReadStatus => {
                let (os, qm) = self.device.host.read().await;
                Ok(json!(Status {
                    did: self.device.did.clone(),
                    architecture: std::env::consts::ARCH.into(),
                    device_type: self.device.device_type.clone(),
                    os,
                    qm,
                }))
            }
            Operation::ReadSignals => {
                let socket = self.device.device_state.clone();
                // The client blocks for up to two seconds.
                let asked = tokio::task::spawn_blocking(move || device_state::client::get(&socket));
                match asked.await {
                    Ok(Ok(signals)) => Ok(json!(Signals { signals })),
                    Ok(Err(_)) | Err(_) => {
                        hostlink::log(
                            "warn",
                            DEVICE_STATE_UNAVAILABLE,
                            json!({"socket": self.device.device_state}),
                        );
                        Err(ServiceInvocationError::Unavailable(
                            DEVICE_STATE_UNAVAILABLE.into(),
                        ))
                    }
                }
            }
            Operation::Stage | Operation::Activate | Operation::RollBack => {
                hostlink::log(
                    "info",
                    NOT_IMPLEMENTED,
                    json!({"operation": operation.name()}),
                );
                Err(ServiceInvocationError::Unimplemented(
                    NOT_IMPLEMENTED.into(),
                ))
            }
        }
    }
}

#[async_trait]
impl UListener for Requests {
    async fn on_receive(&self, msg: UMessage) {
        if !msg.is_request() {
            return;
        }
        let Some(attributes) = msg.attributes.as_ref() else {
            return;
        };
        let Some(resource_id) = attributes.sink.as_ref().map(up_rust::UUri::resource_id) else {
            return;
        };
        let mut response = UMessageBuilder::response_for_request(attributes);
        let message = match self.answer(resource_id).await {
            Ok(payload) => response
                .build_with_payload(payload.to_string(), UPayloadFormat::UPAYLOAD_FORMAT_JSON),
            Err(refusal) => {
                let status = UStatus::from(refusal);
                response
                    .with_comm_status(status.get_code())
                    .build_with_protobuf_payload(&status)
            }
        };
        match message {
            Ok(message) => {
                if let Err(err) = self.transport.send(message).await {
                    hostlink::log(
                        "warn",
                        "answer-not-sent",
                        json!({"resource_id": resource_id, "reason": err.to_string()}),
                    );
                }
            }
            Err(err) => hostlink::log(
                "warn",
                "answer-not-built",
                json!({"resource_id": resource_id, "reason": err.to_string()}),
            ),
        }
    }
}
