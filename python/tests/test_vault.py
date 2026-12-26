import asyncio
import base64
import time
from collections.abc import Callable, Sequence
from dataclasses import replace
from typing import Any

import pytest
from solders.address_lookup_table_account import AddressLookupTableAccount
from solders.instruction import AccountMeta, Instruction
from solders.keypair import Keypair
from solders.message import MessageV0
from solders.pubkey import Pubkey
from solders.signature import Signature
from solders.transaction import VersionedTransaction
from test_vectors import key, load, wire

from acta_maker_sdk import Leg, LegKind, PositionType, Settlement, Terms
from acta_maker_sdk import chain as ix
from acta_maker_sdk.orders import ACTA_PROGRAM_ID, KeypairSigner
from acta_maker_sdk.quote import market_pda
from acta_maker_sdk.rpc import Account
from acta_maker_sdk.vault import (
    LOOKUP_TABLE_PROGRAM,
    Maker,
    Staging,
    Vault,
    VaultTrade,
    VaultTrader,
    VerificationError,
    VerifiedTransaction,
    _build_open,
    _pda,
    _resolve_keys,
    hot_authority,
    lookup_table_addresses,
    verify_vault_open,
)

CASES = [
    case
    for name in ("vault_served_tx.json", "vault_served_taker_buy_tx.json")
    for case in load(name)
    if case["kind"] in ("vault_taker", "vault_to_vault", "vault_taker_buy", "vault_to_vault_buy")
]


def vault_of(case: dict[str, Any], side: str) -> Vault:
    fields = case[side]

    def named(name: str) -> Pubkey:
        return Pubkey.from_string(fields[name])

    return Vault(
        vault_id=bytes.fromhex(fields["vault_id"]),
        delegate=named("delegate_authority"),
        main_mint=named("main_mint"),
        second_mint=named("second_mint"),
        share_mint=named("share_mint"),
        main_token_program=named("main_token_program"),
        second_token_program=named("second_token_program"),
        program_id=Pubkey.from_string(case["program_id"]),
    )


def request_of(case: dict[str, Any]) -> dict[str, Any]:
    buys = case["kind"].endswith("buy")
    position = case["position"]
    kind = LegKind.PUT if position["is_put"] else LegKind.CALL
    side = 1 if buys else -1
    own, other = ("holder", "writer") if buys else ("writer", "holder")
    counterparty: Maker | Vault
    if "vault_to_vault" in case["kind"]:
        counterparty = vault_of(case, other)
    else:
        counterparty = Maker(
            Pubkey.from_string(case["maker_owner"]), Pubkey.from_string(position["quote_signer"])
        )
    table = case["served"]["lookup_table"]
    return {
        "served": {
            "order_id": position["order_id"],
            "tx_base64": case["served"]["tx_base64"],
            "signature_deadline_at": int(time.time()) + 60,
        },
        "trade": VaultTrade(
            underlying_mint=Pubkey.from_string(position["underlying_mint"]),
            quote_mint=Pubkey.from_string(position["quote_mint"]),
            expiry_ts=position["expiry_ts"],
            terms=Terms(Settlement.PHYSICAL, [Leg(kind, position["strike"], side)]),
            quantity=position["quantity"],
            price=side * position["price"],
            valid_until=position["valid_until"],
            nonce=position["nonce"],
        ),
        "keeper": Pubkey.from_string(case["keeper"]),
        "operator": Pubkey.from_string(case[own]["actor"]),
        "vault": vault_of(case, own),
        "counterparty": counterparty,
        "tables": {
            Pubkey.from_string(table["key"]): [Pubkey.from_string(a) for a in table["addresses"]]
        },
        "max_compute_units": 400_000,
        "max_compute_unit_price": 1_000,
    }


def verify(request: dict[str, Any], **changes: Any) -> VerifiedTransaction:
    fields = {**request, **changes}
    return verify_vault_open(fields.pop("served"), fields.pop("trade"), **fields)


@pytest.mark.parametrize("case", CASES, ids=lambda c: c["kind"])
def test_served_transactions_verify(case: dict[str, Any]) -> None:
    request = request_of(case)
    verify(request)
    trade = request["trade"]
    changes: list[dict[str, Any]] = [
        {"trade": replace(trade, quantity=trade.quantity + 1)},
        {"trade": replace(trade, nonce=trade.nonce + 1)},
        {"trade": replace(trade, valid_until=trade.valid_until - 1)},
        {"keeper": key(9)},
        {"operator": key(9)},
        {"vault": replace(request["vault"], vault_id=bytes([9]) * 32)},
        {"vault": replace(request["vault"], share_mint=key(9))},
        {"counterparty": Maker(key(9), key(9))},
        {"tables": {}},
        {"max_compute_units": 1},
        {"max_compute_unit_price": 1},
    ]
    for change in changes:
        with pytest.raises(VerificationError):
            verify(request, **change)


@pytest.mark.parametrize("case", CASES, ids=lambda c: c["kind"])
def test_any_changed_byte_is_refused(case: dict[str, Any]) -> None:
    request = request_of(case)
    verify(request)
    raw = base64.b64decode(request["served"]["tx_base64"])
    message = VersionedTransaction.from_bytes(raw).message
    blockhash = raw.index(bytes(message.account_keys[-1])) + 32
    free = {*range(1, 1 + 64 * raw[0]), *range(blockhash, blockhash + 32)}
    for budget in message.instructions[:2]:
        at = raw.index(bytes(budget.data), blockhash)
        free |= set(range(at + 1, at + len(budget.data)))
    for at in range(len(raw)):
        if at in free:
            continue
        changed = bytearray(raw)
        changed[at] ^= 1
        served = {**request["served"], "tx_base64": base64.b64encode(changed).decode()}
        with pytest.raises(VerificationError):
            verify(request, served=served)
            pytest.fail(f"accepted a change at byte {at}")


Tables = dict[Pubkey, list[Pubkey]]


def recompile(
    tx_base64: str,
    tables: Tables,
    new_tables: Tables,
    change: Callable[[list[Instruction]], None] = lambda _: None,
    payer: Pubkey | None = None,
) -> str:
    """The same transaction after a change, compiled with other lookup tables."""
    message = VersionedTransaction.from_bytes(base64.b64decode(tx_base64)).message
    assert isinstance(message, MessageV0)
    keys = _resolve_keys(message, tables)
    instructions = [
        Instruction(
            keys[ix.program_id_index][0], ix.data, [AccountMeta(*keys[at]) for at in ix.accounts]
        )
        for ix in message.instructions
    ]
    change(instructions)
    found = [AddressLookupTableAccount(table, keys) for table, keys in new_tables.items()]
    compiled = MessageV0.try_compile(
        payer or message.account_keys[0], instructions, found, message.recent_blockhash
    )
    signatures = [Signature.default()] * compiled.header.num_required_signatures
    return base64.b64encode(bytes(VersionedTransaction.populate(compiled, signatures))).decode()


@pytest.mark.parametrize("case", CASES, ids=lambda c: c["kind"])
def test_opens_have_the_wire_shape_the_venue_promises(case: dict[str, Any]) -> None:
    request = request_of(case)
    [(table, addresses)] = request["tables"].items()

    def verify_with(tables: Tables) -> None:
        served = request["served"]
        tx_base64 = recompile(served["tx_base64"], request["tables"], tables)
        verify(request, served={**served, "tx_base64": tx_base64}, tables=tables)

    verify_with({table: addresses})
    with pytest.raises(VerificationError, match="does not use a lookup table"):
        verify_with({})
    with pytest.raises(VerificationError, match="too large"):
        verify_with({table: addresses[:1]})
    opening = _build_open(
        *(request[name] for name in ("trade", "keeper", "operator", "vault", "counterparty"))
    )
    for create in opening.token_accounts:
        for fixed in create.accounts[1:3]:
            with pytest.raises(VerificationError, match="loaded from a lookup table"):
                verify_with({table: [*addresses, fixed.pubkey]})


SERVED = load("vault_served_tx.json")
REFUSALS = [row for row in load("vault_open_refusals.json") if SERVED[row["case"]] in CASES]


@pytest.mark.parametrize("row", REFUSALS, ids=lambda row: row["refusal"])
def test_opens_the_rust_sdk_refuses_for_their_wire_shape(row: dict[str, Any]) -> None:
    request = request_of(SERVED[row["case"]])
    tables = {
        Pubkey.from_string(table["key"]): [Pubkey.from_string(a) for a in table["addresses"]]
        for table in row["lookup_tables"]
    }
    served = {**request["served"], "tx_base64": row["tx_base64"]}
    refusals = {
        "legacy": "not a canonical version 0",
        "no_lookup_table": "does not use a lookup table",
        "too_large": "too large",
        "position_in_lookup_table": "loaded from a lookup table",
    }
    with pytest.raises(VerificationError, match=refusals[row["refusal"]]):
        verify(request, served=served, tables=tables)


@pytest.mark.parametrize("vector", load("vault_open_vectors.json"), ids=lambda v: v["name"])
def test_open_instructions(vector: dict[str, Any]) -> None:
    def vault(seed: int, main: Pubkey, second: Pubkey) -> Vault:
        programs = {key(3): ix.TOKEN_2022_PROGRAM, key(4): ix.TOKEN_PROGRAM}
        return Vault(
            vault_id=bytes([seed]) * 32,
            delegate=key(seed + 1),
            main_mint=main,
            second_mint=second,
            share_mint=key(seed + 2),
            main_token_program=programs[main],
            second_token_program=programs[second],
        )

    trade = VaultTrade(
        underlying_mint=key(3),
        quote_mint=key(4),
        expiry_ts=2_000_000_000,
        terms=Terms.from_wire(vector["terms"]),
        quantity=2_000_000,
        price=int(vector["price"]),
        valid_until=1_900_000_000,
        nonce=77,
    )
    own = vault(20, key(3), key(4))
    parties: dict[str, Maker | Vault] = {
        "with_maker": Maker(key(2), key(2)),
        "with_vault": vault(30, key(4), key(3)),
    }
    for name, party in parties.items():
        built = _build_open(trade, key(1), key(21), own, party)
        assert built.order_id.hex() == vector[name]["order_id"]
        assert wire([built.instruction]) == [vector[name]["instruction"]]


def test_a_trade_the_vault_cannot_make_is_refused() -> None:
    request = request_of(next(case for case in CASES if case["kind"] == "vault_to_vault"))
    trade, other = request["trade"], request["counterparty"]

    def build(trade: VaultTrade = trade, other: Vault = other) -> None:
        _build_open(trade, request["keeper"], request["operator"], request["vault"], other)

    build()
    build(replace(trade, valid_until=trade.expiry_ts))
    for change in ({"valid_until": trade.expiry_ts + 1}, {"valid_until": 0}, {"quantity": 0}):
        with pytest.raises(VerificationError, match="valid before expiry"):
            build(replace(trade, **change))
    for mints in (
        {"underlying_mint": trade.quote_mint},
        {"underlying_mint": key(9)},
        {"quote_mint": key(9)},
    ):
        with pytest.raises(VerificationError, match="mints are not the vault's"):
            build(replace(trade, **mints))
    for vault in (
        request["vault"],
        replace(other, program_id=key(9)),
        replace(other, main_token_program=key(9)),
        replace(other, second_token_program=key(9)),
    ):
        with pytest.raises(VerificationError, match="same pair"):
            build(other=vault)


def test_a_tampered_open_is_refused() -> None:
    request = request_of(CASES[0])
    served, [(table, addresses)] = request["served"], request["tables"].items()

    def refused(match: str, **changes: Any) -> None:
        with pytest.raises(VerificationError, match=match):
            verify(request, **changes)

    def tampered(change: Callable[[list[Instruction]], None], **options: Any) -> dict[str, Any]:
        tables = request["tables"]
        return {
            **served,
            "tx_base64": recompile(served["tx_base64"], tables, tables, change, **options),
        }

    def without_a_limit(instructions: list[Instruction]) -> None:
        del instructions[0]

    refused("a different order", served={**served, "order_id": "0" * 64})
    refused("number of instructions", served=tampered(lambda ixs: ixs.append(ixs[0])))
    refused("number of instructions", served=tampered(without_a_limit))
    refused("another key pays", served=tampered(lambda _: None, payer=request["operator"]))
    refused("named twice", tables={table: [request["keeper"]] * len(addresses)})
    refused("out of range", tables={table: []})
    refused("missing lookup table", tables={})


def test_only_the_operator_signs() -> None:
    verified = verify(request_of(CASES[0]))
    with pytest.raises(VerificationError, match="not the operator"):
        asyncio.run(verified.sign(KeypairSigner(Keypair())))


def vault_account(vault: Vault) -> Account:
    data = bytearray(712)
    for at, value in {
        0: bytes([9, 1]),
        16: vault.vault_id,
        144: bytes(vault.delegate),
        176: bytes(vault.main_mint),
        208: bytes(vault.second_mint),
        240: bytes(vault.share_mint),
        402: bytes([vault.main_token_program == ix.TOKEN_2022_PROGRAM]),
        403: bytes([vault.second_token_program == ix.TOKEN_2022_PROGRAM]),
        456: bytes(vault.staging.mint or bytes(32)),
        488: vault.staging.amount.to_bytes(8, "little"),
        504: vault.staging.generation.to_bytes(8, "little"),
    }.items():
        data[at : at + len(value)] = value
    return Account(vault.program_id, bytes(data))


def table_account(addresses: Sequence[Pubkey]) -> Account:
    header = bytes([1, 0, 0, 0]) + bytes([255]) * 8 + bytes(44)
    return Account(LOOKUP_TABLE_PROGRAM, header + b"".join(map(bytes, addresses)))


def config_account(program: Pubkey, hot_key: Pubkey) -> Account:
    return Account(program, bytes([6, 1, 0, 1]) + bytes(4) + bytes(hot_key) + bytes(256))


class Chain:
    """Accounts laid out as the program stores them."""

    def __init__(self, request: dict[str, Any]) -> None:
        vault: Vault = request["vault"]
        other: Maker | Vault = request["counterparty"]
        program = vault.program_id
        self.accounts = {
            _pda(program, b"global_config"): config_account(program, request["keeper"]),
            vault.address: vault_account(vault),
        }
        if isinstance(other, Vault):
            self.accounts[other.address] = vault_account(other)
        else:
            profile = bytes([2, 1, 0, 0]) + bytes(other.owner) + bytes(other.quote_signer)
            self.accounts[ix.maker_pda(other.owner, program)] = Account(
                program, profile + bytes(260)
            )
        for address, keys in request["tables"].items():
            self.accounts[address] = table_account(keys)

    async def get(self, addresses: Sequence[Pubkey]) -> list[Account | None]:
        return [self.accounts.get(address) for address in addresses]


FIRST_OF_KIND = list({case["kind"]: case for case in reversed(CASES)}.values())


@pytest.mark.parametrize("case", FIRST_OF_KIND, ids=lambda case: case["kind"])
def test_the_trader_reads_the_chain_and_signs_only_its_slot(case: dict[str, Any]) -> None:
    request = request_of(case)
    keypair = Keypair()
    operator, vault = keypair.pubkey(), request["vault"]
    raw = base64.b64decode(request["served"]["tx_base64"])
    raw = raw.replace(bytes(request["operator"]), bytes(operator))
    served = {**request["served"], "tx_base64": base64.b64encode(raw).decode()}
    chain = Chain(request)
    trader = VaultTrader(chain, KeypairSigner(keypair), vault.address, program_id=vault.program_id)
    other = request["counterparty"]
    maker = other.address if isinstance(other, Vault) else other.owner
    submit = asyncio.run(trader.sign(request["trade"], maker, served))
    signed = VersionedTransaction.from_bytes(base64.b64decode(submit["tx_base64"]))
    assert submit["order_id"] == served["order_id"]
    assert signed.verify_with_results() == [False, True]
    assert bytes(signed)[129:] == raw[129:]

    late = {**served, "signature_deadline_at": int(time.time())}
    with pytest.raises(VerificationError, match="deadline"):
        asyncio.run(trader.sign(request["trade"], maker, late))
    config = _pda(vault.program_id, b"global_config")
    chain.accounts[config] = config_account(vault.program_id, key(9))
    with pytest.raises(VerificationError):
        asyncio.run(trader.sign(request["trade"], maker, served))
    if isinstance(other, Maker):
        chain.accounts[config] = config_account(vault.program_id, request["keeper"])
        profile = ix.maker_pda(maker, vault.program_id)
        found = chain.accounts[profile]
        chain.accounts[profile] = changed(found, 4, found.data[4] ^ 1)
        with pytest.raises(VerificationError, match="does not match its owner"):
            asyncio.run(trader.sign(request["trade"], maker, served))
        chain.accounts[profile] = found
    del chain.accounts[config]
    with pytest.raises(VerificationError, match="missing"):
        asyncio.run(trader.sign(request["trade"], maker, served))


def changed(account: Account, at: int, value: int) -> Account:
    data = bytearray(account.data)
    data[at] = value
    return Account(account.owner, bytes(data))


def test_an_unknown_account_layout_is_refused() -> None:
    request = request_of(CASES[0])
    vault = replace(request["vault"], staging=Staging(3, key(9), 5))
    program, found = vault.program_id, vault_account(vault)
    assert Vault.from_account(vault.address, found, program) == vault
    for at, value in ((3, 3), (4, 4), (5, 1), (12, 3)):
        Vault.from_account(vault.address, changed(found, at, value), program)
    unknown = {0: 8, 1: 2, 3: 4, 4: 5, 5: 2, 6: 1, 12: 4, 13: 1, 15: 128, 16: 0, 402: 2, 403: 2}
    refused = [changed(found, at, value) for at, value in unknown.items()]
    refused += [Account(program, found.data + b"0"), Account(key(9), found.data)]
    for account in (*refused, None):
        with pytest.raises(VerificationError):
            Vault.from_account(vault.address, account, program)
    empty = vault_account(replace(vault, staging=Staging(3)))
    Vault.from_account(vault.address, changed(empty, 5, 2), program)

    config = config_account(program, key(9))
    assert hot_authority(config, program) == key(9)
    for hot_key in (Pubkey(bytes(31) + b"\x01"), Pubkey(b"\x01" + bytes(31))):
        assert hot_authority(config_account(program, hot_key), program) == hot_key
    unknown_configs = [changed(config, at, 2) for at in (0, 1, 3, 4, 7)]
    for account in (*unknown_configs, config_account(program, Pubkey.default())):
        with pytest.raises(VerificationError, match="update the SDK"):
            hot_authority(account, program)

    table = table_account([key(1), key(2)])
    assert lookup_table_addresses(table) == [key(1), key(2)]
    assert lookup_table_addresses(table_account([])) == []
    malformed = [changed(table, at, 0) for at in (0, 4, 11)]
    malformed += [Account(table.owner, table.data[:-1]), Account(key(9), table.data)]
    malformed += [Account(table.owner, table.data[:24])]
    for bad in (*malformed, None):
        with pytest.raises(VerificationError, match="lookup table"):
            lookup_table_addresses(bad)


@pytest.mark.parametrize("vector", load("vault_fund_vectors.json"))
def test_a_vault_funds_its_options_like_the_rust_sdk(vector: dict[str, Any]) -> None:
    programs = {key(3): ix.TOKEN_2022_PROGRAM, key(4): ix.TOKEN_PROGRAM}
    underlying = Pubkey.from_string(vector["underlying_mint"])
    quote = Pubkey.from_string(vector["quote_mint"])
    position = ix.position_pda(bytes.fromhex(vector["order_id"]))
    create, fund = ix.fund_vault_position(
        key(21),
        _pda(ACTA_PROGRAM_ID, b"vault", bytes([20]) * 32),
        position,
        market_pda(ACTA_PROGRAM_ID, underlying, quote, vector["expiry_ts"]),
        PositionType.CASH_SECURED_PUT if vector["is_put"] else PositionType.COVERED_CALL,
        underlying_mint=underlying,
        quote_mint=quote,
        underlying_token_program=programs[underlying],
        quote_token_program=programs[quote],
        fee_payer=key(9),
    )
    assert wire([fund]) == [vector["instruction"]]
    paid = underlying if vector["is_put"] else quote
    assert create == ix.create_token_account(key(9), position, paid, programs[paid])


def test_amounts_are_positive_u64s() -> None:
    for amount in (1, 2**64 - 1):
        ix.maker_deposit(key(1), key(4), amount)
    for amount in (0, -1, 2**64):
        with pytest.raises(ValueError, match="positive u64"):
            ix.maker_deposit(key(1), key(4), amount)
        with pytest.raises(ValueError, match="positive u64"):
            ix.maker_withdraw(key(1), key(4), amount)


def test_wrapping_sol_is_the_deposit_without_the_deposit() -> None:
    create, _, transfer, sync, _ = load("maker_ix_vectors.json")["maker_deposit_sol"]
    assert wire(ix.wrap_sol(key(1), 1_000_000, fee_payer=key(2))) == [create, transfer, sync]
    with pytest.raises(ValueError, match="positive"):
        ix.wrap_sol(key(1), 0)
