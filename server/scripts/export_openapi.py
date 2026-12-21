#!/usr/bin/env python3
"""Deterministic OpenAPI contract exporter for the v0.54.0 Python baseline.

Read-only tool: imports the existing Python application (from ``src/``), builds the
same OpenAPI document as ``python -m movieclaw_api.export_openapi`` and writes it
with sorted keys and compact separators. The trailing newline is for POSIX files;
the spec hash is always computed on the canonical bytes *without* the newline.

Usage:
    .venv/bin/python server/scripts/export_openapi.py --check
    .venv/bin/python server/scripts/export_openapi.py -o server/contracts/openapi.json
"""

from __future__ import annotations

import argparse
import hashlib
import sys
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
CONTRACT_PATH = REPO_ROOT / "server" / "contracts" / "openapi.json"


def _load_reference_module():
    sys.path.insert(0, str(REPO_ROOT / "src"))
    from movieclaw_api import export_openapi  # type: ignore[import-not-found]

    return export_openapi


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("-o", "--output", type=Path, default=CONTRACT_PATH)
    parser.add_argument(
        "--check",
        action="store_true",
        help="verify the committed contract matches a fresh export",
    )
    args = parser.parse_args(argv)

    export_openapi = _load_reference_module()
    spec = export_openapi.build_spec()
    canonical = export_openapi.dump_spec(spec)
    digest = hashlib.sha256(canonical.encode("utf-8")).hexdigest()[:16]
    text = canonical + "\n"

    if args.check:
        if not args.output.exists():
            print(f"missing contract: {args.output}", file=sys.stderr)
            return 1
        if args.output.read_text(encoding="utf-8") != text:
            print(
                f"contract drift: {args.output} differs from fresh v0.54.0 export",
                file=sys.stderr,
            )
            return 1
        print(f"ok: {args.output} matches v0.54.0 export (spec_hash={digest})")
        return 0

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(text, encoding="utf-8")
    print(f"wrote {args.output} (spec_hash={digest})")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
