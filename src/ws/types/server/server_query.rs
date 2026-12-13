use crate::Address32;
use crate::types::unix_time::UnixSeconds;
use std::time::SystemTime;

use crate::terms::{LegKind, ShapeSet, SignedPrice, Terms};
use crate::types::QuoteExpiry;
use crate::types::ids::{
    Balance, Decimals, MarketId, OrderId, OrderVersion, Price, Quantity, RfqVersion, SignedAtoms,
    Slot, Strike,
};
use crate::types::{
    MakerBalanceCapInfo, MakerNotionalCapInfo, MakerPositionCapInfo, MarketCapInfo, OrderFailure,
    QuoteCapInfo, QuoteLiabilityCapInfo, TakerSide, TokenCapInfo,
};
use serde::{Deserialize, Serialize};
use serde_with::serde_as;
use uuid::Uuid;

use super::super::common::{
    GlobalStats, MarketDescriptorInfo, MintScope, PositionInfo, PositionSizeRule,
    PositionUpdateType, TokenInfo, TradeInfo, WsChannel,
};
use super::super::market::MarketInfo;

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionsData {
    pub request_id: Uuid,
    pub positions: Vec<PositionInfo>,
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MarketsData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub markets: Vec<MarketInfo>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MarketDescriptorsData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub markets: Vec<MarketDescriptorInfo>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ExpiriesData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    #[serde_as(as = "Vec<UnixSeconds>")]
    pub expiries_ts: Vec<SystemTime>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokensData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub tokens: Vec<TokenInfo>,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct ReferenceChangedData {
    pub tokens_etag: String,
    pub markets_etag: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerPositionsMessage {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub positions: Vec<crate::ws::types::common::PositionInfo>,
    /// Positions omitted from `positions` because their market projection is incomplete.
    pub unrenderable: Vec<UnrenderablePositionInfo>,
}

/// A stored position whose market projection is incomplete.
#[serde_as]
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct UnrenderablePositionInfo {
    pub pda: Address32,
    pub market_pda: MarketId,
    /// Keyset-cursor key, so a page may end on an unrenderable row.
    #[serde_as(as = "UnixSeconds")]
    pub created_at: SystemTime,
    /// Field names the projection could not supply.
    pub missing: Vec<String>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MyQuotesMessage {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub quotes: Vec<MakerQuoteInfo>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerQuoteInfo {
    pub rfq_id: Uuid,
    pub order_id: OrderId,
    pub market_pda: MarketId,
    pub underlying_mint: Address32,
    pub underlying_symbol: String,
    pub underlying_decimals: u8,
    pub quote_mint: Address32,
    pub quote_symbol: String,
    pub quote_decimals: u8,
    /// The RFQ's package, as the taker gets it.
    pub terms: Terms,
    /// Per package unit: positive, the taker pays.
    pub price: SignedPrice,
    pub quantity: Quantity,
    pub valid_until: QuoteExpiry,
    pub state: MakerQuoteState,
    #[serde_as(as = "UnixSeconds")]
    pub created_at: SystemTime,
}

/// The live book state or a persisted historical record of a maker quote.
/// `Historical` intentionally has no RFQ version: that projection is not the
/// authoritative live RFQ state.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum MakerQuoteState {
    Active {
        rank: QuoteRank,
        rfq_version: RfqVersion,
    },
    Retained {
        rfq_version: RfqVersion,
    },
    AwaitingSignature {
        rfq_version: RfqVersion,
    },
    Executing {
        rfq_version: RfqVersion,
    },
    Historical {
        status: HistoricalQuoteStatus,
    },
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum QuoteRank {
    Best,
    Outbid,
}

#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(rename_all = "snake_case")]
pub enum HistoricalQuoteStatus {
    Submitted,
    Filled,
    Cancelled,
    Replaced,
    Expired,
    Lost,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerMarketsMessage {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub markets: Vec<MakerMarketInfo>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerMarketInfo {
    pub shapes: ShapeSet,
    pub market_pda: Address32,
    pub underlying_mint: Address32,
    pub quote_mint: Address32,
    #[serde_as(as = "UnixSeconds")]
    pub expiry_ts: SystemTime,
    pub is_finalized: bool,
    pub underlying_symbol: String,
    pub quote_symbol: String,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MyTradesMessage {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub trades: Vec<MakerTradeInfo>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerTradeInfo {
    pub id: Uuid,
    pub rfq_id: Uuid,
    pub market_pda: Address32,
    pub underlying_mint: Address32,
    pub underlying_symbol: String,
    pub underlying_decimals: u8,
    pub quote_mint: Address32,
    pub quote_symbol: String,
    pub quote_decimals: u8,
    /// The RFQ's package: the taker's legs, as quoted.
    pub terms: Terms,
    pub taker_owner: Address32,
    pub quantity: Quantity,
    /// The signed price per package unit at `PRICE_SCALE`, as quoted: positive, the taker paid.
    pub price: SignedPrice,
    pub transaction_signature: String,
    pub position: TradePosition,
    #[serde_as(as = "UnixSeconds")]
    pub confirmed_at: SystemTime,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum TradePosition {
    Pending,
    Confirmed {
        position_pda: Address32,
    },
    /// A standing-order auction quote: one position per standing order, `filled` of the quoted
    /// quantity, final once `closed`.
    Distributed {
        positions: Vec<DistributedPosition>,
        filled: Quantity,
        closed: bool,
    },
}

/// One standing order's position under a standing-order auction quote.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct DistributedPosition {
    pub order: Address32,
    pub position_pda: Address32,
    pub quantity: Quantity,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct EarnSummaryData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub assets: Vec<EarnAssetSummary>,
    #[serde_as(as = "UnixSeconds")]
    pub computed_at: SystemTime,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct EarnAssetSummary {
    pub underlying_mint: Address32,
    pub underlying_symbol: String,
    pub quote_mint: Address32,
    pub quote_symbol: String,
    pub kind: LegKind,
    /// `null` while no strike has a fresh indicative premium.
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub apr: Option<AprRange>,
    /// `null` while the caps snapshot lacks the token.
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub cap: Option<EarnCap>,
    pub strikes_count: u32,
    pub nearest_market_pda: Address32,
    pub markets_count: u32,
    #[serde_as(as = "UnixSeconds")]
    pub nearest_expiry_ts: SystemTime,
}

/// Whether the underlying's price feed trades now. Outside a session the oracle price is the
/// last one published.
#[serde_as]
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum MarketSession {
    /// The feed's schedule is open around the clock.
    Continuous {},
    Open {
        #[serde_as(as = "UnixSeconds")]
        closes_at: SystemTime,
    },
    Closed {
        #[serde_as(as = "UnixSeconds")]
        opens_at: SystemTime,
    },
    /// Closed with no session in the next two weeks.
    ClosedIndefinitely {},
    /// Pyth publishes no schedule for the feed, or it is not loaded yet.
    Unknown {},
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokenMarketsInfoData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub underlying_symbol: String,
    pub underlying_decimals: Decimals,
    pub quote_symbol: String,
    pub quote_decimals: Decimals,
    pub size_rule: PositionSizeRule,
    pub reference_price: Price,
    pub session: MarketSession,
    pub markets: Vec<TokenMarketEntry>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokenMarketEntry {
    pub shapes: ShapeSet,
    pub market_pda: Address32,
    #[serde_as(as = "UnixSeconds")]
    pub expiry_ts: SystemTime,
    pub indicatives: Vec<TokenMarketIndicatives>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokenMarketIndicatives {
    pub kind: LegKind,
    pub side: TakerSide,
    pub freshness: IndicativeFreshness,
    pub strikes: Vec<IndicativeStrikeBest>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct IndicativePricesMessage {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub market_pda: MarketId,
    pub kind: LegKind,
    pub side: TakerSide,
    pub freshness: IndicativeFreshness,
    pub strikes: Vec<IndicativeStrikeBest>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct IndicativeStrikeBest {
    pub strike: Strike,
    /// Median of the makers' indicative prices; `null` while none quoted.
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub price: Option<crate::types::ids::Price>,
}

/// How current the indicative prices are.
#[serde_as]
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum IndicativeFreshness {
    NoData,
    Fresh {
        #[serde_as(as = "UnixSeconds")]
        updated_at: SystemTime,
    },
    Stale {
        #[serde_as(as = "UnixSeconds")]
        updated_at: SystemTime,
    },
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TokenCapsData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub tokens: Vec<TokenCapInfo>,
    pub markets: Vec<MarketCapInfo>,
    pub quotes: Vec<QuoteCapInfo>,
    pub quote_liabilities: Vec<QuoteLiabilityCapInfo>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MyCapsData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub positions: MakerPositionCapInfo,
    pub notional: Vec<MakerNotionalCapInfo>,
    pub balances: Vec<MakerBalanceCapInfo>,
    pub quote_liabilities: Vec<QuoteLiabilityCapInfo>,
}

/// Answer to `CheckQuote`. A rejection carries what a `QuoteUpdate` `rejected` would;
/// `caps_unavailable` means retry, not a cap.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct QuoteCheckData {
    pub request_id: Uuid,
    pub verdict: QuoteVerdict,
}

#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum QuoteVerdict {
    Admissible {},
    Rejected { cap_detail: crate::types::CapError },
}

/// The underlying's open-interest cap; `max` `0` = unlimited.
#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct EarnCap {
    pub used: Quantity,
    pub max: Quantity,
    pub utilization: f64,
}

#[derive(Debug, Clone, Copy, PartialEq, Serialize, Deserialize)]
pub struct AprRange {
    pub min: f64,
    pub max: f64,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerCapsSnapshot {
    pub positions: MakerPositionCapInfo,
    pub notional: Vec<MakerNotionalCapInfo>,
    pub balances: Vec<MakerBalanceCapInfo>,
    pub quote_liabilities: Vec<QuoteLiabilityCapInfo>,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MmSummaryData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub maker_pda: Address32,
    pub caps: MakerCapsSnapshot,
    pub positions: Vec<crate::ws::types::common::PositionInfo>,
    pub active_quotes: Vec<MakerQuoteInfo>,
    pub markets: Vec<MakerMarketInfo>,
    pub tokens: Vec<TokenInfo>,
    #[serde_as(as = "UnixSeconds")]
    pub computed_at: SystemTime,
    /// Positions omitted from `positions` because their market projection is incomplete.
    pub unrenderable_positions: Vec<UnrenderablePositionInfo>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SubscriptionsMessage {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub channels: Vec<WsChannel>,
    pub underlying_mints: MintScope,
    pub quote_mints: MintScope,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SubscriptionUpdatedData {
    pub request_id: Uuid,
    pub channels: Vec<WsChannel>,
    pub underlying_mints: MintScope,
    pub quote_mints: MintScope,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OrderStatusMessage {
    pub request_id: Uuid,
    pub order_id: OrderId,
    pub state: OrderExecutionState,
}

/// Evidence available for an order lookup. `Expired` is final: the finalized chain
/// clock passed the quote's `valid_until` and no position exists. `Unknown` means the
/// server cannot establish any of these; it is not a proof that the order never executed.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum OrderExecutionState {
    Pending,
    Confirmed {
        position_pda: Address32,
    },
    /// A standing-order auction quote: the positions opened for it so far, `filled` of its
    /// quantity; once `closed` its bid is gone and nothing more opens.
    Distributed {
        positions: Vec<DistributedPosition>,
        filled: Quantity,
        closed: bool,
    },
    /// The order failed, as the `failed` push said; final.
    Failed {
        reason: OrderFailure,
    },
    Expired,
    Unknown,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SnapshotMessage {
    pub markets: Vec<MarketInfo>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct TradeExecutedMessage {
    pub trade: TradeInfo,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionUpdatedMessage {
    pub position: PositionInfo,
    pub update_type: PositionUpdateType,
}

/// Owner-only capacity update, emitted after the new caps take effect.
/// `Lifecycle` follows settlement or liquidation; `Policy` follows an admin limit change.
/// Delivery is best-effort: refresh authoritative state after reconnect.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerCapsUpdatedMessage {
    pub caps_snapshot: MakerCapsSnapshot,
    pub reason: CapsUpdateReason,
}

#[derive(Debug, Clone, Copy, Serialize, Deserialize, strum::IntoStaticStr)]
#[serde(rename_all = "snake_case")]
#[strum(serialize_all = "snake_case")]
pub enum CapsUpdateReason {
    Lifecycle,
    Policy,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct StatsUpdateMessage {
    pub stats: GlobalStats,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SponsoredTxToSignData {
    pub order_id: OrderId,
    pub tx_base64: String,
    pub last_valid_block_height: u64,
    #[serde_as(as = "UnixSeconds")]
    pub signature_deadline_at: SystemTime,
}

/// Every change to a taker's order after `AcceptQuote`; drop one only if its `order_version`
/// is lower than what you hold (equal versions apply). `confirmed` and `failed` both end the order.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct OrderUpdateMessage {
    pub order_id: OrderId,
    pub order_version: OrderVersion,
    pub state: OrderState,
}

#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
#[serde(tag = "type", rename_all = "snake_case")]
pub enum OrderState {
    Accepted,
    Submitted { transaction_signature: String },
    Confirmed { position_pda: Address32 },
    Failed { reason: OrderFailure },
}

impl OrderState {
    /// No further update can follow for this order: `confirmed` or `failed`.
    #[must_use]
    pub const fn is_terminal(&self) -> bool {
        matches!(self, Self::Confirmed { .. } | Self::Failed { .. })
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MarketFinalizedData {
    pub market_pda: Address32,
    pub settlement_price: Price,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
#[serde(tag = "event_type")]
pub enum ChainEventMessage {
    PositionOpened(PositionOpenedEvent),
    MarketCreated(MarketCreatedEvent),
    MarketFinalized(MarketFinalizedEvent),
    MakerRegistered(MakerRegisteredEvent),
    PositionSettled(PositionSettledEvent),
    PositionLiquidated(PositionLiquidatedEvent),
}

/// Known on-chain events are keyed by transaction signature and instruction index.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash)]
pub struct ChainEventIdentity<'a> {
    pub signature: &'a str,
    pub instruction_index: i16,
}

impl ChainEventMessage {
    #[must_use]
    pub fn identity(&self) -> ChainEventIdentity<'_> {
        let (signature, instruction_index) = match self {
            Self::PositionOpened(event) => (&event.signature, event.instruction_index),
            Self::MarketCreated(event) => (&event.signature, event.instruction_index),
            Self::MarketFinalized(event) => (&event.signature, event.instruction_index),
            Self::MakerRegistered(event) => (&event.signature, event.instruction_index),
            Self::PositionSettled(event) => (&event.signature, event.instruction_index),
            Self::PositionLiquidated(event) => (&event.signature, event.instruction_index),
        };
        ChainEventIdentity {
            signature,
            instruction_index,
        }
    }
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionOpenedEvent {
    pub signature: String,
    /// Canonical instruction coordinate within `signature`.
    pub instruction_index: i16,
    pub slot: Slot,
    pub market_pda: MarketId,
    pub maker_pda: Address32,
    pub taker_owner: Address32,
    /// The taker's legs.
    pub terms: Terms,
    pub quantity: Quantity,
    /// Quote atoms the taker paid (protocol fee included) or, negative, received.
    pub premium_atoms: crate::SignedAtoms,
    pub order_id: OrderId,
}

#[serde_as]
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MarketCreatedEvent {
    pub signature: String,
    pub instruction_index: i16,
    pub slot: Slot,
    pub market_pda: MarketId,
    pub underlying_mint: Address32,
    pub quote_mint: Address32,
    #[serde_as(as = "UnixSeconds")]
    pub expiry_ts: SystemTime,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MarketFinalizedEvent {
    pub signature: String,
    pub instruction_index: i16,
    pub slot: Slot,
    pub market_pda: MarketId,
    pub settlement_price: Price,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct MakerRegisteredEvent {
    pub signature: String,
    pub instruction_index: i16,
    pub slot: Slot,
    pub maker_owner: Address32,
    pub maker_pda: Address32,
    pub quote_signing: Address32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionSettledEvent {
    pub signature: String,
    pub instruction_index: i16,
    pub slot: Slot,
    pub position_pda: Address32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionLiquidatedEvent {
    pub signature: String,
    pub instruction_index: i16,
    pub slot: Slot,
    pub position_pda: Address32,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionSummaryData {
    #[serde(deserialize_with = "crate::ws::types::common::deserialize_required_nullable")]
    pub next_cursor: Option<String>,
    pub request_id: Uuid,
    pub summaries: Vec<PositionSummaryInfo>,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct PositionSummaryInfo {
    pub quote_mint: Address32,
    pub quote_decimals: u8,
    pub premium_all_time: Balance,
    pub premium_30d: Balance,
    pub open_positions: u64,
    pub daily: Vec<DailyPositionPremium>,
    pub realized_pnl: SignedAtoms,
    pub settled_positions: u64,
    pub wins: u64,
    pub losses: u64,
    pub break_even: u64,
    pub premium_paid_all_time: Balance,
    pub open_sold_positions: u64,
    pub open_sold_collateral: Balance,
    pub open_sold_annualized_premium: Balance,
}

#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct DailyPositionPremium {
    pub day: String,
    pub premium: Balance,
}
