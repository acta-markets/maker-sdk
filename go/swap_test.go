package acta

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
)

type swapCase struct {
	Kind      string           `json:"kind"`
	ProgramID solana.PublicKey `json:"program_id"`
	Swapper   vaultWire        `json:"swapper"`
	Swap      struct {
		MainRoute   string        `json:"main_route"`
		SecondRoute string        `json:"second_route"`
		Shards      []uint16      `json:"shards"`
		Mode        SwapMode      `json:"mode"`
		Direction   SwapDirection `json:"direction"`
		Amount      uint64        `json:"amount"`
		SlippageBPS uint16        `json:"slippage_bps"`
		QuotedOut   uint64        `json:"quoted_out_amount"`
		MinimumOut  uint64        `json:"minimum_out_amount"`
		ValidUntil  int64         `json:"valid_until"`
	} `json:"swap"`
	Staging *struct {
		Mode       string           `json:"mode"`
		Mint       solana.PublicKey `json:"mint"`
		Route      string           `json:"route"`
		Generation uint64           `json:"generation"`
		AmountIn   uint64           `json:"amount_in"`
	} `json:"staging"`
	Served struct {
		TxBase64    string `json:"tx_base64"`
		LookupTable struct {
			Key       solana.PublicKey   `json:"key"`
			Addresses []solana.PublicKey `json:"addresses"`
		} `json:"lookup_table"`
	} `json:"served"`
}

func (c swapCase) routes() []*Account {
	encoded := []string{c.Swap.MainRoute, c.Swap.SecondRoute}
	if c.Staging != nil {
		encoded = append(encoded, c.Staging.Route)
	}
	var routes []*Account
	for _, route := range encoded {
		routes = append(routes, &Account{c.ProgramID, must(hex.DecodeString(route))})
	}
	return routes
}

func (c swapCase) context() swapping {
	vault := c.Swapper.vault(c.ProgramID)
	if c.Staging != nil && c.Staging.Mode == "unstage" {
		vault.Staging = Staging{c.Staging.Generation, c.Staging.Mint, c.Staging.AmountIn}
	} else if c.Staging != nil {
		vault.Staging.Generation = c.Staging.Generation - 1
	}
	routes := map[solana.PublicKey]priceRoute{}
	for _, account := range c.routes() {
		route := must(parsePriceRoute(account, c.ProgramID))
		routes[route.mint] = route
	}
	table := c.Served.LookupTable
	return swapping{
		operator: c.Swapper.Actor,
		vault:    vault,
		routes:   routes,
		shards:   c.Swap.Shards,
		tables:   map[solana.PublicKey][]solana.PublicKey{table.Key: table.Addresses},
	}
}

func loadSwaps(t *testing.T) map[int]swapCase {
	var cases []swapCase
	load(t, "vault_served_tx.json", &cases)
	swaps := map[int]swapCase{}
	for i, c := range cases {
		if strings.HasSuffix(c.Kind, "swap") {
			swaps[i] = c
		}
	}
	equal(t, "swap cases", len(swaps), 7)
	return swaps
}

func TestSwapVerdictsMatchTheRustSDK(t *testing.T) {
	var verdicts []struct {
		Case           int           `json:"case"`
		AnswersRequest bool          `json:"answers_request"`
		Mode           SwapMode      `json:"mode"`
		Direction      SwapDirection `json:"direction"`
		Amount         uint64        `json:"amount,string"`
		SlippageBPS    uint16        `json:"slippage_bps"`
		Floor          uint64        `json:"floor,string"`
		Quote          SwapQuote     `json:"quote"`
		Accepted       bool          `json:"accepted"`
	}
	load(t, "vault_swap_verdicts.json", &verdicts)
	swaps, accepted := loadSwaps(t), 0
	for i, v := range verdicts {
		c := swaps[v.Case]
		s := c.context()
		s.request = SwapRequest{"asked", s.vault.pda, v.Mode, v.Direction, v.Amount, v.SlippageBPS}
		s.quote, s.minimum = v.Quote, MinimumOutput{Amount: v.Floor}
		if c.Staging != nil {
			s.minimum.Staged = map[solana.PublicKey]uint64{c.Staging.Mint: v.Floor}
		}
		if v.AnswersRequest {
			s.quote.RequestID = "asked"
		}
		if s.quote.TxBase64 == "" {
			s.quote.TxBase64 = c.Served.TxBase64
		}
		raw := must(base64.StdEncoding.DecodeString(s.quote.TxBase64))
		legacy := raw[1+64*int(raw[0])]&0x80 == 0
		tx, err := decodeTransaction(s.quote.TxBase64)
		if err == nil {
			err = s.verify(tx, testLimits)
		}
		if err != nil && !errors.Is(err, ErrVerification) {
			t.Fatalf("verdict %d: unexpected error %v", i, err)
		}
		if want := v.Accepted && !legacy; (err == nil) != want {
			t.Fatalf("verdict %d of case %d: accepted should be %v: %v", i, v.Case, want, err)
		}
		if err == nil {
			accepted++
		}
	}
	if accepted <= 40 {
		t.Fatalf("only %d swaps accepted", accepted)
	}
}

func (c swapCase) accounts() fakeChain {
	vault, table := c.context().vault, c.Served.LookupTable
	accounts := fakeChain{
		vault.pda: {c.ProgramID, encodeVault(vault)},
		table.Key: encodeTable(table.Addresses),
	}
	for _, account := range c.routes() {
		mint := must(parsePriceRoute(account, c.ProgramID)).mint
		accounts[must(priceRouteAddress(c.ProgramID, mint))] = account
	}
	return accounts
}

func (c swapCase) quoted() (SwapRequest, SwapQuote) {
	request := NewSwapRequest(
		c.context().vault.pda, c.Swap.Direction, c.Swap.Amount, c.Swap.SlippageBPS,
	)
	if c.Swap.Mode != "" {
		request.Mode = c.Swap.Mode
	}
	quote := SwapQuote{
		RequestID: request.ID, Mode: request.Mode, TxBase64: c.Served.TxBase64,
		AmountIn: c.Swap.Amount, QuotedOut: c.Swap.QuotedOut, MinimumOut: c.Swap.MinimumOut,
		ValidUntil: c.Swap.ValidUntil, ExecutionID: "execution", Staging: "none",
	}
	if c.Staging != nil {
		quote.AmountIn, quote.Staging = c.Staging.AmountIn, c.Staging.Mode
	}
	return request, quote
}

func (c swapCase) minimum() MinimumOutput {
	minimum := MinimumOutput{Amount: c.Swap.MinimumOut}
	if c.Staging != nil {
		minimum.Staged = map[solana.PublicKey]uint64{c.Staging.Mint: c.Swap.MinimumOut}
	}
	return minimum
}

func TestTheSwapperReadsTheChainAndChecksTheDeadline(t *testing.T) {
	swaps := loadSwaps(t)
	for _, i := range slices.Sorted(maps.Keys(swaps)) {
		t.Run(strconv.Itoa(i), func(t *testing.T) { swapperSigns(t, swaps[i]) })
	}
}

func swapperSigns(t *testing.T, c swapCase) {
	request, quote := c.quoted()
	signer := must(NewSigner(solana.NewWallet().PrivateKey))
	operator := signer.PublicKey()
	accounts := c.accounts()
	swapper := VaultSwapper{
		Accounts: accounts, Signer: signer, Vault: request.Vault,
		SecondMint: c.Swapper.SecondMint, ProgramID: c.ProgramID,
	}
	raw := must(base64.StdEncoding.DecodeString(c.Served.TxBase64))
	raw = bytes.ReplaceAll(raw, c.Swapper.Actor[:], operator[:])
	sign := func(swapper VaultSwapper, minimum MinimumOutput) (map[string]any, error) {
		quote.TxBase64 = base64.StdEncoding.EncodeToString(raw)
		return swapper.Sign(t.Context(), request, quote, minimum)
	}
	refused := func(want string, swapper VaultSwapper, minimum MinimumOutput) {
		t.Helper()
		_, err := sign(swapper, minimum)
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	least := c.Swap.MinimumOut
	refused("expired", swapper, c.minimum())
	seconds := func(at int64) []byte { return binary.LittleEndian.AppendUint64(nil, uint64(at)) }
	quote.ValidUntil = time.Now().Unix() + 60
	raw = bytes.ReplaceAll(raw, seconds(c.Swap.ValidUntil), seconds(quote.ValidUntil))
	submit := must(sign(swapper, c.minimum()))
	equal(t, "execution", submit["execution_id"], any(quote.ExecutionID))
	signed := must(base64.StdEncoding.DecodeString(submit["signed_tx_base64"].(string)))
	signature := solana.SignatureFromBytes(signed[1:65])
	equal(t, "signed", signature.Verify(operator, raw[65:]), true)
	equal(t, "rest", bytes.Equal(signed[65:], raw[65:]), true)

	for limits, allowed := range map[ComputeLimits]bool{
		{Units: 1_000_000}: true, {UnitPrice: 100_000}: true, {Units: 1}: false, {UnitPrice: 1}: false,
	} {
		limited := swapper
		limited.Limits = limits
		if _, err := sign(limited, c.minimum()); (err == nil) != allowed {
			t.Errorf("limits %v: %v", limits, err)
		}
	}
	for _, mint := range []solana.PublicKey{{}, c.Swapper.MainMint, key(9)} {
		rolled := swapper
		rolled.SecondMint = mint
		refused("second mint", rolled, c.minimum())
	}
	if c.Swap.Mode == Recovery {
		sharded := swapper
		sharded.PriceShards = []uint16{9}
		refused("from other accounts", sharded, c.minimum())
	}

	stages, minimum := quote.Staging == "stage", c.minimum()
	minimum.Amount = 0
	if stages {
		must(sign(swapper, minimum))
	} else {
		refused("set MinimumOutput.Amount", swapper, minimum)
		minimum.Amount = least + 1
		refused("below yours", swapper, minimum)
	}
	mainRoute := must(priceRouteAddress(c.ProgramID, c.Swapper.MainMint))
	accounts[mainRoute] = c.routes()[1]
	refused("for a different mint", swapper, c.minimum())
	accounts[mainRoute] = c.routes()[0]
	if c.Staging == nil {
		return
	}
	other, route := key(77), bytes.Clone(c.routes()[2].Data)
	copy(route[8:], other[:])
	accounts[must(priceRouteAddress(c.ProgramID, other))] = &Account{c.ProgramID, route}
	staged := func(least map[solana.PublicKey]uint64) MinimumOutput {
		return MinimumOutput{c.Swap.MinimumOut, least}
	}
	refused("do not accept", swapper, staged(nil))
	refused("do not accept", swapper, staged(map[solana.PublicKey]uint64{other: 1}))
	must(sign(swapper, staged(map[solana.PublicKey]uint64{other: math.MaxUint64, c.Staging.Mint: least})))
	if stages {
		refused("do not accept", swapper, staged(map[solana.PublicKey]uint64{c.Staging.Mint: 0}))
		more := map[solana.PublicKey]uint64{other: 1, c.Staging.Mint: least + 1}
		refused("below yours", swapper, staged(more))
	} else {
		must(sign(swapper, staged(map[solana.PublicKey]uint64{c.Staging.Mint: 0})))
	}
}

func TestTheSwapperReadsTheActaProgramByDefault(t *testing.T) {
	c := loadSwaps(t)[14]
	vault := c.Swapper.vault(ProgramID)
	request, quote := c.quoted()
	swapper := VaultSwapper{
		Accounts: fakeChain{
			vault.pda:                {ProgramID, encodeVault(vault)},
			c.Served.LookupTable.Key: encodeTable(c.Served.LookupTable.Addresses),
		},
		Signer: must(NewSigner(solana.NewWallet().PrivateKey)), Vault: vault.pda,
		SecondMint: vault.Second.Mint,
	}
	reads := &recorder{}
	swapper.Accounts = fallback{swapper.Accounts, reads}
	if _, err := swapper.Sign(t.Context(), request, quote, c.minimum()); err == nil {
		t.Fatal("signed without price routes")
	}
	equal(t, "route", reads.asked[0], must(priceRouteAddress(ProgramID, vault.Main.Mint)))
}

// fallback asks second when first has none of the accounts.
type fallback struct{ first, second Accounts }

func (f fallback) Get(ctx context.Context, addresses []solana.PublicKey) ([]*Account, error) {
	found, err := f.first.Get(ctx, addresses)
	if err == nil && slices.IndexFunc(found, func(a *Account) bool { return a != nil }) < 0 {
		return f.second.Get(ctx, addresses)
	}
	return found, err
}

func TestSwapRequestData(t *testing.T) {
	request := NewSwapRequest(key(5), SecondToMain, math.MaxUint64, 25)
	request.Mode = Recovery
	equal(t, "data", string(must(json.Marshal(request.Data()))), `{"amount":"18446744073709551615",`+
		`"direction":"second_to_main","mode":"recovery","request_id":"`+request.ID+
		`","slippage_bps":25,"vault_pda":"`+key(5).String()+`"}`)
	equal(t, "mode", NewSwapRequest(key(5), MainToSecond, 1, 25).Mode, Rebalance)
}

// ready is a swap whose served transaction is accepted.
func (c swapCase) ready() swapping {
	s := c.context()
	s.request, s.quote = c.quoted()
	s.minimum = c.minimum()
	s.minimum.Amount = 1
	return s
}

func (c swapCase) verify(change func(*SwapQuote)) error {
	s := c.ready()
	change(&s.quote)
	return s.verify(must(decodeTransaction(s.quote.TxBase64)), testLimits)
}

func TestASwapThatWasNotAskedForIsRefused(t *testing.T) {
	const direct, stage, unstage, recovery = 14, 18, 19, 20
	swaps := loadSwaps(t)
	for _, test := range []struct {
		at     int
		want   string
		change func(*swapping)
	}{
		{direct, "a different vault", func(s *swapping) { s.request.Vault = key(9) }},
		{direct, "a different request", func(s *swapping) { s.quote.RequestID = "other" }},
		{direct, "a different request", func(s *swapping) { s.quote.Mode = Closing }},
		{direct, "unknown swap direction", func(s *swapping) { s.request.Direction = "sideways" }},
		{recovery, "back to the main mint", func(s *swapping) { s.request.Direction = MainToSecond }},
		{direct, "back to the main mint", func(s *swapping) { s.request.Mode, s.quote.Mode = "gift", "gift" }},
		{direct, "unknown staging step", func(s *swapping) { s.quote.Staging = "both" }},
		{stage, "already has a staged amount", func(s *swapping) { s.vault.Staging.Amount = 1 }},
		{stage, "generation overflows", func(s *swapping) { s.vault.Staging.Generation = math.MaxUint64 }},
		{unstage, "nothing staged", func(s *swapping) { s.vault.Staging.Amount = 0 }},
		{unstage, "staged a different mint", func(s *swapping) { s.vault.Staging.Mint = key(9) }},
		{direct, "spends a different amount", func(s *swapping) { s.quote.AmountIn++ }},
		{direct, "spends a different amount", func(s *swapping) { s.request.Amount, s.quote.AmountIn = 0, 0 }},
		{direct, "are invalid", func(s *swapping) { s.request.SlippageBPS = 10_001 }},
		{direct, "are invalid", func(s *swapping) { s.quote.QuotedOut = 0 }},
		{direct, "are invalid", func(s *swapping) { s.request.SlippageBPS, s.quote.MinimumOut = 10_000, 0 }},
		{direct, "are invalid", func(s *swapping) { s.quote.ValidUntil = 0 }},
		{direct, "different data", func(s *swapping) { s.request.SlippageBPS, s.quote.MinimumOut = 10_000, 1 }},
	} {
		s := swaps[test.at].ready()
		equal(t, "accepted", s.verify(must(decodeTransaction(s.quote.TxBase64)), testLimits), nil)
		test.change(&s)
		err := s.verify(must(decodeTransaction(s.quote.TxBase64)), testLimits)
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("want %q, got %v", test.want, err)
		}
	}
}

func TestATamperedSwapIsRefused(t *testing.T) {
	const direct, stage = 14, 18
	swaps := loadSwaps(t)
	last := func(m *solana.Message) *solana.CompiledInstruction { return &m.Instructions[len(m.Instructions)-1] }
	count := func(m *solana.Message) uint16 { return uint16(len(m.AccountKeys) + m.NumLookups()) }
	for _, test := range []struct {
		at     int
		want   string
		change func(*solana.Message)
	}{
		{direct, "number of instructions", func(m *solana.Message) { m.Instructions = append(m.Instructions, *last(m)) }},
		{direct, "number of instructions", func(m *solana.Message) { m.Instructions = m.Instructions[1:] }},
		{direct, "index is out of range", func(m *solana.Message) { last(m).Accounts[3] = count(m) }},
		{direct, "index is out of range", func(m *solana.Message) { m.Instructions[0].ProgramIDIndex = count(m) }},
		{direct, "truncated", func(m *solana.Message) { last(m).Accounts = last(m).Accounts[:5] }},
		{direct, "truncated", func(m *solana.Message) { last(m).Data = last(m).Data[:9] }},
		{stage, "truncated", func(m *solana.Message) { last(m).Accounts = last(m).Accounts[:8] }},
		{stage, "unexpected instruction", func(m *solana.Message) {
			m.Instructions[2].Accounts = m.Instructions[2].Accounts[:3]
		}},
	} {
		s := swaps[test.at].ready()
		tx := must(decodeTransaction(s.quote.TxBase64))
		test.change(&tx.Message)
		err := s.verify(tx, testLimits)
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("want %q, got %v", test.want, err)
		}
	}
	for want, change := range map[string]func(*swapping, solana.AccountMetaSlice){
		"a vault mint cannot be": func(s *swapping, served solana.AccountMetaSlice) {
			served[7].PublicKey = s.vault.Main.Mint
			s.minimum.Staged[s.vault.Main.Mint] = 1
		},
		"unknown token program": func(_ *swapping, served solana.AccountMetaSlice) { served[8].PublicKey = key(9) },
	} {
		s := swaps[stage].ready()
		tx := recompile(s.quote.TxBase64, s.tables, nil, func(served []*solana.GenericInstruction) {
			change(&s, served[len(served)-1].AccountValues)
		})
		err := s.verify(must(decodeTransaction(tx)), testLimits)
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
}

// testHop is a served hop: its accounts after the program, source and destination are the vault,
// the source, the destination and rest.
type testHop struct {
	from, to               byte
	rest                   []*solana.AccountMeta
	data                   int
	offset                 uint16
	numerator, denominator uint64
}

func encodeHops(vault *Vault, hops ...testHop) ([]byte, solana.AccountMetaSlice) {
	route, accounts := []byte{byte(len(hops))}, solana.AccountMetaSlice{}
	for _, hop := range hops {
		from, to := writable(key(hop.from)), writable(key(hop.to))
		accounts = append(accounts, readonly(key(90)), from, to, writable(vault.pda), from, to)
		accounts = append(accounts, hop.rest...)
		route = append(route, byte(3+len(hop.rest)))
		route = binary.LittleEndian.AppendUint16(route, uint16(hop.data))
		route = binary.LittleEndian.AppendUint16(route, hop.offset)
		if hop.offset != noAmountOffset {
			route = binary.LittleEndian.AppendUint64(route, hop.numerator)
			route = binary.LittleEndian.AppendUint64(route, hop.denominator)
		}
		route = append(route, make([]byte, hop.data)...)
	}
	return route, accounts
}

func TestARouteStaysInsideTheProgramsLimits(t *testing.T) {
	const input, output, none = 60, 70, noAmountOffset
	c := loadSwaps(t)[14]
	operator := c.Swapper.Actor
	path := func(count, rest, data int) (hops []testHop) {
		for i := range count {
			hops = append(hops, testHop{
				from: input + byte(i), to: input + byte(i) + 1, data: data, offset: none,
				rest: slices.Repeat([]*solana.AccountMeta{readonly(key(80))}, rest),
			})
		}
		hops[count-1].to = output
		return hops
	}
	second := func(change func(*testHop)) []testHop {
		hops := path(2, 0, 9)
		change(&hops[1])
		return hops
	}
	scaled := func(offset uint16, numerator, denominator uint64) []testHop {
		return second(func(h *testHop) { h.offset, h.numerator, h.denominator = offset, numerator, denominator })
	}
	first := path(1, 0, 9)
	first[0].offset, first[0].numerator, first[0].denominator = 0, 1, 1
	early := path(3, 0, 1)
	early[0].to, early[1].from = output, output
	back := path(3, 0, 1)
	back[1].to, back[2].from = input, input
	touching := func(rest ...*solana.AccountMeta) []testHop {
		hops := path(3, 0, 1)
		hops[1].rest = rest
		return hops
	}
	above := path(2, 58, 1)
	above[1].rest = append(slices.Clone(above[1].rest), readonly(key(80)))
	shares := must(tokenAccount(
		c.context().vault.pda, Asset{c.Swapper.ShareMint, solana.TokenProgramID},
	))
	hops := func(route []byte, accounts solana.AccountMetaSlice) error {
		s := c.ready()
		s.d, s.used = &derive{program: s.vault.ProgramID}, map[solana.PublicKey]bool{}
		s.input, s.output = key(input), key(output)
		_, err := s.hops(route, accounts)
		return err
	}
	refused := func(name, want string, err error) {
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: want %q, got %v", name, want, err)
		}
	}
	vault := c.context().vault
	for _, test := range []struct {
		name, want string
		hops       []testHop
	}{
		{"one hop", "", path(1, 0, 1)},
		{"four hops", "", path(4, 0, 1)},
		{"five hops", "too long", path(5, 0, 1)},
		{"64 accounts", "", path(1, 61, 1)},
		{"65 accounts", "malformed", path(1, 62, 1)},
		{"128 accounts", "", path(2, 58, 1)},
		{"129 accounts", "too long", above},
		{"no data", "malformed", path(1, 0, 0)},
		{"1024 bytes", "", path(1, 0, 1024)},
		{"1025 bytes", "malformed", path(1, 0, 1025)},
		{"scaled amount", "", scaled(1, 1, 1)},
		{"amount past the data", "amount offset", scaled(2, 1, 1)},
		{"zero numerator", "amount offset", scaled(1, 0, 1)},
		{"zero denominator", "amount offset", scaled(1, 1, 0)},
		{"scaled first amount", "amount offset", first},
		{"unlinked", "does not lead", second(func(h *testHop) { h.from = 65 })},
		{"another end", "does not lead", second(func(h *testHop) { h.to = 65 })},
		{"early output", "does not lead", early},
		{"back to the input", "does not lead", back},
		{"input again", "other token account", touching(writable(key(input)))},
		{"output early", "other token account", touching(writable(key(output)))},
		{"operator", "your key", touching(readonly(operator))},
		{"share mint", "your key", touching(readonly(c.Swapper.ShareMint))},
		{"share account", "your key", touching(readonly(shares))},
	} {
		route, accounts := encodeHops(vault, test.hops...)
		err := hops(route, accounts)
		if test.want != "" {
			refused(test.name, test.want, err)
			continue
		}
		equal(t, test.name, err, nil)
		refused(test.name+" and a byte", "malformed", hops(append(slices.Clone(route), 0), accounts))
		refused(test.name+" cut short", "malformed", hops(route[:len(route)-1], accounts))
		refused(test.name+" without an account", "malformed", hops(route, accounts[:len(accounts)-1]))
	}
	route, accounts := encodeHops(vault, path(1, 0, 1)...)
	refused("an account too many", "malformed", hops(route, append(slices.Clone(accounts), readonly(key(80)))))
	for at := 3; at < 6; at++ {
		without := slices.Clone(accounts)
		without[at] = readonly(key(80))
		refused("a missing account", "does not name", hops(route, without))
	}
}

func TestARouteCannotWriteTheFixedAccounts(t *testing.T) {
	const fixed = 12 // accounts before the prices and the route
	for at, c := range loadSwaps(t) {
		s := c.ready()
		s.d, s.used = &derive{program: s.vault.ProgramID}, map[solana.PublicKey]bool{}
		message := must(decodeTransaction(s.quote.TxBase64)).Message
		keys, _, err := resolveKeys(message, s.tables)
		equal(t, "error", err, nil)
		for _, index := range message.Instructions[len(message.Instructions)-1].Accounts {
			s.served = append(s.served, readonly(keys[index]))
		}
		build := s.direct
		if c.Staging != nil {
			build = s.staged
			// A token program that no other fixed account names.
			s.served[8] = readonly(solana.Token2022ProgramID)
			if s.vault.Second.TokenProgram == solana.Token2022ProgramID {
				s.vault.Second.TokenProgram = solana.TokenProgramID
			}
		}
		header := must(build())
		mints := []solana.PublicKey{c.Swapper.MainMint, c.Swapper.SecondMint}
		if c.Staging != nil {
			mints = append(mints, c.Staging.Mint)
		}
		for i, meta := range header.accounts {
			if i >= fixed && i < len(header.accounts)-1 {
				continue
			}
			from, to := writable(s.input), writable(s.output)
			s.served = slices.Concat(header.accounts, solana.AccountMetaSlice{
				readonly(key(90)), from, to, writable(meta.PublicKey), writable(s.vault.pda), from, to,
			})
			_, err := s.rebuild(append(slices.Clone(header.data), 1, 4, 1, 0, 255, 255, 7))
			if want := meta.IsWritable || slices.Contains(mints, meta.PublicKey); (err == nil) != want {
				t.Errorf("case %d, account %d: accepted should be %v: %v", at, i, want, err)
			}
		}
	}
}

func TestSlippageIsCheckedApartFromTheMinimum(t *testing.T) {
	c := loadSwaps(t)[14]
	quoted := func(amount uint64) error {
		return c.verify(func(q *SwapQuote) { q.QuotedOut, q.MinimumOut = amount, 1_990 })
	}
	equal(t, "slippage", c.Swap.SlippageBPS, uint16(50))
	equal(t, "within", quoted(2_001), nil)
	if err := quoted(2_002); err == nil || !strings.Contains(err.Error(), "slippage") {
		t.Fatal(err)
	}
}

func TestAWritableHopProgramIsRefused(t *testing.T) {
	const firstHop = 12 // after the fixed accounts of a rebalance swap
	for i, c := range loadSwaps(t) {
		if c.Swap.Mode == Recovery {
			continue
		}
		tables := c.context().tables
		tx := recompile(c.Served.TxBase64, tables, tables, func(served []*solana.GenericInstruction) {
			served[len(served)-1].AccountValues[firstHop].IsWritable = true
		})
		equal(t, "unchanged", c.verify(func(*SwapQuote) {}), nil)
		err := c.verify(func(q *SwapQuote) { q.TxBase64 = tx })
		if err == nil || !strings.Contains(err.Error(), "read-only account writable") {
			t.Errorf("case %d: %v", i, err)
		}
	}
}

func TestAnUnknownPriceRouteIsRefused(t *testing.T) {
	c := loadSwaps(t)[14]
	found := c.routes()[0]
	parse := func(account *Account) error {
		_, err := parsePriceRoute(account, c.ProgramID)
		return err
	}
	clamps := func(count int) *Account {
		data := bytes.Clone(found.Data)
		data[3], data[4], data[5] = 0, byte(count*17), 0
		copy(data[48:], bytes.Repeat(append([]byte{3}, make([]byte, 16)...), count))
		return &Account{c.ProgramID, data}
	}
	equal(t, "route", parse(found), nil)
	equal(t, "six factors", parse(clamps(6)), nil)
	ratios := func(count, discriminator int, option byte) *Account {
		brick := slices.Concat([]byte{1}, make([]byte, 104), []byte{byte(discriminator)},
			make([]byte, discriminator+2), []byte{option}, make([]byte, 2*int(option)), make([]byte, 47), []byte{0})
		data := bytes.Clone(found.Data)
		data[3] = byte(2 * count)
		binary.LittleEndian.PutUint16(data[4:], uint16(count*len(brick)))
		copy(data[48:], bytes.Repeat(brick, count))
		return &Account{c.ProgramID, data}
	}
	equal(t, "three ratios", parse(ratios(3, 8, 1)), nil)
	growth := clamps(1)
	growth.Data[4], growth.Data[48] = 33, 4
	equal(t, "growth cap", parse(growth), nil)
	long := found.with(4, 641&255)
	long.Data[5] = 641 >> 8
	for name, account := range map[string]*Account{
		"kind": found.with(0, 9), "version": found.with(1, 2), "accounts": found.with(3, 9),
		"factor": found.with(48, 5), "empty": found.with(4, 0),
		"truncated": found.with(4, found.Data[4]-1), "too long": long, "seven factors": clamps(7),
		"four ratios": ratios(4, 8, 1), "discriminator": ratios(1, 9, 0), "option": ratios(1, 8, 2),
		"owner": {key(9), found.Data}, "missing": nil,
	} {
		if err := parse(account); !errors.Is(err, ErrVerification) {
			t.Errorf("%s: %v", name, err)
		}
	}
}
