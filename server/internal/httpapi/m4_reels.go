package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

func (a *App) registerM4ReelsRoutes(r chi.Router) {
	r.Get("/api/v1/reels", a.handleReelFeed)
	r.Get("/api/v1/reels/facets", a.handleReelFacets)
	r.Get("/api/v1/reels/preview/{media_item_id}", a.handleReelPreview)
	r.Post("/api/v1/reels/events", a.handleReelEvents)
	r.Get("/api/v1/reels/clips/policy", a.handleReelClipPolicy)
	r.Get("/api/v1/reels/clips/stats", a.handleReelClipStats)
	r.Delete("/api/v1/reels/clips", a.handleReelClipDelete)
	r.Get("/api/v1/reels/clips/{file_id}/{start_ms}.mp4", a.handleReelClipStream)
}

type reelFeedResponse struct {
	Seed       int64          `json:"seed"`
	NextOffset int64          `json:"next_offset"`
	HasMore    bool           `json:"has_more"`
	Items      []reelItemView `json:"items"`
	Clips      any            `json:"clips"`
}

func randomReelSeed() int64 {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err == nil {
		return int64(binary.LittleEndian.Uint64(buf[:]) & 0x7fffffff)
	}
	return time.Now().UnixNano() & 0x7fffffff
}

func reelEmptyFeed(seed, offset int64) reelFeedResponse {
	return reelFeedResponse{Seed: seed, NextOffset: offset, Items: []reelItemView{}, Clips: nil}
}

func (a *App) handleReelFeed(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	q := r.URL.Query()
	var details []map[string]any
	var seed int64
	seedPresent := q.Has("seed")
	if seedPresent {
		zero := int64(0)
		seed = reelIntQuery(q, "seed", 0, &zero, nil, &details)
	}
	zero := int64(0)
	offset := reelIntQuery(q, "offset", 0, &zero, nil, &details)
	one := int64(1)
	twenty := int64(20)
	limit := reelIntQuery(q, "limit", 10, &one, &twenty, &details)
	kind, kindDetails := parseReelKindParam(r)
	details = append(details, kindDetails...)
	filters, filterDetails := parseReelFilterParams(r)
	details = append(details, filterDetails...)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if !seedPresent {
		seed = randomReelSeed()
	}
	modes := map[string]bool{}
	modesRaw := "seek"
	if q.Has("modes") {
		modesRaw = q.Get("modes")
	}
	for _, m := range strings.Split(modesRaw, ",") {
		m = strings.TrimSpace(m)
		if m != "" {
			modes[m] = true
		}
	}
	clipMode, err := a.reelClipActiveFor(ctx, p, modes)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !modes["seek"] && !clipMode {
		writeOK(w, reelEmptyFeed(seed, offset), "success")
		return
	}
	pool, err := a.reelPoolLibraries(ctx, p, kind)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(pool.Libraries) == 0 {
		writeOK(w, reelEmptyFeed(seed, offset), "success")
		return
	}
	effective := filters
	if pool.Video {
		effective = reelWatchOnly(filters)
	}
	memberID := p.OwnerID()
	contentLimit := library.ContentLimitForPrincipal(p)
	titlePool, err := a.reelTitlePool(ctx, pool.Libraries, contentLimit, effective, memberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	itemIDs := make([]int64, 0, len(titlePool))
	for _, it := range titlePool {
		itemIDs = append(itemIDs, it.ItemID)
	}
	ratings, err := a.reelRatingsOf(ctx, itemIDs)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ordered := weightedReelOrder(titlePool, ratings, seed)
	if clipMode {
		resp, err := a.reelClipFeedPage(ctx, p, pool, ordered, offset, limit, seed, memberID, locale)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		writeOK(w, resp, "success")
		return
	}

	windowStart := offset
	windowEnd := offset + limit*reelScanFactor
	if windowStart > int64(len(ordered)) {
		windowStart = int64(len(ordered))
	}
	if windowEnd > int64(len(ordered)) {
		windowEnd = int64(len(ordered))
	}
	window := ordered[windowStart:windowEnd]
	libraryIDs := sortedLibIDs(pool.Libraries)
	candidates, err := a.reelChooseCandidates(ctx, window, libraryIDs)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	ready := a.reelSegmentsWithinBudget(ctx, candidates, int(limit))
	var lastUsed *int64
	if len(ready) > 0 {
		id := ready[len(ready)-1].MediaItemID
		lastUsed = &id
	}
	consumed := int64(len(window))
	if lastUsed != nil && len(ready) >= int(limit) {
		for i, it := range window {
			if it.ItemID == *lastUsed {
				consumed = int64(i + 1)
				break
			}
		}
	}
	nextOffset := offset + consumed
	hasMore := nextOffset < int64(len(ordered))
	page := ready
	if len(page) > int(limit) {
		page = page[:limit]
	}
	if offset == 0 {
		page = reelQuickFirst(page)
		a.reelPrereadInBackground(page)
	}
	if hasMore {
		warmEnd := nextOffset + limit + 3
		if warmEnd > int64(len(ordered)) {
			warmEnd = int64(len(ordered))
		}
		a.reelWarmNextPageInBackground(ordered[nextOffset:warmEnd], libraryIDs)
	}
	a.reelFillPoolInBackground(pool.Video)
	items, err := a.reelAssemble(ctx, p, page, memberID, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, reelFeedResponse{
		Seed: seed, NextOffset: nextOffset, HasMore: hasMore, Items: items, Clips: nil,
	}, "success")
}

// --- facets ---------------------------------------------------------------------

var reelCountryMessageKeys = map[string]string{
	"CN": "media.regions.mainlandChina", "HK": "media.regions.hongKong", "TW": "media.regions.taiwan",
	"SG": "media.regions.singapore", "JP": "media.regions.japan", "KR": "media.regions.southKorea",
	"US": "media.regions.unitedStates", "GB": "media.regions.unitedKingdom", "FR": "media.regions.france",
	"DE": "media.regions.germany", "IT": "media.regions.italy", "ES": "media.regions.spain",
	"CA": "media.regions.canada", "AU": "media.regions.australia", "NZ": "media.regions.newZealand",
	"IE": "media.regions.ireland", "IN": "media.regions.india", "TH": "media.regions.thailand",
	"RU": "media.regions.russia",
}

func reelCountryLabel(locale, code string) string {
	if key, ok := reelCountryMessageKeys[code]; ok {
		if v := i18n.T(locale, key, nil); v != "" && v != key {
			return v
		}
	}
	return code
}

func reelGenreLabel(id int64, locale string) string {
	if showcaseMovieGenres[id] {
		return showcaseGenreLabel("movie", id, locale)
	}
	return showcaseGenreLabel("tv", id, locale)
}

func reelFacetLabel(locale, key string, params map[string]any) string {
	return i18n.T(locale, key, params)
}

func (a *App) reelFacetSpread(ctx context.Context, libs []int64, f *reelFilter, memberID int64, skip string, contentLimit *library.ContentLimit, column string, selected []string) ([][2]any, error) {
	if len(libs) == 0 {
		return nil, nil
	}
	where, args := reelScopeWhere(libs, f, memberID, skip, contentLimit, nil)
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT je.value, COUNT(DISTINCT lf.media_item_id)
FROM library_file lf
JOIN media_metadata mm ON mm.media_item_id = lf.media_item_id
JOIN json_each(mm.`+column+`) je
WHERE `+where+`
GROUP BY je.value`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	counts := map[string]int{}
	for rows.Next() {
		var value any
		var count int
		if err := rows.Scan(&value, &count); err != nil {
			return nil, err
		}
		s, ok := reelSQLiteValueString(value)
		if !ok {
			continue
		}
		counts[s] = count
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, v := range selected {
		if _, ok := counts[v]; !ok {
			counts[v] = 0
		}
	}
	keys := make([]string, 0, len(counts))
	for k := range counts {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if counts[keys[i]] != counts[keys[j]] {
			return counts[keys[i]] > counts[keys[j]]
		}
		return keys[i] < keys[j]
	})
	out := make([][2]any, 0, len(keys))
	for _, k := range keys {
		out = append(out, [2]any{k, counts[k]})
	}
	return out, nil
}

func (a *App) buildReelFacets(ctx context.Context, p *auth.Principal, filters *reelFilter, kind, locale string) (reelFacetsView, error) {
	view := emptyReelFacets()
	libraries, err := a.reelPlayableLibraries(ctx, p)
	if err != nil {
		return view, err
	}
	if len(libraries) == 0 {
		return view, nil
	}
	contentLimit := library.ContentLimitForPrincipal(p)
	memberID := p.OwnerID()
	pool, err := a.reelPoolLibraries(ctx, p, kind)
	if err != nil {
		return view, err
	}
	effective := filters
	if pool.Video {
		effective = reelWatchOnly(filters)
	}
	libs := sortedLibIDs(pool.Libraries)
	total, err := reelCountDistinct(ctx, a, libs, effective, memberID, "", contentLimit, nil)
	if err != nil {
		return view, err
	}
	view.Total = total

	kindValues := []string{"movie", "tv", "video"}
	kindCounts := make([]int, len(kindValues))
	for i, value := range kindValues {
		klibs := reelOnlyKind(libraries, value)
		kflt := effective
		if value == "video" {
			kflt = reelWatchOnly(filters)
		}
		n, err := reelCountDistinct(ctx, a, sortedLibIDs(klibs), kflt, memberID, "", contentLimit, nil)
		if err != nil {
			return view, err
		}
		kindCounts[i] = n
	}
	rich := !pool.Video
	view.Filterable = rich

	selected := filters
	if selected == nil {
		selected = &reelFilter{}
	}
	if rich {
		selGenres := make([]string, 0, len(selected.genres))
		for _, g := range selected.genres {
			selGenres = append(selGenres, strconv.FormatInt(g, 10))
		}
		genres, err := a.reelFacetSpread(ctx, libs, effective, memberID, "genres", contentLimit, "genre_ids", selGenres)
		if err != nil {
			return view, err
		}
		for _, pair := range genres {
			value := pair[0].(string)
			count := pair[1].(int)
			label := value
			if isAllDigits(value) {
				if id, err := strconv.ParseInt(value, 10, 64); err == nil {
					label = reelGenreLabel(id, locale)
				}
			}
			view.Genres = append(view.Genres, reelFacetValue{Value: value, Label: label, Count: count})
		}
		countries, err := a.reelFacetSpread(ctx, libs, effective, memberID, "countries", contentLimit, "origin_countries", selected.countries)
		if err != nil {
			return view, err
		}
		for _, pair := range countries {
			value := pair[0].(string)
			view.Countries = append(view.Countries, reelFacetValue{
				Value: value, Label: reelCountryLabel(locale, value), Count: pair[1].(int),
			})
		}
	}

	decades := []struct{ value, key string }{
		{"2020s", "library.reels.decade2020s"},
		{"2010s", "library.reels.decade2010s"},
		{"2000s", "library.reels.decade2000s"},
		{"1990s", "library.reels.decade1990s"},
		{"earlier", "library.facets.earlier"},
	}
	if rich {
		for _, d := range decades {
			n, err := reelCountDistinct(ctx, a, libs, effective, memberID, "decades", contentLimit, &reelFilter{decades: []string{d.value}})
			if err != nil {
				return view, err
			}
			view.Decades = append(view.Decades, reelFacetValue{
				Value: d.value, Label: reelFacetLabel(locale, d.key, nil), Count: n,
			})
		}
		for _, rating := range []int{9, 8, 7, 6} {
			v := float64(rating)
			n, err := reelCountDistinct(ctx, a, libs, effective, memberID, "rating_gte", contentLimit, &reelFilter{ratingGTE: &v})
			if err != nil {
				return view, err
			}
			view.Ratings = append(view.Ratings, reelFacetValue{
				Value: strconv.Itoa(rating),
				Label: reelFacetLabel(locale, "library.reels.ratingAtLeast", map[string]any{"rating": rating}),
				Count: n,
			})
		}
		runtimes := []struct{ value, key string }{
			{"lte60", "library.reels.runtimeLte60"},
			{"60to90", "library.reels.runtime60to90"},
			{"90to120", "library.reels.runtime90to120"},
			{"gt120", "library.reels.runtimeGt120"},
		}
		for _, rt := range runtimes {
			n, err := reelCountDistinct(ctx, a, libs, effective, memberID, "runtimes", contentLimit, &reelFilter{runtimes: []string{rt.value}})
			if err != nil {
				return view, err
			}
			view.Runtimes = append(view.Runtimes, reelFacetValue{
				Value: rt.value, Label: reelFacetLabel(locale, rt.key, nil), Count: n,
			})
		}
	}
	unwatched, err := reelCountDistinct(ctx, a, libs, effective, memberID, "watch", contentLimit, &reelFilter{watch: "unwatched"})
	if err != nil {
		return view, err
	}
	view.Watch = append(view.Watch, reelFacetValue{
		Value: "unwatched", Label: reelFacetLabel(locale, "library.facets.unwatched", nil), Count: unwatched,
	})

	shown := []reelFacetValue{
		{Value: "movie", Label: reelFacetLabel(locale, "media.kind.movie", nil), Count: kindCounts[0]},
		{Value: "tv", Label: reelFacetLabel(locale, "media.kind.tv", nil), Count: kindCounts[1]},
	}
	if kindCounts[2] > 0 || kind == "video" {
		shown = append(shown, reelFacetValue{
			Value: "video", Label: reelFacetLabel(locale, "library.reels.other", nil), Count: kindCounts[2],
		})
	}
	if pool.FilmAvailable {
		view.Kinds = shown
	}
	return view, nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, ch := range s {
		if ch < '0' || ch > '9' {
			return false
		}
	}
	return true
}

func (a *App) handleReelFacets(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	kind, details := parseReelKindParam(r)
	filters, filterDetails := parseReelFilterParams(r)
	details = append(details, filterDetails...)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	view, err := a.buildReelFacets(r.Context(), p, filters, kind, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

// --- events ---------------------------------------------------------------------

var reelEventKinds = map[string]bool{
	"impression": true, "first_frame": true, "leave": true, "complete": true,
	"continue": true, "open": true, "fullscreen": true, "detail": true, "fail": true,
}

type reelEventInput struct {
	ReelID      string
	Kind        string
	Mode        string
	MediaItemID *int64
	FileID      *int64
	PositionMS  *int64
	WatchedMS   *int64
	WaitMS      *int64
	Detail      map[string]any
}

func reelJSONInt(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil && f == float64(int64(f)) {
			return int64(f), true
		}
	case float64:
		if x == float64(int64(x)) {
			return int64(x), true
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func parseReelEventsBatch(body []byte) ([]reelEventInput, []map[string]any, bool) {
	var details []map[string]any
	trimmed := strings.TrimSpace(string(body))
	if trimmed == "" {
		return nil, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})}, false
	}
	var raw any
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	if err := dec.Decode(&raw); err != nil {
		return nil, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})}, false
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return nil, []map[string]any{detail("model_attributes_type", []string{"body"}, "Input should be a valid dictionary or object to extract fields from", raw)}, false
	}
	eventsRaw, present := obj["events"]
	if !present {
		return nil, []map[string]any{detail("missing", []string{"body", "events"}, "Field required", nil)}, false
	}
	eventsList, ok := eventsRaw.([]any)
	if !ok {
		return nil, []map[string]any{detail("list_type", []string{"body", "events"}, "Input should be a valid list", eventsRaw)}, false
	}
	if len(eventsList) > 200 {
		details = append(details, detail("too_long", []string{"body", "events"},
			"List should have at most 200 items after validation, not "+strconv.Itoa(len(eventsList)), eventsList))
	}
	out := make([]reelEventInput, 0, len(eventsList))
	for idx, item := range eventsList {
		loc := func(name string) []string { return []string{"body", "events", strconv.Itoa(idx), name} }
		evObj, ok := item.(map[string]any)
		if !ok {
			details = append(details, detail("model_attributes_type", []string{"body", "events", strconv.Itoa(idx)},
				"Input should be a valid dictionary or object to extract fields from", item))
			continue
		}
		var ev reelEventInput
		valid := true
		if v, ok := evObj["reel_id"]; !ok {
			details = append(details, detail("missing", loc("reel_id"), "Field required", nil))
			valid = false
		} else if s, ok := v.(string); !ok {
			details = append(details, detail("string_type", loc("reel_id"), "Input should be a valid string", v))
			valid = false
		} else if utf8.RuneCountInString(s) > 64 {
			details = append(details, detail("string_too_long", loc("reel_id"),
				"String should have at most 64 characters", s))
			valid = false
		} else {
			ev.ReelID = s
		}
		if v, ok := evObj["kind"]; !ok {
			details = append(details, detail("missing", loc("kind"), "Field required", nil))
			valid = false
		} else if s, ok := v.(string); !ok {
			details = append(details, detail("string_type", loc("kind"), "Input should be a valid string", v))
			valid = false
		} else if !reelEventKinds[s] {
			details = append(details, detail("literal_error", loc("kind"),
				"Input should be 'impression', 'first_frame', 'leave', 'complete', 'continue', 'open', 'fullscreen', 'detail' or 'fail'", s))
			valid = false
		} else {
			ev.Kind = s
		}
		ev.Mode = "seek"
		if v, ok := evObj["mode"]; ok {
			if s, ok := v.(string); !ok {
				details = append(details, detail("string_type", loc("mode"), "Input should be a valid string", v))
				valid = false
			} else if utf8.RuneCountInString(s) > 16 {
				details = append(details, detail("string_too_long", loc("mode"),
					"String should have at most 16 characters", s))
				valid = false
			} else {
				ev.Mode = s
			}
		}
		optInt := func(name string, nonNegative bool) *int64 {
			v, present := evObj[name]
			if !present || v == nil {
				return nil
			}
			n, ok := reelJSONInt(v)
			if !ok {
				details = append(details, detail("int_parsing", loc(name),
					"Input should be a valid integer, unable to parse string as an integer", v))
				valid = false
				return nil
			}
			if nonNegative && n < 0 {
				details = append(details, detail("greater_than_equal", loc(name),
					"Input should be greater than or equal to 0", v))
				valid = false
				return nil
			}
			return &n
		}
		ev.MediaItemID = optInt("media_item_id", false)
		ev.FileID = optInt("file_id", false)
		ev.PositionMS = optInt("position_ms", true)
		ev.WatchedMS = optInt("watched_ms", true)
		ev.WaitMS = optInt("wait_ms", true)
		if v, present := evObj["detail"]; present && v != nil {
			m, ok := v.(map[string]any)
			if !ok {
				details = append(details, detail("dict_type", loc("detail"), "Input should be a valid dictionary", v))
				valid = false
			} else {
				ev.Detail = m
			}
		}
		if valid {
			out = append(out, ev)
		}
	}
	if len(details) > 0 {
		return nil, details, false
	}
	return out, nil, true
}

func (a *App) handleReelEvents(w http.ResponseWriter, r *http.Request) {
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
	events, details, ok := parseReelEventsBatch(body)
	if !ok {
		validationError(w, r, locale, details)
		return
	}
	rows := make([]reelEventInput, 0, len(events))
	for _, ev := range events {
		if reelEventKinds[ev.Kind] && ev.ReelID != "" {
			rows = append(rows, ev)
		}
	}
	if len(rows) > 0 {
		tx, err := a.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		now := formatDBNow()
		memberID := p.OwnerID()
		for _, ev := range rows {
			mode := ev.Mode
			if mode == "" {
				mode = "seek"
			}
			mode = reelTruncateRunes(mode, 16)
			reelID := reelTruncateRunes(ev.ReelID, 64)
			var detailArg any
			if len(ev.Detail) > 0 {
				raw, err := json.Marshal(ev.Detail)
				if err != nil {
					_ = tx.Rollback()
					writeAppError(w, r, locale, err)
					return
				}
				detailArg = string(raw)
			}
			if _, err := tx.ExecContext(ctx, `
INSERT INTO reel_event (created_at, updated_at, member_id, reel_id, kind, mode,
                        media_item_id, file_id, position_ms, watched_ms, wait_ms, detail)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				now, now, memberID, reelID, ev.Kind, mode,
				reelNullableInt64(ev.MediaItemID), reelNullableInt64(ev.FileID),
				reelNullableInt64(ev.PositionMS), reelNullableInt64(ev.WatchedMS),
				reelNullableInt64(ev.WaitMS), detailArg); err != nil {
				_ = tx.Rollback()
				writeAppError(w, r, locale, err)
				return
			}
		}
		if err := tx.Commit(); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	writeOK(w, map[string]any{"accepted": len(rows)}, "success")
}

func reelNullableInt64(v *int64) any {
	if v == nil {
		return nil
	}
	return *v
}
