"""A WebSocket session that logs in, recovers state and reconnects."""

from __future__ import annotations

import asyncio
import json
import random
import uuid
from collections.abc import AsyncIterator, Iterable, Mapping
from dataclasses import dataclass
from enum import StrEnum
from types import TracebackType
from typing import Any, Self
from urllib.parse import urlsplit

from solders.pubkey import Pubkey
from websockets.asyncio.client import ClientConnection, connect
from websockets.exceptions import WebSocketException
from websockets.protocol import State

from .messages import (
    All,
    CashLegShapes,
    GetMarketsForMaker,
    GetMyQuotes,
    GetPositions,
    IndicativePricesResponse,
    MintScope,
    NoCashShapes,
    WireShapes,
)
from .orders import (
    ACTA_PROGRAM_ID,
    Signer,
    check_maker_challenge,
    check_vault_challenge,
    sign_verified,
)
from .quote import QuoteError, QuoteWindow, RfqBinding
from .terms import MAX_LEGS, RATIO_MAX

PROTOCOL_VERSION = "1.0.0"
MAX_PAGE_SIZE = 200
MAX_FRAME_BYTES = 2 * 1024 * 1024
MAX_MESSAGE_BYTES = 32 * 1024
MAX_BATCH_QUOTES = 50

ALL: All = {"type": "all"}


@dataclass(frozen=True)
class CashShapes:
    """Cash packages of `min_legs` to `max_legs` legs, each with a ratio up to `max_ratio`."""

    min_legs: int
    max_legs: int
    max_ratio: int

    def __post_init__(self) -> None:
        if (
            not 1 <= self.min_legs <= self.max_legs <= MAX_LEGS
            or not 1 <= self.max_ratio <= RATIO_MAX
        ):
            raise ValueError(
                f"cash shapes need 1 <= min_legs <= max_legs <= {MAX_LEGS} "
                f"and 1 <= max_ratio <= {RATIO_MAX}"
            )


@dataclass(frozen=True)
class Shapes:
    """The packages a session wants RFQs for. `cash=None` means no cash packages."""

    physical_single: bool
    collar: bool
    cash: CashShapes | None

    def to_wire(self) -> WireShapes:
        cash: NoCashShapes | CashLegShapes = {"type": "none"}
        if self.cash is not None:
            cash = {
                "type": "legs",
                "min_legs": self.cash.min_legs,
                "max_legs": self.cash.max_legs,
                "max_ratio": self.cash.max_ratio,
            }
        return {"physical_single": self.physical_single, "collar": self.collar, "cash": cash}


ALL_SHAPES = Shapes(True, True, CashShapes(1, MAX_LEGS, RATIO_MAX))
PHYSICAL_SHAPES = Shapes(True, False, None)

_SETUP_TIMEOUT = 15.0
_WRITE_TIMEOUT = 5.0
_CLOSE_TIMEOUT = 1.0
_INVALID_SIGNATURE_LIMIT = 3
_RECONNECT_DELAY = 0.25
_MAX_RECONNECT_DELAY = 5.0
_FATAL_CODES = {
    "blacklisted",
    "invalid_signature",
    "maker_not_registered",
    "maker_unregistered",
    "operator_mismatch",
    "session_replaced",
    "unsupported_protocol_version",
    "vault_operator_unauthorized",
}


@dataclass(frozen=True)
class Frame:
    """One server message. Unknown types arrive the same way; ignore those you do not handle.

    `data` is a dict. `acta_maker_sdk.messages` has a type for it, with the name of the frame:
    `update: QuoteUpdate = frame.data`.
    """

    type: str
    data: Any


@dataclass(frozen=True)
class Ready:
    """Logged in and subscribed; the recovery reads arrived just before this event."""

    epoch: int


@dataclass(frozen=True)
class Disconnected:
    """The connection dropped and the session is reconnecting; its epoch is over."""

    reason: str


@dataclass(frozen=True)
class Gap:
    """Messages were lost. Read your quotes and the open RFQs again before you rely on local state.

    The latest lost `Ready` or `Disconnected` follows, so the epoch you keep stays right.
    """


Event = Frame | Ready | Disconnected | Gap


class SessionError(Exception):
    """The session ended and will not reconnect. `code` is the server's error code."""

    def __init__(self, code: str, message: str) -> None:
        self.code = code
        self.message = message
        super().__init__(f"{code}: {message}")


class NotReady(Exception):
    """Nothing was sent: the session is reconnecting or moved to a newer epoch."""


class UnknownOutcome(Exception):
    """The message may have taken effect. Look up its status before you send it again.

    When the server refused it but may still execute it, `__cause__` is the `RequestError`.
    """


class ErrorAction(StrEnum):
    """What to do after a refused request."""

    RETRY = "retry"
    """Send the same request again after a pause."""
    REAUTHENTICATE = "reauthenticate"
    """Wait for the next `Ready`, then send it again."""
    REFRESH = "refresh"
    """Read fresh state and build a new request."""
    RECONCILE = "reconcile"
    """It may have taken effect. Look up its status first."""
    FIX_REQUEST = "fix_request"
    """Change the request before you send it again."""
    STOP = "stop"
    """No request succeeds until the venue, market or account changes."""


_ACTIONS = {
    key: action
    for action, keys in {
        ErrorAction.RETRY: """
            rate_limited server_overloaded server_busy internal_error temporarily_unavailable
            hello_timeout too_many_auth_attempts vault_authorization_unavailable
            ladder_strike_source_unavailable resource_limit tx_build_failed sponsored_tx_not_ready
            vault_projection_unavailable vault_swap_oracle_stale vault_swap_route_unavailable
            vault_swap_service_unavailable
            OracleNotReady OraclePriceStale OraclePriceNotReady MarketMetadataIncomplete
            TokenMetadataIncomplete InternalError KernelNotAvailable ServerShuttingDown RateLimited
            RateLimit.too_many_active_rfqs_per_taker RateLimit.too_many_active_rfqs_total
            Cap.caps_unavailable Invite.internal_error Claim.internal_error""",
        ErrorAction.REAUTHENTICATE: """
            session_expired session_conflict auth_timeout vault_auth_required
            vault_session_invalidated vault_authorization_failed
            Unauthenticated""",
        ErrorAction.REFRESH: """
            rfq_closed quote_refresh_required caps_authority_unavailable vault_swap_quote_expired
            vault_swap_signed_tx_rejected
            QuoteExpired SignatureTimeout QuoteNotFound UnknownOrder RfqNotFound RfqNotActive""",
        ErrorAction.RECONCILE: """
            duplicate_rfq_id duplicate_quote kernel_timeout order_already_submitted
            QuoteLocked RfqAlreadyLocked RateLimit.too_many_failed_orders_per_rfq""",
        ErrorAction.FIX_REQUEST: """
            parse_error too_many_parse_errors hello_required hello_already_sent time_overflow
            batch_quotes_too_large already_authenticated challenge_not_issued challenge_mismatch
            pubkey_mismatch invalid_signature operator_mismatch vault_auth_not_started
            vault_resume_not_supported invalid_vault_subscription subscription_scope_too_large
            mint_not_in_scope invalid_limit invalid_cursor invalid_timeout market_not_found
            invalid_strike_notional insufficient_collateral invalid_quantity_size_rule
            package_not_allowed invalid_strikes package_invalid_strikes package_premium_invalid
            quote_identity_mismatch invalid_vault_counterparty invalid_signed_tx invalid_amount
            vault_mismatch vault_swap_invalid_amount vault_swap_idempotency_conflict
            QuoteExpiryTooShort InvalidStrike InvalidValidUntil OrderIdMismatch InvalidPositionType
            InvalidMarket WrongEndpoint Cap
            Invite.invalid_code Claim.invalid_format Claim.code_taken Claim.reserved""",
    }.items()
    for key in keys.split()
}


class RequestError(Exception):
    """The server refused a request."""

    def __init__(self, error: Mapping[str, Any], delivery: str | None) -> None:
        data = error.get("data")
        self.type = str(error.get("type"))
        self.code = str(data["code"]) if isinstance(data, dict) and "code" in data else self.type
        self.data = data
        self.delivery = delivery
        super().__init__(f"{self.code}: {data}" if data else self.code)

    @property
    def action(self) -> ErrorAction:
        """What to do next. A code this SDK does not know is `STOP`."""
        if self.delivery == "unknown":
            return ErrorAction.RECONCILE
        action = _ACTIONS.get(f"{self.type}.{self.data}") or _ACTIONS.get(self.code)
        return action or ErrorAction.STOP


class _Retry(Exception):
    pass


class Session:
    """A connection to `/maker`, `/maker/data` or `/vault`.

    Use `Session.maker`, `Session.maker_data` or `Session.for_vault`, enter it with `async with`,
    and read `events()`. Quotes are bound to an epoch: after a reconnect, wait for the next `Ready`.

    Options: `client_name` and `client_version` name your bot to the venue. `buffer` is how many
    events may wait for the reader before a `Gap`. `keep_quotes_on_disconnect` leaves your quotes
    live when the connection drops. `ping_interval` and `ping_timeout`, in seconds, find a dead
    connection.
    """

    def __init__(
        self,
        url: str,
        path: str,
        signer: Signer,
        *,
        owner: Pubkey,
        vault: Pubkey | None = None,
        subscribe: Mapping[str, Any] | None = None,
        client_name: str = "acta-python",
        client_version: str = "0.1.0",
        keep_quotes_on_disconnect: bool = False,
        program_id: Pubkey = ACTA_PROGRAM_ID,
        buffer: int = 4096,
        ping_interval: float = 30.0,
        ping_timeout: float = 10.0,
    ) -> None:
        if buffer < 1:
            raise ValueError("buffer must be at least 1")
        if ping_interval <= 0 or ping_timeout <= 0:
            raise ValueError("ping_interval and ping_timeout must be positive")
        self._url = _base_url(url) + path
        self._path = path
        self._signer = signer
        self._owner = owner
        self._vault = vault
        self._subscribe = dict(subscribe) if subscribe else None
        if subscribe:
            _encode("Subscribe", {**subscribe, "request_id": str(uuid.uuid4())})
        self._hello = {
            "protocol_version": PROTOCOL_VERSION,
            "on_disconnect": "keep_quotes" if keep_quotes_on_disconnect else "cancel_quotes",
            "client_name": client_name,
            "client_version": client_version,
        }
        self._program_id = program_id
        self._buffer = buffer
        self._ping_interval = ping_interval
        self._ping_timeout = ping_timeout
        self._queue: asyncio.Queue[Event | None] = asyncio.Queue()
        self._pending: dict[str, tuple[asyncio.Future[Frame | None], bool]] = {}
        self._decimals: dict[str, int] = {}
        self._ws: ClientConnection | None = None
        self._ready = False
        self._epoch = 0
        self._window: QuoteWindow | None = None
        self._invalid_signatures = 0
        self._error: SessionError | None = None
        self._task: asyncio.Task[None] | None = None

    @classmethod
    def maker(
        cls,
        url: str,
        signer: Signer,
        maker_owner: Pubkey,
        *,
        shapes: Shapes = ALL_SHAPES,
        underlying_mints: Iterable[Pubkey] | None = None,
        quote_mints: Iterable[Pubkey] | None = None,
        client_name: str = "acta-python",
        client_version: str = "0.1.0",
        keep_quotes_on_disconnect: bool = False,
        program_id: Pubkey = ACTA_PROGRAM_ID,
        buffer: int = 4096,
        ping_interval: float = 30.0,
        ping_timeout: float = 10.0,
    ) -> Self:
        """Receive RFQs and send quotes for a registered maker. No mints means all of them."""
        return cls(
            url,
            "/maker",
            signer,
            owner=maker_owner,
            subscribe=_subscription("rfqs", shapes, underlying_mints, quote_mints),
            client_name=client_name,
            client_version=client_version,
            keep_quotes_on_disconnect=keep_quotes_on_disconnect,
            program_id=program_id,
            buffer=buffer,
            ping_interval=ping_interval,
            ping_timeout=ping_timeout,
        )

    @classmethod
    def maker_data(
        cls,
        url: str,
        signer: Signer,
        maker_owner: Pubkey,
        *,
        client_name: str = "acta-python",
        client_version: str = "0.1.0",
        buffer: int = 4096,
        ping_interval: float = 30.0,
        ping_timeout: float = 10.0,
    ) -> Self:
        """Read a maker's quotes, positions and limits, and receive their updates."""
        return cls(
            url,
            "/maker/data",
            signer,
            owner=maker_owner,
            client_name=client_name,
            client_version=client_version,
            buffer=buffer,
            ping_interval=ping_interval,
            ping_timeout=ping_timeout,
        )

    @classmethod
    def for_vault(
        cls,
        url: str,
        signer: Signer,
        vault: Pubkey,
        *,
        shapes: Shapes = ALL_SHAPES,
        client_name: str = "acta-python",
        client_version: str = "0.1.0",
        keep_quotes_on_disconnect: bool = False,
        program_id: Pubkey = ACTA_PROGRAM_ID,
        buffer: int = 4096,
        ping_interval: float = 30.0,
        ping_timeout: float = 10.0,
    ) -> Self:
        """Operate a vault as its primary delegate or governance. Only the delegate can quote."""
        return cls(
            url,
            "/vault",
            signer,
            owner=signer.pubkey,
            vault=vault,
            subscribe=_subscription("vaults", shapes, None, None),
            client_name=client_name,
            client_version=client_version,
            keep_quotes_on_disconnect=keep_quotes_on_disconnect,
            program_id=program_id,
            buffer=buffer,
            ping_interval=ping_interval,
            ping_timeout=ping_timeout,
        )

    async def __aenter__(self) -> Self:
        self._task = asyncio.create_task(self._run())
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        await self.close()

    async def close(self) -> None:
        if self._task is not None:
            self._task.cancel()
            await asyncio.gather(self._task, return_exceptions=True)

    @property
    def epoch(self) -> int | None:
        """The current epoch, or None while the session is not ready."""
        return self._epoch if self._ready else None

    @property
    def window(self) -> QuoteWindow:
        """The venue's quote limits from the last `Welcome`."""
        if self._window is None:
            raise NotReady("no Welcome yet")
        return self._window

    async def events(self) -> AsyncIterator[Event]:
        """Every message and state change, for one reader. Raises `SessionError` at the end."""
        if self._task is None:
            raise RuntimeError("enter the session with `async with` first")
        while (event := await self._queue.get()) is not None:
            yield event
        self._queue.put_nowait(None)
        if self._error is not None:
            raise self._error

    async def bind_rfq(self, rfq: Mapping[str, Any]) -> RfqBinding:
        """Check an `RfqBroadcast` with mint decimals from the venue's token list.

        A row of `ActiveRfqs` has no `market_descriptor`: add the one for its `market_pda` from
        `GetMarketDescriptors` first.
        """
        try:
            descriptor = rfq["market_descriptor"]
            mints = (str(descriptor["underlying_mint"]), str(descriptor["quote_mint"]))
        except (KeyError, TypeError) as error:
            raise QuoteError(f"malformed rfq: {error!r}") from error
        if any(mint not in self._decimals for mint in mints):
            self._learn_tokens(await self.request_all("GetTokens", "tokens"))
        for mint in mints:
            if mint not in self._decimals:
                raise QuoteError(f"mint {mint} is not in the venue token list")
        return RfqBinding.from_wire(
            rfq,
            underlying_decimals=self._decimals[mints[0]],
            quote_decimals=self._decimals[mints[1]],
            program_id=self._program_id,
        )

    async def quote(self, quote: Mapping[str, Any], *, epoch: int) -> None:
        """Send a signed quote. Its result arrives as `QuoteUpdate` frames.

        Raises `NotReady` when nothing was sent and `UnknownOutcome` when the connection failed
        during the send. The other quote methods do the same.
        """
        await self._send(self._connection(epoch), "Quote", quote)

    async def replace_quote(
        self, quote: Mapping[str, Any], *, replaced_order_id: str, epoch: int
    ) -> None:
        """Replace one of your live quotes on the same RFQ."""
        await self._send(
            self._connection(epoch),
            "ReplaceQuote",
            {**quote, "replaced_order_id": replaced_order_id},
        )

    async def batch_quotes(self, quotes: Iterable[Mapping[str, Any]], *, epoch: int) -> None:
        """Send up to 50 signed quotes at once."""
        batch = list(quotes)
        if len(batch) > MAX_BATCH_QUOTES:
            raise ValueError(f"a batch has at most {MAX_BATCH_QUOTES} quotes, not {len(batch)}")
        await self._send(self._connection(epoch), "BatchQuotes", {"quotes": batch})

    async def send_indicative_prices(self, data: IndicativePricesResponse, *, epoch: int) -> None:
        """Answer an `IndicativePricesRequest` frame."""
        await self._send(self._connection(epoch), "IndicativePricesResponse", data)

    async def cancel_quote(self, rfq_id: str) -> None:
        await self.request("CancelQuote", {"rfq_id": rfq_id})

    async def cancel_all_quotes(self, market_pda: str | None = None) -> None:
        """Cancel your quotes on one market, or all of them."""
        market = {"type": "only", "value": market_pda} if market_pda else ALL
        await self.request("CancelAllQuotes", {"market_pda": market})

    async def request(
        self, type: str, data: Mapping[str, Any] | None = None, *, timeout: float = 5.0
    ) -> Frame:
        """Send a request and wait for its answer.

        `acta_maker_sdk.messages` has a type for the `data` of each request, such as `AcceptQuote`.
        A `request_id` in `data` is kept, so you can repeat a request whose outcome is unknown.
        After a reconnect the session restores what `Subscribe`, `Unsubscribe`, `AddMints`,
        `RemoveMints`, `AddChannels` and `RemoveChannels` changed.
        """
        data = data or {}
        frame = await self._request(self._connection(), type, data, timeout)
        if self._subscribe is not None:
            _change_subscription(self._subscribe, type, data)
        return frame

    async def request_all(
        self, type: str, key: str, data: Mapping[str, Any] | None = None, *, timeout: float = 5.0
    ) -> list[Any]:
        """Collect the list `key` over every page of a list request."""
        frames = self._pages(self._connection(), type, data or {}, timeout)
        return [item async for frame in frames for item in frame.data[key]]

    def _connection(self, epoch: int | None = None) -> ClientConnection:
        if self._ws is None or not self._ready:
            raise NotReady("the session is not ready")
        if epoch is not None and epoch != self._epoch:
            raise NotReady(f"epoch {epoch} is over; the session is at {self._epoch}")
        return self._ws

    async def _run(self) -> None:
        delay = _RECONNECT_DELAY
        loop = asyncio.get_running_loop()
        try:
            while True:
                started = loop.time()
                try:
                    async with connect(
                        self._url,
                        open_timeout=10,
                        ping_interval=self._ping_interval,
                        ping_timeout=self._ping_timeout,
                        close_timeout=_CLOSE_TIMEOUT,
                        max_size=MAX_FRAME_BYTES,
                    ) as ws:
                        try:
                            await self._serve(ws)
                        finally:
                            self._disconnect()
                            loop.call_later(2 * _CLOSE_TIMEOUT, ws.transport.abort)
                    reason = "the server closed the connection"
                except (
                    KeyError,
                    OSError,
                    NotReady,
                    RequestError,
                    TypeError,
                    UnknownOutcome,
                    ValueError,
                    WebSocketException,
                    _Retry,
                ) as error:
                    reason = str(error) or type(error).__name__
                    if isinstance(error, KeyError):
                        reason = f"the venue's answer has no field {error}"
                except SessionError as error:
                    if error.code != "invalid_signature":
                        raise
                    self._invalid_signatures += 1
                    if self._invalid_signatures == _INVALID_SIGNATURE_LIMIT:
                        raise
                    reason = str(error)
                if loop.time() - started >= _MAX_RECONNECT_DELAY:
                    delay = _RECONNECT_DELAY
                self._publish(Disconnected(reason))
                await asyncio.sleep(delay * random.uniform(0.8, 1.2))
                delay = min(delay * 2, _MAX_RECONNECT_DELAY)
        except SessionError as error:
            self._error = error
        except Exception as error:
            self._error = SessionError("internal", f"unexpected failure: {error!r}")
            self._error.__cause__ = error
        finally:
            self._publish(None)

    def _disconnect(self) -> None:
        self._ws = None
        self._ready = False
        for future, _ in self._pending.values():
            if not future.done():
                future.set_result(None)
        self._pending.clear()

    async def _serve(self, ws: ClientConnection) -> None:
        async with asyncio.timeout(_SETUP_TIMEOUT):
            await self._login(ws)
        self._invalid_signatures = 0
        reader = asyncio.create_task(self._read(ws))
        recovery = asyncio.create_task(self._recover(ws))
        try:
            await asyncio.wait({reader, recovery}, return_when=asyncio.FIRST_COMPLETED)
            if not reader.done():
                await recovery
                self._ws = ws
                self._epoch += 1
                self._ready = True
                self._publish(Ready(self._epoch))
            await reader
        finally:
            reader.cancel()
            recovery.cancel()
            await asyncio.gather(reader, recovery, return_exceptions=True)

    async def _login(self, ws: ClientConnection) -> None:
        await self._send(ws, "Hello", self._hello)
        async for raw in ws:
            frame = self._receive(raw)
            if frame is None:
                continue
            if frame.type == "Welcome":
                self._window = QuoteWindow.from_wire(frame.data)
                if self._vault is None:
                    await self._send(ws, "StartAuth", {"pubkey": str(self._owner)})
                else:
                    start = {"operator": str(self._owner), "vault_pda": str(self._vault)}
                    await self._send(ws, "StartVaultAuth", start)
            elif frame.type == "AuthRequest":
                await self._answer_challenge(ws, frame)
            elif frame.type == ("AuthSuccess" if self._vault is None else "VaultAuthSuccess"):
                self._publish(frame)
                return
            self._publish(frame)
        raise _Retry("the server closed the connection during login")

    async def _answer_challenge(self, ws: ClientConnection, frame: Frame) -> None:
        challenge = str(frame.data["challenge"])
        if self._vault is None:
            check_maker_challenge(challenge)
        else:
            check_vault_challenge(challenge, self._owner, self._vault)
        async with asyncio.timeout(_SETUP_TIMEOUT):
            signature = await sign_verified(self._signer, challenge.encode())
        answer = {
            "challenge": challenge,
            "signature": str(signature),
            "pubkey": str(self._owner),
        }
        await self._send(ws, "AuthChallenge", answer)

    async def _recover(self, ws: ClientConnection) -> None:
        async with asyncio.timeout(_SETUP_TIMEOUT):
            await self._recover_subscription(ws)
            live: GetMyQuotes = {"scope": {"type": "live"}}
            open_positions: GetPositions = {
                "market_pda": ALL,
                "underlying_mint": ALL,
                "status": {"type": "only", "value": ["open", "funded"]},
                "min_expiry_ts": None,
            }
            if self._path == "/vault":
                await self._recovery_read(ws, "GetMyActiveRfqs", {})
                await self._recovery_read(ws, "GetPositions", open_positions)
            if self._path != "/maker" and await self._summary_has_more(ws):
                markets: GetMarketsForMaker = {
                    "underlying_mints": ALL,
                    "quote_mints": ALL,
                    "min_expiry_ts": None,
                    "max_expiry_ts": None,
                }
                await self._recovery_read(ws, "GetMakerPositions", open_positions)
                await self._recovery_read(ws, "GetMyCaps", {})
                await self._recovery_read(ws, "GetMarketsForMaker", markets)
                if self._path == "/maker/data":
                    await self._recovery_read(ws, "GetMyQuotes", live)
                    await self._recovery_read(ws, "GetTokens", {})
            if self._path != "/maker/data":
                await self._recovery_read(ws, "GetActiveRfqs", {})
                await self._recovery_read(ws, "GetMyQuotes", live)
                await self._recovery_read(ws, "GetTokens", {})

    async def _recover_subscription(self, ws: ClientConnection) -> None:
        if self._subscribe is None:
            return
        wanted = self._subscribe["channels"]
        stale: set[str] = set()
        if self._path == "/maker":
            async for frame in self._pages(ws, "GetSubscriptions", {}, _SETUP_TIMEOUT):
                stale.update(frame.data["channels"])
            stale -= set(wanted)
        elif not wanted:
            stale = {"vaults"}
        if stale:
            channels = {"channels": sorted(stale)}
            await self._request(ws, "Unsubscribe", channels, _SETUP_TIMEOUT)
        if self._path == "/maker" or wanted:
            await self._request(ws, "Subscribe", self._subscribe, _SETUP_TIMEOUT)

    async def _recovery_read(
        self, ws: ClientConnection, type: str, data: Mapping[str, Any]
    ) -> None:
        try:
            async for frame in self._pages(ws, type, data, _SETUP_TIMEOUT, publish=True):
                if type == "GetTokens":
                    self._learn_tokens(frame.data["tokens"])
        except RequestError as error:
            if not self._cannot_quote(error):
                raise

    async def _summary_has_more(self, ws: ClientConnection) -> bool:
        first = {"limit": MAX_PAGE_SIZE, "cursor": {"type": "start"}}
        try:
            summary = await self._request(ws, "GetMmSummary", first, _SETUP_TIMEOUT, publish=True)
        except RequestError as error:
            if not self._cannot_quote(error):
                raise
            return False
        return summary.data["next_cursor"] is not None

    def _cannot_quote(self, error: RequestError) -> bool:
        return (
            self._vault is not None
            and error.type == "Unauthenticated"
            and isinstance(error.data, dict)
            and error.data.get("action") == "read_maker_data"
        )

    async def _read(self, ws: ClientConnection) -> None:
        async for raw in ws:
            frame = self._receive(raw)
            if frame is None:
                continue
            pending = self._pending.pop(str(frame.data.get("request_id")), None)
            if pending is not None:
                future, publish = pending
                if not future.done():
                    future.set_result(frame)
                if frame.type == "Reply" or not (publish or frame.type == "RfqCreated"):
                    continue
            if frame.type == "AuthRequest":
                await self._answer_challenge(ws, frame)
            self._publish(frame)

    def _receive(self, raw: str | bytes) -> Frame | None:
        try:
            message = json.loads(raw)
            frame = Frame(message["type"], message.get("data") or {})
            if not isinstance(frame.type, str) or not isinstance(frame.data, dict):
                raise TypeError("unexpected frame shape")
        except (KeyError, TypeError, ValueError, AttributeError):
            self._publish(Gap())
            return None
        _check_control(frame)
        return frame

    async def _pages(
        self,
        ws: ClientConnection,
        type: str,
        data: Mapping[str, Any],
        timeout: float,
        publish: bool = False,
    ) -> AsyncIterator[Frame]:
        cursor: dict[str, Any] = {"type": "start"}
        seen: set[str] = set()
        while True:
            page = {"limit": MAX_PAGE_SIZE, **data, "cursor": cursor}
            frame = await self._request(ws, type, page, timeout, publish)
            yield frame
            after = frame.data["next_cursor"]
            if after is None:
                return
            if not after or after in seen:
                raise UnknownOutcome(f"{type} repeated a page cursor")
            seen.add(after)
            cursor = {"type": "after", "id": after}

    async def _request(
        self,
        ws: ClientConnection,
        type: str,
        data: Mapping[str, Any],
        timeout: float,
        publish: bool = False,
    ) -> Frame:
        # `publish` also puts the answer in the event stream, in the order the server sent it.
        request_id = str(data.get("request_id") or uuid.uuid4())
        if request_id in self._pending:
            raise ValueError(f"request {request_id} is still waiting for its answer")
        future: asyncio.Future[Frame | None] = asyncio.get_running_loop().create_future()
        self._pending[request_id] = (future, publish)
        try:
            async with asyncio.timeout(timeout):
                await self._send(ws, type, {**data, "request_id": request_id})
                frame = await future
        except TimeoutError as error:
            raise UnknownOutcome(f"{type} was not answered") from error
        finally:
            self._pending.pop(request_id, None)
        if frame is None:
            raise UnknownOutcome(f"the connection dropped before {type} was answered")
        if frame.type == "Reply" and frame.data["result"]["type"] == "error":
            result = frame.data["result"]
            refusal = RequestError(result["error"], result.get("delivery"))
            if refusal.delivery == "unknown":
                raise UnknownOutcome(f"{type} may still execute: {refusal}") from refusal
            raise refusal
        return frame

    async def _send(self, ws: ClientConnection, type: str, data: Mapping[str, Any]) -> None:
        writing = asyncio.create_task(_write(ws, _encode(type, data)))
        writing.add_done_callback(lambda task: task.cancelled() or task.exception())
        await asyncio.shield(writing)

    def _learn_tokens(self, tokens: Iterable[Mapping[str, Any]]) -> None:
        self._decimals.update((token["mint"], int(token["decimals"])) for token in tokens)

    def _publish(self, event: Event | None) -> None:
        if self._queue.qsize() >= self._buffer:
            state: Event | None = None
            while not self._queue.empty():
                lost = self._queue.get_nowait()
                if isinstance(lost, (Ready, Disconnected)):
                    state = lost
            self._queue.put_nowait(Gap())
            if state is not None:
                self._queue.put_nowait(state)
        self._queue.put_nowait(event)


def _encode(type: str, data: Mapping[str, Any]) -> str:
    message = json.dumps({"type": type, "data": data}, separators=(",", ":"))
    if len(message) > MAX_MESSAGE_BYTES:
        raise ValueError(f"{type} is {len(message)} bytes; the venue takes {MAX_MESSAGE_BYTES}")
    return message


async def _write(ws: ClientConnection, message: str) -> None:
    if ws.protocol.state is not State.OPEN:
        raise NotReady("the connection is closing")
    try:
        async with asyncio.timeout(_WRITE_TIMEOUT):
            await ws.send(message)
    except TimeoutError as error:
        ws.transport.abort()
        raise UnknownOutcome("the connection stalled during the send") from error
    except WebSocketException as error:
        raise UnknownOutcome("the connection closed during the send") from error


def _check_control(frame: Frame) -> None:
    """Raise when the server ends the session or refuses the login."""
    if frame.type == "VersionMismatch":
        raise SessionError("version_mismatch", str(frame.data.get("message")))
    if frame.type == "AuthError":
        code, message = frame.data.get("reason"), frame.data.get("message")
    elif frame.type == "Error":
        error = frame.data
        if error.get("type") == "ServerShuttingDown":
            raise _Retry("the server is shutting down")
        detail = error.get("data")
        if error.get("type") != "Generic" or not isinstance(detail, dict):
            return
        code, message = detail.get("code"), detail.get("message")
    else:
        return
    if code in _FATAL_CODES:
        raise SessionError(str(code), str(message))
    if frame.type == "AuthError" or code in ("session_expired", "vault_session_invalidated"):
        raise _Retry(f"{code}: {message}")


def _subscription(
    channel: str,
    shapes: Shapes,
    underlying_mints: Iterable[Pubkey] | None,
    quote_mints: Iterable[Pubkey] | None,
) -> dict[str, Any]:
    return {
        "shapes": shapes.to_wire(),
        "channels": [channel],
        "underlying_mints": _mints(underlying_mints),
        "quote_mints": _mints(quote_mints),
    }


def _change_subscription(target: dict[str, Any], type: str, data: Mapping[str, Any]) -> None:
    channels = target["channels"]
    if type in ("Subscribe", "AddChannels"):
        target["channels"] = list(dict.fromkeys([*channels, *data["channels"]]))
    if type in ("Unsubscribe", "RemoveChannels"):
        target["channels"] = [name for name in channels if name not in data["channels"]]
    if type == "Subscribe":
        target.update({key: data[key] for key in ("shapes", "underlying_mints", "quote_mints")})
    if type in ("AddMints", "RemoveMints"):
        for key in ("underlying_mints", "quote_mints"):
            if target[key]["type"] == "only":
                mints = [mint for mint in target[key]["mints"] if mint not in data[key]]
                added = data[key] if type == "AddMints" else []
                target[key] = {"type": "only", "mints": [*mints, *added]}


def _mints(mints: Iterable[Pubkey] | None) -> MintScope:
    keys = [str(mint) for mint in mints or ()]
    return {"type": "only", "mints": keys} if keys else ALL


def _base_url(url: str) -> str:
    url = url.strip().rstrip("/")
    for http, ws in (("http://", "ws://"), ("https://", "wss://")):
        if url.startswith(http):
            url = ws + url[len(http) :]
    for path in ("/maker/data", "/maker", "/vault"):
        url = url.removesuffix(path)
    parts = urlsplit(url)
    if parts.scheme not in ("ws", "wss") or not parts.hostname:
        raise ValueError(f"not an http(s) or ws(s) URL: {url!r}")
    return url
