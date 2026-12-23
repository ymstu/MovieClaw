package httpapi

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func shareCreateItem(t *testing.T, app *App, cookies []*http.Cookie, libID, itemID int64, body string) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost,
		fmt.Sprintf("/api/v1/libraries/%d/items/%d/share", libID, itemID), body, nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create item share status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func shareCreateCollection(t *testing.T, app *App, cookies []*http.Cookie, collectionID int64, body string) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost,
		fmt.Sprintf("/api/v1/collections/%d/share", collectionID), body, nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create collection share status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func shareSlugOf(t *testing.T, view map[string]any) string {
	t.Helper()
	slug, _ := view["slug"].(string)
	if slug == "" {
		t.Fatalf("share view has no slug: %s", jsonString(view))
	}
	return slug
}

func shareCookieOf(t *testing.T, rec interface{ Result() *http.Response }) *http.Cookie {
	t.Helper()
	for _, c := range rec.Result().Cookies() {
		if c.Name == shareCookieName {
			return c
		}
	}
	return nil
}

func TestSharePublicProbeUnlockAndCookieScope(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	view := shareCreateItem(t, app, admin, 1, 1, `{"expires_in_days":3,"password":" k7pw2m "}`)
	slug := shareSlugOf(t, view)
	base := "/api/v1/share/" + slug

	// Probe hides the target until unlocked and reports expiry.
	rec := doRequest(t, app, http.MethodGet, base, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	probe := dataMap(t, rec)
	if probe["requires_password"] != true || probe["unlocked"] != false || probe["media_item_id"] != nil || probe["collection_id"] != nil {
		t.Fatalf("locked probe=%s", jsonString(probe))
	}
	if exp, _ := probe["expires_at"].(string); !strings.HasSuffix(exp, "+00:00") {
		t.Fatalf("probe expires_at=%q", exp)
	}

	// Missing share.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/share/no-such-share", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing share status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "SHARE_NOT_FOUND" || key != "errors.share.cancelled" {
		t.Fatalf("missing share code/key=%q/%q", code, key)
	}

	// Locked endpoints reject before validating their own params.
	rec = doRequest(t, app, http.MethodGet, base+"/item", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("locked item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "SHARE_LOCKED" || key != "errors.share.passwordRequired" {
		t.Fatalf("locked item code/key=%q/%q", code, key)
	}
	rec = doRequest(t, app, http.MethodGet, base+"/images/proxy", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("locked proxy status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/episodes", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("locked episodes status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unlock payload validation.
	for _, tc := range []struct {
		body string
		typ  string
		loc  string
	}{
		{`{}`, "missing", "body.password"},
		{`{"password":123}`, "string_type", "body.password"},
		{`{"password":"` + strings.Repeat("a", 65) + `"}`, "string_too_long", "body.password"},
		{`not-json`, "json_invalid", "body.0"},
	} {
		rec = doRequest(t, app, http.MethodPost, base+"/unlock", tc.body, nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("unlock %s status=%d body=%s", tc.body, rec.Code, rec.Body.String())
		}
		details := validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ {
			t.Fatalf("unlock %s details=%v", tc.body, details)
		}
		loc, _ := details[0]["location"].([]any)
		gotLoc := make([]string, 0, len(loc))
		for _, v := range loc {
			gotLoc = append(gotLoc, fmt.Sprint(v))
		}
		if strings.Join(gotLoc, ".") != tc.loc {
			t.Fatalf("unlock %s location=%v", tc.body, gotLoc)
		}
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/share/"+strings.Repeat("x", 33), "", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("long slug status=%d body=%s", rec.Code, rec.Body.String())
	}
	if details := validationDetailList(t, rec); len(details) != 1 || details[0]["type"] != "string_too_long" {
		t.Fatalf("long slug details=%v", details)
	}

	// Wrong password x5 then throttled.
	for i := 0; i < 5; i++ {
		rec = doRequest(t, app, http.MethodPost, base+"/unlock", `{"password":"nope00"}`, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("wrong password #%d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
		if code, _, key := errorFields(t, rec); code != "SHARE_PASSWORD_INVALID" || key != "errors.share.wrongPassword" {
			t.Fatalf("wrong password code/key=%q/%q", code, key)
		}
	}
	rec = doRequest(t, app, http.MethodPost, base+"/unlock", `{"password":"k7pw2m"}`, nil)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("throttled status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, msg, key := errorFields(t, rec); code != "TOO_MANY_ATTEMPTS" || key != "errors.share.rateLimited" || !strings.Contains(msg, "密码错误") {
		t.Fatalf("throttled code/msg/key=%q/%q/%q", code, msg, key)
	}
	app.Auth.ResetThrottle("share:" + slug)

	// Correct password sets the scoped cookie.
	rec = doRequest(t, app, http.MethodPost, base+"/unlock", `{"password":"k7pw2m"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	if body["message"] != "已解锁" {
		t.Fatalf("unlock message=%v", body["message"])
	}
	unlocked := dataMap(t, rec)
	if unlocked["requires_password"] != true || unlocked["unlocked"] != true || unlocked["media_item_id"] != float64(1) {
		t.Fatalf("unlock data=%s", jsonString(unlocked))
	}
	rawCookie := rec.Header().Get("Set-Cookie")
	for _, want := range []string{
		"movieclaw_share=", "Path=/api/v1/share/" + slug, "HttpOnly", "SameSite=lax", "Max-Age=",
	} {
		if !strings.Contains(rawCookie, want) {
			t.Fatalf("unlock Set-Cookie=%q missing %q", rawCookie, want)
		}
	}
	if strings.Contains(rawCookie, "Secure") {
		t.Fatalf("unlock Set-Cookie unexpectedly Secure: %q", rawCookie)
	}
	cookie := shareCookieOf(t, rec)
	if cookie == nil || cookie.Value == "" {
		t.Fatalf("unlock cookie missing: %q", rawCookie)
	}
	if cookie.MaxAge < 3*24*3600-120 || cookie.MaxAge > 3*24*3600 {
		t.Fatalf("unlock max-age=%d", cookie.MaxAge)
	}

	// Secure attribute follows config.
	app.Cfg.SessionCookieSecure = true
	rec = doRequest(t, app, http.MethodPost, base+"/unlock", `{"password":"k7pw2m"}`, nil)
	app.Cfg.SessionCookieSecure = false
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Set-Cookie"), "Secure") {
		t.Fatalf("secure unlock status=%d cookie=%q", rec.Code, rec.Header().Get("Set-Cookie"))
	}

	// Cookie unlocks this share but cannot touch business routes.
	rec = doRequest(t, app, http.MethodGet, base, "", nil, cookie)
	if rec.Code != http.StatusOK || dataMap(t, rec)["unlocked"] != true || dataMap(t, rec)["media_item_id"] != float64(1) {
		t.Fatalf("unlocked probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item", "", nil, cookie)
	if rec.Code != http.StatusOK || dataMap(t, rec)["title"] != "某电影" {
		t.Fatalf("unlocked item status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, target := range []string{
		"/api/v1/libraries",
		"/api/v1/libraries/1/items/1",
		"/api/v1/playback/resume?media_item_id=1",
	} {
		rec = doRequest(t, app, http.MethodGet, target, "", nil, cookie)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("share cookie on %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	// No-password share: unlock returns 200 without issuing a cookie.
	plain := shareCreateItem(t, app, admin, 2, 2, `{}`)
	plainSlug := shareSlugOf(t, plain)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/share/"+plainSlug+"/unlock", `{"password":""}`, nil)
	if rec.Code != http.StatusOK || rec.Header().Get("Set-Cookie") != "" {
		t.Fatalf("plain unlock status=%d cookie=%q body=%s", rec.Code, rec.Header().Get("Set-Cookie"), rec.Body.String())
	}
	plainData := dataMap(t, rec)
	if plainData["requires_password"] != false || plainData["unlocked"] != true || plainData["media_item_id"] != float64(2) {
		t.Fatalf("plain unlock data=%s", jsonString(plainData))
	}

	// Expired and revoked shares are 404 and invalidate the cookie.
	past := time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE media_share SET expires_at = ? WHERE slug = ?`, past, plainSlug); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/share/"+plainSlug, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "SHARE_EXPIRED" || key != "errors.share.expired" {
		t.Fatalf("expired code/key=%q/%q", code, key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/share/"+plainSlug+"/item", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired item status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/1/items/1/share", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base, "", nil, cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, _ := errorFields(t, rec); code != "SHARE_NOT_FOUND" {
		t.Fatalf("revoked code=%q", code)
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item", "", nil, cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked item status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSharePublicItemProjectionAndRewrites(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Local metadata assets and chapters.
	writeCollectionAsset(t, app, "1/poster.jpg", testJPEG(t, 40, 60))
	writeCollectionAsset(t, app, "1/backdrop.jpg", testJPEG(t, 80, 45))
	writeCollectionAsset(t, app, "1/chapters/1/0000000000.jpg", testJPEG(t, 16, 9))
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = '1/poster.jpg', backdrop_file = '1/backdrop.jpg' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET chapters = ?, chapter_images = ? WHERE id = 1`,
		`[{"start_ms":0,"title":"One"},{"start_ms":60000,"title":"Two"}]`,
		`[{"start_ms":0,"image":"1/chapters/1/0000000000.jpg"}]`); err != nil {
		t.Fatal(err)
	}

	view := shareCreateItem(t, app, admin, 1, 1, `{}`)
	slug := shareSlugOf(t, view)
	base := "/api/v1/share/" + slug

	rec := doRequest(t, app, http.MethodGet, base+"/item", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("share item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "/api/v1/") {
		t.Fatalf("share item leaked internal URLs: %s", rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "file_path") || strings.Contains(rec.Body.String(), "file_name\"") && strings.Contains(rec.Body.String(), "Some.Movie") {
		t.Fatalf("share item leaked file paths: %s", rec.Body.String())
	}
	item := dataMap(t, rec)
	wantKeys := []string{
		"media_item_id", "kind", "tmdb_id", "imdb_id", "douban_id", "title", "original_title",
		"year", "poster_url", "backdrop_url", "primary_aspect", "local_meta", "files", "seasons", "expires_at",
	}
	if len(item) != len(wantKeys) {
		t.Fatalf("share item keys=%v", item)
	}
	for _, k := range wantKeys {
		if _, ok := item[k]; !ok {
			t.Fatalf("share item missing %q: %s", k, jsonString(item))
		}
	}
	if item["media_item_id"] != float64(1) || item["title"] != "某电影" || item["original_title"] != "Some Movie" || item["year"] != float64(2020) || item["kind"] != "movie" {
		t.Fatalf("share item core fields=%s", jsonString(item))
	}
	poster, _ := item["poster_url"].(string)
	if !strings.HasPrefix(poster, "/share/"+slug+"/images/assets/1/poster.jpg?v=") {
		t.Fatalf("poster_url=%q", poster)
	}
	backdrop, _ := item["backdrop_url"].(string)
	if !strings.HasPrefix(backdrop, "/share/"+slug+"/images/assets/1/backdrop.jpg?v=") {
		t.Fatalf("backdrop_url=%q", backdrop)
	}
	if seasons, _ := item["seasons"].([]any); len(seasons) != 0 {
		t.Fatalf("movie seasons=%v", item["seasons"])
	}
	meta, _ := item["local_meta"].(map[string]any)
	if meta == nil || meta["plot"] != "一部用于验收的假电影。" || meta["nfo_name"] != "" {
		t.Fatalf("local_meta=%s", jsonString(meta))
	}
	files, _ := item["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("files=%v", item["files"])
	}
	file := files[0].(map[string]any)
	for _, forbidden := range []string{"file_path", "file_name", "library_id", "origin", "cloud"} {
		if _, ok := file[forbidden]; ok {
			t.Fatalf("shared file leaked %q: %s", forbidden, jsonString(file))
		}
	}
	if file["id"] != float64(1) || file["state"] != "in_place" || file["missing"] != false {
		t.Fatalf("shared file=%s", jsonString(file))
	}
	subs, _ := file["subtitle_streams"].([]any)
	if len(subs) != 1 {
		t.Fatalf("subtitle_streams=%v", file["subtitle_streams"])
	}
	sub := subs[0].(map[string]any)
	if _, has := sub["file_name"]; !has || sub["file_name"] != nil {
		t.Fatalf("subtitle file_name should be null: %s", jsonString(sub))
	}
	chapters, _ := file["chapters"].([]any)
	if len(chapters) != 2 {
		t.Fatalf("chapters=%v", file["chapters"])
	}
	firstChapter := chapters[0].(map[string]any)
	imgURL, _ := firstChapter["image_url"].(string)
	if !strings.HasPrefix(imgURL, "/share/"+slug+"/images/assets/1/chapters/1/0000000000.jpg?v=") {
		t.Fatalf("chapter image_url=%q", imgURL)
	}

	// Item share ignores the item query parameter.
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=999999", "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["media_item_id"] != float64(1) {
		t.Fatalf("item param ignored status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=abc", "", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid item param status=%d body=%s", rec.Code, rec.Body.String())
	}
	if details := validationDetailList(t, rec); len(details) != 1 || details[0]["type"] != "int_parsing" {
		t.Fatalf("invalid item details=%v", details)
	}

	// Collection endpoint on item share is 404.
	rec = doRequest(t, app, http.MethodGet, base+"/collection", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("item share collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.notCollection" {
		t.Fatalf("item share collection key=%q", key)
	}

	// View count increments only on successful item/collection reads.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/shares", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("shares list status=%d body=%s", rec.Code, rec.Body.String())
	}
	listed := decodeJSON(t, rec)["data"].([]any)
	var viewCount float64
	var lastAccessed any
	for _, raw := range listed {
		row := raw.(map[string]any)
		if row["slug"] == slug {
			viewCount, _ = row["view_count"].(float64)
			lastAccessed = row["last_accessed_at"]
		}
	}
	if viewCount != 2 || lastAccessed == nil {
		t.Fatalf("view_count=%v last_accessed_at=%v", viewCount, lastAccessed)
	}

	// TMDB fallback URLs are proxied; TV detail carries seasons and episodes.
	tv := shareCreateItem(t, app, admin, 2, 2, `{}`)
	tvSlug := shareSlugOf(t, tv)
	tvBase := "/api/v1/share/" + tvSlug
	rec = doRequest(t, app, http.MethodGet, tvBase+"/item", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv share item status=%d body=%s", rec.Code, rec.Body.String())
	}
	tvItem := dataMap(t, rec)
	wantPoster := "/share/" + tvSlug + "/images/proxy?url=" + url.QueryEscape("https://image.tmdb.org/t/p/original/fixture-poster.jpg")
	if tvItem["poster_url"] != wantPoster || tvItem["backdrop_url"] != nil {
		t.Fatalf("tv poster/backdrop=%v/%v want poster %q", tvItem["poster_url"], tvItem["backdrop_url"], wantPoster)
	}
	if tvItem["title"] != "测试剧集" || tvItem["kind"] != "tv" {
		t.Fatalf("tv item=%s", jsonString(tvItem))
	}
	seasons, _ := tvItem["seasons"].([]any)
	if len(seasons) != 1 || seasons[0] != float64(1) {
		t.Fatalf("tv seasons=%v", tvItem["seasons"])
	}
	rec = doRequest(t, app, http.MethodGet, tvBase+"/episodes?season_number=1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv share episodes status=%d body=%s", rec.Code, rec.Body.String())
	}
	epResp := dataMap(t, rec)
	if epResp["season_number"] != float64(1) {
		t.Fatalf("episodes season=%v", epResp["season_number"])
	}
	eps, _ := epResp["episodes"].([]any)
	if len(eps) != 1 {
		t.Fatalf("episodes=%v", epResp["episodes"])
	}
	ep := eps[0].(map[string]any)
	if ep["episode_number"] != float64(1) || ep["name"] != "E1" || ep["owned"] != true || ep["still_url"] != nil {
		t.Fatalf("episode=%s", jsonString(ep))
	}
	fileIDs, _ := ep["file_ids"].([]any)
	if len(fileIDs) != 1 || fileIDs[0] != float64(2) {
		t.Fatalf("episode file_ids=%v", ep["file_ids"])
	}

	// Episodes query validation.
	for _, tc := range []struct {
		target string
		typ    string
		field  string
	}{
		{tvBase + "/episodes", "missing", "season_number"},
		{tvBase + "/episodes?season_number=abc", "int_parsing", "season_number"},
		{tvBase + "/episodes?season_number=-1", "greater_than_equal", "season_number"},
		{tvBase + "/episodes?season_number=1&item=abc", "int_parsing", "item"},
	} {
		rec = doRequest(t, app, http.MethodGet, tc.target, "", nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("episodes %s status=%d body=%s", tc.target, rec.Code, rec.Body.String())
		}
		details := validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ {
			t.Fatalf("episodes %s details=%v", tc.target, details)
		}
		loc, _ := details[0]["location"].([]any)
		if len(loc) != 2 || loc[1] != tc.field {
			t.Fatalf("episodes %s location=%v", tc.target, loc)
		}
	}
}

func TestSharePublicCollectionDynamicMembers(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	col := collectionCreate(t, app, admin, `{"name":"给朋友的","item_ids":[1,2]}`)
	colID := int64(col["id"].(float64))
	share := shareCreateCollection(t, app, admin, colID, `{}`)
	slug := shareSlugOf(t, share)
	base := "/api/v1/share/" + slug

	rec := doRequest(t, app, http.MethodGet, base+"/collection", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := dataMap(t, rec)
	if list["name"] != "给朋友的" || list["item_count"] != float64(2) {
		t.Fatalf("collection data=%s", jsonString(list))
	}
	items := list["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("collection items=%v", list["items"])
	}
	first := items[0].(map[string]any)
	second := items[1].(map[string]any)
	if first["media_item_id"] != float64(1) || first["title"] != "某电影" || first["year"] != float64(2020) || first["kind"] != "movie" {
		t.Fatalf("collection item1=%s", jsonString(first))
	}
	if second["media_item_id"] != float64(2) || second["title"] != "测试剧集" || second["year"] != float64(2024) || second["kind"] != "tv" {
		t.Fatalf("collection item2=%s", jsonString(second))
	}
	wantPoster := "/share/" + slug + "/images/proxy?url=" + url.QueryEscape("https://image.tmdb.org/t/p/original/fixture-poster.jpg")
	if first["poster_url"] != wantPoster || second["poster_url"] != wantPoster {
		t.Fatalf("collection posters=%v/%v want %q", first["poster_url"], second["poster_url"], wantPoster)
	}

	// Members are readable; missing/foreign item ids are not.
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=1", "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["media_item_id"] != float64(1) {
		t.Fatalf("collection item1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=2", "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["media_item_id"] != float64(2) {
		t.Fatalf("collection item2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("collection missing item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.collectionItemRequired" {
		t.Fatalf("collection missing item key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=999999", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("outsider item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("outsider item key=%q", key)
	}

	// Removing a member closes the door immediately.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/collections/%d/items/1", colID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("remove member status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/collection", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("collection after remove status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["item_count"] != float64(1) {
		t.Fatalf("collection after remove=%s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=1", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("removed member item status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/item?item=2", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("remaining member item status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Rule-driven collections grow and shrink live.
	ruleCol := collectionCreate(t, app, admin, `{"name":"动态合集","library_id":1,"rules":[{"field":"runtimes","values":["lte60"]}]}`)
	ruleID := int64(ruleCol["id"].(float64))
	ruleShare := shareCreateCollection(t, app, admin, ruleID, `{}`)
	ruleSlug := shareSlugOf(t, ruleShare)
	ruleBase := "/api/v1/share/" + ruleSlug
	rec = doRequest(t, app, http.MethodGet, ruleBase+"/collection", "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["item_count"] != float64(0) {
		t.Fatalf("rule collection initial status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, ruleBase+"/item?item=1", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("rule item before match status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET runtime_minutes = 50 WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, ruleBase+"/collection", "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["item_count"] != float64(1) {
		t.Fatalf("rule collection after match status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, ruleBase+"/item?item=1", "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["title"] != "某电影" {
		t.Fatalf("rule item after match status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET runtime_minutes = 100 WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, ruleBase+"/item?item=1", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("rule item after rule change status=%d body=%s", rec.Code, rec.Body.String())
	}

	// View count includes successful collection/item opens (3 collection + 2 item = 5).
	rec = doRequest(t, app, http.MethodGet, "/api/v1/shares", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("shares list status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, raw := range decodeJSON(t, rec)["data"].([]any) {
		row := raw.(map[string]any)
		if row["slug"] == slug && row["view_count"] != float64(5) {
			t.Fatalf("collection share view_count=%v", row["view_count"])
		}
		if row["slug"] == ruleSlug && row["view_count"] != float64(3) {
			t.Fatalf("rule share view_count=%v", row["view_count"])
		}
	}
}

func TestSharePublicImagesArtworkAssetPeopleThumb(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Local media fixtures for artwork and thumbnails.
	root1 := t.TempDir()
	dir1 := filepath.Join(root1, "Movie (2020)")
	if err := os.MkdirAll(dir1, 0o755); err != nil {
		t.Fatal(err)
	}
	video1 := writeMediaFile(t, dir1, "movie.mkv", []byte("video1"))
	writeMediaFile(t, dir1, "movie-poster.jpg", []byte("sidecar-poster"))
	writeMediaFile(t, dir1, "movie-fanart.png", []byte("sidecar-fanart"))
	writeMediaFile(t, dir1, "movie-thumb.jpg", []byte("thumb-1"))
	if _, err := app.DB.SQL.Exec(`UPDATE library SET root_paths = ? WHERE id = 1`, fmt.Sprintf(`[%q]`, root1)); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, 1, video1, "mkv")

	root2 := t.TempDir()
	dir2 := filepath.Join(root2, "Show (2024)")
	if err := os.MkdirAll(dir2, 0o755); err != nil {
		t.Fatal(err)
	}
	video2 := writeMediaFile(t, dir2, "episode.mkv", []byte("video2"))
	writeMediaFile(t, dir2, "episode-thumb.jpg", []byte("thumb-2"))
	if _, err := app.DB.SQL.Exec(`UPDATE library SET root_paths = ? WHERE id = 2`, fmt.Sprintf(`[%q]`, root2)); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, 2, video2, "mkv")

	// Hidden library with a second file row for item 1 (tests thumb library visibility).
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO library (id, created_at, updated_at, name, kind, root_paths, is_default, write_media_assets, match_rules, sort_order, auto_clear_missing, stats_item_count, stats_episode_count, stats_file_count, stats_total_size_bytes, stats_unidentified_count, stats_missing_count, stats_ignored_count, stats_refreshed_at, realtime_watch, scrape_overrides, source, generate_thumbnails, exclude_from_home, access_mode, admin_visible, extract_chapter_images, auto_series_collections, keep_local, source_config, last_source_sync_at)
VALUES (3, ?, ?, '隐藏库', 'movie', '[]', 0, 1, '[]', 2, 0, 0, 0, 0, 0, 0, 0, 0, NULL, 0, NULL, 'tmdb', 1, 0, 'selected', 0, 0, 0, 0, NULL, NULL)`, now, now); err != nil {
		t.Fatal(err)
	}
	hiddenDir := t.TempDir()
	hiddenVideo := writeMediaFile(t, hiddenDir, "hidden.mkv", []byte("hidden-video"))
	writeMediaFile(t, hiddenDir, "hidden-thumb.jpg", []byte("thumb-hidden"))
	item1 := int64(1)
	hiddenFile := insertLibraryFile(t, app, 3, &item1, hiddenVideo, 1, "mkv", nil)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET media_item_id = 1 WHERE id = ?`, hiddenFile); err != nil {
		t.Fatal(err)
	}

	// Metadata assets and people avatar.
	writeCollectionAsset(t, app, "1/poster.jpg", []byte("asset:1/poster.jpg"))
	writeCollectionAsset(t, app, "1/chapters/1/0000000000.jpg", []byte("asset:chapter"))
	writeCollectionAsset(t, app, "2/poster.jpg", []byte("asset:2/poster.jpg"))
	writeCollectionAsset(t, app, "3/poster.jpg", []byte("asset:3/poster.jpg"))
	peopleDir := filepath.Join(app.Cfg.MetadataDir, "people", "original", "ab")
	if err := os.MkdirAll(peopleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peopleDir, "abcdef.jpg"), []byte("avatar"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Outsider item in library 1, not in the collection.
	outsiderID := insertTmdbItem(t, app, 1, "圈外的", 2024)
	outsiderDir := filepath.Join(root1, "Outsider (2024)")
	if err := os.MkdirAll(outsiderDir, 0o755); err != nil {
		t.Fatal(err)
	}
	outsiderVideo := writeMediaFile(t, outsiderDir, "outsider.mkv", []byte("outsider"))
	writeMediaFile(t, outsiderDir, "outsider-thumb.jpg", []byte("thumb-outsider"))
	writeMediaFile(t, outsiderDir, "outsider-poster.jpg", []byte("outsider-poster"))
	outsiderFile := insertLibraryFile(t, app, 1, &outsiderID, outsiderVideo, 1, "mkv", nil)

	itemShare := shareCreateItem(t, app, admin, 1, 1, `{}`)
	itemSlug := shareSlugOf(t, itemShare)
	itemBase := "/api/v1/share/" + itemSlug

	// Artwork: sidecar lookup, fanart, validation, and scope.
	rec := doRequest(t, app, http.MethodGet, itemBase+"/artwork", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "sidecar-poster" {
		t.Fatalf("share artwork status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("Cache-Control") != "private, max-age=3600" {
		t.Fatalf("share artwork headers ct=%q cc=%q", rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	rec = doRequest(t, app, http.MethodGet, itemBase+"/artwork?kind=fanart&w=200&item=999999", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "sidecar-fanart" || rec.Header().Get("Content-Type") != "image/png" {
		t.Fatalf("share fanart status=%d body=%q ct=%q", rec.Code, rec.Body.String(), rec.Header().Get("Content-Type"))
	}
	for _, target := range []string{
		itemBase + "/artwork?kind=bad",
		itemBase + "/artwork?w=0",
		itemBase + "/artwork?item=abc",
	} {
		rec = doRequest(t, app, http.MethodGet, target, "", nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("share artwork %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	// Asset: covered item passes, other items and bad paths fail.
	rec = doRequest(t, app, http.MethodGet, itemBase+"/images/assets/1/poster.jpg", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "asset:1/poster.jpg" {
		t.Fatalf("share asset status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "public, max-age=86400" || rec.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("share asset headers cc=%q ct=%q", rec.Header().Get("Cache-Control"), rec.Header().Get("Content-Type"))
	}
	for _, tc := range []struct {
		target string
		status int
		key    string
	}{
		{itemBase + "/images/assets/2/poster.jpg", http.StatusNotFound, "errors.library.itemMissing"},
		{itemBase + "/images/assets/abc/poster.jpg", http.StatusNotFound, "errors.share.artworkMissing"},
		{itemBase + "/images/assets/1/missing.jpg", http.StatusNotFound, "errors.images.assetMissing"},
	} {
		rec = doRequest(t, app, http.MethodGet, tc.target, "", nil)
		if rec.Code != tc.status {
			t.Fatalf("share asset %s status=%d body=%s", tc.target, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != tc.key {
			t.Fatalf("share asset %s key=%q want %q", tc.target, key, tc.key)
		}
	}
	for _, target := range []string{
		itemBase + "/images/assets/1/poster.jpg?v=" + strings.Repeat("x", 33),
		itemBase + "/images/assets/1/poster.jpg?variant=bad",
		itemBase + "/images/assets/1/poster.jpg?w=10001",
	} {
		rec = doRequest(t, app, http.MethodGet, target, "", nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("share asset %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	// People avatar.
	rec = doRequest(t, app, http.MethodGet, itemBase+"/images/people/original/ab/abcdef.jpg", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "avatar" {
		t.Fatalf("share avatar status=%d body=%q", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("share avatar cache-control=%q", rec.Header().Get("Cache-Control"))
	}
	rec = doRequest(t, app, http.MethodGet, itemBase+"/images/people/original/ab/missing.jpg", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing share avatar status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.images.avatarMissing" {
		t.Fatalf("missing share avatar key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, itemBase+"/images/people/original/ab/abcdef.jpg?w=0", "", nil)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad avatar w status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Thumb: item share rejects files from another library.
	rec = doRequest(t, app, http.MethodGet, itemBase+"/files/1/thumb", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "thumb-1" {
		t.Fatalf("share thumb status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "private, max-age=3600" {
		t.Fatalf("share thumb cache-control=%q", rec.Header().Get("Cache-Control"))
	}
	rec = doRequest(t, app, http.MethodGet, itemBase+"/files/2/thumb", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-library share thumb status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.fileMissing" {
		t.Fatalf("cross-library share thumb key=%q", key)
	}
	for _, target := range []string{
		itemBase + "/files/abc/thumb",
		itemBase + "/files/1/thumb?w=abc",
		itemBase + "/files/1/thumb?w=10001",
	} {
		rec = doRequest(t, app, http.MethodGet, target, "", nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("share thumb %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	rec = doRequest(t, app, http.MethodGet, itemBase+"/files/999/thumb", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file thumb status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.fileMissing" {
		t.Fatalf("missing file thumb key=%q", key)
	}

	// Collection share: artwork/asset for members, outsider rejected, hidden library thumb rejected.
	col := collectionCreate(t, app, admin, `{"name":"图片合集","item_ids":[1,2]}`)
	colID := int64(col["id"].(float64))
	colShare := shareCreateCollection(t, app, admin, colID, `{}`)
	colSlug := shareSlugOf(t, colShare)
	colBase := "/api/v1/share/" + colSlug
	rec = doRequest(t, app, http.MethodGet, colBase+"/artwork?item=2", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("item2 has no local artwork status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.localArtworkMissing" {
		t.Fatalf("item2 missing artwork key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/artwork", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("collection artwork without item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.share.collectionItemRequired" {
		t.Fatalf("collection artwork missing item key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/artwork?item="+fmt.Sprint(outsiderID), "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("outsider artwork status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("outsider artwork key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/images/assets/2/poster.jpg", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "asset:2/poster.jpg" {
		t.Fatalf("collection item2 asset status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/images/assets/"+fmt.Sprint(outsiderID)+"/poster.jpg", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("collection outsider asset status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("collection outsider asset key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/files/2/thumb", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "thumb-2" {
		t.Fatalf("collection thumb2 status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/files/"+fmt.Sprint(outsiderFile)+"/thumb", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("collection outsider thumb status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("collection outsider thumb key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/files/"+fmt.Sprint(hiddenFile)+"/thumb", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("collection hidden-library thumb status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("collection hidden-library thumb key=%q", key)
	}
}

type shareProxyRoundTrip func(*http.Request) (*http.Response, error)

func (f shareProxyRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func shareProxyTestResponse(status int, contentType, body string, headers map[string]string) *http.Response {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	for k, v := range headers {
		h.Set(k, v)
	}
	return &http.Response{
		StatusCode: status,
		Status:     fmt.Sprintf("%d %s", status, http.StatusText(status)),
		Header:     h,
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestSharePublicImageProxy(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	origResolve := shareProxyResolve
	origClient := shareProxyClient
	origMax := shareProxyMaxBytes
	defer func() {
		shareProxyResolve = origResolve
		shareProxyClient = origClient
		shareProxyMaxBytes = origMax
	}()
	shareProxyMaxBytes = 10

	shareProxyResolve = func(_ context.Context, host string) ([]net.IP, error) {
		switch host {
		case "img.example.com", "img3.doubanio.com", "image.tmdb.org", "redirect.example.com":
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		case "intranet.evil.example":
			return []net.IP{net.ParseIP("10.0.0.8")}, nil
		case "mixed.evil.example":
			return []net.IP{net.ParseIP("93.184.216.34"), net.ParseIP("192.168.1.5")}, nil
		case "mapped.evil.example":
			return []net.IP{net.ParseIP("::ffff:192.168.1.5")}, nil
		case "fakeip.local-proxy.com":
			return []net.IP{net.ParseIP("198.18.31.22")}, nil
		case "dnsfail.example":
			return nil, fmt.Errorf("no such host")
		}
		return nil, fmt.Errorf("no such host")
	}

	var seen []*http.Request
	shareProxyClient = &http.Client{
		Timeout:       5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
		Transport: shareProxyRoundTrip(func(req *http.Request) (*http.Response, error) {
			seen = append(seen, req.Clone(context.Background()))
			switch req.URL.Host {
			case "img3.doubanio.com":
				if req.Header.Get("Referer") != "https://m.douban.com/" {
					return nil, fmt.Errorf("bad douban referer %q", req.Header.Get("Referer"))
				}
				if !strings.Contains(req.Header.Get("Accept"), "image/webp") {
					return nil, fmt.Errorf("bad accept %q", req.Header.Get("Accept"))
				}
				if !strings.HasPrefix(req.Header.Get("User-Agent"), "Mozilla/5.0") {
					return nil, fmt.Errorf("bad ua %q", req.Header.Get("User-Agent"))
				}
				return shareProxyTestResponse(200, "image/jpeg; charset=binary", "jpeg", nil), nil
			case "image.tmdb.org":
				if req.Header.Get("Referer") != "https://image.tmdb.org/" {
					return nil, fmt.Errorf("bad tmdb referer %q", req.Header.Get("Referer"))
				}
				switch req.URL.Path {
				case "/ok.png":
					return shareProxyTestResponse(200, "image/png", "png", nil), nil
				case "/redirect":
					return shareProxyTestResponse(302, "", "", map[string]string{"Location": "https://img3.doubanio.com/a.jpg"}), nil
				case "/evilredirect":
					return shareProxyTestResponse(302, "", "", map[string]string{"Location": "https://intranet.evil.example/a.jpg"}), nil
				case "/loop":
					return shareProxyTestResponse(302, "", "", map[string]string{"Location": "https://image.tmdb.org/loop"}), nil
				case "/html":
					return shareProxyTestResponse(200, "text/html", "<html>", nil), nil
				case "/big":
					return shareProxyTestResponse(200, "image/png", strings.Repeat("x", 20), nil), nil
				case "/bigheader":
					return shareProxyTestResponse(200, "image/png", "png", map[string]string{"Content-Length": "20"}), nil
				case "/status500":
					return shareProxyTestResponse(500, "image/png", "png", nil), nil
				case "/redirect-missing":
					return shareProxyTestResponse(302, "", "", nil), nil
				case "/redirect-empty":
					return shareProxyTestResponse(302, "", "", map[string]string{"Location": ""}), nil
				case "/err":
					return nil, fmt.Errorf("upstream exploded")
				}
			case "fakeip.local-proxy.com":
				return shareProxyTestResponse(200, "image/png", "png", nil), nil
			}
			return shareProxyTestResponse(404, "", "", nil), nil
		}),
	}

	// A locked share rejects before validating the proxy URL.
	locked := shareCreateItem(t, app, admin, 2, 2, `{"password":"abcd"}`)
	lockedSlug := shareSlugOf(t, locked)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/share/"+lockedSlug+"/images/proxy", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("locked proxy status=%d body=%s", rec.Code, rec.Body.String())
	}

	view := shareCreateItem(t, app, admin, 1, 1, `{}`)
	slug := shareSlugOf(t, view)
	base := "/api/v1/share/" + slug + "/images/proxy"

	// Query validation.
	for _, tc := range []struct {
		target string
		typ    string
	}{
		{base, "missing"},
		{base + "?url=", "string_too_short"},
		{base + "?url=" + strings.Repeat("a", 2049), "string_too_long"},
		{base + "?url=https%3A%2F%2Fimage.tmdb.org%2Fok.png&variant=bad", "literal_error"},
		{base + "?url=https%3A%2F%2Fimage.tmdb.org%2Fok.png&w=0", "greater_than_equal"},
	} {
		rec = doRequest(t, app, http.MethodGet, tc.target, "", nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("proxy %s status=%d body=%s", tc.target, rec.Code, rec.Body.String())
		}
		if details := validationDetailList(t, rec); len(details) != 1 || details[0]["type"] != tc.typ {
			t.Fatalf("proxy %s details=%v", tc.target, details)
		}
	}

	// SSRF and URL validation.
	for _, tc := range []struct {
		rawURL string
		key    string
	}{
		{"ftp://img.example.com/a.jpg", "errors.images.urlInvalid"},
		{"https://127.0.0.1/a.jpg", "errors.images.ipForbidden"},
		{"https://[::1]/a.jpg", "errors.images.ipForbidden"},
		{"https://img.example.com:8443/a.jpg", "errors.images.portInvalid"},
		{"https://user:pass@img.example.com/a.jpg", "errors.images.urlInvalid"},
		{"https://intranet.evil.example/a.jpg", "errors.images.privateAddress"},
		{"https://mixed.evil.example/a.jpg", "errors.images.privateAddress"},
		{"https://mapped.evil.example/a.jpg", "errors.images.privateAddress"},
	} {
		rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape(tc.rawURL), "", nil)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("proxy %s status=%d body=%s", tc.rawURL, rec.Code, rec.Body.String())
		}
		if code, _, key := errorFields(t, rec); code != "BAD_REQUEST" || key != tc.key {
			t.Fatalf("proxy %s code/key=%q/%q want %q", tc.rawURL, code, key, tc.key)
		}
	}
	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://dnsfail.example/a.jpg"), "", nil)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("dns fail status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "UPSTREAM_ERROR" || key != "errors.images.dnsFailed" {
		t.Fatalf("dns fail code/key=%q/%q", code, key)
	}

	// Successful fetch with provider headers and normalized content-type.
	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://img3.doubanio.com/a.jpg")+"&w=200&variant=poster-card", "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "jpeg" {
		t.Fatalf("proxy douban status=%d body=%q", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("Content-Type") != "image/jpeg" || rec.Header().Get("Cache-Control") != "public, max-age=31536000, immutable" {
		t.Fatalf("proxy douban headers ct=%q cc=%q", rec.Header().Get("Content-Type"), rec.Header().Get("Cache-Control"))
	}
	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org/ok.png"), "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "png" {
		t.Fatalf("proxy tmdb status=%d body=%q", rec.Code, rec.Body.String())
	}
	// Fake-IP DNS resolution is allowed through.
	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://fakeip.local-proxy.com/a.png"), "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "png" {
		t.Fatalf("proxy fakeip status=%d body=%q", rec.Code, rec.Body.String())
	}
	// Redirects are followed and revalidated per hop.
	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org/redirect"), "", nil)
	if rec.Code != http.StatusOK || rec.Body.String() != "jpeg" {
		t.Fatalf("proxy redirect status=%d body=%q", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org/evilredirect"), "", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("proxy evil redirect status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.images.privateAddress" {
		t.Fatalf("evil redirect key=%q", key)
	}
	// Upstream error mapping.
	for _, tc := range []struct {
		path string
		key  string
	}{
		{"/loop", "errors.images.tooManyRedirects"},
		{"/html", "errors.images.contentTypeInvalid"},
		{"/big", "errors.images.proxySizeLimit"},
		{"/bigheader", "errors.images.proxySizeLimit"},
		{"/status500", "errors.images.remoteLoadFailed"},
		{"/redirect-missing", "errors.images.contentTypeInvalid"},
		{"/redirect-empty", "errors.images.redirectTargetMissing"},
		{"/err", "errors.images.remoteLoadFailed"},
	} {
		rec = doRequest(t, app, http.MethodGet, base+"?url="+url.QueryEscape("https://image.tmdb.org"+tc.path), "", nil)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("proxy %s status=%d body=%s", tc.path, rec.Code, rec.Body.String())
		}
		if code, _, key := errorFields(t, rec); code != "UPSTREAM_ERROR" || key != tc.key {
			t.Fatalf("proxy %s code/key=%q/%q want %q", tc.path, code, key, tc.key)
		}
	}
	if len(seen) == 0 {
		t.Fatal("proxy never reached upstream transport")
	}
}
