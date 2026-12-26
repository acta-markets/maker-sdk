"""The Solana RPC calls a vault operator needs. Use your own RPC, never data from the venue."""

from __future__ import annotations

import asyncio
import base64
from collections.abc import Mapping, Sequence
from contextlib import suppress
from dataclasses import dataclass
from types import TracebackType
from typing import Any, Protocol, Self

import httpx
from solders.hash import Hash
from solders.instruction import Instruction
from solders.message import Message
from solders.pubkey import Pubkey
from solders.transaction import Transaction

from .orders import Signer, sign_verified

# A node forgets a recent transaction status about 300 slots after it lands.
_STATUS_BLOCKS = 150
_NO_ANSWER = (httpx.HTTPError, ValueError)


class RpcError(RuntimeError):
    """The node refused a call. For a refused transaction, `data` has the error and the logs.

    `signature` is set when `Rpc.send` sent the transaction.
    """

    def __init__(self, method: str, code: int, message: str, data: Any = None) -> None:
        super().__init__(f"rpc {method}: {message}")
        self.code = code
        self.message = message
        self.data = data
        self.signature: str | None = None


class TransactionFailed(RuntimeError):
    """The transaction landed and the program refused it."""

    def __init__(self, signature: str, error: Any) -> None:
        super().__init__(f"{signature}: {error}")
        self.signature = signature
        self.error = error


class TransactionExpired(RuntimeError):
    """The transaction did not land in time and never will."""

    def __init__(self, signature: str) -> None:
        super().__init__(signature)
        self.signature = signature


class TransactionPending(RuntimeError):
    """The timeout passed first. Look `signature` up before you send again: it may still land."""

    def __init__(self, signature: str) -> None:
        super().__init__(signature)
        self.signature = signature


@dataclass(frozen=True)
class Account:
    owner: Pubkey
    data: bytes


class Accounts(Protocol):
    """Reads accounts from a source you trust, never from the venue."""

    async def get(self, addresses: Sequence[Pubkey]) -> list[Account | None]: ...


class Rpc:
    """Reads and sends at `confirmed` commitment.

    `async with` closes its connections at the end. A `client` you pass in stays open.
    """

    def __init__(self, url: str, *, client: httpx.AsyncClient | None = None) -> None:
        self._url = url
        self._owns_client = client is None
        self._client = client or httpx.AsyncClient(
            timeout=10,
            limits=httpx.Limits(
                max_connections=100, max_keepalive_connections=20, keepalive_expiry=60
            ),
        )

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        if self._owns_client:
            await self._client.aclose()

    async def get(self, addresses: Sequence[Pubkey]) -> list[Account | None]:
        if not addresses:
            return []
        keys = [str(address) for address in addresses]
        found = (await self._call("getMultipleAccounts", keys, encoding="base64"))["value"]
        if len(found) != len(addresses):
            raise RuntimeError("rpc returned the wrong number of accounts")
        return [account and _account(account) for account in found]

    async def program_accounts(
        self, program: Pubkey, size: int, fields: Mapping[int, bytes]
    ) -> list[Account]:
        """The program's accounts of `size` bytes that hold these bytes at these offsets."""
        filters: list[dict[str, Any]] = [{"dataSize": size}]
        for offset, value in fields.items():
            encoded = base64.b64encode(value).decode()
            filters.append({"memcmp": {"offset": offset, "bytes": encoded, "encoding": "base64"}})
        found = await self._call(
            "getProgramAccounts", str(program), encoding="base64", filters=filters
        )
        return [_account(entry["account"]) for entry in found]

    async def token_supply(self, mint: Pubkey) -> int:
        return int((await self._call("getTokenSupply", str(mint)))["value"]["amount"])

    async def send(
        self, instructions: Sequence[Instruction], signer: Signer, *, timeout: float = 120
    ) -> str:
        """Send one transaction that `signer` pays for, and wait until it is confirmed.

        A transaction lands or expires in about a minute. If the node cannot tell which within
        `timeout` seconds, this raises `TransactionPending`.
        """
        latest = (await self._call("getLatestBlockhash"))["value"]
        message = Message.new_with_blockhash(
            instructions, signer.pubkey, Hash.from_string(latest["blockhash"])
        )
        signed = Transaction.populate(message, [await sign_verified(signer, bytes(message))])
        signature = str(signed.signatures[0])
        try:
            async with asyncio.timeout(timeout):
                # Without an answer, the node may have the transaction.
                with suppress(*_NO_ANSWER):
                    await self._call(
                        "sendTransaction",
                        base64.b64encode(bytes(signed)).decode(),
                        encoding="base64",
                        preflightCommitment="confirmed",
                    )
                while not await self._confirmed(signature, latest["lastValidBlockHeight"]):
                    await asyncio.sleep(1)
        except RpcError as error:
            error.signature = signature
            raise
        except TimeoutError:
            raise TransactionPending(signature) from None
        return signature

    async def _confirmed(self, signature: str, last_valid: int) -> bool:
        try:
            # The height comes first: a status read after the last valid block is final.
            height = await self._call("getBlockHeight")
            [status] = (
                await self._call(
                    "getSignatureStatuses",
                    [signature],
                    searchTransactionHistory=height > last_valid + _STATUS_BLOCKS,
                )
            )["value"]
        except (*_NO_ANSWER, RpcError):
            return False
        if status is None:
            if height > last_valid:
                raise TransactionExpired(signature)
            return False
        if status["err"] is not None:
            raise TransactionFailed(signature, status["err"])
        return status["confirmationStatus"] in ("confirmed", "finalized")

    async def _call(self, method: str, *params: Any, **options: Any) -> Any:
        options = {"commitment": "confirmed", **options}
        body = {"jsonrpc": "2.0", "id": 1, "method": method, "params": [*params, options]}
        response = await self._client.post(self._url, json=body)
        try:
            answer = response.json()
        except ValueError:
            response.raise_for_status()
            raise
        error = answer.get("error") if isinstance(answer, dict) else None
        if isinstance(error, dict):
            code, message = error.get("code", 0), error.get("message", "")
            raise RpcError(method, code, message, error.get("data"))
        response.raise_for_status()
        if not isinstance(answer, dict) or "result" not in answer:
            raise ValueError(f"rpc {method}: not a JSON-RPC answer")
        return answer["result"]


def _account(value: Any) -> Account:
    return Account(Pubkey.from_string(value["owner"]), base64.b64decode(value["data"][0]))
