package acta

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)

const (
	sellToMaker       = 41
	betweenVaults     = 61
	buyFromMaker      = 82
	maxComputeUnits   = 1_400_000
	lookupTableHeader = 56
	maxWireBytes      = 1_232
)

var (
	computeBudgetProgram = solana.MustPublicKeyFromBase58("ComputeBudget111111111111111111111111111111")
	ed25519Program       = solana.MustPublicKeyFromBase58("Ed25519SigVerify111111111111111111111111111")
	lookupTableProgram   = solana.MustPublicKeyFromBase58("AddressLookupTab1e1111111111111111111111111")
	ed25519Header        = []byte{1, 0, 48, 0, 255, 255, 16, 0, 255, 255, 112, 0, 32, 0, 255, 255}
)

// ErrVerification means the served transaction is not the agreed trade. Do not sign it.
var ErrVerification = errors.New("served transaction refused")

func refuse(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrVerification, fmt.Sprintf(format, args...))
}

type Account struct {
	Owner solana.PublicKey
	Data  []byte
}

// Accounts reads accounts from a source you trust, never from the venue. A missing one is nil.
type Accounts interface {
	Get(ctx context.Context, addresses []solana.PublicKey) ([]*Account, error)
}

type rpcAccounts struct{ client *rpc.Client }

// RPCAccounts reads confirmed accounts from your Solana RPC.
func RPCAccounts(client *rpc.Client) Accounts { return rpcAccounts{client} }

func (r rpcAccounts) Get(
	ctx context.Context, addresses []solana.PublicKey,
) ([]*Account, error) {
	result, err := r.client.GetMultipleAccountsWithOpts(ctx, addresses, &rpc.GetMultipleAccountsOpts{
		Encoding: solana.EncodingBase64, Commitment: rpc.CommitmentConfirmed,
	})
	if err != nil {
		return nil, err
	}
	accounts := make([]*Account, len(result.Value))
	for i, found := range result.Value {
		if found != nil {
			accounts[i] = &Account{found.Owner, found.Data.GetBinary()}
		}
	}
	return accounts, nil
}

func readAccounts(
	ctx context.Context, reader Accounts, addresses []solana.PublicKey,
) ([]*Account, error) {
	accounts, err := reader.Get(ctx, addresses)
	if err == nil && len(accounts) != len(addresses) {
		err = errors.New("the account reader returned the wrong number of accounts")
	}
	return accounts, err
}

// Counterparty is a MakerAccount or a *Vault.
type Counterparty interface {
	address() solana.PublicKey
	quoteSigner() solana.PublicKey
}

// MakerAccount is an external maker and the key that signs its quotes.
type MakerAccount struct{ Owner, QuoteSigner solana.PublicKey }

func (m MakerAccount) address() solana.PublicKey     { return m.Owner }
func (m MakerAccount) quoteSigner() solana.PublicKey { return m.QuoteSigner }

// Vault holds the parts of a vault account that a trade depends on.
type Vault struct {
	ID        [32]byte
	Delegate  solana.PublicKey
	Main      Asset
	Second    Asset
	ShareMint solana.PublicKey
	// ProgramID defaults to the Acta program.
	ProgramID solana.PublicKey
	Staging   Staging

	pda solana.PublicKey
}

// Staging is what a vault holds between the two halves of a staged swap. Amount is 0 when empty.
type Staging struct {
	Generation uint64
	Mint       solana.PublicKey
	Amount     uint64
}

// NewVault derives the vault's address from its id.
func NewVault(vault Vault) (*Vault, error) {
	if vault.ProgramID.IsZero() {
		vault.ProgramID = ProgramID
	}
	address, err := pda(vault.ProgramID, []byte("vault"), vault.ID[:])
	vault.pda = address
	return &vault, err
}

func (v *Vault) Address() solana.PublicKey     { return v.pda }
func (v *Vault) address() solana.PublicKey     { return v.pda }
func (v *Vault) quoteSigner() solana.PublicKey { return v.Delegate }

func (v *Vault) asset(mint solana.PublicKey) (Asset, bool) {
	switch mint {
	case v.Main.Mint:
		return v.Main, true
	case v.Second.Mint:
		return v.Second, true
	default:
		return Asset{}, false
	}
}

func parseVault(address solana.PublicKey, account *Account, program solana.PublicKey) (*Vault, error) {
	data, err := programData(account, program, 9, 712)
	if err != nil {
		return nil, err
	}
	flags := binary.LittleEndian.Uint32(data[12:])
	if data[3] > phaseProcessingCapital || data[4] > safetyClosing || flags > 3 {
		return nil, refuse("the vault has an unknown state; update the SDK")
	}
	programs := []solana.PublicKey{solana.TokenProgramID, solana.Token2022ProgramID}
	if data[402] > 1 || data[403] > 1 {
		return nil, refuse("vault has an unknown token program")
	}
	staging, err := parseStaging(data)
	if err != nil {
		return nil, err
	}
	vault, err := NewVault(Vault{
		ID:        [32]byte(data[16:48]),
		Delegate:  keyAt(data, 144),
		Main:      Asset{keyAt(data, 176), programs[data[402]]},
		Second:    Asset{keyAt(data, 208), programs[data[403]]},
		ShareMint: keyAt(data, 240),
		ProgramID: program,
		Staging:   staging,
	})
	if err != nil {
		return nil, err
	}
	if vault.pda != address {
		return nil, refuse("vault account does not match its address")
	}
	return vault, nil
}

func parseStaging(data []byte) (Staging, error) {
	staging := Staging{Generation: u64At(data, 504), Amount: u64At(data, 488)}
	if data[6] != 0 || (staging.Amount != 0 && data[5] > 1) {
		return Staging{}, refuse("the vault has an unknown staging state; update the SDK")
	}
	if staging.Amount != 0 {
		staging.Mint = keyAt(data, 456)
	}
	return staging, nil
}

// VaultTrade is what you agreed: your RFQ's market, terms and quantity, and the quote you accepted.
//
// Price is the quote's signed price with nine decimals: positive when you pay the maker, negative
// when the maker pays you.
type VaultTrade struct {
	UnderlyingMint solana.PublicKey
	QuoteMint      solana.PublicKey
	ExpiryTS       int64
	Terms          Terms
	Quantity       uint64
	Price          int64
	ValidUntil     int64
	Nonce          uint64
}

// ServedTransaction is the data of a SponsoredTxToSign frame.
type ServedTransaction struct {
	OrderID             string `json:"order_id"`
	TxBase64            string `json:"tx_base64"`
	SignatureDeadlineAt int64  `json:"signature_deadline_at"`
}

// ComputeLimits bound the compute budget the venue may choose. A field that is 0 has its default.
type ComputeLimits struct {
	Units     uint32
	UnitPrice uint64
}

func (l ComputeLimits) or(units uint32, unitPrice uint64) ComputeLimits {
	return ComputeLimits{cmp.Or(l.Units, units), cmp.Or(l.UnitPrice, unitPrice)}
}

// VaultTrader verifies and signs the trades one vault takes, as its operator.
//
// The venue builds the transaction and pays for it. The trader rebuilds the open from the trade
// you agreed and from accounts it reads itself, and signs only an exact match.
type VaultTrader struct {
	Accounts Accounts
	Signer   Signer
	Vault    solana.PublicKey
	// Limits defaults to 600000 units at 50000 micro-lamports.
	Limits ComputeLimits
	// ProgramID defaults to the Acta program.
	ProgramID solana.PublicKey
}

// Sign checks a served transaction and returns the data of a SubmitSignedSponsoredTx request.
func (t VaultTrader) Sign(
	ctx context.Context, trade VaultTrade, makerOwner solana.PublicKey, served ServedTransaction,
) (map[string]any, error) {
	if t.ProgramID.IsZero() {
		t.ProgramID = ProgramID
	}
	t.Limits = t.Limits.or(600_000, 50_000)
	tx, err := decodeTransaction(served.TxBase64)
	if err != nil {
		return nil, err
	}
	o, err := t.load(ctx, tx, makerOwner)
	if err != nil {
		return nil, err
	}
	o.trade = trade
	if err := o.verify(tx, served.OrderID, t.Limits); err != nil {
		return nil, err
	}
	if served.SignatureDeadlineAt <= time.Now().Unix() {
		return nil, refuse("the signature deadline has passed")
	}
	signed, err := signTransaction(ctx, tx, t.Signer)
	if err != nil {
		return nil, err
	}
	return map[string]any{"order_id": served.OrderID, "tx_base64": signed}, nil
}

func (t VaultTrader) load(
	ctx context.Context, tx *solana.Transaction, makerOwner solana.PublicKey,
) (*opening, error) {
	config, err := pda(t.ProgramID, []byte("global_config"))
	if err != nil {
		return nil, err
	}
	profile, err := Builder{ProgramID: t.ProgramID}.MakerPDA(makerOwner)
	if err != nil {
		return nil, err
	}
	addresses := []solana.PublicKey{config, t.Vault, makerOwner, profile}
	fixed := len(addresses)
	for _, lookup := range tx.Message.AddressTableLookups {
		addresses = append(addresses, lookup.AccountKey)
	}
	accounts, err := readAccounts(ctx, t.Accounts, addresses)
	if err != nil {
		return nil, err
	}
	o := &opening{operator: t.Signer.PublicKey()}
	if o.keeper, err = parseHotAuthority(accounts[0], t.ProgramID); err != nil {
		return nil, err
	}
	if o.vault, err = parseVault(t.Vault, accounts[1], t.ProgramID); err != nil {
		return nil, err
	}
	if other := accounts[2]; other != nil && other.Owner == t.ProgramID {
		o.counterparty, err = parseVault(makerOwner, other, t.ProgramID)
	} else {
		o.counterparty, err = parseMaker(makerOwner, accounts[3], t.ProgramID)
	}
	if err != nil {
		return nil, err
	}
	o.tables, err = parseLookupTables(addresses[fixed:], accounts[fixed:])
	return o, err
}

// parseHotAuthority returns the key that pays for and co-signs opens.
func parseHotAuthority(account *Account, program solana.PublicKey) (solana.PublicKey, error) {
	data, err := programData(account, program, 6, 296)
	if err != nil {
		return solana.PublicKey{}, err
	}
	key := keyAt(data, 8)
	if data[3] > 1 || !bytes.Equal(data[4:8], make([]byte, 4)) || key.IsZero() {
		return key, refuse("the program config has an unknown state; update the SDK")
	}
	return key, nil
}

func parseLookupTables(
	addresses []solana.PublicKey, accounts []*Account,
) (map[solana.PublicKey][]solana.PublicKey, error) {
	tables := map[solana.PublicKey][]solana.PublicKey{}
	for i, account := range accounts {
		keys, err := parseLookupTable(account)
		if err != nil {
			return nil, err
		}
		tables[addresses[i]] = keys
	}
	return tables, nil
}

func parseMaker(owner solana.PublicKey, account *Account, program solana.PublicKey) (Counterparty, error) {
	data, err := programData(account, program, 2, 328)
	if err != nil {
		return nil, err
	}
	maker := MakerAccount{keyAt(data, 4), keyAt(data, 36)}
	if maker.Owner != owner {
		return nil, refuse("maker account does not match its owner")
	}
	return maker, nil
}

func parseLookupTable(account *Account) ([]solana.PublicKey, error) {
	if account == nil || account.Owner != lookupTableProgram {
		return nil, refuse("a lookup table is missing")
	}
	active := append([]byte{1, 0, 0, 0}, bytes.Repeat([]byte{255}, 8)...)
	data := account.Data
	if len(data) < lookupTableHeader || (len(data)-lookupTableHeader)%32 != 0 ||
		!bytes.HasPrefix(data, active) {
		return nil, refuse("a lookup table is malformed or deactivated")
	}
	keys := []solana.PublicKey{}
	for at := lookupTableHeader; at < len(data); at += 32 {
		keys = append(keys, keyAt(data, at))
	}
	return keys, nil
}

func decodeTransaction(txBase64 string) (*solana.Transaction, error) {
	raw, err := base64.StdEncoding.Strict().DecodeString(txBase64)
	if err != nil {
		return nil, refuse("invalid base64")
	}
	tx, err := solana.TransactionFromBytes(raw)
	if err != nil {
		return nil, refuse("malformed transaction: %v", err)
	}
	canonical, err := tx.MarshalBinary()
	if err != nil || !bytes.Equal(canonical, raw) || tx.Message.GetVersion() != solana.MessageVersionV0 {
		return nil, refuse("not a canonical version 0 transaction")
	}
	header := tx.Message.Header
	signers, keys := int(header.NumRequiredSignatures), len(tx.Message.AccountKeys)
	if len(tx.Signatures) != signers || int(header.NumReadonlySignedAccounts) >= signers ||
		signers+int(header.NumReadonlyUnsignedAccounts) > keys {
		return nil, refuse("invalid message header")
	}
	return tx, nil
}

func signTransaction(
	ctx context.Context, tx *solana.Transaction, signer Signer,
) (string, error) {
	message, err := tx.Message.MarshalBinary()
	if err != nil {
		return "", err
	}
	signature, err := signVerified(ctx, signer, message)
	if err != nil {
		return "", err
	}
	for i := range tx.Signatures {
		if tx.Message.AccountKeys[i] == signer.PublicKey() {
			tx.Signatures[i] = signature
			signed, err := tx.MarshalBinary()
			return base64.StdEncoding.EncodeToString(signed), err
		}
	}
	return "", refuse("the transaction does not need this signer")
}

type access struct{ signer, writable bool }

// opening is everything the expected transaction is rebuilt from.
type opening struct {
	trade        VaultTrade
	keeper       solana.PublicKey
	operator     solana.PublicKey
	vault        *Vault
	counterparty Counterparty
	tables       map[solana.PublicKey][]solana.PublicKey
}

type expectedOpen struct {
	orderID       [32]byte
	tokenAccounts []solana.Instruction
	instruction   solana.Instruction
}

func (o *opening) verify(tx *solana.Transaction, orderID string, limits ComputeLimits) error {
	if err := requireOpenWireShape(tx); err != nil {
		return err
	}
	keys, granted, err := resolveKeys(tx.Message, o.tables)
	if err != nil {
		return err
	}
	open, err := o.build()
	if err != nil {
		return err
	}
	if hex.EncodeToString(open.orderID[:]) != orderID {
		return refuse("the transaction is served for a different order")
	}
	served := tx.Message.Instructions
	if len(served) != len(open.tokenAccounts)+4 {
		return refuse("unexpected number of instructions")
	}
	unitLimit := uint64(min(limits.Units, maxComputeUnits))
	units, err := computeBudget(served[0].Data, 2, 4, 1, unitLimit)
	if err != nil {
		return err
	}
	price, err := computeBudget(served[1].Data, 3, 8, 0, limits.UnitPrice)
	if err != nil {
		return err
	}
	quoted, err := quoteSignature(
		served[len(served)-2].Data, o.counterparty.quoteSigner(), open.orderID,
	)
	if err != nil {
		return err
	}
	expected := append([]solana.Instruction{units, price}, open.tokenAccounts...)
	expected = append(expected, quoted, open.instruction)
	fixed := []solana.PublicKey{o.keeper, o.operator}
	for _, create := range open.tokenAccounts {
		account, position := create.Accounts()[1].PublicKey, create.Accounts()[2].PublicKey
		fixed = append(fixed, account, position)
	}
	for _, instruction := range expected {
		fixed = append(fixed, instruction.ProgramID())
	}
	for _, key := range fixed {
		if !slices.Contains(tx.Message.AccountKeys, key) {
			return refuse("account %s is loaded from a lookup table", key)
		}
	}
	return requireExact(served, keys, granted, o.keeper, expected)
}

func requireOpenWireShape(tx *solana.Transaction) error {
	if tx.Message.NumLookups() == 0 {
		return refuse("the transaction does not use a lookup table")
	}
	raw, err := tx.MarshalBinary()
	if err != nil {
		return err
	}
	if len(raw) > maxWireBytes {
		return refuse("the transaction is too large to land")
	}
	return nil
}

// resolveKeys lists every account the message names, with its signer and writable flags.
func resolveKeys(
	message solana.Message, tables map[solana.PublicKey][]solana.PublicKey,
) ([]solana.PublicKey, map[solana.PublicKey]access, error) {
	header := message.Header
	signers := int(header.NumRequiredSignatures)
	writableSigners := signers - int(header.NumReadonlySignedAccounts)
	writableStatic := len(message.AccountKeys) - int(header.NumReadonlyUnsignedAccounts)
	keys := make([]solana.PublicKey, 0, len(message.AccountKeys))
	granted := map[solana.PublicKey]access{}
	add := func(key solana.PublicKey, a access) {
		keys = append(keys, key)
		granted[key] = a
	}
	for i, key := range message.AccountKeys {
		signer := i < signers
		add(key, access{signer, i < writableSigners || (!signer && i < writableStatic)})
	}
	for _, writable := range []bool{true, false} {
		for _, lookup := range message.AddressTableLookups {
			table, found := tables[lookup.AccountKey]
			if !found {
				return nil, nil, refuse("missing lookup table %s", lookup.AccountKey)
			}
			indexes := lookup.ReadonlyIndexes
			if writable {
				indexes = lookup.WritableIndexes
			}
			for _, index := range indexes {
				if int(index) >= len(table) {
					return nil, nil, refuse("a lookup table index is out of range")
				}
				add(table[index], access{false, writable})
			}
		}
	}
	if len(granted) != len(keys) {
		return nil, nil, refuse("an account is named twice")
	}
	return keys, granted, nil
}

func requireExact(
	served []solana.CompiledInstruction, keys []solana.PublicKey,
	granted map[solana.PublicKey]access, payer solana.PublicKey, expected []solana.Instruction,
) error {
	wanted := map[solana.PublicKey]access{payer: {true, true}}
	for i, want := range expected {
		names := []solana.PublicKey{want.ProgramID()}
		wanted[want.ProgramID()] = wanted[want.ProgramID()]
		for _, meta := range want.Accounts() {
			names = append(names, meta.PublicKey)
			a := wanted[meta.PublicKey]
			wanted[meta.PublicKey] = access{a.signer || meta.IsSigner, a.writable || meta.IsWritable}
		}
		used := append([]uint16{served[i].ProgramIDIndex}, served[i].Accounts...)
		if len(used) != len(names) {
			return refuse("instruction %d has a different number of accounts", i)
		}
		for at, index := range used {
			if int(index) >= len(keys) || keys[index] != names[at] {
				return refuse("instruction %d names different accounts", i)
			}
		}
		data, err := want.Data()
		if err != nil {
			return err
		}
		if !bytes.Equal(served[i].Data, data) {
			return refuse("instruction %d has different data", i)
		}
	}
	if keys[0] != payer {
		return refuse("another key pays the fee")
	}
	if len(granted) != len(wanted) {
		return refuse("the transaction names other accounts")
	}
	for key, want := range wanted {
		if got, found := granted[key]; !found || got != want {
			return refuse("account %s has different permissions", key)
		}
	}
	return nil
}

func computeBudget(data []byte, tag byte, size int, low, high uint64) (solana.Instruction, error) {
	if len(data) != 1+size || data[0] != tag {
		return nil, refuse("the compute budget is malformed")
	}
	padded := append(bytes.Clone(data[1:]), make([]byte, 8-size)...)
	if value := binary.LittleEndian.Uint64(padded); value < low || value > high {
		return nil, refuse("the compute budget is outside your limits")
	}
	return solana.NewInstruction(computeBudgetProgram, nil, data), nil
}

func quoteSignature(
	data []byte, signer solana.PublicKey, orderID [32]byte,
) (solana.Instruction, error) {
	if len(data) == 144 {
		signature := solana.SignatureFromBytes(data[48:112])
		want := bytes.Join([][]byte{ed25519Header, signer[:], signature[:], orderID[:]}, nil)
		if bytes.Equal(data, want) && signature.Verify(signer, orderID[:]) {
			return solana.NewInstruction(ed25519Program, nil, data), nil
		}
	}
	return nil, refuse("the maker's quote signature is missing or invalid")
}

// derive collects the first address derivation error, so builders read top to bottom.
type derive struct {
	program solana.PublicKey
	err     error
}

func (d *derive) pda(seeds ...[]byte) solana.PublicKey {
	return d.keep(pda(d.program, seeds...))
}

func (d *derive) token(owner solana.PublicKey, asset Asset) solana.PublicKey {
	return d.keep(tokenAccount(owner, asset))
}

func (d *derive) keep(key solana.PublicKey, err error) solana.PublicKey {
	d.err = errors.Join(d.err, err)
	return key
}

func (o *opening) build() (*expectedOpen, error) {
	trade, vault, program := o.trade, o.vault, o.vault.ProgramID
	opened, err := trade.Terms.Open(trade.Price)
	if err != nil {
		return nil, err
	}
	if trade.Quantity == 0 || trade.ValidUntil <= 0 || trade.ValidUntil > trade.ExpiryTS {
		return nil, refuse("the trade needs a quantity and a quote valid before expiry")
	}
	underlying, hasUnderlying := vault.asset(trade.UnderlyingMint)
	quote, hasQuote := vault.asset(trade.QuoteMint)
	if !hasUnderlying || !hasQuote || underlying == quote {
		return nil, refuse("the market's mints are not the vault's")
	}
	d := &derive{program: program}
	market := d.keep(marketPDA(program, underlying.Mint, quote.Mint, trade.ExpiryTS))
	orderID := Order{
		ProgramID:  program,
		IsTakerBuy: opened.TakerIsHolder,
		Terms:      opened.Chain,
		Market:     market,
		Quantity:   trade.Quantity,
		GrossPrice: opened.Price,
		ValidUntil: uint64(trade.ValidUntil),
		Maker:      o.counterparty.address(),
		Taker:      vault.pda,
		Nonce:      trade.Nonce,
	}.ID()
	position := d.pda([]byte("position"), orderID[:])
	config := d.pda([]byte("config"), quote.Mint[:])
	kind := opened.Chain.PositionType
	collateral := underlying
	if kind == CashSecuredPut || kind == Structure {
		collateral = quote
	}
	held := []Asset{collateral}
	if kind == Collar {
		held = append(held, quote)
	}

	opcode, middle, suffix, stakes, err := o.sides(d, opened.TakerIsHolder, underlying, quote)
	if err != nil {
		return nil, err
	}
	accounts := solana.AccountMetaSlice{signer(o.keeper), signer(o.operator)}
	accounts = append(accounts, middle...)
	accounts = append(accounts,
		writable(market),
		writable(position),
		writable(d.token(position, collateral)),
		readonly(config),
		writable(d.token(config, quote)),
		readonly(solana.SysVarInstructionsPubkey),
		readonly(underlying.Mint),
		readonly(quote.Mint),
		readonly(underlying.TokenProgram),
		readonly(quote.TokenProgram),
		readonly(solana.SystemProgramID),
		readonly(d.pda([]byte("global_config"))),
	)
	for _, side := range stakes {
		authority := d.pda([]byte("manager_stake"), side.pda[:])
		stake := d.token(authority, Asset{side.ShareMint, solana.TokenProgramID})
		accounts = append(accounts, readonly(side.ShareMint), readonly(stake))
	}
	if kind == Collar {
		accounts = append(accounts, writable(d.token(position, quote)))
	}
	var created []solana.Instruction
	for _, asset := range held {
		created = append(created, createVaultTokenAccount(o.keeper, position, d.token(position, asset), asset))
	}
	data := append([]byte{opcode}, openArgs(trade, opened, orderID)...)
	return &expectedOpen{
		orderID, created, solana.NewInstruction(program, accounts, append(data, suffix...)),
	}, d.err
}

// sides returns the opcode, the accounts of both parties, the trailing data byte if the
// instruction has one, and the vaults whose manager stake the program checks.
func (o *opening) sides(d *derive, buys bool, underlying, quote Asset) (
	opcode byte, middle solana.AccountMetaSlice, suffix []byte, stakes []*Vault, err error,
) {
	vault := o.vault
	balances := func(v *Vault) solana.AccountMetaSlice {
		return solana.AccountMetaSlice{
			writable(v.pda), writable(d.token(v.pda, v.Main)), writable(d.token(v.pda, v.Second)),
		}
	}
	if other, isVault := o.counterparty.(*Vault); isVault {
		otherUnderlying, _ := other.asset(underlying.Mint)
		otherQuote, _ := other.asset(quote.Mint)
		if other.pda == vault.pda || other.ProgramID != vault.ProgramID ||
			otherUnderlying != underlying || otherQuote != quote {
			return 0, nil, nil, nil, refuse("the vaults do not trade the same pair")
		}
		writer, holder, side := vault, other, byte(0)
		if buys {
			writer, holder, side = other, vault, 1
		}
		middle = append(balances(writer), writable(holder.pda), writable(d.token(holder.pda, quote)))
		return betweenVaults, middle, []byte{side}, []*Vault{writer, holder}, nil
	}
	owner := o.counterparty.address()
	custody := d.pda([]byte("maker"), owner[:])
	if buys {
		return buyFromMaker, solana.AccountMetaSlice{
			writable(vault.pda),
			writable(d.token(vault.pda, quote)),
			readonly(custody),
			writable(d.token(custody, underlying)),
			writable(d.token(custody, quote)),
		}, nil, []*Vault{vault}, nil
	}
	middle = append(balances(vault), readonly(custody), writable(d.token(custody, quote)))
	return sellToMaker, middle, []byte{0}, []*Vault{vault}, nil
}

func openArgs(trade VaultTrade, opened Opened, orderID [32]byte) []byte {
	chain := opened.Chain
	hasLegs := chain.PositionType == Structure || chain.PositionType == Collar
	var out []byte
	if !hasLegs {
		out = binary.LittleEndian.AppendUint64([]byte{byte(chain.PositionType)}, chain.Strike)
	}
	for _, value := range []uint64{
		trade.Quantity, opened.Price, uint64(trade.ValidUntil), trade.Nonce,
	} {
		out = binary.LittleEndian.AppendUint64(out, value)
	}
	out = append(out, orderID[:]...)
	if hasLegs {
		out = append(append(out, chain.Legs[:]...), byte(chain.Payer))
	}
	return out
}

func createVaultTokenAccount(
	payer, owner, account solana.PublicKey, asset Asset,
) solana.Instruction {
	return solana.NewInstruction(solana.SPLAssociatedTokenAccountProgramID, solana.AccountMetaSlice{
		signer(payer),
		writable(account),
		readonly(owner),
		readonly(asset.Mint),
		readonly(solana.SystemProgramID),
		readonly(asset.TokenProgram),
	}, []byte{1})
}

func programData(
	account *Account, program solana.PublicKey, discriminator byte, length int,
) ([]byte, error) {
	if account == nil || account.Owner != program {
		return nil, refuse("an account is missing or not owned by the program")
	}
	data := account.Data
	if len(data) != length || data[0] != discriminator || data[1] != 1 {
		return nil, refuse("an account has an unknown layout; update the SDK")
	}
	return data, nil
}

func keyAt(data []byte, at int) solana.PublicKey {
	return solana.PublicKeyFromBytes(data[at : at+32])
}

func u64At(data []byte, at int) uint64 { return binary.LittleEndian.Uint64(data[at:]) }
