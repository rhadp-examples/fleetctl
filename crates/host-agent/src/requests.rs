//! What the host agent answers to a request over the shared socket.

use std::path::PathBuf;
use std::sync::Arc;

use async_trait::async_trait;
use hostlink::{Operation, Signals, Status, DEVICE_STATE_UNAVAILABLE, OPERATION_NOT_ALLOWED};
use serde_json::json;
use up_rust::communication::ServiceInvocationError;
use up_rust::{UListener, UMessage, UMessageBuilder, UPayloadFormat, UStatus, UTransport};

use crate::os::Host;
use crate::update::{Reboot, Updates};

/// What the host agent knows of its device when it starts.
pub struct Device {
    /// The device's id.
    pub did: String,
    /// The device type of the booted image, if the host holds one.
    pub device_type: Option<String>,
    /// The socket of the device-state service, which holds the signals.
    pub device_state: PathBuf,
    /// The host's `bootc` and `systemctl`, which tell the OS images,
    /// whether QM runs and whether the host's logger of metrics runs.
    pub host: Arc<Host>,
    /// The OS update the host agent was asked for, and what stages,
    /// activates and rolls back one.
    pub updates: Updates,
    /// The directory the host agent keeps its state in.
    pub state_dir: PathBuf,
}

/// The listener for every request addressed to the host agent.
pub struct Requests {
    transport: Arc<dyn UTransport>,
    device: Device,
}

impl Requests {
    /// A listener that answers over `transport` for `device`, and reads the
    /// signals from its device-state service and the OS images, QM's state
    /// and the host's metrics from its two programs.
    pub fn new(transport: Arc<dyn UTransport>, device: Device) -> Requests {
        Requests { transport, device }
    }

    /// The answer to a request for the resource `resource_id` with this
    /// payload: a JSON payload, or the status the caller gets instead. With
    /// the answer to an activate request comes the reboot to ask for once
    /// the answer was sent.
    ///
    /// Whatever the request's payload says, the only file written is the
    /// host agent's own state file, and the only processes
    /// started are the device's own `bootc`, `systemctl` and `skopeo`, each
    /// with arguments the host agent built: fixed ones for a status, a roll
    /// back, a drop and a reboot, and for a stage request the one image the
    /// request names, and only once the host agent's own check found it pinned by
    /// digest. What a read status request tells is read for the check after
    /// a reboot and for nothing else: see [`crate::update`].
    async fn answer(
        &self,
        resource_id: u16,
        payload: Option<&[u8]>,
    ) -> Result<(serde_json::Value, Option<Reboot>), ServiceInvocationError> {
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
        let updates = &self.device.updates;
        if operation != Operation::ReadStatus {
            updates.asked();
        }
        let answer = match operation {
            Operation::ReadStatus => {
                let (os_update, rolled_back_digest) = updates.told(payload);
                let (os, qm, metrics) = self.device.host.read().await;
                json!(Status {
                    did: self.device.did.clone(),
                    architecture: std::env::consts::ARCH.into(),
                    device_type: self.device.device_type.clone(),
                    os,
                    qm,
                    os_update,
                    rolled_back_digest,
                    metrics,
                })
            }
            Operation::ReadSignals => {
                let socket = self.device.device_state.clone();
                // The client blocks for up to two seconds.
                let asked = tokio::task::spawn_blocking(move || device_state::client::get(&socket));
                match asked.await {
                    Ok(Ok(signals)) => json!(Signals { signals }),
                    Ok(Err(_)) | Err(_) => {
                        hostlink::log(
                            "warn",
                            DEVICE_STATE_UNAVAILABLE,
                            json!({"socket": self.device.device_state}),
                        );
                        return Err(ServiceInvocationError::Unavailable(
                            DEVICE_STATE_UNAVAILABLE.into(),
                        ));
                    }
                }
            }
            Operation::Stage => json!(updates.stage(payload)?),
            Operation::Activate => {
                let (update, reboot) = updates.activate(payload).await?;
                return Ok((json!(update), reboot));
            }
            Operation::RollBack => json!(updates.roll_back().await?),
            Operation::Drop => json!(updates.drop_queued().await?),
        };
        Ok((answer, None))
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
        let (message, reboot) = match self.answer(resource_id, msg.payload.as_deref()).await {
            Ok((payload, reboot)) => (
                response
                    .build_with_payload(payload.to_string(), UPayloadFormat::UPAYLOAD_FORMAT_JSON),
                reboot,
            ),
            Err(refusal) => {
                let status = match refusal {
                    // A refusal with a code of its own, such as ABORTED,
                    // which the conversion would make UNKNOWN.
                    ServiceInvocationError::RpcError(status) => status,
                    other => UStatus::from(other),
                };
                let refused = response
                    .with_comm_status(status.get_code())
                    .build_with_protobuf_payload(&status);
                (refused, None)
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
        // Only now, with the answer sent: the reboot ends the host agent.
        // An answer that could not be sent does not hold the reboot back,
        // since what the host agent is about to boot is already recorded.
        if let Some(reboot) = reboot {
            tokio::spawn(reboot.ask());
        }
    }
}
