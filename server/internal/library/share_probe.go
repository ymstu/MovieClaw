package library

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// ProbeShareFile probes a share-backed library file through a resolved CDN
// direct URL and stores the media spec on the ledger row. Virtual library
// files have no local path, so probing happens lazily on first playback.
// Failures are recorded in strm_probe_state with exponential backoff so a bad
// link does not trigger ffprobe on every play attempt.
func (s *Service) ProbeShareFile(ctx context.Context, fileID int64, target, userAgent string, respectBackoff bool) (*StrmProbeResult, error) {
	row, err := s.loadStrmFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return &StrmProbeResult{Status: "missing"}, nil
	}
	if row.VideoCodec.Valid && row.VideoCodec.String != "" {
		return row.result("ready"), nil
	}
	state, err := s.loadStrmProbeState(ctx, fileID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if respectBackoff && state != nil && state.NextRetry.Valid {
		if t, err := settings.ParseDBTime(state.NextRetry.String); err == nil && t.After(now) {
			res := row.result("backoff")
			res.NextRetryAt = &t
			return res, nil
		}
	}
	target = strings.TrimSpace(target)
	if target == "" {
		return s.recordStrmFailure(ctx, fileID, row.FilePath, "share", "share", nil, "", "player.strm.linkUnreadable", nil, now)
	}
	probeCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	inputArgs := []string{
		"-protocol_whitelist", "http,https,httpproxy,tcp,tls,crypto",
		"-reconnect", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "5", "-rw_timeout", "15000000",
	}
	if ua := strings.TrimSpace(userAgent); ua != "" {
		inputArgs = append(inputArgs, "-user_agent", ua)
	}
	spec, ok := runFFProbe(probeCtx, target, inputArgs)
	if !ok || spec == nil || spec.VideoCodec == "" {
		return s.recordStrmFailure(ctx, fileID, row.FilePath, "share", "share", spec, "", "player.strm.linkUnreadable", nil, now)
	}
	container := strmContainerFor(row.FilePath, spec.FormatName)
	nowStr := settings.FormatDBTime(now)
	audioRaw, _ := json.Marshal(spec.AudioStreams)
	subRaw, _ := json.Marshal(spec.SubtitleStreams)
	chapterRaw, _ := json.Marshal(spec.Chapters)
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
UPDATE library_file SET container = ?, resolution = ?, video_codec = ?, hdr = ?, dv_profile = ?, dv_bl_compatible = ?,
  bit_depth = ?, duration_seconds = ?, bit_rate = ?, frame_rate = ?, color_space = ?,
  audio_streams = ?, subtitle_streams = ?, chapters = ?, probe_version = 2, updated_at = ?
WHERE id = ?`,
		nullableStrPtr(container), nullableStr(spec.Resolution), nullableStr(spec.VideoCodec), nullableStr(spec.HDR),
		nullableIntPtr(spec.DVProfile), nullableBoolPtr(spec.DVBLCompatible), nullableIntPtr(spec.BitDepth),
		nullableIntPtr(spec.DurationSeconds), nullableIntPtr(spec.BitRate), nullableFloatPtr(spec.FrameRate),
		nullableStr(spec.ColorSpace), string(audioRaw), string(subRaw), string(chapterRaw), nowStr, fileID)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO strm_probe_state (created_at, updated_at, file_id, target, failures, last_error, last_attempt_at, next_retry_at, last_error_ref)
VALUES (?,?,?,?,0,NULL,?,NULL,NULL)
ON CONFLICT(file_id) DO UPDATE SET updated_at=excluded.updated_at, target=excluded.target, failures=0,
  last_error=NULL, last_attempt_at=excluded.last_attempt_at, next_retry_at=NULL, last_error_ref=NULL`,
		nowStr, nowStr, fileID, "share", nowStr)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	updated, err := s.loadStrmFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	return updated.result("probed"), nil
}
