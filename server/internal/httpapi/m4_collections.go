package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func (a *App) registerCollectionRoutes(r chi.Router) {
	r.Get("/api/v1/collections", a.handleCollectionList)
	r.Post("/api/v1/collections", a.handleCollectionCreate)
	r.Get("/api/v1/collections/{collection_id}", a.handleCollectionGet)
	r.Put("/api/v1/collections/{collection_id}", a.handleCollectionUpdate)
	r.Delete("/api/v1/collections/{collection_id}", a.handleCollectionDelete)
	r.Get("/api/v1/collections/{collection_id}/items", a.handleCollectionItemsList)
	r.Post("/api/v1/collections/{collection_id}/items", a.handleCollectionItemsAdd)
	r.Delete("/api/v1/collections/{collection_id}/items/{media_item_id}", a.handleCollectionItemsRemove)
	r.Put("/api/v1/collections/{collection_id}/order", a.handleCollectionItemsReorder)
	a.registerCollectionMediaRoutes(r)
}

type collectionRow struct {
	ID                int64
	Name              string
	LibraryID         *int64
	RulesRaw          string
	Rules             []any
	Sort              string
	Visibility        string
	MemberID          int64
	Builtin           *string
	Position          int
	CoverItemID       *int64
	Hidden            bool
	SeriesParts       *string
	SeriesImage       *string
	MemberCountCache  *int
	CoverHeadCache    *string
	CreatedByMemberID int64
}

type collectionCoverView struct {
	URL  string  `json:"url"`
	Blur *string `json:"blur"`
}

type collectionView struct {
	ID          int64                 `json:"id"`
	Name        string                `json:"name"`
	LibraryID   *int64                `json:"library_id"`
	Rules       []any                 `json:"rules"`
	Sort        string                `json:"sort"`
	Visibility  string                `json:"visibility"`
	Builtin     *string               `json:"builtin"`
	Editable    bool                  `json:"editable"`
	Manageable  bool                  `json:"manageable"`
	RuleDriven  bool                  `json:"rule_driven"`
	ItemCount   int                   `json:"item_count"`
	CoverItemID *int64                `json:"cover_item_id"`
	Covers      []collectionCoverView `json:"covers"`
	Kind        string                `json:"kind"`
	Hidden      bool                  `json:"hidden"`
	Position    int                   `json:"position"`
}

type collectionScope struct {
	memberID     int64
	visible      map[int64]bool
	contentLimit *library.ContentLimit
}

type collectionQuery struct {
	sortKey    string
	order      string
	limit      *int
	offset     int
	onlyItemID *int64
}

func (a *App) collectionScopeFor(ctx context.Context, p *auth.Principal) (*collectionScope, error) {
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return nil, err
	}
	return &collectionScope{
		memberID:     p.OwnerID(),
		visible:      visible,
		contentLimit: library.ContentLimitForPrincipal(p),
	}, nil
}

func collectionBuiltinKey(row *collectionRow) string {
	if row == nil || row.Builtin == nil || *row.Builtin == "" {
		return ""
	}
	return strings.SplitN(*row.Builtin, ":", 2)[0]
}

func collectionIsSeries(row *collectionRow) bool {
	return row != nil && row.Builtin != nil && strings.HasPrefix(*row.Builtin, "series:")
}

func collectionKind(row *collectionRow) string {
	if collectionIsSeries(row) {
		return "series"
	}
	if row != nil && row.Builtin != nil && *row.Builtin != "" {
		return "builtin"
	}
	return "user"
}

func collectionDisplayName(row *collectionRow, locale string) string {
	if row.Name == "我的收藏" && collectionBuiltinKey(row) == "favorites" {
		return i18n.T(locale, "library.collections.favoritesTitle", nil)
	}
	return row.Name
}

func collectionEffectiveRules(row *collectionRow) []any {
	if len(row.Rules) > 0 {
		return row.Rules
	}
	if collectionBuiltinKey(row) == "favorites" {
		return []any{map[string]any{"field": "watch", "op": "any_of", "values": []any{"favorite"}}}
	}
	return []any{}
}

func collectionManageable(row *collectionRow, memberID int64) bool {
	if memberID == 0 {
		return true
	}
	if row.Visibility == "private" {
		return row.MemberID == memberID
	}
	return (row.Builtin == nil || *row.Builtin == "") && row.CreatedByMemberID == memberID
}

func collectionGuardVisible(row *collectionRow, scope *collectionScope) error {
	if row.Visibility == "private" && row.MemberID != scope.memberID {
		return apperr.NotFound("errors.collections.missing", nil)
	}
	if scope.visible != nil && row.LibraryID != nil && !scope.visible[*row.LibraryID] {
		return apperr.NotFound("errors.collections.missing", nil)
	}
	return nil
}

func collectionGuardManageable(row *collectionRow, memberID int64) error {
	if !collectionManageable(row, memberID) {
		return apperr.Forbidden("errors.collections.editPermission", nil)
	}
	return nil
}

func collectionGuardManual(row *collectionRow) error {
	if row.Builtin != nil && *row.Builtin != "" {
		return apperr.BadRequest("errors.collections.generatedMembers", nil)
	}
	if len(row.Rules) > 0 {
		return apperr.BadRequest("errors.collections.dynamicMembers", nil)
	}
	return nil
}

func (a *App) loadCollectionRow(ctx context.Context, id int64) (*collectionRow, error) {
	var row collectionRow
	var libID, cover sql.NullInt64
	var rulesRaw, sortKey, visibility, builtin, seriesParts, seriesImage, coverHead sql.NullString
	var hidden int64
	var memberCount sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT id, name, library_id, COALESCE(CAST(rules AS TEXT), '[]'), sort, COALESCE(visibility, 'household'),
       member_id, builtin, position, cover_item_id, hidden, series_parts, series_image,
       member_count_cache, cover_head_cache, created_by_member_id
FROM collection WHERE id = ?`, id).Scan(
		&row.ID, &row.Name, &libID, &rulesRaw, &sortKey, &visibility,
		&row.MemberID, &builtin, &row.Position, &cover, &hidden, &seriesParts, &seriesImage,
		&memberCount, &coverHead, &row.CreatedByMemberID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	row.LibraryID = nullInt64Ptr(libID)
	row.RulesRaw = rulesRaw.String
	if strings.TrimSpace(row.RulesRaw) == "" || row.RulesRaw == "null" {
		row.Rules = []any{}
	} else {
		var rules []any
		if err := json.Unmarshal([]byte(row.RulesRaw), &rules); err != nil || rules == nil {
			row.Rules = []any{}
		} else {
			row.Rules = rules
		}
	}
	row.Sort = sortKey.String
	if row.Sort == "" {
		row.Sort = "title"
	}
	row.Visibility = visibility.String
	if row.Visibility == "" {
		row.Visibility = "household"
	}
	row.Builtin = nullStr(builtin)
	row.CoverItemID = nullInt64Ptr(cover)
	row.Hidden = hidden != 0
	row.SeriesParts = nullStr(seriesParts)
	row.SeriesImage = nullStr(seriesImage)
	if memberCount.Valid {
		v := int(memberCount.Int64)
		row.MemberCountCache = &v
	}
	row.CoverHeadCache = nullStr(coverHead)
	return &row, nil
}

func collectionIsContent(row *collectionRow) bool {
	rules := collectionEffectiveRules(row)
	if len(rules) == 0 || row.LibraryID == nil {
		return false
	}
	for _, raw := range rules {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if field, _ := rule["field"].(string); field == "watch" {
			return false
		}
	}
	return true
}

func collectionCachedMembership(row *collectionRow) (int, []int64, bool) {
	if !collectionIsContent(row) || row.MemberCountCache == nil || row.CoverHeadCache == nil {
		return 0, nil, false
	}
	var head []int64
	if err := json.Unmarshal([]byte(*row.CoverHeadCache), &head); err != nil {
		return 0, nil, false
	}
	return *row.MemberCountCache, head, true
}

func collectionCoverHead(row *collectionRow, ids []int64, count int) []int64 {
	if len(ids) == 0 {
		return nil
	}
	head := append([]int64{}, ids...)
	if row.CoverItemID != nil {
		for i, id := range head {
			if id == *row.CoverItemID {
				head = append(head[:i], head[i+1:]...)
				head = append([]int64{*row.CoverItemID}, head...)
				break
			}
		}
	}
	if len(head) > count {
		head = head[:count]
	}
	return head
}

// --- rule parsing / matching ---

type collectionRuleFilter struct {
	genres      map[string]bool
	countries   map[string]bool
	decades     map[string]bool
	watch       string
	ratingGTE   *float64
	runtimes    map[string]bool
	languages   map[string]bool
	resolutions map[string]bool
	hdr         *bool
	stock       map[string]bool
	seriesKeys  map[string]bool
}

func collectionRuleValueStrings(values []any) []string {
	out := make([]string, 0, len(values))
	for _, v := range values {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case json.Number:
			out = append(out, x.String())
		case float64:
			out = append(out, strconv.FormatFloat(x, 'f', -1, 64))
		case bool:
			out = append(out, strconv.FormatBool(x))
		}
	}
	return out
}

func collectionRuleValueInt(v any) (int64, bool) {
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
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

func collectionRuleValueFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		if f, err := x.Float64(); err == nil {
			return f, true
		}
	case float64:
		return x, true
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSpace(x), 64); err == nil {
			return f, true
		}
	}
	return 0, false
}

func parseCollectionRuleFilter(rules []any) collectionRuleFilter {
	f := collectionRuleFilter{
		genres:      map[string]bool{},
		countries:   map[string]bool{},
		decades:     map[string]bool{},
		runtimes:    map[string]bool{},
		languages:   map[string]bool{},
		resolutions: map[string]bool{},
		stock:       map[string]bool{},
		seriesKeys:  map[string]bool{},
	}
	var maxRating *float64
	for _, raw := range rules {
		rule, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		field, _ := rule["field"].(string)
		values, _ := rule["values"].([]any)
		switch field {
		case "genres":
			for _, v := range values {
				if n, ok := collectionRuleValueInt(v); ok {
					f.genres[strconv.FormatInt(n, 10)] = true
				}
			}
		case "origin_countries", "countries":
			for _, s := range collectionRuleValueStrings(values) {
				f.countries[strings.ToUpper(s)] = true
			}
		case "decades":
			for _, s := range collectionRuleValueStrings(values) {
				f.decades[s] = true
			}
		case "watch":
			if len(values) > 0 {
				if s, ok := values[0].(string); ok {
					f.watch = s
				}
			}
		case "rating_gte":
			for _, v := range values {
				if n, ok := collectionRuleValueFloat(v); ok {
					if maxRating == nil || n > *maxRating {
						nv := n
						maxRating = &nv
					}
				}
			}
		case "runtimes":
			for _, s := range collectionRuleValueStrings(values) {
				f.runtimes[s] = true
			}
		case "languages":
			for _, s := range collectionRuleValueStrings(values) {
				f.languages[strings.ToLower(s)] = true
			}
		case "resolutions":
			for _, s := range collectionRuleValueStrings(values) {
				f.resolutions[s] = true
			}
		case "hdr":
			if len(values) > 0 {
				b := pyTruthy(values[0])
				f.hdr = &b
			}
		case "stock":
			for _, s := range collectionRuleValueStrings(values) {
				f.stock[s] = true
			}
		case "series_key":
			for _, s := range collectionRuleValueStrings(values) {
				f.seriesKeys[s] = true
			}
		}
	}
	f.ratingGTE = maxRating
	return f
}

func (a *App) collectionItemWatchMatch(ctx context.Context, li *loadedItem, memberID int64, watch string, libID int64) (bool, error) {
	exists := func(query string, args ...any) (bool, error) {
		var one int
		err := a.DB.SQL.QueryRowContext(ctx, query, args...).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return true, nil
	}
	playing, err := exists(`SELECT 1 FROM playback_state WHERE member_id = ? AND media_item_id = ? AND position_ms > 0 LIMIT 1`, memberID, li.view.MediaItemID)
	if err != nil {
		return false, err
	}
	played, err := exists(`SELECT 1 FROM playback_state WHERE member_id = ? AND media_item_id = ? AND played = 1 LIMIT 1`, memberID, li.view.MediaItemID)
	if err != nil {
		return false, err
	}
	switch watch {
	case "unfinished":
		return exists(`SELECT 1 FROM library_file lf
WHERE lf.library_id = ? AND lf.media_item_id = ? AND lf.state != 'trashed' AND lf.ignored_at IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM playback_state ps
    WHERE ps.media_item_id = lf.media_item_id AND ps.member_id = ?
      AND ps.season_number = lf.season_number AND ps.episode_number = lf.episode_number AND ps.played = 1
  )
LIMIT 1`, libID, li.view.MediaItemID, memberID)
	case "watching":
		return playing, nil
	case "played":
		return !playing && played, nil
	case "unwatched":
		return !playing && !played, nil
	case "seen":
		return playing || played, nil
	default: // favorite
		season, episode := 0, 0
		if li.view.Kind == "tv" {
			season, episode = -1, -1
		}
		return exists(`SELECT 1 FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND is_favorite = 1
LIMIT 1`, memberID, li.view.MediaItemID, season, episode)
	}
}

func collectionItemGenres(raw string) []string {
	var ids []any
	if json.Unmarshal([]byte(raw), &ids) != nil {
		return nil
	}
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if n, ok := collectionRuleValueInt(id); ok {
			out = append(out, strconv.FormatInt(n, 10))
		}
	}
	return out
}

func collectionItemYear(li *loadedItem) *int {
	if li.metadata.ReleaseDate != nil && len(*li.metadata.ReleaseDate) >= 4 {
		if y, err := strconv.Atoi((*li.metadata.ReleaseDate)[:4]); err == nil {
			return &y
		}
	}
	return li.view.Year
}

func (a *App) collectionItemMatchesRules(ctx context.Context, li *loadedItem, filter collectionRuleFilter, scope *collectionScope, libID int64) (bool, error) {
	if len(filter.genres) > 0 {
		matched := false
		for _, id := range collectionItemGenres(li.metadata.GenreIDsRaw) {
			if filter.genres[id] {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	if len(filter.countries) > 0 {
		matched := false
		for _, c := range li.metadata.OriginCountries {
			if filter.countries[strings.ToUpper(c)] {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	if len(filter.decades) > 0 && !filter.decades[decadeOf(collectionItemYear(li))] {
		return false, nil
	}
	if filter.ratingGTE != nil {
		if li.metadata.VoteAverage == nil || *li.metadata.VoteAverage < *filter.ratingGTE {
			return false, nil
		}
	}
	if len(filter.runtimes) > 0 && !filter.runtimes[runtimeBucket(li.metadata.RuntimeMinutes)] {
		return false, nil
	}
	if len(filter.languages) > 0 {
		lang := ""
		if li.metadata.OriginalLang != nil {
			lang = strings.ToLower(*li.metadata.OriginalLang)
		}
		if !filter.languages[lang] {
			return false, nil
		}
	}
	if len(filter.resolutions) > 0 {
		matched := false
		for _, f := range li.files {
			if f.Resolution != nil && filter.resolutions[*f.Resolution] {
				matched = true
				break
			}
		}
		if !matched {
			return false, nil
		}
	}
	if filter.hdr != nil {
		isHDR := false
		for _, f := range li.files {
			if f.HDR != nil {
				isHDR = true
				break
			}
		}
		if isHDR != *filter.hdr {
			return false, nil
		}
	}
	if len(filter.stock) > 0 {
		matched := false
		if filter.stock["missing"] {
			for _, f := range li.files {
				if f.Missing {
					matched = true
					break
				}
			}
		}
		if !matched && filter.stock["unscraped"] {
			if li.metadata.ScrapedAt == nil || *li.metadata.ScrapedAt == "" {
				matched = true
			}
		}
		if (filter.stock["missing"] || filter.stock["unscraped"]) && !matched {
			return false, nil
		}
	}
	if len(filter.seriesKeys) > 0 {
		if li.metadata.SeriesKey == nil || !filter.seriesKeys[*li.metadata.SeriesKey] {
			return false, nil
		}
	}
	if filter.watch != "" {
		ok, err := a.collectionItemWatchMatch(ctx, li, scope.memberID, filter.watch, libID)
		if err != nil {
			return false, err
		}
		if !ok {
			return false, nil
		}
	}
	return true, nil
}

func collectionContentAllowed(limit *library.ContentLimit, rating *string) bool {
	if limit == nil || limit.Unrestricted() {
		return true
	}
	return limit.Allows(rating)
}

func loadedItemIDs(items []loadedItem) []int64 {
	ids := make([]int64, 0, len(items))
	for i := range items {
		ids = append(ids, items[i].view.MediaItemID)
	}
	return ids
}

func (a *App) collectionLandingLibraries(ctx context.Context, ids []int64, visible map[int64]bool) (map[int64]int64, error) {
	out := map[int64]int64{}
	if len(ids) == 0 {
		return out, nil
	}
	args := int64Args(ids)
	query := `SELECT lf.media_item_id, l.id FROM library_file lf
JOIN library l ON l.id = lf.library_id
WHERE lf.media_item_id IN (` + playlistPlaceholders(len(ids)) + `)
  AND lf.state != 'trashed' AND lf.ignored_at IS NULL`
	if visible != nil {
		if len(visible) == 0 {
			return out, nil
		}
		libs := make([]int64, 0, len(visible))
		for id := range visible {
			libs = append(libs, id)
		}
		sort.Slice(libs, func(i, j int) bool { return libs[i] < libs[j] })
		query += ` AND l.id IN (` + playlistPlaceholders(len(libs)) + `)`
		args = append(args, int64Args(libs)...)
	}
	query += ` ORDER BY l.sort_order ASC, l.id ASC`
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var itemID, libID int64
		if err := rows.Scan(&itemID, &libID); err != nil {
			return nil, err
		}
		if _, ok := out[itemID]; !ok {
			out[itemID] = libID
		}
	}
	return out, rows.Err()
}

func (a *App) collectionAliveIDs(ctx context.Context, ids []int64, libID *int64, visible map[int64]bool) (map[int64]bool, error) {
	out := map[int64]bool{}
	if len(ids) == 0 {
		return out, nil
	}
	args := int64Args(ids)
	query := `SELECT DISTINCT lf.media_item_id FROM library_file lf
WHERE lf.media_item_id IN (` + playlistPlaceholders(len(ids)) + `)
  AND lf.state != 'trashed' AND lf.ignored_at IS NULL`
	if libID != nil {
		query += ` AND lf.library_id = ?`
		args = append(args, *libID)
	} else if visible != nil {
		if len(visible) == 0 {
			return out, nil
		}
		libs := make([]int64, 0, len(visible))
		for id := range visible {
			libs = append(libs, id)
		}
		sort.Slice(libs, func(i, j int) bool { return libs[i] < libs[j] })
		query += ` AND lf.library_id IN (` + playlistPlaceholders(len(libs)) + `)`
		args = append(args, int64Args(libs)...)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

func (a *App) collectionLibraryItemIDs(ctx context.Context, libID int64) ([]int64, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT media_item_id FROM library_file
WHERE library_id = ? AND media_item_id IS NOT NULL AND unidentified_code IS NULL AND ignored_at IS NULL AND state != 'trashed'
ORDER BY 1`, libID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func collectionRulesAreFavoritesOnly(rules []any) bool {
	if len(rules) != 1 {
		return false
	}
	rule, ok := rules[0].(map[string]any)
	if !ok {
		return false
	}
	if field, _ := rule["field"].(string); field != "watch" {
		return false
	}
	values, _ := rule["values"].([]any)
	if len(values) != 1 {
		return false
	}
	watch, _ := values[0].(string)
	return watch == "favorite"
}

func (a *App) collectionResolveFavorites(ctx context.Context, row *collectionRow, scope *collectionScope, q collectionQuery) ([]loadedItem, error) {
	if row.LibraryID == nil {
		return nil, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT lf.media_item_id
FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
JOIN playback_state ps ON ps.media_item_id = lf.media_item_id
WHERE lf.library_id = ? AND lf.media_item_id IS NOT NULL
  AND lf.unidentified_code IS NULL AND lf.ignored_at IS NULL AND lf.state != 'trashed'
  AND ps.member_id = ? AND ps.is_favorite = 1
  AND ((mi.kind = 'tv' AND ps.season_number = -1 AND ps.episode_number = -1)
    OR (mi.kind != 'tv' AND ps.season_number = 0 AND ps.episode_number = 0))
ORDER BY lf.media_item_id`, *row.LibraryID, scope.memberID)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if q.onlyItemID != nil && id != *q.onlyItemID {
			continue
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return nil, nil
	}
	items := make([]loadedItem, 0, len(ids))
	for _, id := range ids {
		li, err := a.loadItem(ctx, *row.LibraryID, id, scope.memberID)
		if err != nil {
			return nil, err
		}
		if li == nil || !collectionContentAllowed(scope.contentLimit, li.contentRating) {
			continue
		}
		items = append(items, *li)
	}
	sortKey := q.sortKey
	if sortKey == "" {
		sortKey = row.Sort
	}
	if sortKey == "" {
		sortKey = "title"
	}
	sortLoadedItems(items, sortKey, q.order)
	return sliceLoadedItems(items, q.limit, q.offset), nil
}

func (a *App) collectionResolveItems(ctx context.Context, row *collectionRow, scope *collectionScope, q collectionQuery) ([]loadedItem, error) {
	rules := collectionEffectiveRules(row)
	if len(rules) > 0 && row.LibraryID != nil {
		if scope.visible != nil && !scope.visible[*row.LibraryID] {
			return nil, nil
		}
		if collectionRulesAreFavoritesOnly(rules) {
			return a.collectionResolveFavorites(ctx, row, scope, q)
		}
		ids, err := a.collectionLibraryItemIDs(ctx, *row.LibraryID)
		if err != nil {
			return nil, err
		}
		items := make([]loadedItem, 0, len(ids))
		for _, id := range ids {
			li, err := a.loadItem(ctx, *row.LibraryID, id, scope.memberID)
			if err != nil {
				return nil, err
			}
			if li != nil {
				items = append(items, *li)
			}
		}
		filter := parseCollectionRuleFilter(rules)
		matched := make([]loadedItem, 0, len(items))
		for i := range items {
			li := &items[i]
			if !collectionContentAllowed(scope.contentLimit, li.contentRating) {
				continue
			}
			ok, err := a.collectionItemMatchesRules(ctx, li, filter, scope, *row.LibraryID)
			if err != nil {
				return nil, err
			}
			if !ok {
				continue
			}
			if q.onlyItemID != nil && li.view.MediaItemID != *q.onlyItemID {
				continue
			}
			matched = append(matched, *li)
		}
		sortKey := q.sortKey
		if sortKey == "" {
			sortKey = row.Sort
		}
		if sortKey == "" {
			sortKey = "title"
		}
		sortLoadedItems(matched, sortKey, q.order)
		return sliceLoadedItems(matched, q.limit, q.offset), nil
	}

	// List-driven.
	if row.LibraryID != nil && scope.visible != nil && !scope.visible[*row.LibraryID] {
		return nil, nil
	}
	args := []any{row.ID}
	query := `SELECT media_item_id FROM collection_item WHERE collection_id = ?`
	if q.onlyItemID != nil {
		query += ` AND media_item_id = ?`
		args = append(args, *q.onlyItemID)
	}
	query += ` ORDER BY position, id`
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return nil, nil
	}
	alive, err := a.collectionAliveIDs(ctx, ids, row.LibraryID, scope.visible)
	if err != nil {
		return nil, err
	}
	landing := map[int64]int64{}
	if row.LibraryID != nil {
		for _, id := range ids {
			if alive[id] {
				landing[id] = *row.LibraryID
			}
		}
	} else {
		landing, err = a.collectionLandingLibraries(ctx, ids, scope.visible)
		if err != nil {
			return nil, err
		}
	}
	items := make([]loadedItem, 0, len(ids))
	for _, id := range ids {
		if !alive[id] {
			continue
		}
		libID, ok := landing[id]
		if !ok {
			continue
		}
		li, err := a.loadItem(ctx, libID, id, scope.memberID)
		if err != nil {
			return nil, err
		}
		if li == nil {
			continue
		}
		if !collectionContentAllowed(scope.contentLimit, li.contentRating) {
			continue
		}
		items = append(items, *li)
	}
	if q.sortKey != "" {
		sortLoadedItems(items, q.sortKey, q.order)
	} else if q.order == "desc" {
		for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
			items[i], items[j] = items[j], items[i]
		}
	}
	return sliceLoadedItems(items, q.limit, q.offset), nil
}

func sliceLoadedItems(items []loadedItem, limit *int, offset int) []loadedItem {
	if offset < 0 {
		offset = 0
	}
	if offset > len(items) {
		offset = len(items)
	}
	items = items[offset:]
	if limit != nil {
		if *limit < len(items) {
			items = items[:*limit]
		}
	}
	return items
}

func (a *App) collectionPosterFacts(ctx context.Context, ids []int64) (map[int64]collectionCoverView, error) {
	out := map[int64]collectionCoverView{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT mi.id, mi.poster_path, mm.poster_file, mm.poster_blur
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id IN (`+playlistPlaceholders(len(ids))+`)`, int64Args(ids)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var posterPath, posterFile, posterBlur sql.NullString
		if err := rows.Scan(&id, &posterPath, &posterFile, &posterBlur); err != nil {
			return nil, err
		}
		url := a.itemAssetURL(posterFile, nullStringVal(posterPath))
		if url == nil || *url == "" {
			continue
		}
		if posterFile.Valid && posterFile.String != "" {
			view := collectionCoverView{URL: *url}
			if posterBlur.Valid && posterBlur.String != "" {
				v := posterBlur.String
				view.Blur = &v
			}
			out[id] = view
		} else {
			out[id] = collectionCoverView{URL: *url}
		}
	}
	return out, rows.Err()
}

func (a *App) collectionViews(ctx context.Context, rows []*collectionRow, scope *collectionScope, locale string) ([]collectionView, error) {
	type resolved struct {
		row   *collectionRow
		count int
		head  []int64
	}
	list := make([]resolved, 0, len(rows))
	allHead := map[int64]bool{}
	unrestricted := scope.contentLimit == nil || scope.contentLimit.Unrestricted()
	for _, row := range rows {
		if unrestricted {
			if count, head, ok := collectionCachedMembership(row); ok {
				if scope.visible != nil && row.LibraryID != nil && !scope.visible[*row.LibraryID] {
					list = append(list, resolved{row: row})
				} else {
					list = append(list, resolved{row: row, count: count, head: head})
					for _, id := range head {
						allHead[id] = true
					}
				}
				continue
			}
		}
		items, err := a.collectionResolveItems(ctx, row, scope, collectionQuery{})
		if err != nil {
			return nil, err
		}
		ids := loadedItemIDs(items)
		head := collectionCoverHead(row, ids, 3)
		list = append(list, resolved{row: row, count: len(ids), head: head})
		for _, id := range head {
			allHead[id] = true
		}
	}
	factIDs := make([]int64, 0, len(allHead))
	for id := range allHead {
		factIDs = append(factIDs, id)
	}
	sort.Slice(factIDs, func(i, j int) bool { return factIDs[i] < factIDs[j] })
	facts, err := a.collectionPosterFacts(ctx, factIDs)
	if err != nil {
		return nil, err
	}
	views := make([]collectionView, 0, len(list))
	for _, r := range list {
		row := r.row
		covers := make([]collectionCoverView, 0, len(r.head))
		for _, id := range r.head {
			if fact, ok := facts[id]; ok {
				covers = append(covers, fact)
			}
		}
		manageable := collectionManageable(row, scope.memberID)
		rules := collectionEffectiveRules(row)
		views = append(views, collectionView{
			ID:          row.ID,
			Name:        collectionDisplayName(row, locale),
			LibraryID:   row.LibraryID,
			Rules:       rules,
			Sort:        row.Sort,
			Visibility:  row.Visibility,
			Builtin:     row.Builtin,
			Editable:    (row.Builtin == nil || *row.Builtin == "") && manageable,
			Manageable:  manageable,
			RuleDriven:  len(rules) > 0,
			ItemCount:   r.count,
			CoverItemID: row.CoverItemID,
			Covers:      covers,
			Kind:        collectionKind(row),
			Hidden:      row.Hidden,
			Position:    row.Position,
		})
	}
	return views, nil
}

func (a *App) collectionViewOne(ctx context.Context, row *collectionRow, scope *collectionScope, locale string) (*collectionView, error) {
	views, err := a.collectionViews(ctx, []*collectionRow{row}, scope, locale)
	if err != nil {
		return nil, err
	}
	if len(views) == 0 {
		return nil, nil
	}
	return &views[0], nil
}

func (a *App) collectionRefreshCache(ctx context.Context, row *collectionRow) error {
	if !collectionIsContent(row) {
		row.MemberCountCache = nil
		row.CoverHeadCache = nil
		return nil
	}
	items, err := a.collectionResolveItems(ctx, row, &collectionScope{}, collectionQuery{})
	if err != nil {
		return err
	}
	ids := loadedItemIDs(items)
	count := len(ids)
	row.MemberCountCache = &count
	head := collectionCoverHead(row, ids, 3)
	raw, err := json.Marshal(head)
	if err != nil {
		return err
	}
	s := string(raw)
	row.CoverHeadCache = &s
	return nil
}

func (a *App) collectionUpdateRow(ctx context.Context, row *collectionRow) error {
	rulesRaw, err := json.Marshal(row.Rules)
	if err != nil {
		return err
	}
	if row.Rules == nil {
		rulesRaw = []byte("[]")
	}
	now := settings.FormatDBTime(time.Now().UTC())
	var memberCount any
	if row.MemberCountCache != nil {
		memberCount = *row.MemberCountCache
	}
	var coverHead any
	if row.CoverHeadCache != nil {
		coverHead = *row.CoverHeadCache
	}
	_, err = a.DB.SQL.ExecContext(ctx, `
UPDATE collection SET name = ?, rules = ?, sort = ?, visibility = ?, member_id = ?, hidden = ?,
  member_count_cache = ?, cover_head_cache = ?, created_by_member_id = ?, updated_at = ?
WHERE id = ?`,
		row.Name, string(rulesRaw), row.Sort, row.Visibility, row.MemberID, boolInt(row.Hidden),
		memberCount, coverHead, row.CreatedByMemberID, now, row.ID)
	return err
}

func collectionParseIntQuery(r *http.Request, key string, min, max *int) (*int, []map[string]any) {
	vals, present := r.URL.Query()[key]
	if !present || len(vals) == 0 {
		return nil, nil
	}
	raw := vals[0]
	n, err := strconv.Atoi(raw)
	if err != nil {
		return nil, []map[string]any{detail("int_parsing", []string{"query", key}, "Input should be a valid integer, unable to parse string as an integer", raw)}
	}
	if min != nil && n < *min {
		return nil, []map[string]any{detail("greater_than_equal", []string{"query", key}, fmt.Sprintf("Input should be greater than or equal to %d", *min), raw)}
	}
	if max != nil && n > *max {
		return nil, []map[string]any{detail("less_than_equal", []string{"query", key}, fmt.Sprintf("Input should be less than or equal to %d", *max), raw)}
	}
	return &n, nil
}

const collectionSortMessage = "Input should be 'title', 'added_at', 'release_date', 'rating', 'runtime', 'size', 'last_played' or 'random'"

func collectionParseListQuery(r *http.Request) (collectionQuery, []map[string]any) {
	var q collectionQuery
	var details []map[string]any
	vals, present := r.URL.Query()["sort"]
	if present && len(vals) > 0 {
		raw := vals[0]
		switch raw {
		case "title", "added_at", "release_date", "rating", "runtime", "size", "last_played", "random":
			q.sortKey = raw
		default:
			details = append(details, detail("literal_error", []string{"query", "sort"}, collectionSortMessage, raw))
		}
	}
	vals, present = r.URL.Query()["order"]
	if present && len(vals) > 0 {
		raw := vals[0]
		if raw != "asc" && raw != "desc" {
			details = append(details, detail("literal_error", []string{"query", "order"}, "Input should be 'asc' or 'desc'", raw))
		} else {
			q.order = raw
		}
	}
	return q, details
}

// --- payload parsing ---

type collectionPayload struct {
	Name       *string
	LibraryID  *int64
	Rules      []any
	RulesSet   bool
	Sort       *string
	Visibility *string
	Hidden     *bool
	ItemIDs    []int64
	ItemIDsSet bool
	Snapshot   bool
}

func parseCollectionPayload(obj map[string]any) (collectionPayload, []map[string]any) {
	var p collectionPayload
	var details []map[string]any
	if v, present := obj["name"]; present && v != nil {
		if s, ok := v.(string); ok {
			p.Name = &s
		} else {
			details = append(details, detail("string_type", []string{"body", "name"}, "Input should be a valid string", v))
		}
	}
	if v, present := obj["library_id"]; present && v != nil {
		if n, ok := jsonArgInt64(map[string]any{"v": v}, "v"); ok {
			p.LibraryID = &n
		} else {
			details = append(details, detail("int_parsing", []string{"body", "library_id"}, "Input should be a valid integer, unable to parse string as an integer", v))
		}
	}
	if v, present := obj["rules"]; present && v != nil {
		arr, ok := v.([]any)
		if !ok {
			details = append(details, detail("list_type", []string{"body", "rules"}, "Input should be a valid list", v))
		} else {
			p.Rules = arr
			p.RulesSet = true
		}
	}
	if v, present := obj["sort"]; present && v != nil {
		if s, ok := v.(string); ok {
			p.Sort = &s
		} else {
			details = append(details, detail("string_type", []string{"body", "sort"}, "Input should be a valid string", v))
		}
	}
	if v, present := obj["visibility"]; present && v != nil {
		if s, ok := v.(string); ok {
			if s != "household" && s != "private" {
				details = append(details, detail("literal_error", []string{"body", "visibility"}, "Input should be 'household' or 'private'", s))
			} else {
				p.Visibility = &s
			}
		} else {
			details = append(details, detail("string_type", []string{"body", "visibility"}, "Input should be a valid string", v))
		}
	}
	if b, ok := parseOptionalBool(obj, "hidden", &details); ok {
		p.Hidden = &b
	}
	if v, present := obj["item_ids"]; present && v != nil {
		ids, ok := parseOptionalIntList(obj, "item_ids", &details)
		if ok {
			p.ItemIDs = ids
			p.ItemIDsSet = true
		}
	}
	if b, ok := parseOptionalBool(obj, "snapshot", &details); ok {
		p.Snapshot = b
	}
	return p, details
}

func parseCollectionItemsPayload(obj map[string]any) ([]int64, []map[string]any) {
	var details []map[string]any
	ids, _ := parseOptionalIntList(obj, "media_item_ids", &details)
	if ids == nil {
		ids = []int64{}
	}
	return ids, details
}

func collectionPathID(w http.ResponseWriter, r *http.Request, locale, name string) (int64, bool) {
	raw := chi.URLParam(r, name)
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", name}, "Input should be a valid integer, unable to parse string as an integer", raw)})
		return 0, false
	}
	return id, true
}

func (a *App) collectionLoadForWrite(w http.ResponseWriter, r *http.Request, locale string, scope *collectionScope, id int64, needManageable, needManual bool) (*collectionRow, bool) {
	row, err := a.loadCollectionRow(r.Context(), id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	if row == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.collections.missing", nil))
		return nil, false
	}
	if err := collectionGuardVisible(row, scope); err != nil {
		writeAppError(w, r, locale, err)
		return nil, false
	}
	if needManageable {
		if err := collectionGuardManageable(row, scope.memberID); err != nil {
			writeAppError(w, r, locale, err)
			return nil, false
		}
	}
	if needManual {
		if err := collectionGuardManual(row); err != nil {
			writeAppError(w, r, locale, err)
			return nil, false
		}
	}
	return row, true
}

// --- handlers ---

func (a *App) handleCollectionList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var details []map[string]any
	var libraryID *int64
	if vals, present := r.URL.Query()["library_id"]; present && len(vals) > 0 {
		raw := vals[0]
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "library_id"}, "Input should be a valid integer, unable to parse string as an integer", raw))
		} else {
			libraryID = &n
		}
	}
	includeEmpty, okEmpty := queryBool(r, "include_empty", false)
	if !okEmpty {
		details = append(details, detail("bool_parsing", []string{"query", "include_empty"}, "Input should be a valid boolean", r.URL.Query().Get("include_empty")))
	}
	includeHidden, okHidden := queryBool(r, "include_hidden", false)
	if !okHidden {
		details = append(details, detail("bool_parsing", []string{"query", "include_hidden"}, "Input should be a valid boolean", r.URL.Query().Get("include_hidden")))
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	query := `SELECT id FROM collection`
	var where []string
	var args []any
	if libraryID != nil {
		where = append(where, `library_id = ?`)
		args = append(args, *libraryID)
	}
	if !includeHidden {
		where = append(where, `hidden = 0`)
	}
	if len(where) > 0 {
		query += ` WHERE ` + strings.Join(where, ` AND `)
	}
	query += ` ORDER BY position, id`
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	var list []*collectionRow
	for _, id := range ids {
		row, err := a.loadCollectionRow(ctx, id)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if row == nil {
			continue
		}
		if row.Visibility == "private" && row.MemberID != scope.memberID {
			continue
		}
		if scope.visible != nil && row.LibraryID != nil && !scope.visible[*row.LibraryID] {
			continue
		}
		list = append(list, row)
	}
	views, err := a.collectionViews(ctx, list, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if !includeEmpty {
		filtered := views[:0]
		for _, v := range views {
			if v.ItemCount > 0 {
				filtered = append(filtered, v)
			}
		}
		views = filtered
	}
	writeOK(w, views, "success")
}

func (a *App) handleCollectionCreate(w http.ResponseWriter, r *http.Request) {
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
	payload, details := parseCollectionPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if payload.Name == nil || *payload.Name == "" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.collections.nameRequired", nil))
		return
	}
	if payload.LibraryID == nil && len(payload.ItemIDs) == 0 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.collections.ruleLibraryRequired", nil))
		return
	}
	if payload.LibraryID != nil && scope.visible != nil && !scope.visible[*payload.LibraryID] {
		writeAppError(w, r, locale, apperr.NotFound("errors.collections.libraryMissing", nil))
		return
	}
	visibility := "household"
	if payload.Visibility != nil {
		visibility = *payload.Visibility
	}
	sortKey := "title"
	if payload.Sort != nil && *payload.Sort != "" {
		sortKey = *payload.Sort
	}
	rules := payload.Rules
	if rules == nil {
		rules = []any{}
	}
	memberID := scope.memberID
	rowMemberID := int64(0)
	if visibility == "private" {
		rowMemberID = memberID
	}
	rulesRaw, err := json.Marshal(rules)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	now := settings.FormatDBTime(time.Now().UTC())
	var libArg any
	if payload.LibraryID != nil {
		libArg = *payload.LibraryID
	}
	res, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO collection (name, library_id, rules, sort, visibility, member_id, position, hidden, created_at, updated_at, created_by_member_id)
VALUES (?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?)`,
		*payload.Name, libArg, string(rulesRaw), sortKey, visibility, rowMemberID, now, now, memberID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	id, err := res.LastInsertId()
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, err := a.loadCollectionRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	itemIDs := append([]int64{}, payload.ItemIDs...)
	if payload.Snapshot && len(row.Rules) > 0 {
		items, err := a.collectionResolveItems(ctx, row, scope, collectionQuery{})
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		itemIDs = loadedItemIDs(items)
		row.Rules = []any{}
	}
	if err := a.collectionReplaceItems(ctx, id, itemIDs); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.collectionRefreshCache(ctx, row); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.collectionUpdateRow(ctx, row); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.collectionViewOne(ctx, row, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) collectionReplaceItems(ctx context.Context, collectionID int64, itemIDs []int64) error {
	if _, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM collection_item WHERE collection_id = ?`, collectionID); err != nil {
		return err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	seen := map[int64]bool{}
	for index, itemID := range itemIDs {
		if seen[itemID] {
			continue
		}
		seen[itemID] = true
		if _, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO collection_item (collection_id, media_item_id, position, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)`, collectionID, itemID, index, now, now); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) handleCollectionGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, false, false)
	if !ok {
		return
	}
	view, err := a.collectionViewOne(ctx, row, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleCollectionUpdate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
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
	payload, details := parseCollectionPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, true, false)
	if !ok {
		return
	}
	if payload.Name != nil && *payload.Name != "" {
		row.Name = *payload.Name
	}
	if payload.Visibility != nil {
		v := *payload.Visibility
		if v == "private" && row.Visibility != "private" && row.CreatedByMemberID != scope.memberID {
			writeAppError(w, r, locale, apperr.Forbidden("errors.collections.makePrivatePermission", nil))
			return
		}
		if v == "household" && row.Visibility == "private" {
			row.CreatedByMemberID = scope.memberID
		}
		row.Visibility = v
		if v == "private" {
			row.MemberID = scope.memberID
		} else {
			row.MemberID = 0
		}
	}
	if payload.Sort != nil && *payload.Sort != "" {
		row.Sort = *payload.Sort
	}
	if payload.Hidden != nil {
		row.Hidden = *payload.Hidden
	}
	builtin := row.Builtin != nil && *row.Builtin != ""
	if payload.RulesSet {
		if builtin {
			writeAppError(w, r, locale, apperr.BadRequest("errors.collections.generatedRules", nil))
			return
		}
		row.Rules = payload.Rules
		if row.Rules == nil {
			row.Rules = []any{}
		}
	}
	if payload.ItemIDsSet && builtin {
		writeAppError(w, r, locale, apperr.BadRequest("errors.collections.builtinMembers", nil))
		return
	}
	if payload.ItemIDsSet {
		if err := a.collectionReplaceItems(ctx, id, payload.ItemIDs); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	if err := a.collectionRefreshCache(ctx, row); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.collectionUpdateRow(ctx, row); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.collectionViewOne(ctx, row, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleCollectionDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, true, false)
	if !ok {
		return
	}
	if row.Builtin != nil && *row.Builtin != "" {
		row.Hidden = true
		if _, err := a.DB.SQL.ExecContext(ctx, `UPDATE collection SET hidden = 1, updated_at = ? WHERE id = ?`,
			settings.FormatDBTime(time.Now().UTC()), id); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		writeOK(w, nil, i18n.T(locale, "library.collections.hidden", map[string]any{"name": collectionDisplayName(row, locale)}))
		return
	}
	if _, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM collection_item WHERE collection_id = ?`, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if _, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM collection WHERE id = ?`, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, nil, "success")
}

func (a *App) handleCollectionItemsList(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	q, details := collectionParseListQuery(r)
	var d []map[string]any
	var limit *int
	if v, errDetails := collectionParseIntQuery(r, "limit", collectionIntPtr(1), collectionIntPtr(200)); errDetails != nil {
		d = append(d, errDetails...)
	} else if v != nil {
		limit = v
	}
	var offsetPtr *int
	if v, errDetails := collectionParseIntQuery(r, "offset", collectionIntPtr(0), nil); errDetails != nil {
		d = append(d, errDetails...)
	} else if v != nil {
		offsetPtr = v
	}
	details = append(details, d...)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	q.limit = limit
	if offsetPtr != nil {
		q.offset = *offsetPtr
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, false, false)
	if !ok {
		return
	}
	items, err := a.collectionResolveItems(ctx, row, scope, q)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views := make([]itemView, 0, len(items))
	for i := range items {
		views = append(views, items[i].view)
	}
	writeOK(w, views, "success")
}

func collectionIntPtr(v int) *int { return &v }

func (a *App) handleCollectionItemsAdd(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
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
	itemIDs, details := parseCollectionItemsPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, true, true)
	if !ok {
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT media_item_id, position FROM collection_item WHERE collection_id = ? ORDER BY position, id`, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	known := map[int64]bool{}
	tail := -1
	for rows.Next() {
		var itemID int64
		var pos int
		if err := rows.Scan(&itemID, &pos); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		known[itemID] = true
		if pos > tail {
			tail = pos
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	now := settings.FormatDBTime(time.Now().UTC())
	added := 0
	for _, itemID := range itemIDs {
		if known[itemID] {
			continue
		}
		tail++
		if _, err := a.DB.SQL.ExecContext(ctx, `
INSERT INTO collection_item (collection_id, media_item_id, position, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)`, id, itemID, tail, now, now); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		known[itemID] = true
		added++
	}
	view, err := a.collectionViewOne(ctx, row, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	name := collectionDisplayName(row, locale)
	message := i18n.T(locale, "library.collections.itemsAlreadyPresent", map[string]any{"name": name})
	if added > 0 {
		message = i18n.T(locale, "library.collections.itemsAdded", map[string]any{"name": name})
	}
	writeOK(w, view, message)
}

func (a *App) handleCollectionItemsRemove(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
	if !ok {
		return
	}
	itemID, ok := collectionPathID(w, r, locale, "media_item_id")
	if !ok {
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, true, true)
	if !ok {
		return
	}
	if _, err := a.DB.SQL.ExecContext(ctx, `DELETE FROM collection_item WHERE collection_id = ? AND media_item_id = ?`, id, itemID); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view, err := a.collectionViewOne(ctx, row, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "library.collections.itemRemoved", map[string]any{"name": collectionDisplayName(row, locale)}))
}

func (a *App) handleCollectionItemsReorder(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := collectionPathID(w, r, locale, "collection_id")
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
	itemIDs, details := parseCollectionItemsPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	scope, err := a.collectionScopeFor(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	row, ok := a.collectionLoadForWrite(w, r, locale, scope, id, true, true)
	if !ok {
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, media_item_id FROM collection_item WHERE collection_id = ? ORDER BY position, id`, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type memberRow struct {
		id     int64
		itemID int64
		used   bool
	}
	var members []*memberRow
	byItem := map[int64]*memberRow{}
	for rows.Next() {
		var m memberRow
		if err := rows.Scan(&m.id, &m.itemID); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		members = append(members, &m)
		byItem[m.itemID] = &m
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = rows.Close()
	now := settings.FormatDBTime(time.Now().UTC())
	pos := 0
	updatePos := func(m *memberRow) error {
		m.used = true
		_, err := a.DB.SQL.ExecContext(ctx, `UPDATE collection_item SET position = ?, updated_at = ? WHERE id = ?`, pos, now, m.id)
		pos++
		return err
	}
	for _, itemID := range itemIDs {
		m, ok := byItem[itemID]
		if !ok || m.used {
			continue
		}
		if err := updatePos(m); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	for _, m := range members {
		if m.used {
			continue
		}
		if err := updatePos(m); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	view, err := a.collectionViewOne(ctx, row, scope, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, i18n.T(locale, "library.collections.orderSaved", nil))
}
