package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

type discoverGenreView struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type discoverTMDBClient struct {
	baseURL   string
	imageBase string
	language  string
	region    string
	timezone  string
	apiKey    string
	useBearer bool
	http      *http.Client
}

func (a *App) newDiscoverTMDBClient(ctx context.Context, locale string) (*discoverTMDBClient, *discoverErr) {
	key := strings.TrimSpace(os.Getenv("TMDB_API_KEY"))
	if key == "" {
		return nil, newDiscoverErr("tmdb_not_configured", i18n.T(locale, "errors.tmdb.notConfiguredDiscover", nil))
	}
	region, err := a.effectiveDiscoverRegion(ctx)
	if err != nil || region == "" {
		region = "CN"
	}
	return &discoverTMDBClient{
		baseURL:   a.discoverEffectiveTMDBAPIBaseURL(ctx),
		imageBase: a.discoverEffectiveTMDBImageBaseURL(ctx),
		language:  localeToTMDB(locale),
		region:    region,
		timezone:  discoverTimezone(),
		apiKey:    key,
		useBearer: strings.HasPrefix(key, "eyJ"),
		http:      a.egressHTTPClient(ctx, "tmdb", 15*time.Second, true, nil),
	}, nil
}

func (c *discoverTMDBClient) getJSON(ctx context.Context, path string, params map[string]string) (map[string]any, *discoverErr) {
	q := url.Values{}
	for k, v := range params {
		if v == "" {
			continue
		}
		q.Set(k, v)
	}
	if !c.useBearer {
		q.Set("api_key", c.apiKey)
	}
	rawURL := strings.TrimRight(c.baseURL, "/") + "/" + strings.TrimLeft(path, "/")
	if enc := q.Encode(); enc != "" {
		rawURL += "?" + enc
	}
	var lastErr error
	for attempt := 0; attempt < 3; attempt++ {
		if attempt > 0 {
			delay := time.Duration(100<<uint(attempt-1)) * time.Millisecond
			select {
			case <-ctx.Done():
				return nil, newDiscoverErr("tmdb_network", "无法连通 TMDB（api.themoviedb.org）。所在网络可能无法直连，请到「设置 → 网络」配置代理或镜像地址，并用连通性测试验证")
			case <-time.After(delay):
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, newDiscoverErr("tmdb_generic", "TMDB 请求地址无效")
		}
		req.Header.Set("Accept", "application/json")
		if c.useBearer {
			req.Header.Set("Authorization", "Bearer "+c.apiKey)
		}
		resp, err := c.http.Do(req)
		if err != nil {
			lastErr = err
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			lastErr = readErr
			continue
		}
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, newDiscoverErr("tmdb_auth", "TMDB API Key 无效或已被禁用，请检查 TMDB_API_KEY 配置")
		}
		if resp.StatusCode == http.StatusNotFound {
			return nil, newDiscoverErr("tmdb_not_found", "TMDB 中不存在该条目")
		}
		if resp.StatusCode >= 400 {
			return nil, newDiscoverErr("tmdb_generic", fmt.Sprintf("TMDB 服务返回异常状态码 %d，请稍后重试", resp.StatusCode))
		}
		var out map[string]any
		dec := json.NewDecoder(strings.NewReader(string(body)))
		dec.UseNumber()
		if err := dec.Decode(&out); err != nil {
			return nil, newDiscoverErr("tmdb_generic", "TMDB 响应解析失败")
		}
		return out, nil
	}
	_ = lastErr
	return nil, newDiscoverErr("tmdb_network", "无法连通 TMDB（api.themoviedb.org）。所在网络可能无法直连，请到「设置 → 网络」配置代理或镜像地址，并用连通性测试验证")
}

func (c *discoverTMDBClient) genreList(ctx context.Context, kind string) ([]discoverGenreView, *discoverErr) {
	data, err := c.getJSON(ctx, "genre/"+kind+"/list", map[string]string{"language": c.language})
	if err != nil {
		return nil, err
	}
	genres := make([]discoverGenreView, 0)
	for _, g := range discoverArrayOfMaps(data["genres"]) {
		id, ok := discoverIntValue(g["id"])
		if !ok {
			continue
		}
		genres = append(genres, discoverGenreView{ID: id, Name: discoverStringOf(g["name"])})
	}
	return genres, nil
}

func (c *discoverTMDBClient) genreMap(ctx context.Context, kind string) (map[int64]string, *discoverErr) {
	list, err := c.genreList(ctx, kind)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]string, len(list))
	for _, g := range list {
		out[g.ID] = g.Name
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Row specs
// ---------------------------------------------------------------------------

type discoverRowSpec struct {
	ID        string
	TitleKey  string
	Path      string
	Params    map[string]string
	Ranked    bool
	Limit     int
	Paginated bool
}

func tmdbDiscoverRowSpecs(kind, region, timezone string) []discoverRowSpec {
	today := discoverTodayIn(timezone)
	date := today.Format("2006-01-02")
	year := strconv.Itoa(today.Year())
	twoYearsAgo := today.AddDate(0, 0, -730).Format("2006-01-02")
	if kind == "movie" {
		return []discoverRowSpec{
			{ID: "trending-day", TitleKey: "media.collections.tmdbMovieTrendingDay", Path: "trending/movie/day", Ranked: true, Limit: 10, Paginated: true},
			{ID: "now-playing", TitleKey: "media.collections.tmdbMovieNowPlaying", Path: "movie/now_playing", Params: map[string]string{"region": region}, Limit: 20, Paginated: true},
			{ID: "upcoming", TitleKey: "media.collections.tmdbMovieUpcoming", Path: "movie/upcoming", Params: map[string]string{"region": region}, Limit: 20, Paginated: true},
			{ID: "popular", TitleKey: "media.collections.tmdbMoviePopular", Path: "movie/popular", Limit: 20, Paginated: true},
			{ID: "recent-acclaimed", TitleKey: "media.collections.tmdbMovieRecentAcclaimed", Path: "discover/movie", Params: map[string]string{
				"primary_release_date.gte": twoYearsAgo,
				"primary_release_date.lte": date,
				"sort_by":                  "vote_average.desc",
				"vote_count.gte":           "300",
			}, Limit: 20, Paginated: true},
			{ID: "this-year", TitleKey: "media.collections.tmdbMovieThisYear", Path: "discover/movie", Params: map[string]string{
				"primary_release_year":     year,
				"primary_release_date.lte": date,
				"sort_by":                  "popularity.desc",
				"vote_count.gte":           "20",
			}, Limit: 20, Paginated: true},
			{ID: "short-runtime", TitleKey: "media.collections.tmdbMovieShortRuntime", Path: "discover/movie", Params: map[string]string{
				"with_runtime.lte": "90",
				"sort_by":          "popularity.desc",
				"vote_count.gte":   "100",
			}, Limit: 20, Paginated: true},
			{ID: "top-rated", TitleKey: "media.collections.tmdbMovieTopRated", Path: "movie/top_rated", Limit: 20, Paginated: true},
			{ID: "chinese", TitleKey: "media.collections.tmdbMovieChinese", Path: "discover/movie", Params: map[string]string{
				"with_original_language": "zh", "sort_by": "popularity.desc", "vote_count.gte": "50",
			}, Limit: 20, Paginated: true},
			{ID: "japanese", TitleKey: "media.collections.tmdbMovieJapanese", Path: "discover/movie", Params: map[string]string{
				"with_origin_country": "JP", "sort_by": "popularity.desc", "vote_count.gte": "100",
			}, Limit: 20, Paginated: true},
			{ID: "korean", TitleKey: "media.collections.tmdbMovieKorean", Path: "discover/movie", Params: map[string]string{
				"with_origin_country": "KR", "sort_by": "popularity.desc", "vote_count.gte": "100",
			}, Limit: 20, Paginated: true},
			{ID: "scifi", TitleKey: "media.collections.tmdbMovieScifi", Path: "discover/movie", Params: map[string]string{
				"with_genres": "878", "sort_by": "popularity.desc", "vote_count.gte": "300",
			}, Limit: 20, Paginated: true},
			{ID: "action", TitleKey: "media.collections.tmdbMovieAction", Path: "discover/movie", Params: map[string]string{
				"with_genres": "28|12", "sort_by": "popularity.desc", "vote_count.gte": "300",
			}, Limit: 20, Paginated: true},
			{ID: "thriller", TitleKey: "media.collections.tmdbMovieThriller", Path: "discover/movie", Params: map[string]string{
				"with_genres": "53|9648", "sort_by": "popularity.desc", "vote_count.gte": "300",
			}, Limit: 20, Paginated: true},
			{ID: "comedy", TitleKey: "media.collections.tmdbMovieComedy", Path: "discover/movie", Params: map[string]string{
				"with_genres": "35", "sort_by": "popularity.desc", "vote_count.gte": "200",
			}, Limit: 20, Paginated: true},
			{ID: "romance", TitleKey: "media.collections.tmdbMovieRomance", Path: "discover/movie", Params: map[string]string{
				"with_genres": "10749", "sort_by": "popularity.desc", "vote_count.gte": "200",
			}, Limit: 20, Paginated: true},
			{ID: "horror", TitleKey: "media.collections.tmdbMovieHorror", Path: "discover/movie", Params: map[string]string{
				"with_genres": "27", "sort_by": "popularity.desc", "vote_count.gte": "200",
			}, Limit: 20, Paginated: true},
			{ID: "animation", TitleKey: "media.collections.tmdbMovieAnimation", Path: "discover/movie", Params: map[string]string{
				"with_genres": "16", "sort_by": "popularity.desc", "vote_count.gte": "200",
			}, Limit: 20, Paginated: true},
			{ID: "documentary", TitleKey: "media.collections.tmdbMovieDocumentary", Path: "discover/movie", Params: map[string]string{
				"with_genres": "99", "sort_by": "popularity.desc", "vote_count.gte": "50",
			}, Limit: 20, Paginated: true},
		}
	}
	return []discoverRowSpec{
		{ID: "trending-day", TitleKey: "media.collections.tmdbTvTrendingDay", Path: "trending/tv/day", Ranked: true, Limit: 10, Paginated: true},
		{ID: "airing-today", TitleKey: "media.collections.tmdbTvAiringToday", Path: "tv/airing_today", Params: map[string]string{"timezone": timezone}, Limit: 20, Paginated: true},
		{ID: "on-the-air", TitleKey: "media.collections.tmdbTvOnTheAir", Path: "tv/on_the_air", Params: map[string]string{"timezone": timezone}, Limit: 20, Paginated: true},
		{ID: "popular", TitleKey: "media.collections.tmdbTvPopular", Path: "tv/popular", Limit: 20, Paginated: true},
		{ID: "recent-acclaimed", TitleKey: "media.collections.tmdbTvRecentAcclaimed", Path: "discover/tv", Params: map[string]string{
			"first_air_date.gte": twoYearsAgo,
			"first_air_date.lte": date,
			"sort_by":            "vote_average.desc",
			"vote_count.gte":     "100",
		}, Limit: 20, Paginated: true},
		{ID: "completed-miniseries", TitleKey: "media.collections.tmdbTvCompletedMiniseries", Path: "discover/tv", Params: map[string]string{
			"with_type": "2", "with_status": "3", "sort_by": "vote_average.desc", "vote_count.gte": "50",
		}, Limit: 20, Paginated: true},
		{ID: "top-rated", TitleKey: "media.collections.tmdbTvTopRated", Path: "tv/top_rated", Limit: 20, Paginated: true},
		{ID: "chinese", TitleKey: "media.collections.tmdbTvChinese", Path: "discover/tv", Params: map[string]string{
			"with_original_language": "zh", "sort_by": "popularity.desc", "vote_count.gte": "20",
		}, Limit: 20, Paginated: true},
		{ID: "us", TitleKey: "media.collections.tmdbTvUs", Path: "discover/tv", Params: map[string]string{
			"with_origin_country": "US", "sort_by": "popularity.desc", "vote_count.gte": "50",
		}, Limit: 20, Paginated: true},
		{ID: "japanese", TitleKey: "media.collections.tmdbTvJapanese", Path: "discover/tv", Params: map[string]string{
			"with_origin_country": "JP", "sort_by": "popularity.desc", "vote_count.gte": "20",
		}, Limit: 20, Paginated: true},
		{ID: "korean", TitleKey: "media.collections.tmdbTvKorean", Path: "discover/tv", Params: map[string]string{
			"with_origin_country": "KR", "sort_by": "popularity.desc", "vote_count.gte": "20",
		}, Limit: 20, Paginated: true},
		{ID: "netflix", TitleKey: "media.collections.tmdbTvNetflix", Path: "discover/tv", Params: map[string]string{
			"with_networks": "213", "sort_by": "popularity.desc", "vote_count.gte": "50",
		}, Limit: 20, Paginated: true},
		{ID: "hbo", TitleKey: "media.collections.tmdbTvHbo", Path: "discover/tv", Params: map[string]string{
			"with_networks": "49", "sort_by": "popularity.desc", "vote_count.gte": "50",
		}, Limit: 20, Paginated: true},
		{ID: "scifi-fantasy", TitleKey: "media.collections.tmdbTvScifiFantasy", Path: "discover/tv", Params: map[string]string{
			"with_genres": "10765", "sort_by": "popularity.desc", "vote_count.gte": "100",
		}, Limit: 20, Paginated: true},
		{ID: "crime-mystery", TitleKey: "media.collections.tmdbTvCrimeMystery", Path: "discover/tv", Params: map[string]string{
			"with_genres": "80|9648", "sort_by": "popularity.desc", "vote_count.gte": "50",
		}, Limit: 20, Paginated: true},
		{ID: "comedy", TitleKey: "media.collections.tmdbTvComedy", Path: "discover/tv", Params: map[string]string{
			"with_genres": "35", "sort_by": "popularity.desc", "vote_count.gte": "100",
		}, Limit: 20, Paginated: true},
		{ID: "animation", TitleKey: "media.collections.tmdbTvAnimation", Path: "discover/tv", Params: map[string]string{
			"with_genres": "16", "sort_by": "popularity.desc", "vote_count.gte": "100",
		}, Limit: 20, Paginated: true},
		{ID: "reality", TitleKey: "media.collections.tmdbTvReality", Path: "discover/tv", Params: map[string]string{
			"with_genres": "10764", "sort_by": "popularity.desc", "vote_count.gte": "20",
		}, Limit: 20, Paginated: true},
		{ID: "documentary", TitleKey: "media.collections.tmdbTvDocumentary", Path: "discover/tv", Params: map[string]string{
			"with_genres": "99", "sort_by": "popularity.desc", "vote_count.gte": "20",
		}, Limit: 20, Paginated: true},
	}
}

func tmdbDiscoverRowSpec(kind, rowID, region, timezone string) (discoverRowSpec, bool) {
	for _, spec := range tmdbDiscoverRowSpecs(kind, region, timezone) {
		if spec.ID == rowID {
			return spec, true
		}
	}
	return discoverRowSpec{}, false
}

// ---------------------------------------------------------------------------
// Cards and details
// ---------------------------------------------------------------------------

func tmdbCardFromRaw(raw map[string]any, kind string, genreMap map[int64]string, imageBase string) (discoverCard, bool) {
	title := discoverStringOf(raw["title"])
	if title == "" {
		title = discoverStringOf(raw["name"])
	}
	date := discoverStringOf(raw["release_date"])
	if date == "" {
		date = discoverStringOf(raw["first_air_date"])
	}
	poster := discoverStringOf(raw["poster_path"])
	if poster == "" || title == "" {
		return discoverCard{}, false
	}
	year, ok := discoverYearFromText(date)
	if !ok {
		return discoverCard{}, false
	}
	id := discoverIDString(raw["id"])
	if id == "" {
		return discoverCard{}, false
	}
	var genreIDs []int64
	if arr, ok := raw["genre_ids"].([]any); ok {
		for _, item := range arr {
			if id, ok := discoverIntValue(item); ok {
				genreIDs = append(genreIDs, id)
			}
		}
	}
	if len(genreIDs) == 0 {
		if arr, ok := raw["genres"].([]any); ok {
			for _, item := range arr {
				if m, ok := item.(map[string]any); ok {
					if id, ok := discoverIntValue(m["id"]); ok {
						genreIDs = append(genreIDs, id)
					}
				}
			}
		}
	}
	genres := make([]string, 0, 3)
	for _, gid := range genreIDs {
		if name, found := genreMap[gid]; found {
			genres = append(genres, name)
			if len(genres) == 3 {
				break
			}
		}
	}
	backdrop := discoverStringOf(raw["backdrop_path"])
	var backdropURL *string
	if backdrop != "" {
		s := imageBase + "/w1280" + backdrop
		backdropURL = &s
	}
	originalTitle := discoverStringOf(raw["original_title"])
	if originalTitle == "" {
		originalTitle = discoverStringOf(raw["original_name"])
	}
	if originalTitle == "" {
		originalTitle = title
	}
	rating := math.Round(discoverFloatValue(raw["vote_average"])*10) / 10
	return discoverCard{
		ID:            id,
		Source:        "tmdb",
		Type:          kind,
		Title:         title,
		OriginalTitle: originalTitle,
		Year:          year,
		Rating:        rating,
		Genres:        genres,
		Overview:      strings.TrimSpace(discoverStringOf(raw["overview"])),
		PosterURL:     imageBase + "/w500" + poster,
		BackdropURL:   backdropURL,
	}, true
}

func (a *App) tmdbTitleDetail(ctx context.Context, locale, kind, externalID string) (*discoverDetail, *discoverErr) {
	client, derr := a.newDiscoverTMDBClient(ctx, locale)
	if derr != nil {
		return nil, derr
	}
	genreMap, derr := client.genreMap(ctx, kind)
	if derr != nil {
		return nil, derr
	}
	primaryLanguage := strings.Split(client.language, "-")[0]
	appendTo := "credits,recommendations,images,videos,translations"
	if kind == "tv" {
		appendTo += ",aggregate_credits"
	}
	raw, derr := client.getJSON(ctx, kind+"/"+externalID, map[string]string{
		"language":               client.language,
		"append_to_response":     appendTo,
		"include_image_language": primaryLanguage + ",en,null",
		"include_video_language": primaryLanguage + ",en,null",
	})
	if derr != nil {
		return nil, derr
	}
	card, ok := tmdbCardFromRaw(raw, kind, genreMap, client.imageBase)
	if !ok {
		return nil, newDiscoverErr("tmdb_generic", "该条目在 TMDB 中缺少海报或标题等必要信息，无法展示")
	}
	if kind == "movie" {
		if runtime, ok := discoverIntValue(raw["runtime"]); ok && runtime > 0 {
			card.ExtentKey = "units.duration.minutes"
			card.ExtentParams = map[string]int{"count": int(runtime)}
			card.Extent = fmt.Sprintf("%d 分钟", runtime)
		}
	} else {
		if seasons, ok := discoverIntValue(raw["number_of_seasons"]); ok && seasons > 0 {
			card.ExtentKey = "media.extent.seasons"
			card.ExtentParams = map[string]int{"count": int(seasons)}
			card.Extent = fmt.Sprintf("%d 季", seasons)
		}
	}

	related := make([]discoverCard, 0, 10)
	recommendations := discoverMapOf(raw["recommendations"])
	for _, item := range discoverArrayOfMaps(recommendations["results"]) {
		if c, ok := tmdbCardFromRaw(item, kind, genreMap, client.imageBase); ok {
			related = append(related, c)
			if len(related) == 10 {
				break
			}
		}
	}

	var collection *discoverCollectionDetail
	if kind == "movie" {
		summary := discoverMapOf(raw["belongs_to_collection"])
		if summary != nil && discoverTruthy(summary["id"]) {
			cid := discoverIDString(summary["id"])
			if cid != "" {
				collectionData, cerr := client.getJSON(ctx, "collection/"+cid, map[string]string{"language": client.language})
				if cerr == nil {
					parts := discoverArrayOfMaps(collectionData["parts"])
					sort.SliceStable(parts, func(i, j int) bool {
						di := discoverStringOf(parts[i]["release_date"])
						if di == "" {
							di = "9999-12-31"
						}
						dj := discoverStringOf(parts[j]["release_date"])
						if dj == "" {
							dj = "9999-12-31"
						}
						if di != dj {
							return di < dj
						}
						ii, _ := discoverIntValue(parts[i]["id"])
						ij, _ := discoverIntValue(parts[j]["id"])
						return ii < ij
					})
					items := make([]discoverCard, 0, len(parts))
					for _, part := range parts {
						if c, ok := tmdbCardFromRaw(part, "movie", genreMap, client.imageBase); ok {
							items = append(items, c)
						}
					}
					if len(items) > 0 {
						name := discoverStringOf(collectionData["name"])
						if name == "" {
							name = discoverStringOf(summary["name"])
						}
						if name == "" {
							name = "系列电影"
						}
						collection = &discoverCollectionDetail{ID: cid, Name: name, Items: items}
					}
				}
			}
		}
	}

	backdrops, posters := tmdbImages(raw, client.imageBase, primaryLanguage)
	facts := tmdbFacts(raw, kind, client.imageBase)
	translations := tmdbTranslationIndex(raw)
	facts.EnglishTitle = tmdbEnglishTitle(raw, translations)
	chinese := tmdbTranslationText(translations, "zh-CN", "title", "name")
	origLang := discoverStringOf(raw["original_language"])
	if chinese == "" && (origLang == "zh" || origLang == "cn") {
		chinese = card.OriginalTitle
	}
	if chinese != "" {
		x := chinese
		facts.ChineseTitle = &x
	}
	backdropPath := discoverStringOf(raw["backdrop_path"])
	var backdropOriginal *string
	if backdropPath != "" {
		s := client.imageBase + "/original" + backdropPath
		backdropOriginal = &s
	}
	return &discoverDetail{
		Card:                card,
		Facts:               facts,
		Videos:              tmdbVideos(raw),
		Backdrops:           backdrops,
		Posters:             posters,
		BackdropOriginalURL: backdropOriginal,
		Collection:          collection,
		Related:             related,
		LibraryLinks:        []discoverLibraryLink{},
	}, nil
}

// tmdbLogoURL 从详情接口附带的 images.logos 里挑标题 Logo：按界面语言 → 英文 →
// 无文字标识优先；SVG 只能取 original，PNG 取 w500 足够详情页展示。没有可用的
// PNG/SVG 时返回 nil，前端回退显示文字标题。
func tmdbLogoURL(raw map[string]any, imageBase, primaryLanguage string) *string {
	images := discoverMapOf(raw["images"])
	logos := discoverArrayOfMaps(images["logos"])
	if len(logos) == 0 {
		return nil
	}
	tiers := []string{primaryLanguage, "en", ""}
	seen := map[string]bool{}
	for _, lang := range tiers {
		if seen[lang] {
			continue
		}
		seen[lang] = true
		for _, logo := range logos {
			path := discoverStringOf(logo["file_path"])
			if path == "" || discoverStringOf(logo["iso_639_1"]) != lang {
				continue
			}
			size := "w500"
			if strings.HasSuffix(strings.ToLower(path), ".svg") {
				size = "original"
			}
			url := imageBase + "/" + size + path
			return &url
		}
	}
	return nil
}

func tmdbImages(raw map[string]any, imageBase, primaryLanguage string) ([]discoverImage, []discoverImage) {
	images := discoverMapOf(raw["images"])
	build := func(item map[string]any, previewSize string) (discoverImage, bool) {
		path := discoverStringOf(item["file_path"])
		if path == "" {
			return discoverImage{}, false
		}
		width, _ := discoverIntValue(item["width"])
		height, _ := discoverIntValue(item["height"])
		return discoverImage{
			PreviewURL: imageBase + "/" + previewSize + path,
			FullURL:    imageBase + "/original" + path,
			Width:      int(width),
			Height:     int(height),
		}, true
	}
	backdrops := make([]discoverImage, 0, 20)
	for _, item := range discoverArrayOfMaps(images["backdrops"]) {
		if img, ok := build(item, "w780"); ok {
			backdrops = append(backdrops, img)
			if len(backdrops) == 20 {
				break
			}
		}
	}
	postersRaw := discoverArrayOfMaps(images["posters"])
	sort.SliceStable(postersRaw, func(i, j int) bool {
		iPrimary := discoverStringOf(postersRaw[i]["iso_639_1"]) == primaryLanguage
		jPrimary := discoverStringOf(postersRaw[j]["iso_639_1"]) == primaryLanguage
		return iPrimary && !jPrimary
	})
	posters := make([]discoverImage, 0, 20)
	for _, item := range postersRaw {
		if img, ok := build(item, "w342"); ok {
			posters = append(posters, img)
			if len(posters) == 20 {
				break
			}
		}
	}
	return backdrops, posters
}

var discoverVideoKinds = []string{"Trailer", "Teaser", "Clip", "Featurette", "Behind the Scenes"}

func tmdbVideos(raw map[string]any) []discoverVideo {
	videosData := discoverMapOf(raw["videos"])
	allowed := map[string]int{}
	for i, k := range discoverVideoKinds {
		allowed[k] = i
	}
	results := make([]map[string]any, 0)
	for _, item := range discoverArrayOfMaps(videosData["results"]) {
		key := discoverStringOf(item["key"])
		site := discoverStringOf(item["site"])
		kind := discoverStringOf(item["type"])
		if key == "" || site != "YouTube" {
			continue
		}
		if _, ok := allowed[kind]; !ok {
			continue
		}
		results = append(results, item)
	}
	sort.SliceStable(results, func(i, j int) bool {
		return discoverStringOf(results[i]["published_at"]) > discoverStringOf(results[j]["published_at"])
	})
	sort.SliceStable(results, func(i, j int) bool {
		ki := allowed[discoverStringOf(results[i]["type"])]
		kj := allowed[discoverStringOf(results[j]["type"])]
		if ki != kj {
			return ki < kj
		}
		oi := discoverTruthy(results[i]["official"])
		oj := discoverTruthy(results[j]["official"])
		return oi && !oj
	})
	if len(results) > 8 {
		results = results[:8]
	}
	out := make([]discoverVideo, 0, len(results))
	for _, item := range results {
		key := discoverStringOf(item["key"])
		out = append(out, discoverVideo{
			Key:          key,
			Name:         strings.TrimSpace(discoverStringOf(item["name"])),
			Kind:         discoverStringOf(item["type"]),
			ThumbnailURL: "https://i.ytimg.com/vi/" + key + "/hqdefault.jpg",
			EmbedURL:     "https://www.youtube-nocookie.com/embed/" + key,
			WatchURL:     "https://www.youtube.com/watch?v=" + key,
		})
	}
	return out
}

func tmdbCastCharacter(person map[string]any) string {
	if character := strings.TrimSpace(discoverStringOf(person["character"])); character != "" {
		return character
	}
	names := []string{}
	seen := map[string]bool{}
	for _, role := range discoverArrayOfMaps(person["roles"]) {
		character := strings.TrimSpace(discoverStringOf(role["character"]))
		if character == "" || seen[character] {
			continue
		}
		seen[character] = true
		names = append(names, character)
	}
	return strings.Join(names, " / ")
}

func tmdbFacts(raw map[string]any, kind, imageBase string) discoverFacts {
	credits := discoverMapOf(raw["credits"])
	var directorPeople []map[string]any
	if kind == "movie" {
		for _, person := range discoverArrayOfMaps(credits["crew"]) {
			if discoverStringOf(person["job"]) == "Director" {
				directorPeople = append(directorPeople, person)
			}
		}
	} else {
		directorPeople = discoverArrayOfMaps(raw["created_by"])
	}
	if len(directorPeople) > 3 {
		directorPeople = directorPeople[:3]
	}
	directorCredits := make([]discoverCastMember, 0, len(directorPeople))
	for _, person := range directorPeople {
		name := strings.TrimSpace(discoverStringOf(person["name"]))
		if name == "" {
			continue
		}
		var avatar *string
		if profile := discoverStringOf(person["profile_path"]); profile != "" {
			s := imageBase + "/w185" + profile
			avatar = &s
		}
		var personID *int64
		if id, ok := discoverIntValue(person["id"]); ok {
			x := id
			personID = &x
		}
		directorCredits = append(directorCredits, discoverCastMember{
			Name:         name,
			Role:         nil,
			AvatarURL:    avatar,
			TmdbPersonID: personID,
		})
	}
	directors := make([]string, 0, len(directorCredits))
	for _, person := range directorCredits {
		directors = append(directors, person.Name)
	}
	castPeople := discoverArrayOfMaps(credits["cast"])
	if kind == "tv" {
		if aggregate := discoverArrayOfMaps(discoverMapOf(raw["aggregate_credits"])["cast"]); len(aggregate) > 0 {
			castPeople = aggregate
		}
	}
	if len(castPeople) > 16 {
		castPeople = castPeople[:16]
	}
	cast := make([]discoverCastMember, 0, len(castPeople))
	for _, person := range castPeople {
		name := strings.TrimSpace(discoverStringOf(person["name"]))
		if name == "" {
			continue
		}
		var role *string
		if r := strings.TrimSpace(tmdbCastCharacter(person)); r != "" {
			x := r
			role = &x
		}
		var avatar *string
		if profile := discoverStringOf(person["profile_path"]); profile != "" {
			s := imageBase + "/w185" + profile
			avatar = &s
		}
		var personID *int64
		if id, ok := discoverIntValue(person["id"]); ok {
			x := id
			personID = &x
		}
		cast = append(cast, discoverCastMember{
			Name:         name,
			Role:         role,
			AvatarURL:    avatar,
			TmdbPersonID: personID,
		})
	}
	var countryCodes []string
	if kind == "movie" {
		for _, c := range discoverArrayOfMaps(raw["production_countries"]) {
			if code := discoverStringOf(c["iso_3166_1"]); code != "" {
				countryCodes = append(countryCodes, code)
			}
		}
	} else {
		var rawCodes []string
		if arr, ok := raw["origin_country"].([]any); ok && len(arr) > 0 {
			for _, item := range arr {
				rawCodes = append(rawCodes, discoverStringOf(item))
			}
		} else {
			for _, c := range discoverArrayOfMaps(raw["production_countries"]) {
				rawCodes = append(rawCodes, discoverStringOf(c["iso_3166_1"]))
			}
		}
		for _, code := range rawCodes {
			if code != "" {
				countryCodes = append(countryCodes, code)
			}
		}
	}
	if countryCodes == nil {
		countryCodes = []string{}
	}
	language := discoverStringOf(raw["original_language"])
	released := discoverStringOf(raw["release_date"])
	if released == "" {
		released = discoverStringOf(raw["first_air_date"])
	}
	var network *string
	if kind == "tv" {
		networks := discoverArrayOfMaps(raw["networks"])
		if len(networks) > 0 {
			if v, present := networks[0]["name"]; present && v != nil {
				s := discoverStringOf(v)
				network = &s
			}
		}
	}
	return discoverFacts{
		Directors:       directors,
		DirectorCredits: directorCredits,
		Cast:            cast,
		Country:         strings.Join(countryCodes, " / "),
		Language:        language,
		Released:        released,
		Network:         network,
		Aliases:         []string{},
		SourceURL:       nil,
		CountryCodes:    countryCodes,
		LanguageCode:    language,
	}
}

func tmdbTranslationIndex(raw map[string]any) map[string]map[string]any {
	index := map[string]map[string]any{}
	translations := discoverMapOf(raw["translations"])
	for _, trans := range discoverArrayOfMaps(translations["translations"]) {
		lang := discoverStringOf(trans["iso_639_1"])
		if lang == "" {
			continue
		}
		payload := discoverMapOf(trans["data"])
		if payload == nil {
			payload = map[string]any{}
		}
		if region := discoverStringOf(trans["iso_3166_1"]); region != "" {
			key := lang + "-" + region
			if _, ok := index[key]; !ok {
				index[key] = payload
			}
		}
		if _, ok := index[lang]; !ok {
			index[lang] = payload
		}
	}
	return index
}

func tmdbTranslationText(index map[string]map[string]any, tag string, fields ...string) string {
	payload := index[tag]
	if len(payload) == 0 {
		payload = index[strings.Split(tag, "-")[0]]
	}
	if len(payload) == 0 {
		return ""
	}
	for _, field := range fields {
		if s := strings.TrimSpace(discoverStringOf(payload[field])); s != "" {
			return s
		}
	}
	return ""
}

func tmdbAltRegionTitle(raw map[string]any, languageTag string) string {
	parts := strings.SplitN(languageTag, "-", 2)
	if len(parts) < 2 {
		return ""
	}
	region := strings.ToUpper(parts[1])
	if region == "" {
		return ""
	}
	alt := discoverMapOf(raw["alternative_titles"])
	entries := discoverArrayOfMaps(alt["titles"])
	if len(entries) == 0 {
		entries = discoverArrayOfMaps(alt["results"])
	}
	for _, entry := range entries {
		if discoverStringOf(entry["iso_3166_1"]) == region {
			if v := strings.TrimSpace(discoverStringOf(entry["title"])); v != "" {
				return v
			}
		}
	}
	return ""
}

func tmdbEnglishTitle(raw map[string]any, index map[string]map[string]any) *string {
	if v := tmdbTranslationText(index, "en", "title", "name"); v != "" {
		return &v
	}
	for _, tag := range []string{"en-US", "en-GB"} {
		if v := tmdbAltRegionTitle(raw, tag); v != "" {
			return &v
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// Person
// ---------------------------------------------------------------------------

func (a *App) tmdbPersonDetail(ctx context.Context, locale string, personID int64) (string, *string, []discoverCard, *discoverErr) {
	client, derr := a.newDiscoverTMDBClient(ctx, locale)
	if derr != nil {
		return "", nil, nil, derr
	}
	data, derr := client.getJSON(ctx, "person/"+strconv.FormatInt(personID, 10), map[string]string{
		"language":           client.language,
		"append_to_response": "combined_credits",
	})
	if derr != nil {
		return "", nil, nil, derr
	}
	movieGenres, derr := client.genreMap(ctx, "movie")
	if derr != nil {
		return "", nil, nil, derr
	}
	tvGenres, derr := client.genreMap(ctx, "tv")
	if derr != nil {
		return "", nil, nil, derr
	}
	name := strings.TrimSpace(discoverStringOf(data["name"]))
	if name == "" {
		return "", nil, nil, newDiscoverErr("tmdb_generic", "该影人在 TMDB 中缺少姓名，无法展示")
	}
	var avatar *string
	if profile := discoverStringOf(data["profile_path"]); profile != "" {
		s := client.imageBase + "/w300" + profile
		avatar = &s
	}
	creditsRaw := discoverMapOf(data["combined_credits"])
	castArr := discoverArrayOfMaps(creditsRaw["cast"])
	crewArr := discoverArrayOfMaps(creditsRaw["crew"])
	type creditKey struct {
		kind string
		id   string
	}
	type creditEntry struct {
		releaseDate string
		card        discoverCard
	}
	entries := map[creditKey]creditEntry{}
	order := make([]creditKey, 0)
	for _, raw := range append(castArr, crewArr...) {
		mediaType := discoverStringOf(raw["media_type"])
		if mediaType != "movie" && mediaType != "tv" {
			continue
		}
		if !discoverTruthy(raw["id"]) {
			continue
		}
		externalID := discoverIDString(raw["id"])
		title := discoverStringOf(raw["title"])
		if title == "" {
			title = discoverStringOf(raw["name"])
		}
		title = strings.TrimSpace(title)
		if externalID == "" || title == "" {
			continue
		}
		releaseDate := discoverStringOf(raw["release_date"])
		if releaseDate == "" {
			releaseDate = discoverStringOf(raw["first_air_date"])
		}
		poster := discoverStringOf(raw["poster_path"])
		backdrop := discoverStringOf(raw["backdrop_path"])
		genreMap := movieGenres
		if mediaType == "tv" {
			genreMap = tvGenres
		}
		genres := make([]string, 0, 3)
		if arr, ok := raw["genre_ids"].([]any); ok {
			for _, item := range arr {
				if gid, ok := discoverIntValue(item); ok {
					if gname, found := genreMap[gid]; found {
						genres = append(genres, gname)
						if len(genres) == 3 {
							break
						}
					}
				}
			}
		}
		posterURL := ""
		if poster != "" {
			posterURL = client.imageBase + "/w500" + poster
		}
		var backdropURL *string
		if backdrop != "" {
			s := client.imageBase + "/w1280" + backdrop
			backdropURL = &s
		}
		year := 0
		if y, ok := discoverYearFromText(releaseDate); ok {
			year = y
		}
		originalTitle := discoverStringOf(raw["original_title"])
		if originalTitle == "" {
			originalTitle = discoverStringOf(raw["original_name"])
		}
		if originalTitle == "" {
			originalTitle = title
		}
		rating := math.Round(discoverFloatValue(raw["vote_average"])*10) / 10
		card := discoverCard{
			ID:            externalID,
			Source:        "tmdb",
			Type:          mediaType,
			Title:         title,
			OriginalTitle: originalTitle,
			Year:          year,
			Rating:        rating,
			Genres:        genres,
			Overview:      strings.TrimSpace(discoverStringOf(raw["overview"])),
			PosterURL:     posterURL,
			BackdropURL:   backdropURL,
		}
		key := creditKey{kind: mediaType, id: externalID}
		existing, found := entries[key]
		if !found {
			order = append(order, key)
			entries[key] = creditEntry{releaseDate: releaseDate, card: card}
		} else if releaseDate > existing.releaseDate {
			entries[key] = creditEntry{releaseDate: releaseDate, card: card}
		}
	}
	ordered := make([]creditEntry, 0, len(order))
	for _, key := range order {
		ordered = append(ordered, entries[key])
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		if ordered[i].releaseDate != ordered[j].releaseDate {
			return ordered[i].releaseDate > ordered[j].releaseDate
		}
		return ordered[i].card.Rating > ordered[j].card.Rating
	})
	cards := make([]discoverCard, 0, len(ordered))
	for _, entry := range ordered {
		cards = append(cards, entry.card)
	}
	return name, avatar, cards, nil
}
