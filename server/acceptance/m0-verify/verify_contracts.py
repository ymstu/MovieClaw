#!/usr/bin/env python3
"""Independent M0 static contract verification for the MovieClaw Go rewrite.

Checks (stdlib only, no dev code import):
  * frozen openapi.json is canonical (sorted keys, compact separators, UTF-8,
    single trailing newline) and reports its spec hash;
  * contract-delta.md records the same spec hash (if present);
  * removed NER/ASR/PP-OCR/legacy-plugin surfaces are absent from the spec
    (routes, operationIds, schema names, fields, query params) and from the
    schema baseline;
  * contract guard rules (operationId convention, summary non-empty,
    DELETE x-cli-dangerous, legacy paths absent, x-cli-* references exist);
  * schema-baseline.sql replays into a temp SQLite DB and yields the expected
    domain table count (82), alembic head c4e8a1d7f293, FTS virtual table,
    triggers and indexes.

Usage:
  python3 verify_contracts.py --repo /path/to/MovieClaw [--json-out report.json]
Exit code 0 = all hard checks pass, 1 = failures.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import sqlite3
import sys
import tempfile
from pathlib import Path

HTTP_METHODS = {"get", "post", "put", "patch", "delete", "head", "options"}
OP_ID_RE = re.compile(r"^[a-z][a-z0-9]*(\.[a-z0-9-]+)+$")
PLACEHOLDER_RE = re.compile(r"\{([^{}]+)\}")

REMOVED_ROUTE_PREFIXES = (
    "/api/v1/app/update/model",
)
REMOVED_ROUTES = {
    ("POST", "/api/v1/app/update/model/check"),
    ("POST", "/api/v1/app/update/model/apply"),
}
REMOVED_OPERATION_IDS = {
    "app.update.model-check",
    "app.update.model-apply",
}
REMOVED_SCHEMAS = {
    "ModelUpdateCheckView",
    "ApiResponse_ModelUpdateCheckView_",
}
REMOVED_FIELDS = {
    ("UpdateStatusView", "model_tag"),
    ("PendingUpdateView", "model_tag"),
    ("GenStartPayload", "retranscribe"),
}
REMOVED_QUERY_PARAMS = {
    ("/api/v1/libraries/files/{file_id}/subtitles/generation-preview", "retranscribe"),
}
# Legacy plugin ecosystem candidates: must be explicitly resolved in contract-delta.
PLUGIN_REVIEW_ROUTES = {
    ("POST", "/api/v1/app/plugins/packages/{entry_id}/dependencies/retry"),
    ("POST", "/api/v1/app/plugins/packages"),
}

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

EXPECTED_HEAD = "c4e8a1d7f293"
EXPECTED_DOMAIN_TABLES = 82
EXPECTED_TRIGGERS = 8
EXPECTED_INDEXES = 222
NON_DOMAIN_TABLES = {
    "alembic_version",
    "library_search_dirty",
    "library_search_document",
    "library_search_name",
    "library_search_fts",
    "library_search_fts_data",
    "library_search_fts_idx",
    "library_search_fts_content",
    "library_search_fts_docsize",
    "library_search_fts_config",
    "sqlite_sequence",
}

FORBIDDEN_SCHEMA_NAME_RE = re.compile(
    r"(^|_)(ner|asr|ocr|ppocr|pp_ocr|vad|model_tag|retranscribe|sherpa|sensevoice)($|_)"
)


class Report:
    def __init__(self) -> None:
        self.failures: list[str] = []
        self.warnings: list[str] = []
        self.facts: dict = {}

    def fail(self, msg: str) -> None:
        self.failures.append(msg)

    def warn(self, msg: str) -> None:
        self.warnings.append(msg)


def canonical_bytes(spec: dict) -> bytes:
    return json.dumps(spec, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")


def spec_hash(spec: dict) -> str:
    return hashlib.sha256(canonical_bytes(spec)).hexdigest()[:16]


def iter_ops(spec: dict):
    paths = spec.get("paths")
    if not isinstance(paths, dict):
        return
    for path in sorted(paths):
        item = paths[path] or {}
        for method in sorted(item):
            if method in HTTP_METHODS and isinstance(item[method], dict):
                yield path, method, item[method]


def resolve_ref(spec: dict, ref: str) -> dict | None:
    if not ref.startswith("#/"):
        return None
    node = spec
    for part in ref[2:].split("/"):
        part = part.replace("~1", "/").replace("~0", "~")
        if not isinstance(node, dict) or part not in node:
            return None
        node = node[part]
    return node if isinstance(node, dict) else None


def check_spec(repo: Path, report: Report, spec_path: Path) -> None:
    if not spec_path.exists():
        report.fail(f"missing frozen spec: {spec_path}")
        return
    raw = spec_path.read_bytes()
    try:
        spec = json.loads(raw.decode("utf-8"))
    except Exception as exc:  # noqa: BLE001
        report.fail(f"openapi.json is not valid UTF-8 JSON: {exc}")
        return
    canon = canonical_bytes(spec)
    is_canonical = raw == canon + b"\n" or raw == canon
    if not is_canonical:
        report.fail("openapi.json is not canonical serialization (sorted keys, compact separators, UTF-8, trailing newline)")
    digest = hashlib.sha256(canon).hexdigest()
    short = digest[:16]
    report.facts["spec_hash"] = short
    report.facts["spec_sha256"] = digest
    report.facts["spec_canonical"] = is_canonical
    report.facts["spec_version"] = (spec.get("info") or {}).get("version")

    delta_path = repo / "docs" / "rewrite-go" / "contract-delta.md"
    delta_text = delta_path.read_text(encoding="utf-8", errors="replace") if delta_path.exists() else ""

    def documented(*needles: str) -> bool:
        return bool(delta_text) and all(n in delta_text for n in needles)

    ops = list(iter_ops(spec))
    report.facts["path_count"] = len(spec.get("paths", {}) or {})
    report.facts["operation_count"] = len(ops)
    if not ops:
        report.fail("openapi.json has no operations")
        return

    # operationId convention / uniqueness / summary
    seen_ids: dict[str, str] = {}
    for path, method, op in ops:
        op_id = op.get("operationId")
        if not isinstance(op_id, str) or not OP_ID_RE.match(op_id):
            report.fail(f"bad operationId {op_id!r} on {method.upper()} {path}")
        elif op_id in seen_ids:
            report.fail(f"duplicate operationId {op_id!r} on {method.upper()} {path} and {seen_ids[op_id]}")
        else:
            seen_ids[op_id] = f"{method.upper()} {path}"
        if not (isinstance(op.get("summary"), str) and op["summary"].strip()):
            report.fail(f"missing summary on {method.upper()} {path}")
        if method == "delete" and op.get("x-cli-dangerous") not in {"confirm", "destructive"}:
            report.fail(f"DELETE without x-cli-dangerous=confirm|destructive on {path}")
        if path in LEGACY_PATHS:
            report.fail(f"legacy route present: {method.upper()} {path}")

    # x-cli-* long-task/stream targets must reference existing operations
    for path, method, op in ops:
        for key in ("x-cli-long-task", "x-cli-stream", "x-cli-covered-by"):
            target = op.get(key)
            if isinstance(target, str) and "." in target and target not in seen_ids:
                report.fail(f"{key}={target!r} on {method.upper()} {path} does not match any operationId")

    # removed routes/operations
    op_pairs = {(m.upper(), p) for p, m, _ in ops}
    documented_removed_routes = []
    for prefix in REMOVED_ROUTE_PREFIXES:
        for p, m, op in ops:
            if p.startswith(prefix):
                op_id = op.get("operationId")
                if documented(m.upper(), p, op_id or ""):
                    documented_removed_routes.append(f"{m.upper()} {p}")
                else:
                    report.fail(f"removed route prefix present in frozen spec without contract-delta entry: {m.upper()} {p}")
    for op_id in sorted(REMOVED_OPERATION_IDS & set(seen_ids)):
        path = seen_ids[op_id].split(" ", 1)[1]
        method = seen_ids[op_id].split(" ", 1)[0]
        if documented(method, path, op_id):
            if f"{method} {path}" not in documented_removed_routes:
                documented_removed_routes.append(f"{method} {path}")
        else:
            report.fail(f"removed operationId present without contract-delta entry: {op_id}")
    report.facts["documented_removed_routes_in_frozen_spec"] = len(set(documented_removed_routes))
    if documented_removed_routes:
        report.warn(f"{len(set(documented_removed_routes))} removed routes remain in frozen v0.54 spec (documented in contract-delta; must be unregistered at runtime -> live 404 check)")

    # plugin legacy candidates (must be gone or documented)
    for pair in sorted(PLUGIN_REVIEW_ROUTES & op_pairs):
        report.warn(f"legacy-plugin candidate route still registered: {pair[0]} {pair[1]} (must be resolved in contract-delta.md)")

    # schemas
    schemas = (spec.get("components") or {}).get("schemas") or {}
    for name in sorted(REMOVED_SCHEMAS & set(schemas)):
        if documented(name):
            report.warn(f"removed schema {name} remains in frozen v0.54 spec (documented in contract-delta; not served as route)")
        else:
            report.fail(f"removed schema present without contract-delta entry: {name}")
    for schema_name, field in sorted(REMOVED_FIELDS):
        schema = schemas.get(schema_name)
        if isinstance(schema, dict):
            props = schema.get("properties") or {}
            if field in props:
                if documented(field):
                    report.warn(f"removed field {schema_name}.{field} remains in frozen v0.54 spec (documented in contract-delta; retained frozen schema fields)")
                else:
                    report.fail(f"removed field {schema_name}.{field} present without contract-delta entry")
            for comb in ("allOf", "oneOf", "anyOf"):
                for sub in schema.get(comb, []) or []:
                    if isinstance(sub, dict):
                        s = resolve_ref(spec, sub.get("$ref", "")) if sub.get("$ref") else sub
                        if isinstance(s, dict) and field in (s.get("properties") or {}):
                            report.fail(f"removed field {schema_name}.{field} present via {comb}")
            if schema.get("additionalProperties") is True and field in ("model_tag", "retranscribe"):
                report.warn(f"{schema_name} allows arbitrary properties; ensure {field} is rejected/omitted")
        else:
            report.warn(f"schema {schema_name} not found (already removed?)")

    # removed fields anywhere in components (catch refs/renames)
    found_removed_fields = []
    for name, schema in schemas.items():
        if not isinstance(schema, dict):
            continue
        props = schema.get("properties") or {}
        for field in ("model_tag", "retranscribe"):
            if field in props:
                found_removed_fields.append(f"{name}.{field}")
    if found_removed_fields:
        report.facts["removed_field_hits"] = sorted(set(found_removed_fields))

    # removed query params
    for path, method, op in ops:
        for param in op.get("parameters") or []:
            if isinstance(param, dict) and param.get("in") == "query":
                if (path, param.get("name")) in REMOVED_QUERY_PARAMS or param.get("name") == "retranscribe":
                    if documented(param.get("name") or "") or documented(path):
                        report.warn(f"removed query param {param.get('name')} on {method.upper()} {path} remains in frozen v0.54 spec (documented in contract-delta)")
                    else:
                        report.fail(f"removed query param {param.get('name')} on {method.upper()} {path} without contract-delta entry")

    # plugin wording in spec that implies old Python package ecosystem
    for needle in (".mcplugin", "pip install", "requirements.lock", "plugin dependencies"):
        text_hits = []
        for path, method, op in ops:
            blob = json.dumps(op, ensure_ascii=False)
            if needle.lower() in blob.lower():
                text_hits.append(f"{method.upper()} {path}")
        if text_hits:
            report.warn(f"spec text mentions legacy plugin marker {needle!r} on {len(text_hits)} operation(s): {text_hits[:5]}")

    # spec hash documented in contract-delta.md
    delta = repo / "docs" / "rewrite-go" / "contract-delta.md"
    if delta.exists():
        text = delta.read_text(encoding="utf-8", errors="replace")
        report.facts["contract_delta"] = str(delta.relative_to(repo))
        if short not in text and digest not in text:
            report.fail(f"contract-delta.md does not record frozen spec hash {short} (sha256 {digest})")
        for marker in (".mcplugin", "dependencies/retry", "model_tag", "retranscribe"):
            if marker not in text:
                report.warn(f"contract-delta.md does not mention {marker!r}")
    else:
        report.fail("missing docs/rewrite-go/contract-delta.md")


def check_schema(repo: Path, report: Report) -> None:
    sql_path = repo / "server" / "contracts" / "schema-baseline.sql"
    if not sql_path.exists():
        report.fail(f"missing schema baseline: {sql_path}")
        return
    sql = sql_path.read_text(encoding="utf-8")
    report.facts["schema_sql_sha256"] = hashlib.sha256(sql.encode("utf-8")).hexdigest()
    with tempfile.TemporaryDirectory(prefix="mc-m0-schema-") as td:
        db = Path(td) / "baseline.db"
        conn = sqlite3.connect(db)
        try:
            conn.executescript(sql)
            conn.commit()
            tables = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")]
            triggers = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name")]
            indexes = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='index' AND sql IS NOT NULL ORDER BY name")]
            virtual = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table' AND sql LIKE 'CREATE VIRTUAL TABLE%' ORDER BY name")]
            versions = [r[0] for r in conn.execute("SELECT version_num FROM alembic_version")]
            domain = [t for t in tables if t not in NON_DOMAIN_TABLES and not t.startswith("library_search_fts_")]
            report.facts["schema"] = {
                "tables_total": len(tables),
                "domain_tables": len(domain),
                "virtual_tables": virtual,
                "triggers": len(triggers),
                "explicit_indexes": len(indexes),
                "alembic_versions": versions,
            }
            if len(domain) != EXPECTED_DOMAIN_TABLES:
                report.fail(f"schema domain table count {len(domain)} != expected {EXPECTED_DOMAIN_TABLES}")
            if versions != [EXPECTED_HEAD]:
                report.fail(f"alembic_version rows {versions} != [{EXPECTED_HEAD!r}]")
            if "library_search_fts" not in virtual:
                report.fail("FTS virtual table library_search_fts missing")
            if len(triggers) != EXPECTED_TRIGGERS:
                report.fail(f"trigger count {len(triggers)} != expected {EXPECTED_TRIGGERS}")
            if len(indexes) != EXPECTED_INDEXES:
                report.warn(f"explicit index count {len(indexes)} != expected {EXPECTED_INDEXES}")
            # determinism: replay into a fresh DB yields the same object names
            db2 = Path(td) / "baseline2.db"
            conn2 = sqlite3.connect(db2)
            try:
                conn2.executescript(sql)
                conn2.commit()
                tabs2 = [r[0] for r in conn2.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")]
                if tabs2 != tables:
                    report.fail("schema baseline replay is not deterministic across fresh databases")
            finally:
                conn2.close()
            # forbidden names
            for table in domain:
                if FORBIDDEN_SCHEMA_NAME_RE.search(table):
                    report.fail(f"removed-feature-looking table in schema baseline: {table}")
                cols = [r[1] for r in conn.execute(f'PRAGMA table_info("{table}")')]
                for col in cols:
                    if FORBIDDEN_SCHEMA_NAME_RE.search(col):
                        report.fail(f"removed-feature-looking column in schema baseline: {table}.{col}")
        except sqlite3.Error as exc:
            report.fail(f"schema baseline replay failed: {exc}")
        finally:
            conn.close()

    # docs presence for architecture/plugin/upgrade
    docs_dir = repo / "docs" / "rewrite-go"
    for name in ("architecture.md", "contract-delta.md", "plugin-protocol-draft.md", "upgrade-rollback-draft.md"):
        if not (docs_dir / name).exists():
            report.warn(f"expected doc missing (naming may differ in PR): docs/rewrite-go/{name}")
    if docs_dir.exists():
        report.facts["rewrite_go_docs"] = sorted(p.name for p in docs_dir.iterdir() if p.is_file())


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--spec", type=Path, default=None)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()
    repo = args.repo.resolve()
    report = Report()
    spec_path = args.spec or (repo / "server" / "contracts" / "openapi.json")
    check_spec(repo, report, spec_path)
    check_schema(repo, report)
    out = {"ok": not report.failures, "failures": report.failures, "warnings": report.warnings, "facts": report.facts}
    text = json.dumps(out, ensure_ascii=False, indent=2)
    print(text)
    if args.json_out:
        args.json_out.write_text(text + "\n", encoding="utf-8")
    return 0 if out["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
