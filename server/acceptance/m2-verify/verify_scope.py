#!/usr/bin/env python3
"""Independent static M2 scope / frozen-contract verification.

Checks (stdlib + git only, no dev code import):
  * frozen OpenAPI is byte/canonical unchanged (hash dc322d18334ee750, v0.54.0);
  * independent static contract checks aligned with the frozen-spec resolution:
    operation rules, route_auth_guard.py auth/Jellyfin matrices, removed-route
    documentation in contract-delta.md, removed-feature docs/readme coverage,
    schema baseline replay (82 domain tables, Alembic head c4e8a1d7f293,
    8 triggers), fixture/template validity and declared manifest consistency
    (the stock run_m0_static.py contract_guard deliberately fails because the
    frozen spec retains 37 removed routes for v0.54.0 byte compatibility);
  * PR-declared endpoint manifest (optional --declared) is syntactically valid,
    every declared endpoint exists in the frozen spec or Jellyfin matrix, no
    removed-feature route is declared, and required M2 core endpoints are not
    silently missing;
  * optional --pr-body text: every referenced /api/v1 route exists and covers
    no removed route; declared manifest should match the body's routes;
  * git diff against base ref stays inside allowed paths (server/**, docs/
    rewrite-go/**, .github/workflows/go.yml), does not modify existing Python/
    Web/client/CLI/tests, frozen contracts, schema baseline, or test-owned
    acceptance assets/testing.md;
  * removed-feature / placeholder / hidden-switch source scan.

Usage:
  python3 server/acceptance/m2-verify/verify_scope.py \
      --repo /path/to/MovieClaw [--declared declared.json] [--pr-body pr.md] \
      [--base-ref origin/main] [--json-out scope.json]
Exit 0 = static blockers pass.
"""

from __future__ import annotations

import argparse
import hashlib
import json
import re
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from common import (  # noqa: E402
    FROZEN_SPEC_FILE_SHA256,
    FROZEN_SPEC_SHA16,
    FROZEN_SPEC_VERSION,
    HTTP_METHODS,
    Recorder,
    load_declared,
    declared_keys,
    jellyfin_routes,
    load_json,
    main_wrapper,
    spec_operations,
    template_keys,
    fill_api_path,
)

ALLOWED_PREFIXES = ("server/", "docs/rewrite-go/", ".github/workflows/go.yml")
FROZEN_FILES = (
    "server/contracts/openapi.json",
    "server/contracts/schema-baseline.sql",
)
TEST_OWNED = (
    "docs/rewrite-go/testing.md",
    "docs/rewrite-go/m1-verification.md",
    "docs/rewrite-go/m2-verification.md",
)
ROUTE_IN_TEXT_RE = re.compile(r"(?<![\w/])(GET|POST|PUT|PATCH|DELETE|HEAD|OPTIONS)\s+`?(/api/v1/[A-Za-z0-9_./{}:-]+|/(?:System|Users|Items|Videos|UserViews|Branding|QuickConnect|Shows|Library|Plugins|Packages|Sessions|DisplayPreferences|MediaSegments|Persons|Search)/[A-Za-z0-9_./{}:-]*)`?")


def run(cmd: list[str], cwd: Path, timeout: int = 180) -> tuple[int, str, str]:
    proc = subprocess.run(cmd, cwd=cwd, text=True, capture_output=True, timeout=timeout)
    return proc.returncode, proc.stdout, proc.stderr


def check_frozen_spec(repo: Path, rec: Recorder) -> dict:
    spec_path = repo / "server/contracts/openapi.json"
    if not spec_path.exists():
        rec.check("spec.exists", False, f"missing {spec_path}", gate="G1")
        return {}
    raw = spec_path.read_bytes()
    file_sha = hashlib.sha256(raw).hexdigest()
    try:
        spec = json.loads(raw.decode("utf-8"))
    except Exception as exc:  # noqa: BLE001
        rec.check("spec.json", False, f"invalid JSON: {exc}", gate="G1")
        return {}
    canonical = json.dumps(spec, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
    canon_sha16 = hashlib.sha256(canonical).hexdigest()[:16]
    rec.check(
        "spec.canonical_sha16",
        canon_sha16 == FROZEN_SPEC_SHA16,
        f"canonical sha16={canon_sha16} expected={FROZEN_SPEC_SHA16}",
        gate="G1",
        evidence={"canonical_sha16": canon_sha16, "canonical_sha256": hashlib.sha256(canonical).hexdigest()},
    )
    rec.check(
        "spec.file_sha256",
        file_sha == FROZEN_SPEC_FILE_SHA256 and raw == canonical + b"\n",
        f"file sha256={file_sha} expected={FROZEN_SPEC_FILE_SHA256} canonical_equals_file={raw == canonical + b'\n'}",
        gate="G1",
    )
    version = (spec.get("info") or {}).get("version")
    ops = spec_operations(spec)
    rec.check(
        "spec.version_counts",
        version == FROZEN_SPEC_VERSION and len(spec.get("paths") or {}) == 467 and len(ops) == 547,
        f"version={version} paths={len(spec.get('paths') or {})} operations={len(ops)}",
        gate="G1",
        evidence={"version": version, "paths": len(spec.get("paths") or {}), "operations": len(ops)},
    )
    delta = repo / "docs/rewrite-go/contract-delta.md"
    delta_ok = delta.exists() and FROZEN_SPEC_SHA16 in delta.read_text(encoding="utf-8", errors="replace")
    rec.check("spec.delta_records_hash", delta_ok, "contract-delta.md records frozen spec hash", gate="G1")
    return spec


def check_contract_surface(repo: Path, spec: dict, rec: Recorder) -> None:
    """Independent static contract checks aligned with the frozen-spec resolution.

    ``server/contracts/openapi.json`` deliberately retains the 37 removed routes
    and legacy fields for byte-compatible v0.54.0 export (see contract-delta.md);
    Go must leave them unregistered at runtime (live 404).  The stock
    ``run_m0_static.py`` contract_guard still expects those entries absent, so it
    is NOT used here.  Matrix integrity, operation rules, removed-route
    documentation and schema baseline are checked directly instead.
    """
    import re

    ops = spec_operations(spec)
    op_id_re = re.compile(r"^[a-z][a-z0-9]*(\.[a-z0-9-]+)+$")
    legacy_paths = {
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
    problems: list[str] = []
    seen_ids: dict[str, str] = {}
    for (method, path), op in sorted(ops.items()):
        where = f"{method} {path}"
        op_id = op.get("operationId")
        if not isinstance(op_id, str) or not op_id_re.match(op_id):
            problems.append(f"bad operationId {op_id!r} on {where}")
        elif op_id in seen_ids:
            problems.append(f"duplicate operationId {op_id!r} on {where} and {seen_ids[op_id]}")
        else:
            seen_ids[op_id] = where
        if not (isinstance(op.get("summary"), str) and op["summary"].strip()):
            problems.append(f"missing summary on {where}")
        if method == "DELETE" and op.get("x-cli-dangerous") not in {"confirm", "destructive"}:
            problems.append(f"DELETE without x-cli-dangerous on {where}")
        if path in legacy_paths:
            problems.append(f"legacy compatibility route present: {where}")
    rec.check(
        "spec.operation_rules",
        not problems,
        f"operations={len(ops)} problems={problems[:10]}",
        gate="G1",
    )

    script = repo / "server/acceptance/route_auth_guard.py"
    if script.exists():
        cmd = [
            sys.executable,
            str(script),
            "--spec",
            str(repo / "server/contracts/openapi.json"),
            "--matrix",
            str(repo / "server/acceptance/matrices/auth_matrix.json"),
            "--jellyfin-matrix",
            str(repo / "server/acceptance/matrices/jellyfin_matrix.json"),
            "--json",
        ]
        code, out, err = run(cmd, repo)
        try:
            report = json.loads(out)
            ok = code == 0 and report.get("ok") is True
            detail = f"exit={code} errors={(report.get('errors') or [])[:5]} warnings=(len {(report.get('warnings') or [])})"
        except Exception:  # noqa: BLE001
            ok = False
            report = {"stdout": out[-1000:], "stderr": err[-1000:]}
            detail = f"exit={code} output not JSON; stderr={err.strip()[:300]}"
        rec.check("static.route_auth_matrices", ok, detail, gate="G1", evidence=report)
    else:
        rec.check("static.route_auth_matrices", False, f"missing {script}", gate="G1")

    removed = load_json(repo / "server/acceptance/matrices/removed_features.json")
    strict = list((removed.get("api") or {}).get("routes") or [])
    strict += list((removed.get("plugins") or {}).get("strict_removed_routes") or [])
    delta_path = repo / "docs/rewrite-go/contract-delta.md"
    delta_text = delta_path.read_text(encoding="utf-8", errors="replace") if delta_path.exists() else ""
    missing_from_spec = []
    undocumented = []
    for route in strict:
        method = str(route.get("method", "GET")).upper()
        path = str(route.get("path", ""))
        if (method, path) not in ops:
            missing_from_spec.append(f"{method} {path}")
        if path and path not in delta_text:
            undocumented.append(f"{method} {path}")
    rec.check(
        "static.removed_routes_frozen_and_documented",
        not missing_from_spec and not undocumented,
        f"strict_routes={len(strict)} missing_frozen={missing_from_spec[:5]} undocumented={undocumented[:5]}",
        gate="G1",
    )

    # Frozen spec hash must be recorded in contract-delta.md.
    rec.check(
        "static.spec_hash_documented",
        FROZEN_SPEC_SHA16 in delta_text,
        "contract-delta.md records frozen spec hash",
        gate="G1",
    )


def check_schema_baseline(repo: Path, rec: Recorder) -> None:
    import sqlite3
    import tempfile

    sql_path = repo / "server/contracts/schema-baseline.sql"
    if not sql_path.exists():
        rec.check("schema.baseline", False, f"missing {sql_path}", gate="G1")
        return
    sql = sql_path.read_text(encoding="utf-8")
    with tempfile.TemporaryDirectory(prefix="mc-m2-schema-") as td:
        db = Path(td) / "baseline.db"
        conn = sqlite3.connect(db)
        try:
            conn.executescript(sql)
            conn.commit()
            tables = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='table' ORDER BY name")]
            triggers = [r[0] for r in conn.execute("SELECT name FROM sqlite_master WHERE type='trigger' ORDER BY name")]
            versions = [r[0] for r in conn.execute("SELECT version_num FROM alembic_version")]
            non_domain = {
                "alembic_version",
                "library_search_dirty",
                "library_search_document",
                "library_search_name",
                "library_search_fts",
                "sqlite_sequence",
            }
            domain = [t for t in tables if t not in non_domain and not t.startswith("library_search_fts_")]
            ok = len(domain) == 82 and versions == ["c4e8a1d7f293"] and len(triggers) == 8
            rec.check(
                "schema.baseline_replay",
                ok,
                f"domain_tables={len(domain)} (expect 82) alembic_versions={versions} triggers={len(triggers)} (expect 8)",
                gate="G1",
                evidence={"tables_total": len(tables), "domain": len(domain), "versions": versions, "triggers": len(triggers)},
            )
        except sqlite3.Error as exc:
            rec.check("schema.baseline_replay", False, f"replay failed: {exc}", gate="G1")
        finally:
            conn.close()


def validate_template_and_declared(
    repo: Path, spec: dict, manifest: dict, template: dict, rec: Recorder
) -> None:
    ops = spec_operations(spec)
    jf = jellyfin_routes(repo)
    removed = load_json(repo / "server/acceptance/matrices/removed_features.json")
    removed_routes = {
        (str(r["method"]).upper(), str(r["path"]))
        for r in (removed.get("api") or {}).get("routes") or []
    }
    removed_routes |= {
        (str(r["method"]).upper(), str(r["path"]))
        for r in (removed.get("plugins") or {}).get("strict_removed_routes") or []
    }

    def exists(kind: str, method: str, path: str) -> bool:
        if kind == "jellyfin":
            return (method.upper(), path) in jf
        return (method.upper(), path) in ops

    template_entries = list(template.get("required") or []) + list(template.get("declared_optional") or []) + list(template.get("out_of_m2_goals") or [])
    bad_template = []
    for entry in template_entries:
        kind = str(entry.get("kind", "api")).lower()
        method = str(entry.get("method", "")).upper()
        path = str(entry.get("path", ""))
        if not exists(kind, method, path):
            bad_template.append(f"{kind} {method} {path}")
    rec.check(
        "template.endpoints_exist",
        not bad_template,
        f"template entries checked={len(template_entries)} invalid={bad_template[:10]}",
        gate="G1",
    )

    optional = {str(r["method"]).upper() + " " + str(r["path"]) for r in template.get("required") or [] if str(r.get("kind", "api")) == "api"}
    optional_jf = {str(r["method"]).upper() + " " + str(r["path"]) for r in template.get("required") or [] if str(r.get("kind", "api")) == "jellyfin"}

    if not manifest or not manifest.get("declared"):
        rec.skip("declared.manifest", "no --declared manifest supplied; checking template only", gate="G1")
        return
    entries = manifest["declared"]
    seen = set()
    invalid = []
    duplicates = []
    removed_hits = []
    out_of_goal = []
    api_declared = set()
    jf_declared = set()
    goals = {
        (str(e.get("kind", "api")).lower(), str(e["method"]).upper(), str(e["path"]))
        for e in template.get("out_of_m2_goals") or []
    }
    for entry in entries:
        kind = str(entry.get("kind", "api")).lower()
        method = str(entry["method"]).upper()
        path = str(entry["path"])
        key = (kind, method, path)
        if key in seen:
            duplicates.append(f"{kind} {method} {path}")
        seen.add(key)
        if kind not in {"api", "jellyfin"}:
            invalid.append(f"{kind} {method} {path} (unknown kind)")
            continue
        if not exists(kind, method, path):
            invalid.append(f"{kind} {method} {path} (not in frozen spec/Jellyfin matrix)")
        if kind == "api" and (method, path) in removed_routes:
            removed_hits.append(f"{method} {path}")
        if key in goals:
            out_of_goal.append(f"{kind} {method} {path}")
        if kind == "api":
            api_declared.add(f"{method} {path}")
        else:
            jf_declared.add(f"{method} {path}")
    rec.check("declared.valid_endpoints", not invalid, f"declared={len(entries)} invalid={invalid[:20]}", gate="G1")
    rec.check("declared.unique", not duplicates, f"duplicates={duplicates[:20]}", gate="G1")
    rec.check("declared.no_removed_routes", not removed_hits, f"declared removed routes={removed_hits[:20]}", gate="G1")
    rec.check(
        "declared.no_out_of_m2_goal_endpoints",
        not out_of_goal,
        f"declared out-of-M2 goals (reconcile with 小O/PR scope): {out_of_goal}",
        gate="G1",
        severity="blocker",
    )
    missing_api = sorted(optional - api_declared)
    missing_jf = sorted(optional_jf - jf_declared)
    rec.check(
        "declared.covers_required_core",
        not missing_api and not missing_jf,
        f"missing from template required core (reconcile with PR scope): API={missing_api[:20]} Jellyfin={missing_jf[:20]}",
        gate="G1",
        severity="warning",
    )
    extra = sorted((api_declared | jf_declared) - optional - optional_jf)
    rec.check(
        "declared.extras_are_optional",
        True,
        f"declared endpoints beyond the required core: {extra[:40]}",
        gate="G1",
        severity="note",
    )


def check_pr_body(repo: Path, spec: dict, manifest: dict, template: dict, pr_body: Path, rec: Recorder) -> None:
    text = pr_body.read_text(encoding="utf-8", errors="replace")
    ops = spec_operations(spec)
    jf = jellyfin_routes(repo)
    removed = load_json(repo / "server/acceptance/matrices/removed_features.json")
    removed_routes = {
        (str(r["method"]).upper(), str(r["path"]))
        for r in (removed.get("api") or {}).get("routes") or []
    }
    removed_routes |= {
        (str(r["method"]).upper(), str(r["path"]))
        for r in (removed.get("plugins") or {}).get("strict_removed_routes") or []
    }
    found: set[tuple[str, str, str]] = set()
    invalid = []
    removed_hits = []
    for match in ROUTE_IN_TEXT_RE.finditer(text):
        method = match.group(1).upper()
        path = match.group(2).rstrip(".,;:)")
        if path.startswith("/api/v1/"):
            kind = "api"
            ok = (method, path) in ops
        else:
            kind = "jellyfin"
            ok = (method, path) in jf
        if not ok:
            invalid.append(f"{kind} {method} {path}")
        if kind == "api" and (method, path) in removed_routes:
            removed_hits.append(f"{method} {path}")
        found.add((kind, method, path))
    rec.check("pr_body.routes_exist_in_frozen_spec", not invalid, f"referenced={len(found)} invalid={invalid[:20]}", gate="G1")
    rec.check("pr_body.no_removed_routes", not removed_hits, f"removed route mentions={removed_hits[:20]}", gate="G1")
    if manifest and manifest.get("declared"):
        declared = declared_keys(manifest)
        uncovered = sorted(found - declared)
        rec.check(
            "pr_body.routes_covered_by_declared_manifest",
            not uncovered,
            f"body routes not in declared manifest: {uncovered[:30]}",
            gate="G1",
            severity="warning",
        )


def check_git_scope(repo: Path, base_ref: str, rec: Recorder) -> None:
    try:
        code, out, _ = run(["git", "rev-parse", "--is-inside-work-tree"], repo)
    except Exception as exc:  # noqa: BLE001
        rec.skip("git.scope", f"git unavailable: {exc}", gate="G1")
        return
    if code != 0 or out.strip() != "true":
        rec.skip("git.scope", "not a git worktree", gate="G1")
        return
    code, mb, _ = run(["git", "merge-base", base_ref, "HEAD"], repo)
    if code != 0:
        rec.check("git.scope", False, f"cannot resolve base ref {base_ref!r}", gate="G1")
        return
    base_sha = mb.strip()
    code, out, err = run(["git", "diff", "--name-status", f"{base_sha}..HEAD"], repo)
    if code != 0:
        rec.check("git.scope", False, f"git diff failed: {err.strip()[:200]}", gate="G1")
        return
    changes = []
    for line in out.splitlines():
        if not line.strip():
            continue
        parts = line.split("\t")
        status = parts[0]
        path = parts[-1]
        changes.append((status, path))
    out_of_scope = []
    forbidden_existing = []
    frozen_changed = []
    test_owned_changed = []
    for status, path in changes:
        if not any(path == p or path.startswith(p) for p in ALLOWED_PREFIXES):
            # docs/rewrite-go/** is allowed, everything else outside server is not.
            forbidden_existing.append(f"{status} {path}")
        if path in FROZEN_FILES:
            frozen_changed.append(f"{status} {path}")
        if path in TEST_OWNED:
            test_owned_changed.append(f"{status} {path}")
        if path.startswith("server/acceptance/"):
            test_owned_changed.append(f"{status} {path}")
    rec.check(
        "git.diff_within_allowed_paths",
        not forbidden_existing,
        f"changed={len(changes)} out_of_scope={forbidden_existing[:30]}",
        gate="G1",
        evidence={"base_sha": base_sha, "changed_files": [p for _, p in changes][:200]},
    )
    rec.check(
        "git.frozen_contracts_unchanged",
        not frozen_changed,
        f"frozen files changed: {frozen_changed}",
        gate="G1",
    )
    rec.check(
        "git.test_assets_untouched",
        not test_owned_changed,
        f"test-owned files changed by PR: {test_owned_changed[:20]}",
        gate="G1",
    )
    # Frozen spec bytes vs base ref double check.
    code, base_bytes_ok = False, None
    try:
        proc = subprocess.run(["git", "show", f"{base_sha}:server/contracts/openapi.json"], cwd=repo, capture_output=True)
        if proc.returncode == 0:
            base_bytes_ok = proc.stdout == (repo / "server/contracts/openapi.json").read_bytes()
            code = proc.returncode
    except Exception:  # noqa: BLE001
        pass
    if base_bytes_ok is not None:
        rec.check(
            "git.spec_bytes_equal_base",
            base_bytes_ok,
            f"openapi.json equals {base_sha[:12]} bytes" if base_bytes_ok else "openapi.json differs from base ref",
            gate="G1",
        )

    # Uncommitted changes: verification must run on a clean tree.
    code, out, _ = run(["git", "status", "--porcelain"], repo)
    dirty = [line for line in out.splitlines() if line.strip()]
    rec.check(
        "git.worktree_clean",
        not dirty,
        f"dirty entries={dirty[:10]}",
        gate="G1",
        severity="warning",
    )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", type=Path, default=Path(__file__).resolve().parents[3])
    parser.add_argument("--declared", type=Path, default=None, help="per-PR declared endpoint JSON")
    parser.add_argument("--pr-body", type=Path, default=None, help="PR body/description text file")
    parser.add_argument("--base-ref", default="origin/main")
    parser.add_argument("--json-out", type=Path, default=None)
    parser.add_argument("--skip-git", action="store_true")
    args = parser.parse_args()

    repo = args.repo.resolve()
    rec = Recorder("M2 scope static verification")
    spec = check_frozen_spec(repo, rec)
    if spec:
        check_contract_surface(repo, spec, rec)
        check_schema_baseline(repo, rec)
        template_path = Path(__file__).resolve().parent / "declared_endpoints.json"
        template = load_json(template_path)
        manifest = load_declared(args.declared) if args.declared else {}
        validate_template_and_declared(repo, spec, manifest, template, rec)
        if args.pr_body:
            check_pr_body(repo, spec, manifest, template, args.pr_body, rec)
        else:
            rec.skip("pr_body", "no --pr-body supplied", gate="G1")
    if not args.skip_git:
        check_git_scope(repo, args.base_ref, rec)
    else:
        rec.skip("git.scope", "--skip-git", gate="G1")

    from verify_source_scan import scan as source_scan  # noqa: OCR scan imported lazily

    scan_report = source_scan(repo)
    rec.check(
        "source.no_removed_or_placeholder_tokens",
        scan_report.get("ok") is True,
        f"scanned={scan_report.get('scanned_files')} findings={len(scan_report.get('failures') or [])} warnings={scan_report.get('warning_count')} first={scan_report.get('failures', [])[:5]}",
        gate="G1",
        evidence=scan_report,
    )
    rec.skip(
        "scope.runtime_route_registration",
        "runtime declared/out-of-scope/removed route behavior is verified by verify_auth.py / verify_library_writes.py / verify_jobs.py",
        gate="G1",
    )
    return rec.finish(json_out=args.json_out, extra={"repo": str(repo)})


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
