package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
)

// dbExecutor is the shared subset of *sql.DB / *sql.Tx used by the item
// persistence helpers, so the scan (one transaction per file) and the refresh
// pipeline (autocommit) share the same write path.
type dbExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func jsonText(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func nilIfEmpty(p *string) any {
	if p == nil || strings.TrimSpace(*p) == "" {
		return nil
	}
	return *p
}

func nilIfZeroInt(p *int) any {
	if p == nil || *p == 0 {
		return nil
	}
	return *p
}

func nilIfZeroFloat(p *float64) any {
	if p == nil || *p == 0 {
		return nil
	}
	return *p
}

func mergeStrings(existing, extra []string) []string {
	out := make([]string, 0, len(existing)+len(extra))
	seen := map[string]bool{}
	for _, list := range [][]string{existing, extra} {
		for _, item := range list {
			item = strings.TrimSpace(item)
			if item == "" || seen[item] {
				continue
			}
			seen[item] = true
			out = append(out, item)
		}
	}
	return out
}

// seriesKey mirrors movieclaw_api.services.library.series.build_series_key: a
// TMDB collection id always wins, otherwise the normalized name, otherwise "".
func seriesKey(tmdbID *int64, name *string) string {
	if tmdbID != nil && *tmdbID > 0 {
		return "tmdb:" + strconv.FormatInt(*tmdbID, 10)
	}
	if name != nil && strings.TrimSpace(*name) != "" {
		return "name:" + normalizeSeriesName(*name)
	}
	return ""
}

// ensureTMDBItem inserts or updates the media_item row for a TMDB identity.
// Aliases are merged (never dropped); every other identity column takes the
// freshly fetched value. Returns (item id, created).
func ensureTMDBItem(ctx context.Context, ex dbExecutor, profile *MediaProfile, libraryID int64, now string) (int64, bool, error) {
	externalID := strconv.FormatInt(profile.TMDBID, 10)
	var id int64
	var aliasesRaw string
	err := ex.QueryRowContext(ctx,
		`SELECT id, aliases FROM media_item WHERE source='tmdb' AND kind=? AND external_id=?`,
		profile.Kind, externalID).Scan(&id, &aliasesRaw)
	if err == nil {
		var aliases []string
		_ = json.Unmarshal([]byte(aliasesRaw), &aliases)
		aliases = mergeStrings(aliases, profile.Aliases)
		var libraryArg any
		if libraryID > 0 {
			libraryArg = libraryID
		}
		_, err = ex.ExecContext(ctx, `
UPDATE media_item SET updated_at=?, title=?, original_title=?, year=?, imdb_id=?, aliases=?, status=?,
  poster_path=?, backdrop_path=?, logo_path=?, english_title=?, title_translations=?,
  scrape_library_id=COALESCE(scrape_library_id, ?)
WHERE id=?`,
			now, profile.Title, profile.OriginalTitle, nilIfZeroInt(profile.Year), nilIfEmpty(profile.IMDBID),
			jsonText(aliases), nilIfEmpty(profile.Status), nilIfEmpty(profile.PosterPath),
			nilIfEmpty(profile.BackdropPath), nilIfEmpty(profile.LogoPath), nilIfEmpty(profile.EnglishTitle),
			jsonText(profile.TitleTranslations), libraryArg, id)
		if err != nil {
			return 0, false, err
		}
		return id, false, nil
	}
	if err != sql.ErrNoRows {
		return 0, false, err
	}
	var libraryArg any
	if libraryID > 0 {
		libraryArg = libraryID
	}
	res, err := ex.ExecContext(ctx, `
INSERT INTO media_item (created_at, updated_at, kind, tmdb_id, imdb_id, title, original_title, year,
  aliases, status, poster_path, backdrop_path, metadata_refreshed_at, scrape_library_id, source,
  external_id, english_title, logo_path, title_translations)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,'tmdb',?,?,?,?)`,
		now, now, profile.Kind, profile.TMDBID, nilIfEmpty(profile.IMDBID), profile.Title,
		profile.OriginalTitle, nilIfZeroInt(profile.Year), jsonText(mergeStrings(nil, profile.Aliases)),
		nilIfEmpty(profile.Status), nilIfEmpty(profile.PosterPath), nilIfEmpty(profile.BackdropPath),
		now, libraryArg, externalID, nilIfEmpty(profile.EnglishTitle), nilIfEmpty(profile.LogoPath),
		jsonText(profile.TitleTranslations))
	if err != nil {
		return 0, false, err
	}
	id, _ = res.LastInsertId()
	return id, true, nil
}

// applyPeopleCredits upserts the person rows and the media_item_person links,
// deleting links that disappeared from the fresh profile (an actor who left
// the cast must not linger on the people page).
func applyPeopleCredits(ctx context.Context, ex dbExecutor, itemID int64, profile *MediaProfile, now string) error {
	personIDs := map[int64]int64{}
	for _, credit := range profile.People {
		var pid int64
		err := ex.QueryRowContext(ctx, `SELECT id FROM person WHERE tmdb_person_id=?`, credit.TMDbPersonID).Scan(&pid)
		switch err {
		case nil:
			if _, err := ex.ExecContext(ctx, `UPDATE person SET updated_at=?, name=?, original_name=?, profile_path=? WHERE id=?`,
				now, credit.Name, nilIfEmpty(credit.OriginalName), nilIfEmpty(credit.ProfilePath), pid); err != nil {
				return err
			}
		case sql.ErrNoRows:
			res, err := ex.ExecContext(ctx, `INSERT INTO person (created_at, updated_at, tmdb_person_id, name, original_name, profile_path) VALUES (?,?,?,?,?,?)`,
				now, now, credit.TMDbPersonID, credit.Name, nilIfEmpty(credit.OriginalName), nilIfEmpty(credit.ProfilePath))
			if err != nil {
				return err
			}
			pid, _ = res.LastInsertId()
		default:
			return err
		}
		personIDs[credit.TMDbPersonID] = pid
	}

	type linkKey struct {
		personID   int64
		department string
	}
	existing := map[linkKey]bool{}
	rows, err := ex.QueryContext(ctx, `SELECT person_id, department FROM media_item_person WHERE media_item_id=?`, itemID)
	if err != nil {
		return err
	}
	for rows.Next() {
		var k linkKey
		if err := rows.Scan(&k.personID, &k.department); err != nil {
			_ = rows.Close()
			return err
		}
		existing[k] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()

	seen := map[linkKey]bool{}
	for _, credit := range profile.People {
		pid, ok := personIDs[credit.TMDbPersonID]
		if !ok {
			continue
		}
		k := linkKey{pid, credit.Department}
		seen[k] = true
		if _, err := ex.ExecContext(ctx, `
INSERT INTO media_item_person (created_at, updated_at, media_item_id, person_id, department, character, credit_order)
VALUES (?,?,?,?,?,?,?)
ON CONFLICT (media_item_id, person_id, department) DO UPDATE SET
  updated_at=excluded.updated_at, character=excluded.character, credit_order=excluded.credit_order`,
			now, now, itemID, pid, credit.Department, nilIfEmpty(credit.Character), credit.CreditOrder); err != nil {
			return err
		}
	}
	for k := range existing {
		if seen[k] {
			continue
		}
		if _, err := ex.ExecContext(ctx, `DELETE FROM media_item_person WHERE media_item_id=? AND person_id=? AND department=?`,
			itemID, k.personID, k.department); err != nil {
			return err
		}
	}
	return nil
}

// applyDisplayProfile writes the display tables (media_metadata, media_season,
// media_episode) from one fetched profile. Image *file* columns are owned by
// the asset pipeline and are never touched here; local poster/backdrop/logo
// paths live on media_item and are updated by ensureTMDBItem.
func applyDisplayProfile(ctx context.Context, ex dbExecutor, itemID int64, profile *MediaProfile, language, now string) error {
	var metaID int64
	err := ex.QueryRowContext(ctx, `SELECT id FROM media_metadata WHERE media_item_id=?`, itemID).Scan(&metaID)
	if err == sql.ErrNoRows {
		res, err := ex.ExecContext(ctx, `
INSERT INTO media_metadata (created_at, updated_at, media_item_id, overview, tagline, genres, runtime_minutes,
  release_date, content_rating, original_language, origin_countries, studios, vote_average, vote_count,
  directors, "cast", scraped_at, scrape_language, poster_locked, backdrop_locked, genre_ids, logo_locked,
  series_key, series_name, overview_translations)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,0,0,?,0,?,?,?)`,
			now, now, itemID, nilIfEmpty(profile.Overview), nilIfEmpty(profile.Tagline),
			jsonText(profile.Genres), nilIfZeroInt(profile.RuntimeMinutes), nilIfEmpty(profile.ReleaseDate),
			nilIfEmpty(profile.ContentRating), nilIfEmpty(profile.OriginalLanguage),
			jsonText(profile.OriginCountries), jsonText(profile.Studios), nilIfZeroFloat(profile.VoteAverage),
			nilIfZeroInt(profile.VoteCount), jsonText(profile.Directors), jsonText(profile.Cast), now, language,
			jsonText(profile.GenreIDs), seriesKey(profile.SeriesTMDBID, profile.SeriesName),
			nilIfEmpty(profile.SeriesName), jsonText(profile.OverviewTranslations))
		if err != nil {
			return err
		}
		metaID, _ = res.LastInsertId()
	} else if err != nil {
		return err
	} else {
		if _, err := ex.ExecContext(ctx, `
UPDATE media_metadata SET updated_at=?, overview=?, tagline=?, genres=?, runtime_minutes=?, release_date=?,
  content_rating=?, original_language=?, origin_countries=?, studios=?, vote_average=?, vote_count=?,
  directors=?, "cast"=?, scraped_at=?, scrape_language=?, genre_ids=?, series_key=?, series_name=?,
  overview_translations=?
WHERE id=?`,
			now, nilIfEmpty(profile.Overview), nilIfEmpty(profile.Tagline), jsonText(profile.Genres),
			nilIfZeroInt(profile.RuntimeMinutes), nilIfEmpty(profile.ReleaseDate), nilIfEmpty(profile.ContentRating),
			nilIfEmpty(profile.OriginalLanguage), jsonText(profile.OriginCountries), jsonText(profile.Studios),
			nilIfZeroFloat(profile.VoteAverage), nilIfZeroInt(profile.VoteCount), jsonText(profile.Directors),
			jsonText(profile.Cast), now, language, jsonText(profile.GenreIDs),
			seriesKey(profile.SeriesTMDBID, profile.SeriesName), nilIfEmpty(profile.SeriesName),
			jsonText(profile.OverviewTranslations), metaID); err != nil {
			return err
		}
	}
	if err := applyPeopleCredits(ctx, ex, itemID, profile, now); err != nil {
		return err
	}
	if profile.Kind != "tv" {
		return nil
	}

	keepSeasons := map[int]bool{}
	for _, season := range profile.Seasons {
		keepSeasons[season.SeasonNumber] = true
		if _, err := ex.ExecContext(ctx, `
INSERT INTO media_season (created_at, updated_at, media_item_id, season_number, name, air_date, episode_count, overview, poster_path)
VALUES (?,?,?,?,?,?,?,?,?)
ON CONFLICT (media_item_id, season_number) DO UPDATE SET
  updated_at=excluded.updated_at, name=excluded.name, air_date=excluded.air_date,
  episode_count=excluded.episode_count, overview=excluded.overview, poster_path=excluded.poster_path`,
			now, now, itemID, season.SeasonNumber, season.Name, nilIfEmpty(season.AirDate),
			nilIfZeroInt(season.EpisodeCount), nilIfEmpty(season.Overview), nilIfEmpty(season.PosterPath)); err != nil {
			return err
		}
	}
	if len(profile.Seasons) > 0 {
		rows, err := ex.QueryContext(ctx, `SELECT season_number FROM media_season WHERE media_item_id=?`, itemID)
		if err != nil {
			return err
		}
		var stale []int
		for rows.Next() {
			var number int
			if rows.Scan(&number) == nil && !keepSeasons[number] {
				stale = append(stale, number)
			}
		}
		_ = rows.Close()
		for _, number := range stale {
			if _, err := ex.ExecContext(ctx, `DELETE FROM media_season WHERE media_item_id=? AND season_number=?`, itemID, number); err != nil {
				return err
			}
		}
	}

	freshEpisodes := map[[2]int]bool{}
	for _, season := range profile.Seasons {
		for _, episode := range season.Episodes {
			key := [2]int{season.SeasonNumber, episode.EpisodeNumber}
			freshEpisodes[key] = true
			if _, err := ex.ExecContext(ctx, `
INSERT INTO media_episode (created_at, updated_at, media_item_id, season_number, episode_number, name, overview, air_date, runtime_minutes, vote_average, still_path)
VALUES (?,?,?,?,?,?,?,?,?,?,?)
ON CONFLICT (media_item_id, season_number, episode_number) DO UPDATE SET
  updated_at=excluded.updated_at, name=excluded.name, overview=excluded.overview, air_date=excluded.air_date,
  runtime_minutes=excluded.runtime_minutes, vote_average=excluded.vote_average, still_path=excluded.still_path`,
				now, now, itemID, season.SeasonNumber, episode.EpisodeNumber, episode.Name,
				nilIfEmpty(episode.Overview), nilIfEmpty(episode.AirDate), nilIfZeroInt(episode.RuntimeMinutes),
				nilIfZeroFloat(episode.VoteAverage), nilIfEmpty(episode.StillPath)); err != nil {
				return err
			}
		}
	}
	if len(freshEpisodes) == 0 {
		return nil
	}
	rows, err := ex.QueryContext(ctx, `SELECT season_number, episode_number FROM media_episode WHERE media_item_id=?`, itemID)
	if err != nil {
		return err
	}
	var stale [][2]int
	for rows.Next() {
		var key [2]int
		if rows.Scan(&key[0], &key[1]) == nil && !freshEpisodes[key] {
			stale = append(stale, key)
		}
	}
	_ = rows.Close()
	for _, key := range stale {
		if _, err := ex.ExecContext(ctx, `DELETE FROM media_episode WHERE media_item_id=? AND season_number=? AND episode_number=?`,
			itemID, key[0], key[1]); err != nil {
			return err
		}
	}
	return nil
}

// itemRecord is the subset of media_item the scrape pipeline needs.
type itemRecord struct {
	ID              int64
	Kind            string
	TMDBID          int64
	Source          string
	Title           string
	OriginalTitle   string
	Year            *int
	IMDBID          *string
	Aliases         []string
	Status          *string
	PosterPath      *string
	BackdropPath    *string
	LogoPath        *string
	EnglishTitle    *string
	TitleTrans      map[string]string
	ScrapeLibraryID *int64
}

func (s *Service) loadItemRecord(ctx context.Context, itemID int64) (*itemRecord, error) {
	var rec itemRecord
	var tmdbID sql.NullInt64
	var year sql.NullInt64
	var imdb, status, poster, backdrop, logo, english sql.NullString
	var libraryID sql.NullInt64
	var aliasesRaw string
	var transRaw sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, kind, tmdb_id, source, title, original_title, year, imdb_id, aliases, status,
       poster_path, backdrop_path, logo_path, english_title, title_translations, scrape_library_id
FROM media_item WHERE id=?`, itemID).Scan(&rec.ID, &rec.Kind, &tmdbID, &rec.Source, &rec.Title,
		&rec.OriginalTitle, &year, &imdb, &aliasesRaw, &status, &poster, &backdrop, &logo, &english, &transRaw, &libraryID)
	if err != nil {
		return nil, err
	}
	rec.TMDBID = tmdbID.Int64
	if year.Valid {
		v := int(year.Int64)
		rec.Year = &v
	}
	rec.IMDBID = nullStrPtr(imdb)
	rec.Status = nullStrPtr(status)
	rec.PosterPath = nullStrPtr(poster)
	rec.BackdropPath = nullStrPtr(backdrop)
	rec.LogoPath = nullStrPtr(logo)
	rec.EnglishTitle = nullStrPtr(english)
	_ = json.Unmarshal([]byte(aliasesRaw), &rec.Aliases)
	if transRaw.Valid && strings.TrimSpace(transRaw.String) != "" {
		_ = json.Unmarshal([]byte(transRaw.String), &rec.TitleTrans)
	}
	if libraryID.Valid {
		v := libraryID.Int64
		rec.ScrapeLibraryID = &v
	}
	return &rec, nil
}
