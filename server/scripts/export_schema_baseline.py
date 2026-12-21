#!/usr/bin/env python3
"""Deterministic schema baseline exporter for the v0.54.0 Alembic head.

Read-only tool: runs the existing Alembic migrations into a throwaway SQLite
database, then dumps a stable, replayable SQL snapshot (82 domain tables plus the
search/FTS tables and the single ``alembic_version`` row for head ``c4e8a1d7f293``).

Usage:
    .venv/bin/python server/scripts/export_schema_baseline.py --check
    .venv/bin/python server/scripts/export_schema_baseline.py \
        -o server/contracts/schema-baseline.sql
"""

from __future__ import annotations

import argparse
import os
import re
import sqlite3
import subprocess
import sys
import tempfile
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[2]
BASELINE_PATH = REPO_ROOT / "server" / "contracts" / "schema-baseline.sql"
EXPECTED_HEAD = "c4e8a1d7f293"
# FTS5 shadow tables are created automatically by the virtual table; replaying
# explicit CREATE TABLE statements for them would fail.
FTS_SHADOW_PREFIX = "library_search_fts_"


def _migrate(target: Path) -> None:
    env = dict(os.environ)
    env["DATABASE_URL"] = f"sqlite+aiosqlite:///{target}"
    # Deterministic FK/DDL emission: SQLAlchemy iterates sets whose order depends
    # on Python hash randomization, so pin the seed for reproducible baselines.
    env["PYTHONHASHSEED"] = "0"
    env["TZ"] = "UTC"
    result = subprocess.run(
        [sys.executable, "-m", "alembic", "upgrade", "head"],
        cwd=REPO_ROOT,
        env=env,
        capture_output=True,
        text=True,
    )
    if result.returncode != 0:
        sys.stderr.write(result.stdout)
        sys.stderr.write(result.stderr)
        raise SystemExit("alembic upgrade head failed")


_CONSTRAINT_RE = re.compile(
    r"^(?:CONSTRAINT\s|PRIMARY\s+KEY\b|FOREIGN\s+KEY\b|UNIQUE\s*\(|UNIQUE\s+|CHECK\s*\(|CHECK\s)"
)


def _split_top_level(text: str) -> list[str]:
    """Split a CREATE TABLE body on commas at parenthesis depth 0."""
    parts: list[str] = []
    depth = 0
    quote: str | None = None
    start = 0
    i = 0
    while i < len(text):
        ch = text[i]
        if quote is not None:
            if ch == quote:
                if i + 1 < len(text) and text[i + 1] == quote:
                    i += 2
                    continue
                quote = None
            i += 1
            continue
        if ch in ("'", '"', "`"):
            quote = ch
        elif ch == "(":
            depth += 1
        elif ch == ")":
            depth -= 1
        elif ch == "," and depth == 0:
            parts.append(text[start:i])
            start = i + 1
        i += 1
    parts.append(text[start:])
    return parts


def _canonical_create_table(sql: str) -> str:
    """Sort table-level constraints so SQLAlchemy set iteration order cannot leak.

    Column definitions keep their declared order; PRIMARY KEY / UNIQUE / CHECK /
    CONSTRAINT / FOREIGN KEY clauses are sorted by their canonical text.
    """
    open_idx = sql.find("(")
    close_idx = sql.rfind(")")
    if open_idx < 0 or close_idx <= open_idx:
        return sql
    prefix = sql[:open_idx]
    clauses = [c.strip() for c in _split_top_level(sql[open_idx + 1 : close_idx])]
    clauses = [c for c in clauses if c]
    columns: list[str] = []
    constraints: list[str] = []
    for clause in clauses:
        upper = clause.upper()
        if _CONSTRAINT_RE.match(upper):
            constraints.append(clause)
        else:
            columns.append(clause)
    constraints.sort()
    body = ",\n\t".join(columns + constraints)
    return prefix + "(\n\t" + body + "\n)"


def _quote(value: str) -> str:
    return "'" + value.replace("'", "''") + "'"


def build_snapshot() -> tuple[str, int, str]:
    with tempfile.TemporaryDirectory(prefix="movieclaw-schema-") as tmp:
        db_path = Path(tmp) / "baseline.db"
        _migrate(db_path)
        conn = sqlite3.connect(db_path)
        try:
            rows = conn.execute(
                "SELECT type, name, tbl_name, sql FROM sqlite_master "
                "WHERE sql IS NOT NULL ORDER BY type, name"
            ).fetchall()
            versions = [r[0] for r in conn.execute("SELECT version_num FROM alembic_version")]
        finally:
            conn.close()

    if versions != [EXPECTED_HEAD]:
        raise SystemExit(f"unexpected alembic head: {versions!r}")

    tables = [
        (name, sql)
        for typ, name, _tbl, sql in rows
        if typ == "table"
        and not name.startswith(FTS_SHADOW_PREFIX)
        and not name.startswith("sqlite_")
    ]
    indexes = [(name, sql) for typ, name, _tbl, sql in rows if typ == "index"]
    triggers = [(name, sql) for typ, name, _tbl, sql in rows if typ == "trigger"]
    views = [(name, sql) for typ, name, _tbl, sql in rows if typ == "view"]

    domain_tables = sorted(
        name
        for name, _sql in tables
        if name != "alembic_version" and not name.startswith("library_search_")
    )

    lines: list[str] = [
        "-- MovieClaw v0.54.0 SQLite schema baseline",
        f"-- Alembic head: {EXPECTED_HEAD}",
        f"-- Domain tables: {len(domain_tables)}; total explicit tables: {len(tables)}",
        "-- Generated by server/scripts/export_schema_baseline.py (do not edit by hand)",
        "PRAGMA foreign_keys=OFF;",
        "BEGIN IMMEDIATE;",
    ]
    for _name, sql in tables:
        body = sql.rstrip(";")
        if body.startswith("CREATE TABLE "):
            body = _canonical_create_table(body)
        lines.append(body + ";")
    for _name, sql in indexes:
        lines.append(sql.rstrip(";") + ";")
    for _name, sql in triggers:
        lines.append(sql.rstrip(";") + ";")
    for _name, sql in views:
        lines.append(sql.rstrip(";") + ";")
    lines.append(f"INSERT INTO alembic_version (version_num) VALUES ({_quote(EXPECTED_HEAD)});")
    lines.append("COMMIT;")
    return "\n".join(lines) + "\n", len(domain_tables), EXPECTED_HEAD


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("-o", "--output", type=Path, default=BASELINE_PATH)
    parser.add_argument(
        "--check",
        action="store_true",
        help="verify the committed baseline matches a fresh export",
    )
    args = parser.parse_args(argv)

    text, domain_count, head = build_snapshot()
    if args.check:
        if not args.output.exists():
            print(f"missing baseline: {args.output}", file=sys.stderr)
            return 1
        if args.output.read_text(encoding="utf-8") != text:
            print(
                f"baseline drift: {args.output} differs from fresh export",
                file=sys.stderr,
            )
            return 1
        print(f"ok: {args.output} matches Alembic head {head} ({domain_count} domain tables)")
        return 0

    args.output.parent.mkdir(parents=True, exist_ok=True)
    args.output.write_text(text, encoding="utf-8")
    print(f"wrote {args.output} (alembic_head={head}, domain_tables={domain_count})")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
