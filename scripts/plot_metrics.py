#!/usr/bin/env python3
"""Draw the report graph from the project's own Prometheus metrics.

Panels: cache hit rate, read latency (p50, p99), disk operations per read.

Run it after a workload that includes a failure (for example haystack_check.py),
while Prometheus (http://localhost:9090) is still holding the data.

Needs matplotlib (pip install matplotlib). Everything else is standard library.

Examples:
  python scripts/plot_metrics.py --minutes 10 --out report/figures/metrics
  python scripts/plot_metrics.py --minutes 10 --mark 14:32:10="kill cache1"
"""
import argparse
import datetime as dt
import json
import time
import urllib.parse
import urllib.request

import matplotlib

matplotlib.use("Agg")
import matplotlib.pyplot as plt  # noqa: E402

W = "30s"  # rate window
QUERIES = {
    "hit_rate": (
        f"sum(rate(haystack_cache_hits_total[{W}])) / "
        f"(sum(rate(haystack_cache_hits_total[{W}])) + sum(rate(haystack_cache_misses_total[{W}])))"
    ),
    "p50": f"histogram_quantile(0.5, sum(rate(haystack_read_seconds_bucket[{W}])) by (le))",
    "p99": f"histogram_quantile(0.99, sum(rate(haystack_read_seconds_bucket[{W}])) by (le))",
    "disk_ops": (
        f"sum(rate(haystack_store_disk_ops_total[{W}])) / "
        f"sum(rate(haystack_store_reads_total[{W}]))"
    ),
}


def query_range(prom, expr, start, end, step):
    qs = urllib.parse.urlencode({"query": expr, "start": start, "end": end, "step": step})
    with urllib.request.urlopen(f"{prom}/api/v1/query_range?{qs}", timeout=20) as r:
        data = json.load(r)
    if data.get("status") != "success" or not data["data"]["result"]:
        return [], []
    xs, ys = [], []
    for ts, val in data["data"]["result"][0]["values"]:
        if val in ("NaN", "+Inf", "-Inf"):
            continue  # idle periods give 0/0
        xs.append(dt.datetime.fromtimestamp(float(ts)))
        ys.append(float(val))
    return xs, ys


def parse_mark(text):
    when, _, label = text.partition("=")
    t = dt.datetime.strptime(when, "%H:%M:%S").time()
    return dt.datetime.combine(dt.date.today(), t), label or when


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    ap.add_argument("--prom", default="http://localhost:9090")
    ap.add_argument("--minutes", type=float, default=10, help="how far back to plot")
    ap.add_argument("--step", type=int, default=2, help="seconds between points")
    ap.add_argument("--out", default="report/figures/metrics", help="output path without extension")
    ap.add_argument("--mark", action="append", default=[], help='HH:MM:SS="label" event marker (repeatable)')
    a = ap.parse_args()

    end = time.time()
    start = end - a.minutes * 60
    series = {k: query_range(a.prom, q, start, end, a.step) for k, q in QUERIES.items()}
    marks = [parse_mark(m) for m in a.mark]

    fig, axes = plt.subplots(3, 1, figsize=(9, 8), sharex=True)

    xs, ys = series["hit_rate"]
    axes[0].plot(xs, ys, color="tab:green")
    axes[0].set_ylabel("cache hit rate")
    axes[0].set_ylim(0, 1.05)

    for key, label, color in (("p50", "p50", "tab:blue"), ("p99", "p99", "tab:red")):
        xs, ys = series[key]
        axes[1].plot(xs, [y * 1000 for y in ys], label=label, color=color)
    axes[1].set_ylabel("read latency (ms)")
    axes[1].legend(loc="upper right")

    xs, ys = series["disk_ops"]
    axes[2].plot(xs, ys, color="tab:purple")
    axes[2].set_ylabel("disk ops per read")
    axes[2].set_ylim(0, 2)
    axes[2].set_xlabel("time")

    for when, label in marks:
        for ax in axes:
            ax.axvline(when, color="gray", linestyle="--", linewidth=1)
        axes[0].annotate(label, (when, 1.0), rotation=90, va="top", ha="right", fontsize=8)

    for ax in axes:
        ax.grid(alpha=0.3)
    fig.suptitle("Haystack metrics (from Prometheus)")
    fig.tight_layout()

    for ext in ("pdf", "png"):
        fig.savefig(f"{a.out}.{ext}", dpi=150)
    print(f"wrote {a.out}.pdf and {a.out}.png")

    empty = [k for k, (xs, _) in series.items() if not xs]
    if empty:
        print("warning: no data for", ", ".join(empty), "- generate traffic first, then rerun")


if __name__ == "__main__":
    main()