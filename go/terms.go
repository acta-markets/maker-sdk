package acta

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/big"
	"slices"
)

const (
	// PriceScale is the integer scale of prices and strikes.
	PriceScale = 1_000_000_000

	maxLegs   = 4
	maxRatio  = 4
	legBytes  = 10
	legsBytes = 1 + maxLegs*legBytes
)

// ErrTerms means the program would not accept this package, price or amount.
var ErrTerms = errors.New("invalid terms")

func termsError(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrTerms, fmt.Sprintf(format, args...))
}

type LegKind string

const (
	Call LegKind = "call"
	Put  LegKind = "put"
)

type Settlement string

const (
	Cash     Settlement = "cash"
	Physical Settlement = "physical"
)

type PositionType uint8

const (
	CoveredCall PositionType = iota
	CashSecuredPut
	Structure
	Collar
)

type Payer uint8

const (
	PayerHolder Payer = iota
	PayerWriter
)

// Leg is one option. A positive ratio means this side is long it.
type Leg struct {
	Kind   LegKind `json:"kind"`
	Strike uint64  `json:"strike,string"`
	Ratio  int8    `json:"ratio"`
}

func (l Leg) intrinsic(price uint64) *big.Int {
	above, below := price, l.Strike
	if l.Kind == Put {
		above, below = below, above
	}
	if above <= below {
		return new(big.Int)
	}
	return new(big.Int).SetUint64(above - below)
}

// Terms is one side's package, comparable with ==. An RFQ carries the taker's.
type Terms struct {
	settlement Settlement
	count      int
	legs       [maxLegs]Leg
}

// NewTerms orders and checks the legs.
func NewTerms(settlement Settlement, legs ...Leg) (Terms, error) {
	if len(legs) == 0 || len(legs) > maxLegs {
		return Terms{}, termsError("a package has 1 to %d legs", maxLegs)
	}
	t := Terms{settlement: settlement, count: len(legs)}
	copy(t.legs[:], legs)
	slices.SortFunc(t.legs[:t.count], compareLegs)
	for i, leg := range t.legs[:t.count] {
		if leg.Kind != Call && leg.Kind != Put {
			return Terms{}, termsError("unknown leg kind %q", leg.Kind)
		}
		if leg.Strike == 0 || leg.Ratio == 0 || leg.Ratio > maxRatio || leg.Ratio < -maxRatio {
			return Terms{}, termsError("invalid strike or ratio")
		}
		if i > 0 && compareLegs(t.legs[i-1], leg) == 0 {
			return Terms{}, termsError("duplicate leg")
		}
	}
	switch settlement {
	case Cash:
		slope, flat := 0, true
		atZero := t.Payoff(0)
		for _, leg := range t.legs[:t.count] {
			if leg.Kind == Call {
				slope += int(leg.Ratio)
			}
			flat = flat && t.Payoff(leg.Strike).Cmp(atZero) == 0
		}
		if slope != 0 || flat {
			return Terms{}, termsError("cash legs must have a bounded, non-constant payoff")
		}
	case Physical:
		if !t.isSingle() && !t.isCollar() {
			return Terms{}, termsError("physical terms are one option or a collar")
		}
	default:
		return Terms{}, termsError("unknown settlement %q", settlement)
	}
	return t, nil
}

func compareLegs(a, b Leg) int {
	switch {
	case a.Strike != b.Strike && a.Strike < b.Strike:
		return -1
	case a.Strike != b.Strike:
		return 1
	case a.Kind == b.Kind:
		return 0
	case a.Kind == Call:
		return -1
	default:
		return 1
	}
}

func (t Terms) isSingle() bool {
	return t.count == 1 && (t.legs[0].Ratio == 1 || t.legs[0].Ratio == -1)
}

func (t Terms) isCollar() bool {
	put, call := t.legs[0], t.legs[1]
	return t.count == 2 && put.Kind == Put && call.Kind == Call && put.Strike < call.Strike &&
		(put.Ratio == 1 || put.Ratio == -1) && call.Ratio == -put.Ratio
}

type termsWire struct {
	Settlement Settlement `json:"settlement"`
	Legs       []Leg      `json:"legs"`
}

func (t Terms) MarshalJSON() ([]byte, error) {
	return json.Marshal(termsWire{t.settlement, t.Legs()})
}

func (t *Terms) UnmarshalJSON(data []byte) error {
	var wire termsWire
	if err := json.Unmarshal(data, &wire); err != nil {
		return err
	}
	terms, err := NewTerms(wire.Settlement, wire.Legs...)
	if err != nil {
		return err
	}
	*t = terms
	return nil
}

func (t Terms) Settlement() Settlement { return t.settlement }

func (t Terms) Legs() []Leg { return slices.Clone(t.legs[:t.count]) }

// PhysicalSingle returns the leg of a single physical option.
func (t Terms) PhysicalSingle() (Leg, bool) {
	return t.legs[0], t.settlement == Physical && t.count == 1
}

func (t Terms) IsCollar() bool { return t.settlement == Physical && t.count == 2 }

// Negate returns the other side's package.
func (t Terms) Negate() Terms {
	for i := range t.legs {
		t.legs[i].Ratio = -t.legs[i].Ratio
	}
	return t
}

// Value is the package's value from your mark per leg.
func (t Terms) Value(mark func(Leg) float64) float64 {
	total := 0.0
	for _, leg := range t.legs[:t.count] {
		total += float64(leg.Ratio) * mark(leg)
	}
	return total
}

// Payoff is this side's payoff per unit at a settlement price, at PriceScale.
func (t Terms) Payoff(price uint64) *big.Int {
	total := new(big.Int)
	for _, leg := range t.legs[:t.count] {
		gain := leg.intrinsic(price)
		total.Add(total, gain.Mul(gain, big.NewInt(int64(leg.Ratio))))
	}
	return total
}

func (t Terms) worstAndBest() (worst, best *big.Int) {
	low, high := new(big.Int), new(big.Int)
	prices := []uint64{0}
	for _, leg := range t.legs[:t.count] {
		prices = append(prices, leg.Strike)
	}
	for _, price := range prices {
		value := t.Payoff(price)
		if value.Cmp(low) < 0 {
			low = value
		}
		if value.Cmp(high) > 0 {
			high = value
		}
	}
	return low.Neg(low), high
}

// TakerHolds reports whether the taker of this package holds on chain. When fixed is false the
// sign of the price decides, and holds means nothing.
func (t Terms) TakerHolds() (holds, fixed bool) {
	if t.settlement == Physical {
		return (t.legs[0].Ratio > 0) != t.IsCollar(), true
	}
	worst, best := t.worstAndBest()
	return worst.Sign() == 0, worst.Sign() == 0 || best.Sign() == 0
}

// PriceBounds is the lowest and highest price Open accepts; it accepts every price between them.
// The zero Terms accepts none: its lowest is above its highest.
func (t Terms) PriceBounds() (lowest, highest int64) {
	first := t.legs[0]
	switch {
	case t.count == 0:
		return 1, 0
	case t.settlement == Cash:
		worst, best := t.worstAndBest()
		return -below(worst), below(best)
	case t.IsCollar() && first.Ratio < 0:
		return -below(new(big.Int).SetUint64(first.Strike)), math.MaxInt64
	case t.IsCollar():
		return math.MinInt64, below(new(big.Int).SetUint64(first.Strike))
	case first.Ratio > 0:
		return 1, math.MaxInt64
	default:
		return math.MinInt64, -1
	}
}

// below is the highest price under limit, or zero.
func below(limit *big.Int) int64 {
	if limit.Sign() == 0 {
		return 0
	}
	last := new(big.Int).Sub(limit, big.NewInt(1))
	if !last.IsInt64() {
		return math.MaxInt64
	}
	return last.Int64()
}

// Scale is a quantity in underlying atoms and both mints' decimals.
type Scale struct {
	Quantity           uint64
	QuoteDecimals      uint8
	UnderlyingDecimals uint8
}

// Lock is what a side locks at open: underlying atoms, or quote atoms.
type Lock struct {
	Underlying bool
	Atoms      uint64
}

// Collateral is what this side locks at open.
func (t Terms) Collateral(scale Scale) (Lock, error) {
	if t.count == 0 {
		return Lock{}, termsError("empty package")
	}
	if t.settlement == Cash {
		worst, _ := t.worstAndBest()
		atoms, err := quoteAtoms(worst, scale, true)
		return Lock{Atoms: atoms}, err
	}
	first := t.legs[0]
	if first.Ratio > 0 && !t.IsCollar() {
		return Lock{}, nil
	}
	if first.Kind == Call || first.Ratio > 0 {
		return Lock{Underlying: true, Atoms: scale.Quantity}, nil
	}
	atoms, err := quoteAtoms(new(big.Int).SetUint64(first.Strike), scale, false)
	return Lock{Atoms: atoms}, err
}

// MakerCollateral is what the maker locks when these are the taker's terms.
func (t Terms) MakerCollateral(scale Scale) (Lock, error) { return t.Negate().Collateral(scale) }

type FeeRates struct {
	PremiumBps uint16 `json:"premium_bps"`
	VolumeBps  uint16 `json:"volume_bps"`
}

// Fee is the premium and protocol fee of a fill, in quote atoms.
type Fee struct {
	GrossPremium uint64
	ProtocolFee  uint64
	NetPremium   uint64
	PayerPremium uint64
}

// Fee computes the fee as the program charges it.
func (t Terms) Fee(price int64, scale Scale, rates FeeRates) (Fee, error) {
	if t.count == 0 {
		return Fee{}, termsError("empty package")
	}
	if rates.PremiumBps > 10_000 || rates.VolumeBps > 10_000 {
		return Fee{}, termsError("a fee rate is above 10000 bps")
	}
	gross, err := quoteAtoms(new(big.Int).SetUint64(magnitude(price)), scale, false)
	if err != nil {
		return Fee{}, err
	}
	notional := new(big.Int)
	if t.settlement == Cash {
		worst, best := t.worstAndBest()
		for _, side := range []*big.Int{worst, best} {
			atoms, err := quoteAtoms(side, scale, true)
			if err != nil {
				return Fee{}, err
			}
			notional.Add(notional, new(big.Int).SetUint64(atoms))
		}
	} else {
		atoms, err := quoteAtoms(new(big.Int).SetUint64(t.legs[t.count-1].Strike), scale, false)
		if err != nil {
			return Fee{}, err
		}
		notional.SetUint64(atoms)
	}
	if !notional.IsUint64() {
		return Fee{}, termsError("amount overflow")
	}
	fee := bpsUp(notional.Uint64(), rates.VolumeBps)
	if _, single := t.PhysicalSingle(); single {
		fee = min(fee, bpsUp(gross, rates.PremiumBps))
	}
	return Fee{gross, fee, gross - min(fee, gross), max(gross, fee)}, nil
}

func bpsUp(amount uint64, bps uint16) uint64 {
	return amount/10_000*uint64(bps) + (amount%10_000*uint64(bps)+9_999)/10_000
}

func quoteAtoms(perUnit *big.Int, scale Scale, roundUp bool) (uint64, error) {
	if scale.QuoteDecimals > 18 || scale.UnderlyingDecimals > 18 {
		return 0, termsError("unsupported mint decimals")
	}
	numerator := new(big.Int).Mul(perUnit, new(big.Int).SetUint64(scale.Quantity))
	numerator.Mul(numerator, pow10(scale.QuoteDecimals))
	denominator := new(big.Int).Mul(big.NewInt(PriceScale), pow10(scale.UnderlyingDecimals))
	atoms, rest := numerator.QuoRem(numerator, denominator, new(big.Int))
	if roundUp && rest.Sign() != 0 {
		atoms.Add(atoms, big.NewInt(1))
	}
	if !atoms.IsUint64() {
		return 0, termsError("amount overflow")
	}
	return atoms.Uint64(), nil
}

func pow10(exponent uint8) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(exponent)), nil)
}

func magnitude(price int64) uint64 {
	if price < 0 {
		return -uint64(price)
	}
	return uint64(price)
}

type Rounding uint8

const (
	Floor Rounding = iota
	Ceil
)

// PriceFromFloat scales a price in quote tokens per underlying token exactly to PriceScale.
func PriceFromFloat(value float64, rounding Rounding) (int64, error) {
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return 0, termsError("price is not finite")
	}
	scaled := new(big.Rat).SetFloat64(value)
	scaled.Mul(scaled, new(big.Rat).SetInt64(PriceScale))
	units, rest := new(big.Int).DivMod(scaled.Num(), scaled.Denom(), new(big.Int))
	if rounding == Ceil && rest.Sign() != 0 {
		units.Add(units, big.NewInt(1))
	}
	if !units.IsInt64() {
		return 0, termsError("price is out of range")
	}
	return units.Int64(), nil
}

// ChainTerms is a package from the holder's side, as the program stores it.
type ChainTerms struct {
	PositionType PositionType
	Strike       uint64
	Legs         [legsBytes]byte
	Payer        Payer
}

// Opened is the taker's package at a signed price, as the program opens it.
type Opened struct {
	Chain         ChainTerms
	TakerIsHolder bool
	Price         uint64
}

// Open maps a signed price to the program's position. A positive price means the taker pays.
func (t Terms) Open(price int64) (Opened, error) {
	if t.count == 0 {
		return Opened{}, termsError("empty package")
	}
	atoms := magnitude(price)
	if leg, single := t.PhysicalSingle(); single {
		long := leg.Ratio > 0
		if price == 0 || (price > 0) != long {
			return Opened{}, termsError("a single option's price is nonzero and signed by its side")
		}
		kind := CoveredCall
		if leg.Kind == Put {
			kind = CashSecuredPut
		}
		return Opened{ChainTerms{PositionType: kind, Strike: leg.Strike}, long, atoms}, nil
	}
	if t.settlement == Cash {
		_, best := t.worstAndBest()
		holds := price > 0 || (price == 0 && best.Sign() > 0)
		holder := t.holderSide(holds)
		_, gain := holder.worstAndBest()
		if new(big.Int).SetUint64(atoms).Cmp(gain) >= 0 {
			return Opened{}, termsError("the premium payer cannot gain more than it pays")
		}
		chain := ChainTerms{PositionType: Structure, Legs: holder.encode()}
		return Opened{chain, holds, atoms}, nil
	}
	holds := t.legs[0].Ratio < 0
	payer := PayerHolder
	if (price < 0) == holds {
		payer = PayerWriter
		if atoms >= t.legs[0].Strike {
			return Opened{}, termsError("the premium payer cannot gain more than it pays")
		}
	}
	chain := ChainTerms{PositionType: Collar, Legs: t.holderSide(holds).encode(), Payer: payer}
	return Opened{chain, holds, atoms}, nil
}

func (t Terms) holderSide(takerHolds bool) Terms {
	if takerHolds {
		return t
	}
	return t.Negate()
}

func (t Terms) encode() (out [legsBytes]byte) {
	out[0] = byte(t.count)
	for i, leg := range t.legs[:t.count] {
		at := out[1+i*legBytes:]
		binary.LittleEndian.PutUint64(at, leg.Strike)
		if leg.Kind == Put {
			at[8] = 1
		}
		at[9] = byte(leg.Ratio)
	}
	return out
}
