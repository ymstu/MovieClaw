package httpapi

import (
	"net/http"
	"strings"
	"testing"
)

func galleryGroupIDs(t *testing.T, app *App, query string, cookies ...*http.Cookie) []int64 {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/favorites/gallery"+query, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("gallery %s status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	raw, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("gallery data not array: %s", rec.Body.String())
	}
	out := make([]int64, 0, len(raw))
	for _, item := range raw {
		out = append(out, int64(item.(map[string]any)["media_item_id"].(float64)))
	}
	return out
}

func galleryGroup(t *testing.T, groups []any, itemID int64) map[string]any {
	t.Helper()
	for _, raw := range groups {
		g := raw.(map[string]any)
		if int64(g["media_item_id"].(float64)) == itemID {
			return g
		}
	}
	t.Fatalf("gallery group %d missing: %v", itemID, groups)
	return nil
}

func assertIDList(t *testing.T, got []int64, want ...int64) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("ids=%v want=%v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("ids=%v want=%v", got, want)
		}
	}
}

func TestPlaybackFavoritesGallerySortsVisibilityAndImages(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if ids := galleryGroupIDs(t, app, "", member...); len(ids) != 0 {
		t.Fatalf("member without favorites ids=%v", ids)
	}
	for _, q := range []string{"?sort=probing", "?sort=bad", "?order=bad", "?limit=0", "?limit=101", "?offset=-1"} {
		if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/favorites/gallery"+q, "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("gallery %s status=%d body=%s", q, rec.Code, rec.Body.String())
		}
	}

	nowStr := formatDBNow()
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := app.DB.SQL.Exec(query, args...); err != nil {
			t.Fatalf("seed query: %v", err)
		}
	}
	insertItem := func(id, tmdbID int64, kind, title, poster, backdrop string) {
		exec(`INSERT INTO media_item (id, created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status, poster_path, backdrop_path, scrape_library_id, source, external_id)
VALUES (?, ?, ?, ?, ?, ?, ?, 2020, '[]', 'Released', ?, ?, 1, 'tmdb', ?)`,
			id, nowStr, nowStr, kind, tmdbID, title, title, poster, backdrop, tmdbID)
	}
	insertMeta := func(id, itemID int64, runtime any, release any, rating any, posterFile any, posterW, posterH any, backdropFile any) {
		exec(`INSERT INTO media_metadata (id, created_at, updated_at, media_item_id, overview, genres, runtime_minutes, release_date, content_rating, original_language, origin_countries, studios, vote_average, vote_count, directors, "cast", poster_file, backdrop_file, scraped_at, scrape_language, genre_ids, poster_width, poster_height)
VALUES (?, ?, ?, ?, '', '[]', ?, ?, NULL, 'zh', '["CN"]', '[]', ?, NULL, '[]', '[]', ?, ?, ?, 'zh-Hans', '[]', ?, ?)`,
			id, nowStr, nowStr, itemID, runtime, release, rating, posterFile, backdropFile, nowStr, posterW, posterH)
	}
	insertFile := func(id, lib, itemID, season, episode int64, path string, size int64, duration any, created string, state string, chapters, chapterImages any) {
		exec(`INSERT INTO library_file (id, created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, resolution, video_codec, duration_seconds, source, state, chapters, chapter_images)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 'mkv', '1080p', 'h264', ?, 'scan', ?, ?, ?)`,
			id, created, created, lib, itemID, season, episode, path, size, duration, state, chapters, chapterImages)
	}
	insertFav := func(id, itemID, season, episode int64, favorited, lastPlayed any) {
		exec(`INSERT INTO playback_state (id, created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, favorited_at, continue_dismissed)
VALUES (?, ?, ?, 0, ?, ?, ?, 0, 0, 0, 1, ?, ?, 0)`,
			id, nowStr, nowStr, itemID, season, episode, lastPlayed, favorited)
	}

	exec(`UPDATE media_metadata SET vote_average = 6.0 WHERE media_item_id = 1`)
	exec(`UPDATE library_file SET created_at = ?, updated_at = ?, size_bytes = 300000 WHERE id = 1`, "2026-01-01 00:00:00.000000", "2026-01-01 00:00:00.000000")

	insertItem(3, 301, "movie", "Alpha", "/alpha.jpg", "/alpha-bg.jpg")
	insertItem(4, 302, "movie", "beta", "", "")
	insertItem(5, 303, "movie", "Gamma", "", "")
	insertItem(6, 304, "tv", "Delta Show", "/delta.jpg", "/delta-bg.jpg")
	insertItem(7, 305, "movie", "Gone", "", "")

	insertMeta(10, 3, 100, "2018-01-01", 7.5, "poster3.jpg", 1000, 1500, "backdrop3.jpg")
	insertMeta(11, 4, 90, "2022-01-01", 8.5, nil, nil, nil, nil)
	insertMeta(12, 5, nil, nil, nil, nil, nil, nil, nil)
	insertMeta(13, 6, 45, "2021-06-01", 7.0, nil, nil, nil, nil)
	insertMeta(14, 7, 120, "2025-01-01", 9.0, nil, nil, nil, nil)

	insertFile(10, 1, 3, 0, 0, "/media/acceptance/movies/alpha.mkv", 200000, 100, "2026-01-10 00:00:00.000000", "in_place",
		`[{"start_ms":30000,"title":"Chapter Two"},{"start_ms":10000,"title":"Opening"},{"start_ms":150000,"title":"Outro"}]`,
		`[{"start_ms":10000,"image":"chapters/c1.jpg","frame_ms":10500},{"start_ms":30000,"image":"chapters/c2.jpg"},{"start_ms":150000,"image":"chapters/ignored.jpg"}]`)
	insertFile(11, 2, 3, 0, 0, "/media/acceptance/tv/alpha-lib2.mkv", 300000, 100, "2026-01-20 00:00:00.000000", "in_place",
		`[{"start_ms":10000,"title":"Wrong"},{"start_ms":20000,"title":"Wrong2"}]`,
		`[{"start_ms":10000,"image":"lib2/bad.jpg"}]`)
	insertFile(12, 1, 4, 0, 0, "/media/acceptance/movies/beta.mkv", 100000, 5400, "2026-01-15 00:00:00.000000", "in_place", nil, nil)
	insertFile(13, 1, 5, 0, 0, "/media/acceptance/movies/gamma.mkv", 400000, 3600, "2026-01-25 00:00:00.000000", "in_place", nil, nil)
	insertFile(14, 2, 6, 1, 1, "/media/acceptance/tv/delta.s01e01.mkv", 50000, 2700, "2026-01-05 00:00:00.000000", "in_place",
		`[{"start_ms":60000,"title":"Cold Open"},{"start_ms":120000,"title":""}]`,
		`[{"start_ms":60000,"image":"tvch/t1.jpg","frame_ms":60500},{"start_ms":120000,"image":"tvch/t2.jpg"}]`)
	insertFile(15, 1, 7, 0, 0, "/media/acceptance/movies/gone.mkv", 999999, 6000, "2026-01-30 00:00:00.000000", "trashed", nil, nil)

	exec(`INSERT INTO media_episode (id, created_at, updated_at, media_item_id, season_number, episode_number, name, air_date, runtime_minutes, still_file)
VALUES (2, ?, ?, 6, 1, 1, 'Pilot', '2021-06-01', 45, 'stills/ep1.jpg')`, nowStr, nowStr)

	insertFav(10, 3, 0, 0, "2026-02-01 00:00:00.000000", "2026-02-10 00:00:00.000000")
	insertFav(11, 4, 0, 0, "2026-03-01 00:00:00.000000", nil)
	insertFav(12, 5, 0, 0, nil, "2026-03-05 00:00:00.000000")
	insertFav(13, 6, -1, -1, "2026-04-01 00:00:00.000000", "2026-02-20 00:00:00.000000")
	insertFav(14, 7, 0, 0, "2026-05-01 00:00:00.000000", nil)

	// Default favorite time order: newest first, null favorited_at last, trashed-only item excluded.
	assertIDList(t, galleryGroupIDs(t, app, "", admin...), 6, 4, 3, 1, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?limit=2&offset=1", admin...), 4, 3)
	assertIDList(t, galleryGroupIDs(t, app, "?order=asc", admin...), 5, 1, 3, 4, 6)

	assertIDList(t, galleryGroupIDs(t, app, "?sort=title", admin...), 3, 4, 6, 5, 1)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=title&order=desc", admin...), 1, 5, 6, 4, 3)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=added_at", admin...), 5, 3, 4, 6, 1)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=added_at&order=asc", admin...), 1, 6, 4, 3, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=release_date", admin...), 4, 6, 1, 3, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=release_date&order=asc", admin...), 3, 1, 6, 4, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=rating", admin...), 4, 3, 6, 1, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=rating&order=asc", admin...), 1, 6, 3, 4, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=runtime", admin...), 6, 4, 1, 3, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=runtime&order=desc", admin...), 3, 1, 4, 6, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=size", admin...), 3, 5, 1, 4, 6)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=size&order=asc", admin...), 6, 4, 1, 5, 3)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=last_played", admin...), 5, 6, 3, 1, 4)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=last_played&order=asc", admin...), 1, 3, 6, 5, 4)

	// Gallery groups: landing library, favorite sentinel, posters/backdrops, episode stills and chapters.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/favorites/gallery", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("gallery detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	groups := decodeJSON(t, rec)["data"].([]any)
	if len(groups) != 5 {
		t.Fatalf("gallery groups=%v", groups)
	}
	g3 := galleryGroup(t, groups, 3)
	if g3["library_id"].(float64) != 1 || g3["kind"] != "movie" || g3["title"] != "Alpha" || g3["is_favorite"] != true {
		t.Fatalf("group3=%v", g3)
	}
	imgs3 := g3["images"].([]any)
	if len(imgs3) != 4 {
		t.Fatalf("group3 images=%v", imgs3)
	}
	poster := imgs3[0].(map[string]any)
	if poster["kind"] != "poster" || !strings.Contains(poster["url"].(string), "poster3.jpg") ||
		poster["aspect"].(float64) != 0.6667 || poster["label"] == "" || poster["season"] != nil || poster["episode"] != nil || poster["t_seconds"] != nil {
		t.Fatalf("poster=%v", poster)
	}
	backdrop := imgs3[1].(map[string]any)
	if backdrop["kind"] != "backdrop" || !strings.Contains(backdrop["url"].(string), "backdrop3.jpg") || backdrop["aspect"].(float64) != 1.7778 {
		t.Fatalf("backdrop=%v", backdrop)
	}
	ch1 := imgs3[2].(map[string]any)
	ch2 := imgs3[3].(map[string]any)
	if ch1["kind"] != "chapter" || !strings.Contains(ch1["url"].(string), "chapters/c1.jpg") ||
		ch1["label"] != "Opening" || ch1["t_seconds"].(float64) != 10.5 || ch1["aspect"].(float64) != 1.7778 ||
		ch2["label"] != "Chapter Two" || ch2["t_seconds"].(float64) != 30 {
		t.Fatalf("chapters=%v %v", ch1, ch2)
	}

	g6 := galleryGroup(t, groups, 6)
	if g6["library_id"].(float64) != 2 || g6["is_favorite"] != true || g6["kind"] != "tv" {
		t.Fatalf("group6=%v", g6)
	}
	imgs6 := g6["images"].([]any)
	if len(imgs6) != 5 {
		t.Fatalf("group6 images=%v", imgs6)
	}
	if p := imgs6[0].(map[string]any); p["kind"] != "poster" || !strings.Contains(p["url"].(string), "/original/delta.jpg") || p["aspect"].(float64) != 0.6667 {
		t.Fatalf("group6 poster=%v", p)
	}
	if b := imgs6[1].(map[string]any); b["kind"] != "backdrop" || !strings.Contains(b["url"].(string), "/original/delta-bg.jpg") {
		t.Fatalf("group6 backdrop=%v", b)
	}
	still := imgs6[2].(map[string]any)
	if still["kind"] != "still" || !strings.Contains(still["url"].(string), "stills/ep1.jpg") ||
		still["season"].(float64) != 1 || still["episode"].(float64) != 1 ||
		still["t_seconds"] != nil || !strings.Contains(still["label"].(string), "Pilot") {
		t.Fatalf("group6 still=%v", still)
	}
	tvch1 := imgs6[3].(map[string]any)
	tvch2 := imgs6[4].(map[string]any)
	if tvch1["kind"] != "chapter" || !strings.Contains(tvch1["url"].(string), "tvch/t1.jpg") ||
		tvch1["label"] != "Cold Open" || tvch1["t_seconds"].(float64) != 60.5 ||
		tvch1["season"].(float64) != 1 || tvch1["episode"].(float64) != 1 ||
		tvch2["t_seconds"].(float64) != 120 || tvch2["label"] == "" {
		t.Fatalf("group6 chapters=%v %v", tvch1, tvch2)
	}

	g4 := galleryGroup(t, groups, 4)
	if len(g4["images"].([]any)) != 0 || g4["library_id"].(float64) != 1 {
		t.Fatalf("empty group4=%v", g4)
	}
	if g1 := galleryGroup(t, groups, 1); len(g1["images"].([]any)) != 1 || g1["images"].([]any)[0].(map[string]any)["kind"] != "poster" {
		t.Fatalf("group1=%v", g1)
	}
	if g5 := galleryGroup(t, groups, 5); len(g5["images"].([]any)) != 0 {
		t.Fatalf("group5=%v", g5)
	}

	// Hidden library removes item 6 and shrinks item 3's size measure to its visible file.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 0 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	assertIDList(t, galleryGroupIDs(t, app, "", admin...), 4, 3, 1, 5)
	assertIDList(t, galleryGroupIDs(t, app, "?sort=size", admin...), 5, 1, 3, 4)
}
