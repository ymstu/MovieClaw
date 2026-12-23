package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func m3Now() string { return settings.FormatDBTime(time.Now().UTC()) }

func m3APITime(raw string) any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	return formatAPIRaw(raw)
}

func m3APITimePtr(raw sql.NullString) any {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	return formatAPIRaw(raw.String)
}

func m3StringPtr(raw sql.NullString) any {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	return raw.String
}

func m3IntPtr(raw sql.NullInt64) any {
	if !raw.Valid {
		return nil
	}
	return raw.Int64
}

func jsonTextOf(v any) string {
	if v == nil {
		return "null"
	}
	b, err := json.Marshal(v)
	if err != nil {
		return "null"
	}
	return string(b)
}

func parseJSONArray(raw string) []any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var out []any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func parseJSONObjectRaw(raw string) map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil
	}
	return out
}

func parseIntSliceRaw(raw string) []int {
	out := []int{}
	for _, v := range parseJSONArray(raw) {
		if n, ok := decodeJSONNumberInt(v); ok {
			out = append(out, int(n))
		}
	}
	return out
}

func intSliceJSON(v []int) string {
	if v == nil {
		v = []int{}
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// ---------------------------------------------------------------------------
// Row models
// ---------------------------------------------------------------------------

type subRow struct {
	ID                int64
	MediaItemID       int64
	Kind              string
	SelectedSeasons   []int
	FollowFuture      bool
	RuleSetID         sql.NullInt64
	Status            string
	LibraryID         sql.NullInt64
	CreatedByMemberID sql.NullInt64
	LastActivityAt    string
	SelectionMode     string
	SmartPolicy       sql.NullString
	EpisodeFloors     sql.NullString
	EpisodeEvidence   sql.NullString
	SmartOverrides    sql.NullString
	EpisodeCaps       sql.NullString
	CreatedAt         string
	UpdatedAt         string
}

const subCols = `id, media_item_id, kind, selected_seasons, follow_future, rule_set_id, status,
 library_id, created_by_member_id, last_activity_at, selection_mode, smart_policy,
 episode_floors, episode_evidence, smart_overrides, episode_caps, created_at, updated_at`

func scanSubRow(scanner interface{ Scan(...any) error }) (*subRow, error) {
	var r subRow
	var seasonsRaw string
	var follow int64
	err := scanner.Scan(&r.ID, &r.MediaItemID, &r.Kind, &seasonsRaw, &follow, &r.RuleSetID,
		&r.Status, &r.LibraryID, &r.CreatedByMemberID, &r.LastActivityAt, &r.SelectionMode,
		&r.SmartPolicy, &r.EpisodeFloors, &r.EpisodeEvidence, &r.SmartOverrides, &r.EpisodeCaps,
		&r.CreatedAt, &r.UpdatedAt)
	if err != nil {
		return nil, err
	}
	r.FollowFuture = follow != 0
	r.SelectedSeasons = parseIntSliceRaw(seasonsRaw)
	return &r, nil
}

func (a *App) getSubRow(ctx context.Context, id int64) (*subRow, error) {
	row, err := scanSubRow(a.DB.SQL.QueryRowContext(ctx, "SELECT "+subCols+" FROM subscription WHERE id = ?", id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return row, err
}

func (a *App) getSubRowByMediaItem(ctx context.Context, mediaItemID int64) (*subRow, error) {
	row, err := scanSubRow(a.DB.SQL.QueryRowContext(ctx, "SELECT "+subCols+" FROM subscription WHERE media_item_id = ?", mediaItemID))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return row, err
}

func (a *App) listSubRows(ctx context.Context, kind string) ([]*subRow, error) {
	query := "SELECT " + subCols + " FROM subscription"
	args := []any{}
	if kind != "" {
		query += " WHERE kind = ?"
		args = append(args, kind)
	}
	query += " ORDER BY last_activity_at DESC, id DESC"
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*subRow
	for rows.Next() {
		row, err := scanSubRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

type mediaItemRow struct {
	ID            int64
	Kind          string
	TMDBID        sql.NullInt64
	DoubanID      sql.NullString
	Title         string
	OriginalTitle string
	EnglishTitle  sql.NullString
	Year          sql.NullInt64
	Status        sql.NullString
	PosterPath    sql.NullString
	BackdropPath  sql.NullString
	LogoPath      sql.NullString
	PosterFile    sql.NullString
	BackdropFile  sql.NullString
	LogoFile      sql.NullString
	ReleaseDate   sql.NullString
	OriginalLang  sql.NullString
	OriginCountry sql.NullString
	Studios       sql.NullString
	SeriesKey     sql.NullString
	Runtime       sql.NullInt64
}

const mediaItemCols = `mi.id, mi.kind, mi.tmdb_id, mi.douban_id, mi.title, mi.original_title,
 mi.english_title, mi.year, mi.status, mi.poster_path, mi.backdrop_path, mi.logo_path,
 mm.poster_file, mm.backdrop_file, mm.logo_file, mm.release_date, mm.original_language,
 mm.origin_countries, mm.studios, mm.series_key, mm.runtime_minutes`

func scanMediaItemRow(scanner interface{ Scan(...any) error }) (*mediaItemRow, error) {
	var r mediaItemRow
	err := scanner.Scan(&r.ID, &r.Kind, &r.TMDBID, &r.DoubanID, &r.Title, &r.OriginalTitle,
		&r.EnglishTitle, &r.Year, &r.Status, &r.PosterPath, &r.BackdropPath, &r.LogoPath,
		&r.PosterFile, &r.BackdropFile, &r.LogoFile, &r.ReleaseDate, &r.OriginalLang,
		&r.OriginCountry, &r.Studios, &r.SeriesKey, &r.Runtime)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (a *App) getMediaItemRow(ctx context.Context, id int64) (*mediaItemRow, error) {
	row, err := scanMediaItemRow(a.DB.SQL.QueryRowContext(ctx,
		"SELECT "+mediaItemCols+" FROM media_item mi LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id WHERE mi.id = ?", id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return row, err
}

func (a *App) mediaBriefView(ctx context.Context, item *mediaItemRow) map[string]any {
	if item == nil {
		return nil
	}
	var tmdbID int64
	if item.TMDBID.Valid {
		tmdbID = item.TMDBID.Int64
	}
	poster := a.showcaseAssetOrTMDB(item.PosterFile, m3StrPtr(item.PosterPath), "w500")
	backdrop := a.showcaseAssetOrTMDB(item.BackdropFile, m3StrPtr(item.BackdropPath), "w1280")
	logo := a.showcaseAssetOrTMDB(item.LogoFile, m3StrPtr(item.LogoPath), "original")
	view := map[string]any{
		"media_item_id":  item.ID,
		"kind":           item.Kind,
		"tmdb_id":        tmdbID,
		"douban_id":      m3StringPtr(item.DoubanID),
		"title":          item.Title,
		"original_title": item.OriginalTitle,
		"english_title":  m3StringPtr(item.EnglishTitle),
		"year":           m3IntPtr(item.Year),
		"poster_url":     poster,
		"backdrop_url":   backdrop,
		"logo_url":       logo,
		"status":         m3StringPtr(item.Status),
	}
	return view
}

func m3StrPtr(raw sql.NullString) *string {
	if !raw.Valid || raw.String == "" {
		return nil
	}
	v := raw.String
	return &v
}

type seasonRow struct {
	ID           int64
	MediaItemID  int64
	SeasonNumber int
	Name         string
	AirDate      sql.NullString
	EpisodeCount sql.NullInt64
}

func (a *App) loadSeasons(ctx context.Context, itemID int64) ([]seasonRow, error) {
	rows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT id, media_item_id, season_number, name, air_date, episode_count FROM media_season WHERE media_item_id = ? ORDER BY season_number`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []seasonRow
	for rows.Next() {
		var s seasonRow
		if err := rows.Scan(&s.ID, &s.MediaItemID, &s.SeasonNumber, &s.Name, &s.AirDate, &s.EpisodeCount); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

type episodeRow struct {
	SeasonNumber  int
	EpisodeNumber int
	Name          sql.NullString
	AirDate       sql.NullString
	Runtime       sql.NullInt64
	StillPath     sql.NullString
	StillFile     sql.NullString
}

func (a *App) loadEpisodes(ctx context.Context, itemID int64) ([]episodeRow, error) {
	rows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT season_number, episode_number, name, air_date, runtime_minutes, still_path, still_file
		 FROM media_episode WHERE media_item_id = ? ORDER BY season_number, episode_number`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []episodeRow
	for rows.Next() {
		var e episodeRow
		if err := rows.Scan(&e.SeasonNumber, &e.EpisodeNumber, &e.Name, &e.AirDate, &e.Runtime, &e.StillPath, &e.StillFile); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

func episodeMaxBySeason(episodes []episodeRow) map[int]int {
	out := map[int]int{}
	for _, e := range episodes {
		if e.EpisodeNumber > out[e.SeasonNumber] {
			out[e.SeasonNumber] = e.EpisodeNumber
		}
	}
	return out
}

// airedCountBySeason counts episodes with a non-null air_date <= today.
func airedCountBySeason(episodes []episodeRow, today time.Time) map[int]int {
	out := map[int]int{}
	for _, e := range episodes {
		if !e.AirDate.Valid || strings.TrimSpace(e.AirDate.String) == "" {
			continue
		}
		d, err := parseDateOnly(e.AirDate.String)
		if err != nil {
			continue
		}
		if !d.After(today) {
			out[e.SeasonNumber]++
		}
	}
	return out
}

func parseDateOnly(raw string) (time.Time, error) {
	raw = strings.TrimSpace(raw)
	if len(raw) >= 10 {
		raw = raw[:10]
	}
	return time.Parse("2006-01-02", raw)
}

// parseDateTime accepts ISO and DB timestamp forms and returns UTC time.
func parseDateTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if t, err := settings.ParseDBTime(raw); err == nil {
		return t, true
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func (a *App) ownedUnits(ctx context.Context, itemID int64) (map[[2]int]bool, error) {
	rows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT DISTINCT season_number, episode_number FROM library_file WHERE media_item_id = ? AND state = 'in_place'`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[[2]int]bool{}
	for rows.Next() {
		var s, e int
		if err := rows.Scan(&s, &e); err != nil {
			return nil, err
		}
		out[[2]int{s, e}] = true
	}
	return out, rows.Err()
}

func (a *App) ownedCountBySeason(ctx context.Context, itemID int64) (map[int]int, error) {
	rows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT season_number, COUNT(DISTINCT episode_number) FROM library_file
		 WHERE media_item_id = ? AND state = 'in_place' GROUP BY season_number`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int]int{}
	for rows.Next() {
		var s, c int
		if err := rows.Scan(&s, &c); err != nil {
			return nil, err
		}
		out[s] = c
	}
	return out, rows.Err()
}

// ---------------------------------------------------------------------------
// Wanted rows
// ---------------------------------------------------------------------------

type wantedRow struct {
	ID                int64
	SubscriptionID    int64
	MediaItemID       int64
	SeasonNumber      int
	EpisodeNumber     int
	Status            string
	AirDate           sql.NullString
	Priority          int
	NextSearchAt      sql.NullString
	SearchAttempts    int
	LastSearchAt      sql.NullString
	GrabbedAt         sql.NullString
	InfoHash          sql.NullString
	DownloadedAt      sql.NullString
	ImportedAt        sql.NullString
	ReleaseForecast   sql.NullString
	InScope           bool
	Quality           sql.NullString
	LastRejectReason  sql.NullString
	GrabTitle         sql.NullString
	SelectionState    sql.NullString
	SelectionVersion  int
	SelectionMessages sql.NullString
	NextSelectionAt   sql.NullString
}

const wantedCols = `id, subscription_id, media_item_id, season_number, episode_number, status,
 air_date, priority, next_search_at, search_attempts, last_search_at, grabbed_at, info_hash,
 downloaded_at, imported_at, release_forecast, in_scope, quality, last_reject_reason, grab_title,
 selection_state, selection_version, selection_messages, next_selection_at`

func scanWantedRow(scanner interface{ Scan(...any) error }) (*wantedRow, error) {
	var w wantedRow
	var inScope int64
	err := scanner.Scan(&w.ID, &w.SubscriptionID, &w.MediaItemID, &w.SeasonNumber, &w.EpisodeNumber,
		&w.Status, &w.AirDate, &w.Priority, &w.NextSearchAt, &w.SearchAttempts, &w.LastSearchAt,
		&w.GrabbedAt, &w.InfoHash, &w.DownloadedAt, &w.ImportedAt, &w.ReleaseForecast, &inScope,
		&w.Quality, &w.LastRejectReason, &w.GrabTitle, &w.SelectionState, &w.SelectionVersion,
		&w.SelectionMessages, &w.NextSelectionAt)
	if err != nil {
		return nil, err
	}
	w.InScope = inScope != 0
	return &w, nil
}

func (a *App) loadWanted(ctx context.Context, subID int64, inScopeOnly bool) ([]*wantedRow, error) {
	query := "SELECT " + wantedCols + " FROM wanted_item WHERE subscription_id = ?"
	if inScopeOnly {
		query += " AND in_scope = 1"
	}
	query += " ORDER BY season_number, episode_number"
	rows, err := a.DB.SQL.QueryContext(ctx, query, subID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*wantedRow
	for rows.Next() {
		w, err := scanWantedRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func (a *App) getWantedRow(ctx context.Context, id int64) (*wantedRow, error) {
	w, err := scanWantedRow(a.DB.SQL.QueryRowContext(ctx, "SELECT "+wantedCols+" FROM wanted_item WHERE id = ?", id))
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return w, err
}

func (a *App) wantedCounts(ctx context.Context, subID int64) (map[string]int, error) {
	rows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT status, COUNT(*) FROM wanted_item WHERE subscription_id = ? AND in_scope = 1 GROUP BY status`, subID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]int{}
	for rows.Next() {
		var st string
		var n int
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

func wantedView(w *wantedRow, timing map[string]any) map[string]any {
	view := map[string]any{
		"id":                 w.ID,
		"season_number":      w.SeasonNumber,
		"episode_number":     w.EpisodeNumber,
		"status":             w.Status,
		"air_date":           nil,
		"priority":           w.Priority,
		"info_hash":          m3StringPtr(w.InfoHash),
		"next_search_at":     m3APITimePtr(w.NextSearchAt),
		"search_attempts":    w.SearchAttempts,
		"last_search_at":     m3APITimePtr(w.LastSearchAt),
		"release_forecast":   nil,
		"resource_timing":    timing,
		"grabbed_at":         m3APITimePtr(w.GrabbedAt),
		"downloaded_at":      m3APITimePtr(w.DownloadedAt),
		"imported_at":        m3APITimePtr(w.ImportedAt),
		"last_reject_reason": m3StringPtr(w.LastRejectReason),
		"grab_title":         m3StringPtr(w.GrabTitle),
		"upgrade":            nil,
		"selection_state":    nil,
		"selection_version":  w.SelectionVersion,
		"provisional":        false,
	}
	if w.AirDate.Valid && strings.TrimSpace(w.AirDate.String) != "" {
		view["air_date"] = strings.TrimSpace(w.AirDate.String)[:minInt(10, len(strings.TrimSpace(w.AirDate.String)))]
	}
	if w.ReleaseForecast.Valid && strings.TrimSpace(w.ReleaseForecast.String) != "" {
		view["release_forecast"] = parseJSONObjectRaw(w.ReleaseForecast.String)
	}
	if w.SelectionState.Valid && strings.TrimSpace(w.SelectionState.String) != "" {
		view["selection_state"] = parseJSONObjectRaw(w.SelectionState.String)
	}
	return view
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// ---------------------------------------------------------------------------
// Activities
// ---------------------------------------------------------------------------

type activityRow struct {
	ID             int64
	SubscriptionID int64
	WantedItemID   sql.NullInt64
	Type           string
	Message        string
	Payload        sql.NullString
	MessageKey     sql.NullString
	MessageParams  sql.NullString
	CreatedAt      string
}

func (a *App) loadActivities(ctx context.Context, subID int64, limit int) ([]*activityRow, error) {
	rows, err := a.DB.SQL.QueryContext(ctx,
		`SELECT id, subscription_id, wanted_item_id, type, message, payload, message_key, message_params, created_at
		 FROM subscription_activity WHERE subscription_id = ? ORDER BY id DESC LIMIT ?`, subID, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*activityRow
	for rows.Next() {
		var r activityRow
		if err := rows.Scan(&r.ID, &r.SubscriptionID, &r.WantedItemID, &r.Type, &r.Message,
			&r.Payload, &r.MessageKey, &r.MessageParams, &r.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func resolveStoredParam(locale string, v any) any {
	switch x := v.(type) {
	case map[string]any:
		if list, ok := x["message_list"]; ok {
			sepKey, _ := x["separator_key"].(string)
			if sepKey == "" {
				sepKey = "common.list.separator"
			}
			parts := []string{}
			if arr, ok := list.([]any); ok {
				for _, item := range arr {
					parts = append(parts, fmt.Sprint(resolveStoredParam(locale, item)))
				}
			}
			sep := i18n.T(locale, sepKey, nil)
			if sep == sepKey {
				sep = "、"
			}
			return strings.Join(parts, sep)
		}
		if key, ok := x["message_key"].(string); ok && key != "" {
			params, _ := x["message_params"].(map[string]any)
			if params == nil {
				params, _ = x["params"].(map[string]any)
			}
			resolved := resolveStoredParams(locale, params)
			return i18n.T(locale, key, resolved)
		}
		return x
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = resolveStoredParam(locale, item)
		}
		return out
	default:
		return v
	}
}

func resolveStoredParams(locale string, params map[string]any) map[string]any {
	if params == nil {
		return nil
	}
	out := make(map[string]any, len(params))
	for k, v := range params {
		out[k] = resolveStoredParam(locale, v)
	}
	return out
}

func renderStoredMessage(locale, message string, key sql.NullString, params sql.NullString) string {
	if key.Valid && key.String != "" {
		var p map[string]any
		if params.Valid && strings.TrimSpace(params.String) != "" {
			_ = json.Unmarshal([]byte(params.String), &p)
		}
		resolved := resolveStoredParams(locale, p)
		rendered := i18n.T(locale, key.String, resolved)
		if rendered != "" && rendered != key.String {
			return rendered
		}
	}
	return message
}

func activityView(locale string, r *activityRow) map[string]any {
	var payload map[string]any
	if r.Payload.Valid && strings.TrimSpace(r.Payload.String) != "" {
		_ = json.Unmarshal([]byte(r.Payload.String), &payload)
	}
	if payload == nil {
		payload = map[string]any{}
	}
	var key any
	if r.MessageKey.Valid && r.MessageKey.String != "" {
		key = r.MessageKey.String
	}
	var params any
	if r.MessageParams.Valid && strings.TrimSpace(r.MessageParams.String) != "" {
		params = parseJSONObjectRaw(r.MessageParams.String)
	}
	return map[string]any{
		"id":             r.ID,
		"type":           r.Type,
		"message":        renderStoredMessage(locale, r.Message, r.MessageKey, r.MessageParams),
		"message_key":    key,
		"message_params": params,
		"payload":        payload,
		"created_at":     m3APITime(r.CreatedAt),
		"wanted_item_id": m3IntPtr(r.WantedItemID),
	}
}

// addActivity records a subscription activity. params are rendered into the
// stored zh-Hans message and kept alongside message_key for re-rendering.
func (a *App) addActivity(ctx context.Context, subID int64, wantedID any, activityType, key string, params map[string]any, payload map[string]any) error {
	message := ""
	if key != "" {
		message = i18n.T("zh-Hans", key, resolveStoredParams("zh-Hans", params))
	}
	if payload == nil {
		payload = map[string]any{}
	}
	var wantedArg any
	if wantedID != nil {
		wantedArg = wantedID
	}
	var keyArg any
	var paramsArg any
	if key != "" {
		keyArg = key
	}
	if params == nil {
		params = map[string]any{}
	}
	paramsArg = jsonTextOf(params)
	now := m3Now()
	_, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO subscription_activity
		(created_at, updated_at, subscription_id, wanted_item_id, type, message, payload, message_key, message_params)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		now, now, subID, wantedArg, activityType, message, jsonTextOf(payload), keyArg, paramsArg)
	if err == nil {
		_, _ = a.DB.SQL.ExecContext(ctx, `UPDATE subscription SET last_activity_at = ? WHERE id = ?`, now, subID)
	}
	return err
}

// ---------------------------------------------------------------------------
// View assembly
// ---------------------------------------------------------------------------

func progressView(counts map[string]int) map[string]any {
	wanted := counts["wanted"]
	grabbed := counts["grabbed"]
	downloaded := counts["downloaded"]
	imported := counts["imported"]
	return map[string]any{
		"total":      wanted + grabbed + downloaded + imported,
		"wanted":     wanted,
		"grabbed":    grabbed,
		"downloaded": downloaded,
		"imported":   imported,
		"upgrading":  0,
	}
}

func (a *App) seasonCollection(ctx context.Context, itemID int64, episodes []episodeRow, today time.Time) ([]map[string]any, map[int]int, error) {
	seasons, err := a.loadSeasons(ctx, itemID)
	if err != nil {
		return nil, nil, err
	}
	aired := airedCountBySeason(episodes, today)
	owned, err := a.ownedCountBySeason(ctx, itemID)
	if err != nil {
		return nil, nil, err
	}
	out := make([]map[string]any, 0, len(seasons))
	for _, s := range seasons {
		var airDate any
		if s.AirDate.Valid && strings.TrimSpace(s.AirDate.String) != "" {
			raw := strings.TrimSpace(s.AirDate.String)
			if len(raw) > 10 {
				raw = raw[:10]
			}
			airDate = raw
		}
		out = append(out, map[string]any{
			"season_number": s.SeasonNumber,
			"name":          s.Name,
			"air_date":      airDate,
			"episode_count": m3IntPtr(s.EpisodeCount),
			"aired_count":   aired[s.SeasonNumber],
			"owned_count":   owned[s.SeasonNumber],
		})
	}
	return out, aired, nil
}

func (a *App) subView(ctx context.Context, sub *subRow, item *mediaItemRow, counts map[string]int, collection []map[string]any) map[string]any {
	ruleSetID := int64(0)
	if sub.RuleSetID.Valid {
		ruleSetID = sub.RuleSetID.Int64
	}
	var smartPolicy any
	if sub.SelectionMode == "smart" && sub.SmartPolicy.Valid && strings.TrimSpace(sub.SmartPolicy.String) != "" {
		smartPolicy = parseJSONObjectRaw(sub.SmartPolicy.String)
	}
	return map[string]any{
		"id":                sub.ID,
		"media":             a.mediaBriefView(ctx, item),
		"status":            sub.Status,
		"selected_seasons":  sub.SelectedSeasons,
		"follow_future":     sub.FollowFuture,
		"rule_set_id":       ruleSetID,
		"selection_mode":    sub.SelectionMode,
		"smart_policy":      smartPolicy,
		"smart_status":      nil,
		"library_id":        m3IntPtr(sub.LibraryID),
		"progress":          progressView(counts),
		"season_collection": collection,
		"episode_windows":   nil,
		"created_at":        m3APITime(sub.CreatedAt),
		"updated_at":        m3APITime(sub.UpdatedAt),
	}
}

// ---------------------------------------------------------------------------
// Selection / floors / caps validation
// ---------------------------------------------------------------------------

const (
	m3FloorMax = 2000
	m3CapMax   = 2000
)

func validateSelection(kind string, selected []int, seasons []seasonRow) ([]int, error) {
	if kind == "movie" {
		if len(selected) > 0 {
			return nil, apperr.BadRequest("errors.subscription.movieSeasonsUnsupported", nil)
		}
		return []int{}, nil
	}
	known := map[int]bool{}
	for _, s := range seasons {
		known[s.SeasonNumber] = true
	}
	seen := map[int]bool{}
	var unknown []int
	for _, n := range selected {
		if !known[n] {
			if !seen[n] {
				unknown = append(unknown, n)
				seen[n] = true
			}
			continue
		}
		seen[n] = true
	}
	if len(unknown) > 0 {
		sort.Ints(unknown)
		parts := make([]string, len(unknown))
		for i, n := range unknown {
			parts[i] = strconv.Itoa(n)
		}
		return nil, apperr.BadRequest("errors.subscription.unknownSeasons", map[string]any{"seasons": strings.Join(parts, ",")})
	}
	out := make([]int, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Ints(out)
	return out, nil
}

func floorsOf(sub *subRow) map[int]int {
	out := map[int]int{}
	if !sub.EpisodeFloors.Valid || strings.TrimSpace(sub.EpisodeFloors.String) == "" {
		return out
	}
	raw := parseJSONObjectRaw(sub.EpisodeFloors.String)
	for k, v := range raw {
		s, err1 := strconv.Atoi(strings.TrimSpace(k))
		n, ok := decodeJSONNumberInt(v)
		if err1 == nil && ok && s > 0 && n > 0 {
			out[s] = int(n)
		}
	}
	return out
}

func floorsJSON(floors map[int]int) string {
	if len(floors) == 0 {
		return "null"
	}
	obj := map[string]int{}
	for k, v := range floors {
		obj[strconv.Itoa(k)] = v
	}
	return jsonTextOf(obj)
}

type episodeCap struct {
	Start int
	End   *int
}

func (c episodeCap) Covers(ep int) bool {
	if ep < c.Start {
		return false
	}
	return c.End == nil || ep <= *c.End
}

func capsOf(sub *subRow) map[int]episodeCap {
	out := map[int]episodeCap{}
	if !sub.EpisodeCaps.Valid || strings.TrimSpace(sub.EpisodeCaps.String) == "" {
		return out
	}
	raw := parseJSONObjectRaw(sub.EpisodeCaps.String)
	for k, v := range raw {
		season, err := strconv.Atoi(strings.TrimSpace(k))
		if err != nil || season <= 0 {
			continue
		}
		switch x := v.(type) {
		case map[string]any:
			start := 1
			if n, ok := decodeJSONNumberInt(x["start"]); ok && n > 0 {
				start = int(n)
			}
			var end *int
			if n, ok := decodeJSONNumberInt(x["end"]); ok && n > 0 {
				e := int(n)
				end = &e
			}
			out[season] = episodeCap{Start: start, End: end}
		default:
			if n, ok := decodeJSONNumberInt(x); ok && n > 0 {
				e := int(n)
				out[season] = episodeCap{Start: 1, End: &e}
			}
		}
	}
	return out
}

func capsJSON(caps map[int]episodeCap) string {
	if len(caps) == 0 {
		return "null"
	}
	obj := map[string]any{}
	for season, c := range caps {
		var end any
		if c.End != nil {
			end = *c.End
		}
		obj[strconv.Itoa(season)] = map[string]any{"start": c.Start, "end": end}
	}
	return jsonTextOf(obj)
}

func validateFloors(kind string, floors map[int]int, seasons []seasonRow, episodes []episodeRow) (map[int]int, error) {
	if len(floors) == 0 {
		return nil, nil
	}
	if kind != "tv" {
		return nil, apperr.BadRequest("errors.subscription.episodeAdjustmentTvOnly", nil)
	}
	valid := map[int]bool{}
	for _, s := range seasons {
		valid[s.SeasonNumber] = true
	}
	knownMax := episodeMaxBySeason(episodes)
	cleaned := map[int]int{}
	for season, count := range floors {
		if !valid[season] {
			return nil, apperr.BadRequest("errors.subscription.seasonMissing", map[string]any{"number": season})
		}
		if count < 0 || count > m3FloorMax {
			return nil, apperr.BadRequest("errors.subscription.episodeFloorRange", map[string]any{"maximum": m3FloorMax})
		}
		if count > knownMax[season] {
			cleaned[season] = count
		}
	}
	if len(cleaned) == 0 {
		return nil, nil
	}
	return cleaned, nil
}

func validateCaps(kind string, caps map[int]episodeCap, seasons []seasonRow, episodes []episodeRow, floors map[int]int) (map[int]episodeCap, error) {
	if len(caps) == 0 {
		return nil, nil
	}
	if kind != "tv" {
		return nil, apperr.BadRequest("errors.subscriptionCaps.tvOnly", nil)
	}
	valid := map[int]bool{}
	for _, s := range seasons {
		valid[s.SeasonNumber] = true
	}
	knownMax := episodeMaxBySeason(episodes)
	cleaned := map[int]episodeCap{}
	for season, cap := range caps {
		if !valid[season] {
			return nil, apperr.BadRequest("errors.subscriptionCaps.unknownSeason", map[string]any{"season": season})
		}
		okRange := cap.Start >= 1 && cap.Start <= m3CapMax &&
			(cap.End == nil || (*cap.End >= cap.Start && *cap.End <= m3CapMax))
		if !okRange {
			return nil, apperr.BadRequest("errors.subscriptionCaps.range", map[string]any{"max": m3CapMax})
		}
		if cap.Start > 1 && cap.End != nil {
			return nil, apperr.BadRequest("errors.subscriptionCaps.oneShape", nil)
		}
		total := knownMax[season]
		if floors[season] > total {
			total = floors[season]
		}
		if cap.Start > total {
			return nil, apperr.BadRequest("errors.subscriptionCaps.noEpisode", map[string]any{"season": season, "episode": cap.Start})
		}
		if cap.Start == 1 && (cap.End == nil || *cap.End >= total) {
			continue
		}
		cleaned[season] = cap
	}
	if len(cleaned) == 0 {
		return nil, nil
	}
	return cleaned, nil
}

func tracksSeason(sub *subRow, season int) bool {
	if season == 0 {
		return containsInt(sub.SelectedSeasons, season)
	}
	return containsInt(sub.SelectedSeasons, season) || sub.FollowFuture
}

func containsInt(list []int, n int) bool {
	for _, v := range list {
		if v == n {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Expected units & scheduling
// ---------------------------------------------------------------------------

const (
	movieReleaseGrace   = 7 * 24 * time.Hour
	futureGrace         = 48 * time.Hour
	earlyReleaseTolDays = 2
	upcomingWindowDays  = 7
)

type expectedUnit struct {
	SeasonNumber  int
	EpisodeNumber int
	AirDate       *time.Time
	Provisional   bool
}

func lastAiredKey(episodes []episodeRow, on time.Time) *[2]int {
	var best *[2]int
	for _, e := range episodes {
		if e.SeasonNumber == 0 || !e.AirDate.Valid || strings.TrimSpace(e.AirDate.String) == "" {
			continue
		}
		d, err := parseDateOnly(e.AirDate.String)
		if err != nil || d.After(on) {
			continue
		}
		key := [2]int{e.SeasonNumber, e.EpisodeNumber}
		if best == nil || key[0] > best[0] || (key[0] == best[0] && key[1] > best[1]) {
			b := key
			best = &b
		}
	}
	return best
}

func expectedUnits(kind string, episodes []episodeRow, selected []int, followFuture bool, floors map[int]int, caps map[int]episodeCap, today time.Time) []expectedUnit {
	if kind == "movie" {
		return []expectedUnit{{SeasonNumber: 0, EpisodeNumber: 0}}
	}
	selectedSet := map[int]bool{}
	for _, s := range selected {
		selectedSet[s] = true
	}
	lastAired := lastAiredKey(episodes, today)
	unaired := func(key [2]int) bool {
		if lastAired == nil {
			return true
		}
		return key[0] > lastAired[0] || (key[0] == lastAired[0] && key[1] > lastAired[1])
	}
	var units []expectedUnit
	for _, e := range episodes {
		inSelected := selectedSet[e.SeasonNumber]
		if !inSelected && !followFuture {
			continue
		}
		var air *time.Time
		if e.AirDate.Valid && strings.TrimSpace(e.AirDate.String) != "" {
			if d, err := parseDateOnly(e.AirDate.String); err == nil {
				air = &d
			}
		}
		if inSelected {
			units = append(units, expectedUnit{SeasonNumber: e.SeasonNumber, EpisodeNumber: e.EpisodeNumber, AirDate: air})
		} else if e.SeasonNumber != 0 {
			key := [2]int{e.SeasonNumber, e.EpisodeNumber}
			if (air == nil && unaired(key)) || (air != nil && air.After(today)) {
				units = append(units, expectedUnit{SeasonNumber: e.SeasonNumber, EpisodeNumber: e.EpisodeNumber, AirDate: air})
			}
		}
	}
	knownMax := episodeMaxBySeason(episodes)
	var seasons []int
	for s := range floors {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	for _, season := range seasons {
		floor := floors[season]
		inSelected := selectedSet[season]
		if !inSelected && !(followFuture && season != 0) {
			continue
		}
		for number := knownMax[season] + 1; number <= floor; number++ {
			if inSelected || unaired([2]int{season, number}) {
				units = append(units, expectedUnit{SeasonNumber: season, EpisodeNumber: number, Provisional: true})
			}
		}
	}
	if len(caps) > 0 {
		filtered := units[:0]
		for _, u := range units {
			if cap, ok := caps[u.SeasonNumber]; ok && !cap.Covers(u.EpisodeNumber) {
				continue
			}
			filtered = append(filtered, u)
		}
		units = filtered
	}
	return units
}

func scheduleFor(kind string, unit expectedUnit, now time.Time) (*time.Time, int) {
	if kind == "movie" {
		return &now, 0
	}
	if unit.Provisional {
		return &now, 0
	}
	if unit.AirDate == nil {
		return nil, 0
	}
	today := siteDate(now)
	if !unit.AirDate.After(today) {
		return &now, 0
	}
	firstDue := time.Date(unit.AirDate.Year(), unit.AirDate.Month(), unit.AirDate.Day(), 0, 0, 0, 0, time.UTC).Add(futureGrace)
	return &firstDue, 10
}

func movieSchedule(releaseDate *time.Time, status string, now time.Time) (*time.Time, int) {
	if releaseDate != nil {
		availableAt := time.Date(releaseDate.Year(), releaseDate.Month(), releaseDate.Day(), 0, 0, 0, 0, time.UTC).Add(movieReleaseGrace)
		if !availableAt.After(now) {
			return &now, 0
		}
		return &availableAt, 10
	}
	if status == "" || status == "Released" {
		return &now, 0
	}
	return nil, 0
}

var siteLocation = func() *time.Location {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		return time.FixedZone("CST", 8*3600)
	}
	return loc
}()

func siteDate(t time.Time) time.Time {
	local := t.In(siteLocation)
	return time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, time.UTC)
}

// ---------------------------------------------------------------------------
// Permission helpers
// ---------------------------------------------------------------------------

func requireSubscribeCapability(w http.ResponseWriter, r *http.Request, p *auth.Principal) bool {
	if p == nil {
		return false
	}
	if p.IsAdmin {
		return true
	}
	if p.Member != nil && p.Member.AllowSubscribe {
		return true
	}
	writeAppError(w, r, localeFrom(r), apperr.Forbidden("errors.auth.subscriptionPermission", nil))
	return false
}

func requireDirectDownloadCapability(w http.ResponseWriter, r *http.Request, p *auth.Principal) bool {
	if p == nil {
		return false
	}
	if p.IsAdmin {
		return true
	}
	if p.Member != nil && p.Member.AllowDirectDownload {
		return true
	}
	writeAppError(w, r, localeFrom(r), apperr.Forbidden("errors.auth.downloadPermission", nil))
	return false
}

func requireAdminPrincipal(w http.ResponseWriter, r *http.Request, p *auth.Principal) bool {
	if p != nil && p.IsAdmin {
		return true
	}
	writeAppError(w, r, localeFrom(r), apperr.Forbidden("errors.auth.adminRequired", nil))
	return false
}

func memberIDOf(p *auth.Principal) *int64 {
	if p == nil || p.IsAdmin {
		return nil
	}
	id := p.MemberID
	return &id
}

func (a *App) assertCanView(ctx context.Context, sub *subRow, memberID *int64) error {
	if memberID == nil {
		return nil
	}
	if sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == *memberID {
		return nil
	}
	var n int
	if err := a.DB.SQL.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM subscription_follower WHERE subscription_id = ? AND member_id = ?`, sub.ID, *memberID).Scan(&n); err != nil {
		return err
	}
	if n > 0 {
		return nil
	}
	return apperr.NotFound("errors.subscription.missing", map[string]any{"id": sub.ID})
}

func (a *App) assertCanManage(sub *subRow, memberID *int64) error {
	if memberID == nil {
		return nil
	}
	if sub.CreatedByMemberID.Valid && sub.CreatedByMemberID.Int64 == *memberID {
		return nil
	}
	return apperr.Forbidden("errors.subscription.editPermission", nil)
}
