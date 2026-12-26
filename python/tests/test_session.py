import asyncio
import importlib.util
import json
import time
from collections.abc import AsyncIterator, Awaitable, Callable
from contextlib import asynccontextmanager
from pathlib import Path
from typing import Any

import pytest
from solders.keypair import Keypair
from solders.pubkey import Pubkey
from solders.signature import Signature
from test_vectors import load
from websockets.asyncio.server import ServerConnection, serve

from acta_maker_sdk import (
    ALL_SHAPES,
    PHYSICAL_SHAPES,
    CashShapes,
    Disconnected,
    ErrorAction,
    Frame,
    Gap,
    KeypairSigner,
    NotReady,
    QuoteError,
    Ready,
    RequestError,
    Session,
    SessionError,
    Shapes,
    SwapDirection,
    SwapRequest,
    UnknownOutcome,
)
from acta_maker_sdk.messages import IndicativePricesResponse
from acta_maker_sdk.quote import market_pda

CHALLENGE = (
    "Acta RFQ Authentication\n\nSign this message to authenticate your wallet.\n\n"
    f"Nonce: {'a' * 64}\nIssued At: 2026-12-25T10:00:00Z\n"
)
WELCOME = {"min_quote_validity_seconds": 100, "settlement_buffer_seconds": 90}
MINT = str(Pubkey(bytes([9]) * 32))
VAULT = Pubkey(bytes([5]) * 32)
KEY = KeypairSigner(Keypair())
EVERY_SHAPE = {
    "physical_single": True,
    "collar": True,
    "cash": {"type": "legs", "min_legs": 1, "max_legs": 4, "max_ratio": 4},
}
ALL = {"type": "all"}
START = {"limit": 200, "cursor": {"type": "start"}}
OPEN_POSITIONS = {
    **START,
    "market_pda": ALL,
    "underlying_mint": ALL,
    "status": {"type": "only", "value": ["open", "funded"]},
    "min_expiry_ts": None,
}
Handler = Callable[["Server", ServerConnection, str, dict[str, Any]], Awaitable[None]]


@pytest.fixture(autouse=True)
def fast_reconnects(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("acta_maker_sdk.session._RECONNECT_DELAY", 0.01)


class Server:
    """A venue that logs makers in and answers the recovery reads.

    `replies` answer a message type instead of the venue; `on_message` gets the types it ignores.
    """

    def __init__(
        self,
        on_message: Handler | None = None,
        auth_error: str | None = None,
        replies: dict[str, Handler] | None = None,
    ) -> None:
        self.on_message = on_message
        self.replies = replies or {}
        self.auth_error = auth_error
        self.connections: list[ServerConnection] = []
        self.received: list[tuple[str, dict[str, Any]]] = []

    async def send(self, ws: ServerConnection, type: str, data: Any) -> None:
        await ws.send(json.dumps({"type": type, "data": data}))

    async def reply(self, ws: ServerConnection, data: Any, **result: Any) -> None:
        await self.send(ws, "Reply", {"request_id": data["request_id"], "result": result})

    def sent(self, *types: str) -> list[dict[str, Any]]:
        """What the client sent under these types, without the generated ids."""
        return [
            {key: value for key, value in data.items() if key != "request_id"}
            for type, data in self.received
            if type in types
        ]

    async def handle(self, ws: ServerConnection) -> None:
        self.connections.append(ws)
        async for raw in ws:
            message = json.loads(raw)
            type, data = message["type"], message["data"]
            self.received.append((type, data))
            request = {"request_id": data.get("request_id")}
            page = {**request, "next_cursor": None}
            if type in self.replies:
                await self.replies[type](self, ws, type, data)
            elif type == "Hello":
                await self.send(ws, "Welcome", WELCOME)
            elif type == "StartAuth" and self.auth_error:
                await self.send(ws, "AuthError", {"reason": self.auth_error, "message": "no"})
            elif type == "StartAuth":
                await self.send(ws, "AuthRequest", {"challenge": CHALLENGE})
            elif type == "StartVaultAuth":
                head, body = CHALLENGE.split("Nonce", 1)
                vault = f"\nVault: {data['vault_pda']}"
                challenge = f"{head}Wallet: {data['operator']}\nNonce{body}{vault}"
                await self.send(ws, "AuthRequest", {"challenge": challenge})
            elif type == "AuthChallenge":
                signature = Signature.from_string(data["signature"])
                message = data["challenge"].encode()
                assert signature.verify(Pubkey.from_string(data["pubkey"]), message)
                kind = "VaultAuthSuccess" if b"Vault" in message else "AuthSuccess"
                await self.send(ws, kind, {"session_id": "s"})
            elif type == "GetSubscriptions":
                await self.send(ws, "Subscriptions", {**page, "channels": ["rfqs", "stats"]})
            elif type in ("Subscribe", "Unsubscribe"):
                await self.send(ws, "Reply", {**request, "result": {"type": "subscribed"}})
            elif type in ("GetActiveRfqs", "GetMyActiveRfqs"):
                await self.send(ws, type.removeprefix("Get"), {**page, "rfqs": []})
            elif type in ("GetPositions", "GetMakerPositions"):
                await self.send(ws, type.removeprefix("Get"), {**page, "positions": []})
            elif type in ("GetMmSummary", "GetMyCaps"):
                await self.send(ws, type.removeprefix("Get"), page)
            elif type == "GetMarketsForMaker":
                await self.send(ws, "MakerMarkets", {**page, "markets": []})
            elif type == "GetMyQuotes":
                await self.send(ws, "MyQuotes", {**page, "quotes": []})
                await self.send(ws, "QuoteUpdate", {"order_id": "o", "state": {"type": "live"}})
            elif type == "GetTokens":
                first = data["cursor"] == {"type": "start"}
                tokens = [{"mint": MINT if first else "other", "decimals": 6}]
                cursor = "next" if first else None
                reply = {**request, "tokens": tokens, "next_cursor": cursor}
                await self.send(ws, "Tokens", reply)
            elif self.on_message is not None:
                await self.on_message(self, ws, type, data)


@asynccontextmanager
async def listening(server: Server) -> AsyncIterator[str]:
    async with serve(server.handle, "127.0.0.1", 0, close_timeout=0.1) as listener:
        port = next(iter(listener.sockets)).getsockname()[1]
        yield f"http://127.0.0.1:{port}/maker"


@asynccontextmanager
async def running(
    server: Server, vault: Pubkey | None = None, data: bool = False, **options: Any
) -> AsyncIterator[Session]:
    signer = options.pop("signer", KEY)
    async with listening(server) as url:
        if vault is not None:
            connection = Session.for_vault(url, signer, vault, **options)
        elif data:
            connection = Session.maker_data(url, signer, signer.pubkey, **options)
        else:
            connection = Session.maker(url, signer, signer.pubkey, **options)
        async with connection as session:
            yield session


async def sent(server: Server, type: str, count: int) -> None:
    async with asyncio.timeout(5):
        while len(server.sent(type)) < count:
            await asyncio.sleep(0.01)


async def until(events: AsyncIterator[Any], kind: type) -> Any:
    async with asyncio.timeout(5):
        async for event in events:
            if isinstance(event, kind):
                return event
    raise AssertionError("the stream ended")


def test_login_recovers_state_before_ready() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server) as session:
            types = []
            async for event in session.events():
                if isinstance(event, Ready):
                    assert session.epoch == event.epoch == 1
                    break
                assert isinstance(event, Frame)
                types.append(event.type)
            assert session.window.min_quote_validity_seconds == 100
            recovered = ["ActiveRfqs", "MyQuotes", "QuoteUpdate", "Tokens", "Tokens"]
            assert types == ["Welcome", "AuthRequest", "AuthSuccess", *recovered]
            sent = dict(server.received)
            assert sent["Unsubscribe"]["channels"] == ["stats"]
            assert sent["Subscribe"]["channels"] == ["rfqs"]
            tokens = await session.request_all("GetTokens", "tokens")
            assert [token["mint"] for token in tokens] == [MINT, "other"]

    asyncio.run(scenario())


def test_a_vault_operator_logs_in_to_its_vault() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server, vault=Pubkey(bytes([5]) * 32)) as session:
            await until(session.events(), Ready)
            assert dict(server.received)["Subscribe"]["channels"] == ["vaults"]
            recovered = ["GetMyActiveRfqs", "GetPositions", "GetMmSummary"]
            recovered += ["GetActiveRfqs", "GetMyQuotes", "GetTokens", "GetTokens"]
            assert [type for type, _ in server.received][4:] == recovered
            assert server.sent("GetPositions") == [OPEN_POSITIONS]

    asyncio.run(scenario())


def test_reconnect_starts_a_new_epoch_and_refuses_old_quotes() -> None:
    async def scenario() -> None:
        async def drop(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            if type == "CancelQuote":
                await ws.close()

        server = Server(drop)
        async with running(server) as session:
            events = session.events()
            first = await until(events, Ready)
            with pytest.raises(UnknownOutcome):
                await session.cancel_quote("rfq")
            await until(events, Disconnected)
            with pytest.raises(NotReady):
                await session.quote({}, epoch=first.epoch)
            second = await until(events, Ready)
            assert second.epoch == first.epoch + 1
            with pytest.raises(NotReady):
                await session.quote({}, epoch=first.epoch)
            await session.quote({"rfq_id": "new"}, epoch=second.epoch)
            await session.request("GetTokens", {"cursor": {"type": "start"}})
            assert [data for type, data in server.received if type == "Quote"] == [
                {"rfq_id": "new"}
            ]

    asyncio.run(scenario())


def test_a_refused_request_raises_its_code() -> None:
    async def scenario() -> None:
        async def refuse(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            error = {"type": "Generic", "data": {"code": "rate_limited", "message": "slow"}}
            result = {"type": "error", "error": error, "delivery": "not_forwarded"}
            await server.send(ws, "Reply", {"request_id": data["request_id"], "result": result})

        async with running(Server(refuse)) as session:
            await until(session.events(), Ready)
            with pytest.raises(RequestError) as refused:
                await session.cancel_all_quotes()
            assert (refused.value.code, refused.value.delivery) == ("rate_limited", "not_forwarded")

    asyncio.run(scenario())


def test_a_final_refusal_ends_the_session() -> None:
    async def scenario() -> None:
        server = Server(auth_error="maker_not_registered")
        async with running(server) as session:
            with pytest.raises(SessionError, match="maker_not_registered"):
                await until(session.events(), Ready)
            assert len(server.connections) == 1

    asyncio.run(scenario())


def test_other_login_errors_are_retried() -> None:
    async def scenario() -> None:
        server = Server(auth_error="temporary")
        async with running(server) as session:
            events = session.events()
            await until(events, Disconnected)
            server.auth_error = None
            assert (await until(events, Ready)).epoch == 1

    asyncio.run(scenario())


def test_a_malformed_answer_is_a_lost_connection() -> None:
    class Broken(Server):
        broken = True

        async def send(self, ws: ServerConnection, type: str, data: Any) -> None:
            if type == "Welcome" and self.broken:
                self.broken = False
                data = {}
            await super().send(ws, type, data)

    async def scenario() -> None:
        async with running(Broken()) as session:
            events = session.events()
            assert isinstance(await until(events, Disconnected), Disconnected)
            assert (await until(events, Ready)).epoch == 1

    asyncio.run(scenario())


def test_an_empty_mint_list_means_every_mint() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server, underlying_mints=[], quote_mints=[]) as session:
            await until(session.events(), Ready)
            subscribe = server.sent("Subscribe")[0]
            assert subscribe["underlying_mints"] == subscribe["quote_mints"] == {"type": "all"}

    asyncio.run(scenario())


def test_a_slow_reader_gets_a_gap() -> None:
    async def scenario() -> None:
        async def flood(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            for index in range(50):
                await server.send(ws, "StatsUpdate", {"index": index})
            result = {"type": "done"}
            await server.send(ws, "Reply", {"request_id": data["request_id"], "result": result})

        async with running(Server(flood), buffer=20) as session:
            events = session.events()
            await until(events, Ready)
            await session.request("Flood")
            assert await until(events, Gap) == Gap()
            async for event in events:
                assert isinstance(event, Frame)
                if event.data["index"] == 49:
                    break

    asyncio.run(scenario())


async def ignore(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
    pass


async def acknowledge(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
    await server.reply(ws, data, type="done")


async def refuse_maker_data(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
    error = {"type": "Unauthenticated", "data": {"action": "read_maker_data"}}
    await server.reply(ws, data, type="error", error=error, delivery="not_applicable")


def test_a_request_keeps_the_callers_id() -> None:
    async def scenario() -> None:
        async def quote(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            await server.send(ws, "SwapQuoted", {"request_id": data["request_id"]})

        server = Server(replies={"SwapQuote": quote, "RfqRequest": ignore})
        async with running(server) as session:
            await until(session.events(), Ready)
            swap = SwapRequest(VAULT, SwapDirection.SECOND_TO_MAIN, 5, 50)
            answer = await session.request("SwapQuote", swap.data())
            assert answer.data["request_id"] == swap.request_id
            for _ in range(2):
                with pytest.raises(UnknownOutcome):
                    await session.request("RfqRequest", {"request_id": "mine"}, timeout=0.05)
            waiting = asyncio.create_task(session.request("RfqRequest", {"request_id": "mine"}))
            await asyncio.sleep(0)
            with pytest.raises(ValueError, match="still waiting"):
                await session.request("RfqRequest", {"request_id": "mine"})
            waiting.cancel()

    asyncio.run(scenario())


def test_a_created_rfq_is_an_answer_and_an_event() -> None:
    async def scenario() -> None:
        async def create(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            await server.send(ws, "RfqCreated", {"request_id": data["request_id"], "rfq_id": "r"})
            await acknowledge(server, ws, type, data)

        async with running(Server(create)) as session:
            events = session.events()
            await until(events, Ready)
            assert (await session.request("RfqRequest")).data["rfq_id"] == "r"
            created = await until(events, Frame)
            assert (created.type, created.data["rfq_id"]) == ("RfqCreated", "r")

    asyncio.run(scenario())


def test_messages_over_the_venue_limits_are_not_sent() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server) as session:
            await until(session.events(), Ready)
            with pytest.raises(ValueError, match="at most 50 quotes"):
                await session.batch_quotes([{}] * 51, epoch=1)
            with pytest.raises(ValueError, match="the venue takes 32768"):
                await session.quote({"signature": "x" * 32 * 1024}, epoch=1)
            await session.batch_quotes([{}] * 50, epoch=1)
            await session.request("GetTokens", START)
            assert server.sent("Quote", "BatchQuotes") == [{"quotes": [{}] * 50}]

    asyncio.run(scenario())


@pytest.mark.parametrize("abort", [False, True])
def test_a_quote_on_a_closing_connection_raises_an_sdk_error(abort: bool) -> None:
    async def scenario() -> None:
        async def drop(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            if abort:
                ws.transport.abort()
            else:
                await ws.close(4003)

        async with running(Server(replies={"Quote": drop})) as session:
            events = session.events()
            epoch = (await until(events, Ready)).epoch
            with pytest.raises((NotReady, UnknownOutcome)):
                async with asyncio.timeout(5):
                    while True:
                        await session.quote({}, epoch=epoch)
                        await asyncio.sleep(0)
            assert (await until(events, Ready)).epoch == epoch + 1

    asyncio.run(scenario())


async def stall(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
    await ws.wait_closed()


async def fill(session: Session, patience: float) -> None:
    async with asyncio.timeout(10):
        while True:
            quote = session.quote({"signature": "x" * 32_000}, epoch=1)
            await asyncio.wait_for(quote, patience)


def test_a_stalled_connection_is_dropped(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("acta_maker_sdk.session._WRITE_TIMEOUT", 0.2)

    async def scenario() -> None:
        async with running(Server(replies={"Quote": stall})) as session:
            events = session.events()
            await until(events, Ready)
            with pytest.raises(UnknownOutcome, match="stalled"):
                await fill(session, patience=5)
            await until(events, Disconnected)
            assert (await until(events, Ready)).epoch == 2

    asyncio.run(scenario())


def test_an_impatient_caller_does_not_keep_a_stalled_connection(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    monkeypatch.setattr("acta_maker_sdk.session._WRITE_TIMEOUT", 0.5)

    async def scenario() -> None:
        async with running(Server(replies={"Quote": stall})) as session:
            events = session.events()
            await until(events, Ready)
            with pytest.raises(TimeoutError):
                await fill(session, patience=0.1)
            with pytest.raises(UnknownOutcome):
                await session.request("GetTokens", START, timeout=0.05)
            await until(events, Disconnected)

    asyncio.run(scenario())


def test_a_stalled_session_still_closes(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("acta_maker_sdk.session._CLOSE_TIMEOUT", 0.1)

    async def scenario() -> None:
        async with running(Server(replies={"Quote": stall})) as session:
            await until(session.events(), Ready)
            with pytest.raises(TimeoutError):
                await fill(session, patience=0.1)
            started = time.monotonic()
            await asyncio.wait_for(session.close(), 3)
            assert time.monotonic() - started < 1

    asyncio.run(scenario())


def test_pings_find_a_dead_connection() -> None:
    async def scenario() -> None:
        async def freeze(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            ws.transport.pause_reading()

        server = Server(replies={"Quote": freeze})
        async with running(server, ping_interval=0.1, ping_timeout=0.1) as session:
            events = session.events()
            await until(events, Ready)
            await session.quote({}, epoch=1)
            assert "ping timeout" in (await until(events, Disconnected)).reason

    asyncio.run(scenario())


def test_a_cancelled_caller_leaves_the_session_open() -> None:
    async def scenario() -> None:
        server = Server(replies={"Slow": ignore})
        async with running(server) as session:
            await until(session.events(), Ready)
            for steps in range(8):
                calls = [
                    asyncio.create_task(session.request("Slow")),
                    asyncio.create_task(session.quote({}, epoch=1)),
                ]
                for _ in range(steps):
                    await asyncio.sleep(0)
                for call in calls:
                    call.cancel()
                await asyncio.gather(*calls, return_exceptions=True)
            await session.request("GetTokens", START)
            assert (session.epoch, len(server.connections)) == (1, 1)

    asyncio.run(scenario())


def test_a_cancellation_wins_over_an_answer_in_the_same_step() -> None:
    async def scenario() -> None:
        async with running(Server(replies={"Slow": ignore})) as session:
            await until(session.events(), Ready)
            call = asyncio.create_task(session.request("Slow"))
            await asyncio.sleep(0.05)
            ((answer, _),) = session._pending.values()
            answer.set_result(Frame("Done", {}))
            call.cancel()
            with pytest.raises(asyncio.CancelledError):
                await call

    asyncio.run(scenario())


def test_a_gap_keeps_the_latest_epoch() -> None:
    async def scenario() -> None:
        async def flood(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            for index in range(30):
                await server.send(ws, "StatsUpdate", {"index": index})
            await acknowledge(server, ws, type, data)

        server = Server(flood)
        async with running(server, buffer=20) as session:
            events = session.events()
            await until(events, Ready)
            await server.connections[-1].close()
            async with asyncio.timeout(5):
                while session.epoch != 2:
                    await asyncio.sleep(0.01)
            await session.request("Flood")
            assert await until(events, Gap) == Gap()
            assert await anext(events) == Ready(2)

    asyncio.run(scenario())


def test_subscription_changes_survive_a_reconnect() -> None:
    async def scenario() -> None:
        a, b, c = (str(Pubkey(bytes([byte]) * 32)) for byte in (1, 2, 3))

        async def answer(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            if "refused" in data["channels"]:
                error = {"type": "Generic", "data": {"code": "subscription_scope_too_large"}}
                await server.reply(ws, data, type="error", error=error, delivery="not_applicable")
            else:
                await acknowledge(server, ws, type, data)

        server = Server(acknowledge, replies={"AddChannels": answer})
        mints = [Pubkey.from_string(a), Pubkey.from_string(c)]
        async with running(server, underlying_mints=mints) as session:
            events = session.events()

            async def reconnect() -> dict[str, Any]:
                await server.connections[-1].close()
                await until(events, Ready)
                return server.sent("Subscribe")[-1]

            await until(events, Ready)
            await session.request("AddMints", {"underlying_mints": [b, a], "quote_mints": [b]})
            await session.request("RemoveMints", {"underlying_mints": [c], "quote_mints": []})
            await session.request("AddChannels", {"channels": ["stats", "trades"]})
            await session.request("RemoveChannels", {"channels": ["trades"]})
            with pytest.raises(RequestError):
                await session.request("AddChannels", {"channels": ["refused"]})
            again = await reconnect()
            assert again["channels"] == ["rfqs", "stats"]
            assert (again["shapes"], again["quote_mints"]) == (EVERY_SHAPE, ALL)
            assert again["underlying_mints"]["type"] == "only"
            assert sorted(again["underlying_mints"]["mints"]) == sorted([a, b])
            assert len(server.sent("Unsubscribe")) == 1
            await session.request(
                "Subscribe",
                {
                    "shapes": PHYSICAL_SHAPES.to_wire(),
                    "channels": ["trades"],
                    "underlying_mints": ALL,
                    "quote_mints": {"type": "only", "mints": [c]},
                },
            )
            await session.request("Unsubscribe", {"channels": ["rfqs"]})
            assert await reconnect() == {
                "shapes": {"physical_single": True, "collar": False, "cash": {"type": "none"}},
                "channels": ["stats", "trades"],
                "underlying_mints": ALL,
                "quote_mints": {"type": "only", "mints": [c]},
            }

    asyncio.run(scenario())


def test_a_vault_that_left_its_feed_stays_out_after_a_reconnect() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server, vault=VAULT) as session:
            events = session.events()
            await until(events, Ready)
            await session.request("Unsubscribe", {"channels": ["vaults"]})
            await server.connections[-1].close()
            await until(events, Ready)
            assert len(server.sent("Subscribe")) == 1
            assert server.sent("Unsubscribe") == [{"channels": ["vaults"]}] * 2

    asyncio.run(scenario())


def test_the_third_invalid_signature_in_a_row_ends_the_session() -> None:
    async def scenario() -> None:
        server = Server(auth_error="invalid_signature")
        async with running(server) as session:
            events = session.events()
            await until(events, Disconnected)
            await until(events, Disconnected)
            server.auth_error = None
            await until(events, Ready)
            server.auth_error = "invalid_signature"
            await server.connections[-1].close()
            with pytest.raises(SessionError) as ended:
                await until(events, Ready)
            assert ended.value.code == "invalid_signature"
            assert len(server.connections) == 6

    asyncio.run(scenario())


FINAL = [
    "blacklisted",
    "maker_not_registered",
    "maker_unregistered",
    "operator_mismatch",
    "session_replaced",
    "unsupported_protocol_version",
    "vault_operator_unauthorized",
]


@pytest.mark.parametrize("code", [*FINAL, "version_mismatch"])
def test_a_final_error_ends_a_live_session_with_its_code(code: str) -> None:
    async def scenario() -> None:
        async def end(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            if code == "version_mismatch":
                await server.send(ws, "VersionMismatch", {"message": "too old"})
            else:
                detail = {"code": code, "message": "bye"}
                await server.send(ws, "Error", {"type": "Generic", "data": detail})

        server = Server(replies={"Quote": end})
        async with running(server) as session:
            events = session.events()
            await until(events, Ready)
            await session.quote({}, epoch=1)
            with pytest.raises(SessionError) as ended:
                await until(events, Ready)
            assert ended.value.code == code
            assert ended.value.message == ("too old" if code == "version_mismatch" else "bye")
            assert (session.epoch, len(server.connections)) == (None, 1)

    asyncio.run(scenario())


@pytest.mark.parametrize("error", ["session_expired", "vault_session_invalidated", None])
def test_a_live_session_logs_in_again(error: str | None) -> None:
    async def scenario() -> None:
        async def end(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            if error is None:
                await server.send(ws, "Error", {"type": "ServerShuttingDown"})
            else:
                detail = {"code": error, "message": ""}
                await server.send(ws, "Error", {"type": "Generic", "data": detail})

        async with running(Server(replies={"Quote": end})) as session:
            events = session.events()
            await until(events, Ready)
            await session.quote({}, epoch=1)
            assert (await until(events, Ready)).epoch == 2

    asyncio.run(scenario())


def test_a_live_session_answers_a_new_challenge() -> None:
    async def scenario() -> None:
        async def challenge(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            await server.send(ws, "AuthRequest", {"challenge": CHALLENGE})

        server = Server(replies={"Quote": challenge})
        async with running(server) as session:
            events = session.events()
            await until(events, Ready)
            await session.quote({}, epoch=1)
            async with asyncio.timeout(5):
                async for event in events:
                    if isinstance(event, Frame) and event.type == "AuthSuccess":
                        break
            assert len(server.sent("AuthChallenge")) == 2
            assert session.epoch == 1

    asyncio.run(scenario())


class RemoteSigner:
    def __init__(self) -> None:
        self.calls = 0

    @property
    def pubkey(self) -> Pubkey:
        return KEY.pubkey

    async def sign(self, message: bytes) -> bytes:
        self.calls += 1
        if self.calls == 1:
            raise RuntimeError("the HSM is restarting")
        if self.calls == 2:
            await asyncio.sleep(60)
        return KEY.sign(message)


def test_a_signer_that_hangs_in_a_live_session_ends_the_connection(
    monkeypatch: pytest.MonkeyPatch,
) -> None:
    async def scenario() -> None:
        async def challenge(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            await server.send(ws, "AuthRequest", {"challenge": CHALLENGE})

        signer = RemoteSigner()
        signer.calls = 2
        async with running(Server(replies={"Quote": challenge}), signer=signer) as session:
            events = session.events()
            await until(events, Ready)
            monkeypatch.setattr("acta_maker_sdk.session._SETUP_TIMEOUT", 0.2)
            signer.calls = 1
            await session.quote({}, epoch=1)
            await until(events, Disconnected)
            assert (await until(events, Ready)).epoch == 2

    asyncio.run(scenario())


def test_a_failed_remote_signer_is_retried(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("acta_maker_sdk.session._SETUP_TIMEOUT", 0.3)

    async def scenario() -> None:
        async with running(Server(), signer=RemoteSigner()) as session:
            events = session.events()
            assert "HSM is restarting" in (await until(events, Disconnected)).reason
            await until(events, Disconnected)
            assert (await until(events, Ready)).epoch == 1

    asyncio.run(scenario())


def test_errors_carry_the_action_of_the_rust_sdk() -> None:
    vectors = load("error_actions.json")
    errors = [
        ({"type": "Generic", "data": {"code": code, "message": ""}}, action)
        for code, action in vectors["codes"].items()
    ]
    errors += [(case["error"], case["action"]) for case in vectors["typed"]]
    for error, action in errors:
        assert RequestError(error, "not_forwarded").action == action, error
        assert RequestError(error, "unknown").action is ErrorAction.RECONCILE
    unknown = {"type": "Generic", "data": {"code": "from_a_newer_venue"}}
    assert RequestError(unknown, "not_applicable").action is ErrorAction.STOP


def test_a_refusal_that_may_still_execute_is_an_unknown_outcome() -> None:
    async def scenario() -> None:
        async def refuse(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            error = {"type": "Generic", "data": {"code": "kernel_timeout", "message": ""}}
            await server.reply(ws, data, type="error", error=error, delivery="unknown")

        async with running(Server(refuse)) as session:
            await until(session.events(), Ready)
            with pytest.raises(UnknownOutcome, match="kernel_timeout") as outcome:
                await session.request("SwapSubmit")
            assert isinstance(outcome.value.__cause__, RequestError)
            assert outcome.value.__cause__.code == "kernel_timeout"

    asyncio.run(scenario())


def test_maker_data_reads_the_summary_on_every_connect() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server, data=True) as session:
            events = session.events()
            async for event in events:
                if isinstance(event, Frame) and event.type == "MmSummary":
                    break
            await until(events, Ready)
            await server.connections[-1].close()
            await until(events, Ready)
            login = ["Hello", "StartAuth", "AuthChallenge", "GetMmSummary"]
            assert [type for type, _ in server.received] == login * 2
            assert server.sent("GetMmSummary") == [START, START]

    asyncio.run(scenario())


@pytest.mark.parametrize("data", [False, True])
def test_a_paged_summary_is_completed_from_the_live_lists(data: bool) -> None:
    async def scenario() -> None:
        async def first(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            page = {"request_id": data["request_id"], "next_cursor": "more"}
            await server.send(ws, "MmSummary", page)

        server = Server(replies={"GetMmSummary": first})
        async with running(server, vault=None if data else VAULT, data=data) as session:
            await until(session.events(), Ready)
            assert server.sent("GetMmSummary") == [START]
            assert server.sent("GetMakerPositions") == [OPEN_POSITIONS]
            assert server.sent("GetMyCaps") == [START]
            assert server.sent("GetMyQuotes") == [{**START, "scope": {"type": "live"}}]
            expiries = {"min_expiry_ts": None, "max_expiry_ts": None}
            mints = {"underlying_mints": ALL, "quote_mints": ALL}
            assert server.sent("GetMarketsForMaker") == [{**START, **mints, **expiries}]
            assert len(server.sent("GetTokens")) == 2

    asyncio.run(scenario())


def test_governance_that_cannot_quote_becomes_ready() -> None:
    async def scenario() -> None:
        reads = ("GetMmSummary", "GetActiveRfqs", "GetMyQuotes")
        server = Server(replies={type: refuse_maker_data for type in reads})
        async with running(server, vault=VAULT) as session:
            await until(session.events(), Ready)
            assert len(server.connections) == 1
        async with running(server) as session:
            assert "read_maker_data" in (await until(session.events(), Disconnected)).reason

    asyncio.run(scenario())


def test_nothing_is_sent_before_the_recovery_ends() -> None:
    async def scenario() -> None:
        async with running(Server(replies={"GetActiveRfqs": ignore})) as session:
            async for event in session.events():
                if isinstance(event, Frame) and event.type == "AuthSuccess":
                    break
            await asyncio.sleep(0.05)
            assert session.epoch is None
            with pytest.raises(NotReady):
                await session.quote({}, epoch=0)
            with pytest.raises(NotReady):
                await session.request("GetTokens")

    asyncio.run(scenario())


def test_a_repeated_page_cursor_ends_a_list_request() -> None:
    async def scenario() -> None:
        async def repeat(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            page = {"request_id": data["request_id"], "rows": [1], "next_cursor": "same"}
            await server.send(ws, "Rows", page)

        async with running(Server(repeat)) as session:
            await until(session.events(), Ready)
            with pytest.raises(UnknownOutcome, match="repeated a page cursor"):
                await session.request_all("GetRows", "rows")

    asyncio.run(scenario())


def test_sent_messages_match_the_wire_vectors() -> None:
    async def scenario() -> None:
        wire = load("structures_wire.json")
        quote, replacement = wire["Quote"]["data"], dict(wire["ReplaceQuote"]["data"])
        prices: IndicativePricesResponse = {
            "request_id": "00000000-0000-0000-0000-000000000001",
            "market_pda": MINT,
            "kind": "call",
            "side": "buy",
            "prices": [{"strike": "1", "price": "2"}],
        }
        server = Server(acknowledge, replies={"Quote": ignore, "ReplaceQuote": ignore})
        server.replies |= {"BatchQuotes": ignore, "IndicativePricesResponse": ignore}
        options: dict[str, Any] = {
            "client_name": "bot",
            "client_version": "2",
            "keep_quotes_on_disconnect": True,
        }
        async with running(server, shapes=PHYSICAL_SHAPES, **options) as session:
            await until(session.events(), Ready)
            assert server.received[0] == (
                "Hello",
                {
                    "protocol_version": "1.0.0",
                    "on_disconnect": "keep_quotes",
                    "client_name": "bot",
                    "client_version": "2",
                },
            )
            assert server.sent("Subscribe") == [
                {
                    "shapes": {"physical_single": True, "collar": False, "cash": {"type": "none"}},
                    "channels": ["rfqs"],
                    "underlying_mints": ALL,
                    "quote_mints": ALL,
                }
            ]
            recovery = len(server.received)
            await session.quote(quote, epoch=1)
            replaced = replacement.pop("replaced_order_id")
            await session.replace_quote(replacement, replaced_order_id=replaced, epoch=1)
            await session.batch_quotes([quote], epoch=1)
            await session.send_indicative_prices(prices, epoch=1)
            await session.cancel_quote("rfq")
            await session.cancel_all_quotes(MINT)
            await session.cancel_all_quotes()
            assert server.received[recovery : recovery + 4] == [
                ("Quote", quote),
                ("ReplaceQuote", wire["ReplaceQuote"]["data"]),
                ("BatchQuotes", {"quotes": [quote]}),
                ("IndicativePricesResponse", prices),
            ]
            assert server.sent("CancelQuote") == [{"rfq_id": "rfq"}]
            only = {"type": "only", "value": MINT}
            assert server.sent("CancelAllQuotes") == [{"market_pda": only}, {"market_pda": ALL}]

    asyncio.run(scenario())


def test_recovery_reads_have_the_fields_of_the_wire_vectors() -> None:
    async def scenario() -> None:
        server = Server()
        async with running(server, vault=VAULT) as session:
            await until(session.events(), Ready)
        sent = dict(server.received)
        checked = 0
        for frame in load("paging_wire.json"):
            if frame["type"] in sent:
                assert sent[frame["type"]].keys() == frame["data"].keys(), frame["type"]
                checked += 1
        assert checked >= 4

    asyncio.run(scenario())


def test_an_unusable_configuration_fails_at_once() -> None:
    for url in ("", "beta-api.acta.markets", "ftp://venue", "wss://"):
        with pytest.raises(ValueError, match="URL"):
            Session.maker(url, KEY, KEY.pubkey)
    with pytest.raises(ValueError, match="buffer"):
        Session.maker_data("wss://venue", KEY, KEY.pubkey, buffer=0)
    with pytest.raises(ValueError, match="ping_interval"):
        Session.maker("wss://venue", KEY, KEY.pubkey, ping_interval=0)
    with pytest.raises(ValueError, match="the venue takes 32768"):
        Session.maker("wss://venue", KEY, KEY.pubkey, underlying_mints=[KEY.pubkey] * 1000)
    for limits in ((0, 4, 4), (3, 2, 4), (1, 5, 4), (1, 4, 0), (1, 4, 5)):
        with pytest.raises(ValueError, match="min_legs"):
            CashShapes(*limits)
    assert ALL_SHAPES.to_wire() == EVERY_SHAPE
    assert Shapes(False, True, CashShapes(2, 2, 1)).to_wire() == {
        "physical_single": False,
        "collar": True,
        "cash": {"type": "legs", "min_legs": 2, "max_legs": 2, "max_ratio": 1},
    }


def test_events_need_an_entered_session() -> None:
    async def scenario() -> None:
        with pytest.raises(RuntimeError, match="async with"):
            await anext(Session.maker("wss://venue", KEY, KEY.pubkey).events())

    asyncio.run(scenario())


def test_an_rfq_is_bound_with_the_venues_decimals() -> None:
    async def scenario() -> None:
        rfq = load("structures_wire.json")["RfqBroadcast"]["data"]
        market = rfq["market_descriptor"]
        program, underlying, quote = (
            Pubkey.from_string(market[key])
            for key in ("program_id", "underlying_mint", "quote_mint")
        )
        market["market_pda"] = str(market_pda(program, underlying, quote, market["expiry_ts"]))

        async def tokens(server: Server, ws: ServerConnection, type: str, data: Any) -> None:
            rows = [
                {"mint": market["underlying_mint"], "decimals": 9},
                {"mint": market["quote_mint"], "decimals": 6},
            ]
            page = {"request_id": data["request_id"], "next_cursor": None, "tokens": rows}
            await server.send(ws, "Tokens", page)

        server = Server(replies={"GetTokens": tokens})
        async with running(server, program_id=program) as session:
            await until(session.events(), Ready)
            with pytest.raises(QuoteError, match="market_descriptor"):
                await session.bind_rfq({"rfq_id": "r", "market_pda": market["market_pda"]})
            unknown = {**market, "quote_mint": MINT}
            with pytest.raises(QuoteError, match="not in the venue token list"):
                await session.bind_rfq({**rfq, "market_descriptor": unknown})
            bound = await session.bind_rfq(rfq)
            assert (bound.scale.quote_decimals, bound.scale.underlying_decimals) == (6, 9)

    asyncio.run(scenario())


def test_the_example_bot_survives_a_gap_and_a_lost_connection(
    tmp_path: Path, monkeypatch: pytest.MonkeyPatch, capsys: pytest.CaptureFixture[str]
) -> None:
    keypair = Keypair()
    file = tmp_path / "maker.json"
    file.write_text(json.dumps(list(bytes(keypair))))
    path = Path(__file__).parents[1] / "examples" / "quote.py"
    spec = importlib.util.spec_from_file_location("quote_example", path)
    assert spec is not None and spec.loader is not None
    example = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(example)

    async def scenario() -> None:
        server = Server()
        async with listening(server) as url:
            monkeypatch.setenv("ACTA_URL", url)
            monkeypatch.setenv("ACTA_KEYPAIR", str(file))
            monkeypatch.setenv("ACTA_MAKER_OWNER", str(keypair.pubkey()))
            bot = asyncio.create_task(example.main())
            await sent(server, "GetTokens", 2)
            server.replies["GetMyQuotes"] = ignore
            await server.connections[0].send("unreadable")
            await sent(server, "GetMyQuotes", 2)
            del server.replies["GetMyQuotes"]
            await server.connections[0].close()
            await sent(server, "GetTokens", 4)
            await asyncio.sleep(0.05)
            assert not bot.done()
            bot.cancel()

    asyncio.run(scenario())
    printed = capsys.readouterr().out
    assert "ready, epoch 2" in printed
    assert "skipped:" in printed
    assert "reconnecting:" in printed
