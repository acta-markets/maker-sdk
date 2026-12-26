"""Quote every RFQ at a fixed price. Replace `my_price` with your own model.

ACTA_KEYPAIR=maker.json ACTA_MAKER_OWNER=<pubkey> python examples/quote.py
"""

import asyncio
import os
import time

from solders.pubkey import Pubkey

from acta_maker_sdk import (
    DEVNET_API,
    Disconnected,
    Event,
    Frame,
    Gap,
    KeypairSigner,
    NonceGenerator,
    NotReady,
    Ready,
    RequestError,
    RfqBinding,
    Session,
    UnknownOutcome,
    price_from_float,
)
from acta_maker_sdk.messages import GetMyQuotes, QuoteUpdate, RfqBroadcast

HOLD_SECONDS = 180


def my_price(rfq: RfqBinding) -> float | None:
    """Quote tokens per underlying token; positive when the taker pays. None to skip."""
    leg = rfq.terms.physical_single
    if leg is None:
        return None
    premium = 0.01 * leg.strike / 1e9
    return premium if leg.ratio > 0 else -premium


async def main() -> None:
    signer = KeypairSigner.from_file(os.environ["ACTA_KEYPAIR"])
    owner = Pubkey.from_string(os.environ["ACTA_MAKER_OWNER"])
    nonces = NonceGenerator()
    async with Session.maker(os.environ.get("ACTA_URL", DEVNET_API), signer, owner) as session:
        async for event in session.events():
            try:
                await handle(session, event, signer, owner, nonces)
            except (NotReady, RequestError, UnknownOutcome, ValueError) as error:
                print("skipped:", error)


async def handle(
    session: Session, event: Event, signer: KeypairSigner, owner: Pubkey, nonces: NonceGenerator
) -> None:
    epoch = session.epoch
    if isinstance(event, Ready):
        print("ready, epoch", event.epoch)
    elif isinstance(event, Disconnected):
        print("reconnecting:", event.reason)
    elif isinstance(event, Gap):
        print("messages were lost; reading my quotes again")
        await session.request_all("GetMyQuotes", "quotes", GetMyQuotes(scope={"type": "live"}))
    elif isinstance(event, Frame) and event.type == "QuoteUpdate":
        update: QuoteUpdate = event.data
        print("quote", update["order_id"], update["state"]["type"])
    elif isinstance(event, Frame) and event.type == "RfqBroadcast" and epoch is not None:
        await quote(session, event.data, signer, owner, nonces.next(), epoch)


async def quote(
    session: Session,
    message: RfqBroadcast,
    signer: KeypairSigner,
    owner: Pubkey,
    nonce: int,
    epoch: int,
) -> None:
    rfq = await session.bind_rfq(message)
    price = my_price(rfq)
    if price is None:
        return
    signed = await rfq.sign_quote(
        signer,
        price=price_from_float(price, round_up=True),
        valid_until=int(time.time()) + HOLD_SECONDS,
        nonce=nonce,
        maker_owner=owner,
        window=session.window,
    )
    await session.quote(signed, epoch=epoch)


if __name__ == "__main__":
    asyncio.run(main())
