package acta

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
)

var testWindow = QuoteWindow{100, 90}

const testNow = 1_799_999_000

func testRfq(expiry int64) RfqBroadcast {
	return RfqBroadcast{
		RfqID: "rfq",
		MarketDescriptor: MarketDescriptor{
			ProgramID:      ProgramID,
			MarketPDA:      must(marketPDA(ProgramID, key(1), key(2), expiry)),
			UnderlyingMint: key(1),
			QuoteMint:      key(2),
			ExpiryTS:       expiry,
		},
		Terms:        must(NewTerms(Physical, Leg{Call, 100_000_000_000, -1})),
		Quantity:     1_000_000,
		ExpiresAt:    testNow + 30,
		TakerOwner:   key(3),
		OrderOptions: OrderOptions{"ladder", []string{"100000000000", "110000000000"}},
		Deal:         Deal{Type: "regular"},
	}
}

func bind(rfq RfqBroadcast) (*RfqBinding, error) { return BindRfq(rfq, 6, 6, ProgramID) }

func TestBindRefusesBadRfqs(t *testing.T) {
	for name, change := range map[string]func(*RfqBroadcast){
		"program":  func(r *RfqBroadcast) { r.MarketDescriptor.ProgramID = key(9) },
		"expiry":   func(r *RfqBroadcast) { r.MarketDescriptor.ExpiryTS++ },
		"quantity": func(r *RfqBroadcast) { r.Quantity = 0 },
		"taker":    func(r *RfqBroadcast) { r.TakerOwner = solana.PublicKey{} },
		"terms":    func(r *RfqBroadcast) { r.Terms = Terms{} },
		"deal":     func(r *RfqBroadcast) { r.Deal.Type = "gift" },
		"options":  func(r *RfqBroadcast) { r.OrderOptions.Strikes = []string{"110000000000"} },
		"strike":   func(r *RfqBroadcast) { r.OrderOptions.Strikes[1] = "0" },
		"option":   func(r *RfqBroadcast) { r.OrderOptions.Type = "any" },
		"no steps": func(r *RfqBroadcast) { r.OrderOptions.Strikes = nil },
		"ladder of a collar": func(r *RfqBroadcast) {
			r.Terms = must(NewTerms(Physical, Leg{Put, 100_000_000_000, 1}, Leg{Call, 110_000_000_000, -1}))
		},
		"no terms": func(r *RfqBroadcast) { r.Terms, r.OrderOptions = Terms{}, OrderOptions{Type: "exact"} },
	} {
		rfq := testRfq(testNow + 1000)
		change(&rfq)
		if _, err := bind(rfq); !errors.Is(err, ErrQuote) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestOrderLimits(t *testing.T) {
	binding := must(bind(testRfq(testNow + 1000)))
	good := QuoteParams{
		Price: -5_000_000_000, ValidUntil: testNow + 300, MakerOwner: key(4),
		Window: testWindow, Terms: binding.OfferedTerms[1],
	}
	equal(t, "strike", must(binding.order(good, testNow)).Terms.Strike, uint64(110_000_000_000))
	for _, validUntil := range []int64{testNow + 100, testNow + 1000} {
		params := good
		params.ValidUntil = validUntil
		_, err := binding.order(params, testNow)
		equal(t, "the first and the last validity", err, nil)
	}
	notOffered := must(NewTerms(Physical, Leg{Call, 120_000_000_000, -1}))
	for message, change := range map[string]func(*QuoteParams){
		"before the venue minimum":   func(p *QuoteParams) { p.ValidUntil = testNow + 99 },
		"after the market expiry":    func(p *QuoteParams) { p.ValidUntil = testNow + 1001 },
		"does not offer these terms": func(p *QuoteParams) { p.Terms = notOffered },
		"rounds to zero":             func(p *QuoteParams) { p.Price = -1 },
		"signed by its side":         func(p *QuoteParams) { p.Price = 5_000_000_000 },
		"needs a maker owner":        func(p *QuoteParams) { p.MakerOwner = solana.PublicKey{} },
		"needs the venue's window":   func(p *QuoteParams) { p.Window = QuoteWindow{} },
	} {
		params := good
		change(&params)
		_, err := binding.order(params, testNow)
		if !errors.Is(err, ErrQuote) || !strings.Contains(err.Error(), message) {
			t.Errorf("%s: got %v", message, err)
		}
	}
}

func TestAnOpenRfqBindsWithTheDescriptorOfItsMarket(t *testing.T) {
	rfq := testRfq(testNow + 1000)
	market := rfq.MarketDescriptor
	var wire map[string]any
	if err := json.Unmarshal(must(json.Marshal(rfq)), &wire); err != nil {
		t.Fatal(err)
	}
	delete(wire, "market_descriptor")
	delete(wire, "sent_at")
	wire["market_pda"], wire["quotes_count"], wire["best_price"] = market.MarketPDA, 0, nil
	var row ActiveRfqInfo
	if err := json.Unmarshal(must(json.Marshal(wire)), &row); err != nil {
		t.Fatal(err)
	}
	equal(t, "market", row.MarketPDA, market.MarketPDA)
	if _, err := bind(row.RfqBroadcast); err == nil || !strings.Contains(err.Error(), "descriptor") {
		t.Errorf("got %v", err)
	}
	row.MarketDescriptor = market
	equal(t, "binding", must(bind(row.RfqBroadcast)), must(bind(rfq)))
}

func TestStandingOrderAllocations(t *testing.T) {
	var wire map[string]struct {
		Data RfqBroadcast `json:"data"`
	}
	load(t, "structures_wire.json", &wire)
	equal(t, "allocations", wire["AccumulatorRfqBroadcast"].Data.Deal.Allocations, []Allocation{
		{solana.MustPublicKeyFromBase58("Fz9q7wAq2Yc2jW8vK5mUe1tGJvW7r3bQ6m1nC4s5d7Ex"), 50_000},
		{solana.MustPublicKeyFromBase58("4WfbkL2bewdXcoxpqjjau4FynhwCt4KeEiSYKLESRfgy"), 15_000},
	})
}

func TestStandingOrderStaysInsideItsHandout(t *testing.T) {
	rfq := testRfq(testNow + 1000)
	rfq.Deal = Deal{Type: "standing_order", HandoutEnd: testNow + 400}
	rfq.ExpiresAt = testNow + 60
	binding := must(bind(rfq))
	for validUntil, accepted := range map[int64]bool{
		testNow + 400: true, testNow + 401: false, testNow + 150: false,
	} {
		_, err := binding.order(QuoteParams{
			Price: -5_000_000_000, ValidUntil: validUntil, MakerOwner: key(4),
			Window: testWindow, Terms: rfq.Terms,
		}, testNow)
		equal(t, "accepted", err == nil, accepted)
	}
}

func TestSignedQuoteVerifies(t *testing.T) {
	signer := must(NewSigner(solana.NewWallet().PrivateKey))
	now := time.Now().Unix()
	quote := must(must(bind(testRfq(now+1000))).SignQuote(context.Background(), signer, QuoteParams{
		Price: -5_000_000_000, ValidUntil: now + 300, Nonce: NewNonceGenerator().Next(),
		MakerOwner: key(4), Window: testWindow,
	}))
	id := must(hex.DecodeString(quote.OrderID))
	signature := must(solana.SignatureFromBase58(quote.Signature))
	equal(t, "signature", signature.Verify(signer.PublicKey(), id), true)
}

func TestPrintingASignerHidesItsKey(t *testing.T) {
	wallet := solana.NewWallet().PrivateKey
	signer := must(NewSigner(wallet))
	secret := []byte(wallet[:8])
	leaks := []string{
		wallet.String(), hex.EncodeToString(secret), strings.Trim(fmt.Sprint(secret), "[]"),
		strings.Trim(fmt.Sprintf("%#v", secret), "[]byte{}"),
	}
	for _, value := range []any{
		signer, Config{Signer: signer}, &Config{Signer: signer}, struct{ hidden Signer }{signer},
	} {
		for _, format := range []string{"%v", "%+v", "%#v", "%s", "%d", "%x"} {
			text := fmt.Sprintf(format, value)
			for _, leak := range leaks {
				if strings.Contains(text, leak) {
					t.Errorf("%s of %T prints the key", format, value)
				}
			}
		}
	}
}

type wrongSigner struct{ Signer }

func (wrongSigner) PublicKey() solana.PublicKey { return key(4) }

func TestAWrongSignatureIsRefused(t *testing.T) {
	signer := wrongSigner{must(NewSigner(solana.NewWallet().PrivateKey))}
	if _, err := signVerified(context.Background(), signer, []byte("m")); !errors.Is(err, ErrSignature) {
		t.Fatal(err)
	}
}

func TestLoginChallenges(t *testing.T) {
	body := "Nonce: " + strings.Repeat("a", 64) + "\nIssued At: 2026-12-25T10:00:00Z\n"
	vault := authPrefix + "Wallet: " + key(4).String() + "\n" + body + "\nVault: " + key(3).String()
	if err := errors.Join(
		checkMakerChallenge(authPrefix+body), checkVaultChallenge(vault, key(4), key(3)),
	); err != nil {
		t.Fatal(err)
	}
	good := authPrefix + body
	for _, text := range []string{
		"", "pay me", good + "x", strings.Replace(good, "12-25", "13-25", 1), vault, body,
		strings.Replace(good, "authenticate", "Authenticate", 1),
	} {
		if checkMakerChallenge(text) == nil {
			t.Errorf("accepted %q", text)
		}
	}
	if checkVaultChallenge(vault, key(3), key(4)) == nil {
		t.Error("accepted another vault")
	}
}

func TestPriceRounding(t *testing.T) {
	equal(t, "exact", must(PriceFromFloat(1.5, Floor)), int64(1_500_000_000))
	for _, value := range []float64{0.1, -0.1} {
		equal(t, "ceil", must(PriceFromFloat(value, Ceil)), must(PriceFromFloat(value, Floor))+1)
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), 1e10} {
		if _, err := PriceFromFloat(value, Floor); err == nil {
			t.Errorf("accepted %v", value)
		}
	}
}

func TestPriceBoundsMatchOpen(t *testing.T) {
	var vectors []struct {
		Input json.RawMessage `json:"input"`
	}
	load(t, "open_order_vectors.json", &vectors)
	checked := 0
	for _, vector := range vectors {
		var terms Terms
		if json.Unmarshal(vector.Input, &terms) != nil {
			continue
		}
		checked++
		lowest, highest := terms.PriceBounds()
		prices := []int64{lowest, 0, highest}
		if lowest > math.MinInt64 {
			prices = append(prices, lowest-1)
		}
		if highest < math.MaxInt64 {
			prices = append(prices, highest+1)
		}
		for _, price := range prices {
			_, err := terms.Open(price)
			if inside := lowest <= price && price <= highest; inside != (err == nil) {
				t.Errorf("%s at %d: %v", vector.Input, price, err)
			}
		}
	}
	equal(t, "checked", checked > 10, true)
}

func TestPriceBoundsAndTakerHolds(t *testing.T) {
	const k = PriceScale
	type bounds struct{ lowest, highest int64 }
	for _, test := range []struct {
		terms        Terms
		want         bounds
		holds, fixed bool
	}{
		{must(NewTerms(Physical, Leg{Call, 100 * k, 1})), bounds{1, math.MaxInt64}, true, true},
		{must(NewTerms(Physical, Leg{Put, 100 * k, -1})), bounds{math.MinInt64, -1}, false, true},
		{
			must(NewTerms(Physical, Leg{Put, 90 * k, 1}, Leg{Call, 120 * k, -1})),
			bounds{math.MinInt64, 90*k - 1}, false, true,
		},
		{
			must(NewTerms(Physical, Leg{Put, 90 * k, -1}, Leg{Call, 120 * k, 1})),
			bounds{1 - 90*k, math.MaxInt64}, true, true,
		},
		{must(NewTerms(Cash, Leg{Call, 100 * k, 1}, Leg{Call, 110 * k, -1})), bounds{0, 10*k - 1}, true, true},
		{must(NewTerms(Cash, Leg{Call, 100 * k, -1}, Leg{Call, 110 * k, 1})), bounds{1 - 10*k, 0}, false, true},
		{must(NewTerms(Cash, Leg{Put, math.MaxUint64, 1})), bounds{0, math.MaxInt64}, true, true},
		{
			must(NewTerms(
				Cash, Leg{Put, 80 * k, 1}, Leg{Put, 90 * k, -1}, Leg{Call, 110 * k, 1}, Leg{Call, 120 * k, -1},
			)),
			bounds{1 - 10*k, 10*k - 1}, false, false,
		},
	} {
		lowest, highest := test.terms.PriceBounds()
		equal(t, "bounds", bounds{lowest, highest}, test.want)
		holds, fixed := test.terms.TakerHolds()
		equal(t, "fixed", fixed, test.fixed)
		if fixed {
			equal(t, "holds", holds, test.holds)
		}
	}
}

func TestRefusedPackages(t *testing.T) {
	const k = PriceScale
	for name, terms := range map[string]termsWire{
		"no legs":         {Cash, nil},
		"five legs":       {Cash, []Leg{{Put, 1, 1}, {Put, 2, 1}, {Put, 3, 1}, {Put, 4, 1}, {Put, 5, 1}}},
		"ratio 5":         {Cash, []Leg{{Put, 100 * k, 5}}},
		"ratio 0":         {Cash, []Leg{{Put, 100 * k, 0}}},
		"strike 0":        {Cash, []Leg{{Put, 0, 1}, {Put, 100 * k, 1}}},
		"duplicate":       {Cash, []Leg{{Put, 100 * k, 1}, {Put, 100 * k, 2}}},
		"unbounded":       {Cash, []Leg{{Call, 100 * k, 2}, {Call, 110 * k, -1}}},
		"two calls":       {Physical, []Leg{{Call, 100 * k, 2}}},
		"strangle":        {Physical, []Leg{{Put, 90 * k, 1}, {Call, 120 * k, 1}}},
		"double collar":   {Physical, []Leg{{Put, 90 * k, 2}, {Call, 120 * k, -2}}},
		"flat collar":     {Physical, []Leg{{Put, 90 * k, 1}, {Call, 90 * k, -1}}},
		"unknown kind":    {Physical, []Leg{{"Put", 90 * k, 1}}},
		"unknown setting": {"none", []Leg{{Put, 90 * k, 1}}},
	} {
		if _, err := NewTerms(terms.Settlement, terms.Legs...); !errors.Is(err, ErrTerms) {
			t.Errorf("%s: got %v", name, err)
		}
	}
}

func TestAmountsAtTheirLimits(t *testing.T) {
	const k = PriceScale
	put := func(strike uint64, ratio int8) Terms { return must(NewTerms(Cash, Leg{Put, strike, ratio})) }
	atoms := func(terms Terms, scale Scale) uint64 { return must(terms.Collateral(scale)).Atoms }
	equal(t, "ratio 4 and strike 1", atoms(put(1, -4), Scale{k, 6, 6}), uint64(4))
	equal(t, "nothing at risk", atoms(put(1, 4), Scale{k, 6, 6}), uint64(0))
	equal(t, "the largest amount", atoms(put(k, -1), Scale{math.MaxUint64, 18, 18}), uint64(math.MaxUint64))
	equal(t, "18 decimals to 0", atoms(put(2*k, -1), Scale{3, 18, 0}), uint64(6_000_000_000_000_000_000))

	half := Scale{1, 6, 6}
	wide := must(NewTerms(Cash, Leg{Put, 3 * k / 2, 1}))
	equal(t, "volume fee of a rounded notional", must(wide.Fee(k, half, FeeRates{0, 10_000})), Fee{1, 2, 0, 2})
	option := must(NewTerms(Physical, Leg{Call, 3 * k / 2, 1}))
	equal(t, "volume fee of a truncated strike", must(option.Fee(3*k, half, FeeRates{10_000, 10_000})), Fee{3, 1, 2, 3})
	equal(t, "no fee", must(wide.Fee(k, half, FeeRates{})), Fee{1, 0, 1, 1})
	condor := must(NewTerms(
		Cash, Leg{Put, 1 * k, 1}, Leg{Put, 2 * k, -1}, Leg{Call, 3 * k, 1}, Leg{Call, 4 * k, -1},
	))
	if _, err := condor.Fee(0, Scale{math.MaxUint64, 6, 6}, FeeRates{}); !errors.Is(err, ErrTerms) {
		t.Errorf("two sides above a u64: %v", err)
	}
}

func TestRefusedAmounts(t *testing.T) {
	put := must(NewTerms(Physical, Leg{Put, math.MaxUint64, -1}))
	cash := must(NewTerms(Cash, Leg{Put, math.MaxUint64, -1}))
	scale := Scale{1_000_000, 6, 6}
	must(put.Fee(-PriceScale, scale, FeeRates{10_000, 10_000}))
	refused := func(name string, err error) {
		t.Helper()
		if !errors.Is(err, ErrTerms) {
			t.Errorf("%s: got %v", name, err)
		}
	}
	collateral := func(terms Terms, scale Scale) error {
		_, err := terms.Collateral(scale)
		return err
	}
	fee := func(terms Terms, rates FeeRates) error {
		_, err := terms.Fee(-PriceScale, scale, rates)
		return err
	}
	refused("overflow", collateral(put, Scale{math.MaxUint64, 6, 6}))
	refused("cash overflow", collateral(cash, Scale{math.MaxUint64, 6, 6}))
	small := must(NewTerms(Physical, Leg{Put, PriceScale, -1}))
	refused("quote decimals", collateral(small, Scale{1, 19, 6}))
	refused("underlying decimals", collateral(small, Scale{1, 6, 19}))
	refused("premium rate", fee(put, FeeRates{10_001, 0}))
	refused("volume rate", fee(put, FeeRates{0, 10_001}))
	refused("zero terms collateral", collateral(Terms{}, scale))
	refused("zero terms fee", fee(Terms{}, FeeRates{}))
	_, err := Terms{}.Open(PriceScale)
	refused("zero terms open", err)
	if lowest, highest := (Terms{}).PriceBounds(); lowest <= highest {
		t.Errorf("the zero terms accept %d to %d", lowest, highest)
	}
}
