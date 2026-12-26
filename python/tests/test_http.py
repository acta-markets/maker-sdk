import asyncio
from collections.abc import Callable
from typing import Any

import httpx
import pytest
from test_vectors import load

from acta_maker_sdk import HttpClient, HttpError, QuoteWindow

Answer = Callable[[httpx.Request], httpx.Response]


def run(answer: Answer, use: Callable[[HttpClient], Any]) -> Any:
    async def scenario() -> Any:
        async with httpx.AsyncClient(transport=httpx.MockTransport(answer)) as client:
            async with HttpClient("http://venue/", client=client) as venue:
                result = await use(venue)
            assert not client.is_closed
            return result

    return asyncio.run(scenario())


def test_the_venue_is_read_from_its_paths() -> None:
    fixtures = {
        "/api/v1/venue": load("http_venue.json"),
        "/api/v1/tokens": load("http_tokens.json"),
        "/api/v1/markets": load("http_markets.json"),
        "/api/v1/vaults": load("http_vaults.json"),
        "/api/v1/vaults/v1": {"vault_pda": "v1"},
    }

    def answer(request: httpx.Request) -> httpx.Response:
        body = fixtures.get(request.url.path)
        return httpx.Response(404) if body is None else httpx.Response(200, json=body)

    assert run(answer, lambda venue: venue.venue()) == fixtures["/api/v1/venue"]
    assert run(answer, lambda venue: venue.quote_window()) == QuoteWindow(60, 50)
    tokens = run(answer, lambda venue: venue.tokens())
    assert list(tokens.values()) == fixtures["/api/v1/tokens"]["tokens"]
    assert tokens["So11111111111111111111111111111111111111112"]["decimals"] == 9
    assert run(answer, lambda venue: venue.markets()) == fixtures["/api/v1/markets"]["markets"]
    assert run(answer, lambda venue: venue.vaults()) == fixtures["/api/v1/vaults"]["vaults"]
    assert run(answer, lambda venue: venue.vault("v1")) == {"vault_pda": "v1"}


def test_a_query_in_the_path_is_kept_on_every_page() -> None:
    queries: list[dict[str, str]] = []

    def answer(request: httpx.Request) -> httpx.Response:
        queries.append(dict(request.url.params))
        after = {None: "a", "a": "b", "b": None}[request.url.params.get("cursor")]
        return httpx.Response(200, json={"rows": [len(queries)], "next_cursor": after})

    path = "/rows?active=true"
    assert run(answer, lambda venue: venue.get_all(path, "rows", {"side": "buy"})) == [1, 2, 3]
    page = {"active": "true", "side": "buy", "limit": "200"}
    assert queries == [page, {**page, "cursor": "a"}, {**page, "cursor": "b"}]
    queries.clear()
    run(answer, lambda venue: venue.get(path))
    run(answer, lambda venue: venue.get(path, {"limit": 5}))
    assert queries == [{"active": "true"}, {"active": "true", "limit": "5"}]


def fail(answer: Answer) -> HttpError:
    with pytest.raises(HttpError) as failure:
        run(answer, lambda venue: venue.get_all("/bad", "rows"))
    assert failure.value.path == "/bad"
    return failure.value


def test_failures_are_http_errors() -> None:
    def lost(request: httpx.Request) -> httpx.Response:
        raise httpx.ConnectError("refused")

    limited = fail(lambda request: httpx.Response(429, text="slow down"))
    assert (limited.status, limited.body) == (429, "slow down")
    assert str(limited) == "/bad: 429 slow down"
    assert fail(lambda request: httpx.Response(302)).status == 302
    html = fail(lambda request: httpx.Response(200, text="<html>"))
    assert (html.status, html.body) == (200, "<html>")
    unreachable = fail(lost)
    assert (unreachable.status, unreachable.body) == (None, "")
    assert isinstance(unreachable.__cause__, httpx.ConnectError)
    page = {"rows": [], "next_cursor": "same"}
    assert "repeated" in str(fail(lambda request: httpx.Response(200, json=page)))


def test_the_client_closes_what_it_opened() -> None:
    async def scenario() -> None:
        async with HttpClient("http://venue") as venue:
            pass
        assert venue._client.is_closed

    asyncio.run(scenario())
