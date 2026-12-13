//! Quote assembly: [`RfqBinding`] decodes identities and resolves offered terms;
//! [`QuoteBuilder`] derives the signed preimage and [`QuoteMessage`] from the
//! same terms, price, expiry and nonce.

use crate::Address32;
use crate::orders::{OrderPreimageArgs, SignerLike, compute_order_id, sign_order_id_with_signer};
use crate::signing::{AsyncSignerLike, SigningError};
use crate::terms::{Leg, SignedPrice, Terms, TermsError};
use crate::terms::{Scale, premium_atoms};
use crate::types::QuoteExpiry;
use crate::types::ids::{Nonce, OrderId, Quantity};
use crate::wire::encode_base58;
use crate::ws::types::{
    OrderOptions, QuoteMessage, ReplaceQuoteMessage, RfqBroadcastMessage, RfqDeal,
};
use std::time::Duration;
use uuid::Uuid;

/// Underlying and quote mint decimals of one market.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TokenDecimals {
    pub underlying: crate::types::Decimals,
    pub quote: crate::types::Decimals,
}

/// A quote could not be assembled from the RFQ and the supplied values.
#[derive(Debug, thiserror::Error)]
#[non_exhaustive]
pub enum QuoteBuildError {
    /// The program would not open the package at this price.
    #[error(transparent)]
    Terms(#[from] TermsError),
    #[error("rfq market does not match trusted signing terms: {0}")]
    MarketBinding(&'static str),

    /// Terms absent from `RfqBroadcast.terms` and `order_options`.
    #[error("terms {requested:?} are not offered by this rfq; offered: {offered:?}")]
    TermsNotOffered {
        requested: Terms,
        offered: Vec<Terms>,
    },

    #[error("valid_until {valid_until} is after market expiry {market_expiry}")]
    ValidUntilAfterMarketExpiry {
        valid_until: QuoteExpiry,
        market_expiry: QuoteExpiry,
    },

    #[error("valid_until {valid_until} is before the venue minimum {min_valid_until}")]
    ValidUntilTooSoon {
        valid_until: QuoteExpiry,
        min_valid_until: QuoteExpiry,
    },

    /// `valid_until − settlement_buffer_seconds` is not after now, or after a standing-order
    /// auction's `expires_at`, so the quote could never be accepted.
    #[error("valid_until {valid_until} is within the settlement buffer ending at {buffer_end}")]
    ValidUntilWithinSettlementBuffer {
        valid_until: QuoteExpiry,
        buffer_end: QuoteExpiry,
    },

    /// A standing-order auction quote is valid after the auction window's `handout_end`; the
    /// server and the program reject it.
    #[error("valid_until {valid_until} is after the auction's handout end {handout_end}")]
    ValidUntilAfterHandoutEnd {
        valid_until: QuoteExpiry,
        handout_end: QuoteExpiry,
    },

    /// The premium on the RFQ's whole quantity rounds to zero quote atoms; the server refuses
    /// such a quote, so price it higher or pass.
    #[error("premium {price:?} on quantity {quantity:?} is zero quote atoms")]
    PremiumRoundsToZero {
        price: SignedPrice,
        quantity: Quantity,
    },

    #[error("signing failed: {0}")]
    Signing(#[from] SigningError),

    #[error("system clock is before the Unix epoch")]
    ClockBeforeEpoch,
}

/// The venue's quote window from `GET /api/v1/venue` or the session's `Welcome`, applied at the
/// clock when the quote is signed: `valid_until` at least `now + min_quote_validity`, and
/// `valid_until − settlement_buffer` after now (a standing-order auction's `expires_at`), and
/// for that auction `valid_until` at or before its `handout_end`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct QuoteWindow {
    pub min_quote_validity: Duration,
    pub settlement_buffer: Duration,
}

#[cfg(feature = "http")]
impl From<&crate::http::Venue> for QuoteWindow {
    fn from(venue: &crate::http::Venue) -> Self {
        Self {
            min_quote_validity: Duration::from_secs(u64::from(venue.min_quote_validity_seconds)),
            settlement_buffer: Duration::from_secs(u64::from(venue.settlement_buffer_seconds)),
        }
    }
}

impl From<&crate::ws::types::WelcomeData> for QuoteWindow {
    fn from(welcome: &crate::ws::types::WelcomeData) -> Self {
        Self {
            min_quote_validity: Duration::from_secs(u64::from(welcome.min_quote_validity_seconds)),
            settlement_buffer: Duration::from_secs(u64::from(welcome.settlement_buffer_seconds)),
        }
    }
}

/// An RFQ with its identities decoded and its offered terms resolved.
///
/// Build once per RFQ and reuse it for every quote on that RFQ.
#[derive(Debug, Clone)]
pub struct RfqBinding {
    rfq_id: Uuid,
    program_id: [u8; 32],
    market: [u8; 32],
    market_expiry: QuoteExpiry,
    /// A standing-order auction's `expires_at`: the server takes the quote by then, not now.
    selected_by: Option<QuoteExpiry>,
    /// A standing-order auction's `handout_end`: the latest `valid_until`.
    handout_end: Option<QuoteExpiry>,
    taker: [u8; 32],
    terms: Terms,
    quantity: Quantity,
    offered_terms: Vec<Terms>,
    decimals: TokenDecimals,
}

impl RfqBinding {
    /// Decode and validate an inbound [`RfqBroadcastMessage`] at the market's mint decimals,
    /// which every quote's premium is checked at; a client's `bind_rfq` takes them from the
    /// venue token list.
    ///
    /// # Errors
    /// Rejects malformed identities and inconsistent market descriptors. The
    /// program is pinned to [`crate::ACTA_PROGRAM_ID`], not the WS endpoint.
    pub fn from_broadcast(
        rfq: &RfqBroadcastMessage,
        decimals: TokenDecimals,
    ) -> Result<Self, QuoteBuildError> {
        Self::from_broadcast_for_program(rfq, crate::ACTA_PROGRAM_ID, decimals)
    }

    /// Use a caller-configured deployment ID, never an ID copied from the RFQ.
    ///
    /// # Errors
    /// Rejects identities or market terms inconsistent with the expected program.
    pub fn from_broadcast_for_program(
        rfq: &RfqBroadcastMessage,
        expected_program: [u8; 32],
        decimals: TokenDecimals,
    ) -> Result<Self, QuoteBuildError> {
        let terms = rfq.terms;
        if rfq.quantity.value() == 0 {
            return Err(QuoteBuildError::MarketBinding("quantity"));
        }
        let offered_terms = offered_terms(terms, &rfq.order_options)
            .ok_or(QuoteBuildError::MarketBinding("order_options"))?;
        let (market, market_expiry) = validate_market_binding(rfq, expected_program)?;
        let (selected_by, handout_end) = match &rfq.deal {
            RfqDeal::Regular => (None, None),
            RfqDeal::StandingOrder { handout_end, .. } => (
                Some(
                    QuoteExpiry::from_system_time(rfq.expires_at)
                        .ok_or(QuoteBuildError::MarketBinding("expires_at"))?,
                ),
                Some(
                    QuoteExpiry::from_system_time(*handout_end)
                        .ok_or(QuoteBuildError::MarketBinding("handout_end"))?,
                ),
            ),
        };
        Ok(Self {
            rfq_id: rfq.rfq_id,
            program_id: expected_program,
            market,
            market_expiry,
            selected_by,
            handout_end,
            taker: rfq.taker_owner.0,
            terms,
            quantity: rfq.quantity,
            offered_terms,
            decimals,
        })
    }

    #[must_use]
    pub const fn decimals(&self) -> TokenDecimals {
        self.decimals
    }

    #[must_use]
    pub const fn rfq_id(&self) -> Uuid {
        self.rfq_id
    }

    /// RFQ quantity used for pricing and included in the signed preimage.
    #[must_use]
    pub const fn quantity(&self) -> Quantity {
        self.quantity
    }

    /// The package the taker gets.
    #[must_use]
    pub const fn terms(&self) -> Terms {
        self.terms
    }

    /// Latest `valid_until` the venue accepts for this RFQ.
    #[must_use]
    pub const fn market_expiry(&self) -> QuoteExpiry {
        self.market_expiry
    }

    /// Every package this RFQ accepts a quote on: the strike ladder of a single physical
    /// option, otherwise the package alone.
    #[must_use]
    pub fn offered_terms(&self) -> &[Terms] {
        &self.offered_terms
    }

    /// A quote on this RFQ's requested terms. `price` is per package unit: positive, the
    /// taker pays; the SDK derives holder, writer, payer and the signed order from it. Give each
    /// quote a fresh nonce to avoid duplicate order IDs.
    pub fn quote(
        &self,
        window: impl Into<QuoteWindow>,
        price: SignedPrice,
        valid_until: QuoteExpiry,
        nonce: Nonce,
    ) -> QuoteBuilder<'_> {
        QuoteBuilder {
            binding: self,
            terms: self.terms,
            price,
            valid_until,
            window: window.into(),
            nonce,
        }
    }
}

/// A ladder belongs to a single physical option and starts at its strike.
fn offered_terms(terms: Terms, options: &OrderOptions) -> Option<Vec<Terms>> {
    match options {
        OrderOptions::Exact {} => Some(vec![terms]),
        OrderOptions::Ladder { strikes } => {
            let leg = terms.physical_single()?;
            if strikes.first() != Some(&leg.strike) {
                return None;
            }
            strikes
                .iter()
                .map(|&strike| Terms::physical(&[Leg { strike, ..leg }]).ok())
                .collect()
        }
    }
}

fn validate_market_binding(
    rfq: &RfqBroadcastMessage,
    expected_program: [u8; 32],
) -> Result<([u8; 32], QuoteExpiry), QuoteBuildError> {
    use QuoteBuildError::MarketBinding;
    use solana_pubkey::Pubkey;

    let descriptor = &rfq.market_descriptor;
    if descriptor.program_id.0 != expected_program {
        return Err(MarketBinding("program_id"));
    }
    let underlying = descriptor.underlying_mint.0;
    let quote = descriptor.quote_mint.0;
    let expiry = descriptor
        .expiry_ts
        .duration_since(std::time::UNIX_EPOCH)
        .map_err(|_| MarketBinding("expiry_ts"))?;
    if expiry.subsec_nanos() != 0 || expiry.as_secs() > i64::MAX as u64 {
        return Err(MarketBinding("expiry_ts"));
    }
    let expected_market = market_pda(
        &Pubkey::new_from_array(expected_program),
        &Pubkey::new_from_array(underlying),
        &Pubkey::new_from_array(quote),
        expiry.as_secs(),
    )
    .to_bytes();
    let market = descriptor.market_pda.0;
    if market != expected_market {
        return Err(MarketBinding("market_pda"));
    }
    Ok((market, QuoteExpiry::from_unix_seconds(expiry.as_secs())))
}

pub(crate) fn market_pda(
    program_id: &solana_pubkey::Pubkey,
    underlying_mint: &solana_pubkey::Pubkey,
    quote_mint: &solana_pubkey::Pubkey,
    expiry_ts: u64,
) -> solana_pubkey::Pubkey {
    solana_pubkey::Pubkey::find_program_address(
        &[
            b"market",
            underlying_mint.as_ref(),
            quote_mint.as_ref(),
            &expiry_ts.to_le_bytes(),
        ],
        program_id,
    )
    .0
}

#[derive(Debug, Clone, Copy)]
struct Resolved {
    price: SignedPrice,
    open: crate::terms::Open,
    valid_until: QuoteExpiry,
    nonce: Nonce,
    maker: [u8; 32],
}

/// A quote on an [`RfqBinding`], signed with the maker owner in the preimage.
#[derive(Debug, Clone)]
#[must_use = "a builder does nothing until it is signed"]
pub struct QuoteBuilder<'a> {
    binding: &'a RfqBinding,
    terms: Terms,
    price: SignedPrice,
    valid_until: QuoteExpiry,
    window: QuoteWindow,
    nonce: Nonce,
}

impl QuoteBuilder<'_> {
    /// Terms this builder will bind into the quote and signed preimage.
    #[must_use]
    pub const fn selected_terms(&self) -> Terms {
        self.terms
    }

    /// Quote another strike of a single physical option's ladder (`RfqBinding::offered_terms`).
    pub const fn terms(mut self, terms: Terms) -> Self {
        self.terms = terms;
        self
    }

    fn resolve(
        &self,
        now: QuoteExpiry,
        maker_owner: Address32,
    ) -> Result<Resolved, QuoteBuildError> {
        if !self.binding.offered_terms.contains(&self.terms) {
            return Err(QuoteBuildError::TermsNotOffered {
                requested: self.terms,
                offered: self.binding.offered_terms.clone(),
            });
        }
        let (valid_until, window, price) = (self.valid_until, self.window, self.price);
        let after = |from: QuoteExpiry, span: Duration| {
            QuoteExpiry::from_unix_seconds(from.as_unix_seconds().saturating_add(span.as_secs()))
        };
        let min_valid_until = after(now, window.min_quote_validity);
        let buffer_end = after(
            self.binding.selected_by.map_or(now, |end| end.max(now)),
            window.settlement_buffer,
        );
        if valid_until > self.binding.market_expiry {
            return Err(QuoteBuildError::ValidUntilAfterMarketExpiry {
                valid_until,
                market_expiry: self.binding.market_expiry,
            });
        }
        if valid_until < min_valid_until {
            return Err(QuoteBuildError::ValidUntilTooSoon {
                valid_until,
                min_valid_until,
            });
        }
        if let Some(handout_end) = self.binding.handout_end
            && valid_until > handout_end
        {
            return Err(QuoteBuildError::ValidUntilAfterHandoutEnd {
                valid_until,
                handout_end,
            });
        }
        if valid_until <= buffer_end {
            return Err(QuoteBuildError::ValidUntilWithinSettlementBuffer {
                valid_until,
                buffer_end,
            });
        }
        let open = self.terms.open(price)?;
        let decimals = self.binding.decimals;
        let premium = premium_atoms(
            open.price,
            Scale {
                quantity: self.binding.quantity,
                quote_decimals: decimals.quote,
                underlying_decimals: decimals.underlying,
            },
        )?;
        if premium == 0 && open.price != 0 {
            return Err(QuoteBuildError::PremiumRoundsToZero {
                price,
                quantity: self.binding.quantity,
            });
        }
        Ok(Resolved {
            price,
            open,
            valid_until,
            nonce: self.nonce,
            maker: *maker_owner.as_bytes(),
        })
    }

    fn args_for(&self, resolved: Resolved) -> OrderPreimageArgs {
        OrderPreimageArgs {
            program_id: self.binding.program_id,
            is_taker_buy: resolved.open.taker_is_holder,
            terms: resolved.open.chain,
            market: self.binding.market,
            quantity: self.binding.quantity.value(),
            gross_price: resolved.open.price,
            valid_until: resolved.valid_until.as_unix_seconds(),
            maker: resolved.maker,
            taker: self.binding.taker,
            nonce: resolved.nonce.value(),
        }
    }

    /// The exact preimage fields the server will reconstruct for this quote.
    ///
    /// # Errors
    /// See [`QuoteBuildError`].
    pub fn preimage_args(
        &self,
        maker_owner: Address32,
    ) -> Result<OrderPreimageArgs, QuoteBuildError> {
        self.preimage_args_at(clock()?, maker_owner)
    }

    fn preimage_args_at(
        &self,
        now: QuoteExpiry,
        maker_owner: Address32,
    ) -> Result<OrderPreimageArgs, QuoteBuildError> {
        Ok(self.args_for(self.resolve(now, maker_owner)?))
    }

    /// Sign with a local key; `maker_owner` goes into the preimage, also when it signs itself.
    ///
    /// # Errors
    /// See [`QuoteBuildError`].
    pub fn sign<S: SignerLike + ?Sized>(
        &self,
        maker_owner: Address32,
        signer: &S,
    ) -> Result<QuoteMessage, QuoteBuildError> {
        self.sign_at(clock()?, maker_owner, signer)
    }

    fn sign_at<S: SignerLike + ?Sized>(
        &self,
        now: QuoteExpiry,
        maker_owner: Address32,
        signer: &S,
    ) -> Result<QuoteMessage, QuoteBuildError> {
        let resolved = self.resolve(now, maker_owner)?;
        let order_id = compute_order_id(&self.args_for(resolved));
        let signature = sign_order_id_with_signer(&order_id, signer);
        Ok(self.assemble(resolved, order_id, signature))
    }

    /// Sign with a remote or hardware signer.
    ///
    /// The returned signature is verified against the signer's own public key
    /// before the quote is assembled.
    ///
    /// # Errors
    /// See [`QuoteBuildError`].
    pub async fn sign_with_async_signer<S: AsyncSignerLike + ?Sized>(
        &self,
        maker_owner: Address32,
        signer: &S,
    ) -> Result<QuoteMessage, QuoteBuildError> {
        let resolved = self.resolve(clock()?, maker_owner)?;
        let order_id = compute_order_id(&self.args_for(resolved));
        let signature = crate::orders::sign_order_id_with_async_signer(&order_id, signer).await?;
        Ok(self.assemble(resolved, order_id, signature))
    }

    fn assemble(
        &self,
        resolved: Resolved,
        order_id: [u8; 32],
        signature: [u8; 64],
    ) -> QuoteMessage {
        QuoteMessage {
            rfq_id: self.binding.rfq_id,
            terms: self.terms,
            price: resolved.price,
            valid_until: resolved.valid_until,
            nonce: resolved.nonce,
            order_id: OrderId::new(order_id),
            signature: encode_base58(&signature),
        }
    }
}

fn clock() -> Result<QuoteExpiry, QuoteBuildError> {
    QuoteExpiry::after(Duration::ZERO).ok_or(QuoteBuildError::ClockBeforeEpoch)
}

impl QuoteMessage {
    /// Add the replaced order's ID without signing again; supports remote signers.
    #[must_use]
    pub fn into_replacement(self, old_order_id: OrderId) -> ReplaceQuoteMessage {
        ReplaceQuoteMessage {
            replaced_order_id: old_order_id,
            rfq_id: self.rfq_id,
            terms: self.terms,
            price: self.price,
            valid_until: self.valid_until,
            nonce: self.nonce,
            order_id: self.order_id,
            signature: self.signature,
        }
    }
}

#[cfg(test)]
#[path = "quote_tests.rs"]
pub(crate) mod tests;
