#!/usr/bin/env python3
"""M6.6 real v0.54 -> Go switch and rollback drill (stdlib only, Docker host).

Builds a disposable v0.54 data volume from a seeded SQLite database (large
library, WAL, enc:: settings, legacy plugin files/data, data/models), starts a
disposable Python v0.54 container to create a real session cookie and verify
health/proof, switches the same volume to the Go image, and checks:

1. health spec_hash / stable instance_id / Ed25519 nonce proof,
2. the old Python cookie still authenticates on Go,
3. libraries/settings/login smoke and enc:: masking/retention,
4. legacy plugin files, plugin_data rows and data/models are untouched,
5. direct Go -> Python rollback without schema migration (including a
   Go-issued cookie),
6. a simulated migrated schema makes Go refuse to start, after which restoring
   the pre-switch backup lets Python start again.

Run ONLY with disposable directories and container names. Never point this at
production data or the production movieclaw-go container.
"""

from __future__ import annotations

import argparse
import base64
import http.cookiejar
import json
import os
import secrets
import shutil
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.request
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import m6_ed25519  # noqa: E402

EXPECTED_SPEC_HASH = "dc322d18334ee750"
EXPECTED_HEAD = "c4e8a1d7f293"
ADMIN_HASH = "$argon2id$v=19$m=65536,t=3,p=4$YWNjZXB0YW5jZS1zYWx0MQ$+Vo/PmQmETy130Gus3H/WCYd9N7VuwBR0exDTIpnGF0"
LEGACY_PLUGIN_ID = "legacy.demo"
LEGACY_GITHUB_TOKEN = "m6drill_github_token_1234"
COOKIE_NAME = "movieclaw_session"


class Checker:
    def __init__(self):
        self.checks: list[dict] = []

    def check(self, name: str, ok: bool, detail: str = "") -> bool:
        self.checks.append({"name": name, "ok": bool(ok), "detail": detail})
        return bool(ok)

    def equal(self, name: str, actual, expected) -> bool:
        return self.check(name, actual == expected, f"got {actual!r}, want {expected!r}")

    @property
    def ok(self) -> bool:
        return all(c["ok"] for c in self.checks)


class HttpSession:
    def __init__(self, base_url: str, timeout: float = 60.0):
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def request(self, method: str, path: str, *, body: bytes | None = None,
                headers: dict[str, str] | None = None, use_cookies: bool = True):
        req_headers = {
            "Accept": "application/json",
            "Accept-Language": "zh-Hans",
            "User-Agent": "movieclaw-m6-switch-drill/1",
        }
        if body is not None:
            req_headers["Content-Type"] = "application/json"
        if headers:
            req_headers.update(headers)
        req = urllib.request.Request(self.base_url + path, data=body, headers=req_headers,
                                     method=method.upper())
        opener = self.opener if use_cookies else urllib.request.build_opener()
        try:
            with opener.open(req, timeout=self.timeout) as resp:
                return resp.status, resp.read(), dict(resp.headers.items())
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read(), dict(exc.headers.items())

    def json_request(self, method: str, path: str, payload=None, **kwargs):
        body = json.dumps(payload).encode("utf-8") if payload is not None else None
        status, raw, headers = self.request(method, path, body=body, **kwargs)
        try:
            parsed = json.loads(raw.decode("utf-8")) if raw else {}
        except json.JSONDecodeError:
            parsed = {"_raw": raw.decode("utf-8", errors="replace")[:500]}
        return status, parsed, headers

    def login(self, username: str, password: str) -> str:
        self.jar.clear()
        status, parsed, _ = self.json_request("POST", "/api/v1/auth/login",
                                              {"username": username, "password": password})
        if status != 200 or parsed.get("success") is not True:
            raise RuntimeError(f"login {username!r} failed: HTTP {status} body={parsed}")
        for cookie in self.jar:
            if cookie.name == COOKIE_NAME:
                return cookie.value
        raise RuntimeError("login succeeded but session cookie missing")


def run(cmd: list[str], *, check: bool = True, timeout: float = 180.0,
        input_bytes: bytes | None = None) -> subprocess.CompletedProcess:
    proc = subprocess.run(cmd, input=input_bytes, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                          timeout=timeout)
    if check and proc.returncode != 0:
        raise RuntimeError(
            f"command failed ({proc.returncode}): {' '.join(cmd)}\n"
            f"stdout: {proc.stdout.decode('utf-8', 'replace')[-1500:]}\n"
            f"stderr: {proc.stderr.decode('utf-8', 'replace')[-1500:]}"
        )
    return proc


def docker(*args: str, **kwargs) -> subprocess.CompletedProcess:
    return run(["docker", *args], **kwargs)


def remove_container(name: str) -> None:
    subprocess.run(["docker", "rm", "-f", name], stdout=subprocess.DEVNULL,
                   stderr=subprocess.DEVNULL, timeout=60)


def container_running(name: str) -> bool:
    proc = subprocess.run(["docker", "inspect", "-f", "{{.State.Running}}", name],
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=30)
    return proc.returncode == 0 and proc.stdout.decode().strip() == "true"


def container_exit_code(name: str) -> int | None:
    proc = subprocess.run(["docker", "inspect", "-f", "{{.State.ExitCode}}", name],
                          stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=30)
    if proc.returncode != 0:
        return None
    try:
        return int(proc.stdout.decode().strip())
    except ValueError:
        return None


def container_logs(name: str, tail: int = 80) -> str:
    proc = subprocess.run(["docker", "logs", "--tail", str(tail), name],
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
    return proc.stdout.decode("utf-8", "replace")


def wait_health(base_url: str, timeout: float, container: str) -> dict:
    deadline = time.time() + timeout
    last_error = ""
    while time.time() < deadline:
        if not container_running(container):
            logs = container_logs(container)
            raise RuntimeError(f"container {container} exited before health check:\n{logs}")
        try:
            status, raw, headers = HttpSession(base_url, timeout=5).request("GET", "/api/v1/health")
            if status == 200:
                body = json.loads(raw.decode("utf-8"))
                if body.get("status") == "ok":
                    return {"health": body, "headers": headers}
            last_error = f"HTTP {status} {raw[:200]!r}"
        except Exception as exc:  # noqa: BLE001
            last_error = str(exc)
        time.sleep(1.0)
    raise RuntimeError(f"timed out waiting for {base_url}/api/v1/health: {last_error}")


def sqlite_backup(src: Path, dst: Path) -> None:
    dst.parent.mkdir(parents=True, exist_ok=True)
    if dst.exists():
        dst.unlink()
    source = sqlite3.connect(f"file:{src}?mode=ro", uri=True)
    target = sqlite3.connect(str(dst))
    try:
        source.backup(target)
    finally:
        target.close()
        source.close()


def prepare_data(data_dir: Path, seed_db: Path, secret_key: Path, reset: bool) -> dict:
    if reset and data_dir.exists():
        shutil.rmtree(data_dir)
    data_dir.mkdir(parents=True, exist_ok=True)
    db_path = data_dir / "movieclaw.db"
    sqlite_backup(seed_db, db_path)
    secret_dst = data_dir / ".secret_key"
    shutil.copy2(secret_key, secret_dst)
    os.chmod(secret_dst, 0o600)

    now = datetime.now(timezone.utc).strftime("%Y-%m-%d %H:%M:%S.%f")
    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("PRAGMA busy_timeout=5000")
        admin_json = json.dumps({
            "username": "admin",
            "password_hash": ADMIN_HASH,
            "nickname": "Admin",
            "created_at": "2026-01-01T00:00:00Z",
        }, separators=(",", ":"))
        conn.execute(
            """INSERT INTO app_setting (created_at, updated_at, namespace, value_json)
               VALUES (?, ?, 'auth.admin', ?)
               ON CONFLICT(namespace) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at""",
            (now, now, admin_json),
        )
        row = conn.execute("SELECT value_json FROM app_setting WHERE namespace='jellyfin.compat'").fetchone()
        if row is None:
            value = json.dumps({
                "enabled": True, "server_id": secrets.token_hex(16),
                "published_server_url": "", "server_name": "MovieClaw",
            }, separators=(",", ":"))
            conn.execute(
                """INSERT INTO app_setting (created_at, updated_at, namespace, value_json)
                   VALUES (?, ?, 'jellyfin.compat', ?)""",
                (now, now, value),
            )
        conn.execute(
            """INSERT INTO plugin_data (entry_id, scope, key, value, secret, updated_at)
               VALUES (?, 'global', 'config', ?, 0, ?)
               ON CONFLICT(entry_id, scope, key) DO UPDATE SET value=excluded.value, updated_at=excluded.updated_at""",
            (LEGACY_PLUGIN_ID, json.dumps({"keep": "legacy-plugin-data"}), now),
        )
        conn.commit()
        conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    finally:
        conn.close()
    for suffix in ("-wal", "-shm"):
        p = Path(str(db_path) + suffix)
        if p.exists():
            p.unlink()

    # Legacy files/dirs that Go must leave untouched.
    legacy_files = {
        data_dir / "plugins" / "legacy_demo" / "__init__.py": "# legacy Python plugin remnant\n",
        data_dir / "plugins" / "legacy_demo" / "movieclaw-plugin.toml": 'id = "legacy.demo"\nversion = "0.1.0"\n',
        data_dir / "plugins" / "legacy_demo" / "config.json": '{"enabled": true, "token": "legacy-token"}\n',
        data_dir / "plugins.yaml": "patches: {}\n",
        data_dir / "plugins-boot.json": '{"started_at": 1700000000, "plugins": ["legacy.demo"]}\n',
        data_dir / "models" / "ner" / "model.bin": b"legacy-ner-model",
        data_dir / "models" / "asr" / "model.bin": b"legacy-asr-model",
        data_dir / "uploads" / "legacy-upload.txt": "legacy upload\n",
        data_dir / "metadata" / "legacy.nfo": "<movie><title>Legacy</title></movie>\n",
        data_dir / "site-configs" / "legacy.yaml": "site: legacy\n",
    }
    for path, content in legacy_files.items():
        path.parent.mkdir(parents=True, exist_ok=True)
        if isinstance(content, bytes):
            path.write_bytes(content)
        else:
            path.write_text(content, encoding="utf-8")
    return {
        "db_size_bytes": db_path.stat().st_size,
        "legacy_files": [str(p.relative_to(data_dir)) for p in legacy_files],
    }


def write_wal_state(data_dir: Path) -> dict:
    """Create a real uncheckpointed WAL frame on the disposable DB."""
    db_path = data_dir / "movieclaw.db"
    now = datetime.now(timezone.utc).strftime("%Y-%m-%d %H:%M:%S.%f")
    tmp_dir = data_dir / ".wal-snapshot"
    if tmp_dir.exists():
        shutil.rmtree(tmp_dir)
    tmp_dir.mkdir()
    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("PRAGMA wal_autocheckpoint=0")
        conn.execute(
            """INSERT INTO app_setting (created_at, updated_at, namespace, value_json)
               VALUES (?, ?, 'm6.drill.wal', ?)
               ON CONFLICT(namespace) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at""",
            (now, now, json.dumps({"present": True}, separators=(",", ":"))),
        )
        conn.commit()
        wal = Path(str(db_path) + "-wal")
        if not wal.exists() or wal.stat().st_size == 0:
            raise RuntimeError("failed to create a non-empty SQLite WAL frame")
        for suffix in ("", "-wal", "-shm"):
            src = Path(str(db_path) + suffix)
            if src.exists():
                shutil.copy2(src, tmp_dir / src.name)
        sizes = {
            "db": Path(str(db_path)).stat().st_size,
            "wal": wal.stat().st_size,
            "shm": Path(str(db_path) + "-shm").stat().st_size if Path(str(db_path) + "-shm").exists() else 0,
        }
    finally:
        conn.close()
    for name in ("movieclaw.db", "movieclaw.db-wal", "movieclaw.db-shm"):
        src = tmp_dir / name
        dst = data_dir / name
        if src.exists():
            shutil.copy2(src, dst)
        elif dst.exists():
            dst.unlink()
    shutil.rmtree(tmp_dir, ignore_errors=True)
    return sizes


def start_python(name: str, image: str, port: int, data_dir: Path, empty_dir: Path) -> None:
    remove_container(name)
    docker(
        "run", "-d", "--name", name, "--init",
        "-p", f"127.0.0.1:{port}:3000",
        "-v", f"{data_dir}:/app/data",
        "-v", f"{empty_dir}:/media",
        "-v", f"{empty_dir}:/downloads",
        "-v", f"{empty_dir}:/Strm",
        "-e", "TZ=Asia/Shanghai",
        "-e", "SCHEDULER_ENABLED=false",
        "-e", "TMDB_API_KEY=drill-key",
        image,
    )


def start_go(name: str, image: str, port: int, data_dir: Path, empty_dir: Path,
             go_binary: Path | None) -> None:
    remove_container(name)
    args = [
        "run", "-d", "--name", name,
        "-p", f"127.0.0.1:{port}:3000",
        "-v", f"{data_dir}:/app/data",
        "-v", f"{empty_dir}:/media",
    ]
    if go_binary is not None:
        args += ["-v", f"{go_binary}:/app/bin/movieclaw:ro"]
    args += [
        "-e", "TZ=Asia/Shanghai",
        "-e", "SCHEDULER_ENABLED=false",
        "-e", "TMDB_API_KEY=drill-key",
        "-e", "MOVIECLAW_STARTUP_GRACE_SECONDS=5",
        "-e", "MOVIECLAW_API_STARTUP_TIMEOUT_SECONDS=60",
        image,
    ]
    docker(*args)


def data_checks(c: Checker, data_dir: Path, legacy_files: list[str], expect_plugin_row: bool = True) -> None:
    missing = [rel for rel in legacy_files if not (data_dir / rel).is_file()]
    c.check("legacy_files_preserved", not missing, f"missing={missing}")
    if expect_plugin_row:
        conn = sqlite3.connect(f"file:{data_dir / 'movieclaw.db'}?mode=ro", uri=True)
        try:
            row = conn.execute(
                "SELECT value FROM plugin_data WHERE entry_id=? AND scope='global' AND key='config'",
                (LEGACY_PLUGIN_ID,),
            ).fetchone()
            c.check("legacy_plugin_data_preserved",
                    row is not None and "legacy-plugin-data" in str(row[0]),
                    f"row={row!r}")
        finally:
            conn.close()


def github_token_state(data_dir: Path) -> tuple[bool, bool]:
    conn = sqlite3.connect(f"file:{data_dir / 'movieclaw.db'}?mode=ro", uri=True)
    try:
        row = conn.execute(
            "SELECT value_json FROM app_setting WHERE namespace='app.update_prefs'"
        ).fetchone()
    finally:
        conn.close()
    if row is None:
        return False, False
    raw = str(row[0])
    try:
        prefs = json.loads(raw)
    except json.JSONDecodeError:
        return False, False
    token = str(prefs.get("github_token") or "")
    return token.startswith("enc::"), LEGACY_GITHUB_TOKEN in raw


def wait_container_exit(name: str, timeout: float) -> tuple[bool, int | None, str]:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if not container_running(name):
            return True, container_exit_code(name), container_logs(name)
        time.sleep(1.0)
    return False, container_exit_code(name), container_logs(name)


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--work-dir", type=Path, required=True)
    parser.add_argument("--seed-db", type=Path, required=True)
    parser.add_argument("--secret-key", type=Path, required=True)
    parser.add_argument("--go-image", default="ymstu/movieclaw:v1.0.0")
    parser.add_argument("--python-image", default="movieclaw/movieclaw:latest")
    parser.add_argument("--go-binary", type=Path, default=None)
    parser.add_argument("--port", type=int, default=7310)
    parser.add_argument("--timeout", type=float, default=180.0)
    parser.add_argument("--admin-user", default="admin")
    parser.add_argument("--admin-password", default="s3cret-pass")
    parser.add_argument("--report", type=Path, default=None)
    parser.add_argument("--keep", action="store_true")
    args = parser.parse_args(argv)

    for required in (args.seed_db, args.secret_key):
        if not required.is_file():
            print(f"m6_switch_drill: missing input {required}", file=sys.stderr)
            return 2
    if args.go_binary is not None and not args.go_binary.is_file():
        print(f"m6_switch_drill: missing --go-binary {args.go_binary}", file=sys.stderr)
        return 2

    work_dir = args.work_dir.resolve()
    data_dir = work_dir / "data"
    empty_dir = work_dir / "empty"
    backup_dir = work_dir / "backups"
    for p in (work_dir, empty_dir, backup_dir):
        p.mkdir(parents=True, exist_ok=True)
    empty_dir.mkdir(parents=True, exist_ok=True)

    py_name = "movieclaw-m66-python"
    go_name = "movieclaw-m66-go"
    bad_name = "movieclaw-m66-go-migrated"
    base_url = f"http://127.0.0.1:{args.port}"
    c = Checker()
    report: dict = {
        "started_at": datetime.now(timezone.utc).isoformat(),
        "work_dir": str(work_dir),
        "go_image": args.go_image,
        "python_image": args.python_image,
        "port": args.port,
    }

    try:
        prep = prepare_data(data_dir, args.seed_db, args.secret_key, reset=True)
        report["prepared"] = prep
        c.check("prepared_db_head", True, f"db={prep['db_size_bytes']} bytes")

        # --- Python v0.54 baseline ----------------------------------------
        start_python(py_name, args.python_image, args.port, data_dir, empty_dir)
        py_health_info = wait_health(base_url, args.timeout, py_name)
        py_health = py_health_info["health"]
        report["python_health"] = py_health
        c.equal("python_health_spec_hash", py_health.get("spec_hash"), EXPECTED_SPEC_HASH)
        c.check("python_instance_id", bool(py_health.get("instance_id")),
                f"instance_id={py_health.get('instance_id')}")
        instance_id = py_health.get("instance_id")

        py_session = HttpSession(base_url)
        old_cookie = py_session.login(args.admin_user, args.admin_password)
        c.check("python_login", bool(old_cookie), "captured legacy session cookie")

        status, me, _ = py_session.json_request("GET", "/api/v1/auth/me")
        c.check("python_me", status == 200 and me.get("success") is True, f"HTTP {status}")
        status, libs_body, _ = py_session.json_request("GET", "/api/v1/libraries?scope=all")
        py_libs = libs_body.get("data") if isinstance(libs_body, dict) else None
        py_lib_count = len(py_libs) if isinstance(py_libs, list) else -1
        report["python_libraries"] = py_lib_count
        c.check("python_libraries", status == 200 and py_lib_count > 0, f"count={py_lib_count}")

        # Host public key + nonce proof from Python.
        status, addr_body, _ = py_session.json_request("GET", "/api/v1/server/addresses")
        addr_data = addr_body.get("data") or {}
        host_key_b64url = str(addr_data.get("host_key") or "")
        c.check("python_host_key", len(host_key_b64url) >= 40, f"host_key={host_key_b64url[:12]}...")
        pub = base64.urlsafe_b64decode(host_key_b64url + "=" * (-len(host_key_b64url) % 4))
        nonce = secrets.token_urlsafe(18)
        status, proof_health, _ = HttpSession(base_url).json_request(
            "GET", f"/api/v1/health?nonce={nonce}"
        )
        py_proof = str(proof_health.get("proof") or "")
        py_proof_ok = bool(py_proof) and m6_ed25519.verify(
            pub, f"movieclaw-health\n{instance_id}\n{nonce}".encode(), _b64url_decode(py_proof)
        )
        c.check("python_nonce_proof", py_proof_ok, f"nonce={nonce}")

        # Create an enc:: secret through the Python API.
        status, token_body, _ = py_session.json_request(
            "PUT", "/api/v1/app/update/github-token", {"token": LEGACY_GITHUB_TOKEN}
        )
        c.check("python_github_token_saved", status == 200 and token_body.get("success") is True,
                f"HTTP {status} body={str(token_body)[:200]}")
        status, token_get, _ = py_session.json_request("GET", "/api/v1/app/update/github-token")
        token_data = token_get.get("data") or {}
        c.check("python_github_token_masked",
                status == 200 and token_data.get("configured") is True
                and LEGACY_GITHUB_TOKEN not in json.dumps(token_get)
                and str(token_data.get("masked", "")).endswith("1234"),
                f"data={token_data}")

        # Stop Python, then inject a real WAL frame on the same volume.
        remove_container(py_name)
        wal_sizes = write_wal_state(data_dir)
        report["wal_before_switch"] = wal_sizes
        c.check("wal_present_before_switch", wal_sizes["wal"] > 0, f"sizes={wal_sizes}")
        enc_ok, plain_leak = github_token_state(data_dir)
        c.check("enc_ciphertext_at_rest", enc_ok and not plain_leak,
                f"enc={enc_ok} plain_leak={plain_leak}")

        # --- Go switch -----------------------------------------------------
        start_go(go_name, args.go_image, args.port, data_dir, empty_dir, args.go_binary)
        go_health_info = wait_health(base_url, args.timeout, go_name)
        go_health = go_health_info["health"]
        report["go_health"] = go_health
        c.equal("go_health_spec_hash", go_health.get("spec_hash"), EXPECTED_SPEC_HASH)
        c.equal("go_instance_id_matches", go_health.get("instance_id"), instance_id)
        c.check("go_health_version", bool(go_health.get("version")),
                f"version={go_health.get('version')}")
        nonce_go = secrets.token_urlsafe(18)
        status, go_proof_health, _ = HttpSession(base_url).json_request(
            "GET", f"/api/v1/health?nonce={nonce_go}"
        )
        go_proof = str(go_proof_health.get("proof") or "")
        go_proof_ok = bool(go_proof) and m6_ed25519.verify(
            pub, f"movieclaw-health\n{instance_id}\n{nonce_go}".encode(), _b64url_decode(go_proof)
        )
        c.check("go_nonce_proof_verified_with_python_host_key", go_proof_ok, f"nonce={nonce_go}")

        # Old Python cookie must authenticate on Go.
        status, old_me, _ = HttpSession(base_url).json_request(
            "GET", "/api/v1/auth/me", headers={"Cookie": f"{COOKIE_NAME}={old_cookie}"},
            use_cookies=False,
        )
        c.check("old_python_cookie_on_go",
                status == 200 and old_me.get("success") is True,
                f"HTTP {status} body={str(old_me)[:200]}")

        go_session = HttpSession(base_url)
        go_cookie = go_session.login(args.admin_user, args.admin_password)
        c.check("go_login", bool(go_cookie), "new Go session cookie captured")
        status, libs_body, _ = go_session.json_request("GET", "/api/v1/libraries?scope=all")
        go_libs = libs_body.get("data") if isinstance(libs_body, dict) else None
        go_lib_count = len(go_libs) if isinstance(go_libs, list) else -1
        report["go_libraries"] = go_lib_count
        c.equal("go_libraries_match_python", go_lib_count, py_lib_count)

        status, token_get, _ = go_session.json_request("GET", "/api/v1/app/update/github-token")
        token_data = token_get.get("data") or {}
        c.check("go_github_token_decrypted_and_masked",
                status == 200 and token_data.get("configured") is True
                and LEGACY_GITHUB_TOKEN not in json.dumps(token_get)
                and str(token_data.get("masked", "")).endswith("1234"),
                f"data={token_data}")
        enc_ok, plain_leak = github_token_state(data_dir)
        c.check("enc_ciphertext_preserved_after_go", enc_ok and not plain_leak,
                f"enc={enc_ok} plain_leak={plain_leak}")
        status, removed, _ = go_session.json_request("GET", "/api/v1/app/plugins")
        c.check("legacy_plugin_route_404_on_go", status == 404, f"HTTP {status}")
        data_checks(c, data_dir, prep["legacy_files"])
        conn = sqlite3.connect(f"file:{data_dir / 'movieclaw.db'}?mode=ro", uri=True)
        try:
            wal_row = conn.execute(
                "SELECT value_json FROM app_setting WHERE namespace='m6.drill.wal'"
            ).fetchone()
            c.check("wal_frame_visible_after_go", wal_row is not None and "true" in str(wal_row[0]),
                    f"row={wal_row!r}")
        finally:
            conn.close()

        # --- Direct Go -> Python rollback (no schema migration) ------------
        remove_container(go_name)
        start_python(py_name, args.python_image, args.port, data_dir, empty_dir)
        py_rollback_health = wait_health(base_url, args.timeout, py_name)["health"]
        report["python_rollback_health"] = py_rollback_health
        c.equal("rollback_python_spec_hash", py_rollback_health.get("spec_hash"), EXPECTED_SPEC_HASH)
        c.equal("rollback_python_instance_id", py_rollback_health.get("instance_id"), instance_id)
        status, old_me, _ = HttpSession(base_url).json_request(
            "GET", "/api/v1/auth/me", headers={"Cookie": f"{COOKIE_NAME}={old_cookie}"},
            use_cookies=False,
        )
        c.check("old_python_cookie_still_works_after_rollback",
                status == 200 and old_me.get("success") is True, f"HTTP {status}")
        status, go_me, _ = HttpSession(base_url).json_request(
            "GET", "/api/v1/auth/me", headers={"Cookie": f"{COOKIE_NAME}={go_cookie}"},
            use_cookies=False,
        )
        c.check("go_cookie_works_on_python_after_rollback",
                status == 200 and go_me.get("success") is True,
                f"HTTP {status} body={str(go_me)[:200]}")
        py_session = HttpSession(base_url)
        py_session.login(args.admin_user, args.admin_password)
        status, libs_body, _ = py_session.json_request("GET", "/api/v1/libraries?scope=all")
        rb_libs = libs_body.get("data") if isinstance(libs_body, dict) else None
        c.equal("rollback_python_libraries", len(rb_libs) if isinstance(rb_libs, list) else -1,
                py_lib_count)
        status, plugins_body, _ = py_session.json_request("GET", "/api/v1/app/plugins")
        c.check("legacy_plugin_route_restored_on_python", status == 200,
                f"HTTP {status} body={str(plugins_body)[:120]}")
        data_checks(c, data_dir, prep["legacy_files"])

        # --- Simulated migrated schema -> Go refuses -> restore backup ------
        remove_container(py_name)
        for suffix in ("-wal", "-shm"):
            p = Path(str(data_dir / "movieclaw.db") + suffix)
            if p.exists():
                p.unlink()
        backup_path = backup_dir / "pre-switch.db"
        sqlite_backup(data_dir / "movieclaw.db", backup_path)
        conn = sqlite3.connect(str(data_dir / "movieclaw.db"))
        try:
            conn.execute("UPDATE alembic_version SET version_num = 'm6future0001'")
            conn.commit()
            conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
        finally:
            conn.close()
        for suffix in ("-wal", "-shm"):
            p = Path(str(data_dir / "movieclaw.db") + suffix)
            if p.exists():
                p.unlink()

        start_go(bad_name, args.go_image, args.port, data_dir, empty_dir, args.go_binary)
        exited, exit_code, logs = wait_container_exit(bad_name, 45)
        report["migrated_go_refusal"] = {
            "exited": exited,
            "exit_code": exit_code,
            "log_tail": logs[-1500:],
        }
        c.check("migrated_go_refuses_start", exited and exit_code not in (0, None),
                f"exited={exited} exit={exit_code}")
        refusal_reason = "alembic" in logs.lower() or EXPECTED_HEAD in logs
        c.check("migrated_go_logs_reason", refusal_reason, logs[-400:].replace("\n", " | "))
        remove_container(bad_name)

        # Restore pre-switch backup and confirm Python starts again.
        shutil.copy2(backup_path, data_dir / "movieclaw.db")
        for suffix in ("-wal", "-shm"):
            p = Path(str(data_dir / "movieclaw.db") + suffix)
            if p.exists():
                p.unlink()
        start_python(py_name, args.python_image, args.port, data_dir, empty_dir)
        restored_health = wait_health(base_url, args.timeout, py_name)["health"]
        report["restored_python_health"] = restored_health
        c.equal("restored_python_spec_hash", restored_health.get("spec_hash"), EXPECTED_SPEC_HASH)
        py_session = HttpSession(base_url)
        py_session.login(args.admin_user, args.admin_password)
        status, libs_body, _ = py_session.json_request("GET", "/api/v1/libraries?scope=all")
        restored_libs = libs_body.get("data") if isinstance(libs_body, dict) else None
        c.equal("restored_libraries", len(restored_libs) if isinstance(restored_libs, list) else -1,
                py_lib_count)
        c.check("rollback_reason_recorded",
                bool(refusal_reason) and c.ok,
                f"reason={'alembic_head_mismatch' if refusal_reason else 'unknown'}; backup={backup_path.name}")
        remove_container(py_name)

    except Exception as exc:  # noqa: BLE001
        c.check("drill_completed", False, f"{type(exc).__name__}: {exc}")
        report["error"] = f"{type(exc).__name__}: {exc}"
    finally:
        if not args.keep:
            for name in (py_name, go_name, bad_name):
                remove_container(name)
        report["checks"] = c.checks
        report["ok"] = c.ok
        report["finished_at"] = datetime.now(timezone.utc).isoformat()
        if args.report:
            args.report.parent.mkdir(parents=True, exist_ok=True)
            args.report.write_text(json.dumps(report, ensure_ascii=False, indent=2) + "\n",
                                   encoding="utf-8")
        else:
            print(json.dumps(report, ensure_ascii=False, indent=2))
        if args.keep:
            print(f"kept work dir {work_dir} and containers", file=sys.stderr)
    return 0 if c.ok else 1


def _b64url_decode(text: str) -> bytes:
    return base64.urlsafe_b64decode(text + "=" * (-len(text) % 4))


if __name__ == "__main__":
    raise SystemExit(main())
