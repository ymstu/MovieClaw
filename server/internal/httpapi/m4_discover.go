package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"golang.org/x/text/language"
	"golang.org/x/text/language/display"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/pyjson"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// ---------------------------------------------------------------------------
// Discover shared types and errors
// ---------------------------------------------------------------------------

type discoverErr struct {
	kind    string
	message string
}

func (e *discoverErr) Error() string { return e.message }

func newDiscoverErr(kind, message string) *discoverErr {
	return &discoverErr{kind: kind, message: message}
}

func translateDiscoverErr(locale string, err *discoverErr) *apperr.Error {
	switch err.kind {
	case "tmdb_not_found", "douban_not_found":
		return &apperr.Error{Status: http.StatusNotFound, Code: "RESOURCE_NOT_FOUND", Message: err.message}
	case "tmdb_network":
		return &apperr.Error{
			Status:  http.StatusBadGateway,
			Code:    "UPSTREAM_UNREACHABLE",
			Message: err.message,
			Details: []map[string]any{{"service": "tmdb", "hint": i18n.T(locale, "errors.upstream.tmdbHint", nil)}},
		}
	case "douban_network":
		return &apperr.Error{
			Status:  http.StatusBadGateway,
			Code:    "UPSTREAM_UNREACHABLE",
			Message: err.message,
			Details: []map[string]any{{"service": "douban", "hint": i18n.T(locale, "errors.upstream.doubanHint", nil)}},
		}
	default:
		return &apperr.Error{Status: http.StatusBadGateway, Code: "UPSTREAM_ERROR", Message: err.message}
	}
}

func writeDiscoverError(w http.ResponseWriter, r *http.Request, locale string, err error) {
	if err == nil {
		return
	}
	var de *discoverErr
	if errors.As(err, &de) {
		writeAppError(w, r, locale, translateDiscoverErr(locale, de))
		return
	}
	writeAppError(w, r, locale, err)
}

type discoverLibraryStatus struct {
	MediaItemID  int64 `json:"media_item_id"`
	LibraryCount int64 `json:"library_count"`
	FileCount    int64 `json:"file_count"`
}

type discoverLibraryLink struct {
	LibraryID   int64  `json:"library_id"`
	LibraryName string `json:"library_name"`
	MediaItemID int64  `json:"media_item_id"`
}

type discoverCard struct {
	ID            string
	Source        string
	Type          string
	Title         string
	OriginalTitle string
	Year          int
	Rating        float64
	Genres        []string
	Extent        string
	ExtentKey     string
	ExtentParams  map[string]int
	Overview      string
	PosterURL     string
	BackdropURL   *string
	LibraryStatus *discoverLibraryStatus
}

type discoverCastMember struct {
	Name         string  `json:"name"`
	Role         *string `json:"role"`
	AvatarURL    *string `json:"avatar_url"`
	TmdbPersonID *int64  `json:"tmdb_person_id"`
}

type discoverImage struct {
	PreviewURL string `json:"preview_url"`
	FullURL    string `json:"full_url"`
	Width      int    `json:"width"`
	Height     int    `json:"height"`
}

type discoverVideo struct {
	Key          string `json:"key"`
	Name         string `json:"name"`
	Kind         string `json:"kind"`
	ThumbnailURL string `json:"thumbnail_url"`
	EmbedURL     string `json:"embed_url"`
	WatchURL     string `json:"watch_url"`
}

type discoverFacts struct {
	Directors       []string
	DirectorCredits []discoverCastMember
	Cast            []discoverCastMember
	Country         string
	Language        string
	Released        string
	Network         *string
	Aliases         []string
	SourceURL       *string
	EnglishTitle    *string
	ChineseTitle    *string
	CountryCodes    []string
	LanguageCode    string
}

type discoverCollectionDetail struct {
	ID    string
	Name  string
	Items []discoverCard
}

type discoverDetail struct {
	Card                discoverCard
	Facts               discoverFacts
	Videos              []discoverVideo
	Backdrops           []discoverImage
	Posters             []discoverImage
	BackdropOriginalURL *string
	Collection          *discoverCollectionDetail
	Related             []discoverCard
	LibraryLinks        []discoverLibraryLink
}

type discoverTitleView struct {
	TitleRef       string                 `json:"title_ref"`
	Provider       string                 `json:"provider"`
	ExternalID     string                 `json:"external_id"`
	MediaType      *string                `json:"media_type"`
	Title          string                 `json:"title"`
	OriginalTitle  string                 `json:"original_title"`
	ReleaseYear    *int                   `json:"release_year"`
	ProviderRating apiFloat               `json:"provider_rating"`
	Genres         []string               `json:"genres"`
	ExtentLabel    string                 `json:"extent_label"`
	Overview       string                 `json:"overview"`
	PosterURL      string                 `json:"poster_url"`
	BackdropURL    *string                `json:"backdrop_url"`
	LogoURL        *string                `json:"logo_url"`
	LibraryStatus  *discoverLibraryStatus `json:"library_status"`
}

type discoverMetadataView struct {
	Directors       []string             `json:"directors"`
	DirectorCredits []discoverCastMember `json:"director_credits"`
	Cast            []discoverCastMember `json:"cast"`
	Country         string               `json:"country"`
	Language        string               `json:"language"`
	Released        string               `json:"released"`
	Network         *string              `json:"network"`
	Aliases         []string             `json:"aliases"`
	SourceURL       *string              `json:"source_url"`
	EnglishTitle    *string              `json:"english_title"`
	ChineseTitle    *string              `json:"chinese_title"`
}

type discoverCollectionDetailView struct {
	ID     string              `json:"id"`
	Name   string              `json:"name"`
	Titles []discoverTitleView `json:"titles"`
}

type discoverDetailView struct {
	Title               discoverTitleView             `json:"title"`
	Metadata            discoverMetadataView          `json:"metadata"`
	BackdropOriginalURL *string                       `json:"backdrop_original_url"`
	Videos              []discoverVideo               `json:"videos"`
	Backdrops           []discoverImage               `json:"backdrops"`
	Posters             []discoverImage               `json:"posters"`
	Collection          *discoverCollectionDetailView `json:"collection"`
	Recommendations     []discoverTitleView           `json:"recommendations"`
	LibraryLinks        []discoverLibraryLink         `json:"library_links"`
}

type discoverCollectionView struct {
	CollectionRef       string `json:"collection_ref"`
	Provider            string `json:"provider"`
	MediaType           string `json:"media_type"`
	Name                string `json:"name"`
	Description         string `json:"description"`
	IsRanked            bool   `json:"is_ranked"`
	DefaultLimit        int    `json:"default_limit"`
	SupportsFullListing bool   `json:"supports_full_listing"`
}

func discoverTitleFromCard(card *discoverCard, locale, providerOverride string) discoverTitleView {
	source := card.Source
	if providerOverride != "" {
		source = providerOverride
	}
	titleRef := ""
	if source == "tmdb" {
		titleRef = "tmdb:" + card.Type + ":" + card.ID
	} else {
		titleRef = "douban:" + card.ID
	}
	var mediaType *string
	if card.Type != "" {
		t := card.Type
		mediaType = &t
	}
	var year *int
	if card.Year > 0 {
		y := card.Year
		year = &y
	}
	genres := card.Genres
	if genres == nil {
		genres = []string{}
	}
	extentLabel := card.Extent
	if card.ExtentKey != "" {
		count := card.ExtentParams["count"]
		extentLabel = i18n.T(locale, card.ExtentKey, map[string]any{"count": count})
	}
	rating := math.Round(card.Rating*10) / 10
	return discoverTitleView{
		TitleRef:       titleRef,
		Provider:       source,
		ExternalID:     card.ID,
		MediaType:      mediaType,
		Title:          card.Title,
		OriginalTitle:  card.OriginalTitle,
		ReleaseYear:    year,
		ProviderRating: apiFloat(rating),
		Genres:         genres,
		ExtentLabel:    extentLabel,
		Overview:       card.Overview,
		PosterURL:      card.PosterURL,
		BackdropURL:    nonEmptyStringPtr(card.BackdropURL),
		LogoURL:        discoverTitleLogoURL(source, card.Type, card.ID),
		LibraryStatus:  card.LibraryStatus,
	}
}

// discoverTitleLogoURL 是列表与详情统一的标题 Logo 地址：和海报/横幅一样随条目
// 一起下发，详情页从列表 seed 即可立即开始加载；真正调用 TMDB images 接口与
// 拉取图片推迟到浏览器请求该地址时（见 handleDiscoverTitleLogo）。
// 返回 API 相对路径（不含 /api/v1），与其他本地图片资产一致，由前端 imageUrl 补全。
func discoverTitleLogoURL(source, kind, id string) *string {
	if source != "tmdb" || (kind != "movie" && kind != "tv") || !discoverAllDigits(id) {
		return nil
	}
	u := "/discover/titles/" + url.PathEscape("tmdb:"+kind+":"+id) + "/logo"
	return &u
}

func nonEmptyStringPtr(v *string) *string {
	if v == nil || strings.TrimSpace(*v) == "" {
		return nil
	}
	x := *v
	return &x
}

func discoverDetailViewFrom(detail *discoverDetail, locale, provider string) discoverDetailView {
	title := discoverTitleFromCard(&detail.Card, locale, provider)
	facts := detail.Facts
	directors := facts.Directors
	if directors == nil {
		directors = []string{}
	}
	directorCredits := facts.DirectorCredits
	if directorCredits == nil {
		directorCredits = []discoverCastMember{}
	}
	cast := facts.Cast
	if cast == nil {
		cast = []discoverCastMember{}
	}
	aliases := facts.Aliases
	if aliases == nil {
		aliases = []string{}
	}
	country := facts.Country
	if len(facts.CountryCodes) > 0 {
		parts := make([]string, 0, len(facts.CountryCodes))
		for _, code := range facts.CountryCodes {
			parts = append(parts, discoverCountryLabel(locale, code))
		}
		country = strings.Join(parts, " / ")
	}
	language := facts.Language
	if facts.LanguageCode != "" {
		language = discoverLanguageLabel(locale, facts.LanguageCode)
	}
	var chinese *string
	if facts.ChineseTitle != nil && *facts.ChineseTitle != detail.Card.Title {
		chinese = facts.ChineseTitle
	}
	metadata := discoverMetadataView{
		Directors:       directors,
		DirectorCredits: directorCredits,
		Cast:            cast,
		Country:         country,
		Language:        language,
		Released:        facts.Released,
		Network:         facts.Network,
		Aliases:         aliases,
		SourceURL:       facts.SourceURL,
		EnglishTitle:    facts.EnglishTitle,
		ChineseTitle:    chinese,
	}
	videos := make([]discoverVideo, 0, len(detail.Videos))
	for _, v := range detail.Videos {
		videos = append(videos, discoverLocalizedVideo(locale, v))
	}
	backdrops := detail.Backdrops
	if backdrops == nil {
		backdrops = []discoverImage{}
	}
	posters := detail.Posters
	if posters == nil {
		posters = []discoverImage{}
	}
	recommendations := make([]discoverTitleView, 0, len(detail.Related))
	for i := range detail.Related {
		recommendations = append(recommendations, discoverTitleFromCard(&detail.Related[i], locale, ""))
	}
	var collection *discoverCollectionDetailView
	if detail.Collection != nil {
		titles := make([]discoverTitleView, 0, len(detail.Collection.Items))
		for i := range detail.Collection.Items {
			titles = append(titles, discoverTitleFromCard(&detail.Collection.Items[i], locale, ""))
		}
		collection = &discoverCollectionDetailView{
			ID:     detail.Collection.ID,
			Name:   detail.Collection.Name,
			Titles: titles,
		}
	}
	links := detail.LibraryLinks
	if links == nil {
		links = []discoverLibraryLink{}
	}
	return discoverDetailView{
		Title:               title,
		Metadata:            metadata,
		BackdropOriginalURL: detail.BackdropOriginalURL,
		Videos:              videos,
		Backdrops:           backdrops,
		Posters:             posters,
		Collection:          collection,
		Recommendations:     recommendations,
		LibraryLinks:        links,
	}
}

var discoverVideoKindKeys = map[string]string{
	"Trailer":           "media.videoKinds.trailer",
	"Teaser":            "media.videoKinds.teaser",
	"Clip":              "media.videoKinds.clip",
	"Featurette":        "media.videoKinds.featurette",
	"Behind the Scenes": "media.videoKinds.behindTheScenes",
}

func discoverLocalizedVideo(locale string, video discoverVideo) discoverVideo {
	key, ok := discoverVideoKindKeys[video.Kind]
	if !ok {
		return video
	}
	kind := i18n.T(locale, key, nil)
	video.Kind = kind
	if video.Name == "" {
		video.Name = kind
	}
	return video
}

func discoverLanguageLabel(locale, code string) string {
	if code == "" {
		return i18n.T(locale, "media.language.foreign", nil)
	}
	if code == "cn" {
		code = "yue"
	}
	return smartLanguageLabel(locale, code)
}

func discoverCountryLabel(locale, code string) string {
	if code == "" {
		return ""
	}
	upper := strings.ToUpper(code)
	if key, ok := reelCountryMessageKeys[upper]; ok {
		if v := i18n.T(locale, key, nil); v != "" && v != key {
			return v
		}
	}
	if tag, err := language.Parse(locale); err == nil {
		if region, err := language.ParseRegion(upper); err == nil {
			if name := display.Regions(tag).Name(region); name != "" && name != upper {
				return name
			}
		}
	}
	return code
}

// ---------------------------------------------------------------------------
// Route registration
// ---------------------------------------------------------------------------

func (a *App) registerDiscoverRoutes(r chi.Router) {
	r.Get("/api/v1/discover/region", a.handleDiscoverRegionGet)
	r.Put("/api/v1/discover/region", a.handleDiscoverRegionPut)
	r.Get("/api/v1/discover/collections", a.handleDiscoverCollections)
	r.Get("/api/v1/discover/collections/{collection_ref}/titles", a.handleDiscoverCollectionTitles)
	r.Get("/api/v1/discover/filters", a.handleDiscoverFilters)
	r.Get("/api/v1/discover/titles", a.handleDiscoverTitles)
	r.Get("/api/v1/discover/titles/{title_ref}/logo", a.handleDiscoverTitleLogo)
	r.Get("/api/v1/discover/titles/{title_ref}", a.handleDiscoverTitleDetails)
	r.Get("/api/v1/discover/people/{tmdb_person_id}", a.handleDiscoverPersonDetails)
}

// ---------------------------------------------------------------------------
// Query validation helpers
// ---------------------------------------------------------------------------

func discoverQueryValue(r *http.Request, name string) (string, bool) {
	vals, ok := r.URL.Query()[name]
	if !ok || len(vals) == 0 {
		return "", false
	}
	return vals[0], true
}

func discoverRequiredEnumQuery(w http.ResponseWriter, r *http.Request, locale, name string, allowed []string, message string) (string, bool) {
	value, present := discoverQueryValue(r, name)
	if !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"query", name}, "Field required", nil),
		})
		return "", false
	}
	for _, a := range allowed {
		if value == a {
			return value, true
		}
	}
	validationError(w, r, locale, []map[string]any{
		detail("enum", []string{"query", name}, message, value),
	})
	return "", false
}

func discoverOptionalIntQuery(w http.ResponseWriter, r *http.Request, locale, name string, min, max int64) (*int64, bool) {
	raw, present := discoverQueryValue(r, name)
	if !present {
		return nil, true
	}
	v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil {
		validationError(w, r, locale, []map[string]any{
			detail("int_parsing", []string{"query", name}, "Input should be a valid integer, unable to parse string as an integer", raw),
		})
		return nil, false
	}
	if v < min {
		validationError(w, r, locale, []map[string]any{
			detail("greater_than_equal", []string{"query", name}, fmt.Sprintf("Input should be greater than or equal to %d", min), v),
		})
		return nil, false
	}
	if v > max {
		validationError(w, r, locale, []map[string]any{
			detail("less_than_equal", []string{"query", name}, fmt.Sprintf("Input should be less than or equal to %d", max), v),
		})
		return nil, false
	}
	return &v, true
}

func discoverOptionalFloatQuery(w http.ResponseWriter, r *http.Request, locale, name string, min, max float64) (*float64, bool) {
	raw, present := discoverQueryValue(r, name)
	if !present {
		return nil, true
	}
	v, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		validationError(w, r, locale, []map[string]any{
			detail("float_parsing", []string{"query", name}, "Input should be a valid number, unable to parse string as a number", raw),
		})
		return nil, false
	}
	if v < min {
		validationError(w, r, locale, []map[string]any{
			detail("greater_than_equal", []string{"query", name}, fmt.Sprintf("Input should be greater than or equal to %s", formatDiscoverFloat(min)), v),
		})
		return nil, false
	}
	if v > max {
		validationError(w, r, locale, []map[string]any{
			detail("less_than_equal", []string{"query", name}, fmt.Sprintf("Input should be less than or equal to %s", formatDiscoverFloat(max)), v),
		})
		return nil, false
	}
	return &v, true
}

func formatDiscoverFloat(f float64) string {
	if math.Trunc(f) == f {
		return fmt.Sprintf("%.1f", f)
	}
	return strconv.FormatFloat(f, 'f', -1, 64)
}

// ---------------------------------------------------------------------------
// Region
// ---------------------------------------------------------------------------

func (a *App) discoverPrefsRegion(ctx context.Context) (string, error) {
	raw, ok, err := a.Store.GetRaw(ctx, "discover.preferences")
	if err != nil {
		return "", err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return "", nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return "", nil
	}
	return strings.TrimSpace(discoverStringOf(obj["region"])), nil
}

func (a *App) effectiveDiscoverRegion(ctx context.Context) (string, error) {
	prefs, err := a.discoverPrefsRegion(ctx)
	if err != nil {
		return "", err
	}
	if prefs != "" {
		return prefs, nil
	}
	if v := strings.TrimSpace(os.Getenv("TMDB_REGION")); v != "" {
		return v, nil
	}
	return "CN", nil
}

func (a *App) handleDiscoverRegionGet(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	region, err := a.effectiveDiscoverRegion(r.Context())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"region": region, "can_edit": p.IsAdmin}, "success")
}

var discoverCountryPattern = regexp.MustCompile(`^[A-Z]{2}$`)

func (a *App) handleDiscoverRegionPut(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{
			detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{}),
		})
		return
	}
	raw, present := obj["region"]
	if !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"body", "region"}, "Field required", nil),
		})
		return
	}
	value, ok := raw.(string)
	if !ok {
		validationError(w, r, locale, []map[string]any{
			detail("string_type", []string{"body", "region"}, "Input should be a valid string", raw),
		})
		return
	}
	n := utf8.RuneCountInString(value)
	if n < 2 {
		validationError(w, r, locale, []map[string]any{
			detail("string_too_short", []string{"body", "region"}, "String should have at least 2 characters", value),
		})
		return
	}
	if n > 2 {
		validationError(w, r, locale, []map[string]any{
			detail("string_too_long", []string{"body", "region"}, "String should have at most 2 characters", value),
		})
		return
	}
	normalized := strings.ToUpper(strings.TrimSpace(value))
	if !discoverCountryPattern.MatchString(normalized) {
		msg := i18n.T(locale, "settings.validation.countryCode", map[string]any{"value": normalized})
		validationError(w, r, locale, []map[string]any{
			detail("value_error", []string{"body", "region"}, msg, normalized),
		})
		return
	}
	payload, err := pyjson.Spaced(map[string]any{"region": normalized})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if err := a.Store.SetRaw(ctx, "discover.preferences", string(payload)); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"region": normalized, "can_edit": true}, "success")
}

// ---------------------------------------------------------------------------
// Collections
// ---------------------------------------------------------------------------

func (a *App) discoverCollections(locale, mediaType, provider string) []discoverCollectionView {
	collections := make([]discoverCollectionView, 0, 32)
	if provider == "tmdb" {
		collections = append(collections, discoverCollectionView{
			CollectionRef:       "tmdb:" + mediaType + ":featured-weekly",
			Provider:            "tmdb",
			MediaType:           mediaType,
			Name:                i18n.T(locale, "media.collections.featured", nil),
			Description:         i18n.T(locale, "media.collections.featuredDescription", nil),
			IsRanked:            false,
			DefaultLimit:        6,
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
		defaultLimit := 20
		supportsFull := provider == "tmdb"
		if provider == "douban" {
			defaultLimit = 30
			supportsFull = doubanFullListingIDs[row.ID]
		}
		collections = append(collections, discoverCollectionView{
			CollectionRef:       provider + ":" + mediaType + ":" + row.ID,
			Provider:            provider,
			MediaType:           mediaType,
			Name:                i18n.T(locale, row.TitleKey, nil),
			Description:         "",
			IsRanked:            row.Ranked,
			DefaultLimit:        defaultLimit,
			SupportsFullListing: supportsFull,
		})
	}
	return collections
}

func (a *App) handleDiscoverCollections(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	mediaType, ok := discoverRequiredEnumQuery(w, r, locale, "media_type", []string{"movie", "tv"}, "Input should be 'movie' or 'tv'")
	if !ok {
		return
	}
	provider, ok := discoverRequiredEnumQuery(w, r, locale, "provider", []string{"tmdb", "douban"}, "Input should be 'tmdb' or 'douban'")
	if !ok {
		return
	}
	collections := a.discoverCollections(locale, mediaType, provider)
	writeOK(w, map[string]any{
		"provider":    provider,
		"media_type":  mediaType,
		"collections": collections,
	}, "success")
}

func discoverPathParam(r *http.Request, key string) string {
	raw := chi.URLParam(r, key)
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

func discoverParseCollectionRef(ref string) (provider, mediaType, collectionID string, ok bool) {
	parts := strings.SplitN(ref, ":", 3)
	if len(parts) != 3 || parts[2] == "" {
		return "", "", "", false
	}
	provider, mediaType, collectionID = parts[0], parts[1], parts[2]
	if (provider != "tmdb" && provider != "douban") || (mediaType != "movie" && mediaType != "tv") {
		return "", "", "", false
	}
	return provider, mediaType, collectionID, true
}

func (a *App) handleDiscoverCollectionTitles(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	limitPtr, ok := discoverOptionalIntQuery(w, r, locale, "limit", 1, 500)
	if !ok {
		return
	}
	pagePtr, ok := discoverOptionalIntQuery(w, r, locale, "page", 1, 500)
	if !ok {
		return
	}
	collectionRef := discoverPathParam(r, "collection_ref")
	provider, mediaType, collectionID, valid := discoverParseCollectionRef(collectionRef)
	if !valid {
		writeAppError(w, r, locale, &apperr.Error{
			Status:  http.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: i18n.T(locale, "errors.discover.collectionRefInvalid", nil),
		})
		return
	}
	limit := 20
	if limitPtr != nil {
		limit = int(*limitPtr)
	}
	page := 1
	if pagePtr != nil {
		page = int(*pagePtr)
	}

	descriptors := a.discoverCollections(locale, mediaType, provider)
	var descriptor *discoverCollectionView
	for i := range descriptors {
		if descriptors[i].CollectionRef == collectionRef {
			descriptor = &descriptors[i]
			break
		}
	}
	if descriptor == nil {
		writeAppError(w, r, locale, &apperr.Error{
			Status:  http.StatusNotFound,
			Code:    "RESOURCE_NOT_FOUND",
			Message: i18n.T(locale, "errors.discover.collectionMissing", nil),
		})
		return
	}

	var cards []discoverCard
	currentPage := 1
	totalPages := 1
	totalResults := 0

	if provider == "tmdb" {
		client, derr := a.newDiscoverTMDBClient(ctx, locale)
		if derr != nil {
			writeDiscoverError(w, r, locale, derr)
			return
		}
		genres, derr := client.genreMap(ctx, mediaType)
		if derr != nil {
			writeDiscoverError(w, r, locale, derr)
			return
		}
		if collectionID == "featured-weekly" {
			raw, derr := client.getJSON(ctx, "trending/"+mediaType+"/week", map[string]string{"language": client.language})
			if derr != nil {
				writeDiscoverError(w, r, locale, derr)
				return
			}
			for _, item := range discoverArrayOfMaps(raw["results"]) {
				if card, ok := tmdbCardFromRaw(item, mediaType, genres, client.imageBase); ok {
					if card.BackdropURL != nil && *card.BackdropURL != "" && card.Overview != "" {
						cards = append(cards, card)
					}
				}
			}
			if len(cards) > 6 {
				cards = cards[:6]
			}
			totalResults = len(cards)
		} else {
			spec, found := tmdbDiscoverRowSpec(mediaType, collectionID, client.region, client.timezone)
			if !found {
				writeAppError(w, r, locale, &apperr.Error{
					Status:  http.StatusNotFound,
					Code:    "RESOURCE_NOT_FOUND",
					Message: i18n.T(locale, "errors.discover.collectionMissing", nil),
				})
				return
			}
			params := map[string]string{"language": client.language}
			for k, v := range spec.Params {
				params[k] = v
			}
			requestedPage := 1
			if spec.Paginated {
				requestedPage = page
				params["page"] = strconv.Itoa(requestedPage)
			}
			raw, derr := client.getJSON(ctx, spec.Path, params)
			if derr != nil {
				writeDiscoverError(w, r, locale, derr)
				return
			}
			for _, item := range discoverArrayOfMaps(raw["results"]) {
				if card, ok := tmdbCardFromRaw(item, mediaType, genres, client.imageBase); ok {
					cards = append(cards, card)
				}
			}
			currentPage = discoverPositiveInt(raw["page"], requestedPage)
			totalPages = discoverPositiveInt(raw["total_pages"], 1)
			totalResults = discoverTotalResults(raw["total_results"], len(cards))
		}
	} else {
		if fullLimit, isFull := doubanFullCollectionLimits[collectionID]; isFull && limit > descriptor.DefaultLimit {
			_ = fullLimit
			fullCards, derr := a.doubanFullCollection(ctx, locale, collectionID)
			if derr != nil {
				writeDiscoverError(w, r, locale, derr)
				return
			}
			cards = fullCards
		} else {
			rowCards, derr := a.doubanDiscoverRow(ctx, locale, mediaType, collectionID)
			if derr != nil {
				writeDiscoverError(w, r, locale, derr)
				return
			}
			cards = rowCards
		}
		totalResults = len(cards)
	}

	truncated := len(cards) > limit
	selected := cards
	if truncated {
		selected = cards[:limit]
	}
	if err := a.applyDiscoverProjection(ctx, p, selected); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	titles := make([]discoverTitleView, 0, len(selected))
	for i := range selected {
		titles = append(titles, discoverTitleFromCard(&selected[i], locale, provider))
	}
	writeOK(w, map[string]any{
		"collection":     descriptor,
		"titles":         titles,
		"returned_count": len(selected),
		"truncated":      truncated,
		"page":           currentPage,
		"total_pages":    totalPages,
		"total_results":  totalResults,
		"has_more":       currentPage < totalPages,
	}, "success")
}

// ---------------------------------------------------------------------------
// Filters and filtered discovery
// ---------------------------------------------------------------------------

func (a *App) handleDiscoverFilters(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	mediaType, ok := discoverRequiredEnumQuery(w, r, locale, "media_type", []string{"movie", "tv"}, "Input should be 'movie' or 'tv'")
	if !ok {
		return
	}
	client, derr := a.newDiscoverTMDBClient(ctx, locale)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	genres, derr := client.genreList(ctx, mediaType)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	writeOK(w, map[string]any{"media_type": mediaType, "genres": genres}, "success")
}

func (a *App) handleDiscoverTitles(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	mediaType, ok := discoverRequiredEnumQuery(w, r, locale, "media_type", []string{"movie", "tv"}, "Input should be 'movie' or 'tv'")
	if !ok {
		return
	}
	var genreIDs []int64
	if vals, present := r.URL.Query()["genre_ids"]; present {
		for i, raw := range vals {
			v, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
			if err != nil {
				validationError(w, r, locale, []map[string]any{
					detail("int_parsing", []string{"query", "genre_ids", strconv.Itoa(i)}, "Input should be a valid integer, unable to parse string as an integer", raw),
				})
				return
			}
			genreIDs = append(genreIDs, v)
		}
	}
	var originCountry string
	if raw, present := discoverQueryValue(r, "origin_country"); present {
		n := utf8.RuneCountInString(raw)
		if n < 2 {
			validationError(w, r, locale, []map[string]any{
				detail("string_too_short", []string{"query", "origin_country"}, "String should have at least 2 characters", raw),
			})
			return
		}
		if n > 2 {
			validationError(w, r, locale, []map[string]any{
				detail("string_too_long", []string{"query", "origin_country"}, "String should have at most 2 characters", raw),
			})
			return
		}
		if !discoverOriginCountryPattern.MatchString(raw) {
			validationError(w, r, locale, []map[string]any{
				detail("string_pattern_mismatch", []string{"query", "origin_country"}, "String should match pattern '^[A-Za-z]{2}$'", raw),
			})
			return
		}
		originCountry = strings.ToUpper(raw)
	}
	yearPtr, ok := discoverOptionalIntQuery(w, r, locale, "year", 1874, 2100)
	if !ok {
		return
	}
	ratingPtr, ok := discoverOptionalFloatQuery(w, r, locale, "rating_gte", 0, 10)
	if !ok {
		return
	}
	runtimePtr, ok := discoverOptionalIntQuery(w, r, locale, "runtime_lte", 1, 600)
	if !ok {
		return
	}
	sortValue := "popular"
	if raw, present := discoverQueryValue(r, "sort"); present {
		switch raw {
		case "popular", "rating", "newest", "most-rated":
			sortValue = raw
		default:
			validationError(w, r, locale, []map[string]any{
				detail("enum", []string{"query", "sort"}, "Input should be 'popular', 'rating', 'newest' or 'most-rated'", raw),
			})
			return
		}
	}
	pagePtr, ok := discoverOptionalIntQuery(w, r, locale, "page", 1, 500)
	if !ok {
		return
	}
	page := 1
	if pagePtr != nil {
		page = int(*pagePtr)
	}

	region, err := a.effectiveDiscoverRegion(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	client, derr := a.newDiscoverTMDBClient(ctx, locale)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	client.region = region
	genres, derr := client.genreMap(ctx, mediaType)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	sortBy := "popularity.desc"
	switch sortValue {
	case "rating":
		sortBy = "vote_average.desc"
	case "newest":
		if mediaType == "movie" {
			sortBy = "primary_release_date.desc"
		} else {
			sortBy = "first_air_date.desc"
		}
	case "most-rated":
		sortBy = "vote_count.desc"
	}
	params := map[string]string{
		"language":      client.language,
		"include_adult": "false",
		"sort_by":       sortBy,
		"page":          strconv.Itoa(page),
	}
	if mediaType == "movie" {
		params["include_video"] = "false"
		params["region"] = region
	}
	if len(genreIDs) > 0 {
		parts := make([]string, 0, len(genreIDs))
		for _, id := range genreIDs {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
		params["with_genres"] = strings.Join(parts, "|")
	}
	if originCountry != "" {
		params["with_origin_country"] = originCountry
	}
	if yearPtr != nil {
		if mediaType == "movie" {
			params["primary_release_year"] = strconv.FormatInt(*yearPtr, 10)
		} else {
			params["first_air_date_year"] = strconv.FormatInt(*yearPtr, 10)
		}
	}
	if ratingPtr != nil {
		params["vote_average.gte"] = formatDiscoverFloat(*ratingPtr)
	}
	if runtimePtr != nil {
		params["with_runtime.lte"] = strconv.FormatInt(*runtimePtr, 10)
	}
	if sortValue == "rating" {
		params["vote_count.gte"] = "50"
	}
	raw, derr := client.getJSON(ctx, "discover/"+mediaType, params)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	cards := make([]discoverCard, 0)
	for _, item := range discoverArrayOfMaps(raw["results"]) {
		if card, ok := tmdbCardFromRaw(item, mediaType, genres, client.imageBase); ok {
			cards = append(cards, card)
		}
	}
	resultPage := discoverPositiveInt(raw["page"], page)
	totalPages := discoverPositiveInt(raw["total_pages"], 1)
	totalResults := discoverTotalResults(raw["total_results"], len(cards))
	if err := a.applyDiscoverProjection(ctx, p, cards); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	titles := make([]discoverTitleView, 0, len(cards))
	for i := range cards {
		titles = append(titles, discoverTitleFromCard(&cards[i], locale, ""))
	}
	writeOK(w, map[string]any{
		"media_type":    mediaType,
		"titles":        titles,
		"page":          resultPage,
		"total_pages":   totalPages,
		"total_results": totalResults,
		"has_more":      resultPage < totalPages,
	}, "success")
}

var discoverOriginCountryPattern = regexp.MustCompile(`^[A-Za-z]{2}$`)

// ---------------------------------------------------------------------------
// Title details
// ---------------------------------------------------------------------------

func discoverParseTitleRef(ref string) (provider, mediaType, externalID string, ok bool) {
	parts := strings.Split(ref, ":")
	if len(parts) == 3 && parts[0] == "tmdb" && parts[2] != "" && discoverAllDigits(parts[2]) && (parts[1] == "movie" || parts[1] == "tv") {
		return "tmdb", parts[1], parts[2], true
	}
	if len(parts) == 2 && parts[0] == "douban" && parts[1] != "" {
		return "douban", "", parts[1], true
	}
	return "", "", "", false
}

func discoverAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

var discoverResolvedLogoCache sync.Map

type discoverLogoFlight struct {
	done chan struct{}
	url  string
	err  *discoverErr
}

var (
	discoverLogoFlightsMu sync.Mutex
	discoverLogoFlights   = map[string]*discoverLogoFlight{}
)

// resolveDiscoverTitleLogo 解析并缓存标题 Logo 的 TMDB 原图地址；key 含 TMDB
// 接口/图床地址与语言，测试替身或切换镜像/语言时不会命中旧结果。
func (a *App) resolveDiscoverTitleLogo(ctx context.Context, locale, kind, id string) (string, *discoverErr) {
	client, derr := a.newDiscoverTMDBClient(ctx, locale)
	if derr != nil {
		return "", derr
	}
	primaryLanguage := strings.Split(client.language, "-")[0]
	key := client.baseURL + "|" + client.imageBase + "|" + kind + "|" + id + "|" + primaryLanguage
	if cached, ok := discoverResolvedLogoCache.Load(key); ok {
		return cached.(string), nil
	}
	// 列表预加载与详情页图片会同时请求同一 Logo，合并为一次 TMDB images 查询。
	discoverLogoFlightsMu.Lock()
	if flight, ok := discoverLogoFlights[key]; ok {
		discoverLogoFlightsMu.Unlock()
		select {
		case <-flight.done:
			return flight.url, flight.err
		case <-ctx.Done():
			return "", newDiscoverErr("tmdb_network", "无法连通 TMDB（api.themoviedb.org）。所在网络可能无法直连，请到「设置 → 网络」配置代理或镜像地址，并用连通性测试验证")
		}
	}
	flight := &discoverLogoFlight{done: make(chan struct{})}
	discoverLogoFlights[key] = flight
	discoverLogoFlightsMu.Unlock()

	// 合并请求不跟随首个调用方的取消：预加载请求被中断时，正在等待的详情页仍应拿到结果。
	raw, derr := client.getJSON(context.WithoutCancel(ctx), kind+"/"+id+"/images", map[string]string{
		"include_image_language": primaryLanguage + ",en,null",
	})
	if derr != nil {
		flight.err = derr
	} else {
		logoURL := ""
		if logo := tmdbLogoURL(map[string]any{"images": raw}, client.imageBase, primaryLanguage); logo != nil {
			logoURL = *logo
		}
		discoverResolvedLogoCache.Store(key, logoURL)
		flight.url = logoURL
	}
	close(flight.done)
	discoverLogoFlightsMu.Lock()
	delete(discoverLogoFlights, key)
	discoverLogoFlightsMu.Unlock()
	return flight.url, flight.err
}

func (a *App) handleDiscoverTitleLogo(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	if _, ok := a.requireLogin(w, r, locale); !ok {
		return
	}
	ref := discoverPathParam(r, "title_ref")
	provider, mediaType, externalID, valid := discoverParseTitleRef(ref)
	if !valid || provider != "tmdb" {
		writeAppError(w, r, locale, &apperr.Error{
			Status:  http.StatusNotFound,
			Code:    "RESOURCE_NOT_FOUND",
			Message: "未找到标题 Logo",
		})
		return
	}
	logoURL, derr := a.resolveDiscoverTitleLogo(ctx, locale, mediaType, externalID)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	if logoURL == "" {
		writeAppError(w, r, locale, &apperr.Error{
			Status:  http.StatusNotFound,
			Code:    "RESOURCE_NOT_FOUND",
			Message: "未找到标题 Logo",
		})
		return
	}
	data, contentType, err := a.imageProxyGetOrFetch(ctx, logoURL)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(data)
}

func (a *App) handleDiscoverTitleDetails(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	ref := discoverPathParam(r, "title_ref")
	provider, mediaType, externalID, valid := discoverParseTitleRef(ref)
	if !valid {
		writeAppError(w, r, locale, &apperr.Error{
			Status:  http.StatusBadRequest,
			Code:    "BAD_REQUEST",
			Message: i18n.T(locale, "errors.discover.titleRefInvalid", nil),
		})
		return
	}
	var detail *discoverDetail
	var derr *discoverErr
	if provider == "tmdb" {
		detail, derr = a.tmdbTitleDetail(ctx, locale, mediaType, externalID)
	} else {
		detail, derr = a.doubanTitleDetail(ctx, locale, externalID)
	}
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	if err := a.applyDiscoverDetailProjection(ctx, p, detail); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, discoverDetailViewFrom(detail, locale, provider), "success")
}

// ---------------------------------------------------------------------------
// Person details
// ---------------------------------------------------------------------------

func (a *App) handleDiscoverPersonDetails(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	ctx := r.Context()
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	rawID := discoverPathParam(r, "tmdb_person_id")
	personID, err := strconv.ParseInt(strings.TrimSpace(rawID), 10, 64)
	if err != nil {
		validationError(w, r, locale, []map[string]any{
			detail("int_parsing", []string{"path", "tmdb_person_id"}, "Input should be a valid integer, unable to parse string as an integer", rawID),
		})
		return
	}
	name, avatar, credits, derr := a.tmdbPersonDetail(ctx, locale, personID)
	if derr != nil {
		writeDiscoverError(w, r, locale, derr)
		return
	}
	if err := a.applyDiscoverProjection(ctx, p, credits); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	titles := make([]discoverTitleView, 0, len(credits))
	for i := range credits {
		titles = append(titles, discoverTitleFromCard(&credits[i], locale, ""))
	}
	writeOK(w, map[string]any{
		"tmdb_person_id": personID,
		"name":           name,
		"avatar_url":     avatar,
		"titles":         titles,
	}, "success")
}

// ---------------------------------------------------------------------------
// Inventory projection
// ---------------------------------------------------------------------------

type discoverCardAnchor struct {
	source string
	kind   string
	id     string
}

func discoverAnchorForCard(card *discoverCard) (discoverCardAnchor, bool) {
	if card.Source == "tmdb" {
		id, err := strconv.ParseInt(card.ID, 10, 64)
		if err != nil {
			return discoverCardAnchor{}, false
		}
		return discoverCardAnchor{source: "tmdb", kind: card.Type, id: strconv.FormatInt(id, 10)}, true
	}
	if card.Source == "douban" && card.ID != "" {
		return discoverCardAnchor{source: "douban", kind: card.Type, id: card.ID}, true
	}
	return discoverCardAnchor{}, false
}

func (a *App) applyDiscoverProjection(ctx context.Context, p *auth.Principal, cards []discoverCard) error {
	ptrs := make([]*discoverCard, len(cards))
	for i := range cards {
		ptrs[i] = &cards[i]
	}
	return a.applyDiscoverProjectionPtrs(ctx, p, ptrs)
}

func (a *App) applyDiscoverDetailProjection(ctx context.Context, p *auth.Principal, detail *discoverDetail) error {
	ptrs := []*discoverCard{&detail.Card}
	if detail.Collection != nil {
		for i := range detail.Collection.Items {
			ptrs = append(ptrs, &detail.Collection.Items[i])
		}
	}
	for i := range detail.Related {
		ptrs = append(ptrs, &detail.Related[i])
	}
	if err := a.applyDiscoverProjectionPtrs(ctx, p, ptrs); err != nil {
		return err
	}
	if detail.Card.LibraryStatus == nil {
		detail.LibraryLinks = []discoverLibraryLink{}
		return nil
	}
	visible, err := a.Library.VisibleIDs(ctx, p)
	if err != nil {
		return err
	}
	links, err := a.discoverLibraryLinks(ctx, visible, detail.Card.LibraryStatus.MediaItemID)
	if err != nil {
		return err
	}
	detail.LibraryLinks = links
	return nil
}

func (a *App) applyDiscoverProjectionPtrs(ctx context.Context, p *auth.Principal, cards []*discoverCard) error {
	if len(cards) == 0 {
		return nil
	}
	tmdbAnchors := map[discoverTMDBAnchor]bool{}
	doubanAnchors := map[discoverDoubanAnchor]bool{}
	for _, card := range cards {
		if card == nil {
			continue
		}
		anchor, ok := discoverAnchorForCard(card)
		if !ok {
			continue
		}
		if anchor.source == "tmdb" {
			id, _ := strconv.ParseInt(anchor.id, 10, 64)
			tmdbAnchors[discoverTMDBAnchor{kind: anchor.kind, id: id}] = true
		} else {
			doubanAnchors[discoverDoubanAnchor{kind: anchor.kind, id: anchor.id}] = true
		}
	}
	statuses := map[discoverCardAnchor]discoverLibraryStatus{}
	if len(tmdbAnchors) > 0 || len(doubanAnchors) > 0 {
		visible, err := a.Library.VisibleIDs(ctx, p)
		if err != nil {
			return err
		}
		if len(visible) > 0 {
			statuses, err = a.discoverLibraryStatuses(ctx, visible, tmdbAnchors, doubanAnchors)
			if err != nil {
				return err
			}
		}
	}
	for _, card := range cards {
		if card == nil {
			continue
		}
		anchor, ok := discoverAnchorForCard(card)
		if !ok {
			card.LibraryStatus = nil
			continue
		}
		if status, found := statuses[anchor]; found {
			copyStatus := status
			card.LibraryStatus = &copyStatus
		} else {
			card.LibraryStatus = nil
		}
	}
	return nil
}

type discoverTMDBAnchor struct {
	kind string
	id   int64
}

type discoverDoubanAnchor struct {
	kind string
	id   string
}

func (a *App) discoverLibraryStatuses(
	ctx context.Context,
	visible map[int64]bool,
	tmdbAnchors map[discoverTMDBAnchor]bool,
	doubanAnchors map[discoverDoubanAnchor]bool,
) (map[discoverCardAnchor]discoverLibraryStatus, error) {
	statuses := map[discoverCardAnchor]discoverLibraryStatus{}
	ids := discoverSortedVisibleIDs(visible)
	if len(ids) == 0 || (len(tmdbAnchors) == 0 && len(doubanAnchors) == 0) {
		return statuses, nil
	}
	placeholders := func(n int) string {
		return strings.TrimRight(strings.Repeat("?,", n), ",")
	}
	var conditions []string
	args := make([]any, 0, len(ids)+2*(len(tmdbAnchors)+len(doubanAnchors)))
	for _, id := range ids {
		args = append(args, id)
	}
	visiblePh := placeholders(len(ids))
	if len(tmdbAnchors) > 0 {
		anchors := make([]discoverTMDBAnchor, 0, len(tmdbAnchors))
		for anchor := range tmdbAnchors {
			anchors = append(anchors, anchor)
		}
		sort.Slice(anchors, func(i, j int) bool {
			if anchors[i].kind != anchors[j].kind {
				return anchors[i].kind < anchors[j].kind
			}
			return anchors[i].id < anchors[j].id
		})
		parts := make([]string, 0, len(anchors))
		for _, anchor := range anchors {
			parts = append(parts, "(mi.kind = ? AND mi.tmdb_id = ?)")
			args = append(args, anchor.kind, anchor.id)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	if len(doubanAnchors) > 0 {
		anchors := make([]discoverDoubanAnchor, 0, len(doubanAnchors))
		for anchor := range doubanAnchors {
			anchors = append(anchors, anchor)
		}
		sort.Slice(anchors, func(i, j int) bool {
			if anchors[i].kind != anchors[j].kind {
				return anchors[i].kind < anchors[j].kind
			}
			return anchors[i].id < anchors[j].id
		})
		parts := make([]string, 0, len(anchors))
		for _, anchor := range anchors {
			parts = append(parts, "(mi.kind = ? AND mi.douban_id = ?)")
			args = append(args, anchor.kind, anchor.id)
		}
		conditions = append(conditions, "("+strings.Join(parts, " OR ")+")")
	}
	query := `
SELECT mi.id, mi.kind, mi.tmdb_id, mi.douban_id,
       COUNT(DISTINCT lf.library_id), COUNT(lf.id)
FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
WHERE lf.media_item_id IS NOT NULL
  AND lf.state = 'in_place'
  AND lf.library_id IN (` + visiblePh + `)
  AND (` + strings.Join(conditions, " OR ") + `)
GROUP BY mi.id, mi.kind, mi.tmdb_id, mi.douban_id`
	rows, err := a.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	ambiguous := map[discoverCardAnchor]bool{}
	addStatus := func(anchor discoverCardAnchor, status discoverLibraryStatus) {
		if ambiguous[anchor] {
			return
		}
		existing, found := statuses[anchor]
		if !found {
			statuses[anchor] = status
			return
		}
		if existing.MediaItemID != status.MediaItemID {
			delete(statuses, anchor)
			ambiguous[anchor] = true
		}
	}
	for rows.Next() {
		var (
			mediaItemID           int64
			kind                  string
			tmdbID                sql.NullInt64
			doubanID              sql.NullString
			libraryCount, fileCnt int64
		)
		if err := rows.Scan(&mediaItemID, &kind, &tmdbID, &doubanID, &libraryCount, &fileCnt); err != nil {
			return nil, err
		}
		status := discoverLibraryStatus{
			MediaItemID:  mediaItemID,
			LibraryCount: libraryCount,
			FileCount:    fileCnt,
		}
		if tmdbID.Valid {
			addStatus(discoverCardAnchor{source: "tmdb", kind: kind, id: strconv.FormatInt(tmdbID.Int64, 10)}, status)
		}
		if doubanID.Valid && doubanID.String != "" {
			addStatus(discoverCardAnchor{source: "douban", kind: kind, id: doubanID.String}, status)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return statuses, nil
}

// ---------------------------------------------------------------------------
// Small value helpers
// ---------------------------------------------------------------------------

func discoverStringOf(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case bool:
		if x {
			return "true"
		}
		return "false"
	}
	return ""
}

func discoverIDString(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return strconv.FormatInt(i, 10)
		}
		return x.String()
	}
	return ""
}

func discoverIntValue(v any) (int64, bool) {
	switch x := v.(type) {
	case float64:
		if x == math.Trunc(x) {
			return int64(x), true
		}
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case json.Number:
		if i, err := x.Int64(); err == nil {
			return i, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case string:
		if i, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return i, true
		}
	}
	return 0, false
}

func discoverFloatValue(v any) float64 {
	switch x := v.(type) {
	case float64:
		return x
	case int:
		return float64(x)
	case int64:
		return float64(x)
	case json.Number:
		f, _ := x.Float64()
		return f
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f
	}
	return 0
}

func discoverPositiveInt(v any, fallback int) int {
	if v == nil {
		return fallback
	}
	n, ok := discoverIntValue(v)
	if !ok {
		return fallback
	}
	if n == 0 {
		return fallback
	}
	if n < 1 {
		return 1
	}
	return int(n)
}

func discoverTotalResults(v any, fallback int) int {
	if v == nil {
		return fallback
	}
	n, ok := discoverIntValue(v)
	if !ok {
		return fallback
	}
	if n == 0 {
		return fallback
	}
	if n < 0 {
		return 0
	}
	return int(n)
}

func discoverArrayOfMaps(v any) []map[string]any {
	arr, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

func discoverMapOf(v any) map[string]any {
	if m, ok := v.(map[string]any); ok {
		return m
	}
	return nil
}

func discoverArrayOfStrings(v any) []string {
	arr, ok := v.([]any)
	if !ok {
		if s, ok := v.([]string); ok {
			return append([]string{}, s...)
		}
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, item := range arr {
		if item == nil {
			continue
		}
		s := discoverStringOf(item)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func discoverTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return false
}

func discoverYearFromText(s string) (int, bool) {
	if len(s) < 4 {
		return 0, false
	}
	prefix := s[:4]
	if !discoverAllDigits(prefix) {
		return 0, false
	}
	n, err := strconv.Atoi(prefix)
	if err != nil {
		return 0, false
	}
	return n, true
}

func discoverTimezone() string {
	tz := strings.TrimSpace(os.Getenv("SCHEDULER_TIMEZONE"))
	if tz == "" {
		tz = "Asia/Shanghai"
	}
	if _, err := time.LoadLocation(tz); err != nil {
		return "Asia/Shanghai"
	}
	return tz
}

func discoverTodayIn(tz string) time.Time {
	loc, err := time.LoadLocation(tz)
	if err != nil {
		loc, _ = time.LoadLocation("Asia/Shanghai")
	}
	return time.Now().In(loc)
}

// discoverNetworkOverrides reads mirror URL overrides from network.egress.
func (a *App) discoverNetworkOverrides(ctx context.Context) map[string]any {
	raw, ok, err := a.Store.GetRaw(ctx, "network.egress")
	if err != nil || !ok || strings.TrimSpace(raw) == "" {
		return nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil
	}
	return obj
}

func (a *App) discoverEffectiveTMDBAPIBaseURL(ctx context.Context) string {
	if overrides := a.discoverNetworkOverrides(ctx); overrides != nil {
		if v := strings.TrimSpace(discoverStringOf(overrides["tmdb_api_base_url"])); v != "" {
			return tmdb.NormalizeBaseURL(v, "/3")
		}
	}
	if v := strings.TrimSpace(os.Getenv("TMDB_API_BASE_URL")); v != "" {
		return tmdb.NormalizeBaseURL(v, "/3")
	}
	return tmdb.NormalizeBaseURL(a.Cfg.TMDBAPIBaseURL, "/3")
}

func (a *App) discoverEffectiveTMDBImageBaseURL(ctx context.Context) string {
	if overrides := a.discoverNetworkOverrides(ctx); overrides != nil {
		if v := strings.TrimSpace(discoverStringOf(overrides["tmdb_image_base_url"])); v != "" {
			return tmdb.NormalizeBaseURL(v, "/t/p")
		}
	}
	if v := strings.TrimSpace(os.Getenv("TMDB_IMAGE_BASE_URL")); v != "" {
		return tmdb.NormalizeBaseURL(v, "/t/p")
	}
	return tmdb.NormalizeBaseURL(a.Cfg.TMDBImageBaseURL, "/t/p")
}

func (a *App) discoverEffectiveDoubanBaseURL(ctx context.Context) string {
	if overrides := a.discoverNetworkOverrides(ctx); overrides != nil {
		if v := strings.TrimSpace(discoverStringOf(overrides["douban_api_base_url"])); v != "" {
			return strings.TrimRight(v, "/")
		}
	}
	if v := strings.TrimSpace(os.Getenv("DOUBAN_API_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	if v := strings.TrimSpace(a.Cfg.DoubanAPIBaseURL); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "https://m.douban.com/rexxar/api/v2"
}

// discoverSortedVisibleIDs returns visible library ids sorted for SQL placeholders.
func discoverSortedVisibleIDs(visible map[int64]bool) []int64 {
	ids := make([]int64, 0, len(visible))
	for id, ok := range visible {
		if ok {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

// discoverLibraryLinks queries detail links for one media item within visible libraries.
func (a *App) discoverLibraryLinks(ctx context.Context, visible map[int64]bool, mediaItemID int64) ([]discoverLibraryLink, error) {
	ids := discoverSortedVisibleIDs(visible)
	if len(ids) == 0 {
		return []discoverLibraryLink{}, nil
	}
	ph := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, 0, len(ids)+1)
	args = append(args, mediaItemID)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT l.id, l.name
FROM library_file lf
JOIN library l ON l.id = lf.library_id
WHERE lf.media_item_id = ?
  AND lf.media_item_id IS NOT NULL
  AND lf.state = 'in_place'
  AND lf.library_id IN (`+ph+`)
GROUP BY l.id, l.name, l.sort_order
ORDER BY l.sort_order, l.id`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	links := make([]discoverLibraryLink, 0)
	for rows.Next() {
		var link discoverLibraryLink
		link.MediaItemID = mediaItemID
		if err := rows.Scan(&link.LibraryID, &link.LibraryName); err != nil {
			return nil, err
		}
		links = append(links, link)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return links, nil
}

var _ = sql.ErrNoRows
