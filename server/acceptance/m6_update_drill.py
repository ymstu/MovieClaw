#!/usr/bin/env python3
"""M6.6 in-app overlay update / rollback drill (stdlib only, Docker host).

Runs a disposable container from the Go baseline image against a local fake
GitHub/update upstream and walks the real update lifecycle:

1. baseline health/status (code_source=baseline, version=1.0.0),
2. signed overlay v1.0.1 check -> apply -> exit 43 restart -> health/status
   overlay v1.0.1, overlay layout/permissions/current link, DB backup sidecar,
3. broken overlay v1.0.2 exits immediately twice -> marked bad, automatic
   fallback to previous overlay v1.0.1,
4. manual rollback to image baseline (switch tier), links cleared, overlay
   directory retained,
5. re-apply v1.0.1, advance the live Alembic revision, verify rollback options
   report `restore`, refuse restore without confirmation, then restore with
   `restore_backup=true` (pending restore executed on shutdown, DB revision and
   baseline restored, journal/pending cleared),
6. tampered manifest signature rejected without installing the overlay.

Only disposable container names/ports/data directories are used. Never point
this at production data or production containers.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import http.cookiejar
import io
import json
import os
import secrets
import shutil
import sqlite3
import subprocess
import sys
import tarfile
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))

import m6_ed25519  # noqa: E402

REPO = "ymstu/MovieClaw"
ALEMBIC_HEAD = "c4e8a1d7f293"
COOKIE_NAME = "movieclaw_session"
ARTIFACT_NAME = "movieclaw-linux-amd64.tar.gz"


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
    def __init__(self, base_url: str, timeout: float = 30.0):
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.jar = http.cookiejar.CookieJar()
        self.opener = urllib.request.build_opener(urllib.request.HTTPCookieProcessor(self.jar))

    def request(self, method: str, path: str, *, body: bytes | None = None,
                headers: dict[str, str] | None = None):
        req_headers = {
            "Accept": "application/json",
            "Accept-Language": "zh-Hans",
            "User-Agent": "movieclaw-m6-update-drill/1",
        }
        if body is not None:
            req_headers["Content-Type"] = "application/json"
        if headers:
            req_headers.update(headers)
        req = urllib.request.Request(self.base_url + path, data=body, headers=req_headers,
                                     method=method.upper())
        try:
            with self.opener.open(req, timeout=self.timeout) as resp:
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
            raise RuntimeError(f"login failed: HTTP {status} body={parsed}")
        for cookie in self.jar:
            if cookie.name == COOKIE_NAME:
                return cookie.value
        raise RuntimeError("login succeeded but session cookie missing")


def run(cmd: list[str], *, check: bool = True, timeout: float = 180.0) -> subprocess.CompletedProcess:
    proc = subprocess.run(cmd, stdout=subprocess.PIPE, stderr=subprocess.PIPE, timeout=timeout)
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


def container_logs(name: str, tail: int = 120) -> str:
    proc = subprocess.run(["docker", "logs", "--tail", str(tail), name],
                          stdout=subprocess.PIPE, stderr=subprocess.STDOUT, timeout=30)
    return proc.stdout.decode("utf-8", "replace")


# ---------------------------------------------------------------------------
# Fake GitHub / download upstream
# ---------------------------------------------------------------------------

def build_overlay_artifact(binary_bytes: bytes | None, script: str | None = None) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w:gz") as tar:
        if script is not None:
            data = script.encode("utf-8")
        else:
            assert binary_bytes is not None
            data = binary_bytes
        info = tarfile.TarInfo("movieclaw")
        info.size = len(data)
        info.mode = 0o755
        info.mtime = 1700000000
        tar.addfile(info, io.BytesIO(data))
    return buf.getvalue()


def build_release(version: str, artifact: bytes, runtime: int, changelog: str,
                  seed: bytes, tamper_sig: bool = False, tamper_hash: bool = False) -> dict:
    sha = hashlib.sha256(artifact).hexdigest()
    if tamper_hash:
        sha = ("0" if sha[0] != "0" else "1") + sha[1:]
    manifest = {
        "schema": 1,
        "version": version,
        "requires_runtime": runtime,
        "changelog": changelog,
        "download_base_url": f"https://github.com/{REPO}/releases/download/v{version}",
        "platforms": {"linux/amd64": ARTIFACT_NAME},
        "alembic_heads": [ALEMBIC_HEAD],
        "files": {
            ARTIFACT_NAME: {
                "sha256": sha,
                "size": len(artifact),
                "url": f"https://github.com/{REPO}/releases/download/v{version}/{ARTIFACT_NAME}",
            }
        },
    }
    raw = json.dumps(manifest, ensure_ascii=False, separators=(",", ":"), sort_keys=True).encode("utf-8")
    sig = m6_ed25519.sign(seed, raw)
    if tamper_sig:
        sig = bytes([sig[0] ^ 0xFF]) + sig[1:]
    return {
        "version": version,
        "tag": f"v{version}",
        "manifest": raw,
        "sig": base64.b64encode(sig) + b"\n",
        "artifact": artifact,
        "changelog": changelog,
    }


class UpdateUpstream:
    def __init__(self, releases: dict[str, dict], latest: str):
        self.releases = releases
        self.latest = latest
        self.requests: list[dict] = []
        self.lock = threading.Lock()
        outer = self

        class Handler(BaseHTTPRequestHandler):
            protocol_version = "HTTP/1.1"

            def log_message(self, fmt, *args):  # noqa: A003
                return

            def _send(self, status: int, body: bytes = b"", content_type: str = "application/json"):
                self.send_response(status)
                self.send_header("Content-Type", content_type)
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                if body:
                    self.wfile.write(body)

            def _send_json(self, status: int, obj):
                self._send(status, json.dumps(obj, ensure_ascii=False).encode("utf-8"))

            def do_GET(self):  # noqa: N802
                parsed = urllib.parse.urlparse(self.path)
                path = parsed.path
                with outer.lock:
                    outer.requests.append({"path": path, "query": parsed.query})
                if path == "/__healthz":
                    self._send(200, b"ok", "text/plain")
                    return
                if path == "/__control":
                    latest = urllib.parse.parse_qs(parsed.query).get("latest", [""])[0]
                    if latest not in outer.releases:
                        self._send_json(400, {"error": "unknown release"})
                        return
                    with outer.lock:
                        outer.latest = latest
                    self._send_json(200, {"latest": latest})
                    return
                prefix = f"/repos/{REPO}"
                if path == prefix + "/git/matching-refs/tags/v":
                    with outer.lock:
                        latest = outer.latest
                    self._send_json(200, [{"ref": f"refs/tags/v{latest}"}])
                    return
                if path.startswith(prefix + "/releases/tags/"):
                    tag = path.rsplit("/", 1)[-1]
                    version = tag[1:] if tag.startswith("v") else tag
                    release = outer.releases.get(version)
                    if release is None:
                        self._send_json(404, {"message": "Not Found"})
                        return
                    self._send_json(200, outer.release_json(release))
                    return
                if path == prefix + "/releases":
                    with outer.lock:
                        latest = outer.latest
                    self._send_json(200, [outer.release_json(outer.releases[latest])])
                    return
                dl_prefix = f"/https://github.com/{REPO}/releases/download/"
                if path.startswith(dl_prefix):
                    rest = path[len(dl_prefix):]
                    parts = rest.split("/", 1)
                    if len(parts) == 2:
                        tag, name = parts
                        version = tag[1:] if tag.startswith("v") else tag
                        release = outer.releases.get(version)
                        if release is not None:
                            if name == "manifest.json":
                                self._send(200, release["manifest"], "application/json")
                                return
                            if name == "manifest.json.sig":
                                self._send(200, release["sig"], "text/plain")
                                return
                            if name == ARTIFACT_NAME:
                                self._send(200, release["artifact"], "application/octet-stream")
                                return
                self._send_json(404, {"message": "Not Found"})

        self.httpd = ThreadingHTTPServer(("0.0.0.0", 0), Handler)
        self.port = self.httpd.server_address[1]
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)

    def release_json(self, release: dict) -> dict:
        version = release["version"]
        base = f"https://github.com/{REPO}/releases/download/v{version}"
        return {
            "tag_name": f"v{version}",
            "draft": False,
            "prerelease": False,
            "body": release["changelog"],
            "published_at": "2026-12-25T00:00:00Z",
            "assets": [
                {"name": "manifest.json", "browser_download_url": base + "/manifest.json"},
                {"name": "manifest.json.sig", "browser_download_url": base + "/manifest.json.sig"},
                {"name": ARTIFACT_NAME, "browser_download_url": base + "/" + ARTIFACT_NAME},
            ],
        }

    def start(self):
        self.thread.start()

    def stop(self):
        self.httpd.shutdown()
        self.httpd.server_close()

    def set_latest(self, version: str):
        with self.lock:
            self.latest = version

    def request_paths(self) -> list[str]:
        with self.lock:
            return [r["path"] for r in self.requests]


# ---------------------------------------------------------------------------
# Container + API helpers
# ---------------------------------------------------------------------------

def start_container(name: str, image: str, port: int, data_dir: Path, upstream_port: int,
                    pubkey_b64: str, runtime: int) -> None:
    remove_container(name)
    docker(
        "run", "-d", "--name", name,
        "--add-host=host.docker.internal:host-gateway",
        "-p", f"127.0.0.1:{port}:3000",
        "-v", f"{data_dir}:/app/data",
        "-e", "TZ=Asia/Shanghai",
        "-e", "SCHEDULER_ENABLED=false",
        "-e", f"UPDATE_API_BASE_URL=http://host.docker.internal:{upstream_port}",
        "-e", f"UPDATE_DOWNLOAD_MIRROR=http://host.docker.internal:{upstream_port}/",
        "-e", f"UPDATE_MANIFEST_PUBKEY={pubkey_b64}",
        "-e", f"UPDATE_REPO={REPO}",
        "-e", "MOVIECLAW_STARTUP_GRACE_SECONDS=10",
        "-e", "MOVIECLAW_API_STARTUP_TIMEOUT_SECONDS=60",
        "-e", "MOVIECLAW_HEALTHCHECK_INTERVAL_SECONDS=2",
        "-e", "MOVIECLAW_HEALTHCHECK_FAILURE_THRESHOLD=30",
        image,
    )


def health_once(base_url: str) -> dict | None:
    try:
        status, raw, _ = HttpSession(base_url, timeout=3).request("GET", "/api/v1/health")
        if status != 200:
            return None
        body = json.loads(raw.decode("utf-8"))
        if body.get("status") == "ok":
            return body
    except Exception:  # noqa: BLE001
        return None
    return None


def wait_health_version(base_url: str, container: str, want_version: str, timeout: float) -> dict:
    deadline = time.time() + timeout
    last = ""
    while time.time() < deadline:
        if not container_running(container):
            raise RuntimeError(f"container {container} exited while waiting for v{want_version}:\n"
                               f"{container_logs(container)}")
        body = health_once(base_url)
        if body is not None:
            last = str(body)
            if body.get("version") == want_version:
                return body
        time.sleep(0.5)
    raise RuntimeError(f"timed out waiting for health version {want_version}; last={last}; "
                       f"logs:\n{container_logs(container)}")


def api_status(base_url: str, session: HttpSession, username: str, password: str) -> dict:
    for _ in range(3):
        status, body, _ = session.json_request("GET", "/api/v1/app/update/status")
        if status == 200 and body.get("success") is True:
            return body.get("data") or {}
        session.login(username, password)
    raise RuntimeError(f"status API failed: HTTP {status} body={body}")


def wait_running_state(base_url: str, container: str, session: HttpSession, username: str,
                       password: str, want_version: str, want_source: str | None, timeout: float):
    health = wait_health_version(base_url, container, want_version, timeout)
    deadline = time.time() + 30
    last = None
    while time.time() < deadline:
        status = api_status(base_url, session, username, password)
        last = status
        if status.get("current_version") == want_version and (
                want_source is None or status.get("code_source") == want_source):
            # The entrypoint polls health once per second before it marks the
            # service ready; wait a couple of seconds so a follow-up 43 restart
            # is not mistaken for a startup crash within the grace window.
            time.sleep(2.0)
            return health, status
        time.sleep(0.5)
    raise RuntimeError(f"status did not converge to version={want_version} source={want_source}: {last}")


def container_mode(container: str, path: str) -> str:
    proc = docker("exec", container, "stat", "-c", "%a", path, check=False)
    return proc.stdout.decode().strip() if proc.returncode == 0 else ""


def sqlite_scalar(db_path: Path, query: str):
    conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True)
    try:
        row = conn.execute(query).fetchone()
        return row[0] if row else None
    finally:
        conn.close()


def write_alembic_revision(db_path: Path, revision: str) -> None:
    conn = sqlite3.connect(str(db_path), timeout=10)
    try:
        conn.execute("PRAGMA busy_timeout=5000")
        conn.execute("UPDATE alembic_version SET version_num = ?", (revision,))
        conn.commit()
    finally:
        conn.close()


def wait_file(path: Path, timeout: float) -> bool:
    deadline = time.time() + timeout
    while time.time() < deadline:
        if path.exists():
            return True
        time.sleep(0.25)
    return False


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--work-dir", type=Path, required=True)
    parser.add_argument("--go-image", default="ymstu/movieclaw:v1.0.0")
    parser.add_argument("--good-binary", type=Path, required=True,
                        help="linux/amd64 movieclaw binary built with version 1.0.1")
    parser.add_argument("--bad-binary", type=Path, default=None,
                        help="optional linux/amd64 binary that fails at startup for v1.0.2")
    parser.add_argument("--port", type=int, default=7311)
    parser.add_argument("--runtime", type=int, default=26)
    parser.add_argument("--timeout", type=float, default=120.0)
    parser.add_argument("--report", type=Path, default=None)
    parser.add_argument("--keep", action="store_true")
    args = parser.parse_args(argv)

    if not args.good_binary.is_file():
        print(f"m6_update_drill: missing --good-binary {args.good_binary}", file=sys.stderr)
        return 2
    if args.bad_binary is not None and not args.bad_binary.is_file():
        print(f"m6_update_drill: missing --bad-binary {args.bad_binary}", file=sys.stderr)
        return 2

    work_dir = args.work_dir.resolve()
    data_dir = work_dir / "data"
    if data_dir.exists():
        shutil.rmtree(data_dir)
    data_dir.mkdir(parents=True, exist_ok=True)
    container = "movieclaw-m66-update"
    base_url = f"http://127.0.0.1:{args.port}"
    admin_user = "drill"
    admin_password = "drill-pass-123"

    seed = secrets.token_bytes(32)
    pubkey_b64 = base64.b64encode(m6_ed25519.public_key(seed)).decode("ascii")

    good_bytes = args.good_binary.read_bytes()
    bad_artifact = build_overlay_artifact(None, script="#!/bin/sh\necho bad-overlay-starting >&2\nexit 1\n")
    releases = {
        "1.0.1": build_release("1.0.1", build_overlay_artifact(good_bytes), args.runtime,
                               "## 1.0.1\n- drill good overlay", seed),
        "1.0.2": build_release("1.0.2", bad_artifact, args.runtime,
                               "## 1.0.2\n- drill broken overlay", seed),
        "1.0.3": build_release("1.0.3", build_overlay_artifact(good_bytes), args.runtime,
                               "## 1.0.3\n- drill tampered signature", seed, tamper_sig=True),
    }
    upstream = UpdateUpstream(releases, latest="1.0.1")
    upstream.start()

    c = Checker()
    report: dict = {
        "started_at": datetime.now(timezone.utc).isoformat(),
        "work_dir": str(work_dir),
        "go_image": args.go_image,
        "port": args.port,
        "upstream_port": upstream.port,
        "runtime": args.runtime,
    }

    try:
        start_container(container, args.go_image, args.port, data_dir, upstream.port,
                        pubkey_b64, args.runtime)
        session = HttpSession(base_url)
        health = wait_health_version(base_url, container, "1.0.0", args.timeout)
        report["baseline_health"] = health
        c.equal("baseline_version", health.get("version"), "1.0.0")
        c.check("baseline_spec_hash", health.get("spec_hash") == "dc322d18334ee750",
                f"spec_hash={health.get('spec_hash')}")

        status_code, boot, _ = session.json_request("GET", "/api/v1/auth/bootstrap")
        c.check("bootstrap_available", status_code == 200 and boot.get("data", {}).get("initialized") is False,
                f"HTTP {status_code} body={boot}")
        status_code, boot, _ = session.json_request(
            "POST", "/api/v1/auth/bootstrap",
            {"username": admin_user, "password": admin_password},
        )
        c.check("bootstrap_admin", status_code == 200 and boot.get("success") is True,
                f"HTTP {status_code} body={str(boot)[:200]}")
        session.login(admin_user, admin_password)
        status = api_status(base_url, session, admin_user, admin_password)
        c.equal("baseline_status_source", status.get("code_source"), "baseline")
        c.equal("baseline_status_can_update", status.get("can_update"), True)
        c.equal("baseline_runtime_version", status.get("runtime_version"), args.runtime)

        # --- 1. signed overlay apply -> restart ---------------------------
        upstream.set_latest("1.0.1")
        status_code, check, _ = session.json_request("POST", "/api/v1/app/update/check")
        check_data = check.get("data") or {}
        c.check("check_update_available",
                status_code == 200 and check_data.get("latest_version") == "1.0.1"
                and check_data.get("update_available") is True and check_data.get("compatible") is True,
                f"HTTP {status_code} body={str(check)[:300]}")
        status_code, pending, _ = session.json_request("GET", "/api/v1/app/update/pending")
        c.equal("pending_app_version", (pending.get("data") or {}).get("app_version"), "1.0.1")

        status_code, applied, _ = session.json_request("POST", "/api/v1/app/update/apply")
        c.check("apply_1_0_1_accepted", status_code == 200 and applied.get("success") is True,
                f"HTTP {status_code} body={str(applied)[:300]}")
        health, status = wait_running_state(base_url, container, session, admin_user,
                                            admin_password, "1.0.1", "overlay", args.timeout)
        report["overlay_health"] = health
        c.equal("overlay_version", health.get("version"), "1.0.1")
        c.equal("overlay_status_source", status.get("code_source"), "overlay")
        c.equal("overlay_status_overlay_version", status.get("overlay_version"), "1.0.1")
        c.check("overlay_no_abnormal_exit", status.get("last_abnormal_exit") is None,
                f"last_abnormal_exit={status.get('last_abnormal_exit')}")

        updates = data_dir / "updates"
        version_dir = updates / "versions" / "v1.0.1"
        binary_path = version_dir / "movieclaw"
        c.check("overlay_binary_installed", binary_path.is_file() and os.access(binary_path, os.X_OK),
                f"path={binary_path}")
        c.equal("overlay_binary_sha256",
                hashlib.sha256(binary_path.read_bytes()).hexdigest() if binary_path.is_file() else "",
                hashlib.sha256(good_bytes).hexdigest())
        c.check("overlay_manifest_present", (version_dir / "manifest.json").is_file(),
                f"dir={version_dir}")
        dir_mode = container_mode(container, "/app/data/updates/versions/v1.0.1")
        manifest_mode = container_mode(container, "/app/data/updates/versions/v1.0.1/manifest.json")
        binary_mode = container_mode(container, "/app/data/updates/versions/v1.0.1/movieclaw")
        c.check("overlay_dir_permissions",
                dir_mode.isdigit() and int(dir_mode, 8) & 0o022 == 0 and int(dir_mode, 8) & 0o400 != 0,
                f"dir_mode={dir_mode}")
        c.check("overlay_manifest_permissions",
                manifest_mode.isdigit() and int(manifest_mode, 8) & 0o022 == 0
                and int(manifest_mode, 8) & 0o400 != 0,
                f"manifest_mode={manifest_mode}")
        c.equal("overlay_binary_mode", binary_mode, "755")
        current_link = updates / "current"
        current_target = os.readlink(current_link) if current_link.is_symlink() else None
        c.equal("current_link_points_to_overlay", current_target,
                "/app/data/updates/versions/v1.0.1")
        backups = sorted((updates / "backup").glob("movieclaw-v1.0.0-*.db"))
        c.check("baseline_backup_created", len(backups) >= 1, f"backups={[p.name for p in backups]}")
        if backups:
            sidecar_path = Path(str(backups[-1]) + ".json")
            sidecar = json.loads(sidecar_path.read_text(encoding="utf-8")) if sidecar_path.is_file() else {}
            c.equal("backup_sidecar_from_version", sidecar.get("from_version"), "1.0.0")
            c.equal("backup_sidecar_alembic_rev", sidecar.get("alembic_rev"), ALEMBIC_HEAD)
        c.check("upstream_manifest_downloaded",
                any(p.endswith("/manifest.json") for p in upstream.request_paths()),
                f"requests={upstream.request_paths()[:6]}")

        # --- 2. broken overlay -> marked bad + automatic fallback ---------
        upstream.set_latest("1.0.2")
        status_code, applied, _ = session.json_request("POST", "/api/v1/app/update/apply")
        c.check("apply_1_0_2_accepted", status_code == 200 and applied.get("success") is True,
                f"HTTP {status_code} body={str(applied)[:300]}")
        bad_marker = updates / "state" / "bad-1.0.2"
        c.check("bad_overlay_marked", wait_file(bad_marker, args.timeout),
                f"marker={bad_marker}")
        health, status = wait_running_state(base_url, container, session, admin_user,
                                            admin_password, "1.0.1", "overlay", args.timeout)
        report["fallback_status"] = status
        c.check("auto_fallback_to_previous",
                health.get("version") == "1.0.1" and status.get("overlay_version") == "1.0.1",
                f"health={health.get('version')} status={status}")
        c.check("bad_version_reported", "1.0.2" in (status.get("bad_versions") or []),
                f"bad_versions={status.get('bad_versions')}")
        c.equal("inactive_overlay_version", status.get("inactive_overlay_version"), "1.0.2")

        # --- 3. manual rollback to baseline (switch tier) ------------------
        status_code, options, _ = session.json_request("GET", "/api/v1/app/update/rollback/options")
        opt_data = options.get("data") or {}
        baseline_target = next((t for t in (opt_data.get("targets") or [])
                                if t.get("kind") == "baseline"), None)
        c.check("rollback_options_baseline",
                status_code == 200 and baseline_target is not None
                and baseline_target.get("version") == "1.0.0"
                and baseline_target.get("schema_action") == "switch",
                f"HTTP {status_code} targets={opt_data.get('targets')}")
        status_code, rolled, _ = session.json_request(
            "POST", "/api/v1/app/update/rollback", {"target": "baseline"})
        c.check("rollback_switch_accepted", status_code == 200 and rolled.get("success") is True,
                f"HTTP {status_code} body={str(rolled)[:300]}")
        health, status = wait_running_state(base_url, container, session, admin_user,
                                            admin_password, "1.0.0", "baseline", args.timeout)
        report["baseline_rollback_health"] = health
        c.equal("baseline_rollback_version", health.get("version"), "1.0.0")
        c.equal("baseline_rollback_source", status.get("code_source"), "baseline")
        c.check("baseline_rollback_links_cleared",
                not current_link.is_symlink() and not (updates / "previous").is_symlink(),
                f"current={current_link.is_symlink()} previous={(updates / 'previous').is_symlink()}")
        c.check("overlay_dir_retained_after_switch", version_dir.is_dir(),
                f"dir={version_dir}")
        c.equal("db_revision_after_switch",
                sqlite_scalar(data_dir / "movieclaw.db", "SELECT version_num FROM alembic_version"),
                ALEMBIC_HEAD)

        # --- 4. re-apply, advance schema, restore tier ---------------------
        upstream.set_latest("1.0.1")
        status_code, applied, _ = session.json_request("POST", "/api/v1/app/update/apply")
        c.check("reapply_1_0_1_accepted", status_code == 200 and applied.get("success") is True,
                f"HTTP {status_code} body={str(applied)[:300]}")
        health, status = wait_running_state(base_url, container, session, admin_user,
                                            admin_password, "1.0.1", "overlay", args.timeout)
        write_alembic_revision(data_dir / "movieclaw.db", "m6future0001")
        c.equal("simulated_migration_applied",
                sqlite_scalar(data_dir / "movieclaw.db", "SELECT version_num FROM alembic_version"),
                "m6future0001")

        status_code, options, _ = session.json_request("GET", "/api/v1/app/update/rollback/options")
        opt_data = options.get("data") or {}
        baseline_target = next((t for t in (opt_data.get("targets") or [])
                                if t.get("kind") == "baseline"), None)
        c.check("rollback_options_restore",
                status_code == 200 and baseline_target is not None
                and baseline_target.get("schema_action") == "restore"
                and bool(baseline_target.get("backup_taken_at")),
                f"HTTP {status_code} targets={opt_data.get('targets')}")
        status_code, refused, _ = session.json_request(
            "POST", "/api/v1/app/update/rollback", {"target": "baseline"})
        refused_key = str(refused.get("message_key") or "")
        c.check("restore_requires_confirmation",
                status_code == 400 and refused_key == "errors.appUpdate.rollbackRequiresBackup",
                f"HTTP {status_code} body={str(refused)[:300]}")

        status_code, restored, _ = session.json_request(
            "POST", "/api/v1/app/update/rollback", {"target": "baseline", "restore_backup": True})
        c.check("restore_request_accepted", status_code == 200 and restored.get("success") is True,
                f"HTTP {status_code} body={str(restored)[:300]}")
        health, status = wait_running_state(base_url, container, session, admin_user,
                                            admin_password, "1.0.0", "baseline", args.timeout)
        report["restore_health"] = health
        c.equal("restore_health_version", health.get("version"), "1.0.0")
        c.equal("restore_db_revision",
                sqlite_scalar(data_dir / "movieclaw.db", "SELECT version_num FROM alembic_version"),
                ALEMBIC_HEAD)
        c.check("restore_state_files_cleared",
                not (updates / "state" / "restore-pending.json").exists()
                and not (updates / "state" / "restore-in-progress.json").exists(),
                f"state={sorted(p.name for p in (updates / 'state').glob('*'))}")
        migrated_archives = []
        for path in sorted((updates / "backup").glob("movieclaw-v1.0.1-*.db")):
            sidecar_path = Path(str(path) + ".json")
            if not sidecar_path.is_file():
                continue
            sidecar = json.loads(sidecar_path.read_text(encoding="utf-8"))
            if sidecar.get("alembic_rev") == "m6future0001":
                migrated_archives.append(path)
        c.check("migrated_db_archived", len(migrated_archives) >= 1,
                f"archives={[p.name for p in migrated_archives]}")
        if migrated_archives:
            c.equal("migrated_archive_revision",
                    sqlite_scalar(migrated_archives[-1], "SELECT version_num FROM alembic_version"),
                    "m6future0001")
        # Admin/session still usable after restore.
        session.login(admin_user, admin_password)
        status_code, me, _ = session.json_request("GET", "/api/v1/auth/me")
        c.check("admin_usable_after_restore", status_code == 200 and me.get("success") is True,
                f"HTTP {status_code} body={str(me)[:200]}")

        # --- 5. tampered signature rejected --------------------------------
        upstream.set_latest("1.0.3")
        status_code, check_bad, _ = session.json_request("POST", "/api/v1/app/update/check")
        bad_key = str(check_bad.get("message_key") or "")
        c.check("tampered_signature_check_rejected",
                status_code == 400 and bad_key == "errors.appUpdate.signatureInvalid",
                f"HTTP {status_code} body={str(check_bad)[:300]}")
        status_code, apply_bad, _ = session.json_request("POST", "/api/v1/app/update/apply")
        apply_key = str(apply_bad.get("message_key") or "")
        c.check("tampered_signature_apply_rejected",
                status_code == 400 and apply_key == "errors.appUpdate.signatureInvalid",
                f"HTTP {status_code} body={str(apply_bad)[:300]}")
        time.sleep(1.0)
        c.check("tampered_version_not_installed",
                not (updates / "versions" / "v1.0.3").exists(),
                f"versions={sorted(p.name for p in (updates / 'versions').glob('*'))}")
        health = health_once(base_url)
        c.check("still_healthy_after_rejected_update",
                health is not None and health.get("version") == "1.0.0",
                f"health={health}")
        report["final_status"] = api_status(base_url, session, admin_user, admin_password)

    except Exception as exc:  # noqa: BLE001
        c.check("drill_completed", False, f"{type(exc).__name__}: {exc}")
        report["error"] = f"{type(exc).__name__}: {exc}"
        try:
            report["container_logs_tail"] = container_logs(container, 200)[-4000:]
        except Exception:  # noqa: BLE001
            pass
    finally:
        report["upstream_requests"] = upstream.request_paths()
        upstream.stop()
        if not args.keep:
            remove_container(container)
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
            print(f"kept work dir {work_dir} and container {container}", file=sys.stderr)
    return 0 if c.ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
