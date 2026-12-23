package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestCollectionShareLifecycleAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	col := collectionCreate(t, app, admin, `{"name":"分享合集","item_ids":[1,2]}`)
	colID := int64(col["id"].(float64))
	base := fmt.Sprintf("/api/v1/collections/%d/share", colID)

	rec := doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial collection share get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeJSON(t, rec); body["data"] != nil {
		t.Fatalf("initial collection share should be null: %s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodPost, base, `{"expires_in_days":3,"password":" k7pw2m "}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create collection share status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := decodeJSON(t, rec)
	if created["code"] != "OK" || created["message"] != "分享链接已生成" {
		t.Fatalf("create code/message=%v/%v body=%s", created["code"], created["message"], rec.Body.String())
	}
	view := created["data"].(map[string]any)
	slug, _ := view["slug"].(string)
	if len(slug) != 16 || view["url"] != "/s/"+slug {
		t.Fatalf("slug/url=%v/%v", view["slug"], view["url"])
	}
	if view["collection_id"] != float64(colID) || view["library_id"] != nil {
		t.Fatalf("collection scope=%v", view)
	}
	if view["title"] != "分享合集" || view["item_count"] != float64(2) || view["password"] != "k7pw2m" {
		t.Fatalf("collection view fields=%v", view)
	}
	if view["media_item_id"] != nil || view["kind"] != nil || view["year"] != nil || view["poster_url"] != nil {
		t.Fatalf("collection share should have null item fields: %v", view)
	}
	expiresRaw, _ := view["expires_at"].(string)
	expires, err := time.Parse(time.RFC3339, expiresRaw)
	if err != nil {
		t.Fatalf("parse expires_at %q: %v", expiresRaw, err)
	}
	if diff := time.Until(expires) - 3*24*time.Hour; diff < -2*time.Minute || diff > 2*time.Minute {
		t.Fatalf("expires_at not ~3 days: %v", expires)
	}

	// Creating again returns the active share with SHARE_EXISTS.
	rec = doRequest(t, app, http.MethodPost, base, `{"expires_in_days":30}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second create status=%d body=%s", rec.Code, rec.Body.String())
	}
	again := decodeJSON(t, rec)
	if again["code"] != "SHARE_EXISTS" || again["message"] != "这个合集已有一条有效分享" {
		t.Fatalf("second create code/message=%v/%v", again["code"], again["message"])
	}
	againView := again["data"].(map[string]any)
	if againView["slug"] != slug || againView["password"] != "k7pw2m" || againView["expires_at"] != expiresRaw {
		t.Fatalf("second create mutated share: %v", againView)
	}

	rec = doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get collection share status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec); got["slug"] != slug || got["item_count"] != float64(2) {
		t.Fatalf("get collection share=%s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodDelete, base, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["revoked"] != true || decodeJSON(t, rec)["message"] != "分享已取消" {
		t.Fatalf("revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, base, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["revoked"] != false {
		t.Fatalf("second revoke should be idempotent: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if body := decodeJSON(t, rec); body["data"] != nil {
		t.Fatalf("collection share should be null after revoke: %s", rec.Body.String())
	}

	// Rule-driven collection item_count is computed live.
	ruleCol := collectionCreate(t, app, admin, `{"name":"动态合集","library_id":1,"rules":[{"field":"runtimes","values":["lte60"]}]}`)
	ruleID := int64(ruleCol["id"].(float64))
	ruleBase := fmt.Sprintf("/api/v1/collections/%d/share", ruleID)
	rec = doRequest(t, app, http.MethodPost, ruleBase, `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create rule share status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["item_count"] != float64(0) {
		t.Fatalf("rule share empty count=%s", rec.Body.String())
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET runtime_minutes = 50 WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, ruleBase, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get rule share status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec); got["item_count"] != float64(1) {
		t.Fatalf("rule share live count=%s", rec.Body.String())
	}

	// Validation and missing collection.
	rec = doRequest(t, app, http.MethodPost, base, `{"expires_in_days":2}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad expiry status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.expiryInvalid" {
		t.Fatalf("bad expiry key=%s", key)
	}
	rec = doRequest(t, app, http.MethodPost, base, `{"password":"abc"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short password status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.passwordLength" {
		t.Fatalf("short password key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/collections/999999/share", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.collections.missing" {
		t.Fatalf("missing collection key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/collections/abc/share", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad collection path status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	details, _ := body["details"].([]any)
	if len(details) != 1 || details[0].(map[string]any)["type"] != "int_parsing" {
		t.Fatalf("bad collection path details=%v", body["details"])
	}

	// Admin-only guard.
	rec = doRequest(t, app, http.MethodPost, base, `{}`, nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member collection share create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.auth.adminRequired" {
		t.Fatalf("member collection share key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/shares", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member shares list status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSharesListAndRevokeByID(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Create collection share, then item share (newest last).
	col := collectionCreate(t, app, admin, `{"name":"列表合集","item_ids":[1]}`)
	colID := int64(col["id"].(float64))
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/collections/%d/share", colID), `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create collection share status=%d body=%s", rec.Code, rec.Body.String())
	}
	colSlug := dataMap(t, rec)["slug"].(string)
	colShareID := int64(dataMap(t, rec)["id"].(float64))

	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/1/share", `{"password":"abcd"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create item share status=%d body=%s", rec.Code, rec.Body.String())
	}
	itemSlug := dataMap(t, rec)["slug"].(string)
	itemShareID := int64(dataMap(t, rec)["id"].(float64))

	// Expired item share on item 2 is excluded.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/2/items/2/share", `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create expired candidate status=%d body=%s", rec.Code, rec.Body.String())
	}
	expiredID := int64(dataMap(t, rec)["id"].(float64))
	past := time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE media_share SET expires_at = ? WHERE id = ?`, past, expiredID); err != nil {
		t.Fatal(err)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/shares", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("shares list status=%d body=%s", rec.Code, rec.Body.String())
	}
	arr, _ := decodeJSON(t, rec)["data"].([]any)
	if len(arr) != 2 {
		t.Fatalf("shares list len=%d body=%s", len(arr), rec.Body.String())
	}
	first := arr[0].(map[string]any)
	second := arr[1].(map[string]any)
	if first["id"] != float64(itemShareID) || first["slug"] != itemSlug || first["title"] != "某电影" || first["kind"] != "movie" || first["year"] != float64(2020) {
		t.Fatalf("first share=%v", first)
	}
	if first["media_item_id"] != float64(1) || first["collection_id"] != nil || first["item_count"] != nil || first["password"] != "abcd" {
		t.Fatalf("first item share fields=%v", first)
	}
	if second["id"] != float64(colShareID) || second["slug"] != colSlug || second["title"] != "列表合集" || second["item_count"] != float64(1) {
		t.Fatalf("second share=%v", second)
	}
	if second["collection_id"] != float64(colID) || second["media_item_id"] != nil || second["kind"] != nil || second["year"] != nil || second["poster_url"] != nil {
		t.Fatalf("second collection share fields=%v", second)
	}

	// Revoke item share by id, list shrinks.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/shares/%d", itemShareID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["revoked"] != true {
		t.Fatalf("revoke by id status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/shares", "", nil, admin...)
	arr, _ = decodeJSON(t, rec)["data"].([]any)
	if len(arr) != 1 || arr[0].(map[string]any)["id"] != float64(colShareID) {
		t.Fatalf("shares list after revoke=%s", rec.Body.String())
	}

	// Revoke by id is idempotent for an existing row.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/shares/%d", itemShareID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["revoked"] != true {
		t.Fatalf("revoke again status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Missing and invalid ids.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/shares/999999", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing share status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.missing" {
		t.Fatalf("missing share key=%s", key)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/shares/abc", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad share id status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"int_parsing"`) {
		t.Fatalf("bad share id body=%s", rec.Body.String())
	}
}
