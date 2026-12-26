from decimal import Decimal
from typing import Any

import pytest
from test_vectors import load

from acta_maker_sdk import Leg, LegKind, Scale, Settlement, Terms, TermsError, price_from_float
from acta_maker_sdk.terms import I64_MAX, I64_MIN, U64_MAX

CALL, PUT = LegKind.CALL, LegKind.PUT
K = 1_000_000_000
SCALE = Scale(quantity=1_000_000, quote_decimals=6, underlying_decimals=6)
SPREAD = [Leg(CALL, 100 * K, 1), Leg(CALL, 110 * K, -1)]


@pytest.mark.parametrize("kind", LegKind)
def test_a_leg_kind_may_be_a_plain_string(kind: LegKind) -> None:
    typed = Terms("physical", [Leg(kind, 110 * K, -1)])
    plain = Terms("physical", [Leg(kind.value, 110 * K, -1)])  # type: ignore[arg-type]
    assert plain.open(-K) == typed.open(-K)
    assert plain.collateral(SCALE) == typed.collateral(SCALE)
    assert plain.to_wire() == typed.to_wire()


def test_price_bounds_match_open() -> None:
    checked = 0
    for vector in load("open_order_vectors.json"):
        given = vector["input"]
        try:
            terms = Terms(given["settlement"], Terms.from_wire(given).legs)
        except TermsError:
            continue
        checked += 1
        lowest, highest = terms.price_bounds()
        for price in (lowest - 1, lowest, 0, highest, highest + 1):
            if lowest <= price <= highest:
                terms.open(price)
            else:
                with pytest.raises(TermsError):
                    terms.open(price)
    assert checked > 10


@pytest.mark.parametrize(
    ("settlement", "legs", "bounds"),
    [
        ("physical", [Leg(CALL, 100 * K, 1)], (1, I64_MAX)),
        ("physical", [Leg(PUT, 100 * K, -1)], (I64_MIN, -1)),
        ("physical", [Leg(PUT, 90 * K, 1), Leg(CALL, 120 * K, -1)], (I64_MIN, 90 * K - 1)),
        ("physical", [Leg(PUT, 90 * K, -1), Leg(CALL, 120 * K, 1)], (1 - 90 * K, I64_MAX)),
        ("cash", SPREAD, (0, 10 * K - 1)),
        ("cash", [Leg(PUT, U64_MAX, 1)], (0, I64_MAX)),
    ],
)
def test_price_bounds(settlement: str, legs: list[Leg], bounds: tuple[int, int]) -> None:
    assert Terms(settlement, legs).price_bounds() == bounds


@pytest.mark.parametrize(
    ("settlement", "legs", "holds"),
    [
        ("physical", [Leg(CALL, 100 * K, 1)], True),
        ("physical", [Leg(PUT, 100 * K, -1)], False),
        ("physical", [Leg(PUT, 90 * K, 1), Leg(CALL, 120 * K, -1)], False),
        ("physical", [Leg(PUT, 90 * K, -1), Leg(CALL, 120 * K, 1)], True),
        ("cash", SPREAD, True),
        ("cash", [Leg(CALL, 100 * K, -1), Leg(CALL, 110 * K, 1)], False),
        ("cash", [Leg(PUT, 80 * K, 1), Leg(PUT, 90 * K, -1), *SPREAD], None),
    ],
)
def test_taker_holds(settlement: str, legs: list[Leg], holds: bool | None) -> None:
    assert Terms(settlement, legs).taker_holds() is holds


@pytest.mark.parametrize(
    ("settlement", "legs"),
    [
        (Settlement.CASH, []),
        (Settlement.CASH, [Leg(PUT, strike * K, 1) for strike in range(1, 6)]),
        (Settlement.CASH, [Leg(PUT, 100 * K, 5)]),
        (Settlement.CASH, [Leg(PUT, 100 * K, 0)]),
        (Settlement.CASH, [Leg(PUT, 0, 1), Leg(PUT, 100 * K, 1)]),
        (Settlement.CASH, [Leg(PUT, 100 * K, 1), Leg(PUT, 100 * K, 2)]),
        (Settlement.CASH, [Leg(CALL, 100 * K, 2), Leg(CALL, 110 * K, -1)]),
        (Settlement.PHYSICAL, [Leg(CALL, 100 * K, 2)]),
        (Settlement.PHYSICAL, [Leg(PUT, 90 * K, 1), Leg(CALL, 120 * K, 1)]),
        (Settlement.PHYSICAL, [Leg(PUT, 90 * K, 2), Leg(CALL, 120 * K, -2)]),
        (Settlement.PHYSICAL, [Leg(PUT, 90 * K, 1), Leg(CALL, 90 * K, -1)]),
    ],
)
def test_refused_packages(settlement: Settlement, legs: list[Leg]) -> None:
    with pytest.raises(TermsError):
        Terms(settlement, legs)


def test_amounts_at_their_limits() -> None:
    def atoms(strike: int, ratio: int, scale: Scale) -> int:
        return Terms("cash", [Leg(PUT, strike, ratio)]).collateral(scale).atoms

    assert atoms(1, -4, Scale(K, 6, 6)) == 4
    assert atoms(1, 4, Scale(K, 6, 6)) == 0
    assert atoms(K, -1, Scale(U64_MAX, 18, 18)) == U64_MAX
    assert atoms(2 * K, -1, Scale(3, 18, 0)) == 6 * 10**18

    half, wide = Scale(1, 6, 6), Terms("cash", [Leg(PUT, 3 * K // 2, 1)])
    assert wide.fee(K, half, premium_bps=0, volume_bps=10_000) == (1, 2, 0, 2)
    assert wide.fee(K, half, premium_bps=0, volume_bps=0) == (1, 0, 1, 1)
    option = Terms("physical", [Leg(CALL, 3 * K // 2, 1)])
    assert option.fee(3 * K, half, premium_bps=10_000, volume_bps=10_000) == (3, 1, 2, 3)
    legs = [Leg(PUT, K, 1), Leg(PUT, 2 * K, -1), Leg(CALL, 3 * K, 1), Leg(CALL, 4 * K, -1)]
    with pytest.raises(TermsError, match="overflow"):
        Terms("cash", legs).fee(0, Scale(U64_MAX, 6, 6), premium_bps=0, volume_bps=0)


def test_refused_amounts() -> None:
    put = Terms("physical", [Leg(PUT, U64_MAX, -1)])
    rates: dict[str, Any] = {"premium_bps": 10_000, "volume_bps": 10_000}
    put.fee(-K, SCALE, **rates)
    with pytest.raises(TermsError, match="overflow"):
        put.collateral(Scale(U64_MAX, 6, 6))
    with pytest.raises(TermsError, match="overflow"):
        Terms("cash", [Leg(PUT, U64_MAX, -1)]).collateral(Scale(U64_MAX, 6, 6))
    for scale in (Scale(1, 19, 6), Scale(1, 6, 19)):
        with pytest.raises(TermsError, match="decimals"):
            put.collateral(scale)
    for rate in rates:
        with pytest.raises(TermsError, match="fee rate"):
            put.fee(-K, SCALE, **{**rates, rate: 10_001})


def test_a_decimal_price_is_exact() -> None:
    assert price_from_float(Decimal("0.1"), round_up=True) == 100_000_000
    assert price_from_float(0.1, round_up=True) == 100_000_001


def test_a_price_outside_the_wire_is_refused() -> None:
    largest = Decimal(I64_MAX) / K
    assert price_from_float(largest, round_up=False) == I64_MAX
    assert price_from_float(Decimal(I64_MIN) / K, round_up=False) == I64_MIN
    for value in (float("nan"), float("inf"), 1e10, -1e10):
        with pytest.raises(TermsError):
            price_from_float(value, round_up=False)
