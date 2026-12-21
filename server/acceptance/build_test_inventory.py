#!/usr/bin/env python3
"""Build ``test_inventory.json`` from the v0.54.0 Python test tree.

Every file under ``tests/`` whose name starts with ``test_`` or ends with
``_test.py`` is classified into one of four outcomes for the pure-Go rewrite:

* ``e2e-blackbox``      - kept as black-box browser/container/API E2E against the Go server
* ``go-table-driven``   - ported to Go table-driven unit/API tests
* ``differential-oracle`` - behavior is diffed against the Python reference implementation
* ``retire``            - removed NER/ASR/PP-OCR/Python-plugin behavior, no Go port

Counts are static: ``tests`` is the number of ``def test_*`` functions in the
file (pytest parametrization expands the runtime count further).
"""

from __future__ import annotations

import argparse
import json
import re
from collections import Counter
from pathlib import Path

TEST_DEF_RE = re.compile(r"^\s*(?:async\s+)?def\s+(test_\w+)", re.M)

# Files retired because the feature is removed by the pure-Go rewrite.
RETIRE: dict[str, str] = {
    "tests/enrich/test_lang_decl.py": "NER: language declaration spans come from the NER model; removed with NER inference.",
    "tests/api/test_subtitle_asr.py": "ASR: local audio transcription pipeline (sherpa-onnx/SenseVoice) is removed; subtitle translation stays.",
    "tests/api/test_subtitle_asr_e2e.py": "ASR: E2E audio transcription/preview/submit flow is removed with ASR.",
    "tests/playback/test_ocr.py": "PP-OCR: screen-text OCR worker/credits detection is removed; PGS Tesseract OCR stays in subtitle tests.",
    "tests/playback/test_credits.py": "PP-OCR: visual credits/OCR outro refinement is removed; audio-based skip segments stay (AMB-004).",
    "tests/unit/test_plugin_deps_lock.py": "Plugins: Python wheel dependency lock/constraints validation is removed with pip dependencies.",
    "tests/api/test_agent_plugin_dev_skill.py": "Plugins: Python .mcplugin developer skill workflow is replaced by WASM plugin docs/tests.",
    "tests/api/test_plugin_process_runtime.py": "Plugins: process-isolated Python plugin runtime is removed; replace with WASM host tests.",
    "tests/api/test_plugin_package_exec.py": "Plugins: exec/Python plugin package runtime is removed; replace with WASM package tests.",
    "tests/api/test_plugin_packages.py": "Plugins: .mcplugin package install/rollback/runtime is removed; WASM package flow must be designed in contract-delta (AMB-002).",
    "tests/api/test_plugin_dependencies.py": "Plugins: pip dependency resolution/offline wheels are removed with Python packages.",
    "tests/api/test_plugin_isolation.py": "Plugins: Python process jail/staging isolation is replaced by WASM sandboxing.",
    "tests/api/test_plugin_agent.py": "Plugins: old Python plugin-to-agent protocol bridge is replaced by WASM host capability calls.",
    "tests/api/test_plugin_exec.py": "Plugins: exec/Go A2A process plugin runtime is outside plan 2's WASM plugin model.",
    "tests/api/test_local_plugins.py": "Plugins: trusted local Python plugins from data/plugins/plugins.yaml are removed.",
    "tests/api/test_bundled_plugins.py": "Plugins: bundled Python package validation/install is replaced by Go built-ins for the 7 bundled plugins.",
    "tests/api/test_example_plugins.py": "Plugins: Python example plugin runtime is removed; rewrite examples as WASM fixtures if needed.",
    "tests/api/test_example_plugins_2b.py": "Plugins: Python example plugin runtime is removed; rewrite examples as WASM fixtures if needed.",
    "tests/api/test_example_site_pack.py": "Plugins: Python site-pack example plugin is removed; rewrite site packs as WASM/host data tests.",
    "tests/api/test_downloader_adapter_plugins.py": "Plugins: Python downloader adapter plugin runtime is removed; built-in two adapters become Go, third-party uses WASM.",
    "tests/api/test_channel_plugin_ntfy.py": "Plugins: Python channel plugin runtime is removed; built-in ntfy channel becomes Go.",
    "tests/api/test_channel_plugin_wecom.py": "Plugins: Python channel plugin runtime is removed; built-in wecom channel becomes Go.",
    "tests/api/test_plugin_web.py": "Plugins: Python local/web plugin upload and confirmation flow is replaced by WASM package model (AMB-002).",
}

# Prefix-wide retirements (old Python kernel/SDK protocol tests).
RETIRE_PREFIXES = {
    "tests/kernel/": "Plugins: Python kernel/SDK protocol and runner tests are removed; replace with WASM/Wazero host tests.",
}

# Explicit notes for mixed files that must be split before porting.
SPLIT_NOTES: dict[str, str] = {
    "tests/api/test_app_update.py": "Split: keep app update/rollback; drop NER model update route/fields assertions (AMB-001).",
    "tests/e2e/test_app_update_snapshot_process.py": "Split: keep app update UI/rollback flow; drop NER model update UI expectations if any.",
    "tests/enrich/test_enrich.py": "Golden corpus: keep deterministic rule-derived attrs; retire NER-derived title/year/episode expectations (AMB-005).",
    "tests/enrich/test_backfill.py": "Keep backfill lifecycle; restrict attrs assertions to retained rule fields (AMB-005).",
    "tests/playback/test_skip_segments.py": "Split: keep audio-only skip-segment behavior; drop PP-OCR visual/credits observations (AMB-004).",
    "tests/api/test_skip_segments_api.py": "Split: keep audio skip-segment API; drop frame/OCR cache and visual credit fields (AMB-004).",
    "tests/api/test_subtitle_gen.py": "Keep subtitle translation/external candidate flows; remove ASR candidate/retranscribe fields (AMB-003).",
    "tests/api/test_subtitle_preview.py": "Keep preview/translation; no ASR provenance/retranscribe placeholder.",
    "tests/api/test_storage.py": "Keep storage registry except data/models; models directory key is removed (pending unverified live check).",
    "tests/api/test_openapi_contract.py": "Port as contract_guard equivalent against frozen Go OpenAPI; drop NER/ASR/plugin candidate operations after contract-delta.",
    "tests/api/test_auth.py": "Port public/member allowlists as auth_matrix.json + Go route auth tests.",
    "tests/api/test_member_auth.py": "Port member allowlist/restricted matrix assertions as Go middleware tests.",
    "tests/api/test_media_server_plugin.py": "Built-in Jellyfin plugin becomes Go; keep external behavior, drop Python plugin packaging assertions.",
    "tests/api/test_plugin_routes.py": "Keep host route mount/auth contract; rewrite plugin fixture as WASM.",
    "tests/api/test_plugin_files.py": "Keep virtual file capability contract; rewrite plugin fixture as WASM.",
    "tests/api/test_plugin_new_ops.py": "Keep host operations contract; rewrite plugin fixture as WASM.",
    "tests/api/test_plugin_diagnostics.py": "Keep diagnostics contract minus Python process-specific fields (AMB-002).",
    "tests/api/test_plugin_safe_mode.py": "Keep safe-mode behavior if WASM host retains it; update descriptions (AMB-002).",
    "tests/api/test_plugin_market.py": "Reconcile market schema/package format with WASM plan 2 (AMB-002).",
    "tests/i18n/test_python_scan.py": "Adapt source scanner to Go server or scope to unchanged Web/client sources.",
    "tests/docker/test_entrypoint_supervision.py": "Keep container supervision; remove Python sidecar entrypoint expectations if present.",
    "tests/docker/test_entrypoint_resolve.py": "Keep container path/env contract; remove Python-specific resolution checks.",
    "tests/docker/test_entrypoint_port_e2e.py": "Container E2E: keep port/health contract; remove Python process assumptions.",
    "tests/jellyfin/test_protocol_units.py": "Jellyfin protocol parity; keep as Go table tests plus differential oracle for wire shapes.",
    "tests/jellyfin/test_sdk_contract.py": "Jellyfin SDK contract parity; keep as Go contract tests.",
    "tests/api/test_credential_encryption.py": "Secrets compatibility oracle: Argon2id/Fernet fixtures and legacy decrypt must match Python.",
    "tests/api/test_db_pragmas.py": "SQLite pragma/WAL compatibility oracle against Python baseline.",
    "tests/api/test_schema_foreign_keys.py": "Schema/FK compatibility oracle against frozen schema baseline.",
    "tests/api/test_migration_atomicity.py": "Upgrade/rollback test: keep migration atomicity against baseline DB.",
    "tests/api/test_migrations_unknown_revision.py": "Upgrade safety test: keep unknown Alembic revision handling.",
    "tests/api/test_migrations_sys_path.py": "Port migration loader path assumptions to Go embedding if retained.",
    "tests/api/test_library_file_json_tristate.py": "Data compatibility oracle for persisted JSON null/absent/empty tri-state.",
    "tests/api/test_datetime_contract.py": "Serialization compatibility oracle for UTC/ISO datetime shape.",
    "tests/api/test_logging_redaction.py": "Secrets safety oracle: keep redaction tests against Go logging.",
    "tests/api/test_security_headers.py": "Keep HTTP security header contract as Go table tests.",
    "tests/api/test_device_auth.py": "Keep device token auth semantics; Jellyfin legacy device auth covered by jellyfin_matrix.",
    "tests/api/test_login_device_migration.py": "Upgrade compatibility: keep login device migration from legacy data.",
    "tests/api/test_member_permissions_v2.py": "Keep member permission matrix; authorize against auth_matrix.",
    "tests/api/test_member_ownership.py": "Keep ownership isolation rules as Go API tests.",
    "tests/api/test_member_content_limit.py": "Keep member content limit rules as Go API tests.",
    "tests/api/test_playback_decide.py": "Playback decision differential oracle; compare decision JSON against Python reference.",
    "tests/playback/test_decide.py": "Playback decision differential oracle; compare decision JSON against Python reference.",
    "tests/playback/test_track_selection.py": "Track selection differential oracle.",
    "tests/playback/test_track_policy.py": "Track policy differential oracle.",
    "tests/playback/test_ffmpeg_args.py": "FFmpeg argument differential oracle (deterministic argv/JSON manifest).",
    "tests/playback/test_container_index.py": "Container/index decision differential oracle.",
    "tests/playback/test_subtitle_cues.py": "Subtitle cue parsing/windowing differential oracle.",
    "tests/playback/test_subtitle_window.py": "Subtitle window/segment differential oracle.",
    "tests/playback/test_subtitle_metadata.py": "Subtitle metadata classification differential oracle.",
    "tests/playback/test_subtitle_service.py": "Subtitle service selection differential oracle.",
    "tests/playback/test_adaptive.py": "Adaptive bitrate/decision differential oracle.",
    "tests/playback/test_embedded_subs.py": "Embedded subtitle detection differential oracle.",
    "tests/playback/test_mp4_keyframe_times.py": "MP4 keyframe timing differential oracle.",
    "tests/playback/test_mp4_sample_entry.py": "MP4 sample entry parsing differential oracle.",
    "tests/playback/test_stream_signing.py": "Stream URL/token signing compatibility oracle.",
    "tests/playback/test_playlist_tokens.py": "Playlist token compatibility oracle.",
    "tests/playback/test_session_manager.py": "Session lifecycle state differential oracle.",
    "tests/playback/test_hls_vod.py": "HLS VOD packaging decision differential oracle.",
    "tests/playback/test_limits.py": "Playback limit/quota decision differential oracle.",
    "tests/playback/test_video_cues.py": "Video cue/intro detection differential oracle.",
    "tests/matcher/test_decision.py": "Matching decision differential oracle.",
    "tests/matcher/test_identity.py": "Identity matching differential oracle.",
    "tests/matcher/test_rules.py": "Rule evaluation differential oracle.",
    "tests/matcher/test_formats.py": "Release format parsing differential oracle.",
    "tests/matcher/test_season_identity.py": "Season identity differential oracle.",
    "tests/matcher/test_smart.py": "Smart selection scoring differential oracle.",
    "tests/matcher/test_smart_memory.py": "Smart memory state differential oracle.",
    "tests/matcher/test_smart_waiting.py": "Smart waiting queue differential oracle.",
    "tests/matcher/test_smart_waiting_corpus.py": "Smart waiting golden corpus differential oracle.",
    "tests/matcher/test_upgrade.py": "Subtitle/version upgrade matching differential oracle.",
    "tests/matcher/test_subtitle_upgrade.py": "Subtitle upgrade matching differential oracle.",
}

DIFFERENTIAL_PREFIXES = (
    "tests/matcher/",
    "tests/tracker/",
    "tests/jellyfin/",
    "tests/media/",
)

DIFFERENTIAL_FILES = {
    "tests/api/test_credential_encryption.py",
    "tests/api/test_db_pragmas.py",
    "tests/api/test_schema_foreign_keys.py",
    "tests/api/test_migration_atomicity.py",
    "tests/api/test_migrations_unknown_revision.py",
    "tests/api/test_content_translations_migration.py",
    "tests/api/test_cloud_replica_ownership_migration.py",
    "tests/api/test_disc_media_source_migration.py",
    "tests/api/test_drop_strm_upload_replicas_migration.py",
    "tests/api/test_identification_message_migration.py",
    "tests/api/test_ingest_entry_media_item_fk_migration.py",
    "tests/api/test_library_chapters_default_off_migration.py",
    "tests/api/test_library_file_replica_follow_delete_migration.py",
    "tests/api/test_library_stats_repair_migration.py",
    "tests/api/test_login_device_migration.py",
    "tests/api/test_rule_set_name_migration.py",
    "tests/api/test_search_label_migration.py",
    "tests/api/test_season_mapping_migration.py",
    "tests/api/test_smart_memory_migration.py",
    "tests/api/test_smart_migration.py",
    "tests/api/test_smart_selection_message_migration.py",
    "tests/api/test_subscription_scope_migration.py",
    "tests/api/test_track_memory_cleanup_migration.py",
    "tests/api/test_user_rating_revert_compat.py",
    "tests/api/test_strm_compat.py",
    "tests/api/test_library_file_json_tristate.py",
    "tests/api/test_datetime_contract.py",
    "tests/api/test_playback_decide.py",
    "tests/api/test_playback_up_next.py",
    "tests/api/test_playback_continue_dismiss.py",
    "tests/api/test_playback_continue_dismiss_concurrency.py",
    "tests/api/test_playback_watch.py",
    "tests/api/test_playback_watch_restore.py",
    "tests/api/test_playback_watch_source.py",
    "tests/api/test_playback_default_tracks.py",
    "tests/api/test_playback_chapters.py",
    "tests/api/test_playback_track_memory.py",
    "tests/api/test_playback_stream.py",
    "tests/api/test_playback_metrics.py",
    "tests/api/test_playback_qoe.py",
    "tests/api/test_playback_sync.py",
    "tests/api/test_playback_completion.py",
    "tests/api/test_playback_marks.py",
    "tests/api/test_playback_activity.py",
    "tests/api/test_playback_favorites.py",
    "tests/api/test_subtitle_gen.py",
    "tests/api/test_subtitle_preview.py",
    "tests/api/test_subtitle_pgs.py",
    "tests/api/test_subtitle_process.py",
    "tests/api/test_empty_subtitle_probe.py",
    "tests/playback/test_decide.py",
    "tests/playback/test_track_selection.py",
    "tests/playback/test_track_policy.py",
    "tests/playback/test_ffmpeg_args.py",
    "tests/playback/test_container_index.py",
    "tests/playback/test_subtitle_cues.py",
    "tests/playback/test_subtitle_window.py",
    "tests/playback/test_subtitle_metadata.py",
    "tests/playback/test_subtitle_service.py",
    "tests/playback/test_adaptive.py",
    "tests/playback/test_embedded_subs.py",
    "tests/playback/test_mp4_keyframe_times.py",
    "tests/playback/test_mp4_sample_entry.py",
    "tests/playback/test_stream_signing.py",
    "tests/playback/test_playlist_tokens.py",
    "tests/playback/test_session_manager.py",
    "tests/playback/test_hls_vod.py",
    "tests/playback/test_limits.py",
    "tests/playback/test_video_cues.py",
    "tests/playback/test_skip_segments.py",
    "tests/api/test_skip_segments_api.py",
}


def classify(rel: str) -> tuple[str, str]:
    for prefix, reason in RETIRE_PREFIXES.items():
        if rel.startswith(prefix):
            return "retire", reason
    if rel in RETIRE:
        return "retire", RETIRE[rel]

    if rel in DIFFERENTIAL_FILES:
        return "differential-oracle", SPLIT_NOTES.get(
            rel, "Behavior must match Python reference; cover with differential_oracle requests/rules."
        )
    for prefix in DIFFERENTIAL_PREFIXES:
        if rel.startswith(prefix):
            return "differential-oracle", SPLIT_NOTES.get(
                rel, "Golden fixture / wire-contract parity oracle against Python reference."
            )

    # Black-box E2E tests are kept against the Go server.
    if rel.startswith("tests/e2e/"):
        return "e2e-blackbox", SPLIT_NOTES.get(
            rel, "Playwright/browser or client-facing E2E; keep running against Go backend unchanged Web/clients."
        )
    if (
        rel.startswith("tests/api/")
        and rel.endswith("_e2e.py")
    ) or (
        rel.startswith("tests/playback/")
        and rel.endswith("_e2e.py")
    ) or rel == "tests/playback/test_windows_transcoder_browser.py" or rel == "tests/docker/test_entrypoint_port_e2e.py":
        return "e2e-blackbox", SPLIT_NOTES.get(
            rel, "Black-box end-to-end flow with real backend/processes; keep against Go."
        )

    note = SPLIT_NOTES.get(
        rel,
        "Port to Go table-driven tests preserving behavior; no Python dependency.",
    )
    return "go-table-driven", note


def build(root: Path) -> dict:
    tests_dir = root / "tests"
    files = sorted(
        p for p in tests_dir.rglob("*.py")
        if p.is_file() and (p.name.startswith("test_") or p.name.endswith("_test.py"))
    )
    entries = []
    for path in files:
        rel = path.relative_to(root).as_posix()
        text = path.read_text(encoding="utf-8", errors="replace")
        classification, note = classify(rel)
        entries.append(
            {
                "path": rel,
                "domain": path.relative_to(tests_dir).parts[0],
                "classification": classification,
                "lines": len(text.splitlines()),
                "tests": len(TEST_DEF_RE.findall(text)),
                "notes": note,
            }
        )

    totals = Counter()
    by_domain: dict[str, dict] = {}
    for entry in entries:
        totals[entry["classification"]] += 1
        domain = entry["domain"]
        bucket = by_domain.setdefault(
            domain,
            {"files": 0, "lines": 0, "tests": 0, "classifications": Counter()},
        )
        bucket["files"] += 1
        bucket["lines"] += entry["lines"]
        bucket["tests"] += entry["tests"]
        bucket["classifications"][entry["classification"]] += 1
    for bucket in by_domain.values():
        bucket["classifications"] = dict(sorted(bucket["classifications"].items()))

    return {
        "schema_version": 1,
        "baseline": "v0.54.0 main@eef01afc8",
        "source_root": "tests",
        "totals": {
            "files": len(entries),
            "lines": sum(e["lines"] for e in entries),
            "test_functions": sum(e["tests"] for e in entries),
            "by_classification": dict(sorted(totals.items())),
        },
        "by_domain": dict(sorted(by_domain.items())),
        "classification_definitions": {
            "e2e-blackbox": "Keep as black-box E2E (Playwright/browser/container/API) against the Go backend; Web/clients unchanged.",
            "go-table-driven": "Port to Go table-driven unit/API/contract tests; Python implementation not retained.",
            "differential-oracle": "Run same deterministic inputs against Python reference and Go, diff normalized outputs.",
            "retire": "Removed NER/ASR/PP-OCR/Python-plugin runtime behavior; no Go port, replaced only where plan 2 requires WASM/built-in tests.",
        },
        "files": entries,
    }


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--root", type=Path, default=Path(__file__).resolve().parents[2])
    parser.add_argument(
        "--out", type=Path, default=Path(__file__).resolve().parent / "test_inventory.json"
    )
    parser.add_argument("--check", action="store_true", help="verify existing JSON matches generated output")
    args = parser.parse_args(argv)

    payload = build(args.root)
    text = json.dumps(payload, ensure_ascii=False, indent=2, sort_keys=False) + "\n"
    if args.check:
        current = args.out.read_text(encoding="utf-8")
        if current != text:
            print(f"{args.out} is out of date; rerun build_test_inventory.py")
            return 1
        print(
            f"test_inventory.json OK: files={payload['totals']['files']} "
            f"tests={payload['totals']['test_functions']} "
            f"classes={payload['totals']['by_classification']}"
        )
        return 0
    args.out.write_text(text, encoding="utf-8")
    print(
        f"wrote {args.out}: files={payload['totals']['files']} "
        f"lines={payload['totals']['lines']} tests={payload['totals']['test_functions']} "
        f"classes={payload['totals']['by_classification']}"
    )
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
