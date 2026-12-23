package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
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
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// --- shared helpers ---

func normalizeUTCTime(t time.Time) time.Time {
	return t.UTC().Truncate(time.Microsecond)
}

func parseDateTimeValue(v any) (time.Time, bool) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, false
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return normalizeUTCTime(t), true
		}
	}
	return time.Time{}, false
}

func strictJSONInt(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil && math.Trunc(f) == f {
			return int64(f), true
		}
	case float64:
		if math.Trunc(x) == x {
			return int64(x), true
		}
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func nullableIntArg(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}

func truncateRunes(s string, limit int) string {
	if limit <= 0 || len([]rune(s)) <= limit {
		return s
	}
	r := []rune(s)
	if limit == 0 {
		return ""
	}
	return string(r[:limit])
}

func tailRunes(s string, limit int) string {
	r := []rune(s)
	if len(r) <= limit {
		return s
	}
	return string(r[len(r)-limit:])
}

// --- history ---

type mediaActivityTarget struct {
	MediaItemID   int64   `json:"media_item_id"`
	LibraryID     *int64  `json:"library_id"`
	Browsable     bool    `json:"browsable"`
	Kind          string  `json:"kind"`
	Title         string  `json:"title"`
	Year          *int    `json:"year"`
	PosterURL     *string `json:"poster_url"`
	SeasonNumber  int64   `json:"season_number"`
	EpisodeNumber int64   `json:"episode_number"`
	EpisodeTitle  *string `json:"episode_title"`
}

type playbackHistoryEntry struct {
	ID              int64               `json:"id"`
	MemberName      string              `json:"member_name"`
	Media           mediaActivityTarget `json:"media"`
	Client          string              `json:"client"`
	DeviceName      string              `json:"device_name"`
	StartedAt       string              `json:"started_at"`
	EndedAt         *string             `json:"ended_at"`
	WatchedMs       int64               `json:"watched_ms"`
	StartPositionMs int64               `json:"start_position_ms"`
	EndPositionMs   int64               `json:"end_position_ms"`
	DurationMs      *int64              `json:"duration_ms"`
	ProgressPercent *int                `json:"progress_percent"`
	Completed       bool                `json:"completed"`
}

type playbackHistoryView struct {
	Entries     []playbackHistoryEntry `json:"entries"`
	HiddenCount int                    `json:"hidden_count"`
	HasMore     bool                   `json:"has_more"`
	NextCursor  *int64                 `json:"next_cursor"`
}

func parseHistoryQueryInt(q map[string][]string, name string, minVal, maxVal int64) (*int64, []map[string]any) {
	vals, ok := q[name]
	if !ok || len(vals) == 0 || strings.TrimSpace(vals[0]) == "" {
		return nil, nil
	}
	raw := strings.TrimSpace(vals[0])
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil, []map[string]any{detail("int_parsing", []string{"query", name}, "Input should be a valid integer", raw)}
	}
	if n < minVal {
		return nil, []map[string]any{detail("greater_than_equal", []string{"query", name}, fmt.Sprintf("Input should be greater than or equal to %d", minVal), raw)}
	}
	if maxVal > 0 && n > maxVal {
		return nil, []map[string]any{detail("less_than_equal", []string{"query", name}, fmt.Sprintf("Input should be less than or equal to %d", maxVal), raw)}
	}
	return &n, nil
}

func playlistPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimRight(strings.Repeat("?,", n), ",")
}

func int64Args(ids []int64) []any {
	out := make([]any, len(ids))
	for i, id := range ids {
		out[i] = id
	}
	return out
}

type playbackHistoryRow struct {
	ID              int64
	MemberID        int64
	MediaItemID     int64
	Kind            string
	Title           string
	SeasonNumber    int64
	EpisodeNumber   int64
	Client          string
	DeviceName      string
	StartedAt       time.Time
	LastSeenAt      time.Time
	StartedRaw      string
	EndedAt         *time.Time
	StartPositionMs int64
	EndPositionMs   int64
	WatchedMs       int64
	Completed       bool
}

type histItem struct {
	Kind            string
	Title           string
	Year            sql.NullInt64
	PosterPath      sql.NullString
	ScrapeLibraryID sql.NullInt64
}

type histMeta struct {
	RuntimeMinutes sql.NullInt64
	PosterFile     sql.NullString
}

type histEpisode struct {
	Name           string
	RuntimeMinutes sql.NullInt64
}

type histFile struct {
	ID              int64
	LibraryID       int64
	DurationSeconds sql.NullInt64
}

func (a *App) handlePlaybackHistoryList(w http.ResponseWriter, r *http.Request) {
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
	limit := int64(50)
	lp, details := parseHistoryQueryInt(q, "limit", 1, 200)
	days, d1 := parseHistoryQueryInt(q, "days", 1, 365)
	before, d2 := parseHistoryQueryInt(q, "before", 1, 0)
	memberID, d3 := parseHistoryQueryInt(q, "member_id", 0, 0)
	details = append(details, d1...)
	details = append(details, d2...)
	details = append(details, d3...)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if lp != nil {
		limit = *lp
	}
	scope := strings.TrimSpace(q.Get("scope"))
	if scope == "" {
		scope = "visible"
	}
	if scope != "visible" && scope != "all" {
		validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "scope"}, "Input should be 'visible' or 'all'", scope)})
		return
	}

	now := time.Now().UTC()
	query := `SELECT id, member_id, media_item_id, kind, title, season_number, episode_number,
       client, device_name, started_at, last_seen_at, ended_at, start_position_ms,
       end_position_ms, watched_ms, completed
FROM playback_log`
	var conds []string
	var args []any
	if days != nil {
		conds = append(conds, "started_at >= ?")
		args = append(args, settings.FormatDBTime(now.Add(-time.Duration(*days)*24*time.Hour)))
	}
	if memberID != nil {
		conds = append(conds, "member_id = ?")
		args = append(args, *memberID)
	}
	if before != nil {
		var anchorStarted time.Time
		var anchorID int64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT started_at, id FROM playback_log WHERE id = ?`, *before).Scan(&anchorStarted, &anchorID)
		if err == nil {
			anchorRaw := settings.FormatDBTime(anchorStarted)
			conds = append(conds, "(started_at < ? OR (started_at = ? AND id < ?))")
			args = append(args, anchorRaw, anchorRaw, anchorID)
		} else if !errors.Is(err, sql.ErrNoRows) {
			writeAppError(w, r, locale, err)
			return
		}
	}
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += " ORDER BY started_at DESC, id DESC LIMIT ?"
	args = append(args, limit+1)
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	var logs []playbackHistoryRow
	for rows.Next() {
		var row playbackHistoryRow
		var startedRaw, lastSeenRaw string
		var endedRaw sql.NullString
		var completed int64
		if err := rows.Scan(&row.ID, &row.MemberID, &row.MediaItemID, &row.Kind, &row.Title,
			&row.SeasonNumber, &row.EpisodeNumber, &row.Client, &row.DeviceName,
			&startedRaw, &lastSeenRaw, &endedRaw, &row.StartPositionMs, &row.EndPositionMs,
			&row.WatchedMs, &completed); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		st, err := settings.ParseDBTime(startedRaw)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		lst, err := settings.ParseDBTime(lastSeenRaw)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		row.StartedAt = st
		row.StartedRaw = startedRaw
		row.LastSeenAt = lst
		row.Completed = completed != 0
		if endedRaw.Valid && strings.TrimSpace(endedRaw.String) != "" {
			t, err := settings.ParseDBTime(endedRaw.String)
			if err != nil {
				writeAppError(w, r, locale, err)
				return
			}
			row.EndedAt = &t
		}
		logs = append(logs, row)
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	hasMore := int64(len(logs)) > limit
	if hasMore {
		logs = logs[:limit]
	}
	var nextCursor *int64
	if hasMore && len(logs) > 0 {
		cursor := logs[len(logs)-1].ID
		nextCursor = &cursor
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	foldHidden := scope == "visible"
	targets, durations, err := a.loadHistoryTargets(ctx, logs, visible, foldHidden)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberIDSet := map[int64]bool{}
	for _, row := range logs {
		memberIDSet[row.MemberID] = true
	}
	names, err := a.playbackMemberNames(ctx, memberIDSet, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	entries := make([]playbackHistoryEntry, 0, len(logs))
	hidden := 0
	for _, row := range logs {
		unit := playbackUnit{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		target := targets[unit]
		if target == nil {
			hidden++
			continue
		}
		duration := durations[unit]
		var progress *int
		if duration != nil {
			progress = playbackProgressPercent(row.EndPositionMs, duration)
		}
		var endedAt *string
		if row.EndedAt != nil {
			v := settings.FormatAPITime(*row.EndedAt)
			endedAt = &v
		} else if now.Sub(row.LastSeenAt) > 300*time.Second {
			v := settings.FormatAPITime(row.LastSeenAt)
			endedAt = &v
		}
		entries = append(entries, playbackHistoryEntry{
			ID:              row.ID,
			MemberName:      names[row.MemberID],
			Media:           *target,
			Client:          row.Client,
			DeviceName:      row.DeviceName,
			StartedAt:       settings.FormatAPITime(row.StartedAt),
			EndedAt:         endedAt,
			WatchedMs:       row.WatchedMs,
			StartPositionMs: row.StartPositionMs,
			EndPositionMs:   row.EndPositionMs,
			DurationMs:      duration,
			ProgressPercent: progress,
			Completed:       playbackLogFinished(row, duration),
		})
	}
	writeOK(w, playbackHistoryView{
		Entries: entries, HiddenCount: hidden, HasMore: hasMore, NextCursor: nextCursor,
	}, "success")
}

func playbackProgressPercent(positionMs int64, durationMs *int64) *int {
	if positionMs <= 0 || durationMs == nil || *durationMs <= 0 {
		return nil
	}
	v := int(math.RoundToEven(float64(positionMs) * 100 / float64(*durationMs)))
	if v < 1 {
		v = 1
	}
	if v > 99 {
		v = 99
	}
	return &v
}

func playbackLogReachedEnd(row playbackHistoryRow, durationMs *int64) bool {
	if row.Completed {
		return true
	}
	if durationMs == nil || *durationMs <= 0 {
		return false
	}
	return row.EndPositionMs*100 >= *durationMs*90 || row.EndPositionMs >= *durationMs-1000
}

func playbackLogFinished(row playbackHistoryRow, durationMs *int64) bool {
	if !playbackLogReachedEnd(row, durationMs) {
		return false
	}
	span := row.EndPositionMs - row.StartPositionMs
	if span < 0 {
		span = 0
	}
	return row.WatchedMs > 0 && row.WatchedMs*3 >= span
}

func (a *App) playbackMemberNames(ctx context.Context, ids map[int64]bool, locale string) (map[int64]string, error) {
	out := map[int64]string{}
	if ids[0] {
		admin, err := a.Store.GetAdmin(ctx)
		if err != nil {
			return nil, err
		}
		out[0] = admin.Username
	}
	if ids[-1] {
		out[-1] = i18n.T(locale, "activity.playbackLabels.shareGuest", nil)
	}
	realIDs := make([]int64, 0)
	for id := range ids {
		if id > 0 {
			realIDs = append(realIDs, id)
		}
	}
	if len(realIDs) > 0 {
		q := `SELECT id, username FROM member WHERE id IN (` + playlistPlaceholders(len(realIDs)) + `)`
		rows, err := a.DB.SQL.QueryContext(ctx, q, int64Args(realIDs)...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var username string
			if err := rows.Scan(&id, &username); err != nil {
				_ = rows.Close()
				return nil, err
			}
			out[id] = username
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = rows.Close()
	}
	for id := range ids {
		if _, ok := out[id]; !ok {
			out[id] = i18n.T(locale, "activity.playbackLabels.member", map[string]any{"id": id})
		}
	}
	return out, nil
}

func (a *App) loadHistoryTargets(ctx context.Context, logs []playbackHistoryRow, visible map[int64]bool, foldHidden bool) (map[playbackUnit]*mediaActivityTarget, map[playbackUnit]*int64, error) {
	targets := map[playbackUnit]*mediaActivityTarget{}
	durations := map[playbackUnit]*int64{}
	if len(logs) == 0 {
		return targets, durations, nil
	}
	unitSet := map[playbackUnit]bool{}
	itemSet := map[int64]bool{}
	byUnit := map[playbackUnit]playbackHistoryRow{}
	for _, row := range logs {
		u := playbackUnit{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		unitSet[u] = true
		itemSet[row.MediaItemID] = true
		byUnit[u] = row
	}
	units := make([]playbackUnit, 0, len(unitSet))
	for u := range unitSet {
		units = append(units, u)
	}
	items := make([]int64, 0, len(itemSet))
	for id := range itemSet {
		items = append(items, id)
	}

	itemRows := map[int64]histItem{}
	if len(items) > 0 {
		q := `SELECT id, kind, title, year, poster_path, scrape_library_id FROM media_item WHERE id IN (` + playlistPlaceholders(len(items)) + `)`
		rows, err := a.DB.SQL.QueryContext(ctx, q, int64Args(items)...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var it histItem
			var id int64
			if err := rows.Scan(&id, &it.Kind, &it.Title, &it.Year, &it.PosterPath, &it.ScrapeLibraryID); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			itemRows[id] = it
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	}

	metaRows := map[int64]histMeta{}
	if len(items) > 0 {
		q := `SELECT media_item_id, runtime_minutes, poster_file FROM media_metadata WHERE media_item_id IN (` + playlistPlaceholders(len(items)) + `)`
		rows, err := a.DB.SQL.QueryContext(ctx, q, int64Args(items)...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var id int64
			var m histMeta
			if err := rows.Scan(&id, &m.RuntimeMinutes, &m.PosterFile); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			metaRows[id] = m
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	}

	episodes := map[playbackUnit]histEpisode{}
	if len(units) > 0 {
		var ors []string
		var args []any
		for _, u := range units {
			ors = append(ors, "(media_item_id = ? AND season_number = ? AND episode_number = ?)")
			args = append(args, u.ItemID, u.Season, u.Episode)
		}
		q := `SELECT media_item_id, season_number, episode_number, name, runtime_minutes FROM media_episode WHERE ` + strings.Join(ors, " OR ")
		rows, err := a.DB.SQL.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var u playbackUnit
			var ep histEpisode
			if err := rows.Scan(&u.ItemID, &u.Season, &u.Episode, &ep.Name, &ep.RuntimeMinutes); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			episodes[u] = ep
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	}

	filesByUnit := map[playbackUnit][]histFile{}
	if len(units) > 0 {
		var ors []string
		var args []any
		for _, u := range units {
			ors = append(ors, "(media_item_id = ? AND season_number = ? AND episode_number = ?)")
			args = append(args, u.ItemID, u.Season, u.Episode)
		}
		q := `SELECT id, media_item_id, season_number, episode_number, library_id, duration_seconds FROM library_file WHERE state = 'in_place' AND (` + strings.Join(ors, " OR ") + `) ORDER BY id`
		rows, err := a.DB.SQL.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var u playbackUnit
			var f histFile
			if err := rows.Scan(&f.ID, &u.ItemID, &u.Season, &u.Episode, &f.LibraryID, &f.DurationSeconds); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			filesByUnit[u] = append(filesByUnit[u], f)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	}

	librariesByItem := map[int64]map[int64]bool{}
	if len(items) > 0 {
		q := `SELECT DISTINCT media_item_id, library_id FROM library_file WHERE media_item_id IN (` + playlistPlaceholders(len(items)) + `) AND library_id IS NOT NULL`
		rows, err := a.DB.SQL.QueryContext(ctx, q, int64Args(items)...)
		if err != nil {
			return nil, nil, err
		}
		for rows.Next() {
			var itemID, libID int64
			if err := rows.Scan(&itemID, &libID); err != nil {
				_ = rows.Close()
				return nil, nil, err
			}
			if librariesByItem[itemID] == nil {
				librariesByItem[itemID] = map[int64]bool{}
			}
			librariesByItem[itemID][libID] = true
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return nil, nil, err
		}
		_ = rows.Close()
	}

	for u := range unitSet {
		row := byUnit[u]
		item, exists := itemRows[u.ItemID]
		if !exists {
			kind := row.Kind
			if kind != "movie" && kind != "tv" && kind != "video" && kind != "photo" {
				kind = "video"
			}
			title := row.Title
			targets[u] = &mediaActivityTarget{
				MediaItemID: u.ItemID, LibraryID: nil, Browsable: false, Kind: kind, Title: title,
				Year: nil, PosterURL: nil, SeasonNumber: u.Season, EpisodeNumber: u.Episode, EpisodeTitle: nil,
			}
			durations[u] = nil
			continue
		}
		meta := metaRows[u.ItemID]
		ep, hasEp := episodes[u]
		files := filesByUnit[u]
		var chosen *histFile
		if len(files) > 0 {
			chosen = &files[0]
		}
		var dur *int64
		var maxSeconds int64
		for _, f := range files {
			if f.DurationSeconds.Valid && f.DurationSeconds.Int64 > maxSeconds {
				maxSeconds = f.DurationSeconds.Int64
			}
		}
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
		durations[u] = dur
		var libID *int64
		browsable := true
		hidden := false
		var preferred *int64
		if chosen != nil {
			v := chosen.LibraryID
			preferred = &v
		}
		libs := librariesByItem[u.ItemID]
		if len(libs) == 0 {
			if preferred != nil {
				v := *preferred
				libID = &v
			}
		} else {
			var allowed []int64
			for lid := range libs {
				if visible[lid] {
					allowed = append(allowed, lid)
				}
			}
			if len(allowed) > 0 {
				v := pickPlacementLibrary(allowed, preferred)
				libID = &v
				browsable = true
			} else {
				all := make([]int64, 0, len(libs))
				for lid := range libs {
					all = append(all, lid)
				}
				v := pickPlacementLibrary(all, preferred)
				libID = &v
				browsable = false
				hidden = foldHidden
			}
		}
		if hidden {
			targets[u] = nil
			continue
		}
		var episodeTitle *string
		if item.Kind == "tv" && hasEp {
			name := ep.Name
			episodeTitle = &name
		}
		poster := a.itemAssetURL(meta.PosterFile, nullStringVal(item.PosterPath))
		targets[u] = &mediaActivityTarget{
			MediaItemID: u.ItemID, LibraryID: libID, Browsable: browsable, Kind: item.Kind, Title: item.Title,
			Year: nullInt(item.Year), PosterURL: poster, SeasonNumber: u.Season, EpisodeNumber: u.Episode,
			EpisodeTitle: episodeTitle,
		}
	}
	return targets, durations, nil
}

func pickPlacementLibrary(candidates []int64, preferred *int64) int64 {
	if preferred != nil {
		for _, c := range candidates {
			if c == *preferred {
				return c
			}
		}
	}
	best := candidates[0]
	for _, c := range candidates[1:] {
		if c < best {
			best = c
		}
	}
	return best
}

// --- viewings (offline playback records) ---

type playbackViewingRecord struct {
	ViewingID       string
	MediaItemID     int64
	SeasonNumber    int64
	EpisodeNumber   int64
	FileID          *int64
	StartedAt       time.Time
	UpdatedAt       time.Time
	StartPositionMs int64
	PositionMs      int64
	WatchedMs       int64
	Completed       bool
	Ended           bool
	DurationMs      *int64
}

type playbackViewingsRequest struct {
	SentAt  time.Time
	Records []playbackViewingRecord
}

func parseViewingsRequest(obj map[string]any) (playbackViewingsRequest, []map[string]any) {
	var req playbackViewingsRequest
	var details []map[string]any
	if v, present := obj["sent_at"]; !present {
		details = append(details, detail("missing", []string{"body", "sent_at"}, "Field required", nil))
	} else if t, ok := parseDateTimeValue(v); !ok {
		details = append(details, detail("datetime_parsing", []string{"body", "sent_at"}, "Input should be a valid datetime", v))
	} else {
		req.SentAt = t
	}
	recRaw, present := obj["records"]
	if !present {
		details = append(details, detail("missing", []string{"body", "records"}, "Field required", nil))
		return req, details
	}
	recList, ok := recRaw.([]any)
	if !ok {
		details = append(details, detail("list_type", []string{"body", "records"}, "Input should be a valid list", recRaw))
		return req, details
	}
	if len(recList) > 100 {
		details = append(details, detail("too_long", []string{"body", "records"}, fmt.Sprintf("List should have at most 100 items after validation, not %d", len(recList)), recRaw))
		return req, details
	}
	for idx, raw := range recList {
		loc := []string{"body", "records", strconv.Itoa(idx)}
		recObj, ok := raw.(map[string]any)
		if !ok {
			details = append(details, detail("model_attributes_type", loc, "Input should be a valid dictionary or object to extract fields from", raw))
			continue
		}
		var rec playbackViewingRecord
		getString := func(name string, required bool, minLen, maxLen int, target *string) {
			v, present := recObj[name]
			if !present {
				if required {
					details = append(details, detail("missing", append(append([]string{}, loc...), name), "Field required", nil))
				}
				return
			}
			s, ok := v.(string)
			if !ok {
				details = append(details, detail("string_type", append(append([]string{}, loc...), name), "Input should be a valid string", v))
				return
			}
			n := utf8.RuneCountInString(s)
			if minLen > 0 && n < minLen {
				details = append(details, detail("string_too_short", append(append([]string{}, loc...), name), fmt.Sprintf("String should have at least %d characters", minLen), s))
				return
			}
			if maxLen > 0 && n > maxLen {
				details = append(details, detail("string_too_long", append(append([]string{}, loc...), name), fmt.Sprintf("String should have at most %d characters", maxLen), s))
				return
			}
			*target = s
		}
		getString("viewing_id", true, 8, 64, &rec.ViewingID)
		getIntReq := func(name string, target *int64, ge *int64) {
			v, present := recObj[name]
			if !present {
				details = append(details, detail("missing", append(append([]string{}, loc...), name), "Field required", nil))
				return
			}
			n, ok := strictJSONInt(v)
			if !ok {
				details = append(details, detail("int_parsing", append(append([]string{}, loc...), name), "Input should be a valid integer", v))
				return
			}
			if ge != nil && n < *ge {
				details = append(details, detail("greater_than_equal", append(append([]string{}, loc...), name), fmt.Sprintf("Input should be greater than or equal to %d", *ge), v))
				return
			}
			*target = n
		}
		getIntDefault := func(name string, target *int64, def int64, ge *int64, nullable bool) {
			v, present := recObj[name]
			if !present {
				*target = def
				return
			}
			if v == nil {
				if nullable {
					return
				}
				details = append(details, detail("int_type", append(append([]string{}, loc...), name), "Input should be a valid integer", v))
				return
			}
			n, ok := strictJSONInt(v)
			if !ok {
				details = append(details, detail("int_parsing", append(append([]string{}, loc...), name), "Input should be a valid integer", v))
				return
			}
			if ge != nil && n < *ge {
				details = append(details, detail("greater_than_equal", append(append([]string{}, loc...), name), fmt.Sprintf("Input should be greater than or equal to %d", *ge), v))
				return
			}
			*target = n
		}
		getIntReq("media_item_id", &rec.MediaItemID, nil)
		getIntDefault("season_number", &rec.SeasonNumber, 0, nil, false)
		getIntDefault("episode_number", &rec.EpisodeNumber, 0, nil, false)
		if v, present := recObj["file_id"]; present && v != nil {
			n, ok := strictJSONInt(v)
			if !ok {
				details = append(details, detail("int_parsing", append(append([]string{}, loc...), "file_id"), "Input should be a valid integer", v))
			} else {
				rec.FileID = &n
			}
		}
		parseTimeField := func(name string, target *time.Time) {
			v, present := recObj[name]
			if !present {
				details = append(details, detail("missing", append(append([]string{}, loc...), name), "Field required", nil))
				return
			}
			t, ok := parseDateTimeValue(v)
			if !ok {
				details = append(details, detail("datetime_parsing", append(append([]string{}, loc...), name), "Input should be a valid datetime", v))
				return
			}
			*target = t
		}
		parseTimeField("started_at", &rec.StartedAt)
		parseTimeField("updated_at", &rec.UpdatedAt)
		zero := int64(0)
		getIntDefault("start_position_ms", &rec.StartPositionMs, 0, &zero, false)
		getIntReq("position_ms", &rec.PositionMs, &zero)
		getIntDefault("watched_ms", &rec.WatchedMs, 0, &zero, false)
		if v, present := recObj["duration_ms"]; present && v != nil {
			n, ok := strictJSONInt(v)
			if !ok {
				details = append(details, detail("int_parsing", append(append([]string{}, loc...), "duration_ms"), "Input should be a valid integer", v))
			} else if n < 0 {
				details = append(details, detail("greater_than_equal", append(append([]string{}, loc...), "duration_ms"), "Input should be greater than or equal to 0", v))
			} else {
				rec.DurationMs = &n
			}
		}
		parseBool := func(name string, target *bool) {
			v, present := recObj[name]
			if !present {
				return
			}
			b, ok := v.(bool)
			if !ok {
				details = append(details, detail("bool_type", append(append([]string{}, loc...), name), "Input should be a valid boolean", v))
				return
			}
			*target = b
		}
		parseBool("completed", &rec.Completed)
		parseBool("ended", &rec.Ended)
		req.Records = append(req.Records, rec)
	}
	return req, details
}

type viewingClock struct {
	now  time.Time
	skew time.Duration
}

func newViewingClock(sentAt, now time.Time, records []playbackViewingRecord) viewingClock {
	skew := now.Sub(sentAt)
	trusted := skew <= 7*24*time.Hour && skew >= -7*24*time.Hour
	if !trusted && len(records) > 0 {
		latest := records[0].UpdatedAt
		for _, r := range records[1:] {
			if r.UpdatedAt.After(latest) {
				latest = r.UpdatedAt
			}
		}
		skew = now.Sub(latest)
	}
	return viewingClock{now: now, skew: skew}
}

func (c viewingClock) times(rec playbackViewingRecord) (time.Time, time.Time) {
	started := normalizeUTCTime(rec.StartedAt)
	updated := normalizeUTCTime(rec.UpdatedAt)
	if updated.Before(started) {
		started = updated
	}
	started = started.Add(c.skew)
	updated = updated.Add(c.skew)
	if started.After(c.now) {
		started = c.now
	}
	if updated.After(c.now) {
		updated = c.now
	}
	return started, updated
}

func (a *App) viewingItemVisible(ctx context.Context, p *auth.Principal, itemID int64, visible map[int64]bool) (bool, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT library_id FROM library_file WHERE media_item_id = ? AND library_id IS NOT NULL`, itemID)
	if err != nil {
		return false, err
	}
	foundAny := false
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err != nil {
			_ = rows.Close()
			return false, err
		}
		foundAny = true
		if visible[lid] {
			_ = rows.Close()
			rows = nil
			break
		}
	}
	if rows != nil {
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return false, err
		}
		_ = rows.Close()
	}
	if foundAny && rows == nil {
		return a.viewingContentAllowed(ctx, p, itemID)
	}
	if foundAny {
		return false, nil
	}
	var scrape sql.NullInt64
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&scrape)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if scrape.Valid && !visible[scrape.Int64] {
		return false, nil
	}
	return a.viewingContentAllowed(ctx, p, itemID)
}

func (a *App) viewingContentAllowed(ctx context.Context, p *auth.Principal, itemID int64) (bool, error) {
	limit := library.ContentLimitForPrincipal(p)
	if limit.Unrestricted() {
		return true, nil
	}
	var rating sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT content_rating FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&rating)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	var ratingPtr *string
	if rating.Valid {
		v := rating.String
		ratingPtr = &v
	}
	return limit.Allows(ratingPtr), nil
}

func (a *App) locateViewing(ctx context.Context, p *auth.Principal, rec playbackViewingRecord, visible map[int64]bool) (*playbackUnit, *int64, error) {
	if rec.FileID != nil {
		var fileID int64
		var libraryID, mediaItem sql.NullInt64
		var season, episode sql.NullInt64
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, media_item_id, season_number, episode_number, library_id FROM library_file WHERE id = ?`, *rec.FileID).
			Scan(&fileID, &mediaItem, &season, &episode, &libraryID)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
		if err == nil && mediaItem.Valid {
			if !libraryID.Valid || !visible[libraryID.Int64] {
				return nil, nil, nil
			}
			ok, err := a.viewingItemVisible(ctx, p, mediaItem.Int64, visible)
			if err != nil || !ok {
				return nil, nil, err
			}
			u := playbackUnit{mediaItem.Int64, season.Int64, episode.Int64}
			return &u, &fileID, nil
		}
	}
	ok, err := a.viewingItemVisible(ctx, p, rec.MediaItemID, visible)
	if err != nil || !ok {
		return nil, nil, err
	}
	lids := make([]int64, 0, len(visible))
	for lid, ok := range visible {
		if ok {
			lids = append(lids, lid)
		}
	}
	if len(lids) > 0 {
		q := `SELECT id FROM library_file WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND state = 'in_place' AND library_id IN (` + playlistPlaceholders(len(lids)) + `) LIMIT 1`
		args := append([]any{rec.MediaItemID, rec.SeasonNumber, rec.EpisodeNumber}, int64Args(lids)...)
		var id int64
		err := a.DB.SQL.QueryRowContext(ctx, q, args...).Scan(&id)
		if err == nil {
			u := playbackUnit{rec.MediaItemID, rec.SeasonNumber, rec.EpisodeNumber}
			return &u, nil, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, nil, err
		}
	}
	return nil, nil, nil
}

type unitFileForViewing struct {
	ID              int64
	DurationSeconds sql.NullInt64
}

func (a *App) viewingUnitFiles(ctx context.Context, unit playbackUnit) ([]unitFileForViewing, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, duration_seconds FROM library_file WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND state = 'in_place' ORDER BY id`,
		unit.ItemID, unit.Season, unit.Episode)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []unitFileForViewing
	for rows.Next() {
		var f unitFileForViewing
		if err := rows.Scan(&f.ID, &f.DurationSeconds); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

func (a *App) viewingUnitRuntimeMs(ctx context.Context, unit playbackUnit, files []unitFileForViewing) (*int64, error) {
	for _, f := range files {
		if f.DurationSeconds.Valid && f.DurationSeconds.Int64 != 0 {
			v := f.DurationSeconds.Int64 * 1000
			return &v, nil
		}
	}
	var epMinutes sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT runtime_minutes FROM media_episode WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`,
		unit.ItemID, unit.Season, unit.Episode).Scan(&epMinutes)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if epMinutes.Valid && epMinutes.Int64 != 0 {
		v := epMinutes.Int64 * 60000
		return &v, nil
	}
	var metaMinutes sql.NullInt64
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT runtime_minutes FROM media_metadata WHERE media_item_id = ?`, unit.ItemID).Scan(&metaMinutes)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if metaMinutes.Valid && metaMinutes.Int64 != 0 {
		v := metaMinutes.Int64 * 60000
		return &v, nil
	}
	return nil, nil
}

func (a *App) viewingCompletionRuntimeMs(ctx context.Context, unit playbackUnit, files []unitFileForViewing, fileID *int64) (*int64, error) {
	if fileID == nil {
		return a.viewingUnitRuntimeMs(ctx, unit, files)
	}
	var selected []unitFileForViewing
	for _, f := range files {
		if f.ID == *fileID {
			selected = append(selected, f)
		}
	}
	if len(selected) > 0 {
		return a.viewingUnitRuntimeMs(ctx, unit, selected)
	}
	var itemID, season, episode sql.NullInt64
	var duration sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT media_item_id, season_number, episode_number, duration_seconds FROM library_file WHERE id = ?`, *fileID).
		Scan(&itemID, &season, &episode, &duration)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if itemID.Valid && itemID.Int64 == unit.ItemID && season.Int64 == unit.Season && episode.Int64 == unit.Episode && duration.Valid && duration.Int64 != 0 {
		v := duration.Int64 * 1000
		return &v, nil
	}
	return nil, nil
}

type viewingClientInfo struct {
	name       string
	deviceName string
	deviceID   string
	version    string
}

func (a *App) applyViewing(ctx context.Context, rec playbackViewingRecord, unit playbackUnit, locatedFileID *int64, clock viewingClock, memberID int64, client viewingClientInfo, threshold float64, nowStr string) (string, error) {
	started, updated := clock.times(rec)
	files, err := a.viewingUnitFiles(ctx, unit)
	if err != nil {
		return "", err
	}
	var runtimeMs *int64
	if rec.DurationMs != nil && *rec.DurationMs != 0 {
		v := *rec.DurationMs
		runtimeMs = &v
	} else {
		runtimeMs, err = a.viewingCompletionRuntimeMs(ctx, unit, files, rec.FileID)
		if err != nil {
			return "", err
		}
	}
	preserveUnknown := rec.FileID != nil && runtimeMs == nil
	pos := rec.PositionMs
	completion := resolvePlaybackProgress(&pos, runtimeMs, false, threshold, preserveUnknown)
	completionPlayed := completion.Played

	var logID, logEndPos, logWatched, logCompleted int64
	var logLastSeen string
	var logEnded sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT id, last_seen_at, end_position_ms, watched_ms, completed, ended_at FROM playback_log WHERE viewing_id = ? AND member_id = ?`,
		rec.ViewingID, memberID).Scan(&logID, &logLastSeen, &logEndPos, &logWatched, &logCompleted, &logEnded)
	firstTime := errors.Is(err, sql.ErrNoRows)
	if err != nil && !firstTime {
		return "", err
	}
	if firstTime {
		logID = 0
	} else {
		lastSeenAt, parseErr := settings.ParseDBTime(logLastSeen)
		if parseErr != nil {
			return "", parseErr
		}
		if (logEnded.Valid || !rec.Ended) && (!updated.After(lastSeenAt) || logEndPos == rec.PositionMs) {
			return "applied", nil
		}
	}
	watched := rec.WatchedMs
	allowed := updated.Sub(started).Milliseconds() + 2000
	if allowed < 0 {
		allowed = 0
	}
	if watched > allowed {
		watched = allowed
	}
	if watched < 0 {
		watched = 0
	}
	if firstTime {
		var title, kind string
		err = a.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(title, ''), COALESCE(kind, 'movie') FROM media_item WHERE id = ?`, unit.ItemID).Scan(&title, &kind)
		if errors.Is(err, sql.ErrNoRows) {
			title, kind, err = "", "movie", nil
		}
		if err != nil {
			return "", err
		}
		var endedArg any
		if rec.Ended {
			endedArg = settings.FormatDBTime(updated)
		}
		res, err := a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, season_number, episode_number, device_id, client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed, viewing_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			nowStr, nowStr, memberID, unit.ItemID, kind, title, unit.Season, unit.Episode,
			client.deviceID, client.name, client.deviceName, settings.FormatDBTime(started), settings.FormatDBTime(updated),
			endedArg, rec.StartPositionMs, rec.PositionMs, maxInt64(watched, 0), boolToInt(completionPlayed), rec.ViewingID)
		if err != nil {
			if strings.Contains(strings.ToLower(err.Error()), "unique") || strings.Contains(strings.ToLower(err.Error()), "constraint") {
				return "applied", nil
			}
			return "", err
		}
		if id, e := res.LastInsertId(); e == nil {
			logID = id
		}
	} else {
		if previousLastSeen, parseErr := settings.ParseDBTime(logLastSeen); parseErr == nil && !updated.Before(previousLastSeen) {
			logLastSeen = settings.FormatDBTime(updated)
			logEndPos = rec.PositionMs
		}
		if watched > logWatched {
			logWatched = watched
		}
		completed := logCompleted != 0 || completionPlayed
		endedArg := nullableStringArgFromNull(logEnded)
		if rec.Ended {
			endedArg = settings.FormatDBTime(updated)
		}
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_log SET last_seen_at = ?, end_position_ms = ?, watched_ms = ?, completed = ?, ended_at = ?, updated_at = ? WHERE id = ?`,
			logLastSeen, logEndPos, logWatched, boolToInt(completed), endedArg, nowStr, logID)
		if err != nil {
			return "", err
		}
	}

	if err := a.ensurePlaybackState(ctx, memberID, unit.ItemID, unit.Season, unit.Episode); err != nil {
		return "", err
	}
	var rowPos, rowPlayed, playCount int64
	var rowLastPlayed sql.NullString
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT position_ms, played, play_count, last_played_at FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		memberID, unit.ItemID, unit.Season, unit.Episode).Scan(&rowPos, &rowPlayed, &playCount, &rowLastPlayed)
	if err != nil {
		return "", err
	}
	var lastPlayedTime *time.Time
	if rowLastPlayed.Valid && strings.TrimSpace(rowLastPlayed.String) != "" {
		t, err := settings.ParseDBTime(rowLastPlayed.String)
		if err != nil {
			return "", err
		}
		lastPlayedTime = &t
	}
	newer := lastPlayedTime == nil || updated.After(*lastPlayedTime)
	if firstTime {
		playCount++
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET play_count = ?, updated_at = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			playCount, nowStr, memberID, unit.ItemID, unit.Season, unit.Episode)
		if err != nil {
			return "", err
		}
	}
	if newer {
		outcome := resolvePlaybackProgress(&pos, runtimeMs, rowPlayed != 0, threshold, preserveUnknown)
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET position_ms = ?, played = ?, last_played_at = ?, updated_at = ? WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			outcome.PositionMs, boolToInt(outcome.Played), settings.FormatDBTime(updated), settings.FormatDBTime(updated), memberID, unit.ItemID, unit.Season, unit.Episode)
		if err != nil {
			return "", err
		}
	}
	// A real playback fact newer than the dismissal clears the title-level hide.
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_state SET continue_dismissed = 0, continue_dismissed_at = NULL, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND continue_dismissed != 0 AND (continue_dismissed_at IS NULL OR ? > continue_dismissed_at)`,
		nowStr, memberID, unit.ItemID, settings.FormatDBTime(updated))
	if err != nil {
		return "", err
	}
	if newer {
		return "applied", nil
	}
	return "stale", nil
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func nullableStringArgFromNull(v sql.NullString) any {
	if !v.Valid {
		return nil
	}
	return v.String
}

func (a *App) handlePlaybackViewings(w http.ResponseWriter, r *http.Request) {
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
	req, details := parseViewingsRequest(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	now := normalizeUTCTime(time.Now().UTC())
	clock := newViewingClock(req.SentAt, now, req.Records)
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	memberID := p.OwnerID()
	ci := webClientInfo(playbackWebDeviceID(p, nil), r.UserAgent())
	client := viewingClientInfo{name: ci.Name, deviceName: ci.DeviceName, deviceID: ci.DeviceID, version: ci.Version}
	policy, err := a.loadPlaybackPolicy(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	threshold := policy.PlayedThresholdPercent
	if threshold == 0 {
		threshold = 90
	}
	nowStr := settings.FormatDBTime(now)
	results := make([]map[string]any, 0, len(req.Records))
	for _, rec := range req.Records {
		unit, fileID, err := a.locateViewing(ctx, p, rec, visible)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if unit == nil {
			results = append(results, map[string]any{"viewing_id": rec.ViewingID, "status": "rejected"})
			continue
		}
		status, err := a.applyViewing(ctx, rec, *unit, fileID, clock, memberID, client, threshold, nowStr)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		results = append(results, map[string]any{"viewing_id": rec.ViewingID, "status": status})
	}
	writeOK(w, map[string]any{"results": results}, "success")
}

// --- metrics ---

type playbackMetricPayload struct {
	LibraryFileID *int64
	Tier          int64
	DegradedFrom  *int64
	Engine        string
	HwBackend     string
	TTFFMs        *int64
	RebufferMs    int64
	RebufferCount int64
	SeekCount     int64
	DroppedFrames *int64
	TotalFrames   *int64
	WatchedMs     int64
	AttemptID     *string
	Outcome       string
	MediaItemID   *int64
	SeasonNumber  *int64
	EpisodeNumber *int64
	Origin        string
	Client        string
	LabScenario   string
	Route         string
	NetworkClass  string
	Interface     string
	AppVersion    string
	FirstFrameMs  *int64
	PlayingMs     *int64
	UserWaitMs    int64
	ErrorKind     string
	ErrorCategory string
	ErrorStage    string
	Detail        map[string]any
	LogTail       string
}

func parsePlaybackMetricPayload(obj map[string]any) (playbackMetricPayload, []map[string]any) {
	p := playbackMetricPayload{Detail: map[string]any{}}
	var details []map[string]any
	parseOptInt := func(name string, target **int64) {
		v, present := obj[name]
		if !present || v == nil {
			return
		}
		n, ok := strictJSONInt(v)
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", name}, "Input should be a valid integer", v))
			return
		}
		*target = &n
	}
	parseIntField := func(name string, target *int64, required bool) {
		v, present := obj[name]
		if !present {
			if required {
				details = append(details, detail("missing", []string{"body", name}, "Field required", nil))
			}
			return
		}
		if v == nil {
			details = append(details, detail("int_type", []string{"body", name}, "Input should be a valid integer", v))
			return
		}
		n, ok := strictJSONInt(v)
		if !ok {
			details = append(details, detail("int_parsing", []string{"body", name}, "Input should be a valid integer", v))
			return
		}
		*target = n
	}
	parseString := func(name string, target *string) {
		v, present := obj[name]
		if !present {
			return
		}
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", name}, "Input should be a valid string", v))
			return
		}
		*target = s
	}
	parseIntField("tier", &p.Tier, true)
	parseOptInt("library_file_id", &p.LibraryFileID)
	parseOptInt("degraded_from", &p.DegradedFrom)
	parseOptInt("ttff_ms", &p.TTFFMs)
	parseOptInt("dropped_frames", &p.DroppedFrames)
	parseOptInt("total_frames", &p.TotalFrames)
	parseOptInt("media_item_id", &p.MediaItemID)
	parseOptInt("season_number", &p.SeasonNumber)
	parseOptInt("episode_number", &p.EpisodeNumber)
	parseOptInt("first_frame_ms", &p.FirstFrameMs)
	parseOptInt("playing_ms", &p.PlayingMs)
	parseIntField("rebuffer_ms", &p.RebufferMs, false)
	parseIntField("rebuffer_count", &p.RebufferCount, false)
	parseIntField("seek_count", &p.SeekCount, false)
	parseIntField("watched_ms", &p.WatchedMs, false)
	parseIntField("user_wait_ms", &p.UserWaitMs, false)
	if v, present := obj["attempt_id"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			details = append(details, detail("string_type", []string{"body", "attempt_id"}, "Input should be a valid string", v))
		} else if utf8.RuneCountInString(s) > 64 {
			details = append(details, detail("string_too_long", []string{"body", "attempt_id"}, "String should have at most 64 characters", s))
		} else {
			p.AttemptID = &s
		}
	}
	parseString("engine", &p.Engine)
	parseString("hw_backend", &p.HwBackend)
	parseString("outcome", &p.Outcome)
	parseString("origin", &p.Origin)
	parseString("client", &p.Client)
	parseString("lab_scenario", &p.LabScenario)
	parseString("route", &p.Route)
	parseString("network_class", &p.NetworkClass)
	parseString("interface", &p.Interface)
	parseString("app_version", &p.AppVersion)
	parseString("error_kind", &p.ErrorKind)
	parseString("error_category", &p.ErrorCategory)
	parseString("error_stage", &p.ErrorStage)
	parseString("log_tail", &p.LogTail)
	if v, present := obj["detail"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			details = append(details, detail("dict_type", []string{"body", "detail"}, "Input should be a valid dictionary", v))
		} else {
			p.Detail = m
		}
	}
	return p, details
}

func clampInt64Ptr(v **int64, minVal, maxVal int64) {
	if *v == nil {
		return
	}
	n := **v
	if n < minVal {
		n = minVal
	}
	if n > maxVal {
		n = maxVal
	}
	*v = &n
}

func clampInt64(v *int64, minVal, maxVal int64) {
	if *v < minVal {
		*v = minVal
	}
	if *v > maxVal {
		*v = maxVal
	}
}

func (a *App) handlePlaybackMetricReport(w http.ResponseWriter, r *http.Request) {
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
	report, details := parsePlaybackMetricPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	memberID := p.OwnerID()
	if report.AttemptID != nil && *report.AttemptID != "" {
		undisturbed, err := a.finishPlaybackAttempt(ctx, memberID, report)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		_ = a.sweepUnreportedMetrics(ctx)
		writeOK(w, map[string]any{"recorded": true, "undisturbed": undisturbed}, "success")
		return
	}
	nowStr := formatDBNow()
	_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_metric
(created_at, updated_at, member_id, library_file_id, tier, degraded_from, engine, hw_backend, ttff_ms, rebuffer_ms, rebuffer_count, seek_count, dropped_frames, total_frames, watched_ms, client, metric_version)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		nowStr, nowStr, memberID, nullableIntArg(report.LibraryFileID), report.Tier, nullableIntArg(report.DegradedFrom),
		report.Engine, report.HwBackend, nullableIntArg(report.TTFFMs), report.RebufferMs, report.RebufferCount,
		report.SeekCount, nullableIntArg(report.DroppedFrames), nullableIntArg(report.TotalFrames), report.WatchedMs, "web", 1)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	_ = a.sweepUnreportedMetrics(ctx)
	writeOK(w, map[string]any{"recorded": true}, "success")
}

func (a *App) sweepUnreportedMetrics(ctx context.Context) error {
	cutoff := settings.FormatDBTime(time.Now().UTC().Add(-6 * time.Hour))
	_, err := a.DB.SQL.ExecContext(ctx, `UPDATE playback_metric SET status = 'unreported', updated_at = ? WHERE status = 'started' AND created_at < ?`,
		formatDBNow(), cutoff)
	return err
}

func outcomeAllowed(s string) bool {
	switch s {
	case "watched", "exited", "exit_before_start", "failed", "abnormal_exit":
		return true
	}
	return false
}

func playbackSourceClass(container, resolution, hdr string) string {
	container = strings.ToLower(container)
	resolution = strings.ToLower(resolution)
	uhd := strings.HasPrefix(resolution, "2160")
	switch container {
	case "dvd":
		return "dvd"
	case "bluray", "iso":
		if uhd {
			return "uhd_bluray"
		}
		if container == "iso" && (resolution == "480p" || resolution == "576p" || resolution == "540p" || resolution == "536p") {
			return "dvd"
		}
		return "bluray"
	case "avi", "wmv", "rmvb", "rm", "mpg", "mpeg", "flv", "vob":
		return "legacy"
	}
	if strings.Contains(strings.ToLower(hdr), "dolby") {
		return "dolby_vision"
	}
	if hdr != "" {
		return "hdr"
	}
	if uhd {
		return "4k"
	}
	if strings.HasPrefix(resolution, "1080") {
		return "1080p"
	}
	if strings.HasPrefix(resolution, "720") {
		return "720p"
	}
	if resolution != "" {
		return "sd"
	}
	return "unknown"
}

func pyTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f != 0
		}
	case float64:
		return x != 0
	case string:
		return x != ""
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func asAnyMap(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func asMapSlice(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func pyIntValue(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func mapStringValue(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

func playbackAvoidableLosses(delivery map[string]any) []string {
	if len(delivery) == 0 {
		return nil
	}
	losses := []string{}
	userCapped := pyTruthy(delivery["user_capped"])
	route := mapStringValue(delivery, "route")
	if route == "server_transcode" && !userCapped {
		losses = append(losses, "server_transcode")
	}
	video := asAnyMap(delivery["video"])
	output := asAnyMap(delivery["output"])
	displayHDR := pyTruthy(output["display_hdr"])
	sourceFormat := strings.ToLower(mapStringValue(video, "source_format"))
	outputFormat := strings.ToLower(mapStringValue(video, "output_format"))
	if displayHDR && !userCapped && sourceFormat != "" && outputFormat != "" {
		if sourceFormat != "sdr" && outputFormat == "sdr" {
			losses = append(losses, "hdr_lost")
		} else if sourceFormat == "dolbyvision" && outputFormat != "dolbyvision" {
			losses = append(losses, "dolby_vision_lost")
		}
	}
	audio := asAnyMap(delivery["audio"])
	audioRoute := mapStringValue(output, "audio_route")
	if d := mapStringValue(audio, "delivery"); d == "muted" || d == "dropped" {
		losses = append(losses, "audio_dropped")
	}
	outputCodec := strings.ToLower(mapStringValue(audio, "output_codec"))
	if pyTruthy(audio["source_lossless"]) && (audioRoute == "wired" || audioRoute == "hdmi" || audioRoute == "airplay") && outputCodec != "" {
		switch outputCodec {
		case "flac", "alac", "pcm", "lpcm", "truehd", "mlp":
		default:
			losses = append(losses, "lossless_lost")
		}
	}
	sourceCodec := strings.ToLower(mapStringValue(audio, "source_codec"))
	if pyTruthy(audio["source_atmos"]) {
		if b, ok := audio["atmos_kept"].(bool); ok && !b && (sourceCodec == "eac3" || sourceCodec == "ec-3") {
			losses = append(losses, "atmos_lost")
		}
	}
	subtitle := asAnyMap(delivery["subtitle"])
	if mapStringValue(subtitle, "mode") == "burned" && !userCapped {
		losses = append(losses, "subtitle_burned")
	}
	return losses
}

func playbackInterruptionCount(interruptions []map[string]any) int64 {
	var count int64
	for _, item := range interruptions {
		kind := mapStringValue(item, "kind")
		ms, _ := pyIntValue(item["ms"])
		if (kind == "rebuffer" && ms >= 500) || (kind == "freeze" && ms >= 1000) || kind == "error" || kind == "crash" {
			count++
		}
	}
	return count
}

func playbackPercentile(ordered []int64, q float64) *int64 {
	if len(ordered) == 0 {
		return nil
	}
	idx := int(math.RoundToEven(q * float64(len(ordered)-1)))
	if idx < 0 {
		idx = 0
	}
	if idx >= len(ordered) {
		idx = len(ordered) - 1
	}
	v := ordered[idx]
	return &v
}

func (a *App) finishPlaybackAttempt(ctx context.Context, memberID int64, report playbackMetricPayload) (bool, error) {
	// Sanitize report values (clamp, truncate, whitelist outcome).
	outcome := report.Outcome
	if !outcomeAllowed(outcome) {
		outcome = "exited"
	}
	const maxMs = int64(24 * 3600 * 1000)
	const maxCount = int64(100000 * 1000)
	clampInt64Ptr(&report.FirstFrameMs, 0, maxMs)
	clampInt64Ptr(&report.PlayingMs, 0, maxMs)
	clampInt64(&report.UserWaitMs, 0, maxMs)
	clampInt64(&report.RebufferMs, 0, maxMs)
	clampInt64(&report.WatchedMs, 0, maxMs)
	clampInt64(&report.RebufferCount, 0, maxCount)
	clampInt64(&report.SeekCount, 0, maxCount)
	clampInt64Ptr(&report.DroppedFrames, 0, maxCount)
	clampInt64Ptr(&report.TotalFrames, 0, maxCount)
	report.Engine = truncateRunes(report.Engine, 64)
	report.HwBackend = truncateRunes(report.HwBackend, 64)
	report.Origin = truncateRunes(report.Origin, 64)
	report.Client = truncateRunes(report.Client, 64)
	report.LabScenario = truncateRunes(report.LabScenario, 64)
	report.Route = truncateRunes(report.Route, 64)
	report.NetworkClass = truncateRunes(report.NetworkClass, 64)
	report.Interface = truncateRunes(report.Interface, 64)
	report.AppVersion = truncateRunes(report.AppVersion, 64)
	report.ErrorKind = truncateRunes(report.ErrorKind, 64)
	report.ErrorCategory = truncateRunes(report.ErrorCategory, 64)
	report.ErrorStage = truncateRunes(report.ErrorStage, 64)
	report.LogTail = tailRunes(report.LogTail, 32*1024)

	detail := map[string]any{}
	for k, v := range report.Detail {
		detail[k] = v
	}
	limits := map[string]int{"seeks": 50, "interruptions": 50, "switches": 50, "behaviors": 50, "timeline": 200}
	for key, limit := range limits {
		if arr, ok := detail[key].([]any); ok && len(arr) > limit {
			detail[key] = arr[:limit]
		}
	}
	if b, err := json.Marshal(detail); err == nil && len(b) > 256*1024 {
		delete(detail, "timeline")
	}

	now := time.Now().UTC()
	nowStr := formatDBNow()
	var existingID, existingTier int64
	var existingClient, existingSourceClass, existingDetailRaw string
	var existingTTFF sql.NullInt64
	var existingFileID, existingItemID, existingSeason, existingEpisode sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id, tier, client, source_class, detail, ttff_ms, library_file_id, media_item_id, season_number, episode_number
FROM playback_metric WHERE attempt_id = ?`, *report.AttemptID).
		Scan(&existingID, &existingTier, &existingClient, &existingSourceClass, &existingDetailRaw, &existingTTFF,
			&existingFileID, &existingItemID, &existingSeason, &existingEpisode)
	exists := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}

	sourceClass := existingSourceClass
	var fileContainer, fileResolution, fileHDR sql.NullString
	hasFile := false
	if report.LibraryFileID != nil {
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT container, resolution, hdr FROM library_file WHERE id = ?`, *report.LibraryFileID).
			Scan(&fileContainer, &fileResolution, &fileHDR)
		if err == nil {
			hasFile = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
	}
	if hasFile || sourceClass == "" {
		if hasFile {
			sourceClass = playbackSourceClass(fileContainer.String, fileResolution.String, fileHDR.String)
		} else {
			sourceClass = "unknown"
		}
	}

	finalTier := existingTier
	if !exists || report.Tier >= 0 {
		finalTier = report.Tier
	}
	finalClient := existingClient
	if report.Client != "" {
		finalClient = report.Client
	}
	finalFileID := existingFileID
	if report.LibraryFileID != nil {
		finalFileID = sql.NullInt64{Int64: *report.LibraryFileID, Valid: true}
	}
	finalItemID := existingItemID
	if report.MediaItemID != nil {
		finalItemID = sql.NullInt64{Int64: *report.MediaItemID, Valid: true}
	}
	finalSeason := existingSeason
	if report.SeasonNumber != nil {
		finalSeason = sql.NullInt64{Int64: *report.SeasonNumber, Valid: true}
	}
	finalEpisode := existingEpisode
	if report.EpisodeNumber != nil {
		finalEpisode = sql.NullInt64{Int64: *report.EpisodeNumber, Valid: true}
	}
	finalTTFF := existingTTFF
	if !finalTTFF.Valid && report.FirstFrameMs != nil {
		finalTTFF = sql.NullInt64{Int64: *report.FirstFrameMs, Valid: true}
	}

	previousDetail := map[string]any{}
	if exists && strings.TrimSpace(existingDetailRaw) != "" && existingDetailRaw != "null" {
		_ = json.Unmarshal([]byte(existingDetailRaw), &previousDetail)
	}
	if prevServer := asAnyMap(previousDetail["server"]); len(prevServer) > 0 {
		serverCopy := map[string]any{}
		for k, v := range prevServer {
			serverCopy[k] = v
		}
		detail["server"] = serverCopy
	}

	seeks := asMapSlice(detail["seeks"])
	var inside, outside []int64
	for _, s := range seeks {
		if mapStringValue(s, "outcome") != "landed" {
			continue
		}
		ms, ok := pyIntValue(s["ms"])
		if !ok {
			continue
		}
		if pyTruthy(s["buffered"]) {
			inside = append(inside, ms)
		} else {
			outside = append(outside, ms)
		}
	}
	sort.Slice(inside, func(i, j int) bool { return inside[i] < inside[j] })
	sort.Slice(outside, func(i, j int) bool { return outside[i] < outside[j] })
	seekInCount := int64(len(inside))
	seekOutCount := int64(len(outside))
	seekInP90 := playbackPercentile(inside, 0.90)
	seekOutP90 := playbackPercentile(outside, 0.90)
	var seekInMax, seekOutMax *int64
	if len(inside) > 0 {
		v := inside[len(inside)-1]
		seekInMax = &v
	}
	if len(outside) > 0 {
		v := outside[len(outside)-1]
		seekOutMax = &v
	}

	interruptions := asMapSlice(detail["interruptions"])
	var freezeCount, freezeMs, reconnectCount, reconnectMs int64
	for _, it := range interruptions {
		kind := mapStringValue(it, "kind")
		ms, _ := pyIntValue(it["ms"])
		switch kind {
		case "freeze":
			freezeCount++
			freezeMs += ms
		case "reconnect":
			reconnectCount++
			reconnectMs += ms
		}
	}
	interruptCount := playbackInterruptionCount(interruptions)
	behaviors := asMapSlice(detail["behaviors"])
	var misguessCount int64
	for _, b := range behaviors {
		if pyTruthy(b["misguess"]) {
			misguessCount++
		}
	}
	losses := playbackAvoidableLosses(asAnyMap(detail["delivery"]))
	var avoidableLossArg any
	avoidableLossBool := false
	if losses != nil {
		avoidableLossBool = len(losses) > 0
		avoidableLossArg = avoidableLossBool
	}
	var longestSeek int64
	for _, s := range seeks {
		switch mapStringValue(s, "outcome") {
		case "landed", "superseded", "abandoned", "failed", "timeout":
			ms, _ := pyIntValue(s["ms"])
			if ms > longestSeek {
				longestSeek = ms
			}
		}
	}
	reasons := []string{}
	switch outcome {
	case "exit_before_start":
		reasons = append(reasons, "no_picture")
	case "failed":
		reasons = append(reasons, "failed")
	case "abnormal_exit":
		reasons = append(reasons, "abnormal_exit")
	}
	if report.FirstFrameMs != nil && *report.FirstFrameMs > 2000 {
		reasons = append(reasons, "startup_slow")
	}
	seekMax := longestSeek
	if seekInMax != nil && *seekInMax > seekMax {
		seekMax = *seekInMax
	}
	if seekOutMax != nil && *seekOutMax > seekMax {
		seekMax = *seekOutMax
	}
	if seekMax > 1500 {
		reasons = append(reasons, "seek_slow")
	}
	if interruptCount > 0 {
		reasons = append(reasons, "interrupted")
	}
	if avoidableLossArg != nil && avoidableLossBool {
		reasons = append(reasons, "avoidable_loss")
	}
	if misguessCount > 0 {
		reasons = append(reasons, "misguess")
	}
	detail["judgement"] = map[string]any{"losses": losses, "reasons": reasons}
	detailJSON, err := json.Marshal(detail)
	if err != nil {
		return false, err
	}
	undisturbed := len(reasons) == 0
	status := "finished"
	if outcome == "abnormal_exit" {
		status = "abnormal"
	}
	if exists {
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE playback_metric SET
updated_at = ?, library_file_id = ?, tier = ?, degraded_from = ?, engine = ?, hw_backend = ?, ttff_ms = ?,
rebuffer_ms = ?, rebuffer_count = ?, seek_count = ?, dropped_frames = ?, total_frames = ?, watched_ms = ?,
status = ?, outcome = ?, origin = ?, client = ?, lab_scenario = ?, metric_version = 2,
media_item_id = ?, season_number = ?, episode_number = ?, source_class = ?, route = ?, network_class = ?,
interface = ?, app_version = ?, first_frame_ms = ?, playing_ms = ?, user_wait_ms = ?,
seek_in_count = ?, seek_in_p90_ms = ?, seek_in_max_ms = ?, seek_out_count = ?, seek_out_p90_ms = ?, seek_out_max_ms = ?,
freeze_count = ?, freeze_ms = ?, reconnect_count = ?, reconnect_ms = ?, interrupt_count = ?,
error_kind = ?, error_category = ?, error_stage = ?, avoidable_loss = ?, misguess_count = ?, undisturbed = ?,
ended_at = ?, detail = ?, log_tail = ? WHERE id = ?`,
			nowStr, nullableInt64Arg(finalFileID), finalTier, nullableIntArg(report.DegradedFrom), report.Engine, report.HwBackend, nullableInt64Arg(finalTTFF),
			report.RebufferMs, report.RebufferCount, report.SeekCount, nullableIntArg(report.DroppedFrames), nullableIntArg(report.TotalFrames), report.WatchedMs,
			status, outcome, report.Origin, finalClient, report.LabScenario,
			nullableInt64Arg(finalItemID), nullableInt64Arg(finalSeason), nullableInt64Arg(finalEpisode), sourceClass, report.Route, report.NetworkClass,
			report.Interface, report.AppVersion, nullableIntArg(report.FirstFrameMs), nullableIntArg(report.PlayingMs), report.UserWaitMs,
			seekInCount, nullableIntArg(seekInP90), nullableIntArg(seekInMax), seekOutCount, nullableIntArg(seekOutP90), nullableIntArg(seekOutMax),
			freezeCount, freezeMs, reconnectCount, reconnectMs, interruptCount,
			report.ErrorKind, report.ErrorCategory, report.ErrorStage, avoidableLossArg, misguessCount, undisturbed,
			nowStr, string(detailJSON), report.LogTail, existingID)
		if err != nil {
			return false, err
		}
	} else {
		_, err = a.DB.SQL.ExecContext(ctx, `INSERT INTO playback_metric
(created_at, updated_at, member_id, library_file_id, tier, degraded_from, engine, hw_backend, ttff_ms,
rebuffer_ms, rebuffer_count, seek_count, dropped_frames, total_frames, watched_ms, attempt_id, status, outcome,
origin, client, lab_scenario, metric_version, media_item_id, season_number, episode_number, source_class,
route, network_class, interface, app_version, first_frame_ms, playing_ms, user_wait_ms,
seek_in_count, seek_in_p90_ms, seek_in_max_ms, seek_out_count, seek_out_p90_ms, seek_out_max_ms,
freeze_count, freeze_ms, reconnect_count, reconnect_ms, interrupt_count, error_kind, error_category,
error_stage, avoidable_loss, misguess_count, undisturbed, ended_at, detail, log_tail)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 2, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			nowStr, nowStr, memberID, nullableIntArg(report.LibraryFileID), finalTier, nullableIntArg(report.DegradedFrom), report.Engine, report.HwBackend, nullableInt64Arg(finalTTFF),
			report.RebufferMs, report.RebufferCount, report.SeekCount, nullableIntArg(report.DroppedFrames), nullableIntArg(report.TotalFrames), report.WatchedMs, *report.AttemptID, status, outcome,
			report.Origin, finalClient, report.LabScenario,
			nullableIntArg(report.MediaItemID), nullableIntArg(report.SeasonNumber), nullableIntArg(report.EpisodeNumber), sourceClass,
			report.Route, report.NetworkClass, report.Interface, report.AppVersion, nullableIntArg(report.FirstFrameMs), nullableIntArg(report.PlayingMs), report.UserWaitMs,
			seekInCount, nullableIntArg(seekInP90), nullableIntArg(seekInMax), seekOutCount, nullableIntArg(seekOutP90), nullableIntArg(seekOutMax),
			freezeCount, freezeMs, reconnectCount, reconnectMs, interruptCount, report.ErrorKind, report.ErrorCategory,
			report.ErrorStage, avoidableLossArg, misguessCount, undisturbed, nowStr, string(detailJSON), report.LogTail)
		if err != nil {
			return false, err
		}
	}
	_ = now
	return undisturbed, nil
}

func nullableInt64Arg(v sql.NullInt64) any {
	if !v.Valid {
		return nil
	}
	return v.Int64
}

// --- client log ---

func (a *App) handlePlaybackClientLog(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	_ = p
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
	event := ""
	if v, present := obj["event"]; !present {
		details = append(details, detail("missing", []string{"body", "event"}, "Field required", nil))
	} else if s, ok := v.(string); !ok {
		details = append(details, detail("string_type", []string{"body", "event"}, "Input should be a valid string", v))
	} else {
		event = s
	}
	detailObj := map[string]any{}
	if v, present := obj["detail"]; present {
		m, ok := v.(map[string]any)
		if !ok {
			details = append(details, detail("dict_type", []string{"body", "detail"}, "Input should be a valid dictionary", v))
		} else {
			detailObj = m
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if event == "startup" {
		log.Printf("起播分段：%s", startupSummary(detailObj))
	} else {
		raw, _ := json.Marshal(detailObj)
		snippet := string(raw)
		if r := []rune(snippet); len(r) > 2000 {
			snippet = string(r[:2000])
		}
		log.Printf("播放器客户端日志：%s %s", event, snippet)
	}
	writeOK(w, map[string]any{"logged": true}, "success")
}

func startupSummary(detail map[string]any) string {
	meta := map[string]bool{
		"engine": true, "tier": true, "original": true, "start_ms": true,
		"media_item_id": true, "file_id": true, "attempt_id": true,
	}
	type mark struct {
		name string
		val  float64
	}
	var marks []mark
	for name, v := range detail {
		if meta[name] {
			continue
		}
		switch v.(type) {
		case json.Number, float64, int, int64:
			if f, ok := pyFloatValue(v); ok {
				marks = append(marks, mark{name, f})
			}
		}
	}
	sort.Slice(marks, func(i, j int) bool { return marks[i].val < marks[j].val })
	path := "服务端流"
	if pyTruthy(detail["original"]) {
		path = "原文件"
	}
	startS := int64(0)
	if f, ok := pyFloatValue(detail["start_ms"]); ok {
		startS = int64(math.RoundToEven(f / 1000))
	}
	engine := "未知引擎"
	if s, ok := detail["engine"].(string); ok && s != "" {
		engine = s
	}
	tier := "None"
	if v, ok := detail["tier"]; ok {
		tier = formatDetailScalar(v)
	}
	parts := make([]string, 0, len(marks))
	for _, m := range marks {
		parts = append(parts, fmt.Sprintf("%s %d", m.name, int(m.val)))
	}
	out := fmt.Sprintf("%s 档 %s %s · %s 毫秒（条目 %v · 文件 %v · 起点 %d 秒",
		engine, tier, path, strings.Join(parts, " → "), formatDetailScalar(detail["media_item_id"]),
		formatDetailScalar(detail["file_id"]), startS)
	if v, ok := detail["attempt_id"]; ok && pyTruthy(v) {
		out += fmt.Sprintf(" · attempt=%v", formatDetailScalar(v))
	}
	return out + "）"
}

func pyFloatValue(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func formatDetailScalar(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if math.Trunc(x) == x {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

// --- device revoke ---

func (a *App) handlePlaybackDeviceRevoke(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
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
	label := ""
	if strings.HasPrefix(deviceID, "ld-") {
		raw := deviceID[3:]
		if raw != "" {
			if id, err := strconv.ParseInt(raw, 10, 64); err == nil && id >= 0 {
				err := a.DB.SQL.QueryRowContext(ctx, `SELECT name FROM login_device WHERE id = ?`, id).Scan(&label)
				if errors.Is(err, sql.ErrNoRows) {
					writeAppError(w, r, locale, apperr.NotFound("errors.playback.deviceMissing", nil))
					return
				}
				if err != nil {
					writeAppError(w, r, locale, err)
					return
				}
				if _, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM login_device WHERE id = ?`, id); err != nil {
					writeAppError(w, r, locale, err)
					return
				}
				if a.workers != nil {
					a.workers.disconnectDevice(id, "errors.workers.deviceRevoked")
				}
				writeOK(w, nil, i18n.T(locale, "auth.devices.revoked", map[string]any{"name": label}))
				return
			}
		}
	}
	var deviceName, client string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT device_name, client FROM jellyfin_device WHERE device_id = ?`, deviceID).Scan(&deviceName, &client)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.deviceMissing", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	label = deviceName
	if label == "" {
		label = client
	}
	if label == "" {
		label = deviceID
	}
	if _, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM jellyfin_device WHERE device_id = ?`, deviceID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, nil, i18n.T(locale, "auth.devices.revoked", map[string]any{"name": label}))
}

// --- stats ---

type playbackStatsView struct {
	Sessions      int         `json:"sessions"`
	DirectRatio   *float64    `json:"direct_ratio"`
	DegradedRatio *float64    `json:"degraded_ratio"`
	TTFFP50Ms     *int64      `json:"ttff_p50_ms"`
	TTFFP95Ms     *int64      `json:"ttff_p95_ms"`
	RebufferRatio *float64    `json:"rebuffer_ratio"`
	DroppedRatio  *float64    `json:"dropped_ratio"`
	TierCounts    map[int]int `json:"tier_counts"`
}

func (a *App) handlePlaybackStats(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT tier, degraded_from, ttff_ms, watched_ms, rebuffer_ms, dropped_frames, total_frames FROM playback_metric ORDER BY id DESC LIMIT 500`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	var total int
	var degradedCount int
	var watchedSum, rebufferSum, framesSum, droppedSum int64
	var ttffs []int64
	tierCounts := map[int]int{}
	for rows.Next() {
		var tier int
		var degraded, ttff, dropped, totalFrames sql.NullInt64
		var watched, rebuffer int64
		if err := rows.Scan(&tier, &degraded, &ttff, &watched, &rebuffer, &dropped, &totalFrames); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		total++
		tierCounts[tier]++
		if degraded.Valid {
			degradedCount++
		}
		if ttff.Valid {
			ttffs = append(ttffs, ttff.Int64)
		}
		watchedSum += watched
		rebufferSum += rebuffer
		if totalFrames.Valid {
			framesSum += totalFrames.Int64
		}
		if dropped.Valid {
			droppedSum += dropped.Int64
		}
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view := playbackStatsView{Sessions: total, TierCounts: tierCounts}
	if total > 0 {
		direct := 0
		for tier, n := range tierCounts {
			if tier == 0 || tier == 1 {
				direct += n
			}
		}
		directRatio := float64(direct) / float64(total)
		view.DirectRatio = &directRatio
		degradedRatio := float64(degradedCount) / float64(total)
		view.DegradedRatio = &degradedRatio
	}
	sort.Slice(ttffs, func(i, j int) bool { return ttffs[i] < ttffs[j] })
	view.TTFFP50Ms = playbackPercentile(ttffs, 0.50)
	view.TTFFP95Ms = playbackPercentile(ttffs, 0.95)
	if watchedSum+rebufferSum > 0 {
		rebufferRatio := float64(rebufferSum) / float64(watchedSum+rebufferSum)
		view.RebufferRatio = &rebufferRatio
	}
	if framesSum > 0 {
		droppedRatio := float64(droppedSum) / float64(framesSum)
		view.DroppedRatio = &droppedRatio
	}
	writeOK(w, view, "success")
}
