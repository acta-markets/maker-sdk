"""Read-only venue data over HTTP."""

from __future__ import annotations

from collections.abc import Mapping
from types import TracebackType
from typing import Any, Self

import httpx

from .messages import MarketInfo, TokenInfo, VaultInfo, Venue
from .quote import QuoteWindow

DEVNET_API = "https://devnet-api.acta.markets"
MAINNET_API = "https://beta-api.acta.markets"


class HttpError(Exception):
    """A request failed. `status` is None when the venue did not answer."""

    def __init__(
        self, path: str, reason: str, *, status: int | None = None, body: str = ""
    ) -> None:
        self.path = path
        self.status = status
        self.body = body
        super().__init__(f"{path}: {reason}")


class HttpClient:
    """Reads the venue; every failure is an `HttpError`. A `client` you pass in stays open."""

    def __init__(self, base_url: str, *, client: httpx.AsyncClient | None = None) -> None:
        self._base_url = base_url.rstrip("/")
        self._owns_client = client is None
        self._client = client or httpx.AsyncClient(timeout=10)

    async def __aenter__(self) -> Self:
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        traceback: TracebackType | None,
    ) -> None:
        if self._owns_client:
            await self._client.aclose()

    async def get(self, path: str, params: Mapping[str, Any] | None = None) -> Any:
        """GET one page. `params` are added to a query already in `path`."""
        try:
            url = httpx.URL(f"{self._base_url}{path}").copy_merge_params(params or {})
            response = await self._client.get(url)
        except (httpx.HTTPError, httpx.InvalidURL) as error:
            raise HttpError(path, repr(error)) from error
        status, text = response.status_code, response.text
        if not response.is_success:
            raise HttpError(path, f"{status} {text[:200]}", status=status, body=text)
        try:
            return response.json()
        except ValueError as error:
            raise HttpError(path, "the answer is not JSON", status=status, body=text) from error

    async def get_all(
        self, path: str, key: str, params: Mapping[str, Any] | None = None
    ) -> list[Any]:
        """Collect the list `key` over every page. `acta_maker_sdk.messages` has the row types."""
        items: list[Any] = []
        seen: set[str] = set()
        query = {"limit": 200, **(params or {})}
        while True:
            page = await self.get(path, query)
            items += page[key]
            cursor = page["next_cursor"]
            if cursor is None:
                return items
            if not cursor or cursor in seen:
                raise HttpError(path, "the venue repeated a page cursor")
            seen.add(cursor)
            query["cursor"] = cursor

    async def venue(self) -> Venue:
        venue: Venue = await self.get("/api/v1/venue")
        return venue

    async def quote_window(self) -> QuoteWindow:
        return QuoteWindow.from_wire(await self.venue())

    async def tokens(self) -> dict[str, TokenInfo]:
        """The venue's tokens by mint address."""
        return {token["mint"]: token for token in await self.get_all("/api/v1/tokens", "tokens")}

    async def markets(self) -> list[MarketInfo]:
        return await self.get_all("/api/v1/markets", "markets")

    async def vaults(self) -> list[VaultInfo]:
        return await self.get_all("/api/v1/vaults", "vaults")

    async def vault(self, vault: str) -> VaultInfo:
        row: VaultInfo = await self.get(f"/api/v1/vaults/{vault}")
        return row
