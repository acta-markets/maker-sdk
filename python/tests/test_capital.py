import asyncio
import time
from itertools import product
from typing import Any

import pytest
from solders.instruction import AccountMeta, Instruction
from solders.keypair import Keypair
from solders.pubkey import Pubkey
from test_swap import CASES
from test_vault import vault_account
from test_vectors import key, load, wire

from acta_maker_sdk import capital as ix
from acta_maker_sdk.capital import (
    CapitalAction,
    CapitalState,
    Phase,
    Safety,
    VaultCapital,
    WindowPolicy,
    next_action,
    plan_withdrawals,
)
from acta_maker_sdk.chain import TOKEN_2022_PROGRAM, TOKEN_PROGRAM
from acta_maker_sdk.orders import ACTA_PROGRAM_ID, KeypairSigner, Signer
from acta_maker_sdk.rpc import Account
from acta_maker_sdk.swap import PriceRoute, price_route_address
from acta_maker_sdk.vault import Staging, Vault, VerificationError, _pda

VECTORS = load("vault_capital_vectors.json")
LETTERS = {
    None: "-",
    CapitalAction.CLOSE_DEPOSITS: "c",
    CapitalAction.OPEN_DEPOSITS: "o",
    CapitalAction.COMPUTE_EQUITY: "e",
    CapitalAction.PROCESS_WITHDRAWALS: "w",
    CapitalAction.PROCESS_DEPOSITS: "d",
    CapitalAction.FINALIZE_CYCLE: "f",
    CapitalAction.FINALIZE_SHUTDOWN: "s",
}


def vault(main_program: Pubkey = TOKEN_2022_PROGRAM) -> Vault:
    return Vault(bytes([20]) * 32, key(21), key(3), key(4), key(22), main_program, TOKEN_PROGRAM)


def test_every_state_takes_the_rust_action() -> None:
    now = 1_000
    found = ""
    for safety, phase, flags in product(Safety, Phase, product((False, True), repeat=7)):
        equity, accepting, deposit, withdrawal, staged, reopen, waited = flags
        for started in (0, now - 99, now - 100):
            state = CapitalState(
                phase=phase,
                safety=safety,
                equity_computed=equity,
                accepting_deposits=accepting,
                pending_deposits=int(deposit),
                pending_withdrawals=int(withdrawal),
                fallback_delay_secs=100,
                closing_started_at=started,
                staging=Staging(amount=int(staged)),
            )
            policy = WindowPolicy(10, 10, reopen)
            found += LETTERS[next_action(state, 10 if waited else 9, policy, now)]
    assert found == VECTORS["actions"]


def test_instructions_match_the_rust_sdk() -> None:
    prices = [AccountMeta(key(seed), False, False) for seed in (50, 51)]
    built = {
        "open_deposits": ix.set_accepting_deposits(vault(), key(21), True),
        "close_deposits": ix.set_accepting_deposits(vault(), key(21), False),
        "process_equity": ix.process_equity(vault(), key(21), prices),
        "finalize_shutdown": ix.finalize_shutdown(vault(), key(21), prices),
        "final_withdrawal": ix.process_final_withdrawal(vault(), key(21), key(41)),
        "finalize_cycle": ix.finalize_cycle(vault(), key(21)),
    }
    for name, instruction in built.items():
        assert wire([instruction]) == [VECTORS[name]], name


@pytest.mark.parametrize("batch", VECTORS["batches"])
def test_batches_match_the_rust_sdk(batch: dict[str, Any]) -> None:
    owner = vault(Pubkey.from_string(batch["main_token_program"]))
    users = [Pubkey.from_string(user) for user in batch["users"]]
    assert wire([ix.process_deposits(owner, key(21), users)]) == [batch["deposits"]]
    assert wire([ix.process_withdrawals(owner, key(21), users)]) == [batch["withdrawals"]]
    assert ix.deposit_units(owner, users) == batch["deposit_units"]
    assert ix.withdrawal_units(owner, users) == batch["withdrawal_units"]


@pytest.mark.parametrize("plan", VECTORS["withdrawal_plans"])
def test_withdrawal_plans_match_the_rust_sdk(plan: dict[str, Any]) -> None:
    requests = [(key(user), shares) for user, shares in plan["requests"]]
    final = None if plan["final"] is None else key(plan["final"])
    assert plan_withdrawals(requests, plan["supply"]) == ([key(u) for u in plan["partial"]], final)


def test_batches_take_one_to_three_different_users() -> None:
    for users in ([], [key(60), key(60)], [key(seed) for seed in range(60, 64)]):
        for build in (ix.process_deposits, ix.process_withdrawals):
            with pytest.raises(ValueError, match="1 to 3 different users"):
                build(vault(), key(21), users)


def test_the_state_is_read_from_its_own_bytes() -> None:
    data = bytearray(vault_account(vault()).data)
    data[3:5], data[488:489], data[456:488] = bytes([2, 1]), b"\x01", bytes(key(9))
    data[320:328] = bytes(range(8))
    data[408:416], data[432:440] = bytes(range(10, 18)), bytes(range(20, 28))
    for flags in range(4):
        data[12] = flags
        assert CapitalState.from_account(Account(ACTA_PROGRAM_ID, bytes(data))) == CapitalState(
            phase=Phase.SETTLING,
            safety=Safety.FROZEN,
            equity_computed=flags in (1, 3),
            accepting_deposits=flags in (2, 3),
            pending_deposits=0x03020100,
            pending_withdrawals=0x07060504,
            fallback_delay_secs=0x11100F0E0D0C0B0A,
            closing_started_at=0x1B1A191817161514,
            staging=Staging(0, key(9), 1),
        )


class FakeRpc:
    """One vault, its queues and its price routes."""

    def __init__(
        self, state: dict[int, bytes], requests: dict[int, list[tuple[Pubkey, int]]]
    ) -> None:
        owner = vault()
        self.accounts: dict[Pubkey, Account] = {}
        self.set_state(state)
        route = bytearray.fromhex(CASES[14]["swap"]["main_route"])
        for mint, feed in ((owner.main_mint, 1), (owner.second_mint, 2)):
            route[8:40], route[49:81] = bytes(mint), bytes([feed]) * 32
            self.accounts[price_route_address(mint)] = Account(ACTA_PROGRAM_ID, bytes(route))
        self.requests = requests
        self.sent: list[list[Instruction]] = []
        self.asked: list[list[Pubkey]] = []
        self.share_mint = vault().share_mint

    def set_state(self, state: dict[int, bytes]) -> None:
        data = bytearray(vault_account(vault()).data)
        for at, value in state.items():
            data[at : at + len(value)] = value
        self.accounts[vault().address] = Account(ACTA_PROGRAM_ID, bytes(data))

    async def get(self, addresses: Any) -> list[Account | None]:
        self.asked.append(addresses)
        return [self.accounts.get(address) for address in addresses]

    async def program_accounts(self, program: Pubkey, size: int, fields: Any) -> list[Account]:
        assert size == 344 and list(fields) == [0, 40]
        found = []
        for user, amount in self.requests.get(fields[0][0], []):
            data = bytearray(size)
            data[:2] = bytes([fields[0][0], 1])
            data[8:40], data[40:72] = bytes(user), fields[40]
            data[72:80] = amount.to_bytes(8, "little")
            found.append(Account(program, bytes(data)))
        return found

    async def token_supply(self, mint: Pubkey) -> int:
        assert mint == self.share_mint
        return 100

    async def send(self, instructions: Any, signer: Signer) -> str:
        self.sent.append(list(instructions))
        return "signature"


def run(rpc: FakeRpc) -> tuple[CapitalAction | None, list[int]]:
    signer = KeypairSigner(Keypair())
    capital = VaultCapital(rpc, signer, vault().address, WindowPolicy(0, 60))

    async def both() -> CapitalAction | None:
        planned = await capital.next()
        assert await capital.step() is planned
        return planned

    action = asyncio.run(both())
    for sent in rpc.sent:
        assert sent[-1].accounts[0].pubkey == signer.pubkey
    return action, [sent[-1].data[0] for sent in rpc.sent]


def test_a_step_sends_the_action_the_vault_needs() -> None:
    queued = [(key(seed), 10) for seed in range(60, 65)]
    processing, priced = {3: bytes([3])}, {3: bytes([3]), 12: bytes([1])}
    one, both = (1).to_bytes(4, "little"), 2 * (1).to_bytes(4, "little")
    holder = [(key(60), 100)]
    cases: list[tuple[dict[int, bytes], dict[int, list[tuple[Pubkey, int]]], Any]] = [
        ({3: bytes([1])}, {}, (None, [])),
        ({12: bytes([2])}, {}, (CapitalAction.CLOSE_DEPOSITS, [44])),
        (processing, {}, (CapitalAction.COMPUTE_EQUITY, [37])),
        (priced, {}, (CapitalAction.FINALIZE_CYCLE, [40])),
        (
            {**priced, 320: one},
            {12: [*queued[:3], (key(70), 0)]},
            (CapitalAction.PROCESS_DEPOSITS, [39]),
        ),
        ({**priced, 324: one}, {13: queued}, (CapitalAction.PROCESS_WITHDRAWALS, [38, 38])),
        (
            {**priced, 324: one},
            {13: holder},
            (CapitalAction.PROCESS_WITHDRAWALS, [60]),
        ),
        (
            {**priced, 320: both},
            {12: queued[:1], 13: holder},
            (CapitalAction.PROCESS_DEPOSITS, [39]),
        ),
        (
            {4: bytes([3]), 320: both},
            {13: holder},
            (CapitalAction.PROCESS_WITHDRAWALS, [60]),
        ),
        (
            {4: bytes([4]), 432: one},
            {},
            (CapitalAction.FINALIZE_SHUTDOWN, [69]),
        ),
    ]
    for state, requests, want in cases:
        assert run(FakeRpc(state, requests)) == want


@pytest.mark.parametrize(("accepting", "data"), [(0, b"\x2c\x01"), (2, b"\x2c\x00")])
def test_deposits_open_and_close_with_their_own_flag(accepting: int, data: bytes) -> None:
    rpc = FakeRpc({12: bytes([accepting])}, {})
    policy = WindowPolicy(0, 0, reopen=True)
    asyncio.run(VaultCapital(rpc, KeypairSigner(Keypair()), vault().address, policy).step())
    assert [bytes(sent.data) for [sent] in rpc.sent] == [data]


def test_deposits_do_not_reopen_by_default() -> None:
    capital = VaultCapital(
        FakeRpc({}, {}), KeypairSigner(Keypair()), vault().address, WindowPolicy(0, 0)
    )
    assert asyncio.run(capital.next()) is None


def test_a_request_for_another_vault_is_refused() -> None:
    class Unfiltered(FakeRpc):
        async def program_accounts(self, program: Pubkey, size: int, fields: Any) -> list[Account]:
            return await super().program_accounts(program, size, {**fields, 40: bytes(key(9))})

    rpc = Unfiltered({3: bytes([3]), 12: b"\x01", 320: b"\x01"}, {12: [(key(60), 10)]})
    capital = VaultCapital(rpc, KeypairSigner(Keypair()), vault().address, WindowPolicy(0, 0))
    with pytest.raises(VerificationError, match="a different vault"):
        asyncio.run(capital.step())
    assert rpc.sent == []


def test_a_price_route_for_another_mint_is_refused() -> None:
    rpc = FakeRpc({3: bytes([3])}, {})
    rpc.accounts[price_route_address(key(3))] = rpc.accounts[price_route_address(key(4))]
    capital = VaultCapital(rpc, KeypairSigner(Keypair()), vault().address, WindowPolicy(0, 0))
    with pytest.raises(VerificationError, match="a different mint"):
        asyncio.run(capital.step())
    assert rpc.sent == []


@pytest.mark.parametrize("vector", load("vault_capital_passes.json"), ids=lambda v: v["name"])
def test_a_pass_sends_what_the_rust_sdk_sends(vector: dict[str, Any]) -> None:
    def queue(name: str) -> list[tuple[Pubkey, int]]:
        return [(Pubkey.from_string(each["user"]), each["amount"]) for each in vector[name]]

    assert vector["share_supply"] == 100
    rpc = FakeRpc({}, {12: queue("deposits"), 13: queue("withdrawals")})
    data = bytes.fromhex(vector["vault"])
    address = _pda(ACTA_PROGRAM_ID, b"vault", data[16:48])
    rpc.accounts[address] = Account(ACTA_PROGRAM_ID, data)
    rpc.share_mint = Pubkey.from_bytes(data[240:272])
    signer = KeypairSigner(Keypair.from_seed(bytes.fromhex(vector["operator_seed"])))
    capital = VaultCapital(rpc, signer, address, WindowPolicy(0, 600, reopen=True))
    asyncio.run(capital.step())
    assert [
        [
            {
                "program_id": str(sent.program_id),
                "accounts": [str(meta.pubkey) for meta in sent.accounts],
                "data": bytes(sent.data).hex(),
            }
            for sent in instructions
        ]
        for instructions in rpc.sent
    ] == vector["transactions"]


def test_the_windows_restart_when_deposits_open_or_close(monkeypatch: pytest.MonkeyPatch) -> None:
    timeline = VECTORS["window_timeline"]
    now = 0.0
    monkeypatch.setattr(time, "monotonic", lambda: now)
    policy = WindowPolicy(
        timeline["deposit_window_seconds"], timeline["trading_window_seconds"], reopen=True
    )
    rpc = FakeRpc({}, {})
    capital = VaultCapital(rpc, KeypairSigner(Keypair()), vault().address, policy)
    for each in timeline["passes"]:
        now = each["at"]
        rpc.set_state({12: bytes([2 * each["accepting_deposits"]])})
        assert asyncio.run(capital.next()) == each["action"], each


SHARDS = load("vault_price_shards.json")


@pytest.mark.parametrize("case", SHARDS["cases"], ids=lambda case: case["name"])
def test_equity_is_priced_on_the_first_fresh_shard(
    case: dict[str, Any], monkeypatch: pytest.MonkeyPatch
) -> None:
    monkeypatch.setattr(time, "time", lambda: SHARDS["now"] + 0.9)
    rpc = FakeRpc({3: bytes([3])}, {})
    routes = [bytes.fromhex(SHARDS[name]) for name in ("main_route", "second_route")]
    main, second = (Pubkey.from_bytes(route[8:40]) for route in routes)
    owner = Vault(bytes([20]) * 32, key(21), main, second, key(22), TOKEN_PROGRAM, TOKEN_PROGRAM)
    found = vault_account(owner)
    rpc.accounts[owner.address] = Account(found.owner, found.data[:3] + b"\x03" + found.data[4:])
    for mint, route in zip((main, second), routes, strict=True):
        rpc.accounts[price_route_address(mint)] = Account(ACTA_PROGRAM_ID, route)
    for feed in case["feeds"]:
        data = bytes(93) + feed["publish_time"].to_bytes(8, "little") + bytes(33)
        rpc.accounts[Pubkey.from_string(feed["pubkey"])] = Account(key(9), data)
    capital = VaultCapital(
        rpc,
        KeypairSigner(Keypair()),
        owner.address,
        WindowPolicy(0, 0),
        price_shards=case["shards"],
    )
    assert asyncio.run(capital.step()) is CapitalAction.COMPUTE_EQUITY
    [[equity]] = rpc.sent
    assert [str(meta.pubkey) for meta in equity.accounts[11:]] == case["price_accounts"]


def test_the_default_shards_are_0_and_1() -> None:
    rpc = FakeRpc({3: bytes([3])}, {})
    route = PriceRoute.from_account(rpc.accounts[price_route_address(key(3))])
    capital = VaultCapital(rpc, KeypairSigner(Keypair()), vault().address, WindowPolicy(0, 0))
    asyncio.run(capital.step())
    shards = {address for asked in rpc.asked for address in asked}
    [feed] = route.feeds
    assert {feed.account(0), feed.account(1)} <= shards
    assert feed.account(2) not in shards
