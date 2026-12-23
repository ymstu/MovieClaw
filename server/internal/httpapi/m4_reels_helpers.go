package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

// Reels feed / facets helpers mirror movieclaw_api.services.reels.{feed,facets}.

const (
	reelPageBudgetS       = 3.0
	reelScanFactor        = 3
	reelMinEpisodeSeconds = 120
	reelEpisode           = 2
	reelRatingBoost       = 3.0
	reelRatingPriorVotes  = 50.0
	reelFirstItemBytes    = 12 << 20
	reelPrereadItems      = 2
	reelPrereadMaxBytes   = 32 << 20
	reelPrereadChunk      = 1 << 20
	reelFillBatch         = 20
	reelSubtitlePreRollMS = 10_000
	reelSubtitleTailMS    = 5_000
	reelMaxDirectors      = 2
)

// --- query filters ---------------------------------------------------------------

type reelFilter struct {
	genres      []int64
	countries   []string
	decades     []string
	watch       string
	ratingGTE   *float64
	runtimes    []string
	languages   []string
	resolutions []string
	hdr         *bool
	stock       []string
	seriesKeys  []string
	actor       string
}

func (f *reelFilter) empty() bool {
	if f == nil {
		return true
	}
	return len(f.genres) == 0 && len(f.countries) == 0 && len(f.decades) == 0 &&
		f.watch == "" && f.ratingGTE == nil && len(f.runtimes) == 0 &&
		len(f.languages) == 0 && len(f.resolutions) == 0 && f.hdr == nil &&
		len(f.stock) == 0 && len(f.seriesKeys) == 0 && f.actor == ""
}

func reelWatchOnly(f *reelFilter) *reelFilter {
	if f != nil && f.watch != "" {
		return &reelFilter{watch: f.watch}
	}
	return nil
}

func reelSplitList(raw string) []string {
	out := []string{}
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

var reelWatchValues = map[string]bool{
	"unwatched": true, "unfinished": true, "watching": true,
	"played": true, "favorite": true, "seen": true,
}

func reelParseBoolQuery(raw string) (bool, bool) {
	switch strings.ToLower(raw) {
	case "0", "off", "f", "false", "n", "no":
		return false, true
	case "1", "on", "t", "true", "y", "yes":
		return true, true
	}
	return false, false
}

func parseReelFilterParams(r *http.Request) (*reelFilter, []map[string]any) {
	q := r.URL.Query()
	f := &reelFilter{
		countries:   []string{},
		decades:     []string{},
		runtimes:    []string{},
		languages:   []string{},
		resolutions: []string{},
		stock:       []string{},
		seriesKeys:  []string{},
	}
	for _, part := range reelSplitList(q.Get("g")) {
		check := strings.TrimLeft(part, "-")
		if check == "" {
			continue
		}
		digits := true
		for _, ch := range check {
			if ch < '0' || ch > '9' {
				digits = false
				break
			}
		}
		if !digits {
			continue
		}
		if n, err := strconv.ParseInt(part, 10, 64); err == nil {
			f.genres = append(f.genres, n)
		}
	}
	for _, part := range reelSplitList(q.Get("c")) {
		f.countries = append(f.countries, strings.ToUpper(part))
	}
	f.decades = append(f.decades, reelSplitList(q.Get("d"))...)
	f.runtimes = append(f.runtimes, reelSplitList(q.Get("rt"))...)
	for _, part := range reelSplitList(q.Get("lang")) {
		f.languages = append(f.languages, strings.ToLower(part))
	}
	f.resolutions = append(f.resolutions, reelSplitList(q.Get("res"))...)
	f.stock = append(f.stock, reelSplitList(q.Get("stock"))...)
	f.seriesKeys = append(f.seriesKeys, reelSplitList(q.Get("series_keys"))...)
	f.actor = strings.TrimSpace(q.Get("actor"))

	var details []map[string]any
	if q.Has("w") {
		raw := q.Get("w")
		if !reelWatchValues[raw] {
			details = append(details, detail("literal_error", []string{"query", "w"},
				"Input should be 'unwatched', 'unfinished', 'watching', 'played', 'favorite' or 'seen'", raw))
		} else {
			f.watch = raw
		}
	}
	if q.Has("rating_gte") {
		raw := q.Get("rating_gte")
		v, err := strconv.ParseFloat(raw, 64)
		if err != nil {
			details = append(details, detail("float_parsing", []string{"query", "rating_gte"},
				"Input should be a valid number, unable to parse string as a number", raw))
		} else if v < 0 {
			details = append(details, detail("greater_than_equal", []string{"query", "rating_gte"},
				"Input should be greater than or equal to 0", raw))
		} else if v > 10 {
			details = append(details, detail("less_than_equal", []string{"query", "rating_gte"},
				"Input should be less than or equal to 10", raw))
		} else {
			f.ratingGTE = &v
		}
	}
	if q.Has("hdr") {
		raw := q.Get("hdr")
		b, ok := reelParseBoolQuery(raw)
		if !ok {
			details = append(details, detail("bool_parsing", []string{"query", "hdr"},
				"Input should be a valid boolean, unable to interpret input", raw))
		} else {
			f.hdr = &b
		}
	}
	return f, details
}

func parseReelKindParam(r *http.Request) (string, []map[string]any) {
	q := r.URL.Query()
	if !q.Has("kind") {
		return "", nil
	}
	raw := q.Get("kind")
	if raw != "movie" && raw != "tv" && raw != "video" {
		return "", []map[string]any{detail("literal_error", []string{"query", "kind"},
			"Input should be 'movie', 'tv' or 'video'", raw)}
	}
	return raw, nil
}

// --- filter SQL (library.items._narrow / _filter_subquery) ----------------------

type reelDecadeRange struct {
	lo *int
	hi int
}

func reelIntPtr(v int) *int { return &v }

var reelDecadeRanges = map[string]reelDecadeRange{
	"2020s":   {reelIntPtr(2020), 2029},
	"2010s":   {reelIntPtr(2010), 2019},
	"2000s":   {reelIntPtr(2000), 2009},
	"1990s":   {reelIntPtr(1990), 1999},
	"earlier": {nil, 1989},
}

type reelRuntimeRange struct {
	lo *int
	hi *int
}

var reelRuntimeRanges = map[string]reelRuntimeRange{
	"lte60":   {nil, reelIntPtr(60)},
	"60to90":  {reelIntPtr(60), reelIntPtr(90)},
	"90to120": {reelIntPtr(90), reelIntPtr(120)},
	"gt120":   {reelIntPtr(120), nil},
}

// reelNarrowSQL returns a subquery selecting matching media_item ids, or ""
// when nothing narrows. Caller embeds it as lf.media_item_id IN (...).
func reelNarrowSQL(f *reelFilter, memberID int64, skip string, contentLimit *library.ContentLimit) (string, []any) {
	limited := contentLimit != nil && !contentLimit.Unrestricted()
	if (f == nil || f.empty()) && !limited {
		return "", nil
	}
	if f == nil {
		f = &reelFilter{}
	}
	var conds []string
	var args []any
	add := func(cond string, a ...any) {
		conds = append(conds, cond)
		args = append(args, a...)
	}
	if len(f.genres) > 0 && skip != "genres" {
		add("EXISTS (SELECT 1 FROM json_each(mm.genre_ids) je WHERE je.value IN ("+playlistPlaceholders(len(f.genres))+"))",
			int64Args(f.genres)...)
	}
	if len(f.countries) > 0 && skip != "countries" {
		add("EXISTS (SELECT 1 FROM json_each(mm.origin_countries) je WHERE je.value IN ("+playlistPlaceholders(len(f.countries))+"))",
			stringArgs(f.countries)...)
	}
	if len(f.decades) > 0 && skip != "decades" {
		yearExpr := "COALESCE(CAST(strftime('%Y', mm.release_date) AS INTEGER), mi.year)"
		var spans []string
		var sargs []any
		for _, key := range f.decades {
			rng, ok := reelDecadeRanges[key]
			if !ok {
				continue
			}
			if rng.lo == nil {
				spans = append(spans, yearExpr+" <= ?")
				sargs = append(sargs, rng.hi)
			} else {
				spans = append(spans, "("+yearExpr+" >= ? AND "+yearExpr+" <= ?)")
				sargs = append(sargs, *rng.lo, rng.hi)
			}
		}
		if len(spans) > 0 {
			add("("+strings.Join(spans, " OR ")+")", sargs...)
		}
	}
	if f.watch != "" && skip != "watch" {
		mid := memberID
		watching := "EXISTS (SELECT 1 FROM playback_state ps WHERE ps.media_item_id = mi.id AND ps.member_id = ? AND ps.position_ms > 0)"
		played := "EXISTS (SELECT 1 FROM playback_state ps WHERE ps.media_item_id = mi.id AND ps.member_id = ? AND ps.played = 1)"
		switch f.watch {
		case "unfinished":
			add("mi.id IN (SELECT lf2.media_item_id FROM library_file lf2 WHERE lf2.media_item_id IS NOT NULL AND lf2.state != 'trashed' AND NOT EXISTS (SELECT 1 FROM playback_state ps WHERE ps.media_item_id = lf2.media_item_id AND ps.member_id = ? AND ps.season_number = lf2.season_number AND ps.episode_number = lf2.episode_number AND ps.played = 1))", mid)
		case "watching":
			add(watching, mid)
		case "played":
			add("(NOT ("+watching+") AND "+played+")", mid, mid)
		case "unwatched":
			add("(NOT ("+watching+") AND NOT ("+played+"))", mid, mid)
		case "seen":
			add("(("+watching+") OR ("+played+"))", mid, mid)
		case "favorite":
			add("EXISTS (SELECT 1 FROM playback_state ps WHERE ps.media_item_id = mi.id AND ps.member_id = ? AND ps.is_favorite = 1 AND ((mi.kind = 'tv' AND ps.season_number = -1 AND ps.episode_number = -1) OR (mi.kind != 'tv' AND ps.season_number = 0 AND ps.episode_number = 0)))", mid)
		}
	}
	if f.ratingGTE != nil && skip != "rating_gte" {
		add("mm.vote_average >= ?", *f.ratingGTE)
	}
	if len(f.runtimes) > 0 && skip != "runtimes" {
		var spans []string
		var sargs []any
		for _, key := range f.runtimes {
			rng, ok := reelRuntimeRanges[key]
			if !ok {
				continue
			}
			parts := []string{"mm.runtime_minutes IS NOT NULL"}
			if rng.lo != nil {
				parts = append(parts, "mm.runtime_minutes > ?")
				sargs = append(sargs, *rng.lo)
			}
			if rng.hi != nil {
				parts = append(parts, "mm.runtime_minutes <= ?")
				sargs = append(sargs, *rng.hi)
			}
			spans = append(spans, "("+strings.Join(parts, " AND ")+")")
		}
		if len(spans) > 0 {
			add("("+strings.Join(spans, " OR ")+")", sargs...)
		}
	}
	if len(f.languages) > 0 && skip != "languages" {
		add("mm.original_language IN ("+playlistPlaceholders(len(f.languages))+")", stringArgs(f.languages)...)
	}
	if len(f.resolutions) > 0 && skip != "resolutions" {
		add("mi.id IN (SELECT media_item_id FROM library_file WHERE media_item_id IS NOT NULL AND resolution IN ("+playlistPlaceholders(len(f.resolutions))+"))",
			stringArgs(f.resolutions)...)
	}
	if f.hdr != nil && skip != "hdr" {
		clause := "mi.id IN (SELECT media_item_id FROM library_file WHERE media_item_id IS NOT NULL AND hdr IS NOT NULL)"
		if *f.hdr {
			add(clause)
		} else {
			add("NOT (" + clause + ")")
		}
	}
	if len(f.seriesKeys) > 0 && skip != "series_keys" {
		add("mm.series_key IN ("+playlistPlaceholders(len(f.seriesKeys))+")", stringArgs(f.seriesKeys)...)
	}
	if f.actor != "" && skip != "actor" {
		add("EXISTS (SELECT 1 FROM json_each(mm.cast) je WHERE lower(trim(json_extract(je.value, '$.name'))) = lower(?))", strings.TrimSpace(f.actor))
	}
	if len(f.stock) > 0 && skip != "stock" {
		var spans []string
		for _, key := range f.stock {
			switch key {
			case "missing":
				spans = append(spans, "mi.id IN (SELECT media_item_id FROM library_file WHERE media_item_id IS NOT NULL AND missing_since IS NOT NULL)")
			case "unscraped":
				spans = append(spans, "mm.scraped_at IS NULL")
			}
		}
		if len(spans) > 0 {
			add("(" + strings.Join(spans, " OR ") + ")")
		}
	}
	if contentLimit != nil && !contentLimit.Unrestricted() {
		maxAge := 0
		if contentLimit.MaxAge != nil {
			maxAge = *contentLimit.MaxAge
		}
		allowed := library.RatingsAtOrBelow(maxAge)
		vals := make([]string, 0, len(allowed))
		for v := range allowed {
			vals = append(vals, v)
		}
		sort.Strings(vals)
		clause := "mm.content_rating IN (" + playlistPlaceholders(len(vals)) + ")"
		cargs := stringArgs(vals)
		if contentLimit.AllowUnrated {
			clause = "(" + clause + " OR mm.content_rating IS NULL)"
		}
		add(clause, cargs...)
	}
	if len(conds) == 0 {
		return "", nil
	}
	return "SELECT mi.id FROM media_item mi LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id WHERE " + strings.Join(conds, " AND "), args
}

func sortedLibIDs(libs map[int64]string) []int64 {
	ids := make([]int64, 0, len(libs))
	for id := range libs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func reelScopeWhere(libs []int64, f *reelFilter, memberID int64, skip string, contentLimit *library.ContentLimit, extra *reelFilter) (string, []any) {
	if len(libs) == 0 {
		return "", nil
	}
	where := "lf.library_id IN (" + playlistPlaceholders(len(libs)) + ") AND lf.state = 'in_place' AND lf.media_item_id IS NOT NULL"
	args := int64Args(libs)
	if cond, a := reelNarrowSQL(f, memberID, skip, contentLimit); cond != "" {
		where += " AND lf.media_item_id IN (" + cond + ")"
		args = append(args, a...)
	}
	if extra != nil {
		if cond, a := reelNarrowSQL(extra, memberID, "", nil); cond != "" {
			where += " AND lf.media_item_id IN (" + cond + ")"
			args = append(args, a...)
		}
	}
	return where, args
}

func reelCountDistinct(ctx context.Context, a *App, libs []int64, f *reelFilter, memberID int64, skip string, contentLimit *library.ContentLimit, extra *reelFilter) (int, error) {
	if len(libs) == 0 {
		return 0, nil
	}
	where, args := reelScopeWhere(libs, f, memberID, skip, contentLimit, extra)
	var n int
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(DISTINCT lf.media_item_id) FROM library_file lf WHERE "+where, args...).Scan(&n)
	return n, err
}

// --- playable libraries and pools ------------------------------------------------

func reelCapabilitiesPlayable(kind, source string) bool {
	switch kind + "/" + source {
	case "movie/tmdb", "tv/tmdb", "video/local":
		return true
	case "photo/local":
		return false
	}
	return kind != "photo"
}

func (a *App) reelPlayableLibraries(ctx context.Context, p *auth.Principal) (map[int64]string, error) {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil || len(visible) == 0 {
		return map[int64]string{}, err
	}
	ids := make([]int64, 0, len(visible))
	for id := range visible {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, kind, COALESCE(source, 'tmdb') FROM library WHERE id IN (`+playlistPlaceholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var kind, source string
		if err := rows.Scan(&id, &kind, &source); err != nil {
			return nil, err
		}
		if reelCapabilitiesPlayable(kind, source) {
			out[id] = kind
		}
	}
	return out, rows.Err()
}

func reelOnlyKind(libraries map[int64]string, kind string) map[int64]string {
	out := map[int64]string{}
	for id, k := range libraries {
		if k == kind {
			out[id] = k
		}
	}
	return out
}

type reelPool struct {
	Libraries     map[int64]string
	Video         bool
	FilmAvailable bool
}

func (a *App) reelPoolLibraries(ctx context.Context, p *auth.Principal, kind string) (*reelPool, error) {
	libraries, err := a.reelPlayableLibraries(ctx, p)
	if err != nil {
		return nil, err
	}
	other := reelOnlyKind(libraries, "video")
	film := map[int64]string{}
	for id, k := range libraries {
		if k != "video" {
			film[id] = k
		}
	}
	filmAvailable := false
	if len(film) > 0 {
		ids := sortedLibIDs(film)
		var one int
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT 1 FROM library_file WHERE library_id IN (`+playlistPlaceholders(len(ids))+`) AND state = 'in_place' AND media_item_id IS NOT NULL LIMIT 1`, int64Args(ids)...).Scan(&one)
		if err == nil {
			filmAvailable = true
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
	}
	if kind == "video" {
		return &reelPool{Libraries: other, Video: true, FilmAvailable: filmAvailable}, nil
	}
	if kind != "" {
		return &reelPool{Libraries: reelOnlyKind(film, kind), Video: false, FilmAvailable: filmAvailable}, nil
	}
	if filmAvailable || len(other) == 0 {
		return &reelPool{Libraries: film, Video: false, FilmAvailable: filmAvailable}, nil
	}
	return &reelPool{Libraries: other, Video: true, FilmAvailable: false}, nil
}

func reelUnitKind(libraryKind string) string {
	switch libraryKind {
	case "tv":
		return "episode"
	case "video":
		return "video"
	}
	return "movie"
}

type reelPoolItem struct {
	ItemID int64
	Kind   string
}

func (a *App) reelTitlePool(ctx context.Context, libraries map[int64]string, contentLimit *library.ContentLimit, filters *reelFilter, memberID int64) ([]reelPoolItem, error) {
	ids := sortedLibIDs(libraries)
	if len(ids) == 0 {
		return nil, nil
	}
	where, args := reelScopeWhere(ids, filters, memberID, "", contentLimit, nil)
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT lf.media_item_id, lf.library_id
FROM library_file lf
WHERE `+where+`
GROUP BY lf.media_item_id, lf.library_id
ORDER BY lf.media_item_id, MIN(lf.id)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	kinds := map[int64]string{}
	for rows.Next() {
		var itemID, libraryID int64
		if err := rows.Scan(&itemID, &libraryID); err != nil {
			return nil, err
		}
		if _, seen := kinds[itemID]; !seen {
			lk, ok := libraries[libraryID]
			if !ok {
				lk = "movie"
			}
			kinds[itemID] = reelUnitKind(lk)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	itemIDs := make([]int64, 0, len(kinds))
	for id := range kinds {
		itemIDs = append(itemIDs, id)
	}
	sort.Slice(itemIDs, func(i, j int) bool { return itemIDs[i] < itemIDs[j] })
	out := make([]reelPoolItem, 0, len(itemIDs))
	for _, id := range itemIDs {
		out = append(out, reelPoolItem{ItemID: id, Kind: kinds[id]})
	}
	return out, nil
}

type reelRating struct {
	Average *float64
	Votes   *int64
}

func (a *App) reelRatingsOf(ctx context.Context, itemIDs []int64) (map[int64]reelRating, error) {
	out := map[int64]reelRating{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, vote_average, vote_count FROM media_metadata WHERE media_item_id IN (`+playlistPlaceholders(len(itemIDs))+`)`, int64Args(itemIDs)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var itemID int64
		var avg sql.NullFloat64
		var votes sql.NullInt64
		if err := rows.Scan(&itemID, &avg, &votes); err != nil {
			return nil, err
		}
		r := reelRating{}
		if avg.Valid {
			v := avg.Float64
			r.Average = &v
		}
		if votes.Valid {
			v := votes.Int64
			r.Votes = &v
		}
		out[itemID] = r
	}
	return out, rows.Err()
}

// --- Python-compatible MT19937 + weighted shuffle --------------------------------

type pyMT19937 struct {
	mt    [624]uint32
	index int
}

func (m *pyMT19937) initGenrand(s uint32) {
	m.mt[0] = s
	for i := 1; i < 624; i++ {
		m.mt[i] = 1812433253*(m.mt[i-1]^(m.mt[i-1]>>30)) + uint32(i)
	}
	m.index = 624
}

func (m *pyMT19937) initByArray(key []uint32) {
	m.initGenrand(19650218)
	i, j := 1, 0
	k := 624
	if len(key) > k {
		k = len(key)
	}
	for ; k > 0; k-- {
		m.mt[i] = (m.mt[i] ^ ((m.mt[i-1] ^ (m.mt[i-1] >> 30)) * 1664525)) + key[j] + uint32(j)
		i++
		j++
		if i >= 624 {
			m.mt[0] = m.mt[623]
			i = 1
		}
		if j >= len(key) {
			j = 0
		}
	}
	for k = 623; k > 0; k-- {
		m.mt[i] = (m.mt[i] ^ ((m.mt[i-1] ^ (m.mt[i-1] >> 30)) * 1566083941)) - uint32(i)
		i++
		if i >= 624 {
			m.mt[0] = m.mt[623]
			i = 1
		}
	}
	m.mt[0] = 0x80000000
}

func newPyRandom(seed int64) *pyMT19937 {
	m := &pyMT19937{}
	n := seed
	if n < 0 {
		n = -n
	}
	var key []uint32
	if n == 0 {
		key = []uint32{0}
	} else {
		for n > 0 {
			key = append(key, uint32(n))
			n >>= 32
		}
	}
	m.initByArray(key)
	return m
}

func (m *pyMT19937) uint32() uint32 {
	if m.index >= 624 {
		const (
			n         = 624
			mm        = 397
			matrixA   = 0x9908b0df
			upperMask = 0x80000000
			lowerMask = 0x7fffffff
		)
		for kk := 0; kk < n-mm; kk++ {
			y := (m.mt[kk] & upperMask) | (m.mt[kk+1] & lowerMask)
			m.mt[kk] = m.mt[kk+mm] ^ (y >> 1)
			if y&1 != 0 {
				m.mt[kk] ^= matrixA
			}
		}
		for kk := n - mm; kk < n-1; kk++ {
			y := (m.mt[kk] & upperMask) | (m.mt[kk+1] & lowerMask)
			m.mt[kk] = m.mt[kk+(mm-n)] ^ (y >> 1)
			if y&1 != 0 {
				m.mt[kk] ^= matrixA
			}
		}
		y := (m.mt[n-1] & upperMask) | (m.mt[0] & lowerMask)
		m.mt[n-1] = m.mt[mm-1] ^ (y >> 1)
		if y&1 != 0 {
			m.mt[n-1] ^= matrixA
		}
		m.index = 0
	}
	y := m.mt[m.index]
	m.index++
	y ^= y >> 11
	y ^= (y << 7) & 0x9d2c5680
	y ^= (y << 15) & 0xefc60000
	y ^= y >> 18
	return y
}

func (m *pyMT19937) random() float64 {
	a := m.uint32()
	b := m.uint32()
	return (float64(a>>5)*67108864.0 + float64(b>>6)) * (1.0 / 9007199254740992.0)
}

func weightedReelOrder(pool []reelPoolItem, ratings map[int64]reelRating, seed int64) []reelPoolItem {
	var sum float64
	var count int
	for _, r := range ratings {
		if r.Average != nil && *r.Average != 0 {
			sum += *r.Average
			count++
		}
	}
	mean := 0.0
	if count > 0 {
		mean = sum / float64(count)
	}
	rng := newPyRandom(seed)
	type keyed struct {
		key    float64
		itemID int64
		kind   string
	}
	list := make([]keyed, 0, len(pool))
	for _, item := range pool {
		score := mean
		r := ratings[item.ItemID]
		if r.Average != nil && *r.Average != 0 {
			n := reelRatingPriorVotes
			if r.Votes != nil {
				n = float64(*r.Votes)
			}
			score = (n*(*r.Average) + reelRatingPriorVotes*mean) / (n + reelRatingPriorVotes)
		}
		key := -math.Log(1.0-rng.random()) / math.Pow(reelRatingBoost, score-mean)
		list = append(list, keyed{key: key, itemID: item.ItemID, kind: item.Kind})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].key != list[j].key {
			return list[i].key < list[j].key
		}
		if list[i].itemID != list[j].itemID {
			return list[i].itemID < list[j].itemID
		}
		return list[i].kind < list[j].kind
	})
	out := make([]reelPoolItem, 0, len(list))
	for _, k := range list {
		out = append(out, reelPoolItem{ItemID: k.itemID, Kind: k.kind})
	}
	return out
}

// --- files and candidate selection -----------------------------------------------

type reelLibraryFile struct {
	ID              int64
	LibraryID       int64
	MediaItemID     int64
	SeasonNumber    int
	EpisodeNumber   int
	FilePath        string
	SizeBytes       int64
	Container       *string
	Resolution      *string
	HDR             *string
	DurationSeconds *int
	FrameRate       *float64
	MtimeNS         *int64
	AudioStreams    []map[string]any
	SubtitleStreams []map[string]any
	Chapters        []map[string]any
	DiscPlaylist    map[string]any
}

var reelHeightRe = regexp.MustCompile(`(\d{3,4})`)

func reelHeight(resolution *string) int {
	m := reelHeightRe.FindStringSubmatch(derefStr(resolution))
	if len(m) < 2 {
		return 0
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return 0
	}
	return n
}

func reelChooseFile(files []reelLibraryFile, kind string) *reelLibraryFile {
	selected := files
	if kind == "episode" {
		episodes := make([]reelLibraryFile, 0, len(files))
		for _, f := range files {
			if f.DurationSeconds == nil || *f.DurationSeconds == 0 || *f.DurationSeconds >= reelMinEpisodeSeconds {
				episodes = append(episodes, f)
			}
		}
		regular := make([]reelLibraryFile, 0, len(episodes))
		for _, f := range episodes {
			if f.SeasonNumber >= 1 {
				regular = append(regular, f)
			}
		}
		if len(regular) == 0 {
			regular = episodes
		}
		if len(regular) == 0 {
			return nil
		}
		season := regular[0].SeasonNumber
		for _, f := range regular[1:] {
			if f.SeasonNumber < season {
				season = f.SeasonNumber
			}
		}
		inSeason := make([]reelLibraryFile, 0, len(regular))
		for _, f := range regular {
			if f.SeasonNumber == season {
				inSeason = append(inSeason, f)
			}
		}
		target := inSeason[0].EpisodeNumber
		keyLess := func(e, cur int) bool {
			de, dc := e-reelEpisode, cur-reelEpisode
			if de < 0 {
				de = -de
			}
			if dc < 0 {
				dc = -dc
			}
			if de != dc {
				return de < dc
			}
			return -e < -cur
		}
		for _, f := range inSeason[1:] {
			if keyLess(f.EpisodeNumber, target) {
				target = f.EpisodeNumber
			}
		}
		selected = make([]reelLibraryFile, 0, len(inSeason))
		for _, f := range inSeason {
			if f.EpisodeNumber == target {
				selected = append(selected, f)
			}
		}
	}
	if len(selected) == 0 {
		return nil
	}
	best := 0
	for i := 1; i < len(selected); i++ {
		ah := reelHeight(selected[i].Resolution) < 1080
		bh := reelHeight(selected[best].Resolution) < 1080
		better := false
		if ah != bh {
			better = !ah
		} else if selected[i].SizeBytes < selected[best].SizeBytes {
			better = true
		}
		if better {
			best = i
		}
	}
	out := selected[best]
	return &out
}

func parseReelMapArray(raw sql.NullString) []map[string]any {
	if !raw.Valid {
		return nil
	}
	text := strings.TrimSpace(raw.String)
	if text == "" || text == "null" {
		return nil
	}
	var arr []map[string]any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil {
		return nil
	}
	return arr
}

func parseReelMap(raw sql.NullString) map[string]any {
	if !raw.Valid {
		return nil
	}
	text := strings.TrimSpace(raw.String)
	if text == "" || text == "null" {
		return nil
	}
	var obj map[string]any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&obj); err != nil {
		return nil
	}
	return obj
}

func (a *App) reelFilesOf(ctx context.Context, itemIDs []int64, libraryIDs []int64) (map[int64][]reelLibraryFile, error) {
	out := map[int64][]reelLibraryFile{}
	if len(itemIDs) == 0 || len(libraryIDs) == 0 {
		return out, nil
	}
	args := append(int64Args(itemIDs), int64Args(libraryIDs)...)
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT id, library_id, COALESCE(media_item_id, 0), season_number, episode_number,
       file_path, size_bytes, container, resolution, hdr, duration_seconds, frame_rate, file_mtime_ns,
       audio_streams, subtitle_streams, chapters, disc_playlist
FROM library_file
WHERE media_item_id IN (`+playlistPlaceholders(len(itemIDs))+`)
  AND library_id IN (`+playlistPlaceholders(len(libraryIDs))+`)
  AND state = 'in_place' AND media_item_id IS NOT NULL
ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var f reelLibraryFile
		var container, resolution, hdr, audio, subtitles, chapters, disc sql.NullString
		var duration, mtime sql.NullInt64
		var frameRate sql.NullFloat64
		if err := rows.Scan(&f.ID, &f.LibraryID, &f.MediaItemID, &f.SeasonNumber, &f.EpisodeNumber,
			&f.FilePath, &f.SizeBytes, &container, &resolution, &hdr, &duration, &frameRate, &mtime,
			&audio, &subtitles, &chapters, &disc); err != nil {
			return nil, err
		}
		f.Container = nullStr(container)
		f.Resolution = nullStr(resolution)
		f.HDR = nullStr(hdr)
		f.DurationSeconds = nullInt(duration)
		if frameRate.Valid {
			v := frameRate.Float64
			f.FrameRate = &v
		}
		f.MtimeNS = nullInt64Ptr(mtime)
		f.AudioStreams = parseReelMapArray(audio)
		f.SubtitleStreams = parseReelMapArray(subtitles)
		f.Chapters = parseReelMapArray(chapters)
		f.DiscPlaylist = parseReelMap(disc)
		out[f.MediaItemID] = append(out[f.MediaItemID], f)
	}
	return out, rows.Err()
}

func reelFileRefFromFile(f *reelLibraryFile, kind string) *reelFileRef {
	ref := &reelFileRef{
		ID:              f.ID,
		MediaItemID:     f.MediaItemID,
		Path:            f.FilePath,
		Kind:            kind,
		SubtitleStreams: f.SubtitleStreams,
		Container:       f.Container,
		DiscPlaylist:    f.DiscPlaylist,
		Chapters:        f.Chapters,
	}
	size := f.SizeBytes
	ref.SizeBytes = &size
	ref.MtimeNS = f.MtimeNS
	if f.DurationSeconds != nil && *f.DurationSeconds != 0 {
		v := float64(*f.DurationSeconds)
		ref.DurationS = &v
	}
	ref.HDR = f.HDR
	return ref
}

type reelCandidate struct {
	MediaItemID int64
	Kind        string
	File        *reelLibraryFile
	Segment     *reelSegment
}

func (a *App) reelChooseCandidates(ctx context.Context, pool []reelPoolItem, libraryIDs []int64) ([]reelCandidate, error) {
	itemIDs := make([]int64, 0, len(pool))
	for _, item := range pool {
		itemIDs = append(itemIDs, item.ItemID)
	}
	files, err := a.reelFilesOf(ctx, itemIDs, libraryIDs)
	if err != nil {
		return nil, err
	}
	out := make([]reelCandidate, 0, len(pool))
	for _, item := range pool {
		chosen := reelChooseFile(files[item.ItemID], item.Kind)
		if chosen != nil {
			out = append(out, reelCandidate{MediaItemID: item.ItemID, Kind: item.Kind, File: chosen})
		}
	}
	return out, nil
}

// --- tracks ----------------------------------------------------------------------

var reelHeavyAudio = map[string]bool{"truehd": true, "mlp": true}

var reelZhLangs = map[string]bool{
	"chi": true, "zho": true, "zh": true, "chs": true, "cht": true, "cmn": true,
	"yue": true, "zh-cn": true, "zh-hans": true, "zh-tw": true, "zh-hant": true,
	"zh-hk": true, "zh-sg": true,
}

var reelZhTitleMarks = []string{"中", "简", "繁", "國", "国", "chs", "cht", "chinese", "mandarin", "cantonese"}
var reelSimplifiedMarks = []string{"简", "chs", "hans", "zh-cn"}
var reelCommentaryMarks = []string{"评论", "評論", "commentary", "解说", "導演", "导演"}

func reelStreamText(stream map[string]any, key string) string {
	v, ok := stream[key]
	if !ok || !pyTruthy(v) {
		return ""
	}
	var s string
	switch x := v.(type) {
	case string:
		s = x
	case json.Number:
		s = x.String()
	default:
		s = fmt.Sprint(x)
	}
	return strings.ToLower(strings.TrimSpace(s))
}

func chooseReelAudio(streams []map[string]any) *int {
	if len(streams) == 0 {
		return nil
	}
	defaultIdx := 0
	for i, s := range streams {
		if pyTruthy(s["default"]) {
			defaultIdx = i
			break
		}
	}
	if !reelHeavyAudio[reelStreamText(streams[defaultIdx], "codec")] {
		return &defaultIdx
	}
	language := reelStreamText(streams[defaultIdx], "language")
	for i, s := range streams {
		if reelStreamText(s, "language") == language && !reelHeavyAudio[reelStreamText(s, "codec")] {
			v := i
			return &v
		}
	}
	return &defaultIdx
}

func reelIsChineseSubtitle(stream map[string]any) bool {
	if reelZhLangs[reelStreamText(stream, "language")] {
		return true
	}
	title := reelStreamText(stream, "title")
	for _, mark := range reelZhTitleMarks {
		if strings.Contains(title, mark) {
			return true
		}
	}
	return false
}

func reelSubtitleRank(stream map[string]any) int {
	title := reelStreamText(stream, "title")
	language := reelStreamText(stream, "language")
	rank := 0
	for _, mark := range reelSimplifiedMarks {
		if strings.Contains(title, mark) {
			rank += 2
			break
		}
	}
	if language == "chs" || language == "zh-cn" || language == "zh-hans" {
		rank += 2
	}
	if pyTruthy(stream["default"]) {
		rank++
	}
	if pyTruthy(stream["forced"]) && !pyTruthy(stream["default"]) {
		rank -= 5
	}
	for _, mark := range reelCommentaryMarks {
		if strings.Contains(title, mark) {
			rank -= 10
			break
		}
	}
	return rank
}

func chooseReelSubtitle(streams []map[string]any) *int {
	if len(streams) == 0 {
		return nil
	}
	best := -1
	bestRank := 0
	for i, s := range streams {
		if pyTruthy(s["empty"]) || !reelIsChineseSubtitle(s) {
			continue
		}
		rank := reelSubtitleRank(s)
		if best < 0 || rank > bestRank {
			best = i
			bestRank = rank
		}
	}
	if best < 0 {
		return nil
	}
	return &best
}

// --- assembly helpers ------------------------------------------------------------

func reelDiscDelivery(f *reelLibraryFile) *string {
	container := strings.ToLower(derefStr(f.Container))
	if container == "iso" {
		s := "image"
		return &s
	}
	if container == "bluray" || container == "dvd" {
		s := "folder"
		return &s
	}
	return nil
}

func reelWindowFormat(codec *string) string {
	switch strings.ToLower(derefStr(codec)) {
	case "subrip", "srt":
		return "srt"
	case "ass", "ssa":
		return "ass"
	}
	return ""
}

func reelStreamStringField(stream map[string]any, key string) *string {
	v, ok := stream[key]
	if !ok || v == nil {
		return nil
	}
	if s, ok := v.(string); ok {
		return &s
	}
	s := fmt.Sprint(v)
	return &s
}

func reelMinutes(seconds *int) *int {
	if seconds == nil || *seconds == 0 {
		return nil
	}
	v := int(math.RoundToEven(float64(*seconds) / 60.0))
	return &v
}

func reelRuntimeMS(fileDuration *int, episodeRuntime *int, itemRuntime *int) *int64 {
	if fileDuration != nil && *fileDuration > 0 {
		v := int64(*fileDuration) * 1000
		return &v
	}
	minutes := episodeRuntime
	if minutes == nil || *minutes == 0 {
		minutes = itemRuntime
	}
	if minutes != nil && *minutes > 0 {
		v := int64(*minutes) * 60000
		return &v
	}
	return nil
}

func reelDisplayTitle(item reelItemRow, readerLang string) string {
	if obj := showcaseJSONObject(item.TitleTranslations); obj != nil {
		if v, ok := obj[readerLang].(string); ok && v != "" {
			return v
		}
	}
	return item.Title
}

func reelDisplayOverview(meta *reelMetaRow, readerLang string) *string {
	if meta == nil {
		return nil
	}
	if obj := showcaseJSONObject(meta.OverviewTranslations); obj != nil {
		if v, ok := obj[readerLang].(string); ok && v != "" {
			return &v
		}
	}
	if meta.Overview.Valid {
		v := meta.Overview.String
		return &v
	}
	return nil
}

var reelProfileURLRe = regexp.MustCompile(`/t/p/[a-z0-9]+(/[A-Za-z0-9_\-]+\.(?:jpg|jpeg|png|webp))$`)

func reelProfilePathOf(raw *string) string {
	if raw == nil || *raw == "" {
		return ""
	}
	v := *raw
	if strings.HasPrefix(v, "/") && !strings.Contains(v[1:], "/") {
		return v
	}
	m := reelProfileURLRe.FindStringSubmatch(v)
	if len(m) >= 2 {
		return m[1]
	}
	return ""
}

func reelAvatarRel(path, tier string) string {
	name := strings.TrimPrefix(path, "/")
	prefix := name
	if len(name) > 2 {
		prefix = name[:2]
	}
	return tier + "/" + prefix + "/" + name
}

func (a *App) reelAvatarURL(profilePath *string, tier string) *string {
	path := reelProfilePathOf(profilePath)
	if path == "" {
		return nil
	}
	if tier == "" {
		tier = "original"
	}
	root := a.Cfg.PeopleImagesDir
	if root == "" {
		root = filepath.Join(a.Cfg.MetadataDir, "people")
	}
	tiers := []string{tier, "original", "h632", "w185", "w45"}
	seen := map[string]bool{}
	for _, candidate := range tiers {
		if seen[candidate] {
			continue
		}
		seen[candidate] = true
		rel := reelAvatarRel(path, candidate)
		if info, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel))); err == nil && !info.IsDir() {
			u := "/images/people/" + rel
			return &u
		}
	}
	return a.tmdbImageURLSized(path, tier)
}

func (a *App) reelScrapeSizes(ctx context.Context) (poster, backdrop, profile string) {
	s, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err != nil {
		s = scrapeconf.DefaultScrapeSetting()
	}
	p, b, _, pr := scrapeconf.EffectiveSizes(s)
	if p == "" {
		p = "original"
	}
	if b == "" {
		b = "original"
	}
	if pr == "" {
		pr = "original"
	}
	return p, b, pr
}

type reelItemRow struct {
	ID                int64
	Kind              string
	Title             string
	TitleTranslations sql.NullString
	Year              sql.NullInt64
	PosterPath        sql.NullString
	BackdropPath      sql.NullString
}

type reelMetaRow struct {
	MediaItemID          int64
	Overview             sql.NullString
	OverviewTranslations sql.NullString
	Tagline              sql.NullString
	Genres               sql.NullString
	GenreIDs             sql.NullString
	RuntimeMinutes       sql.NullInt64
	VoteAverage          sql.NullFloat64
	Directors            sql.NullString
	LogoFile             sql.NullString
	PosterFile           sql.NullString
	BackdropFile         sql.NullString
	ScrapeLanguage       sql.NullString
}

type reelPlaybackUnit struct {
	ItemID  int64
	Season  int64
	Episode int64
}

type reelPlaybackState struct {
	Played     bool
	PositionMS int64
	IsFavorite bool
}

type reelEpisodeFact struct {
	Name     string
	Overview *string
	Runtime  *int
}

type reelPersonView struct {
	Name         string  `json:"name"`
	TMDBPersonID *int64  `json:"tmdb_person_id"`
	AvatarURL    *string `json:"avatar_url"`
}

type reelEpisodeView struct {
	Season   int64   `json:"season"`
	Episode  int64   `json:"episode"`
	Name     *string `json:"name"`
	Overview *string `json:"overview"`
}

type reelTitleView struct {
	MediaItemID     int64            `json:"media_item_id"`
	LibraryID       int64            `json:"library_id"`
	Kind            string           `json:"kind"`
	Name            string           `json:"name"`
	Year            *int             `json:"year"`
	Rating          *float64         `json:"rating"`
	RuntimeMinutes  *int             `json:"runtime_minutes"`
	Genres          []string         `json:"genres"`
	Tagline         *string          `json:"tagline"`
	Overview        *string          `json:"overview"`
	Favorite        bool             `json:"favorite"`
	Played          bool             `json:"played"`
	ProgressPercent *int             `json:"progress_percent"`
	Directors       []reelPersonView `json:"directors"`
	PosterURL       *string          `json:"poster_url"`
	BackdropURL     *string          `json:"backdrop_url"`
	LogoURL         *string          `json:"logo_url"`
	Episode         *reelEpisodeView `json:"episode"`
}

type reelSegmentView struct {
	FileID     int64  `json:"file_id"`
	StartMS    int64  `json:"start_ms"`
	EndMS      int64  `json:"end_ms"`
	DurationMS *int64 `json:"duration_ms"`
	Method     string `json:"method"`
}

type reelSubtitleView struct {
	Ordinal  int     `json:"ordinal"`
	Language *string `json:"language"`
	Title    *string `json:"title"`
	Codec    *string `json:"codec"`
	URL      *string `json:"url"`
	Format   *string `json:"format"`
}

type reelPlayView struct {
	Mode          string              `json:"mode"`
	StreamURL     *string             `json:"stream_url"`
	ClipURL       *string             `json:"clip_url"`
	ClipSizeBytes *int64              `json:"clip_size_bytes"`
	SizeBytes     int64               `json:"size_bytes"`
	Disc          *string             `json:"disc"`
	AudioOrdinal  *int                `json:"audio_ordinal"`
	Subtitle      *reelSubtitleView   `json:"subtitle"`
	Prefetch      []reelByteRangeView `json:"prefetch"`
}

type reelItemView struct {
	ID       string          `json:"id"`
	Title    reelTitleView   `json:"title"`
	CoverURL *string         `json:"cover_url"`
	Segment  reelSegmentView `json:"segment"`
	Play     reelPlayView    `json:"play"`
}

func (a *App) reelAssemble(ctx context.Context, p *auth.Principal, candidates []reelCandidate, memberID int64, locale string, clipMaps ...map[int64]reelClipInfo) ([]reelItemView, error) {
	if len(candidates) == 0 {
		return []reelItemView{}, nil
	}
	var clipsByFile map[int64]reelClipInfo
	if len(clipMaps) > 0 {
		clipsByFile = clipMaps[0]
	}
	itemIDSet := map[int64]bool{}
	for _, c := range candidates {
		itemIDSet[c.MediaItemID] = true
	}
	itemIDs := make([]int64, 0, len(itemIDSet))
	for id := range itemIDSet {
		itemIDs = append(itemIDs, id)
	}
	sort.Slice(itemIDs, func(i, j int) bool { return itemIDs[i] < itemIDs[j] })
	ph := playlistPlaceholders(len(itemIDs))

	items := map[int64]reelItemRow{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, kind, title, title_translations, year, poster_path, backdrop_path FROM media_item WHERE id IN (`+ph+`)`, int64Args(itemIDs)...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var it reelItemRow
		if err := rows.Scan(&it.ID, &it.Kind, &it.Title, &it.TitleTranslations, &it.Year, &it.PosterPath, &it.BackdropPath); err != nil {
			_ = rows.Close()
			return nil, err
		}
		items[it.ID] = it
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	metaMap := map[int64]*reelMetaRow{}
	mrows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, overview, overview_translations, tagline, genres, genre_ids, runtime_minutes, vote_average, directors, logo_file, poster_file, backdrop_file, scrape_language FROM media_metadata WHERE media_item_id IN (`+ph+`)`, int64Args(itemIDs)...)
	if err != nil {
		return nil, err
	}
	for mrows.Next() {
		var m reelMetaRow
		if err := mrows.Scan(&m.MediaItemID, &m.Overview, &m.OverviewTranslations, &m.Tagline, &m.Genres, &m.GenreIDs, &m.RuntimeMinutes, &m.VoteAverage, &m.Directors, &m.LogoFile, &m.PosterFile, &m.BackdropFile, &m.ScrapeLanguage); err != nil {
			_ = mrows.Close()
			return nil, err
		}
		mm := m
		metaMap[m.MediaItemID] = &mm
	}
	if err := mrows.Close(); err != nil {
		return nil, err
	}

	// episode facts
	episodeFacts := map[reelPlaybackUnit]reelEpisodeFact{}
	episodeIDs := []int64{}
	for id := range itemIDSet {
		episodeIDs = append(episodeIDs, id)
	}
	// Query only series referenced by episode candidates.
	seriesSet := map[int64]bool{}
	for _, c := range candidates {
		if c.Kind == "episode" {
			seriesSet[c.MediaItemID] = true
		}
	}
	if len(seriesSet) > 0 {
		seriesIDs := make([]int64, 0, len(seriesSet))
		for id := range seriesSet {
			seriesIDs = append(seriesIDs, id)
		}
		sort.Slice(seriesIDs, func(i, j int) bool { return seriesIDs[i] < seriesIDs[j] })
		erows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, season_number, episode_number, name, overview, runtime_minutes FROM media_episode WHERE media_item_id IN (`+playlistPlaceholders(len(seriesIDs))+`)`, int64Args(seriesIDs)...)
		if err != nil {
			return nil, err
		}
		for erows.Next() {
			var itemID, season, episode int64
			var name string
			var overview sql.NullString
			var runtime sql.NullInt64
			if err := erows.Scan(&itemID, &season, &episode, &name, &overview, &runtime); err != nil {
				_ = erows.Close()
				return nil, err
			}
			fact := reelEpisodeFact{Name: name}
			if overview.Valid && overview.String != "" {
				v := overview.String
				fact.Overview = &v
			}
			if runtime.Valid && runtime.Int64 != 0 {
				v := int(runtime.Int64)
				fact.Runtime = &v
			}
			episodeFacts[reelPlaybackUnit{ItemID: itemID, Season: season, Episode: episode}] = fact
		}
		if err := erows.Close(); err != nil {
			return nil, err
		}
	}

	// directors
	directors := map[int64][]reelPersonView{}
	_, _, profileSize := a.reelScrapeSizes(ctx)
	drows, err := a.DB.SQL.QueryContext(ctx, `
SELECT mip.media_item_id, p.name, p.profile_path, p.tmdb_person_id
FROM media_item_person mip JOIN person p ON p.id = mip.person_id
WHERE mip.media_item_id IN (`+ph+`) AND mip.department = 'director'
ORDER BY mip.credit_order, mip.id`, int64Args(itemIDs)...)
	if err != nil {
		return nil, err
	}
	for drows.Next() {
		var itemID, tmdbID int64
		var name string
		var profile sql.NullString
		if err := drows.Scan(&itemID, &name, &profile, &tmdbID); err != nil {
			_ = drows.Close()
			return nil, err
		}
		if len(directors[itemID]) >= reelMaxDirectors {
			continue
		}
		var profilePtr *string
		if profile.Valid {
			v := profile.String
			profilePtr = &v
		}
		tid := tmdbID
		directors[itemID] = append(directors[itemID], reelPersonView{
			Name: name, TMDBPersonID: &tid, AvatarURL: a.reelAvatarURL(profilePtr, profileSize),
		})
	}
	if err := drows.Close(); err != nil {
		return nil, err
	}

	// playback states
	states := map[reelPlaybackUnit]reelPlaybackState{}
	prows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, season_number, episode_number, position_ms, played, is_favorite FROM playback_state WHERE member_id = ? AND media_item_id IN (`+ph+`)`, append([]any{memberID}, int64Args(itemIDs)...)...)
	if err != nil {
		return nil, err
	}
	for prows.Next() {
		var u reelPlaybackUnit
		var pos, played, fav int64
		if err := prows.Scan(&u.ItemID, &u.Season, &u.Episode, &pos, &played, &fav); err != nil {
			_ = prows.Close()
			return nil, err
		}
		states[u] = reelPlaybackState{Played: played != 0, PositionMS: pos, IsFavorite: fav != 0}
	}
	if err := prows.Close(); err != nil {
		return nil, err
	}

	// played units for non-episode targets
	unitsByItem := map[int64][]reelPlaybackUnit{}
	urows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT media_item_id, season_number, episode_number FROM library_file WHERE media_item_id IN (`+ph+`) AND state = 'in_place'`, int64Args(itemIDs)...)
	if err != nil {
		return nil, err
	}
	for urows.Next() {
		var u reelPlaybackUnit
		if err := urows.Scan(&u.ItemID, &u.Season, &u.Episode); err != nil {
			_ = urows.Close()
			return nil, err
		}
		unitsByItem[u.ItemID] = append(unitsByItem[u.ItemID], u)
	}
	if err := urows.Close(); err != nil {
		return nil, err
	}
	missingSeries := []int64{}
	for _, id := range itemIDs {
		if len(unitsByItem[id]) == 0 {
			missingSeries = append(missingSeries, id)
		}
	}
	if len(missingSeries) > 0 {
		eurows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT media_item_id, season_number, episode_number FROM media_episode WHERE media_item_id IN (`+playlistPlaceholders(len(missingSeries))+`)`, int64Args(missingSeries)...)
		if err != nil {
			return nil, err
		}
		for eurows.Next() {
			var u reelPlaybackUnit
			if err := eurows.Scan(&u.ItemID, &u.Season, &u.Episode); err != nil {
				_ = eurows.Close()
				return nil, err
			}
			unitsByItem[u.ItemID] = append(unitsByItem[u.ItemID], u)
		}
		_ = eurows.Close()
	}
	_ = episodeIDs

	readerLang := showcaseReaderLanguage(locale)
	posterSize, backdropSize, _ := a.reelScrapeSizes(ctx)
	exp := time.Now().Unix() + streamTokenTTL

	out := make([]reelItemView, 0, len(candidates))
	for _, c := range candidates {
		item, ok := items[c.MediaItemID]
		if !ok || c.Segment == nil || c.File == nil {
			continue
		}
		meta := metaMap[c.MediaItemID]
		file := c.File
		seg := c.Segment
		readable := !showcaseInReaderLanguage(item.TitleTranslations, readerLang)
		zeroMeta := &reelMetaRow{}
		m := meta
		if m == nil {
			m = zeroMeta
		}
		poster := a.showcaseAssetOrTMDB(m.PosterFile, nullStr(item.PosterPath), posterSize)
		backdrop := a.showcaseAssetOrTMDB(m.BackdropFile, nullStr(item.BackdropPath), backdropSize)

		var runtime *int
		if meta != nil && meta.RuntimeMinutes.Valid && meta.RuntimeMinutes.Int64 != 0 {
			v := int(meta.RuntimeMinutes.Int64)
			runtime = &v
		} else {
			runtime = reelMinutes(file.DurationSeconds)
		}
		var episodeView *reelEpisodeView
		playedTarget := reelPlaybackUnit{ItemID: c.MediaItemID, Season: 0, Episode: 0}
		progressUnit := playedTarget
		if c.Kind == "episode" {
			key := reelPlaybackUnit{ItemID: c.MediaItemID, Season: int64(file.SeasonNumber), Episode: int64(file.EpisodeNumber)}
			fact := episodeFacts[key]
			episodeView = &reelEpisodeView{Season: key.Season, Episode: key.Episode}
			if fact.Name != "" {
				name := fact.Name
				episodeView.Name = &name
			}
			if fact.Overview != nil && *fact.Overview != "" {
				ov := *fact.Overview
				episodeView.Overview = &ov
			}
			if fact.Runtime != nil && *fact.Runtime != 0 {
				runtime = fact.Runtime
			} else {
				runtime = reelMinutes(file.DurationSeconds)
			}
			playedTarget = key
			progressUnit = key
		}

		var progress *int
		if st, exists := states[progressUnit]; exists && !st.Played {
			progress = playbackProgressPercent(st.PositionMS, reelRuntimeMS(file.DurationSeconds, nil, runtime))
		}
		favUnit := reelPlaybackUnit{ItemID: c.MediaItemID, Season: 0, Episode: 0}
		if item.Kind == "tv" {
			favUnit = reelPlaybackUnit{ItemID: c.MediaItemID, Season: -1, Episode: -1}
		}
		favorite := states[favUnit].IsFavorite
		var played bool
		if c.Kind == "episode" {
			played = states[playedTarget].Played
		} else {
			units := unitsByItem[c.MediaItemID]
			if len(units) == 0 {
				units = []reelPlaybackUnit{{ItemID: c.MediaItemID, Season: 0, Episode: 0}}
			}
			played = true
			for _, u := range units {
				if !states[u].Played {
					played = false
					break
				}
			}
		}

		token, err := a.signPlaybackStreamToken(ctx, p, file.ID, exp)
		if err != nil {
			return nil, err
		}
		disc := reelDiscDelivery(file)
		var subOrd *int
		if disc == nil && !reelIsStrm(file.FilePath) {
			subOrd = chooseReelSubtitle(file.SubtitleStreams)
		}
		var subtitle *reelSubtitleView
		if subOrd != nil {
			var stream map[string]any
			if *subOrd >= 0 && *subOrd < len(file.SubtitleStreams) {
				stream = file.SubtitleStreams[*subOrd]
			}
			if stream == nil {
				stream = map[string]any{}
			}
			codec := reelStreamStringField(stream, "codec")
			sv := &reelSubtitleView{
				Ordinal: *subOrd, Language: reelStreamStringField(stream, "language"),
				Title: reelStreamStringField(stream, "title"), Codec: codec,
			}
			if fmtName := reelWindowFormat(codec); fmtName != "" {
				start := seg.StartMS - reelSubtitlePreRollMS
				if start < 0 {
					start = 0
				}
				end := seg.EndMS + reelSubtitleTailMS
				u := fmt.Sprintf("/api/v1/playback/files/%d/subtitles?track=embedded:%d&start_ms=%d&end_ms=%d&token=%s",
					file.ID, *subOrd, start, end, token)
				sv.URL = &u
				sv.Format = &fmtName
			}
			subtitle = sv
		}
		var audioOrd *int
		if disc == nil || *disc != "image" {
			audioOrd = chooseReelAudio(file.AudioStreams)
		}

		kindOut := c.Kind
		if c.Kind == "episode" {
			kindOut = "tv"
		}
		genres := []string{}
		if meta != nil {
			genres = showcaseDisplayGenres(item.Kind, meta.Genres, meta.GenreIDs, meta.ScrapeLanguage, locale, readerLang)
			if genres == nil {
				genres = []string{}
			}
			if len(genres) > 3 {
				genres = genres[:3]
			}
		}
		var tagline *string
		if meta != nil && readable && meta.Tagline.Valid && meta.Tagline.String != "" {
			v := meta.Tagline.String
			tagline = &v
		}
		var logoURL *string
		if meta != nil && readable && meta.LogoFile.Valid && meta.LogoFile.String != "" {
			logoURL = a.assetURL(meta.LogoFile)
		}
		var rating *float64
		if meta != nil && meta.VoteAverage.Valid {
			v := meta.VoteAverage.Float64
			rating = &v
		}
		directorList := directors[c.MediaItemID]
		if len(directorList) == 0 {
			directorList = []reelPersonView{}
			if meta != nil {
				for _, name := range parseStringArray(meta.Directors.String) {
					if len(directorList) >= reelMaxDirectors {
						break
					}
					directorList = append(directorList, reelPersonView{Name: name})
				}
			}
		}
		var durationMS *int64
		if file.DurationSeconds != nil && *file.DurationSeconds != 0 {
			v := int64(*file.DurationSeconds) * 1000
			durationMS = &v
		}
		var coverURL *string
		if seg.Cover != nil && *seg.Cover != "" {
			coverURL = a.assetURL(sql.NullString{String: *seg.Cover, Valid: true})
		}
		if coverURL == nil {
			coverURL = backdrop
		}
		prefetch := make([]reelByteRangeView, 0, len(seg.Prefetch))
		prefetch = append(prefetch, seg.Prefetch...)
		streamURL := fmt.Sprintf("/api/v1/playback/files/%d/stream?token=%s", file.ID, token)
		mode := "seek"
		var clipURL *string
		var clipSize *int64
		if clip, ok := clipsByFile[file.ID]; ok {
			mode = "clip"
			u := fmt.Sprintf("%s?token=%s", clip.urlPath(), token)
			clipURL = &u
			sz := clip.SizeBytes
			clipSize = &sz
			prefetch = []reelByteRangeView{}
		}
		out = append(out, reelItemView{
			ID: fmt.Sprintf("rl_%d_%d", seg.FileID, seg.StartMS),
			Title: reelTitleView{
				MediaItemID: c.MediaItemID, LibraryID: file.LibraryID, Kind: kindOut,
				Name: reelDisplayTitle(item, readerLang), Year: nullInt(item.Year), Rating: rating,
				RuntimeMinutes: runtime, Genres: genres, Tagline: tagline,
				Overview: reelDisplayOverview(meta, readerLang), Favorite: favorite, Played: played,
				ProgressPercent: progress, Directors: directorList, PosterURL: poster,
				BackdropURL: backdrop, LogoURL: logoURL, Episode: episodeView,
			},
			CoverURL: coverURL,
			Segment: reelSegmentView{
				FileID: seg.FileID, StartMS: seg.StartMS, EndMS: seg.EndMS,
				DurationMS: durationMS, Method: seg.Method,
			},
			Play: reelPlayView{
				Mode: mode, StreamURL: &streamURL, ClipURL: clipURL, ClipSizeBytes: clipSize,
				SizeBytes: file.SizeBytes, Disc: disc, AudioOrdinal: audioOrd, Subtitle: subtitle,
				Prefetch: prefetch,
			},
		})
	}
	return out, nil
}

// --- segment budget --------------------------------------------------------------

func reelStartBytes(c *reelCandidate) int64 {
	if c.Segment == nil {
		return 0
	}
	var total int64
	for _, r := range c.Segment.Prefetch {
		total += r.Length
	}
	return total
}

func reelQuickFirst(page []reelCandidate) []reelCandidate {
	if len(page) < 2 {
		return page
	}
	pick := -1
	for i := range page {
		if reelStartBytes(&page[i]) <= reelFirstItemBytes {
			pick = i
			break
		}
	}
	if pick < 0 {
		pick = 0
		for i := 1; i < len(page); i++ {
			if reelStartBytes(&page[i]) < reelStartBytes(&page[pick]) {
				pick = i
			}
		}
	}
	out := make([]reelCandidate, 0, len(page))
	out = append(out, page[pick])
	for i := range page {
		if i != pick {
			out = append(out, page[i])
		}
	}
	return out
}

func (a *App) reelSegmentsWithinBudget(ctx context.Context, candidates []reelCandidate, limit int) []reelCandidate {
	if len(candidates) == 0 {
		return nil
	}
	settled := make([]bool, len(candidates))
	calls := make([]*reelSegmentCall, len(candidates))
	readyCount := 0
	for i := range candidates {
		ref := reelFileRefFromFile(candidates[i].File, candidates[i].Kind)
		if seg, hit := a.reelCachedSegment(ref); hit {
			candidates[i].Segment = seg
			settled[i] = true
			if seg != nil {
				readyCount++
			}
			continue
		}
		calls[i] = a.reelStartSegmentCall(ref)
	}
	if readyCount < limit {
		deadline := time.Now().Add(time.Duration(reelPageBudgetS * float64(time.Second)))
		ch := make(chan int, len(candidates))
		pending := 0
		for i, call := range calls {
			if call == nil {
				continue
			}
			pending++
			go func(idx int, c *reelSegmentCall) {
				<-c.done
				ch <- idx
			}(i, call)
		}
		prefixReady := func() bool {
			ready := 0
			for i := range candidates {
				if !settled[i] {
					return false
				}
				if candidates[i].Segment != nil {
					ready++
					if ready >= limit {
						return true
					}
				}
			}
			return true
		}
		for pending > 0 && !prefixReady() {
			left := time.Until(deadline)
			if left <= 0 {
				break
			}
			timer := time.NewTimer(left)
			select {
			case idx := <-ch:
				if !timer.Stop() {
					<-timer.C
				}
				settled[idx] = true
				if calls[idx].seg != nil {
					candidates[idx].Segment = calls[idx].seg
				}
				pending--
			case <-timer.C:
				pending = 0
			}
		}
	}
	out := make([]reelCandidate, 0, limit)
	for i := range candidates {
		if candidates[i].Segment != nil {
			out = append(out, candidates[i])
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// --- background warm / fill ------------------------------------------------------

func (a *App) reelPrereadInBackground(page []reelCandidate) {
	if a.reelNoBackground || len(page) == 0 {
		return
	}
	limit := reelPrereadItems
	if len(page) < limit {
		limit = len(page)
	}
	jobs := make([][]reelByteRangeView, 0, limit)
	paths := make([]string, 0, limit)
	for i := 0; i < limit; i++ {
		c := page[i]
		if c.Segment == nil || len(c.Segment.Prefetch) == 0 || c.File == nil {
			continue
		}
		paths = append(paths, c.File.FilePath)
		jobs = append(jobs, c.Segment.Prefetch)
	}
	if len(paths) == 0 {
		return
	}
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		for i, path := range paths {
			f, err := os.Open(path)
			if err != nil {
				continue
			}
			for _, r := range jobs[i] {
				length := r.Length
				if length > reelPrereadMaxBytes {
					length = reelPrereadMaxBytes
				}
				buf := make([]byte, reelPrereadChunk)
				off := r.Offset
				end := r.Offset + length
				for off < end {
					n := int64(len(buf))
					if end-off < n {
						n = end - off
					}
					read, err := f.ReadAt(buf[:n], off)
					if read <= 0 || err != nil {
						break
					}
					off += int64(read)
				}
			}
			_ = f.Close()
		}
	}()
}

func (a *App) reelWarmNextPageInBackground(pool []reelPoolItem, libraryIDs []int64) {
	if a.reelNoBackground || len(pool) == 0 {
		return
	}
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		ctx := a.closeCtx
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return
		}
		candidates, err := a.reelChooseCandidates(ctx, pool, libraryIDs)
		if err != nil {
			return
		}
		for i := range candidates {
			if ctx.Err() != nil {
				return
			}
			ref := reelFileRefFromFile(candidates[i].File, candidates[i].Kind)
			call := a.reelStartSegmentCall(ref)
			select {
			case <-call.done:
			case <-ctx.Done():
				return
			}
		}
	}()
}

func (a *App) reelFillPoolInBackground(video bool) {
	if a.reelNoBackground {
		return
	}
	a.reelFillMu.Lock()
	if a.reelFillStarted[video] {
		a.reelFillMu.Unlock()
		return
	}
	a.reelFillStarted[video] = true
	a.reelFillMu.Unlock()
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		ctx := a.closeCtx
		if ctx == nil {
			ctx = context.Background()
		}
		if ctx.Err() != nil {
			return
		}
		var query string
		if video {
			query = `SELECT id, kind FROM library WHERE kind = 'video'`
		} else {
			query = `SELECT id, kind FROM library WHERE kind IN ('movie', 'tv')`
		}
		rows, err := a.DB.SQL.QueryContext(ctx, query)
		if err != nil {
			return
		}
		libraries := map[int64]string{}
		for rows.Next() {
			var id int64
			var kind string
			if err := rows.Scan(&id, &kind); err != nil {
				_ = rows.Close()
				return
			}
			libraries[id] = kind
		}
		_ = rows.Close()
		if len(libraries) == 0 {
			return
		}
		pool, err := a.reelTitlePool(ctx, libraries, nil, nil, 0)
		if err != nil {
			return
		}
		libIDs := sortedLibIDs(libraries)
		for start := 0; start < len(pool); start += reelFillBatch {
			end := start + reelFillBatch
			if end > len(pool) {
				end = len(pool)
			}
			if ctx.Err() != nil {
				return
			}
			candidates, err := a.reelChooseCandidates(ctx, pool[start:end], libIDs)
			if err != nil {
				return
			}
			for i := range candidates {
				if ctx.Err() != nil {
					return
				}
				ref := reelFileRefFromFile(candidates[i].File, candidates[i].Kind)
				if _, hit := a.reelCachedSegment(ref); hit {
					continue
				}
				call := a.reelStartSegmentCall(ref)
				select {
				case <-call.done:
				case <-ctx.Done():
					return
				}
			}
		}
	}()
}

// --- shared response/parse helpers ----------------------------------------------

type reelFacetValue struct {
	Value string `json:"value"`
	Label string `json:"label"`
	Count int    `json:"count"`
}

type reelFacetsView struct {
	Total      int              `json:"total"`
	Filterable bool             `json:"filterable"`
	Kinds      []reelFacetValue `json:"kinds"`
	Genres     []reelFacetValue `json:"genres"`
	Countries  []reelFacetValue `json:"countries"`
	Decades    []reelFacetValue `json:"decades"`
	Ratings    []reelFacetValue `json:"ratings"`
	Runtimes   []reelFacetValue `json:"runtimes"`
	Watch      []reelFacetValue `json:"watch"`
}

func emptyReelFacets() reelFacetsView {
	return reelFacetsView{
		Filterable: true,
		Kinds:      []reelFacetValue{},
		Genres:     []reelFacetValue{},
		Countries:  []reelFacetValue{},
		Decades:    []reelFacetValue{},
		Ratings:    []reelFacetValue{},
		Runtimes:   []reelFacetValue{},
		Watch:      []reelFacetValue{},
	}
}

func reelSQLiteValueString(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "", false
	case string:
		return x, true
	case []byte:
		return string(x), true
	case int64:
		return strconv.FormatInt(x, 10), true
	case float64:
		if math.Trunc(x) == x {
			return strconv.FormatInt(int64(x), 10), true
		}
		return strconv.FormatFloat(x, 'f', -1, 64), true
	case bool:
		if x {
			return "true", true
		}
		return "false", true
	default:
		return fmt.Sprint(x), true
	}
}

func reelTruncateRunes(s string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}

// reelIntQuery parses an integer query parameter with Pydantic-like errors.
func reelIntQuery(q map[string][]string, name string, def int64, min, max *int64, details *[]map[string]any) int64 {
	vals, present := q[name]
	if !present {
		return def
	}
	raw := ""
	if len(vals) > 0 {
		raw = vals[0]
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		*details = append(*details, detail("int_parsing", []string{"query", name},
			"Input should be a valid integer, unable to parse string as an integer", raw))
		return def
	}
	if min != nil && v < *min {
		*details = append(*details, detail("greater_than_equal", []string{"query", name},
			fmt.Sprintf("Input should be greater than or equal to %d", *min), raw))
		return v
	}
	if max != nil && v > *max {
		*details = append(*details, detail("less_than_equal", []string{"query", name},
			fmt.Sprintf("Input should be less than or equal to %d", *max), raw))
		return v
	}
	return v
}
