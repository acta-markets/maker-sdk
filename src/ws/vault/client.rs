use std::sync::Arc;
use std::time::Duration;

use tokio::sync::{broadcast, watch};
use uuid::Uuid;

use crate::orders::SignerLike;
use crate::quote::{QuoteBuildError, QuoteBuilder};
use crate::types::ids::OrderId;
use crate::wire::WireError;
use crate::ws::managed::{
    ManagedMessageReceiver, ManagedWsConfigError, ManagedWsError, ManagedWsEvent, ManagedWsHandle,
    ManagedWsState, ReferenceChangeReceiver, SendAwaitError, SendTicket, WaitUntilReadyError,
    spawn_managed_ws,
};
use crate::ws::types::{
    AcceptQuoteMessage, BatchQuotesMessage, CancelAllQuotesMessage, CancelQuoteData, CancelRfqData,
    ClientMessage, Delivery, GetSwapStatusMessage, QuoteMessage, ReplaceQuoteMessage,
    RfqRequestMessage, ServerError, ServerMessage, SponsoredTxToSignData,
    SubmitSignedSponsoredTxData, SubscribeData, SwapQuote, SwapQuoteData, SwapStatusMessage,
    SwapSubmitData, UnsubscribeData, VaultAuthSuccessData,
};

use solana_message::AddressLookupTableAccount;
use solana_pubkey::Pubkey;

use crate::chain::vault::{
    ComputeBudgetBounds, VaultIntentError, VaultOpenIntent, VaultSwapIntent, verify_vault_open,
    verify_vault_swap,
};

use super::config::VaultOperatorConfig;
use super::gate::SendGate;
use super::projection::VaultProjectionReceiver;
use super::tx::{VaultTxError, ensure_system_time_ahead};

#[derive(Debug, thiserror::Error)]
#[non_exhaustive]
pub enum VaultClientError {
    #[error("vault_pda is not a base58 32-byte address")]
    InvalidVaultPda(#[source] WireError),
    #[error(transparent)]
    InvalidConfig(#[from] ManagedWsConfigError),
}

#[derive(Debug, thiserror::Error)]
#[non_exhaustive]
pub enum VaultRequestError {
    #[error(transparent)]
    Session(#[from] ManagedWsError),
    #[error(transparent)]
    Transport(#[from] SendAwaitError),
    #[error("server rejected request {request_id}")]
    Rejected {
        request_id: Uuid,
        response: Arc<ServerMessage>,
    },
    #[error("expected {expected}, received a different correlated response")]
    UnexpectedResponse {
        expected: &'static str,
        response: Arc<ServerMessage>,
    },
    #[error("the send gate refused the command")]
    Gated,
}

impl VaultRequestError {
    #[must_use]
    pub fn server_error(&self) -> Option<&ServerError> {
        match self {
            Self::Rejected { response, .. } => match &**response {
                ServerMessage::Reply(reply) => reply.error(),
                _ => None,
            },
            _ => None,
        }
    }

    /// Whether the command can have reached the server; `None` is a rejection
    /// of a command without delivery semantics, which did not execute.
    #[must_use]
    pub fn delivery(&self) -> Option<Delivery> {
        match self {
            Self::Rejected { response, .. } => match &**response {
                ServerMessage::Reply(reply) => match reply.delivery() {
                    Some(Delivery::NotApplicable) | None => None,
                    delivery => delivery,
                },
                _ => Some(Delivery::Unknown),
            },
            Self::Gated => Some(Delivery::NotForwarded),
            Self::Session(error) if error.is_definitely_unsent() => Some(Delivery::NotForwarded),
            Self::Transport(error) if error.is_definitely_unsent() => Some(Delivery::NotForwarded),
            Self::Session(_) | Self::Transport(_) | Self::UnexpectedResponse { .. } => {
                Some(Delivery::Unknown)
            }
        }
    }
}

/// Vault operator session on `/vault`; every reconnect re-runs `StartVaultAuth`.
#[derive(Clone)]
pub struct VaultOperatorClient {
    inner: ManagedWsHandle,
    vault_pda: crate::Address32,
    operator: Arc<dyn SignerLike + Send + Sync>,
    request_timeout: Duration,
}

impl VaultOperatorClient {
    pub fn spawn(config: VaultOperatorConfig) -> Result<Self, VaultClientError> {
        let client = Self {
            inner: spawn_managed_ws(config.managed)?,
            vault_pda: config.vault_pda,
            operator: config.operator,
            request_timeout: config.request_timeout,
        };
        #[cfg(feature = "chain-rpc")]
        if let Some(cycle) = config.capital_cycle {
            cycle.spawn(
                client.vault_pda.into(),
                Arc::clone(&client.operator),
                client.subscribe_projections(),
            );
        }
        Ok(client)
    }

    #[must_use]
    pub fn vault_pda(&self) -> &crate::Address32 {
        &self.vault_pda
    }

    #[must_use]
    pub fn operator_pubkey(&self) -> crate::Address32 {
        crate::Address32::new(self.operator.pubkey_bytes())
    }

    /// `None` before authentication and after it ends.
    #[must_use]
    pub fn auth(&self) -> Option<VaultAuthSuccessData> {
        self.inner.vault_auth()
    }

    /// Ready to trade for the vault. The server accepts the vault's quotes only from its
    /// primary delegate.
    #[must_use]
    pub fn is_authorized(&self) -> bool {
        self.inner.is_ready() && self.auth().is_some()
    }

    #[must_use]
    pub fn subscribe_vault_auth(&self) -> watch::Receiver<Option<VaultAuthSuccessData>> {
        self.inner.subscribe_vault_auth()
    }

    /// See [`ManagedWsHandle::bind_rfq`].
    ///
    /// # Errors
    /// See [`crate::BindRfqError`].
    pub async fn bind_rfq(
        &self,
        rfq: &crate::ws::types::RfqBroadcastMessage,
    ) -> Result<crate::RfqBinding, crate::BindRfqError> {
        self.inner.bind_rfq(rfq).await
    }

    pub fn sign_quote(&self, quote: &QuoteBuilder<'_>) -> Result<QuoteMessage, QuoteBuildError> {
        quote.sign(self.vault_pda, self.operator.as_ref())
    }

    /// Send only in `connection_epoch`, the epoch whose recovery the strategy
    /// applied; a reconnect in between rejects the quote with `NotReady`.
    pub async fn quote_in_epoch(
        &self,
        payload: QuoteMessage,
        connection_epoch: u64,
    ) -> Result<(), ManagedWsError> {
        self.inner
            .send_in_epoch(ClientMessage::Quote(payload), connection_epoch)
            .await
    }

    pub fn try_quote_in_epoch(
        &self,
        payload: QuoteMessage,
        connection_epoch: u64,
    ) -> Result<SendTicket, ManagedWsError> {
        self.inner
            .try_send_in_epoch(ClientMessage::Quote(payload), connection_epoch)
    }

    pub async fn replace_in_epoch(
        &self,
        payload: ReplaceQuoteMessage,
        connection_epoch: u64,
    ) -> Result<(), ManagedWsError> {
        self.inner
            .send_in_epoch(ClientMessage::ReplaceQuote(payload), connection_epoch)
            .await
    }

    pub async fn batch_quotes_in_epoch(
        &self,
        payload: BatchQuotesMessage,
        connection_epoch: u64,
    ) -> Result<(), ManagedWsError> {
        self.inner
            .send_in_epoch(ClientMessage::BatchQuotes(payload), connection_epoch)
            .await
    }

    pub async fn cancel_quote(&self, payload: CancelQuoteData) -> Result<(), ManagedWsError> {
        self.send(ClientMessage::CancelQuote(payload)).await
    }

    pub async fn cancel_all_quotes(
        &self,
        payload: CancelAllQuotesMessage,
    ) -> Result<(), ManagedWsError> {
        self.send(ClientMessage::CancelAllQuotes(payload)).await
    }

    /// Resolves on the server's receipt; `RfqCreated` still arrives as a push.
    pub async fn rfq_request(&self, payload: RfqRequestMessage) -> Result<(), VaultRequestError> {
        self.command(ClientMessage::RfqRequest(payload)).await
    }

    pub async fn cancel_rfq(&self, payload: CancelRfqData) -> Result<(), VaultRequestError> {
        self.command(ClientMessage::CancelRfq(payload)).await
    }

    pub async fn accept_quote(&self, payload: AcceptQuoteMessage) -> Result<(), VaultRequestError> {
        self.command(ClientMessage::AcceptQuote(payload)).await
    }

    /// Signs only if the served transaction opens exactly `intent` within `bounds`. The server
    /// serves a transaction only to the RFQ's taker, so `intent` is `Sale`, `BetweenVaults`,
    /// `Purchase` or `PurchaseFromVault`; [`Self::trade_rfq`] runs that whole path.
    pub fn verify_and_sign_sponsored_tx(
        &self,
        to_sign: &SponsoredTxToSignData,
        intent: &VaultOpenIntent<'_>,
        tables: &[AddressLookupTableAccount],
        bounds: ComputeBudgetBounds,
    ) -> Result<SubmitSignedSponsoredTxData, VaultTxError> {
        self.verify_and_sign_sponsored_tx_with_participant_signature(
            to_sign, intent, tables, bounds,
        )
        .map(|(submit, _)| submit)
    }

    pub(crate) fn verify_and_sign_sponsored_tx_with_participant_signature(
        &self,
        to_sign: &SponsoredTxToSignData,
        intent: &VaultOpenIntent<'_>,
        tables: &[AddressLookupTableAccount],
        bounds: ComputeBudgetBounds,
    ) -> Result<(SubmitSignedSponsoredTxData, String), VaultTxError> {
        let expected_participant = intent.participant();
        let signer = Pubkey::new_from_array(self.operator.pubkey_bytes());
        if signer != expected_participant {
            return Err(VaultIntentError::ParticipantSigner {
                expected: expected_participant,
                found: signer,
            }
            .into());
        }
        let transaction = verify_vault_open(to_sign, intent, tables, bounds)?;
        ensure_system_time_ahead("signature_deadline", to_sign.signature_deadline_at)?;
        let (tx_base64, participant_signature) =
            transaction.sign_with_participant_signature(self.operator.as_ref())?;
        Ok((
            SubmitSignedSponsoredTxData {
                request_id: Uuid::new_v4(),
                order_id: to_sign.order_id,
                tx_base64,
            },
            participant_signature,
        ))
    }

    pub async fn submit_signed_sponsored_tx(
        &self,
        payload: SubmitSignedSponsoredTxData,
    ) -> Result<(), VaultRequestError> {
        self.command(ClientMessage::SubmitSignedSponsoredTx(payload))
            .await
    }

    pub async fn swap_quote(&self, payload: SwapQuoteData) -> Result<SwapQuote, VaultRequestError> {
        self.request(
            ClientMessage::SwapQuote(payload),
            "swap_quote",
            |message| match message {
                ServerMessage::Reply(crate::ws::types::ReplyMessage {
                    result: crate::ws::types::ReplyResult::SwapQuote(quote),
                    ..
                }) => Some(quote.clone()),
                _ => None,
            },
        )
        .await
    }

    /// Signs only if the served swap carries exactly the requested and quoted terms within `bounds`.
    pub fn verify_and_sign_swap(
        &self,
        intent: &VaultSwapIntent<'_>,
        tables: &[AddressLookupTableAccount],
        bounds: ComputeBudgetBounds,
    ) -> Result<SwapSubmitData, VaultTxError> {
        let transaction = verify_vault_swap(intent, tables, bounds)?;
        ensure_system_time_ahead("valid_until", intent.quote.valid_until)?;
        Ok(SwapSubmitData {
            request_id: Uuid::new_v4(),
            execution_id: intent.quote.execution_id,
            signed_tx_base64: transaction.sign(self.operator.as_ref())?,
        })
    }

    /// Submits only in `connection_epoch` and only if `gate` admits it; resolves on
    /// the durable enqueue receipt with the swap's `execution_id`.
    /// [`VaultRequestError::delivery`] classifies failures.
    pub async fn swap_submit_in_epoch(
        &self,
        payload: SwapSubmitData,
        connection_epoch: u64,
        gate: &impl SendGate,
    ) -> Result<OrderId, VaultRequestError> {
        self.gated_request(
            gate,
            connection_epoch,
            ClientMessage::SwapSubmit(payload),
            "swap_submitted",
            |message| match message {
                ServerMessage::Reply(crate::ws::types::ReplyMessage {
                    result: crate::ws::types::ReplyResult::SwapSubmitted { execution_id },
                    ..
                }) => Some(*execution_id),
                _ => None,
            },
        )
        .await
    }

    /// Terminal outcomes also arrive as `SwapSettled` pushes.
    pub async fn swap_status(
        &self,
        execution_id: OrderId,
    ) -> Result<SwapStatusMessage, VaultRequestError> {
        self.request(
            ClientMessage::GetSwapStatus(GetSwapStatusMessage {
                request_id: Uuid::new_v4(),
                execution_id,
            }),
            "swap_status",
            |message| match message {
                ServerMessage::SwapStatus(data) => Some(data.clone()),
                _ => None,
            },
        )
        .await
    }

    pub async fn subscribe(&self, payload: SubscribeData) -> Result<(), ManagedWsError> {
        self.send(ClientMessage::Subscribe(payload)).await
    }

    pub async fn unsubscribe(&self, payload: UnsubscribeData) -> Result<(), ManagedWsError> {
        self.send(ClientMessage::Unsubscribe(payload)).await
    }

    pub fn subscribe_messages(&self) -> ManagedMessageReceiver {
        self.inner.subscribe_messages()
    }

    pub fn subscribe_reference_changes(&self) -> ReferenceChangeReceiver {
        self.inner.subscribe_reference_changes()
    }

    pub fn subscribe_projections(&self) -> VaultProjectionReceiver {
        VaultProjectionReceiver::new(self.inner.subscribe_messages())
    }

    pub fn subscribe_events(&self) -> broadcast::Receiver<ManagedWsEvent> {
        self.inner.subscribe_events()
    }

    #[must_use]
    pub fn state(&self) -> ManagedWsState {
        self.inner.state()
    }

    pub async fn wait_until_ready(&self) -> Result<u64, WaitUntilReadyError> {
        self.inner.wait_until_ready().await
    }

    #[must_use]
    pub const fn raw(&self) -> &ManagedWsHandle {
        &self.inner
    }

    #[must_use]
    pub fn into_raw(self) -> ManagedWsHandle {
        self.inner
    }

    pub async fn close(&self) -> Result<(), ManagedWsError> {
        self.inner.close().await
    }

    async fn send(&self, message: ClientMessage) -> Result<(), ManagedWsError> {
        self.inner.ensure_ready()?;
        self.inner.send(message).await
    }

    async fn command(&self, message: ClientMessage) -> Result<(), VaultRequestError> {
        self.request(message, "accepted", accepted).await
    }

    #[cfg(feature = "chain-rpc")]
    pub(super) async fn gated_command(
        &self,
        gate: &impl SendGate,
        connection_epoch: u64,
        message: ClientMessage,
    ) -> Result<(), VaultRequestError> {
        self.gated_request(gate, connection_epoch, message, "accepted", accepted)
            .await
    }

    async fn gated_request<T>(
        &self,
        gate: &impl SendGate,
        connection_epoch: u64,
        message: ClientMessage,
        expected: &'static str,
        extract: fn(&ServerMessage) -> Option<T>,
    ) -> Result<T, VaultRequestError> {
        let response = gate
            .admit(connection_epoch, || {
                self.inner
                    .try_send_await_in_epoch(message, self.request_timeout, connection_epoch)
            })
            .ok_or(VaultRequestError::Gated)??
            .await?;
        Self::correlated(response, expected, extract)
    }

    async fn request<T>(
        &self,
        message: ClientMessage,
        expected: &'static str,
        extract: fn(&ServerMessage) -> Option<T>,
    ) -> Result<T, VaultRequestError> {
        self.inner.ensure_ready()?;
        let response = self.inner.send_await(message, self.request_timeout).await?;
        Self::correlated(response, expected, extract)
    }

    fn correlated<T>(
        response: Arc<ServerMessage>,
        expected: &'static str,
        extract: fn(&ServerMessage) -> Option<T>,
    ) -> Result<T, VaultRequestError> {
        if let ServerMessage::Reply(reply) = &*response
            && reply.error().is_some()
        {
            return Err(VaultRequestError::Rejected {
                request_id: reply.request_id,
                response,
            });
        }
        extract(&response).ok_or(VaultRequestError::UnexpectedResponse { expected, response })
    }
}

const fn accepted(message: &ServerMessage) -> Option<()> {
    match message {
        ServerMessage::Reply(crate::ws::types::ReplyMessage {
            result: crate::ws::types::ReplyResult::Accepted,
            ..
        }) => Some(()),
        _ => None,
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_request_that_never_reached_the_socket_was_not_forwarded() {
        for error in [
            VaultRequestError::Session(ManagedWsError::NotSent),
            VaultRequestError::Transport(SendAwaitError::NotSent),
        ] {
            assert_eq!(error.delivery(), Some(Delivery::NotForwarded));
        }
        for error in [
            VaultRequestError::Session(ManagedWsError::Disconnected),
            VaultRequestError::Transport(SendAwaitError::Disconnected),
        ] {
            assert_eq!(error.delivery(), Some(Delivery::Unknown));
        }
    }
}
