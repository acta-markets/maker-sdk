"""Option packages: legs, prices, collateral, fees, and what the program stores."""

from __future__ import annotations

import math
from collections.abc import Callable, Iterable, Mapping
from dataclasses import dataclass, replace
from decimal import Decimal
from enum import IntEnum, StrEnum
from fractions import Fraction
from typing import Any, Literal, NamedTuple

PRICE_SCALE = 1_000_000_000
MAX_LEGS = 4
RATIO_MAX = 4
LEG_BYTES = 10
LEGS_BYTES = 1 + MAX_LEGS * LEG_BYTES
U64_MAX = 2**64 - 1
I64_MIN, I64_MAX = -(2**63), 2**63 - 1


class TermsError(ValueError):
    """The program would not accept this package, price or amount."""


class LegKind(StrEnum):
    CALL = "call"
    PUT = "put"


class Settlement(StrEnum):
    CASH = "cash"
    PHYSICAL = "physical"


class PositionType(IntEnum):
    COVERED_CALL = 0
    CASH_SECURED_PUT = 1
    STRUCTURE = 2
    COLLAR = 3


class Payer(IntEnum):
    HOLDER = 0
    WRITER = 1


@dataclass(frozen=True)
class Leg:
    """One option; a positive ratio means this side is long it. Strikes are at PRICE_SCALE."""

    kind: LegKind
    strike: int
    ratio: int

    def __post_init__(self) -> None:
        object.__setattr__(self, "kind", LegKind(self.kind))

    def intrinsic(self, price: int) -> int:
        gain = price - self.strike if self.kind is LegKind.CALL else self.strike - price
        return max(gain, 0)


@dataclass(frozen=True)
class Scale:
    """Quantity in underlying atoms, and both mints' decimals."""

    quantity: int
    quote_decimals: int
    underlying_decimals: int


class Lock(NamedTuple):
    """Atoms locked at open."""

    asset: Literal["quote", "underlying"]
    atoms: int


class Fee(NamedTuple):
    gross_premium: int
    protocol_fee: int
    net_premium: int
    payer_premium: int


@dataclass(frozen=True)
class ChainTerms:
    """Terms from the holder's side, as the program stores them."""

    position_type: PositionType
    strike: int
    legs: bytes
    payer: Payer


class Open(NamedTuple):
    chain: ChainTerms
    taker_is_holder: bool
    price: int


def price_from_float(value: float | Decimal, *, round_up: bool) -> int:
    """A price in quote tokens per underlying token, scaled to PRICE_SCALE and rounded once.

    A float is taken at its binary value: 0.1 is slightly above a tenth. Decimal("0.1") is exact.
    """
    if not math.isfinite(value):
        raise TermsError("price is not finite")
    scaled = Fraction(value) * PRICE_SCALE
    units = math.ceil(scaled) if round_up else math.floor(scaled)
    if not I64_MIN <= units <= I64_MAX:
        raise TermsError("price is out of range")
    return units


def quote_atoms(per_unit: int, scale: Scale, *, round_up: bool = False) -> int:
    """`per_unit` x quantity in quote atoms, rounded as the program rounds it."""
    for decimals in (scale.quote_decimals, scale.underlying_decimals):
        if not 0 <= decimals <= 18:
            raise TermsError("unsupported mint decimals")
    quote: int = 10**scale.quote_decimals
    denominator: int = PRICE_SCALE * 10**scale.underlying_decimals
    amount = per_unit * scale.quantity
    if quote <= denominator:
        atoms, rest = divmod(amount, denominator // quote)
        atoms += round_up and rest != 0
    else:
        atoms = amount * (quote // denominator)
    if atoms > U64_MAX:
        raise TermsError("amount overflow")
    return atoms


@dataclass(frozen=True)
class Terms:
    """One side's package. An RFQ carries the taker's."""

    settlement: Settlement
    legs: tuple[Leg, ...]

    def __init__(self, settlement: Settlement | str, legs: Iterable[Leg]) -> None:
        ordered = tuple(sorted(legs, key=lambda leg: (leg.strike, leg.kind is LegKind.PUT)))
        object.__setattr__(self, "settlement", Settlement(settlement))
        object.__setattr__(self, "legs", ordered)
        self._check()

    def _check(self) -> None:
        legs = self.legs
        if not 1 <= len(legs) <= MAX_LEGS:
            raise TermsError(f"a package has 1 to {MAX_LEGS} legs")
        if any(
            not 0 < leg.strike <= U64_MAX or not 1 <= abs(leg.ratio) <= RATIO_MAX for leg in legs
        ) or len({(leg.strike, leg.kind) for leg in legs}) != len(legs):
            raise TermsError("invalid leg: strike, ratio or duplicate")
        if self.settlement is Settlement.CASH:
            slope = sum(leg.ratio for leg in legs if leg.kind is LegKind.CALL)
            flat = all(self.payoff(leg.strike) == self.payoff(0) for leg in legs)
            if slope != 0 or flat:
                raise TermsError("cash legs must have a bounded, non-constant payoff")
        elif not (self._is_single() or self._is_collar()):
            raise TermsError("physical terms are one option or a collar")

    def _is_single(self) -> bool:
        return len(self.legs) == 1 and abs(self.legs[0].ratio) == 1

    def _is_collar(self) -> bool:
        if len(self.legs) != 2:
            return False
        put, call = self.legs
        return (
            put.kind is LegKind.PUT
            and call.kind is LegKind.CALL
            and put.strike < call.strike
            and abs(put.ratio) == 1
            and call.ratio == -put.ratio
        )

    @classmethod
    def from_wire(cls, wire: Mapping[str, Any]) -> Terms:
        return cls(
            wire["settlement"],
            [
                Leg(LegKind(leg["kind"]), int(leg["strike"]), int(leg["ratio"]))
                for leg in wire["legs"]
            ],
        )

    def to_wire(self) -> dict[str, Any]:
        return {
            "settlement": self.settlement.value,
            "legs": [
                {"kind": leg.kind.value, "strike": str(leg.strike), "ratio": leg.ratio}
                for leg in self.legs
            ],
        }

    @property
    def physical_single(self) -> Leg | None:
        if self.settlement is Settlement.PHYSICAL and len(self.legs) == 1:
            return self.legs[0]
        return None

    @property
    def is_collar(self) -> bool:
        return self.settlement is Settlement.PHYSICAL and len(self.legs) == 2

    def negate(self) -> Terms:
        """The other side's package."""
        return Terms(self.settlement, (replace(leg, ratio=-leg.ratio) for leg in self.legs))

    def value(self, mark: Callable[[Leg], float]) -> float:
        """The package's value from your mark per leg."""
        return sum(leg.ratio * mark(leg) for leg in self.legs)

    def payoff(self, price: int) -> int:
        return sum(leg.ratio * leg.intrinsic(price) for leg in self.legs)

    def _worst_and_best(self) -> tuple[int, int]:
        values = [self.payoff(0), *(self.payoff(leg.strike) for leg in self.legs)]
        return max(-min(values), 0), max(*values, 0)

    def taker_holds(self) -> bool | None:
        """Whether the taker holds on chain; None when the sign of the price decides."""
        if self.settlement is Settlement.PHYSICAL:
            return (self.legs[0].ratio > 0) != self.is_collar
        worst, best = self._worst_and_best()
        if worst == 0:
            return True
        return False if best == 0 else None

    def price_bounds(self) -> tuple[int, int]:
        """The lowest and highest price `open` accepts; it accepts every price between them."""
        if self.settlement is Settlement.CASH:
            worst, best = self._worst_and_best()
            return -min(max(worst - 1, 0), I64_MAX), min(max(best - 1, 0), I64_MAX)
        first = self.legs[0]
        if not self.is_collar:
            return (1, I64_MAX) if first.ratio > 0 else (I64_MIN, -1)
        below_put = min(first.strike - 1, I64_MAX)
        return (-below_put, I64_MAX) if first.ratio < 0 else (I64_MIN, below_put)

    def collateral(self, scale: Scale) -> Lock:
        """What this side locks at open."""
        if self.settlement is Settlement.CASH:
            return Lock("quote", quote_atoms(self._worst_and_best()[0], scale, round_up=True))
        first = self.legs[0]
        if first.ratio > 0 and not self.is_collar:
            return Lock("quote", 0)
        if first.kind is LegKind.CALL or first.ratio > 0:
            return Lock("underlying", scale.quantity)
        return Lock("quote", quote_atoms(first.strike, scale))

    def maker_collateral(self, scale: Scale) -> Lock:
        """What the maker locks when these are the taker's terms."""
        return self.negate().collateral(scale)

    def fee(self, price: int, scale: Scale, *, premium_bps: int, volume_bps: int) -> Fee:
        """The premium and protocol fee of a fill, as the program charges them."""
        if not (0 <= premium_bps <= 10_000 and 0 <= volume_bps <= 10_000):
            raise TermsError("a fee rate is above 10 000 bps")
        gross = quote_atoms(abs(price), scale)
        if self.settlement is Settlement.CASH:
            notional = sum(quote_atoms(s, scale, round_up=True) for s in self._worst_and_best())
            if notional > U64_MAX:
                raise TermsError("amount overflow")
        else:
            notional = quote_atoms(self.legs[-1].strike, scale)
        fee = -(-notional * volume_bps // 10_000)
        if self.physical_single is not None:
            fee = min(fee, -(-gross * premium_bps // 10_000))
        return Fee(gross, fee, max(gross - fee, 0), max(gross, fee))

    def encode(self) -> bytes:
        out = bytearray(LEGS_BYTES)
        out[0] = len(self.legs)
        for index, leg in enumerate(self.legs):
            at = 1 + index * LEG_BYTES
            out[at : at + 8] = leg.strike.to_bytes(8, "little")
            out[at + 8] = leg.kind is LegKind.PUT
            out[at + 9] = leg.ratio & 0xFF
        return bytes(out)

    def open(self, price: int) -> Open:
        """The taker's package at a signed price, as the program opens it."""
        if not I64_MIN <= price <= I64_MAX:
            raise TermsError("price is out of range")
        atoms = abs(price)
        single = self.physical_single
        if single is not None:
            long = single.ratio > 0
            if price == 0 or (price > 0) != long:
                raise TermsError("a single option's price is nonzero and signed by its side")
            kind = (
                PositionType.CASH_SECURED_PUT
                if single.kind is LegKind.PUT
                else PositionType.COVERED_CALL
            )
            return Open(
                ChainTerms(kind, single.strike, bytes(LEGS_BYTES), Payer.HOLDER), long, atoms
            )
        if self.settlement is Settlement.CASH:
            holds = price > 0 or (price == 0 and self._worst_and_best()[1] > 0)
            holder = self if holds else self.negate()
            if atoms >= holder._worst_and_best()[1]:
                raise TermsError("the premium payer cannot gain more than it pays")
            chain = ChainTerms(PositionType.STRUCTURE, 0, holder.encode(), Payer.HOLDER)
            return Open(chain, holds, atoms)
        holds = self.legs[0].ratio < 0
        payer = Payer.WRITER if (price < 0) == holds else Payer.HOLDER
        if payer is Payer.WRITER and atoms >= self.legs[0].strike:
            raise TermsError("the premium payer cannot gain more than it pays")
        holder = self if holds else self.negate()
        return Open(ChainTerms(PositionType.COLLAR, 0, holder.encode(), payer), holds, atoms)
