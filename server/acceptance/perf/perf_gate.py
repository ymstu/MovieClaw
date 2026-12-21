#!/usr/bin/env python3
"""4C8G HTTP latency/resource gate for the MovieClaw Go rewrite (stdlib only).

Measures the latency tests in ``perf/thresholds.json`` against a running seeded
backend using a real admin login, evaluates absolute p50/p95 ceilings, optional
30% p95 regression versus a reference report, and optional main-process RSS
sampling when ``--pid`` is given. See ``perf/README.md`` for the full method.
"""

from __future__ import annotations

import argparse
import json
import math
import statistics
import subprocess
import sys
import time
import urllib.parse
from pathlib import Path

HERE = Path(__file__).resolve().parent
ACCEPTANCE = HERE.parent
if str(ACCEPTANCE) not in sys.path:
    sys.path.insert(0, str(ACCEPTANCE))

from route_auth_probe import HttpSession  # noqa: E402


def percentile_nearest_rank(sorted_values: list[float], pct: float) -> float:
    if not sorted_values:
        raise ValueError("empty sample")
    index = max(0, min(len(sorted_values) - 1, math.ceil(pct / 100.0 * len(sorted_values)) - 1))
    return sorted_values[index]


def build_query(path: str, query: dict | None) -> str:
    if not query:
        return path
    parts = urllib.parse.urlsplit(path)
    pair = urllib.parse.parse_qsl(parts.query, keep_blank_values=True)
    pair.extend((str(k), str(v)) for k, v in query.items())
    encoded = urllib.parse.urlencode(pair)
    return urllib.parse.urlunsplit((parts.scheme, parts.netloc, parts.path, encoded, parts.fragment))


def _sample_rss_mb(pid: int) -> tuple[float | None, float | None]:
    status_path = Path(f"/proc/{pid}/status")
    if status_path.is_file():
        rss_kb = peak_kb = None
        for line in status_path.read_text(encoding="utf-8", errors="replace").splitlines():
            if line.startswith("VmRSS:"):
                rss_kb = float(line.split()[1])
            elif line.startswith("VmHWM:"):
                peak_kb = float(line.split()[1])
        rss = rss_kb / 1024.0 if rss_kb is not None else None
        peak = peak_kb / 1024.0 if peak_kb is not None else rss
        return rss, peak
    try:
        out = subprocess.check_output(
            ["ps", "-o", "rss=", "-p", str(pid)], text=True, stderr=subprocess.DEVNULL
        ).strip()
        if out:
            mb = float(out) / 1024.0
            return mb, mb
    except (OSError, subprocess.CalledProcessError, ValueError):
        pass
    return None, None


def load_reference_report(path: Path) -> dict[str, dict]:
    data = json.loads(path.read_text(encoding="utf-8"))
    mapping: dict[str, dict] = {}
    for key in ("results", "tests", "cases"):
        items = data.get(key)
        if isinstance(items, list):
            for item in items:
                if not isinstance(item, dict):
                    continue
                ident = item.get("id") or item.get("name") or item.get("label")
                if ident:
                    mapping[str(ident)] = item
    if not mapping and isinstance(data, dict):
        for key, value in data.items():
            if isinstance(value, dict) and ("p95_ms" in value or "p95" in value):
                mapping[str(key)] = value
    return mapping


def _metric(item: dict, name: str):
    for key in (f"{name}_ms", name):
        if key in item and item[key] is not None:
            return float(item[key])
    return None


def run_test(
    session: HttpSession,
    test: dict,
    *,
    cookie: str,
    cookie_name: str,
    warmup: int,
    rounds: int,
) -> dict:
    method = str(test.get("method", "GET")).upper()
    path = build_query(str(test["path"]), test.get("query"))
    auth = test.get("auth", "admin")
    headers = {"Cookie": f"{cookie_name}={cookie}"} if auth == "admin" else {}
    expected_status = test.get("expect_status", 200)
    result: dict = {
        "id": test["id"],
        "method": method,
        "path": path,
        "auth": auth,
        "ok": False,
        "errors": [],
    }
    # Warm up; fail fast on non-expected status so config/auth drift is obvious.
    for index in range(warmup):
        status, body, _ = session.request(method, path, headers=headers, use_cookies=False)
        if status != expected_status:
            result["errors"].append(
                f"warmup[{index}] HTTP {status}, expected {expected_status}: "
                f"{body.decode('utf-8', errors='replace')[:200]}"
            )
            return result
    latencies: list[float] = []
    sizes: list[int] = []
    for index in range(rounds):
        started = time.perf_counter()
        status, body, _ = session.request(method, path, headers=headers, use_cookies=False)
        elapsed = (time.perf_counter() - started) * 1000.0
        if status != expected_status:
            result["errors"].append(
                f"round[{index}] HTTP {status}, expected {expected_status}: "
                f"{body.decode('utf-8', errors='replace')[:200]}"
            )
            return result
        latencies.append(elapsed)
        sizes.append(len(body))
    ordered = sorted(latencies)
    p50 = statistics.median(ordered)
    p95 = percentile_nearest_rank(ordered, 95)
    result.update({
        "rounds": rounds,
        "warmup": warmup,
        "min_ms": round(ordered[0], 2),
        "p50_ms": round(p50, 2),
        "p95_ms": round(p95, 2),
        "max_ms": round(ordered[-1], 2),
        "mean_ms": round(statistics.mean(ordered), 2),
        "bytes_last": sizes[-1] if sizes else 0,
        "baseline_p50_ms": test.get("baseline_p50_ms"),
        "baseline_p95_ms": test.get("baseline_p95_ms"),
        "p50_ms_max": test.get("p50_ms_max"),
        "p95_ms_max": test.get("p95_ms_max"),
    })
    if test.get("p50_ms_max") is not None and p50 > float(test["p50_ms_max"]):
        result["errors"].append(f"p50 {p50:.2f} ms > ceiling {test['p50_ms_max']} ms")
    if test.get("p95_ms_max") is not None and p95 > float(test["p95_ms_max"]):
        result["errors"].append(f"p95 {p95:.2f} ms > ceiling {test['p95_ms_max']} ms")
    result["ok"] = not result["errors"]
    return result


def build_report(
    base_url: str,
    thresholds_path: Path,
    *,
    admin_user: str = "admin",
    admin_password: str = "s3cret-pass",
    cookie_name: str = "movieclaw_session",
    timeout: float = 120.0,
    rounds_override: int | None = None,
    warmup_override: int | None = None,
    compare_report: Path | None = None,
    pid: int | None = None,
) -> dict:
    config = json.loads(thresholds_path.read_text(encoding="utf-8"))
    method_cfg = config.get("method") or {}
    warmup = int(warmup_override if warmup_override is not None else method_cfg.get("warmup_rounds", 2))
    rounds = int(rounds_override if rounds_override is not None else method_cfg.get("measured_rounds", 30))
    tests = config.get("latency_tests") or []
    if not tests:
        raise ValueError(f"{thresholds_path}: missing latency_tests")

    rss_before = peak_before = None
    if pid is not None:
        rss_before, peak_before = _sample_rss_mb(pid)
        if rss_before is None:
            raise ValueError(f"cannot sample RSS for pid {pid}")

    session = HttpSession(base_url, timeout=timeout)
    try:
        cookie = session.login(admin_user, admin_password, cookie_name)
    except Exception as exc:
        raise ValueError(f"admin login failed before perf tests: {exc}") from exc

    results: list[dict] = []
    for test in tests:
        results.append(
            run_test(
                session, test,
                cookie=cookie, cookie_name=cookie_name,
                warmup=warmup, rounds=rounds,
            )
        )

    rss_after = peak_after = None
    if pid is not None:
        rss_after, peak_after = _sample_rss_mb(pid)
        if rss_after is None:
            raise ValueError(f"cannot sample RSS for pid {pid} after tests")

    warnings: list[str] = []
    # Relative comparison to reference report
    relative = {"evaluated": False}
    if compare_report is not None:
        reference = load_reference_report(compare_report)
        rel_cfg = method_cfg.get("relative_gate") or {}
        p95_factor = float(rel_cfg.get("p95_factor", 1.3))
        p50_factor = rel_cfg.get("p50_factor")
        relative = {
            "evaluated": True,
            "reference_report": str(compare_report),
            "p95_factor": p95_factor,
            "p50_factor": p50_factor,
            "failures": [],
        }
        for result in results:
            ref = reference.get(result["id"])
            if ref is None:
                relative["failures"].append(f"{result['id']}: missing from reference report")
                continue
            ref_p95 = _metric(ref, "p95")
            cand_p95 = result.get("p95_ms")
            if ref_p95 is None or cand_p95 is None:
                continue
            limit = ref_p95 * p95_factor
            if cand_p95 > limit:
                msg = (
                    f"{result['id']}: p95 {cand_p95:.2f} ms > reference p95 "
                    f"{ref_p95:.2f} ms * {p95_factor} = {limit:.2f} ms"
                )
                relative["failures"].append(msg)
                result["errors"].append(msg)
            if p50_factor is not None:
                ref_p50 = _metric(ref, "p50")
                cand_p50 = result.get("p50_ms")
                if ref_p50 is not None and cand_p50 is not None and cand_p50 > ref_p50 * float(p50_factor):
                    msg = (
                        f"{result['id']}: p50 {cand_p50:.2f} ms > reference p50 "
                        f"{ref_p50:.2f} ms * {p50_factor}"
                    )
                    relative["failures"].append(msg)
                    result["errors"].append(msg)
            result["ok"] = not result["errors"]
    else:
        warnings.append(
            "--compare-report not supplied; relative p95 regression gate was not evaluated; "
            "absolute 4C8G ceilings still apply."
        )

    # Resource gates
    resource_cfg = config.get("resource_gates") or {}
    resources: dict = {"evaluated": False}
    resource_failures: list[str] = []
    if pid is None:
        warnings.append(
            "--pid not supplied; main-process RSS gates were not evaluated. "
            "Run with the backend PID on Linux/container and sample cgroup/Next separately."
        )
    else:
        steady = rss_after
        peak = max(v for v in (rss_before, rss_after, peak_before, peak_after) if v is not None)
        steady_max = resource_cfg.get("main_rss_steady_mb_max")
        peak_max = resource_cfg.get("main_rss_peak_mb_max")
        resources = {
            "evaluated": True,
            "pid": pid,
            "rss_start_mb": round(rss_before, 2),
            "rss_end_mb": round(rss_after, 2),
            "rss_steady_mb": round(steady, 2),
            "rss_peak_mb": round(peak, 2),
            "steady_max_mb": steady_max,
            "peak_max_mb": peak_max,
            "note": "On Linux VmHWM is the peak; on macOS only start/end RSS samples are available.",
        }
        if steady_max is not None and steady > float(steady_max):
            resource_failures.append(f"steady RSS {steady:.2f} MB > {steady_max} MB")
        if peak_max is not None and peak > float(peak_max):
            resource_failures.append(f"peak RSS {peak:.2f} MB > {peak_max} MB")
        resources["ok"] = not resource_failures
        resources["failures"] = resource_failures

    all_ok = all(r["ok"] for r in results) and not resource_failures and not (
        relative.get("evaluated") and relative.get("failures")
    )
    return {
        "ok": all_ok,
        "base_url": base_url,
        "thresholds": str(thresholds_path),
        "target": config.get("target"),
        "dataset": config.get("dataset"),
        "config_rounds": {"warmup": warmup, "measured": rounds},
        "results": results,
        "summary": {
            "tests": len(results),
            "passed": sum(1 for r in results if r["ok"]),
            "failed": sum(1 for r in results if not r["ok"]),
        },
        "relative": relative,
        "resources": resources,
        "warnings": warnings,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True)
    parser.add_argument(
        "--thresholds", type=Path, default=HERE / "thresholds.json"
    )
    parser.add_argument("--admin-user", default="admin")
    parser.add_argument("--admin-password", default="s3cret-pass")
    parser.add_argument("--cookie-name", default="movieclaw_session")
    parser.add_argument("--timeout", type=float, default=120.0)
    parser.add_argument("--rounds", type=int, default=None)
    parser.add_argument("--warmup", type=int, default=None)
    parser.add_argument("--compare-report", type=Path, default=None)
    parser.add_argument("--pid", type=int, default=None, help="backend main process PID for RSS sampling")
    parser.add_argument("--out", type=Path, default=None, help="write JSON report")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    try:
        report = build_report(
            args.base_url, args.thresholds,
            admin_user=args.admin_user, admin_password=args.admin_password,
            cookie_name=args.cookie_name, timeout=args.timeout,
            rounds_override=args.rounds, warmup_override=args.warmup,
            compare_report=args.compare_report, pid=args.pid,
        )
    except (OSError, json.JSONDecodeError, ValueError, RuntimeError) as exc:
        print(f"perf_gate: {exc}", file=sys.stderr)
        return 2

    if args.out:
        args.out.parent.mkdir(parents=True, exist_ok=True)
        args.out.write_text(
            json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        s = report["summary"]
        print(
            f"perf_gate: {'PASS' if report['ok'] else 'FAIL'} base_url={report['base_url']} "
            f"tests={s['tests']} passed={s['passed']} failed={s['failed']}"
        )
        for result in report["results"]:
            status = "PASS" if result["ok"] else "FAIL"
            if "p50_ms" in result:
                print(
                    f"  {status} {result['id']}: p50={result['p50_ms']} ms "
                    f"(max {result['p50_ms_max']}) p95={result['p95_ms']} ms "
                    f"(max {result['p95_ms_max']}) bytes={result.get('bytes_last')}"
                )
            else:
                print(f"  {status} {result['id']}: {result['errors']}")
        if report["relative"].get("evaluated"):
            print(
                f"  relative gate vs {report['relative']['reference_report']}: "
                f"{'PASS' if not report['relative'].get('failures') else 'FAIL'}"
            )
        if report["resources"].get("evaluated"):
            print(
                f"  resources: steady={report['resources']['rss_steady_mb']} MB "
                f"peak={report['resources']['rss_peak_mb']} MB"
            )
        for warning in report["warnings"]:
            print(f"WARN: {warning}")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
