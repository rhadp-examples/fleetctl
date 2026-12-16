//! The asking side of the link.

use std::path::Path;
use std::sync::Arc;

use serde::de::DeserializeOwned;
use up_rust::communication::{
    CallOptions, InMemoryRpcClient, RpcClient, ServiceInvocationError, UPayload,
};
use up_rust::{UPayloadFormat, UStatus};
use up_transport_zenoh::UPTransportZenoh;

use crate::{
    config, host_resource, qm, Credential, Dropped, Operation, OsUpdate, PlatformApp, ReadStatus,
    Signals, Status, QM_AUTHORITY,
};

/// How long the host agent has to answer a request, in milliseconds.
pub const ANSWER_LIMIT_MS: u32 = 5_000;

/// A connection to the host agent over the shared socket.
pub struct Link {
    client: InMemoryRpcClient,
    // Kept so that the session lives as long as the link.
    _transport: Arc<UPTransportZenoh>,
}

impl Link {
    /// Connects to the host agent's socket as the app agent.
    ///
    /// # Errors
    ///
    /// The transport's status when the socket cannot be connected.
    pub async fn connect(socket: &Path) -> Result<Link, UStatus> {
        let transport = UPTransportZenoh::builder(QM_AUTHORITY)?
            .with_config(config::connecting(socket)?)
            .build()
            .await
            .map(Arc::new)?;
        let client = InMemoryRpcClient::new(transport.clone(), Arc::new(qm()))
            .await
            .map_err(|e| UStatus::fail(e.to_string()))?;
        Ok(Link {
            client,
            _transport: transport,
        })
    }

    /// Sends a request to a resource of the host agent, with a JSON payload
    /// or none, and returns the answer's payload.
    ///
    /// # Errors
    ///
    /// The host agent's refusal, or `DeadlineExceeded` when it did not
    /// answer within `ttl_ms`.
    pub async fn request(
        &self,
        resource_id: u16,
        payload: Option<&serde_json::Value>,
        ttl_ms: u32,
    ) -> Result<Option<UPayload>, ServiceInvocationError> {
        let payload =
            payload.map(|p| UPayload::new(p.to_string(), UPayloadFormat::UPAYLOAD_FORMAT_JSON));
        let options = CallOptions::for_rpc_request(ttl_ms, None, None, None);
        self.client
            .invoke_method(host_resource(resource_id), options, payload)
            .await
    }

    async fn ask<T: DeserializeOwned>(
        &self,
        op: Operation,
        payload: Option<&serde_json::Value>,
    ) -> Result<T, ServiceInvocationError> {
        let answer = self
            .request(op.resource_id(), payload, ANSWER_LIMIT_MS)
            .await?
            .ok_or_else(|| ServiceInvocationError::Internal("the answer is empty".into()))?;
        serde_json::from_slice(&answer.payload()).map_err(|e| {
            ServiceInvocationError::Internal(format!("the answer is not readable: {e}"))
        })
    }

    /// Asks the host agent for the device's DID, architecture and device
    /// type.
    ///
    /// # Errors
    ///
    /// As [`Link::request`].
    pub async fn read_status(&self) -> Result<Status, ServiceInvocationError> {
        self.ask(Operation::ReadStatus, None).await
    }

    /// As [`Link::read_status`], and tells the host agent the platform-bound
    /// apps of QM with their health, which it reads for its check after a
    /// reboot into a new OS image.
    ///
    /// # Errors
    ///
    /// As [`Link::request`].
    pub async fn read_status_with(
        &self,
        platform_apps: &[PlatformApp],
    ) -> Result<Status, ServiceInvocationError> {
        let told = serde_json::json!(ReadStatus {
            platform_apps: platform_apps.to_vec(),
        });
        self.ask(Operation::ReadStatus, Some(&told)).await
    }

    /// Asks the host agent to stage the OS image `image`, a reference
    /// pinned by digest, and returns the update as it stands once the
    /// request is taken: the pull follows, and every status tells how far
    /// it got.
    ///
    /// # Errors
    ///
    /// As [`Link::request`]: `InvalidArgument` with [`crate::NOT_PINNED`],
    /// `FailedPrecondition` with [`crate::ROLLED_BACK`], and an `RpcError`
    /// of the code `ABORTED` with [`crate::BUSY`].
    pub async fn stage(&self, image: &str) -> Result<OsUpdate, ServiceInvocationError> {
        self.stage_with(image, None).await
    }

    /// As [`Link::stage`], with the credential the host agent logs in at
    /// the image's registry with while it stages the image, if there is
    /// one: the payload names it as `credential` then, and is that of
    /// [`Link::stage`] without one.
    ///
    /// # Errors
    ///
    /// As [`Link::stage`], and `InvalidArgument` with
    /// [`crate::BAD_CREDENTIAL`] for a credential that does not
    /// [`Credential::fits`].
    pub async fn stage_with(
        &self,
        image: &str,
        credential: Option<&Credential>,
    ) -> Result<OsUpdate, ServiceInvocationError> {
        let named = match credential {
            Some(credential) => serde_json::json!({"image": image, "credential": credential}),
            None => serde_json::json!({"image": image}),
        };
        self.ask(Operation::Stage, Some(&named)).await
    }

    /// Asks the host agent to reboot into the image of `digest`, which its
    /// status told as ready to activate, and returns the update as the host
    /// agent recorded it before the reboot.
    ///
    /// # Errors
    ///
    /// As [`Link::request`]: `FailedPrecondition` with
    /// [`crate::NOT_STAGED`].
    pub async fn activate(&self, digest: &str) -> Result<OsUpdate, ServiceInvocationError> {
        let named = serde_json::json!({"digest": digest});
        self.ask(Operation::Activate, Some(&named)).await
    }

    /// Asks the host agent to queue the rollback image, and returns the
    /// update to that image, which an activate request boots.
    ///
    /// # Errors
    ///
    /// As [`Link::request`]: `FailedPrecondition` with
    /// [`crate::NO_ROLLBACK_IMAGE`] or [`crate::ROLLED_BACK`], and an
    /// `RpcError` of the code `ABORTED` with [`crate::BUSY`].
    pub async fn roll_back(&self) -> Result<OsUpdate, ServiceInvocationError> {
        self.ask(Operation::RollBack, None).await
    }

    /// Asks the host agent to drop what it has queued for the next boot, a
    /// staged image or the rollback image, and returns the digest of what
    /// was queued, if anything was.
    ///
    /// # Errors
    ///
    /// As [`Link::request`]: `FailedPrecondition` with
    /// [`crate::NO_ROLLBACK_IMAGE`] on a host whose `bootc` can drop a
    /// staged image only by way of a rollback image it does not have,
    /// `Internal` with [`crate::DROP_FAILED`], `Unavailable` with
    /// [`crate::BOOTC_UNAVAILABLE`], and an `RpcError` of the code `ABORTED`
    /// with [`crate::BUSY`].
    pub async fn drop_queued(&self) -> Result<Dropped, ServiceInvocationError> {
        self.ask(Operation::Drop, None).await
    }

    /// Asks the host agent for every signal of the device.
    ///
    /// # Errors
    ///
    /// As [`Link::request`]; `Unavailable` while the device-state service
    /// does not answer the host agent.
    pub async fn read_signals(&self) -> Result<Signals, ServiceInvocationError> {
        self.ask(Operation::ReadSignals, None).await
    }
}
