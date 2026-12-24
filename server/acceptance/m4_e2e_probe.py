#!/usr/bin/env python3
"""M4 end-to-end acceptance probe for a disposable seeded backend (stdlib only).

Exercises representative M4 flows against a running Go server seeded with the
``acceptance`` profile (``go run ./cmd/seeddb -profile acceptance``): playback
policy/marks/progress, collections CRUD and sharing, public share access,
storage registry, dormant drives, reels facets, media segments/relations and
the remote transcode config surface.

Run ONLY against a disposable seeded database, never production.
"""

from __future__ import annotations

import argparse
import http.cookiejar
import json
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
if str(HERE) not in sys.path:
    sys.path.insert(0, str(HERE))


class HttpSession:
    def __init__(self, base_url: str, timeout: float = 30.0, accept_language: str = "zh-Hans"):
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
    ) -> tuple[int, bytes, dict[str, str]]:
        url = self.base_url + path
        req_headers = {
            "Accept": "application/json",
            "Accept-Language": self.accept_language,
            "User-Agent": "movieclaw-m4-e2e-probe/1",
        }
        if body is not None:
            req_headers["Content-Type"] = "application/json"
        if headers:
            req_headers.update(headers)
        req = urllib.request.Request(url, data=body, headers=req_headers, method=method.upper())
        opener = self.opener if use_cookies else urllib.request.build_opener()
        try:
            with opener.open(req, timeout=self.timeout) as resp:
                return resp.status, resp.read(), dict(resp.headers.items())
        except urllib.error.HTTPError as exc:
            return exc.code, exc.read(), dict(exc.headers.items())

    def json_request(
        self,
        method: str,
        path: str,
        payload=None,
        *,
        use_cookies: bool = True,
    ) -> tuple[int, dict, dict[str, str]]:
        body = None
        if payload is not None:
            body = json.dumps(payload).encode("utf-8")
        status, raw, headers = self.request(method, path, body=body, use_cookies=use_cookies)
        try:
            parsed = json.loads(raw.decode("utf-8")) if raw else {}
        except json.JSONDecodeError:
            parsed = {"_raw": raw.decode("utf-8", errors="replace")[:500]}
        return status, parsed, headers

    def login(self, username: str, password: str, cookie_name: str = "movieclaw_session") -> None:
        self.jar.clear()
        status, parsed, headers = self.json_request(
            "POST", "/api/v1/auth/login", {"username": username, "password": password}
        )
        cookie = next((c.value for c in self.jar if c.name == cookie_name), None)
        if status != 200 or not cookie:
            raise RuntimeError(f"login as {username!r} failed: HTTP {status} body={parsed}")
        _ = headers


class Checker:
    def __init__(self):
        self.checks: list[dict] = []

    def check(self, name: str, ok: bool, detail: str = "") -> None:
        self.checks.append({"name": name, "ok": bool(ok), "detail": detail})
        if not ok:
            raise AssertionError(f"{name}: {detail}")

    def equal(self, name: str, actual, expected) -> None:
        self.check(name, actual == expected, f"got {actual!r}, want {expected!r}")

    @property
    def ok(self) -> bool:
        return all(c["ok"] for c in self.checks)


def expect_ok(c: Checker, name: str, status: int, body: dict) -> dict:
    c.check(name, status == 200 and body.get("success") is True, f"HTTP {status} body={body}")
    return body.get("data") or {}


def run_probe(base_url: str, *, admin_user: str, admin_password: str,
              member_user: str, member_password: str, timeout: float) -> dict:
    c = Checker()
    admin = HttpSession(base_url, timeout=timeout)
    member = HttpSession(base_url, timeout=timeout)
    anon = HttpSession(base_url, timeout=timeout)

    # Health + spec hash header.
    status, raw, headers = anon.request("GET", "/api/v1/health")
    health = json.loads(raw.decode("utf-8")) if raw else {}
    c.check("health", status == 200 and health.get("status") == "ok", f"HTTP {status} body={health}")
    spec_hash = headers.get("X-Movieclaw-Spec-Hash") or headers.get("x-movieclaw-spec-hash")
    c.check("health.spec_hash", bool(spec_hash), f"headers={headers}")

    admin.login(admin_user, admin_password)
    member.login(member_user, member_password)
    c.check("login.admin", True)
    c.check("login.member", True)

    # Playback policy (admin only) and marks/progress for member.
    policy = expect_ok(c, "playback.policy.get", *admin.json_request("GET", "/api/v1/playback/policy")[:2])
    c.equal("playback.policy.default_threshold", policy.get("played_threshold_percent"), 90)
    status, body, _ = member.json_request("GET", "/api/v1/playback/policy")
    c.equal("playback.policy.member_forbidden", status, 403)
    updated = expect_ok(c, "playback.policy.put", *admin.json_request(
        "PUT", "/api/v1/playback/policy", {"trickplay_enabled": False}
    )[:2])
    c.equal("playback.policy.updated", updated.get("trickplay_enabled"), False)

    marks = expect_ok(c, "playback.marks.set", *member.json_request(
        "POST", "/api/v1/playback/marks", {"media_item_id": 1, "favorite": True}
    )[:2])
    c.equal("playback.marks.favorite", marks.get("is_favorite"), True)
    marks = expect_ok(c, "playback.marks.get", *member.json_request(
        "GET", "/api/v1/playback/marks?media_item_id=1"
    )[:2])
    c.equal("playback.marks.persisted", marks.get("is_favorite"), True)
    progress = expect_ok(c, "playback.progress.start", *member.json_request(
        "POST", "/api/v1/playback/progress",
        {"media_item_id": 1, "season_number": 0, "episode_number": 0, "event": "start", "file_id": 1},
    )[:2])
    c.equal("playback.progress.play_count", progress.get("play_count"), 1)
    progress = expect_ok(c, "playback.progress.mid", *member.json_request(
        "POST", "/api/v1/playback/progress",
        {"media_item_id": 1, "season_number": 0, "episode_number": 0, "position_ms": 600000, "file_id": 1},
    )[:2])
    c.equal("playback.progress.position", progress.get("position_ms"), 600000)

    # Collections CRUD + membership.
    created = expect_ok(c, "collections.create", *admin.json_request(
        "POST", "/api/v1/collections",
        {"name": "M4 E2E 清单", "item_ids": [1], "visibility": "private"},
    )[:2])
    col_id = int(created.get("id") or 0)
    c.check("collections.create.id", col_id > 0, f"data={created}")
    c.equal("collections.create.count", created.get("item_count"), 1)
    added = expect_ok(c, "collections.items.add", *admin.json_request(
        "POST", f"/api/v1/collections/{col_id}/items", {"media_item_ids": [2, 1]}
    )[:2])
    c.equal("collections.items.count", added.get("item_count"), 2)
    listed = expect_ok(c, "collections.get", *admin.json_request("GET", f"/api/v1/collections/{col_id}")[:2])
    c.equal("collections.get.name", listed.get("name"), "M4 E2E 清单")
    items_status, items_body, _ = admin.json_request("GET", f"/api/v1/collections/{col_id}/items")
    items_data = items_body.get("data") or []
    c.check("collections.items.list", items_status == 200 and len(items_data) == 2,
            f"HTTP {items_status} data={items_data}")

    # Collection share + public probe/collection view, then revoke via shares list.
    col_share = expect_ok(c, "collection.share.create", *admin.json_request(
        "POST", f"/api/v1/collections/{col_id}/share", {}
    )[:2])
    col_slug = col_share.get("slug") or ""
    col_share_id = int(col_share.get("id") or 0)
    c.check("collection.share.slug", len(col_slug) == 16, f"view={col_share}")
    probe = expect_ok(c, "collection.share.probe", *anon.json_request("GET", f"/api/v1/share/{col_slug}")[:2])
    c.equal("collection.share.probe.requires_password", probe.get("requires_password"), False)
    public_col = expect_ok(c, "collection.share.public_collection", *anon.json_request(
        "GET", f"/api/v1/share/{col_slug}/collection"
    )[:2])
    c.equal("collection.share.public_collection.name", public_col.get("name"), "M4 E2E 清单")
    revoked = expect_ok(c, "shares.revoke.collection", *admin.json_request(
        "DELETE", f"/api/v1/shares/{col_share_id}"
    )[:2])
    c.equal("shares.revoke.collection.revoked", revoked.get("revoked"), True)
    status, body, _ = anon.json_request("GET", f"/api/v1/share/{col_slug}")
    c.equal("collection.share.revoked_404", status, 404)
    c.equal("collection.share.revoked_code", body.get("code"), "SHARE_NOT_FOUND")

    # Item share + public item projection, then revoke via item endpoint.
    item_share = expect_ok(c, "item.share.create", *admin.json_request(
        "POST", "/api/v1/libraries/1/items/1/share", {}
    )[:2])
    item_slug = item_share.get("slug") or ""
    c.check("item.share.slug", len(item_slug) == 16, f"view={item_share}")
    public_item = expect_ok(c, "item.share.public_item", *anon.json_request(
        "GET", f"/api/v1/share/{item_slug}/item"
    )[:2])
    c.equal("item.share.public_item.title", public_item.get("title"), "某电影")
    shares = expect_ok(c, "shares.list", *admin.json_request("GET", "/api/v1/shares")[:2])
    c.check("shares.list.array", isinstance(shares, list), f"shares={shares}")
    revoked = expect_ok(c, "item.share.revoke", *admin.json_request(
        "DELETE", "/api/v1/libraries/1/items/1/share"
    )[:2])
    c.equal("item.share.revoke.revoked", revoked.get("revoked"), True)
    status, _, _ = anon.json_request("GET", f"/api/v1/share/{item_slug}/item")
    c.equal("item.share.revoked_404", status, 404)

    # Storage registry (admin only), poll until background usage snapshot settles.
    status, _, _ = member.json_request("GET", "/api/v1/app/storage")
    c.equal("storage.member_forbidden", status, 403)
    usage = None
    deadline = time.time() + 10
    while time.time() < deadline:
        data = expect_ok(c, "storage.usage", *admin.json_request("GET", "/api/v1/app/storage")[:2])
        if data.get("computing") is False and isinstance(data.get("usage"), dict):
            usage = data["usage"]
            break
        time.sleep(0.1)
    c.check("storage.usage.settled", usage is not None, "storage usage did not settle")
    dirs = usage.get("dirs") if isinstance(usage, dict) else None
    keys = [d.get("key") for d in dirs] if isinstance(dirs, list) else []
    c.equal("storage.registry.count", len(keys), 22)
    for forbidden in ("models", "cache.subtitle_gen", "plugins.patch", "plugins.local",
                      "plugins.boot", "plugins.features", "plugins.safe_mode"):
        c.check(f"storage.removed_absent.{forbidden}", forbidden not in keys, f"keys={keys}")

    # Dormant drives surface.
    status_data = expect_ok(c, "drives.status", *admin.json_request("GET", "/api/v1/drives/status")[:2])
    c.equal("drives.status.active", status_data.get("active"), False)
    backends = admin.json_request("GET", "/api/v1/drives/backends")
    c.check("drives.backends.empty", backends[0] == 200 and backends[1].get("data") == [],
            f"HTTP {backends[0]} body={backends[1]}")
    settings = expect_ok(c, "drives.settings.get", *admin.json_request("GET", "/api/v1/drives/settings")[:2])
    c.equal("drives.settings.default", settings.get("remove_download_tasks"), True)
    saved = expect_ok(c, "drives.settings.put", *admin.json_request(
        "PUT", "/api/v1/drives/settings", {"remove_download_tasks": False}
    )[:2])
    c.equal("drives.settings.saved", saved.get("remove_download_tasks"), False)
    expect_ok(c, "drives.settings.restore", *admin.json_request(
        "PUT", "/api/v1/drives/settings", {"remove_download_tasks": True}
    )[:2])

    # Reels facets, transcode config, media segments/relations.
    expect_ok(c, "reels.facets", *admin.json_request("GET", "/api/v1/reels/facets")[:2])
    cfg = expect_ok(c, "transcode.config.show", *admin.json_request("GET", "/api/v1/transcode-worker/config")[:2])
    c.check("transcode.config.no_token", "token" not in cfg, f"config={cfg}")
    seg_status, seg_body, _ = admin.json_request("GET", "/api/v1/libraries/2/items/2/segments")
    c.check("media.segments", seg_status == 200 and isinstance(seg_body.get("data"), list),
            f"HTTP {seg_status} body={seg_body}")
    rel_status, rel_body, _ = admin.json_request("GET", "/api/v1/libraries/2/items/2/relations")
    c.check("media.relations", rel_status == 200 and rel_body.get("success") is True,
            f"HTTP {rel_status} body={rel_body}")

    # Cleanup collection.
    admin.json_request("DELETE", f"/api/v1/collections/{col_id}")

    return {
        "ok": c.ok,
        "base_url": base_url,
        "checks": c.checks,
        "summary": {"checks": len(c.checks), "passed": sum(1 for x in c.checks if x["ok"])},
        "disclaimer": "Point only at a disposable seeded database.",
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base-url", required=True)
    parser.add_argument("--admin-user", default="admin")
    parser.add_argument("--admin-password", default="s3cret-pass")
    parser.add_argument("--member-user", default="family")
    parser.add_argument("--member-password", default="family-pass-1")
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json", action="store_true")
    parser.add_argument("--report", type=Path, default=None)
    args = parser.parse_args(argv)

    try:
        report = run_probe(
            args.base_url,
            admin_user=args.admin_user, admin_password=args.admin_password,
            member_user=args.member_user, member_password=args.member_password,
            timeout=args.timeout,
        )
    except AssertionError as exc:
        report = {
            "ok": False,
            "base_url": args.base_url,
            "error": str(exc),
            "disclaimer": "Point only at a disposable seeded database.",
        }
        if args.json:
            print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
        else:
            print(f"m4_e2e_probe: FAIL {exc}", file=sys.stderr)
        return 1
    except Exception as exc:  # connection errors are failures, not crashes
        print(f"m4_e2e_probe: {exc}", file=sys.stderr)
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
        print(f"m4_e2e_probe: PASS checks={s['checks']} passed={s['passed']}")
    return 0 if report["ok"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
