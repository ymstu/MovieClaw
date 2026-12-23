#!/usr/bin/env python3
"""M2 live verification: background job system and scheduler settings.

Covers the admin job API (list/filter/health/detail/events/wait), dismiss /
undismiss / dismiss-all, retry, deterministic cancel of the seeded queued job,
cancellation of a running library scan, scan dedupe (created=false), and the
scheduled-task GET/PUT API including validation and optional persistence/live
run inspection through ``--db``.

Run against a FRESH prepared seed DB copy (see prepare_fixture.py) with the
candidate started with:

  * the M2 ffprobe shim first on PATH and ``M2_FFPROBE_DELAY=0.2`` (the running
    scan cancel test creates a temporary library with ~60 small files and relies
    on the shim delay to keep the scan running long enough to cancel);
  * ``SCHEDULER_ENABLED=true`` so default scheduled tasks are seeded and
    reschedulable.

Usage:
  python3 server/acceptance/m2-verify/verify_jobs.py \
      --base http://127.0.0.1:18002 --repo /path/to/MovieClaw \
      --profile manifest --fixture-state /tmp/m2/fixture_state.json \
      --declared /tmp/m2/declared.json --json-out evidence/jobs.json \
      [--db /tmp/m2/cand-data/movieclaw.db] [--wait-scheduler-run]
Exit 0 = no blocker failures.
"""

from __future__ import annotations

import argparse
import json
import shutil
import sqlite3
import sys
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import (  # noqa: E402
    Recorder,
    Session,
    credentials,
    data_of,
    error_envelope_problems,
    get_job,
    job_events,
    load_json,
    main_wrapper,
    request_json,
    session_for,
    success_envelope_problems,
    unwrap,
    wait_job,
)

JOB_REQUIRED = [
    "id",
    "job_type",
    "subject",
    "definition_version",
    "handler_revision",
    "prompt_revision",
    "provider_ref",
    "status",
    "input_data",
    "progress",
    "result",
    "error",
    "usage",
    "origin",
    "actor_kind",
    "actor_name",
    "parent_job_id",
    "root_job_id",
    "retry_of_job_id",
    "attempt",
    "max_attempts",
    "revision",
    "cancel_requested_at",
    "created_at",
    "updated_at",
    "started_at",
    "finished_at",
]
EVENT_REQUIRED = ["id", "job_id", "revision", "event_type", "payload", "created_at"]
HEALTH_REQUIRED = ["running", "owner", "active_workers", "counts", "oldest_queued_seconds"]
TASK_REQUIRED = [
    "key",
    "title",
    "description",
    "enabled",
    "trigger_type",
    "interval_seconds",
    "cron_expr",
    "last_run_at",
    "next_run_at",
]
ALL_STATUSES = {"queued", "running", "retry_wait", "cancelling", "waiting", "blocked", "succeeded", "failed", "cancelled"}
CORE_TASKS = {"cleanup_task_runs", "library_reconcile", "library_recycle_purge"}


def _missing_keys(data, keys: list[str]) -> list[str]:
    if not isinstance(data, dict):
        return ["<not-an-object>"]
    return [k for k in keys if k not in data]


def _db_query(db_path: Path, sql: str, params: tuple = ()) -> list[tuple]:
    conn = sqlite3.connect(f"file:{db_path}?mode=ro", uri=True, timeout=10)
    try:
        return list(conn.execute(sql, params).fetchall())
    finally:
        conn.close()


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
    parser.add_argument("--declared", type=Path, default=None)
    parser.add_argument("--db", type=Path, default=None, help="candidate movieclaw.db for persistence checks")
    parser.add_argument("--wait-scheduler-run", action="store_true",
                        help="also wait for a real cleanup_task_runs execution (requires --db, ~60s)")
    parser.add_argument("--scheduler-run-timeout", type=float, default=100.0)
    parser.add_argument("--cancel-files", type=int, default=60)
    parser.add_argument("--timeout", type=float, default=30.0)
    parser.add_argument("--job-timeout", type=float, default=120.0)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    creds = credentials(args)
    state = load_json(args.fixture_state)
    rec = Recorder("M2 jobs and scheduler verification")
    admin = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)
    member = session_for(args.base, creds["member_user"], creds["member_password"], timeout=args.timeout)

    jobs_state = state.get("jobs") or {}
    failed_job_id = str(jobs_state.get("failed_job_id") or "m2-failed-job")
    queued_job_id = str(jobs_state.get("queued_job_id") or "m2-queued-job")
    libs = state.get("libraries") or {}
    movies_id = int((libs.get("movies") or {}).get("id") or 1)
    tv_id = int((libs.get("tv") or {}).get("id") or 2)
    media_dir = Path(state.get("media_dir") or ".")

    # ------------------------------------------------------------------
    # 1. Auth boundary
    # ------------------------------------------------------------------
    anon = Session(args.base, timeout=args.timeout)
    st, raw, _ = anon.request("GET", "/api/v1/jobs")
    rec.check("jobs.anonymous_list_401", st == 401 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")
    st, raw, _ = anon.request("GET", "/api/v1/jobs/health")
    rec.check("jobs.anonymous_health_401", st == 401 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")
    st, raw, _ = member.request("GET", "/api/v1/jobs")
    rec.check("jobs.member_list_403", st == 403 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")
    st, raw, _ = member.request("GET", "/api/v1/scheduled-tasks")
    rec.check("scheduler.member_list_403", st == 403 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")
    st, raw, _ = anon.request("GET", "/api/v1/scheduled-tasks")
    rec.check("scheduler.anonymous_list_401", st == 401 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")
    st, raw, _ = anon.request("GET", "/api/v1/jobs/stream")
    rec.check("jobs.anonymous_stream_401", st == 401 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")
    st, raw, _ = member.request("GET", "/api/v1/jobs/stream")
    rec.check("jobs.member_stream_403", st == 403 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G3")

    # ------------------------------------------------------------------
    # 2. Health + seeded jobs + list filters
    # ------------------------------------------------------------------
    try:
        health, _, _, _ = unwrap(admin, "GET", "/api/v1/jobs/health")
        missing = _missing_keys(health, HEALTH_REQUIRED)
        counts = health.get("counts") if isinstance(health, dict) else None
        counts_ok = isinstance(counts, dict) and ALL_STATUSES.issubset(set(counts)) and all(
            isinstance(counts.get(k), int) and counts[k] >= 0 for k in ALL_STATUSES
        )
        rec.check(
            "jobs.health_shape",
            not missing and isinstance(health.get("running"), bool) and isinstance(health.get("active_workers"), int)
            and isinstance(health.get("oldest_queued_seconds"), (int, type(None))) and counts_ok,
            f"missing={missing} running={health.get('running') if isinstance(health,dict) else None} "
            f"active_workers={health.get('active_workers') if isinstance(health,dict) else None} counts={counts}",
            gate="G5",
            evidence=health,
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.health_shape", False, str(exc), gate="G5")

    try:
        listed, _, _, _ = unwrap(admin, "GET", "/api/v1/jobs?limit=200")
        items = listed.get("items") if isinstance(listed, dict) else None
        by_id = {str(j.get("id")): j for j in (items or []) if isinstance(j, dict)}
        rec.check(
            "jobs.list_contains_seeded",
            isinstance(items, list) and failed_job_id in by_id and queued_job_id in by_id,
            f"ids={sorted(by_id)[:12]} expected={failed_job_id},{queued_job_id}",
            gate="G5",
        )
        failed = by_id.get(failed_job_id) or {}
        queued = by_id.get(queued_job_id) or {}
        rec.check(
            "jobs.seeded_failed_shape",
            not _missing_keys(failed, JOB_REQUIRED)
            and failed.get("status") == "failed"
            and failed.get("job_type") == "library.scan"
            and isinstance(failed.get("error"), dict)
            and failed["error"].get("code") == "M2_SEEDED_FAILURE"
            and isinstance(failed.get("progress"), dict)
            and failed["progress"].get("mode") == "failed",
            f"missing={_missing_keys(failed, JOB_REQUIRED)} status={failed.get('status')} "
            f"error={failed.get('error')} progress={failed.get('progress')}",
            gate="G5",
        )
        rec.check(
            "jobs.seeded_queued_shape",
            not _missing_keys(queued, JOB_REQUIRED)
            and queued.get("status") == "queued"
            and queued.get("job_type") == "library.scan"
            and queued.get("attempt") == 0,
            f"missing={_missing_keys(queued, JOB_REQUIRED)} status={queued.get('status')} attempt={queued.get('attempt')}",
            gate="G5",
        )
        resources = queued.get("resources") or []
        rec.check(
            "jobs.seeded_queued_resources",
            any(isinstance(r, dict) and r.get("resource_type") == "library" and str(r.get("resource_id")) == str(tv_id)
                and r.get("relation") == "target" for r in resources),
            f"resources={resources}",
            gate="G5",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.list_contains_seeded", False, str(exc), gate="G5")

    filters = [
        ("failed", "status=failed", lambda ids: failed_job_id in ids and queued_job_id not in ids, (200,)),
        ("queued", "status=queued", lambda ids: queued_job_id in ids and failed_job_id not in ids, (200,)),
        ("active_only", "active_only=true", lambda ids: queued_job_id in ids and failed_job_id not in ids, (200,)),
        ("job_type", "job_type=library.scan&limit=200", lambda ids: failed_job_id in ids and queued_job_id in ids, (200,)),
        ("resource", f"resource_type=library&resource_id={tv_id}", lambda ids: queued_job_id in ids and failed_job_id not in ids, (200,)),
    ]
    for label, query, predicate, allowed in filters:
        try:
            listed, _, _, _ = unwrap(admin, "GET", f"/api/v1/jobs?{query}")
            items = listed.get("items") if isinstance(listed, dict) else None
            ids = {str(j.get("id")) for j in (items or []) if isinstance(j, dict)}
            rec.check(f"jobs.filter_{label}", isinstance(items, list) and predicate(ids), f"ids={sorted(ids)[:12]}", gate="G5")
        except Exception as exc:  # noqa: BLE001
            rec.check(f"jobs.filter_{label}", False, str(exc), gate="G5")
    try:
        listed, _, _, _ = unwrap(admin, "GET", "/api/v1/jobs?limit=1")
        items = listed.get("items") if isinstance(listed, dict) else []
        rec.check("jobs.list_limit", isinstance(items, list) and len(items) == 1, f"count={len(items) if isinstance(items, list) else None}", gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.list_limit", False, str(exc), gate="G5")

    for label, path, allowed in (
        ("list_invalid_status_400", "/api/v1/jobs?status=queued,bogus", (400, 422)),
        ("list_limit_0_422", "/api/v1/jobs?limit=0", (400, 422)),
        ("list_limit_201_422", "/api/v1/jobs?limit=201", (400, 422)),
    ):
        st, raw, _ = admin.request("GET", path)
        rec.check(f"jobs.{label}", st in allowed and not error_envelope_problems(raw, st),
                  f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:180]!r}", gate="G5")

    # ------------------------------------------------------------------
    # 3. Detail / events / wait / 404s
    # ------------------------------------------------------------------
    try:
        detail, _, _, _ = unwrap(admin, "GET", f"/api/v1/jobs/{failed_job_id}")
        rec.check("jobs.detail_seeded", isinstance(detail, dict) and detail.get("id") == failed_job_id
                  and not _missing_keys(detail, JOB_REQUIRED),
                  f"missing={_missing_keys(detail, JOB_REQUIRED)} status={detail.get('status') if isinstance(detail,dict) else None}",
                  gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.detail_seeded", False, str(exc), gate="G5")

    try:
        events, _, _, _ = unwrap(admin, "GET", f"/api/v1/jobs/{failed_job_id}/events?after=0&limit=100")
        items = events.get("items") if isinstance(events, dict) else None
        types = [e.get("event_type") for e in (items or []) if isinstance(e, dict)]
        rec.check(
            "jobs.events_seeded",
            isinstance(items, list) and len(items) >= 2 and types[:2] == ["created", "failed"]
            and all(not _missing_keys(e, EVENT_REQUIRED) for e in items)
            and all(e.get("job_id") == failed_job_id for e in items if isinstance(e, dict)),
            f"types={types} missing={[_missing_keys(e, EVENT_REQUIRED) for e in (items or []) if _missing_keys(e, EVENT_REQUIRED)]}",
            gate="G5",
        )
        later, _, _, _ = unwrap(admin, "GET", f"/api/v1/jobs/{failed_job_id}/events?after=1&limit=100")
        later_items = later.get("items") if isinstance(later, dict) else []
        rec.check("jobs.events_after_cursor", isinstance(later_items, list) and len(later_items) == len(items or []) - 1
                  and all(e.get("revision", 0) > 1 for e in later_items if isinstance(e, dict)),
                  f"later={[e.get('event_type') for e in (later_items or []) if isinstance(e,dict)]}", gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.events_seeded", False, str(exc), gate="G5")

    try:
        wait_changed, _, _, _ = unwrap(
            admin, "GET", f"/api/v1/jobs/{failed_job_id}/wait?after_revision=0&wait_seconds=0.2"
        )
        rec.check(
            "jobs.wait_changed_true",
            isinstance(wait_changed, dict) and wait_changed.get("changed") is True
            and isinstance(wait_changed.get("job"), dict),
            f"changed={wait_changed.get('changed') if isinstance(wait_changed,dict) else None}",
            gate="G5",
        )
        started = time.monotonic()
        wait_same, _, _, _ = unwrap(
            admin, "GET", f"/api/v1/jobs/{failed_job_id}/wait?after_revision=99&wait_seconds=0.3"
        )
        elapsed = time.monotonic() - started
        rec.check(
            "jobs.wait_changed_false",
            isinstance(wait_same, dict) and wait_same.get("changed") is False
            and elapsed >= 0.2 and isinstance(wait_same.get("job"), dict),
            f"changed={wait_same.get('changed') if isinstance(wait_same,dict) else None} elapsed={elapsed:.2f}s",
            gate="G5",
        )
        st, raw, _ = admin.request("GET", f"/api/v1/jobs/{failed_job_id}/wait?after_revision=0&wait_seconds=0")
        rec.check("jobs.wait_validation_422", st in (400, 422) and not error_envelope_problems(raw, st),
                  f"status={st} envelope={error_envelope_problems(raw, st)}", gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.wait_changed_true", False, str(exc), gate="G5")

    for label, method, path in (
        ("unknown_detail_404", "GET", "/api/v1/jobs/no-such-job-m2"),
        ("unknown_events_404", "GET", "/api/v1/jobs/no-such-job-m2/events"),
        ("unknown_wait_404", "GET", "/api/v1/jobs/no-such-job-m2/wait?after_revision=0&wait_seconds=0.1"),
        ("unknown_cancel_404", "POST", "/api/v1/jobs/no-such-job-m2/cancel"),
        ("unknown_retry_404", "POST", "/api/v1/jobs/no-such-job-m2/retry"),
        ("unknown_dismiss_404", "POST", "/api/v1/jobs/no-such-job-m2/dismiss"),
        ("unknown_undismiss_404", "POST", "/api/v1/jobs/no-such-job-m2/undismiss"),
    ):
        st, raw, _ = admin.request(method, path)
        rec.check(f"jobs.{label}", st == 404 and not error_envelope_problems(raw, st),
                  f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:160]!r}", gate="G5")

    # ------------------------------------------------------------------
    # 4. Dismiss / undismiss / dismiss-all
    # ------------------------------------------------------------------
    try:
        data, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{failed_job_id}/dismiss", body={})
        rec.check("jobs.dismiss_failed", isinstance(data, dict) and data.get("dismissed") is True
                  and isinstance(data.get("job"), dict) and data["job"].get("dismissed_at") is not None
                  and data["job"].get("status") == "failed",
                  f"data={data}", gate="G5")
        data2, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{failed_job_id}/dismiss", body={})
        rec.check("jobs.dismiss_idempotent", isinstance(data2, dict) and data2.get("dismissed") is False
                  and isinstance(data2.get("job"), dict) and data2["job"].get("dismissed_at") is not None,
                  f"data={data2}", gate="G5")
        st, raw, _ = admin.request("POST", f"/api/v1/jobs/{queued_job_id}/dismiss", body={})
        rec.check("jobs.dismiss_queued_400", st in (400, 409, 422) and not error_envelope_problems(raw, st),
                  f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:180]!r}", gate="G5")
        data3, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{failed_job_id}/undismiss")
        rec.check("jobs.undismiss_restores", isinstance(data3, dict) and data3.get("dismissed") is False
                  and isinstance(data3.get("job"), dict) and data3["job"].get("dismissed_at") is None,
                  f"data={data3}", gate="G5")
        data4, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{failed_job_id}/undismiss")
        rec.check("jobs.undismiss_idempotent", isinstance(data4, dict) and isinstance(data4.get("job"), dict)
                  and data4["job"].get("dismissed_at") is None, f"data={data4}", gate="G5")
        dismissed_all, _, _, _ = unwrap(admin, "POST", "/api/v1/jobs/dismiss-all", body={})
        dismissed_jobs = dismissed_all.get("jobs") if isinstance(dismissed_all, dict) else []
        ids = {str(j.get("id")) for j in (dismissed_jobs or []) if isinstance(j, dict)}
        rec.check(
            "jobs.dismiss_all",
            isinstance(dismissed_all, dict) and isinstance(dismissed_all.get("dismissed"), int)
            and dismissed_all["dismissed"] >= 1 and failed_job_id in ids,
            f"dismissed={dismissed_all.get('dismissed') if isinstance(dismissed_all,dict) else None} ids={sorted(ids)}",
            gate="G5",
        )
        after = get_job(admin, failed_job_id) or {}
        rec.check("jobs.dismiss_all_persisted", after.get("dismissed_at") is not None, f"dismissed_at={after.get('dismissed_at')}", gate="G5")
        dismissed_again, _, _, _ = unwrap(admin, "POST", "/api/v1/jobs/dismiss-all", body={})
        rec.check("jobs.dismiss_all_idempotent", isinstance(dismissed_again, dict) and dismissed_again.get("dismissed") == 0,
                  f"dismissed={dismissed_again.get('dismissed') if isinstance(dismissed_again,dict) else None}", gate="G5")
        typed, _, _, _ = unwrap(admin, "POST", "/api/v1/jobs/dismiss-all", body={"job_type": "no.such.type"})
        rec.check("jobs.dismiss_all_job_type_filter", isinstance(typed, dict) and typed.get("dismissed") == 0,
                  f"dismissed={typed.get('dismissed') if isinstance(typed,dict) else None}", gate="G5")
        unwrap(admin, "POST", f"/api/v1/jobs/{failed_job_id}/undismiss")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.dismiss_flow", False, str(exc), gate="G5")

    # ------------------------------------------------------------------
    # 5. Retry failed job -> new job runs scan and succeeds
    # ------------------------------------------------------------------
    try:
        retried, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{failed_job_id}/retry")
        new_job = retried.get("job") if isinstance(retried, dict) else None
        new_id = str(new_job.get("id")) if isinstance(new_job, dict) else ""
        rec.check(
            "jobs.retry_creates_new_job",
            isinstance(retried, dict) and retried.get("created") is True and isinstance(new_job, dict)
            and new_id and new_id != failed_job_id
            and new_job.get("retry_of_job_id") == failed_job_id
            and new_job.get("job_type") == "library.scan"
            and isinstance(new_job.get("input_data"), dict)
            and int(new_job["input_data"].get("library_id") or 0) == movies_id,
            f"created={retried.get('created') if isinstance(retried,dict) else None} "
            f"new_id={new_id} retry_of={new_job.get('retry_of_job_id') if isinstance(new_job,dict) else None} "
            f"input={new_job.get('input_data') if isinstance(new_job,dict) else None}",
            gate="G5",
        )
        if new_id:
            final = wait_job(admin, new_id, timeout=args.job_timeout)
            rec.check(
                "jobs.retry_job_succeeds",
                isinstance(final, dict) and final.get("status") == "succeeded",
                f"final_status={final.get('status') if isinstance(final,dict) else None} "
                f"error={final.get('error') if isinstance(final,dict) else None}",
                gate="G5",
                evidence={"id": new_id, "status": final.get("status") if isinstance(final, dict) else None,
                          "progress": final.get("progress") if isinstance(final, dict) else None},
            )
            ev_types = [e.get("event_type") for e in job_events(admin, new_id)]
            rec.check("jobs.retry_job_events", "created" in ev_types and "succeeded" in ev_types,
                      f"event_types={ev_types}", gate="G5")
            st, raw, _ = admin.request("POST", f"/api/v1/jobs/{new_id}/retry")
            rec.check("jobs.retry_terminal_400", st in (400, 409) and not error_envelope_problems(raw, st),
                      f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:180]!r}", gate="G5")
        st, raw, _ = admin.request("POST", f"/api/v1/jobs/{queued_job_id}/retry")
        rec.check("jobs.retry_queued_400", st in (400, 409) and not error_envelope_problems(raw, st),
                  f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:180]!r}", gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.retry_flow", False, str(exc), gate="G5")

    # ------------------------------------------------------------------
    # 6. Scan dedupe against seeded queued job, then cancel queued job
    # ------------------------------------------------------------------
    try:
        dedupe, _, status, _ = unwrap(admin, "POST", f"/api/v1/libraries/{tv_id}/scan", expect=(202,))
        rec.check(
            "jobs.scan_dedupe_reuses_queued_job",
            status == 202 and isinstance(dedupe, dict) and dedupe.get("started") is True
            and dedupe.get("created") is False and dedupe.get("job_id") == queued_job_id,
            f"status={status} data={dedupe}",
            gate="G5",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.scan_dedupe_reuses_queued_job", False, str(exc), gate="G5")

    try:
        cancelled, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{queued_job_id}/cancel")
        cjob = cancelled.get("job") if isinstance(cancelled, dict) else {}
        rec.check(
            "jobs.cancel_queued",
            isinstance(cancelled, dict) and cancelled.get("cancelled") is True
            and isinstance(cjob, dict) and cjob.get("status") == "cancelled"
            and cjob.get("cancel_requested_at") is not None and cjob.get("finished_at") is not None,
            f"data={cancelled}",
            gate="G5",
        )
        again, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{queued_job_id}/cancel")
        rec.check("jobs.cancel_terminal_noop", isinstance(again, dict) and again.get("cancelled") is False
                  and isinstance(again.get("job"), dict) and again["job"].get("status") == "cancelled",
                  f"data={again}", gate="G5")
        ev_types = [e.get("event_type") for e in job_events(admin, queued_job_id)]
        rec.check("jobs.cancel_event_recorded", "cancelled" in ev_types, f"event_types={ev_types}", gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.cancel_queued", False, str(exc), gate="G5")

    # ------------------------------------------------------------------
    # 7. Cancel a running scan (temporary library with many files)
    # ------------------------------------------------------------------
    temp_lib_id = None
    cancel_root = media_dir / "jobs-cancel-root"
    try:
        if cancel_root.exists():
            shutil.rmtree(cancel_root, ignore_errors=True)
        cancel_root.mkdir(parents=True, exist_ok=True)
        created_lib, _, _, _ = unwrap(
            admin,
            "POST",
            "/api/v1/libraries",
            body={"name": f"M2 Cancel Scan {int(time.time())}", "kind": "movie", "root_paths": [str(cancel_root)]},
        )
        temp_lib_id = int(created_lib.get("id")) if isinstance(created_lib, dict) and isinstance(created_lib.get("id"), int) else None
        rec.check("jobs.cancel_scan_library_created", temp_lib_id is not None, f"data={created_lib}", gate="G5")

        # Wait for the auto-enqueued empty-root scan to settle before adding files.
        if temp_lib_id is not None:
            deadline = time.monotonic() + 20
            while time.monotonic() < deadline:
                listed, _, _, _ = unwrap(
                    admin, "GET", f"/api/v1/jobs?active_only=true&resource_type=library&resource_id={temp_lib_id}&limit=20"
                )
                if not (listed.get("items") if isinstance(listed, dict) else None):
                    break
                time.sleep(0.2)

        count = max(5, int(args.cancel_files))
        for index in range(count):
            subdir = cancel_root / f"item-{index:03d}"
            subdir.mkdir(parents=True, exist_ok=True)
            (subdir / "movie.nfo").write_text(
                "<?xml version=\"1.0\" encoding=\"utf-8\"?>\n<movie>\n"
                f"  <title>取消测试电影 {index}</title>\n  <year>2020</year>\n  <tmdbid>300</tmdbid>\n</movie>\n",
                encoding="utf-8",
            )
            (subdir / f"Cancel Movie {index:03d} (2020).mkv").write_bytes(b"cancel-scan-fixture" * 256)

        if temp_lib_id is not None:
            scan_data, _, scan_status, _ = unwrap(admin, "POST", f"/api/v1/libraries/{temp_lib_id}/scan", expect=(202,))
            scan_job_id = str(scan_data.get("job_id")) if isinstance(scan_data, dict) else ""
            rec.check(
                "jobs.cancel_scan_started",
                scan_status == 202 and bool(scan_job_id) and isinstance(scan_data, dict)
                and scan_data.get("created") is True,
                f"status={scan_status} data={scan_data}",
                gate="G5",
            )
            running = wait_job(
                admin,
                scan_job_id,
                timeout=15.0,
                poll=0.05,
                until=lambda j: j.get("status") in ("running", "cancelling") or j.get("status") in ("succeeded", "failed", "cancelled"),
            )
            caught_running = isinstance(running, dict) and running.get("status") == "running"
            if not caught_running:
                rec.check(
                    "jobs.cancel_running_scan_caught_running",
                    False,
                    f"scan was not caught running: status={running.get('status') if isinstance(running,dict) else None}; "
                    f"start the candidate with M2_FFPROBE_DELAY=0.2 and ensure the ffprobe shim is on PATH",
                    gate="G5",
                    evidence={"job_id": scan_job_id, "status": running.get("status") if isinstance(running, dict) else None},
                )
            else:
                rec.check("jobs.cancel_running_scan_caught_running", True, f"job_id={scan_job_id} status=running", gate="G5")
                cancel_resp, _, _, _ = unwrap(admin, "POST", f"/api/v1/jobs/{scan_job_id}/cancel")
                cj = cancel_resp.get("job") if isinstance(cancel_resp, dict) else {}
                rec.check(
                    "jobs.cancel_running_scan_request",
                    isinstance(cancel_resp, dict) and cancel_resp.get("cancelled") is True
                    and isinstance(cj, dict) and cj.get("status") in ("cancelling", "cancelled"),
                    f"data={cancel_resp}",
                    gate="G5",
                )
                final = wait_job(admin, scan_job_id, timeout=45.0, poll=0.1)
                rec.check(
                    "jobs.cancel_running_scan_reaches_cancelled",
                    isinstance(final, dict) and final.get("status") == "cancelled",
                    f"final_status={final.get('status') if isinstance(final,dict) else None} "
                    f"error={final.get('error') if isinstance(final,dict) else None}",
                    gate="G5",
                    evidence={"id": scan_job_id, "status": final.get("status") if isinstance(final, dict) else None,
                              "progress": final.get("progress") if isinstance(final, dict) else None},
                )
                ev_types = [e.get("event_type") for e in job_events(admin, scan_job_id)]
                rec.check(
                    "jobs.cancel_running_scan_events",
                    "cancelled" in ev_types and any(t in ev_types for t in ("cancel_requested", "cancelled")),
                    f"event_types={ev_types}",
                    gate="G5",
                )
                # Worker frees its slot and the API stays responsive after cancellation.
                deadline = time.monotonic() + 15.0
                health = None
                while time.monotonic() < deadline:
                    health, _, _, _ = unwrap(admin, "GET", "/api/v1/jobs/health")
                    if isinstance(health, dict) and health.get("active_workers") == 0:
                        break
                    time.sleep(0.25)
                rec.check(
                    "jobs.cancel_running_scan_worker_recovers",
                    isinstance(health, dict) and health.get("active_workers") == 0
                    and isinstance(health.get("running"), bool),
                    f"health={health}",
                    gate="G5",
                )
    except Exception as exc:  # noqa: BLE001
        rec.check("jobs.cancel_running_scan", False, str(exc), gate="G5")
    finally:
        if temp_lib_id is not None:
            try:
                status, raw, _ = admin.request("DELETE", f"/api/v1/libraries/{temp_lib_id}")
                if status == 409:
                    time.sleep(1.0)
                    status, raw, _ = admin.request("DELETE", f"/api/v1/libraries/{temp_lib_id}")
                rec.check("jobs.cancel_scan_library_cleanup", status == 200,
                          f"status={status} body={raw[:160]!r}", gate="G5", severity="note")
            except Exception as exc:  # noqa: BLE001
                rec.check("jobs.cancel_scan_library_cleanup", False, str(exc), gate="G5", severity="note")
        shutil.rmtree(cancel_root, ignore_errors=True)

    # ------------------------------------------------------------------
    # 8. Scheduled tasks
    # ------------------------------------------------------------------
    baseline_task = {}
    try:
        tasks, _, _, _ = unwrap(admin, "GET", "/api/v1/scheduled-tasks")
        rows = tasks if isinstance(tasks, list) else None
        by_key = {str(t.get("key")): t for t in (rows or []) if isinstance(t, dict)}
        rec.check(
            "scheduler.list_core_tasks",
            isinstance(rows, list) and bool(rows) and CORE_TASKS.issubset(set(by_key)),
            f"keys={sorted(by_key)} missing={sorted(CORE_TASKS - set(by_key))}",
            gate="G5",
        )
        bad_shapes = {k: _missing_keys(v, TASK_REQUIRED) for k, v in by_key.items() if _missing_keys(v, TASK_REQUIRED)}
        rec.check("scheduler.view_shape", not bad_shapes, f"bad_shapes={bad_shapes}", gate="G5")
        rec.check(
            "scheduler.defaults_cleanup_task_runs",
            isinstance(by_key.get("cleanup_task_runs"), dict)
            and by_key["cleanup_task_runs"].get("trigger_type") == "cron"
            and by_key["cleanup_task_runs"].get("cron_expr") == "30 4 * * *"
            and by_key["cleanup_task_runs"].get("enabled") is True,
            f"row={by_key.get('cleanup_task_runs')}",
            gate="G5",
        )
        rec.check(
            "scheduler.defaults_library_reconcile",
            isinstance(by_key.get("library_reconcile"), dict)
            and by_key["library_reconcile"].get("trigger_type") == "interval"
            and by_key["library_reconcile"].get("interval_seconds") == 21600,
            f"row={by_key.get('library_reconcile')}",
            gate="G5",
        )
        rec.check(
            "scheduler.defaults_library_recycle_purge",
            isinstance(by_key.get("library_recycle_purge"), dict)
            and by_key["library_recycle_purge"].get("trigger_type") == "interval"
            and by_key["library_recycle_purge"].get("interval_seconds") == 3600,
            f"row={by_key.get('library_recycle_purge')}",
            gate="G5",
        )
        baseline_task = dict(by_key.get("cleanup_task_runs") or {})
    except Exception as exc:  # noqa: BLE001
        rec.check("scheduler.list_core_tasks", False, str(exc), gate="G5")

    put = lambda task_key, body: request_json(admin, "PUT", f"/api/v1/scheduled-tasks/{task_key}", body=body)  # noqa: E731
    for label, task_key, body, allowed in (
        ("unknown_task_404", "no_such_task_m2", {"enabled": True, "trigger_type": "interval", "interval_seconds": 60}, (404,)),
        ("interval_below_min_400", "cleanup_task_runs", {"enabled": True, "trigger_type": "interval", "interval_seconds": 59}, (400, 422)),
        ("interval_missing_400", "cleanup_task_runs", {"enabled": True, "trigger_type": "interval"}, (400, 422)),
        ("cron_empty_400", "cleanup_task_runs", {"enabled": True, "trigger_type": "cron", "cron_expr": "   "}, (400, 422)),
        ("cron_invalid_400", "cleanup_task_runs", {"enabled": True, "trigger_type": "cron", "cron_expr": "not-a-cron"}, (400, 422)),
        ("trigger_invalid_422", "cleanup_task_runs", {"enabled": True, "trigger_type": "bogus"}, (422, 400)),
    ):
        st, parsed, _, raw = put(task_key, body)
        rec.check(
            f"scheduler.{label}",
            st in allowed and not error_envelope_problems(raw, st),
            f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:200]!r}",
            gate="G5",
        )

    try:
        st, rw, _ = member.request("PUT", "/api/v1/scheduled-tasks/cleanup_task_runs",
                                   body={"enabled": True, "trigger_type": "interval", "interval_seconds": 120})
        rec.check("scheduler.member_put_403", st == 403 and not error_envelope_problems(rw, st),
                  f"status={st} envelope={error_envelope_problems(rw, st)}", gate="G5")
    except Exception as exc:  # noqa: BLE001
        rec.check("scheduler.member_put_403", False, str(exc), gate="G5")

    try:
        updated, _, _, _ = unwrap(
            admin,
            "PUT",
            "/api/v1/scheduled-tasks/cleanup_task_runs",
            body={"enabled": True, "trigger_type": "interval", "interval_seconds": 600},
        )
        rec.check(
            "scheduler.put_interval",
            isinstance(updated, dict) and updated.get("key") == "cleanup_task_runs"
            and updated.get("enabled") is True and updated.get("trigger_type") == "interval"
            and updated.get("interval_seconds") == 600 and updated.get("cron_expr") in (None, ""),
            f"data={updated}",
            gate="G5",
        )
        listed, _, _, _ = unwrap(admin, "GET", "/api/v1/scheduled-tasks")
        row = next((t for t in (listed or []) if isinstance(t, dict) and t.get("key") == "cleanup_task_runs"), None)
        rec.check("scheduler.put_interval_persisted_api", isinstance(row, dict) and row.get("interval_seconds") == 600
                  and row.get("trigger_type") == "interval",
                  f"row={row}", gate="G5")
        if args.db and args.db.is_file():
            rows = _db_query(
                args.db,
                "SELECT enabled, trigger_type, interval_seconds, cron_expr FROM scheduled_task WHERE task_key=?",
                ("cleanup_task_runs",),
            )
            rec.check(
                "scheduler.put_interval_persisted_db",
                len(rows) == 1 and bool(rows[0][0]) and rows[0][1] == "interval"
                and rows[0][2] == 600 and not rows[0][3],
                f"rows={rows}",
                gate="G5",
            )
        if args.wait_scheduler_run:
            if not (args.db and args.db.is_file()):
                rec.skip("scheduler.live_run", "--wait-scheduler-run requires --db", gate="G5")
            else:
                started_at = time.strftime("%Y-%m-%d %H:%M:%S", time.gmtime())
                unwrap(
                    admin,
                    "PUT",
                    "/api/v1/scheduled-tasks/cleanup_task_runs",
                    body={"enabled": True, "trigger_type": "interval", "interval_seconds": 60},
                )
                deadline = time.monotonic() + args.scheduler_run_timeout
                task_run_row = None
                while time.monotonic() < deadline:
                    rows = _db_query(
                        args.db,
                        "SELECT task_key, status, started_at, finished_at, duration_ms FROM task_run "
                        "WHERE task_key=? AND started_at>=? ORDER BY id DESC LIMIT 1",
                        ("cleanup_task_runs", started_at),
                    )
                    if rows:
                        task_run_row = rows[0]
                        if task_run_row[1] in ("success", "failed"):
                            break
                    time.sleep(0.5)
                rec.check(
                    "scheduler.live_run",
                    task_run_row is not None and task_run_row[1] == "success",
                    f"task_run={task_run_row} waited_start={started_at}",
                    gate="G5",
                )
    except Exception as exc:  # noqa: BLE001
        rec.check("scheduler.put_interval", False, str(exc), gate="G5")
    finally:
        # Always restore the default cleanup schedule.
        try:
            restored, _, _, _ = unwrap(
                admin,
                "PUT",
                "/api/v1/scheduled-tasks/cleanup_task_runs",
                body={"enabled": True, "trigger_type": "cron", "cron_expr": baseline_task.get("cron_expr") or "30 4 * * *"},
            )
            rec.check(
                "scheduler.restore_default",
                isinstance(restored, dict) and restored.get("trigger_type") == "cron"
                and restored.get("cron_expr") == "30 4 * * *" and restored.get("interval_seconds") in (None, 0),
                f"data={restored}",
                gate="G5",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("scheduler.restore_default", False, str(exc), gate="G5")

    return rec.finish(json_out=args.json_out, extra={
        "base": args.base,
        "fixture_state": str(args.fixture_state),
        "db_checked": bool(args.db and args.db.is_file()),
        "wait_scheduler_run": bool(args.wait_scheduler_run),
    })


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
