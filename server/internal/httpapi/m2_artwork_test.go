package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

func setArtworkLibraryRoot(t *testing.T, app *App, libraryID int64, root string) {
	t.Helper()
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = ?", fmt.Sprintf(`[%q]`, root), libraryID); err != nil {
		t.Fatalf("set library root: %v", err)
	}
}

func artworkItem(t *testing.T, app *App, title, kind string) int64 {
	t.Helper()
	id := insertTmdbItem(t, app, 1, title, 2024)
	if kind != "" && kind != "movie" {
		if _, err := app.DB.SQL.Exec("UPDATE media_item SET kind = ? WHERE id = ?", kind, id); err != nil {
			t.Fatalf("set item kind: %v", err)
		}
	}
	return id
}

func addArtworkFile(t *testing.T, app *App, itemID int64, filePath, container string) {
	t.Helper()
	mid := itemID
	insertLibraryFile(t, app, 1, &mid, filePath, 1, container, nil)
}

func TestItemArtworkLocalLookupAndServing(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	setArtworkLibraryRoot(t, app, 1, root)

	dir := filepath.Join(root, "Art Movie (2024)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	video := writeMediaFile(t, dir, "Art.Movie.2024.mkv", []byte("video"))
	writeMediaFile(t, dir, "Art.Movie.2024-poster.jpg", []byte("sidecar-poster"))
	writeMediaFile(t, dir, "poster.jpg", []byte("dir-poster"))
	writeMediaFile(t, dir, "Art.Movie.2024-fanart.png", []byte("sidecar-fanart"))
	writeMediaFile(t, dir, "fanart.jpg", []byte("dir-fanart"))
	itemID := artworkItem(t, app, "Art Movie", "movie")
	addArtworkFile(t, app, itemID, video, "mkv")
	url := fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemID)

	rec := doRequest(t, app, http.MethodGet, url, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("poster status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "sidecar-poster" {
		t.Fatalf("poster body=%q", rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("poster content-type=%q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "private, max-age=3600" {
		t.Fatalf("poster cache-control=%q", cc)
	}

	rec = doRequest(t, app, http.MethodGet, url, "", nil, member...)
	if rec.Code != http.StatusOK || rec.Body.String() != "sidecar-poster" {
		t.Fatalf("member poster status=%d body=%q", rec.Code, rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, url+"?kind=fanart", "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "sidecar-fanart" {
		t.Fatalf("fanart status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("fanart content-type=%q", ct)
	}

	// w is validated; the original file is served (no image variant pipeline).
	rec = doRequest(t, app, http.MethodGet, url+"?w=200", "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "sidecar-poster" {
		t.Fatalf("sized poster status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Directory-level poster names apply only when the directory belongs to the item.
	dirMovie := filepath.Join(root, "Dir Movie (2024)")
	if err := os.MkdirAll(dirMovie, 0o755); err != nil {
		t.Fatal(err)
	}
	videoMovie := writeMediaFile(t, dirMovie, "dir.mkv", []byte("video"))
	writeMediaFile(t, dirMovie, "movie.jpg", []byte("dir-movie"))
	itemMovie := artworkItem(t, app, "Dir Movie", "movie")
	addArtworkFile(t, app, itemMovie, videoMovie, "mkv")
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemMovie), "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "dir-movie" {
		t.Fatalf("directory poster status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Names are matched case-insensitively.
	dirCase := filepath.Join(root, "Case Movie (2024)")
	if err := os.MkdirAll(dirCase, 0o755); err != nil {
		t.Fatal(err)
	}
	videoCase := writeMediaFile(t, dirCase, "case.mkv", []byte("video"))
	writeMediaFile(t, dirCase, "CASE-POSTER.PNG", []byte("case-poster"))
	itemCase := artworkItem(t, app, "Case Movie", "movie")
	addArtworkFile(t, app, itemCase, videoCase, "mkv")
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemCase), "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "case-poster" {
		t.Fatalf("case-insensitive poster status=%d body=%q", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("case-insensitive content-type=%q", ct)
	}

	// A mixed directory's poster.jpg belongs to the directory, not to one item.
	dirMixed := filepath.Join(root, "Mixed (2024)")
	if err := os.MkdirAll(dirMixed, 0o755); err != nil {
		t.Fatal(err)
	}
	videoMixed := writeMediaFile(t, dirMixed, "owned.mkv", []byte("video"))
	writeMediaFile(t, dirMixed, "other.mkv", []byte("other"))
	writeMediaFile(t, dirMixed, "poster.jpg", []byte("mixed-poster"))
	itemMixed := artworkItem(t, app, "Mixed", "movie")
	addArtworkFile(t, app, itemMixed, videoMixed, "mkv")
	mixedURL := fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemMixed)
	rec = doRequest(t, app, http.MethodGet, mixedURL, "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("mixed dir poster status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.localArtworkMissing" {
		t.Fatalf("mixed dir poster key=%q", key)
	}
	// The item's own sidecar still wins in a mixed directory.
	writeMediaFile(t, dirMixed, "owned-poster.jpg", []byte("mixed-sidecar"))
	rec = doRequest(t, app, http.MethodGet, mixedURL, "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "mixed-sidecar" {
		t.Fatalf("mixed dir sidecar status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Files directly under the library root fall back to their own directory.
	videoBare := writeMediaFile(t, root, "Bare.Movie.mkv", []byte("video"))
	writeMediaFile(t, root, "Bare.Movie-poster.jpg", []byte("bare-poster"))
	itemBare := artworkItem(t, app, "Bare Movie", "movie")
	addArtworkFile(t, app, itemBare, videoBare, "mkv")
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemBare), "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "bare-poster" {
		t.Fatalf("bare file poster status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestItemArtworkIndexAndDetailLocalBackdrops(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	setArtworkLibraryRoot(t, app, 1, root)

	dir := filepath.Join(root, "Stills Movie (2024)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	video := writeMediaFile(t, dir, "Stills.Movie.2024.mkv", []byte("video"))
	writeMediaFile(t, dir, "fanart.jpg", []byte("fanart-main"))
	writeMediaFile(t, dir, "fanart-1.jpg", []byte("fanart-one"))
	extraDir := filepath.Join(dir, "extrafanart")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, extraDir, "shot2.jpg", []byte("extra-two"))
	writeMediaFile(t, extraDir, "shot1.jpg", []byte("extra-one"))
	writeMediaFile(t, extraDir, "notes.txt", []byte("not-an-image"))
	itemID := artworkItem(t, app, "Stills Movie", "movie")
	addArtworkFile(t, app, itemID, video, "mkv")

	base := fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork?kind=fanart", itemID)
	for _, tc := range []struct{ query, body string }{
		{"", "fanart-main"},
		{"&index=1", "fanart-one"},
		{"&index=2", "extra-one"},
		{"&index=3", "extra-two"},
	} {
		rec := doRequest(t, app, http.MethodGet, base+tc.query, "", nil, admin...)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.body {
			t.Fatalf("fanart%s status=%d body=%q want=%q", tc.query, rec.Code, rec.Body.String(), tc.body)
		}
	}

	rec := doRequest(t, app, http.MethodGet, base+"&index=4", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-range fanart status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.localArtworkMissing" {
		t.Fatalf("out-of-range fanart key=%q", key)
	}
	for _, query := range []string{"&index=abc", "&index=-1", "&index=10001"} {
		rec := doRequest(t, app, http.MethodGet, base+query, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid index %s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
	}

	extraBase := fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork?kind=extrafanart", itemID)
	for _, tc := range []struct{ query, body string }{
		{"", "extra-one"},
		{"&index=1", "extra-two"},
	} {
		rec := doRequest(t, app, http.MethodGet, extraBase+tc.query, "", nil, admin...)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.body {
			t.Fatalf("extrafanart%s status=%d body=%q want=%q", tc.query, rec.Code, rec.Body.String(), tc.body)
		}
	}
	rec = doRequest(t, app, http.MethodGet, extraBase+"&index=2", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("out-of-range extrafanart status=%d body=%s", rec.Code, rec.Body.String())
	}

	detailRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d", itemID), "", nil, admin...)
	if detailRec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", detailRec.Code, detailRec.Body.String())
	}
	detail := dataMap(t, detailRec)
	backdrops, ok := detail["local_backdrops"].([]any)
	if !ok || len(backdrops) != 2 {
		t.Fatalf("local_backdrops = %#v", detail["local_backdrops"])
	}
	for i, want := range []string{"extra-one", "extra-two"} {
		url, _ := backdrops[i].(string)
		wantURL := fmt.Sprintf("/libraries/1/items/%d/artwork?kind=extrafanart&index=%d", itemID, i)
		if url != wantURL {
			t.Fatalf("local_backdrops[%d] = %q want %q", i, url, wantURL)
		}
		rec := doRequest(t, app, http.MethodGet, "/api/v1"+url, "", nil, admin...)
		if rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("local_backdrops[%d] fetch status=%d body=%q want=%q", i, rec.Code, rec.Body.String(), want)
		}
	}
}

func TestItemArtworkTVPosterSkipsEpisodeSidecar(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	setArtworkLibraryRoot(t, app, 1, root)

	showDir := filepath.Join(root, "Show (2024)")
	seasonDir := filepath.Join(showDir, "Season 1")
	if err := os.MkdirAll(seasonDir, 0o755); err != nil {
		t.Fatal(err)
	}
	video := writeMediaFile(t, seasonDir, "Show.S01E01.mkv", []byte("video"))
	writeMediaFile(t, seasonDir, "Show.S01E01-poster.jpg", []byte("episode-poster"))
	writeMediaFile(t, seasonDir, "Show.S01E01-fanart.jpg", []byte("episode-fanart"))
	itemID := artworkItem(t, app, "Show", "tv")
	addArtworkFile(t, app, itemID, video, "mkv")
	url := fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemID)

	// A TV poster never accepts an episode sidecar.
	rec := doRequest(t, app, http.MethodGet, url, "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("tv poster without show poster status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.localArtworkMissing" {
		t.Fatalf("tv poster missing key=%q", key)
	}

	writeMediaFile(t, showDir, "poster.jpg", []byte("show-poster"))
	rec = doRequest(t, app, http.MethodGet, url, "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "show-poster" {
		t.Fatalf("tv show poster status=%d body=%q", rec.Code, rec.Body.String())
	}

	// Fanart still accepts episode sidecars.
	rec = doRequest(t, app, http.MethodGet, url+"?kind=fanart", "", nil, admin...)
	if rec.Code != http.StatusOK || rec.Body.String() != "episode-fanart" {
		t.Fatalf("tv episode fanart status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestItemArtworkErrorsValidationAndAuth(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	setArtworkLibraryRoot(t, app, 1, root)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/999999/artwork", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/999999/artwork", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemRemoved" {
		t.Fatalf("missing item key=%q", key)
	}

	itemNoFiles := insertTmdbItem(t, app, 1, "No Files", 2024)
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemNoFiles), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no files status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, msg, key := errorFields(t, rec)
	if key != "errors.library.itemHasNoFiles" || msg != "「No Files」在该媒体库中没有库存文件" {
		t.Fatalf("no files key=%q msg=%q", key, msg)
	}

	dir := filepath.Join(root, "No Art (2024)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	video := writeMediaFile(t, dir, "noart.mkv", []byte("video"))
	itemID := artworkItem(t, app, "No Art", "movie")
	addArtworkFile(t, app, itemID, video, "mkv")
	url := fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork", itemID)
	rec = doRequest(t, app, http.MethodGet, url, "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("no art status=%d body=%s", rec.Code, rec.Body.String())
	}
	_, msg, key = errorFields(t, rec)
	if key != "errors.library.localArtworkMissing" || msg != "条目目录里没有本地美术图" {
		t.Fatalf("no art key=%q msg=%q", key, msg)
	}

	writeMediaFile(t, dir, "noart-poster.jpg", []byte("ok"))
	if rec := doRequest(t, app, http.MethodGet, url+"?w=100", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("valid w status=%d body=%s", rec.Code, rec.Body.String())
	}

	validationCases := []struct {
		query string
		typ   string
		loc   string
	}{
		{"?kind=backdrop", "literal_error", "query.kind"},
		{"?w=abc", "int_parsing", "query.w"},
		{"?w=0", "greater_than_equal", "query.w"},
		{"?w=10001", "less_than_equal", "query.w"},
		{"?w=", "int_parsing", "query.w"},
	}
	for _, tc := range validationCases {
		rec := doRequest(t, app, http.MethodGet, url+tc.query, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		details := validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ || detailLocation(details[0]) != tc.loc {
			t.Fatalf("%s details=%v", tc.query, details)
		}
	}

	rec = doRequest(t, app, http.MethodGet, url+"?kind=backdrop&w=0", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("combined validation status=%d body=%s", rec.Code, rec.Body.String())
	}
	if details := validationDetailList(t, rec); len(details) != 2 {
		t.Fatalf("combined validation details=%v", details)
	}
}
