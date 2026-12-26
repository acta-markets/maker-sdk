"""A vault's deposits and withdrawals: the operator's side of its capital cycle.

Depositors queue requests on chain. The operator prices the vault's equity, processes the queues
and finalizes the cycle, so the vault can trade again.
"""

from __future__ import annotations

import time
from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from enum import IntEnum, StrEnum
from typing import Protocol

from solders.instruction import AccountMeta, Instruction
from solders.pubkey import Pubkey

from .chain import (
    ASSOCIATED_TOKEN_PROGRAM,
    SYSTEM_PROGRAM,
    TOKEN_2022_PROGRAM,
    TOKEN_PROGRAM,
)
from .orders import ACTA_PROGRAM_ID, Signer
from .rpc import Account, Accounts
from .swap import DEFAULT_PRICE_SHARDS, PriceRoute, price_route_address
from .vault import (
    COMPUTE_BUDGET_PROGRAM,
    Staging,
    Vault,
    VerificationError,
    _Asset,
    _key,
    _pda,
    _program_data,
    _readonly,
    _staging,
    _u64,
    _vault_data,
    _writable,
)

BATCH_USERS = 3

_PROCESS_EQUITY = 37
_PROCESS_WITHDRAWALS = 38
_PROCESS_DEPOSITS = 39
_FINALIZE_CYCLE = 40
_SET_ACCEPTING_DEPOSITS = 44
_PROCESS_FINAL_WITHDRAWAL = 60
_FINALIZE_SHUTDOWN = 69

_REQUEST_LEN = 344
_DEPOSIT_REQUEST = 12
_WITHDRAW_REQUEST = 13

# A Pyth price account up to its publish time.
_PYTH_PUBLISH_TIME = 93
_PYTH_PRICE_LEN = 101


class Phase(IntEnum):
    IDLE = 0
    ACTIVE = 1
    SETTLING = 2
    PROCESSING_CAPITAL = 3


class Safety(IntEnum):
    NORMAL = 0
    FROZEN = 1
    EMERGENCY_UNWIND = 2
    WITHDRAW_ONLY = 3
    CLOSING = 4


class CapitalAction(StrEnum):
    CLOSE_DEPOSITS = "close_deposits"
    OPEN_DEPOSITS = "open_deposits"
    COMPUTE_EQUITY = "compute_equity"
    PROCESS_DEPOSITS = "process_deposits"
    PROCESS_WITHDRAWALS = "process_withdrawals"
    FINALIZE_CYCLE = "finalize_cycle"
    FINALIZE_SHUTDOWN = "finalize_shutdown"


@dataclass(frozen=True)
class WindowPolicy:
    """When deposits open and close, in seconds. A vault does not trade while they are open.

    With `reopen`, deposits open again after each trading window.
    """

    deposit_window: float
    trading_window: float
    reopen: bool = False


@dataclass(frozen=True)
class CapitalState:
    """The parts of a vault account that decide its next capital step."""

    phase: Phase
    safety: Safety
    equity_computed: bool
    accepting_deposits: bool
    pending_deposits: int
    pending_withdrawals: int
    fallback_delay_secs: int
    closing_started_at: int
    staging: Staging

    @classmethod
    def from_account(
        cls, account: Account | None, program_id: Pubkey = ACTA_PROGRAM_ID
    ) -> CapitalState:
        data = _vault_data(account, program_id)
        flags = int.from_bytes(data[12:16], "little")
        return cls(
            phase=Phase(data[3]),
            safety=Safety(data[4]),
            equity_computed=bool(flags & 1),
            accepting_deposits=bool(flags & 2),
            pending_deposits=int.from_bytes(data[320:324], "little"),
            pending_withdrawals=int.from_bytes(data[324:328], "little"),
            fallback_delay_secs=_u64(data, 408),
            closing_started_at=_u64(data, 432),
            staging=_staging(data),
        )


def next_action(
    vault: CapitalState, held: float, policy: WindowPolicy, now: float
) -> CapitalAction | None:
    """What the vault needs next. `held` is how long deposits have been as open or closed as now."""
    action = _next_step(vault, held, policy)
    # Equity and finalization need an empty staging slot.
    blocked = (CapitalAction.COMPUTE_EQUITY, CapitalAction.FINALIZE_CYCLE)
    if vault.staging.amount and action in blocked:
        action = None
    if action is not None:
        return action
    closing = vault.safety in (Safety.CLOSING, Safety.EMERGENCY_UNWIND)
    if (
        closing
        and vault.phase in (Phase.IDLE, Phase.PROCESSING_CAPITAL)
        and vault.closing_started_at
        and not vault.staging.amount
        and now >= vault.closing_started_at + vault.fallback_delay_secs
    ):
        return CapitalAction.FINALIZE_SHUTDOWN
    return None


def _next_step(vault: CapitalState, held: float, policy: WindowPolicy) -> CapitalAction | None:
    normal, frozen = vault.safety is Safety.NORMAL, vault.safety is Safety.FROZEN
    idle = vault.phase is Phase.IDLE
    deposits, withdrawals = vault.pending_deposits > 0, vault.pending_withdrawals > 0
    if vault.safety is Safety.WITHDRAW_ONLY and idle and withdrawals:
        return CapitalAction.PROCESS_WITHDRAWALS
    if not normal and deposits:
        return CapitalAction.PROCESS_DEPOSITS
    if not normal and not frozen:
        return None
    if vault.phase is Phase.PROCESSING_CAPITAL:
        if not vault.equity_computed:
            return CapitalAction.COMPUTE_EQUITY
        return _queue(deposits, withdrawals) or CapitalAction.FINALIZE_CYCLE
    if not idle:
        return None
    if frozen or deposits or withdrawals:
        if vault.accepting_deposits and normal:
            return CapitalAction.CLOSE_DEPOSITS
        queue = _queue(deposits, withdrawals)
        return queue if queue is None or vault.equity_computed else CapitalAction.COMPUTE_EQUITY
    if vault.accepting_deposits:
        return CapitalAction.CLOSE_DEPOSITS if held >= policy.deposit_window else None
    if policy.reopen and not vault.equity_computed and held >= policy.trading_window:
        return CapitalAction.OPEN_DEPOSITS
    return None


def _queue(deposits: bool, withdrawals: bool) -> CapitalAction | None:
    if deposits:
        return CapitalAction.PROCESS_DEPOSITS
    return CapitalAction.PROCESS_WITHDRAWALS if withdrawals else None


def plan_withdrawals(
    requests: Sequence[tuple[Pubkey, int]], total_shares: int
) -> tuple[list[Pubkey], Pubkey | None]:
    """Users to pay in batches, and the last holder, who needs a final withdrawal.

    A queue that would redeem every share keeps its largest request for that final withdrawal.
    """
    if len(requests) == 1 and requests[0][1] == total_shares:
        return [], requests[0][0]
    ordered = list(requests)
    if ordered and sum(shares for _, shares in ordered) >= total_shares:
        ordered = sorted(ordered, key=lambda request: -request[1])[1:]
    return [user for user, _ in ordered], None


class CapitalRpc(Accounts, Protocol):
    """What `VaultCapital` needs from an RPC. `Rpc` provides it."""

    async def program_accounts(
        self, program: Pubkey, size: int, fields: Mapping[int, bytes]
    ) -> list[Account]: ...

    async def token_supply(self, mint: Pubkey) -> int: ...

    async def send(self, instructions: Sequence[Instruction], signer: Signer) -> str: ...


class VaultCapital:
    """Runs one vault's capital cycle. The operator signs and pays the network fees.

    The operator must be the vault's primary delegate or governance. `price_shards` are the Pyth
    push-oracle shards to price equity from: each mint uses the first one with fresh prices.
    """

    def __init__(
        self,
        rpc: CapitalRpc,
        signer: Signer,
        vault: Pubkey,
        policy: WindowPolicy,
        *,
        price_shards: Sequence[int] = DEFAULT_PRICE_SHARDS,
        program_id: Pubkey = ACTA_PROGRAM_ID,
    ) -> None:
        self._rpc = rpc
        self._signer = signer
        self._vault = vault
        self._policy = policy
        self._shards = price_shards
        self._program_id = program_id
        self._window: tuple[bool, float] | None = None

    async def next(self) -> CapitalAction | None:
        """What `step` would do now.

        Before `COMPUTE_EQUITY`, swap what the vault holds in its second mint back to the main
        one. The program does not allow that swap once equity is priced.
        """
        return (await self._read())[1]

    async def step(self) -> CapitalAction | None:
        """Read the vault and do the one thing it needs. Returns what was done."""
        vault, action = await self._read()
        operator = self._signer.pubkey
        match action:
            case CapitalAction.CLOSE_DEPOSITS | CapitalAction.OPEN_DEPOSITS:
                accepting = action is CapitalAction.OPEN_DEPOSITS
                await self._send(set_accepting_deposits(vault, operator, accepting))
            case CapitalAction.COMPUTE_EQUITY:
                await self._send(process_equity(vault, operator, await self._prices(vault)))
            case CapitalAction.FINALIZE_SHUTDOWN:
                await self._send(finalize_shutdown(vault, operator, await self._prices(vault)))
            case CapitalAction.FINALIZE_CYCLE:
                await self._send(finalize_cycle(vault, operator))
            case CapitalAction.PROCESS_DEPOSITS:
                deposits = await self._requests(_DEPOSIT_REQUEST)
                for batch in _batches([user for user, _ in deposits]):
                    await self._send(
                        process_deposits(vault, operator, batch), deposit_units(vault, batch)
                    )
            case CapitalAction.PROCESS_WITHDRAWALS:
                withdrawals = await self._requests(_WITHDRAW_REQUEST)
                supply = await self._rpc.token_supply(vault.share_mint)
                partial, final = plan_withdrawals(withdrawals, supply)
                for batch in _batches(partial):
                    await self._send(
                        process_withdrawals(vault, operator, batch), withdrawal_units(vault, batch)
                    )
                if final is not None:
                    await self._send(process_final_withdrawal(vault, operator, final))
        return action

    async def _read(self) -> tuple[Vault, CapitalAction | None]:
        [account] = await self._rpc.get([self._vault])
        vault = Vault.from_account(self._vault, account, self._program_id)
        state = CapitalState.from_account(account, self._program_id)
        now = time.monotonic()
        if self._window is None or self._window[0] != state.accepting_deposits:
            self._window = state.accepting_deposits, now
        return vault, next_action(state, now - self._window[1], self._policy, time.time())

    async def _prices(self, vault: Vault) -> list[AccountMeta]:
        mints = [vault.main_mint, vault.second_mint]
        program = self._program_id
        found = await self._rpc.get([price_route_address(mint, program) for mint in mints])
        routes = [PriceRoute.from_account(account, program) for account in found]
        if [route.mint for route in routes] != mints:
            raise VerificationError("a price route is for a different mint")
        feeds = [
            feed.account(shard)
            for route in routes
            for shard in self._shards
            for feed in route.feeds
        ]
        prices = dict(zip(feeds, await self._rpc.get(feeds), strict=True))
        now = int(time.time())

        def fresh(route: PriceRoute, shard: int) -> bool:
            return all(
                _published(prices[feed.account(shard)]) >= now - feed.max_age_secs
                for feed in route.feeds
            )

        accounts = []
        for route in routes:
            shard = next((s for s in self._shards if fresh(route, s)), self._shards[-1])
            accounts += route.accounts(program, shard)
        return accounts

    async def _requests(self, kind: int) -> list[tuple[Pubkey, int]]:
        fields = {0: bytes([kind]), 40: bytes(self._vault)}
        found = await self._rpc.program_accounts(self._program_id, _REQUEST_LEN, fields)
        requests = []
        for account in found:
            data = _program_data(account, self._program_id, discriminator=kind, length=_REQUEST_LEN)
            if _key(data, 40) != self._vault:
                raise VerificationError("a request is for a different vault")
            if amount := _u64(data, 72):
                requests.append((_key(data, 8), amount))
        return requests

    async def _send(self, instruction: Instruction, units: int | None = None) -> None:
        budget = []
        if units is not None:
            data = bytes([2]) + units.to_bytes(4, "little")
            budget.append(Instruction(COMPUTE_BUDGET_PROGRAM, data, []))
        await self._rpc.send([*budget, instruction], self._signer)


def _published(price: Account | None) -> int:
    if price is None or len(price.data) < _PYTH_PRICE_LEN:
        return 0
    return int.from_bytes(price.data[_PYTH_PUBLISH_TIME:_PYTH_PRICE_LEN], "little", signed=True)


def set_accepting_deposits(vault: Vault, operator: Pubkey, accepting: bool) -> Instruction:
    accounts = [
        AccountMeta(operator, True, False),
        _writable(vault.address),
        _readonly(vault.share_mint),
        _readonly(vault._stake),
    ]
    return Instruction(vault.program_id, bytes([_SET_ACCEPTING_DEPOSITS, accepting]), accounts)


def process_equity(vault: Vault, operator: Pubkey, prices: list[AccountMeta]) -> Instruction:
    """Price the vault's equity. `prices` are the accounts of both mints' price routes."""
    main, second = _assets(vault)
    accounts = [
        AccountMeta(operator, True, False),
        _writable(vault.address),
        _writable(vault.share_mint),
        _writable(main.held_by(vault.address)),
        _writable(second.held_by(vault.address)),
        _writable(vault._stake),
        _readonly(main.mint),
        _readonly(second.mint),
        _readonly(main.program),
        _readonly(second.program),
        _readonly(TOKEN_PROGRAM),
        *prices,
    ]
    return Instruction(vault.program_id, bytes([_PROCESS_EQUITY]), accounts)


def finalize_shutdown(vault: Vault, operator: Pubkey, prices: list[AccountMeta]) -> Instruction:
    accounts = process_equity(vault, operator, prices).accounts
    return Instruction(vault.program_id, bytes([_FINALIZE_SHUTDOWN]), accounts)


def finalize_cycle(vault: Vault, operator: Pubkey) -> Instruction:
    accounts = [AccountMeta(operator, True, False), _writable(vault.address)]
    return Instruction(vault.program_id, bytes([_FINALIZE_CYCLE]), accounts)


def process_deposits(vault: Vault, operator: Pubkey, users: Sequence[Pubkey]) -> Instruction:
    """Mint shares for up to three queued deposits."""
    _check_batch(users)
    main, _ = _assets(vault)
    accounts = [*_batch_accounts(vault, operator), _readonly(vault._stake)]
    for user in users:
        escrow = _user_pda(vault, b"deposit_escrow", user)
        shares = _shares(vault).held_by(user)
        accounts += [
            _writable(user),
            _writable(_user_pda(vault, b"deposit_request", user)),
            _readonly(escrow),
            _writable(main.held_by(escrow)),
            _writable(main.held_by(user)),
            _writable(shares),
            _readonly(shares),
        ]
    return Instruction(vault.program_id, bytes([_PROCESS_DEPOSITS]), accounts)


def process_withdrawals(vault: Vault, operator: Pubkey, users: Sequence[Pubkey]) -> Instruction:
    """Redeem the shares of up to three queued withdrawals."""
    _check_batch(users)
    main, _ = _assets(vault)
    accounts = _batch_accounts(vault, operator)
    for user in users:
        escrow = _user_pda(vault, b"withdraw_escrow", user)
        shares = _shares(vault).held_by(user)
        accounts += [
            _writable(user),
            _writable(_user_pda(vault, b"withdraw_request", user)),
            _readonly(escrow),
            _writable(_shares(vault).held_by(escrow)),
            _writable(main.held_by(user)),
            _writable(shares),
            _readonly(shares),
        ]
    return Instruction(vault.program_id, bytes([_PROCESS_WITHDRAWALS]), accounts)


def process_final_withdrawal(vault: Vault, operator: Pubkey, user: Pubkey) -> Instruction:
    """Pay everything the vault holds to its last shareholder."""
    main, second = _assets(vault)
    escrow = _user_pda(vault, b"withdraw_escrow", user)
    shares = _shares(vault).held_by(user)
    accounts = [
        AccountMeta(operator, True, True),
        _writable(vault.address),
        _writable(user),
        _writable(_user_pda(vault, b"withdraw_request", user)),
        _readonly(escrow),
        _writable(_shares(vault).held_by(escrow)),
        _writable(vault.share_mint),
        _writable(main.held_by(vault.address)),
        _writable(second.held_by(vault.address)),
        _writable(main.held_by(user)),
        _writable(second.held_by(user)),
        _readonly(main.mint),
        _readonly(second.mint),
        _readonly(main.program),
        _readonly(second.program),
        _readonly(TOKEN_PROGRAM),
        _writable(shares),
        _readonly(SYSTEM_PROGRAM),
        _readonly(ASSOCIATED_TOKEN_PROGRAM),
        _readonly(shares),
    ]
    return Instruction(vault.program_id, bytes([_PROCESS_FINAL_WITHDRAWAL]), accounts)


def deposit_units(vault: Vault, users: Sequence[Pubkey]) -> int:
    """A compute limit that covers the batch even if it creates every user's token accounts."""
    main, _ = _assets(vault)
    checks = _main_checks(main)
    manager = [b"manager_stake", bytes(vault.address)]
    stake_authority = _pda(vault.program_id, *manager)
    steps = _steps(vault.program_id, *manager) + _account_steps(stake_authority, _shares(vault))
    for user in users:
        escrow = _user_pda(vault, b"deposit_escrow", user)
        steps += _account_steps(escrow, main) * checks
    return _batch_units(vault, users, b"deposit", steps)


def withdrawal_units(vault: Vault, users: Sequence[Pubkey]) -> int:
    """A compute limit that covers the batch even if it creates every user's token accounts."""
    steps = 0
    for user in users:
        escrow = _user_pda(vault, b"withdraw_escrow", user)
        steps += _account_steps(escrow, _shares(vault))
    return _batch_units(vault, users, b"withdraw", steps)


def _batch_units(vault: Vault, users: Sequence[Pubkey], kind: bytes, steps: int) -> int:
    main, _ = _assets(vault)
    steps += _account_steps(vault.address, main) * _main_checks(main)
    for user in users:
        for seed in (kind + b"_request", kind + b"_escrow"):
            steps += _steps(vault.program_id, seed, bytes(vault.address), bytes(user))
        # Each token account is derived once to check it and once to create it.
        steps += 2 * (_account_steps(user, main) + _account_steps(user, _shares(vault)))
    return 40_000 + (13_000 + 2 * 25_000) * len(users) + 1_800 * steps


def _main_checks(main: _Asset) -> int:
    return 2 if main.program == TOKEN_2022_PROGRAM else 1


def _steps(program: Pubkey, *seeds: bytes) -> int:
    return 255 - Pubkey.find_program_address(list(seeds), program)[1]


def _account_steps(owner: Pubkey, asset: _Asset) -> int:
    seeds = bytes(owner), bytes(asset.program), bytes(asset.mint)
    return _steps(ASSOCIATED_TOKEN_PROGRAM, *seeds)


def _batches(users: list[Pubkey]) -> list[list[Pubkey]]:
    return [users[at : at + BATCH_USERS] for at in range(0, len(users), BATCH_USERS)]


def _check_batch(users: Sequence[Pubkey]) -> None:
    if not 0 < len(users) <= BATCH_USERS or len(set(users)) != len(users):
        raise ValueError(f"a batch takes 1 to {BATCH_USERS} different users")


def _batch_accounts(vault: Vault, operator: Pubkey) -> list[AccountMeta]:
    main, _ = _assets(vault)
    return [
        AccountMeta(operator, True, True),
        _writable(vault.address),
        _writable(vault.share_mint),
        _writable(main.held_by(vault.address)),
        _readonly(main.mint),
        _readonly(main.program),
        _readonly(TOKEN_PROGRAM),
        _readonly(SYSTEM_PROGRAM),
        _readonly(ASSOCIATED_TOKEN_PROGRAM),
    ]


def _user_pda(vault: Vault, seed: bytes, user: Pubkey) -> Pubkey:
    return _pda(vault.program_id, seed, bytes(vault.address), bytes(user))


def _assets(vault: Vault) -> tuple[_Asset, _Asset]:
    return vault._asset(vault.main_mint), vault._asset(vault.second_mint)


def _shares(vault: Vault) -> _Asset:
    return _Asset(vault.share_mint, TOKEN_PROGRAM)
