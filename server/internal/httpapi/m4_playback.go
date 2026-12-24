package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const playbackPolicyNamespace = "playback.policy"

func (a *App) registerM4PlaybackRoutes(r chi.Router) {
	r.Get("/api/v1/playback/policy", a.handlePlaybackPolicyGet)
	r.Put("/api/v1/playback/policy", a.handlePlaybackPolicySet)
	r.Put("/api/v1/playback/auto-skip", a.handleAutoSkipSet)
	r.Put("/api/v1/playback/auto-skip/intro/{media_item_id}", a.handleAutoSkipIntroSet)
	r.Get("/api/v1/playback/marks", a.handlePlaybackMarksGet)
	r.Post("/api/v1/playback/marks", a.handlePlaybackMarksSet)
	r.Post("/api/v1/playback/progress", a.handlePlaybackProgress)
	r.Get("/api/v1/playback/history", a.handlePlaybackHistoryList)
	r.Delete("/api/v1/playback/history", a.handlePlaybackHistoryClear)
	r.Post("/api/v1/playback/viewings", a.handlePlaybackViewings)
	r.Post("/api/v1/playback/metrics", a.handlePlaybackMetricReport)
	r.Post("/api/v1/playback/client-log", a.handlePlaybackClientLog)
	r.Delete("/api/v1/playback/devices/{device_id}", a.handlePlaybackDeviceRevoke)
	r.Get("/api/v1/playback/stats", a.handlePlaybackStats)
	a.registerM4PlaybackExtraRoutes(r)
	a.registerM4PlaybackSyncRoutes(r)
	a.registerM4PlaybackExtrasRoutes(r)
	a.registerM4TranscodeWorkerRoutes(r)
}

// --- policy ---

type playbackPolicySetting struct {
	SoftwareTranscodeEnabled bool    `json:"software_transcode_enabled"`
	PlayedThresholdPercent   float64 `json:"played_threshold_percent"`
	PlayedUseOutro           bool    `json:"played_use_outro"`
	TrickplayEnabled         bool    `json:"trickplay_enabled"`
	TranscodeCacheEnabled    bool    `json:"transcode_cache_enabled"`
	ReelClipsEnabled         bool    `json:"reel_clips_enabled"`
	CloudStreamMode          string  `json:"cloud_stream_mode"`
}

func defaultPlaybackPolicy() playbackPolicySetting {
	return playbackPolicySetting{
		SoftwareTranscodeEnabled: false,
		PlayedThresholdPercent:   90,
		PlayedUseOutro:           false,
		TrickplayEnabled:         true,
		TranscodeCacheEnabled:    true,
		ReelClipsEnabled:         false,
		CloudStreamMode:          "auto",
	}
}

func (a *App) loadPlaybackPolicy(ctx context.Context) (playbackPolicySetting, error) {
	p := defaultPlaybackPolicy()
	raw, ok, err := a.Store.GetRaw(ctx, playbackPolicyNamespace)
	if err != nil || !ok {
		return p, err
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return p, fmt.Errorf("decode playback policy: %w", err)
	}
	if p.CloudStreamMode == "" {
		p.CloudStreamMode = "auto"
	}
	return p, nil
}

type playbackPolicyView struct {
	SoftwareTranscodeEnabled bool     `json:"software_transcode_enabled"`
	PlayedThresholdPercent   float64  `json:"played_threshold_percent"`
	PlayedUseOutro           bool     `json:"played_use_outro"`
	TrickplayEnabled         bool     `json:"trickplay_enabled"`
	TranscodeCacheEnabled    bool     `json:"transcode_cache_enabled"`
	ReelClipsEnabled         bool     `json:"reel_clips_enabled"`
	ReelClipsProgress        any      `json:"reel_clips_progress"`
	CloudStreamMode          string   `json:"cloud_stream_mode"`
	HardwareAvailable        bool     `json:"hardware_available"`
	HwBackends               []string `json:"hw_backends"`
}

func (a *App) playbackPolicyView(ctx context.Context) (playbackPolicyView, error) {
	p, err := a.loadPlaybackPolicy(ctx)
	if err != nil {
		return playbackPolicyView{}, err
	}
	statuses := a.probePlaybackHardware(false)
	names := hwAvailableNames(statuses)
	var progress any
	if p.ReelClipsEnabled {
		prog, err := a.reelClipLibraryProgress(ctx)
		if err != nil {
			return playbackPolicyView{}, err
		}
		progress = prog
	}
	return playbackPolicyView{
		SoftwareTranscodeEnabled: p.SoftwareTranscodeEnabled,
		PlayedThresholdPercent:   p.PlayedThresholdPercent,
		PlayedUseOutro:           p.PlayedUseOutro,
		TrickplayEnabled:         p.TrickplayEnabled,
		TranscodeCacheEnabled:    p.TranscodeCacheEnabled,
		ReelClipsEnabled:         p.ReelClipsEnabled,
		ReelClipsProgress:        progress,
		CloudStreamMode:          p.CloudStreamMode,
		HardwareAvailable:        len(names) > 0,
		HwBackends:               names,
	}, nil
}

func (a *App) handlePlaybackPolicyGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	view, err := a.playbackPolicyView(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handlePlaybackPolicySet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	cur, err := a.loadPlaybackPolicy(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	before := cur
	var details []map[string]any
	boolField := func(key string, target *bool) {
		v, present := obj[key]
		if !present || v == nil {
			return
		}
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", key}, "Input should be a valid boolean", v))
			return
		}
		*target = b
	}
	boolField("software_transcode_enabled", &cur.SoftwareTranscodeEnabled)
	boolField("played_use_outro", &cur.PlayedUseOutro)
	boolField("trickplay_enabled", &cur.TrickplayEnabled)
	boolField("transcode_cache_enabled", &cur.TranscodeCacheEnabled)
	boolField("reel_clips_enabled", &cur.ReelClipsEnabled)
	if v, present := obj["played_threshold_percent"]; present && v != nil {
		f, ok := jsonArgFloat(v)
		if !ok {
			details = append(details, detail("float_parsing", []string{"body", "played_threshold_percent"}, "Input should be a valid number", v))
		} else if f < 80 || f > 100 {
			details = append(details, detail("greater_than_equal", []string{"body", "played_threshold_percent"}, "Input should be greater than or equal to 80", v))
		} else {
			cur.PlayedThresholdPercent = f
		}
	}
	if v, present := obj["cloud_stream_mode"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("literal_error", []string{"body", "cloud_stream_mode"}, "Input should be 'auto', 'relay' or 'direct'", v))
		} else if s != "auto" && s != "relay" && s != "direct" {
			details = append(details, detail("literal_error", []string{"body", "cloud_stream_mode"}, "Input should be 'auto', 'relay' or 'direct'", v))
		} else {
			cur.CloudStreamMode = s
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	raw, err := pyjson.Spaced(cur)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.Store.SetRaw(ctx, playbackPolicyNamespace, string(raw)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if cur.ReelClipsEnabled != before.ReelClipsEnabled {
		if cur.ReelClipsEnabled {
			if err := a.reelClipStart(ctx); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		} else {
			a.reelClipStop(ctx)
		}
	}
	view, err := a.playbackPolicyView(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func jsonArgFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	}
	return 0, false
}

// --- auto skip ---

func (a *App) loadPlaybackPreference(ctx context.Context, memberID int64) (enabled bool, introIDs []int64, err error) {
	enabled = true
	var idRaw sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT auto_skip, auto_skip_intro_item_ids FROM playback_preference WHERE member_id = ?`, memberID).Scan(&enabled, &idRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return true, nil, nil
	}
	if err != nil {
		return false, nil, err
	}
	if idRaw.Valid && strings.TrimSpace(idRaw.String) != "" && idRaw.String != "null" {
		var vals []any
		if json.Unmarshal([]byte(idRaw.String), &vals) == nil {
			for _, v := range vals {
				if n, ok := v.(float64); ok {
					introIDs = append(introIDs, int64(n))
				}
			}
		}
	}
	return enabled, introIDs, nil
}

func (a *App) savePlaybackPreference(ctx context.Context, memberID int64, enabled bool, introIDs []int64) error {
	now := formatDBNow()
	var raw any
	if len(introIDs) > 0 {
		b, err := json.Marshal(introIDs)
		if err != nil {
			return err
		}
		raw = string(b)
	}
	var existing int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM playback_preference WHERE member_id = ?`, memberID).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) {
		_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_preference (created_at, updated_at, member_id, auto_skip, auto_skip_intro_item_ids)
VALUES (?, ?, ?, ?, ?)`, now, now, memberID, enabled, raw)
		return err
	}
	if err != nil {
		return err
	}
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_preference SET auto_skip = ?, auto_skip_intro_item_ids = ?, updated_at = ? WHERE member_id = ?`,
		enabled, raw, now, memberID)
	return err
}

func parseEnabledPayload(w http.ResponseWriter, r *http.Request, locale string) (bool, bool) {
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return false, false
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return false, false
	}
	v, present := obj["enabled"]
	if !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "enabled"}, "Field required", nil)})
		return false, false
	}
	b, ok := v.(bool)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "enabled"}, "Input should be a valid boolean", v)})
		return false, false
	}
	return b, true
}

func (a *App) handleAutoSkipSet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	enabled, ok := parseEnabledPayload(w, r, locale)
	if !ok {
		return
	}
	_, ids, err := a.loadPlaybackPreference(r.Context(), p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.savePlaybackPreference(r.Context(), p.OwnerID(), enabled, ids); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, nil, "success")
}

func (a *App) handleAutoSkipIntroSet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok || itemID < 1 {
		validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"path", "media_item_id"}, "Input should be greater than or equal to 1", chi.URLParam(r, "media_item_id"))})
		return
	}
	enabled, ok := parseEnabledPayload(w, r, locale)
	if !ok {
		return
	}
	curEnabled, ids, err := a.loadPlaybackPreference(r.Context(), p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	filtered := make([]int64, 0, len(ids)+1)
	for _, id := range ids {
		if id != itemID {
			filtered = append(filtered, id)
		}
	}
	if enabled {
		filtered = append(filtered, itemID)
	}
	if err := a.savePlaybackPreference(r.Context(), p.OwnerID(), curEnabled, filtered); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, nil, "success")
}

// --- visibility / marks ---

func (a *App) assertPlaybackItemVisible(ctx context.Context, p *auth.Principal, itemID int64) error {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return err
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT library_id FROM library_file WHERE media_item_id = ?`, itemID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	libIDs := map[int64]bool{}
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err != nil {
			return err
		}
		libIDs[lid] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var kind string
	var scrape sql.NullInt64
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT kind, scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&kind, &scrape)
	if errors.Is(err, sql.ErrNoRows) {
		return apperr.NotFound("errors.playback.itemMissing", nil)
	}
	if err != nil {
		return err
	}
	if len(libIDs) == 0 {
		if !scrape.Valid {
			return nil
		}
		libIDs[scrape.Int64] = true
	}
	for lid := range libIDs {
		if visible[lid] {
			return nil
		}
	}
	return apperr.NotFound("errors.library.itemMissing", nil)
}

type playbackUnit struct {
	ItemID  int64
	Season  int64
	Episode int64
}

func (a *App) resolvePlayedUnits(ctx context.Context, itemID int64, season, episode *int64) ([]playbackUnit, error) {
	if season != nil && episode != nil {
		return []playbackUnit{{itemID, *season, *episode}}, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT season_number, episode_number FROM library_file WHERE media_item_id = ? AND state = 'in_place'`, itemID)
	if err != nil {
		return nil, err
	}
	var units []playbackUnit
	seen := map[playbackUnit]bool{}
	for rows.Next() {
		var s, e int64
		if err := rows.Scan(&s, &e); err != nil {
			_ = rows.Close()
			return nil, err
		}
		u := playbackUnit{itemID, s, e}
		if !seen[u] {
			seen[u] = true
			units = append(units, u)
		}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(units) == 0 {
		erows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT season_number, episode_number FROM media_episode WHERE media_item_id = ?`, itemID)
		if err != nil {
			return nil, err
		}
		for erows.Next() {
			var s, e int64
			if err := erows.Scan(&s, &e); err != nil {
				_ = erows.Close()
				return nil, err
			}
			u := playbackUnit{itemID, s, e}
			if !seen[u] {
				seen[u] = true
				units = append(units, u)
			}
		}
		_ = erows.Close()
	}
	sort.Slice(units, func(i, j int) bool {
		if units[i].Season != units[j].Season {
			return units[i].Season < units[j].Season
		}
		return units[i].Episode < units[j].Episode
	})
	if season != nil {
		filtered := units[:0]
		for _, u := range units {
			if u.Season == *season {
				filtered = append(filtered, u)
			}
		}
		return filtered, nil
	}
	if len(units) == 0 {
		return []playbackUnit{{itemID, 0, 0}}, nil
	}
	return units, nil
}

func (a *App) favoriteUnit(ctx context.Context, itemID int64, season, episode *int64) (playbackUnit, error) {
	if season != nil && episode != nil {
		return playbackUnit{itemID, *season, *episode}, nil
	}
	if season != nil {
		return playbackUnit{itemID, *season, -1}, nil
	}
	var kind string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT kind FROM media_item WHERE id = ?`, itemID).Scan(&kind)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return playbackUnit{}, err
	}
	if kind == "tv" {
		return playbackUnit{itemID, -1, -1}, nil
	}
	return playbackUnit{itemID, 0, 0}, nil
}

type playbackMarksView struct {
	Played        bool `json:"played"`
	IsFavorite    bool `json:"is_favorite"`
	UnplayedCount *int `json:"unplayed_count"`
}

func (a *App) playbackStateRows(ctx context.Context, memberID, itemID int64) (map[playbackUnit]struct {
	Played     bool
	IsFavorite bool
}, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT season_number, episode_number, played, is_favorite FROM playback_state WHERE member_id = ? AND media_item_id = ?`, memberID, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[playbackUnit]struct {
		Played     bool
		IsFavorite bool
	}{}
	for rows.Next() {
		var u playbackUnit
		var played, fav int64
		u.ItemID = itemID
		if err := rows.Scan(&u.Season, &u.Episode, &played, &fav); err != nil {
			return nil, err
		}
		out[u] = struct {
			Played     bool
			IsFavorite bool
		}{played != 0, fav != 0}
	}
	return out, rows.Err()
}

func (a *App) playbackMarksState(ctx context.Context, memberID, itemID int64, season, episode *int64) (playbackMarksView, error) {
	units, err := a.resolvePlayedUnits(ctx, itemID, season, episode)
	if err != nil {
		return playbackMarksView{}, err
	}
	fav, err := a.favoriteUnit(ctx, itemID, season, episode)
	if err != nil {
		return playbackMarksView{}, err
	}
	states, err := a.playbackStateRows(ctx, memberID, itemID)
	if err != nil {
		return playbackMarksView{}, err
	}
	isFav := states[fav].IsFavorite
	if fav.Season >= 0 && fav.Episode >= 0 {
		return playbackMarksView{Played: states[fav].Played, IsFavorite: isFav, UnplayedCount: nil}, nil
	}
	unplayed := 0
	for _, u := range units {
		if !states[u].Played {
			unplayed++
		}
	}
	return playbackMarksView{Played: unplayed == 0, IsFavorite: isFav, UnplayedCount: &unplayed}, nil
}

func parseMarksQuery(r *http.Request) (itemID int64, season, episode *int64, details []map[string]any) {
	q := r.URL.Query()
	raw := strings.TrimSpace(q.Get("media_item_id"))
	if raw == "" {
		details = append(details, detail("missing", []string{"query", "media_item_id"}, "Field required", nil))
		return 0, nil, nil, details
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		details = append(details, detail("int_parsing", []string{"query", "media_item_id"}, "Input should be a valid integer", raw))
	} else {
		itemID = n
	}
	parseOpt := func(name string) *int64 {
		if !q.Has(name) || strings.TrimSpace(q.Get(name)) == "" {
			return nil
		}
		v := strings.TrimSpace(q.Get(name))
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", name}, "Input should be a valid integer", v))
			return nil
		}
		if n < 0 {
			details = append(details, detail("greater_than_equal", []string{"query", name}, "Input should be greater than or equal to 0", v))
			return nil
		}
		return &n
	}
	season = parseOpt("season_number")
	episode = parseOpt("episode_number")
	return itemID, season, episode, details
}

func (a *App) handlePlaybackMarksGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	itemID, season, episode, details := parseMarksQuery(r)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if season == nil && episode != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.playback.seasonRequired", nil))
		return
	}
	if err := a.assertPlaybackItemVisible(ctx, p, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.playbackMarksState(ctx, p.OwnerID(), itemID, season, episode)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) stateRowExists(ctx context.Context, memberID, itemID, season, episode int64) (bool, error) {
	var id int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		memberID, itemID, season, episode).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

func (a *App) ensurePlaybackState(ctx context.Context, memberID, itemID, season, episode int64) error {
	exists, err := a.stateRowExists(ctx, memberID, itemID, season, episode)
	if err != nil || exists {
		return err
	}
	now := formatDBNow()
	_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_state
(created_at, updated_at, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, member_id, audio_track, subtitle_track, favorited_at, continue_dismissed, continue_dismissed_at)
VALUES (?, ?, ?, ?, ?, 0, 0, 0, 0, NULL, ?, NULL, NULL, NULL, 0, NULL)`,
		now, now, itemID, season, episode, memberID)
	if err != nil {
		// Concurrent inserts may hit the unique constraint; treat as created.
		if exists2, e2 := a.stateRowExists(ctx, memberID, itemID, season, episode); e2 == nil && exists2 {
			return nil
		}
	}
	return err
}

func (a *App) handlePlaybackMarksSet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	var details []map[string]any
	itemRaw, present := obj["media_item_id"]
	var itemID int64
	if !present {
		details = append(details, detail("missing", []string{"body", "media_item_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(map[string]any{"v": itemRaw}, "v"); !ok {
		details = append(details, detail("int_parsing", []string{"body", "media_item_id"}, "Input should be a valid integer", itemRaw))
	} else {
		itemID = n
	}
	optInt := func(name string) *int64 {
		v, present := obj[name]
		if !present || v == nil {
			return nil
		}
		n, ok := jsonArgInt64(map[string]any{"v": v}, "v")
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", name}, "Input should be a valid integer", v))
			return nil
		}
		if n < 0 {
			details = append(details, detail("greater_than_equal", []string{"body", name}, "Input should be greater than or equal to 0", v))
			return nil
		}
		return &n
	}
	season := optInt("season_number")
	episode := optInt("episode_number")
	optBool := func(name string) *bool {
		v, present := obj[name]
		if !present || v == nil {
			return nil
		}
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", name}, "Input should be a valid boolean", v))
			return nil
		}
		return &b
	}
	played := optBool("played")
	favorite := optBool("favorite")
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if played == nil && favorite == nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.playback.markRequired", nil))
		return
	}
	if season == nil && episode != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.playback.seasonRequired", nil))
		return
	}
	if err := a.assertPlaybackItemVisible(ctx, p, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberID := p.OwnerID()
	if played != nil {
		units, err := a.resolvePlayedUnits(ctx, itemID, season, episode)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if len(units) == 0 {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.noMarkableEpisodes", nil))
			return
		}
		now := formatDBNow()
		for _, u := range units {
			if err := a.ensurePlaybackState(ctx, memberID, itemID, u.Season, u.Episode); err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			if *played {
				_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET played = 1, position_ms = 0,
play_count = CASE WHEN play_count < 1 THEN 1 ELSE play_count END,
last_played_at = COALESCE(last_played_at, ?), updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
					now, now, memberID, itemID, u.Season, u.Episode)
			} else {
				_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET played = 0, position_ms = 0, play_count = 0, last_played_at = NULL, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
					now, memberID, itemID, u.Season, u.Episode)
			}
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
		}
	}
	if favorite != nil {
		fav, err := a.favoriteUnit(ctx, itemID, season, episode)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if err := a.ensurePlaybackState(ctx, memberID, itemID, fav.Season, fav.Episode); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		now := formatDBNow()
		if *favorite {
			_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET is_favorite = 1,
favorited_at = CASE WHEN is_favorite = 0 THEN ? ELSE favorited_at END, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				now, now, memberID, itemID, fav.Season, fav.Episode)
		} else {
			_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET is_favorite = 0, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				now, memberID, itemID, fav.Season, fav.Episode)
		}
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		a.emitFavoriteChanged(ctx, memberID, itemID, season, episode, *favorite, clientRefForRequest(r, ""))
	}
	view, err := a.playbackMarksState(ctx, memberID, itemID, season, episode)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

// --- progress ---

type playbackProgressInput struct {
	MediaItemID  int64
	SeasonNumber int64
	Episode      int64
	Event        string
	PositionMs   *int64
	Paused       *bool
	AudioTrack   *string
	Subtitle     *string
	FileID       *int64
	DeviceID     *string
}

func parsePlaybackProgress(obj map[string]any) (playbackProgressInput, []map[string]any) {
	in := playbackProgressInput{Event: "progress"}
	var details []map[string]any
	if v, present := obj["media_item_id"]; !present {
		details = append(details, detail("missing", []string{"body", "media_item_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(map[string]any{"v": v}, "v"); !ok {
		details = append(details, detail("int_parsing", []string{"body", "media_item_id"}, "Input should be a valid integer", v))
	} else {
		in.MediaItemID = n
	}
	parseInt := func(name string, target *int64, nullable bool) {
		v, present := obj[name]
		if !present || v == nil {
			if present && v == nil && !nullable {
				details = append(details, detail("int_type", []string{"body", name}, "Input should be a valid integer", v))
			}
			return
		}
		n, ok := jsonArgInt64(map[string]any{"v": v}, "v")
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", name}, "Input should be a valid integer", v))
			return
		}
		*target = n
	}
	parseInt("season_number", &in.SeasonNumber, false)
	parseInt("episode_number", &in.Episode, false)
	if v, present := obj["event"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "event"}, "Input should be a valid string", v))
		} else {
			in.Event = s
		}
	}
	parseOptInt := func(name string) *int64 {
		v, present := obj[name]
		if !present || v == nil {
			return nil
		}
		n, ok := jsonArgInt64(map[string]any{"v": v}, "v")
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", name}, "Input should be a valid integer", v))
			return nil
		}
		return &n
	}
	in.PositionMs = parseOptInt("position_ms")
	in.FileID = parseOptInt("file_id")
	if v, present := obj["paused"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			details = append(details, detail("bool_type", []string{"body", "paused"}, "Input should be a valid boolean", v))
		} else {
			in.Paused = &b
		}
	}
	parseOptStr := func(name string, maxLen int) *string {
		v, present := obj[name]
		if !present || v == nil {
			return nil
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", name}, "Input should be a valid string", v))
			return nil
		}
		if maxLen > 0 && len([]rune(s)) > maxLen {
			details = append(details, detail("string_too_long", []string{"body", name}, fmt.Sprintf("String should have at most %d characters", maxLen), s))
			return nil
		}
		return &s
	}
	in.AudioTrack = parseOptStr("audio_track", 0)
	in.Subtitle = parseOptStr("subtitle_track", 0)
	in.DeviceID = parseOptStr("device_id", 128)
	return in, details
}

func playbackWebDeviceID(p *auth.Principal, raw *string) string {
	if p.Device != nil {
		return fmt.Sprintf("ld-%d", p.Device.ID)
	}
	return playbackWebDeviceIDFor(p.OwnerID(), raw)
}

func playbackWebDeviceIDFor(memberID int64, raw *string) string {
	var b strings.Builder
	if raw != nil {
		for _, r := range *raw {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '.' || r == '_' || r == '-' {
				b.WriteRune(r)
			}
		}
	}
	id := b.String()
	if len(id) > 64 {
		id = id[:64]
	}
	if id == "" {
		id = "browser"
	}
	return fmt.Sprintf("web-%d-%s", memberID, id)
}

func describePlaybackUserAgent(ua string) (client, device string) {
	ua = strings.TrimSpace(ua)
	browser := ""
	for _, pair := range [][2]string{{"Edg/", "Edge"}, {"OPR/", "Opera"}, {"Firefox/", "Firefox"}, {"Chrome/", "Chrome"}, {"Safari/", "Safari"}} {
		if strings.Contains(ua, pair[0]) {
			browser = pair[1]
			break
		}
	}
	if browser == "" {
		browser = i18n.T("zh-Hans", "player.watch.browser", nil)
		if browser == "player.watch.browser" || browser == "" {
			browser = "浏览器"
		}
	}
	platform := ""
	for _, pair := range [][2]string{{"iPhone", "iPhone"}, {"iPad", "iPad"}, {"Android", "Android"}, {"Windows", "Windows"}, {"Macintosh", "macOS"}, {"CrOS", "ChromeOS"}, {"Linux", "Linux"}} {
		if strings.Contains(ua, pair[0]) {
			platform = pair[1]
			break
		}
	}
	device = browser
	if platform != "" {
		device = browser + " · " + platform
	}
	return "MovieClaw Web", device
}

func (a *App) playbackUnitVisible(ctx context.Context, p *auth.Principal, itemID, season, episode int64) (bool, error) {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return false, err
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT library_id FROM library_file WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND state = 'in_place'`, itemID, season, episode)
	if err != nil {
		return false, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err != nil {
			return false, err
		}
		if visible[lid] {
			return true, nil
		}
	}
	return false, rows.Err()
}

func (a *App) playbackUnitRuntimeMs(ctx context.Context, itemID, season, episode int64, fileID *int64) (*int64, error) {
	if fileID != nil {
		var dur sql.NullInt64
		var fidItem sql.NullInt64
		var fs, fe sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT duration_seconds, media_item_id, season_number, episode_number FROM library_file WHERE id = ?`, *fileID).Scan(&dur, &fidItem, &fs, &fe)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if err == nil && dur.Valid && fidItem.Valid && fidItem.Int64 == itemID && fs.Int64 == season && fe.Int64 == episode {
			v := dur.Int64 * 1000
			return &v, nil
		}
		if err == nil {
			// Explicit version no longer in place: do not borrow another version's runtime.
			return nil, nil
		}
		return nil, nil
	}
	var dur sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT duration_seconds FROM library_file WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND state = 'in_place' ORDER BY id LIMIT 1`, itemID, season, episode).Scan(&dur)
	if err == nil && dur.Valid {
		v := dur.Int64 * 1000
		return &v, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var mins sql.NullInt64
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT runtime_minutes FROM media_episode WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`, itemID, season, episode).Scan(&mins)
	if mins.Valid {
		v := mins.Int64 * 60000
		return &v, nil
	}
	var mmins sql.NullInt64
	_ = a.DB.SQL.QueryRowContext(ctx, `SELECT runtime_minutes FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&mmins)
	if mmins.Valid {
		v := mmins.Int64 * 60000
		return &v, nil
	}
	return nil, nil
}

type progressOutcome struct {
	PositionMs int64
	Played     bool
}

func resolvePlaybackProgress(positionMs *int64, runtimeMs *int64, currentlyPlayed bool, threshold float64, preserveUnknown bool) progressOutcome {
	if preserveUnknown && (runtimeMs == nil || *runtimeMs <= 0) {
		pos := int64(0)
		if positionMs != nil && *positionMs > 0 {
			pos = *positionMs
		}
		return progressOutcome{pos, currentlyPlayed}
	}
	var pos int64
	if positionMs == nil {
		if runtimeMs != nil {
			pos = *runtimeMs
		}
		if pos <= 0 {
			return progressOutcome{0, true}
		}
	} else {
		pos = *positionMs
	}
	if pos <= 0 {
		return progressOutcome{0, currentlyPlayed}
	}
	if runtimeMs == nil || *runtimeMs <= 0 {
		return progressOutcome{0, true}
	}
	pct := float64(pos) / float64(*runtimeMs) * 100
	if pct < 5.0 {
		return progressOutcome{0, currentlyPlayed}
	}
	if pct > threshold || pos >= *runtimeMs-1000 {
		return progressOutcome{0, true}
	}
	if *runtimeMs < 300000 && math.Abs(threshold-90) < 1e-9 {
		return progressOutcome{0, true}
	}
	return progressOutcome{pos, currentlyPlayed}
}

func (a *App) handlePlaybackProgress(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	in, details := parsePlaybackProgress(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	visible, err := a.playbackUnitVisible(ctx, p, in.MediaItemID, in.SeasonNumber, in.Episode)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !visible {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
		return
	}
	memberID := p.OwnerID()
	if err := a.ensurePlaybackState(ctx, memberID, in.MediaItemID, in.SeasonNumber, in.Episode); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	devID := playbackWebDeviceID(p, in.DeviceID)
	clientInfo := webClientInfo(devID, r.UserAgent())
	clientName, deviceName := clientInfo.Name, clientInfo.DeviceName
	activityUnit := playbackUnitKey{ItemID: in.MediaItemID, Season: in.SeasonNumber, Episode: in.Episode}

	unitFileID := in.FileID
	if unitFileID == nil {
		var fid int64
		if err := a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library_file WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND state = 'in_place' ORDER BY id LIMIT 1`, in.MediaItemID, in.SeasonNumber, in.Episode).Scan(&fid); err == nil {
			unitFileID = &fid
		}
	}
	runtimeMs, err := a.playbackUnitRuntimeMs(ctx, in.MediaItemID, in.SeasonNumber, in.Episode, in.FileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	if in.Event == "start" {
		a.playActivity.reportStart(devID, memberID, clientInfo, activityUnit)
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET play_count = play_count + 1, last_played_at = ?, updated_at = ?,
continue_dismissed = 0, continue_dismissed_at = NULL
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			nowStr, nowStr, memberID, in.MediaItemID, in.SeasonNumber, in.Episode)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if in.AudioTrack != nil {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET audio_track = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				*in.AudioTrack, memberID, in.MediaItemID, in.SeasonNumber, in.Episode)
		}
		if in.Subtitle != nil {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET subtitle_track = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				*in.Subtitle, memberID, in.MediaItemID, in.SeasonNumber, in.Episode)
		}
		// log start
		var logID int64
		var lastSeen sql.NullString
		err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, last_seen_at FROM playback_log WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND ended_at IS NULL AND viewing_id IS NULL ORDER BY id DESC LIMIT 1`,
			memberID, devID, in.MediaItemID, in.SeasonNumber, in.Episode).Scan(&logID, &lastSeen)
		reused := false
		if err == nil && lastSeen.Valid {
			if ts, e := settings.ParseDBTime(lastSeen.String); e == nil && now.Sub(ts).Seconds() < 300 {
				_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET last_seen_at = ?, updated_at = ? WHERE id = ?`, nowStr, nowStr, logID)
				reused = true
			}
		}
		if !reused {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET ended_at = last_seen_at, updated_at = ? WHERE member_id = ? AND device_id = ? AND ended_at IS NULL AND viewing_id IS NULL`, nowStr, memberID, devID)
			var title, kind string
			_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(title, ''), COALESCE(kind, 'movie') FROM media_item WHERE id = ?`, in.MediaItemID).Scan(&title, &kind)
			_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, season_number, episode_number, device_id, client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed, viewing_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, 0, 0, NULL)`,
				nowStr, nowStr, memberID, in.MediaItemID, kind, title, in.SeasonNumber, in.Episode, devID, clientName, deviceName, nowStr, nowStr, in.PositionMs, in.PositionMs)
		}
		clientRef := map[string]any{
			"name": clientName, "device_name": deviceName,
			"device_id": devID, "version": nil,
		}
		if clientInfo.Version != "" {
			clientRef["version"] = clientInfo.Version
		}
		a.emitPlaybackStarted(ctx, memberID, in.MediaItemID, in.SeasonNumber, in.Episode, unitFileID, in.PositionMs, runtimeMs, clientRef)
	} else {
		if in.Event == "stop" {
			a.playActivity.reportStop(devID)
		} else {
			a.playActivity.reportProgress(devID, memberID, clientInfo, activityUnit, in.PositionMs, in.Paused)
		}
		var curPlayed, curPosition sql.NullInt64
		_ = a.DB.SQL.QueryRowContext(ctx, `SELECT played, position_ms FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			memberID, in.MediaItemID, in.SeasonNumber, in.Episode).Scan(&curPlayed, &curPosition)
		policy, _ := a.loadPlaybackPolicy(ctx)
		threshold := policy.PlayedThresholdPercent
		if threshold == 0 {
			threshold = 90
		}
		preserve := in.FileID != nil && runtimeMs == nil
		pos := in.PositionMs
		if preserve && pos == nil {
			if curPosition.Valid {
				v := curPosition.Int64
				pos = &v
			}
		}
		outcome := resolvePlaybackProgress(pos, runtimeMs, curPlayed.Int64 != 0, threshold, preserve)
		newlyPlayed := outcome.Played && curPlayed.Int64 == 0
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET position_ms = ?, played = ?, last_played_at = ?, updated_at = ?,
continue_dismissed = 0, continue_dismissed_at = NULL
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			outcome.PositionMs, outcome.Played, nowStr, nowStr, memberID, in.MediaItemID, in.SeasonNumber, in.Episode)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if in.AudioTrack != nil {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET audio_track = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				*in.AudioTrack, memberID, in.MediaItemID, in.SeasonNumber, in.Episode)
		}
		if in.Subtitle != nil {
			_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET subtitle_track = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				*in.Subtitle, memberID, in.MediaItemID, in.SeasonNumber, in.Episode)
		}
		// playback_log progress
		var logID, endPos, watched, completed int64
		var lastSeen sql.NullString
		err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, last_seen_at, end_position_ms, watched_ms, completed FROM playback_log WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND ended_at IS NULL AND viewing_id IS NULL ORDER BY id DESC LIMIT 1`,
			memberID, devID, in.MediaItemID, in.SeasonNumber, in.Episode).Scan(&logID, &lastSeen, &endPos, &watched, &completed)
		if errors.Is(err, sql.ErrNoRows) {
			var title, kind string
			_ = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(title, ''), COALESCE(kind, 'movie') FROM media_item WHERE id = ?`, in.MediaItemID).Scan(&title, &kind)
			startPos := int64(0)
			if in.PositionMs != nil {
				startPos = *in.PositionMs
			}
			_, _ = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, season_number, episode_number, device_id, client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed, viewing_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, ?, 0, ?, NULL)`,
				nowStr, nowStr, memberID, in.MediaItemID, kind, title, in.SeasonNumber, in.Episode, devID, clientName, deviceName, nowStr, nowStr, startPos, startPos, boolInt(newlyPlayed))
			err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, end_position_ms, watched_ms, completed FROM playback_log WHERE member_id = ? AND device_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND ended_at IS NULL ORDER BY id DESC LIMIT 1`,
				memberID, devID, in.MediaItemID, in.SeasonNumber, in.Episode).Scan(&logID, &endPos, &watched, &completed)
		}
		_ = err
		if in.PositionMs != nil {
			delta := *in.PositionMs - endPos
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
			endPos = *in.PositionMs
		}
		if newlyPlayed {
			completed = 1
		}
		endedAt := any(nil)
		if in.Event == "stop" {
			endedAt = nowStr
		}
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET end_position_ms = ?, watched_ms = ?, completed = ?, last_seen_at = ?, updated_at = ?, ended_at = COALESCE(?, ended_at) WHERE id = ?`,
			endPos, watched, completed, nowStr, nowStr, endedAt, logID)
	}

	var positionMs, playCount, played int64
	var audio, subtitle sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms, played, play_count, audio_track, subtitle_track FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		memberID, in.MediaItemID, in.SeasonNumber, in.Episode).Scan(&positionMs, &played, &playCount, &audio, &subtitle)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	_ = unitFileID
	writeOK(w, playbackStateView{
		PositionMs: positionMs, Played: played != 0, PlayCount: int(playCount), DurationMs: runtimeMs,
		AudioTrack: nullStr(audio), SubtitleTrack: nullStr(subtitle), EndedByAdmin: false,
	}, "success")
}

// --- history clear ---

func parseOptionalTime(raw string) (*time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, true
	}
	if ts, err := time.Parse(time.RFC3339Nano, raw); err == nil {
		u := ts.UTC()
		return &u, true
	}
	if ts, err := settings.ParseDBTime(raw); err == nil {
		return &ts, true
	}
	return nil, false
}

func (a *App) handlePlaybackHistoryClear(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	q := r.URL.Query()
	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "scope"}, "Field required", nil)})
		return
	}
	if scope != "item" && scope != "library" && scope != "all" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "scope"}, "Input should be 'item', 'library' or 'all'", scope)})
		return
	}
	parseOptInt := func(name string) (*int64, []map[string]any) {
		if !q.Has(name) || strings.TrimSpace(q.Get(name)) == "" {
			return nil, nil
		}
		v := strings.TrimSpace(q.Get(name))
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return nil, []map[string]any{detail("int_parsing", []string{"query", name}, "Input should be a valid integer", v)}
		}
		return &n, nil
	}
	itemID, d1 := parseOptInt("media_item_id")
	libID, d2 := parseOptInt("library_id")
	sinceRaw := q.Get("since")
	since, okSince := parseOptionalTime(sinceRaw)
	if len(d1) > 0 || len(d2) > 0 || !okSince {
		var details []map[string]any
		details = append(details, d1...)
		details = append(details, d2...)
		if !okSince {
			details = append(details, detail("datetime_parsing", []string{"query", "since"}, "Input should be a valid datetime", sinceRaw))
		}
		validationError(w, r, locale, details)
		return
	}
	message := i18n.T(locale, "player.history.allCleared", nil)
	switch scope {
	case "item":
		if itemID == nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.playback.clearItemRequired", nil))
			return
		}
		if err := a.assertPlaybackItemVisible(ctx, p, *itemID); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		message = i18n.T(locale, "player.history.itemCleared", nil)
	case "library":
		if libID == nil {
			writeAppError(w, r, locale, apperr.BadRequest("errors.playback.clearLibraryRequired", nil))
			return
		}
		if !a.visibleOrNotFound(w, r, locale, p, *libID) {
			return
		}
		message = i18n.T(locale, "player.history.libraryCleared", nil)
	default:
		if since != nil {
			message = i18n.T(locale, "player.history.periodCleared", nil)
		}
	}
	memberID := p.OwnerID()
	execDelete := func(stateSQL string, stateArgs []any, metricSQL string, metricArgs []any) (int64, int64, error) {
		res1, err := a.DB.SQL.ExecContext(ctx, stateSQL, stateArgs...)
		if err != nil {
			return 0, 0, err
		}
		n1, _ := res1.RowsAffected()
		res2, err := a.DB.SQL.ExecContext(ctx, metricSQL, metricArgs...)
		if err != nil {
			return 0, 0, err
		}
		n2, _ := res2.RowsAffected()
		return n1, n2, nil
	}
	var deletedStates, deletedMetrics int64
	var err error
	switch scope {
	case "item":
		stateSQL := `DELETE FROM playback_state WHERE member_id = ? AND media_item_id = ?`
		stateArgs := []any{memberID, *itemID}
		metricSQL := `DELETE FROM playback_metric WHERE member_id = ? AND library_file_id IN (SELECT id FROM library_file WHERE media_item_id = ?)`
		metricArgs := []any{memberID, *itemID}
		if since != nil {
			stateSQL += ` AND last_played_at >= ?`
			stateArgs = append(stateArgs, settings.FormatDBTime(*since))
			metricSQL += ` AND created_at >= ?`
			metricArgs = append(metricArgs, settings.FormatDBTime(*since))
		}
		deletedStates, deletedMetrics, err = execDelete(stateSQL, stateArgs, metricSQL, metricArgs)
	case "library":
		stateSQL := `DELETE FROM playback_state WHERE member_id = ? AND media_item_id IN (SELECT DISTINCT media_item_id FROM library_file WHERE library_id = ? AND media_item_id IS NOT NULL)`
		stateArgs := []any{memberID, *libID}
		metricSQL := `DELETE FROM playback_metric WHERE member_id = ? AND library_file_id IN (SELECT id FROM library_file WHERE library_id = ?)`
		metricArgs := []any{memberID, *libID}
		if since != nil {
			stateSQL += ` AND last_played_at >= ?`
			stateArgs = append(stateArgs, settings.FormatDBTime(*since))
			metricSQL += ` AND created_at >= ?`
			metricArgs = append(metricArgs, settings.FormatDBTime(*since))
		}
		deletedStates, deletedMetrics, err = execDelete(stateSQL, stateArgs, metricSQL, metricArgs)
	default:
		stateSQL := `DELETE FROM playback_state WHERE member_id = ?`
		stateArgs := []any{memberID}
		metricSQL := `DELETE FROM playback_metric WHERE member_id = ?`
		metricArgs := []any{memberID}
		if since != nil {
			stateSQL += ` AND last_played_at >= ?`
			stateArgs = append(stateArgs, settings.FormatDBTime(*since))
			metricSQL += ` AND created_at >= ?`
			metricArgs = append(metricArgs, settings.FormatDBTime(*since))
		}
		deletedStates, deletedMetrics, err = execDelete(stateSQL, stateArgs, metricSQL, metricArgs)
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]int64{"deleted_states": deletedStates, "deleted_metrics": deletedMetrics}, message)
}
