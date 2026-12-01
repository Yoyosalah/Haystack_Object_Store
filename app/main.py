import asyncio
import json
import logging
import os
import time
import uuid
from contextlib import asynccontextmanager

import asyncpg
import httpx
import redis.asyncio as aioredis
from fastapi import FastAPI, Query, Request, Response
from prometheus_client import CONTENT_TYPE_LATEST, Counter, Histogram, generate_latest

from images import InvalidImageError, process_png_sync
from stores import StorePool

logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
log = logging.getLogger("haystack-app")

MAX_UPLOAD_BYTES = 20 * 1024 * 1024
DIR_CACHE_TTL = 60

DB_URL = os.getenv("DB_URL", "postgres://haystack:haystack@directory:5432/haystack")
CACHE_URL = os.getenv("CACHE_URL", "http://cache1:8000").rstrip("/")
STORE_URLS = os.getenv("STORE_URLS", "http://store1:8080,http://store2:8080")
DIR_REDIS_URL = os.getenv("DIR_REDIS_URL", "redis://redis:6379/1")

SCHEMA_SQL = """
CREATE TABLE IF NOT EXISTS photos (
  id TEXT PRIMARY KEY,
  stores TEXT[] NOT NULL,
  full_bytes INT NOT NULL,
  thumb_bytes INT NOT NULL,
  deleted BOOLEAN NOT NULL DEFAULT FALSE,
  purged BOOLEAN NOT NULL DEFAULT FALSE,
  created_at TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS photos_pending ON photos (deleted, purged);
"""

READ_SECONDS = Histogram(
    "haystack_read_seconds",
    "Total GET /photos/{id} request duration in seconds",
    buckets=[0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5],
)
REQUESTS_TOTAL = Counter("haystack_requests_total", "Total HTTP requests", ["op", "status"])
APP_CACHE_FALLBACKS = Counter("haystack_app_cache_fallbacks_total", "Reads falling back from cache1 to stores")
STORE_FAILURES = Counter("haystack_store_failures_total", "Store request failures", ["store"])
DIR_CACHE_HITS = Counter("haystack_dir_cache_hits_total", "Directory Redis cache hits")
DIR_CACHE_MISSES = Counter("haystack_dir_cache_misses_total", "Directory Redis cache misses")


class AppState:
    pool: asyncpg.Pool
    http: httpx.AsyncClient
    rdb: aioredis.Redis
    stores: StorePool
    tasks: list[asyncio.Task]


state = AppState()


async def _init_db_pool() -> asyncpg.Pool:
    deadline = time.monotonic() + 30.0
    last_err: Exception | None = None
    while time.monotonic() < deadline:
        try:
            pool = await asyncpg.create_pool(DB_URL, min_size=2, max_size=10)
            async with pool.acquire() as conn:
                await conn.execute(SCHEMA_SQL)
            return pool
        except Exception as exc:
            last_err = exc
            log.warning("Waiting for Postgres directory: %s", exc)
            await asyncio.sleep(1.0)
    raise RuntimeError(f"Could not connect to Postgres within 30s: {last_err}")


async def _evict_cache1(photo_id: str) -> None:
    try:
        await state.http.delete(f"{CACHE_URL}/c/{photo_id}")
    except httpx.HTTPError:
        pass


async def _reconcile_loop() -> None:
    """Every 5s, re-send tombstones for deleted photos until all replica stores ack."""
    while True:
        await asyncio.sleep(5.0)
        try:
            async with state.pool.acquire() as conn:
                rows = await conn.fetch(
                    "SELECT id, stores FROM photos WHERE deleted AND NOT purged LIMIT 100"
                )
            for row in rows:
                photo_id = row["id"]
                stores = list(row["stores"])
                _, all_acked = await asyncio.gather(
                    _evict_cache1(photo_id),
                    state.stores.delete_photo(state.http, stores, photo_id),
                )
                if all_acked:
                    async with state.pool.acquire() as conn:
                        await conn.execute("UPDATE photos SET purged = TRUE WHERE id = $1", photo_id)
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            log.warning("Reconcile loop error: %s", exc)


async def _repair_loop() -> None:
    """Every 10s, copy under-replicated live photos to healthy missing stores."""
    total_stores = len(state.stores.all_names())
    if total_stores < 2:
        return
    while True:
        await asyncio.sleep(10.0)
        try:
            async with state.pool.acquire() as conn:
                rows = await conn.fetch(
                    """
                    SELECT id, stores FROM photos
                    WHERE NOT deleted AND COALESCE(array_length(stores, 1), 0) < $1
                    LIMIT 50
                    """,
                    total_stores,
                )
            for row in rows:
                photo_id = row["id"]
                have = list(row["stores"])
                missing = [s for s in state.stores.all_names() if s not in have and state.stores.is_healthy(s)]
                if not missing or not have:
                    continue

                full_bytes, status_f = await state.stores.get_photo(state.http, have, photo_id, "full")
                thumb_bytes, status_t = await state.stores.get_photo(state.http, have, photo_id, "thumb")
                if status_f != 200 or status_t != 200 or full_bytes is None or thumb_bytes is None:
                    continue

                for target in missing:
                    if await state.stores.put_to_store(state.http, target, photo_id, full_bytes, thumb_bytes):
                        async with state.pool.acquire() as conn:
                            await conn.execute(
                                """
                                UPDATE photos
                                SET stores = array_append(stores, $2)
                                WHERE id = $1 AND NOT deleted AND NOT ($2 = ANY(stores))
                                """,
                                photo_id,
                                target,
                            )
                        try:
                            await state.rdb.delete(f"dir:{photo_id}")
                        except Exception:
                            pass
        except asyncio.CancelledError:
            raise
        except Exception as exc:
            log.warning("Repair loop error: %s", exc)


@asynccontextmanager
async def lifespan(_: FastAPI):
    state.stores = StorePool(STORE_URLS, failure_counter=STORE_FAILURES)
    state.http = httpx.AsyncClient(
        timeout=httpx.Timeout(3.0, connect=1.0),
        limits=httpx.Limits(max_connections=100, max_keepalive_connections=20),
    )
    state.rdb = aioredis.from_url(DIR_REDIS_URL, decode_responses=True)
    state.pool = await _init_db_pool()
    state.tasks = [
        asyncio.create_task(_reconcile_loop()),
        asyncio.create_task(_repair_loop()),
    ]
    log.info("Haystack app started (stores=%s)", state.stores.all_names())
    try:
        yield
    finally:
        for task in state.tasks:
            task.cancel()
        await asyncio.gather(*state.tasks, return_exceptions=True)
        await state.http.aclose()
        await state.rdb.aclose()
        await state.pool.close()


app = FastAPI(lifespan=lifespan)


async def _lookup_directory(photo_id: str) -> dict | None:
    cache_key = f"dir:{photo_id}"
    try:
        cached = await state.rdb.get(cache_key)
        if cached is not None:
            DIR_CACHE_HITS.inc()
            return json.loads(cached)
    except Exception:
        pass

    DIR_CACHE_MISSES.inc()
    async with state.pool.acquire() as conn:
        row = await conn.fetchrow("SELECT stores, deleted FROM photos WHERE id = $1", photo_id)
    if row is None:
        # Do not cache not-found so concurrent uploads are never shadowed
        return None

    entry = {"stores": list(row["stores"]), "deleted": bool(row["deleted"])}
    try:
        await state.rdb.set(cache_key, json.dumps(entry), ex=DIR_CACHE_TTL)
    except Exception:
        pass
    return entry


@app.post("/photos", status_code=201)
async def upload_photo(request: Request):
    content_length = request.headers.get("content-length")
    if content_length is not None:
        try:
            if int(content_length) > MAX_UPLOAD_BYTES:
                REQUESTS_TOTAL.labels(op="upload", status="413").inc()
                return Response(content="Payload too large", status_code=413)
        except ValueError:
            pass

    raw = await request.body()
    if not raw:
        REQUESTS_TOTAL.labels(op="upload", status="400").inc()
        return Response(content="Empty body", status_code=400)
    if len(raw) > MAX_UPLOAD_BYTES:
        REQUESTS_TOTAL.labels(op="upload", status="413").inc()
        return Response(content="Payload too large", status_code=413)

    try:
        full_bytes, thumb_bytes = await asyncio.to_thread(process_png_sync, raw)
    except InvalidImageError as exc:
        REQUESTS_TOTAL.labels(op="upload", status="400").inc()
        return Response(content=str(exc), status_code=400)

    photo_id = uuid.uuid4().hex
    acked = await state.stores.put_photo(state.http, photo_id, full_bytes, thumb_bytes)
    if not acked:
        REQUESTS_TOTAL.labels(op="upload", status="503").inc()
        return Response(content="No healthy stores available", status_code=503)

    async with state.pool.acquire() as conn:
        await conn.execute(
            "INSERT INTO photos (id, stores, full_bytes, thumb_bytes) VALUES ($1, $2, $3, $4)",
            photo_id,
            acked,
            len(full_bytes),
            len(thumb_bytes),
        )

    REQUESTS_TOTAL.labels(op="upload", status="201").inc()
    return {"id": photo_id}


@app.get("/photos/{photo_id}")
async def get_photo(photo_id: str, size: str = Query(default="full")):
    start = time.perf_counter()
    status_code = 500
    try:
        if size not in ("full", "thumb"):
            status_code = 400
            return Response(content="Invalid size", status_code=400)

        entry = await _lookup_directory(photo_id)
        if entry is None or entry["deleted"]:
            status_code = 404
            return Response(content="Not found", status_code=404)

        # 1. Try cache1 first
        try:
            resp = await state.http.get(f"{CACHE_URL}/c/{photo_id}/{size}", timeout=3.0)
            if resp.status_code == 200:
                status_code = 200
                data = resp.content
                return Response(
                    content=data,
                    status_code=200,
                    media_type="image/webp",
                    headers={
                        "Content-Length": str(len(data)),
                        "Cache-Control": "public, max-age=3600",
                    },
                )
        except httpx.HTTPError:
            pass

        # 2. Fallback to stores directly (shuffled + circuit breaker)
        APP_CACHE_FALLBACKS.inc()
        data, store_status = await state.stores.get_photo(state.http, entry["stores"], photo_id, size)
        if store_status == 200 and data is not None:
            status_code = 200
            return Response(
                content=data,
                status_code=200,
                media_type="image/webp",
                headers={
                    "Content-Length": str(len(data)),
                    "Cache-Control": "public, max-age=3600",
                },
            )

        status_code = store_status
        return Response(
            content="Not found" if store_status == 404 else "Stores unavailable",
            status_code=store_status,
        )
    finally:
        READ_SECONDS.observe(time.perf_counter() - start)
        REQUESTS_TOTAL.labels(op="read", status=str(status_code)).inc()


@app.delete("/photos/{photo_id}", status_code=204)
async def delete_photo(photo_id: str):
    async with state.pool.acquire() as conn:
        row = await conn.fetchrow(
            "UPDATE photos SET deleted = TRUE WHERE id = $1 RETURNING stores",
            photo_id,
        )

    stores = list(row["stores"]) if row is not None else state.stores.all_names()
    try:
        await state.rdb.set(
            f"dir:{photo_id}",
            json.dumps({"stores": stores, "deleted": True}),
            ex=DIR_CACHE_TTL,
        )
    except Exception:
        pass

    _, all_acked = await asyncio.gather(
        _evict_cache1(photo_id),
        state.stores.delete_photo(state.http, stores, photo_id),
    )

    if row is not None and all_acked:
        async with state.pool.acquire() as conn:
            await conn.execute("UPDATE photos SET purged = TRUE WHERE id = $1", photo_id)

    REQUESTS_TOTAL.labels(op="delete", status="204").inc()
    return Response(status_code=204)


@app.get("/healthz")
async def healthz():
    try:
        async with state.pool.acquire() as conn:
            await conn.fetchval("SELECT 1")
    except Exception:
        return Response(content="Directory unavailable", status_code=503)

    if not await state.stores.any_store_healthy(state.http):
        return Response(content="All stores unavailable", status_code=503)

    return {"status": "ok"}


@app.get("/metrics")
async def metrics():
    return Response(content=generate_latest(), media_type=CONTENT_TYPE_LATEST)
