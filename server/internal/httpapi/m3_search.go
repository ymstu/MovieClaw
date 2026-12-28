package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/sites"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// siteSearchBaseURL is a test seam for site search requests.
var siteSearchBaseURL = func(cfg sites.SiteConfig) string {
	if cfg.APIBaseURL != "" {
		return cfg.APIBaseURL
	}
	return cfg.BaseURL
}

// doubanSearchBaseURL is a test seam for Douban title search.
var doubanSearchBaseURL = "https://m.douban.com"

const searchPreferencesNamespace = "search.preferences"

var searchCategoryValues = []string{"movie", "tv", "documentary", "anime", "music", "game", "av", "other"}
var searchBuiltinCategories = []string{"movie", "tv", "documentary", "anime", "music", "game", "other"}
var searchDefaultVisible = map[string]bool{"movie": true, "tv": true, "documentary": true, "anime": true}

const maxSearchPresets = 20

func (a *App) registerSearchRoutes(r chi.Router) {
	r.Get("/api/v1/search/torrents", a.handleSearchTorrents)
	r.Get("/api/v1/search/torrents/stream", a.handleSearchTorrentsStream)
	r.Get("/api/v1/search/presets", a.handleSearchPresetsGet)
	r.Put("/api/v1/search/presets", a.handleSearchPresetsPut)
	r.Post("/api/v1/search/titles", a.handleSearchTitles)
	r.Get("/api/v1/search/history", a.handleSearchHistoryList)
	r.Delete("/api/v1/search/history", a.handleSearchHistoryClear)
	r.Delete("/api/v1/search/history/{history_id}", a.handleSearchHistoryDelete)
	r.Get("/api/v1/search/history/{history_id}/results", a.handleSearchHistoryResults)
	r.Post("/api/v1/libraries/missing-redownloads", a.handleMissingRedownload)
}

func requireSearchCapability(w http.ResponseWriter, r *http.Request, p *auth.Principal) bool {
	if p == nil {
		return false
	}
	if p.IsAdmin {
		return true
	}
	if p.Member != nil && p.Member.AllowSearch {
		return true
	}
	writeAppError(w, r, localeFrom(r), apperr.Forbidden("errors.auth.searchPermission", nil))
	return false
}

func validSearchCategory(v string) bool {
	for _, c := range searchCategoryValues {
		if c == v {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Presets
// ---------------------------------------------------------------------------

func defaultSearchTabs() []map[string]any {
	out := make([]map[string]any, 0, len(searchBuiltinCategories))
	for _, id := range searchBuiltinCategories {
		out = append(out, map[string]any{"type": "category", "id": id, "visible": searchDefaultVisible[id]})
	}
	return out
}

func normalizeSearchTabs(tabs []map[string]any) []map[string]any {
	valid := map[string]bool{}
	for _, c := range searchCategoryValues {
		valid[c] = true
	}
	builtin := map[string]bool{}
	for _, c := range searchBuiltinCategories {
		builtin[c] = true
	}
	out := []map[string]any{}
	seenCats := map[string]bool{}
	seenPresets := map[string]bool{}
	dedup := func(vals []string) []string {
		seen := map[string]bool{}
		res := []string{}
		for _, v := range vals {
			if !seen[v] {
				seen[v] = true
				res = append(res, v)
			}
		}
		return res
	}
	for _, tab := range tabs {
		typ, _ := tab["type"].(string)
		if typ == "category" {
			id, _ := tab["id"].(string)
			if !builtin[id] || seenCats[id] {
				continue
			}
			seenCats[id] = true
			vis, _ := tab["visible"].(bool)
			out = append(out, map[string]any{"type": "category", "id": id, "visible": vis})
		} else if typ == "preset" {
			id, _ := tab["id"].(string)
			if id == "" || seenPresets[id] {
				continue
			}
			seenPresets[id] = true
			name, _ := tab["name"].(string)
			vis, _ := tab["visible"].(bool)
			cats := []string{}
			for _, c := range asStringSlice(tab["categories"]) {
				if valid[c] {
					cats = append(cats, c)
				}
			}
			out = append(out, map[string]any{
				"type": "preset", "id": id, "name": name, "visible": vis,
				"categories": dedup(cats), "site_ids": dedup(asStringSlice(tab["site_ids"])),
				"poster_mode": boolValue(tab["poster_mode"]), "skip_history": boolValue(tab["skip_history"]),
			})
		}
	}
	for _, id := range searchBuiltinCategories {
		if !seenCats[id] {
			out = append(out, map[string]any{"type": "category", "id": id, "visible": searchDefaultVisible[id]})
		}
	}
	return out
}

func boolValue(v any) bool { b, _ := v.(bool); return b }

func asStringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func (a *App) getSearchTabs(ctx context.Context) ([]map[string]any, error) {
	raw, ok, err := a.Store.GetRaw(ctx, searchPreferencesNamespace)
	if err != nil {
		return nil, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return normalizeSearchTabs(defaultSearchTabs()), nil
	}
	var obj struct {
		Tabs []map[string]any `json:"tabs"`
	}
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return normalizeSearchTabs(defaultSearchTabs()), nil
	}
	return normalizeSearchTabs(obj.Tabs), nil
}

func (a *App) saveSearchTabs(ctx context.Context, tabs []map[string]any) ([]map[string]any, error) {
	norm := normalizeSearchTabs(tabs)
	raw, err := pyjson.Compact(map[string]any{"tabs": norm})
	if err != nil {
		return nil, err
	}
	if err := a.Store.SetRaw(ctx, searchPreferencesNamespace, string(raw)); err != nil {
		return nil, err
	}
	return norm, nil
}

func (a *App) handleSearchPresetsGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireSearchCapability(w, r, p) {
		return
	}
	tabs, err := a.getSearchTabs(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"presets": tabs}, "success")
}

func (a *App) handleSearchPresetsPut(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	rawPresets, ok := obj["presets"].([]any)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "presets"}, "Field required", nil)})
		return
	}
	var tabs []map[string]any
	var details []map[string]any
	for i, raw := range rawPresets {
		m, ok := raw.(map[string]any)
		if !ok {
			details = append(details, detail("model_attributes_type", []string{"body", "presets", strconv.Itoa(i)}, "Input should be a valid dictionary or object to extract fields from", raw))
			continue
		}
		typ, _ := m["type"].(string)
		visible := true
		if v, present := m["visible"]; present {
			b, ok := v.(bool)
			if !ok {
				details = append(details, detail("bool_type", []string{"body", "presets", strconv.Itoa(i), "visible"}, "Input should be a valid boolean", v))
				continue
			}
			visible = b
		}
		if typ == "category" {
			id, _ := m["id"].(string)
			if !validSearchCategory(id) {
				details = append(details, detail("enum", []string{"body", "presets", strconv.Itoa(i), "id"}, "Input should be a valid enumeration member", id))
				continue
			}
			tabs = append(tabs, map[string]any{"type": "category", "id": id, "visible": visible})
			continue
		}
		if typ != "preset" {
			details = append(details, detail("union_tag_invalid", []string{"body", "presets", strconv.Itoa(i), "type"}, "Input tag does not match any of the expected tags", typ))
			continue
		}
		id, _ := m["id"].(string)
		if len(id) < 1 || len([]rune(id)) > 64 {
			details = append(details, detail("string_too_short", []string{"body", "presets", strconv.Itoa(i), "id"}, "String should have at least 1 character", id))
			continue
		}
		nameRaw, _ := m["name"].(string)
		if len([]rune(nameRaw)) > 16 {
			details = append(details, detail("string_too_long", []string{"body", "presets", strconv.Itoa(i), "name"}, "String should have at most 16 characters", nameRaw))
			continue
		}
		name := strings.TrimSpace(nameRaw)
		if name == "" {
			details = append(details, detail("value_error", []string{"body", "presets", strconv.Itoa(i), "name"}, i18n.T(locale, "errors.searchInput.categoryNameEmpty", nil), nameRaw))
			continue
		}
		cats := []string{}
		for j, c := range asStringSlice(m["categories"]) {
			if !validSearchCategory(c) {
				details = append(details, detail("enum", []string{"body", "presets", strconv.Itoa(i), "categories", strconv.Itoa(j)}, "Input should be a valid enumeration member", c))
				continue
			}
			cats = append(cats, c)
		}
		pm := false
		if v, present := m["poster_mode"]; present {
			b, ok := v.(bool)
			if !ok {
				details = append(details, detail("bool_type", []string{"body", "presets", strconv.Itoa(i), "poster_mode"}, "Input should be a valid boolean", v))
				continue
			}
			pm = b
		}
		sh := false
		if v, present := m["skip_history"]; present {
			b, ok := v.(bool)
			if !ok {
				details = append(details, detail("bool_type", []string{"body", "presets", strconv.Itoa(i), "skip_history"}, "Input should be a valid boolean", v))
				continue
			}
			sh = b
		}
		tabs = append(tabs, map[string]any{
			"type": "preset", "id": id, "name": name, "visible": visible,
			"categories": cats, "site_ids": asStringSlice(m["site_ids"]),
			"poster_mode": pm, "skip_history": sh,
		})
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	// Business validation.
	catSeen := map[string]bool{}
	presetCount := 0
	presetIDs := map[string]bool{}
	nameSet := map[string]bool{}
	presets := []map[string]any{}
	for _, tab := range tabs {
		if tab["type"] == "category" {
			id := tab["id"].(string)
			if catSeen[id] {
				writeAppError(w, r, locale, apperr.BadRequest("errors.search.duplicateOrder", nil))
				return
			}
			catSeen[id] = true
		} else {
			presetCount++
			id := tab["id"].(string)
			if presetIDs[id] {
				writeAppError(w, r, locale, apperr.BadRequest("errors.search.duplicatePresetId", nil))
				return
			}
			presetIDs[id] = true
			name := tab["name"].(string)
			if nameSet[name] {
				writeAppError(w, r, locale, apperr.BadRequest("errors.search.duplicatePresetName", map[string]any{"name": name}))
				return
			}
			nameSet[name] = true
			presets = append(presets, tab)
		}
	}
	if presetCount > maxSearchPresets {
		writeAppError(w, r, locale, apperr.BadRequest("errors.search.presetLimit", map[string]any{"limit": maxSearchPresets}))
		return
	}
	knownSites := map[string]bool{}
	for _, cfg := range sites.List() {
		knownSites[cfg.SiteID] = true
	}
	for _, preset := range presets {
		var unknown []string
		for _, sid := range asStringSlice(preset["site_ids"]) {
			if !knownSites[sid] {
				unknown = append(unknown, sid)
			}
		}
		if len(unknown) > 0 {
			writeAppError(w, r, locale, apperr.BadRequest("errors.search.presetSitesMissing", map[string]any{
				"name": preset["name"], "sites": strings.Join(unknown, "、"),
			}))
			return
		}
	}
	saved, err := a.saveSearchTabs(ctx, tabs)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"presets": saved}, i18n.T(locale, "search.presets.saved", nil))
}

// ---------------------------------------------------------------------------
// Search history
// ---------------------------------------------------------------------------

func searchHistoryOwner(p *auth.Principal) int64 {
	if p == nil {
		return 0
	}
	return p.OwnerID()
}

func snapshotList(values []string) *string {
	if len(values) == 0 {
		return nil
	}
	seen := map[string]bool{}
	uniq := []string{}
	for _, v := range values {
		if !seen[v] {
			seen[v] = true
			uniq = append(uniq, v)
		}
	}
	sort.Strings(uniq)
	raw, _ := pyjson.Compact(uniq)
	s := string(raw)
	return &s
}

func parseSnapshotList(v sql.NullString) []string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return []string{}
	}
	var out []string
	if err := json.Unmarshal([]byte(v.String), &out); err != nil || out == nil {
		return []string{}
	}
	return out
}

func (a *App) recordSearchHistory(ctx context.Context, keyword string, label, labelKey *string, categories, siteIDs, also []string, posterMode bool, vertical string, memberID int64) (int64, error) {
	keyword = strings.TrimSpace(keyword)
	if keyword == "" {
		return 0, nil
	}
	now := m3Now()
	var labelVal any
	if label != nil && *label != "" {
		labelVal = *label
	}
	var labelKeyVal any
	if labelKey != nil && *labelKey != "" {
		labelKeyVal = *labelKey
	}
	var catJSON, siteJSON, alsoJSON any
	if s := snapshotList(categories); s != nil {
		catJSON = *s
	}
	if s := snapshotList(siteIDs); s != nil {
		siteJSON = *s
	}
	if len(also) > 0 {
		raw, _ := pyjson.Compact(also)
		alsoJSON = string(raw)
	}
	var id int64
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT id FROM search_history
		WHERE member_id = ? AND keyword = ? AND vertical = ?
		AND categories_json IS ? AND site_ids_json IS ? AND also_keywords_json IS ?`,
		memberID, keyword, vertical, catJSON, siteJSON, alsoJSON).Scan(&id)
	if err == nil {
		_, err = a.DB.SQL.ExecContext(ctx, `UPDATE search_history SET search_count = search_count + 1,
			label = ?, label_key = ?, poster_mode = ?, updated_at = ? WHERE id = ?`,
			labelVal, labelKeyVal, boolToInt(posterMode), now, id)
		if err != nil {
			return 0, err
		}
	} else if errors.Is(err, sql.ErrNoRows) {
		res, ierr := a.DB.SQL.ExecContext(ctx, `INSERT INTO search_history
			(created_at, updated_at, member_id, keyword, vertical, label, label_key, categories_json, site_ids_json, also_keywords_json, search_count, poster_mode)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			now, now, memberID, keyword, vertical, labelVal, labelKeyVal, catJSON, siteJSON, alsoJSON, 1, boolToInt(posterMode))
		if ierr != nil {
			return 0, ierr
		}
		id, _ = res.LastInsertId()
	} else {
		return 0, err
	}
	// Keep the newest 50 per member.
	_, _ = a.DB.SQL.ExecContext(ctx, `DELETE FROM search_history WHERE member_id = ? AND id NOT IN (
		SELECT id FROM search_history WHERE member_id = ? ORDER BY updated_at DESC, id DESC LIMIT 50)`, memberID, memberID)
	return id, nil
}

func (a *App) saveSearchSnapshot(ctx context.Context, historyID int64, snapshot any) {
	if historyID == 0 {
		return
	}
	raw, err := pyjson.Compact(snapshot)
	if err != nil {
		return
	}
	_, _ = a.DB.SQL.ExecContext(ctx, "UPDATE search_history SET snapshot_json = ?, snapshot_at = ? WHERE id = ?",
		string(raw), m3Now(), historyID)
}

type searchHistoryRow struct {
	ID           int64
	MemberID     int64
	Keyword      string
	Vertical     string
	Label        sql.NullString
	LabelKey     sql.NullString
	Categories   sql.NullString
	SiteIDs      sql.NullString
	AlsoKeywords sql.NullString
	SearchCount  int
	PosterMode   int
	SnapshotJSON sql.NullString
	SnapshotAt   sql.NullString
	UpdatedAt    string
}

func scanSearchHistoryRow(scanner interface{ Scan(...any) error }) (*searchHistoryRow, error) {
	var row searchHistoryRow
	err := scanner.Scan(&row.ID, &row.MemberID, &row.Keyword, &row.Vertical, &row.Label, &row.LabelKey, &row.Categories,
		&row.SiteIDs, &row.AlsoKeywords, &row.SearchCount, &row.PosterMode, &row.SnapshotJSON, &row.SnapshotAt, &row.UpdatedAt)
	if err != nil {
		return nil, err
	}
	return &row, nil
}

const searchHistoryColumns = `id, member_id, keyword, vertical, label, label_key, categories_json, site_ids_json, also_keywords_json, search_count, poster_mode, snapshot_json, snapshot_at, updated_at`

func searchStoredLabel(locale string, label, labelKey sql.NullString) any {
	if labelKey.Valid && labelKey.String != "" {
		tr := i18n.T(locale, labelKey.String, nil)
		if tr != labelKey.String {
			return tr
		}
	}
	if label.Valid && label.String != "" {
		return label.String
	}
	return nil
}

func searchHistoryItemView(locale string, row *searchHistoryRow) map[string]any {
	vertical := "torrents"
	if row.Vertical == "media" {
		vertical = "titles"
	}
	var also any
	if row.AlsoKeywords.Valid && row.AlsoKeywords.String != "" {
		var arr []string
		if json.Unmarshal([]byte(row.AlsoKeywords.String), &arr) == nil && arr != nil {
			also = arr
		}
	}
	var labelKey any
	if row.LabelKey.Valid && row.LabelKey.String != "" {
		labelKey = row.LabelKey.String
	}
	return map[string]any{
		"id":               row.ID,
		"keyword":          row.Keyword,
		"also_keywords":    also,
		"vertical":         vertical,
		"label_key":        labelKey,
		"label":            searchStoredLabel(locale, row.Label, row.LabelKey),
		"categories":       parseSnapshotList(row.Categories),
		"site_ids":         parseSnapshotList(row.SiteIDs),
		"poster_mode":      row.PosterMode != 0,
		"search_count":     row.SearchCount,
		"last_searched_at": m3APITime(row.UpdatedAt),
		"has_snapshot":     row.SnapshotJSON.Valid && strings.TrimSpace(row.SnapshotJSON.String) != "",
	}
}

func parseVerticalParam(r *http.Request) (string, bool) {
	raw := strings.TrimSpace(r.URL.Query().Get("vertical"))
	if raw == "" {
		return "", true
	}
	switch raw {
	case "titles":
		return "media", true
	case "torrents":
		return "torrent", true
	}
	return "", false
}

func (a *App) handleSearchHistoryList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	limit := 10
	if raw := r.URL.Query().Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "limit"}, "Input should be a valid integer", raw)})
			return
		}
		if n < 1 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 1", raw)})
			return
		}
		if n > 50 {
			validationError(w, r, locale, []map[string]any{detail("less_than_equal", []string{"query", "limit"}, "Input should be less than or equal to 50", raw)})
			return
		}
		limit = n
	}
	vertical, ok := parseVerticalParam(r)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("enum", []string{"query", "vertical"}, "Input should be 'titles' or 'torrents'", r.URL.Query().Get("vertical"))})
		return
	}
	owner := searchHistoryOwner(p)
	groupCond := "member_id = ?"
	groupArgs := []any{owner}
	if vertical != "" {
		groupCond += " AND vertical = ?"
		groupArgs = append(groupArgs, vertical)
	}
	query := fmt.Sprintf(`SELECT h.%s FROM search_history h
		JOIN (SELECT lower(trim(keyword)) AS keyword_key, MAX(updated_at) AS group_updated_at
			FROM search_history WHERE %s GROUP BY lower(trim(keyword))
			ORDER BY MAX(updated_at) DESC LIMIT ?) g
		ON lower(trim(h.keyword)) = g.keyword_key
		WHERE h.member_id = ?`, strings.ReplaceAll(searchHistoryColumns, ", ", ", h."), groupCond)
	args := append([]any{}, groupArgs...)
	args = append(args, limit)
	args = append(args, owner)
	if vertical != "" {
		query += " AND h.vertical = ?"
		args = append(args, vertical)
	}
	query += " ORDER BY g.group_updated_at DESC, h.updated_at DESC, h.id DESC"
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()
	items := []map[string]any{}
	for rows.Next() {
		row, err := scanSearchHistoryRow(rows)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		items = append(items, searchHistoryItemView(locale, row))
	}
	writeOK(w, items, "success")
}

func (a *App) loadSearchHistoryRow(ctx context.Context, id int64) (*searchHistoryRow, error) {
	row, err := scanSearchHistoryRow(a.DB.SQL.QueryRowContext(ctx,
		"SELECT "+searchHistoryColumns+" FROM search_history WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return row, err
}

func (a *App) handleSearchHistoryResults(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := int64Param(chi.URLParam(r, "history_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.search.historyMissing", nil))
		return
	}
	row, err := a.loadSearchHistoryRow(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if row == nil || row.Vertical == "" || row.MemberID != searchHistoryOwner(p) {
		writeAppError(w, r, locale, apperr.NotFound("errors.search.historyMissing", nil))
		return
	}
	if !row.SnapshotJSON.Valid || strings.TrimSpace(row.SnapshotJSON.String) == "" {
		writeAppError(w, r, locale, apperr.NotFound("errors.search.historySnapshotMissing", nil))
		return
	}
	var snap map[string]any
	if err := json.Unmarshal([]byte(row.SnapshotJSON.String), &snap); err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.search.historySnapshotMissing", nil))
		return
	}
	var also any
	if row.AlsoKeywords.Valid && row.AlsoKeywords.String != "" {
		var arr []string
		if json.Unmarshal([]byte(row.AlsoKeywords.String), &arr) == nil && arr != nil {
			also = arr
		}
	}
	var labelKey any
	if row.LabelKey.Valid && row.LabelKey.String != "" {
		labelKey = row.LabelKey.String
	}
	items, _ := snap["items"].([]any)
	if items == nil {
		items = []any{}
	}
	total := intValue(snap["total"])
	snapshotAt := m3APITimePtr(row.SnapshotAt)
	if row.Vertical == "torrent" {
		if !requireSearchCapability(w, r, p) {
			return
		}
		sitesArr, _ := snap["sites"].([]any)
		if sitesArr == nil {
			sitesArr = []any{}
		}
		var elapsed any
		if v, ok := snap["elapsed_ms"]; ok {
			elapsed = v
		}
		writeOK(w, map[string]any{
			"vertical": "torrents", "history_id": row.ID, "keyword": row.Keyword,
			"also_keywords": also, "label_key": labelKey, "label": searchStoredLabel(locale, row.Label, row.LabelKey),
			"categories": parseSnapshotList(row.Categories), "site_ids": parseSnapshotList(row.SiteIDs),
			"snapshot_at": snapshotAt, "total": total, "elapsed_ms": elapsed,
			"items": items, "sites": sitesArr,
		}, "success")
		return
	}
	if row.Vertical == "media" {
		if !requireSubscribeCapability(w, r, p) {
			return
		}
		writeOK(w, map[string]any{
			"vertical": "titles", "history_id": row.ID, "keyword": row.Keyword,
			"snapshot_at": snapshotAt, "total": total, "items": items,
		}, "success")
		return
	}
	writeAppError(w, r, locale, apperr.NotFound("errors.search.historyKindUnsupported", nil))
}

func (a *App) handleSearchHistoryDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	id, ok := int64Param(chi.URLParam(r, "history_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.search.historyMissing", nil))
		return
	}
	res, err := a.DB.SQL.ExecContext(ctx, "DELETE FROM search_history WHERE id = ? AND member_id = ?", id, searchHistoryOwner(p))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.search.historyMissing", nil))
		return
	}
	writeOK(w, nil, i18n.T(locale, "search.presets.deleted", nil))
}

func (a *App) handleSearchHistoryClear(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	vertical, ok := parseVerticalParam(r)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("enum", []string{"query", "vertical"}, "Input should be 'titles' or 'torrents'", r.URL.Query().Get("vertical"))})
		return
	}
	query := "DELETE FROM search_history WHERE member_id = ?"
	args := []any{searchHistoryOwner(p)}
	if vertical != "" {
		query += " AND vertical = ?"
		args = append(args, vertical)
	}
	res, err := a.DB.SQL.ExecContext(ctx, query, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	n, _ := res.RowsAffected()
	writeOK(w, nil, i18n.T(locale, "search.history.cleared", map[string]any{"count": n}))
}

// ---------------------------------------------------------------------------
// Site search
// ---------------------------------------------------------------------------

func (a *App) fetchSiteSearch(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int) ([]map[string]any, *bool, error) {
	hasKeyword := false
	for _, keyword := range keywords {
		if strings.TrimSpace(keyword) != "" {
			hasKeyword = true
			break
		}
	}
	if !hasKeyword {
		return []map[string]any{}, nil, nil
	}
	switch cfg.SiteID {
	case "btbtla":
		return a.fetchBtbtlaSearch(ctx, cfg, keywords, page)
	case "uhdc":
		return a.fetchUhdcSearch(ctx, cfg, keywords, page)
	default:
		return nil, nil, fmt.Errorf("unsupported site: %s", cfg.SiteID)
	}
}

func (a *App) siteHTTPDo(ctx context.Context, cfg sites.SiteConfig, method, rawURL string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", btBrowserUserAgent)
	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9,en;q=0.8")
	req.Header.Set("Referer", strings.TrimRight(cfg.BaseURL, "/")+"/")
	client := a.btSiteHTTPClient(ctx, cfg, 25*time.Second, true)
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return data, nil
}

func btSearchItem(cfg sites.SiteConfig, id, title, subtitle, sizeText string, sizeBytes int64, uploadTime, poster, detailURL, downloadURL any) map[string]any {
	if sizeBytes == 0 && sizeText != "" {
		sizeBytes = parseSizeText(sizeText)
	}
	return map[string]any{
		"torrent_id": id, "title": title, "subtitle": subtitle,
		"category": nil, "site_category_id": nil, "site_category_name": nil,
		"size": sizeText, "size_bytes": sizeBytes,
		"seeders": int64(0), "leechers": int64(0), "snatched": int64(0),
		"upload_time": uploadTime, "uploader": "", "poster_url": poster, "image_urls": []string{},
		"free": false, "free_deadline": nil, "download_volume_factor": 1.0, "upload_volume_factor": 1.0,
		"hit_and_run": nil, "detail_url": detailURL, "download_url": downloadURL,
		"site_id": cfg.SiteID, "site_name": cfg.DisplayName, "attrs": siteSearchAttrs(btFormatLabels(title)),
	}
}

var (
	btModuleItemRe  = regexp.MustCompile(`(?i)<div[^>]*class="(?:[^"]*\s)?module-item(?:\s[^"]*)?"[^>]*>`)
	btDetailHrefRe  = regexp.MustCompile(`href="/detail/(\d+)\.html"`)
	btSizeBracketRe = regexp.MustCompile(`\[([0-9]+(?:\.[0-9]+)?\s*[KMGT]?B)\]`)
	btSizeTextRe    = regexp.MustCompile(`[0-9]+(?:\.[0-9]+)?\s*[KMGT]?B`)
	btTdownHrefRe   = regexp.MustCompile(`/tdown/(\d+)\.html`)
	btTitleAnchorRe = regexp.MustCompile(`(?is)<a[^>]*class="[^"]*module-item-title[^"]*"[^>]*>(.*?)</a>`)
	btImgTagRe      = regexp.MustCompile(`(?is)<img[^>]*>`)
	btCaptionRe     = regexp.MustCompile(`(?is)<div[^>]*class="[^"]*module-item-caption[^"]*"[^>]*>(.*?)</div>`)
	btYearRe        = regexp.MustCompile(`(?:19|20)\d{2}`)

	magnetLinkRe = regexp.MustCompile(`magnet:\?[^"'\s<>]+`)
)

const (
	btbtlaMaxWorks       = 16
	btbtlaMaxRowsPerWork = 300
	btbtlaMaxItems       = 300
)

type btbtlaWork struct {
	id, title, poster string
	year              int
}

func parseBtbtlaWorks(doc string) []btbtlaWork {
	locs := btModuleItemRe.FindAllStringIndex(doc, -1)
	works := make([]btbtlaWork, 0, len(locs))
	for i, loc := range locs {
		end := len(doc)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		block := doc[loc[0]:end]
		hm := btDetailHrefRe.FindStringSubmatch(block)
		if len(hm) < 2 {
			continue
		}
		title := ""
		if am := htmlARe.FindStringSubmatch(block); len(am) > 2 {
			title = htmlAttr(am[1], "title")
		}
		if strings.TrimSpace(title) == "" {
			if m := btTitleAnchorRe.FindStringSubmatch(block); len(m) > 1 {
				title = stripHTMLTight(m[1])
			}
		}
		poster := ""
		if im := btImgTagRe.FindString(block); im != "" {
			attrs := strings.TrimSuffix(strings.TrimPrefix(im, "<img"), ">")
			poster = htmlAttr(attrs, "data-src")
			if poster == "" {
				poster = htmlAttr(attrs, "src")
			}
		}
		year := 0
		if cm := btCaptionRe.FindStringSubmatch(block); len(cm) > 1 {
			if ym := btYearRe.FindString(cm[1]); ym != "" {
				year, _ = strconv.Atoi(ym)
			}
		}
		works = append(works, btbtlaWork{
			id: hm[1], title: strings.TrimSpace(html.UnescapeString(title)), poster: poster, year: year,
		})
	}
	return works
}

func btbtlaTitleScore(title, keyword string) int {
	nt := normalizeSearchKey(title)
	nq := normalizeSearchKey(keyword)
	if nt == "" || nq == "" {
		return 0
	}
	switch {
	case nt == nq:
		return 100
	case strings.HasPrefix(nt, nq):
		return 80
	case strings.Contains(nt, nq):
		return 60
	case strings.Contains(nq, nt):
		return 40
	default:
		return 0
	}
}

func hasNonASCII(s string) bool {
	for _, r := range s {
		if r > 127 {
			return true
		}
	}
	return false
}

func (a *App) fetchBtbtlaSearch(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int) ([]map[string]any, *bool, error) {
	return a.fetchBtbtlaSearchWith(ctx, cfg, keywords, page, false)
}

func (a *App) fetchBtbtlaPanelSearch(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int) ([]map[string]any, *bool, error) {
	return a.fetchBtbtlaSearchWith(ctx, cfg, keywords, page, true)
}

func (a *App) fetchBtbtlaSearchWith(ctx context.Context, cfg sites.SiteConfig, keywords []string, page int, exactOnly bool) ([]map[string]any, *bool, error) {
	f := false
	if page > 1 {
		return []map[string]any{}, &f, nil
	}
	base := strings.TrimRight(siteSearchBaseURL(cfg), "/")
	type rankedWork struct {
		work  btbtlaWork
		score int
		order int
		exact bool
	}
	byID := map[string]*rankedWork{}
	order := 0
	anyOK := false
	lastErr := ""
	terms := make([]string, 0, len(keywords))
	for _, keyword := range keywords {
		if keyword = strings.TrimSpace(keyword); keyword != "" {
			terms = append(terms, keyword)
		}
	}
	type keywordSearch struct {
		data []byte
		err  error
	}
	searches := make([]keywordSearch, len(terms))
	var searchWG sync.WaitGroup
	for i, keyword := range terms {
		searchWG.Add(1)
		go func(idx int, kw string) {
			defer searchWG.Done()
			rawURL := base + "/search/" + url.PathEscape(kw) + "/"
			data, err := a.siteHTTPDo(ctx, cfg, http.MethodGet, rawURL, nil, "")
			searches[idx] = keywordSearch{data: data, err: err}
		}(i, keyword)
	}
	searchWG.Wait()
	for i, keyword := range terms {
		search := searches[i]
		if search.err != nil {
			if lastErr == "" {
				lastErr = search.err.Error()
			}
			continue
		}
		anyOK = true
		works := parseBtbtlaWorks(string(search.data))
		nonASCII := hasNonASCII(keyword)
		titleMatched := false
		if nonASCII {
			for _, w := range works {
				if btbtlaTitleScore(w.title, keyword) > 0 {
					titleMatched = true
					break
				}
			}
		}
		for _, w := range works {
			score := btbtlaTitleScore(w.title, keyword)
			if score == 0 {
				// The site also indexes aliases and descriptions. When a CJK query has
				// title matches, drop the unrelated site hits; otherwise trust the site.
				if nonASCII && titleMatched {
					continue
				}
				score = 1
			}
			exact := score == 100
			if existing, ok := byID[w.id]; ok {
				existing.score += score
				if exact {
					existing.exact = true
				}
				if existing.work.year == 0 {
					existing.work.year = w.year
				}
				if existing.work.poster == "" {
					existing.work.poster = w.poster
				}
				continue
			}
			byID[w.id] = &rankedWork{work: w, score: score, order: order, exact: exact}
			order++
		}
	}
	if !anyOK {
		if lastErr == "" {
			lastErr = "site request failed"
		}
		return nil, nil, fmt.Errorf("%s", lastErr)
	}
	if len(byID) == 0 {
		return []map[string]any{}, &f, nil
	}
	ranked := make([]*rankedWork, 0, len(byID))
	for _, w := range byID {
		ranked = append(ranked, w)
	}
	if exactOnly {
		hasExact := false
		for _, rw := range ranked {
			if rw.exact {
				hasExact = true
				break
			}
		}
		if hasExact {
			exactWorks := ranked[:0]
			for _, rw := range ranked {
				if rw.exact {
					exactWorks = append(exactWorks, rw)
				}
			}
			ranked = exactWorks
		}
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].score != ranked[j].score {
			return ranked[i].score > ranked[j].score
		}
		if ranked[i].work.year != ranked[j].work.year {
			return ranked[i].work.year > ranked[j].work.year
		}
		return ranked[i].order < ranked[j].order
	})
	if len(ranked) > btbtlaMaxWorks {
		ranked = ranked[:btbtlaMaxWorks]
	}
	results := make([][]map[string]any, len(ranked))
	var wg sync.WaitGroup
	for i, rw := range ranked {
		wg.Add(1)
		go func(idx int, w btbtlaWork) {
			defer wg.Done()
			detailURL := base + "/detail/" + w.id + ".html"
			detailData, derr := a.siteHTTPDo(ctx, cfg, http.MethodGet, detailURL, nil, "")
			if derr != nil {
				return
			}
			detailDoc := string(detailData)
			seen := map[string]bool{}
			var out []map[string]any
			for _, am := range htmlARe.FindAllStringSubmatch(detailDoc, -1) {
				attrs := am[1]
				href := htmlAttr(attrs, "href")
				class := htmlAttr(attrs, "class")
				if !strings.Contains(class, "module-row-text") || !btTdownHrefRe.MatchString(href) {
					continue
				}
				tm := btTdownHrefRe.FindStringSubmatch(href)
				if len(tm) < 2 || seen[tm[1]] {
					continue
				}
				seen[tm[1]] = true
				tdTitle := strings.TrimSpace(html.UnescapeString(htmlAttr(attrs, "title")))
				rowText := stripHTML(am[2])
				sizeText := ""
				if sm := btSizeBracketRe.FindStringSubmatch(rowText); len(sm) > 1 {
					sizeText = strings.TrimSpace(sm[1])
				}
				// The visible row text carries the full release name including
				// episode tags; the anchor title attribute is shortened and drops
				// them, so prefer the visible text.
				title := strings.Join(strings.Fields(btSizeBracketRe.ReplaceAllString(rowText, " ")), " ")
				if title == "" {
					title = tdTitle
				}
				if sizeText == "" {
					sizeText = btSizeTextRe.FindString(tdTitle)
				}
				if title == "" {
					title = w.title
				}
				var poster any
				if w.poster != "" {
					poster = w.poster
				}
				out = append(out, btSearchItem(cfg, tm[1], title, w.title, sizeText, 0, nil, poster, detailURL, base+"/tdown/"+tm[1]+".html"))
				if len(out) >= btbtlaMaxRowsPerWork {
					break
				}
			}
			results[idx] = out
		}(i, rw.work)
	}
	wg.Wait()
	items := []map[string]any{}
	seenTorrent := map[string]bool{}
	for _, group := range results {
		for _, it := range group {
			id, _ := it["torrent_id"].(string)
			if id == "" || seenTorrent[id] {
				continue
			}
			if len(items) >= btbtlaMaxItems {
				return items, &f, nil
			}
			seenTorrent[id] = true
			items = append(items, it)
		}
	}
	return items, &f, nil
}

func (a *App) resolveSiteMagnet(ctx context.Context, cfg sites.SiteConfig, pageURL string) (string, error) {
	if cfg.Framework == "uhdc" {
		return a.resolveUhdcMagnet(ctx, cfg, pageURL)
	}
	data, err := a.siteHTTPDo(ctx, cfg, http.MethodGet, pageURL, nil, "")
	if err != nil {
		return "", err
	}
	return extractSiteMagnet(string(data))
}

func extractSiteMagnet(doc string) (string, error) {
	doc = html.UnescapeString(doc)
	if m := magnetLinkRe.FindString(doc); m != "" {
		return m, nil
	}
	return "", fmt.Errorf("magnet not found")
}
func (a *App) usableSiteIDs(ctx context.Context, p *auth.Principal) (map[string]bool, error) {
	if p == nil || p.IsAdmin || p.Member == nil {
		return nil, nil
	}
	var allSites int
	if err := a.DB.SQL.QueryRowContext(ctx, "SELECT all_sites FROM member WHERE id = ?", p.MemberID).Scan(&allSites); err == nil && allSites != 0 {
		return nil, nil
	}
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT site_id FROM member_site_access WHERE member_id = ?", p.MemberID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]bool{}
	for rows.Next() {
		var sid string
		if err := rows.Scan(&sid); err != nil {
			return nil, err
		}
		out[sid] = true
	}
	return out, nil
}

func normalizeSearchKey(v string) string {
	v = strings.ToLower(strings.TrimSpace(v))
	var b strings.Builder
	for _, r := range v {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r > 127 {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func alsoKeywordsOf(keyword string, raw []string) []string {
	if keyword == "" {
		return nil
	}
	seen := map[string]bool{normalizeSearchKey(keyword): true}
	var picked []string
	for _, r := range raw {
		text := strings.TrimSpace(r)
		key := normalizeSearchKey(text)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		picked = append(picked, text)
		if len(picked) >= 2 {
			break
		}
	}
	if len(picked) == 0 {
		return nil
	}
	return picked
}

func stringOf(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		return fmt.Sprint(t)
	}
}

func int64Value(v any) int64 {
	switch t := v.(type) {
	case int:
		return int64(t)
	case int64:
		return t
	case float64:
		return int64(t)
	case json.Number:
		n, _ := t.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(strings.TrimSpace(t), 10, 64)
		return n
	}
	return 0
}

var (
	htmlARe   = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	htmlTagRe = regexp.MustCompile(`(?s)<[^>]*>`)
)

func htmlAttr(attrs, name string) string {
	re := regexp.MustCompile(`(?i)(?:^|\s)` + regexp.QuoteMeta(name) + `\s*=\s*"([^"]*)"`)
	if m := re.FindStringSubmatch(attrs); len(m) > 1 {
		return html.UnescapeString(m[1])
	}
	re2 := regexp.MustCompile(`(?i)(?:^|\s)` + regexp.QuoteMeta(name) + `\s*=\s*'([^']*)'`)
	if m := re2.FindStringSubmatch(attrs); len(m) > 1 {
		return html.UnescapeString(m[1])
	}
	return ""
}

func stripHTML(s string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, " ")))
}

func stripHTMLTight(s string) string {
	return strings.TrimSpace(html.UnescapeString(htmlTagRe.ReplaceAllString(s, "")))
}

func parseSizeText(s string) int64 {
	s = strings.TrimSpace(strings.ToUpper(s))
	re := regexp.MustCompile(`([0-9]+(?:\.[0-9]+)?)\s*(TB|GB|MB|KB|B)`)
	m := re.FindStringSubmatch(s)
	if len(m) < 3 {
		return 0
	}
	v, _ := strconv.ParseFloat(m[1], 64)
	switch m[2] {
	case "TB":
		v *= 1024 * 1024 * 1024 * 1024
	case "GB":
		v *= 1024 * 1024 * 1024
	case "MB":
		v *= 1024 * 1024
	case "KB":
		v *= 1024
	}
	return int64(v)
}

func siteStatusObj(siteID, siteName string, count int, elapsedMs int64, errMsg string, errKey string, errParams map[string]any, hasMore *bool) map[string]any {
	var errVal, keyVal, paramsVal, moreVal any
	if errMsg != "" {
		errVal = errMsg
	}
	if errKey != "" {
		keyVal = errKey
	}
	if errParams != nil {
		paramsVal = errParams
	}
	if hasMore != nil {
		moreVal = *hasMore
	}
	return map[string]any{
		"site_id": siteID, "site_name": siteName, "count": count,
		"error": errVal, "error_key": keyVal, "error_params": paramsVal,
		"elapsed_ms": elapsedMs, "has_more": moreVal,
	}
}

type searchSiteResult struct {
	SiteID    string
	SiteName  string
	Items     []map[string]any
	Err       string
	ErrKey    string
	ErrParams map[string]any
	ElapsedMs int64
	HasMore   *bool
}

var (
	searchTrailingBracketRe = regexp.MustCompile(`\s*[（(\[【][^()（）\[\]【】]{1,24}[)）\]】]\s*$`)
	searchSeasonSuffixRe    = regexp.MustCompile(`(?i)\s*(?:(?:年番|季番|半年番)\s*\d*|第\s*[0-9一二三四五六七八九十百零〇两]+\s*[-~—至]?\s*[0-9一二三四五六七八九十百零〇两]*\s*[季部期篇卷集话話]|(?:season|s)\s*\d{1,2}|part\s*\d{1,2}|cour\s*\d{1,2}|最终季|完结篇|完結篇)\s*$`)
	searchTrailingSepRe     = regexp.MustCompile(`[\s:：·\-—–_,，、]+$`)
)

// siteSearchFallbackKeywords derives shorter base titles for a retry when the
// exact title has no hits, e.g. "仙逆 年番5" -> "仙逆".
func siteSearchFallbackKeywords(terms []string) []string {
	seen := map[string]bool{}
	for _, term := range terms {
		if key := normalizeSearchKey(term); key != "" {
			seen[key] = true
		}
	}
	var out []string
	add := func(text string) {
		text = strings.TrimSpace(text)
		text = strings.Trim(text, " \t\n\r-—–_:：·,，、")
		key := normalizeSearchKey(text)
		if key == "" || seen[key] {
			return
		}
		seen[key] = true
		out = append(out, text)
	}
	for _, term := range terms {
		original := strings.TrimSpace(term)
		if original == "" {
			continue
		}
		base := original
		for i := 0; i < 3; i++ {
			next := searchTrailingBracketRe.ReplaceAllString(base, "")
			next = searchSeasonSuffixRe.ReplaceAllString(next, "")
			next = searchTrailingSepRe.ReplaceAllString(next, "")
			next = strings.TrimSpace(next)
			if next == base {
				break
			}
			base = next
		}
		if base != "" && base != original {
			add(base)
		}
	}
	return out
}

func (a *App) searchOneSite(ctx context.Context, cfg sites.SiteConfig, keyword string, also []string, page int) searchSiteResult {
	return a.searchOneSiteWith(ctx, cfg, keyword, also, page, a.fetchSiteSearch)
}

type siteSearchFunc func(context.Context, sites.SiteConfig, []string, int) ([]map[string]any, *bool, error)

func (a *App) searchOneSiteWith(ctx context.Context, cfg sites.SiteConfig, keyword string, also []string, page int, fetch siteSearchFunc) searchSiteResult {
	started := time.Now()
	res := searchSiteResult{SiteID: cfg.SiteID, SiteName: cfg.DisplayName}
	terms := []string{keyword}
	if keyword == "" {
		terms = []string{""}
	} else {
		terms = append(terms, also...)
	}
	found, hasMore, err := fetch(ctx, cfg, terms, page)
	if err == nil && len(found) == 0 && page == 1 {
		if fallback := siteSearchFallbackKeywords(terms); len(fallback) > 0 {
			if more, moreHasMore, fallbackErr := fetch(ctx, cfg, fallback, page); fallbackErr == nil {
				found, hasMore = more, moreHasMore
			}
		}
	}
	res.ElapsedMs = time.Since(started).Milliseconds()
	if err != nil {
		res.Err = err.Error()
		if res.Err == "" {
			res.Err = "site request failed"
		}
		res.ErrKey = "errors.siteDiagnostic.network"
		return res
	}
	if found == nil {
		found = []map[string]any{}
	}
	res.Items = found
	res.HasMore = hasMore
	return res
}

type searchParams struct {
	Keyword    string
	Also       []string
	Categories []string
	Sites      []string
	Label      *string
	LabelKey   *string
	LabelText  string
	Page       int
	PosterMode bool
	NoHistory  bool
	IncludePan bool
	Allowed    map[string]bool
}

func (p *searchParams) historyLabel() *string {
	if p.Label != nil && *p.Label != "" {
		return p.Label
	}
	if p.LabelText != "" {
		v := p.LabelText
		return &v
	}
	return p.Label
}

func parseSearchParams(w http.ResponseWriter, r *http.Request, locale string) (*searchParams, bool) {
	q := r.URL.Query()
	p := &searchParams{
		Keyword: strings.TrimSpace(q.Get("keyword")),
		Page:    1,
	}
	p.Also = alsoKeywordsOf(p.Keyword, q["also_keywords"])
	for _, c := range q["categories"] {
		if !validSearchCategory(c) {
			validationError(w, r, locale, []map[string]any{detail("enum", []string{"query", "categories"}, "Input should be a valid enumeration member", c)})
			return nil, false
		}
		p.Categories = append(p.Categories, c)
	}
	p.Sites = append(p.Sites, q["sites"]...)
	if raw := q.Get("label"); raw != "" {
		if len([]rune(raw)) > 32 {
			validationError(w, r, locale, []map[string]any{detail("string_too_long", []string{"query", "label"}, "String should have at most 32 characters", raw)})
			return nil, false
		}
		p.Label = &raw
	}
	if raw, ok := q["label_key"]; ok && len(raw) > 0 && raw[0] != "" {
		if !strings.HasPrefix(raw[0], "search.categories.") {
			validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "label_key"}, "Input should be a valid literal", raw[0])})
			return nil, false
		}
		v := raw[0]
		p.LabelKey = &v
		tr := i18n.T(locale, v, nil)
		if tr != v {
			p.LabelText = tr
		}
	}
	for _, key := range []string{"no_history", "poster_mode", "include_pan"} {
		if raw := q.Get(key); raw != "" {
			switch strings.ToLower(raw) {
			case "true", "1", "yes", "on":
				switch key {
				case "no_history":
					p.NoHistory = true
				case "poster_mode":
					p.PosterMode = true
				default:
					p.IncludePan = true
				}
			case "false", "0", "no", "off":
			default:
				validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", key}, "Input should be a valid boolean", raw)})
				return nil, false
			}
		}
	}
	if raw := q.Get("page"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "page"}, "Input should be a valid integer", raw)})
			return nil, false
		}
		if n < 1 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "page"}, "Input should be greater than or equal to 1", raw)})
			return nil, false
		}
		p.Page = n
	}
	return p, true
}

func (a *App) resolveSearchSites(ctx context.Context, p *searchParams) ([]sites.SiteConfig, error) {
	enabled, err := a.enabledBTSites(ctx)
	if err != nil {
		return nil, err
	}
	requested := map[string]bool{}
	for _, s := range p.Sites {
		requested[s] = true
	}
	var out []sites.SiteConfig
	for _, cfg := range sites.List() {
		if !enabled[cfg.SiteID] {
			continue
		}
		if len(requested) > 0 && !requested[cfg.SiteID] {
			continue
		}
		if p.Allowed != nil && !p.Allowed[cfg.SiteID] {
			continue
		}
		out = append(out, cfg)
	}
	return out, nil
}

func searchResponse(p *searchParams, allItems []map[string]any, statuses []map[string]any) map[string]any {
	if allItems == nil {
		allItems = []map[string]any{}
	}
	if statuses == nil {
		statuses = []map[string]any{}
	}
	var also any
	if len(p.Also) > 0 {
		also = p.Also
	}
	var labelKey any
	if p.LabelKey != nil {
		labelKey = *p.LabelKey
	}
	var label any
	if p.LabelText != "" {
		label = p.LabelText
	} else if p.Label != nil {
		label = *p.Label
	}
	cats := p.Categories
	if cats == nil {
		cats = []string{}
	}
	return map[string]any{
		"keyword": p.Keyword, "also_keywords": also, "label_key": labelKey, "label": label,
		"categories": cats, "total": len(allItems), "items": allItems, "sites": statuses,
	}
}

func (a *App) searchAllSites(ctx context.Context, p *searchParams, cfgs []sites.SiteConfig) ([]map[string]any, []map[string]any, int64) {
	started := time.Now()
	type indexed struct {
		idx int
		res searchSiteResult
	}
	ch := make(chan indexed, len(cfgs))
	for i, cfg := range cfgs {
		go func(idx int, cfg sites.SiteConfig) {
			ch <- indexed{idx: idx, res: a.searchOneSite(ctx, cfg, p.Keyword, p.Also, p.Page)}
		}(i, cfg)
	}
	results := make([]searchSiteResult, len(cfgs))
	for range cfgs {
		r := <-ch
		results[r.idx] = r.res
	}
	allItems := []map[string]any{}
	statuses := make([]map[string]any, 0, len(results))
	for _, r := range results {
		allItems = append(allItems, r.Items...)
		statuses = append(statuses, siteStatusObj(r.SiteID, r.SiteName, len(r.Items), r.ElapsedMs, r.Err, r.ErrKey, r.ErrParams, r.HasMore))
	}
	return allItems, statuses, time.Since(started).Milliseconds()
}

func (a *App) handleSearchTorrents(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireSearchCapability(w, r, p) {
		return
	}
	params, ok := parseSearchParams(w, r, locale)
	if !ok {
		return
	}
	allowed, err := a.usableSiteIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	params.Allowed = allowed
	cfgs, err := a.resolveSearchSites(ctx, params)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	items, statuses, elapsed := a.searchAllSites(ctx, params, cfgs)
	if !params.NoHistory && params.Keyword != "" && params.Page == 1 {
		if hid, herr := a.recordSearchHistory(ctx, params.Keyword, params.historyLabel(), params.LabelKey, params.Categories, params.Sites, params.Also, params.PosterMode, "torrent", searchHistoryOwner(p)); herr == nil && hid != 0 {
			a.saveSearchSnapshot(ctx, hid, map[string]any{
				"total": len(items), "elapsed_ms": elapsed, "items": items, "sites": statuses,
			})
		}
	}
	writeOK(w, searchResponse(params, items, statuses), "success")
}

// ---------------------------------------------------------------------------
// SSE stream
// ---------------------------------------------------------------------------

type searchEvent struct {
	Name string
	Data map[string]any
}

type searchRun struct {
	mu      sync.Mutex
	events  []searchEvent
	done    bool
	waiters map[chan struct{}]bool
	created time.Time
	ended   time.Time
}

func newSearchRun() *searchRun {
	return &searchRun{waiters: map[chan struct{}]bool{}, created: time.Now()}
}

func (r *searchRun) broadcastLocked() {
	for ch := range r.waiters {
		close(ch)
		delete(r.waiters, ch)
	}
}

func (r *searchRun) appendEvent(name string, data map[string]any) {
	r.mu.Lock()
	r.events = append(r.events, searchEvent{Name: name, Data: data})
	r.broadcastLocked()
	r.mu.Unlock()
}

func (r *searchRun) finish() {
	r.mu.Lock()
	r.done = true
	r.ended = time.Now()
	r.broadcastLocked()
	r.mu.Unlock()
}

func (r *searchRun) waitEvents(ctx context.Context, pos int) ([]searchEvent, bool, error) {
	for {
		r.mu.Lock()
		if len(r.events) > pos {
			out := append([]searchEvent(nil), r.events[pos:]...)
			r.mu.Unlock()
			return out, false, nil
		}
		if r.done {
			r.mu.Unlock()
			return nil, true, nil
		}
		ch := make(chan struct{})
		r.waiters[ch] = true
		r.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, false, ctx.Err()
		case <-ch:
		}
	}
}

type searchRunRegistry struct {
	mu   sync.Mutex
	runs map[string]*searchRun
}

var globalSearchRuns = &searchRunRegistry{runs: map[string]*searchRun{}}

func searchRunKey(owner int64, p *searchParams, record bool) string {
	cats := append([]string(nil), p.Categories...)
	sort.Strings(cats)
	siteList := append([]string(nil), p.Sites...)
	sort.Strings(siteList)
	also := append([]string(nil), p.Also...)
	label := ""
	if p.LabelText != "" {
		label = p.LabelText
	} else if p.Label != nil {
		label = *p.Label
	}
	labelKey := ""
	if p.LabelKey != nil {
		labelKey = *p.LabelKey
	}
	var allowed []string
	if p.Allowed != nil {
		for k := range p.Allowed {
			allowed = append(allowed, k)
		}
		sort.Strings(allowed)
	}
	return fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%t|%t|%d|%s", owner, p.Keyword, strings.Join(also, "\x1f"),
		strings.Join(cats, "\x1f"), strings.Join(siteList, "\x1f"), label, labelKey, record, p.IncludePan, p.Page, strings.Join(allowed, ","))
}

func (reg *searchRunRegistry) getOrStart(key string, fresh bool, start func() *searchRun) *searchRun {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	now := time.Now()
	for k, run := range reg.runs {
		run.mu.Lock()
		expired := run.done && now.Sub(run.ended) > 10*time.Minute
		isDone := run.done
		run.mu.Unlock()
		if expired || (now.Sub(run.created) > time.Hour && isDone) {
			delete(reg.runs, k)
		}
	}
	if run, ok := reg.runs[key]; ok {
		run.mu.Lock()
		done := run.done
		run.mu.Unlock()
		if !done || !fresh {
			return run
		}
	}
	run := start()
	reg.runs[key] = run
	return run
}

func (a *App) startSearchRun(ctx context.Context, p *searchParams, cfgs []sites.SiteConfig, owner int64, record bool) *searchRun {
	run := newSearchRun()
	go func() {
		defer run.finish()
		bg := context.Background()
		runCtx, cancel := context.WithTimeout(bg, 2*time.Minute)
		defer cancel()
		var hid int64
		if record && p.Keyword != "" && p.Page == 1 {
			hid, _ = a.recordSearchHistory(runCtx, p.Keyword, p.historyLabel(), p.LabelKey, p.Categories, p.Sites, p.Also, p.PosterMode, "torrent", owner)
		}
		type searchTask struct {
			cfg   sites.SiteConfig
			fetch siteSearchFunc
		}
		tasks := make([]searchTask, 0, len(cfgs))
		for _, cfg := range cfgs {
			fetch := a.fetchSiteSearch
			if p.IncludePan && strings.TrimSpace(p.Keyword) != "" {
				switch cfg.SiteID {
				case "uhdc":
					fetch = a.fetchUhdcPanelSearch
				case "btbtla":
					fetch = a.fetchBtbtlaPanelSearch
				}
			}
			tasks = append(tasks, searchTask{cfg: cfg, fetch: fetch})
		}
		started := time.Now()
		siteList := make([]map[string]any, 0, len(tasks))
		for _, task := range tasks {
			siteList = append(siteList, map[string]any{"site_id": task.cfg.SiteID, "site_name": task.cfg.DisplayName})
		}
		var also any
		if len(p.Also) > 0 {
			also = p.Also
		}
		var labelKey any
		if p.LabelKey != nil {
			labelKey = *p.LabelKey
		}
		var label any
		if p.LabelText != "" {
			label = p.LabelText
		} else if p.Label != nil {
			label = *p.Label
		}
		cats := p.Categories
		if cats == nil {
			cats = []string{}
		}
		run.appendEvent("start", map[string]any{
			"keyword": p.Keyword, "also_keywords": also, "label_key": labelKey, "label": label,
			"categories": cats, "page": p.Page, "sites": siteList,
		})
		type indexed struct {
			idx int
			res searchSiteResult
		}
		ch := make(chan indexed, len(tasks))
		for i, task := range tasks {
			run.appendEvent("site_start", map[string]any{"site_id": task.cfg.SiteID, "site_name": task.cfg.DisplayName})
			go func(idx int, task searchTask) {
				ch <- indexed{idx: idx, res: a.searchOneSiteWith(runCtx, task.cfg, p.Keyword, p.Also, p.Page, task.fetch)}
			}(i, task)
		}
		results := make([]searchSiteResult, len(tasks))
		doneCount := 0
		for doneCount < len(tasks) {
			select {
			case <-runCtx.Done():
				for i := range results {
					if results[i].SiteID == "" {
						cfg := tasks[i].cfg
						results[i] = searchSiteResult{SiteID: cfg.SiteID, SiteName: cfg.DisplayName, Err: "search timed out", ElapsedMs: time.Since(started).Milliseconds()}
					}
				}
				doneCount = len(tasks)
			case r := <-ch:
				results[r.idx] = r.res
				doneCount++
				if r.res.Err != "" {
					run.appendEvent("site_error", map[string]any{
						"site_id": r.res.SiteID, "site_name": r.res.SiteName, "error": r.res.Err,
						"error_key": searchNilString(r.res.ErrKey), "error_params": r.res.ErrParams, "elapsed_ms": r.res.ElapsedMs,
					})
				} else {
					run.appendEvent("site_result", map[string]any{
						"site_id": r.res.SiteID, "site_name": r.res.SiteName, "count": len(r.res.Items),
						"elapsed_ms": r.res.ElapsedMs, "items": r.res.Items,
					})
				}
			}
		}
		allItems := []map[string]any{}
		statuses := make([]map[string]any, 0, len(results))
		for _, res := range results {
			allItems = append(allItems, res.Items...)
			statuses = append(statuses, siteStatusObj(res.SiteID, res.SiteName, len(res.Items), res.ElapsedMs, res.Err, res.ErrKey, res.ErrParams, res.HasMore))
		}
		elapsed := time.Since(started).Milliseconds()
		run.appendEvent("done", map[string]any{"total": len(allItems), "elapsed_ms": elapsed, "sites": statuses})
		if hid != 0 {
			a.saveSearchSnapshot(runCtx, hid, map[string]any{
				"total": len(allItems), "elapsed_ms": elapsed, "items": allItems, "sites": statuses,
			})
		}
	}()
	return run
}

func searchNilString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

var (
	searchStreamHeartbeat   = 15 * time.Second
	searchStreamMaxDuration = time.Hour
)

func (a *App) handleSearchTorrentsStream(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireSearchCapability(w, r, p) {
		return
	}
	params, ok := parseSearchParams(w, r, locale)
	if !ok {
		return
	}
	rawFresh := r.URL.Query().Get("fresh")
	fresh := false
	if rawFresh != "" {
		switch strings.ToLower(rawFresh) {
		case "true", "1", "yes", "on":
			fresh = true
		case "false", "0", "no", "off":
		default:
			validationError(w, r, locale, []map[string]any{detail("bool_parsing", []string{"query", "fresh"}, "Input should be a valid boolean", rawFresh)})
			return
		}
	}
	allowed, err := a.usableSiteIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	params.Allowed = allowed
	cfgs, err := a.resolveSearchSites(ctx, params)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	record := !params.NoHistory && params.Keyword != ""
	owner := searchHistoryOwner(p)
	key := searchRunKey(owner, params, record)
	run := globalSearchRuns.getOrStart(key, fresh, func() *searchRun {
		return a.startSearchRun(ctx, params, cfgs, owner, record)
	})
	cursor := 0
	if last := strings.TrimSpace(r.Header.Get("Last-Event-ID")); last != "" {
		if n, err := strconv.Atoi(last); err == nil && n >= 0 {
			cursor = n
		}
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeAppError(w, r, locale, errors.New("streaming unsupported"))
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	started := time.Now()
	lastSent := started
	for {
		if ctx.Err() != nil {
			return
		}
		wait := searchStreamHeartbeat - time.Since(lastSent)
		if remaining := searchStreamMaxDuration - time.Since(started); remaining < wait {
			wait = remaining
		}
		if wait <= 0 {
			if time.Since(started) >= searchStreamMaxDuration {
				return
			}
			if _, err := w.Write([]byte(": heartbeat\n\n")); err != nil {
				return
			}
			flusher.Flush()
			lastSent = time.Now()
			continue
		}
		waitCtx, cancel := context.WithTimeout(ctx, wait)
		evs, done, err := run.waitEvents(waitCtx, cursor)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			if !errors.Is(err, context.DeadlineExceeded) {
				return
			}
			continue
		}
		if len(evs) > 0 {
			for _, ev := range evs {
				cursor++
				raw, err := pyjson.Compact(ev.Data)
				if err != nil {
					return
				}
				if _, err := w.Write([]byte("id: " + strconv.Itoa(cursor) + "\nevent: " + ev.Name + "\ndata: " + string(raw) + "\n\n")); err != nil {
					return
				}
			}
			flusher.Flush()
			lastSent = time.Now()
			continue
		}
		if done {
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Title search (TMDB + Douban)
// ---------------------------------------------------------------------------

var doubanTitleRe = regexp.MustCompile(`(?is)<ul[^>]*class="[^"]*search_results_subjects[^"]*"[^>]*>(.*?)</ul>`)
var doubanLIRe = regexp.MustCompile(`(?is)<li[^>]*>(.*?)</li>`)
var doubanHrefRe = regexp.MustCompile(`/movie/subject/(\d+)/`)
var doubanTitleSpanRe = regexp.MustCompile(`(?is)<span[^>]*class="[^"]*subject-title[^"]*"[^>]*>(.*?)</span>`)
var doubanImgRe = regexp.MustCompile(`(?is)<img[^>]*src="([^"]+)"`)
var doubanRatingRe = regexp.MustCompile(`(?is)<span[^>]*class="[^"]*rating-stars[^"]*"[^>]*data-rating="([^"]*)"`)

func localeToTMDB(locale string) string {
	switch locale {
	case "en":
		return "en-US"
	case "de":
		return "de-DE"
	case "es":
		return "es-ES"
	default:
		return "zh-CN"
	}
}

func tmdbTitleRef(mediaType, id string) string { return "tmdb:" + mediaType + ":" + id }

func discoveredTitlePlaceholder() map[string]any {
	return map[string]any{
		"original_title": nil, "genres": []string{}, "extent_label": nil, "overview": nil,
		"backdrop_url": nil, "library_status": nil,
	}
}

func (a *App) searchTMDBTitles(ctx context.Context, locale, query string) ([]map[string]any, []map[string]any, error) {
	if !tmdb.Configured() {
		return nil, nil, &tmdb.Error{Kind: "not_configured", Message: i18n.T(locale, "errors.upstream.tmdbHint", nil)}
	}
	client := &tmdb.Client{
		HTTP:         a.egressHTTPClient(ctx, "tmdb", 15*time.Second, true, nil),
		BaseURL:      a.discoverEffectiveTMDBAPIBaseURL(ctx),
		ImageBaseURL: a.discoverEffectiveTMDBImageBaseURL(ctx),
	}
	data, err := client.GetJSON(ctx, "/search/multi", map[string]string{"language": localeToTMDB(locale), "query": query})
	if err != nil {
		return nil, nil, err
	}
	results, _ := data["results"].([]any)
	rawItems := []map[string]any{}
	titles := []map[string]any{}
	for _, r := range results {
		m, ok := r.(map[string]any)
		if !ok {
			continue
		}
		mediaType, _ := m["media_type"].(string)
		if mediaType != "movie" && mediaType != "tv" {
			continue
		}
		title := stringOf(m["title"])
		if title == "" {
			title = stringOf(m["name"])
		}
		posterPath, _ := m["poster_path"].(string)
		if title == "" || posterPath == "" {
			continue
		}
		id := fmt.Sprint(int64Value(m["id"]))
		if id == "" || id == "0" {
			continue
		}
		date := stringOf(m["release_date"])
		if date == "" {
			date = stringOf(m["first_air_date"])
		}
		var year any
		if len(date) >= 4 {
			if y, err := strconv.Atoi(date[:4]); err == nil {
				year = y
			}
		}
		rating := math.Round(float64Value(m["vote_average"])*10) / 10
		poster := client.ImageURL("w342", posterPath)
		rawItems = append(rawItems, map[string]any{
			"id": id, "source": "tmdb", "title": title, "year": year, "type": mediaType,
			"rating": rating, "poster_url": poster,
		})
		tv := discoveredTitlePlaceholder()
		tv["title_ref"] = tmdbTitleRef(mediaType, id)
		tv["provider"] = "tmdb"
		tv["external_id"] = id
		tv["media_type"] = mediaType
		tv["title"] = title
		tv["release_year"] = year
		tv["provider_rating"] = rating
		tv["poster_url"] = poster
		titles = append(titles, tv)
	}
	return titles, rawItems, nil
}

func float64Value(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(t), 64)
		return f
	}
	return 0
}

func (a *App) searchDoubanTitles(ctx context.Context, query string) ([]map[string]any, []map[string]any, error) {
	rawURL := strings.TrimRight(doubanSearchBaseURL, "/") + "/search/?" + url.Values{"query": {query}, "type": {"1002"}}.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (iPhone; CPU iPhone OS 17_0 like Mac OS X) AppleWebKit/605.1.15")
	// 豆瓣始终直连：不走「设置 → 网络」代理，也不继承环境变量代理。
	client := egressHTTPClientForProxy(nil, 15*time.Second, true, nil)
	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, nil, fmt.Errorf("douban HTTP %d", resp.StatusCode)
	}
	htmlDoc := string(body)
	listBlock := ""
	if m := doubanTitleRe.FindStringSubmatch(htmlDoc); len(m) > 1 {
		listBlock = m[1]
	}
	rawItems := []map[string]any{}
	titles := []map[string]any{}
	for _, li := range doubanLIRe.FindAllStringSubmatch(listBlock, -1) {
		node := li[1]
		hm := doubanHrefRe.FindStringSubmatch(node)
		if len(hm) < 2 {
			continue
		}
		title := ""
		if tm := doubanTitleSpanRe.FindStringSubmatch(node); len(tm) > 1 {
			title = stripHTML(tm[1])
		}
		im := doubanImgRe.FindStringSubmatch(node)
		if title == "" || len(im) < 2 {
			continue
		}
		poster := html.UnescapeString(im[1])
		poster = strings.ReplaceAll(poster, "/s_ratio_poster/", "/m_ratio_poster/")
		rating := 0.0
		if rm := doubanRatingRe.FindStringSubmatch(node); len(rm) > 1 {
			if f, err := strconv.ParseFloat(strings.TrimSpace(rm[1]), 64); err == nil {
				rating = math.Round(f) / 10
			}
		}
		id := hm[1]
		rawItems = append(rawItems, map[string]any{
			"id": id, "source": "douban", "title": title, "year": nil, "type": nil,
			"rating": rating, "poster_url": poster,
		})
		tv := discoveredTitlePlaceholder()
		tv["title_ref"] = "douban:" + id
		tv["provider"] = "douban"
		tv["external_id"] = id
		tv["media_type"] = nil
		tv["title"] = title
		tv["release_year"] = nil
		tv["provider_rating"] = rating
		tv["poster_url"] = poster
		titles = append(titles, tv)
	}
	return titles, rawItems, nil
}

func upstreamError(err error) *apperr.Error {
	if err == nil {
		return nil
	}
	code := "UPSTREAM_SERVICE_ERROR"
	if errors.Is(err, tmdb.ErrNetwork) {
		code = "UPSTREAM_UNREACHABLE"
	}
	return &apperr.Error{Status: 502, Code: code, Message: err.Error(), Params: map[string]any{}}
}

func (a *App) handleSearchTitles(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireSubscribeCapability(w, r, p) {
		return
	}
	obj, _, err := readJSONObjectBody(r)
	if err != nil {
		jsonInvalid(w, r, locale)
		return
	}
	queryRaw, _ := obj["query"].(string)
	if strings.TrimSpace(queryRaw) == "" {
		validationError(w, r, locale, []map[string]any{detail("string_too_short", []string{"body", "query"}, "String should have at least 1 character", queryRaw)})
		return
	}
	if len([]rune(queryRaw)) > 100 {
		validationError(w, r, locale, []map[string]any{detail("string_too_long", []string{"body", "query"}, "String should have at most 100 characters", queryRaw)})
		return
	}
	provider := "all"
	if v, present := obj["provider"]; present {
		s, ok := v.(string)
		if !ok || (s != "all" && s != "tmdb" && s != "douban") {
			validationError(w, r, locale, []map[string]any{detail("enum", []string{"body", "provider"}, "Input should be 'all', 'tmdb' or 'douban'", v)})
			return
		}
		provider = s
	}
	saveHistory := false
	if v, present := obj["save_history"]; present {
		b, ok := v.(bool)
		if !ok {
			validationError(w, r, locale, []map[string]any{detail("bool_type", []string{"body", "save_history"}, "Input should be a valid boolean", v)})
			return
		}
		saveHistory = b
	}
	var selected []string
	if provider == "all" {
		selected = []string{"douban", "tmdb"}
	} else {
		selected = []string{provider}
	}
	type providerResult struct {
		source   string
		titles   []map[string]any
		rawItems []map[string]any
		err      error
	}
	results := make([]providerResult, len(selected))
	var wg sync.WaitGroup
	for i, src := range selected {
		wg.Add(1)
		go func(idx int, source string) {
			defer wg.Done()
			results[idx].source = source
			if source == "tmdb" {
				titles, raw, err := a.searchTMDBTitles(ctx, locale, queryRaw)
				results[idx].titles, results[idx].rawItems, results[idx].err = titles, raw, err
			} else {
				titles, raw, err := a.searchDoubanTitles(ctx, queryRaw)
				results[idx].titles, results[idx].rawItems, results[idx].err = titles, raw, err
			}
		}(i, src)
	}
	wg.Wait()
	var titles []map[string]any
	if titles == nil {
		titles = []map[string]any{}
	}
	var rawItems []map[string]any
	statuses := []map[string]any{}
	var firstErr error
	errCount := 0
	for _, res := range results {
		if res.err != nil {
			errCount++
			if firstErr == nil {
				firstErr = res.err
			}
			statuses = append(statuses, map[string]any{
				"provider": res.source, "success": false, "result_count": 0, "message": res.err.Error(),
			})
			continue
		}
		if res.titles != nil {
			titles = append(titles, res.titles...)
		}
		if res.rawItems != nil {
			rawItems = append(rawItems, res.rawItems...)
		}
		statuses = append(statuses, map[string]any{
			"provider": res.source, "success": true, "result_count": len(res.titles), "message": nil,
		})
	}
	if errCount == len(selected) && firstErr != nil {
		writeAppError(w, r, locale, upstreamError(firstErr))
		return
	}
	var historyID any
	if saveHistory {
		owner := searchHistoryOwner(p)
		hid, herr := a.recordSearchHistory(ctx, queryRaw, nil, nil, nil, nil, nil, false, "media", owner)
		if herr == nil && hid != 0 {
			a.saveSearchSnapshot(ctx, hid, map[string]any{"total": len(rawItems), "items": rawItems})
			historyID = hid
		}
	}
	writeOK(w, map[string]any{
		"query": queryRaw, "titles": titles, "providers": statuses, "history_id": historyID,
	}, "success")
}
