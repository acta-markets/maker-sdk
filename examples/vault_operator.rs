//! Operate a vault over `/vault`: quote, follow the projection, and sign swaps only after
//! verifying them against locally known terms (`rebalance`).
//!
//! The vault sees both sides on the `vaults` channel, only for its cycle expiry once Active. On a
//! sell it bids and holds; on a buy it asks and writes from its collateral leg, which needs
//! `SIGN_WRITER_QUOTES`. A quoting vault signs only the quote; the taker signs the transaction.
//! The vault signs a served transaction only as taker, which `VaultOperatorClient::trade_rfq` runs.
//! `with_capital_cycle` runs deposit windows, equity, withdrawals and finalization; without it the
//! vault stops between cycles.

#[allow(dead_code)]
mod common;
#[path = "common/venue.rs"]
mod venue;

use acta_maker_sdk::chain::ChainClient;
use acta_maker_sdk::chain::vault::{
    ComputeBudgetBounds, PairPriceRoutes, VaultAccount, VaultManager, VaultSwapIntent, WindowPolicy,
};
use acta_maker_sdk::ws::managed::*;
use acta_maker_sdk::ws::types::*;
use acta_maker_sdk::{
    AtomicNonceGenerator, CapitalCycle, Nonce, QuoteBuildError, QuoteExpiry, SignedPrice, Ungated,
    VaultOperatorClient, VaultOperatorConfig, WS_PROTOCOL_VERSION,
};
use solana_message::AddressLookupTableAccount;
use solana_pubkey::Pubkey;
use std::sync::Arc;
use uuid::Uuid;

static NONCE_GEN: AtomicNonceGenerator = AtomicNonceGenerator::new();

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    tracing_subscriber::fmt::init();

    let common::Config { signer, url, .. } = common::load()?;
    let operator = Arc::new(signer);
    let venue = venue::load(&url).await?;
    let lifetime = std::time::Duration::from_secs(u64::from(venue.min_quote_validity_seconds) + 60);
    let vault_pda = std::env::var("ACTA_VAULT_PDA")
        .map_err(|_| "set ACTA_VAULT_PDA to the vault this operator key is delegated for")?;

    let config = VaultOperatorConfig::new(
        acta_maker_sdk::ShapeSet::PHYSICAL,
        url,
        HelloData {
            protocol_version: WS_PROTOCOL_VERSION.to_string(),
            on_disconnect: acta_maker_sdk::ws::types::OnDisconnect::CancelQuotes,
            client_name: "vault-operator".to_string(),
            client_version: "0.1.0".to_string(),
        },
        acta_maker_sdk::Address32::from_base58(&vault_pda)?,
        operator,
    )
    .with_managed(|managed| managed.low_latency())
    .with_capital_cycle(CapitalCycle::new(chain()?, CAPITAL_WINDOWS));

    let client = VaultOperatorClient::spawn(config)?;
    let mut messages = client.subscribe_messages();

    let mut projections = client.subscribe_projections();
    tokio::spawn(async move {
        let mut last_version = None;
        loop {
            let step = match projections.recv().await {
                Ok(step) => step,
                Err(ManagedReceiveError::Gap { skipped }) => {
                    tracing::warn!(skipped, "reload vault HTTP detail");
                    continue;
                }
                Err(_) => break,
            };
            if last_version.is_some_and(|previous| step.version() <= previous) {
                continue;
            }
            if let Some(previous) = last_version
                && !step.follows(previous)
            {
                tracing::warn!(previous, current = step.version(), "projection gap; reload");
            }
            tracing::info!(version = step.version(), "reload vault HTTP detail");
            last_version = Some(step.version());
        }
    });

    client.wait_until_ready().await?;
    let auth = client.auth().ok_or("no vault auth after ready")?;
    tracing::info!(
        operator_kind = ?auth.operator_kind,
        "vault session ready"
    );

    let quoting = async {
        loop {
            let msg = match messages.recv().await {
                Ok(msg) => msg,
                Err(ManagedReceiveError::Gap { skipped }) => {
                    tracing::error!(skipped, "message stream lagged; refresh state");
                    continue;
                }
                Err(ManagedReceiveError::Closed) => break,
                Err(error) => return Err(format!("message stream failed: {error}").into()),
            };
            match msg.message() {
                ServerMessage::RfqBroadcast(rfq) if rfq.terms.physical_single().is_some() => {
                    // The taker buys and pays, or writes and is paid.
                    let price = if rfq.terms.taker_holds() == Some(true) {
                        SignedPrice(2_000_000_000)
                    } else {
                        SignedPrice(-1_000_000_000)
                    };
                    let valid_until = QuoteExpiry::after(lifetime)
                        .ok_or("system clock is before the Unix epoch")?;
                    let binding = match client.bind_rfq(rfq).await {
                        Ok(binding) => binding,
                        Err(error) => {
                            tracing::warn!(%error, "RFQ skipped");
                            continue;
                        }
                    };
                    let quote = match client.sign_quote(&binding.quote(
                        &venue,
                        price,
                        valid_until,
                        Nonce::new(NONCE_GEN.next_u64()?),
                    )) {
                        Ok(quote) => quote,
                        Err(
                            QuoteBuildError::ValidUntilAfterMarketExpiry { .. }
                            | QuoteBuildError::Terms(_)
                            | QuoteBuildError::PremiumRoundsToZero { .. },
                        ) => continue,
                        Err(error) => return Err(error.into()),
                    };
                    match client.quote_in_epoch(quote, msg.connection_epoch).await {
                        Ok(()) | Err(ManagedWsError::NotReady) => {}
                        Err(error) => return Err(error.into()),
                    }
                }
                ServerMessage::OrderUpdate(OrderUpdateMessage {
                    state: OrderState::Confirmed { position_pda },
                    ..
                }) => {
                    tracing::info!(position = %position_pda, "vault position opened");
                }
                ServerMessage::QuoteUpdate(QuoteUpdateMessage {
                    rfq_id,
                    state: QuoteState::Filled(fill),
                    ..
                }) => {
                    tracing::info!(rfq = %rfq_id, position = %fill.position_pda, "filled");
                }
                ServerMessage::Error(err) => tracing::error!(?err, "session error"),
                _ => {}
            }
        }
        Ok::<(), Box<dyn std::error::Error>>(())
    };
    let result = tokio::select! {
        result = quoting => result,
        _ = tokio::signal::ctrl_c() => Ok(()),
    };
    if let Err(error) = client
        .cancel_all_quotes(CancelAllQuotesMessage::default())
        .await
    {
        tracing::warn!(%error, "cancel all quotes failed");
    }
    client.close().await?;
    result
}

/// Deposits open for 2 minutes, then the vault trades for 10 before the next window.
const CAPITAL_WINDOWS: WindowPolicy = WindowPolicy {
    reopen: true,
    deposit_window: std::time::Duration::from_secs(120),
    trading_window: std::time::Duration::from_secs(600),
};

fn chain() -> Result<ChainClient, Box<dyn std::error::Error>> {
    let rpc_url = match std::env::var("ACTA_RPC_URL") {
        Ok(url) => url,
        Err(std::env::VarError::NotPresent) => "https://api.devnet.solana.com".into(),
        Err(error) => return Err(error.into()),
    };
    Ok(ChainClient::new(
        &rpc_url,
        Pubkey::new_from_array(acta_maker_sdk::ACTA_PROGRAM_ID),
        solana_commitment_config::CommitmentConfig::confirmed(),
    ))
}

const COMPUTE_BOUNDS: ComputeBudgetBounds = ComputeBudgetBounds {
    max_unit_limit: 600_000,
    max_unit_price_micro_lamports: 50_000,
};

#[allow(dead_code, clippy::too_many_arguments)]
async fn rebalance(
    client: &VaultOperatorClient,
    vault: &VaultManager,
    price_routes: PairPriceRoutes<'_>,
    lookup_tables: &[AddressLookupTableAccount],
    direction: VaultSwapDirection,
    amount: &str,
    min_output_floor: u64,
    // Read fresh: the second leg and the staging slot are checked against it.
    account: &VaultAccount,
) -> Result<(), Box<dyn std::error::Error>> {
    let request = SwapQuoteData {
        request_id: Uuid::new_v4(),
        vault_pda: *client.vault_pda(),
        mode: VaultSwapMode::Rebalance,
        direction,
        amount: amount.to_string(),
        slippage_bps: 50,
    };
    let quote = client.swap_quote(request.clone()).await?;
    let submit = client.verify_and_sign_swap(
        &VaultSwapIntent {
            vault,
            request: &request,
            quote: &quote,
            price_routes,
            min_output_floor,
            min_staged_output: 0,
            account: *account,
        },
        lookup_tables,
        COMPUTE_BOUNDS,
    )?;
    let epoch = client.wait_until_ready().await?;
    let execution_id = client.swap_submit_in_epoch(submit, epoch, &Ungated).await?;
    tracing::info!(execution = ?execution_id, "swap queued");
    Ok(())
}
