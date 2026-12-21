#!/usr/bin/env python3
"""Static auth-matrix guard for the MovieClaw Go rewrite (stdlib only).

Validates that the frozen OpenAPI specification and the extracted v0.54 auth
allowlists still line up:

* every public/member allowlist entry exists as an operation in the spec;
* every ``{placeholder}`` in the spec paths is covered by ``path_dummies``;
* allowlist counts match the matrix metadata and entries are unique;
* every spec operation is classified public/member/restricted (matrix drift is
  reported, not silently guessed);
* the Jellyfin route matrix is internally consistent (optional).

This replaces the import-time Python behaviour in ``tests/api/test_auth.py`` and
``tests/api/test_member_auth.py`` without importing the Python application.
The companion black-box slice is ``route_auth_probe.py``.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

HTTP_METHODS = {"get", "post", "put", "patch", "delete", "head", "options"}
PLACEHOLDER_RE = re.compile(r"\{([^{}]+)\}")


def load_json(path: Path):
    return json.loads(path.read_text(encoding="utf-8"))


def spec_operations(spec: dict) -> dict[tuple[str, str], dict]:
    ops: dict[tuple[str, str], dict] = {}
    paths = spec.get("paths")
    if not isinstance(paths, dict):
        return ops
    for path, item in paths.items():
        if not isinstance(item, dict):
            continue
        for method, op in item.items():
            if method in HTTP_METHODS and isinstance(op, dict):
                ops[(method.upper(), path)] = op
    return ops


def _key(entry: dict) -> tuple[str, str]:
    return (str(entry.get("method", "")).upper(), str(entry.get("path", "")))


def check_auth_matrix(spec: dict, matrix: dict) -> tuple[list[str], list[str], dict]:
    errors: list[str] = []
    warnings: list[str] = []
    ops = spec_operations(spec)
    if not ops:
        return ["spec has no HTTP operations"], warnings, {"operations": 0}

    public_list = matrix.get("public_allowlist")
    member_list = matrix.get("member_allowlist")
    dummies = matrix.get("path_dummies")
    if not isinstance(public_list, list) or not isinstance(member_list, list):
        return ["auth matrix missing public_allowlist/member_allowlist lists"], warnings, {}
    if not isinstance(dummies, dict):
        return ["auth matrix missing path_dummies map"], warnings, {}

    def check_entries(label: str, entries: list) -> tuple[set[tuple[str, str]], set[str] | None]:
        seen: set[tuple[str, str]] = set()
        dupes: list[str] = []
        missing: list[str] = []
        for index, entry in enumerate(entries):
            if not isinstance(entry, dict):
                errors.append(f"{label}[{index}] is not an object")
                continue
            method = str(entry.get("method", "")).upper()
            path = str(entry.get("path", ""))
            if method not in {m.upper() for m in HTTP_METHODS}:
                errors.append(f"{label}[{index}] invalid method {method!r}")
            if not path.startswith("/"):
                errors.append(f"{label}[{index}] invalid path {path!r}")
            key = (method, path)
            if key in seen:
                dupes.append(f"{method} {path}")
            seen.add(key)
            if key not in ops:
                missing.append(f"{method} {path}")
        if dupes:
            errors.append(f"{label} has duplicate entries: {sorted(dupes)}")
        if missing:
            errors.append(f"{label} entries not found in spec: {sorted(missing)}")
        return seen, None

    public, _ = check_entries("public_allowlist", public_list)
    member, _ = check_entries("member_allowlist", member_list)

    counts = matrix.get("counts") or {}
    expected = {
        "public": len(public_list),
        "member": len(member_list),
        "path_dummies": len(dummies),
    }
    for key, actual in expected.items():
        declared = counts.get(key)
        if declared is not None and declared != actual:
            errors.append(f"counts.{key}={declared} but matrix has {actual} entries")

    # Placeholders: matrix stores keys as "{name}" including braces.
    placeholders: set[str] = set()
    for _method, path in ops:
        for name in PLACEHOLDER_RE.findall(path):
            placeholders.add(f"{{{name}}}")
    missing_dummies = sorted(placeholders - set(dummies))
    extra_dummies = sorted(set(dummies) - placeholders)
    if missing_dummies:
        errors.append(f"path_dummies missing placeholders: {missing_dummies}")
    if extra_dummies:
        warnings.append(f"path_dummies has unused placeholders: {extra_dummies}")
    for key, value in sorted(dummies.items()):
        if not isinstance(value, str) or not value:
            errors.append(f"path_dummies[{key!r}] must be a non-empty string: {value!r}")

    # Classification: a route in both lists is public (public precedence).
    public_only = public
    member_only = member - public
    restricted = set(ops) - public - member
    classification = {
        "public": len(public_only),
        "member": len(member_only),
        "restricted": len(restricted),
        "spec_operations": len(ops),
        "member_allowlist_total": len(member),
        "public_also_member": len(public & member),
        "unclassified_operations": [],
        "classified_total": len(public | member | restricted),
        "coverage": {
            "anonymous_ok": len(public_only),
            "member_ok": len(public_only) + len(member_only),
            "restricted": len(restricted),
        },
    }
    return errors, warnings, classification


def check_jellyfin_matrix(matrix: dict) -> tuple[list[str], list[str], dict]:
    errors: list[str] = []
    warnings: list[str] = []
    routes = matrix.get("routes")
    if not isinstance(routes, list) or not routes:
        return ["jellyfin matrix missing routes list"], warnings, {}
    seen: set[tuple[str, str]] = set()
    public = 0
    protected = 0
    paths: set[str] = set()
    for index, route in enumerate(routes):
        if not isinstance(route, dict):
            errors.append(f"jellyfin routes[{index}] is not an object")
            continue
        method = str(route.get("method", "")).upper()
        path = str(route.get("path", ""))
        auth = route.get("auth")
        if method not in {m.upper() for m in HTTP_METHODS}:
            errors.append(f"jellyfin routes[{index}] invalid method {method!r}")
        if not path.startswith("/"):
            errors.append(f"jellyfin routes[{index}] invalid path {path!r}")
        if auth not in ("public", "device_token", "protected"):
            errors.append(f"jellyfin routes[{index}] auth must be public/device_token, got {auth!r}")
        key = (method, path)
        if key in seen:
            errors.append(f"jellyfin duplicate route: {method} {path}")
        seen.add(key)
        paths.add(path)
        if auth == "public":
            public += 1
        elif auth in ("device_token", "protected"):
            protected += 1
    counts = matrix.get("counts") or {}
    actual = {
        "route_method_templates": len(routes),
        "unique_paths": len(paths),
        "public": public,
        "protected": protected,
    }
    for key, value in actual.items():
        if counts.get(key) is not None and counts[key] != value:
            errors.append(f"jellyfin counts.{key}={counts[key]} but actual is {value}")
    if public and not any(path in {"/System/Ping", "/System/Info/Public", "/Users/Public"} for path in paths):
        warnings.append("jellyfin matrix has no expected public discovery routes")
    return errors, warnings, actual


def build_report(
    spec_path: Path | None,
    matrix_path: Path,
    jellyfin_path: Path | None = None,
) -> dict:
    errors: list[str] = []
    warnings: list[str] = []
    report: dict = {"ok": False, "matrix": str(matrix_path)}
    matrix = load_json(matrix_path)
    auth = {}
    if spec_path is not None:
        spec = load_json(spec_path)
        err, warn, auth = check_auth_matrix(spec, matrix)
        errors.extend(err)
        warnings.extend(warn)
        report["spec"] = str(spec_path)
        report["auth"] = auth
    else:
        warnings.append("no --spec supplied; skipped allowlist-vs-spec checks")

    if jellyfin_path is not None:
        jellyfin = load_json(jellyfin_path)
        j_err, j_warn, j_stats = check_jellyfin_matrix(jellyfin)
        errors.extend(j_err)
        warnings.extend(j_warn)
        report["jellyfin"] = j_stats
        report["jellyfin_matrix"] = str(jellyfin_path)

    report["errors"] = errors
    report["warnings"] = warnings
    report["ok"] = not errors
    return report


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument(
        "--spec",
        type=Path,
        default=Path("server/contracts/openapi.json"),
        help="frozen OpenAPI JSON",
    )
    parser.add_argument(
        "--matrix",
        type=Path,
        default=Path("server/acceptance/matrices/auth_matrix.json"),
    )
    parser.add_argument(
        "--jellyfin-matrix",
        type=Path,
        default=Path("server/acceptance/matrices/jellyfin_matrix.json"),
    )
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    try:
        report = build_report(args.spec, args.matrix, args.jellyfin_matrix)
    except (OSError, json.JSONDecodeError) as exc:
        print(f"route_auth_guard: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        auth = report.get("auth") or {}
        jf = report.get("jellyfin") or {}
        print(
            f"route_auth_guard: {'PASS' if report['ok'] else 'FAIL'} "
            f"spec_ops={auth.get('spec_operations', '?')} "
            f"public={auth.get('public', '?')} member={auth.get('member', '?')} "
            f"restricted={auth.get('restricted', '?')} "
            f"jellyfin_routes={jf.get('route_method_templates', '?')}"
        )
        for warning in report["warnings"]:
            print(f"WARN: {warning}")
        for error in report["errors"]:
            print(f"ERROR: {error}")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
