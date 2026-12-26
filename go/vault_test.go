package acta

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
)

type vaultWire struct {
	ID                 string           `json:"vault_id"`
	Actor              solana.PublicKey `json:"actor"`
	Delegate           solana.PublicKey `json:"delegate_authority"`
	MainMint           solana.PublicKey `json:"main_mint"`
	SecondMint         solana.PublicKey `json:"second_mint"`
	ShareMint          solana.PublicKey `json:"share_mint"`
	MainTokenProgram   solana.PublicKey `json:"main_token_program"`
	SecondTokenProgram solana.PublicKey `json:"second_token_program"`
}

func (w vaultWire) vault(program solana.PublicKey) *Vault {
	return must(NewVault(Vault{
		ID:        [32]byte(must(hex.DecodeString(w.ID))),
		Delegate:  w.Delegate,
		Main:      Asset{w.MainMint, w.MainTokenProgram},
		Second:    Asset{w.SecondMint, w.SecondTokenProgram},
		ShareMint: w.ShareMint,
		ProgramID: program,
	}))
}

type servedCase struct {
	Kind       string           `json:"kind"`
	ProgramID  solana.PublicKey `json:"program_id"`
	Keeper     solana.PublicKey `json:"keeper"`
	MakerOwner solana.PublicKey `json:"maker_owner"`
	Writer     vaultWire        `json:"writer"`
	Holder     json.RawMessage  `json:"holder"`
	Position   struct {
		UnderlyingMint solana.PublicKey `json:"underlying_mint"`
		QuoteMint      solana.PublicKey `json:"quote_mint"`
		QuoteSigner    solana.PublicKey `json:"quote_signer"`
		ExpiryTS       int64            `json:"expiry_ts"`
		IsPut          bool             `json:"is_put"`
		Strike         uint64           `json:"strike"`
		Quantity       uint64           `json:"quantity"`
		Price          int64            `json:"price"`
		ValidUntil     int64            `json:"valid_until"`
		Nonce          uint64           `json:"nonce"`
		OrderID        string           `json:"order_id"`
	} `json:"position"`
	Served struct {
		TxBase64    string `json:"tx_base64"`
		LookupTable struct {
			Key       solana.PublicKey   `json:"key"`
			Addresses []solana.PublicKey `json:"addresses"`
		} `json:"lookup_table"`
	} `json:"served"`
}

func (c servedCase) opening() opening {
	buys := strings.HasSuffix(c.Kind, "buy")
	var holder vaultWire
	_ = json.Unmarshal(c.Holder, &holder)
	own, other, side := c.Writer, holder, int8(-1)
	if buys {
		own, other, side = holder, c.Writer, 1
	}
	kind := Call
	if c.Position.IsPut {
		kind = Put
	}
	var counterparty Counterparty = MakerAccount{c.MakerOwner, c.Position.QuoteSigner}
	if strings.HasPrefix(c.Kind, "vault_to_vault") {
		counterparty = other.vault(c.ProgramID)
	}
	table := c.Served.LookupTable
	return opening{
		trade: VaultTrade{
			UnderlyingMint: c.Position.UnderlyingMint,
			QuoteMint:      c.Position.QuoteMint,
			ExpiryTS:       c.Position.ExpiryTS,
			Terms:          must(NewTerms(Physical, Leg{kind, c.Position.Strike, side})),
			Quantity:       c.Position.Quantity,
			Price:          int64(side) * c.Position.Price,
			ValidUntil:     c.Position.ValidUntil,
			Nonce:          c.Position.Nonce,
		},
		keeper:       c.Keeper,
		operator:     own.Actor,
		vault:        own.vault(c.ProgramID),
		counterparty: counterparty,
		tables:       map[solana.PublicKey][]solana.PublicKey{table.Key: table.Addresses},
	}
}

func servedCases(t *testing.T) (cases []servedCase) {
	kinds := []string{"vault_taker", "vault_to_vault", "vault_taker_buy", "vault_to_vault_buy"}
	for _, name := range []string{"vault_served_tx.json", "vault_served_taker_buy_tx.json"} {
		var all []servedCase
		load(t, name, &all)
		cases = append(cases, all...)
	}
	cases = slices.DeleteFunc(cases, func(c servedCase) bool { return !slices.Contains(kinds, c.Kind) })
	equal(t, "cases", len(cases), 18)
	return cases
}

var testLimits = ComputeLimits{400_000, 1_000}

func check(o opening, txBase64, orderID string, limits ComputeLimits) error {
	tx, err := decodeTransaction(txBase64)
	if err != nil {
		return err
	}
	return o.verify(tx, orderID, limits)
}

func TestServedTransactionsVerify(t *testing.T) {
	for _, c := range servedCases(t) {
		if err := check(c.opening(), c.Served.TxBase64, c.Position.OrderID, testLimits); err != nil {
			t.Fatalf("%s: %v", c.Kind, err)
		}
		for name, change := range map[string]func(*opening){
			"quantity": func(o *opening) { o.trade.Quantity++ },
			"nonce":    func(o *opening) { o.trade.Nonce++ },
			"validity": func(o *opening) { o.trade.ValidUntil-- },
			"keeper":   func(o *opening) { o.keeper = key(9) },
			"operator": func(o *opening) { o.operator = key(9) },
			"vault":    func(o *opening) { o.vault.pda = key(9) },
			"shares":   func(o *opening) { o.vault.ShareMint = key(9) },
			"maker":    func(o *opening) { o.counterparty = MakerAccount{key(9), key(9)} },
			"itself":   func(o *opening) { o.counterparty = o.vault },
			"tables":   func(o *opening) { o.tables = nil },
		} {
			o := c.opening()
			change(&o)
			err := check(o, c.Served.TxBase64, c.Position.OrderID, testLimits)
			if !errors.Is(err, ErrVerification) {
				t.Errorf("%s: a different %s got %v", c.Kind, name, err)
			}
		}
		for _, limits := range []ComputeLimits{{1, 1_000}, {400_000, 1}} {
			if check(c.opening(), c.Served.TxBase64, c.Position.OrderID, limits) == nil {
				t.Errorf("%s: accepted a compute budget above %v", c.Kind, limits)
			}
		}
	}
}

func TestAnyChangedByteIsRefused(t *testing.T) {
	for _, c := range servedCases(t) {
		t.Run(c.Kind, func(t *testing.T) {
			t.Parallel()
			refusesChangedBytes(t, c)
		})
	}
}

func refusesChangedBytes(t *testing.T, c servedCase) {
	raw := must(base64.StdEncoding.DecodeString(c.Served.TxBase64))
	message := must(decodeTransaction(c.Served.TxBase64)).Message
	last := message.AccountKeys[len(message.AccountKeys)-1]
	blockhash := bytes.Index(raw, last[:]) + 32
	free := map[int]bool{}
	mark := func(from, to int) {
		for at := from; at < to; at++ {
			free[at] = true
		}
	}
	mark(1, 1+64*int(raw[0]))
	mark(blockhash, blockhash+32)
	for _, budget := range message.Instructions[:2] {
		at := blockhash + bytes.Index(raw[blockhash:], budget.Data)
		mark(at+1, at+len(budget.Data))
	}
	o := c.opening()
	for at := range raw {
		if free[at] {
			continue
		}
		changed := bytes.Clone(raw)
		changed[at] ^= 1
		tx := base64.StdEncoding.EncodeToString(changed)
		if check(o, tx, c.Position.OrderID, testLimits) == nil {
			t.Errorf("%s: accepted a change at byte %d", c.Kind, at)
		}
	}
}

type lookupTables = map[solana.PublicKey][]solana.PublicKey

// recompile returns the same transaction after a change, compiled with other lookup tables.
func recompile(
	txBase64 string, known, tables lookupTables, change func([]*solana.GenericInstruction),
) string {
	message := must(decodeTransaction(txBase64)).Message
	keys, granted, err := resolveKeys(message, known)
	must(keys, err)
	var changed []*solana.GenericInstruction
	var instructions []solana.Instruction
	for _, compiled := range message.Instructions {
		var accounts solana.AccountMetaSlice
		for _, at := range compiled.Accounts {
			a := granted[keys[at]]
			accounts = append(accounts, solana.NewAccountMeta(keys[at], a.writable, a.signer))
		}
		ix := solana.NewInstruction(keys[compiled.ProgramIDIndex], accounts, compiled.Data)
		changed, instructions = append(changed, ix), append(instructions, ix)
	}
	if change != nil {
		change(changed)
	}
	found := map[solana.PublicKey]solana.PublicKeySlice{}
	for table, addresses := range tables {
		found[table] = addresses
	}
	tx := must(solana.NewTransaction(
		instructions, message.RecentBlockhash,
		solana.TransactionPayer(keys[0]), solana.TransactionAddressTables(found),
	))
	tx.Message.SetVersion(solana.MessageVersionV0)
	tx.Signatures = make([]solana.Signature, tx.Message.Header.NumRequiredSignatures)
	return base64.StdEncoding.EncodeToString(must(tx.MarshalBinary()))
}

func TestOpensHaveTheWireShapeTheVenuePromises(t *testing.T) {
	for _, c := range servedCases(t) {
		known := c.opening().tables
		table, addresses := c.Served.LookupTable.Key, c.Served.LookupTable.Addresses
		verify := func(tables lookupTables) error {
			o := c.opening()
			o.tables = tables
			tx := recompile(c.Served.TxBase64, known, tables, nil)
			return check(o, tx, c.Position.OrderID, testLimits)
		}
		wants := func(name string, tables lookupTables, want string) {
			if err := verify(tables); !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %s: got %v", c.Kind, name, err)
			}
		}
		equal(t, c.Kind, verify(known), nil)
		wants("no table", nil, "does not use a lookup table")
		wants("small table", lookupTables{table: addresses[:1]}, "too large")
		o := c.opening()
		for _, create := range must(o.build()).tokenAccounts {
			for _, fixed := range create.Accounts()[1:3] {
				larger := append(slices.Clone(addresses), fixed.PublicKey)
				wants("fixed account", lookupTables{table: larger}, "loaded from a lookup table")
			}
		}
	}
}

func TestOpensTheRustSDKRefusesForTheirWireShape(t *testing.T) {
	var cases []servedCase
	load(t, "vault_served_tx.json", &cases)
	var rows []struct {
		Case     int    `json:"case"`
		Refusal  string `json:"refusal"`
		TxBase64 string `json:"tx_base64"`
		Tables   []struct {
			Key       solana.PublicKey   `json:"key"`
			Addresses []solana.PublicKey `json:"addresses"`
		} `json:"lookup_tables"`
	}
	load(t, "vault_open_refusals.json", &rows)
	refusals := map[string]string{
		"legacy":                   "not a canonical version 0",
		"no_lookup_table":          "does not use a lookup table",
		"too_large":                "too large",
		"position_in_lookup_table": "loaded from a lookup table",
	}
	checked := 0
	for _, row := range rows {
		c := cases[row.Case]
		if c.Kind == "vault_maker" { // a wallet takes it, not a vault
			continue
		}
		checked++
		o := c.opening()
		o.tables = lookupTables{}
		for _, table := range row.Tables {
			o.tables[table.Key] = table.Addresses
		}
		err := check(o, row.TxBase64, c.Position.OrderID, testLimits)
		if want := refusals[row.Refusal]; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s %s: %v", c.Kind, row.Refusal, err)
		}
	}
	equal(t, "checked", checked, 8)
}

func TestVaultOpenVectors(t *testing.T) {
	type openWire struct {
		OrderID     string          `json:"order_id"`
		Instruction instructionWire `json:"instruction"`
	}
	var vectors []struct {
		Name      string   `json:"name"`
		Terms     Terms    `json:"terms"`
		Price     int64    `json:"price,string"`
		WithMaker openWire `json:"with_maker"`
		WithVault openWire `json:"with_vault"`
	}
	load(t, "vault_open_vectors.json", &vectors)
	equal(t, "vectors", len(vectors), 7)
	underlying := Asset{key(3), solana.Token2022ProgramID}
	quote := Asset{key(4), solana.TokenProgramID}
	vault := func(seed byte, main, second Asset) *Vault {
		return must(NewVault(Vault{
			ID: key(seed), Delegate: key(seed + 1), Main: main, Second: second,
			ShareMint: key(seed + 2), ProgramID: ProgramID,
		}))
	}
	for _, vector := range vectors {
		o := opening{
			trade: VaultTrade{
				UnderlyingMint: underlying.Mint, QuoteMint: quote.Mint, ExpiryTS: 2_000_000_000,
				Terms: vector.Terms, Quantity: 2_000_000, Price: vector.Price,
				ValidUntil: 1_900_000_000, Nonce: 77,
			},
			keeper: key(1), operator: key(21), vault: vault(20, underlying, quote),
		}
		for want, party := range map[*openWire]Counterparty{
			&vector.WithMaker: MakerAccount{key(2), key(2)},
			&vector.WithVault: vault(30, quote, underlying),
		} {
			o.counterparty = party
			built := must(o.build())
			equal(t, vector.Name, hex.EncodeToString(built.orderID[:]), want.OrderID)
			equal(t, vector.Name,
				wireInstructions([]solana.Instruction{built.instruction}, nil),
				[]instructionWire{want.Instruction})
		}
	}
}

type fakeChain map[solana.PublicKey]*Account

func (f fakeChain) Get(_ context.Context, addresses []solana.PublicKey) ([]*Account, error) {
	accounts := make([]*Account, len(addresses))
	for i, address := range addresses {
		accounts[i] = f[address]
	}
	return accounts, nil
}

func layout(length int, discriminator byte, fields map[int][]byte) []byte {
	data := make([]byte, length)
	data[0], data[1] = discriminator, 1
	for at, value := range fields {
		copy(data[at:], value)
	}
	return data
}

func encodeTable(addresses []solana.PublicKey) *Account {
	data := append([]byte{1, 0, 0, 0}, slices.Repeat([]byte{255}, 8)...)
	data = append(data, make([]byte, 44)...)
	for _, address := range addresses {
		data = append(data, address[:]...)
	}
	return &Account{lookupTableProgram, data}
}

func encodeConfig(program, hotKey solana.PublicKey) *Account {
	return &Account{program, layout(296, 6, map[int][]byte{3: {1}, 8: hotKey[:]})}
}

func (o opening) chain() fakeChain {
	program := o.vault.ProgramID
	chain := fakeChain{
		must(pda(program, []byte("global_config"))): encodeConfig(program, o.keeper),
		o.vault.pda: {program, encodeVault(o.vault)},
	}
	switch other := o.counterparty.(type) {
	case *Vault:
		chain[other.pda] = &Account{program, encodeVault(other)}
	case MakerAccount:
		profile := must(Builder{ProgramID: program}.MakerPDA(other.Owner))
		chain[profile] = &Account{program, layout(328, 2, map[int][]byte{
			4: other.Owner[:], 36: other.QuoteSigner[:],
		})}
	}
	for table, addresses := range o.tables {
		chain[table] = encodeTable(addresses)
	}
	return chain
}

func TestTheTraderReadsTheChainAndSignsOnlyItsSlot(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range servedCases(t) {
		if !seen[c.Kind] {
			seen[c.Kind] = true
			t.Run(c.Kind, func(t *testing.T) { signsOnlyItsSlot(t, c) })
		}
	}
	equal(t, "kinds", len(seen), 4)
}

func signsOnlyItsSlot(t *testing.T, c servedCase) {
	o := c.opening()
	signer := must(NewSigner(solana.NewWallet().PrivateKey))
	operator := signer.PublicKey()
	raw := must(base64.StdEncoding.DecodeString(c.Served.TxBase64))
	raw = bytes.ReplaceAll(raw, o.operator[:], operator[:])
	served := ServedTransaction{
		c.Position.OrderID, base64.StdEncoding.EncodeToString(raw), time.Now().Unix() + 60,
	}
	chain, maker := o.chain(), o.counterparty.address()
	trader := VaultTrader{Accounts: chain, Signer: signer, Vault: o.vault.pda, ProgramID: c.ProgramID}
	ctx := context.Background()
	submit := must(trader.Sign(ctx, o.trade, maker, served))
	signed := must(base64.StdEncoding.DecodeString(submit["tx_base64"].(string)))
	signature := solana.SignatureFromBytes(signed[65:129])
	equal(t, "signed", signature.Verify(operator, raw[129:]), true)
	equal(t, "rest", bytes.Equal(signed[:65], raw[:65]) && bytes.Equal(signed[129:], raw[129:]), true)

	for limits, allowed := range map[ComputeLimits]bool{
		{Units: 1_000_000}: true, {UnitPrice: 100_000}: true, {Units: 1}: false, {UnitPrice: 1}: false,
	} {
		limited := trader
		limited.Limits = limits
		if _, err := limited.Sign(ctx, o.trade, maker, served); (err == nil) != allowed {
			t.Errorf("limits %v: %v", limits, err)
		}
	}
	refused := func(name string, served ServedTransaction) {
		if _, err := trader.Sign(ctx, o.trade, maker, served); !errors.Is(err, ErrVerification) {
			t.Errorf("%s: %v", name, err)
		}
	}
	late := served
	late.SignatureDeadlineAt = time.Now().Unix()
	refused("deadline", late)
	config := must(pda(c.ProgramID, []byte("global_config")))
	chain[config] = encodeConfig(c.ProgramID, key(9))
	refused("other keeper", served)
	if owner, isMaker := o.counterparty.(MakerAccount); isMaker {
		profile := must(Builder{ProgramID: c.ProgramID}.MakerPDA(owner.Owner))
		found := chain[profile]
		chain[config] = encodeConfig(c.ProgramID, o.keeper)
		chain[profile] = found.with(4, ^found.Data[4])
		_, err := trader.Sign(ctx, o.trade, maker, served)
		if err == nil || !strings.Contains(err.Error(), "does not match its owner") {
			t.Errorf("another maker's account: %v", err)
		}
		chain[profile] = found
	}
	trader.Accounts = shortReader{}
	if _, err := trader.Sign(ctx, o.trade, maker, served); err == nil {
		t.Error("used a reader that skips accounts")
	}
	trader.Accounts = chain
	delete(chain, config)
	refused("no config", served)
}

type shortReader struct{}

func (shortReader) Get(context.Context, []solana.PublicKey) ([]*Account, error) { return nil, nil }

// recorder returns no accounts and keeps the addresses it was asked for.
type recorder struct{ asked []solana.PublicKey }

func (r *recorder) Get(_ context.Context, addresses []solana.PublicKey) ([]*Account, error) {
	r.asked = append(r.asked, addresses...)
	return make([]*Account, len(addresses)), nil
}

func TestTheActaProgramIsTheDefault(t *testing.T) {
	equal(t, "vault", *must(NewVault(Vault{ID: key(7)})), *must(NewVault(Vault{ID: key(7), ProgramID: ProgramID})))
	c, reader := servedCases(t)[0], &recorder{}
	trader := VaultTrader{Accounts: reader, Signer: must(NewSigner(solana.NewWallet().PrivateKey))}
	served := ServedTransaction{TxBase64: c.Served.TxBase64}
	_, err := trader.Sign(t.Context(), c.opening().trade, key(2), served)
	if !errors.Is(err, ErrVerification) {
		t.Fatal(err)
	}
	equal(t, "config", reader.asked[0], must(pda(ProgramID, []byte("global_config"))))
	equal(t, "maker", reader.asked[3], must(Builder{}.MakerPDA(key(2))))
}

func (a Account) with(at int, value byte) *Account {
	data := bytes.Clone(a.Data)
	data[at] = value
	return &Account{a.Owner, data}
}

func TestAnUnknownAccountLayoutIsRefused(t *testing.T) {
	refused := func(name string, err error) {
		if !errors.Is(err, ErrVerification) {
			t.Errorf("%s: %v", name, err)
		}
	}
	vault := servedCases(t)[0].opening().vault
	vault.Staging = Staging{3, key(9), 5}
	program := vault.ProgramID
	parse := func(account *Account) error {
		_, err := parseVault(vault.pda, account, program)
		return err
	}
	found := Account{program, encodeVault(vault)}
	equal(t, "vault", *must(parseVault(vault.pda, &found, program)), *vault)
	for at, value := range map[int]byte{3: 3, 4: 4, 5: 1, 12: 3} {
		equal(t, fmt.Sprintf("byte %d", at), parse(found.with(at, value)), nil)
	}
	for at, value := range map[int]byte{
		0: 8, 1: 2, 3: 4, 4: 5, 5: 2, 6: 1, 12: 4, 13: 1, 15: 128, 16: 0, 402: 2, 403: 2,
	} {
		refused(fmt.Sprintf("byte %d", at), parse(found.with(at, value)))
	}
	refused("longer", parse(&Account{program, append(bytes.Clone(found.Data), 0)}))
	refused("other owner", parse(&Account{key(9), found.Data}))
	refused("missing", parse(nil))
	vault.Staging = Staging{Generation: 3}
	empty := Account{program, encodeVault(vault)}
	equal(t, "leg of an empty slot", parse(empty.with(5, 2)), nil)

	config := encodeConfig(program, key(9))
	equal(t, "hot key", must(parseHotAuthority(config, program)), key(9))
	for _, at := range []int{0, 1, 3, 4, 7} {
		_, err := parseHotAuthority(config.with(at, 2), program)
		refused(fmt.Sprintf("config byte %d", at), err)
	}
	_, err := parseHotAuthority(encodeConfig(program, solana.PublicKey{}), program)
	refused("no hot key", err)

	table := encodeTable([]solana.PublicKey{key(1), key(2)})
	equal(t, "table", len(must(parseLookupTable(table))), 2)
	equal(t, "empty table", len(must(parseLookupTable(encodeTable(nil)))), 0)
	for name, account := range map[string]*Account{
		"kind": table.with(0, 0), "deactivated": table.with(4, 0), "deactivating": table.with(11, 0),
		"short": {table.Owner, table.Data[:len(table.Data)-1]}, "header": {table.Owner, table.Data[:24]},
		"owner": {key(9), table.Data}, "missing": nil,
	} {
		_, err := parseLookupTable(account)
		refused(name, err)
	}
}

func TestATradeTheVaultCannotMakeIsRefused(t *testing.T) {
	var between servedCase
	for _, c := range servedCases(t) {
		if c.Kind == "vault_to_vault" {
			between = c
			break
		}
	}
	other := func(change func(*Vault)) func(*opening) {
		return func(o *opening) {
			vault := *o.counterparty.(*Vault)
			change(&vault)
			o.counterparty = &vault
		}
	}
	const invalid, pair = "valid before expiry", "same pair"
	for _, test := range []struct {
		want   string
		change func(*opening)
	}{
		{"", func(*opening) {}},
		{"", func(o *opening) { o.trade.ValidUntil = o.trade.ExpiryTS }},
		{invalid, func(o *opening) { o.trade.ValidUntil = o.trade.ExpiryTS + 1 }},
		{invalid, func(o *opening) { o.trade.ValidUntil = 0 }},
		{invalid, func(o *opening) { o.trade.Quantity = 0 }},
		{"mints are not the vault's", func(o *opening) { o.trade.UnderlyingMint = o.trade.QuoteMint }},
		{"mints are not the vault's", func(o *opening) { o.trade.UnderlyingMint = key(9) }},
		{"mints are not the vault's", func(o *opening) { o.trade.QuoteMint = key(9) }},
		{pair, func(o *opening) { o.counterparty = o.vault }},
		{pair, other(func(v *Vault) { v.ProgramID = key(9) })},
		{pair, other(func(v *Vault) { v.Main.TokenProgram = key(9) })},
		{pair, other(func(v *Vault) { v.Second.TokenProgram = key(9) })},
	} {
		o := between.opening()
		test.change(&o)
		if _, err := o.build(); test.want == "" {
			equal(t, "error", err, nil)
		} else if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("want %q, got %v", test.want, err)
		}
	}
}

func TestATamperedOpenIsRefused(t *testing.T) {
	c := servedCases(t)[0]
	table, addresses := c.Served.LookupTable.Key, c.Served.LookupTable.Addresses
	for want, change := range map[string]func(*opening, *solana.Message){
		"unexpected number of instructions": func(_ *opening, m *solana.Message) {
			m.Instructions = append(m.Instructions, m.Instructions[len(m.Instructions)-1])
		},
		"instructions": func(_ *opening, m *solana.Message) { m.Instructions = m.Instructions[:2] },
		"a different number of accounts": func(_ *opening, m *solana.Message) {
			open := &m.Instructions[len(m.Instructions)-1]
			open.Accounts = append(slices.Clone(open.Accounts), open.Accounts[0])
		},
		"names different accounts": func(_ *opening, m *solana.Message) {
			m.Instructions[len(m.Instructions)-1].Accounts[3] = uint16(len(m.AccountKeys) + m.NumLookups())
		},
		"another key pays the fee": func(_ *opening, m *solana.Message) {
			m.AccountKeys[0], m.AccountKeys[1] = m.AccountKeys[1], m.AccountKeys[0]
			for _, ix := range m.Instructions {
				for i, at := range ix.Accounts {
					if at < 2 {
						ix.Accounts[i] = 1 - at
					}
				}
			}
		},
		"names other accounts": func(o *opening, m *solana.Message) {
			o.tables[table] = append(slices.Clone(addresses), key(9))
			lookup := &m.AddressTableLookups[0]
			lookup.ReadonlyIndexes = append(lookup.ReadonlyIndexes, uint8(len(addresses)))
		},
		"an account is named twice": func(o *opening, _ *solana.Message) {
			o.tables[table] = slices.Repeat([]solana.PublicKey{o.keeper}, len(addresses))
		},
		"index is out of range": func(o *opening, _ *solana.Message) { o.tables[table] = nil },
	} {
		o, tx := c.opening(), must(decodeTransaction(c.Served.TxBase64))
		change(&o, &tx.Message)
		err := o.verify(tx, c.Position.OrderID, testLimits)
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), want) {
			t.Errorf("want %q, got %v", want, err)
		}
	}
	err := check(c.opening(), c.Served.TxBase64, strings.Repeat("0", 64), testLimits)
	if err == nil || !strings.Contains(err.Error(), "a different order") {
		t.Errorf("another order id: %v", err)
	}
}

func TestAMessageHeaderMustFitItsTransaction(t *testing.T) {
	raw := must(base64.StdEncoding.DecodeString(servedCases(t)[0].Served.TxBase64))
	header := 1 + 64*int(raw[0]) + 1
	for at, value := range map[int]byte{header + 1: 2, header + 2: 200} {
		changed := bytes.Clone(raw)
		changed[at] = value
		_, err := decodeTransaction(base64.StdEncoding.EncodeToString(changed))
		if !errors.Is(err, ErrVerification) || !strings.Contains(err.Error(), "header") {
			t.Errorf("header byte %d: %v", at-header, err)
		}
	}
}

func TestAVaultFundsItsOptionsLikeTheRustSDK(t *testing.T) {
	var vectors []struct {
		Underlying  solana.PublicKey `json:"underlying_mint"`
		Quote       solana.PublicKey `json:"quote_mint"`
		ExpiryTS    int64            `json:"expiry_ts"`
		IsPut       bool             `json:"is_put"`
		OrderID     string           `json:"order_id"`
		Instruction instructionWire  `json:"instruction"`
	}
	load(t, "vault_fund_vectors.json", &vectors)
	equal(t, "vectors", len(vectors), 4)
	programs := map[solana.PublicKey]solana.PublicKey{
		key(3): solana.Token2022ProgramID, key(4): solana.TokenProgramID,
	}
	vault := must(NewVault(Vault{ID: key(20)})).pda
	b := Builder{FeePayer: key(9)}
	for _, v := range vectors {
		underlying := Asset{v.Underlying, programs[v.Underlying]}
		quote := Asset{v.Quote, programs[v.Quote]}
		kind, paid := CoveredCall, quote
		if v.IsPut {
			kind, paid = CashSecuredPut, underlying
		}
		position := must(b.PositionPDA([32]byte(must(hex.DecodeString(v.OrderID)))))
		market := must(marketPDA(ProgramID, v.Underlying, v.Quote, v.ExpiryTS))
		ref := PositionRef{position, market, kind, underlying, quote}
		create := createTokenAccount(key(9), position, must(tokenAccount(position, paid)), paid)
		want := append(wireInstructions([]solana.Instruction{create}, nil), v.Instruction)
		equal(t, "funding", wireInstructions(b.FundVaultPosition(key(21), vault, ref)), want)
	}
	if _, err := b.FundVaultPosition(key(1), vault, PositionRef{Type: Structure}); err == nil {
		t.Error("funded a cash package")
	}
}

func TestTheOwnerPaysByDefaultAndAmountsArePositive(t *testing.T) {
	b, asset := Builder{}, Asset{key(4), solana.TokenProgramID}
	deposit := must(b.MakerDeposit(key(1), asset, 1))
	equal(t, "payer", deposit[0].Accounts()[0].PublicKey, key(1))
	if _, err := b.MakerDeposit(key(1), asset, 0); err == nil {
		t.Error("deposited nothing")
	}
	if _, err := b.MakerWithdraw(key(1), asset, 0); err == nil {
		t.Error("withdrew nothing")
	}
}

func TestWrappingSOLIsTheDepositWithoutTheDeposit(t *testing.T) {
	var vectors map[string][]instructionWire
	load(t, "maker_ix_vectors.json", &vectors)
	deposit := vectors["maker_deposit_sol"]
	b := Builder{FeePayer: key(2)}
	equal(t, "wrap", wireInstructions(b.WrapSOL(key(1), 1_000_000)),
		[]instructionWire{deposit[0], deposit[2], deposit[3]})
	if _, err := b.WrapSOL(key(1), 0); err == nil {
		t.Error("wrapped nothing")
	}
}
