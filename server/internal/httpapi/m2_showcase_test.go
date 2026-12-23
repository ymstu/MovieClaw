package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
)

type showcaseMetaOpts struct {
	Overview             *string
	OverviewTranslations *string
	Genres               string
	GenreIDs             string
	ScrapeLanguage       string
	RuntimeMinutes       *int
	ContentRating        *string
	BackdropFile         *string
	LogoFile             *string
}

type showcaseItemOpts struct {
	LibraryID         *int64
	ScrapeLibraryID   *int64
	BackdropPath      *string
	LogoPath          *string
	TitleTranslations *string
	Meta              *showcaseMetaOpts
}

var showcaseItemSeq int64

func showcaseIntPtr(v int) *int { return &v }

func showcaseOptString(p *string) any {
	if p == nil {
		return nil
	}
	return *p
}

func showcaseOptInt(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

func showcaseOptIntValue(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func insertShowcaseItem(t *testing.T, app *App, kind, title string, opts showcaseItemOpts) int64 {
	t.Helper()
	now := testDBNow()
	seq := atomic.AddInt64(&showcaseItemSeq, 1)
	res, err := app.DB.SQL.Exec(`INSERT INTO media_item
(created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status, scrape_library_id, source, external_id, backdrop_path, logo_path, title_translations)
VALUES (?, ?, ?, ?, ?, ?, 2020, '[]', 'Released', ?, 'tmdb', ?, ?, ?, ?)`,
		now, now, kind, 800000+seq, title, title, showcaseOptInt(opts.ScrapeLibraryID),
		fmt.Sprintf("showcase-%d", seq), showcaseOptString(opts.BackdropPath),
		showcaseOptString(opts.LogoPath), showcaseOptString(opts.TitleTranslations))
	if err != nil {
		t.Fatalf("insert showcase media_item: %v", err)
	}
	id, _ := res.LastInsertId()
	if opts.Meta != nil {
		meta := opts.Meta
		genres := meta.Genres
		if genres == "" {
			genres = "[]"
		}
		genreIDs := meta.GenreIDs
		if genreIDs == "" {
			genreIDs = "[]"
		}
		scrapeLanguage := meta.ScrapeLanguage
		if scrapeLanguage == "" {
			scrapeLanguage = "zh-Hans"
		}
		if _, err := app.DB.SQL.Exec(`INSERT INTO media_metadata
(created_at, updated_at, media_item_id, overview, genres, runtime_minutes, content_rating, origin_countries, studios, directors, "cast", scrape_language, genre_ids, backdrop_file, logo_file, overview_translations)
VALUES (?, ?, ?, ?, ?, ?, ?, '[]', '[]', '[]', '[]', ?, ?, ?, ?, ?)`,
			now, now, id, showcaseOptString(meta.Overview), genres,
			showcaseOptIntValue(meta.RuntimeMinutes), showcaseOptString(meta.ContentRating),
			scrapeLanguage, genreIDs, showcaseOptString(meta.BackdropFile),
			showcaseOptString(meta.LogoFile), showcaseOptString(meta.OverviewTranslations)); err != nil {
			t.Fatalf("insert showcase media_metadata: %v", err)
		}
	}
	if opts.LibraryID != nil {
		mid := id
		insertLibraryFile(t, app, *opts.LibraryID, &mid, fmt.Sprintf("/media/showcase/%d.mkv", id), 1024, "mkv", nil)
	}
	return id
}

func showcaseQuery(ids ...int64) string {
	parts := make([]string, len(ids))
	for i, id := range ids {
		parts[i] = fmt.Sprintf("ids=%d", id)
	}
	return "?" + strings.Join(parts, "&")
}

func showcaseGET(t *testing.T, app *App, query string, headers map[string]string, cookies ...*http.Cookie) []map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/showcase"+query, "", headers, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("showcase status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	raw, ok := body["data"].([]any)
	if !ok {
		t.Fatalf("showcase data is not list: %s", rec.Body.String())
	}
	out := make([]map[string]any, 0, len(raw))
	for _, entry := range raw {
		out = append(out, entry.(map[string]any))
	}
	return out
}

func showcaseStringList(t *testing.T, raw any) []string {
	t.Helper()
	items, ok := raw.([]any)
	if !ok {
		t.Fatalf("not a list: %v", raw)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		out = append(out, item.(string))
	}
	return out
}

func TestShowcaseFieldsOrderAndValidation(t *testing.T) {
	t.Setenv("TMDB_IMAGE_BASE_URL", "")
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/showcase?ids=1", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anon status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/showcase?ids=1", "", nil, member...); rec.Code != http.StatusOK {
		t.Fatalf("member status=%d body=%s", rec.Code, rec.Body.String())
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/showcase", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing ids status=%d body=%s", rec.Code, rec.Body.String())
	}
	details := validationDetailList(t, rec)
	if len(details) != 1 || details[0]["type"] != "missing" || detailLocation(details[0]) != "query.ids" {
		t.Fatalf("missing ids details=%v", details)
	}
	for _, tc := range []struct {
		query string
		loc   string
		input string
	}{
		{"?ids=1&ids=abc", "query.ids.1", "abc"},
		{"?ids=", "query.ids.0", ""},
	} {
		rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/showcase"+tc.query, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("%s status=%d body=%s", tc.query, rec.Code, rec.Body.String())
		}
		details := validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != "int_parsing" || detailLocation(details[0]) != tc.loc || details[0]["input"] != tc.input {
			t.Fatalf("%s details=%v", tc.query, details)
		}
	}

	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET backdrop_path = '/bd1.jpg', logo_path = '/logo.png' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET overview = '  一段简介。 ', genres = '["剧情","喜剧","爱情"]', genre_ids = '[18,35,10749]', scrape_language = 'zh-Hans', runtime_minutes = 109, content_rating = 'PG-13', logo_file = 'items/1/clearlogo.png', backdrop_file = NULL, overview_translations = NULL WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	logoDir := filepath.Join(app.Cfg.MetadataDir, "images", "items", "1")
	if err := os.MkdirAll(logoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	logoPath := filepath.Join(logoDir, "clearlogo.png")
	if err := os.WriteFile(logoPath, []byte("logo"), 0o644); err != nil {
		t.Fatal(err)
	}
	logoInfo, err := os.Stat(logoPath)
	if err != nil {
		t.Fatal(err)
	}
	wantLocalLogo := fmt.Sprintf("/images/assets/items/1/clearlogo.png?v=%d", logoInfo.ModTime().Unix())

	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET backdrop_path = '/bd2.jpg', logo_path = '' WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET overview = NULL, genres = '["剧情"]', genre_ids = '[18]', scrape_language = 'zh-Hans', runtime_minutes = 45, content_rating = NULL, logo_file = NULL, backdrop_file = NULL, overview_translations = NULL WHERE media_item_id = 2`); err != nil {
		t.Fatal(err)
	}

	lib1 := int64(1)
	localBackdropDir := filepath.Join(app.Cfg.MetadataDir, "images", "backdrop")
	if err := os.MkdirAll(localBackdropDir, 0o755); err != nil {
		t.Fatal(err)
	}
	localBackdropPath := filepath.Join(localBackdropDir, "local.jpg")
	if err := os.WriteFile(localBackdropPath, []byte("backdrop"), 0o644); err != nil {
		t.Fatal(err)
	}
	backdropInfo, err := os.Stat(localBackdropPath)
	if err != nil {
		t.Fatal(err)
	}
	wantLocalBackdrop := fmt.Sprintf("/images/assets/backdrop/local.jpg?v=%d", backdropInfo.ModTime().Unix())

	localItem := insertShowcaseItem(t, app, "movie", "本地图条目", showcaseItemOpts{
		LibraryID: &lib1, ScrapeLibraryID: &lib1,
		BackdropPath: strPtr("/bd3.jpg"), LogoPath: strPtr("https://assets.fanart.tv/logo.png"),
		Meta: &showcaseMetaOpts{
			Overview: strPtr("   "), Genres: `["科幻"]`, GenreIDs: `[878]`, ScrapeLanguage: "zh-Hans",
			RuntimeMinutes: showcaseIntPtr(120), BackdropFile: strPtr("backdrop/local.jpg"),
		},
	})
	tmdbLogoItem := insertShowcaseItem(t, app, "movie", "图床 Logo", showcaseItemOpts{
		LibraryID: &lib1, ScrapeLibraryID: &lib1,
		LogoPath: strPtr("/logo4.png"),
		Meta:     &showcaseMetaOpts{},
	})

	rows := showcaseGET(t, app, showcaseQuery(2, 1, 999, 1, -5, 0, localItem, tmdbLogoItem), nil, admin...)
	if len(rows) != 4 {
		t.Fatalf("rows=%v", rows)
	}
	gotOrder := make([]int64, len(rows))
	for i, row := range rows {
		gotOrder[i] = int64(row["media_item_id"].(float64))
	}
	if !reflect.DeepEqual(gotOrder, []int64{2, 1, localItem, tmdbLogoItem}) {
		t.Fatalf("order=%v", gotOrder)
	}

	row2, row1, row3, row4 := rows[0], rows[1], rows[2], rows[3]
	if row2["logo_url"] != nil {
		t.Fatalf("empty logo_path logo_url=%v", row2["logo_url"])
	}
	if row2["backdrop_url"] != "https://image.tmdb.org/t/p/w1280/bd2.jpg" {
		t.Fatalf("row2 backdrop=%v", row2["backdrop_url"])
	}
	if row2["overview"] != nil || row2["content_rating"] != nil || row2["runtime_minutes"] != float64(45) {
		t.Fatalf("row2 fields=%v", row2)
	}
	if got := showcaseStringList(t, row2["genres"]); !reflect.DeepEqual(got, []string{"剧情"}) {
		t.Fatalf("row2 genres=%v", got)
	}

	if row1["logo_url"] != wantLocalLogo {
		t.Fatalf("row1 logo=%v want=%s", row1["logo_url"], wantLocalLogo)
	}
	if row1["backdrop_url"] != "https://image.tmdb.org/t/p/w1280/bd1.jpg" {
		t.Fatalf("row1 backdrop=%v", row1["backdrop_url"])
	}
	if row1["overview"] != "一段简介。" || row1["runtime_minutes"] != float64(109) || row1["content_rating"] != "PG-13" {
		t.Fatalf("row1 fields=%v", row1)
	}
	if got := showcaseStringList(t, row1["genres"]); !reflect.DeepEqual(got, []string{"剧情", "喜剧", "爱情"}) {
		t.Fatalf("row1 genres=%v", got)
	}

	if row3["backdrop_url"] != wantLocalBackdrop {
		t.Fatalf("row3 backdrop=%v want=%s", row3["backdrop_url"], wantLocalBackdrop)
	}
	if row3["logo_url"] != "https://assets.fanart.tv/logo.png" {
		t.Fatalf("row3 logo=%v", row3["logo_url"])
	}
	if row3["overview"] != nil || row3["runtime_minutes"] != float64(120) || row3["content_rating"] != nil {
		t.Fatalf("row3 fields=%v", row3)
	}
	if got := showcaseStringList(t, row3["genres"]); !reflect.DeepEqual(got, []string{"科幻"}) {
		t.Fatalf("row3 genres=%v", got)
	}

	if row4["logo_url"] != "https://image.tmdb.org/t/p/w500/logo4.png" || row4["backdrop_url"] != nil {
		t.Fatalf("row4 urls=%v", row4)
	}
	if row4["overview"] != nil || row4["runtime_minutes"] != nil || row4["content_rating"] != nil {
		t.Fatalf("row4 fields=%v", row4)
	}
	if got := showcaseStringList(t, row4["genres"]); len(got) != 0 {
		t.Fatalf("row4 genres=%v", got)
	}
}

func TestShowcaseVisibilityAndContentLimit(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	lib1 := int64(1)
	privateID := insertSimilarLibrary(t, app, "私藏", "movie", false, "selected", true)

	publicItem := insertShowcaseItem(t, app, "movie", "公开片", showcaseItemOpts{
		LibraryID: &lib1, ScrapeLibraryID: &lib1,
		Meta: &showcaseMetaOpts{ContentRating: strPtr("G")},
	})
	privateItem := insertShowcaseItem(t, app, "movie", "私藏片", showcaseItemOpts{
		LibraryID: &privateID, ScrapeLibraryID: &privateID,
		Meta: &showcaseMetaOpts{ContentRating: strPtr("G")},
	})
	privateScrapeOnly := insertShowcaseItem(t, app, "movie", "仅刮削归属私藏", showcaseItemOpts{
		ScrapeLibraryID: &privateID,
		Meta:            &showcaseMetaOpts{ContentRating: strPtr("G")},
	})
	orphan := insertShowcaseItem(t, app, "movie", "无库条目", showcaseItemOpts{
		Meta: &showcaseMetaOpts{ContentRating: strPtr("G")},
	})

	query := showcaseQuery(publicItem, privateItem, privateScrapeOnly, orphan)
	if rows := showcaseGET(t, app, query, nil, admin...); len(rows) != 4 {
		t.Fatalf("admin rows=%v", rows)
	}
	rows := showcaseGET(t, app, query, nil, member...)
	if len(rows) != 2 || int64(rows[0]["media_item_id"].(float64)) != publicItem || int64(rows[1]["media_item_id"].(float64)) != orphan {
		t.Fatalf("member visibility rows=%v", rows)
	}

	ratedG := insertShowcaseItem(t, app, "movie", "G", showcaseItemOpts{
		LibraryID: &lib1, Meta: &showcaseMetaOpts{ContentRating: strPtr("G")},
	})
	ratedPG13 := insertShowcaseItem(t, app, "movie", "PG-13", showcaseItemOpts{
		LibraryID: &lib1, Meta: &showcaseMetaOpts{ContentRating: strPtr("PG-13")},
	})
	ratedR := insertShowcaseItem(t, app, "movie", "R", showcaseItemOpts{
		LibraryID: &lib1, Meta: &showcaseMetaOpts{ContentRating: strPtr("R")},
	})
	ratedUnrated := insertShowcaseItem(t, app, "movie", "Unrated", showcaseItemOpts{
		LibraryID: &lib1, Meta: &showcaseMetaOpts{},
	})
	noMeta := insertShowcaseItem(t, app, "movie", "No Metadata", showcaseItemOpts{LibraryID: &lib1})

	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = 13, allow_unrated = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	member = memberCookies(t, app)
	limitQuery := showcaseQuery(ratedG, ratedPG13, ratedR, ratedUnrated, noMeta)
	if rows := showcaseGET(t, app, limitQuery, nil, admin...); len(rows) != 5 {
		t.Fatalf("admin limit rows=%v", rows)
	}
	rows = showcaseGET(t, app, limitQuery, nil, member...)
	if len(rows) != 2 || int64(rows[0]["media_item_id"].(float64)) != ratedG || int64(rows[1]["media_item_id"].(float64)) != ratedPG13 {
		t.Fatalf("member limited rows=%v", rows)
	}

	if _, err := app.DB.SQL.Exec(`UPDATE member SET allow_unrated = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	member = memberCookies(t, app)
	rows = showcaseGET(t, app, limitQuery, nil, member...)
	want := []int64{ratedG, ratedPG13, ratedUnrated, noMeta}
	if len(rows) != len(want) {
		t.Fatalf("member allow_unrated rows=%v", rows)
	}
	for i, id := range want {
		if int64(rows[i]["media_item_id"].(float64)) != id {
			t.Fatalf("member allow_unrated order=%v want=%v", rows, want)
		}
	}
}

func TestShowcaseReaderLanguage(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	lib1 := int64(1)
	logoDir := filepath.Join(app.Cfg.MetadataDir, "images", "items", "77")
	if err := os.MkdirAll(logoDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logoDir, "logo.png"), []byte("logo"), 0o644); err != nil {
		t.Fatal(err)
	}
	item := insertShowcaseItem(t, app, "tv", "人生切割术", showcaseItemOpts{
		LibraryID: &lib1, ScrapeLibraryID: &lib1,
		TitleTranslations: strPtr(`{"en-US":"Severance"}`),
		LogoPath:          strPtr("/logo.png"),
		Meta: &showcaseMetaOpts{
			Overview:             strPtr("中文简介"),
			OverviewTranslations: strPtr(`{"en-US":"English overview"}`),
			Genres:               `["剧情","悬疑"]`,
			GenreIDs:             `[18,9648,10759,28]`,
			ScrapeLanguage:       "zh-Hans",
			RuntimeMinutes:       showcaseIntPtr(50),
			ContentRating:        strPtr("PG"),
			LogoFile:             strPtr("items/77/logo.png"),
		},
	})
	emptyTranslationItem := insertShowcaseItem(t, app, "movie", "空译名", showcaseItemOpts{
		LibraryID: &lib1, ScrapeLibraryID: &lib1,
		TitleTranslations: strPtr(`{"en-US":""}`),
		LogoPath:          strPtr("/logo2.png"),
		Meta:              &showcaseMetaOpts{},
	})

	zh := showcaseGET(t, app, showcaseQuery(item, emptyTranslationItem), map[string]string{"Accept-Language": "zh-Hans"}, admin...)
	if len(zh) != 2 {
		t.Fatalf("zh rows=%v", zh)
	}
	if zh[0]["overview"] != "中文简介" || zh[0]["runtime_minutes"] != float64(50) || zh[0]["content_rating"] != "PG" {
		t.Fatalf("zh fields=%v", zh[0])
	}
	if got := showcaseStringList(t, zh[0]["genres"]); !reflect.DeepEqual(got, []string{"剧情", "悬疑"}) {
		t.Fatalf("zh genres=%v", got)
	}
	logo, _ := zh[0]["logo_url"].(string)
	if !strings.HasPrefix(logo, "/images/assets/items/77/logo.png?v=") {
		t.Fatalf("zh logo=%v", zh[0]["logo_url"])
	}
	if zh[1]["logo_url"] == nil {
		t.Fatalf("zh second logo=%v", zh[1]["logo_url"])
	}

	en := showcaseGET(t, app, showcaseQuery(item, emptyTranslationItem), map[string]string{"Accept-Language": "en"}, admin...)
	if len(en) != 2 {
		t.Fatalf("en rows=%v", en)
	}
	if en[0]["overview"] != "English overview" || en[0]["logo_url"] != nil {
		t.Fatalf("en fields=%v", en[0])
	}
	if got := showcaseStringList(t, en[0]["genres"]); !reflect.DeepEqual(got, []string{"Drama", "Mystery", "Action & Adventure", "28"}) {
		t.Fatalf("en genres=%v", got)
	}
	if en[1]["logo_url"] != "https://image.tmdb.org/t/p/w500/logo2.png" {
		t.Fatalf("en empty translation logo=%v", en[1]["logo_url"])
	}

	de := showcaseGET(t, app, showcaseQuery(item), map[string]string{"Accept-Language": "de"}, admin...)
	if de[0]["overview"] != "中文简介" {
		t.Fatalf("de overview=%v", de[0]["overview"])
	}
	if got := showcaseStringList(t, de[0]["genres"]); !reflect.DeepEqual(got, []string{"Drama", "Mystery", "Action & Abenteuer", "28"}) {
		t.Fatalf("de genres=%v", got)
	}
}

func TestShowcaseMaxIDsAndEmpty(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	lib1 := int64(1)
	ids := make([]int64, 0, 62)
	for i := 0; i < 62; i++ {
		ids = append(ids, insertShowcaseItem(t, app, "movie", fmt.Sprintf("Bulk %d", i), showcaseItemOpts{
			ScrapeLibraryID: &lib1,
		}))
	}
	rows := showcaseGET(t, app, showcaseQuery(ids...), nil, admin...)
	if len(rows) != 60 {
		t.Fatalf("max ids rows=%d", len(rows))
	}
	if int64(rows[0]["media_item_id"].(float64)) != ids[0] || int64(rows[59]["media_item_id"].(float64)) != ids[59] {
		t.Fatalf("max ids order first=%v last=%v", rows[0]["media_item_id"], rows[59]["media_item_id"])
	}
	rows = showcaseGET(t, app, showcaseQuery(0, -1), nil, admin...)
	if len(rows) != 0 {
		t.Fatalf("filtered ids rows=%v", rows)
	}
}
