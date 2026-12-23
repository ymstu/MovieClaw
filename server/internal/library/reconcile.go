package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Root path reconciliation ports the ledger-repair side of Python scan.py:
// relinking rows after a root alias/mount-prefix change, collapsing rows left
// under a removed root, and previewing the impact without touching disk or DB.

type sqlExecutor interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// RootPathReconcilePreview mirrors PathReconcilePreviewView.
type RootPathReconcilePreview struct {
	LibraryID                 int64    `json:"library_id"`
	OldRoot                   string   `json:"old_root"`
	NewRoot                   string   `json:"new_root"`
	SamePathCandidates        int      `json:"same_path_candidates"`
	SafeMerges                int      `json:"safe_merges"`
	MarkedMissing             int      `json:"marked_missing"`
	Conflicts                 []string `json:"conflicts"`
	Unconfirmed               []string `json:"unconfirmed"`
	OldRowsToDeleteFromLedger int      `json:"old_rows_to_delete_from_ledger"`
	DiskFilesToDelete         int      `json:"disk_files_to_delete"`
}

type ledgerRow struct {
	ID                     int64
	LibraryID              int64
	MediaItemID            sql.NullInt64
	SeasonNumber           int
	EpisodeNumber          int
	FilePath               string
	SizeBytes              int64
	Container              any
	Resolution             any
	VideoCodec             any
	HDR                    any
	BitDepth               any
	DurationSeconds        any
	BitRate                any
	FrameRate              any
	ColorSpace             any
	MediaSource            any
	ReleaseGroup           any
	ReleaseName            any
	Source                 string
	SiteID                 any
	TorrentID              any
	MissingSince           sql.NullString
	UnidentifiedReason     any
	UnidentifiedMessage    any
	UnidentifiedCode       sql.NullString
	UnidentifiedCandidates any
	IdentitySource         sql.NullString
	ResolvedVersion        sql.NullInt64
	ReviewSuggestion       any
	IgnoredAt              sql.NullString
	KeptAt                 sql.NullString
	FileMtimeNS            sql.NullInt64
	ExternalSubtitles      any
	AudioStreams           any
	SubtitleStreams        any
	State                  string
	MediaSourceManual      bool
	Origin                 any
	LocalBytes             bool
}

const ledgerSelectColumns = `id, library_id, media_item_id, season_number, episode_number, file_path,
	size_bytes, container, resolution, video_codec, hdr, bit_depth, duration_seconds, bit_rate,
	frame_rate, color_space, media_source, release_group, release_name, source, site_id, torrent_id,
	missing_since, unidentified_reason, unidentified_message, unidentified_code,
	unidentified_candidates, identity_source, resolved_version, review_suggestion, ignored_at,
	kept_at, file_mtime_ns, external_subtitles, audio_streams, subtitle_streams, state,
	media_source_manual, origin, local_bytes`

func loadLedgerRows(ctx context.Context, q sqlExecutor, libID int64) ([]*ledgerRow, error) {
	rows, err := q.QueryContext(ctx, `SELECT `+ledgerSelectColumns+`
FROM library_file WHERE library_id = ? AND state != 'trashed' ORDER BY id`, libID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*ledgerRow
	for rows.Next() {
		var r ledgerRow
		if err := rows.Scan(
			&r.ID, &r.LibraryID, &r.MediaItemID, &r.SeasonNumber, &r.EpisodeNumber, &r.FilePath,
			&r.SizeBytes, &r.Container, &r.Resolution, &r.VideoCodec, &r.HDR, &r.BitDepth,
			&r.DurationSeconds, &r.BitRate, &r.FrameRate, &r.ColorSpace, &r.MediaSource,
			&r.ReleaseGroup, &r.ReleaseName, &r.Source, &r.SiteID, &r.TorrentID, &r.MissingSince,
			&r.UnidentifiedReason, &r.UnidentifiedMessage, &r.UnidentifiedCode,
			&r.UnidentifiedCandidates, &r.IdentitySource, &r.ResolvedVersion, &r.ReviewSuggestion,
			&r.IgnoredAt, &r.KeptAt, &r.FileMtimeNS, &r.ExternalSubtitles, &r.AudioStreams,
			&r.SubtitleStreams, &r.State, &r.MediaSourceManual, &r.Origin, &r.LocalBytes,
		); err != nil {
			return nil, err
		}
		out = append(out, &r)
	}
	return out, rows.Err()
}

func normalizeRootPath(root string) string {
	if root == "" {
		return ""
	}
	clean := filepath.Clean(root)
	if clean == "." {
		return root
	}
	return clean
}

func relativeUnderRoot(path, root string) (string, bool) {
	rootClean := normalizeRootPath(root)
	pathClean := filepath.Clean(path)
	if rootClean == "/" {
		if !strings.HasPrefix(pathClean, "/") {
			return "", false
		}
		rel := strings.TrimPrefix(pathClean, "/")
		if rel == "" {
			return ".", true
		}
		return rel, true
	}
	if pathClean == rootClean {
		return ".", true
	}
	prefix := rootClean + string(os.PathSeparator)
	if !strings.HasPrefix(pathClean, prefix) {
		return "", false
	}
	return strings.TrimPrefix(pathClean, prefix), true
}

func joinRootRelative(root, rel string) string {
	if rel == "." || rel == "" {
		return normalizeRootPath(root)
	}
	return filepath.Join(normalizeRootPath(root), filepath.FromSlash(rel))
}

func pathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

func confirmedLedgerIdentity(row *ledgerRow) bool {
	return row.MediaItemID.Valid && !row.UnidentifiedCode.Valid
}

func sameLedgerIdentity(old, current *ledgerRow) bool {
	return confirmedLedgerIdentity(old) && confirmedLedgerIdentity(current) &&
		old.MediaItemID.Int64 == current.MediaItemID.Int64 &&
		old.SeasonNumber == current.SeasonNumber && old.EpisodeNumber == current.EpisodeNumber
}

func conflictingLedgerIdentity(old, current *ledgerRow) bool {
	return confirmedLedgerIdentity(old) && confirmedLedgerIdentity(current) && !sameLedgerIdentity(old, current)
}

func canMergeSameFileRows(old, current *ledgerRow) bool {
	if old.MediaItemID.Valid && current.MediaItemID.Valid {
		if old.MediaItemID.Int64 != current.MediaItemID.Int64 {
			return false
		}
		return old.SeasonNumber == current.SeasonNumber && old.EpisodeNumber == current.EpisodeNumber
	}
	return true
}

func matchesLedgerFingerprint(row *ledgerRow, info os.FileInfo) bool {
	return row.SizeBytes == info.Size() && row.FileMtimeNS.Valid &&
		row.FileMtimeNS.Int64 == info.ModTime().UnixNano()
}

func removedRootPaths(previousRoots, newRoots []string) []string {
	current := map[string]bool{}
	for _, root := range newRoots {
		current[normalizeRootPath(root)] = true
	}
	seen := map[string]bool{}
	var removed []string
	for _, root := range previousRoots {
		normalised := normalizeRootPath(root)
		if current[normalised] || seen[normalised] {
			continue
		}
		seen[normalised] = true
		removed = append(removed, normalised)
	}
	return removed
}

func targetRootsByOldRoot(previousRoots, newRoots []string) map[string]map[string]bool {
	result := map[string]map[string]bool{}
	oldSet := map[string]bool{}
	newSet := map[string]bool{}
	var oldList, newList []string
	for _, root := range previousRoots {
		key := normalizeRootPath(root)
		if !oldSet[key] {
			oldSet[key] = true
			oldList = append(oldList, key)
		}
	}
	for _, root := range newRoots {
		key := normalizeRootPath(root)
		if !newSet[key] {
			newSet[key] = true
			newList = append(newList, key)
		}
	}
	var removed, added []string
	for _, key := range oldList {
		if !newSet[key] {
			removed = append(removed, key)
		}
	}
	for _, key := range newList {
		if !oldSet[key] {
			added = append(added, key)
		}
	}
	if len(removed) == 1 && len(added) == 1 {
		result[removed[0]] = map[string]bool{added[0]: true}
	}
	return result
}

// PreviewRootPathReconcile reports the ledger impact of repairing one removed
// root to a configured root. It is read-only and never touches disk files.
func (s *Service) PreviewRootPathReconcile(ctx context.Context, libID int64, oldRoot, newRoot string) (*RootPathReconcilePreview, error) {
	oldRootPath := normalizeRootPath(oldRoot)
	newRootPath := normalizeRootPath(newRoot)
	rows, err := loadLedgerRows(ctx, s.DB.SQL, libID)
	if err != nil {
		return nil, err
	}
	byPath := map[string]*ledgerRow{}
	for _, row := range rows {
		byPath[filepath.Clean(row.FilePath)] = row
	}
	oldRootAvailable := pathExists(oldRootPath)
	preview := &RootPathReconcilePreview{
		LibraryID:   libID,
		OldRoot:     oldRootPath,
		NewRoot:     newRootPath,
		Conflicts:   []string{},
		Unconfirmed: []string{},
	}
	for _, old := range rows {
		if old.State != "in_place" {
			continue
		}
		relative, ok := relativeUnderRoot(old.FilePath, oldRootPath)
		if !ok {
			continue
		}
		if oldRootAvailable && pathExists(old.FilePath) {
			continue
		}
		candidate := joinRootRelative(newRootPath, relative)
		current := byPath[filepath.Clean(candidate)]
		if current == nil {
			preview.MarkedMissing++
			continue
		}
		preview.SamePathCandidates++
		switch {
		case sameLedgerIdentity(old, current):
			preview.SafeMerges++
			preview.OldRowsToDeleteFromLedger++
		case conflictingLedgerIdentity(old, current):
			preview.Conflicts = append(preview.Conflicts, old.FilePath+" ↔ "+candidate)
		default:
			preview.MarkedMissing++
			preview.Unconfirmed = append(preview.Unconfirmed, old.FilePath+" ↔ "+candidate)
		}
	}
	return preview, nil
}

func rootInList(root string, roots []string) bool {
	key := normalizeRootPath(root)
	for _, candidate := range roots {
		if normalizeRootPath(candidate) == key {
			return true
		}
	}
	return false
}

// relinkLegacyRootPaths migrates in-place rows under an old root to the same
// relative path under a new root when the file identity proves they match.
func (s *Service) relinkLegacyRootPaths(ctx context.Context, meta *LibraryRoots, existing map[string]*ledgerRow, files []scanFile, summary *ScanSummary, previousRoots, newRoots []string, now string) error {
	if len(previousRoots) == 0 {
		return nil
	}
	if len(newRoots) == 0 {
		newRoots = meta.RootPaths
	}
	if len(newRoots) == 0 {
		return nil
	}
	oldRoots := make([]string, 0, len(previousRoots))
	for _, root := range previousRoots {
		if key := normalizeRootPath(root); key != "" {
			oldRoots = append(oldRoots, key)
		}
	}
	normNewRoots := make([]string, 0, len(newRoots))
	for _, root := range newRoots {
		if key := normalizeRootPath(root); key != "" {
			normNewRoots = append(normNewRoots, key)
		}
	}
	if len(oldRoots) == 0 || len(normNewRoots) == 0 {
		return nil
	}
	pending := map[string]scanFile{}
	for _, f := range files {
		pending[filepath.Clean(f.path)] = f
	}
	type candidate struct {
		row     *ledgerRow
		oldRoot string
	}
	candidatesByPath := map[string][]candidate{}
	rows := make([]*ledgerRow, 0, len(existing))
	for _, row := range existing {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	for _, row := range rows {
		if row.State != "in_place" {
			continue
		}
		oldPath := filepath.Clean(row.FilePath)
		for _, oldRoot := range oldRoots {
			relative, ok := relativeUnderRoot(oldPath, oldRoot)
			if !ok {
				continue
			}
			for _, newRoot := range normNewRoots {
				newPath := filepath.Clean(joinRootRelative(newRoot, relative))
				if newPath == oldPath {
					continue
				}
				if _, ok := pending[newPath]; ok {
					candidatesByPath[newPath] = append(candidatesByPath[newPath], candidate{row: row, oldRoot: oldRoot})
				}
			}
			break
		}
	}
	if len(candidatesByPath) == 0 {
		return nil
	}
	paths := make([]string, 0, len(candidatesByPath))
	for p := range candidatesByPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	changed := false
	for _, pathStr := range paths {
		oldRows := candidatesByPath[pathStr]
		if len(oldRows) != 1 {
			continue
		}
		old := oldRows[0].row
		oldRoot := oldRows[0].oldRoot
		file := pending[pathStr]
		currentInfo := file.info
		if currentInfo == nil {
			continue
		}
		oldInfo, statErr := os.Stat(old.FilePath)
		if statErr == nil {
			oldInode, curInode := inodeOf(oldInfo), inodeOf(currentInfo)
			if oldInode != nil && curInode != nil && oldInode.Dev == curInode.Dev {
				if oldInode.Ino != curInode.Ino {
					continue
				}
			} else if rootInList(oldRoot, normNewRoots) || !matchesLedgerFingerprint(old, currentInfo) {
				continue
			}
		} else if rootInList(oldRoot, normNewRoots) || !matchesLedgerFingerprint(old, currentInfo) {
			continue
		}
		current := existing[pathStr]
		if current == old {
			continue
		}
		oldPath := old.FilePath
		oldKey := filepath.Clean(oldPath)
		if current == nil {
			if _, ok := pending[oldKey]; ok {
				// The old path is still scanned (alias root added); keep it as
				// the canonical ledger path and map the alias to the same row.
				existing[pathStr] = old
				summary.RootRelinked++
				continue
			}
			if _, err := tx.ExecContext(ctx, `UPDATE library_file SET file_path = ?, state = 'in_place', missing_since = NULL, updated_at = ? WHERE id = ?`, pathStr, now, old.ID); err != nil {
				return err
			}
			delete(existing, oldKey)
			old.FilePath = pathStr
			old.State = "in_place"
			old.MissingSince = sql.NullString{}
			existing[pathStr] = old
			summary.RootRelinked++
			changed = true
			continue
		}
		if !canMergeSameFileRows(old, current) {
			summary.addError("library.scan.conflictingRecords", map[string]any{"source": old.FilePath, "target": pathStr})
			continue
		}
		oldPathStillScanned := false
		if _, ok := pending[oldKey]; ok {
			oldPathStillScanned = true
		}
		targetPath := pathStr
		if oldPathStillScanned {
			targetPath = oldPath
		}
		if err := mergeSameFileRows(ctx, tx, old, current, targetPath, now); err != nil {
			return err
		}
		delete(existing, oldKey)
		if oldPathStillScanned {
			existing[oldKey] = old
		}
		existing[pathStr] = old
		summary.RootRelinked++
		changed = true
	}
	if !changed {
		return nil
	}
	return tx.Commit()
}

// reconcileRemovedRootLedgerRows closes ledger rows left under roots that
// exited configuration. It only changes database rows and never deletes disk
// files. It returns row ids that are safe to auto-clear.
func (s *Service) reconcileRemovedRootLedgerRows(ctx context.Context, meta *LibraryRoots, known map[string]*ledgerRow, summary *ScanSummary, previousRoots, newRoots []string, seen map[string]bool, rootsWithFiles map[string]bool, now string) ([]int64, error) {
	selectedNewRoots := make([]string, 0, len(newRoots))
	for _, root := range newRoots {
		if key := normalizeRootPath(root); key != "" {
			selectedNewRoots = append(selectedNewRoots, key)
		}
	}
	if len(selectedNewRoots) == 0 {
		for _, root := range meta.RootPaths {
			if key := normalizeRootPath(root); key != "" {
				selectedNewRoots = append(selectedNewRoots, key)
			}
		}
	}
	removedRoots := removedRootPaths(previousRoots, selectedNewRoots)
	if len(removedRoots) == 0 || len(selectedNewRoots) == 0 {
		return nil, nil
	}
	rootAvailable := map[string]bool{}
	for _, root := range removedRoots {
		rootAvailable[root] = pathExists(root)
	}
	trustedNewRoots := map[string]bool{}
	for root := range rootsWithFiles {
		trustedNewRoots[normalizeRootPath(root)] = true
	}
	cleanupTargets := targetRootsByOldRoot(previousRoots, selectedNewRoots)
	rows := make([]*ledgerRow, 0, len(known))
	for _, row := range known {
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].ID < rows[j].ID })
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	var clearable []int64
	changed := false
	for _, old := range rows {
		if old.State != "in_place" || !old.LocalBytes {
			continue
		}
		oldRoot := ""
		relative := ""
		for _, root := range removedRoots {
			if rel, ok := relativeUnderRoot(old.FilePath, root); ok {
				oldRoot, relative = root, rel
				break
			}
		}
		if oldRoot == "" {
			continue
		}
		if rootAvailable[oldRoot] && pathExists(old.FilePath) {
			continue
		}
		currentRows := map[int64]*ledgerRow{}
		existingCandidates := 0
		for _, newRoot := range selectedNewRoots {
			candidate := filepath.Clean(joinRootRelative(newRoot, relative))
			if !seen[candidate] {
				continue
			}
			existingCandidates++
			if row, ok := known[candidate]; ok && row != old {
				currentRows[row.ID] = row
			}
		}
		if len(currentRows) == 1 {
			var current *ledgerRow
			for _, row := range currentRows {
				current = row
			}
			targetPath := current.FilePath
			if sameLedgerIdentity(old, current) {
				if err := mergeSameFileRows(ctx, tx, current, old, targetPath, now); err != nil {
					return nil, err
				}
				delete(known, filepath.Clean(old.FilePath))
				known[filepath.Clean(targetPath)] = current
				summary.RootRelinked++
				changed = true
				continue
			}
			if conflictingLedgerIdentity(old, current) {
				summary.RemovedRootConflicts++
				summary.addError("library.scan.removedRootConflict", map[string]any{
					"source": old.FilePath, "target": targetPath,
				})
				continue
			}
		} else if len(currentRows) > 1 {
			summary.RemovedRootConflicts++
			summary.addError("library.scan.removedRootAmbiguous", map[string]any{"path": old.FilePath})
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE library_file SET state = 'missing', missing_since = ?, updated_at = ? WHERE id = ? AND state = 'in_place'`, now, now, old.ID); err != nil {
			return nil, err
		}
		old.State = "missing"
		old.MissingSince = sql.NullString{String: now, Valid: true}
		summary.MarkedMissing++
		summary.RemovedRootMarkedMiss++
		changed = true
		targets := cleanupTargets[oldRoot]
		trusted := false
		for target := range targets {
			if trustedNewRoots[target] {
				trusted = true
				break
			}
		}
		if trusted && (existingCandidates == 0 || len(currentRows) > 0) {
			clearable = append(clearable, old.ID)
		}
	}
	if changed {
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	return clearable, nil
}

func autoClearRemovedRootLedger(ctx context.Context, db *sql.DB, meta *LibraryRoots, summary *ScanSummary, ids []int64, unreadableDirs []string) (int, error) {
	if len(ids) == 0 || !meta.AutoClear {
		return 0, nil
	}
	if summary.Cancelled || len(unreadableDirs) > 0 {
		return 0, nil
	}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	res, err := db.ExecContext(ctx, `DELETE FROM library_file WHERE id IN (`+strings.Join(placeholders, ",")+`) AND state = 'missing'`, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if n > 0 {
		summary.ClearedMissing += int(n)
		summary.RemovedRootCleared += int(n)
	}
	return int(n), nil
}

func nullableString(ns sql.NullString) any {
	if !ns.Valid {
		return nil
	}
	return ns.String
}

func nullableInt64(ni sql.NullInt64) any {
	if !ni.Valid {
		return nil
	}
	return ni.Int64
}

func isNilAny(v any) bool { return v == nil }

func mergeSameFileRows(ctx context.Context, tx *sql.Tx, survivor, duplicate *ledgerRow, filePath, now string) error {
	survivorIsManual := survivor.IdentitySource.Valid && survivor.IdentitySource.String == "manual"
	duplicateIsManual := duplicate.IdentitySource.Valid && duplicate.IdentitySource.String == "manual"
	if duplicate.MediaItemID.Valid && (!survivor.MediaItemID.Valid || (duplicateIsManual && !survivorIsManual)) {
		survivor.MediaItemID = duplicate.MediaItemID
		survivor.SeasonNumber = duplicate.SeasonNumber
		survivor.EpisodeNumber = duplicate.EpisodeNumber
		survivor.IdentitySource = duplicate.IdentitySource
		survivor.ResolvedVersion = duplicate.ResolvedVersion
		survivor.ReviewSuggestion = duplicate.ReviewSuggestion
		survivor.UnidentifiedReason = nil
		survivor.UnidentifiedMessage = nil
		survivor.UnidentifiedCode = sql.NullString{}
		survivor.UnidentifiedCandidates = nil
	}
	if !survivor.FileMtimeNS.Valid {
		survivor.FileMtimeNS = duplicate.FileMtimeNS
	}
	if isNilAny(survivor.Container) {
		survivor.Container = duplicate.Container
	}
	copyIfNil := func(dst *any, src any) {
		if isNilAny(*dst) {
			*dst = src
		}
	}
	copyIfNil(&survivor.Resolution, duplicate.Resolution)
	copyIfNil(&survivor.VideoCodec, duplicate.VideoCodec)
	copyIfNil(&survivor.HDR, duplicate.HDR)
	copyIfNil(&survivor.BitDepth, duplicate.BitDepth)
	copyIfNil(&survivor.DurationSeconds, duplicate.DurationSeconds)
	copyIfNil(&survivor.BitRate, duplicate.BitRate)
	copyIfNil(&survivor.FrameRate, duplicate.FrameRate)
	copyIfNil(&survivor.ColorSpace, duplicate.ColorSpace)
	copyIfNil(&survivor.AudioStreams, duplicate.AudioStreams)
	copyIfNil(&survivor.SubtitleStreams, duplicate.SubtitleStreams)
	copyIfNil(&survivor.ExternalSubtitles, duplicate.ExternalSubtitles)
	copyIfNil(&survivor.MediaSource, duplicate.MediaSource)
	copyIfNil(&survivor.ReleaseGroup, duplicate.ReleaseGroup)
	copyIfNil(&survivor.ReleaseName, duplicate.ReleaseName)
	copyIfNil(&survivor.SiteID, duplicate.SiteID)
	copyIfNil(&survivor.TorrentID, duplicate.TorrentID)
	if duplicate.MediaSourceManual && !survivor.MediaSourceManual {
		survivor.MediaSource = duplicate.MediaSource
		survivor.MediaSourceManual = true
	}
	if survivor.Source == "scanned" && duplicate.Source == "imported" {
		survivor.Source = duplicate.Source
	}
	if isNilAny(survivor.Origin) {
		survivor.Origin = duplicate.Origin
	}
	if !survivor.KeptAt.Valid {
		survivor.KeptAt = duplicate.KeptAt
	}
	if !survivor.IgnoredAt.Valid {
		survivor.IgnoredAt = duplicate.IgnoredAt
	}
	if !survivor.MediaItemID.Valid {
		if survivor.UnidentifiedReason == nil {
			survivor.UnidentifiedReason = duplicate.UnidentifiedReason
			survivor.UnidentifiedMessage = duplicate.UnidentifiedMessage
		}
		if !survivor.UnidentifiedCode.Valid {
			survivor.UnidentifiedCode = duplicate.UnidentifiedCode
		}
		if survivor.UnidentifiedCandidates == nil {
			survivor.UnidentifiedCandidates = duplicate.UnidentifiedCandidates
		}
	}
	if err := retargetLibraryFileJobs(ctx, tx, duplicate.ID, survivor.ID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_file WHERE id = ?`, duplicate.ID); err != nil {
		return err
	}
	if survivor.State == "missing" {
		survivor.State = "in_place"
		survivor.MissingSince = sql.NullString{}
	}
	survivor.FilePath = filePath
	_, err := tx.ExecContext(ctx, `UPDATE library_file SET
		media_item_id = ?, season_number = ?, episode_number = ?, identity_source = ?,
		resolved_version = ?, review_suggestion = ?, unidentified_reason = ?,
		unidentified_message = ?, unidentified_code = ?, unidentified_candidates = ?,
		file_mtime_ns = ?, container = ?, resolution = ?, video_codec = ?, hdr = ?,
		bit_depth = ?, duration_seconds = ?, bit_rate = ?, frame_rate = ?, color_space = ?,
		audio_streams = ?, subtitle_streams = ?, external_subtitles = ?, media_source = ?,
		media_source_manual = ?, release_group = ?, release_name = ?, site_id = ?, torrent_id = ?,
		source = ?, origin = ?, kept_at = ?, ignored_at = ?, file_path = ?, state = ?,
		missing_since = ?, updated_at = ? WHERE id = ?`,
		nullableInt64(survivor.MediaItemID), survivor.SeasonNumber, survivor.EpisodeNumber,
		nullableString(survivor.IdentitySource), nullableInt64(survivor.ResolvedVersion),
		survivor.ReviewSuggestion, survivor.UnidentifiedReason, survivor.UnidentifiedMessage,
		nullableString(survivor.UnidentifiedCode), survivor.UnidentifiedCandidates,
		nullableInt64(survivor.FileMtimeNS), survivor.Container, survivor.Resolution,
		survivor.VideoCodec, survivor.HDR, survivor.BitDepth, survivor.DurationSeconds,
		survivor.BitRate, survivor.FrameRate, survivor.ColorSpace, survivor.AudioStreams,
		survivor.SubtitleStreams, survivor.ExternalSubtitles, survivor.MediaSource,
		boolInt(survivor.MediaSourceManual), survivor.ReleaseGroup, survivor.ReleaseName,
		survivor.SiteID, survivor.TorrentID, survivor.Source, survivor.Origin,
		nullableString(survivor.KeptAt), nullableString(survivor.IgnoredAt), survivor.FilePath,
		survivor.State, nullableString(survivor.MissingSince), now, survivor.ID)
	return err
}

func retargetLibraryFileJobs(ctx context.Context, tx *sql.Tx, duplicateID, survivorID int64) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, job_id, relation FROM job_resource
WHERE resource_type = 'library_file' AND resource_id = ?`, strconv.FormatInt(duplicateID, 10))
	if err != nil {
		return err
	}
	type resourceRow struct {
		id       int64
		jobID    string
		relation string
	}
	var resources []resourceRow
	for rows.Next() {
		var rr resourceRow
		if err := rows.Scan(&rr.id, &rr.jobID, &rr.relation); err != nil {
			_ = rows.Close()
			return err
		}
		resources = append(resources, rr)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	_ = rows.Close()
	survivorKey := strconv.FormatInt(survivorID, 10)
	for _, rr := range resources {
		var existingID int64
		err := tx.QueryRowContext(ctx, `SELECT id FROM job_resource
WHERE job_id = ? AND resource_type = 'library_file' AND resource_id = ? AND relation = ?`,
			rr.jobID, survivorKey, rr.relation).Scan(&existingID)
		switch {
		case err == sql.ErrNoRows:
			if _, err := tx.ExecContext(ctx, `UPDATE job_resource SET resource_id = ? WHERE id = ?`, survivorKey, rr.id); err != nil {
				return err
			}
		case err != nil:
			return err
		default:
			if _, err := tx.ExecContext(ctx, `DELETE FROM job_resource WHERE id = ?`, rr.id); err != nil {
				return err
			}
		}
		var jobType string
		var inputRaw string
		var dedupeRaw sql.NullString
		err = tx.QueryRowContext(ctx, `SELECT job_type, input_data, dedupe_key FROM job WHERE id = ?`, rr.jobID).
			Scan(&jobType, &inputRaw, &dedupeRaw)
		if err == sql.ErrNoRows {
			continue
		}
		if err != nil {
			return err
		}
		if jobType != "subtitle.generate" {
			continue
		}
		var input map[string]any
		if json.Unmarshal([]byte(inputRaw), &input) != nil {
			continue
		}
		if fmtSprint(input["file_id"]) != strconv.FormatInt(duplicateID, 10) {
			continue
		}
		input["file_id"] = survivorID
		raw, _ := json.Marshal(input)
		dedupe := dedupeRaw
		prefix := "subtitle.generate:" + strconv.FormatInt(duplicateID, 10) + ":"
		if dedupe.Valid && strings.HasPrefix(dedupe.String, prefix) {
			dedupe.String = "subtitle.generate:" + survivorKey + ":" + strings.TrimPrefix(dedupe.String, prefix)
		}
		var dedupeArg any
		if dedupe.Valid {
			dedupeArg = dedupe.String
		}
		if _, err := tx.ExecContext(ctx, `UPDATE job SET input_data = ?, dedupe_key = ?, updated_at = ? WHERE id = ?`,
			string(raw), dedupeArg, settings.FormatDBTime(time.Now().UTC()), rr.jobID); err != nil {
			return err
		}
	}
	return nil
}

func fmtSprint(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		if x == float64(int64(x)) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	default:
		return ""
	}
}
