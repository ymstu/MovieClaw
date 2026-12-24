package httpapi

import (
	"net/http"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

type discoveryRowSpec struct {
	ID       string
	TitleKey string
	Ranked   bool
}

type discoverySectionView struct {
	CollectionRef       string `json:"collection_ref"`
	Title               string `json:"title"`
	Presentation        string `json:"presentation"`
	PreviewLimit        int    `json:"preview_limit"`
	SupportsFullListing bool   `json:"supports_full_listing"`
}

type discoveryPageView struct {
	Provider  string                 `json:"provider"`
	MediaType string                 `json:"media_type"`
	Sections  []discoverySectionView `json:"sections"`
}

var tmdbMovieRows = []discoveryRowSpec{
	{"trending-day", "media.collections.tmdbMovieTrendingDay", true},
	{"now-playing", "media.collections.tmdbMovieNowPlaying", false},
	{"upcoming", "media.collections.tmdbMovieUpcoming", false},
	{"popular", "media.collections.tmdbMoviePopular", false},
	{"recent-acclaimed", "media.collections.tmdbMovieRecentAcclaimed", false},
	{"this-year", "media.collections.tmdbMovieThisYear", false},
	{"short-runtime", "media.collections.tmdbMovieShortRuntime", false},
	{"top-rated", "media.collections.tmdbMovieTopRated", false},
	{"chinese", "media.collections.tmdbMovieChinese", false},
	{"japanese", "media.collections.tmdbMovieJapanese", false},
	{"korean", "media.collections.tmdbMovieKorean", false},
	{"scifi", "media.collections.tmdbMovieScifi", false},
	{"action", "media.collections.tmdbMovieAction", false},
	{"thriller", "media.collections.tmdbMovieThriller", false},
	{"comedy", "media.collections.tmdbMovieComedy", false},
	{"romance", "media.collections.tmdbMovieRomance", false},
	{"horror", "media.collections.tmdbMovieHorror", false},
	{"animation", "media.collections.tmdbMovieAnimation", false},
	{"documentary", "media.collections.tmdbMovieDocumentary", false},
}

var tmdbTVRows = []discoveryRowSpec{
	{"trending-day", "media.collections.tmdbTvTrendingDay", true},
	{"airing-today", "media.collections.tmdbTvAiringToday", false},
	{"on-the-air", "media.collections.tmdbTvOnTheAir", false},
	{"popular", "media.collections.tmdbTvPopular", false},
	{"recent-acclaimed", "media.collections.tmdbTvRecentAcclaimed", false},
	{"completed-miniseries", "media.collections.tmdbTvCompletedMiniseries", false},
	{"top-rated", "media.collections.tmdbTvTopRated", false},
	{"chinese", "media.collections.tmdbTvChinese", false},
	{"us", "media.collections.tmdbTvUs", false},
	{"japanese", "media.collections.tmdbTvJapanese", false},
	{"korean", "media.collections.tmdbTvKorean", false},
	{"netflix", "media.collections.tmdbTvNetflix", false},
	{"hbo", "media.collections.tmdbTvHbo", false},
	{"scifi-fantasy", "media.collections.tmdbTvScifiFantasy", false},
	{"crime-mystery", "media.collections.tmdbTvCrimeMystery", false},
	{"comedy", "media.collections.tmdbTvComedy", false},
	{"animation", "media.collections.tmdbTvAnimation", false},
	{"reality", "media.collections.tmdbTvReality", false},
	{"documentary", "media.collections.tmdbTvDocumentary", false},
}

var doubanMovieRows = []discoveryRowSpec{
	{"movie_real_time_hotest", "media.collections.doubanMovieMovieRealTimeHotest", true},
	{"movie_showing", "media.collections.doubanMovieMovieShowing", false},
	{"movie_soon", "media.collections.doubanMovieMovieSoon", false},
	{"movie_hot_gaia", "media.collections.doubanMovieMovieHotGaia", false},
	{"movie_weekly_best", "media.collections.doubanMovieMovieWeeklyBest", true},
	{"movie_high_score", "media.collections.doubanMovieMovieHighScore", false},
	{"movie_top250", "media.collections.doubanMovieMovieTop250", true},
	{"movie_classic", "media.collections.doubanMovieMovieClassic", false},
	{"movie_scifi", "media.collections.doubanMovieMovieScifi", false},
	{"movie_comedy", "media.collections.doubanMovieMovieComedy", false},
	{"movie_action", "media.collections.doubanMovieMovieAction", false},
	{"movie_love", "media.collections.doubanMovieMovieLove", false},
}

var doubanTVRows = []discoveryRowSpec{
	{"tv_real_time_hotest", "media.collections.doubanTvTvRealTimeHotest", true},
	{"tv_hot", "media.collections.doubanTvTvHot", false},
	{"tv_chinese_best_weekly", "media.collections.doubanTvTvChineseBestWeekly", true},
	{"tv_global_best_weekly", "media.collections.doubanTvTvGlobalBestWeekly", true},
	{"tv_domestic", "media.collections.doubanTvTvDomestic", false},
	{"tv_american", "media.collections.doubanTvTvAmerican", false},
	{"tv_japanese", "media.collections.doubanTvTvJapanese", false},
	{"tv_korean", "media.collections.doubanTvTvKorean", false},
	{"tv_animation", "media.collections.doubanTvTvAnimation", false},
	{"show_domestic", "media.collections.doubanTvShowDomestic", false},
	{"show_foreign", "media.collections.doubanTvShowForeign", false},
}

var doubanFullListingIDs = map[string]bool{
	"movie_top250":     true,
	"movie_high_score": true,
}

func (a *App) registerUIDiscoveryRoutes(r chi.Router) {
	r.Get("/api/v1/ui/discovery/{media_type}", a.handleUIDiscovery)
}

func (a *App) handleUIDiscovery(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	mediaType := chi.URLParam(r, "media_type")
	if mediaType != "movie" && mediaType != "tv" {
		validationError(w, r, locale, []map[string]any{
			detail("enum", []string{"path", "media_type"}, "Input should be 'movie' or 'tv'", mediaType),
		})
		return
	}
	provider := "tmdb"
	if values, present := r.URL.Query()["provider"]; present {
		if len(values) == 0 {
			provider = ""
		} else {
			provider = values[0]
		}
	}
	if provider != "tmdb" && provider != "douban" {
		validationError(w, r, locale, []map[string]any{
			detail("enum", []string{"query", "provider"}, "Input should be 'tmdb' or 'douban'", provider),
		})
		return
	}

	sections := make([]discoverySectionView, 0, 32)
	if provider == "tmdb" {
		sections = append(sections, discoverySectionView{
			CollectionRef:       "tmdb:" + mediaType + ":featured-weekly",
			Title:               i18n.T(locale, "media.collections.featured", nil),
			Presentation:        "hero",
			PreviewLimit:        6,
			SupportsFullListing: false,
		})
	}
	var rows []discoveryRowSpec
	switch provider {
	case "tmdb":
		if mediaType == "movie" {
			rows = tmdbMovieRows
		} else {
			rows = tmdbTVRows
		}
	case "douban":
		if mediaType == "movie" {
			rows = doubanMovieRows
		} else {
			rows = doubanTVRows
		}
	}
	for _, row := range rows {
		presentation := "poster-row"
		if row.Ranked {
			presentation = "ranked-row"
		}
		previewLimit := 20
		supportsFull := true
		if provider == "douban" {
			previewLimit = 30
			supportsFull = doubanFullListingIDs[row.ID]
		}
		sections = append(sections, discoverySectionView{
			CollectionRef:       provider + ":" + mediaType + ":" + row.ID,
			Title:               i18n.T(locale, row.TitleKey, nil),
			Presentation:        presentation,
			PreviewLimit:        previewLimit,
			SupportsFullListing: supportsFull,
		})
	}
	writeOK(w, discoveryPageView{Provider: provider, MediaType: mediaType, Sections: sections}, "success")
}
