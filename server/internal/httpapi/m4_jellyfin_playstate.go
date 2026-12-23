package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// --- Jellyfin structured refs ---

type jfRef struct {
	kind    byte
	id      int64
	season  int
	episode int
}

func jfDecodeRef(raw string) (jfRef, bool) {
	kind, id, season, episode, ok := jfParseGUID(raw)
	if !ok || (kind != jfKindItem && kind != jfKindSeason && kind != jfKindEpisode) {
		return jfRef{}, false
	}
	return jfRef{kind: kind, id: id, season: season, episode: episode}, true
}

func jfMarkTargetArgs(r jfRef) (season, episode *int64) {
	switch r.kind {
	case jfKindEpisode:
		s, e := int64(r.season), int64(r.episode)
		return &s, &e
	case jfKindSeason:
		s := int64(r.season)
		return &s, nil
	default:
		return nil, nil
	}
}

func jfLeafUnitKey(r jfRef) playbackUnitKey {
	if r.kind == jfKindEpisode {
		return playbackUnitKey{ItemID: r.id, Season: int64(r.season), Episode: int64(r.episode)}
	}
	return playbackUnitKey{ItemID: r.id}
}

func (a *App) jfVisibleFiles(ctx context.Context, memberID int64, r jfRef) ([]fileRecord, error) {
	if r.kind != jfKindItem && r.kind != jfKindEpisode {
		return nil, nil
	}
	cat, err := a.newJfCatalog(ctx, memberID)
	if err != nil {
		return nil, err
	}
	return cat.filesForRef(r.id, r.kind, r.season, r.episode)
}

// --- tolerant JSON body helpers ---

func jfReadLowerBody(r *http.Request) map[string]any {
	body, err := readBody(r)
	if err != nil || len(body) == 0 {
		return map[string]any{}
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		return map[string]any{}
	}
	out := make(map[string]any, len(obj))
	for k, v := range obj {
		out[strings.ToLower(k)] = v
	}
	return out
}

func jfPositionTicksValue(raw any) (int64, bool) {
	if raw == nil {
		return 0, false
	}
	var ticks int64
	switch x := raw.(type) {
	case bool:
		return 0, false
	case json.Number:
		if n, err := x.Int64(); err == nil {
			ticks = n
		} else if f, err := x.Float64(); err == nil {
			ticks = int64(f)
		} else {
			return 0, false
		}
	case float64:
		ticks = int64(x)
	case int:
		ticks = int64(x)
	case int64:
		ticks = x
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		if err != nil {
			f, ferr := strconv.ParseFloat(strings.TrimSpace(x), 64)
			if ferr != nil {
				return 0, false
			}
			n = int64(f)
		}
		ticks = n
	default:
		return 0, false
	}
	if ticks < 0 {
		ticks = 0
	}
	return ticks / jfTicksPerMS, true
}

func jfPositionFromBody(body map[string]any, queryTicks string) (*int64, bool) {
	var raw any
	present := false
	if v, ok := body["positionticks"]; ok {
		raw = v
		present = true
	} else if queryTicks != "" {
		raw = queryTicks
		present = true
	}
	if !present || raw == nil {
		return nil, false
	}
	ms, ok := jfPositionTicksValue(raw)
	if !ok {
		return nil, true
	}
	return &ms, false
}

func jfPausedFlag(body map[string]any) *bool {
	raw, ok := body["ispaused"]
	if !ok || raw == nil {
		return nil
	}
	switch x := raw.(type) {
	case bool:
		v := x
		return &v
	case string:
		v := strings.EqualFold(strings.TrimSpace(x), "true")
		return &v
	}
	return nil
}

func jfBodyInt(raw any) (int64, bool) {
	if raw == nil || raw == true || raw == false {
		return 0, false
	}
	switch x := raw.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func jfAudioTrackForIndex(f *fileRecord, index int) string {
	externals := jfParseExternalSubs(f.ExternalSubsRaw)
	audio := parseAudioStreams(f.AudioStreamsRaw)
	base := len(externals) + 1
	if index >= base && index < base+len(audio) {
		return fmt.Sprintf("embedded:%d", index-base)
	}
	return ""
}

func jfSubtitleTrackForIndex(f *fileRecord, index int) string {
	externals := jfParseExternalSubs(f.ExternalSubsRaw)
	audio := parseAudioStreams(f.AudioStreamsRaw)
	subs := parseSubtitleStreams(f.SubtitleStreams)
	if index >= 0 && index < len(externals) {
		if externals[index].Filename != "" {
			return "external:" + externals[index].Filename
		}
		return ""
	}
	embeddedBase := len(externals) + 1 + len(audio)
	if index >= embeddedBase && index < embeddedBase+len(subs) {
		return fmt.Sprintf("embedded:%d", index-embeddedBase)
	}
	return ""
}

func jfTracksFromBody(files []fileRecord, body map[string]any) (audioTrack, subtitleTrack *string, fileID *int64) {
	if len(files) == 0 {
		return nil, nil, nil
	}
	selected := files
	if rawMS, ok := body["mediasourceid"]; ok && rawMS != nil {
		if ms := fmt.Sprint(rawMS); ms != "" && ms != "<nil>" {
			selected = jfSelectSource(files, ms, "")
		}
	}
	if len(selected) == 0 {
		selected = files
	}
	f := &selected[0]
	if idx, ok := jfBodyInt(body["audiostreamindex"]); ok {
		if track := jfAudioTrackForIndex(f, int(idx)); track != "" {
			audioTrack = &track
		}
	}
	if idx, ok := jfBodyInt(body["subtitlestreamindex"]); ok {
		if idx == -1 {
			off := "off"
			subtitleTrack = &off
		} else if track := jfSubtitleTrackForIndex(f, int(idx)); track != "" {
			subtitleTrack = &track
		}
	}
	id := f.ID
	return audioTrack, subtitleTrack, &id
}

func jfIdentityClient(ident *jfIdentity) playbackClientInfo {
	return playbackClientInfo{
		Name: ident.Client, DeviceName: ident.DeviceName, DeviceID: ident.DeviceID, Version: ident.Version,
	}
}

// --- playback state/log recording ---

func (a *App) jfRecordStart(ctx context.Context, ident *jfIdentity, r jfRef, files []fileRecord, audioTrack, subtitleTrack *string) {
	unit := jfLeafUnitKey(r)
	client := jfIdentityClient(ident)
	a.playActivity.reportStart(client.DeviceID, ident.MemberID, client, unit)
	if err := a.ensurePlaybackState(ctx, ident.MemberID, r.id, unit.Season, unit.Episode); err != nil {
		return
	}
	now := time.Now().UTC()
	nowStr := formatDBNow()
	_, err := a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET play_count = play_count + 1, last_played_at = ?, updated_at = ?,
continue_dismissed = 0, continue_dismissed_at = NULL
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		nowStr, nowStr, ident.MemberID, r.id, unit.Season, unit.Episode)
	if err != nil {
		return
	}
	a.jfApplyReportedTracks(ctx, ident.MemberID, r.id, unit, files, audioTrack, subtitleTrack)
	// playback_log: reuse an open row within 300s, otherwise close stale rows and start a new one.
	var positionMs int64
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		ident.MemberID, r.id, unit.Season, unit.Episode).Scan(&positionMs)
	var logID int64
	var lastSeen sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, last_seen_at FROM playback_log WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND ended_at IS NULL AND viewing_id IS NULL ORDER BY id DESC LIMIT 1`,
		ident.MemberID, client.DeviceID, r.id, unit.Season, unit.Episode).Scan(&logID, &lastSeen)
	reused := false
	if err == nil && lastSeen.Valid {
		if ts, e := settings.ParseDBTime(lastSeen.String); e == nil && now.Sub(ts).Seconds() < 300 {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET last_seen_at = ?, updated_at = ? WHERE id = ?`, nowStr, nowStr, logID)
			reused = true
		}
	}
	if !reused {
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET ended_at = last_seen_at, updated_at = ? WHERE member_id = ? AND device_id = ? AND ended_at IS NULL AND viewing_id IS NULL`, nowStr, ident.MemberID, client.DeviceID)
		var title, kind string
		_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(title, ''), COALESCE(kind, 'movie') FROM media_item WHERE id = ?`, r.id).Scan(&title, &kind)
		_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, season_number, episode_number, device_id, client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed, viewing_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, 0, 0, NULL)`,
			nowStr, nowStr, ident.MemberID, r.id, kind, title, unit.Season, unit.Episode, client.DeviceID, client.Name, client.DeviceName, nowStr, nowStr, positionMs, positionMs)
	}
}

func (a *App) jfReportHeartbeat(ctx context.Context, ident *jfIdentity, r jfRef, positionMs *int64, paused *bool) {
	_ = ctx
	a.playActivity.reportProgress(ident.DeviceID, ident.MemberID, jfIdentityClient(ident), jfLeafUnitKey(r), positionMs, paused)
}

func (a *App) jfEndSession(ident *jfIdentity) {
	if ident == nil || ident.DeviceID == "" {
		return
	}
	a.stopForDevice(ident.DeviceID, "播放器上报停播")
	a.playActivity.reportStop(ident.DeviceID)
}

func (a *App) jfRecordProgress(ctx context.Context, ident *jfIdentity, r jfRef, files []fileRecord, positionMs *int64, stopped bool, paused *bool, audioTrack, subtitleTrack *string, fileID *int64) {
	unit := jfLeafUnitKey(r)
	client := jfIdentityClient(ident)
	if stopped {
		a.jfEndSession(ident)
	} else {
		a.playActivity.reportProgress(ident.DeviceID, ident.MemberID, client, unit, positionMs, paused)
	}
	if err := a.ensurePlaybackState(ctx, ident.MemberID, r.id, unit.Season, unit.Episode); err != nil {
		return
	}
	var curPlayed, curPosition sql.NullInt64
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT played, position_ms FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		ident.MemberID, r.id, unit.Season, unit.Episode).Scan(&curPlayed, &curPosition)
	runtimeMs, err := a.playbackUnitRuntimeMs(ctx, r.id, unit.Season, unit.Episode, fileID)
	if err != nil {
		return
	}
	policy, _ := a.loadPlaybackPolicy(ctx)
	threshold := policy.PlayedThresholdPercent
	if threshold == 0 {
		threshold = 90
	}
	preserve := fileID != nil && runtimeMs == nil
	pos := positionMs
	if preserve && pos == nil && curPosition.Valid {
		v := curPosition.Int64
		pos = &v
	}
	outcome := resolvePlaybackProgress(pos, runtimeMs, curPlayed.Int64 != 0, threshold, preserve)
	newlyPlayed := outcome.Played && curPlayed.Int64 == 0
	now := time.Now().UTC()
	nowStr := formatDBNow()
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET position_ms = ?, played = ?, last_played_at = ?, updated_at = ?,
continue_dismissed = 0, continue_dismissed_at = NULL
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		outcome.PositionMs, outcome.Played, nowStr, nowStr, ident.MemberID, r.id, unit.Season, unit.Episode)
	if err != nil {
		return
	}
	a.jfApplyReportedTracks(ctx, ident.MemberID, r.id, unit, files, audioTrack, subtitleTrack)
	// playback_log update (same accounting rules as the web progress endpoint).
	var logID, endPos, watched, completed int64
	var lastSeen sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, last_seen_at, end_position_ms, watched_ms, completed FROM playback_log WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND ended_at IS NULL AND viewing_id IS NULL ORDER BY id DESC LIMIT 1`,
		ident.MemberID, client.DeviceID, r.id, unit.Season, unit.Episode).Scan(&logID, &lastSeen, &endPos, &watched, &completed)
	if errors.Is(err, sql.ErrNoRows) {
		var title, kind string
		_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(title, ''), COALESCE(kind, 'movie') FROM media_item WHERE id = ?`, r.id).Scan(&title, &kind)
		startPos := int64(0)
		if positionMs != nil {
			startPos = *positionMs
		}
		_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, season_number, episode_number, device_id, client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed, viewing_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, 0, ?, NULL)`,
			nowStr, nowStr, ident.MemberID, r.id, kind, title, unit.Season, unit.Episode, client.DeviceID, client.Name, client.DeviceName, nowStr, nowStr, startPos, startPos, boolInt(newlyPlayed))
		err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, end_position_ms, watched_ms, completed FROM playback_log WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`,
			ident.MemberID, client.DeviceID, r.id, unit.Season, unit.Episode).Scan(&logID, &endPos, &watched, &completed)
	}
	if err == nil {
		if positionMs != nil {
			delta := *positionMs - endPos
			if delta > 0 {
				elapsed := int64(0)
				if lastSeen.Valid {
					if ts, e := settings.ParseDBTime(lastSeen.String); e == nil {
						elapsed = now.Sub(ts).Milliseconds()
					}
				}
				if elapsed < 0 {
					elapsed = 0
				}
				allowed := elapsed + 2000
				if delta < allowed {
					watched += delta
				} else {
					watched += allowed
				}
			}
			endPos = *positionMs
		}
		if newlyPlayed {
			completed = 1
		}
		endedAt := any(nil)
		if stopped {
			endedAt = nowStr
		}
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET end_position_ms = ?, watched_ms = ?, completed = ?, last_seen_at = ?, updated_at = ?, ended_at = COALESCE(?, ended_at) WHERE id = ?`,
			endPos, watched, completed, nowStr, nowStr, endedAt, logID)
	}
}

// --- Sessions/Playing* handlers ---

func (a *App) jfPlayingStart(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	body := jfReadLowerBody(r)
	raw, _ := body["itemid"].(string)
	if ref, ok := jfDecodeRef(raw); ok {
		if files, err := a.jfVisibleFiles(r.Context(), ident.MemberID, ref); err == nil && len(files) > 0 {
			audio, subtitle, _ := jfTracksFromBody(files, body)
			a.jfRecordStart(r.Context(), ident, ref, files, audio, subtitle)
		}
	}
	jfEmpty(w, http.StatusNoContent)
}

func (a *App) jfPlayingProgress(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	a.touchForDevice(ident.DeviceID)
	body := jfReadLowerBody(r)
	raw, _ := body["itemid"].(string)
	if ref, ok := jfDecodeRef(raw); ok {
		position, bad := jfPositionFromBody(body, "")
		paused := jfPausedFlag(body)
		if bad || position == nil {
			a.jfReportHeartbeat(r.Context(), ident, ref, nil, paused)
		} else if files, err := a.jfVisibleFiles(r.Context(), ident.MemberID, ref); err == nil && len(files) > 0 {
			audio, subtitle, fileID := jfTracksFromBody(files, body)
			a.jfRecordProgress(r.Context(), ident, ref, files, position, false, paused, audio, subtitle, fileID)
		}
	}
	jfEmpty(w, http.StatusNoContent)
}

func (a *App) jfPlayingStopped(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	body := jfReadLowerBody(r)
	a.jfStopTranscodeSession(body, ident)
	if failed, ok := body["failed"]; ok {
		if b, isBool := failed.(bool); isBool && b {
			a.jfEndSession(ident)
			jfEmpty(w, http.StatusNoContent)
			return
		}
		if s, isStr := failed.(string); isStr && strings.EqualFold(s, "true") {
			a.jfEndSession(ident)
			jfEmpty(w, http.StatusNoContent)
			return
		}
	}
	raw, _ := body["itemid"].(string)
	ref, ok := jfDecodeRef(raw)
	if !ok {
		a.jfEndSession(ident)
		jfEmpty(w, http.StatusNoContent)
		return
	}
	files, err := a.jfVisibleFiles(r.Context(), ident.MemberID, ref)
	if err != nil || len(files) == 0 {
		a.jfEndSession(ident)
		jfEmpty(w, http.StatusNoContent)
		return
	}
	position, bad := jfPositionFromBody(body, "")
	if bad {
		a.jfEndSession(ident)
		jfEmpty(w, http.StatusNoContent)
		return
	}
	audio, subtitle, fileID := jfTracksFromBody(files, body)
	a.jfRecordProgress(r.Context(), ident, ref, files, position, true, nil, audio, subtitle, fileID)
	jfEmpty(w, http.StatusNoContent)
}

func (a *App) jfPlayingPing(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	if _, ok := r.URL.Query()["playSessionId"]; !ok {
		jfTextError(w, http.StatusBadRequest, "Error processing request.")
		return
	}
	a.touchForDevice(ident.DeviceID)
	jfEmpty(w, http.StatusNoContent)
}

func (a *App) jfStopTranscodeSession(body map[string]any, ident *jfIdentity) {
	if raw, ok := body["playsessionid"]; ok && raw != nil {
		psid := fmt.Sprint(raw)
		if psid != "" && psid != "<nil>" {
			if sid := a.takePlaySession(psid); sid != "" {
				a.stopSessionInternalByID(sid, "播放器上报停播（Playing/Stopped）")
				return
			}
			return
		}
	}
	a.stopForDevice(ident.DeviceID, "播放器上报停播（Playing/Stopped，按设备）")
}

// --- legacy PlayingItems handlers ---

func (a *App) jfPlayingItemStart(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	if ref, ok := jfDecodeRef(chi.URLParam(r, "item_id")); ok {
		if files, err := a.jfVisibleFiles(r.Context(), ident.MemberID, ref); err == nil && len(files) > 0 {
			a.jfRecordStart(r.Context(), ident, ref, files, nil, nil)
		}
	}
	jfEmpty(w, http.StatusNoContent)
}

func (a *App) jfPlayingItemProgress(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	if ref, ok := jfDecodeRef(chi.URLParam(r, "item_id")); ok {
		position, bad := jfPositionFromBody(map[string]any{}, r.URL.Query().Get("positionTicks"))
		if bad || position == nil {
			a.jfReportHeartbeat(r.Context(), ident, ref, nil, nil)
		} else if files, err := a.jfVisibleFiles(r.Context(), ident.MemberID, ref); err == nil && len(files) > 0 {
			a.jfRecordProgress(r.Context(), ident, ref, files, position, false, nil, nil, nil, nil)
		}
	}
	jfEmpty(w, http.StatusNoContent)
}

func (a *App) jfPlayingItemStop(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	ref, ok := jfDecodeRef(chi.URLParam(r, "item_id"))
	position, bad := jfPositionFromBody(map[string]any{}, r.URL.Query().Get("positionTicks"))
	if !ok || bad {
		a.jfEndSession(ident)
		jfEmpty(w, http.StatusNoContent)
		return
	}
	files, err := a.jfVisibleFiles(r.Context(), ident.MemberID, ref)
	if err != nil || len(files) == 0 {
		a.jfEndSession(ident)
		jfEmpty(w, http.StatusNoContent)
		return
	}
	a.jfRecordProgress(r.Context(), ident, ref, files, position, true, nil, nil, nil, nil)
	jfEmpty(w, http.StatusNoContent)
}

// --- played / favorite marks ---

func jfParseDatePlayed(raw string) *string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	normalized := raw
	if strings.HasSuffix(normalized, "Z") || strings.HasSuffix(normalized, "z") {
		normalized = normalized[:len(normalized)-1] + "+00:00"
	}
	layouts := []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04", "2006-01-02"}
	for _, layout := range layouts {
		ts, err := time.Parse(layout, normalized)
		if err != nil {
			continue
		}
		if strings.Contains(normalized, "+") || strings.HasSuffix(normalized, "-00:00") {
			ts = ts.UTC()
		}
		v := settings.FormatDBTime(ts)
		return &v
	}
	return nil
}

func (a *App) jfPlayedItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := jfIdentityFromContext(ctx)
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	raw := chi.URLParam(r, "item_id")
	ref, ok := jfDecodeRef(raw)
	if !ok {
		jfEmpty(w, 404)
		return
	}
	played := r.Method == http.MethodPost
	season, episode := jfMarkTargetArgs(ref)
	units, err := a.resolvePlayedUnits(ctx, ref.id, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if len(units) == 0 {
		jfEmpty(w, 404)
		return
	}
	datePlayed := jfParseDatePlayed(r.URL.Query().Get("datePlayed"))
	now := formatDBNow()
	for _, u := range units {
		if err := a.ensurePlaybackState(ctx, ident.MemberID, u.ItemID, u.Season, u.Episode); err != nil {
			jfEmpty(w, 500)
			return
		}
		if played {
			if datePlayed != nil {
				_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET played = 1, position_ms = 0,
play_count = play_count + 1, last_played_at = ?, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
					*datePlayed, now, ident.MemberID, u.ItemID, u.Season, u.Episode)
			} else {
				_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET played = 1, position_ms = 0,
play_count = CASE WHEN play_count < 1 THEN 1 ELSE play_count END,
last_played_at = COALESCE(last_played_at, ?), updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
					now, now, ident.MemberID, u.ItemID, u.Season, u.Episode)
			}
		} else {
			_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET played = 0, position_ms = 0, play_count = 0, last_played_at = NULL, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				now, ident.MemberID, u.ItemID, u.Season, u.Episode)
		}
		if err != nil {
			jfEmpty(w, 500)
			return
		}
	}
	a.jfWriteUserDataResponse(w, ctx, ident.MemberID, ref, raw)
}

func (a *App) jfFavoriteItem(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := jfIdentityFromContext(ctx)
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	raw := chi.URLParam(r, "item_id")
	ref, ok := jfDecodeRef(raw)
	if !ok {
		jfEmpty(w, 404)
		return
	}
	season, episode := jfMarkTargetArgs(ref)
	fav, err := a.favoriteUnit(ctx, ref.id, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if err := a.ensurePlaybackState(ctx, ident.MemberID, fav.ItemID, fav.Season, fav.Episode); err != nil {
		jfEmpty(w, 500)
		return
	}
	now := formatDBNow()
	favorite := r.Method == http.MethodPost
	if favorite {
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET is_favorite = 1,
favorited_at = CASE WHEN is_favorite = 0 THEN ? ELSE favorited_at END, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			now, now, ident.MemberID, fav.ItemID, fav.Season, fav.Episode)
	} else {
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET is_favorite = 0, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			now, ident.MemberID, fav.ItemID, fav.Season, fav.Episode)
	}
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	a.jfWriteUserDataResponse(w, ctx, ident.MemberID, ref, raw)
}

// jfLoadBundleFileless builds a bundle for an existing media item regardless of
// file availability or library visibility (mirrors Python include_fileless=True).
func (a *App) jfLoadBundleFileless(ctx context.Context, ownerID, itemID int64) (*jfBundle, error) {
	var kind, title, source, createdAt string
	var originalTitle, status sql.NullString
	var year sql.NullInt64
	var hasMeta sql.NullInt64
	var runtime sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT mi.kind, mi.title, COALESCE(mi.original_title, ''), COALESCE(mi.source, ''), mi.year,
       COALESCE(mi.status, ''), mi.created_at, mm.media_item_id IS NOT NULL, mm.runtime_minutes
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id = ?`, itemID).Scan(&kind, &title, &originalTitle, &source, &year, &status, &createdAt, &hasMeta, &runtime)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	li := &loadedItem{
		view: itemView{
			MediaItemID: itemID, Kind: kind, Title: title, Source: source,
			Year: nullInt(year), Seasons: []int{}, Resolutions: []string{},
			AddedAt: formatAPIRaw(createdAt), PosterBlur: nil,
		},
		itemCreatedAt: createdAt,
		hasMetadata:   hasMeta.Int64 != 0,
		originalTitle: originalTitle.String,
		status:        nullStr(status),
	}
	if li.hasMetadata {
		li.metadata = metaRecord{RuntimeMinutes: nullInt(runtime)}
	}
	// Load in-place files across all libraries.
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT library_id FROM library_file WHERE media_item_id = ? AND state = 'in_place' AND ignored_at IS NULL ORDER BY library_id`, itemID)
	if err != nil {
		return nil, err
	}
	var libIDs []int64
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		libIDs = append(libIDs, lid)
	}
	_ = rows.Close()
	var files []fileRecord
	for _, lid := range libIDs {
		fs, err := a.loadFileRecords(ctx, lid, itemID)
		if err != nil {
			return nil, err
		}
		for _, f := range fs {
			if f.State == "in_place" {
				files = append(files, f)
			}
		}
	}
	sortFileRecords(files)
	li.files = files
	return a.jfLoadBundle(ctx, ownerID, li), nil
}

func sortFileRecords(files []fileRecord) {
	for i := 1; i < len(files); i++ {
		for j := i; j > 0; j-- {
			if files[j].ID >= files[j-1].ID {
				break
			}
			files[j], files[j-1] = files[j-1], files[j]
		}
	}
}

func (a *App) jfWriteUserDataResponse(w http.ResponseWriter, ctx context.Context, memberID int64, ref jfRef, rawGUID string) {
	guid, ok := jfNormalizeGUID(rawGUID)
	if !ok {
		guid = strings.ToLower(strings.ReplaceAll(rawGUID, "-", ""))
	}
	b, err := a.jfLoadBundleFileless(ctx, memberID, ref.id)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	if b == nil {
		writeJSON(w, http.StatusOK, map[string]any{
			"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
			"Key": guid, "ItemId": guid,
		})
		return
	}
	switch ref.kind {
	case jfKindEpisode:
		writeJSON(w, http.StatusOK, jfLeafUserData(b, ref.season, ref.episode, guid))
	case jfKindSeason:
		season := ref.season
		writeJSON(w, http.StatusOK, jfFolderUserData(b, guid, &season))
	default:
		if jfIsLeafKind(b.li.view.Kind) {
			writeJSON(w, http.StatusOK, jfLeafUserData(b, 0, 0, guid))
		} else {
			writeJSON(w, http.StatusOK, jfFolderUserData(b, guid, nil))
		}
	}
}

var _ = io.EOF
