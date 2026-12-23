#!/usr/bin/env python3
"""M2 live verification: real SSE task event stream (GET /api/v1/jobs/stream).

Verifies the streaming contract end to end against a FRESH prepared seed DB
copy (see prepare_fixture.py):
  * admin-only (anonymous 401, member 403, error envelopes);
  * response is text/event-stream with Cache-Control: no-cache, no-transform,
    X-Accel-Buffering: no, security headers and the frozen spec hash header;
  * first connect sends ``event: ready`` with the current event cursor and no
    id field;
  * a queued-job cancel is pushed as ``id: <n>`` + ``event: job`` + JSON data
    with id/job_id/revision/event_type/payload/created_at;
  * reconnecting with ``Last-Event-ID: <cursor>`` or ``?after=<cursor>``
    replays missed job events WITHOUT a ready event; ``?after=0`` replays from
    the beginning without ready;
  * a fresh connection receives newer events as they happen (dismiss event);
  * a disconnected client does not break the server;
  * optional ``--wait-heartbeat`` waits up to 40s for a ``: heartbeat`` comment
    (the stream emits one after ~30s idle).

Execution order matters: the seeded failed/queued jobs from prepare_fixture.py
must still be untouched when this suite starts (use a fresh DB copy).

Usage:
  python3 server/acceptance/m2-verify/verify_sse.py \
      --base http://127.0.0.1:18002 --repo /path/to/MovieClaw \
      --profile manifest --fixture-state /tmp/m2/fixture_state.json \
      --json-out evidence/sse.json [--wait-heartbeat]
Exit 0 = no blocker failures.
"""

from __future__ import annotations

import argparse
import json
import sys
import time
from pathlib import Path

HERE = Path(__file__).resolve().parent
sys.path.insert(0, str(HERE))
from common import (  # noqa: E402
    FROZEN_SPEC_SHA16,
    Recorder,
    SSEStream,
    Session,
    credentials,
    error_envelope_problems,
    header,
    load_json,
    main_wrapper,
    parse_sse_job_payload,
    security_header_problems,
    session_for,
)

PAYLOAD_KEYS = ["id", "job_id", "revision", "event_type", "payload", "created_at"]


def _event_ok(event: dict) -> tuple[bool, str]:
    if event.get("kind") != "event" or event.get("event") != "job":
        return False, f"not a job event: {event}"
    raw_id = event.get("id")
    if not isinstance(raw_id, str) or not raw_id.isdigit():
        return False, f"event id is not a numeric string: {raw_id!r}"
    payload = parse_sse_job_payload(event)
    if not isinstance(payload, dict):
        return False, f"job event data is not JSON object: {event.get('data')!r}"
    missing = [k for k in PAYLOAD_KEYS if k not in payload]
    if missing:
        return False, f"payload missing keys={missing}: {payload}"
    if str(payload.get("id")) != raw_id:
        return False, f"payload.id={payload.get('id')!r} != event id={raw_id!r}"
    if not isinstance(payload.get("job_id"), str) or not payload["job_id"]:
        return False, f"payload.job_id invalid: {payload!r}"
    if not isinstance(payload.get("revision"), int):
        return False, f"payload.revision not int: {payload!r}"
    if not isinstance(payload.get("event_type"), str) or not payload["event_type"]:
        return False, f"payload.event_type invalid: {payload!r}"
    if not isinstance(payload.get("payload"), dict):
        return False, f"payload.payload not object: {payload!r}"
    if not isinstance(payload.get("created_at"), str) or not payload["created_at"]:
        return False, f"payload.created_at invalid: {payload!r}"
    return True, "ok"


def _wait_job_event(stream: SSEStream, predicate, timeout: float = 12.0) -> tuple[list[dict], dict | None]:
    events, _ = stream.read_until(
        lambda collected: any(
            (p := parse_sse_job_payload(e)) is not None and predicate(p) for e in collected
        ),
        timeout=timeout,
    )
    found = None
    for e in events:
        p = parse_sse_job_payload(e)
        if p is not None and predicate(p):
            found = p
            break
    return events, found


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
    parser.add_argument("--timeout", type=float, default=20.0)
    parser.add_argument("--event-timeout", type=float, default=12.0)
    parser.add_argument("--wait-heartbeat", action="store_true",
                        help="wait up to 40s for a ': heartbeat' comment")
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    creds = credentials(args)
    state = load_json(args.fixture_state)
    rec = Recorder("M2 SSE verification")
    jobs_state = state.get("jobs") or {}
    failed_job_id = str(jobs_state.get("failed_job_id") or "m2-failed-job")
    queued_job_id = str(jobs_state.get("queued_job_id") or "m2-queued-job")

    admin_login = Session(args.base, timeout=args.timeout)
    ok, admin_cookie = admin_login.login(creds["admin_user"], creds["admin_password"])
    if not ok:
        rec.check("sse.admin_login", False, admin_cookie, gate="G5")
        return rec.finish(json_out=args.json_out)
    rec.check("sse.admin_login", True, "admin cookie acquired", gate="G5")
    admin = session_for(args.base, creds["admin_user"], creds["admin_password"], timeout=args.timeout)
    member = session_for(args.base, creds["member_user"], creds["member_password"], timeout=args.timeout)

    # ------------------------------------------------------------------
    # 1. Auth boundary
    # ------------------------------------------------------------------
    anon = Session(args.base, timeout=args.timeout)
    st, raw, _ = anon.request("GET", "/api/v1/jobs/stream")
    rec.check("sse.anonymous_401", st == 401 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:160]!r}", gate="G3")
    st, raw, _ = member.request("GET", "/api/v1/jobs/stream")
    rec.check("sse.member_403", st == 403 and not error_envelope_problems(raw, st),
              f"status={st} envelope={error_envelope_problems(raw, st)} body={raw[:160]!r}", gate="G3")

    # ------------------------------------------------------------------
    # 2. Headers + ready event
    # ------------------------------------------------------------------
    stream: SSEStream | None = None
    ready_cursor: int | None = None
    try:
        stream = SSEStream(args.base, "/api/v1/jobs/stream", cookie=admin_cookie, timeout=args.timeout)
        hdrs = stream.headers
        content_type = (header(hdrs, "Content-Type") or "").lower()
        cache_control = (header(hdrs, "Cache-Control") or "").lower()
        x_accel = header(hdrs, "X-Accel-Buffering")
        sec = security_header_problems(hdrs)
        spec_hash = header(hdrs, "X-Movieclaw-Spec-Hash")
        rec.check(
            "sse.stream_headers",
            stream.status == 200
            and content_type.startswith("text/event-stream")
            and "no-cache" in cache_control and "no-transform" in cache_control
            and x_accel == "no"
            and not sec
            and spec_hash == FROZEN_SPEC_SHA16,
            f"status={stream.status} content-type={content_type!r} cache-control={cache_control!r} "
            f"x-accel-buffering={x_accel!r} security_problems={sec} spec_hash={spec_hash!r}",
            gate="G5",
            evidence={"headers": hdrs},
        )
        first = stream.read_event(timeout=args.event_timeout)
        ready_ok = first.get("kind") == "event" and first.get("event") == "ready"
        cursor_value = None
        if ready_ok:
            try:
                cursor_value = int(str(first.get("data") or "").strip())
            except ValueError:
                ready_ok = False
        rec.check(
            "sse.ready_event",
            ready_ok and first.get("id") is None and isinstance(cursor_value, int) and cursor_value >= 0,
            f"first_event={first}",
            gate="G5",
        )
        if ready_ok and isinstance(cursor_value, int):
            ready_cursor = cursor_value
    except Exception as exc:  # noqa: BLE001
        rec.check("sse.ready_event", False, str(exc), gate="G5")
    finally:
        if stream is not None:
            stream.close()

    # ------------------------------------------------------------------
    # 3. Live job event (cancel seeded queued job) on a running stream
    # ------------------------------------------------------------------
    live_stream: SSEStream | None = None
    cancelled_event_id: int | None = None
    try:
        live_stream = SSEStream(args.base, "/api/v1/jobs/stream", cookie=admin_cookie, timeout=args.timeout)
        first = live_stream.read_event(timeout=args.event_timeout)
        if not (first.get("kind") == "event" and first.get("event") == "ready"):
            raise AssertionError(f"expected ready event, got {first}")
        live_cursor = int(str(first.get("data") or "0").strip())
        if ready_cursor is None:
            ready_cursor = live_cursor
        cancel_status, cancel_raw, _ = admin.request("POST", f"/api/v1/jobs/{queued_job_id}/cancel")
        if cancel_status != 200:
            raise AssertionError(f"cancel request status={cancel_status} body={cancel_raw[:180]!r}")
        events, found = _wait_job_event(
            live_stream,
            lambda p: p.get("job_id") == queued_job_id and p.get("event_type") == "cancelled",
            timeout=args.event_timeout,
        )
        job_events = [e for e in events if parse_sse_job_payload(e) is not None]
        ok_shape, detail_shape = (_event_ok(job_events[0]) if job_events else (False, "no job event received"))
        rec.check(
            "sse.live_cancelled_event",
            found is not None and ok_shape,
            f"found={found} shape={detail_shape} events={[e.get('event') for e in events]}",
            gate="G5",
            evidence={"event": job_events[0] if job_events else None},
        )
        if found is not None:
            try:
                cancelled_event_id = int(str(found.get("id")))
            except (TypeError, ValueError):
                cancelled_event_id = None
            rec.check(
                "sse.ready_cursor_before_new_event",
                ready_cursor is not None and cancelled_event_id is not None and cancelled_event_id > ready_cursor,
                f"ready_cursor={ready_cursor} cancelled_event_id={cancelled_event_id}",
                gate="G5",
            )
    except Exception as exc:  # noqa: BLE001
        rec.check("sse.live_cancelled_event", False, str(exc), gate="G5")
    finally:
        if live_stream is not None:
            live_stream.close()

    # ------------------------------------------------------------------
    # 4. Last-Event-ID replay (no ready) and ?after=<cursor> replay
    # ------------------------------------------------------------------
    if ready_cursor is None:
        rec.check("sse.replay_precondition", False, "no ready cursor captured", gate="G5")
    else:
        for label, path, headers in (
            ("last_event_id", "/api/v1/jobs/stream", {"Last-Event-ID": str(ready_cursor)}),
            ("after_cursor", f"/api/v1/jobs/stream?after={ready_cursor}", None),
        ):
            replay: SSEStream | None = None
            try:
                replay = SSEStream(args.base, path, cookie=admin_cookie, headers=headers, timeout=args.timeout)
                if replay.status != 200:
                    raise AssertionError(f"status={replay.status}")
                first = replay.read_event(timeout=args.event_timeout)
                is_ready = first.get("kind") == "event" and first.get("event") == "ready"
                payload = parse_sse_job_payload(first)
                ok_shape, detail_shape = (_event_ok(first) if not is_ready else (False, "got ready"))
                rec.check(
                    f"sse.replay_{label}_no_ready_and_replays_cancelled",
                    not is_ready and isinstance(payload, dict)
                    and payload.get("job_id") == queued_job_id
                    and payload.get("event_type") == "cancelled"
                    and ok_shape,
                    f"first={first} shape={detail_shape}",
                    gate="G5",
                )
            except Exception as exc:  # noqa: BLE001
                rec.check(f"sse.replay_{label}", False, str(exc), gate="G5")
            finally:
                if replay is not None:
                    replay.close()

        # after=0 replays from the beginning without a ready event
        replay0: SSEStream | None = None
        try:
            replay0 = SSEStream(args.base, "/api/v1/jobs/stream?after=0", cookie=admin_cookie, timeout=args.timeout)
            first = replay0.read_event(timeout=args.event_timeout)
            is_ready = first.get("kind") == "event" and first.get("event") == "ready"
            ok_shape, detail_shape = _event_ok(first)
            payload = parse_sse_job_payload(first)
            rec.check(
                "sse.replay_after_zero",
                not is_ready and isinstance(payload, dict) and payload.get("job_id") == failed_job_id
                and payload.get("event_type") == "created" and ok_shape,
                f"first={first} shape={detail_shape}",
                gate="G5",
            )
        except Exception as exc:  # noqa: BLE001
            rec.check("sse.replay_after_zero", False, str(exc), gate="G5")
        finally:
            if replay0 is not None:
                replay0.close()

    # ------------------------------------------------------------------
    # 5. Fresh connection receives subsequent live events (dismiss)
    # ------------------------------------------------------------------
    fresh: SSEStream | None = None
    try:
        fresh = SSEStream(args.base, "/api/v1/jobs/stream", cookie=admin_cookie, timeout=args.timeout)
        first = fresh.read_event(timeout=args.event_timeout)
        if not (first.get("kind") == "event" and first.get("event") == "ready"):
            raise AssertionError(f"expected ready, got {first}")
        dismiss_status, dismiss_raw, _ = admin.request("POST", f"/api/v1/jobs/{failed_job_id}/dismiss", body={})
        if dismiss_status != 200:
            raise AssertionError(f"dismiss status={dismiss_status} body={dismiss_raw[:180]!r}")
        events, found = _wait_job_event(
            fresh,
            lambda p: p.get("job_id") == failed_job_id and p.get("event_type") == "dismissed",
            timeout=args.event_timeout,
        )
        rec.check(
            "sse.fresh_connection_live_dismiss_event",
            found is not None,
            f"found={found} event_types={[parse_sse_job_payload(e).get('event_type') for e in events if parse_sse_job_payload(e)]}",
            gate="G5",
        )
        admin.request("POST", f"/api/v1/jobs/{failed_job_id}/undismiss")
    except Exception as exc:  # noqa: BLE001
        rec.check("sse.fresh_connection_live_dismiss_event", False, str(exc), gate="G5")
    finally:
        if fresh is not None:
            fresh.close()

    # ------------------------------------------------------------------
    # 6. Disconnect does not break the server
    # ------------------------------------------------------------------
    abrupt: SSEStream | None = None
    try:
        abrupt = SSEStream(args.base, "/api/v1/jobs/stream", cookie=admin_cookie, timeout=args.timeout)
        abrupt.read_event(timeout=args.event_timeout)
        abrupt.close()
        abrupt = None
        time.sleep(0.3)
        st, raw, _ = admin.request("GET", "/api/v1/jobs/health")
        healthy = st == 200
        check_stream: SSEStream | None = None
        try:
            check_stream = SSEStream(args.base, "/api/v1/jobs/stream", cookie=admin_cookie, timeout=args.timeout)
            first = check_stream.read_event(timeout=args.event_timeout)
            ready_again = first.get("kind") == "event" and first.get("event") == "ready"
        finally:
            if check_stream is not None:
                check_stream.close()
        rec.check(
            "sse.disconnect_server_healthy",
            healthy and ready_again,
            f"health_status={st} new_stream_ready={ready_again}",
            gate="G5",
        )
    except Exception as exc:  # noqa: BLE001
        rec.check("sse.disconnect_server_healthy", False, str(exc), gate="G5")
    finally:
        if abrupt is not None:
            abrupt.close()

    # ------------------------------------------------------------------
    # 7. Optional heartbeat
    # ------------------------------------------------------------------
    if args.wait_heartbeat:
        hb: SSEStream | None = None
        try:
            cursor = 0
            hb = SSEStream(args.base, f"/api/v1/jobs/stream?after={cursor}", cookie=admin_cookie, timeout=45.0)
            got = False
            deadline = time.monotonic() + 40.0
            while time.monotonic() < deadline:
                # A short socket timeout would close http.client's response
                # stream before the ~30s idle heartbeat arrives, so wait for
                # the remaining budget in one read.
                item = hb.read_event(timeout=max(0.05, deadline - time.monotonic()))
                if item.get("kind") == "comment" and "heartbeat" in str(item.get("text") or "").lower():
                    got = True
                    break
                if item.get("kind") == "eof":
                    break
            rec.check("sse.heartbeat", got, "waited up to 40s for ': heartbeat' comment", gate="G5")
        except Exception as exc:  # noqa: BLE001
            rec.check("sse.heartbeat", False, str(exc), gate="G5")
        finally:
            if hb is not None:
                hb.close()
    else:
        rec.skip("sse.heartbeat", "pass --wait-heartbeat to wait ~30s for the idle heartbeat comment", gate="G5")

    return rec.finish(json_out=args.json_out, extra={
        "base": args.base,
        "fixture_state": str(args.fixture_state),
        "ready_cursor": ready_cursor,
        "cancelled_event_id": cancelled_event_id,
        "wait_heartbeat": bool(args.wait_heartbeat),
    })


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
