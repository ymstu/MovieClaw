#!/usr/bin/env python3
"""Long-running M6.5 soak driver for the MovieClaw Go server (stdlib only).

Runs against a disposable seeded container prepared by ``prepare_soak.py`` and
continuously exercises:

* default-dataset read paths (libraries/items/facets/detail/search),
* soak-library scan/organize/metadata refresh against the fake TMDB upstream,
* subscriptions + fake qBittorrent downloader verification/tasks,
* local software transcode sessions with cancellation and playlist probes,
* remote transcode worker WebSocket dispatch, heartbeats, stop and disconnect,
* signed WASM plugin upload/approve/settings/events/dead-letter/replay/disable,
* periodic plugin and builtin scheduler tasks,
* jobs/push/search SSE heartbeats and framing,

while sampling main-process RSS, goroutines, fds, child ffmpeg/ffprobe/seconv
processes, cgroup memory/CPU, SQLite DB/WAL/SHM and cache directory sizes.

Outputs ``soak_report.json`` and ``samples.jsonl`` and exits non-zero when a
gate fails. Run ONLY against a disposable soak container, never production.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import http.client
import http.cookiejar
import json
import math
import os
import random
import re
import select
import shutil
import signal
import socket
import sqlite3
import statistics
import struct
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from collections import deque
from datetime import datetime, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
ACCEPTANCE = HERE.parent
if str(ACCEPTANCE) not in sys.path:
    sys.path.insert(0, str(ACCEPTANCE))

COOKIE_NAME = "movieclaw_session"
DEFAULT_ADMIN = ("admin", "s3cret-pass")
DEFAULT_MEMBER = ("family", "family-pass-1")
DEFAULT_WORKER_TOKEN = "mclaw_soak_worker_token_1"
DEFAULT_PUSH_TOKEN = "mclaw_soak_android_token_1"

PLUGIN_FIXTURES = {
    "com.movieclaw.soak.echo": ("soak_echo.mcwasm", ["kv", "push", "schedule", "settings"]),
    "com.movieclaw.soak.fail": ("soak_fail.mcwasm", ["push"]),
    "com.movieclaw.soak.loop": ("soak_loop.mcwasm", ["push"]),
}

# Client capability that cannot direct-play h264/mkv and therefore forces a
# tier-3 transcode plan.
TRANSCODE_CAPABILITY = {
    "video": [{"codec": "vp9", "max_height": 1080}],
    "audio": [{"codec": "aac"}],
    "containers": ["mp4"],
    "mse": "full",
    "native_hls": True,
}

REQUIRED_CHECKS = [
    "sse_jobs_heartbeat",
    "sse_push_heartbeat",
    "sse_search_framing",
    "local_cancel_reaps_ffmpeg",
    "plugin_upload_approve",
    "plugin_fail_dead_letter",
    "plugin_timeout_dead_letter",
    "plugin_dead_letter_replay_fails",
    "plugin_disabled_state",
    "plugin_settings_mask_secret",
    "plugin_schedule_ran",
    "builtin_schedule_ran",
    "worker_connected_heartbeat",
    "remote_stop_job_stop",
    "worker_disconnect_fails_session",
]


def now_iso() -> str:
    return datetime.now(timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def as_dict(body) -> dict:
    return body if isinstance(body, dict) else {}


def data_of(body):
    d = as_dict(body)
    if d.get("success") is True:
        return d.get("data")
    return None


def mean(values: list[float]) -> float | None:
    vals = [float(v) for v in values if v is not None and not math.isnan(float(v))]
    if not vals:
        return None
    return sum(vals) / len(vals)


def median(values: list[float]) -> float | None:
    vals = [float(v) for v in values if v is not None and not math.isnan(float(v))]
    if not vals:
        return None
    return statistics.median(vals)


def slope_per_min(points: list[tuple[float, float]]) -> float | None:
    pts = [(x, y) for x, y in points if y is not None]
    if len(pts) < 3:
        return None
    mx = sum(p[0] for p in pts) / len(pts)
    my = sum(p[1] for p in pts) / len(pts)
    denom = sum((p[0] - mx) ** 2 for p in pts)
    if denom <= 0:
        return None
    num = sum((p[0] - mx) * (p[1] - my) for p in pts)
    return num / denom


def increasing_ratio(values: list[float]) -> float | None:
    vals = [float(v) for v in values if v is not None]
    if len(vals) < 2:
        return None
    inc = sum(1 for a, b in zip(vals, vals[1:]) if b > a)
    return inc / (len(vals) - 1)


class LoopStats:
    def __init__(self):
        self.lock = threading.Lock()
        self.loops: dict[str, dict] = {}

    def add(self, loop: str, ok: bool, ms: float, error: str | None = None) -> None:
        with self.lock:
            d = self.loops.get(loop)
            if d is None:
                d = {
                    "requests": 0, "errors": 0, "total_ms": 0.0, "max_ms": 0.0,
                    "error_samples": [],
                }
                self.loops[loop] = d
            d["requests"] += 1
            d["total_ms"] += ms
            if ms > d["max_ms"]:
                d["max_ms"] = ms
            if not ok:
                d["errors"] += 1
                if error and len(d["error_samples"]) < 12:
                    d["error_samples"].append({"at": now_iso(), "error": error[:500]})

    def snapshot(self) -> dict:
        with self.lock:
            out = {}
            for name, d in sorted(self.loops.items()):
                req = d["requests"]
                out[name] = {
                    "requests": req,
                    "errors": d["errors"],
                    "error_rate": round(d["errors"] / req, 6) if req else 0.0,
                    "avg_ms": round(d["total_ms"] / req, 3) if req else 0.0,
                    "max_ms": round(d["max_ms"], 3),
                    "error_samples": list(d["error_samples"]),
                }
            return out


class SharedState:
    def __init__(self):
        self.lock = threading.RLock()
        self.checks: dict[str, dict] = {}
        self.worker_online = threading.Event()
        self.stop_event = threading.Event()
        self.session_lock = threading.Lock()
        self.active_sessions = 0
        self.busy_background = 0
        self.worker = None
        self.loop_stats = LoopStats()
        self.context: dict = {}
        self.sse_connections: list = []
        self.sse_lock = threading.Lock()

    def check(self, name: str, ok: bool, detail: str = "") -> None:
        with self.lock:
            prev = self.checks.get(name)
            # Keep the first passing result; always keep latest failure detail.
            if prev and prev.get("ok") and ok:
                return
            self.checks[name] = {"ok": bool(ok), "detail": detail[:1000], "at": now_iso()}

    def add_session(self, delta: int) -> None:
        with self.lock:
            self.active_sessions = max(0, self.active_sessions + delta)

    def add_busy(self, delta: int) -> None:
        with self.lock:
            self.busy_background = max(0, self.busy_background + delta)

    def register_sse(self, conn) -> None:
        with self.sse_lock:
            self.sse_connections.append(conn)

    def unregister_sse(self, conn) -> None:
        with self.sse_lock:
            try:
                self.sse_connections.remove(conn)
            except ValueError:
                pass

    def close_sse(self) -> None:
        with self.sse_lock:
            conns = list(self.sse_connections)
        for conn in conns:
            try:
                conn.close()
            except Exception:
                pass


class HttpSession:
    def __init__(self, base_url: str, timeout: float = 20.0, accept_language: str = "zh-Hans"):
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
        timeout: float | None = None,
    ) -> tuple[int, bytes, dict[str, str]]:
        url = path if path.startswith("http://") or path.startswith("https://") else self.base_url + path
        req_headers = {
            "Accept": "application/json",
            "Accept-Language": self.accept_language,
            "User-Agent": "movieclaw-soak-driver/1",
        }
        if body is not None:
            req_headers["Content-Type"] = "application/json"
        if headers:
            req_headers.update(headers)
        req = urllib.request.Request(url, data=body, headers=req_headers, method=method.upper())
        opener = self.opener if use_cookies else urllib.request.build_opener()
        try:
            with opener.open(req, timeout=timeout or self.timeout) as resp:
                return resp.status, resp.read(), dict(resp.headers.items())
        except urllib.error.HTTPError as exc:
            try:
                payload = exc.read()
            except Exception:
                payload = b""
            return exc.code, payload, dict(exc.headers.items()) if exc.headers else {}
        except Exception as exc:  # noqa: BLE001
            return 0, str(exc).encode("utf-8", errors="replace"), {}

    def json_request(
        self,
        method: str,
        path: str,
        payload=None,
        *,
        headers: dict[str, str] | None = None,
        use_cookies: bool = True,
        timeout: float | None = None,
    ) -> tuple[int, dict, dict[str, str]]:
        body = None
        if payload is not None:
            body = json.dumps(payload, ensure_ascii=False).encode("utf-8")
        status, raw, hdrs = self.request(
            method, path, body=body, headers=headers, use_cookies=use_cookies, timeout=timeout
        )
        try:
            parsed = json.loads(raw.decode("utf-8")) if raw else {}
        except json.JSONDecodeError:
            parsed = {"_raw": raw.decode("utf-8", errors="replace")[:500]}
        if status == 0:
            parsed = {"_error": raw.decode("utf-8", errors="replace")[:300]}
        return status, parsed, hdrs

    def login(self, username: str, password: str) -> str:
        self.jar.clear()
        status, body, _ = self.json_request(
            "POST", "/api/v1/auth/login", {"username": username, "password": password}
        )
        cookie = next((c.value for c in self.jar if c.name == COOKIE_NAME), None)
        if status != 200 or not cookie:
            raise RuntimeError(f"login {username!r} failed: HTTP {status} body={str(body)[:300]}")
        return cookie


def api_call(
    sess: HttpSession,
    stats: LoopStats,
    loop: str,
    method: str,
    path: str,
    payload=None,
    *,
    expect: tuple[int, ...] = (200,),
    headers: dict[str, str] | None = None,
    timeout: float | None = None,
) -> tuple[int, dict, dict[str, str]]:
    t0 = time.monotonic()
    status, body, hdrs = sess.json_request(method, path, payload, headers=headers, timeout=timeout)
    ms = (time.monotonic() - t0) * 1000.0
    if status in expect:
        stats.add(loop, True, ms)
    else:
        snippet = json.dumps(body, ensure_ascii=False)[:280] if isinstance(body, dict) else str(body)[:280]
        stats.add(loop, False, ms, f"{method} {path} -> HTTP {status} {snippet}")
    return status, body, hdrs


def raw_call(
    sess: HttpSession,
    stats: LoopStats,
    loop: str,
    method: str,
    path: str,
    *,
    expect: tuple[int, ...] = (200,),
    headers: dict[str, str] | None = None,
    timeout: float | None = None,
) -> tuple[int, bytes, dict[str, str]]:
    t0 = time.monotonic()
    status, raw, hdrs = sess.request(method, path, headers=headers, timeout=timeout)
    ms = (time.monotonic() - t0) * 1000.0
    if status in expect:
        stats.add(loop, True, ms)
    else:
        stats.add(loop, False, ms, f"{method} {path} -> HTTP {status} {raw[:200]!r}")
    return status, raw, hdrs


# ---------------------------------------------------------------------------
# SSE helpers
# ---------------------------------------------------------------------------


class SSEConnection:
    def __init__(self, base_url: str, path: str, headers: dict[str, str] | None = None, connect_timeout: float = 10.0):
        parsed = urllib.parse.urlsplit(base_url)
        host = parsed.hostname or "127.0.0.1"
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        self.conn = http.client.HTTPConnection(host, port, timeout=connect_timeout)
        req_headers = {
            "Accept": "text/event-stream",
            "Cache-Control": "no-cache",
            "User-Agent": "movieclaw-soak-driver/1",
        }
        if headers:
            req_headers.update(headers)
        self.conn.request("GET", path, headers=req_headers)
        self.resp = self.conn.getresponse()
        self.status = self.resp.status
        if self.status != 200:
            body = self.resp.read(400)
            self.close()
            raise RuntimeError(f"SSE {path} HTTP {self.status}: {body[:200]!r}")
        if self.conn.sock is not None:
            self.conn.sock.settimeout(None)

    def read_event(self):
        event = None
        data_lines: list[str] = []
        comment = None
        while True:
            try:
                line = self.resp.readline()
            except Exception:
                return None
            if not line:
                return None
            text = line.decode("utf-8", errors="replace").rstrip("\r\n")
            if text == "":
                if event is not None or data_lines or comment is not None:
                    return {"event": event or "message", "data": "\n".join(data_lines), "comment": comment}
                continue
            if text.startswith(":"):
                comment = text[1:].strip()
                continue
            field, sep, value = text.partition(":")
            if sep and value.startswith(" "):
                value = value[1:]
            if field == "event":
                event = value
            elif field == "data":
                data_lines.append(value)

    def close(self) -> None:
        try:
            if self.conn.sock is not None:
                self.conn.sock.shutdown(socket.SHUT_RDWR)
        except Exception:
            pass
        try:
            self.resp.close()
        except Exception:
            pass
        try:
            self.conn.close()
        except Exception:
            pass


def sse_probe(
    base_url: str,
    path: str,
    headers: dict[str, str] | None,
    done_predicate,
    timeout: float,
) -> dict:
    started = time.monotonic()
    events: list[dict] = []
    timed_out = threading.Event()
    conn = SSEConnection(base_url, path, headers)

    def _timeout_close():
        timed_out.set()
        conn.close()

    timer = threading.Timer(timeout, _timeout_close)
    timer.daemon = True
    timer.start()
    try:
        while time.monotonic() - started < timeout + 1.0:
            ev = conn.read_event()
            if ev is None:
                break
            events.append(ev)
            if done_predicate(events, ev):
                break
    except Exception as exc:  # noqa: BLE001
        events.append({"event": "_error", "data": str(exc), "comment": None})
    finally:
        timer.cancel()
        conn.close()
    return {
        "events": events,
        "elapsed_s": round(time.monotonic() - started, 3),
        "timed_out": timed_out.is_set(),
        "closed": len(events) > 0,
    }


def has_comment(events: list[dict], text: str) -> bool:
    return any((ev.get("comment") or "") == text for ev in events)


def has_event(events: list[dict], name: str) -> bool:
    return any(ev.get("event") == name for ev in events)


def setup_sse_checks(base_url: str, admin_cookie: str, push_token: str, state: SharedState) -> None:
    results: dict[str, dict] = {}

    def _run(name: str, fn) -> None:
        try:
            results[name] = fn()
        except Exception as exc:  # noqa: BLE001
            results[name] = {"error": str(exc)}

    def jobs_probe():
        return sse_probe(
            base_url,
            "/api/v1/jobs/stream",
            {"Cookie": f"{COOKIE_NAME}={admin_cookie}"},
            lambda evs, _ev: has_event(evs, "ready") and has_comment(evs, "heartbeat"),
            timeout=45.0,
        )

    def push_probe():
        return sse_probe(
            base_url,
            "/api/v1/push/me/stream",
            {"Authorization": f"Bearer {push_token}"},
            lambda evs, _ev: has_comment(evs, "connected") and has_event(evs, "status") and has_comment(evs, "heartbeat"),
            timeout=42.0,
        )

    def search_probe():
        return sse_probe(
            base_url,
            "/api/v1/search/torrents/stream?keyword=soak-setup&no_history=true&fresh=true",
            {"Cookie": f"{COOKIE_NAME}={admin_cookie}"},
            lambda evs, _ev: has_event(evs, "done"),
            timeout=15.0,
        )

    threads = []
    for name, fn in (
        ("jobs", jobs_probe),
        ("push", push_probe),
        ("search", search_probe),
    ):
        t = threading.Thread(target=_run, args=(name, fn), name=f"sse-setup-{name}", daemon=True)
        t.start()
        threads.append(t)
    for t in threads:
        t.join()

    jobs = results.get("jobs", {})
    state.check(
        "sse_jobs_heartbeat",
        bool(not jobs.get("timed_out") and has_event(jobs.get("events", []), "ready") and has_comment(jobs.get("events", []), "heartbeat")),
        f"elapsed={jobs.get('elapsed_s')} events={[e.get('event') for e in jobs.get('events', [])][:8]} "
        f"comments={[e.get('comment') for e in jobs.get('events', []) if e.get('comment')][:4]}",
    )
    push = results.get("push", {})
    state.check(
        "sse_push_heartbeat",
        bool(
            not push.get("timed_out")
            and has_comment(push.get("events", []), "connected")
            and has_event(push.get("events", []), "status")
            and has_comment(push.get("events", []), "heartbeat")
        ),
        f"elapsed={push.get('elapsed_s')} events={[e.get('event') for e in push.get('events', [])][:8]} "
        f"comments={[e.get('comment') for e in push.get('events', []) if e.get('comment')][:4]}",
    )
    search = results.get("search", {})
    names = [e.get("event") for e in search.get("events", [])]
    state.check(
        "sse_search_framing",
        bool(not search.get("timed_out") and "start" in names and "done" in names),
        f"elapsed={search.get('elapsed_s')} events={names[:12]}",
    )


# ---------------------------------------------------------------------------
# Container sampling helpers
# ---------------------------------------------------------------------------


CONTAINER_SAMPLE_SCRIPT = r"""
main=""
children=""
for p in /proc/[0-9]*; do
  c=$(cat "$p/comm" 2>/dev/null) || continue
  pid=${p#/proc/}
  case "$c" in
    movieclaw) main="$pid" ;;
    ffmpeg|ffprobe|seconv) children="$children $c:$pid" ;;
  esac
done
echo "main_pid=$main"
echo "children=$children"
echo "procs=$(ls -d /proc/[0-9]* 2>/dev/null | wc -l)"
if [ -n "$main" ]; then
  while read key val rest; do
    case "$key" in
      VmRSS:) echo "rss_kb=$val" ;;
      VmHWM:) echo "hwm_kb=$val" ;;
      Threads:) echo "threads=$val" ;;
    esac
  done < "/proc/$main/status"
  echo "fds=$(ls /proc/$main/fd 2>/dev/null | wc -l)"
fi
"""


def container_sample(container: str, timeout: float = 8.0) -> dict:
    out = {
        "main_pid": None, "rss_mb": None, "hwm_mb": None, "threads": None,
        "fds": None, "procs": None, "children_total": None,
        "children_ffmpeg": 0, "children_ffprobe": 0, "children_seconv": 0,
        "child_details": [], "error": None,
    }
    try:
        proc = subprocess.run(
            ["docker", "exec", container, "sh", "-c", CONTAINER_SAMPLE_SCRIPT],
            capture_output=True, text=True, timeout=timeout,
        )
    except Exception as exc:  # noqa: BLE001
        out["error"] = f"docker exec failed: {exc}"
        return out
    if proc.returncode != 0:
        out["error"] = f"docker exec rc={proc.returncode}: {proc.stderr.strip()[:200]}"
        return out
    for line in proc.stdout.splitlines():
        key, sep, value = line.partition("=")
        if not sep:
            continue
        value = value.strip()
        if key == "main_pid" and value:
            out["main_pid"] = value
        elif key == "children":
            tokens = value.split()
            counts = {"ffmpeg": 0, "ffprobe": 0, "seconv": 0}
            details = []
            for tok in tokens:
                comm, _, pid = tok.partition(":")
                if comm in counts:
                    counts[comm] += 1
                    details.append(f"{comm}:{pid}")
            out["children_ffmpeg"] = counts["ffmpeg"]
            out["children_ffprobe"] = counts["ffprobe"]
            out["children_seconv"] = counts["seconv"]
            out["children_total"] = len(details)
            out["child_details"] = details
        elif key == "procs" and value.isdigit():
            out["procs"] = int(value)
        elif key == "rss_kb" and value.isdigit():
            out["rss_mb"] = round(float(value) / 1024.0, 3)
        elif key == "hwm_kb" and value.isdigit():
            out["hwm_mb"] = round(float(value) / 1024.0, 3)
        elif key == "threads" and value.isdigit():
            out["threads"] = int(value)
        elif key == "fds" and value.isdigit():
            out["fds"] = int(value)
    if out["main_pid"] is None:
        out["error"] = out["error"] or "movieclaw process not found in container"
    return out


def resolve_cgroup_dir(container: str) -> str | None:
    try:
        top = subprocess.run(
            ["docker", "top", container, "-eo", "pid,comm"],
            capture_output=True, text=True, timeout=8,
        )
        host_pid = None
        for line in top.stdout.splitlines()[1:]:
            parts = line.split()
            if len(parts) >= 2 and parts[1] == "movieclaw":
                host_pid = parts[0]
                break
        if host_pid:
            try:
                cg = Path(f"/proc/{host_pid}/cgroup").read_text(encoding="utf-8")
                for line in cg.splitlines():
                    if line.startswith("0::"):
                        rel = line.split("::", 1)[1].strip()
                        path = Path("/sys/fs/cgroup") / rel.lstrip("/")
                        if path.is_dir():
                            return str(path)
            except OSError:
                pass
        cid = subprocess.check_output(
            ["docker", "inspect", "-f", "{{.Id}}", container], text=True, timeout=8
        ).strip()
        for candidate in (
            Path(f"/sys/fs/cgroup/system.slice/docker-{cid}.scope"),
            Path(f"/sys/fs/cgroup/docker/{cid}"),
        ):
            if candidate.is_dir():
                return str(candidate)
    except Exception:  # noqa: BLE001
        return None
    return None


def read_cgroup(cgroup_dir: str | None) -> dict:
    out = {
        "cgroup_memory_current_mb": None,
        "cgroup_memory_peak_mb": None,
        "cgroup_pids_current": None,
        "cgroup_cpu_usage_usec": None,
    }
    if not cgroup_dir:
        return out

    def _int(name: str):
        try:
            return int(Path(cgroup_dir, name).read_text(encoding="utf-8").strip())
        except Exception:  # noqa: BLE001
            return None

    cur = _int("memory.current")
    peak = _int("memory.peak")
    pids = _int("pids.current")
    out["cgroup_memory_current_mb"] = round(cur / 1048576.0, 3) if cur is not None else None
    out["cgroup_memory_peak_mb"] = round(peak / 1048576.0, 3) if peak is not None else None
    out["cgroup_pids_current"] = pids
    try:
        for line in Path(cgroup_dir, "cpu.stat").read_text(encoding="utf-8").splitlines():
            key, _, val = line.partition(" ")
            if key == "usage_usec" and val.strip().isdigit():
                out["cgroup_cpu_usage_usec"] = int(val.strip())
                break
    except Exception:  # noqa: BLE001
        pass
    return out


def sample_goroutines(pprof_url: str | None) -> int | None:
    if not pprof_url:
        return None
    try:
        with urllib.request.urlopen(pprof_url.rstrip("/") + "/debug/pprof/goroutine?debug=1", timeout=4) as resp:
            raw = resp.read(4096).decode("utf-8", errors="replace")
        m = re.search(r"goroutine profile: total (\d+)", raw)
        if m:
            return int(m.group(1))
    except Exception:  # noqa: BLE001
        return None
    return None


def data_dir_stats(data_dir: Path) -> dict:
    out = {
        "data_dir_bytes": 0,
        "db_bytes": 0,
        "wal_bytes": 0,
        "shm_bytes": 0,
        "cache_bytes": 0,
        "transcode_bytes": 0,
        "metadata_bytes": 0,
        "wasm_plugins_bytes": 0,
        "uploads_bytes": 0,
        "other_bytes": 0,
        "transcode_dirs": 0,
        "cache_dirs": 0,
        "disk_free_bytes": None,
    }
    try:
        st = os.statvfs(data_dir)
        out["disk_free_bytes"] = st.f_bavail * st.f_frsize
    except OSError:
        pass
    try:
        if (data_dir / "transcodes").is_dir():
            out["transcode_dirs"] = sum(1 for p in (data_dir / "transcodes").iterdir() if p.is_dir())
        if (data_dir / "cache").is_dir():
            out["cache_dirs"] = sum(1 for p in (data_dir / "cache").iterdir() if p.is_dir())
    except OSError:
        pass
    for root, _dirs, files in os.walk(data_dir):
        rel_root = Path(root).relative_to(data_dir)
        top = rel_root.parts[0] if rel_root.parts else ""
        for name in files:
            try:
                size = os.stat(Path(root, name)).st_size
            except OSError:
                continue
            out["data_dir_bytes"] += size
            if top == "cache":
                out["cache_bytes"] += size
            elif top == "transcodes":
                out["transcode_bytes"] += size
            elif top == "metadata":
                out["metadata_bytes"] += size
            elif top == "wasm-plugins":
                out["wasm_plugins_bytes"] += size
            elif top == "uploads":
                out["uploads_bytes"] += size
            elif top == "":
                if name == "movieclaw.db":
                    out["db_bytes"] += size
                elif name == "movieclaw.db-wal":
                    out["wal_bytes"] += size
                elif name == "movieclaw.db-shm":
                    out["shm_bytes"] += size
                else:
                    out["other_bytes"] += size
            else:
                out["other_bytes"] += size
    return out


def collect_sample(
    cfg: argparse.Namespace,
    state: SharedState,
    cgroup_dir: str | None,
    started_mono: float,
    health_sess: HttpSession,
    instance_id: str | None,
) -> dict:
    elapsed = time.monotonic() - started_mono
    sample = {
        "timestamp": now_iso(),
        "elapsed_s": round(elapsed, 2),
        "active_sessions": state.active_sessions,
        "busy_background": state.busy_background,
        "worker_online": state.worker_online.is_set(),
        "health_ok": None,
        "instance_id": None,
        "goroutines": sample_goroutines(cfg.pprof_url),
    }
    try:
        st, body, _ = health_sess.json_request("GET", "/api/v1/health", timeout=5)
        sample["health_ok"] = st == 200 and as_dict(body).get("status") == "ok"
        sample["instance_id"] = as_dict(body).get("instance_id")
    except Exception:  # noqa: BLE001
        sample["health_ok"] = False
    if instance_id and sample.get("instance_id") != instance_id:
        state.check("instance_stable", False, f"expected {instance_id}, got {sample.get('instance_id')}")
    elif sample.get("instance_id"):
        state.check("instance_stable", True, f"instance_id={sample['instance_id']}")
    sample.update(container_sample(cfg.container))
    sample.update(read_cgroup(cgroup_dir))
    sample.update(data_dir_stats(Path(cfg.data_dir)))
    sample["loops"] = state.loop_stats.snapshot()
    sample["checks"] = {
        k: {"ok": v.get("ok"), "detail": v.get("detail", "")[:200]}
        for k, v in sorted(state.checks.items())
    }
    return sample


# ---------------------------------------------------------------------------
# Minimal RFC 6455 WebSocket client for the remote transcode worker
# ---------------------------------------------------------------------------


class WSClient:
    def __init__(self, base_url: str, path: str, headers: dict[str, str], timeout: float = 10.0):
        parsed = urllib.parse.urlsplit(base_url)
        host = parsed.hostname or "127.0.0.1"
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        self.sock = socket.create_connection((host, port), timeout=timeout)
        self.buf = b""
        key = base64.b64encode(os.urandom(16)).decode("ascii")
        lines = [
            f"GET {path} HTTP/1.1",
            f"Host: {host}:{port}",
            "Upgrade: websocket",
            "Connection: Upgrade",
            f"Sec-WebSocket-Key: {key}",
            "Sec-WebSocket-Version: 13",
            "User-Agent: movieclaw-soak-worker/1",
        ]
        for k, v in headers.items():
            lines.append(f"{k}: {v}")
        self.sock.sendall(("\r\n".join(lines) + "\r\n\r\n").encode("utf-8"))
        head = b""
        while b"\r\n\r\n" not in head:
            chunk = self.sock.recv(4096)
            if not chunk:
                raise RuntimeError("websocket handshake closed")
            head += chunk
        header_raw, _, rest = head.partition(b"\r\n\r\n")
        self.buf = rest
        header_lines = header_raw.decode("latin-1").split("\r\n")
        status = header_lines[0]
        if " 101 " not in status:
            raise RuntimeError(f"websocket handshake failed: {status}")
        expected = base64.b64encode(
            hashlib.sha1((key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11").encode("ascii")).digest()
        ).decode("ascii")
        accept = ""
        for line in header_lines[1:]:
            k, _, v = line.partition(":")
            if k.strip().lower() == "sec-websocket-accept":
                accept = v.strip()
        if accept != expected:
            raise RuntimeError("websocket accept mismatch")
        self.sock.settimeout(None)
        self.send_lock = threading.Lock()
        self.closed = False

    def _send_frame(self, opcode: int, payload: bytes) -> None:
        mask = os.urandom(4)
        header = bytearray([0x80 | opcode])
        n = len(payload)
        if n < 126:
            header.append(0x80 | n)
        elif n < 65536:
            header.append(0x80 | 126)
            header.extend(struct.pack("!H", n))
        else:
            header.append(0x80 | 127)
            header.extend(struct.pack("!Q", n))
        header.extend(mask)
        masked = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        with self.send_lock:
            if self.closed:
                raise RuntimeError("websocket closed")
            self.sock.sendall(bytes(header) + masked)

    def send_json(self, obj: dict) -> None:
        self._send_frame(0x1, json.dumps(obj, ensure_ascii=False).encode("utf-8"))

    def send_close(self, code: int = 1000) -> None:
        try:
            self._send_frame(0x8, struct.pack("!H", code))
        except Exception:
            pass

    def _try_parse_frame(self):
        buf = self.buf
        if len(buf) < 2:
            return None
        b1, b2 = buf[0], buf[1]
        fin = bool(b1 & 0x80)
        opcode = b1 & 0x0F
        masked = bool(b2 & 0x80)
        length = b2 & 0x7F
        offset = 2
        if length == 126:
            if len(buf) < offset + 2:
                return None
            length = struct.unpack("!H", buf[offset:offset + 2])[0]
            offset += 2
        elif length == 127:
            if len(buf) < offset + 8:
                return None
            length = struct.unpack("!Q", buf[offset:offset + 8])[0]
            offset += 8
        mask = None
        if masked:
            if len(buf) < offset + 4:
                return None
            mask = buf[offset:offset + 4]
            offset += 4
        if len(buf) < offset + length:
            return None
        payload = buf[offset:offset + length]
        self.buf = buf[offset + length:]
        if mask:
            payload = bytes(b ^ mask[i % 4] for i, b in enumerate(payload))
        return fin, opcode, payload

    def _next_frame(self, timeout: float | None) -> tuple[bool, int, bytes]:
        deadline = None if timeout is None else time.monotonic() + timeout
        while True:
            parsed = self._try_parse_frame()
            if parsed is not None:
                return parsed
            wait = None if deadline is None else max(0.0, deadline - time.monotonic())
            if wait is not None and wait <= 0:
                raise TimeoutError("websocket recv timeout")
            if deadline is not None:
                r, _, _ = select.select([self.sock], [], [], wait)
                if not r:
                    raise TimeoutError("websocket recv timeout")
            chunk = self.sock.recv(4096)
            if not chunk:
                raise EOFError("websocket closed")
            self.buf += chunk

    def recv_frame(self, timeout: float | None = None) -> tuple[int, bytes]:
        fin, opcode, payload = self._next_frame(timeout)
        if not fin:
            # Fragmented frames are not expected from the server; reassemble basic continuation.
            parts = [payload]
            while True:
                fin2, _op, p = self._next_frame(timeout)
                parts.append(p)
                if fin2:
                    break
            payload = b"".join(parts)
        return opcode, payload

    def recv_json(self, timeout: float | None = None) -> dict | None:
        while True:
            try:
                opcode, payload = self.recv_frame(timeout)
            except TimeoutError:
                return None
            if opcode == 0x9:  # ping
                self._send_frame(0xA, payload)
                continue
            if opcode == 0xA:  # pong
                continue
            if opcode == 0x8:  # close
                code = struct.unpack("!H", payload[:2])[0] if len(payload) >= 2 else None
                reason = payload[2:].decode("utf-8", errors="replace")
                raise EOFError(f"websocket close code={code} reason={reason}")
            if opcode == 0x1:
                try:
                    return json.loads(payload.decode("utf-8"))
                except json.JSONDecodeError:
                    continue
            if opcode == 0x2:
                continue

    def close_abrupt(self) -> None:
        self.closed = True
        try:
            self.sock.shutdown(socket.SHUT_RDWR)
        except Exception:
            pass
        try:
            self.sock.close()
        except Exception:
            pass

    def close(self) -> None:
        if not self.closed:
            self.send_close()
        self.closed = True
        try:
            self.sock.close()
        except Exception:
            pass


class SoakWorker:
    def __init__(self, base_url: str, token: str, worker_id: str):
        self.base_url = base_url
        self.token = token
        self.worker_id = worker_id
        self.ws: WSClient | None = None
        self.cond = threading.Condition()
        self.events: list[dict] = []
        self.jobs: dict[str, dict] = {}
        self.acks = 0
        self.heartbeats_sent = 0
        self.connected = False
        self.reader: threading.Thread | None = None
        self.last_error: str | None = None
        self.stop_reader = threading.Event()

    def connect(self) -> None:
        ws = WSClient(self.base_url, "/api/v1/transcode-worker/ws", {"Authorization": f"Bearer {self.token}"})
        self.ws = ws
        ws.send_json({
            "type": "worker.hello",
            "protocol_version": 1,
            "worker_id": self.worker_id,
            "worker_version": "0.54.0-soak",
            "platform": "soak-host",
            "arch": "arm64",
            "ffmpeg_version": "6.0-soak",
            "capabilities": {
                "backends": ["videotoolbox"],
                "encoders": ["h264_videotoolbox", "hevc_videotoolbox"],
                "max_jobs": 2,
                "segment_types": ["fmp4"],
                "progressive_segments": True,
                "server_config": True,
                "hw_decoders": ["h264", "hevc"],
                "filters": [],
                "read_options": [],
            },
        })
        deadline = time.monotonic() + 10.0
        accepted = None
        while time.monotonic() < deadline:
            msg = ws.recv_json(timeout=max(0.2, deadline - time.monotonic()))
            if msg is None:
                continue
            if msg.get("type") == "worker.accepted":
                accepted = msg
                break
            if msg.get("type") == "job.start":
                self._handle_job_start(msg)
        if accepted is None:
            ws.close()
            raise RuntimeError("worker.accepted not received")
        self.connected = True
        self.stop_reader.clear()
        self.reader = threading.Thread(target=self._reader_loop, name="soak-worker-reader", daemon=True)
        self.reader.start()

    def _handle_job_start(self, msg: dict) -> None:
        job_id = str(msg.get("job_id") or "")
        attempt = str(msg.get("attempt_id") or job_id)
        with self.cond:
            self.jobs[job_id] = {"state": "accepted", "attempt_id": attempt, "payload": msg}
            self.events.append({"type": "job.start", "job_id": job_id, "at": time.monotonic()})
            self.cond.notify_all()
        try:
            if self.ws is not None:
                self.ws.send_json({"type": "job.accepted", "job_id": job_id, "attempt_id": attempt})
        except Exception as exc:  # noqa: BLE001
            self.last_error = f"job.accepted send failed: {exc}"

    def _reader_loop(self) -> None:
        ws = self.ws
        if ws is None:
            return
        try:
            while not self.stop_reader.is_set():
                msg = ws.recv_json(timeout=0.5)
                if msg is None:
                    continue
                typ = msg.get("type")
                if typ == "job.start":
                    self._handle_job_start(msg)
                elif typ == "worker.heartbeat.ack":
                    with self.cond:
                        self.acks += 1
                        self.cond.notify_all()
                elif typ in ("job.stop", "job.pause", "job.resume"):
                    with self.cond:
                        job_id = str(msg.get("job_id") or "")
                        if typ == "job.stop" and job_id in self.jobs:
                            self.jobs[job_id]["state"] = "stopped"
                        self.events.append({"type": typ, "job_id": job_id, "at": time.monotonic()})
                        self.cond.notify_all()
                elif typ == "worker.config":
                    with self.cond:
                        self.events.append({"type": typ, "max_jobs": msg.get("max_jobs"), "at": time.monotonic()})
                        self.cond.notify_all()
        except EOFError as exc:
            self.last_error = str(exc)
        except Exception as exc:  # noqa: BLE001
            if not self.stop_reader.is_set():
                self.last_error = str(exc)
        finally:
            self.connected = False

    def heartbeat(self) -> None:
        if self.ws is None:
            return
        self.ws.send_json({
            "type": "worker.heartbeat",
            "load": {"cpu": 0.1, "memory_pressure": 0, "thermal_state": 0},
        })
        self.heartbeats_sent += 1

    def wait_ack(self, timeout: float) -> bool:
        target = self.acks + 1
        deadline = time.monotonic() + timeout
        with self.cond:
            while self.acks < target and time.monotonic() < deadline and self.connected:
                self.cond.wait(timeout=0.1)
            return self.acks >= target

    def wait_event(self, predicate, timeout: float) -> dict | None:
        deadline = time.monotonic() + timeout
        with self.cond:
            while True:
                for ev in self.events:
                    if predicate(ev):
                        return ev
                if time.monotonic() >= deadline:
                    return None
                self.cond.wait(timeout=0.1)

    def stop_event_count(self, job_id: str) -> bool:
        with self.cond:
            return any(ev.get("type") == "job.stop" and ev.get("job_id") == job_id for ev in self.events)

    def clear_events(self) -> None:
        with self.cond:
            self.events.clear()

    def close(self, abrupt: bool = False) -> None:
        self.stop_reader.set()
        ws = self.ws
        self.ws = None
        self.connected = False
        if ws is not None:
            if abrupt:
                ws.close_abrupt()
            else:
                ws.close()
        if self.reader is not None and self.reader is not threading.current_thread():
            self.reader.join(timeout=2.0)


# ---------------------------------------------------------------------------
# Setup
# ---------------------------------------------------------------------------


def wait_health(base_url: str, timeout: float = 30.0) -> dict:
    sess = HttpSession(base_url, timeout=5)
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        st, body, _ = sess.json_request("GET", "/api/v1/health")
        if st == 200 and as_dict(body).get("status") == "ok":
            return as_dict(body)
        last = (st, body)
        time.sleep(1.0)
    raise RuntimeError(f"health check failed: {last}")


def ensure_upstream(args: argparse.Namespace, output_dir: Path) -> subprocess.Popen | None:
    url = f"http://127.0.0.1:{args.fake_upstream_port}/__healthz"
    try:
        with urllib.request.urlopen(url, timeout=2) as resp:
            if resp.status == 200:
                return None
    except Exception:  # noqa: BLE001
        pass
    if args.no_spawn_upstream:
        raise RuntimeError(f"fake upstream not reachable at {url}")
    script = Path(args.fake_upstream_script)
    if not script.is_file():
        script = ACCEPTANCE / "fake_upstream.py"
    log_path = output_dir / "upstream.jsonl"
    log_path.parent.mkdir(parents=True, exist_ok=True)
    proc = subprocess.Popen(
        [
            sys.executable, str(script),
            "--host", "0.0.0.0",
            "--port", str(args.fake_upstream_port),
            "--log", str(log_path),
            "--quiet",
        ],
        stdout=subprocess.DEVNULL,
        stderr=subprocess.PIPE,
        text=True,
    )
    deadline = time.monotonic() + 10.0
    while time.monotonic() < deadline:
        try:
            with urllib.request.urlopen(url, timeout=1) as resp:
                if resp.status == 200:
                    return proc
        except Exception:  # noqa: BLE001
            if proc.poll() is not None:
                stderr = proc.stderr.read() if proc.stderr else ""
                raise RuntimeError(f"fake upstream exited rc={proc.returncode}: {stderr[:300]}")
            time.sleep(0.2)
    proc.terminate()
    raise RuntimeError("fake upstream did not become healthy")


def setup_policy_and_remote(admin: HttpSession, stats: LoopStats) -> None:
    st, body, _ = api_call(admin, stats, "setup", "PUT", "/api/v1/playback/policy", {
        "software_transcode_enabled": True,
        "trickplay_enabled": False,
        "transcode_cache_enabled": True,
        "reel_clips_enabled": False,
    })
    if st != 200:
        raise RuntimeError(f"set playback policy failed: HTTP {st} {body}")
    st, body, _ = api_call(admin, stats, "setup", "PUT", "/api/v1/transcode-worker/config", {
        "enabled": True,
        "base_url": "https://mc.example.com",
    })
    if st != 200:
        raise RuntimeError(f"enable remote transcode failed: HTTP {st} {body}")


def setup_scheduler(admin: HttpSession, stats: LoopStats) -> dict:
    # Disable reconcile/purge on the disposable default dataset and enable the
    # harmless task-run cleanup on a short interval so builtin scheduling runs.
    tasks = {}
    for key, payload in (
        ("library_reconcile", {"enabled": False, "trigger_type": "interval", "interval_seconds": 21600}),
        ("library_recycle_purge", {"enabled": False, "trigger_type": "interval", "interval_seconds": 3600}),
        ("cleanup_task_runs", {"enabled": True, "trigger_type": "interval", "interval_seconds": 60}),
    ):
        st, body, _ = api_call(admin, stats, "setup", "PUT", f"/api/v1/scheduled-tasks/{key}", payload, expect=(200,))
        tasks[key] = {"status": st, "ok": st == 200, "body": str(body)[:200]}
    return tasks


def setup_push(push_token: str, base_url: str, stats: LoopStats) -> dict:
    sess = HttpSession(base_url, timeout=15)
    st, body, _ = api_call(
        sess, stats, "setup", "PUT", "/api/v1/push/me/registration",
        {"permission": "authorized", "stream": True},
        headers={"Authorization": f"Bearer {push_token}"},
    )
    return {"status": st, "ok": st == 200, "body": str(body)[:300]}


def setup_soak_libraries(admin: HttpSession, member: HttpSession, stats: LoopStats, args, state: SharedState) -> dict:
    st, body, _ = api_call(admin, stats, "setup", "GET", "/api/v1/libraries?scope=all")
    if st != 200:
        raise RuntimeError(f"list libraries failed: HTTP {st} {body}")
    libs = data_of(body) or []
    by_name = {str(lib.get("name")): lib for lib in libs if isinstance(lib, dict)}
    container_media = str(args.container_media_dir).rstrip("/") or "/media"
    specs = [
        ("Soak Movies", "movie", f"{container_media}/soak/movie"),
        ("Soak Shows", "tv", f"{container_media}/soak/tv"),
    ]
    created = []
    for name, kind, root in specs:
        lib = by_name.get(name)
        if lib is None:
            st, body, _ = api_call(admin, stats, "setup", "POST", "/api/v1/libraries", {
                "name": name, "kind": kind, "root_paths": [root],
            }, expect=(200, 201, 202))
            if st not in (200, 201, 202):
                raise RuntimeError(f"create library {name} failed: HTTP {st} {body}")
            lib = data_of(body)
            if not isinstance(lib, dict):
                raise RuntimeError(f"create library {name} returned no data: {body}")
        created.append((name, kind, int(lib["id"]), lib))

    # Wait for initial scan jobs to finish and items to appear.
    result = {"movie": None, "tv": None}
    deadline = time.monotonic() + 90.0
    for name, kind, lib_id, _lib in created:
        items = []
        while time.monotonic() < deadline:
            st, body, _ = api_call(admin, stats, "setup", "GET", f"/api/v1/libraries/{lib_id}/items?limit=20&offset=0&sort=title&order=asc")
            if st == 200:
                items = data_of(body) or []
                if items:
                    break
            time.sleep(1.0)
        if not items:
            raise RuntimeError(f"soak library {name} ({lib_id}) has no items after scan")
        first = items[0]
        result[kind] = {
            "library_id": lib_id,
            "name": name,
            "item_id": int(first.get("media_item_id") or 0),
            "file_id": int(first.get("primary_file_id") or 0),
            "title": first.get("title"),
            "items": [
                {
                    "item_id": int(it.get("media_item_id") or 0),
                    "file_id": int(it.get("primary_file_id") or 0),
                    "title": it.get("title"),
                }
                for it in items
                if isinstance(it, dict)
            ],
        }
    return result


def gather_default_dataset(admin: HttpSession, member: HttpSession, stats: LoopStats, soak_library_ids: set[int]) -> dict:
    def _collect(sess: HttpSession, scope: str, limit_libs: int) -> list[dict]:
        st, body, _ = api_call(sess, stats, "setup", "GET", f"/api/v1/libraries?scope={scope}")
        if st != 200:
            return []
        libs = data_of(body) or []
        chosen = []
        for lib in libs:
            if not isinstance(lib, dict):
                continue
            lib_id = int(lib.get("id") or 0)
            if lib_id in soak_library_ids:
                continue
            stats_obj = lib.get("stats") or {}
            if int(stats_obj.get("item_count") or 0) <= 0:
                continue
            chosen.append(lib)
            if len(chosen) >= limit_libs:
                break
        out = []
        for lib in chosen:
            lib_id = int(lib["id"])
            entry = {
                "library_id": lib_id,
                "name": lib.get("name"),
                "kind": lib.get("kind"),
                "item_count": int((lib.get("stats") or {}).get("item_count") or 0),
                "items": [],
            }
            st, body, _ = api_call(sess, stats, "setup", "GET", f"/api/v1/libraries/{lib_id}/items?limit=12&offset=0&sort=title&order=asc")
            if st == 200:
                for it in (data_of(body) or []):
                    if isinstance(it, dict) and it.get("media_item_id"):
                        entry["items"].append({
                            "item_id": int(it["media_item_id"]),
                            "file_id": int(it.get("primary_file_id") or 0),
                            "title": it.get("title"),
                        })
            out.append(entry)
        return out

    admin_libs = _collect(admin, "all", 14)
    member_libs = _collect(member, "visible", 8)
    return {"admin": admin_libs, "member": member_libs}


def setup_downloader(admin: HttpSession, stats: LoopStats, upstream_container_url: str) -> dict:
    name = "Soak qBittorrent"
    st, body, _ = api_call(admin, stats, "setup", "GET", "/api/v1/downloaders")
    existing = None
    if st == 200:
        for row in (data_of(body) or []):
            if isinstance(row, dict) and row.get("name") == name:
                existing = row
                break
    dl_id = int(existing["id"]) if existing else 0
    if not existing:
        st, body, _ = api_call(admin, stats, "setup", "POST", "/api/v1/downloaders", {
            "name": name,
            "client_type": "qbittorrent",
            "url": upstream_container_url,
            "username": "soak",
            "password": "soak-password",
            "save_path": "/downloads",
        }, expect=(200, 201, 202))
        if st not in (200, 201, 202):
            raise RuntimeError(f"create downloader failed: HTTP {st} {body}")
        row = data_of(body)
        if isinstance(row, dict) and row.get("id"):
            dl_id = int(row["id"])
    deadline = time.monotonic() + 20.0
    last_status = None
    while time.monotonic() < deadline:
        st, body, _ = api_call(admin, stats, "setup", "GET", "/api/v1/downloaders")
        rows = data_of(body) or [] if st == 200 else []
        row = next((r for r in rows if isinstance(r, dict) and r.get("name") == name), None)
        if row is None and dl_id:
            row = next((r for r in rows if isinstance(r, dict) and int(r.get("id") or 0) == dl_id), None)
        if row:
            dl_id = int(row.get("id") or dl_id)
            last_status = row.get("status")
            if last_status == "active":
                return {"id": dl_id, "status": last_status, "version": row.get("version")}
            if last_status == "failed":
                st, _, _ = api_call(admin, stats, "setup", "POST", f"/api/v1/downloaders/{dl_id}/verify", {}, expect=(200, 409))
                time.sleep(0.5)
        time.sleep(0.5)
    raise RuntimeError(f"downloader verification did not become active: id={dl_id} status={last_status}")


def ensure_plugins(admin: HttpSession, stats: LoopStats, fixtures_dir: Path, state: SharedState) -> dict:
    st, body, _ = api_call(admin, stats, "setup", "GET", "/api/v1/wasm-plugins")
    if st != 200:
        raise RuntimeError(f"list plugins failed: HTTP {st} {body}")
    existing = {}
    for view in (data_of(body) or {}).get("items", []) if isinstance(data_of(body), dict) else []:
        if isinstance(view, dict) and view.get("id"):
            existing[str(view["id"])] = view
    result = {}
    for plugin_id, (filename, perms) in PLUGIN_FIXTURES.items():
        view = existing.get(plugin_id)
        need_approve = False
        if view is None:
            raw = (fixtures_dir / filename).read_bytes()
            t0 = time.monotonic()
            st, raw_resp, _ = admin.request(
                "POST", "/api/v1/wasm-plugins/packages", body=raw,
                headers={
                    "Content-Type": "application/octet-stream",
                    "X-MovieClaw-Filename": filename,
                },
            )
            ms = (time.monotonic() - t0) * 1000.0
            try:
                body = json.loads(raw_resp.decode("utf-8")) if raw_resp else {}
            except json.JSONDecodeError:
                body = {"_raw": raw_resp.decode("utf-8", errors="replace")[:500]}
            if st == 409:
                # Version already exists from an earlier partial run.
                stats.add("setup", True, ms)
            elif st == 200:
                stats.add("setup", True, ms)
            else:
                stats.add("setup", False, ms, f"upload {plugin_id} -> HTTP {st} {str(body)[:200]}")
                raise RuntimeError(f"upload plugin {plugin_id} failed: HTTP {st} {body}")
            need_approve = True
        elif view.get("pending_version") or not view.get("active_version") or view.get("state") not in ("active", "disabled"):
            need_approve = True
        if need_approve:
            # Approve pending version if present (or if plugin missing/pending).
            st, body, _ = api_call(
                admin, stats, "setup", "POST", f"/api/v1/wasm-plugins/packages/{plugin_id}/approve",
                {"permissions": perms}, expect=(200, 409),
            )
            if st == 409:
                # Already active with no pending version.
                pass
            elif st != 200:
                raise RuntimeError(f"approve plugin {plugin_id} failed: HTTP {st} {body}")
        st, body, _ = api_call(admin, stats, "setup", "GET", f"/api/v1/wasm-plugins/{plugin_id}")
        view = data_of(body) if st == 200 else None
        if isinstance(view, dict) and view.get("active_version") and view.get("state") in ("active", "disabled") and not view.get("enabled"):
            st_e, body_e, _ = api_call(
                admin, stats, "setup", "PUT", f"/api/v1/wasm-plugins/{plugin_id}/enabled",
                {"enabled": True}, expect=(200,),
            )
            if st_e == 200:
                view = data_of(body_e) if isinstance(data_of(body_e), dict) else view
        if not isinstance(view, dict) or view.get("state") != "active" or not view.get("enabled"):
            raise RuntimeError(f"plugin {plugin_id} not active/enabled after approve: {body}")
        result[plugin_id] = view
    state.check(
        "plugin_upload_approve",
        all(result[p].get("state") == "active" and result[p].get("enabled") for p in PLUGIN_FIXTURES),
        "plugins=" + ", ".join(f"{p}:{result[p].get('version')}" for p in sorted(result)),
    )
    return result


def trigger_favorite(member: HttpSession, stats: LoopStats, loop: str, item_id: int) -> bool:
    st, body, _ = api_call(member, stats, loop, "POST", "/api/v1/playback/marks", {
        "media_item_id": item_id,
        "favorite": True,
    }, expect=(200,))
    return st == 200


def sqlite_rows(db_path: Path, sql: str, params: tuple = ()) -> list[tuple]:
    if not db_path.is_file():
        return []
    try:
        conn = sqlite3.connect(str(db_path), timeout=5.0)
        try:
            conn.execute("PRAGMA busy_timeout=5000")
            return list(conn.execute(sql, params).fetchall())
        finally:
            conn.close()
    except sqlite3.Error:
        return []


def plugin_dead_letters(admin: HttpSession, stats: LoopStats, plugin_id: str) -> list[dict]:
    st, body, _ = api_call(admin, stats, "setup", "GET", f"/api/v1/wasm-plugins/{plugin_id}/dead-letters?limit=50")
    if st != 200:
        return []
    items = (data_of(body) or {}).get("items", []) if isinstance(data_of(body), dict) else []
    return [it for it in items if isinstance(it, dict)]


def setup_plugin_probes(admin: HttpSession, member: HttpSession, stats: LoopStats, soak: dict, state: SharedState) -> dict:
    echo_id = "com.movieclaw.soak.echo"
    fail_id = "com.movieclaw.soak.fail"
    loop_id = "com.movieclaw.soak.loop"
    item_id = int(soak["movie"]["item_id"])

    # Echo settings: verify secret masking.
    st, body, _ = api_call(admin, stats, "setup", "PUT", f"/api/v1/wasm-plugins/{echo_id}/settings", {
        "values": {"label": "soak-setup", "secret": "soak-secret-value"},
    })
    settings_ok = st == 200
    st2, body2, _ = api_call(admin, stats, "setup", "GET", f"/api/v1/wasm-plugins/{echo_id}/settings")
    vals = (data_of(body2) or {}).get("values", {}) if st2 == 200 and isinstance(data_of(body2), dict) else {}
    masked = vals.get("secret") == "********" and "soak-secret-value" not in json.dumps(body2)
    state.check(
        "plugin_settings_mask_secret",
        bool(settings_ok and st2 == 200 and masked and vals.get("label") == "soak-setup"),
        f"put={st} get={st2} values={vals}",
    )

    # Ensure fail/loop are enabled, trigger one favorite event, wait for dead letters.
    for pid in (fail_id, loop_id):
        api_call(admin, stats, "setup", "PUT", f"/api/v1/wasm-plugins/{pid}/enabled", {"enabled": True})
    fail_before = {int(d.get("id") or 0) for d in plugin_dead_letters(admin, stats, fail_id)}
    loop_before = {int(d.get("id") or 0) for d in plugin_dead_letters(admin, stats, loop_id)}
    trigger_favorite(member, stats, "setup", item_id)
    fail_letter = None
    loop_letter = None
    deadline = time.monotonic() + 25.0
    while time.monotonic() < deadline:
        f_letters = [d for d in plugin_dead_letters(admin, stats, fail_id) if int(d.get("id") or 0) not in fail_before]
        l_letters = [d for d in plugin_dead_letters(admin, stats, loop_id) if int(d.get("id") or 0) not in loop_before]
        if f_letters and l_letters:
            fail_letter = f_letters[0]
            loop_letter = l_letters[0]
            break
        time.sleep(1.0)
    state.check(
        "plugin_fail_dead_letter",
        bool(fail_letter and int(fail_letter.get("attempts") or 0) == 3),
        f"letter={fail_letter}",
    )
    state.check(
        "plugin_timeout_dead_letter",
        bool(loop_letter and int(loop_letter.get("attempts") or 0) == 3 and "timeout" in str(loop_letter.get("error") or "").lower()),
        f"letter={loop_letter}",
    )

    # Replay the failing dead letter: replay must fail and leave it unresolved.
    if fail_letter:
        letter_id = int(fail_letter.get("id") or 0)
        st, body, _ = api_call(
            admin, stats, "setup", "POST",
            f"/api/v1/wasm-plugins/{fail_id}/dead-letters/{letter_id}/replay", {},
            expect=(200, 400, 409, 500, 502, 503),
        )
        after = next((d for d in plugin_dead_letters(admin, stats, fail_id) if int(d.get("id") or 0) == letter_id), None)
        state.check(
            "plugin_dead_letter_replay_fails",
            bool(st != 200 and after and not after.get("resolved_at") and int(after.get("attempts") or 0) > int(fail_letter.get("attempts") or 0)),
            f"status={st} body={str(body)[:200]} after={after}",
        )
    else:
        state.check("plugin_dead_letter_replay_fails", False, "no fail dead letter to replay")

    # Disable failing consumers; echo remains enabled for events/schedules.
    disabled_ok = True
    details = []
    for pid in (fail_id, loop_id):
        st, body, _ = api_call(admin, stats, "setup", "PUT", f"/api/v1/wasm-plugins/{pid}/enabled", {"enabled": False})
        view = data_of(body) if st == 200 else None
        ok = st == 200 and isinstance(view, dict) and view.get("enabled") is False
        disabled_ok = disabled_ok and ok
        details.append(f"{pid}:status={st},enabled={view.get('enabled') if isinstance(view, dict) else None}")
    state.check("plugin_disabled_state", disabled_ok, "; ".join(details))
    return {"fail_letter": fail_letter, "loop_letter": loop_letter}


def setup_local_cancel_probe(member: HttpSession, stats: LoopStats, soak: dict, cfg, state: SharedState) -> None:
    file_id = int(soak["movie"]["file_id"])
    state.add_session(1)
    try:
        st, body, _ = api_call(member, stats, "setup", "POST", "/api/v1/playback/sessions", {
            "file_id": file_id,
            "capability": TRANSCODE_CAPABILITY,
            "start_ms": 0,
            "device_id": "soak-local-setup",
        }, expect=(200,))
        sess_id = (data_of(body) or {}).get("session_id") if st == 200 else None
        if not sess_id:
            state.check("local_cancel_reaps_ffmpeg", False, f"session start failed: HTTP {st} {str(body)[:300]}")
            return
        child_seen = False
        child_detail = None
        deadline = time.monotonic() + 5.0
        while time.monotonic() < deadline:
            info = container_sample(cfg.container)
            if (info.get("children_ffmpeg") or 0) > 0:
                child_seen = True
                child_detail = info.get("child_details")
                break
            time.sleep(0.15)
        st_del, body_del, _ = api_call(member, stats, "setup", "DELETE", f"/api/v1/playback/sessions/{sess_id}", expect=(200,))
        reaped = False
        reaped_detail = None
        deadline = time.monotonic() + 6.0
        while time.monotonic() < deadline:
            info = container_sample(cfg.container)
            if (info.get("children_total") or 0) == 0:
                reaped = True
                reaped_detail = info
                break
            time.sleep(0.2)
        state.check(
            "local_cancel_reaps_ffmpeg",
            bool(child_seen and st_del == 200 and reaped),
            f"child_seen={child_seen} child_detail={child_detail} delete_status={st_del} "
            f"reaped={reaped} body={str(body_del)[:120]} final={reaped_detail}",
        )
    finally:
        state.add_session(-1)


# ---------------------------------------------------------------------------
# Workload threads
# ---------------------------------------------------------------------------


def reader_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    loop_name: str,
    username: str,
    password: str,
    libraries: list[dict],
    rng: random.Random,
) -> None:
    sess = HttpSession(cfg.base_url, timeout=20)
    try:
        sess.login(username, password)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop_name, False, 0.0, f"login failed: {exc}")
        return
    queries = ["某", "a", "the", "测试", "movie"]
    if not libraries:
        # Fallback: keep exercising generic read endpoints.
        while not state.stop_event.is_set():
            api_call(sess, state.loop_stats, loop_name, "GET", "/api/v1/playback/up-next?limit=20")
            api_call(sess, state.loop_stats, loop_name, "GET", "/api/v1/playback/favorites?limit=50")
            api_call(sess, state.loop_stats, loop_name, "GET", "/api/v1/libraries?scope=visible")
            state.stop_event.wait(rng.uniform(0.4, 0.9))
        return
    step = 0
    while not state.stop_event.is_set():
        step += 1
        lib = rng.choice(libraries)
        lib_id = int(lib["library_id"])
        api_call(sess, state.loop_stats, loop_name, "GET", f"/api/v1/libraries/{lib_id}")
        api_call(
            sess, state.loop_stats, loop_name, "GET",
            f"/api/v1/libraries/{lib_id}/items?limit=24&offset=0&sort=title&order=asc",
        )
        if step % 5 == 0 and int(lib.get("item_count") or 0) <= 600:
            api_call(sess, state.loop_stats, loop_name, "GET", f"/api/v1/libraries/{lib_id}/facets")
        if step % 7 == 0:
            api_call(sess, state.loop_stats, loop_name, "GET", f"/api/v1/libraries/{lib_id}/item-index")
        items = lib.get("items") or []
        if items:
            item = rng.choice(items)
            item_id = int(item["item_id"])
            api_call(sess, state.loop_stats, loop_name, "GET", f"/api/v1/libraries/{lib_id}/items/{item_id}")
            api_call(sess, state.loop_stats, loop_name, "GET", f"/api/v1/playback/items/{item_id}")
        if step % 3 == 0:
            q = urllib.parse.quote(rng.choice(queries))
            api_call(sess, state.loop_stats, loop_name, "GET", f"/api/v1/search/library?q={q}&limit=24")
        if step % 11 == 0:
            api_call(sess, state.loop_stats, loop_name, "GET", "/api/v1/libraries?scope=visible")
            if loop_name == "reader_admin":
                api_call(sess, state.loop_stats, loop_name, "GET", "/api/v1/jobs?limit=20")
        state.stop_event.wait(rng.uniform(0.25, 0.7))


def wait_job_done(sess: HttpSession, stats: LoopStats, loop: str, job_id: str, timeout: float = 30.0) -> str | None:
    if not job_id:
        return None
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        st, body, _ = api_call(sess, stats, loop, "GET", f"/api/v1/jobs/{job_id}", expect=(200, 404))
        if st == 404:
            return "missing"
        if st == 200:
            view = data_of(body) or {}
            status = str(view.get("status") or "")
            if status in ("succeeded", "failed", "cancelled"):
                return status
        time.sleep(0.4)
    return "timeout"


def refresh_soak_ids(admin: HttpSession, stats: LoopStats, loop: str, soak: dict, kind: str) -> None:
    info = soak.get(kind) or {}
    lib_id = int(info.get("library_id") or 0)
    if not lib_id:
        return
    st, body, _ = api_call(
        admin, stats, loop, "GET",
        f"/api/v1/libraries/{lib_id}/items?limit=20&offset=0&sort=title&order=asc",
        expect=(200,),
    )
    if st != 200:
        return
    items = [it for it in (data_of(body) or []) if isinstance(it, dict) and it.get("media_item_id")]
    if not items:
        return
    first = items[0]
    if first.get("media_item_id"):
        info["item_id"] = int(first["media_item_id"])
    if first.get("primary_file_id"):
        info["file_id"] = int(first["primary_file_id"])
    info["items"] = [
        {
            "item_id": int(it.get("media_item_id") or 0),
            "file_id": int(it.get("primary_file_id") or 0),
            "title": it.get("title"),
        }
        for it in items
    ]
    soak[kind] = info


def library_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    username: str,
    password: str,
    soak: dict,
    rng: random.Random,
) -> None:
    loop = "library"
    admin = HttpSession(cfg.base_url, timeout=25)
    member = HttpSession(cfg.base_url, timeout=20)
    try:
        admin.login(username, password)
        member.login(*DEFAULT_MEMBER)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop, False, 0.0, f"login failed: {exc}")
        return
    cycle = 0
    while not state.stop_event.is_set():
        cycle += 1
        kind = "movie" if cycle % 2 == 1 else "tv"
        info = soak[kind]
        lib_id = int(info["library_id"])
        item_id = int(info["item_id"])
        file_id = int(info["file_id"])
        state.add_busy(1)
        try:
            # Scan
            st, body, _ = api_call(
                admin, state.loop_stats, loop, "POST", f"/api/v1/libraries/{lib_id}/scan", {},
                expect=(200, 202, 409),
            )
            if st in (200, 202):
                wait_job_done(admin, state.loop_stats, loop, str((data_of(body) or {}).get("job_id") or ""))
            refresh_soak_ids(admin, state.loop_stats, loop, soak, kind)

            # Organize preview + start
            api_call(admin, state.loop_stats, loop, "POST", f"/api/v1/libraries/{lib_id}/file-organization-preview", {})
            st, body, _ = api_call(
                admin, state.loop_stats, loop, "POST", f"/api/v1/libraries/{lib_id}/file-organizations", {},
                expect=(200, 202, 409),
            )
            if st in (200, 202):
                wait_job_done(admin, state.loop_stats, loop, str((data_of(body) or {}).get("job_id") or ""))
            refresh_soak_ids(admin, state.loop_stats, loop, soak, kind)
            info = soak[kind]
            item_id = int(info["item_id"])
            file_id = int(info["file_id"])

            # Library metadata refresh (hits fake TMDB) and occasional item refresh
            st, body, _ = api_call(
                admin, state.loop_stats, loop, "POST", f"/api/v1/libraries/{lib_id}/metadata/refresh", {},
                expect=(200, 202, 409),
            )
            if st in (200, 202):
                wait_job_done(admin, state.loop_stats, loop, str((data_of(body) or {}).get("job_id") or ""))
            if cycle % 3 == 0:
                st, body, _ = api_call(
                    admin, state.loop_stats, loop, "POST",
                    f"/api/v1/libraries/{lib_id}/items/{item_id}/metadata/refresh", {},
                    expect=(200, 202, 409),
                )
                if st in (200, 202):
                    wait_job_done(admin, state.loop_stats, loop, str((data_of(body) or {}).get("job_id") or ""))

            # Playback progress emits playback.started for plugin events.
            extra = {"season_number": 1, "episode_number": 1} if kind == "tv" else {}
            api_call(member, state.loop_stats, loop, "POST", "/api/v1/playback/progress", {
                "media_item_id": item_id,
                "file_id": file_id,
                "event": "start",
                "position_ms": rng.choice([0, 1000, 2000]),
                "device_id": "soak-progress",
                **extra,
            })
            api_call(member, state.loop_stats, loop, "POST", "/api/v1/playback/progress", {
                "media_item_id": item_id,
                "file_id": file_id,
                "event": "progress",
                "position_ms": rng.choice([3000, 5000, 8000]),
                "device_id": "soak-progress",
                **extra,
            })
            api_call(member, state.loop_stats, loop, "POST", "/api/v1/playback/progress", {
                "media_item_id": item_id,
                "file_id": file_id,
                "event": "stop",
                "position_ms": 9000,
                "device_id": "soak-progress",
                **extra,
            })
            # Detail view emits library.item.viewed for the echo plugin.
            api_call(member, state.loop_stats, loop, "GET", f"/api/v1/libraries/{lib_id}/items/{item_id}")
        finally:
            state.add_busy(-1)
        state.stop_event.wait(rng.uniform(0.8, 1.8))


def subscriptions_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    username: str,
    password: str,
    downloader_id: int,
    rng: random.Random,
) -> None:
    loop = "subscriptions"
    admin = HttpSession(cfg.base_url, timeout=20)
    try:
        admin.login(username, password)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop, False, 0.0, f"login failed: {exc}")
        return
    cycle = 0
    while not state.stop_event.is_set():
        cycle += 1
        ref = "tmdb:movie:300" if cycle % 2 == 1 else "tmdb:tv:200"
        create_payload = {"title_ref": ref}
        if cycle % 2 == 0:
            create_payload["selected_seasons"] = [1]
        st, body, _ = api_call(
            admin, state.loop_stats, loop, "POST", "/api/v1/subscriptions",
            create_payload, expect=(200, 201, 409),
        )
        sub_id = None
        if st in (200, 201):
            data = data_of(body) or {}
            sub = data.get("subscription") if isinstance(data, dict) else None
            if isinstance(sub, dict):
                sub_id = sub.get("id")
        elif st == 409:
            # A previous subscription for the same title already exists.
            want_tmdb = 300 if "movie" in ref else 200
            st2, body2, _ = api_call(admin, state.loop_stats, loop, "GET", "/api/v1/subscriptions")
            if st2 == 200:
                rows = [r for r in (data_of(body2) or []) if isinstance(r, dict)]
                match = None
                for row in rows:
                    media = row.get("media") if isinstance(row.get("media"), dict) else {}
                    if row.get("tmdb_id") == want_tmdb or media.get("tmdb_id") == want_tmdb:
                        match = row
                        break
                if match is None and rows:
                    match = rows[0]
                if match:
                    sub_id = match.get("id")
        if sub_id:
            api_call(
                admin, state.loop_stats, loop, "POST",
                f"/api/v1/subscriptions/{sub_id}/missing-resource-searches", {},
                expect=(200, 400),
            )
            api_call(admin, state.loop_stats, loop, "GET", f"/api/v1/subscriptions/{sub_id}")
            api_call(admin, state.loop_stats, loop, "GET", f"/api/v1/subscriptions/{sub_id}/activities")
            api_call(admin, state.loop_stats, loop, "DELETE", f"/api/v1/subscriptions/{sub_id}", expect=(200, 404))
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/subscriptions")

        # Downloader verification/tasks/delete-create churn.
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/downloaders")
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/downloaders/tasks")
        if downloader_id and cycle % 4 == 0:
            st, _, _ = api_call(
                admin, state.loop_stats, loop, "POST", f"/api/v1/downloaders/{downloader_id}/verify", {},
                expect=(200, 409),
            )
            deadline = time.monotonic() + 8.0
            while time.monotonic() < deadline and not state.stop_event.is_set():
                st2, body2, _ = api_call(admin, state.loop_stats, loop, "GET", "/api/v1/downloaders")
                if st2 == 200:
                    row = next(
                        (r for r in (data_of(body2) or []) if isinstance(r, dict) and int(r.get("id") or 0) == downloader_id),
                        None,
                    )
                    if row and row.get("status") == "active":
                        break
                time.sleep(0.4)
        state.stop_event.wait(rng.uniform(1.0, 2.2))


def local_transcode_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    username: str,
    password: str,
    soak: dict,
    rng: random.Random,
) -> None:
    loop = "local_transcode"
    member = HttpSession(cfg.base_url, timeout=25)
    try:
        member.login(*DEFAULT_MEMBER)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop, False, 0.0, f"login failed: {exc}")
        return
    files = [
        int(soak["movie"]["file_id"]),
        int(soak["tv"]["file_id"]),
    ]
    starts = [0, 4000, 9000]
    cycle = 0
    while not state.stop_event.is_set():
        if state.worker_online.is_set():
            state.stop_event.wait(0.4)
            continue
        cycle += 1
        file_id = files[cycle % len(files)]
        start_ms = rng.choice(starts)
        with state.session_lock:
            if state.worker_online.is_set() or state.stop_event.is_set():
                continue
            state.add_session(1)
            try:
                st, body, _ = api_call(
                    member, state.loop_stats, loop, "POST", "/api/v1/playback/sessions", {
                        "file_id": file_id,
                        "capability": TRANSCODE_CAPABILITY,
                        "start_ms": start_ms,
                        "device_id": "soak-local-device",
                    }, expect=(200, 409, 429),
                )
                data = data_of(body) if st == 200 else None
                sess_id = data.get("session_id") if isinstance(data, dict) else None
                if not sess_id:
                    # Capacity conflicts are expected only during transitions.
                    state.stop_event.wait(0.5)
                    continue
                stream_url = data.get("stream_url")
                master_url = data.get("master_url")
                action = cycle % 5
                if action in (0, 1, 2):
                    # Fast cancel path: kill ffmpeg while it is still producing.
                    state.stop_event.wait(rng.uniform(0.12, 0.35))
                elif action == 3:
                    api_call(member, state.loop_stats, loop, "POST", f"/api/v1/playback/sessions/{sess_id}/ping", {})
                    if stream_url:
                        raw_call(member, state.loop_stats, loop, "GET", stream_url)
                    state.stop_event.wait(rng.uniform(0.2, 0.5))
                else:
                    if master_url:
                        raw_call(member, state.loop_stats, loop, "GET", master_url)
                    if stream_url:
                        raw_call(member, state.loop_stats, loop, "GET", stream_url)
                    state.stop_event.wait(rng.uniform(0.5, 1.2))
                api_call(member, state.loop_stats, loop, "DELETE", f"/api/v1/playback/sessions/{sess_id}", expect=(200, 404))
            finally:
                state.add_session(-1)
        state.stop_event.wait(rng.uniform(0.25, 0.7))


def remote_transcode_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    username: str,
    password: str,
    soak: dict,
    rng: random.Random,
) -> None:
    loop = "remote_worker"
    member = HttpSession(cfg.base_url, timeout=25)
    try:
        member.login(*DEFAULT_MEMBER)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop, False, 0.0, f"login failed: {exc}")
        return
    files = [int(soak["movie"]["file_id"]), int(soak["tv"]["file_id"])]
    online_window = max(12.0, float(cfg.worker_online_seconds))
    offline_window = max(8.0, float(cfg.worker_offline_seconds))
    cycle = 0
    while not state.stop_event.is_set():
        worker = SoakWorker(cfg.base_url, cfg.worker_token, f"soak-worker-{cfg.worker_slot}")
        state.worker = worker
        try:
            worker.connect()
        except Exception as exc:  # noqa: BLE001
            state.loop_stats.add(loop, False, 0.0, f"worker connect failed: {exc}")
            worker.close()
            state.worker_online.clear()
            state.stop_event.wait(min(5.0, offline_window))
            continue
        state.worker_online.set()
        online_started = time.monotonic()
        last_hb = 0.0
        abrupt = False
        try:
            while not state.stop_event.is_set() and time.monotonic() - online_started < online_window and not abrupt:
                now = time.monotonic()
                if now - last_hb >= 5.0:
                    try:
                        worker.heartbeat()
                        last_hb = now
                        if worker.wait_ack(2.5):
                            state.check(
                                "worker_connected_heartbeat",
                                True,
                                f"acks={worker.acks} heartbeats={worker.heartbeats_sent}",
                            )
                        else:
                            state.check("worker_connected_heartbeat", False, "heartbeat ack timeout")
                    except Exception as exc:  # noqa: BLE001
                        state.check("worker_connected_heartbeat", False, f"heartbeat send failed: {exc}")
                if state.stop_event.is_set():
                    break
                with state.session_lock:
                    if state.stop_event.is_set() or not worker.connected:
                        break
                    cycle += 1
                    file_id = files[cycle % len(files)]
                    state.add_session(1)
                    try:
                        st, body, _ = api_call(
                            member, state.loop_stats, loop, "POST", "/api/v1/playback/sessions", {
                                "file_id": file_id,
                                "capability": TRANSCODE_CAPABILITY,
                                "start_ms": rng.choice([0, 4000]),
                                "device_id": "soak-remote-device",
                            }, expect=(200, 409, 429),
                        )
                        data = data_of(body) if st == 200 else None
                        sess_id = data.get("session_id") if isinstance(data, dict) else None
                        if not sess_id:
                            state.stop_event.wait(0.6)
                            continue
                        token = None
                        stream_url = data.get("stream_url")
                        if isinstance(stream_url, str):
                            q = urllib.parse.parse_qs(urllib.parse.urlsplit(stream_url).query)
                            token = (q.get("token") or [None])[0]
                        diag = {}
                        if token:
                            st_d, body_d, _ = api_call(
                                member, state.loop_stats, loop, "GET",
                                f"/api/v1/playback/sessions/{sess_id}/diagnostics?token={urllib.parse.quote(token)}",
                                expect=(200,),
                            )
                            if st_d == 200:
                                diag = data_of(body_d) or {}
                        job_id = diag.get("job_id") if isinstance(diag, dict) else None
                        # Abrupt worker disconnect on every 3rd remote session.
                        if cycle % 3 == 0:
                            worker.close(abrupt=True)
                            state.worker_online.clear()
                            abrupt = True
                            time.sleep(0.6)
                            segment_status = None
                            playlist_status = None
                            if stream_url:
                                pl_st, pl_raw, _ = raw_call(member, state.loop_stats, loop, "GET", stream_url, expect=(200, 404))
                                playlist_status = pl_st
                                if pl_st == 200:
                                    seg_path = first_segment_path(pl_raw.decode("utf-8", errors="replace"), sess_id)
                                    if seg_path:
                                        seg_st, _, _ = raw_call(member, state.loop_stats, loop, "GET", seg_path, expect=(200, 404, 409, 500, 502, 503))
                                        segment_status = seg_st
                            time.sleep(0.6)
                            failed_diag = {}
                            if token:
                                st_d, body_d, _ = api_call(
                                    member, state.loop_stats, loop, "GET",
                                    f"/api/v1/playback/sessions/{sess_id}/diagnostics?token={urllib.parse.quote(token)}",
                                    expect=(200, 404),
                                )
                                if st_d == 200:
                                    failed_diag = data_of(body_d) or {}
                            api_call(member, state.loop_stats, loop, "DELETE", f"/api/v1/playback/sessions/{sess_id}", expect=(200, 404))
                            failed_ok = (
                                playlist_status == 200
                                and segment_status is not None
                                and segment_status != 200
                                and str(failed_diag.get("session_state") or "") == "failed"
                            )
                            state.check(
                                "worker_disconnect_fails_session",
                                failed_ok,
                                f"playlist={playlist_status} segment={segment_status} diag_state={failed_diag.get('session_state')} "
                                f"session_error={failed_diag.get('session_error')} worker_error={worker.last_error}",
                            )
                        else:
                            # Normal stop must deliver job.stop to the worker.
                            st_del, _, _ = api_call(
                                member, state.loop_stats, loop, "DELETE",
                                f"/api/v1/playback/sessions/{sess_id}", expect=(200, 404),
                            )
                            stop_seen = False
                            if job_id:
                                stop_seen = worker.wait_event(
                                    lambda ev: ev.get("type") == "job.stop" and ev.get("job_id") == job_id,
                                    timeout=2.0,
                                ) is not None
                            state.check(
                                "remote_stop_job_stop",
                                bool(st_del == 200 and stop_seen),
                                f"delete={st_del} job_id={job_id} stop_seen={stop_seen} location={diag.get('execution_location')}",
                            )
                    finally:
                        state.add_session(-1)
                state.stop_event.wait(rng.uniform(1.8, 2.6))
        finally:
            worker.close(abrupt=abrupt)
            state.worker_online.clear()
            state.worker = None
            if worker.acks > 0:
                state.check("worker_connected_heartbeat", True, f"acks={worker.acks}")
        if state.stop_event.is_set():
            break
        state.stop_event.wait(offline_window)


def first_segment_path(playlist_text: str, session_id: str) -> str | None:
    for line in playlist_text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        if line.startswith("http://") or line.startswith("https://"):
            return line
        if line.startswith("/"):
            return line
        return f"/api/v1/playback/sessions/{session_id}/{line}"
    return None


def plugins_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    username: str,
    password: str,
    soak: dict,
    rng: random.Random,
) -> None:
    loop = "plugins"
    admin = HttpSession(cfg.base_url, timeout=20)
    member = HttpSession(cfg.base_url, timeout=20)
    try:
        admin.login(username, password)
        member.login(*DEFAULT_MEMBER)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop, False, 0.0, f"login failed: {exc}")
        return
    echo_id = "com.movieclaw.soak.echo"
    fail_id = "com.movieclaw.soak.fail"
    loop_id = "com.movieclaw.soak.loop"
    item_id = int(soak["movie"]["item_id"])
    started = time.monotonic()
    last_deadletter_probe = started
    last_schedule_check = 0.0
    last_echo_task = None
    while not state.stop_event.is_set():
        # Settings churn + masked secret verification.
        label = f"soak-{int(time.monotonic()) % 100000}"
        api_call(admin, state.loop_stats, loop, "PUT", f"/api/v1/wasm-plugins/{echo_id}/settings", {
            "values": {"label": label, "secret": f"secret-{label}"},
        })
        st, body, _ = api_call(admin, state.loop_stats, loop, "GET", f"/api/v1/wasm-plugins/{echo_id}/settings")
        vals = (data_of(body) or {}).get("values", {}) if st == 200 and isinstance(data_of(body), dict) else {}
        if st == 200:
            state.check(
                "plugin_settings_mask_secret",
                vals.get("secret") == "********" and vals.get("label") == label and f"secret-{label}" not in json.dumps(body),
                f"values={vals}",
            )
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/wasm-plugins")
        api_call(admin, state.loop_stats, loop, "GET", f"/api/v1/wasm-plugins/{echo_id}/logs?limit=20")
        api_call(admin, state.loop_stats, loop, "GET", f"/api/v1/wasm-plugins/{echo_id}/dead-letters?limit=20")

        # Periodically exercise re-enable -> favorite event -> dead letters -> disable.
        if time.monotonic() - last_deadletter_probe >= float(cfg.plugin_deadletter_interval):
            last_deadletter_probe = time.monotonic()
            for pid in (fail_id, loop_id):
                api_call(admin, state.loop_stats, loop, "PUT", f"/api/v1/wasm-plugins/{pid}/enabled", {"enabled": True})
            before_fail = {int(d.get("id") or 0) for d in plugin_dead_letters(admin, state.loop_stats, fail_id)}
            before_loop = {int(d.get("id") or 0) for d in plugin_dead_letters(admin, state.loop_stats, loop_id)}
            trigger_favorite(member, state.loop_stats, loop, item_id)
            deadline = time.monotonic() + 20.0
            got_fail = got_loop = False
            while time.monotonic() < deadline and not state.stop_event.is_set():
                f_items = [d for d in plugin_dead_letters(admin, state.loop_stats, fail_id) if int(d.get("id") or 0) not in before_fail]
                l_items = [d for d in plugin_dead_letters(admin, state.loop_stats, loop_id) if int(d.get("id") or 0) not in before_loop]
                if f_items and l_items:
                    got_fail = got_loop = True
                    break
                time.sleep(1.0)
            for pid in (fail_id, loop_id):
                api_call(admin, state.loop_stats, loop, "PUT", f"/api/v1/wasm-plugins/{pid}/enabled", {"enabled": False})
            state.check(
                "plugin_dead_letter_repeat",
                bool(got_fail and got_loop),
                f"fail={got_fail} loop={got_loop}",
            )

        # Poll scheduled tasks for plugin + builtin last_run_at advancement.
        if time.monotonic() - last_schedule_check >= 10.0:
            last_schedule_check = time.monotonic()
            st, body, _ = api_call(admin, state.loop_stats, loop, "GET", "/api/v1/scheduled-tasks")
            if st == 200:
                tasks = data_of(body) or []
                for task in tasks:
                    if not isinstance(task, dict):
                        continue
                    key = str(task.get("key") or "")
                    if key == "cleanup_task_runs":
                        if task.get("last_run_at"):
                            state.check("builtin_schedule_ran", True, f"last_run_at={task.get('last_run_at')} enabled={task.get('enabled')}")
            # WASM plugin schedules are not part of the builtin scheduler
            # catalog returned by the API, so read their last_run_at directly.
            for row in sqlite_rows(
                Path(cfg.data_dir) / "movieclaw.db",
                "SELECT task_key, enabled, last_run_at FROM scheduled_task WHERE task_key LIKE ?",
                ("wasm:com.movieclaw.soak.echo:%",),
            ):
                key, enabled, last_run = row
                if last_run and last_run != last_echo_task:
                    state.check("plugin_schedule_ran", True, f"key={key} last_run_at={last_run} enabled={enabled}")
                    last_echo_task = last_run
                elif last_echo_task is None:
                    last_echo_task = last_run
        state.stop_event.wait(rng.uniform(1.5, 2.5))


def scheduler_probe_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    username: str,
    password: str,
    rng: random.Random,
) -> None:
    loop = "scheduler_probe"
    admin = HttpSession(cfg.base_url, timeout=15)
    try:
        admin.login(username, password)
    except Exception as exc:  # noqa: BLE001
        state.loop_stats.add(loop, False, 0.0, f"login failed: {exc}")
        return
    while not state.stop_event.is_set():
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/scheduled-tasks")
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/jobs?limit=50")
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/jobs?active_only=true&limit=50")
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/jobs/health")
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/transcode-worker/status")
        api_call(admin, state.loop_stats, loop, "GET", "/api/v1/playback/policy")
        state.stop_event.wait(rng.uniform(6.0, 10.0))


def sse_persistent_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    kind: str,
    cookie: str | None,
    token: str | None,
    rng: random.Random,
) -> None:
    path = "/api/v1/jobs/stream" if kind == "jobs" else "/api/v1/push/me/stream"
    headers = {"Cookie": f"{COOKIE_NAME}={cookie}"} if cookie else {"Authorization": f"Bearer {token}"}
    loop = f"sse_{kind}"
    while not state.stop_event.is_set():
        started = time.monotonic()
        try:
            conn = SSEConnection(cfg.base_url, path, headers)
            state.register_sse(conn)
        except Exception as exc:  # noqa: BLE001
            state.loop_stats.add(loop, False, 0.0, f"connect failed: {exc}")
            state.stop_event.wait(1.5)
            continue
        state.loop_stats.add(loop, True, (time.monotonic() - started) * 1000.0)
        try:
            while not state.stop_event.is_set() and time.monotonic() - started < 180.0:
                ev = conn.read_event()
                if ev is None:
                    break
                if ev.get("comment") == "heartbeat":
                    state.loop_stats.add(f"{loop}_heartbeat", True, 0.0)
                if ev.get("event") == "status":
                    state.loop_stats.add(f"{loop}_status", True, 0.0)
                if ev.get("event") in ("ready", "job"):
                    state.loop_stats.add(f"{loop}_event", True, 0.0)
        finally:
            state.unregister_sse(conn)
            conn.close()
        if not state.stop_event.is_set():
            state.stop_event.wait(rng.uniform(0.5, 1.5))


def sse_search_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    cookie: str,
    rng: random.Random,
) -> None:
    loop = "sse_search"
    counter = 0
    while not state.stop_event.is_set():
        counter += 1
        started = time.monotonic()
        try:
            result = sse_probe(
                cfg.base_url,
                f"/api/v1/search/torrents/stream?keyword=soak-{counter}&no_history=true&fresh=true",
                {"Cookie": f"{COOKIE_NAME}={cookie}"},
                lambda evs, _ev: has_event(evs, "done"),
                timeout=15.0,
            )
            names = [e.get("event") for e in result.get("events", [])]
            ok = not result.get("timed_out") and "start" in names and "done" in names
            state.loop_stats.add(loop, ok, (time.monotonic() - started) * 1000.0,
                                 None if ok else f"events={names} timed_out={result.get('timed_out')}")
            if ok:
                state.check("sse_search_framing", True, f"events={names[:8]}")
        except Exception as exc:  # noqa: BLE001
            state.loop_stats.add(loop, False, (time.monotonic() - started) * 1000.0, str(exc))
        state.stop_event.wait(rng.uniform(12.0, 20.0))


# ---------------------------------------------------------------------------
# Sampler and gate evaluation
# ---------------------------------------------------------------------------


def sampler_loop(
    cfg: argparse.Namespace,
    state: SharedState,
    cgroup_dir: str | None,
    started_mono: float,
    health_sess: HttpSession,
    instance_id: str | None,
    samples: list[dict],
    samples_lock: threading.Lock,
    jsonl_fh,
) -> None:
    interval = max(2.0, float(cfg.sample_interval))
    while not state.stop_event.is_set():
        t0 = time.monotonic()
        sample = collect_sample(cfg, state, cgroup_dir, started_mono, health_sess, instance_id)
        with samples_lock:
            samples.append(sample)
            if jsonl_fh is not None:
                jsonl_fh.write(json.dumps(sample, ensure_ascii=False, sort_keys=True) + "\n")
                jsonl_fh.flush()
        elapsed = time.monotonic() - t0
        wait = interval - elapsed
        if wait > 0:
            state.stop_event.wait(wait)


def final_sample(
    cfg: argparse.Namespace,
    state: SharedState,
    cgroup_dir: str | None,
    started_mono: float,
    health_sess: HttpSession,
    instance_id: str | None,
) -> dict:
    sample = collect_sample(cfg, state, cgroup_dir, started_mono, health_sess, instance_id)
    sample["final"] = True
    return sample


def post_values(samples: list[dict], key: str, warmup: float) -> list[float]:
    return [
        float(s[key])
        for s in samples
        if not s.get("final") and s.get("elapsed_s", 0) >= warmup and s.get(key) is not None
    ]


def evaluate_gates(cfg: argparse.Namespace, state: SharedState, samples: list[dict], final: dict,
                   duration_actual: float, warmup: float) -> dict:
    post = [s for s in samples if not s.get("final") and s.get("elapsed_s", 0) >= warmup]
    if len(post) < 4:
        post = [s for s in samples if not s.get("final")]
    gates: dict[str, dict] = {}

    # RSS
    rss_vals = post_values(samples, "rss_mb", warmup)
    rss_pts = [
        (s["elapsed_s"] / 60.0, float(s["rss_mb"]))
        for s in samples
        if not s.get("final") and s.get("elapsed_s", 0) >= warmup and s.get("rss_mb") is not None
    ]
    rss_slope = slope_per_min(rss_pts)
    chunk = max(1, len(rss_vals) // 5)
    rss_baseline = mean(rss_vals[:chunk]) if rss_vals else None
    rss_steady = mean(rss_vals[-chunk:]) if rss_vals else None
    rss_peak = max(rss_vals) if rss_vals else None
    hwm_peak = max([float(s["hwm_mb"]) for s in samples if s.get("hwm_mb") is not None], default=None)
    rss_ok = (
        len(rss_vals) >= 3
        and rss_slope is not None
        and rss_slope <= float(cfg.rss_slope_limit)
        and rss_baseline is not None
        and rss_steady is not None
        and rss_steady <= rss_baseline + max(20.0, rss_baseline * 0.15)
        and rss_peak is not None
        and rss_peak <= float(cfg.rss_peak_limit)
    )
    gates["rss_no_monotonic_growth"] = {
        "ok": bool(rss_ok),
        "baseline_mb": round(rss_baseline, 3) if rss_baseline is not None else None,
        "steady_mb": round(rss_steady, 3) if rss_steady is not None else None,
        "peak_mb": round(rss_peak, 3) if rss_peak is not None else None,
        "hwm_peak_mb": round(hwm_peak, 3) if hwm_peak is not None else None,
        "slope_mb_per_min": round(rss_slope, 4) if rss_slope is not None else None,
        "increasing_ratio": round(increasing_ratio(rss_vals), 4) if increasing_ratio(rss_vals) is not None else None,
        "thresholds": {"slope_mb_per_min": float(cfg.rss_slope_limit), "peak_mb": float(cfg.rss_peak_limit)},
    }

    # Goroutines
    g_vals = post_values(samples, "goroutines", warmup)
    g_chunk = max(1, len(g_vals) // 5)
    g_baseline = mean(g_vals[:g_chunk]) if g_vals else None
    g_steady = mean(g_vals[-g_chunk:]) if g_vals else None
    g_peak = max(g_vals) if g_vals else None
    g_ok = (
        len(g_vals) >= 3
        and g_baseline is not None
        and g_steady is not None
        and g_peak is not None
        and g_steady <= g_baseline + max(30.0, g_baseline * 0.5)
        and g_peak <= float(cfg.goroutine_peak_limit)
    )
    gates["goroutines_stable"] = {
        "ok": bool(g_ok),
        "baseline": round(g_baseline, 2) if g_baseline is not None else None,
        "steady": round(g_steady, 2) if g_steady is not None else None,
        "peak": g_peak,
        "thresholds": {"peak": int(cfg.goroutine_peak_limit)},
    }

    # FDs
    fd_vals = post_values(samples, "fds", warmup)
    fd_chunk = max(1, len(fd_vals) // 5)
    fd_baseline = mean(fd_vals[:fd_chunk]) if fd_vals else None
    fd_steady = mean(fd_vals[-fd_chunk:]) if fd_vals else None
    fd_peak = max(fd_vals) if fd_vals else None
    fd_ok = (
        len(fd_vals) >= 3
        and fd_baseline is not None
        and fd_steady is not None
        and fd_peak is not None
        and fd_steady <= fd_baseline + max(16.0, fd_baseline * 0.3)
        and fd_peak <= float(cfg.fd_peak_limit)
    )
    gates["fds_stable"] = {
        "ok": bool(fd_ok),
        "baseline": round(fd_baseline, 2) if fd_baseline is not None else None,
        "steady": round(fd_steady, 2) if fd_steady is not None else None,
        "peak": fd_peak,
        "thresholds": {"peak": int(cfg.fd_peak_limit)},
    }

    # Orphan children
    idle_orphans = []
    for s in samples:
        if s.get("final") or s.get("elapsed_s", 0) < warmup:
            continue
        if int(s.get("active_sessions") or 0) == 0 and int(s.get("busy_background") or 0) == 0:
            if int(s.get("children_total") or 0) > 0:
                idle_orphans.append({
                    "elapsed_s": s.get("elapsed_s"),
                    "children": s.get("child_details"),
                })
    final_children = int(final.get("children_total") or 0)
    children_peak = max([int(s.get("children_total") or 0) for s in samples], default=0)
    gates["no_orphan_children"] = {
        "ok": bool(not idle_orphans and final_children == 0),
        "idle_orphan_samples": len(idle_orphans),
        "idle_orphan_examples": idle_orphans[:5],
        "final_children": final_children,
        "children_peak": children_peak,
    }

    # WAL
    wal_vals = post_values(samples, "wal_bytes", warmup)
    wal_max = max(wal_vals) if wal_vals else None
    wal_tail = wal_vals[-max(1, len(wal_vals) // 5):] if wal_vals else []
    wal_tail_median = median(wal_tail)
    wal_ok = (
        len(wal_vals) >= 3
        and wal_max is not None
        and wal_tail_median is not None
        and wal_max <= float(cfg.wal_max_mb) * 1048576
        and wal_tail_median <= float(cfg.wal_tail_max_mb) * 1048576
    )
    gates["wal_bounded"] = {
        "ok": bool(wal_ok),
        "max_mb": round(wal_max / 1048576, 3) if wal_max is not None else None,
        "tail_median_mb": round(wal_tail_median / 1048576, 3) if wal_tail_median is not None else None,
        "thresholds": {"max_mb": float(cfg.wal_max_mb), "tail_median_mb": float(cfg.wal_tail_max_mb)},
    }

    # Cache / transcode directories
    tr_vals = post_values(samples, "transcode_bytes", warmup)
    ca_vals = post_values(samples, "cache_bytes", warmup)
    tr_first = tr_vals[0] if tr_vals else None
    tr_last = tr_vals[-1] if tr_vals else None
    ca_first = ca_vals[0] if ca_vals else None
    ca_last = ca_vals[-1] if ca_vals else None
    tr_dirs_last = max([int(s.get("transcode_dirs") or 0) for s in samples], default=0)
    ca_dirs_last = max([int(s.get("cache_dirs") or 0) for s in samples], default=0)
    cache_ok = (
        len(tr_vals) >= 3
        and len(ca_vals) >= 3
        and tr_first is not None
        and tr_last is not None
        and ca_first is not None
        and ca_last is not None
        and tr_last <= max(float(cfg.cache_max_mb) * 1048576, tr_first * 4.0)
        and ca_last <= max(float(cfg.cache_max_mb) * 1048576, ca_first * 4.0)
        and tr_dirs_last <= int(cfg.cache_dir_limit)
        and ca_dirs_last <= int(cfg.cache_dir_limit)
    )
    gates["cache_bounded"] = {
        "ok": bool(cache_ok),
        "transcode_first_bytes": tr_first,
        "transcode_last_bytes": tr_last,
        "cache_first_bytes": ca_first,
        "cache_last_bytes": ca_last,
        "transcode_max_dirs": tr_dirs_last,
        "cache_max_dirs": ca_dirs_last,
        "thresholds": {"max_mb": float(cfg.cache_max_mb), "dir_limit": int(cfg.cache_dir_limit)},
    }

    # Health / instance / errors
    health_bad = sum(1 for s in samples if not s.get("final") and s.get("health_ok") is not True)
    health_ok = health_bad == 0 and final.get("health_ok") is True
    instance_ok = bool(state.checks.get("instance_stable", {}).get("ok", False))
    gates["health_and_instance"] = {
        "ok": bool(health_ok and instance_ok),
        "bad_health_samples": health_bad,
        "instance_check": state.checks.get("instance_stable"),
    }

    # Abnormal path checks
    checks_snapshot = {k: dict(v) for k, v in sorted(state.checks.items())}
    missing_required = [name for name in REQUIRED_CHECKS if not checks_snapshot.get(name, {}).get("ok")]
    gates["abnormal_paths"] = {
        "ok": bool(not missing_required),
        "missing_or_failed": missing_required,
        "checks": checks_snapshot,
    }

    # Workload errors: allow zero? Some loops may hit expected conflicts; require low error rate.
    loops = state.loop_stats.snapshot()
    total_req = sum(v["requests"] for v in loops.values())
    total_err = sum(v["errors"] for v in loops.values())
    error_rate = total_err / total_req if total_req else 1.0
    # Setup/transcode capacity conflicts could appear; tolerate < 1% overall and require >0 requests.
    gates["workload_errors"] = {
        "ok": bool(total_req > 0 and error_rate <= 0.01),
        "total_requests": total_req,
        "total_errors": total_err,
        "error_rate": round(error_rate, 6),
    }

    # Final state cleanup
    final_active = int(final.get("active_sessions") or 0)
    worker_closed = not state.worker_online.is_set()
    gates["cleanup"] = {
        "ok": bool(final_active == 0 and worker_closed),
        "active_sessions": final_active,
        "worker_offline": worker_closed,
    }

    passed = all(g.get("ok") for g in gates.values())
    return {
        "passed": passed,
        "gates": gates,
        "thresholds": {
            "warmup_seconds": warmup,
            "rss_slope_limit_mb_per_min": float(cfg.rss_slope_limit),
            "rss_peak_limit_mb": float(cfg.rss_peak_limit),
            "goroutine_peak_limit": int(cfg.goroutine_peak_limit),
            "fd_peak_limit": int(cfg.fd_peak_limit),
            "wal_max_mb": float(cfg.wal_max_mb),
            "wal_tail_max_mb": float(cfg.wal_tail_max_mb),
            "cache_max_mb": float(cfg.cache_max_mb),
            "cache_dir_limit": int(cfg.cache_dir_limit),
        },
        "duration_seconds": round(duration_actual, 2),
    }


# ---------------------------------------------------------------------------
# Main
# ---------------------------------------------------------------------------


def parse_args(argv: list[str] | None = None) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True, help="disposable soak server URL, e.g. http://127.0.0.1:7303")
    parser.add_argument("--container", required=True, help="disposable soak docker container name")
    parser.add_argument("--data-dir", required=True, type=Path, help="host path of the container /app/data mount")
    parser.add_argument("--media-dir", required=True, type=Path, help="host path of the container /media mount")
    parser.add_argument("--container-media-dir", default="/media", help="path of the media mount inside the container")
    parser.add_argument("--output-dir", required=True, type=Path, help="directory for soak_report.json / samples.jsonl")
    parser.add_argument("--pprof-url", default="", help="pprof base URL, e.g. http://127.0.0.1:6063")
    parser.add_argument("--duration", type=float, default=1800.0, help="soak workload duration in seconds")
    parser.add_argument("--sample-interval", type=float, default=10.0)
    parser.add_argument("--warmup-seconds", type=float, default=120.0)
    parser.add_argument("--settle-seconds", type=float, default=8.0)
    parser.add_argument("--admin-user", default=DEFAULT_ADMIN[0])
    parser.add_argument("--admin-password", default=DEFAULT_ADMIN[1])
    parser.add_argument("--member-user", default=DEFAULT_MEMBER[0])
    parser.add_argument("--member-password", default=DEFAULT_MEMBER[1])
    parser.add_argument("--worker-token", default=DEFAULT_WORKER_TOKEN)
    parser.add_argument("--push-token", default=DEFAULT_PUSH_TOKEN)
    parser.add_argument("--worker-slot", default="1")
    parser.add_argument("--worker-online-seconds", type=float, default=40.0)
    parser.add_argument("--worker-offline-seconds", type=float, default=25.0)
    parser.add_argument("--plugin-deadletter-interval", type=float, default=180.0)
    parser.add_argument("--fake-upstream-port", type=int, default=18080)
    parser.add_argument("--fake-upstream-script", default=str(ACCEPTANCE / "fake_upstream.py"))
    parser.add_argument("--no-spawn-upstream", action="store_true")
    parser.add_argument("--upstream-log", type=Path, default=None,
                        help="existing fake upstream JSONL log (useful with --no-spawn-upstream)")
    parser.add_argument("--upstream-container-url", default="", help="override URL the container uses to reach fake upstream")
    parser.add_argument("--plugin-fixtures-dir", type=Path, default=HERE / "fixtures")
    parser.add_argument("--seed", type=int, default=20261225)
    parser.add_argument("--rss-slope-limit", type=float, default=0.75)
    parser.add_argument("--rss-peak-limit", type=float, default=512.0)
    parser.add_argument("--goroutine-peak-limit", type=int, default=1000)
    parser.add_argument("--fd-peak-limit", type=int, default=512)
    parser.add_argument("--wal-max-mb", type=float, default=64.0)
    parser.add_argument("--wal-tail-max-mb", type=float, default=32.0)
    parser.add_argument("--cache-max-mb", type=float, default=64.0)
    parser.add_argument("--cache-dir-limit", type=int, default=64)
    return parser.parse_args(argv)


def main(argv: list[str] | None = None) -> int:
    cfg = parse_args(argv)
    output_dir = Path(cfg.output_dir)
    output_dir.mkdir(parents=True, exist_ok=True)
    data_dir = Path(cfg.data_dir)
    media_dir = Path(cfg.media_dir)
    if not data_dir.is_dir():
        print(f"soak_driver: data dir missing: {data_dir}", file=sys.stderr)
        return 2
    if not media_dir.is_dir():
        print(f"soak_driver: media dir missing: {media_dir}", file=sys.stderr)
        return 2

    state = SharedState()
    upstream_proc = None
    upstream_log_start = None
    jsonl_fh = None
    started_at = now_iso()
    started_mono = time.monotonic()
    interrupted = threading.Event()
    samples: list[dict] = []
    samples_lock = threading.Lock()
    threads: list[threading.Thread] = []

    def handle_signal(signum, _frame):
        interrupted.set()
        state.stop_event.set()
        state.close_sse()

    signal.signal(signal.SIGINT, handle_signal)
    signal.signal(signal.SIGTERM, handle_signal)

    report_path = output_dir / "soak_report.json"
    try:
        upstream_proc = ensure_upstream(cfg, output_dir)
        upstream_url = cfg.upstream_container_url or f"http://host.docker.internal:{cfg.fake_upstream_port}"
        upstream_log = Path(cfg.upstream_log) if cfg.upstream_log else output_dir / "upstream.jsonl"
        upstream_log_start = upstream_log.stat().st_size if upstream_log.exists() else 0

        health = wait_health(cfg.base_url, timeout=45.0)
        instance_id = health.get("instance_id")
        cgroup_dir = resolve_cgroup_dir(cfg.container)

        admin = HttpSession(cfg.base_url, timeout=25)
        member = HttpSession(cfg.base_url, timeout=25)
        admin_cookie = admin.login(cfg.admin_user, cfg.admin_password)
        member.login(cfg.member_user, cfg.member_password)

        stats = state.loop_stats
        setup_policy_and_remote(admin, stats)
        setup_scheduler_result = setup_scheduler(admin, stats)
        push_result = setup_push(cfg.push_token, cfg.base_url, stats)
        soak = setup_soak_libraries(admin, member, stats, cfg, state)
        soak_ids = {int(soak[k]["library_id"]) for k in ("movie", "tv")}
        defaults = gather_default_dataset(admin, member, stats, soak_ids)
        downloader = setup_downloader(admin, stats, upstream_url)
        plugins = ensure_plugins(admin, stats, Path(cfg.plugin_fixtures_dir), state)

        # Pre-soak SSE heartbeat probes (run while the server is quiet).
        setup_sse_checks(cfg.base_url, admin_cookie, cfg.push_token, state)
        # Pre-soak local transcode cancel/reap probe (worker is offline here).
        setup_local_cancel_probe(member, stats, soak, cfg, state)
        # Plugin dead-letter/timeout/replay/disable probes.
        setup_plugin_probes(admin, member, stats, soak, state)

        setup_summary = {
            "health": health,
            "soak_libraries": soak,
            "default_libraries": {
                "admin_count": len(defaults["admin"]),
                "member_count": len(defaults["member"]),
            },
            "downloader": downloader,
            "plugins": {k: {"version": v.get("version"), "state": v.get("state"), "enabled": v.get("enabled")} for k, v in plugins.items()},
            "scheduler": setup_scheduler_result,
            "push_registration": push_result,
            "cgroup_dir": cgroup_dir,
        }
        state.context["setup"] = setup_summary

        # Start soak window.
        soak_started_mono = time.monotonic()
        soak_started_at = now_iso()
        jsonl_fh = (output_dir / "samples.jsonl").open("w", encoding="utf-8")

        rng_seed = int(cfg.seed)
        workload_threads = [
            ("reader_admin", lambda: reader_loop(cfg, state, "reader_admin", cfg.admin_user, cfg.admin_password, defaults["admin"], random.Random(rng_seed + 1))),
            ("reader_member", lambda: reader_loop(cfg, state, "reader_member", cfg.member_user, cfg.member_password, defaults["member"], random.Random(rng_seed + 2))),
            ("library", lambda: library_loop(cfg, state, cfg.admin_user, cfg.admin_password, soak, random.Random(rng_seed + 3))),
            ("subscriptions", lambda: subscriptions_loop(cfg, state, cfg.admin_user, cfg.admin_password, int(downloader["id"]), random.Random(rng_seed + 4))),
            ("local_transcode", lambda: local_transcode_loop(cfg, state, cfg.admin_user, cfg.admin_password, soak, random.Random(rng_seed + 5))),
            ("remote_worker", lambda: remote_transcode_loop(cfg, state, cfg.admin_user, cfg.admin_password, soak, random.Random(rng_seed + 6))),
            ("plugins", lambda: plugins_loop(cfg, state, cfg.admin_user, cfg.admin_password, soak, random.Random(rng_seed + 7))),
            ("scheduler_probe", lambda: scheduler_probe_loop(cfg, state, cfg.admin_user, cfg.admin_password, random.Random(rng_seed + 8))),
            ("sse_jobs", lambda: sse_persistent_loop(cfg, state, "jobs", admin_cookie, None, random.Random(rng_seed + 9))),
            ("sse_push", lambda: sse_persistent_loop(cfg, state, "push", None, cfg.push_token, random.Random(rng_seed + 10))),
            ("sse_search", lambda: sse_search_loop(cfg, state, admin_cookie, random.Random(rng_seed + 11))),
        ]
        for name, fn in workload_threads:
            t = threading.Thread(target=fn, name=name, daemon=True)
            t.start()
            threads.append(t)

        health_sess = HttpSession(cfg.base_url, timeout=5)
        sampler = threading.Thread(
            target=sampler_loop,
            args=(cfg, state, cgroup_dir, soak_started_mono, health_sess, instance_id, samples, samples_lock, jsonl_fh),
            name="sampler",
            daemon=True,
        )
        sampler.start()
        threads.append(sampler)

        # Wait for duration or interrupt.
        deadline = soak_started_mono + max(5.0, float(cfg.duration))
        while not state.stop_event.is_set() and time.monotonic() < deadline:
            state.stop_event.wait(min(1.0, max(0.05, deadline - time.monotonic())))
        state.stop_event.set()
        state.close_sse()
        for t in threads:
            t.join(timeout=20.0)
        soak_ended_mono = time.monotonic()
        duration_actual = soak_ended_mono - soak_started_mono

        # Settle then final cleanup/orphan check.
        time.sleep(max(0.5, float(cfg.settle_seconds)))
        final = final_sample(cfg, state, cgroup_dir, soak_started_mono, health_sess, instance_id)
        with samples_lock:
            if jsonl_fh is not None:
                jsonl_fh.write(json.dumps(final, ensure_ascii=False, sort_keys=True) + "\n")
                jsonl_fh.flush()

        warmup = min(float(cfg.warmup_seconds), max(10.0, float(cfg.duration) * 0.25))
        evaluation = evaluate_gates(cfg, state, samples, final, duration_actual, warmup)

        upstream_requests = 0
        if upstream_log.exists():
            try:
                with upstream_log.open("r", encoding="utf-8") as fh:
                    fh.seek(upstream_log_start)
                    upstream_requests = sum(1 for line in fh if line.strip())
            except OSError:
                pass

        report = {
            "schema": 1,
            "ok": bool(evaluation["passed"] and not interrupted.is_set()),
            "interrupted": interrupted.is_set(),
            "started_at": started_at,
            "soak_started_at": soak_started_at,
            "soak_ended_at": now_iso(),
            "duration_seconds": round(duration_actual, 2),
            "window": {
                "planned_seconds": float(cfg.duration),
                "actual_seconds": round(duration_actual, 2),
                "sample_interval_seconds": float(cfg.sample_interval),
                "sample_count": len(samples),
                "final_sample": final,
            },
            "environment": {
                "base_url": cfg.base_url,
                "container": cfg.container,
                "data_dir": str(data_dir),
                "media_dir": str(media_dir),
                "pprof_url": cfg.pprof_url or None,
                "fake_upstream_url": upstream_url,
                "fake_upstream_requests": upstream_requests,
            },
            "setup": setup_summary,
            "workload": state.loop_stats.snapshot(),
            "evaluation": evaluation,
            "conclusion": {
                "passed": bool(evaluation["passed"] and not interrupted.is_set()),
                "summary": (
                    "All soak gates passed: RSS/goroutine/fd stable, no orphan children, "
                    "WAL/cache bounded, and abnormal paths verified."
                    if evaluation["passed"] and not interrupted.is_set()
                    else "One or more soak gates failed or the run was interrupted; see evaluation.gates."
                ),
                "failed_gates": [
                    name for name, gate in evaluation["gates"].items() if not gate.get("ok")
                ],
            },
        }
        report_path.write_text(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        summary = {
            "ok": report["ok"],
            "duration_seconds": report["duration_seconds"],
            "samples": len(samples),
            "failed_gates": report["conclusion"]["failed_gates"],
            "report": str(report_path),
            "samples_jsonl": str(output_dir / "samples.jsonl"),
        }
        print(json.dumps(summary, ensure_ascii=False, indent=2))
        return 0 if report["ok"] else 1
    except Exception as exc:  # noqa: BLE001
        state.stop_event.set()
        state.close_sse()
        error_report = {
            "schema": 1,
            "ok": False,
            "error": str(exc),
            "started_at": started_at,
            "failed_at": now_iso(),
            "setup": state.context.get("setup"),
            "workload": state.loop_stats.snapshot(),
            "checks": state.checks,
        }
        try:
            report_path.write_text(json.dumps(error_report, ensure_ascii=False, indent=2, sort_keys=True) + "\n", encoding="utf-8")
        except OSError:
            pass
        print(json.dumps(error_report, ensure_ascii=False, indent=2)[:4000], file=sys.stderr)
        return 1
    finally:
        try:
            state.close_sse()
        except Exception:
            pass
        if jsonl_fh is not None:
            try:
                jsonl_fh.close()
            except Exception:
                pass
        if upstream_proc is not None:
            try:
                upstream_proc.terminate()
                upstream_proc.wait(timeout=5)
            except Exception:
                try:
                    upstream_proc.kill()
                except Exception:
                    pass


if __name__ == "__main__":
    raise SystemExit(main())
