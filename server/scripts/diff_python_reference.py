#!/usr/bin/env python3
"""Differential compatibility probe: Go M0 server vs Python v0.54 reference.

Both servers run against identical copies of a deterministic seeded data
directory. Shared routes must match after normalizing random tokens, device
IDs, timestamps and cookie signatures. Removed routes are checked separately:
the Go server must return a plain 404 and the Python oracle is expected to
still serve them (that delta is recorded, not treated as a failure).

Run from the repository root with the project virtualenv:

    .venv/bin/python server/scripts/diff_python_reference.py
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import hmac
import http.client
import json
import os
import re
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import time
from pathlib import Path

REPO = Path(__file__).resolve().parents[2]
SERVER = REPO / "server"
PYTHON = REPO / ".venv" / "bin" / "python"

SECRET_KEY = "IUIqPc6v3_vsUvsCi08pVl65fgJcwMNylQBTG4ofASI="
ADMIN_PASS = "movieclaw-m0-pass"
MEMBER_PASS = "movieclaw-m0-pass"

IGNORED_HEADERS = {
    "date",
    "server",
    "content-length",
    "connection",
    "keep-alive",
    "transfer-encoding",
}
COMPARED_HEADERS = (
    "content-type",
    "content-language",
    "vary",
    "x-content-type-options",
    "x-frame-options",
    "content-security-policy",
    "referrer-policy",
    "x-movieclaw-spec-hash",
)
ISO_TIME = re.compile(r"^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})?$")
DEVICE_ID = re.compile(r"^ld-\d+$")
SESSION_TOKEN = re.compile(r"mclaw_[A-Za-z0-9_-]+")
COOKIE_EXPIRES = re.compile(r"expires=[^;]+")


def free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def wait_health(port: int, timeout: float = 45.0) -> None:
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
            conn.request("GET", "/api/v1/health")
            resp = conn.getresponse()
            resp.read()
            conn.close()
            if resp.status == 200:
                return
        except Exception as exc:  # noqa: BLE001 - polling startup
            last = exc
        time.sleep(0.2)
    raise RuntimeError(f"server on port {port} did not become healthy: {last}")


def normalize_value(value):
    if isinstance(value, dict):
        out = {}
        for k, v in value.items():
            if k == "id" and isinstance(v, str) and DEVICE_ID.match(v):
                out[k] = "ld-<N>"
            elif k == "device" and isinstance(v, dict):
                out[k] = normalize_value(v)
            elif isinstance(v, str) and ISO_TIME.match(v):
                out[k] = "<TIME>"
            else:
                out[k] = normalize_value(v)
        return out
    if isinstance(value, list):
        return [normalize_value(v) for v in value]
    if isinstance(value, str):
        if DEVICE_ID.match(value):
            return "ld-<N>"
        if ISO_TIME.match(value):
            return "<TIME>"
        return SESSION_TOKEN.sub("mclaw_<TOKEN>", value)
    return value


def normalize_cookie(raw: str) -> str:
    parts = [p.strip() for p in raw.split(";")]
    name, _, value = parts[0].partition("=")
    if name == "movieclaw_session":
        norm_value = "mclaw_<TOKEN>" if value.startswith("mclaw_") else value
    elif name == "movieclaw_accounts":
        norm_value = "<ACCOUNTS>" if value not in ('""', "") else value
    else:
        norm_value = value
    attrs = []
    for part in parts[1:]:
        if part.lower().startswith("expires="):
            attrs.append("expires=<DATE>")
        else:
            attrs.append(part)
    return name + "=" + norm_value + ("; " + "; ".join(attrs) if attrs else "")


def normalize_response(resp: dict) -> dict:
    headers = {}
    for k in COMPARED_HEADERS:
        headers[k] = resp["headers"].get(k)
    body = resp["body"]
    try:
        parsed = json.loads(body)
        body_norm = normalize_value(parsed)
    except json.JSONDecodeError:
        body_norm = body
    return {
        "status": resp["status"],
        "headers": headers,
        "set_cookie": [normalize_cookie(c) for c in resp["set_cookie"]],
        "body": body_norm,
    }


def request(
    port: int,
    method: str,
    path: str,
    body: str | None = None,
    headers: dict | None = None,
    cookies: list[str] | None = None,
) -> dict:
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=30)
    hdrs = dict(headers or {})
    if cookies:
        hdrs["Cookie"] = "; ".join(cookies)
    data = None
    if body is not None:
        data = body.encode()
        hdrs.setdefault("Content-Type", "application/json")
    conn.request(method, path, body=data, headers=hdrs)
    resp = conn.getresponse()
    raw = resp.read().decode()
    headers_out = {k.lower(): v for k, v in resp.getheaders()}
    set_cookie = resp.headers.get_all("Set-Cookie") or []
    conn.close()
    return {
        "status": resp.status,
        "headers": headers_out,
        "set_cookie": set_cookie,
        "body": raw,
    }


def cookie_pairs(set_cookie: list[str]) -> list[str]:
    return [c.split(";", 1)[0] for c in set_cookie]


def find_cookie(set_cookie: list[str], name: str) -> str | None:
    for c in set_cookie:
        pair = c.split(";", 1)[0]
        if pair.startswith(name + "="):
            return pair
    return None


def url_quote_minus(value: bytes) -> str:
    return base64.urlsafe_b64encode(value).rstrip(b"=").decode()


def itsdangerous_sign(secret: str, salt: str, obj: dict) -> str:
    key = hashlib.sha1(salt.encode() + b"signer" + secret.encode()).digest()
    raw = json.dumps(obj, separators=(",", ":"), ensure_ascii=False).encode()
    payload = url_quote_minus(raw)
    sig = url_quote_minus(hmac.new(key, payload.encode(), hashlib.sha1).digest())
    return payload + "." + sig


def session_secret(data_dir: Path) -> str:
    key = (data_dir / ".secret_key").read_text().strip()
    conn = sqlite3.connect(data_dir / "movieclaw.db")
    try:
        row = conn.execute(
            "SELECT value_json FROM app_setting WHERE namespace='auth.session'"
        ).fetchone()
    finally:
        conn.close()
    if not row:
        raise RuntimeError("auth.session setting missing")
    stored = json.loads(row[0])["secret"]
    if not stored.startswith("enc::"):
        return stored
    from cryptography.fernet import Fernet  # available in .venv

    return Fernet(key.encode()).decrypt(stored[5:].encode()).decode()


def parse_removed_routes() -> list[tuple[str, str]]:
    text = (SERVER / "contracts" / "removed.go").read_text()
    routes = []
    for m in re.finditer(r'\{"(GET|POST|PUT|DELETE|PATCH)", "([^"]+)"', text):
        routes.append((m.group(1), m.group(2)))
    if len(routes) != 37:
        raise RuntimeError(f"expected 37 removed routes, parsed {len(routes)}")
    return routes


DB_TIME = re.compile(r"^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d{6}$")


def db_snapshot(data_dir: Path) -> dict:
    conn = sqlite3.connect(data_dir / "movieclaw.db")
    try:
        settings_rows = conn.execute(
            "SELECT namespace, value_json, CAST(created_at AS TEXT), CAST(updated_at AS TEXT) "
            "FROM app_setting ORDER BY namespace"
        ).fetchall()
        for namespace, _, created_at, updated_at in settings_rows:
            if not DB_TIME.match(created_at) or not DB_TIME.match(updated_at):
                raise RuntimeError(
                    f"setting {namespace} timestamp format mismatch: {created_at} / {updated_at}"
                )
        members = conn.execute(
            "SELECT id, username, nickname, status, all_libraries, allow_subscribe, allow_search, "
            "allow_direct_download, allow_video_download, token_version, last_locale "
            "FROM member ORDER BY id"
        ).fetchall()
        devices = conn.execute(
            "SELECT id, member_id, kind, name, scope, locale, timezone "
            "FROM login_device ORDER BY id"
        ).fetchall()
    finally:
        conn.close()
    return {
        "app_setting": [[r[0], r[1]] for r in settings_rows],
        "member": [list(r) for r in members],
        "login_device": [list(r) for r in devices],
    }


class ServerPair:
    def __init__(self, seed_dir: Path, work: Path):
        self.seed_dir = seed_dir
        self.work = work
        self.py_data = work / "py-data"
        self.go_data = work / "go-data"
        shutil.copytree(seed_dir, self.py_data)
        shutil.copytree(seed_dir, self.go_data)
        self.py_port = free_port()
        self.go_port = free_port()
        self.procs: list[subprocess.Popen] = []
        self.go_bin = work / "movieclaw"

    def start(self, secure_cookies: bool = False) -> None:
        env_go = {
            "PATH": os.environ.get("PATH", ""),
            "HOME": os.environ.get("HOME", ""),
            "APP_HOST": "127.0.0.1",
            "APP_PORT": str(self.go_port),
            "MOVIECLAW_DATA_DIR": str(self.go_data),
            "SESSION_COOKIE_SECURE": "true" if secure_cookies else "false",
        }
        subprocess.run(
            ["go", "build", "-o", str(self.go_bin), "./cmd/movieclaw"],
            cwd=SERVER,
            check=True,
            env={**os.environ, "CGO_ENABLED": "0"},
        )
        go_proc = subprocess.Popen(
            [str(self.go_bin)],
            cwd=SERVER,
            env=env_go,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        self.procs.append(go_proc)

        env_py = {
            **os.environ,
            "PYTHONPATH": str(REPO / "src"),
            "MOVIECLAW_DATA_DIR": str(self.py_data),
            "DATABASE_URL": "sqlite+aiosqlite:///" + str(self.py_data / "movieclaw.db"),
            "SECRET_KEY_FILE": str(self.py_data / ".secret_key"),
            "MEDIA_DIR": str(self.py_data / "uploads"),
            "METADATA_DIR": str(self.py_data / "metadata"),
            "LOG_DIR": str(self.py_data / "logs"),
            "SCHEDULER_ENABLED": "false",
            "APP_ACCESS_LOG_ENABLED": "false",
            "SESSION_COOKIE_SECURE": "true" if secure_cookies else "false",
        }
        py_proc = subprocess.Popen(
            [
                str(PYTHON),
                "-m",
                "uvicorn",
                "movieclaw_api.app:create_app",
                "--factory",
                "--host",
                "127.0.0.1",
                "--port",
                str(self.py_port),
            ],
            cwd=REPO,
            env=env_py,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
        )
        self.procs.append(py_proc)
        wait_health(self.go_port)
        wait_health(self.py_port)

    def stop(self) -> None:
        for proc in reversed(self.procs):
            if proc.poll() is None:
                proc.send_signal(signal.SIGTERM)
        for proc in self.procs:
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
        self.procs.clear()


def seed_fixture(work: Path, items: int, files: int) -> Path:
    seed_dir = work / "seed"
    subprocess.run(
        [
            "go",
            "run",
            "./cmd/seeddb",
            "-data-dir",
            str(seed_dir),
            "-items",
            str(items),
            "-files",
            str(files),
        ],
        cwd=SERVER,
        check=True,
    )
    return seed_dir


def run_scenarios(pair: ServerPair, secure_cookies: bool = False) -> tuple[list[dict], list[str]]:
    py, go = pair.py_port, pair.go_port
    results: list[dict] = []
    failures: list[str] = []

    def both(
        name: str,
        method: str,
        path: str,
        *,
        body: str | None = None,
        headers: dict | None = None,
        py_cookies: list[str] | None = None,
        go_cookies: list[str] | None = None,
        expect_same: bool = True,
    ) -> tuple[dict, dict]:
        py_resp = request(py, method, path, body, headers, py_cookies)
        go_resp = request(go, method, path, body, headers, go_cookies)
        py_norm = normalize_response(py_resp)
        go_norm = normalize_response(go_resp)
        same = py_norm == go_norm
        results.append(
            {
                "name": name,
                "method": method,
                "path": path,
                "same": same,
                "py_status": py_resp["status"],
                "go_status": go_resp["status"],
            }
        )
        if expect_same and not same:
            py_dump = json.dumps(py_norm, ensure_ascii=False, sort_keys=True)
            go_dump = json.dumps(go_norm, ensure_ascii=False, sort_keys=True)
            failures.append(f"{name}: {method} {path}\n  python={py_dump}\n  go    ={go_dump}")
        return py_resp, go_resp

    # Public health and authentication failures.
    both("health", "GET", "/api/v1/health")
    both("health-proof", "GET", "/api/v1/health?nonce=abcdefghijklmnop")
    both("health-short-nonce", "GET", "/api/v1/health?nonce=short")
    both("libraries-unauthenticated", "GET", "/api/v1/libraries")
    both(
        "login-wrong-password",
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "admin", "password": "wrong"}),
    )
    both(
        "login-validation-error",
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "", "password": 1}),
    )
    both(
        "login-unknown-user",
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "nobody", "password": "whatever"}),
    )
    both("method-not-allowed", "POST", "/api/v1/health")
    both("unknown-route", "GET", "/api/v1/does-not-exist")

    # Admin login and reads.
    py_login, go_login = both(
        "login-admin",
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "admin", "password": ADMIN_PASS}),
    )
    if secure_cookies:
        for label, resp in (("python", py_login), ("go", go_login)):
            for c in resp["set_cookie"]:
                if "Secure" not in c:
                    failures.append(f"{label} cookie missing Secure attribute: {c}")
    py_admin = cookie_pairs(py_login["set_cookie"])
    go_admin = cookie_pairs(go_login["set_cookie"])

    both("admin-me", "GET", "/api/v1/auth/me", py_cookies=py_admin, go_cookies=go_admin)
    both("admin-libraries", "GET", "/api/v1/libraries", py_cookies=py_admin, go_cookies=go_admin)
    both(
        "admin-libraries-kind-tv",
        "GET",
        "/api/v1/libraries?kind=tv",
        py_cookies=py_admin,
        go_cookies=go_admin,
    )
    both(
        "admin-libraries-scope-all",
        "GET",
        "/api/v1/libraries?scope=all",
        py_cookies=py_admin,
        go_cookies=go_admin,
    )
    both(
        "admin-libraries-invalid-scope",
        "GET",
        "/api/v1/libraries?scope=nope",
        py_cookies=py_admin,
        go_cookies=go_admin,
    )
    both(
        "admin-libraries-invalid-kind",
        "GET",
        "/api/v1/libraries?kind=music",
        py_cookies=py_admin,
        go_cookies=go_admin,
    )

    # Member login carries the admin accounts bag.
    py_member_login, go_member_login = both(
        "login-member-with-accounts",
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "viewer", "password": MEMBER_PASS}),
        py_cookies=py_admin,
        go_cookies=go_admin,
    )
    py_member = cookie_pairs(py_member_login["set_cookie"])
    go_member = cookie_pairs(go_member_login["set_cookie"])
    both("member-me", "GET", "/api/v1/auth/me", py_cookies=py_member, go_cookies=go_member)
    both("member-libraries", "GET", "/api/v1/libraries", py_cookies=py_member, go_cookies=go_member)
    both(
        "member-libraries-scope-all",
        "GET",
        "/api/v1/libraries?scope=all",
        py_cookies=py_member,
        go_cookies=go_member,
    )

    # Logout switches back to the admin saved in the accounts bag.
    py_switch, go_switch = both(
        "logout-switch-to-admin",
        "POST",
        "/api/v1/auth/logout",
        body="",
        py_cookies=py_member,
        go_cookies=go_member,
    )
    py_member_session = find_cookie(py_member_login["set_cookie"], "movieclaw_session")
    go_member_session = find_cookie(go_member_login["set_cookie"], "movieclaw_session")
    both(
        "old-member-session-revoked",
        "GET",
        "/api/v1/auth/me",
        py_cookies=[py_member_session] if py_member_session else [],
        go_cookies=[go_member_session] if go_member_session else [],
    )
    py_switched_session = find_cookie(py_switch["set_cookie"], "movieclaw_session")
    go_switched_session = find_cookie(go_switch["set_cookie"], "movieclaw_session")
    both(
        "switched-admin-me",
        "GET",
        "/api/v1/auth/me",
        py_cookies=[py_switched_session] if py_switched_session else [],
        go_cookies=[go_switched_session] if go_switched_session else [],
    )

    # Plain logout clears cookies.
    py_plain, go_plain = both(
        "logout-admin",
        "POST",
        "/api/v1/auth/logout",
        body="",
        py_cookies=[py_switched_session] if py_switched_session else [],
        go_cookies=[go_switched_session] if go_switched_session else [],
    )
    py_after = find_cookie(py_plain["set_cookie"], "movieclaw_session")
    go_after = find_cookie(go_plain["set_cookie"], "movieclaw_session")
    both(
        "logged-out-session-rejected",
        "GET",
        "/api/v1/auth/me",
        py_cookies=[py_after] if py_after else [],
        go_cookies=[go_after] if go_after else [],
    )

    # Legacy itsdangerous session cookies signed with the shared session secret.
    secret = session_secret(pair.py_data)
    exp = int(time.time()) + 3600
    legacy_admin = itsdangerous_sign(secret, "movieclaw.session.v1", {"u": "admin", "exp": exp})
    legacy_member = itsdangerous_sign(
        secret,
        "movieclaw.session.v1",
        {"k": "member", "mid": 1, "u": "viewer", "ver": 0, "exp": exp},
    )
    legacy_member_no_ver = itsdangerous_sign(
        secret, "movieclaw.session.v1", {"k": "member", "mid": 1, "u": "viewer", "exp": exp}
    )
    both(
        "legacy-admin-cookie",
        "GET",
        "/api/v1/auth/me",
        py_cookies=["movieclaw_session=" + legacy_admin],
        go_cookies=["movieclaw_session=" + legacy_admin],
    )
    both(
        "legacy-member-cookie",
        "GET",
        "/api/v1/auth/me",
        py_cookies=["movieclaw_session=" + legacy_member],
        go_cookies=["movieclaw_session=" + legacy_member],
    )
    both(
        "legacy-member-missing-version",
        "GET",
        "/api/v1/auth/me",
        py_cookies=["movieclaw_session=" + legacy_member_no_ver],
        go_cookies=["movieclaw_session=" + legacy_member_no_ver],
    )
    both(
        "legacy-admin-libraries",
        "GET",
        "/api/v1/libraries",
        py_cookies=["movieclaw_session=" + legacy_admin],
        go_cookies=["movieclaw_session=" + legacy_admin],
    )

    # Locale update path writes auth.locale and exercises Python-style time
    # storage; the DB snapshot below verifies both databases end up identical.
    both(
        "legacy-admin-me-locale-en",
        "GET",
        "/api/v1/auth/me",
        headers={"Accept-Language": "en"},
        py_cookies=["movieclaw_session=" + legacy_admin],
        go_cookies=["movieclaw_session=" + legacy_admin],
    )

    # Cross-database state check: shared settings, member preferences and
    # login device metadata must be stored in the same format/values.
    py_snap = db_snapshot(pair.py_data)
    go_snap = db_snapshot(pair.go_data)
    if py_snap != go_snap:
        py_dump = json.dumps(py_snap, ensure_ascii=False, sort_keys=True)
        go_dump = json.dumps(go_snap, ensure_ascii=False, sort_keys=True)
        failures.append(
            f"database state mismatch after scenarios\n  python={py_dump}\n  go    ={go_dump}"
        )
    else:
        results.append({"name": "database-state-compatible", "same": True})

    # Signed cookie payload compatibility: Python's itsdangerous must verify
    # the Go-issued session and compressed accounts cookies offline.
    from itsdangerous import URLSafeSerializer  # available in .venv

    go_bag_login = request(
        go,
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "admin", "password": ADMIN_PASS}),
    )
    go_session = find_cookie(go_bag_login["set_cookie"], "movieclaw_session")
    go_bag = find_cookie(go_bag_login["set_cookie"], "movieclaw_accounts")
    try:
        go_token = go_session.split("=", 1)[1]
        go_accounts = URLSafeSerializer(secret, salt="movieclaw.accounts.v1").loads(
            go_bag.split("=", 1)[1]
        )
        if go_accounts != {"t": [go_token]}:
            failures.append(
                f"python loads go accounts bag -> {go_accounts!r}, want token {go_token}"
            )
        else:
            results.append({"name": "python verifies go accounts bag", "same": True})
    except Exception as exc:  # noqa: BLE001
        failures.append(f"python verifies go accounts bag: {exc}")

    # Go must verify a Python itsdangerous compressed accounts bag. Craft one
    # with three tokens (forces compression) where one token is a live Go admin
    # device token; logging in as viewer must keep it, and logout switches back.
    go_admin_login = request(
        go,
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "admin", "password": ADMIN_PASS}),
    )
    live_go_admin = find_cookie(go_admin_login["set_cookie"], "movieclaw_session")
    live_admin_token = live_go_admin.split("=", 1)[1]
    py_compressed_bag = URLSafeSerializer(secret, salt="movieclaw.accounts.v1").dumps(
        {"t": [live_admin_token, "mclaw_" + "x" * 43, "mclaw_" + "y" * 43]}
    )
    if not py_compressed_bag.startswith("."):
        failures.append("python accounts bag fixture was not compressed")
    go_member_login = request(
        go,
        "POST",
        "/api/v1/auth/login",
        body=json.dumps({"username": "viewer", "password": MEMBER_PASS}),
        cookies=["movieclaw_accounts=" + py_compressed_bag],
    )
    if go_member_login["status"] != 200:
        failures.append(
            "go login with python compressed bag -> "
            f"{go_member_login['status']} {go_member_login['body']}"
        )
    else:
        go_member_cookies = cookie_pairs(go_member_login["set_cookie"])
        go_switch = request(go, "POST", "/api/v1/auth/logout", body="", cookies=go_member_cookies)
        try:
            switched = json.loads(go_switch["body"])
        except json.JSONDecodeError:
            switched = {}
        if go_switch["status"] != 200 or switched.get("message") != "已退出登录，已切换到 admin":
            failures.append(
                f"go switch with python compressed bag -> {go_switch['status']} {go_switch['body']}"
            )
        else:
            results.append({"name": "go accepts python compressed accounts bag", "same": True})

    # Removed routes: Go returns plain 404 with spec hash; Python still has them.
    param = re.compile(r"\{[^}]+\}")
    removed_delta = []
    for method, path in parse_removed_routes():
        concrete = param.sub("1", path)
        go_resp = request(go, method, concrete)
        if go_resp["status"] != 404 or go_resp["body"] != '{"detail":"Not Found"}':
            failures.append(
                f"removed route {method} {concrete}: go returned "
                f"{go_resp['status']} {go_resp['body'][:120]}"
            )
        if go_resp["headers"].get("x-movieclaw-spec-hash") != "dc322d18334ee750":
            failures.append(f"removed route {method} {concrete}: missing spec hash header")
        py_resp = request(py, method, concrete)
        if py_resp["status"] == 404 and py_resp["body"] == '{"detail":"Not Found"}':
            failures.append(f"removed route {method} {concrete}: python also returned plain 404")
        removed_delta.append(
            {
                "method": method,
                "path": path,
                "go_status": go_resp["status"],
                "py_status": py_resp["status"],
            }
        )
    results.append(
        {
            "name": "removed-routes-404",
            "same": True,
            "go_status": 404,
            "py_status": "various",
            "count": len(removed_delta),
        }
    )

    return results, failures


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--items", type=int, default=100)
    parser.add_argument("--files", type=int, default=180)
    parser.add_argument("--keep", action="store_true")
    parser.add_argument("--json", action="store_true")
    args = parser.parse_args()

    if not PYTHON.exists():
        print(f"missing virtualenv python at {PYTHON}", file=sys.stderr)
        return 2

    work = Path(tempfile.mkdtemp(prefix="movieclaw-diff-"))
    pair = None
    all_results: list[dict] = []
    all_failures: list[str] = []
    try:
        seed_dir = seed_fixture(work, args.items, args.files)
        pair = ServerPair(seed_dir, work)
        pair.start(secure_cookies=False)
        results, failures = run_scenarios(pair, secure_cookies=False)
        all_results.extend(results)
        all_failures.extend(failures)
        pair.stop()

        # Second pass with SESSION_COOKIE_SECURE=true to compare cookie attrs.
        secure_work = work / "secure"
        secure_work.mkdir()
        pair_secure = ServerPair(seed_dir, secure_work)
        pair_secure.start(secure_cookies=True)
        try:
            s_results, s_failures = run_scenarios(pair_secure, secure_cookies=True)
        finally:
            pair_secure.stop()
        all_results.extend({"secure": True, **r} for r in s_results)
        all_failures.extend("secure: " + f for f in s_failures)

        summary = {
            "ok": not all_failures,
            "cases": len(all_results),
            "unexpected_diffs": len(all_failures),
            "removed_routes_expected_delta": sum(
                1 for r in all_results if r.get("name") == "removed-routes-404"
            ),
            "failures": all_failures,
        }
        if args.json:
            print(json.dumps(summary, ensure_ascii=False, indent=2))
        else:
            print(
                f"cases={summary['cases']} "
                f"unexpected_diffs={summary['unexpected_diffs']} ok={summary['ok']}"
            )
            for f in all_failures:
                print("DIFF:", f)
            if not all_failures:
                print(
                    "zero unexpected diffs (removed-route 404s verified as expected contract delta)"
                )
        return 0 if not all_failures else 1
    finally:
        if pair is not None:
            pair.stop()
        if args.keep:
            print(f"kept work dir: {work}", file=sys.stderr)
        else:
            shutil.rmtree(work, ignore_errors=True)


if __name__ == "__main__":
    raise SystemExit(main())
