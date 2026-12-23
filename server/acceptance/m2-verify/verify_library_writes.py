#!/usr/bin/env python3
"""M2 live verification: library writes (CRUD/config, scan/identify, organize,
metadata refresh/NFO, reidentify, identification queue, recycle/delete,
probe/scrape) against a disposable candidate server.

Runs only against a disposable prepared seed DB (see prepare_fixture.py).
Use a fresh DB copy for this suite; it changes libraries, media files, ledger,
recycle rows and jobs. Pass ``--fixture-state`` and, for deterministic
external-binary/upstream evidence, ``--ffprobe-log`` and
``--fake-upstream-log`` pointing at the files written by the candidate during
this run (start the candidate with the M2 ffprobe shim first on PATH and the
M2 fake upstream fixture).

Usage:
  python3 server/acceptance/m2-verify/verify_library_writes.py \
      --base http://127.0.0.1:18002 --repo /path/to/MovieClaw \
      --profile manifest --fixture-state /tmp/m2/fixture_state.json \
      --ffprobe-log /tmp/m2/ffprobe.jsonl \
      --fake-upstream-log /tmp/m2/upstream.jsonl \
      --declared /tmp/m2/declared.json --json-out evidence/library_writes.json
Exit 0 = no blocker failures.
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
    credentials,
    data_of,
    error_envelope_problems,
    in_declared,
    load_json,
    main_wrapper,
    request_json,
    session_for,
    success_envelope_problems,
    unwrap,
    wait_job,
)

TERMINAL_OK = {"succeeded"}
LIB_VIEW_REQUIRED = ["id", "name", "kind", "capabilities", "root_paths", "primary_root", "is_default", "created_at", "updated_at"]
ITEM_REQUIRED = ["media_item_id", "kind", "title", "files", "file_count"]
FILE_REQUIRED = ["id", "file_path", "file_name", "size_bytes"]


def _read_jsonl(path: Path) -> list[dict]:
    if not path or not path.is_file():
        return []
    out = []
    for line in path.read_text(encoding="utf-8", errors="replace").splitlines():
        line = line.strip()
        if not line:
            continue
        try:
            out.append(json.loads(line))
        except ValueError:
            continue
    return out


def _check_required(rec: Recorder, name: str, data, keys: list[str], gate: str) -> None:
    if not isinstance(data, dict):
        rec.check(name, False, f"data is not an object: {type(data).__name__}", gate=gate)
        return
    missing = [k for k in keys if k not in data]
    rec.check(name, not missing, f"missing keys={missing} present={sorted(data)[:30]}", gate=gate)


def _flatten_groups(data) -> list[dict]:
    """Flatten UnidentifiedGroupView list into file views (with group context)."""
    files: list[dict] = []
    if not isinstance(data, list):
        return files
    for group in data:
        if not isinstance(group, dict):
            continue
        for item in group.get("files") or []:
            if isinstance(item, dict):
                merged = dict(item)
                merged.setdefault("_group_key", group.get("key"))
                merged.setdefault("_group_code", group.get("code"))
                files.append(merged)
    return files


def _flatten_trash(data) -> list[dict]:
    files: list[dict] = []
    if not isinstance(data, dict):
        return files
    for group in data.get("items") or []:
        if isinstance(group, dict):
            for item in group.get("files") or []:
                if isinstance(item, dict):
                    files.append(item)
    return files


def _find_item(session, library_id: int, *, tmdb_id: int | None = None, title: str | None = None):
    data, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{library_id}/items?limit=200&offset=0")
    rows = data if isinstance(data, list) else []
    for row in rows:
        if not isinstance(row, dict):
            continue
        if tmdb_id is not None and row.get("tmdb_id") == tmdb_id:
            return row
        if title is not None and row.get("title") == title:
            return row
    return None


def _item_detail(session, library_id: int, item_id: int):
    data, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{library_id}/items/{item_id}")
    return data if isinstance(data, dict) else {}


def _file_paths(detail: dict) -> list[str]:
    return [str(f.get("file_path")) for f in (detail.get("files") or []) if isinstance(f, dict)]


def _trash_ids(data) -> set[int]:
    out = set()
    for f in _flatten_trash(data):
        if isinstance(f.get("id"), int):
            out.add(f["id"])
    return out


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
    parser.add_argument("--fixture-state", type=Path, required=True)
    parser.add_argument("--ffprobe-log", type=Path, default=None)
    parser.add_argument("--fake-upstream-log", type=Path, default=None)
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--job-timeout", type=float, default=120.0)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    creds = credentials(args)
    state = load_json(args.fixture_state)
    manifest = load_json(args.declared) if args.declared else {}
    rec = Recorder("M2 library writes verification")
    session = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)

    libs = state.get("libraries") or {}
    movies_id = int((libs.get("movies") or {}).get("id") or 1)
    tv_id = int((libs.get("tv") or {}).get("id") or 2)
    media = state.get("media") or {}
    movie_media = media.get("movie") or {}
    conflict_media = media.get("conflict_file") or {}
    organize_media = media.get("organize_file") or {}
    unid_media = media.get("unidentified") or {}
    tv_media = media.get("tv") or {}
    trash_state = state.get("trash") or {}
    movie_item_id = int((state.get("items") or {}).get("movie_id") or 1)
    tv_item_id = int((state.get("items") or {}).get("tv_id") or 2)
    expected_new_tmdb = int((state.get("items") or {}).get("new_movie_tmdb_id") or 301)

    # ------------------------------------------------------------------
    # 1. Library CRUD / config / display-order / default selection
    # ------------------------------------------------------------------
    try:
        libs_data, _, _, _ = unwrap(session, "GET", "/api/v1/libraries")
        rows = libs_data if isinstance(libs_data, list) else []
        by_id = {int(r["id"]): r for r in rows if isinstance(r, dict) and isinstance(r.get("id"), int)}
        rec.check(
            "library.list_has_seed_libraries",
            movies_id in by_id and tv_id in by_id,
            f"ids={sorted(by_id)} expected {movies_id},{tv_id}",
            gate="G4",
        )
        if movies_id in by_id:
            rec.check(
                "library.seed_roots_point_at_fixture",
                by_id[movies_id].get("root_paths") == [(libs.get("movies") or {}).get("root")],
                f"movie root_paths={by_id[movies_id].get('root_paths')!r} expected={(libs.get('movies') or {}).get('root')!r}",
                gate="G4",
            )
    except Exception as exc:  # noqa: BLE001
        rec.check("library.list", False, str(exc), gate="G4")

    temp_lib_id = None
    crud_root = Path(state.get("media_dir") or ".") / "crud-empty-root"
    crud_root.mkdir(parents=True, exist_ok=True)
    lib_name = "M2 CRUD Library"
    try:
        status, parsed, _, raw = request_json(
            session,
            "POST",
            "/api/v1/libraries",
            body={"name": lib_name, "kind": "movie", "root_paths": [str(crud_root)]},
        )
        rec.check(
            "library.create_status_envelope",
            status == 200 and not success_envelope_problems(parsed),
            f"status={status} problems={success_envelope_problems(parsed)} body={raw[:300]!r}",
            gate="G4",
        )
        data = data_of(parsed)
        if isinstance(data, dict):
            temp_lib_id = data.get("id") if isinstance(data.get("id"), int) else None
            _check_required(rec, "library.create_required_fields", data, LIB_VIEW_REQUIRED, "G4")
            rec.check(
                "library.create_values",
                data.get("name") == lib_name and data.get("kind") == "movie" and data.get("is_default") is False,
                f"name={data.get('name')!r} kind={data.get('kind')!r} is_default={data.get('is_default')!r}",
                gate="G4",
            )
    except Exception as exc:  # noqa: BLE001
        rec.check("library.create", False, str(exc), gate="G4")

    # validation: relative root / blank name / duplicate name
    for label, body, allowed in (
        ("relative_root", {"name": "M2 Bad Root", "kind": "movie", "root_paths": ["relative/path"]}, (400, 422)),
        ("blank_name", {"name": "   ", "kind": "movie", "root_paths": [str(crud_root)]}, (400, 422)),
        ("missing_roots", {"name": "M2 No Roots", "kind": "movie", "root_paths": []}, (400, 422)),
    ):
        status, parsed, _, raw = request_json(session, "POST", "/api/v1/libraries", body=body)
        rec.check(
            f"library.create_validation_{label}",
            status in allowed and isinstance(parsed, dict) and parsed.get("success") is not True,
            f"status={status} body={raw[:220]!r}",
            gate="G4",
        )
    status, parsed, _, raw = request_json(
        session, "POST", "/api/v1/libraries", body={"name": lib_name, "kind": "movie", "root_paths": [str(crud_root)]}
    )
    rec.check(
        "library.create_duplicate_name_conflict",
        status in (400, 409) and not error_envelope_problems(raw, status),
        f"status={status} problems={error_envelope_problems(raw, status)} body={raw[:220]!r}",
        gate="G4",
    )

    if temp_lib_id is not None:
        updated_name = lib_name + " Renamed"
        try:
            data, _, _, _ = unwrap(
                session,
                "PUT",
                f"/api/v1/libraries/{temp_lib_id}",
                body={
                    "name": updated_name,
                    "kind": "movie",
                    "root_paths": [str(crud_root)],
                    "auto_clear_missing": True,
                },
            )
            rec.check(
                "library.update_fields",
                isinstance(data, dict)
                and data.get("name") == updated_name
                and data.get("auto_clear_missing") is True
                and data.get("kind") == "movie",
                f"data={{name={data.get('name') if isinstance(data,dict) else None!r}, auto_clear_missing={data.get('auto_clear_missing') if isinstance(data,dict) else None}}}",
                gate="G4",
            )
            data2, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{temp_lib_id}")
            rec.check(
                "library.update_persisted",
                isinstance(data2, dict) and data2.get("name") == updated_name,
                f"name={data2.get('name') if isinstance(data2,dict) else None!r}",
                gate="G4",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("library.update", False, str(exc), gate="G4")

        # default selection on temp library, then restore movie default to library 1
        try:
            data, _, _, _ = unwrap(session, "POST", f"/api/v1/libraries/{temp_lib_id}/default-selection")
            rec.check(
                "library.set_default_temp",
                isinstance(data, dict) and data.get("is_default") is True,
                f"is_default={data.get('is_default') if isinstance(data,dict) else None!r}",
                gate="G4",
            )
            restored, _, _, _ = unwrap(session, "POST", f"/api/v1/libraries/{movies_id}/default-selection")
            rec.check(
                "library.set_default_restore",
                isinstance(restored, dict) and restored.get("is_default") is True,
                f"movie library is_default={restored.get('is_default') if isinstance(restored,dict) else None!r}",
                gate="G4",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("library.set_default", False, str(exc), gate="G4")

    # display order: reverse tv/movies while keeping every library id, then restore
    try:
        libs_before, _, _, _ = unwrap(session, "GET", "/api/v1/libraries")
        original_ids = [r.get("id") for r in (libs_before if isinstance(libs_before, list) else []) if isinstance(r, dict) and isinstance(r.get("id"), int)]
        reordered_ids = [tv_id] + [i for i in original_ids if i != tv_id]
        status, parsed, _, raw = request_json(
            session, "PUT", "/api/v1/libraries/display-order", body={"ordered_ids": reordered_ids}
        )
        rec.check("library.display_order_status", status == 200 and not success_envelope_problems(parsed), f"status={status} body={raw[:200]!r}", gate="G4")
        libs_after, _, _, _ = unwrap(session, "GET", "/api/v1/libraries")
        rows_after = [r for r in (libs_after if isinstance(libs_after, list) else []) if isinstance(r, dict)]
        order_ids = [r.get("id") for r in rows_after]
        rec.check(
            "library.display_order_applied",
            tv_id in order_ids and movies_id in order_ids and order_ids.index(tv_id) < order_ids.index(movies_id),
            f"order={order_ids}",
            gate="G4",
        )
        status, parsed, _, _ = request_json(session, "PUT", "/api/v1/libraries/display-order", body={"ordered_ids": original_ids})
        rec.check("library.display_order_restore", status == 200 and not success_envelope_problems(parsed), f"status={status}", gate="G4")
    except Exception as exc:  # noqa: BLE001
        rec.check("library.display_order", False, str(exc), gate="G4")

    # delete temp library (wait for its auto scan if one was queued)
    if temp_lib_id is not None:
        try:
            status, raw, _ = session.request("DELETE", f"/api/v1/libraries/{temp_lib_id}")
            # If a scan job is still running, delete may return 409; wait and retry once.
            if status == 409:
                for _ in range(20):
                    import time
                    time.sleep(0.25)
                    status, raw, _ = session.request("DELETE", f"/api/v1/libraries/{temp_lib_id}")
                    if status != 409:
                        break
            parsed = json.loads(raw.decode("utf-8")) if raw else None
            rec.check(
                "library.delete_temp",
                status == 200 and parsed is not None and parsed.get("success") is True,
                f"status={status} body={raw[:200]!r}",
                gate="G4",
            )
            status2, raw2, _ = session.request("GET", f"/api/v1/libraries/{temp_lib_id}")
            rec.check(
                "library.deleted_get_404",
                status2 == 404 and not error_envelope_problems(raw2, status2),
                f"status={status2} problems={error_envelope_problems(raw2, status2)} body={raw2[:200]!r}",
                gate="G4",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("library.delete_temp", False, str(exc), gate="G4")

    # ------------------------------------------------------------------
    # 2. Scan (movies + tv): 202 envelope, job completion, identification,
    #    probe fields, NFO absorb, strm no-probe, hidden skip
    # ------------------------------------------------------------------
    scan_jobs: dict[int, str] = {}
    seeded_queued_job = str((state.get("jobs") or {}).get("queued_job_id") or "")
    if seeded_queued_job:
        try:
            unwrap(session, "POST", f"/api/v1/jobs/{seeded_queued_job}/cancel")
        except Exception as exc:  # noqa: BLE001
            rec.check("scan.seed_queued_job_cancelled", False, str(exc), gate="G4")
    for label, lib_id, gate in (("movies", movies_id, "G4"), ("tv", tv_id, "G4")):
        try:
            status, parsed, _, raw = request_json(session, "POST", f"/api/v1/libraries/{lib_id}/scan", body={})
            rec.check(
                f"scan.{label}.status_202",
                status == 202 and isinstance(parsed, dict) and parsed.get("success") is True,
                f"status={status} body={raw[:250]!r}",
                gate=gate,
            )
            data = data_of(parsed) or {}
            _check_required(rec, f"scan.{label}.shape", data, ["started", "message", "job_id", "created"], gate)
            job_id = data.get("job_id")
            if isinstance(job_id, str) and job_id:
                scan_jobs[label] = job_id
                job = wait_job(session, job_id, timeout=args.job_timeout)
                rec.check(
                    f"scan.{label}.job_succeeded",
                    isinstance(job, dict) and job.get("status") == "succeeded",
                    f"job_id={job_id} status={job.get('status') if isinstance(job,dict) else None} error={job.get('error') if isinstance(job,dict) else None}",
                    gate=gate,
                    evidence={"job": job},
                )
                rec.check(
                    f"scan.{label}.job_type",
                    isinstance(job, dict) and job.get("job_type") == "library.scan",
                    f"job_type={job.get('job_type') if isinstance(job,dict) else None!r}",
                    gate=gate,
                )
                rec.check(
                    f"scan.{label}.started_true",
                    data.get("started") is True and isinstance(data.get("created"), bool),
                    f"started={data.get('started')!r} created={data.get('created')!r}",
                    gate=gate,
                )
        except Exception as exc:  # noqa: BLE001
            rec.check(f"scan.{label}", False, str(exc), gate=gate)

    # Second scan of movies should be idempotent: no duplicate file rows; report in job result.
    try:
        status, parsed, _, raw = request_json(session, "POST", f"/api/v1/libraries/{movies_id}/scan", body={})
        data = data_of(parsed) or {}
        job_id2 = data.get("job_id")
        if isinstance(job_id2, str) and job_id2:
            job2 = wait_job(session, job_id2, timeout=args.job_timeout)
            rec.check(
                "scan.movies.incremental_job_succeeded",
                isinstance(job2, dict) and job2.get("status") == "succeeded",
                f"job_id={job_id2} status={job2.get('status') if isinstance(job2,dict) else None}",
                gate="G4",
            )
            # created flag may be false when same scan is deduped or a new scan job was created;
            # either way ledger counts must not double.
        else:
            rec.check("scan.movies.incremental", False, f"no job_id in response: {raw[:200]!r}", gate="G4")
    except Exception as exc:  # noqa: BLE001
        rec.check("scan.movies.incremental", False, str(exc), gate="G4")

    # Library stats after scan (fresh prepared DB: 9 movie files, 2 tv files; trash excluded from file_count).
    try:
        lib1, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{movies_id}")
        lib2, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{tv_id}")
        stats1 = (lib1 or {}).get("stats") or {}
        stats2 = (lib2 or {}).get("stats") or {}
        expected_movies = (state.get("expected_after_scan") or {}).get("movies") or {}
        expected_tv = (state.get("expected_after_scan") or {}).get("tv") or {}
        rec.check(
            "scan.movies.stats",
            stats1.get("file_count") == expected_movies.get("files_total") == 9
            and stats1.get("item_count") == 2
            and stats1.get("unidentified_count") == expected_movies.get("files_unidentified"),
            f"movie stats={stats1} expected file_count=9 item_count=2 unidentified={expected_movies.get('files_unidentified')}",
            gate="G4",
        )
        rec.check(
            "scan.tv.stats",
            stats2.get("file_count") == expected_tv.get("files_total") == 2
            and stats2.get("item_count") == 1,
            f"tv stats={stats2} expected file_count=2 item_count=1",
            gate="G4",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("scan.stats", False, str(exc), gate="G4")

    # Movie item 1: both identified files, probe fields, audio/subtitle/chapters, NFO absorbed local_meta.
    try:
        detail1 = _item_detail(session, movies_id, movie_item_id)
        _check_required(rec, "item.movie.required_fields", detail1, ITEM_REQUIRED, "G4")
        files1 = [f for f in (detail1.get("files") or []) if isinstance(f, dict)]
        paths1 = [str(f.get("file_path")) for f in files1]
        rec.check(
            "item.movie.identified_files_present",
            str(movie_media.get("path")) in paths1 and str(conflict_media.get("path")) in paths1,
            f"files={paths1}",
            gate="G4",
        )
        main_file = next((f for f in files1 if f.get("file_path") == movie_media.get("path")), None)
        if isinstance(main_file, dict):
            _check_required(rec, "item.movie.file_required_fields", main_file, FILE_REQUIRED, "G4")
            rec.check(
                "probe.movie_spec_fields",
                main_file.get("container") == "mkv"
                and main_file.get("resolution") == "1080p"
                and main_file.get("video_codec") == "h264"
                and main_file.get("duration_seconds") == 600
                and main_file.get("bit_rate") == 5000000,
                f"container={main_file.get('container')!r} res={main_file.get('resolution')!r} codec={main_file.get('video_codec')!r} duration={main_file.get('duration_seconds')!r} bit_rate={main_file.get('bit_rate')!r}",
                gate="G6",
            )
            audio = main_file.get("audio_streams") or []
            subs = main_file.get("subtitle_streams") or []
            chapters = main_file.get("chapters") or []
            rec.check(
                "probe.movie_streams_and_chapters",
                isinstance(audio, list) and len(audio) >= 1 and audio[0].get("codec") == "aac" and audio[0].get("language") == "zho"
                and isinstance(subs, list) and len(subs) >= 1 and subs[0].get("codec") == "subrip"
                and isinstance(chapters, list) and len(chapters) >= 1,
                f"audio={audio[:2]} subs={subs[:2]} chapters={chapters[:2]}",
                gate="G6",
            )
        else:
            rec.check("probe.movie_spec_fields", False, f"main file not in item detail files: {paths1}", gate="G6")
        rec.check(
            "nfo.movie_absorbed_local_meta",
            isinstance(detail1.get("local_meta"), dict) and detail1.get("local_meta") is not None,
            f"local_meta={str(detail1.get('local_meta'))[:200]}",
            gate="G6",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("item.movie", False, str(exc), gate="G4")

    # New movie item 301 created + organize file belongs to it.
    new_item = None
    try:
        row301 = _find_item(session, movies_id, tmdb_id=expected_new_tmdb)
        if row301 is None:
            row301 = _find_item(session, movies_id, title=str((state.get("items") or {}).get("new_movie_title") or "整理测试电影"))
        rec.check(
            "scan.new_movie_identified",
            isinstance(row301, dict) and row301.get("tmdb_id") == expected_new_tmdb,
            f"row={row301}",
            gate="G4",
        )
        if isinstance(row301, dict):
            new_item = row301
            detail301 = _item_detail(session, movies_id, int(row301["media_item_id"]))
            rec.check(
                "scan.new_movie_file_attached",
                str(organize_media.get("path")) in _file_paths(detail301),
                f"files={_file_paths(detail301)} expected {organize_media.get('path')}",
                gate="G4",
            )
    except Exception as exc:  # noqa: BLE001
        rec.check("scan.new_movie", False, str(exc), gate="G4")

    # TV item 2: ep1 probed + ep2 .strm present without probe fields.
    try:
        detail2 = _item_detail(session, tv_id, tv_item_id)
        files2 = [f for f in (detail2.get("files") or []) if isinstance(f, dict)]
        paths2 = [str(f.get("file_path")) for f in files2]
        ep1_path = (tv_media.get("episode1") or {}).get("path")
        ep2_path = (tv_media.get("episode2") or {}).get("path")
        rec.check(
            "tv.files_present",
            ep1_path in paths2 and ep2_path in paths2,
            f"files={paths2}",
            gate="G4",
        )
        tv_row = _find_item(session, tv_id, tmdb_id=200)
        rec.check(
            "tv.item_episode_count",
            isinstance(tv_row, dict) and tv_row.get("episode_count") == 2,
            f"row={tv_row}",
            gate="G4",
        )
        ep1 = next((f for f in files2 if f.get("file_path") == ep1_path), None)
        ep2 = next((f for f in files2 if f.get("file_path") == ep2_path), None)
        if isinstance(ep1, dict):
            rec.check(
                "probe.tv_episode1_fields",
                ep1.get("resolution") == "1080p" and ep1.get("video_codec") == "h264" and ep1.get("season_number") == 1 and ep1.get("episode_number") == 1,
                f"res={ep1.get('resolution')!r} codec={ep1.get('video_codec')!r} s={ep1.get('season_number')} e={ep1.get('episode_number')}",
                gate="G6",
            )
        if isinstance(ep2, dict):
            rec.check(
                "strm.no_probe_spec_fields",
                ep2.get("resolution") in (None, "") and ep2.get("video_codec") in (None, "") and ep2.get("duration_seconds") in (None, 0)
                and ep2.get("season_number") == 1 and ep2.get("episode_number") == 2,
                f"ep2={{res={ep2.get('resolution')!r}, codec={ep2.get('video_codec')!r}, duration={ep2.get('duration_seconds')!r}, s={ep2.get('season_number')}, e={ep2.get('episode_number')}, container={ep2.get('container')!r}}}",
                gate="G4",
            )
    except Exception as exc:  # noqa: BLE001
        rec.check("tv.item", False, str(exc), gate="G4")

    # ffprobe shim log assertions (proves real external binary usage + strm not probed).
    if args.ffprobe_log and args.ffprobe_log.is_file():
        log_entries = _read_jsonl(args.ffprobe_log)
        targets = [str(e.get("target") or "") for e in log_entries]
        rec.check(
            "probe.ffprobe_shim_used_for_mkv",
            any(Path(str(movie_media.get("path"))).name == Path(t).name for t in targets) and any(Path(str((tv_media.get("episode1") or {}).get("path"))).name == Path(t).name for t in targets),
            f"probed_targets_sample={targets[:8]}",
            gate="G6",
            evidence={"targets": targets[:50], "invocations": len(log_entries)},
        )
        rec.check(
            "probe.ffprobe_shim_never_calls_strm",
            not any(t.lower().endswith(".strm") for t in targets),
            f"strm targets={[t for t in targets if t.lower().endswith('.strm')]}",
            gate="G6",
        )
        rec.check(
            "probe.ffprobe_shim_requested_chapters",
            any(any("-show_chapters" == str(a) for a in (e.get("argv") or [])) for e in log_entries),
            f"argv_sample={(log_entries[0].get('argv') if log_entries else [])[:15]}",
            gate="G6",
        )
        rec.check(
            "probe.ffprobe_shim_attempted_junk_file",
            any("junk-video" in t for t in targets),
            f"junk_targets={[t for t in targets if 'junk' in t]}",
            gate="G6",
        )
    else:
        rec.skip("probe.ffprobe_shim_log", "--ffprobe-log not supplied or file missing", gate="G6", severity="warning")

    # ------------------------------------------------------------------
    # 3. Scrape config (partial update/effective/validation/reset)
    # ------------------------------------------------------------------
    try:
        cfg, _, _, _ = unwrap(session, "GET", "/api/v1/scrape/config")
        setting = (cfg or {}).get("setting") or {}
        effective = (cfg or {}).get("effective") or {}
        rec.check(
            "scrape.config_default_shape",
            isinstance(cfg, dict) and isinstance(setting, dict) and isinstance(effective, dict)
            and setting.get("language_priority") == []
            and effective.get("language_priority") == ["zh-CN", "en-US"]
            and effective.get("poster_size") == "original"
            and effective.get("backdrop_size") == "original"
            and effective.get("still_size") == "original"
            and effective.get("image_quality") == "original",
            f"setting.language_priority={setting.get('language_priority')!r} effective={ {k: effective.get(k) for k in ('language_priority','poster_size','backdrop_size','still_size','image_quality')} }",
            gate="G6",
        )
        updated, _, _, _ = unwrap(
            session,
            "PUT",
            "/api/v1/scrape/config",
            body={"language_priority": ["ja-JP", "en-US"], "poster_mode": "language"},
        )
        up_setting = (updated or {}).get("setting") or {}
        up_effective = (updated or {}).get("effective") or {}
        rec.check(
            "scrape.config_partial_update",
            up_setting.get("language_priority") == ["ja-JP", "en-US"]
            and up_setting.get("poster_mode") == "language"
            and up_setting.get("cert_country_priority") == ["CN", "US"]
            and up_effective.get("language_priority") == ["ja-JP", "en-US"]
            and up_effective.get("poster_size") == "original",
            f"setting={{lang={up_setting.get('language_priority')}, poster_mode={up_setting.get('poster_mode')}, cert={up_setting.get('cert_country_priority')}}} effective={{lang={up_effective.get('language_priority')}, poster={up_effective.get('poster_size')}}}",
            gate="G6",
        )
        reloaded, _, _, _ = unwrap(session, "GET", "/api/v1/scrape/config")
        rec.check(
            "scrape.config_persisted",
            ((reloaded or {}).get("setting") or {}).get("poster_mode") == "language"
            and ((reloaded or {}).get("setting") or {}).get("language_priority") == ["ja-JP", "en-US"],
            f"reloaded setting={str((reloaded or {}).get('setting'))[:300]}",
            gate="G6",
        )
        for label, badge in (
            ("bad_language", {"language_priority": ["chinese"]}),
            ("bad_poster_size", {"poster_size": "w9999"}),
            ("bad_poster_mode", {"poster_mode": "fancy"}),
            ("empty_poster_langs", {"poster_language_priority": []}),
            ("bad_cert_country", {"cert_country_priority": ["cn!"]}),
        ):
            status, parsed, _, raw = request_json(session, "PUT", "/api/v1/scrape/config", body=badge)
            rec.check(
                f"scrape.config_validation_{label}",
                status in (400, 422) and not (isinstance(parsed, dict) and parsed.get("success") is True),
                f"status={status} body={raw[:200]!r}",
                gate="G6",
            )
        after_bad, _, _, _ = unwrap(session, "GET", "/api/v1/scrape/config")
        rec.check(
            "scrape.config_validation_leaves_config_unchanged",
            ((after_bad or {}).get("setting") or {}).get("poster_mode") == "language"
            and ((after_bad or {}).get("setting") or {}).get("language_priority") == ["ja-JP", "en-US"],
            f"setting={str((after_bad or {}).get('setting'))[:250]}",
            gate="G6",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("scrape.config", False, str(exc), gate="G6")

    # ------------------------------------------------------------------
    # 4. Metadata refresh: item (job, fake upstream language, NFO mirror)
    #    and library (progress/stop shape)
    # ------------------------------------------------------------------
    upstream_start = len(_read_jsonl(args.fake_upstream_log)) if args.fake_upstream_log and args.fake_upstream_log.is_file() else 0
    try:
        status, parsed, _, raw = request_json(
            session, "POST", f"/api/v1/libraries/{movies_id}/items/{movie_item_id}/metadata/refresh"
        )
        rec.check(
            "metadata.item_refresh_202",
            status == 202 and isinstance(parsed, dict) and parsed.get("success") is True,
            f"status={status} body={raw[:220]!r}",
            gate="G6",
        )
        data = data_of(parsed) or {}
        rec.check(
            "metadata.item_refresh_shape",
            bool(data.get("job_id")) and data.get("started") is True and isinstance(data.get("created"), bool),
            f"data={data}",
            gate="G6",
        )
        job_id = data.get("job_id")
        if isinstance(job_id, str) and job_id:
            job = wait_job(session, job_id, timeout=args.job_timeout)
            rec.check(
                "metadata.item_refresh_job_succeeded",
                isinstance(job, dict) and job.get("status") == "succeeded",
                f"job_id={job_id} status={job.get('status') if isinstance(job,dict) else None} error={job.get('error') if isinstance(job,dict) else None}",
                gate="G6",
                evidence={"job": job},
            )
            if isinstance(job, dict) and job.get("job_type") != "media.metadata.refresh":
                rec.check(
                    "metadata.item_refresh_job_type",
                    False,
                    f"job_type={job.get('job_type')!r} (reference uses 'media.metadata.refresh')",
                    gate="G6",
                    severity="warning",
                )
        # item detail should be refreshed and NFO full content written into media dir
        refreshed = _item_detail(session, movies_id, movie_item_id)
        poster_url = refreshed.get("poster_url") or ""
        rec.check(
            "metadata.item_refreshed_poster",
            "/fixture-poster.jpg" in str(poster_url),
            f"poster_url={poster_url!r}",
            gate="G6",
        )
        nfo_path = Path(str(movie_media.get("nfo_path") or ""))
        nfo_text = nfo_path.read_text(encoding="utf-8", errors="replace") if nfo_path.is_file() else ""
        rec.check(
            "nfo.movie_mirror_written",
            nfo_path.is_file() and "<tmdbid>300</tmdbid>" in nfo_text and "<movie>" in nfo_text and "某电影" in nfo_text,
            f"nfo_path={nfo_path} exists={nfo_path.is_file()} text_head={nfo_text[:200]!r}",
            gate="G6",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("metadata.item_refresh", False, str(exc), gate="G6")

    if args.fake_upstream_log and args.fake_upstream_log.is_file():
        entries = _read_jsonl(args.fake_upstream_log)[upstream_start:]
        movie_reqs = [e for e in entries if e.get("method") == "GET" and e.get("path") == "/3/movie/300"]
        langs = []
        for e in movie_reqs:
            langs.extend((e.get("query") or {}).get("language") or [])
        rec.check(
            "scrape.fake_upstream_movie300_fetched_with_config_language",
            bool(movie_reqs) and "ja-JP" in langs and all(e.get("status") == 200 for e in movie_reqs),
            f"requests={[(e.get('path'), e.get('query'), e.get('status')) for e in movie_reqs[:4]]} langs={langs[:8]}",
            gate="G6",
            evidence={"requests": [{k: e.get(k) for k in ("path", "query", "status")} for e in entries[:40]]},
        )
    else:
        rec.skip("scrape.fake_upstream_log", "--fake-upstream-log not supplied or file missing", gate="G6", severity="warning")

    # library metadata refresh + progress + stop (idle stop must error)
    try:
        status, parsed, _, raw = request_json(session, "POST", f"/api/v1/libraries/{tv_id}/metadata/refresh")
        data = data_of(parsed) or {}
        job_id = data.get("job_id")
        rec.check(
            "metadata.library_refresh_202",
            status == 202 and isinstance(parsed, dict) and parsed.get("success") is True and bool(job_id),
            f"status={status} data={data} body={raw[:220]!r}",
            gate="G6",
        )
        if isinstance(job_id, str) and job_id:
            job = wait_job(session, job_id, timeout=args.job_timeout)
            rec.check(
                "metadata.library_refresh_job_succeeded",
                isinstance(job, dict) and job.get("status") == "succeeded" and job.get("job_type") == "library.metadata.refresh",
                f"job_id={job_id} status={job.get('status') if isinstance(job,dict) else None} job_type={job.get('job_type') if isinstance(job,dict) else None!r} error={job.get('error') if isinstance(job,dict) else None}",
                gate="G6",
            )
        progress, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{tv_id}/metadata/refresh/progress")
        _check_required(rec, "metadata.progress_shape", progress, ["refreshing"], "G6")
        rec.check(
            "metadata.progress_idle_false",
            isinstance(progress, dict) and progress.get("refreshing") is False,
            f"progress={progress}",
            gate="G6",
        )
        status_stop, raw_stop, _ = session.request("POST", f"/api/v1/libraries/{tv_id}/metadata/refresh/stop")
        rec.check(
            "metadata.stop_idle_errors",
            status_stop in (400, 404, 409, 422) and not error_envelope_problems(raw_stop, status_stop) if status_stop in (400, 409) else status_stop in (400, 404, 409, 422),
            f"status={status_stop} body={raw_stop[:200]!r}",
            gate="G6",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("metadata.library_refresh", False, str(exc), gate="G6")

    # reset language_priority to default empty (keep poster_mode language)
    try:
        reset_cfg, _, _, _ = unwrap(session, "PUT", "/api/v1/scrape/config", body={"language_priority": []})
        rec.check(
            "scrape.config_reset_language_follows_env",
            ((reset_cfg or {}).get("setting") or {}).get("language_priority") == []
            and ((reset_cfg or {}).get("effective") or {}).get("language_priority") == ["zh-CN", "en-US"]
            and ((reset_cfg or {}).get("setting") or {}).get("poster_mode") == "language",
            f"setting={str((reset_cfg or {}).get('setting'))[:220]} effective={str((reset_cfg or {}).get('effective'))[:220]}",
            gate="G6",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("scrape.config_reset", False, str(exc), gate="G6")

    # ------------------------------------------------------------------
    # 5. Reidentify preview + result
    # ------------------------------------------------------------------
    try:
        preview, _, _, _ = unwrap(session, "POST", f"/api/v1/libraries/{movies_id}/items/{movie_item_id}/reidentification-preview")
        _check_required(rec, "reidentify.preview_shape", preview, ["current", "movie", "groups"], "G6")
        rec.check(
            "reidentify.preview_current",
            isinstance(preview, dict) and isinstance(preview.get("current"), dict) and preview["current"].get("media_item_id") == movie_item_id,
            f"current={((preview or {}).get('current'))}",
            gate="G6",
        )
        result, _, _, _ = unwrap(session, "POST", f"/api/v1/libraries/{movies_id}/items/{movie_item_id}/reidentifications")
        _check_required(
            rec,
            "reidentify.result_shape",
            result,
            ["total", "identified", "unidentified", "skipped_missing", "changed", "message"],
            "G6",
        )
        rec.check(
            "reidentify.result_same_identity",
            isinstance(result, dict)
            and isinstance(result.get("total"), int)
            and result.get("total") >= 2
            and result.get("changed") is False
            and result.get("identified") == result.get("total")
            and isinstance(result.get("message"), str)
            and bool(result["message"]),
            f"result={result}",
            gate="G6",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("reidentify", False, str(exc), gate="G6")

    # ------------------------------------------------------------------
    # 6. Organize: preview (rename + conflict skip) -> start job -> disk/ledger moved
    # ------------------------------------------------------------------
    attempted_organize = False
    try:
        # Occupy the same-item version target with an untracked file so the
        # Incoming copy hits the real target-conflict skip path (legacy
        # multi-version rule labels the additional version by its probed
        # resolution, 1080p for the deterministic ffprobe shim).
        conflict_v2_target = Path(str(movie_media.get("path"))).with_name(
            Path(str(movie_media.get("path"))).stem + " - 1080p.mkv"
        )
        conflict_v2_target.write_bytes(b"untracked-conflict-target")
        preview, _, _, _ = unwrap(session, "POST", f"/api/v1/libraries/{movies_id}/file-organization-preview")
        _check_required(rec, "organize.preview_shape", preview, ["total", "already_ok", "renames", "skips"], "G5")
        renames = preview.get("renames") if isinstance(preview, dict) else []
        skips = preview.get("skips") if isinstance(preview, dict) else []
        organize_src = str(organize_media.get("path"))
        organize_target = str(organize_media.get("expected_target_path"))
        rename_entry = next((r for r in (renames or []) if isinstance(r, dict) and r.get("source_path") == organize_src), None)
        conflict_src = str(conflict_media.get("path"))
        skip_entry = next((s for s in (skips or []) if isinstance(s, dict) and s.get("file_path") == conflict_src), None)
        rec.check(
            "organize.preview_rename_planned",
            isinstance(rename_entry, dict)
            and rename_entry.get("target_path") == organize_target
            and rename_entry.get("source_rel") in ("OldName/整理测试电影.2021.1080p.mkv",)
            and rename_entry.get("target_rel") in ("整理测试电影 (2021)/整理测试电影 (2021).mkv",),
            f"rename={rename_entry} expected_target={organize_target} renames={renames[:3]}",
            gate="G7",
        )
        rec.check(
            "organize.preview_conflict_skipped",
            isinstance(skip_entry, dict) and bool(skip_entry.get("reason")),
            f"skip={skip_entry} skips={skips[:5]}",
            gate="G7",
        )
        rec.check(
            "organize.preview_no_side_effects",
            Path(organize_src).is_file() and not Path(organize_target).exists() and Path(conflict_src).is_file(),
            f"src_exists={Path(organize_src).is_file()} target_exists={Path(organize_target).exists()} conflict_exists={Path(conflict_src).is_file()}",
            gate="G7",
        )
        attempted_organize = True
        status, parsed, _, raw = request_json(session, "POST", f"/api/v1/libraries/{movies_id}/file-organizations")
        data = data_of(parsed) or {}
        rec.check(
            "organize.start_202",
            status == 202 and isinstance(parsed, dict) and parsed.get("success") is True and bool(data.get("job_id")),
            f"status={status} data={data} body={raw[:220]!r}",
            gate="G7",
        )
        job_id = data.get("job_id")
        if isinstance(job_id, str) and job_id:
            job = wait_job(session, job_id, timeout=args.job_timeout)
            rec.check(
                "organize.job_succeeded",
                isinstance(job, dict) and job.get("status") == "succeeded" and job.get("job_type") == "library.organize",
                f"job_id={job_id} status={job.get('status') if isinstance(job,dict) else None} job_type={job.get('job_type') if isinstance(job,dict) else None!r} error={job.get('error') if isinstance(job,dict) else None}",
                gate="G7",
            )
        rec.check(
            "organize.file_moved_on_disk",
            not Path(organize_src).exists() and Path(organize_target).is_file(),
            f"src_exists={Path(organize_src).exists()} target_exists={Path(organize_target).is_file()} target={organize_target}",
            gate="G7",
        )
        rec.check(
            "organize.conflict_file_untouched",
            Path(conflict_src).is_file(),
            f"conflict_exists={Path(conflict_src).is_file()}",
            gate="G7",
        )
        if new_item is not None:
            detail301 = _item_detail(session, movies_id, int(new_item["media_item_id"]))
            paths301 = _file_paths(detail301)
            rec.check(
                "organize.ledger_path_updated",
                organize_target in paths301 and organize_src not in paths301,
                f"files={paths301}",
                gate="G7",
            )
        # sidecars (if any) should have moved with the entry; NFO should exist under target dir
        target_nfo = Path(organize_target).parent / "movie.nfo"
        rec.check(
            "organize.target_nfo_mirrored",
            target_nfo.is_file(),
            f"target_nfo={target_nfo} exists={target_nfo.is_file()}",
            gate="G7",
            severity="warning",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("organize", False, str(exc), gate="G7")

    # ------------------------------------------------------------------
    # 7. Identification queue: unidentified/ignored/ignore/restore/
    #    single claim/batch claim/mark-as-extras/ignore-all
    # ------------------------------------------------------------------
    file_ids: dict[str, int] = {}
    try:
        unid, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/unidentified-files?library_id={movies_id}")
        unid_files = _flatten_groups(unid)
        unid_paths = {str(f.get("file_path")): f for f in unid_files}
        expected_unid_paths = [str((unid_media.get(k) or {}).get("path")) for k in ("junk", "ignore_me", "ignore_all", "claim_single", "claim_batch_1", "claim_batch_2")]
        rec.check(
            "identify.unidentified_queue_has_expected_files",
            all(p in unid_paths for p in expected_unid_paths if p),
            f"expected_missing={[p for p in expected_unid_paths if p and p not in unid_paths]} got={sorted(unid_paths)[:12]}",
            gate="G4",
        )
        rec.check(
            "identify.unidentified_queue_skips_hidden_and_system",
            not any((".hidden/" in p or "@eaDir/" in p) for p in unid_paths),
            f"hidden_in_queue={[p for p in unid_paths if '.hidden/' in p or '@eaDir/' in p]}",
            gate="G4",
        )
        rec.check(
            "identify.unidentified_group_shape",
            isinstance(unid, list) and bool(unid) and isinstance(unid[0], dict)
            and all(k in unid[0] for k in ("key", "label", "library_id", "library_name", "file_count", "total_size_bytes", "files")),
            f"groups={len(unid) if isinstance(unid,list) else None} first_keys={sorted(unid[0]) if isinstance(unid,list) and unid and isinstance(unid[0],dict) else None}",
            gate="G4",
        )
        for key, path in (
            ("ignore_me", (unid_media.get("ignore_me") or {}).get("path")),
            ("ignore_all", (unid_media.get("ignore_all") or {}).get("path")),
            ("claim_single", (unid_media.get("claim_single") or {}).get("path")),
            ("claim_batch_1", (unid_media.get("claim_batch_1") or {}).get("path")),
            ("claim_batch_2", (unid_media.get("claim_batch_2") or {}).get("path")),
            ("junk", (unid_media.get("junk") or {}).get("path")),
        ):
            row = unid_paths.get(str(path))
            if isinstance(row, dict) and isinstance(row.get("id"), int):
                file_ids[key] = row["id"]
        rec.check(
            "identify.unidentified_file_ids_found",
            len(file_ids) >= 5,
            f"found={sorted(file_ids)}",
            gate="G4",
        )
        rec.check(
            "identify.unidentified_has_reason_or_code",
            all(bool((f.get("reason") or f.get("code") or f.get("_group_code"))) for f in unid_files if isinstance(f, dict)),
            f"missing_reason_files={[f.get('file_path') for f in unid_files if isinstance(f, dict) and not (f.get('reason') or f.get('code') or f.get('_group_code'))][:5]}",
            gate="G4",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("identify.list_unidentified", False, str(exc), gate="G4")

    # ignore -> restored
    if "ignore_me" in file_ids:
        fid = file_ids["ignore_me"]
        try:
            unwrap(session, "POST", f"/api/v1/libraries/identification/files/{fid}/ignore")
            unid2, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/unidentified-files?library_id={movies_id}")
            ign2, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/ignored-files?library_id={movies_id}")
            rec.check(
                "identify.ignore_moves_file_to_ignored",
                str((unid_media.get("ignore_me") or {}).get("path")) not in {str(f.get("file_path")) for f in _flatten_groups(unid2)}
                and str((unid_media.get("ignore_me") or {}).get("path")) in {str(f.get("file_path")) for f in _flatten_groups(ign2)},
                f"unid_paths={sorted({str(f.get('file_path')) for f in _flatten_groups(unid2)})[:8]} ignored_paths={sorted({str(f.get('file_path')) for f in _flatten_groups(ign2)})[:8]}",
                gate="G4",
            )
            restored, _, _, _ = unwrap(
                session, "POST", "/api/v1/libraries/identification/ignored-file-restorations", body={"file_ids": [fid]}
            )
            unid3, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/unidentified-files?library_id={movies_id}")
            rec.check(
                "identify.restore_returns_file_to_unidentified",
                isinstance(restored, dict)
                and str((unid_media.get("ignore_me") or {}).get("path")) in {str(f.get("file_path")) for f in _flatten_groups(unid3)},
                f"response={restored} unid_paths={sorted({str(f.get('file_path')) for f in _flatten_groups(unid3)})[:8]}",
                gate="G4",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("identify.ignore_restore", False, str(exc), gate="G4")

    item301_id = int(new_item["media_item_id"]) if isinstance(new_item, dict) else None
    if item301_id is not None and "claim_single" in file_ids:
        try:
            fid = file_ids["claim_single"]
            unwrap(
                session,
                "POST",
                f"/api/v1/libraries/identification/files/{fid}/title-assignment",
                body={"title_ref": f"tmdb:movie:{expected_new_tmdb}", "season_number": 0, "episode_number": 0},
            )
            detail = _item_detail(session, movies_id, item301_id)
            unid_now, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/unidentified-files?library_id={movies_id}")
            rec.check(
                "identify.single_claim_attaches_file_to_title",
                str((unid_media.get("claim_single") or {}).get("path")) in _file_paths(detail)
                and str((unid_media.get("claim_single") or {}).get("path")) not in {str(f.get("file_path")) for f in _flatten_groups(unid_now)},
                f"item_files={_file_paths(detail)} still_unidentified={[f.get('file_path') for f in _flatten_groups(unid_now)]}",
                gate="G4",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("identify.single_claim", False, str(exc), gate="G4")

    if item301_id is not None and "claim_batch_1" in file_ids and "claim_batch_2" in file_ids:
        try:
            ids_batch = [file_ids["claim_batch_1"], file_ids["claim_batch_2"]]
            data, _, _, _ = unwrap(
                session,
                "POST",
                "/api/v1/libraries/identification/file-title-assignments",
                body={"file_ids": ids_batch, "title_ref": f"tmdb:movie:{expected_new_tmdb}"},
            )
            detail = _item_detail(session, movies_id, item301_id)
            paths = _file_paths(detail)
            rec.check(
                "identify.batch_claim_attaches_files",
                isinstance(data, dict) and int(data.get("claimed") or 0) >= 2
                and str((unid_media.get("claim_batch_1") or {}).get("path")) in paths
                and str((unid_media.get("claim_batch_2") or {}).get("path")) in paths,
                f"claimed={data} files={paths}",
                gate="G4",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("identify.batch_claim", False, str(exc), gate="G4")

    if item301_id is not None and "claim_single" in file_ids:
        try:
            fid = file_ids["claim_single"]
            data, _, _, _ = unwrap(
                session, "POST", "/api/v1/libraries/identification/files/mark-as-extras", body={"file_ids": [fid]}
            )
            detail = _item_detail(session, movies_id, item301_id)
            ign, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/ignored-files?library_id={movies_id}")
            rec.check(
                "identify.mark_as_extras_detaches_and_ignores",
                isinstance(data, dict) and int(data.get("detached") or 0) >= 1
                and str((unid_media.get("claim_single") or {}).get("path")) not in _file_paths(detail)
                and str((unid_media.get("claim_single") or {}).get("path")) in {str(f.get("file_path")) for f in _flatten_groups(ign)},
                f"data={data} item_files={_file_paths(detail)} ignored_paths={sorted({str(f.get('file_path')) for f in _flatten_groups(ign)})[:8]}",
                gate="G4",
            )
            # restore it so the ignore-all step below is deterministic (includes it or not either way)
            unwrap(session, "POST", "/api/v1/libraries/identification/ignored-file-restorations", body={"file_ids": [fid]})
        except Exception as exc:  # noqa: BLE001
            rec.check("identify.mark_as_extras", False, str(exc), gate="G4")

    try:
        data, _, _, _ = unwrap(
            session, "POST", "/api/v1/libraries/identification/unidentified-file-ignores", body={"library_id": movies_id}
        )
        unid_after, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/unidentified-files?library_id={movies_id}")
        ign_after, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/identification/ignored-files?library_id={movies_id}")
        rec.check(
            "identify.ignore_all_clears_unidentified",
            isinstance(data, dict) and int(data.get("cleared") or 0) >= 1
            and not [f for f in _flatten_groups(unid_after) if f.get("library_id") == movies_id]
            and len(_flatten_groups(ign_after)) >= 1,
            f"response={data} unid_remaining={len(_flatten_groups(unid_after))} ignored={len(_flatten_groups(ign_after))}",
            gate="G4",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("identify.ignore_all", False, str(exc), gate="G4")

    # ------------------------------------------------------------------
    # 8. Recycle bin: list shape/filters -> batch restore -> per-file purge
    #    -> batch purge
    # ------------------------------------------------------------------
    trash_restore = trash_state.get("restore") or {}
    trash_purge = trash_state.get("purge") or {}
    trash_batch = trash_state.get("batch_purge") or {}
    try:
        bin_data, _, _, _ = unwrap(session, "GET", "/api/v1/libraries/trashed-files")
        _check_required(
            rec,
            "recycle.list_shape",
            bin_data,
            ["total_files", "total_items", "total_bytes", "due_within_24h", "kept_in_place", "by_library", "by_reason", "items"],
            "G7",
        )
        bin_files = _flatten_trash(bin_data)
        bin_ids = _trash_ids(bin_data)
        rec.check(
            "recycle.list_contains_seeded_rows",
            {trash_restore.get("id"), trash_purge.get("id"), trash_batch.get("id")}.issubset(bin_ids)
            and int(bin_data.get("total_files") or 0) >= 3,
            f"ids={sorted(bin_ids)} total_files={bin_data.get('total_files') if isinstance(bin_data,dict) else None}",
            gate="G7",
        )
        row_restore = next((f for f in bin_files if f.get("id") == trash_restore.get("id")), None)
        if isinstance(row_restore, dict):
            rec.check(
                "recycle.row_fields",
                row_restore.get("reason") == "manual"
                and row_restore.get("trash_original_path") == trash_restore.get("original_path")
                and row_restore.get("kept_in_place") is False
                and bool(row_restore.get("file_name"))
                and row_restore.get("size_bytes") == 1024,
                f"row={row_restore}",
                gate="G7",
            )
        filtered, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/trashed-files?library_id={movies_id}&reason=manual&limit=50&offset=0")
        rec.check(
            "recycle.list_filter_library_reason",
            isinstance(filtered, dict) and int(filtered.get("total_files") or 0) >= 3,
            f"filtered_total={filtered.get('total_files') if isinstance(filtered,dict) else None} by_reason={filtered.get('by_reason') if isinstance(filtered,dict) else None}",
            gate="G7",
        )
        # batch restore id 101
        result, _, _, _ = unwrap(
            session, "POST", "/api/v1/libraries/trashed-files/restore", body={"ids": [trash_restore.get("id")]}
        )
        after_restore, _, _, _ = unwrap(session, "GET", "/api/v1/libraries/trashed-files")
        rec.check(
            "recycle.restore_moves_file_home_and_clears_row",
            isinstance(result, dict) and int(result.get("done") or 0) >= 1
            and Path(str(trash_restore.get("original_path"))).is_file()
            and not Path(str(trash_restore.get("file_path"))).exists()
            and trash_restore.get("id") not in _trash_ids(after_restore),
            f"result={result} original_exists={Path(str(trash_restore.get('original_path'))).is_file()} trash_exists={Path(str(trash_restore.get('file_path'))).exists()} ids_after={sorted(_trash_ids(after_restore))}",
            gate="G7",
            evidence={"result": result},
        )
        # per-file purge id 102 through item path
        result2, _, _, _ = unwrap(
            session,
            "POST",
            f"/api/v1/libraries/{movies_id}/items/{movie_item_id}/files/{trash_purge.get('id')}/purge",
        )
        after_purge, _, _, _ = unwrap(session, "GET", "/api/v1/libraries/trashed-files")
        rec.check(
            "recycle.per_file_purge_deletes_physical_and_row",
            isinstance(result2, dict)
            and not Path(str(trash_purge.get("file_path"))).exists()
            and trash_purge.get("id") not in _trash_ids(after_purge),
            f"result={result2} trash_exists={Path(str(trash_purge.get('file_path'))).exists()} ids_after={sorted(_trash_ids(after_purge))}",
            gate="G7",
            evidence={"result": result2},
        )
        # batch purge id 103
        result3, _, _, _ = unwrap(
            session, "POST", "/api/v1/libraries/trashed-files/purge", body={"ids": [trash_batch.get("id")]}
        )
        after_batch, _, _, _ = unwrap(session, "GET", "/api/v1/libraries/trashed-files")
        rec.check(
            "recycle.batch_purge_deletes_physical_and_row",
            isinstance(result3, dict) and int(result3.get("done") or 0) >= 1
            and not Path(str(trash_batch.get("file_path"))).exists()
            and trash_batch.get("id") not in _trash_ids(after_batch),
            f"result={result3} trash_exists={Path(str(trash_batch.get('file_path'))).exists()} ids_after={sorted(_trash_ids(after_batch))}",
            gate="G7",
            evidence={"result": result3},
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("recycle", False, str(exc), gate="G7")

    # ------------------------------------------------------------------
    # 9. Delete: previews (no side effects), dry-run, file delete, item delete
    # ------------------------------------------------------------------
    if item301_id is not None:
        try:
            preview, _, _, _ = unwrap(session, "GET", f"/api/v1/libraries/{movies_id}/items/{item301_id}/delete-preview")
            _check_required(rec, "delete.preview_shape", preview, ["whole_item", "plan", "linked_bytes"], "G7")
            plan = (preview or {}).get("plan")
            rec.check(
                "delete.preview_plan_and_side_effect_free",
                isinstance(preview, dict)
                and preview.get("whole_item") is True
                and isinstance(plan, dict)
                and plan.get("dry_run") is True
                and isinstance(plan.get("rows_deleted"), int)
                and plan.get("rows_deleted") >= 1
                and isinstance(preview.get("linked_bytes"), int)
                and Path(str(organize_media.get("expected_target_path"))).is_file(),
                f"preview={str(preview)[:400]} target_exists={Path(str(organize_media.get('expected_target_path'))).is_file()}",
                gate="G7",
            )
            dry, _, _, _ = unwrap(
                session, "DELETE", f"/api/v1/libraries/{movies_id}/items/{item301_id}?dry_run=true"
            )
            _check_required(rec, "delete.item_dry_run_shape", dry, ["removed_paths", "rows_deleted", "freed_bytes"], "G7")
            rec.check(
                "delete.item_dry_run_no_side_effects",
                isinstance(dry, dict)
                and dry.get("dry_run") is True
                and isinstance(dry.get("removed_paths"), list)
                and len(dry.get("removed_paths") or []) >= 1
                and int(dry.get("rows_deleted") or 0) >= 1
                and Path(str(organize_media.get("expected_target_path"))).is_file(),
                f"dry={str(dry)[:400]}",
                gate="G7",
            )
            # per-file delete preview + dry run + real (use one claimed batch file)
            detail_before = _item_detail(session, movies_id, item301_id)
            files_before = [f for f in (detail_before.get("files") or []) if isinstance(f, dict)]
            batch_path = str((unid_media.get("claim_batch_1") or {}).get("path"))
            target_file = next((f for f in files_before if f.get("file_path") == batch_path), None)
            if isinstance(target_file, dict) and isinstance(target_file.get("id"), int):
                fid = target_file["id"]
                file_preview, _, _, _ = unwrap(
                    session, "GET", f"/api/v1/libraries/{movies_id}/items/{item301_id}/delete-preview?file_id={fid}"
                )
                rec.check(
                    "delete.file_preview_whole_item_false",
                    isinstance(file_preview, dict) and file_preview.get("whole_item") is False,
                    f"file_preview={str(file_preview)[:300]}",
                    gate="G7",
                )
                file_dry, _, _, _ = unwrap(
                    session, "DELETE", f"/api/v1/libraries/{movies_id}/items/{item301_id}/files/{fid}?dry_run=true"
                )
                rec.check(
                    "delete.file_dry_run_no_side_effects",
                    isinstance(file_dry, dict)
                    and file_dry.get("dry_run") is True
                    and batch_path in (file_dry.get("removed_paths") or [])
                    and Path(batch_path).is_file(),
                    f"file_dry={str(file_dry)[:300]} exists={Path(batch_path).is_file()}",
                    gate="G7",
                )
                file_real, _, _, _ = unwrap(
                    session, "DELETE", f"/api/v1/libraries/{movies_id}/items/{item301_id}/files/{fid}"
                )
                rec.check(
                    "delete.file_real_removes_disk_and_row",
                    isinstance(file_real, dict)
                    and file_real.get("dry_run") is False
                    and batch_path in (file_real.get("removed_paths") or [])
                    and not Path(batch_path).exists(),
                    f"file_real={str(file_real)[:300]} exists={Path(batch_path).exists()}",
                    gate="G7",
                    evidence={"result": file_real},
                )
            else:
                rec.check("delete.file_preview", False, f"claimed batch file not found in item files: {[f.get('file_path') for f in files_before]}", gate="G7")

            # real item delete removes remaining files and item row
            remaining_paths = _file_paths(_item_detail(session, movies_id, item301_id))
            real, _, _, _ = unwrap(session, "DELETE", f"/api/v1/libraries/{movies_id}/items/{item301_id}")
            rec.check(
                "delete.item_real_result",
                isinstance(real, dict)
                and real.get("dry_run") is False
                and isinstance(real.get("removed_paths"), list)
                and len(real.get("removed_paths") or []) >= 1
                and int(real.get("rows_deleted") or 0) >= 1
                and all(not Path(p).exists() for p in (real.get("removed_paths") or [])),
                f"real={str(real)[:400]}",
                gate="G7",
                evidence={"result": real, "remaining_paths_before_delete": remaining_paths},
            )
            rec.check(
                "delete.item_remaining_files_removed",
                all(not Path(p).exists() for p in remaining_paths if p),
                f"remaining_paths={[(p, Path(p).exists()) for p in remaining_paths]}",
                gate="G7",
            )
            status2, raw2, _ = session.request("GET", f"/api/v1/libraries/{movies_id}/items/{item301_id}")
            rec.check(
                "delete.item_gone_404",
                status2 == 404 and not error_envelope_problems(raw2, status2),
                f"status={status2} body={raw2[:200]!r}",
                gate="G7",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("delete", False, str(exc), gate="G7")

    return rec.finish(json_out=args.json_out, extra={"base": args.base, "fixture_state": str(args.fixture_state)})


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
