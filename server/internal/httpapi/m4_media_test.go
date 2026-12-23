package httpapi

import (
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestM4MediaOriginalThumbAssetsAndPeople(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	mediaDir := t.TempDir()
	imagePath := writeMediaFile(t, mediaDir, "Photo.JPG", []byte("original-image-bytes"))
	videoPath := writeMediaFile(t, mediaDir, "episode.mkv", []byte("video"))
	writeMediaFile(t, mediaDir, "EPISODE-THUMB.JPG", []byte("thumb-bytes"))
	setFileRow(t, app, 1, imagePath, "jpg")
	setFileRow(t, app, 2, videoPath, "mkv")

	assetsDir := filepath.Join(app.Cfg.MetadataDir, "images")
	for _, rel := range []string{"1/poster.jpg", "2/backdrop.png"} {
		full := filepath.Join(assetsDir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte("asset:"+rel), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	outside := writeMediaFile(t, t.TempDir(), "secret.jpg", []byte("secret"))
	if err := os.Symlink(outside, filepath.Join(assetsDir, "1", "escape.jpg")); err != nil {
		t.Fatal(err)
	}

	peopleDir := filepath.Join(app.Cfg.MetadataDir, "people", "original", "ab")
	if err := os.MkdirAll(peopleDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(peopleDir, "abcdef.jpg"), []byte("avatar"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/original", "", nil, member...)
	if rec.Code != http.StatusOK || rec.Body.String() != "original-image-bytes" {
		t.Fatalf("original status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("original content-type=%q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=3600" {
		t.Errorf("original cache-control=%q", cc)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/original?download=true", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("original download status=%d", rec.Code)
	}
	if cd := rec.Header().Get("Content-Disposition"); cd != "attachment; filename*=UTF-8''Photo.JPG" {
		t.Errorf("content-disposition=%q", cd)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/2/original", "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("non-image original status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.imageRecordMissing" {
		t.Errorf("non-image original key=%q", key)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/2/thumb", "", nil, member...)
	if rec.Code != http.StatusOK || rec.Body.String() != "thumb-bytes" {
		t.Fatalf("thumb status=%d body=%q", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=3600" {
		t.Errorf("thumb cache-control=%q", cc)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/thumb", "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing thumb status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.thumbnailMissing" {
		t.Errorf("missing thumb key=%q", key)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/images/assets/1/poster.jpg", "", nil, member...)
	if rec.Code != http.StatusOK || rec.Body.String() != "asset:1/poster.jpg" {
		t.Fatalf("asset status=%d body=%q", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "public, max-age=86400" {
		t.Errorf("asset cache-control=%q", cc)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Errorf("asset content-type=%q", ct)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/images/assets/1/escape.jpg", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("symlink escape status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.images.assetMissing" {
		t.Errorf("symlink escape key=%q", key)
	}

	if _, err := app.DB.SQL.Exec(`UPDATE library SET access_mode = 'selected' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/images/assets/1/poster.jpg", "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("hidden asset status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Errorf("hidden asset key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/images/assets/1/poster.jpg", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin hidden asset status=%d", rec.Code)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/images/people/original/ab/abcdef.jpg", "", nil, member...)
	if rec.Code != http.StatusOK || rec.Body.String() != "avatar" {
		t.Fatalf("person status=%d body=%q", rec.Code, rec.Body.String())
	}
	if cc := rec.Header().Get("Cache-Control"); !strings.Contains(cc, "immutable") {
		t.Errorf("person cache-control=%q", cc)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/images/people/original/ab/missing.jpg", "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing person status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.images.avatarMissing" {
		t.Errorf("missing person key=%q", key)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/files/1/original", "", nil)
	if rec.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated original status=%d", rec.Code)
	}
}
