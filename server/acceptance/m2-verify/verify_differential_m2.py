#!/usr/bin/env python3
"""M2 live differential verification: Python v0.54 reference vs Go candidate.

Reuses ``server/acceptance/differential/diff_harness.py`` (same clients,
normalizer and comparison rules) but expands the M2 request template
``m2_requests.json`` with concrete fixture IDs/paths from ``prepare_fixture.py``
and selects requests by template group / PR declaration manifest:

  * ``baseline`` entries are M1 regression reads (frozen spec) and are always
    sent;
  * ``required`` entries are sent when no manifest is supplied, or when the
    manifest declares the templated endpoint;
  * ``declared_optional`` entries are sent only when the manifest declares the
    templated endpoint (they stay out when no manifest is supplied).

Preconditions (see server/acceptance/m2-verify/README.md):
  * prepare ONE disposable seed DB copy with prepare_fixture.py, then copy that
    prepared DB to separate reference and candidate locations BEFORE starting
    either server, so IDs, stats, fixture timestamps and media paths match;
  * both servers share the same fixture media directory, the same fake upstream
    base URLs, the same language defaults and SCHEDULER_ENABLED=false (the
    seeded queued job has available_at=2099 so no dispatcher claims it);
  * never point either URL at production data.

The write flow creates and deletes a temporary library (id from
``state["ids"]["next_library_id"]``) using the shared ``<media>/diff-empty-root``
directory, reorders display order, restores defaults and partially updates the
scrape config. Both servers must be running on a fresh copy of the same prepared
DB for this sequence to stay identical.

Normalization extends ``differential/normalize_rules.json`` with run-specific
M2 keys/patterns (job timestamps and generated job IDs). Any other difference
is a failure unless explicitly approved via ``--allow-diff`` with a rationale:

    {"allow": [
      {"id": "request-id", "path": "$.some.field", "kind": "value",
       "rationale": "coordinator-approved contract difference (issue link)"}
    ]}

Optional upstream-log comparison (``--reference-upstream-log`` and
``--candidate-upstream-log``, both fake_upstream.py JSONL logs) compares the
ordered list of (method, path, query, status) requests each backend sent; it is
skipped when neither path is given.

Usage:
  python3 verify_differential_m2.py \
      --reference-base http://127.0.0.1:18001 \
      --candidate-base http://127.0.0.1:18002 \
      --fixture-state /tmp/m2/fixture_state.json \
      --repo /path/to/MovieClaw --profile manifest \
      [--declared declared.json] [--allow-diff allow.json] \
      [--reference-upstream-log ref.jsonl --candidate-upstream-log cand.jsonl] \
      [--json-out evidence/differential.json]
Exit 0 = zero unexpected differences.
"""

from __future__ import annotations

import argparse
import copy
import json
import re
import sys
import tempfile
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import (  # noqa: E402
    Recorder,
    credentials,
    declared_keys,
    load_declared,
    load_json,
    main_wrapper,
)

ACCEPTANCE = HERE.parent
DIFF_DIR = ACCEPTANCE / "differential"
if str(ACCEPTANCE) not in sys.path:
    sys.path.insert(0, str(ACCEPTANCE))
from differential.diff_harness import run_differential  # noqa: E402

NORMALIZE_EXTENSIONS: dict[str, object] = {
    "timestamp_keys": [
        "available_at",
        "heartbeat_at",
        "last_heartbeat_at",
        "lease_expires_at",
        "cancel_requested_at",
        "retention_until",
        "dismissed_at",
        "next_run_at",
        "last_run_at",
        "last_attempt_at",
        "trashed_at",
        "purge_after",
        "metadata_refreshed_at",
        "ignored_at",
        "imported_at",
        "scanned_at",
        "analyzed_at",
        "fingerprinted_at",
        "detail_enriched_at",
        "orphaned_at",
        "resolved_at",
        "attempted_at",
        "fetched_at",
        "occurred_at",
        "profile_at",
        "status_until",
        "next_attempt_at",
        "dir_snapshot_full_at",
        "last_source_sync_at",
        "listed_at",
        "verified_at",
        "missing_since",
        "fingerprinted_at",
        "delivered_at",
        "stalled_notified_at",
        "rematch_enqueued_at",
        "computed_at",
        "snapshot_at",
        "kept_at",
        "last_observed_at",
        "last_success_at",
        "next_refresh_at",
        "last_sync_at",
        "next_sync_at",
        "last_search_at",
        "next_search_at",
        "next_selection_at",
        "rematch_enqueued_at",
    ],
    "regex_replacements": [
        {
            "pattern": "job[-_][0-9a-fA-F-]{6,}",
            "replacement": "<job-id>",
        }
    ],
}
NORMALIZE_NOTES = [
    "M2 extension (verify_differential_m2.py): job/scheduler timestamp keys are "
    "normalized like the M1 timestamp keys (null/empty distinction preserved).",
    "M2 extension (verify_differential_m2.py): generated job IDs (job_/job- + 6+ "
    "hex/dash chars) are normalized to '<job-id>'; seeded IDs such as "
    "m2-failed-job / m2-queued-job stay literal.",
]

REQUIRED_PLACEHOLDERS = (
    "library_id",
    "tv_library_id",
    "movie_item_id",
    "tv_item_id",
    "media_dir",
    "new_library_id",
    "failed_job_id",
    "queued_job_id",
)


def build_placeholders(state: dict) -> dict[str, object]:
    libraries = state.get("libraries") or {}
    movies = libraries.get("movies") or {}
    tv = libraries.get("tv") or {}
    items = state.get("items") or {}
    jobs = state.get("jobs") or {}
    ids = state.get("ids") or {}
    return {
        "library_id": int(movies.get("id") or 0),
        "tv_library_id": int(tv.get("id") or 0),
        "movie_item_id": int(items.get("movie_id") or 0),
        "tv_item_id": int(items.get("tv_id") or 0),
        "media_dir": str(state.get("media_dir") or ""),
        "new_library_id": int(ids.get("next_library_id") or 0),
        "failed_job_id": str(jobs.get("failed_job_id") or ""),
        "queued_job_id": str(jobs.get("queued_job_id") or ""),
    }


def expand_value(value, placeholders: dict):
    if isinstance(value, str):
        exact = value
        if exact.startswith("{") and exact.endswith("}") and exact[1:-1] in placeholders:
            return placeholders[exact[1:-1]]
        out = value
        for key, replacement in placeholders.items():
            token = "{" + key + "}"
            if token in out:
                out = out.replace(token, str(replacement))
        return out
    if isinstance(value, list):
        return [expand_value(item, placeholders) for item in value]
    if isinstance(value, dict):
        return {key: expand_value(item, placeholders) for key, item in value.items()}
    return value


def expand_requests(doc: dict, placeholders: dict, manifest: dict) -> tuple[list[dict], list[dict]]:
    entries = doc.get("requests")
    if not isinstance(entries, list) or not entries:
        raise ValueError("m2_requests.json: missing requests list")
    declared = declared_keys(manifest) if manifest and manifest.get("declared") else set()
    selected: list[dict] = []
    excluded: list[dict] = []
    seen: set[str] = set()
    for entry in entries:
        if not isinstance(entry, dict):
            raise ValueError("m2_requests.json: non-object request entry")
        rid = entry.get("id")
        if not isinstance(rid, str) or not rid:
            raise ValueError("m2_requests.json: request missing id")
        if rid in seen:
            raise ValueError(f"m2_requests.json: duplicate id {rid!r}")
        seen.add(rid)
        kind = str(entry.get("template_kind", "api")).lower()
        method = str(entry.get("template_method", entry.get("method", "GET"))).upper()
        template_path = str(entry.get("template_path", entry.get("path", "/")))
        group = str(entry.get("template_group", "required"))
        key = (kind, method, template_path)
        if group == "baseline":
            in_scope = True
        elif group == "required":
            in_scope = True if not declared else key in declared
        elif group in ("declared_optional", "optional"):
            in_scope = bool(declared) and key in declared
        else:
            raise ValueError(f"m2_requests.json: unknown template_group {group!r} on {rid!r}")
        if not in_scope:
            excluded.append({
                "id": rid, "kind": kind, "method": method, "path": template_path,
                "group": group, "reason": "not declared in manifest" if declared else "optional",
            })
            continue
        expanded = expand_value(copy.deepcopy(entry), placeholders)
        for internal in ("template_kind", "template_method", "template_path", "template_group"):
            expanded.pop(internal, None)
        expanded["profiles"] = ["m2"]
        selected.append(expanded)
    return selected, excluded


def load_allow(path: Path | None) -> dict[tuple[str, str], list[dict]]:
    allowed: dict[tuple[str, str], list[dict]] = {}
    if path is None:
        return allowed
    doc = load_json(path)
    entries = doc.get("allow") if isinstance(doc, dict) else doc
    if not isinstance(entries, list):
        raise ValueError(f"{path}: expected list or {{'allow': [...]}}")
    for index, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise ValueError(f"{path}: allow[{index}] is not an object")
        rid = entry.get("id")
        diff_path = entry.get("path")
        rationale = entry.get("rationale")
        if not isinstance(rid, str) or not rid:
            raise ValueError(f"{path}: allow[{index}] missing id")
        if not isinstance(diff_path, str) or not diff_path.startswith("$"):
            raise ValueError(f"{path}: allow[{index}] missing path starting with '$'")
        if not isinstance(rationale, str) or len(rationale.strip()) < 8:
            raise ValueError(f"{path}: allow[{index}] requires a non-empty rationale")
        allowed.setdefault((rid, diff_path), []).append(entry)
    return allowed


def merge_normalize(base: dict) -> tuple[dict, dict]:
    merged = copy.deepcopy(base)
    applied: dict[str, list] = {}
    for key, additions in NORMALIZE_EXTENSIONS.items():
        current = merged.get(key)
        if current is None:
            current = []
            merged[key] = current
        if not isinstance(current, list):
            raise ValueError(f"unexpected normalize key shape for {key}")
        if key == "regex_replacements":
            existing_patterns = {item.get("pattern") for item in current if isinstance(item, dict)}
            added = []
            for item in additions:  # type: ignore[union-attr]
                if item["pattern"] not in existing_patterns:
                    current.append(copy.deepcopy(item))
                    existing_patterns.add(item["pattern"])
                    added.append(item)
            if added:
                applied[key] = added
        else:
            existing = set(map(str, current))
            added = []
            for item in additions:  # type: ignore[union-attr]
                if str(item) not in existing:
                    current.append(item)
                    existing.add(str(item))
                    added.append(item)
            if added:
                applied[key] = added
    notes = merged.get("notes")
    if isinstance(notes, list):
        notes.extend(NORMALIZE_NOTES)
    else:
        merged["notes"] = list(NORMALIZE_NOTES)
    return merged, applied


def _load_upstream_log(path: Path) -> list[dict]:
    entries: list[dict] = []
    if not path.is_file():
        raise FileNotFoundError(f"upstream log not found: {path}")
    for line_no, line in enumerate(path.read_text(encoding="utf-8").splitlines(), start=1):
        text = line.strip()
        if not text:
            continue
        try:
            row = json.loads(text)
        except json.JSONDecodeError as exc:
            raise ValueError(f"{path}:{line_no}: invalid JSON: {exc}") from exc
        if not isinstance(row, dict):
            continue
        query = row.get("query")
        if isinstance(query, dict):
            norm_query = {}
            for key in sorted(query):
                value = query[key]
                if str(key).lower() in ("api_key", "apikey", "token", "access_token"):
                    norm_query[str(key)] = "<secret>"
                elif isinstance(value, list):
                    norm_query[str(key)] = [str(v) for v in value]
                else:
                    norm_query[str(key)] = [str(value)]
        else:
            norm_query = {}
        entries.append({
            "method": str(row.get("method") or "").upper(),
            "path": str(row.get("path") or ""),
            "query": norm_query,
            "status": row.get("status"),
        })
    return entries


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reference-base", "--reference-url", dest="reference_base", required=True)
    parser.add_argument("--candidate-base", "--candidate-url", dest="candidate_base", required=True)
    parser.add_argument("--fixture-state", type=Path, required=True)
    parser.add_argument("--repo", type=Path, default=HERE.parents[2])
    parser.add_argument("--profile", choices=["manifest", "dev-seed"], default="manifest")
    parser.add_argument("--admin-user", default=None)
    parser.add_argument("--admin-password", default=None)
    parser.add_argument("--member-user", default=None)
    parser.add_argument("--member-password", default=None)
    parser.add_argument("--jellyfin-server-id", default=None)
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--requests", type=Path, default=HERE / "m2_requests.json")
    parser.add_argument("--normalize", type=Path, default=None,
                        help="override base normalize_rules.json (default: repo's differential/normalize_rules.json)")
    parser.add_argument("--allow-diff", type=Path, default=None,
                        help="JSON list of explicitly approved differences with rationales")
    parser.add_argument("--reference-upstream-log", type=Path, default=None)
    parser.add_argument("--candidate-upstream-log", type=Path, default=None)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--include-bodies", action="store_true",
                        help="keep raw response bodies in the JSON report (debugging only)")
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    repo = args.repo.resolve()
    creds = credentials(args)
    manifest = load_declared(args.declared) if args.declared else {}
    rec = Recorder("M2 differential verification")
    requests_doc = load_json(args.requests)
    normalize_path = args.normalize or (repo / "server/acceptance/differential/normalize_rules.json")
    normalize_doc = load_json(normalize_path)

    state = load_json(args.fixture_state)
    placeholders = build_placeholders(state)
    media_dir = Path(str(placeholders["media_dir"] or ""))
    placeholder_problems = []
    for key in REQUIRED_PLACEHOLDERS:
        value = placeholders.get(key)
        if value in (None, "", 0):
            placeholder_problems.append(f"{key} is missing or empty")
    if not media_dir.is_dir():
        placeholder_problems.append(f"media_dir is not a directory: {media_dir}")
    empty_root = media_dir / "diff-empty-root"
    try:
        empty_root.mkdir(parents=True, exist_ok=True)
    except OSError as exc:
        placeholder_problems.append(f"cannot create {empty_root}: {exc}")
    rec.check(
        "diff.fixture_state_valid",
        not placeholder_problems and empty_root.is_dir(),
        "; ".join(placeholder_problems) or f"placeholders ok, empty_root={empty_root}",
        gate="G9",
        evidence={"placeholders": placeholders, "empty_root": str(empty_root)},
    )
    if placeholder_problems or not empty_root.is_dir():
        return rec.finish(json_out=args.json_out)

    allow: dict[tuple[str, str], list[dict]] = {}
    try:
        allow = load_allow(args.allow_diff)
        if args.allow_diff:
            rec.check("diff.allow_diff_valid", True, f"{len(allow)} approved (id, path) rule(s)", gate="G9")
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        rec.check("diff.allow_diff_valid", False, str(exc), gate="G9")
        return rec.finish(json_out=args.json_out)

    selected, excluded = expand_requests(requests_doc, placeholders, manifest)
    rec.check(
        "diff.request_scope_nonempty",
        bool(selected),
        f"selected={len(selected)} excluded={len(excluded)} declared={bool(manifest and manifest.get('declared'))}",
        gate="G9",
        evidence={"selected": [r["id"] for r in selected], "excluded": excluded},
    )
    if not selected:
        return rec.finish(json_out=args.json_out, extra={"excluded_requests": excluded})

    merged_normalize, applied = merge_normalize(normalize_doc)
    with tempfile.TemporaryDirectory(prefix="m2-diff-") as temp_dir_str:
        temp_dir = Path(temp_dir_str)
        generated_requests = temp_dir / "requests.json"
        generated_normalize = temp_dir / "normalize.json"
        generated_requests.write_text(
            json.dumps({"schema_version": 1, "profile": "m2", "requests": selected},
                       ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        generated_normalize.write_text(
            json.dumps(merged_normalize, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
        report = run_differential(
            args.reference_base,
            args.candidate_base,
            requests_path=generated_requests,
            normalize_path=generated_normalize,
            profile="m2",
            admin_user=creds["admin_user"],
            admin_password=creds["admin_password"],
            member_user=creds["member_user"],
            member_password=creds["member_password"],
            cookie_name="movieclaw_session",
            timeout=args.timeout,
            include_bodies=args.include_bodies,
        )

    results = report.get("results") or []
    rec.check(
        "diff.harness_request_count",
        len(results) == len(selected),
        f"results={len(results)} selected={len(selected)}",
        gate="G9",
    )
    approved_differences: list[dict] = []
    unexpected_total = 0
    for result in results:
        rid = str(result.get("id"))
        differences = result.get("differences") or []
        unexpected: list[dict] = []
        approved_here: list[dict] = []
        for diff in differences:
            diff_path = str(diff.get("path") or "")
            rules = allow.get((rid, diff_path)) or []
            matched = None
            for rule in rules:
                if rule.get("kind") and rule.get("kind") != diff.get("kind"):
                    continue
                matched = rule
                break
            if matched is not None:
                record = {
                    "id": rid,
                    "path": diff_path,
                    "kind": diff.get("kind"),
                    "rationale": matched["rationale"],
                    "difference": diff,
                }
                approved_here.append(record)
                approved_differences.append(record)
            else:
                unexpected.append(diff)
        unexpected_total += len(unexpected)
        evidence = {
            "method": result.get("method"),
            "path": result.get("path"),
            "auth": result.get("auth"),
            "reference_status": result.get("reference_status"),
            "candidate_status": result.get("candidate_status"),
        }
        if approved_here:
            evidence["approved_differences"] = [
                {"path": r["path"], "kind": r["kind"], "rationale": r["rationale"]} for r in approved_here
            ]
        if unexpected:
            evidence["differences"] = unexpected
            rec.check(
                f"diff.{rid}",
                False,
                f"{result.get('method')} {result.get('path')} (auth={result.get('auth')}) "
                f"reference={result.get('reference_status')} candidate={result.get('candidate_status')}: "
                f"{unexpected[0]}",
                gate="G9",
                evidence=evidence,
            )
        else:
            detail = "identical after normalization"
            if approved_here:
                detail = f"matched with {len(approved_here)} approved difference(s)"
            rec.check(f"diff.{rid}", True, detail, gate="G9", evidence=evidence)

    rec.check(
        "diff.zero_unexpected_differences",
        unexpected_total == 0,
        f"unexpected_differences={unexpected_total} approved={len(approved_differences)} "
        f"requests={len(results)}",
        gate="G9",
        evidence={
            "unexpected_differences": unexpected_total,
            "approved_differences": len(approved_differences),
            "summary": report.get("summary"),
        },
    )

    upstream_evidence = None
    if args.reference_upstream_log or args.candidate_upstream_log:
        try:
            if not (args.reference_upstream_log and args.candidate_upstream_log):
                raise ValueError("both --reference-upstream-log and --candidate-upstream-log are required")
            ref_log = _load_upstream_log(args.reference_upstream_log)
            cand_log = _load_upstream_log(args.candidate_upstream_log)
            upstream_evidence = {"reference": ref_log, "candidate": cand_log}
            if ref_log == cand_log:
                rec.check(
                    "diff.upstream_calls_identical",
                    True,
                    f"both backends sent the same {len(ref_log)} upstream request(s)",
                    gate="G9",
                    evidence={"count": len(ref_log)},
                )
            else:
                mismatch = None
                for index in range(max(len(ref_log), len(cand_log))):
                    ref_item = ref_log[index] if index < len(ref_log) else None
                    cand_item = cand_log[index] if index < len(cand_log) else None
                    if ref_item != cand_item:
                        mismatch = {"index": index, "reference": ref_item, "candidate": cand_item}
                        break
                rec.check(
                    "diff.upstream_calls_identical",
                    False,
                    f"upstream calls differ: reference={len(ref_log)} candidate={len(cand_log)} first={mismatch}",
                    gate="G9",
                    evidence=mismatch,
                )
        except (OSError, ValueError) as exc:
            rec.check("diff.upstream_calls_identical", False, str(exc), gate="G9")

    extra = {
        "profile": args.profile,
        "credentials_profile": args.profile,
        "declared_manifest": str(args.declared) if args.declared else None,
        "reference_url": args.reference_base,
        "candidate_url": args.candidate_base,
        "requests_source": str(args.requests),
        "normalize_extension_applied": applied,
        "selected_request_count": len(selected),
        "excluded_requests": excluded,
        "approved_differences": approved_differences,
        "differential_summary": report.get("summary"),
        "differential_results": results,
        "upstream_logs": upstream_evidence,
        "disclaimer": "Both URLs must point only at disposable databases prepared from the same fixture copy.",
    }
    return rec.finish(json_out=args.json_out, extra=extra)


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
