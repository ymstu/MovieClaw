#!/usr/bin/env python3
"""Black-box Jellyfin compatibility probe (stdlib only).

Validates the Jellyfin matrix against a running, disposable backend:

* public routes work without a device token and keep their contract shapes;
* every ``device_token`` route answers 401 with an empty body when anonymous
  (not 404/405/500);
* optional token suite logs in through ``/Users/AuthenticateByName`` and checks
  all six token locations, invalid-token rejection, and re-login revoking the
  previous token for the same DeviceId.

Both mount prefixes from the matrix (root and ``/emby``) are probed.
"""

from __future__ import annotations

import argparse
import json
import sys
import urllib.parse
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

from route_auth_guard import load_json  # noqa: E402
from route_auth_probe import HttpSession  # noqa: E402

JF_DUMMIES = {
    "{item_id}": "1",
    "{image_type}": "Primary",
    "{image_index}": "0",
    "{display_preferences_id}": "usersettings",
    "{series_id}": "1",
    "{user_id}": "1",
    "{media_source_id}": "1",
    "{stream_index}": "0",
    "{container}": "mkv",
    "{fmt}": "jpeg",
    "{width}": "300",
    "{name}": "acceptance",
    "{start_ticks}": "0",
    "{index}": "0",
}
IDENTITY_TEMPLATE = (
    'MediaBrowser Client="Acceptance", Device="Probe", '
    'DeviceId="{device_id}", Version="1.0"'
)
TOKEN_HEADER = 'MediaBrowser Token="{token}"'


def fill_jf_path(path: str) -> str:
    url = path
    for placeholder, dummy in JF_DUMMIES.items():
        url = url.replace(placeholder, dummy)
    if "{" in url or "}" in url:
        raise ValueError(f"unfilled Jellyfin path placeholder: {path!r} -> {url!r}")
    return url


def _header(headers: dict[str, str], name: str) -> str:
    lowered = name.lower()
    for key, value in headers.items():
        if key.lower() == lowered:
            return value
    return ""


def _json_body(body: bytes):
    try:
        return json.loads(body.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError):
        return None


def check_public_route(method: str, path: str, status: int, headers: dict[str, str], body: bytes) -> list[str]:
    problems: list[str] = []
    data = _json_body(body)
    if path == "/System/Info/Public":
        if status != 200:
            problems.append(f"expected 200, got {status}")
        elif not isinstance(data, dict):
            problems.append("response is not a JSON object")
        else:
            required = {
                "LocalAddress", "ServerName", "Version", "ProductName",
                "OperatingSystem", "Id", "StartupWizardCompleted",
            }
            missing = sorted(required - set(data))
            if missing:
                problems.append(f"missing keys {missing}")
            if data.get("ProductName") != "Jellyfin Server":
                problems.append(f"ProductName={data.get('ProductName')!r}")
            if data.get("StartupWizardCompleted") is not True:
                problems.append("StartupWizardCompleted must be true")
    elif path == "/System/Ping":
        if status != 200:
            problems.append(f"expected 200, got {status}")
        elif data != "Jellyfin Server":
            problems.append(f"expected JSON string 'Jellyfin Server', got {data!r}")
    elif path == "/QuickConnect/Enabled":
        if status != 200:
            problems.append(f"expected 200, got {status}")
        elif data is not False:
            problems.append(f"expected false, got {data!r}")
    elif path == "/Branding/Configuration":
        if status != 200:
            problems.append(f"expected 200, got {status}")
        elif data != {"SplashscreenEnabled": False}:
            problems.append(f"unexpected body {data!r}")
    elif path in ("/Branding/Css", "/Branding/Css.css"):
        if status != 200:
            problems.append(f"expected 200, got {status}")
        content_type = _header(headers, "Content-Type")
        if not content_type.lower().startswith("text/css"):
            problems.append(f"Content-Type={content_type!r}, expected text/css")
    elif path == "/Users/Public":
        if status != 200:
            problems.append(f"expected 200, got {status}")
        elif not isinstance(data, list):
            problems.append("expected JSON array")
        elif len(data) == 0:
            problems.append("seeded DB should expose at least the admin user")
    elif path == "/Users/AuthenticateByName":
        if status not in (400, 401, 422):
            problems.append(f"expected 400/401/422 for invalid credentials, got {status}")
    elif "/Images/" in path:
        if status in (401, 403, 500):
            problems.append(f"public image route must not return {status}")
        if status not in (200, 304, 400, 404):
            problems.append(f"unexpected image status {status}")
    else:
        if status != 200:
            problems.append(f"expected 200, got {status}")
    return problems


def probe_public(session: HttpSession, routes: list[dict], mount: str) -> dict:
    checks: list[dict] = []
    failures: list[dict] = []
    for route in routes:
        if route.get("auth") != "public":
            continue
        method = route["method"].upper()
        template = route["path"]
        url = mount + fill_jf_path(template)
        headers = {}
        body = None
        if template == "/Users/AuthenticateByName":
            headers = {
                "Authorization": IDENTITY_TEMPLATE.format(device_id="acceptance-public-probe")
            }
            body = b"{}"
        try:
            status, raw, resp_headers = session.request(
                method, url, body=body, headers=headers, use_cookies=False
            )
        except Exception as exc:
            failures.append({
                "method": method, "path": template, "mount": mount,
                "error": f"request failed: {exc}",
            })
            continue
        problems = check_public_route(method, template, status, resp_headers, raw)
        checks.append({"method": method, "path": template, "status": status})
        if problems:
            failures.append({
                "method": method, "path": template, "mount": mount,
                "status": status, "reasons": problems,
            })
    return {
        "suite": "public",
        "mount": mount,
        "checked": len(checks),
        "checks": checks,
        "failures": failures,
        "ok": not failures and bool(checks),
    }


def probe_protected_anonymous(session: HttpSession, routes: list[dict], mount: str) -> dict:
    failures: list[dict] = []
    checked = 0
    for route in routes:
        if route.get("auth") == "public":
            continue
        method = route["method"].upper()
        template = route["path"]
        url = mount + fill_jf_path(template)
        try:
            status, raw, _headers = session.request(method, url, use_cookies=False)
        except Exception as exc:
            failures.append({
                "method": method, "path": template, "mount": mount,
                "error": f"request failed: {exc}",
            })
            continue
        checked += 1
        if status != 401:
            failures.append({
                "method": method, "path": template, "mount": mount, "url": url,
                "status": status, "expected": 401,
                "reason": "device-token route is reachable without a token",
            })
        elif raw != b"":
            failures.append({
                "method": method, "path": template, "mount": mount, "url": url,
                "status": status,
                "reason": f"401 body must be empty (Jellyfin auth pipeline), got {raw[:80]!r}",
            })
    return {
        "suite": "protected-anonymous",
        "mount": mount,
        "checked": checked,
        "failures": failures,
        "ok": not failures and checked > 0,
    }


def _jf_login(
    session: HttpSession,
    mount: str,
    username: str,
    password: str,
    device_id: str,
) -> tuple[int, dict | list | None, bytes]:
    body = json.dumps({"Username": username, "Pw": password}).encode("utf-8")
    headers = {"Authorization": IDENTITY_TEMPLATE.format(device_id=device_id)}
    status, raw, _resp_headers = session.request(
        "POST", mount + "/Users/AuthenticateByName", body=body, headers=headers, use_cookies=False
    )
    return status, _json_body(raw), raw


def probe_token(
    session: HttpSession,
    mount: str,
    *,
    username: str = "admin",
    password: str = "s3cret-pass",
) -> dict:
    failures: list[dict] = []
    checks: list[dict] = []
    device_id = f"acceptance-jf-probe-{mount.replace('/', 'root') or 'root'}"
    try:
        status, data, raw = _jf_login(session, mount, username, password, device_id)
    except Exception as exc:
        return {
            "suite": "token", "mount": mount,
            "failures": [{"error": f"login request failed: {exc}"}], "ok": False,
        }
    if status != 200 or not isinstance(data, dict) or not data.get("AccessToken"):
        failures.append({
            "error": "Jellyfin login failed",
            "status": status,
            "body": raw.decode("utf-8", errors="replace")[:300],
        })
        return {"suite": "token", "mount": mount, "failures": failures, "ok": False}
    token = str(data["AccessToken"])
    if set(data) != {"User", "SessionInfo", "AccessToken", "ServerId"}:
        failures.append({"error": f"login response keys {sorted(data)} != expected"})
    if len(token) != 32:
        failures.append({"error": f"AccessToken length {len(token)} != 32"})

    token_variants = [
        ("Authorization", {"Authorization": TOKEN_HEADER.format(token=token)}, ""),
        ("X-Emby-Authorization", {"X-Emby-Authorization": TOKEN_HEADER.format(token=token)}, ""),
        ("X-Emby-Token", {"X-Emby-Token": token}, ""),
        ("X-MediaBrowser-Token", {"X-MediaBrowser-Token": token}, ""),
        ("ApiKey", {}, "?ApiKey=" + urllib.parse.quote(token, safe="")),
        ("api_key", {}, "?api_key=" + urllib.parse.quote(token, safe="")),
    ]
    for label, headers, query in token_variants:
        try:
            st, body, _ = session.request(
                "GET", mount + "/Users/Me" + query, headers=headers, use_cookies=False
            )
        except Exception as exc:
            failures.append({"location": label, "error": f"request failed: {exc}"})
            continue
        parsed = _json_body(body)
        checks.append({"location": label, "status": st})
        if st != 200:
            failures.append({
                "location": label, "status": st, "expected": 200,
                "reason": "token position rejected on /Users/Me",
            })
        elif not isinstance(parsed, dict) or parsed.get("Name") != username:
            failures.append({
                "location": label, "status": st,
                "reason": f"unexpected /Users/Me body: {parsed!r}"[:200],
            })

    # Invalid token must be rejected in all six positions as 401.
    bad = "0" * 32
    bad_variants = [
        ("Authorization", {"Authorization": TOKEN_HEADER.format(token=bad)}, ""),
        ("X-Emby-Authorization", {"X-Emby-Authorization": TOKEN_HEADER.format(token=bad)}, ""),
        ("X-Emby-Token", {"X-Emby-Token": bad}, ""),
        ("X-MediaBrowser-Token", {"X-MediaBrowser-Token": bad}, ""),
        ("ApiKey", {}, "?ApiKey=" + bad),
        ("api_key", {}, "?api_key=" + bad),
    ]
    for label, headers, query in bad_variants:
        st, body, _ = session.request(
            "GET", mount + "/Users/Me" + query, headers=headers, use_cookies=False
        )
        checks.append({"location": f"invalid:{label}", "status": st})
        if st != 401 or body != b"":
            failures.append({
                "location": f"invalid:{label}", "status": st,
                "reason": "invalid token must yield empty 401",
            })

    # Item listing through a token position must succeed and return a query result.
    st, body, _ = session.request(
        "GET", mount + "/Items?ApiKey=" + token, use_cookies=False
    )
    parsed = _json_body(body)
    checks.append({"location": "Items", "status": st})
    if st != 200 or not isinstance(parsed, dict) or not isinstance(parsed.get("Items"), list):
        failures.append({
            "location": "Items", "status": st,
            "reason": "GET /Items with token should return a QueryResult with Items list",
        })

    # Re-login with the same DeviceId revokes the previous token.
    st2, data2, raw2 = _jf_login(session, mount, username, password, device_id)
    if st2 != 200 or not isinstance(data2, dict) or not data2.get("AccessToken"):
        failures.append({
            "location": "relogin", "status": st2,
            "reason": raw2.decode("utf-8", errors="replace")[:200],
        })
    else:
        token2 = str(data2["AccessToken"])
        if token2 == token:
            failures.append({"location": "relogin", "reason": "re-login reused the same token"})
        st_old, _b, _h = session.request(
            "GET", mount + "/Users/Me", headers={"X-Emby-Token": token}, use_cookies=False
        )
        if st_old != 401:
            failures.append({
                "location": "relogin-old", "status": st_old,
                "reason": "previous token must be revoked after same-device re-login",
            })
        st_new, _b, _h = session.request(
            "GET", mount + "/Users/Me", headers={"X-Emby-Token": token2}, use_cookies=False
        )
        if st_new != 200:
            failures.append({
                "location": "relogin-new", "status": st_new,
                "reason": "new token should be accepted",
            })
        checks.append({"location": "relogin", "status": st2})

    return {
        "suite": "token",
        "mount": mount,
        "checks": checks,
        "failures": failures,
        "ok": not failures,
    }


def build_report(
    base_url: str,
    matrix_path: Path,
    *,
    mounts: list[str] | None = None,
    suites: list[str] | None = None,
    username: str = "admin",
    password: str = "s3cret-pass",
    timeout: float = 30.0,
) -> dict:
    matrix = load_json(matrix_path)
    routes = matrix.get("routes") or []
    available_mounts = (matrix.get("mount") or {}).get("prefixes") or [""]
    selected_mounts = available_mounts if mounts is None else mounts
    selected_suites = ["public", "protected", "token"] if suites is None else suites
    session = HttpSession(base_url, timeout=timeout)
    results: list[dict] = []
    for mount in selected_mounts:
        if "public" in selected_suites:
            results.append(probe_public(session, routes, mount))
        if "protected" in selected_suites:
            results.append(probe_protected_anonymous(session, routes, mount))
        if "token" in selected_suites:
            results.append(probe_token(session, mount, username=username, password=password))
    return {
        "base_url": base_url,
        "mounts": selected_mounts,
        "suites": results,
        "ok": all(r["ok"] for r in results) and bool(results),
        "disclaimer": "Token suite writes a JellyfinDevice row; run only against a disposable seed DB.",
    }


def _parse_mounts(value: str, matrix_path: Path) -> list[str]:
    if value == "both":
        matrix = load_json(matrix_path)
        return (matrix.get("mount") or {}).get("prefixes") or ["", "/emby"]
    if value == "root":
        return [""]
    if value == "emby":
        return ["/emby"]
    return [value]


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True, help="e.g. http://127.0.0.1:18000")
    parser.add_argument(
        "--matrix",
        type=Path,
        default=Path("server/acceptance/matrices/jellyfin_matrix.json"),
    )
    parser.add_argument("--mount", default="both", help="root | emby | both | custom prefix")
    parser.add_argument(
        "--suite",
        choices=("public", "protected", "token", "all"),
        default="all",
    )
    parser.add_argument("--jellyfin-user", default="admin")
    parser.add_argument("--jellyfin-password", default="s3cret-pass")
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args(argv)

    suites = ["public", "protected", "token"] if args.suite == "all" else [args.suite]
    try:
        mounts = _parse_mounts(args.mount, args.matrix)
        report = build_report(
            args.base_url, args.matrix, mounts=mounts, suites=suites,
            username=args.jellyfin_user, password=args.jellyfin_password,
            timeout=args.timeout,
        )
    except (OSError, json.JSONDecodeError, ValueError) as exc:
        print(f"jellyfin_probe: {exc}", file=sys.stderr)
        return 2

    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        print(f"jellyfin_probe: {'PASS' if report['ok'] else 'FAIL'} base_url={report['base_url']}")
        for suite in report["suites"]:
            print(
                f"  [{suite.get('mount', '') or '/'}] {suite['suite']}: "
                f"{'PASS' if suite['ok'] else 'FAIL'} "
                f"checked={suite.get('checked', len(suite.get('checks', [])))} "
                f"failures={len(suite['failures'])}"
            )
            for failure in suite["failures"][:20]:
                print(f"    FAIL {failure}")
            if len(suite["failures"]) > 20:
                print(f"    ... {len(suite['failures']) - 20} more")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
