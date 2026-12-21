#!/usr/bin/env python3
"""Shared helpers for the independent M1 acceptance scripts (stdlib only).

These helpers deliberately do not import Go or Python server implementation
code.  They only reuse the frozen acceptance matrices/fixtures under
``server/acceptance/`` (auth_matrix, jellyfin_matrix, removed_features,
secrets_fixtures, seed_manifest).
"""

from __future__ import annotations

import argparse
import http.cookiejar
import json
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
ACCEPTANCE = HERE.parent
REPO = ACCEPTANCE.parent.parent

FROZEN_SPEC_SHA16 = "dc322d18334ee750"
FROZEN_SPEC_FILE_SHA256 = "27d4ac88d62deffbd8d78acb6e94280c5964f85e9328db4bb0d2c6a656e8a2a5"
FROZEN_SPEC_VERSION = "0.54.0"

PROFILES = {
    "manifest": {
        "admin_user": "admin",
        "admin_password": "s3cret-pass",
        "member_user": "family",
        "member_password": "family-pass-1",
        "jellyfin_server_id": "0123456789abcdef0123456789abcdef",
    },
    "dev-seed": {
        "admin_user": "admin",
        "admin_password": "movieclaw-m0-pass",
        "member_user": "viewer",
        "member_password": "movieclaw-m0-pass",
        "jellyfin_server_id": "e1d187256d85e3ee74d5c4b76d7c8e8e",
    },
}

HTTP_METHODS = {"get", "post", "put", "patch", "delete", "head", "options"}


def load_json(path: Path):
    return json.loads(Path(path).read_text(encoding="utf-8"))


def header(headers: dict[str, str], name: str) -> str | None:
    lowered = name.lower()
    for key, value in headers.items():
        if key.lower() == lowered:
            return value
    return None


def header_values(headers: dict[str, str], name: str) -> list[str]:
    lowered = name.lower()
    values: list[str] = []
    for key, value in headers.items():
        if key.lower() == lowered:
            if lowered == "set-cookie":
                values.extend(value.split("\n"))
            else:
                values.append(value)
    return values


def cookie_header_value(headers: dict[str, str], cookie_name: str) -> str | None:
    for raw in header_values(headers, "Set-Cookie"):
        first = raw.split(";", 1)[0]
        name, sep, value = first.partition("=")
        if sep and name.strip() == cookie_name:
            return value.strip().strip('"')
    return None


def parse_json(raw: bytes):
    try:
        return json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError):
        return None


def _collect_headers(message) -> dict[str, str]:
    out: dict[str, str] = {}
    for key, value in message.items():
        if key in out:
            if key.lower() == "set-cookie":
                out[key] = out[key] + "\n" + value
            else:
                out[key] = out[key] + ", " + value
        else:
            out[key] = value
    return out


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):  # noqa: D401
        return None


class Session:
    """urllib session with optional cookie jar and redirect control."""

    def __init__(
        self,
        base_url: str,
        timeout: float = 30.0,
        accept_language: str | None = "zh-Hans",
        follow_redirects: bool = True,
    ) -> None:
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.accept_language = accept_language
        self.jar = http.cookiejar.CookieJar()
        handlers: list = [urllib.request.HTTPCookieProcessor(self.jar)]
        if not follow_redirects:
            handlers.append(NoRedirect())
        self.opener = urllib.request.build_opener(*handlers)
        self.plain_opener = urllib.request.build_opener(NoRedirect() if not follow_redirects else urllib.request.HTTPHandler())

    def request(
        self,
        method: str,
        path: str,
        *,
        body=None,
        raw_body: bytes | None = None,
        headers: dict[str, str] | None = None,
        use_cookies: bool = True,
        timeout: float | None = None,
        follow_redirects: bool | None = None,
    ) -> tuple[int, bytes, dict[str, str]]:
        url = path if path.startswith("http://") or path.startswith("https://") else self.base_url + path
        req_headers = {
            "Accept": "*/*",
            "User-Agent": "movieclaw-m1-acceptance/1",
        }
        if self.accept_language is not None:
            req_headers["Accept-Language"] = self.accept_language
        data = raw_body
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            req_headers.setdefault("Content-Type", "application/json")
        if headers:
            req_headers.update(headers)
        req = urllib.request.Request(url, data=data, headers=req_headers, method=method.upper())
        if follow_redirects is None:
            opener = self.opener if use_cookies else self.plain_opener
        elif follow_redirects:
            opener = urllib.request.build_opener(
                *( [] if not use_cookies else [urllib.request.HTTPCookieProcessor(self.jar)] )
            )
        else:
            opener = urllib.request.build_opener(
                NoRedirect(),
                *([] if not use_cookies else [urllib.request.HTTPCookieProcessor(self.jar)]),
            )
        try:
            with opener.open(req, timeout=timeout or self.timeout) as resp:
                return resp.status, resp.read(), _collect_headers(resp.headers)
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read(), _collect_headers(exc.headers)
        except Exception as exc:  # noqa: BLE001
            return 0, f"request failed: {exc}".encode("utf-8"), {}

    def login(self, username: str, password: str, cookie_name: str = "movieclaw_session") -> tuple[bool, str]:
        self.jar.clear()
        status, raw, headers = self.request(
            "POST",
            "/api/v1/auth/login",
            body={"username": username, "password": password},
        )
        body = parse_json(raw)
        cookie = next((c.value for c in self.jar if c.name == cookie_name), None)
        if status != 200 or not isinstance(body, dict) or body.get("success") is not True or not cookie:
            return False, f"login as {username!r} failed: status={status} body={raw[:300]!r}"
        return True, cookie

    def clear(self) -> None:
        self.jar.clear()


def credentials(args: argparse.Namespace) -> dict:
    profile_name = getattr(args, "profile", "manifest")
    base = dict(PROFILES[profile_name])
    for key in ("admin_user", "admin_password", "member_user", "member_password", "jellyfin_server_id"):
        value = getattr(args, key, None)
        if value:
            base[key] = value
    return base


def add_common_args(parser: argparse.ArgumentParser, *, base_required: bool = False) -> None:
    if base_required:
        parser.add_argument("--base", required=True, help="base URL of the disposable candidate server")
    parser.add_argument("--repo", type=Path, default=REPO, help="checkout root (frozen spec/matrices/fixtures)")
    parser.add_argument(
        "--profile",
        choices=sorted(PROFILES),
        default="manifest",
        help="credential/server-id profile: manifest (seed_manifest) or dev-seed (Go cmd/seeddb)",
    )
    parser.add_argument("--admin-user", default=None)
    parser.add_argument("--admin-password", default=None)
    parser.add_argument("--member-user", default=None)
    parser.add_argument("--member-password", default=None)
    parser.add_argument("--jellyfin-server-id", default=None)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json-out", type=Path, default=None)


def load_declared(path: Path | None) -> dict:
    """Load a PR-declared endpoint manifest.

    Accepted shape::

        {"declared": [{"kind": "api"|"jellyfin", "method": "GET", "path": "/api/v1/..."}]}

    ``kind`` defaults to ``api``.  Returns ``{}`` when no manifest is supplied.
    """
    if path is None:
        return {}
    doc = load_json(path)
    entries = doc.get("declared") if isinstance(doc, dict) else doc
    if not isinstance(entries, list):
        raise ValueError(f"{path}: expected a list or {{'declared': [...]}}")
    out = {"schema_version": 1, "declared": []}
    for index, entry in enumerate(entries):
        if not isinstance(entry, dict):
            raise ValueError(f"{path}: declared[{index}] is not an object")
        method = str(entry.get("method", "")).upper()
        endpoint_path = str(entry.get("path", ""))
        kind = str(entry.get("kind", "api")).lower()
        if method not in {m.upper() for m in HTTP_METHODS}:
            raise ValueError(f"{path}: declared[{index}] invalid method {method!r}")
        if not endpoint_path.startswith("/"):
            raise ValueError(f"{path}: declared[{index}] invalid path {endpoint_path!r}")
        out["declared"].append({"kind": kind, "method": method, "path": endpoint_path})
    return out


def declared_keys(manifest: dict) -> set[tuple[str, str, str]]:
    return {
        (str(e.get("kind", "api")).lower(), str(e["method"]).upper(), str(e["path"]))
        for e in (manifest.get("declared") or [])
    }


def template_keys(template: dict, group: str) -> set[tuple[str, str, str]]:
    return {
        (str(e.get("kind", "api")).lower(), str(e["method"]).upper(), str(e["path"]))
        for e in (template.get(group) or [])
    }


def is_declared(
    manifest: dict,
    kind: str,
    method: str,
    path: str,
    *,
    template: dict | None = None,
    required_group: str = "required",
) -> bool:
    """Whether an endpoint is part of the verification scope.

    With a PR declaration manifest, only explicitly declared endpoints plus the
    template's required core endpoints are in scope.  Without a manifest, all
    endpoints in the template's required group (or all checks when template is
    None) are in scope.
    """
    method = method.upper()
    kind = kind.lower()
    if manifest and manifest.get("declared"):
        return (kind, method, path) in declared_keys(manifest)
    if template is not None:
        return (kind, method, path) in template_keys(template, required_group)
    return True


def spec_operations(spec: dict) -> dict[tuple[str, str], dict]:
    ops: dict[tuple[str, str], dict] = {}
    for path, item in (spec.get("paths") or {}).items():
        if not isinstance(item, dict):
            continue
        for method, op in item.items():
            if method in HTTP_METHODS and isinstance(op, dict):
                ops[(method.upper(), path)] = op
    return ops


def jellyfin_routes(repo: Path) -> set[tuple[str, str]]:
    matrix = load_json(repo / "server/acceptance/matrices/jellyfin_matrix.json")
    return {
        (str(r["method"]).upper(), str(r["path"]))
        for r in (matrix.get("routes") or [])
    }


def auth_matrix(repo: Path) -> dict:
    return load_json(repo / "server/acceptance/matrices/auth_matrix.json")


def fill_api_path(path: str, dummies: dict[str, str]) -> str:
    url = path
    for placeholder, dummy in (dummies or {}).items():
        url = url.replace(placeholder, str(dummy))
    return url


class Recorder:
    def __init__(self, title: str) -> None:
        self.title = title
        self.checks: list[dict] = []

    def check(
        self,
        name: str,
        ok: bool,
        detail: str = "",
        *,
        evidence=None,
        severity: str = "blocker",
        gate: str = "",
    ) -> bool:
        self.checks.append(
            {
                "name": name,
                "ok": bool(ok),
                "detail": detail,
                "severity": severity,
                "gate": gate,
                "evidence": evidence,
            }
        )
        return bool(ok)

    def skip(self, name: str, reason: str, *, gate: str = "", severity: str = "note") -> None:
        self.checks.append(
            {
                "name": name,
                "ok": True,
                "skipped": True,
                "detail": reason,
                "severity": severity,
                "gate": gate,
                "evidence": None,
            }
        )

    def failures(self) -> list[dict]:
        return [c for c in self.checks if not c["ok"] and c["severity"] == "blocker"]

    def warnings(self) -> list[dict]:
        return [c for c in self.checks if not c["ok"] and c["severity"] != "blocker"]

    def finish(self, *, json_out: Path | None = None, extra: dict | None = None) -> int:
        failures = self.failures()
        warnings = self.warnings()
        report = {
            "title": self.title,
            "ok": not failures,
            "checked": len(self.checks),
            "failed": len(failures),
            "warnings": len(warnings),
            "checks": self.checks,
            "failures": [f"{c['name']}: {c['detail']}" for c in failures],
            "warning_details": [f"{c['name']}: {c['detail']}" for c in warnings],
            "generated_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
        }
        if extra:
            report.update(extra)
        text = json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True)
        print(f"{self.title}: {'PASS' if report['ok'] else 'FAIL'} checked={len(self.checks)} failures={len(failures)} warnings={len(warnings)}")
        for c in failures[:40]:
            print(f"  FAIL {c['name']}: {c['detail']}")
        if len(failures) > 40:
            print(f"  ... {len(failures) - 40} more failures (see --json-out)")
        for c in warnings[:20]:
            print(f"  WARN {c['name']}: {c['detail']}")
        if json_out:
            json_out.parent.mkdir(parents=True, exist_ok=True)
            json_out.write_text(text + "\n", encoding="utf-8")
        return 0 if report["ok"] else 1


def security_header_problems(headers: dict[str, str]) -> list[str]:
    problems: list[str] = []
    expected = {
        "x-content-type-options": "nosniff",
        "x-frame-options": "DENY",
        "referrer-policy": "no-referrer",
    }
    for name, want in expected.items():
        got = header(headers, name)
        if got != want:
            problems.append(f"{name}={got!r} (want {want!r})")
    csp = header(headers, "content-security-policy") or ""
    if "frame-ancestors 'none'" not in csp:
        problems.append(f"content-security-policy missing frame-ancestors 'none' (got {csp!r})")
    return problems


def error_envelope_problems(raw: bytes, status: int) -> list[str]:
    problems: list[str] = []
    if not (400 <= status < 600):
        problems.append(f"status {status} not an error status")
    body = parse_json(raw)
    if not isinstance(body, dict):
        return problems + [f"body is not JSON object: {raw[:120]!r}"]
    if body.get("success") is not False:
        problems.append(f"success={body.get('success')!r} (want false)")
    for key in ("code", "message"):
        val = body.get(key)
        if not isinstance(val, str) or not val.strip():
            problems.append(f"{key} missing/empty ({val!r})")
    if "data" in body and body.get("success") is False:
        # error responses may omit data or carry null; never a success payload
        if body.get("data") not in (None, [], {}):
            problems.append(f"error response carries non-null data: {body.get('data')!r}")
    return problems


def success_envelope_problems(body) -> list[str]:
    if not isinstance(body, dict):
        return ["body is not a JSON object"]
    problems: list[str] = []
    if body.get("success") is not True:
        problems.append(f"success={body.get('success')!r} (want true)")
    if body.get("code") != "OK":
        problems.append(f"code={body.get('code')!r} (want 'OK')")
    if not isinstance(body.get("message"), str):
        problems.append("message missing")
    if "data" not in body:
        problems.append("data missing")
    return problems


def find_ids(node, out: set | None = None) -> set:
    if out is None:
        out = set()
    if isinstance(node, dict):
        if isinstance(node.get("id"), int):
            out.add(node["id"])
        for value in node.values():
            find_ids(value, out)
    elif isinstance(node, list):
        for value in node:
            find_ids(value, out)
    return out


def main_wrapper(fn):
    """Run a script main() and translate uncaught input errors to exit 2."""
    try:
        return fn()
    except (OSError, ValueError, json.JSONDecodeError) as exc:
        print(f"error: {exc}", file=sys.stderr)
        return 2
