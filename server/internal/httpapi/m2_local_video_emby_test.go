package httpapi

import (
	"fmt"
	"image"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func localVideoItemRow(t *testing.T, app *App, libID int64) (itemID int64, title, original, identitySource, nfoName, overview, genres, directors, cast, seriesKey, seriesName, contentRating, countries, studios string, year int64, runtime int64, rating float64, releaseDate string, posterFile, backdropFile, posterBlur string, posterW, posterH int64) {
	t.Helper()
	err := app.DB.SQL.QueryRow(`
SELECT mi.id, mi.title, mi.original_title, COALESCE(lf.identity_source, ''), COALESCE(mm.nfo_name, ''),
       COALESCE(mm.overview, ''), COALESCE(mm.genres, ''), COALESCE(mm.directors, ''), COALESCE(mm."cast", ''),
       COALESCE(mm.series_key, ''), COALESCE(mm.series_name, ''), COALESCE(mm.content_rating, ''),
       COALESCE(mm.origin_countries, ''), COALESCE(mm.studios, ''), COALESCE(mi.year, 0),
       COALESCE(mm.runtime_minutes, 0), COALESCE(mm.vote_average, 0), COALESCE(mm.release_date, ''),
       COALESCE(mm.poster_file, ''), COALESCE(mm.backdrop_file, ''), COALESCE(mm.poster_blur, ''),
       COALESCE(mm.poster_width, 0), COALESCE(mm.poster_height, 0)
FROM media_item mi
JOIN library_file lf ON lf.media_item_id = mi.id AND lf.library_id = ?
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.source = 'local' AND mi.kind = 'video'
ORDER BY mi.id LIMIT 1`, libID).Scan(
		&itemID, &title, &original, &identitySource, &nfoName, &overview, &genres, &directors, &cast,
		&seriesKey, &seriesName, &contentRating, &countries, &studios, &year, &runtime, &rating, &releaseDate,
		&posterFile, &backdropFile, &posterBlur, &posterW, &posterH)
	if err != nil {
		t.Fatalf("query local video item: %v", err)
	}
	return
}

func TestLocalVideoEmbyScanNFOAndAssets(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	entry := filepath.Join(root, "XXX", "1080p")
	if err := os.MkdirAll(entry, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, entry, "video.mp4", []byte("not a real video"))
	nfo := `<?xml version="1.0" encoding="UTF-8"?>
<movie>
  <title>Emby 本地影片</title>
  <originaltitle>Original Local</originaltitle>
  <plot>剧情简介</plot>
  <tagline>标语</tagline>
  <premiered>2019-02-05</premiered>
  <runtime>95 min</runtime>
  <ratings><rating name="themoviedb" max="10" default="true"><value>8.2</value></rating></ratings>
  <genre>剧情/家庭</genre>
  <tag>春节</tag>
  <studio>Studio A</studio>
  <director>导演甲|导演乙</director>
  <writer>编剧甲, 编剧乙</writer>
  <country>中国/美国</country>
  <mpaa>PG-13</mpaa>
  <set><name>我的系列</name></set>
  <actor><name>演员甲</name><role>主角</role><thumb>https://img.example.com/a.jpg</thumb><tmdbid>123</tmdbid></actor>
  <actor><name>演员乙</name><role>配角</role><thumb>relative.jpg</thumb></actor>
</movie>`
	if err := os.WriteFile(filepath.Join(entry, "video.nfo"), []byte(nfo), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "fanart.jpg"), testJPEG(t, 640, 360), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(entry, "thumb.jpg"), testJPEG(t, 640, 360), 0o644); err != nil {
		t.Fatal(err)
	}
	libID := createReconcileLibrary(t, app, admin, "Local Emby", root, false)
	itemID, title, original, identitySource, nfoName, overview, genres, directors, cast, seriesKey, seriesName,
		contentRating, countries, studios, year, runtime, rating, releaseDate, posterFile, backdropFile,
		posterBlur, posterW, posterH := localVideoItemRow(t, app, libID)
	if title != "Emby 本地影片" || original != "Original Local" {
		t.Fatalf("title=%q original=%q", title, original)
	}
	if identitySource != "nfo" || nfoName != "video.nfo" {
		t.Fatalf("identity=%q nfo_name=%q", identitySource, nfoName)
	}
	if overview != "剧情简介" || !strings.Contains(genres, "剧情") || !strings.Contains(genres, "家庭") || !strings.Contains(genres, "春节") {
		t.Fatalf("overview=%q genres=%s", overview, genres)
	}
	if !strings.Contains(directors, "导演甲") || !strings.Contains(directors, "导演乙") {
		t.Fatalf("directors=%s", directors)
	}
	if !strings.Contains(cast, "nfo_thumb") || !strings.Contains(cast, "https://img.example.com/a.jpg") || strings.Contains(cast, "relative.jpg") {
		t.Fatalf("cast=%s", cast)
	}
	if seriesKey != "name:我的系列" || seriesName != "我的系列" {
		t.Fatalf("series=%q/%q", seriesKey, seriesName)
	}
	if contentRating != "PG-13" || !strings.Contains(countries, "中国") || !strings.Contains(studios, "Studio A") {
		t.Fatalf("rating=%q countries=%s studios=%s", contentRating, countries, studios)
	}
	if year != 2019 || runtime != 95 || rating < 8.19 || rating > 8.21 || releaseDate != "2019-02-05" {
		t.Fatalf("year=%d runtime=%d rating=%v date=%q", year, runtime, rating, releaseDate)
	}
	if posterFile != fmt.Sprintf("%d/poster.jpg", itemID) || backdropFile != fmt.Sprintf("%d/backdrop.jpg", itemID) {
		t.Fatalf("poster=%q backdrop=%q", posterFile, backdropFile)
	}
	var thumbFile string
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(thumb_file, '') FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&thumbFile); err != nil {
		t.Fatal(err)
	}
	if thumbFile != fmt.Sprintf("%d/thumb.jpg", itemID) {
		t.Fatalf("thumb_file=%q", thumbFile)
	}
	if posterW != 200 || posterH != 300 || !strings.HasPrefix(posterBlur, "data:image/jpeg;base64,") {
		t.Fatalf("poster size=%dx%d blur=%q", posterW, posterH, posterBlur)
	}
	imagesRoot := filepath.Join(app.Cfg.MetadataDir, "images", fmt.Sprintf("%d", itemID))
	if info, err := os.Stat(filepath.Join(imagesRoot, "poster.jpg")); err != nil || info.Size() == 0 {
		t.Fatalf("poster asset missing: %v", err)
	}
	if info, err := os.Stat(filepath.Join(imagesRoot, "backdrop.jpg")); err != nil || info.Size() == 0 {
		t.Fatalf("backdrop asset missing: %v", err)
	}
	if info, err := os.Stat(filepath.Join(imagesRoot, "thumb.jpg")); err != nil || info.Size() == 0 {
		t.Fatalf("thumb asset missing: %v", err)
	}
	var collName string
	if err := app.DB.SQL.QueryRow(`SELECT name FROM collection WHERE builtin = ?`, fmt.Sprintf("series:name:我的系列:%d", libID)).Scan(&collName); err != nil || collName != "我的系列" {
		t.Fatalf("series collection missing: name=%q err=%v", collName, err)
	}

	// Web detail returns NFO metadata, actors and real poster aspect ratio.
	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := dataMap(t, rec)
	if detail["title"] != "Emby 本地影片" {
		t.Fatalf("detail title=%v", detail["title"])
	}
	if aspect, _ := detail["primary_aspect"].(float64); aspect < 0.666 || aspect > 0.668 {
		t.Fatalf("primary_aspect=%v", detail["primary_aspect"])
	}
	posterURL, _ := detail["poster_url"].(string)
	if posterURL == "" || detail["backdrop_url"] == "" {
		t.Fatalf("poster_url=%v backdrop_url=%v", detail["poster_url"], detail["backdrop_url"])
	}
	thumbURL, _ := detail["thumb_url"].(string)
	if !strings.HasPrefix(thumbURL, fmt.Sprintf("/images/assets/%d/thumb.jpg?v=", itemID)) {
		t.Fatalf("thumb_url=%q", thumbURL)
	}
	localMeta := detail["local_meta"].(map[string]any)
	if localMeta["source"] != "nfo" || localMeta["nfo_name"] != "video.nfo" {
		t.Fatalf("local_meta=%v", localMeta)
	}
	actors := localMeta["actors"].([]any)
	if len(actors) != 2 {
		t.Fatalf("actors=%v", actors)
	}
	firstActor := actors[0].(map[string]any)
	if firstActor["nfo_thumb"] != "https://img.example.com/a.jpg" {
		t.Fatalf("actor=%v", firstActor)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1"+posterURL, "", nil, admin...); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("poster url status=%d len=%d", rec.Code, rec.Body.Len())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1"+thumbURL, "", nil, admin...); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("thumb url status=%d len=%d", rec.Code, rec.Body.Len())
	}
	listRec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items?page=1&page_size=10", libID), "", nil, admin...)
	if listRec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", listRec.Code, listRec.Body.String())
	}
	listItems, _ := decodeJSON(t, listRec)["data"].([]any)
	if len(listItems) != 1 {
		t.Fatalf("list items=%v", listItems)
	}
	if got := listItems[0].(map[string]any)["thumb_url"]; got != thumbURL {
		t.Fatalf("list thumb_url=%v want %q", got, thumbURL)
	}

	// Web /artwork and Jellyfin image route both resolve the same local assets.
	artURL := fmt.Sprintf("/api/v1/libraries/%d/items/%d/artwork", libID, itemID)
	if rec := doRequest(t, app, http.MethodGet, artURL, "", nil, admin...); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("artwork poster status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, artURL+"?kind=fanart", "", nil, admin...); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("artwork fanart status=%d body=%s", rec.Code, rec.Body.String())
	}
	guid := jfGUID(jfKindItem, itemID, 0, 0)
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+guid+"/Images/Primary", "", nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("jellyfin primary status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+guid+"/Images/Backdrop/0", "", nil); rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("jellyfin backdrop status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Refresh re-reads NFO: missing fields stay, removed <set> clears the series,
	// actor thumb updates, and removed fanart clears backdrop_file.
	updatedNFO := strings.Replace(nfo, "<plot>剧情简介</plot>", "<plot>新简介</plot>", 1)
	updatedNFO = strings.Replace(updatedNFO, "https://img.example.com/a.jpg", "https://img.example.com/b.jpg", 1)
	updatedNFO = strings.Replace(updatedNFO, "<set><name>我的系列</name></set>", "", 1)
	if err := os.WriteFile(filepath.Join(entry, "video.nfo"), []byte(updatedNFO), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(entry, "fanart.jpg")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(entry, "thumb.jpg")); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/items/%d/metadata/refresh", libID, itemID), "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID, _ := dataMap(t, rec)["job_id"].(string)
	waitForJob(t, app, admin, jobID)
	var newOverview, newCast, newSeriesKey, newBackdrop, newThumb string
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(overview,''), COALESCE("cast",'[]'), COALESCE(series_key, ''), COALESCE(backdrop_file, ''), COALESCE(thumb_file, '') FROM media_metadata WHERE media_item_id = ?`, itemID).
		Scan(&newOverview, &newCast, &newSeriesKey, &newBackdrop, &newThumb); err != nil {
		t.Fatal(err)
	}
	if newOverview != "新简介" {
		t.Fatalf("overview=%q", newOverview)
	}
	if !strings.Contains(newCast, "https://img.example.com/b.jpg") {
		t.Fatalf("cast=%s", newCast)
	}
	if newSeriesKey != "" {
		t.Fatalf("series_key=%q", newSeriesKey)
	}
	if newBackdrop != "" {
		t.Fatalf("backdrop_file=%q", newBackdrop)
	}
	if newThumb != "" {
		t.Fatalf("thumb_file=%q", newThumb)
	}
	if _, err := os.Stat(filepath.Join(imagesRoot, "backdrop.jpg")); !os.IsNotExist(err) {
		t.Fatalf("backdrop.jpg should be removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(imagesRoot, "thumb.jpg")); !os.IsNotExist(err) {
		t.Fatalf("thumb.jpg should be removed, err=%v", err)
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail after refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["thumb_url"]; got != nil {
		t.Fatalf("thumb_url after removing sidecar=%v", got)
	}
}

func TestLocalVideoMovieNFOFallbackAndMixedFolder(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	// Non-mixed folder: movie.nfo and poster.jpg belong to the only video.
	alone := filepath.Join(root, "Alone", "1080p")
	if err := os.MkdirAll(alone, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, alone, "clip.mp4", []byte("clip"))
	if err := os.WriteFile(filepath.Join(alone, "movie.nfo"), []byte(`<movie><title>Movie NFO Title</title><plot>fallback plot</plot></movie>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(alone, "poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}

	// Mixed folder: two videos, so movie.nfo and directory poster are not used;
	// a sidecar still belongs to its own video.
	mixed := filepath.Join(root, "Mixed")
	if err := os.MkdirAll(mixed, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, mixed, "a.mp4", []byte("a"))
	writeMediaFile(t, mixed, "b.mp4", []byte("b"))
	if err := os.WriteFile(filepath.Join(mixed, "movie.nfo"), []byte(`<movie><title>Shared Should Not Apply</title></movie>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mixed, "poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(mixed, "a-poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}

	libID := createReconcileLibrary(t, app, admin, "Movie NFO Fallback", root, false)
	type row struct {
		title, nfoName, posterFile, identity string
	}
	rows, err := app.DB.SQL.Query(`
SELECT mi.title, COALESCE(mm.nfo_name, ''), COALESCE(mm.poster_file, ''), COALESCE(lf.identity_source, '')
FROM media_item mi JOIN library_file lf ON lf.media_item_id = mi.id
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE lf.library_id = ? ORDER BY lf.file_path`, libID)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	got := map[string]row{}
	for rows.Next() {
		var title, nfoName, posterFile, identity string
		if err := rows.Scan(&title, &nfoName, &posterFile, &identity); err != nil {
			t.Fatal(err)
		}
		got[title] = row{title: title, nfoName: nfoName, posterFile: posterFile, identity: identity}
	}
	_ = rows.Close()
	if r, ok := got["Movie NFO Title"]; !ok || r.nfoName != "movie.nfo" || r.identity != "nfo" || r.posterFile == "" {
		t.Fatalf("alone item rows=%v", got)
	}
	if _, ok := got["Shared Should Not Apply"]; ok {
		t.Fatalf("mixed folder movie.nfo was applied: %v", got)
	}
	if r, ok := got["a"]; !ok || r.nfoName != "" || r.posterFile == "" {
		t.Fatalf("mixed sidecar item rows=%v", got)
	}
	if r, ok := got["b"]; !ok || r.nfoName != "" || r.posterFile != "" {
		t.Fatalf("mixed dir poster leaked to b: %v", got)
	}

	// Sidecar NFO added after the first scan is absorbed on rescan.
	lateDir := filepath.Join(root, "Late")
	if err := os.MkdirAll(lateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, lateDir, "late.mp4", []byte("late"))
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", libID), "", nil, admin...)
	if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
		t.Fatalf("scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitScanIdle(t, app, libID)
	var lateID int64
	if err := app.DB.SQL.QueryRow(`SELECT mi.id FROM media_item mi JOIN library_file lf ON lf.media_item_id=mi.id WHERE lf.library_id=? AND mi.title='late'`, libID).Scan(&lateID); err != nil {
		t.Fatalf("late item missing: %v", err)
	}
	if err := os.WriteFile(filepath.Join(lateDir, "late.nfo"), []byte(`<movie><title>补放标题</title><plot>后来补的简介</plot></movie>`), 0o644); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", libID), "", nil, admin...)
	if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
		t.Fatalf("rescan status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitScanIdle(t, app, libID)
	var lateTitle, lateIdentity string
	if err := app.DB.SQL.QueryRow(`SELECT mi.title, COALESCE(lf.identity_source,'') FROM media_item mi JOIN library_file lf ON lf.media_item_id=mi.id WHERE mi.id=?`, lateID).Scan(&lateTitle, &lateIdentity); err != nil {
		t.Fatal(err)
	}
	if lateTitle != "补放标题" || lateIdentity != "nfo" {
		t.Fatalf("late title=%q identity=%q", lateTitle, lateIdentity)
	}
}

func TestLocalVideoEmbyImageRules(t *testing.T) {
	app := newAcceptanceTestApp(t)
	root := t.TempDir()
	setArtworkLibraryRoot(t, app, 1, root)

	dir := filepath.Join(root, "Emby Art (2024)")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	video := writeMediaFile(t, dir, "Emby.Art.mkv", []byte("video"))
	itemID := artworkItem(t, app, "Emby Art", "movie")
	addArtworkFile(t, app, itemID, video, "mkv")

	// Primary: exact stem is ignored when zero-length; prefixed poster wins
	// over the directory poster; png wins over jpg by Emby extension order.
	writeMediaFile(t, dir, "Emby.Art.jpg", []byte(""))
	writeMediaFile(t, dir, "Emby.Art-poster.jpg", []byte("stem-poster-jpg"))
	writeMediaFile(t, dir, "Emby.Art-poster.png", []byte("stem-poster-png"))
	writeMediaFile(t, dir, "poster.jpg", []byte("dir-poster-jpg"))

	// Logo: unprefixed logo is accepted in a non-mixed folder and stops the
	// search before clearlogo.
	writeMediaFile(t, dir, "logo.jpg", []byte("dir-logo"))
	writeMediaFile(t, dir, "Emby.Art-clearlogo.png", []byte("stem-clearlogo"))

	// Thumb: landscape wins over thumb.
	writeMediaFile(t, dir, "Emby.Art-landscape.png", []byte("stem-landscape"))
	writeMediaFile(t, dir, "Emby.Art-thumb.jpg", []byte("stem-thumb"))

	// Backdrops: stem fanart, numbered stem fanart, directory fanart and its
	// dashed numbered variant, extrafanart (sorted), then backdrop1.
	writeMediaFile(t, dir, "Emby.Art-fanart.jpg", []byte("stem-fanart"))
	writeMediaFile(t, dir, "Emby.Art-fanart-1.jpg", []byte("stem-fanart-1"))
	writeMediaFile(t, dir, "fanart.jpg", []byte("dir-fanart"))
	writeMediaFile(t, dir, "fanart-1.jpg", []byte("dir-fanart-1"))
	writeMediaFile(t, dir, "fanart2.jpg", []byte("not-emby-fanart2"))
	extraDir := filepath.Join(dir, "extrafanart")
	if err := os.MkdirAll(extraDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, extraDir, "b.jpg", []byte("extra-b"))
	writeMediaFile(t, extraDir, "a.jpg", []byte("extra-a"))
	writeMediaFile(t, dir, "backdrop1.jpg", []byte("dir-backdrop1"))

	guid := jfGUID(jfKindItem, itemID, 0, 0)
	expect := func(path, body string) {
		t.Helper()
		rec := doRequest(t, app, http.MethodGet, path, "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		if got := rec.Body.String(); got != body {
			t.Fatalf("%s body=%q want %q", path, got, body)
		}
	}
	expect("/Items/"+guid+"/Images/Primary", "stem-poster-png")
	expect("/Items/"+guid+"/Images/Logo", "dir-logo")
	expect("/Items/"+guid+"/Images/Thumb", "stem-landscape")
	for i, body := range []string{
		"stem-fanart",
		"stem-fanart-1",
		"dir-fanart",
		"dir-fanart-1",
		"extra-a",
		"extra-b",
		"dir-backdrop1",
	} {
		expect(fmt.Sprintf("/Items/%s/Images/Backdrop/%d", guid, i), body)
	}
	rec := doRequest(t, app, http.MethodGet, "/Items/"+guid+"/Images/Backdrop/7", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("backdrop/7 status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Mixed folder: unprefixed directory artwork is ignored, while the item's
	// own sidecar poster still works.
	mixed := filepath.Join(root, "Mixed")
	if err := os.MkdirAll(mixed, 0o755); err != nil {
		t.Fatal(err)
	}
	mixedVideo := writeMediaFile(t, mixed, "owned.mkv", []byte("video"))
	writeMediaFile(t, mixed, "other.mkv", []byte("other"))
	writeMediaFile(t, mixed, "owned-poster.jpg", []byte("mixed-sidecar"))
	writeMediaFile(t, mixed, "poster.jpg", []byte("mixed-dir-poster"))
	writeMediaFile(t, mixed, "logo.png", []byte("mixed-dir-logo"))
	writeMediaFile(t, mixed, "landscape.jpg", []byte("mixed-dir-thumb"))
	writeMediaFile(t, mixed, "fanart.jpg", []byte("mixed-dir-fanart"))
	mixedID := artworkItem(t, app, "Mixed", "movie")
	addArtworkFile(t, app, mixedID, mixedVideo, "mkv")
	mixedGUID := jfGUID(jfKindItem, mixedID, 0, 0)
	expect("/Items/"+mixedGUID+"/Images/Primary", "mixed-sidecar")
	for _, typ := range []string{"Logo", "Thumb", "Backdrop"} {
		rec := doRequest(t, app, http.MethodGet, "/Items/"+mixedGUID+"/Images/"+typ, "", nil)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("mixed %s status=%d body=%s", typ, rec.Code, rec.Body.String())
		}
	}
}

func TestLocalVideoThumbAssetBackfillAndFallback(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()

	withThumbDir := filepath.Join(root, "WithThumb")
	if err := os.MkdirAll(withThumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, withThumbDir, "with-thumb.mp4", []byte("video"))
	if err := os.WriteFile(filepath.Join(withThumbDir, "poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(withThumbDir, "thumb.jpg"), testJPEG(t, 1600, 900), 0o644); err != nil {
		t.Fatal(err)
	}
	noThumbDir := filepath.Join(root, "NoThumb")
	if err := os.MkdirAll(noThumbDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, noThumbDir, "no-thumb.mp4", []byte("video"))
	if err := os.WriteFile(filepath.Join(noThumbDir, "poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}

	libID := createReconcileLibrary(t, app, admin, "Local Thumbs", root, false)
	itemIDs := map[string]int64{}
	rows, err := app.DB.SQL.Query(`SELECT mi.id, mi.title FROM media_item mi JOIN library_file lf ON lf.media_item_id = mi.id WHERE lf.library_id = ?`, libID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var id int64
		var title string
		if err := rows.Scan(&id, &title); err != nil {
			t.Fatal(err)
		}
		itemIDs[title] = id
	}
	_ = rows.Close()
	withThumbID, ok1 := itemIDs["with-thumb"]
	noThumbID, ok2 := itemIDs["no-thumb"]
	if !ok1 || !ok2 {
		t.Fatalf("item ids=%v", itemIDs)
	}

	// Thumb sidecar is resized to the capped card width instead of serving the
	// full-size landscape file per card.
	withThumbAsset := filepath.Join(app.Cfg.MetadataDir, "images", fmt.Sprintf("%d", withThumbID), "thumb.jpg")
	f, err := os.Open(withThumbAsset)
	if err != nil {
		t.Fatalf("open generated thumb: %v", err)
	}
	cfg, _, err := image.DecodeConfig(f)
	_ = f.Close()
	if err != nil || cfg.Width != 1280 || cfg.Height != 720 {
		t.Fatalf("generated thumb dims=%dx%d err=%v", cfg.Width, cfg.Height, err)
	}
	var thumbFile string
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(thumb_file, '') FROM media_metadata WHERE media_item_id = ?`, withThumbID).Scan(&thumbFile); err != nil {
		t.Fatal(err)
	}
	if thumbFile != fmt.Sprintf("%d/thumb.jpg", withThumbID) {
		t.Fatalf("with-thumb thumb_file=%q", thumbFile)
	}
	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, withThumbID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("with-thumb detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got, _ := dataMap(t, rec)["thumb_url"].(string); !strings.HasPrefix(got, fmt.Sprintf("/images/assets/%d/thumb.jpg?v=", withThumbID)) {
		t.Fatalf("with-thumb thumb_url=%q", got)
	}

	// Without a local thumb sidecar the API leaves thumb_url empty so the web
	// card falls back to the poster.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, noThumbID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("no-thumb detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["thumb_url"]; got != nil {
		t.Fatalf("no-thumb thumb_url=%v", got)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(thumb_file, '') FROM media_metadata WHERE media_item_id = ?`, noThumbID).Scan(&thumbFile); err != nil {
		t.Fatal(err)
	}
	if thumbFile != "" {
		t.Fatalf("no-thumb thumb_file=%q", thumbFile)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.MetadataDir, "images", fmt.Sprintf("%d", noThumbID), "thumb.jpg")); !os.IsNotExist(err) {
		t.Fatalf("no-thumb generated thumb.jpg should not exist, err=%v", err)
	}

	// Existing items upgraded from a build without thumb_file get backfilled by
	// the next scan without per-item manual work.
	if err := os.Remove(withThumbAsset); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET thumb_file = NULL WHERE media_item_id = ?`, withThumbID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", libID), "", nil, admin...)
	if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
		t.Fatalf("rescan status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitScanIdle(t, app, libID)
	if info, err := os.Stat(withThumbAsset); err != nil || info.Size() == 0 {
		t.Fatalf("backfilled thumb asset missing: %v", err)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(thumb_file, '') FROM media_metadata WHERE media_item_id = ?`, withThumbID).Scan(&thumbFile); err != nil {
		t.Fatal(err)
	}
	if thumbFile != fmt.Sprintf("%d/thumb.jpg", withThumbID) {
		t.Fatalf("backfilled thumb_file=%q", thumbFile)
	}
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, withThumbID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("backfilled detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got, _ := dataMap(t, rec)["thumb_url"].(string); !strings.HasPrefix(got, fmt.Sprintf("/images/assets/%d/thumb.jpg?v=", withThumbID)) {
		t.Fatalf("backfilled thumb_url=%q", got)
	}
}

func TestLocalVideoGenerateThumbnailsOffSkipsAssets(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	dir := filepath.Join(root, "NoThumbs")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, dir, "clip.mp4", []byte("clip"))
	if err := os.WriteFile(filepath.Join(dir, "clip.nfo"), []byte(`<movie><title>不抓图</title></movie>`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "poster.jpg"), testJPEG(t, 200, 300), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fanart.jpg"), testJPEG(t, 640, 360), 0o644); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"name":"No Thumbs","kind":"video","root_paths":[%q],"auto_clear_missing":false,"generate_thumbnails":false}`, root)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	waitScanIdle(t, app, libID)
	itemID, title, _, _, _, _, _, _, _, _, _, _, _, _, _, _, _, _, posterFile, backdropFile, _, _, _ := localVideoItemRow(t, app, libID)
	if title != "不抓图" {
		t.Fatalf("title=%q", title)
	}
	if posterFile != "" || backdropFile != "" {
		t.Fatalf("poster_file=%q backdrop_file=%q", posterFile, backdropFile)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.MetadataDir, "images", fmt.Sprintf("%d", itemID), "poster.jpg")); !os.IsNotExist(err) {
		t.Fatalf("poster.jpg should not be created, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(app.Cfg.MetadataDir, "images", fmt.Sprintf("%d", itemID), "backdrop.jpg")); !os.IsNotExist(err) {
		t.Fatalf("backdrop.jpg should not be created, err=%v", err)
	}
}
