package httpapi

import (
	"context"
	"database/sql"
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
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) registerM4PlaybackSyncRoutes(r chi.Router) {
	r.Get("/api/v1/playback/sync/catalog", a.handlePlaybackSyncCatalog)
	r.Post("/api/v1/playback/sync/import", a.handlePlaybackSyncImport)
	r.Post("/api/v1/playback/sync/state", a.handlePlaybackSyncState)
}

func (a *App) syncTargetMember(ctx context.Context, memberID int64) error {
	if memberID == 0 {
		return nil
	}
	var status string
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT status FROM member WHERE id = ?`, memberID).Scan(&status)
	if err == sql.ErrNoRows || (err == nil && status != "active") {
		return apperr.NotFound("errors.playbackSync.memberInactive", nil)
	}
	return err
}

func (a *App) syncOwnerContentLimit(ctx context.Context, memberID int64) (*library.ContentLimit, error) {
	if memberID == 0 {
		return nil, nil
	}
	var maxAge sql.NullInt64
	var allowUnrated int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT content_age_limit, allow_unrated FROM member WHERE id = ?`, memberID).Scan(&maxAge, &allowUnrated)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.playbackSync.memberInactive", nil)
	}
	if err != nil {
		return nil, err
	}
	if !maxAge.Valid {
		return nil, nil
	}
	v := int(maxAge.Int64)
	return &library.ContentLimit{MaxAge: &v, AllowUnrated: allowUnrated != 0}, nil
}

func (a *App) syncVisible(ctx context.Context, actor *auth.Principal, memberID int64) (map[int64]bool, error) {
	actorVis, err := a.Library.VisibleIDs(ctx, actor)
	if err != nil {
		return nil, err
	}
	ownerVis, err := a.Library.VisibleIDsForOwner(ctx, memberID)
	if err != nil {
		return nil, err
	}
	out := map[int64]bool{}
	for id := range actorVis {
		if ownerVis[id] {
			out[id] = true
		}
	}
	return out, nil
}

func sortedIDs(m map[int64]bool) []int64 {
	out := make([]int64, 0, len(m))
	for id := range m {
		out = append(out, id)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

type syncMediaRow struct {
	ID              int64
	Kind            string
	Title           string
	TmdbID          sql.NullInt64
	ImdbID          sql.NullString
	ExternalID      string
	ScrapeLibraryID sql.NullInt64
}

func (a *App) syncLoadMedia(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, id int64) (*syncMediaRow, error) {
	var m syncMediaRow
	err := q.QueryRowContext(ctx, `SELECT id, kind, title, tmdb_id, imdb_id, external_id, scrape_library_id FROM media_item WHERE id = ?`, id).
		Scan(&m.ID, &m.Kind, &m.Title, &m.TmdbID, &m.ImdbID, &m.ExternalID, &m.ScrapeLibraryID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}

func (a *App) syncItemVisible(ctx context.Context, q interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, visible map[int64]bool, itemID int64, item *syncMediaRow, limit *library.ContentLimit) (bool, error) {
	if item == nil {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT DISTINCT library_id FROM library_file WHERE media_item_id = ? AND library_id IS NOT NULL`, itemID)
	if err != nil {
		return false, err
	}
	hasLib := false
	visibleHit := false
	for rows.Next() {
		var lid int64
		if err := rows.Scan(&lid); err != nil {
			_ = rows.Close()
			return false, err
		}
		hasLib = true
		if visible[lid] {
			visibleHit = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()
	ok := false
	if hasLib {
		ok = visibleHit
	} else if item.ScrapeLibraryID.Valid {
		ok = visible[item.ScrapeLibraryID.Int64]
	} else {
		ok = true
	}
	if !ok || limit == nil || limit.Unrestricted() {
		return ok, nil
	}
	var rating sql.NullString
	err = q.QueryRowContext(ctx, `SELECT content_rating FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&rating)
	if err != nil && err != sql.ErrNoRows {
		return false, err
	}
	var raw *string
	if rating.Valid {
		v := rating.String
		raw = &v
	}
	return limit.Allows(raw), nil
}

func syncSameIdentity(media *syncMediaRow, kind string, tmdbID *int64, imdbID *string, identity *string) bool {
	if media == nil || media.Kind != kind {
		return false
	}
	if !media.TmdbID.Valid && !media.ImdbID.Valid {
		return tmdbID == nil && (imdbID == nil || *imdbID == "") && identity != nil && *identity == media.ExternalID
	}
	if tmdbID != nil && media.TmdbID.Valid && media.TmdbID.Int64 == *tmdbID {
		return true
	}
	if imdbID != nil && *imdbID != "" && media.ImdbID.Valid && media.ImdbID.String == *imdbID {
		return true
	}
	return false
}

func syncTimeEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

func syncTimeMax(a, b *time.Time) *time.Time {
	if b == nil {
		v := *a
		return &v
	}
	if a.After(*b) {
		v := *a
		return &v
	}
	v := *b
	return &v
}

func syncParseAwareTime(v any, locale string, checkFuture bool) (time.Time, map[string]any) {
	s, ok := v.(string)
	if !ok {
		return time.Time{}, detail("datetime_parsing", nil, "Input should be a valid datetime", v)
	}
	raw := strings.TrimSpace(s)
	if raw == "" {
		return time.Time{}, detail("datetime_parsing", nil, "Input should be a valid datetime", v)
	}
	awareLayouts := []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00"}
	for _, layout := range awareLayouts {
		if t, err := time.Parse(layout, raw); err == nil {
			t = normalizeUTCTime(t)
			if checkFuture && t.After(time.Now().UTC().Add(5*time.Second)) {
				return time.Time{}, detail("value_error", nil, i18n.T(locale, "errors.playbackSync.futureTime", nil), v)
			}
			return t, nil
		}
	}
	naiveLayouts := []string{
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05",
	}
	for _, layout := range naiveLayouts {
		if _, err := time.Parse(layout, raw); err == nil {
			return time.Time{}, detail("value_error", nil, i18n.T(locale, "errors.playbackSync.timezoneRequired", nil), v)
		}
	}
	return time.Time{}, detail("datetime_parsing", nil, "Input should be a valid datetime", v)
}

func withFieldLoc(d map[string]any, loc []string) map[string]any {
	inner, _ := d["location"].([]string)
	full := append(append([]string{}, loc...), inner...)
	d["location"] = full
	return d
}

func syncExtraFields(obj map[string]any, allowed map[string]bool, loc []string, details *[]map[string]any) {
	for key, v := range obj {
		if !allowed[key] {
			*details = append(*details, detail("extra_forbidden", append(append([]string{}, loc...), key), "Extra inputs are not permitted", v))
		}
	}
}

func syncParseStringField(obj map[string]any, name string, loc []string, required bool, nullable bool, minLen, maxLen int, details *[]map[string]any) (*string, bool) {
	v, present := obj[name]
	fieldLoc := append(append([]string{}, loc...), name)
	if !present {
		if required {
			*details = append(*details, detail("missing", fieldLoc, "Field required", nil))
			return nil, false
		}
		return nil, true
	}
	if v == nil {
		if nullable {
			return nil, true
		}
		*details = append(*details, detail("string_type", fieldLoc, "Input should be a valid string", v))
		return nil, false
	}
	s, ok := v.(string)
	if !ok {
		*details = append(*details, detail("string_type", fieldLoc, "Input should be a valid string", v))
		return nil, false
	}
	n := utf8.RuneCountInString(s)
	if minLen > 0 && n < minLen {
		*details = append(*details, detail("string_too_short", fieldLoc, fmt.Sprintf("String should have at least %d characters", minLen), s))
		return nil, false
	}
	if maxLen > 0 && n > maxLen {
		*details = append(*details, detail("string_too_long", fieldLoc, fmt.Sprintf("String should have at most %d characters", maxLen), s))
		return nil, false
	}
	return &s, true
}

func syncParseIntField(obj map[string]any, name string, loc []string, required bool, nullable bool, def *int64, ge *int64, details *[]map[string]any) (*int64, bool) {
	v, present := obj[name]
	fieldLoc := append(append([]string{}, loc...), name)
	if !present {
		if required {
			*details = append(*details, detail("missing", fieldLoc, "Field required", nil))
			return nil, false
		}
		if def == nil {
			return nil, true
		}
		d := *def
		return &d, true
	}
	if v == nil {
		if nullable {
			return nil, true
		}
		*details = append(*details, detail("int_type", fieldLoc, "Input should be a valid integer", v))
		return nil, false
	}
	n, ok := strictJSONInt(v)
	if !ok {
		*details = append(*details, detail("int_parsing", fieldLoc, "Input should be a valid integer", v))
		return nil, false
	}
	if ge != nil && n < *ge {
		*details = append(*details, detail("greater_than_equal", fieldLoc, fmt.Sprintf("Input should be greater than or equal to %d", *ge), v))
		return nil, false
	}
	return &n, true
}

func syncParseLiteralField(obj map[string]any, name string, loc []string, allowed []string, details *[]map[string]any) (string, bool) {
	v, present := obj[name]
	fieldLoc := append(append([]string{}, loc...), name)
	if !present {
		*details = append(*details, detail("missing", fieldLoc, "Field required", nil))
		return "", false
	}
	s, ok := v.(string)
	if !ok {
		*details = append(*details, detail("literal_error", fieldLoc, "Input should be a valid string", v))
		return "", false
	}
	for _, a := range allowed {
		if s == a {
			return s, true
		}
	}
	msg := "Input should be 'movie', 'tv' or 'video'"
	*details = append(*details, detail("literal_error", fieldLoc, msg, s))
	return "", false
}

func syncParseBoolField(obj map[string]any, name string, loc []string, details *[]map[string]any) (*bool, bool) {
	v, present := obj[name]
	fieldLoc := append(append([]string{}, loc...), name)
	if !present || v == nil {
		return nil, true
	}
	b, ok := v.(bool)
	if !ok {
		*details = append(*details, detail("bool_type", fieldLoc, "Input should be a valid boolean", v))
		return nil, false
	}
	return &b, true
}

func syncParseTimeField(obj map[string]any, name string, loc []string, required bool, nullable bool, checkFuture bool, locale string, details *[]map[string]any) (*time.Time, bool) {
	v, present := obj[name]
	fieldLoc := append(append([]string{}, loc...), name)
	if !present {
		if required {
			*details = append(*details, detail("missing", fieldLoc, "Field required", nil))
			return nil, false
		}
		return nil, true
	}
	if v == nil {
		if nullable {
			return nil, true
		}
		*details = append(*details, detail("datetime_parsing", fieldLoc, "Input should be a valid datetime", v))
		return nil, false
	}
	t, d := syncParseAwareTime(v, locale, checkFuture)
	if d != nil {
		*details = append(*details, withFieldLoc(d, fieldLoc))
		return nil, false
	}
	return &t, true
}

type syncRecordIn struct {
	MediaItemID       int64
	Kind              string
	TmdbID            *int64
	ImdbID            *string
	Identity          *string
	Season            int64
	Episode           int64
	SourceID          string
	WatchedAt         time.Time
	ExpectedUpdatedAt *time.Time
}

type syncImportIn struct {
	MemberID                int64
	ExpectedMemberCreatedAt *time.Time
	Records                 []syncRecordIn
}

func parseSyncImportIn(obj map[string]any, locale string) (syncImportIn, []map[string]any) {
	var req syncImportIn
	var details []map[string]any
	syncExtraFields(obj, map[string]bool{"member_id": true, "expected_member_created_at": true, "records": true}, []string{"body"}, &details)
	zero := int64(0)
	if mid, ok := syncParseIntField(obj, "member_id", []string{"body"}, false, false, &zero, &zero, &details); ok && mid != nil {
		req.MemberID = *mid
	}
	if t, ok := syncParseTimeField(obj, "expected_member_created_at", []string{"body"}, false, true, false, locale, &details); ok {
		req.ExpectedMemberCreatedAt = t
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
	if len(recList) < 1 {
		details = append(details, detail("too_short", []string{"body", "records"}, "List should have at least 1 item after validation, not 0", recRaw))
		return req, details
	}
	if len(recList) > 100 {
		details = append(details, detail("too_long", []string{"body", "records"}, fmt.Sprintf("List should have at most 100 items after validation, not %d", len(recList)), recRaw))
		return req, details
	}
	allowed := map[string]bool{
		"media_item_id": true, "kind": true, "tmdb_id": true, "imdb_id": true, "identity": true,
		"season": true, "episode": true, "source_id": true, "watched_at": true, "expected_updated_at": true,
	}
	one := int64(1)
	for idx, raw := range recList {
		loc := []string{"body", "records", strconv.Itoa(idx)}
		recObj, ok := raw.(map[string]any)
		if !ok {
			details = append(details, detail("model_attributes_type", loc, "Input should be a valid dictionary or object to extract fields from", raw))
			continue
		}
		syncExtraFields(recObj, allowed, loc, &details)
		var rec syncRecordIn
		if v, ok := syncParseIntField(recObj, "media_item_id", loc, true, false, nil, &one, &details); ok && v != nil {
			rec.MediaItemID = *v
		}
		if kind, ok := syncParseLiteralField(recObj, "kind", loc, []string{"movie", "tv", "video"}, &details); ok {
			rec.Kind = kind
		}
		if v, ok := syncParseIntField(recObj, "tmdb_id", loc, false, true, nil, &one, &details); ok {
			rec.TmdbID = v
		}
		if v, ok := syncParseStringField(recObj, "imdb_id", loc, false, true, 0, 0, &details); ok {
			rec.ImdbID = v
		}
		if v, ok := syncParseStringField(recObj, "identity", loc, false, true, 1, 0, &details); ok {
			rec.Identity = v
		}
		zeroI := int64(0)
		if v, ok := syncParseIntField(recObj, "season", loc, false, false, &zeroI, &zeroI, &details); ok && v != nil {
			rec.Season = *v
		}
		if v, ok := syncParseIntField(recObj, "episode", loc, false, false, &zeroI, &zeroI, &details); ok && v != nil {
			rec.Episode = *v
		}
		if v, ok := syncParseStringField(recObj, "source_id", loc, true, false, 1, 128, &details); ok && v != nil {
			rec.SourceID = *v
		}
		if t, ok := syncParseTimeField(recObj, "watched_at", loc, true, false, true, locale, &details); ok && t != nil {
			rec.WatchedAt = *t
		}
		if t, ok := syncParseTimeField(recObj, "expected_updated_at", loc, true, true, true, locale, &details); ok {
			rec.ExpectedUpdatedAt = t
		}
		req.Records = append(req.Records, rec)
	}
	return req, details
}

type syncChangeIn struct {
	MediaItemID       int64
	Kind              string
	TmdbID            *int64
	ImdbID            *string
	Identity          *string
	Season            *int64
	Episode           *int64
	ExpectedUpdatedAt *time.Time
	Played            *bool
	PositionMs        *int64
	IsFavorite        *bool
	DismissContinue   *bool
	LastPlayedAt      *time.Time
}

type syncStateIn struct {
	MemberID int64
	Changes  []syncChangeIn
}

func parseSyncStateIn(obj map[string]any, locale string) (syncStateIn, []map[string]any) {
	var req syncStateIn
	var details []map[string]any
	syncExtraFields(obj, map[string]bool{"member_id": true, "changes": true}, []string{"body"}, &details)
	zero := int64(0)
	if mid, ok := syncParseIntField(obj, "member_id", []string{"body"}, false, false, &zero, &zero, &details); ok && mid != nil {
		req.MemberID = *mid
	}
	chRaw, present := obj["changes"]
	if !present {
		details = append(details, detail("missing", []string{"body", "changes"}, "Field required", nil))
		return req, details
	}
	chList, ok := chRaw.([]any)
	if !ok {
		details = append(details, detail("list_type", []string{"body", "changes"}, "Input should be a valid list", chRaw))
		return req, details
	}
	if len(chList) < 1 {
		details = append(details, detail("too_short", []string{"body", "changes"}, "List should have at least 1 item after validation, not 0", chRaw))
		return req, details
	}
	if len(chList) > 100 {
		details = append(details, detail("too_long", []string{"body", "changes"}, fmt.Sprintf("List should have at most 100 items after validation, not %d", len(chList)), chRaw))
		return req, details
	}
	allowed := map[string]bool{
		"media_item_id": true, "kind": true, "tmdb_id": true, "imdb_id": true, "identity": true,
		"season": true, "episode": true, "expected_updated_at": true, "played": true,
		"position_ms": true, "is_favorite": true, "dismiss_continue": true, "last_played_at": true,
	}
	one := int64(1)
	zeroI := int64(0)
	for idx, raw := range chList {
		loc := []string{"body", "changes", strconv.Itoa(idx)}
		chObj, ok := raw.(map[string]any)
		if !ok {
			details = append(details, detail("model_attributes_type", loc, "Input should be a valid dictionary or object to extract fields from", raw))
			continue
		}
		syncExtraFields(chObj, allowed, loc, &details)
		before := len(details)
		var ch syncChangeIn
		if v, ok := syncParseIntField(chObj, "media_item_id", loc, true, false, nil, &one, &details); ok && v != nil {
			ch.MediaItemID = *v
		}
		if kind, ok := syncParseLiteralField(chObj, "kind", loc, []string{"movie", "tv", "video"}, &details); ok {
			ch.Kind = kind
		}
		if v, ok := syncParseIntField(chObj, "tmdb_id", loc, false, true, nil, &one, &details); ok {
			ch.TmdbID = v
		}
		if v, ok := syncParseStringField(chObj, "imdb_id", loc, false, true, 0, 0, &details); ok {
			ch.ImdbID = v
		}
		if v, ok := syncParseStringField(chObj, "identity", loc, false, true, 1, 0, &details); ok {
			ch.Identity = v
		}
		if v, ok := syncParseIntField(chObj, "season", loc, false, true, nil, &zeroI, &details); ok {
			ch.Season = v
		}
		if v, ok := syncParseIntField(chObj, "episode", loc, false, true, nil, &zeroI, &details); ok {
			ch.Episode = v
		}
		if t, ok := syncParseTimeField(chObj, "expected_updated_at", loc, true, true, true, locale, &details); ok {
			ch.ExpectedUpdatedAt = t
		}
		if v, ok := syncParseBoolField(chObj, "played", loc, &details); ok {
			ch.Played = v
		}
		if v, ok := syncParseIntField(chObj, "position_ms", loc, false, true, nil, &zeroI, &details); ok {
			ch.PositionMs = v
		}
		if v, ok := syncParseBoolField(chObj, "is_favorite", loc, &details); ok {
			ch.IsFavorite = v
		}
		if v, ok := syncParseBoolField(chObj, "dismiss_continue", loc, &details); ok {
			ch.DismissContinue = v
		}
		if t, ok := syncParseTimeField(chObj, "last_played_at", loc, false, true, true, locale, &details); ok {
			ch.LastPlayedAt = t
		}
		if len(details) == before {
			shapeErr := func(key string) {
				details = append(details, detail("value_error", loc, i18n.T(locale, key, nil), raw))
			}
			if ch.Played == nil && ch.PositionMs == nil && ch.IsFavorite == nil && ch.DismissContinue == nil {
				shapeErr("errors.playbackSync.nothingToWrite")
			} else if ch.Season == nil && ch.Episode != nil {
				shapeErr("errors.playbackSync.seasonRequired")
			} else if ch.Kind != "tv" && ((ch.Season != nil && *ch.Season != 0) || (ch.Episode != nil && *ch.Episode != 0)) {
				shapeErr("errors.playbackSync.movieUnits")
			} else if ch.Kind == "tv" && ch.Episode != nil && *ch.Episode == 0 {
				shapeErr("errors.playbackSync.episodeFromOne")
			} else if ch.Kind == "tv" && ch.Episode == nil && (ch.Played != nil || ch.PositionMs != nil || ch.DismissContinue != nil || ch.LastPlayedAt != nil) {
				shapeErr("errors.playbackSync.favoriteOnly")
			} else if ch.Played != nil && *ch.Played && ch.PositionMs != nil && *ch.PositionMs != 0 {
				shapeErr("errors.playbackSync.watchedNoPosition")
			}
		}
		req.Changes = append(req.Changes, ch)
	}
	return req, details
}

func (a *App) handlePlaybackSyncCatalog(w http.ResponseWriter, r *http.Request) {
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
	memberParam, d1 := parseHistoryQueryInt(q, "member_id", 0, 0)
	limitParam, d2 := parseHistoryQueryInt(q, "limit", 1, 100)
	tmdbParam, d3 := parseHistoryQueryInt(q, "tmdb_id", 1, 0)
	details := append([]map[string]any{}, d1...)
	details = append(details, d2...)
	details = append(details, d3...)
	kinds := []string{"movie", "tv"}
	if vals, present := q["kinds"]; present && len(vals) > 0 {
		kinds = nil
		for _, raw := range vals {
			if raw != "movie" && raw != "tv" && raw != "video" {
				details = append(details, detail("literal_error", []string{"query", "kinds"}, "Input should be 'movie', 'tv' or 'video'", raw))
				continue
			}
			kinds = append(kinds, raw)
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	memberID := int64(0)
	if memberParam != nil {
		memberID = *memberParam
	}
	limit := int64(50)
	if limitParam != nil {
		limit = *limitParam
	}
	var tmdbID *int64
	if tmdbParam != nil {
		tmdbID = tmdbParam
	}
	cursorRaw := strings.TrimSpace(q.Get("cursor"))
	if err := a.syncTargetMember(ctx, memberID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	visible, err := a.syncVisible(ctx, p, memberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ownerLimit, err := a.syncOwnerContentLimit(ctx, memberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var cursorParts [3]int64
	hasCursor := cursorRaw != ""
	if hasCursor {
		parts := strings.Split(cursorRaw, ":")
		if len(parts) != 3 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.playbackSync.cursorInvalid", nil))
			return
		}
		valid := true
		for i, part := range parts {
			n, err := strconv.ParseInt(part, 10, 64)
			if err != nil || n < 0 {
				valid = false
				break
			}
			cursorParts[i] = n
		}
		if !valid {
			writeAppError(w, r, locale, apperr.BadRequest("errors.playbackSync.cursorInvalid", nil))
			return
		}
	}
	if len(visible) == 0 || len(kinds) == 0 {
		writeOK(w, map[string]any{"items": []map[string]any{}, "next_cursor": nil}, "success")
		return
	}
	visIDs := sortedIDs(visible)
	query := `SELECT DISTINCT lf.media_item_id, lf.season_number, lf.episode_number
FROM library_file lf JOIN media_item mi ON mi.id = lf.media_item_id
WHERE lf.state = 'in_place' AND lf.library_id IN (` + playlistPlaceholders(len(visIDs)) + `) AND mi.kind IN (` + playlistPlaceholders(len(kinds)) + `)`
	args := append(int64Args(visIDs), stringArgs(kinds)...)
	if tmdbID != nil {
		query += " AND mi.tmdb_id = ?"
		args = append(args, *tmdbID)
	}
	if hasCursor {
		query += " AND (lf.media_item_id > ? OR (lf.media_item_id = ? AND lf.season_number > ?) OR (lf.media_item_id = ? AND lf.season_number = ? AND lf.episode_number > ?))"
		args = append(args, cursorParts[0], cursorParts[0], cursorParts[1], cursorParts[0], cursorParts[1], cursorParts[2])
	}
	query += " ORDER BY lf.media_item_id, lf.season_number, lf.episode_number LIMIT ?"
	args = append(args, limit+1)
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var units []playbackUnitKey
	for rows.Next() {
		var u playbackUnitKey
		if err := rows.Scan(&u.ItemID, &u.Season, &u.Episode); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		units = append(units, u)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	hasMore := int64(len(units)) > limit
	if hasMore {
		units = units[:limit]
	}
	var nextCursor any
	if hasMore && len(units) > 0 {
		last := units[len(units)-1]
		nextCursor = fmt.Sprintf("%d:%d:%d", last.ItemID, last.Season, last.Episode)
	}
	if len(units) == 0 {
		writeOK(w, map[string]any{"items": []map[string]any{}, "next_cursor": nextCursor}, "success")
		return
	}
	unitSet := map[playbackUnitKey]bool{}
	itemSet := map[int64]bool{}
	for _, u := range units {
		unitSet[u] = true
		itemSet[u.ItemID] = true
	}
	itemIDs := sortedIDs(itemSet)
	mediaMap := map[int64]*syncMediaRow{}
	mediaRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, kind, title, tmdb_id, imdb_id, external_id, scrape_library_id FROM media_item WHERE id IN (`+playlistPlaceholders(len(itemIDs))+`)`, int64Args(itemIDs)...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for mediaRows.Next() {
		var m syncMediaRow
		if err := mediaRows.Scan(&m.ID, &m.Kind, &m.Title, &m.TmdbID, &m.ImdbID, &m.ExternalID, &m.ScrapeLibraryID); err != nil {
			_ = mediaRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		mediaMap[m.ID] = &m
	}
	if err := mediaRows.Err(); err != nil {
		_ = mediaRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = mediaRows.Close()

	type stateRow struct {
		ID                int64
		Played            bool
		PositionMs        int64
		IsFavorite        bool
		UpdatedAt         time.Time
		LastPlayedAt      *time.Time
		ContinueDismissed bool
	}
	states := map[playbackUnitKey]*stateRow{}
	stateRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, media_item_id, season_number, episode_number, played, position_ms, is_favorite, updated_at, last_played_at, continue_dismissed
FROM playback_state WHERE member_id = ? AND media_item_id IN (`+playlistPlaceholders(len(itemIDs))+`)`, append([]any{memberID}, int64Args(itemIDs)...)...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for stateRows.Next() {
		var u playbackUnitKey
		var st stateRow
		var played, fav, dismissed int64
		var updatedRaw string
		var lastRaw sql.NullString
		if err := stateRows.Scan(&st.ID, &u.ItemID, &u.Season, &u.Episode, &played, &st.PositionMs, &fav, &updatedRaw, &lastRaw, &dismissed); err != nil {
			_ = stateRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		st.Played, st.IsFavorite, st.ContinueDismissed = played != 0, fav != 0, dismissed != 0
		st.UpdatedAt, err = settings.ParseDBTime(updatedRaw)
		if err != nil {
			_ = stateRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		if lastRaw.Valid && strings.TrimSpace(lastRaw.String) != "" {
			t, err := settings.ParseDBTime(lastRaw.String)
			if err != nil {
				_ = stateRows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			st.LastPlayedAt = &t
		}
		states[u] = &st
	}
	if err := stateRows.Err(); err != nil {
		_ = stateRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = stateRows.Close()

	type folderRow struct {
		ID         int64
		Season     int64
		IsFavorite bool
		UpdatedAt  time.Time
	}
	folders := map[int64][]folderRow{}
	tvIDs := []int64{}
	for id, m := range mediaMap {
		if m.Kind == "tv" {
			tvIDs = append(tvIDs, id)
		}
	}
	if len(tvIDs) > 0 {
		sort.Slice(tvIDs, func(i, j int) bool { return tvIDs[i] < tvIDs[j] })
		fRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, media_item_id, season_number, is_favorite, updated_at FROM playback_state
WHERE member_id = ? AND media_item_id IN (`+playlistPlaceholders(len(tvIDs))+`) AND episode_number = -1 ORDER BY season_number`, append([]any{memberID}, int64Args(tvIDs)...)...)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for fRows.Next() {
			var f folderRow
			var itemID int64
			var fav int64
			var updatedRaw string
			if err := fRows.Scan(&f.ID, &itemID, &f.Season, &fav, &updatedRaw); err != nil {
				_ = fRows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			f.IsFavorite = fav != 0
			f.UpdatedAt, err = settings.ParseDBTime(updatedRaw)
			if err != nil {
				_ = fRows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			folders[itemID] = append(folders[itemID], f)
		}
		if err := fRows.Err(); err != nil {
			_ = fRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		_ = fRows.Close()
	}

	logRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, member_id, media_item_id, kind, title, season_number, episode_number, client, device_name, started_at, last_seen_at, ended_at, start_position_ms, end_position_ms, watched_ms, completed
FROM playback_log WHERE member_id = ? AND media_item_id IN (`+playlistPlaceholders(len(itemIDs))+`)`, append([]any{memberID}, int64Args(itemIDs)...)...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var logs []watchLogRow
	for logRows.Next() {
		var row watchLogRow
		var startedRaw, lastSeenRaw string
		var endedRaw sql.NullString
		var completed int64
		if err := logRows.Scan(&row.ID, &row.MemberID, &row.MediaItemID, &row.Kind, &row.Title, &row.SeasonNumber, &row.EpisodeNumber, &row.Client, &row.DeviceName, &startedRaw, &lastSeenRaw, &endedRaw, &row.StartPositionMs, &row.EndPositionMs, &row.WatchedMs, &completed); err != nil {
			_ = logRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		u := playbackUnitKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		if !unitSet[u] {
			continue
		}
		row.StartedAt, err = settings.ParseDBTime(startedRaw)
		if err != nil {
			_ = logRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		row.LastSeenAt, err = settings.ParseDBTime(lastSeenRaw)
		if err != nil {
			_ = logRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		row.Completed = completed != 0
		if endedRaw.Valid && strings.TrimSpace(endedRaw.String) != "" {
			et, err := settings.ParseDBTime(endedRaw.String)
			if err != nil {
				_ = logRows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			row.EndedAt = &et
		}
		logs = append(logs, row)
	}
	if err := logRows.Err(); err != nil {
		_ = logRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = logRows.Close()

	targets, err := a.watchTargetsFor(ctx, logs, visible, true)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	watches := map[playbackUnitKey][]map[string]any{}
	for _, u := range units {
		watches[u] = []map[string]any{}
	}
	now := time.Now().UTC()
	for _, viewing := range groupWatchViewings(logs, targets.durations) {
		if !viewing.finished() {
			continue
		}
		last := viewing.Segments[len(viewing.Segments)-1]
		when := effectivePlaybackEnd(last, now)
		if when == nil {
			continue
		}
		u := playbackUnitKey{last.MediaItemID, last.SeasonNumber, last.EpisodeNumber}
		watches[u] = append(watches[u], map[string]any{
			"id": viewing.sourceID(), "watched_at": settings.FormatAPITime(*when),
			"basis": "playback", "source_ids": viewing.sourceIDs(),
		})
	}
	impRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, media_item_id, season_number, episode_number, watched_at FROM watch_record WHERE member_id = ? AND media_item_id IN (`+playlistPlaceholders(len(itemIDs))+`)`, append([]any{memberID}, int64Args(itemIDs)...)...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type importWatch struct {
		ID   int64
		Unit playbackUnitKey
		When time.Time
	}
	var imports []importWatch
	for impRows.Next() {
		var rec importWatch
		var whenRaw string
		if err := impRows.Scan(&rec.ID, &rec.Unit.ItemID, &rec.Unit.Season, &rec.Unit.Episode, &whenRaw); err != nil {
			_ = impRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		if !unitSet[rec.Unit] {
			continue
		}
		rec.When, err = settings.ParseDBTime(whenRaw)
		if err != nil {
			_ = impRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		imports = append(imports, rec)
	}
	if err := impRows.Err(); err != nil {
		_ = impRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = impRows.Close()
	for _, rec := range imports {
		dup := false
		for _, w := range watches[rec.Unit] {
			if w["basis"] != "playback" {
				continue
			}
			if raw, ok := w["watched_at"].(string); ok {
				if t, err := time.Parse(time.RFC3339Nano, raw); err == nil {
					diff := t.Sub(rec.When)
					if diff < 0 {
						diff = -diff
					}
					if diff < time.Second {
						dup = true
						break
					}
				}
			}
		}
		if !dup {
			watches[rec.Unit] = append(watches[rec.Unit], map[string]any{
				"id": fmt.Sprintf("import:%d", rec.ID), "watched_at": settings.FormatAPITime(rec.When),
				"basis": "import", "source_ids": []string{},
			})
		}
	}

	items := make([]map[string]any, 0, len(units))
	for _, u := range units {
		m := mediaMap[u.ItemID]
		if m == nil {
			continue
		}
		visOwner, err := a.syncItemVisible(ctx, a.DB.SQL, visible, m.ID, m, ownerLimit)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		actorVis, err := a.Library.VisibleIDs(ctx, p)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		visActor, err := a.syncItemVisible(ctx, a.DB.SQL, actorVis, m.ID, m, nil)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if !visOwner || !visActor {
			continue
		}
		st := states[u]
		if st != nil && st.Played && len(watches[u]) == 0 {
			when := st.UpdatedAt
			if st.LastPlayedAt != nil {
				when = *st.LastPlayedAt
			}
			watches[u] = append(watches[u], map[string]any{
				"id": fmt.Sprintf("state:%d", st.ID), "watched_at": settings.FormatAPITime(when),
				"basis": "state", "source_ids": []string{},
			})
		}
		var favorite any
		var seasonFavorites []map[string]any
		var series *folderRow
		for i := range folders[m.ID] {
			f := folders[m.ID][i]
			if f.Season == -1 {
				series = &f
			} else if f.Season >= 0 {
				seasonFavorites = append(seasonFavorites, map[string]any{
					"season": f.Season, "is_favorite": f.IsFavorite, "updated_at": settings.FormatAPITime(f.UpdatedAt),
				})
			}
		}
		if seasonFavorites == nil {
			seasonFavorites = []map[string]any{}
		}
		if series != nil {
			favorite = map[string]any{"is_favorite": series.IsFavorite, "updated_at": settings.FormatAPITime(series.UpdatedAt)}
		}
		var tmdbArg, imdbArg any
		if m.TmdbID.Valid {
			tmdbArg = m.TmdbID.Int64
		}
		if m.ImdbID.Valid {
			imdbArg = m.ImdbID.String
		}
		media := map[string]any{
			"id": m.ID, "kind": m.Kind, "title": m.Title, "tmdb_id": tmdbArg, "imdb_id": imdbArg,
			"identity": m.ExternalID, "favorite": favorite, "season_favorites": seasonFavorites,
		}
		var updatedAt, lastPlayedAt any
		played, pos, fav, dismissed := false, int64(0), false, false
		if st != nil {
			updatedAt = settings.FormatAPITime(st.UpdatedAt)
			if st.LastPlayedAt != nil {
				lastPlayedAt = settings.FormatAPITime(*st.LastPlayedAt)
			}
			played, pos, fav, dismissed = st.Played, st.PositionMs, st.IsFavorite, st.ContinueDismissed
		}
		items = append(items, map[string]any{
			"media": media, "season": u.Season, "episode": u.Episode,
			"played": played, "position_ms": pos, "is_favorite": fav,
			"updated_at": updatedAt, "last_played_at": lastPlayedAt,
			"continue_dismissed": dismissed, "watches": watches[u],
		})
	}
	writeOK(w, map[string]any{"items": items, "next_cursor": nextCursor}, "success")
}

func stringArgs(vals []string) []any {
	out := make([]any, len(vals))
	for i, v := range vals {
		out[i] = v
	}
	return out
}

func syncIsConstraintError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unique constraint") || strings.Contains(msg, "constraint failed")
}

func syncSavepoint(tx *sql.Tx, name string) error {
	_, err := tx.Exec("SAVEPOINT " + name)
	return err
}

func syncReleaseSavepoint(tx *sql.Tx, name string) error {
	_, err := tx.Exec("RELEASE SAVEPOINT " + name)
	return err
}

func syncRollbackSavepoint(tx *sql.Tx, name string) error {
	if _, err := tx.Exec("ROLLBACK TO SAVEPOINT " + name); err != nil {
		return err
	}
	_, err := tx.Exec("RELEASE SAVEPOINT " + name)
	return err
}

func syncLockTitles(tx *sql.Tx) error {
	_, err := tx.Exec(`UPDATE playback_state SET member_id = member_id WHERE id IS NULL`)
	return err
}

func syncNotePlayback(ctx context.Context, tx *sql.Tx, memberID, mediaItemID int64, playedAt, stamp time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE playback_state SET continue_dismissed = 0, continue_dismissed_at = NULL, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND continue_dismissed != 0 AND (continue_dismissed_at IS NULL OR ? > continue_dismissed_at)`,
		settings.FormatDBTime(stamp), memberID, mediaItemID, settings.FormatDBTime(playedAt))
	return err
}

func syncRestoreContinue(ctx context.Context, tx *sql.Tx, memberID, mediaItemID int64, stamp time.Time) error {
	_, err := tx.ExecContext(ctx, `UPDATE playback_state SET continue_dismissed = 0, continue_dismissed_at = NULL, updated_at = ?
WHERE member_id = ? AND media_item_id = ? AND continue_dismissed != 0`,
		settings.FormatDBTime(stamp), memberID, mediaItemID)
	return err
}

func (a *App) handlePlaybackSyncImport(w http.ResponseWriter, r *http.Request) {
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
	req, details := parseSyncImportIn(obj, locale)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	outcomes, err := a.syncImportRecords(ctx, p, req, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"outcomes": outcomes}, "success")
}

func syncConflictOutcomes(n int, locale string) []map[string]any {
	out := make([]map[string]any, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, map[string]any{"status": "conflict", "state_version": nil})
	}
	return out
}

func (a *App) syncImportRecords(ctx context.Context, actor *auth.Principal, req syncImportIn, locale string) ([]map[string]any, error) {
	source := "api"
	if req.ExpectedMemberCreatedAt != nil {
		tx, err := a.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer func() { _ = tx.Rollback() }()
		if err := syncLockTitles(tx); err != nil {
			return nil, err
		}
		var status string
		var createdRaw string
		err = tx.QueryRowContext(ctx, `SELECT status, created_at FROM member WHERE id = ?`, req.MemberID).Scan(&status, &createdRaw)
		if err == sql.ErrNoRows || (err == nil && status != "active") {
			return syncConflictOutcomes(len(req.Records), locale), nil
		}
		if err != nil {
			return nil, err
		}
		created, err := settings.ParseDBTime(createdRaw)
		if err != nil {
			return nil, err
		}
		if !created.Equal(*req.ExpectedMemberCreatedAt) {
			return syncConflictOutcomes(len(req.Records), locale), nil
		}
		visible, err := a.syncVisible(ctx, actor, req.MemberID)
		if err != nil {
			return nil, err
		}
		ownerLimit, err := a.syncOwnerContentLimit(ctx, req.MemberID)
		if err != nil {
			return nil, err
		}
		outcomes, err := a.syncImportInTx(ctx, tx, req, visible, ownerLimit, source)
		if err != nil {
			return nil, err
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
		return outcomes, nil
	}
	if err := a.syncTargetMember(ctx, req.MemberID); err != nil {
		return nil, err
	}
	visible, err := a.syncVisible(ctx, actor, req.MemberID)
	if err != nil {
		return nil, err
	}
	ownerLimit, err := a.syncOwnerContentLimit(ctx, req.MemberID)
	if err != nil {
		return nil, err
	}
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := syncLockTitles(tx); err != nil {
		return nil, err
	}
	outcomes, err := a.syncImportInTx(ctx, tx, req, visible, ownerLimit, source)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return outcomes, nil
}

type syncVersion struct {
	set bool
	val *time.Time
}

func (v syncVersion) get(current *time.Time) *time.Time {
	if v.set {
		return v.val
	}
	return current
}

func (v *syncVersion) setIfAbsent(val *time.Time) {
	if !v.set {
		v.set = true
		v.val = val
	}
}

func (a *App) syncImportInTx(ctx context.Context, tx *sql.Tx, req syncImportIn, visible map[int64]bool, ownerLimit *library.ContentLimit, source string) ([]map[string]any, error) {
	versions := map[playbackUnitKey]*syncVersion{}
	outcomes := make([]map[string]any, 0, len(req.Records))
	for idx, rec := range req.Records {
		var priorID int64
		var priorItem, priorSeason, priorEpisode int64
		var priorWatchedRaw, priorVersionRaw string
		err := tx.QueryRowContext(ctx, `SELECT id, media_item_id, season_number, episode_number, watched_at, state_version FROM watch_record WHERE member_id = ? AND source = ? AND source_id = ?`,
			req.MemberID, source, rec.SourceID).Scan(&priorID, &priorItem, &priorSeason, &priorEpisode, &priorWatchedRaw, &priorVersionRaw)
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		if err == nil {
			priorWatched, err := settings.ParseDBTime(priorWatchedRaw)
			if err != nil {
				return nil, err
			}
			same := priorItem == rec.MediaItemID && priorSeason == rec.Season && priorEpisode == rec.Episode && priorWatched.Equal(rec.WatchedAt)
			var versionArg any
			if same {
				priorVersion, err := settings.ParseDBTime(priorVersionRaw)
				if err != nil {
					return nil, err
				}
				versionArg = settings.FormatAPITime(priorVersion)
			}
			status := "mismatch"
			if same {
				status = "already"
			}
			outcomes = append(outcomes, map[string]any{"status": status, "state_version": versionArg})
			continue
		}
		media, err := a.syncLoadMedia(ctx, tx, rec.MediaItemID)
		if err != nil {
			return nil, err
		}
		if !syncSameIdentity(media, rec.Kind, rec.TmdbID, rec.ImdbID, rec.Identity) ||
			(rec.Kind != "tv" && (rec.Season != 0 || rec.Episode != 0)) ||
			(rec.Kind == "tv" && rec.Episode < 1) {
			outcomes = append(outcomes, map[string]any{"status": "mismatch", "state_version": nil})
			continue
		}
		u := playbackUnitKey{rec.MediaItemID, rec.Season, rec.Episode}
		hasFile := false
		if len(visible) > 0 {
			visIDs := sortedIDs(visible)
			args := []any{rec.MediaItemID, rec.Season, rec.Episode}
			args = append(args, int64Args(visIDs)...)
			var fileID int64
			err := tx.QueryRowContext(ctx, `SELECT id FROM library_file WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND state = 'in_place' AND library_id IN (`+playlistPlaceholders(len(visIDs))+`) LIMIT 1`, args...).Scan(&fileID)
			if err == nil {
				hasFile = true
			} else if err != sql.ErrNoRows {
				return nil, err
			}
		}
		visOwner, err := a.syncItemVisible(ctx, tx, visible, media.ID, media, ownerLimit)
		if err != nil {
			return nil, err
		}
		actorVis, err := a.Library.VisibleIDs(ctx, &auth.Principal{Kind: "admin", IsAdmin: true})
		if err != nil {
			return nil, err
		}
		visActor, err := a.syncItemVisible(ctx, tx, actorVis, media.ID, media, nil)
		if err != nil {
			return nil, err
		}
		if !visOwner || !visActor {
			hasFile = false
		}
		if !hasFile {
			outcomes = append(outcomes, map[string]any{"status": "not_found", "state_version": nil})
			continue
		}
		var stateID, statePos, statePlayCount int64
		var stateUpdatedRaw string
		var stateLastRaw sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT id, updated_at, last_played_at, position_ms, play_count FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			req.MemberID, u.ItemID, u.Season, u.Episode).Scan(&stateID, &stateUpdatedRaw, &stateLastRaw, &statePos, &statePlayCount)
		stateExists := err == nil
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		var stateUpdated *time.Time
		var stateLast *time.Time
		if stateExists {
			t, err := settings.ParseDBTime(stateUpdatedRaw)
			if err != nil {
				return nil, err
			}
			stateUpdated = &t
			if stateLastRaw.Valid && strings.TrimSpace(stateLastRaw.String) != "" {
				t, err := settings.ParseDBTime(stateLastRaw.String)
				if err != nil {
					return nil, err
				}
				stateLast = &t
			}
		}
		version := versions[u]
		if version == nil {
			version = &syncVersion{}
			versions[u] = version
		}
		initial := version.get(stateUpdated)
		if !syncTimeEqual(initial, rec.ExpectedUpdatedAt) {
			outcomes = append(outcomes, map[string]any{"status": "conflict", "state_version": nil})
			continue
		}
		spName := fmt.Sprintf("sync_import_%d", idx)
		if err := syncSavepoint(tx, spName); err != nil {
			return nil, err
		}
		stamp := normalizeUTCTime(time.Now().UTC())
		when := rec.WatchedAt
		conflict := false
		if stateExists {
			newLast := when
			if stateLast != nil && stateLast.After(when) {
				newLast = *stateLast
			}
			newPos := statePos
			if stateLast == nil || !when.Before(*stateLast) {
				newPos = 0
			}
			newCount := statePlayCount
			if newCount < 1 {
				newCount = 1
			}
			res, err := tx.ExecContext(ctx, `UPDATE playback_state SET played = 1, updated_at = ?, last_played_at = ?, play_count = ?, position_ms = ?
WHERE id = ? AND updated_at = ?`,
				settings.FormatDBTime(stamp), settings.FormatDBTime(newLast), newCount, newPos, stateID, settings.FormatDBTime(*stateUpdated))
			if err != nil {
				if syncIsConstraintError(err) {
					conflict = true
				} else {
					return nil, err
				}
			} else if affected, _ := res.RowsAffected(); affected != 1 {
				conflict = true
			}
		} else {
			stampDB := settings.FormatDBTime(stamp)
			_, err := tx.ExecContext(ctx, `INSERT INTO playback_state (created_at, updated_at, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, member_id, continue_dismissed)
VALUES (?, ?, ?, ?, ?, 0, 1, 1, 0, ?, ?, 0)`,
				stampDB, stampDB, u.ItemID, u.Season, u.Episode, settings.FormatDBTime(when), req.MemberID)
			if err != nil {
				if syncIsConstraintError(err) {
					conflict = true
				} else {
					return nil, err
				}
			}
		}
		if conflict {
			if err := syncRollbackSavepoint(tx, spName); err != nil {
				return nil, err
			}
			outcomes = append(outcomes, map[string]any{"status": "conflict", "state_version": nil})
			continue
		}
		if err := syncNotePlayback(ctx, tx, req.MemberID, u.ItemID, when, stamp); err != nil {
			return nil, err
		}
		stampDB := settings.FormatDBTime(stamp)
		_, err = tx.ExecContext(ctx, `INSERT INTO watch_record (created_at, updated_at, member_id, media_item_id, season_number, episode_number, watched_at, state_version, source, source_id)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			stampDB, stampDB, req.MemberID, u.ItemID, u.Season, u.Episode, settings.FormatDBTime(when), stampDB, source, rec.SourceID)
		if err != nil {
			if syncIsConstraintError(err) {
				if err := syncRollbackSavepoint(tx, spName); err != nil {
					return nil, err
				}
				outcomes = append(outcomes, map[string]any{"status": "conflict", "state_version": nil})
				continue
			}
			return nil, err
		}
		if err := syncReleaseSavepoint(tx, spName); err != nil {
			return nil, err
		}
		version.setIfAbsent(initial)
		outcomes = append(outcomes, map[string]any{"status": "applied", "state_version": settings.FormatAPITime(stamp)})
	}
	return outcomes, nil
}

func (a *App) handlePlaybackSyncState(w http.ResponseWriter, r *http.Request) {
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
	req, details := parseSyncStateIn(obj, locale)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if err := a.syncTargetMember(ctx, req.MemberID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	visible, err := a.syncVisible(ctx, p, req.MemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ownerLimit, err := a.syncOwnerContentLimit(ctx, req.MemberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	tx, err := a.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = tx.Rollback() }()
	if err := syncLockTitles(tx); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	outcomes, err := a.syncApplyStateTx(ctx, tx, req, visible, ownerLimit, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := tx.Commit(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"outcomes": outcomes}, "success")
}

type syncRestore struct {
	PlayedAt time.Time
	Stamp    time.Time
}

type syncAnchor struct {
	Season  int64
	Episode int64
}

func syncContinueAnchor(ctx context.Context, tx *sql.Tx, memberID, mediaItemID int64) (*syncAnchor, error) {
	var a syncAnchor
	err := tx.QueryRowContext(ctx, `SELECT season_number, episode_number FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND last_played_at IS NOT NULL AND season_number >= 0 AND episode_number >= 0
ORDER BY last_played_at DESC, id DESC LIMIT 1`, memberID, mediaItemID).Scan(&a.Season, &a.Episode)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &a, nil
}

func syncHasDismissedRows(ctx context.Context, tx *sql.Tx, memberID, mediaItemID int64) (bool, error) {
	var one int64
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM playback_state WHERE member_id = ? AND media_item_id = ? AND continue_dismissed = 1 LIMIT 1`, memberID, mediaItemID).Scan(&one)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (a *App) syncApplyStateTx(ctx context.Context, tx *sql.Tx, req syncStateIn, visible map[int64]bool, ownerLimit *library.ContentLimit, locale string) ([]map[string]any, error) {
	outcomes := make([]map[string]any, 0, len(req.Changes))
	versions := map[playbackUnitKey]*syncVersion{}
	restores := map[int64]syncRestore{}
	dismissed := map[int64]bool{}
	for idx, ch := range req.Changes {
		media, err := a.syncLoadMedia(ctx, tx, ch.MediaItemID)
		if err != nil {
			return nil, err
		}
		if !syncSameIdentity(media, ch.Kind, ch.TmdbID, ch.ImdbID, ch.Identity) {
			outcomes = append(outcomes, map[string]any{"status": "mismatch", "state_version": nil})
			continue
		}
		var seasonVal, episodeVal int64
		var querySeason, queryEpisode *int64
		if ch.Kind != "tv" {
			seasonVal, episodeVal = 0, 0
			z := int64(0)
			querySeason, queryEpisode = &z, &z
		} else {
			if ch.Season == nil {
				seasonVal = -1
			} else {
				seasonVal = *ch.Season
				querySeason = ch.Season
			}
			if ch.Episode == nil {
				episodeVal = -1
			} else {
				episodeVal = *ch.Episode
				queryEpisode = ch.Episode
			}
		}
		u := playbackUnitKey{media.ID, seasonVal, episodeVal}
		hasFile := false
		if len(visible) > 0 {
			visIDs := sortedIDs(visible)
			query := `SELECT id FROM library_file WHERE media_item_id = ? AND state = 'in_place' AND library_id IN (` + playlistPlaceholders(len(visIDs)) + `)`
			args := []any{media.ID}
			args = append(args, int64Args(visIDs)...)
			if querySeason != nil {
				query += " AND season_number = ?"
				args = append(args, *querySeason)
			}
			if queryEpisode != nil {
				query += " AND episode_number = ?"
				args = append(args, *queryEpisode)
			}
			query += " LIMIT 1"
			var fileID int64
			err := tx.QueryRowContext(ctx, query, args...).Scan(&fileID)
			if err == nil {
				hasFile = true
			} else if err != sql.ErrNoRows {
				return nil, err
			}
		}
		visOwner, err := a.syncItemVisible(ctx, tx, visible, media.ID, media, ownerLimit)
		if err != nil {
			return nil, err
		}
		actorVis, err := a.Library.VisibleIDs(ctx, &auth.Principal{Kind: "admin", IsAdmin: true})
		if err != nil {
			return nil, err
		}
		visActor, err := a.syncItemVisible(ctx, tx, actorVis, media.ID, media, nil)
		if err != nil {
			return nil, err
		}
		if !visOwner || !visActor {
			hasFile = false
		}
		if !hasFile {
			outcomes = append(outcomes, map[string]any{"status": "not_found", "state_version": nil})
			continue
		}
		var stateID, statePos, statePlayCount int64
		var stateUpdatedRaw string
		var stateLastRaw sql.NullString
		var statePlayed, stateFav, stateDismissed int64
		err = tx.QueryRowContext(ctx, `SELECT id, updated_at, last_played_at, position_ms, play_count, played, is_favorite, continue_dismissed FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
			req.MemberID, u.ItemID, u.Season, u.Episode).Scan(&stateID, &stateUpdatedRaw, &stateLastRaw, &statePos, &statePlayCount, &statePlayed, &stateFav, &stateDismissed)
		stateExists := err == nil
		if err != nil && err != sql.ErrNoRows {
			return nil, err
		}
		var stateUpdated *time.Time
		var stateLast *time.Time
		if stateExists {
			t, err := settings.ParseDBTime(stateUpdatedRaw)
			if err != nil {
				return nil, err
			}
			stateUpdated = &t
			if stateLastRaw.Valid && strings.TrimSpace(stateLastRaw.String) != "" {
				t, err := settings.ParseDBTime(stateLastRaw.String)
				if err != nil {
					return nil, err
				}
				stateLast = &t
			}
		}
		version := versions[u]
		if version == nil {
			version = &syncVersion{}
			versions[u] = version
		}
		initial := version.get(stateUpdated)
		if !syncTimeEqual(initial, ch.ExpectedUpdatedAt) {
			outcomes = append(outcomes, map[string]any{"status": "conflict", "state_version": nil})
			continue
		}
		oldPlayed := stateExists && statePlayed != 0
		oldPos := int64(0)
		oldCount := int64(0)
		var oldLast *time.Time
		oldFav := stateExists && stateFav != 0
		oldDismissed := stateExists && stateDismissed != 0
		if stateExists {
			oldPos, oldCount, oldLast = statePos, statePlayCount, stateLast
		}
		newPlayed, newPos, newCount, newLast, newFav, newDismissed := oldPlayed, oldPos, oldCount, oldLast, oldFav, oldDismissed
		if ch.Played != nil {
			if *ch.Played {
				newPlayed = true
				newPos = 0
				if newCount < 1 {
					newCount = 1
				}
			} else {
				newPlayed = false
				newPos = 0
				newCount = 0
				newLast = nil
			}
		}
		if ch.PositionMs != nil {
			newPos = *ch.PositionMs
		}
		if ch.LastPlayedAt != nil {
			newLast = syncTimeMax(ch.LastPlayedAt, newLast)
		}
		if ch.IsFavorite != nil {
			newFav = *ch.IsFavorite
		}
		if ch.DismissContinue != nil {
			newDismissed = *ch.DismissContinue
		}
		restoring := false
		if ch.DismissContinue != nil && !*ch.DismissContinue {
			restoring, err = syncHasDismissedRows(ctx, tx, req.MemberID, u.ItemID)
			if err != nil {
				return nil, err
			}
		}
		changed := newPlayed != oldPlayed || newPos != oldPos || newCount != oldCount ||
			!syncTimeEqual(newLast, oldLast) || newFav != oldFav || newDismissed != oldDismissed
		if !changed && !restoring {
			if ch.DismissContinue != nil && *ch.DismissContinue {
				dismissed[u.ItemID] = true
			}
			version.setIfAbsent(initial)
			var versionArg any
			if stateExists {
				versionArg = settings.FormatAPITime(*stateUpdated)
			}
			outcomes = append(outcomes, map[string]any{"status": "unchanged", "state_version": versionArg})
			continue
		}
		stamp := normalizeUTCTime(time.Now().UTC())
		var playedAt *time.Time
		if ch.LastPlayedAt != nil {
			playedAt = ch.LastPlayedAt
		} else if (newPlayed && !oldPlayed) || (newPos > 0 && newPos != oldPos) {
			v := stamp
			playedAt = &v
		}
		spName := fmt.Sprintf("sync_state_%d", idx)
		if err := syncSavepoint(tx, spName); err != nil {
			return nil, err
		}
		conflict := false
		if stateExists {
			sets := []string{"played = ?", "position_ms = ?", "play_count = ?", "last_played_at = ?", "is_favorite = ?", "continue_dismissed = ?", "updated_at = ?"}
			args := []any{syncBoolInt(newPlayed), newPos, newCount, nullTimeDB(newLast), syncBoolInt(newFav), syncBoolInt(newDismissed), settings.FormatDBTime(stamp)}
			if newFav && !oldFav {
				sets = append(sets, "favorited_at = ?")
				args = append(args, settings.FormatDBTime(stamp))
			}
			if newDismissed != oldDismissed {
				sets = append(sets, "continue_dismissed_at = ?")
				if newDismissed {
					args = append(args, settings.FormatDBTime(stamp))
				} else {
					args = append(args, nil)
				}
			}
			args = append(args, stateID, settings.FormatDBTime(*stateUpdated))
			res, err := tx.ExecContext(ctx, "UPDATE playback_state SET "+strings.Join(sets, ", ")+" WHERE id = ? AND updated_at = ?", args...)
			if err != nil {
				if syncIsConstraintError(err) {
					conflict = true
				} else {
					return nil, err
				}
			} else if affected, _ := res.RowsAffected(); affected != 1 {
				conflict = true
			}
		} else {
			stampDB := settings.FormatDBTime(stamp)
			var favAt, dismissAt any
			if newFav {
				favAt = stampDB
			}
			if newDismissed {
				dismissAt = stampDB
			}
			_, err := tx.ExecContext(ctx, `INSERT INTO playback_state (created_at, updated_at, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, member_id, favorited_at, continue_dismissed, continue_dismissed_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				stampDB, stampDB, u.ItemID, u.Season, u.Episode, newPos, syncBoolInt(newPlayed), newCount, syncBoolInt(newFav),
				nullTimeDB(newLast), req.MemberID, favAt, syncBoolInt(newDismissed), dismissAt)
			if err != nil {
				if syncIsConstraintError(err) {
					conflict = true
				} else {
					return nil, err
				}
			}
		}
		if conflict {
			if err := syncRollbackSavepoint(tx, spName); err != nil {
				return nil, err
			}
			outcomes = append(outcomes, map[string]any{"status": "conflict", "state_version": nil})
			continue
		}
		if ch.DismissContinue != nil && *ch.DismissContinue {
			anchor, err := syncContinueAnchor(ctx, tx, req.MemberID, u.ItemID)
			if err != nil {
				return nil, err
			}
			if anchor != nil && (anchor.Season != u.Season || anchor.Episode != u.Episode) {
				if err := syncRollbackSavepoint(tx, spName); err != nil {
					return nil, err
				}
				outcomes = append(outcomes, map[string]any{"status": "conflict", "state_version": nil})
				continue
			}
		} else if ch.DismissContinue != nil && !*ch.DismissContinue {
			if err := syncRestoreContinue(ctx, tx, req.MemberID, u.ItemID, stamp); err != nil {
				return nil, err
			}
		}
		if err := syncReleaseSavepoint(tx, spName); err != nil {
			return nil, err
		}
		version.setIfAbsent(initial)
		outcomes = append(outcomes, map[string]any{"status": "applied", "state_version": settings.FormatAPITime(stamp)})
		if ch.DismissContinue != nil && *ch.DismissContinue {
			dismissed[u.ItemID] = true
		} else if playedAt != nil {
			seen, ok := restores[u.ItemID]
			if !ok || playedAt.After(seen.PlayedAt) {
				restores[u.ItemID] = syncRestore{PlayedAt: *playedAt, Stamp: stamp}
			}
		}
	}
	restoreIDs := make([]int64, 0, len(restores))
	for id := range restores {
		restoreIDs = append(restoreIDs, id)
	}
	sort.Slice(restoreIDs, func(i, j int) bool { return restoreIDs[i] < restoreIDs[j] })
	for _, mediaID := range restoreIDs {
		if dismissed[mediaID] {
			continue
		}
		restore := restores[mediaID]
		if err := syncNotePlayback(ctx, tx, req.MemberID, mediaID, restore.PlayedAt, restore.Stamp); err != nil {
			return nil, err
		}
	}
	_ = locale
	_ = math.Abs
	return outcomes, nil
}

func syncBoolInt(v bool) int64 {
	if v {
		return 1
	}
	return 0
}

func nullTimeDB(t *time.Time) any {
	if t == nil {
		return nil
	}
	return settings.FormatDBTime(*t)
}
