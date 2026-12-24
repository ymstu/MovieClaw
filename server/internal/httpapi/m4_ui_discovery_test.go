package httpapi

import (
	"net/http"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

func discoverySections(t *testing.T, app *App, target string, headers map[string]string, cookies ...*http.Cookie) []map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, target, "", headers, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	raw, ok := data["sections"].([]any)
	if !ok {
		t.Fatalf("sections not array: %s", rec.Body.String())
	}
	out := make([]map[string]any, 0, len(raw))
	for _, item := range raw {
		out = append(out, item.(map[string]any))
	}
	return out
}

func TestUIDiscoveryStaticLayouts(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/ui/discovery/movie", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous discovery status=%d", rec.Code)
	}

	sections := discoverySections(t, app, "/api/v1/ui/discovery/movie", nil, member...)
	if len(sections) != 20 {
		t.Fatalf("tmdb movie sections=%d", len(sections))
	}
	first := sections[0]
	if first["collection_ref"] != "tmdb:movie:featured-weekly" || first["title"] != "本周精选" ||
		first["presentation"] != "hero" || first["preview_limit"] != 6.0 || first["supports_full_listing"] != false {
		t.Fatalf("featured section=%v", first)
	}
	if sections[1]["collection_ref"] != "tmdb:movie:trending-day" || sections[1]["title"] != "今日热榜" ||
		sections[1]["presentation"] != "ranked-row" || sections[1]["preview_limit"] != 20.0 ||
		sections[1]["supports_full_listing"] != true {
		t.Fatalf("trending section=%v", sections[1])
	}
	if sections[2]["collection_ref"] != "tmdb:movie:now-playing" || sections[2]["presentation"] != "poster-row" ||
		sections[2]["supports_full_listing"] != true {
		t.Fatalf("now playing section=%v", sections[2])
	}
	if sections[len(sections)-1]["collection_ref"] != "tmdb:movie:documentary" {
		t.Fatalf("last movie section=%v", sections[len(sections)-1])
	}

	en := discoverySections(t, app, "/api/v1/ui/discovery/movie", map[string]string{"Accept-Language": "en"}, admin...)
	if en[0]["title"] != "Featured this week" || en[1]["title"] != "Trending today" || en[4]["title"] != "Popular movies" {
		t.Fatalf("en headings=%v", en[:4])
	}
	zh := discoverySections(t, app, "/api/v1/ui/discovery/movie", map[string]string{"Accept-Language": "zh-Hans"}, admin...)
	if zh[0]["title"] != "本周精选" || zh[1]["title"] != "今日热榜" {
		t.Fatalf("zh headings=%v", zh[:2])
	}

	tv := discoverySections(t, app, "/api/v1/ui/discovery/tv", nil, admin...)
	if len(tv) != 20 || tv[0]["collection_ref"] != "tmdb:tv:featured-weekly" ||
		tv[1]["collection_ref"] != "tmdb:tv:trending-day" || tv[2]["collection_ref"] != "tmdb:tv:airing-today" ||
		tv[len(tv)-1]["collection_ref"] != "tmdb:tv:documentary" {
		t.Fatalf("tmdb tv sections=%v", tv)
	}
	for _, s := range tv[1:] {
		if s["supports_full_listing"] != true {
			t.Fatalf("tmdb tv row should support full listing: %v", s)
		}
	}

	doubanMovie := discoverySections(t, app, "/api/v1/ui/discovery/movie?provider=douban", nil, admin...)
	if len(doubanMovie) != 12 {
		t.Fatalf("douban movie sections=%d", len(doubanMovie))
	}
	dm0 := doubanMovie[0]
	if dm0["collection_ref"] != "douban:movie:movie_real_time_hotest" || dm0["title"] != "豆瓣实时热门电影" ||
		dm0["presentation"] != "ranked-row" || dm0["preview_limit"] != 30.0 || dm0["supports_full_listing"] != false {
		t.Fatalf("douban movie first=%v", dm0)
	}
	if doubanMovie[4]["collection_ref"] != "douban:movie:movie_weekly_best" || doubanMovie[4]["presentation"] != "ranked-row" {
		t.Fatalf("douban weekly best=%v", doubanMovie[4])
	}
	if doubanMovie[5]["collection_ref"] != "douban:movie:movie_high_score" || doubanMovie[5]["presentation"] != "poster-row" || doubanMovie[5]["supports_full_listing"] != true {
		t.Fatalf("douban high score=%v", doubanMovie[5])
	}
	if doubanMovie[6]["collection_ref"] != "douban:movie:movie_top250" || doubanMovie[6]["presentation"] != "ranked-row" || doubanMovie[6]["supports_full_listing"] != true {
		t.Fatalf("douban top250=%v", doubanMovie[6])
	}
	if doubanMovie[len(doubanMovie)-1]["collection_ref"] != "douban:movie:movie_love" {
		t.Fatalf("douban movie last=%v", doubanMovie[len(doubanMovie)-1])
	}
	doubanEn := discoverySections(t, app, "/api/v1/ui/discovery/movie?provider=douban", map[string]string{"Accept-Language": "en"}, admin...)
	if doubanEn[0]["title"] != "Trending movies on Douban" {
		t.Fatalf("douban en title=%v", doubanEn[0]["title"])
	}

	doubanTV := discoverySections(t, app, "/api/v1/ui/discovery/tv?provider=douban", nil, admin...)
	if len(doubanTV) != 11 {
		t.Fatalf("douban tv sections=%d", len(doubanTV))
	}
	for _, idx := range []int{0, 2, 3} {
		if doubanTV[idx]["presentation"] != "ranked-row" {
			t.Fatalf("douban tv ranked idx %d=%v", idx, doubanTV[idx])
		}
	}
	for _, s := range doubanTV {
		if s["supports_full_listing"] != false || s["preview_limit"] != 30.0 {
			t.Fatalf("douban tv row=%v", s)
		}
	}
	if doubanTV[len(doubanTV)-1]["collection_ref"] != "douban:tv:show_foreign" {
		t.Fatalf("douban tv last=%v", doubanTV[len(doubanTV)-1])
	}
}

func TestUIDiscoveryTitleKeysExistInBothLocales(t *testing.T) {
	rows := append(append(append([]discoveryRowSpec{}, tmdbMovieRows...), tmdbTVRows...), append(doubanMovieRows, doubanTVRows...)...)
	for _, locale := range []string{"zh-Hans", "en"} {
		messages := i18n.Messages(locale)
		for _, row := range rows {
			if _, ok := messages[row.TitleKey]; !ok {
				t.Errorf("locale %s missing collection title key %s", locale, row.TitleKey)
			}
		}
		if _, ok := messages["media.collections.featured"]; !ok {
			t.Errorf("locale %s missing featured collection title", locale)
		}
	}
}

func TestUIDiscoveryValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	for _, target := range []string{
		"/api/v1/ui/discovery/book",
		"/api/v1/ui/discovery/movie?provider=imdb",
		"/api/v1/ui/discovery/tv?provider=",
	} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("GET %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}
}
