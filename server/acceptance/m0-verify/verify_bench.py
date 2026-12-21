#!/usr/bin/env python3
"""M0 benchmark report checker.

Reads a benchmark report (JSON or Markdown) produced by the dev M0 bench run
and checks that it contains the evidence required by plan §3 M0 deliverable 4:
  * dataset scale (37,363 media items / 69,798 files / 79 libraries);
  * both drivers modernc.org/sqlite and mattn/go-sqlite3;
  * workloads: homepage, poster wall, search, Jellyfin /Items;
  * concurrency 8, p50, p95, RSS, query plan for each driver/workload;
  * homepage p95 not worse than the Python baseline numbers mentioned in the
    plan (200/155/95/78 ms) once 4C8G reproduction is available.

Because report formats vary, this script is a strict evidence extractor with
regex heuristics and reports what is missing rather than silently passing.
Usage:
  python3 verify_bench.py --report path/to/report.md|json [--json-out out.json]
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

REQUIRED_DRIVERS = ["modernc", "mattn"]
REQUIRED_WORKLOADS = {
    "homepage": [r"homepage|首页"],
    "poster_wall": [r"poster.?wall|海报墙"],
    "search": [r"\bsearch\b|搜索"],
    "jellyfin_items": [r"jellyfin.*?/items|/items\b"],
}
REQUIRED_METRICS = {
    "p50": [r"p50"],
    "p95": [r"p95"],
    "rss": [r"rss"],
    "query_plan": [r"query.?plan|execution plan|explain", r"查询计划"],
}
BASELINE_HOME_P95 = "200/155/95/78 ms"


def flatten(obj, prefix=""):
    if isinstance(obj, dict):
        for k, v in obj.items():
            yield from flatten(v, f"{prefix}.{k}" if prefix else str(k))
    elif isinstance(obj, list):
        for i, v in enumerate(obj):
            yield from flatten(v, f"{prefix}[{i}]")
    else:
        yield prefix, obj


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--report", type=Path, required=True)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()
    path = args.report
    raw_text = path.read_text(encoding="utf-8", errors="replace")
    text = raw_text.lower()
    missing = []
    facts = {}

    if path.suffix.lower() == ".json":
        data = json.loads(raw_text)
        keys = " ".join(k.lower() for k, _ in flatten(data))
        haystack = text
        facts["parsed_json"] = True
    else:
        keys = text
        haystack = text

    for d in REQUIRED_DRIVERS:
        if not re.search(d, haystack):
            missing.append(f"driver {d} not found in report")
    for wl, patterns in REQUIRED_WORKLOADS.items():
        if not any(re.search(p, haystack, re.I) for p in patterns):
            missing.append(f"workload {wl} not found in report")
    for metric, patterns in REQUIRED_METRICS.items():
        if not any(re.search(p, haystack, re.I) for p in patterns):
            missing.append(f"metric {metric} not found in report")
    for num, label in ((r"37[\s,.]?3\d{2}|37363", "37363 media_items"), (r"69[\s,.]?7\d{2}|69798", "69798 library_files"), (r"\b79\b", "79 libraries"), (r"concurren\w*\s*[:=]?\s*8|8\s*(?:concurrent|并发|workers|threads)", "8 concurrency")):
        if not re.search(num, haystack, re.I):
            missing.append(f"dataset/param evidence missing: {label}")
    if not re.search(r"wal|busy_timeout|foreign_keys|synchronous", haystack, re.I):
        missing.append("SQLite PRAGMA evidence missing")

    # Look for numeric p95 values near homepage mentions.
    home_p95 = []
    for m in re.finditer(r"(homepage|首页)[^\n]{0,200}?p95[^0-9]{0,20}([0-9]+(?:\.[0-9]+)?)\s*ms", haystack, re.I):
        home_p95.append(float(m.group(2)))
    for m in re.finditer(r"p95[^0-9]{0,20}([0-9]+(?:\.[0-9]+)?)\s*ms[^\n]{0,120}?(homepage|首页)", haystack, re.I):
        home_p95.append(float(m.group(1)))
    facts["homepage_p95_ms_candidates"] = home_p95
    facts["baseline_reference_homepage_p95"] = BASELINE_HOME_P95

    out = {
        "ok": not missing,
        "report": str(path),
        "missing_evidence": missing,
        "facts": facts,
        "note": "Heuristic evidence check; 4C8G reproduction and p95-vs-baseline judgement are recorded manually in the PR comment.",
    }
    text_out = json.dumps(out, ensure_ascii=False, indent=2)
    print(text_out)
    if args.json_out:
        args.json_out.write_text(text_out + "\n", encoding="utf-8")
    return 0 if out["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
