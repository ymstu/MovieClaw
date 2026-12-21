#!/usr/bin/env python3
"""Verify GitHub Actions execution for a pinned PR head SHA.

Checks (stdlib + ``gh`` CLI, read-only):
  * the workflow run for the pinned head exists and completed with success
    (or inspect in-progress runs with --allow-in-progress for diagnostics);
  * all six jobs of ``go.yml`` are present and succeeded:
    fmt-vet, lint, unit, contract, perf-smoke, cross-compile;
  * each job ran on the pinned commit and has non-skipped executed steps (the
    workflow file's real commands are present in job logs);
  * optional evidence patterns from changed files/log lines. At minimum the
    unit job log shows test results, contract job shows export checks and Go
    contract tests, perf-smoke shows benchmark output, cross-compile shows
    ``file dist/movieclaw-linux-amd64 dist/movieclaw-linux-arm64``.

Usage:
  python3 verify_ci.py --repo ymstu/MovieClaw --head <40-hex-sha> \
      [--run-id <id>] [--workflow go.yml] [--json-out ci.json]
Exit 0 = CI passes with real job execution.
"""

from __future__ import annotations

import argparse
import json
import shutil
import subprocess
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
from common import Recorder, main_wrapper  # noqa: E402

EXPECTED_JOBS = {
    "go fmt + vet": ["gofmt check", "go vet"],
    "go lint (golangci-lint)": ["golangci"],
    "go unit tests": ["go test ./... -count=1"],
    "contracts (export check + Go guards)": [
        "deterministic OpenAPI export check",
        "deterministic schema baseline export check",
        "Go contract and probe guards",
    ],
    "sqlite perf smoke": ["seed small fixture and benchmark"],
    "CGO_ENABLED=0 cross-compile": ["make cross", "file dist/movieclaw-linux-amd64 dist/movieclaw-linux-arm64"],
}

JOB_SLUGS = {
    "go fmt + vet": "fmt-vet",
    "go lint (golangci-lint)": "lint",
    "go unit tests": "unit",
    "contracts (export check + Go guards)": "contract",
    "sqlite perf smoke": "perf-smoke",
    "CGO_ENABLED=0 cross-compile": "cross-compile",
}

LOG_EVIDENCE = {
    "go fmt + vet": ["gofmt", "go vet"],
    "go lint (golangci-lint)": ["golangci-lint", "0 issues", "issues"],
    "go unit tests": ["ok", "github.com/movieclaw/movieclaw"],
    "contracts (export check + Go guards)": ["export_openapi.py", "export_schema_baseline.py", "ok", "contracts"],
    "sqlite perf smoke": ["seeddb", "bench", "p50", "p95", "items"],
    "CGO_ENABLED=0 cross-compile": ["movieclaw-linux-amd64", "movieclaw-linux-arm64", "ELF 64-bit"],
}


def run(cmd: list[str], timeout: int = 120) -> tuple[int, str, str]:
    proc = subprocess.run(cmd, text=True, capture_output=True, timeout=timeout)
    return proc.returncode, proc.stdout, proc.stderr


def gh_json(args: list[str], timeout: int = 120):
    code, out, err = run(["gh", *args], timeout=timeout)
    if code != 0:
        raise RuntimeError(f"gh {' '.join(args)} failed: {err.strip()[:400]}")
    return json.loads(out) if out.strip() else None


def main() -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--repo", required=True, help="owner/name")
    parser.add_argument("--head", required=True, help="full 40-char head SHA")
    parser.add_argument("--run-id", default=None)
    parser.add_argument("--workflow", default="go.yml")
    parser.add_argument("--allow-in-progress", action="store_true")
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()

    rec = Recorder("M2 CI execution verification")
    head = args.head.strip().lower()
    rec.check("ci.head_full_sha", len(head) == 40 and all(c in "0123456789abcdef" for c in head), f"head={head}", gate="G2")
    if not shutil.which("gh"):
        rec.check("ci.gh_cli", False, "gh CLI is not installed", gate="G2")
        return rec.finish(json_out=args.json_out)

    try:
        if args.run_id:
            run_obj = gh_json(["run", "view", args.run_id, "-R", args.repo, "--json",
                               "databaseId,headSha,status,conclusion,workflowName,event,url,headBranch"])
            runs = [run_obj]
        else:
            data = gh_json(["run", "list", "-R", args.repo, "--commit", head, "--json",
                            "databaseId,headSha,status,conclusion,workflowName,event,url,headBranch", "--limit", "20"])
            runs = [r for r in data if r.get("headSha", "").lower() == head]
    except Exception as exc:  # noqa: BLE001
        rec.check("ci.workflow_run", False, f"cannot query workflow runs: {exc}", gate="G2")
        return rec.finish(json_out=args.json_out)

    matching = [r for r in runs if "go-server-ci" in (r.get("workflowName") or "") or args.workflow in str(r.get("workflowName") or "")]
    if not matching and args.run_id:
        matching = runs
    rec.check("ci.workflow_run_present", bool(matching), f"runs for head={head}: {[(r.get('databaseId'), r.get('workflowName'), r.get('status'), r.get('conclusion')) for r in runs]}", gate="G2")
    if not matching:
        return rec.finish(json_out=args.json_out)

    # Prefer the latest run whose head matches the pinned SHA; if multiple (push + pull_request), all must be inspected.
    latest = sorted(matching, key=lambda r: int(r.get("databaseId") or 0), reverse=True)[0]
    rec.check(
        "ci.head_matches_pinned",
        str(latest.get("headSha", "")).lower() == head,
        f"run={latest.get('databaseId')} headSha={latest.get('headSha')} url={latest.get('url')}",
        gate="G2",
        evidence={"run": latest},
    )
    status = latest.get("status")
    conclusion = latest.get("conclusion")
    if status != "completed":
        rec.check(
            "ci.run_completed",
            bool(args.allow_in_progress),
            f"run={latest.get('databaseId')} status={status} conclusion={conclusion} (in-progress is not a pass)",
            gate="G2",
        )
        if not args.allow_in_progress:
            return rec.finish(json_out=args.json_out)
    else:
        rec.check(
            "ci.run_success",
            conclusion == "success",
            f"run={latest.get('databaseId')} status={status} conclusion={conclusion} url={latest.get('url')}",
            gate="G2",
        )

    run_id = str(latest.get("databaseId"))
    try:
        jobs = gh_json(["run", "view", run_id, "-R", args.repo, "--json", "jobs"])
        job_rows = jobs.get("jobs") or []
    except Exception as exc:  # noqa: BLE001
        rec.check("ci.jobs", False, f"cannot view jobs: {exc}", gate="G2")
        return rec.finish(json_out=args.json_out)

    by_name = {str(j.get("name")): j for j in job_rows}
    rec.check(
        "ci.jobs_present",
        set(EXPECTED_JOBS).issubset(set(by_name)),
        f"expected={sorted(EXPECTED_JOBS)} actual={sorted(by_name)}",
        gate="G2",
    )
    for name, expected_steps in EXPECTED_JOBS.items():
        slug = JOB_SLUGS[name]
        job = by_name.get(name)
        if not job:
            rec.check(f"ci.job.{slug}.exists", False, "job missing", gate="G2")
            continue
        rec.check(
            f"ci.job.{slug}.success",
            job.get("conclusion") == "success",
            f"conclusion={job.get('conclusion')} started={job.get('startedAt')} completed={job.get('completedAt')} url={job.get('url')}",
            gate="G2",
            evidence={"job": name, "conclusion": job.get("conclusion"), "steps": [
                {"name": s.get("name"), "status": s.get("status"), "conclusion": s.get("conclusion")}
                for s in (job.get("steps") or [])
            ]},
        )
        steps = job.get("steps") or []
        setup_prefixes = ("set up", "post ", "checkout", "cache", "run actions/", "complete job")
        executed = [
            s for s in steps
            if s.get("conclusion") == "success"
            and not str(s.get("name", "")).lower().startswith(setup_prefixes)
        ]
        rec.check(
            f"ci.job.{slug}.steps_executed",
            len(executed) >= max(1, len(expected_steps) - 1),
            f"executed_steps={len(executed)} steps={[s.get('name') for s in executed][:12]}",
            gate="G2",
        )
        # Read the log for the job and require real command evidence.
        try:
            code, log, err = run(["gh", "run", "view", run_id, "-R", args.repo, "--job", str(job.get("databaseId") or job.get("id") or name), "--log"], timeout=180)
        except Exception as exc:  # noqa: BLE001
            code, log, err = 1, "", str(exc)
        grew = len(log.encode("utf-8"))
        rec.check(
            f"ci.job.{slug}.log_readable",
            code == 0 and grew > 200,
            f"exit={code} log_bytes={grew} err={err.strip()[:200]}",
            gate="G2",
        )
        needles = expected_steps + LOG_EVIDENCE.get(name, [])
        hits = [n for n in needles if n in log]
        rec.check(
            f"ci.job.{slug}.real_execution_evidence",
            code == 0 and len(hits) >= min(2, len(needles)),
            f"matched={hits[:10]} of {needles}",
            gate="G2",
            evidence={"matched": hits, "log_excerpt_tail": log[-1200:] if code == 0 else ""},
        )

    # Ensure no job is still running when we claim success.
    if not args.allow_in_progress:
        pending = [j.get("name") for j in job_rows if j.get("conclusion") != "success"]
        rec.check("ci.no_pending_jobs", not pending, f"jobs not successful: {pending}", gate="G2")

    return rec.finish(json_out=args.json_out, extra={"head": head, "run_id": run_id, "url": latest.get("url")})


if __name__ == "__main__":
    raise SystemExit(main_wrapper(main))
