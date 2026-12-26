"""Swaps between a vault's two mints: ask for a quote, check the served transaction, sign it."""

from __future__ import annotations

import time
from collections.abc import Collection, Mapping, Sequence
from dataclasses import dataclass, field
from enum import StrEnum
from typing import Any
from uuid import uuid4

from solders.instruction import AccountMeta, Instruction
from solders.pubkey import Pubkey

from .chain import ASSOCIATED_TOKEN_PROGRAM, TOKEN_2022_PROGRAM, TOKEN_PROGRAM
from .orders import ACTA_PROGRAM_ID, Signer
from .rpc import Account, Accounts
from .vault import (
    Vault,
    VerificationError,
    VerifiedTransaction,
    _Asset,
    _compute_budget,
    _create_token_account,
    _decode,
    _key,
    _pda,
    _program_data,
    _readonly,
    _require_exact,
    _resolve_keys,
    _writable,
    lookup_table_addresses,
    lookup_table_keys,
)

PYTH_PUSH_ORACLE = Pubkey.from_string("pythWSnswVUd12oZpeFP8e9CVaEqJg25g1Vtc2biRsT")
STAKE_POOL_PROGRAMS = (
    Pubkey.from_string("SPoo1Ku8WFXoNDMHPsrGSTSG1Y47rzgn41SLUNakuHy"),
    Pubkey.from_string("SPMBzsVUuoHA4Jm6KunbsotaahvVikZs1JyTW6iJvbn"),
)

_REBALANCE = 45
_RECOVERY = 46
_CLOSING = 68
_STAGING = 76
_BPS = 10_000
_NO_AMOUNT_OFFSET = 0xFFFF
DEFAULT_PRICE_SHARDS = (0, 1)


class SwapMode(StrEnum):
    REBALANCE = "rebalance"
    RECOVERY = "recovery"
    CLOSING = "closing"


class SwapDirection(StrEnum):
    MAIN_TO_SECOND = "main_to_second"
    SECOND_TO_MAIN = "second_to_main"


@dataclass(frozen=True)
class SwapRequest:
    """A swap of one vault. Send `data()` as a `SwapQuote` request."""

    vault: Pubkey
    direction: SwapDirection
    amount: int
    slippage_bps: int
    mode: SwapMode = SwapMode.REBALANCE
    request_id: str = field(default_factory=lambda: str(uuid4()))

    def data(self) -> dict[str, Any]:
        return {
            "request_id": self.request_id,
            "vault_pda": str(self.vault),
            "mode": self.mode.value,
            "direction": self.direction.value,
            "amount": str(self.amount),
            "slippage_bps": self.slippage_bps,
        }


@dataclass(frozen=True)
class PythFeed:
    id: bytes
    max_age_secs: int

    def account(self, shard: int) -> Pubkey:
        """Its price account on one push-oracle shard."""
        return _pda(PYTH_PUSH_ORACLE, shard.to_bytes(2, "little"), self.id)


@dataclass(frozen=True)
class PriceRoute:
    """The accounts the program reads to price a mint: Pyth feeds and ratio account pairs."""

    mint: Pubkey
    sources: tuple[PythFeed | tuple[Pubkey, Pubkey], ...]

    @classmethod
    def from_account(
        cls, account: Account | None, program_id: Pubkey = ACTA_PROGRAM_ID
    ) -> PriceRoute:
        data = _program_data(account, program_id, discriminator=15, length=952)
        length = int.from_bytes(data[4:6], "little")
        if length > 640:
            raise VerificationError("a price route is malformed")
        reader = _Reader(data[48 : 48 + length])
        sources: list[PythFeed | tuple[Pubkey, Pubkey]] = []
        bricks = 0
        while reader.left:
            sources += _read_brick(reader)
            bricks += 1
        accounts = sum(1 if isinstance(source, PythFeed) else 2 for source in sources)
        if not 0 < bricks <= 6 or accounts != data[3]:
            raise VerificationError("a price route is malformed")
        return cls(_key(data, 8), tuple(sources))

    @property
    def feeds(self) -> list[PythFeed]:
        return [source for source in self.sources if isinstance(source, PythFeed)]

    @property
    def ratio_accounts(self) -> list[Pubkey]:
        return [source[0] for source in self.sources if not isinstance(source, PythFeed)]

    def accounts(self, program_id: Pubkey, shard: int) -> list[AccountMeta]:
        """The route and the accounts it reads, with Pyth prices from one push-oracle shard."""
        keys = [price_route_address(self.mint, program_id)]
        for source in self.sources:
            if isinstance(source, PythFeed):
                keys.append(source.account(shard))
            else:
                keys += source
        return [_readonly(key) for key in keys]


def price_route_address(mint: Pubkey, program_id: Pubkey = ACTA_PROGRAM_ID) -> Pubkey:
    return _pda(program_id, b"price_route", bytes(mint))


class VaultSwapper:
    """Verifies and signs the swaps one vault makes, as its operator.

    `second_mint` is the mint your prices are for: swaps are refused once governance changes it.
    `price_shards` are the Pyth push-oracle shards a recovery may be priced from.
    """

    def __init__(
        self,
        accounts: Accounts,
        signer: Signer,
        vault: Pubkey,
        *,
        second_mint: Pubkey,
        price_shards: Sequence[int] = DEFAULT_PRICE_SHARDS,
        max_compute_units: int = 1_400_000,
        max_compute_unit_price: int = 50_000,
        program_id: Pubkey = ACTA_PROGRAM_ID,
    ) -> None:
        self._accounts = accounts
        self._signer = signer
        self._vault = vault
        self._second_mint = second_mint
        self._shards = price_shards
        self._max_units = max_compute_units
        self._max_unit_price = max_compute_unit_price
        self._program_id = program_id

    async def sign(
        self,
        request: SwapRequest,
        quote: Mapping[str, Any],
        *,
        min_output: int,
        min_staged_output: Mapping[Pubkey, int] | None = None,
    ) -> dict[str, str]:
        """Check the reply to a `SwapQuote` request. Returns `SwapSubmit` data.

        `min_output` is the least you accept, from your own price. `min_staged_output` maps the
        mints a swap may stop at between two transactions to the least of each you accept from a
        first half. Both halves are refused through any other mint.

        When `quote["staging"]` is "unstage", the swap spends the whole staged amount, `in_amount`
        of the staging mint, whatever amount you asked for. Price `min_output` for that.
        """
        min_staged_output = min_staged_output or {}
        program = self._program_id
        table_keys = lookup_table_keys(quote["tx_base64"])
        account, *tables = await self._accounts.get([self._vault, *table_keys])
        vault = Vault.from_account(self._vault, account, program)
        if vault.second_mint != self._second_mint:
            raise VerificationError(f"the vault's second mint is {vault.second_mint}, not yours")
        mints = [vault.main_mint, vault.second_mint, *min_staged_output]
        found = await self._accounts.get([price_route_address(mint, program) for mint in mints])
        routes = {
            mint: PriceRoute.from_account(route, program)
            for mint, route in zip(mints, found, strict=True)
        }
        if any(route.mint != mint for mint, route in routes.items()):
            raise VerificationError("a price route is for a different mint")
        verified = verify_vault_swap(
            request,
            quote,
            operator=self._signer.pubkey,
            vault=vault,
            routes=routes,
            shards=self._shards,
            tables={
                key: lookup_table_addresses(table)
                for key, table in zip(table_keys, tables, strict=True)
            },
            min_output=min_output,
            min_staged_output=min_staged_output,
            max_compute_units=self._max_units,
            max_compute_unit_price=self._max_unit_price,
        )
        if int(quote["valid_until"]) <= time.time():
            raise VerificationError("the swap quote has expired")
        return {
            "execution_id": quote["execution_id"],
            "signed_tx_base64": await verified.sign(self._signer),
        }


def verify_vault_swap(
    request: SwapRequest,
    quote: Mapping[str, Any],
    *,
    operator: Pubkey,
    vault: Vault,
    routes: Mapping[Pubkey, PriceRoute],
    shards: Collection[int],
    tables: Mapping[Pubkey, Sequence[Pubkey]],
    min_output: int,
    min_staged_output: Mapping[Pubkey, int],
    max_compute_units: int,
    max_compute_unit_price: int,
) -> VerifiedTransaction:
    """Check that a `SwapQuote` reply does this swap, for at least your minimum, and nothing else.

    `routes` holds the price routes of both vault mints and of every mint in `min_staged_output`.
    """
    amount_in, minimum_out = _check_terms(request, quote, vault, min_output)
    transaction, message = _decode(quote["tx_base64"])
    keys = _resolve_keys(message, tables)
    served = [_served(ix, keys) for ix in message.instructions]
    at = next((i for i, ix in enumerate(served) if ix.program_id == vault.program_id), 0)
    if at < 2 or len(served) != at + 1:
        raise VerificationError("unexpected number of instructions")
    if not {vault.main_mint, vault.second_mint} <= routes.keys():
        raise VerificationError("a price route of the vault's mints is missing")

    swap = _Swap(
        request, quote["staging"], operator, vault, routes, shards, min_staged_output, served[at]
    )
    terms = (amount_in, minimum_out, int(quote["valid_until"]))
    instruction = swap.rebuild(terms)
    setup = [_setup(ix, operator, vault, routes) for ix in served[2:at]]
    created = [ix.accounts[1].pubkey for ix in setup if ix.program_id == ASSOCIATED_TOKEN_PROGRAM]
    if len(set(created)) != len(created) or not set(created) <= swap.used:
        raise VerificationError("the transaction creates an account the swap does not use")
    expected = [
        _compute_budget(
            served[0].data, tag=2, size=4, low=1, high=min(max_compute_units, 1_400_000)
        ),
        _compute_budget(served[1].data, tag=3, size=8, low=0, high=max_compute_unit_price),
        *setup,
        instruction,
    ]
    _require_exact(message, keys, operator, expected)
    return VerifiedTransaction(transaction, operator)


def _check_terms(
    request: SwapRequest,
    quote: Mapping[str, Any],
    vault: Vault,
    min_output: int,
) -> tuple[int, int]:
    if request.vault != vault.address:
        raise VerificationError("the request names a different vault")
    if quote["request_id"] != request.request_id or quote["mode"] != request.mode:
        raise VerificationError("the quote answers a different request")
    if request.mode != SwapMode.REBALANCE and request.direction != SwapDirection.SECOND_TO_MAIN:
        raise VerificationError("a recovery or closing swap only goes back to the main mint")
    slot, staging = vault.staging, quote["staging"]
    if staging not in ("none", "stage", "unstage"):
        raise VerificationError("unknown staging step; update the SDK")
    if staging == "stage" and slot.amount:
        raise VerificationError("the vault already has a staged amount")
    if staging == "unstage" and not slot.amount:
        raise VerificationError("the vault has nothing staged")
    amount_in = _amount(quote["in_amount"])
    if amount_in != (slot.amount if staging == "unstage" else request.amount) or not amount_in:
        raise VerificationError("the quote spends a different amount")
    quoted, minimum = _amount(quote["quoted_out_amount"]), _amount(quote["minimum_out_amount"])
    if (
        not 0 <= request.slippage_bps <= _BPS
        or not quoted
        or not minimum
        or minimum < quoted * (_BPS - request.slippage_bps) // _BPS
    ):
        raise VerificationError("the minimum output exceeds the slippage you asked for")
    if not 0 < int(quote["valid_until"]) < 1 << 63:
        raise VerificationError("the quote's validity is invalid")
    if staging != "stage" and minimum < min_output:
        raise VerificationError("the minimum output is below yours")
    return amount_in, minimum


def _amount(value: Any) -> int:
    if not isinstance(value, str) or not value.isascii() or not value.isdigit():
        raise VerificationError("an amount is malformed")
    if (amount := int(value)) >= 1 << 64:
        raise VerificationError("an amount is malformed")
    return amount


def _served(compiled: Any, keys: list[tuple[Pubkey, bool, bool]]) -> Instruction:
    if max([compiled.program_id_index, *compiled.accounts]) >= len(keys):
        raise VerificationError("an account index is out of range")
    accounts = [AccountMeta(*keys[at]) for at in compiled.accounts]
    return Instruction(keys[compiled.program_id_index][0], bytes(compiled.data), accounts)


def _setup(
    served: Instruction, payer: Pubkey, vault: Vault, routes: Mapping[Pubkey, PriceRoute]
) -> Instruction:
    keys = [meta.pubkey for meta in served.accounts]
    if served.program_id == ASSOCIATED_TOKEN_PROGRAM and len(keys) == 6:
        asset = _Asset(keys[3], keys[5])
        _require_token_program(asset.program)
        if asset.mint in (vault.main_mint, vault.second_mint, vault.share_mint):
            raise VerificationError("the transaction creates an account for a vault mint")
        return _create_token_account(payer, vault.address, asset)
    if served.program_id in STAKE_POOL_PROGRAMS and len(keys) == 7:
        pool, _, validators, reserve, fee, mint, token_program = keys
        _require_token_program(token_program)
        if not any(pool in route.ratio_accounts for route in routes.values()):
            raise VerificationError("the transaction updates a stake pool the vault does not price")
        authority = _pda(served.program_id, bytes(pool), b"withdraw")
        return Instruction(
            served.program_id,
            bytes([7]),
            [
                _writable(pool),
                _readonly(authority),
                _writable(validators),
                _readonly(reserve),
                _writable(fee),
                _writable(mint),
                _readonly(token_program),
            ],
        )
    raise VerificationError("unexpected instruction before the swap")


def _require_token_program(program: Pubkey) -> None:
    if program not in (TOKEN_PROGRAM, TOKEN_2022_PROGRAM):
        raise VerificationError("unknown token program")


class _Swap:
    """Rebuilds the program's swap instruction, taking only the route from the served one."""

    def __init__(
        self,
        request: SwapRequest,
        staging: str,
        operator: Pubkey,
        vault: Vault,
        routes: Mapping[Pubkey, PriceRoute],
        shards: Collection[int],
        min_staged_output: Mapping[Pubkey, int],
        served: Instruction,
    ) -> None:
        self._request = request
        self._staging = staging
        self._operator = operator
        self._vault = vault
        self._routes = routes
        self._shards = shards
        self._min_staged_output = min_staged_output
        self._served = served
        self.used: set[Pubkey] = set()

    def rebuild(self, terms: tuple[int, int, int]) -> Instruction:
        numbers = b"".join(value.to_bytes(8, "little") for value in terms)
        if self._staging == "none":
            header, accounts, pinned = self._direct(numbers)
        else:
            header, accounts, pinned = self._staged(numbers, terms[1])
        hops, route = self._hops(len(header), len(accounts))
        pinned = pinned + [meta for hop in hops for meta in hop[:3]]
        fixed = {meta.pubkey for meta in pinned if not meta.is_writable}
        if any(meta.is_writable and meta.pubkey in fixed for hop in hops for meta in hop[3:]):
            raise VerificationError("the route makes a read-only account writable")
        accounts += [meta for hop in hops for meta in hop]
        return Instruction(self._vault.program_id, header + route, accounts)

    def _direct(self, numbers: bytes) -> tuple[bytes, list[AccountMeta], list[AccountMeta]]:
        vault, mode = self._vault, self._request.mode
        main, second = vault._asset(vault.main_mint), vault._asset(vault.second_mint)
        custody = [main.held_by(vault.address), second.held_by(vault.address)]
        to_main = self._request.direction == SwapDirection.SECOND_TO_MAIN
        self._input, self._output = custody[::-1] if to_main else custody
        config = _readonly(_pda(vault.program_id, b"global_config"))
        legs = [_writable(account) for account in custody]
        mints = [_readonly(main.mint), _readonly(second.mint)]
        programs = [_readonly(main.program), _readonly(second.program)]
        accounts = [AccountMeta(self._operator, True, False), _writable(vault.address)]
        prices: list[AccountMeta] = []
        if mode == SwapMode.REBALANCE:
            header = bytes([_REBALANCE, to_main])
            accounts += [config, *legs, *mints, *programs]
            accounts += [_readonly(vault.share_mint), _readonly(vault._stake)]
        elif mode == SwapMode.RECOVERY:
            header = bytes([_RECOVERY])
            accounts += [*legs, *mints, *programs, _readonly(vault.share_mint)]
        else:
            header = bytes([_CLOSING])
            accounts += [*legs, *mints, *programs, config]
        accounts.append(self._venues)
        pinned = [meta for meta in accounts if meta not in mints]
        if mode == SwapMode.RECOVERY:
            prices = self._prices(len(accounts), main.mint, second.mint)
        return header + numbers, accounts + prices, pinned

    def _staged(
        self, numbers: bytes, minimum: int
    ) -> tuple[bytes, list[AccountMeta], list[AccountMeta]]:
        vault, served = self._vault, self._served
        if len(served.accounts) < 9:
            raise VerificationError("the swap instruction is truncated")
        staging = _Asset(served.accounts[7].pubkey, served.accounts[8].pubkey)
        _require_token_program(staging.program)
        if staging.mint in (vault.main_mint, vault.second_mint, vault.share_mint):
            raise VerificationError("a vault mint cannot be the staging mint")
        stages = self._staging == "stage"
        least = self._min_staged_output.get(staging.mint)
        if least is None or (stages and least <= 0):
            raise VerificationError("the swap stages through a mint you do not accept")
        if stages and minimum < least:
            raise VerificationError("the minimum output is below yours")
        if not stages and staging.mint != vault.staging.mint:
            raise VerificationError("the vault staged a different mint")
        to_main = self._request.direction == SwapDirection.SECOND_TO_MAIN
        on_second = stages == to_main
        leg = vault._asset(vault.second_mint if on_second else vault.main_mint)
        leg_account = leg.held_by(vault.address)
        staging_account = staging.held_by(vault.address)
        self._input, self._output = (
            (leg_account, staging_account) if stages else (staging_account, leg_account)
        )
        recovers = stages and self._request.mode == SwapMode.RECOVERY
        step = 2 if recovers else int(not stages)
        generation = vault.staging.generation + stages
        if generation >= 1 << 64:
            raise VerificationError("the staging generation overflows")
        mints = [_readonly(leg.mint), _readonly(staging.mint)]
        accounts = [
            AccountMeta(self._operator, True, False),
            _writable(vault.address),
            _readonly(_pda(vault.program_id, b"global_config")),
            _writable(leg_account),
            mints[0],
            _readonly(leg.program),
            _writable(staging_account),
            mints[1],
            _readonly(staging.program),
            _readonly(vault.share_mint),
            _readonly(vault._stake),
            self._venues,
        ]
        pinned = [meta for meta in accounts if meta not in mints]
        if recovers:
            main = vault._asset(vault.main_mint)
            tail = [_writable(main.held_by(vault.address)), _readonly(main.program)]
            accounts += self._prices(len(accounts), leg.mint, staging.mint)
            accounts += tail
            main_prices = self._prices(len(accounts), main.mint)
            accounts += main_prices
            pinned += tail + main_prices
        header = bytes([_STAGING, step, on_second]) + numbers + generation.to_bytes(8, "little")
        return header, accounts, pinned

    @property
    def _venues(self) -> AccountMeta:
        return _readonly(_pda(self._vault.program_id, b"swap_venues"))

    def _prices(self, at: int, *mints: Pubkey) -> list[AccountMeta]:
        """The accounts that price `mints`, each on whichever of your shards the venue used."""
        found: list[AccountMeta] = []
        for mint in mints:
            served = [meta.pubkey for meta in self._served.accounts[at + len(found) :]]
            for shard in self._shards:
                section = self._routes[mint].accounts(self._vault.program_id, shard)
                if [meta.pubkey for meta in section] == served[: len(section)]:
                    found += section
                    break
            else:
                raise VerificationError(f"the swap prices {mint} from other accounts")
        return found

    def _hops(self, header: int, fixed: int) -> tuple[list[list[AccountMeta]], bytes]:
        route = self._served.data[header:]
        accounts = self._served.accounts[fixed:]
        reader = _Reader(route)
        count = reader.number(1)
        if not 1 <= count <= 4 or len(accounts) > 128:
            raise VerificationError("the route is too long")
        hops: list[list[AccountMeta]] = []
        source, total = self._input, 0
        for index in range(count):
            size, data_length, offset = reader.number(1), reader.number(2), reader.number(2)
            if offset != _NO_AMOUNT_OFFSET:
                scale = reader.number(8), reader.number(8)
                if not index or not all(scale) or offset + 8 > data_length:
                    raise VerificationError("a hop's amount offset is invalid")
            reader.take(data_length)
            total += data_length
            hop, accounts = accounts[: 3 + size], accounts[3 + size :]
            if len(hop) != 3 + size or not 1 <= size <= 64 or not data_length:
                raise VerificationError("a hop is malformed")
            hops.append(self._hop(hop, source, last=index == count - 1))
            source = hop[2].pubkey
        if reader.left or accounts or total > 1024:
            raise VerificationError("the route is malformed")
        return hops, route

    def _hop(self, hop: list[AccountMeta], source: Pubkey, *, last: bool) -> list[AccountMeta]:
        vault = self._vault
        program, start, end, *rest = (meta.pubkey for meta in hop)
        ends = {self._input, self._output}
        if start != source or (end != self._output if last else end in ends):
            raise VerificationError("the route does not lead from the input to the output")
        if not {vault.address, start, end} <= set(rest):
            raise VerificationError("a hop does not name the vault and its accounts")
        if (ends - {start, end}) & set(rest):
            raise VerificationError("a hop touches the vault's other token account")
        shares = _Asset(vault.share_mint, TOKEN_PROGRAM).held_by(vault.address)
        if {self._operator, vault.share_mint, shares} & {program, start, end, *rest}:
            raise VerificationError("the route touches your key or the vault's shares")
        if hop[0].is_writable:
            raise VerificationError("the route makes a read-only account writable")
        self.used |= {*rest} if last else {end, *rest}
        return [
            _readonly(program),
            _writable(start),
            _writable(end),
            *(AccountMeta(meta.pubkey, False, meta.is_writable) for meta in hop[3:]),
        ]


class _Reader:
    def __init__(self, data: bytes) -> None:
        self.left = data

    def take(self, size: int) -> bytes:
        if len(self.left) < size:
            raise VerificationError("the data is truncated")
        taken, self.left = self.left[:size], self.left[size:]
        return taken

    def number(self, size: int) -> int:
        return int.from_bytes(self.take(size), "little")

    def option(self, size: int) -> None:
        present = self.number(1)
        if present > 1:
            raise VerificationError("a price route is malformed")
        self.take(size * present)


def _read_brick(reader: _Reader) -> list[PythFeed | tuple[Pubkey, Pubkey]]:
    """The accounts one factor of a price route reads. Its other fields matter only on chain."""
    match reader.number(1):
        case 0:
            feed = PythFeed(reader.take(32), reader.number(4))
            reader.take(4)
            return [feed]
        case 1:
            account, _, program_data = (_key(reader.take(32), 0) for _ in range(3))
            reader.take(8)
            discriminator = reader.number(1)
            if discriminator > 8:
                raise VerificationError("a price route is malformed")
            reader.take(discriminator + 2)
            reader.option(2)
            reader.take(3 + 3 + 1 + 8 + 16 + 16)
            reader.option(7)
            return [(account, program_data)]
        case 2:
            reader.take(20)
            reader.option(5)
        case 3:
            reader.take(16)
        case 4:
            reader.take(32)
        case _:
            raise VerificationError("a price route has an unknown factor; update the SDK")
    return []
