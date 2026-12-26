package acta

import (
	"cmp"
	"encoding/json"
	"strconv"
	"strings"

	"github.com/gagliardetto/solana-go"
)

// Welcome is the server's answer to the login. Its QuoteWindow is what Session.Window returns.
type Welcome struct {
	ProtocolVersion     string `json:"protocol_version"`
	ServerVersion       string `json:"server_version"`
	MinSupportedVersion string `json:"min_supported_version"`
	// ServerNowAtMs is in milliseconds.
	ServerNowAtMs int64 `json:"server_now_at_ms"`
	QuoteWindow
	RateLimits RateLimits `json:"rate_limits"`
}

// RateLimits are the message budgets of a connection. LiquidityProvider replaces the others after
// the login of a maker or vault operator.
type RateLimits struct {
	Connection        RateLimit  `json:"connection"`
	Wallet            RateLimit  `json:"wallet"`
	Rfqs              RateLimit  `json:"rfqs"`
	Queries           RateLimit  `json:"queries"`
	LiquidityProvider *RateLimit `json:"liquidity_provider"`
}

// RateLimit allows Burst messages at once, refilled at PerSecond. PerSecond 0 is unlimited.
type RateLimit struct {
	PerSecond uint32 `json:"per_second"`
	Burst     uint32 `json:"burst"`
}

// AuthSuccess is the login of a maker.
type AuthSuccess struct {
	SessionID string   `json:"session_id"`
	ExpiresAt int64    `json:"expires_at"`
	Role      AuthRole `json:"role"`
}

// AuthRole is "maker" with its MakerPDA, or "taker".
type AuthRole struct {
	Type     string           `json:"type"`
	MakerPDA solana.PublicKey `json:"maker_pda"`
}

// VaultAuthSuccess is the login of a vault operator. OperatorKind is "delegate" or "governance".
type VaultAuthSuccess struct {
	VaultPDA     solana.PublicKey `json:"vault_pda"`
	Operator     solana.PublicKey `json:"operator"`
	OperatorKind string           `json:"operator_kind"`
}

// ServerError is the data of an Error frame. Data depends on Type; "Generic" has a code and message.
type ServerError struct {
	Type string          `json:"type"`
	Data json.RawMessage `json:"data"`
}

// QuoteUpdate is a change to one of your quotes. Drop one only when its State.RfqVersion is lower
// than what you hold for the RFQ.
type QuoteUpdate struct {
	RfqID   string     `json:"rfq_id"`
	OrderID string     `json:"order_id"`
	State   QuoteState `json:"state"`
}

// QuoteState is one of these, by Type. The other fields are zero.
//
//   - "live": RfqVersion, IsBest, BestPrice. It was accepted or ranked again.
//   - "selected": RfqVersion, TakerOwner, Price, Quantity, Terms, SignatureDeadlineAt. The taker
//     picked it and has until the deadline to sign.
//   - "filled": RfqVersion, MarketPDA, Terms, TakerOwner, Price, Quantity, PositionPDA,
//     TransactionSignature, FilledAt. The position is open on chain.
//   - "distributed": Positions, Filled, Closed. Fills of a standing order auction.
//   - "rejected": Reason, Message. It refuses one submission: an order that was already live or
//     selected keeps its state.
//   - "refresh_requested": RfqVersion, Terms, MinValidUntil, Reason. It ended; quote again.
//   - "expired", "released", "lost", "cancelled": RfqVersion, Reason. It ended.
type QuoteState struct {
	Type       string `json:"type"`
	RfqVersion uint64 `json:"rfq_version"`
	IsBest     bool   `json:"is_best"`
	// BestPrice is nil while the RFQ has no quote.
	BestPrice            *int64           `json:"best_price,string"`
	Terms                Terms            `json:"terms"`
	Price                int64            `json:"price,string"`
	Quantity             uint64           `json:"quantity,string"`
	TakerOwner           solana.PublicKey `json:"taker_owner"`
	SignatureDeadlineAt  int64            `json:"signature_deadline_at"`
	MarketPDA            solana.PublicKey `json:"market_pda"`
	PositionPDA          solana.PublicKey `json:"position_pda"`
	TransactionSignature string           `json:"transaction_signature"`
	FilledAt             int64            `json:"filled_at"`
	MinValidUntil        int64            `json:"min_valid_until"`
	Reason               QuoteReason      `json:"reason"`
	Message              string           `json:"message"`
	Distribution
}

// QuoteReason is why a quote ended or was refused, such as "expired" or "invalid_strike".
type QuoteReason struct {
	Code string
	// Cap is set when Code is "cap_exceeded".
	Cap *CapError
	// Locked is set when Code is "quote_locked": "rfq_locked" or "order_submitted".
	Locked string
}

func (r *QuoteReason) UnmarshalJSON(data []byte) error {
	code, detail, err := variant(data)
	*r = QuoteReason{Code: code}
	switch {
	case err != nil:
		return err
	case code == "cap_exceeded":
		return json.Unmarshal(detail, &r.Cap)
	case code == "quote_locked":
		return json.Unmarshal(detail, &r.Locked)
	}
	return nil
}

// CapError is a limit that stops a quote, such as "maker_notional_cap_exceeded". The fields that a
// Code does not have are zero. "caps_unavailable" is not a limit: try again.
type CapError struct {
	Code           string
	UnderlyingMint string
	QuoteMint      string
	MarketPDA      string
	Current        uint64
	Limit          uint64
	// Mint is the empty balance of "maker_balance_empty".
	Mint string
	// Available and Required are for "maker_insufficient_balance".
	Available uint64
	Required  uint64
}

func (c *CapError) UnmarshalJSON(data []byte) error {
	code, detail, err := variant(data)
	*c = CapError{Code: code}
	if err != nil || detail == nil {
		return err
	}
	var fields struct {
		UnderlyingMint string `json:"underlying_mint"`
		QuoteMint      string `json:"quote_mint"`
		MarketPDA      string `json:"market_pda"`
		Mint           string `json:"mint"`
		Current        count  `json:"current"`
		Limit          count  `json:"limit"`
		Available      count  `json:"available"`
		Required       count  `json:"required"`
	}
	if err := json.Unmarshal(detail, &fields); err != nil {
		return err
	}
	*c = CapError{
		code, fields.UnderlyingMint, fields.QuoteMint, fields.MarketPDA, uint64(fields.Current),
		uint64(fields.Limit), fields.Mint, uint64(fields.Available), uint64(fields.Required),
	}
	return nil
}

// count is a number, or a decimal string.
type count uint64

func (c *count) UnmarshalJSON(data []byte) error {
	value, err := strconv.ParseUint(strings.Trim(string(data), `"`), 10, 64)
	*c = count(value)
	return err
}

// variant splits "name" or {"name": detail}.
func variant(data []byte) (name string, detail json.RawMessage, err error) {
	if json.Unmarshal(data, &name) == nil {
		return name, nil, nil
	}
	var tagged map[string]json.RawMessage
	err = json.Unmarshal(data, &tagged)
	for name, detail = range tagged {
	}
	return name, detail, err
}

// Distribution is what a standing order auction quote has filled. Closed means nothing more opens.
type Distribution struct {
	Positions []DistributedPosition `json:"positions"`
	Filled    uint64                `json:"filled,string"`
	Closed    bool                  `json:"closed"`
}

// DistributedPosition is the position of one standing order.
type DistributedPosition struct {
	Order       solana.PublicKey `json:"order"`
	PositionPDA solana.PublicKey `json:"position_pda"`
	Quantity    uint64           `json:"quantity,string"`
}

// QuoteReceived is a quote on your own RFQ. A positive Price means you pay. NetPrice is your side
// after the protocol fee, for display.
type QuoteReceived struct {
	RfqID      string           `json:"rfq_id"`
	Terms      Terms            `json:"terms"`
	MakerOwner solana.PublicKey `json:"maker_owner"`
	Price      int64            `json:"price,string"`
	ValidUntil int64            `json:"valid_until"`
	Nonce      uint64           `json:"nonce,string"`
	OrderID    string           `json:"order_id"`
	NetPrice   int64            `json:"net_price,string"`
}

// QuotesUpdate is every live quote on your own RFQ.
type QuotesUpdate struct {
	RfqID  string          `json:"rfq_id"`
	Quotes []QuoteReceived `json:"quotes"`
}

// RfqCreated names the RFQ that an RfqRequest opened. It always arrives as an event; the venue also
// sends a Reply, in either order.
type RfqCreated struct {
	RfqID        string       `json:"rfq_id"`
	RfqVersion   uint64       `json:"rfq_version"`
	Terms        Terms        `json:"terms"`
	RequestID    string       `json:"request_id"`
	ExpiresAt    int64        `json:"expires_at"`
	CreatedAt    int64        `json:"created_at"`
	OrderOptions OrderOptions `json:"order_options"`
}

// RfqUpdate is a change to an RFQ you quoted or created.
type RfqUpdate struct {
	RfqID      string   `json:"rfq_id"`
	RfqVersion uint64   `json:"rfq_version"`
	State      RfqState `json:"state"`
}

// RfqState is "locked" on a selected quote, "available" again with a Reason, or "closed" with a
// Reason and, when a quote won, its Winner.
type RfqState struct {
	Type   string     `json:"type"`
	At     int64      `json:"at"`
	Reason string     `json:"reason"`
	Winner *RfqWinner `json:"winner"`
}

// RfqWinner is the quote that won. TransactionSignature is nil until its transaction is sent.
type RfqWinner struct {
	MakerOwner           solana.PublicKey `json:"maker_owner"`
	Price                int64            `json:"price,string"`
	TransactionSignature *string          `json:"transaction_signature"`
}

// RfqSkipped is an RFQ the venue did not send you because of a cap.
type RfqSkipped struct {
	RfqID     string           `json:"rfq_id"`
	MarketPDA solana.PublicKey `json:"market_pda"`
	Quantity  uint64           `json:"quantity,string"`
	CapDetail CapError         `json:"cap_detail"`
}

// ActiveRfqs answers GetActiveRfqs.
type ActiveRfqs struct {
	RequestID  string      `json:"request_id"`
	Rfqs       []ActiveRfq `json:"rfqs"`
	NextCursor *string     `json:"next_cursor"`
}

// ActiveRfq is an open RFQ and its best quote so far.
type ActiveRfq struct {
	ActiveRfqInfo
	QuotesCount uint32 `json:"quotes_count"`
	BestPrice   *int64 `json:"best_price,string"`
}

// MyActiveRfqs answers GetMyActiveRfqs.
type MyActiveRfqs struct {
	RequestID  string            `json:"request_id"`
	Rfqs       []MyActiveRfqInfo `json:"rfqs"`
	NextCursor *string           `json:"next_cursor"`
}

// MyActiveRfqInfo is one of your own open RFQs. State is "active", "pending_signature" or
// "enqueued"; LockedOrderID is the quote you accepted.
type MyActiveRfqInfo struct {
	RfqID         string           `json:"rfq_id"`
	MarketPDA     solana.PublicKey `json:"market_pda"`
	Terms         Terms            `json:"terms"`
	Quantity      uint64           `json:"quantity,string"`
	ExpiresAt     int64            `json:"expires_at"`
	State         string           `json:"state"`
	LockedOrderID *string          `json:"locked_order_id"`
	QuotesCount   uint32           `json:"quotes_count"`
	BestPrice     *int64           `json:"best_price,string"`
}

// IndicativePricesRequest asks a maker for prices without obligation. Side is the taker's: "buy" or
// "sell".
type IndicativePricesRequest struct {
	RequestID        string           `json:"request_id"`
	MarketDescriptor MarketDescriptor `json:"market_descriptor"`
	Kind             LegKind          `json:"kind"`
	Side             string           `json:"side"`
	Strikes          Strikes          `json:"strikes"`
}

// Strikes are prices of the underlying with nine decimals.
type Strikes []uint64

func (s Strikes) MarshalJSON() ([]byte, error) {
	texts := make([]string, len(s))
	for i, strike := range s {
		texts[i] = strconv.FormatUint(strike, 10)
	}
	return json.Marshal(texts)
}

func (s *Strikes) UnmarshalJSON(data []byte) error {
	var values []count
	if err := json.Unmarshal(data, &values); err != nil {
		return err
	}
	*s = make(Strikes, len(values))
	for i, value := range values {
		(*s)[i] = uint64(value)
	}
	return nil
}

// IndicativePricesResponse answers an IndicativePricesRequest. Copy its RequestID, Kind, Side and
// market, and leave out the strikes you do not price.
type IndicativePricesResponse struct {
	RequestID string                  `json:"request_id"`
	MarketPDA solana.PublicKey        `json:"market_pda"`
	Kind      LegKind                 `json:"kind"`
	Side      string                  `json:"side"`
	Prices    []IndicativeStrikePrice `json:"prices"`
}

// IndicativeStrikePrice is a price per unit of the underlying, both with nine decimals.
type IndicativeStrikePrice struct {
	Strike uint64 `json:"strike,string"`
	Price  uint64 `json:"price,string"`
}

// IndicativePrices answers GetIndicativePrices.
type IndicativePrices struct {
	RequestID  string                 `json:"request_id"`
	MarketPDA  solana.PublicKey       `json:"market_pda"`
	Kind       LegKind                `json:"kind"`
	Side       string                 `json:"side"`
	Freshness  IndicativeFreshness    `json:"freshness"`
	Strikes    []IndicativeStrikeBest `json:"strikes"`
	NextCursor *string                `json:"next_cursor"`
}

// IndicativeFreshness is "no_data", or "fresh" or "stale" with UpdatedAt.
type IndicativeFreshness struct {
	Type      string `json:"type"`
	UpdatedAt int64  `json:"updated_at"`
}

// IndicativeStrikeBest is the median of the makers' prices, or nil while there is none.
type IndicativeStrikeBest struct {
	Strike uint64  `json:"strike,string"`
	Price  *uint64 `json:"price,string"`
}

// OrderUpdate is a change to an order you accepted. Drop one only when its OrderVersion is lower
// than what you hold. State is "accepted", "submitted" with TransactionSignature, "confirmed" with
// PositionPDA, or "failed" with Reason; the last two are final.
type OrderUpdate struct {
	OrderID      string     `json:"order_id"`
	OrderVersion uint64     `json:"order_version"`
	State        OrderState `json:"state"`
}

// OrderStatus answers GetOrderStatus. State is "pending", "confirmed" with PositionPDA,
// "distributed" with its Distribution, "failed" with Reason, "expired" or "unknown". "expired" is
// final. "unknown" does not prove that the order never executed.
type OrderStatus struct {
	RequestID string     `json:"request_id"`
	OrderID   string     `json:"order_id"`
	State     OrderState `json:"state"`
}

// OrderState is described at OrderUpdate and OrderStatus.
type OrderState struct {
	Type                 string           `json:"type"`
	TransactionSignature string           `json:"transaction_signature"`
	PositionPDA          solana.PublicKey `json:"position_pda"`
	Reason               Failure          `json:"reason"`
	Distribution
}

// Failure is why an order or a swap failed: a Type to act on, such as "expired" or
// "rejected_on_chain", and a text.
type Failure struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

// SponsoredTxToSign is the transaction of a quote you accepted. Pass its ServedTransaction to
// VaultTrader.Sign.
type SponsoredTxToSign struct {
	ServedTransaction
	LastValidBlockHeight uint64 `json:"last_valid_block_height"`
}

// Reply answers the requests that have no answer type of their own. Session.Request returns a
// Result of type "error" as a RequestError.
type Reply struct {
	RequestID string      `json:"request_id"`
	Result    ReplyResult `json:"result"`
}

// ReplyResult is "accepted", "subscribed" or "unsubscribed" with Channels, "swap_quote" with its
// SwapQuote and LastValidBlockHeight, or "swap_submitted" with ExecutionID.
type ReplyResult struct {
	Type     string   `json:"type"`
	Channels []string `json:"channels"`
	SwapQuote
	LastValidBlockHeight uint64 `json:"last_valid_block_height"`
}

// SwapStatus answers GetSwapStatus.
type SwapStatus struct {
	RequestID   string             `json:"request_id"`
	ExecutionID string             `json:"execution_id"`
	State       SwapExecutionState `json:"state"`
}

// SwapSettled is the end of a swap of your vault.
type SwapSettled struct {
	VaultPDA    solana.PublicKey   `json:"vault_pda"`
	ExecutionID string             `json:"execution_id"`
	State       SwapExecutionState `json:"state"`
}

// SwapExecutionState is one of these, by Type.
//
//   - "pending": the outcome is open.
//   - "finalized": Signature, Slot, and Amounts once the venue has read them.
//   - "failed": Reason, and TransactionSignature when the swap reached the chain.
//   - "expired": it never landed.
//   - "unknown": the venue does not know this swap, which does not prove that it never executed.
type SwapExecutionState struct {
	Type                 string       `json:"type"`
	Signature            string       `json:"signature"`
	Slot                 uint64       `json:"slot"`
	Amounts              *SwapAmounts `json:"amounts"`
	Reason               Failure      `json:"reason"`
	TransactionSignature *string      `json:"transaction_signature"`
}

type SwapAmounts struct {
	AmountIn  uint64 `json:"amount_in,string"`
	AmountOut uint64 `json:"amount_out,string"`
}

// Positions answers GetPositions: what you hold as a taker.
type Positions struct {
	RequestID  string         `json:"request_id"`
	Positions  []PositionInfo `json:"positions"`
	NextCursor *string        `json:"next_cursor"`
}

// MakerPositions answers GetMakerPositions. Unrenderable are positions the venue cannot describe
// yet.
type MakerPositions struct {
	RequestID    string                     `json:"request_id"`
	Positions    []PositionInfo             `json:"positions"`
	Unrenderable []UnrenderablePositionInfo `json:"unrenderable"`
	NextCursor   *string                    `json:"next_cursor"`
}

// UnrenderablePositionInfo names the fields the venue is missing.
type UnrenderablePositionInfo struct {
	PDA       solana.PublicKey `json:"pda"`
	MarketPDA solana.PublicKey `json:"market_pda"`
	CreatedAt int64            `json:"created_at"`
	Missing   []string         `json:"missing"`
}

// PositionUpdated is a change to one of your positions. UpdateType is "created", "funded",
// "liquidated" or "settled".
type PositionUpdated struct {
	Position   PositionInfo `json:"position"`
	UpdateType string       `json:"update_type"`
}

// PositionInfo is a position from your side.
type PositionInfo struct {
	Revision           PositionRevision `json:"revision"`
	PDA                solana.PublicKey `json:"pda"`
	MarketPDA          solana.PublicKey `json:"market_pda"`
	UnderlyingMint     solana.PublicKey `json:"underlying_mint"`
	UnderlyingSymbol   string           `json:"underlying_symbol"`
	UnderlyingDecimals uint8            `json:"underlying_decimals"`
	QuoteMint          solana.PublicKey `json:"quote_mint"`
	QuoteSymbol        string           `json:"quote_symbol"`
	QuoteDecimals      uint8            `json:"quote_decimals"`
	Side               PositionSide     `json:"side"`
	State              PositionState    `json:"state"`
	Quantity           uint64           `json:"quantity,string"`
	CreatedAt          int64            `json:"created_at"`
	ExpiryTS           int64            `json:"expiry_ts"`
	// UnderlyingPrice is nil while the venue has no oracle price.
	UnderlyingPrice *UnderlyingPrice `json:"underlying_price"`
}

// PositionRevision is the chain event a position was last read at. A higher one is newer.
type PositionRevision struct {
	Slot             uint64 `json:"slot"`
	TransactionIndex uint32 `json:"transaction_index"`
	InstructionIndex uint16 `json:"instruction_index"`
}

// PositionSide is your legs and what you gave for them. Premium is per unit with nine decimals and
// PremiumAtoms is the total of the quote mint; both are positive when you paid.
type PositionSide struct {
	Terms        Terms      `json:"terms"`
	Premium      int64      `json:"premium,string"`
	PremiumAtoms int64      `json:"premium_atoms,string"`
	Collateral   Collateral `json:"collateral"`
}

// Collateral is Atoms of the "underlying" or the "quote" mint.
type Collateral struct {
	Type  string `json:"type"`
	Atoms uint64 `json:"atoms,string"`
}

// UnderlyingPrice is in the quote token, with nine decimals.
type UnderlyingPrice struct {
	Price       uint64 `json:"price,string"`
	PublishedAt int64  `json:"published_at"`
}

// PositionState is one of these, by Type.
//
//   - "open", "funded"
//   - "liquidated": SettlementPrice, Received. An in the money option that was not funded.
//   - "settled": Settlement.
//   - "terminal_pending": Slot, Outcome. It ended on chain and the venue has yet to finalize it.
type PositionState struct {
	Type            string             `json:"type"`
	SettlementPrice uint64             `json:"settlement_price,string"`
	Received        Received           `json:"received"`
	Settlement      PositionSettlement `json:"settlement"`
	Slot            uint64             `json:"slot"`
	Outcome         PendingOutcome     `json:"outcome"`
}

// PositionSettlement is "physical" with IsOTM, "not_exercised", "cash", or "collar" with Zone:
// "put", "between" or "call".
type PositionSettlement struct {
	Type            string   `json:"type"`
	SettlementPrice uint64   `json:"settlement_price,string"`
	Received        Received `json:"received"`
	IsOTM           bool     `json:"is_otm"`
	Zone            string   `json:"zone"`
}

// PendingOutcome is "liquidated", "physical" with IsOTM, "not_exercised", "cash" or "collar".
type PendingOutcome struct {
	Type  string `json:"type"`
	IsOTM bool   `json:"is_otm"`
}

// Received is the atoms of each mint you got at settlement.
type Received struct {
	Underlying uint64 `json:"underlying,string"`
	Quote      uint64 `json:"quote,string"`
}

// PositionSummary answers GetPositionSummary.
type PositionSummary struct {
	RequestID  string                `json:"request_id"`
	Summaries  []PositionSummaryInfo `json:"summaries"`
	NextCursor *string               `json:"next_cursor"`
}

// PositionSummaryInfo is your totals in atoms of one quote mint.
type PositionSummaryInfo struct {
	QuoteMint                 solana.PublicKey       `json:"quote_mint"`
	QuoteDecimals             uint8                  `json:"quote_decimals"`
	PremiumAllTime            uint64                 `json:"premium_all_time,string"`
	Premium30d                uint64                 `json:"premium_30d,string"`
	OpenPositions             uint64                 `json:"open_positions"`
	Daily                     []DailyPositionPremium `json:"daily"`
	RealizedPnl               int64                  `json:"realized_pnl,string"`
	SettledPositions          uint64                 `json:"settled_positions"`
	Wins                      uint64                 `json:"wins"`
	Losses                    uint64                 `json:"losses"`
	BreakEven                 uint64                 `json:"break_even"`
	PremiumPaidAllTime        uint64                 `json:"premium_paid_all_time,string"`
	OpenSoldPositions         uint64                 `json:"open_sold_positions"`
	OpenSoldCollateral        uint64                 `json:"open_sold_collateral,string"`
	OpenSoldAnnualizedPremium uint64                 `json:"open_sold_annualized_premium,string"`
}

type DailyPositionPremium struct {
	Day     string `json:"day"`
	Premium uint64 `json:"premium,string"`
}

// MyQuotes answers GetMyQuotes.
type MyQuotes struct {
	RequestID  string           `json:"request_id"`
	Quotes     []MakerQuoteInfo `json:"quotes"`
	NextCursor *string          `json:"next_cursor"`
}

// MakerQuoteInfo is one of your quotes. Terms are the taker's.
type MakerQuoteInfo struct {
	RfqID              string           `json:"rfq_id"`
	OrderID            string           `json:"order_id"`
	MarketPDA          solana.PublicKey `json:"market_pda"`
	UnderlyingMint     solana.PublicKey `json:"underlying_mint"`
	UnderlyingSymbol   string           `json:"underlying_symbol"`
	UnderlyingDecimals uint8            `json:"underlying_decimals"`
	QuoteMint          solana.PublicKey `json:"quote_mint"`
	QuoteSymbol        string           `json:"quote_symbol"`
	QuoteDecimals      uint8            `json:"quote_decimals"`
	Terms              Terms            `json:"terms"`
	Price              int64            `json:"price,string"`
	Quantity           uint64           `json:"quantity,string"`
	ValidUntil         int64            `json:"valid_until"`
	State              MakerQuoteState  `json:"state"`
	CreatedAt          int64            `json:"created_at"`
}

// MakerQuoteState is "active" with Rank "best" or "outbid", "retained", "awaiting_signature" or
// "executing", each with RfqVersion, or "historical" with Status: "submitted", "filled",
// "cancelled", "replaced", "expired" or "lost".
type MakerQuoteState struct {
	Type       string `json:"type"`
	RfqVersion uint64 `json:"rfq_version"`
	Rank       string `json:"rank"`
	Status     string `json:"status"`
}

// MyTrades answers GetMyTrades.
type MyTrades struct {
	RequestID  string           `json:"request_id"`
	Trades     []MakerTradeInfo `json:"trades"`
	NextCursor *string          `json:"next_cursor"`
}

// MakerTradeInfo is a quote of yours that filled. Terms are the taker's.
type MakerTradeInfo struct {
	ID                   string           `json:"id"`
	RfqID                string           `json:"rfq_id"`
	MarketPDA            solana.PublicKey `json:"market_pda"`
	UnderlyingMint       solana.PublicKey `json:"underlying_mint"`
	UnderlyingSymbol     string           `json:"underlying_symbol"`
	UnderlyingDecimals   uint8            `json:"underlying_decimals"`
	QuoteMint            solana.PublicKey `json:"quote_mint"`
	QuoteSymbol          string           `json:"quote_symbol"`
	QuoteDecimals        uint8            `json:"quote_decimals"`
	Terms                Terms            `json:"terms"`
	TakerOwner           solana.PublicKey `json:"taker_owner"`
	Quantity             uint64           `json:"quantity,string"`
	Price                int64            `json:"price,string"`
	TransactionSignature string           `json:"transaction_signature"`
	Position             TradePosition    `json:"position"`
	ConfirmedAt          int64            `json:"confirmed_at"`
}

// TradePosition is "pending", "confirmed" with PositionPDA, or "distributed" with its Distribution.
type TradePosition struct {
	Type        string           `json:"type"`
	PositionPDA solana.PublicKey `json:"position_pda"`
	Distribution
}

// TradeExecuted is a trade on the venue.
type TradeExecuted struct {
	Trade TradeInfo `json:"trade"`
}

// TradeInfo has the taker's Terms. A positive Price means the taker paid.
type TradeInfo struct {
	ID                   string           `json:"id"`
	MarketPDA            solana.PublicKey `json:"market_pda"`
	Terms                Terms            `json:"terms"`
	Quantity             uint64           `json:"quantity,string"`
	Price                int64            `json:"price,string"`
	TakerOwner           solana.PublicKey `json:"taker_owner"`
	MakerPDA             solana.PublicKey `json:"maker_pda"`
	TransactionSignature string           `json:"transaction_signature"`
	ExecutedAt           int64            `json:"executed_at"`
}

// MmSummary answers GetMmSummary: a maker's whole state. NextCursor is set when a list was cut off.
type MmSummary struct {
	RequestID             string                     `json:"request_id"`
	MakerPDA              solana.PublicKey           `json:"maker_pda"`
	Caps                  MakerCapsSnapshot          `json:"caps"`
	Positions             []PositionInfo             `json:"positions"`
	ActiveQuotes          []MakerQuoteInfo           `json:"active_quotes"`
	Markets               []MakerMarketInfo          `json:"markets"`
	Tokens                []TokenInfo                `json:"tokens"`
	ComputedAt            int64                      `json:"computed_at"`
	UnrenderablePositions []UnrenderablePositionInfo `json:"unrenderable_positions"`
	NextCursor            *string                    `json:"next_cursor"`
}

// MyCaps answers GetMyCaps.
type MyCaps struct {
	RequestID string `json:"request_id"`
	MakerCapsSnapshot
	NextCursor *string `json:"next_cursor"`
}

// MakerCapsUpdated is your new limits. Reason is "lifecycle", after a position ended, or "policy".
type MakerCapsUpdated struct {
	CapsSnapshot MakerCapsSnapshot `json:"caps_snapshot"`
	Reason       string            `json:"reason"`
}

// MakerCapsSnapshot is your limits and what you use of them. A Max of 0 is unlimited.
type MakerCapsSnapshot struct {
	Positions        MakerPositionCapInfo    `json:"positions"`
	Notional         []MakerNotionalCapInfo  `json:"notional"`
	Balances         []MakerBalanceCapInfo   `json:"balances"`
	QuoteLiabilities []QuoteLiabilityCapInfo `json:"quote_liabilities"`
}

type MakerPositionCapInfo struct {
	Used uint32 `json:"used"`
	Max  uint32 `json:"max"`
}

type MakerNotionalCapInfo struct {
	UnderlyingMint solana.PublicKey `json:"underlying_mint"`
	Symbol         string           `json:"symbol"`
	Used           uint64           `json:"used,string"`
	Max            uint64           `json:"max,string"`
}

// MakerBalanceCapInfo is your balance at the venue. New quotes may use Available.
type MakerBalanceCapInfo struct {
	Mint      solana.PublicKey `json:"mint"`
	Symbol    string           `json:"symbol"`
	Decimals  uint8            `json:"decimals"`
	Deposited uint64           `json:"deposited,string"`
	Committed uint64           `json:"committed,string"`
	Available uint64           `json:"available,string"`
}

// QuoteLiabilityCapInfo is the cash settled liability in one quote mint.
type QuoteLiabilityCapInfo struct {
	QuoteMint solana.PublicKey `json:"quote_mint"`
	Symbol    string           `json:"symbol"`
	Used      uint64           `json:"used,string"`
	Max       uint64           `json:"max,string"`
}

// TokenCaps answers GetTokenCaps: the venue's own limits. A Max of 0 is unlimited.
type TokenCaps struct {
	RequestID        string                  `json:"request_id"`
	Tokens           []TokenCapInfo          `json:"tokens"`
	Markets          []MarketCapInfo         `json:"markets"`
	Quotes           []QuoteCapInfo          `json:"quotes"`
	QuoteLiabilities []QuoteLiabilityCapInfo `json:"quote_liabilities"`
	NextCursor       *string                 `json:"next_cursor"`
}

type TokenCapInfo struct {
	UnderlyingMint solana.PublicKey `json:"underlying_mint"`
	Symbol         string           `json:"symbol"`
	Used           uint64           `json:"used,string"`
	Max            uint64           `json:"max,string"`
	Utilization    float64          `json:"utilization"`
}

type MarketCapInfo struct {
	MarketPDA   solana.PublicKey `json:"market_pda"`
	Used        uint64           `json:"used,string"`
	Max         uint64           `json:"max,string"`
	Utilization float64          `json:"utilization"`
}

type QuoteCapInfo struct {
	QuoteMint   solana.PublicKey `json:"quote_mint"`
	Symbol      string           `json:"symbol"`
	Used        uint64           `json:"used,string"`
	Max         uint64           `json:"max,string"`
	Utilization float64          `json:"utilization"`
}

// QuoteCheck answers CheckQuote.
type QuoteCheck struct {
	RequestID string       `json:"request_id"`
	Verdict   QuoteVerdict `json:"verdict"`
}

// QuoteVerdict is "admissible", or "rejected" with CapDetail. It is advice and reserves nothing.
type QuoteVerdict struct {
	Type      string    `json:"type"`
	CapDetail *CapError `json:"cap_detail"`
}

// Tokens answers GetTokens.
type Tokens struct {
	RequestID  string      `json:"request_id"`
	Tokens     []TokenInfo `json:"tokens"`
	NextCursor *string     `json:"next_cursor"`
}

type TokenInfo struct {
	Mint          solana.PublicKey  `json:"mint"`
	Symbol        string            `json:"symbol"`
	Decimals      uint8             `json:"decimals"`
	OracleFeedIDs []string          `json:"oracle_feed_ids"`
	Role          TokenRole         `json:"role"`
	Schedule      TradingSchedule   `json:"schedule"`
	Session       MarketSession     `json:"session"`
	ProtocolFees  TokenProtocolFees `json:"protocol_fees"`
	// Display is nil until Acta describes the token.
	Display *TokenDisplay `json:"display"`
}

// TokenRole is "quote", or "underlying" with the other fields.
type TokenRole struct {
	Type       string             `json:"type"`
	SizeRule   PositionSizeRule   `json:"size_rule"`
	StrikeTick uint64             `json:"strike_tick,string"`
	QuoteMints []solana.PublicKey `json:"quote_mints"`
}

// PositionSizeRule limits an RFQ's quantity, in atoms of the underlying.
type PositionSizeRule struct {
	MinSize uint64 `json:"min_size,string"`
	MaxSize uint64 `json:"max_size,string"`
	Step    uint64 `json:"step,string"`
}

// TradingSchedule is "unknown", "continuous", or "pyth" with Pyth's schedule text in Spec.
type TradingSchedule struct {
	Type string `json:"type"`
	Spec string `json:"spec"`
}

// MarketSession is whether the price feed trades now: "continuous", "open" with ClosesAt, "closed"
// with OpensAt, "closed_indefinitely" or "unknown".
type MarketSession struct {
	Type     string `json:"type"`
	ClosesAt int64  `json:"closes_at"`
	OpensAt  int64  `json:"opens_at"`
}

// TokenProtocolFees is "quote" with the FeeRates of markets quoted in the token, "not_quote_token",
// or "unavailable", which is not a zero fee.
type TokenProtocolFees struct {
	Type string `json:"type"`
	FeeRates
}

// TokenDisplay is how to show a token. AssetClass is "crypto", "stable", "stock" or "commodity".
type TokenDisplay struct {
	Name       string `json:"name"`
	LogoURL    string `json:"logo_url"`
	AssetClass string `json:"asset_class"`
	Rank       uint32 `json:"rank"`
}

// Markets answers GetMarkets.
type Markets struct {
	RequestID  string       `json:"request_id"`
	Markets    []MarketInfo `json:"markets"`
	NextCursor *string      `json:"next_cursor"`
}

// Snapshot is the open markets, sent to a session that subscribes to "markets".
type Snapshot struct {
	Markets []MarketInfo `json:"markets"`
}

// MarketInfo is a market and the packages it trades. Status is "active", "closed" or "finalized".
type MarketInfo struct {
	Shapes         Shapes           `json:"shapes"`
	MarketPDA      solana.PublicKey `json:"market_pda"`
	UnderlyingMint solana.PublicKey `json:"underlying_mint"`
	QuoteMint      solana.PublicKey `json:"quote_mint"`
	ExpiryTS       int64            `json:"expiry_ts"`
	Status         string           `json:"status"`
	// SettlementPrice is nil until the market is finalized.
	SettlementPrice *uint64 `json:"settlement_price,string"`
}

// MarketFinalized is the settlement price of an expired market.
type MarketFinalized struct {
	MarketPDA       solana.PublicKey `json:"market_pda"`
	SettlementPrice uint64           `json:"settlement_price,string"`
}

// MakerMarkets answers GetMarketsForMaker.
type MakerMarkets struct {
	RequestID  string            `json:"request_id"`
	Markets    []MakerMarketInfo `json:"markets"`
	NextCursor *string           `json:"next_cursor"`
}

type MakerMarketInfo struct {
	Shapes           Shapes           `json:"shapes"`
	MarketPDA        solana.PublicKey `json:"market_pda"`
	UnderlyingMint   solana.PublicKey `json:"underlying_mint"`
	QuoteMint        solana.PublicKey `json:"quote_mint"`
	ExpiryTS         int64            `json:"expiry_ts"`
	IsFinalized      bool             `json:"is_finalized"`
	UnderlyingSymbol string           `json:"underlying_symbol"`
	QuoteSymbol      string           `json:"quote_symbol"`
}

// MarketDescriptors answers GetMarketDescriptors.
type MarketDescriptors struct {
	RequestID  string          `json:"request_id"`
	Markets    []MarketDetails `json:"markets"`
	NextCursor *string         `json:"next_cursor"`
}

// MarketDetails is a MarketDescriptorInfo with what the market trades and its oracles.
type MarketDetails struct {
	MarketDescriptorInfo
	Shapes              Shapes           `json:"shapes"`
	UnderlyingOraclePDA solana.PublicKey `json:"underlying_oracle_pda"`
	QuoteOraclePDA      solana.PublicKey `json:"quote_oracle_pda"`
	SizeRule            PositionSizeRule `json:"size_rule"`
	UnderlyingSymbol    string           `json:"underlying_symbol"`
	QuoteSymbol         string           `json:"quote_symbol"`
}

// Expiries answers GetExpiries.
type Expiries struct {
	RequestID  string  `json:"request_id"`
	ExpiriesTS []int64 `json:"expiries_ts"`
	NextCursor *string `json:"next_cursor"`
}

// ReferenceChanged means the token or market list changed. Read it again.
type ReferenceChanged struct {
	TokensEtag  string `json:"tokens_etag"`
	MarketsEtag string `json:"markets_etag"`
}

// Subscriptions answers GetSubscriptions.
type Subscriptions struct {
	SubscriptionUpdated
	NextCursor *string `json:"next_cursor"`
}

// SubscriptionUpdated is the whole subscription after AddMints, RemoveMints, AddChannels or
// RemoveChannels.
type SubscriptionUpdated struct {
	RequestID       string    `json:"request_id"`
	Channels        []string  `json:"channels"`
	UnderlyingMints MintScope `json:"underlying_mints"`
	QuoteMints      MintScope `json:"quote_mints"`
}

// VaultProjectionAdvanced means the venue has read a newer state of a vault.
type VaultProjectionAdvanced struct {
	VaultPDA solana.PublicKey `json:"vault_pda"`
	ProjectionCursor
}

// ProjectionCursor is the last chain event the venue has read for a vault.
type ProjectionCursor struct {
	Version          uint64 `json:"version"`
	Slot             uint64 `json:"slot"`
	TransactionIndex uint32 `json:"transaction_index"`
	Signature        string `json:"signature"`
	EventIndex       uint32 `json:"event_index"`
}

// VaultCatalogChanged means a vault was created, delegated again or closed.
type VaultCatalogChanged struct {
	VaultPDA solana.PublicKey `json:"vault_pda"`
}

// RfqRequest asks for quotes on what you want to get. An RfqCreated event names the RFQ and
// QuoteReceived frames follow.
type RfqRequest struct {
	// RequestID may be empty. To repeat a request, send the same one.
	RequestID      string           `json:"request_id,omitempty"`
	MarketPDA      solana.PublicKey `json:"market_pda"`
	Terms          Terms            `json:"terms"`
	Quantity       uint64           `json:"quantity,string"`
	TimeoutSeconds uint32           `json:"timeout_seconds"`
}

// AcceptQuote takes a QuoteReceived. A SponsoredTxToSign and OrderUpdate frames follow.
type AcceptQuote struct {
	RequestID  string           `json:"request_id,omitempty"`
	RfqID      string           `json:"rfq_id"`
	MakerOwner solana.PublicKey `json:"maker_owner"`
	OrderID    string           `json:"order_id"`
}

// SubmitSignedSponsoredTx returns a signed transaction. VaultTrader.Sign makes its data.
type SubmitSignedSponsoredTx struct {
	RequestID string `json:"request_id,omitempty"`
	OrderID   string `json:"order_id"`
	TxBase64  string `json:"tx_base64"`
}

// CancelRfq closes your own RFQ.
type CancelRfq struct {
	RequestID string `json:"request_id,omitempty"`
	RfqID     string `json:"rfq_id"`
}

// GetOrderStatus looks an order up.
type GetOrderStatus struct {
	RequestID string `json:"request_id,omitempty"`
	OrderID   string `json:"order_id"`
}

// SwapSubmit returns a signed swap. VaultSwapper.Sign makes its data.
type SwapSubmit struct {
	RequestID      string `json:"request_id,omitempty"`
	ExecutionID    string `json:"execution_id"`
	SignedTxBase64 string `json:"signed_tx_base64"`
}

// GetSwapStatus looks a swap up.
type GetSwapStatus struct {
	RequestID   string `json:"request_id,omitempty"`
	ExecutionID string `json:"execution_id"`
}

// CheckQuote tests a quote against your limits without sending it.
type CheckQuote struct {
	RequestID string           `json:"request_id,omitempty"`
	MarketPDA solana.PublicKey `json:"market_pda"`
	Quantity  uint64           `json:"quantity,string"`
	Price     int64            `json:"price,string"`
	Terms     Terms            `json:"terms"`
}

// Subscribe replaces the filters of the session and adds Channels: "rfqs", "stats", "trades",
// "chain_events", "markets" or "vaults".
type Subscribe struct {
	RequestID       string    `json:"request_id,omitempty"`
	Shapes          Shapes    `json:"shapes"`
	Channels        []string  `json:"channels"`
	UnderlyingMints MintScope `json:"underlying_mints"`
	QuoteMints      MintScope `json:"quote_mints"`
}

// ChannelChange is the data of an Unsubscribe, AddChannels or RemoveChannels request.
type ChannelChange struct {
	RequestID string   `json:"request_id,omitempty"`
	Channels  []string `json:"channels"`
}

func (s Subscribe) MarshalJSON() ([]byte, error) {
	type wire Subscribe
	s.Channels = append([]string{}, s.Channels...)
	return json.Marshal(wire(s))
}

func (c ChannelChange) MarshalJSON() ([]byte, error) {
	type wire ChannelChange
	c.Channels = append([]string{}, c.Channels...)
	return json.Marshal(wire(c))
}

// MintChange is the data of an AddMints or RemoveMints request. It changes a MintScope of "only".
type MintChange struct {
	RequestID       string             `json:"request_id,omitempty"`
	UnderlyingMints []solana.PublicKey `json:"underlying_mints"`
	QuoteMints      []solana.PublicKey `json:"quote_mints"`
}

func (m MintChange) MarshalJSON() ([]byte, error) {
	type wire MintChange
	m.UnderlyingMints = append([]solana.PublicKey{}, m.UnderlyingMints...)
	m.QuoteMints = append([]solana.PublicKey{}, m.QuoteMints...)
	return json.Marshal(wire(m))
}

// MintScope is "all", the default, or "only" with Mints.
type MintScope struct {
	Type  string             `json:"type"`
	Mints []solana.PublicKey `json:"mints,omitzero"`
}

func (m MintScope) MarshalJSON() ([]byte, error) {
	type wire MintScope
	m.Type = cmp.Or(m.Type, "all")
	return json.Marshal(wire(m))
}

// Filter limits a list request to what Only names. The zero Filter lists everything.
type Filter[T any] struct{ only *T }

// Only is a Filter for one value.
func Only[T any](value T) Filter[T] { return Filter[T]{&value} }

func (f Filter[T]) MarshalJSON() ([]byte, error) {
	if f.only == nil {
		return []byte(`{"type":"all"}`), nil
	}
	return json.Marshal(struct {
		Type  string `json:"type"`
		Value T      `json:"value"`
	}{"only", *f.only})
}

// Page is one page of a list request. RequestAll reads every page, 200 rows at a time unless Limit
// is set. Session.Request needs a Limit of 1 to 200; the zero Cursor is the first page.
type Page struct {
	RequestID string `json:"request_id,omitempty"`
	Limit     uint32 `json:"limit,omitempty"`
	Cursor    Cursor `json:"cursor"`
}

// Cursor is "start", the default, or "after" with ID, the NextCursor of the page before.
type Cursor struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

func (c Cursor) MarshalJSON() ([]byte, error) {
	type wire Cursor
	c.Type = cmp.Or(c.Type, "start")
	return json.Marshal(wire(c))
}

// GetPositions is the data of a GetPositions or GetMakerPositions request. Status is "open",
// "funded", "liquidated" or "settled".
type GetPositions struct {
	Page
	MarketPDA      Filter[solana.PublicKey] `json:"market_pda"`
	UnderlyingMint Filter[solana.PublicKey] `json:"underlying_mint"`
	Status         Filter[[]string]         `json:"status"`
	MinExpiryTS    *int64                   `json:"min_expiry_ts"`
}

type GetMyQuotes struct {
	Page
	Scope QuoteScope `json:"scope"`
}

// QuoteScope is "live", the default, or "history".
type QuoteScope struct {
	Type string `json:"type"`
}

func (s QuoteScope) MarshalJSON() ([]byte, error) {
	type wire QuoteScope
	s.Type = cmp.Or(s.Type, "live")
	return json.Marshal(wire(s))
}

type GetMyTrades struct {
	Page
	MarketPDA Filter[solana.PublicKey] `json:"market_pda"`
}

type GetMarketDescriptors struct {
	Page
	MarketPDA Filter[solana.PublicKey] `json:"market_pda"`
}

type GetMarketsForMaker struct {
	Page
	UnderlyingMints MintScope `json:"underlying_mints"`
	QuoteMints      MintScope `json:"quote_mints"`
	MinExpiryTS     *int64    `json:"min_expiry_ts"`
	MaxExpiryTS     *int64    `json:"max_expiry_ts"`
}

type GetExpiries struct {
	Page
	UnderlyingMint Filter[solana.PublicKey] `json:"underlying_mint"`
	QuoteMint      Filter[solana.PublicKey] `json:"quote_mint"`
}

type GetTokenCaps struct {
	Page
	IncludeMarkets bool `json:"include_markets"`
}

// GetIndicativePrices reads the makers' prices of one market. Side is "buy" or "sell".
type GetIndicativePrices struct {
	Page
	MarketPDA solana.PublicKey `json:"market_pda"`
	Kind      LegKind          `json:"kind"`
	Side      string           `json:"side"`
}

// Venue is the limits the venue checks. A limit of 0 on quotes or RFQs is unlimited.
type Venue struct {
	ProgramID solana.PublicKey `json:"program_id"`
	QuoteWindow
	QuoteRefreshLeadSeconds uint32 `json:"quote_refresh_lead_seconds"`
	MinRfqTimeoutSeconds    uint32 `json:"min_rfq_timeout_seconds"`
	MaxRfqTimeoutSeconds    uint32 `json:"max_rfq_timeout_seconds"`
	SignatureTimeoutSeconds uint64 `json:"signature_timeout_seconds"`
	MaxQuotesPerRfq         uint64 `json:"max_quotes_per_rfq"`
	MaxActiveRfqsPerTaker   uint64 `json:"max_active_rfqs_per_taker"`
	PreExpiryCutoffSeconds  uint64 `json:"pre_expiry_cutoff_seconds"`
	MaxPageSize             uint32 `json:"max_page_size"`
	MaxBatchQuotes          uint32 `json:"max_batch_quotes"`
}

// VaultInfo is a row of GET /api/v1/vaults. Amounts are atoms of the main mint and share prices
// have nine decimals.
type VaultInfo struct {
	VaultPDA        solana.PublicKey `json:"vault_pda"`
	VaultID         string           `json:"vault_id"`
	Governance      solana.PublicKey `json:"governance"`
	FeeRecipient    solana.PublicKey `json:"fee_recipient"`
	PrimaryDelegate solana.PublicKey `json:"primary_delegate"`
	MainMint        solana.PublicKey `json:"main_mint"`
	SecondMint      solana.PublicKey `json:"second_mint"`
	ShareMint       solana.PublicKey `json:"share_mint"`
	// MainTokenProgram and SecondTokenProgram are "legacy_spl" or "token_2022".
	MainTokenProgram   string `json:"main_token_program"`
	SecondTokenProgram string `json:"second_token_program"`
	MainDecimals       uint8  `json:"main_decimals"`
	SecondDecimals     uint8  `json:"second_decimals"`
	// Phase is "idle", "active", "settling" or "processing_capital".
	Phase string `json:"phase"`
	// Safety is "normal", "frozen", "emergency_unwind", "withdraw_only" or "closing".
	Safety       string `json:"safety"`
	Capabilities uint32 `json:"capabilities"`
	// ActiveExpiryTS is nil while no cycle is open.
	ActiveExpiryTS        *int64 `json:"active_expiry_ts"`
	OpenPositions         uint64 `json:"open_positions"`
	TotalShares           uint64 `json:"total_shares,string"`
	SharePrice            uint64 `json:"share_price,string"`
	Equity                uint64 `json:"equity,string"`
	CapitalGeneration     uint64 `json:"capital_generation"`
	SecondLegGeneration   uint64 `json:"second_leg_generation"`
	AcceptingDeposits     bool   `json:"accepting_deposits"`
	EquityComputed        bool   `json:"equity_computed"`
	PendingDepositCount   uint32 `json:"pending_deposit_count"`
	PendingWithdrawCount  uint32 `json:"pending_withdraw_count"`
	PendingDepositAmount  uint64 `json:"pending_deposit_amount,string"`
	PendingWithdrawShares uint64 `json:"pending_withdraw_shares,string"`
	PerformanceFeeBps     uint16 `json:"performance_fee_bps"`
	ManagementFeeBps      uint16 `json:"management_fee_bps"`
	ManagerStakeMinBps    uint16 `json:"manager_stake_min_bps"`
	SharePriceHwm         uint64 `json:"share_price_hwm,string"`
	LastHwmUpdateAt       int64  `json:"last_hwm_update_at"`
	LastHwmResetAt        *int64 `json:"last_hwm_reset_at"`
	LastSettlementAt      int64  `json:"last_settlement_at"`
	// CapLimit is the most the vault accepts in deposits; 0 is unlimited.
	CapLimit                    uint64          `json:"cap_limit,string"`
	CapitalFallbackDelaySeconds uint64          `json:"capital_fallback_delay_seconds"`
	NextCapitalStep             NextCapitalStep `json:"next_capital_step"`
	DepositWindowSetAt          *int64          `json:"deposit_window_set_at"`
	// Balances is nil until the venue has read the vault's accounts.
	Balances *VaultBalances `json:"balances"`
	// Staging is nil while nothing is staged.
	Staging          *VaultStaging    `json:"staging"`
	StagedGeneration uint64           `json:"staged_generation"`
	Projection       ProjectionCursor `json:"projection"`
	TvlUSD           *VaultTvl        `json:"tvl_usd"`
	Stats            VaultStatsState  `json:"stats"`
	Metadata         *VaultMetadata   `json:"metadata"`
}

// NextCapitalStep is the capital instruction a vault needs next: "none", "await_unstage",
// "compute_equity", "process_deposits" or "process_withdrawals" with Count, "finalize_cycle",
// "finalize_shutdown" with OpensAt, "unlock_manager_stake" or "close_vault".
type NextCapitalStep struct {
	Type    string `json:"type"`
	Count   uint32 `json:"count"`
	OpensAt int64  `json:"opens_at"`
}

type VaultBalances struct {
	Main               uint64 `json:"main,string"`
	Second             uint64 `json:"second,string"`
	LiveShareSupply    uint64 `json:"live_share_supply,string"`
	ManagerStakeShares uint64 `json:"manager_stake_shares,string"`
	ObservedAt         int64  `json:"observed_at"`
	Slot               uint64 `json:"slot"`
}

// VaultStaging is the first half of a swap that waits for the second. FromLeg is "main" or "second".
type VaultStaging struct {
	Mint       solana.PublicKey `json:"mint"`
	FromLeg    string           `json:"from_leg"`
	Amount     uint64           `json:"amount,string"`
	StagedAt   int64            `json:"staged_at"`
	Generation uint64           `json:"generation"`
}

// VaultTvl is the equity in USD, as a decimal string with nine decimals.
type VaultTvl struct {
	Value1e9         string `json:"value_1e9"`
	PricePublishedAt int64  `json:"price_published_at"`
}

// VaultStatsState is "not_indexed", "behind" with CreatedAt, or "current" with all fields. Generation is
// nil until its first checkpoint.
type VaultStatsState struct {
	Type       string           `json:"type"`
	CreatedAt  int64            `json:"created_at"`
	ComputedAt int64            `json:"computed_at"`
	Generation *VaultGeneration `json:"generation"`
}

// VaultGeneration is the results since the capital was last reset.
type VaultGeneration struct {
	StartedAt   *int64           `json:"started_at"`
	Premium     []VaultPremium   `json:"premium"`
	Fees        VaultFees        `json:"fees"`
	Depositors  uint64           `json:"depositors"`
	Performance VaultPerformance `json:"performance"`
}

type VaultPremium struct {
	QuoteMint  solana.PublicKey `json:"quote_mint"`
	Cycle      PremiumFlow      `json:"cycle"`
	Generation PremiumFlow      `json:"generation"`
}

// PremiumFlow is atoms of the quote mint, as decimal strings.
type PremiumFlow struct {
	Received string `json:"received"`
	Paid     string `json:"paid"`
}

// VaultFees are atoms of the main mint, as decimal strings.
type VaultFees struct {
	ManagementFeeAssessed  string `json:"management_fee_assessed"`
	PerformanceFeeAssessed string `json:"performance_fee_assessed"`
	RealizedFeeValue       string `json:"realized_fee_value"`
}

// VaultPerformance has nil where the vault's history is too short.
type VaultPerformance struct {
	Returns             VaultReturns `json:"returns"`
	Apy30d              *float64     `json:"apy_30d"`
	Apy90d              *float64     `json:"apy_90d"`
	MaxDrawdownPct      *float64     `json:"max_drawdown_pct"`
	WorstCycleReturnPct *float64     `json:"worst_cycle_return_pct"`
	LosingCycles        *uint64      `json:"losing_cycles"`
	CyclesCompleted     uint64       `json:"cycles_completed"`
}

type VaultReturns struct {
	D7  *WindowReturn `json:"7d"`
	D30 *WindowReturn `json:"30d"`
	D90 *WindowReturn `json:"90d"`
	All *WindowReturn `json:"all"`
}

type WindowReturn struct {
	ReturnPct     float64 `json:"return_pct"`
	WindowStartAt int64   `json:"window_start_at"`
	WindowEndAt   int64   `json:"window_end_at"`
}

type VaultMetadata struct {
	Name        string         `json:"name"`
	Curator     *string        `json:"curator"`
	Strategy    *string        `json:"strategy"`
	Description *string        `json:"description"`
	Website     *string        `json:"website"`
	Twitter     *string        `json:"twitter"`
	LogoURL     *string        `json:"logo_url"`
	Featured    *VaultFeatured `json:"featured"`
}

type VaultFeatured struct {
	Rank     uint32       `json:"rank"`
	Estimate *AprEstimate `json:"estimate"`
}

// AprEstimate is an assumption, not a result.
type AprEstimate struct {
	StakingAprBps uint32 `json:"staking_apr_bps"`
	PremiumAprBps uint32 `json:"premium_apr_bps"`
}

// VaultPosition is a row of GET /api/v1/vaults/{vault}/positions. Terms are the vault's. Role is
// "writer" or "holder" and Status is "open", "funded", "liquidated" or "settled".
type VaultPosition struct {
	VaultPDA    solana.PublicKey `json:"vault_pda"`
	PositionPDA solana.PublicKey `json:"position_pda"`
	OrderID     string           `json:"order_id"`
	Role        string           `json:"role"`
	MarketPDA   solana.PublicKey `json:"market_pda"`
	Terms       Terms            `json:"terms"`
	Collateral  Collateral       `json:"collateral"`
	Quantity    uint64           `json:"quantity,string"`
	// PremiumAtoms is positive when the vault paid.
	PremiumAtoms         int64            `json:"premium_atoms,string"`
	CounterpartyOwner    solana.PublicKey `json:"counterparty_owner"`
	FundedAmount         *uint64          `json:"funded_amount,string"`
	Status               string           `json:"status"`
	Close                PositionClose    `json:"close"`
	CreatedAt            int64            `json:"created_at"`
	AcquiredAt           int64            `json:"acquired_at"`
	TransactionSignature *string          `json:"transaction_signature"`
}

// PositionClose is "open", "liquidated" with ClosedAt, SettlementPrice and Received, or "settled"
// with ClosedAt and Settlement.
type PositionClose struct {
	Type            string             `json:"type"`
	ClosedAt        int64              `json:"closed_at"`
	SettlementPrice uint64             `json:"settlement_price,string"`
	Received        Received           `json:"received"`
	Settlement      PositionSettlement `json:"settlement"`
}

// VaultExposure is GET /api/v1/vaults/{vault}/exposure: open positions at the oracle price.
type VaultExposure struct {
	VaultPDA   solana.PublicKey        `json:"vault_pda"`
	AsOf       int64                   `json:"as_of"`
	Positions  []VaultExposurePosition `json:"positions"`
	Totals     []VaultExposureTotal    `json:"totals"`
	NextCursor *string                 `json:"next_cursor"`
}

// VaultExposurePosition has nil where the venue has no price. Intrinsic is atoms of the quote mint
// as a decimal string, negative for a writer.
type VaultExposurePosition struct {
	PositionPDA    solana.PublicKey  `json:"position_pda"`
	MarketPDA      solana.PublicKey  `json:"market_pda"`
	Terms          Terms             `json:"terms"`
	Role           string            `json:"role"`
	Status         string            `json:"status"`
	Quantity       uint64            `json:"quantity,string"`
	ExpiryTS       int64             `json:"expiry_ts"`
	UnderlyingMint solana.PublicKey  `json:"underlying_mint"`
	QuoteMint      solana.PublicKey  `json:"quote_mint"`
	Decimals       *ExposureDecimals `json:"decimals"`
	Spot           *UnderlyingPrice  `json:"spot"`
	Moneyness      *Moneyness        `json:"moneyness"`
	Intrinsic      *string           `json:"intrinsic"`
}

type ExposureDecimals struct {
	Underlying uint8 `json:"underlying"`
	Quote      uint8 `json:"quote"`
}

type Moneyness struct {
	DistancePct float64 `json:"distance_pct"`
	ITM         bool    `json:"itm"`
}

// VaultExposureTotal is atoms of the quote mint as decimal strings, or nil when a position has none.
type VaultExposureTotal struct {
	QuoteMint            solana.PublicKey `json:"quote_mint"`
	NotionalAtStrike     *string          `json:"notional_at_strike"`
	OutstandingIntrinsic *string          `json:"outstanding_intrinsic"`
}

// VaultCycle is a row of GET /api/v1/vaults/{vault}/cycles. The fees are decimal strings.
type VaultCycle struct {
	CycleNumber            uint64     `json:"cycle_number"`
	CapitalGeneration      *uint64    `json:"capital_generation"`
	ExpiryTS               int64      `json:"expiry_ts"`
	StartedAt              int64      `json:"started_at"`
	SharePriceStart        uint64     `json:"share_price_start,string"`
	EquityStart            uint64     `json:"equity_start,string"`
	State                  CycleState `json:"state"`
	PositionsOpened        uint32     `json:"positions_opened"`
	PositionsSettled       uint32     `json:"positions_settled"`
	PerformanceFeeAssessed string     `json:"performance_fee_assessed"`
	ManagementFeeAssessed  string     `json:"management_fee_assessed"`
}

// CycleState is "running", "priced" with the end values, or "finished" with them and FinishedAt.
type CycleState struct {
	Type          string   `json:"type"`
	FinishedAt    int64    `json:"finished_at"`
	SharePriceEnd uint64   `json:"share_price_end,string"`
	EquityEnd     uint64   `json:"equity_end,string"`
	ReturnPct     *float64 `json:"return_pct"`
}

// VaultDepositRequest is a row of GET /api/v1/vaults/{vault}/deposit-requests.
type VaultDepositRequest struct {
	Wallet               solana.PublicKey `json:"wallet"`
	Amount               uint64           `json:"amount,string"`
	CreatedAt            int64            `json:"created_at"`
	TransactionSignature *string          `json:"transaction_signature"`
}

// VaultWithdrawRequest is a row of GET /api/v1/vaults/{vault}/withdraw-requests.
type VaultWithdrawRequest struct {
	Wallet               solana.PublicKey `json:"wallet"`
	Shares               uint64           `json:"shares,string"`
	CreatedAt            int64            `json:"created_at"`
	TransactionSignature *string          `json:"transaction_signature"`
}

// VaultObligations is GET /api/v1/vaults/{vault}/obligations: what the vault must still do.
type VaultObligations struct {
	VaultPDA          solana.PublicKey                   `json:"vault_pda"`
	ProjectionVersion uint64                             `json:"projection_version"`
	DepositRequests   RequestQueue[VaultDepositRequest]  `json:"deposit_requests"`
	WithdrawRequests  RequestQueue[VaultWithdrawRequest] `json:"withdraw_requests"`
	UnfundedHoldings  []UnfundedHolding                  `json:"unfunded_holdings"`
	PendingUpdates    []PendingVaultUpdate               `json:"pending_updates"`
}

// RequestQueue is the first page of a queue. Total is its whole length.
type RequestQueue[T any] struct {
	Total      uint32  `json:"total"`
	Requests   []T     `json:"requests"`
	NextCursor *string `json:"next_cursor"`
}

// UnfundedHolding is a physical option the vault bought and has not funded. PositionType is
// "covered_call" or "cash_secured_put".
type UnfundedHolding struct {
	PositionPDA  solana.PublicKey `json:"position_pda"`
	OrderID      string           `json:"order_id"`
	MarketPDA    solana.PublicKey `json:"market_pda"`
	PositionType string           `json:"position_type"`
	Strike       uint64           `json:"strike,string"`
	Quantity     uint64           `json:"quantity,string"`
	ExpiryTS     int64            `json:"expiry_ts"`
	Funding      HoldingFunding   `json:"funding"`
}

type HoldingFunding struct {
	Mint   solana.PublicKey `json:"mint"`
	Amount uint64           `json:"amount,string"`
}

// PendingVaultUpdate is a queued governance change. Kind is "cap_limit", "fees", "hwm_reset",
// "capabilities", "governance_authority" or "second_leg".
type PendingVaultUpdate struct {
	Kind        string `json:"kind"`
	ActivatesAt int64  `json:"activates_at"`
}

// VaultSwapRecord is a row of GET /api/v1/vaults/{vault}/swaps.
type VaultSwapRecord struct {
	ID                   string              `json:"id"`
	Kind                 VaultSwapRecordKind `json:"kind"`
	SecondMint           solana.PublicKey    `json:"second_mint"`
	Actor                solana.PublicKey    `json:"actor"`
	AmountIn             uint64              `json:"amount_in,string"`
	AmountOut            uint64              `json:"amount_out,string"`
	CreatedAt            int64               `json:"created_at"`
	TransactionSignature string              `json:"transaction_signature"`
}

// VaultSwapRecordKind is "rebalance", "recovery", "emergency_convert" or "closing_convert" with
// Direction, or "stage" or "unstage" with Leg, Mint and Generation.
type VaultSwapRecordKind struct {
	Type       string           `json:"type"`
	Direction  SwapDirection    `json:"direction"`
	Leg        string           `json:"leg"`
	Mint       solana.PublicKey `json:"mint"`
	Generation uint64           `json:"generation"`
}
