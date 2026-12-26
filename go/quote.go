package acta

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/gagliardetto/solana-go"
)

// ErrQuote means a quote cannot be built from this RFQ and these values.
var ErrQuote = errors.New("cannot quote")

func quoteError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrQuote, fmt.Sprintf(format, args...))
}

// NonceGenerator returns unique nonces: a counter from a random start.
type NonceGenerator struct{ next atomic.Uint64 }

func NewNonceGenerator() *NonceGenerator {
	var seed [8]byte
	_, _ = rand.Read(seed[:])
	generator := new(NonceGenerator)
	generator.next.Store(binary.LittleEndian.Uint64(seed[:]))
	return generator
}

func (g *NonceGenerator) Next() uint64 { return g.next.Add(1) }

// QuoteWindow is the venue's limits on a quote's ValidUntil.
type QuoteWindow struct {
	MinQuoteValiditySeconds int64 `json:"min_quote_validity_seconds"`
	SettlementBufferSeconds int64 `json:"settlement_buffer_seconds"`
}

type MarketDescriptor struct {
	ProgramID      solana.PublicKey `json:"program_id"`
	MarketPDA      solana.PublicKey `json:"market_pda"`
	UnderlyingMint solana.PublicKey `json:"underlying_mint"`
	QuoteMint      solana.PublicKey `json:"quote_mint"`
	ExpiryTS       int64            `json:"expiry_ts"`
}

// OrderOptions is "exact", or "ladder" with the strikes a maker may choose from.
type OrderOptions struct {
	Type    string   `json:"type"`
	Strikes []string `json:"strikes,omitempty"`
}

// Allocation is a standing order and what it takes of an auction's quantity.
type Allocation struct {
	Order    solana.PublicKey `json:"order"`
	Quantity uint64           `json:"quantity,string"`
}

// Deal is "regular" or "standing_order". A standing order auction is quoted like any other RFQ, on
// its whole quantity. The winning quote is handed out to Allocations in order; each gets its own
// position at sha256(order id || quantity handed out before it, u64 little endian).
type Deal struct {
	Type        string       `json:"type"`
	Round       uint64       `json:"round,omitempty"`
	Pooled      bool         `json:"pooled,omitempty"`
	HandoutEnd  int64        `json:"handout_end,omitempty"`
	Allocations []Allocation `json:"allocations,omitempty"`
}

// RfqBroadcast is the data of an RfqBroadcast frame. Terms are the taker's.
type RfqBroadcast struct {
	RfqID            string           `json:"rfq_id"`
	MarketDescriptor MarketDescriptor `json:"market_descriptor"`
	Terms            Terms            `json:"terms"`
	Quantity         uint64           `json:"quantity,string"`
	ExpiresAt        int64            `json:"expires_at"`
	TakerOwner       solana.PublicKey `json:"taker_owner"`
	OrderOptions     OrderOptions     `json:"order_options"`
	Deal             Deal             `json:"deal"`
	SentAt           int64            `json:"sent_at"`
}

// ActiveRfqInfo is a row of GetActiveRfqs, such as an RFQ that was open before you logged in. To
// quote it, set MarketDescriptor to the one GetMarketDescriptors returns for MarketPDA, then pass
// RfqBroadcast to BindRfq.
type ActiveRfqInfo struct {
	RfqBroadcast
	MarketPDA solana.PublicKey `json:"market_pda"`
}

// MarketDescriptorInfo is a row of GetMarketDescriptors, with the decimals BindRfq needs.
type MarketDescriptorInfo struct {
	MarketDescriptor   MarketDescriptor `json:"market_descriptor"`
	UnderlyingDecimals uint8            `json:"underlying_decimals"`
	QuoteDecimals      uint8            `json:"quote_decimals"`
}

// RfqBinding is a checked RFQ. Build it once and reuse it for every quote.
type RfqBinding struct {
	Rfq          RfqBroadcast
	Scale        Scale
	OfferedTerms []Terms
}

// BindRfq checks an RFQ against your configured program, never the RFQ's own id.
func BindRfq(
	rfq RfqBroadcast, underlyingDecimals, quoteDecimals uint8, programID solana.PublicKey,
) (*RfqBinding, error) {
	market := rfq.MarketDescriptor
	if market == (MarketDescriptor{}) {
		return nil, quoteError("rfq has no market descriptor")
	}
	if !market.ProgramID.Equals(programID) {
		return nil, quoteError("rfq names a different program")
	}
	expected, err := marketPDA(programID, market.UnderlyingMint, market.QuoteMint, market.ExpiryTS)
	if err != nil {
		return nil, err
	}
	switch {
	case market.ExpiryTS <= 0 || !market.MarketPDA.Equals(expected):
		return nil, quoteError("rfq market does not match its mints and expiry")
	case rfq.Quantity == 0:
		return nil, quoteError("rfq quantity is zero")
	case rfq.TakerOwner.IsZero():
		return nil, quoteError("rfq has no taker")
	case rfq.Deal.Type != "regular" && rfq.Deal.Type != "standing_order":
		return nil, quoteError("unknown rfq deal %q", rfq.Deal.Type)
	}
	offered, err := offeredTerms(rfq.Terms, rfq.OrderOptions)
	if err != nil {
		return nil, err
	}
	return &RfqBinding{rfq, Scale{rfq.Quantity, quoteDecimals, underlyingDecimals}, offered}, nil
}

func offeredTerms(terms Terms, options OrderOptions) ([]Terms, error) {
	if terms.count == 0 {
		return nil, quoteError("rfq has no terms")
	}
	if options.Type == "exact" {
		return []Terms{terms}, nil
	}
	leg, single := terms.PhysicalSingle()
	if options.Type != "ladder" || !single || len(options.Strikes) == 0 ||
		options.Strikes[0] != strconv.FormatUint(leg.Strike, 10) {
		return nil, quoteError("rfq order options do not match its terms")
	}
	offered := make([]Terms, 0, len(options.Strikes))
	for _, text := range options.Strikes {
		strike, err := strconv.ParseUint(text, 10, 64)
		if err != nil {
			return nil, quoteError("rfq strike %q", text)
		}
		rung, err := NewTerms(Physical, Leg{leg.Kind, strike, leg.Ratio})
		if err != nil {
			return nil, fmt.Errorf("%w: %w", ErrQuote, err)
		}
		offered = append(offered, rung)
	}
	return offered, nil
}

// QuoteParams are your side of a quote.
type QuoteParams struct {
	// Price per underlying token at PriceScale. Positive: the taker pays.
	Price      int64
	ValidUntil int64
	// Nonce has to be a fresh NonceGenerator value for every quote.
	Nonce uint64
	// MakerOwner is the owner key of your maker account. Required.
	MakerOwner solana.PublicKey
	// Window is the session's Window. Required.
	Window QuoteWindow
	// Terms picks one of OfferedTerms. The zero value is the RFQ's own terms.
	Terms Terms
}

// Quote is the data of a Quote message.
type Quote struct {
	RfqID      string `json:"rfq_id"`
	Terms      Terms  `json:"terms"`
	Price      int64  `json:"price,string"`
	ValidUntil int64  `json:"valid_until"`
	Nonce      uint64 `json:"nonce,string"`
	OrderID    string `json:"order_id"`
	Signature  string `json:"signature"`
}

// SignQuote checks the quote against the RFQ and the venue's limits, and signs it.
func (b *RfqBinding) SignQuote(ctx context.Context, signer Signer, p QuoteParams) (*Quote, error) {
	if p.Terms == (Terms{}) {
		p.Terms = b.Rfq.Terms
	}
	order, err := b.order(p, time.Now().Unix())
	if err != nil {
		return nil, err
	}
	id := order.ID()
	signature, err := signVerified(ctx, signer, id[:])
	if err != nil {
		return nil, err
	}
	return &Quote{
		RfqID:      b.Rfq.RfqID,
		Terms:      p.Terms,
		Price:      p.Price,
		ValidUntil: p.ValidUntil,
		Nonce:      p.Nonce,
		OrderID:    hex.EncodeToString(id[:]),
		Signature:  signature.String(),
	}, nil
}

func (b *RfqBinding) order(p QuoteParams, now int64) (Order, error) {
	selectedAt := now
	standing := b.Rfq.Deal.Type == "standing_order"
	if standing {
		selectedAt = max(now, b.Rfq.ExpiresAt)
	}
	switch {
	case p.MakerOwner.IsZero():
		return Order{}, quoteError("the quote needs a maker owner")
	case p.Window == (QuoteWindow{}):
		return Order{}, quoteError("the quote needs the venue's window")
	case !slices.Contains(b.OfferedTerms, p.Terms):
		return Order{}, quoteError("this rfq does not offer these terms")
	case p.ValidUntil > b.Rfq.MarketDescriptor.ExpiryTS:
		return Order{}, quoteError("valid until is after the market expiry")
	case p.ValidUntil < now+p.Window.MinQuoteValiditySeconds:
		return Order{}, quoteError("valid until is before the venue minimum")
	case standing && p.ValidUntil > b.Rfq.Deal.HandoutEnd:
		return Order{}, quoteError("valid until is after the standing order handout")
	case p.ValidUntil <= selectedAt+p.Window.SettlementBufferSeconds:
		return Order{}, quoteError("valid until is inside the settlement buffer")
	}
	opened, err := p.Terms.Open(p.Price)
	if err != nil {
		return Order{}, fmt.Errorf("%w: %w", ErrQuote, err)
	}
	premium, err := quoteAtoms(new(big.Int).SetUint64(opened.Price), b.Scale, false)
	if err != nil {
		return Order{}, fmt.Errorf("%w: %w", ErrQuote, err)
	}
	if opened.Price != 0 && premium == 0 {
		return Order{}, quoteError("the premium rounds to zero")
	}
	return Order{
		ProgramID:  b.Rfq.MarketDescriptor.ProgramID,
		IsTakerBuy: opened.TakerIsHolder,
		Terms:      opened.Chain,
		Market:     b.Rfq.MarketDescriptor.MarketPDA,
		Quantity:   b.Rfq.Quantity,
		GrossPrice: opened.Price,
		ValidUntil: uint64(p.ValidUntil),
		Maker:      p.MakerOwner,
		Taker:      b.Rfq.TakerOwner,
		Nonce:      p.Nonce,
	}, nil
}

func marketPDA(
	programID, underlying, quote solana.PublicKey, expiry int64,
) (solana.PublicKey, error) {
	seed := binary.LittleEndian.AppendUint64(nil, uint64(expiry))
	return pda(programID, []byte("market"), underlying[:], quote[:], seed)
}
