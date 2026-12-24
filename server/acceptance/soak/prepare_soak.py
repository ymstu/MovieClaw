#!/usr/bin/env python3
"""Prepare a disposable MovieClaw Go soak environment (stdlib only).

Copies a seeded SQLite database into a fresh data directory, writes known
acceptance admin/member credentials, seeds a transcode worker token and an
Android realtime-push device token, and generates tiny real media files for a
dedicated soak library.

Run this BEFORE starting the disposable soak container. Never point it at the
production data directory.
"""

from __future__ import annotations

import argparse
import base64
import hashlib
import json
import os
import shutil
import sqlite3
import subprocess
import sys
from datetime import datetime, timezone
from pathlib import Path

# Password hashes from server/acceptance/fixtures/seed_manifest.json:
#   admin  / s3cret-pass
#   family / family-pass-1
ADMIN_HASH = "$argon2id$v=19$m=65536,t=3,p=4$YWNjZXB0YW5jZS1zYWx0MQ$+Vo/PmQmETy130Gus3H/WCYd9N7VuwBR0exDTIpnGF0"
MEMBER_HASH = "$argon2id$v=19$m=65536,t=3,p=4$YWNjZXB0YW5jZS1zYWx0Mg$HmZ9AD5H2Ljv7xGe//Ewikm7bE4X0RBPZG5uJ9EYjlg"

WORKER_TOKEN = "mclaw_soak_worker_token_1"
PUSH_TOKEN = "mclaw_soak_android_token_1"


def now_db() -> str:
    return datetime.now(timezone.utc).strftime("%Y-%m-%d %H:%M:%S.%f")


def token_hash(token: str) -> str:
    return hashlib.sha256(token.encode("utf-8")).hexdigest()


def prepare_db(data_dir: Path, seed_db: Path, secret_key_source: Path | None,
               reset: bool, worker_token: str, push_token: str) -> dict:
    data_dir.mkdir(parents=True, exist_ok=True)
    db_path = data_dir / "movieclaw.db"
    if reset:
        for name in ("movieclaw.db", "movieclaw.db-wal", "movieclaw.db-shm"):
            p = data_dir / name
            if p.exists():
                p.unlink()
        for sub in ("cache", "transcodes", "wasm-plugins", "metadata", "uploads"):
            p = data_dir / sub
            if p.exists():
                shutil.rmtree(p, ignore_errors=True)
    if not db_path.exists():
        tmp = data_dir / "movieclaw.db.copying"
        shutil.copy2(seed_db, tmp)
        tmp.replace(db_path)

    secret_dst = data_dir / ".secret_key"
    if secret_key_source is not None and secret_key_source.is_file():
        shutil.copy2(secret_key_source, secret_dst)
    elif not secret_dst.exists():
        secret_dst.write_text(base64.urlsafe_b64encode(os.urandom(32)).decode() + "\n", encoding="utf-8")
    try:
        os.chmod(secret_dst, 0o600)
    except OSError:
        pass

    conn = sqlite3.connect(str(db_path))
    try:
        conn.execute("PRAGMA journal_mode=WAL")
        conn.execute("PRAGMA busy_timeout=5000")
        now = now_db()
        admin_json = json.dumps({
            "username": "admin",
            "password_hash": ADMIN_HASH,
            "nickname": "Admin",
            "created_at": "2026-01-01T00:00:00Z",
        }, separators=(",", ":"))
        conn.execute(
            """INSERT INTO app_setting (created_at, updated_at, namespace, value_json)
               VALUES (?, ?, 'auth.admin', ?)
               ON CONFLICT(namespace) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at""",
            (now, now, admin_json),
        )
        # Ensure the member table has a known family account at id=1.
        row = conn.execute("SELECT id FROM member WHERE username = 'family'").fetchone()
        if row is None:
            conn.execute(
                """INSERT INTO member (id, created_at, updated_at, username, password_hash, nickname, avatar_path,
                   status, token_version, last_login_at, allow_subscribe, allow_search, allow_direct_download,
                   all_libraries, all_sites, ui_prefs, content_age_limit, allow_unrated, allow_video_download, last_locale)
                   VALUES (1, ?, ?, 'family', ?, 'Family', NULL, 'active', 0, NULL, 1, 0, 0, 1, 1, NULL, NULL, 0, 1, NULL)""",
                (now, now, MEMBER_HASH),
            )
        else:
            member_id = int(row[0])
            conn.execute("UPDATE member SET password_hash = ?, status = 'active' WHERE id = ?", (MEMBER_HASH, member_id))

        def upsert_device(token: str, member_id: int, kind: str, name: str, scope: str) -> None:
            h = token_hash(token)
            existing = conn.execute("SELECT id FROM login_device WHERE token_hash = ?", (h,)).fetchone()
            if existing:
                conn.execute(
                    "UPDATE login_device SET member_id=?, kind=?, name=?, scope=?, updated_at=? WHERE id=?",
                    (member_id, kind, name, scope, now, int(existing[0])),
                )
            else:
                conn.execute(
                    """INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope,
                       push_stream) VALUES (?, ?, ?, ?, ?, ?, ?, 0)""",
                    (now, now, member_id, kind, name, h, scope),
                )

        upsert_device(worker_token, 0, "worker", "soak-worker", "transcode")
        upsert_device(push_token, 1, "android", "Soak Android", "full")
        conn.commit()
        conn.execute("PRAGMA wal_checkpoint(TRUNCATE)")
    finally:
        conn.close()
    for suffix in ("-wal", "-shm"):
        p = Path(str(db_path) + suffix)
        if p.exists():
            try:
                p.unlink()
            except OSError:
                pass
    return {"db_path": str(db_path), "size_bytes": db_path.stat().st_size}


def generate_media(media_dir: Path, ffmpeg: str, force: bool) -> list[dict]:
    movie_dir = media_dir / "soak" / "movie" / "某电影 (2020)"
    tv_dir = media_dir / "soak" / "tv" / "测试剧集 (2024)" / "Season 1"
    movie_dir.mkdir(parents=True, exist_ok=True)
    tv_dir.mkdir(parents=True, exist_ok=True)
    targets = [
        (movie_dir / "某电影 (2020).mkv", 60),
        (tv_dir / "测试剧集 S01E01.mkv", 20),
    ]
    generated: list[dict] = []
    for target, duration in targets:
        if force or not target.is_file() or target.stat().st_size == 0:
            target.parent.mkdir(parents=True, exist_ok=True)
            cmd = [
                ffmpeg, "-y", "-hide_banner", "-loglevel", "error",
                "-f", "lavfi", "-i", f"testsrc2=size=320x240:rate=24:duration={duration}",
                "-f", "lavfi", "-i", f"sine=frequency=440:duration={duration}",
                "-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p",
                "-g", "48", "-c:a", "aac", "-b:a", "64k", "-shortest",
                str(target),
            ]
            subprocess.run(cmd, check=True)
        generated.append({"path": str(target), "size_bytes": target.stat().st_size})
    return generated


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--data-dir", type=Path, required=True)
    parser.add_argument("--media-dir", type=Path, required=True)
    parser.add_argument("--seed-db", type=Path, required=True)
    parser.add_argument("--secret-key-source", type=Path, default=None)
    parser.add_argument("--reset", action="store_true")
    parser.add_argument("--ffmpeg", default="ffmpeg")
    parser.add_argument("--force-media", action="store_true")
    parser.add_argument("--worker-token", default=WORKER_TOKEN)
    parser.add_argument("--push-token", default=PUSH_TOKEN)
    args = parser.parse_args(argv)

    if not args.seed_db.is_file():
        print(f"prepare_soak: seed database missing: {args.seed_db}", file=sys.stderr)
        return 2
    db_info = prepare_db(args.data_dir, args.seed_db, args.secret_key_source, args.reset,
                         args.worker_token, args.push_token)
    media = generate_media(args.media_dir, args.ffmpeg, args.force_media)
    report = {
        "ok": True,
        "data_dir": str(args.data_dir),
        "media_dir": str(args.media_dir),
        "db": db_info,
        "media": media,
        "worker_token": args.worker_token,
        "push_token": args.push_token,
        "accounts": {
            "admin": ["admin", "s3cret-pass"],
            "member": ["family", "family-pass-1"],
        },
    }
    print(json.dumps(report, ensure_ascii=False, indent=2, sort_keys=True))
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
