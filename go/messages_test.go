package acta

import (
	"bytes"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/gagliardetto/solana-go"
)

// Frames, requests and HTTP rows that the fixtures do not have, or not in every variant.
const samples = `
Error {"type":"RfqNotFound"}
Error {"type":"QuoteLocked","data":{"reason":"rfq_locked"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"live","rfq_version":2,"is_best":true,"best_price":"-5000000000"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"live","rfq_version":2,"is_best":false,"best_price":null}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"selected","rfq_version":3,"taker_owner":KEY,"price":"-5000000000","quantity":"1000000000","terms":TERMS,"signature_deadline_at":1710000040}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"refresh_requested","rfq_version":4,"terms":TERMS,"min_valid_until":1710000121,"reason":"expiring_soon"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"expired","rfq_version":4,"reason":"expired"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"released","rfq_version":4,"reason":"signature_timeout"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"lost","rfq_version":6,"reason":"filled"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"cancelled","rfq_version":4,"reason":"replaced"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"rejected","reason":{"quote_locked":"order_submitted"},"message":"no"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"rejected","reason":{"cap_exceeded":"caps_unavailable"},"message":"no"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"rejected","reason":{"cap_exceeded":{"maker_position_cap_exceeded":{"current":3,"limit":4}}},"message":"no"}}
QuoteCheck {"request_id":ID,"verdict":{"type":"admissible"}}
QuoteCheck {"request_id":ID,"verdict":{"type":"rejected","cap_detail":{"maker_insufficient_balance":{"available":"5","required":"18446744073709551615"}}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"maker_balance_empty":{"mint":KEY}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"market_oi_cap_exceeded":{"market_pda":KEY,"current":"7","limit":"9"}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"maker_notional_cap_exceeded":{"underlying_mint":KEY,"current":"7","limit":"9"}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"quote_liability_cap_exceeded":{"quote_mint":KEY,"current":"7","limit":"9"}}}
RfqUpdate {"rfq_id":ID,"rfq_version":3,"state":{"type":"locked","at":1710000030}}
RfqUpdate {"rfq_id":ID,"rfq_version":4,"state":{"type":"available","reason":"tx_failed","at":1710000015}}
RfqUpdate {"rfq_id":ID,"rfq_version":5,"state":{"type":"closed","reason":"filled","winner":{"maker_owner":KEY,"price":"-7","transaction_signature":"sig"},"at":1710000050}}
RfqUpdate {"rfq_id":ID,"rfq_version":5,"state":{"type":"closed","reason":"expired","winner":null,"at":1710000050}}
ActiveRfqs {"request_id":ID,"rfqs":[{"rfq_id":ID,"market_pda":KEY,"taker_owner":KEY,"terms":TERMS,"quantity":"5","expires_at":1710000050,"quotes_count":2,"best_price":"-7","order_options":{"type":"ladder","strikes":["160000000000"]},"deal":{"type":"regular"}}],"next_cursor":"after"}
MyActiveRfqs {"request_id":ID,"rfqs":[{"rfq_id":ID,"market_pda":KEY,"terms":TERMS,"quantity":"5","expires_at":1710000050,"state":"pending_signature","locked_order_id":HASH,"quotes_count":2,"best_price":null}],"next_cursor":null}
QuotesUpdate {"rfq_id":ID,"quotes":[{"rfq_id":ID,"terms":TERMS,"maker_owner":KEY,"price":"-50000000","valid_until":1710000350,"nonce":"18446744073709551615","order_id":HASH,"net_price":"-49750000"}]}
IndicativePricesRequest {"request_id":ID,"market_descriptor":{"program_id":KEY,"market_pda":KEY,"underlying_mint":KEY,"quote_mint":KEY,"expiry_ts":1710600000},"kind":"call","side":"sell","strikes":["150000000000","160000000000"]}
IndicativePricesResponse {"request_id":ID,"market_pda":KEY,"kind":"call","side":"sell","prices":[{"strike":"150000000000","price":"4200000000"}]}
IndicativePrices {"request_id":ID,"market_pda":KEY,"kind":"put","side":"buy","freshness":{"type":"no_data"},"strikes":[],"next_cursor":null}
SponsoredTxToSign {"order_id":HASH,"tx_base64":"AQAB","last_valid_block_height":312456789,"signature_deadline_at":1710000040}
OrderUpdate {"order_id":HASH,"order_version":1,"state":{"type":"accepted"}}
OrderUpdate {"order_id":HASH,"order_version":2,"state":{"type":"submitted","transaction_signature":"sig"}}
OrderUpdate {"order_id":HASH,"order_version":4,"state":{"type":"confirmed","position_pda":KEY}}
Reply {"request_id":ID,"result":{"type":"accepted"}}
Reply {"request_id":ID,"result":{"type":"subscribed","channels":["rfqs"]}}
PositionUpdated {"position":{"revision":{"slot":250000000,"transaction_index":12,"instruction_index":1},"pda":KEY,"market_pda":KEY,"underlying_mint":KEY,"underlying_symbol":"SOL","underlying_decimals":9,"quote_mint":KEY,"quote_symbol":"USDC","quote_decimals":6,"side":{"terms":TERMS,"premium":"-5000000000","premium_atoms":"-5000000","collateral":{"type":"underlying","atoms":"1000000000"}},"state":{"type":"settled","settlement":{"type":"physical","settlement_price":"100","is_otm":true,"received":{"underlying":"3","quote":"200"}}},"quantity":"1000000000","created_at":1710000042,"expiry_ts":1710600000,"underlying_price":{"price":"151000000000","published_at":1710000010}},"update_type":"settled"}
MakerPositions {"request_id":ID,"positions":[],"unrenderable":[{"pda":KEY,"market_pda":KEY,"created_at":1710000000,"missing":["quote_decimals"]}],"next_cursor":"opaque"}
MyTrades {"request_id":ID,"trades":[{"id":ID,"rfq_id":ID,"market_pda":KEY,"underlying_mint":KEY,"underlying_symbol":"SOL","underlying_decimals":9,"quote_mint":KEY,"quote_symbol":"USDC","quote_decimals":6,"terms":TERMS,"taker_owner":KEY,"quantity":"5","price":"-7","transaction_signature":"sig","position":{"type":"distributed","positions":[{"order":KEY,"position_pda":KEY,"quantity":"5"}],"filled":"5","closed":true},"confirmed_at":1710000042}],"next_cursor":null}
TradeExecuted {"trade":{"id":ID,"market_pda":KEY,"terms":TERMS,"quantity":"5","price":"-50000000","taker_owner":KEY,"maker_pda":KEY,"transaction_signature":"sig","executed_at":1710000012}}
MakerCapsUpdated {"caps_snapshot":{"positions":{"used":11,"max":50},"notional":[],"balances":[],"quote_liabilities":[]},"reason":"lifecycle"}
MarketCreated {"market_pda":KEY,"underlying_mint":KEY,"quote_mint":KEY,"expiry_ts":1710600000,"shapes":{"physical_single":true,"collar":false,"cash":{"type":"none"}},"status":"finalized","settlement_price":"160000000000"}
Snapshot {"markets":[]}
MarketFinalized {"market_pda":KEY,"settlement_price":"160000000000"}
ReferenceChanged {"tokens_etag":"a","markets_etag":"b"}
SubscriptionUpdated {"request_id":ID,"channels":["rfqs","trades"],"underlying_mints":{"type":"only","mints":[KEY]},"quote_mints":{"type":"all"}}
VaultCatalogChanged {"vault_pda":KEY}
VaultProjectionAdvanced {"vault_pda":KEY,"version":42,"slot":312345678,"transaction_index":3,"signature":"sig","event_index":1}
MyQuotes {"request_id":ID,"quotes":[{"rfq_id":ID,"order_id":HASH,"market_pda":KEY,"underlying_mint":KEY,"underlying_symbol":"SOL","underlying_decimals":9,"quote_mint":KEY,"quote_symbol":"USDC","quote_decimals":6,"terms":TERMS,"price":"-7","quantity":"5","valid_until":1710000120,"state":{"type":"historical","status":"lost"},"created_at":1710000010}],"next_cursor":null}
Tokens {"request_id":ID,"tokens":[{"mint":"So11111111111111111111111111111111111111112","symbol":"SOL","decimals":9,"oracle_feed_ids":["ef0d8b6fda2ceba41da15d4095d1da392a0d2f8ed0c6c7bc0f4cfac8c280b56d"],"role":{"type":"underlying","size_rule":{"min_size":"100000000","max_size":"1000000000000","step":"10000000"},"strike_tick":"500000000","quote_mints":["EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"]},"schedule":{"type":"pyth","spec":"America/New_York;O"},"session":{"type":"open","closes_at":1710000000},"protocol_fees":{"type":"unavailable"},"display":null},{"mint":"So11111111111111111111111111111111111111112","symbol":"SOL","decimals":9,"oracle_feed_ids":["ef0d8b6fda2ceba41da15d4095d1da392a0d2f8ed0c6c7bc0f4cfac8c280b56d"],"role":{"type":"underlying","size_rule":{"min_size":"100000000","max_size":"1000000000000","step":"10000000"},"strike_tick":"500000000","quote_mints":["EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"]},"schedule":{"type":"unknown"},"session":{"type":"closed","opens_at":1710000000},"protocol_fees":{"type":"not_quote_token"},"display":null}],"next_cursor":null}
AuthSuccess {"session_id":"s","expires_at":1710000000,"role":{"type":"maker","maker_pda":KEY}}
AcceptQuote {"request_id":ID,"rfq_id":ID,"maker_owner":KEY,"order_id":HASH}
CancelRfq {"request_id":ID,"rfq_id":ID}
GetOrderStatus {"request_id":ID,"order_id":HASH}
GetSwapStatus {"request_id":ID,"execution_id":HASH}
SwapSubmit {"request_id":ID,"execution_id":HASH,"signed_tx_base64":"AQAB"}
SubmitSignedSponsoredTx {"request_id":ID,"order_id":HASH,"tx_base64":"AQAB"}
AddChannels {"request_id":ID,"channels":["markets"]}
AddMints {"request_id":ID,"underlying_mints":[KEY],"quote_mints":[]}
GetTokens {"request_id":ID,"limit":200,"cursor":{"type":"after","id":"opaque"}}
VaultObligations {"vault_pda":KEY,"projection_version":42,"deposit_requests":{"total":3,"requests":[{"wallet":KEY,"amount":"1000000","created_at":10,"transaction_signature":null}],"next_cursor":"after"},"withdraw_requests":{"total":1,"requests":[{"wallet":KEY,"shares":"90","created_at":1,"transaction_signature":"sig"}],"next_cursor":null},"unfunded_holdings":[{"position_pda":KEY,"order_id":HASH,"market_pda":KEY,"position_type":"covered_call","strike":"150000000000","quantity":"2000000000","expiry_ts":1800000000,"funding":{"mint":KEY,"amount":"300000000"}}],"pending_updates":[{"kind":"second_leg","activates_at":99}]}
VaultCycle {"cycle_number":4,"capital_generation":0,"expiry_ts":1793606400,"started_at":1793520522,"share_price_start":"1028295748","equity_start":"5141478741","state":{"type":"running"},"positions_opened":19,"positions_settled":0,"performance_fee_assessed":"0","management_fee_assessed":"0"}
VaultCycle {"cycle_number":3,"capital_generation":null,"expiry_ts":1793606400,"started_at":1793520522,"share_price_start":"1","equity_start":"2","state":{"type":"finished","finished_at":1793606500,"share_price_end":"3","equity_end":"4","return_pct":-1.5},"positions_opened":1,"positions_settled":1,"performance_fee_assessed":"5","management_fee_assessed":"6"}
VaultSwapRecord {"id":"9","kind":{"type":"closing_convert","direction":"second_to_main"},"second_mint":KEY,"actor":KEY,"amount_in":"6571427","amount_out":"91146091","created_at":50,"transaction_signature":"sig"}
VaultSwapRecord {"id":"8","kind":{"type":"stage","leg":"second","mint":KEY,"generation":2},"second_mint":KEY,"actor":KEY,"amount_in":"1","amount_out":"1","created_at":40,"transaction_signature":"sig"}
VaultPosition {"vault_pda":KEY,"position_pda":KEY,"order_id":HASH,"role":"holder","market_pda":KEY,"terms":TERMS,"collateral":{"type":"quote","atoms":"0"},"quantity":"5","premium_atoms":"7","counterparty_owner":KEY,"funded_amount":"0","status":"liquidated","close":{"type":"liquidated","closed_at":12,"settlement_price":"950","received":{"underlying":"0","quote":"14"}},"created_at":1,"acquired_at":2,"transaction_signature":null}
`

func sampled(t *testing.T) (frames []message) {
	t.Helper()
	fill := strings.NewReplacer(
		"KEY", `"4vJ9JU1bJJE96FWSJKvHsmmFADCg4gpZQff4P3bkLKi"`,
		"HASH", `"`+strings.Repeat("9d", 32)+`"`,
		"ID", `"8f3e7e6a-4f5c-4b7c-9f1d-1f2a3b4c5d6e"`,
		"TERMS", `{"settlement":"physical","legs":[{"kind":"call","strike":"160000000000","ratio":-1}]}`,
	)
	var structures map[string]message
	load(t, "structures_wire.json", &structures)
	for _, frame := range structures {
		frames = append(frames, frame)
	}
	for _, file := range []string{"vault_wire.json", "paging_wire.json"} {
		var list []message
		load(t, file, &list)
		frames = append(frames, list...)
	}
	var required []struct{ Message message }
	load(t, "required_fields.json", &required)
	for _, row := range required {
		frames = append(frames, row.Message)
	}
	for line := range strings.Lines(strings.TrimSpace(samples)) {
		name, data, _ := strings.Cut(line, " ")
		frame := message{Type: name}
		if err := json.Unmarshal([]byte(fill.Replace(data)), &frame.Data); err != nil {
			t.Fatal(name, err)
		}
		frames = append(frames, frame)
	}
	return frames
}

// lost is what `got` does not keep of `want`. A CapError and a QuoteReason have their own test.
func lost(path string, got, want any) string {
	if strings.HasSuffix(path, ".cap_detail") || strings.HasPrefix(path, "QuoteUpdate.state.reason") {
		return ""
	}
	switch want := want.(type) {
	case map[string]any:
		object, _ := got.(map[string]any)
		for name, value := range want {
			if diff := lost(path+"."+name, object[name], value); diff != "" {
				return diff
			}
		}
		return ""
	case []any:
		if list, _ := got.([]any); len(list) == len(want) {
			for i := range want {
				if diff := lost(path+"[]", list[i], want[i]); diff != "" {
					return diff
				}
			}
			return ""
		}
	}
	if reflect.DeepEqual(got, want) {
		return ""
	}
	return path
}

func reads(t *testing.T, name string, wire any, into any) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(must(json.Marshal(wire))))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(into); err != nil {
		t.Errorf("%s: %v", name, err)
		return
	}
	var again any
	if err := json.Unmarshal(must(json.Marshal(into)), &again); err != nil {
		t.Fatal(err)
	}
	if diff := lost(name, again, wire); diff != "" {
		t.Errorf("%s does not keep %s of %v", name, diff, wire)
	}
}

func TestEveryFrameFitsItsType(t *testing.T) {
	types := map[string]any{"MarketCreated": MarketInfo{}, "Error": ServerError{}}
	for _, value := range []any{
		Welcome{}, AuthSuccess{}, VaultAuthSuccess{}, RfqBroadcast{}, RfqCreated{}, RfqUpdate{},
		RfqSkipped{}, ActiveRfqs{}, MyActiveRfqs{}, QuoteUpdate{}, QuoteReceived{}, QuotesUpdate{},
		QuoteCheck{}, MyQuotes{}, IndicativePricesRequest{}, IndicativePricesResponse{},
		IndicativePrices{}, SponsoredTxToSign{}, OrderUpdate{}, OrderStatus{}, Reply{}, SwapStatus{},
		SwapSettled{}, Positions{}, MakerPositions{}, PositionUpdated{}, PositionSummary{},
		MyTrades{}, TradeExecuted{}, MmSummary{}, MyCaps{}, MakerCapsUpdated{}, TokenCaps{},
		Tokens{}, Markets{}, Snapshot{}, MarketFinalized{}, MakerMarkets{}, MarketDescriptors{},
		Expiries{}, ReferenceChanged{}, Subscriptions{}, SubscriptionUpdated{},
		VaultProjectionAdvanced{}, VaultCatalogChanged{}, VaultPosition{}, VaultObligations{},
		VaultCycle{}, VaultSwapRecord{},
	} {
		types[reflect.TypeOf(value).Name()] = value
	}
	seen := map[string]bool{}
	for _, frame := range sampled(t) {
		if kind, ok := types[frame.Type]; ok {
			reads(t, frame.Type, any(frame.Data), reflect.New(reflect.TypeOf(kind)).Interface())
			seen[frame.Type] = true
		}
	}
	for name := range types {
		if !seen[name] {
			t.Errorf("no sample of %s", name)
		}
	}
}

func TestHTTPRowsFitTheirTypes(t *testing.T) {
	for name, row := range map[string]any{
		"tokens": TokenInfo{}, "markets": MarketInfo{}, "vaults": VaultInfo{},
		"vault_positions": VaultPosition{},
	} {
		var page map[string]any
		load(t, "http_"+name+".json", &page)
		rows := page[strings.TrimPrefix(name, "vault_")].([]any)
		if len(rows) == 0 {
			t.Errorf("no %s", name)
		}
		for _, wire := range rows {
			reads(t, name, wire, reflect.New(reflect.TypeOf(row)).Interface())
		}
	}
	for name, into := range map[string]any{"venue": &Venue{}, "exposure": &VaultExposure{}} {
		var wire any
		load(t, "http_"+name+".json", &wire)
		reads(t, name, wire, into)
	}
}

func TestQuoteReasons(t *testing.T) {
	for wire, want := range map[string]QuoteReason{
		`"rfq_not_active"`:                    {Code: "rfq_not_active"},
		`{"quote_locked":"order_submitted"}`:  {Code: "quote_locked", Locked: "order_submitted"},
		`{"cap_exceeded":"caps_unavailable"}`: {Code: "cap_exceeded", Cap: &CapError{Code: "caps_unavailable"}},
		`{"cap_exceeded":{"maker_position_cap_exceeded":{"current":3,"limit":4}}}`: {
			Code: "cap_exceeded",
			Cap:  &CapError{Code: "maker_position_cap_exceeded", Current: 3, Limit: 4},
		},
		`{"cap_exceeded":{"market_oi_cap_exceeded":{"market_pda":"m","current":"7","limit":"9"}}}`: {
			Code: "cap_exceeded",
			Cap:  &CapError{Code: "market_oi_cap_exceeded", MarketPDA: "m", Current: 7, Limit: 9},
		},
		`{"cap_exceeded":{"maker_notional_cap_exceeded":{"underlying_mint":"u","current":"7","limit":"9"}}}`: {
			Code: "cap_exceeded",
			Cap: &CapError{
				Code: "maker_notional_cap_exceeded", UnderlyingMint: "u", Current: 7, Limit: 9,
			},
		},
		`{"cap_exceeded":{"quote_liability_cap_exceeded":{"quote_mint":"q","current":"7","limit":"9"}}}`: {
			Code: "cap_exceeded",
			Cap: &CapError{
				Code: "quote_liability_cap_exceeded", QuoteMint: "q", Current: 7, Limit: 9,
			},
		},
		`{"cap_exceeded":{"maker_balance_empty":{"mint":"m"}}}`: {
			Code: "cap_exceeded", Cap: &CapError{Code: "maker_balance_empty", Mint: "m"},
		},
		`{"cap_exceeded":{"maker_insufficient_balance":{"available":"5","required":"18446744073709551615"}}}`: {
			Code: "cap_exceeded",
			Cap: &CapError{
				Code: "maker_insufficient_balance", Available: 5, Required: math.MaxUint64,
			},
		},
	} {
		frame := Frame{Type: "QuoteUpdate", Data: json.RawMessage(
			`{"state":{"type":"rejected","message":"no","reason":` + wire + `}}`,
		)}
		var update QuoteUpdate
		if err := frame.Decode(&update); err != nil {
			t.Error(wire, err)
		}
		equal(t, wire, update.State.Reason, want)
	}
	for _, wire := range []string{`5`, `{"maker_position_cap_exceeded":{"current":"x"}}`} {
		if err := json.Unmarshal([]byte(wire), new(CapError)); err == nil {
			t.Errorf("%s is a cap error", wire)
		}
	}
	if err := json.Unmarshal([]byte(`["1","x"]`), new(Strikes)); err == nil {
		t.Error("x is a strike")
	}
}

func TestRequestsMatchTheWire(t *testing.T) {
	frames := map[string]map[string]any{}
	for _, frame := range sampled(t) {
		if _, known := frames[frame.Type]; !known {
			frames[frame.Type] = frame.Data
		}
	}
	var structures map[string]message
	load(t, "structures_wire.json", &structures)
	frames["RfqRequest"] = structures["RfqRequest"].Data
	mint := solana.MustPublicKeyFromBase58("4vJ9JU1bJJE96FWSJKvHsmmFADCg4gpZQff4P3bkLKi")
	order, id := strings.Repeat("9d", 32), "8f3e7e6a-4f5c-4b7c-9f1d-1f2a3b4c5d6e"
	calls := must(NewTerms(Cash, Leg{Call, 100e9, -1}, Leg{Call, 120e9, 1}))
	scope := func(address string) MintScope {
		return MintScope{Type: "only", Mints: []solana.PublicKey{solana.MustPublicKeyFromBase58(address)}}
	}
	first := func(limit uint32) Page { return Page{Limit: limit} }
	for kind, request := range map[string]any{
		"RfqRequest": RfqRequest{MarketPDA: mint, Terms: calls, Quantity: 1e6, TimeoutSeconds: 30},
		"CheckQuote": CheckQuote{MarketPDA: mint, Quantity: 1e6, Price: -1e9, Terms: calls},
		"Subscribe": Subscribe{
			Shapes:          Shapes{true, true, CashShapes{"legs", 2, 4, 1}},
			Channels:        []string{"rfqs"},
			UnderlyingMints: scope("4WfbkL2bewdXcoxpqjjau4FynhwCt4KeEiSYKLESRfgy"),
			QuoteMints:      scope("7g3yp1HFGur2nvsU1PsqivfT3C21v1pFrKq99T5hLDzM"),
		},
		"AcceptQuote":             AcceptQuote{RfqID: id, MakerOwner: mint, OrderID: order},
		"SubmitSignedSponsoredTx": SubmitSignedSponsoredTx{OrderID: order, TxBase64: "AQAB"},
		"CancelRfq":               CancelRfq{RfqID: id},
		"GetOrderStatus":          GetOrderStatus{OrderID: order},
		"SwapSubmit":              SwapSubmit{ExecutionID: order, SignedTxBase64: "AQAB"},
		"GetSwapStatus":           GetSwapStatus{ExecutionID: order},
		"AddChannels":             ChannelChange{Channels: []string{"markets"}},
		"AddMints":                MintChange{UnderlyingMints: []solana.PublicKey{mint}},
		"GetPositions": GetPositions{
			Page: first(50), Status: Only([]string{"open", "funded"}),
		},
		"GetMakerPositions":    GetPositions{Page: first(200)},
		"GetMyQuotes":          GetMyQuotes{Page: first(200)},
		"GetMyTrades":          GetMyTrades{Page: first(50)},
		"GetMarketDescriptors": GetMarketDescriptors{Page: first(200)},
		"GetMarketsForMaker":   GetMarketsForMaker{Page: first(200)},
		"GetExpiries":          GetExpiries{Page: first(200)},
		"GetTokenCaps":         GetTokenCaps{Page: first(200), IncludeMarkets: true},
		"GetIndicativePrices":  GetIndicativePrices{Page: first(200), Kind: Call, Side: "sell"},
		"GetActiveRfqs":        first(50),
	} {
		want := frames[kind]
		delete(want, "request_id")
		var got map[string]any
		if err := json.Unmarshal(must(json.Marshal(request)), &got); err != nil {
			t.Fatal(kind, err)
		}
		equal(t, kind, got, want)
	}
	after := must(json.Marshal(Page{RequestID: "r", Limit: 1, Cursor: Cursor{Type: "after", ID: "x"}}))
	equal(t, "after", string(after), `{"request_id":"r","limit":1,"cursor":{"type":"after","id":"x"}}`)
	market := string(must(json.Marshal(GetMyTrades{Page: first(1), MarketPDA: Only(mint)})))
	if !strings.Contains(market, `"market_pda":{"type":"only","value":"`+mint.String()+`"}`) {
		t.Error(market)
	}
}

func TestTypedRequestsReachTheVenue(t *testing.T) {
	t.Parallel()
	v := &venue{onMessage: func(_ func(string, map[string]any), conn *websocket.Conn, m message) {
		drop(m, conn)
	}}
	session, ctx := start(t, v, 0)
	until[Ready](t, session)
	must(session.Request(ctx, "Subscribe", Subscribe{
		RequestID: "mine", Shapes: AllShapes, Channels: []string{"trades"},
		QuoteMints: MintScope{Type: "only", Mints: []solana.PublicKey{key(4)}},
	}))
	must(session.Request(ctx, "AddMints", MintChange{QuoteMints: []solana.PublicKey{key(5)}}))
	equal(t, "own id", v.sent("Subscribe")[1]["request_id"], any("mine"))
	equal(t, "made id", len(v.sent("AddMints")[0]["request_id"].(string)), 36)

	_, _ = session.Request(ctx, "Drop", nil)
	until[Ready](t, session)
	sent := v.sent("Subscribe")
	restored := sent[len(sent)-1]
	if restored["request_id"] == "mine" {
		t.Error("a new subscription reuses the request id")
	}
	equal(t, "restored mints", restored["quote_mints"], any(map[string]any{
		"type": "only", "mints": []any{key(4).String(), key(5).String()},
	}))
	if channels := restored["channels"].([]any); !slices.Contains(channels, any("trades")) {
		t.Errorf("restored channels %v", channels)
	}
}

func TestChannelsAreNeverNull(t *testing.T) {
	for _, data := range []any{Subscribe{}, ChannelChange{}} {
		fields := must(wireFields(data))
		equal(t, "channels", string(fields["channels"]), "[]")
	}
}
