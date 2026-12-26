"""Trades a vault takes: check the transaction the venue serves, then sign it.

The venue builds the transaction and pays for it. `VaultTrader` rebuilds the open from the trade
you agreed and from accounts read over your own RPC, and signs only an exact match.
"""

from __future__ import annotations

import base64
import time
from collections.abc import Mapping, Sequence
from dataclasses import dataclass, field
from typing import Any

from solders.instruction import AccountMeta, Instruction
from solders.message import MessageV0, to_bytes_versioned
from solders.pubkey import Pubkey
from solders.signature import Signature
from solders.transaction import VersionedTransaction

from .chain import (
    ASSOCIATED_TOKEN_PROGRAM,
    SYSTEM_PROGRAM,
    TOKEN_2022_PROGRAM,
    TOKEN_PROGRAM,
    maker_pda,
    position_pda,
    token_account,
)
from .orders import ACTA_PROGRAM_ID, Order, Signer, sign_verified
from .quote import market_pda
from .rpc import Account, Accounts
from .terms import Open, PositionType, Terms

COMPUTE_BUDGET_PROGRAM = Pubkey.from_string("ComputeBudget111111111111111111111111111111")
ED25519_PROGRAM = Pubkey.from_string("Ed25519SigVerify111111111111111111111111111")
INSTRUCTIONS_SYSVAR = Pubkey.from_string("Sysvar1nstructions1111111111111111111111111")
LOOKUP_TABLE_PROGRAM = Pubkey.from_string("AddressLookupTab1e1111111111111111111111111")

_SELL = 41
_BETWEEN_VAULTS = 61
_BUY_FROM_MAKER = 82
_ED25519_HEADER = bytes([1, 0, 48, 0, 255, 255, 16, 0, 255, 255, 112, 0, 32, 0, 255, 255])
_LOOKUP_TABLE_HEADER = 56
_MAX_WIRE_BYTES = 1232


class VerificationError(ValueError):
    """The served transaction is not the agreed trade. Do not sign it."""


@dataclass(frozen=True)
class Maker:
    """An external maker and the key that signs its quotes."""

    owner: Pubkey
    quote_signer: Pubkey

    @classmethod
    def from_account(cls, account: Account | None, program_id: Pubkey = ACTA_PROGRAM_ID) -> Maker:
        data = _program_data(account, program_id, discriminator=2, length=328)
        return cls(_key(data, 4), _key(data, 36))


@dataclass(frozen=True)
class Staging:
    """What the vault holds between the two halves of a staged swap. `amount` is 0 when empty."""

    generation: int = 0
    mint: Pubkey | None = None
    amount: int = 0


@dataclass(frozen=True)
class Vault:
    """The parts of a vault account that a trade depends on."""

    vault_id: bytes
    delegate: Pubkey
    main_mint: Pubkey
    second_mint: Pubkey
    share_mint: Pubkey
    main_token_program: Pubkey
    second_token_program: Pubkey
    program_id: Pubkey = ACTA_PROGRAM_ID
    staging: Staging = Staging()
    address: Pubkey = field(init=False)

    def __post_init__(self) -> None:
        address = _pda(self.program_id, b"vault", self.vault_id)
        object.__setattr__(self, "address", address)

    @classmethod
    def from_account(
        cls, address: Pubkey, account: Account | None, program_id: Pubkey = ACTA_PROGRAM_ID
    ) -> Vault:
        data = _vault_data(account, program_id)
        programs = {0: TOKEN_PROGRAM, 1: TOKEN_2022_PROGRAM}
        if data[402] not in programs or data[403] not in programs:
            raise VerificationError("vault has an unknown token program")
        vault = cls(
            vault_id=data[16:48],
            delegate=_key(data, 144),
            main_mint=_key(data, 176),
            second_mint=_key(data, 208),
            share_mint=_key(data, 240),
            main_token_program=programs[data[402]],
            second_token_program=programs[data[403]],
            program_id=program_id,
            staging=_staging(data),
        )
        if vault.address != address:
            raise VerificationError("vault account does not match its address")
        return vault

    @property
    def _stake(self) -> Pubkey:
        authority = _pda(self.program_id, b"manager_stake", bytes(self.address))
        return token_account(authority, self.share_mint, TOKEN_PROGRAM)

    def _asset(self, mint: Pubkey) -> _Asset:
        if mint == self.main_mint:
            return _Asset(mint, self.main_token_program)
        if mint == self.second_mint:
            return _Asset(mint, self.second_token_program)
        raise VerificationError("the market's mints are not the vault's")


@dataclass(frozen=True)
class _Asset:
    mint: Pubkey
    program: Pubkey

    def held_by(self, owner: Pubkey) -> Pubkey:
        return token_account(owner, self.mint, self.program)


@dataclass(frozen=True)
class VaultTrade:
    """What you agreed: your RFQ's market, terms and quantity, and the quote you accepted.

    `price` is the quote's signed price with nine decimals: positive when you pay the maker,
    negative when the maker pays you. All numbers are integers; the wire sends some as strings.
    """

    underlying_mint: Pubkey
    quote_mint: Pubkey
    expiry_ts: int
    terms: Terms
    quantity: int
    price: int
    valid_until: int
    nonce: int


@dataclass(frozen=True)
class _Opening:
    order_id: bytes
    instruction: Instruction
    token_accounts: list[Instruction]


@dataclass(frozen=True)
class VerifiedTransaction:
    """A served transaction that matched the trade."""

    _transaction: VersionedTransaction
    _operator: Pubkey

    async def sign(self, signer: Signer) -> str:
        """Fill the operator's signature. The venue adds its own and submits."""
        if signer.pubkey != self._operator:
            raise VerificationError("the signer is not the operator the transaction names")
        message = self._transaction.message
        signature = await sign_verified(signer, to_bytes_versioned(message))
        signatures = list(self._transaction.signatures)
        signatures[list(message.account_keys).index(self._operator)] = signature
        signed = VersionedTransaction.populate(message, signatures)
        return base64.b64encode(bytes(signed)).decode()


class VaultTrader:
    """Verifies and signs the trades one vault takes, as its operator."""

    def __init__(
        self,
        accounts: Accounts,
        signer: Signer,
        vault: Pubkey,
        *,
        max_compute_units: int = 600_000,
        max_compute_unit_price: int = 50_000,
        program_id: Pubkey = ACTA_PROGRAM_ID,
    ) -> None:
        self._accounts = accounts
        self._signer = signer
        self._vault = vault
        self._max_units = max_compute_units
        self._max_unit_price = max_compute_unit_price
        self._program_id = program_id

    async def sign(
        self, trade: VaultTrade, maker_owner: Pubkey, served: Mapping[str, Any]
    ) -> dict[str, str]:
        """Check a `SponsoredTxToSign` frame's data. Returns `SubmitSignedSponsoredTx` data."""
        program = self._program_id
        table_keys = lookup_table_keys(served["tx_base64"])
        config, vault, counterparty, maker, *tables = await self._accounts.get(
            [
                _pda(program, b"global_config"),
                self._vault,
                maker_owner,
                maker_pda(maker_owner, program),
                *table_keys,
            ]
        )
        other: Maker | Vault
        if counterparty is not None and counterparty.owner == program:
            other = Vault.from_account(maker_owner, counterparty, program)
        else:
            other = Maker.from_account(maker, program)
            if other.owner != maker_owner:
                raise VerificationError("maker account does not match its owner")
        verified = verify_vault_open(
            served,
            trade,
            keeper=hot_authority(config, program),
            operator=self._signer.pubkey,
            vault=Vault.from_account(self._vault, vault, program),
            counterparty=other,
            tables={
                key: lookup_table_addresses(table)
                for key, table in zip(table_keys, tables, strict=True)
            },
            max_compute_units=self._max_units,
            max_compute_unit_price=self._max_unit_price,
        )
        if int(served["signature_deadline_at"]) <= time.time():
            raise VerificationError("the signature deadline has passed")
        return {
            "order_id": served["order_id"],
            "tx_base64": await verified.sign(self._signer),
        }


def hot_authority(account: Account | None, program_id: Pubkey = ACTA_PROGRAM_ID) -> Pubkey:
    """The key that pays for and co-signs opens, from the program's global config."""
    data = _program_data(account, program_id, discriminator=6, length=296)
    if data[3] > 1 or any(data[4:8]) or not any(data[8:40]):
        raise VerificationError("the program config has an unknown state; update the SDK")
    return _key(data, 8)


def lookup_table_keys(tx_base64: str) -> list[Pubkey]:
    return [table.account_key for table in _decode(tx_base64)[1].address_table_lookups]


def lookup_table_addresses(account: Account | None) -> list[Pubkey]:
    if account is None or account.owner != LOOKUP_TABLE_PROGRAM:
        raise VerificationError("a lookup table is missing")
    data = account.data
    size = len(data) - _LOOKUP_TABLE_HEADER
    if data[:4] != bytes([1, 0, 0, 0]) or size < 0 or size % 32:
        raise VerificationError("a lookup table is malformed")
    if data[4:12] != bytes([255]) * 8:
        raise VerificationError("a lookup table is deactivated")
    return [_key(data, at) for at in range(_LOOKUP_TABLE_HEADER, len(data), 32)]


def verify_vault_open(
    served: Mapping[str, Any],
    trade: VaultTrade,
    *,
    keeper: Pubkey,
    operator: Pubkey,
    vault: Vault,
    counterparty: Maker | Vault,
    tables: Mapping[Pubkey, Sequence[Pubkey]],
    max_compute_units: int,
    max_compute_unit_price: int,
) -> VerifiedTransaction:
    """Check that a served transaction opens exactly this trade and does nothing else."""
    transaction, message = _decode(served["tx_base64"])
    if not any(
        lookup.writable_indexes or lookup.readonly_indexes
        for lookup in message.address_table_lookups
    ):
        raise VerificationError("the transaction does not use a lookup table")
    if len(bytes(transaction)) > _MAX_WIRE_BYTES:
        raise VerificationError("the transaction is too large to land")
    keys = _resolve_keys(message, tables)
    opening = _build_open(trade, keeper, operator, vault, counterparty)
    if opening.order_id.hex() != served["order_id"]:
        raise VerificationError("the transaction is served for a different order")
    signer = counterparty.quote_signer if isinstance(counterparty, Maker) else counterparty.delegate
    found = [ix.data for ix in message.instructions]
    if len(found) != len(opening.token_accounts) + 4:
        raise VerificationError("unexpected number of instructions")
    expected = [
        _compute_budget(found[0], tag=2, size=4, low=1, high=min(max_compute_units, 1_400_000)),
        _compute_budget(found[1], tag=3, size=8, low=0, high=max_compute_unit_price),
        *opening.token_accounts,
        _quote_signature(found[-2], signer, opening.order_id),
        opening.instruction,
    ]
    fixed = {keeper, operator, *(ix.program_id for ix in expected)}
    for create in opening.token_accounts:
        account, position = create.accounts[1].pubkey, create.accounts[2].pubkey
        fixed |= {account, position}
    if not fixed <= set(message.account_keys):
        raise VerificationError("a fixed account is loaded from a lookup table")
    _require_exact(message, keys, keeper, expected)
    return VerifiedTransaction(transaction, operator)


def _decode(tx_base64: str) -> tuple[VersionedTransaction, MessageV0]:
    try:
        raw = base64.b64decode(tx_base64, validate=True)
        transaction = VersionedTransaction.from_bytes(raw)
        transaction.sanitize()
    except Exception as error:
        raise VerificationError(f"malformed transaction: {error}") from error
    message = transaction.message
    if bytes(transaction) != raw or not isinstance(message, MessageV0):
        raise VerificationError("not a canonical version 0 transaction")
    return transaction, message


def _resolve_keys(
    message: MessageV0, tables: Mapping[Pubkey, Sequence[Pubkey]]
) -> list[tuple[Pubkey, bool, bool]]:
    """Every account the message names, with its signer and writable flags."""
    header = message.header
    signers = header.num_required_signatures
    static = list(message.account_keys)
    keys = [
        (
            key,
            index < signers,
            index < signers - header.num_readonly_signed_accounts
            or signers <= index < len(static) - header.num_readonly_unsigned_accounts,
        )
        for index, key in enumerate(static)
    ]
    for writable in (True, False):
        for lookup in message.address_table_lookups:
            table = tables.get(lookup.account_key)
            if table is None:
                raise VerificationError(f"missing lookup table {lookup.account_key}")
            for index in lookup.writable_indexes if writable else lookup.readonly_indexes:
                if index >= len(table):
                    raise VerificationError("a lookup table index is out of range")
                keys.append((table[index], False, writable))
    if len({key for key, _, _ in keys}) != len(keys):
        raise VerificationError("an account is named twice")
    return keys


def _require_exact(
    message: MessageV0,
    keys: list[tuple[Pubkey, bool, bool]],
    payer: Pubkey,
    expected: list[Instruction],
) -> None:
    wanted = {payer: (True, True)}
    for ix in expected:
        for meta in (AccountMeta(ix.program_id, False, False), *ix.accounts):
            signer, writable = wanted.get(meta.pubkey, (False, False))
            wanted[meta.pubkey] = (signer or meta.is_signer, writable or meta.is_writable)
    if keys[0][0] != payer:
        raise VerificationError("another key pays the fee")
    if {key: (signer, writable) for key, signer, writable in keys} != wanted:
        raise VerificationError("the transaction's accounts or permissions differ")
    for index, (served, want) in enumerate(zip(message.instructions, expected, strict=True)):
        used = [served.program_id_index, *served.accounts]
        if max(used) >= len(keys) or [keys[at][0] for at in used] != [
            want.program_id,
            *(meta.pubkey for meta in want.accounts),
        ]:
            raise VerificationError(f"instruction {index} names different accounts")
        if served.data != want.data:
            raise VerificationError(f"instruction {index} has different data")


def _compute_budget(data: bytes, *, tag: int, size: int, low: int, high: int) -> Instruction:
    value = int.from_bytes(data[1:], "little")
    if len(data) != 1 + size or data[0] != tag or not low <= value <= high:
        raise VerificationError("the compute budget is outside your limits")
    return Instruction(COMPUTE_BUDGET_PROGRAM, data, [])


def _quote_signature(data: bytes, signer: Pubkey, order_id: bytes) -> Instruction:
    signature = data[48:112]
    if (
        len(data) != 144
        or data != _ED25519_HEADER + bytes(signer) + signature + order_id
        or not Signature.from_bytes(signature).verify(signer, order_id)
    ):
        raise VerificationError("the maker's quote signature is missing or invalid")
    return Instruction(ED25519_PROGRAM, data, [])


def _build_open(
    trade: VaultTrade,
    keeper: Pubkey,
    operator: Pubkey,
    vault: Vault,
    counterparty: Maker | Vault,
) -> _Opening:
    program = vault.program_id
    opened = trade.terms.open(trade.price)
    if trade.quantity <= 0 or not 0 < trade.valid_until <= trade.expiry_ts:
        raise VerificationError("the trade needs a quantity and a quote valid before expiry")
    underlying, quote = vault._asset(trade.underlying_mint), vault._asset(trade.quote_mint)
    if underlying == quote:
        raise VerificationError("the market's mints are not the vault's")
    market = market_pda(program, underlying.mint, quote.mint, trade.expiry_ts)
    maker = counterparty.owner if isinstance(counterparty, Maker) else counterparty.address
    order_id = Order(
        program_id=program,
        is_taker_buy=opened.taker_is_holder,
        terms=opened.chain,
        market=market,
        quantity=trade.quantity,
        gross_price=opened.price,
        valid_until=trade.valid_until,
        maker=maker,
        taker=vault.address,
        nonce=trade.nonce,
    ).order_id()
    position = position_pda(order_id, program)
    config = _pda(program, b"config", bytes(quote.mint))
    kind = opened.chain.position_type
    held_in_quote = kind in (PositionType.CASH_SECURED_PUT, PositionType.STRUCTURE)
    collateral = quote if held_in_quote else underlying
    held = [collateral, quote] if kind is PositionType.COLLAR else [collateral]

    args = _open_args(trade, opened, order_id)
    middle: list[AccountMeta]
    stakes = [vault]
    custody = maker_pda(maker, program)
    if isinstance(counterparty, Vault):
        if (
            counterparty.address == vault.address
            or counterparty.program_id != program
            or counterparty._asset(underlying.mint) != underlying
            or counterparty._asset(quote.mint) != quote
        ):
            raise VerificationError("the vaults do not trade the same pair")
        buys = opened.taker_is_holder
        writer, holder = (counterparty, vault) if buys else (vault, counterparty)
        opcode, args = _BETWEEN_VAULTS, args + bytes([buys])
        middle = [
            *_vault_balances(writer),
            _writable(holder.address),
            _writable(quote.held_by(holder.address)),
        ]
        stakes = [writer, holder]
    elif opened.taker_is_holder:
        opcode = _BUY_FROM_MAKER
        middle = [
            _writable(vault.address),
            _writable(quote.held_by(vault.address)),
            _readonly(custody),
            _writable(underlying.held_by(custody)),
            _writable(quote.held_by(custody)),
        ]
    else:
        opcode, args = _SELL, args + bytes([0])
        middle = [
            *_vault_balances(vault),
            _readonly(custody),
            _writable(quote.held_by(custody)),
        ]
    accounts = [
        AccountMeta(keeper, True, True),
        AccountMeta(operator, True, True),
        *middle,
        _writable(market),
        _writable(position),
        _writable(collateral.held_by(position)),
        _readonly(config),
        _writable(quote.held_by(config)),
        _readonly(INSTRUCTIONS_SYSVAR),
        _readonly(underlying.mint),
        _readonly(quote.mint),
        _readonly(underlying.program),
        _readonly(quote.program),
        _readonly(SYSTEM_PROGRAM),
        _readonly(_pda(program, b"global_config")),
    ]
    for side in stakes:
        accounts += [_readonly(side.share_mint), _readonly(side._stake)]
    if kind is PositionType.COLLAR:
        accounts.append(_writable(quote.held_by(position)))
    return _Opening(
        order_id,
        Instruction(program, bytes([opcode]) + args, accounts),
        [_create_token_account(keeper, position, asset) for asset in held],
    )


def _open_args(trade: VaultTrade, opened: Open, order_id: bytes) -> bytes:
    chain = opened.chain
    values = (trade.quantity, opened.price, trade.valid_until, trade.nonce)
    numbers = b"".join(value.to_bytes(8, "little") for value in values)
    if chain.position_type in (PositionType.STRUCTURE, PositionType.COLLAR):
        return numbers + order_id + chain.legs + bytes([chain.payer])
    is_put = chain.position_type is PositionType.CASH_SECURED_PUT
    return bytes([is_put]) + chain.strike.to_bytes(8, "little") + numbers + order_id


def _vault_balances(vault: Vault) -> list[AccountMeta]:
    main, second = vault._asset(vault.main_mint), vault._asset(vault.second_mint)
    return [
        _writable(vault.address),
        _writable(main.held_by(vault.address)),
        _writable(second.held_by(vault.address)),
    ]


def _create_token_account(payer: Pubkey, owner: Pubkey, asset: _Asset) -> Instruction:
    return Instruction(
        ASSOCIATED_TOKEN_PROGRAM,
        bytes([1]),
        [
            AccountMeta(payer, True, True),
            _writable(asset.held_by(owner)),
            _readonly(owner),
            _readonly(asset.mint),
            _readonly(SYSTEM_PROGRAM),
            _readonly(asset.program),
        ],
    )


def _program_data(
    account: Account | None, program_id: Pubkey, *, discriminator: int, length: int
) -> bytes:
    if account is None or account.owner != program_id:
        raise VerificationError("an account is missing or not owned by the program")
    data = account.data
    if len(data) != length or data[:2] != bytes([discriminator, 1]):
        raise VerificationError("an account has an unknown layout; update the SDK")
    return data


def _vault_data(account: Account | None, program_id: Pubkey) -> bytes:
    data = _program_data(account, program_id, discriminator=9, length=712)
    if data[3] > 3 or data[4] > 4 or int.from_bytes(data[12:16], "little") > 3:
        raise VerificationError("the vault has an unknown state; update the SDK")
    return data


def _staging(data: bytes) -> Staging:
    amount, generation = _u64(data, 488), _u64(data, 504)
    if data[6] or (amount and data[5] > 1):
        raise VerificationError("the vault has an unknown staging state; update the SDK")
    return Staging(generation, _key(data, 456) if amount else None, amount)


def _u64(data: bytes, at: int) -> int:
    return int.from_bytes(data[at : at + 8], "little")


def _pda(program_id: Pubkey, *seeds: bytes) -> Pubkey:
    return Pubkey.find_program_address(list(seeds), program_id)[0]


def _key(data: bytes, at: int) -> Pubkey:
    return Pubkey.from_bytes(data[at : at + 32])


def _writable(key: Pubkey) -> AccountMeta:
    return AccountMeta(key, False, True)


def _readonly(key: Pubkey) -> AccountMeta:
    return AccountMeta(key, False, False)
