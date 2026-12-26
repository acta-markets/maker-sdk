import asyncio
import base64
import time
from dataclasses import replace
from typing import Any

import pytest
from solders.instruction import AccountMeta, Instruction
from solders.keypair import Keypair
from solders.pubkey import Pubkey
from solders.signature import Signature
from test_vault import changed, recompile, table_account, vault_account, vault_of
from test_vectors import key, load

from acta_maker_sdk.chain import TOKEN_PROGRAM
from acta_maker_sdk.orders import KeypairSigner
from acta_maker_sdk.rpc import Account
from acta_maker_sdk.swap import (
    PriceRoute,
    SwapDirection,
    SwapMode,
    SwapRequest,
    VaultSwapper,
    _served,
    _Swap,
    price_route_address,
    verify_vault_swap,
)
from acta_maker_sdk.vault import (
    Staging,
    Vault,
    VerificationError,
    VerifiedTransaction,
    _Asset,
    _decode,
    _resolve_keys,
    _writable,
)

CASES = load("vault_served_tx.json")
VERDICTS = load("vault_swap_verdicts.json")
SWAPS = [case for case in CASES if "swap" in case]


def staging_of(case: dict[str, Any]) -> Staging:
    staging = case.get("staging")
    if staging is None:
        return Staging()
    if staging["mode"] != "unstage":
        return Staging(staging["generation"] - 1)
    mint = Pubkey.from_string(staging["mint"])
    return Staging(staging["generation"], mint, staging["amount_in"])


def context_of(case: dict[str, Any]) -> dict[str, Any]:
    program = Pubkey.from_string(case["program_id"])
    encoded = [case["swap"]["main_route"], case["swap"]["second_route"]]
    if "staging" in case:
        encoded.append(case["staging"]["route"])
    routes = [
        PriceRoute.from_account(Account(program, bytes.fromhex(route)), program)
        for route in encoded
    ]
    table = case["served"]["lookup_table"]
    return {
        "operator": Pubkey.from_string(case["swapper"]["actor"]),
        "vault": replace(vault_of(case, "swapper"), staging=staging_of(case)),
        "routes": {route.mint: route for route in routes},
        "shards": case["swap"]["shards"],
        "tables": {
            Pubkey.from_string(table["key"]): [Pubkey.from_string(a) for a in table["addresses"]]
        },
        "max_compute_units": 400_000,
        "max_compute_unit_price": 1_000,
    }


CONTEXTS = {CASES.index(case): context_of(case) for case in SWAPS}


def judge(verdict: dict[str, Any], **changes: Any) -> VerifiedTransaction:
    context = {**CONTEXTS[verdict["case"]], **changes}
    request = SwapRequest(
        context["vault"].address,
        SwapDirection(verdict["direction"]),
        int(verdict["amount"]),
        verdict["slippage_bps"],
        SwapMode(verdict["mode"]),
    )
    served = verdict["quote"]["tx_base64"] or CASES[verdict["case"]]["served"]["tx_base64"]
    answered = request.request_id if verdict["answers_request"] else "another"
    quote = {**verdict["quote"], "tx_base64": served, "request_id": answered}
    floor = int(verdict["floor"])
    staged = {mint: floor for mint in context["routes"]}
    context = {"min_output": floor, "min_staged_output": staged, **context}
    return verify_vault_swap(request, quote, **context)


def is_legacy(verdict: dict[str, Any]) -> bool:
    encoded = verdict["quote"]["tx_base64"]
    raw = base64.b64decode(encoded) if encoded else b""
    return bool(raw) and not raw[1 + 64 * raw[0]] & 0x80


def test_swap_verdicts_match_the_rust_sdk() -> None:
    accepted = 0
    for index, verdict in enumerate(VERDICTS):
        try:
            judge(verdict)
            found = True
        except VerificationError:
            found = False
        want = verdict["accepted"] and not is_legacy(verdict)
        assert found is want, f"verdict {index}"
        accepted += found
    assert accepted > 40


class ChainAccounts:
    """The vault, its price routes and its lookup table, as an RPC returns them."""

    def __init__(self, case: dict[str, Any]) -> None:
        self.context = context_of(case)
        vault = self.context["vault"]
        program = vault.program_id
        self.found = {vault.address: vault_account(vault)}
        for route in (case["swap"]["main_route"], case["swap"]["second_route"]):
            self.add_route(program, route)
        if "staging" in case:
            self.add_route(program, case["staging"]["route"])
        for table, addresses in self.context["tables"].items():
            self.found[table] = table_account(addresses)

    def add_route(self, program: Pubkey, route: str) -> None:
        account = Account(program, bytes.fromhex(route))
        mint = PriceRoute.from_account(account, program).mint
        self.found[price_route_address(mint, program)] = account

    async def get(self, addresses: Any) -> list[Account | None]:
        return [self.found.get(address) for address in addresses]


@pytest.mark.parametrize("case", SWAPS, ids=lambda case: str(CASES.index(case)))
def test_the_swapper_reads_the_chain_and_signs(case: dict[str, Any]) -> None:
    accounts = ChainAccounts(case)
    vault, swap = accounts.context["vault"], case["swap"]
    request = SwapRequest(
        vault.address,
        SwapDirection(swap["direction"]),
        swap["amount"],
        swap["slippage_bps"],
        SwapMode(swap.get("mode") or "rebalance"),
    )
    staging = case.get("staging")
    quote = {
        "request_id": request.request_id,
        "execution_id": "04" * 32,
        "mode": request.mode.value,
        "in_amount": str(staging["amount_in"] if staging else swap["amount"]),
        "quoted_out_amount": str(swap["quoted_out_amount"]),
        "minimum_out_amount": str(swap["minimum_out_amount"]),
        "staging": "none" if not staging else "unstage" if vault.staging.amount else "stage",
    }
    signer = KeypairSigner(Keypair())
    mint = Pubkey.from_string(staging["mint"]) if staging else None
    minimum = swap["minimum_out_amount"]
    accepted = {mint: minimum} if mint else {}
    raw = base64.b64decode(case["served"]["tx_base64"])
    raw = raw.replace(bytes(accounts.context["operator"]), bytes(signer.pubkey))

    def sign(
        valid_until: int,
        min_staged_output: dict[Pubkey, int] = accepted,
        min_output: int = minimum,
        **settings: Any,
    ) -> bytes:
        old, new = (at.to_bytes(8, "little") for at in (swap["valid_until"], valid_until))
        served = {
            **quote,
            "valid_until": valid_until,
            "tx_base64": base64.b64encode(raw.replace(old, new)).decode(),
        }
        settings = {
            "second_mint": vault.second_mint,
            "program_id": vault.program_id,
            **settings,
        }
        swapper = VaultSwapper(accounts, signer, vault.address, **settings)
        submit = asyncio.run(
            swapper.sign(
                request, served, min_output=min_output, min_staged_output=min_staged_output
            )
        )
        assert submit["execution_id"] == quote["execution_id"]
        return base64.b64decode(submit["signed_tx_base64"])

    with pytest.raises(VerificationError, match="expired"):
        sign(swap["valid_until"])
    later = int(time.time()) + 60
    signed = sign(later)
    assert Signature.from_bytes(signed[1:65]).verify(signer.pubkey, signed[65:])
    assert len(signed) == len(raw)
    for second_mint in (vault.main_mint, key(9)):
        with pytest.raises(VerificationError, match="second mint"):
            sign(later, second_mint=second_mint)
    if swap.get("mode") == "recovery":
        with pytest.raises(VerificationError, match="from other accounts"):
            sign(later, price_shards=(9,))

    stages = quote["staging"] == "stage"
    if stages:
        sign(later, min_output=minimum + 1)
    else:
        with pytest.raises(VerificationError, match="below yours"):
            sign(later, min_output=minimum + 1)
    if mint is not None:
        other = key(77)
        route = bytearray.fromhex(case["staging"]["route"])
        route[8:40] = bytes(other)
        accounts.add_route(vault.program_id, route.hex())
        for refused in ({}, {other: 1}):
            with pytest.raises(VerificationError, match="do not accept"):
                sign(later, refused)
        sign(later, {other: 1 << 63, mint: minimum})
        if stages:
            with pytest.raises(VerificationError, match="do not accept"):
                sign(later, {mint: 0})
            with pytest.raises(VerificationError, match="below yours"):
                sign(later, {other: 1, mint: minimum + 1})
        else:
            sign(later, {mint: 0})


def served_verdict(case: dict[str, Any]) -> dict[str, Any]:
    """A case's own swap in the form of the shared verdicts."""
    swap, staging = case["swap"], case.get("staging")
    mode = swap.get("mode") or "rebalance"
    return {
        "case": CASES.index(case),
        "answers_request": True,
        "mode": mode,
        "direction": swap["direction"],
        "amount": str(swap["amount"]),
        "slippage_bps": swap["slippage_bps"],
        "floor": "1",
        "quote": {
            "mode": mode,
            "in_amount": str(staging["amount_in"] if staging else swap["amount"]),
            "quoted_out_amount": str(swap["quoted_out_amount"]),
            "minimum_out_amount": str(swap["minimum_out_amount"]),
            "valid_until": swap["valid_until"],
            "staging": staging["mode"] if staging else "none",
            "tx_base64": case["served"]["tx_base64"],
        },
    }


def test_slippage_is_checked_apart_from_the_minimum() -> None:
    verdict = served_verdict(CASES[14])
    assert verdict["slippage_bps"] == 50

    def quoted(amount: int) -> dict[str, Any]:
        quote = {**verdict["quote"], "minimum_out_amount": "1990", "quoted_out_amount": str(amount)}
        return {**verdict, "quote": quote}

    judge(quoted(2001))
    with pytest.raises(VerificationError, match="slippage"):
        judge(quoted(2002))


DIRECT, STAGE, UNSTAGE, RECOVERY = 14, 18, 19, 20


@pytest.mark.parametrize(
    ("at", "match", "asked", "quoted"),
    [
        (DIRECT, "a different request", {"answers_request": False}, {}),
        (DIRECT, "a different request", {}, {"mode": "closing"}),
        (RECOVERY, "back to the main mint", {"direction": "main_to_second"}, {}),
        (DIRECT, "unknown staging step", {}, {"staging": "both"}),
        (DIRECT, "spends a different amount", {}, {"in_amount": "1000001"}),
        (DIRECT, "spends a different amount", {"amount": "0"}, {"in_amount": "0"}),
        (DIRECT, "slippage", {"slippage_bps": 10_001}, {}),
        (DIRECT, "slippage", {"slippage_bps": -1}, {"minimum_out_amount": "2001"}),
        (DIRECT, "slippage", {}, {"quoted_out_amount": "0"}),
        (DIRECT, "slippage", {"slippage_bps": 10_000}, {"minimum_out_amount": "0"}),
        (DIRECT, "different data", {"slippage_bps": 10_000}, {"minimum_out_amount": "1"}),
        (DIRECT, "different data", {}, {"minimum_out_amount": "2000"}),
        (DIRECT, "different data", {"slippage_bps": 0}, {"minimum_out_amount": "2000"}),
        (DIRECT, "different data", {}, {"minimum_out_amount": str(2**64 - 1)}),
        *(
            (DIRECT, "malformed", {}, {"minimum_out_amount": amount})
            for amount in (1990, "+1990", "19_90", " 1990", "\u0661", "", str(2**64))
        ),
        *((DIRECT, "validity", {}, {"valid_until": at}) for at in (0, -1, 2**64)),
    ],
)
def test_a_swap_that_was_not_asked_for_is_refused(
    at: int, match: str, asked: dict[str, Any], quoted: dict[str, Any]
) -> None:
    verdict = served_verdict(CASES[at])
    judge(verdict)
    quote = {**verdict["quote"], **quoted}
    with pytest.raises(VerificationError, match=match):
        judge({**verdict, **asked, "quote": quote})


@pytest.mark.parametrize(
    ("at", "match", "staging"),
    [
        (STAGE, "already has a staged amount", Staging(2, key(9), 1)),
        (STAGE, "generation overflows", Staging(2**64 - 1)),
        (UNSTAGE, "nothing staged", Staging(3)),
        (UNSTAGE, "staged a different mint", Staging(3, key(9), 900_000)),
    ],
)
def test_a_swap_for_another_staging_slot_is_refused(at: int, match: str, staging: Staging) -> None:
    vault = replace(CONTEXTS[at]["vault"], staging=staging)
    with pytest.raises(VerificationError, match=match):
        judge(served_verdict(CASES[at]), vault=vault)


def test_a_swap_of_another_vault_is_refused() -> None:
    context, verdict = CONTEXTS[DIRECT], served_verdict(CASES[DIRECT])
    request = SwapRequest(key(9), SwapDirection.MAIN_TO_SECOND, 1_000_000, 50)
    quote = {**verdict["quote"], "request_id": request.request_id}
    with pytest.raises(VerificationError, match="a different vault"):
        verify_vault_swap(request, quote, min_output=1, min_staged_output={}, **context)
    with pytest.raises(VerificationError, match="price route of the vault's mints"):
        judge(verdict, routes={})


def test_a_tampered_swap_is_refused() -> None:
    def refused(at: int, match: str, change: Any, **changes: Any) -> None:
        verdict, tables = served_verdict(CASES[at]), CONTEXTS[at]["tables"]
        quote = verdict["quote"]
        changed_tx = recompile(quote["tx_base64"], tables, tables, change)
        with pytest.raises(VerificationError, match=match):
            judge({**verdict, "quote": {**quote, "tx_base64": changed_tx}}, **changes)

    def swap(change: Any) -> Any:
        def apply(instructions: list[Instruction]) -> None:
            data, accounts = instructions[-1].data, instructions[-1].accounts
            data, accounts = change(data, accounts)
            instructions[-1] = Instruction(instructions[-1].program_id, data, accounts)

        return apply

    def account(at: int, pubkey: Pubkey) -> Any:
        meta = AccountMeta(pubkey, False, False)
        return swap(lambda data, accounts: (data, [*accounts[:at], meta, *accounts[at + 1 :]]))

    refused(DIRECT, "number of instructions", lambda ixs: ixs.append(ixs[-1]))
    refused(DIRECT, "number of instructions", lambda ixs: ixs.pop(0))
    refused(DIRECT, "malformed", swap(lambda data, accounts: (data, accounts[:5])))
    refused(DIRECT, "truncated", swap(lambda data, accounts: (data[:9], accounts)))
    refused(STAGE, "truncated", swap(lambda data, accounts: (data, accounts[:8])))

    def cut_the_setup(instructions: list[Instruction]) -> None:
        setup = instructions[2]
        instructions[2] = Instruction(setup.program_id, setup.data, setup.accounts[:3])

    refused(STAGE, "unexpected instruction", cut_the_setup)
    main = CONTEXTS[STAGE]["vault"].main_mint
    refused(STAGE, "cannot be the staging mint", account(7, main), min_staged_output={main: 1})
    refused(STAGE, "unknown token program", account(8, key(9)))


def hop(
    source: int,
    target: int,
    rest: int = 0,
    size: int = 1,
    scale: tuple[int, int, int] | None = None,
) -> dict[str, Any]:
    """A served hop that names its vault, source, destination and `rest` more accounts."""
    return {
        "ends": (key(source), key(target)),
        "rest": [key(80)] * rest,
        "size": size,
        "scale": scale,
    }


def path(count: int, **options: Any) -> list[dict[str, Any]]:
    return [
        hop(INPUT + at, OUTPUT if at == count - 1 else INPUT + at + 1, **options)
        for at in range(count)
    ]


INPUT, OUTPUT = 60, 70
ROUTE_CASE = CONTEXTS[DIRECT]
SHARES = _Asset(ROUTE_CASE["vault"].share_mint, TOKEN_PROGRAM).held_by(ROUTE_CASE["vault"].address)


def swap_of(context: dict[str, Any], case: dict[str, Any], served: Instruction) -> _Swap:
    vault: Vault = context["vault"]
    verdict = served_verdict(case)
    request = SwapRequest(
        vault.address,
        SwapDirection(verdict["direction"]),
        int(verdict["amount"]),
        verdict["slippage_bps"],
        SwapMode(verdict["mode"]),
    )
    return _Swap(
        request,
        verdict["quote"]["staging"],
        context["operator"],
        vault,
        context["routes"],
        context["shards"],
        dict.fromkeys(context["routes"], 1),
        served,
    )


def encode_hops(hops: list[dict[str, Any]]) -> tuple[bytes, list[AccountMeta]]:
    route, accounts = bytes([len(hops)]), []
    for each in hops:
        ends = [_writable(end) for end in each["ends"]]
        named = [_writable(ROUTE_CASE["vault"].address), *ends]
        named += [AccountMeta(rest, False, False) for rest in each["rest"]]
        accounts += [AccountMeta(key(90), False, False), *ends, *named]
        offset, *scale = each["scale"] or (0xFFFF,)
        route += bytes([len(named)]) + each["size"].to_bytes(2, "little")
        route += offset.to_bytes(2, "little")
        route += b"".join(number.to_bytes(8, "little") for number in scale) + bytes(each["size"])
    return route, accounts


def check_hops(route: bytes, accounts: list[AccountMeta]) -> None:
    context = ROUTE_CASE
    served = Instruction(context["vault"].program_id, route, accounts)
    swap = swap_of(context, CASES[DIRECT], served)
    swap._input, swap._output = key(INPUT), key(OUTPUT)
    swap._hops(0, 0)


@pytest.mark.parametrize(
    "hops",
    [
        path(1),
        path(4),
        path(1, rest=61),
        path(2, rest=58),
        path(1, size=1024),
        [hop(INPUT, 61), hop(61, OUTPUT, size=9, scale=(1, 1, 1))],
    ],
)
def test_a_route_reaches_the_programs_limits(hops: list[dict[str, Any]]) -> None:
    route, accounts = encode_hops(hops)
    check_hops(route, accounts)
    for changed_route, changed_accounts in (
        (route + b"0", accounts),
        (route[:-1], accounts),
        (route, accounts[:-1]),
    ):
        with pytest.raises(VerificationError, match="malformed|truncated"):
            check_hops(changed_route, changed_accounts)


@pytest.mark.parametrize(
    ("match", "hops"),
    [
        ("too long", path(5)),
        ("too long", []),
        ("malformed", path(1, rest=62)),
        ("too long", [hop(INPUT, 61, rest=58), hop(61, OUTPUT, rest=59)]),
        ("malformed", path(1, size=0)),
        ("malformed", path(1, size=1025)),
        ("amount offset", path(1, size=9, scale=(0, 1, 1))),
        ("amount offset", [hop(INPUT, 61), hop(61, OUTPUT, size=9, scale=(2, 1, 1))]),
        ("amount offset", [hop(INPUT, 61), hop(61, OUTPUT, size=9, scale=(1, 0, 1))]),
        ("amount offset", [hop(INPUT, 61), hop(61, OUTPUT, size=9, scale=(1, 1, 0))]),
        ("does not lead", [hop(INPUT, 61), hop(65, OUTPUT)]),
        ("does not lead", [hop(INPUT, 61), hop(61, 65)]),
        ("does not lead", [hop(INPUT, OUTPUT), hop(OUTPUT, 62), hop(62, OUTPUT)]),
        ("does not lead", [hop(INPUT, 61), hop(61, INPUT), hop(INPUT, OUTPUT)]),
        *(
            (match, [hop(INPUT, 61), {**hop(61, 62), "rest": [touched]}, hop(62, OUTPUT)])
            for match, touched in (
                ("other token account", key(INPUT)),
                ("other token account", key(OUTPUT)),
                ("your key", ROUTE_CASE["operator"]),
                ("your key", ROUTE_CASE["vault"].share_mint),
                ("your key", SHARES),
            )
        ),
    ],
)
def test_a_route_outside_the_programs_limits_is_refused(
    match: str, hops: list[dict[str, Any]]
) -> None:
    with pytest.raises(VerificationError, match=match):
        check_hops(*encode_hops(hops))


def test_a_hop_names_the_vault_and_its_accounts() -> None:
    route, accounts = encode_hops(path(1))
    for at in range(3, 6):
        without = [*accounts[:at], _writable(key(80)), *accounts[at + 1 :]]
        with pytest.raises(VerificationError, match="does not name"):
            check_hops(route, without)


@pytest.mark.parametrize("case", SWAPS, ids=lambda case: str(CASES.index(case)))
def test_a_route_cannot_write_the_fixed_accounts(case: dict[str, Any]) -> None:
    fixed = 12  # accounts before the prices and the route
    context = context_of(case)
    vault, numbers = context["vault"], bytes(24)
    _, message = _decode(case["served"]["tx_base64"])
    served = _served(message.instructions[-1], _resolve_keys(message, context["tables"]))
    swap = swap_of(context, case, served)
    built = swap._staged(numbers, 1) if "staging" in case else swap._direct(numbers)
    header, accounts, _ = built
    mints = {vault.main_mint, vault.second_mint}
    if "staging" in case:
        mints.add(Pubkey.from_string(case["staging"]["mint"]))
    ends = [_writable(swap._input), _writable(swap._output)]
    for at in (*range(fixed), len(accounts) - 1):
        named = accounts[at].pubkey
        route = [AccountMeta(key(90), False, False), *ends]
        route += [_writable(named), _writable(vault.address), *ends]
        data = header + bytes([1, 4, 1, 0, 255, 255, 7])
        again = swap_of(context, case, Instruction(vault.program_id, data, accounts + route))
        if accounts[at].is_writable or named in mints:
            again.rebuild((0, 1, 0))
        else:
            with pytest.raises(VerificationError, match="read-only account|your key"):
                again.rebuild((0, 1, 0))


FIRST_HOP = 12  # after the fixed accounts of a rebalance swap
REBALANCES = [case for case in SWAPS if not case["swap"].get("mode")]


@pytest.mark.parametrize("case", REBALANCES, ids=lambda case: str(CASES.index(case)))
def test_a_writable_hop_program_is_refused(case: dict[str, Any]) -> None:
    def writable_program(instructions: list[Instruction]) -> None:
        swap = instructions[-1]
        accounts = swap.accounts
        accounts[FIRST_HOP] = AccountMeta(accounts[FIRST_HOP].pubkey, False, True)
        instructions[-1] = Instruction(swap.program_id, swap.data, accounts)

    verdict, tables = served_verdict(case), context_of(case)["tables"]
    judge(verdict)
    quote = verdict["quote"]
    changed_tx = recompile(quote["tx_base64"], tables, tables, writable_program)
    with pytest.raises(VerificationError, match="read-only account writable"):
        judge({**verdict, "quote": {**quote, "tx_base64": changed_tx}})


def test_an_unknown_price_route_is_refused() -> None:
    case = CASES[14]
    program = Pubkey.from_string(case["program_id"])
    route = Account(program, bytes.fromhex(case["swap"]["main_route"]))
    known = PriceRoute.from_account(route, program)
    assert known.feeds and PriceRoute.from_account(changed(route, 951, 1), program) == known
    refused = [changed(route, at, value) for at, value in ((0, 9), (1, 2), (3, 9), (48, 5))]
    refused += [changed(route, 4, 0), changed(route, 4, route.data[4] - 1)]
    long = bytearray(route.data)
    long[4:6] = (641).to_bytes(2, "little")
    clamp = bytes([3]) + bytes(16)
    seven = bytearray(route.data)
    seven[3], seven[4:6] = 0, (7 * len(clamp)).to_bytes(2, "little")
    seven[48 : 48 + 7 * len(clamp)] = 7 * clamp
    refused += [
        Account(program, bytes(long)),
        Account(program, bytes(seven)),
        Account(key(9), route.data),
    ]
    for account in (*refused, None):
        with pytest.raises(VerificationError):
            PriceRoute.from_account(account, program)


def ratios(count: int, discriminator: int = 8, option: int = 1) -> bytes:
    brick = bytes([1]) + bytes(104) + bytes([discriminator]) + bytes(discriminator + 2)
    return count * (brick + bytes([option]) + bytes(2 * option) + bytes(47) + bytes(1))


@pytest.mark.parametrize(
    ("bricks", "accounts", "known"),
    [
        (ratios(3), 6, True),
        (bytes([4]) + bytes(32), 0, True),
        (6 * (bytes([3]) + bytes(16)), 0, True),
        (ratios(4), 8, False),
        (ratios(1, discriminator=9), 2, False),
        (ratios(1, option=2), 2, False),
    ],
)
def test_price_route_factors(bricks: bytes, accounts: int, known: bool) -> None:
    data = bytearray.fromhex(CASES[14]["swap"]["main_route"])
    data[3], data[4:6] = accounts, len(bricks).to_bytes(2, "little")
    data[48 : 48 + len(bricks)] = bricks
    account = Account(key(5), bytes(data))
    if known:
        route = PriceRoute.from_account(account, key(5))
        assert 2 * len(route.ratio_accounts) == accounts and not route.feeds
    else:
        with pytest.raises(VerificationError, match="malformed"):
            PriceRoute.from_account(account, key(5))


def test_a_price_route_of_another_mint_is_refused() -> None:
    accounts = ChainAccounts(CASES[14])
    vault = accounts.context["vault"]
    main, second = (
        price_route_address(mint, vault.program_id) for mint in (vault.main_mint, vault.second_mint)
    )
    accounts.found[main] = accounts.found[second]
    verdict = served_verdict(CASES[14])
    request = SwapRequest(vault.address, SwapDirection.MAIN_TO_SECOND, 1_000_000, 50)
    swapper = VaultSwapper(
        accounts,
        KeypairSigner(Keypair()),
        vault.address,
        second_mint=vault.second_mint,
        program_id=vault.program_id,
    )
    quote = {**verdict["quote"], "request_id": request.request_id}
    with pytest.raises(VerificationError, match="a different mint"):
        asyncio.run(swapper.sign(request, quote, min_output=1))
