#!/usr/bin/env python3
"""Prepare a disposable acceptance seed DB copy with deterministic M2 fixtures.

Modifies ONLY the SQLite database copy given by ``--db`` and files under
``--media-dir``. Never point it at production data. Run it after
``go run ./cmd/seeddb -profile acceptance`` and BEFORE starting the candidate
or Python reference; then copy the prepared DB directory to fresh ref/cand
copies.

What it does (idempotent per DB copy):
  * points the acceptance seed's movie library (id 1) and tv library (id 2)
    at ``<media>/movies`` and ``<media>/tv``; clears the seed's placeholder
    ``library_file`` rows (their /media/acceptance paths do not exist) and
    resets stats so a real scan recomputes them;
  * writes a deterministic media tree: NFO-anchored movie + sidecar, a movie
    whose parsed name needs organize rename, a conflicting organize target,
    a TV show with tvshow.nfo + one .mkv and one .strm episode, hidden/system
    files that must be skipped, and several unidentified/claimable files
    (one whose name makes the ffprobe shim fail deterministically);
  * seeds three recycled rows under ``<root>/.movieclaw-trash`` for recycle-bin
    list/restore/per-file purge/batch purge tests;
  * seeds two deterministic job rows: a failed ``library.scan`` job
    (``m2-failed-job``, events created+failed) and a queued far-future
    ``library.scan`` job (``m2-queued-job``, available_at 2099) for
    cancel/SSE/retry tests.

Usage:
  python3 server/acceptance/m2-verify/prepare_fixture.py \
      --db "$BASE/base-data/movieclaw.db" --media-dir "$BASE/media" \
      --profile manifest --json-out "$BASE/fixture_state.json"
"""

from __future__ import annotations

import argparse
import json
import sqlite3
import sys
import time
from datetime import datetime, timedelta, timezone
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import main_wrapper  # noqa: E402

SEED_MOVIE_LIBRARY = 1
SEED_TV_LIBRARY = 2
TRASHED_RESTORE_ID = 101
TRASHED_PURGE_ID = 102
TRASHED_BATCH_PURGE_ID = 103
SEED_FAILED_JOB_ID = "m2-failed-job"
SEED_QUEUED_JOB_ID = "m2-queued-job"
SEED_TS = "2026-01-01 00:00:00.000000"
SEED_MTIME_NS = 1767225600000000000
TRASH_RESTORE_NAME = "restore-me.mkv"
TRASH_PURGE_NAME = "purge-me.mkv"
TRASH_BATCH_PURGE_NAME = "batch-purge-me.mkv"
STRM_URL = "https://pan.example.com/ep2.mkv"
FILE_SIZE = 64 * 1024
SIDECAR_SIZE = 256


def _fmt(dt: datetime) -> str:
    return dt.strftime("%Y-%m-%d %H:%M:%S.%f")


def _now() -> str:
    return _fmt(datetime.now(timezone.utc))


def _write_deterministic(path: Path, size: int, seed: int) -> None:
    path.parent.mkdir(parents=True, exist_ok=True)
    pattern = bytes((index * 31 + seed) % 256 for index in range(4096))
    with path.open("wb") as fh:
        remaining = size
        while remaining > 0:
            chunk = pattern[:remaining]
            fh.write(chunk)
            remaining -= len(chunk)


def _movie_nfo(tmdb_id: int, title: str, year: int) -> str:
    return (
        "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
        "<movie>\n"
        f"  <title>{title}</title>\n"
        f"  <year>{year}</year>\n"
        f"  <tmdbid>{tmdb_id}</tmdbid>\n"
        "</movie>\n"
    )


def _tvshow_nfo(tmdb_id: int, title: str, year: int) -> str:
    return (
        "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n"
        "<tvshow>\n"
        f"  <title>{title}</title>\n"
        f"  <year>{year}</year>\n"
        f"  <tmdbid>{tmdb_id}</tmdbid>\n"
        "</tvshow>\n"
    )


def _insert_trash_row(
    conn: sqlite3.Connection,
    *,
    row_id: int,
    library_id: int,
    item_id: int,
    trash_path: Path,
    original_path: Path,
    size: int,
    note: str,
    trashed_at: str,
    purge_after: str,
) -> None:
    context = {
        "reason": "manual",
        "note": note,
        "trigger": {"kind": "manual"},
    }
    conn.execute(
        """
INSERT INTO library_file (
  created_at, updated_at, id, library_id, media_item_id, season_number, episode_number,
  file_path, size_bytes, container, resolution, video_codec, duration_seconds,
  media_source, source, state, audio_streams, subtitle_streams, external_subtitles,
  local_bytes, file_mtime_ns, trashed_at, trash_original_path, purge_after, trash_context
) VALUES (?, ?, ?, ?, ?, 0, 0, ?, ?, 'mkv', '1080p', 'h264', 600,
          'web-dl', 'scan', 'trashed', ?, '[]', '[]', 1, ?, ?, ?, ?, ?)
""",
        (
            SEED_TS,
            SEED_TS,
            row_id,
            library_id,
            item_id,
            str(trash_path),
            size,
            json.dumps([{"codec": "aac", "channels": 2, "default": True}], ensure_ascii=False),
            SEED_MTIME_NS,
            trashed_at,
            str(original_path),
            purge_after,
            json.dumps(context, ensure_ascii=False),
        ),
    )


def _insert_job(
    conn: sqlite3.Connection,
    *,
    job_id: str,
    job_type: str,
    status: str,
    library_id: int,
    subject: str,
    input_data: dict,
    dedupe_key: str | None,
    available_at: str,
    revision: int,
    attempt: int,
    max_attempts: int,
    progress: dict,
    error: dict | None,
    started_at: str | None,
    finished_at: str | None,
    events: list[tuple[int, str, dict]],
) -> None:
    conn.execute(
        """
INSERT INTO job (
  created_at, updated_at, id, job_type, definition_version, status, input_data,
  progress, result, error, dedupe_key, conflict_policy, priority, available_at,
  attempt, max_attempts, actor_kind, actor_name, origin, revision, handler_revision,
  usage, started_at, finished_at, retention_until
) VALUES (?, ?, ?, ?, 1, ?, ?, ?, NULL, ?, ?, 'return_existing', 0, ?, ?, ?, 'system', 'system',
          'web', ?, 'library.scan.v1', '{}', ?, ?, NULL)
""",
        (
            SEED_TS,
            SEED_TS,
            job_id,
            job_type,
            status,
            json.dumps(input_data, ensure_ascii=False),
            json.dumps(progress, ensure_ascii=False),
            json.dumps(error, ensure_ascii=False) if error is not None else None,
            dedupe_key,
            available_at,
            attempt,
            max_attempts,
            revision,
            started_at,
            finished_at,
        ),
    )
    conn.execute(
        "INSERT INTO job_resource (job_id, resource_type, resource_id, relation) VALUES (?, 'library', ?, 'target')",
        (job_id, str(library_id)),
    )
    for event_revision, event_type, payload in events:
        conn.execute(
            "INSERT INTO job_event (job_id, revision, event_type, payload, created_at) VALUES (?, ?, ?, ?, ?)",
            (job_id, event_revision, event_type, json.dumps(payload, ensure_ascii=False), SEED_TS),
        )


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", type=Path, required=True, help="disposable SQLite DB copy")
    parser.add_argument("--media-dir", type=Path, required=True, help="directory for fixture media files")
    parser.add_argument("--profile", choices=["manifest", "dev-seed"], default="manifest")
    parser.add_argument("--json-out", type=Path, required=True, help="fixture state JSON output")
    args = parser.parse_args()

    db_path = args.db.resolve()
    media_dir = args.media_dir.resolve()
    if not db_path.is_file():
        raise FileNotFoundError(f"database not found: {db_path}")
    media_dir.mkdir(parents=True, exist_ok=True)
    movies_root = media_dir / "movies"
    tv_root = media_dir / "tv"
    movies_root.mkdir(parents=True, exist_ok=True)
    tv_root.mkdir(parents=True, exist_ok=True)

    # ---- media tree -------------------------------------------------------
    movie_dir = movies_root / "某电影 (2020)"
    movie_file = movie_dir / "某电影 (2020).mkv"
    movie_nfo = movie_dir / "movie.nfo"
    movie_srt = movie_dir / "某电影 (2020).zh.srt"
    _write_deterministic(movie_file, FILE_SIZE, 1)
    movie_nfo.write_text(_movie_nfo(300, "某电影", 2020), encoding="utf-8")
    movie_srt.write_text("1\n00:00:01,000 --> 00:00:02,000\n验收字幕\n", encoding="utf-8")

    conflict_file = movies_root / "Incoming" / "某电影.2020.mkv"
    _write_deterministic(conflict_file, FILE_SIZE, 2)

    organize_dir = movies_root / "OldName"
    organize_file = organize_dir / "整理测试电影.2021.1080p.mkv"
    organize_nfo = organize_dir / "movie.nfo"
    _write_deterministic(organize_file, FILE_SIZE, 3)
    organize_nfo.write_text(_movie_nfo(301, "整理测试电影", 2021), encoding="utf-8")

    unidentified_files = {
        "junk": movies_root / "Unidentified" / "junk-video.mkv",
        "ignore_me": movies_root / "ignore-me.mkv",
        "ignore_all": movies_root / "ignore-all.mkv",
        "claim_single": movies_root / "claim-one.2020.mkv",
        "claim_batch_1": movies_root / "claim-me.2020.mkv",
        "claim_batch_2": movies_root / "claim-me2.2020.mkv",
    }
    for index, path in enumerate(unidentified_files.values(), start=10):
        _write_deterministic(path, FILE_SIZE, index)

    hidden_file = movies_root / ".hidden" / "secret.mkv"
    system_file = movies_root / "@eaDir" / "x.mkv"
    _write_deterministic(hidden_file, FILE_SIZE, 20)
    _write_deterministic(system_file, FILE_SIZE, 21)

    tv_show_dir = tv_root / "测试剧集 (2024)"
    tv_season_dir = tv_show_dir / "Season 01"
    tv_ep1 = tv_season_dir / "测试剧集 (2024) - S01E01.mkv"
    tv_ep2 = tv_season_dir / "测试剧集 (2024) - S01E02.strm"
    tv_nfo = tv_show_dir / "tvshow.nfo"
    _write_deterministic(tv_ep1, FILE_SIZE, 30)
    tv_ep2.write_text(STRM_URL + "\n", encoding="utf-8")
    tv_nfo.write_text(_tvshow_nfo(200, "测试剧集", 2024), encoding="utf-8")

    trash_dir = movies_root / ".movieclaw-trash"
    trash_dir.mkdir(parents=True, exist_ok=True)
    trash_restore_path = trash_dir / TRASH_RESTORE_NAME
    trash_purge_path = trash_dir / TRASH_PURGE_NAME
    trash_batch_purge_path = trash_dir / TRASH_BATCH_PURGE_NAME
    _write_deterministic(trash_restore_path, 1024, 40)
    _write_deterministic(trash_purge_path, 1024, 41)
    _write_deterministic(trash_batch_purge_path, 1024, 42)

    now = datetime.now(timezone.utc)
    trashed_at = _fmt(now - timedelta(hours=1))
    purge_after = _fmt(now + timedelta(days=7))

    conn = sqlite3.connect(db_path)
    conn.row_factory = sqlite3.Row
    try:
        # Verify the expected acceptance seed exists.
        lib_rows = {
            int(r["id"]): r
            for r in conn.execute("SELECT id, name, kind FROM library WHERE id IN (?,?)", (SEED_MOVIE_LIBRARY, SEED_TV_LIBRARY))
        }
        if set(lib_rows) != {SEED_MOVIE_LIBRARY, SEED_TV_LIBRARY}:
            raise RuntimeError(
                "acceptance seed libraries 1/2 not found; run: go run ./cmd/seeddb -profile acceptance"
            )

        # Remove every placeholder file row and reset library stats.
        conn.execute("DELETE FROM library_file")
        conn.execute(
            """
UPDATE library SET root_paths=?, stats_item_count=0, stats_episode_count=0,
  stats_file_count=0, stats_total_size_bytes=0, stats_unidentified_count=0,
  stats_missing_count=0, stats_ignored_count=0, stats_refreshed_at=?, write_media_assets=1,
  realtime_watch=0, auto_clear_missing=0 WHERE id=?
""",
            (json.dumps([str(movies_root)], ensure_ascii=False), SEED_TS, SEED_MOVIE_LIBRARY),
        )
        conn.execute(
            """
UPDATE library SET root_paths=?, stats_item_count=0, stats_episode_count=0,
  stats_file_count=0, stats_total_size_bytes=0, stats_unidentified_count=0,
  stats_missing_count=0, stats_ignored_count=0, stats_refreshed_at=?, write_media_assets=1,
  realtime_watch=0, auto_clear_missing=0 WHERE id=?
""",
            (json.dumps([str(tv_root)], ensure_ascii=False), SEED_TS, SEED_TV_LIBRARY),
        )

        # Recycled rows: one to restore, one to purge.
        _insert_trash_row(
            conn,
            row_id=TRASHED_RESTORE_ID,
            library_id=SEED_MOVIE_LIBRARY,
            item_id=1,
            trash_path=trash_restore_path,
            original_path=movie_dir / TRASH_RESTORE_NAME,
            size=1024,
            note="验收恢复",
            trashed_at=trashed_at,
            purge_after=purge_after,
        )
        _insert_trash_row(
            conn,
            row_id=TRASHED_PURGE_ID,
            library_id=SEED_MOVIE_LIBRARY,
            item_id=1,
            trash_path=trash_purge_path,
            original_path=movie_dir / TRASH_PURGE_NAME,
            size=1024,
            note="验收清理",
            trashed_at=trashed_at,
            purge_after=purge_after,
        )
        _insert_trash_row(
            conn,
            row_id=TRASHED_BATCH_PURGE_ID,
            library_id=SEED_MOVIE_LIBRARY,
            item_id=1,
            trash_path=trash_batch_purge_path,
            original_path=movie_dir / TRASH_BATCH_PURGE_NAME,
            size=1024,
            note="验收批量清理",
            trashed_at=trashed_at,
            purge_after=purge_after,
        )

        # Deterministic job rows for jobs/SSE/retry/cancel tests.
        conn.execute("DELETE FROM job_event WHERE job_id IN (?,?)", (SEED_FAILED_JOB_ID, SEED_QUEUED_JOB_ID))
        conn.execute("DELETE FROM job_resource WHERE job_id IN (?,?)", (SEED_FAILED_JOB_ID, SEED_QUEUED_JOB_ID))
        conn.execute("DELETE FROM job WHERE id IN (?,?)", (SEED_FAILED_JOB_ID, SEED_QUEUED_JOB_ID))
        failed_progress = {
            "mode": "failed",
            "phase": "failed",
            "current": 0,
            "total": 0,
            "message": "验收种子失败任务",
            "message_key": None,
            "message_params": {},
        }
        failed_error = {
            "code": "M2_SEEDED_FAILURE",
            "message": "验收种子失败任务",
            "message_key": None,
            "message_params": {},
        }
        _insert_job(
            conn,
            job_id=SEED_FAILED_JOB_ID,
            job_type="library.scan",
            status="failed",
            library_id=SEED_MOVIE_LIBRARY,
            subject=str(lib_rows[SEED_MOVIE_LIBRARY]["name"]),
            input_data={"library_id": SEED_MOVIE_LIBRARY, "backfill_existing_specs": False},
            dedupe_key=None,
            available_at=SEED_TS,
            revision=2,
            attempt=1,
            max_attempts=3,
            progress=failed_progress,
            error=failed_error,
            started_at=SEED_TS,
            finished_at=SEED_TS,
            events=[
                (1, "created", {"mode": "queued", "phase": "queued", "current": 0, "total": 0}),
                (2, "failed", failed_progress),
            ],
        )
        queued_progress = {
            "mode": "queued",
            "phase": "queued",
            "current": 0,
            "total": 0,
            "message": "验收种子排队任务",
            "message_key": None,
            "message_params": {},
        }
        _insert_job(
            conn,
            job_id=SEED_QUEUED_JOB_ID,
            job_type="library.scan",
            status="queued",
            library_id=SEED_TV_LIBRARY,
            subject=str(lib_rows[SEED_TV_LIBRARY]["name"]),
            input_data={"library_id": SEED_TV_LIBRARY, "backfill_existing_specs": True},
            dedupe_key=f"library.scan:{SEED_TV_LIBRARY}",
            available_at="2099-01-01 00:00:00.000000",
            revision=1,
            attempt=0,
            max_attempts=3,
            progress=queued_progress,
            error=None,
            started_at=None,
            finished_at=None,
            events=[(1, "created", queued_progress)],
        )
        next_library_id = int(conn.execute("SELECT COALESCE(MAX(id), 0) + 1 FROM library").fetchone()[0])
        conn.commit()
    finally:
        conn.close()

    def path_info(path: Path) -> dict:
        return {
            "path": str(path),
            "name": path.name,
            "size_bytes": path.stat().st_size if path.exists() else 0,
        }

    state = {
        "schema_version": 2,
        "milestone": "M2",
        "db": str(db_path),
        "media_dir": str(media_dir),
        "profile": args.profile,
        "libraries": {
            "movies": {
                "id": SEED_MOVIE_LIBRARY,
                "name": str(lib_rows[SEED_MOVIE_LIBRARY]["name"]),
                "kind": "movie",
                "root": str(movies_root),
            },
            "tv": {
                "id": SEED_TV_LIBRARY,
                "name": str(lib_rows[SEED_TV_LIBRARY]["name"]),
                "kind": "tv",
                "root": str(tv_root),
            },
        },
        "items": {
            "movie_id": 1,
            "tv_id": 2,
            "new_movie_tmdb_id": 301,
            "new_movie_title": "整理测试电影",
        },
        "ids": {
            "next_library_id": next_library_id,
        },
        "media": {
            "movie": {
                **path_info(movie_file),
                "item_dir": str(movie_dir),
                "nfo_path": str(movie_nfo),
                "nfo_text": _movie_nfo(300, "某电影", 2020),
                "sidecar_path": str(movie_srt),
                "sidecar_name": movie_srt.name,
                "sidecar_size": movie_srt.stat().st_size,
            },
            "conflict_file": {**path_info(conflict_file), "dir": str(conflict_file.parent)},
            "organize_file": {
                **path_info(organize_file),
                "entry_dir": str(organize_dir),
                "entry_nfo_path": str(organize_nfo),
                "expected_target_path": str(movies_root / "整理测试电影 (2021)" / "整理测试电影 (2021).mkv"),
            },
            "unidentified": {key: path_info(path) for key, path in unidentified_files.items()},
            "hidden": path_info(hidden_file),
            "system_hidden": path_info(system_file),
            "tv": {
                "show_dir": str(tv_show_dir),
                "nfo_path": str(tv_nfo),
                "episode1": path_info(tv_ep1),
                "episode2": {**path_info(tv_ep2), "url": STRM_URL},
            },
        },
        "trash": {
            "restore": {
                "id": TRASHED_RESTORE_ID,
                "library_id": SEED_MOVIE_LIBRARY,
                "media_item_id": 1,
                "file_path": str(trash_restore_path),
                "original_path": str(movie_dir / TRASH_RESTORE_NAME),
                "size_bytes": 1024,
                "reason": "manual",
            },
            "purge": {
                "id": TRASHED_PURGE_ID,
                "library_id": SEED_MOVIE_LIBRARY,
                "media_item_id": 1,
                "file_path": str(trash_purge_path),
                "original_path": str(movie_dir / TRASH_PURGE_NAME),
                "size_bytes": 1024,
                "reason": "manual",
            },
            "batch_purge": {
                "id": TRASHED_BATCH_PURGE_ID,
                "library_id": SEED_MOVIE_LIBRARY,
                "media_item_id": 1,
                "file_path": str(trash_batch_purge_path),
                "original_path": str(movie_dir / TRASH_BATCH_PURGE_NAME),
                "size_bytes": 1024,
                "reason": "manual",
            },
            "dir": str(trash_dir),
        },
        "jobs": {
            "failed_job_id": SEED_FAILED_JOB_ID,
            "queued_job_id": SEED_QUEUED_JOB_ID,
        },
        "expected_after_scan": {
            "movies": {
                "files_total": 9,
                "files_identified": 3,
                "files_unidentified": 6,
                "new_item_tmdb_id": 301,
                "skipped_hidden_names": [hidden_file.name, system_file.name],
            },
            "tv": {
                "files_total": 2,
                "files_identified": 2,
                "strm_name": tv_ep2.name,
            },
        },
        "notes": [
            "Acceptance seed library_file rows were removed and stats reset; scan recomputes stats.",
            "Hidden/system directories (.hidden, @eaDir) must not be ingested.",
            "junk-video.mkv name makes the ffprobe shim fail; ingestion must still succeed with empty specs.",
            "Seeded job m2-queued-job has available_at=2099 so workers leave it queued for cancel/SSE tests.",
        ],
    }
    args.json_out.parent.mkdir(parents=True, exist_ok=True)
    args.json_out.write_text(json.dumps(state, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(state, ensure_ascii=False, indent=2))
    return 0


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
