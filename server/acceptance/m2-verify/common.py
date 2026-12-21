#!/usr/bin/env python3
"""Shared helpers for the independent M2 acceptance scripts (stdlib only).

Reuses the stdlib helpers from ``server/acceptance/m1-verify/common.py``
(HTTP Session, Recorder, frozen-contract constants, credential profiles) and
adds M2-specific helpers: JSON request helpers, job polling, SSE streaming
reader and scope checks against the M2 declared endpoint template.

No Go/Python server implementation is imported; live scripts must only point
at disposable seeded databases.
"""

from __future__ import annotations

import http.client
import importlib.util
import json
import socket
import sys
import time
import urllib.parse
from pathlib import Path

HERE = Path(__file__).resolve().parent
M1_DIR = HERE.parent / "m1-verify"


def _load_m1_common():
    path = M1_DIR / "common.py"
    if not path.is_file():
        raise RuntimeError(
            f"missing {path}; run M2 assets from the test branch that also carries server/acceptance/m1-verify/"
        )
    spec = importlib.util.spec_from_file_location("m1_accept_common", path)
    module = importlib.util.module_from_spec(spec)
    assert spec.loader is not None
    spec.loader.exec_module(module)
    return module


_m1 = _load_m1_common()

PROFILES = _m1.PROFILES
FROZEN_SPEC_SHA16 = _m1.FROZEN_SPEC_SHA16
FROZEN_SPEC_FILE_SHA256 = _m1.FROZEN_SPEC_FILE_SHA256
FROZEN_SPEC_VERSION = _m1.FROZEN_SPEC_VERSION
Session = _m1.Session
Recorder = _m1.Recorder
header = _m1.header
parse_json = _m1.parse_json
security_header_problems = _m1.security_header_problems
error_envelope_problems = _m1.error_envelope_problems
success_envelope_problems = _m1.success_envelope_problems
load_json = _m1.load_json
main_wrapper = _m1.main_wrapper
spec_operations = _m1.spec_operations
load_declared = _m1.load_declared
declared_keys = _m1.declared_keys
template_keys = _m1.template_keys
credentials = _m1.credentials
HTTP_METHODS = _m1.HTTP_METHODS
fill_api_path = _m1.fill_api_path
is_declared = _m1.is_declared
auth_matrix = _m1.auth_matrix
jellyfin_routes = _m1.jellyfin_routes
cookie_header_value = _m1.cookie_header_value
header_values = _m1.header_values

TERMINAL_STATUSES = {"succeeded", "failed", "cancelled", "blocked"}
ACTIVE_STATUSES = {"queued", "running", "retry_wait", "cancelling", "waiting", "blocked"}


def add_m2_args(parser, *, base_required: bool = True) -> None:
    _m1.add_common_args(parser, base_required=base_required)
    parser.add_argument(
        "--declared",
        type=Path,
        default=None,
        help="per-PR declared endpoint manifest (used to decide whether optional checks run)",
    )


def in_declared(manifest: dict | None, method: str, path: str, *, kind: str = "api") -> bool:
    """True when the endpoint is in scope for this run.

    With a declaration manifest, only declared endpoints are in scope.
    Without one, every endpoint used by the scripts is treated as required
    (the template's required core).
    """
    if manifest and manifest.get("declared"):
        return (kind, method.upper(), path) in declared_keys(manifest)
    return True


def load_m2_template() -> dict:
    return load_json(HERE / "declared_endpoints.json")


def session_for(base: str, username: str, password: str, *, timeout: float = 30.0) -> Session:
    sess = Session(base, timeout=timeout)
    ok, detail = sess.login(username, password)
    if not ok:
        raise RuntimeError(detail)
    return sess


def request_json(
    session: Session,
    method: str,
    path: str,
    *,
    body=None,
    headers: dict[str, str] | None = None,
    timeout: float | None = None,
    expect: int | tuple[int, ...] | None = None,
):
    """Send a request and decode JSON. Returns (status, parsed_body_or_None, headers, raw)."""
    status, raw, resp_headers = session.request(method, path, body=body, headers=headers, timeout=timeout)
    parsed = parse_json(raw)
    if expect is not None:
        allowed = (expect,) if isinstance(expect, int) else tuple(expect)
        if status not in allowed:
            raise AssertionError(f"{method} {path}: status={status} expected={allowed} body={raw[:400]!r}")
    return status, parsed, resp_headers, raw


def data_of(parsed) -> object:
    if isinstance(parsed, dict) and parsed.get("success") is True and "data" in parsed:
        return parsed.get("data")
    return None


def unwrap(session: Session, method: str, path: str, *, body=None, headers=None, timeout=None, expect=(200,)):
    """Request an ApiResponse and return (data, parsed, status, headers). Raises AssertionError on non-2xx or envelope error."""
    status, parsed, resp_headers, raw = request_json(
        session, method, path, body=body, headers=headers, timeout=timeout, expect=expect
    )
    problems = success_envelope_problems(parsed)
    if problems:
        raise AssertionError(f"{method} {path}: envelope problems {problems}; body={raw[:300]!r}")
    return data_of(parsed), parsed, status, resp_headers


def get_job(session: Session, job_id: str):
    try:
        data, _, _, _ = unwrap(session, "GET", f"/api/v1/jobs/{job_id}")
        return data
    except Exception:  # noqa: BLE001
        return None


def wait_job(session: Session, job_id: str, *, timeout: float = 90.0, poll: float = 0.25, until=None):
    """Poll GET /api/v1/jobs/{id} until terminal (or ``until(job)``) or timeout.

    Returns the last JobView dict (or None if never readable).
    """
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        job = get_job(session, job_id)
        if isinstance(job, dict):
            last = job
            status = job.get("status")
            if until is not None:
                if until(job):
                    return job
            elif status in TERMINAL_STATUSES:
                return job
        time.sleep(poll)
    return last


def wait_until(predicate, *, timeout: float = 20.0, interval: float = 0.2):
    deadline = time.monotonic() + timeout
    last = None
    while time.monotonic() < deadline:
        last = predicate()
        if last:
            return last
        time.sleep(interval)
    return last


def job_events(session: Session, job_id: str, after: int = 0, limit: int = 200) -> list[dict]:
    data, _, _, _ = unwrap(
        session, "GET", f"/api/v1/jobs/{job_id}/events?after={after}&limit={limit}"
    )
    return list((data or {}).get("items") or [])


class SSEStream:
    """Minimal stdlib SSE client for GET /api/v1/jobs/stream."""

    def __init__(
        self,
        base_url: str,
        path: str,
        *,
        cookie: str | None = None,
        headers: dict[str, str] | None = None,
        timeout: float = 35.0,
    ) -> None:
        parsed = urllib.parse.urlsplit(base_url)
        self.base = base_url
        self.conn = http.client.HTTPConnection(
            parsed.hostname, parsed.port or 80, timeout=timeout
        )
        req_headers = {"Accept": "text/event-stream", "Cache-Control": "no-cache"}
        if cookie:
            req_headers["Cookie"] = f"movieclaw_session={cookie}"
        if headers:
            req_headers.update(headers)
        self.conn.request("GET", path, headers=req_headers)
        self.resp = self.conn.getresponse()
        self.status = self.resp.status
        self.headers = {k: v for k, v in self.resp.getheaders()}
        self.content_type = self.resp.getheader("Content-Type")
        self.raw_head = b""
        self._sock = self.conn.sock

    def read_body(self, limit: int = 4096) -> bytes:
        try:
            return self.resp.read(limit)
        except Exception:  # noqa: BLE001
            return b""

    def read_event(self, timeout: float | None = None) -> dict:
        """Read one SSE event/comment. Returns a dict with kind event|comment|timeout|eof."""
        if self._sock is not None and timeout is not None:
            try:
                self._sock.settimeout(max(0.05, timeout))
            except OSError:
                pass
        event_name = None
        event_id = None
        data_lines: list[str] = []
        raw_lines: list[str] = []
        try:
            while True:
                line = self.resp.readline()
                if not line:
                    if data_lines or event_name or event_id:
                        return {
                            "kind": "event",
                            "event": event_name or "message",
                            "id": event_id,
                            "data": "\n".join(data_lines),
                            "raw": raw_lines,
                        }
                    return {"kind": "eof"}
                text = line.decode("utf-8", errors="replace").rstrip("\r\n")
                raw_lines.append(text)
                if text == "":
                    if data_lines or event_name or event_id:
                        return {
                            "kind": "event",
                            "event": event_name or "message",
                            "id": event_id,
                            "data": "\n".join(data_lines),
                            "raw": raw_lines,
                        }
                    continue
                if text.startswith(":"):
                    return {"kind": "comment", "text": text[1:].strip(), "raw": [text]}
                field, sep, value = text.partition(":")
                if sep and value.startswith(" "):
                    value = value[1:]
                if field == "event":
                    event_name = value
                elif field == "id":
                    event_id = value
                elif field == "data":
                    data_lines.append(value)
                # retry / unknown fields ignored
        except (socket.timeout, TimeoutError):
            return {"kind": "timeout"}
        except OSError as exc:
            return {"kind": "eof", "error": str(exc)}

    def read_until(self, predicate, *, timeout: float = 35.0) -> tuple[list[dict], bool]:
        """Collect events until predicate(events) is truthy or timeout."""
        events: list[dict] = []
        deadline = time.monotonic() + timeout
        while time.monotonic() < deadline:
            remaining = max(0.05, deadline - time.monotonic())
            item = self.read_event(timeout=min(remaining, 5.0))
            kind = item.get("kind")
            if kind == "timeout":
                if predicate(events):
                    return events, True
                continue
            if kind == "eof":
                return events, bool(predicate(events))
            events.append(item)
            if predicate(events):
                return events, True
        return events, bool(predicate(events))

    def close(self) -> None:
        try:
            self.resp.close()
        except Exception:  # noqa: BLE001
            pass
        try:
            self.conn.close()
        except Exception:  # noqa: BLE001
            pass


def parse_sse_job_payload(event: dict) -> dict | None:
    if event.get("kind") != "event" or event.get("event") != "job":
        return None
    try:
        return json.loads(event.get("data") or "")
    except (ValueError, TypeError):
        return None


__all__ = [name for name in dir() if not name.startswith("_")]
