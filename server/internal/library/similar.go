package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"math"
	"sort"
	"strconv"
	"strings"
)

const (
	similarTopCast       = 10
	similarLeadCast      = 3
	similarAnimation     = 16
	similarDocumentary   = 99
	similarWSeries       = 4.0
	similarWDirector     = 2.5
	similarWLeadPair     = 2.5
	similarMaxLeadPairs  = 2
	similarWLeadSupport  = 0.8
	similarWSupportPair  = 0.3
	similarMaxOtherCast  = 3
	similarWGenre        = 3.0
	similarWCountry      = 0.8
	similarWLanguage     = 0.4
	similarWStudio       = 1.5
	similarWYear         = 0.6
	similarYearSpan      = 20
	similarWSameAudience = 0.5
	similarWFamilyAdult  = -2.0
	similarShortEpisode  = 35
	similarWSameFormat   = 0.3
	similarWOtherFormat  = -1.0
)

// SimilarProfile is one item's features for similarity scoring.
type SimilarProfile struct {
	Genres         map[int]bool
	Countries      map[string]bool
	Language       *string
	Studios        map[string]bool
	SeriesKey      *string
	Year           *int
	Directors      map[int64]bool
	Cast           map[int64]bool
	Leads          map[int64]bool
	Audience       *int
	EpisodeMinutes *int
}

// SimilarMatch is a ranked similar item and the library whose ledger row lands it.
type SimilarMatch struct {
	ItemID    int64
	LibraryID int64
}

// AudienceOf maps a content rating to 0 family (<=8), 1 teen (9-14), 2 adult (15+).
func AudienceOf(raw *string) *int {
	age := RatingAge(raw)
	if age == nil {
		return nil
	}
	var audience int
	switch {
	case *age <= 8:
		audience = 0
	case *age <= 14:
		audience = 1
	default:
		audience = 2
	}
	return &audience
}

func similarBoundary(genres map[int]bool) [3]bool {
	return [3]bool{
		genres[similarAnimation],
		genres[similarDocumentary],
		genres[10763] || genres[10764] || genres[10767],
	}
}

func similarCastScore(target, other SimilarProfile) float64 {
	leadPairs := 0
	for person := range target.Leads {
		if other.Leads[person] {
			leadPairs++
		}
	}
	if leadPairs > similarMaxLeadPairs {
		leadPairs = similarMaxLeadPairs
	}
	score := similarWLeadPair * float64(leadPairs)
	others := make([]float64, 0)
	for person := range target.Cast {
		if !other.Cast[person] {
			continue
		}
		if target.Leads[person] && other.Leads[person] {
			continue
		}
		if target.Leads[person] || other.Leads[person] {
			others = append(others, similarWLeadSupport)
		} else {
			others = append(others, similarWSupportPair)
		}
	}
	sort.Slice(others, func(i, j int) bool { return others[i] > others[j] })
	if len(others) > similarMaxOtherCast {
		others = others[:similarMaxOtherCast]
	}
	for _, v := range others {
		score += v
	}
	return score
}

func similarStudioScore(target, other SimilarProfile, idf map[string]float64, idfMax float64) float64 {
	if idfMax <= 0 {
		return 0
	}
	found := false
	maxVal := 0.0
	for studio := range target.Studios {
		if !other.Studios[studio] {
			continue
		}
		val := idf[studio]
		if !found || val > maxVal {
			maxVal = val
			found = true
		}
	}
	if !found {
		return 0
	}
	return similarWStudio * maxVal / idfMax
}

func similarIDFJaccard(a, b map[int]bool, idf map[int]float64) float64 {
	union := make(map[int]bool, len(a)+len(b))
	for x := range a {
		union[x] = true
	}
	for x := range b {
		union[x] = true
	}
	if len(union) == 0 {
		return 0
	}
	total := 0.0
	for x := range union {
		total += idf[x]
	}
	if total == 0 {
		return 0
	}
	inter := 0.0
	for x := range a {
		if b[x] {
			inter += idf[x]
		}
	}
	return inter / total
}

// RankSimilar scores candidates against target and returns up to limit item ids.
func RankSimilar(target SimilarProfile, candidates map[int64]SimilarProfile, limit int, excludeSeries bool) []int64 {
	if len(candidates) == 0 || limit <= 0 {
		return []int64{}
	}
	profiles := make([]SimilarProfile, 0, len(candidates)+1)
	profiles = append(profiles, target)
	for _, p := range candidates {
		profiles = append(profiles, p)
	}
	n := len(profiles)
	genreCounts := map[int]int{}
	studioCounts := map[string]int{}
	for _, p := range profiles {
		for g := range p.Genres {
			genreCounts[g]++
		}
		for s := range p.Studios {
			studioCounts[s]++
		}
	}
	genreIDF := make(map[int]float64, len(genreCounts))
	for g, df := range genreCounts {
		genreIDF[g] = math.Log(1 + float64(n)/float64(df))
	}
	studioIDF := make(map[string]float64, len(studioCounts))
	for s, df := range studioCounts {
		studioIDF[s] = math.Log(1 + float64(n)/float64(df))
	}
	studioIDFMax := math.Log(1 + float64(len(candidates)) + 1)
	boundary := similarBoundary(target.Genres)

	type scored struct {
		negScore float64
		gap      int
		itemID   int64
	}
	ranked := make([]scored, 0, len(candidates))
	for itemID, other := range candidates {
		if similarBoundary(other.Genres) != boundary {
			continue
		}
		sameSeries := target.SeriesKey != nil && *target.SeriesKey != "" &&
			other.SeriesKey != nil && *other.SeriesKey == *target.SeriesKey
		if sameSeries && excludeSeries {
			continue
		}
		directors := 0
		for person := range target.Directors {
			if other.Directors[person] {
				directors++
			}
		}
		sharesCast := false
		for person := range target.Cast {
			if other.Cast[person] {
				sharesCast = true
				break
			}
		}
		genre := similarIDFJaccard(target.Genres, other.Genres, genreIDF)
		if !(sameSeries || directors > 0 || sharesCast || genre != 0) {
			continue
		}
		locale := 0.0
		for country := range target.Countries {
			if other.Countries[country] {
				locale += similarWCountry
				break
			}
		}
		if target.Language != nil && other.Language != nil && *target.Language == *other.Language {
			locale += similarWLanguage
		}
		sameSeriesValue := 0.0
		if sameSeries {
			sameSeriesValue = 1
		}
		score := similarWSeries*sameSeriesValue +
			similarWDirector*float64(directors) +
			similarCastScore(target, other) +
			similarWGenre*genre +
			locale*genre +
			similarStudioScore(target, other, studioIDF, studioIDFMax)
		if target.Audience != nil && other.Audience != nil {
			spread := *target.Audience - *other.Audience
			if spread < 0 {
				spread = -spread
			}
			switch spread {
			case 0:
				score += similarWSameAudience
			case 2:
				score += similarWFamilyAdult
			}
		}
		if target.EpisodeMinutes != nil && *target.EpisodeMinutes != 0 &&
			other.EpisodeMinutes != nil && *other.EpisodeMinutes != 0 {
			sameFormat := (*target.EpisodeMinutes <= similarShortEpisode) ==
				(*other.EpisodeMinutes <= similarShortEpisode)
			if sameFormat {
				score += similarWSameFormat
			} else {
				score += similarWOtherFormat
			}
		}
		gap := similarYearSpan
		if target.Year != nil && other.Year != nil {
			gap = *target.Year - *other.Year
			if gap < 0 {
				gap = -gap
			}
		}
		score += similarWYear * math.Max(0.0, 1-float64(gap)/float64(similarYearSpan))
		ranked = append(ranked, scored{negScore: -score, gap: gap, itemID: itemID})
	}
	sort.Slice(ranked, func(i, j int) bool {
		if ranked[i].negScore != ranked[j].negScore {
			return ranked[i].negScore < ranked[j].negScore
		}
		if ranked[i].gap != ranked[j].gap {
			return ranked[i].gap < ranked[j].gap
		}
		return ranked[i].itemID < ranked[j].itemID
	})
	if limit > len(ranked) {
		limit = len(ranked)
	}
	out := make([]int64, 0, limit)
	for i := 0; i < limit; i++ {
		out = append(out, ranked[i].itemID)
	}
	return out
}

func similarPlaceholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func parseGenreIDs(raw string) map[int]bool {
	out := map[int]bool{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var arr []any
	if err := dec.Decode(&arr); err != nil {
		return out
	}
	for _, v := range arr {
		var s string
		switch x := v.(type) {
		case json.Number:
			s = x.String()
		case string:
			s = x
		default:
			continue
		}
		if s == "" {
			continue
		}
		digits := strings.TrimLeft(s, "-")
		if digits == "" {
			continue
		}
		valid := true
		for _, r := range digits {
			if r < '0' || r > '9' {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		n, err := strconv.Atoi(s)
		if err != nil {
			continue
		}
		out[n] = true
	}
	return out
}

func parseStringSet(raw string) map[string]bool {
	out := map[string]bool{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	var arr []any
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return out
	}
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out[s] = true
		}
	}
	return out
}

// SimilarItemIDs finds and ranks items similar to itemID inside libraryIDs.
func (s *Service) SimilarItemIDs(
	ctx context.Context,
	itemID int64,
	itemKind string,
	libraryIDs map[int64]bool,
	contentLimit *ContentLimit,
	limit int,
	excludeSeries bool,
) ([]SimilarMatch, error) {
	if len(libraryIDs) == 0 || limit <= 0 {
		return nil, nil
	}
	libIDs := keysOf(libraryIDs)
	libPh := similarPlaceholders(len(libIDs))
	args := make([]any, 0, len(libIDs)+2)
	for _, id := range libIDs {
		args = append(args, id)
	}
	args = append(args, itemID, itemKind)
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT mi.id
FROM media_item mi
JOIN library_file lf ON lf.media_item_id = mi.id
WHERE lf.library_id IN (`+libPh+`)
  AND lf.media_item_id IS NOT NULL
  AND lf.state != 'trashed'
  AND lf.unidentified_code IS NULL
  AND lf.media_item_id != ?
  AND mi.kind = ?`, args...)
	if err != nil {
		return nil, err
	}
	var candidateIDs []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidateIDs = append(candidateIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(candidateIDs) == 0 {
		return nil, nil
	}
	sort.Slice(candidateIDs, func(i, j int) bool { return candidateIDs[i] < candidateIDs[j] })

	metaArgs := make([]any, 0, len(candidateIDs)+1)
	metaArgs = append(metaArgs, itemID)
	for _, id := range candidateIDs {
		metaArgs = append(metaArgs, id)
	}
	metaRows, err := s.DB.SQL.QueryContext(ctx, `
SELECT mm.media_item_id, mm.genre_ids, mm.origin_countries, mm.original_language,
       mm.studios, mm.series_key, mm.content_rating, mm.runtime_minutes, mi.year
FROM media_metadata mm
JOIN media_item mi ON mi.id = mm.media_item_id
WHERE mm.media_item_id = ? OR mm.media_item_id IN (`+similarPlaceholders(len(candidateIDs))+`)`, metaArgs...)
	if err != nil {
		return nil, err
	}
	profiles := map[int64]SimilarProfile{}
	ratings := map[int64]*string{}
	for metaRows.Next() {
		var id int64
		var genreRaw, countriesRaw, studiosRaw sql.NullString
		var lang, series, rating sql.NullString
		var runtime, year sql.NullInt64
		if err := metaRows.Scan(&id, &genreRaw, &countriesRaw, &lang, &studiosRaw, &series, &rating, &runtime, &year); err != nil {
			_ = metaRows.Close()
			return nil, err
		}
		var langPtr, seriesPtr, ratingPtr *string
		if lang.Valid {
			v := lang.String
			langPtr = &v
		}
		if series.Valid {
			v := series.String
			seriesPtr = &v
		}
		if rating.Valid {
			v := rating.String
			ratingPtr = &v
		}
		var episodeMinutes *int
		if itemKind == "tv" && runtime.Valid {
			v := int(runtime.Int64)
			episodeMinutes = &v
		}
		var itemYear *int
		if year.Valid {
			v := int(year.Int64)
			itemYear = &v
		}
		profiles[id] = SimilarProfile{
			Genres:         parseGenreIDs(genreRaw.String),
			Countries:      parseStringSet(countriesRaw.String),
			Language:       langPtr,
			Studios:        parseStringSet(studiosRaw.String),
			SeriesKey:      seriesPtr,
			Year:           itemYear,
			Audience:       AudienceOf(ratingPtr),
			EpisodeMinutes: episodeMinutes,
		}
		ratings[id] = ratingPtr
	}
	if err := metaRows.Err(); err != nil {
		_ = metaRows.Close()
		return nil, err
	}
	_ = metaRows.Close()

	target, ok := profiles[itemID]
	if !ok {
		return nil, nil
	}
	delete(profiles, itemID)
	if contentLimit != nil && !contentLimit.Unrestricted() {
		maxAge := 0
		if contentLimit.MaxAge != nil {
			maxAge = *contentLimit.MaxAge
		}
		allowed := RatingsAtOrBelow(maxAge)
		for id := range profiles {
			r := ratings[id]
			if r == nil {
				if !contentLimit.AllowUnrated {
					delete(profiles, id)
				}
				continue
			}
			if !allowed[*r] {
				delete(profiles, id)
			}
		}
	}
	if len(profiles) == 0 {
		return nil, nil
	}

	targetDirectors := map[int64]bool{}
	targetCast := map[int64]bool{}
	targetLeads := map[int64]bool{}
	linkRows, err := s.DB.SQL.QueryContext(ctx, `
SELECT person_id, department, credit_order FROM media_item_person WHERE media_item_id = ?`, itemID)
	if err != nil {
		return nil, err
	}
	for linkRows.Next() {
		var personID int64
		var department string
		var order int
		if err := linkRows.Scan(&personID, &department, &order); err != nil {
			_ = linkRows.Close()
			return nil, err
		}
		if department == "director" {
			targetDirectors[personID] = true
		}
		if department == "cast" {
			if order < similarTopCast {
				targetCast[personID] = true
			}
			if order < similarLeadCast {
				targetLeads[personID] = true
			}
		}
	}
	if err := linkRows.Err(); err != nil {
		_ = linkRows.Close()
		return nil, err
	}
	_ = linkRows.Close()
	target.Directors = targetDirectors
	target.Cast = targetCast
	target.Leads = targetLeads

	sharedPersons := map[int64]bool{}
	for person := range targetDirectors {
		sharedPersons[person] = true
	}
	for person := range targetCast {
		sharedPersons[person] = true
	}
	if len(sharedPersons) > 0 {
		personIDs := keysOf(sharedPersons)
		profileIDs := make([]int64, 0, len(profiles))
		for id := range profiles {
			profileIDs = append(profileIDs, id)
		}
		sort.Slice(profileIDs, func(i, j int) bool { return profileIDs[i] < profileIDs[j] })
		sharedArgs := make([]any, 0, len(personIDs)+len(profileIDs))
		for _, id := range personIDs {
			sharedArgs = append(sharedArgs, id)
		}
		for _, id := range profileIDs {
			sharedArgs = append(sharedArgs, id)
		}
		sharedRows, err := s.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, person_id, department, credit_order
FROM media_item_person
WHERE person_id IN (`+similarPlaceholders(len(personIDs))+`)
  AND media_item_id IN (`+similarPlaceholders(len(profileIDs))+`)`, sharedArgs...)
		if err != nil {
			return nil, err
		}
		type sharedPeople struct {
			directors map[int64]bool
			cast      map[int64]bool
			leads     map[int64]bool
		}
		shared := map[int64]*sharedPeople{}
		for sharedRows.Next() {
			var sharedItemID, personID int64
			var department string
			var order int
			if err := sharedRows.Scan(&sharedItemID, &personID, &department, &order); err != nil {
				_ = sharedRows.Close()
				return nil, err
			}
			entry := shared[sharedItemID]
			if entry == nil {
				entry = &sharedPeople{
					directors: map[int64]bool{},
					cast:      map[int64]bool{},
					leads:     map[int64]bool{},
				}
				shared[sharedItemID] = entry
			}
			if department == "director" {
				entry.directors[personID] = true
			} else if order < similarTopCast {
				entry.cast[personID] = true
				if order < similarLeadCast {
					entry.leads[personID] = true
				}
			}
		}
		if err := sharedRows.Err(); err != nil {
			_ = sharedRows.Close()
			return nil, err
		}
		_ = sharedRows.Close()
		for id, entry := range shared {
			profile, ok := profiles[id]
			if !ok {
				continue
			}
			profile.Directors = entry.directors
			profile.Cast = entry.cast
			profile.Leads = entry.leads
			profiles[id] = profile
		}
	}

	ranked := RankSimilar(target, profiles, limit, excludeSeries)
	if len(ranked) == 0 {
		return nil, nil
	}
	landingArgs := make([]any, 0, len(ranked)+len(libIDs))
	for _, id := range ranked {
		landingArgs = append(landingArgs, id)
	}
	for _, id := range libIDs {
		landingArgs = append(landingArgs, id)
	}
	landingRows, err := s.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, library_id FROM library_file
WHERE media_item_id IN (`+similarPlaceholders(len(ranked))+`)
  AND library_id IN (`+libPh+`)
ORDER BY id`, landingArgs...)
	if err != nil {
		return nil, err
	}
	landing := map[int64]int64{}
	for landingRows.Next() {
		var rankedID, libID int64
		if err := landingRows.Scan(&rankedID, &libID); err != nil {
			_ = landingRows.Close()
			return nil, err
		}
		if _, seen := landing[rankedID]; !seen {
			landing[rankedID] = libID
		}
	}
	if err := landingRows.Err(); err != nil {
		_ = landingRows.Close()
		return nil, err
	}
	_ = landingRows.Close()
	matches := make([]SimilarMatch, 0, len(ranked))
	for _, id := range ranked {
		if libID, ok := landing[id]; ok {
			matches = append(matches, SimilarMatch{ItemID: id, LibraryID: libID})
		}
	}
	return matches, nil
}
