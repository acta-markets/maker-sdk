"""Turn an RFQ and a price into a signed quote."""

from __future__ import annotations

import itertools
import secrets
import time
from collections.abc import Mapping
from dataclasses import dataclass
from typing import Any

from solders.pubkey import Pubkey

from .orders import ACTA_PROGRAM_ID, Order, Signer, sign_verified
from .terms import I64_MAX, U64_MAX, Leg, Scale, Settlement, Terms, TermsError, quote_atoms


class QuoteError(ValueError):
    """The quote cannot be built from this RFQ and these values."""


class NonceGenerator:
    """Unique nonces: a counter from a random start."""

    def __init__(self) -> None:
        self._base = secrets.randbits(64)
        self._count = itertools.count()

    def next(self) -> int:
        return (self._base + next(self._count)) & U64_MAX


@dataclass(frozen=True)
class QuoteWindow:
    """The venue's limits on `valid_until`, from `Welcome` or `GET /api/v1/venue`."""

    min_quote_validity_seconds: int
    settlement_buffer_seconds: int

    @classmethod
    def from_wire(cls, data: Mapping[str, Any]) -> QuoteWindow:
        return cls(int(data["min_quote_validity_seconds"]), int(data["settlement_buffer_seconds"]))


def market_pda(program_id: Pubkey, underlying: Pubkey, quote: Pubkey, expiry_ts: int) -> Pubkey:
    seeds = [b"market", bytes(underlying), bytes(quote), expiry_ts.to_bytes(8, "little")]
    return Pubkey.find_program_address(seeds, program_id)[0]


@dataclass(frozen=True)
class RfqBinding:
    """A checked RFQ. Build once and reuse for every quote on it."""

    rfq_id: str
    program_id: Pubkey
    market: Pubkey
    market_expiry: int
    taker: Pubkey
    terms: Terms
    offered_terms: tuple[Terms, ...]
    scale: Scale
    selected_by: int | None
    handout_end: int | None

    @classmethod
    def from_wire(
        cls,
        rfq: Mapping[str, Any],
        *,
        underlying_decimals: int,
        quote_decimals: int,
        program_id: Pubkey = ACTA_PROGRAM_ID,
    ) -> RfqBinding:
        """Check an `RfqBroadcast` against your configured program, never the RFQ's own id.

        A row of `ActiveRfqs` names its `market_pda` only: add that market's
        `market_descriptor` from `GetMarketDescriptors` to bind it.
        """
        try:
            return cls._parse(rfq, underlying_decimals, quote_decimals, program_id)
        except QuoteError:
            raise
        except (KeyError, TypeError, ValueError) as error:
            raise QuoteError(f"malformed rfq: {error!r}") from error

    @classmethod
    def _parse(
        cls,
        rfq: Mapping[str, Any],
        underlying_decimals: int,
        quote_decimals: int,
        program_id: Pubkey,
    ) -> RfqBinding:
        descriptor = rfq["market_descriptor"]
        if Pubkey.from_string(descriptor["program_id"]) != program_id:
            raise QuoteError("rfq names a different program")
        expiry = int(descriptor["expiry_ts"])
        if not 0 <= expiry <= I64_MAX:
            raise QuoteError("rfq market expiry is invalid")
        market = Pubkey.from_string(descriptor["market_pda"])
        expected = market_pda(
            program_id,
            Pubkey.from_string(descriptor["underlying_mint"]),
            Pubkey.from_string(descriptor["quote_mint"]),
            expiry,
        )
        if market != expected:
            raise QuoteError("rfq market does not match its mints and expiry")
        quantity = int(rfq["quantity"])
        if not 0 < quantity <= U64_MAX:
            raise QuoteError("rfq quantity is invalid")
        terms = Terms.from_wire(rfq["terms"])
        deal = rfq["deal"]
        if deal["type"] not in ("regular", "standing_order"):
            raise QuoteError(f"unknown rfq deal {deal['type']!r}")
        standing = deal["type"] == "standing_order"
        return cls(
            rfq_id=rfq["rfq_id"],
            program_id=program_id,
            market=market,
            market_expiry=expiry,
            taker=Pubkey.from_string(rfq["taker_owner"]),
            terms=terms,
            offered_terms=_offered_terms(terms, rfq["order_options"]),
            scale=Scale(quantity, quote_decimals, underlying_decimals),
            selected_by=int(rfq["expires_at"]) if standing else None,
            handout_end=int(deal["handout_end"]) if standing else None,
        )

    def order(
        self,
        *,
        price: int,
        valid_until: int,
        nonce: int,
        maker_owner: Pubkey,
        window: QuoteWindow,
        terms: Terms | None = None,
        now: int | None = None,
    ) -> Order:
        """The order a quote signs. A positive price per unit means the taker pays.

        Give every quote a fresh `NonceGenerator` value.
        """
        if not all(isinstance(value, int) for value in (price, valid_until, nonce)):
            raise QuoteError("price, valid_until and nonce must be integers")
        if not 0 <= nonce <= U64_MAX:
            raise QuoteError("nonce is not a u64")
        terms = self.terms if terms is None else terms
        if terms not in self.offered_terms:
            raise QuoteError("this rfq does not offer these terms")
        now = int(time.time()) if now is None else now
        if valid_until > self.market_expiry:
            raise QuoteError("valid_until is after the market expiry")
        if valid_until < now + window.min_quote_validity_seconds:
            raise QuoteError("valid_until is before the venue minimum")
        if self.handout_end is not None and valid_until > self.handout_end:
            raise QuoteError("valid_until is after the standing order handout")
        if valid_until <= max(self.selected_by or now, now) + window.settlement_buffer_seconds:
            raise QuoteError("valid_until is inside the settlement buffer")
        try:
            opened = terms.open(price)
            premium = quote_atoms(opened.price, self.scale)
        except TermsError as error:
            raise QuoteError(str(error)) from error
        if opened.price != 0 and premium == 0:
            raise QuoteError("the premium rounds to zero")
        return Order(
            program_id=self.program_id,
            is_taker_buy=opened.taker_is_holder,
            terms=opened.chain,
            market=self.market,
            quantity=self.scale.quantity,
            gross_price=opened.price,
            valid_until=valid_until,
            maker=maker_owner,
            taker=self.taker,
            nonce=nonce,
        )

    async def sign_quote(
        self,
        signer: Signer,
        *,
        price: int,
        valid_until: int,
        nonce: int,
        maker_owner: Pubkey,
        window: QuoteWindow,
        terms: Terms | None = None,
    ) -> dict[str, Any]:
        """The `data` of a `Quote` message."""
        order_id = self.order(
            price=price,
            valid_until=valid_until,
            nonce=nonce,
            maker_owner=maker_owner,
            window=window,
            terms=terms,
        ).order_id()
        return {
            "rfq_id": self.rfq_id,
            "terms": (self.terms if terms is None else terms).to_wire(),
            "price": str(price),
            "valid_until": valid_until,
            "nonce": str(nonce),
            "order_id": order_id.hex(),
            "signature": str(await sign_verified(signer, order_id)),
        }


def _offered_terms(terms: Terms, options: Mapping[str, Any]) -> tuple[Terms, ...]:
    if options["type"] == "exact":
        return (terms,)
    leg = terms.physical_single
    strikes = [int(strike) for strike in options.get("strikes", ())]
    if options["type"] != "ladder" or leg is None or strikes[:1] != [leg.strike]:
        raise QuoteError("rfq order options do not match its terms")
    return tuple(Terms(Settlement.PHYSICAL, [Leg(leg.kind, s, leg.ratio)]) for s in strikes)
