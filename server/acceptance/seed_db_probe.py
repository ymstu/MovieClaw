#!/usr/bin/env python3
"""Seed database probe for the MovieClaw Go rewrite (stdlib only).

Opens the SQLite database read-only and verifies the M0 deterministic seed
plan from ``fixtures/seed_manifest.json`` and ``server/contracts/schema-baseline.sql``:

* integrity_check = ok, journal_mode = wal, foreign_key_check empty;
* alembic_version equals the frozen head;
* table/trigger/index sets match the schema baseline (FTS5 shadow tables and
  sqlite_* internal tables are tolerated);
* expected seed row counts and fixed settings/accounts/ciphertext prefixes;
* known plaintext secrets are absent from all scanned tables;
* optional schema replay sanity is documented in README (run against a copy).

Connection-scoped PRAGMAs (foreign_keys, busy_timeout, synchronous, cache_size)
cannot be proven through a read-only connection and are verified against the
running backend; the probe reports observed values only.
"""

from __future__ import annotations

import argparse
import json
import re
import sqlite3
import sys
import urllib.parse
from pathlib import Path

TABLE_RE = re.compile(
    r"(?im)^CREATE\s+(?:VIRTUAL\s+)?TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[\"`]?([A-Za-z0-9_]+)"
)
INDEX_RE = re.compile(
    r"(?im)^CREATE\s+(?:UNIQUE\s+)?INDEX\s+(?:IF\s+NOT\s+EXISTS\s+)?[\"`]?([A-Za-z0-9_]+)"
)
TRIGGER_RE = re.compile(
    r"(?im)^CREATE\s+TRIGGER\s+(?:IF\s+NOT\s+EXISTS\s+)?[\"`]?([A-Za-z0-9_]+)"
)
VIRTUAL_TABLE_RE = re.compile(
    r"(?im)^CREATE\s+VIRTUAL\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?[\"`]?([A-Za-z0-9_]+)"
)


def parse_schema_baseline(sql: str) -> dict:
    tables = set(TABLE_RE.findall(sql))
    indexes = set(INDEX_RE.findall(sql))
    triggers = set(TRIGGER_RE.findall(sql))
    virtual = set(VIRTUAL_TABLE_RE.findall(sql))
    return {
        "tables": tables,
        "indexes": indexes,
        "triggers": triggers,
        "virtual": virtual,
    }


def _open_ro(db_path: Path) -> sqlite3.Connection:
    uri = "file:" + urllib.parse.quote(str(db_path.resolve())) + "?mode=ro"
    conn = sqlite3.connect(uri, uri=True)
    conn.row_factory = sqlite3.Row
    return conn


def _json_loads_maybe(value):
    if not isinstance(value, str):
        return value
    try:
        return json.loads(value)
    except json.JSONDecodeError:
        return None


def scan_plaintext_substrings(
    conn: sqlite3.Connection,
    needles: list[str],
    skip_tables: set[str],
) -> tuple[list[str], int]:
    found: list[str] = []
    scanned_rows = 0
    if not needles:
        return found, scanned_rows
    table_names = [
        row[0]
        for row in conn.execute(
            "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'"
        )
    ]
    for table in sorted(table_names):
        if table in skip_tables or table.startswith("library_search_fts_"):
            continue
        quoted = '"' + table.replace('"', '""') + '"'
        try:
            cursor = conn.execute(f"SELECT * FROM {quoted}")
        except sqlite3.Error:
            continue
        for row in cursor:
            scanned_rows += 1
            for value in row:
                if value is None:
                    continue
                if isinstance(value, bytes):
                    text = value.decode("utf-8", errors="replace")
                else:
                    text = str(value)
                for needle in needles:
                    if needle and needle in text:
                        found.append(f"{table}: plaintext secret {needle!r} found")
    return sorted(set(found)), scanned_rows


def build_report(
    db_path: Path,
    manifest_path: Path,
    schema_baseline_path: Path,
    *,
    skip_secret_scan: bool = False,
) -> dict:
    errors: list[str] = []
    warnings: list[str] = []
    report: dict = {"db": str(db_path), "ok": False}
    manifest = json.loads(manifest_path.read_text(encoding="utf-8"))
    baseline = parse_schema_baseline(schema_baseline_path.read_text(encoding="utf-8"))
    if not db_path.is_file():
        return {"db": str(db_path), "ok": False, "errors": [f"database not found: {db_path}"], "warnings": []}

    try:
        conn = _open_ro(db_path)
    except sqlite3.Error as exc:
        return {"db": str(db_path), "ok": False, "errors": [f"cannot open database: {exc}"], "warnings": []}

    try:
        checks: dict = {}
        integrity = [row[0] for row in conn.execute("PRAGMA integrity_check")]
        checks["integrity_check"] = integrity
        if integrity != ["ok"]:
            errors.append(f"PRAGMA integrity_check failed: {integrity}")

        journal_mode = conn.execute("PRAGMA journal_mode").fetchone()[0]
        checks["journal_mode"] = journal_mode
        expected_pragma = (manifest.get("schema_expectations") or {}).get("pragma") or {}
        expected_journal = expected_pragma.get("journal_mode")
        if expected_journal and str(journal_mode).lower() != str(expected_journal).lower():
            errors.append(f"journal_mode={journal_mode!r}, expected {expected_journal!r}")

        fk_issues = [tuple(row) for row in conn.execute("PRAGMA foreign_key_check")]
        checks["foreign_key_check"] = [list(x) for x in fk_issues]
        if fk_issues:
            errors.append(f"PRAGMA foreign_key_check found {len(fk_issues)} violation(s)")

        observed_pragmas = {
            "busy_timeout": conn.execute("PRAGMA busy_timeout").fetchone()[0],
            "foreign_keys": conn.execute("PRAGMA foreign_keys").fetchone()[0],
            "synchronous": conn.execute("PRAGMA synchronous").fetchone()[0],
            "cache_size": conn.execute("PRAGMA cache_size").fetchone()[0],
        }
        checks["connection_scoped_pragmas_observed"] = observed_pragmas
        warnings.append(
            "connection-scoped PRAGMAs are not persisted by SQLite; values above reflect "
            "this Python probe connection, not the Go process. Verify engine PRAGMAs via "
            "runtime integration/static config review."
        )

        # Alembic head
        expected_head = (manifest.get("assertions") or {}).get("alembic_head") or (
            manifest.get("schema_expectations") or {}
        ).get("alembic_head")
        try:
            rows = conn.execute("SELECT version_num FROM alembic_version").fetchall()
            heads = [r[0] for r in rows]
        except sqlite3.Error as exc:
            heads = []
            errors.append(f"alembic_version unreadable: {exc}")
        checks["alembic_version"] = heads
        if expected_head and heads != [expected_head]:
            errors.append(f"alembic_version={heads}, expected [{expected_head!r}]")

        # Tables / triggers / indexes
        all_tables = {
            row[0]
            for row in conn.execute(
                "SELECT name FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'"
            )
        }
        virtual_names = set(baseline["virtual"])
        shadow = {
            name
            for name in all_tables
            if any(name.startswith(v + "_") for v in virtual_names)
        }
        actual_tables = all_tables - shadow
        checks["tables"] = {
            "actual_count": len(actual_tables),
            "baseline_count": len(baseline["tables"]),
            "shadow_tables_ignored": sorted(shadow),
        }
        missing_tables = sorted(baseline["tables"] - actual_tables)
        extra_tables = sorted(actual_tables - baseline["tables"])
        if missing_tables:
            errors.append(f"missing schema tables: {missing_tables}")
        if extra_tables:
            errors.append(f"unexpected tables not in baseline: {extra_tables}")

        schema_exp = manifest.get("schema_expectations") or {}
        domain_count = len(actual_tables) - len(
            {t for t in actual_tables if t == "alembic_version"} | set(schema_exp.get("search_tables") or [])
        )
        domain_count -= len(actual_tables & virtual_names)
        checks["domain_table_count"] = domain_count
        if schema_exp.get("domain_table_count") is not None and domain_count != schema_exp["domain_table_count"]:
            errors.append(
                f"domain table count {domain_count}, expected {schema_exp['domain_table_count']}"
            )

        actual_indexes = {
            row[0]
            for row in conn.execute(
                "SELECT name FROM sqlite_master WHERE type='index' AND name NOT LIKE 'sqlite_autoindex_%'"
            )
        }
        checks["indexes"] = {
            "actual_count": len(actual_indexes),
            "baseline_count": len(baseline["indexes"]),
        }
        missing_indexes = sorted(baseline["indexes"] - actual_indexes)
        extra_indexes = sorted(actual_indexes - baseline["indexes"])
        if missing_indexes:
            errors.append(f"missing baseline indexes: {missing_indexes[:20]}"
                          + (f" (+{len(missing_indexes) - 20})" if len(missing_indexes) > 20 else ""))
        if extra_indexes:
            errors.append(f"unexpected indexes not in baseline: {extra_indexes[:20]}"
                          + (f" (+{len(extra_indexes) - 20})" if len(extra_indexes) > 20 else ""))

        actual_triggers = {
            row[0] for row in conn.execute("SELECT name FROM sqlite_master WHERE type='trigger'")
        }
        checks["triggers"] = {
            "actual_count": len(actual_triggers),
            "baseline_count": len(baseline["triggers"]),
        }
        if baseline["triggers"] - actual_triggers:
            errors.append(f"missing baseline triggers: {sorted(baseline['triggers'] - actual_triggers)}")
        if actual_triggers - baseline["triggers"]:
            errors.append(f"unexpected triggers: {sorted(actual_triggers - baseline['triggers'])}")

        # Row counts
        assertions = manifest.get("assertions") or {}
        row_counts_actual: dict[str, int] = {}
        for table, expected_count in (assertions.get("row_counts") or {}).items():
            try:
                count = conn.execute(
                    'SELECT COUNT(*) FROM "' + table.replace('"', '""') + '"'
                ).fetchone()[0]
            except sqlite3.Error as exc:
                errors.append(f"cannot count {table}: {exc}")
                count = -1
            row_counts_actual[table] = count
            if count != expected_count:
                errors.append(f"row count {table}={count}, expected {expected_count}")
        checks["row_counts"] = row_counts_actual

        # Account hashes and ciphertext prefix checks
        argon_prefix = assertions.get("argon2_prefix") or "$argon2id$"
        admin = (manifest.get("accounts") or {}).get("admin") or {}
        try:
            row = conn.execute(
                "SELECT value_json FROM app_setting WHERE namespace='auth.admin'"
            ).fetchone()
            admin_json = _json_loads_maybe(row[0]) if row else None
        except sqlite3.Error:
            admin_json = None
        if not isinstance(admin_json, dict) or not str(admin_json.get("password_hash", "")).startswith(argon_prefix):
            errors.append("app_setting auth.admin password_hash is missing or not argon2id")
        elif admin.get("username") and admin_json.get("username") != admin.get("username"):
            errors.append(
                f"admin username {admin_json.get('username')!r} != manifest {admin.get('username')!r}"
            )

        try:
            member_row = conn.execute(
                "SELECT password_hash, username FROM member WHERE id=1"
            ).fetchone()
        except sqlite3.Error as exc:
            member_row = None
            errors.append(f"cannot read member row: {exc}")
        if member_row is None or not str(member_row[0]).startswith(argon_prefix):
            errors.append("member id=1 password_hash missing or not argon2id")

        server_id = assertions.get("jellyfin_server_id")
        if server_id:
            row = conn.execute(
                "SELECT value_json FROM app_setting WHERE namespace='jellyfin.compat'"
            ).fetchone()
            jf = _json_loads_maybe(row[0]) if row else None
            checks["jellyfin_server_id_ok"] = isinstance(jf, dict) and jf.get("server_id") == server_id
            if not checks["jellyfin_server_id_ok"]:
                errors.append(
                    f"jellyfin.compat server_id mismatch: got {jf.get('server_id') if isinstance(jf, dict) else None!r}, expected {server_id!r}"
                )

        cipher_prefix = assertions.get("ciphertext_prefix") or "enc::"
        cipher_values: list[str] = []
        for table, column in (("site_credential", "cookie"), ("llm_provider", "api_key")):
            try:
                for row in conn.execute(
                    f'SELECT "{column}" FROM "{table}" WHERE "{column}" IS NOT NULL'
                ):
                    if isinstance(row[0], str):
                        cipher_values.append(row[0])
            except sqlite3.Error:
                pass
        encrypted = [v for v in cipher_values if v.startswith(cipher_prefix)]
        checks["ciphertext_values"] = {
            "total": len(cipher_values),
            "with_prefix": len(encrypted),
            "legacy_plaintext_count": len(cipher_values) - len(encrypted),
        }
        if not encrypted:
            errors.append(f"no stored site/LLM secret starts with ciphertext prefix {cipher_prefix!r}")

        # Plaintext secret scan
        if skip_secret_scan:
            warnings.append("plaintext secret scan skipped by flag")
            checks["plaintext_scan"] = {"skipped": True, "needles": 0, "rows_scanned": 0}
        else:
            needles = list(assertions.get("plaintext_absent_in_db") or [])
            accounts = manifest.get("accounts") or {}
            for acct in accounts.values():
                if isinstance(acct, dict) and acct.get("password"):
                    needles.append(str(acct["password"]))
            needles.extend(["fixture-plugin-token-4d8e", "fixture-site-password-9b2c", "fixture-llm-api-key-7f3a"])
            needles = sorted(set(n for n in needles if n))
            skip_tables = set()
            found, scanned = scan_plaintext_substrings(conn, needles, skip_tables)
            checks["plaintext_scan"] = {"skipped": False, "needles": len(needles), "rows_scanned": scanned}
            errors.extend(found)

        report["checks"] = checks
        report["errors"] = errors
        report["warnings"] = warnings
        report["ok"] = not errors
        return report
    finally:
        conn.close()


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", type=Path, required=True, help="path to sqlite database file")
    parser.add_argument(
        "--manifest",
        type=Path,
        default=Path("server/acceptance/fixtures/seed_manifest.json"),
    )
    parser.add_argument(
        "--schema-baseline",
        type=Path,
        default=Path("server/contracts/schema-baseline.sql"),
    )
    parser.add_argument("--skip-secret-scan", action="store_true")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    try:
        report = build_report(
            args.db, args.manifest, args.schema_baseline,
            skip_secret_scan=args.skip_secret_scan,
        )
    except (OSError, json.JSONDecodeError) as exc:
        print(f"seed_db_probe: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        checks = report.get("checks") or {}
        print(
            f"seed_db_probe: {'PASS' if report['ok'] else 'FAIL'} db={report['db']} "
            f"tables={checks.get('tables', {}).get('actual_count', '?')} "
            f"alembic={checks.get('alembic_version', '?')}"
        )
        for warning in report.get("warnings", []):
            print(f"WARN: {warning}")
        for error in report.get("errors", []):
            print(f"ERROR: {error}")
    return 0 if report.get("ok") else 1


if __name__ == "__main__":
    raise SystemExit(main())
