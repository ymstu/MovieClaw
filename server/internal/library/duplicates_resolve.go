package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Duplicate cleanup: keep one copy, move the rest into the recycle bin, or
// keep them all. Ported from services/library/duplicates.py (recycle_extras,
// resolve_unit) and duplicate_scan.py (resolve_group, forget_units).
//
// The disk work itself lives in TrashFile (delete.go); this file only decides
// which file survives, isolates each file's failure, and records the verdict.

// DuplicateResolveBatchLimit caps how many files one group cleanup removes.
// Mirrors BATCH_LIMIT in routes/library_duplicates.py.
const DuplicateResolveBatchLimit = 500

// duplicateRecycleReason is the trash_context reason for duplicate cleanup.
const duplicateRecycleReason = "duplicate_cleanup"

// DuplicateResolveFailure is one file the cleanup could not handle.
type DuplicateResolveFailure struct {
	ID       int64
	FileName string
	// MessageKey is the catalog key; Detail feeds keys that interpolate the
	// operating-system error text.
	MessageKey string
	Detail     string
}

// DuplicateResolveOutcome is the result of one cleanup decision.
type DuplicateResolveOutcome struct {
	Done       int
	Failed     []DuplicateResolveFailure
	LibraryIDs map[int64]bool
	Remaining  int
	// OversizedUnits counts units whose own file count exceeds the batch
	// limit: no batch can ever hold them, so only a per-unit decision works.
	OversizedUnits int
}

func newDuplicateResolveOutcome() *DuplicateResolveOutcome {
	return &DuplicateResolveOutcome{LibraryIDs: map[int64]bool{}}
}

// duplicateNote is the stored explanation of why one file was removed.
func duplicateNote(keep, gone *DupFile, bucket Bucket) string {
	if bucket == BucketIdentical {
		return i18n.T("zh-Hans", "library.recycle.noteDuplicateIdentical", map[string]any{"name": keep.FileName()})
	}
	return i18n.T("zh-Hans", "library.recycle.noteDuplicateVersion", map[string]any{
		"name":    keep.FileName(),
		"kept":    keep.QualityLabel,
		"removed": gone.QualityLabel,
	})
}

// strmMayPointTo returns the ledger rows the surviving strm file may be
// pointing at. A strm file is only a pointer, and its target is often the very
// cloud file another row in the unit describes: removing that row would let the
// expiry cleanup delete the file the strm needs.
func (s *Service) strmMayPointTo(ctx context.Context, unit *DupUnit, keep *DupFile) (map[int64]bool, error) {
	out := map[int64]bool{}
	if !strmIsStrm(keep.Row.FilePath) {
		return out, nil
	}
	var ids []int64
	for _, f := range unit.Files {
		if f == keep || strmIsStrm(f.Row.FilePath) {
			continue
		}
		ids = append(ids, f.Row.ID)
	}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT library_file_id FROM library_file_replica WHERE library_file_id IN (`+strings.Join(placeholders, ",")+`)`,
		args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// RecycleExtras keeps one file of the unit and moves the rest into the recycle
// bin. One file's failure never undoes another's success.
//
// includeKept decides what happens to rows the user marked "keep all": a
// per-file decision overrides that mark (they said keep only one this time),
// while a season/version decision leaves them alone.
func (s *Service) RecycleExtras(ctx context.Context, unit *DupUnit, keep *DupFile, trigger map[string]any, outcome *DuplicateResolveOutcome, includeKept bool) error {
	onDrive, err := s.strmMayPointTo(ctx, unit, keep)
	if err != nil {
		return err
	}
	for _, f := range unit.Files {
		if f == keep || (f.Kept() && !includeKept) {
			continue
		}
		outcome.LibraryIDs[f.Row.LibraryID] = true
		// The display name is captured up front so a failure branch never has to
		// touch the row it just failed on.
		fileID, fileName := f.Row.ID, f.FileName()
		if onDrive[fileID] {
			outcome.Failed = append(outcome.Failed, DuplicateResolveFailure{
				ID: fileID, FileName: fileName, MessageKey: "library.duplicates.strmTarget",
			})
			continue
		}
		result, err := s.TrashFile(ctx, fileID, duplicateRecycleReason, trigger, duplicateNote(keep, f, unit.Bucket))
		if err != nil {
			outcome.Failed = append(outcome.Failed, DuplicateResolveFailure{
				ID: fileID, FileName: fileName,
				MessageKey: "library.duplicates.recycleFailed", Detail: err.Error(),
			})
			continue
		}
		if result == "already_gone" {
			// The file is not on disk, so the row would keep describing something
			// that no longer exists.
			if _, err := s.DB.SQL.ExecContext(ctx, `DELETE FROM library_file WHERE id = ?`, fileID); err != nil {
				outcome.Failed = append(outcome.Failed, DuplicateResolveFailure{
					ID: fileID, FileName: fileName,
					MessageKey: "library.duplicates.recycleFailed", Detail: err.Error(),
				})
				continue
			}
		}
		outcome.Done++
	}
	return nil
}

// ResolveDuplicateUnit applies one unit/season decision.
//
// keep is a file id (keep that copy of this episode, removing even rows marked
// "keep all"), a version key (keep that version across the season, falling back
// to the suggestion where the version is missing), or "all" (mark every row
// kept and touch nothing).
//
// The season is re-detected first: the list was computed minutes ago and a scan
// or an upgrade may have changed the file set. Deciding from a stale conclusion
// would delete files the user never saw.
func (s *Service) ResolveDuplicateUnit(ctx context.Context, mediaItemID int64, seasonNumber int, episodeNumber *int, keep any, trigger map[string]any) (*DuplicateResolveOutcome, error) {
	season := seasonNumber
	report, err := s.DetectDuplicates(ctx, DuplicateDetectOptions{
		MediaItemID:   &mediaItemID,
		SeasonNumber:  &season,
		EpisodeNumber: episodeNumber,
	}, nil)
	if err != nil {
		return nil, err
	}
	units := make([]*DupUnit, 0, len(report.Items))
	for _, item := range report.Items {
		for _, s := range item.Seasons {
			units = append(units, s.Units...)
		}
	}
	if len(units) == 0 {
		return nil, apperr.NotFound("library.duplicates.unitChanged", nil)
	}

	outcome := newDuplicateResolveOutcome()
	if key, ok := keep.(string); ok && key == "all" {
		now := settings.FormatDBTime(time.Now().UTC())
		for _, unit := range units {
			for _, f := range unit.Files {
				if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET kept_at = ? WHERE id = ?`, now, f.Row.ID); err != nil {
					return nil, err
				}
				outcome.LibraryIDs[f.Row.LibraryID] = true
				outcome.Done++
			}
		}
		return outcome, nil
	}

	if fileID, ok := keep.(int64); ok {
		if episodeNumber == nil && len(units) != 1 {
			return nil, apperr.BadRequest("library.duplicates.episodeRequired", nil)
		}
		unit := units[0]
		var target *DupFile
		for _, f := range unit.Files {
			if f.Row.ID == fileID {
				target = f
				break
			}
		}
		if target == nil {
			return nil, apperr.NotFound("library.duplicates.fileChanged", nil)
		}
		if err := s.RecycleExtras(ctx, unit, target, trigger, outcome, true); err != nil {
			return nil, err
		}
		return outcome, nil
	}

	// Keep one version across the season.
	versionKey, _ := keep.(string)
	found := false
	for _, unit := range units {
		for _, f := range unit.Files {
			if f.VersionKey == versionKey {
				found = true
				break
			}
		}
	}
	if !found {
		return nil, apperr.NotFound("library.duplicates.versionChanged", nil)
	}
	for _, unit := range units {
		var target *DupFile
		for _, f := range unit.Files {
			if f.VersionKey == versionKey {
				target = f
				break
			}
		}
		if target == nil {
			target = unit.SuggestedFile()
		}
		if target == nil {
			continue
		}
		if err := s.RecycleExtras(ctx, unit, target, trigger, outcome, false); err != nil {
			return nil, err
		}
	}
	return outcome, nil
}

// duplicateGroupRow is one conclusion row read for a group decision.
type duplicateGroupRow struct {
	duplicateUnitRow
	ExtraFiles int
	ExtraBytes int64
}

// ResolveDuplicateGroup applies one tier/group decision.
//
// keepAll marks every unit kept and drops its conclusion rows; there is no
// batch limit because nothing is removed. Otherwise the rows are cleaned in
// extra_bytes order within a file budget: a unit that does not fit is skipped
// and the scan continues, so one huge unit can never starve every unit behind
// it.
func (s *Service) ResolveDuplicateGroup(ctx context.Context, tier string, reviewKind *string, libraryID *int64, keepAll bool, trigger map[string]any, batchLimit int) (*DuplicateResolveOutcome, error) {
	query := `
SELECT id, library_id, media_item_id, season_number, episode_number, bucket, file_ids,
       suggested_file_id, suggest_reason, extra_files, extra_bytes
FROM library_duplicate_unit WHERE tier = ?`
	args := []any{tier}
	if reviewKind != nil {
		query += ` AND review_kind = ?`
		args = append(args, *reviewKind)
	}
	if libraryID != nil {
		query += ` AND library_id = ?`
		args = append(args, *libraryID)
	}
	query += ` ORDER BY extra_bytes DESC, id`
	rows, err := s.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	var groupRows []duplicateGroupRow
	for rows.Next() {
		var row duplicateGroupRow
		var fileIDsRaw string
		var suggested sql.NullInt64
		var reason sql.NullString
		if err := rows.Scan(&row.ID, &row.LibraryID, &row.MediaItemID, &row.SeasonNumber,
			&row.EpisodeNumber, &row.Bucket, &fileIDsRaw, &suggested, &reason,
			&row.ExtraFiles, &row.ExtraBytes); err != nil {
			_ = rows.Close()
			return nil, err
		}
		_ = json.Unmarshal([]byte(fileIDsRaw), &row.FileIDs)
		row.SuggestedID = suggested.Int64
		row.SuggestReason = nullStrPtr(reason)
		groupRows = append(groupRows, row)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	outcome := newDuplicateResolveOutcome()
	if len(groupRows) == 0 {
		return outcome, nil
	}

	if keepAll {
		unitRows := make([]duplicateUnitRow, 0, len(groupRows))
		for _, row := range groupRows {
			unitRows = append(unitRows, row.duplicateUnitRow)
		}
		units, _, err := s.hydrateDuplicateUnits(ctx, unitRows)
		if err != nil {
			return nil, err
		}
		now := settings.FormatDBTime(time.Now().UTC())
		var resolved []int64
		for _, row := range groupRows {
			unitList := units[row.MediaItemID]
			matched := false
			for _, unit := range unitList {
				if unit.SeasonNumber != row.SeasonNumber || unit.EpisodeNumber != row.EpisodeNumber {
					continue
				}
				matched = true
				for _, f := range unit.Files {
					if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET kept_at = ? WHERE id = ?`, now, f.Row.ID); err != nil {
						return nil, err
					}
					outcome.LibraryIDs[f.Row.LibraryID] = true
					outcome.Done++
				}
			}
			if matched {
				resolved = append(resolved, row.ID)
			}
		}
		if err := s.deleteDuplicateUnits(ctx, resolved); err != nil {
			return nil, err
		}
		return outcome, nil
	}

	// Cut out one batch's worth of rows first, hydrating only those.
	todo := make([]duplicateGroupRow, 0, len(groupRows))
	budget := batchLimit
	for _, row := range groupRows {
		if row.ExtraFiles > budget {
			outcome.Remaining += row.ExtraFiles
			if row.ExtraFiles > batchLimit {
				outcome.OversizedUnits++
			}
			continue
		}
		todo = append(todo, row)
		budget -= row.ExtraFiles
	}
	unitRows := make([]duplicateUnitRow, 0, len(todo))
	for _, row := range todo {
		unitRows = append(unitRows, row.duplicateUnitRow)
	}
	units, _, err := s.hydrateDuplicateUnits(ctx, unitRows)
	if err != nil {
		return nil, err
	}

	budget = batchLimit
	var resolved []int64
	for _, row := range todo {
		var unit *DupUnit
		for _, candidate := range units[row.MediaItemID] {
			if candidate.SeasonNumber == row.SeasonNumber && candidate.EpisodeNumber == row.EpisodeNumber {
				unit = candidate
				break
			}
		}
		if unit == nil { // stale conclusion: never delete from a stale one
			continue
		}
		extras := unit.Extras()
		if len(extras) == 0 {
			resolved = append(resolved, row.ID)
			continue
		}
		if len(extras) > budget {
			outcome.Remaining += len(extras)
			continue
		}
		target := unit.SuggestedFile()
		if target == nil {
			continue
		}
		before := outcome.Done
		if err := s.RecycleExtras(ctx, unit, target, trigger, outcome, false); err != nil {
			return nil, err
		}
		budget -= len(extras)
		// A unit where nothing could be removed keeps its conclusion row: the
		// files are untouched, so it is still undecided.
		if outcome.Done > before {
			resolved = append(resolved, row.ID)
		}
	}
	if err := s.deleteDuplicateUnits(ctx, resolved); err != nil {
		return nil, err
	}
	return outcome, nil
}

func (s *Service) deleteDuplicateUnits(ctx context.Context, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, 0, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args = append(args, id)
	}
	_, err := s.DB.SQL.ExecContext(ctx,
		`DELETE FROM library_duplicate_unit WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	return err
}

// ForgetDuplicateUnits drops the conclusion rows of a decided unit so the
// summary shrinks without a rescan.
func (s *Service) ForgetDuplicateUnits(ctx context.Context, mediaItemID int64, seasonNumber *int, episodeNumber *int) error {
	query := `DELETE FROM library_duplicate_unit WHERE media_item_id = ?`
	args := []any{mediaItemID}
	if seasonNumber != nil {
		query += ` AND season_number = ?`
		args = append(args, *seasonNumber)
	}
	if episodeNumber != nil {
		query += ` AND episode_number = ?`
		args = append(args, *episodeNumber)
	}
	_, err := s.DB.SQL.ExecContext(ctx, query, args...)
	return err
}
