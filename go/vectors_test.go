package acta

import (
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"reflect"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gagliardetto/solana-go"
)

func load(t *testing.T, name string, into any) {
	t.Helper()
	data, err := os.ReadFile("../tests/fixtures/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, into); err != nil {
		t.Fatal(err)
	}
}

func key(seed byte) (out solana.PublicKey) {
	for i := range out {
		out[i] = seed
	}
	return out
}

func must[T any](value T, err error) T {
	if err != nil {
		panic(err)
	}
	return value
}

func lock(value Lock) map[string]string {
	asset := "quote"
	if value.Underlying {
		asset = "underlying"
	}
	return map[string]string{asset: strconv.FormatUint(value.Atoms, 10)}
}

func equal(t *testing.T, name string, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Errorf("%s:\n got %v\nwant %v", name, got, want)
	}
}

func TestOpenOrderVectors(t *testing.T) {
	var vectors []struct {
		Input struct {
			Name       string          `json:"name"`
			Settlement Settlement      `json:"settlement"`
			Legs       json.RawMessage `json:"legs"`
			Price      int64           `json:"price,string"`
			Fees       FeeRates        `json:"fees"`
		} `json:"input"`
		Expected struct {
			Error      string                       `json:"error"`
			Collateral map[string]map[string]string `json:"collateral"`
			Fee        struct {
				Gross    uint64 `json:"gross,string"`
				Protocol uint64 `json:"protocol,string"`
			} `json:"fee"`
			GrossPrice   uint64       `json:"gross_price,string"`
			IsTakerBuy   bool         `json:"is_taker_buy"`
			Legs         string       `json:"legs"`
			OrderID      string       `json:"order_id"`
			Payer        Payer        `json:"payer"`
			PositionType PositionType `json:"position_type"`
			Strike       uint64       `json:"strike,string"`
		} `json:"expected"`
	}
	load(t, "open_order_vectors.json", &vectors)
	scale := Scale{2_000_000, 6, 6}
	for _, vector := range vectors {
		t.Run(vector.Input.Name, func(t *testing.T) {
			in, want := vector.Input, vector.Expected
			wire := must(json.Marshal(map[string]any{"settlement": in.Settlement, "legs": in.Legs}))
			var terms Terms
			if err := json.Unmarshal(wire, &terms); err != nil {
				equal(t, "refusal", want.Error, "terms")
				return
			}
			var sent, given any
			_ = json.Unmarshal(must(json.Marshal(terms)), &sent)
			_ = json.Unmarshal(wire, &given)
			equal(t, "wire", sent, given)
			equal(t, "collateral", map[string]map[string]string{
				"taker": lock(must(terms.Collateral(scale))),
				"maker": lock(must(terms.MakerCollateral(scale))),
			}, want.Collateral)
			opened, err := terms.Open(in.Price)
			if err != nil {
				if !errors.Is(err, ErrTerms) || want.Error == "" || want.Error == "terms" {
					t.Fatalf("got %v, want %q", err, want.Error)
				}
				return
			}
			equal(t, "refusal", want.Error, "")
			fee := must(terms.Fee(in.Price, scale, in.Fees))
			equal(t, "fee", []uint64{fee.GrossPremium, fee.ProtocolFee},
				[]uint64{want.Fee.Gross, want.Fee.Protocol})
			id := Order{
				ProgramID:  key(4),
				IsTakerBuy: opened.TakerIsHolder,
				Terms:      opened.Chain,
				Market:     key(1),
				Quantity:   scale.Quantity,
				GrossPrice: opened.Price,
				ValidUntil: 123,
				Maker:      key(2),
				Taker:      key(3),
				Nonce:      999,
			}.ID()
			equal(t, "order", []any{
				opened.Price, opened.TakerIsHolder, hex.EncodeToString(opened.Chain.Legs[:]),
				hex.EncodeToString(id[:]), opened.Chain.Payer, opened.Chain.PositionType,
				opened.Chain.Strike,
			}, []any{
				want.GrossPrice, want.IsTakerBuy, want.Legs, want.OrderID, want.Payer,
				want.PositionType, want.Strike,
			})
		})
	}
}

func TestTermsVectors(t *testing.T) {
	var vectors []struct {
		Name               string          `json:"name"`
		Settlement         Settlement      `json:"settlement"`
		Legs               json.RawMessage `json:"legs"`
		Marks              []float64       `json:"marks"`
		Price              int64           `json:"price,string"`
		Quantity           uint64          `json:"quantity,string"`
		UnderlyingDecimals uint8           `json:"underlying_decimals"`
		QuoteDecimals      uint8           `json:"quote_decimals"`
		Fees               FeeRates        `json:"fees"`
		Expected           json.RawMessage `json:"expected"`
	}
	load(t, "terms_vectors.json", &vectors)
	equal(t, "vectors", len(vectors), 22)
	for _, v := range vectors {
		found := func() any {
			var terms Terms
			wire := must(json.Marshal(map[string]any{"settlement": v.Settlement, "legs": v.Legs}))
			if json.Unmarshal(wire, &terms) != nil {
				return map[string]any{"error": "terms"}
			}
			scale := Scale{v.Quantity, v.QuoteDecimals, v.UnderlyingDecimals}
			if _, err := terms.Fee(0, Scale{}, v.Fees); err != nil {
				return map[string]any{"error": "fees"}
			}
			if _, err := terms.Open(v.Price); err != nil {
				return map[string]any{"error": "price"}
			}
			taker, takerErr := terms.Collateral(scale)
			maker, makerErr := terms.MakerCollateral(scale)
			fee, feeErr := terms.Fee(v.Price, scale, v.Fees)
			if errors.Join(takerErr, makerErr, feeErr) != nil {
				return map[string]any{"error": "overflow"}
			}
			var legs []Leg
			_ = json.Unmarshal(v.Legs, &legs)
			lowest, highest := terms.PriceBounds()
			atoms := func(value uint64) string { return strconv.FormatUint(value, 10) }
			return map[string]any{
				"price_bounds": map[string]string{
					"min": strconv.FormatInt(lowest, 10), "max": strconv.FormatInt(highest, 10),
				},
				"value": terms.Value(func(leg Leg) float64 {
					for i, given := range legs {
						if given == leg {
							return v.Marks[i]
						}
					}
					panic("a leg that was not given")
				}),
				"collateral": map[string]any{"taker": lock(taker), "maker": lock(maker)},
				"fee": map[string]string{
					"gross": atoms(fee.GrossPremium), "protocol": atoms(fee.ProtocolFee),
					"net": atoms(fee.NetPremium), "payer": atoms(fee.PayerPremium),
				},
			}
		}
		equalJSON(t, v.Name, found(), v.Expected)
	}
}

func equalJSON(t *testing.T, name string, got any, want json.RawMessage) {
	t.Helper()
	var gotValue, wantValue any
	_ = json.Unmarshal(must(json.Marshal(got)), &gotValue)
	_ = json.Unmarshal(want, &wantValue)
	equal(t, name, gotValue, wantValue)
}

func TestStructureVectors(t *testing.T) {
	var vectors struct {
		Scale struct {
			Quantity           uint64 `json:"quantity,string"`
			QuoteDecimals      uint8  `json:"quote_decimals"`
			UnderlyingDecimals uint8  `json:"underlying_decimals"`
		} `json:"scale"`
		Structures []struct {
			Name       string `json:"name"`
			Input      []Leg  `json:"input"`
			Encoded    string `json:"encoded"`
			Collateral struct {
				Holder uint64 `json:"holder,string"`
				Writer uint64 `json:"writer,string"`
			} `json:"collateral"`
			Losses struct {
				Holder int64 `json:"holder,string"`
				Writer int64 `json:"writer,string"`
			} `json:"losses"`
			Settlements []struct {
				Price  uint64 `json:"price,string"`
				Payoff int64  `json:"payoff,string"`
			} `json:"settlements"`
		} `json:"structures"`
		Collars []struct {
			PutStrike  uint64 `json:"put_strike,string"`
			CallStrike uint64 `json:"call_strike,string"`
			Encoded    string `json:"encoded"`
			Amounts    struct {
				PutNotional uint64 `json:"put_notional,string"`
				Underlying  uint64 `json:"underlying,string"`
			} `json:"amounts"`
		} `json:"collars"`
	}
	load(t, "structure_vectors.json", &vectors)
	equal(t, "structures", []int{len(vectors.Structures), len(vectors.Collars)}, []int{7, 2})
	scale := Scale(vectors.Scale)
	check := func(name string, holder Terms, encoded string, own, writer Lock) {
		legs := holder.encode()
		equal(t, name, hex.EncodeToString(legs[:]), encoded)
		equal(t, name, []Lock{
			must(holder.Collateral(scale)), must(holder.MakerCollateral(scale)),
		}, []Lock{own, writer})
	}
	for _, v := range vectors.Structures {
		holder := must(NewTerms(Cash, v.Input...))
		check(v.Name, holder, v.Encoded, Lock{Atoms: v.Collateral.Holder}, Lock{Atoms: v.Collateral.Writer})
		worst, best := holder.worstAndBest()
		equal(t, v.Name, []*big.Int{worst, best},
			[]*big.Int{big.NewInt(v.Losses.Holder), big.NewInt(v.Losses.Writer)})
		for _, at := range v.Settlements {
			equal(t, v.Name, holder.Payoff(at.Price).Int64(), at.Payoff)
		}
	}
	for _, v := range vectors.Collars {
		holder := must(NewTerms(Physical, Leg{Put, v.PutStrike, -1}, Leg{Call, v.CallStrike, 1}))
		check("collar", holder, v.Encoded, Lock{Atoms: v.Amounts.PutNotional},
			Lock{Underlying: true, Atoms: v.Amounts.Underlying})
	}
}

func TestQuoteVectors(t *testing.T) {
	var vectors []struct {
		QuoteWindow
		Name               string           `json:"name"`
		Rfq                RfqBroadcast     `json:"rfq"`
		UnderlyingDecimals uint8            `json:"underlying_decimals"`
		QuoteDecimals      uint8            `json:"quote_decimals"`
		Now                int64            `json:"now"`
		Terms              Terms            `json:"terms"`
		Price              int64            `json:"price,string"`
		ValidUntil         int64            `json:"valid_until"`
		Nonce              uint64           `json:"nonce,string"`
		MakerOwner         solana.PublicKey `json:"maker_owner"`
		SignerSeed         string           `json:"signer_seed"`
		Quote              json.RawMessage  `json:"quote"`
	}
	load(t, "quote_vectors.json", &vectors)
	equal(t, "vectors", len(vectors), 13)
	for _, v := range vectors {
		synctest.Test(t, func(t *testing.T) {
			time.Sleep(time.Until(time.Unix(v.Now, 0)))
			seed := ed25519.NewKeyFromSeed(must(hex.DecodeString(v.SignerSeed)))
			signer := must(NewSigner(solana.PrivateKey(seed)))
			binding := must(BindRfq(v.Rfq, v.UnderlyingDecimals, v.QuoteDecimals, ProgramID))
			quote, err := binding.SignQuote(t.Context(), signer, QuoteParams{
				Price: v.Price, ValidUntil: v.ValidUntil, Nonce: v.Nonce, MakerOwner: v.MakerOwner,
				Window: v.QuoteWindow, Terms: v.Terms,
			})
			if err != nil && !errors.Is(err, ErrQuote) {
				t.Errorf("%s: %v", v.Name, err)
			}
			equalJSON(t, v.Name, quote, v.Quote)
		})
	}
}

func TestOrderPreimageVectors(t *testing.T) {
	var vectors []struct {
		Name  string `json:"name"`
		Valid bool   `json:"valid"`
		Args  struct {
			ChainID      string       `json:"chain_id"`
			ProgramID    string       `json:"program_id"`
			IsTakerBuy   bool         `json:"is_taker_buy"`
			PositionType PositionType `json:"position_type"`
			Market       string       `json:"market"`
			Strike       uint64       `json:"strike,string"`
			Quantity     uint64       `json:"quantity,string"`
			GrossPrice   uint64       `json:"gross_price,string"`
			ValidUntil   uint64       `json:"valid_until,string"`
			Maker        string       `json:"maker"`
			Taker        string       `json:"taker"`
			Nonce        uint64       `json:"nonce,string"`
			Legs         string       `json:"legs"`
			Payer        Payer        `json:"payer"`
		} `json:"args"`
		Preimage string `json:"preimage_hex"`
		OrderID  string `json:"order_id"`
	}
	load(t, "order_preimage_vectors.json", &vectors)
	unhex := func(text string) solana.PublicKey {
		return solana.PublicKeyFromBytes(must(hex.DecodeString(text)))
	}
	checked := 0
	for _, vector := range vectors {
		args := vector.Args
		if !vector.Valid || args.ChainID != "0" {
			continue
		}
		checked++
		chain := ChainTerms{PositionType: args.PositionType, Strike: args.Strike, Payer: args.Payer}
		copy(chain.Legs[:], must(hex.DecodeString(args.Legs)))
		order := Order{
			ProgramID:  unhex(args.ProgramID),
			IsTakerBuy: args.IsTakerBuy,
			Terms:      chain,
			Market:     unhex(args.Market),
			Quantity:   args.Quantity,
			GrossPrice: args.GrossPrice,
			ValidUntil: args.ValidUntil,
			Maker:      unhex(args.Maker),
			Taker:      unhex(args.Taker),
			Nonce:      args.Nonce,
		}
		id := order.ID()
		equal(t, vector.Name, hex.EncodeToString(order.preimage()), vector.Preimage)
		equal(t, vector.Name, hex.EncodeToString(id[:]), vector.OrderID)
	}
	equal(t, "vectors checked", checked, 11)
}

type accountWire struct {
	Pubkey   string `json:"pubkey"`
	Signer   bool   `json:"signer"`
	Writable bool   `json:"writable"`
}

type instructionWire struct {
	ProgramID string        `json:"program_id"`
	Data      string        `json:"data"`
	Accounts  []accountWire `json:"accounts"`
}

func wireInstructions(instructions []solana.Instruction, err error) []instructionWire {
	var out []instructionWire
	for _, ix := range must(instructions, err) {
		wire := instructionWire{
			ProgramID: ix.ProgramID().String(),
			Data:      hex.EncodeToString(must(ix.Data())),
		}
		for _, account := range ix.Accounts() {
			wire.Accounts = append(wire.Accounts,
				accountWire{account.PublicKey.String(), account.IsSigner, account.IsWritable})
		}
		out = append(out, wire)
	}
	return out
}

func TestMakerInstructionVectors(t *testing.T) {
	var want map[string][]instructionWire
	load(t, "maker_ix_vectors.json", &want)
	owner, underlying, quote := key(1), key(3), key(4)
	b := Builder{FeePayer: key(2)}
	premium := Asset{quote, solana.TokenProgramID}
	call := PositionRef{
		key(5), key(6), CoveredCall, Asset{underlying, solana.Token2022ProgramID}, premium,
	}
	put := call
	put.Type = CashSecuredPut
	signing, err := b.UpdateQuoteSigningKey(owner, key(7))
	built := map[string][]instructionWire{
		"maker_deposit":            wireInstructions(b.MakerDeposit(owner, premium, 1_000_000)),
		"maker_deposit_sol":        wireInstructions(b.MakerDepositSOL(owner, 1_000_000)),
		"maker_withdraw":           wireInstructions(b.MakerWithdraw(owner, premium, 1_000_000)),
		"update_quote_signing_key": wireInstructions([]solana.Instruction{signing}, err),
		"fund_call":                wireInstructions(b.FundPosition(owner, call)),
		"fund_put":                 wireInstructions(b.FundPosition(owner, put)),
		"withdraw_call":            wireInstructions(b.WithdrawPositionFunds(owner, call)),
		"withdraw_put":             wireInstructions(b.WithdrawPositionFunds(owner, put)),
	}
	equal(t, "count", len(built), len(want))
	for name := range want {
		equal(t, name, built[name], want[name])
	}
}
