# acta-maker-sdk for Python

Receive RFQs from the Acta options venue on Solana and answer with signed quotes, for a maker or
a vault. The SDK uses asyncio and has types.

```sh
pip install acta-maker-sdk
```

It needs Python 3.11 or later and speaks venue protocol `1.0.0`. The SDKs for
[Rust](https://github.com/acta-markets/maker-sdk) and
[Go](https://github.com/acta-markets/maker-sdk/tree/main/go) follow the same rules. See
[what only the Rust SDK has](#only-in-the-rust-sdk).

## Before you connect

**Maker.** Acta registers the maker owner and its quote-signing key on chain. Until then login
fails with `maker_not_registered`.

- The owner holds the funds. Deposit before you quote.
- The quote-signing key logs in and signs quotes. It can be the owner key.

**Vault operator.** The operator is the vault's primary delegate or its governance key. Only the
primary delegate can quote.

This deposits into the maker's balance. The owner signs and pays the network fee. `amount` is in
atoms, the smallest unit of the token:

```python
from solders.pubkey import Pubkey

from acta_maker_sdk import KeypairSigner, Rpc, chain


async def deposit(rpc: Rpc, owner: KeypairSigner, mint: Pubkey, amount: int) -> str:
    return await rpc.send(chain.maker_deposit(owner.pubkey, mint, amount), owner)
```

`KeypairSigner.from_file` reads a Solana keypair file. For a key in an HSM or a remote service,
write a class with `pubkey` and `sign`, as in `Signer`. `sign` can be async.

## Quote

[`examples/quote.py`](https://github.com/acta-markets/maker-sdk/blob/main/python/examples/quote.py)
is a complete bot. It is not in the package: download the file. Start on devnet with a test maker,
because it sends real quotes:

```sh
ACTA_KEYPAIR=maker.json ACTA_MAKER_OWNER=<pubkey> python quote.py
```

`Session.maker` logs in, subscribes to RFQs, and reads the open RFQs, your live quotes and the
token list. It reconnects by itself. Read `events()` in one place:

| Event | Meaning |
|---|---|
| `Ready(epoch)` | Logged in, and the reads are done. You can quote in this epoch. |
| `Frame(type, data)` | A server message, such as `RfqBroadcast` or `QuoteUpdate`. |
| `Gap()` | Messages were lost because the reader was slow. Read your quotes and the open RFQs again. If a `Ready` or `Disconnected` was lost, the newest one follows. |
| `Disconnected(reason)` | The connection dropped. Wait for the next `Ready`. The venue cancels your quotes, unless you set `keep_quotes_on_disconnect=True`. |

- Prices are integers with nine decimals, in quote tokens per underlying token. A positive price
  means the taker pays. A negative price means the maker pays. Use `price_from_float`. It takes a
  `Decimal` too, which is exact.
- `rfq.terms.price_bounds()` returns the lowest and the highest price you can sign for a package.
- `session.bind_rfq` checks that the RFQ's market belongs to the Acta program.
- `rfq.offered_terms` lists the packages you may quote. Pass one as `terms` to `sign_quote`. The
  default is the RFQ's own package.
- Give every quote a new nonce from one `NonceGenerator`.
- `session.quote` returns when the quote is sent. The result arrives as `QuoteUpdate` frames.

### What happens to a quote

`QuoteUpdate` frames have your `order_id` and a `state`. The state's `type` is one of these:

| Type | Meaning |
|---|---|
| `live` | Accepted, or ranked again. |
| `selected` | The taker chose it and has until `signature_deadline_at` to sign. |
| `filled` | Final. The position is open on chain. |
| `distributed` | Fills of a standing order auction. Final when `closed` is true. |
| `rejected` | This message was refused. An order that was already `live` or `selected` stays so. |
| `refresh_requested` | Final. Send a new quote to stay in the RFQ. |
| `expired`, `released`, `lost`, `cancelled` | Final. |

Every state except `distributed` and `rejected` has an `rfq_version`. Drop an update only when its
version is lower than the last one you saw for that RFQ.

### RFQs that are already open

These arrive in an `ActiveRfqs` frame, not as `RfqBroadcast`. A row has no `market_descriptor`, and
`bind_rfq` needs one. Read them after `Ready` and after `Gap`:

```python
from typing import Any

from acta_maker_sdk import Session


async def open_rfqs(session: Session) -> list[dict[str, Any]]:
    """The open RFQs, ready for `session.bind_rfq`."""
    rows = await session.request_all("GetActiveRfqs", "rfqs")
    every = {"market_pda": {"type": "all"}}
    markets = await session.request_all("GetMarketDescriptors", "markets", every)
    found = {row["market_descriptor"]["market_pda"]: row["market_descriptor"] for row in markets}
    return [
        {**row, "market_descriptor": found[row["market_pda"]]}
        for row in rows
        if row["market_pda"] in found
    ]
```

The list has only the markets that trade now, so the code skips RFQs on other markets.

### What you receive

```python
from solders.pubkey import Pubkey

from acta_maker_sdk import CashShapes, KeypairSigner, Session, Shapes


def connect(url: str, signer: KeypairSigner, owner: Pubkey, usdc: Pubkey) -> Session:
    return Session.maker(
        url,
        signer,
        owner,
        shapes=Shapes(
            physical_single=True, collar=False, cash=CashShapes(min_legs=1, max_legs=2, max_ratio=1)
        ),
        quote_mints=[usdc],
        client_name="my-bot",
        client_version="1.0.0",
    )
```

The default is every package on every mint. `PHYSICAL_SHAPES` is single physical options only.
`cash=None` means no cash packages. `DEVNET_API` and `MAINNET_API` are the venue's addresses.

You can change this later with `session.request`: `Subscribe`, `Unsubscribe`, `AddMints`,
`RemoveMints`, `AddChannels` and `RemoveChannels`. The session restores each change that succeeded
after a reconnect. `Unsubscribe`, `AddChannels` and `RemoveChannels` take a `ChannelChange`;
`AddMints` and `RemoveMints` take a `MintChange`.

## Messages

`acta_maker_sdk.messages` has a type for each message and each request, with the name of the
message:

```python
from acta_maker_sdk import Frame
from acta_maker_sdk.messages import QuoteUpdate


def on_frame(frame: Frame) -> None:
    if frame.type == "QuoteUpdate":
        update: QuoteUpdate = frame.data
        if update["state"]["type"] == "filled":
            print("filled", update["state"]["position_pda"], int(update["state"]["price"]) / 1e9)
```

- These are plain dicts. The SDK does not convert or check them, and keeps fields it does not know.
- Amounts, prices, strikes and nonces are decimal strings. Call `int()` before you compare or add.
- `session.request(type, data)` sends a request and returns the answer as a `Frame`.
- `session.request_all(type, key, data)` reads every page of a list.
- Ignore frame types that you do not know. A few, such as `StatsUpdate`, have no type here.

The [Maker API reference](https://beta.acta.markets/docs/reference/maker-api) describes every field.

## Errors

| Error | Meaning |
|---|---|
| `NotReady` | Nothing was sent. The session is reconnecting, or your epoch is over. |
| `UnknownOutcome` | The message may have worked. Look up the result before you send it again. |
| `RequestError` | The venue refused the request. Read `code` and `action`. |
| `SessionError` | Raised by `events()`. The session ended and will not reconnect. Read `code`. |
| `QuoteError` | The RFQ cannot be quoted, or not at this price or time. Skip it. |
| `SigningError` | Your signer failed. During login the session tries again. |
| `HttpError` | An HTTP request failed. `status` is None when the venue did not answer. |
| `VerificationError` | A served transaction is not what you agreed. It was not signed. |
| `ValueError` | Refused before sending: wrong settings, more than 50 quotes in a batch, a message over 32 KB, or a `request_id` that still waits for an answer. |

- `RequestError.action` says what to do: `retry`, `reauthenticate`, `refresh`, `reconcile`,
  `fix_request` or `stop`. A code the SDK does not know gives `stop`.
- `RequestError.delivery` is `not_forwarded` when a submission will not execute, and
  `not_applicable` for other requests. When it is `unknown`, the SDK raises `UnknownOutcome` and
  puts the `RequestError` in `__cause__`.
- `request` keeps a `request_id` that you put in the data. After `UnknownOutcome` on an `RfqRequest`,
  send the same data with the same id: the venue does not open a second RFQ.
- The session ends when the key is not registered, when another session with the same key takes
  over, or after three `invalid_signature` errors in a row.

## Positions and limits

`Session.maker_data` is a second connection for a maker's quotes, positions and limits. It reads
`MmSummary` on every connect, and then sends `PositionUpdated`, `MakerCapsUpdated` and
`TradeExecuted` frames. It cannot quote.

`HttpClient` reads the venue settings, tokens, markets and vaults without a login:

```python
from acta_maker_sdk import DEVNET_API, HttpClient


async def show_markets() -> None:
    async with HttpClient(DEVNET_API) as http:
        tokens = await http.tokens()
        for market in await http.markets():
            print(tokens[market["underlying_mint"]]["symbol"], market["expiry_ts"])
```

`Terms` computes the value, collateral and fee of a package as the program does.

## Move funds

Each function in `chain` returns instructions. `Rpc.send` signs, sends and waits. Make one
`Rpc(url)` and share it. `async with Rpc(url) as rpc:` closes its connections at the end.

| Function | Signer | Purpose |
|---|---|---|
| `maker_deposit`, `maker_deposit_sol` | maker owner | Add to the maker's balance. |
| `maker_withdraw` | maker owner | Take from the maker's balance. SOL arrives as wSOL. Close the token account to unwrap it. |
| `update_quote_signing_key` | maker owner | Change the key that logs in and quotes. |
| `fund_position` | maker owner | Exercise a physical option you bought. Send it before expiry. |
| `withdraw_position_funds` | maker owner | Take that deposit back before expiry. |
| `fund_vault_position` | vault operator | Exercise a physical option the vault bought, from the vault's balance. Send it before expiry. |
| `wrap_sol` | owner of the SOL | Make wSOL. Put it before `fund_position` when you deliver SOL, for example for a SOL put. |

For a mint of the Token-2022 program, pass `chain.TOKEN_2022_PROGRAM` as its token program.

`Rpc.send` returns the signature, or raises one of these. Each has a `signature`:

| Error | Meaning |
|---|---|
| `TransactionFailed` | It landed and the program refused it. `error` says why. |
| `TransactionExpired` | It did not land and never will. |
| `TransactionPending` | The timeout passed first, 120 seconds by default. It may still land. Look the signature up before you send again. |
| `RpcError` | The node refused the call. Read `code`, `message` and `data`. With a `signature`, look it up before you send again. It is None when nothing was sent. |

## Vaults

`Session.for_vault(url, operator, vault)` logs in as the vault's operator. The primary delegate
quotes as a maker does, with `maker_owner=vault`. A governance key that is not the delegate can log
in and becomes `Ready` too, but it cannot read the open RFQs and the vault's quotes, or quote.

### Trade as the taker

Ask for quotes, accept one, and sign the transaction that the venue builds. Never sign that
transaction without a check. `VaultTrader` builds the trade again from what you agreed and from
accounts it reads over your own RPC. It raises `VerificationError` when one account, permission or
byte is different.

```python
from uuid import uuid4

from solders.pubkey import Pubkey

from acta_maker_sdk import Frame, Ready, Session, Terms, VaultTrade, VaultTrader
from acta_maker_sdk.messages import (
    AcceptQuote,
    MarketInfo,
    OrderUpdate,
    QuoteReceived,
    RfqCreated,
    RfqRequest,
    RfqUpdate,
    SponsoredTxToSign,
)


async def trade(
    session: Session,
    trader: VaultTrader,
    market: MarketInfo,
    terms: Terms,
    quantity: int,
    worst_price: int,
) -> str | None:
    """Take the first quote at `worst_price` or better. Returns the position, or None."""
    request_id = str(uuid4())
    request = RfqRequest(
        request_id=request_id,
        market_pda=market["market_pda"],
        terms=terms.to_wire(),
        quantity=str(quantity),
        timeout_seconds=30,
    )
    await session.request("RfqRequest", request)
    rfq_id: str | None = None
    agreed: QuoteReceived | None = None
    async for event in session.events():
        if isinstance(event, Ready):
            continue
        if not isinstance(event, Frame):
            raise RuntimeError("interrupted: check GetMyActiveRfqs and GetOrderStatus")
        if event.type == "RfqCreated":
            created: RfqCreated = event.data
            if created["request_id"] == request_id:
                rfq_id = created["rfq_id"]
        elif event.type == "QuoteReceived" and agreed is None:
            quote: QuoteReceived = event.data
            if (
                quote["rfq_id"] != rfq_id
                or Terms.from_wire(quote["terms"]) != terms
                or int(quote["price"]) > worst_price
            ):
                continue
            agreed = quote
            accept = AcceptQuote(
                rfq_id=quote["rfq_id"],
                maker_owner=quote["maker_owner"],
                order_id=quote["order_id"],
            )
            await session.request("AcceptQuote", accept)
        elif event.type == "SponsoredTxToSign" and agreed is not None:
            served: SponsoredTxToSign = event.data
            if served["order_id"] != agreed["order_id"]:
                continue
            what_i_agreed = VaultTrade(
                underlying_mint=Pubkey.from_string(market["underlying_mint"]),
                quote_mint=Pubkey.from_string(market["quote_mint"]),
                expiry_ts=market["expiry_ts"],
                terms=terms,
                quantity=quantity,
                price=int(agreed["price"]),
                valid_until=agreed["valid_until"],
                nonce=int(agreed["nonce"]),
            )
            maker = Pubkey.from_string(agreed["maker_owner"])
            submit = await trader.sign(what_i_agreed, maker, served)
            await session.request("SubmitSignedSponsoredTx", submit)
        elif event.type == "OrderUpdate" and agreed is not None:
            order: OrderUpdate = event.data
            if order["order_id"] != agreed["order_id"]:
                continue
            if order["state"]["type"] == "confirmed":
                return order["state"]["position_pda"]
            if order["state"]["type"] == "failed":
                return None
        elif event.type == "RfqUpdate" and agreed is None:
            update: RfqUpdate = event.data
            if update["rfq_id"] == rfq_id and update["state"]["type"] == "closed":
                return None
    return None
```

- Make the trader once: `VaultTrader(Rpc(my_rpc_url), operator, vault)`.
- `market` is a row of `HttpClient.markets()`.
- `terms` is what the vault gets. To buy a put:
  `Terms(Settlement.PHYSICAL, [Leg(LegKind.PUT, strike, 1)])`. To sell it, the ratio is `-1`.
- The price is per underlying token, with nine decimals. It is positive when you pay the maker and
  negative when the maker pays you. Lower is better for you in both cases.
- Read events until `Ready` and keep reading them while you wait. An old `Disconnected` or `Gap` in the
  queue stops the sample after the RFQ is open.
- The venue answers an `RfqRequest` with a `Reply` and also sends `RfqCreated`, in either order. Take
  the `rfq_id` from the `RfqCreated` event, as above.
- This function reads the session's events itself. In a bot that also quotes, put these branches in
  your own event loop.

### Swaps

Swap between the vault's main mint and its second mint. The operator pays the network fee. Always
compute `least` from your own price, never from the quote. It is what protects the vault.

```python
import asyncio

from solders.pubkey import Pubkey

from acta_maker_sdk import Session, SwapDirection, SwapRequest, VaultSwapper
from acta_maker_sdk.messages import GetSwapStatus, SwapQuote, SwapStatus


async def swap(
    session: Session, swapper: VaultSwapper, vault: Pubkey, amount: int, least: int
) -> SwapStatus:
    """Swap the second mint to the main mint, and wait for the result."""
    request = SwapRequest(vault, SwapDirection.SECOND_TO_MAIN, amount, slippage_bps=50)
    answer = await session.request("SwapQuote", request.data(), timeout=30)
    quote: SwapQuote = answer.data["result"]
    submit = await swapper.sign(request, quote, min_output=least)
    await session.request("SwapSubmit", submit)
    lookup = GetSwapStatus(execution_id=quote["execution_id"])
    while True:
        await asyncio.sleep(2)
        status: SwapStatus = (await session.request("GetSwapStatus", lookup)).data
        if status["state"]["type"] != "pending":
            return status
```

- Make the swapper once: `VaultSwapper(Rpc(my_rpc_url), operator, vault, second_mint=mint)`.
  `second_mint` is the mint your price is for. If governance changes the vault's second mint, the
  SDK refuses the swap.
- `finalized` means the swap is done. `failed` and `expired` mean it is not. `unknown` proves
  nothing: read the vault's balances first. The result also arrives as a `SwapSettled` frame.
- Some mints need two transactions, with a stop at a third mint. To allow this, list the third mints
  and the least of each you accept from the first half: `min_staged_output={mint: least}`. Both
  halves need the mint in this map.
- After the first half settles, send the swap request again. The next quote has
  `staging == "unstage"`. It spends the whole staged amount, `in_amount` of the third mint, whatever
  amount you asked for. Compute `min_output` for that amount.
- `SwapMode.RECOVERY` and `SwapMode.CLOSING` need the vault's governance key.

### Deposits and withdrawals

Depositors queue requests on chain and the operator processes them. `VaultCapital` reads the vault
and does the next thing it needs: open or close deposits, price the equity, pay the queues, finish
the cycle. The operator signs and pays the network fees.

```python
import asyncio
import logging
from collections.abc import Awaitable, Callable

from acta_maker_sdk import CapitalAction, VaultCapital


async def run_capital(capital: VaultCapital, swap_back: Callable[[], Awaitable[None]]) -> None:
    while True:
        pause = 10
        try:
            action = await capital.next()
            if action is CapitalAction.COMPUTE_EQUITY:
                await swap_back()
            if action is not None:
                await capital.step()
                pause = 1
        except Exception:
            logging.exception("capital pass failed")
        await asyncio.sleep(pause)
```

- `swap_back` is your code. It swaps all of the second mint back to the main mint and waits until
  the swap is `finalized`. It raises an error if the swap fails, so the pass starts again. The
  program refuses this swap after the equity is priced, and the vault would start its next cycle
  with the wrong mint.
- Call `step` only after `next` returned an action.
- Make the object once and keep it, because it measures the windows:
  `VaultCapital(Rpc(my_rpc_url), operator, vault, WindowPolicy(3600, 6 * 86400, reopen=True))`. This
  takes deposits for an hour, trades for six days, and opens deposits again. A vault does not trade
  while deposits are open.
- `VaultCapital` and `VaultSwapper` read prices from Pyth shards 0 and 1. Pass `price_shards` for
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
