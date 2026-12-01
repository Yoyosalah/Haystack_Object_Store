#!/usr/bin/env bash
set -euo pipefail

source ./haystack.env

echo "=== 1. Starting stack ==="
docker compose up -d --build --wait

echo "=== 2. Running full black-box grader suite (includes restart, kill store, kill cache, network partition) ==="
python3 haystack_check.py \
  --base "$BASE_URL" \
  --stores "$STORE_CONTAINERS" \
  --cache "$CACHE_CONTAINER" \
  --network "$NETWORK" \
  --photos 100 \
  --json result.json

echo "=== 3. Results saved to result.json ==="
cat result.json