package library

import (
	"context"
	"database/sql"
	"math"
	"strconv"
	"strings"
	"time"
)

// localScanMetadata is the Emby-compatible metadata snapshot for one local
// video file (sidecar NFO + container tags + file mtime fallbacks).
type localScanMetadata struct {
	Title           string
	OriginalTitle   string
	Year            *int
	ReleaseDate     *string
	Overview        *string
	Tagline         *string
	Genres          []string
	Studios         []string
	Directors       []string
	OriginCountries []string
	ContentRating   *string
	RuntimeMinutes  *int
	VoteAverage     *float64
	Cast            []map[string]any
	SeriesKey       string
	SeriesName      *string
	NFOName         string
	IdentitySource  string
}

func localNFOGenres(nfo *LocalNFO) []string {
	if nfo == nil {
		return nil
	}
	out := make([]string, 0, len(nfo.Genres)+len(nfo.Tags))
	for _, g := range nfo.Genres {
		out = appendUniqueFold(out, g)
	}
	for _, tag := range nfo.Tags {
		out = appendUniqueFold(out, tag)
	}
	return out
}

func localCastFromNFO(actors []LocalNFOActor) []map[string]any {
	out := make([]map[string]any, 0, len(actors))
	for i, a := range actors {
		entry := map[string]any{"name": a.Name, "order": i}
		if a.Role != nil {
			entry["character"] = *a.Role
		}
		if a.Thumb != nil {
			entry["nfo_thumb"] = *a.Thumb
		}
		if a.TMDbPersonID != nil {
			entry["tmdb_person_id"] = *a.TMDbPersonID
		}
		out = append(out, entry)
	}
	return out
}

func localContentDate(nfo *LocalNFO, spec *strmMediaSpec, mtime time.Time) *string {
	if nfo != nil && nfo.ReleaseDate != nil && strings.TrimSpace(*nfo.ReleaseDate) != "" {
		v := *nfo.ReleaseDate
		return &v
	}
	if spec != nil {
		for _, raw := range []string{spec.TagDate, spec.CreationTime} {
			if t, ok := parseLocalDate(raw); ok {
				v := t.Format("2006-01-02")
				return &v
			}
		}
	}
	if !mtime.IsZero() {
		v := mtime.UTC().Format("2006-01-02")
		return &v
	}
	return nil
}

func localYearFromNFO(nfo *LocalNFO, releaseDate *string) *int {
	if nfo != nil && nfo.Year != nil {
		y := *nfo.Year
		return &y
	}
	if releaseDate != nil {
		if t, ok := parseLocalDate(*releaseDate); ok {
			y := t.Year()
			return &y
		}
	}
	return nil
}

func buildLocalScanMetadata(nfo *LocalNFO, fallbackTitle string, spec *strmMediaSpec, mtime time.Time) localScanMetadata {
	title := strings.TrimSpace(fallbackTitle)
	if nfo != nil && nfo.Title != nil && strings.TrimSpace(*nfo.Title) != "" {
		title = strings.TrimSpace(*nfo.Title)
	}
	if title == "" {
		title = fallbackTitle
	}
	releaseDate := localContentDate(nfo, spec, mtime)
	year := localYearFromNFO(nfo, releaseDate)
	out := localScanMetadata{
		Title:          title,
		OriginalTitle:  title,
		Year:           year,
		ReleaseDate:    releaseDate,
		IdentitySource: identityLocal,
	}
	if nfo == nil {
		if spec != nil && spec.DurationSeconds != nil && *spec.DurationSeconds > 0 {
			v := int(math.Round(float64(*spec.DurationSeconds) / 60.0))
			if v < 1 {
				v = 1
			}
			out.RuntimeMinutes = &v
		}
		return out
	}
	out.NFOName = nfo.NfoName
	if nfo.Title != nil {
		out.IdentitySource = identityNFO
	}
	if nfo.OriginalTitle != nil {
		out.OriginalTitle = *nfo.OriginalTitle
	}
	out.Overview = nfo.Plot
	out.Tagline = nfo.Tagline
	out.Genres = localNFOGenres(nfo)
	out.Studios = nfo.Studios
	out.Directors = nfo.Directors
	out.OriginCountries = nfo.OriginCountries
	out.ContentRating = nfo.ContentRating
	out.VoteAverage = nfo.Rating
	out.RuntimeMinutes = nfo.RuntimeMinutes
	if out.RuntimeMinutes == nil && spec != nil && spec.DurationSeconds != nil && *spec.DurationSeconds > 0 {
		v := int(math.Round(float64(*spec.DurationSeconds) / 60.0))
		if v < 1 {
			v = 1
		}
		out.RuntimeMinutes = &v
	}
	out.Cast = localCastFromNFO(nfo.Actors)
	if nfo.SeriesName != nil {
		out.SeriesKey = seriesKey(nil, nfo.SeriesName)
		name := *nfo.SeriesName
		out.SeriesName = &name
	}
	return out
}

func localNFOFingerprintArg(nfoPath string) any {
	if strings.TrimSpace(nfoPath) == "" {
		return NO_NFO
	}
	if fp := NFOFingerprint(nfoPath); fp != nil {
		return *fp
	}
	return NO_NFO
}

func (s *Service) applyLocalScanMetadata(ctx context.Context, itemID int64, lm localScanMetadata, nfoPath, now string) error {
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var yearArg any
	if lm.Year != nil {
		yearArg = *lm.Year
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE media_item SET updated_at = ?, title = ?, original_title = ?, year = ?, metadata_refreshed_at = ?
WHERE id = ?`, now, lm.Title, lm.OriginalTitle, yearArg, now, itemID); err != nil {
		return err
	}
	var nfoNameArg any
	if lm.NFOName != "" {
		nfoNameArg = lm.NFOName
	}
	var seriesNameArg any
	if lm.SeriesName != nil && strings.TrimSpace(*lm.SeriesName) != "" {
		seriesNameArg = *lm.SeriesName
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE media_metadata SET updated_at = ?, overview = ?, tagline = ?, genres = ?, runtime_minutes = ?,
  release_date = ?, content_rating = ?, origin_countries = ?, studios = ?, vote_average = ?,
  directors = ?, "cast" = ?, scraped_at = ?, scrape_language = COALESCE(scrape_language, ''),
  series_key = ?, series_name = ?, nfo_name = ?, nfo_fingerprint = ?
WHERE media_item_id = ?`,
		now, nilIfEmpty(lm.Overview), nilIfEmpty(lm.Tagline), jsonText(orEmpty(lm.Genres)),
		nilIfInt(lm.RuntimeMinutes), nilIfEmpty(lm.ReleaseDate), nilIfEmpty(lm.ContentRating),
		jsonText(orEmpty(lm.OriginCountries)), jsonText(orEmpty(lm.Studios)), nilIfFloat(lm.VoteAverage),
		jsonText(orEmpty(lm.Directors)), jsonText(orEmptyCast(lm.Cast)), now,
		lm.SeriesKey, seriesNameArg, nfoNameArg, localNFOFingerprintArg(nfoPath), itemID); err != nil {
		return err
	}
	return tx.Commit()
}

func orEmptyCast(cast []map[string]any) []map[string]any {
	if cast == nil {
		return []map[string]any{}
	}
	return cast
}

// applyLocalNFOUpdate implements the reread_local_nfo contract: only fields the
// NFO actually provides are overwritten; a missing <set> clears the series
// identity; a missing date leaves the previously scanned release date alone.
func (s *Service) applyLocalNFOUpdate(ctx context.Context, itemID int64, nfo *LocalNFO, nfoPath, now string) error {
	if nfo == nil {
		return nil
	}
	var curTitle, curOriginal string
	var curYear sql.NullInt64
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT title, original_title, year FROM media_item WHERE id = ?`, itemID).
		Scan(&curTitle, &curOriginal, &curYear); err != nil {
		return err
	}
	newTitle := curTitle
	if nfo.Title != nil && strings.TrimSpace(*nfo.Title) != "" {
		newTitle = *nfo.Title
	}
	newOriginal := curOriginal
	if nfo.OriginalTitle != nil && strings.TrimSpace(*nfo.OriginalTitle) != "" {
		newOriginal = *nfo.OriginalTitle
	} else if nfo.Title != nil && curOriginal == curTitle {
		newOriginal = newTitle
	}
	newYear := curYear
	if nfo.Year != nil {
		newYear = sql.NullInt64{Int64: int64(*nfo.Year), Valid: true}
	} else if nfo.ReleaseDate != nil {
		if t, ok := parseLocalDate(*nfo.ReleaseDate); ok {
			newYear = sql.NullInt64{Int64: int64(t.Year()), Valid: true}
		}
	}
	var yearArg any
	if newYear.Valid {
		yearArg = newYear.Int64
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
UPDATE media_item SET updated_at = ?, title = ?, original_title = ?, year = ?, metadata_refreshed_at = ?
WHERE id = ?`, now, newTitle, newOriginal, yearArg, now, itemID); err != nil {
		return err
	}
	genres := localNFOGenres(nfo)
	cast := localCastFromNFO(nfo.Actors)
	seriesNameArg := any(nil)
	seriesKeyArg := ""
	if nfo.SeriesName != nil && strings.TrimSpace(*nfo.SeriesName) != "" {
		name := *nfo.SeriesName
		seriesNameArg = name
		seriesKeyArg = seriesKey(nil, &name)
	}
	if _, err := tx.ExecContext(ctx, `
UPDATE media_metadata SET updated_at = ?, scraped_at = COALESCE(scraped_at, ?),
  overview = COALESCE(?, overview),
  tagline = COALESCE(?, tagline),
  vote_average = COALESCE(?, vote_average),
  runtime_minutes = COALESCE(?, runtime_minutes),
  release_date = COALESCE(?, release_date),
  content_rating = COALESCE(?, content_rating),
  origin_countries = CASE WHEN ? THEN ? ELSE origin_countries END,
  studios = CASE WHEN ? THEN ? ELSE studios END,
  directors = CASE WHEN ? THEN ? ELSE directors END,
  genres = CASE WHEN ? THEN ? ELSE genres END,
  "cast" = CASE WHEN ? THEN ? ELSE "cast" END,
  series_key = ?, series_name = ?, nfo_name = ?, nfo_fingerprint = ?
WHERE media_item_id = ?`,
		now, now,
		nilIfEmpty(nfo.Plot), nilIfEmpty(nfo.Tagline), nilIfFloat(nfo.Rating), nilIfInt(nfo.RuntimeMinutes),
		nilIfEmpty(nfo.ReleaseDate), nilIfEmpty(nfo.ContentRating),
		boolToInt(len(nfo.OriginCountries) > 0), jsonText(orEmpty(nfo.OriginCountries)),
		boolToInt(len(nfo.Studios) > 0), jsonText(orEmpty(nfo.Studios)),
		boolToInt(len(nfo.Directors) > 0), jsonText(orEmpty(nfo.Directors)),
		boolToInt(len(genres) > 0), jsonText(orEmpty(genres)),
		boolToInt(len(cast) > 0), jsonText(orEmptyCast(cast)),
		seriesKeyArg, seriesNameArg, nfo.NfoName, localNFOFingerprintArg(nfoPath), itemID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE library_file SET identity_source = ?, updated_at = ? WHERE media_item_id = ?`,
		identityNFO, now, itemID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if nfo.SeriesName != nil && strings.TrimSpace(*nfo.SeriesName) != "" {
		s.ensureLocalSeriesCollection(ctx, itemID, *nfo.SeriesName, now)
	}
	return nil
}

// ensureLocalSeriesCollection creates the rule-driven series collection row
// for a local item when the owning library has auto_series_collections enabled.
// Membership itself is evaluated from media_metadata.series_key.
func (s *Service) ensureLocalSeriesCollection(ctx context.Context, itemID int64, seriesName, now string) {
	name := strings.TrimSpace(seriesName)
	if name == "" {
		return
	}
	var libID sql.NullInt64
	_ = s.DB.SQL.QueryRowContext(ctx, `SELECT scrape_library_id FROM media_item WHERE id = ?`, itemID).Scan(&libID)
	if !libID.Valid || libID.Int64 == 0 {
		_ = s.DB.SQL.QueryRowContext(ctx, `SELECT library_id FROM library_file WHERE media_item_id = ? AND state = 'in_place' ORDER BY id LIMIT 1`, itemID).Scan(&libID)
	}
	if !libID.Valid || libID.Int64 == 0 {
		return
	}
	var auto int
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(auto_series_collections, 1) FROM library WHERE id = ?`, libID.Int64).Scan(&auto); err != nil || auto == 0 {
		return
	}
	key := seriesKey(nil, &name)
	if key == "" {
		return
	}
	builtin := "series:" + key + ":" + strconv.FormatInt(libID.Int64, 10)
	var existing int64
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT id FROM collection WHERE builtin = ?`, builtin).Scan(&existing); err == nil {
		return
	} else if err != sql.ErrNoRows {
		return
	}
	rules := jsonText([]map[string]any{{"field": "series_key", "op": "any_of", "values": []string{key}}})
	_, _ = s.DB.SQL.ExecContext(ctx, `
INSERT OR IGNORE INTO collection (created_at, updated_at, name, library_id, rules, sort, visibility,
  member_id, builtin, position, created_by_member_id)
VALUES (?,?,?,?,?, 'release_date_asc', 'household', 0, ?, 1, 0)`,
		now, now, name, libID.Int64, rules, builtin)
}
