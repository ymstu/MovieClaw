#!/usr/bin/env python3
"""M1 live differential verification: Python v0.54 reference vs Go candidate.

Reuses ``server/acceptance/differential/diff_harness.py`` (same clients,
normalizer and comparison rules) but expands the M1 request template
``m1_requests.json`` with concrete fixture IDs/GUIDs from ``prepare_fixture.py``
and filters requests to the PR-declared endpoints (or template ``required``
endpoints when no manifest is supplied).

Preconditions (see server/acceptance/m1-verify/README.md):
  * prepare ONE disposable seed DB copy with prepare_fixture.py, then copy that
    prepared DB to separate reference and candidate locations BEFORE starting
    either server, so IDs, stats, fixture timestamps and media paths match;
  * both servers must use the same fixture media directory (read-only for the
    servers), the same config/MASTER_KEY, scheduler disabled, and the same
    language defaults;
  * never point either URL at production data.

Normalization extends ``differential/normalize_rules.json`` only with run-specific
keys observed in M1 (PlaySessionId, instance_id); any other difference is a
failure unless explicitly approved via ``--allow-diff`` with a rationale.

--allow-diff JSON shape::

    {"allow": [
      {"id": "request-id", "path": "$.some.field", "kind": "value",
       "rationale": "coordinator-approved contract difference (issue link)"}
    ]}

Usage:
  python3 verify_differential.py \
      --reference-base http://127.0.0.1:18001 \
      --candidate-base http://127.0.0.1:18002 \
      --fixture-state /tmp/m1/fixture_state.json \
      --repo /path/to/MovieClaw --profile dev-seed \
      [--declared declared.json] [--allow-diff allow.json] [--json-out diff.json]
Exit 0 = zero unexpected differences. Deleted/removed routes are intentionally
NOT compared here (Python still serves some of them); use verify_auth.py and
verify_jellyfin.py for out-of-scope 404 behavior.
"""

from __future__ import annotations

import argparse
import copy
import json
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

ENTITY_FIXED = 0x00
ENTITY_LIBRARY = 0x01
ENTITY_ITEM = 0x02
ENTITY_MEDIA_SOURCE = 0x05
FIXED_USER = 1
MP4_BYTES = bytes(range(256)) * 64
STRM_URL = "https://pan.example.com/a.mkv"

NORMALIZE_EXTENSIONS = {
    "opaque_id_keys": {
        "PlaySessionId": "random 32-hex id generated per PlaybackInfo response",
        "instance_id": "same underlying jellyfin.compat.server_id as server_id (runtime-generated if unset)",
    }
}


def pack_guid(kind: int, entity_id: int = 0) -> str:
    raw = (
        b"MC"
        + bytes([kind, 0])
        + int(entity_id).to_bytes(8, "big")
        + (0).to_bytes(2, "big")
        + (0).to_bytes(2, "big")
    )
    return raw.hex()


def build_placeholders(state: dict) -> dict[str, object]:
    playable = state.get("playable") or {}
    strm = state.get("strm") or {}
    library_id = int(state.get("library_id") or 0)
    playable_iid = int(playable.get("media_item_id") or 0)
    playable_fid = int(playable.get("file_id") or 0)
    strm_iid = int(strm.get("media_item_id") or 0)
    strm_fid = int(strm.get("file_id") or 0)
    return {
        "library_id": library_id,
        "library_guid": pack_guid(ENTITY_LIBRARY, library_id) if library_id else "",
        "playable_item_id": playable_iid,
        "playable_file_id": playable_fid,
        "playable_item_guid": pack_guid(ENTITY_ITEM, playable_iid) if playable_iid else "",
        "playable_source_guid": pack_guid(ENTITY_MEDIA_SOURCE, playable_fid) if playable_fid else "",
        "strm_item_id": strm_iid,
        "strm_file_id": strm_fid,
        "strm_item_guid": pack_guid(ENTITY_ITEM, strm_iid) if strm_iid else "",
        "strm_source_guid": pack_guid(ENTITY_MEDIA_SOURCE, strm_fid) if strm_fid else "",
        "admin_user_guid": pack_guid(ENTITY_FIXED, FIXED_USER),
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
        raise ValueError("m1_requests.json: missing requests list")
    declared = declared_keys(manifest) if manifest and manifest.get("declared") else set()
    selected: list[dict] = []
    excluded: list[dict] = []
    seen: set[str] = set()
    for entry in entries:
        if not isinstance(entry, dict):
            raise ValueError("m1_requests.json: non-object request entry")
        rid = entry.get("id")
        if not isinstance(rid, str) or not rid:
            raise ValueError("m1_requests.json: request missing id")
        if rid in seen:
            raise ValueError(f"m1_requests.json: duplicate id {rid!r}")
        seen.add(rid)
        kind = str(entry.get("template_kind", "api")).lower()
        method = str(entry.get("template_method", entry.get("method", "GET"))).upper()
        template_path = str(entry.get("template_path", entry.get("path", "/")))
        group = str(entry.get("template_group", "required"))
        if declared:
            in_scope = (kind, method, template_path) in declared
        else:
            in_scope = group == "required"
        if not in_scope:
            excluded.append({"id": rid, "kind": kind, "method": method, "path": template_path, "group": group})
            continue
        expanded = expand_value(copy.deepcopy(entry), placeholders)
        for internal in ("template_kind", "template_method", "template_path", "template_group"):
            expanded.pop(internal, None)
        expanded["profiles"] = ["m1"]
        if kind == "jellyfin" and expanded.get("path") == "/Users/Me":
            # Harness sends X-Emby-Token for auth=jellyfin; both backends share the
            # same admin login performed by TargetClient._jellyfin_token().
            pass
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
    applied = {}
    for key, additions in NORMALIZE_EXTENSIONS.items():
        current = merged.get(key)
        if current is None:
            current = []
            merged[key] = current
        if isinstance(current, dict):
            # placeholder_keys style dict is not used for these lists
            raise ValueError(f"unexpected normalize key shape for {key}")
        existing = set(current)
        added = []
        for item in additions:
            if item not in existing:
                current.append(item)
                existing.add(item)
                added.append(item)
        if added:
            applied[key] = added
    notes = merged.get("notes")
    if isinstance(notes, list):
        notes.append(
            "M1 extension (verify_differential.py): PlaySessionId and instance_id are "
            "run-specific/opaque (same class as server_id/session_id) and normalized to '<opaque-id>'."
        )
    else:
        merged["notes"] = [
            "M1 extension (verify_differential.py): PlaySessionId and instance_id are normalized as opaque ids."
        ]
    return merged, applied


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
    parser.add_argument("--requests", type=Path, default=HERE / "m1_requests.json")
    parser.add_argument("--normalize", type=Path, default=None,
                        help="override base normalize_rules.json (default: repo's differential/normalize_rules.json)")
    parser.add_argument("--allow-diff", type=Path, default=None,
                        help="JSON list of explicitly approved differences with rationales")
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--include-bodies", action="store_true",
                        help="keep raw response bodies in the JSON report (debugging only)")
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    repo = args.repo.resolve()
    creds = credentials(args)
    template = load_json(HERE / "declared_endpoints.json")
    manifest = load_declared(args.declared) if args.declared else {}
    rec = Recorder("M1 differential verification")
    requests_doc = load_json(args.requests)
    normalize_path = args.normalize or (repo / "server/acceptance/differential/normalize_rules.json")
    normalize_doc = load_json(normalize_path)

    state = load_json(args.fixture_state)
    playable = state.get("playable") or {}
    strm = state.get("strm") or {}
    playable_path = str(playable.get("path") or "")
    strm_path = str(strm.get("path") or "")
    fixture_ok = (
        int(state.get("library_id") or 0) > 0
        and int(playable.get("media_item_id") or 0) > 0
        and int(playable.get("file_id") or 0) > 0
        and int(strm.get("media_item_id") or 0) > 0
        and int(strm.get("file_id") or 0) > 0
        and Path(playable_path).is_file()
        and Path(playable_path).read_bytes() == MP4_BYTES
        and Path(strm_path).is_file()
        and Path(strm_path).read_text(encoding="utf-8").strip() == STRM_URL
    )
    rec.check(
        "diff.fixture_state_valid",
        fixture_ok,
        f"state={state!r} playable_ok={Path(playable_path).is_file()} strm_ok={Path(strm_path).is_file()}",
        gate="G8",
    )
    if not fixture_ok:
        return rec.finish(json_out=args.json_out)

    allow: dict[tuple[str, str], list[dict]] = {}
    try:
        allow = load_allow(args.allow_diff)
        if args.allow_diff:
            rec.check("diff.allow_diff_valid", True, f"{len(allow)} approved (id, path) rule(s)", gate="G8")
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        rec.check("diff.allow_diff_valid", False, str(exc), gate="G8")
        return rec.finish(json_out=args.json_out)

    placeholders = build_placeholders(state)
    selected, excluded = expand_requests(requests_doc, placeholders, manifest)
    rec.check(
        "diff.request_scope_nonempty",
        bool(selected),
        f"selected={len(selected)} excluded={len(excluded)} declared={bool(manifest and manifest.get('declared'))}",
        gate="G8",
        evidence={"selected": [r["id"] for r in selected], "excluded": excluded},
    )
    if not selected:
        return rec.finish(json_out=args.json_out, extra={"excluded_requests": excluded})

    merged_normalize, applied = merge_normalize(normalize_doc)
    with tempfile.TemporaryDirectory(prefix="m1-diff-") as temp_dir_str:
        temp_dir = Path(temp_dir_str)
        generated_requests = temp_dir / "requests.json"
        generated_normalize = temp_dir / "normalize.json"
        generated_requests.write_text(
            json.dumps({"schema_version": 1, "profile": "m1", "requests": selected},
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
            profile="m1",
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
        gate="G8",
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
                gate="G8",
                evidence=evidence,
            )
        else:
            detail = "identical after normalization"
            if approved_here:
                detail = f"matched with {len(approved_here)} approved difference(s)"
            rec.check(f"diff.{rid}", True, detail, gate="G8", evidence=evidence)

    rec.check(
        "diff.zero_unexpected_differences",
        unexpected_total == 0,
        f"unexpected_differences={unexpected_total} approved={len(approved_differences)} "
        f"requests={len(results)}",
        gate="G8",
        evidence={
            "unexpected_differences": unexpected_total,
            "approved_differences": len(approved_differences),
            "summary": report.get("summary"),
        },
    )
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
        "disclaimer": "Both URLs must point only at disposable databases prepared from the same fixture copy.",
    }
    return rec.finish(json_out=args.json_out, extra=extra)


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
