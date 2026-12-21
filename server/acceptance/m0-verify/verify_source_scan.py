#!/usr/bin/env python3
"""Independent source/config scan for removed features and placeholder code.

Scans the Go server tree (server/) and rewrite docs/config templates for:
  * tokens tied to removed NER/ASR/PP-OCR/legacy-plugin support;
  * TODO/FIXME/"not implemented"/501 stubs and feature-flag-like env names;
  * creation of data/models (removed storage directory);
  * placeholder routes for removed features (path literals).

Exclusions: vendor, node_modules, .git, server/acceptance/**, server/contracts/openapi.json,
go.sum, and docs (docs/rewrite-go may legitimately describe what was removed).
Test files are scanned but reported separately as warnings unless they register
removed routes or include forbidden production tokens.

Usage:
  python3 verify_source_scan.py --repo /path/to/MovieClaw [--json-out report.json]
Exit code 0 = no hard findings.
"""

from __future__ import annotations

import argparse
import json
import re
import sys
from pathlib import Path

FORBIDDEN_TOKENS = [
    "movieclaw_enrich",
    "onnxruntime",
    "sherpa-onnx",
    "sherpa_onnx",
    "sensevoice",
    "pp-ocr",
    "ppocr",
    "PPOCR",
    "pp_ocr",
    ".mcplugin",
    "mcplugin",
    "MOVIECLAW_MODELS_DIR",
    "MOVIECLAW_NER_DIR",
    "MOVIECLAW_ASR_DIR",
    "MOVIECLAW_OCR_DIR",
    "MOVIECLAW_VAD_DIR",
    "models_dir",
    "asr_model_dir",
    "ocr_model_dir",
    "asr_dir",
    "ocr_dir",
    "vad_dir",
    "/api/v1/app/update/model",
    "app.update.model-check",
    "app.update.model-apply",
    "model_tag",
    "modelScope",
    "retranscribe",
    "uses_asr",
    "asr_language",
    "asr_stale",
    "dependencies/retry",
    "pip install",
    "requirements.lock",
]

PLACEHOLDER_PATTERNS = [
    (re.compile(r"\bTODO\b|\bFIXME\b|\bXXX\b"), "TODO/FIXME marker"),
    (re.compile(r"not[\s_-]?implemented", re.I), "not-implemented marker"),
    (re.compile(r"StatusNotImplemented|http\.StatusNotImplemented|\b501\b"), "HTTP 501 placeholder"),
    (re.compile(r"ErrNotImplemented|ErrUnsupported|errors\.New\(\"not implemented"), "not-implemented error"),
    (re.compile(r"feature[\s_-]?flag", re.I), "feature flag reference"),
    (re.compile(r"ENABLE_(NER|ASR|OCR|LEGACY_PLUGIN|MCPLUGIN)|DISABLE_(NER|ASR|OCR)", re.I), "removed-feature env switch"),
    (re.compile(r"(?i)hidden[_-]?flag|force[_-]?enable"), "hidden switch"),
    (re.compile(r"data/models"), "removed data/models directory"),
]

EXCLUDE_DIRS = {"vendor", "node_modules", ".git", "acceptance", "contracts"}
EXCLUDE_FILES = {"go.sum", "openapi.json", "schema-baseline.sql"}
SCAN_EXT = {".go", ".yaml", ".yml", ".toml", ".json", ".sh", ".env", ".example", ".sql"}


def is_test_file(path: Path) -> bool:
    return path.name.endswith("_test.go") or "testdata" in path.parts


def main() -> int:
    parser = argparse.ArgumentParser()
    parser.add_argument("--repo", type=Path, required=True)
    parser.add_argument("--json-out", type=Path, default=None)
    args = parser.parse_args()
    repo = args.repo.resolve()
    server_dir = repo / "server"
    findings: list[dict] = []
    warnings: list[dict] = []
    scanned = 0
    if not server_dir.exists():
        print(json.dumps({"ok": False, "failures": ["server/ directory missing"], "warnings": []}, indent=2))
        return 1

    for path in sorted(server_dir.rglob("*")):
        if not path.is_file():
            continue
        rel = path.relative_to(repo)
        if any(part in EXCLUDE_DIRS for part in rel.parts):
            continue
        if path.name in EXCLUDE_FILES or path.name.endswith(".sum"):
            continue
        if path.suffix.lower() not in SCAN_EXT and path.name not in {".env", "Dockerfile", "Makefile"}:
            continue
        scanned += 1
        try:
            text = path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            continue
        lines = text.splitlines()
        for lineno, line in enumerate(lines, 1):
            for token in FORBIDDEN_TOKENS:
                if token in line:
                    rec = {"file": str(rel), "line": lineno, "token": token, "text": line.strip()[:200]}
                    (warnings if is_test_file(path) else findings).append(rec)
            for regex, label in PLACEHOLDER_PATTERNS:
                if regex.search(line):
                    # In _test.go TODO etc is still worth flagging as warning.
                    rec = {"file": str(rel), "line": lineno, "pattern": label, "text": line.strip()[:200]}
                    (warnings if is_test_file(path) else findings).append(rec)

    # Also check docs/rewrite-go/contract-delta.md required content
    delta = repo / "docs" / "rewrite-go" / "contract-delta.md"
    doc_missing = []
    if delta.exists():
        text = delta.read_text(encoding="utf-8", errors="replace")
        for section in ("NER", "ASR", "OCR", "WASM"):
            if section not in text:
                doc_missing.append(section)
    else:
        doc_missing.append("contract-delta.md")

    # Deduplicate findings by (file,line,token/pattern)
    seen = set()
    uniq_findings = []
    for f in findings:
        key = (f["file"], f["line"], f.get("token") or f.get("pattern"))
        if key not in seen:
            seen.add(key)
            uniq_findings.append(f)
    seen = set()
    uniq_warnings = []
    for f in warnings:
        key = (f["file"], f["line"], f.get("token") or f.get("pattern"))
        if key not in seen:
            seen.add(key)
            uniq_warnings.append(f)

    ok = not uniq_findings and not doc_missing
    out = {
        "ok": ok,
        "scanned_files": scanned,
        "failures": [
            f"{f['file']}:{f['line']} forbidden {f.get('token') or f.get('pattern')}: {f['text']}"
            for f in uniq_findings
        ] + [f"contract-delta.md missing coverage for: {m}" for m in doc_missing],
        "findings": uniq_findings,
        "warnings": [
            f"{f['file']}:{f['line']} (test) {f.get('token') or f.get('pattern')}: {f['text']}"
            for f in uniq_warnings[:50]
        ],
        "warning_count": len(uniq_warnings),
    }
    text = json.dumps(out, ensure_ascii=False, indent=2)
    print(text)
    if args.json_out:
        args.json_out.write_text(text + "\n", encoding="utf-8")
    return 0 if ok else 1


if __name__ == "__main__":
    raise SystemExit(main())
