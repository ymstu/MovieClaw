package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newReelTestApp(t *testing.T) *App {
	t.Helper()
	app := newAcceptanceTestApp(t)
	app.reelNoBackground = true
	oldIndex := reelReadContainerIndex
	oldGrab := reelGrabFrame
	oldLuma := reelMeanLuma
	reelReadContainerIndex = func(path string) *reelContainerIndex { return nil }
	reelGrabFrame = func(ctx context.Context, videoPath, destPath string, seconds float64, hdr *string) bool {
		return false
	}
	_ = oldLuma
	t.Cleanup(func() {
		reelReadContainerIndex = oldIndex
		reelGrabFrame = oldGrab
		reelMeanLuma = oldLuma
	})
	return app
}

func reelTestFeed(t *testing.T, app *App, cookies []*http.Cookie, query string) map[string]any {
	t.Helper()
	target := "/api/v1/reels"
	if query != "" {
		target += "?" + query
	}
	rec := doRequest(t, app, http.MethodGet, target, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("feed %s status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func reelTestFacets(t *testing.T, app *App, cookies []*http.Cookie, query string) map[string]any {
	t.Helper()
	target := "/api/v1/reels/facets"
	if query != "" {
		target += "?" + query
	}
	rec := doRequest(t, app, http.MethodGet, target, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("facets %s status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func TestReelsFeedFacetsEventsAcceptance(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)

	feed := reelTestFeed(t, app, admin, "seed=42&limit=10")
	if feed["has_more"] != false {
		t.Fatalf("has_more=%v", feed["has_more"])
	}
	items, ok := feed["items"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("items=%v", feed["items"])
	}
	byItem := map[float64]map[string]any{}
	for _, raw := range items {
		it := raw.(map[string]any)
		title := it["title"].(map[string]any)
		byItem[title["media_item_id"].(float64)] = it
	}
	movie := byItem[1]
	if movie == nil {
		t.Fatalf("missing movie: %v", items)
	}
	mt := movie["title"].(map[string]any)
	if mt["kind"] != "movie" || mt["name"] != "某电影" || mt["runtime_minutes"].(float64) != 95 {
		t.Fatalf("movie title=%v", mt)
	}
	if mt["favorite"] != true || mt["played"] != false {
		t.Fatalf("movie marks=%v", mt)
	}
	if mt["progress_percent"] == nil || mt["progress_percent"].(float64) != 1 {
		t.Fatalf("movie progress=%v", mt["progress_percent"])
	}
	seg := movie["segment"].(map[string]any)
	if seg["method"] != "position" {
		t.Fatalf("segment=%v", seg)
	}
	if seg["duration_ms"].(float64) != 5700*1000 {
		t.Fatalf("duration_ms=%v", seg["duration_ms"])
	}
	play := movie["play"].(map[string]any)
	if play["mode"] != "seek" || play["disc"] != nil {
		t.Fatalf("play=%v", play)
	}
	if play["audio_ordinal"].(float64) != 0 {
		t.Fatalf("audio=%v", play["audio_ordinal"])
	}
	sub := play["subtitle"].(map[string]any)
	if sub["ordinal"].(float64) != 0 || sub["format"] != "srt" {
		t.Fatalf("subtitle=%v", sub)
	}
	if !strings.Contains(sub["url"].(string), "/api/v1/playback/files/1/subtitles?track=embedded:0&start_ms=") {
		t.Fatalf("subtitle url=%v", sub["url"])
	}
	if !strings.HasPrefix(movie["id"].(string), "rl_1_") {
		t.Fatalf("id=%v", movie["id"])
	}
	show := byItem[2]
	st := show["title"].(map[string]any)
	if st["kind"] != "tv" || st["episode"].(map[string]any)["episode"].(float64) != 1 {
		t.Fatalf("show title=%v", st)
	}

	facets := reelTestFacets(t, app, admin, "")
	if facets["total"].(float64) != 2 || facets["filterable"] != true {
		t.Fatalf("facets=%v", facets)
	}
	genres := facets["genres"].([]any)
	if len(genres) != 1 || genres[0].(map[string]any)["value"] != "18" || genres[0].(map[string]any)["count"].(float64) != 2 {
		t.Fatalf("genres=%v", genres)
	}
	kinds := facets["kinds"].([]any)
	if len(kinds) != 2 {
		t.Fatalf("kinds=%v", kinds)
	}
	watch := facets["watch"].([]any)
	if len(watch) != 1 || watch[0].(map[string]any)["count"].(float64) != 1 {
		t.Fatalf("watch=%v", watch)
	}

	body := fmt.Sprintf(`{"events":[
		{"reel_id":%q,"kind":"impression","media_item_id":1,"file_id":1},
		{"reel_id":%q,"kind":"first_frame","wait_ms":420,"mode":""},
		{"reel_id":%q,"kind":"fullscreen","watched_ms":5000,"position_ms":12000,"detail":{"a":1}},
		{"reel_id":%q,"kind":"leave","watched_ms":12000}
	]}`, movie["id"], movie["id"], movie["id"], movie["id"])
	rec := doRequest(t, app, http.MethodPost, "/api/v1/reels/events", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("events status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["accepted"].(float64) != 4 {
		t.Fatalf("accepted=%v", rec.Body.String())
	}
	var rows int
	if err := app.DB.SQL.QueryRow(`SELECT count(*) FROM reel_event`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 4 {
		t.Fatalf("reel_event rows=%d", rows)
	}
	var mode string
	if err := app.DB.SQL.QueryRow(`SELECT mode FROM reel_event WHERE kind='first_frame'`).Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if mode != "seek" {
		t.Fatalf("empty mode stored as %q", mode)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/reels/events", `{"events":[{"reel_id":"x","kind":"hack"}]}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad event status=%d body=%s", rec.Code, rec.Body.String())
	}
	// no playback state writes from events
	var states int
	if err := app.DB.SQL.QueryRow(`SELECT count(*) FROM playback_state WHERE media_item_id=2`).Scan(&states); err != nil {
		t.Fatal(err)
	}
	if states != 0 {
		t.Fatalf("unexpected states=%d", states)
	}
}

func TestReelsOtherPoolAndFallback(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	// Add a local video library and two video items/files.
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO library (created_at, updated_at, name, kind, root_paths, is_default, write_media_assets, match_rules, sort_order, auto_clear_missing, stats_item_count, stats_episode_count, stats_file_count, stats_total_size_bytes, stats_unidentified_count, stats_missing_count, stats_ignored_count, realtime_watch, source, generate_thumbnails, exclude_from_home, access_mode, admin_visible, extract_chapter_images, auto_series_collections, keep_local)
VALUES (?, ?, 'Other', 'video', '[]', 0, 1, '[]', 2, 0, 2, 0, 2, 0, 0, 0, 0, 1, 'local', 1, 0, 'everyone', 1, 0, 0, 0)`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	libID, _ := res.LastInsertId()
	for i := 1; i <= 2; i++ {
		itemID := insertTmdbItem(t, app, libID, fmt.Sprintf("Home %d", i), 2020)
		if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind='video', source='local', tmdb_id=NULL, external_id=? WHERE id=?`, fmt.Sprintf("local-%d", itemID), itemID); err != nil {
			t.Fatal(err)
		}
		path := writeMediaFile(t, t.TempDir(), fmt.Sprintf("home%d.mkv", i), []byte("FAKE"))
		fileID := insertLibraryFile(t, app, libID, &itemID, path, 4, "mkv", nil)
		if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds=3600, audio_streams='[]', subtitle_streams='[]' WHERE id=?`, fileID); err != nil {
			t.Fatal(err)
		}
	}
	other := reelTestFeed(t, app, admin, "kind=video&seed=7")
	items := other["items"].([]any)
	if len(items) != 2 {
		t.Fatalf("other items=%v", other)
	}
	for _, raw := range items {
		it := raw.(map[string]any)
		title := it["title"].(map[string]any)
		if title["kind"] != "video" || title["episode"] != nil {
			t.Fatalf("other title=%v", title)
		}
	}
	facets := reelTestFacets(t, app, admin, "kind=video")
	if facets["filterable"] != false || facets["total"].(float64) != 2 {
		t.Fatalf("other facets=%v", facets)
	}
	if len(facets["genres"].([]any)) != 0 || len(facets["countries"].([]any)) != 0 || len(facets["decades"].([]any)) != 0 || len(facets["ratings"].([]any)) != 0 || len(facets["runtimes"].([]any)) != 0 {
		t.Fatalf("other facets rich dims=%v", facets)
	}
	// default pool still movies+tv, with "other" offered in kinds
	whole := reelTestFacets(t, app, admin, "")
	if whole["filterable"] != true || whole["total"].(float64) != 2 {
		t.Fatalf("whole=%v", whole)
	}
	kinds := whole["kinds"].([]any)
	if len(kinds) != 3 || kinds[2].(map[string]any)["value"] != "video" || kinds[2].(map[string]any)["count"].(float64) != 2 {
		t.Fatalf("kinds=%v", kinds)
	}
}

func TestReelsFiltersAndFacetsSkipOwnDimension(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET genre_ids='[18,10749]', origin_countries='["CN"]', release_date='2010-05-01', vote_average=8.5, runtime_minutes=101 WHERE media_item_id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET genre_ids='[28]', origin_countries='["US"]', release_date='1995-05-01', vote_average=6.5, runtime_minutes=130 WHERE media_item_id=2`); err != nil {
		t.Fatal(err)
	}
	_ = now
	whole := reelTestFacets(t, app, admin, "")
	if whole["total"].(float64) != 2 {
		t.Fatalf("total=%v", whole["total"])
	}
	genres := whole["genres"].([]any)
	if len(genres) != 3 {
		t.Fatalf("genres=%v", genres)
	}
	// genre 18 count 1, 28 count 1, 10749 count 1 sorted by value tie
	drama := reelTestFacets(t, app, admin, "g=18")
	if drama["total"].(float64) != 1 {
		t.Fatalf("drama total=%v", drama["total"])
	}
	if len(drama["genres"].([]any)) != 3 {
		t.Fatalf("skip own dimension genres=%v", drama["genres"])
	}
	countries := drama["countries"].([]any)
	if len(countries) != 1 || countries[0].(map[string]any)["value"] != "CN" {
		t.Fatalf("drama countries=%v", countries)
	}
	decades := map[string]float64{}
	for _, raw := range whole["decades"].([]any) {
		d := raw.(map[string]any)
		decades[d["value"].(string)] = d["count"].(float64)
	}
	if decades["2020s"] != 0 || decades["2010s"] != 1 || decades["1990s"] != 1 || decades["earlier"] != 0 {
		t.Fatalf("decades=%v", decades)
	}
	feed := reelTestFeed(t, app, admin, "g=18,28&seed=1")
	if len(feed["items"].([]any)) != 2 {
		t.Fatalf("g OR feed=%v", feed)
	}
	feed = reelTestFeed(t, app, admin, "g=18&rating_gte=8&seed=1")
	if len(feed["items"].([]any)) != 1 {
		t.Fatalf("g AND rating feed=%v", feed)
	}
	// member marks item 1 played -> unwatched filter and facet
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/marks", `{"media_item_id":1,"played":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark status=%d body=%s", rec.Code, rec.Body.String())
	}
	unwatched := reelTestFeed(t, app, admin, "w=unwatched&seed=1")
	if len(unwatched["items"].([]any)) != 1 {
		t.Fatalf("unwatched feed=%v", unwatched)
	}
	watch := reelTestFacets(t, app, admin, "")["watch"].([]any)
	if watch[0].(map[string]any)["count"].(float64) != 1 {
		t.Fatalf("watch facet=%v", watch)
	}
}

func TestReelsModesAndValidation(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	feed := reelTestFeed(t, app, admin, "modes=clip")
	if len(feed["items"].([]any)) != 0 || feed["has_more"] != false {
		t.Fatalf("clip-only feed=%v", feed)
	}
	for _, target := range []string{
		"/api/v1/reels?limit=0", "/api/v1/reels?offset=-1", "/api/v1/reels?seed=-1",
		"/api/v1/reels?kind=bad", "/api/v1/reels?w=nope", "/api/v1/reels?rating_gte=11",
		"/api/v1/reels/facets?hdr=maybe",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/reels", "", nil)
	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
		t.Fatalf("unauth status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func reelTestItemsByMedia(t *testing.T, feed map[string]any) map[int64]map[string]any {
	t.Helper()
	items, ok := feed["items"].([]any)
	if !ok {
		t.Fatalf("items=%v", feed["items"])
	}
	out := map[int64]map[string]any{}
	for _, raw := range items {
		item := raw.(map[string]any)
		title := item["title"].(map[string]any)
		out[int64(title["media_item_id"].(float64))] = item
	}
	return out
}

func TestReelsSubtitleWindowAndGraphic(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	streams := `[{"codec":"ass","language":"chi","title":"简体中文-ASS","default":true,"forced":true},{"codec":"subrip","language":"chi","title":"简体中文-SRT"}]`
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET subtitle_streams=? WHERE id=1`, streams); err != nil {
		t.Fatal(err)
	}
	feed := reelTestFeed(t, app, admin, "seed=1")
	movie := reelTestItemsByMedia(t, feed)[1]
	if movie == nil {
		t.Fatalf("missing movie: %v", feed)
	}
	seg := movie["segment"].(map[string]any)
	sub := movie["play"].(map[string]any)["subtitle"].(map[string]any)
	if sub["ordinal"].(float64) != 0 || sub["format"] != "ass" {
		t.Fatalf("subtitle=%v", sub)
	}
	startMS := int64(seg["start_ms"].(float64))
	endMS := int64(seg["end_ms"].(float64))
	pre := startMS - 10_000
	if pre < 0 {
		pre = 0
	}
	url := sub["url"].(string)
	if !strings.HasPrefix(url, "/api/v1/playback/files/1/subtitles?") ||
		!strings.Contains(url, "track=embedded:0") ||
		!strings.Contains(url, fmt.Sprintf("start_ms=%d", pre)) ||
		!strings.Contains(url, fmt.Sprintf("end_ms=%d", endMS+5_000)) ||
		!strings.Contains(url, "token=") {
		t.Fatalf("subtitle url=%q", url)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET subtitle_streams=? WHERE id=1`, `[{"codec":"hdmv_pgs_subtitle","language":"chi","title":"简体","default":true}]`); err != nil {
		t.Fatal(err)
	}
	feed = reelTestFeed(t, app, admin, "seed=1")
	sub = reelTestItemsByMedia(t, feed)[1]["play"].(map[string]any)["subtitle"].(map[string]any)
	if sub["codec"] != "hdmv_pgs_subtitle" || sub["url"] != nil || sub["format"] != nil {
		t.Fatalf("graphic subtitle=%v", sub)
	}
}

func TestReelsMemberOnlySeesVisibleLibraries(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`UPDATE member SET all_libraries=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO member_library_access (created_at, updated_at, member_id, library_id) VALUES (?, ?, 1, 2)`, now, now); err != nil {
		t.Fatal(err)
	}
	member := memberCookies(t, app)
	feed := reelTestFeed(t, app, member, "seed=1")
	items := reelTestItemsByMedia(t, feed)
	if len(items) != 1 || items[2] == nil {
		t.Fatalf("member feed items=%v", feed["items"])
	}
	facets := reelTestFacets(t, app, member, "")
	if facets["total"].(float64) != 1 {
		t.Fatalf("member facets=%v", facets)
	}
	adminFeed := reelTestFeed(t, app, admin, "seed=1")
	if len(reelTestItemsByMedia(t, adminFeed)) != 2 {
		t.Fatalf("admin feed=%v", adminFeed["items"])
	}
}

func TestReelsFeedLocalizationDirectorsMarksProgress(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET title_translations=? WHERE id=1`, `{"en-US":"Forrest Gump"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET genres=?, genre_ids=?, overview=?, overview_translations=?, tagline=?, logo_file=?, scrape_language='zh-CN', directors=? WHERE media_item_id=1`,
		`["剧情"]`, `[18]`, `阿甘出生在美国南方……`, `{"en-US":"A man with a low IQ..."}`, `人生就像一盒巧克力`, `logos/forrest-zh.png`, `["不该用到的名字"]`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET directors=? WHERE media_item_id=2`, `["甲","乙","丙"]`); err != nil {
		t.Fatal(err)
	}
	now := testDBNow()
	pres, err := app.DB.SQL.Exec(`INSERT INTO person (created_at, updated_at, tmdb_person_id, name, profile_path) VALUES (?, ?, 4321, '姜文', '/jiangwen.jpg')`, now, now)
	if err != nil {
		t.Fatal(err)
	}
	personID, _ := pres.LastInsertId()
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_item_person (created_at, updated_at, media_item_id, person_id, department, credit_order) VALUES (?, ?, 1, ?, 'director', 0)`, now, now, personID); err != nil {
		t.Fatal(err)
	}
	// movie watched halfway: 1440s of 5700s = 25%; show episode marked played.
	if _, err := app.DB.SQL.Exec(`UPDATE playback_state SET position_ms=1440000 WHERE media_item_id=1`); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/marks", `{"media_item_id":2,"season_number":1,"episode_number":1,"played":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark status=%d body=%s", rec.Code, rec.Body.String())
	}

	zhRec := doRequest(t, app, http.MethodGet, "/api/v1/reels?seed=1", "", map[string]string{"Accept-Language": "zh-Hans"}, admin...)
	if zhRec.Code != http.StatusOK {
		t.Fatalf("zh feed status=%d body=%s", zhRec.Code, zhRec.Body.String())
	}
	enRec := doRequest(t, app, http.MethodGet, "/api/v1/reels?seed=1", "", map[string]string{"Accept-Language": "en"}, admin...)
	if enRec.Code != http.StatusOK {
		t.Fatalf("en feed status=%d body=%s", enRec.Code, enRec.Body.String())
	}
	zhItems := reelTestItemsByMedia(t, dataMap(t, zhRec))
	enItems := reelTestItemsByMedia(t, dataMap(t, enRec))
	zhTitle := zhItems[1]["title"].(map[string]any)
	enTitle := enItems[1]["title"].(map[string]any)
	if zhTitle["name"] != "某电影" || zhTitle["overview"] != "阿甘出生在美国南方……" ||
		zhTitle["tagline"] != "人生就像一盒巧克力" || !strings.HasPrefix(zhTitle["logo_url"].(string), "/images/assets/logos/forrest-zh.png") {
		t.Fatalf("zh title=%v", zhTitle)
	}
	zhGenres := zhTitle["genres"].([]any)
	if len(zhGenres) != 1 || zhGenres[0] != "剧情" {
		t.Fatalf("zh genres=%v", zhGenres)
	}
	if enTitle["name"] != "Forrest Gump" || enTitle["overview"] != "A man with a low IQ..." ||
		enTitle["tagline"] != nil || enTitle["logo_url"] != nil {
		t.Fatalf("en title=%v", enTitle)
	}
	enGenres := enTitle["genres"].([]any)
	if len(enGenres) != 1 || enGenres[0] != "Drama" {
		t.Fatalf("en genres=%v", enGenres)
	}
	if zhTitle["progress_percent"].(float64) != 25 || zhTitle["played"] != false || zhTitle["favorite"] != true {
		t.Fatalf("movie marks=%v", zhTitle)
	}
	directors := zhTitle["directors"].([]any)
	if len(directors) != 1 {
		t.Fatalf("directors=%v", directors)
	}
	dir := directors[0].(map[string]any)
	if dir["name"] != "姜文" || dir["tmdb_person_id"].(float64) != 4321 || !strings.HasSuffix(dir["avatar_url"].(string), "/original/jiangwen.jpg") {
		t.Fatalf("director=%v", dir)
	}
	showTitle := zhItems[2]["title"].(map[string]any)
	if showTitle["played"] != true || showTitle["favorite"] != false || showTitle["progress_percent"] != nil {
		t.Fatalf("show marks=%v", showTitle)
	}
	showDirectors := showTitle["directors"].([]any)
	if len(showDirectors) != 2 || showDirectors[0].(map[string]any)["name"] != "甲" ||
		showDirectors[1].(map[string]any)["name"] != "乙" || showDirectors[0].(map[string]any)["tmdb_person_id"] != nil {
		t.Fatalf("show directors=%v", showDirectors)
	}
}

func TestReelsLedgerFallbackDiscAndUnsupportedCache(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	mediaDir := t.TempDir()
	// movie 1 becomes a bluray folder: ledger duration fallback, no subtitle, no cover.
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET container='bluray', file_path=? WHERE id=1`, mediaDir); err != nil {
		t.Fatal(err)
	}
	// broken movie with no container index but ledger duration.
	itemID := insertTmdbItem(t, app, 1, "坏片", 2021)
	path := writeMediaFile(t, mediaDir, "broken.mkv", []byte("FAKE"))
	fileID := insertLibraryFile(t, app, 1, &itemID, path, 4, "mkv", nil)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds=3600, audio_streams='[]', subtitle_streams='[]' WHERE id=?`, fileID); err != nil {
		t.Fatal(err)
	}
	reelGrabFrame = func(ctx context.Context, videoPath, destPath string, seconds float64, hdr *string) bool {
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return false
		}
		return os.WriteFile(destPath, []byte("JPEG"), 0o644) == nil
	}
	reelMeanLuma = func(path string) (float64, bool) { return 128, true }
	feed := reelTestFeed(t, app, admin, "seed=1")
	items := reelTestItemsByMedia(t, feed)
	disc := items[1]
	if disc == nil {
		t.Fatalf("missing disc item: %v", feed["items"])
	}
	seg := disc["segment"].(map[string]any)
	play := disc["play"].(map[string]any)
	if seg["method"] != "position" || play["disc"] != "folder" || play["subtitle"] != nil || disc["cover_url"] != nil {
		t.Fatalf("disc item=%v", disc)
	}
	broken := items[itemID]
	if broken == nil {
		t.Fatalf("missing broken item: %v", feed["items"])
	}
	bseg := broken["segment"].(map[string]any)
	bplay := broken["play"].(map[string]any)
	if bseg["method"] != "position" || bplay["disc"] != nil || len(bplay["prefetch"].([]any)) != 0 ||
		bseg["start_ms"].(float64) != 1005000 || !strings.Contains(broken["cover_url"].(string), "/reels/") {
		t.Fatalf("broken item=%v", broken)
	}

	// Unsupported file is remembered (duration cleared -> recompute as unsupported).
	_ = os.Remove(filepath.Join(app.Cfg.ReelsCacheDir, fmt.Sprintf("%d.json", fileID)))
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds=NULL WHERE id=?`, fileID); err != nil {
		t.Fatal(err)
	}
	feed = reelTestFeed(t, app, admin, "seed=1")
	if reelTestItemsByMedia(t, feed)[itemID] != nil {
		t.Fatalf("unsupported file should be hidden")
	}
	raw, err := os.ReadFile(filepath.Join(app.Cfg.ReelsCacheDir, fmt.Sprintf("%d.json", fileID)))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record["uv"].(float64) != float64(reelUnsupportedVersion) || record["unsupported"] == nil {
		t.Fatalf("unsupported cache=%v", record)
	}

	// Old unsupported records without uv are recomputed.
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds=3600 WHERE id=?`, fileID); err != nil {
		t.Fatal(err)
	}
	old := fmt.Sprintf(`{"v":%d,"size":4,"unsupported":"旧规则：容器不支持"}`, reelAlgoVersion)
	if err := os.WriteFile(filepath.Join(app.Cfg.ReelsCacheDir, fmt.Sprintf("%d.json", fileID)), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	feed = reelTestFeed(t, app, admin, "seed=1")
	if reelTestItemsByMedia(t, feed)[itemID] == nil {
		t.Fatalf("old unsupported record should be recomputed")
	}
}

func TestReelsDarkFirstFrameMovesStart(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	mediaDir := t.TempDir()
	path := writeMediaFile(t, mediaDir, "movie.mkv", []byte("FAKE"))
	setFileRow(t, app, 1, path, "mkv")
	index := &reelContainerIndex{
		Container: "matroska",
		FileSize:  2_000_000_000,
		DurationS: 5700,
		HeadEnd:   4096,
	}
	for tsec := 0.0; tsec < 5700; tsec += 2 {
		index.Keyframes = append(index.Keyframes, reelKeyframe{TimeS: tsec, Offset: int64(4096 + tsec*1_000_000)})
	}
	prevIndex := reelReadContainerIndex
	reelReadContainerIndex = func(p string) *reelContainerIndex {
		if p == path {
			return index
		}
		return nil
	}
	t.Cleanup(func() { reelReadContainerIndex = prevIndex })
	plan := []float64{2, 3, 140}
	var grabbed []float64
	reelGrabFrame = func(ctx context.Context, videoPath, destPath string, seconds float64, hdr *string) bool {
		if videoPath != path {
			return false
		}
		grabbed = append(grabbed, seconds)
		if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
			return false
		}
		return os.WriteFile(destPath, []byte("JPEG"), 0o644) == nil
	}
	reelMeanLuma = func(p string) (float64, bool) {
		if len(plan) == 0 {
			return 128, true
		}
		v := plan[0]
		plan = plan[1:]
		return v, true
	}
	feed := reelTestFeed(t, app, admin, "seed=1")
	movie := reelTestItemsByMedia(t, feed)[1]
	seg := movie["segment"].(map[string]any)
	startMS := int64(seg["start_ms"].(float64))
	if startMS != 1604000 || len(grabbed) != 3 {
		t.Fatalf("start_ms=%d grabbed=%v", startMS, grabbed)
	}
	var covers []string
	root := filepath.Join(app.Cfg.MetadataDir, "images", "1", "reels", "1")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		covers = append(covers, entry.Name())
	}
	if len(covers) != 1 || covers[0] != "0001604000.jpg" {
		t.Fatalf("covers=%v", covers)
	}
	raw, err := os.ReadFile(filepath.Join(app.Cfg.ReelsCacheDir, "1.json"))
	if err != nil {
		t.Fatal(err)
	}
	var record map[string]any
	if err := json.Unmarshal(raw, &record); err != nil {
		t.Fatal(err)
	}
	if record["segment"].(map[string]any)["start_ms"].(float64) != 1604000 {
		t.Fatalf("cache record=%v", record)
	}
}

func TestReelsSameSeedStablePagination(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	first := reelTestFeed(t, app, admin, "seed=42&limit=1")
	firstItems := first["items"].([]any)
	if len(firstItems) != 1 || first["has_more"] != true {
		t.Fatalf("first page=%v", first)
	}
	seed := int64(first["seed"].(float64))
	nextOffset := int64(first["next_offset"].(float64))
	again := reelTestFeed(t, app, admin, fmt.Sprintf("seed=%d&limit=1", seed))
	if again["items"].([]any)[0].(map[string]any)["id"] != firstItems[0].(map[string]any)["id"] {
		t.Fatalf("same seed changed order")
	}
	second := reelTestFeed(t, app, admin, fmt.Sprintf("seed=%d&limit=1&offset=%d", seed, nextOffset))
	secondItems := second["items"].([]any)
	if len(secondItems) != 1 || second["has_more"] != false {
		t.Fatalf("second page=%v", second)
	}
	if secondItems[0].(map[string]any)["title"].(map[string]any)["media_item_id"] == firstItems[0].(map[string]any)["title"].(map[string]any)["media_item_id"] {
		t.Fatalf("pagination repeated item")
	}
}

func TestPyMT19937MatchesPython(t *testing.T) {
	cases := []struct {
		seed int64
		want []float64
	}{
		{0, []float64{0.8444218515250481, 0.7579544029403025, 0.420571580830845}},
		{1, []float64{0.13436424411240122, 0.8474337369372327, 0.763774618976614}},
		{42, []float64{0.6394267984578837, 0.025010755222666936, 0.27502931836911926}},
		{123456789, []float64{0.6414006161858726, 0.5421892680969495, 0.9931750662832721}},
	}
	for _, tc := range cases {
		rng := newPyRandom(tc.seed)
		for i, want := range tc.want {
			if got := rng.random(); math.Abs(got-want) > 1e-15 {
				t.Fatalf("seed=%d random[%d]=%v want %v", tc.seed, i, got, want)
			}
		}
	}
}

func reelTestPreview(t *testing.T, app *App, cookies []*http.Cookie, itemID int64, query string) map[string]any {
	t.Helper()
	target := fmt.Sprintf("/api/v1/reels/preview/%d", itemID)
	if query != "" {
		target += "?" + query
	}
	rec := doRequest(t, app, http.MethodGet, target, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview %s status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	data, _ := body["data"].(map[string]any)
	return data
}

func reelTestPreviewIndex(duration float64) *reelContainerIndex {
	idx := &reelContainerIndex{
		Container:  "matroska",
		FileSize:   10_000_000_000,
		DurationS:  duration,
		HeadEnd:    4096,
		IndexRange: &[2]int64{9_000_000_000, 9_000_050_000},
	}
	for tsec := 0.0; tsec < duration; tsec += 2 {
		idx.Keyframes = append(idx.Keyframes, reelKeyframe{TimeS: tsec, Offset: int64(4096 + tsec*1_000_000)})
	}
	return idx
}

func TestReelsPreviewHighlightMatchesFeed(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	mediaDir := t.TempDir()
	path := writeMediaFile(t, mediaDir, "movie.mkv", []byte("FAKE"))
	setFileRow(t, app, 1, path, "mkv")
	idx := reelTestPreviewIndex(3600)
	prevIndex := reelReadContainerIndex
	reelReadContainerIndex = func(p string) *reelContainerIndex {
		if p == path {
			return idx
		}
		return nil
	}
	t.Cleanup(func() { reelReadContainerIndex = prevIndex })

	item := reelTestPreview(t, app, admin, 1, "")
	if item == nil {
		t.Fatal("preview nil")
	}
	seg := item["segment"].(map[string]any)
	if seg["method"] != "position" {
		t.Fatalf("segment=%v", seg)
	}
	play := item["play"].(map[string]any)
	if play["subtitle"] != nil {
		t.Fatalf("preview subtitle should be nil: %v", play)
	}
	if !strings.HasPrefix(play["stream_url"].(string), "/api/v1/playback/files/1/stream?token=") {
		t.Fatalf("stream_url=%v", play["stream_url"])
	}
	prefetch := play["prefetch"].([]any)
	if len(prefetch) != 3 {
		t.Fatalf("prefetch=%v", prefetch)
	}
	purposes := []string{}
	for _, r := range prefetch {
		purposes = append(purposes, r.(map[string]any)["purpose"].(string))
	}
	if purposes[0] != "head" || purposes[1] != "index" || purposes[2] != "start" {
		t.Fatalf("prefetch purposes=%v", purposes)
	}
	feed := reelTestFeed(t, app, admin, "seed=1")
	feedMovie := reelTestItemsByMedia(t, feed)[1]
	if fmt.Sprint(feedMovie["segment"]) != fmt.Sprint(item["segment"]) {
		t.Fatalf("preview segment=%v feed segment=%v", item["segment"], feedMovie["segment"])
	}
}

func TestReelsPreviewResumeRecap(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	mediaDir := t.TempDir()
	path := writeMediaFile(t, mediaDir, "movie.mkv", []byte("FAKE"))
	setFileRow(t, app, 1, path, "mkv")
	idx := reelTestPreviewIndex(3600)
	prevIndex := reelReadContainerIndex
	reelReadContainerIndex = func(p string) *reelContainerIndex {
		if p == path {
			return idx
		}
		return nil
	}
	t.Cleanup(func() { reelReadContainerIndex = prevIndex })

	if _, err := app.DB.SQL.Exec(`UPDATE playback_state SET position_ms=1441000, played=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	item := reelTestPreview(t, app, admin, 1, "source=resume")
	if item == nil {
		t.Fatal("resume preview nil")
	}
	seg := item["segment"].(map[string]any)
	if seg["method"] != "resume" || seg["start_ms"].(float64) != 1410000 || seg["end_ms"].(float64) != 1441000 {
		t.Fatalf("resume segment=%v", seg)
	}
	if item["id"] != "rl_1_1410000" {
		t.Fatalf("id=%v", item["id"])
	}
	play := item["play"].(map[string]any)
	if play["subtitle"] != nil {
		t.Fatalf("resume subtitle=%v", play["subtitle"])
	}
	prefetch := play["prefetch"].([]any)
	if len(prefetch) != 3 {
		t.Fatalf("resume prefetch=%v", prefetch)
	}

	// Near the start: recap begins at 0 and ends at the resume point.
	if _, err := app.DB.SQL.Exec(`UPDATE playback_state SET position_ms=20000 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	item = reelTestPreview(t, app, admin, 1, "source=resume")
	seg = item["segment"].(map[string]any)
	if seg["method"] != "resume" || seg["start_ms"].(float64) != 0 || seg["end_ms"].(float64) != 20000 {
		t.Fatalf("near-start resume segment=%v", seg)
	}
}

func TestReelsPreviewResumeFallsBackToHighlight(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	cases := []struct {
		name  string
		state string
	}{
		{"no-state", "DELETE FROM playback_state WHERE id=1"},
		{"too-short", "UPDATE playback_state SET position_ms=5000, played=0 WHERE id=1"},
		{"played", "UPDATE playback_state SET position_ms=1441000, played=1 WHERE id=1"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := newReelTestApp(t)
			admin := adminCookies(t, app)
			if _, err := app.DB.SQL.Exec(tc.state); err != nil {
				t.Fatal(err)
			}
			item := reelTestPreview(t, app, admin, 1, "source=resume")
			if item == nil {
				t.Fatal("preview nil")
			}
			if item["segment"].(map[string]any)["method"] == "resume" {
				t.Fatalf("expected highlight fallback: %v", item["segment"])
			}
		})
	}
	_ = app
	_ = admin
}

func TestReelsPreviewSeriesResumeEpisode(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	mediaDir := t.TempDir()
	now := testDBNow()
	for ep := 2; ep <= 3; ep++ {
		path := writeMediaFile(t, mediaDir, fmt.Sprintf("S01E%02d.mkv", ep), []byte("FAKE"))
		if _, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, resolution, video_codec, duration_seconds, source, state, audio_streams, subtitle_streams, external_subtitles, local_bytes)
VALUES (?, ?, 2, 2, 1, ?, ?, 4, 'mkv', '1080p', 'h264', 3600, 'scan', 'in_place', '[]', '[]', '[]', 1)`, now, now, ep, path); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state (created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite)
VALUES (?, ?, 0, 2, 1, 3, 600000, 0, 0, 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	recap := reelTestPreview(t, app, admin, 2, "source=resume&season=1&episode=3")
	if recap == nil {
		t.Fatal("recap nil")
	}
	seg := recap["segment"].(map[string]any)
	if seg["method"] != "resume" || seg["start_ms"].(float64) != 570000 || seg["end_ms"].(float64) != 600000 {
		t.Fatalf("recap segment=%v", seg)
	}
	episode := recap["title"].(map[string]any)["episode"].(map[string]any)
	if episode["season"].(float64) != 1 || episode["episode"].(float64) != 3 {
		t.Fatalf("recap episode=%v", episode)
	}
	// Episode 1 has no resume point: fall back to the feed highlight, fixed episode 2.
	upcoming := reelTestPreview(t, app, admin, 2, "source=resume&season=1&episode=1")
	if upcoming["segment"].(map[string]any)["method"] == "resume" {
		t.Fatalf("upcoming should not be resume: %v", upcoming["segment"])
	}
	if upcoming["title"].(map[string]any)["episode"].(map[string]any)["episode"].(float64) != 2 {
		t.Fatalf("upcoming episode=%v", upcoming["title"])
	}
	plain := reelTestPreview(t, app, admin, 2, "")
	if plain["title"].(map[string]any)["episode"].(map[string]any)["episode"].(float64) != 2 {
		t.Fatalf("plain preview episode=%v", plain["title"])
	}
}

func TestReelsPreviewAnySourceAndNull(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	mediaDir := t.TempDir()
	// movie 1 is a bluray folder; preview still plays it via ledger duration.
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET container='bluray', file_path=? WHERE id=1`, mediaDir); err != nil {
		t.Fatal(err)
	}
	disc := reelTestPreview(t, app, admin, 1, "")
	if disc == nil || disc["play"].(map[string]any)["disc"] != "folder" || disc["play"].(map[string]any)["subtitle"] != nil {
		t.Fatalf("disc preview=%v", disc)
	}

	// Broken movie: no index and no ledger duration -> preview null for highlight,
	// but resume still works from the playback position.
	itemID := insertTmdbItem(t, app, 1, "坏片", 2021)
	path := writeMediaFile(t, mediaDir, "broken.mkv", []byte("FAKE"))
	fileID := insertLibraryFile(t, app, 1, &itemID, path, 4, "mkv", nil)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds=NULL, audio_streams='[]', subtitle_streams='[]' WHERE id=?`, fileID); err != nil {
		t.Fatal(err)
	}
	if got := reelTestPreview(t, app, admin, itemID, ""); got != nil {
		t.Fatalf("broken highlight should be null: %v", got)
	}
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state (created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite)
VALUES (?, ?, 0, ?, 0, 0, 600000, 0, 0, 0)`, now, now, itemID); err != nil {
		t.Fatal(err)
	}
	recap := reelTestPreview(t, app, admin, itemID, "source=resume")
	if recap == nil {
		t.Fatal("broken resume nil")
	}
	seg := recap["segment"].(map[string]any)
	if seg["method"] != "resume" || seg["start_ms"].(float64) != 570000 || seg["end_ms"].(float64) != 600000 {
		t.Fatalf("broken recap segment=%v", seg)
	}
	if len(recap["play"].(map[string]any)["prefetch"].([]any)) != 0 {
		t.Fatalf("broken recap prefetch=%v", recap["play"])
	}
}

func TestReelsPreviewVisibilityAndValidation(t *testing.T) {
	app := newReelTestApp(t)
	admin := adminCookies(t, app)
	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`UPDATE member SET all_libraries=0 WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO member_library_access (created_at, updated_at, member_id, library_id) VALUES (?, ?, 1, 2)`, now, now); err != nil {
		t.Fatal(err)
	}
	member := memberCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/reels/preview/1", "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("invisible movie preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := reelTestPreview(t, app, member, 2, ""); got == nil {
		t.Fatal("visible show preview nil")
	}
	for _, target := range []string{
		"/api/v1/reels/preview/1?source=bad",
		"/api/v1/reels/preview/1?season=-1",
		"/api/v1/reels/preview/1?episode=x",
		"/api/v1/reels/preview/abc",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
	// Missing item with no library rows: visibility passes, preview is null.
	if got := reelTestPreview(t, app, admin, 9999, ""); got != nil {
		t.Fatalf("missing item preview=%v", got)
	}
}
