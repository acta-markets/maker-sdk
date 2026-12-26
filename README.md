# acta-maker-sdk

Rust SDK for Acta's Solana options RFQ venue. Makers use it to receive RFQs and
send signed quotes. Vault operators use it to quote for a vault, check served
transactions before signing, and run capital operations.

There are three SDKs. All speak venue protocol `1.0.0` and are tested against the same vectors:

| Language | Needs | Install |
|---|---|---|
| Rust, this page | Rust 1.89 or later | `cargo add acta-maker-sdk --features ws-client` |
| [Python](https://github.com/acta-markets/maker-sdk/tree/main/python) | Python 3.11 or later | `pip install acta-maker-sdk` |
| [Go](https://github.com/acta-markets/maker-sdk/tree/main/go) | Go 1.26 or later | `go get github.com/acta-markets/maker-sdk/go` |

Python and Go cover maker quoting, maker deposits and withdrawals, and vault operation: quotes,
trades, swaps, deposits and withdrawals. Only this crate has:

- Reads of positions, markets and balances from chain, and decoders for program events.
- Position settlement (`settle_position_sequence`).
- The owner's side of a vault: create, configure, close (`VaultManager`), and liquidation.
- Buying from a vault with a wallet.
- PT routing for curators (`chain::vault::curator`).
- `QuoteOutcomeTracker` and `VaultFleet`.

## Install

```toml
[dependencies]
acta-maker-sdk = { version = "0.18", features = ["ws-client"] }
```

The default feature set is empty.

| Feature | Enables |
|---|---|
| `ws-client` | `MakerQuoteClient`, `MakerDataClient`, `ManagedWsHandle` and the raw Tokio `WsClient` |
| `http` | Read-only `HttpClient` (`reqwest` 0.13 with `rustls`) |
| `chain` | Instruction builders, derived addresses, checked account decoders, position settlement |
| `chain-rpc` | `ChainClient` over Solana RPC; includes `chain` |
| `vault` | `chain::vault` (`VaultManager`, served-transaction verification, curator routing), `VaultOperatorClient` and checked vault transaction signing; includes `ws-client` and `chain` |
| `decimal` | `rust_decimal` conversions for `Price`, `Strike` and `Quantity` |
| `test-helpers` | `ManagedWsHandle::test_handle` and message injection |

## Before you connect

Maker registration is not self-service. Acta registers the maker owner and its
quote-signing key on chain; until then authentication fails with
`maker_not_registered`.

- The owner holds funds and signs maker transactions such as `MakerDeposit`
  and `DepositFundsToPosition`.
- The quote-signing key authenticates the session and signs quotes. It can be
  the owner key.
- A fill debits its premium from the owner's premium balance, so deposit with
  `MakerDeposit` before quoting.

The [Rust maker guide](https://beta.acta.markets/docs/quickstart/maker-rust-sdk)
covers registration and environment setup.

## Quick start

The examples read a 64-byte Solana keypair JSON file:

```sh
export ACTA_KEYPAIR_PATH=/absolute/path/to/quote-signing-key.json
export ACTA_MAKER_OWNER=<owner base58>
cargo run --locked --features ws-client --example hello_auth
cargo run --locked --features ws-client,http --example managed_quote
```

`ACTA_WS_URL` defaults to `DEVNET_WS`. The quote examples send real signed
quotes at a fixed price of 1_000_000_000, so use a test maker on devnet. They do
not price, hedge or fund.

A managed quote loop connects, authenticates, recovers state, subscribes to RFQs
and quotes in the recovered epoch:

```rust,no_run
use acta_maker_sdk::*;
use acta_maker_sdk::ws::{maker::MakerQuoteClient, managed::*, types::*};
use std::{sync::Arc, time::Duration};
# async fn run(keypair: [u8; 64], owner: String, window: QuoteWindow) -> Result<(), Box<dyn std::error::Error>> {
static NONCES: AtomicNonceGenerator = AtomicNonceGenerator::new();

let signer = Arc::new(BytesSigner::from_keypair(&keypair)?);
let maker_owner = Address32::from_base58(&owner)?;
let config = ManagedWsConfig::new(
    DEVNET_WS,
    HelloData {
        protocol_version: WS_PROTOCOL_VERSION.to_string(),
        on_disconnect: OnDisconnect::CancelQuotes,
        client_name: "my-bot".to_string(),
        client_version: env!("CARGO_PKG_VERSION").to_string(),
    },
    signer.clone(),
    maker_owner,
)
.low_latency()
.with_initial_subscribe(SubscribeData {
    shapes: ShapeSet::ALL,
    request_id: uuid::Uuid::new_v4(),
    channels: vec![WsChannel::Rfqs],
    underlying_mints: MintScope::All {},
    quote_mints: MintScope::All {},
});

let client = MakerQuoteClient::spawn(config)?;
let mut messages = client.subscribe_messages();
let epoch = client.wait_until_ready().await?;

loop {
    let msg = match messages.recv().await {
        Ok(msg) => msg,
        // Missed frames: reconcile (`GetMyQuotes`) and keep reading.
        Err(ManagedReceiveError::Gap { .. }) => continue,
        Err(error) => return Err(error.into()),
    };
    match msg.message() {
        ServerMessage::RfqBroadcast(rfq) => {
            // The taker's package valued from per-leg marks; positive: the taker pays.
            let fair = rfq.terms.value(|leg| if leg.kind == LegKind::Call { 1.0 } else { 0.5 });
            // Round up: the taker never pays less than the model asks.
            let Some(price) = SignedPrice::from_f64(fair + 0.1, Rounding::Ceil) else { continue };
            // Mint decimals come from the token list the session read before `Ready`.
            let binding = match client.bind_rfq(rfq).await {
                Ok(binding) => binding,
                Err(error) => {
                    eprintln!("skip rfq {}: {error}", rfq.rfq_id);
                    continue;
                }
            };
            // Expiry after binding, with headroom over the venue minimum.
            let lifetime = window.min_quote_validity + Duration::from_secs(10);
            let valid_until = QuoteExpiry::after(lifetime).ok_or("clock")?;
            // `QuoteWindow::from(&venue)`: checked at the clock when signing. Errors name a
            // price the program would not open, an expiry past the market, a premium that
            // rounds to zero atoms: skip the RFQ.
            let quote = match binding
                .quote(window, price, valid_until, Nonce::new(NONCES.next_u64()?))
                .sign(maker_owner, signer.as_ref())
            {
                Ok(quote) => quote,
                Err(error) => {
                    eprintln!("skip rfq {}: {error}", rfq.rfq_id);
                    continue;
                }
            };
            if let Err(error) = client.quote_in_epoch(quote, epoch).await {
                eprintln!("quote not sent: {error}");
            }
        }
        ServerMessage::QuoteUpdate(update) => match &update.state {
            QuoteState::Live { is_best, .. } => println!("{:?} best: {is_best}", update.order_id),
            QuoteState::Rejected { reason, .. } => println!("rejected {reason:?}"),
            QuoteState::Filled(fill) => {
                println!("filled on {}, position {}", fill.market_pda, fill.position_pda)
            }
            QuoteState::Cancelled { reason, .. } => println!("cancelled {reason:?}"),
            _ => {}
        },
        ServerMessage::RfqUpdate(update) => println!("rfq {:?}", update.state),
        _ => {}
    }
}
# Ok(())
# }
```

This sketch quotes only in its first epoch. `managed_quote` waits for each new
epoch and applies recovery before it quotes again. A socket write is not an
accepted quote; never replay an old signed quote after a reconnect.

Each quote has one stream of `QuoteUpdate` frames keyed by `order_id`. `live`
arrives when the quote is accepted and again every time its rank changes, so a
repeat is a new rank, not a new quote. Every order ends exactly once, with a
`QuoteUpdate` that is not `live` or `selected`: `filled`, `rejected`, `expired`, `refresh_requested` (quote again with a fresh
order), `released` (selected, but the trade did not happen), `lost` (the RFQ
closed without it) or `cancelled` (`requested` by your own `CancelQuote` or
`CancelAllQuotes`, `replaced` by your newer quote, otherwise by the server on
disconnect or a risk check). The `Reply` to a cancel only accepts it. `rejected`
refuses one submission: ignore it for an order you already hold `live` or
`selected`. Reusing an order id the server knows is `rejected` with
`duplicate_order_id`.

Book states carry `rfq_version`. One change can send several frames at the same
version, and a `GetMyQuotes` snapshot and a push can arrive in either order; for
each RFQ keep the highest version seen and drop only a lower one. Taker
`OrderUpdate`s follow the same rule with `order_version`; `confirmed` and `failed`
end the order.

A filled quote's `QuoteUpdate` means the position opened on chain. Fund its settlement leg with
`DepositFundsToPosition` if the product requires it; `withdraw_position_funds`
takes the deposit back before expiry. Acta's keeper settles an
in-the-money funded position to the owner's ATA; no SDK call is needed.

## Examples

| Example | Features | Purpose |
|---|---|---|
| `hello_auth` | `ws-client` | Authenticate and close |
| `managed_quote` | `ws-client`, `http` | Recover state and send epoch-bound quotes |
| `taker_buy_quote` | `ws-client`, `http`, `chain-rpc` | Write taker buys from Maker PDA custody and keep it funded |
| `quote` | `ws-client`, `http` | Raw `/maker` handshake and one signed quote |
| `package_quote` | `ws-client`, `http` | Price any package from leg marks, check collateral and fee, sign |
| `discovery` | `ws-client` | Read quotes, positions, markets and summary on `/maker/data` |
| `indicative` | `ws-client` | Answer unsigned indicative-price requests |
| `loopback_latency` | `ws-client` | Measure local managed-client latency |
| `vault_operator` | `vault`, `http`, `chain-rpc` | Vault session quoting both sides, running the capital cycle, with checked swap signing |
| `vault_capital` | `chain-rpc`, `vault` | The capital cycle alone (`with_capital_cycle`) |
| `vault_standing_order_quote` | `vault`, `http` | Quote standing-order auctions for a vault until `handout_end` |
| `curator_pt` | `chain-rpc`, `vault`, `http` | Plan a PT route and simulate it; never sends |

Maker examples read `ACTA_KEYPAIR_PATH`, `ACTA_MAKER_OWNER` and `ACTA_WS_URL`.
`taker_buy_quote` also reads `ACTA_OWNER_KEYPAIR_PATH`, `ACTA_CUSTODY_MINT`,
`ACTA_CUSTODY_TOKEN_PROGRAM`, `ACTA_CUSTODY_TARGET` (atoms) and `ACTA_RPC_URL`.
`vault_operator`, `vault_capital` and `vault_standing_order_quote` also read `ACTA_VAULT_PDA`. The
first two read `ACTA_RPC_URL` too (devnet by default).
`curator_pt` reads `RPC_URL`, `JUPITER_API_KEY`, `CURATOR_KEYPAIR`, `VAULT` and
`AMOUNT_ATOMS`, and takes `buy`, `sell` or `redeem` as its argument.

## Quoting packages

An RFQ carries the package the taker gets: `terms {settlement, legs}`, each leg a call or
put with a strike and a signed ratio from the taker's side. Selling a package is its legs
negated: a taker writing a covered call sends `call K −1, physical`. Your quote is one
`SignedPrice` per unit at `PRICE_SCALE`: positive, the taker pays; negative, the taker is
paid. The server compares quotes on that number alone; lower is better for the taker.

- **Shapes.** `Subscribe.shapes` states what you quote: `physical_single` (one physical
  option), `collar` (a physical put below a call with opposite ratios), and `cash`:
  `CashShapes::None {}` or `CashShapes::legs(min_legs, max_legs, max_ratio)`, packages of
  `min_legs..=max_legs` legs, each `|ratio| <= max_ratio`, with
  `1 <= min_legs <= max_legs <= 4` and `1 <= max_ratio <= 4`. `ShapeSet::ALL` takes
  everything, `ShapeSet::PHYSICAL` quotes single options only.
- **Pricing.** `terms.value(|leg| mark)` sums ratio × your mark per leg.
  `terms.maker_collateral(scale)` is what your side locks (quote or underlying atoms);
  `terms.fee(price, scale, rates)` is the protocol fee and premium in atoms, as the
  program charges them.
- **Signing.** `RfqBinding::quote().price(price)…sign(signer)` maps the package and price
  onto holder, writer, premium payer and the order layout (`Terms::open`), and refuses a
  price the program would not open (`QuoteBuildError::Terms`): a single option's sign, a
  payer that cannot gain more than it pays, a collar writer paying the put strike or more.
- **Ladders.** `order_options` is `{type: "ladder", strikes}` for a single physical
  option (requested strike first) or `{type: "exact"}`. `binding.offered_terms()` lists
  the packages; quote one with `.terms(option)`. Other packages are quoted exactly as
  requested.
- **Custody.** Collateral leaves your Maker PDA custody at open: the underlying when you
  write a call or a collar, quote atoms otherwise. Fund it with
  `ChainClient::maker_deposit`; `chain::build_maker_deposit_native_sol_ixs` wraps and
  deposits SOL. A short custody turns into `RfqSkipped` with
  `maker_insufficient_balance`, and no spendable quote balance for an RFQ where you pay the
  premium with `maker_balance_empty { mint }`, so top up on the skip or after every fill
  ([`examples/taker_buy_quote.rs`](https://github.com/acta-markets/maker-sdk/blob/main/examples/taker_buy_quote.rs)).
- **Settlement.** A bought physical option is exercised by the holder's deposit before
  expiry; an unfunded one settles as `not_exercised`. Cash packages settle in cash with no
  deposit; the keeper settles collars. Positions show your legs, the premium you paid
  (negative: received) and your collateral. Trades (`TradeExecuted`, `MyTrades`) show the
  RFQ's package as the taker traded it: the taker's legs and a `price` positive when the
  taker paid, the number you quoted.

## Rules that matter

- **Epochs.** `Ready` means the SDK's recovery reads arrived, not that your
  strategy applied them. `quote_in_epoch`, `replace_in_epoch` and
  `batch_quotes_in_epoch` return `NotReady` once the session moves to a new epoch.
- **Subscribe first.** The first receiver gets a bounded backlog since spawn;
  later receivers start at subscription time.
- **Unknown is not failure.** A timeout, gap, reconnect or `Unknown` order status
  does not prove an order has no exposure. Reconcile with `GetMyQuotes` or
  `GetOrderStatus` and never reuse its order ID. `Expired` status is final: it never traded.
  `Failed` names an `OrderFailure` kind and is final. A standing-order
  auction quote reports `Distributed` pieces until `closed`; it is valid until the deal's
  `handout_end` at the latest.
- **Vault grant change.** The server sends `vault_session_invalidated` and closes with 4007;
  the managed client reconnects with a fresh vault auth, and a revoked operator ends `Closed`.
- **Program ID.** `RfqBinding::from_broadcast(rfq, decimals)` checks the market against
  `ACTA_PROGRAM_ID`. For another deployment use `from_broadcast_for_program` with a
  locally configured ID; never take it from the RFQ.
- **Units.** `Price` and `Strike` use the 1e9 `PRICE_SCALE` per underlying token.
  `Quantity` is underlying atoms. Signed quote expiry is whole Unix seconds;
  `*_unix_ms` fields are milliseconds.
- **Vault operator.** The operator is the vault's primary delegate or its governance key. Only the
  primary delegate quotes. A governance key that is not the delegate becomes `Ready` too, without the
  open RFQs and the vault's quotes. Recovery and closing swaps need the governance key.
- **Vault trades.** A vault sees RFQs on its `vaults` channel. It bids and holds, or writes from its
  collateral leg. The buyer's wallet signs that open (`VaultOpenIntent::Buy`); the vault signs only
  the quote. As a taker, a vault requests packages (`VaultTrade`, `trade_rfq`) and pays from its quote
  leg. Vault routes open single options, cash packages and collars.
- **Vault capital.** `CapitalCycle` prices equity as soon as the vault can. It does not swap: what the
  vault holds in its second mint stays there, and the program refuses the swap back once equity is
  priced. It reads Pyth shards 0 and 1; use `with_price_shards` for others.

## Wire evolution

The protocol stays `1.0.0` while the server only adds to it.

- **Server to client.** Unknown fields are ignored; required fields stay required
  and absent facts are `null`.
- **New frame type.** It arrives as `ServerMessage::Unknown` with its raw `data`.
  The session and your quotes stay up.
- **New enum value or error code inside a known frame.** The frame is unreadable:
  you get `ManagedWsEvent::UnreadableFrame` and a receiver gap, an awaited reply
  fails with `SendAwaitError::UnreadableResponse`, and the session stays up
  without `CancelAllQuotes`. Reconcile as after any gap. Such values ship only
  with a new protocol version.
- **Client to server.** The server rejects unknown fields. Match error codes, not messages.

## Where to start in the API

| Task | Start with |
|---|---|
| Quote, replace, cancel | `MakerQuoteClient`, `RfqBinding`, `QuoteBuilder` |
| Private reads and owner pushes | `MakerDataClient` (`/maker/data`), `all_pages` |
| Track one quote to a result | `ws::maker::QuoteOutcomeTracker` |
| Packages and prices | `Terms`, `Leg`, `SignedPrice`, `ShapeSet` |
| Value, collateral, fee | `Terms::value`, `Terms::maker_collateral`, `Terms::fee` |
| Recover positions from chain | `ChainClient::maker_open_positions`, `maker_snapshot` |
| Fund and confirm | `PositionSnapshot::fund_instructions`, `confirm_signatures` |
| Settle a position yourself | `chain::settle_position_sequence`, `ChainClient::settle_position_sequence` |
| Vault owner actions | `chain::vault::VaultManager` (`set_delegate` names the delegate), `ChainClient::vault_manager` |
| Vault operator session | `VaultOperatorClient`, `verify_and_sign_sponsored_tx`, `verify_and_sign_swap` |
| Exercise a physical option a vault holds | `VaultManager::fund_holder_position` (before expiry) |
| Buy from a vault (wallet side) | `VaultManager::open_position_for_wallet_holder`, `verify_vault_open` with `VaultOpenIntent::Buy` |
| Decode position events | `chain::events::decode_position_event` (event version 2) |
| Vault capital cycle | `VaultOperatorConfig::with_capital_cycle(CapitalCycle::new(chain, windows))`; parts: `chain::vault::next_action`, `ChainClient::pending_capital_requests` |
| PT routing | `chain::vault::curator` |
| Venue limits, tokens, markets, vaults | `HttpClient` |

Read venue limits such as minimum quote validity from `HttpClient::venue` or
`WelcomeData` rather than hardcoding them.

## Latency sample

Release build, loopback peer, `low_latency`, one Apple silicon machine. This is
SDK overhead only; network and server time are extra.

| Leg | p50 | p90 | p99 |
|---|---|---|---|
| `try_send` to peer frame | 20 µs | 27 µs | 60 µs |
| peer send to session parse | 150 µs | 281 µs | 424 µs |
| session task to subscriber recv | 19 µs | 39 µs | 70 µs |

## List paging

List calls collect every page for you. `MakerDataClient::request_all` and the
`HttpClient` catalog methods go through `paging::fetch_all`. For a "load more" view
use `request_page` and keep the returned cursor as an opaque value.

## Documentation

- [Rust maker guide](https://beta.acta.markets/docs/quickstart/maker-rust-sdk)
- [Maker API reference](https://beta.acta.markets/docs/reference/maker-api)
- [WebSocket conventions](https://beta.acta.markets/docs/reference/ws-common)
- [HTTP API](https://beta.acta.markets/docs/reference/http-api)
- [Vault API, SDKs and swaps](https://beta.acta.markets/docs/protocol/vault-integration)
- [API reference on docs.rs](https://docs.rs/acta-maker-sdk)
- [CHANGELOG](https://github.com/acta-markets/maker-sdk/blob/main/CHANGELOG.md): what changed between versions

## License

MIT
