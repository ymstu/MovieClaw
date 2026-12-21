#!/usr/bin/env python3
"""Black-box auth/removal probe for the MovieClaw Go rewrite (stdlib only).

Sends real HTTP requests to a running, disposable backend seeded according to
``fixtures/seed_manifest.json`` (admin + default-capability member ``family``).

Suites
------
anonymous : every non-public spec operation must answer 401.
member    : with the default-capability member cookie, operations outside the
            member allowlist must answer 401/403, and operations inside it must
            NOT answer 401/403 (404/422 means auth+authz passed).
removed   : removed NER/ASR/PP-OCR/plugin candidate routes must answer 404.

The member scan re-logs in after session-invalidating routes, mirroring
``tests/api/test_member_auth.py``. It sends empty bodies for mutating methods;
these routes mostly fail validation with 4xx. Run ONLY against a disposable
seeded database, never production.
"""

from __future__ import annotations

import argparse
import http.cookiejar
import json
import sys
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

from route_auth_guard import HTTP_METHODS, PLACEHOLDER_RE, load_json, spec_operations  # noqa: E402

SIGN_OUT_ROUTES = {
    ("POST", "/api/v1/auth/logout"),
    ("DELETE", "/api/v1/auth/devices/current"),
    ("DELETE", "/api/v1/auth/accounts/{username}"),
}


def fill_path(path: str, dummies: dict, strict: bool = True) -> str:
    url = path
    for placeholder, dummy in dummies.items():
        url = url.replace(placeholder, str(dummy))
    if strict and PLACEHOLDER_RE.search(url):
        raise ValueError(f"unfilled path placeholder in {path!r}: {url!r}")
    return url


class HttpSession:
    """Small urllib wrapper with a cookie jar and no external dependencies."""

    def __init__(self, base_url: str, timeout: float = 30.0, accept_language: str = "zh-Hans"):
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.accept_language = accept_language
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def request(
        self,
        method: str,
        path: str,
        *,
        body: bytes | None = None,
        headers: dict[str, str] | None = None,
        use_cookies: bool = True,
    ) -> tuple[int, bytes, dict[str, str]]:
        url = self.base_url + path
        req_headers = {
            "Accept": "application/json",
            "Accept-Language": self.accept_language,
            "User-Agent": "movieclaw-acceptance-probe/1",
        }
        if body is not None:
            req_headers["Content-Type"] = "application/json"
        if headers:
            req_headers.update(headers)
        req = urllib.request.Request(url, data=body, headers=req_headers, method=method.upper())
        opener = self.opener if use_cookies else urllib.request.build_opener()
        try:
            with opener.open(req, timeout=self.timeout) as resp:
                return resp.status, resp.read(), dict(resp.headers.items())
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read(), dict(exc.headers.items())

    def login(self, username: str, password: str, cookie_name: str = "movieclaw_session") -> str:
        payload = json.dumps({"username": username, "password": password}).encode("utf-8")
        self.jar.clear()
        status, body, headers = self.request(
            "POST", "/api/v1/auth/login", body=payload, use_cookies=True
        )
        cookie = None
        for c in self.jar:
            if c.name == cookie_name:
                cookie = c.value
                break
        if cookie is None:
            raw_cookie = headers.get("Set-Cookie") or headers.get("set-cookie") or ""
            for part in raw_cookie.split(";"):
                name, sep, value = part.strip().partition("=")
                if sep and name == cookie_name:
                    cookie = value.strip().strip('"')
                    break
        if status != 200 or not cookie:
            snippet = body.decode("utf-8", errors="replace")[:300]
            raise RuntimeError(
                f"login as {username!r} failed: HTTP {status}, cookie_found={bool(cookie)}, body={snippet}"
            )
        return cookie


def probe_anonymous(
    session: HttpSession,
    spec: dict,
    matrix: dict,
    *,
    timeout: float = 30.0,
) -> dict:
    ops = spec_operations(spec)
    public = {(r["method"].upper(), r["path"]) for r in matrix.get("public_allowlist", [])}
    dummies = matrix.get("path_dummies") or {}
    failures: list[dict] = []
    warnings: list[str] = []
    checked = 0
    skipped_public = 0
    for method, path in sorted(ops):
        if (method, path) in public:
            skipped_public += 1
            continue
        try:
            url = fill_path(path, dummies)
        except ValueError as exc:
            failures.append({"method": method, "path": path, "error": str(exc)})
            continue
        try:
            status, _body, _headers = session.request(method, url, use_cookies=False)
        except Exception as exc:  # connection issues should fail the check, not crash
            failures.append({"method": method, "path": path, "error": f"request failed: {exc}"})
            continue
        checked += 1
        if status != 401:
            failures.append({
                "method": method,
                "path": path,
                "url": url,
                "status": status,
                "expected": 401,
                "reason": "route not protected by session/token auth",
            })
    if checked == 0:
        failures.append({"error": "anonymous suite checked zero routes; spec/matrix enumeration failed"})
    return {
        "suite": "anonymous",
        "checked": checked,
        "skipped_public": skipped_public,
        "failures": failures,
        "warnings": warnings,
        "ok": not failures,
        "timeout": timeout,
    }


def probe_member(
    session: HttpSession,
    spec: dict,
    matrix: dict,
    *,
    username: str = "family",
    password: str = "family-pass-1",
    cookie_name: str = "movieclaw_session",
    timeout: float = 30.0,
) -> dict:
    ops = spec_operations(spec)
    allow = {(r["method"].upper(), r["path"]) for r in matrix.get("member_allowlist", [])}
    dummies = matrix.get("path_dummies") or {}
    failures: list[dict] = []
    warnings: list[str] = []
    checked = 0
    relogins = 0
    try:
        cookie = session.login(username, password, cookie_name)
    except Exception as exc:
        return {
            "suite": "member",
            "checked": 0,
            "failures": [{"error": str(exc)}],
            "warnings": [],
            "ok": False,
            "timeout": timeout,
        }
    for method, path in sorted(ops):
        try:
            url = fill_path(path, dummies)
        except ValueError as exc:
            failures.append({"method": method, "path": path, "error": str(exc)})
            continue
        headers = {"Cookie": f"{cookie_name}={cookie}"}
        try:
            status, _body, _headers = session.request(method, url, headers=headers, use_cookies=False)
        except Exception as exc:
            failures.append({"method": method, "path": path, "error": f"request failed: {exc}"})
            continue
        checked += 1
        if (method, path) in SIGN_OUT_ROUTES:
            try:
                cookie = session.login(username, password, cookie_name)
                relogins += 1
            except Exception as exc:
                failures.append({
                    "method": method,
                    "path": path,
                    "error": f"re-login after session-invalidating route failed: {exc}",
                })
                break
        allowed = (method, path) in allow
        if allowed and status in (401, 403):
            failures.append({
                "method": method,
                "path": path,
                "url": url,
                "status": status,
                "reason": "member allowlist route rejected (401/403); remove from allowlist or fix authz",
            })
        elif not allowed and status not in (401, 403):
            failures.append({
                "method": method,
                "path": path,
                "url": url,
                "status": status,
                "reason": "member overreach: expected 401/403 outside member allowlist",
            })
    if checked == 0:
        failures.append({"error": "member suite checked zero routes"})
    return {
        "suite": "member",
        "checked": checked,
        "relogins": relogins,
        "failures": failures,
        "warnings": warnings,
        "ok": not failures,
        "timeout": timeout,
    }


def probe_removed(
    session: HttpSession,
    removed: dict,
    matrix: dict,
    *,
    timeout: float = 30.0,
) -> dict:
    dummies = matrix.get("path_dummies") or {}
    routes = list((removed.get("api") or {}).get("routes") or [])
    plugins = removed.get("plugins") or {}
    routes.extend(plugins.get("strict_removed_routes") or [])
    failures: list[dict] = []
    checked = 0
    for route in routes:
        method = str(route.get("method", "GET")).upper()
        path = str(route.get("path", ""))
        url = fill_path(path, dummies, strict=False)
        try:
            status, _body, _headers = session.request(method, url, use_cookies=False)
        except Exception as exc:
            failures.append({"method": method, "path": path, "error": f"request failed: {exc}"})
            continue
        checked += 1
        if status != 404:
            failures.append({
                "method": method,
                "path": path,
                "url": url,
                "status": status,
                "expected": 404,
                "feature": route.get("feature"),
                "operationId": route.get("operationId"),
                "reason": "removed feature route is still reachable",
            })
    if checked == 0:
        failures.append({"error": "removed suite found zero routes in removed_features.json"})
    return {
        "suite": "removed",
        "checked": checked,
        "failures": failures,
        "warnings": [],
        "ok": not failures,
        "timeout": timeout,
    }


def build_report(
    base_url: str,
    suits: list[str],
    spec_path: Path,
    matrix_path: Path,
    removed_path: Path,
    *,
    member_user: str = "family",
    member_password: str = "family-pass-1",
    cookie_name: str = "movieclaw_session",
    timeout: float = 30.0,
) -> dict:
    spec = load_json(spec_path)
    matrix = load_json(matrix_path)
    removed = load_json(removed_path) if "removed" in suits else {}
    session = HttpSession(base_url, timeout=timeout)
    results: list[dict] = []
    for suite in suits:
        if suite == "anonymous":
            results.append(probe_anonymous(session, spec, matrix, timeout=timeout))
        elif suite == "member":
            results.append(probe_member(
                session, spec, matrix, username=member_user, password=member_password,
                cookie_name=cookie_name, timeout=timeout,
            ))
        elif suite == "removed":
            results.append(probe_removed(session, removed, matrix, timeout=timeout))
        else:
            raise ValueError(f"unknown suite: {suite}")
    return {
        "base_url": base_url,
        "suites": results,
        "ok": all(r["ok"] for r in results),
        "disclaimer": "Run only against a disposable seeded acceptance database.",
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True, help="e.g. http://127.0.0.1:18000")
    parser.add_argument(
        "--suite",
        choices=("anonymous", "member", "removed", "all"),
        default="all",
    )
    parser.add_argument("--spec", type=Path, default=Path("server/contracts/openapi.json"))
    parser.add_argument(
        "--matrix", type=Path, default=Path("server/acceptance/matrices/auth_matrix.json")
    )
    parser.add_argument(
        "--removed", type=Path, default=Path("server/acceptance/matrices/removed_features.json")
    )
    parser.add_argument("--member-user", default="family")
    parser.add_argument("--member-password", default="family-pass-1")
    parser.add_argument("--cookie-name", default="movieclaw_session")
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    suits = ["anonymous", "member", "removed"] if args.suite == "all" else [args.suite]
    try:
        report = build_report(
            args.base_url, suits, args.spec, args.matrix, args.removed,
            member_user=args.member_user, member_password=args.member_password,
            cookie_name=args.cookie_name, timeout=args.timeout,
        )
    except (OSError, json.JSONDecodeError, ValueError, RuntimeError) as exc:
        print(f"route_auth_probe: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        print(f"route_auth_probe: {'PASS' if report['ok'] else 'FAIL'} base_url={report['base_url']}")
        for suite in report["suites"]:
            print(
                f"  {suite['suite']}: {'PASS' if suite['ok'] else 'FAIL'} "
                f"checked={suite.get('checked', 0)} failures={len(suite['failures'])}"
            )
            for failure in suite["failures"][:20]:
                print(f"    FAIL {failure}")
            if len(suite["failures"]) > 20:
                print(f"    ... {len(suite['failures']) - 20} more")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
