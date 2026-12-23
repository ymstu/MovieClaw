package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func collectionTestList(t *testing.T, app *App, cookies []*http.Cookie, query string) []map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/collections"+query, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list collections status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	arr, _ := body["data"].([]any)
	out := make([]map[string]any, 0, len(arr))
	for _, raw := range arr {
		out = append(out, raw.(map[string]any))
	}
	return out
}

func collectionFindView(list []map[string]any, id float64) map[string]any {
	for _, v := range list {
		if v["id"] == id {
			return v
		}
	}
	return nil
}

func collectionIDs(t *testing.T, app *App, cookies []*http.Cookie, path string) []int64 {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, path, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	arr, _ := decodeJSON(t, rec)["data"].([]any)
	out := make([]int64, 0, len(arr))
	for _, raw := range arr {
		v := raw.(map[string]any)
		out = append(out, int64(v["media_item_id"].(float64)))
	}
	return out
}

func TestCollectionsManualCRUDAndMembers(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/collections",
		`{"name":"我的清单","item_ids":[1],"visibility":"private"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["message"] != "success" || body["code"] != "OK" {
		t.Fatalf("create envelope=%s", rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["name"] != "我的清单" || view["library_id"] != nil || view["sort"] != "title" || view["visibility"] != "private" {
		t.Fatalf("created view=%s", jsonString(view))
	}
	if view["builtin"] != nil || view["kind"] != "user" || view["hidden"] != false || view["position"] != float64(0) {
		t.Fatalf("created derived fields=%s", jsonString(view))
	}
	if view["editable"] != true || view["manageable"] != true || view["rule_driven"] != false || view["item_count"] != float64(1) {
		t.Fatalf("created flags/count=%s", jsonString(view))
	}
	if rules, _ := view["rules"].([]any); len(rules) != 0 {
		t.Fatalf("rules should be empty: %v", view["rules"])
	}
	covers, _ := view["covers"].([]any)
	if len(covers) != 1 {
		t.Fatalf("covers=%v", view["covers"])
	}
	cover := covers[0].(map[string]any)
	if cover["url"] != "https://image.tmdb.org/t/p/original/fixture-poster.jpg" {
		t.Fatalf("cover url=%v", cover["url"])
	}
	colID := int64(view["id"].(float64))

	if list := collectionTestList(t, app, admin, ""); collectionFindView(list, float64(colID)) == nil {
		t.Fatalf("created collection missing from list: %v", list)
	}

	// Add is idempotent and appends to the tail.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/collections/%d/items", colID),
		`{"media_item_ids":[2,1]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("add items status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "已加入") || !strings.Contains(msg, "我的清单") {
		t.Fatalf("add message=%q", msg)
	}
	if got := dataMap(t, rec)["item_count"]; got != float64(2) {
		t.Fatalf("item_count after add=%v", got)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/collections/%d/items", colID),
		`{"media_item_ids":[2]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-add status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "已经") {
		t.Fatalf("re-add message=%q", msg)
	}

	ids := collectionIDs(t, app, admin, fmt.Sprintf("/api/v1/collections/%d/items", colID))
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("items order=%v", ids)
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/items", colID), "", nil, admin...)
	items := decodeJSON(t, rec)["data"].([]any)
	first := items[0].(map[string]any)
	second := items[1].(map[string]any)
	if first["library_id"] != float64(1) || second["library_id"] != float64(2) {
		t.Fatalf("landing libraries first=%v second=%v", first["library_id"], second["library_id"])
	}
	if first["is_favorite"] != true {
		t.Fatalf("item 1 should be favorite for admin: %v", first["is_favorite"])
	}

	// Reorder ignores unknown ids and keeps omitted members at the tail.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d/order", colID),
		`{"media_item_ids":[2,999999]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "顺序") {
		t.Fatalf("reorder message=%q", msg)
	}
	ids = collectionIDs(t, app, admin, fmt.Sprintf("/api/v1/collections/%d/items", colID))
	if len(ids) != 2 || ids[0] != 2 || ids[1] != 1 {
		t.Fatalf("reordered ids=%v", ids)
	}
	ids = collectionIDs(t, app, admin, fmt.Sprintf("/api/v1/collections/%d/items?order=desc", colID))
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("order=desc ids=%v", ids)
	}
	ids = collectionIDs(t, app, admin, fmt.Sprintf("/api/v1/collections/%d/items?sort=title&order=asc", colID))
	if len(ids) != 2 || ids[0] != 1 || ids[1] != 2 {
		t.Fatalf("title asc ids=%v", ids)
	}
	ids = collectionIDs(t, app, admin, fmt.Sprintf("/api/v1/collections/%d/items?limit=1&offset=1", colID))
	if len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("paged ids=%v", ids)
	}

	// Remove is idempotent.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d/items/1", colID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "已移出") {
		t.Fatalf("remove message=%q", msg)
	}
	if got := dataMap(t, rec)["item_count"]; got != float64(1) {
		t.Fatalf("item_count after remove=%v", got)
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d/items/1", colID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove again status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Update fields, hide and restore.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", colID),
		`{"name":"改名","sort":"added_at","hidden":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated := dataMap(t, rec)
	if updated["name"] != "改名" || updated["sort"] != "added_at" || updated["hidden"] != true {
		t.Fatalf("updated view=%s", jsonString(updated))
	}
	if collectionFindView(collectionTestList(t, app, admin, ""), float64(colID)) != nil {
		t.Fatalf("hidden collection should be omitted by default")
	}
	hiddenList := collectionTestList(t, app, admin, "?include_hidden=true")
	if v := collectionFindView(hiddenList, float64(colID)); v == nil || v["hidden"] != true {
		t.Fatalf("include_hidden list=%v", hiddenList)
	}
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", colID),
		`{"hidden":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["hidden"] != false {
		t.Fatalf("restore hidden status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d", colID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["name"] != "改名" {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Delete user collection really removes it.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d", colID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if decodeJSON(t, rec)["data"] != nil {
		t.Fatalf("delete data should be null: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d", colID), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("deleted get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.collections.missing" {
		t.Fatalf("deleted get key=%s", key)
	}
}

func TestCollectionsRulesSnapshotValidationAndBuiltin(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	createRule := func(body string) map[string]any {
		t.Helper()
		rec := doRequest(t, app, http.MethodPost, "/api/v1/collections", body, nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("create rule status=%d body=%s", rec.Code, rec.Body.String())
		}
		return dataMap(t, rec)
	}

	ruleView := createRule(`{"name":"剧情","library_id":1,"rules":[{"field":"genres","op":"any_of","values":[18]}]}`)
	ruleID := int64(ruleView["id"].(float64))
	if ruleView["rule_driven"] != true || ruleView["item_count"] != float64(1) || ruleView["editable"] != true {
		t.Fatalf("rule view=%s", jsonString(ruleView))
	}
	rules, _ := ruleView["rules"].([]any)
	if len(rules) != 1 {
		t.Fatalf("rule output=%v", ruleView["rules"])
	}
	if ids := collectionIDs(t, app, admin, fmt.Sprintf("/api/v1/collections/%d/items", ruleID)); len(ids) != 1 || ids[0] != 1 {
		t.Fatalf("rule items=%v", ids)
	}
	var cachedCount int
	var cachedHead string
	if err := app.DB.SQL.QueryRow(`SELECT member_count_cache, cover_head_cache FROM collection WHERE id = ?`, ruleID).Scan(&cachedCount, &cachedHead); err != nil {
		t.Fatalf("select cache: %v", err)
	}
	if cachedCount != 1 || cachedHead != "[1]" {
		t.Fatalf("content cache count=%d head=%s", cachedCount, cachedHead)
	}

	// Snapshot fixes the resolved members and clears rules.
	snap := createRule(`{"name":"固定","library_id":1,"rules":[{"field":"genres","op":"any_of","values":[18]}],"snapshot":true}`)
	snapID := int64(snap["id"].(float64))
	if snap["rule_driven"] != false || snap["item_count"] != float64(1) {
		t.Fatalf("snapshot view=%s", jsonString(snap))
	}
	if rules, _ := snap["rules"].([]any); len(rules) != 0 {
		t.Fatalf("snapshot rules should be empty: %v", snap["rules"])
	}
	var snapItem int64
	if err := app.DB.SQL.QueryRow(`SELECT media_item_id FROM collection_item WHERE collection_id = ?`, snapID).Scan(&snapItem); err != nil || snapItem != 1 {
		t.Fatalf("snapshot item=%d err=%v", snapItem, err)
	}

	// Dynamic collections reject manual member edits.
	for _, tc := range []struct {
		method, path, body, key string
	}{
		{http.MethodPost, fmt.Sprintf("/api/v1/collections/%d/items", ruleID), `{"media_item_ids":[1]}`, "errors.collections.dynamicMembers"},
		{http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d/items/1", ruleID), "", "errors.collections.dynamicMembers"},
		{http.MethodPut, fmt.Sprintf("/api/v1/collections/%d/order", ruleID), `{"media_item_ids":[1]}`, "errors.collections.dynamicMembers"},
	} {
		rec := doRequest(t, app, tc.method, tc.path, tc.body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("%s %s key=%s", tc.method, tc.path, key)
		}
	}

	// Create validation.
	for _, tc := range []struct {
		body   string
		status int
		key    string
	}{
		{`{"name":"","library_id":1}`, http.StatusBadRequest, "errors.collections.nameRequired"},
		{`{"library_id":1}`, http.StatusBadRequest, "errors.collections.nameRequired"},
		{`{"name":"x"}`, http.StatusBadRequest, "errors.collections.ruleLibraryRequired"},
		{`{"name":"x","library_id":999999}`, http.StatusNotFound, "errors.collections.libraryMissing"},
	} {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/collections", tc.body, nil, admin...)
		if rec.Code != tc.status {
			t.Fatalf("create %s status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("create %s key=%s", tc.body, key)
		}
	}
	for _, tc := range []struct {
		body   string
		status int
		typ    string
	}{
		{`{"name":"x","library_id":1,"visibility":"friends"}`, http.StatusUnprocessableEntity, "literal_error"},
		{`{"name":"x","library_id":1,"rules":"oops"}`, http.StatusUnprocessableEntity, "list_type"},
		{`{"name":"x","library_id":1,"item_ids":"oops"}`, http.StatusUnprocessableEntity, "list_type"},
		{`{"name":123,"library_id":1}`, http.StatusUnprocessableEntity, "string_type"},
	} {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/collections", tc.body, nil, admin...)
		if rec.Code != tc.status {
			t.Fatalf("validation %s status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
		details, _ := decodeJSON(t, rec)["details"].([]any)
		if len(details) == 0 || details[0].(map[string]any)["type"] != tc.typ {
			t.Fatalf("validation %s details=%v", tc.body, decodeJSON(t, rec)["details"])
		}
	}

	// Query validation.
	for _, target := range []string{
		"/api/v1/collections?include_empty=maybe",
		"/api/v1/collections?library_id=abc",
		fmt.Sprintf("/api/v1/collections/%d/items?limit=0", ruleID),
		fmt.Sprintf("/api/v1/collections/%d/items?limit=201", ruleID),
		fmt.Sprintf("/api/v1/collections/%d/items?offset=-1", ruleID),
		fmt.Sprintf("/api/v1/collections/%d/items?sort=probing", ruleID),
		fmt.Sprintf("/api/v1/collections/%d/items?order=up", ruleID),
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("query %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	// Builtin favorites collection.
	now := "2026-01-01 00:00:00.000000"
	if _, err := app.DB.SQL.Exec(`INSERT INTO collection
(id, name, library_id, rules, sort, visibility, member_id, builtin, position, hidden, created_at, updated_at, created_by_member_id)
VALUES (90, '我的收藏', 1, '[]', 'added_at', 'household', 0, 'favorites:1', -1, 0, ?, ?, 0)`, now, now); err != nil {
		t.Fatalf("insert builtin: %v", err)
	}
	list := collectionTestList(t, app, admin, "?include_empty=true")
	builtin := collectionFindView(list, 90)
	if builtin == nil {
		t.Fatalf("builtin missing from list: %v", list)
	}
	if builtin["kind"] != "builtin" || builtin["rule_driven"] != true || builtin["editable"] != false || builtin["manageable"] != true || builtin["item_count"] != float64(1) {
		t.Fatalf("builtin view=%s", jsonString(builtin))
	}
	if rules, _ := builtin["rules"].([]any); len(rules) != 1 {
		t.Fatalf("builtin rules=%v", builtin["rules"])
	}
	for _, tc := range []struct {
		method, path, body, key string
	}{
		{http.MethodPut, "/api/v1/collections/90", `{"rules":[]}`, "errors.collections.generatedRules"},
		{http.MethodPut, "/api/v1/collections/90", `{"item_ids":[]}`, "errors.collections.builtinMembers"},
		{http.MethodPost, "/api/v1/collections/90/items", `{"media_item_ids":[1]}`, "errors.collections.generatedMembers"},
		{http.MethodDelete, "/api/v1/collections/90/items/1", "", "errors.collections.generatedMembers"},
		{http.MethodPut, "/api/v1/collections/90/order", `{"media_item_ids":[1]}`, "errors.collections.generatedMembers"},
	} {
		rec := doRequest(t, app, tc.method, tc.path, tc.body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("%s %s key=%s", tc.method, tc.path, key)
		}
	}
	rec := doRequest(t, app, http.MethodDelete, "/api/v1/collections/90", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("builtin delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "已隐藏") {
		t.Fatalf("builtin delete message=%q", msg)
	}
	if decodeJSON(t, rec)["data"] != nil {
		t.Fatalf("builtin delete data should be null")
	}
	if collectionFindView(collectionTestList(t, app, admin, ""), 90) != nil {
		t.Fatalf("hidden builtin should be omitted by default")
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/collections/90", `{"hidden":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["hidden"] != false {
		t.Fatalf("unhide builtin status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Rule dimensions.
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET vote_average = 8.5, series_key = 'series:a', scraped_at = NULL, genres = '[{"id": 999, "name": "其他"}]' WHERE media_item_id = 1`); err != nil {
		t.Fatalf("update metadata: %v", err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET year = 1990 WHERE id = 1`); err != nil {
		t.Fatalf("update item year: %v", err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET hdr = 'HDR10' WHERE id = 1`); err != nil {
		t.Fatalf("update file: %v", err)
	}
	ruleCases := []struct {
		name  string
		rules string
		count int
	}{
		{"genres", `[{"field":"genres","values":[18]}]`, 1},
		{"countries", `[{"field":"origin_countries","values":["cn"]}]`, 1},
		{"decades", `[{"field":"decades","values":["2020s"]}]`, 1},
		{"watch-favorite", `[{"field":"watch","values":["favorite"]}]`, 1},
		{"watch-watching", `[{"field":"watch","values":["watching"]}]`, 1},
		{"watch-unwatched", `[{"field":"watch","values":["unwatched"]}]`, 0},
		{"rating", `[{"field":"rating_gte","values":[7.5]}]`, 1},
		{"runtimes", `[{"field":"runtimes","values":["90to120"]}]`, 1},
		{"languages", `[{"field":"languages","values":["ZH"]}]`, 1},
		{"resolutions", `[{"field":"resolutions","values":["1080p"]}]`, 1},
		{"hdr", `[{"field":"hdr","values":[true]}]`, 1},
		{"stock", `[{"field":"stock","values":["unscraped"]}]`, 1},
		{"series_key", `[{"field":"series_key","values":["series:a"]}]`, 1},
		{"series_key-miss", `[{"field":"series_key","values":["series:b"]}]`, 0},
		{"unknown-ignored", `[{"field":"mystery","values":["x"]}]`, 1},
	}
	for _, tc := range ruleCases {
		v := createRule(fmt.Sprintf(`{"name":%q,"library_id":1,"rules":%s}`, tc.name, tc.rules))
		if int(v["item_count"].(float64)) != tc.count {
			t.Fatalf("rule %s item_count=%v want %d view=%s", tc.name, v["item_count"], tc.count, jsonString(v))
		}
	}
}

func TestCollectionsPermissionsVisibilityAndContentLimit(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/collections",
		`{"name":"全家清单","library_id":1,"rules":[{"field":"genres","values":[18]}]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin create status=%d body=%s", rec.Code, rec.Body.String())
	}
	adminCol := int64(dataMap(t, rec)["id"].(float64))

	// A member cannot manage an admin-created household collection.
	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", adminCol), `{"name":"偷改"}`},
		{http.MethodPost, fmt.Sprintf("/api/v1/collections/%d/items", adminCol), `{"media_item_ids":[1]}`},
		{http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d/items/1", adminCol), ""},
		{http.MethodPut, fmt.Sprintf("/api/v1/collections/%d/order", adminCol), `{"media_item_ids":[1]}`},
		{http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d", adminCol), ""},
	} {
		rec := doRequest(t, app, tc.method, tc.path, tc.body, nil, member...)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("%s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "errors.collections.editPermission" {
			t.Fatalf("%s %s key=%s", tc.method, tc.path, key)
		}
	}
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", adminCol),
		`{"visibility":"private"}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("make private status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.collections.editPermission" {
		t.Fatalf("make private key=%s", key)
	}
	// The member can still read the household collection.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d", adminCol), "", nil, member...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["manageable"] != false {
		t.Fatalf("member get status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Member private collection is invisible to admin.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/collections",
		`{"name":"我的私有","item_ids":[1],"visibility":"private"}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member private create status=%d body=%s", rec.Code, rec.Body.String())
	}
	privateView := dataMap(t, rec)
	privateID := int64(privateView["id"].(float64))
	if privateView["visibility"] != "private" || privateView["manageable"] != true {
		t.Fatalf("private view=%s", jsonString(privateView))
	}
	var privateMemberID int64
	if err := app.DB.SQL.QueryRow(`SELECT member_id FROM collection WHERE id = ?`, privateID).Scan(&privateMemberID); err != nil || privateMemberID != 1 {
		t.Fatalf("private member_id=%d err=%v", privateMemberID, err)
	}
	if collectionFindView(collectionTestList(t, app, admin, ""), float64(privateID)) != nil {
		t.Fatalf("admin should not see member private collection")
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d", privateID), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("admin get private status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Member private -> household records the creator.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", privateID),
		`{"visibility":"household"}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("private to household status=%d body=%s", rec.Code, rec.Body.String())
	}
	var createdBy int64
	if err := app.DB.SQL.QueryRow(`SELECT created_by_member_id FROM collection WHERE id = ?`, privateID).Scan(&createdBy); err != nil || createdBy != 1 {
		t.Fatalf("created_by=%d err=%v", createdBy, err)
	}
	// Admin still cannot turn a member-created household collection private.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", privateID),
		`{"visibility":"private"}`, nil, admin...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("admin make private status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.collections.makePrivatePermission" {
		t.Fatalf("admin make private key=%s", key)
	}
	// Member can manage its own household collection.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/collections/%d", privateID),
		`{"name":"我建的共享合集","sort":"rating"}`, nil, member...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["name"] != "我建的共享合集" {
		t.Fatalf("member update own status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Invisible library collections are hidden and 404 on access/create.
	if _, err := app.DB.SQL.Exec(`INSERT INTO library
(id, created_at, updated_at, name, kind, root_paths, is_default, write_media_assets, match_rules, sort_order, auto_clear_missing, stats_item_count, stats_episode_count, stats_file_count, stats_total_size_bytes, stats_unidentified_count, stats_missing_count, stats_ignored_count, stats_refreshed_at, realtime_watch, scrape_overrides, source, generate_thumbnails, exclude_from_home, access_mode, admin_visible, extract_chapter_images, auto_series_collections, keep_local, source_config, last_source_sync_at)
SELECT 99, created_at, updated_at, '隐藏库', kind, root_paths, 0, write_media_assets, match_rules, 9, auto_clear_missing, 0, 0, 0, 0, 0, 0, 0, stats_refreshed_at, realtime_watch, scrape_overrides, source, generate_thumbnails, exclude_from_home, 'selected', 0, extract_chapter_images, auto_series_collections, keep_local, source_config, last_source_sync_at
FROM library WHERE id = 1`); err != nil {
		t.Fatalf("insert hidden library: %v", err)
	}
	now := "2026-01-01 00:00:00.000000"
	if _, err := app.DB.SQL.Exec(`INSERT INTO collection
(id, name, library_id, rules, sort, visibility, member_id, position, hidden, created_at, updated_at, created_by_member_id)
VALUES (80, '隐藏库合集', 99, '[]', 'title', 'household', 0, 0, 0, ?, ?, 0)`, now, now); err != nil {
		t.Fatalf("insert hidden lib collection: %v", err)
	}
	if collectionFindView(collectionTestList(t, app, admin, ""), 80) != nil {
		t.Fatalf("collection in invisible library should be omitted")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/collections/80", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invisible library get status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/collections",
		`{"name":"x","library_id":99}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invisible library create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.collections.libraryMissing" {
		t.Fatalf("invisible library create key=%s", key)
	}

	// Content limit is enforced for restricted viewers and bypasses cached counts.
	// adminCol has cached member_count=1. Restrict the member before login.
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = 0, allow_unrated = 0 WHERE id = 1`); err != nil {
		t.Fatalf("restrict member: %v", err)
	}
	restricted := memberCookies(t, app)
	if collectionFindView(collectionTestList(t, app, restricted, ""), float64(adminCol)) != nil {
		t.Fatalf("restricted member should not see collection with filtered members")
	}
	list := collectionTestList(t, app, restricted, "?include_empty=true")
	v := collectionFindView(list, float64(adminCol))
	if v == nil || v["item_count"] != float64(0) {
		t.Fatalf("restricted view=%v", v)
	}
	if ids := collectionIDs(t, app, restricted, fmt.Sprintf("/api/v1/collections/%d/items", adminCol)); len(ids) != 0 {
		t.Fatalf("restricted items=%v", ids)
	}
	// Admin still sees the unrestricted cached count.
	if v := collectionFindView(collectionTestList(t, app, admin, ""), float64(adminCol)); v == nil || v["item_count"] != float64(1) {
		t.Fatalf("admin view=%v", v)
	}
}
