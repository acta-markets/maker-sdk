"""The JSON objects of the venue, as types.

The data of a frame has the type named after the frame, and so has the data of a request:

    if event.type == "QuoteUpdate":
        update: QuoteUpdate = event.data

    await session.request("AcceptQuote", AcceptQuote(rfq_id=..., maker_owner=..., order_id=...))

`MarketCreated` is a `MarketInfo` and `Error` is a `ServerError`. An object with a `type` has the
fields of that type only; a type checker knows them after you compare `type`.

These are plain dicts: nothing is converted, and fields this version does not know stay in place.
Amounts, prices, strikes and nonces are decimal strings: call `int()` before you compare or add.
Prices and strikes have nine decimals. Public keys are base58. Times are Unix seconds.
"""

from collections.abc import Mapping
from typing import Any, Generic, Literal, NotRequired, TypedDict, TypeVar

T = TypeVar("T")

Channel = Literal["stats", "rfqs", "trades", "chain_events", "markets", "vaults"]
PositionStatus = Literal["open", "funded", "liquidated", "settled"]
TakerSide = Literal["buy", "sell"]
OptionKind = Literal["call", "put"]
SwapDirectionName = Literal["main_to_second", "second_to_main"]
QuoteExpiryReason = Literal["expired", "expiring_soon"]
RfqAvailableAgainReason = Literal["signature_timeout", "tx_failed", "tx_build_failed"]
RfqCloseReason = Literal[
    "expired",
    "taker_cancelled",
    "filled",
    "market_expired",
    "no_eligible_makers",
    "server_shutdown",
]


class All(TypedDict):
    type: Literal["all"]


class Only(TypedDict, Generic[T]):
    type: Literal["only"]
    value: T


Filter = All | Only[T]


class OnlyMints(TypedDict):
    type: Literal["only"]
    mints: list[str]


MintScope = All | OnlyMints


class WireLeg(TypedDict):
    kind: OptionKind
    strike: str
    ratio: int


class WireTerms(TypedDict):
    """`Terms.from_wire` reads it and `Terms.to_wire` makes it."""

    settlement: Literal["physical", "cash"]
    legs: list[WireLeg]


class NoCashShapes(TypedDict):
    type: Literal["none"]


class CashLegShapes(TypedDict):
    type: Literal["legs"]
    min_legs: int
    max_legs: int
    max_ratio: int


class WireShapes(TypedDict):
    """`Shapes.to_wire` makes it."""

    physical_single: bool
    collar: bool
    cash: NoCashShapes | CashLegShapes


# Login


class RateLimit(TypedDict):
    """`burst` messages at once, refilled at `per_second`; 0 is unlimited."""

    per_second: int
    burst: int


class RateLimits(TypedDict):
    """`liquidity_provider` replaces the others after a maker or vault operator logs in."""

    connection: RateLimit
    wallet: RateLimit
    rfqs: RateLimit
    queries: RateLimit
    liquidity_provider: RateLimit | None


class Welcome(TypedDict):
    protocol_version: str
    server_version: str
    min_supported_version: str
    server_now_at_ms: int
    min_quote_validity_seconds: int
    settlement_buffer_seconds: int
    rate_limits: RateLimits


class TakerRole(TypedDict):
    type: Literal["taker"]


class MakerRole(TypedDict):
    type: Literal["maker"]
    maker_pda: str


class AuthSuccess(TypedDict):
    session_id: str
    expires_at: int
    role: TakerRole | MakerRole


class VaultAuthSuccess(TypedDict):
    vault_pda: str
    operator: str
    operator_kind: Literal["governance", "delegate"]


class ServerError(TypedDict):
    """The data of an `Error` frame. `data` depends on `type`; "Generic" has a code and message."""

    type: str
    data: NotRequired[Any]


# Limits


class TokenCapExceeded(TypedDict):
    underlying_mint: str
    current: str
    limit: str


class MarketCapExceeded(TypedDict):
    market_pda: str
    current: str
    limit: str


class PositionCapExceeded(TypedDict):
    current: int
    limit: int


class InsufficientBalance(TypedDict):
    available: str
    required: str


class EmptyBalance(TypedDict):
    mint: str


class QuoteMintCapExceeded(TypedDict):
    quote_mint: str
    current: str
    limit: str


class CapDetail(TypedDict, total=False):
    """Has exactly one of these keys."""

    token_oi_cap_exceeded: TokenCapExceeded
    market_oi_cap_exceeded: MarketCapExceeded
    maker_position_cap_exceeded: PositionCapExceeded
    maker_notional_cap_exceeded: TokenCapExceeded
    maker_insufficient_balance: InsufficientBalance
    maker_balance_empty: EmptyBalance
    quote_notional_cap_exceeded: QuoteMintCapExceeded
    maker_quote_notional_cap_exceeded: QuoteMintCapExceeded
    quote_liability_cap_exceeded: QuoteMintCapExceeded
    maker_quote_liability_cap_exceeded: QuoteMintCapExceeded


# "caps_unavailable" is not a limit: try again.
CapError = Literal["caps_unavailable"] | CapDetail


class MakerPositionCapInfo(TypedDict):
    used: int
    max: int


class MakerNotionalCapInfo(TypedDict):
    underlying_mint: str
    symbol: str
    used: str
    max: str


class MakerBalanceCapInfo(TypedDict):
    """Your balance at the venue. New quotes may use `available`."""

    mint: str
    symbol: str
    decimals: int
    deposited: str
    committed: str
    available: str


class QuoteLiabilityCapInfo(TypedDict):
    quote_mint: str
    symbol: str
    used: str
    max: str


class MakerCapsSnapshot(TypedDict):
    """Your limits and what you use of them. A `max` of 0 is unlimited."""

    positions: MakerPositionCapInfo
    notional: list[MakerNotionalCapInfo]
    balances: list[MakerBalanceCapInfo]
    quote_liabilities: list[QuoteLiabilityCapInfo]


class MyCaps(MakerCapsSnapshot):
    request_id: str
    next_cursor: str | None


class MakerCapsUpdated(TypedDict):
    caps_snapshot: MakerCapsSnapshot
    reason: Literal["lifecycle", "policy"]


class TokenCapInfo(TypedDict):
    underlying_mint: str
    symbol: str
    used: str
    max: str
    utilization: float


class MarketCapInfo(TypedDict):
    market_pda: str
    used: str
    max: str
    utilization: float


class QuoteCapInfo(TypedDict):
    quote_mint: str
    symbol: str
    used: str
    max: str
    utilization: float


class TokenCaps(TypedDict):
    """The venue's own limits. A `max` of 0 is unlimited."""

    request_id: str
    tokens: list[TokenCapInfo]
    markets: list[MarketCapInfo]
    quotes: list[QuoteCapInfo]
    quote_liabilities: list[QuoteLiabilityCapInfo]
    next_cursor: str | None


class Admissible(TypedDict):
    type: Literal["admissible"]


class Inadmissible(TypedDict):
    type: Literal["rejected"]
    cap_detail: CapError


class QuoteCheck(TypedDict):
    """Advice: it reserves nothing."""

    request_id: str
    verdict: Admissible | Inadmissible


# RFQs


class MarketDescriptor(TypedDict):
    program_id: str
    market_pda: str
    underlying_mint: str
    quote_mint: str
    expiry_ts: int


class LadderOptions(TypedDict):
    type: Literal["ladder"]
    strikes: list[str]


class ExactOptions(TypedDict):
    type: Literal["exact"]


OrderOptions = LadderOptions | ExactOptions


class RegularDeal(TypedDict):
    type: Literal["regular"]


class Allocation(TypedDict):
    order: str
    quantity: str


class StandingOrderDeal(TypedDict):
    """An auction, quoted on its whole quantity and handed out to `allocations` in order."""

    type: Literal["standing_order"]
    round: int
    pooled: bool
    handout_end: int
    allocations: list[Allocation]


Deal = RegularDeal | StandingOrderDeal


class RfqBroadcast(TypedDict):
    """`terms` are the taker's."""

    rfq_id: str
    market_descriptor: MarketDescriptor
    terms: WireTerms
    quantity: str
    expires_at: int
    taker_owner: str
    order_options: OrderOptions
    deal: Deal
    sent_at: int


class RfqCreated(TypedDict):
    rfq_id: str
    rfq_version: int
    terms: WireTerms
    request_id: str
    expires_at: int
    created_at: int
    order_options: OrderOptions


class RfqWinner(TypedDict):
    """`transaction_signature` is None until the winner's transaction is sent."""

    maker_owner: str
    price: str
    transaction_signature: str | None


class RfqLocked(TypedDict):
    type: Literal["locked"]
    at: int


class RfqAvailable(TypedDict):
    type: Literal["available"]
    reason: RfqAvailableAgainReason
    at: int


class RfqClosed(TypedDict):
    type: Literal["closed"]
    reason: RfqCloseReason
    winner: RfqWinner | None
    at: int


class RfqUpdate(TypedDict):
    rfq_id: str
    rfq_version: int
    state: RfqLocked | RfqAvailable | RfqClosed


class RfqSkipped(TypedDict):
    """An RFQ the venue did not send you because of a cap."""

    rfq_id: str
    market_pda: str
    quantity: str
    cap_detail: CapError


class ActiveRfqInfo(TypedDict):
    """An open RFQ. `Session.bind_rfq` needs its `market_descriptor` added."""

    rfq_id: str
    market_pda: str
    taker_owner: str
    terms: WireTerms
    quantity: str
    expires_at: int
    quotes_count: int
    best_price: str | None
    order_options: OrderOptions
    deal: Deal


class ActiveRfqs(TypedDict):
    request_id: str
    rfqs: list[ActiveRfqInfo]
    next_cursor: str | None


class MyActiveRfqInfo(TypedDict):
    rfq_id: str
    market_pda: str
    terms: WireTerms
    quantity: str
    expires_at: int
    state: Literal["active", "pending_signature", "enqueued"]
    locked_order_id: str | None
    quotes_count: int
    best_price: str | None


class MyActiveRfqs(TypedDict):
    request_id: str
    rfqs: list[MyActiveRfqInfo]
    next_cursor: str | None


class QuoteReceived(TypedDict):
    """A quote on your own RFQ. A positive `price` means you pay. `net_price` is for display."""

    rfq_id: str
    terms: WireTerms
    maker_owner: str
    price: str
    valid_until: int
    nonce: str
    order_id: str
    net_price: str


class QuotesUpdate(TypedDict):
    rfq_id: str
    quotes: list[QuoteReceived]


# Your quotes


class DistributedPosition(TypedDict):
    order: str
    position_pda: str
    quantity: str


class CapExceeded(TypedDict):
    cap_exceeded: CapError


class QuoteLocked(TypedDict):
    quote_locked: Literal["rfq_locked", "order_submitted"]


QuoteRejectReason = (
    Literal[
        "package_not_allowed",
        "package_invalid_strikes",
        "package_premium_invalid",
        "quote_identity_mismatch",
        "unauthorized",
        "invalid_strike",
        "market_expired",
        "quote_expiry_too_short",
        "invalid_signature",
        "maker_not_registered",
        "order_id_mismatch",
        "rfq_not_found",
        "rfq_not_active",
        "rfq_locked",
        "replaced_order_not_found",
        "invalid_valid_until",
        "duplicate_order_id",
        "rate_limited",
        "overloaded",
        "trading_paused",
        "internal_error",
    ]
    | CapExceeded
    | QuoteLocked
)


class QuoteLive(TypedDict):
    """Accepted, or ranked again."""

    type: Literal["live"]
    rfq_version: int
    is_best: bool
    best_price: str | None


class QuoteRefreshRequested(TypedDict):
    """The order ended. Send a new quote to stay in the RFQ."""

    type: Literal["refresh_requested"]
    rfq_version: int
    terms: WireTerms
    min_valid_until: int
    reason: QuoteExpiryReason


class QuoteSelected(TypedDict):
    """The taker picked the quote and has until the deadline to sign."""

    type: Literal["selected"]
    rfq_version: int
    taker_owner: str
    price: str
    quantity: str
    terms: WireTerms
    signature_deadline_at: int


class QuoteFilled(TypedDict):
    """The position is open on chain."""

    type: Literal["filled"]
    rfq_version: int
    market_pda: str
    terms: WireTerms
    taker_owner: str
    price: str
    quantity: str
    position_pda: str
    transaction_signature: str
    filled_at: int


class QuoteDistributed(TypedDict):
    """What a standing order auction quote has filled. `closed` means nothing more opens."""

    type: Literal["distributed"]
    positions: list[DistributedPosition]
    filled: str
    closed: bool


class QuoteRejected(TypedDict):
    """One submission was refused. An order that was already live or selected keeps its state."""

    type: Literal["rejected"]
    reason: QuoteRejectReason
    message: str


class QuoteExpired(TypedDict):
    type: Literal["expired"]
    rfq_version: int
    reason: QuoteExpiryReason


class QuoteReleased(TypedDict):
    """The quote was selected but the trade did not happen. The quote is gone."""

    type: Literal["released"]
    rfq_version: int
    reason: RfqAvailableAgainReason


class QuoteLost(TypedDict):
    type: Literal["lost"]
    rfq_version: int
    reason: RfqCloseReason


class QuoteCancelled(TypedDict):
    type: Literal["cancelled"]
    rfq_version: int
    reason: Literal["requested", "risk_check", "maker_disconnected", "replaced"]


QuoteState = (
    QuoteLive
    | QuoteRefreshRequested
    | QuoteSelected
    | QuoteFilled
    | QuoteDistributed
    | QuoteRejected
    | QuoteExpired
    | QuoteReleased
    | QuoteLost
    | QuoteCancelled
)


class QuoteUpdate(TypedDict):
    """A change to one of your quotes.

    Drop one only when its `rfq_version` is lower than what you hold for the RFQ.
    """

    rfq_id: str
    order_id: str
    state: QuoteState


class ActiveQuote(TypedDict):
    type: Literal["active"]
    rank: Literal["best", "outbid"]
    rfq_version: int


class HeldQuote(TypedDict):
    type: Literal["retained", "awaiting_signature", "executing"]
    rfq_version: int


class HistoricalQuote(TypedDict):
    type: Literal["historical"]
    status: Literal["submitted", "filled", "cancelled", "replaced", "expired", "lost"]


MakerQuoteState = ActiveQuote | HeldQuote | HistoricalQuote


class MakerQuoteInfo(TypedDict):
    """One of your quotes. `terms` are the taker's."""

    rfq_id: str
    order_id: str
    market_pda: str
    underlying_mint: str
    underlying_symbol: str
    underlying_decimals: int
    quote_mint: str
    quote_symbol: str
    quote_decimals: int
    terms: WireTerms
    price: str
    quantity: str
    valid_until: int
    state: MakerQuoteState
    created_at: int


class MyQuotes(TypedDict):
    request_id: str
    quotes: list[MakerQuoteInfo]
    next_cursor: str | None


class IndicativePricesRequest(TypedDict):
    """Asks a maker for prices without obligation. `side` is the taker's."""

    request_id: str
    market_descriptor: MarketDescriptor
    kind: OptionKind
    side: TakerSide
    strikes: list[str]


class IndicativeStrikePrice(TypedDict):
    strike: str
    price: str


class IndicativePricesResponse(TypedDict):
    """Copy `request_id`, `kind`, `side` and the market, and leave out what you do not price."""

    request_id: str
    market_pda: str
    kind: OptionKind
    side: TakerSide
    prices: list[IndicativeStrikePrice]


class NoData(TypedDict):
    type: Literal["no_data"]


class DataAge(TypedDict):
    type: Literal["fresh", "stale"]
    updated_at: int


class IndicativeStrikeBest(TypedDict):
    """The median of the makers' prices, or None while there is none."""

    strike: str
    price: str | None


class IndicativePrices(TypedDict):
    request_id: str
    market_pda: str
    kind: OptionKind
    side: TakerSide
    freshness: NoData | DataAge
    strikes: list[IndicativeStrikeBest]
    next_cursor: str | None


# Orders you accepted


class SponsoredTxToSign(TypedDict):
    """`VaultTrader.sign` checks and signs it."""

    order_id: str
    tx_base64: str
    last_valid_block_height: int
    signature_deadline_at: int


class OrderFailure(TypedDict):
    type: Literal[
        "rfq_closed",
        "unknown_order",
        "order_id_mismatch",
        "signature_timeout",
        "sponsored_tx_not_ready",
        "tx_build_failed",
        "order_already_submitted",
        "not_submitted",
        "expired",
        "rejected_on_chain",
        "settlement_failed",
    ]
    message: str


class OrderAccepted(TypedDict):
    type: Literal["accepted"]


class OrderSubmitted(TypedDict):
    type: Literal["submitted"]
    transaction_signature: str


class OrderConfirmed(TypedDict):
    type: Literal["confirmed"]
    position_pda: str


class OrderDistributed(TypedDict):
    type: Literal["distributed"]
    positions: list[DistributedPosition]
    filled: str
    closed: bool


class OrderFailed(TypedDict):
    type: Literal["failed"]
    reason: OrderFailure


class OrderUnresolved(TypedDict):
    """ "expired" is final. "unknown" does not prove that the order never executed."""

    type: Literal["pending", "expired", "unknown"]


class OrderUpdate(TypedDict):
    """A change to an order you accepted. "confirmed" and "failed" are final.

    Drop one only when its `order_version` is lower than what you hold.
    """

    order_id: str
    order_version: int
    state: OrderAccepted | OrderSubmitted | OrderConfirmed | OrderFailed


class OrderStatus(TypedDict):
    request_id: str
    order_id: str
    state: OrderConfirmed | OrderDistributed | OrderFailed | OrderUnresolved


# Vault swaps


class SwapQuote(TypedDict):
    """The `result` of the reply to a `SwapQuote` request. `VaultSwapper.sign` checks it."""

    type: Literal["swap_quote"]
    request_id: str
    execution_id: str
    mode: Literal["rebalance", "recovery", "closing"]
    tx_base64: str
    last_valid_block_height: int
    in_amount: str
    quoted_out_amount: str
    minimum_out_amount: str
    valid_until: int
    staging: Literal["none", "stage", "unstage"]


class SwapAmounts(TypedDict):
    amount_in: str
    amount_out: str


class SwapFailure(TypedDict):
    type: Literal["invalid_handoff", "market_unavailable", "submission_failed", "rejected_on_chain"]
    message: str


class SwapFinalized(TypedDict):
    """`amounts` is None until the venue has read them."""

    type: Literal["finalized"]
    signature: str
    slot: int
    amounts: SwapAmounts | None


class SwapFailed(TypedDict):
    """`transaction_signature` is None when the swap never reached the chain."""

    type: Literal["failed"]
    reason: SwapFailure
    transaction_signature: str | None


class SwapUnresolved(TypedDict):
    """ "expired" never landed. "unknown" does not prove that the swap never executed."""

    type: Literal["pending", "expired", "unknown"]


SwapExecutionState = SwapFinalized | SwapFailed | SwapUnresolved


class SwapStatus(TypedDict):
    request_id: str
    execution_id: str
    state: SwapExecutionState


class SwapSettled(TypedDict):
    vault_pda: str
    execution_id: str
    state: SwapExecutionState


class Accepted(TypedDict):
    type: Literal["accepted"]


class ChannelsChanged(TypedDict):
    type: Literal["subscribed", "unsubscribed"]
    channels: list[Channel]


class SwapSubmitted(TypedDict):
    type: Literal["swap_submitted"]
    execution_id: str


class Reply(TypedDict):
    """Answers the requests without an answer type of their own. `request` raises the errors."""

    request_id: str
    result: Accepted | ChannelsChanged | SwapQuote | SwapSubmitted


# Positions and trades


class PositionRevision(TypedDict):
    """The chain event a position was last read at. A higher one is newer."""

    slot: int
    transaction_index: int
    instruction_index: int


class Received(TypedDict):
    """Atoms of each mint you got at settlement."""

    underlying: str
    quote: str


class PhysicalSettlement(TypedDict):
    type: Literal["physical"]
    settlement_price: str
    is_otm: bool
    received: Received


class PlainSettlement(TypedDict):
    type: Literal["not_exercised", "cash"]
    settlement_price: str
    received: Received


class CollarSettlement(TypedDict):
    type: Literal["collar"]
    settlement_price: str
    zone: Literal["put", "between", "call"]
    received: Received


PositionSettlement = PhysicalSettlement | PlainSettlement | CollarSettlement


class PositionOpen(TypedDict):
    type: Literal["open", "funded"]


class PositionLiquidated(TypedDict):
    """An in the money option that was not funded."""

    type: Literal["liquidated"]
    settlement_price: str
    received: Received


class PositionSettled(TypedDict):
    type: Literal["settled"]
    settlement: PositionSettlement


class PendingPhysical(TypedDict):
    type: Literal["physical"]
    is_otm: bool


class PendingOther(TypedDict):
    type: Literal["liquidated", "not_exercised", "cash", "collar"]


class PositionTerminalPending(TypedDict):
    """It ended on chain and the venue has yet to finalize it."""

    type: Literal["terminal_pending"]
    slot: int
    outcome: PendingPhysical | PendingOther


PositionState = PositionOpen | PositionLiquidated | PositionSettled | PositionTerminalPending


class Collateral(TypedDict):
    type: Literal["underlying", "quote"]
    atoms: str


class PositionSide(TypedDict):
    """Your legs. `premium` is per unit and `premium_atoms` the total; positive when you paid."""

    terms: WireTerms
    premium: str
    premium_atoms: str
    collateral: Collateral


class UnderlyingPrice(TypedDict):
    price: str
    published_at: int


class PositionInfo(TypedDict):
    """A position from your side."""

    revision: PositionRevision
    pda: str
    market_pda: str
    underlying_mint: str
    underlying_symbol: str
    underlying_decimals: int
    quote_mint: str
    quote_symbol: str
    quote_decimals: int
    side: PositionSide
    state: PositionState
    quantity: str
    created_at: int
    expiry_ts: int
    underlying_price: UnderlyingPrice | None


class Positions(TypedDict):
    """What you hold as a taker."""

    request_id: str
    positions: list[PositionInfo]
    next_cursor: str | None


class UnrenderablePositionInfo(TypedDict):
    """A position the venue cannot describe yet; `missing` names the fields."""

    pda: str
    market_pda: str
    created_at: int
    missing: list[str]


class MakerPositions(TypedDict):
    request_id: str
    positions: list[PositionInfo]
    unrenderable: list[UnrenderablePositionInfo]
    next_cursor: str | None


class PositionUpdated(TypedDict):
    position: PositionInfo
    update_type: Literal["created", "funded", "liquidated", "settled"]


class DailyPositionPremium(TypedDict):
    day: str
    premium: str


class PositionSummaryInfo(TypedDict):
    """Your totals in atoms of one quote mint."""

    quote_mint: str
    quote_decimals: int
    premium_all_time: str
    premium_30d: str
    open_positions: int
    daily: list[DailyPositionPremium]
    realized_pnl: str
    settled_positions: int
    wins: int
    losses: int
    break_even: int
    premium_paid_all_time: str
    open_sold_positions: int
    open_sold_collateral: str
    open_sold_annualized_premium: str


class PositionSummary(TypedDict):
    request_id: str
    summaries: list[PositionSummaryInfo]
    next_cursor: str | None


class TradePending(TypedDict):
    type: Literal["pending"]


class MakerTradeInfo(TypedDict):
    """A quote of yours that filled. `terms` are the taker's."""

    id: str
    rfq_id: str
    market_pda: str
    underlying_mint: str
    underlying_symbol: str
    underlying_decimals: int
    quote_mint: str
    quote_symbol: str
    quote_decimals: int
    terms: WireTerms
    taker_owner: str
    quantity: str
    price: str
    transaction_signature: str
    position: TradePending | OrderConfirmed | OrderDistributed
    confirmed_at: int


class MyTrades(TypedDict):
    request_id: str
    trades: list[MakerTradeInfo]
    next_cursor: str | None


class TradeInfo(TypedDict):
    """A trade on the venue, with the taker's `terms`."""

    id: str
    market_pda: str
    terms: WireTerms
    quantity: str
    price: str
    taker_owner: str
    maker_pda: str
    transaction_signature: str
    executed_at: int


class TradeExecuted(TypedDict):
    trade: TradeInfo


# Tokens and markets


class PositionSizeRule(TypedDict):
    """Limits an RFQ's quantity, in atoms of the underlying."""

    min_size: str
    max_size: str
    step: str


class QuoteRole(TypedDict):
    type: Literal["quote"]


class UnderlyingRole(TypedDict):
    type: Literal["underlying"]
    size_rule: PositionSizeRule
    strike_tick: str
    quote_mints: list[str]


class PlainSchedule(TypedDict):
    type: Literal["unknown", "continuous"]


class PythSchedule(TypedDict):
    type: Literal["pyth"]
    spec: str


class SessionOpen(TypedDict):
    type: Literal["open"]
    closes_at: int


class SessionClosed(TypedDict):
    type: Literal["closed"]
    opens_at: int


class SessionWithoutTimes(TypedDict):
    type: Literal["continuous", "closed_indefinitely", "unknown"]


MarketSession = SessionOpen | SessionClosed | SessionWithoutTimes


class QuoteTokenFees(TypedDict):
    type: Literal["quote"]
    premium_bps: int
    volume_bps: int


class NoFees(TypedDict):
    """ "unavailable" is not a zero fee."""

    type: Literal["not_quote_token", "unavailable"]


class TokenDisplay(TypedDict):
    name: str
    logo_url: str
    asset_class: Literal["crypto", "stable", "stock", "commodity"]
    rank: int


class TokenInfo(TypedDict):
    mint: str
    symbol: str
    decimals: int
    oracle_feed_ids: list[str]
    role: QuoteRole | UnderlyingRole
    schedule: PlainSchedule | PythSchedule
    session: MarketSession
    protocol_fees: QuoteTokenFees | NoFees
    display: TokenDisplay | None


class Tokens(TypedDict):
    request_id: str
    tokens: list[TokenInfo]
    next_cursor: str | None


class MarketInfo(TypedDict):
    """`settlement_price` is None until the market is finalized."""

    shapes: WireShapes
    market_pda: str
    underlying_mint: str
    quote_mint: str
    expiry_ts: int
    status: Literal["active", "closed", "finalized"]
    settlement_price: str | None


class Markets(TypedDict):
    request_id: str
    markets: list[MarketInfo]
    next_cursor: str | None


class Snapshot(TypedDict):
    """The open markets, sent to a session that subscribes to "markets"."""

    markets: list[MarketInfo]


class MarketFinalized(TypedDict):
    market_pda: str
    settlement_price: str


class MakerMarketInfo(TypedDict):
    shapes: WireShapes
    market_pda: str
    underlying_mint: str
    quote_mint: str
    expiry_ts: int
    is_finalized: bool
    underlying_symbol: str
    quote_symbol: str


class MakerMarkets(TypedDict):
    request_id: str
    markets: list[MakerMarketInfo]
    next_cursor: str | None


class MarketDescriptorInfo(TypedDict):
    shapes: WireShapes
    market_descriptor: MarketDescriptor
    underlying_oracle_pda: str
    quote_oracle_pda: str
    underlying_decimals: int
    quote_decimals: int
    size_rule: PositionSizeRule
    underlying_symbol: str
    quote_symbol: str


class MarketDescriptors(TypedDict):
    request_id: str
    markets: list[MarketDescriptorInfo]
    next_cursor: str | None


class Expiries(TypedDict):
    request_id: str
    expiries_ts: list[int]
    next_cursor: str | None


class ReferenceChanged(TypedDict):
    """The token or market list changed. Read it again."""

    tokens_etag: str
    markets_etag: str


class MmSummary(TypedDict):
    """A maker's whole state. `next_cursor` is set when a list was cut off."""

    request_id: str
    maker_pda: str
    caps: MakerCapsSnapshot
    positions: list[PositionInfo]
    active_quotes: list[MakerQuoteInfo]
    markets: list[MakerMarketInfo]
    tokens: list[TokenInfo]
    computed_at: int
    unrenderable_positions: list[UnrenderablePositionInfo]
    next_cursor: str | None


class SubscriptionUpdated(TypedDict):
    """The whole subscription after a change of its mints or channels."""

    request_id: str
    channels: list[Channel]
    underlying_mints: MintScope
    quote_mints: MintScope


class Subscriptions(SubscriptionUpdated):
    next_cursor: str | None


class ProjectionCursor(TypedDict):
    """The last chain event the venue has read for a vault."""

    version: int
    slot: int
    transaction_index: int
    signature: str
    event_index: int


class VaultProjectionAdvanced(ProjectionCursor):
    vault_pda: str


class VaultCatalogChanged(TypedDict):
    """A vault was created, delegated again or closed."""

    vault_pda: str


# Requests. `request_id` is optional: `Session.request` makes one.


class Quote(TypedDict):
    """`RfqBinding.sign_quote` makes it."""

    rfq_id: str
    terms: WireTerms
    price: str
    valid_until: int
    nonce: str
    order_id: str
    signature: str


class RfqRequest(TypedDict):
    """Asks for quotes on what you want to get. `terms` is `Terms.to_wire()`."""

    request_id: NotRequired[str]
    market_pda: str
    terms: Mapping[str, Any]
    quantity: str
    timeout_seconds: int


class AcceptQuote(TypedDict):
    """Takes a `QuoteReceived`."""

    request_id: NotRequired[str]
    rfq_id: str
    maker_owner: str
    order_id: str


class SubmitSignedSponsoredTx(TypedDict):
    """`VaultTrader.sign` makes it."""

    request_id: NotRequired[str]
    order_id: str
    tx_base64: str


class CancelRfq(TypedDict):
    request_id: NotRequired[str]
    rfq_id: str


class GetOrderStatus(TypedDict):
    request_id: NotRequired[str]
    order_id: str


class SwapSubmit(TypedDict):
    """`VaultSwapper.sign` makes it."""

    request_id: NotRequired[str]
    execution_id: str
    signed_tx_base64: str


class GetSwapStatus(TypedDict):
    request_id: NotRequired[str]
    execution_id: str


class CheckQuote(TypedDict):
    """Tests a quote against your limits without sending it. `terms` is `Terms.to_wire()`."""

    request_id: NotRequired[str]
    market_pda: str
    quantity: str
    price: str
    terms: Mapping[str, Any]


class Subscribe(TypedDict):
    """Replaces the filters of the session and adds channels. `shapes` is `Shapes.to_wire()`."""

    request_id: NotRequired[str]
    shapes: WireShapes
    channels: list[Channel]
    underlying_mints: MintScope
    quote_mints: MintScope


class ChannelChange(TypedDict):
    """The data of an `Unsubscribe`, `AddChannels` or `RemoveChannels` request."""

    request_id: NotRequired[str]
    channels: list[Channel]


class MintChange(TypedDict):
    """The data of an `AddMints` or `RemoveMints` request, for a scope of "only"."""

    request_id: NotRequired[str]
    underlying_mints: list[str]
    quote_mints: list[str]


class FirstPage(TypedDict):
    type: Literal["start"]


class NextPage(TypedDict):
    type: Literal["after"]
    id: str


class Page(TypedDict):
    """One page of a list request. `Session.request_all` is the usual way to read a list: it needs
    neither `limit` nor `cursor` and reads every page.

    `Session.request` needs both. `limit` is 1 to 200.
    """

    request_id: NotRequired[str]
    limit: NotRequired[int]
    cursor: NotRequired[FirstPage | NextPage]


class GetPositions(Page):
    """The data of a `GetPositions` or `GetMakerPositions` request."""

    market_pda: Filter[str]
    underlying_mint: Filter[str]
    status: Filter[list[PositionStatus]]
    min_expiry_ts: int | None


class QuoteScope(TypedDict):
    type: Literal["live", "history"]


class GetMyQuotes(Page):
    scope: QuoteScope


class GetMyTrades(Page):
    market_pda: Filter[str]


class GetMarketDescriptors(Page):
    market_pda: Filter[str]


class GetMarketsForMaker(Page):
    underlying_mints: MintScope
    quote_mints: MintScope
    min_expiry_ts: int | None
    max_expiry_ts: int | None


class GetExpiries(Page):
    underlying_mint: Filter[str]
    quote_mint: Filter[str]


class GetTokenCaps(Page):
    include_markets: bool


class GetIndicativePrices(Page):
    market_pda: str
    kind: OptionKind
    side: TakerSide


# HTTP


class Venue(TypedDict):
    """The limits the venue checks. 0 quotes or RFQs is unlimited."""

    program_id: str
    min_quote_validity_seconds: int
    settlement_buffer_seconds: int
    quote_refresh_lead_seconds: int
    min_rfq_timeout_seconds: int
    max_rfq_timeout_seconds: int
    signature_timeout_seconds: int
    max_quotes_per_rfq: int
    max_active_rfqs_per_taker: int
    pre_expiry_cutoff_seconds: int
    max_page_size: int
    max_batch_quotes: int


class PlainCapitalStep(TypedDict):
    type: Literal[
        "none",
        "await_unstage",
        "compute_equity",
        "finalize_cycle",
        "unlock_manager_stake",
        "close_vault",
    ]


class ProcessCapitalRequests(TypedDict):
    type: Literal["process_deposits", "process_withdrawals"]
    count: int


class FinalizeShutdown(TypedDict):
    type: Literal["finalize_shutdown"]
    opens_at: int


NextCapitalStep = PlainCapitalStep | ProcessCapitalRequests | FinalizeShutdown


class VaultBalances(TypedDict):
    main: str
    second: str
    live_share_supply: str
    manager_stake_shares: str
    observed_at: int
    slot: int


class VaultStaging(TypedDict):
    """The first half of a swap that waits for the second."""

    mint: str
    from_leg: Literal["main", "second"]
    amount: str
    staged_at: int
    generation: int


class VaultTvl(TypedDict):
    """The equity in USD, with nine decimals."""

    value_1e9: str
    price_published_at: int


class WindowReturn(TypedDict):
    return_pct: float
    window_start_at: int
    window_end_at: int


VaultReturns = TypedDict(
    "VaultReturns",
    {
        "7d": WindowReturn | None,
        "30d": WindowReturn | None,
        "90d": WindowReturn | None,
        "all": WindowReturn | None,
    },
)


class VaultPerformance(TypedDict):
    """None where the vault's history is too short."""

    returns: VaultReturns
    apy_30d: float | None
    apy_90d: float | None
    max_drawdown_pct: float | None
    worst_cycle_return_pct: float | None
    losing_cycles: int | None
    cycles_completed: int


class PremiumFlow(TypedDict):
    received: str
    paid: str


class VaultPremium(TypedDict):
    quote_mint: str
    cycle: PremiumFlow
    generation: PremiumFlow


class VaultFees(TypedDict):
    management_fee_assessed: str
    performance_fee_assessed: str
    realized_fee_value: str


class VaultGeneration(TypedDict):
    """The results since the capital was last reset."""

    started_at: int | None
    premium: list[VaultPremium]
    fees: VaultFees
    depositors: int
    performance: VaultPerformance


class StatsNotIndexed(TypedDict):
    type: Literal["not_indexed"]


class StatsBehind(TypedDict):
    type: Literal["behind"]
    created_at: int


class StatsCurrent(TypedDict):
    type: Literal["current"]
    created_at: int
    computed_at: int
    generation: VaultGeneration | None


VaultStatsState = StatsNotIndexed | StatsBehind | StatsCurrent


class AprEstimate(TypedDict):
    """An assumption, not a result."""

    staking_apr_bps: int
    premium_apr_bps: int


class VaultFeatured(TypedDict):
    rank: int
    estimate: AprEstimate | None


class VaultMetadata(TypedDict):
    name: str
    curator: str | None
    strategy: str | None
    description: str | None
    website: str | None
    twitter: str | None
    logo_url: str | None
    featured: VaultFeatured | None


class VaultInfo(TypedDict):
    """A row of `GET /api/v1/vaults`. Amounts are atoms of the main mint."""

    vault_pda: str
    vault_id: str
    governance: str
    fee_recipient: str
    primary_delegate: str
    main_mint: str
    second_mint: str
    share_mint: str
    main_token_program: Literal["legacy_spl", "token_2022"]
    second_token_program: Literal["legacy_spl", "token_2022"]
    main_decimals: int
    second_decimals: int
    phase: Literal["idle", "active", "settling", "processing_capital"]
    safety: Literal["normal", "frozen", "emergency_unwind", "withdraw_only", "closing"]
    capabilities: int
    active_expiry_ts: int | None
    open_positions: int
    total_shares: str
    share_price: str
    equity: str
    capital_generation: int
    second_leg_generation: int
    accepting_deposits: bool
    equity_computed: bool
    pending_deposit_count: int
    pending_withdraw_count: int
    pending_deposit_amount: str
    pending_withdraw_shares: str
    performance_fee_bps: int
    management_fee_bps: int
    manager_stake_min_bps: int
    share_price_hwm: str
    last_hwm_update_at: int
    last_hwm_reset_at: int | None
    last_settlement_at: int
    cap_limit: str
    capital_fallback_delay_seconds: int
    next_capital_step: NextCapitalStep
    deposit_window_set_at: int | None
    balances: VaultBalances | None
    staging: VaultStaging | None
    staged_generation: int
    projection: ProjectionCursor
    tvl_usd: VaultTvl | None
    stats: VaultStatsState
    metadata: VaultMetadata | None


class CloseOpen(TypedDict):
    type: Literal["open"]


class CloseLiquidated(TypedDict):
    type: Literal["liquidated"]
    closed_at: int
    settlement_price: str
    received: Received


class CloseSettled(TypedDict):
    type: Literal["settled"]
    closed_at: int
    settlement: PositionSettlement


PositionClose = CloseOpen | CloseLiquidated | CloseSettled


class VaultPosition(TypedDict):
    """A row of `GET /api/v1/vaults/{vault}/positions`. `terms` are the vault's."""

    vault_pda: str
    position_pda: str
    order_id: str
    role: Literal["writer", "holder"]
    market_pda: str
    terms: WireTerms
    collateral: Collateral
    quantity: str
    premium_atoms: str
    counterparty_owner: str
    funded_amount: str | None
    status: PositionStatus
    close: PositionClose
    created_at: int
    acquired_at: int
    transaction_signature: str | None


class ExposureDecimals(TypedDict):
    underlying: int
    quote: int


class Moneyness(TypedDict):
    distance_pct: float
    itm: bool


class VaultExposurePosition(TypedDict):
    """None where the venue has no price. `intrinsic` is negative for a writer."""

    position_pda: str
    market_pda: str
    terms: WireTerms
    role: Literal["writer", "holder"]
    status: PositionStatus
    quantity: str
    expiry_ts: int
    underlying_mint: str
    quote_mint: str
    decimals: ExposureDecimals | None
    spot: UnderlyingPrice | None
    moneyness: Moneyness | None
    intrinsic: str | None


class VaultExposureTotal(TypedDict):
    quote_mint: str
    notional_at_strike: str | None
    outstanding_intrinsic: str | None


class VaultExposure(TypedDict):
    """`GET /api/v1/vaults/{vault}/exposure`: open positions at the oracle price."""

    vault_pda: str
    as_of: int
    positions: list[VaultExposurePosition]
    totals: list[VaultExposureTotal]
    next_cursor: str | None


class CycleRunning(TypedDict):
    type: Literal["running"]


class CyclePriced(TypedDict):
    type: Literal["priced"]
    share_price_end: str
    equity_end: str
    return_pct: float | None


class CycleFinished(TypedDict):
    type: Literal["finished"]
    finished_at: int
    share_price_end: str
    equity_end: str
    return_pct: float | None


CycleState = CycleRunning | CyclePriced | CycleFinished


class VaultCycle(TypedDict):
    """A row of `GET /api/v1/vaults/{vault}/cycles`."""

    cycle_number: int
    capital_generation: int | None
    expiry_ts: int
    started_at: int
    share_price_start: str
    equity_start: str
    state: CycleState
    positions_opened: int
    positions_settled: int
    performance_fee_assessed: str
    management_fee_assessed: str


class VaultDepositRequest(TypedDict):
    """A row of `GET /api/v1/vaults/{vault}/deposit-requests`."""

    wallet: str
    amount: str
    created_at: int
    transaction_signature: str | None


class VaultWithdrawRequest(TypedDict):
    """A row of `GET /api/v1/vaults/{vault}/withdraw-requests`."""

    wallet: str
    shares: str
    created_at: int
    transaction_signature: str | None


class RequestQueue(TypedDict, Generic[T]):
    """The first page of a queue. `total` is its whole length."""

    total: int
    requests: list[T]
    next_cursor: str | None


class HoldingFunding(TypedDict):
    mint: str
    amount: str


class UnfundedHolding(TypedDict):
    """A physical option the vault bought and has not funded."""

    position_pda: str
    order_id: str
    market_pda: str
    position_type: Literal["covered_call", "cash_secured_put"]
    strike: str
    quantity: str
    expiry_ts: int
    funding: HoldingFunding


class PendingVaultUpdate(TypedDict):
    """A queued governance change."""

    kind: Literal[
        "cap_limit", "fees", "hwm_reset", "capabilities", "governance_authority", "second_leg"
    ]
    activates_at: int


class VaultObligations(TypedDict):
    """`GET /api/v1/vaults/{vault}/obligations`: what the vault must still do."""

    vault_pda: str
    projection_version: int
    deposit_requests: RequestQueue[VaultDepositRequest]
    withdraw_requests: RequestQueue[VaultWithdrawRequest]
    unfunded_holdings: list[UnfundedHolding]
    pending_updates: list[PendingVaultUpdate]


class DirectSwapKind(TypedDict):
    type: Literal["rebalance", "recovery", "emergency_convert", "closing_convert"]
    direction: SwapDirectionName


class StagedSwapKind(TypedDict):
    type: Literal["stage", "unstage"]
    leg: Literal["main", "second"]
    mint: str
    generation: int


class VaultSwapRecord(TypedDict):
    """A row of `GET /api/v1/vaults/{vault}/swaps`."""

    id: str
    kind: DirectSwapKind | StagedSwapKind
    second_mint: str
    actor: str
    amount_in: str
    amount_out: str
    created_at: int
    transaction_signature: str
