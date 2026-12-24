package httpapi

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

var testPNG1x1 = func() []byte {
	b, _ := base64.StdEncoding.DecodeString("iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mNkYPhfDwAChwGA60e6kgAAAABJRU5ErkJggg==")
	return b
}()

func uploadBackdropRaw(t *testing.T, app *App, cookies []*http.Cookie, filename, contentType string, data []byte) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, filename))
	h.Set("Content-Type", contentType)
	part, err := mw.CreatePart(h)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/api/v1/appearance/backdrops", &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Accept-Language", "zh-Hans")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func uploadBackdrop(t *testing.T, app *App, cookies []*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	return uploadBackdropRaw(t, app, cookies, "bg.png", "image/png", testPNG1x1)
}

func TestAppearanceDefaultAndUploadGallery(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["active_id"] != nil || data["active_url"] != nil {
		t.Fatalf("default view=%v", data)
	}
	if items, ok := data["backdrops"].([]any); !ok || len(items) != 0 {
		t.Fatalf("default backdrops=%v", data["backdrops"])
	}

	rec = uploadBackdrop(t, app, admin)
	if rec.Code != http.StatusOK {
		t.Fatalf("upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	items := data["backdrops"].([]any)
	if len(items) != 1 {
		t.Fatalf("upload items=%v", items)
	}
	item := items[0].(map[string]any)
	id := item["id"].(string)
	url := item["url"].(string)
	if data["active_id"] != id || data["active_url"] != url {
		t.Fatalf("upload active mismatch: %v", data)
	}
	if !strings.HasPrefix(url, "/api/v1/appearance/backdrops/"+id+"?v=") {
		t.Fatalf("upload url=%s", url)
	}
	saved := filepath.Join(app.Cfg.MediaDir, "backdrops", id+".png")
	raw, err := os.ReadFile(saved)
	if err != nil || !bytes.Equal(raw, testPNG1x1) {
		t.Fatalf("saved file err=%v", err)
	}
	img := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+id, "", nil)
	if img.Code != http.StatusOK || !bytes.Equal(img.Body.Bytes(), testPNG1x1) {
		t.Fatalf("read backdrop status=%d body=%x", img.Code, img.Body.Bytes())
	}
	if ct := img.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("content-type=%q", ct)
	}
	if cc := img.Header().Get("Cache-Control"); cc != "private, max-age=31536000" {
		t.Fatalf("cache-control=%q", cc)
	}

	rec = uploadBackdropRaw(t, app, admin, "b.jpg", "image/jpeg", testPNG1x1)
	if rec.Code != http.StatusOK {
		t.Fatalf("second upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	items = data["backdrops"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["id"] != id {
		t.Fatalf("uploads should accumulate in order: %v", items)
	}
	secondID := items[1].(map[string]any)["id"].(string)
	if data["active_id"] != secondID {
		t.Fatalf("second upload not active: %v", data)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+id, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("old backdrop unreadable: %d", rec.Code)
	}

	// Switch active between gallery and default.
	data = putJSON(t, app, "/api/v1/appearance/active", fmt.Sprintf(`{"backdrop_id":%q}`, id), admin)
	if data["active_id"] != id {
		t.Fatalf("set active=%v", data)
	}
	data = putJSON(t, app, "/api/v1/appearance/active", `{"backdrop_id":null}`, admin)
	if data["active_id"] != nil || len(data["backdrops"].([]any)) != 2 {
		t.Fatalf("set default active=%v", data)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/appearance/active", `{"backdrop_id":"`+strings.Repeat("f", 32)+`"}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing active status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.appearance.backgroundRemovedRefresh" {
		t.Fatalf("missing active key=%s", key)
	}
}

func TestAppearanceDeleteAndLimits(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	firstID := dataMap(t, uploadBackdrop(t, app, admin))["active_id"].(string)
	secondID := dataMap(t, uploadBackdrop(t, app, admin))["active_id"].(string)

	data := dataMap(t, doRequest(t, app, http.MethodDelete, "/api/v1/appearance/backdrops/"+firstID, "", nil, admin...))
	if data["active_id"] != secondID || len(data["backdrops"].([]any)) != 1 {
		t.Fatalf("delete inactive=%v", data)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+firstID, "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted backdrop still readable: %d", rec.Code)
	}
	data = dataMap(t, doRequest(t, app, http.MethodDelete, "/api/v1/appearance/backdrops/"+secondID, "", nil, admin...))
	if data["active_id"] != nil || len(data["backdrops"].([]any)) != 0 {
		t.Fatalf("delete active=%v", data)
	}
	rec := doRequest(t, app, http.MethodDelete, "/api/v1/appearance/backdrops/"+strings.Repeat("f", 32), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing delete status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.appearance.backgroundRemoved" {
		t.Fatalf("missing delete key=%s", key)
	}

	oldLimit := maxBackdropCount
	maxBackdropCount = 2
	t.Cleanup(func() { maxBackdropCount = oldLimit })
	for i := 0; i < 2; i++ {
		if rec := uploadBackdrop(t, app, admin); rec.Code != http.StatusOK {
			t.Fatalf("upload %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	rec = uploadBackdrop(t, app, admin)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("limit upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, msg, key := errorFields(t, rec)
	if code != "BAD_REQUEST" || key != "errors.appearance.backgroundLimit" || !strings.Contains(msg, "最多保留") {
		t.Fatalf("limit error code=%s msg=%s key=%s", code, msg, key)
	}
}

func TestAppearanceRejectInvalidUploadsAndIDs(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	cases := []struct {
		filename    string
		contentType string
		data        []byte
		key         string
	}{
		{"note.txt", "text/plain", []byte("hello"), "errors.appearance.imageFormatUnsupported"},
		{"x.svg", "image/svg+xml", []byte(`<svg xmlns="http://www.w3.org/2000/svg"></svg>`), "errors.appearance.imageFormatUnsupported"},
		{"empty.png", "image/png", nil, "errors.appearance.imageEmpty"},
		{"big.png", "image/png", bytes.Repeat([]byte{1}, maxBackdropBytes+1), "errors.appearance.imageTooLarge"},
	}
	for _, tc := range cases {
		rec := uploadBackdropRaw(t, app, admin, tc.filename, tc.contentType, tc.data)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%s status=%d body=%s", tc.filename, rec.Code, rec.Body.String())
		}
		code, _, key := errorFields(t, rec)
		if code != "BAD_REQUEST" || key != tc.key {
			t.Fatalf("%s code=%s key=%s", tc.filename, code, key)
		}
	}
	for _, target := range []string{
		"/api/v1/appearance/backdrops/not-a-valid-id",
		"/api/v1/appearance/backdrops/..%2f..%2fsecret",
	} {
		if rec := doRequest(t, app, http.MethodGet, target, "", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s status=%d", target, rec.Code)
		}
		if rec := doRequest(t, app, http.MethodDelete, target, "", nil, admin...); rec.Code != http.StatusNotFound {
			t.Fatalf("DELETE %s status=%d", target, rec.Code)
		}
	}
}

func TestAppearanceLegacyMigrationAndMemberScopes(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	mediaDir := app.Cfg.MediaDir
	if err := os.MkdirAll(mediaDir, 0o755); err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(mediaDir, "backdrop.png")
	if err := os.WriteFile(legacy, testPNG1x1, 0o644); err != nil {
		t.Fatal(err)
	}

	// Member access must not trigger the admin legacy migration.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member get status=%d body=%s", rec.Code, rec.Body.String())
	}
	if len(dataMap(t, rec)["backdrops"].([]any)) != 0 {
		t.Fatalf("member should not see admin legacy backdrop")
	}
	if _, err := os.Stat(legacy); err != nil {
		t.Fatalf("legacy file moved by member request: %v", err)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/appearance", "", nil, admin...)
	data := dataMap(t, rec)
	items := data["backdrops"].([]any)
	if len(items) != 1 || data["active_id"] != items[0].(map[string]any)["id"] {
		t.Fatalf("legacy migration failed: %v", data)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatalf("legacy file still exists after migration")
	}
	migratedID := data["active_id"].(string)
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+migratedID, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("migrated backdrop unreadable: %d", rec.Code)
	}

	// Member gallery is isolated from admin/anonymous scope.
	rec = uploadBackdrop(t, app, member)
	if rec.Code != http.StatusOK {
		t.Fatalf("member upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	memberData := dataMap(t, rec)
	memberID := memberData["active_id"].(string)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/appearance", "", nil, member...)
	if len(dataMap(t, rec)["backdrops"].([]any)) != 1 {
		t.Fatalf("member gallery mismatch")
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+memberID, "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("member cannot read own backdrop: %d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+memberID, "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("anonymous read member backdrop status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+memberID, "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("admin read member backdrop status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/appearance", "", nil, admin...)
	if len(dataMap(t, rec)["backdrops"].([]any)) != 1 {
		t.Fatalf("member upload leaked into admin gallery")
	}

	// Invalid credentials on public appearance endpoints still 401.
	bad := &http.Cookie{Name: "movieclaw_session", Value: "stale-token"}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance", "", nil, bad); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale cookie appearance status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/appearance/backdrops/"+memberID, "", nil, bad); rec.Code != http.StatusUnauthorized {
		t.Fatalf("stale cookie backdrop status=%d", rec.Code)
	}

	// Deleting a member cleans up their gallery.
	var mid int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM member WHERE username='family'`).Scan(&mid); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/members/"+strconv.FormatInt(mid, 10), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete member status=%d body=%s", rec.Code, rec.Body.String())
	}
	gallery := filepath.Join(mediaDir, "backdrops", "members", strconv.FormatInt(mid, 10))
	if _, err := os.Stat(gallery); !os.IsNotExist(err) {
		t.Fatalf("member backdrop gallery not removed: %v", err)
	}
}
