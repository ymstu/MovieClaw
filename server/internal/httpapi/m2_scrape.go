package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
)

type languageOption struct {
	Code        string `json:"code"`
	Name        string `json:"name"`
	EnglishName string `json:"english_name"`
}

type countryOption struct {
	Code string `json:"code"`
	Name string `json:"name"`
}

var builtinLanguages = []languageOption{
	{"zh", "中文", "Chinese"}, {"en", "English", "English"}, {"ja", "日本語", "Japanese"},
	{"ko", "한국어", "Korean"}, {"fr", "Français", "French"}, {"de", "Deutsch", "German"},
	{"es", "Español", "Spanish"}, {"it", "Italiano", "Italian"}, {"ru", "Pусский", "Russian"},
	{"pt", "Português", "Portuguese"}, {"th", "ภาษาไทย", "Thai"}, {"hi", "हिन्दी", "Hindi"},
}

var builtinCountries = []countryOption{
	{"CN", "中国"}, {"US", "美国"}, {"JP", "日本"}, {"KR", "韩国"}, {"GB", "英国"},
	{"FR", "法国"}, {"DE", "德国"}, {"ES", "西班牙"}, {"HK", "香港"}, {"TW", "台湾"}, {"IN", "印度"},
}

func (a *App) registerScrapeRoutes(r chi.Router) {
	r.Get("/api/v1/scrape/config", a.handleScrapeConfigGet)
	r.Put("/api/v1/scrape/config", a.handleScrapeConfigSet)
	r.Get("/api/v1/scrape/fanart", a.handleFanartGet)
	r.Put("/api/v1/scrape/fanart", a.handleFanartSet)
	r.Get("/api/v1/scrape/language-options", a.handleLanguageOptions)
	r.Get("/api/v1/scrape/country-options", a.handleCountryOptions)
	r.Get("/api/v1/scrape/storage-estimate", a.handleStorageEstimate)
}

func (a *App) scrapeConfigView(ctx context.Context) (map[string]any, error) {
	setting, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err != nil {
		return nil, err
	}
	return map[string]any{"setting": setting, "effective": scrapeconf.Effective(setting)}, nil
}

func (a *App) handleScrapeConfigGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	view, err := a.scrapeConfigView(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, view, "success")
}

func (a *App) handleScrapeConfigSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	current, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	merged, errs := scrapeconf.ApplyPatch(locale, current, obj)
	if len(errs) > 0 {
		details := make([]map[string]any, 0, len(errs))
		for _, fe := range errs {
			details = append(details, detail("value_error", []string{"body", fe.Field}, fe.Msg, fe.Input))
		}
		validationError(w, r, locale, details)
		return
	}
	if err := scrapeconf.SaveScrape(ctx, a.Store, merged); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"setting": merged, "effective": scrapeconf.Effective(merged)}, "success")
}

func (a *App) handleFanartGet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	f, err := scrapeconf.LoadFanart(ctx, a.Store)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, scrapeconf.Status(f), "success")
}

func fanartBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("FANART_API_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://webservice.fanart.tv/v3"
}

func (a *App) handleFanartSet(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	rawKey, present := obj["api_key"]
	if !present {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"body", "api_key"}, "Field required", nil)})
		return
	}
	key, ok := rawKey.(string)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("string_type", []string{"body", "api_key"}, "Input should be a valid string", rawKey)})
		return
	}
	n := len([]rune(key))
	if n < 1 {
		validationError(w, r, locale, []map[string]any{detail("string_too_short", []string{"body", "api_key"}, "String should have at least 1 character", key)})
		return
	}
	if n > 200 {
		validationError(w, r, locale, []map[string]any{detail("string_too_long", []string{"body", "api_key"}, "String should have at most 200 characters", key)})
		return
	}
	key = strings.TrimSpace(key)
	client := a.egressHTTPClient(ctx, "fanart", 10*time.Second, true, nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fanartBaseURL()+"/movies/550", nil)
	if err == nil {
		req.Header.Set("api-key", key)
		req.Header.Set("Accept", "application/json")
	}
	if err != nil {
		writeAppError(w, r, locale, plainBadRequest(err.Error()))
		return
	}
	resp, err := client.Do(req)
	if err != nil {
		writeAppError(w, r, locale, &apperr.Error{
			Status: 502, Code: "UPSTREAM_UNREACHABLE", Message: "无法连通 Fanart.tv（webservice.fanart.tv）。请检查网络或代理设置后重试",
			Details: []map[string]any{{"service": "fanart", "hint": i18n.T(locale, "errors.upstream.fanartHint", nil)}},
		})
		return
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		writeAppError(w, r, locale, apperr.BadRequest("errors.scrape.fanartKeyInvalid", nil))
		return
	}
	if resp.StatusCode >= 400 {
		writeAppError(w, r, locale, plainBadRequest(fmt.Sprintf("Fanart.tv 服务返回异常状态码 %d，请稍后重试", resp.StatusCode)))
		return
	}
	if err := scrapeconf.SaveFanart(ctx, a.Store, scrapeconf.FanartSetting{APIKey: key, KeyInvalid: false}); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	f, err := scrapeconf.LoadFanart(ctx, a.Store)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, scrapeconf.Status(f), i18n.T(locale, "settings.scrape.fanartSaved", nil))
}

func tmdbAPIBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("TMDB_API_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://api.themoviedb.org/3"
}

func tmdbGET(ctx context.Context, path string, params map[string]string) ([]map[string]any, error) {
	key := strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
	if key == "" {
		return nil, fmt.Errorf("tmdb key not configured")
	}
	q := url.Values{}
	for k, v := range params {
		q.Set(k, v)
	}
	useBearer := strings.HasPrefix(key, "eyJ")
	if !useBearer {
		q.Set("api_key", key)
	}
	u := tmdbAPIBaseURL() + "/" + strings.TrimLeft(path, "/")
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	if useBearer {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("tmdb status %d", resp.StatusCode)
	}
	var raw []map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&raw); err != nil {
		return nil, err
	}
	return raw, nil
}

func (a *App) handleLanguageOptions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	a.scrapeMu.Lock()
	cached := a.langCache
	a.scrapeMu.Unlock()
	if cached == nil {
		raw, err := tmdbGET(ctx, "configuration/languages", nil)
		if err != nil {
			writeOK(w, builtinLanguages, "success")
			return
		}
		options := make([]languageOption, 0, len(raw))
		for _, entry := range raw {
			code, _ := entry["iso_639_1"].(string)
			if code == "" {
				continue
			}
			name, _ := entry["name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				en, _ := entry["english_name"].(string)
				name = strings.TrimSpace(en)
			}
			if name == "" {
				name = code
			}
			en, _ := entry["english_name"].(string)
			options = append(options, languageOption{Code: code, Name: name, EnglishName: strings.TrimSpace(en)})
		}
		sort.Slice(options, func(i, j int) bool { return options[i].Code < options[j].Code })
		cached = options
		a.scrapeMu.Lock()
		a.langCache = cached
		a.scrapeMu.Unlock()
	}
	_ = locale
	writeOK(w, cached, "success")
}

func countryNameForLocale(locale, code, zhName string) string {
	if locale == "zh-Hans" || locale == "" {
		return zhName
	}
	for _, c := range countryOrder {
		if c.Code == code {
			return i18n.T(locale, "media.regions."+c.Key, nil)
		}
	}
	return code
}

func localizeCountries(locale string, options []countryOption) []countryOption {
	out := make([]countryOption, len(options))
	for i, o := range options {
		out[i] = countryOption{Code: o.Code, Name: countryNameForLocale(locale, o.Code, o.Name)}
	}
	return out
}

func (a *App) handleCountryOptions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	a.scrapeMu.Lock()
	cached := a.countryCache
	a.scrapeMu.Unlock()
	if cached == nil {
		raw, err := tmdbGET(ctx, "configuration/countries", map[string]string{"language": "zh-CN"})
		if err != nil {
			writeOK(w, localizeCountries(locale, builtinCountries), "success")
			return
		}
		options := make([]countryOption, 0, len(raw))
		for _, entry := range raw {
			code, _ := entry["iso_3166_1"].(string)
			if code == "" {
				continue
			}
			name, _ := entry["native_name"].(string)
			name = strings.TrimSpace(name)
			if name == "" {
				en, _ := entry["english_name"].(string)
				name = strings.TrimSpace(en)
			}
			if name == "" {
				name = code
			}
			options = append(options, countryOption{Code: code, Name: name})
		}
		sort.Slice(options, func(i, j int) bool { return options[i].Code < options[j].Code })
		cached = options
		a.scrapeMu.Lock()
		a.countryCache = cached
		a.scrapeMu.Unlock()
	}
	writeOK(w, localizeCountries(locale, cached), "success")
}

type imageStorageCounts struct {
	Posters   int `json:"posters"`
	Backdrops int `json:"backdrops"`
	Logos     int `json:"logos"`
	Stills    int `json:"stills"`
	People    int `json:"people"`
}

var imageAverageBytes = map[string]map[string]int{
	"poster":   {"w92": 6 * 1024, "w154": 12 * 1024, "w185": 18 * 1024, "w342": 60 * 1024, "w500": 148 * 1024, "w780": 306 * 1024, "original": 759 * 1024},
	"backdrop": {"w300": 25 * 1024, "w780": 120 * 1024, "w1280": 288 * 1024, "original": 1265 * 1024},
	"still":    {"w92": 3 * 1024, "w185": 7 * 1024, "w300": 11 * 1024, "original": 188 * 1024},
	"profile":  {"w45": 2 * 1024, "w185": 11 * 1024, "h632": 46 * 1024, "original": 273 * 1024},
}

const logoAverageBytes = 50 * 1024

func estimateImageBytes(c imageStorageCounts, sizes [4]string) int64 {
	avg := func(kind, size string) int64 {
		table := imageAverageBytes[kind]
		if v, ok := table[size]; ok {
			return int64(v)
		}
		return int64(table["original"])
	}
	return int64(c.Posters)*avg("poster", sizes[0]) +
		int64(c.Backdrops)*avg("backdrop", sizes[1]) +
		int64(c.Stills)*avg("still", sizes[2]) +
		int64(c.People)*avg("profile", sizes[3]) +
		int64(c.Logos)*logoAverageBytes
}

func (a *App) countImages(ctx context.Context) (imageStorageCounts, error) {
	var c imageStorageCounts
	scalar := func(q string, args ...any) (int, error) {
		var n int
		err := a.DB.SQL.QueryRowContext(ctx, q, args...).Scan(&n)
		return n, err
	}
	itemPosters, err := scalar(`SELECT COUNT(*) FROM media_item WHERE source='tmdb' AND poster_path IS NOT NULL`)
	if err != nil {
		return c, err
	}
	seasonPosters, err := scalar(`SELECT COUNT(*) FROM media_season s JOIN media_item i ON i.id = s.media_item_id WHERE i.source='tmdb' AND s.poster_path IS NOT NULL`)
	if err != nil {
		return c, err
	}
	backdrops, err := scalar(`SELECT COUNT(*) FROM media_item WHERE source='tmdb' AND backdrop_path IS NOT NULL`)
	if err != nil {
		return c, err
	}
	logos, err := scalar(`SELECT COUNT(*) FROM media_item WHERE source='tmdb' AND logo_path IS NOT NULL AND logo_path != ''`)
	if err != nil {
		return c, err
	}
	stills, err := scalar(`SELECT COUNT(*) FROM media_episode e WHERE e.still_path IS NOT NULL AND e.media_item_id IN (SELECT media_item_id FROM library_file WHERE media_item_id IS NOT NULL)`)
	if err != nil {
		return c, err
	}
	paths := map[string]bool{}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT "cast" FROM media_metadata WHERE "cast" IS NOT NULL`)
	if err != nil {
		return c, err
	}
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			continue
		}
		var cast []map[string]any
		if json.Unmarshal([]byte(raw), &cast) != nil {
			continue
		}
		for _, actor := range cast {
			if p, ok := actor["profile_path"].(string); ok && p != "" {
				paths[p] = true
			}
		}
	}
	_ = rows.Close()
	prows, err := a.DB.SQL.QueryContext(ctx, `SELECT p.profile_path FROM person p JOIN media_item_person mip ON mip.person_id = p.id WHERE p.profile_path IS NOT NULL`)
	if err != nil {
		return c, err
	}
	for prows.Next() {
		var p string
		if err := prows.Scan(&p); err == nil && p != "" {
			paths[p] = true
		}
	}
	_ = prows.Close()
	c = imageStorageCounts{Posters: itemPosters + seasonPosters, Backdrops: backdrops, Logos: logos, Stills: stills, People: len(paths)}
	return c, nil
}

func (a *App) handleStorageEstimate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	counts, err := a.countImages(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	setting, err := scrapeconf.LoadScrape(ctx, a.Store)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	eff := scrapeconf.Effective(setting)
	presets := map[string]int64{
		"original": estimateImageBytes(counts, [4]string{"original", "original", "original", "original"}),
		"standard": estimateImageBytes(counts, [4]string{"w780", "original", "original", "h632"}),
		"compact":  estimateImageBytes(counts, [4]string{"w500", "w1280", "w300", "w185"}),
	}
	currentBytes := estimateImageBytes(counts, [4]string{eff.PosterSize, eff.BackdropSize, eff.StillSize, eff.ProfileSize})
	writeOK(w, map[string]any{
		"counts": counts, "presets": presets,
		"current_quality": eff.ImageQuality, "current_bytes": currentBytes,
	}, "success")
}

var _ = strconv.Itoa
