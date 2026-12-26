package acta

import (
	"bytes"
	"context"
	"encoding/binary"
	"maps"
	"math"
	"math/bits"
	"slices"
	"strconv"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
)

const (
	rebalanceSwap  = 45
	recoverySwap   = 46
	closingSwap    = 68
	stagingSwap    = 76
	bps            = 10_000
	noAmountOffset = math.MaxUint16
)

var (
	defaultPriceShards = []uint16{0, 1}

	pythPushOracle    = solana.MustPublicKeyFromBase58("pythWSnswVUd12oZpeFP8e9CVaEqJg25g1Vtc2biRsT")
	stakePoolPrograms = []solana.PublicKey{
		solana.MustPublicKeyFromBase58("SPoo1Ku8WFXoNDMHPsrGSTSG1Y47rzgn41SLUNakuHy"),
		solana.MustPublicKeyFromBase58("SPMBzsVUuoHA4Jm6KunbsotaahvVikZs1JyTW6iJvbn"),
	}
)

type SwapMode string

const (
	Rebalance SwapMode = "rebalance"
	Recovery  SwapMode = "recovery"
	Closing   SwapMode = "closing"
)

type SwapDirection string

const (
	MainToSecond SwapDirection = "main_to_second"
	SecondToMain SwapDirection = "second_to_main"
)

// SwapRequest is a swap between a vault's two mints. Send Data as a SwapQuote request.
type SwapRequest struct {
	ID          string
	Vault       solana.PublicKey
	Mode        SwapMode
	Direction   SwapDirection
	Amount      uint64
	SlippageBPS uint16
}

// NewSwapRequest makes a Rebalance request with a new id.
func NewSwapRequest(
	vault solana.PublicKey, direction SwapDirection, amount uint64, slippageBPS uint16,
) SwapRequest {
	return SwapRequest{uuid.NewString(), vault, Rebalance, direction, amount, slippageBPS}
}

func (r SwapRequest) Data() map[string]any {
	return map[string]any{
		"request_id":   r.ID,
		"vault_pda":    r.Vault.String(),
		"mode":         r.Mode,
		"direction":    r.Direction,
		"amount":       strconv.FormatUint(r.Amount, 10),
		"slippage_bps": r.SlippageBPS,
	}
}

// SwapQuote is the result of a SwapQuote request.
type SwapQuote struct {
	RequestID   string   `json:"request_id"`
	ExecutionID string   `json:"execution_id"`
	Mode        SwapMode `json:"mode"`
	TxBase64    string   `json:"tx_base64"`
	AmountIn    uint64   `json:"in_amount,string"`
	QuotedOut   uint64   `json:"quoted_out_amount,string"`
	MinimumOut  uint64   `json:"minimum_out_amount,string"`
	ValidUntil  int64    `json:"valid_until"`
	// Staging is "none", or which half of a two-transaction swap this is: "stage" or "unstage".
	Staging string `json:"staging"`
}

// MinimumOutput is the least you accept from a swap, from your own price.
//
// When quote.Staging is "unstage", the swap spends the whole staged amount, quote.AmountIn of the
// staging mint, whatever amount you asked for. Price Amount for that.
type MinimumOutput struct {
	// Amount is the least of the mint you swap to. A swap without it is refused.
	Amount uint64
	// Staged lists the mints a swap may stop at between two transactions, and the least of each
	// you accept from a first half. Both halves are refused through any other mint.
	Staged map[solana.PublicKey]uint64
}

// VaultSwapper verifies and signs the swaps one vault makes, as its operator.
type VaultSwapper struct {
	Accounts Accounts
	Signer   Signer
	Vault    solana.PublicKey
	// SecondMint is the mint your prices are for. Swaps are refused once governance changes it.
	SecondMint solana.PublicKey
	// PriceShards are the Pyth push-oracle shards a recovery may be priced from; 0 and 1 by default.
	PriceShards []uint16
	// Limits defaults to 1400000 units at 50000 micro-lamports.
	Limits ComputeLimits
	// ProgramID defaults to the Acta program.
	ProgramID solana.PublicKey
}

// Sign checks a swap quote and returns the data of a SwapSubmit request.
func (s VaultSwapper) Sign(
	ctx context.Context, request SwapRequest, quote SwapQuote, minimum MinimumOutput,
) (map[string]any, error) {
	if s.ProgramID.IsZero() {
		s.ProgramID = ProgramID
	}
	s.Limits = s.Limits.or(maxComputeUnits, 50_000)
	if len(s.PriceShards) == 0 {
		s.PriceShards = defaultPriceShards
	}
	if quote.Staging != "stage" && minimum.Amount == 0 {
		return nil, refuse("set MinimumOutput.Amount")
	}
	tx, err := decodeTransaction(quote.TxBase64)
	if err != nil {
		return nil, err
	}
	addresses := []solana.PublicKey{s.Vault}
	for _, lookup := range tx.Message.AddressTableLookups {
		addresses = append(addresses, lookup.AccountKey)
	}
	accounts, err := readAccounts(ctx, s.Accounts, addresses)
	if err != nil {
		return nil, err
	}
	swap := swapping{
		request: request, quote: quote, minimum: minimum,
		operator: s.Signer.PublicKey(), shards: s.PriceShards,
	}
	if swap.vault, err = parseVault(s.Vault, accounts[0], s.ProgramID); err != nil {
		return nil, err
	}
	if swap.vault.Second.Mint != s.SecondMint {
		return nil, refuse("the vault's second mint is %s, not SecondMint", swap.vault.Second.Mint)
	}
	if swap.tables, err = parseLookupTables(addresses[1:], accounts[1:]); err != nil {
		return nil, err
	}
	mints := []solana.PublicKey{swap.vault.Main.Mint, swap.vault.Second.Mint}
	mints = slices.AppendSeq(mints, maps.Keys(minimum.Staged))
	if swap.routes, err = readPriceRoutes(ctx, s.Accounts, s.ProgramID, mints); err != nil {
		return nil, err
	}
	if err := swap.verify(tx, s.Limits); err != nil {
		return nil, err
	}
	if quote.ValidUntil <= time.Now().Unix() {
		return nil, refuse("the swap quote has expired")
	}
	signed, err := signTransaction(ctx, tx, s.Signer)
	if err != nil {
		return nil, err
	}
	return map[string]any{"execution_id": quote.ExecutionID, "signed_tx_base64": signed}, nil
}

// priceRoute lists the accounts the program reads to price a mint.
type priceRoute struct {
	mint    solana.PublicKey
	sources []priceSource
}

// priceSource is a Pyth feed, or an account with a ratio and the program data of its owner.
type priceSource struct {
	feed    []byte
	maxAge  uint64
	account solana.PublicKey
	data    solana.PublicKey
}

func priceRouteAddress(program, mint solana.PublicKey) (solana.PublicKey, error) {
	return pda(program, []byte("price_route"), mint[:])
}

func readPriceRoutes(
	ctx context.Context, reader Accounts, program solana.PublicKey, mints []solana.PublicKey,
) (map[solana.PublicKey]priceRoute, error) {
	addresses := make([]solana.PublicKey, len(mints))
	for i, mint := range mints {
		address, err := priceRouteAddress(program, mint)
		if err != nil {
			return nil, err
		}
		addresses[i] = address
	}
	accounts, err := readAccounts(ctx, reader, addresses)
	if err != nil {
		return nil, err
	}
	routes := map[solana.PublicKey]priceRoute{}
	for i, account := range accounts {
		route, err := parsePriceRoute(account, program)
		if err != nil {
			return nil, err
		}
		if route.mint != mints[i] {
			return nil, refuse("a price route is for a different mint")
		}
		routes[route.mint] = route
	}
	return routes, nil
}

func parsePriceRoute(account *Account, program solana.PublicKey) (priceRoute, error) {
	malformed := refuse("a price route is malformed; update the SDK")
	data, err := programData(account, program, 15, 952)
	if err != nil {
		return priceRoute{}, err
	}
	length := int(binary.LittleEndian.Uint16(data[4:]))
	if length > 640 {
		return priceRoute{}, malformed
	}
	route := priceRoute{mint: keyAt(data, 8)}
	r := &byteReader{left: data[48 : 48+length]}
	bricks, accounts := 0, 0
	for ; len(r.left) > 0 && !r.failed; bricks++ {
		switch r.number(1) {
		case 0:
			route.sources = append(route.sources, priceSource{feed: r.take(32), maxAge: r.number(4)})
			r.take(4)
			accounts++
		case 1:
			keys := r.take(96)
			r.take(8)
			discriminator := int(r.number(1))
			if r.failed || discriminator > 8 {
				return priceRoute{}, malformed
			}
			r.take(discriminator + 2)
			r.option(2)
			r.take(3 + 3 + 1 + 8 + 16 + 16)
			r.option(7)
			source := priceSource{account: keyAt(keys, 0), data: keyAt(keys, 64)}
			route.sources = append(route.sources, source)
			accounts += 2
		case 2:
			r.take(20)
			r.option(5)
		case 3:
			r.take(16)
		case 4:
			r.take(32)
		default:
			return priceRoute{}, malformed
		}
	}
	if r.failed || bricks == 0 || bricks > 6 || accounts != int(data[3]) {
		return priceRoute{}, malformed
	}
	return route, nil
}

// accounts lists the route and what it reads, with Pyth prices from one push-oracle shard.
func (r priceRoute) accounts(d *derive, shard uint16) solana.AccountMetaSlice {
	metas := solana.AccountMetaSlice{readonly(d.keep(priceRouteAddress(d.program, r.mint)))}
	for _, source := range r.sources {
		if source.feed == nil {
			metas = append(metas, readonly(source.account), readonly(source.data))
			continue
		}
		metas = append(metas, readonly(d.feed(source.feed, shard)))
	}
	return metas
}

func (d *derive) feed(id []byte, shard uint16) solana.PublicKey {
	return d.keep(pda(pythPushOracle, binary.LittleEndian.AppendUint16(nil, shard), id))
}

// swapping is everything the expected swap transaction is rebuilt from. Only the route comes
// from the served one.
type swapping struct {
	request  SwapRequest
	quote    SwapQuote
	minimum  MinimumOutput
	operator solana.PublicKey
	vault    *Vault
	routes   map[solana.PublicKey]priceRoute
	shards   []uint16
	tables   map[solana.PublicKey][]solana.PublicKey

	d             *derive
	served        solana.AccountMetaSlice
	input, output solana.PublicKey
	used          map[solana.PublicKey]bool
}

func (s *swapping) verify(tx *solana.Transaction, limits ComputeLimits) error {
	if err := s.checkTerms(); err != nil {
		return err
	}
	keys, granted, err := resolveKeys(tx.Message, s.tables)
	if err != nil {
		return err
	}
	served := tx.Message.Instructions
	metas := make([]solana.AccountMetaSlice, len(served))
	at := -1
	for i, ix := range served {
		for _, index := range append([]uint16{ix.ProgramIDIndex}, ix.Accounts...) {
			if int(index) >= len(keys) {
				return refuse("an account index is out of range")
			}
		}
		for _, index := range ix.Accounts {
			key := keys[index]
			metas[i] = append(metas[i], solana.NewAccountMeta(key, granted[key].writable, false))
		}
		if at < 0 && keys[ix.ProgramIDIndex] == s.vault.ProgramID {
			at = i
		}
	}
	if at < 2 || len(served) != at+1 {
		return refuse("unexpected number of instructions")
	}
	units, err := computeBudget(served[0].Data, 2, 4, 1, uint64(min(limits.Units, maxComputeUnits)))
	if err != nil {
		return err
	}
	price, err := computeBudget(served[1].Data, 3, 8, 0, limits.UnitPrice)
	if err != nil {
		return err
	}
	s.d, s.used = &derive{program: s.vault.ProgramID}, map[solana.PublicKey]bool{}
	s.served = metas[at]
	swap, err := s.rebuild(served[at].Data)
	if err != nil {
		return err
	}
	expected := []solana.Instruction{units, price}
	created := map[solana.PublicKey]bool{}
	for i := 2; i < at; i++ {
		setup, err := s.setup(keys[served[i].ProgramIDIndex], metas[i], created)
		if err != nil {
			return err
		}
		expected = append(expected, setup)
	}
	if s.d.err != nil {
		return s.d.err
	}
	return requireExact(served, keys, granted, s.operator, append(expected, swap))
}

func (s *swapping) checkTerms() error {
	request, quote, slot := s.request, s.quote, s.vault.Staging
	if request.Vault != s.vault.pda {
		return refuse("the request names a different vault")
	}
	if quote.RequestID != request.ID || quote.Mode != request.Mode {
		return refuse("the quote answers a different request")
	}
	switch {
	case request.Direction != MainToSecond && request.Direction != SecondToMain:
		return refuse("unknown swap direction")
	case request.Mode == Rebalance:
	case (request.Mode == Recovery || request.Mode == Closing) && request.Direction == SecondToMain:
	default:
		return refuse("a recovery or closing swap only goes back to the main mint")
	}
	spend := request.Amount
	switch quote.Staging {
	case "none":
	case "stage":
		if slot.Amount != 0 {
			return refuse("the vault already has a staged amount")
		}
	case "unstage":
		if slot.Amount == 0 {
			return refuse("the vault has nothing staged")
		}
		spend = slot.Amount
	default:
		return refuse("unknown staging step; update the SDK")
	}
	if quote.AmountIn != spend || spend == 0 {
		return refuse("the quote spends a different amount")
	}
	if request.SlippageBPS > bps || quote.QuotedOut == 0 || quote.MinimumOut == 0 ||
		quote.ValidUntil <= 0 {
		return refuse("the quote's amounts or validity are invalid")
	}
	high, low := bits.Mul64(quote.QuotedOut, uint64(bps-request.SlippageBPS))
	if least, _ := bits.Div64(high, low, bps); quote.MinimumOut < least {
		return refuse("the minimum output exceeds the slippage you asked for")
	}
	if quote.Staging != "stage" && quote.MinimumOut < s.minimum.Amount {
		return refuse("the minimum output is below yours")
	}
	return nil
}

// setup rebuilds an instruction that prepares the route: a token account for a mint on the way,
// or the balance update of a stake pool the vault prices.
func (s *swapping) setup(
	program solana.PublicKey, served solana.AccountMetaSlice, created map[solana.PublicKey]bool,
) (solana.Instruction, error) {
	if program == solana.SPLAssociatedTokenAccountProgramID && len(served) == 6 {
		asset := Asset{served[3].PublicKey, served[5].PublicKey}
		if err := s.requireOutsideMint(asset); err != nil {
			return nil, err
		}
		account := s.d.token(s.vault.pda, asset)
		if created[account] || !s.used[account] {
			return nil, refuse("the transaction creates an account the swap does not use")
		}
		created[account] = true
		return createVaultTokenAccount(s.operator, s.vault.pda, account, asset), nil
	}
	if !slices.Contains(stakePoolPrograms, program) || len(served) != 7 {
		return nil, refuse("unexpected instruction before the swap")
	}
	pool, tokenProgram := served[0].PublicKey, served[6].PublicKey
	priced := false
	for _, route := range s.routes {
		for _, source := range route.sources {
			priced = priced || (source.feed == nil && source.account == pool)
		}
	}
	if !priced || !isTokenProgram(tokenProgram) {
		return nil, refuse("the transaction updates a stake pool the vault does not price")
	}
	return solana.NewInstruction(program, solana.AccountMetaSlice{
		writable(pool),
		readonly(s.d.keep(pda(program, pool[:], []byte("withdraw")))),
		writable(served[2].PublicKey),
		readonly(served[3].PublicKey),
		writable(served[4].PublicKey),
		writable(served[5].PublicKey),
		readonly(tokenProgram),
	}, []byte{7}), nil
}

func isTokenProgram(program solana.PublicKey) bool {
	return program == solana.TokenProgramID || program == solana.Token2022ProgramID
}

func (s *swapping) requireOutsideMint(asset Asset) error {
	vault := s.vault
	if !isTokenProgram(asset.TokenProgram) {
		return refuse("unknown token program")
	}
	if asset.Mint == vault.Main.Mint || asset.Mint == vault.Second.Mint || asset.Mint == vault.ShareMint {
		return refuse("a vault mint cannot be a stop on the way")
	}
	return nil
}

// swapHeader is the swap instruction before its route.
type swapHeader struct {
	data     []byte
	accounts solana.AccountMetaSlice
	// pinned accounts keep their permissions whatever the route asks for.
	pinned solana.AccountMetaSlice
}

func (s *swapping) rebuild(served []byte) (solana.Instruction, error) {
	build := s.direct
	if s.quote.Staging != "none" {
		build = s.staged
	}
	header, err := build()
	if err != nil {
		return nil, err
	}
	if len(served) < len(header.data) || len(s.served) < len(header.accounts) {
		return nil, refuse("the swap instruction is truncated")
	}
	route := served[len(header.data):]
	hops, err := s.hops(route, s.served[len(header.accounts):])
	if err != nil {
		return nil, err
	}
	fixed := map[solana.PublicKey]bool{}
	pinned, accounts := header.pinned, header.accounts
	for _, hop := range hops {
		pinned = append(pinned, hop[:3]...)
		accounts = append(accounts, hop...)
	}
	for _, meta := range pinned {
		if !meta.IsWritable {
			fixed[meta.PublicKey] = true
		}
	}
	for _, hop := range hops {
		for _, meta := range hop[3:] {
			if meta.IsWritable && fixed[meta.PublicKey] {
				return nil, refuse("the route makes a read-only account writable")
			}
		}
	}
	data := append(slices.Clone(header.data), route...)
	return solana.NewInstruction(s.vault.ProgramID, accounts, data), nil
}

func (s *swapping) terms(data []byte) []byte {
	for _, value := range []uint64{
		s.quote.AmountIn, s.quote.MinimumOut, uint64(s.quote.ValidUntil),
	} {
		data = binary.LittleEndian.AppendUint64(data, value)
	}
	return data
}

func (s *swapping) direct() (swapHeader, error) {
	d, vault := s.d, s.vault
	main, second := d.token(vault.pda, vault.Main), d.token(vault.pda, vault.Second)
	s.input, s.output = main, second
	if s.request.Direction == SecondToMain {
		s.input, s.output = second, main
	}
	config := readonly(d.pda([]byte("global_config")))
	custody := solana.AccountMetaSlice{writable(main), writable(second)}
	mints := solana.AccountMetaSlice{readonly(vault.Main.Mint), readonly(vault.Second.Mint)}
	programs := solana.AccountMetaSlice{
		readonly(vault.Main.TokenProgram), readonly(vault.Second.TokenProgram),
	}
	before := solana.AccountMetaSlice{
		solana.NewAccountMeta(s.operator, false, true), writable(vault.pda),
	}
	var after solana.AccountMetaSlice
	var data []byte
	switch s.request.Mode {
	case Rebalance:
		data = []byte{rebalanceSwap, 0}
		if s.request.Direction == SecondToMain {
			data[1] = 1
		}
		before = append(before, config)
		after = solana.AccountMetaSlice{readonly(vault.ShareMint), readonly(s.stake())}
	case Recovery:
		data = []byte{recoverySwap}
		after = solana.AccountMetaSlice{readonly(vault.ShareMint)}
	default:
		data = []byte{closingSwap}
		after = solana.AccountMetaSlice{config}
	}
	after = append(slices.Concat(programs, after), readonly(d.pda([]byte("swap_venues"))))
	header := swapHeader{
		data:     s.terms(data),
		accounts: slices.Concat(before, custody, mints, after),
		pinned:   slices.Concat(before, custody, after),
	}
	if s.request.Mode != Recovery {
		return header, nil
	}
	prices, err := s.prices(len(header.accounts), vault.Main.Mint, vault.Second.Mint)
	header.accounts = append(header.accounts, prices...)
	return header, err
}

func (s *swapping) staged() (swapHeader, error) {
	d, vault := s.d, s.vault
	if len(s.served) < 9 {
		return swapHeader{}, refuse("the swap instruction is truncated")
	}
	staging := Asset{s.served[7].PublicKey, s.served[8].PublicKey}
	if err := s.requireOutsideMint(staging); err != nil {
		return swapHeader{}, err
	}
	stages, toMain := s.quote.Staging == "stage", s.request.Direction == SecondToMain
	least, accepted := s.minimum.Staged[staging.Mint]
	if !accepted || (stages && least == 0) {
		return swapHeader{}, refuse("the swap stages through a mint you do not accept")
	}
	if stages && s.quote.MinimumOut < least {
		return swapHeader{}, refuse("the minimum output is below yours")
	}
	generation, step := vault.Staging.Generation, byte(1)
	if stages {
		generation, step = generation+1, 0
		if generation == 0 {
			return swapHeader{}, refuse("the staging generation overflows")
		}
	} else if staging.Mint != vault.Staging.Mint {
		return swapHeader{}, refuse("the vault staged a different mint")
	}
	recovers := stages && s.request.Mode == Recovery
	if recovers {
		step = 2
	}
	leg, side := vault.Main, byte(0)
	if stages == toMain {
		leg, side = vault.Second, 1
	}
	legAccount, stagingAccount := d.token(vault.pda, leg), d.token(vault.pda, staging)
	s.input, s.output = legAccount, stagingAccount
	if !stages {
		s.input, s.output = stagingAccount, legAccount
	}
	accounts := solana.AccountMetaSlice{
		solana.NewAccountMeta(s.operator, false, true),
		writable(vault.pda),
		readonly(d.pda([]byte("global_config"))),
		writable(legAccount),
		readonly(leg.Mint),
		readonly(leg.TokenProgram),
		writable(stagingAccount),
		readonly(staging.Mint),
		readonly(staging.TokenProgram),
		readonly(vault.ShareMint),
		readonly(s.stake()),
		readonly(d.pda([]byte("swap_venues"))),
	}
	data := binary.LittleEndian.AppendUint64(s.terms([]byte{stagingSwap, step, side}), generation)
	header := swapHeader{data, accounts, slices.Concat(accounts[:4], accounts[5:7], accounts[8:])}
	if !recovers {
		return header, nil
	}
	prices, err := s.prices(len(accounts), leg.Mint, staging.Mint)
	if err != nil {
		return header, err
	}
	tail := solana.AccountMetaSlice{
		writable(d.token(vault.pda, vault.Main)), readonly(vault.Main.TokenProgram),
	}
	header.accounts = slices.Concat(accounts, prices, tail)
	mainPrices, err := s.prices(len(header.accounts), vault.Main.Mint)
	header.accounts = append(header.accounts, mainPrices...)
	header.pinned = slices.Concat(header.pinned, tail, mainPrices)
	return header, err
}

func (s *swapping) stake() solana.PublicKey { return stakeAccount(s.d, s.vault) }

func stakeAccount(d *derive, vault *Vault) solana.PublicKey {
	authority := d.pda([]byte("manager_stake"), vault.pda[:])
	return d.token(authority, Asset{vault.ShareMint, solana.TokenProgramID})
}

// prices finds the accounts that price each mint, on whichever of your shards the venue used.
func (s *swapping) prices(at int, mints ...solana.PublicKey) (solana.AccountMetaSlice, error) {
	var found solana.AccountMetaSlice
next:
	for _, mint := range mints {
		route, known := s.routes[mint]
		if !known {
			return nil, refuse("no price route for %s", mint)
		}
		for _, shard := range s.shards {
			section := route.accounts(s.d, shard)
			start := at + len(found)
			if len(s.served) < start+len(section) {
				continue
			}
			same := func(want, served *solana.AccountMeta) bool {
				return want.PublicKey == served.PublicKey
			}
			if slices.EqualFunc(section, s.served[start:start+len(section)], same) {
				found = append(found, section...)
				continue next
			}
		}
		return nil, refuse("the swap prices %s from other accounts", mint)
	}
	return found, nil
}

func (s *swapping) hops(
	route []byte, accounts solana.AccountMetaSlice,
) ([]solana.AccountMetaSlice, error) {
	r := &byteReader{left: route}
	count := int(r.number(1))
	if count < 1 || count > 4 || len(accounts) > 128 {
		return nil, refuse("the route is too long")
	}
	var hops []solana.AccountMetaSlice
	source, total := s.input, 0
	for i := range count {
		size, length, offset := int(r.number(1)), int(r.number(2)), int(r.number(2))
		if offset != noAmountOffset {
			numerator, denominator := r.number(8), r.number(8)
			if i == 0 || numerator == 0 || denominator == 0 || offset+8 > length {
				return nil, refuse("a hop's amount offset is invalid")
			}
		}
		r.take(length)
		total += length
		if size < 1 || size > 64 || length == 0 || len(accounts) < 3+size {
			return nil, refuse("a hop is malformed")
		}
		hop, err := s.hop(accounts[:3+size], source, i == count-1)
		if err != nil {
			return nil, err
		}
		hops = append(hops, hop)
		source, accounts = hop[2].PublicKey, accounts[3+size:]
	}
	if r.failed || len(r.left) > 0 || len(accounts) > 0 || total > 1024 {
		return nil, refuse("the route is malformed")
	}
	return hops, nil
}

func (s *swapping) hop(
	served solana.AccountMetaSlice, source solana.PublicKey, last bool,
) (solana.AccountMetaSlice, error) {
	vault := s.vault
	start, end := served[1].PublicKey, served[2].PublicKey
	if start != source || last != (end == s.output) || (!last && end == s.input) {
		return nil, refuse("the route does not lead from the input to the output")
	}
	names := map[solana.PublicKey]bool{}
	for _, meta := range served[3:] {
		names[meta.PublicKey] = true
		s.used[meta.PublicKey] = true
	}
	if !last {
		s.used[end] = true
	}
	if !names[vault.pda] || !names[start] || !names[end] {
		return nil, refuse("a hop does not name the vault and its accounts")
	}
	for _, leg := range []solana.PublicKey{s.input, s.output} {
		if names[leg] && leg != start && leg != end {
			return nil, refuse("a hop touches the vault's other token account")
		}
	}
	shares := s.d.token(vault.pda, Asset{vault.ShareMint, solana.TokenProgramID})
	for _, meta := range served {
		if key := meta.PublicKey; key == s.operator || key == vault.ShareMint || key == shares {
			return nil, refuse("the route touches your key or the vault's shares")
		}
	}
	if served[0].IsWritable {
		return nil, refuse("the route makes a read-only account writable")
	}
	return slices.Concat(solana.AccountMetaSlice{
		readonly(served[0].PublicKey), writable(start), writable(end),
	}, served[3:]), nil
}

// byteReader reads until the data ends, then only reports that it failed.
type byteReader struct {
	left   []byte
	failed bool
}

func (r *byteReader) take(size int) []byte {
	if r.failed || len(r.left) < size {
		r.failed = true
		return bytes.Repeat([]byte{0}, size)
	}
	taken := r.left[:size]
	r.left = r.left[size:]
	return taken
}

func (r *byteReader) number(size int) uint64 {
	return binary.LittleEndian.Uint64(append(slices.Clone(r.take(size)), make([]byte, 8-size)...))
}

func (r *byteReader) option(size int) {
	switch r.number(1) {
	case 0:
	case 1:
		r.take(size)
	default:
		r.failed = true
	}
}
