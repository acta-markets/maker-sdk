"""The message types against the shared fixtures and the frames the Rust SDK accepts."""

import json
from collections.abc import Mapping
from types import UnionType
from typing import Any, Literal, Union, get_args, get_origin, get_type_hints, is_typeddict

import pytest
from test_vectors import load

from acta_maker_sdk import Frame, Session, messages
from acta_maker_sdk.messages import AcceptQuote, QuoteUpdate

UNTYPED = {"ChainEvent", "EarnSummary", "StatsUpdate", "TokenMarketsInfo"}
UNTYPED |= {"GetEarnSummary", "GetTokenMarketsInfo"}
OTHER_NAMES = {
    "AddChannels": "ChannelChange",
    "AddMints": "MintChange",
    "Error": "ServerError",
    "GetMakerPositions": "GetPositions",
    "MarketCreated": "MarketInfo",
}
PLAIN_LISTS = {"GetActiveRfqs", "GetMarkets", "GetMmSummary", "GetMyActiveRfqs", "GetMyCaps"}
PLAIN_LISTS |= {"GetPositionSummary", "GetSubscriptions", "GetTokens"}

VALUES = {
    "KEY": "4vJ9JU1bJJE96FWSJKvHsmmFADCg4gpZQff4P3bkLKi",
    "HASH": "9d" * 32,
    "ID": "8f3e7e6a-4f5c-4b7c-9f1d-1f2a3b4c5d6e",
    "TERMS": {
        "settlement": "physical",
        "legs": [{"kind": "call", "strike": "160000000000", "ratio": -1}],
    },
}
# Frames that the fixtures do not have, or not in every variant.
SAMPLES = """
Error {"type":"RfqNotFound"}
Error {"type":"QuoteLocked","data":{"reason":"rfq_locked"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"live","rfq_version":2,"is_best":true,"best_price":"-5000000000"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"live","rfq_version":2,"is_best":false,"best_price":null}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"selected","rfq_version":3,"taker_owner":KEY,"price":"-5000000000","quantity":"1000000000","terms":TERMS,"signature_deadline_at":1710000040}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"refresh_requested","rfq_version":4,"terms":TERMS,"min_valid_until":1710000121,"reason":"expiring_soon"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"expired","rfq_version":4,"reason":"expired"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"released","rfq_version":4,"reason":"signature_timeout"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"lost","rfq_version":6,"reason":"filled"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"cancelled","rfq_version":4,"reason":"replaced"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"rejected","reason":{"quote_locked":"order_submitted"},"message":"no"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"rejected","reason":{"cap_exceeded":"caps_unavailable"},"message":"no"}}
QuoteUpdate {"rfq_id":ID,"order_id":HASH,"state":{"type":"rejected","reason":{"cap_exceeded":{"maker_position_cap_exceeded":{"current":3,"limit":4}}},"message":"no"}}
QuoteCheck {"request_id":ID,"verdict":{"type":"admissible"}}
QuoteCheck {"request_id":ID,"verdict":{"type":"rejected","cap_detail":{"maker_insufficient_balance":{"available":"5","required":"18446744073709551615"}}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"maker_balance_empty":{"mint":KEY}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"market_oi_cap_exceeded":{"market_pda":KEY,"current":"7","limit":"9"}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"maker_notional_cap_exceeded":{"underlying_mint":KEY,"current":"7","limit":"9"}}}
RfqSkipped {"rfq_id":ID,"market_pda":KEY,"quantity":"5","cap_detail":{"quote_liability_cap_exceeded":{"quote_mint":KEY,"current":"7","limit":"9"}}}
RfqUpdate {"rfq_id":ID,"rfq_version":3,"state":{"type":"locked","at":1710000030}}
RfqUpdate {"rfq_id":ID,"rfq_version":4,"state":{"type":"available","reason":"tx_failed","at":1710000015}}
RfqUpdate {"rfq_id":ID,"rfq_version":5,"state":{"type":"closed","reason":"filled","winner":{"maker_owner":KEY,"price":"-7","transaction_signature":"sig"},"at":1710000050}}
RfqUpdate {"rfq_id":ID,"rfq_version":5,"state":{"type":"closed","reason":"expired","winner":null,"at":1710000050}}
ActiveRfqs {"request_id":ID,"rfqs":[{"rfq_id":ID,"market_pda":KEY,"taker_owner":KEY,"terms":TERMS,"quantity":"5","expires_at":1710000050,"quotes_count":2,"best_price":"-7","order_options":{"type":"ladder","strikes":["160000000000"]},"deal":{"type":"regular"}}],"next_cursor":"after"}
MyActiveRfqs {"request_id":ID,"rfqs":[{"rfq_id":ID,"market_pda":KEY,"terms":TERMS,"quantity":"5","expires_at":1710000050,"state":"pending_signature","locked_order_id":HASH,"quotes_count":2,"best_price":null}],"next_cursor":null}
QuotesUpdate {"rfq_id":ID,"quotes":[{"rfq_id":ID,"terms":TERMS,"maker_owner":KEY,"price":"-50000000","valid_until":1710000350,"nonce":"18446744073709551615","order_id":HASH,"net_price":"-49750000"}]}
IndicativePricesRequest {"request_id":ID,"market_descriptor":{"program_id":KEY,"market_pda":KEY,"underlying_mint":KEY,"quote_mint":KEY,"expiry_ts":1710600000},"kind":"call","side":"sell","strikes":["150000000000","160000000000"]}
IndicativePricesResponse {"request_id":ID,"market_pda":KEY,"kind":"call","side":"sell","prices":[{"strike":"150000000000","price":"4200000000"}]}
IndicativePrices {"request_id":ID,"market_pda":KEY,"kind":"put","side":"buy","freshness":{"type":"no_data"},"strikes":[],"next_cursor":null}
SponsoredTxToSign {"order_id":HASH,"tx_base64":"AQAB","last_valid_block_height":312456789,"signature_deadline_at":1710000040}
OrderUpdate {"order_id":HASH,"order_version":1,"state":{"type":"accepted"}}
OrderUpdate {"order_id":HASH,"order_version":2,"state":{"type":"submitted","transaction_signature":"sig"}}
OrderUpdate {"order_id":HASH,"order_version":4,"state":{"type":"confirmed","position_pda":KEY}}
Reply {"request_id":ID,"result":{"type":"accepted"}}
Reply {"request_id":ID,"result":{"type":"subscribed","channels":["rfqs"]}}
PositionUpdated {"position":{"revision":{"slot":250000000,"transaction_index":12,"instruction_index":1},"pda":KEY,"market_pda":KEY,"underlying_mint":KEY,"underlying_symbol":"SOL","underlying_decimals":9,"quote_mint":KEY,"quote_symbol":"USDC","quote_decimals":6,"side":{"terms":TERMS,"premium":"-5000000000","premium_atoms":"-5000000","collateral":{"type":"underlying","atoms":"1000000000"}},"state":{"type":"settled","settlement":{"type":"physical","settlement_price":"100","is_otm":true,"received":{"underlying":"3","quote":"200"}}},"quantity":"1000000000","created_at":1710000042,"expiry_ts":1710600000,"underlying_price":{"price":"151000000000","published_at":1710000010}},"update_type":"settled"}
MakerPositions {"request_id":ID,"positions":[],"unrenderable":[{"pda":KEY,"market_pda":KEY,"created_at":1710000000,"missing":["quote_decimals"]}],"next_cursor":"opaque"}
MyTrades {"request_id":ID,"trades":[{"id":ID,"rfq_id":ID,"market_pda":KEY,"underlying_mint":KEY,"underlying_symbol":"SOL","underlying_decimals":9,"quote_mint":KEY,"quote_symbol":"USDC","quote_decimals":6,"terms":TERMS,"taker_owner":KEY,"quantity":"5","price":"-7","transaction_signature":"sig","position":{"type":"distributed","positions":[{"order":KEY,"position_pda":KEY,"quantity":"5"}],"filled":"5","closed":true},"confirmed_at":1710000042}],"next_cursor":null}
TradeExecuted {"trade":{"id":ID,"market_pda":KEY,"terms":TERMS,"quantity":"5","price":"-50000000","taker_owner":KEY,"maker_pda":KEY,"transaction_signature":"sig","executed_at":1710000012}}
MakerCapsUpdated {"caps_snapshot":{"positions":{"used":11,"max":50},"notional":[],"balances":[],"quote_liabilities":[]},"reason":"lifecycle"}
MarketCreated {"market_pda":KEY,"underlying_mint":KEY,"quote_mint":KEY,"expiry_ts":1710600000,"shapes":{"physical_single":true,"collar":false,"cash":{"type":"none"}},"status":"finalized","settlement_price":"160000000000"}
Snapshot {"markets":[]}
MarketFinalized {"market_pda":KEY,"settlement_price":"160000000000"}
ReferenceChanged {"tokens_etag":"a","markets_etag":"b"}
SubscriptionUpdated {"request_id":ID,"channels":["rfqs","trades"],"underlying_mints":{"type":"only","mints":[KEY]},"quote_mints":{"type":"all"}}
VaultCatalogChanged {"vault_pda":KEY}
VaultProjectionAdvanced {"vault_pda":KEY,"version":42,"slot":312345678,"transaction_index":3,"signature":"sig","event_index":1}
MyQuotes {"request_id":ID,"quotes":[{"rfq_id":ID,"order_id":HASH,"market_pda":KEY,"underlying_mint":KEY,"underlying_symbol":"SOL","underlying_decimals":9,"quote_mint":KEY,"quote_symbol":"USDC","quote_decimals":6,"terms":TERMS,"price":"-7","quantity":"5","valid_until":1710000120,"state":{"type":"historical","status":"lost"},"created_at":1710000010}],"next_cursor":null}
Tokens {"request_id":ID,"tokens":[{"mint":"So11111111111111111111111111111111111111112","symbol":"SOL","decimals":9,"oracle_feed_ids":["ef0d8b6fda2ceba41da15d4095d1da392a0d2f8ed0c6c7bc0f4cfac8c280b56d"],"role":{"type":"underlying","size_rule":{"min_size":"100000000","max_size":"1000000000000","step":"10000000"},"strike_tick":"500000000","quote_mints":["EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"]},"schedule":{"type":"pyth","spec":"America/New_York;O"},"session":{"type":"open","closes_at":1710000000},"protocol_fees":{"type":"unavailable"},"display":null},{"mint":"So11111111111111111111111111111111111111112","symbol":"SOL","decimals":9,"oracle_feed_ids":["ef0d8b6fda2ceba41da15d4095d1da392a0d2f8ed0c6c7bc0f4cfac8c280b56d"],"role":{"type":"underlying","size_rule":{"min_size":"100000000","max_size":"1000000000000","step":"10000000"},"strike_tick":"500000000","quote_mints":["EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"]},"schedule":{"type":"unknown"},"session":{"type":"closed","opens_at":1710000000},"protocol_fees":{"type":"not_quote_token"},"display":null}],"next_cursor":null}
AuthSuccess {"session_id":"s","expires_at":1710000000,"role":{"type":"maker","maker_pda":KEY}}
AcceptQuote {"request_id":ID,"rfq_id":ID,"maker_owner":KEY,"order_id":HASH}
CancelRfq {"request_id":ID,"rfq_id":ID}
GetOrderStatus {"request_id":ID,"order_id":HASH}
GetSwapStatus {"request_id":ID,"execution_id":HASH}
SwapSubmit {"request_id":ID,"execution_id":HASH,"signed_tx_base64":"AQAB"}
SubmitSignedSponsoredTx {"request_id":ID,"order_id":HASH,"tx_base64":"AQAB"}
AddChannels {"request_id":ID,"channels":["markets"]}
AddMints {"request_id":ID,"underlying_mints":[KEY],"quote_mints":[]}
GetTokens {"request_id":ID,"limit":200,"cursor":{"type":"after","id":"opaque"}}
VaultObligations {"vault_pda":KEY,"projection_version":42,"deposit_requests":{"total":3,"requests":[{"wallet":KEY,"amount":"1000000","created_at":10,"transaction_signature":null}],"next_cursor":"after"},"withdraw_requests":{"total":1,"requests":[{"wallet":KEY,"shares":"90","created_at":1,"transaction_signature":"sig"}],"next_cursor":null},"unfunded_holdings":[{"position_pda":KEY,"order_id":HASH,"market_pda":KEY,"position_type":"covered_call","strike":"150000000000","quantity":"2000000000","expiry_ts":1800000000,"funding":{"mint":KEY,"amount":"300000000"}}],"pending_updates":[{"kind":"second_leg","activates_at":99}]}
VaultCycle {"cycle_number":4,"capital_generation":0,"expiry_ts":1793606400,"started_at":1793520522,"share_price_start":"1028295748","equity_start":"5141478741","state":{"type":"running"},"positions_opened":19,"positions_settled":0,"performance_fee_assessed":"0","management_fee_assessed":"0"}
VaultCycle {"cycle_number":3,"capital_generation":null,"expiry_ts":1793606400,"started_at":1793520522,"share_price_start":"1","equity_start":"2","state":{"type":"finished","finished_at":1793606500,"share_price_end":"3","equity_end":"4","return_pct":-1.5},"positions_opened":1,"positions_settled":1,"performance_fee_assessed":"5","management_fee_assessed":"6"}
VaultSwapRecord {"id":"9","kind":{"type":"closing_convert","direction":"second_to_main"},"second_mint":KEY,"actor":KEY,"amount_in":"6571427","amount_out":"91146091","created_at":50,"transaction_signature":"sig"}
VaultSwapRecord {"id":"8","kind":{"type":"stage","leg":"second","mint":KEY,"generation":2},"second_mint":KEY,"actor":KEY,"amount_in":"1","amount_out":"1","created_at":40,"transaction_signature":"sig"}
VaultPosition {"vault_pda":KEY,"position_pda":KEY,"order_id":HASH,"role":"holder","market_pda":KEY,"terms":TERMS,"collateral":{"type":"quote","atoms":"0"},"quantity":"5","premium_atoms":"7","counterparty_owner":KEY,"funded_amount":"0","status":"liquidated","close":{"type":"liquidated","closed_at":12,"settlement_price":"950","received":{"underlying":"0","quote":"14"}},"created_at":1,"acquired_at":2,"transaction_signature":null}
"""  # noqa: E501


def mismatch(value: Any, kind: Any, path: str) -> str | None:
    """Where `value` differs from the type `kind`: a missing or unknown key, or another type."""
    origin, args = get_origin(kind), get_args(kind)
    if kind is Any:
        return None
    if origin in (Union, UnionType):
        found = [mismatch(value, option, path) for option in args]
        return None if None in found else " or ".join(str(reason) for reason in found)
    if origin is Literal:
        return None if value in args else f"{path}={value!r}"
    if origin is list:
        if not isinstance(value, list):
            return f"{path}={value!r} is no list"
        return next(filter(None, (mismatch(item, args[0], f"{path}[]") for item in value)), None)
    shape = origin or kind
    if not is_typeddict(shape):
        accepted: Any = {float: {int, float}, Mapping: {dict}}.get(shape, {shape})
        return None if type(value) in accepted else f"{path}={value!r}"
    if not isinstance(value, dict):
        return f"{path}={value!r} is no object"
    hints = get_type_hints(shape)
    wrong = value.keys() - hints.keys() | shape.__required_keys__ - value.keys()
    if wrong:
        return f"{path}: {sorted(wrong)}"
    for key, hint in hints.items():
        if key in value:
            if hint is messages.T:
                hint = args[0]
            elif getattr(hint, "__parameters__", ()):
                hint = hint[args]
            if reason := mismatch(value[key], hint, f"{path}.{key}"):
                return reason
    return None


def frames() -> list[tuple[str, Any]]:
    wire = [*load("structures_wire.json").values(), *load("vault_wire.json")]
    wire += [*load("paging_wire.json"), *(row["message"] for row in load("required_fields.json"))]
    found = [(frame["type"], frame["data"]) for frame in wire]
    for line in SAMPLES.strip().splitlines():
        name, text = line.split(" ", 1)
        for word, value in VALUES.items():
            text = text.replace(word, json.dumps(value))
        found.append((name, json.loads(text)))
    return found


def test_every_frame_has_the_fields_of_its_type() -> None:
    checked = set()
    for name, data in frames():
        if name in UNTYPED:
            continue
        kind = "Page" if name in PLAIN_LISTS else OTHER_NAMES.get(name, name)
        if name == "ReplaceQuote":
            data, kind = {k: data[k] for k in data if k != "replaced_order_id"}, "Quote"
        assert mismatch(data, getattr(messages, kind), name) is None
        checked.add(name)
    assert len(checked) > 60


@pytest.mark.parametrize(
    ("change", "reason"),
    [
        ({"order_ids": "x"}, "order_ids"),
        ({"order_id": 5}, "order_id=5"),
        ({"state": {"type": "live", "rfq_version": 1, "is_best": True}}, "best_price"),
        ({"state": {"type": "lots", "rfq_version": 1, "reason": "filled"}}, "lots"),
    ],
)
def test_a_frame_of_another_shape_is_noticed(change: dict[str, Any], reason: str) -> None:
    data = next(data for name, data in frames() if name == "QuoteUpdate")
    assert reason in str(mismatch({**data, **change}, QuoteUpdate, "QuoteUpdate"))


def test_http_rows_have_the_fields_of_their_types() -> None:
    for name, row_type in {
        "tokens": messages.TokenInfo,
        "markets": messages.MarketInfo,
        "vaults": messages.VaultInfo,
        "positions": messages.VaultPosition,
    }.items():
        rows = load(f"http_{'vault_' * (name == 'positions')}{name}.json")[name]
        assert rows and [mismatch(row, row_type, name) for row in rows] == [None] * len(rows)
    assert mismatch(load("http_venue.json"), messages.Venue, "venue") is None
    assert mismatch(load("http_exposure.json"), messages.VaultExposure, "exposure") is None


def misspelt_names_fail_type_checking(session: Session, frame: Frame) -> None:
    """Never runs: mypy reports every ignore that hides no error."""
    update: QuoteUpdate = frame.data
    print(update["orderid"])  # type: ignore[typeddict-item]
    state = update["state"]
    if state["type"] == "live":
        print(state["best_price"], state["filled_at"])  # type: ignore[typeddict-item]
    if state["type"] == "fild":  # type: ignore[comparison-overlap]
        print(state)
    AcceptQuote(rfqid="", maker_owner="", order_id="")  # type: ignore[typeddict-item]
    AcceptQuote(rfq_id="", maker_owner="")  # type: ignore[typeddict-item]
