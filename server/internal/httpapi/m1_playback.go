package httpapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) registerPlaybackRoutes(r chi.Router) {
	r.Get("/api/v1/playback/up-next", a.handleUpNext)
	r.Get("/api/v1/playback/favorites", a.handleFavorites)
	r.Get("/api/v1/playback/items/{media_item_id}", a.handlePlaybackItem)
	r.Get("/api/v1/playback/items/{media_item_id}/episodes", a.handlePlaybackEpisodes)
	r.Get("/api/v1/playback/resume", a.handlePlaybackResume)
	r.Post("/api/v1/playback/decide", a.handlePlaybackDecide)
	r.Post("/api/v1/playback/sessions", a.handlePlaybackSession)
	r.Post("/api/v1/playback/external-link", a.handleExternalLink)
	r.Get("/api/v1/playback/share/{token}", a.handleSharePlaybackRedirect)
	r.Head("/api/v1/playback/share/{token}", a.handleSharePlaybackRedirect)
	r.Get("/api/v1/playback/files/{file_id}/stream", a.handleStream)
	r.Head("/api/v1/playback/files/{file_id}/stream", a.handleStream)
	r.Get("/api/v1/playback/files/{file_id}/stream/{filename}", a.handleStream)
	r.Head("/api/v1/playback/files/{file_id}/stream/{filename}", a.handleStream)
	r.Get("/api/v1/playback/files/{file_id}/subtitles", a.handleSubtitles)
	r.Head("/api/v1/playback/files/{file_id}/subtitles", a.handleSubtitles)
}

type streamFile struct {
	ID              int64
	FilePath        string
	LibraryID       int64
	MediaItemID     int64
	SizeBytes       int64
	Container       *string
	DurationSeconds *int
	SeasonNumber    int
	EpisodeNumber   int
	VideoCodec      *string
	Resolution      *string
	HDR             *string
	BitRate         *int
	FrameRate       *float64
	LocalBytes      bool
	Missing         bool
	State           string
	AudioRaw        string
	SubtitleRaw     string
	BitDepth        *int
	ColorSpace      *string
	DVProfile       *int
}

func (a *App) loadStreamFile(ctx context.Context, fileID int64) (*streamFile, error) {
	row := a.DB.SQL.QueryRowContext(ctx, `
SELECT id, file_path, library_id, COALESCE(media_item_id, 0), size_bytes, container, duration_seconds,
       season_number, episode_number, video_codec, resolution, hdr, state, missing_since,
       audio_streams, subtitle_streams, bit_rate, frame_rate, local_bytes, bit_depth, color_space, dv_profile
FROM library_file WHERE id = ? AND ignored_at IS NULL`, fileID)
	var f streamFile
	var container, videoCodec, resolution, hdr, audio, subtitles, colorSpace sql.NullString
	var dur, bitRate, bitDepth, dvProfile sql.NullInt64
	var frameRate sql.NullFloat64
	var missingSince sql.NullString
	var localBytes int64
	err := row.Scan(&f.ID, &f.FilePath, &f.LibraryID, &f.MediaItemID, &f.SizeBytes, &container,
		&dur, &f.SeasonNumber, &f.EpisodeNumber, &videoCodec, &resolution, &hdr, &f.State, &missingSince,
		&audio, &subtitles, &bitRate, &frameRate, &localBytes, &bitDepth, &colorSpace, &dvProfile)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	f.Container = nullStr(container)
	f.DurationSeconds = nullInt(dur)
	f.VideoCodec = nullStr(videoCodec)
	f.Resolution = nullStr(resolution)
	f.HDR = nullStr(hdr)
	f.BitRate = nullInt(bitRate)
	f.FrameRate = nullFloat(frameRate)
	f.BitDepth = nullInt(bitDepth)
	f.ColorSpace = nullStr(colorSpace)
	f.DVProfile = nullInt(dvProfile)
	f.LocalBytes = localBytes != 0
	f.Missing = missingSince.Valid || (f.State != "in_place" && f.State != "kept")
	if audio.Valid {
		f.AudioRaw = audio.String
	} else {
		f.AudioRaw = "[]"
	}
	if subtitles.Valid {
		f.SubtitleRaw = subtitles.String
	} else {
		f.SubtitleRaw = "[]"
	}
	return &f, nil
}

func (a *App) findFileForItem(ctx context.Context, itemID, season, episode int64, hasSeason bool) (*streamFile, error) {
	query := `SELECT id FROM library_file WHERE media_item_id = ? AND ignored_at IS NULL`
	args := []any{itemID}
	if hasSeason {
		query += ` AND season_number = ? AND episode_number = ?`
		args = append(args, season, episode)
	}
	query += ` ORDER BY (missing_since IS NOT NULL), id LIMIT 1`
	var id int64
	err := a.DB.SQL.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return a.loadStreamFile(ctx, id)
}

func (a *App) itemLibraryID(ctx context.Context, itemID int64) (int64, bool, error) {
	var libID int64
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT library_id FROM library_file WHERE media_item_id = ? AND ignored_at IS NULL ORDER BY id LIMIT 1`, itemID).Scan(&libID)
	if err == nil {
		return libID, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, false, err
	}
	var scrape sql.NullInt64
	err = a.DB.SQL.QueryRowContext(ctx, "SELECT scrape_library_id FROM media_item WHERE id = ?", itemID).Scan(&scrape)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	if scrape.Valid {
		return scrape.Int64, true, nil
	}
	return 0, false, nil
}

func (a *App) visibleItemLibrary(ctx context.Context, p *auth.Principal, itemID int64) (int64, map[int64]bool, error) {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return 0, nil, err
	}
	libID, ok, err := a.itemLibraryID(ctx, itemID)
	if err != nil || !ok || !visible[libID] {
		return 0, nil, err
	}
	return libID, visible, nil
}

type upNextItemView struct {
	MediaItemID          int64    `json:"media_item_id"`
	LibraryID            int64    `json:"library_id"`
	Kind                 string   `json:"kind"`
	Title                string   `json:"title"`
	Year                 *int     `json:"year"`
	PosterURL            *string  `json:"poster_url"`
	PosterAspect         float64  `json:"poster_aspect"`
	BackdropURL          *string  `json:"backdrop_url"`
	EpisodeStillURL      *string  `json:"episode_still_url"`
	EpisodeStillOriginal *string  `json:"episode_still_original_url"`
	LogoURL              *string  `json:"logo_url"`
	Overview             *string  `json:"overview"`
	Genres               []string `json:"genres"`
	SeasonNumber         int      `json:"season_number"`
	EpisodeNumber        int      `json:"episode_number"`
	EpisodeTitle         *string  `json:"episode_title"`
	UnwatchedAheadCount  int      `json:"unwatched_ahead_count"`
	PositionMs           int64    `json:"position_ms"`
	DurationMs           int64    `json:"duration_ms"`
	ProgressPercent      *int     `json:"progress_percent"`
	Advanced             bool     `json:"advanced"`
	LastPlayedAt         string   `json:"last_played_at"`
}

type upNextView struct {
	Items []upNextItemView `json:"items"`
}

func (a *App) handleUpNext(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	limit := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 100 {
			limit = n
		} else {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1", raw)})
			return
		}
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, season_number, episode_number, position_ms, last_played_at
FROM playback_state
WHERE member_id = ? AND played = 0 AND continue_dismissed = 0 AND position_ms > 0
ORDER BY last_played_at DESC, id DESC`, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type row struct {
		itemID          int64
		season, episode int
		position        int64
		lastPlayed      sql.NullString
	}
	var states []row
	for rows.Next() {
		var s row
		if err := rows.Scan(&s.itemID, &s.season, &s.episode, &s.position, &s.lastPlayed); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		states = append(states, s)
	}
	_ = rows.Close()
	items := []upNextItemView{}
	for _, st := range states {
		if len(items) >= limit {
			break
		}
		libID, ok, err := a.itemLibraryID(ctx, st.itemID)
		if err != nil || !ok || !visible[libID] {
			continue
		}
		li, err := a.loadItem(ctx, libID, st.itemID, p.OwnerID())
		if err != nil || li == nil {
			continue
		}
		var durMs int64
		var overview *string
		var epTitle *string
		var episodeStill *string
		if li.metadata.Overview != nil {
			overview = li.metadata.Overview
		}
		if li.view.Kind == "tv" {
			var stillFile, stillPath sql.NullString
			if err := a.DB.SQL.QueryRowContext(ctx, `
SELECT still_file, still_path FROM media_episode
WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`,
				st.itemID, st.season, st.episode).Scan(&stillFile, &stillPath); err == nil {
				episodeStill = a.itemAssetURL(stillFile, nullStringVal(stillPath))
			}
		}
		durFound := false
		for i := range li.files {
			f := &li.files[i]
			if f.SeasonNumber == st.season && f.EpisodeNumber == st.episode && f.DurationSeconds != nil {
				durMs = int64(*f.DurationSeconds) * 1000
				durFound = true
				break
			}
		}
		if !durFound {
			if li.metadata.RuntimeMinutes != nil {
				durMs = int64(*li.metadata.RuntimeMinutes) * 60000
			} else if len(li.files) > 0 && li.files[0].DurationSeconds != nil {
				durMs = int64(*li.files[0].DurationSeconds) * 1000
			}
		}
		var pct *int
		if durMs > 0 {
			v := int(st.position * 100 / durMs)
			pct = &v
		}
		genres := pythonGenres(li.metadata.GenresRaw)
		if genres == nil {
			genres = []string{}
		}
		last := ""
		if st.lastPlayed.Valid {
			last = formatAPIRaw(st.lastPlayed.String)
		}
		items = append(items, upNextItemView{
			MediaItemID: st.itemID, LibraryID: libID, Kind: li.view.Kind, Title: li.view.Title,
			Year: li.view.Year, PosterURL: li.view.PosterURL, PosterAspect: li.view.PrimaryAspect,
			BackdropURL: li.view.BackdropURL, EpisodeStillURL: episodeStill, EpisodeStillOriginal: nil,
			LogoURL: nil, Overview: overview, Genres: genres, SeasonNumber: st.season,
			EpisodeNumber: st.episode, EpisodeTitle: epTitle, UnwatchedAheadCount: 0,
			PositionMs: st.position, DurationMs: durMs, ProgressPercent: pct, Advanced: false,
			LastPlayedAt: last,
		})
	}
	writeOK(w, upNextView{Items: items}, "success")
}

type favoritesView struct {
	Items []favoriteItemView `json:"items"`
	Total int                `json:"total"`
}

func (a *App) handleFavorites(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	limit := 100
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n >= 1 && n <= 200 {
			limit = n
		} else {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1", raw)})
			return
		}
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, season_number, episode_number
FROM playback_state
WHERE member_id = ? AND is_favorite = 1
ORDER BY favorited_at DESC, id DESC`, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type favState struct {
		itemID          int64
		season, episode int
	}
	var states []favState
	for rows.Next() {
		var s favState
		if err := rows.Scan(&s.itemID, &s.season, &s.episode); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		states = append(states, s)
	}
	_ = rows.Close()
	seen := map[int64]bool{}
	items := []favoriteItemView{}
	total := 0
	for _, st := range states {
		if seen[st.itemID] {
			continue
		}
		libID, ok, err := a.itemLibraryID(ctx, st.itemID)
		if err != nil || !ok || !visible[libID] {
			continue
		}
		li, err := a.loadItem(ctx, libID, st.itemID, p.OwnerID())
		if err != nil || li == nil {
			continue
		}
		seen[st.itemID] = true
		total++
		if len(items) >= limit {
			continue
		}
		li.view.IsFavorite = false
		fv := favoriteItemView{itemView: li.view}
		if li.view.Kind != "movie" {
			if st.season > 0 {
				s := st.season
				fv.FavoriteSeasonNumber = &s
			}
			if st.episode > 0 {
				e := st.episode
				fv.FavoriteEpisodeNumber = &e
			}
		}
		items = append(items, fv)
	}
	writeOK(w, favoritesView{Items: items, Total: total}, "success")
}

type playbackItemView struct {
	MediaItemID int64   `json:"media_item_id"`
	LibraryID   int64   `json:"library_id"`
	Kind        string  `json:"kind"`
	Title       string  `json:"title"`
	Year        *int    `json:"year"`
	PosterURL   *string `json:"poster_url"`
	ThumbURL    *string `json:"thumb_url"`
	Seasons     any     `json:"seasons"`
}

func (a *App) handlePlaybackItem(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.itemNotFound", nil))
		return
	}
	libID, _, err := a.visibleItemLibrary(ctx, p, itemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	li, err := a.loadItem(ctx, libID, itemID, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if li == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.itemNotFound", nil))
		return
	}
	var seasons any
	if li.view.Kind == "tv" {
		seasons = li.view.Seasons
	}
	writeOK(w, playbackItemView{
		MediaItemID: itemID, LibraryID: libID, Kind: li.view.Kind, Title: li.view.Title,
		Year: li.view.Year, PosterURL: li.view.PosterURL, ThumbURL: li.view.ThumbURL, Seasons: seasons,
	}, "success")
}

func (a *App) handlePlaybackEpisodes(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	itemID, ok := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.itemNotFound", nil))
		return
	}
	if _, _, err := a.visibleItemLibrary(ctx, p, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	seasonRaw, has := r.URL.Query()["season_number"]
	if !has || len(seasonRaw) == 0 || strings.TrimSpace(seasonRaw[0]) == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "season_number"}, "Field required", nil)})
		return
	}
	season, err := strconv.Atoi(seasonRaw[0])
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "season_number"}, "Input should be a valid integer", seasonRaw[0])})
		return
	}
	resp, err := a.buildEpisodes(ctx, itemID, season, p.OwnerID())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, resp, "success")
}

type playbackResumeView struct {
	PositionMs    int64   `json:"position_ms"`
	Played        bool    `json:"played"`
	PlayCount     int64   `json:"play_count"`
	DurationMs    int64   `json:"duration_ms"`
	AudioTrack    *string `json:"audio_track"`
	SubtitleTrack *string `json:"subtitle_track"`
	EndedByAdmin  bool    `json:"ended_by_admin"`
}

func (a *App) handlePlaybackResume(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	query := r.URL.Query()
	raw, has := query["media_item_id"]
	if !has || len(raw) == 0 || strings.TrimSpace(raw[0]) == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "media_item_id"}, "Field required", nil)})
		return
	}
	itemID, err := strconv.ParseInt(strings.TrimSpace(raw[0]), 10, 64)
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "media_item_id"}, "Input should be a valid integer", raw[0])})
		return
	}
	parseOptionalInt := func(name string) (int64, bool) {
		values, present := query[name]
		if !present {
			return 0, true
		}
		if len(values) == 0 || strings.TrimSpace(values[0]) == "" {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", name}, "Input should be a valid integer", "")})
			return 0, false
		}
		v, err := strconv.ParseInt(strings.TrimSpace(values[0]), 10, 64)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", name}, "Input should be a valid integer", values[0])})
			return 0, false
		}
		return v, true
	}
	season, ok := parseOptionalInt("season_number")
	if !ok {
		return
	}
	episode, ok := parseOptionalInt("episode_number")
	if !ok {
		return
	}
	if _, _, err := a.visibleItemLibrary(ctx, p, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var position, played, playCount int64
	var audio, subtitle sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms, played, play_count, audio_track, subtitle_track
FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		p.OwnerID(), itemID, season, episode).Scan(&position, &played, &playCount, &audio, &subtitle)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, err)
		return
	}
	var durationMs int64
	runtimeMs, err := a.playbackUnitRuntimeMs(ctx, itemID, season, episode, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if runtimeMs != nil {
		durationMs = *runtimeMs
	}
	writeOK(w, playbackResumeView{
		PositionMs: position, Played: played != 0, PlayCount: playCount, DurationMs: durationMs,
		AudioTrack: nullStr(audio), SubtitleTrack: nullStr(subtitle), EndedByAdmin: false,
	}, "success")
}

// --- decide ---

type videoPlanView struct {
	Action        string  `json:"action"`
	Codec         *string `json:"codec"`
	Height        *int    `json:"height"`
	ToneMap       bool    `json:"tone_map"`
	BitrateCapBps any     `json:"bitrate_cap_bps"`
	BurnSubtitle  any     `json:"burn_subtitle"`
}

type audioPlanView struct {
	Action   string  `json:"action"`
	TrackRef *string `json:"track_ref"`
	Codec    *string `json:"codec"`
	Channels *int    `json:"channels"`
	Downmix  bool    `json:"downmix"`
}

type decideAudioTrackView struct {
	Ref       string  `json:"ref"`
	Codec     string  `json:"codec"`
	Channels  *int    `json:"channels"`
	Language  *string `json:"language"`
	IsDefault bool    `json:"is_default"`
}

type decideSubtitleView struct {
	TrackRef  string  `json:"track_ref"`
	Kind      string  `json:"kind"`
	Language  *string `json:"language"`
	IsDefault bool    `json:"is_default"`
	IsAI      bool    `json:"is_ai"`
	Title     *string `json:"title"`
	IsForced  bool    `json:"is_forced"`
}

type playbackDecisionView struct {
	Outcome          string                 `json:"outcome"`
	Tier             int                    `json:"tier"`
	FileID           int64                  `json:"file_id"`
	Container        string                 `json:"container"`
	Video            videoPlanView          `json:"video"`
	Audio            audioPlanView          `json:"audio"`
	AudioTracks      []decideAudioTrackView `json:"audio_tracks"`
	Subtitles        []decideSubtitleView   `json:"subtitles"`
	DegradedFrom     any                    `json:"degraded_from"`
	Disc             any                    `json:"disc"`
	DiscPlaylist     any                    `json:"disc_playlist"`
	CostHint         any                    `json:"cost_hint"`
	CanSelfEnable    any                    `json:"can_self_enable"`
	SettingNamespace any                    `json:"setting_namespace"`
	SettingKey       any                    `json:"setting_key"`
	Reason           string                 `json:"reason"`
	Suggestion       any                    `json:"suggestion"`
}

func fileHeight(resolution *string) int {
	if resolution == nil {
		return 0
	}
	raw := strings.ToLower(strings.TrimSpace(*resolution))
	raw = strings.TrimSuffix(raw, "p")
	parts := strings.FieldsFunc(raw, func(r rune) bool { return r == 'x' || r == '*' || r == ':' || r == ' ' })
	for i := len(parts) - 1; i >= 0; i-- {
		if n, err := strconv.Atoi(strings.TrimSpace(parts[i])); err == nil && n > 0 {
			return n
		}
	}
	return 0
}

func browserSafeAudioCodec(codec string) bool {
	switch strings.ToLower(strings.TrimSpace(codec)) {
	case "aac", "mp3", "opus":
		return true
	}
	return false
}

func capabilitySupportsAudio(cap map[string]any, codec string) bool {
	if strings.TrimSpace(codec) == "" {
		return false
	}
	if auds, ok := cap["audio"].([]any); ok {
		for _, item := range auds {
			if m, ok := item.(map[string]any); ok {
				if strings.EqualFold(stringVal(m["codec"]), codec) {
					return true
				}
			}
		}
	}
	return false
}

func capabilitySupportsDirect(cap map[string]any, file *streamFile, maxHeight int, cloudBacked bool) bool {
	if v, ok := cap["universal"].(bool); ok && v {
		return true
	}
	if !cloudBacked && strings.EqualFold(filepath.Ext(file.FilePath), ".strm") {
		return true
	}
	// Virtual library files are 115 shares: playback is only a 302 redirect to
	// the CDN, never a local transcode. Cloud-backed virtual files are relayed
	// and transcoded by the server, so they go through the normal checks.
	if !cloudBacked && strings.HasPrefix(filepath.ToSlash(file.FilePath), "/virtual/") {
		return true
	}
	fileCodec := strings.ToLower(derefStr(file.VideoCodec))
	if fileCodec == "" {
		return false
	}
	videoOK := false
	videoMaxHeight := 2160
	if vids, ok := cap["video"].([]any); ok {
		for _, item := range vids {
			if m, ok := item.(map[string]any); ok {
				if codec, _ := m["codec"].(string); strings.EqualFold(codec, fileCodec) {
					videoOK = true
					if mh, ok := jsonArgInt64(m, "max_height"); ok && mh > 0 {
						videoMaxHeight = int(mh)
					}
				}
			}
		}
	}
	if !videoOK {
		return false
	}
	limit := videoMaxHeight
	if maxHeight > 0 && maxHeight < limit {
		limit = maxHeight
	}
	if h := fileHeight(file.Resolution); h > limit {
		return false
	}
	audio := parseAudioStreams(file.AudioRaw)
	if len(audio) > 0 {
		if !capabilitySupportsAudio(cap, audio[0].Codec) {
			return false
		}
	}
	container := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(derefStr(file.Container)), "."))
	containerOK := container == "mp4" || container == "m4v" || container == "mov"
	if !containerOK {
		if containers, ok := cap["containers"].([]any); ok {
			for _, c := range containers {
				if s, ok := c.(string); ok && strings.EqualFold(strings.TrimPrefix(s, "."), container) {
					containerOK = true
					break
				}
			}
		}
	}
	return containerOK
}

// capabilitySupportsCloudVideoCopy reports whether a cloud-backed video can be
// remuxed (video copy) without re-encoding for this client and height limit.
func capabilitySupportsCloudVideoCopy(cap map[string]any, file *streamFile, maxHeight int) bool {
	if file == nil {
		return false
	}
	fileCodec := strings.ToLower(derefStr(file.VideoCodec))
	if fileCodec == "" {
		return false
	}
	videoOK := false
	videoMaxHeight := 2160
	if vids, ok := cap["video"].([]any); ok {
		for _, item := range vids {
			if m, ok := item.(map[string]any); ok {
				if codec, _ := m["codec"].(string); strings.EqualFold(codec, fileCodec) {
					videoOK = true
					if mh, ok := jsonArgInt64(m, "max_height"); ok && mh > 0 {
						videoMaxHeight = int(mh)
					}
				}
			}
		}
	}
	if !videoOK {
		return false
	}
	limit := videoMaxHeight
	if maxHeight > 0 && maxHeight < limit {
		limit = maxHeight
	}
	if h := fileHeight(file.Resolution); h > limit {
		return false
	}
	return true
}

// buildCloudDirectDecision serves the original cloud file bytes through the
// local range relay without any ffmpeg remux or transcode.
func buildCloudDirectDecision(file *streamFile, universal bool) playbackDecisionView {
	plan := buildDirectDecision(file, universal)
	plan.Reason = "云盘原文件直连播放（不转码）"
	return plan
}

// buildCloudRemuxDecision keeps the original video bitstream for cloud-backed
// playback and only transcodes audio when the browser cannot decode it.
func buildCloudRemuxDecision(file *streamFile, cap map[string]any) playbackDecisionView {
	audioStreams := parseAudioStreams(file.AudioRaw)
	subStreams := parseSubtitleStreams(file.SubtitleRaw)
	audioTracks := make([]decideAudioTrackView, 0, len(audioStreams))
	for i, au := range audioStreams {
		audioTracks = append(audioTracks, decideAudioTrackView{
			Ref: fmt.Sprintf("embedded:%d", i), Codec: au.Codec, Channels: au.Channels,
			Language: au.Language, IsDefault: au.Default,
		})
	}
	subtitles := make([]decideSubtitleView, 0, len(subStreams))
	for i, su := range subStreams {
		kind := "vtt"
		if su.External {
			kind = "external"
		}
		subtitles = append(subtitles, decideSubtitleView{
			TrackRef: fmt.Sprintf("embedded:%d", i), Kind: kind, Language: su.Language,
			IsDefault: su.Default, IsAI: false, Title: su.Title, IsForced: su.Forced,
		})
	}
	audioAction := "copy"
	audioDownmix := false
	var audioCodec *string
	var audioChannels *int
	var audioTrackRef *string
	audioReason := "无音轨"
	if len(audioStreams) > 0 {
		c := strings.ToLower(audioStreams[0].Codec)
		ch := 2
		if audioStreams[0].Channels != nil {
			ch = *audioStreams[0].Channels
		}
		audioTrackRef = strPtrOrNil("embedded:0")
		if browserSafeAudioCodec(c) || capabilitySupportsAudio(cap, c) {
			audioCodec = &c
			audioChannels = &ch
			audioReason = "音轨 " + strings.ToUpper(c) + " 可直通"
		} else {
			audioAction = "transcode"
			out := "aac"
			outCh := ch
			if outCh > 2 {
				outCh = 2
				audioDownmix = true
			}
			audioCodec = &out
			audioChannels = &outCh
			audioReason = "音轨 " + strings.ToUpper(c) + " 浏览器不支持，转为 AAC"
		}
	}
	tier := 1
	if audioAction == "transcode" {
		tier = 2
	}
	return playbackDecisionView{
		Outcome: "plan", Tier: tier, FileID: file.ID, Container: "hls-fmp4",
		Video:       videoPlanView{Action: "copy", Codec: file.VideoCodec, Height: nil, ToneMap: false, BitrateCapBps: nil, BurnSubtitle: nil},
		Audio:       audioPlanView{Action: audioAction, TrackRef: audioTrackRef, Codec: audioCodec, Channels: audioChannels, Downmix: audioDownmix},
		AudioTracks: audioTracks, Subtitles: subtitles,
		DegradedFrom: nil, Disc: nil, DiscPlaylist: nil, CostHint: nil, CanSelfEnable: nil,
		SettingNamespace: nil, SettingKey: nil,
		Reason: "云盘原画质：视频编码 " + strings.ToUpper(derefStr(file.VideoCodec)) + " 直通；" + audioReason, Suggestion: nil,
	}
}

func buildDirectDecision(file *streamFile, universal bool) playbackDecisionView {
	audioStreams := parseAudioStreams(file.AudioRaw)
	subStreams := parseSubtitleStreams(file.SubtitleRaw)
	audioTracks := make([]decideAudioTrackView, 0, len(audioStreams))
	for i, au := range audioStreams {
		audioTracks = append(audioTracks, decideAudioTrackView{
			Ref: fmt.Sprintf("embedded:%d", i), Codec: au.Codec, Channels: au.Channels,
			Language: au.Language, IsDefault: au.Default,
		})
	}
	subtitles := make([]decideSubtitleView, 0, len(subStreams))
	for i, su := range subStreams {
		kind := "vtt"
		if su.External {
			kind = "external"
		}
		subtitles = append(subtitles, decideSubtitleView{
			TrackRef: fmt.Sprintf("embedded:%d", i), Kind: kind, Language: su.Language,
			IsDefault: su.Default, IsAI: false, Title: su.Title, IsForced: su.Forced,
		})
	}
	var videoCodec *string
	if !universal {
		videoCodec = file.VideoCodec
	}
	var audioCodec *string
	var audioChannels *int
	var audioTrackRef *string
	if len(audioStreams) > 0 {
		c := audioStreams[0].Codec
		audioCodec = &c
		ch := 2
		if audioStreams[0].Channels != nil {
			ch = *audioStreams[0].Channels
		}
		audioChannels = &ch
		audioTrackRef = strPtrOrNil("embedded:0")
	}
	container := "mp4"
	reason := "播放器自述具备完整解码能力，原文件直连播放"
	if !universal {
		vc := strings.ToUpper(derefStr(file.VideoCodec))
		ac := strings.ToUpper(derefStr(audioCodec))
		reason = fmt.Sprintf("视频编码 %s 可直通；音轨 %s 可直通", vc, ac)
	}
	return playbackDecisionView{
		Outcome: "plan", Tier: 0, FileID: file.ID, Container: container,
		Video:       videoPlanView{Action: "copy", Codec: videoCodec, Height: nil, ToneMap: false, BitrateCapBps: nil, BurnSubtitle: nil},
		Audio:       audioPlanView{Action: "copy", TrackRef: audioTrackRef, Codec: audioCodec, Channels: audioChannels, Downmix: false},
		AudioTracks: audioTracks, Subtitles: subtitles,
		DegradedFrom: nil, Disc: nil, DiscPlaylist: nil, CostHint: nil, CanSelfEnable: nil,
		SettingNamespace: nil, SettingKey: nil, Reason: reason, Suggestion: nil,
	}
}

// buildTranscodeDecision returns the tier-3 hardware transcode plan the Python
// reference produces when the client cannot direct-play the fixture.
func buildTranscodeDecision(file *streamFile, cap map[string]any, maxHeight int, cloudBacked bool) playbackDecisionView {
	audioStreams := parseAudioStreams(file.AudioRaw)
	subStreams := parseSubtitleStreams(file.SubtitleRaw)
	audioTracks := make([]decideAudioTrackView, 0, len(audioStreams))
	for i, au := range audioStreams {
		audioTracks = append(audioTracks, decideAudioTrackView{
			Ref: fmt.Sprintf("embedded:%d", i), Codec: au.Codec, Channels: au.Channels,
			Language: au.Language, IsDefault: au.Default,
		})
	}
	subtitles := make([]decideSubtitleView, 0, len(subStreams))
	for i, su := range subStreams {
		kind := "vtt"
		if su.External {
			kind = "external"
		}
		subtitles = append(subtitles, decideSubtitleView{
			TrackRef: fmt.Sprintf("embedded:%d", i), Kind: kind, Language: su.Language,
			IsDefault: su.Default, IsAI: false, Title: su.Title, IsForced: su.Forced,
		})
	}
	height := fileHeight(file.Resolution)
	if height <= 0 || height > 1080 {
		height = 1080
	}
	if maxHeight > 0 && maxHeight < height && maxHeight >= 240 {
		height = maxHeight
	}
	videoReason := "视频编码 " + strings.ToUpper(derefStr(file.VideoCodec)) + " 浏览器不支持"
	sourceHeight := fileHeight(file.Resolution)
	if maxHeight > 0 && sourceHeight > maxHeight {
		videoReason = fmt.Sprintf("按所选画质上限 %dp 转码（源为 %s）", maxHeight, derefStr(file.Resolution))
	} else if sourceHeight > 0 {
		deviceMax := 0
		if vids, ok := cap["video"].([]any); ok {
			for _, item := range vids {
				if m, ok := item.(map[string]any); ok {
					if strings.EqualFold(derefStr(file.VideoCodec), stringVal(m["codec"])) {
						if mh, ok := jsonArgInt64(m, "max_height"); ok && mh > 0 {
							deviceMax = int(mh)
						}
					}
				}
			}
		}
		if deviceMax > 0 && sourceHeight > deviceMax {
			videoReason = fmt.Sprintf("%s 超出设备可解码的分辨率，已降分辨率", derefStr(file.Resolution))
		} else if capabilitySupportsDirect(cap, file, 0, cloudBacked) {
			videoReason = "视频编码 " + strings.ToUpper(derefStr(file.VideoCodec)) + " 可直通"
		}
	}
	audioAction := "copy"
	audioDownmix := false
	var audioCodec *string
	var audioChannels *int
	var audioTrackRef *string
	audioReason := "无音轨"
	if len(audioStreams) > 0 {
		c := strings.ToLower(audioStreams[0].Codec)
		ch := 2
		if audioStreams[0].Channels != nil {
			ch = *audioStreams[0].Channels
		}
		audioTrackRef = strPtrOrNil("embedded:0")
		if browserSafeAudioCodec(c) || capabilitySupportsAudio(cap, c) {
			audioCodec = &c
			audioChannels = &ch
			audioReason = "音轨 " + strings.ToUpper(c) + " 可直通"
		} else {
			audioAction = "transcode"
			out := "aac"
			outCh := ch
			if outCh > 2 {
				outCh = 2
				audioDownmix = true
			}
			audioCodec = &out
			audioChannels = &outCh
			audioReason = "音轨 " + strings.ToUpper(c) + " 浏览器不支持，转为 AAC"
		}
	}
	videoCodec := strPtrOrNil("h264")
	return playbackDecisionView{
		Outcome: "plan", Tier: 3, FileID: file.ID, Container: "hls-fmp4",
		Video:       videoPlanView{Action: "transcode", Codec: videoCodec, Height: &height, ToneMap: derefStr(file.HDR) != "", BitrateCapBps: nil, BurnSubtitle: nil},
		Audio:       audioPlanView{Action: audioAction, TrackRef: audioTrackRef, Codec: audioCodec, Channels: audioChannels, Downmix: audioDownmix},
		AudioTracks: audioTracks, Subtitles: subtitles,
		DegradedFrom: nil, Disc: nil, DiscPlaylist: nil, CostHint: nil, CanSelfEnable: nil,
		SettingNamespace: nil, SettingKey: nil,
		Reason: videoReason + "；" + audioReason, Suggestion: nil,
	}
}

func stringVal(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func (a *App) handlePlaybackDecide(w http.ResponseWriter, r *http.Request) {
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
	capRaw, hasCap := obj["capability"]
	if !hasCap {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "capability"}, "Field required", obj)})
		return
	}
	capObj, ok := capRaw.(map[string]any)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("model_attributes_type", []string{"body", "capability"}, "Input should be a valid dictionary or object to extract fields from", capRaw)})
		return
	}
	fileID, hasFile := jsonArgInt64(obj, "file_id")
	itemID, hasItem := jsonArgInt64(obj, "media_item_id")
	if p.Share != nil {
		if err := a.assertSharePlaybackPayload(ctx, p.Share, fileID, hasFile, itemID, hasItem); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	if !hasFile && !hasItem {
		writeAppError(w, r, locale, apperr.BadRequest("errors.playback.fileOrItemRequired", nil))
		return
	}
	var file *streamFile
	if hasFile {
		file, err = a.loadStreamFile(ctx, fileID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if file == nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
			return
		}
	} else {
		season, _ := jsonArgInt64(obj, "season_number")
		episode, _ := jsonArgInt64(obj, "episode_number")
		_, hasSeason := obj["season_number"]
		file, err = a.findFileForItem(ctx, itemID, season, episode, hasSeason)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if file == nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
			return
		}
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !visible[file.LibraryID] {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
		return
	}
	universal, _ := capObj["universal"].(bool)
	maxHeight := 0
	if mh, ok := jsonArgInt64(obj, "max_height"); ok && mh > 0 {
		maxHeight = int(mh)
	}
	file = a.probeSharePlaybackFile(ctx, file, r.UserAgent())
	shareBacked, err := a.shareBackedFile(ctx, file.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	cloudBacked, err := a.cloudBackedFile(ctx, file.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if cloudBacked {
		cloudInfo, cerr := a.Library.CloudFileByLibraryFile(ctx, file.ID)
		if cerr != nil {
			writeAppError(w, r, locale, cerr)
			return
		}
		file = a.probeCloudPlaybackFile(ctx, file, cloudInfo)
	}
	if cloudBacked {
		// Quark files are served as the original bytes through the local relay
		// (no ffmpeg remux/transcode) unless the client already failed direct
		// playback and asks to step down.
		if !playbackFailedTiers(obj)[0] {
			writeOK(w, buildCloudDirectDecision(file, universal), "success")
			return
		}
		if capabilitySupportsCloudVideoCopy(capObj, file, maxHeight) {
			writeOK(w, buildCloudRemuxDecision(file, capObj), "success")
			return
		}
		writeOK(w, buildTranscodeDecision(file, capObj, maxHeight, cloudBacked), "success")
		return
	}
	if !shareBacked && !capabilitySupportsDirect(capObj, file, maxHeight, cloudBacked) {
		writeOK(w, buildTranscodeDecision(file, capObj, maxHeight, cloudBacked), "success")
		return
	}
	plan := buildDirectDecision(file, universal)
	writeOK(w, plan, "success")
}

func playbackFailedTiers(obj map[string]any) map[int64]bool {
	failed := map[int64]bool{}
	if arr, ok := obj["failed_tiers"].([]any); ok {
		for _, v := range arr {
			if n, ok := jsonArgInt64(map[string]any{"v": v}, "v"); ok {
				failed[n] = true
			}
		}
	}
	return failed
}

type playbackStateView struct {
	PositionMs    int64   `json:"position_ms"`
	Played        bool    `json:"played"`
	PlayCount     int     `json:"play_count"`
	DurationMs    *int64  `json:"duration_ms"`
	AudioTrack    *string `json:"audio_track"`
	SubtitleTrack *string `json:"subtitle_track"`
	EndedByAdmin  bool    `json:"ended_by_admin"`
}

type playbackSourceView struct {
	Container  *string  `json:"container"`
	Resolution *string  `json:"resolution"`
	VideoCodec *string  `json:"video_codec"`
	HDR        *string  `json:"hdr"`
	BitRate    *int     `json:"bit_rate"`
	FrameRate  *float64 `json:"frame_rate"`
	SizeBytes  int64    `json:"size_bytes"`
	OnDrive    bool     `json:"on_drive"`
}

type playbackAutoSkipView struct {
	Enabled bool `json:"enabled"`
	Intro   bool `json:"intro"`
}

type playbackSessionView struct {
	Decision            playbackDecisionView  `json:"decision"`
	SessionID           *string               `json:"session_id"`
	StreamURL           *string               `json:"stream_url"`
	ProgressiveSegments bool                  `json:"progressive_segments"`
	StartMs             int64                 `json:"start_ms"`
	Timeline            string                `json:"timeline"`
	SubtitleURLs        []string              `json:"subtitle_urls"`
	MasterURL           *string               `json:"master_url"`
	HWBackend           *string               `json:"hw_backend"`
	Watch               *playbackStateView    `json:"watch"`
	Source              *playbackSourceView   `json:"source"`
	Chapters            []any                 `json:"chapters"`
	Segments            []any                 `json:"segments"`
	AutoSkip            *playbackAutoSkipView `json:"auto_skip"`
	MatroskaCues        any                   `json:"matroska_cues"`
}

func (a *App) handlePlaybackSession(w http.ResponseWriter, r *http.Request) {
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
	capRaw, hasCap := obj["capability"]
	if !hasCap {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "capability"}, "Field required", obj)})
		return
	}
	capObj, ok := capRaw.(map[string]any)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("model_attributes_type", []string{"body", "capability"}, "Input should be a valid dictionary or object to extract fields from", capRaw)})
		return
	}
	fileID, hasFile := jsonArgInt64(obj, "file_id")
	itemID, hasItem := jsonArgInt64(obj, "media_item_id")
	if p.Share != nil {
		if err := a.assertSharePlaybackPayload(ctx, p.Share, fileID, hasFile, itemID, hasItem); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	if !hasFile && !hasItem {
		writeAppError(w, r, locale, apperr.BadRequest("errors.playback.fileOrItemRequired", nil))
		return
	}
	seasonArg, hasSeasonKey := jsonArgInt64(obj, "season_number")
	episodeArg, _ := jsonArgInt64(obj, "episode_number")
	var file *streamFile
	if hasFile {
		file, err = a.loadStreamFile(ctx, fileID)
	} else {
		file, err = a.findFileForItem(ctx, itemID, seasonArg, episodeArg, hasSeasonKey)
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if file == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
		return
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !visible[file.LibraryID] {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
		return
	}
	universal, _ := capObj["universal"].(bool)
	maxHeight := 0
	if mh, ok := jsonArgInt64(obj, "max_height"); ok && mh > 0 {
		maxHeight = int(mh)
	}
	_, hasMaxHeightKey := obj["max_height"]
	var downlinkBps *int64
	if v, ok := jsonArgInt64(obj, "downlink_bps"); ok {
		downlinkBps = &v
	}
	attemptID := ""
	if s, ok := obj["attempt_id"].(string); ok {
		attemptID = s
	}
	var rawDeviceID *string
	if s, ok := obj["device_id"].(string); ok {
		rawDeviceID = &s
	}
	webDeviceID := playbackWebDeviceID(p, rawDeviceID)
	failedTiers := playbackFailedTiers(obj)
	file = a.probeSharePlaybackFile(ctx, file, r.UserAgent())
	shareBacked, err := a.shareBackedFile(ctx, file.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	cloudBacked, err := a.cloudBackedFile(ctx, file.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var cloudInfo *library.CloudFileRecord
	if cloudBacked {
		var cerr error
		cloudInfo, cerr = a.Library.CloudFileByLibraryFile(ctx, file.ID)
		if cerr != nil {
			writeAppError(w, r, locale, cerr)
			return
		}
		if cloudInfo != nil && cloudInfo.State != library.CloudStateReady {
			view, verr := a.Library.CloudFileViewByID(ctx, cloudInfo.ID)
			if verr != nil {
				writeAppError(w, r, locale, verr)
				return
			}
			writeAppError(w, r, locale, &apperr.Error{
				Status: http.StatusConflict, Code: "CLOUD_NOT_READY",
				MessageKey: "errors.cloud.notReady",
				Details:    map[string]any{"file_id": file.ID, "cloud_file": view},
			})
			return
		}
		file = a.probeCloudPlaybackFile(ctx, file, cloudInfo)
	}
	var decision playbackDecisionView
	if cloudBacked {
		if !failedTiers[0] {
			decision = buildCloudDirectDecision(file, universal)
		} else if capabilitySupportsCloudVideoCopy(capObj, file, maxHeight) {
			decision = buildCloudRemuxDecision(file, capObj)
		} else {
			decision = buildTranscodeDecision(file, capObj, maxHeight, cloudBacked)
		}
	} else if shareBacked || capabilitySupportsDirect(capObj, file, maxHeight, cloudBacked) {
		decision = buildDirectDecision(file, universal)
	} else {
		decision = buildTranscodeDecision(file, capObj, maxHeight, cloudBacked)
	}
	var watch *playbackStateView
	var startMs int64
	if hasItem {
		wv := playbackStateView{}
		var pos, played, playCount int64
		var audioTrack, subtitleTrack sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms, played, play_count, audio_track, subtitle_track
FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			p.OwnerID(), itemID, seasonArg, episodeArg).Scan(&pos, &played, &playCount, &audioTrack, &subtitleTrack)
		if err == nil {
			wv.PositionMs = pos
			wv.Played = played != 0
			wv.PlayCount = int(playCount)
			wv.AudioTrack = nullStr(audioTrack)
			wv.SubtitleTrack = nullStr(subtitleTrack)
			startMs = pos
		}
		if file.DurationSeconds != nil {
			d := int64(*file.DurationSeconds) * 1000
			wv.DurationMs = &d
		}
		watch = &wv
	}
	if v, ok := jsonArgInt64(obj, "start_ms"); ok {
		startMs = v
	}
	resolvedStartMs := startMs
	var streamURL *string
	var masterURL *string
	var sessionID *string
	var hwBackend *string
	var progressive bool
	var timeline = "session"
	subtitleURLs := []string{}
	source := &playbackSourceView{
		Container: file.Container, Resolution: file.Resolution, VideoCodec: file.VideoCodec,
		HDR: file.HDR, BitRate: file.BitRate, FrameRate: file.FrameRate,
		SizeBytes: file.SizeBytes, OnDrive: !file.LocalBytes,
	}
	writeRejected := func() {
		writeOK(w, playbackSessionView{
			Decision: decision, SessionID: nil, StreamURL: nil,
			ProgressiveSegments: false, StartMs: resolvedStartMs, Timeline: timeline,
			SubtitleURLs: []string{}, MasterURL: nil, HWBackend: nil,
			Watch: watch, Source: nil, Chapters: []any{}, Segments: []any{},
			AutoSkip: &playbackAutoSkipView{Enabled: true, Intro: false}, MatroskaCues: nil,
		}, "success")
	}
	if decision.Tier > 0 && failedTiers[3] {
		policy, perr := a.loadPlaybackPolicy(ctx)
		if perr != nil {
			writeAppError(w, r, locale, perr)
			return
		}
		if !policy.SoftwareTranscodeEnabled {
			decision.Outcome = "rejected"
			decision.Reason = "硬件转码不可用，且未启用软件转码"
			decision.CanSelfEnable = true
			decision.SettingNamespace = playbackPolicyNamespace
			decision.SettingKey = "software_transcode_enabled"
			writeRejected()
			return
		}
	}
	if decision.Tier == 0 {
		exp := time.Now().Unix() + streamTokenTTL
		token, terr := a.signPlaybackStreamToken(ctx, p, file.ID, exp)
		if terr != nil {
			writeAppError(w, r, locale, terr)
			return
		}
		u := fmt.Sprintf("/api/v1/playback/files/%d/stream?token=%s", file.ID, token)
		streamURL = &u
		for _, su := range decision.Subtitles {
			subtitleURLs = append(subtitleURLs, fmt.Sprintf("/api/v1/playback/files/%d/subtitles?track=%s&token=%s",
				file.ID, quotePython(su.TrackRef), token))
		}
	} else if decision.Outcome == "plan" {
		// Release same-file / same-device stale sessions before final backend selection.
		replaced := a.stopForFile(file.ID, p.OwnerID())
		if p.Device != nil && p.Device.Kind != "" {
			switch p.Device.Kind {
			case "ios", "tvos", "android", "androidtv":
				replaced += a.stopStaleForDevice(webDeviceID, file.ID)
			}
		}
		_ = replaced
		var disc *discSource
		if isDiscContainer(derefStr(file.Container)) {
			disc = discSourceForFile(file)
			if disc == nil {
				key := "errors.playback.playlistUnreadable"
				if strings.EqualFold(derefStr(file.Container), "iso") {
					key = "errors.playback.isoUnreadable"
				}
				writeAppError(w, r, locale, apperr.NotFound(key, nil))
				return
			}
		}
		duration := 0.0
		if disc != nil && disc.Image != "" {
			duration = disc.durationSeconds()
		} else if file.DurationSeconds != nil && *file.DurationSeconds > 0 {
			duration = float64(*file.DurationSeconds)
		}
		var keyframes []float64
		if cloudBacked && decision.Video.Action == "copy" && duration > 0 {
			period := a.probeCloudKeyframePeriod(ctx, cloudInfo)
			if period <= 0 {
				period = 4.0
			}
			for i := 1; ; i++ {
				t := float64(i) * period
				if t >= duration {
					break
				}
				keyframes = append(keyframes, t)
			}
		}
		basePlan := buildSessionPlanWithDuration(decision, file, duration, keyframes)
		localBackends := a.availableLocalBackends()
		remoteAvailable := false
		available := append([]string{}, localBackends...)
		if a.workers != nil {
			discFlag := disc != nil
			segmentType := segmentTypeForPlan(basePlan)
			strictRemote := a.workers.remoteBackendsAvailable(segmentType, discFlag, true)
			if len(strictRemote) > 0 {
				remoteAvailable = true
				for _, b := range remoteBackendsPriority {
					if !containsStr(available, b) && containsStr(strictRemote, b) {
						available = append(available, b)
					}
				}
			}
			if localShouldUsePlaceholder(file) && !remoteAvailable {
				localBackends = nil
				available = nil
			}
			// The decision stage takes an optimistic view: any online worker with the
			// backend counts, matching Python's remote_backends_available(strict=False).
			if !remoteAvailable {
				nonStrict := a.workers.remoteBackendsAvailable(segmentType, discFlag, false)
				if len(nonStrict) > 0 {
					remoteAvailable = true
					for _, b := range remoteBackendsPriority {
						if !containsStr(available, b) && containsStr(nonStrict, b) {
							available = append(available, b)
						}
					}
				}
			}
		}
		selection := a.selectExecutionBackend(basePlan, localBackends, available, remoteAvailable, disc != nil)
		if localShouldUsePlaceholder(file) && !selection.UseRemote {
			selection.Backend = ""
		}
		h264Decision := decision
		hevcChosen := false
		if selection.Backend != "" {
			preferred := a.preferHevcOutput(decision, capObj, selection.Backend, selection.UseRemote)
			if derefStr(preferred.Video.Codec) != derefStr(decision.Video.Codec) {
				decision = preferred
				hevcChosen = true
			}
		}
		if !hasMaxHeightKey {
			decision = adaptToDownlink(decision, downlinkBps, locale)
		}
		if hevcChosen && !strings.EqualFold(derefStr(decision.Video.Codec), "hevc") {
			hevcChosen = false
		}
		if decision.Outcome != "plan" {
			writeRejected()
			return
		}
		hwUsed := ""
		if selection.Backend != "" && decision.Video.Action == "transcode" {
			planForHW := buildSessionPlanWithDuration(decision, file, duration, keyframes)
			hwUsed = effectiveHWBackend(planForHW, selection.Backend, nil)
			if hwUsed == "" && selection.UseRemote {
				hwUsed = selection.Backend
			}
		}
		if caveat := dolbyVisionCaveatFor(decision, file, hwUsed, selection.UseRemote, locale); caveat != "" {
			separator := i18n.T(locale, "common.list.issueSeparator", nil)
			if separator == "" || separator == "common.list.issueSeparator" {
				separator = "；"
			}
			if strings.TrimSpace(decision.Reason) == "" {
				decision.Reason = caveat
			} else {
				decision.Reason = decision.Reason + separator + caveat
			}
		}
		remoteBaseURL := ""
		if selection.UseRemote {
			if cfg, cerr := a.loadRemoteTranscodeConfig(ctx); cerr == nil {
				remoteBaseURL = cfg.baseURL
			}
		}
		policy, perr := a.loadPlaybackPolicy(ctx)
		if perr != nil {
			writeAppError(w, r, locale, perr)
			return
		}
		maxTranscode := 3
		if selection.Backend == "" {
			maxTranscode = max(1, min(4, runtimeNumCPU()/4))
		}
		var sourceConcat *string
		if disc != nil {
			cl := disc.concatList()
			sourceConcat = &cl
		}
		makePlan := func(dec playbackDecisionView) *sessionPlan {
			if duration > 0 {
				return buildSessionPlanWithDuration(dec, file, duration, keyframes)
			}
			return nil
		}
		startWith := func(dec playbackDecisionView) (*transcodeSession, error) {
			opts := sessionStartOptions{
				SegmentPlan: makePlan(dec), HWBackend: selection.Backend,
				UseRemote: selection.UseRemote, RemoteBaseURL: remoteBaseURL,
				DisplayName: filepath.Base(file.FilePath), DeviceID: webDeviceID,
				AttemptID: attemptID, SourceConcat: sourceConcat,
				MaxTranscode: maxTranscode, MaxRemux: 4,
				Cache: policy.TranscodeCacheEnabled,
			}
			return a.startTranscodeSession(ctx, p.OwnerID(), file, dec, resolvedStartMs, opts)
		}
		sess, terr := startWith(decision)
		if terr != nil && hevcChosen {
			var startErr *sessionStartError
			if errors.As(terr, &startErr) {
				decision = h264Decision
				if !hasMaxHeightKey {
					decision = adaptToDownlink(decision, downlinkBps, locale)
				}
				sess, terr = startWith(decision)
			}
		}
		if terr != nil {
			writeAppError(w, r, locale, sessionErrorToAppError(terr))
			return
		}
		sid := sess.ID
		sessionID = &sid
		exp := time.Now().Unix() + streamTokenTTL
		token, terr := a.signPlaybackSessionToken(ctx, p, file.ID, sess.ID, exp)
		if terr != nil {
			writeAppError(w, r, locale, terr)
			return
		}
		u := fmt.Sprintf("/api/v1/playback/sessions/%s/index.m3u8?token=%s", sess.ID, token)
		streamURL = &u
		hasPlan := sess.plan != nil && sess.plan.hasSegmentPlan()
		hasSegmentPlan := sess.plan != nil && sess.plan.hasSegmentPlan()
		if hasSegmentPlan {
			m := fmt.Sprintf("/api/v1/playback/sessions/%s/master.m3u8?token=%s", sess.ID, token)
			masterURL = &m
			timeline = "file"
		}
		progressive = sess.Progressive
		responseStartMs := startMs
		if hasPlan {
			responseStartMs = resolvedStartMs
		}
		if hasSegmentPlan && sess.Progressive && resolvedStartMs > 0 {
			nativeHLS, _ := capObj["native_hls"].(bool)
			mse := stringVal(capObj["mse"])
			if mse == "" {
				mse = "full"
			}
			if nativeHLS && mse == "none" {
				idx := sess.plan.segmentFor(float64(resolvedStartMs) / 1000)
				responseStartMs = int64(sess.plan.Boundaries[idx] * 1000)
			}
		}
		startMs = responseStartMs
		if hwUsed != "" {
			hw := hwUsed
			hwBackend = &hw
		}
		fileToken, ferr := a.signPlaybackStreamToken(ctx, p, file.ID, exp)
		if ferr != nil {
			writeAppError(w, r, locale, ferr)
			return
		}
		for _, su := range decision.Subtitles {
			subtitleURLs = append(subtitleURLs, fmt.Sprintf("/api/v1/playback/files/%d/subtitles?track=%s&token=%s",
				file.ID, quotePython(su.TrackRef), fileToken))
		}
	}
	writeOK(w, playbackSessionView{
		Decision: decision, SessionID: sessionID, StreamURL: streamURL,
		ProgressiveSegments: progressive, StartMs: startMs, Timeline: timeline,
		SubtitleURLs: subtitleURLs, MasterURL: masterURL, HWBackend: hwBackend,
		Watch: watch, Source: source, Chapters: []any{}, Segments: []any{},
		AutoSkip: &playbackAutoSkipView{Enabled: true, Intro: false}, MatroskaCues: nil,
	}, "success")
}

// --- signed stream tokens ---

type streamTokenPayload struct {
	M   int64  `json:"m"`
	F   int64  `json:"f"`
	S   any    `json:"s"`
	Exp int64  `json:"exp"`
	X   int    `json:"x"`
	D   string `json:"d,omitempty"`
	Sh  *int64 `json:"sh,omitempty"`
}

const streamTokenTTL = 12 * 3600

func streamTokenMAC(secret, payload string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(payload))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (a *App) signStreamToken(ctx context.Context, ownerID, fileID int64, exp int64) (string, error) {
	return a.signStreamTokenGrant(ctx, ownerID, nil, fileID, exp)
}

func (a *App) signStreamTokenGrant(ctx context.Context, ownerID int64, shareID *int64, fileID int64, exp int64) (string, error) {
	return a.signTokenPayload(ctx, streamTokenPayload{M: ownerID, F: fileID, S: nil, Exp: exp, X: 1, Sh: shareID})
}

func (a *App) signSessionToken(ctx context.Context, ownerID, fileID int64, sessionID string, exp int64) (string, error) {
	return a.signSessionTokenGrant(ctx, ownerID, nil, fileID, sessionID, exp)
}

func (a *App) signSessionTokenGrant(ctx context.Context, ownerID int64, shareID *int64, fileID int64, sessionID string, exp int64) (string, error) {
	return a.signTokenPayload(ctx, streamTokenPayload{M: ownerID, F: fileID, S: sessionID, Exp: exp, X: 1, Sh: shareID})
}

func shareTokenExpiry(p *auth.Principal, exp int64) int64 {
	if p == nil || p.Share == nil {
		return exp
	}
	shareExp := p.Share.ExpiresAt.Unix()
	if min := time.Now().Unix() + 1; shareExp < min {
		shareExp = min
	}
	if shareExp < exp {
		return shareExp
	}
	return exp
}

func (a *App) signPlaybackStreamToken(ctx context.Context, p *auth.Principal, fileID int64, exp int64) (string, error) {
	var shareID *int64
	if p != nil && p.Share != nil {
		id := p.Share.ID
		shareID = &id
	}
	return a.signStreamTokenGrant(ctx, p.OwnerID(), shareID, fileID, shareTokenExpiry(p, exp))
}

func (a *App) signPlaybackSessionToken(ctx context.Context, p *auth.Principal, fileID int64, sessionID string, exp int64) (string, error) {
	var shareID *int64
	if p != nil && p.Share != nil {
		id := p.Share.ID
		shareID = &id
	}
	return a.signSessionTokenGrant(ctx, p.OwnerID(), shareID, fileID, sessionID, shareTokenExpiry(p, exp))
}

func (a *App) signTokenPayload(ctx context.Context, payload streamTokenPayload) (string, error) {
	secret, err := a.Auth.GetSessionSecret(ctx)
	if err != nil {
		return "", err
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	encoded := base64.RawURLEncoding.EncodeToString(raw)
	return encoded + "." + streamTokenMAC(secret, encoded), nil
}

func (a *App) signJfSessionToken(ctx context.Context, ownerID, fileID int64, sessionID, deviceID string, exp int64) (string, error) {
	return a.signTokenPayload(ctx, streamTokenPayload{M: ownerID, F: fileID, S: sessionID, Exp: exp, X: 1, D: deviceID})
}

func (p *streamTokenPayload) sessionID() string {
	s, _ := p.S.(string)
	return s
}

func (a *App) verifyStreamToken(ctx context.Context, token string) (*streamTokenPayload, bool) {
	encoded, sig, ok := strings.Cut(token, ".")
	if !ok {
		return nil, false
	}
	secret, err := a.Auth.GetSessionSecret(ctx)
	if err != nil {
		return nil, false
	}
	expected := streamTokenMAC(secret, encoded)
	if !hmac.Equal([]byte(sig), []byte(expected)) {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return nil, false
	}
	var payload streamTokenPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		return nil, false
	}
	if payload.Exp <= time.Now().Unix() {
		return nil, false
	}
	if payload.Sh != nil {
		row, err := a.Library.ShareByID(ctx, *payload.Sh)
		if err != nil || row == nil || row.RevokedAt != nil || !row.ExpiresAt.After(time.Now()) {
			return nil, false
		}
	}
	return &payload, true
}

type externalSubtitleView struct {
	Track    string  `json:"track"`
	Label    string  `json:"label"`
	Language *string `json:"language"`
	Format   string  `json:"format"`
	URL      string  `json:"url"`
}

type externalLinkView struct {
	FileID     int64                  `json:"file_id"`
	StreamURL  string                 `json:"stream_url"`
	Subtitles  []externalSubtitleView `json:"subtitles"`
	Title      string                 `json:"title"`
	FileName   string                 `json:"file_name"`
	Container  string                 `json:"container"`
	StartMs    int64                  `json:"start_ms"`
	DurationMs int64                  `json:"duration_ms"`
	ExpiresAt  string                 `json:"expires_at"`
}

func (a *App) handleExternalLink(w http.ResponseWriter, r *http.Request) {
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
	fileID, hasFile := jsonArgInt64(obj, "file_id")
	itemID, hasItem := jsonArgInt64(obj, "media_item_id")
	if !hasFile && !hasItem {
		writeAppError(w, r, locale, apperr.BadRequest("errors.playback.fileOrItemRequired", nil))
		return
	}
	seasonArg, _ := jsonArgInt64(obj, "season_number")
	episodeArg, _ := jsonArgInt64(obj, "episode_number")
	if hasItem {
		unitFile, uerr := a.findFileForItem(ctx, itemID, seasonArg, episodeArg, true)
		if uerr != nil {
			writeAppError(w, r, locale, uerr)
			return
		}
		if unitFile == nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.noPlayableFile", nil))
			return
		}
	}
	var file *streamFile
	if hasFile {
		file, err = a.loadStreamFile(ctx, fileID)
	} else {
		file, err = a.findFileForItem(ctx, itemID, seasonArg, episodeArg, true)
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if file == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	if hasItem && hasFile {
		if file.MediaItemID != itemID || int64(file.SeasonNumber) != seasonArg || int64(file.EpisodeNumber) != episodeArg {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
			return
		}
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !visible[file.LibraryID] {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileNotFound", nil))
		return
	}
	exp := time.Now().Unix() + streamTokenTTL
	token, err := a.signStreamToken(ctx, p.OwnerID(), file.ID, exp)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	base := httpBaseURL(r)
	linkName := linkFileName(file)
	streamURL := fmt.Sprintf("%s/api/v1/playback/files/%d/stream/%s?token=%s",
		base, file.ID, quotePython(linkName), token)
	subtitles := []externalSubtitleView{}
	for i, su := range parseSubtitleStreams(file.SubtitleRaw) {
		lang := ""
		if su.Language != nil {
			lang = *su.Language
		}
		label := lang
		if label == "" {
			label = fmt.Sprintf("字幕 %d", i+1)
		}
		subURL := fmt.Sprintf("%s/api/v1/playback/files/%d/subtitles?track=embedded%%3A%d&format=srt&token=%s",
			base, file.ID, i, token)
		subtitles = append(subtitles, externalSubtitleView{
			Track: fmt.Sprintf("embedded:%d", i), Label: label, Language: su.Language,
			Format: "srt", URL: subURL,
		})
	}
	title := ""
	var startMs, durationMs int64
	var season, episode int64
	if hasItem {
		if li, err := a.loadItem(ctx, file.LibraryID, itemID, p.OwnerID()); err == nil && li != nil {
			title = li.view.Title
			season = int64(file.SeasonNumber)
			episode = int64(file.EpisodeNumber)
			if season > 0 || episode > 0 {
				title = fmt.Sprintf("%s S%02dE%02d", title, season, episode)
			} else if li.view.Year != nil {
				title = fmt.Sprintf("%s (%d)", li.view.Title, *li.view.Year)
			}
			var pos int64
			_ = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
				p.OwnerID(), itemID, season, episode).Scan(&pos)
			startMs = pos
			if li.metadata.RuntimeMinutes != nil {
				durationMs = int64(*li.metadata.RuntimeMinutes) * 60000
			}
		}
	}
	if file.DurationSeconds != nil {
		durationMs = int64(*file.DurationSeconds) * 1000
	}
	container := ""
	if file.Container != nil {
		container = *file.Container
	}
	writeOK(w, externalLinkView{
		FileID: file.ID, StreamURL: streamURL, Subtitles: subtitles, Title: title,
		FileName: linkName, Container: container, StartMs: startMs,
		DurationMs: durationMs, ExpiresAt: settings.FormatAPITime(time.Unix(exp, 0).UTC()),
	}, "success")
}

func linkFileName(file *streamFile) string {
	name := filepath.Base(file.FilePath)
	container := derefStr(file.Container)
	if strings.EqualFold(filepath.Ext(name), ".strm") && container != "" && container != "strm" {
		name = strings.TrimSuffix(name, filepath.Ext(name)) + "." + container
	}
	var b strings.Builder
	for _, ch := range name {
		if ch == '/' || ch == '\\' || !unicode.IsPrint(ch) {
			continue
		}
		b.WriteRune(ch)
	}
	name = b.String()
	for strings.Contains(name, "..") {
		name = strings.ReplaceAll(name, "..", ".")
	}
	name = strings.Trim(name, " .")
	if name == "" {
		if container != "" {
			return "video." + container
		}
		return "video"
	}
	return name
}

func quotePython(s string) string {
	const hexDigits = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '_' || c == '.' || c == '-' || c == '~' {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

func redirectEmpty(w http.ResponseWriter, r *http.Request, location string) {
	_ = r
	w.Header().Set("Location", location)
	w.WriteHeader(http.StatusFound)
}

var (
	errMalformedRange     = errors.New("only support bytes range")
	errUnsatisfiableRange = errors.New("range not satisfiable")
)

func parseRangeHeader(header string, size int64) ([]httpRange, error) {
	if header == "" {
		return nil, nil
	}
	if !strings.HasPrefix(header, "bytes=") {
		return nil, errMalformedRange
	}
	spec := strings.TrimPrefix(header, "bytes=")
	var ranges []httpRange
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		startS, endS, ok := strings.Cut(part, "-")
		if !ok {
			return nil, errMalformedRange
		}
		var r httpRange
		if startS == "" {
			n, err := strconv.ParseInt(endS, 10, 64)
			if err != nil || n <= 0 {
				return nil, errMalformedRange
			}
			if n > size {
				n = size
			}
			r.start = size - n
			r.end = size - 1
		} else {
			start, err := strconv.ParseInt(startS, 10, 64)
			if err != nil || start < 0 {
				return nil, errMalformedRange
			}
			if start >= size {
				return nil, errUnsatisfiableRange
			}
			r.start = start
			if endS == "" {
				r.end = size - 1
			} else {
				end, err := strconv.ParseInt(endS, 10, 64)
				if err != nil || end < start {
					return nil, errMalformedRange
				}
				if end >= size {
					end = size - 1
				}
				r.end = end
			}
		}
		ranges = append(ranges, r)
		if len(ranges) > 32 {
			return nil, errMalformedRange
		}
	}
	if len(ranges) == 0 {
		return nil, errMalformedRange
	}
	return ranges, nil
}

type httpRange struct {
	start, end int64
}

func copyFileRange(ctx context.Context, w io.Writer, f *os.File, start, length int64) error {
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return err
	}
	buf := make([]byte, 64*1024)
	remaining := length
	for remaining > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
		}
		chunk := int64(len(buf))
		if chunk > remaining {
			chunk = remaining
		}
		n, err := f.Read(buf[:chunk])
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			remaining -= int64(n)
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
	return nil
}

func serveFileWithRanges(w http.ResponseWriter, r *http.Request, path string, size int64, contentType string) {
	f, err := os.Open(path)
	if err != nil {
		writePlainNotFound(w)
		return
	}
	defer func() { _ = f.Close() }()
	if r.Context().Err() != nil {
		return
	}
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	ranges, rangeErr := parseRangeHeader(r.Header.Get("Range"), size)
	if rangeErr != nil {
		if errors.Is(rangeErr, errUnsatisfiableRange) {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		body := "Only support bytes range"
		h.Set("Content-Type", "text/plain; charset=utf-8")
		h.Set("Content-Length", strconv.Itoa(len(body)))
		w.WriteHeader(http.StatusBadRequest)
		if r.Method != http.MethodHead {
			_, _ = io.WriteString(w, body)
		}
		return
	}
	if len(ranges) == 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodHead {
			return
		}
		_ = copyFileRange(r.Context(), w, f, 0, size)
		return
	}
	if len(ranges) == 1 {
		rng := ranges[0]
		length := rng.end - rng.start + 1
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, size))
		h.Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
		if r.Method == http.MethodHead {
			return
		}
		_ = copyFileRange(r.Context(), w, f, rng.start, length)
		return
	}
	boundary := "movieclawbyterange"
	h.Set("Content-Type", "multipart/byteranges; boundary="+boundary)
	var total int64
	partHeaders := make([]string, len(ranges))
	for i, rng := range ranges {
		partHeaders[i] = fmt.Sprintf("\r\n--%s\r\nContent-Type: %s\r\nContent-Range: bytes %d-%d/%d\r\n\r\n",
			boundary, contentType, rng.start, rng.end, size)
		total += int64(len(partHeaders[i])) + (rng.end - rng.start + 1)
	}
	footer := fmt.Sprintf("\r\n--%s--\r\n", boundary)
	total += int64(len(footer))
	h.Set("Content-Length", strconv.FormatInt(total, 10))
	w.WriteHeader(http.StatusPartialContent)
	if r.Method == http.MethodHead {
		return
	}
	for i, rng := range ranges {
		if _, err := io.WriteString(w, partHeaders[i]); err != nil {
			return
		}
		if err := copyFileRange(r.Context(), w, f, rng.start, rng.end-rng.start+1); err != nil {
			return
		}
	}
	_, _ = io.WriteString(w, footer)
}

type strmSource struct {
	remote  string
	local   string
	reason  string
	headers map[string]string
}

var strmVideoExts = map[string]bool{
	".mp4": true, ".m4v": true, ".mkv": true, ".mov": true, ".avi": true,
	".ts": true, ".m2ts": true, ".webm": true, ".wmv": true, ".flv": true,
	".mpg": true, ".mpeg": true, ".iso": true, ".rmvb": true, ".rm": true,
	".3gp": true, ".ogm": true, ".ogv": true, ".vob": true,
}

func resolveStrmLocal(written, strmPath string) (strmSource, bool) {
	if len(written) >= 2 && written[1] == ':' {
		return strmSource{reason: "strm 里是 Windows 路径（" + written + "）"}, false
	}
	candidates := []string{written}
	if decoded, err := url.PathUnescape(written); err == nil && decoded != written {
		candidates = append(candidates, decoded)
	}
	ext := strings.ToLower(filepath.Ext(written))
	for _, raw := range candidates {
		candidate := raw
		if !strings.HasPrefix(candidate, "/") {
			candidate = filepath.Join(filepath.Dir(strmPath), candidate)
		}
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if !strmVideoExts[filepath.Ext(candidate)] {
			return strmSource{reason: "strm 指向的不是视频文件：" + raw}, false
		}
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			candidate = resolved
		}
		return strmSource{local: candidate}, true
	}
	if !strmVideoExts[ext] {
		return strmSource{reason: "strm 内容既不是 http/https/rtsp/rtp 地址，也不是视频文件路径：" + written}, false
	}
	return strmSource{reason: "找不到 strm 指向的本地文件：" + candidates[0]}, false
}

var strmHeaderNameRe = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)

func parseStrmHeaders(raw string) (map[string]string, bool) {
	if raw == "" {
		return nil, true
	}
	out := map[string]string{}
	for _, part := range strings.Split(raw, "&") {
		if part == "" {
			continue
		}
		i := strings.Index(part, "=")
		if i <= 0 {
			continue
		}
		name := part[:i]
		if !strmHeaderNameRe.MatchString(name) {
			return nil, false
		}
		value, err := url.QueryUnescape(part[i+1:])
		if err != nil || strings.ContainsAny(value, "\r\n") {
			return nil, false
		}
		out[name] = value
	}
	if len(out) == 0 {
		return nil, true
	}
	return out, true
}

func parseStrmFile(path string) (strmSource, bool) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return strmSource{reason: "strm 文件读取失败"}, false
	}
	text := strings.TrimPrefix(string(raw), "\ufeff")
	pending := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#") {
			lower := strings.ToLower(line)
			if strings.HasPrefix(lower, "#extvlcopt:") {
				opt := line[len("#EXTVLCOPT:"):]
				if i := strings.Index(opt, "="); i > 0 {
					name := strings.ToLower(strings.TrimSpace(opt[:i]))
					value := strings.TrimSpace(opt[i+1:])
					switch name {
					case "http-user-agent":
						pending["User-Agent"] = value
					case "http-referrer", "http-referer":
						pending["Referer"] = value
					}
				}
			}
			continue
		}
		lower := strings.ToLower(line)
		switch {
		case strings.HasPrefix(lower, "http://"), strings.HasPrefix(lower, "https://"),
			strings.HasPrefix(lower, "rtsp://"), strings.HasPrefix(lower, "rtp://"):
			target := line
			headers := map[string]string{}
			for k, v := range pending {
				headers[k] = v
			}
			if i := strings.Index(target, "|"); i >= 0 {
				suffixHeaders, ok := parseStrmHeaders(target[i+1:])
				if !ok {
					return strmSource{reason: "strm 请求头无效"}, false
				}
				for k, v := range suffixHeaders {
					headers[k] = v
				}
				target = target[:i]
			}
			if _, err := url.Parse(target); err != nil {
				return strmSource{reason: "strm 地址无效"}, false
			}
			if len(headers) == 0 {
				headers = nil
			}
			return strmSource{remote: target, headers: headers}, true
		case strings.HasPrefix(lower, "file://"):
			u, err := url.Parse(line)
			if err != nil || (u.Host != "" && u.Host != "localhost") {
				return strmSource{reason: "file:// 地址指向了别的主机"}, false
			}
			return resolveStrmLocal(u.Path, path)
		default:
			if scheme := urlScheme(line); scheme != "" {
				return strmSource{reason: "不支持 " + scheme + ":// 地址"}, false
			}
			return resolveStrmLocal(line, path)
		}
	}
	return strmSource{reason: "strm 内容为空"}, false
}

func urlScheme(raw string) string {
	i := strings.Index(raw, "://")
	if i <= 0 {
		return ""
	}
	for _, r := range raw[:i] {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '+' && r != '-' && r != '.' {
			return ""
		}
	}
	return strings.ToLower(raw[:i])
}

func (a *App) handleStream(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	token := r.URL.Query().Get("token")
	if token == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "token"}, "Field required", nil)})
		return
	}
	payload, valid := a.verifyStreamToken(ctx, token)
	if !valid {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
		return
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok || payload.F != fileID {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
		return
	}
	file, err := a.loadStreamFile(ctx, fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if file == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
		return
	}
	if payload.Sh == nil {
		visible, err := a.Library.VisibleIDsForOwner(ctx, payload.M)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if !visible[file.LibraryID] {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
			return
		}
	}
	if cloudInfo, err := a.Library.CloudFileByLibraryFile(ctx, file.ID); err != nil {
		writeAppError(w, r, locale, err)
		return
	} else if cloudInfo != nil {
		a.serveCloudPlayback(w, r, locale, cloudInfo)
		return
	}
	shareInfo, err := a.Library.SharePlaybackByLibraryFile(ctx, file.ID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if shareInfo != nil {
		a.serveShareRedirect(w, r, locale, shareInfo)
		return
	}
	path := file.FilePath
	container := derefStr(file.Container)
	if strings.EqualFold(filepath.Ext(file.FilePath), ".strm") {
		source, ok := parseStrmFile(file.FilePath)
		if !ok {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.strmUnavailable", map[string]any{"reason": source.reason}))
			return
		}
		if source.remote != "" {
			if token := parseCloudTokenFromSTRM(source.remote); token != "" {
				cloudInfo, err := a.Library.CloudPlaybackByToken(ctx, token)
				if err != nil {
					writeAppError(w, r, locale, err)
					return
				}
				if cloudInfo == nil {
					writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileMissing", nil))
					return
				}
				a.serveCloudPlayback(w, r, locale, cloudInfo)
				return
			}
			if isOwnSharePlaybackURL(source.remote) {
				redirectEmpty(w, r, source.remote)
				return
			}
			if strmNeedsRelay(source.remote, source.headers) {
				if len(source.headers) == 0 {
					u, perr := url.Parse(source.remote)
					if perr == nil && (u.Scheme == "http" || u.Scheme == "https") {
						if target, ok := strmProbeReachable(r.Context(), source.remote, r.UserAgent()); ok {
							redirectEmpty(w, r, target)
							return
						}
					}
				}
				relaySTRMHTTP(w, r, source.remote, source.headers)
				return
			}
			redirectEmpty(w, r, source.remote)
			return
		}
		path = source.local
		if container == "" || strings.EqualFold(container, "strm") {
			container = strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
		}
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileOffDisk", nil))
		return
	}
	contentType := mimeForContainer(container)
	serveFileWithRanges(w, r, path, info.Size(), contentType)
}

func (a *App) handleSubtitles(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	token := r.URL.Query().Get("token")
	if token == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "token"}, "Field required", nil)})
		return
	}
	payload, valid := a.verifyStreamToken(ctx, token)
	if !valid {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
		return
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok || payload.F != fileID {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
		return
	}
	file, err := a.loadStreamFile(ctx, fileID)
	if err != nil || file == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
		return
	}
	if payload.Sh == nil {
		visible, err := a.Library.VisibleIDsForOwner(ctx, payload.M)
		if err != nil || !visible[file.LibraryID] {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.urlExpired", nil))
			return
		}
	}
	subs := parseSubtitleStreams(file.SubtitleRaw)
	track := r.URL.Query().Get("track")
	if track != "" {
		idx := -1
		if strings.HasPrefix(track, "embedded:") {
			idx, _ = strconv.Atoi(strings.TrimPrefix(track, "embedded:"))
		}
		if idx < 0 || idx >= len(subs) {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.fileNotFound", nil))
			return
		}
	}
	w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\n\n")
}

// --- STRM relay helpers ---

func strmNeedsRelay(raw string, headers map[string]string) bool {
	if len(headers) > 0 {
		return true
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return false
	}
	if strings.Contains(u.Host, "@") {
		return true
	}
	host := strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return true
		}
		if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		return false
	}
	if !strings.Contains(host, ".") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".lan") || strings.HasSuffix(host, ".home.arpa") {
		return true
	}
	return false
}

func strmProbeReachable(ctx context.Context, raw, userAgent string) (string, bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return "", false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "", false
	}
	client := &http.Client{
		Timeout:       10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	target := raw
	for hop := 0; hop < 5; hop++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return "", false
		}
		req.Header.Set("Range", "bytes=0-0")
		if userAgent != "" {
			req.Header.Set("User-Agent", userAgent)
		}
		resp, err := client.Do(req)
		if err != nil {
			return "", false
		}
		location := resp.Header.Get("Location")
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64))
		_ = resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 && location != "" {
			next, err := req.URL.Parse(location)
			if err != nil || (next.Scheme != "http" && next.Scheme != "https") {
				return "", false
			}
			target = next.String()
			if !strmNeedsRelay(target, nil) {
				return target, true
			}
			continue
		}
		return "", false
	}
	return "", false
}

// relaySTRMHTTP forwards an upstream media request. Returns false if it wrote an
// unavailable response itself or the response was handled; callers treat false as done.
func strmRelayHost(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSuffix(u.Hostname(), "."))
}

func strmMappedStatus(status int, host string) int {
	if status == 403 {
		for _, suffix := range []string{"115.com", "115cdn.net", "115cdn.com"} {
			if host == suffix || strings.HasSuffix(host, "."+suffix) {
				return 503
			}
		}
	}
	return status
}

func strmUnavailableJSON(w http.ResponseWriter, r *http.Request, head bool) {
	body := []byte(`{"success":false,"code":"UPSTREAM_UNAVAILABLE","message":"网盘直链暂时打不开（连接或跳转超时），请稍后重试"}`)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Retry-After", "2")
	if !head {
		w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	}
	w.WriteHeader(http.StatusServiceUnavailable)
	if !head {
		_, _ = w.Write(body)
	}
}

func relaySTRMHTTP(w http.ResponseWriter, r *http.Request, raw string, headers map[string]string) bool {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, raw, nil)
	if err != nil {
		strmUnavailableJSON(w, r, r.Method == http.MethodHead)
		return false
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if rng := r.Header.Get("Range"); rng != "" {
		req.Header.Set("Range", rng)
	}
	if req.Header.Get("User-Agent") == "" {
		if ua := r.UserAgent(); ua != "" {
			req.Header.Set("User-Agent", ua)
		}
	}
	client := &http.Client{Transport: &http.Transport{ResponseHeaderTimeout: 10 * time.Second}}
	resp, err := client.Do(req)
	if err != nil {
		strmUnavailableJSON(w, r, r.Method == http.MethodHead)
		return true
	}
	defer func() { _ = resp.Body.Close() }()
	status := strmMappedStatus(resp.StatusCode, strmRelayHost(raw))
	if status != resp.StatusCode {
		strmUnavailableJSON(w, r, r.Method == http.MethodHead)
		return true
	}
	upstreamError := resp.StatusCode >= 400
	for _, name := range []string{"Content-Type", "Content-Length", "Content-Range", "Accept-Ranges", "Last-Modified", "ETag", "Content-Encoding"} {
		if upstreamError && (name == "Content-Length" || name == "Content-Encoding") {
			continue
		}
		if v := resp.Header.Get(name); v != "" {
			w.Header().Set(name, v)
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	if r.Method != http.MethodHead && !upstreamError {
		_, _ = io.Copy(w, resp.Body)
	}
	return true
}
