package httpapi

import (
	"database/sql"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

const maxShowcaseIDs = 60

type showcaseView struct {
	MediaItemID    int64    `json:"media_item_id"`
	BackdropURL    *string  `json:"backdrop_url"`
	LogoURL        *string  `json:"logo_url"`
	Overview       *string  `json:"overview"`
	Genres         []string `json:"genres"`
	RuntimeMinutes *int     `json:"runtime_minutes"`
	ContentRating  *string  `json:"content_rating"`
}

func (a *App) registerShowcaseRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/showcase", a.handleLibraryShowcase)
}

func (a *App) handleLibraryShowcase(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	rawIDs, present := r.URL.Query()["ids"]
	if !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"query", "ids"}, "Field required", nil),
		})
		return
	}
	wanted := make([]int64, 0, len(rawIDs))
	seen := map[int64]bool{}
	var details []map[string]any
	for i, raw := range rawIDs {
		id, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			details = append(details, detail("int_parsing", []string{"query", "ids", strconv.Itoa(i)}, "Input should be a valid integer, unable to parse string as an integer", raw))
			continue
		}
		if id > 0 && !seen[id] {
			seen[id] = true
			wanted = append(wanted, id)
		}
	}
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if len(wanted) > maxShowcaseIDs {
		wanted = wanted[:maxShowcaseIDs]
	}
	if len(wanted) == 0 {
		writeOK(w, []showcaseView{}, "success")
		return
	}

	placeholders := strings.TrimRight(strings.Repeat("?,", len(wanted)), ",")
	args := make([]any, len(wanted))
	for i, id := range wanted {
		args[i] = id
	}

	owners := map[int64]map[int64]bool{}
	ownerRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT media_item_id, library_id FROM library_file
WHERE media_item_id IN (`+placeholders+`) AND library_id IS NOT NULL`, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for ownerRows.Next() {
		var itemID, libraryID int64
		if err := ownerRows.Scan(&itemID, &libraryID); err != nil {
			_ = ownerRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		if owners[itemID] == nil {
			owners[itemID] = map[int64]bool{}
		}
		owners[itemID][libraryID] = true
	}
	if err := ownerRows.Err(); err != nil {
		_ = ownerRows.Close()
		writeAppError(w, r, locale, err)
		return
	}
	_ = ownerRows.Close()

	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT mi.id, mi.kind, mi.backdrop_path, mi.logo_path, mi.title_translations, mi.scrape_library_id,
       mm.backdrop_file, mm.logo_file, mm.overview, mm.genres, mm.runtime_minutes,
       mm.content_rating, mm.overview_translations, mm.genre_ids, mm.scrape_language
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id IN (`+placeholders+`)`, args...)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	defer func() { _ = rows.Close() }()

	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	limit := library.ContentLimitForPrincipal(p)
	readerLang := showcaseReaderLanguage(locale)
	byID := map[int64]showcaseView{}
	for rows.Next() {
		var id int64
		var kind string
		var backdropPath, logoPath, titleTranslations sql.NullString
		var scrapeLibraryID, runtime sql.NullInt64
		var backdropFile, logoFile, overview, genres, contentRating, overviewTranslations, genreIDs, scrapeLanguage sql.NullString
		if err := rows.Scan(&id, &kind, &backdropPath, &logoPath, &titleTranslations, &scrapeLibraryID,
			&backdropFile, &logoFile, &overview, &genres, &runtime,
			&contentRating, &overviewTranslations, &genreIDs, &scrapeLanguage); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		libraries := owners[id]
		if len(libraries) == 0 && scrapeLibraryID.Valid {
			libraries = map[int64]bool{scrapeLibraryID.Int64: true}
		}
		if len(libraries) > 0 {
			visibleAny := false
			for libraryID := range libraries {
				if visible[libraryID] {
					visibleAny = true
					break
				}
			}
			if !visibleAny {
				continue
			}
		}
		var rating *string
		if contentRating.Valid && contentRating.String != "" {
			v := contentRating.String
			rating = &v
		}
		if !limit.Allows(rating) {
			continue
		}
		var logoURL *string
		if !showcaseInReaderLanguage(titleTranslations, readerLang) {
			logoURL = a.showcaseAssetOrTMDB(logoFile, nullStr(logoPath), "w500")
		}
		byID[id] = showcaseView{
			MediaItemID:    id,
			BackdropURL:    a.showcaseAssetOrTMDB(backdropFile, nullStr(backdropPath), "w1280"),
			LogoURL:        logoURL,
			Overview:       showcaseOverview(overview, overviewTranslations, readerLang),
			Genres:         showcaseDisplayGenres(kind, genres, genreIDs, scrapeLanguage, locale, readerLang),
			RuntimeMinutes: nullInt(runtime),
			ContentRating:  rating,
		}
	}
	if err := rows.Err(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	views := make([]showcaseView, 0, len(wanted))
	for _, id := range wanted {
		if view, ok := byID[id]; ok {
			views = append(views, view)
		}
	}
	writeOK(w, views, "success")
}

func (a *App) showcaseAssetOrTMDB(assetFile sql.NullString, tmdbPath *string, size string) *string {
	if assetFile.Valid && assetFile.String != "" {
		if u := a.assetURL(assetFile); u != nil {
			return u
		}
	}
	if tmdbPath == nil || *tmdbPath == "" {
		return nil
	}
	path := *tmdbPath
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return &path
	}
	base := strings.TrimRight(tmdb.NormalizeBaseURL(a.Cfg.TMDBImageBaseURL, "/t/p"), "/")
	u := base + "/" + size + path
	return &u
}

func showcaseReaderLanguage(locale string) string {
	switch locale {
	case "en":
		return "en-US"
	case "de":
		return "de-DE"
	case "es":
		return "es-ES"
	default:
		return "zh-CN"
	}
}

func showcaseSameFamily(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return strings.SplitN(a, "-", 2)[0] == strings.SplitN(b, "-", 2)[0]
}

func showcaseJSONObject(raw sql.NullString) map[string]any {
	if !raw.Valid {
		return nil
	}
	text := strings.TrimSpace(raw.String)
	if text == "" || text == "null" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(text), &obj); err != nil {
		return nil
	}
	return obj
}

func showcaseInReaderLanguage(raw sql.NullString, lang string) bool {
	obj := showcaseJSONObject(raw)
	if obj == nil {
		return false
	}
	value, ok := obj[lang]
	if !ok || value == nil {
		return false
	}
	switch v := value.(type) {
	case string:
		return v != ""
	case bool:
		return v
	case float64:
		return v != 0
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

func showcaseOverview(overview, translations sql.NullString, lang string) *string {
	text := ""
	if obj := showcaseJSONObject(translations); obj != nil {
		if v, ok := obj[lang].(string); ok {
			text = v
		}
	}
	if text == "" && overview.Valid {
		text = overview.String
	}
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	return &text
}

func showcaseParseGenreIDs(raw sql.NullString) []int64 {
	if !raw.Valid {
		return nil
	}
	text := strings.TrimSpace(raw.String)
	if text == "" || text == "null" {
		return nil
	}
	var arr []any
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil {
		return nil
	}
	out := make([]int64, 0, len(arr))
	for _, value := range arr {
		switch v := value.(type) {
		case json.Number:
			if n, err := v.Int64(); err == nil {
				out = append(out, n)
			}
		case float64:
			out = append(out, int64(v))
		case string:
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func showcaseDisplayGenres(kind string, genres, genreIDs, scrapeLanguage sql.NullString, locale, readerLang string) []string {
	ids := showcaseParseGenreIDs(genreIDs)
	scrape := ""
	if scrapeLanguage.Valid {
		scrape = scrapeLanguage.String
	}
	if len(ids) > 0 && scrape != "" && !showcaseSameFamily(scrape, readerLang) {
		out := make([]string, 0, len(ids))
		for _, id := range ids {
			out = append(out, showcaseGenreLabel(kind, id, locale))
		}
		return out
	}
	return pythonGenres(genres.String)
}

var showcaseMovieGenres = map[int64]bool{
	28: true, 12: true, 16: true, 35: true, 80: true, 99: true, 18: true,
	10751: true, 14: true, 36: true, 27: true, 10402: true, 9648: true,
	10749: true, 878: true, 10770: true, 53: true, 10752: true, 37: true,
}

var showcaseTVGenres = map[int64]bool{
	10759: true, 16: true, 35: true, 80: true, 99: true, 18: true,
	10751: true, 10762: true, 9648: true, 10763: true, 10764: true,
	10765: true, 10766: true, 10767: true, 10768: true, 37: true,
}

var showcaseGenreKeys = map[int64]string{
	28: "action", 12: "adventure", 16: "animation", 35: "comedy", 80: "crime",
	99: "documentary", 18: "drama", 10751: "family", 14: "fantasy", 36: "history",
	27: "horror", 10402: "music", 9648: "mystery", 10749: "romance",
	878: "scienceFiction", 10770: "tvMovie", 53: "thriller", 10752: "war",
	37: "western", 10759: "actionAdventure", 10762: "kids", 10763: "news",
	10764: "reality", 10765: "scienceFictionFantasy", 10766: "soap",
	10767: "talk", 10768: "warPolitics",
}

func showcaseGenreLabel(kind string, id int64, locale string) string {
	valid := showcaseMovieGenres
	if kind != "movie" {
		valid = showcaseTVGenres
	}
	if !valid[id] {
		return strconv.FormatInt(id, 10)
	}
	key, ok := showcaseGenreKeys[id]
	if !ok {
		return strconv.FormatInt(id, 10)
	}
	return i18n.T(locale, "media.genres."+key, nil)
}
