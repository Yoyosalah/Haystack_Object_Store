import os
import httpx
import redis.asyncio as redis
from fastapi import FastAPI, Response, HTTPException
from prometheus_client import Counter, Histogram, generate_latest, CONTENT_TYPE_LATEST

app = FastAPI()

REDIS_URL = os.getenv("REDIS_URL", "redis://redis:6379/0")
STORE_URLS = [u.strip() for u in os.getenv("STORE_URLS", "http://store1:8080,http://store2:8080").split(",") if u.strip()]
CACHE_TTL = int(os.getenv("CACHE_TTL", "3600"))

rdb = redis.from_url(REDIS_URL, decode_responses=False)

CACHE_HITS = Counter("haystack_cache_hits_total", "Total photo cache hits")
CACHE_MISSES = Counter("haystack_cache_misses_total", "Total photo cache misses")
READ_LATENCY = Histogram(
    "haystack_cache_read_duration_seconds",
    "Cache read latency in seconds",
    buckets=[0.001, 0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1.0, 2.5]
)

@app.get("/healthz")
async def healthz():
    try:
        await rdb.ping()
        return {"status": "ok"}
    except Exception:
        raise HTTPException(status_code=503, detail="Redis unavailable")

@app.get("/metrics")
async def metrics():
    return Response(content=generate_latest(), media_type=CONTENT_TYPE_LATEST)

@app.get("/c/{photo_id}/{size}")
async def get_cached_photo(photo_id: str, size: str):
    with READ_LATENCY.time():
        cache_key = f"photo:{photo_id}:{size}"
        
        # 1. Check Redis/Valkey
        try:
            cached_bytes = await rdb.get(cache_key)
            if cached_bytes is not None:
                CACHE_HITS.inc()
                return Response(content=cached_bytes, media_type="image/webp")
        except Exception:
            # If Redis hiccups internally, treat as miss and fall through to stores
            pass

        CACHE_MISSES.inc()

        # 2. Cache miss -> fetch from replica stores with failover
        async with httpx.AsyncClient(timeout=2.0) as client:
            for store_url in STORE_URLS:
                try:
                    resp = await client.get(f"{store_url}/v/{photo_id}/{size}")
                    if resp.status_code == 200:
                        data = resp.content
                        ctype = resp.headers.get("content-type", "image/webp")
                        try:
                            await rdb.set(cache_key, data, ex=CACHE_TTL)
                        except Exception:
                            pass
                        return Response(content=data, media_type=ctype)
                except httpx.RequestError:
                    # Store down or partitioned -> try next replica
                    continue

        raise HTTPException(status_code=404, detail="Photo not found in cache or stores")

@app.delete("/c/{photo_id}")
async def invalidate_photo(photo_id: str):
    # Invalidate both full and thumb sizes on delete or replace
    try:
        await rdb.delete(f"photo:{photo_id}:full", f"photo:{photo_id}:thumb")
    except Exception:
        pass
    return Response(status_code=204)