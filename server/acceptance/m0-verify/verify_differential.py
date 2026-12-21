#!/usr/bin/env python3
"""Differential probe: Python reference service vs Go candidate service.

Sends the same small deterministic request matrix (with both anonymous and
logged-in admin/member sessions, using the Argon2 seed fixtures) to two base
URLs and compares:
  * HTTP status code;
  * JSON top-level envelope shape (success/code/data keys, nested key sets);
  * stable values after normalization (timestamps, random IDs/tokens, cookies,
    signatures, masked secrets, request ids).

Differences are classified:
  * unexpected: status/shape/value mismatch on retained surfaces -> FAIL;
  * expected: listed in --allow-diff (file with list of {"method","path","reason"})
    or on removed routes where Go must 404.

Only run against disposable seeded servers. Stdlib only.
Usage:
  python3 verify_differential.py --py http://127.0.0.1:18081 --go http://127.0.0.1:18090 \
      --repo /path/to/MovieClaw [--allow-diff allow.json] [--json-out report.json]
"""

from __future__ import annotations

import argparse
import json
import re
import sys
import urllib.error
import urllib.request
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from verify_live import Session, header, parse_json  # noqa: E402

VOLATILE_KEY_RE = re.compile(
    r"(?i)^(created_at|updated_at|last_|.*_at|.*_time|timestamp|expires|nonce|.*token.*|.*_id$|id|hash|spec_hash|instance_id|.*session.*|.*secret.*|.*key.*|.*proof.*|request_id|trace_id|message|message_key|error|.*url.*|.*path.*)$"
)
ID_LIKE_RE = re.compile(r"^[0-9a-fA-F-]{16,}$|^[0-9A-HJKMNP-TV-Z]{26}$")

REQUESTS = [
    ("GET", "/api/v1/health", None),
    ("GET", "/api/v1/libraries", None),
    ("GET", "/api/v1/auth/me", None),
    ("GET", "/api/v1/libraries", "admin"),
    ("GET", "/api/v1/auth/me", "admin"),
    ("GET", "/api/v1/libraries", "member"),
    ("GET", "/api/v1/auth/me", "member"),
    ("POST", "/api/v1/app/update/model/check", "admin"),
    ("POST", "/api/v1/app/update/model/apply", "admin"),
]


def normalize(node, key=None):
    if isinstance(node, dict):
        out = {}
        for k in sorted(node):
            if VOLATILE_KEY_RE.match(k):
                out[k] = "<normalized>"
            else:
                out[k] = normalize(node[k], k)
        return out
    if isinstance(node, list):
        return [normalize(v, key) for v in node]
    if isinstance(node, str):
        if ID_LIKE_RE.match(node):
            return "<id>"
        return node
    if isinstance(node, (int, float)) and key == "id":
        return "<id>"
    return node


def shape(node):
    if isinstance(node, dict):
        return {k: shape(v) for k, v in sorted(node.items()) if k not in {"message", "message_key", "request_id"}}
    if isinstance(node, list):
        return [shape(node[0])] if node else []
    return type(node).__name__


def login(base: str, user: str, password: str) -> Session:
    s = Session(base)
    s.request("POST", "/api/v1/auth/login", {"username": user, "password": password})
    return s


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--py", required=True, dest="py_base")
    parser.add_argument("--go", required=True, dest="go_base")
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--secrets", type=Path, default=None)
    parser.add_argument("--admin-user", default=None)
    parser.add_argument("--admin-password", default=None)
    parser.add_argument("--member-user", default=None)
    parser.add_argument("--member-password", default=None)
    parser.add_argument("--allow-diff", type=Path, default=None)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    repo = args.repo.resolve()
    secrets_path = args.secrets or (repo / "server/acceptance/fixtures/secrets_fixtures.json")
    if not secrets_path.exists():
        alt = repo.parent / "movieclaw-test-baseline" / "server/acceptance/fixtures/secrets_fixtures.json"
        if alt.exists():
            secrets_path = alt
    fixtures = json.loads(secrets_path.read_text(encoding="utf-8"))
    argon = {a["username"]: a for a in fixtures["argon2id"]}
    admin_user = args.admin_user or argon["admin"]["username"]
    admin_pass = args.admin_password or argon["admin"]["password"]
    member_user = args.member_user or argon["family"]["username"]
    member_pass = args.member_password or argon["family"]["password"]
    allow = []
    if args.allow_diff and args.allow_diff.exists():
        raw = json.loads(args.allow_diff.read_text(encoding="utf-8"))
        allow = raw.get("expected", raw) if isinstance(raw, dict) else raw

    def sessions(base: str) -> dict:
        return {
            "anon": Session(base),
            "admin": login(base, admin_user, admin_pass),
            "member": login(base, member_user, member_pass),
        }

    py_sessions = sessions(args.py_base)
    go_sessions = sessions(args.go_base)
    results = []
    unexpected = []
    expected = []
    for method, path, role in REQUESTS:
        ps = py_sessions[role or "anon"]
        gs = go_sessions[role or "anon"]
        pst, ph, praw = ps.request(method, path, {} if method == "POST" else None)
        gst, gh, graw = gs.request(method, path, {} if method == "POST" else None)
        pjson, gjson = parse_json(praw), parse_json(graw)
        removed = "/app/update/model/" in path
        entry = {"method": method, "path": path, "role": role or "anon", "py_status": pst, "go_status": gst}
        allowed = any(a.get("method") == method and a.get("path") == path for a in allow if isinstance(a, dict))
        if removed:
            # Python reference unmodified has the route; Go must return 404 without success payload.
            ok = gst == 404 and not (isinstance(gjson, dict) and gjson.get("success") is True)
            entry.update({"ok": ok, "kind": "expected-removed"})
            (expected if ok else unexpected).append(entry)
        else:
            same_status = pst == gst
            same_shape = shape(pjson) == shape(gjson) if pjson is not None and gjson is not None else praw == graw
            same_norm = normalize(pjson) == normalize(gjson) if pjson is not None and gjson is not None else praw == graw
            ok = same_status and same_shape and same_norm
            entry.update({"ok": ok, "same_status": same_status, "same_shape": same_shape, "same_normalized": same_norm,
                          "py_body": normalize(pjson) if pjson is not None else praw[:200].decode("utf-8", "replace"),
                          "go_body": normalize(gjson) if gjson is not None else graw[:200].decode("utf-8", "replace")})
            if not ok and allowed:
                entry["kind"] = "allowed-diff"
                expected.append(entry)
            elif ok:
                results.append(entry)
            else:
                unexpected.append(entry)
        results.append(entry)

    out = {"ok": not unexpected, "compared": len(REQUESTS), "unexpected": unexpected, "expected_or_allowed": expected,
           "results": results}
    text = json.dumps(out, ensure_ascii=False, indent=2)
    print(text)
    if args.json_out:
        args.json_out.write_text(text + "\n", encoding="utf-8")
    return 0 if out["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
