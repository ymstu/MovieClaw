#!/usr/bin/env python3
"""Prepare a disposable seed DB copy with playable fixtures for M1 live tests.

This script modifies ONLY the SQLite database copy given by ``--db`` and files
under ``--media-dir``; never point it at production data. It is intended to run
before starting the candidate (or Python reference) server.

What it creates (idempotent by title marker + path):
  * a local MP4 fixture media item + in-place library_file row in an existing
    movie library (default: first movie library, else first library), with a
    deterministic byte pattern file for direct-play / Range tests;
  * a .strm fixture item/file whose content is ``https://pan.example.com/a.mkv``
    for 302 redirect tests (container mp4 so decision is tier 0 direct);
  * optional TV episode fixture? Not needed: existing seed has TV items; tests
    discover them dynamically.
  * updates library stats count/size by +1/+1 for the chosen library so list
    views look sane, and writes a state JSON consumed by verify_playback.py.

Usage:
  python3 prepare_fixture.py --db /tmp/m1/data/movieclaw.db \
      --media-dir /tmp/m1/media --profile dev-seed \
      --json-out /tmp/m1/fixture_state.json

Note: run after seeddb / seed copy creation and before server start; if server
is already running, restart it or ensure SQLite WAL visibility (stop first is
simpler and documented).
"""

from __future__ import annotations

import argparse
import json
import sqlite3
import sys
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from common import credentials, main_wrapper  # noqa: E402

MP4_BYTES = bytes(range(256)) * 64  # 16 KiB deterministic, distinct every offset
STRM_URL = "https://pan.example.com/a.mkv"
PLAYABLE_TITLE = "M1 Acceptance Playable"
STRM_TITLE = "M1 Acceptance STRM"


def _now() -> str:
    return time.strftime("%Y-%m-%d %H:%M:%S.000000", time.gmtime())


def _pick_library(conn: sqlite3.Connection) -> sqlite3.Row:
    row = conn.execute(
        "SELECT id, name, kind, stats_item_count, stats_file_count, stats_total_size_bytes "
        "FROM library WHERE kind='movie' ORDER BY id LIMIT 1"
    ).fetchone()
    if row is None:
        row = conn.execute(
            "SELECT id, name, kind, stats_item_count, stats_file_count, stats_total_size_bytes "
            "FROM library ORDER BY id LIMIT 1"
        ).fetchone()
    if row is None:
        raise RuntimeError("no library row found; seed the database first")
    return row


def _upsert_item(conn: sqlite3.Connection, title: str, kind: str = "movie") -> int:
    row = conn.execute(
        "SELECT id FROM media_item WHERE title=? AND kind=?", (title, kind)
    ).fetchone()
    now = _now()
    if row is not None:
        return int(row[0])
    tmdb = conn.execute("SELECT COALESCE(MAX(tmdb_id), 900000) + 1 FROM media_item").fetchone()[0]
    cur = conn.execute(
        """
INSERT INTO media_item (
  created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status,
  source, external_id
) VALUES (?, ?, ?, ?, ?, ?, 2024, '[]', 'Released', 'tmdb', ?)
""",
        (now, now, kind, tmdb, title, title, f"m1-fixture-{title}-{tmdb}"),
    )
    return int(cur.lastrowid)


def _ensure_search_doc(conn: sqlite3.Connection, item_id: int, title: str) -> None:
    """Mirror the scanner's search index rows for a raw-SQL fixture item.

    A real v0.54 database always has library_search_document/name rows for
    media items; inserting only media_item would make search depend on a
    fallback that the Go M1 read-only index does not implement.
    """
    row = conn.execute(
        "SELECT id FROM library_search_document WHERE entity_kind='media' AND entity_id=?",
        (item_id,),
    ).fetchone()
    if row is None:
        cur = conn.execute(
            "INSERT INTO library_search_document (entity_kind, entity_id, index_version) VALUES ('media', ?, 2)",
            (item_id,),
        )
        doc_id = int(cur.lastrowid)
    else:
        doc_id = int(row[0])
    exists = conn.execute(
        "SELECT 1 FROM library_search_name WHERE document_id=? AND source_field='title'",
        (doc_id,),
    ).fetchone()
    if exists is None:
        conn.execute(
            "INSERT INTO library_search_name (document_id, source_field, raw_name, normalized, pinyin, initials) "
            "VALUES (?, 'title', ?, ?, '', '')",
            (doc_id, title, title.lower()),
        )


def _upsert_file(
    conn: sqlite3.Connection,
    *,
    library_id: int,
    item_id: int,
    path: Path,
    size_bytes: int,
    container: str,
    season: int = 0,
    episode: int = 0,
) -> int:
    row = conn.execute(
        "SELECT id FROM library_file WHERE file_path=? AND media_item_id=?",
        (str(path), item_id),
    ).fetchone()
    if row is not None:
        conn.execute(
            "UPDATE library_file SET size_bytes=?, container=?, video_codec='h264', resolution='1080p', "
            "audio_streams=?, duration_seconds=600, state='in_place', local_bytes=1, library_id=? WHERE id=?",
            (size_bytes, container, json.dumps([{"codec": "aac", "channels": 2, "default": True}]),
             library_id, row[0]),
        )
        return int(row[0])
    now = _now()
    cur = conn.execute(
        """
INSERT INTO library_file (
  created_at, updated_at, library_id, media_item_id, season_number, episode_number,
  file_path, size_bytes, container, resolution, video_codec, duration_seconds,
  audio_streams, source, state, local_bytes, file_mtime_ns
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, '1080p', 'h264', 600, ?, 'scanned', 'in_place', 1, ?)
""",
        (
            now, now, library_id, item_id, season, episode, str(path), size_bytes,
            container, json.dumps([{"codec": "aac", "channels": 2, "default": True}]),
            int(time.time() * 1e9),
        ),
    )
    return int(cur.lastrowid)


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--db", type=Path, required=True, help="disposable SQLite DB copy")
    parser.add_argument("--media-dir", type=Path, required=True, help="directory for fixture media files")
    parser.add_argument("--profile", choices=sorted({"manifest", "dev-seed"}), default="manifest")
    parser.add_argument("--json-out", type=Path, required=True, help="fixture state JSON output")
    args = parser.parse_args()

    db_path = args.db.resolve()
    media_dir = args.media_dir.resolve()
    if not db_path.is_file():
        raise FileNotFoundError(f"database not found: {db_path}")
    media_dir.mkdir(parents=True, exist_ok=True)

    playable_path = media_dir / "m1-playable.mp4"
    strm_path = media_dir / "m1-playable.strm"
    playable_path.write_bytes(MP4_BYTES)
    strm_path.write_text(STRM_URL + "\n", encoding="utf-8")

    conn = sqlite3.connect(db_path)
    conn.row_factory = sqlite3.Row
    try:
        lib = _pick_library(conn)
        library_id = int(lib["id"])
        before_count = int(lib["stats_file_count"] or 0)
        before_items = int(lib["stats_item_count"] or 0)
        before_size = int(lib["stats_total_size_bytes"] or 0)

        existing_item_count = conn.execute(
            "SELECT COUNT(*) FROM media_item WHERE title IN (?,?) AND kind='movie'",
            (PLAYABLE_TITLE, STRM_TITLE),
        ).fetchone()[0]
        existing_file_count = conn.execute(
            "SELECT COUNT(*) FROM library_file WHERE file_path IN (?,?)",
            (str(playable_path), str(strm_path)),
        ).fetchone()[0]
        existing_fixture_size = conn.execute(
            "SELECT COALESCE(SUM(size_bytes),0) FROM library_file WHERE file_path IN (?,?)",
            (str(playable_path), str(strm_path)),
        ).fetchone()[0]

        playable_item = _upsert_item(conn, PLAYABLE_TITLE)
        _ensure_search_doc(conn, playable_item, PLAYABLE_TITLE)
        playable_file = _upsert_file(
            conn,
            library_id=library_id,
            item_id=playable_item,
            path=playable_path,
            size_bytes=len(MP4_BYTES),
            container="mp4",
        )
        strm_item = _upsert_item(conn, STRM_TITLE)
        _ensure_search_doc(conn, strm_item, STRM_TITLE)
        strm_file = _upsert_file(
            conn,
            library_id=library_id,
            item_id=strm_item,
            path=strm_path,
            size_bytes=len(STRM_URL) + 1,
            container="mp4",
        )
        # Update library stats only by the net newly added fixture rows/size.
        fixture_item_count = conn.execute(
            "SELECT COUNT(*) FROM media_item WHERE title IN (?,?) AND kind='movie'",
            (PLAYABLE_TITLE, STRM_TITLE),
        ).fetchone()[0]
        fixture_file_rows = conn.execute(
            "SELECT size_bytes FROM library_file WHERE file_path IN (?,?)",
            (str(playable_path), str(strm_path)),
        ).fetchall()
        fixture_file_count = len(fixture_file_rows)
        fixture_size = sum(int(r[0] or 0) for r in fixture_file_rows)
        new_items = fixture_item_count - int(existing_item_count)
        new_files = fixture_file_count - int(existing_file_count)
        new_size = fixture_size - int(existing_fixture_size)
        conn.execute(
            "UPDATE library SET stats_item_count=stats_item_count+?, stats_file_count=stats_file_count+?, "
            "stats_total_size_bytes=stats_total_size_bytes+? WHERE id=?",
            (new_items, new_files, new_size, library_id),
        )
        conn.commit()

        state = {
            "schema_version": 1,
            "db": str(db_path),
            "media_dir": str(media_dir),
            "library_id": library_id,
            "library_kind": str(lib["kind"]),
            "playable": {
                "media_item_id": playable_item,
                "file_id": playable_file,
                "path": str(playable_path),
                "size_bytes": len(MP4_BYTES),
                "sha256_note": "bytes(range(256))*64 deterministic",
                "file_name": playable_path.name,
            },
            "strm": {
                "media_item_id": strm_item,
                "file_id": strm_file,
                "path": str(strm_path),
                "url": STRM_URL,
            },
            "profile": args.profile,
        }
        args.json_out.parent.mkdir(parents=True, exist_ok=True)
        args.json_out.write_text(json.dumps(state, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
        print(json.dumps(state, ensure_ascii=False, indent=2))
        return 0
    finally:
        conn.close()


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
