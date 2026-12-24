#!/usr/bin/env python3
"""Black-box differential harness: Python reference vs Go candidate API.

Stdlib only. Sends the same requests from ``differential/smoke_requests.json``
to two running backends (reference and candidate), normalizes inherently
run-specific values with ``differential/normalize_rules.json``, and reports any
status/body/header mismatch. Requires both backends to be separately seeded
from the same deterministic fixture DB and pointed at the same fake upstream
when upstream calls are exercised.

Usage:
    python3 server/acceptance/differential/diff_harness.py \
        --reference-url http://127.0.0.1:18001 \
        --candidate-url http://127.0.0.1:18002 \
        --profile m0
"""

from __future__ import annotations

import argparse
import json
import re
import sys
import urllib.parse
from pathlib import Path

HERE = Path(__file__).resolve().parent
ACCEPTANCE = HERE.parent
if str(ACCEPTANCE) not in sys.path:
    sys.path.insert(0, str(ACCEPTANCE))

from route_auth_probe import HttpSession  # noqa: E402

_DROP = object()


class Normalizer:
    def __init__(self, config: dict):
        self.config = config
        self.timestamp_keys = set(config.get("timestamp_keys") or [])
        self.secret_keys = set(config.get("secret_keys") or [])
        self.opaque_id_keys = set(config.get("opaque_id_keys") or [])
        self.drop_keys = set(config.get("drop_keys") or [])
        self.placeholder_keys = dict(config.get("placeholder_keys") or {})
        self.timestamp_patterns = [
            re.compile(p) for p in (config.get("timestamp_value_patterns") or [])
        ]
        self.signed_params = sorted(
            (str(p) for p in (config.get("signed_url_query_params") or [])),
            key=len,
            reverse=True,
        )
        if self.signed_params:
            names = "|".join(re.escape(p) for p in self.signed_params)
            self.signed_query_re = re.compile(
                rf"(?P<prefix>[?&])(?P<name>{names})=(?P<value>[^&#\s\"'<>]*)"
            )
        else:
            self.signed_query_re = None
        self.regex_replacements = [
            (re.compile(item["pattern"]), str(item["replacement"]))
            for item in (config.get("regex_replacements") or [])
        ]

    @staticmethod
    def _placeholder(value, placeholder: str):
        if value is None or value == "":
            return value
        return placeholder

    def normalize_string(self, value: str) -> str:
        for pattern in self.timestamp_patterns:
            if pattern.match(value):
                return "<timestamp>"
        out = value
        if self.signed_query_re is not None:
            out = self.signed_query_re.sub(
                lambda m: f"{m.group('prefix')}{m.group('name')}=<signed>", out
            )
        for pattern, replacement in self.regex_replacements:
            out = pattern.sub(replacement, out)
        return out

    def normalize(self, value, key: str | None = None):
        if key is not None:
            if key in self.drop_keys:
                return _DROP
            if key in self.placeholder_keys:
                return self._placeholder(value, str(self.placeholder_keys[key]))
            if key in self.timestamp_keys:
                return self._placeholder(value, "<timestamp>")
            if key in self.secret_keys:
                return self._placeholder(value, "<secret>")
            if key in self.opaque_id_keys:
                return self._placeholder(value, "<opaque-id>")
        if isinstance(value, dict):
            result = {}
            for k, v in value.items():
                normalized = self.normalize(v, str(k))
                if normalized is not _DROP:
                    result[k] = normalized
            return result
        if isinstance(value, list):
            result_list = []
            for item in value:
                normalized = self.normalize(item)
                if normalized is not _DROP:
                    result_list.append(normalized)
            return result_list
        if isinstance(value, str):
            return self.normalize_string(value)
        return value


def first_diff(a, b, path: str = "$"):
    if type(a) is not type(b):
        return {
            "kind": "type",
            "path": path,
            "reference": _short(a),
            "candidate": _short(b),
            "detail": f"type {type(a).__name__} vs {type(b).__name__}",
        }
    if isinstance(a, dict):
        keys = sorted(set(a) | set(b))
        for key in keys:
            if key not in a:
                return {
                    "kind": "missing_in_reference",
                    "path": f"{path}.{key}",
                    "candidate": _short(b[key]),
                }
            if key not in b:
                return {
                    "kind": "missing_in_candidate",
                    "path": f"{path}.{key}",
                    "reference": _short(a[key]),
                }
            diff = first_diff(a[key], b[key], f"{path}.{key}")
            if diff:
                return diff
        return None
    if isinstance(a, list):
        if len(a) != len(b):
            return {
                "kind": "length",
                "path": path,
                "reference": len(a),
                "candidate": len(b),
                "detail": f"list length {len(a)} vs {len(b)}",
            }
        for index, (x, y) in enumerate(zip(a, b)):
            diff = first_diff(x, y, f"{path}[{index}]")
            if diff:
                return diff
        return None
    if a != b:
        return {
            "kind": "value",
            "path": path,
            "reference": _short(a),
            "candidate": _short(b),
        }
    return None


def _short(value, limit: int = 300):
    try:
        text = json.dumps(value, ensure_ascii=False, sort_keys=True)
    except (TypeError, ValueError):
        text = repr(value)
    if len(text) > limit:
        text = text[:limit] + f"...(+{len(text) - limit})"
    return text if not isinstance(value, str) else value if len(value) <= limit else value[:limit] + "..."


def _header(headers: dict[str, str], name: str) -> str | None:
    lowered = name.lower()
    for key, value in headers.items():
        if key.lower() == lowered:
            return value
    return None


def normalized_header_value(name: str, value: str | None, config: dict) -> str | None:
    if value is None:
        return None
    if config.get("compare_header_media_type_only") and name.lower() == "content-type":
        return value.split(";", 1)[0].strip().lower()
    return value.strip()


class RequestError(RuntimeError):
    pass


class TargetClient:
    def __init__(
        self,
        label: str,
        base_url: str,
        *,
        admin_user: str,
        admin_password: str,
        member_user: str,
        member_password: str,
        cookie_name: str,
        timeout: float,
    ):
        self.label = label
        self.base_url = base_url.rstrip("/")
        self.session = HttpSession(self.base_url, timeout=timeout)
        self.admin_user = admin_user
        self.admin_password = admin_password
        self.member_user = member_user
        self.member_password = member_password
        self.cookie_name = cookie_name
        self.cookies: dict[str, str] = {}
        self.jellyfin_token: str | None = None

    def _cookie_for(self, auth: str) -> str:
        if auth not in self.cookies:
            username, password = (
                (self.admin_user, self.admin_password)
                if auth == "admin"
                else (self.member_user, self.member_password)
            )
            try:
                self.cookies[auth] = self.session.login(username, password, self.cookie_name)
            except Exception as exc:
                raise RequestError(f"{self.label}: login as {username!r} failed: {exc}") from exc
        return self.cookies[auth]

    def _jellyfin_token(self) -> str:
        if self.jellyfin_token is not None:
            return self.jellyfin_token
        header = (
            'MediaBrowser Client="Differential", Device="Smoke", '
            'DeviceId="differential-probe", Version="1.0"'
        )
        body = json.dumps(
            {"Username": self.admin_user, "Pw": self.admin_password}, ensure_ascii=False
        ).encode("utf-8")
        try:
            status, raw, _headers = self.session.request(
                "POST",
                "/Users/AuthenticateByName",
                body=body,
                headers={"Authorization": header},
                use_cookies=False,
            )
        except Exception as exc:
            raise RequestError(f"{self.label}: jellyfin login request failed: {exc}") from exc
        if status != 200:
            raise RequestError(
                f"{self.label}: jellyfin login HTTP {status}: "
                f"{raw.decode('utf-8', errors='replace')[:300]}"
            )
        try:
            data = json.loads(raw.decode("utf-8"))
            token = data["AccessToken"]
        except Exception as exc:
            raise RequestError(f"{self.label}: jellyfin login parse error: {exc}") from exc
        self.jellyfin_token = str(token)
        return self.jellyfin_token

    def send(self, request: dict) -> tuple[int, dict[str, str], bytes]:
        method = str(request.get("method", "GET")).upper()
        path = str(request.get("path", "/"))
        query = request.get("query")
        if query:
            parts = urllib.parse.urlsplit(path)
            existing = urllib.parse.parse_qsl(parts.query, keep_blank_values=True)
            extra = []
            for key, value in query.items():
                if isinstance(value, (list, tuple)):
                    extra.extend((key, str(item)) for item in value)
                else:
                    extra.append((key, str(value)))
            encoded = urllib.parse.urlencode(existing + extra, doseq=True)
            path = urllib.parse.urlunsplit((parts.scheme, parts.netloc, parts.path, encoded, parts.fragment))

        auth = request.get("auth", "none")
        headers = {str(k): str(v) for k, v in (request.get("headers") or {}).items()}
        if auth == "admin":
            headers["Cookie"] = f"{self.cookie_name}={self._cookie_for('admin')}"
        elif auth == "member":
            headers["Cookie"] = f"{self.cookie_name}={self._cookie_for('member')}"
        elif auth == "jellyfin":
            headers["X-Emby-Token"] = self._jellyfin_token()
        elif auth != "none":
            raise RequestError(f"{self.label}: unknown auth mode {auth!r}")

        raw_body = request.get("raw_body")
        if raw_body is not None:
            body = str(raw_body).encode("utf-8")
        elif "body" in request and request["body"] is not None:
            body = json.dumps(request["body"], ensure_ascii=False).encode("utf-8")
        else:
            body = None
        try:
            status, body, headers = self.session.request(
                method, path, body=body, headers=headers, use_cookies=False
            )
            return status, headers, body
        except Exception as exc:
            raise RequestError(f"{self.label}: request failed: {exc}") from exc


def compare_responses(
    request: dict,
    ref: tuple[int, dict[str, str], bytes],
    cand: tuple[int, dict[str, str], bytes],
    normalizer: Normalizer,
) -> list[dict]:
    ref_status, ref_headers, ref_body = ref
    cand_status, cand_headers, cand_body = cand
    differences: list[dict] = []
    expected = request.get("expect_status")
    if expected is not None:
        if ref_status != expected:
            differences.append({
                "kind": "unexpected_reference_status",
                "path": "$status",
                "reference": ref_status,
                "expected": expected,
            })
        if cand_status != expected:
            differences.append({
                "kind": "unexpected_candidate_status",
                "path": "$status",
                "candidate": cand_status,
                "expected": expected,
            })
    if ref_status != cand_status:
        differences.append({
            "kind": "status",
            "path": "$status",
            "reference": ref_status,
            "candidate": cand_status,
        })

    config = normalizer.config
    for header_name in config.get("compare_headers") or []:
        rv = normalized_header_value(header_name, _header(ref_headers, header_name), config)
        cv = normalized_header_value(header_name, _header(cand_headers, header_name), config)
        if rv != cv:
            differences.append({
                "kind": "header",
                "path": f"$header.{header_name.lower()}",
                "reference": rv,
                "candidate": cv,
            })

    ref_ct = (_header(ref_headers, "Content-Type") or "").lower()
    cand_ct = (_header(cand_headers, "Content-Type") or "").lower()
    is_json = "json" in ref_ct or "json" in cand_ct
    if is_json:
        def parse(raw: bytes):
            if raw == b"":
                return None, None
            try:
                return json.loads(raw.decode("utf-8")), None
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                return None, str(exc)

        ref_json, ref_err = parse(ref_body)
        cand_json, cand_err = parse(cand_body)
        if ref_err or cand_err:
            differences.append({
                "kind": "json_parse",
                "path": "$body",
                "reference": ref_err,
                "candidate": cand_err,
            })
        else:
            diff = first_diff(normalizer.normalize(ref_json), normalizer.normalize(cand_json))
            if diff:
                differences.append(diff)
    else:
        ref_norm = normalizer.normalize_string(ref_body.decode("utf-8", errors="replace"))
        cand_norm = normalizer.normalize_string(cand_body.decode("utf-8", errors="replace"))
        if ref_norm != cand_norm:
            differences.append({
                "kind": "body",
                "path": "$body",
                "reference": _short(ref_norm),
                "candidate": _short(cand_norm),
            })
    return differences


def run_differential(
    reference_url: str,
    candidate_url: str,
    *,
    requests_path: Path,
    normalize_path: Path,
    profile: str = "m0",
    admin_user: str = "admin",
    admin_password: str = "s3cret-pass",
    member_user: str = "family",
    member_password: str = "family-pass-1",
    cookie_name: str = "movieclaw_session",
    timeout: float = 30.0,
    include_bodies: bool = False,
) -> dict:
    requests_doc = json.loads(requests_path.read_text(encoding="utf-8"))
    normalize_doc = json.loads(normalize_path.read_text(encoding="utf-8"))
    normalizer = Normalizer(normalize_doc)
    all_requests = requests_doc.get("requests")
    if not isinstance(all_requests, list) or not all_requests:
        raise ValueError(f"{requests_path}: missing requests list")
    selected = []
    for req in all_requests:
        profiles = req.get("profiles") or ["m0"]
        if profile == "all" or profile in profiles:
            selected.append(req)
    if not selected:
        raise ValueError(f"no requests selected for profile {profile!r}")

    clients = {
        "reference": TargetClient(
            "reference", reference_url,
            admin_user=admin_user, admin_password=admin_password,
            member_user=member_user, member_password=member_password,
            cookie_name=cookie_name, timeout=timeout,
        ),
        "candidate": TargetClient(
            "candidate", candidate_url,
            admin_user=admin_user, admin_password=admin_password,
            member_user=member_user, member_password=member_password,
            cookie_name=cookie_name, timeout=timeout,
        ),
    }
    results: list[dict] = []
    for req in selected:
        request_id = req.get("id") or f"{req.get('method')} {req.get('path')}"
        entry = {
            "id": request_id,
            "profiles": req.get("profiles") or ["m0"],
            "method": str(req.get("method", "GET")).upper(),
            "path": req.get("path"),
            "auth": req.get("auth", "none"),
            "ok": False,
        }
        try:
            ref_resp = clients["reference"].send(req)
            cand_resp = clients["candidate"].send(req)
        except RequestError as exc:
            entry["differences"] = [{"kind": "request_error", "detail": str(exc)}]
            results.append(entry)
            continue
        differences = compare_responses(req, ref_resp, cand_resp, normalizer)
        entry["reference_status"] = ref_resp[0]
        entry["candidate_status"] = cand_resp[0]
        if include_bodies:
            entry["reference_body"] = ref_resp[2].decode("utf-8", errors="replace")
            entry["candidate_body"] = cand_resp[2].decode("utf-8", errors="replace")
        entry["differences"] = differences
        entry["ok"] = not differences
        results.append(entry)

    passed = sum(1 for r in results if r["ok"])
    return {
        "ok": passed == len(results),
        "profile": profile,
        "reference_url": reference_url,
        "candidate_url": candidate_url,
        "requests_file": str(requests_path),
        "normalize_file": str(normalize_path),
        "summary": {"requests": len(results), "passed": passed, "failed": len(results) - passed},
        "results": results,
        "disclaimer": "Point both URLs only at disposable seeded databases.",
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--reference-url", required=True)
    parser.add_argument("--candidate-url", required=True)
    parser.add_argument(
        "--requests", type=Path, default=HERE / "smoke_requests.json"
    )
    parser.add_argument(
        "--normalize", type=Path, default=HERE / "normalize_rules.json"
    )
    parser.add_argument("--profile", choices=("m0", "m1", "m4", "all"), default="m0")
    parser.add_argument("--admin-user", default="admin")
    parser.add_argument("--admin-password", default="s3cret-pass")
    parser.add_argument("--member-user", default="family")
    parser.add_argument("--member-password", default="family-pass-1")
    parser.add_argument("--cookie-name", default="movieclaw_session")
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--include-bodies", action="store_true")
    parser.add_argument("--json", action="store_true")
    parser.add_argument("--report", type=Path, default=None, help="optional JSON report output path")
    args = parser.parse_args(argv)

    try:
        report = run_differential(
            args.reference_url, args.candidate_url,
            requests_path=args.requests, normalize_path=args.normalize,
            profile=args.profile, admin_user=args.admin_user,
            admin_password=args.admin_password, member_user=args.member_user,
            member_password=args.member_password, cookie_name=args.cookie_name,
            timeout=args.timeout, include_bodies=args.include_bodies,
        )
    except (OSError, json.JSONDecodeError, ValueError) as exc:
        print(f"diff_harness: {exc}", file=sys.stderr)
        return 2

    if args.report:
        args.report.parent.mkdir(parents=True, exist_ok=True)
        args.report.write_text(
            json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True) + "\n",
            encoding="utf-8",
        )
    if args.json:
        print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    else:
        s = report["summary"]
        print(
            f"diff_harness: {'PASS' if report['ok'] else 'FAIL'} profile={report['profile']} "
            f"requests={s['requests']} passed={s['passed']} failed={s['failed']}"
        )
        for result in report["results"]:
            if result["ok"]:
                continue
            print(
                f"  FAIL {result['id']} ({result['method']} {result['path']}, auth={result['auth']}): "
                f"status {result.get('reference_status')} vs {result.get('candidate_status')}"
            )
            for diff in result["differences"]:
                print(f"    {diff}")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
