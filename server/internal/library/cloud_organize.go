package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
)

// CloudMediaMeta is the subset of TMDB metadata used by the secondary
// category rules (mirrors NanShare's category settings).
type CloudMediaMeta struct {
	OriginalLanguage string
	Countries        []string
	GenreIDs         []int
}

type cloudCategoryRule struct {
	name      string
	languages []string
	countries []string
	genreIDs  []int
}

var cloudMovieCategoryRules = []cloudCategoryRule{
	{name: "动画电影", genreIDs: []int{16}},
	{name: "国产电影", countries: []string{"CN"}},
	{name: "港台电影", countries: []string{"TW", "HK"}},
	{name: "韩国电影", languages: []string{"ko"}},
	{name: "日本电影", languages: []string{"ja"}},
	{name: "欧美电影", languages: []string{"en", "fr", "de", "es", "it", "nl", "pt", "ru"}},
}

var cloudTVCategoryRules = []cloudCategoryRule{
	{name: "国漫", genreIDs: []int{16}, countries: []string{"CN", "TW", "HK"}},
	{name: "日漫", genreIDs: []int{16}, countries: []string{"JP"}},
	{name: "欧美动漫", genreIDs: []int{16}, countries: []string{"US", "FR", "GB", "DE", "ES", "IT", "NL", "PT", "RU", "UK", "CA", "AU"}},
	{name: "儿童动漫", genreIDs: []int{10762}},
	{name: "纪录片", genreIDs: []int{99}},
	{name: "综艺", genreIDs: []int{10764, 10767}},
	{name: "国产剧", countries: []string{"CN"}},
	{name: "港台剧", countries: []string{"TW", "HK"}},
	{name: "欧美剧", countries: []string{"US", "FR", "GB", "DE", "ES", "IT", "NL", "PT", "RU", "UK", "CA", "AU"}},
	{name: "日剧", countries: []string{"JP"}},
	{name: "韩剧", countries: []string{"KP", "KR"}},
}

func (r cloudCategoryRule) matches(meta CloudMediaMeta) bool {
	if len(r.genreIDs) > 0 {
		matched := false
		for _, want := range r.genreIDs {
			for _, got := range meta.GenreIDs {
				if got == want {
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(r.languages) > 0 {
		got := strings.ToLower(strings.TrimSpace(meta.OriginalLanguage))
		matched := false
		for _, want := range r.languages {
			if got == strings.ToLower(want) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(r.countries) > 0 {
		want := map[string]bool{}
		for _, c := range r.countries {
			want[strings.ToUpper(c)] = true
		}
		matched := false
		for _, got := range meta.Countries {
			if want[strings.ToUpper(strings.TrimSpace(got))] {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	return true
}

// CloudCategory resolves the secondary category folder name for a media kind
// using the same ordered rules as NanShare's category settings.
func CloudCategory(kind string, meta CloudMediaMeta) string {
	rules := cloudMovieCategoryRules
	fallback := "其他电影"
	if kind == "tv" {
		rules = cloudTVCategoryRules
		fallback = "其他剧"
	}
	for _, rule := range rules {
		if rule.matches(meta) {
			return rule.name
		}
	}
	return fallback
}

// CloudOrganizeFolderPath builds the organized target folder:
// <organize root>/<secondary category>/片名 (年份) [tmdb-id][/Season NN].
func CloudOrganizeFolderPath(organizeRoot, category, title string, year int, tmdbID int64, kind string, season *int) string {
	root := CloudOrganizePath(organizeRoot)
	if cat := cloudSafeName(category); cat != "" {
		root = strings.TrimRight(root, "/") + "/" + cat
	}
	return CloudFolderPath(root, title, year, tmdbID, kind, season)
}

// CloudMediaMeta loads classification metadata for a TMDB title. It prefers
// fresh TMDB details and falls back to already scraped library metadata.
func (s *Service) CloudMediaMeta(ctx context.Context, kind string, tmdbID int64) CloudMediaMeta {
	dbMeta, hasDB := s.cloudMediaMetaFromDB(ctx, kind, tmdbID)
	if tmdbID > 0 && (kind == "movie" || kind == "tv") {
		data, err := s.tmdbClient(ctx).GetJSON(ctx, fmt.Sprintf("%s/%d", kind, tmdbID), map[string]string{"language": "zh-CN"})
		if err == nil {
			if meta := cloudMediaMetaFromTMDB(kind, data); cloudMediaMetaPresent(meta) {
				return meta
			}
		}
	}
	if hasDB {
		return dbMeta
	}
	return CloudMediaMeta{}
}

func cloudMediaMetaPresent(meta CloudMediaMeta) bool {
	return meta.OriginalLanguage != "" || len(meta.Countries) > 0 || len(meta.GenreIDs) > 0
}

func (s *Service) cloudMediaMetaFromDB(ctx context.Context, kind string, tmdbID int64) (CloudMediaMeta, bool) {
	if tmdbID <= 0 {
		return CloudMediaMeta{}, false
	}
	var lang, countriesRaw, genresRaw string
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT COALESCE(mm.original_language, ''), COALESCE(mm.origin_countries, '[]'), COALESCE(mm.genre_ids, '[]')
FROM media_item mi
JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.kind = ? AND mi.tmdb_id = ?
ORDER BY mi.id LIMIT 1`, kind, tmdbID).Scan(&lang, &countriesRaw, &genresRaw)
	if err != nil {
		if err != sql.ErrNoRows {
			return CloudMediaMeta{}, false
		}
		return CloudMediaMeta{}, false
	}
	meta := CloudMediaMeta{OriginalLanguage: strings.TrimSpace(lang)}
	_ = json.Unmarshal([]byte(countriesRaw), &meta.Countries)
	var genres []any
	if json.Unmarshal([]byte(genresRaw), &genres) == nil {
		for _, raw := range genres {
			switch v := raw.(type) {
			case float64:
				meta.GenreIDs = append(meta.GenreIDs, int(v))
			case int:
				meta.GenreIDs = append(meta.GenreIDs, v)
			}
		}
	}
	return meta, true
}

func cloudMediaMetaFromTMDB(kind string, data map[string]any) CloudMediaMeta {
	meta := CloudMediaMeta{}
	if lang, ok := data["original_language"].(string); ok {
		meta.OriginalLanguage = lang
	}
	if genres, ok := data["genres"].([]any); ok {
		for _, raw := range genres {
			entry, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			switch id := entry["id"].(type) {
			case float64:
				meta.GenreIDs = append(meta.GenreIDs, int(id))
			case int:
				meta.GenreIDs = append(meta.GenreIDs, id)
			}
		}
	}
	if kind == "tv" {
		if list, ok := data["origin_country"].([]any); ok {
			for _, raw := range list {
				if v, ok := raw.(string); ok && strings.TrimSpace(v) != "" {
					meta.Countries = append(meta.Countries, strings.TrimSpace(v))
				}
			}
		}
	} else {
		if list, ok := data["production_countries"].([]any); ok {
			for _, raw := range list {
				entry, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				if v, ok := entry["iso_3166_1"].(string); ok && strings.TrimSpace(v) != "" {
					meta.Countries = append(meta.Countries, strings.TrimSpace(v))
				}
			}
		}
		if len(meta.Countries) == 0 {
			if list, ok := data["origin_country"].([]any); ok {
				for _, raw := range list {
					if v, ok := raw.(string); ok && strings.TrimSpace(v) != "" {
						meta.Countries = append(meta.Countries, strings.TrimSpace(v))
					}
				}
			}
		}
	}
	return meta
}
