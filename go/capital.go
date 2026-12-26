package acta

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

const (
	processEquity          = 37
	processWithdrawals     = 38
	processDeposits        = 39
	finalizeCycle          = 40
	setAcceptingDeposits   = 44
	processFinalWithdrawal = 60
	finalizeShutdown       = 69

	batchUsers      = 3
	requestLength   = 344
	depositRequest  = 12
	withdrawRequest = 13

	// A Pyth price account up to its publish time.
	pythPublishTime = 93
	pythPriceLength = 101
	// A node forgets a recent transaction status about 300 slots after it lands.
	statusBlocks = 150
)

const (
	phaseIdle = iota
	phaseActive
	phaseSettling
	phaseProcessingCapital
)

const (
	safetyNormal = iota
	safetyFrozen
	safetyEmergencyUnwind
	safetyWithdrawOnly
	safetyClosing
)

// CapitalAction is one step of a vault's capital cycle. The empty action is nothing to do.
type CapitalAction string

const (
	CloseDeposits      CapitalAction = "close_deposits"
	OpenDeposits       CapitalAction = "open_deposits"
	ComputeEquity      CapitalAction = "compute_equity"
	ProcessDeposits    CapitalAction = "process_deposits"
	ProcessWithdrawals CapitalAction = "process_withdrawals"
	FinalizeCycle      CapitalAction = "finalize_cycle"
	FinalizeShutdown   CapitalAction = "finalize_shutdown"
)

// WindowPolicy says when deposits open and close. A vault does not trade while they are open.
type WindowPolicy struct {
	// Reopen opens deposits again after each TradingWindow.
	Reopen        bool
	DepositWindow time.Duration
	TradingWindow time.Duration
}

// VaultCapital runs one vault's deposits and withdrawals: the operator's side of its capital cycle.
//
// Depositors queue requests on chain. The operator prices the vault's equity, processes the queues
// and finalizes the cycle, so the vault can trade again. The signer pays the network fees and must
// be the vault's primary delegate or governance.
type VaultCapital struct {
	RPC    *rpc.Client
	Signer Signer
	Vault  solana.PublicKey
	Policy WindowPolicy
	// PriceShards are the Pyth push-oracle shards to price equity from; 0 and 1 by default. Each
	// mint uses the first one with fresh prices.
	PriceShards []uint16
	// ProgramID defaults to the Acta program.
	ProgramID solana.PublicKey

	accepting bool
	since     time.Time
}

// Next returns what Step would do now.
//
// Before ComputeEquity, swap what the vault holds in its second mint back to the main one. The
// program does not allow that swap once equity is priced.
func (c *VaultCapital) Next(ctx context.Context) (CapitalAction, error) {
	_, action, err := c.read(ctx)
	return action, err
}

// Step reads the vault and does the one thing it needs. It returns what was done.
func (c *VaultCapital) Step(ctx context.Context) (CapitalAction, error) {
	vault, action, err := c.read(ctx)
	if err != nil || action == "" {
		return "", err
	}
	b := newCapitalBuilder(vault, c.Signer.PublicKey())
	switch action {
	case CloseDeposits, OpenDeposits:
		err = c.send(ctx, b, 0, b.setAccepting(action == OpenDeposits))
	case FinalizeCycle:
		err = c.send(ctx, b, 0, b.finalizeCycle())
	case ComputeEquity, FinalizeShutdown:
		opcode := byte(processEquity)
		if action == FinalizeShutdown {
			opcode = finalizeShutdown
		}
		var prices solana.AccountMetaSlice
		if prices, err = c.prices(ctx, b); err == nil {
			err = c.send(ctx, b, 0, b.equity(opcode, prices))
		}
	case ProcessDeposits:
		err = c.processDeposits(ctx, b)
	case ProcessWithdrawals:
		err = c.processWithdrawals(ctx, b)
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", action, err)
	}
	return action, nil
}

func (c *VaultCapital) program() solana.PublicKey {
	return Builder{ProgramID: c.ProgramID}.program()
}

func (c *VaultCapital) read(ctx context.Context) (*Vault, CapitalAction, error) {
	accounts, err := readAccounts(ctx, RPCAccounts(c.RPC), []solana.PublicKey{c.Vault})
	if err != nil {
		return nil, "", err
	}
	vault, err := parseVault(c.Vault, accounts[0], c.program())
	if err != nil {
		return nil, "", err
	}
	state, now := parseCapitalState(accounts[0].Data), time.Now()
	if c.since.IsZero() || c.accepting != state.accepting {
		c.accepting, c.since = state.accepting, now
	}
	return vault, state.next(now.Sub(c.since), c.Policy, now), nil
}

func (c *VaultCapital) prices(
	ctx context.Context, b *capitalBuilder,
) (solana.AccountMetaSlice, error) {
	mints := []solana.PublicKey{b.vault.Main.Mint, b.vault.Second.Mint}
	routes, err := readPriceRoutes(ctx, RPCAccounts(c.RPC), c.program(), mints)
	if err != nil {
		return nil, err
	}
	shards := c.PriceShards
	if len(shards) == 0 {
		shards = defaultPriceShards
	}
	feeds := []solana.PublicKey{}
	for _, mint := range mints {
		for _, shard := range shards {
			feeds = append(feeds, routes[mint].feeds(b.derive, shard)...)
		}
	}
	accounts, err := readAccounts(ctx, RPCAccounts(c.RPC), feeds)
	if err != nil {
		return nil, err
	}
	published := map[solana.PublicKey]int64{}
	for i, account := range accounts {
		if account != nil && len(account.Data) >= pythPriceLength {
			published[feeds[i]] = int64(u64At(account.Data, pythPublishTime))
		}
	}
	var prices solana.AccountMetaSlice
	for _, mint := range mints {
		prices = append(prices, routes[mint].freshest(b.derive, shards, published, time.Now())...)
	}
	return prices, nil
}

// freshest lists the route's accounts on the first shard with fresh prices, else on the last.
func (r priceRoute) freshest(
	d *derive, shards []uint16, published map[solana.PublicKey]int64, now time.Time,
) solana.AccountMetaSlice {
	at := slices.IndexFunc(shards, func(shard uint16) bool {
		return r.fresh(d, shard, published, now.Unix())
	})
	if at < 0 {
		at = len(shards) - 1
	}
	return r.accounts(d, shards[at])
}

func (r priceRoute) feeds(d *derive, shard uint16) (feeds []solana.PublicKey) {
	for _, source := range r.sources {
		if source.feed != nil {
			feeds = append(feeds, d.feed(source.feed, shard))
		}
	}
	return feeds
}

func (r priceRoute) fresh(
	d *derive, shard uint16, published map[solana.PublicKey]int64, now int64,
) bool {
	for _, source := range r.sources {
		if source.feed == nil {
			continue
		}
		at, found := published[d.feed(source.feed, shard)]
		if !found || at < now-int64(source.maxAge) {
			return false
		}
	}
	return true
}

func (c *VaultCapital) processDeposits(ctx context.Context, b *capitalBuilder) error {
	queued, err := c.requests(ctx, depositRequest)
	if err != nil {
		return err
	}
	for batch := range slices.Chunk(usersOf(queued), batchUsers) {
		if err := c.send(ctx, b, b.depositUnits(batch), b.deposits(batch)); err != nil {
			return err
		}
	}
	return nil
}

func (c *VaultCapital) processWithdrawals(ctx context.Context, b *capitalBuilder) error {
	queued, err := c.requests(ctx, withdrawRequest)
	if err != nil {
		return err
	}
	supply, err := c.RPC.GetTokenSupply(ctx, b.vault.ShareMint, rpc.CommitmentConfirmed)
	if err != nil {
		return err
	}
	shares, err := strconv.ParseUint(supply.Value.Amount, 10, 64)
	if err != nil {
		return err
	}
	partial, last := planWithdrawals(queued, shares)
	for batch := range slices.Chunk(partial, batchUsers) {
		if err := c.send(ctx, b, b.withdrawalUnits(batch), b.withdrawals(batch)); err != nil {
			return err
		}
	}
	if last != nil {
		return c.send(ctx, b, 0, b.finalWithdrawal(*last))
	}
	return nil
}

// capitalRequest is a queued deposit in main-mint units, or a withdrawal in shares.
type capitalRequest struct {
	user   solana.PublicKey
	amount uint64
}

func usersOf(requests []capitalRequest) []solana.PublicKey {
	users := make([]solana.PublicKey, len(requests))
	for i, request := range requests {
		users[i] = request.user
	}
	return users
}

func (c *VaultCapital) requests(ctx context.Context, kind byte) ([]capitalRequest, error) {
	found, err := c.RPC.GetProgramAccountsWithOpts(ctx, c.program(), &rpc.GetProgramAccountsOpts{
		Commitment: rpc.CommitmentConfirmed,
		Encoding:   solana.EncodingBase64,
		Filters: []rpc.RPCFilter{
			{DataSize: requestLength},
			{Memcmp: &rpc.RPCFilterMemcmp{Offset: 0, Bytes: []byte{kind}}},
			{Memcmp: &rpc.RPCFilterMemcmp{Offset: 40, Bytes: c.Vault[:]}},
		},
	})
	if err != nil {
		return nil, err
	}
	var requests []capitalRequest
	for _, entry := range found {
		account := &Account{entry.Account.Owner, entry.Account.Data.GetBinary()}
		data, err := programData(account, c.program(), kind, requestLength)
		if err != nil {
			return nil, err
		}
		if keyAt(data, 40) != c.Vault {
			return nil, refuse("a request is for a different vault")
		}
		if amount := u64At(data, 72); amount > 0 {
			requests = append(requests, capitalRequest{keyAt(data, 8), amount})
		}
	}
	return requests, nil
}

func (c *VaultCapital) send(
	ctx context.Context, b *capitalBuilder, units uint32, instruction solana.Instruction,
) error {
	if b.err != nil {
		return b.err
	}
	instructions := []solana.Instruction{instruction}
	if units > 0 {
		data := binary.LittleEndian.AppendUint32([]byte{2}, units)
		budget := solana.NewInstruction(computeBudgetProgram, nil, data)
		instructions = []solana.Instruction{budget, instruction}
	}
	_, err := SendTransaction(ctx, c.RPC, c.Signer, instructions...)
	return err
}

var (
	// ErrTransactionFailed means the transaction landed and the program refused it.
	ErrTransactionFailed = errors.New("transaction failed")
	// ErrTransactionExpired means the transaction did not land in time and never will.
	ErrTransactionExpired = errors.New("transaction expired")
)

// confirmInterval is a variable so that tests do not wait.
var confirmInterval = time.Second

// SendTransaction sends one transaction that signer pays for, and waits until it is confirmed or
// ctx ends. A transaction lands or expires in about a minute, but a node that does not answer
// cannot tell which, so give ctx a deadline.
//
// A signature with an error other than ErrTransactionFailed or ErrTransactionExpired may still
// land. Look it up before you send again.
func SendTransaction(
	ctx context.Context, client *rpc.Client, signer Signer, instructions ...solana.Instruction,
) (solana.Signature, error) {
	var signature solana.Signature
	latest, err := client.GetLatestBlockhash(ctx, rpc.CommitmentConfirmed)
	if err != nil {
		return signature, err
	}
	payer := solana.TransactionPayer(signer.PublicKey())
	tx, err := solana.NewTransaction(instructions, latest.Value.Blockhash, payer)
	if err != nil {
		return signature, err
	}
	tx.Signatures = make([]solana.Signature, tx.Message.Header.NumRequiredSignatures)
	signed, err := signTransaction(ctx, tx, signer)
	if err != nil {
		return signature, err
	}
	options := rpc.TransactionOpts{
		Encoding: solana.EncodingBase64, PreflightCommitment: rpc.CommitmentConfirmed,
	}
	signature = tx.Signatures[0]
	// Only an RPC error is an answer. After any other failure the node may have the transaction.
	_, err = client.SendEncodedTransactionWithOpts(ctx, signed, options)
	if refused := (*jsonrpc.RPCError)(nil); errors.As(err, &refused) {
		return signature, err
	}
	lastValid := latest.Value.LastValidBlockHeight
	for {
		done, err := transactionStatus(ctx, client, signature, lastValid)
		if done || err != nil {
			return signature, err
		}
		select {
		case <-ctx.Done():
			return signature, ctx.Err()
		case <-time.After(confirmInterval):
		}
	}
}

// transactionStatus returns whether the transaction is confirmed. A call that fails says nothing.
func transactionStatus(
	ctx context.Context, client *rpc.Client, signature solana.Signature, lastValid uint64,
) (bool, error) {
	// The height comes first: a status read after the last valid block is final.
	height, err := client.GetBlockHeight(ctx, rpc.CommitmentConfirmed)
	if err != nil {
		return false, nil
	}
	statuses, err := client.GetSignatureStatuses(ctx, height > lastValid+statusBlocks, signature)
	if err != nil || len(statuses.Value) != 1 {
		return false, nil
	}
	switch status := statuses.Value[0]; {
	case status == nil && height > lastValid:
		return false, fmt.Errorf("%w: %s", ErrTransactionExpired, signature)
	case status == nil:
		return false, nil
	case status.Err != nil:
		return false, fmt.Errorf("%w: %s: %v", ErrTransactionFailed, signature, status.Err)
	default:
		return status.ConfirmationStatus == rpc.ConfirmationStatusConfirmed ||
			status.ConfirmationStatus == rpc.ConfirmationStatusFinalized, nil
	}
}

// capitalState holds the parts of a vault account that decide its next capital step.
type capitalState struct {
	phase, safety      byte
	priced, accepting  bool
	pendingDeposits    uint32
	pendingWithdrawals uint32
	fallbackDelay      uint64
	closingStartedAt   uint64
	staged             bool
}

// parseCapitalState reads an account that parseVault accepted.
func parseCapitalState(data []byte) capitalState {
	flags := binary.LittleEndian.Uint32(data[12:])
	return capitalState{
		phase:              data[3],
		safety:             data[4],
		priced:             flags&1 != 0,
		accepting:          flags&2 != 0,
		pendingDeposits:    binary.LittleEndian.Uint32(data[320:]),
		pendingWithdrawals: binary.LittleEndian.Uint32(data[324:]),
		fallbackDelay:      u64At(data, 408),
		closingStartedAt:   u64At(data, 432),
		staged:             u64At(data, 488) != 0,
	}
}

// next returns what the vault needs. held is how long deposits have been as open or closed as now.
func (v capitalState) next(held time.Duration, policy WindowPolicy, now time.Time) CapitalAction {
	action := v.step(held, policy)
	// Equity and finalization need an empty staging slot.
	if v.staged && (action == ComputeEquity || action == FinalizeCycle) {
		action = ""
	}
	closing := v.safety == safetyClosing || v.safety == safetyEmergencyUnwind
	atRest := v.phase == phaseIdle || v.phase == phaseProcessingCapital
	if action != "" || !closing || !atRest || v.staged || v.closingStartedAt == 0 {
		return action
	}
	due := v.closingStartedAt + v.fallbackDelay
	if due >= v.closingStartedAt && uint64(now.Unix()) >= due {
		return FinalizeShutdown
	}
	return ""
}

func (v capitalState) step(held time.Duration, policy WindowPolicy) CapitalAction {
	normal, frozen, idle := v.safety == safetyNormal, v.safety == safetyFrozen, v.phase == phaseIdle
	switch {
	case v.safety == safetyWithdrawOnly && idle && v.pendingWithdrawals > 0:
		return ProcessWithdrawals
	case !normal && v.pendingDeposits > 0:
		return ProcessDeposits
	case !normal && !frozen:
		return ""
	}
	queue := CapitalAction("")
	if v.pendingDeposits > 0 {
		queue = ProcessDeposits
	} else if v.pendingWithdrawals > 0 {
		queue = ProcessWithdrawals
	}
	switch {
	case v.phase == phaseProcessingCapital && !v.priced:
		return ComputeEquity
	case v.phase == phaseProcessingCapital:
		return cmp.Or(queue, FinalizeCycle)
	case !idle:
		return ""
	case normal && v.accepting && (queue != "" || held >= policy.DepositWindow):
		return CloseDeposits
	case normal && v.accepting:
		return ""
	case queue != "" && !v.priced:
		return ComputeEquity
	case queue != "":
		return queue
	case normal && policy.Reopen && !v.priced && held >= policy.TradingWindow:
		return OpenDeposits
	}
	return ""
}

// planWithdrawals returns the users to pay in batches, and the last holder, who needs a final
// withdrawal. A queue that would redeem every share keeps its largest request for that.
func planWithdrawals(
	requests []capitalRequest, totalShares uint64,
) (partial []solana.PublicKey, last *solana.PublicKey) {
	if len(requests) == 1 && requests[0].amount == totalShares {
		return nil, &requests[0].user
	}
	queued := uint64(0)
	for _, request := range requests {
		if request.amount > math.MaxUint64-queued {
			queued = math.MaxUint64
			break
		}
		queued += request.amount
	}
	if len(requests) > 0 && queued >= totalShares {
		requests = slices.Clone(requests)
		slices.SortStableFunc(requests, func(a, b capitalRequest) int {
			return cmp.Compare(b.amount, a.amount)
		})
		requests = requests[1:]
	}
	return usersOf(requests), nil
}

type capitalBuilder struct {
	*derive
	vault    *Vault
	operator solana.PublicKey
}

func newCapitalBuilder(vault *Vault, operator solana.PublicKey) *capitalBuilder {
	return &capitalBuilder{&derive{program: vault.ProgramID}, vault, operator}
}

func (b *capitalBuilder) shares() Asset { return Asset{b.vault.ShareMint, solana.TokenProgramID} }

func (b *capitalBuilder) user(seed string, user solana.PublicKey) solana.PublicKey {
	return b.pda([]byte(seed), b.vault.pda[:], user[:])
}

func (b *capitalBuilder) instruction(
	accounts solana.AccountMetaSlice, data ...byte,
) solana.Instruction {
	return solana.NewInstruction(b.program, accounts, data)
}

func (b *capitalBuilder) actor() *solana.AccountMeta {
	return solana.NewAccountMeta(b.operator, false, true)
}

func (b *capitalBuilder) setAccepting(accepting bool) solana.Instruction {
	flag := byte(0)
	if accepting {
		flag = 1
	}
	return b.instruction(solana.AccountMetaSlice{
		b.actor(),
		writable(b.vault.pda),
		readonly(b.vault.ShareMint),
		readonly(stakeAccount(b.derive, b.vault)),
	}, setAcceptingDeposits, flag)
}

func (b *capitalBuilder) finalizeCycle() solana.Instruction {
	return b.instruction(solana.AccountMetaSlice{b.actor(), writable(b.vault.pda)}, finalizeCycle)
}

func (b *capitalBuilder) equity(opcode byte, prices solana.AccountMetaSlice) solana.Instruction {
	vault := b.vault
	return b.instruction(append(solana.AccountMetaSlice{
		b.actor(),
		writable(vault.pda),
		writable(vault.ShareMint),
		writable(b.token(vault.pda, vault.Main)),
		writable(b.token(vault.pda, vault.Second)),
		writable(stakeAccount(b.derive, vault)),
		readonly(vault.Main.Mint),
		readonly(vault.Second.Mint),
		readonly(vault.Main.TokenProgram),
		readonly(vault.Second.TokenProgram),
		readonly(solana.TokenProgramID),
	}, prices...), opcode)
}

func (b *capitalBuilder) batch() solana.AccountMetaSlice {
	vault := b.vault
	return solana.AccountMetaSlice{
		signer(b.operator),
		writable(vault.pda),
		writable(vault.ShareMint),
		writable(b.token(vault.pda, vault.Main)),
		readonly(vault.Main.Mint),
		readonly(vault.Main.TokenProgram),
		readonly(solana.TokenProgramID),
		readonly(solana.SystemProgramID),
		readonly(solana.SPLAssociatedTokenAccountProgramID),
	}
}

func (b *capitalBuilder) deposits(users []solana.PublicKey) solana.Instruction {
	accounts := append(b.batch(), readonly(stakeAccount(b.derive, b.vault)))
	for _, user := range users {
		escrow, shares := b.user("deposit_escrow", user), b.token(user, b.shares())
		accounts = append(accounts,
			writable(user),
			writable(b.user("deposit_request", user)),
			readonly(escrow),
			writable(b.token(escrow, b.vault.Main)),
			writable(b.token(user, b.vault.Main)),
			writable(shares),
			readonly(shares),
		)
	}
	return b.instruction(accounts, processDeposits)
}

func (b *capitalBuilder) withdrawals(users []solana.PublicKey) solana.Instruction {
	accounts := b.batch()
	for _, user := range users {
		escrow, shares := b.user("withdraw_escrow", user), b.token(user, b.shares())
		accounts = append(accounts,
			writable(user),
			writable(b.user("withdraw_request", user)),
			readonly(escrow),
			writable(b.token(escrow, b.shares())),
			writable(b.token(user, b.vault.Main)),
			writable(shares),
			readonly(shares),
		)
	}
	return b.instruction(accounts, processWithdrawals)
}

// finalWithdrawal pays everything the vault holds to its last shareholder.
func (b *capitalBuilder) finalWithdrawal(user solana.PublicKey) solana.Instruction {
	vault := b.vault
	escrow, shares := b.user("withdraw_escrow", user), b.token(user, b.shares())
	return b.instruction(solana.AccountMetaSlice{
		signer(b.operator),
		writable(vault.pda),
		writable(user),
		writable(b.user("withdraw_request", user)),
		readonly(escrow),
		writable(b.token(escrow, b.shares())),
		writable(vault.ShareMint),
		writable(b.token(vault.pda, vault.Main)),
		writable(b.token(vault.pda, vault.Second)),
		writable(b.token(user, vault.Main)),
		writable(b.token(user, vault.Second)),
		readonly(vault.Main.Mint),
		readonly(vault.Second.Mint),
		readonly(vault.Main.TokenProgram),
		readonly(vault.Second.TokenProgram),
		readonly(solana.TokenProgramID),
		writable(shares),
		readonly(solana.SystemProgramID),
		readonly(solana.SPLAssociatedTokenAccountProgramID),
		readonly(shares),
	}, processFinalWithdrawal)
}

// depositUnits is a compute limit that covers the batch even if it creates every token account.
func (b *capitalBuilder) depositUnits(users []solana.PublicKey) uint32 {
	manager := [][]byte{[]byte("manager_stake"), b.vault.pda[:]}
	steps := b.steps(b.program, manager...) + b.accountSteps(b.pda(manager...), b.shares())
	for _, user := range users {
		steps += b.accountSteps(b.user("deposit_escrow", user), b.vault.Main) * b.mainChecks()
	}
	return b.batchUnits(users, "deposit", steps)
}

func (b *capitalBuilder) withdrawalUnits(users []solana.PublicKey) uint32 {
	steps := uint32(0)
	for _, user := range users {
		steps += b.accountSteps(b.user("withdraw_escrow", user), b.shares())
	}
	return b.batchUnits(users, "withdraw", steps)
}

func (b *capitalBuilder) batchUnits(users []solana.PublicKey, kind string, steps uint32) uint32 {
	steps += b.accountSteps(b.vault.pda, b.vault.Main) * b.mainChecks()
	for _, user := range users {
		for _, seed := range []string{kind + "_request", kind + "_escrow"} {
			steps += b.steps(b.program, []byte(seed), b.vault.pda[:], user[:])
		}
		// Each token account is derived once to check it and once to create it.
		steps += 2 * (b.accountSteps(user, b.vault.Main) + b.accountSteps(user, b.shares()))
	}
	return 40_000 + (13_000+2*25_000)*uint32(len(users)) + 1_800*steps
}

func (b *capitalBuilder) mainChecks() uint32 {
	if b.vault.Main.TokenProgram == solana.Token2022ProgramID {
		return 2
	}
	return 1
}

func (b *capitalBuilder) steps(program solana.PublicKey, seeds ...[]byte) uint32 {
	_, bump, err := solana.FindProgramAddress(seeds, program)
	b.err = errors.Join(b.err, err)
	return uint32(math.MaxUint8 - bump)
}

func (b *capitalBuilder) accountSteps(owner solana.PublicKey, asset Asset) uint32 {
	program := solana.SPLAssociatedTokenAccountProgramID
	return b.steps(program, owner[:], asset.TokenProgram[:], asset.Mint[:])
}
