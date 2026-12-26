import asyncio
import copy
from typing import Any

import pytest
from solders.keypair import Keypair
from solders.pubkey import Pubkey
from solders.signature import Signature

from acta_maker_sdk import (
    ACTA_PROGRAM_ID,
    KeypairSigner,
    Leg,
    LegKind,
    NonceGenerator,
    QuoteError,
    QuoteWindow,
    RfqBinding,
    SigningError,
    Terms,
    price_from_float,
)
from acta_maker_sdk.orders import check_maker_challenge, check_vault_challenge, sign_verified
from acta_maker_sdk.quote import market_pda

NOW = 1_799_999_000
EXPIRY = 1_800_000_000
WINDOW = QuoteWindow(min_quote_validity_seconds=100, settlement_buffer_seconds=90)
UNDERLYING, QUOTE, TAKER, MAKER = (Pubkey(bytes([seed]) * 32) for seed in range(1, 5))
CALL = {"kind": "call", "strike": "100000000000", "ratio": -1}


def rfq(**changes: Any) -> dict[str, Any]:
    message: dict[str, Any] = {
        "rfq_id": "00000000-0000-0000-0000-000000000001",
        "market_descriptor": {
            "program_id": str(ACTA_PROGRAM_ID),
            "market_pda": str(market_pda(ACTA_PROGRAM_ID, UNDERLYING, QUOTE, EXPIRY)),
            "underlying_mint": str(UNDERLYING),
            "quote_mint": str(QUOTE),
            "expiry_ts": EXPIRY,
        },
        "terms": {"settlement": "physical", "legs": [CALL]},
        "quantity": "1000000",
        "expires_at": NOW + 30,
        "taker_owner": str(TAKER),
        "order_options": {"type": "ladder", "strikes": ["100000000000", "110000000000"]},
        "deal": {"type": "regular"},
        "sent_at": NOW,
    }
    return copy.deepcopy(message | changes)


def bind(message: dict[str, Any]) -> RfqBinding:
    return RfqBinding.from_wire(message, underlying_decimals=6, quote_decimals=6)


def order(binding: RfqBinding, **changes: Any) -> Any:
    fields = {"price": -5_000_000_000, "valid_until": NOW + 300, "nonce": 1}
    return binding.order(
        **{**fields, "maker_owner": MAKER, "window": WINDOW, "now": NOW, **changes}
    )


def test_binding_refuses_a_different_program_or_market() -> None:
    other = rfq()
    other["market_descriptor"]["program_id"] = str(TAKER)
    with pytest.raises(QuoteError, match="program"):
        bind(other)
    moved = rfq()
    moved["market_descriptor"]["expiry_ts"] += 1
    with pytest.raises(QuoteError, match="market"):
        bind(moved)


@pytest.mark.parametrize(
    "changes",
    [
        {"quantity": "0"},
        {"quantity": "many"},
        {"taker_owner": "x"},
        {"deal": {"type": "gift"}},
        {"terms": {"settlement": "physical", "legs": []}},
        {"order_options": {"type": "ladder", "strikes": ["110000000000"]}},
        {"order_options": {"type": "any", "strikes": ["100000000000"]}},
        {"order_options": {"type": "ladder", "strikes": []}},
        {"quantity": "18446744073709551616"},
    ],
)
def test_binding_refuses_malformed_rfqs(changes: dict[str, Any]) -> None:
    with pytest.raises(QuoteError):
        bind(rfq(**changes))
    message = rfq()
    del message[next(iter(changes))]
    with pytest.raises(QuoteError):
        bind(message)


def test_a_ladder_needs_one_option_and_a_market_needs_an_expiry() -> None:
    put, call = ({**CALL, "kind": kind} for kind in ("put", "call"))
    collar = {"settlement": "physical", "legs": [put, {**call, "strike": "1" * 12, "ratio": 1}]}
    with pytest.raises(QuoteError, match="order options"):
        bind(rfq(terms=collar))
    for expiry in (-1, 2**63):
        message = rfq()
        message["market_descriptor"]["expiry_ts"] = expiry
        with pytest.raises(QuoteError, match="expiry"):
            bind(message)


def test_nonces_wrap_and_do_not_repeat(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("secrets.randbits", lambda _: 2**64 - 2)
    nonces = NonceGenerator()
    assert [nonces.next() for _ in range(4)] == [2**64 - 2, 2**64 - 1, 0, 1]


def test_an_open_rfq_binds_with_the_descriptor_of_its_market() -> None:
    row = rfq()
    descriptor = row.pop("market_descriptor")
    row |= {"market_pda": descriptor["market_pda"], "quotes_count": 0, "best_price": None}
    del row["sent_at"]
    with pytest.raises(QuoteError, match="market_descriptor"):
        bind(row)
    assert order(bind({**row, "market_descriptor": descriptor})) == order(bind(rfq()))


NOT_OFFERED = Terms("physical", [Leg(LegKind.CALL, 120_000_000_000, -1)])


@pytest.mark.parametrize(
    ("changes", "message"),
    [
        ({"valid_until": NOW + 99}, "venue minimum"),
        ({"valid_until": EXPIRY + 1}, "market expiry"),
        ({"terms": NOT_OFFERED}, "does not offer these terms"),
        ({"price": -1}, "rounds to zero"),
        ({"price": 0}, "signed by its side"),
        ({"price": 5_000_000_000}, "signed by its side"),
        ({"price": -(2**63) - 1}, "out of range"),
        ({"price": -5e9}, "integers"),
        ({"valid_until": NOW + 300.5}, "integers"),
        ({"nonce": 2**64}, "u64"),
        ({"nonce": -1}, "u64"),
        ({"nonce": 1.0}, "integers"),
    ],
)
def test_order_limits(changes: dict[str, Any], message: str) -> None:
    binding = bind(rfq())
    assert order(binding).gross_price == 5_000_000_000
    for valid_until in (NOW + 100, EXPIRY):
        assert order(binding, valid_until=valid_until).valid_until == valid_until
    assert order(binding, nonce=0).nonce == 0
    assert order(binding, terms=binding.offered_terms[1]).terms.strike == 110_000_000_000
    with pytest.raises(QuoteError, match=message):
        order(binding, **changes)


def test_standing_order_stays_inside_its_handout() -> None:
    deal = {"type": "standing_order", "handout_end": NOW + 400}
    binding = bind(rfq(deal=deal, expires_at=NOW + 60))
    order(binding, valid_until=NOW + 400)
    for valid_until in (NOW + 401, NOW + 150):
        with pytest.raises(QuoteError):
            order(binding, valid_until=valid_until)


def test_signed_quote_verifies(monkeypatch: pytest.MonkeyPatch) -> None:
    monkeypatch.setattr("time.time", lambda: NOW)
    signer = KeypairSigner(Keypair())
    nonce = NonceGenerator().next()
    quote = asyncio.run(
        bind(rfq()).sign_quote(
            signer,
            price=-5_000_000_000,
            valid_until=NOW + 300,
            nonce=nonce,
            maker_owner=MAKER,
            window=WINDOW,
        )
    )
    signature = Signature.from_string(quote["signature"])
    assert signature.verify(signer.pubkey, bytes.fromhex(quote["order_id"]))
    assert quote["price"] == "-5000000000" and quote["nonce"] == str(nonce)


def test_a_wrong_signature_is_refused() -> None:
    class Wrong:
        pubkey = MAKER

        async def sign(self, message: bytes) -> bytes:
            return bytes(Keypair().sign_message(message))

    with pytest.raises(SigningError):
        asyncio.run(sign_verified(Wrong(), b"message"))


def test_a_signer_that_fails_raises_signing_error() -> None:
    class Down:
        pubkey = MAKER

        async def sign(self, message: bytes) -> bytes:
            raise RuntimeError("hsm down")

    class Short:
        pubkey = MAKER

        def sign(self, message: bytes) -> bytes:
            return b"short"

    for signer in (Down(), Short()):
        with pytest.raises(SigningError, match="the signer failed"):
            asyncio.run(sign_verified(signer, b"message"))


def test_login_challenges() -> None:
    head = "Acta RFQ Authentication\n\nSign this message to authenticate your wallet.\n\n"
    body = f"Nonce: {'a' * 64}\nIssued At: 2026-12-25T10:00:00Z\n"
    check_maker_challenge(head + body)
    vault = f"{head}Wallet: {MAKER}\n{body}\nVault: {TAKER}"
    check_vault_challenge(vault, MAKER, TAKER)
    good = head + body
    altered = good.replace("authenticate", "Authenticate"), good.replace("12-25", "13-25")
    for text in ("", "pay me", good + "x", body, vault, *altered):
        with pytest.raises(SigningError):
            check_maker_challenge(text)
    with pytest.raises(SigningError):
        check_vault_challenge(vault, TAKER, MAKER)


def test_price_rounding() -> None:
    assert price_from_float(1.5, round_up=False) == 1_500_000_000
    assert price_from_float(0.1, round_up=True) == price_from_float(0.1, round_up=False) + 1
