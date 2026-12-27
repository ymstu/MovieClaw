package httpapi

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestVirtualLibraryTVImportSyncsArtworkAndEmbyServesIt(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addShow(600, "梦响年代", 2026, 1)
	m := newMock115(t)
	m.setNames("梦响年代 (2026)", "Dream.S01E01.1080p.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"虚拟剧集库","kind":"tv","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))

	var itemID int64
	if err := app.DB.SQL.QueryRow(`
SELECT m.id FROM media_item m
JOIN library_file f ON f.media_item_id = m.id
WHERE f.library_id = ? AND m.kind = 'tv' LIMIT 1`, libID).Scan(&itemID); err != nil {
		t.Fatalf("virtual tv item not created: %v", err)
	}
	readAssets := func() (poster, seasonPoster, still string) {
		if err := app.DB.SQL.QueryRow(`
SELECT COALESCE(md.poster_file, ''), COALESCE(ms.poster_file, ''), COALESCE(me.still_file, '')
FROM media_item m
LEFT JOIN media_metadata md ON md.media_item_id = m.id
LEFT JOIN media_season ms ON ms.media_item_id = m.id AND ms.season_number = 1
LEFT JOIN media_episode me ON me.media_item_id = m.id AND me.season_number = 1 AND me.episode_number = 1
WHERE m.id = ?`, itemID).Scan(&poster, &seasonPoster, &still); err != nil {
			t.Fatalf("read assets: %v", err)
		}
		return
	}
	assertAssetFile := func(rel string) {
		t.Helper()
		if rel == "" {
			t.Fatalf("asset file reference missing")
		}
		target := filepath.Join(app.Cfg.MetadataDir, "images", filepath.FromSlash(rel))
		if info, err := os.Stat(target); err != nil || info.Size() == 0 {
			t.Fatalf("asset %q missing: %v", rel, err)
		}
	}
	poster, seasonPoster, still := readAssets()
	assertAssetFile(poster)
	assertAssetFile(seasonPoster)
	assertAssetFile(still)

	rec = doRequest(t, app, http.MethodGet,
		fmt.Sprintf("/api/v1/libraries/%d/items/%d/episodes?season_number=1", libID, itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("episodes status=%d body=%s", rec.Code, rec.Body.String())
	}
	eps := dataMap(t, rec)["episodes"].([]any)
	if len(eps) != 1 {
		t.Fatalf("episodes=%v", eps)
	}
	stillURL, _ := eps[0].(map[string]any)["still_url"].(string)
	if !strings.HasPrefix(stillURL, fmt.Sprintf("/images/assets/%d/", itemID)) {
		t.Fatalf("episode still_url=%q", stillURL)
	}

	token, auth := jfTestAuth(t, app, "virtual-tv-device")
	itemGUID := jfGUID(jfKindItem, itemID, 0, 0)
	seasonGUID := jfGUID(jfKindSeason, itemID, 1, 0)
	episodeGUID := jfGUID(jfKindEpisode, itemID, 1, 1)
	for _, guid := range []string{itemGUID, seasonGUID, episodeGUID} {
		rec = doRequest(t, app, http.MethodGet, "/Items/"+guid+"/Images/Primary?ApiKey="+token, "", auth)
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
			t.Fatalf("image %s status=%d len=%d", guid, rec.Code, rec.Body.Len())
		}
	}

	info := decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+episodeGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))
	sources := info["MediaSources"].([]any)
	if len(sources) == 0 {
		t.Fatalf("playback info sources=%v", info)
	}
	ms := sources[0].(map[string]any)
	path, _ := ms["Path"].(string)
	if ms["Protocol"] != "Http" || ms["IsRemote"] != true || !strings.Contains(path, "/api/v1/playback/share/") {
		t.Fatalf("share media source=%s", jsonString(ms))
	}
	rec = doRequest(t, app, http.MethodGet, "/Videos/"+episodeGUID+"/stream?static=true&ApiKey="+token, "", auth)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "cdn.example.com") {
		t.Fatalf("stream status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/Items/"+episodeGUID+"/Download?ApiKey="+token, "", auth)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "cdn.example.com") {
		t.Fatalf("download status=%d location=%q body=%s", rec.Code, rec.Header().Get("Location"), rec.Body.String())
	}

	// Re-importing an existing virtual share backfills artwork for linked items.
	for _, rel := range []string{poster, seasonPoster, still} {
		_ = os.Remove(filepath.Join(app.Cfg.MetadataDir, "images", filepath.FromSlash(rel)))
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = NULL WHERE media_item_id = ?`, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_season SET poster_file = NULL WHERE media_item_id = ? AND season_number = 1`, itemID); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_episode SET still_file = NULL WHERE media_item_id = ? AND season_number = 1 AND episode_number = 1`, itemID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	poster, seasonPoster, still = readAssets()
	assertAssetFile(poster)
	assertAssetFile(seasonPoster)
	assertAssetFile(still)
}

func TestVirtualLibraryTVImportFetchesProfileOnce(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addShow(602, "多集剧", 2025, 3)
	m := newMock115(t)
	m.setFiles("多集剧 (2025)", "Show.S01E01.mkv", "Show.S01E02.mkv", "Show.S01E03.mkv")
	app.Pan115 = newTest115Client(m)
	admin := adminCookies(t, app)
	accountID := createTest115Account(t, app, admin)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries",
		`{"name":"多集虚拟库","kind":"tv","source":"tmdb","is_virtual":true,"root_paths":[]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create virtual library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	body := fmt.Sprintf(`{"provider":"115","account_id":%d,"links":["https://115.com/s/swtest?password=pw1"]}`, accountID)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/share-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("import status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	var files, items int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE library_id = ?`, libID).Scan(&files)
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(DISTINCT media_item_id) FROM library_file WHERE library_id = ?`, libID).Scan(&items)
	if files != 3 || items != 1 {
		t.Fatalf("files=%d items=%d", files, items)
	}
	var episodes int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM media_episode WHERE media_item_id IN (SELECT media_item_id FROM library_file WHERE library_id = ?)`, libID).Scan(&episodes)
	if episodes != 3 {
		t.Fatalf("episodes=%d, want 3", episodes)
	}
	if got := upstream.callCount("/3/search/tv"); got != 1 {
		t.Fatalf("TV search fetched %d times, want 1", got)
	}
	upstream.mu.Lock()
	detailCalls := 0
	for _, call := range upstream.calls {
		if call == "/3/tv/602" {
			detailCalls++
		}
	}
	upstream.mu.Unlock()
	if detailCalls != 2 {
		t.Fatalf("TV detail fetched %d times, want 2 (resolution detail + profile)", detailCalls)
	}
}

func TestM4JellyfinImageKindsCollectionsAndPersons(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSeedCollections(t, app)
	jfTestSeedPersons(t, app)
	token, auth := jfTestAuth(t, app, "images-device")

	// Local item assets.
	writeAsset := func(rel, body string) {
		t.Helper()
		target := filepath.Join(app.Cfg.MetadataDir, "images", filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeAsset("1/poster.jpg", "item-poster")
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET poster_file = '1/poster.jpg', updated_at = '2026-01-02 00:00:00.000000' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	writeAsset("2/season-1.jpg", "season-poster")
	if _, err := app.DB.SQL.Exec(`UPDATE media_season SET poster_file = '2/season-1.jpg', updated_at = '2026-01-02 00:00:00.000000' WHERE media_item_id = 2 AND season_number = 1`); err != nil {
		t.Fatal(err)
	}
	writeAsset("2/s01e01.jpg", "episode-still")
	if _, err := app.DB.SQL.Exec(`UPDATE media_episode SET still_file = '2/s01e01.jpg', updated_at = '2026-01-02 00:00:00.000000' WHERE media_item_id = 2 AND season_number = 1 AND episode_number = 1`); err != nil {
		t.Fatal(err)
	}
	peopleRoot := app.Cfg.PeopleImagesDir
	if peopleRoot == "" {
		peopleRoot = filepath.Join(app.Cfg.MetadataDir, "people")
	}
	personTarget := filepath.Join(peopleRoot, "original", "p1", "p1.jpg")
	if err := os.MkdirAll(filepath.Dir(personTarget), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(personTarget, []byte("person-photo"), 0o644); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		guid string
		want string
	}{
		{"item", jfGUID(jfKindItem, 1, 0, 0), "item-poster"},
		{"season", jfGUID(jfKindSeason, 2, 1, 0), "season-poster"},
		{"episode", jfGUID(jfKindEpisode, 2, 1, 1), "episode-still"},
		{"boxset", jfGUID(jfKindCollection, 1, 0, 0), "item-poster"},
		{"collectionView", jfGUID(jfKindCollectionView, 1, 0, 0), "item-poster"},
		{"person", jfGUID(jfKindPerson, 1, 0, 0), "person-photo"},
	} {
		rec := doRequest(t, app, http.MethodGet, "/Items/"+tc.guid+"/Images/Primary?ApiKey="+token, "", auth)
		if rec.Code != http.StatusOK || rec.Body.String() != tc.want {
			t.Fatalf("%s image status=%d body=%q", tc.name, rec.Code, rec.Body.String())
		}
	}

	// Cover tags are real image tags, not item GUIDs.
	view := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+jfGUID(jfKindCollectionView, 1, 0, 0)+"?ApiKey="+token, "", auth))
	if tags, _ := view["ImageTags"].(map[string]any); tags["Primary"] == "" || tags["Primary"] == nil || strings.Contains(tags["Primary"].(string), "-") {
		t.Fatalf("collection view cover tag=%v", view["ImageTags"])
	}
	boxset := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+jfGUID(jfKindCollection, 1, 0, 0)+"?ApiKey="+token, "", auth))
	if tags, _ := boxset["ImageTags"].(map[string]any); tags["Primary"] == "" || tags["Primary"] == nil || strings.Contains(tags["Primary"].(string), "-") {
		t.Fatalf("boxset cover tag=%v", boxset["ImageTags"])
	}
	// A person not visible in any library has no image.
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+jfGUID(jfKindPerson, 999, 0, 0)+"/Images/Primary?ApiKey="+token, "", auth); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden person image status=%d", rec.Code)
	}
}

func TestM4JellyfinPersonImageTMDBFallback(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSeedPersons(t, app)
	token, auth := jfTestAuth(t, app, "person-fallback-device")

	origResolve := shareProxyResolve
	origClient := shareProxyClient
	defer func() {
		shareProxyResolve = origResolve
		shareProxyClient = origClient
	}()
	shareProxyResolve = func(_ context.Context, host string) ([]net.IP, error) {
		if host == "image.tmdb.org" {
			return []net.IP{net.ParseIP("93.184.216.34")}, nil
		}
		return nil, fmt.Errorf("no such host")
	}
	shareProxyClient = &http.Client{
		Timeout: 5 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: shareProxyRoundTrip(func(req *http.Request) (*http.Response, error) {
			if strings.HasPrefix(req.URL.Path, "/t/p/") {
				return shareProxyTestResponse(200, "image/jpeg", "tmdb-person", nil), nil
			}
			return shareProxyTestResponse(404, "", "", nil), nil
		}),
	}
	rec := doRequest(t, app, http.MethodGet, "/Items/"+jfGUID(jfKindPerson, 1, 0, 0)+"/Images/Primary?ApiKey="+token, "", auth)
	if rec.Code != http.StatusOK || rec.Body.String() != "tmdb-person" {
		t.Fatalf("person fallback status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestVirtualLibraryTVImportFetchesProfileOncePerShow(t *testing.T) {
	app := newAcceptanceTestApp(t)
	upstream := newFakeTMDB(t)
	upstream.addShow(601, "缓存测试剧", 2025, 3)
	admin := adminCookies(t, app)
	// Point the seeded TV library at a local folder with three episodes.
	tvRoot := t.TempDir()
	if _, err := app.DB.SQL.Exec(`UPDATE library SET root_paths = ? WHERE id = 2`, fmt.Sprintf(`[%q]`, tvRoot)); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		dir := filepath.Join(tvRoot, "缓存测试剧")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		name := filepath.Join(dir, fmt.Sprintf("Show.S01E%02d.mkv", i))
		if err := os.WriteFile(name, []byte("video"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/2/scan", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitJobDone(t, app, dataMap(t, rec)["job_id"].(string))
	if got := upstream.callCount("/3/search/tv"); got != 1 {
		t.Fatalf("TV search fetched %d times, want 1", got)
	}
	upstream.mu.Lock()
	detailCalls := 0
	for _, call := range upstream.calls {
		if call == "/3/tv/601" {
			detailCalls++
		}
	}
	upstream.mu.Unlock()
	if detailCalls != 2 {
		t.Fatalf("TV detail fetched %d times, want 2 (resolution detail + profile)", detailCalls)
	}
}
