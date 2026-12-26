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
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/sites"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// siteSearchBaseURL is a test seam for site search requests.
var siteSearchBaseURL = func(cfg sites.SiteConfig) string { return cfg.BaseURL }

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

type siteSearchCred struct {
	SiteID   string
	AuthType string
	Cookie   string
	APIKey   string
	Username string
	Password string
}

func (a *App) decryptSiteSecret(v string) string {
	if v == "" {
		return ""
	}
	if s, err := a.Box.Decrypt(v); err == nil {
		return s
	}
	return v
}

func (a *App) activeSiteCreds(ctx context.Context) (map[string]siteSearchCred, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT site_id, auth_type, COALESCE(cookie,''), COALESCE(api_key,''), COALESCE(username,''), COALESCE(password,'')
		FROM site_credential WHERE enabled = 1 AND status = 'active'`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]siteSearchCred{}
	for rows.Next() {
		var c siteSearchCred
		if err := rows.Scan(&c.SiteID, &c.AuthType, &c.Cookie, &c.APIKey, &c.Username, &c.Password); err != nil {
			return nil, err
		}
		c.Cookie = a.decryptSiteSecret(c.Cookie)
		c.APIKey = a.decryptSiteSecret(c.APIKey)
		c.Password = a.decryptSiteSecret(c.Password)
		out[c.SiteID] = c
	}
	return out, nil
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

func (a *App) fetchSiteSearch(ctx context.Context, cred siteSearchCred, cfg sites.SiteConfig, keyword string, page int) ([]map[string]any, *bool, error) {
	if cfg.SiteID == "mteam" || (cfg.Framework == "api" && cfg.SiteID == "mteam") {
		return a.fetchMTeamSearch(ctx, cred, cfg, keyword, page)
	}
	return a.fetchNexusPHPSearch(ctx, cred, cfg, keyword, page)
}

func (a *App) siteHTTPDo(ctx context.Context, cred siteSearchCred, method, rawURL string, body io.Reader, contentType string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, err
	}
	switch cred.AuthType {
	case "cookie":
		req.Header.Set("Cookie", cred.Cookie)
	case "apikey":
		req.Header.Set("x-api-key", cred.APIKey)
	case "credential":
		req.SetBasicAuth(cred.Username, cred.Password)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("User-Agent", "MovieClaw/1.0")
	client := &http.Client{Timeout: 25 * time.Second}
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

func (a *App) fetchNexusPHPSearch(ctx context.Context, cred siteSearchCred, cfg sites.SiteConfig, keyword string, page int) ([]map[string]any, *bool, error) {
	base := strings.TrimRight(siteSearchBaseURL(cfg), "/")
	params := url.Values{}
	params.Set("page", strconv.Itoa(page))
	if keyword != "" {
		params.Set("search", keyword)
	}
	rawURL := base + "/torrents.php?" + params.Encode()
	data, err := a.siteHTTPDo(ctx, cred, http.MethodGet, rawURL, nil, "")
	if err != nil {
		return nil, nil, err
	}
	items, totalPages := parseNexusPHPHTML(string(data), cfg)
	var hasMore *bool
	if totalPages > 0 {
		b := page < totalPages
		hasMore = &b
	}
	return items, hasMore, nil
}

func (a *App) fetchMTeamSearch(ctx context.Context, cred siteSearchCred, cfg sites.SiteConfig, keyword string, page int) ([]map[string]any, *bool, error) {
	base := strings.TrimRight(siteSearchBaseURL(cfg), "/")
	payload := map[string]any{
		"categories": []string{}, "keyword": keyword, "pageNumber": page, "pageSize": 100, "visible": 1,
	}
	bodyRaw, _ := json.Marshal(payload)
	data, err := a.siteHTTPDo(ctx, cred, http.MethodPost, base+"/api/torrent/search", strings.NewReader(string(bodyRaw)), "application/json")
	if err != nil {
		return nil, nil, err
	}
	var env struct {
		Code    any    `json:"code"`
		Message string `json:"message"`
		Data    struct {
			Data       []map[string]any `json:"data"`
			TotalPages any              `json:"totalPages"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, nil, err
	}
	if msg := strings.ToUpper(env.Message); msg != "" && msg != "SUCCESS" && msg != "OK" && msg != "0" {
		return nil, nil, fmt.Errorf("%s", env.Message)
	}
	webBase := cfg.WebBaseURL
	if webBase == "" {
		webBase = base
	}
	items := make([]map[string]any, 0, len(env.Data.Data))
	for _, t := range env.Data.Data {
		status, _ := t["status"].(map[string]any)
		discount, _ := status["discount"].(string)
		dl := 1.0
		switch discount {
		case "FREE", "_2X_FREE":
			dl = 0
		case "PERCENT_70":
			dl = 0.3
		case "PERCENT_50", "_2X_PERCENT_50":
			dl = 0.5
		}
		ul := 1.0
		if discount == "_2X" || discount == "_2X_FREE" || discount == "_2X_PERCENT_50" {
			ul = 2.0
		}
		var freeDeadline any
		if s, ok := status["discountEndTime"].(string); ok && s != "" && dl < 1 {
			freeDeadline = parseSiteTime(s)
		}
		if mall, ok := status["mallSingleFree"].(map[string]any); ok && stringOf(mall["status"]) == "ONGOING" {
			dl = 0
			if s, ok := mall["endDate"].(string); ok && s != "" {
				freeDeadline = parseSiteTime(s)
			}
		}
		tid := mteamStringID(t["id"])
		sizeBytes := int64Value(t["size"])
		images := asStringSlice(t["imageList"])
		if images == nil {
			images = []string{}
		}
		var poster any
		if len(images) > 0 {
			poster = images[0]
		}
		var uploadTime any
		if s, ok := t["createdDate"].(string); ok && s != "" {
			uploadTime = parseSiteTime(s)
		}
		var siteCat any
		if t["category"] != nil {
			siteCat = mteamStringID(t["category"])
		}
		items = append(items, map[string]any{
			"torrent_id": tid, "title": stringOf(t["name"]), "subtitle": stringOf(t["smallDescr"]),
			"category": nil, "site_category_id": siteCat, "site_category_name": nil,
			"size": humanSize(sizeBytes), "size_bytes": sizeBytes,
			"seeders": int64Value(status["seeders"]), "leechers": int64Value(status["leechers"]),
			"snatched": int64Value(status["timesCompleted"]), "upload_time": uploadTime,
			"uploader": "", "poster_url": poster, "image_urls": images,
			"free": dl < 1, "free_deadline": freeDeadline, "download_volume_factor": dl, "upload_volume_factor": ul,
			"hit_and_run": nil, "detail_url": strings.TrimRight(webBase, "/") + "/detail/" + tid,
			"download_url": tid, "site_id": cfg.SiteID, "site_name": cfg.DisplayName, "attrs": nil,
		})
	}
	var hasMore *bool
	if tp := int64Value(env.Data.TotalPages); tp > 0 {
		b := int64(page) < tp
		hasMore = &b
	}
	return items, hasMore, nil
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

func mteamStringID(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return strings.TrimSpace(x)
	case json.Number:
		return x.String()
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return strings.TrimSpace(fmt.Sprint(x))
	}
}

func parseSiteTime(s string) any {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil {
		loc = time.UTC
	}
	for _, layout := range []string{"2006-01-02 15:04:05", time.RFC3339, "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, loc); err == nil {
			return settings.FormatAPITime(t.UTC())
		}
	}
	return nil
}

func humanSize(n int64) string {
	if n <= 0 {
		return ""
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	f := float64(n)
	i := 0
	for f >= 1024 && i < len(units)-1 {
		f /= 1024
		i++
	}
	return fmt.Sprintf("%.2f %s", f, units[i])
}

var (
	htmlTRRe   = regexp.MustCompile(`(?is)<tr[^>]*>(.*?)</tr>`)
	htmlTDRe   = regexp.MustCompile(`(?is)<td[^>]*>(.*?)</td>`)
	htmlARe    = regexp.MustCompile(`(?is)<a\b([^>]*)>(.*?)</a>`)
	htmlTagRe  = regexp.MustCompile(`(?s)<[^>]*>`)
	htmlSpanRe = regexp.MustCompile(`(?is)<span[^>]*\btitle="([^"]*)"[^>]*>`)
	htmlPageRe = regexp.MustCompile(`(?i)page=(\d+)`)
	htmlIDRe   = regexp.MustCompile(`(?i)[?&]id=(\d+)`)
	htmlDigits = regexp.MustCompile(`\d+`)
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

func firstInt(s string) int64 {
	m := htmlDigits.FindString(s)
	if m == "" {
		return 0
	}
	n, _ := strconv.ParseInt(m, 10, 64)
	return n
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

func resolveSiteURL(base, webBase, href string) string {
	href = strings.TrimSpace(href)
	if href == "" {
		return ""
	}
	u, err := url.Parse(href)
	if err == nil && u.IsAbs() {
		return href
	}
	b := strings.TrimRight(webBase, "/")
	if b == "" {
		b = strings.TrimRight(base, "/")
	}
	if strings.HasPrefix(href, "/") {
		return b + href
	}
	return b + "/" + href
}

func parseNexusPHPHTML(doc string, cfg sites.SiteConfig) ([]map[string]any, int) {
	base := siteSearchBaseURL(cfg)
	webBase := cfg.WebBaseURL
	if webBase == "" {
		webBase = base
	}
	maxPage := 0
	for _, m := range htmlPageRe.FindAllStringSubmatch(doc, -1) {
		if len(m) > 1 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > maxPage {
				maxPage = n
			}
		}
	}
	items := []map[string]any{}
	for _, tr := range htmlTRRe.FindAllStringSubmatch(doc, -1) {
		row := tr[1]
		if !strings.Contains(row, "details.php") {
			continue
		}
		var detailHref, title, downloadHref string
		detailHref = ""
		for _, am := range htmlARe.FindAllStringSubmatch(row, -1) {
			href := htmlAttr(am[1], "href")
			if strings.Contains(href, "details.php") && detailHref == "" {
				detailHref = href
				title = htmlAttr(am[1], "title")
				if strings.TrimSpace(title) == "" {
					title = stripHTML(am[2])
				}
			}
			if strings.Contains(href, "download.php") && downloadHref == "" {
				downloadHref = href
			}
		}
		if detailHref == "" {
			continue
		}
		tid := ""
		if m := htmlIDRe.FindStringSubmatch(detailHref); len(m) > 1 {
			tid = m[1]
		} else if m := htmlDigits.FindString(detailHref); m != "" {
			tid = m
		}
		if tid == "" {
			continue
		}
		var cells []string
		for _, td := range htmlTDRe.FindAllStringSubmatch(row, -1) {
			cells = append(cells, td[1])
		}
		var sizeText string
		var sizeBytes, seeders, leechers, snatched int64
		var uploader string
		if len(cells) >= 9 {
			sizeText = stripHTML(cells[4])
			sizeBytes = parseSizeText(sizeText)
			seeders = firstInt(stripHTML(cells[5]))
			leechers = firstInt(stripHTML(cells[6]))
			snatched = firstInt(stripHTML(cells[7]))
			uploader = stripHTML(cells[8])
		} else if len(cells) >= 5 {
			// Compact fixture tables with 5 columns: category, name, time, size, seeders.
			sizeText = stripHTML(cells[3])
			sizeBytes = parseSizeText(sizeText)
			seeders = firstInt(stripHTML(cells[4]))
		}
		var uploadTime any
		for _, span := range htmlSpanRe.FindAllStringSubmatch(row, -1) {
			if len(span) > 1 {
				if t := parseSiteTime(span[1]); t != nil {
					uploadTime = t
					break
				}
			}
		}
		if uploadTime == nil && len(cells) >= 4 {
			uploadTime = parseSiteTime(stripHTML(cells[3]))
		}
		dl := 1.0
		ul := 1.0
		switch {
		case strings.Contains(row, "pro_free2up"):
			dl, ul = 0, 2
		case strings.Contains(row, "pro_free"):
			dl = 0
		case strings.Contains(row, "50pctdown2up"):
			dl, ul = 0.5, 2
		case strings.Contains(row, "50pctdown"):
			dl = 0.5
		case strings.Contains(row, "30pctdown"):
			dl = 0.3
		case strings.Contains(row, "pro_2up"):
			ul = 2
		}
		var detailURL, downloadURL any
		if detailHref != "" {
			detailURL = resolveSiteURL(base, webBase, detailHref)
		}
		if downloadHref != "" {
			downloadURL = resolveSiteURL(base, base, downloadHref)
		}
		subtitle := ""
		if len(cells) >= 2 {
			if m := regexp.MustCompile(`(?is)<span[^>]*>(.*?)</span>`).FindStringSubmatch(cells[1]); len(m) > 1 {
				subtitle = stripHTML(m[1])
			}
		}
		items = append(items, map[string]any{
			"torrent_id": tid, "title": strings.TrimSpace(title), "subtitle": subtitle,
			"category": nil, "site_category_id": nil, "site_category_name": nil,
			"size": sizeText, "size_bytes": sizeBytes,
			"seeders": seeders, "leechers": leechers, "snatched": snatched,
			"upload_time": uploadTime, "uploader": uploader, "poster_url": nil, "image_urls": []string{},
			"free": dl < 1, "free_deadline": nil, "download_volume_factor": dl, "upload_volume_factor": ul,
			"hit_and_run": nil, "detail_url": detailURL, "download_url": downloadURL,
			"site_id": cfg.SiteID, "site_name": cfg.DisplayName, "attrs": nil,
		})
	}
	return items, maxPage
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

func (a *App) searchOneSite(ctx context.Context, cred siteSearchCred, cfg sites.SiteConfig, keyword string, also []string, page int) searchSiteResult {
	started := time.Now()
	res := searchSiteResult{SiteID: cfg.SiteID, SiteName: cfg.DisplayName}
	terms := []string{keyword}
	if keyword == "" {
		terms = []string{""}
	} else {
		terms = append(terms, also...)
	}
	var items []map[string]any
	seen := map[string]bool{}
	var pagesMore []*bool
	var lastErr string
	anyOK := false
	for _, term := range terms {
		found, hasMore, err := a.fetchSiteSearch(ctx, cred, cfg, term, page)
		if err != nil {
			if lastErr == "" {
				lastErr = err.Error()
			}
			continue
		}
		anyOK = true
		pagesMore = append(pagesMore, hasMore)
		for _, it := range found {
			id, _ := it["torrent_id"].(string)
			if id != "" && !seen[id] {
				seen[id] = true
				items = append(items, it)
			}
		}
	}
	res.ElapsedMs = time.Since(started).Milliseconds()
	if !anyOK {
		res.Err = lastErr
		if res.Err == "" {
			res.Err = "site request failed"
		}
		res.ErrKey = "errors.siteDiagnostic.network"
		return res
	}
	if items == nil {
		items = []map[string]any{}
	}
	res.Items = items
	hasTrue, hasUnknown := false, false
	for _, p := range pagesMore {
		if p == nil {
			hasUnknown = true
		} else if *p {
			hasTrue = true
		}
	}
	var hasMore *bool
	if hasTrue {
		b := true
		hasMore = &b
	} else if hasUnknown {
		hasMore = nil
	} else {
		b := false
		hasMore = &b
	}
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
	for _, key := range []string{"no_history", "poster_mode"} {
		if raw := q.Get(key); raw != "" {
			switch strings.ToLower(raw) {
			case "true", "1", "yes", "on":
				if key == "no_history" {
					p.NoHistory = true
				} else {
					p.PosterMode = true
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

func (a *App) resolveSearchSites(ctx context.Context, p *searchParams) ([]siteSearchCred, map[string]sites.SiteConfig, error) {
	creds, err := a.activeSiteCreds(ctx)
	if err != nil {
		return nil, nil, err
	}
	requested := map[string]bool{}
	for _, s := range p.Sites {
		requested[s] = true
	}
	var out []siteSearchCred
	cfgs := map[string]sites.SiteConfig{}
	for _, cfg := range sites.List() {
		cred, ok := creds[cfg.SiteID]
		if !ok {
			continue
		}
		if len(requested) > 0 && !requested[cfg.SiteID] {
			continue
		}
		if p.Allowed != nil && !p.Allowed[cfg.SiteID] {
			continue
		}
		cfgs[cfg.SiteID] = cfg
		out = append(out, cred)
	}
	return out, cfgs, nil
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

func (a *App) searchAllSites(ctx context.Context, p *searchParams, creds []siteSearchCred, cfgs map[string]sites.SiteConfig) ([]map[string]any, []map[string]any, int64) {
	started := time.Now()
	type indexed struct {
		idx int
		res searchSiteResult
	}
	ch := make(chan indexed, len(creds))
	for i, cred := range creds {
		cfg := cfgs[cred.SiteID]
		go func(idx int, c siteSearchCred, cfg sites.SiteConfig) {
			ch <- indexed{idx: idx, res: a.searchOneSite(ctx, c, cfg, p.Keyword, p.Also, p.Page)}
		}(i, cred, cfg)
	}
	results := make([]searchSiteResult, len(creds))
	for range creds {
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
	creds, cfgs, err := a.resolveSearchSites(ctx, params)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	items, statuses, elapsed := a.searchAllSites(ctx, params, creds, cfgs)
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
	return fmt.Sprintf("%d|%s|%s|%s|%s|%s|%s|%t|%d|%s", owner, p.Keyword, strings.Join(also, "\x1f"),
		strings.Join(cats, "\x1f"), strings.Join(siteList, "\x1f"), label, labelKey, record, p.Page, strings.Join(allowed, ","))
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

func (a *App) startSearchRun(ctx context.Context, p *searchParams, creds []siteSearchCred, cfgs map[string]sites.SiteConfig, owner int64, record bool) *searchRun {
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
		started := time.Now()
		siteList := make([]map[string]any, 0, len(creds))
		for _, cred := range creds {
			cfg := cfgs[cred.SiteID]
			siteList = append(siteList, map[string]any{"site_id": cfg.SiteID, "site_name": cfg.DisplayName})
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
		ch := make(chan indexed, len(creds))
		for i, cred := range creds {
			cfg := cfgs[cred.SiteID]
			run.appendEvent("site_start", map[string]any{"site_id": cfg.SiteID, "site_name": cfg.DisplayName})
			go func(idx int, c siteSearchCred, cfg sites.SiteConfig) {
				ch <- indexed{idx: idx, res: a.searchOneSite(runCtx, c, cfg, p.Keyword, p.Also, p.Page)}
			}(i, cred, cfg)
		}
		results := make([]searchSiteResult, len(creds))
		doneCount := 0
		for doneCount < len(creds) {
			select {
			case <-runCtx.Done():
				for i := range results {
					if results[i].SiteID == "" {
						cfg := cfgs[creds[i].SiteID]
						results[i] = searchSiteResult{SiteID: cfg.SiteID, SiteName: cfg.DisplayName, Err: "search timed out", ElapsedMs: time.Since(started).Milliseconds()}
					}
				}
				doneCount = len(creds)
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
	creds, cfgs, err := a.resolveSearchSites(ctx, params)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	record := !params.NoHistory && params.Keyword != ""
	owner := searchHistoryOwner(p)
	key := searchRunKey(owner, params, record)
	run := globalSearchRuns.getOrStart(key, fresh, func() *searchRun {
		return a.startSearchRun(ctx, params, creds, cfgs, owner, record)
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
