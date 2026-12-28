// Package scrapeconf implements the metadata.scrape and metadata.fanart setting
// domains with the same defaults, validation and partial-update semantics as
// the Python settings store.
package scrapeconf

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/cryptox"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	NSMetadata = "metadata.scrape"
	NSFanart   = "metadata.fanart"
)

// CategoryRule is one ordered secondary-category rule used when organizing
// saved cloud files. A rule matches when every non-empty condition group
// matches; values within one group are OR-ed. Kinds empty means movie + tv.
type CategoryRule struct {
	Name      string   `json:"name"`
	Kinds     []string `json:"kinds"`
	GenreIDs  []int    `json:"genre_ids"`
	Languages []string `json:"languages"`
	Countries []string `json:"countries"`
}

// CategoryRules is the global secondary-category configuration.
type CategoryRules struct {
	Rules         []CategoryRule `json:"rules"`
	MovieFallback string         `json:"movie_fallback"`
	TVFallback    string         `json:"tv_fallback"`
}

func normalizeCategoryRules(cfg CategoryRules) CategoryRules {
	if cfg.Rules == nil {
		cfg.Rules = []CategoryRule{}
	}
	for i := range cfg.Rules {
		if cfg.Rules[i].Kinds == nil {
			cfg.Rules[i].Kinds = []string{}
		}
		if cfg.Rules[i].GenreIDs == nil {
			cfg.Rules[i].GenreIDs = []int{}
		}
		if cfg.Rules[i].Languages == nil {
			cfg.Rules[i].Languages = []string{}
		}
		if cfg.Rules[i].Countries == nil {
			cfg.Rules[i].Countries = []string{}
		}
	}
	return cfg
}

// DefaultCategoryRules preserves the NanShare-inspired defaults.
func DefaultCategoryRules() CategoryRules {
	return normalizeCategoryRules(CategoryRules{
		MovieFallback: "其他电影",
		TVFallback:    "其他剧",
		Rules: []CategoryRule{
			{Name: "动画电影", Kinds: []string{"movie"}, GenreIDs: []int{16}},
			{Name: "国产电影", Kinds: []string{"movie"}, Countries: []string{"CN"}},
			{Name: "港台电影", Kinds: []string{"movie"}, Countries: []string{"TW", "HK"}},
			{Name: "韩国电影", Kinds: []string{"movie"}, Languages: []string{"ko"}},
			{Name: "日本电影", Kinds: []string{"movie"}, Languages: []string{"ja"}},
			{Name: "欧美电影", Kinds: []string{"movie"}, Languages: []string{"en", "fr", "de", "es", "it", "nl", "pt", "ru"}},
			{Name: "国漫", Kinds: []string{"tv"}, GenreIDs: []int{16}, Countries: []string{"CN", "TW", "HK"}},
			{Name: "日漫", Kinds: []string{"tv"}, GenreIDs: []int{16}, Countries: []string{"JP"}},
			{Name: "欧美动漫", Kinds: []string{"tv"}, GenreIDs: []int{16}, Countries: []string{"US", "FR", "GB", "DE", "ES", "IT", "NL", "PT", "RU", "UK", "CA", "AU"}},
			{Name: "儿童动漫", Kinds: []string{"tv"}, GenreIDs: []int{10762}},
			{Name: "纪录片", Kinds: []string{"tv"}, GenreIDs: []int{99}},
			{Name: "综艺", Kinds: []string{"tv"}, GenreIDs: []int{10764, 10767}},
			{Name: "国产剧", Kinds: []string{"tv"}, Countries: []string{"CN"}},
			{Name: "港台剧", Kinds: []string{"tv"}, Countries: []string{"TW", "HK"}},
			{Name: "欧美剧", Kinds: []string{"tv"}, Countries: []string{"US", "FR", "GB", "DE", "ES", "IT", "NL", "PT", "RU", "UK", "CA", "AU"}},
			{Name: "日剧", Kinds: []string{"tv"}, Countries: []string{"JP"}},
			{Name: "韩剧", Kinds: []string{"tv"}, Countries: []string{"KP", "KR"}},
		},
	})
}

// ScrapeSetting mirrors MetadataScrapeSetting field order.
type ScrapeSetting struct {
	LanguagePriority         []string      `json:"language_priority"`
	CertCountryPriority      []string      `json:"cert_country_priority"`
	PosterMode               string        `json:"poster_mode"`
	PosterLanguagePriority   []string      `json:"poster_language_priority"`
	BackdropLanguagePriority []string      `json:"backdrop_language_priority"`
	PosterMinWidth           int           `json:"poster_min_width"`
	BackdropMinWidth         int           `json:"backdrop_min_width"`
	PosterSize               string        `json:"poster_size"`
	BackdropSize             string        `json:"backdrop_size"`
	StillSize                string        `json:"still_size"`
	ProfileSize              string        `json:"profile_size"`
	ImageQuality             string        `json:"image_quality"`
	LogoLanguagePriority     []string      `json:"logo_language_priority"`
	FanartEnabled            bool          `json:"fanart_enabled"`
	PosterSourceOrder        []string      `json:"poster_source_order"`
	BackdropSourceOrder      []string      `json:"backdrop_source_order"`
	LogoSourceOrder          []string      `json:"logo_source_order"`
	SeasonPosterSourceOrder  []string      `json:"season_poster_source_order"`
	NamingEntryDir           string        `json:"naming_entry_dir"`
	NamingMovieFile          string        `json:"naming_movie_file"`
	NamingSeasonDir          string        `json:"naming_season_dir"`
	NamingEpisodeFile        string        `json:"naming_episode_file"`
	MirrorImages             bool          `json:"mirror_images"`
	MirrorNFO                bool          `json:"mirror_nfo"`
	MirrorEpisodeThumbs      bool          `json:"mirror_episode_thumbs"`
	CategoryRules            CategoryRules `json:"category_rules"`
}

// DefaultScrapeSetting returns the Python defaults.
func DefaultScrapeSetting() ScrapeSetting {
	return ScrapeSetting{
		LanguagePriority:         []string{},
		CertCountryPriority:      []string{"CN", "US"},
		PosterMode:               "default",
		PosterLanguagePriority:   []string{"meta", "en", "null"},
		BackdropLanguagePriority: []string{"null", "meta", "en"},
		PosterMinWidth:           500,
		BackdropMinWidth:         1920,
		PosterSize:               "",
		BackdropSize:             "",
		StillSize:                "",
		ProfileSize:              "",
		ImageQuality:             "",
		LogoLanguagePriority:     []string{"meta", "en", "orig", "null"},
		FanartEnabled:            false,
		PosterSourceOrder:        []string{"tmdb", "fanart"},
		BackdropSourceOrder:      []string{"tmdb", "fanart"},
		LogoSourceOrder:          []string{"fanart", "tmdb"},
		SeasonPosterSourceOrder:  []string{"fanart", "tmdb"},
		NamingEntryDir:           "",
		NamingMovieFile:          "",
		NamingSeasonDir:          "",
		NamingEpisodeFile:        "",
		MirrorImages:             true,
		MirrorNFO:                true,
		MirrorEpisodeThumbs:      true,
		CategoryRules:            DefaultCategoryRules(),
	}
}

// FieldError describes one validation failure.
type FieldError struct {
	Field string
	Msg   string
	Input any
}

// LoadScrape reads metadata.scrape from app_setting, falling back to defaults.
func LoadScrape(ctx context.Context, store *settings.Store) (ScrapeSetting, error) {
	s := DefaultScrapeSetting()
	raw, ok, err := store.GetRaw(ctx, NSMetadata)
	if err != nil || !ok {
		return s, err
	}
	if err := json.Unmarshal([]byte(raw), &s); err != nil {
		return DefaultScrapeSetting(), nil
	}
	if s.CategoryRules.Rules == nil && s.CategoryRules.MovieFallback == "" && s.CategoryRules.TVFallback == "" {
		s.CategoryRules = DefaultCategoryRules()
	}
	s.CategoryRules = normalizeCategoryRules(s.CategoryRules)
	return s, nil
}

// SaveScrape persists metadata.scrape.
func SaveScrape(ctx context.Context, store *settings.Store, s ScrapeSetting) error {
	raw, err := pyjson.Spaced(s)
	if err != nil {
		return err
	}
	return store.SetRaw(ctx, NSMetadata, string(raw))
}

var (
	langTagRe      = regexp.MustCompile(`^[a-z]{2}(-[A-Z]{2})?$`)
	imageTokenRe   = regexp.MustCompile(`^(meta|orig|null|[a-z]{2})$`)
	countryRe      = regexp.MustCompile(`^[A-Z]{2}$`)
	categoryLangRe = regexp.MustCompile(`^[a-z]{2,3}$`)
	tokenRe        = regexp.MustCompile(`\{(\w+)(?::0(\d)d)?\}`)
)

var posterSizes = map[string]bool{"": true, "w92": true, "w154": true, "w185": true, "w342": true, "w500": true, "w780": true, "original": true}
var backdropSizes = map[string]bool{"": true, "w300": true, "w780": true, "w1280": true, "original": true}
var stillSizes = map[string]bool{"": true, "w92": true, "w185": true, "w300": true, "original": true}
var profileSizes = map[string]bool{"": true, "w45": true, "w185": true, "h632": true, "original": true}
var imageQualities = map[string]bool{"": true, "original": true, "standard": true, "compact": true, "custom": true}

var allowedTokens = map[string]map[string]bool{
	"entry_dir":    tokenSet("title", "original_title", "english_title", "year", "tmdb_id", "imdb_id", "douban_id"),
	"movie_file":   tokenSet("title", "original_title", "english_title", "year", "tmdb_id", "imdb_id", "douban_id", "resolution", "media_source", "release_group", "video_codec", "hdr", "bit_depth", "audio", "site", "release_name"),
	"season_dir":   tokenSet("title", "original_title", "english_title", "year", "tmdb_id", "imdb_id", "douban_id", "season", "season_name"),
	"episode_file": tokenSet("title", "original_title", "english_title", "year", "tmdb_id", "imdb_id", "douban_id", "resolution", "media_source", "release_group", "video_codec", "hdr", "bit_depth", "audio", "site", "release_name", "season", "season_name", "episode", "episode_title"),
}

func tokenSet(vals ...string) map[string]bool {
	m := map[string]bool{}
	for _, v := range vals {
		m[v] = true
	}
	return m
}

func msg(locale, key string, params map[string]any) string {
	return i18n.T(locale, key, params)
}

func dedup(vals []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, v := range vals {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

func asStringList(v any) ([]string, bool) {
	arr, ok := v.([]any)
	if !ok {
		if s, ok := v.([]string); ok {
			return s, true
		}
		return nil, false
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		s, ok := item.(string)
		if !ok {
			return nil, false
		}
		out = append(out, s)
	}
	return out, true
}

func validateTemplate(locale, field, template string) string {
	labelKey := map[string]string{
		"entry_dir": "library.naming.field.entryDir", "movie_file": "library.naming.field.movieFile",
		"season_dir": "library.naming.field.seasonDir", "episode_file": "library.naming.field.episodeFile",
	}[field]
	if strings.TrimSpace(template) == "" {
		return msg(locale, "library.naming.empty", map[string]any{"field": msg(locale, labelKey, nil)})
	}
	if strings.ContainsAny(template, "/\\") {
		return msg(locale, "library.naming.separator", map[string]any{"field": msg(locale, labelKey, nil)})
	}
	var unknown []string
	for _, m := range tokenRe.FindAllStringSubmatch(template, -1) {
		if !allowedTokens[field][m[1]] {
			unknown = append(unknown, m[1])
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		sep := msg(locale, "common.list.separator", nil)
		var u []string
		for _, n := range unknown {
			u = append(u, "{"+n+"}")
		}
		var allowed []string
		for n := range allowedTokens[field] {
			allowed = append(allowed, n)
		}
		sort.Strings(allowed)
		var al []string
		for _, n := range allowed {
			al = append(al, "{"+n+"}")
		}
		return msg(locale, "library.naming.unknownTokens", map[string]any{"field": msg(locale, labelKey, nil), "unknown": strings.Join(u, sep), "allowed": strings.Join(al, sep)})
	}
	return ""
}

// ApplyPatch merges the given fields into base and validates the result.
// Present fields only; unknown fields are ignored like Pydantic.
func ApplyPatch(locale string, base ScrapeSetting, raw map[string]any) (ScrapeSetting, []FieldError) {
	s := base
	var errs []FieldError
	add := func(field, message string, input any) {
		errs = append(errs, FieldError{Field: field, Msg: message, Input: input})
	}
	if v, ok := raw["language_priority"]; ok {
		list, ok := asStringList(v)
		if !ok {
			add("language_priority", "Input should be a valid list", v)
		} else {
			cleaned := []string{}
			for _, item := range list {
				if t := strings.TrimSpace(item); t != "" {
					cleaned = append(cleaned, t)
				}
			}
			cleaned = dedup(cleaned)
			if len(cleaned) > 3 {
				add("language_priority", msg(locale, "settings.validation.languagesMax", map[string]any{"max": 3}), v)
			} else {
				bad := ""
				for _, tag := range cleaned {
					if !langTagRe.MatchString(tag) {
						bad = tag
						break
					}
				}
				if bad != "" {
					add("language_priority", msg(locale, "settings.validation.languageTag", map[string]any{"value": bad}), v)
				} else {
					s.LanguagePriority = cleaned
				}
			}
		}
	}
	if v, ok := raw["cert_country_priority"]; ok {
		list, ok := asStringList(v)
		if !ok {
			add("cert_country_priority", "Input should be a valid list", v)
		} else {
			cleaned := []string{}
			for _, item := range list {
				if t := strings.ToUpper(strings.TrimSpace(item)); t != "" {
					cleaned = append(cleaned, t)
				}
			}
			cleaned = dedup(cleaned)
			bad := ""
			if len(cleaned) == 0 {
				add("cert_country_priority", msg(locale, "settings.validation.certCountriesMin", nil), v)
			} else if len(cleaned) > 6 {
				add("cert_country_priority", msg(locale, "settings.validation.certCountriesMax", map[string]any{"max": 6}), v)
			} else {
				for _, code := range cleaned {
					if !countryRe.MatchString(code) {
						bad = code
						break
					}
				}
				if bad != "" {
					add("cert_country_priority", msg(locale, "settings.validation.countryCode", map[string]any{"value": bad}), v)
				} else {
					s.CertCountryPriority = cleaned
				}
			}
		}
	}
	if v, ok := raw["poster_mode"]; ok {
		str, ok := v.(string)
		if !ok {
			add("poster_mode", "Input should be a valid string", v)
		} else if str != "default" && str != "language" {
			add("poster_mode", msg(locale, "settings.validation.posterMode", nil), v)
		} else {
			s.PosterMode = str
		}
	}
	imageList := func(field string, dst *[]string) {
		v, ok := raw[field]
		if !ok {
			return
		}
		list, ok := asStringList(v)
		if !ok {
			add(field, "Input should be a valid list", v)
			return
		}
		cleaned := []string{}
		for _, item := range list {
			if t := strings.TrimSpace(item); t != "" {
				cleaned = append(cleaned, t)
			}
		}
		cleaned = dedup(cleaned)
		if len(cleaned) == 0 {
			add(field, msg(locale, "settings.validation.imageLanguagesMin", nil), v)
			return
		}
		if len(cleaned) > 4 {
			add(field, msg(locale, "settings.validation.imageLanguagesMax", map[string]any{"max": 4}), v)
			return
		}
		for _, tok := range cleaned {
			if !imageTokenRe.MatchString(tok) {
				add(field, msg(locale, "settings.validation.imageLanguageToken", map[string]any{"value": tok}), v)
				return
			}
		}
		*dst = cleaned
	}
	imageList("poster_language_priority", &s.PosterLanguagePriority)
	imageList("backdrop_language_priority", &s.BackdropLanguagePriority)
	imageList("logo_language_priority", &s.LogoLanguagePriority)
	sourceOrder := func(field string, dst *[]string) {
		v, ok := raw[field]
		if !ok {
			return
		}
		list, ok := asStringList(v)
		if !ok {
			add(field, "Input should be a valid list", v)
			return
		}
		cleaned := []string{}
		for _, item := range list {
			if t := strings.ToLower(strings.TrimSpace(item)); t != "" {
				cleaned = append(cleaned, t)
			}
		}
		cleaned = dedup(cleaned)
		sorted := append([]string(nil), cleaned...)
		sort.Strings(sorted)
		if len(sorted) != 2 || sorted[0] != "fanart" || sorted[1] != "tmdb" {
			add(field, msg(locale, "settings.validation.sourceOrder", map[string]any{"sources": "tmdb / fanart", "value": fmt.Sprint(cleaned)}), v)
			return
		}
		*dst = cleaned
	}
	sourceOrder("poster_source_order", &s.PosterSourceOrder)
	sourceOrder("backdrop_source_order", &s.BackdropSourceOrder)
	sourceOrder("logo_source_order", &s.LogoSourceOrder)
	sourceOrder("season_poster_source_order", &s.SeasonPosterSourceOrder)
	sizeField := func(field string, allowed map[string]bool, dst *string, kindKey string) {
		v, ok := raw[field]
		if !ok {
			return
		}
		str, ok := v.(string)
		if !ok {
			add(field, "Input should be a valid string", v)
			return
		}
		if !allowed[str] {
			choices := []string{}
			for k := range allowed {
				if k != "" {
					choices = append(choices, k)
				}
			}
			sort.Strings(choices)
			add(field, msg(locale, "settings.validation.sizeInvalid", map[string]any{"kind": msg(locale, "settings.validation."+kindKey, nil), "value": str, "choices": fmt.Sprint(choices)}), v)
			return
		}
		*dst = str
	}
	sizeField("poster_size", posterSizes, &s.PosterSize, "sizePoster")
	sizeField("backdrop_size", backdropSizes, &s.BackdropSize, "sizeBackdrop")
	sizeField("still_size", stillSizes, &s.StillSize, "sizeStill")
	sizeField("profile_size", profileSizes, &s.ProfileSize, "sizeProfile")
	if v, ok := raw["image_quality"]; ok {
		str, ok := v.(string)
		if !ok {
			add("image_quality", "Input should be a valid string", v)
		} else if !imageQualities[str] {
			add("image_quality", msg(locale, "settings.validation.imageQuality", map[string]any{"value": str}), v)
		} else {
			s.ImageQuality = str
		}
	}
	intField := func(field string, dst *int) {
		v, ok := raw[field]
		if !ok {
			return
		}
		n, ok := toInt(v)
		if !ok {
			add(field, "Input should be a valid integer", v)
			return
		}
		if n < 0 {
			add(field, "Input should be greater than or equal to 0", v)
			return
		}
		if n > 10000 {
			add(field, "Input should be less than or equal to 10000", v)
			return
		}
		*dst = n
	}
	intField("poster_min_width", &s.PosterMinWidth)
	intField("backdrop_min_width", &s.BackdropMinWidth)
	if v, ok := raw["fanart_enabled"]; ok {
		b, ok := v.(bool)
		if !ok {
			add("fanart_enabled", "Input should be a valid boolean", v)
		} else {
			s.FanartEnabled = b
		}
	}
	boolField := func(field string, dst *bool) {
		v, ok := raw[field]
		if !ok {
			return
		}
		b, ok := v.(bool)
		if !ok {
			add(field, "Input should be a valid boolean", v)
			return
		}
		*dst = b
	}
	boolField("mirror_images", &s.MirrorImages)
	boolField("mirror_nfo", &s.MirrorNFO)
	boolField("mirror_episode_thumbs", &s.MirrorEpisodeThumbs)
	nameField := func(field, tplField string, dst *string) {
		v, ok := raw[field]
		if !ok {
			return
		}
		str, ok := v.(string)
		if !ok {
			add(field, "Input should be a valid string", v)
			return
		}
		str = strings.TrimSpace(str)
		if str != "" {
			if errMsg := validateTemplate(locale, tplField, str); errMsg != "" {
				add(field, errMsg, v)
				return
			}
		}
		*dst = str
	}
	nameField("naming_entry_dir", "entry_dir", &s.NamingEntryDir)
	nameField("naming_movie_file", "movie_file", &s.NamingMovieFile)
	nameField("naming_season_dir", "season_dir", &s.NamingSeasonDir)
	nameField("naming_episode_file", "episode_file", &s.NamingEpisodeFile)
	if v, ok := raw["category_rules"]; ok {
		cfg, ruleErrs := parseCategoryRules(locale, base.CategoryRules, v)
		if len(ruleErrs) > 0 {
			errs = append(errs, ruleErrs...)
		} else {
			s.CategoryRules = cfg
		}
	}
	return s, errs
}

const (
	categoryRulesMax      = 100
	categoryLabelMaxRunes = 80
)

func validateCategoryLabel(locale, field, value string) string {
	if value == "" {
		return msg(locale, "settings.validation.categoryRuleName", nil)
	}
	if strings.ContainsAny(value, "/\\") {
		return msg(locale, "settings.validation.categoryRulePath", nil)
	}
	if len([]rune(value)) > categoryLabelMaxRunes {
		return msg(locale, "settings.validation.categoryRuleNameLength", map[string]any{"max": categoryLabelMaxRunes})
	}
	return ""
}

func parseCategoryRules(locale string, base CategoryRules, raw any) (CategoryRules, []FieldError) {
	var errs []FieldError
	add := func(message string, input any) {
		errs = append(errs, FieldError{Field: "category_rules", Msg: message, Input: input})
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		add("Input should be a valid object", raw)
		return base, errs
	}
	candidate := base
	if v, ok := obj["rules"]; ok {
		list, ok := v.([]any)
		if !ok {
			add("Input should be a valid list", v)
			return base, errs
		}
		if len(list) > categoryRulesMax {
			add(msg(locale, "settings.validation.categoryRulesMax", map[string]any{"max": categoryRulesMax}), v)
			return base, errs
		}
		rules := make([]CategoryRule, 0, len(list))
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				add("Input should be a valid object", item)
				return base, errs
			}
			rule := CategoryRule{Kinds: []string{}, GenreIDs: []int{}, Languages: []string{}, Countries: []string{}}
			nameRaw, _ := m["name"].(string)
			rule.Name = strings.TrimSpace(nameRaw)
			if message := validateCategoryLabel(locale, "category_rules", rule.Name); message != "" {
				add(message, m["name"])
				return base, errs
			}
			if v, present := m["kinds"]; present && v != nil {
				list, ok := asStringList(v)
				if !ok {
					add("Input should be a valid list", v)
					return base, errs
				}
				for _, kind := range list {
					kind = strings.ToLower(strings.TrimSpace(kind))
					if kind != "movie" && kind != "tv" {
						add(msg(locale, "settings.validation.categoryRuleKind", map[string]any{"value": kind}), v)
						return base, errs
					}
					rule.Kinds = append(rule.Kinds, kind)
				}
				rule.Kinds = dedup(rule.Kinds)
			}
			if v, present := m["genre_ids"]; present && v != nil {
				arr, ok := v.([]any)
				if !ok {
					add("Input should be a valid list", v)
					return base, errs
				}
				seen := map[int]bool{}
				for _, rawID := range arr {
					id, ok := toInt(rawID)
					if !ok || id <= 0 {
						add(msg(locale, "settings.validation.categoryRuleGenres", map[string]any{"value": fmt.Sprint(rawID)}), v)
						return base, errs
					}
					if !seen[id] {
						seen[id] = true
						rule.GenreIDs = append(rule.GenreIDs, id)
					}
				}
			}
			if v, present := m["languages"]; present && v != nil {
				list, ok := asStringList(v)
				if !ok {
					add("Input should be a valid list", v)
					return base, errs
				}
				for _, lang := range list {
					lang = strings.ToLower(strings.TrimSpace(lang))
					if lang == "" {
						continue
					}
					if !categoryLangRe.MatchString(lang) {
						add(msg(locale, "settings.validation.categoryRuleLanguages", map[string]any{"value": lang}), v)
						return base, errs
					}
					rule.Languages = append(rule.Languages, lang)
				}
				rule.Languages = dedup(rule.Languages)
			}
			if v, present := m["countries"]; present && v != nil {
				list, ok := asStringList(v)
				if !ok {
					add("Input should be a valid list", v)
					return base, errs
				}
				for _, country := range list {
					country = strings.ToUpper(strings.TrimSpace(country))
					if country == "" {
						continue
					}
					if !countryRe.MatchString(country) {
						add(msg(locale, "settings.validation.categoryRuleCountries", map[string]any{"value": country}), v)
						return base, errs
					}
					rule.Countries = append(rule.Countries, country)
				}
				rule.Countries = dedup(rule.Countries)
			}
			if len(rule.GenreIDs) == 0 && len(rule.Languages) == 0 && len(rule.Countries) == 0 {
				add(msg(locale, "settings.validation.categoryRuleCondition", nil), m)
				return base, errs
			}
			rules = append(rules, rule)
		}
		candidate.Rules = rules
	}
	fallback := func(field string, dst *string) {
		v, present := obj[field]
		if !present {
			return
		}
		s, ok := v.(string)
		if !ok {
			add("Input should be a valid string", v)
			return
		}
		s = strings.TrimSpace(s)
		if s != "" {
			if strings.ContainsAny(s, "/\\") {
				add(msg(locale, "settings.validation.categoryRulePath", nil), v)
				return
			}
			if len([]rune(s)) > categoryLabelMaxRunes {
				add(msg(locale, "settings.validation.categoryRuleNameLength", map[string]any{"max": categoryLabelMaxRunes}), v)
				return
			}
		}
		*dst = s
	}
	fallback("movie_fallback", &candidate.MovieFallback)
	fallback("tv_fallback", &candidate.TVFallback)
	if len(errs) > 0 {
		return base, errs
	}
	return candidate, nil
}

func toInt(v any) (int, bool) {
	switch n := v.(type) {
	case float64:
		if n != float64(int(n)) {
			return 0, false
		}
		return int(n), true
	case int:
		return n, true
	case int64:
		return int(n), true
	case json.Number:
		i, err := n.Int64()
		if err != nil {
			return 0, false
		}
		return int(i), true
	}
	return 0, false
}

// ValidateOverrides validates library scrape_overrides against the setting rules.
func ValidateOverrides(overrides map[string]any) error {
	_, errs := ApplyPatch("zh-Hans", DefaultScrapeSetting(), overrides)
	if len(errs) > 0 {
		return fmt.Errorf("%s", errs[0].Msg)
	}
	return nil
}

// EffectiveValues mirrors ScrapeEffectiveView.
type EffectiveValues struct {
	LanguagePriority    []string `json:"language_priority"`
	CertCountryPriority []string `json:"cert_country_priority"`
	PosterSize          string   `json:"poster_size"`
	BackdropSize        string   `json:"backdrop_size"`
	StillSize           string   `json:"still_size"`
	ProfileSize         string   `json:"profile_size"`
	ImageQuality        string   `json:"image_quality"`
}

var presetSizes = map[string][4]string{
	"original": {"original", "original", "original", "original"},
	"standard": {"w780", "original", "original", "h632"},
	"compact":  {"w500", "w1280", "w300", "w185"},
}

func envOr(key, def string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return def
}

// Effective computes the effective view using TMDB_* environment fallbacks.
func Effective(s ScrapeSetting) EffectiveValues {
	langs := s.LanguagePriority
	if len(langs) == 0 {
		primary := envOr("TMDB_LANGUAGE", "zh-CN")
		if strings.HasPrefix(strings.ToLower(primary), "en") {
			langs = []string{primary}
		} else {
			langs = []string{primary, "en-US"}
		}
	}
	var sizes [4]string
	envSizes := [4]string{
		envOr("TMDB_POSTER_SIZE", "original"), envOr("TMDB_BACKDROP_SIZE", "original"),
		envOr("TMDB_STILL_SIZE", "original"), envOr("TMDB_PROFILE_SIZE", "original"),
	}
	if preset, ok := presetSizes[s.ImageQuality]; ok {
		sizes = preset
	} else {
		pick := func(v, env string) string {
			if v != "" {
				return v
			}
			return env
		}
		sizes = [4]string{pick(s.PosterSize, envSizes[0]), pick(s.BackdropSize, envSizes[1]), pick(s.StillSize, envSizes[2]), pick(s.ProfileSize, envSizes[3])}
	}
	quality := s.ImageQuality
	if quality == "" {
		quality = "custom"
		for name, preset := range presetSizes {
			if sizes == preset {
				quality = name
				break
			}
		}
	}
	return EffectiveValues{
		LanguagePriority: langs, CertCountryPriority: append([]string{}, s.CertCountryPriority...),
		PosterSize: sizes[0], BackdropSize: sizes[1], StillSize: sizes[2], ProfileSize: sizes[3],
		ImageQuality: quality,
	}
}

// EffectiveSizes returns effective (poster, backdrop, still, profile).
func EffectiveSizes(s ScrapeSetting) (string, string, string, string) {
	e := Effective(s)
	return e.PosterSize, e.BackdropSize, e.StillSize, e.ProfileSize
}

// FanartStatus mirrors FanartStatusView.
type FanartStatus struct {
	Configured bool   `json:"configured"`
	KeyInvalid bool   `json:"key_invalid"`
	KeyHint    string `json:"key_hint"`
}

// FanartSetting mirrors FanartSetting.
type FanartSetting struct {
	APIKey     string `json:"api_key"`
	KeyInvalid bool   `json:"key_invalid"`
}

// LoadFanart reads metadata.fanart and decrypts the API key.
func LoadFanart(ctx context.Context, store *settings.Store) (FanartSetting, error) {
	var f FanartSetting
	raw, ok, err := store.GetRaw(ctx, NSFanart)
	if err != nil || !ok {
		return f, err
	}
	if err := json.Unmarshal([]byte(raw), &f); err != nil {
		return FanartSetting{}, nil
	}
	if f.APIKey != "" && store.Box != nil && cryptox.IsEncrypted(f.APIKey) {
		if plain, err := store.Box.Decrypt(f.APIKey); err == nil {
			f.APIKey = plain
		}
	}
	return f, nil
}

// SaveFanart encrypts and persists metadata.fanart.
func SaveFanart(ctx context.Context, store *settings.Store, f FanartSetting) error {
	data := FanartSetting{APIKey: f.APIKey, KeyInvalid: f.KeyInvalid}
	if data.APIKey != "" && store.Box != nil && !cryptox.IsEncrypted(data.APIKey) {
		enc, err := store.Box.Encrypt(data.APIKey)
		if err != nil {
			return err
		}
		data.APIKey = enc
	}
	raw, err := pyjson.Spaced(data)
	if err != nil {
		return err
	}
	return store.SetRaw(ctx, NSFanart, string(raw))
}

// Status computes the public Fanart credential status.
func Status(f FanartSetting) FanartStatus {
	hint := ""
	if len(f.APIKey) >= 8 {
		hint = f.APIKey[len(f.APIKey)-4:]
	}
	return FanartStatus{Configured: f.APIKey != "", KeyInvalid: f.KeyInvalid && f.APIKey != "", KeyHint: hint}
}

// ImagePrefs mirrors the domain image selection preferences.
type ImagePrefs struct {
	PosterMode       string
	PosterLangs      []string
	BackdropLangs    []string
	PosterMinWidth   int
	BackdropMinWidth int
	LogoLangs        []string
	PosterSources    []string
	BackdropSources  []string
	LogoSources      []string
	SeasonSources    []string
}

// Override field groups.
func ItemScopedOverridable() map[string]bool {
	return map[string]bool{
		"language_priority": true, "cert_country_priority": true, "poster_mode": true,
		"poster_language_priority": true, "backdrop_language_priority": true,
		"poster_min_width": true, "backdrop_min_width": true, "poster_size": true,
		"backdrop_size": true, "still_size": true, "profile_size": true,
		"image_quality": true, "logo_language_priority": true, "fanart_enabled": true,
		"poster_source_order": true, "backdrop_source_order": true, "logo_source_order": true,
		"season_poster_source_order": true,
	}
}

func DirScopedOverridable() map[string]bool {
	return map[string]bool{
		"naming_entry_dir": true, "naming_movie_file": true, "naming_season_dir": true,
		"naming_episode_file": true, "mirror_images": true, "mirror_nfo": true,
		"mirror_episode_thumbs": true,
	}
}

func LibraryOverridable() map[string]bool {
	m := ItemScopedOverridable()
	for k := range DirScopedOverridable() {
		m[k] = true
	}
	return m
}

func isEmptyOverride(v any) bool {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x) == ""
	case []any:
		return len(x) == 0
	case []string:
		return len(x) == 0
	}
	return false
}

// SanitizeOverrides keeps only allowed fields with non-empty values.
func SanitizeOverrides(raw map[string]any, fields map[string]bool) map[string]any {
	out := map[string]any{}
	if raw == nil {
		return out
	}
	if fields == nil {
		fields = LibraryOverridable()
	}
	for k, v := range raw {
		if fields[k] && !isEmptyOverride(v) {
			out[k] = v
		}
	}
	return out
}

// MergeForLibrary applies sanitized overrides to global; invalid overrides fall back to global.
func MergeForLibrary(global ScrapeSetting, overrides map[string]any, fields map[string]bool) ScrapeSetting {
	clean := SanitizeOverrides(overrides, fields)
	if len(clean) == 0 {
		return global
	}
	merged, errs := ApplyPatch("zh-Hans", global, clean)
	if len(errs) > 0 {
		return global
	}
	return merged
}

// EffectiveLanguages resolves metadata language fallbacks.
func EffectiveLanguages(s ScrapeSetting) []string {
	if len(s.LanguagePriority) > 0 {
		return append([]string{}, s.LanguagePriority...)
	}
	primary := envOr("TMDB_LANGUAGE", "zh-CN")
	if strings.HasPrefix(strings.ToLower(primary), "en") {
		return []string{primary}
	}
	return []string{primary, "en-US"}
}

func EffectiveLanguage(s ScrapeSetting) string {
	l := EffectiveLanguages(s)
	if len(l) == 0 {
		return "zh-CN"
	}
	return l[0]
}

func EffectiveCertCountries(s ScrapeSetting) []string {
	return append([]string{}, s.CertCountryPriority...)
}

func EffectiveProfileSize(s ScrapeSetting) string {
	_, _, _, p := EffectiveSizes(s)
	return p
}

func EffectiveAssetSizes(s ScrapeSetting) (string, string, string) {
	p, b, st, _ := EffectiveSizes(s)
	return p, b, st
}

func EffectiveImagePrefs(s ScrapeSetting) ImagePrefs {
	return ImagePrefs{
		PosterMode: s.PosterMode, PosterLangs: append([]string{}, s.PosterLanguagePriority...),
		BackdropLangs:  append([]string{}, s.BackdropLanguagePriority...),
		PosterMinWidth: s.PosterMinWidth, BackdropMinWidth: s.BackdropMinWidth,
		LogoLangs:       append([]string{}, s.LogoLanguagePriority...),
		PosterSources:   append([]string{}, s.PosterSourceOrder...),
		BackdropSources: append([]string{}, s.BackdropSourceOrder...),
		LogoSources:     append([]string{}, s.LogoSourceOrder...),
		SeasonSources:   append([]string{}, s.SeasonPosterSourceOrder...),
	}
}

// ResolveImageLanguages maps tokens to TMDB language values ("" = no language/null).
func ResolveImageLanguages(tokens []string, primaryLanguage string, originalLanguage string) []string {
	out := []string{}
	seen := map[string]bool{}
	primary := strings.Split(primaryLanguage, "-")[0]
	for _, tok := range tokens {
		val := ""
		switch tok {
		case "meta":
			val = primary
		case "orig":
			val = strings.TrimSpace(originalLanguage)
			if val == "" {
				continue
			}
		case "null":
			val = ""
		default:
			val = tok
		}
		if !seen[val] {
			seen[val] = true
			out = append(out, val)
		}
	}
	return out
}

// ImageLanguageParam builds include_image_language for detail/image requests.
func ImageLanguageParam(prefs ImagePrefs, primaryLanguage string) string {
	primary := strings.Split(primaryLanguage, "-")[0]
	codes := []string{"null", primary, "en"}
	seen := map[string]bool{}
	for _, c := range codes {
		seen[c] = true
	}
	for _, group := range [][]string{prefs.PosterLangs, prefs.BackdropLangs, prefs.LogoLangs} {
		for _, tok := range group {
			if tok != "meta" && tok != "orig" && tok != "null" && !seen[tok] {
				seen[tok] = true
				codes = append(codes, tok)
			}
		}
	}
	return strings.Join(codes, ",")
}

// EffectiveMirrorFlags returns (images, nfo, episode_thumbs).
func EffectiveMirrorFlags(libWriteAssets *bool, overrides map[string]any) (bool, bool, bool) {
	if libWriteAssets != nil && !*libWriteAssets {
		return false, false, false
	}
	s := MergeForLibrary(DefaultScrapeSetting(), overrides, DirScopedOverridable())
	return s.MirrorImages, s.MirrorNFO, s.MirrorEpisodeThumbs
}

// ProfileFetchSettings bundles profile fetch preferences.
type ProfileFetchSettings struct {
	Languages     []string
	ImagePrefs    ImagePrefs
	CertCountries []string
	FanartEnabled bool
}

func ProfileFetchSettingsFor(s ScrapeSetting) ProfileFetchSettings {
	return ProfileFetchSettings{
		Languages: EffectiveLanguages(s), ImagePrefs: EffectiveImagePrefs(s),
		CertCountries: EffectiveCertCountries(s), FanartEnabled: s.FanartEnabled,
	}
}
