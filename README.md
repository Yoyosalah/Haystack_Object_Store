# Haystack Object Store

A Haystack-style photo object store (Beaver et al., OSDI 2010) built for the
Net-Centric Computing course, Lab 3, Alexandria University, Fall 2026.

Photos are uploaded as PNG, scaled to two WebP sizes (`full`, `thumb`), replicated on two
store hosts that keep an in-memory index over append-only volume files, and served through
a cache and an NGINX front end. A PostgreSQL directory records where each photo lives.

## Quick start

Requirements: Docker (with Compose v2), about 4 GB of free RAM and a few GB of disk.
Python 3.9+ is needed only for the checker and the plot script.

```bash
docker compose up -d --build --wait
```

The front end is then at <http://localhost:8080>. The first build downloads base images and
can take several minutes. Stop everything with `docker compose down` (add `-v` to also
delete all stored photos and the directory).

## Architecture

```
client -> proxy (NGINX :8080) -> app (FastAPI :8000) -+-> directory (PostgreSQL)
                                                      +-> redis (Valkey: db1 directory cache)
                                                      +-> cache1 (FastAPI :8000) -> redis (db0 photo bytes)
                                                      |         \
                                                      +-> store1 (Go :8080) <- miss
                                                      +-> store2 (Go :8080) <- miss
prometheus :9090 and grafana :3000 scrape app, cache1, store1, store2
```

| Container    | Technology          | Port (host)     | Purpose |
|--------------|---------------------|-----------------|---------|
| `proxy`      | NGINX 1.27          | 8080 (published)| Front end |
| `app`        | Python, FastAPI     | 8000            | API, image scaling, replication, repair, delete |
| `directory`  | PostgreSQL 16       | 5432            | Photo id to hosts and flags |
| `redis`      | Valkey 7.2          | 6379            | Photo cache (db0) and directory cache (db1) |
| `cache1`     | Python, FastAPI     | 8000            | Photo cache with hit and miss counters |
| `store1`, `store2` | Go (own code) | 8080            | Append-only volume files with in-memory index |
| `prometheus` | Prometheus 2.54     | 9090 (published)| Metrics |
| `grafana`    | Grafana 11.2        | 3000 (published)| Graphs (login `admin` / `admin`) |

Only ports 8080, 9090 and 3000 are published. All other nodes talk to each other only over
the Docker network `haystack_net`.

## HTTP interface (front end, port 8080)

| Request | Behavior |
|---------|----------|
| `POST /photos` (body: PNG, `Content-Type: image/png`) | `201` and `{"id": "<string>"}` |
| `GET /photos/{id}?size=full` or `size=thumb` | `200` with `image/webp`; `404` for unknown or deleted ids; `size` defaults to `full` |
| `DELETE /photos/{id}` | `204`; later reads return `404`, even if the photo was cached |
| `GET /healthz` | `200` when the directory and at least one store are reachable |
| `GET /metrics` | Prometheus text including `haystack_cache_hits_total` and `haystack_cache_misses_total` |

Try it by hand:

```bash
curl -s -X POST -H "Content-Type: image/png" --data-binary @photo.png http://localhost:8080/photos
# {"id":"3f2c..."}
curl -s -o full.webp  "http://localhost:8080/photos/<id>?size=full"
curl -s -o thumb.webp "http://localhost:8080/photos/<id>?size=thumb"
curl -s -X DELETE -i http://localhost:8080/photos/<id>
```

## Run the tests


```bash
python haystack_check.py --base http://localhost:8080 \
    --stores store1,store2 --cache cache1 --network haystack_net \
    --json result.json
```

Without `--stores`, `--cache` and `--network`, the fault checks are skipped. The script
exits with a nonzero status if any check fails.

The wrapper `scripts/fault_test.sh` starts the stack and runs the full checker, including
the three failure scenarios. Run it from the repository root (use Git Bash or WSL on Windows):

```bash
bash scripts/fault_test.sh
```

Store unit tests (Go 1.22 or newer):

```bash
cd store && go test ./...
```

## Failure demos by hand

These are the same operations the checker performs. Watch `curl http://localhost:8080/healthz`
and photo reads in another terminal while you run them.

```bash
# 1. Kill a store; reads continue from the other replica; restart and it rebuilds its index
docker kill store1
docker start store1
docker logs store1            # the store only listens after it finished rebuilding

# 2. Kill the cache; reads fall through to the stores
docker kill cache1
docker start cache1

# 3. Cut the network between the nodes and one store, then heal it
docker network disconnect haystack_net store1
docker network connect    haystack_net store1
```

## Observability

* Raw metrics: `curl http://localhost:8080/metrics` (cache1's counters), and the `app`,
  `store1` and `store2` metrics through Prometheus.
* Prometheus UI: <http://localhost:9090> (scrapes every 2 seconds).
* Grafana: <http://localhost:3000>. Add a Prometheus data source with URL
  `http://prometheus:9090`; no dashboards are provisioned.

Useful queries:

| What | PromQL |
|------|--------|
| Cache hit rate | `sum(rate(haystack_cache_hits_total[30s])) / (sum(rate(haystack_cache_hits_total[30s])) + sum(rate(haystack_cache_misses_total[30s])))` |
| Read latency p50 | `histogram_quantile(0.5, sum(rate(haystack_read_seconds_bucket[30s])) by (le))` |
| Read latency p99 | `histogram_quantile(0.99, sum(rate(haystack_read_seconds_bucket[30s])) by (le))` |
| Disk operations per read | `sum(rate(haystack_store_disk_ops_total[30s])) / sum(rate(haystack_store_reads_total[30s]))` |



## Reclaiming space

Deleting a photo appends tombstones; space is freed by compaction, which is triggered manually
on a store:

```bash
docker exec store1 wget -qO- --post-data="" http://localhost:8080/admin/compact
```

## Repository layout

```
docker-compose.yml     whole system on one machine (every container has a container_name)
haystack.env           BASE_URL, STORE_CONTAINERS, CACHE_CONTAINER, NETWORK
haystack_check.py      course checker
app/                   FastAPI app: main.py, stores.py (replica pool), images.py (WebP scaling)
cache/                 photo cache service
store/                 Go store: cmd/, internal/needle, internal/volume, internal/api (+ tests)
proxy/nginx.conf       front end routing
monitoring/            prometheus.yml
scripts/               fault_test.sh, plot_metrics.py
report/                report.tex and figures/
```
