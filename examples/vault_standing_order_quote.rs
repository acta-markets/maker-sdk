//! A vault bids in the standing-order auctions. Once a week per asset, at the round cutoff, the
//! server pools the standing orders that sell one option side and strike into an RFQ with an
//! [`RfqDeal::StandingOrder`] deal (`pooled: true`). An order that becomes ready between rounds
//! gets its own instant auction (`pooled: false`). The RFQ's `taker_owner` is the round's
//! `StandingOrderSchedule` PDA. The vault quotes it like any sell RFQ,
//! as holder through its delegate (`SIGN_HOLDER_QUOTES`): one premium per unit for the whole
//! quantity. The best quote at the RFQ's `expires_at` wins; the keeper then hands it out to the orders in
//! `allocations`, one position each, paying the premiums from the vault's quote ATA. If it fails,
//! the server falls back to the next quote until `handout_end`, so the quote is valid until
//! `handout_end`, not later: the program rejects a quote valid past the auction window. Its
//! `QuoteUpdate` reports the pieces opened so far as `distributed`, final once `closed`.

#[allow(dead_code)]
mod common;
#[path = "common/venue.rs"]
mod venue;

use acta_maker_sdk::ws::managed::*;
use acta_maker_sdk::ws::types::*;
use acta_maker_sdk::{
    AtomicNonceGenerator, Nonce, QuoteBuildError, QuoteExpiry, SignedPrice, VaultOperatorClient,
    VaultOperatorConfig, WS_PROTOCOL_VERSION,
};
use std::sync::Arc;
use std::time::UNIX_EPOCH;

static NONCE_GEN: AtomicNonceGenerator = AtomicNonceGenerator::new();
/// The premium the vault pays per unit, `PRICE_SCALE` fixed point; negative: the maker pays.
const BID: SignedPrice = SignedPrice(-1_000_000_000);

#[tokio::main]
async fn main() -> Result<(), Box<dyn std::error::Error>> {
    tracing_subscriber::fmt::init();

    let common::Config { signer, url, .. } = common::load()?;
    let venue = venue::load(&url).await?;
    let vault_pda = std::env::var("ACTA_VAULT_PDA")
        .map_err(|_| "set ACTA_VAULT_PDA to the vault this operator key is delegated for")?;
    let config = VaultOperatorConfig::new(
        acta_maker_sdk::ShapeSet::PHYSICAL,
        url,
        HelloData {
            protocol_version: WS_PROTOCOL_VERSION.to_string(),
            on_disconnect: acta_maker_sdk::ws::types::OnDisconnect::CancelQuotes,
            client_name: "vault-standing-orders".to_string(),
            client_version: "0.1.0".to_string(),
        },
        acta_maker_sdk::Address32::from_base58(&vault_pda)?,
        Arc::new(signer),
    );
    let client = VaultOperatorClient::spawn(config)?;
    let mut messages = client.subscribe_messages();
    client.wait_until_ready().await?;
    if !client.can_maker() {
        return Err("the delegate cannot sign holder quotes".into());
    }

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
                ServerMessage::RfqBroadcast(rfq) => {
                    let RfqDeal::StandingOrder {
                        handout_end,
                        allocations,
                        ..
                    } = &rfq.deal
                    else {
                        continue;
                    };
                    // The quote stays valid through the fallback period, and no longer.
                    let valid_until = QuoteExpiry::from_unix_seconds(
                        handout_end.duration_since(UNIX_EPOCH)?.as_secs(),
                    );
                    let binding = match client.bind_rfq(rfq).await {
                        Ok(binding) => binding,
                        Err(error) => {
                            tracing::warn!(%error, "RFQ skipped");
                            continue;
                        }
                    };
                    let quote = match client.sign_quote(&binding.quote(
                        &venue,
                        BID,
                        valid_until,
                        Nonce::new(NONCE_GEN.next_u64()?),
                    )) {
                        Ok(quote) => quote,
                        // A market expiring before the handout is not worth a bid.
                        Err(
                            QuoteBuildError::ValidUntilAfterMarketExpiry { .. }
                            | QuoteBuildError::Terms(_)
                            | QuoteBuildError::PremiumRoundsToZero { .. },
                        ) => continue,
                        Err(error) => return Err(error.into()),
                    };
                    tracing::info!(
                        rfq = %rfq.rfq_id,
                        orders = allocations.len(),
                        quantity = ?rfq.quantity,
                        "bid in the standing-order auction"
                    );
                    match client.quote_in_epoch(quote, msg.connection_epoch).await {
                        Ok(()) | Err(ManagedWsError::NotReady) => {}
                        Err(error) => return Err(error.into()),
                    }
                }
                ServerMessage::QuoteUpdate(QuoteUpdateMessage {
                    rfq_id,
                    state:
                        QuoteState::Distributed {
                            positions,
                            filled,
                            closed,
                        },
                    ..
                }) => {
                    tracing::info!(
                        rfq = %rfq_id,
                        positions = positions.len(),
                        filled = ?filled,
                        closed,
                        "standing-order pieces"
                    );
                }
                ServerMessage::QuoteUpdate(update) => {
                    tracing::info!(rfq = %update.rfq_id, state = ?update.state, "quote update");
                }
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
