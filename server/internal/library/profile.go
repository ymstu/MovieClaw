package library

import (
	"context"
	"math"
	"sort"
	"strconv"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// MediaProfile mirrors movieclaw_media.library.MediaProfile: everything one
// TMDB fetch yields for a single item (identity + display fields + seasons).
type MediaProfile struct {
	Kind                 string
	TMDBID               int64
	IMDBID               *string
	Title                string
	OriginalTitle        string
	EnglishTitle         *string
	TitleTranslations    map[string]string
	OverviewTranslations map[string]string
	Year                 *int
	Aliases              []string
	Status               *string
	PosterPath           *string
	BackdropPath         *string
	LogoPath             *string
	Seasons              []SeasonProfile
	Overview             *string
	Tagline              *string
	Genres               []string
	GenreIDs             []int64
	RuntimeMinutes       *int
	ReleaseDate          *string
	ContentRating        *string
	OriginalLanguage     *string
	OriginCountries      []string
	Studios              []string
	VoteAverage          *float64
	VoteCount            *int
	Directors            []string
	Cast                 []map[string]any
	People               []PersonCredit
	SeriesTMDBID         *int64
	SeriesName           *string
}

// SeasonProfile mirrors SeasonProfile in movieclaw_media/library.py.
type SeasonProfile struct {
	SeasonNumber     int
	Name             string
	AirDate          *string
	EpisodeCount     *int
	Overview         *string
	PosterPath       *string
	PosterCandidates []map[string]any
	Episodes         []EpisodeProfile
}

// EpisodeProfile mirrors EpisodeInfo.
type EpisodeProfile struct {
	EpisodeNumber  int
	Name           string
	AirDate        *string
	Overview       *string
	RuntimeMinutes *int
	VoteAverage    *float64
	StillPath      *string
}

// PersonCredit mirrors PersonCredit (media_item_person rows).
type PersonCredit struct {
	TMDbPersonID int64
	Name         string
	OriginalName *string
	ProfilePath  *string
	Department   string
	Character    *string
	CreditOrder  int
}

const maxCast = 40

var contentLanguages = []string{"zh-CN", "en-US", "de-DE", "es-ES"}

var aliasRegions = map[string]bool{"CN": true, "HK": true, "TW": true, "SG": true, "US": true, "GB": true}
var aliasLanguages = map[string]bool{"zh": true, "en": true}

// ProfileFetchOptions bundles the resolved scrape preferences for one fetch.
type ProfileFetchOptions struct {
	Languages     []string
	ImagePrefs    scrapeconf.ImagePrefs
	CertCountries []string
	FanartEnabled bool
}

func profileFetchOptions(s scrapeconf.ScrapeSetting) ProfileFetchOptions {
	f := scrapeconf.ProfileFetchSettingsFor(s)
	return ProfileFetchOptions{
		Languages: f.Languages, ImagePrefs: f.ImagePrefs,
		CertCountries: f.CertCountries, FanartEnabled: f.FanartEnabled,
	}
}

func translationIndex(data map[string]any) map[string]map[string]any {
	index := map[string]map[string]any{}
	translations, _ := data["translations"].(map[string]any)
	entries, _ := translations["translations"].([]any)
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		lang, _ := entry["iso_639_1"].(string)
		if lang == "" {
			continue
		}
		payload, _ := entry["data"].(map[string]any)
		if payload == nil {
			payload = map[string]any{}
		}
		if region, _ := entry["iso_3166_1"].(string); region != "" {
			key := lang + "-" + region
			if _, exists := index[key]; !exists {
				index[key] = payload
			}
		}
		if _, exists := index[lang]; !exists {
			index[lang] = payload
		}
	}
	return index
}

func translationText(index map[string]map[string]any, tag string, fields ...string) *string {
	payload := index[tag]
	if payload == nil {
		payload = index[strings.Split(tag, "-")[0]]
	}
	if payload == nil {
		return nil
	}
	for _, field := range fields {
		if v, ok := payload[field].(string); ok {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return &trimmed
			}
		}
	}
	return nil
}

// contentTranslations stores the interface-language titles/overviews that
// differ from the primary language (the primary one is the item's own column).
func contentTranslations(index map[string]map[string]any, primary string, originalLanguage *string, originalTitle string, englishTitle *string) (map[string]string, map[string]string) {
	titles := map[string]string{}
	overviews := map[string]string{}
	family := strings.Split(primary, "-")[0]
	orig := ""
	if originalLanguage != nil {
		orig = *originalLanguage
	}
	for _, tag := range contentLanguages {
		lang := strings.Split(tag, "-")[0]
		if lang == family {
			continue
		}
		title := translationText(index, tag, "title", "name")
		if title == nil && (orig == lang || (lang == "zh" && orig == "cn")) {
			value := originalTitle
			title = &value
		}
		if title == nil && lang == "en" {
			title = englishTitle
		}
		if title != nil && *title != "" {
			titles[tag] = *title
		}
		if overview := translationText(index, tag, "overview"); overview != nil && *overview != "" {
			overviews[tag] = *overview
		}
	}
	return titles, overviews
}

func altRegionTitle(data map[string]any, languageTag string) *string {
	parts := strings.SplitN(languageTag, "-", 2)
	if len(parts) < 2 || parts[1] == "" {
		return nil
	}
	region := strings.ToUpper(parts[1])
	alt, _ := data["alternative_titles"].(map[string]any)
	entries, _ := alt["titles"].([]any)
	if len(entries) == 0 {
		entries, _ = alt["results"].([]any)
	}
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if iso, _ := entry["iso_3166_1"].(string); iso != region {
			continue
		}
		if title, _ := entry["title"].(string); strings.TrimSpace(title) != "" {
			value := strings.TrimSpace(title)
			return &value
		}
	}
	return nil
}

func englishTitle(data map[string]any, index map[string]map[string]any) *string {
	if v := translationText(index, "en", "title", "name"); v != nil {
		return v
	}
	for _, tag := range []string{"en-US", "en-GB"} {
		if v := altRegionTitle(data, tag); v != nil {
			return v
		}
	}
	return nil
}

func buildAliases(data map[string]any, title, originalTitle string) []string {
	collected := []string{title, originalTitle}
	alt, _ := data["alternative_titles"].(map[string]any)
	entries, _ := alt["titles"].([]any)
	if len(entries) == 0 {
		entries, _ = alt["results"].([]any)
	}
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if iso, _ := entry["iso_3166_1"].(string); aliasRegions[iso] {
			if t, _ := entry["title"].(string); t != "" {
				collected = append(collected, t)
			}
		}
	}
	translations, _ := data["translations"].(map[string]any)
	tentries, _ := translations["translations"].([]any)
	for _, item := range tentries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if lang, _ := entry["iso_639_1"].(string); !aliasLanguages[lang] {
			continue
		}
		payload, _ := entry["data"].(map[string]any)
		name, _ := payload["title"].(string)
		if name == "" {
			name, _ = payload["name"].(string)
		}
		if name != "" {
			collected = append(collected, name)
		}
	}
	seen := map[string]bool{}
	aliases := []string{}
	for _, text := range collected {
		cleaned := strings.TrimSpace(text)
		if cleaned != "" && !seen[cleaned] {
			seen[cleaned] = true
			aliases = append(aliases, cleaned)
		}
	}
	return aliases
}

func parseYear(isoDate string) *int {
	if len(isoDate) < 4 {
		return nil
	}
	year, err := strconv.Atoi(isoDate[:4])
	if err != nil {
		return nil
	}
	return &year
}

func parseISODate(isoDate string) *string {
	isoDate = strings.TrimSpace(isoDate)
	if len(isoDate) < 10 {
		return nil
	}
	if _, err := strconv.Atoi(isoDate[:4]); err != nil {
		return nil
	}
	return &isoDate
}

func jsonString(data map[string]any, key string) string {
	v, _ := data[key].(string)
	return strings.TrimSpace(v)
}

func jsonInt(data map[string]any, key string) *int {
	switch v := data[key].(type) {
	case float64:
		n := int(v)
		return &n
	case int:
		n := v
		return &n
	}
	return nil
}

func jsonFloat(data map[string]any, key string) *float64 {
	switch v := data[key].(type) {
	case float64:
		return &v
	case int:
		f := float64(v)
		return &f
	}
	return nil
}

func jsonList(data map[string]any, key string) []any {
	v, _ := data[key].([]any)
	return v
}

func jsonMap(data map[string]any, key string) map[string]any {
	v, _ := data[key].(map[string]any)
	return v
}

func parseRuntime(kind string, data map[string]any) *int {
	if kind == "movie" {
		return jsonInt(data, "runtime")
	}
	runtimes := jsonList(data, "episode_run_time")
	if len(runtimes) > 0 {
		if v, ok := runtimes[0].(float64); ok {
			n := int(v)
			return &n
		}
	}
	return nil
}

func parseCertification(kind string, data map[string]any, countries []string) *string {
	type entry struct{ iso, cert string }
	var entries []entry
	if kind == "movie" {
		results := jsonList(jsonMap(data, "release_dates"), "results")
		for _, item := range results {
			country, ok := item.(map[string]any)
			if !ok {
				continue
			}
			for _, rel := range jsonList(country, "release_dates") {
				release, ok := rel.(map[string]any)
				if !ok {
					continue
				}
				if cert := jsonString(release, "certification"); cert != "" {
					entries = append(entries, entry{jsonString(country, "iso_3166_1"), cert})
					break
				}
			}
		}
	} else {
		results := jsonList(jsonMap(data, "content_ratings"), "results")
		for _, item := range results {
			country, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if cert := jsonString(country, "rating"); cert != "" {
				entries = append(entries, entry{jsonString(country, "iso_3166_1"), cert})
			}
		}
	}
	for _, region := range countries {
		for _, e := range entries {
			if e.iso == region {
				cert := e.cert
				return &cert
			}
		}
	}
	if len(entries) > 0 {
		cert := entries[0].cert
		return &cert
	}
	return nil
}

func parseStudios(kind string, data map[string]any) []string {
	key := "production_companies"
	if kind == "tv" {
		key = "networks"
	}
	var out []string
	for _, item := range jsonList(data, key) {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name := jsonString(entry, "name"); name != "" {
			out = append(out, name)
		}
		if len(out) >= 5 {
			break
		}
	}
	return out
}

func parseDirectors(kind string, data map[string]any) []string {
	var names []string
	if kind == "movie" {
		for _, item := range jsonList(jsonMap(data, "credits"), "crew") {
			crew, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if jsonString(crew, "job") == "Director" {
				if name := jsonString(crew, "name"); name != "" {
					names = append(names, name)
				}
			}
		}
	} else {
		for _, item := range jsonList(data, "created_by") {
			person, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if name := jsonString(person, "name"); name != "" {
				names = append(names, name)
			}
		}
	}
	if len(names) > 5 {
		names = names[:5]
	}
	return names
}

// castEntries picks the cast list to display: TV shows use aggregate_credits
// so guest cast that only appears in a few episodes is included, matching the
// TMDB website; movies (and responses without aggregate_credits) use credits.
func castEntries(kind string, data map[string]any) []any {
	if kind == "tv" {
		if cast := jsonList(jsonMap(data, "aggregate_credits"), "cast"); len(cast) > 0 {
			return cast
		}
	}
	return jsonList(jsonMap(data, "credits"), "cast")
}

func castCharacter(entry map[string]any) string {
	if character := strings.TrimSpace(jsonString(entry, "character")); character != "" {
		return character
	}
	names := []string{}
	seen := map[string]bool{}
	for _, item := range jsonList(entry, "roles") {
		role, ok := item.(map[string]any)
		if !ok {
			continue
		}
		character := strings.TrimSpace(jsonString(role, "character"))
		if character == "" || seen[character] {
			continue
		}
		seen[character] = true
		names = append(names, character)
	}
	return strings.Join(names, " / ")
}

func parseCast(kind string, data map[string]any) []map[string]any {
	cast := castEntries(kind, data)
	out := []map[string]any{}
	for _, item := range cast {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		name := jsonString(entry, "name")
		if name == "" {
			continue
		}
		order := 0
		if v := jsonInt(entry, "order"); v != nil {
			order = *v
		}
		out = append(out, map[string]any{
			"name":           name,
			"character":      castCharacter(entry),
			"order":          order,
			"profile_path":   jsonString(entry, "profile_path"),
			"tmdb_person_id": int64(imageInt(entry, "id")),
		})
		if len(out) >= maxCast {
			break
		}
	}
	return out
}

func parsePeople(kind string, data map[string]any) []PersonCredit {
	credits := jsonMap(data, "credits")
	type key struct {
		id         int64
		department string
	}
	people := map[key]*PersonCredit{}
	order := []key{}

	add := func(raw map[string]any, department string, character *string, creditOrder int) {
		personID := imageInt(raw, "id")
		name := strings.TrimSpace(jsonString(raw, "name"))
		if personID <= 0 || name == "" {
			return
		}
		k := key{int64(personID), department}
		existing, ok := people[k]
		if !ok {
			var originalName *string
			if v := jsonString(raw, "original_name"); v != "" {
				originalName = &v
			}
			var profilePath *string
			if v := jsonString(raw, "profile_path"); v != "" {
				profilePath = &v
			}
			people[k] = &PersonCredit{
				TMDbPersonID: int64(personID), Name: name, OriginalName: originalName,
				ProfilePath: profilePath, Department: department,
				Character: character, CreditOrder: creditOrder,
			}
			order = append(order, k)
			return
		}
		if character != nil && *character != "" && !strings.Contains(deref(existing.Character), *character) {
			if existing.Character != nil && *existing.Character != "" {
				merged := *existing.Character + " / " + *character
				existing.Character = &merged
			} else {
				existing.Character = character
			}
		}
		if creditOrder < existing.CreditOrder {
			existing.CreditOrder = creditOrder
		}
	}

	cast := castEntries(kind, data)
	for i, item := range cast {
		if i >= maxCast {
			break
		}
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var character *string
		if v := castCharacter(entry); v != "" {
			character = &v
		}
		creditOrder := 0
		if v := jsonInt(entry, "order"); v != nil {
			creditOrder = *v
		}
		add(entry, "cast", character, creditOrder)
	}
	if kind == "movie" {
		for i, item := range jsonList(credits, "crew") {
			if i > 200 {
				break
			}
			entry, ok := item.(map[string]any)
			if !ok || jsonString(entry, "job") != "Director" {
				continue
			}
			add(entry, "director", nil, 0)
		}
	} else {
		for i, item := range jsonList(data, "created_by") {
			if i >= 5 {
				break
			}
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			add(entry, "director", nil, i)
		}
	}
	out := make([]PersonCredit, 0, len(order))
	for _, k := range order {
		out = append(out, *people[k])
	}
	return out
}

func fetchSeason(ctx context.Context, client *tmdb.Client, tmdbID int64, seasonNumber int, language string, imageLanguages string) (SeasonProfile, error) {
	params := map[string]string{"language": language}
	if imageLanguages != "" {
		params["append_to_response"] = "images"
		params["include_image_language"] = imageLanguages
	}
	data, err := client.GetJSON(ctx, "tv/"+strconv.FormatInt(tmdbID, 10)+"/season/"+strconv.Itoa(seasonNumber), params)
	if err != nil {
		return SeasonProfile{}, err
	}
	season := SeasonProfile{
		SeasonNumber: seasonNumber,
		Name:         jsonString(data, "name"),
		AirDate:      parseISODate(jsonString(data, "air_date")),
		Overview:     nonEmptyPtr(strings.TrimSpace(jsonString(data, "overview"))),
		PosterPath:   nonEmptyPtr(jsonString(data, "poster_path")),
	}
	for _, item := range jsonList(data, "episodes") {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		number := jsonInt(entry, "episode_number")
		if number == nil {
			continue
		}
		episode := EpisodeProfile{
			EpisodeNumber:  *number,
			Name:           jsonString(entry, "name"),
			AirDate:        nonEmptyPtr(jsonString(entry, "air_date")),
			Overview:       nonEmptyPtr(strings.TrimSpace(jsonString(entry, "overview"))),
			RuntimeMinutes: jsonInt(entry, "runtime"),
			VoteAverage:    jsonFloat(entry, "vote_average"),
			StillPath:      nonEmptyPtr(jsonString(entry, "still_path")),
		}
		season.Episodes = append(season.Episodes, episode)
	}
	if len(season.Episodes) > 0 {
		count := len(season.Episodes)
		season.EpisodeCount = &count
	} else if count := jsonInt(data, "episode_count"); count != nil {
		season.EpisodeCount = count
	}
	season.PosterCandidates = imageList(imagesOf(data), "posters")
	return season, nil
}

func nonEmptyPtr(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return &v
}

func episodePlaceholder(name string) bool {
	cleaned := strings.TrimSpace(name)
	if cleaned == "" {
		return true
	}
	lower := strings.ToLower(cleaned)
	if strings.HasPrefix(lower, "episode ") {
		if _, err := strconv.Atoi(strings.TrimSpace(lower[len("episode "):])); err == nil {
			return true
		}
	}
	trimmed := strings.TrimPrefix(cleaned, "第")
	trimmed = strings.TrimSuffix(trimmed, "集")
	trimmed = strings.TrimSuffix(trimmed, "话")
	trimmed = strings.TrimSuffix(trimmed, "話")
	trimmed = strings.TrimSpace(trimmed)
	if trimmed != cleaned {
		if _, err := strconv.Atoi(trimmed); err == nil {
			return true
		}
	}
	return false
}

func seasonTextPoor(season SeasonProfile) bool {
	if len(season.Episodes) == 0 {
		return false
	}
	placeholders := 0
	for _, episode := range season.Episodes {
		if episodePlaceholder(episode.Name) {
			placeholders++
		}
	}
	threshold := int(math.Ceil(float64(len(season.Episodes)) * 0.6))
	if threshold < 1 {
		threshold = 1
	}
	return placeholders >= threshold
}

// ensureOriginalLanguageImages refetches the image list when the preferences
// include the item's original language that the detail request missed.
func ensureOriginalLanguageImages(ctx context.Context, client *tmdb.Client, kind string, tmdbID int64, data map[string]any, prefs scrapeconf.ImagePrefs, requested string) {
	wantsOrig := false
	for _, tok := range append(append([]string{}, prefs.PosterLangs...), prefs.BackdropLangs...) {
		if tok == "orig" {
			wantsOrig = true
			break
		}
	}
	if !wantsOrig {
		return
	}
	orig := strings.TrimSpace(jsonString(data, "original_language"))
	if orig == "" {
		return
	}
	for _, existing := range strings.Split(requested, ",") {
		if existing == orig {
			return
		}
	}
	extra, err := client.GetJSON(ctx, kind+"/"+strconv.FormatInt(tmdbID, 10)+"/images", map[string]string{"include_image_language": orig})
	if err != nil {
		return
	}
	images := imagesOf(data)
	if images == nil {
		images = map[string]any{}
		data["images"] = images
	}
	for _, key := range []string{"posters", "backdrops"} {
		merged := imageList(images, key)
		known := map[string]bool{}
		for _, image := range merged {
			known[imageString(image, "file_path")] = true
		}
		for _, image := range imageList(extra, key) {
			if !known[imageString(image, "file_path")] {
				merged = append(merged, image)
			}
		}
		asAny := make([]any, len(merged))
		for i, image := range merged {
			asAny[i] = image
		}
		images[key] = asAny
	}
}

// FetchProfile pulls one item's full TMDB profile the same way
// movieclaw_media.library.fetch_media_profile does.
func FetchProfile(ctx context.Context, client *tmdb.Client, kind string, tmdbID int64, opts ProfileFetchOptions) (*MediaProfile, error) {
	languages := opts.Languages
	if len(languages) == 0 {
		languages = []string{"zh-CN"}
	}
	primary := languages[0]
	prefs := opts.ImagePrefs
	ratingAppend := "content_ratings"
	if kind == "movie" {
		ratingAppend = "release_dates"
	}
	imageLanguages := scrapeconf.ImageLanguageParam(prefs, primary)
	appendTo := "alternative_titles,translations,external_ids,credits,images," + ratingAppend
	if kind == "tv" {
		appendTo += ",aggregate_credits"
	}
	data, err := client.GetJSON(ctx, kind+"/"+strconv.FormatInt(tmdbID, 10), map[string]string{
		"language":               primary,
		"append_to_response":     appendTo,
		"include_image_language": imageLanguages,
	})
	if err != nil {
		return nil, err
	}
	ensureOriginalLanguageImages(ctx, client, kind, tmdbID, data, prefs, imageLanguages)

	title := jsonString(data, "title")
	if title == "" {
		title = jsonString(data, "name")
	}
	originalTitle := jsonString(data, "original_title")
	if originalTitle == "" {
		originalTitle = jsonString(data, "original_name")
	}
	if originalTitle == "" {
		originalTitle = title
	}
	releaseDate := jsonString(data, "release_date")
	if releaseDate == "" {
		releaseDate = jsonString(data, "first_air_date")
	}
	index := translationIndex(data)
	var originalLanguage *string
	if v := jsonString(data, "original_language"); v != "" {
		originalLanguage = &v
	}
	primaryIsOriginal := originalLanguage != nil && *originalLanguage == strings.Split(primary, "-")[0]
	if !primaryIsOriginal && title == originalTitle && translationText(index, primary, "title", "name") == nil {
		fallback := altRegionTitle(data, primary)
		for _, lang := range languages[1:] {
			if fallback != nil {
				break
			}
			fallback = translationText(index, lang, "title", "name")
		}
		if fallback != nil {
			title = *fallback
		}
	}

	profile := &MediaProfile{
		Kind: kind, TMDBID: tmdbID, Title: title, OriginalTitle: originalTitle,
		Year: parseYear(releaseDate), ReleaseDate: parseISODate(releaseDate),
		Status:           nonEmptyPtr(jsonString(data, "status")),
		OriginalLanguage: originalLanguage,
		Overview:         nonEmptyPtr(strings.TrimSpace(jsonString(data, "overview"))),
		Tagline:          nonEmptyPtr(strings.TrimSpace(jsonString(data, "tagline"))),
		GenreIDs:         genreIDs(data),
		RuntimeMinutes:   parseRuntime(kind, data),
		ContentRating:    parseCertification(kind, data, opts.CertCountries),
		OriginCountries:  originCountries(data),
		Studios:          parseStudios(kind, data),
		Directors:        parseDirectors(kind, data),
		Cast:             parseCast(kind, data),
		People:           parsePeople(kind, data),
	}
	if v := jsonMap(data, "external_ids"); v != nil {
		profile.IMDBID = nonEmptyPtr(jsonString(v, "imdb_id"))
	}
	for _, item := range jsonList(data, "genres") {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name := jsonString(entry, "name"); name != "" {
			profile.Genres = append(profile.Genres, name)
		}
	}
	if v := jsonFloat(data, "vote_average"); v != nil && *v != 0 {
		rounded := math.Round(*v*10) / 10
		profile.VoteAverage = &rounded
	}
	if v := jsonInt(data, "vote_count"); v != nil && *v != 0 {
		profile.VoteCount = v
	}
	if collection := jsonMap(data, "belongs_to_collection"); collection != nil {
		if id := imageInt(collection, "id"); id > 0 {
			value := int64(id)
			profile.SeriesTMDBID = &value
		}
		profile.SeriesName = nonEmptyPtr(jsonString(collection, "name"))
	}

	if kind == "tv" {
		numbers := []int{}
		for _, item := range jsonList(data, "seasons") {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if number := jsonInt(entry, "season_number"); number != nil {
				numbers = append(numbers, *number)
			}
		}
		seasonImages := ""
		if opts.FanartEnabled {
			seasonImages = imageLanguages
		}
		for _, number := range numbers {
			season, err := fetchSeason(ctx, client, tmdbID, number, primary, seasonImages)
			if err != nil {
				return nil, err
			}
			profile.Seasons = append(profile.Seasons, season)
		}
		sortProfileSeasons(profile.Seasons)
		if len(languages) > 1 {
			fillPoorSeasons(ctx, client, tmdbID, profile.Seasons, languages[1])
		}
	}

	if profile.Overview == nil || profile.Tagline == nil {
		for _, lang := range languages[1:] {
			if profile.Overview != nil && profile.Tagline != nil {
				break
			}
			if profile.Overview == nil {
				profile.Overview = translationText(index, lang, "overview")
			}
			if profile.Tagline == nil {
				profile.Tagline = translationText(index, lang, "tagline")
			}
		}
	}

	posterLangs := resolveImageLangTokens(prefs.PosterLangs, primary, deref(originalLanguage))
	backdropLangs := resolveImageLangTokens(prefs.BackdropLangs, primary, deref(originalLanguage))
	designatedPoster := nonEmptyPtr(jsonString(data, "poster_path"))
	designatedBackdrop := nonEmptyPtr(jsonString(data, "backdrop_path"))
	if prefs.PosterMode == "language" {
		// Explicit language priority wins, but an empty candidate pool still
		// falls back to TMDB's designated poster (movieclaw_media/library.py).
		if picked := pickPoster(data, posterLangs, prefs.PosterMinWidth, prefs.PosterSources); picked != nil {
			profile.PosterPath = picked
		} else {
			profile.PosterPath = designatedPoster
		}
	} else {
		if designatedPoster != nil {
			profile.PosterPath = designatedPoster
		} else {
			profile.PosterPath = pickPoster(data, posterLangs, prefs.PosterMinWidth, prefs.PosterSources)
		}
	}
	if picked := pickBackdrop(data, backdropLangs, prefs.BackdropMinWidth, prefs.BackdropSources); picked != nil {
		profile.BackdropPath = picked
	} else {
		profile.BackdropPath = designatedBackdrop
	}
	profile.LogoPath = pickLogo(data, primary, originalLanguage, prefs.LogoLangs, nil, prefs.LogoSources)
	profile.EnglishTitle = englishTitle(data, index)
	profile.Aliases = buildAliases(data, profile.Title, profile.OriginalTitle)
	profile.TitleTranslations, profile.OverviewTranslations = contentTranslations(index, primary, originalLanguage, profile.OriginalTitle, profile.EnglishTitle)
	return profile, nil
}

// fillPoorSeasons refetches seasons whose primary-language text is mostly
// placeholders and merges the fallback language's episode text in place.
func fillPoorSeasons(ctx context.Context, client *tmdb.Client, tmdbID int64, seasons []SeasonProfile, fallbackLanguage string) {
	for i := range seasons {
		if !seasonTextPoor(seasons[i]) {
			continue
		}
		fallback, err := fetchSeason(ctx, client, tmdbID, seasons[i].SeasonNumber, fallbackLanguage, "")
		if err != nil {
			continue
		}
		byNumber := map[int]EpisodeProfile{}
		for _, episode := range fallback.Episodes {
			byNumber[episode.EpisodeNumber] = episode
		}
		for j := range seasons[i].Episodes {
			other, ok := byNumber[seasons[i].Episodes[j].EpisodeNumber]
			if !ok {
				continue
			}
			if episodePlaceholder(seasons[i].Episodes[j].Name) && !episodePlaceholder(other.Name) {
				seasons[i].Episodes[j].Name = other.Name
			}
			if seasons[i].Episodes[j].Overview == nil && other.Overview != nil {
				seasons[i].Episodes[j].Overview = other.Overview
			}
		}
		if seasons[i].Overview == nil && fallback.Overview != nil {
			seasons[i].Overview = fallback.Overview
		}
	}
}

func genreIDs(data map[string]any) []int64 {
	var ids []int64
	for _, item := range jsonList(data, "genres") {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if id := imageInt(entry, "id"); id > 0 {
			ids = append(ids, int64(id))
		}
	}
	return ids
}

func originCountries(data map[string]any) []string {
	var out []string
	for _, item := range jsonList(data, "origin_country") {
		if code, ok := item.(string); ok && code != "" {
			out = append(out, code)
		}
	}
	if len(out) == 0 {
		for _, item := range jsonList(data, "production_countries") {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if code := jsonString(entry, "iso_3166_1"); code != "" {
				out = append(out, code)
			}
		}
	}
	return out
}

// sortProfileSeasons keeps season order stable for deterministic writes.
func sortProfileSeasons(seasons []SeasonProfile) {
	sort.SliceStable(seasons, func(i, j int) bool { return seasons[i].SeasonNumber < seasons[j].SeasonNumber })
}
