"""The shared vectors every Acta SDK and the server are tested against."""

import asyncio
import json
from pathlib import Path
from typing import Any

import pytest
from solders.instruction import Instruction
from solders.keypair import Keypair
from solders.pubkey import Pubkey

from acta_maker_sdk import (
    KeypairSigner,
    Leg,
    LegKind,
    PositionType,
    QuoteError,
    QuoteWindow,
    RfqBinding,
    Scale,
    Terms,
    TermsError,
    chain,
)
from acta_maker_sdk.orders import Order
from acta_maker_sdk.terms import ChainTerms, Lock, Payer

FIXTURES = Path(__file__).parents[2] / "tests" / "fixtures"
SCALE = Scale(quantity=2_000_000, quote_decimals=6, underlying_decimals=6)


def load(name: str) -> Any:
    return json.loads((FIXTURES / name).read_text())


def key(seed: int) -> Pubkey:
    return Pubkey(bytes([seed]) * 32)


def lock(value: Lock) -> dict[str, str]:
    return {value.asset: str(value.atoms)}


@pytest.mark.parametrize(
    "vector", load("open_order_vectors.json"), ids=lambda v: v["input"]["name"]
)
def test_open_order(vector: dict[str, Any]) -> None:
    given, expected = vector["input"], vector["expected"]
    wire = {"settlement": given["settlement"], "legs": given["legs"]}
    if expected.get("error") == "terms":
        with pytest.raises(TermsError):
            Terms.from_wire(wire)
        return
    terms = Terms.from_wire(wire)
    assert terms.to_wire() == wire
    assert terms.negate().negate() == terms
    assert expected["collateral"] == {
        "taker": lock(terms.collateral(SCALE)),
        "maker": lock(terms.maker_collateral(SCALE)),
    }
    price = int(given["price"])
    if "error" in expected:
        with pytest.raises(TermsError):
            terms.open(price)
        return
    opened = terms.open(price)
    fee = terms.fee(price, SCALE, **given["fees"])
    assert (str(fee.gross_premium), str(fee.protocol_fee)) == (
        expected["fee"]["gross"],
        expected["fee"]["protocol"],
    )
    order = Order(
        program_id=key(4),
        is_taker_buy=opened.taker_is_holder,
        terms=opened.chain,
        market=key(1),
        quantity=SCALE.quantity,
        gross_price=opened.price,
        valid_until=123,
        maker=key(2),
        taker=key(3),
        nonce=999,
    )
    assert {
        "gross_price": str(opened.price),
        "is_taker_buy": opened.taker_is_holder,
        "legs": opened.chain.legs.hex(),
        "order_id": order.order_id().hex(),
        "payer": opened.chain.payer,
        "position_type": opened.chain.position_type,
        "strike": str(opened.chain.strike),
    } == {name: value for name, value in expected.items() if name not in ("collateral", "fee")}


def refuses(call: Any, *args: Any, **kwargs: Any) -> bool:
    try:
        call(*args, **kwargs)
    except TermsError:
        return True
    return False


def amounts(vector: dict[str, Any]) -> dict[str, Any]:
    if refuses(Terms.from_wire, vector):
        return {"error": "terms"}
    terms, price, fees = Terms.from_wire(vector), int(vector["price"]), vector["fees"]
    if refuses(terms.fee, 0, SCALE, **fees):
        return {"error": "fees"}
    if refuses(terms.open, price):
        return {"error": "price"}
    scale = Scale(int(vector["quantity"]), vector["quote_decimals"], vector["underlying_decimals"])
    try:
        taker, maker = terms.collateral(scale), terms.maker_collateral(scale)
        fee = terms.fee(price, scale, **fees)
    except TermsError:
        return {"error": "overflow"}
    lowest, highest = terms.price_bounds()
    marks = {
        Leg(LegKind(leg["kind"]), int(leg["strike"]), leg["ratio"]): mark
        for leg, mark in zip(vector["legs"], vector["marks"], strict=True)
    }
    return {
        "price_bounds": {"min": str(lowest), "max": str(highest)},
        "value": terms.value(marks.__getitem__),
        "collateral": {"taker": lock(taker), "maker": lock(maker)},
        "fee": {
            "gross": str(fee.gross_premium),
            "protocol": str(fee.protocol_fee),
            "net": str(fee.net_premium),
            "payer": str(fee.payer_premium),
        },
    }


@pytest.mark.parametrize("vector", load("terms_vectors.json"), ids=lambda v: v["name"])
def test_terms_amounts(vector: dict[str, Any]) -> None:
    assert amounts(vector) == vector["expected"]


STRUCTURES = load("structure_vectors.json")
STRUCTURE_SCALE = Scale(
    int(STRUCTURES["scale"]["quantity"]),
    STRUCTURES["scale"]["quote_decimals"],
    STRUCTURES["scale"]["underlying_decimals"],
)


@pytest.mark.parametrize("vector", STRUCTURES["structures"], ids=lambda v: v["name"])
def test_structures(vector: dict[str, Any]) -> None:
    holder = Terms.from_wire({"settlement": "cash", "legs": vector["input"]})
    assert holder.encode().hex() == vector["encoded"]
    assert holder._worst_and_best() == tuple(int(vector["losses"][s]) for s in ("holder", "writer"))
    assert {
        "holder": str(holder.collateral(STRUCTURE_SCALE).atoms),
        "writer": str(holder.maker_collateral(STRUCTURE_SCALE).atoms),
    } == vector["collateral"]
    for settlement in vector["settlements"]:
        assert holder.payoff(int(settlement["price"])) == int(settlement["payoff"])


@pytest.mark.parametrize("vector", STRUCTURES["collars"])
def test_collars(vector: dict[str, Any]) -> None:
    put = Leg(LegKind.PUT, int(vector["put_strike"]), -1)
    call = Leg(LegKind.CALL, int(vector["call_strike"]), 1)
    holder = Terms("physical", [put, call])
    assert holder.encode().hex() == vector["encoded"]
    amounts = vector["amounts"]
    assert lock(holder.collateral(STRUCTURE_SCALE)) == {"quote": amounts["put_notional"]}
    assert lock(holder.maker_collateral(STRUCTURE_SCALE)) == {"underlying": amounts["underlying"]}


@pytest.mark.parametrize("vector", load("quote_vectors.json"), ids=lambda v: v["name"])
def test_quotes(vector: dict[str, Any], monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("time.time", lambda: vector["now"])
    binding = RfqBinding.from_wire(
        vector["rfq"],
        underlying_decimals=vector["underlying_decimals"],
        quote_decimals=vector["quote_decimals"],
    )
    try:
        quote = asyncio.run(
            binding.sign_quote(
                KeypairSigner(Keypair.from_seed(bytes.fromhex(vector["signer_seed"]))),
                price=int(vector["price"]),
                valid_until=vector["valid_until"],
                nonce=int(vector["nonce"]),
                maker_owner=Pubkey.from_string(vector["maker_owner"]),
                window=QuoteWindow.from_wire(vector),
                terms=Terms.from_wire(vector["terms"]),
            )
        )
    except QuoteError:
        quote = None
    assert quote == vector["quote"]


VALID_PREIMAGES = [
    v for v in load("order_preimage_vectors.json") if v["valid"] and v["args"]["chain_id"] == "0"
]


@pytest.mark.parametrize("vector", VALID_PREIMAGES, ids=lambda v: v["name"])
def test_order_preimage(vector: dict[str, Any]) -> None:
    args = vector["args"]
    order = Order(
        program_id=Pubkey(bytes.fromhex(args["program_id"])),
        is_taker_buy=args["is_taker_buy"],
        terms=ChainTerms(
            position_type=PositionType(args["position_type"]),
            strike=int(args["strike"]),
            legs=bytes.fromhex(args.get("legs", "")),
            payer=Payer(args.get("payer", 0)),
        ),
        market=Pubkey(bytes.fromhex(args["market"])),
        quantity=int(args["quantity"]),
        gross_price=int(args["gross_price"]),
        valid_until=int(args["valid_until"]),
        maker=Pubkey(bytes.fromhex(args["maker"])),
        taker=Pubkey(bytes.fromhex(args["taker"])),
        nonce=int(args["nonce"]),
    )
    assert order.preimage().hex() == vector["preimage_hex"]
    assert order.order_id().hex() == vector["order_id"]


def wire(instructions: list[Instruction]) -> list[dict[str, Any]]:
    return [
        {
            "program_id": str(ix.program_id),
            "data": bytes(ix.data).hex(),
            "accounts": [
                {"pubkey": str(a.pubkey), "signer": a.is_signer, "writable": a.is_writable}
                for a in ix.accounts
            ],
        }
        for ix in instructions
    ]


def test_maker_instructions() -> None:
    owner, payer, underlying, quote, position, market = map(key, range(1, 7))
    mints: dict[str, Any] = {
        "underlying_mint": underlying,
        "quote_mint": quote,
        "underlying_token_program": chain.TOKEN_2022_PROGRAM,
        "fee_payer": payer,
    }
    call, put = PositionType.COVERED_CALL, PositionType.CASH_SECURED_PUT
    amount = 1_000_000
    built = {
        "maker_deposit": chain.maker_deposit(owner, quote, amount, fee_payer=payer),
        "maker_deposit_sol": chain.maker_deposit_sol(owner, amount, fee_payer=payer),
        "maker_withdraw": chain.maker_withdraw(owner, quote, amount, fee_payer=payer),
        "update_quote_signing_key": [chain.update_quote_signing_key(owner, key(7))],
        "fund_call": chain.fund_position(owner, position, market, call, **mints),
        "fund_put": chain.fund_position(owner, position, market, put, **mints),
        "withdraw_call": chain.withdraw_position_funds(owner, position, market, call, **mints),
        "withdraw_put": chain.withdraw_position_funds(owner, position, market, put, **mints),
    }
    assert {name: wire(ixs) for name, ixs in built.items()} == load("maker_ix_vectors.json")
