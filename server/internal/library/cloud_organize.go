package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

// CloudMediaMeta is the subset of TMDB metadata used by the secondary
// category rules (mirrors NanShare's category settings).
type CloudMediaMeta struct {
	OriginalLanguage string
	Countries        []string
	GenreIDs         []int
}

func categoryRuleKindMatches(kinds []string, kind string) bool {
	if len(kinds) == 0 {
		return true
	}
	for _, k := range kinds {
		if strings.EqualFold(strings.TrimSpace(k), kind) {
			return true
		}
	}
	return false
}

func categoryRuleMatches(rule scrapeconf.CategoryRule, meta CloudMediaMeta) bool {
	if len(rule.GenreIDs) > 0 {
		matched := false
		for _, want := range rule.GenreIDs {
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
	if len(rule.Languages) > 0 {
		got := strings.ToLower(strings.TrimSpace(meta.OriginalLanguage))
		matched := false
		for _, want := range rule.Languages {
			if got == strings.ToLower(strings.TrimSpace(want)) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if len(rule.Countries) > 0 {
		want := map[string]bool{}
		for _, c := range rule.Countries {
			want[strings.ToUpper(strings.TrimSpace(c))] = true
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
// using the configured ordered rules. Empty kinds match both movie and tv;
// non-empty condition groups are AND-ed and values within a group are OR-ed.
func CloudCategory(rules scrapeconf.CategoryRules, kind string, meta CloudMediaMeta) string {
	for _, rule := range rules.Rules {
		if !categoryRuleKindMatches(rule.Kinds, kind) {
			continue
		}
		if categoryRuleMatches(rule, meta) {
			return rule.Name
		}
	}
	if kind == "tv" {
		return rules.TVFallback
	}
	return rules.MovieFallback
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
