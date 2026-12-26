"""Order ids and login challenges: the bytes a maker signs."""

from __future__ import annotations

import hashlib
import json
import re
from collections.abc import Awaitable
from dataclasses import dataclass
from datetime import datetime
from pathlib import Path
from typing import Protocol

from solders.keypair import Keypair
from solders.pubkey import Pubkey
from solders.signature import Signature

from .terms import ChainTerms, PositionType

ACTA_PROGRAM_ID = Pubkey.from_string("33Ezs5eoa16QyPW8wifnyz2nCyMEcq2crqkVBNjnTE8U")

_AUTH_PREFIX = "Acta RFQ Authentication\n\nSign this message to authenticate your wallet.\n\n"
_NONCE_AND_TIME = re.compile(
    r"Nonce: [0-9a-f]{64}\nIssued At: ([0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2})Z\n"
)


class SigningError(ValueError):
    """A signer or the message it was asked to sign cannot be trusted."""


class Signer(Protocol):
    """Signs with one Ed25519 key. Return an awaitable for a remote signer."""

    @property
    def pubkey(self) -> Pubkey: ...

    def sign(self, message: bytes) -> bytes | Awaitable[bytes]: ...


class KeypairSigner:
    def __init__(self, keypair: Keypair) -> None:
        self._keypair = keypair
        self._pubkey = keypair.pubkey()

    @classmethod
    def from_file(cls, path: str | Path) -> KeypairSigner:
        """A 64-byte Solana keypair JSON file."""
        return cls(Keypair.from_bytes(bytes(json.loads(Path(path).read_text()))))

    @property
    def pubkey(self) -> Pubkey:
        return self._pubkey

    def sign(self, message: bytes) -> bytes:
        return bytes(self._keypair.sign_message(message))


async def sign_verified(signer: Signer, message: bytes) -> Signature:
    """Sign, then check the signature against the signer's own key."""
    try:
        result = signer.sign(message)
        signature = Signature.from_bytes(result if isinstance(result, bytes) else await result)
    except Exception as error:
        raise SigningError(f"the signer failed: {error!r}") from error
    if not signature.verify(signer.pubkey, message):
        raise SigningError("the signer returned a signature for a different key or message")
    return signature


@dataclass(frozen=True)
class Order:
    """The fields an order id commits to."""

    program_id: Pubkey
    is_taker_buy: bool
    terms: ChainTerms
    market: Pubkey
    quantity: int
    gross_price: int
    valid_until: int
    maker: Pubkey
    taker: Pubkey
    nonce: int

    def preimage(self) -> bytes:
        terms = self.terms
        parts = [
            b"ACTA",
            bytes(8),
            bytes(self.program_id),
            bytes([self.is_taker_buy, terms.position_type]),
            bytes(self.market),
            *(
                value.to_bytes(8, "little")
                for value in (terms.strike, self.quantity, self.gross_price, self.valid_until)
            ),
            bytes(self.maker),
            bytes(self.taker),
            self.nonce.to_bytes(8, "little"),
        ]
        if terms.position_type in (PositionType.STRUCTURE, PositionType.COLLAR):
            parts += [terms.legs, bytes([terms.payer])]
        return b"".join(parts)

    def order_id(self) -> bytes:
        return hashlib.sha256(self.preimage()).digest()


def check_maker_challenge(challenge: str) -> None:
    """Refuse to sign anything but a canonical maker login challenge."""
    _check_challenge(challenge, _AUTH_PREFIX, "")


def check_vault_challenge(challenge: str, operator: Pubkey, vault: Pubkey) -> None:
    """Refuse to sign anything but this operator's login to this vault."""
    _check_challenge(challenge, f"{_AUTH_PREFIX}Wallet: {operator}\n", f"\nVault: {vault}")


def _check_challenge(challenge: str, prefix: str, suffix: str) -> None:
    if challenge.startswith(prefix) and challenge.endswith(suffix):
        body = challenge[len(prefix) : len(challenge) - len(suffix)]
        match = _NONCE_AND_TIME.fullmatch(body)
        if match is not None:
            try:
                datetime.strptime(match[1], "%Y-%m-%dT%H:%M:%S")
            except ValueError:
                pass
            else:
                return
    raise SigningError("invalid authentication challenge")
