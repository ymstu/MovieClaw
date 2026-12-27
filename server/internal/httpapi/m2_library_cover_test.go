package httpapi

import (
	"bytes"
	"image/jpeg"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLibraryCoverServedToWebAndEmby(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	posterRel := "1/poster.jpg"
	posterPath := filepath.Join(app.Cfg.MetadataDir, "images", filepath.FromSlash(posterRel))
	if err := os.MkdirAll(filepath.Dir(posterPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(posterPath, testJPEG(t, 400, 600), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = ? WHERE media_item_id = 1`, posterRel); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/cover", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("web cover status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("web cover content-type=%q", ct)
	}
	coverBody := append([]byte(nil), rec.Body.Bytes()...)
	cfg, err := jpeg.DecodeConfig(bytes.NewReader(coverBody))
	if err != nil {
		t.Fatalf("decode cover: %v", err)
	}
	if cfg.Width != 1260 || cfg.Height != 600 {
		t.Fatalf("cover size=%dx%d, want 1260x600", cfg.Width, cfg.Height)
	}
	etag := rec.Header().Get("ETag")
	tag := strings.Trim(etag, `"`)
	if len(tag) != 32 {
		t.Fatalf("cover etag=%q", etag)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/cover", "", map[string]string{"If-None-Match": etag}, admin...); rec.Code != http.StatusNotModified {
		t.Fatalf("conditional cover status=%d", rec.Code)
	}

	token, auth := jfTestAuth(t, app, "library-cover-device")
	libGUID := jfGUID(jfKindLibrary, 1, 0, 0)
	views := decodeJSON(t, doRequest(t, app, http.MethodGet, "/UserViews?ApiKey="+token, "", nil))["Items"].([]any)
	var libView map[string]any
	for _, raw := range views {
		v, _ := raw.(map[string]any)
		if v["Id"] == libGUID {
			libView = v
			break
		}
	}
	if libView == nil {
		t.Fatalf("library view missing: %v", views)
	}
	if tags, _ := libView["ImageTags"].(map[string]any); tags["Primary"] != tag {
		t.Fatalf("library image tag=%v, want %q", libView["ImageTags"], tag)
	}
	rec = doRequest(t, app, http.MethodGet, "/Items/"+libGUID+"/Images/Primary?ApiKey="+token, "", auth)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), coverBody) {
		t.Fatalf("emby library cover status=%d len=%d", rec.Code, rec.Body.Len())
	}
	detail := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+libGUID+"?ApiKey="+token, "", auth))
	if tags, _ := detail["ImageTags"].(map[string]any); tags["Primary"] != tag {
		t.Fatalf("library detail image tag=%v", detail["ImageTags"])
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+libGUID+"/Images/Backdrop?ApiKey="+token, "", auth); rec.Code != http.StatusNotFound {
		t.Fatalf("library backdrop status=%d", rec.Code)
	}

	rec = multipartUpload(t, app, "/api/v1/libraries/1/cover", "file", "cover.jpg", testJPEG(t, 400, 200), admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("custom cover upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	webCustom := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/cover", "", nil, admin...)
	if webCustom.Code != http.StatusOK {
		t.Fatalf("web custom cover status=%d", webCustom.Code)
	}
	customTag := strings.Trim(webCustom.Header().Get("ETag"), `"`)
	if customTag == tag {
		t.Fatalf("custom cover tag did not change")
	}
	rec = doRequest(t, app, http.MethodGet, "/Items/"+libGUID+"/Images/Primary?ApiKey="+token, "", auth)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), webCustom.Body.Bytes()) {
		t.Fatalf("emby custom cover status=%d len=%d", rec.Code, rec.Body.Len())
	}
	views = decodeJSON(t, doRequest(t, app, http.MethodGet, "/UserViews?ApiKey="+token, "", nil))["Items"].([]any)
	for _, raw := range views {
		v, _ := raw.(map[string]any)
		if v["Id"] == libGUID {
			if tags, _ := v["ImageTags"].(map[string]any); tags["Primary"] != customTag {
				t.Fatalf("custom image tag=%v, want %q", v["ImageTags"], customTag)
			}
		}
	}

	if rec := doRequest(t, app, http.MethodDelete, "/api/v1/libraries/1/cover", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("clear custom cover status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/cover", "", nil, admin...)
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), coverBody) {
		t.Fatalf("fallback cover status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if got := strings.Trim(rec.Header().Get("ETag"), `"`); got != tag {
		t.Fatalf("fallback etag=%q, want %q", got, tag)
	}
}
