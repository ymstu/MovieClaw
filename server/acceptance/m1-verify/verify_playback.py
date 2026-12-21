#!/usr/bin/env python3
"""Live M1 direct-playback and STRM redirect verification.

Runs against a disposable seed DB copy prepared with ``prepare_fixture.py``.
Covers (only endpoints in the PR declaration, or template ``required`` when no
manifest is supplied):
  * ``POST /api/v1/playback/decide`` shape/decision by file and by media item,
    tier-0 direct plan, unknown/missing targets, anonymous 401;
  * ``POST /api/v1/playback/sessions`` tier-0 direct session (session_id null,
    relative signed stream_url), by file and media item, anonymous 401;
  * ``POST /api/v1/playback/external-link`` absolute signed link (filename
    segment, title/duration/start/expires), explicit file, wrong file, unknown
    item, anonymous 401, member visibility, X-Forwarded-* origin;
  * direct stream on plain and filename URLs: exact bytes, content-type,
    accept-ranges, Content-Length, 206 single/open-ended/suffix ranges,
    206 multipart/byteranges for two ranges, HEAD whole/range, 416, 400,
    missing/tampered/cross-file token, filename path-traversal safety, headers;
  * .strm direct decision/session/link and GET/HEAD 302 Location without
    following the redirect, empty body; error envelopes and security headers;
  * abrupt client close does not take down the server; HLS/transcode cancel is
    out of M1 (M4) and recorded as a skip.

Usage:
  python3 verify_playback.py --base http://127.0.0.1:18090 \
      --fixture-state /tmp/m1/fixture_state.json \
      --repo /path/to/MovieClaw --profile dev-seed \
      [--declared declared.json] [--json-out playback.json]
Exit 0 = no blocking failures. Never run against production.
"""

from __future__ import annotations

import argparse
import json
import socket
import struct
import sys
import time
import urllib.parse
from datetime import datetime, timedelta, timezone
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
    main_wrapper,
    parse_json,
    security_header_problems,
    success_envelope_problems,
)

TEMPLATE_PATH = HERE / "declared_endpoints.json"
MP4_BYTES = bytes(range(256)) * 64
CAPABILITY = {
    "video": [{"codec": "h264"}],
    "audio": [{"codec": "aac"}],
    "containers": ["mp4", "hls-fmp4"],
}
STRM_URL = "https://pan.example.com/a.mkv"
UNKNOWN_ID = 900000000


def api_header_problems(headers: dict[str, str]) -> list[str]:
    problems = security_header_problems(headers)
    if header(headers, "X-Movieclaw-Spec-Hash") != FROZEN_SPEC_SHA16:
        problems.append(
            f"X-Movieclaw-Spec-Hash={header(headers, 'X-Movieclaw-Spec-Hash')!r} want {FROZEN_SPEC_SHA16}"
        )
    return problems


def decision_problems(decision, expected_file_id: int, *, expect_container: str | None = "mp4") -> list[str]:
    problems: list[str] = []
    if not isinstance(decision, dict):
        return [f"decision is not an object: {decision!r}"]
    if decision.get("outcome") != "plan":
        problems.append(f"outcome={decision.get('outcome')!r} (want 'plan')")
    if decision.get("tier") != 0:
        problems.append(f"tier={decision.get('tier')!r} (want tier 0 direct play)")
    if decision.get("file_id") != expected_file_id:
        problems.append(f"file_id={decision.get('file_id')!r} (want {expected_file_id})")
    if expect_container is not None and decision.get("container") != expect_container:
        problems.append(f"container={decision.get('container')!r} (want {expect_container!r})")
    video = decision.get("video")
    if not isinstance(video, dict) or video.get("action") != "copy":
        problems.append(f"video={video!r} (want action='copy')")
    elif video.get("codec") != "h264":
        problems.append(f"video.codec={video.get('codec')!r} (want 'h264')")
    audio = decision.get("audio")
    if not isinstance(audio, dict) or audio.get("action") != "copy":
        problems.append(f"audio={audio!r} (want action='copy')")
    else:
        if audio.get("codec") != "aac":
            problems.append(f"audio.codec={audio.get('codec')!r} (want 'aac')")
        if audio.get("channels") != 2:
            problems.append(f"audio.channels={audio.get('channels')!r} (want 2)")
        if not isinstance(audio.get("track_ref"), str) or not audio["track_ref"].startswith("embedded:"):
            problems.append(f"audio.track_ref={audio.get('track_ref')!r} (want embedded:<n>)")
    tracks = decision.get("audio_tracks")
    if not isinstance(tracks, list) or not tracks:
        problems.append(f"audio_tracks={tracks!r} (want non-empty list)")
    elif not any(isinstance(t, dict) and t.get("codec") == "aac" and t.get("is_default") is True for t in tracks):
        problems.append(f"audio_tracks missing default aac track: {tracks!r}")
    subs = decision.get("subtitles")
    if not isinstance(subs, list):
        problems.append(f"subtitles={subs!r} (want list)")
    reason = decision.get("reason")
    if not isinstance(reason, str) or not reason.strip():
        problems.append(f"reason={reason!r} (want non-empty string)")
    return problems


def token_of(url: str) -> str:
    values = urllib.parse.parse_qs(urllib.parse.urlsplit(url).query, keep_blank_values=True).get("token") or []
    return values[0] if values else ""


def parse_multipart(body: bytes, content_type: str):
    """Return (boundary, [(content_range, payload), ...]) or raise ValueError."""
    if not content_type.lower().startswith("multipart/byteranges"):
        raise ValueError(f"content-type {content_type!r} is not multipart/byteranges")
    boundary = ""
    for piece in content_type.split(";"):
        piece = piece.strip()
        if piece.lower().startswith("boundary="):
            boundary = piece.split("=", 1)[1].strip().strip('"')
    if not boundary:
        raise ValueError(f"no multipart boundary in {content_type!r}")
    delim = b"--" + boundary.encode("latin-1")
    segments = body.split(delim)
    parts = []
    for seg in segments[1:]:
        if seg.startswith(b"--"):
            break
        if seg.startswith(b"\r\n"):
            seg = seg[2:]
        head, sep, payload = seg.partition(b"\r\n\r\n")
        if not sep:
            raise ValueError(f"multipart part lacks header separator: {seg[:80]!r}")
        if payload.endswith(b"\r\n"):
            payload = payload[:-2]
        hdrs = {}
        for line in head.decode("latin-1", errors="replace").split("\r\n"):
            name, colon, value = line.partition(":")
            if colon:
                hdrs[name.strip().lower()] = value.strip()
        parts.append((hdrs, payload))
    if not boundary or b"--" + boundary.encode("latin-1") + b"--" not in body:
        raise ValueError("missing closing multipart boundary")
    return boundary, parts


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--base", required=True)
    parser.add_argument("--fixture-state", type=Path, required=True)
    parser.add_argument("--repo", type=Path, default=HERE.parents[2])
    parser.add_argument("--profile", choices=["manifest", "dev-seed"], default="manifest")
    parser.add_argument("--admin-user", default=None)
    parser.add_argument("--admin-password", default=None)
    parser.add_argument("--member-user", default=None)
    parser.add_argument("--member-password", default=None)
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    creds = credentials(args)
    template = load_json(TEMPLATE_PATH)
    manifest = load_declared(args.declared) if args.declared else {}
    rec = Recorder("M1 playback verification")

    def in_scope(kind: str, method: str, path: str) -> bool:
        return is_declared(manifest, kind, method, path, template=template, required_group="required")

    state = load_json(args.fixture_state)
    playable = state.get("playable") or {}
    strm = state.get("strm") or {}
    library_id = int(state.get("library_id") or 0)
    playable_fid = int(playable.get("file_id") or 0)
    playable_iid = int(playable.get("media_item_id") or 0)
    strm_fid = int(strm.get("file_id") or 0)
    strm_iid = int(strm.get("media_item_id") or 0)
    media_path = Path(str(playable.get("path") or ""))
    fixture_ok = (
        playable_fid > 0
        and playable_iid > 0
        and strm_fid > 0
        and strm_iid > 0
        and media_path.is_file()
        and media_path.read_bytes() == MP4_BYTES
        and Path(str(strm.get("path") or "")).is_file()
    )
    rec.check(
        "playback.fixture_state_valid",
        fixture_ok,
        f"state={state!r} media_exists={media_path.is_file()}",
        gate="G5",
    )
    if not fixture_ok:
        return rec.finish(json_out=args.json_out)

    admin = Session(args.base, timeout=args.timeout)
    member = Session(args.base, timeout=args.timeout)
    anon = Session(args.base, timeout=args.timeout)
    plain = Session(args.base, timeout=args.timeout, follow_redirects=False)
    admin_ok, admin_err = admin.login(creds["admin_user"], creds["admin_password"])
    rec.check("playback.admin_login", admin_ok, admin_err, gate="G5")
    if not admin_ok:
        return rec.finish(json_out=args.json_out)
    member_ok, member_err = member.login(creds["member_user"], creds["member_password"])
    rec.check("playback.member_login", member_ok, member_err, gate="G5")
    if not member_ok:
        return rec.finish(json_out=args.json_out)

    # Determine whether the fixture library is visible to the member; authorization
    # expectations below depend on it (403/404 would both be wrong depending on data).
    member_visible = False
    st_ml, rw_ml, _ = member.request("GET", "/api/v1/libraries")
    mlib = parse_json(rw_ml).get("data") if st_ml == 200 else None
    if isinstance(mlib, list):
        member_visible = any(isinstance(r, dict) and r.get("id") == library_id for r in mlib)

    external_data = None
    external_headers = None
    session_data = None
    tokens: dict[str, str] = {}

    # ------------------------------------------------------------------ decide
    if in_scope("api", "POST", "/api/v1/playback/decide"):
        payload = {"file_id": playable_fid, "capability": CAPABILITY}
        st, rw, hd = admin.request("POST", "/api/v1/playback/decide", body=payload)
        body = parse_json(rw)
        data = body.get("data") if isinstance(body, dict) else None
        prob = success_envelope_problems(body)
        prob += api_header_problems(hd)
        prob += decision_problems(data, playable_fid)
        rec.check(
            "playback.decide_by_file_tier0",
            st == 200 and not prob,
            f"status={st} problems={prob[:12]} body={rw[:300]!r}",
            gate="G5",
            evidence={"status": st, "data": data, "header_problems": api_header_problems(hd)},
        )

        st_i, rw_i, hd_i = admin.request(
            "POST", "/api/v1/playback/decide", body={"media_item_id": playable_iid, "capability": CAPABILITY}
        )
        body_i = parse_json(rw_i)
        data_i = body_i.get("data") if isinstance(body_i, dict) else None
        prob_i = success_envelope_problems(body_i) + api_header_problems(hd_i) + decision_problems(data_i, playable_fid)
        rec.check(
            "playback.decide_by_media_item_tier0",
            st_i == 200 and not prob_i,
            f"status={st_i} problems={prob_i[:12]} body={rw_i[:300]!r}",
            gate="G5",
        )

        # member: allowed iff the fixture library is visible to that member
        st_m, rw_m, hd_m = member.request("POST", "/api/v1/playback/decide", body=payload)
        if member_visible:
            body_m = parse_json(rw_m)
            data_m = body_m.get("data") if isinstance(body_m, dict) else None
            prob_m = success_envelope_problems(body_m) + api_header_problems(hd_m) + decision_problems(data_m, playable_fid)
            rec.check(
                "playback.member_visible_item_plan",
                st_m == 200 and not prob_m,
                f"status={st_m} problems={prob_m[:12]} body={rw_m[:240]!r}",
                gate="G5",
            )
        else:
            env_m = error_envelope_problems(rw_m, st_m)
            rec.check(
                "playback.member_hidden_item_404",
                st_m == 404 and not env_m,
                f"status={st_m} env={env_m} body={rw_m[:200]!r}",
                gate="G5",
            )

        # errors: unknown file/item, missing target, anonymous
        st_u, rw_u, hd_u = admin.request(
            "POST", "/api/v1/playback/decide", body={"file_id": UNKNOWN_ID, "capability": CAPABILITY}
        )
        env_u = error_envelope_problems(rw_u, st_u)
        rec.check(
            "playback.decide_unknown_file_404",
            st_u == 404 and not env_u and not api_header_problems(hd_u),
            f"status={st_u} env={env_u} hdr={api_header_problems(hd_u)} body={rw_u[:200]!r}",
            gate="G5",
        )
        st_ui, rw_ui, hd_ui = admin.request(
            "POST", "/api/v1/playback/decide", body={"media_item_id": UNKNOWN_ID, "capability": CAPABILITY}
        )
        env_ui = error_envelope_problems(rw_ui, st_ui)
        rec.check(
            "playback.decide_unknown_item_404",
            st_ui == 404 and not env_ui and not api_header_problems(hd_ui),
            f"status={st_ui} env={env_ui} body={rw_ui[:200]!r}",
            gate="G5",
        )
        st_miss, rw_miss, hd_miss = admin.request(
            "POST", "/api/v1/playback/decide", body={"capability": CAPABILITY}
        )
        env_miss = error_envelope_problems(rw_miss, st_miss)
        rec.check(
            "playback.decide_missing_target_400",
            st_miss == 400 and not env_miss and not api_header_problems(hd_miss),
            f"status={st_miss} env={env_miss} body={rw_miss[:200]!r}",
            gate="G5",
        )
        st_a, rw_a, hd_a = anon.request("POST", "/api/v1/playback/decide", body=payload)
        env_a = error_envelope_problems(rw_a, st_a)
        rec.check(
            "playback.decide_anonymous_401",
            st_a == 401 and not env_a and not api_header_problems(hd_a),
            f"status={st_a} env={env_a} body={rw_a[:200]!r}",
            gate="G5",
        )
    else:
        rec.skip("playback.decide_suite", "POST /api/v1/playback/decide not in scope", gate="G5")

    # ---------------------------------------------------------------- sessions
    if in_scope("api", "POST", "/api/v1/playback/sessions"):
        payload = {"file_id": playable_fid, "capability": CAPABILITY}
        st, rw, hd = admin.request("POST", "/api/v1/playback/sessions", body=payload)
        body = parse_json(rw)
        data = body.get("data") if isinstance(body, dict) else None
        session_data = data if isinstance(data, dict) else None
        probs = success_envelope_problems(body) + api_header_problems(hd)
        if not isinstance(data, dict):
            probs.append(f"data is not object: {data!r}")
        else:
            probs += decision_problems(data.get("decision"), playable_fid)
            if data.get("session_id") is not None:
                probs.append(f"session_id={data.get('session_id')!r} (want null for tier 0)")
            url = data.get("stream_url")
            expected_prefix = f"/api/v1/playback/files/{playable_fid}/stream?token="
            if not isinstance(url, str) or not url.startswith(expected_prefix):
                probs.append(f"stream_url={url!r} (want relative {expected_prefix!r}...)")
            elif not token_of(url):
                probs.append(f"stream_url has empty token: {url!r}")
            else:
                tokens["session"] = token_of(url)
            if data.get("progressive_segments") not in (None, False):
                probs.append(f"progressive_segments={data.get('progressive_segments')!r} (want false)")
        rec.check(
            "playback.session_tier0_relative_stream",
            st == 200 and not probs,
            f"status={st} problems={probs[:14]} body={rw[:340]!r}",
            gate="G5",
            evidence={"status": st, "stream_url": data.get("stream_url") if isinstance(data, dict) else None,
                      "session_id": data.get("session_id") if isinstance(data, dict) else None},
        )

        st_i, rw_i, hd_i = admin.request(
            "POST", "/api/v1/playback/sessions",
            body={"media_item_id": playable_iid, "capability": CAPABILITY},
        )
        body_i = parse_json(rw_i)
        data_i = body_i.get("data") if isinstance(body_i, dict) else None
        prob_i = success_envelope_problems(body_i) + api_header_problems(hd_i)
        if not isinstance(data_i, dict):
            prob_i.append(f"data is not object: {data_i!r}")
        else:
            prob_i += decision_problems(data_i.get("decision"), playable_fid)
            if data_i.get("session_id") is not None:
                prob_i.append(f"session_id={data_i.get('session_id')!r} (want null)")
            if not str(data_i.get("stream_url") or "").startswith(
                f"/api/v1/playback/files/{playable_fid}/stream?token="
            ):
                prob_i.append(f"stream_url={data_i.get('stream_url')!r}")
        rec.check(
            "playback.session_by_media_item_tier0",
            st_i == 200 and not prob_i,
            f"status={st_i} problems={prob_i[:14]} body={rw_i[:300]!r}",
            gate="G5",
        )

        st_a, rw_a, hd_a = anon.request("POST", "/api/v1/playback/sessions", body=payload)
        env_a = error_envelope_problems(rw_a, st_a)
        rec.check(
            "playback.session_anonymous_401",
            st_a == 401 and not env_a and not api_header_problems(hd_a),
            f"status={st_a} env={env_a} body={rw_a[:200]!r}",
            gate="G5",
        )
    else:
        rec.skip("playback.session_suite", "POST /api/v1/playback/sessions not in scope", gate="G5")

    # ----------------------------------------------------------- external link
    if in_scope("api", "POST", "/api/v1/playback/external-link"):
        st, rw, hd = admin.request(
            "POST", "/api/v1/playback/external-link", body={"media_item_id": playable_iid}
        )
        body = parse_json(rw)
        data = body.get("data") if isinstance(body, dict) else None
        external_data = data if isinstance(data, dict) else None
        external_headers = hd
        probs = success_envelope_problems(body) + api_header_problems(hd)
        if not isinstance(data, dict):
            probs.append(f"data is not object: {data!r}")
        else:
            if data.get("file_id") != playable_fid:
                probs.append(f"file_id={data.get('file_id')!r} (want {playable_fid})")
            if data.get("title") != "M1 Acceptance Playable (2024)":
                probs.append(f"title={data.get('title')!r}")
            if data.get("container") != "mp4":
                probs.append(f"container={data.get('container')!r} (want 'mp4')")
            if data.get("start_ms") != 0:
                probs.append(f"start_ms={data.get('start_ms')!r} (want 0)")
            if data.get("duration_ms") != 600000:
                probs.append(f"duration_ms={data.get('duration_ms')!r} (want 600000)")
            if data.get("file_name") != "m1-playable.mp4":
                probs.append(f"file_name={data.get('file_name')!r} (want 'm1-playable.mp4')")
            if data.get("subtitles") != []:
                probs.append(f"subtitles={data.get('subtitles')!r} (fixture has no subtitles; want [])")
            expires = data.get("expires_at")
            try:
                if not isinstance(expires, str):
                    raise ValueError("not a string")
                exp = datetime.fromisoformat(expires.replace("Z", "+00:00"))
                if exp.tzinfo is None or exp <= datetime.now(timezone.utc) + timedelta(seconds=60):
                    probs.append(f"expires_at={expires!r} is not a future timestamp")
            except Exception as exc:  # noqa: BLE001
                probs.append(f"expires_at={expires!r} invalid ({exc})")
            url = data.get("stream_url")
            parsed = urllib.parse.urlsplit(url) if isinstance(url, str) else None
            expected_path = f"/api/v1/playback/files/{playable_fid}/stream/m1-playable.mp4"
            if parsed is None:
                probs.append(f"stream_url={url!r} (not a string)")
            else:
                if not parsed.scheme.startswith("http") or not parsed.netloc:
                    probs.append(f"stream_url not absolute: {url!r}")
                if parsed.path != expected_path:
                    probs.append(f"stream_url path={parsed.path!r} (want {expected_path!r})")
                tok = token_of(url)
                if not tok:
                    probs.append(f"stream_url has empty token: {url!r}")
                else:
                    tokens["external"] = tok
        rec.check(
            "playback.external_link_shape_and_tier0",
            st == 200 and not probs,
            f"status={st} problems={probs[:16]} body={rw[:360]!r}",
            gate="G5",
            evidence={"status": st, "data": data},
        )

        st_f, rw_f, hd_f = admin.request(
            "POST", "/api/v1/playback/external-link",
            body={"media_item_id": playable_iid, "file_id": playable_fid},
        )
        body_f = parse_json(rw_f)
        data_f = body_f.get("data") if isinstance(body_f, dict) and st_f == 200 else None
        probs_f = success_envelope_problems(body_f) + api_header_problems(hd_f)
        if not isinstance(data_f, dict):
            probs_f.append(f"data is not object: {data_f!r}")
        else:
            if data_f.get("file_id") != playable_fid:
                probs_f.append(f"file_id={data_f.get('file_id')!r} (want {playable_fid})")
            if urllib.parse.urlsplit(str(data_f.get("stream_url") or "")).path != (
                f"/api/v1/playback/files/{playable_fid}/stream/m1-playable.mp4"
            ):
                probs_f.append(f"stream_url={data_f.get('stream_url')!r}")
        rec.check(
            "playback.external_link_explicit_file",
            st_f == 200 and not probs_f,
            f"status={st_f} problems={probs_f[:12]} data={data_f!r} body={rw_f[:240]!r}",
            gate="G5",
        )

        # file_id from another media item must not be accepted as this item's version
        st_w, rw_w, _ = admin.request(
            "POST", "/api/v1/playback/external-link", body={"media_item_id": playable_iid, "file_id": strm_fid}
        )
        env_w = error_envelope_problems(rw_w, st_w)
        rec.check(
            "playback.external_link_wrong_file_for_item_404",
            st_w == 404 and not env_w,
            f"status={st_w} env={env_w} body={rw_w[:200]!r}",
            gate="G5",
        )

        st_u, rw_u, _ = admin.request(
            "POST", "/api/v1/playback/external-link", body={"media_item_id": UNKNOWN_ID}
        )
        env_u = error_envelope_problems(rw_u, st_u)
        rec.check(
            "playback.external_link_unknown_item_404",
            st_u == 404 and not env_u,
            f"status={st_u} env={env_u} body={rw_u[:200]!r}",
            gate="G5",
        )

        st_a, rw_a, hd_a = anon.request(
            "POST", "/api/v1/playback/external-link", body={"media_item_id": playable_iid}
        )
        env_a = error_envelope_problems(rw_a, st_a)
        rec.check(
            "playback.external_link_anonymous_401",
            st_a == 401 and not env_a and not api_header_problems(hd_a),
            f"status={st_a} env={env_a} body={rw_a[:200]!r}",
            gate="G5",
        )

        st_m, rw_m, hd_m = member.request(
            "POST", "/api/v1/playback/external-link", body={"media_item_id": playable_iid}
        )
        body_m = parse_json(rw_m) if st_m == 200 else None
        if member_visible:
            data_m = body_m.get("data") if isinstance(body_m, dict) else None
            rec.check(
                "playback.member_visible_external_link",
                st_m == 200 and isinstance(data_m, dict) and data_m.get("file_id") == playable_fid,
                f"status={st_m} body={rw_m[:220]!r}",
                gate="G5",
            )
        else:
            env_m = error_envelope_problems(rw_m, st_m)
            rec.check(
                "playback.member_hidden_external_link_404",
                st_m == 404 and not env_m,
                f"status={st_m} env={env_m} body={rw_m[:200]!r}",
                gate="G5",
            )

        st_x, rw_x, _ = admin.request(
            "POST", "/api/v1/playback/external-link",
            body={"media_item_id": playable_iid},
            headers={"X-Forwarded-Host": "nas.example.com:8443", "X-Forwarded-Proto": "https"},
        )
        body_x = parse_json(rw_x) if st_x == 200 else None
        data_x = body_x.get("data") if isinstance(body_x, dict) else None
        want_prefix = f"https://nas.example.com:8443/api/v1/playback/files/{playable_fid}/stream/"
        rec.check(
            "playback.external_link_forwarded_origin",
            st_x == 200 and isinstance(data_x, dict)
            and str(data_x.get("stream_url") or "").startswith(want_prefix),
            f"status={st_x} stream_url={data_x.get('stream_url') if isinstance(data_x, dict) else None!r}",
            gate="G5",
        )

        # malformed forwarded host/proto must not be trusted into the URL
        st_b, rw_b, _ = admin.request(
            "POST", "/api/v1/playback/external-link",
            body={"media_item_id": playable_iid},
            headers={"X-Forwarded-Host": "evil host/x", "X-Forwarded-Proto": "javascript"},
        )
        body_b = parse_json(rw_b) if st_b == 200 else None
        data_b = body_b.get("data") if isinstance(body_b, dict) else None
        url_b = str(data_b.get("stream_url") or "") if isinstance(data_b, dict) else ""
        rec.check(
            "playback.external_link_bad_forwarded_origin_fallback",
            st_b == 200 and url_b.startswith("http") and "evil host" not in url_b and "javascript:" not in url_b,
            f"status={st_b} stream_url={url_b!r}",
            severity="warning",
            gate="G5",
        )
    else:
        rec.skip("playback.external_link_suite", "POST /api/v1/playback/external-link not in scope", gate="G5")

    # ---------------------------------------------------------- stream token
    stream_declared = in_scope("api", "GET", "/api/v1/playback/files/{file_id}/stream")
    named_declared = in_scope("api", "GET", "/api/v1/playback/files/{file_id}/stream/{filename}")
    primary_token = tokens.get("session") or tokens.get("external") or ""
    if stream_declared and not primary_token:
        rec.check(
            "playback.stream_token_source",
            False,
            "stream endpoint is in scope but no token could be obtained from declared sessions/external-link endpoints",
            gate="G5",
        )

    if stream_declared and primary_token:
        suffix = f"?token={urllib.parse.quote(primary_token, safe='')}"
        plain_playable = f"/api/v1/playback/files/{playable_fid}/stream{suffix}"
        plain_strm = f"/api/v1/playback/files/{strm_fid}/stream{suffix}"

        # whole GET with plain URL, anonymous/no cookies
        st, rw, hd = plain.request("GET", plain_playable)
        probs = []
        if st != 200:
            probs.append(f"status={st} (want 200)")
        if rw != MP4_BYTES:
            probs.append(f"body len={len(rw)} sha mismatch (want exact {len(MP4_BYTES)} deterministic bytes)")
        if header(hd, "Content-Length") != str(len(MP4_BYTES)):
            probs.append(f"Content-Length={header(hd, 'Content-Length')!r} (want {len(MP4_BYTES)})")
        ctype = (header(hd, "Content-Type") or "").lower()
        if not ctype.startswith("video/mp4"):
            probs.append(f"Content-Type={ctype!r} (want video/mp4)")
        if (header(hd, "Accept-Ranges") or "").lower() != "bytes":
            probs.append(f"Accept-Ranges={header(hd, 'Accept-Ranges')!r} (want bytes)")
        probs += api_header_problems(hd)
        rec.check(
            "playback.stream_whole_get_exact_bytes",
            not probs,
            "; ".join(probs[:14]),
            gate="G5",
            evidence={"status": st, "content_type": ctype, "content_length": header(hd, "Content-Length")},
        )

        # plain named URL works with the same file token
        if external_data is not None:
            named_url = str(external_data.get("stream_url") or "")
            parsed_named = urllib.parse.urlsplit(named_url)
            named_path = parsed_named.path + ("?" + parsed_named.query if parsed_named.query else "")
            st_n, rw_n, hd_n = plain.request("GET", named_path)
            probs_n = []
            if st_n != 200:
                probs_n.append(f"status={st_n} (want 200)")
            if rw_n != MP4_BYTES:
                probs_n.append(f"body len={len(rw_n)} != {len(MP4_BYTES)}")
            probs_n += security_header_problems(hd_n)
            if header(hd_n, "X-Movieclaw-Spec-Hash") != FROZEN_SPEC_SHA16:
                probs_n.append("missing/invalid X-Movieclaw-Spec-Hash")
            rec.check(
                "playback.external_named_stream_exact_bytes_anonymous",
                not probs_n,
                "; ".join(probs_n[:12]),
                gate="G5",
            )
            # A plain URL with the external token must work too (same route, optional file segment).
            ext_tok = tokens.get("external") or ""
            if ext_tok and ext_tok != primary_token:
                st_e, rw_e, hd_e = plain.request(
                    "GET", f"/api/v1/playback/files/{playable_fid}/stream?token={urllib.parse.quote(ext_tok, safe='')}"
                )
                rec.check(
                    "playback.external_token_on_plain_stream_url",
                    st_e == 200 and rw_e == MP4_BYTES,
                    f"status={st_e} body_len={len(rw_e)}",
                    gate="G5",
                )

        if named_declared:
            st_ns, rw_ns, hd_ns = plain.request("GET", plain_playable.replace("/stream?", "/stream/whatever.mp4?"))
            probs_ns = []
            if st_ns != 200 or rw_ns != MP4_BYTES:
                probs_ns.append(f"status={st_ns} body_len={len(rw_ns)} (want 200 exact bytes)")
            rec.check(
                "playback.named_stream_arbitrary_filename_exact_bytes",
                not probs_ns,
                "; ".join(probs_ns),
                gate="G5",
            )
            # filename is display-only: traversal-looking segments either return this file's exact
            # bytes or 404, never another path/status like 500 or a redirect.
            trav_bad = []
            for segment in ("..%2F..%2Fetc%2Fpasswd", "..", "%2e%2e"):
                st_t, rw_t, hd_t = plain.request(
                    "GET", f"/api/v1/playback/files/{playable_fid}/stream/{segment}?token={urllib.parse.quote(primary_token, safe='')}"
                )
                if st_t == 200:
                    if rw_t != MP4_BYTES:
                        trav_bad.append(f"{segment}: 200 wrong bytes len={len(rw_t)}")
                elif st_t != 404:
                    trav_bad.append(f"{segment}: status={st_t} (want 200 exact bytes or 404)")
            rec.check(
                "playback.named_stream_traversal_segments_safe",
                not trav_bad,
                "; ".join(trav_bad[:8]),
                gate="G5",
            )

        # ------------------------------- Range family on a fresh cookie-less session
        def range_check(name: str, method: str, range_value: str | None, expect_status: int, *,
                        expected_body: bytes | None = None, expected_range: str | None = None,
                        expected_len: int | None = None) -> tuple[int, bytes, dict[str, str]]:
            hdrs = {"Range": range_value} if range_value else None
            st_r, rw_r, hd_r = plain.request(method, plain_playable, headers=hdrs)
            probs_r = []
            if st_r != expect_status:
                probs_r.append(f"status={st_r} (want {expect_status})")
            if expected_body is not None and rw_r != expected_body:
                probs_r.append(f"body len={len(rw_r)} != expected {len(expected_body)} or byte mismatch")
            if expected_range is not None and header(hd_r, "Content-Range") != expected_range:
                probs_r.append(f"Content-Range={header(hd_r, 'Content-Range')!r} (want {expected_range!r})")
            if expected_len is not None and header(hd_r, "Content-Length") != str(expected_len):
                probs_r.append(f"Content-Length={header(hd_r, 'Content-Length')!r} (want {expected_len})")
            if method == "HEAD" and rw_r != b"":
                probs_r.append(f"HEAD body len={len(rw_r)} (want 0)")
            probs_r += security_header_problems(hd_r)
            if header(hd_r, "X-Movieclaw-Spec-Hash") != FROZEN_SPEC_SHA16:
                probs_r.append("missing/invalid X-Movieclaw-Spec-Hash")
            rec.check(name, not probs_r, "; ".join(probs_r[:12]), gate="G5")
            return st_r, rw_r, hd_r

        range_check("playback.range_single_0_15", "GET", "bytes=0-15", 206,
                    expected_body=MP4_BYTES[:16], expected_range=f"bytes 0-15/{len(MP4_BYTES)}", expected_len=16)
        range_check("playback.range_open_ended_16000", "GET", "bytes=16000-", 206,
                    expected_body=MP4_BYTES[16000:],
                    expected_range=f"bytes 16000-{len(MP4_BYTES)-1}/{len(MP4_BYTES)}",
                    expected_len=len(MP4_BYTES) - 16000)
        range_check("playback.range_suffix_last_32", "GET", "bytes=-32", 206,
                    expected_body=MP4_BYTES[-32:],
                    expected_range=f"bytes {len(MP4_BYTES)-32}-{len(MP4_BYTES)-1}/{len(MP4_BYTES)}",
                    expected_len=32)

        # multi-range: multipart/byteranges with both Content-Range parts and exact payload slices
        st_mr, rw_mr, hd_mr = plain.request("GET", plain_playable, headers={"Range": "bytes=0-9,100-109"})
        mr_probs = []
        if st_mr != 206:
            mr_probs.append(f"status={st_mr} (want 206)")
        mr_ct = header(hd_mr, "Content-Type") or ""
        try:
            _boundary, mparts = parse_multipart(rw_mr, mr_ct)
            if len(mparts) != 2:
                mr_probs.append(f"multipart parts={len(mparts)} (want 2)")
            else:
                (h1, b1), (h2, b2) = mparts
                if h1.get("content-range") != f"bytes 0-9/{len(MP4_BYTES)}":
                    mr_probs.append(f"part1 Content-Range={h1.get('content-range')!r}")
                if h2.get("content-range") != f"bytes 100-109/{len(MP4_BYTES)}":
                    mr_probs.append(f"part2 Content-Range={h2.get('content-range')!r}")
                if b1 != MP4_BYTES[0:10]:
                    mr_probs.append(f"part1 bytes mismatch len={len(b1)}")
                if b2 != MP4_BYTES[100:110]:
                    mr_probs.append(f"part2 bytes mismatch len={len(b2)}")
        except Exception as exc:  # noqa: BLE001
            mr_probs.append(f"multipart parse failed: {exc} content-type={mr_ct!r} body={rw_mr[:120]!r}")
        if header(hd_mr, "Content-Length") != str(len(rw_mr)):
            mr_probs.append(f"Content-Length={header(hd_mr, 'Content-Length')!r} != body len {len(rw_mr)}")
        mr_probs += security_header_problems(hd_mr)
        if header(hd_mr, "X-Movieclaw-Spec-Hash") != FROZEN_SPEC_SHA16:
            mr_probs.append("missing/invalid X-Movieclaw-Spec-Hash")
        rec.check(
            "playback.range_multi_multipart_byteranges",
            not mr_probs,
            "; ".join(mr_probs[:12]),
            gate="G5",
            evidence={"status": st_mr, "content_type": mr_ct, "content_length": header(hd_mr, "Content-Length")},
        )

        range_check("playback.head_whole", "HEAD", None, 200,
                    expected_body=b"", expected_len=len(MP4_BYTES))
        range_check("playback.head_range_0_15", "HEAD", "bytes=0-15", 206,
                    expected_body=b"", expected_range=f"bytes 0-15/{len(MP4_BYTES)}", expected_len=16)

        # unsatisfiable range -> 416 with Content-Range */total
        st_416, rw_416, hd_416 = plain.request("GET", plain_playable, headers={"Range": f"bytes={len(MP4_BYTES)}-{len(MP4_BYTES)+10}"})
        p416 = []
        if st_416 != 416:
            p416.append(f"status={st_416} (want 416)")
        if header(hd_416, "Content-Range") != f"bytes */{len(MP4_BYTES)}":
            p416.append(f"Content-Range={header(hd_416, 'Content-Range')!r} (want bytes */{len(MP4_BYTES)})")
        p416 += security_header_problems(hd_416)
        if header(hd_416, "X-Movieclaw-Spec-Hash") != FROZEN_SPEC_SHA16:
            p416.append("missing/invalid X-Movieclaw-Spec-Hash")
        rec.check("playback.range_unsatisfiable_416", not p416, "; ".join(p416[:10]), gate="G5")

        # malformed Range unit -> 400
        st_400, rw_400, hd_400 = plain.request("GET", plain_playable, headers={"Range": "items=0-1"})
        p400 = []
        if st_400 != 400:
            p400.append(f"status={st_400} (want 400)")
        if len(rw_400) > 200:
            p400.append(f"error body unexpectedly large: {len(rw_400)}")
        p400 += security_header_problems(hd_400)
        rec.check("playback.range_malformed_400", not p400, "; ".join(p400[:10]), gate="G5")

        # -------------------------- stream authz / token scoping / error envelopes
        st_nt, rw_nt, hd_nt = plain.request("GET", f"/api/v1/playback/files/{playable_fid}/stream")
        env_nt = error_envelope_problems(rw_nt, st_nt)
        rec.check(
            "playback.stream_missing_token_422",
            st_nt == 422 and not env_nt and not api_header_problems(hd_nt),
            f"status={st_nt} env={env_nt} hdr={api_header_problems(hd_nt)} body={rw_nt[:200]!r}",
            gate="G5",
        )

        st_tt, rw_tt, hd_tt = plain.request("GET", plain_playable + "tampered")
        env_tt = error_envelope_problems(rw_tt, st_tt)
        rec.check(
            "playback.stream_tampered_token_404",
            st_tt == 404 and not env_tt and not api_header_problems(hd_tt),
            f"status={st_tt} env={env_tt} body={rw_tt[:200]!r}",
            gate="G5",
        )

        st_cf, rw_cf, hd_cf = plain.request("GET", plain_strm)
        env_cf = error_envelope_problems(rw_cf, st_cf)
        rec.check(
            "playback.stream_token_scoped_to_file_404",
            st_cf == 404 and not env_cf and not api_header_problems(hd_cf),
            f"status={st_cf} env={env_cf} body={rw_cf[:200]!r}",
            gate="G5",
        )

        st_uk, rw_uk, hd_uk = plain.request(
            "GET", f"/api/v1/playback/files/{UNKNOWN_ID}/stream?token={urllib.parse.quote(primary_token, safe='')}"
        )
        env_uk = error_envelope_problems(rw_uk, st_uk)
        rec.check(
            "playback.stream_unknown_file_404",
            st_uk == 404 and not env_uk,
            f"status={st_uk} env={env_uk} body={rw_uk[:200]!r}",
            gate="G5",
        )

        rec.skip(
            "playback.stream_expired_token",
            "signing secret is not exposed to black-box tests; token expiry is covered by Go unit tests/differential, "
            "and external-link expires_at future timestamp is checked",
            gate="G5",
        )

        # ------------------------------------------------- abrupt close / cancel
        parsed_base = urllib.parse.urlsplit(args.base)
        if parsed_base.scheme == "http" and parsed_base.hostname:
            host = parsed_base.hostname
            port = parsed_base.port or 80
            try:
                sock = socket.create_connection((host, port), timeout=5.0)
                req = (
                    f"GET {plain_playable} HTTP/1.1\r\n"
                    f"Host: {parsed_base.netloc}\r\n"
                    "User-Agent: movieclaw-m1-acceptance/1\r\n"
                    "Range: bytes=0-31\r\n"
                    "Connection: close\r\n\r\n"
                ).encode("utf-8")
                sock.sendall(req)
                first = sock.recv(64)
                sock.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER, struct.pack("ii", 1, 0))
                sock.close()
                time.sleep(0.25)
                line = first.split(b"\r\n", 1)[0] if first else b""
                first_ok = b" 206 " in line or b" 206" in line
                st_h, rw_h, _ = admin.request("GET", "/api/v1/health")
                st_r2, rw_r2, _ = plain.request("GET", plain_playable, headers={"Range": "bytes=0-31"})
                rec.check(
                    "playback.abrupt_close_server_recovers",
                    first_ok and st_h == 200 and st_r2 == 206 and rw_r2 == MP4_BYTES[:32],
                    f"first_line={line!r} health={st_h} fresh_range={st_r2} len={len(rw_r2)}",
                    gate="G5",
                )
            except OSError as exc:
                rec.check("playback.abrupt_close_server_recovers", False, f"socket test failed: {exc}", gate="G5")
        else:
            rec.skip("playback.abrupt_close_server_recovers", f"base URL is not plain http: {args.base!r}", gate="G5")
        rec.skip(
            "playback.hls_cancel",
            "transcode/HLS sessions are deferred to M4; tier-0 direct play has no server-side session to cancel",
            gate="G5",
        )

    # ---------------------------------------------------------------- .strm tests
    if in_scope("api", "POST", "/api/v1/playback/sessions") or in_scope("api", "POST", "/api/v1/playback/external-link"):
        strm_tokens: dict[str, str] = {}
        if in_scope("api", "POST", "/api/v1/playback/sessions"):
            st_s, rw_s, hd_s = admin.request(
                "POST", "/api/v1/playback/sessions", body={"file_id": strm_fid, "capability": CAPABILITY}
            )
            bs = parse_json(rw_s)
            ds = bs.get("data") if isinstance(bs, dict) else None
            probs_s = success_envelope_problems(bs) + api_header_problems(hd_s)
            if not isinstance(ds, dict):
                probs_s.append("data is not object")
            else:
                probs_s += decision_problems(ds.get("decision"), strm_fid)
                if ds.get("session_id") is not None:
                    probs_s.append(f"session_id={ds.get('session_id')!r} (want null)")
                tok = token_of(str(ds.get("stream_url") or ""))
                if tok:
                    strm_tokens["session"] = tok
                else:
                    probs_s.append(f"stream_url missing token: {ds.get('stream_url')!r}")
            rec.check(
                "playback.strm_session_tier0",
                st_s == 200 and not probs_s,
                f"status={st_s} problems={probs_s[:14]} body={rw_s[:300]!r}",
                gate="G5",
            )

        if in_scope("api", "POST", "/api/v1/playback/external-link"):
            st_e, rw_e, hd_e = admin.request(
                "POST", "/api/v1/playback/external-link", body={"media_item_id": strm_iid}
            )
            be = parse_json(rw_e)
            de = be.get("data") if isinstance(be, dict) else None
            probs_e = success_envelope_problems(be) + api_header_problems(hd_e)
            if not isinstance(de, dict):
                probs_e.append("data is not object")
            else:
                if de.get("file_id") != strm_fid:
                    probs_e.append(f"file_id={de.get('file_id')!r} (want {strm_fid})")
                if de.get("title") != "M1 Acceptance STRM (2024)":
                    probs_e.append(f"title={de.get('title')!r}")
                if de.get("container") != "mp4":
                    probs_e.append(f"container={de.get('container')!r} (want mp4)")
                if de.get("file_name") != "m1-playable.mp4":
                    probs_e.append(f"file_name={de.get('file_name')!r} (want m1-playable.mp4 for .strm with container mp4)")
                parsed_u = urllib.parse.urlsplit(str(de.get("stream_url") or ""))
                if parsed_u.path != f"/api/v1/playback/files/{strm_fid}/stream/m1-playable.mp4":
                    probs_e.append(f"stream_url path={parsed_u.path!r}")
                tok = token_of(str(de.get("stream_url") or ""))
                if tok:
                    strm_tokens["external"] = tok
                else:
                    probs_e.append("stream_url token missing")
            rec.check(
                "playback.strm_external_link_shape",
                st_e == 200 and not probs_e,
                f"status={st_e} problems={probs_e[:14]} body={rw_e[:320]!r}",
                gate="G5",
            )

        if not stream_declared:
            rec.skip("playback.strm_redirect_tests", "stream endpoint not in scope", gate="G5")
        elif not strm_tokens:
            rec.check(
                "playback.strm_redirect_tests",
                False,
                "no .strm stream token obtained though stream endpoint is in scope",
                gate="G5",
            )
        else:
            tok = strm_tokens.get("session") or strm_tokens.get("external")
            q = urllib.parse.quote(tok, safe="")
            urls = {
                "plain": f"/api/v1/playback/files/{strm_fid}/stream?token={q}",
                "named": f"/api/v1/playback/files/{strm_fid}/stream/m1-playable.mp4?token={q}",
            }
            for label, path in urls.items():
                st_g, rw_g, hd_g = plain.request("GET", path)
                probs_g = []
                if st_g != 302:
                    probs_g.append(f"status={st_g} (want 302)")
                if header(hd_g, "Location") != STRM_URL:
                    probs_g.append(f"Location={header(hd_g, 'Location')!r} (want {STRM_URL!r})")
                if rw_g != b"":
                    probs_g.append(f"body len={len(rw_g)} (want 0)")
                probs_g += api_header_problems(hd_g)
                rec.check(
                    f"playback.strm_{label}_get_302",
                    not probs_g,
                    "; ".join(probs_g[:12]),
                    gate="G5",
                )
                st_h, rw_h, hd_h = plain.request("HEAD", path)
                probs_h = []
                if st_h != 302:
                    probs_h.append(f"status={st_h} (want 302)")
                if header(hd_h, "Location") != STRM_URL:
                    probs_h.append(f"Location={header(hd_h, 'Location')!r} (want {STRM_URL!r})")
                if rw_h != b"":
                    probs_h.append(f"body len={len(rw_h)} (want 0)")
                probs_h += api_header_problems(hd_h)
                rec.check(
                    f"playback.strm_{label}_head_302_empty",
                    not probs_h,
                    "; ".join(probs_h[:12]),
                    gate="G5",
                )

            # A token for the .strm file must not authorize the local playable file (and vice versa).
            st_x, rw_x, _ = plain.request(
                "GET", f"/api/v1/playback/files/{playable_fid}/stream?token={q}"
            )
            env_x = error_envelope_problems(rw_x, st_x)
            rec.check(
                "playback.strm_token_scoped_to_file_404",
                st_x == 404 and not env_x,
                f"status={st_x} env={env_x} body={rw_x[:200]!r}",
                gate="G5",
            )
    else:
        rec.skip("playback.strm_suite", "neither sessions nor external-link in scope", gate="G5")

    return rec.finish(json_out=args.json_out)


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
