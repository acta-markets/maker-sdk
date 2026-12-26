package acta

import (
	"context"
	"crypto/ed25519"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

func encodeVault(vault *Vault) []byte {
	data := make([]byte, 712)
	copy(data, []byte{9, 1})
	copy(data[16:], vault.ID[:])
	copy(data[144:], vault.Delegate[:])
	copy(data[176:], vault.Main.Mint[:])
	copy(data[208:], vault.Second.Mint[:])
	copy(data[240:], vault.ShareMint[:])
	for i, asset := range []Asset{vault.Main, vault.Second} {
		if asset.TokenProgram == solana.Token2022ProgramID {
			data[402+i] = 1
		}
	}
	copy(data[456:], vault.Staging.Mint[:])
	binary.LittleEndian.PutUint64(data[488:], vault.Staging.Amount)
	binary.LittleEndian.PutUint64(data[504:], vault.Staging.Generation)
	return data
}

func capitalVault(mainProgram solana.PublicKey) *Vault {
	return must(NewVault(Vault{
		ID:        [32]byte(slices.Repeat([]byte{20}, 32)),
		Delegate:  key(21),
		Main:      Asset{key(3), mainProgram},
		Second:    Asset{key(4), solana.TokenProgramID},
		ShareMint: key(22),
		ProgramID: ProgramID,
	}))
}

type capitalVectors struct {
	OpenDeposits     instructionWire `json:"open_deposits"`
	CloseDeposits    instructionWire `json:"close_deposits"`
	ProcessEquity    instructionWire `json:"process_equity"`
	FinalizeShutdown instructionWire `json:"finalize_shutdown"`
	FinalWithdrawal  instructionWire `json:"final_withdrawal"`
	FinalizeCycle    instructionWire `json:"finalize_cycle"`
	Batches          []struct {
		MainTokenProgram solana.PublicKey   `json:"main_token_program"`
		Users            []solana.PublicKey `json:"users"`
		Deposits         instructionWire    `json:"deposits"`
		DepositUnits     uint32             `json:"deposit_units"`
		Withdrawals      instructionWire    `json:"withdrawals"`
		WithdrawalUnits  uint32             `json:"withdrawal_units"`
	} `json:"batches"`
	Plans []struct {
		Requests [][2]uint64 `json:"requests"`
		Supply   uint64      `json:"supply"`
		Partial  []int       `json:"partial"`
		Final    *byte       `json:"final"`
	} `json:"withdrawal_plans"`
	Actions  string `json:"actions"`
	Timeline struct {
		DepositWindow int64 `json:"deposit_window_seconds"`
		TradingWindow int64 `json:"trading_window_seconds"`
		Passes        []struct {
			At        int64         `json:"at"`
			Accepting bool          `json:"accepting_deposits"`
			Action    CapitalAction `json:"action"`
		} `json:"passes"`
	} `json:"window_timeline"`
}

func TestEveryCapitalStateTakesTheRustAction(t *testing.T) {
	var vectors capitalVectors
	load(t, "vault_capital_vectors.json", &vectors)
	letters := map[CapitalAction]string{
		"": "-", CloseDeposits: "c", OpenDeposits: "o", ComputeEquity: "e", ProcessWithdrawals: "w",
		ProcessDeposits: "d", FinalizeCycle: "f", FinalizeShutdown: "s",
	}
	const now = 1_000
	var found strings.Builder
	for safety := range byte(5) {
		for phase := range byte(4) {
			for flags := range 128 {
				bit := func(place int) uint32 { return uint32(flags >> (6 - place) & 1) }
				for _, started := range []uint64{0, now - 99, now - 100} {
					state := capitalState{
						phase: phase, safety: safety,
						priced: bit(0) == 1, accepting: bit(1) == 1,
						pendingDeposits: bit(2), pendingWithdrawals: bit(3), staged: bit(4) == 1,
						fallbackDelay: 100, closingStartedAt: started,
					}
					policy := WindowPolicy{bit(5) == 1, 10 * time.Second, 10 * time.Second}
					held := time.Duration(9+bit(6)) * time.Second
					found.WriteString(letters[state.next(held, policy, time.Unix(now, 0))])
				}
			}
		}
	}
	equal(t, "actions", found.String(), vectors.Actions)
}

func TestCapitalInstructionsMatchTheRustSDK(t *testing.T) {
	var vectors capitalVectors
	load(t, "vault_capital_vectors.json", &vectors)
	same := func(name string, got solana.Instruction, want instructionWire) {
		equal(t, name, wireInstructions([]solana.Instruction{got}, nil), []instructionWire{want})
	}
	b := newCapitalBuilder(capitalVault(solana.Token2022ProgramID), key(21))
	prices := solana.AccountMetaSlice{readonly(key(50)), readonly(key(51))}
	same("open", b.setAccepting(true), vectors.OpenDeposits)
	same("close", b.setAccepting(false), vectors.CloseDeposits)
	same("equity", b.equity(processEquity, prices), vectors.ProcessEquity)
	same("shutdown", b.equity(finalizeShutdown, prices), vectors.FinalizeShutdown)
	same("final withdrawal", b.finalWithdrawal(key(41)), vectors.FinalWithdrawal)
	same("finalize", b.finalizeCycle(), vectors.FinalizeCycle)
	equal(t, "batches", len(vectors.Batches), 6)
	for _, batch := range vectors.Batches {
		b := newCapitalBuilder(capitalVault(batch.MainTokenProgram), key(21))
		same("deposits", b.deposits(batch.Users), batch.Deposits)
		same("withdrawals", b.withdrawals(batch.Users), batch.Withdrawals)
		equal(t, "deposit units", b.depositUnits(batch.Users), batch.DepositUnits)
		equal(t, "withdrawal units", b.withdrawalUnits(batch.Users), batch.WithdrawalUnits)
		equal(t, "error", b.err, nil)
	}
	for _, plan := range vectors.Plans {
		var requests []capitalRequest
		for _, request := range plan.Requests {
			requests = append(requests, capitalRequest{key(byte(request[0])), request[1]})
		}
		partial, last := planWithdrawals(requests, plan.Supply)
		var got []int
		for _, user := range partial {
			got = append(got, int(user[0]))
		}
		if !slices.Equal(got, plan.Partial) || (last == nil) != (plan.Final == nil) ||
			(last != nil && last[0] != *plan.Final) {
			t.Fatalf("plan for %v: got %v and %v", plan.Requests, got, last)
		}
	}
}

// fakeRPC answers the RPC calls of one vault and records what is sent. Like a Solana node, it
// refuses invalid parameters.
type fakeRPC struct {
	accounts map[string]*Account
	requests map[byte][]capitalRequest
	statuses []string
	height   int
	sent     []*solana.Transaction
	// replies replace the next answers of a method.
	replies  map[string][]http.HandlerFunc
	searched []bool
}

// checkParams returns why a Solana node refuses these parameters.
func checkParams(method string, params []json.RawMessage) error {
	var config struct {
		Encoding string
		Search   *bool `json:"searchTransactionHistory"`
	}
	positional := map[string]int{
		"getMultipleAccounts": 1, "getProgramAccounts": 1, "getTokenSupply": 1, "sendTransaction": 1,
		"getSignatureStatuses": 1, "getLatestBlockhash": 0, "getBlockHeight": 0,
	}[method]
	if len(params) < positional || len(params) > positional+1 {
		return fmt.Errorf("%s takes %d parameters", method, positional)
	}
	if len(params) > positional {
		if err := json.Unmarshal(params[positional], &config); err != nil {
			return err
		}
		if method == "getSignatureStatuses" && config.Search == nil {
			return errors.New("missing field `searchTransactionHistory`")
		}
	}
	switch method {
	case "getMultipleAccounts":
		var addresses []solana.PublicKey
		if err := json.Unmarshal(params[0], &addresses); err != nil || addresses == nil {
			return fmt.Errorf("invalid addresses: %w", err)
		}
	case "getProgramAccounts", "getTokenSupply":
		return json.Unmarshal(params[0], &solana.PublicKey{})
	case "getSignatureStatuses":
		return json.Unmarshal(params[0], &[]solana.Signature{})
	case "sendTransaction":
		var encoded string
		if err := json.Unmarshal(params[0], &encoded); err != nil || config.Encoding != "base64" {
			return fmt.Errorf("invalid encoding: %w", err)
		}
		tx, err := solana.TransactionFromBase64(encoded)
		if err != nil {
			return err
		}
		return tx.VerifySignatures()
	}
	return nil
}

func rpcRefusal(id json.RawMessage, code int, message string) map[string]any {
	failure := map[string]any{"code": code, "message": message}
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": failure}
}

func encodeAccount(account *Account) map[string]any {
	return map[string]any{
		"owner": account.Owner, "lamports": 1, "executable": false, "rentEpoch": 0,
		"data": []string{base64.StdEncoding.EncodeToString(account.Data), "base64"},
	}
}

func (f *fakeRPC) answer(method string, params []json.RawMessage) any {
	value := func(value any) any {
		return map[string]any{"context": map[string]any{"slot": 1}, "value": value}
	}
	switch method {
	case "getMultipleAccounts":
		var addresses []string
		_ = json.Unmarshal(params[0], &addresses)
		found := make([]any, len(addresses))
		for i, address := range addresses {
			if account := f.accounts[address]; account != nil {
				found[i] = encodeAccount(account)
			}
		}
		return value(found)
	case "getProgramAccounts":
		var options struct {
			Filters []struct {
				DataSize int
				Memcmp   *struct {
					Offset int
					Bytes  solana.Base58
				}
			}
		}
		_ = json.Unmarshal(params[1], &options)
		if filters := options.Filters; filters[0].DataSize != 344 ||
			filters[1].Memcmp.Offset != 0 || filters[2].Memcmp.Offset != 40 {
			panic("these filters do not find a vault's requests")
		}
		kind, vault := options.Filters[1].Memcmp.Bytes[0], options.Filters[2].Memcmp.Bytes
		found := []any{}
		for _, request := range f.requests[kind] {
			data := make([]byte, requestLength)
			copy(data, []byte{kind, 1})
			copy(data[8:], request.user[:])
			copy(data[40:], vault)
			binary.LittleEndian.PutUint64(data[72:], request.amount)
			account := encodeAccount(&Account{ProgramID, data})
			found = append(found, map[string]any{"pubkey": request.user, "account": account})
		}
		return found
	case "getTokenSupply":
		return value(map[string]any{"amount": "100", "decimals": 0, "uiAmountString": "100"})
	case "getLatestBlockhash":
		return value(map[string]any{"blockhash": key(8), "lastValidBlockHeight": 10})
	case "sendTransaction":
		var encoded string
		_ = json.Unmarshal(params[0], &encoded)
		tx := must(solana.TransactionFromBase64(encoded))
		f.sent = append(f.sent, tx)
		return tx.Signatures[0]
	case "getBlockHeight":
		return f.height
	case "getSignatureStatuses":
		var config struct{ SearchTransactionHistory bool }
		if len(params) > 1 {
			_ = json.Unmarshal(params[1], &config)
		}
		f.searched = append(f.searched, config.SearchTransactionHistory)
		status := `{"slot":1,"err":null,"confirmationStatus":"confirmed"}`
		if len(f.statuses) > 0 {
			status, f.statuses = f.statuses[0], f.statuses[1:]
		}
		return value([]json.RawMessage{json.RawMessage(status)})
	}
	panic("unexpected call " + method)
}

func (f *fakeRPC) client(t *testing.T) *rpc.Client {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			ID     json.RawMessage   `json:"id"`
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(must(io.ReadAll(r.Body)), &call)
		w.Header().Set("Content-Type", "application/json")
		if err := checkParams(call.Method, call.Params); err != nil {
			_ = json.NewEncoder(w).Encode(rpcRefusal(call.ID, -32602, "Invalid params: "+err.Error()))
			return
		}
		if replies := f.replies[call.Method]; len(replies) > 0 {
			f.replies[call.Method] = replies[1:]
			replies[0](w, r)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"jsonrpc": "2.0", "id": call.ID, "result": f.answer(call.Method, call.Params),
		})
	}))
	t.Cleanup(server.Close)
	return rpc.New(server.URL)
}

// capitalChain is a vault in some state, with price routes of one Pyth feed for each mint.
func capitalChain(
	t *testing.T, state map[int]byte, requests map[byte][]capitalRequest,
) (*fakeRPC, *Vault) {
	vault := capitalVault(solana.TokenProgramID)
	chain := &fakeRPC{requests: requests, accounts: map[string]*Account{}}
	chain.setState(vault, state)
	encoded := loadSwaps(t)[14].routes()[0].Data
	for i, mint := range []solana.PublicKey{vault.Main.Mint, vault.Second.Mint} {
		route := slices.Clone(encoded)
		copy(route[8:], mint[:])
		copy(route[49:], slices.Repeat([]byte{byte(i + 1)}, 32))
		address := must(priceRouteAddress(ProgramID, mint))
		chain.accounts[address.String()] = &Account{ProgramID, route}
	}
	return chain, vault
}

func (f *fakeRPC) setState(vault *Vault, state map[int]byte) {
	data := encodeVault(vault)
	for at, value := range state {
		data[at] = value
	}
	f.accounts[vault.pda.String()] = &Account{ProgramID, data}
}

func (f *fakeRPC) capital(t *testing.T, vault *Vault, policy WindowPolicy) *VaultCapital {
	return &VaultCapital{
		RPC: f.client(t), Signer: must(NewSigner(must(solana.NewRandomPrivateKey()))),
		Vault: vault.pda, Policy: policy,
	}
}

func TestAStepSendsTheActionTheVaultNeeds(t *testing.T) {
	queued := []capitalRequest{{key(60), 10}, {key(61), 10}, {key(62), 10}, {key(63), 10}}
	holder := []capitalRequest{{key(60), 100}}
	for _, c := range []struct {
		name     string
		state    map[int]byte
		requests map[byte][]capitalRequest
		action   CapitalAction
		opcodes  []byte
	}{
		{"active", map[int]byte{3: 1}, nil, "", nil},
		{"open", map[int]byte{12: 2}, nil, CloseDeposits, []byte{44}},
		{"settled", map[int]byte{3: 3}, nil, ComputeEquity, []byte{37}},
		{"priced", map[int]byte{3: 3, 12: 1}, nil, FinalizeCycle, []byte{40}},
		{
			"deposits", map[int]byte{3: 3, 12: 1, 320: 1},
			map[byte][]capitalRequest{12: append(slices.Clone(queued[:3]), capitalRequest{key(70), 0})},
			ProcessDeposits, []byte{39},
		},
		{
			"withdrawals", map[int]byte{3: 3, 12: 1, 324: 1},
			map[byte][]capitalRequest{13: queued}, ProcessWithdrawals, []byte{38, 38},
		},
		{
			"last holder", map[int]byte{3: 3, 12: 1, 324: 1},
			map[byte][]capitalRequest{13: holder}, ProcessWithdrawals, []byte{60},
		},
		{
			"last holder after deposits", map[int]byte{3: 3, 12: 1, 320: 1, 324: 1},
			map[byte][]capitalRequest{12: queued[:1], 13: holder}, ProcessDeposits, []byte{39},
		},
		{
			"last holder of a closed vault", map[int]byte{4: 3, 320: 1, 324: 1},
			map[byte][]capitalRequest{13: holder}, ProcessWithdrawals, []byte{60},
		},
		{"closing", map[int]byte{4: 4, 432: 1}, nil, FinalizeShutdown, []byte{69}},
	} {
		chain, vault := capitalChain(t, c.state, c.requests)
		capital := chain.capital(t, vault, WindowPolicy{TradingWindow: time.Minute})
		planned, err := capital.Next(t.Context())
		equal(t, c.name+" error", err, nil)
		done, err := capital.Step(t.Context())
		equal(t, c.name+" error", err, nil)
		equal(t, c.name+" plan", planned, c.action)
		equal(t, c.name+" action", done, c.action)
		var opcodes []byte
		for _, tx := range chain.sent {
			last := tx.Message.Instructions[len(tx.Message.Instructions)-1]
			opcodes = append(opcodes, last.Data[0])
		}
		equal(t, c.name+" opcodes", fmt.Sprint(opcodes), fmt.Sprint(c.opcodes))
	}
}

func TestARequestForAnotherVaultIsRefused(t *testing.T) {
	chain, vault := capitalChain(t, map[int]byte{3: 3, 12: 1, 320: 1}, nil)
	request := layout(requestLength, depositRequest, map[int][]byte{8: {1}, 40: {9}, 72: {1}})
	account := map[string]any{"pubkey": key(60), "account": encodeAccount(&Account{ProgramID, request})}
	body := must(json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "result": []any{account}}))
	chain.replies = map[string][]http.HandlerFunc{"getProgramAccounts": {status(http.StatusOK, string(body))}}
	_, err := chain.capital(t, vault, WindowPolicy{}).Step(t.Context())
	if err == nil || !strings.Contains(err.Error(), "a different vault") || len(chain.sent) != 0 {
		t.Errorf("sent %d: %v", len(chain.sent), err)
	}
}

func TestDepositsOpenAndCloseWithTheirOwnFlag(t *testing.T) {
	for accepting, want := range map[byte]string{0: "2c01", 2: "2c00"} {
		chain, vault := capitalChain(t, map[int]byte{12: accepting}, nil)
		must(chain.capital(t, vault, WindowPolicy{Reopen: true}).Step(t.Context()))
		equal(t, "data", hex.EncodeToString(chain.sent[0].Message.Instructions[0].Data), want)
	}
}

func TestCapitalStateIsReadFromItsOwnBytes(t *testing.T) {
	data := encodeVault(capitalVault(solana.TokenProgramID))
	data[3], data[4] = 2, 1
	binary.LittleEndian.PutUint32(data[320:], 0x01020304)
	binary.LittleEndian.PutUint32(data[324:], 0x05060708)
	binary.LittleEndian.PutUint64(data[408:], 0x1112131415161718)
	binary.LittleEndian.PutUint64(data[432:], 0x2122232425262728)
	data[488] = 1
	for flags := range byte(4) {
		data[12] = flags
		equal(t, "state", parseCapitalState(data), capitalState{
			phase: phaseSettling, safety: safetyFrozen, priced: flags%2 == 1, accepting: flags >= 2,
			pendingDeposits: 0x01020304, pendingWithdrawals: 0x05060708,
			fallbackDelay: 0x1112131415161718, closingStartedAt: 0x2122232425262728, staged: true,
		})
	}
}

func TestAPassSendsWhatTheRustSDKSends(t *testing.T) {
	type request struct {
		User   solana.PublicKey `json:"user"`
		Amount uint64           `json:"amount"`
	}
	type sentWire struct {
		ProgramID solana.PublicKey   `json:"program_id"`
		Accounts  []solana.PublicKey `json:"accounts"`
		Data      string             `json:"data"`
	}
	var vectors []struct {
		Name         string       `json:"name"`
		Seed         string       `json:"operator_seed"`
		Vault        string       `json:"vault"`
		Supply       int          `json:"share_supply"`
		Deposits     []request    `json:"deposits"`
		Withdrawals  []request    `json:"withdrawals"`
		Transactions [][]sentWire `json:"transactions"`
	}
	load(t, "vault_capital_passes.json", &vectors)
	equal(t, "vectors", len(vectors), 5)
	for _, v := range vectors {
		equal(t, "supply", v.Supply, 100)
		queues := map[byte][]capitalRequest{}
		for _, each := range v.Deposits {
			queues[depositRequest] = append(queues[depositRequest], capitalRequest{each.User, each.Amount})
		}
		for _, each := range v.Withdrawals {
			queues[withdrawRequest] = append(queues[withdrawRequest], capitalRequest{each.User, each.Amount})
		}
		data := must(hex.DecodeString(v.Vault))
		vault := must(NewVault(Vault{ID: keyAt(data, 16)}))
		chain := &fakeRPC{requests: queues, accounts: map[string]*Account{
			vault.pda.String(): {ProgramID, data},
		}}
		capital := chain.capital(t, vault, WindowPolicy{Reopen: true, TradingWindow: time.Hour})
		seed := ed25519.NewKeyFromSeed(must(hex.DecodeString(v.Seed)))
		capital.Signer = must(NewSigner(solana.PrivateKey(seed)))
		must(capital.Step(t.Context()))
		var sent [][]sentWire
		for _, tx := range chain.sent {
			keys, instructions := tx.Message.AccountKeys, []sentWire{}
			for _, ix := range tx.Message.Instructions {
				accounts := []solana.PublicKey{}
				for _, at := range ix.Accounts {
					accounts = append(accounts, keys[at])
				}
				instructions = append(instructions,
					sentWire{keys[ix.ProgramIDIndex], accounts, hex.EncodeToString(ix.Data)})
			}
			sent = append(sent, instructions)
		}
		equal(t, v.Name, sent, v.Transactions)
	}
}

func TestTheWindowsRestartWhenDepositsOpenOrClose(t *testing.T) {
	var vectors capitalVectors
	load(t, "vault_capital_vectors.json", &vectors)
	timeline := vectors.Timeline
	equal(t, "passes", len(timeline.Passes), 9)
	chain, vault := capitalChain(t, nil, nil)
	capital := chain.capital(t, vault, WindowPolicy{
		Reopen:        true,
		DepositWindow: time.Duration(timeline.DepositWindow) * time.Second,
		TradingWindow: time.Duration(timeline.TradingWindow) * time.Second,
	})
	before := int64(0)
	for _, pass := range timeline.Passes {
		if !capital.since.IsZero() {
			capital.since = capital.since.Add(-time.Duration(pass.At-before) * time.Second)
		}
		before = pass.At
		flags := byte(0)
		if pass.Accepting {
			flags = 2
		}
		chain.setState(vault, map[int]byte{12: flags})
		equal(t, fmt.Sprint("at ", pass.At), must(capital.Next(t.Context())), pass.Action)
	}
}

func TestEquityIsPricedOnTheFirstFreshShard(t *testing.T) {
	var vectors struct {
		Now         int64  `json:"now"`
		MainRoute   string `json:"main_route"`
		SecondRoute string `json:"second_route"`
		Cases       []struct {
			Name   string   `json:"name"`
			Shards []uint16 `json:"shards"`
			Feeds  []struct {
				Pubkey    solana.PublicKey `json:"pubkey"`
				Published int64            `json:"publish_time"`
			} `json:"feeds"`
			Accounts []solana.PublicKey `json:"price_accounts"`
		} `json:"cases"`
	}
	load(t, "vault_price_shards.json", &vectors)
	equal(t, "cases", len(vectors.Cases), 8)
	d := &derive{program: ProgramID}
	for _, c := range vectors.Cases {
		published := map[solana.PublicKey]int64{}
		for _, feed := range c.Feeds {
			published[feed.Pubkey] = feed.Published
		}
		var got []solana.PublicKey
		for _, encoded := range []string{vectors.MainRoute, vectors.SecondRoute} {
			route := must(parsePriceRoute(&Account{ProgramID, must(hex.DecodeString(encoded))}, ProgramID))
			for _, meta := range route.freshest(d, c.Shards, published, time.Unix(vectors.Now, 0)) {
				got = append(got, meta.PublicKey)
			}
		}
		equal(t, c.Name, got, c.Accounts)
	}
}

func TestAStepReadsThePriceShards(t *testing.T) {
	for _, c := range []struct {
		shards    []uint16
		published uint16
		want      uint16
	}{{nil, 0, 0}, {nil, 1, 1}, {nil, 7, 1}, {[]uint16{7, 0}, 7, 7}, {[]uint16{7, 0}, 1, 0}} {
		chain, vault := capitalChain(t, map[int]byte{3: 3}, nil)
		d := &derive{program: ProgramID}
		feed := func(seed byte, shard uint16) solana.PublicKey {
			return d.feed(slices.Repeat([]byte{seed}, 32), shard)
		}
		for seed := range byte(2) {
			data := make([]byte, 134)
			binary.LittleEndian.PutUint64(data[93:], uint64(time.Now().Unix()))
			chain.accounts[feed(seed+1, c.published).String()] = &Account{key(9), data}
		}
		capital := chain.capital(t, vault, WindowPolicy{})
		capital.PriceShards = c.shards
		equal(t, "action", must(capital.Step(t.Context())), ComputeEquity)
		message := chain.sent[0].Message
		accounts := message.Instructions[0].Accounts
		equal(t, "main feed", message.AccountKeys[accounts[12]], feed(1, c.want))
		equal(t, "second feed", message.AccountKeys[accounts[14]], feed(2, c.want))
	}
}

func sendOne(t *testing.T, ctx context.Context, chain *fakeRPC) (solana.Signature, error) {
	operator := must(NewSigner(must(solana.NewRandomPrivateKey())))
	instruction := solana.NewInstruction(key(5), nil, []byte{1})
	return SendTransaction(ctx, chain.client(t), operator, instruction)
}

func noWait(t *testing.T) {
	confirmInterval = 0
	t.Cleanup(func() { confirmInterval = time.Second })
}

func TestSendTransactionReportsWhatHappened(t *testing.T) {
	noWait(t)
	processed := `{"slot":1,"err":null,"confirmationStatus":"processed"}`
	finalized := `{"slot":1,"err":null,"confirmationStatus":"finalized"}`
	failed := `{"slot":1,"err":{"Custom":7},"confirmationStatus":"confirmed"}`
	for _, c := range []struct {
		name     string
		height   int
		statuses []string
		want     error
	}{
		{"confirmed late", 5, []string{"null", processed}, nil},
		{"last valid block", 10, []string{"null"}, nil},
		{"landed before expiry", 11, []string{processed}, nil},
		{"failed", 5, []string{failed}, ErrTransactionFailed},
		{"processed is not the end", 5, []string{processed, failed}, ErrTransactionFailed},
		{"finalized is the end", 5, []string{finalized, failed}, nil},
		{"expired", 11, []string{"null"}, ErrTransactionExpired},
	} {
		chain := &fakeRPC{height: c.height, statuses: c.statuses}
		signature, err := sendOne(t, t.Context(), chain)
		if !errors.Is(err, c.want) {
			t.Fatalf("%s: want %v, got %v", c.name, c.want, err)
		}
		equal(t, c.name+" sent", len(chain.sent), 1)
		equal(t, c.name+" signature", signature, chain.sent[0].Signatures[0])
	}
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

func refuses(code int, message string) http.HandlerFunc {
	body := must(json.Marshal(rpcRefusal(json.RawMessage("1"), code, message)))
	return status(http.StatusOK, string(body))
}

func TestALostAnswerDoesNotEndTheWait(t *testing.T) {
	noWait(t)
	for method, sent := range map[string]int{
		"sendTransaction": 0, "getBlockHeight": 1, "getSignatureStatuses": 1,
	} {
		replies := map[string]http.HandlerFunc{
			"429": status(429, ""), "504": status(504, "gateway"), "html": status(200, "<html>"),
		}
		if method != "sendTransaction" {
			replies["behind"] = refuses(-32005, "Node is behind")
		}
		for name, reply := range replies {
			chain := &fakeRPC{replies: map[string][]http.HandlerFunc{method: {reply}}}
			signature, err := sendOne(t, t.Context(), chain)
			equal(t, method+" "+name, err, nil)
			equal(t, method+" "+name+" sent", len(chain.sent), sent)
			equal(t, method+" "+name+" signature", signature.IsZero(), false)
		}
	}
	chain := &fakeRPC{
		height: 11, statuses: []string{"null"},
		replies: map[string][]http.HandlerFunc{"sendTransaction": {status(504, "")}},
	}
	if _, err := sendOne(t, t.Context(), chain); !errors.Is(err, ErrTransactionExpired) {
		t.Fatal(err)
	}
}

func TestALongOutageReadsTheStatusFromHistory(t *testing.T) {
	noWait(t)
	for height, search := range map[int]bool{5: false, 11: false, 200: true} {
		chain := &fakeRPC{height: height}
		_, err := sendOne(t, t.Context(), chain)
		equal(t, "error", err, nil)
		equal(t, "searched", chain.searched, []bool{search})
	}
}

func TestARefusalOrATimeoutCarriesTheSignature(t *testing.T) {
	chain := &fakeRPC{replies: map[string][]http.HandlerFunc{
		"sendTransaction": {refuses(-32002, "simulation failed")},
	}}
	signature, err := sendOne(t, t.Context(), chain)
	var refused *jsonrpc.RPCError
	if !errors.As(err, &refused) || refused.Code != -32002 || signature.IsZero() {
		t.Fatalf("%v: %v", signature, err)
	}
	equal(t, "statuses read", len(chain.searched), 0)

	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	stalled := func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }
	chain = &fakeRPC{replies: map[string][]http.HandlerFunc{"sendTransaction": {stalled}}}
	signature, err = sendOne(t, ctx, chain)
	if !errors.Is(err, context.DeadlineExceeded) || signature.IsZero() {
		t.Fatalf("%v: %v", signature, err)
	}
}
