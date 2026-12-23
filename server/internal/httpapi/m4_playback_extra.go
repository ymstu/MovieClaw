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
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

func (a *App) registerM4PlaybackExtraRoutes(r chi.Router) {
	r.Get("/api/v1/playback/hardware", a.handlePlaybackHardwareProbe)
	r.Get("/api/v1/playback/favorites/gallery", a.handlePlaybackFavoritesGallery)
	r.Get("/api/v1/playback/activity", a.handlePlaybackActivity)
	r.Post("/api/v1/playback/activity/sessions/{device_id}/end", a.handlePlaybackActivityEnd)
	r.Get("/api/v1/playback/attempts/{attempt_id}", a.handlePlaybackAttemptGet)
	r.Get("/api/v1/playback/stats/watch", a.handlePlaybackWatchStats)
	r.Get("/api/v1/playback/stats/qoe", a.handlePlaybackQoeStats)
}

func (a *App) tmdbImageURLSized(path, size string) *string {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil
	}
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return &path
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if size == "" {
		size = "original"
	}
	base := strings.TrimRight(tmdb.NormalizeBaseURL(a.Cfg.TMDBImageBaseURL, "/t/p"), "/")
	u := base + "/" + size + path
	return &u
}

func (a *App) handlePlaybackHardwareProbe(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	refresh := false
	if raw := strings.TrimSpace(r.URL.Query().Get("refresh")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "refresh"}, "Input should be a valid boolean", raw)})
			return
		}
		refresh = b
	}
	statuses := a.probePlaybackHardware(refresh)
	writeOK(w, hwProbeView(locale, statuses), "success")
}

// --- activity ---

type activityFile struct {
	ID              int64
	LibraryID       int64
	FilePath        string
	Resolution      sql.NullString
	VideoCodec      sql.NullString
	HDR             sql.NullString
	Container       sql.NullString
	BitRate         sql.NullInt64
	SizeBytes       sql.NullInt64
	DurationSeconds sql.NullInt64
}

type activityUnitContext struct {
	ItemID       int64
	Kind         string
	Title        string
	Year         *int
	PosterURL    *string
	EpisodeTitle *string
	DurationMs   *int64
	File         *activityFile
}

type activityVisibility struct {
	libraries map[int64]map[int64]bool
	browsable map[int64]bool
	fold      bool
}

type activityPlacement struct {
	libraryID *int64
	browsable bool
	hidden    bool
}

func (v activityVisibility) place(itemID int64, preferred *int64) activityPlacement {
	libs := v.libraries[itemID]
	pick := func(candidates map[int64]bool) int64 {
		if preferred != nil && candidates[*preferred] {
			return *preferred
		}
		var best int64
		first := true
		for lid := range candidates {
			if first || lid < best {
				best = lid
				first = false
			}
		}
		return best
	}
	if len(libs) == 0 {
		return activityPlacement{libraryID: preferred, browsable: true}
	}
	if v.browsable == nil {
		lid := pick(libs)
		return activityPlacement{libraryID: &lid, browsable: true}
	}
	allowed := map[int64]bool{}
	for lid := range libs {
		if v.browsable[lid] {
			allowed[lid] = true
		}
	}
	if len(allowed) > 0 {
		lid := pick(allowed)
		return activityPlacement{libraryID: &lid, browsable: true}
	}
	lid := pick(libs)
	return activityPlacement{libraryID: &lid, browsable: false, hidden: v.fold}
}

func activityTarget(unit playbackUnitKey, ctx *activityUnitContext, placement activityPlacement) map[string]any {
	season := unit.Season
	episode := unit.Episode
	var episodeTitle any
	if ctx.Kind == "tv" && ctx.EpisodeTitle != nil {
		episodeTitle = *ctx.EpisodeTitle
	}
	var libraryID any
	if placement.libraryID != nil {
		libraryID = *placement.libraryID
	}
	return map[string]any{
		"media_item_id":  unit.ItemID,
		"library_id":     libraryID,
		"browsable":      placement.browsable,
		"kind":           ctx.Kind,
		"title":          ctx.Title,
		"year":           ctx.Year,
		"poster_url":     ctx.PosterURL,
		"season_number":  season,
		"episode_number": episode,
		"episode_title":  episodeTitle,
	}
}

func (a *App) loadActivityContexts(ctx context.Context, units map[playbackUnitKey]bool, preferredFileIDs map[int64]bool) (map[playbackUnitKey]*activityUnitContext, error) {
	out := map[playbackUnitKey]*activityUnitContext{}
	if len(units) == 0 {
		return out, nil
	}
	itemSet := map[int64]bool{}
	for u := range units {
		itemSet[u.ItemID] = true
	}
	items := make([]int64, 0, len(itemSet))
	for id := range itemSet {
		items = append(items, id)
	}
	type itemRow struct {
		Kind       string
		Title      string
		Year       sql.NullInt64
		PosterPath sql.NullString
	}
	itemRows := map[int64]itemRow{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, kind, title, year, poster_path FROM media_item WHERE id IN (`+playlistPlaceholders(len(items))+`)`, int64Args(items)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var r itemRow
		if err := rows.Scan(&id, &r.Kind, &r.Title, &r.Year, &r.PosterPath); err != nil {
			_ = rows.Close()
			return nil, err
		}
		itemRows[id] = r
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	type metaRow struct {
		RuntimeMinutes sql.NullInt64
		PosterFile     sql.NullString
	}
	metaRows := map[int64]metaRow{}
	rows, err = a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, runtime_minutes, poster_file FROM media_metadata WHERE media_item_id IN (`+playlistPlaceholders(len(items))+`)`, int64Args(items)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		var r metaRow
		if err := rows.Scan(&id, &r.RuntimeMinutes, &r.PosterFile); err != nil {
			_ = rows.Close()
			return nil, err
		}
		metaRows[id] = r
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	unitList := make([]playbackUnitKey, 0, len(units))
	for u := range units {
		unitList = append(unitList, u)
	}
	var ors []string
	var args []any
	for _, u := range unitList {
		ors = append(ors, "(media_item_id = ? AND season_number = ? AND episode_number = ?)")
		args = append(args, u.ItemID, u.Season, u.Episode)
	}
	type epRow struct {
		Name           string
		RuntimeMinutes sql.NullInt64
	}
	epRows := map[playbackUnitKey]epRow{}
	rows, err = a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, season_number, episode_number, name, runtime_minutes FROM media_episode WHERE `+strings.Join(ors, " OR "), args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var u playbackUnitKey
		var r epRow
		if err := rows.Scan(&u.ItemID, &u.Season, &u.Episode, &r.Name, &r.RuntimeMinutes); err != nil {
			_ = rows.Close()
			return nil, err
		}
		epRows[u] = r
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	filesByUnit := map[playbackUnitKey][]*activityFile{}
	rows, err = a.DB.SQL.QueryContext(ctx, `SELECT id, media_item_id, season_number, episode_number, library_id, file_path, resolution, video_codec, hdr, container, bit_rate, size_bytes, duration_seconds
FROM library_file WHERE state = 'in_place' AND (`+strings.Join(ors, " OR ")+`) ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id, itemID, season, episode int64
		var f activityFile
		var filePath, libraryID sql.NullString
		var libID sql.NullInt64
		if err := rows.Scan(&id, &itemID, &season, &episode, &libID, &filePath, &f.Resolution, &f.VideoCodec, &f.HDR, &f.Container, &f.BitRate, &f.SizeBytes, &f.DurationSeconds); err != nil {
			_ = rows.Close()
			return nil, err
		}
		f.ID = id
		f.LibraryID = libID.Int64
		f.FilePath = filePath.String
		_ = libraryID
		u := playbackUnitKey{ItemID: itemID, Season: season, Episode: episode}
		filesByUnit[u] = append(filesByUnit[u], &f)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	for u := range units {
		item, ok := itemRows[u.ItemID]
		if !ok {
			continue
		}
		meta := metaRows[u.ItemID]
		ep, hasEp := epRows[u]
		files := filesByUnit[u]
		var chosen *activityFile
		for _, f := range files {
			if preferredFileIDs[f.ID] {
				chosen = f
				break
			}
		}
		if chosen == nil && len(files) > 0 {
			chosen = files[0]
		}
		var maxSeconds int64
		for _, f := range files {
			if f.DurationSeconds.Valid && f.DurationSeconds.Int64 > maxSeconds {
				maxSeconds = f.DurationSeconds.Int64
			}
		}
		var dur *int64
		if maxSeconds > 0 {
			v := maxSeconds * 1000
			dur = &v
		} else if item.Kind == "tv" && hasEp && ep.RuntimeMinutes.Valid && ep.RuntimeMinutes.Int64 > 0 {
			v := ep.RuntimeMinutes.Int64 * 60000
			dur = &v
		} else if meta.RuntimeMinutes.Valid && meta.RuntimeMinutes.Int64 > 0 {
			v := meta.RuntimeMinutes.Int64 * 60000
			dur = &v
		}
		var poster *string
		if meta.PosterFile.Valid && strings.TrimSpace(meta.PosterFile.String) != "" {
			poster = a.assetURL(meta.PosterFile)
		} else {
			poster = a.tmdbImageURLSized(item.PosterPath.String, "original")
		}
		var epTitle *string
		if item.Kind == "tv" && hasEp {
			name := ep.Name
			epTitle = &name
		}
		out[u] = &activityUnitContext{
			ItemID: u.ItemID, Kind: item.Kind, Title: item.Title, Year: nullInt(item.Year),
			PosterURL: poster, EpisodeTitle: epTitle, DurationMs: dur, File: chosen,
		}
	}
	return out, nil
}

func (a *App) activityItemLibraries(ctx context.Context, itemIDs map[int64]bool) (map[int64]map[int64]bool, error) {
	out := map[int64]map[int64]bool{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	ids := make([]int64, 0, len(itemIDs))
	for id := range itemIDs {
		ids = append(ids, id)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT media_item_id, library_id FROM library_file WHERE media_item_id IN (`+playlistPlaceholders(len(ids))+`) AND library_id IS NOT NULL`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var itemID, libID int64
		if err := rows.Scan(&itemID, &libID); err != nil {
			return nil, err
		}
		if out[itemID] == nil {
			out[itemID] = map[int64]bool{}
		}
		out[itemID][libID] = true
	}
	return out, rows.Err()
}

func (a *App) activityRevocableDevices(ctx context.Context) (map[string]bool, error) {
	out := map[string]bool{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT device_id FROM jellyfin_device`)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out[id] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	rows, err = a.DB.SQL.QueryContext(ctx, `SELECT id FROM login_device`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[fmt.Sprintf("ld-%d", id)] = true
	}
	return out, rows.Err()
}

func activityFileSpec(f *activityFile) any {
	if f == nil {
		return nil
	}
	var size any
	if f.SizeBytes.Valid && f.SizeBytes.Int64 != 0 {
		size = f.SizeBytes.Int64
	}
	return map[string]any{
		"resolution":  nullStr(f.Resolution),
		"video_codec": nullStr(f.VideoCodec),
		"hdr":         nullStr(f.HDR),
		"container":   nullStr(f.Container),
		"bit_rate":    nullInt64Ptr(f.BitRate),
		"size_bytes":  size,
	}
}

func isSTRMFile(path string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(path)), ".strm")
}

func (a *App) handlePlaybackActivity(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	scope := strings.TrimSpace(r.URL.Query().Get("scope"))
	if scope == "" {
		scope = "visible"
	}
	if scope != "visible" && scope != "all" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "scope"}, "Input should be 'visible' or 'all'", scope)})
		return
	}
	view, err := a.mediaActivityView(ctx, p, scope == "visible", locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) mediaActivityView(ctx context.Context, p *auth.Principal, foldHidden bool, locale string) (map[string]any, error) {
	playSessions, meters := a.playActivity.snapshot()
	var playMeters, downloadMeters []*streamMeter
	for _, m := range meters {
		switch m.Kind {
		case streamKindPlay:
			playMeters = append(playMeters, m)
		case streamKindDownload:
			downloadMeters = append(downloadMeters, m)
		}
	}
	units := map[playbackUnitKey]bool{}
	for _, s := range playSessions {
		units[s.Unit] = true
	}
	for _, m := range downloadMeters {
		units[m.Unit] = true
	}
	preferred := map[int64]bool{}
	for _, m := range meters {
		if m.FileID != nil {
			preferred[*m.FileID] = true
		}
	}
	contexts, err := a.loadActivityContexts(ctx, units, preferred)
	if err != nil {
		return nil, err
	}
	namesNeeded := map[int64]bool{}
	for _, s := range playSessions {
		namesNeeded[s.MemberID] = true
	}
	for _, m := range downloadMeters {
		namesNeeded[m.MemberID] = true
	}
	revocable, err := a.activityRevocableDevices(ctx)
	if err != nil {
		return nil, err
	}
	names, err := a.playbackMemberNames(ctx, namesNeeded, locale)
	if err != nil {
		return nil, err
	}
	itemIDs := map[int64]bool{}
	for u := range units {
		itemIDs[u.ItemID] = true
	}
	libraries, err := a.activityItemLibraries(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return nil, err
	}
	vis := activityVisibility{libraries: libraries, browsable: visible, fold: foldHidden}
	hiddenSessions := 0
	hiddenDownloads := 0
	now := time.Now()

	sortedSessions := append([]*playbackSession(nil), playSessions...)
	sort.SliceStable(sortedSessions, func(i, j int) bool {
		return sortedSessions[i].StartedAt.After(sortedSessions[j].StartedAt)
	})
	sessionViews := make([]map[string]any, 0, len(sortedSessions))
	for _, play := range sortedSessions {
		actx := contexts[play.Unit]
		if actx == nil {
			continue
		}
		var preferredLib *int64
		if actx.File != nil {
			v := actx.File.LibraryID
			preferredLib = &v
		}
		placement := vis.place(play.Unit.ItemID, preferredLib)
		if placement.hidden {
			hiddenSessions++
			continue
		}
		var deviceMeters []*streamMeter
		for _, m := range playMeters {
			if m.DeviceID == play.DeviceID && m.Unit == play.Unit {
				deviceMeters = append(deviceMeters, m)
			}
		}
		var streaming bool
		if actx.File != nil {
			streaming = !isSTRMFile(actx.File.FilePath) || len(deviceMeters) > 0
		} else {
			streaming = play.LocalStreamed || len(deviceMeters) > 0
		}
		var rate any
		if len(deviceMeters) > 0 {
			var sum float64
			for _, m := range deviceMeters {
				sum += m.rate(now)
			}
			rate = sum
		}
		var bytesSent any
		totalBytes := play.BytesTransferred
		for _, m := range deviceMeters {
			totalBytes += m.BytesSent
		}
		if totalBytes > 0 {
			bytesSent = totalBytes
		}
		playMethod := "remote"
		if streaming {
			playMethod = "local"
		}
		var delivery any
		if streaming {
			delivery = map[string]any{
				"mode": "direct", "execution_kind": nil,
				"label":  i18n.T(locale, "player.delivery.direct", nil),
				"target": nil, "executor": nil, "reason": nil,
			}
		}
		var position any
		var posValue int64
		if play.PositionMs != nil {
			position = *play.PositionMs
			posValue = *play.PositionMs
		}
		var duration any
		if actx.DurationMs != nil {
			duration = *actx.DurationMs
		}
		progress := playbackProgressPercent(posValue, actx.DurationMs)
		var progressArg any
		if progress != nil {
			progressArg = *progress
		}
		sessionViews = append(sessionViews, map[string]any{
			"device_id":             play.DeviceID,
			"revocable":             revocable[play.DeviceID],
			"member_name":           names[play.MemberID],
			"client":                play.Client.Name,
			"device_name":           play.Client.DeviceName,
			"client_version":        play.Client.Version,
			"media":                 activityTarget(play.Unit, actx, placement),
			"position_ms":           position,
			"duration_ms":           duration,
			"progress_percent":      progressArg,
			"paused":                play.Paused,
			"play_method":           playMethod,
			"rate_bytes_per_second": rate,
			"bytes_sent":            bytesSent,
			"connections":           len(deviceMeters),
			"file":                  activityFileSpec(actx.File),
			"delivery":              delivery,
			"started_at":            settings.FormatAPITime(play.StartedAt),
			"last_report_at":        settings.FormatAPITime(play.LastReportAt),
		})
	}

	type downloadGroup struct {
		deviceID string
		fileKey  string
		meters   []*streamMeter
	}
	groupIndex := map[string]int{}
	var groups []*downloadGroup
	for _, m := range downloadMeters {
		key := fmt.Sprintf("%s\x00%d", m.DeviceID, m.FileID)
		if m.FileID == nil {
			key = fmt.Sprintf("%s\x00s\x00%s", m.DeviceID, m.FileName)
		}
		idx, ok := groupIndex[key]
		if !ok {
			idx = len(groups)
			groupIndex[key] = idx
			groups = append(groups, &downloadGroup{deviceID: m.DeviceID, fileKey: key})
		}
		groups[idx].meters = append(groups[idx].meters, m)
	}
	groupStart := func(g *downloadGroup) time.Time {
		start := g.meters[0].StartedAt
		for _, m := range g.meters[1:] {
			if m.StartedAt.Before(start) {
				start = m.StartedAt
			}
		}
		return start
	}
	sort.SliceStable(groups, func(i, j int) bool { return groupStart(groups[i]).After(groupStart(groups[j])) })
	downloadViews := make([]map[string]any, 0, len(groups))
	for _, g := range groups {
		first := g.meters[0]
		actx := contexts[first.Unit]
		var placement activityPlacement
		hasPlacement := false
		if actx != nil {
			var preferredLib *int64
			if actx.File != nil {
				v := actx.File.LibraryID
				preferredLib = &v
			}
			placement = vis.place(first.Unit.ItemID, preferredLib)
			hasPlacement = true
			if placement.hidden {
				hiddenDownloads++
				continue
			}
		}
		var position int64
		var bytesSent int64
		var rate float64
		startedAt := first.StartedAt
		for _, m := range g.meters {
			if p := m.positionBytes(); p > position {
				position = p
			}
			bytesSent += m.BytesSent
			rate += m.rate(now)
			if m.StartedAt.Before(startedAt) {
				startedAt = m.StartedAt
			}
		}
		size := first.SizeBytes
		var media any
		if actx != nil && hasPlacement {
			media = activityTarget(first.Unit, actx, placement)
		}
		var progress any
		if size > 0 {
			v := int(math.RoundToEven(float64(position) * 100 / float64(size)))
			if v < 1 {
				v = 1
			}
			if v > 100 {
				v = 100
			}
			progress = v
		}
		downloadViews = append(downloadViews, map[string]any{
			"device_id":             first.DeviceID,
			"revocable":             revocable[first.DeviceID],
			"member_name":           names[first.MemberID],
			"client":                first.Client.Name,
			"device_name":           first.Client.DeviceName,
			"media":                 media,
			"file_name":             first.FileName,
			"size_bytes":            size,
			"bytes_sent":            bytesSent,
			"rate_bytes_per_second": rate,
			"connections":           len(g.meters),
			"position_bytes":        position,
			"progress_percent":      progress,
			"started_at":            settings.FormatAPITime(startedAt),
		})
	}
	return map[string]any{
		"sessions":              sessionViews,
		"downloads":             downloadViews,
		"hidden_session_count":  hiddenSessions,
		"hidden_download_count": hiddenDownloads,
	}, nil
}

func (a *App) handlePlaybackActivityEnd(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	deviceID := chi.URLParam(r, "device_id")
	if n := utf8.RuneCountInString(deviceID); n < 1 || n > 256 {
		validationError(w, r, locale, []map[string]any{detail("string_too_long", []string{"path", "device_id"}, "String should have at most 256 characters", deviceID)})
		return
	}
	label := a.playActivity.liveSessionLabel(deviceID)
	if label == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.notPlaying", nil))
		return
	}
	a.playActivity.endDevice(deviceID)
	writeOK(w, nil, i18n.T(locale, "player.sessions.ended", map[string]any{"name": *label}))
}

// --- attempts / QoE ---

func formatNaiveUTC(t time.Time) string {
	t = t.UTC()
	if t.Nanosecond()/1000 == 0 {
		return t.Format("2006-01-02T15:04:05")
	}
	return t.Format("2006-01-02T15:04:05.000000")
}

func nullableJSONInt(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

func nullableJSONBool(v sql.NullBool) any {
	if !v.Valid {
		return nil
	}
	return v.Bool
}

func (a *App) handlePlaybackAttemptGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	attemptID := chi.URLParam(r, "attempt_id")
	if utf8.RuneCountInString(attemptID) > 64 {
		validationError(w, r, locale, []map[string]any{detail("string_too_long", []string{"path", "attempt_id"}, "String should have at most 64 characters", attemptID)})
		return
	}
	var (
		id                                                                    int64
		createdRaw, endedRaw                                                  sql.NullString
		memberID                                                              int64
		attemptIDVal                                                          sql.NullString
		status, outcome, client, origin, labScenario                          sql.NullString
		mediaItemID, seasonNumber, episodeNumber, libraryFileID, tier         sql.NullInt64
		degradedFrom                                                          sql.NullInt64
		engine, route, sourceClass, networkClass, iface, appVersion           sql.NullString
		firstFrameMs, playingMs                                               sql.NullInt64
		userWaitMs, seekInCount, seekOutCount                                 sql.NullInt64
		seekInP90, seekInMax, seekOutP90, seekOutMax                          sql.NullInt64
		rebufferCount, rebufferMs, freezeCount, freezeMs                      sql.NullInt64
		reconnectCount, reconnectMs, interruptCount, misguessCount, watchedMs sql.NullInt64
		errorKind, errorCategory, errorStage                                  sql.NullString
		avoidableLoss, undisturbed                                            sql.NullBool
		detailRaw, logTail                                                    sql.NullString
	)
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, attempt_id, created_at, ended_at, member_id, status, outcome,
client, origin, lab_scenario, media_item_id, season_number, episode_number, library_file_id, tier, degraded_from,
engine, route, source_class, network_class, interface, app_version, first_frame_ms, playing_ms, user_wait_ms,
seek_in_count, seek_in_p90_ms, seek_in_max_ms, seek_out_count, seek_out_p90_ms, seek_out_max_ms,
rebuffer_count, rebuffer_ms, freeze_count, freeze_ms, reconnect_count, reconnect_ms, interrupt_count,
error_kind, error_category, error_stage, avoidable_loss, misguess_count, undisturbed, watched_ms, detail, log_tail
FROM playback_metric WHERE attempt_id = ?`, attemptID).Scan(
		&id, &attemptIDVal, &createdRaw, &endedRaw, &memberID, &status, &outcome,
		&client, &origin, &labScenario, &mediaItemID, &seasonNumber, &episodeNumber, &libraryFileID, &tier, &degradedFrom,
		&engine, &route, &sourceClass, &networkClass, &iface, &appVersion, &firstFrameMs, &playingMs, &userWaitMs,
		&seekInCount, &seekInP90, &seekInMax, &seekOutCount, &seekOutP90, &seekOutMax,
		&rebufferCount, &rebufferMs, &freezeCount, &freezeMs, &reconnectCount, &reconnectMs, &interruptCount,
		&errorKind, &errorCategory, &errorStage, &avoidableLoss, &misguessCount, &undisturbed, &watchedMs, &detailRaw, &logTail,
	)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.historyMissing", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	createdTime, err := settings.ParseDBTime(createdRaw.String)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var endedAt any
	if endedRaw.Valid && strings.TrimSpace(endedRaw.String) != "" {
		t, err := settings.ParseDBTime(endedRaw.String)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		endedAt = settings.FormatAPITime(t)
	}
	detail := map[string]any{}
	if detailRaw.Valid && strings.TrimSpace(detailRaw.String) != "" && detailRaw.String != "null" {
		var obj map[string]any
		if json.Unmarshal([]byte(detailRaw.String), &obj) == nil && obj != nil {
			detail = obj
		}
	}
	resolvedAttemptID := attemptID
	if attemptIDVal.Valid && attemptIDVal.String != "" {
		resolvedAttemptID = attemptIDVal.String
	}
	view := map[string]any{
		"attempt_id":      resolvedAttemptID,
		"status":          status.String,
		"outcome":         outcome.String,
		"client":          client.String,
		"origin":          origin.String,
		"lab_scenario":    labScenario.String,
		"member_id":       memberID,
		"media_item_id":   nullableJSONInt(mediaItemID),
		"season_number":   nullableJSONInt(seasonNumber),
		"episode_number":  nullableJSONInt(episodeNumber),
		"library_file_id": nullableJSONInt(libraryFileID),
		"tier":            tier.Int64,
		"degraded_from":   nullableJSONInt(degradedFrom),
		"engine":          engine.String,
		"route":           route.String,
		"source_class":    sourceClass.String,
		"network_class":   networkClass.String,
		"interface":       iface.String,
		"app_version":     appVersion.String,
		"first_frame_ms":  nullableJSONInt(firstFrameMs),
		"playing_ms":      nullableJSONInt(playingMs),
		"user_wait_ms":    userWaitMs.Int64,
		"seek_in_count":   seekInCount.Int64,
		"seek_in_p90_ms":  nullableJSONInt(seekInP90),
		"seek_in_max_ms":  nullableJSONInt(seekInMax),
		"seek_out_count":  seekOutCount.Int64,
		"seek_out_p90_ms": nullableJSONInt(seekOutP90),
		"seek_out_max_ms": nullableJSONInt(seekOutMax),
		"rebuffer_count":  rebufferCount.Int64,
		"rebuffer_ms":     rebufferMs.Int64,
		"freeze_count":    freezeCount.Int64,
		"freeze_ms":       freezeMs.Int64,
		"reconnect_count": reconnectCount.Int64,
		"reconnect_ms":    reconnectMs.Int64,
		"interrupt_count": interruptCount.Int64,
		"error_kind":      errorKind.String,
		"error_category":  errorCategory.String,
		"error_stage":     errorStage.String,
		"avoidable_loss":  nullableJSONBool(avoidableLoss),
		"misguess_count":  misguessCount.Int64,
		"undisturbed":     nullableJSONBool(undisturbed),
		"watched_ms":      watchedMs.Int64,
		"created_at":      settings.FormatAPITime(createdTime),
		"ended_at":        endedAt,
		"detail":          detail,
		"log_tail":        logTail.String,
	}
	writeOK(w, view, "success")
}

type qoeSeekSample struct {
	ms       int64
	buffered bool
}

type qoeRow struct {
	AttemptID      string
	CreatedAt      time.Time
	Status         string
	Outcome        string
	Client         string
	Origin         string
	LabScenario    string
	MediaItemID    sql.NullInt64
	SeasonNumber   sql.NullInt64
	EpisodeNumber  sql.NullInt64
	LibraryFileID  sql.NullInt64
	Tier           int64
	DegradedFrom   sql.NullInt64
	SourceClass    string
	Route          string
	NetworkClass   string
	Interface      string
	AppVersion     string
	FirstFrameMs   sql.NullInt64
	PlayingMs      sql.NullInt64
	SeekInMaxMs    sql.NullInt64
	SeekOutMaxMs   sql.NullInt64
	InterruptCount int64
	RebufferMs     int64
	FreezeMs       int64
	WatchedMs      int64
	ErrorKind      string
	AvoidableLoss  sql.NullBool
	MisguessCount  int64
	Undisturbed    sql.NullBool
}

func roundFloat(v float64, digits int) float64 {
	pow := math.Pow10(digits)
	return math.RoundToEven(v*pow) / pow
}

func qoePercentiles(values []int64, small bool) any {
	if small || len(values) == 0 {
		return nil
	}
	sort.Slice(values, func(i, j int) bool { return values[i] < values[j] })
	p50 := playbackPercentile(values, 0.50)
	p90 := playbackPercentile(values, 0.90)
	p99 := playbackPercentile(values, 0.99)
	return map[string]any{"p50": *p50, "p90": *p90, "p99": *p99, "count": len(values)}
}

func qoeCompact(row qoeRow) map[string]any {
	created := formatNaiveUTC(row.CreatedAt)
	var seekMax any
	maxSeek := int64(0)
	if row.SeekInMaxMs.Valid && row.SeekInMaxMs.Int64 > maxSeek {
		maxSeek = row.SeekInMaxMs.Int64
	}
	if row.SeekOutMaxMs.Valid && row.SeekOutMaxMs.Int64 > maxSeek {
		maxSeek = row.SeekOutMaxMs.Int64
	}
	if maxSeek > 0 {
		seekMax = maxSeek
	}
	var errorKind any
	if row.ErrorKind != "" {
		errorKind = row.ErrorKind
	}
	return map[string]any{
		"attempt_id":      nullableNullString(row.AttemptID),
		"created_at":      created,
		"status":          row.Status,
		"outcome":         row.Outcome,
		"client":          row.Client,
		"media_item_id":   nullableJSONInt(row.MediaItemID),
		"season_number":   nullableJSONInt(row.SeasonNumber),
		"episode_number":  nullableJSONInt(row.EpisodeNumber),
		"library_file_id": nullableJSONInt(row.LibraryFileID),
		"tier":            row.Tier,
		"source_class":    row.SourceClass,
		"route":           row.Route,
		"network_class":   row.NetworkClass,
		"first_frame_ms":  nullableJSONInt(row.FirstFrameMs),
		"seek_max_ms":     seekMax,
		"interrupt_count": row.InterruptCount,
		"error_kind":      errorKind,
		"avoidable_loss":  nullableJSONBool(row.AvoidableLoss),
		"misguess_count":  row.MisguessCount,
		"undisturbed":     nullableJSONBool(row.Undisturbed),
	}
}

func nullableNullString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func qoeSeverity(row qoeRow) (int, int64) {
	grave := 0
	if row.Outcome == "failed" || row.Outcome == "abnormal_exit" || row.Outcome == "exit_before_start" {
		grave = 3
	}
	if row.InterruptCount > 0 {
		grave += 2
	}
	waited := int64(0)
	for _, v := range []sql.NullInt64{row.FirstFrameMs, row.SeekInMaxMs, row.SeekOutMaxMs} {
		if v.Valid && v.Int64 > waited {
			waited = v.Int64
		}
	}
	return grave, waited
}

func qoeGroupStats(rows []qoeRow, seeks map[string][]qoeSeekSample) map[string]any {
	attempts := len(rows)
	reported := make([]qoeRow, 0, len(rows))
	judged := 0
	unreported, inProgress := 0, 0
	for _, r := range rows {
		switch r.Status {
		case "finished", "abnormal":
			reported = append(reported, r)
		case "unreported":
			unreported++
		case "started":
			inProgress++
		}
	}
	for _, r := range reported {
		if r.Undisturbed.Valid {
			judged++
		}
	}
	small := attempts < 30
	var firstFrames, inBuffer, outBuffer []int64
	undisturbedCount := 0
	var watchedSum, interrupts int64
	lossJudged, lossCount := 0, 0
	failedCount, exitBeforeStart, abnormalExit, misguessCount := 0, 0, 0, 0
	for _, r := range reported {
		if r.FirstFrameMs.Valid {
			firstFrames = append(firstFrames, r.FirstFrameMs.Int64)
		}
		for _, s := range seeks[r.AttemptID] {
			if s.buffered {
				inBuffer = append(inBuffer, s.ms)
			} else {
				outBuffer = append(outBuffer, s.ms)
			}
		}
		watchedSum += r.WatchedMs
		interrupts += r.InterruptCount
		if r.AvoidableLoss.Valid {
			lossJudged++
			if r.AvoidableLoss.Bool {
				lossCount++
			}
		}
		if r.Undisturbed.Valid && r.Undisturbed.Bool {
			undisturbedCount++
		}
		switch r.Outcome {
		case "failed":
			failedCount++
		case "exit_before_start":
			exitBeforeStart++
		case "abnormal_exit":
			abnormalExit++
		}
		if r.MisguessCount > 0 {
			misguessCount++
		}
	}
	ratio := func(num, den int) any {
		if den == 0 || small {
			return nil
		}
		return roundFloat(float64(num)/float64(den), 4)
	}
	var interruptsPerHour any
	if watchedSum > 0 && !small {
		interruptsPerHour = roundFloat(float64(interrupts)/(float64(watchedSum)/3600000.0), 3)
	}
	var samples any
	if small {
		list := make([]map[string]any, 0, len(rows))
		for _, r := range rows {
			list = append(list, qoeCompact(r))
		}
		samples = list
	}
	var undisturbedRate any
	if judged > 0 && !small {
		undisturbedRate = roundFloat(float64(undisturbedCount)/float64(judged), 4)
	}
	return map[string]any{
		"attempts":               attempts,
		"reported":               len(reported),
		"unreported":             unreported,
		"in_progress":            inProgress,
		"small_sample":           small,
		"undisturbed_rate":       undisturbedRate,
		"first_frame_ms":         qoePercentiles(firstFrames, small),
		"seek_in_buffer_ms":      qoePercentiles(inBuffer, small),
		"seek_out_buffer_ms":     qoePercentiles(outBuffer, small),
		"interrupts_per_hour":    interruptsPerHour,
		"failure_rate":           ratio(failedCount, len(reported)),
		"exit_before_start_rate": ratio(exitBeforeStart, len(reported)),
		"abnormal_exit_rate":     ratio(abnormalExit, len(reported)),
		"avoidable_loss_rate":    ratio(lossCount, lossJudged),
		"misguess_rate":          ratio(misguessCount, len(reported)),
		"samples":                samples,
	}
}

var qoeSourceLabels = map[string]string{
	"uhd_bluray":   "player.qoe.source.uhdBluray",
	"bluray":       "player.qoe.source.bluray",
	"dvd":          "DVD",
	"legacy":       "player.qoe.source.legacy",
	"dolby_vision": "player.qoe.source.dolbyVision",
	"hdr":          "HDR",
	"4k":           "4K",
	"1080p":        "1080p",
	"720p":         "720p",
	"sd":           "player.qoe.source.sd",
	"unknown":      "player.qoe.source.unknown",
}

var qoeNetworkLabels = map[string]string{
	"home":    "player.qoe.network.home",
	"away":    "player.qoe.network.away",
	"unknown": "player.qoe.network.unknown",
}

var qoeReasonLabels = map[string]string{
	"no_picture":     "player.qoe.reason.noPicture",
	"failed":         "player.qoe.reason.failed",
	"abnormal_exit":  "player.qoe.reason.abnormalExit",
	"startup_slow":   "player.qoe.reason.startupSlow",
	"seek_slow":      "player.qoe.reason.seekSlow",
	"interrupted":    "player.qoe.reason.interrupted",
	"avoidable_loss": "player.qoe.reason.avoidableLoss",
	"misguess":       "player.qoe.reason.misguess",
}

func qoeLabel(locale string, labels map[string]string, key string) string {
	label, ok := labels[key]
	if !ok {
		return key
	}
	if strings.HasPrefix(label, "player.qoe.") {
		return i18n.T(locale, label, nil)
	}
	return label
}

func (a *App) handlePlaybackQoeStats(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	q := r.URL.Query()
	daysParam, d1 := parseHistoryQueryInt(q, "days", 1, 365)
	worstParam, d2 := parseHistoryQueryInt(q, "worst", 0, 100)
	details := append([]map[string]any{}, d1...)
	details = append(details, d2...)
	includeLab := false
	if raw := strings.TrimSpace(q.Get("include_lab")); raw != "" {
		b, err := strconv.ParseBool(raw)
		if err != nil {
			details = append(details, detail("bool_parsing", []string{"query", "include_lab"}, "Input should be a valid boolean", raw))
		} else {
			includeLab = b
		}
	}
	groupBy := strings.TrimSpace(q.Get("group_by"))
	groupByColumn := ""
	if groupBy != "" {
		valid := map[string]bool{"source_class": true, "network_class": true, "route": true, "app_version": true, "client": true, "interface": true}
		if !valid[groupBy] {
			details = append(details, detail("literal_error", []string{"query", "group_by"}, "Input should be 'source_class', 'network_class', 'route', 'app_version', 'client' or 'interface'", groupBy))
		} else {
			groupByColumn = groupBy
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	days := int64(7)
	if daysParam != nil {
		days = *daysParam
	}
	worst := int64(20)
	if worstParam != nil {
		worst = *worstParam
	}
	if err := a.sweepUnreportedMetrics(ctx); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	since := time.Now().UTC().Add(-time.Duration(days) * 24 * time.Hour)
	sinceRaw := settings.FormatDBTime(since)
	query := `SELECT attempt_id, created_at, status, outcome, client, origin, lab_scenario, media_item_id,
season_number, episode_number, library_file_id, tier, degraded_from, source_class, route, network_class,
interface, app_version, first_frame_ms, playing_ms, seek_in_max_ms, seek_out_max_ms, interrupt_count,
rebuffer_ms, freeze_ms, watched_ms, error_kind, avoidable_loss, misguess_count, undisturbed, detail
FROM playback_metric WHERE metric_version >= 2 AND created_at >= ?`
	args := []any{sinceRaw}
	if !includeLab {
		query += " AND lab_scenario = ''"
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	var allRows []qoeRow
	seeksByAttempt := map[string][]qoeSeekSample{}
	reasonCounts := map[string]int{}
	for rows.Next() {
		var row qoeRow
		var createdRaw string
		var detailRaw sql.NullString
		var avoidableLoss, undisturbed sql.NullBool
		if err := rows.Scan(&row.AttemptID, &createdRaw, &row.Status, &row.Outcome, &row.Client, &row.Origin,
			&row.LabScenario, &row.MediaItemID, &row.SeasonNumber, &row.EpisodeNumber, &row.LibraryFileID,
			&row.Tier, &row.DegradedFrom, &row.SourceClass, &row.Route, &row.NetworkClass, &row.Interface,
			&row.AppVersion, &row.FirstFrameMs, &row.PlayingMs, &row.SeekInMaxMs, &row.SeekOutMaxMs,
			&row.InterruptCount, &row.RebufferMs, &row.FreezeMs, &row.WatchedMs, &row.ErrorKind,
			&avoidableLoss, &row.MisguessCount, &undisturbed, &detailRaw); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		row.AvoidableLoss = avoidableLoss
		row.Undisturbed = undisturbed
		createdTime, err := settings.ParseDBTime(createdRaw)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		row.CreatedAt = createdTime
		allRows = append(allRows, row)
		if detailRaw.Valid && strings.TrimSpace(detailRaw.String) != "" && detailRaw.String != "null" {
			var detail map[string]any
			if json.Unmarshal([]byte(detailRaw.String), &detail) == nil {
				for _, s := range asMapSlice(detail["seeks"]) {
					if mapStringValue(s, "outcome") != "landed" {
						continue
					}
					ms, ok := pyIntValue(s["ms"])
					if !ok || row.AttemptID == "" {
						continue
					}
					seeksByAttempt[row.AttemptID] = append(seeksByAttempt[row.AttemptID], qoeSeekSample{ms: ms, buffered: pyTruthy(s["buffered"])})
				}
				judgement := asAnyMap(detail["judgement"])
				for _, reason := range anySliceStrings(judgement["reasons"]) {
					reasonCounts[reason]++
				}
			}
		}
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var groups map[string][]qoeRow
	if groupByColumn != "" {
		groups = map[string][]qoeRow{}
		for _, row := range allRows {
			key := ""
			switch groupByColumn {
			case "source_class":
				key = row.SourceClass
			case "network_class":
				key = row.NetworkClass
			case "route":
				key = row.Route
			case "app_version":
				key = row.AppVersion
			case "client":
				key = row.Client
			case "interface":
				key = row.Interface
			}
			if key == "" {
				key = "unknown"
			}
			groups[key] = append(groups[key], row)
		}
	}
	overall := qoeGroupStats(allRows, seeksByAttempt)
	groupViews := []map[string]any{}
	if groupByColumn != "" {
		keys := make([]string, 0, len(groups))
		for k := range groups {
			keys = append(keys, k)
		}
		sort.SliceStable(keys, func(i, j int) bool { return len(groups[keys[i]]) > len(groups[keys[j]]) })
		for _, key := range keys {
			stats := qoeGroupStats(groups[key], seeksByAttempt)
			label := key
			switch groupByColumn {
			case "source_class":
				label = qoeLabel(locale, qoeSourceLabels, key)
			case "network_class":
				label = qoeLabel(locale, qoeNetworkLabels, key)
			}
			stats["key"] = key
			stats["label"] = label
			groupViews = append(groupViews, stats)
		}
	}
	reasonKeys := make([]string, 0, len(reasonCounts))
	for k := range reasonCounts {
		reasonKeys = append(reasonKeys, k)
	}
	sort.SliceStable(reasonKeys, func(i, j int) bool { return reasonCounts[reasonKeys[i]] > reasonCounts[reasonKeys[j]] })
	reasonViews := make([]map[string]any, 0, len(reasonKeys))
	for _, key := range reasonKeys {
		reasonViews = append(reasonViews, map[string]any{
			"reason": key, "label": qoeLabel(locale, qoeReasonLabels, key), "count": reasonCounts[key],
		})
	}
	var worstRows []qoeRow
	for _, row := range allRows {
		if row.Undisturbed.Valid && !row.Undisturbed.Bool {
			worstRows = append(worstRows, row)
		}
	}
	sort.SliceStable(worstRows, func(i, j int) bool {
		gi, wi := qoeSeverity(worstRows[i])
		gj, wj := qoeSeverity(worstRows[j])
		if gi != gj {
			return gi > gj
		}
		return wi > wj
	})
	if worst < 0 {
		worst = 0
	}
	if int(worst) < len(worstRows) {
		worstRows = worstRows[:worst]
	}
	worstViews := make([]map[string]any, 0, len(worstRows))
	for _, row := range worstRows {
		worstViews = append(worstViews, qoeCompact(row))
	}
	var groupByArg any
	if groupByColumn != "" {
		groupByArg = groupByColumn
	}
	writeOK(w, map[string]any{
		"days":        days,
		"since":       formatNaiveUTC(since),
		"include_lab": includeLab,
		"group_by":    groupByArg,
		"overall":     overall,
		"groups":      groupViews,
		"reasons":     reasonViews,
		"worst":       worstViews,
	}, "success")
}

func anySliceStrings(v any) []string {
	var out []string
	switch arr := v.(type) {
	case []any:
		for _, item := range arr {
			out = append(out, fmt.Sprint(item))
		}
	case []string:
		return arr
	}
	return out
}
