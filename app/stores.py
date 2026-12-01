import asyncio
import random
import time
from urllib.parse import urlparse

import httpx


class StorePool:

    def __init__(self, store_urls_csv: str, failure_counter=None) -> None:
        self.stores: dict[str, str] = {}
        for raw in store_urls_csv.split(","):
            url = raw.strip().rstrip("/")
            if not url:
                continue
            host = urlparse(url).hostname or url
            self.stores[host] = url

        self._down_until: dict[str, float] = {name: 0.0 for name in self.stores}
        self._failure_counter = failure_counter
        self._health_cached_at: float = 0.0
        self._health_cached_ok: bool = False

    def all_names(self) -> list[str]:
        return list(self.stores.keys())

    def mark_down(self, name: str) -> None:
        self._down_until[name] = time.monotonic() + 5.0
        if self._failure_counter is not None:
            self._failure_counter.labels(store=name).inc()

    def mark_up(self, name: str) -> None:
        self._down_until[name] = 0.0

    def is_healthy(self, name: str) -> bool:
        return time.monotonic() >= self._down_until.get(name, 0.0)

    def _ordered_candidates(self, names: list[str], shuffle: bool = True) -> list[str]:
        valid = [n for n in names if n in self.stores]
        if shuffle:
            random.shuffle(valid)
        now = time.monotonic()
        healthy = [n for n in valid if now >= self._down_until.get(n, 0.0)]
        # If every store is marked down, try them all anyway for automatic partition recovery
        return healthy if healthy else valid

    async def _put_one(
        self, client: httpx.AsyncClient, store_name: str, photo_id: str, size: str, data: bytes
    ) -> bool:
        url = f"{self.stores[store_name]}/v/{photo_id}/{size}"
        for attempt in range(2):
            try:
                resp = await client.put(url, content=data, headers={"Content-Type": "application/webp"})
                if resp.status_code in (200, 201):
                    self.mark_up(store_name)
                    return True
            except httpx.HTTPError:
                if attempt == 1:
                    self.mark_down(store_name)
        return False

    async def put_photo(
        self, client: httpx.AsyncClient, photo_id: str, full_bytes: bytes, thumb_bytes: bytes
    ) -> list[str]:
        """PUT both sizes to every store concurrently; return stores that acked both."""
        names = self.all_names()

        async def _put_store(name: str) -> str | None:
            ok_full, ok_thumb = await asyncio.gather(
                self._put_one(client, name, photo_id, "full", full_bytes),
                self._put_one(client, name, photo_id, "thumb", thumb_bytes),
            )
            return name if (ok_full and ok_thumb) else None

        results = await asyncio.gather(*(_put_store(n) for n in names))
        return [r for r in results if r is not None]

    async def put_to_store(
        self, client: httpx.AsyncClient, store_name: str, photo_id: str, full_bytes: bytes, thumb_bytes: bytes
    ) -> bool:
        """PUT both sizes to a single store (used by background repair)."""
        if store_name not in self.stores:
            return False
        ok_full, ok_thumb = await asyncio.gather(
            self._put_one(client, store_name, photo_id, "full", full_bytes),
            self._put_one(client, store_name, photo_id, "thumb", thumb_bytes),
        )
        return ok_full and ok_thumb

    async def get_photo(
        self, client: httpx.AsyncClient, store_names: list[str], photo_id: str, size: str
    ) -> tuple[bytes | None, int]:
        """Fetch photo bytes from stores with failover. Returns (bytes, 200) or (None, 404|503)."""
        candidates = self._ordered_candidates(store_names, shuffle=True)
        if not candidates:
            return None, 503

        all_404 = True
        for name in candidates:
            url = f"{self.stores[name]}/v/{photo_id}/{size}"
            try:
                resp = await client.get(url)
                if resp.status_code == 200:
                    self.mark_up(name)
                    return resp.content, 200
                if resp.status_code == 404:
                    self.mark_up(name)
                    continue
                all_404 = False
            except httpx.HTTPError:
                self.mark_down(name)
                all_404 = False

        return None, (404 if all_404 else 503)

    async def delete_photo(
        self, client: httpx.AsyncClient, store_names: list[str], photo_id: str
    ) -> bool:
        """Send DELETE /v/{id} concurrently to all given stores. True if all returned 204/200."""
        targets = [n for n in store_names if n in self.stores]
        if not targets:
            return True

        async def _del_one(name: str) -> bool:
            url = f"{self.stores[name]}/v/{photo_id}"
            try:
                resp = await client.delete(url)
                if resp.status_code in (200, 204):
                    self.mark_up(name)
                    return True
            except httpx.HTTPError:
                self.mark_down(name)
            return False

        results = await asyncio.gather(*(_del_one(n) for n in targets))
        return all(results)

    async def any_store_healthy(self, client: httpx.AsyncClient) -> bool:
        """Probe /healthz on all stores (1s timeout), cached for ~2s."""
        now = time.monotonic()
        if now - self._health_cached_at < 2.0:
            return self._health_cached_ok

        async def _probe(name: str, url: str) -> bool:
            try:
                resp = await client.get(f"{url}/healthz", timeout=1.0)
                if resp.status_code == 200:
                    self.mark_up(name)
                    return True
            except httpx.HTTPError:
                pass
            return False

        results = await asyncio.gather(*(_probe(n, u) for n, u in self.stores.items()))
        ok = any(results)
        self._health_cached_at = now
        self._health_cached_ok = ok
        return ok
