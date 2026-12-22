package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestShareLifecycleOneActivePerItem(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	base := "/api/v1/libraries/1/items/1/share"

	rec := doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("initial get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeJSON(t, rec); body["data"] != nil {
		t.Fatalf("initial share should be null: %s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodPost, base, `{"expires_in_days":3,"password":" k7pw2m "}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	created := decodeJSON(t, rec)
	if created["code"] != "OK" {
		t.Fatalf("create code=%v body=%s", created["code"], rec.Body.String())
	}
	view := created["data"].(map[string]any)
	slug, _ := view["slug"].(string)
	if len(slug) != 16 {
		t.Fatalf("slug length=%d slug=%q", len(slug), slug)
	}
	if view["url"] != "/s/"+slug {
		t.Fatalf("url=%v want /s/%s", view["url"], slug)
	}
	if view["password"] != "k7pw2m" {
		t.Fatalf("password=%v", view["password"])
	}
	if view["title"] != "某电影" || view["kind"] != "movie" {
		t.Fatalf("item fields=%v", view)
	}
	if view["view_count"] != float64(0) {
		t.Fatalf("view_count=%v", view["view_count"])
	}
	if view["media_item_id"] != float64(1) || view["library_id"] != float64(1) {
		t.Fatalf("scope fields=%v", view)
	}
	if view["collection_id"] != nil || view["item_count"] != nil || view["last_accessed_at"] != nil {
		t.Fatalf("collection/access fields should be null: %v", view)
	}
	expiresRaw, _ := view["expires_at"].(string)
	if !strings.HasSuffix(expiresRaw, "+00:00") {
		t.Fatalf("expires_at=%q missing +00:00", expiresRaw)
	}
	expires, err := time.Parse(time.RFC3339, expiresRaw)
	if err != nil {
		t.Fatalf("parse expires_at %q: %v", expiresRaw, err)
	}
	if diff := time.Until(expires) - 3*24*time.Hour; diff < -2*time.Minute || diff > 2*time.Minute {
		t.Fatalf("expires_at not ~3 days from now: %v (diff=%v)", expires, diff)
	}
	if createdRaw, _ := view["created_at"].(string); !strings.HasSuffix(createdRaw, "+00:00") {
		t.Fatalf("created_at=%q missing +00:00", createdRaw)
	}

	var encrypted string
	if err := app.DB.SQL.QueryRow(`SELECT password_encrypted FROM media_share WHERE slug = ?`, slug).Scan(&encrypted); err != nil {
		t.Fatalf("select encrypted password: %v", err)
	}
	if !strings.HasPrefix(encrypted, "enc::") || strings.Contains(encrypted, "k7pw2m") {
		t.Fatalf("password not encrypted at rest: %q", encrypted)
	}

	// Creating again returns the same active share and keeps its password/expiry.
	rec = doRequest(t, app, http.MethodPost, base, `{"expires_in_days":30}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("second create status=%d body=%s", rec.Code, rec.Body.String())
	}
	again := decodeJSON(t, rec)
	if again["code"] != "SHARE_EXISTS" {
		t.Fatalf("second create code=%v body=%s", again["code"], rec.Body.String())
	}
	againView := again["data"].(map[string]any)
	if againView["slug"] != slug || againView["password"] != "k7pw2m" || againView["expires_at"] != expiresRaw {
		t.Fatalf("second create mutated share: %v", againView)
	}

	rec = doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	got := decodeJSON(t, rec)["data"].(map[string]any)
	if got["slug"] != slug {
		t.Fatalf("get slug=%v want %s", got["slug"], slug)
	}

	rec = doRequest(t, app, http.MethodDelete, base, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["revoked"] != true {
		t.Fatalf("first delete should revoke: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, base, "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["revoked"] != false {
		t.Fatalf("second delete should be idempotent: status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if body := decodeJSON(t, rec); body["data"] != nil {
		t.Fatalf("share should be null after revoke: %s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodPost, base, `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("recreate status=%d body=%s", rec.Code, rec.Body.String())
	}
	fresh := decodeJSON(t, rec)["data"].(map[string]any)
	if fresh["slug"] == slug || fresh["password"] != nil {
		t.Fatalf("fresh share should have new slug and no password: %v", fresh)
	}
	var version int
	if err := app.DB.SQL.QueryRow(`SELECT password_version FROM media_share WHERE slug = ?`, slug).Scan(&version); err != nil {
		t.Fatalf("select old share version: %v", err)
	}
	if version != 2 {
		t.Fatalf("revoke should bump password_version to 2, got %d", version)
	}
}

func TestShareValidationAndErrors(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	base := "/api/v1/libraries/1/items/1/share"

	rec := doRequest(t, app, http.MethodPost, base, `{"expires_in_days":2}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad days status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, key := errorFields(t, rec)
	if code != "BAD_REQUEST" || key != "errors.share.expiryInvalid" || !strings.Contains(msg, "1 天") {
		t.Fatalf("bad days code=%s key=%s msg=%q", code, key, msg)
	}

	rec = doRequest(t, app, http.MethodPost, base, `{"password":"abc"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("short password status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, key = errorFields(t, rec)
	if code != "BAD_REQUEST" || key != "errors.share.passwordLength" || !strings.Contains(msg, "4–32") {
		t.Fatalf("short password code=%s key=%s msg=%q", code, key, msg)
	}

	rec = doRequest(t, app, http.MethodPost, base, `{"password":"`+strings.Repeat("a", 65)+`"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("long password status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	details, _ := body["details"].([]any)
	if len(details) != 1 || details[0].(map[string]any)["type"] != "string_too_long" {
		t.Fatalf("long password details=%v", body["details"])
	}

	rec = doRequest(t, app, http.MethodPost, base, `{"password":123}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-string password status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, base, `{"expires_in_days":"abc"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("non-int days status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Item not in this library -> 404 itemHasNoFiles.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/2/items/1/share", `{}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("wrong library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemHasNoFiles" {
		t.Fatalf("wrong library key=%s", key)
	}
	// Missing item -> 404 itemRemoved.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/999999/share", `{}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemRemoved" {
		t.Fatalf("missing item key=%s", key)
	}
	// Missing library -> 404 configMissing.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/999999/items/1/share", `{}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("missing library key=%s", key)
	}
}

func TestShareExpiredAndExternalURL(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	base := "/api/v1/libraries/1/items/1/share"

	rec := doRequest(t, app, http.MethodPost, base, `{"expires_in_days":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	first := decodeJSON(t, rec)["data"].(map[string]any)
	slug := first["slug"].(string)
	past := time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE media_share SET expires_at = ? WHERE slug = ?`, past, slug); err != nil {
		t.Fatalf("expire share: %v", err)
	}

	rec = doRequest(t, app, http.MethodGet, base, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get expired status=%d body=%s", rec.Code, rec.Body.String())
	}
	if body := decodeJSON(t, rec); body["data"] != nil {
		t.Fatalf("expired share should not be active: %s", rec.Body.String())
	}

	if err := app.Store.SetRaw(context.Background(), "app.server", `{"external_url": "https://nas.example.com/"}`); err != nil {
		t.Fatalf("set external_url: %v", err)
	}
	rec = doRequest(t, app, http.MethodPost, base, `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("recreate after expiry status=%d body=%s", rec.Code, rec.Body.String())
	}
	second := decodeJSON(t, rec)["data"].(map[string]any)
	if second["slug"] == slug {
		t.Fatalf("expired share slug reused: %s", slug)
	}
	wantURL := fmt.Sprintf("https://nas.example.com/s/%s", second["slug"])
	if second["url"] != wantURL {
		t.Fatalf("url=%v want %s", second["url"], wantURL)
	}
}
