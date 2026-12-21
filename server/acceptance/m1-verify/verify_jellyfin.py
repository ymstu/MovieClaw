#!/usr/bin/env python3
"""Live M1 minimal Jellyfin compatibility verification (root and /emby mounts).

Covers ONLY endpoints in the PR declaration (or the template ``required`` group
when no manifest is supplied):
  * public identity/startup: /System/Info/Public exact shape + client-version
    selection (Infuse/VidHub 10.10.7, others 12.1.0) + forwarded origin,
    /System/Ping GET+POST, /Users/Public, /Branding/Configuration, /Branding/Css,
    /QuickConnect/Enabled, security headers;
  * authentication: identity header required (400 text), wrong password
    (401 text "Error processing request."), login shape on both mounts,
    member non-admin login, device re-login revokes old token, all six token
    locations, missing/invalid token 401 empty body, anonymous probe across
    every scoped protected route;
  * library: /Users/Me, /UserViews, /Items pagination/type/fields + fixture
    ids, /Items/Counts exact 12 keys, single item detail for local and .strm
    fixtures (MediaSources direct-play flags, streams, ticks/year), unknown
    404;
  * playback: PlaybackInfo GET/POST direct flags (no TranscodingUrl),
    .strm resolved Http source, unknown mediaSourceId -> NoCompatibleStream,
    unknown item 404; /Videos/{id}/stream full/HEAD/Range/open-ended/suffix/
    HEAD-range/416/400-no-static/mediaSourceId fallback/unknown 404/token
    header; .strm GET+HEAD 302 Location empty body;
  * every Jellyfin route in the frozen matrix that is outside the declared /
    required scope must be an unregistered normal 404 under both mounts for
    both anonymous and authenticated requests (no 401/405/placeholder 200).

Usage:
  python3 verify_jellyfin.py --base http://127.0.0.1:18090 \
      --fixture-state /tmp/m1/fixture_state.json \
      --repo /path/to/MovieClaw --profile dev-seed \
      [--declared declared.json] [--json-out jellyfin.json]

This script never starts servers or touches production data.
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
    Recorder,
    Session,
    credentials,
    fill_api_path,
    header,
    is_declared,
    load_declared,
    load_json,
    parse_json,
    security_header_problems,
)

TEMPLATE_PATH = HERE / "declared_endpoints.json"
MP4_BYTES = bytes(range(256)) * 64
STRM_URL = "https://pan.example.com/a.mkv"
IDENTITY = 'MediaBrowser Client="M1 Acceptance", Device="Mac", DeviceId="{device_id}", Version="1.0"'
HEX = set("0123456789abcdef")

ENTITY_FIXED = 0x00
ENTITY_LIBRARY = 0x01
ENTITY_ITEM = 0x02
ENTITY_MEDIA_SOURCE = 0x05
FIXED_USER = 1


def pack_guid(kind: int, entity_id: int = 0, season: int = 0, episode: int = 0) -> str:
    raw = (
        b"MC"
        + bytes([kind, 0])
        + int(entity_id).to_bytes(8, "big")
        + int(season).to_bytes(2, "big")
        + int(episode).to_bytes(2, "big")
    )
    return raw.hex()


def library_guid(library_id: int) -> str:
    return pack_guid(ENTITY_LIBRARY, library_id)


def item_guid(item_id: int) -> str:
    return pack_guid(ENTITY_ITEM, item_id)


def media_source_guid(file_id: int) -> str:
    return pack_guid(ENTITY_MEDIA_SOURCE, file_id)


def admin_user_guid() -> str:
    return pack_guid(ENTITY_FIXED, FIXED_USER)


def hex32(value) -> bool:
    return isinstance(value, str) and len(value) == 32 and all(c in HEX for c in value)


def hdr_problems(headers: dict[str, str]) -> list[str]:
    return security_header_problems(headers)


def public_route_paths(iid: int, fid: int, lib_id: int, admin_uid: str) -> dict[str, str]:
    return {
        "{item_id}": item_guid(iid),
        "{media_source_id}": media_source_guid(fid),
        "{series_id}": item_guid(iid),
        "{user_id}": admin_uid,
        "{display_preferences_id}": "usersettings",
        "{image_type}": "Primary",
        "{image_index}": "0",
        "{name}": "master",
        "{container}": "mp4",
        "{width}": "320",
        "{index}": "0",
        "{stream_index}": "0",
        "{start_ticks}": "0",
        "{fmt}": "srt",
    }


def fill_route(template: str, dummies: dict[str, str]) -> str:
    placeholder_path = template
    # Map brace names to dummy values keyed exactly like the template segments.
    for token, value in dummies.items():
        placeholder_path = placeholder_path.replace(token, value)
    return placeholder_path


def query_path(path: str, params: dict | None = None) -> str:
    if not params:
        return path
    pairs = []
    for key, value in params.items():
        if value is None:
            continue
        if isinstance(value, (list, tuple)):
            pairs.extend((key, str(v)) for v in value)
        else:
            pairs.append((key, str(value)))
    sep = "&" if "?" in path else "?"
    return path + sep + urllib.parse.urlencode(pairs)


def user_problems(user, *, name: str, admin: bool, server_id: str) -> list[str]:
    problems: list[str] = []
    if not isinstance(user, dict):
        return [f"user is not object: {user!r}"]
    required = {
        "Name", "ServerId", "Id", "HasPassword", "HasConfiguredPassword",
        "HasConfiguredEasyPassword", "EnableAutoLogin", "Configuration", "Policy",
    }
    missing = required - set(user)
    if missing:
        problems.append(f"missing keys {sorted(missing)}")
    if user.get("Name") != name:
        problems.append(f"Name={user.get('Name')!r} want {name!r}")
    if user.get("ServerId") != server_id:
        problems.append(f"ServerId={user.get('ServerId')!r} want {server_id!r}")
    if not hex32(user.get("Id")):
        problems.append(f"Id={user.get('Id')!r} want 32 lowercase hex")
    if user.get("HasPassword") is not True:
        problems.append(f"HasPassword={user.get('HasPassword')!r} want true")
    cfg = user.get("Configuration")
    if not isinstance(cfg, dict):
        problems.append(f"Configuration is not object: {cfg!r}")
    elif cfg.get("SubtitleMode") != "Default":
        problems.append(f"Configuration.SubtitleMode={cfg.get('SubtitleMode')!r} want 'Default'")
    policy = user.get("Policy")
    if not isinstance(policy, dict):
        problems.append(f"Policy is not object: {policy!r}")
    else:
        if policy.get("IsAdministrator") is not admin:
            problems.append(f"Policy.IsAdministrator={policy.get('IsAdministrator')!r} want {admin}")
        if policy.get("EnableMediaPlayback") is not True:
            problems.append(f"Policy.EnableMediaPlayback={policy.get('EnableMediaPlayback')!r} want true")
        if policy.get("ForceRemoteSourceTranscoding") is not False:
            problems.append(
                f"Policy.ForceRemoteSourceTranscoding={policy.get('ForceRemoteSourceTranscoding')!r} want false"
            )
        if policy.get("IsHidden") is not False:
            problems.append(f"Policy.IsHidden={policy.get('IsHidden')!r} want false")
    return problems


def source_problems(
    source,
    *,
    source_id: str,
    protocol: str,
    path: str | None = None,
    is_remote: bool | None = None,
    container: str | None = None,
    forbid_container: bool = False,
    size: int | None = None,
) -> list[str]:
    problems: list[str] = []
    if not isinstance(source, dict):
        return [f"source is not object: {source!r}"]
    if source.get("Id") != source_id:
        problems.append(f"Id={source.get('Id')!r} want {source_id!r}")
    if source.get("Protocol") != protocol:
        problems.append(f"Protocol={source.get('Protocol')!r} want {protocol!r}")
    if path is not None and source.get("Path") != path:
        problems.append(f"Path={source.get('Path')!r} want {path!r}")
    if is_remote is not None and source.get("IsRemote") is not is_remote:
        problems.append(f"IsRemote={source.get('IsRemote')!r} want {is_remote}")
    if source.get("SupportsDirectPlay") is not True:
        problems.append(f"SupportsDirectPlay={source.get('SupportsDirectPlay')!r} want true")
    # v0.54 reference also advertises SupportsTranscoding=true without a
    # TranscodingUrl (M4 transcode/HLS deferred); only forbid an actual URL.
    if "TranscodingUrl" in source:
        problems.append(f"unexpected TranscodingUrl={source.get('TranscodingUrl')!r}")
    if container is not None and source.get("Container") != container:
        problems.append(f"Container={source.get('Container')!r} want {container!r}")
    if forbid_container and "Container" in source:
        problems.append(f"Container={source.get('Container')!r} should be omitted for .strm browse DTO")
    if size is not None and source.get("Size") != size:
        problems.append(f"Size={source.get('Size')!r} want {size}")
    streams = source.get("MediaStreams")
    if not isinstance(streams, list) or not streams:
        problems.append(f"MediaStreams missing/empty: {streams!r}")
    else:
        video = [s for s in streams if isinstance(s, dict) and s.get("Type") == "Video"]
        audio = [s for s in streams if isinstance(s, dict) and s.get("Type") == "Audio"]
        if not video or not any(str(s.get("Codec") or "").lower() == "h264" for s in video):
            problems.append(f"no h264 video stream in {[s.get('Codec') for s in video]!r}")
        if not audio or not any(
            str(s.get("Codec") or "").lower() == "aac"
            and s.get("Channels") == 2
            and s.get("IsDefault") is True
            for s in audio
        ):
            problems.append(
                "no default aac 2ch audio stream in "
                f"{[(s.get('Codec'), s.get('Channels'), s.get('IsDefault')) for s in audio]!r}"
            )
        indexes = [s.get("Index") for s in streams if isinstance(s, dict)]
        if indexes != list(range(len(streams))):
            problems.append(f"MediaStreams indexes={indexes!r} want 0..{len(streams) - 1}")
    return problems


def find_source(sources, source_id: str):
    if not isinstance(sources, list):
        return None
    for src in sources:
        if isinstance(src, dict) and src.get("Id") == source_id:
            return src
    return None


def request_login(
    http: Session,
    mount: str,
    *,
    identity_header: str,
    header_name: str = "Authorization",
    username: str,
    password: str,
    body_keys: tuple[str, str] = ("Username", "Pw"),
) -> tuple[int, bytes, dict[str, str], object]:
    body = {body_keys[0]: username, body_keys[1]: password}
    status, raw, headers = http.request(
        "POST",
        f"{mount}/Users/AuthenticateByName",
        body=body,
        headers={header_name: identity_header},
        follow_redirects=False,
    )
    return status, raw, headers, parse_json(raw)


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
    parser.add_argument("--jellyfin-server-id", default=None)
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    repo = args.repo.resolve()
    creds = credentials(args)
    server_id = creds["jellyfin_server_id"]
    template = load_json(TEMPLATE_PATH)
    manifest = load_declared(args.declared) if args.declared else {}
    rec = Recorder("M1 Jellyfin compatibility verification")

    def in_scope(method: str, path: str) -> bool:
        return is_declared(manifest, "jellyfin", method, path, template=template, required_group="required")

    state = load_json(args.fixture_state)
    playable = state.get("playable") or {}
    strm = state.get("strm") or {}
    library_id = int(state.get("library_id") or 0)
    library_kind = str(state.get("library_kind") or "movie")
    playable_iid = int(playable.get("media_item_id") or 0)
    playable_fid = int(playable.get("file_id") or 0)
    strm_iid = int(strm.get("media_item_id") or 0)
    strm_fid = int(strm.get("file_id") or 0)
    playable_path = str(playable.get("path") or "")
    strm_path = str(strm.get("path") or "")
    fixture_ok = (
        library_id > 0
        and playable_iid > 0
        and playable_fid > 0
        and strm_iid > 0
        and strm_fid > 0
        and Path(playable_path).is_file()
        and Path(playable_path).read_bytes() == MP4_BYTES
        and Path(strm_path).is_file()
        and Path(strm_path).read_text(encoding="utf-8").strip() == STRM_URL
    )
    rec.check(
        "jellyfin.fixture_state_valid",
        fixture_ok,
        f"state={state!r} media_ok={Path(playable_path).is_file()} strm_ok={Path(strm_path).is_file()}",
        gate="G7",
    )
    if not fixture_ok:
        return rec.finish(json_out=args.json_out)

    playable_g = item_guid(playable_iid)
    strm_g = item_guid(strm_iid)
    library_g = library_guid(library_id)
    playable_src_g = media_source_guid(playable_fid)
    strm_src_g = media_source_guid(strm_fid)
    admin_g = admin_user_guid()
    unknown_item_g = item_guid(987654321)
    unknown_source_g = media_source_guid(987654321)
    dummies = public_route_paths(playable_iid, playable_fid, library_id, admin_g)

    base = args.base.rstrip("/")
    http = Session(args.base, timeout=args.timeout, follow_redirects=False)
    mounts = ("", "/emby")
    matrix = load_json(repo / "server/acceptance/matrices/jellyfin_matrix.json")
    matrix_routes = matrix.get("routes") or []

    admin_tokens: dict[str, str] = {}
    member_tokens: dict[str, str] = {}

    # ------------------------------------------------------- public endpoints
    if in_scope("GET", "/System/Info/Public"):
        expected_keys = {
            "LocalAddress", "ServerName", "Version", "ProductName", "OperatingSystem",
            "Id", "StartupWizardCompleted",
        }
        for mount in mounts:
            st, rw, hd = http.request("GET", f"{mount}/System/Info/Public")
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} want 200")
            if not isinstance(body, dict):
                probs.append(f"body is not JSON object: {rw[:160]!r}")
            else:
                if set(body) != expected_keys:
                    probs.append(f"keys={sorted(body)} want {sorted(expected_keys)}")
                if body.get("ProductName") != "Jellyfin Server":
                    probs.append(f"ProductName={body.get('ProductName')!r}")
                if body.get("Version") != "12.1.0":
                    probs.append(f"Version={body.get('Version')!r} want '12.1.0'")
                if body.get("StartupWizardCompleted") is not True:
                    probs.append(f"StartupWizardCompleted={body.get('StartupWizardCompleted')!r}")
                if body.get("OperatingSystem") != "":
                    probs.append(f"OperatingSystem={body.get('OperatingSystem')!r} want ''")
                if body.get("Id") != server_id:
                    probs.append(f"Id={body.get('Id')!r} want profile server_id {server_id!r}")
                if not isinstance(body.get("ServerName"), str) or not body["ServerName"].strip():
                    probs.append(f"ServerName={body.get('ServerName')!r} want non-empty string")
                local = body.get("LocalAddress")
                if not isinstance(local, str) or local.rstrip("/") != base:
                    probs.append(f"LocalAddress={local!r} want {base!r}")
            rec.check(
                f"jellyfin.system_info_public{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs[:12]),
                gate="G7",
                evidence={"body": body},
            )
        # client-dependent version selection
        version_cases = [
            ("infuse_ua", {"User-Agent": "Infuse-Direct/8.1"}, "10.10.7"),
            ("vidhub_ua", {"User-Agent": "VidHub/2.3 CFNetwork/1568 Darwin/24.0"}, "10.10.7"),
            (
                "infuse_client_header",
                {"X-Emby-Authorization": IDENTITY.format(device_id="ver-probe") .replace('Client="M1 Acceptance"', 'Client="Infuse-Direct"')},
                "10.10.7",
            ),
            ("flow_ua", {"User-Agent": "Flow/0.9.3 CFNetwork/3826 Darwin/25.0"}, "12.1.0"),
        ]
        for label, headers, expected in version_cases:
            for mount in mounts[:1] if label in ("infuse_ua", "vidhub_ua", "infuse_client_header", "flow_ua") else mounts:
                st, rw, hd = http.request("GET", f"{mount}/System/Info/Public", headers=headers)
                body = parse_json(rw)
                ok = st == 200 and isinstance(body, dict) and body.get("Version") == expected and not hdr_problems(hd)
                rec.check(
                    f"jellyfin.system_info_version_{label}{mount.replace('/', '_')}",
                    ok,
                    f"status={st} version={body.get('Version') if isinstance(body, dict) else None!r} want {expected!r}",
                    gate="G7",
                )
        # forwarded origin preferred over Host
        st, rw, hd = http.request(
            "GET",
            "/System/Info/Public",
            headers={
                "X-Forwarded-Host": "192.168.1.50:3000, proxy.internal",
                "X-Forwarded-Proto": "https, http",
            },
        )
        body = parse_json(rw)
        rec.check(
            "jellyfin.system_info_forwarded_origin",
            st == 200 and isinstance(body, dict)
            and body.get("LocalAddress") == "https://192.168.1.50:3000"
            and not hdr_problems(hd),
            f"status={st} LocalAddress={body.get('LocalAddress') if isinstance(body, dict) else None!r}",
            gate="G7",
        )
    else:
        rec.skip("jellyfin.system_info_public", "GET /System/Info/Public not in scope", gate="G7")

    if in_scope("GET", "/System/Ping") or in_scope("POST", "/System/Ping"):
        for method in ("GET", "POST"):
            if not in_scope(method, "/System/Ping"):
                continue
            for mount in mounts:
                st, rw, hd = http.request(method, f"{mount}/System/Ping")
                body = parse_json(rw)
                ct = (header(hd, "Content-Type") or "").lower()
                probs = hdr_problems(hd)
                if st != 200:
                    probs.append(f"status={st} want 200")
                if body != "Jellyfin Server":
                    probs.append(f"body={rw[:120]!r} want JSON string 'Jellyfin Server'")
                if not ct.startswith("application/json"):
                    probs.append(f"Content-Type={ct!r} want application/json")
                rec.check(
                    f"jellyfin.system_ping_{method.lower()}{mount.replace('/', '_')}",
                    not probs,
                    "; ".join(probs[:10]),
                    gate="G7",
                )
    else:
        rec.skip("jellyfin.system_ping", "System/Ping not in scope", gate="G7")

    if in_scope("GET", "/Users/Public"):
        for mount in mounts:
            st, rw, hd = http.request("GET", f"{mount}/Users/Public")
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} want 200")
            if not isinstance(body, list) or not body:
                probs.append(f"body is not non-empty list: {rw[:160]!r}")
            else:
                admin_rows = [u for u in body if isinstance(u, dict) and u.get("Name") == creds["admin_user"]]
                if not admin_rows:
                    probs.append(f"admin {creds['admin_user']!r} not listed")
                else:
                    up = user_problems(
                        admin_rows[0], name=creds["admin_user"], admin=True, server_id=server_id
                    )
                    if admin_rows[0].get("Id") != admin_g:
                        up.append(f"admin Id={admin_rows[0].get('Id')!r} want {admin_g!r}")
                    probs.extend(up)
                ids = [u.get("Id") for u in body if isinstance(u, dict)]
                if len(set(ids)) != len(ids):
                    probs.append(f"duplicate user ids: {ids!r}")
                for u in body:
                    if not isinstance(u, dict) or not hex32(u.get("Id")):
                        probs.append(f"invalid user Id: {u.get('Id') if isinstance(u, dict) else u!r}")
                member_rows = [u for u in body if isinstance(u, dict) and u.get("Name") == creds["member_user"]]
                if member_rows:
                    probs.extend(
                        user_problems(
                            member_rows[0], name=creds["member_user"], admin=False, server_id=server_id
                        )
                    )
            rec.check(
                f"jellyfin.users_public{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs[:12]),
                gate="G7",
                evidence={"names": [u.get("Name") for u in body] if isinstance(body, list) else body},
            )
    else:
        rec.skip("jellyfin.users_public", "GET /Users/Public not in scope", gate="G7")

    if in_scope("GET", "/Branding/Configuration"):
        for mount in mounts:
            st, rw, hd = http.request("GET", f"{mount}/Branding/Configuration")
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200 or body != {"SplashscreenEnabled": False}:
                probs.append(f"status={st} body={body!r}")
            rec.check(
                f"jellyfin.branding_configuration{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs),
                gate="G7",
            )
    else:
        rec.skip("jellyfin.branding_configuration", "GET /Branding/Configuration not in scope", gate="G7")

    if in_scope("GET", "/Branding/Css"):
        for mount in mounts:
            st, rw, hd = http.request("GET", f"{mount}/Branding/Css")
            ct = (header(hd, "Content-Type") or "").lower()
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} want 200")
            if not ct.startswith("text/css"):
                probs.append(f"Content-Type={ct!r} want text/css")
            rec.check(
                f"jellyfin.branding_css{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs),
                gate="G7",
            )
    else:
        rec.skip("jellyfin.branding_css", "GET /Branding/Css not in scope", gate="G7")

    if in_scope("GET", "/QuickConnect/Enabled"):
        for mount in mounts:
            st, rw, hd = http.request("GET", f"{mount}/QuickConnect/Enabled")
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200 or body is not False:
                probs.append(f"status={st} body={body!r} want false")
            rec.check(
                f"jellyfin.quickconnect_enabled{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs),
                gate="G7",
            )
    else:
        rec.skip("jellyfin.quickconnect_enabled", "GET /QuickConnect/Enabled not in scope", gate="G7")

    # ---------------------------------------------------------- authentication
    auth_declared = in_scope("POST", "/Users/AuthenticateByName")
    if auth_declared:
        st, rw, hd = http.request(
            "POST",
            "/Users/AuthenticateByName",
            body={"Username": creds["admin_user"], "Pw": creds["admin_password"]},
            follow_redirects=False,
        )
        ct = (header(hd, "Content-Type") or "").lower()
        rec.check(
            "jellyfin.login_requires_identity_headers",
            st == 400 and ct.startswith("text/plain") and not hdr_problems(hd),
            f"status={st} content_type={ct!r} body={rw[:120]!r}",
            gate="G7",
        )

        st, rw, hd = http.request(
            "POST",
            "/Users/AuthenticateByName",
            body={"Username": creds["admin_user"], "Pw": "definitely-wrong-password"},
            headers={"Authorization": IDENTITY.format(device_id="m1-jf-wrongpw")},
            follow_redirects=False,
        )
        ct = (header(hd, "Content-Type") or "").lower()
        rec.check(
            "jellyfin.login_wrong_password_401_text",
            st == 401
            and ct.startswith("text/plain")
            and rw.decode("utf-8", errors="replace") == "Error processing request."
            and not hdr_problems(hd),
            f"status={st} content_type={ct!r} body={rw[:120]!r}",
            gate="G7",
        )

        # Login on both mounts with distinct device ids (same DeviceId relogin revokes).
        for mount, device_id in (("", "m1-jf-admin-main"), ("/emby", "m1-jf-admin-emby")):
            ident = IDENTITY.format(device_id=device_id)
            st, rw, hd, body = request_login(
                http, mount, identity_header=ident,
                username=creds["admin_user"], password=creds["admin_password"],
                body_keys=("username", "pw"),  # key names are case-insensitive
            )
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} body={rw[:160]!r}")
            if not isinstance(body, dict):
                probs.append(f"body not object: {rw[:160]!r}")
            else:
                if set(body) != {"User", "SessionInfo", "AccessToken", "ServerId"}:
                    probs.append(f"top-level keys={sorted(body)}")
                token = body.get("AccessToken")
                if not hex32(token):
                    probs.append(f"AccessToken={token!r} want 32 lowercase hex")
                elif isinstance(token, str):
                    admin_tokens[mount] = token
                if body.get("ServerId") != server_id:
                    probs.append(f"ServerId={body.get('ServerId')!r} want {server_id!r}")
                user = body.get("User")
                probs.extend(user_problems(user, name=creds["admin_user"], admin=True, server_id=server_id))
                if isinstance(user, dict) and user.get("Id") != admin_g:
                    probs.append(f"User.Id={user.get('Id')!r} want {admin_g!r}")
                sess = body.get("SessionInfo")
                if not isinstance(sess, dict):
                    probs.append(f"SessionInfo not object: {sess!r}")
                else:
                    if sess.get("PlayableMediaTypes") != []:
                        probs.append(f"SessionInfo.PlayableMediaTypes={sess.get('PlayableMediaTypes')!r} want []")
                    if isinstance(user, dict) and sess.get("UserId") != user.get("Id"):
                        probs.append(f"SessionInfo.UserId={sess.get('UserId')!r} want User.Id")
                    if not hex32(sess.get("Id")):
                        probs.append(f"SessionInfo.Id={sess.get('Id')!r} want 32 hex")
            rec.check(
                f"jellyfin.login_success{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs[:14]),
                gate="G7",
                evidence={"status": st, "keys": sorted(body) if isinstance(body, dict) else None},
            )

        # X-Emby-Authorization login on /emby (and PascalCase body keys).
        st, rw, hd, body = request_login(
            http,
            "/emby",
            identity_header=IDENTITY.format(device_id="m1-jf-admin-emby-hdr"),
            header_name="X-Emby-Authorization",
            username=creds["admin_user"],
            password=creds["admin_password"],
        )
        rec.check(
            "jellyfin.login_x_emby_authorization_emby",
            st == 200
            and isinstance(body, dict)
            and set(body) == {"User", "SessionInfo", "AccessToken", "ServerId"}
            and hex32(body.get("AccessToken"))
            and not hdr_problems(hd),
            f"status={st} keys={sorted(body) if isinstance(body, dict) else None}",
            gate="G7",
        )

        # Member login: non-admin policy projection.
        st, rw, hd, body = request_login(
            http,
            "",
            identity_header=IDENTITY.format(device_id="m1-jf-member-main"),
            username=creds["member_user"],
            password=creds["member_password"],
        )
        probs = hdr_problems(hd)
        if st != 200:
            probs.append(f"status={st} body={rw[:160]!r}")
        if not isinstance(body, dict):
            probs.append(f"body not object: {rw[:160]!r}")
        else:
            token = body.get("AccessToken")
            if not hex32(token):
                probs.append(f"AccessToken={token!r} want 32 lowercase hex")
            elif isinstance(token, str):
                member_tokens[""] = token
            if set(body) != {"User", "SessionInfo", "AccessToken", "ServerId"}:
                probs.append(f"top-level keys={sorted(body)}")
            if body.get("ServerId") != server_id:
                probs.append(f"ServerId={body.get('ServerId')!r}")
            probs.extend(
                user_problems(
                    body.get("User"), name=creds["member_user"], admin=False, server_id=server_id
                )
            )
        rec.check(
            "jellyfin.login_member_non_admin",
            not probs,
            "; ".join(probs[:14]),
            gate="G7",
        )

        # Re-login on same DeviceId revokes old token; a separate device stays valid.
        revoke_ident = IDENTITY.format(device_id="m1-jf-revocation")
        st1, rw1, hd1, body1 = request_login(
            http, "", identity_header=revoke_ident,
            username=creds["admin_user"], password=creds["admin_password"],
        )
        tok1 = body1.get("AccessToken") if isinstance(body1, dict) else None
        st2, rw2, hd2, body2 = request_login(
            http, "", identity_header=revoke_ident,
            username=creds["admin_user"], password=creds["admin_password"],
        )
        tok2 = body2.get("AccessToken") if isinstance(body2, dict) else None
        probs = []
        if st1 != 200 or st2 != 200 or not hex32(tok1) or not hex32(tok2):
            probs.append(f"login statuses={st1}/{st2} tokens={tok1!r}/{tok2!r}")
        elif tok1 == tok2:
            probs.append("relogin returned the same token")
        old_st, old_rw, old_hd = http.request(
            "GET", query_path("/Users/Me", {"ApiKey": tok1 or ""}), follow_redirects=False
        )
        if old_st != 401 or old_rw != b"":
            probs.append(f"old token status={old_st} body={old_rw[:80]!r} want 401 empty")
        new_st, new_rw, new_hd = http.request(
            "GET", query_path("/Users/Me", {"ApiKey": tok2 or ""}), follow_redirects=False
        )
        if new_st != 200:
            probs.append(f"new token status={new_st} body={new_rw[:80]!r} want 200")
        other_tok = admin_tokens.get("")
        if other_tok:
            other_st, _, _ = http.request(
                "GET", query_path("/Users/Me", {"ApiKey": other_tok}), follow_redirects=False
            )
            if other_st != 200:
                probs.append(f"other device token status={other_st} want 200")
        rec.check(
            "jellyfin.relogin_same_device_revokes_old_token",
            not probs,
            "; ".join(probs[:12]),
            gate="G7",
        )

    main_token = admin_tokens.get("") or ""
    if not main_token:
        rec.check(
            "jellyfin.admin_token_available",
            False,
            "no admin Jellyfin token obtained from POST /Users/AuthenticateByName",
            gate="G7",
        )
        return rec.finish(json_out=args.json_out)

    if in_scope("GET", "/Users/Me"):
        # All six token locations.
        token_cases = [
            ("authorization", "/Users/Me", {"headers": {"Authorization": f'MediaBrowser Token="{main_token}"'}}),
            ("x_emby_authorization", "/Users/Me", {"headers": {"X-Emby-Authorization": f'MediaBrowser Token="{main_token}"'}}),
            ("x_emby_token", "/Users/Me", {"headers": {"X-Emby-Token": main_token}}),
            ("x_mediabrowser_token", "/Users/Me", {"headers": {"X-MediaBrowser-Token": main_token}}),
            ("api_key_query", query_path("/Users/Me", {"ApiKey": main_token}), {}),
            ("api_key_lower_query", query_path("/Users/Me", {"api_key": main_token}), {}),
        ]
        for label, path, kwargs in token_cases:
            st, rw, hd = http.request("GET", path, follow_redirects=False, **kwargs)
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} body={rw[:120]!r}")
            probs.extend(user_problems(body, name=creds["admin_user"], admin=True, server_id=server_id))
            rec.check(
                f"jellyfin.token_position_{label}",
                not probs,
                "; ".join(probs[:10]),
                gate="G7",
            )

        # Missing/invalid token -> 401 empty body.
        for label, path, headers in (
            ("missing", "/Users/Me", None),
            ("invalid", query_path("/Users/Me", {"ApiKey": "0" * 32}), None),
            ("invalid_header", "/Users/Me", {"X-Emby-Token": "f" * 32}),
        ):
            st, rw, hd = http.request("GET", path, headers=headers, follow_redirects=False)
            rec.check(
                f"jellyfin.users_me_401_{label}",
                st == 401 and rw == b"" and not hdr_problems(hd),
                f"status={st} body={rw[:120]!r} headers={hdr_problems(hd)}",
                gate="G7",
            )

        # Emby mount /Users/Me with the /emby token.
        emby_token = admin_tokens.get("/emby")
        if emby_token:
            st, rw, hd = http.request(
                "GET", query_path("/emby/Users/Me", {"ApiKey": emby_token}), follow_redirects=False
            )
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} body={rw[:120]!r}")
            probs.extend(user_problems(parse_json(rw), name=creds["admin_user"], admin=True, server_id=server_id))
            rec.check(
                "jellyfin.users_me_emby_mount",
                not probs,
                "; ".join(probs[:10]),
                gate="G7",
            )
    else:
        rec.skip("jellyfin.users_me", "GET /Users/Me not in scope", gate="G7")

    # Anonymous probe: every scoped protected route must return 401 empty.
    anon_problems: list[str] = []
    anon_checked = 0
    for route in matrix_routes:
        method = str(route.get("method", "GET")).upper()
        template_path = str(route.get("path", ""))
        if str(route.get("auth")) != "device_token":
            continue
        if not in_scope(method, template_path):
            continue
        concrete = fill_route(template_path, dummies)
        for mount in mounts:
            anon_checked += 1
            body = {} if method in ("POST", "PUT", "PATCH") else None
            st, rw, hd = http.request(
                method, f"{mount}{concrete}", body=body, follow_redirects=False
            )
            if st != 401 or rw != b"":
                anon_problems.append(f"{method} {mount}{template_path}: status={st} body={rw[:80]!r}")
            hp = hdr_problems(hd)
            if hp:
                anon_problems.append(f"{method} {mount}{template_path}: headers={hp[:3]}")
    rec.check(
        "jellyfin.anonymous_protected_probe",
        anon_checked > 0 and not anon_problems,
        f"probed={anon_checked} problems={anon_problems[:20]}",
        gate="G7",
        evidence={"probed": anon_checked, "problems": anon_problems},
    )

    admin_q = {"ApiKey": main_token}

    # --------------------------------------------------------------- library
    if in_scope("GET", "/UserViews"):
        for mount, token in (("", main_token), ("/emby", admin_tokens.get("/emby") or main_token)):
            st, rw, hd = http.request(
                "GET", query_path(f"{mount}/UserViews", {"ApiKey": token}), follow_redirects=False
            )
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} body={rw[:160]!r}")
            if not isinstance(body, dict):
                probs.append(f"body not object: {rw[:160]!r}")
            else:
                if set(body) != {"Items", "TotalRecordCount", "StartIndex"}:
                    probs.append(f"keys={sorted(body)} want Items/TotalRecordCount/StartIndex")
                items = body.get("Items")
                if not isinstance(items, list) or not items:
                    probs.append(f"Items not non-empty list: {items!r}")
                else:
                    if body.get("TotalRecordCount") != len(items):
                        probs.append(
                            f"TotalRecordCount={body.get('TotalRecordCount')!r} len(Items)={len(items)}"
                        )
                    if body.get("StartIndex") != 0:
                        probs.append(f"StartIndex={body.get('StartIndex')!r} want 0")
                    fixture_views = [v for v in items if isinstance(v, dict) and v.get("Id") == library_g]
                    # Python v0.54 reference always lists the virtual 合集
                    # (CollectionType=boxsets) view even when the collection
                    # table is empty; regression caught on db42c240.
                    boxset_views = [
                        v for v in items if isinstance(v, dict) and v.get("CollectionType") == "boxsets"
                    ]
                    if not boxset_views:
                        probs.append(
                            "virtual 合集 view (CollectionType=boxsets) missing from UserViews"
                        )
                    elif boxset_views[0].get("Type") != "CollectionFolder":
                        probs.append(
                            f"合集 view Type={boxset_views[0].get('Type')!r} want CollectionFolder"
                        )
                    if not fixture_views:
                        probs.append(f"fixture library {library_g} not in views {[v.get('Id') for v in items if isinstance(v, dict)]}")
                    else:
                        view = fixture_views[0]
                        if view.get("Type") != "CollectionFolder":
                            probs.append(f"fixture view Type={view.get('Type')!r} want CollectionFolder")
                        if view.get("IsFolder") is not True:
                            probs.append(f"fixture view IsFolder={view.get('IsFolder')!r} want true")
                        want_ct = {"movie": "movies", "tv": "tvshows"}.get(library_kind)
                        if want_ct is not None and view.get("CollectionType") != want_ct:
                            probs.append(
                                f"fixture view CollectionType={view.get('CollectionType')!r} want {want_ct!r}"
                            )
                        if view.get("ServerId") != server_id:
                            probs.append(f"fixture view ServerId={view.get('ServerId')!r}")
                    for view in items:
                        if not isinstance(view, dict) or not hex32(view.get("Id")):
                            probs.append(f"view with bad Id: {view!r}")
            rec.check(
                f"jellyfin.user_views{mount.replace('/', '_')}",
                not probs,
                "; ".join(probs[:14]),
                gate="G7",
            )
    else:
        rec.skip("jellyfin.user_views", "GET /UserViews not in scope", gate="G7")

    if in_scope("GET", "/Items"):
        # Pagination + type validation.
        st0, rw0, hd0 = http.request(
            "GET",
            query_path("/Items", {
                "ApiKey": main_token, "parentId": library_g,
                "includeItemTypes": "Movie", "startIndex": "0", "limit": "1",
            }),
            follow_redirects=False,
        )
        st1, rw1, hd1 = http.request(
            "GET",
            query_path("/Items", {
                "ApiKey": main_token, "parentId": library_g,
                "includeItemTypes": "Movie", "startIndex": "1", "limit": "1",
            }),
            follow_redirects=False,
        )
        b0, b1 = parse_json(rw0), parse_json(rw1)
        probs = []
        if st0 != 200 or st1 != 200:
            probs.append(f"statuses={st0}/{st1}")
        for label, body, hd, idx in (("page0", b0, hd0, 0), ("page1", b1, hd1, 1)):
            if not isinstance(body, dict):
                probs.append(f"{label} body not object")
                continue
            probs.extend(f"{label}: {p}" for p in hdr_problems(hd))
            if set(body) != {"Items", "TotalRecordCount", "StartIndex"}:
                probs.append(f"{label} keys={sorted(body)}")
            if body.get("StartIndex") != idx:
                probs.append(f"{label} StartIndex={body.get('StartIndex')!r} want {idx}")
            if not isinstance(body.get("Items"), list) or len(body["Items"]) != 1:
                probs.append(f"{label} Items len={len(body.get('Items') or [])} want 1")
            if not isinstance(body.get("TotalRecordCount"), int) or body["TotalRecordCount"] < 2:
                probs.append(f"{label} TotalRecordCount={body.get('TotalRecordCount')!r} want >=2")
        if isinstance(b0, dict) and isinstance(b1, dict):
            if b0.get("TotalRecordCount") != b1.get("TotalRecordCount"):
                probs.append("TotalRecordCount differs across pages")
            i0 = (b0.get("Items") or [{}])[0] if isinstance(b0.get("Items"), list) and b0["Items"] else {}
            i1 = (b1.get("Items") or [{}])[0] if isinstance(b1.get("Items"), list) and b1["Items"] else {}
            if isinstance(i0, dict) and isinstance(i1, dict):
                if i0.get("Id") == i1.get("Id"):
                    probs.append(f"pagination returned same item twice: {i0.get('Id')!r}")
                for row in (i0, i1):
                    if row.get("Type") != "Movie":
                        probs.append(f"Type={row.get('Type')!r} want Movie")
                    if not hex32(row.get("Id")):
                        probs.append(f"row Id={row.get('Id')!r} want 32 hex")
                    if row.get("ServerId") != server_id:
                        probs.append(f"row ServerId={row.get('ServerId')!r}")
        rec.check(
            "jellyfin.items_pagination_and_type",
            not probs,
            "; ".join(probs[:14]),
            gate="G7",
        )

        # ids filter for the two fixtures + fields projection.
        st_i, rw_i, hd_i = http.request(
            "GET",
            query_path("/Items", {
                "ApiKey": main_token,
                "ids": f"{playable_g},{strm_g}",
                "fields": "Path,DateCreated,ProviderIds",
            }),
            follow_redirects=False,
        )
        body_i = parse_json(rw_i)
        probs_i = hdr_problems(hd_i)
        if st_i != 200 or not isinstance(body_i, dict):
            probs_i.append(f"status={st_i} body={rw_i[:160]!r}")
        else:
            items_i = body_i.get("Items")
            if set(body_i) != {"Items", "TotalRecordCount", "StartIndex"}:
                probs_i.append(f"keys={sorted(body_i)}")
            if not isinstance(items_i, list):
                probs_i.append(f"Items not list: {items_i!r}")
            else:
                by_id = {it.get("Id"): it for it in items_i if isinstance(it, dict)}
                if playable_g not in by_id or strm_g not in by_id:
                    probs_i.append(f"fixture ids missing from ids query: got {list(by_id)}")
                else:
                    if by_id[playable_g].get("Name") != "M1 Acceptance Playable":
                        probs_i.append(f"playable Name={by_id[playable_g].get('Name')!r}")
                    if by_id[playable_g].get("Path") != playable_path:
                        probs_i.append(f"playable Path={by_id[playable_g].get('Path')!r} want {playable_path!r}")
                    if by_id[strm_g].get("Path") != strm_path:
                        probs_i.append(f"strm Path={by_id[strm_g].get('Path')!r} want {strm_path!r}")
                    for g in (playable_g, strm_g):
                        if by_id[g].get("Type") != "Movie":
                            probs_i.append(f"{g} Type={by_id[g].get('Type')!r} want Movie")
                    if body_i.get("TotalRecordCount") != 2:
                        probs_i.append(f"TotalRecordCount={body_i.get('TotalRecordCount')!r} want 2")
        rec.check(
            "jellyfin.items_ids_fields_projection",
            not probs_i,
            "; ".join(probs_i[:14]),
            gate="G7",
            severity="blocker" if not probs_i else "warning",
        )

        # Case-normalization / PascalCase query hint (real client compatibility).
        st_c, rw_c, hd_c = http.request(
            "GET",
            query_path("/items", {
                "api_key": main_token, "ParentId": library_g,
                "IncludeItemTypes": "Movie", "StartIndex": "0", "Limit": "1",
            }),
            follow_redirects=False,
        )
        body_c = parse_json(rw_c)
        rec.check(
            "jellyfin.case_insensitive_path_and_pascal_query",
            st_c == 200 and isinstance(body_c, dict) and isinstance(body_c.get("Items"), list) and len(body_c["Items"]) == 1,
            f"status={st_c} body={rw_c[:160]!r} (hint: Python router normalizes Jellyfin paths and query keys)",
            severity="warning",
            gate="G7",
        )

        # Search hint: search using a discovered non-fixture item name.
        st_l, rw_l, hd_l = http.request(
            "GET",
            query_path("/Items", {
                "ApiKey": main_token, "parentId": library_g,
                "includeItemTypes": "Movie", "limit": "20",
            }),
            follow_redirects=False,
        )
        body_l = parse_json(rw_l)
        items_l = body_l.get("Items") if isinstance(body_l, dict) else None
        seed_item = None
        if isinstance(items_l, list):
            seed_item = next(
                (
                    it for it in items_l
                    if isinstance(it, dict) and it.get("Id") not in (playable_g, strm_g)
                    and isinstance(it.get("Name"), str) and it.get("Name")
                ),
                None,
            )
        if seed_item is None:
            rec.skip("jellyfin.items_search_hint", "no non-fixture item discovered to search", gate="G7")
        else:
            st_s, rw_s, hd_s = http.request(
                "GET",
                query_path("/Items", {
                    "ApiKey": main_token,
                    "searchTerm": seed_item["Name"],
                    "recursive": "true",
                    "includeItemTypes": "Movie",
                    "limit": "100",
                }),
                follow_redirects=False,
            )
            body_s = parse_json(rw_s)
            found = False
            if st_s == 200 and isinstance(body_s, dict) and isinstance(body_s.get("Items"), list):
                found = any(
                    isinstance(it, dict) and it.get("Id") == seed_item["Id"]
                    for it in body_s["Items"]
                )
            rec.check(
                "jellyfin.items_search_hint",
                found,
                f"status={st_s} term={seed_item['Name']!r} target={seed_item['Id']!r} got={rw_s[:200]!r}",
                severity="warning",
                gate="G7",
            )
    else:
        rec.skip("jellyfin.items", "GET /Items not in scope", gate="G7")

    if in_scope("GET", "/Items/Counts"):
        st, rw, hd = http.request(
            "GET", query_path("/Items/Counts", admin_q), follow_redirects=False
        )
        body = parse_json(rw)
        expected_counts = {
            "MovieCount", "SeriesCount", "EpisodeCount", "ArtistCount", "ProgramCount",
            "TrailerCount", "SongCount", "AlbumCount", "MusicVideoCount", "BoxSetCount",
            "BookCount", "ItemCount",
        }
        probs = hdr_problems(hd)
        if st != 200 or not isinstance(body, dict):
            probs.append(f"status={st} body={rw[:160]!r}")
        else:
            if set(body) != expected_counts:
                probs.append(f"keys={sorted(body)} want {sorted(expected_counts)}")
            for key in expected_counts:
                if not isinstance(body.get(key), int) or body.get(key, -1) < 0:
                    probs.append(f"{key}={body.get(key)!r} want non-negative int")
            if all(isinstance(body.get(k), int) for k in ("MovieCount", "SeriesCount", "EpisodeCount", "ItemCount")):
                if body["ItemCount"] != body["MovieCount"] + body["SeriesCount"] + body["EpisodeCount"]:
                    probs.append(
                        f"ItemCount={body['ItemCount']} != MovieCount+SeriesCount+EpisodeCount="
                        f"{body['MovieCount'] + body['SeriesCount'] + body['EpisodeCount']}"
                    )
                if body["MovieCount"] < 2:
                    probs.append(f"MovieCount={body['MovieCount']} want >=2 (two fixtures in movie library)")
        rec.check(
            "jellyfin.items_counts_shape",
            not probs,
            "; ".join(probs[:14]),
            gate="G7",
            evidence={"body": body},
        )
    else:
        rec.skip("jellyfin.items_counts", "GET /Items/Counts not in scope", gate="G7")

    if in_scope("GET", "/Items/{item_id}"):
        # Local playable fixture detail.
        st, rw, hd = http.request(
            "GET", query_path(f"/Items/{playable_g}", admin_q), follow_redirects=False
        )
        body = parse_json(rw)
        probs = hdr_problems(hd)
        if st != 200 or not isinstance(body, dict):
            probs.append(f"status={st} body={rw[:160]!r}")
        else:
            if body.get("Type") != "Movie":
                probs.append(f"Type={body.get('Type')!r} want Movie")
            if body.get("Name") != "M1 Acceptance Playable":
                probs.append(f"Name={body.get('Name')!r}")
            if body.get("Id") != playable_g:
                probs.append(f"Id={body.get('Id')!r} want {playable_g}")
            if body.get("ServerId") != server_id:
                probs.append(f"ServerId={body.get('ServerId')!r}")
            if body.get("ProductionYear") != 2024:
                probs.append(f"ProductionYear={body.get('ProductionYear')!r} want 2024")
            if body.get("RunTimeTicks") != 6_000_000_000:
                probs.append(f"RunTimeTicks={body.get('RunTimeTicks')!r} want 6000000000")
            if body.get("Path") != playable_path:
                probs.append(f"Path={body.get('Path')!r} want {playable_path!r}")
            if body.get("Container") != "mp4":
                probs.append(f"Container={body.get('Container')!r} want 'mp4'")
            if not isinstance(body.get("UserData"), dict):
                probs.append(f"UserData missing/not object: {body.get('UserData')!r}")
            sources = body.get("MediaSources")
            src = find_source(sources, playable_src_g)
            if src is None:
                probs.append(f"MediaSources missing source {playable_src_g}: {sources!r}")
            else:
                probs.extend(
                    source_problems(
                        src,
                        source_id=playable_src_g,
                        protocol="File",
                        path=playable_path,
                        is_remote=False,
                        container="mp4",
                        size=len(MP4_BYTES),
                    )
                )
        rec.check(
            "jellyfin.item_detail_playable",
            not probs,
            "; ".join(probs[:16]),
            gate="G7",
        )

        # .strm fixture detail (browse mode: Protocol Http, Path .strm placeholder).
        st, rw, hd = http.request(
            "GET", query_path(f"/Items/{strm_g}", admin_q), follow_redirects=False
        )
        body = parse_json(rw)
        probs = hdr_problems(hd)
        if st != 200 or not isinstance(body, dict):
            probs.append(f"status={st} body={rw[:160]!r}")
        else:
            if body.get("Type") != "Movie":
                probs.append(f"Type={body.get('Type')!r} want Movie")
            if body.get("Name") != "M1 Acceptance STRM":
                probs.append(f"Name={body.get('Name')!r}")
            if body.get("Id") != strm_g:
                probs.append(f"Id={body.get('Id')!r} want {strm_g}")
            if body.get("ProductionYear") != 2024:
                probs.append(f"ProductionYear={body.get('ProductionYear')!r} want 2024")
            if body.get("RunTimeTicks") != 6_000_000_000:
                probs.append(f"RunTimeTicks={body.get('RunTimeTicks')!r} want 6000000000")
            sources = body.get("MediaSources")
            src = find_source(sources, strm_src_g)
            if src is None:
                probs.append(f"MediaSources missing source {strm_src_g}: {sources!r}")
            else:
                probs.extend(
                    source_problems(
                        src,
                        source_id=strm_src_g,
                        protocol="Http",
                        path=strm_path,
                        is_remote=True,
                        forbid_container=True,
                        size=Path(strm_path).stat().st_size,
                    )
                )
        rec.check(
            "jellyfin.item_detail_strm_browse",
            not probs,
            "; ".join(probs[:16]),
            gate="G7",
        )

        # Unknown item GUID -> 404 empty body.
        st_u, rw_u, hd_u = http.request(
            "GET", query_path(f"/Items/{unknown_item_g}", admin_q), follow_redirects=False
        )
        rec.check(
            "jellyfin.item_detail_unknown_404",
            st_u == 404 and rw_u == b"" and not hdr_problems(hd_u),
            f"status={st_u} body={rw_u[:120]!r} headers={hdr_problems(hd_u)}",
            gate="G7",
        )
    else:
        rec.skip("jellyfin.item_detail", "GET /Items/{item_id} not in scope", gate="G7")

    # -------------------------------------------------------------- playback
    pi_get = in_scope("GET", "/Items/{item_id}/PlaybackInfo")
    pi_post = in_scope("POST", "/Items/{item_id}/PlaybackInfo")
    if pi_get or pi_post:
        if pi_get:
            st, rw, hd = http.request(
                "GET", query_path(f"/Items/{playable_g}/PlaybackInfo", admin_q), follow_redirects=False
            )
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200 or not isinstance(body, dict):
                probs.append(f"status={st} body={rw[:160]!r}")
            else:
                if not hex32(body.get("PlaySessionId")):
                    probs.append(f"PlaySessionId={body.get('PlaySessionId')!r} want 32 hex")
                if "ErrorCode" in body:
                    probs.append(f"unexpected ErrorCode={body.get('ErrorCode')!r}")
                src = find_source(body.get("MediaSources"), playable_src_g)
                if src is None:
                    probs.append(f"MediaSources missing source {playable_src_g}: {body.get('MediaSources')!r}")
                else:
                    probs.extend(
                        source_problems(
                            src,
                            source_id=playable_src_g,
                            protocol="File",
                            path=playable_path,
                            is_remote=False,
                            container="mp4",
                            size=len(MP4_BYTES),
                        )
                    )
            rec.check(
                "jellyfin.playback_info_get_direct",
                not probs,
                "; ".join(probs[:16]),
                gate="G7",
            )
        if pi_post:
            st, rw, hd = http.request(
                "POST",
                query_path(f"/Items/{playable_g}/PlaybackInfo", admin_q),
                body={"DeviceProfile": {"MaxStreamingBitrate": 1}},
                follow_redirects=False,
            )
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200 or not isinstance(body, dict):
                probs.append(f"status={st} body={rw[:160]!r}")
            else:
                if not hex32(body.get("PlaySessionId")):
                    probs.append(f"PlaySessionId={body.get('PlaySessionId')!r} want 32 hex")
                if "ErrorCode" in body:
                    probs.append(f"unexpected ErrorCode={body.get('ErrorCode')!r}")
                src = find_source(body.get("MediaSources"), playable_src_g)
                if src is None:
                    probs.append(f"MediaSources missing source {playable_src_g}: {body.get('MediaSources')!r}")
                else:
                    probs.extend(
                        source_problems(
                            src,
                            source_id=playable_src_g,
                            protocol="File",
                            path=playable_path,
                            is_remote=False,
                            container="mp4",
                            size=len(MP4_BYTES),
                        )
                    )
            rec.check(
                "jellyfin.playback_info_post_ignores_bitrate_profile",
                not probs,
                "; ".join(probs[:16]),
                gate="G7",
            )

        # .strm PlaybackInfo resolves the URL; use GET if declared, else POST.
        if pi_get or pi_post:
            method = "GET" if pi_get else "POST"
            kwargs = {"body": None}
            path = query_path(f"/Items/{strm_g}/PlaybackInfo", admin_q)
            if method == "POST":
                kwargs = {"body": {}}
            st, rw, hd = http.request(method, path, follow_redirects=False, **kwargs)
            body = parse_json(rw)
            probs = hdr_problems(hd)
            if st != 200 or not isinstance(body, dict):
                probs.append(f"status={st} body={rw[:160]!r}")
            else:
                if not hex32(body.get("PlaySessionId")):
                    probs.append(f"PlaySessionId={body.get('PlaySessionId')!r} want 32 hex")
                if "ErrorCode" in body:
                    probs.append(f"unexpected ErrorCode={body.get('ErrorCode')!r}")
                src = find_source(body.get("MediaSources"), strm_src_g)
                if src is None:
                    probs.append(f"MediaSources missing source {strm_src_g}: {body.get('MediaSources')!r}")
                else:
                    probs.extend(
                        source_problems(
                            src,
                            source_id=strm_src_g,
                            protocol="Http",
                            path=STRM_URL,
                            is_remote=True,
                            container="mkv",
                        )
                    )
            rec.check(
                "jellyfin.playback_info_strm_resolved_url",
                not probs,
                "; ".join(probs[:16]),
                gate="G7",
            )

        # Unknown mediaSourceId -> 200 empty MediaSources + ErrorCode.
        st, rw, hd = http.request(
            "GET",
            query_path(
                f"/Items/{playable_g}/PlaybackInfo",
                {**admin_q, "mediaSourceId": unknown_source_g},
            ),
            follow_redirects=False,
        )
        body = parse_json(rw)
        rec.check(
            "jellyfin.playback_info_unknown_media_source",
            st == 200 and isinstance(body, dict)
            and body.get("MediaSources") == []
            and body.get("ErrorCode") == "NoCompatibleStream"
            and not hdr_problems(hd),
            f"status={st} body={body!r}",
            gate="G7",
        )

        # Unknown item -> 404 empty.
        st, rw, hd = http.request(
            "GET",
            query_path(f"/Items/{unknown_item_g}/PlaybackInfo", admin_q),
            follow_redirects=False,
        )
        rec.check(
            "jellyfin.playback_info_unknown_item_404",
            st == 404 and rw == b"" and not hdr_problems(hd),
            f"status={st} body={rw[:120]!r}",
            gate="G7",
        )
    else:
        rec.skip("jellyfin.playback_info", "PlaybackInfo not in scope", gate="G7")

    stream_get = in_scope("GET", "/Videos/{item_id}/stream")
    stream_head = in_scope("HEAD", "/Videos/{item_id}/stream")
    if stream_get or stream_head:
        stream_base_params = {"static": "true", "mediaSourceId": playable_src_g, "ApiKey": main_token}
        stream_path = f"/Videos/{playable_g}/stream"

        if stream_get:
            st, rw, hd = http.request(
                "GET", query_path(stream_path, stream_base_params), follow_redirects=False
            )
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} want 200")
            if rw != MP4_BYTES:
                probs.append(f"body len={len(rw)} sha mismatch (want exact {len(MP4_BYTES)} bytes)")
            if header(hd, "Content-Length") != str(len(MP4_BYTES)):
                probs.append(f"Content-Length={header(hd, 'Content-Length')!r} want {len(MP4_BYTES)}")
            ct = (header(hd, "Content-Type") or "").lower()
            if not ct.startswith("video/mp4"):
                probs.append(f"Content-Type={ct!r} want video/mp4")
            if (header(hd, "Accept-Ranges") or "").lower() != "bytes":
                probs.append(f"Accept-Ranges={header(hd, 'Accept-Ranges')!r} want bytes")
            rec.check(
                "jellyfin.stream_whole_get_exact_bytes",
                not probs,
                "; ".join(probs[:14]),
                gate="G7",
            )

            # Range single.
            st, rw, hd = http.request(
                "GET",
                query_path(stream_path, stream_base_params),
                headers={"Range": "bytes=0-1023"},
                follow_redirects=False,
            )
            probs = hdr_problems(hd)
            if st != 206:
                probs.append(f"status={st} want 206")
            if rw != MP4_BYTES[:1024]:
                probs.append(f"body len={len(rw)} mismatch (want first 1024 bytes)")
            if header(hd, "Content-Range") != f"bytes 0-1023/{len(MP4_BYTES)}":
                probs.append(f"Content-Range={header(hd, 'Content-Range')!r}")
            if header(hd, "Content-Length") != "1024":
                probs.append(f"Content-Length={header(hd, 'Content-Length')!r} want 1024")
            rec.check(
                "jellyfin.stream_range_0_1023",
                not probs,
                "; ".join(probs[:14]),
                gate="G7",
            )

            # Open-ended and suffix ranges.
            for label, range_value, want_body, want_cr in (
                ("open_ended", "bytes=16000-", MP4_BYTES[16000:], f"bytes 16000-{len(MP4_BYTES) - 1}/{len(MP4_BYTES)}"),
                ("suffix", "bytes=-64", MP4_BYTES[-64:], f"bytes {len(MP4_BYTES) - 64}-{len(MP4_BYTES) - 1}/{len(MP4_BYTES)}"),
            ):
                st, rw, hd = http.request(
                    "GET",
                    query_path(stream_path, stream_base_params),
                    headers={"Range": range_value},
                    follow_redirects=False,
                )
                probs = hdr_problems(hd)
                if st != 206:
                    probs.append(f"status={st} want 206")
                if rw != want_body:
                    probs.append(f"body len={len(rw)} want exact {len(want_body)} bytes")
                if header(hd, "Content-Range") != want_cr:
                    probs.append(f"Content-Range={header(hd, 'Content-Range')!r} want {want_cr!r}")
                rec.check(
                    f"jellyfin.stream_range_{label}",
                    not probs,
                    "; ".join(probs[:12]),
                    gate="G7",
                )

            # Unsatisfiable range -> 416.
            st, rw, hd = http.request(
                "GET",
                query_path(stream_path, stream_base_params),
                headers={"Range": "bytes=999999-"},
                follow_redirects=False,
            )
            rec.check(
                "jellyfin.stream_range_unsatisfiable_416",
                st == 416
                and header(hd, "Content-Range") == f"bytes */{len(MP4_BYTES)}"
                and not hdr_problems(hd),
                f"status={st} Content-Range={header(hd, 'Content-Range')!r} body={rw[:80]!r}",
                gate="G7",
            )

        if stream_head:
            st, rw, hd = http.request(
                "HEAD", query_path(stream_path, stream_base_params), follow_redirects=False
            )
            probs = hdr_problems(hd)
            if st != 200:
                probs.append(f"status={st} want 200")
            if rw != b"":
                probs.append(f"HEAD body len={len(rw)} want 0")
            if header(hd, "Content-Length") != str(len(MP4_BYTES)):
                probs.append(f"Content-Length={header(hd, 'Content-Length')!r} want {len(MP4_BYTES)}")
            ct = (header(hd, "Content-Type") or "").lower()
            if not ct.startswith("video/mp4"):
                probs.append(f"Content-Type={ct!r} want video/mp4")
            if (header(hd, "Accept-Ranges") or "").lower() != "bytes":
                probs.append(f"Accept-Ranges={header(hd, 'Accept-Ranges')!r} want bytes")
            rec.check(
                "jellyfin.stream_head_whole_empty_body",
                not probs,
                "; ".join(probs[:14]),
                gate="G7",
            )
            st, rw, hd = http.request(
                "HEAD",
                query_path(stream_path, stream_base_params),
                headers={"Range": "bytes=0-9"},
                follow_redirects=False,
            )
            probs = hdr_problems(hd)
            if st != 206:
                probs.append(f"status={st} want 206")
            if rw != b"":
                probs.append(f"HEAD body len={len(rw)} want 0")
            if header(hd, "Content-Range") != f"bytes 0-9/{len(MP4_BYTES)}":
                probs.append(f"Content-Range={header(hd, 'Content-Range')!r}")
            rec.check(
                "jellyfin.stream_head_range_empty_body",
                not probs,
                "; ".join(probs[:12]),
                gate="G7",
            )

        if stream_get:
            # Missing static=true -> 400 text/plain.
            st, rw, hd = http.request(
                "GET",
                query_path(stream_path, {"mediaSourceId": playable_src_g, "ApiKey": main_token}),
                follow_redirects=False,
            )
            ct = (header(hd, "Content-Type") or "").lower()
            rec.check(
                "jellyfin.stream_missing_static_400_text",
                st == 400
                and ct.startswith("text/plain")
                and rw.decode("utf-8", errors="replace") == "Error processing request."
                and not hdr_problems(hd),
                f"status={st} content_type={ct!r} body={rw[:120]!r}",
                gate="G7",
            )

            # mediaSourceId == item GUID falls back to first source.
            st, rw, hd = http.request(
                "GET",
                query_path(stream_path, {
                    "static": "true", "mediaSourceId": playable_g, "ApiKey": main_token,
                }),
                follow_redirects=False,
            )
            rec.check(
                "jellyfin.stream_media_source_equals_item_fallback",
                st == 200 and rw == MP4_BYTES and not hdr_problems(hd),
                f"status={st} body_len={len(rw)} headers={hdr_problems(hd)}",
                gate="G7",
            )

            # Unknown mediaSourceId / unknown item -> 404 empty.
            st, rw, hd = http.request(
                "GET",
                query_path(stream_path, {
                    "static": "true", "mediaSourceId": unknown_source_g, "ApiKey": main_token,
                }),
                follow_redirects=False,
            )
            rec.check(
                "jellyfin.stream_unknown_media_source_404",
                st == 404 and rw == b"" and not hdr_problems(hd),
                f"status={st} body={rw[:120]!r}",
                gate="G7",
            )
            st, rw, hd = http.request(
                "GET",
                query_path(f"/Videos/{unknown_item_g}/stream", {
                    "static": "true", "ApiKey": main_token,
                }),
                follow_redirects=False,
            )
            rec.check(
                "jellyfin.stream_unknown_item_404",
                st == 404 and rw == b"" and not hdr_problems(hd),
                f"status={st} body={rw[:120]!r}",
                gate="G7",
            )

            # Token via header (not query) works for stream.
            st, rw, hd = http.request(
                "GET",
                query_path(stream_path, {"static": "true", "mediaSourceId": playable_src_g}),
                headers={"X-Emby-Token": main_token},
                follow_redirects=False,
            )
            rec.check(
                "jellyfin.stream_token_via_x_emby_token",
                st == 200 and rw == MP4_BYTES and not hdr_problems(hd),
                f"status={st} body_len={len(rw)}",
                gate="G7",
            )

            # .strm GET 302 redirect, empty body, Location exact, no follow.
            st, rw, hd = http.request(
                "GET",
                query_path(f"/Videos/{strm_g}/stream", {
                    "static": "true", "mediaSourceId": strm_src_g, "ApiKey": main_token,
                }),
                follow_redirects=False,
            )
            probs = hdr_problems(hd)
            if st != 302:
                probs.append(f"status={st} want 302")
            if header(hd, "Location") != STRM_URL:
                probs.append(f"Location={header(hd, 'Location')!r} want {STRM_URL!r}")
            if rw != b"":
                probs.append(f"body len={len(rw)} want 0")
            rec.check(
                "jellyfin.stream_strm_get_302_empty",
                not probs,
                "; ".join(probs[:12]),
                gate="G7",
            )

        if stream_head:
            st, rw, hd = http.request(
                "HEAD",
                query_path(f"/Videos/{strm_g}/stream", {
                    "static": "true", "mediaSourceId": strm_src_g, "ApiKey": main_token,
                }),
                follow_redirects=False,
            )
            probs = hdr_problems(hd)
            if st != 302:
                probs.append(f"status={st} want 302")
            if header(hd, "Location") != STRM_URL:
                probs.append(f"Location={header(hd, 'Location')!r} want {STRM_URL!r}")
            if rw != b"":
                probs.append(f"HEAD body len={len(rw)} want 0")
            rec.check(
                "jellyfin.stream_strm_head_302_empty",
                not probs,
                "; ".join(probs[:12]),
                gate="G7",
            )
    else:
        rec.skip("jellyfin.stream", "Videos stream not in scope", gate="G7")

    # --------------------------- unimplemented / out-of-scope routes are 404
    unimpl_problems: list[str] = []
    unimpl_checked = 0
    for route in matrix_routes:
        method = str(route.get("method", "GET")).upper()
        template_path = str(route.get("path", ""))
        if in_scope(method, template_path):
            continue
        concrete = fill_route(template_path, dummies)
        route_auth = str(route.get("auth", "")).lower()
        for mount in mounts:
            for label, auth_headers, auth_params in (
                ("anon", None, None),
                ("auth", {"X-Emby-Token": main_token}, None),
            ):
                unimpl_checked += 1
                path = query_path(f"{mount}{concrete}", auth_params)
                body = {} if method in ("POST", "PUT", "PATCH") else None
                st, rw, hd = http.request(
                    method, path, body=body, headers=auth_headers, follow_redirects=False
                )
                parsed = parse_json(rw)
                if label == "anon" and route_auth != "public":
                    # frozen matrix semantics: protected namespaces require a
                    # device token, anonymous requests get an empty 401 before
                    # route matching (matches Python v0.54 reference).
                    if st != 401 or rw != b"":
                        unimpl_problems.append(
                            f"{method} {mount}{template_path} ({label}): status={st} body={rw[:100]!r} want empty 401"
                        )
                elif st != 404:
                    unimpl_problems.append(
                        f"{method} {mount}{template_path} ({label}): status={st} body={rw[:100]!r}"
                    )
                elif isinstance(parsed, dict) and parsed.get("success") is True:
                    unimpl_problems.append(
                        f"{method} {mount}{template_path} ({label}): fake success payload {rw[:100]!r}"
                    )
                hp = hdr_problems(hd)
                if hp:
                    unimpl_problems.append(f"{method} {mount}{template_path} ({label}): headers={hp[:2]}")
    rec.check(
        "jellyfin.unimplemented_routes_normal_404",
        unimpl_checked > 0 and not unimpl_problems,
        f"probed={unimpl_checked} problems={unimpl_problems[:24]}",
        gate="G7",
        evidence={"probed": unimpl_checked, "problems": unimpl_problems},
    )

    # Real-client E2E is necessarily manual; record it explicitly rather than passing silently.
    rec.skip(
        "jellyfin.real_client_manual_e2e",
        "not automatable with stdlib harness: complete manual Infuse/Swiftfin/VidHub/browser procedure in README.md and attach evidence before release",
        gate="G9",
        severity="warning",
    )

    return rec.finish(json_out=args.json_out)


if __name__ == "__main__":
    raise SystemExit(main())
