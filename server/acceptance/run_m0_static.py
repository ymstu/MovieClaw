#!/usr/bin/env python3
"""M0 static acceptance orchestrator (stdlib only, no running server needed).

Runs the static gates and fixture/manifest consistency checks:

1. ``contract_guard``: OpenAPI operationId/summary/DELETE x-cli-dangerous/legacy
   and removed-feature checks, optional source scan and baseline delta.
2. ``route_auth_guard``: auth allowlist vs spec + Jellyfin matrix integrity.
3. Fixture/manifest sanity: schema baseline counts/columns, seed manifest rows,
   secrets fixtures, fake upstream routes, differential smoke requests and
   normalize rules, perf threshold endpoints, test inventory (if present).

Live checks are separate: ``route_auth_probe.py``, ``jellyfin_probe.py``,
``differential/diff_harness.py``, ``seed_db_probe.py`` and
``perf/perf_gate.py``.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import contract_guard  # noqa: E402
import route_auth_guard  # noqa: E402
from seed_db_probe import parse_schema_baseline  # noqa: E402

TABLE_COLUMNS_RE = re.compile(
    r"(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[\"`]?([A-Za-z0-9_]+)[\"`]?\s*\((.*?)\n\s*\);"
)


def split_top_level_commas(body: str) -> list[str]:
    parts: list[str] = []
    current: list[str] = []
    depth = 0
    quote = ""
    for ch in body:
        if quote:
            current.append(ch)
            if ch == quote:
                quote = ""
            continue
        if ch in ("'", '"', "`"):
            quote = ch
            current.append(ch)
        elif ch == "(":
            depth += 1
            current.append(ch)
        elif ch == ")":
            depth = max(0, depth - 1)
            current.append(ch)
        elif ch == "," and depth == 0:
            parts.append("".join(current))
            current = []
        else:
            current.append(ch)
    if current:
        parts.append("".join(current))
    return parts


def parse_table_columns(sql: str) -> dict[str, set[str]]:
    columns: dict[str, set[str]] = {}
    for match in TABLE_COLUMNS_RE.finditer(sql):
        table = match.group(1)
        body = match.group(2)
        names: set[str] = set()
        for part in split_top_level_commas(body):
            stripped = part.strip()
            if not stripped:
                continue
            upper = stripped.upper()
            if upper.startswith((
                "PRIMARY KEY", "CONSTRAINT", "UNIQUE", "CHECK", "FOREIGN KEY", "ON DELETE"
            )):
                continue
            name = stripped.split()[0].strip('`"')
            if name:
                names.add(name)
        columns[table] = names
    return columns


def spec_path_regex(template: str) -> re.Pattern:
    parts = re.split(r"(\{[^{}]+\})", template)
    out = []
    for part in parts:
        if part.startswith("{") and part.endswith("}"):
            out.append(r"[^/]+")
        else:
            out.append(re.escape(part))
    return re.compile("^" + "".join(out) + "$")


def path_matches_spec(path: str, spec_paths: list[str]) -> bool:
    concrete = path.split("?", 1)[0]
    return any(spec_path_regex(template).match(concrete) for template in spec_paths)


def check_fixture_sanity(paths: dict[str, Path]) -> tuple[list[str], list[str], dict]:
    errors: list[str] = []
    warnings: list[str] = []
    stats: dict = {}
    required = ["seed", "secrets", "fake_upstream", "auth", "jellyfin", "removed",
                "requests", "normalize", "thresholds"]
    loaded: dict = {}
    for key in required:
        path = paths.get(key)
        if path is None or not path.is_file():
            errors.append(f"missing required asset {key}: {path}")
            continue
        try:
            loaded[key] = json.loads(path.read_text(encoding="utf-8"))
        except (OSError, json.JSONDecodeError) as exc:
            errors.append(f"{key} ({path}): invalid JSON: {exc}")

    schema_sql_path = paths.get("schema")
    if schema_sql_path is None or not schema_sql_path.is_file():
        errors.append(f"missing schema baseline: {schema_sql_path}")
    else:
        try:
            loaded["schema_sql"] = schema_sql_path.read_text(encoding="utf-8")
        except OSError as exc:
            errors.append(f"cannot read schema baseline: {exc}")

    # Seed manifest vs schema baseline
    if loaded.get("schema_sql") is not None and "seed" in loaded:
        sql = loaded["schema_sql"]
        baseline = parse_schema_baseline(sql)
        columns = parse_table_columns(sql)
        manifest = loaded["seed"]
        exp = manifest.get("schema_expectations") or {}
        non_virtual = baseline["tables"] - baseline["virtual"]
        actual_counts = {
            "explicit_create_table_count": len(non_virtual),
            "explicit_tables_total_including_virtual": len(baseline["tables"]),
            "trigger_count": len(baseline["triggers"]),
            "index_count": len(baseline["indexes"]),
        }
        for key, actual in actual_counts.items():
            if exp.get(key) is not None and exp[key] != actual:
                errors.append(f"seed_manifest.schema_expectations.{key}={exp[key]} but baseline has {actual}")
        search_tables = set(exp.get("search_tables") or [])
        virtual = set(exp.get("virtual_tables") or baseline["virtual"])
        domain = len(baseline["tables"] - {"alembic_version"} - search_tables - virtual)
        if exp.get("domain_table_count") is not None and domain != exp["domain_table_count"]:
            errors.append(
                f"seed_manifest.schema_expectations.domain_table_count={exp['domain_table_count']} "
                f"but baseline computes {domain}"
            )
        for index, row in enumerate(manifest.get("rows") or []):
            table = row.get("table")
            if table not in columns:
                errors.append(f"seed_manifest.rows[{index}] unknown table {table!r}")
                continue
            keys = set(row) - {"table", "timestamps"}
            unknown = sorted(keys - columns[table])
            if unknown:
                errors.append(f"seed_manifest.rows[{index}] {table}: unknown columns {unknown}")
        # Ensure every non-virtual baseline table has a row plan? Only core seed tables are listed;
        # this is a seed plan, not full DB dump. Just report counts.
        stats["seed_manifest_tables"] = len(manifest.get("rows") or [])
        stats["schema_tables"] = len(baseline["tables"])

    if "secrets" in loaded:
        sec = loaded["secrets"]
        prefix = (sec.get("fernet") or {}).get("prefix") or "enc::"
        for name, value in ((sec.get("fernet") or {}).get("ciphertexts") or {}).items():
            if not isinstance(value, str) or not value.startswith(prefix):
                errors.append(f"secrets_fixtures ciphertext {name} lacks prefix {prefix!r}")
        for item in sec.get("argon2id") or []:
            if not str(item.get("password_hash", "")).startswith("$argon2id$"):
                errors.append(f"secrets_fixtures argon2 hash invalid for {item.get('username')!r}")
        if len(str(sec.get("master_key", ""))) < 16:
            errors.append("secrets_fixtures master_key is too short for fixture determinism")

    if "removed" in loaded:
        rem = loaded["removed"]
        ids = [item.get("id") for item in rem.get("pending_reconciliation") or []]
        dupes = sorted({i for i in ids if ids.count(i) > 1})
        if dupes:
            errors.append(f"removed_features pending_reconciliation duplicate ids: {dupes}")
        for section, field in (("env", "name"), ("settings", "key")):
            seen = set()
            for item in rem.get(section) or []:
                value = item.get(field)
                if value in seen:
                    errors.append(f"removed_features.{section} duplicate {value!r}")
                seen.add(value)
        stats["pending_ambiguities"] = len(ids or [])

    if "fake_upstream" in loaded:
        routes = loaded["fake_upstream"].get("routes") or []
        seen = set()
        for index, route in enumerate(routes):
            method = str(route.get("method", "GET")).upper()
            path = route.get("path")
            if not path or not str(path).startswith("/"):
                errors.append(f"fake_upstream routes[{index}] invalid path {path!r}")
            if method not in {"GET", "POST", "PUT", "PATCH", "DELETE", "HEAD"}:
                errors.append(f"fake_upstream routes[{index}] invalid method {method!r}")
            for field in ("json", "body", "body_base64"):
                if field in route:
                    break
            else:
                errors.append(f"fake_upstream routes[{index}] missing response body/json")
            key = (route.get("service"), method, path, json.dumps(route.get("when") or {}, sort_keys=True))
            if key in seen:
                warnings.append(f"fake_upstream duplicate exact route {key}")
            seen.add(key)
        stats["fake_routes"] = len(routes)

    spec_paths: list[str] = []
    if "spec_path" in paths and paths["spec_path"].is_file():
        try:
            spec = json.loads(paths["spec_path"].read_text(encoding="utf-8"))
            spec_paths = sorted((spec.get("paths") or {}).keys())
        except (OSError, json.JSONDecodeError):
            pass

    if "requests" in loaded:
        reqs = loaded["requests"].get("requests") or []
        ids = set()
        removed_templates: list[re.Pattern] = []
        if "removed" in loaded:
            raw_removed = list((loaded["removed"].get("api") or {}).get("routes") or [])
            raw_removed += list((loaded["removed"].get("plugins") or {}).get("strict_removed_routes") or [])
            for r in raw_removed:
                if r.get("path"):
                    removed_templates.append((str(r.get("method", "GET")).upper(), spec_path_regex(str(r["path"]))))
        jf_templates: list[tuple[str, re.Pattern]] = []
        if "jellyfin" in loaded:
            prefixes = (loaded["jellyfin"].get("mount") or {}).get("prefixes") or [""]
            for route in loaded["jellyfin"].get("routes") or []:
                for prefix in prefixes:
                    template = str(route.get("path", ""))
                    jf_templates.append((
                        str(route.get("method", "GET")).upper(),
                        spec_path_regex(str(prefix) + template),
                    ))
        profiles = loaded["requests"].get("profiles") or {}
        for index, req in enumerate(reqs):
            ident = req.get("id")
            if not ident or ident in ids:
                errors.append(f"smoke_requests[{index}] missing/duplicate id {ident!r}")
            ids.add(ident)
            if req.get("auth", "none") not in {"none", "admin", "member", "jellyfin"}:
                errors.append(f"smoke_requests {ident}: invalid auth {req.get('auth')!r}")
            for profile in req.get("profiles") or []:
                if profile not in profiles:
                    errors.append(f"smoke_requests {ident}: unknown profile {profile!r}")
            path = str(req.get("path", ""))
            if not path.startswith("/"):
                errors.append(f"smoke_requests {ident}: invalid path {path!r}")
            concrete = path.split("?", 1)[0]
            method = str(req.get("method", "GET")).upper()
            expect_status = req.get("expect_status")
            is_jellyfin = any(m == method and rx.match(concrete) for m, rx in jf_templates)
            if spec_paths and not is_jellyfin:
                exists = path_matches_spec(path, spec_paths)
                if expect_status == 404:
                    if not any(m == method and rx.match(concrete) for m, rx in removed_templates):
                        errors.append(
                            f"smoke_requests {ident}: expects 404 but {method} {path} is not in removed_features strict routes"
                        )
                    if exists:
                        errors.append(
                            f"smoke_requests {ident}: expects 404 but spec still contains {method} {path}"
                        )
                elif not exists:
                    errors.append(f"smoke_requests {ident}: path not found in spec: {method} {path}")
            if is_jellyfin and expect_status == 404:
                errors.append(f"smoke_requests {ident}: Jellyfin route should not expect 404")
        stats["smoke_requests"] = len(reqs)

    if "normalize" in loaded:
        norm = loaded["normalize"]
        for item in norm.get("regex_replacements") or []:
            try:
                re.compile(item.get("pattern", ""))
            except re.error as exc:
                errors.append(f"normalize_rules invalid regex {item.get('pattern')!r}: {exc}")

    if "thresholds" in loaded:
        thresholds = loaded["thresholds"]
        seen = set()
        for test in thresholds.get("latency_tests") or []:
            ident = test.get("id")
            if not ident or ident in seen:
                errors.append(f"perf thresholds missing/duplicate test id {ident!r}")
            seen.add(ident)
            if test.get("p50_ms_max") is None or test.get("p95_ms_max") is None:
                errors.append(f"perf test {ident}: p50_ms_max and p95_ms_max are required")
            elif test["p50_ms_max"] > test["p95_ms_max"]:
                errors.append(f"perf test {ident}: p50_ms_max > p95_ms_max")
            path = str(test.get("path", ""))
            if spec_paths and not path_matches_spec(path, spec_paths):
                errors.append(f"perf test {ident}: path not found in spec: {path}")
        stats["perf_tests"] = len(thresholds.get("latency_tests") or [])

    if "inventory" in paths and paths["inventory"].is_file():
        try:
            inv = json.loads(paths["inventory"].read_text(encoding="utf-8"))
            files = inv.get("files")
            if not isinstance(files, list) or not files:
                errors.append("test_inventory.json missing non-empty files list")
            else:
                seen = set()
                for entry in files:
                    fid = entry.get("path")
                    if not fid or fid in seen:
                        errors.append(f"test_inventory.json duplicate/missing path {fid!r}")
                    seen.add(fid)
                    if entry.get("classification") not in {
                        "e2e-blackbox", "go-table-driven", "differential-oracle", "retire"
                    }:
                        errors.append(f"test_inventory {fid}: invalid classification {entry.get('classification')!r}")
                stats["test_inventory_files"] = len(files)
        except (OSError, json.JSONDecodeError) as exc:
            errors.append(f"test_inventory.json invalid: {exc}")

    return errors, warnings, stats


def build_report(
    spec_path: Path,
    *,
    removed_path: Path,
    auth_matrix_path: Path,
    jellyfin_matrix_path: Path,
    schema_path: Path,
    fixtures_dir: Path,
    differential_dir: Path,
    perf_path: Path,
    inventory_path: Path | None = None,
    source_dir: Path | None = None,
    baseline_path: Path | None = None,
    expected_version: str | None = None,
    expected_sha16: str | None = None,
) -> dict:
    errors: list[str] = []
    warnings: list[str] = []
    contract_report = {}
    auth_report = {}
    fixture_errors, fixture_warnings, fixture_stats = [], [], {}
    try:
        contract_report = contract_guard.build_report(
            spec_path, removed_path,
            source_dir=source_dir, baseline_path=baseline_path,
            expected_version=expected_version, expected_sha16=expected_sha16,
        )
        errors.extend(f"contract_guard: {e}" for e in contract_report.get("errors") or [])
        warnings.extend(f"contract_guard: {w}" for w in contract_report.get("warnings") or [])
    except (OSError, json.JSONDecodeError) as exc:
        errors.append(f"contract_guard failed to load input: {exc}")
    try:
        auth_report = route_auth_guard.build_report(
            spec_path, auth_matrix_path, jellyfin_matrix_path
        )
        errors.extend(f"route_auth_guard: {e}" for e in auth_report.get("errors") or [])
        warnings.extend(f"route_auth_guard: {w}" for w in auth_report.get("warnings") or [])
    except (OSError, json.JSONDecodeError) as exc:
        errors.append(f"route_auth_guard failed to load input: {exc}")

    fixture_paths = {
        "schema": schema_path,
        "seed": fixtures_dir / "seed_manifest.json",
        "secrets": fixtures_dir / "secrets_fixtures.json",
        "fake_upstream": fixtures_dir / "fake_upstream_fixtures.json",
        "auth": auth_matrix_path,
        "jellyfin": jellyfin_matrix_path,
        "removed": removed_path,
        "requests": differential_dir / "smoke_requests.json",
        "normalize": differential_dir / "normalize_rules.json",
        "thresholds": perf_path / "thresholds.json",
        "spec_path": spec_path,
    }
    if inventory_path is not None:
        fixture_paths["inventory"] = inventory_path
    fixture_errors, fixture_warnings, fixture_stats = check_fixture_sanity(fixture_paths)
    errors.extend(f"fixtures: {e}" for e in fixture_errors)
    warnings.extend(f"fixtures: {w}" for w in fixture_warnings)

    return {
        "ok": not errors,
        "spec": str(spec_path),
        "contract_guard": contract_report,
        "route_auth_guard": auth_report,
        "fixture_stats": fixture_stats,
        "errors": errors,
        "warnings": warnings,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--spec", type=Path, default=Path("server/contracts/openapi.json"))
    parser.add_argument(
        "--removed", type=Path, default=Path("server/acceptance/matrices/removed_features.json")
    )
    parser.add_argument(
        "--auth-matrix", type=Path, default=Path("server/acceptance/matrices/auth_matrix.json")
    )
    parser.add_argument(
        "--jellyfin-matrix",
        type=Path,
        default=Path("server/acceptance/matrices/jellyfin_matrix.json"),
    )
    parser.add_argument(
        "--schema", type=Path, default=Path("server/contracts/schema-baseline.sql")
    )
    parser.add_argument("--fixtures-dir", type=Path, default=HERE / "fixtures")
    parser.add_argument("--differential-dir", type=Path, default=HERE / "differential")
    parser.add_argument("--perf-dir", type=Path, default=HERE / "perf")
    parser.add_argument("--inventory", type=Path, default=HERE / "test_inventory.json")
    parser.add_argument("--source-dir", type=Path, default=None)
    parser.add_argument("--baseline", type=Path, default=None)
    parser.add_argument("--expected-version", default=None)
    parser.add_argument("--expect-canonical-sha16", default=None)
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    try:
        report = build_report(
            args.spec,
            removed_path=args.removed,
            auth_matrix_path=args.auth_matrix,
            jellyfin_matrix_path=args.jellyfin_matrix,
            schema_path=args.schema,
            fixtures_dir=args.fixtures_dir,
            differential_dir=args.differential_dir,
            perf_path=args.perf_dir,
            inventory_path=args.inventory if args.inventory.is_file() else None,
            source_dir=args.source_dir,
            baseline_path=args.baseline,
            expected_version=args.expected_version,
            expected_sha16=args.expect_canonical_sha16,
        )
    except Exception as exc:  # pragma: no cover - orchestrator boundary
        print(f"run_m0_static: fatal: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        cg = report.get("contract_guard") or {}
        ag = report.get("route_auth_guard") or {}
        st = cg.get("stats") or {}
        print(
            f"run_m0_static: {'PASS' if report['ok'] else 'FAIL'} "
            f"spec_paths={st.get('paths', '?')} ops={st.get('operations', '?')} "
            f"sha16={st.get('canonical_sha16', '?')} "
            f"auth_spec_ops={(ag.get('auth') or {}).get('spec_operations', '?')} "
            f"fixture_stats={report.get('fixture_stats')}"
        )
        for warning in report["warnings"]:
            print(f"WARN: {warning}")
        for error in report["errors"]:
            print(f"ERROR: {error}")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
