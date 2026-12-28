package library

import (
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

func TestCloudCategoryMovieRules(t *testing.T) {
	cases := []struct {
		name string
		meta CloudMediaMeta
		want string
	}{
		{"animation wins over country", CloudMediaMeta{GenreIDs: []int{16}, Countries: []string{"CN"}}, "动画电影"},
		{"mainland", CloudMediaMeta{GenreIDs: []int{18}, Countries: []string{"CN"}, OriginalLanguage: "zh"}, "国产电影"},
		{"hk", CloudMediaMeta{Countries: []string{"HK"}}, "港台电影"},
		{"korea", CloudMediaMeta{OriginalLanguage: "ko", Countries: []string{"KR"}}, "韩国电影"},
		{"japan", CloudMediaMeta{OriginalLanguage: "ja"}, "日本电影"},
		{"western", CloudMediaMeta{OriginalLanguage: "en", Countries: []string{"GB"}}, "欧美电影"},
		{"fallback", CloudMediaMeta{OriginalLanguage: "th", Countries: []string{"TH"}}, "其他电影"},
	}
	for _, tc := range cases {
		if got := CloudCategory(scrapeconf.DefaultCategoryRules(), "movie", tc.meta); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestCloudCategoryTVRules(t *testing.T) {
	cases := []struct {
		name string
		meta CloudMediaMeta
		want string
	}{
		{"cn anime", CloudMediaMeta{GenreIDs: []int{16}, Countries: []string{"CN"}}, "国漫"},
		{"jp anime", CloudMediaMeta{GenreIDs: []int{16}, Countries: []string{"JP"}}, "日漫"},
		{"us anime", CloudMediaMeta{GenreIDs: []int{16}, Countries: []string{"US"}}, "欧美动漫"},
		{"kids", CloudMediaMeta{GenreIDs: []int{10762}}, "儿童动漫"},
		{"documentary", CloudMediaMeta{GenreIDs: []int{99}, Countries: []string{"CN"}}, "纪录片"},
		{"variety", CloudMediaMeta{GenreIDs: []int{10767}}, "综艺"},
		{"mainland", CloudMediaMeta{GenreIDs: []int{18}, Countries: []string{"CN"}}, "国产剧"},
		{"taiwan", CloudMediaMeta{Countries: []string{"TW"}}, "港台剧"},
		{"western", CloudMediaMeta{Countries: []string{"GB"}}, "欧美剧"},
		{"japan", CloudMediaMeta{Countries: []string{"JP"}}, "日剧"},
		{"korea", CloudMediaMeta{Countries: []string{"KR"}}, "韩剧"},
		{"fallback", CloudMediaMeta{Countries: []string{"TH"}}, "其他剧"},
	}
	for _, tc := range cases {
		if got := CloudCategory(scrapeconf.DefaultCategoryRules(), "tv", tc.meta); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestCloudCategoryCustomRules(t *testing.T) {
	rules := scrapeconf.CategoryRules{
		MovieFallback: "未分类电影",
		TVFallback:    "",
		Rules: []scrapeconf.CategoryRule{
			{Name: "华语动画", Kinds: []string{"movie", "tv"}, GenreIDs: []int{16}, Languages: []string{"zh", "yue"}, Countries: []string{"CN", "TW"}},
			{Name: "科幻大片", Kinds: []string{"movie"}, GenreIDs: []int{878, 28}, Languages: []string{"en"}},
			{Name: "通用短片", Languages: []string{"th"}},
			{Name: "剧集纪录", Kinds: []string{"tv"}, GenreIDs: []int{99}},
		},
	}
	cases := []struct {
		name string
		kind string
		meta CloudMediaMeta
		want string
	}{
		{"first match wins", "movie", CloudMediaMeta{GenreIDs: []int{16}, OriginalLanguage: "zh", Countries: []string{"CN"}}, "华语动画"},
		{"tv shares movie rule when kinds overlap", "tv", CloudMediaMeta{GenreIDs: []int{16}, OriginalLanguage: "yue", Countries: []string{"TW"}}, "华语动画"},
		{"conditions are AND-ed", "movie", CloudMediaMeta{GenreIDs: []int{878}, OriginalLanguage: "ja"}, "未分类电影"},
		{"genre and language match", "movie", CloudMediaMeta{GenreIDs: []int{28}, OriginalLanguage: "en", Countries: []string{"GB"}}, "科幻大片"},
		{"empty kinds matches any kind", "tv", CloudMediaMeta{OriginalLanguage: "th"}, "通用短片"},
		{"tv-only rule skipped for movies", "movie", CloudMediaMeta{GenreIDs: []int{99}, Countries: []string{"CN"}}, "未分类电影"},
		{"empty tv fallback returns empty category", "tv", CloudMediaMeta{OriginalLanguage: "fr"}, ""},
	}
	for _, tc := range cases {
		if got := CloudCategory(rules, tc.kind, tc.meta); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

func TestCloudMediaMetaFromTMDB(t *testing.T) {
	movie := cloudMediaMetaFromTMDB("movie", map[string]any{
		"original_language": "ja",
		"genres":            []any{map[string]any{"id": float64(16)}},
		"production_countries": []any{
			map[string]any{"iso_3166_1": "JP"},
		},
	})
	if CloudCategory(scrapeconf.DefaultCategoryRules(), "movie", movie) != "动画电影" {
		t.Fatalf("movie meta=%+v category=%q", movie, CloudCategory(scrapeconf.DefaultCategoryRules(), "movie", movie))
	}

	tv := cloudMediaMetaFromTMDB("tv", map[string]any{
		"original_language": "ko",
		"genres":            []any{map[string]any{"id": float64(18)}},
		"origin_country":    []any{"KR"},
	})
	if len(tv.Countries) != 1 || tv.Countries[0] != "KR" {
		t.Fatalf("tv meta=%+v", tv)
	}
	if CloudCategory(scrapeconf.DefaultCategoryRules(), "tv", tv) != "韩剧" {
		t.Fatalf("tv category=%q", CloudCategory(scrapeconf.DefaultCategoryRules(), "tv", tv))
	}
}

func TestCloudDirectories(t *testing.T) {
	if got := CloudTransferPath(""); got != "/MovieClaw/云下载" {
		t.Errorf("default transfer=%q", got)
	}
	if got := CloudTransferPath("MyCloud/下载/"); got != "/MyCloud/下载" {
		t.Errorf("transfer=%q", got)
	}
	if got := CloudOrganizePath(""); got != "/MovieClaw/整理" {
		t.Errorf("default organize=%q", got)
	}
	season := 2
	if got := CloudOrganizeFolderPath("/Org", "日剧", "测试/剧集", 2024, 900, "tv", &season); got != "/Org/日剧/测试 剧集 (2024) [tmdb-900]/Season 02" {
		t.Errorf("tv organize path=%q", got)
	}
	if got := CloudOrganizeFolderPath("", "其他电影", "Demo", 0, 0, "movie", nil); got != "/MovieClaw/整理/其他电影/Demo" {
		t.Errorf("movie organize path=%q", got)
	}
}
