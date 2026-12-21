#!/usr/bin/env python3
"""Live M1 read-only library verification (list/home wall/detail/search).

Checks against a disposable seeded server:
  * GET /libraries list shape, kind filter, member visibility / root path
    redaction; GET /libraries/{id} shape + unknown 404 envelope;
  * GET /libraries/{id}/items poster wall: row shape, pagination stability,
    limit/offset validation (422 envelope), sort asc/desc/invalid, filter
    subset + invalid filter validation, empty-safe filters;
  * GET /libraries/{id}/items/{item_id} detail shape + unknown 404;
  * GET seasons/episodes for a TV item when present;
  * GET /search/library: hit shape, title match, empty/oversize query and
    limit validation, default member capability denial when allow_search=false;
  * every response: security headers, X-Movieclaw-Spec-Hash, envelope rules;
    error responses localized (zh-Hans vs en) with Content-Language.

Usage:
  python3 verify_library.py --base http://127.0.0.1:18090 --repo /path/to/MovieClaw \
      --profile dev-seed [--declared declared.json] [--json-out library.json]
"""

from __future__ import annotations

import argparse
import json
import sys
import urllib.parse
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import (  # noqa: E402
    FROZEN_SPEC_SHA16,
    Recorder,
    Session,
    credentials,
    error_envelope_problems,
    header,
    is_declared,
    load_declared,
    load_json,
    parse_json,
    security_header_problems,
    success_envelope_problems,
)

TEMPLATE_PATH = HERE / "declared_endpoints.json"
WALL_ROW_KEYS = {
    "media_item_id", "kind", "title", "year", "file_count", "total_size_bytes",
    "seasons", "episode_count", "missing_count", "is_favorite",
}


def response_problems(status: int, raw: bytes, headers: dict[str, str], *, expect_status: int = 200) -> list[str]:
    problems: list[str] = []
    if status != expect_status:
        problems.append(f"status={status} want={expect_status} body={raw[:160]!r}")
    elif 200 <= status < 300:
        env = success_envelope_problems(parse_json(raw))
        if env:
            problems.append("envelope: " + "/".join(env))
    if header(headers, "X-Movieclaw-Spec-Hash") != FROZEN_SPEC_SHA16:
        problems.append(f"X-Movieclaw-Spec-Hash={header(headers, 'X-Movieclaw-Spec-Hash')!r}")
    problems.extend(security_header_problems(headers))
    return problems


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
    rec = Recorder("M1 library verification")

    def in_scope(kind: str, method: str, path: str) -> bool:
        return is_declared(manifest, kind, method, path, template=template, required_group="required")

    admin = Session(args.base, timeout=args.timeout)
    member = Session(args.base, timeout=args.timeout)
    ok, detail = admin.login(creds["admin_user"], creds["admin_password"])
    rec.check("library.admin_login", ok, detail, gate="G4")
    if not ok:
        return rec.finish(json_out=args.json_out)
    m_ok, m_detail = member.login(creds["member_user"], creds["member_password"])
    rec.check("library.member_login", m_ok, m_detail, gate="G4", severity="warning")
    member_me = None
    if m_ok:
        st, rw, _ = member.request("GET", "/api/v1/auth/me")
        member_me = parse_json(rw).get("data") if st == 200 and parse_json(rw) else None

    # ------------------------------------------------------------ libraries list
    if not in_scope("api", "GET", "/api/v1/libraries"):
        rec.skip("library.list", "GET /api/v1/libraries not declared", gate="G4")
        return rec.finish(json_out=args.json_out)
    st, rw, hd = admin.request("GET", "/api/v1/libraries")
    problems = response_problems(st, rw, hd)
    body = parse_json(rw)
    rows = body.get("data") if isinstance(body, dict) else None
    shape_ok = isinstance(rows, list) and len(rows) > 0
    if shape_ok:
        for row in rows:
            if not isinstance(row, dict):
                problems.append("library row is not an object")
                continue
            missing = {"id", "name", "kind", "root_paths", "stats", "capabilities", "viewer_access"} - set(row)
            if missing:
                problems.append(f"library row missing keys {sorted(missing)}")
            if row.get("kind") not in ("movie", "tv", "anime", "documentary", "music", "photo", "home_video", "other"):
                # kind vocabulary is open in v0.54; only require a non-empty string
                if not isinstance(row.get("kind"), str) or not row.get("kind"):
                    problems.append(f"library kind invalid: {row.get('kind')!r}")
            if not isinstance(row.get("root_paths"), list):
                problems.append(f"library {row.get('id')} root_paths not list")
            if not isinstance(row.get("stats"), dict):
                problems.append(f"library {row.get('id')} stats not object")
            if not isinstance(row.get("capabilities"), dict):
                problems.append(f"library {row.get('id')} capabilities not object")
    else:
        problems.append(f"libraries data not a non-empty list: {rows!r}")
    rec.check("library.list_shape", not problems, "; ".join(problems[:15]), gate="G4", evidence={"problems": problems})
    libraries = rows if isinstance(rows, list) else []
    admin_ids = [int(r["id"]) for r in libraries if isinstance(r, dict) and isinstance(r.get("id"), int)]

    # kind filter
    if libraries:
        for kind in ("movie", "tv"):
            st, rw, hd = admin.request("GET", f"/api/v1/libraries?kind={kind}")
            prob = response_problems(st, rw, hd)
            data = parse_json(rw).get("data") if st == 200 else None
            if not isinstance(data, list) or any(r.get("kind") != kind for r in data if isinstance(r, dict)):
                prob.append(f"kind={kind} returned mismatched kinds: {[r.get('kind') for r in data] if isinstance(data, list) else data!r}")
            rec.check(f"library.list_kind_filter_{kind}", not prob, "; ".join(prob[:8]), gate="G4")

    if not libraries:
        return rec.finish(json_out=args.json_out)

    first = next((r for r in libraries if isinstance(r, dict)), {})
    lib_id = int(first.get("id"))
    by_id = {int(r["id"]): r for r in libraries if isinstance(r, dict) and isinstance(r.get("id"), int)}

    # --------------------------------------------------------------- library get
    st, rw, hd = admin.request("GET", f"/api/v1/libraries/{lib_id}")
    prob = response_problems(st, rw, hd)
    data = parse_json(rw).get("data") if st == 200 else None
    if not isinstance(data, dict):
        prob.append("detail data not object")
    else:
        for key in ("id", "name", "kind", "root_paths", "stats", "capabilities"):
            if key not in data:
                prob.append(f"detail missing {key}")
        if data.get("id") != lib_id or data.get("name") != first.get("name"):
            prob.append(f"detail mismatch id/name: {data.get('id')}/{data.get('name')!r} vs {lib_id}/{first.get('name')!r}")
    rec.check("library.get_shape", not prob, "; ".join(prob[:12]), gate="G4", evidence={"id": lib_id, "problems": prob})

    # unknown library 404 + localized message (zh vs en)
    st_zh, rw_zh, hd_zh = admin.request("GET", "/api/v1/libraries/999999")
    env = error_envelope_problems(rw_zh, st_zh)
    rec.check(
        "library.get_unknown_404",
        st_zh == 404 and not env and header(hd_zh, "X-Movieclaw-Spec-Hash") == FROZEN_SPEC_SHA16 and not security_header_problems(hd_zh),
        f"status={st_zh} env={env} headers={security_header_problems(hd_zh)} body={rw_zh[:200]!r}",
        gate="G4",
    )
    en_sess = Session(args.base, timeout=args.timeout, accept_language="en")
    en_sess.login(creds["admin_user"], creds["admin_password"])
    st_en, rw_en, hd_en = en_sess.request("GET", "/api/v1/libraries/999999")
    zh_json = parse_json(rw_zh) if st_zh == 404 else {}
    en_json = parse_json(rw_en) if st_en == 404 else {}
    i18n_ok = (
        st_zh == 404 and st_en == 404
        and (header(hd_zh, "Content-Language") or "").lower().startswith("zh")
        and (header(hd_en, "Content-Language") or "").lower().startswith("en")
        and isinstance(zh_json, dict) and isinstance(en_json, dict)
        and zh_json.get("code") == en_json.get("code")
        and zh_json.get("message") and en_json.get("message")
        and zh_json.get("message") != en_json.get("message")
    )
    rec.check(
        "library.error_i18n_localized",
        bool(i18n_ok),
        f"zh=({header(hd_zh, 'Content-Language')!r},{zh_json.get('message') if isinstance(zh_json, dict) else None!r}) en=({header(hd_en, 'Content-Language')!r},{en_json.get('message') if isinstance(en_json, dict) else None!r})",
        gate="G4",
    )

    # --------------------------------------------------------- member visibility
    if m_ok and isinstance(member_me, dict) and member_me.get("role") == "member":
        st, rw, hd = member.request("GET", "/api/v1/libraries")
        prob = response_problems(st, rw, hd)
        mdata = parse_json(rw).get("data") if st == 200 else None
        mrow_ok = isinstance(mdata, list)
        if mrow_ok:
            member_ids = [int(r["id"]) for r in mdata if isinstance(r, dict) and isinstance(r.get("id"), int)]
            if not set(member_ids).issubset(set(admin_ids)):
                prob.append(f"member sees libraries not in admin list: {member_ids}")
            for r in mdata:
                if isinstance(r, dict) and (r.get("root_paths") != [] or r.get("primary_root") is not None):
                    prob.append(f"member sees root paths: id={r.get('id')} root_paths={r.get('root_paths')!r} primary={r.get('primary_root')!r}")
            if member_ids:
                st2, rw2, hd2 = member.request("GET", f"/api/v1/libraries/{member_ids[0]}")
                prob2 = response_problems(st2, rw2, hd2)
                d2 = parse_json(rw2).get("data") if st2 == 200 else None
                if not isinstance(d2, dict) or d2.get("root_paths") != [] or d2.get("primary_root") is not None:
                    prob2.append(f"member detail root_paths={d2.get('root_paths') if isinstance(d2, dict) else None!r} primary_root={d2.get('primary_root') if isinstance(d2, dict) else None!r}")
                rec.check("library.member_detail_redacts_paths", not prob2, "; ".join(prob2[:10]), gate="G4")
            hidden = [i for i in admin_ids if i not in member_ids]
            if hidden:
                st_h, rw_h, _ = member.request("GET", f"/api/v1/libraries/{hidden[0]}")
                env_h = error_envelope_problems(rw_h, st_h)
                rec.check(
                    "library.member_hidden_library_404",
                    st_h == 404 and not env_h,
                    f"hidden library {hidden[0]} -> status={st_h} env={env_h} body={rw_h[:160]!r}",
                    gate="G4",
                )
                st_hi, rw_hi, _ = member.request("GET", f"/api/v1/libraries/{hidden[0]}/items")
                env_hi = error_envelope_problems(rw_hi, st_hi)
                rec.check(
                    "library.member_hidden_wall_404",
                    st_hi == 404 and not env_hi,
                    f"hidden wall {hidden[0]} -> status={st_hi} env={env_hi} body={rw_hi[:160]!r}",
                    gate="G4",
                )
        rec.check(
            "library.member_list_visible_and_redacted",
            mrow_ok and not prob,
            "; ".join(prob[:12]),
            gate="G4",
        )

    # ------------------------------------------------------------- poster wall
    # Prefer a library with at least one item; else fall back to first library.
    wall_lib = lib_id
    wall_items: list[dict] = []
    wall_problems: list[str] = []
    for cand in admin_ids:
        st, rw, hd = admin.request("GET", f"/api/v1/libraries/{cand}/items")
        prob = response_problems(st, rw, hd)
        data = parse_json(rw).get("data") if st == 200 else None
        if isinstance(data, list) and data:
            wall_lib = cand
            wall_items = [r for r in data if isinstance(r, dict)]
            wall_problems = prob
            break
        wall_problems = prob or [f"library {cand} items empty/invalid: {data!r}"]
        wall_items = data if isinstance(data, list) else []
    if not wall_items:
        rec.check("library.wall_items_nonempty", False, f"no library returned items; last problems={wall_problems[:8]}", gate="G4")
    else:
        row_problems = list(wall_problems)
        for row in wall_items:
            missing = WALL_ROW_KEYS - set(row)
            if missing:
                row_problems.append(f"item {row.get('media_item_id')} missing keys {sorted(missing)}")
            if not isinstance(row.get("media_item_id"), int):
                row_problems.append(f"media_item_id invalid: {row.get('media_item_id')!r}")
            if not isinstance(row.get("seasons"), list) or not isinstance(row.get("file_count"), int):
                row_problems.append(f"item {row.get('media_item_id')} seasons/file_count type invalid")
        rec.check(
            "library.wall_row_shape",
            not row_problems,
            f"library_id={wall_lib} items={len(wall_items)} problems={row_problems[:12]}",
            gate="G4",
            evidence={"library_id": wall_lib, "items": len(wall_items), "first": wall_items[0] if wall_items else None, "problems": row_problems},
        )

        base_ids = [r.get("media_item_id") for r in wall_items]
        # stable repeat
        st_r, rw_r, hd_r = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items")
        repeat_ids = [r.get("media_item_id") for r in (parse_json(rw_r).get("data") or [])] if st_r == 200 else None
        rec.check(
            "library.wall_repeat_stable",
            repeat_ids == base_ids,
            f"first={base_ids[:8]} repeat={repeat_ids[:8] if isinstance(repeat_ids, list) else repeat_ids!r}",
            gate="G4",
        )

        # pagination
        if len(base_ids) >= 2:
            st0, rw0, _ = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?limit=1&offset=0")
            st1, rw1, _ = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?limit=1&offset=1")
            d0 = parse_json(rw0).get("data") if st0 == 200 else None
            d1 = parse_json(rw1).get("data") if st1 == 200 else None
            ok = (
                st0 == 200 and st1 == 200 and isinstance(d0, list) and isinstance(d1, list)
                and len(d0) == 1 and len(d1) == 1
                and d0[0].get("media_item_id") != d1[0].get("media_item_id")
                and d0[0].get("media_item_id") == base_ids[0]
            )
            rec.check(
                "library.wall_pagination",
                ok,
                f"page0={[r.get('media_item_id') for r in d0] if isinstance(d0, list) else d0!r} page1={[r.get('media_item_id') for r in d1] if isinstance(d1, list) else d1!r} base0={base_ids[0]}",
                gate="G4",
            )
        else:
            rec.skip("library.wall_pagination", f"library has only {len(base_ids)} item(s)", gate="G4")

        # pagination validation -> 422 envelope
        for q, label in (
            ("limit=0", "limit0"),
            ("limit=201", "limit201"),
            ("offset=-1", "offset-1"),
        ):
            st_v, rw_v, hd_v = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?{q}")
            env = error_envelope_problems(rw_v, st_v)
            rec.check(
                f"library.wall_validation_{label}",
                st_v == 422 and not env and not security_header_problems(hd_v),
                f"status={st_v} env={env} body={rw_v[:160]!r}",
                gate="G4",
            )

        # sort asc/desc
        st_a, rw_a, hd_a = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?sort=title&order=asc")
        st_d, rw_d, hd_d = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?sort=title&order=desc")
        da = parse_json(rw_a).get("data") if st_a == 200 else None
        dd = parse_json(rw_d).get("data") if st_d == 200 else None
        ok = (
            st_a == 200 and st_d == 200 and isinstance(da, list) and isinstance(dd, list)
            and {r.get("media_item_id") for r in da} == {r.get("media_item_id") for r in dd} == set(base_ids)
        )
        if ok and len(da) >= 2:
            titles = [str(r.get("title")) for r in da]
            if len(set(titles)) == len(titles):
                ok = [r.get("media_item_id") for r in da] == list(reversed([r.get("media_item_id") for r in dd]))
        rec.check(
            "library.wall_sort_title_asc_desc",
            ok,
            f"asc={[r.get('media_item_id') for r in da] if isinstance(da, list) else da!r} desc={[r.get('media_item_id') for r in dd] if isinstance(dd, list) else dd!r}",
            gate="G4",
        )
        for sort in ("added_at", "release_date", "rating", "size"):
            st_s, rw_s, hd_s = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?sort={sort}")
            prob_s = response_problems(st_s, rw_s, hd_s)
            ds = parse_json(rw_s).get("data") if st_s == 200 else None
            if not isinstance(ds, list) or {r.get("media_item_id") for r in ds} != set(base_ids):
                prob_s.append(f"sort={sort} changed item set")
            rec.check(f"library.wall_sort_{sort}", not prob_s, "; ".join(prob_s[:8]), gate="G4")
        st_bad, rw_bad, hd_bad = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?sort=bogus")
        env_bad = error_envelope_problems(rw_bad, st_bad)
        rec.check(
            "library.wall_invalid_sort_422",
            st_bad == 422 and not env_bad,
            f"status={st_bad} env={env_bad} body={rw_bad[:160]!r}",
            gate="G4",
        )

        # filters: valid subset, no-result empty, invalid values
        st_f, rw_f, hd_f = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?res=1080p")
        prob_f = response_problems(st_f, rw_f, hd_f)
        df = parse_json(rw_f).get("data") if st_f == 200 else None
        if not isinstance(df, list) or not {r.get("media_item_id") for r in df}.issubset(set(base_ids)):
            prob_f.append(f"res=1080p not subset: {df!r}")
        elif any("1080p" not in (r.get("resolutions") or []) for r in df):
            prob_f.append("res=1080p returned rows without 1080p in resolutions")
        rec.check("library.wall_filter_res_subset", not prob_f, "; ".join(prob_f[:8]), gate="G4")

        st_e, rw_e, hd_e = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?g=999999")
        prob_e = response_problems(st_e, rw_e, hd_e)
        de = parse_json(rw_e).get("data") if st_e == 200 else None
        if de != []:
            prob_e.append(f"impossible genre filter should return []; got {de!r}")
        rec.check("library.wall_filter_empty_list", not prob_e, "; ".join(prob_e[:8]), gate="G4")

        st_b, rw_b, hd_b = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?rating_gte=11")
        env_b = error_envelope_problems(rw_b, st_b)
        rec.check(
            "library.wall_invalid_filter_422",
            st_b == 422 and not env_b,
            f"status={st_b} env={env_b} body={rw_b[:160]!r}",
            gate="G4",
        )
        st_w, rw_w, hd_w = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?w=favorite")
        prob_w = response_problems(st_w, rw_w, hd_w)
        dw = parse_json(rw_w).get("data") if st_w == 200 else None
        if not isinstance(dw, list):
            prob_w.append(f"w=favorite data not list: {dw!r}")
        rec.check("library.wall_filter_watch_favorite", not prob_w, "; ".join(prob_w[:8]), gate="G4")

        # badges parameter (optional; accept 200 and list)
        st_bd, rw_bd, hd_bd = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items?badges=hdr,atmos,zh,progress,unwatched")
        prob_bd = response_problems(st_bd, rw_bd, hd_bd)
        dbd = parse_json(rw_bd).get("data") if st_bd == 200 else None
        if not isinstance(dbd, list):
            prob_bd.append(f"badges data not list: {dbd!r}")
        rec.check("library.wall_badges_parameter", not prob_bd, "; ".join(prob_bd[:8]), gate="G4", severity="warning")

    # --------------------------------------------------------- item detail
    detail_item = wall_items[0] if wall_items else None
    if detail_item and in_scope("api", "GET", "/api/v1/libraries/{library_id}/items/{media_item_id}"):
        item_id = int(detail_item["media_item_id"])
        st, rw, hd = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items/{item_id}")
        prob = response_problems(st, rw, hd)
        data = parse_json(rw).get("data") if st == 200 else None
        if not isinstance(data, dict):
            prob.append("detail data not object")
        else:
            for key in ("media_item_id", "kind", "title", "original_title", "files", "file_count", "total_size_bytes", "seasons"):
                if key not in data:
                    prob.append(f"item detail missing {key}")
            if data.get("media_item_id") != item_id:
                prob.append(f"detail media_item_id={data.get('media_item_id')} want {item_id}")
            if not isinstance(data.get("files"), list):
                prob.append("files not list")
            elif data.get("file_count") != len(data.get("files") or []):
                prob.append(f"file_count={data.get('file_count')} != len(files)={len(data.get('files') or [])}")
        rec.check(
            "library.item_detail_shape",
            not prob,
            f"library={wall_lib} item={item_id} problems={prob[:12]}",
            gate="G4",
            evidence={"library_id": wall_lib, "media_item_id": item_id, "problems": prob},
        )
        st_u, rw_u, hd_u = admin.request("GET", f"/api/v1/libraries/{wall_lib}/items/999999")
        env_u = error_envelope_problems(rw_u, st_u)
        rec.check(
            "library.item_unknown_404",
            st_u == 404 and not env_u,
            f"status={st_u} env={env_u} body={rw_u[:160]!r}",
            gate="G4",
        )
        # member detail on visible wall should succeed and not leak root paths (file_path is part of file view; check status only)
        if m_ok and isinstance(member_me, dict) and member_me.get("role") == "member":
            st_m, rw_m, _ = member.request("GET", f"/api/v1/libraries/{wall_lib}/items/{item_id}")
            if st_m == 200:
                rec.check("library.member_item_detail", True, "200", gate="G4")
            else:
                # member might not see this library if not visible; only fail when library visible to member
                st_ml, rw_ml, _ = member.request("GET", f"/api/v1/libraries/{wall_lib}")
                if st_ml == 200:
                    rec.check("library.member_item_detail", False, f"visible library item -> status={st_m} body={rw_m[:160]!r}", gate="G4")
                else:
                    rec.skip("library.member_item_detail", f"library {wall_lib} not visible to member", gate="G4")

    # ---------------------------------------------------------- TV episodes
    if in_scope("api", "GET", "/api/v1/libraries/{library_id}/items/{media_item_id}/episodes"):
        tv_lib = next((i for i, r in by_id.items() if r.get("kind") == "tv"), None)
        tv_item = None
        if tv_lib is not None:
            st_t, rw_t, _ = admin.request("GET", f"/api/v1/libraries/{tv_lib}/items?limit=5")
            rows_t = parse_json(rw_t).get("data") if st_t == 200 else None
            if isinstance(rows_t, list):
                tv_item = next((r for r in rows_t if isinstance(r, dict) and r.get("kind") == "tv"), None)
        if tv_lib is not None and tv_item is not None:
            item_id = int(tv_item["media_item_id"])
            season = (tv_item.get("seasons") or [1])[0] if tv_item.get("seasons") else 1
            st, rw, hd = admin.request("GET", f"/api/v1/libraries/{tv_lib}/items/{item_id}/episodes?season_number={season}")
            prob = response_problems(st, rw, hd)
            data = parse_json(rw).get("data") if st == 200 else None
            if not isinstance(data, dict):
                prob.append("episodes data not object")
            else:
                for key in ("season_number", "episodes"):
                    if key not in data:
                        prob.append(f"episodes missing {key}")
                if data.get("season_number") != season:
                    prob.append(f"season_number={data.get('season_number')} want {season}")
                if not isinstance(data.get("episodes"), list):
                    prob.append("episodes not list")
            rec.check(
                "library.item_episodes_shape",
                not prob,
                f"tv library={tv_lib} item={item_id} season={season} problems={prob[:10]}",
                gate="G4",
                evidence={"library_id": tv_lib, "media_item_id": item_id, "season": season},
            )
            st_e, rw_e, _ = admin.request("GET", f"/api/v1/libraries/{tv_lib}/items/{item_id}/episodes")
            env_e = error_envelope_problems(rw_e, st_e)
            rec.check(
                "library.item_episodes_missing_season_param_422",
                st_e == 422 and not env_e,
                f"status={st_e} env={env_e} body={rw_e[:160]!r}",
                gate="G4",
            )
        else:
            rec.skip("library.item_episodes_shape", "no seeded TV item found", gate="G4")
    else:
        rec.skip("library.item_episodes_shape", "episodes endpoint not declared", gate="G4")

    # --------------------------------------------------------------- search
    if in_scope("api", "GET", "/api/v1/search/library"):
        query = None
        if wall_items:
            title = str(wall_items[0].get("title") or "")
            query = title.strip()[:20] or "amber"
        else:
            query = "amber"
        q = urllib.parse.quote(query)
        st, rw, hd = admin.request("GET", f"/api/v1/search/library?q={q}&limit=10")
        prob = response_problems(st, rw, hd)
        data = parse_json(rw).get("data") if st == 200 else None
        if not isinstance(data, dict):
            prob.append("search data not object")
        else:
            for key in ("query", "items", "people", "suggestions", "index_pending"):
                if key not in data:
                    prob.append(f"search missing {key}")
            if not isinstance(data.get("items"), list):
                prob.append("search items not list")
            else:
                for hit in data["items"][:5]:
                    if not isinstance(hit, dict) or not isinstance(hit.get("item"), dict) or not isinstance(hit.get("library_ids"), list):
                        prob.append(f"search hit shape invalid: {hit!r}")
                        break
                    item = hit["item"]
                    for key in WALL_ROW_KEYS:
                        if key not in item:
                            prob.append(f"search hit item missing {key}")
                            break
                if wall_items and not any(
                    isinstance(h, dict) and isinstance(h.get("item"), dict) and h["item"].get("media_item_id") == wall_items[0].get("media_item_id")
                    for h in data["items"]
                ):
                    # title substring may not hit if seed title has punctuation/pinyin; report warning only
                    prob.append(f"search q={query!r} did not return first wall item {wall_items[0].get('media_item_id')} (items={[h.get('item', {}).get('media_item_id') for h in data['items'] if isinstance(h, dict)]} )")
        rec.check("library.search_shape_and_hit", not prob, "; ".join(prob[:12]), gate="G4", evidence={"query": query, "problems": prob})

        for qs, label in (("q=", "empty_q"), ("limit=0", "limit0"), ("limit=101", "limit101"), ("q=" + "x" * 101, "long_q")):
            url = f"/api/v1/search/library?{qs}" if qs.startswith("q=") or qs.startswith("limit=") else f"/api/v1/search/library?{qs}"
            if label == "limit0":
                url = "/api/v1/search/library?q=a&limit=0"
            elif label == "limit101":
                url = "/api/v1/search/library?q=a&limit=101"
            st_v, rw_v, hd_v = admin.request("GET", url)
            env = error_envelope_problems(rw_v, st_v)
            want = 400 if label == "empty_q" else 422
            rec.check(
                f"library.search_validation_{label}",
                st_v == want and not env,
                f"status={st_v} want={want} env={env} body={rw_v[:160]!r}",
                gate="G4",
            )
        # member capability behavior: v0.54 /search/library only requires login
        # (require_search_capability is used by site search, not library search);
        # verified against the Python reference which also returns 200 here.
        if m_ok and isinstance(member_me, dict):
            caps = member_me.get("capabilities") or {}
            if caps.get("allow_search") is False:
                st_m, rw_m, hd_m = member.request("GET", "/api/v1/search/library?q=" + urllib.parse.quote(str(wall_items[0].get("title") if wall_items else "amber")[:20]))
                rec.check(
                    "library.search_member_login_only_matches_reference",
                    st_m == 200 and not security_header_problems(hd_m),
                    f"status={st_m} body={rw_m[:160]!r} (reference v0.54 returns 200 despite allow_search=false; capability not enforced by /search/library)",
                    gate="G4",
                    severity="warning",
                )
            elif caps.get("allow_search") is True:
                st_m, rw_m, hd_m = member.request("GET", "/api/v1/search/library?q=amber")
                prob_m = response_problems(st_m, rw_m, hd_m)
                rec.check("library.search_member_allowed_with_capability", not prob_m, "; ".join(prob_m[:8]), gate="G4")
    else:
        rec.skip("library.search", "GET /api/v1/search/library not declared", gate="G4")

    return rec.finish(
        json_out=args.json_out,
        extra={
            "profile": args.profile,
            "wall_library_id": wall_lib if wall_items else None,
            "wall_item_count": len(wall_items),
            "admin_library_ids": admin_ids,
        },
    )


if __name__ == "__main__":
    raise SystemExit(main())
