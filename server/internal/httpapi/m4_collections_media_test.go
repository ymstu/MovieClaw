package httpapi

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func writeCollectionAsset(t *testing.T, app *App, rel string, data []byte) string {
	t.Helper()
	full := filepath.Join(app.Cfg.MetadataDir, "images", filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(full, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return full
}

func collectionCreate(t *testing.T, app *App, cookies []*http.Cookie, body string) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/collections", body, nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create collection status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func TestCollectionCoverCollageETagAndWidth(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	writeCollectionAsset(t, app, "1/poster.jpg", testJPEG(t, 120, 180))
	writeCollectionAsset(t, app, "2/poster.jpg", testJPEG(t, 120, 180))
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = '1/poster.jpg', poster_blur = 'blur1' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = '2/poster.jpg' WHERE media_item_id = 2`); err != nil {
		t.Fatal(err)
	}
	view := collectionCreate(t, app, admin, `{"name":"封面合集","item_ids":[1,2]}`)
	colID := int64(view["id"].(float64))

	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover", colID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cover status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("cover content-type=%q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, no-cache" {
		t.Fatalf("cover cache-control=%q", cc)
	}
	etag := rec.Header().Get("ETag")
	if len(etag) < 4 || !strings.HasPrefix(etag, `"`) || !strings.HasSuffix(etag, `"`) {
		t.Fatalf("cover etag=%q", etag)
	}
	img, err := jpeg.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode cover jpeg: %v", err)
	}
	if img.Bounds().Dx() != 1260 || img.Bounds().Dy() != 600 {
		t.Fatalf("cover dimensions=%dx%d", img.Bounds().Dx(), img.Bounds().Dy())
	}

	notModified := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover", colID), "", map[string]string{"If-None-Match": etag}, admin...)
	if notModified.Code != http.StatusNotModified || notModified.Body.Len() != 0 {
		t.Fatalf("if-none-match status=%d len=%d", notModified.Code, notModified.Body.Len())
	}

	wide := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover?w=400", colID), "", nil, admin...)
	if wide.Code != http.StatusOK {
		t.Fatalf("cover w=400 status=%d body=%s", wide.Code, wide.Body.String())
	}
	wantEtag := strings.TrimSuffix(etag, `"`) + `-w400"`
	if got := wide.Header().Get("ETag"); got != wantEtag {
		t.Fatalf("cover w etag=%q want %q", got, wantEtag)
	}
	wideImg, err := jpeg.Decode(bytes.NewReader(wide.Body.Bytes()))
	if err != nil {
		t.Fatalf("decode wide cover: %v", err)
	}
	if wideImg.Bounds().Dx() != 480 || wideImg.Bounds().Dy() != 229 {
		t.Fatalf("wide cover dimensions=%dx%d", wideImg.Bounds().Dx(), wideImg.Bounds().Dy())
	}

	// Changing the chosen cover order changes the material fingerprint.
	if _, err := app.DB.SQL.Exec(`UPDATE collection SET cover_item_id = 2 WHERE id = ?`, colID); err != nil {
		t.Fatal(err)
	}
	rec2 := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover", colID), "", nil, admin...)
	if rec2.Code != http.StatusOK {
		t.Fatalf("cover after cover_item_id status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if rec2.Header().Get("ETag") == etag {
		t.Fatalf("cover etag should change after cover_item_id reorder")
	}

	// Invalid width and unavailable cover.
	for _, target := range []string{
		fmt.Sprintf("/api/v1/collections/%d/cover?w=0", colID),
		fmt.Sprintf("/api/v1/collections/%d/cover?w=10001", colID),
		fmt.Sprintf("/api/v1/collections/%d/cover?w=abc", colID),
	} {
		bad := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if bad.Code != http.StatusUnprocessableEntity {
			t.Fatalf("cover query %s status=%d body=%s", target, bad.Code, bad.Body.String())
		}
	}
	empty := collectionCreate(t, app, admin, `{"name":"空封面","library_id":1,"rules":[{"field":"genres","values":[999999]}]}`)
	emptyID := int64(empty["id"].(float64))
	missing := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover", emptyID), "", nil, admin...)
	if missing.Code != http.StatusNotFound {
		t.Fatalf("unavailable cover status=%d body=%s", missing.Code, missing.Body.String())
	}
	if _, _, key := errorFields(t, missing); key != "errors.collections.coverUnavailable" {
		t.Fatalf("unavailable cover key=%s", key)
	}

	// Private collections are invisible to other members.
	priv := collectionCreate(t, app, admin, `{"name":"私有封面","item_ids":[1],"visibility":"private"}`)
	privID := int64(priv["id"].(float64))
	member := memberCookies(t, app)
	denied := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover", privID), "", nil, member...)
	if denied.Code != http.StatusNotFound {
		t.Fatalf("private cover status=%d body=%s", denied.Code, denied.Body.String())
	}

	// Content limit drops restricted members and makes the cover unavailable.
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = 0, allow_unrated = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	restricted := memberCookies(t, app)
	restrictedRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/cover", colID), "", nil, restricted...)
	if restrictedRec.Code != http.StatusNotFound {
		t.Fatalf("restricted cover status=%d body=%s", restrictedRec.Code, restrictedRec.Body.String())
	}
	if _, _, key := errorFields(t, restrictedRec); key != "errors.collections.coverUnavailable" {
		t.Fatalf("restricted cover key=%s", key)
	}
}

func TestCollectionGalleryOrderPagingAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	view := collectionCreate(t, app, admin, `{"name":"图廊合集","item_ids":[1,2]}`)
	colID := int64(view["id"].(float64))

	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/gallery", colID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("gallery status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	arr, _ := body["data"].([]any)
	if len(arr) != 2 {
		t.Fatalf("gallery groups=%d body=%s", len(arr), rec.Body.String())
	}
	first := arr[0].(map[string]any)
	second := arr[1].(map[string]any)
	if first["media_item_id"] != float64(1) || first["library_id"] != float64(1) || first["kind"] != "movie" || first["title"] != "某电影" || first["year"] != float64(2020) || first["is_favorite"] != true {
		t.Fatalf("first gallery group=%s", jsonString(first))
	}
	if second["media_item_id"] != float64(2) || second["library_id"] != float64(2) || second["kind"] != "tv" || second["is_favorite"] != false {
		t.Fatalf("second gallery group=%s", jsonString(second))
	}
	images, _ := first["images"].([]any)
	if len(images) == 0 {
		t.Fatalf("first gallery group should have images: %s", jsonString(first))
	}
	if images[0].(map[string]any)["kind"] != "poster" {
		t.Fatalf("first gallery image=%v", images[0])
	}

	// Member sees the household collection but no favorite flag.
	memRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/gallery", colID), "", nil, member...)
	if memRec.Code != http.StatusOK {
		t.Fatalf("member gallery status=%d body=%s", memRec.Code, memRec.Body.String())
	}
	memArr := decodeJSON(t, memRec)["data"].([]any)
	if len(memArr) != 2 || memArr[0].(map[string]any)["is_favorite"] != false {
		t.Fatalf("member gallery=%s", memRec.Body.String())
	}

	// Paging is by work count.
	page := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/gallery?limit=1&offset=1", colID), "", nil, admin...)
	if page.Code != http.StatusOK {
		t.Fatalf("gallery page status=%d body=%s", page.Code, page.Body.String())
	}
	pageArr := decodeJSON(t, page)["data"].([]any)
	if len(pageArr) != 1 || pageArr[0].(map[string]any)["media_item_id"] != float64(2) {
		t.Fatalf("gallery page=%s", page.Body.String())
	}

	// Explicit sort/order uses the same order as items.list.
	desc := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/gallery?sort=release_date&order=desc", colID), "", nil, admin...)
	if desc.Code != http.StatusOK {
		t.Fatalf("gallery desc status=%d body=%s", desc.Code, desc.Body.String())
	}
	descArr := decodeJSON(t, desc)["data"].([]any)
	if len(descArr) != 2 || descArr[0].(map[string]any)["media_item_id"] != float64(2) || descArr[1].(map[string]any)["media_item_id"] != float64(1) {
		t.Fatalf("gallery desc=%s", desc.Body.String())
	}

	for _, target := range []string{
		fmt.Sprintf("/api/v1/collections/%d/gallery?limit=0", colID),
		fmt.Sprintf("/api/v1/collections/%d/gallery?limit=101", colID),
		fmt.Sprintf("/api/v1/collections/%d/gallery?offset=-1", colID),
		fmt.Sprintf("/api/v1/collections/%d/gallery?sort=probing", colID),
		fmt.Sprintf("/api/v1/collections/%d/gallery?order=up", colID),
	} {
		bad := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if bad.Code != http.StatusUnprocessableEntity {
			t.Fatalf("gallery query %s status=%d body=%s", target, bad.Code, bad.Body.String())
		}
	}

	priv := collectionCreate(t, app, admin, `{"name":"私有图廊","item_ids":[1],"visibility":"private"}`)
	privID := int64(priv["id"].(float64))
	denied := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/gallery", privID), "", nil, member...)
	if denied.Code != http.StatusNotFound {
		t.Fatalf("private gallery status=%d body=%s", denied.Code, denied.Body.String())
	}
}

func TestCollectionSeriesLazySnapshotOwnedAndSubscribed(t *testing.T) {
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		if r.URL.Path != "/3/collection/1241" {
			t.Errorf("unexpected tmdb path %s", r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("language") == "" {
			t.Errorf("missing language query")
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
  "poster_path": "/series.jpg",
  "parts": [
    {"id": 301, "title": "缺片", "release_date": "2021-01-01", "poster_path": "/301.jpg"},
    {"id": 300, "title": "某电影", "release_date": "2020-05-01", "poster_path": "/300.jpg"},
    {"id": 302, "title": "无日期", "name": "无日期", "release_date": "", "poster_path": null}
  ]
}`))
	}))
	defer server.Close()
	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE_URL", server.URL)
	t.Setenv("TMDB_IMAGE_BASE_URL", "https://img.test/t/p")

	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	writeCollectionAsset(t, app, "1/poster.jpg", testJPEG(t, 60, 90))
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = '1/poster.jpg', series_key = 'tmdb:1241' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	now := "2026-01-01 00:00:00.000000"
	if _, err := app.DB.SQL.Exec(`INSERT INTO collection
(id, name, library_id, rules, sort, visibility, member_id, builtin, position, hidden, created_at, updated_at, created_by_member_id)
VALUES (700, '测试系列', 1, '[{"field":"series_key","op":"any_of","values":["tmdb:1241"]}]', 'title', 'household', 0, 'series:tmdb:1241:1', 0, 0, ?, ?, 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO subscription
(created_at, updated_at, media_item_id, kind, selected_seasons, follow_future, status, library_id, created_by_member_id, selection_mode, smart_policy)
VALUES (?, ?, 1, 'movie', '[]', 0, 'active', 1, NULL, 'smart', '{}')`, now, now); err != nil {
		t.Fatalf("insert subscription: %v", err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/collections/700/series", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("series status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	if view["series_name"] != "测试系列" || view["available"] != true || view["owned_count"] != float64(1) || view["total"] != float64(3) {
		t.Fatalf("series view=%s", jsonString(view))
	}
	if view["image_url"] != "https://img.test/t/p/w500/series.jpg" {
		t.Fatalf("series image_url=%v", view["image_url"])
	}
	parts, _ := view["parts"].([]any)
	if len(parts) != 3 {
		t.Fatalf("series parts=%v", view["parts"])
	}
	p0 := parts[0].(map[string]any)
	p1 := parts[1].(map[string]any)
	p2 := parts[2].(map[string]any)
	if p0["tmdb_id"] != float64(300) || p0["title"] != "某电影" || p0["release_date"] != "2020-05-01" || p0["media_item_id"] != float64(1) || p0["subscribed"] != true {
		t.Fatalf("part0=%s", jsonString(p0))
	}
	if !strings.HasPrefix(p0["poster_url"].(string), "/images/assets/1/poster.jpg?v=") {
		t.Fatalf("part0 poster=%v", p0["poster_url"])
	}
	if p1["tmdb_id"] != float64(301) || p1["release_date"] != "2021-01-01" || p1["media_item_id"] != nil || p1["subscribed"] != false || p1["poster_url"] != "https://img.test/t/p/w500/301.jpg" {
		t.Fatalf("part1=%s", jsonString(p1))
	}
	if p2["tmdb_id"] != float64(302) || p2["release_date"] != nil || p2["poster_url"] != nil || p2["media_item_id"] != nil {
		t.Fatalf("part2=%s", jsonString(p2))
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("tmdb calls=%d want 1", calls)
	}

	var partsRaw, imageRaw string
	if err := app.DB.SQL.QueryRow(`SELECT series_parts, series_image FROM collection WHERE id = 700`).Scan(&partsRaw, &imageRaw); err != nil {
		t.Fatal(err)
	}
	if imageRaw != "/series.jpg" || !strings.Contains(partsRaw, `"tmdb_id":300`) {
		t.Fatalf("persisted series snapshot parts=%s image=%s", partsRaw, imageRaw)
	}

	// Second request reads the snapshot without calling TMDB again.
	again := doRequest(t, app, http.MethodGet, "/api/v1/collections/700/series", "", nil, admin...)
	if again.Code != http.StatusOK {
		t.Fatalf("series again status=%d body=%s", again.Code, again.Body.String())
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("tmdb calls after snapshot=%d want 1", calls)
	}
	if dataMap(t, again)["owned_count"] != float64(1) {
		t.Fatalf("series again=%s", again.Body.String())
	}

	// Non-series and non-TMDB series.
	user := collectionCreate(t, app, admin, `{"name":"普通合集","item_ids":[1]}`)
	userID := int64(user["id"].(float64))
	userRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/collections/%d/series", userID), "", nil, admin...)
	if userRec.Code != http.StatusOK {
		t.Fatalf("user series status=%d body=%s", userRec.Code, userRec.Body.String())
	}
	uv := dataMap(t, userRec)
	if uv["available"] != false || uv["series_name"] != nil || uv["owned_count"] != float64(0) || uv["total"] != float64(0) {
		t.Fatalf("user series view=%s", jsonString(uv))
	}
	if parts, _ := uv["parts"].([]any); len(parts) != 0 {
		t.Fatalf("user series parts=%v", uv["parts"])
	}

	if _, err := app.DB.SQL.Exec(`INSERT INTO collection
(id, name, library_id, rules, sort, visibility, member_id, builtin, position, hidden, created_at, updated_at, created_by_member_id)
VALUES (90001, '本地系列', 1, '[{"field":"series_key","values":["name:本地"]}]', 'title', 'household', 0, 'series:name:本地:1', 0, 0, ?, ?, 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	localRec := doRequest(t, app, http.MethodGet, "/api/v1/collections/90001/series", "", nil, admin...)
	if localRec.Code != http.StatusOK {
		t.Fatalf("local series status=%d body=%s", localRec.Code, localRec.Body.String())
	}
	lv := dataMap(t, localRec)
	if lv["available"] != false || lv["series_name"] != "本地系列" || lv["total"] != float64(0) {
		t.Fatalf("local series view=%s", jsonString(lv))
	}
	if atomic.LoadInt32(&calls) != 1 {
		t.Fatalf("local series should not call tmdb, calls=%d", calls)
	}

	// Upstream failure degrades to unavailable without writing a snapshot.
	failServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer failServer.Close()
	t.Setenv("TMDB_API_BASE_URL", failServer.URL)
	if _, err := app.DB.SQL.Exec(`INSERT INTO collection
(id, name, library_id, rules, sort, visibility, member_id, builtin, position, hidden, created_at, updated_at, created_by_member_id)
VALUES (90002, '失败系列', 1, '[{"field":"series_key","values":["tmdb:999"]}]', 'title', 'household', 0, 'series:tmdb:999:1', 0, 0, ?, ?, 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	failRec := doRequest(t, app, http.MethodGet, "/api/v1/collections/90002/series", "", nil, admin...)
	if failRec.Code != http.StatusOK {
		t.Fatalf("fail series status=%d body=%s", failRec.Code, failRec.Body.String())
	}
	fv := dataMap(t, failRec)
	if fv["available"] != false || fv["series_name"] != "失败系列" {
		t.Fatalf("fail series view=%s", jsonString(fv))
	}
	var snapshot *string
	if err := app.DB.SQL.QueryRow(`SELECT series_parts FROM collection WHERE id = 90002`).Scan(&snapshot); err != nil {
		t.Fatal(err)
	}
	if snapshot != nil {
		t.Fatalf("failed fetch should not persist snapshot: %v", *snapshot)
	}

	// Private series collection is invisible to members.
	if _, err := app.DB.SQL.Exec(`UPDATE collection SET visibility = 'private', member_id = 0 WHERE id = 700`); err != nil {
		t.Fatal(err)
	}
	denied := doRequest(t, app, http.MethodGet, "/api/v1/collections/700/series", "", nil, member...)
	if denied.Code != http.StatusNotFound {
		t.Fatalf("private series status=%d body=%s", denied.Code, denied.Body.String())
	}
}
