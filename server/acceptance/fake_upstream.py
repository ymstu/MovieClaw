#!/usr/bin/env python3
"""Deterministic fake external service for MovieClaw acceptance runs.

Stdlib only. Serves the routes in ``fixtures/fake_upstream_fixtures.json`` and
appends every request to a JSONL log so tests can assert what the server asked
for. The same fixture file works for the Python reference and the Go candidate.

Usage:
    python3 server/acceptance/fake_upstream.py --port 18080 --log /tmp/upstream.jsonl
    python3 server/acceptance/fake_upstream.py --port 0  # prints selected port

Environment variables can point the backend at this server:
    TMDB_API_BASE_URL=http://127.0.0.1:<port>/3
    TMDB_IMAGE_BASE_URL=http://127.0.0.1:<port>/t/p
    UPDATE_API_BASE_URL=http://127.0.0.1:<port>
    plugin catalog URL / LLM provider base_url -> http://127.0.0.1:<port>/...
"""

from __future__ import annotations

import argparse
import base64
import json
import sys
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from urllib.parse import parse_qs, urlsplit


DEFAULT_FIXTURE = Path(__file__).with_name("fixtures") / "fake_upstream_fixtures.json"


def load_routes(path: Path) -> list[dict]:
    data = json.loads(path.read_text(encoding="utf-8"))
    routes = data.get("routes")
    if not isinstance(routes, list):
        raise SystemExit(f"{path}: missing routes list")
    for index, route in enumerate(routes):
        if not isinstance(route, dict) or "path" not in route:
            raise SystemExit(f"{path}: route[{index}] missing path")
        route.setdefault("method", "GET")
        route.setdefault("status", 200)
    return routes


def _query_matches(query: dict[str, list[str]], route: dict) -> bool:
    when = route.get("when") or {}
    for key, needle in (when.get("query_contains") or {}).items():
        values = query.get(key, [])
        if not any(str(needle) in value for value in values):
            return False
    for key, expected in (when.get("query_equals") or {}).items():
        if query.get(key, [None])[0] != expected:
            return False
    for key in when.get("query_present") or []:
        if key not in query:
            return False
    return True


def _body_matches(body: bytes, headers, route: dict) -> bool:
    when = route.get("when") or {}
    text = body.decode("utf-8", errors="replace")
    needles = when.get("body_contains")
    if isinstance(needles, str):
        needles = [needles]
    if needles:
        for needle in needles:
            if needle not in text:
                return False
    for key, expected in (when.get("headers") or {}).items():
        actual = headers.get(key)
        if actual is None:
            return False
        if str(actual).lower() != str(expected).lower():
            return False
    return True


def match_route(routes: list[dict], method: str, path: str, query: dict, body: bytes, headers) -> tuple[int | None, dict | None]:
    for index, route in enumerate(routes):
        if str(route["method"]).upper() != method.upper():
            continue
        if route["path"] != path:
            continue
        if not _query_matches(query, route):
            continue
        if not _body_matches(body, headers, route):
            continue
        return index, route
    return None, None


def _log_request(log_path: Path | None, entry: dict) -> None:
    if log_path is None:
        return
    with log_path.open("a", encoding="utf-8") as fh:
        fh.write(json.dumps(entry, ensure_ascii=False, sort_keys=True) + "\n")


def make_handler(routes: list[dict], log_path: Path | None, quiet: bool):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt: str, *args) -> None:  # noqa: A003
            if not quiet:
                sys.stderr.write("%s - %s\n" % (self.address_string(), fmt % args))

        def _handle(self) -> None:
            length = int(self.headers.get("Content-Length") or "0")
            body = self.rfile.read(length) if length else b""
            parsed = urlsplit(self.path)
            query = parse_qs(parsed.query, keep_blank_values=True)
            headers = {k: v for k, v in self.headers.items()}
            if parsed.path == "/__healthz":
                self._respond(200, {"Content-Type": "application/json"}, b'{"ok":true}', "healthz", None, parsed, query, body, headers)
                return
            index, route = match_route(routes, self.command, parsed.path, query, body, headers)
            if route is None:
                payload = json.dumps(
                    {"error": "no fixture route", "method": self.command, "path": parsed.path},
                    ensure_ascii=False,
                ).encode("utf-8")
                self._respond(404, {"Content-Type": "application/json"}, payload, None, None, parsed, query, body, headers)
                return
            status = int(route.get("status", 200))
            resp_headers = {"Content-Type": "application/json", **{
                k: str(v) for k, v in (route.get("headers") or {}).items()
            }}
            if "body_base64" in route:
                payload = base64.b64decode(route["body_base64"])
            elif "json" in route:
                payload = json.dumps(route["json"], ensure_ascii=False).encode("utf-8")
                resp_headers.setdefault("Content-Type", "application/json")
            elif "body" in route:
                payload = str(route["body"]).encode("utf-8")
            else:
                payload = b""
            self._respond(status, resp_headers, payload, route.get("service"), index, parsed, query, body, headers)

        def _respond(self, status, headers, payload, service, rule_index, parsed, query, body, req_headers) -> None:
            self.send_response(status)
            for key, value in headers.items():
                self.send_header(key, value)
            self.send_header("Content-Length", str(len(payload)))
            self.end_headers()
            if self.command != "HEAD":
                self.wfile.write(payload)
            _log_request(log_path, {
                "method": self.command,
                "path": parsed.path,
                "query": {k: v for k, v in sorted(query.items())},
                "headers": {k.lower(): v for k, v in sorted(req_headers.items())},
                "body": body.decode("utf-8", errors="replace"),
                "service": service,
                "rule_index": rule_index,
                "status": status,
            })

        def do_GET(self) -> None:  # noqa: N802
            self._handle()

        def do_HEAD(self) -> None:  # noqa: N802
            self._handle()

        def do_POST(self) -> None:  # noqa: N802
            self._handle()

        def do_PUT(self) -> None:  # noqa: N802
            self._handle()

        def do_DELETE(self) -> None:  # noqa: N802
            self._handle()

    return Handler


def serve(fixture_path: Path, host: str = "127.0.0.1", port: int = 0, log_path: Path | None = None, quiet: bool = False):
    routes = load_routes(fixture_path)
    handler = make_handler(routes, log_path, quiet)
    server = ThreadingHTTPServer((host, port), handler)
    return server, routes


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--fixture", type=Path, default=DEFAULT_FIXTURE)
    parser.add_argument("--host", default="127.0.0.1")
    parser.add_argument("--port", type=int, default=0, help="0 selects an ephemeral port")
    parser.add_argument("--log", type=Path, default=None, help="append request JSONL here")
    parser.add_argument("--quiet", action="store_true")
    args = parser.parse_args(argv)

    if args.log:
        args.log.parent.mkdir(parents=True, exist_ok=True)
    server, routes = serve(args.fixture, args.host, args.port, args.log, args.quiet)
    port = server.server_address[1]
    print(json.dumps({"host": args.host, "port": port, "routes": len(routes)}), flush=True)
    try:
        server.serve_forever()
    except KeyboardInterrupt:
        pass
    finally:
        server.server_close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
