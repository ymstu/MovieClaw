#!/usr/bin/env python3
"""Independent black-box M0 probe against a running Go compatibility service.

Checks:
  1. GET /health -> 200, JSON status ok, spec_hash == computed hash of frozen
     server/contracts/openapi.json, X-Movieclaw-Spec-Hash header matches.
  2. Anonymous GET /api/v1/libraries -> 401 + unified error envelope
     (success=false, code, message) + spec hash header, JSON content type.
  3. Admin login via Argon2 fixture credentials -> 200 success=true, Set-Cookie;
     /api/v1/auth/me with cookie -> 200 success=true.
  4. Member login via Argon2 fixture credentials -> 200 success=true.
  5. Wrong password -> 4xx unified envelope (no 500).
  6. Authenticated GET /api/v1/libraries -> 200 success=true and seeded library
     ids (1 movie, 2 tv) present in payload.
  7. Removed routes POST /api/v1/app/update/model/check and /apply -> 404
     (authenticated too, not 401/403/501 and no success payload).
  8. Optional --require-jellyfin: GET /System/Info/Public -> 200 with ProductName.

Stdlib only. Only run against a disposable seeded server on 127.0.0.1.
Usage:
  python3 verify_live.py --base http://127.0.0.1:18090 --repo /path/to/MovieClaw \
      [--secrets path/to/secrets_fixtures.json] [--json-out report.json]
"""

from __future__ import annotations

import argparse
import hashlib
import http.cookiejar
import json
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

HARD_REMOVED_ROUTES = [
    ("POST", "/api/v1/app/update/model/check"),
    ("POST", "/api/v1/app/update/model/apply"),
]


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: D401
        return None


class Session:
    def __init__(self, base: str) -> None:
        self.base = base.rstrip("/")
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(
            urllib.request.HTTPCookieProcessor(self.jar), NoRedirect()
        )

    def request(self, method: str, path: str, body: dict | None = None):
        url = self.base + path
        data = None
        headers = {"Accept": "application/json"}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(url, data=data, method=method, headers=headers)
        try:
            with self.opener.open(req, timeout=15) as resp:
                raw = resp.read()
                return resp.status, dict(resp.headers.items()), raw
        except urllib.error.HTTPError as exc:
            raw = exc.read()
            return exc.code, dict(exc.headers.items()), raw
        except Exception as exc:  # noqa: BLE001
            return 0, {}, str(exc).encode("utf-8")


def header(headers: dict, name: str) -> str | None:
    for k, v in headers.items():
        if k.lower() == name.lower():
            return v
    return None


def parse_json(raw: bytes):
    try:
        return json.loads(raw.decode("utf-8"))
    except Exception:  # noqa: BLE001
        return None


def find_ids(node, out: set) -> None:
    if isinstance(node, dict):
        if isinstance(node.get("id"), int):
            out.add(node["id"])
        for v in node.values():
            find_ids(v, out)
    elif isinstance(node, list):
        for v in node:
            find_ids(v, out)


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--base", required=True)
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--secrets", type=Path, default=None)
    parser.add_argument("--admin-user", default=None)
    parser.add_argument("--admin-password", default=None)
    parser.add_argument("--member-user", default=None)
    parser.add_argument("--member-password", default=None)
    parser.add_argument("--require-jellyfin", action="store_true")
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    repo = args.repo.resolve()
    secrets_path = args.secrets or (repo / "server/acceptance/fixtures/secrets_fixtures.json")
    if not secrets_path.exists():
        # fallback to sibling baseline worktree when running pre-merge
        alt = repo.parent / "movieclaw-test-baseline" / "server/acceptance/fixtures/secrets_fixtures.json"
        if alt.exists():
            secrets_path = alt
    if not secrets_path.exists():
        print(json.dumps({"ok": False, "error": f"secrets fixtures not found: {secrets_path}"}))
        return 1
    fixtures = json.loads(secrets_path.read_text(encoding="utf-8"))
    argon = {a["username"]: a for a in fixtures["argon2id"]}
    admin_cred = {
        "username": args.admin_user or argon["admin"]["username"],
        "password": args.admin_password or argon["admin"]["password"],
    }
    member_cred = {
        "username": args.member_user or argon["family"]["username"],
        "password": args.member_password or argon["family"]["password"],
    }

    spec_path = repo / "server/contracts/openapi.json"
    if not spec_path.exists():
        print(json.dumps({"ok": False, "error": f"missing frozen spec: {spec_path}"}))
        return 1
    spec = json.loads(spec_path.read_text(encoding="utf-8"))
    canon = json.dumps(spec, ensure_ascii=False, sort_keys=True, separators=(",", ":")).encode("utf-8")
    expected_hash = hashlib.sha256(canon).hexdigest()[:16]

    checks: list[dict] = []

    def record(name: str, ok: bool, detail: str, evidence=None) -> None:
        checks.append({"name": name, "ok": bool(ok), "detail": detail, "evidence": evidence})

    anon = Session(args.base)

    # 1 health + spec hash
    st, hdrs, raw = anon.request("GET", "/api/v1/health")
    body = parse_json(raw)
    hdr = header(hdrs, "X-Movieclaw-Spec-Hash")
    ok = (
        st == 200 and isinstance(body, dict) and body.get("status") == "ok"
        and body.get("spec_hash") == expected_hash and hdr == expected_hash
    )
    record("health.spec_hash", ok, f"status={st} body.spec_hash={body.get('spec_hash') if isinstance(body,dict) else None} header={hdr} expected={expected_hash}",
           {"status": st, "content_type": header(hdrs, "Content-Type"), "body": body if isinstance(body, dict) else raw[:200].decode("utf-8", "replace")})

    # 2 anonymous libraries -> 401 envelope
    st, hdrs, raw = anon.request("GET", "/api/v1/libraries")
    body = parse_json(raw)
    hdr = header(hdrs, "X-Movieclaw-Spec-Hash")
    ok = (
        st == 401 and isinstance(body, dict) and body.get("success") is False
        and isinstance(body.get("code"), str) and isinstance(body.get("message"), str)
        and hdr == expected_hash
    )
    record("anon.libraries.401_envelope", ok, f"status={st} success={body.get('success') if isinstance(body,dict) else None} code={body.get('code') if isinstance(body,dict) else None} header={hdr}",
           {"status": st, "headers": {k: v for k, v in hdrs.items() if k.lower() in ("content-type", "x-movieclaw-spec-hash")}, "body": body if isinstance(body, dict) else raw[:200].decode("utf-8", "replace")})

    # 3 admin login (Argon2 fixture)
    admin = admin_cred
    admin_sess = Session(args.base)
    st, hdrs, raw = admin_sess.request("POST", "/api/v1/auth/login", {"username": admin["username"], "password": admin["password"]})
    body = parse_json(raw)
    cookies = [c.name for c in admin_sess.jar]
    ok = st == 200 and isinstance(body, dict) and body.get("success") is True and bool(cookies)
    record("auth.admin_login_argon2", ok, f"status={st} success={body.get('success') if isinstance(body,dict) else None} cookies={cookies}",
           {"status": st, "set_cookie": header(hdrs, "Set-Cookie"), "body": body if isinstance(body, dict) else raw[:300].decode("utf-8", "replace")})

    if ok:
        st, hdrs, raw = admin_sess.request("GET", "/api/v1/auth/me")
        body = parse_json(raw)
        ok2 = st == 200 and isinstance(body, dict) and body.get("success") is True
        record("auth.me_with_cookie", ok2, f"status={st} success={body.get('success') if isinstance(body,dict) else None}",
               {"status": st, "body": body if isinstance(body, dict) else raw[:300].decode("utf-8", "replace")})

        # 6 libraries read path
        st, hdrs, raw = admin_sess.request("GET", "/api/v1/libraries")
        body = parse_json(raw)
        ids: set = set()
        find_ids(body, ids)
        ok3 = st == 200 and isinstance(body, dict) and body.get("success") is True and {1, 2}.issubset(ids)
        record("library.read_only_path", ok3, f"status={st} success={body.get('success') if isinstance(body,dict) else None} ids_found={sorted(ids)}",
               {"status": st, "body": body if isinstance(body, dict) else raw[:500].decode("utf-8", "replace")})

    # 4 member login
    member = member_cred
    member_sess = Session(args.base)
    if member:
        st, hdrs, raw = member_sess.request("POST", "/api/v1/auth/login", {"username": member["username"], "password": member["password"]})
        body = parse_json(raw)
        ok = st == 200 and isinstance(body, dict) and body.get("success") is True and bool(member_sess.jar)
        record("auth.member_login_argon2", ok, f"status={st} success={body.get('success') if isinstance(body,dict) else None} cookies={[c.name for c in member_sess.jar]}",
               {"status": st, "body": body if isinstance(body, dict) else raw[:300].decode("utf-8", "replace")})

    # 5 wrong password
    bad = Session(args.base)
    st, hdrs, raw = bad.request("POST", "/api/v1/auth/login", {"username": admin["username"], "password": "definitely-wrong-password"})
    body = parse_json(raw)
    ok = 400 <= st < 500 and isinstance(body, dict) and body.get("success") is False and isinstance(body.get("code"), str)
    record("auth.wrong_password_rejected", ok, f"status={st} success={body.get('success') if isinstance(body,dict) else None} code={body.get('code') if isinstance(body,dict) else None}",
           {"status": st, "body": body if isinstance(body, dict) else raw[:300].decode("utf-8", "replace")})

    # 7 removed routes -> 404
    for method, path in HARD_REMOVED_ROUTES:
        st, hdrs, raw = admin_sess.request(method, path, {})
        body = parse_json(raw)
        leaked = isinstance(body, dict) and body.get("success") is True
        ok = st == 404 and not leaked
        record(f"removed.404 {method} {path}", ok, f"status={st} leaked_success={leaked}",
               {"status": st, "body": raw[:200].decode("utf-8", "replace")})

    # 8 optional Jellyfin public
    if args.require_jellyfin:
        st, hdrs, raw = anon.request("GET", "/System/Info/Public")
        body = parse_json(raw)
        ok = st == 200 and isinstance(body, dict) and bool(body.get("ProductName") or body.get("Version"))
        record("jellyfin.System/Info/Public", ok, f"status={st} body={body if isinstance(body,dict) else raw[:150].decode('utf-8','replace')}",
               {"status": st, "body": body})

    failures = [c for c in checks if not c["ok"]]
    out = {"ok": not failures, "base": args.base, "expected_spec_hash": expected_hash, "checks": checks, "failures": [f"{c['name']}: {c['detail']}" for c in failures]}
    text = json.dumps(out, ensure_ascii=False, indent=2)
    print(text)
    if args.json_out:
        args.json_out.write_text(text + "\n", encoding="utf-8")
    return 0 if out["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
