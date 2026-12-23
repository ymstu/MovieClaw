#!/usr/bin/env python3
"""M2 live verification: job restart recovery (graceful shutdown + crash).

The script owns the candidate process lifecycle. Start it by passing the full
shell command used to launch the candidate, e.g.:

  python3 server/acceptance/m2-verify/verify_restart.py \
      --base http://127.0.0.1:18002 \
      --fixture-state /tmp/m2/fixture_state.json \
      --data-dir /tmp/m2/cand-data \
      --start-cmd 'env APP_HOST=127.0.0.1 APP_PORT=18002 ... /tmp/m2/movieclaw' \
      --repo /path/to/MovieClaw --profile manifest \
      --json-out evidence/restart.json

If a candidate is already running, pass ``--pid <pid>`` for the first stop;
subsequent restarts always use ``--start-cmd`` (which must keep the server in
the foreground and inherit the environment variables in the command string).
When the script starts the process itself it uses a new process group and sends
signals to the whole group, so the ffprobe shim child dies too.

Checks (against a FRESH prepared seed DB copy, candidate with the M2 ffprobe
shim on PATH and ``M2_FFPROBE_DELAY=0.2``):
  1. Graceful SIGTERM while a library scan is running: DB job is returned to
     queued with a ``paused`` event and released lease; after restart the SAME
     job runs to ``succeeded`` (with ``paused`` + ``succeeded`` events); a
     scheduled-task PUT (interval 600) persists across restart.
  2. SIGKILL (crash) while a scan is running: DB job remains ``running`` with a
     lease; after backdating job/job_lock lease_expires_at and restarting, the
     dispatcher records a ``recovered`` event and the same job succeeds without
     consuming an attempt.
  3. A final SIGTERM stops the server cleanly (unless ``--keep-running``).

Run this suite on its own prepared DB copy (not shared with other live suites).
"""

from __future__ import annotations

import argparse
import os
import shutil
import signal
import sqlite3
import subprocess
import sys
import time
import urllib.error
import urllib.request
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import (  # noqa: E402
    Recorder,
    Session,
    credentials,
    error_envelope_problems,
    get_job,
    job_events,
    load_json,
    main_wrapper,
    session_for,
    unwrap,
    wait_job,
)

LEASE_PAST = "2000-01-01 00:00:00.000000"


def _healthy(base: str, timeout: float = 2.0) -> bool:
    try:
        req = urllib.request.Request(base.rstrip("/") + "/api/v1/health", method="GET")
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            return resp.status == 200
    except Exception:  # noqa: BLE001
        return False


def _pid_alive(pid: int) -> bool:
    try:
        os.kill(pid, 0)
        return True
    except ProcessLookupError:
        return False
    except PermissionError:
        return True


def _db_query(db: Path, sql: str, params: tuple = ()) -> list[tuple]:
    conn = sqlite3.connect(f"file:{db}?mode=ro", uri=True, timeout=10)
    try:
        return list(conn.execute(sql, params).fetchall())
    finally:
        conn.close()


def _db_exec(db: Path, statements: list[tuple[str, tuple]]) -> None:
    conn = sqlite3.connect(str(db), timeout=15)
    try:
        for sql, params in statements:
            conn.execute(sql, params)
        conn.commit()
    finally:
        conn.close()


class CandidateProcess:
    def __init__(self, *, base: str, repo: Path, start_cmd: str, log_path: Path,
                 startup_timeout: float, stop_timeout: float) -> None:
        self.base = base.rstrip("/")
        self.repo = repo
        self.start_cmd = start_cmd
        self.log_path = log_path
        self.startup_timeout = startup_timeout
        self.stop_timeout = stop_timeout
        self.proc: subprocess.Popen | None = None
        self.pid: int | None = None
        self.owned = False
        self.log_fh = None

    def log_tail(self, limit: int = 1200) -> str:
        try:
            data = self.log_path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            return ""
        return data[-limit:]

    def adopt(self, pid: int) -> None:
        self.pid = pid
        self.proc = None
        self.owned = False
        if not _healthy(self.base, timeout=5.0):
            raise RuntimeError(f"existing server pid={pid} is not healthy at {self.base}/api/v1/health")

    def start(self) -> None:
        if self.pid is not None and self.alive():
            raise RuntimeError(f"server pid={self.pid} is still alive; cannot start another")
        if _healthy(self.base, timeout=1.0):
            raise RuntimeError(f"something is already serving {self.base}; refusing to start a second server")
        if not self.start_cmd:
            raise RuntimeError("--start-cmd is required to restart the candidate")
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        self.log_fh = self.log_path.open("ab", buffering=0)
        self.proc = subprocess.Popen(
            self.start_cmd,
            shell=True,
            cwd=str(self.repo),
            stdout=self.log_fh,
            stderr=subprocess.STDOUT,
            start_new_session=True,
        )
        self.pid = self.proc.pid
        self.owned = True
        deadline = time.monotonic() + self.startup_timeout
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                code = self.proc.returncode
                self.pid = None
                raise RuntimeError(f"server exited during startup code={code}; log tail:\n{self.log_tail()}")
            if _healthy(self.base, timeout=1.0):
                return
            time.sleep(0.2)
        raise RuntimeError(f"server did not become healthy within {self.startup_timeout}s; log tail:\n{self.log_tail()}")

    def alive(self) -> bool:
        if self.proc is not None:
            return self.proc.poll() is None
        return self.pid is not None and _pid_alive(self.pid)

    def _send(self, sig: int) -> None:
        if self.pid is None:
            return
        if self.owned:
            try:
                os.killpg(os.getpgid(self.pid), sig)
                return
            except ProcessLookupError:
                return
            except OSError:
                pass
        try:
            os.kill(self.pid, sig)
        except ProcessLookupError:
            pass

    def stop(self, mode: str, *, reason: str = "") -> dict:
        """Send SIGTERM (graceful) or SIGKILL and wait until down."""
        if self.pid is None:
            return {"was_running": False, "down": True, "elapsed": 0.0, "mode": mode}
        sig = signal.SIGTERM if mode == "graceful" else signal.SIGKILL
        started = time.monotonic()
        self._send(sig)
        deadline = started + self.stop_timeout
        down = False
        exited = False
        while time.monotonic() < deadline:
            if self.proc is not None and self.proc.poll() is not None:
                exited = True
            elif self.proc is None and self.pid is not None:
                exited = not _pid_alive(self.pid)
            health_down = not _healthy(self.base, timeout=0.5)
            if exited and health_down:
                down = True
                break
            time.sleep(0.1)
        elapsed = time.monotonic() - started
        if not down:
            # Leave no orphan; force kill and record the timeout.
            try:
                self._send(signal.SIGKILL)
            except Exception:  # noqa: BLE001
                pass
            time.sleep(0.5)
        if self.proc is not None:
            try:
                self.proc.wait(timeout=5)
            except Exception:  # noqa: BLE001
                pass
        if self.log_fh is not None:
            try:
                self.log_fh.close()
            except OSError:
                pass
            self.log_fh = None
        result = {
            "was_running": True,
            "down": down,
            "exited": exited or not self.alive(),
            "elapsed": round(elapsed, 3),
            "mode": mode,
            "pid": self.pid,
            "reason": reason,
            "log_tail": self.log_tail(800),
        }
        self.pid = None
        self.proc = None
        self.owned = False
        return result


def _event_types(admin, job_id: str) -> list[str]:
    return [str(e.get("event_type")) for e in job_events(admin, job_id)]


def _create_running_scan(admin, base: str, state: dict, label: str, count: int, rec: Recorder):
    media_dir = Path(state.get("media_dir") or ".")
    root = media_dir / f"restart-{label}-root"
    if root.exists():
        shutil.rmtree(root, ignore_errors=True)
    root.mkdir(parents=True, exist_ok=True)
    created, _, _, _ = unwrap(
        admin,
        "POST",
        "/api/v1/libraries",
        body={"name": f"M2 Restart {label} {int(time.time() * 1000) % 100000}", "kind": "movie", "root_paths": [str(root)]},
    )
    lib_id = int(created.get("id")) if isinstance(created, dict) and isinstance(created.get("id"), int) else None
    if lib_id is None:
        raise AssertionError(f"library create failed: {created}")
    # Wait for the auto-enqueued empty-root scan to settle.
    deadline = time.monotonic() + 20
    while time.monotonic() < deadline:
        listed, _, _, _ = unwrap(
            admin, "GET",
            f"/api/v1/jobs?active_only=true&resource_type=library&resource_id={lib_id}&limit=20",
        )
        if not (listed.get("items") if isinstance(listed, dict) else None):
            break
        time.sleep(0.2)
    for index in range(max(5, count)):
        subdir = root / f"item-{index:03d}"
        subdir.mkdir(parents=True, exist_ok=True)
        (subdir / "movie.nfo").write_text(
            "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<movie>\n"
            f"  <title>重启测试电影 {index}</title>\n  <year>2020</year>\n  <tmdbid>300</tmdbid>\n</movie>\n",
            encoding="utf-8",
        )
        (subdir / f"Restart {label} Movie {index:03d} (2020).mkv").write_bytes(b"restart-scan-fixture" * 256)
    scan, _, status, _ = unwrap(admin, "POST", f"/api/v1/libraries/{lib_id}/scan", expect=(202,))
    job_id = str(scan.get("job_id")) if isinstance(scan, dict) else ""
    if status != 202 or not job_id:
        raise AssertionError(f"scan start failed status={status} data={scan}")
    running = wait_job(
        admin, job_id, timeout=15.0, poll=0.05,
        until=lambda j: j.get("status") in ("running", "succeeded", "failed", "cancelled"),
    )
    if not isinstance(running, dict) or running.get("status") != "running":
        raise AssertionError(
            f"scan was not caught running (status={running.get('status') if isinstance(running, dict) else None}); "
            "start the candidate with M2_FFPROBE_DELAY=0.2 and the ffprobe shim on PATH"
        )
    return lib_id, job_id, root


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
    parser.add_argument("--data-dir", type=Path, required=True, help="candidate data dir (contains movieclaw.db)")
    parser.add_argument("--db", type=Path, default=None, help="override sqlite path (default <data-dir>/movieclaw.db)")
    parser.add_argument("--start-cmd", default="", help="shell command that starts the candidate in the foreground")
    parser.add_argument("--pid", type=int, default=None, help="pid of an already running candidate for the first stop")
    parser.add_argument("--server-log", type=Path, default=None)
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--files", type=int, default=60)
    parser.add_argument("--timeout", type=float, default=20.0)
    parser.add_argument("--startup-timeout", type=float, default=90.0)
    parser.add_argument("--grace-timeout", type=float, default=30.0)
    parser.add_argument("--crash-timeout", type=float, default=15.0)
    parser.add_argument("--job-timeout", type=float, default=180.0)
    parser.add_argument("--keep-running", action="store_true")
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    creds = credentials(args)
    state = load_json(args.fixture_state)
    db = (args.db or (args.data_dir / "movieclaw.db")).resolve()
    rec = Recorder("M2 restart recovery verification")
    if not db.is_file():
        rec.check("restart.db_exists", False, f"sqlite db not found: {db}", gate="G8")
        return rec.finish(json_out=args.json_out)
    rec.check("restart.db_exists", True, str(db), gate="G8")

    log_path = args.server_log or (args.data_dir / "restart-server.log")
    server = CandidateProcess(
        base=args.base, repo=args.repo, start_cmd=args.start_cmd, log_path=log_path,
        startup_timeout=args.startup_timeout, stop_timeout=args.grace_timeout,
    )
    extra: dict = {"base": args.base, "db": str(db), "log": str(log_path), "events": {}}

    try:
        if args.pid:
            server.adopt(args.pid)
            rec.check("restart.initial_server_adopted", True, f"pid={args.pid}", gate="G8")
        else:
            server.start()
            rec.check("restart.initial_server_started", True, f"pid={server.pid} log={log_path}", gate="G8")
    except Exception as exc:  # noqa: BLE001
        rec.check("restart.initial_server", False, str(exc), gate="G8")
        return rec.finish(json_out=args.json_out, extra=extra)

    default_cleanup = {"enabled": True, "trigger_type": "cron", "cron_expr": "30 4 * * *"}
    # ------------------------------------------------------------------
    # 1. Graceful SIGTERM while scan is running
    # ------------------------------------------------------------------
    try:
        admin = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)
        lib_id, job_id, root = _create_running_scan(admin, args.base, state, "graceful", args.files, rec)
        extra["events"]["graceful"] = {"lib_id": lib_id, "job_id": job_id}
        rec.check("graceful.scan_running", True, f"lib={lib_id} job={job_id}", gate="G8")
        row = _db_query(db, "SELECT status, lease_owner, attempt, max_attempts FROM job WHERE id=?", (job_id,))
        rec.check("graceful.running_lease_in_db", bool(row) and row[0][0] == "running" and bool(row[0][1]),
                  f"row={row}", gate="G8")

        # A scheduled-task change that must survive restart.
        updated, _, _, _ = unwrap(
            admin, "PUT", "/api/v1/scheduled-tasks/cleanup_task_runs",
            body={"enabled": True, "trigger_type": "interval", "interval_seconds": 600},
        )
        rec.check("graceful.scheduler_put_before_restart",
                  isinstance(updated, dict) and updated.get("interval_seconds") == 600,
                  f"data={updated}", gate="G8")

        stop_info = server.stop("graceful", reason="SIGTERM while scan running")
        extra["events"]["graceful"]["stop"] = stop_info
        rec.check(
            "graceful.sigterm_exits_cleanly",
            stop_info["down"] and stop_info["exited"] and stop_info["elapsed"] <= args.grace_timeout,
            f"down={stop_info['down']} exited={stop_info['exited']} elapsed={stop_info['elapsed']}s "
            f"log_tail={stop_info['log_tail'][-300:]!r}",
            gate="G8",
        )
        row = _db_query(db, "SELECT status, lease_owner, lease_expires_at, attempt FROM job WHERE id=?", (job_id,))
        ev_types = _db_query(db, "SELECT event_type FROM job_event WHERE job_id=? ORDER BY revision", (job_id,))
        ev_list = [r[0] for r in ev_types]
        extra["events"]["graceful"]["after_stop_db"] = {"job": row, "event_types": ev_list}
        rec.check(
            "graceful.job_paused_to_queue",
            bool(row) and row[0][0] == "queued" and row[0][1] is None and "paused" in ev_list,
            f"job_row={row} event_types={ev_list}",
            gate="G8",
        )

        server.start()
        rec.check("graceful.server_restarted", True, f"pid={server.pid}", gate="G8")
        admin = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)
        final = wait_job(admin, job_id, timeout=args.job_timeout, poll=0.25)
        ev_list2 = _event_types(admin, job_id)
        extra["events"]["graceful"]["final"] = {
            "status": final.get("status") if isinstance(final, dict) else None,
            "attempt": final.get("attempt") if isinstance(final, dict) else None,
            "max_attempts": final.get("max_attempts") if isinstance(final, dict) else None,
            "event_types": ev_list2,
        }
        rec.check(
            "graceful.same_job_succeeds_after_restart",
            isinstance(final, dict) and final.get("status") == "succeeded"
            and "paused" in ev_list2 and "succeeded" in ev_list2 and "failed" not in ev_list2
            and isinstance(final.get("attempt"), int) and isinstance(final.get("max_attempts"), int)
            and final["attempt"] <= final["max_attempts"],
            f"status={final.get('status') if isinstance(final,dict) else None} "
            f"attempt={final.get('attempt') if isinstance(final,dict) else None}/"
            f"{final.get('max_attempts') if isinstance(final,dict) else None} event_types={ev_list2}",
            gate="G8",
            evidence=extra["events"]["graceful"]["final"],
        )

        tasks, _, _, _ = unwrap(admin, "GET", "/api/v1/scheduled-tasks")
        row_task = next((t for t in (tasks or []) if isinstance(t, dict) and t.get("key") == "cleanup_task_runs"), None)
        rec.check(
            "graceful.scheduler_setting_persisted_across_restart",
            isinstance(row_task, dict) and row_task.get("interval_seconds") == 600
            and row_task.get("trigger_type") == "interval",
            f"task={row_task}",
            gate="G8",
        )
        unwrap(admin, "PUT", "/api/v1/scheduled-tasks/cleanup_task_runs", body=default_cleanup)
    except Exception as exc:  # noqa: BLE001
        rec.check("graceful.flow", False, str(exc), gate="G8")
        try:
            if not server.alive():
                server.start()
        except Exception:  # noqa: BLE001
            pass

    # ------------------------------------------------------------------
    # 2. SIGKILL crash recovery
    # ------------------------------------------------------------------
    try:
        if not server.alive():
            server.start()
        admin = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)
        lib_id, job_id, root = _create_running_scan(admin, args.base, state, "crash", args.files, rec)
        extra["events"]["crash"] = {"lib_id": lib_id, "job_id": job_id}
        rec.check("crash.scan_running", True, f"lib={lib_id} job={job_id}", gate="G8")
        row = _db_query(
            db,
            "SELECT status, lease_owner, lease_expires_at, attempt, max_attempts FROM job WHERE id=?",
            (job_id,),
        )
        rec.check(
            "crash.running_with_lease_before_kill",
            bool(row) and row[0][0] == "running" and bool(row[0][1]) and bool(row[0][2]),
            f"row={row}",
            gate="G8",
        )
        before_attempt = int(row[0][3]) if row and isinstance(row[0][3], int) else None
        before_max = int(row[0][4]) if row and isinstance(row[0][4], int) else None

        server.stop_timeout = args.crash_timeout
        stop_info = server.stop("crash", reason="SIGKILL while scan running")
        extra["events"]["crash"]["stop"] = stop_info
        rec.check(
            "crash.sigkill_down",
            stop_info["down"] and stop_info["elapsed"] <= args.crash_timeout,
            f"down={stop_info['down']} elapsed={stop_info['elapsed']}s log_tail={stop_info['log_tail'][-300:]!r}",
            gate="G8",
        )
        row_after = _db_query(
            db,
            "SELECT status, lease_owner, lease_expires_at, attempt FROM job WHERE id=?",
            (job_id,),
        )
        locks = _db_query(db, "SELECT lock_key, job_id, lease_expires_at FROM job_lock WHERE job_id=?", (job_id,))
        extra["events"]["crash"]["after_kill_db"] = {"job": row_after, "locks": locks}
        rec.check(
            "crash.job_left_running_with_lease",
            bool(row_after) and row_after[0][0] in ("running", "cancelling") and bool(row_after[0][1])
            and bool(row_after[0][2]),
            f"row={row_after} locks={locks}",
            gate="G8",
        )

        # Accelerate lease expiry exactly as a time-based recovery would.
        _db_exec(db, [
            ("UPDATE job SET lease_expires_at=?, heartbeat_at=? WHERE id=?", (LEASE_PAST, LEASE_PAST, job_id)),
            ("UPDATE job_lock SET lease_expires_at=? WHERE job_id=?", (LEASE_PAST, job_id)),
        ])
        server.start()
        rec.check("crash.server_restarted", True, f"pid={server.pid}", gate="G8")
        admin = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)
        final = wait_job(admin, job_id, timeout=args.job_timeout, poll=0.25)
        ev_list = _event_types(admin, job_id)
        extra["events"]["crash"]["final"] = {
            "status": final.get("status") if isinstance(final, dict) else None,
            "attempt": final.get("attempt") if isinstance(final, dict) else None,
            "max_attempts": final.get("max_attempts") if isinstance(final, dict) else None,
            "event_types": ev_list,
        }
        rec.check(
            "crash.recovered_event_recorded",
            "recovered" in ev_list and ev_list.index("recovered") >= 1,
            f"event_types={ev_list}",
            gate="G8",
        )
        rec.check(
            "crash.same_job_succeeds_after_recovery",
            isinstance(final, dict) and final.get("status") == "succeeded"
            and "succeeded" in ev_list and "failed" not in ev_list
            and isinstance(final.get("attempt"), int) and isinstance(final.get("max_attempts"), int)
            and final["attempt"] <= final["max_attempts"],
            f"status={final.get('status') if isinstance(final,dict) else None} "
            f"attempt={final.get('attempt') if isinstance(final,dict) else None}/"
            f"{final.get('max_attempts') if isinstance(final,dict) else None} event_types={ev_list}",
            gate="G8",
            evidence=extra["events"]["crash"]["final"],
        )
        if before_attempt is not None:
            rec.check(
                "crash.attempt_not_exhausted_by_recovery",
                isinstance(final, dict) and isinstance(final.get("attempt"), int)
                and final["attempt"] <= (before_max or final.get("max_attempts") or 3),
                f"before_attempt={before_attempt} after_attempt={final.get('attempt') if isinstance(final,dict) else None} "
                f"max={before_max}",
                gate="G8",
            )
        remaining_locks = _db_query(db, "SELECT lock_key FROM job_lock WHERE job_id=?", (job_id,))
        rec.check("crash.locks_released", not remaining_locks, f"locks={remaining_locks}", gate="G8")
        active_after, _, _, _ = unwrap(
            admin, "GET", f"/api/v1/jobs?active_only=true&resource_type=library&resource_id={lib_id}&limit=20"
        )
        rec.check(
            "crash.no_duplicate_active_job",
            isinstance(active_after, dict) and not (active_after.get("items") or []),
            f"active={active_after}",
            gate="G8",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("crash.flow", False, str(exc), gate="G8")

    # ------------------------------------------------------------------
    # 3. Stop the server cleanly unless asked to keep it running
    # ------------------------------------------------------------------
    if args.keep_running:
        rec.skip("restart.final_stop", "--keep-running", gate="G8")
    elif server.alive():
        server.stop_timeout = args.grace_timeout
        stop_info = server.stop("graceful", reason="final cleanup")
        extra["final_stop"] = stop_info
        rec.check("restart.final_stop", stop_info["down"], f"stop={stop_info['elapsed']}s down={stop_info['down']}", gate="G8")
    else:
        rec.check("restart.final_stop", True, "server already stopped", gate="G8")

    return rec.finish(json_out=args.json_out, extra=extra)


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
