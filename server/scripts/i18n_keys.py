#!/usr/bin/env python3
"""List or search embedded i18n keys without dumping whole locale catalogs.

Usage:
    python3 server/scripts/i18n_keys.py --list-namespaces
    python3 server/scripts/i18n_keys.py --namespace subscription --match smart
    python3 server/scripts/i18n_keys.py --locale en --namespace errors --match extension
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
LOCALES_DIR = REPO_ROOT / "server" / "internal" / "i18n" / "locales"


def _flatten(value: object, prefix: str = "") -> list[tuple[str, str]]:
    if isinstance(value, dict):
        out: list[tuple[str, str]] = []
        for key, child in value.items():
            full = f"{prefix}.{key}" if prefix else str(key)
            out.extend(_flatten(child, full))
        return out
    if isinstance(value, str):
        return [(prefix, value.replace("\n", "\\n"))]
    return [(prefix, json.dumps(value, ensure_ascii=False))]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--locale", default="zh-Hans")
    parser.add_argument("--namespace", action="append", default=[], help="catalog name (repeatable)")
    parser.add_argument("--match", help="case-insensitive substring on key or value")
    parser.add_argument("--limit", type=int, default=200)
    parser.add_argument("--list-namespaces", action="store_true")
    args = parser.parse_args(argv)

    locale_dir = LOCALES_DIR / args.locale
    if not locale_dir.is_dir():
        print(f"locale not found: {args.locale}")
        return 1

    namespaces = sorted(p.stem for p in locale_dir.glob("*.json"))
    if args.list_namespaces:
        for name in namespaces:
            print(name)
        return 0

    if args.namespace:
        chosen = [n.strip() for item in args.namespace for n in item.split(",") if n.strip()]
        missing = [n for n in chosen if n not in namespaces]
        if missing:
            print("namespace not found: " + ", ".join(missing))
            return 1
    else:
        chosen = namespaces

    needle = args.match.lower() if args.match else ""
    shown = 0
    total = 0
    for namespace in chosen:
        data = json.loads((locale_dir / f"{namespace}.json").read_text(encoding="utf-8"))
        for key, value in _flatten(data):
            total += 1
            if needle and needle not in key.lower() and needle not in value.lower():
                continue
            if shown >= args.limit:
                continue
            print(f"{namespace}.{key} = {value}")
            shown += 1

    if shown == 0:
        print("no matching keys")
        return 1
    if total > shown:
        print(f"... shown {shown}; use --namespace/--match or --limit to narrow ({total} total keys scanned)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
