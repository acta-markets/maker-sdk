# Acta SDK for Go

Receive RFQs from the Acta options venue on Solana and answer with signed quotes, for a maker or
a vault.

```sh
go get github.com/acta-markets/maker-sdk/go
```

It needs Go 1.26 or later and speaks venue protocol `1.0.0`. The SDKs for
[Rust](https://github.com/acta-markets/maker-sdk) and
[Python](https://github.com/acta-markets/maker-sdk/tree/main/python) follow the same rules. See
[what only the Rust SDK has](#only-in-the-rust-sdk).

The samples below use the standard library, `github.com/google/uuid` and these packages:

```go
import (
	acta "github.com/acta-markets/maker-sdk/go"
	"github.com/gagliardetto/solana-go"
	"github.com/gagliardetto/solana-go/rpc"
)
```

## Before you connect

**Maker.** Acta registers the maker owner and its quote-signing key on chain. Until then login
fails with `maker_not_registered`.

- The owner holds the funds. Deposit before you quote.
- The quote-signing key logs in and signs quotes. It can be the owner key.

**Vault operator.** The operator is the vault's primary delegate or its governance key. Only the
primary delegate can quote.

This deposits into the maker's balance. The owner signs and pays the network fee. `amount` is in
atoms, the smallest unit of the token:

```go
func deposit(
	ctx context.Context, client *rpc.Client, owner acta.Signer, mint solana.PublicKey, amount uint64,
) (solana.Signature, error) {
	token := acta.Asset{Mint: mint, TokenProgram: solana.TokenProgramID}
	instructions, err := acta.Builder{}.MakerDeposit(owner.PublicKey(), token, amount)
	if err != nil {
		return solana.Signature{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return acta.SendTransaction(ctx, client, owner, instructions...)
}
```

`acta.SignerFromFile` reads a Solana keypair file. For a key in an HSM or a remote service,
implement `acta.Signer`.

## Quote

[`examples/quote`](https://github.com/acta-markets/maker-sdk/blob/main/go/examples/quote/main.go)
is a complete bot. Start on devnet with a test maker, because it sends real quotes:

```sh
ACTA_KEYPAIR=maker.json ACTA_MAKER_OWNER=<pubkey> \
  go run github.com/acta-markets/maker-sdk/go/examples/quote@latest
```

`Connect` starts a session. It logs in, subscribes to RFQs, and reads the open RFQs, your live
quotes and the token list. It reconnects by itself until you cancel its context. Read `Events` in
one place:

| Event | Meaning |
|---|---|
| `Ready` | Logged in, and the reads are done. You can quote in this `Epoch`. |
| `Frame` | A server message, such as `RfqBroadcast` or `QuoteUpdate`. |
| `Gap` | Messages were lost because the reader was slow. Read your quotes and the open RFQs again. If a `Ready` or `Disconnected` was lost, the newest one follows. |
| `Disconnected` | The connection dropped. Wait for the next `Ready`. The venue cancels your quotes, unless you set `KeepQuotesOnDisconnect`. |

- Prices are integers with nine decimals, in quote tokens per underlying token. A positive price
  means the taker pays. A negative price means the maker pays. Use `PriceFromFloat`.
- `Terms.PriceBounds` returns the lowest and the highest price you can sign for a package.
- `Session.BindRfq` checks that the RFQ's market belongs to the Acta program.
- `RfqBinding.OfferedTerms` lists the packages you may quote. Set one in `QuoteParams.Terms`. The
  default is the RFQ's own package.
- Give every quote a new nonce from one `NonceGenerator`.
- `Session.Quote` returns when the quote is sent. The result arrives as `QuoteUpdate` frames.

### What happens to a quote

`QuoteUpdate` frames have your `OrderID` and a `State`. `State.Type` is one of these:

| Type | Meaning |
|---|---|
| `live` | Accepted, or ranked again. |
| `selected` | The taker chose it and has until `SignatureDeadlineAt` to sign. |
| `filled` | Final. The position is open on chain. |
| `distributed` | Fills of a standing order auction. Final when `Closed` is true. |
| `rejected` | This message was refused. An order that was already `live` or `selected` stays so. |
| `refresh_requested` | Final. Send a new quote to stay in the RFQ. |
| `expired`, `released`, `lost`, `cancelled` | Final. |

Every state except `distributed` and `rejected` has an `RfqVersion`. Drop an update only when its
version is lower than the last one you saw for that RFQ.

### RFQs that are already open

These arrive in an `ActiveRfqs` frame, not as `RfqBroadcast`. A row has no market descriptor, and
`BindRfq` needs one. Read them after `Ready` and after `Gap`:

```go
// openRfqs returns the open RFQs, ready to quote with SignQuote.
func openRfqs(ctx context.Context, session *acta.Session) ([]*acta.RfqBinding, error) {
	rows, err := acta.RequestAll[acta.ActiveRfq](ctx, session, "GetActiveRfqs", "rfqs", nil)
	if err != nil {
		return nil, err
	}
	markets, err := acta.RequestAll[acta.MarketDetails](
		ctx, session, "GetMarketDescriptors", "markets", acta.GetMarketDescriptors{},
	)
	if err != nil {
		return nil, err
	}
	found := map[solana.PublicKey]acta.MarketDetails{}
	for _, market := range markets {
		found[market.MarketDescriptor.MarketPDA] = market
	}
	var open []*acta.RfqBinding
	for _, row := range rows {
		market, trades := found[row.MarketPDA]
		if !trades {
			continue
		}
		row.MarketDescriptor = market.MarketDescriptor
		rfq, err := acta.BindRfq(
			row.RfqBroadcast, market.UnderlyingDecimals, market.QuoteDecimals, acta.ProgramID,
		)
		if err != nil {
			log.Println("skipped:", err)
			continue
		}
		open = append(open, rfq)
	}
	return open, nil
}
```

The list has only the markets that trade now, so the code skips RFQs on other markets.

### What you receive

```go
func connect(
	ctx context.Context, signer acta.Signer, owner, usdc solana.PublicKey,
) (*acta.Session, error) {
	return acta.Connect(ctx, acta.Config{
		URL:        acta.DevnetAPI,
		Signer:     signer,
		MakerOwner: owner,
		Shapes: &acta.Shapes{
			PhysicalSingle: true,
			Cash:           acta.CashShapes{Type: "legs", MinLegs: 1, MaxLegs: 2, MaxRatio: 1},
		},
		QuoteMints:    []solana.PublicKey{usdc},
		ClientName:    "my-bot",
		ClientVersion: "1.0.0",
	})
}
```

The default is every package on every mint. `PhysicalShapes` is single physical options only.
Without `Cash` there are no cash packages. `DevnetAPI` and `MainnetAPI` are the venue's addresses.

You can change this later with `Session.Request`: `Subscribe`, `Unsubscribe`, `AddMints`,
`RemoveMints`, `AddChannels` and `RemoveChannels`. The session restores each change that succeeded
after a reconnect. `Unsubscribe`, `AddChannels` and `RemoveChannels` take a `ChannelChange`;
`AddMints` and `RemoveMints` take a `MintChange`.

## Messages

The package has a struct for each message and each request, with the name of the message:

```go
func onFrame(frame acta.Frame) error {
	if frame.Type != "QuoteUpdate" {
		return nil
	}
	var update acta.QuoteUpdate
	if err := frame.Decode(&update); err != nil {
		return err
	}
	if update.State.Type == "filled" {
		log.Println("filled", update.State.PositionPDA, float64(update.State.Price)/acta.PriceScale)
	}
	return nil
}
```

- An object with a `Type` is one struct. The fields that belong to other types are zero.
- `Frame.Data` keeps the raw JSON, for fields and types that this version does not know.
- `Session.Request` sends a request and returns the answer as a `Frame`. It takes one of these
  structs or a map with the wire fields.
- `RequestAll` reads every page of a list from the session, and `GetAll` does it over HTTP.
- Ignore frame types that you do not know. A few, such as `StatsUpdate`, have no struct here.

The [Maker API reference](https://beta.acta.markets/docs/reference/maker-api) describes every field.

## Errors

| Error | Meaning |
|---|---|
| `ErrNotReady` | Nothing was sent. The session is reconnecting, or your epoch is over. |
| `ErrUnknownOutcome` | The message may have worked. Look up the result before you send it again. |
| `*RequestError` | The venue refused the request. Read `Code` and `Action()`. |
| `*SessionError` | Returned by `Session.Err` after `Events` closes. The session will not reconnect. Read `Code`. |
| `ErrQuote` | The RFQ cannot be quoted, or not at this price or time. Skip it. |
| `*HTTPError` | The venue answered an HTTP request with an error. Read `Status` and `Body`. |
| `ErrVerification` | A served transaction is not what you agreed. It was not signed. |

- `RequestError.Action()` says what to do: `ActionRetry`, `ActionReauthenticate`, `ActionRefresh`,
  `ActionReconcile`, `ActionFixRequest` or `ActionStop`. A code the SDK does not know gives
  `ActionStop`.
- `RequestError.Delivery` is `not_forwarded` when a submission will not execute, and
  `not_applicable` for other requests. When it is `unknown`, the error also matches
  `ErrUnknownOutcome`.
- A context error without `ErrUnknownOutcome` means that nothing was sent. A cancelled context of a
  single call does not close the session.
- `Session.Request` keeps a `RequestID` that you set. After `ErrUnknownOutcome` on an `RfqRequest`,
  send the same data with the same id: the venue does not open a second RFQ.
- `BatchQuotes` takes at most 50 quotes. A message over 32 KB is refused before it is sent.
- The session ends when the key is not registered, when another session with the same key takes
  over, or after three `invalid_signature` errors in a row. If your signer fails during login, the
  session tries again.

## Positions and limits

A second session with `Role: acta.MakerData` is for a maker's quotes, positions and limits. It reads
`MmSummary` on every connect, and then sends `PositionUpdated`, `MakerCapsUpdated` and
`TradeExecuted` frames. It cannot quote.

`HTTPClient` reads the venue settings, tokens, markets and vaults without a login:

```go
func showMarkets(ctx context.Context) error {
	client := acta.NewHTTPClient(acta.DevnetAPI, nil)
	markets, err := client.Markets(ctx)
	if err != nil {
		return err
	}
	for _, market := range markets {
		log.Println(market.MarketPDA, time.Unix(market.ExpiryTS, 0))
	}
	return nil
}
```

`Terms` computes the value, collateral and fee of a package as the program does.

## Move funds

Each method of `Builder` returns instructions. `SendTransaction` signs, sends and waits.

| Method | Signer | Purpose |
|---|---|---|
| `MakerDeposit`, `MakerDepositSOL` | maker owner | Add to the maker's balance. |
| `MakerWithdraw` | maker owner | Take from the maker's balance. SOL arrives as wSOL. Close the token account to unwrap it. |
| `UpdateQuoteSigningKey` | maker owner | Change the key that logs in and quotes. |
| `FundPosition` | maker owner | Exercise a physical option you bought. Send it before expiry. |
| `WithdrawPositionFunds` | maker owner | Take that deposit back before expiry. |
| `FundVaultPosition` | vault operator | Exercise a physical option the vault bought, from the vault's balance. Send it before expiry. |
| `WrapSOL` | owner of the SOL | Make wSOL. Put it before `FundPosition` when you deliver SOL, for example for a SOL put. |

For a mint of the Token-2022 program, set `Asset.TokenProgram` to `solana.Token2022ProgramID`.

`SendTransaction` waits until the transaction is confirmed or the context ends, so give the context a
deadline. It returns the signature together with the error:

- `ErrTransactionFailed`: it landed and the program refused it.
- `ErrTransactionExpired`: it did not land and never will.
- Any other error with a signature: it may still land. Look the signature up before you send again.

## Vaults

Connect with `Role: acta.VaultOperator` and `Vault` to log in as the vault's operator. The primary
delegate quotes as a maker does, with the vault as `MakerOwner`. A governance key that is not the
delegate can log in and becomes `Ready` too, but it cannot read the open RFQs and the vault's
quotes, or quote.

### Trade as the taker

Ask for quotes, accept one, and sign the transaction that the venue builds. Never sign that
transaction without a check. `VaultTrader` builds the trade again from what you agreed and from
accounts it reads over your own RPC. It returns `ErrVerification` when one account, permission or
byte is different.

```go
// trade takes the first quote at worstPrice or better. It returns the position, or nil without one.
func trade(
	ctx context.Context, session *acta.Session, trader acta.VaultTrader, market acta.MarketInfo,
	terms acta.Terms, quantity uint64, worstPrice int64,
) (*solana.PublicKey, error) {
	request := acta.RfqRequest{
		RequestID: uuid.NewString(), MarketPDA: market.MarketPDA, Terms: terms, Quantity: quantity,
		TimeoutSeconds: 30,
	}
	if _, err := session.Request(ctx, "RfqRequest", request); err != nil {
		return nil, err
	}
	var rfqID string
	var agreed *acta.QuoteReceived
	for event := range session.Events() {
		if _, ready := event.(acta.Ready); ready {
			continue
		}
		frame, ok := event.(acta.Frame)
		if !ok {
			return nil, errors.New("interrupted: check GetMyActiveRfqs and GetOrderStatus")
		}
		switch frame.Type {
		case "RfqCreated":
			var created acta.RfqCreated
			if err := frame.Decode(&created); err != nil {
				return nil, err
			}
			if created.RequestID == request.RequestID {
				rfqID = created.RfqID
			}
		case "QuoteReceived":
			var quote acta.QuoteReceived
			if err := frame.Decode(&quote); err != nil {
				return nil, err
			}
			if agreed != nil || quote.RfqID != rfqID || quote.Terms != terms || quote.Price > worstPrice {
				continue
			}
			agreed = &quote
			if _, err := session.Request(ctx, "AcceptQuote", acta.AcceptQuote{
				RfqID: quote.RfqID, MakerOwner: quote.MakerOwner, OrderID: quote.OrderID,
			}); err != nil {
				return nil, err
			}
		case "SponsoredTxToSign":
			var served acta.SponsoredTxToSign
			if err := frame.Decode(&served); err != nil {
				return nil, err
			}
			if agreed == nil || served.OrderID != agreed.OrderID {
				continue
			}
			submit, err := trader.Sign(ctx, acta.VaultTrade{
				UnderlyingMint: market.UnderlyingMint,
				QuoteMint:      market.QuoteMint,
				ExpiryTS:       market.ExpiryTS,
				Terms:          terms,
				Quantity:       quantity,
				Price:          agreed.Price,
				ValidUntil:     agreed.ValidUntil,
				Nonce:          agreed.Nonce,
			}, agreed.MakerOwner, served.ServedTransaction)
			if err != nil {
				return nil, err
			}
			if _, err := session.Request(ctx, "SubmitSignedSponsoredTx", submit); err != nil {
				return nil, err
			}
		case "OrderUpdate":
			var order acta.OrderUpdate
			if err := frame.Decode(&order); err != nil {
				return nil, err
			}
			if agreed == nil || order.OrderID != agreed.OrderID {
				continue
			}
			switch order.State.Type {
			case "confirmed":
				return &order.State.PositionPDA, nil
			case "failed":
				return nil, nil
			}
		case "RfqUpdate":
			var update acta.RfqUpdate
			if err := frame.Decode(&update); err != nil {
				return nil, err
			}
			if agreed == nil && update.RfqID == rfqID && update.State.Type == "closed" {
				return nil, nil
			}
		}
	}
	return nil, session.Err()
}
```

- Make the trader once:
  `acta.VaultTrader{Accounts: acta.RPCAccounts(rpc.New(myRPC)), Signer: operator, Vault: vault}`.
- `market` is a row of `HTTPClient.Markets`.
- `terms` is what the vault gets. To buy a put:
  `acta.NewTerms(acta.Physical, acta.Leg{Kind: acta.Put, Strike: strike, Ratio: 1})`. To sell it, the
  ratio is `-1`.
- The price is per underlying token, with nine decimals. It is positive when you pay the maker and
  negative when the maker pays you. Lower is better for you in both cases.
- Read events until `Ready` and keep reading them while you wait. An old `Disconnected` or `Gap` in the
  queue stops the sample after the RFQ is open.
- The venue answers an `RfqRequest` with a `Reply` and also sends `RfqCreated`, in either order. Take
  the `RfqID` from the `RfqCreated` event, as above.
- This function reads the session's events itself. In a bot that also quotes, put these cases in your
  own event loop.

### Swaps

Swap between the vault's main mint and its second mint. The operator pays the network fee. Always
compute `least` from your own price, never from the quote. It is what protects the vault.

```go
// swap swaps the second mint to the main mint, and waits for the result.
func swap(
	ctx context.Context, session *acta.Session, swapper acta.VaultSwapper, amount, least uint64,
) (acta.SwapExecutionState, error) {
	var none acta.SwapExecutionState
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	request := acta.NewSwapRequest(swapper.Vault, acta.SecondToMain, amount, 50)
	answer, err := session.Request(ctx, "SwapQuote", request.Data())
	if err != nil {
		return none, err
	}
	var reply acta.Reply
	if err := answer.Decode(&reply); err != nil {
		return none, err
	}
	quote := reply.Result.SwapQuote
	submit, err := swapper.Sign(ctx, request, quote, acta.MinimumOutput{Amount: least})
	if err != nil {
		return none, err
	}
	if _, err := session.Request(ctx, "SwapSubmit", submit); err != nil {
		return none, err
	}
	for {
		select {
		case <-ctx.Done():
			return none, ctx.Err()
		case <-time.After(2 * time.Second):
		}
		answer, err := session.Request(ctx, "GetSwapStatus", acta.GetSwapStatus{ExecutionID: quote.ExecutionID})
		if err != nil {
			return none, err
		}
		var status acta.SwapStatus
		if err := answer.Decode(&status); err != nil {
			return none, err
		}
		if status.State.Type != "pending" {
			return status.State, nil
		}
	}
}
```

- Make the swapper once, with the same fields as `VaultTrader` and `SecondMint`, the mint your price is
  for. If governance changes the vault's second mint, the SDK refuses the swap.
- Give a `SwapQuote` request a deadline. A route can take longer than the default of five seconds.
- `finalized` means the swap is done. `failed` and `expired` mean it is not. `unknown` proves
  nothing: read the vault's balances first. The result also arrives as a `SwapSettled` frame.
- Some mints need two transactions, with a stop at a third mint. To allow this, set
  `MinimumOutput.Staged` to the third mints and the least of each you accept from the first half. Both
  halves need the mint in this map.
- After the first half settles, send the swap request again. The next quote has `Staging` equal to
  `"unstage"`. It spends the whole staged amount, `AmountIn` of the third mint, whatever amount you
  asked for. Compute `MinimumOutput.Amount` for that amount.
- The modes `acta.Recovery` and `acta.Closing` need the vault's governance key.

### Deposits and withdrawals

Depositors queue requests on chain and the operator processes them. `VaultCapital` reads the vault
and does the next thing it needs: open or close deposits, price the equity, pay the queues, finish
the cycle. The operator signs and pays the network fees.

```go
func runCapital(
	ctx context.Context, capital *acta.VaultCapital, swapBack func(context.Context) error,
) {
	pass := func() (acta.CapitalAction, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		action, err := capital.Next(ctx)
		if err != nil || action == "" {
			return "", err
		}
		if action == acta.ComputeEquity {
			if err := swapBack(ctx); err != nil {
				return "", err
			}
		}
		return capital.Step(ctx)
	}
	for ctx.Err() == nil {
		pause := 10 * time.Second
		done, err := pass()
		if err != nil {
			log.Println("capital pass failed:", err)
		} else if done != "" {
			pause = time.Second
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}
```

- `swapBack` is your code. It swaps all of the second mint back to the main mint and waits until the
  swap is `finalized`. It returns an error if the swap fails, so the pass starts again. The program
  refuses this swap after the equity is priced, and the vault would start its next cycle with the
  wrong mint.
- Call `Step` only after `Next` returned an action.
- Make one `VaultCapital` and keep it, because it measures the windows. This policy takes deposits for
  an hour, trades for six days, and opens deposits again:
  `acta.WindowPolicy{DepositWindow: time.Hour, TradingWindow: 144 * time.Hour, Reopen: true}`. A vault
  does not trade while deposits are open.
- `VaultCapital` and `VaultSwapper` read prices from Pyth shards 0 and 1. Set `PriceShards` for
  others.

## Only in the Rust SDK

- Read positions, markets and balances from chain, and decode program events.
- Settle a position yourself.
- Create, configure and close a vault, and liquidate positions for it.
- Buy from a vault with a wallet.
- Route swaps through PT markets.
- Track one quote to its result.
- Follow the list of vaults that name your key as delegate.

## Documentation

- [Maker API reference](https://beta.acta.markets/docs/reference/maker-api)
- [WebSocket conventions](https://beta.acta.markets/docs/reference/ws-common)
- [HTTP API](https://beta.acta.markets/docs/reference/http-api)
- [Vault API and swaps](https://beta.acta.markets/docs/protocol/vault-integration)
- [Changelog](https://github.com/acta-markets/maker-sdk/blob/main/CHANGELOG.md)

## License

MIT
