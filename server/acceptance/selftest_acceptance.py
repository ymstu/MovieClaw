#!/usr/bin/env python3
"""Self-tests for the MovieClaw M0 acceptance assets (stdlib only).

No external services or Python app code are required. Synthetic specs, matrices,
HTTP stubs and temp databases exercise each guard/probe/harness.
"""

from __future__ import annotations

import copy
import json
import os
import sqlite3
import sys
import tempfile
import threading
import unittest
import urllib.parse
import urllib.request
from datetime import datetime, timezone
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

HERE = Path(__file__).resolve().parent
for p in (HERE, HERE / "differential", HERE / "perf"):
    if str(p) not in sys.path:
        sys.path.insert(0, str(p))

import contract_guard  # noqa: E402
import diff_harness  # noqa: E402
import fake_upstream  # noqa: E402
import jellyfin_probe  # noqa: E402
import m6_ed25519  # noqa: E402
import perf_gate  # noqa: E402
import route_auth_guard  # noqa: E402
import route_auth_probe  # noqa: E402
import run_m0_static  # noqa: E402
import seed_db_probe  # noqa: E402


class ServerThread:
    def __init__(self, handler_cls, state: dict | None = None):
        self.httpd = ThreadingHTTPServer(("127.0.0.1", 0), handler_cls)
        self.httpd.state = state if state is not None else {}
        self.thread = threading.Thread(target=self.httpd.serve_forever, daemon=True)

    def __enter__(self):
        self.thread.start()
        return f"http://127.0.0.1:{self.httpd.server_address[1]}"

    def __exit__(self, *exc):
        self.httpd.shutdown()
        self.httpd.server_close()
        self.thread.join(timeout=2)


def send_json(handler, status: int, payload, headers: dict | None = None) -> None:
    raw = json.dumps(payload, ensure_ascii=False).encode("utf-8")
    handler.send_response(status)
    handler.send_header("Content-Type", "application/json; charset=utf-8")
    handler.send_header("Content-Length", str(len(raw)))
    for k, v in (headers or {}).items():
        handler.send_header(k, v)
    handler.end_headers()
    if handler.command != "HEAD":
        handler.wfile.write(raw)


def send_text(handler, status: int, text: str, content_type: str = "text/plain", headers: dict | None = None) -> None:
    raw = text.encode("utf-8")
    handler.send_response(status)
    handler.send_header("Content-Type", content_type)
    handler.send_header("Content-Length", str(len(raw)))
    for k, v in (headers or {}).items():
        handler.send_header(k, v)
    handler.end_headers()
    if handler.command != "HEAD":
        handler.wfile.write(raw)


def make_spec() -> dict:
    return {
        "openapi": "3.1.0",
        "info": {"title": "Test API", "version": "0.54.0"},
        "paths": {
            "/api/v1/health": {
                "get": {"summary": "Health check", "operationId": "app.health", "responses": {}}
            },
            "/api/v1/libraries/{library_id}": {
                "get": {
                    "summary": "Get library",
                    "operationId": "library.get",
                    "parameters": [
                        {"name": "foo", "in": "query", "schema": {"type": "string"}}
                    ],
                    "responses": {},
                },
                "delete": {
                    "summary": "Delete library",
                    "operationId": "library.delete",
                    "x-cli-dangerous": "confirm",
                    "responses": {},
                },
            },
            "/api/v1/playback/up-next": {
                "get": {"summary": "Up next", "operationId": "playback.up-next", "responses": {}}
            },
        },
        "components": {
            "schemas": {
                "UpdateStatusView": {
                    "type": "object",
                    "properties": {"version": {"type": "string"}},
                }
            }
        },
    }


def make_removed_manifest() -> dict:
    return {
        "schema_version": 1,
        "api": {
            "routes": [
                {
                    "method": "POST",
                    "path": "/api/v1/app/update/model/check",
                    "operationId": "app.update.model-check",
                    "feature": "ner",
                }
            ],
            "operation_ids": ["app.update.model-check"],
            "schema_names": ["ModelUpdateCheckView"],
            "schema_fields": [
                {"schema": "UpdateStatusView", "field": "model_tag", "feature": "ner"}
            ],
            "query_parameters": [
                {
                    "path": "/api/v1/libraries/{library_id}",
                    "method": "GET",
                    "name": "retranscribe",
                    "in": "query",
                    "feature": "asr",
                }
            ],
        },
        "plugins": {
            "strict_removed_routes": [
                {
                    "method": "POST",
                    "path": "/api/v1/app/plugins/packages/{entry_id}/dependencies/retry",
                    "operationId": "app.plugins.packages.retry-dependencies",
                }
            ]
        },
        "source_scan": {
            "extensions": [".go"],
            "exclude_paths": ["server/acceptance"],
            "forbidden_tokens": ["MOVIECLAW_MODELS_DIR"],
        },
    }


class ContractGuardTests(unittest.TestCase):
    def test_valid_spec_passes(self):
        errors, warnings, stats = contract_guard.check_operations(make_spec(), "0.54.0")
        self.assertEqual(errors, [])
        self.assertEqual(stats["operations"], 4)
        self.assertEqual(stats["version"], "0.54.0")
        self.assertEqual(stats["canonical_sha16"], stats["canonical_sha256"][:16])

    def test_operation_rules_fail(self):
        spec = make_spec()
        spec["paths"]["/api/v1/health"]["get"]["summary"] = " "
        spec["paths"]["/api/v1/libraries/{library_id}"]["get"]["operationId"] = "app.health"
        spec["paths"]["/api/v1/playback/up-next"]["get"]["operationId"] = "BadId"
        del spec["paths"]["/api/v1/libraries/{library_id}"]["delete"]["x-cli-dangerous"]
        spec["paths"]["/api/v1/discover/search"] = {
            "get": {"summary": "Legacy", "operationId": "legacy.search", "responses": {}}
        }
        errors, _warnings, _stats = contract_guard.check_operations(spec)
        joined = "\n".join(errors)
        self.assertIn("missing summary", joined)
        self.assertIn("duplicate operationId", joined)
        self.assertIn("invalid operationId", joined)
        self.assertIn("DELETE must declare x-cli-dangerous", joined)
        self.assertIn("legacy compatibility paths", joined)

    def test_removed_features_detect_present_entries(self):
        spec = make_spec()
        spec["paths"]["/api/v1/app/update/model/check"] = {
            "post": {"summary": "Check model", "operationId": "app.update.model-check", "responses": {}}
        }
        spec["paths"]["/api/v1/libraries/{library_id}"]["get"]["parameters"].append(
            {"name": "retranscribe", "in": "query", "schema": {"type": "boolean"}}
        )
        spec["components"]["schemas"]["UpdateStatusView"]["properties"]["model_tag"] = {"type": "string"}
        spec["components"]["schemas"]["ModelUpdateCheckView"] = {"type": "object"}
        errors, _warnings, stats = contract_guard.check_removed_features(spec, make_removed_manifest())
        joined = "\n".join(errors)
        self.assertIn("removed ner route still present", joined)
        self.assertIn("removed operationId still present", joined)
        self.assertIn("removed schema still present", joined)
        self.assertIn("removed ner schema field still present", joined)
        self.assertIn("removed asr parameter still present", joined)
        self.assertEqual(stats["checked_routes"], 2)

    def test_delta_allows_only_declared_removals(self):
        manifest = make_removed_manifest()
        baseline = make_spec()
        baseline["paths"]["/api/v1/app/update/model/check"] = {
            "post": {"summary": "Check model", "operationId": "app.update.model-check", "responses": {}}
        }
        baseline["paths"]["/api/v1/libraries/{library_id}"]["get"]["operationId"] = "library.get"
        candidate = make_spec()
        errors, changes = contract_guard.diff_specs(baseline, candidate, manifest)
        self.assertEqual(errors, [])
        self.assertEqual(len(changes["removed_operations"]), 1)
        # Removing an unrelated operation must fail.
        bad = copy.deepcopy(candidate)
        del bad["paths"]["/api/v1/playback/up-next"]
        errors2, _ = contract_guard.diff_specs(baseline, bad, manifest)
        self.assertTrue(any("unexpected operation removed" in e for e in errors2))

    def test_source_scan_and_build_report(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spec_path = root / "openapi.json"
            spec_path.write_text(json.dumps(make_spec()), encoding="utf-8")
            manifest_path = root / "removed.json"
            manifest_path.write_text(json.dumps(make_removed_manifest()), encoding="utf-8")
            src = root / "src"
            src.mkdir()
            (src / "main.go").write_text('const dir = "MOVIECLAW_MODELS_DIR"\n', encoding="utf-8")
            report = contract_guard.build_report(
                spec_path, manifest_path, source_dir=src, expected_version="0.54.0"
            )
            self.assertFalse(report["ok"])
            self.assertTrue(any("forbidden removed-feature token" in e for e in report["errors"]))
            (src / "main.go").write_text('package main\n', encoding="utf-8")
            report2 = contract_guard.build_report(
                spec_path, manifest_path, source_dir=src, expected_version="0.54.0"
            )
            self.assertTrue(report2["ok"], report2["errors"])


class RouteAuthGuardTests(unittest.TestCase):
    def setUp(self):
        self.spec = make_spec()
        self.matrix = {
            "public_allowlist": [{"method": "GET", "path": "/api/v1/health"}],
            "member_allowlist": [
                {"method": "GET", "path": "/api/v1/health"},
                {"method": "GET", "path": "/api/v1/playback/up-next"},
            ],
            "path_dummies": {"{library_id}": "1"},
            "counts": {"public": 1, "member": 2, "path_dummies": 1},
        }

    def test_valid_matrix_classifies_routes(self):
        errors, warnings, stats = route_auth_guard.check_auth_matrix(self.spec, self.matrix)
        self.assertEqual(errors, [])
        self.assertEqual(warnings, [])
        self.assertEqual(stats["public"], 1)
        self.assertEqual(stats["member"], 1)
        self.assertEqual(stats["restricted"], 2)
        self.assertEqual(stats["classified_total"], 4)

    def test_matrix_drift_detected(self):
        bad = copy.deepcopy(self.matrix)
        bad["public_allowlist"].append({"method": "GET", "path": "/api/v1/missing"})
        bad["path_dummies"] = {}
        bad["member_allowlist"].append({"method": "GET", "path": "/api/v1/health"})
        errors, _warnings, _stats = route_auth_guard.check_auth_matrix(self.spec, bad)
        joined = "\n".join(errors)
        self.assertIn("not found in spec", joined)
        self.assertIn("missing placeholders", joined)
        self.assertIn("duplicate entries", joined)

    def test_jellyfin_matrix_validation(self):
        matrix = json.loads(
            (HERE / "matrices" / "jellyfin_matrix.json").read_text(encoding="utf-8")
        )
        errors, _warnings, stats = route_auth_guard.check_jellyfin_matrix(matrix)
        self.assertEqual(errors, [])
        self.assertEqual(stats["route_method_templates"], 85)
        self.assertEqual(stats["public"], 13)
        self.assertEqual(stats["protected"], 72)
        bad = copy.deepcopy(matrix)
        bad["routes"].append(dict(bad["routes"][0]))
        bad["routes"][1]["auth"] = "weird"
        bad["counts"]["public"] = 999
        errors2, _warnings2, _stats2 = route_auth_guard.check_jellyfin_matrix(bad)
        joined = "\n".join(errors2)
        self.assertIn("duplicate route", joined)
        self.assertIn("auth must be public/device_token", joined)
        self.assertIn("counts.public", joined)


class AuthProbeHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _token(self) -> str | None:
        raw = self.headers.get("Cookie") or ""
        for part in raw.split(";"):
            name, sep, value = part.strip().partition("=")
            if sep and name == "movieclaw_session":
                return value
        return None

    def _handle(self):
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path
        if self.command == "POST" and path == "/api/v1/auth/login":
            length = int(self.headers.get("Content-Length") or 0)
            body = json.loads(self.rfile.read(length) or b"{}")
            creds = {"admin": "s3cret-pass", "family": "family-pass-1"}
            user = body.get("username")
            if creds.get(user) == body.get("password"):
                state = self.server.state
                token = f"{user}-{state['counter']}"
                state["counter"] += 1
                state["tokens"][token] = user
                send_json(
                    self, 200, {"username": user},
                    headers={"Set-Cookie": f"movieclaw_session={token}; Path=/"},
                )
            else:
                send_json(self, 401, {"detail": "bad credentials"})
            return
        if path == "/api/v1/health":
            send_json(self, 200, {"status": "ok"})
            return
        if path not in ("/api/v1/auth/me", "/api/v1/auth/logout", "/api/v1/members"):
            send_json(self, 404, {"detail": "Not Found"})
            return
        state = self.server.state
        token = self._token()
        role = state["tokens"].get(token)
        if role is None:
            send_json(self, 401, {"detail": "unauthorized"})
            return
        if self.command == "POST" and path == "/api/v1/auth/logout":
            state["tokens"].pop(token, None)
            send_json(self, 200, {"ok": True})
        elif self.command == "GET" and path == "/api/v1/auth/me":
            send_json(self, 200, {"username": role})
        elif self.command == "GET" and path == "/api/v1/members":
            if role == "admin":
                send_json(self, 200, {"data": []})
            else:
                send_json(self, 403, {"detail": "forbidden"})
        else:
            send_json(self, 404, {"detail": "Not Found"})

    do_GET = _handle
    do_POST = _handle
    do_DELETE = _handle


class RouteAuthProbeTests(unittest.TestCase):
    def setUp(self):
        self.spec = {
            "paths": {
                "/api/v1/health": {"get": {}},
                "/api/v1/auth/me": {"get": {}},
                "/api/v1/auth/logout": {"post": {}},
                "/api/v1/members": {"get": {}},
            }
        }
        self.matrix = {
            "public_allowlist": [{"method": "GET", "path": "/api/v1/health"}],
            "member_allowlist": [
                {"method": "GET", "path": "/api/v1/health"},
                {"method": "GET", "path": "/api/v1/auth/me"},
                {"method": "POST", "path": "/api/v1/auth/logout"},
            ],
            "path_dummies": {},
        }
        self.removed = {
            "api": {"routes": [{"method": "POST", "path": "/api/v1/app/update/model/check"}]},
            "plugins": {},
        }

    def test_probe_suites_pass_and_fail_correctly(self):
        state = {"tokens": {}, "counter": 1}
        with ServerThread(AuthProbeHandler, state) as base_url:
            session = route_auth_probe.HttpSession(base_url, timeout=5)
            anon = route_auth_probe.probe_anonymous(session, self.spec, self.matrix)
            self.assertTrue(anon["ok"], anon["failures"])
            self.assertEqual(anon["checked"], 3)
            member = route_auth_probe.probe_member(session, self.spec, self.matrix)
            self.assertTrue(member["ok"], member["failures"])
            self.assertEqual(member["relogins"], 1)
            removed = route_auth_probe.probe_removed(session, self.removed, self.matrix)
            self.assertTrue(removed["ok"], removed["failures"])
            self.assertEqual(removed["checked"], 1)

            # Missing member allowlist entry -> member probe fails.
            bad_matrix = copy.deepcopy(self.matrix)
            bad_matrix["member_allowlist"] = [
                {"method": "GET", "path": "/api/v1/health"}
            ]
            member_bad = route_auth_probe.probe_member(session, self.spec, bad_matrix)
            self.assertFalse(member_bad["ok"])
            # Removed route that still answers 200 -> removed probe fails.
            bad_removed = {
                "api": {"routes": [{"method": "GET", "path": "/api/v1/health"}]},
                "plugins": {},
            }
            removed_bad = route_auth_probe.probe_removed(session, bad_removed, self.matrix)
            self.assertFalse(removed_bad["ok"])


class JellyfinProbeHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _send_bytes(self, status, raw: bytes, content_type: str, headers=None):
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(raw)))
        for k, v in (headers or {}).items():
            self.send_header(k, v)
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(raw)

    def _send_json(self, status, payload, headers=None):
        self._send_bytes(status, json.dumps(payload).encode("utf-8"), "application/json", headers)

    def _identity(self):
        raw = self.headers.get("Authorization") or self.headers.get("X-Emby-Authorization") or ""
        if " " not in raw:
            return {}
        scheme, rest = raw.split(" ", 1)
        if scheme.lower() not in ("mediabrowser", "emby"):
            return {}
        out = {}
        for seg in rest.split(","):
            key, sep, val = seg.strip().partition("=")
            if sep:
                out[key.strip()] = val.strip().strip('"')
        return out

    def _token(self):
        info = self._identity()
        if info.get("Token"):
            return info["Token"]
        for header in ("X-Emby-Token", "X-MediaBrowser-Token"):
            if self.headers.get(header):
                return self.headers.get(header)
        q = urllib.parse.parse_qs(urllib.parse.urlsplit(self.path).query)
        for key in ("ApiKey", "api_key"):
            if q.get(key):
                return q[key][0]
        return ""

    def _handle(self):
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path
        if path.startswith("/emby/"):
            path = "/" + path[len("/emby/"):]
        elif path == "/emby":
            path = "/"
        state = self.server.state
        if self.command == "POST" and path == "/Users/AuthenticateByName":
            info = self._identity()
            if not all(info.get(k) for k in ("Client", "Device", "DeviceId", "Version")):
                self._send_bytes(400, b"Error processing request.", "text/plain")
                return
            length = int(self.headers.get("Content-Length") or 0)
            try:
                body = json.loads(self.rfile.read(length) or b"{}")
            except json.JSONDecodeError:
                body = {}
            user = body.get("Username") or body.get("username")
            pw = body.get("Pw") or body.get("pw")
            if not user:
                self._send_bytes(400, b"Error processing request.", "text/plain")
                return
            if user != "admin" or pw != "s3cret-pass":
                self._send_bytes(401, b"Error processing request.", "text/plain")
                return
            state["counter"] += 1
            token = f"{state['counter']:032x}"
            old = state["devices"].get(info["DeviceId"])
            if old:
                state["tokens"].pop(old, None)
            state["devices"][info["DeviceId"]] = token
            state["tokens"][token] = "admin"
            self._send_json(200, {
                "User": {"Name": "admin", "Id": "a" * 32},
                "SessionInfo": {},
                "AccessToken": token,
                "ServerId": "s" * 32,
            })
            return
        if self.command == "GET" and path == "/System/Info/Public":
            self._send_json(200, {
                "LocalAddress": "http://127.0.0.1:1/", "ServerName": "MovieClaw",
                "Version": "12.1.0", "ProductName": "Jellyfin Server",
                "OperatingSystem": "", "Id": "0" * 32, "StartupWizardCompleted": True,
            })
            return
        if path == "/System/Ping" and self.command in ("GET", "POST"):
            self._send_json(200, "Jellyfin Server")
            return
        if self.command == "GET" and path == "/QuickConnect/Enabled":
            self._send_json(200, False)
            return
        if self.command == "GET" and path == "/Branding/Configuration":
            self._send_json(200, {"SplashscreenEnabled": False})
            return
        if self.command == "GET" and path in ("/Branding/Css", "/Branding/Css.css"):
            self._send_bytes(200, b"", "text/css")
            return
        if self.command == "GET" and path == "/Users/Public":
            self._send_json(200, [{"Name": "admin"}])
            return
        if "/Images/" in path and path.startswith("/Items/"):
            self._send_bytes(404, b"Item does not have image", "text/plain")
            return
        token = self._token()
        if token not in state["tokens"]:
            self._send_bytes(401, b"", "application/json")
            return
        if path == "/Users/Me":
            self._send_json(200, {"Name": "admin"})
        elif path == "/Items":
            self._send_json(200, {"Items": [], "TotalRecordCount": 0, "StartIndex": 0})
        elif path == "/System/Endpoint":
            self._send_json(200, {"IsLocal": True, "IsInNetwork": True})
        else:
            self._send_json(200, {})

    do_GET = _handle
    do_POST = _handle
    do_HEAD = _handle
    do_DELETE = _handle


class JellyfinProbeTests(unittest.TestCase):
    def setUp(self):
        self.matrix = {
            "mount": {"prefixes": ["", "/emby"]},
            "routes": [
                {"method": "GET", "path": "/System/Info/Public", "auth": "public"},
                {"method": "GET", "path": "/System/Ping", "auth": "public"},
                {"method": "POST", "path": "/System/Ping", "auth": "public"},
                {"method": "GET", "path": "/QuickConnect/Enabled", "auth": "public"},
                {"method": "GET", "path": "/Branding/Configuration", "auth": "public"},
                {"method": "GET", "path": "/Branding/Css", "auth": "public"},
                {"method": "GET", "path": "/Users/Public", "auth": "public"},
                {"method": "POST", "path": "/Users/AuthenticateByName", "auth": "public"},
                {"method": "GET", "path": "/Items/{item_id}/Images/{image_type}", "auth": "public"},
                {"method": "HEAD", "path": "/Items/{item_id}/Images/{image_type}", "auth": "public"},
                {"method": "GET", "path": "/Users/Me", "auth": "device_token"},
                {"method": "GET", "path": "/Items", "auth": "device_token"},
                {"method": "GET", "path": "/System/Endpoint", "auth": "device_token"},
                {"method": "POST", "path": "/Sessions/Capabilities", "auth": "device_token"},
            ],
        }

    def test_public_protected_and_token_suites(self):
        state = {"tokens": {}, "devices": {}, "counter": 1}
        with ServerThread(JellyfinProbeHandler, state) as base_url:
            session = route_auth_probe.HttpSession(base_url, timeout=5)
            routes = self.matrix["routes"]
            for mount in ("", "/emby"):
                public = jellyfin_probe.probe_public(session, routes, mount)
                self.assertTrue(public["ok"], public["failures"])
                protected = jellyfin_probe.probe_protected_anonymous(session, routes, mount)
                self.assertTrue(protected["ok"], protected["failures"])
                self.assertEqual(protected["checked"], 4)
                token = jellyfin_probe.probe_token(session, mount)
                self.assertTrue(token["ok"], token["failures"])
            # Report shape
            token_fn = jellyfin_probe.fill_jf_path("/Items/{item_id}/Images/{image_type}")
            self.assertEqual(token_fn, "/Items/1/Images/Primary")


class DifferentialHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _send(self, status, payload, content_type="application/json; charset=utf-8"):
        raw = json.dumps(payload).encode("utf-8") if not isinstance(payload, bytes) else payload
        self.send_response(status)
        self.send_header("Content-Type", content_type)
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    def _cookie_user(self):
        raw = self.headers.get("Cookie") or ""
        for part in raw.split(";"):
            name, sep, value = part.strip().partition("=")
            if sep and name == "movieclaw_session":
                return self.server.state["tokens"].get(value)
        return None

    def _handle(self):
        import uuid
        parsed = urllib.parse.urlsplit(self.path)
        path = parsed.path
        state = self.server.state
        if self.command == "POST" and path == "/api/v1/auth/login":
            length = int(self.headers.get("Content-Length") or 0)
            body = json.loads(self.rfile.read(length) or b"{}")
            creds = {"admin": "s3cret-pass", "family": "family-pass-1"}
            user = body.get("username")
            if creds.get(user) != body.get("password"):
                self._send(401, {"detail": "bad credentials"})
                return
            token = uuid.uuid4().hex
            state["tokens"][token] = user
            raw = json.dumps({
                "username": user,
                "token": token,
                "created_at": datetime.now(timezone.utc).isoformat(),
            }).encode("utf-8")
            self.send_response(200)
            self.send_header("Content-Type", "application/json; charset=utf-8")
            self.send_header("Set-Cookie", f"movieclaw_session={token}; Path=/")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
            return
        if self.command == "GET" and path == "/api/v1/health":
            payload = {
                "status": "ok",
                "created_at": datetime.now(timezone.utc).isoformat(),
                "server_id": uuid.uuid4().hex,
                "runtime": datetime.now(timezone.utc).isoformat(),
            }
            if state.get("health_extra"):
                payload["extra"] = True
            self._send(200, payload)
            return
        if self.command == "GET" and path == "/System/Info/Public":
            port = self.server.server_address[1]
            self._send(200, {
                "LocalAddress": f"http://127.0.0.1:{port}/",
                "ServerName": "MovieClaw",
                "Id": "0123456789abcdef0123456789abcdef",
            })
            return
        if self.command == "POST" and path == "/api/v1/app/update/model/check":
            self._send(404, {"detail": "Not Found"})
            return
        if self.command == "GET" and path == "/api/v1/auth/me":
            user = self._cookie_user()
            if user is None:
                self._send(401, {"detail": "unauthorized"})
                return
            self._send(200, {
                "username": user,
                "created_at": datetime.now(timezone.utc).isoformat(),
                "server_id": uuid.uuid4().hex,
            })
            return
        if self.command == "GET" and path == "/api/v1/libraries":
            user = self._cookie_user()
            if user is None:
                self._send(401, {"detail": "unauthorized"})
                return
            self._send(200, {"data": [{
                "id": 1, "name": "验收电影库",
                "created_at": datetime.now(timezone.utc).isoformat(),
            }]})
            return
        self._send(404, {"detail": "Not Found"})

    do_GET = _handle
    do_POST = _handle


class DifferentialTests(unittest.TestCase):
    def setUp(self):
        self.normalize_path = HERE / "differential" / "normalize_rules.json"
        self.normalizer = diff_harness.Normalizer(
            json.loads(self.normalize_path.read_text(encoding="utf-8"))
        )

    def test_normalizer_rules(self):
        n = self.normalizer
        self.assertEqual(n.normalize({"created_at": "x", "updated_at": None}), {
            "created_at": "<timestamp>", "updated_at": None
        })
        self.assertEqual(n.normalize({"password": "", "token": "abc"}), {
            "password": "", "token": "<secret>"
        })
        self.assertEqual(n.normalize({"server_id": "abc", "session_id": None}), {
            "server_id": "<opaque-id>", "session_id": None
        })
        self.assertEqual(n.normalize({"anything": "2026-01-01T00:00:00Z"}), {
            "anything": "<timestamp>"
        })
        self.assertEqual(
            n.normalize("https://example.test/a?token=abc&x=1"),
            "<origin>/a?token=<signed>&x=1",
        )
        self.assertEqual(n.normalize("eyJabc.def.ghi"), "<jwt>")
        self.assertEqual(n.normalize({"release_date": "2020-05-01"}), {"release_date": "2020-05-01"})

    def test_first_diff_and_header_normalization(self):
        self.assertIsNone(diff_harness.first_diff({"a": [1, 2]}, {"a": [1, 2]}))
        d = diff_harness.first_diff({"a": [1, 2]}, {"a": [1, 3]})
        self.assertEqual(d["path"], "$.a[1]")
        self.assertEqual(
            diff_harness.normalized_header_value("Content-Type", "Application/JSON; charset=utf-8", self.normalizer.config),
            "application/json",
        )

    def test_compare_responses(self):
        normalize = self.normalizer
        req = {"expect_status": 200}
        ref = (200, {"Content-Type": "application/json"}, json.dumps({"created_at": "a", "x": 1}).encode())
        cand = (200, {"Content-Type": "application/json; charset=utf-8"}, json.dumps({"created_at": "b", "x": 1}).encode())
        self.assertEqual(diff_harness.compare_responses(req, ref, cand, normalize), [])
        cand2 = (200, {"Content-Type": "application/json"}, json.dumps({"created_at": "b", "x": 2}).encode())
        diffs = diff_harness.compare_responses(req, ref, cand2, normalize)
        self.assertTrue(any(d["path"] == "$.x" for d in diffs))
        # status and header mismatch
        diffs2 = diff_harness.compare_responses(
            req, (200, {"Content-Type": "text/plain"}, b"x"),
            (500, {"Content-Type": "application/json"}, b"{}"), normalize
        )
        self.assertTrue(any(d["kind"] == "status" for d in diffs2))

    def test_end_to_end_http_differential(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            requests_path = root / "requests.json"
            requests_path.write_text(json.dumps({
                "profiles": {"m0": "test"},
                "requests": [
                    {"id": "health", "profiles": ["m0"], "method": "GET", "path": "/api/v1/health", "auth": "none"},
                    {"id": "login", "profiles": ["m0"], "method": "POST", "path": "/api/v1/auth/login", "auth": "none", "body": {"username": "admin", "password": "s3cret-pass"}},
                    {"id": "me", "profiles": ["m0"], "method": "GET", "path": "/api/v1/auth/me", "auth": "admin"},
                    {"id": "libraries", "profiles": ["m0"], "method": "GET", "path": "/api/v1/libraries", "auth": "admin"},
                    {"id": "removed", "profiles": ["m0"], "method": "POST", "path": "/api/v1/app/update/model/check", "auth": "admin", "expect_status": 404},
                    {"id": "jellyfin", "profiles": ["m0"], "method": "GET", "path": "/System/Info/Public", "auth": "none"},
                ],
            }), encoding="utf-8")
            ref_state = {"tokens": {}, "health_extra": False}
            cand_state = {"tokens": {}, "health_extra": False}
            with ServerThread(DifferentialHandler, ref_state) as ref_url, \
                    ServerThread(DifferentialHandler, cand_state) as cand_url:
                report = diff_harness.run_differential(
                    ref_url, cand_url,
                    requests_path=requests_path, normalize_path=self.normalize_path,
                    profile="m0", timeout=5,
                )
                self.assertTrue(report["ok"], report["results"])
                cand_state["health_extra"] = True
                report2 = diff_harness.run_differential(
                    ref_url, cand_url,
                    requests_path=requests_path, normalize_path=self.normalize_path,
                    profile="m0", timeout=5,
                )
                self.assertFalse(report2["ok"])
                health = next(r for r in report2["results"] if r["id"] == "health")
                self.assertFalse(health["ok"])
                self.assertTrue(any(d["path"] == "$.extra" for d in health["differences"]))


class AuthPerfHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *args):
        pass

    def _handle(self):
        path = urllib.parse.urlsplit(self.path).path
        if self.command == "POST" and path == "/api/v1/auth/login":
            length = int(self.headers.get("Content-Length") or 0)
            self.rfile.read(length)
            raw = b"{}"
            self.send_response(200)
            self.send_header("Content-Type", "application/json")
            self.send_header("Set-Cookie", "movieclaw_session=tok; Path=/")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
            return
        cookie = self.headers.get("Cookie") or ""
        if "movieclaw_session=tok" not in cookie:
            raw = b'{"detail":"unauthorized"}'
            self.send_response(401)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.end_headers()
            self.wfile.write(raw)
            return
        raw = b'{"data":[]}'
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(raw)))
        self.end_headers()
        self.wfile.write(raw)

    do_GET = _handle
    do_POST = _handle


class PerfGateTests(unittest.TestCase):
    def test_percentile_and_gate(self):
        values = [1.0, 2.0, 3.0, 4.0, 5.0]
        self.assertEqual(perf_gate.percentile_nearest_rank(values, 95), 5.0)
        self.assertEqual(perf_gate.percentile_nearest_rank(values, 50), 3.0)
        self.assertEqual(perf_gate.build_query("/api/v1/x", {"a": "1", "b": "2"}), "/api/v1/x?a=1&b=2")
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            thresholds = {
                "method": {"relative_gate": {"p95_factor": 1.3, "p50_factor": None}},
                "latency_tests": [{
                    "id": "libraries", "method": "GET", "path": "/api/v1/libraries",
                    "auth": "admin", "p50_ms_max": 10000.0, "p95_ms_max": 10000.0,
                }],
                "resource_gates": {"main_rss_steady_mb_max": 10000.0, "main_rss_peak_mb_max": 10000.0},
            }
            tpath = root / "thresholds.json"
            tpath.write_text(json.dumps(thresholds), encoding="utf-8")
            with ServerThread(AuthPerfHandler) as base_url:
                report = perf_gate.build_report(
                    base_url, tpath, rounds_override=3, warmup_override=1, pid=os.getpid()
                )
                self.assertTrue(report["ok"], report)
                self.assertTrue(report["resources"]["evaluated"])
                # Absolute ceiling failure
                thresholds["latency_tests"][0]["p50_ms_max"] = 0.0
                tpath.write_text(json.dumps(thresholds), encoding="utf-8")
                report_bad = perf_gate.build_report(
                    base_url, tpath, rounds_override=2, warmup_override=1
                )
                self.assertFalse(report_bad["ok"])
                # Relative p95 failure against a reference report
                thresholds["latency_tests"][0]["p50_ms_max"] = 10000.0
                thresholds["latency_tests"][0]["p95_ms_max"] = 10000.0
                tpath.write_text(json.dumps(thresholds), encoding="utf-8")
                ref_path = root / "ref.json"
                ref_path.write_text(json.dumps({
                    "results": [{"id": "libraries", "p50_ms": 0.0001, "p95_ms": 0.0001}]
                }), encoding="utf-8")
                report_rel = perf_gate.build_report(
                    base_url, tpath, rounds_override=2, warmup_override=1, compare_report=ref_path
                )
                self.assertFalse(report_rel["ok"])
                self.assertTrue(report_rel["relative"]["failures"])


class SeedDbProbeTests(unittest.TestCase):
    SCHEMA_SQL = """
CREATE TABLE alembic_version (
    version_num VARCHAR NOT NULL,
    PRIMARY KEY (version_num)
);
CREATE TABLE app_setting (
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL,
    id INTEGER NOT NULL,
    namespace VARCHAR NOT NULL,
    value_json VARCHAR NOT NULL,
    PRIMARY KEY (id)
);
CREATE TABLE member (
    created_at DATETIME NOT NULL,
    updated_at DATETIME NOT NULL,
    id INTEGER NOT NULL,
    username VARCHAR NOT NULL,
    password_hash VARCHAR NOT NULL,
    status VARCHAR NOT NULL,
    token_version INTEGER NOT NULL,
    PRIMARY KEY (id)
);
CREATE TABLE site_credential (
    id INTEGER NOT NULL,
    cookie VARCHAR,
    PRIMARY KEY (id)
);
CREATE TABLE llm_provider (
    id INTEGER NOT NULL,
    api_key VARCHAR,
    PRIMARY KEY (id)
);
CREATE INDEX ix_app_setting_namespace ON app_setting (namespace);
CREATE TRIGGER trg_member AFTER INSERT ON member BEGIN UPDATE member SET token_version = token_version WHERE id = NEW.id; END;
"""

    def _build_db(self, root: Path) -> tuple[Path, Path, Path]:
        db = root / "seed.db"
        conn = sqlite3.connect(db)
        conn.execute("PRAGMA journal_mode=WAL")
        conn.executescript(self.SCHEMA_SQL)
        admin_json = json.dumps({
            "username": "admin",
            "password_hash": "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$hashadmin",
            "nickname": "Admin",
        })
        jf_json = json.dumps({"enabled": True, "server_id": "0123456789abcdef0123456789abcdef"})
        ts = "2026-01-01 00:00:00.000000"
        conn.execute("INSERT INTO alembic_version VALUES (?)", ("head1",))
        conn.execute(
            "INSERT INTO app_setting (created_at,updated_at,id,namespace,value_json) VALUES (?,?,?,?,?)",
            (ts, ts, 1, "auth.admin", admin_json),
        )
        conn.execute(
            "INSERT INTO app_setting (created_at,updated_at,id,namespace,value_json) VALUES (?,?,?,?,?)",
            (ts, ts, 2, "jellyfin.compat", jf_json),
        )
        conn.execute(
            "INSERT INTO member (created_at,updated_at,id,username,password_hash,status,token_version) VALUES (?,?,?,?,?,?,?)",
            (ts, ts, 1, "family", "$argon2id$v=19$m=65536,t=3,p=4$c2FsdA$hashfamily", "active", 0),
        )
        conn.execute("INSERT INTO site_credential VALUES (1, ?)", ("enc::sitecipher",))
        conn.execute("INSERT INTO llm_provider VALUES (1, ?)", ("enc::llmcipher",))
        conn.commit()
        conn.close()
        schema_path = root / "schema.sql"
        schema_path.write_text(self.SCHEMA_SQL, encoding="utf-8")
        manifest = {
            "schema_expectations": {
                "pragma": {"journal_mode": "wal"},
                "search_tables": [],
                "virtual_tables": [],
                "domain_table_count": 4,
            },
            "accounts": {
                "admin": {"username": "admin", "password": "admin-pass-123"},
                "member": {"username": "family", "password": "family-pass-1"},
            },
            "assertions": {
                "alembic_head": "head1",
                "row_counts": {
                    "alembic_version": 1, "app_setting": 2, "member": 1,
                    "site_credential": 1, "llm_provider": 1,
                },
                "argon2_prefix": "$argon2id$",
                "ciphertext_prefix": "enc::",
                "plaintext_absent_in_db": ["secret-plain"],
                "jellyfin_server_id": "0123456789abcdef0123456789abcdef",
            },
        }
        manifest_path = root / "manifest.json"
        manifest_path.write_text(json.dumps(manifest), encoding="utf-8")
        return db, schema_path, manifest_path

    def test_seed_db_probe_pass_and_fail(self):
        with tempfile.TemporaryDirectory() as tmp:
            db, schema_path, manifest_path = self._build_db(Path(tmp))
            report = seed_db_probe.build_report(db, manifest_path, schema_path)
            self.assertTrue(report["ok"], f"{report['errors']} {report.get('checks')}")

            # Tamper row hash -> argon2 failure
            conn = sqlite3.connect(db)
            conn.execute("UPDATE member SET password_hash='plain' WHERE id=1")
            conn.commit()
            conn.close()
            bad = seed_db_probe.build_report(db, manifest_path, schema_path)
            self.assertFalse(bad["ok"])
            self.assertTrue(any("argon2id" in e for e in bad["errors"]))

    def test_plaintext_scan_detects_secret(self):
        with tempfile.TemporaryDirectory() as tmp:
            db, schema_path, manifest_path = self._build_db(Path(tmp))
            conn = sqlite3.connect(db)
            conn.execute("UPDATE llm_provider SET api_key='secret-plain' WHERE id=1")
            conn.commit()
            conn.close()
            report = seed_db_probe.build_report(db, manifest_path, schema_path)
            self.assertFalse(report["ok"])
            self.assertTrue(any("secret-plain" in e for e in report["errors"]))


class FakeUpstreamTests(unittest.TestCase):
    def test_fixture_server_and_stream_order(self):
        fixture = HERE / "fixtures" / "fake_upstream_fixtures.json"
        with tempfile.TemporaryDirectory() as tmp:
            log_path = Path(tmp) / "requests.jsonl"
            server, routes = fake_upstream.serve(fixture, "127.0.0.1", 0, log_path, quiet=True)
            thread = threading.Thread(target=server.serve_forever, daemon=True)
            thread.start()
            try:
                base = f"http://127.0.0.1:{server.server_address[1]}"
                self.assertEqual(len(routes), 26)
                with urllib.request.urlopen(base + "/3/movie/300") as resp:
                    movie = json.loads(resp.read())
                self.assertEqual(movie["id"], 300)
                req = urllib.request.Request(
                    base + "/v1/chat/completions",
                    data=json.dumps({"model": "fixture-model", "stream": True}).encode(),
                    headers={"Content-Type": "application/json"}, method="POST",
                )
                with urllib.request.urlopen(req) as resp:
                    self.assertTrue(resp.headers.get("Content-Type", "").startswith("text/event-stream"))
                    self.assertIn(b"data: [DONE]", resp.read())
                try:
                    urllib.request.urlopen(base + "/no/such/route")
                    self.fail("expected 404")
                except urllib.error.HTTPError as exc:
                    self.assertEqual(exc.code, 404)
                entries = [json.loads(line) for line in log_path.read_text().splitlines()]
                self.assertEqual([e["service"] for e in entries[:2]], ["tmdb", "llm"])
                self.assertTrue(entries[1]["body"])
            finally:
                server.shutdown()
                server.server_close()
                thread.join(timeout=2)


class M6Ed25519Tests(unittest.TestCase):
    def test_rfc8032_vector_and_tamper_rejection(self):
        seed = bytes.fromhex(
            "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
        )
        want_pub = bytes.fromhex(
            "d75a980182b10ab7d54bfed3c964073a0ee172f3daa62325af021a68f707511a"
        )
        want_sig = bytes.fromhex(
            "e5564300c360ac729086e2cc806e828a84877f1eb8e5d974d873e06522490155"
            "5fb8821590a33bacc61e39701cf9b46bd25bf5f0595bbe24655141438e7a100b"
        )
        self.assertEqual(m6_ed25519.public_key(seed), want_pub)
        self.assertEqual(m6_ed25519.sign(seed, b""), want_sig)
        self.assertTrue(m6_ed25519.verify(want_pub, b"", want_sig))
        self.assertFalse(m6_ed25519.verify(want_pub, b"x", want_sig))
        tampered = bytearray(want_sig)
        tampered[-1] ^= 1
        self.assertFalse(m6_ed25519.verify(want_pub, b"", bytes(tampered)))
        self.assertFalse(m6_ed25519.verify(b"\x00" * 32, b"", want_sig))


class RunM0StaticTests(unittest.TestCase):
    def test_table_column_parser_and_path_match(self):
        sql = "CREATE TABLE t (\n\ta INTEGER NOT NULL, b VARCHAR, c TEXT, \n\tPRIMARY KEY (a)\n);\n"
        cols = run_m0_static.parse_table_columns(sql)
        self.assertEqual(cols["t"], {"a", "b", "c"})
        spec_paths = ["/api/v1/libraries/{library_id}/items"]
        self.assertTrue(run_m0_static.path_matches_spec("/api/v1/libraries/1/items", spec_paths))
        self.assertFalse(run_m0_static.path_matches_spec("/api/v1/libraries/1/other", spec_paths))

    def test_minimal_orchestrator_pass(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            spec = {
                "openapi": "3.1.0", "info": {"title": "T", "version": "0.54.0"},
                "paths": {"/api/v1/health": {"get": {
                    "summary": "Health", "operationId": "app.health", "responses": {}
                }}},
            }
            spec_path = root / "openapi.json"
            spec_path.write_text(json.dumps(spec), encoding="utf-8")
            schema_path = root / "schema.sql"
            schema_path.write_text(
                "CREATE TABLE alembic_version (\n\tversion_num VARCHAR NOT NULL\n);\n",
                encoding="utf-8",
            )
            removed = {
                "schema_version": 1,
                "api": {"routes": [], "operation_ids": [], "schema_names": [], "schema_fields": [], "query_parameters": []},
                "plugins": {"strict_removed_routes": []},
                "pending_reconciliation": [],
            }
            removed_path = root / "removed.json"
            removed_path.write_text(json.dumps(removed), encoding="utf-8")
            auth = {
                "public_allowlist": [{"method": "GET", "path": "/api/v1/health"}],
                "member_allowlist": [{"method": "GET", "path": "/api/v1/health"}],
                "path_dummies": {},
                "counts": {"public": 1, "member": 1, "path_dummies": 0},
            }
            auth_path = root / "auth.json"
            auth_path.write_text(json.dumps(auth), encoding="utf-8")
            jelly = {
                "mount": {"prefixes": [""]},
                "routes": [{"method": "GET", "path": "/System/Ping", "auth": "public"}],
                "counts": {"route_method_templates": 1, "unique_paths": 1, "public": 1, "protected": 0},
            }
            jelly_path = root / "jelly.json"
            jelly_path.write_text(json.dumps(jelly), encoding="utf-8")
            fdir = root / "fixtures"
            fdir.mkdir()
            seed = {
                "schema_expectations": {
                    "domain_table_count": 0, "explicit_create_table_count": 1,
                    "explicit_tables_total_including_virtual": 1,
                    "trigger_count": 0, "index_count": 0,
                    "search_tables": [], "virtual_tables": [],
                },
                "rows": [],
            }
            (fdir / "seed_manifest.json").write_text(json.dumps(seed), encoding="utf-8")
            secrets = {
                "master_key": "0123456789abcdef0123456789abcdef",
                "fernet": {"prefix": "enc::", "ciphertexts": {"x": "enc::abc"}},
                "argon2id": [{"username": "admin", "password_hash": "$argon2id$v=19$x"}],
            }
            (fdir / "secrets_fixtures.json").write_text(json.dumps(secrets), encoding="utf-8")
            fake = {"routes": [{"service": "tmdb", "method": "GET", "path": "/x", "json": {}}]}
            (fdir / "fake_upstream_fixtures.json").write_text(json.dumps(fake), encoding="utf-8")
            ddir = root / "differential"
            ddir.mkdir()
            reqs = {
                "profiles": {"m0": "test"},
                "requests": [{
                    "id": "health", "profiles": ["m0"], "method": "GET",
                    "path": "/api/v1/health", "auth": "none",
                }],
            }
            (ddir / "smoke_requests.json").write_text(json.dumps(reqs), encoding="utf-8")
            (ddir / "normalize_rules.json").write_text(json.dumps({"regex_replacements": []}), encoding="utf-8")
            pdir = root / "perf"
            pdir.mkdir()
            thresholds = {
                "latency_tests": [{
                    "id": "health", "path": "/api/v1/health",
                    "p50_ms_max": 10.0, "p95_ms_max": 20.0,
                }]
            }
            (pdir / "thresholds.json").write_text(json.dumps(thresholds), encoding="utf-8")
            report = run_m0_static.build_report(
                spec_path, removed_path=removed_path, auth_matrix_path=auth_path,
                jellyfin_matrix_path=jelly_path, schema_path=schema_path,
                fixtures_dir=fdir, differential_dir=ddir, perf_path=pdir,
            )
            self.assertTrue(report["ok"], report["errors"])
            # Duplicate operationId must fail the orchestrator.
            spec["paths"]["/api/v1/health2"] = {
                "get": {"summary": "H2", "operationId": "app.health", "responses": {}}
            }
            spec_path.write_text(json.dumps(spec), encoding="utf-8")
            report2 = run_m0_static.build_report(
                spec_path, removed_path=removed_path, auth_matrix_path=auth_path,
                jellyfin_matrix_path=jelly_path, schema_path=schema_path,
                fixtures_dir=fdir, differential_dir=ddir, perf_path=pdir,
            )
            self.assertFalse(report2["ok"])
            self.assertTrue(any("duplicate operationId" in e for e in report2["errors"]))


if __name__ == "__main__":
    unittest.main(verbosity=2)
