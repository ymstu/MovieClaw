#!/usr/bin/env python3
"""Small read-only helper for inspecting the frozen OpenAPI spec.

The spec is large; this script prints only the operations or schema you ask for
instead of dumping the whole JSON document.

Usage:
    python3 server/scripts/oapi_inspect.py --tag subscriptions --tag push
    python3 server/scripts/oapi_inspect.py --path /api/v1/search --method GET
    python3 server/scripts/oapi_inspect.py --schema SubscriptionView
    python3 server/scripts/oapi_inspect.py --list-schemas --match subscription
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
CONTRACT_PATH = REPO_ROOT / "server" / "contracts" / "openapi.json"
METHODS = ("get", "post", "put", "patch", "delete")


def _load_spec(path: Path) -> dict:
    return json.loads(path.read_text(encoding="utf-8"))


def _operations(spec: dict) -> list[tuple[str, str, dict]]:
    ops: list[tuple[str, str, dict]] = []
    for path, item in spec.get("paths", {}).items():
        for method in METHODS:
            op = item.get(method)
            if isinstance(op, dict):
                ops.append((method.upper(), path, op))
    return ops


def _print_tags(spec: dict) -> int:
    counts: dict[str, int] = {}
    for _, _, op in _operations(spec):
        for tag in op.get("tags", []):
            counts[tag] = counts.get(tag, 0) + 1
    for tag, count in sorted(counts.items(), key=lambda kv: (-kv[1], kv[0])):
        print(f"{tag}\t{count}")
    print("operations\t" + str(sum(1 for _ in _operations(spec))))
    return 0


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--spec", type=Path, default=CONTRACT_PATH)
    parser.add_argument("--tag", action="append", default=[], help="operation tag (repeatable)")
    parser.add_argument("--path", help="path substring filter")
    parser.add_argument("--method", choices=[m.upper() for m in METHODS])
    parser.add_argument("--match", help="substring filter for path/operationId/schema name")
    parser.add_argument("--schema", help="print one component schema as JSON")
    parser.add_argument("--list-schemas", action="store_true", help="list component schema names")
    args = parser.parse_args(argv)

    spec = _load_spec(args.spec)
    if args.schema:
        schema = spec.get("components", {}).get("schemas", {}).get(args.schema)
        if schema is None:
            print(f"schema not found: {args.schema}")
            return 1
        print(json.dumps(schema, ensure_ascii=False, indent=2))
        return 0

    if args.list_schemas:
        names = sorted(spec.get("components", {}).get("schemas", {}))
        if args.match:
            needle = args.match.lower()
            names = [name for name in names if needle in name.lower()]
        for name in names:
            print(name)
        return 0

    selected: list[tuple[str, str, dict]] = []
    for method, path, op in _operations(spec):
        if args.method and method != args.method:
            continue
        if args.path and args.path not in path:
            continue
        tags = op.get("tags", [])
        if args.tag and not any(tag in tags for tag in args.tag):
            continue
        op_id = op.get("operationId", "")
        if args.match:
            needle = args.match.lower()
            if needle not in path.lower() and needle not in op_id.lower():
                continue
        selected.append((method, path, op))

    if not args.tag and not args.path and not args.method and not args.match:
        return _print_tags(spec)

    if not selected:
        print("no matching operations")
        return 1
    for method, path, op in selected:
        tags = ",".join(op.get("tags", []))
        print(f"{method}\t{path}\t{op.get('operationId', '')}\t{tags}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
