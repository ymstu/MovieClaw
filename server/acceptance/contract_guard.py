#!/usr/bin/env python3
"""Frozen OpenAPI contract guard for the MovieClaw Go rewrite (stdlib only).

Checks the mechanical rules from the Python baseline tests plus the M0
removed-feature delta:

* every operation has a non-empty summary and a unique, convention-compliant
  operationId (``^[a-z][a-z0-9]*(\\.[a-z0-9-]+)+$``);
* DELETE operations declare ``x-cli-dangerous`` as ``confirm`` or ``destructive``;
* ``x-cli-*`` vocabulary is valid and long-task/stream targets exist;
* legacy/deprecated compatibility routes from tests/api/test_openapi_contract.py
  are absent;
* removed NER/ASR/PP-OCR/plugin routes, operationIds, schema names, fields and
  query parameters listed in matrices/removed_features.json are absent;
* optional baseline delta mode reports only expected removals;
* optional ``--source-dir`` scans Go server source/config for forbidden tokens.

The dev M0 openapi.json exported before contract-delta is expected to fail the
removed-feature checks. That failure is the gate asking for the delta, not a
bug in this script.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import sys
from pathlib import Path

HTTP_METHODS = {"get", "post", "put", "patch", "delete", "head", "options"}
OPERATION_ID_PATTERN = re.compile(r"^[a-z][a-z0-9]*(\.[a-z0-9-]+)+$")
LEGACY_PATHS = {
    "/api/v1/discover/search",
    "/api/v1/discover/douban/collection/{collection_id}",
    "/api/v1/discover/douban/{douban_id}",
    "/api/v1/discover/{kind}/layout",
    "/api/v1/discover/{kind}/hero",
    "/api/v1/discover/{kind}/rows/{row_id}",
    "/api/v1/discover/{kind}/{tmdb_id}",
    "/api/v1/subscriptions/prepare",
    "/api/v1/subscriptions/dispatch-preview",
    "/api/v1/subscriptions/pipeline-health",
    "/api/v1/subscriptions/{subscription_id}/downloads",
    "/api/v1/subscriptions/{subscription_id}/search-now",
    "/api/v1/subscriptions/{subscription_id}/grab",
    "/api/v1/subscriptions/{subscription_id}/pause",
}


def load_json(path: Path):
    return json.loads(path.read_text(encoding="utf-8"))


def iter_operations(spec: dict):
    paths = spec.get("paths")
    if not isinstance(paths, dict):
        return
    for path in sorted(paths):
        item = paths[path]
        if not isinstance(item, dict):
            continue
        for method in sorted(item):
            if method in HTTP_METHODS and isinstance(item[method], dict):
                yield method.upper(), path, item[method]


def canonical_spec_hash(spec: dict) -> str:
    canonical = json.dumps(spec, ensure_ascii=False, sort_keys=True, separators=(",", ":"))
    return hashlib.sha256(canonical.encode("utf-8")).hexdigest()


def check_operations(spec: dict, expected_version: str | None = None) -> tuple[list[str], list[str], dict]:
    errors: list[str] = []
    warnings: list[str] = []
    paths = spec.get("paths")
    if not isinstance(paths, dict) or not paths:
        return ["spec.paths is missing or empty"], warnings, {"operations": 0, "paths": 0}

    info = spec.get("info") or {}
    if expected_version and info.get("version") != expected_version:
        errors.append(f"info.version={info.get('version')!r}, expected {expected_version!r}")

    operations = list(iter_operations(spec))
    if not operations:
        errors.append("no HTTP operations found in spec.paths")
    seen: dict[str, str] = {}
    all_ids = {op.get("operationId") for _m, _p, op in operations if op.get("operationId")}
    for method, path, op in operations:
        where = f"{method} {path}"
        summary = op.get("summary")
        if not isinstance(summary, str) or not summary.strip():
            errors.append(f"{where}: missing summary (CLI help source)")
        opid = op.get("operationId")
        if not isinstance(opid, str) or not OPERATION_ID_PATTERN.match(opid):
            errors.append(f"{where}: invalid operationId {opid!r}")
        elif opid in seen:
            errors.append(f"{where}: duplicate operationId {opid!r} (also {seen[opid]})")
        else:
            seen[opid] = where

        danger = op.get("x-cli-dangerous")
        if method == "DELETE" and danger not in ("confirm", "destructive"):
            errors.append(f"{where}: DELETE must declare x-cli-dangerous confirm/destructive")
        if danger is not None and danger not in ("confirm", "destructive"):
            errors.append(f"{where}: invalid x-cli-dangerous value {danger!r}")

        task = op.get("x-cli-long-task")
        if task is not None:
            if not isinstance(task, dict):
                errors.append(f"{where}: x-cli-long-task must be an object")
            else:
                progress_op = task.get("progress_op")
                if progress_op not in all_ids:
                    errors.append(f"{where}: x-cli-long-task.progress_op points to missing endpoint {progress_op!r}")
                if not (task.get("progress_field") or task.get("done_field")):
                    errors.append(f"{where}: x-cli-long-task missing progress_field/done_field")

        stream = op.get("x-cli-stream")
        if stream is not None:
            if not isinstance(stream, dict) or not stream.get("terminal_events"):
                errors.append(f"{where}: x-cli-stream missing terminal_events")

    legacy_present = sorted(LEGACY_PATHS & {p for _m, p, _op in operations})
    if legacy_present:
        errors.append(f"legacy compatibility paths reintroduced: {legacy_present}")
    legacy_ops = sorted(
        op.get("operationId", "")
        for _m, _p, op in operations
        if str(op.get("operationId", "")).startswith("legacy.") or op.get("deprecated")
    )
    if legacy_ops:
        errors.append(f"legacy/deprecated operationIds reintroduced: {legacy_ops}")

    # All path placeholders must be well formed and closed; catches accidental
    # truncation in hand-edited specs.
    for path in paths:
        if path.count("{") != path.count("}"):
            errors.append(f"path has unbalanced placeholders: {path}")

    stats = {
        "paths": len(paths),
        "operations": len(operations),
        "unique_operation_ids": len(seen),
        "version": info.get("version"),
        "canonical_sha256": canonical_spec_hash(spec),
        "canonical_sha16": canonical_spec_hash(spec)[:16],
    }
    return errors, warnings, stats


def check_removed_features(spec: dict, manifest: dict) -> tuple[list[str], list[str], dict]:
    errors: list[str] = []
    warnings: list[str] = []
    api = manifest.get("api") or {}
    paths = spec.get("paths") or {}
    ops = list(iter_operations(spec))
    op_ids = {op.get("operationId"): (m, p) for m, p, op in ops}

    for route in api.get("routes") or []:
        method = str(route.get("method", "")).upper()
        path = route.get("path")
        item = paths.get(path)
        if isinstance(item, dict) and method.lower() in item:
            errors.append(
                f"removed {route.get('feature', 'feature')} route still present: {method} {path} "
                f"({route.get('operationId', '?')})"
            )

    for opid in api.get("operation_ids") or []:
        if opid in op_ids:
            m, p = op_ids[opid]
            errors.append(f"removed operationId still present: {opid} at {m} {p}")

    schemas = (spec.get("components") or {}).get("schemas") or {}
    for name in api.get("schema_names") or []:
        if name in schemas:
            errors.append(f"removed schema still present: {name}")

    for item in api.get("schema_fields") or []:
        schema_name = item.get("schema")
        field = item.get("field")
        schema = schemas.get(schema_name)
        if not isinstance(schema, dict):
            continue
        props = schema.get("properties") or {}
        required = schema.get("required") or []
        if field in props or field in required:
            errors.append(
                f"removed {item.get('feature', 'feature')} schema field still present: "
                f"{schema_name}.{field}"
            )

    for item in api.get("query_parameters") or []:
        path = item.get("path")
        method = str(item.get("method", "")).upper().lower()
        item_obj = paths.get(path)
        if not isinstance(item_obj, dict) or method not in item_obj:
            continue
        op = item_obj[method]
        params = list(op.get("parameters") or []) + list(item_obj.get("parameters") or [])
        for param in params:
            if (
                isinstance(param, dict)
                and param.get("name") == item.get("name")
                and param.get("in", item.get("in", "query")) == item.get("in", "query")
            ):
                errors.append(
                    f"removed {item.get('feature', 'feature')} parameter still present: "
                    f"{item.get('name')} on {item.get('method')} {path}"
                )
                break

    # Plugin strict-removed candidates live under manifest.plugins.
    plugins = manifest.get("plugins") or {}
    for route in plugins.get("strict_removed_routes") or []:
        method = str(route.get("method", "")).upper()
        path = route.get("path")
        item = paths.get(path)
        if isinstance(item, dict) and method.lower() in item:
            errors.append(
                f"removed plugin route still present: {method} {path} "
                f"({route.get('operationId', '?')})"
            )
        opid = route.get("operationId")
        if opid in op_ids:
            m, p = op_ids[opid]
            errors.append(f"removed plugin operationId still present: {opid} at {m} {p}")

    stats = {
        "checked_routes": len(api.get("routes") or []) + len(plugins.get("strict_removed_routes") or []),
        "checked_operation_ids": len(api.get("operation_ids") or []),
        "checked_schema_names": len(api.get("schema_names") or []),
        "checked_schema_fields": len(api.get("schema_fields") or []),
        "checked_query_parameters": len(api.get("query_parameters") or []),
        "pending_ambiguities": len(manifest.get("pending_reconciliation") or []),
    }
    return errors, warnings, stats


def check_removed_source(source_dir: Path, manifest: dict) -> tuple[list[str], dict]:
    """Coarse scan for forbidden route/env tokens in Go server source/config."""
    scan = manifest.get("source_scan") or {}
    extensions = set(scan.get("extensions") or [])
    forbidden = [t for t in (scan.get("forbidden_tokens") or []) if t]
    excludes = [e.strip("/") for e in (scan.get("exclude_paths") or [])]
    errors: list[str] = []
    scanned = 0
    if not source_dir.is_dir():
        return [f"source dir does not exist: {source_dir}"], {"scanned_files": 0}
    for path in sorted(source_dir.rglob("*")):
        if not path.is_file() or path.suffix not in extensions:
            continue
        try:
            rel = path.relative_to(source_dir).as_posix()
        except ValueError:
            rel = path.as_posix()
        if any(
            rel == ex or rel.startswith(ex + "/") or f"/{ex}/" in f"/{rel}/"
            for ex in excludes
        ):
            continue
        try:
            text = path.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        scanned += 1
        for token in forbidden:
            if token in text:
                # report first line for quick fixing
                line_no = next((i for i, line in enumerate(text.splitlines(), 1) if token in line), 1)
                errors.append(f"{rel}:{line_no}: forbidden removed-feature token {token!r}")
    return errors, {"scanned_files": scanned, "forbidden_tokens": len(forbidden)}


def diff_specs(baseline: dict, candidate: dict, manifest: dict) -> tuple[list[str], dict]:
    """Compare two specs; only removals explicitly allowed by manifest are expected."""
    errors: list[str] = []
    base_ops = {(m, p): op for m, p, op in iter_operations(baseline)}
    cand_ops = {(m, p): op for m, p, op in iter_operations(candidate)}
    api = manifest.get("api") or {}
    plugins = manifest.get("plugins") or {}
    allowed_routes = {(str(r["method"]).upper(), r["path"]) for r in (api.get("routes") or [])}
    allowed_routes |= {(str(r["method"]).upper(), r["path"]) for r in (plugins.get("strict_removed_routes") or [])}
    allowed_opids = set(api.get("operation_ids") or [])
    allowed_opids |= {r.get("operationId") for r in (plugins.get("strict_removed_routes") or []) if r.get("operationId")}
    allowed_schema_names = set(api.get("schema_names") or [])
    allowed_fields = {(x["schema"], x["field"]) for x in (api.get("schema_fields") or [])}

    changes = {"removed_operations": [], "added_operations": [], "changed_operations": [],
               "removed_schemas": [], "added_schemas": [], "changed_schemas": []}
    for key in sorted(base_ops.keys() - cand_ops.keys()):
        m, p = key
        opid = base_ops[key].get("operationId")
        changes["removed_operations"].append({"method": m, "path": p, "operationId": opid})
        if key not in allowed_routes and opid not in allowed_opids:
            errors.append(f"unexpected operation removed: {m} {p} ({opid})")
    for key in sorted(cand_ops.keys() - base_ops.keys()):
        m, p = key
        changes["added_operations"].append({"method": m, "path": p, "operationId": cand_ops[key].get("operationId")})
        errors.append(f"unexpected operation added: {m} {p} ({cand_ops[key].get('operationId')})")
    for key in sorted(base_ops.keys() & cand_ops.keys()):
        a, b = base_ops[key], cand_ops[key]
        for field in ("operationId", "summary", "x-cli-dangerous", "x-cli-long-task", "x-cli-stream"):
            if a.get(field) != b.get(field):
                changes["changed_operations"].append({
                    "method": key[0], "path": key[1], "field": field,
                    "before": a.get(field), "after": b.get(field),
                })
                errors.append(f"unexpected operation metadata change: {key[0]} {key[1]} {field}: {a.get(field)!r} -> {b.get(field)!r}")

    base_schemas = (baseline.get("components") or {}).get("schemas") or {}
    cand_schemas = (candidate.get("components") or {}).get("schemas") or {}
    for name in sorted(base_schemas.keys() - cand_schemas.keys()):
        changes["removed_schemas"].append(name)
        if name not in allowed_schema_names:
            errors.append(f"unexpected schema removed: {name}")
    for name in sorted(cand_schemas.keys() - base_schemas.keys()):
        changes["added_schemas"].append(name)
        errors.append(f"unexpected schema added: {name}")
    for name in sorted(base_schemas.keys() & cand_schemas.keys()):
        if base_schemas[name] == cand_schemas[name]:
            continue
        a_props = (base_schemas[name].get("properties") or {})
        b_props = (cand_schemas[name].get("properties") or {})
        removed_fields = sorted(a_props.keys() - b_props.keys())
        added_fields = sorted(b_props.keys() - a_props.keys())
        unexpected_fields = [f for f in removed_fields if (name, f) not in allowed_fields]
        unexpected_added = added_fields
        if unexpected_fields or unexpected_added or a_props.keys() & b_props.keys() and any(
            a_props[f] != b_props[f] for f in a_props.keys() & b_props.keys()
        ):
            changes["changed_schemas"].append({"schema": name, "removed_fields": removed_fields, "added_fields": added_fields})
            errors.append(f"unexpected schema change: {name} removed={removed_fields} added={added_fields}")
    return errors, changes


def build_report(
    spec_path: Path,
    removed_path: Path | None = None,
    *,
    source_dir: Path | None = None,
    baseline_path: Path | None = None,
    expected_version: str | None = None,
    expected_sha16: str | None = None,
) -> dict:
    errors: list[str] = []
    warnings: list[str] = []
    spec = load_json(spec_path)
    manifest = load_json(removed_path) if removed_path else {}
    op_errors, op_warnings, stats = check_operations(spec, expected_version)
    errors.extend(op_errors)
    warnings.extend(op_warnings)
    if expected_sha16 and not stats["canonical_sha256"].startswith(expected_sha16):
        errors.append(
            f"canonical spec hash {stats['canonical_sha16']} does not match expected {expected_sha16}"
        )
    removed_stats = {}
    if manifest:
        rem_errors, rem_warnings, removed_stats = check_removed_features(spec, manifest)
        errors.extend(rem_errors)
        warnings.extend(rem_warnings)
    source_stats = None
    if source_dir is not None and manifest:
        src_errors, source_stats = check_removed_source(source_dir, manifest)
        errors.extend(src_errors)
    delta = None
    if baseline_path is not None:
        baseline = load_json(baseline_path)
        delta_errors, delta = diff_specs(baseline, spec, manifest)
        errors.extend(delta_errors)
    return {
        "ok": not errors,
        "spec": str(spec_path),
        "stats": stats,
        "removed_features": removed_stats,
        "source_scan": source_stats,
        "delta": delta,
        "errors": errors,
        "warnings": warnings,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--spec",
        type=Path,
        default=Path("server/contracts/openapi.json"),
        help="frozen OpenAPI JSON (default: server/contracts/openapi.json)",
    )
    parser.add_argument(
        "--removed",
        type=Path,
        default=Path("server/acceptance/matrices/removed_features.json"),
        help="removed-feature manifest",
    )
    parser.add_argument("--source-dir", type=Path, default=None, help="optional Go server source dir to scan")
    parser.add_argument("--baseline", type=Path, default=None, help="optional baseline spec for delta check")
    parser.add_argument("--expected-version", default=None, help="expected info.version, e.g. 0.54.0")
    parser.add_argument("--expect-canonical-sha16", default=None, help="expected canonical spec sha256 prefix")
    parser.add_argument("--json", action="store_true", help="emit machine-readable report")
    args = parser.parse_args(argv)

    try:
        report = build_report(
            args.spec,
            args.removed,
            source_dir=args.source_dir,
            baseline_path=args.baseline,
            expected_version=args.expected_version,
            expected_sha16=args.expect_canonical_sha16,
        )
    except (OSError, json.JSONDecodeError) as exc:
        print(f"contract_guard: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        st = report["stats"]
        print(
            f"contract_guard: {'PASS' if report['ok'] else 'FAIL'} "
            f"paths={st.get('paths')} ops={st.get('operations')} "
            f"version={st.get('version')} sha16={st.get('canonical_sha16')}"
        )
        for warning in report["warnings"]:
            print(f"WARN: {warning}")
        for error in report["errors"]:
            print(f"ERROR: {error}")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
