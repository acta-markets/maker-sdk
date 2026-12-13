use crate::Address32;
use crate::types::unix_time::UnixSeconds;
use std::time::SystemTime;

use crate::terms::{SignedPrice, Terms};
use crate::types::ids::{MarketId, OrderId, Quantity, QuoteCount, RfqVersion, Strike};
use crate::types::{RfqAvailableAgainReason, RfqCloseReason};
use serde::{Deserialize, Serialize};
use serde_with::serde_as;
use uuid::Uuid;

use super::super::common::MarketDescriptor;

/// What a maker may quote besides `terms`: any strike of a single physical option's ladder,
/// requested strike first, or exactly `terms`.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum OrderOptions {
    Ladder { strikes: Vec<Strike> },
    Exact {},
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RfqCreatedMessage {
    pub rfq_id: Uuid,
    pub rfq_version: RfqVersion,
    pub terms: Terms,
    pub request_id: Uuid,
    #[serde_as(as = "UnixSeconds")]
    pub expires_at: SystemTime,
    #[serde_as(as = "UnixSeconds")]
    pub created_at: SystemTime,
    pub order_options: OrderOptions,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct RfqWinner {
    pub maker_owner: Address32,
    pub price: SignedPrice,
    /// `null` until the winning transaction is sent.
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub transaction_signature: Option<String>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RfqBroadcastMessage {
    pub rfq_id: Uuid,
    pub market_descriptor: MarketDescriptor,
    /// The package the taker gets; quote it with a signed price (positive: the taker pays).
    pub terms: Terms,
    pub quantity: Quantity,
    #[serde_as(as = "UnixSeconds")]
    pub expires_at: SystemTime,
    pub taker_owner: Address32,
    /// The packages a quote may name: a single physical option's strike ladder, otherwise
    /// `terms` alone.
    pub order_options: OrderOptions,
    /// A taker's RFQ, or a standing-order auction.
    pub deal: RfqDeal,
    /// When the server emitted this broadcast; a discovery replay is newer than the original.
    #[serde_as(as = "UnixSeconds")]
    pub sent_at: SystemTime,
}

/// What a quote buys. A standing-order auction quote is signed like any other: `order_id` over
/// the RFQ's `terms`, the whole `quantity` and `taker_owner`, the round's `StandingOrderSchedule`
/// PDA. The
/// server then hands it out to `allocations` in order; each order gets its own position at
/// `sha256(order_id || quantity handed out before it, u64 le)`.
#[serde_as]
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum RfqDeal {
    Regular,
    /// A standing-order auction. The best quote when the RFQ expires wins and is then handed out
    /// to `allocations`; a quote has to stay valid past it until the last position opens.
    StandingOrder {
        /// The asset round the auction belongs to.
        round: u64,
        /// The pooled auction of the round; otherwise the instant auction of one order.
        pooled: bool,
        /// The end of the program's auction window. The server may fall back to a quote after
        /// the selection, so `valid_until` has to stay at or before this time.
        #[serde_as(as = "UnixSeconds")]
        handout_end: SystemTime,
        allocations: Vec<StandingOrderAllocation>,
    },
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct StandingOrderAllocation {
    pub order: Address32,
    pub quantity: Quantity,
}

/// Notification sent when an RFQ is pre-filtered due to caps.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RfqSkippedMessage {
    pub rfq_id: Uuid,
    pub market_pda: MarketId,
    pub quantity: Quantity,
    pub cap_detail: crate::types::errors::CapError,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ActiveRfqInfo {
    pub rfq_id: Uuid,
    pub market_pda: MarketId,
    /// Taker public key included in the `order_id` preimage.
    pub taker_owner: Address32,
    pub terms: Terms,
    pub quantity: Quantity,
    #[serde_as(as = "UnixSeconds")]
    pub expires_at: SystemTime,
    pub quotes_count: QuoteCount,
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub best_price: Option<SignedPrice>,
    pub order_options: OrderOptions,
    pub deal: RfqDeal,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ActiveRfqsData {
    pub request_id: Uuid,
    pub rfqs: Vec<ActiveRfqInfo>,
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum MyActiveRfqState {
    Active,
    PendingSignature,
    Enqueued,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MyActiveRfqInfo {
    pub rfq_id: Uuid,
    pub market_pda: MarketId,
    pub terms: Terms,
    pub quantity: Quantity,
    #[serde_as(as = "UnixSeconds")]
    pub expires_at: SystemTime,
    pub state: MyActiveRfqState,
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub locked_order_id: Option<OrderId>,
    pub quotes_count: QuoteCount,
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub best_price: Option<SignedPrice>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MyActiveRfqsData {
    pub request_id: Uuid,
    pub rfqs: Vec<MyActiveRfqInfo>,
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
}

/// Every change to an RFQ the session takes part in.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct RfqUpdateMessage {
    pub rfq_id: Uuid,
    pub rfq_version: RfqVersion,
    pub state: RfqState,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum RfqState {
    Locked {
        #[serde_as(as = "UnixSeconds")]
        at: SystemTime,
    },
    Available {
        reason: RfqAvailableAgainReason,
        #[serde_as(as = "UnixSeconds")]
        at: SystemTime,
    },
    Closed {
        reason: RfqCloseReason,
        /// `null` when no quote won.
        #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
        winner: Option<RfqWinner>,
        #[serde_as(as = "UnixSeconds")]
        at: SystemTime,
    },
}
