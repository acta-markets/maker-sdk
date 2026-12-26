import asyncio
import base64
import json
from collections.abc import Callable
from typing import Any

import httpx
import pytest
from solders.instruction import Instruction
from solders.keypair import Keypair
from solders.pubkey import Pubkey
from solders.signature import Signature
from solders.transaction import Transaction
from test_vectors import key

from acta_maker_sdk.orders import KeypairSigner
from acta_maker_sdk.rpc import (
    Rpc,
    RpcError,
    TransactionExpired,
    TransactionFailed,
    TransactionPending,
)

BLOCKHASH = str(key(8))
SIGNER = KeypairSigner(Keypair())
PROCESSED = {"err": None, "confirmationStatus": "processed"}
CONFIRMED = {"err": None, "confirmationStatus": "confirmed"}


def check_params(method: str, params: list[Any]) -> None:
    """Raise if a Solana node refuses these parameters."""
    *positional, config = params
    assert isinstance(config, dict)
    match method, positional:
        case "getMultipleAccounts", [list(keys)]:
            assert len([Pubkey.from_string(address) for address in keys]) <= 100
        case "getProgramAccounts" | "getTokenSupply", [str(address)]:
            Pubkey.from_string(address)
        case "getLatestBlockhash" | "getBlockHeight", []:
            pass
        case "sendTransaction", [str(encoded)]:
            assert config["encoding"] == "base64"
            Transaction.from_bytes(base64.b64decode(encoded)).verify()
        case "getSignatureStatuses", [list(signatures)]:
            assert len([Signature.from_string(signature) for signature in signatures]) <= 256
            assert isinstance(config["searchTransactionHistory"], bool)
        case _:
            raise AssertionError(f"{method} does not take {params}")


class Node:
    """Answers each call from a list, repeating the last one, and refuses invalid parameters."""

    def __init__(self, **answers: list[Any]) -> None:
        self.answers = answers
        self.calls: list[tuple[str, list[Any]]] = []
        self.rpc = Rpc(
            "http://rpc", client=httpx.AsyncClient(transport=httpx.MockTransport(self._handle))
        )

    def params(self, method: str) -> list[list[Any]]:
        return [params for name, params in self.calls if name == method]

    def _handle(self, request: httpx.Request) -> httpx.Response:
        body = json.loads(request.content)
        method, params = body["method"], body["params"]
        self.calls.append((method, params))
        try:
            check_params(method, params)
        except Exception as error:
            return refusal(-32602, f"Invalid params: {error!r}")
        answers = self.answers[method]
        answer = answers.pop(0) if len(answers) > 1 else answers[0]
        if isinstance(answer, httpx.Response):
            return answer
        if isinstance(answer, Exception):
            raise answer
        return httpx.Response(200, json={"jsonrpc": "2.0", "id": 1, "result": answer})


def refusal(code: int, message: str, data: Any = None) -> httpx.Response:
    error = {"code": code, "message": message, "data": data}
    return httpx.Response(200, json={"jsonrpc": "2.0", "id": 1, "error": error})


def sending(statuses: list[Any], *heights: Any, sent: Any = "") -> Node:
    return Node(
        getLatestBlockhash=[{"value": {"blockhash": BLOCKHASH, "lastValidBlockHeight": 10}}],
        sendTransaction=[sent],
        getBlockHeight=list(heights) or [5],
        getSignatureStatuses=[
            status if isinstance(status, httpx.Response) else {"value": [status]}
            for status in statuses
        ],
    )


def send(node: Node, timeout: float = 5) -> str:
    instruction = Instruction(key(5), b"\x01", [])
    return asyncio.run(node.rpc.send([instruction], SIGNER, timeout=timeout))


def sent_signature(node: Node) -> str:
    [[encoded, _]] = node.params("sendTransaction")
    return str(Transaction.from_bytes(base64.b64decode(encoded)).signatures[0])


@pytest.fixture
def no_wait(monkeypatch: pytest.MonkeyPatch) -> None:
    sleep = asyncio.sleep
    monkeypatch.setattr(asyncio, "sleep", lambda _: sleep(0))


@pytest.mark.usefixtures("no_wait")
def test_send_signs_and_waits_for_confirmation() -> None:
    node = sending([None, PROCESSED, CONFIRMED])
    assert send(node) == sent_signature(node)
    [[encoded, _]] = node.params("sendTransaction")
    transaction = Transaction.from_bytes(base64.b64decode(encoded))
    assert transaction.message.account_keys[0] == SIGNER.pubkey
    assert str(transaction.message.recent_blockhash) == BLOCKHASH
    statuses = node.params("getSignatureStatuses")
    assert len(statuses) == 3
    for signatures, config in statuses:
        assert signatures == [sent_signature(node)]
        assert config["searchTransactionHistory"] is False

    node = sending([{"err": {"Custom": 7}, "confirmationStatus": "confirmed"}])
    with pytest.raises(TransactionFailed, match="Custom") as failed:
        send(node)
    assert (failed.value.signature, failed.value.error) == (sent_signature(node), {"Custom": 7})
    node = sending([None], 11)
    with pytest.raises(TransactionExpired) as expired:
        send(node)
    assert expired.value.signature == sent_signature(node)
    node = sending([PROCESSED, CONFIRMED], 11)
    assert send(node) == sent_signature(node)
    node = sending([None, CONFIRMED], 10)
    assert send(node) == sent_signature(node)
    node = sending([{"err": None, "confirmationStatus": "finalized"}])
    assert send(node) == sent_signature(node)


LOST: list[Callable[[], Any]] = [
    lambda: httpx.Response(429),
    lambda: httpx.Response(504, text="gateway"),
    lambda: httpx.Response(200, text="<html>"),
    lambda: httpx.Response(200, json={"error": "try later"}),
]


@pytest.mark.usefixtures("no_wait")
@pytest.mark.parametrize("lost", LOST)
def test_a_lost_answer_does_not_end_the_wait(lost: Callable[[], Any]) -> None:
    for node in (
        sending([CONFIRMED], sent=lost()),
        sending([CONFIRMED], sent=httpx.ReadTimeout("late")),
        sending([CONFIRMED], lost(), 5),
        sending([CONFIRMED], httpx.ConnectError("down"), 5),
        sending([lost(), CONFIRMED]),
        sending([refusal(-32005, "Node is behind"), CONFIRMED]),
    ):
        assert send(node) == sent_signature(node)
        assert len(node.params("sendTransaction")) == 1
    node = sending([lost(), None], 11)
    with pytest.raises(TransactionExpired):
        send(node)


@pytest.mark.usefixtures("no_wait")
def test_a_long_outage_reads_the_status_from_history() -> None:
    node = sending([CONFIRMED], httpx.Response(502), 200)
    assert send(node) == sent_signature(node)
    [[_, config]] = node.params("getSignatureStatuses")
    assert config["searchTransactionHistory"] is True


def test_an_answer_that_skips_accounts_is_refused() -> None:
    node = Node(getMultipleAccounts=[{"value": [None]}])
    with pytest.raises(RuntimeError, match="wrong number of accounts"):
        asyncio.run(node.rpc.get([key(1), key(2)]))


def test_a_timeout_carries_the_signature() -> None:
    node = sending([None])
    with pytest.raises(TransactionPending) as pending:
        send(node, timeout=0.01)
    assert pending.value.signature == sent_signature(node)


def test_a_refusal_keeps_its_code_and_logs() -> None:
    logs = {"err": {"InstructionError": [0, {"Custom": 7}]}, "logs": ["Program log: no"]}
    node = sending([None], sent=refusal(-32002, "simulation failed", logs))
    with pytest.raises(RpcError, match="sendTransaction: simulation failed") as refused:
        send(node)
    error = refused.value
    assert (error.code, error.message, error.data) == (-32002, "simulation failed", logs)
    assert error.signature == sent_signature(node)
    assert not node.params("getSignatureStatuses")


def test_program_accounts_filter_by_size_and_bytes() -> None:
    account = {"owner": str(key(5)), "data": [base64.b64encode(b"abc").decode(), "base64"]}
    node = Node(getProgramAccounts=[[{"pubkey": "x", "account": account}]])
    [found] = asyncio.run(node.rpc.program_accounts(key(5), 344, {40: b"\x01\x02"}))
    assert found.data == b"abc"
    [[program, options]] = node.params("getProgramAccounts")
    assert program == str(key(5))
    assert options["filters"] == [
        {"dataSize": 344},
        {"memcmp": {"offset": 40, "bytes": "AQI=", "encoding": "base64"}},
    ]


def test_reads_send_valid_parameters() -> None:
    account = {"owner": str(key(5)), "data": [base64.b64encode(b"abc").decode(), "base64"]}
    node = Node(
        getMultipleAccounts=[{"value": [account, None]}],
        getTokenSupply=[{"value": {"amount": "100"}}],
    )

    async def read() -> None:
        [found, missing] = await node.rpc.get([key(1), key(2)])
        assert found is not None and found.data == b"abc" and missing is None
        assert await node.rpc.get([]) == []
        assert await node.rpc.token_supply(key(3)) == 100

    asyncio.run(read())


def test_the_rpc_closes_only_what_it_opened() -> None:
    async def scenario() -> None:
        async with Rpc("http://rpc") as rpc:
            pass
        assert rpc._client.is_closed
        async with httpx.AsyncClient() as mine:
            async with Rpc("http://rpc", client=mine):
                pass
            assert not mine.is_closed

    asyncio.run(scenario())


def test_the_connection_outlives_a_quiet_minute() -> None:
    transport = Rpc("http://rpc")._client._transport
    assert isinstance(transport, httpx.AsyncHTTPTransport)
    assert transport._pool._keepalive_expiry == 60
