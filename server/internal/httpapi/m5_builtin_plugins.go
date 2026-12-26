package httpapi

import (
	"context"
	"database/sql"
	"net/http"

	"github.com/movieclaw/movieclaw/server/internal/downloaders"
	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
)

func builtinDownloaderPluginID(clientType string) (string, bool) {
	switch normalizeClientType(clientType) {
	case "qbittorrent":
		return pluginhost.BuiltinQBittorrent, true
	case "transmission":
		return pluginhost.BuiltinTransmission, true
	case "clouddrive2":
		return pluginhost.BuiltinCloudDrive2, true
	}
	return "", false
}

func (a *App) downloaderTypeAvailable(ctx context.Context, clientType string) bool {
	id, ok := builtinDownloaderPluginID(clientType)
	if !ok {
		return false
	}
	if a.PluginHost == nil {
		return true
	}
	return a.PluginHost.IsBuiltinEnabled(ctx, id)
}

func (a *App) availableDownloaderTypes(ctx context.Context) []downloaders.TypeInfo {
	out := make([]downloaders.TypeInfo, 0, 3)
	for _, info := range downloaders.Types() {
		if a.downloaderTypeAvailable(ctx, info.Type) {
			out = append(out, info)
		}
	}
	return out
}

func (a *App) mediaRef(ctx context.Context, itemID int64) (map[string]any, bool) {
	var kind, title string
	var originalTitle, imdbID sql.NullString
	var year, tmdbID sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx,
		`SELECT kind, title, original_title, year, tmdb_id, imdb_id FROM media_item WHERE id = ?`, itemID).
		Scan(&kind, &title, &originalTitle, &year, &tmdbID, &imdbID)
	if err != nil {
		return nil, false
	}
	ref := map[string]any{
		"id": itemID, "kind": kind, "title": title,
		"original_title": nil, "year": nil, "tmdb_id": nil, "imdb_id": nil,
	}
	if originalTitle.Valid && originalTitle.String != "" {
		ref["original_title"] = originalTitle.String
	}
	if year.Valid {
		ref["year"] = year.Int64
	}
	if tmdbID.Valid {
		ref["tmdb_id"] = tmdbID.Int64
	}
	if imdbID.Valid && imdbID.String != "" {
		ref["imdb_id"] = imdbID.String
	}
	return ref, true
}

func clientRefForRequest(r *http.Request, deviceID string) map[string]any {
	info := webClientInfo(deviceID, r.UserAgent())
	ref := map[string]any{
		"name": info.Name, "device_name": info.DeviceName,
		"device_id": info.DeviceID, "version": nil,
	}
	if info.Version != "" {
		ref["version"] = info.Version
	}
	return ref
}

func (a *App) emitItemEvent(ctx context.Context, name string, memberID, itemID int64, season, episode *int, client map[string]any, extra map[string]any) {
	if a.Events == nil {
		return
	}
	media, ok := a.mediaRef(ctx, itemID)
	if !ok {
		return
	}
	var seasonVal, episodeVal any
	if season != nil {
		seasonVal = *season
	}
	if episode != nil {
		episodeVal = *episode
	}
	payload := map[string]any{
		"member_id": memberID, "media": media,
		"season": seasonVal, "episode": episodeVal, "client": client,
	}
	for k, v := range extra {
		payload[k] = v
	}
	_, _ = a.Events.Emit(ctx, events.EmitArg{
		Name: name, Version: "2.0", Payload: payload, OriginKind: "library",
	})
}

func (a *App) emitPlaybackStarted(ctx context.Context, memberID, itemID int64, season, episode int64, fileID *int64, positionMs, durationMs *int64, client map[string]any) {
	var s, e *int
	if season > 0 || episode > 0 {
		sv, ev := int(season), int(episode)
		s, e = &sv, &ev
	}
	var fileVal, posVal, durVal any
	if fileID != nil {
		fileVal = *fileID
	}
	if positionMs != nil {
		posVal = *positionMs
	}
	if durationMs != nil {
		durVal = *durationMs
	}
	var unit any
	if s != nil && e != nil {
		unit = map[string]any{"season": *s, "episode": *e}
	}
	a.emitItemEvent(ctx, "playback.started", memberID, itemID, s, e, client, map[string]any{
		"unit": unit, "file_id": fileVal, "position_ms": posVal, "duration_ms": durVal,
		"played": false, "play_count": 0,
	})
}

func (a *App) emitFavoriteChanged(ctx context.Context, memberID, itemID int64, season, episode *int64, favorite bool, client map[string]any) {
	if !favorite {
		return
	}
	var kind string
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT kind FROM media_item WHERE id = ?`, itemID).Scan(&kind); err != nil {
		return
	}
	level := "series"
	var s, e *int
	if kind == "movie" {
		level = "movie"
	} else if season != nil && episode != nil {
		level = "episode"
		sv, ev := int(*season), int(*episode)
		s, e = &sv, &ev
	} else if season != nil {
		level = "season"
		sv := int(*season)
		s = &sv
	}
	a.emitItemEvent(ctx, "library.item.favorited", memberID, itemID, s, e, client, map[string]any{"level": level})
}
