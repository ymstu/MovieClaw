package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/fanart"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// Scrape phases, in the same order and with the same message keys as
// media_scrape._TMDB_STEPS / _LOCAL_STEPS so the activity timeline and the
// detail page speak one language.
const (
	phaseQueued    = "library.scrape.phase.queued"
	phaseFetch     = "library.scrape.phase.fetch"
	phaseMetadata  = "library.scrape.phase.metadata"
	phaseLocalNFO  = "library.scrape.phase.localNfo"
	phaseImages    = "library.scrape.phase.images"
	phaseMediaDir  = "library.scrape.phase.mediaDir"
	phaseReadNFO   = "library.scrape.phase.readNfo"
	phaseCover     = "library.scrape.phase.cover"
	logoAssetSize  = "original"
	sourcesFile    = "sources.json"
	jpegQualityish = "jpeg"
)

var tmdbSteps = []string{phaseFetch, phaseMetadata, phaseLocalNFO, phaseImages, phaseMediaDir}
var localSteps = []string{phaseReadNFO, phaseCover}

// ScrapeTally counts image outcomes for one scrape ("downloaded 120 / 480").
type ScrapeTally struct {
	Planned    int
	Downloaded int
	Reused     int
	Failed     int
	Bytes      int64
}

// Settled is the number of images already resolved this round.
func (t *ScrapeTally) Settled() int { return t.Downloaded + t.Reused + t.Failed }

// ScrapeProgress is the structured progress of one item scrape.
type ScrapeProgress struct {
	Phase string
	Step  int
	Steps int
	Tally ScrapeTally
}

func (p *ScrapeProgress) setPhase(phase string) {
	steps := tmdbSteps
	if phase == phaseReadNFO || phase == phaseCover {
		steps = localSteps
	}
	p.Phase = phase
	for i, name := range steps {
		if name == phase {
			p.Step = i + 1
			break
		}
	}
	p.Steps = len(steps)
}

// AssetsRoot is the per-item artwork directory: data/metadata/images/<id>/.
func (s *Service) AssetsRoot() string {
	if s.MetadataDir == "" {
		return ""
	}
	return filepath.Join(s.MetadataDir, "images")
}

func (s *Service) itemAssetDir(itemID int64) string {
	return filepath.Join(s.AssetsRoot(), strconv.FormatInt(itemID, 10))
}

// libraryScrapeSetting resolves the global scrape setting with this library's
// overrides applied (docs/design/scrape-customization.md §14).
func (s *Service) libraryScrapeSetting(ctx context.Context, meta *LibraryRoots) (scrapeconf.ScrapeSetting, error) {
	global, err := scrapeconf.LoadScrape(ctx, s.Store)
	if err != nil {
		return global, err
	}
	if meta == nil || len(meta.ScrapeOverrides) == 0 {
		return global, nil
	}
	return scrapeconf.MergeForLibrary(global, meta.ScrapeOverrides, scrapeconf.LibraryOverridable()), nil
}

// storeItemProfile fetches the TMDB profile and persists identity + display
// tables in one transaction, reusing an existing anchor when present.
func (s *Service) storeItemProfile(ctx context.Context, kind string, tmdbID int64, libraryID int64, setting scrapeconf.ScrapeSetting) (int64, *MediaProfile, error) {
	client := tmdb.New()
	profile, err := FetchProfile(ctx, client, kind, tmdbID, profileFetchOptions(setting))
	if err != nil {
		return 0, nil, err
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	now := settings.FormatDBTime(time.Now().UTC())
	itemID, _, err := ensureTMDBItem(ctx, tx, profile, libraryID, now)
	if err != nil {
		return 0, nil, err
	}
	if err := applyDisplayProfile(ctx, tx, itemID, profile, scrapeconf.EffectiveLanguage(setting), now); err != nil {
		return 0, nil, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE media_item SET metadata_refreshed_at = ? WHERE id = ?`, now, itemID); err != nil {
		return 0, nil, err
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	return itemID, profile, nil
}

// EnsureTMDBItem returns the media_item id for a TMDB identity, creating it
// from TMDB when absent (and backfilling a Douban id/aliases when supplied).
// Subscriptions call it before a library anchor exists.
func (s *Service) EnsureTMDBItem(ctx context.Context, kind string, tmdbID int64, libraryID int64, doubanID string) (int64, error) {
	externalID := strconv.FormatInt(tmdbID, 10)
	var existing int64
	var existingDouban sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT id, douban_id FROM media_item WHERE source='tmdb' AND kind=? AND external_id=?`, kind, externalID).Scan(&existing, &existingDouban)
	if err == nil {
		if doubanID != "" && (!existingDouban.Valid || existingDouban.String == "") {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_item SET douban_id=?, updated_at=? WHERE id=?`,
				doubanID, settings.FormatDBTime(time.Now().UTC()), existing)
		}
		return existing, nil
	}
	if err != sql.ErrNoRows {
		return 0, err
	}
	if !tmdb.Configured() {
		return 0, &apperr.Error{Status: 502, Code: "UPSTREAM_ERROR", Message: "尚未配置 TMDB API Key", MessageKey: "errors.tmdb.notConfiguredDiscover"}
	}
	setting, err := s.libraryScrapeSetting(ctx, nil)
	if err != nil {
		return 0, err
	}
	id, _, err := s.storeItemProfile(ctx, kind, tmdbID, libraryID, setting)
	if err != nil {
		return 0, mapTMDBError(err)
	}
	if doubanID != "" {
		_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_item SET douban_id=? WHERE id=?`, doubanID, id)
	}
	return id, nil
}

func mapTMDBError(err error) error {
	var te *tmdb.Error
	if !errors.As(err, &te) {
		return err
	}
	switch te.Kind {
	case "not_found":
		return apperr.NotFound("errors.subscription.tmdbMissing", nil)
	case "not_configured":
		return &apperr.Error{Status: 502, Code: "UPSTREAM_ERROR", Message: te.Message, MessageKey: "errors.tmdb.notConfiguredDiscover"}
	default:
		return &apperr.Error{Status: 502, Code: "UPSTREAM_ERROR", Message: te.Message}
	}
}

// ScrapeItem runs the full scrape for one item: TMDB text, local NFO absorb,
// image assets and the media-directory mirror. It never returns an error for
// per-image failures (the next refresh self-heals); a missing TMDB key or a
// failed profile fetch is reported.
func (s *Service) ScrapeItem(ctx context.Context, itemID int64, force bool, progress *ScrapeProgress, onPhase func(string)) (bool, error) {
	if progress == nil {
		progress = &ScrapeProgress{Phase: phaseQueued}
	}
	report := func(phase string) {
		progress.setPhase(phase)
		if onPhase != nil {
			onPhase(phase)
		}
	}
	rec, err := s.loadItemRecord(ctx, itemID)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if rec.Source != "tmdb" {
		return s.scrapeLocalItem(ctx, rec, report)
	}
	if !tmdb.Configured() {
		return false, tmdb.ErrNotConfigured
	}
	meta, err := s.scrapeMetaForItem(ctx, rec)
	if err != nil {
		return false, err
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return false, err
	}
	report(phaseFetch)
	client := tmdb.New()
	profile, err := FetchProfile(ctx, client, rec.Kind, rec.TMDBID, profileFetchOptions(setting))
	if err != nil {
		return false, err
	}
	report(phaseMetadata)
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	_, _, err = ensureTMDBItem(ctx, tx, profile, derefInt64(rec.ScrapeLibraryID), now)
	if err == nil {
		err = applyDisplayProfile(ctx, tx, itemID, profile, scrapeconf.EffectiveLanguage(setting), now)
	}
	if err == nil {
		_, err = tx.ExecContext(ctx, `UPDATE media_item SET metadata_refreshed_at = ? WHERE id = ?`, now, itemID)
	}
	if err != nil {
		_ = tx.Rollback()
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}

	// Local NFO absorbs after TMDB has landed: fields present in the NFO win,
	// which is the "local scrape results come first" contract.
	report(phaseLocalNFO)
	if err := s.absorbLocalNFO(ctx, itemID, rec.Kind); err != nil {
		return false, err
	}

	report(phaseImages)
	s.downloadItemAssets(ctx, itemID, rec, setting, force, "", &progress.Tally)
	report(phaseMediaDir)
	s.mirrorMediaDirAssets(ctx, itemID, rec, force, "")
	return true, nil
}

func derefInt64(p *int64) int64 {
	if p == nil {
		return 0
	}
	return *p
}

// scrapeMetaForItem resolves the library that owns this item's scrape settings.
func (s *Service) scrapeMetaForItem(ctx context.Context, rec *itemRecord) (*LibraryRoots, error) {
	libID := int64(0)
	if rec.ScrapeLibraryID != nil {
		libID = *rec.ScrapeLibraryID
	}
	if libID == 0 {
		_ = s.DB.SQL.QueryRowContext(ctx, `
SELECT library_id FROM library_file WHERE media_item_id = ? AND state = 'in_place' ORDER BY id LIMIT 1`, rec.ID).Scan(&libID)
	}
	if libID == 0 {
		return nil, nil
	}
	return s.Meta(ctx, libID)
}

// scrapeLocalItem refreshes a local-source item: re-read the sidecar NFO and
// rewrite the display fields. Local items have no upstream profile.
func (s *Service) scrapeLocalItem(ctx context.Context, rec *itemRecord, report func(string)) (bool, error) {
	report(phaseReadNFO)
	var filePath string
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT file_path FROM library_file WHERE media_item_id = ? AND state = 'in_place' ORDER BY id LIMIT 1`, rec.ID).Scan(&filePath)
	if err == nil && filePath != "" {
		nfoPath := strings.TrimSuffix(filePath, filepath.Ext(filePath)) + ".nfo"
		if md := ReadEntryMetadata(nfoPath); md != nil && md.HasContent() {
			now := settings.FormatDBTime(time.Now().UTC())
			_, _ = s.DB.SQL.ExecContext(ctx, `
UPDATE media_metadata SET updated_at = ?, overview = COALESCE(?, overview), vote_average = COALESCE(?, vote_average),
  runtime_minutes = COALESCE(?, runtime_minutes), genres = ?, directors = ?, "cast" = ?, nfo_name = ?
WHERE media_item_id = ?`,
				now, nilIfEmpty(md.Plot), nilIfFloat(md.Rating), nilIfInt(md.RuntimeMinutes),
				jsonText(orEmpty(md.Genres)), jsonText(orEmpty(md.Directors)), jsonText(castFromNFO(md.Actors)),
				md.NfoName, rec.ID)
		}
	}
	report(phaseCover)
	return true, nil
}

func orEmpty(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func nilIfFloat(p *float64) any {
	if p == nil {
		return nil
	}
	return *p
}

func nilIfInt(p *int) any {
	if p == nil {
		return nil
	}
	return *p
}

func castFromNFO(actors []NfoActor) []map[string]any {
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

// absorbLocalNFO merges the entry NFO and per-episode NFOs into the archive.
func (s *Service) absorbLocalNFO(ctx context.Context, itemID int64, kind string) error {
	var metaID int64
	var mirrorFP, nfoFP sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT id, nfo_mirror_fingerprint, nfo_fingerprint FROM media_metadata WHERE media_item_id = ?`, itemID).
		Scan(&metaID, &mirrorFP, &nfoFP)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	files, err := s.itemFiles(ctx, itemID)
	if err != nil {
		return err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if len(files) == 0 {
		_, err := s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, nfo_fingerprint = ? WHERE id = ?`, now, NO_NFO, metaID)
		return err
	}
	entryDirs := []string{}
	seenDir := map[string]bool{}
	for _, f := range files {
		entry := entryDirOf(f.roots, f.path)
		if entry != "" && !seenDir[entry] {
			seenDir[entry] = true
			entryDirs = append(entryDirs, entry)
		}
	}
	entryName := "movie.nfo"
	if kind == "tv" {
		entryName = "tvshow.nfo"
	}
	var candidates []string
	for _, dir := range entryDirs {
		candidates = append(candidates, filepath.Join(dir, entryName))
	}
	for _, f := range files {
		if ext := filepath.Ext(f.path); ext != "" {
			candidates = append(candidates, strings.TrimSuffix(f.path, ext)+".nfo")
		}
	}
	var pickedPath string
	var picked *EntryMetadata
	for _, candidate := range candidates {
		md := ReadEntryMetadata(candidate)
		if md != nil && md.HasContent() {
			pickedPath, picked = candidate, md
			break
		}
	}
	if picked == nil {
		_, err := s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, nfo_name = NULL, nfo_fingerprint = ? WHERE id = ?`, now, NO_NFO, metaID)
		if err != nil {
			return err
		}
		return s.absorbEpisodeNFOS(ctx, itemID, files, now)
	}
	fingerprint := deref(NFOFingerprint(pickedPath))
	if fingerprint != NO_NFO && mirrorFP.Valid && mirrorFP.String == fingerprint {
		// Our own mirror: re-absorbing it would overwrite fresh TMDB data.
		_, err := s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, nfo_fingerprint = ? WHERE id = ?`, now, fingerprint, metaID)
		return err
	}
	var currentCast string
	_ = s.DB.SQL.QueryRowContext(ctx, `SELECT "cast" FROM media_metadata WHERE id = ?`, metaID).Scan(&currentCast)
	var existing []map[string]any
	_ = json.Unmarshal([]byte(currentCast), &existing)
	mergedCast := mergeNFOCast(picked.Actors, existing)
	genres := jsonText(orEmpty(picked.Genres))
	directors := jsonText(orEmpty(picked.Directors))
	if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE media_metadata SET updated_at = ?, overview = COALESCE(?, overview), vote_average = COALESCE(?, vote_average),
  runtime_minutes = COALESCE(?, runtime_minutes), genres = ?, directors = ?, "cast" = ?, nfo_name = ?, nfo_fingerprint = ?
WHERE id = ?`,
		now, nilIfEmpty(picked.Plot), nilIfFloat(picked.Rating), nilIfInt(picked.RuntimeMinutes),
		genres, directors, jsonText(mergedCast), picked.NfoName, fingerprint, metaID); err != nil {
		return err
	}
	return s.absorbEpisodeNFOS(ctx, itemID, files, now)
}

// mergeNFOCast keeps the NFO's order and carries over TMDB avatars and person
// ids by name (a scraper-written NFO has neither).
func mergeNFOCast(actors []NfoActor, existing []map[string]any) []map[string]any {
	byName := map[string]map[string]any{}
	for _, entry := range existing {
		name, _ := entry["name"].(string)
		if name = strings.TrimSpace(name); name != "" {
			byName[name] = entry
		}
	}
	merged := make([]map[string]any, 0, len(actors))
	for i, actor := range actors {
		known := byName[strings.TrimSpace(actor.Name)]
		entry := map[string]any{"name": actor.Name, "order": i}
		if actor.Role != nil {
			entry["character"] = *actor.Role
		} else if known != nil {
			entry["character"] = known["character"]
		}
		if known != nil {
			entry["profile_path"] = known["profile_path"]
			entry["tmdb_person_id"] = known["tmdb_person_id"]
		}
		if actor.Thumb != nil {
			entry["nfo_thumb"] = *actor.Thumb
		}
		if actor.TMDbPersonID != nil {
			entry["tmdb_person_id"] = *actor.TMDbPersonID
		}
		merged = append(merged, entry)
	}
	return merged
}

func (s *Service) absorbEpisodeNFOS(ctx context.Context, itemID int64, files []itemFile, now string) error {
	if len(files) == 0 {
		return nil
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT season_number, episode_number, air_date, nfo_mirror_fingerprint FROM media_episode WHERE media_item_id = ?`, itemID)
	if err != nil {
		return err
	}
	type episodeRow struct {
		season, episode int
		airDate         sql.NullString
		mirrorFP        sql.NullString
	}
	episodes := map[[2]int]episodeRow{}
	for rows.Next() {
		var r episodeRow
		if err := rows.Scan(&r.season, &r.episode, &r.airDate, &r.mirrorFP); err != nil {
			_ = rows.Close()
			return err
		}
		episodes[[2]int{r.season, r.episode}] = r
	}
	_ = rows.Close()
	seen := map[[2]int]bool{}
	for _, f := range files {
		key := [2]int{f.season, f.episode}
		if seen[key] {
			continue
		}
		if _, ok := episodes[key]; !ok {
			continue
		}
		ext := filepath.Ext(f.path)
		if ext == "" {
			continue
		}
		seen[key] = true
		nfoPath := strings.TrimSuffix(f.path, ext) + ".nfo"
		fingerprint := NFOFingerprint(nfoPath)
		if fingerprint != nil && episodes[key].mirrorFP.Valid && episodes[key].mirrorFP.String == *fingerprint {
			continue // our own mirror
		}
		nfo := ReadEpisodeMetadata(nfoPath)
		if nfo == nil {
			continue
		}
		if nfo.Title != nil {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_episode SET updated_at = ?, name = ? WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`,
				now, *nfo.Title, itemID, key[0], key[1])
		}
		if nfo.Plot != nil {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_episode SET updated_at = ?, overview = ? WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`,
				now, *nfo.Plot, itemID, key[0], key[1])
		}
		if nfo.Aired != nil && !episodes[key].airDate.Valid {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_episode SET updated_at = ?, air_date = ? WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`,
				now, *nfo.Aired, itemID, key[0], key[1])
		}
	}
	return nil
}

// itemFile is one in-place ledger row joined with its library roots.
type itemFile struct {
	ID      int64
	Library int64
	path    string
	roots   []string
	season  int
	episode int
	source  string
	ident   sql.NullString
	contain string
	kind    string
	write   bool
}

func (s *Service) itemFiles(ctx context.Context, itemID int64) ([]itemFile, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.id, lf.library_id, lf.file_path, l.root_paths, lf.season_number, lf.episode_number,
       lf.source, lf.identity_source, lf.container, l.kind, l.write_media_assets
FROM library_file lf JOIN library l ON l.id = lf.library_id
WHERE lf.media_item_id = ? AND lf.state = 'in_place' ORDER BY lf.id`, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []itemFile
	for rows.Next() {
		var f itemFile
		var rootsRaw string
		var container, kind sql.NullString
		var write int
		if err := rows.Scan(&f.ID, &f.Library, &f.path, &rootsRaw, &f.season, &f.episode,
			&f.source, &f.ident, &container, &kind, &write); err != nil {
			return nil, err
		}
		f.contain = container.String
		f.kind = kind.String
		f.write = write != 0
		_ = json.Unmarshal([]byte(rootsRaw), &f.roots)
		out = append(out, f)
	}
	return out, rows.Err()
}

// assetSource is the artwork provenance record: asset key → the tier + TMDB
// path (or the absolute Fanart URL) the file came from.
type assetSource map[string]string

func loadAssetSources(dir string) assetSource {
	out := assetSource{}
	raw, err := os.ReadFile(filepath.Join(dir, sourcesFile))
	if err != nil {
		return out
	}
	_ = json.Unmarshal(raw, &out)
	return out
}

func saveAssetSources(dir string, sources assetSource) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return
	}
	raw, err := json.MarshalIndent(sources, "", " ")
	if err != nil {
		return
	}
	_ = os.WriteFile(filepath.Join(dir, sourcesFile), raw, 0o644)
}

// downloadItemAssets syncs poster/backdrop/logo/season posters/episode stills
// into the item asset directory. `only` limits the run to one item-level image
// (the artwork selection path).
func (s *Service) downloadItemAssets(ctx context.Context, itemID int64, rec *itemRecord, setting scrapeconf.ScrapeSetting, force bool, only string, tally *ScrapeTally) {
	root := s.AssetsRoot()
	if root == "" {
		return
	}
	itemDir := s.itemAssetDir(itemID)
	sources := loadAssetSources(itemDir)
	saved := assetSource{}
	for k, v := range sources {
		saved[k] = v
	}
	client := tmdb.New()
	posterSize, backdropSize, stillSize := scrapeconf.EffectiveAssetSizes(setting)
	base := tmdb.ImageBaseURL()

	sync := func(key, size string, path *string, dest string, current *string, png bool) *string {
		if path == nil || *path == "" {
			return current
		}
		tally.Planned++
		rel, _ := filepath.Rel(root, dest)
		rel = filepath.ToSlash(rel)
		absolute := tmdb.IsAbsoluteImage(*path)
		want := *path
		if !absolute {
			want = size + *path
		}
		expected := "jpeg"
		if png {
			expected = "png"
		}
		fileOK := current != nil && *current == rel && assetFileOK(dest, expected)
		if fileOK && sources[key] == want {
			tally.Reused++
			return current
		}
		data, err := client.DownloadImage(ctx, size, *path)
		if err != nil {
			tally.Failed++
			return current
		}
		data = normalizeImageBytes(data, png)
		if err := writeAtomic(dest, data); err != nil {
			tally.Failed++
			return current
		}
		sources[key] = want
		tally.Downloaded++
		tally.Bytes += int64(len(data))
		return &rel
	}

	now := settings.FormatDBTime(time.Now().UTC())
	_ = base

	var posterFile, backdropFile, logoFile sql.NullString
	_ = s.DB.SQL.QueryRowContext(ctx, `SELECT poster_file, backdrop_file, logo_file FROM media_metadata WHERE media_item_id = ?`, itemID).
		Scan(&posterFile, &backdropFile, &logoFile)
	var logoPath sql.NullString
	_ = s.DB.SQL.QueryRowContext(ctx, `SELECT logo_path FROM media_item WHERE id = ?`, itemID).Scan(&logoPath)

	if only == "" || only == "poster" {
		if newFile := sync("poster", posterSize, rec.PosterPath, filepath.Join(itemDir, "poster.jpg"), nullStrPtr(posterFile), false); newFile != nil {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, poster_file = ? WHERE media_item_id = ?`, now, *newFile, itemID)
		}
	}
	if only == "" || only == "backdrop" {
		if newFile := sync("backdrop", backdropSize, rec.BackdropPath, filepath.Join(itemDir, "backdrop.jpg"), nullStrPtr(backdropFile), false); newFile != nil {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, backdrop_file = ? WHERE media_item_id = ?`, now, *newFile, itemID)
		}
	}
	if only == "" || only == "logo" {
		if logoPath.Valid && logoPath.String == "" {
			// Empty string = TMDB looked and found no usable logo: drop the stale asset.
			delete(sources, "logo")
			_ = os.Remove(filepath.Join(itemDir, "logo.png"))
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, logo_file = NULL WHERE media_item_id = ?`, now, itemID)
		} else if logoPath.Valid && logoPath.String != "" {
			if newFile := sync("logo", logoAssetSize, &logoPath.String, filepath.Join(itemDir, "logo.png"), nullStrPtr(logoFile), true); newFile != nil {
				_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, logo_file = ? WHERE media_item_id = ?`, now, *newFile, itemID)
			}
		}
	}

	if only == "" {
		type seasonAsset struct {
			number int
			path   *string
			file   sql.NullString
		}
		var seasons []seasonAsset
		rows, err := s.DB.SQL.QueryContext(ctx, `SELECT season_number, poster_path, poster_file FROM media_season WHERE media_item_id = ? ORDER BY season_number`, itemID)
		if err == nil {
			for rows.Next() {
				var a seasonAsset
				var path sql.NullString
				if rows.Scan(&a.number, &path, &a.file) == nil {
					a.path = nullStrPtr(path)
					seasons = append(seasons, a)
				}
			}
			_ = rows.Close()
		}
		for _, season := range seasons {
			dest := filepath.Join(itemDir, fmt.Sprintf("season-%d.jpg", season.number))
			key := fmt.Sprintf("season-%d", season.number)
			if newFile := sync(key, posterSize, season.path, dest, nullStrPtr(season.file), false); newFile != nil {
				_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_season SET updated_at = ?, poster_file = ? WHERE media_item_id = ? AND season_number = ?`,
					now, *newFile, itemID, season.number)
			}
		}

		files, _ := s.itemFiles(ctx, itemID)
		if len(files) > 0 {
			type stillAsset struct {
				season, episode int
				path            *string
				file            sql.NullString
			}
			var stills []stillAsset
			rows, err := s.DB.SQL.QueryContext(ctx, `SELECT season_number, episode_number, still_path, still_file FROM media_episode WHERE media_item_id = ? ORDER BY season_number, episode_number`, itemID)
			if err == nil {
				for rows.Next() {
					var a stillAsset
					var path sql.NullString
					if rows.Scan(&a.season, &a.episode, &path, &a.file) == nil {
						a.path = nullStrPtr(path)
						stills = append(stills, a)
					}
				}
				_ = rows.Close()
			}
			for _, still := range stills {
				key := fmt.Sprintf("s%02de%02d", still.season, still.episode)
				dest := filepath.Join(itemDir, key+".jpg")
				if newFile := sync(key, stillSize, still.path, dest, nullStrPtr(still.file), false); newFile != nil {
					_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_episode SET updated_at = ?, still_file = ? WHERE media_item_id = ? AND season_number = ? AND episode_number = ?`,
						now, *newFile, itemID, still.season, still.episode)
				}
			}
		}
	}

	changed := len(sources) != len(saved)
	if !changed {
		for k, v := range sources {
			if saved[k] != v {
				changed = true
				break
			}
		}
	}
	if changed {
		saveAssetSources(itemDir, sources)
	}
}

// assetFileOK reports whether the file exists and its magic bytes match the
// extension we asked the image host for (a WebP-in-.jpg would fail).
func assetFileOK(path, expected string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	head := make([]byte, 12)
	n, _ := f.Read(head)
	head = head[:n]
	switch expected {
	case "png":
		return bytes.HasPrefix(head, []byte{0x89, 'P', 'N', 'G'})
	default:
		return bytes.HasPrefix(head, []byte{0xFF, 0xD8})
	}
}

// normalizeImageBytes converts a non-matching payload to the requested format.
// Conversion needs a decoder, so an unexpected payload is stored as-is (the
// format check will retry it next refresh) rather than dropped.
func normalizeImageBytes(data []byte, png bool) []byte {
	if png && bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G'}) {
		return data
	}
	if !png && bytes.HasPrefix(data, []byte{0xFF, 0xD8}) {
		return data
	}
	return data
}

func writeAtomic(dest string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, dest)
}

// mirrorMediaDirAssets writes the scrape results into the media directory:
// entry images, the full NFO and per-episode thumb/NFO. It never deletes and
// only overwrites images when the asset is newer (or force).
func (s *Service) mirrorMediaDirAssets(ctx context.Context, itemID int64, rec *itemRecord, force bool, only string) {
	if s.AssetsRoot() == "" {
		return
	}
	files, err := s.itemFiles(ctx, itemID)
	if err != nil {
		return
	}
	rows := make([]itemFile, 0, len(files))
	for _, f := range files {
		if f.write && f.kind == rec.Kind {
			rows = append(rows, f)
		}
	}
	if len(rows) == 0 {
		return
	}
	itemDir := s.itemAssetDir(itemID)

	type entryInfo struct {
		dir     string
		library int64
		trusted bool
	}
	entries := map[string]*entryInfo{}
	for _, f := range rows {
		entry := entryDirOf(f.roots, f.path)
		if entry == "" {
			continue
		}
		info, ok := entries[entry]
		if !ok {
			info = &entryInfo{dir: entry, library: f.Library}
			entries[entry] = info
		}
		if fileTrusted(f) {
			info.trusted = true
		}
	}
	if len(entries) == 0 {
		return
	}

	var meta NFOWriteMeta
	var overview, tagline, contentRating, releaseDate, seriesName sql.NullString
	var runtime, voteCount sql.NullInt64
	var voteAverage sql.NullFloat64
	var genres, studios, countries, directors, cast sql.NullString
	var scrapedAt, nfoFingerprint, logoFile sql.NullString
	err = s.DB.SQL.QueryRowContext(ctx, `
SELECT overview, tagline, runtime_minutes, content_rating, release_date, vote_average, vote_count,
       series_name, genres, studios, origin_countries, directors, "cast", scraped_at, nfo_fingerprint, logo_file
FROM media_metadata WHERE media_item_id = ?`, itemID).
		Scan(&overview, &tagline, &runtime, &contentRating, &releaseDate, &voteAverage, &voteCount,
			&seriesName, &genres, &studios, &countries, &directors, &cast, &scrapedAt, &nfoFingerprint, &logoFile)
	if err != nil && err != sql.ErrNoRows {
		return
	}
	meta.Overview = nullStrPtr(overview)
	meta.Tagline = nullStrPtr(tagline)
	meta.ContentRating = nullStrPtr(contentRating)
	meta.ReleaseDate = nullStrPtr(releaseDate)
	meta.SeriesName = nullStrPtr(seriesName)
	meta.ScrapedAt = nullStrPtr(scrapedAt)
	meta.NfoFingerprint = nullStrPtr(nfoFingerprint)
	meta.ImageBaseURL = tmdb.ImageBaseURL()
	if runtime.Valid {
		v := int(runtime.Int64)
		meta.RuntimeMinutes = &v
	}
	if voteCount.Valid {
		v := int(voteCount.Int64)
		meta.VoteCount = &v
	}
	if voteAverage.Valid {
		v := voteAverage.Float64
		meta.VoteAverage = &v
	}
	meta.Genres = stringSliceOf(genres.String)
	meta.Studios = stringSliceOf(studios.String)
	meta.OriginCountries = stringSliceOf(countries.String)
	meta.Directors = stringSliceOf(directors.String)
	var castList []map[string]any
	_ = json.Unmarshal([]byte(cast.String), &castList)
	meta.Cast = castList
	// An item whose NFO has never been absorbed must not overwrite an existing
	// NFO: the archive holds none of the user's fields yet.
	meta.Absorbed = nfoFingerprint.Valid

	var seasons []SeasonProfile
	if rec.Kind == "tv" {
		rows, err := s.DB.SQL.QueryContext(ctx, `SELECT season_number, poster_file FROM media_season WHERE media_item_id = ? ORDER BY season_number`, itemID)
		if err == nil {
			for rows.Next() {
				var s SeasonProfile
				var poster sql.NullString
				if rows.Scan(&s.SeasonNumber, &poster) == nil {
					s.PosterPath = nullStrPtr(poster)
					seasons = append(seasons, s)
				}
			}
			_ = rows.Close()
		}
	}

	type episodeRow struct {
		season, episode      int
		name                 string
		overview, airDate    sql.NullString
		runtime              sql.NullInt64
		stillFile            sql.NullString
		nfoMirrorFingerprint sql.NullString
	}
	var episodes []episodeRow
	if rec.Kind == "tv" {
		rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT season_number, episode_number, name, overview, air_date, runtime_minutes, still_file, nfo_mirror_fingerprint
FROM media_episode WHERE media_item_id = ? ORDER BY season_number, episode_number`, itemID)
		if err == nil {
			for rows.Next() {
				var e episodeRow
				if rows.Scan(&e.season, &e.episode, &e.name, &e.overview, &e.airDate, &e.runtime, &e.stillFile, &e.nfoMirrorFingerprint) == nil {
					episodes = append(episodes, e)
				}
			}
			_ = rows.Close()
		}
	}
	episodeByUnit := map[[2]int]episodeRow{}
	for _, e := range episodes {
		episodeByUnit[[2]int{e.season, e.episode}] = e
	}

	logoPresent := logoFile.Valid && logoFile.String != ""
	var alignedNFO string
	var alignedEpisodes [][2]any
	for _, info := range entries {
		if st, err := os.Stat(info.dir); err != nil || !st.IsDir() {
			continue
		}
		if only == "" || only == "poster" {
			copyAsset(filepath.Join(itemDir, "poster.jpg"), filepath.Join(info.dir, "poster.jpg"), force)
		}
		if only == "" || only == "backdrop" {
			copyAsset(filepath.Join(itemDir, "backdrop.jpg"), filepath.Join(info.dir, "fanart.jpg"), force)
		}
		if (only == "" || only == "logo") && logoPresent {
			copyAsset(filepath.Join(itemDir, "logo.png"), filepath.Join(info.dir, "clearlogo.png"), force)
		}
		if rec.Kind == "tv" && only == "" {
			for _, season := range seasons {
				name := fmt.Sprintf("season%02d-poster.jpg", season.SeasonNumber)
				if season.SeasonNumber == 0 {
					name = "season-specials-poster.jpg"
				}
				copyAsset(filepath.Join(itemDir, fmt.Sprintf("season-%d.jpg", season.SeasonNumber)), filepath.Join(info.dir, name), force)
			}
		}
		if only == "" && info.trusted {
			if aligned := WriteFullNFO(info.dir, NFOWriteItem{
				Kind: rec.Kind, TMDBID: rec.TMDBID, Title: rec.Title,
				OriginalTitle: rec.OriginalTitle, Year: rec.Year, IMDBID: rec.IMDBID,
			}, &meta); aligned != nil && alignedNFO == "" {
				alignedNFO = *aligned
			}
		}
	}
	for _, f := range rows {
		episode, ok := episodeByUnit[[2]int{f.season, f.episode}]
		if !ok || f.contain == "bluray" || f.contain == "dvd" {
			continue
		}
		video := f.path
		if f.write && episode.stillFile.Valid && only == "" {
			copyAsset(filepath.Join(itemDir, fmt.Sprintf("s%02de%02d.jpg", f.season, f.episode)),
				strings.TrimSuffix(video, filepath.Ext(video))+"-thumb.jpg", force)
		}
		if only == "" && fileTrusted(f) {
			var runtimePtr *int
			if episode.runtime.Valid {
				v := int(episode.runtime.Int64)
				runtimePtr = &v
			}
			if aligned := WriteEpisodeNFO(NFOWriteEpisode{
				Video: video, Name: episode.name, SeasonNumber: f.season, EpisodeNumber: f.episode,
				Overview: nullStrPtr(episode.overview), AirDate: nullStrPtr(episode.airDate),
				RuntimeMinutes: runtimePtr, Absorbed: meta.Absorbed,
			}); aligned != nil {
				alignedEpisodes = append(alignedEpisodes, [2]any{[2]int{f.season, f.episode}, *aligned})
			}
		}
	}
	s.recordMirroredNFO(ctx, itemID, alignedNFO, alignedEpisodes)
}

func stringSliceOf(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var out []string
	_ = json.Unmarshal([]byte(raw), &out)
	return out
}

// fileTrusted reports whether this file's identity is trustworthy enough to
// write an NFO: a machine "resolved" conclusion must never be written back,
// because the identification chain reads NFOs as authoritative.
func fileTrusted(f itemFile) bool {
	if f.source == "imported" {
		return true
	}
	if !f.ident.Valid {
		return false
	}
	switch f.ident.String {
	case "manual", "path_tag", "nfo":
		return true
	}
	return false
}

// recordMirroredNFO stamps the fingerprints of the NFOs we just wrote, so the
// next refresh recognises them as our own copy instead of re-absorbing stale
// content over fresh TMDB data.
func (s *Service) recordMirroredNFO(ctx context.Context, itemID int64, entryNFO string, episodes [][2]any) {
	if entryNFO == "" && len(episodes) == 0 {
		return
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if entryNFO != "" {
		if fp := NFOFingerprint(entryNFO); fp != nil {
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET nfo_mirror_fingerprint = ? WHERE media_item_id = ? AND (nfo_mirror_fingerprint IS NULL OR nfo_mirror_fingerprint != ?)`,
				*fp, itemID, *fp)
		}
	}
	for _, pair := range episodes {
		unit, _ := pair[0].([2]int)
		path, _ := pair[1].(string)
		fp := NFOFingerprint(path)
		if fp == nil {
			continue
		}
		_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE media_episode SET updated_at = ?, nfo_mirror_fingerprint = ?
WHERE media_item_id = ? AND season_number = ? AND episode_number = ? AND (nfo_mirror_fingerprint IS NULL OR nfo_mirror_fingerprint != ?)`,
			now, *fp, itemID, unit[0], unit[1], *fp)
	}
}

// copyAsset mirrors one asset into the media directory: only when the asset is
// newer than the target (or force), never deleting anything.
func copyAsset(src, dest string, force bool) {
	srcInfo, err := os.Stat(src)
	if err != nil || srcInfo.IsDir() {
		return
	}
	if destInfo, err := os.Stat(dest); err == nil && !force {
		if !destInfo.ModTime().Before(srcInfo.ModTime()) {
			return
		}
	}
	data, err := os.ReadFile(src)
	if err != nil {
		return
	}
	_ = writeAtomic(dest, data)
}

// ArtworkCandidateView is one entry of the "change artwork" sheet.
type ArtworkCandidateView struct {
	FilePath    string   `json:"file_path"`
	PreviewURL  string   `json:"preview_url"`
	Width       *int     `json:"width"`
	Height      *int     `json:"height"`
	Language    *string  `json:"language"`
	VoteAverage *float64 `json:"vote_average"`
	VoteCount   *int     `json:"vote_count"`
	Source      string   `json:"source"`
	Likes       *int     `json:"likes"`
	Unlisted    bool     `json:"unlisted,omitempty"`
}

// ArtworkCandidatesView mirrors ArtworkCandidatesView.
type ArtworkCandidatesView struct {
	Posters         []ArtworkCandidateView `json:"posters"`
	Backdrops       []ArtworkCandidateView `json:"backdrops"`
	Logos           []ArtworkCandidateView `json:"logos"`
	CurrentPoster   *string                `json:"current_poster"`
	CurrentBackdrop *string                `json:"current_backdrop"`
	CurrentLogo     *string                `json:"current_logo"`
	PosterLocked    bool                   `json:"poster_locked"`
	BackdropLocked  bool                   `json:"backdrop_locked"`
	LogoLocked      bool                   `json:"logo_locked"`
	Fanart          string                 `json:"fanart"`
}

// ListArtworkCandidates mirrors media_scrape.list_artwork_candidates: the same
// ordering rules as the automatic picker, plus "what is actually in use".
func (s *Service) ListArtworkCandidates(ctx context.Context, itemID int64) (*ArtworkCandidatesView, error) {
	view := &ArtworkCandidatesView{
		Posters: []ArtworkCandidateView{}, Backdrops: []ArtworkCandidateView{},
		Logos: []ArtworkCandidateView{}, Fanart: "none",
	}
	rec, err := s.loadItemRecord(ctx, itemID)
	if err != nil {
		if err == sql.ErrNoRows {
			return view, nil
		}
		return nil, err
	}
	if rec.Source != "tmdb" {
		return view, nil
	}
	view.CurrentPoster = rec.PosterPath
	view.CurrentBackdrop = rec.BackdropPath
	if rec.LogoPath != nil && *rec.LogoPath != "" {
		view.CurrentLogo = rec.LogoPath
	}
	var originalLanguage sql.NullString
	var posterLocked, backdropLocked, logoLocked int
	_ = s.DB.SQL.QueryRowContext(ctx, `SELECT original_language, poster_locked, backdrop_locked, logo_locked FROM media_metadata WHERE media_item_id = ?`, itemID).
		Scan(&originalLanguage, &posterLocked, &backdropLocked, &logoLocked)
	view.PosterLocked = posterLocked != 0
	view.BackdropLocked = backdropLocked != 0
	view.LogoLocked = logoLocked != 0

	meta, err := s.scrapeMetaForItem(ctx, rec)
	if err != nil {
		return nil, err
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return nil, err
	}
	prefs := scrapeconf.EffectiveImagePrefs(setting)
	language := scrapeconf.EffectiveLanguage(setting)
	client := tmdb.New()

	imagesData, err := client.GetJSON(ctx, rec.Kind+"/"+strconv.FormatInt(rec.TMDBID, 10)+"/images", map[string]string{
		"include_image_language": scrapeconf.ImageLanguageParam(prefs, language),
	})
	if err != nil {
		return nil, err
	}
	origLang := deref(nullStrPtr(originalLanguage))
	posterLangs := resolveImageLangTokens(prefs.PosterLangs, language, origLang)
	backdropLangs := resolveImageLangTokens(prefs.BackdropLangs, language, origLang)
	posters, backdrops := listImageCandidates(imagesData, posterLangs, backdropLangs, prefs.PosterMinWidth, prefs.BackdropMinWidth, prefs.PosterSources, prefs.BackdropSources)
	logos := listLogoCandidates(imagesData, language, nullStrPtr(originalLanguage), prefs.LogoLangs, prefs.LogoSources)

	fanartImages, fanartState := s.artworkFanart(ctx, client, rec)
	view.Fanart = fanartState
	if fanartImages != nil {
		posters = append(posters, fanartImages.Posters...)
		backdrops = append(backdrops, fanartImages.Backdrops...)
		logos = append(logos, fanartImages.Logos...)
	}

	base := strings.TrimRight(tmdb.ImageBaseURL(), "/")
	toView := func(image map[string]any, previewSize string) ArtworkCandidateView {
		path := imageString(image, "file_path")
		fanartImage := tmdb.IsAbsoluteImage(path)
		preview := base + "/" + previewSize + path
		if fanartImage {
			preview = fanart.PreviewURL(path)
		}
		entry := ArtworkCandidateView{
			FilePath: path, PreviewURL: preview, Source: "tmdb",
			Width: intPtrOrNil(imageInt(image, "width")), Height: intPtrOrNil(imageInt(image, "height")),
			Language: nilIfBlank(imageString(image, "iso_639_1")),
		}
		if fanartImage {
			entry.Source = "fanart"
			entry.Likes = intPtrOrNil(imageInt(image, "likes"))
		} else {
			entry.VoteAverage = floatPtrOrNil(imageFloat(image, "vote_average"))
			entry.VoteCount = intPtrOrNil(imageInt(image, "vote_count"))
		}
		return entry
	}
	withCurrent := func(images []map[string]any, current *string, size string) []ArtworkCandidateView {
		out := make([]ArtworkCandidateView, 0, len(images)+1)
		for _, image := range images {
			if imageString(image, "file_path") != "" {
				out = append(out, toView(image, size))
			}
		}
		if current != nil && *current != "" {
			found := false
			for _, v := range out {
				if v.FilePath == *current {
					found = true
					break
				}
			}
			if !found {
				entry := toView(map[string]any{"file_path": *current}, size)
				entry.Unlisted = true
				out = append([]ArtworkCandidateView{entry}, out...)
			}
		}
		return out
	}
	view.Posters = withCurrent(posters, view.CurrentPoster, "w185")
	view.Backdrops = withCurrent(backdrops, view.CurrentBackdrop, "w300")
	view.Logos = withCurrent(logos, view.CurrentLogo, "w300")
	return view, nil
}

func intPtrOrNil(v int) *int {
	if v == 0 {
		return nil
	}
	return &v
}

func floatPtrOrNil(v float64) *float64 {
	if v == 0 {
		return nil
	}
	return &v
}

func nilIfBlank(v string) *string {
	if strings.TrimSpace(v) == "" {
		return nil
	}
	return &v
}

// artworkFanart fetches supplementary Fanart.tv candidates. Any failure only
// changes the reported state; TMDB candidates stay available.
func (s *Service) artworkFanart(ctx context.Context, client *tmdb.Client, rec *itemRecord) (*fanart.Images, string) {
	setting, err := scrapeconf.LoadFanart(ctx, s.Store)
	if err != nil || setting.APIKey == "" {
		return nil, "not_configured"
	}
	fc := fanart.New(setting.APIKey)
	var images *fanart.Images
	if rec.Kind == "movie" {
		images, err = fc.MovieImages(ctx, rec.TMDBID)
	} else {
		external, extErr := client.GetJSON(ctx, "tv/"+strconv.FormatInt(rec.TMDBID, 10)+"/external_ids", nil)
		if extErr != nil {
			return nil, "error"
		}
		tvdb := jsonInt(external, "tvdb_id")
		if tvdb == nil || *tvdb == 0 {
			return nil, "error"
		}
		images, err = fc.TVImages(ctx, int64(*tvdb))
	}
	if err != nil {
		if setting.KeyInvalid {
			return nil, "invalid"
		}
		return nil, "error"
	}
	if images.IsEmpty() {
		return nil, "ok"
	}
	return images, "ok"
}

// SelectArtwork mirrors media_scrape.select_artwork: pin the chosen image, lock
// it so refreshes leave it alone, and write it through to disk immediately.
// A nil path unlocks and restores automatic selection.
func (s *Service) SelectArtwork(ctx context.Context, itemID int64, kind string, filePath *string) (bool, error) {
	rec, err := s.loadItemRecord(ctx, itemID)
	if err != nil {
		if err == sql.ErrNoRows {
			return false, nil
		}
		return false, err
	}
	if rec.Source != "tmdb" {
		return false, nil
	}
	now := settings.FormatDBTime(time.Now().UTC())
	locked := 0
	if filePath != nil {
		locked = 1
	}
	var column, itemColumn string
	switch kind {
	case "poster":
		column, itemColumn = "poster_locked", "poster_path"
	case "logo":
		column, itemColumn = "logo_locked", "logo_path"
	default:
		column, itemColumn = "backdrop_locked", "backdrop_path"
	}
	if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE media_metadata SET updated_at = ?, `+column+` = ? WHERE media_item_id = ?`, now, locked, itemID); err != nil {
		return false, err
	}
	if filePath != nil {
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE media_item SET updated_at = ?, `+itemColumn+` = ? WHERE id = ?`, now, *filePath, itemID); err != nil {
			return false, err
		}
	}
	if filePath == nil {
		// Unlocked: the next refresh picks again by strategy. No TMDB call now.
		return true, nil
	}
	rec, err = s.loadItemRecord(ctx, itemID)
	if err != nil {
		return false, err
	}
	meta, err := s.scrapeMetaForItem(ctx, rec)
	if err != nil {
		return false, err
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return false, err
	}
	s.downloadItemAssets(ctx, itemID, rec, setting, true, kind, &ScrapeTally{})
	s.mirrorMediaDirAssets(ctx, itemID, rec, true, kind)
	return true, nil
}

// cleanOrphanItems deletes items that no longer belong to any library, have no
// subscription and carry no user data, together with their asset directories.
func (s *Service) CleanOrphanItems(ctx context.Context, itemIDs []int64) int {
	if len(itemIDs) == 0 {
		return 0
	}
	removed := 0
	for _, itemID := range itemIDs {
		var refs int
		_ = s.DB.SQL.QueryRowContext(ctx, `
SELECT
  (SELECT COUNT(*) FROM library_file WHERE media_item_id = ?)
+ (SELECT COUNT(*) FROM subscription WHERE media_item_id = ?)
+ (SELECT COUNT(*) FROM playback_state WHERE media_item_id = ?)
+ (SELECT COUNT(*) FROM watch_record WHERE media_item_id = ?)
+ (SELECT COUNT(*) FROM collection_item WHERE media_item_id = ?)
+ (SELECT COUNT(*) FROM media_share WHERE media_item_id = ?)`,
			itemID, itemID, itemID, itemID, itemID, itemID).Scan(&refs)
		if refs > 0 {
			continue
		}
		if res, err := s.DB.SQL.ExecContext(ctx, `DELETE FROM media_item WHERE id = ?`, itemID); err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				removed++
				_ = os.RemoveAll(s.itemAssetDir(itemID))
			}
		}
	}
	return removed
}

// LibraryRefreshTarget is one item the library-wide refresh will scrape.
type LibraryRefreshTarget struct {
	MediaItemID int64
	Title       string
}

// LibraryRefreshTargets mirrors _library_refresh_targets: items with a ledger
// row in this library, plus items whose scrape ownership resolves here.
func (s *Service) LibraryRefreshTargets(ctx context.Context, libraryID int64) ([]LibraryRefreshTarget, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT DISTINCT lf.media_item_id, mi.title FROM library_file lf JOIN media_item mi ON mi.id = lf.media_item_id
WHERE lf.library_id = ? ORDER BY lf.media_item_id`, libraryID)
	if err != nil {
		return nil, err
	}
	var targets []LibraryRefreshTarget
	seen := map[int64]bool{}
	for rows.Next() {
		var t LibraryRefreshTarget
		if err := rows.Scan(&t.MediaItemID, &t.Title); err != nil {
			_ = rows.Close()
			return nil, err
		}
		targets = append(targets, t)
		seen[t.MediaItemID] = true
	}
	_ = rows.Close()

	var kind string
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT kind FROM library WHERE id = ?`, libraryID).Scan(&kind); err != nil {
		if err == sql.ErrNoRows {
			return targets, nil
		}
		return nil, err
	}
	extra, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, title FROM media_item mi
WHERE mi.kind = ? AND mi.scrape_library_id = ? AND mi.id NOT IN (SELECT media_item_id FROM library_file WHERE media_item_id IS NOT NULL)
ORDER BY mi.id`, kind, libraryID)
	if err != nil {
		return nil, err
	}
	for extra.Next() {
		var t LibraryRefreshTarget
		if err := extra.Scan(&t.MediaItemID, &t.Title); err == nil && !seen[t.MediaItemID] {
			targets = append(targets, t)
		}
	}
	_ = extra.Close()
	sort.Slice(targets, func(i, j int) bool { return targets[i].MediaItemID < targets[j].MediaItemID })
	return targets, nil
}

// RefreshReport is one progress tick of a library-wide refresh: how many items
// are done, how many failed, and which item is being worked on right now with
// its current phase.
type RefreshReport struct {
	Done   int
	Total  int
	Failed int
	ItemID int64
	Title  string
	Phase  string
	Step   int
	Steps  int
	Active bool
}

// RefreshLibraryMetadata scrapes every target of one library in order,
// reporting per-item progress and honouring cancellation between items.
func (s *Service) RefreshLibraryMetadata(ctx context.Context, cancelled func() bool, targets []LibraryRefreshTarget, progress func(RefreshReport)) (int, error) {
	failed := 0
	done := 0
	for _, target := range targets {
		if ctx.Err() != nil {
			return failed, ctx.Err()
		}
		if cancelled != nil && cancelled() {
			return failed, nil
		}
		if progress != nil {
			progress(RefreshReport{Done: done, Total: len(targets), Failed: failed, ItemID: target.MediaItemID, Title: target.Title, Active: true})
		}
		onPhase := func(phase string) {
			if progress != nil {
				progress(RefreshReport{Done: done, Total: len(targets), Failed: failed, ItemID: target.MediaItemID, Title: target.Title, Phase: phase, Active: true})
			}
		}
		ok, err := s.ScrapeItem(ctx, target.MediaItemID, true, nil, onPhase)
		if err != nil || !ok {
			failed++
		}
		done++
		if progress != nil {
			progress(RefreshReport{Done: done, Total: len(targets), Failed: failed, ItemID: target.MediaItemID, Title: target.Title})
		}
	}
	return failed, nil
}

// RefreshItemMetadata re-scrapes one item on its own.
func (s *Service) RefreshItemMetadata(ctx context.Context, itemID int64) (bool, error) {
	return s.ScrapeItem(ctx, itemID, true, nil, nil)
}
