package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Identity reconciliation after an identifier upgrade. A row stamped with an
// older resolver version is re-run through the chain; a different conclusion is
// only *suggested* (never applied), because the new chain can be wrong too and
// silently flipping a correct identity is worse than asking.

// reviewDue reports whether a row's machine conclusion predates the current
// resolver. Manual identities are never reviewed.
func reviewDue(identitySource sql.NullString, resolvedVersion sql.NullInt64) bool {
	if identitySource.Valid && identitySource.String == identityManual {
		return false
	}
	return resolvedVersion.Int64 < resolverVersion
}

// reviewIdentity re-runs the chain for one identified row and reconciles it.
func (s *Service) reviewIdentity(ctx context.Context, meta *LibraryRoots, f scanFile, rowID int64, currentItem sql.NullInt64, now string, nowYear int, sum *ScanSummary) error {
	identified, result, err := s.identifyScanned(ctx, meta, f, strings.TrimPrefix(strings.ToLower(filepath.Ext(f.path)), "."), nowYear)
	if err != nil {
		return err
	}
	if result == nil || result.TMDBID == 0 {
		switch identified.Code {
		case codeTMDBUnreachable:
			return nil // network failure: no stamp, retry next scan
		case codeKindMismatch:
			// The library itself is wrong; a review suggestion cannot help.
			sum.KindMismatched++
			return nil
		}
		// No confident conclusion: keep the existing identity and stamp it.
		sum.Reviewed++
		_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET resolved_version = ?, updated_at = ? WHERE id = ?`,
			resolverVersion, now, rowID)
		return err
	}

	var itemID int64
	if !identified.Provisional {
		itemID, err = s.storeIdentifiedItem(ctx, meta, *result)
		if err != nil {
			return err
		}
	}
	sum.Reviewed++
	if itemID > 0 && itemID != currentItem.Int64 {
		var title string
		var tmdbID, year sql.NullInt64
		var poster sql.NullString
		_ = s.DB.SQL.QueryRowContext(ctx, `SELECT title, tmdb_id, year, poster_path FROM media_item WHERE id = ?`, itemID).
			Scan(&title, &tmdbID, &year, &poster)
		suggestion := map[string]any{
			"media_item_id": itemID, "title": title,
			"tmdb_id": nil, "year": nil, "poster_path": nil,
		}
		if tmdbID.Valid {
			suggestion["tmdb_id"] = tmdbID.Int64
		}
		if year.Valid {
			suggestion["year"] = year.Int64
		}
		if poster.Valid && poster.String != "" {
			suggestion["poster_path"] = poster.String
		}
		raw, _ := json.Marshal(suggestion)
		sum.ReviewFlagged++
		_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET resolved_version = ?, review_suggestion = ?, updated_at = ? WHERE id = ?`,
			resolverVersion, string(raw), now, rowID)
		return err
	}
	_, err = s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET resolved_version = ?, review_suggestion = NULL, identity_source = ?, updated_at = ? WHERE id = ?`,
		resolverVersion, identified.IdentitySrc, now, rowID)
	return err
}

// retryIdentified re-runs the chain for a row that carries a provisional local
// identity. A success promotes the row (re-anchoring it when the item changes);
// a failure only refreshes the recorded reason so the queue stays truthful.
func (s *Service) retryIdentified(ctx context.Context, meta *LibraryRoots, f scanFile, rowID int64, now string, nowYear int, sum *ScanSummary) error {
	identified, result, err := s.identifyScanned(ctx, meta, f, strings.TrimPrefix(strings.ToLower(filepath.Ext(f.path)), "."), nowYear)
	if err != nil {
		return err
	}
	if result == nil || result.TMDBID == 0 || identified.Provisional {
		reason, message, candidates := any(nil), any(nil), any(nil)
		if identified.Reason != "" {
			reason = identified.Reason
		}
		if identified.ReasonMessage != nil {
			message = jsonText(identified.ReasonMessage)
		}
		if len(identified.Candidates) > 0 {
			candidates = jsonText(identified.Candidates)
		}
		code := any(nil)
		if identified.Code != "" {
			code = identified.Code
		}
		_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET unidentified_code = ?, unidentified_reason = ?, unidentified_message = ?,
  unidentified_candidates = ?, season_number = ?, episode_number = ?, updated_at = ?
WHERE id = ?`, code, reason, message, candidates, identified.Season, identified.Episode, now, rowID)
		return err
	}

	itemID, err := s.storeIdentifiedItem(ctx, meta, *result)
	if err != nil {
		return err
	}
	var previous sql.NullInt64
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT media_item_id FROM library_file WHERE id = ?`, rowID).Scan(&previous); err != nil && err != sql.ErrNoRows {
		return err
	}
	if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET media_item_id = ?, season_number = ?, episode_number = ?,
  unidentified_code = NULL, unidentified_reason = NULL, unidentified_message = NULL,
  unidentified_candidates = NULL, review_suggestion = NULL, identity_source = ?, resolved_version = ?,
  updated_at = ?
WHERE id = ?`, itemID, identified.Season, identified.Episode, identified.IdentitySrc, resolverVersion, now, rowID); err != nil {
		return err
	}
	sum.Identified++
	if previous.Valid && previous.Int64 != itemID {
		s.CleanOrphanItems(ctx, []int64{previous.Int64})
	}
	return nil
}

// ReidentifyPreview is the read-only first phase of "fix the identification":
// the chain is re-run and grouped by conclusion. Nothing is written except the
// media_item rows the conclusions need for display.
type ReidentifyPreview struct {
	Current        ReviewItemView    `json:"current"`
	Movie          bool              `json:"movie"`
	Groups         []ReidentifyGroup `json:"groups"`
	SkippedMissing int               `json:"skipped_missing"`
	PinnedIdentity bool              `json:"pinned_identity"`
	Unreachable    bool              `json:"unreachable"`
	SearchSeed     string            `json:"search_seed"`
	Errors         []string          `json:"-"`
}

// ReidentifyGroup is one conclusion shared by one or more files.
type ReidentifyGroup struct {
	Key            string            `json:"key"`
	Outcome        ReidentifyOutcome `json:"outcome"`
	FileIDs        []int64           `json:"file_ids"`
	FileCount      int               `json:"file_count"`
	TotalSizeBytes int64             `json:"total_size_bytes"`
	SampleNames    []string          `json:"sample_names"`
}

// ReidentifyOutcome is the conclusion of one group: an item, or a failure with
// the candidates a human should pick from.
type ReidentifyOutcome struct {
	MediaItemID   int64                       `json:"media_item_id"`
	TMDBID        *int64                      `json:"tmdb_id"`
	Title         *string                     `json:"title"`
	Year          *int                        `json:"year"`
	PosterURL     *string                     `json:"poster_url"`
	Source        *string                     `json:"source"`
	SameAsCurrent bool                        `json:"same_as_current"`
	Reason        *string                     `json:"reason"`
	Code          *string                     `json:"code"`
	Candidates    []UnidentifiedCandidateView `json:"candidates"`
}

// ReidentifyResult is what one item re-identification changed.
type ReidentifyResult struct {
	LibraryID      int64    `json:"-"`
	MediaItemID    int64    `json:"-"`
	Total          int      `json:"total"`
	Identified     int      `json:"identified"`
	Unidentified   int      `json:"unidentified"`
	SkippedMissing int      `json:"skipped_missing"`
	KeptOnError    int      `json:"kept_on_error"`
	NewMediaItemID *int64   `json:"new_media_item_id"`
	NewTitle       *string  `json:"new_title"`
	Changed        bool     `json:"changed"`
	PinnedIdentity bool     `json:"pinned_identity"`
	Message        string   `json:"message"`
	Errors         []string `json:"-"`
}

// reidentifyRow is one in-place ledger row of an item.
type reidentifyRow struct {
	ID        int64
	FilePath  string
	State     string
	SizeBytes int64
	Season    int
	Episode   int
	Container sql.NullString
}

func (s *Service) itemRows(ctx context.Context, libraryID, itemID int64) ([]reidentifyRow, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, file_path, state, size_bytes, season_number, episode_number, container
FROM library_file WHERE library_id = ? AND media_item_id = ? ORDER BY id`, libraryID, itemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []reidentifyRow
	for rows.Next() {
		var r reidentifyRow
		if err := rows.Scan(&r.ID, &r.FilePath, &r.State, &r.SizeBytes, &r.Season, &r.Episode, &r.Container); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PreviewReidentify mirrors preview_reidentify: re-run the chain for every
// in-place file of an item, group by conclusion, change no ledger row.
func (s *Service) PreviewReidentify(ctx context.Context, libraryID, itemID int64) (*ReidentifyPreview, error) {
	meta, err := s.Meta(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, nil
	}
	preview := &ReidentifyPreview{
		Movie: meta.Kind == "movie", Groups: []ReidentifyGroup{}, Errors: []string{},
	}
	if current, err := s.reviewItem(ctx, itemID); err == nil && current != nil {
		preview.Current = *current
	} else {
		preview.Current = ReviewItemView{MediaItemID: itemID}
	}
	if meta.Kind != "movie" && meta.Kind != "tv" {
		preview.Errors = append(preview.Errors, storedText("library.scan.localLibrary", map[string]any{"name": meta.Name}))
		return preview, nil
	}
	rows, err := s.itemRows(ctx, libraryID, itemID)
	if err != nil {
		return nil, err
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return nil, err
	}
	currentItemID := itemID
	client := s.tmdbClient(ctx)
	nowYear := time.Now().UTC().Year()
	grouped := map[string]*ReidentifyGroup{}
	order := []string{}
	for _, row := range rows {
		if row.State != "in_place" {
			preview.SkippedMissing++
			continue
		}
		root := ""
		for _, candidate := range meta.RootPaths {
			if pathUnderRoot(row.FilePath, candidate) {
				root = filepath.Clean(candidate)
				break
			}
		}
		if root == "" && meta.IsVirtual {
			root = filepath.Join("/virtual", strconv.FormatInt(meta.ID, 10))
		}
		if root == "" {
			root = filepath.Dir(row.FilePath)
		}
		isDisc := row.Container.String == "bluray" || row.Container.String == "dvd"
		if id, _ := pinnedTMDBID(root, row.FilePath, entryNFO(meta.Kind, root, row.FilePath, isDisc)); id > 0 {
			preview.PinnedIdentity = true
		}
		if preview.SearchSeed == "" {
			if evidence := guessEvidence(meta.Kind, root, row.FilePath, isDisc, nowYear); evidence != nil {
				preview.SearchSeed = evidence.Title
			}
		}
		result := identifyFile(ctx, client, meta.Kind, root, row.FilePath, isDisc, setting, nowYear, nil)
		if result.TMDBID == 0 && result.Code == codeTMDBUnreachable {
			preview.Unreachable = true
		}
		key := "none:" + result.Code
		var resolved int64
		if result.TMDBID > 0 {
			resolved, err = s.storeIdentifiedItem(ctx, meta, result)
			if err != nil {
				return nil, err
			}
			key = fmt.Sprintf("item:%d", resolved)
		}
		group := grouped[key]
		if group == nil {
			itemID := resolved
			group = &ReidentifyGroup{
				Key: key, FileIDs: []int64{}, SampleNames: []string{},
				Outcome: ReidentifyOutcome{
					MediaItemID:   itemID,
					SameAsCurrent: itemID > 0 && itemID == currentItemID,
					Source:        optionalString(result.Source),
					Reason:        optionalString(result.Reason),
					Code:          optionalString(result.Code),
					Candidates:    candidatesOf(jsonText(result.Candidates)),
				},
			}
			if itemID > 0 {
				if view, err := s.reviewItem(ctx, itemID); err == nil && view != nil {
					group.Outcome.TMDBID = view.TMDBID
					title := view.Title
					group.Outcome.Title = &title
					group.Outcome.Year = view.Year
				}
				var poster sql.NullString
				_ = s.DB.SQL.QueryRowContext(ctx, `SELECT poster_path FROM media_item WHERE id = ?`, itemID).Scan(&poster)
				group.Outcome.PosterURL = tmdbPreviewURL(nullStrPtr(poster))
			}
			grouped[key] = group
			order = append(order, key)
		}
		group.FileIDs = append(group.FileIDs, row.ID)
		group.FileCount++
		group.TotalSizeBytes += row.SizeBytes
		if len(group.SampleNames) < 3 {
			group.SampleNames = append(group.SampleNames, filepath.Base(row.FilePath))
		}
	}
	sort.SliceStable(order, func(i, j int) bool {
		return grouped[order[i]].FileCount > grouped[order[j]].FileCount
	})
	for _, key := range order {
		preview.Groups = append(preview.Groups, *grouped[key])
	}
	return preview, nil
}

func optionalString(v string) *string {
	if v == "" {
		return nil
	}
	return &v
}

// ReidentifyItem mirrors reidentify_item: re-run the full chain for every
// in-place file of an item and update the rows in place. A TMDB outage keeps
// the existing identity (the user asked for a re-scrape, not a wipe).
func (s *Service) ReidentifyItem(ctx context.Context, libraryID, itemID int64) (*ReidentifyResult, error) {
	result := &ReidentifyResult{LibraryID: libraryID, MediaItemID: itemID, Errors: []string{}}
	meta, err := s.Meta(ctx, libraryID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		result.Errors = append(result.Errors, storedText("library.scan.libraryMissing", nil))
		return result, nil
	}
	rows, err := s.itemRows(ctx, libraryID, itemID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		result.Errors = append(result.Errors, storedText("library.scan.noLedgerFiles", nil))
		return result, nil
	}
	if meta.Kind != "movie" && meta.Kind != "tv" {
		result.Errors = append(result.Errors, storedText("library.scan.localLibrary", map[string]any{"name": meta.Name}))
		return result, nil
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return nil, err
	}
	client := s.tmdbClient(ctx)
	nowYear := time.Now().UTC().Year()
	now := settings.FormatDBTime(time.Now().UTC())
	newIDs := map[int64]bool{}
	displaced := map[int64]bool{}
	for _, row := range rows {
		if row.State != "in_place" {
			result.SkippedMissing++
			continue
		}
		result.Total++
		root := ""
		for _, candidate := range meta.RootPaths {
			if pathUnderRoot(row.FilePath, candidate) {
				root = filepath.Clean(candidate)
				break
			}
		}
		if root == "" && meta.IsVirtual {
			root = filepath.Join("/virtual", strconv.FormatInt(meta.ID, 10))
		}
		if root == "" {
			root = filepath.Dir(row.FilePath)
		}
		isDisc := row.Container.String == "bluray" || row.Container.String == "dvd"
		if id, _ := pinnedTMDBID(root, row.FilePath, entryNFO(meta.Kind, root, row.FilePath, isDisc)); id > 0 {
			result.PinnedIdentity = true
		}
		chain := identifyFile(ctx, client, meta.Kind, root, row.FilePath, isDisc, setting, nowYear, nil)
		if chain.TMDBID == 0 && chain.Code == codeTMDBUnreachable {
			result.KeptOnError++
			continue
		}
		var evidence *LocalEvidence
		if chain.TMDBID > 0 {
			evidence = chain.Evidence
			knownSeasons, _ := s.knownSeasons(ctx, meta.Kind, chain.TMDBID)
			if season, episode, ok := resolveUnit(meta.Kind, row.FilePath, isDisc, evidence, knownSeasons); ok {
				row.Season, row.Episode = season, episode
			}
		}
		var newItem int64
		if chain.TMDBID > 0 {
			if newItem, err = s.storeIdentifiedItem(ctx, meta, chain); err != nil {
				return nil, err
			}
			newIDs[newItem] = true
			result.Identified++
		} else {
			result.Unidentified++
		}
		if newItem > 0 && newItem != itemID {
			displaced[itemID] = true
		}
		var code, reason, message, candidates, identitySource, resolved any
		if chain.TMDBID > 0 {
			identitySource, resolved = chain.Source, resolverVersion
		} else {
			if chain.Code != "" {
				code = chain.Code
			}
			if chain.Reason != "" {
				reason = chain.Reason
			}
			if chain.ReasonMessage != nil {
				message = jsonText(chain.ReasonMessage)
			}
			if len(chain.Candidates) > 0 {
				candidates = jsonText(chain.Candidates)
			}
		}
		var itemArg any
		if newItem > 0 {
			itemArg = newItem
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET media_item_id = ?, season_number = ?, episode_number = ?,
  unidentified_code = ?, unidentified_reason = ?, unidentified_message = ?, unidentified_candidates = ?,
  identity_source = ?, resolved_version = ?, review_suggestion = NULL, updated_at = ?
WHERE id = ?`, itemArg, row.Season, row.Episode, code, reason, message, candidates,
			identitySource, resolved, now, row.ID); err != nil {
			return nil, err
		}
	}
	if len(newIDs) == 1 {
		for id := range newIDs {
			result.NewMediaItemID = &id
			result.Changed = id != itemID
			var title sql.NullString
			_ = s.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, id).Scan(&title)
			result.NewTitle = nullStrPtr(title)
		}
	} else if len(newIDs) > 1 {
		// Split across several items (a show directory holding another show):
		// there is no single target to jump to.
		result.Changed = true
	}
	if err := s.RefreshStats(ctx, libraryID); err != nil {
		return nil, err
	}
	if len(displaced) > 0 {
		orphans := make([]int64, 0, len(displaced))
		for id := range displaced {
			orphans = append(orphans, id)
		}
		s.CleanOrphanItems(ctx, orphans)
	}
	result.Message = reidentifyMessage(result)
	return result, nil
}

// reidentifyMessage renders the outcome the way the detail page phrases it.
func reidentifyMessage(result *ReidentifyResult) string {
	separator := i18n.T("zh-Hans", "common.list.issueSeparator", nil)
	var message string
	switch {
	case result.Total > 0 && result.KeptOnError == result.Total:
		message = i18n.T("zh-Hans", "library.operations.reidentifyNetworkFailed", nil)
	case result.Changed && result.NewMediaItemID != nil:
		message = i18n.T("zh-Hans", "library.operations.reidentified", map[string]any{"title": deref(result.NewTitle)})
	case result.Changed:
		message = i18n.T("zh-Hans", "library.operations.reidentifiedMultiple", nil)
	case result.Total > 0 && result.Identified == result.Total:
		message = i18n.T("zh-Hans", "library.operations.identityUnchanged", nil)
		if result.PinnedIdentity {
			message += i18n.T("zh-Hans", "library.operations.identityPinned", nil)
		}
	default:
		message = i18n.T("zh-Hans", "library.operations.identityNotFound", nil)
	}
	if result.Unidentified > 0 && result.Identified > 0 {
		message += separator + i18n.T("zh-Hans", "library.operations.unidentifiedFiles", map[string]any{"count": result.Unidentified})
	}
	if result.KeptOnError > 0 && result.KeptOnError != result.Total {
		message += separator + i18n.T("zh-Hans", "library.operations.keptOnError", map[string]any{"count": result.KeptOnError})
	}
	return message
}
