#!/usr/bin/env python3
"""Live M1 auth / member / capability / scope-boundary verification.

Runs against a disposable seeded server. Covers:
  * health envelope, X-Movieclaw-Spec-Hash and security headers;
  * error envelope + Accept-Language i18n (zh-Hans/en/de/es, unsupported -> en,
    no header -> zh-Hans) and Content-Language;
  * login/logout/me session flow, Cookie attributes, wrong-password/unknown
    user/validation errors, session revocation after logout;
  * member CRUD (create/list/get/update/capability toggles/library whitelist/
    reset-password/sign-out/disable-enable/delete), member role/capabilities
    snapshot, member forbidden admin endpoints, allow_search toggle behavior;
  * scoped auth matrix: only PR-declared endpoints (or template required when no
    --declared) are probed anonymous/member; strict removed routes and
    out-of-M1 / undeclared sample routes must return the unified 404 (not
    401/405/500/fake 200).

Usage:
  python3 verify_auth.py --base http://127.0.0.1:18090 --repo /path/to/MovieClaw \
      --profile dev-seed [--declared declared.json] [--json-out auth.json]
Exit 0 = no blocking failures. Never run against production.
"""

from __future__ import annotations

import argparse
import json
import sys
import time
import urllib.parse
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import (  # noqa: E402
    FROZEN_SPEC_SHA16,
    Recorder,
    Session,
    auth_matrix,
    cookie_header_value,
    credentials,
    declared_keys,
    error_envelope_problems,
    fill_api_path,
    header,
    is_declared,
    load_declared,
    load_json,
    parse_json,
    security_header_problems,
    success_envelope_problems,
    template_keys,
)

TEMPLATE_PATH = HERE / "declared_endpoints.json"


def header_spec_hash_ok(headers: dict[str, str]) -> bool:
    return header(headers, "X-Movieclaw-Spec-Hash") == FROZEN_SPEC_SHA16


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True)
    parser.add_argument("--repo", type=Path, default=HERE.parents[2])
    parser.add_argument("--profile", choices=["manifest", "dev-seed"], default="manifest")
    parser.add_argument("--admin-user", default=None)
    parser.add_argument("--admin-password", default=None)
    parser.add_argument("--member-user", default=None)
    parser.add_argument("--member-password", default=None)
    parser.add_argument("--jellyfin-server-id", default=None)
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    repo = args.repo.resolve()
    creds = credentials(args)
    template = load_json(TEMPLATE_PATH)
    manifest = load_declared(args.declared) if args.declared else {}
    rec = Recorder("M1 auth verification")

    def in_scope(kind: str, method: str, path: str) -> bool:
        return is_declared(manifest, kind, method, path, template=template, required_group="required")

    scalar = Session(args.base, timeout=args.timeout)
    admin = Session(args.base, timeout=args.timeout)
    member = Session(args.base, timeout=args.timeout)
    anon = Session(args.base, timeout=args.timeout)

    # ------------------------------------------------------------------ health
    status, raw, headers = scalar.request("GET", "/api/v1/health")
    body = parse_json(raw)
    # v0.54 health is a flat payload (no success/data envelope); accept that
    # shape and the enveloped variant, requiring the documented fields.
    health_ok = (
        status == 200
        and isinstance(body, dict)
        and (
            (body.get("status") == "ok" and body.get("version") == "0.54.0" and body.get("spec_hash") == FROZEN_SPEC_SHA16)
            or (
                body.get("success") is True
                and isinstance(body.get("data"), dict)
                and body["data"].get("spec_hash") == FROZEN_SPEC_SHA16
            )
        )
    )
    rec.check(
        "health.status_200_envelope",
        health_ok,
        f"status={status} body={raw[:200]!r}",
        gate="G2",
        evidence={"status": status, "body": body if isinstance(body, dict) else None},
    )
    rec.check(
        "health.spec_hash_header",
        header_spec_hash_ok(headers),
        f"X-Movieclaw-Spec-Hash={header(headers, 'X-Movieclaw-Spec-Hash')!r} want {FROZEN_SPEC_SHA16}",
        gate="G2",
    )
    hash_body = None
    if isinstance(body, dict):
        if "spec_hash" in body:
            hash_body = body.get("spec_hash")
        elif isinstance(body.get("data"), dict) and "spec_hash" in body["data"]:
            hash_body = body["data"].get("spec_hash")
    if hash_body is not None:
        rec.check(
            "health.spec_hash_body",
            hash_body == FROZEN_SPEC_SHA16,
            f"spec_hash={hash_body!r}",
            gate="G2",
        )
    problems = security_header_problems(headers)
    rec.check("health.security_headers", not problems, "; ".join(problems), gate="G2", evidence={"problems": problems})

    # ------------------------------------------------- auth bootstrap (public)
    if in_scope("api", "GET", "/api/v1/auth/bootstrap") or not manifest:
        status, raw, headers = anon.request("GET", "/api/v1/auth/bootstrap")
        body = parse_json(raw)
        data = body.get("data") if isinstance(body, dict) else None
        ok = (
            status == 200
            and not success_envelope_problems(body)
            and isinstance(data, dict)
            and isinstance(data.get("initialized"), bool)
            and isinstance(data.get("native_device_kinds"), list)
        )
        rec.check("auth.bootstrap_status", ok, f"status={status} data={data!r} body={raw[:200]!r}", gate="G3")
        sp = security_header_problems(headers)
        rec.check("auth.bootstrap_security_headers", not sp, "; ".join(sp), gate="G2")
    else:
        rec.skip("auth.bootstrap_status", "GET /api/v1/auth/bootstrap not declared", gate="G3")

    # ------------------------------------------- i18n / error envelope on /me
    locale_expect = [
        ("zh-Hans", "zh-Hans"),
        ("en", "en"),
        ("en-US,en;q=0.9", "en"),
        ("de", "de"),
        ("es-419", "es"),
        ("fr-FR,ja;q=0.8", "en"),
    ]
    messages: dict[str, str] = {}
    i18n_problems: list[str] = []
    for accept, want_lang in locale_expect:
        s = Session(args.base, timeout=args.timeout, accept_language=accept)
        st, rw, hd = s.request("GET", "/api/v1/auth/me")
        j = parse_json(rw)
        env = error_envelope_problems(rw, st)
        got_lang = header(hd, "Content-Language")
        msg = j.get("message") if isinstance(j, dict) else None
        messages[want_lang] = msg or ""
        if st != 401:
            i18n_problems.append(f"{accept}: status={st} want 401")
        if env:
            i18n_problems.append(f"{accept}: envelope={'/'.join(env)}")
        if not got_lang or not got_lang.lower().startswith(want_lang.lower()):
            i18n_problems.append(f"{accept}: Content-Language={got_lang!r} want {want_lang!r}")
        if not isinstance(msg, str) or not msg.strip():
            i18n_problems.append(f"{accept}: empty message")
        sh = security_header_problems(hd)
        if sh:
            i18n_problems.append(f"{accept}: headers={'/'.join(sh)}")
        if not header_spec_hash_ok(hd):
            i18n_problems.append(f"{accept}: missing X-Movieclaw-Spec-Hash")
    # no Accept-Language -> default Chinese
    s = Session(args.base, timeout=args.timeout, accept_language=None)
    st, rw, hd = s.request("GET", "/api/v1/auth/me")
    lang = header(hd, "Content-Language")
    if st != 401 or not (lang or "").lower().startswith("zh"):
        i18n_problems.append(f"no Accept-Language: status={st} Content-Language={lang!r}")
    if messages.get("en") and messages.get("zh-Hans") and messages["en"] == messages["zh-Hans"]:
        i18n_problems.append("en and zh-Hans messages are identical")
    for lang in ("en", "de", "es"):
        if not messages.get(lang, "").strip():
            i18n_problems.append(f"{lang}: empty message")
    rec.check(
        "i18n.error_locale_matrix",
        not i18n_problems,
        "; ".join(i18n_problems[:10]),
        gate="G2",
        evidence={"problems": i18n_problems, "sample_messages": messages},
    )

    # --------------------------------------------------------- login errors
    bad = Session(args.base, timeout=args.timeout)
    st, rw, hd = bad.request("POST", "/api/v1/auth/login", body={"username": creds["admin_user"], "password": "wrong-password"})
    env = error_envelope_problems(rw, st)
    rec.check("auth.login_wrong_password_401", st == 401 and not env, f"status={st} problems={env} body={rw[:200]!r}", gate="G3")
    st, rw, hd = bad.request("POST", "/api/v1/auth/login", body={"username": "no-such-user-m1", "password": "whatever-pass"})
    env = error_envelope_problems(rw, st)
    rec.check("auth.login_unknown_user_401", st == 401 and not env, f"status={st} problems={env} body={rw[:200]!r}", gate="G3")
    st, rw, hd = bad.request("POST", "/api/v1/auth/login", body={"username": creds["admin_user"]})
    env = error_envelope_problems(rw, st)
    rec.check("auth.login_validation_422", st == 422 and not env, f"status={st} problems={env} body={rw[:200]!r}", gate="G3")
    if env or st == 0:
        rec.check("auth.login_errors_headers", False, f"status={st} body={rw[:160]!r}", gate="G2")

    # ------------------------------------------------------------- admin login
    admin_sess = Session(args.base, timeout=args.timeout)
    st, rw, hd = admin_sess.request(
        "POST", "/api/v1/auth/login", body={"username": creds["admin_user"], "password": creds["admin_password"]}
    )
    body = parse_json(rw)
    # raw set-cookie lines are joined by newline in header() helper
    sc = header(hd, "Set-Cookie") or ""
    session_cookie_line = next((line for line in sc.split("\n") if line.startswith("movieclaw_session=")), "")
    login_ok = st == 200 and not success_envelope_problems(body) and bool(session_cookie_line)
    rec.check(
        "auth.login_admin",
        login_ok,
        f"status={st} envelope={success_envelope_problems(body)} cookie_present={bool(session_cookie_line)} body={rw[:200]!r}",
        gate="G3",
    )
    if login_ok:
        attrs = session_cookie_line.lower()
        attr_problems = []
        if "httponly" not in attrs:
            attr_problems.append("HttpOnly missing")
        if "samesite=lax" not in attrs:
            attr_problems.append("SameSite=Lax missing")
        if "path=/" not in attrs:
            attr_problems.append("Path=/ missing")
        if "max-age=" not in attrs and "expires=" not in attrs:
            attr_problems.append("Max-Age/Expires missing")
        rec.check("auth.login_cookie_attributes", not attr_problems, "; ".join(attr_problems) + f" cookie={session_cookie_line[:200]!r}", gate="G3")
        me = parse_json(admin_sess.request("GET", "/api/v1/auth/me")[1])
        data = me.get("data") if isinstance(me, dict) else None
        rec.check(
            "auth.me_admin",
            isinstance(data, dict) and data.get("username") == creds["admin_user"] and data.get("role") == "admin",
            f"data.role={data.get('role') if isinstance(data, dict) else None!r} username={data.get('username') if isinstance(data, dict) else None!r}",
            gate="G3",
        )
        # logout revokes the exact old cookie
        old_token = cookie_header_value(hd, "movieclaw_session")
        st_out, rw_out, hd_out = admin_sess.request("POST", "/api/v1/auth/logout", body={})
        out_env = success_envelope_problems(parse_json(rw_out)) if st_out == 200 else []
        rec.check("auth.logout_status", st_out == 200 and not out_env, f"status={st_out} problems={out_env} body={rw_out[:200]!r}", gate="G3")
        if old_token:
            replay = Session(args.base, timeout=args.timeout)
            st_r, rw_r, _ = replay.request("GET", "/api/v1/auth/me", headers={"Cookie": f"movieclaw_session={old_token}"}, use_cookies=False)
            rec.check("auth.logout_revokes_old_session", st_r == 401, f"replay old cookie -> status={st_r} body={rw_r[:160]!r}", gate="G3")
        # fresh login for remaining tests
        ok, detail = admin_sess.login(creds["admin_user"], creds["admin_password"])
        rec.check("auth.relogin_admin_after_logout", ok, detail, gate="G3")
    else:
        rec.skip("auth.me_admin", "admin login failed", gate="G3")
        rec.skip("auth.logout_status", "admin login failed", gate="G3")

    # discover a visible library for whitelist/capability tests
    libs_status, libs_raw, _ = admin_sess.request("GET", "/api/v1/libraries")
    libs_body = parse_json(libs_raw)
    lib_rows = libs_body.get("data") if isinstance(libs_body, dict) and libs_status == 200 else []
    library_ids = [int(r["id"]) for r in (lib_rows or []) if isinstance(r, dict) and isinstance(r.get("id"), int)]
    if not library_ids:
        rec.check("libraries.available_for_member_tests", False, f"GET /api/v1/libraries status={libs_status} body={libs_raw[:200]!r}", gate="G4")
    else:
        rec.check("libraries.available_for_member_tests", True, f"library_ids={library_ids[:10]}", gate="G4")

    # ------------------------------------------------------------ member CRUD
    created_id: int | None = None
    test_username = f"m1member{int(time.time()) % 100000}"
    test_password = "M1-member-pass-01"
    member_declared = in_scope("api", "POST", "/api/v1/members") and in_scope("api", "DELETE", "/api/v1/members/{member_id}")
    if member_declared:
        try:
            st, rw, hd = admin_sess.request(
                "POST", "/api/v1/members", body={"username": test_username, "password": test_password, "nickname": "M1 Member"}
            )
            body = parse_json(rw)
            data = body.get("data") if isinstance(body, dict) else None
            ok = st == 200 and isinstance(data, dict) and isinstance(data.get("id"), int) and data.get("username") == test_username
            rec.check("member.create", ok, f"status={st} body={rw[:240]!r}", gate="G3")
            if ok:
                created_id = int(data["id"])
                default_problems = []
                if data.get("allow_subscribe") is not True:
                    default_problems.append(f"allow_subscribe={data.get('allow_subscribe')!r}")
                if data.get("allow_search") is not False:
                    default_problems.append(f"allow_search={data.get('allow_search')!r}")
                if data.get("all_libraries") is not True:
                    default_problems.append(f"all_libraries={data.get('all_libraries')!r}")
                if data.get("allow_video_download") is not True:
                    default_problems.append(f"allow_video_download={data.get('allow_video_download')!r}")
                rec.check("member.create_default_capabilities", not default_problems, "; ".join(default_problems), gate="G3")

                st, rw, _ = admin_sess.request("GET", "/api/v1/members")
                rows = parse_json(rw).get("data") if st == 200 and parse_json(rw) else None
                rec.check(
                    "member.list_contains_created",
                    st == 200 and isinstance(rows, list) and any(isinstance(r, dict) and r.get("id") == created_id for r in rows),
                    f"status={st} ids={[r.get('id') for r in rows] if isinstance(rows, list) else rows!r}",
                    gate="G3",
                )
                st, rw, _ = admin_sess.request("GET", f"/api/v1/members/{created_id}")
                data = parse_json(rw).get("data") if st == 200 else None
                rec.check("member.get", st == 200 and isinstance(data, dict) and data.get("id") == created_id, f"status={st} body={rw[:200]!r}", gate="G3")

                # invalid whitelist must fail 400 atomically
                st_bad, rw_bad, _ = admin_sess.request(
                    "PUT", f"/api/v1/members/{created_id}",
                    body={"all_libraries": False, "library_ids": [*library_ids[:1], 999999]},
                )
                rec.check(
                    "member.update_invalid_library_400",
                    st_bad == 400 and not error_envelope_problems(rw_bad, st_bad),
                    f"status={st_bad} body={rw_bad[:200]!r}",
                    gate="G3",
                )
                st_after, rw_after, _ = admin_sess.request("GET", f"/api/v1/members/{created_id}")
                after = parse_json(rw_after).get("data") if st_after == 200 else None
                rec.check(
                    "member.update_invalid_atomic",
                    isinstance(after, dict) and after.get("all_libraries") is True,
                    f"after invalid update all_libraries={after.get('all_libraries') if isinstance(after, dict) else None!r}",
                    gate="G3",
                )

                # valid update: allow_search true, whitelist first library
                st, rw, _ = admin_sess.request(
                    "PUT", f"/api/v1/members/{created_id}",
                    body={"allow_search": True, "all_libraries": False, "library_ids": library_ids[:1], "allow_direct_download": True},
                )
                data = parse_json(rw).get("data") if st == 200 else None
                ok = (
                    st == 200 and isinstance(data, dict)
                    and data.get("allow_search") is True
                    and data.get("all_libraries") is False
                    and data.get("library_ids") == library_ids[:1]
                    and data.get("allow_direct_download") is True
                )
                rec.check("member.update_capabilities_and_whitelist", ok, f"status={st} body={rw[:300]!r}", gate="G3")

                # member login + role/capabilities snapshot
                m_sess = Session(args.base, timeout=args.timeout)
                m_ok, m_detail = m_sess.login(test_username, test_password)
                rec.check("member.login", m_ok, m_detail, gate="G3")
                if m_ok:
                    st, rw, _ = m_sess.request("GET", "/api/v1/auth/me")
                    data = parse_json(rw).get("data") if st == 200 else None
                    caps = data.get("capabilities") if isinstance(data, dict) else None
                    ok = (
                        isinstance(data, dict) and data.get("role") == "member"
                        and data.get("username") == test_username
                        and isinstance(caps, dict) and caps.get("allow_search") is True
                        and caps.get("allow_direct_download") is True
                    )
                    rec.check("member.me_role_and_capabilities", ok, f"role={data.get('role') if isinstance(data, dict) else None!r} caps={caps!r}", gate="G3")

                    # member cannot access admin-only member manage endpoint
                    st, rw, _ = m_sess.request("GET", "/api/v1/members")
                    env = error_envelope_problems(rw, st)
                    rec.check(
                        "member.forbidden_admin_members",
                        st in (401, 403) and not env,
                        f"status={st} problems={env} body={rw[:200]!r}",
                        gate="G3",
                    )

                    # capability toggle: turn allow_search off via admin, member search becomes 403
                    if in_scope("api", "GET", "/api/v1/search/library") and library_ids:
                        qpath = "/api/v1/search/library?q=amber&limit=5"
                        st_on, rw_on, _ = m_sess.request("GET", qpath)
                        rec.check(
                            "member.capability_search_allowed_when_on",
                            st_on == 200,
                            f"status={st_on} body={rw_on[:200]!r}",
                            gate="G3",
                        )
                        admin_sess.request("PUT", f"/api/v1/members/{created_id}", body={"allow_search": False})
                        # v0.54 /search/library only requires login; allow_search gates
                        # site search, not library search (see verify_library.py).
                        st_off, rw_off, _ = m_sess.request("GET", qpath)
                        off_body = parse_json(rw_off) if st_off == 200 else None
                        rec.check(
                            "member.capability_search_library_login_only_matches_reference",
                            st_off == 200 and isinstance(off_body, dict) and off_body.get("success") is True,
                            f"status={st_off} body={rw_off[:200]!r}",
                            gate="G3",
                        )
                        admin_sess.request("PUT", f"/api/v1/members/{created_id}", body={"allow_search": True})
                        # restore for later steps

                    # reset password revokes old password / old session
                    st, rw, _ = admin_sess.request("POST", f"/api/v1/members/{created_id}/reset-password")
                    data = parse_json(rw).get("data") if st == 200 else None
                    new_pw = data.get("password") if isinstance(data, dict) else None
                    rec.check(
                        "member.reset_password",
                        st == 200 and isinstance(new_pw, str) and len(new_pw) >= 8,
                        f"status={st} new_password_present={isinstance(new_pw, str)} body={rw[:200]!r}",
                        gate="G3",
                    )
                    if isinstance(new_pw, str) and len(new_pw) >= 8:
                        old_login = Session(args.base, timeout=args.timeout)
                        st_old, rw_old, _ = old_login.request("POST", "/api/v1/auth/login", body={"username": test_username, "password": test_password})
                        rec.check("member.reset_password_old_fails", st_old == 401, f"old password -> status={st_old}", gate="G3")
                        new_login = Session(args.base, timeout=args.timeout)
                        ok, detail = new_login.login(test_username, new_pw)
                        rec.check("member.reset_password_new_works", ok, detail, gate="G3")
                        test_password = new_pw

                        # sign-out all devices for member
                        st, rw, _ = admin_sess.request("POST", f"/api/v1/members/{created_id}/sign-out")
                        rec.check("member.sign_out_all", st == 200, f"status={st} body={rw[:200]!r}", gate="G3")
                        st_after, _, _ = new_login.request("GET", "/api/v1/auth/me")
                        rec.check("member.sign_out_revokes_session", st_after == 401, f"after sign-out /me status={st_after}", gate="G3")

                        # disable status -> login denied and existing session kicked
                        relogin = Session(args.base, timeout=args.timeout)
                        ok, detail = relogin.login(test_username, test_password)
                        rec.check("member.relogin_before_disable", ok, detail, gate="G3")
                        st, rw, _ = admin_sess.request("PUT", f"/api/v1/members/{created_id}/status", body={"enabled": False})
                        rec.check("member.disable_status", st == 200, f"status={st} body={rw[:200]!r}", gate="G3")
                        st_kick, _, _ = relogin.request("GET", "/api/v1/auth/me")
                        rec.check("member.disable_kicks_active_session", st_kick == 401, f"/me after disable status={st_kick}", gate="G3")
                        denied = Session(args.base, timeout=args.timeout)
                        st_deny, rw_deny, _ = denied.request("POST", "/api/v1/auth/login", body={"username": test_username, "password": test_password})
                        env_deny = error_envelope_problems(rw_deny, st_deny)
                        rec.check("member.disabled_login_401", st_deny == 401 and not env_deny, f"status={st_deny} problems={env_deny}", gate="G3")
                        st, rw, _ = admin_sess.request("PUT", f"/api/v1/members/{created_id}/status", body={"enabled": True})
                        rec.check("member.enable_status", st == 200, f"status={st} body={rw[:200]!r}", gate="G3")
                        enabled = Session(args.base, timeout=args.timeout)
                        ok, detail = enabled.login(test_username, test_password)
                        rec.check("member.login_after_enable", ok, detail, gate="G3")
                else:
                    rec.skip("member.me_role_and_capabilities", "member login failed", gate="G3")
        finally:
            if created_id is not None:
                st, rw, _ = admin_sess.request("DELETE", f"/api/v1/members/{created_id}")
                rec.check("member.delete", st == 200, f"status={st} body={rw[:200]!r}", gate="G3")
                gone = Session(args.base, timeout=args.timeout)
                st_g, rw_g, _ = gone.request("POST", "/api/v1/auth/login", body={"username": test_username, "password": test_password})
                rec.check("member.deleted_login_401", st_g == 401, f"login after delete status={st_g}", gate="G3")
                st_l, rw_l, _ = admin_sess.request("GET", "/api/v1/members")
                rows = parse_json(rw_l).get("data") if st_l == 200 else None
                rec.check(
                    "member.deleted_absent_from_list",
                    st_l == 200 and isinstance(rows, list) and all(r.get("id") != created_id for r in rows if isinstance(r, dict)),
                    f"status={st_l}",
                    gate="G3",
                )
    else:
        rec.skip("member.crud", "member CRUD endpoints not declared", gate="G3")

    # ------------------------------------------------------ scoped auth matrix
    matrix = auth_matrix(repo)
    dummies = dict(matrix.get("path_dummies") or {})
    if library_ids:
        dummies["{library_id}"] = str(library_ids[0])
    if created_id:
        dummies["{member_id}"] = str(created_id)
    public_keys = {
        (str(r["method"]).upper(), str(r["path"])) for r in matrix.get("public_allowlist") or []
    }
    member_keys = {
        (str(r["method"]).upper(), str(r["path"])) for r in matrix.get("member_allowlist") or []
    }
    if manifest and manifest.get("declared"):
        scoped_api = [
            (str(e["method"]).upper(), str(e["path"]))
            for e in manifest["declared"]
            if str(e.get("kind", "api")).lower() == "api"
        ]
    else:
        scoped_api = sorted(template_keys(template, "required") - {
            (k, m, p) for (k, m, p) in template_keys(template, "required") if k != "api"
        })
        scoped_api = [(m, p) for (k, m, p) in template_keys(template, "required") if k == "api"]

    # anonymous suite for scoped endpoints (non-public must be 401)
    anon_failures = []
    anon_checked = 0
    for method, path in sorted(set(scoped_api)):
        if (method, path) in public_keys:
            continue
        if path.startswith("/api/v1/playback/files/") and path.endswith("/stream") or path.endswith("/stream/{filename}"):
            # token-in-query public route; auth is inside handler
            continue
        url = fill_api_path(path, dummies)
        if "{" in url:
            anon_failures.append(f"{method} {path}: unresolved placeholder {url}")
            continue
        body = {} if method in ("POST", "PUT", "PATCH", "DELETE") else None
        s = Session(args.base, timeout=args.timeout)
        st, rw, hd = s.request(method, url, body=body)
        anon_checked += 1
        env = error_envelope_problems(rw, st)
        if st != 401 or env:
            anon_failures.append(f"{method} {path} -> status={st} env={env} body={rw[:120]!r}")
        else:
            sp = security_header_problems(hd)
            if sp:
                anon_failures.append(f"{method} {path}: headers {'/'.join(sp)}")
            if not header_spec_hash_ok(hd):
                anon_failures.append(f"{method} {path}: missing spec hash header")
    rec.check(
        "auth.matrix_anonymous_scoped",
        anon_checked > 0 and not anon_failures,
        f"checked={anon_checked} failures={anon_failures[:20]}",
        gate="G3",
        evidence={"checked": anon_checked, "failures": anon_failures},
    )

    # member suite for scoped endpoints
    member_failures = []
    member_checked = 0
    sess = Session(args.base, timeout=args.timeout)
    ok, detail = sess.login(creds["member_user"], creds["member_password"])
    rec.check("auth.member_seed_login", ok, detail, gate="G3")
    if ok:
        relogin_routes = {
            ("POST", "/api/v1/auth/logout"),
            ("DELETE", "/api/v1/auth/devices/current"),
            ("DELETE", "/api/v1/auth/accounts/{username}"),
            ("POST", "/api/v1/auth/accounts/switch"),
        }
        for method, path in sorted(set(scoped_api)):
            if (method, path) in relogin_routes:
                # ensure a fresh session and skip destructive side effects after checking authz
                pass
            url = fill_api_path(path, dummies)
            if "{" in url:
                member_failures.append(f"{method} {path}: unresolved placeholder {url}")
                continue
            body = {} if method in ("POST", "PUT", "PATCH", "DELETE") else None
            st, rw, hd = sess.request(method, url, body=body)
            member_checked += 1
            allowed = (method, path) in member_keys or (method, path) in public_keys
            if allowed:
                if st in (401, 403):
                    member_failures.append(f"{method} {path} (allowed) -> status={st} body={rw[:160]!r}")
                    # session may have been revoked by a previous logout-like route
                    sess.login(creds["member_user"], creds["member_password"])
            else:
                env = error_envelope_problems(rw, st)
                if st not in (401, 403) or env:
                    member_failures.append(f"{method} {path} (not allowed) -> status={st} env={env} body={rw[:160]!r}")
            if (method, path) in relogin_routes and st == 200:
                sess.login(creds["member_user"], creds["member_password"])
        rec.check(
            "auth.matrix_member_scoped",
            member_checked > 0 and not member_failures,
            f"checked={member_checked} failures={member_failures[:25]}",
            gate="G3",
            evidence={"checked": member_checked, "failures": member_failures},
        )
    else:
        rec.skip("auth.matrix_member_scoped", "seed member login failed", gate="G3")

    # ------------------------------------------------- removed routes must 404
    removed = load_json(repo / "server/acceptance/matrices/removed_features.json")
    strict = list((removed.get("api") or {}).get("routes") or [])
    strict += list((removed.get("plugins") or {}).get("strict_removed_routes") or [])
    removed_failures = []
    removed_checked = 0
    for route in strict:
        path = fill_api_path(str(route["path"]), dummies)
        for method in ("GET", "POST", "PUT", "DELETE"):
            st, rw, hd = admin_sess.request(method, path, body={} if method != "GET" else None)
            removed_checked += 1
            j = parse_json(rw)
            detail = j.get("detail") if isinstance(j, dict) else None
            if st != 404:
                removed_failures.append(f"{method} {path} -> status={st} body={rw[:120]!r}")
            elif detail != "Not Found":
                removed_failures.append(f"{method} {path} -> 404 body detail={detail!r} (want unified 'Not Found')")
            elif not header_spec_hash_ok(hd):
                removed_failures.append(f"{method} {path} -> missing X-Movieclaw-Spec-Hash")
            else:
                sp = security_header_problems(hd)
                if sp:
                    removed_failures.append(f"{method} {path}: headers {'/'.join(sp)}")
    rec.check(
        "auth.removed_routes_unified_404",
        removed_checked > 0 and not removed_failures,
        f"checked={removed_checked} failures={removed_failures[:20]}",
        gate="G1",
        evidence={"checked": removed_checked, "failures": removed_failures},
    )

    # ------------------------------------- out-of-M1 goals / undeclared sample
    # Jellyfin out-of-scope routes live behind the Jellyfin device-token guard;
    # authenticate with a real device token before asserting unregistered 404
    # (anonymous access to a protected namespace legitimately yields 401).
    jf_token = None
    jf_probe = Session(args.base, timeout=args.timeout)
    jst, jrw, _ = jf_probe.request(
        "POST",
        "/Users/AuthenticateByName",
        body={"Username": creds["admin_user"], "Pw": creds["admin_password"]},
        headers={
            "X-Emby-Authorization": 'MediaBrowser Client="M1 Acceptance", Device="Mac", DeviceId="0123456789abcdef0123456789abcdef", Version="10.10.7"',
        },
    )
    jbody = parse_json(jrw)
    if jst == 200 and isinstance(jbody, dict):
        jf_token = jbody.get("AccessToken")
    out_goal_failures = []
    if not jf_token:
        out_goal_failures.append(f"jellyfin authentication failed for out-of-scope probes: status={jst}")
    out_checked = 0
    for entry in template.get("out_of_m1_goals") or []:
        kind = str(entry.get("kind", "api")).lower()
        method = str(entry["method"]).upper()
        path = str(entry["path"])
        if manifest and declared_keys(manifest) & {(kind, method, path)}:
            continue  # verify_scope already flags out-of-M1 goal declaration
        url = fill_api_path(path, dummies) if kind == "api" else path
        if "{" in url:
            for ph in ("{item_id}", "{series_id}", "{session_id}", "{name}", "{container}"):
                url = url.replace(ph, "1" if ph != "{name}" else "seg.m4s")
        if kind == "jellyfin":
            for prefix in ("", "/emby"):
                st, rw, _ = admin_sess.request(
                    method,
                    prefix + url,
                    body={} if method == "POST" else None,
                    headers={"X-Emby-Token": jf_token or ""},
                    use_cookies=False,
                )
                out_checked += 1
                if st != 404:
                    out_goal_failures.append(f"jellyfin{prefix} {method} {path} -> status={st} body={rw[:120]!r}")
        else:
            st, rw, _ = admin_sess.request(method, url, body={} if method == "POST" else None)
            out_checked += 1
            if st != 404:
                out_goal_failures.append(f"{method} {path} -> status={st} body={rw[:120]!r}")
    # sample frozen-spec routes that are neither declared nor required/optional
    template_all = template_keys(template, "required") | template_keys(template, "declared_optional")
    declared_all = declared_keys(manifest) if manifest else set()
    in_scope_all = template_all | declared_all
    in_scope_paths = {p for (_k, _m, p) in in_scope_all}
    sample_candidates = [
        ("GET", "/api/v1/app/config"),
        ("GET", "/api/v1/app/storage"),
        ("GET", "/api/v1/collections"),
        ("GET", "/api/v1/jobs"),
        ("GET", "/api/v1/playback/hardware"),
    ]
    for method, path in sample_candidates:
        if ("api", method, path) in in_scope_all or path in in_scope_paths:
            continue
        st, rw, _ = admin_sess.request(method, path, body={} if method == "POST" else None)
        out_checked += 1
        if st != 404:
            out_goal_failures.append(f"undeclared sample {method} {path} -> status={st} body={rw[:120]!r}")
    rec.check(
        "scope.unimplemented_routes_404",
        out_checked > 0 and not out_goal_failures,
        f"checked={out_checked} failures={out_goal_failures[:20]}",
        gate="G1",
        evidence={"checked": out_checked, "failures": out_goal_failures},
    )

    # placeholder-free check on an arbitrary nonexistent path
    st, rw, hd = admin_sess.request("GET", "/api/v1/m1-acceptance-does-not-exist")
    j = parse_json(rw)
    rec.check(
        "scope.unknown_route_unified_404",
        st == 404 and isinstance(j, dict) and j.get("detail") == "Not Found" and header_spec_hash_ok(hd),
        f"status={st} body={rw[:160]!r}",
        gate="G2",
    )

    return rec.finish(
        json_out=args.json_out,
        extra={
            "profile": args.profile,
            "declared_manifest": str(args.declared) if args.declared else None,
        },
    )


if __name__ == "__main__":
    raise SystemExit(main())
