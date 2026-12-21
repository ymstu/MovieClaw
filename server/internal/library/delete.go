package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type deleteRow struct {
	ID          int64
	MediaItemID int64
	State       string
	FilePath    string
	SizeBytes   int64
	Container   sql.NullString
	LocalBytes  bool
}

func loadItemRows(ctx context.Context, s *Service, libraryID, mediaItemID int64) (string, []deleteRow, error) {
	var title string
	err := s.DB.SQL.QueryRowContext(ctx, "SELECT title FROM media_item WHERE id = ?", mediaItemID).Scan(&title)
	if err == sql.ErrNoRows {
		return "", nil, apperr.NotFound("errors.library.itemRemoved", nil)
	}
	if err != nil {
		return "", nil, err
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, media_item_id, state, file_path, size_bytes, container, local_bytes FROM library_file
WHERE library_id = ? AND media_item_id = ?
ORDER BY season_number, episode_number, id`, libraryID, mediaItemID)
	if err != nil {
		return "", nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []deleteRow
	for rows.Next() {
		var r deleteRow
		var mid sql.NullInt64
		var local int64
		if err := rows.Scan(&r.ID, &mid, &r.State, &r.FilePath, &r.SizeBytes, &r.Container, &local); err != nil {
			return "", nil, err
		}
		if mid.Valid {
			r.MediaItemID = mid.Int64
		}
		r.LocalBytes = local != 0
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if len(out) == 0 {
		return "", nil, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title})
	}
	return title, out, nil
}

func loadSingleRow(ctx context.Context, s *Service, libraryID, mediaItemID, fileID int64) (string, []deleteRow, *deleteRow, error) {
	title, rows, err := loadItemRows(ctx, s, libraryID, mediaItemID)
	if err != nil {
		return "", nil, nil, err
	}
	for i := range rows {
		if rows[i].ID == fileID {
			return title, rows, &rows[i], nil
		}
	}
	return "", nil, nil, apperr.NotFound("errors.library.fileNotInItem", map[string]any{"title": title, "id": fileID})
}

func discardPath(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if info.IsDir() {
		return os.RemoveAll(path)
	}
	return os.Remove(path)
}

func discardFileWithSidecars(path string, res *DeleteResult) bool {
	if err := discardPath(path); err != nil {
		msg, _ := summarizeError("library.delete.fileFailed", map[string]any{"path": path, "error": err.Error()})
		res.Errors = append(res.Errors, msg)
		return false
	}
	res.RemovedPaths = append(res.RemovedPaths, path)
	if filepath.Ext(path) == "" {
		return true
	}
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	entries, err := os.ReadDir(filepath.Dir(path))
	if err != nil {
		return true
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		if !isDeleteSidecar(e.Name(), stem) {
			continue
		}
		sidecar := filepath.Join(filepath.Dir(path), e.Name())
		if sidecar == path {
			continue
		}
		if err := discardPath(sidecar); err != nil {
			msg, _ := summarizeError("library.delete.sidecarFailed", map[string]any{"path": sidecar, "error": err.Error()})
			res.Errors = append(res.Errors, msg)
		} else {
			res.RemovedPaths = append(res.RemovedPaths, sidecar)
		}
	}
	return true
}

func deleteRowsAndRefresh(ctx context.Context, s *Service, libID int64, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, "DELETE FROM library_file WHERE id = ?", id); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return s.RefreshStats(ctx, libID)
}

// DeleteItemFiles deletes every file of an item in a library.
func (s *Service) DeleteItemFiles(ctx context.Context, meta *LibraryRoots, itemID int64, dryRun bool) (*DeleteResult, error) {
	_, rows, err := loadItemRows(ctx, s, meta.ID, itemID)
	if err != nil {
		return nil, err
	}
	res := &DeleteResult{RemovedPaths: []string{}, DryRun: dryRun, Errors: []string{}, FollowUps: []any{}}
	roots := make([]string, 0, len(meta.RootPaths))
	for _, r := range meta.RootPaths {
		roots = append(roots, strings.TrimRight(filepath.Clean(r), "/"))
	}
	var dirsToRemove []string
	filesToRemove := map[int64]string{}
	coveredRows := map[string][]deleteRow{}
	foreign := map[string]bool{}
	byID := map[int64]deleteRow{}
	for _, row := range rows {
		byID[row.ID] = row
		if row.State == "missing" || !row.LocalBytes {
			continue
		}
		if row.State == "trashed" {
			filesToRemove[row.ID] = row.FilePath
			continue
		}
		entry := entryDirOf(roots, row.FilePath)
		if entry == "" && (row.Container.String == "bluray" || row.Container.String == "dvd") {
			entry = row.FilePath
		}
		if entry != "" && safeInsideRoots(entry, roots) {
			isForeign, ok := foreign[entry]
			if !ok {
				isForeign, _ = s.dirHoldsOtherItem(ctx, meta.ID, entry, itemID)
				foreign[entry] = isForeign
			}
			if isForeign {
				filesToRemove[row.ID] = row.FilePath
			} else {
				if _, exists := coveredRows[entry]; !exists {
					dirsToRemove = append(dirsToRemove, entry)
				}
				coveredRows[entry] = append(coveredRows[entry], row)
			}
			continue
		}
		if safeInsideRoots(row.FilePath, roots) {
			filesToRemove[row.ID] = row.FilePath
		} else {
			msg, _ := summarizeError("library.delete.outsideRoots", map[string]any{"path": row.FilePath})
			res.Errors = append(res.Errors, msg)
		}
	}
	deletedIDs := map[int64]bool{}
	if dryRun {
		for _, dir := range dirsToRemove {
			res.RemovedPaths = append(res.RemovedPaths, dir)
			for _, row := range coveredRows[dir] {
				if !deletedIDs[row.ID] {
					deletedIDs[row.ID] = true
					res.FreedBytes += row.SizeBytes
				}
			}
		}
		for id, path := range filesToRemove {
			res.RemovedPaths = append(res.RemovedPaths, path)
			if !deletedIDs[id] {
				deletedIDs[id] = true
				res.FreedBytes += byID[id].SizeBytes
			}
		}
		for _, row := range rows {
			if row.State == "missing" || !row.LocalBytes {
				deletedIDs[row.ID] = true
			}
		}
		res.RowsDeleted = len(deletedIDs)
		sortDeletePaths(res.RemovedPaths)
		return res, nil
	}
	for _, dir := range dirsToRemove {
		if err := discardPath(dir); err != nil {
			msg, _ := summarizeError("library.delete.folderFailed", map[string]any{"path": dir, "error": err.Error()})
			res.Errors = append(res.Errors, msg)
			continue
		}
		res.RemovedPaths = append(res.RemovedPaths, dir)
		for _, row := range coveredRows[dir] {
			if !deletedIDs[row.ID] {
				deletedIDs[row.ID] = true
				res.FreedBytes += row.SizeBytes
			}
		}
	}
	fileIDs := make([]int64, 0, len(filesToRemove))
	for id := range filesToRemove {
		fileIDs = append(fileIDs, id)
	}
	sortInt64(fileIDs)
	for _, id := range fileIDs {
		row := byID[id]
		if discardFileWithSidecars(row.FilePath, res) {
			if !deletedIDs[id] {
				deletedIDs[id] = true
				res.FreedBytes += row.SizeBytes
			}
		}
	}
	for _, row := range rows {
		if row.State == "missing" || !row.LocalBytes {
			deletedIDs[row.ID] = true
		}
	}
	var ids []int64
	for id := range deletedIDs {
		ids = append(ids, id)
	}
	sortInt64(ids)
	res.RowsDeleted = len(ids)
	if err := deleteRowsAndRefresh(ctx, s, meta.ID, ids); err != nil {
		return nil, err
	}
	sortDeletePaths(res.RemovedPaths)
	return res, nil
}

// DeleteSingleFile deletes one file (or delegates to whole-item delete for the last file).
func (s *Service) DeleteSingleFile(ctx context.Context, meta *LibraryRoots, itemID, fileID int64, dryRun bool) (*DeleteResult, error) {
	_, rows, row, err := loadSingleRow(ctx, s, meta.ID, itemID, fileID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 1 {
		return s.DeleteItemFiles(ctx, meta, itemID, dryRun)
	}
	res := &DeleteResult{RemovedPaths: []string{}, DryRun: dryRun, Errors: []string{}, FollowUps: []any{}}
	if row.State == "missing" || !row.LocalBytes {
		if !dryRun {
			if err := deleteRowsAndRefresh(ctx, s, meta.ID, []int64{row.ID}); err != nil {
				return nil, err
			}
		}
		res.RowsDeleted = 1
		return res, nil
	}
	roots := make([]string, 0, len(meta.RootPaths))
	for _, r := range meta.RootPaths {
		roots = append(roots, strings.TrimRight(filepath.Clean(r), "/"))
	}
	if !safeInsideRoots(row.FilePath, roots) {
		msg, _ := summarizeError("library.delete.outsideRoots", map[string]any{"path": row.FilePath})
		res.Errors = append(res.Errors, msg)
		return res, nil
	}
	if info, err := os.Stat(row.FilePath); err == nil && info.IsDir() {
		other, _ := s.dirHoldsOtherRows(ctx, meta.ID, row.FilePath, row.ID)
		if other {
			msg, _ := summarizeError("library.delete.otherFilesInFolder", map[string]any{"path": row.FilePath})
			res.Errors = append(res.Errors, msg)
			return res, nil
		}
	}
	if dryRun {
		res.RemovedPaths = append(res.RemovedPaths, row.FilePath)
		res.RowsDeleted = 1
		res.FreedBytes = row.SizeBytes
		return res, nil
	}
	if !discardFileWithSidecars(row.FilePath, res) {
		return res, nil
	}
	res.RowsDeleted = 1
	res.FreedBytes = row.SizeBytes
	if err := deleteRowsAndRefresh(ctx, s, meta.ID, []int64{row.ID}); err != nil {
		return nil, err
	}
	return res, nil
}

func sortDeletePaths(paths []string) {
	// stable lexicographic order keeps responses deterministic
	for i := 1; i < len(paths); i++ {
		for j := i; j > 0 && paths[j] < paths[j-1]; j-- {
			paths[j], paths[j-1] = paths[j-1], paths[j]
		}
	}
}

func sortInt64(v []int64) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j] < v[j-1]; j-- {
			v[j], v[j-1] = v[j-1], v[j]
		}
	}
}

// TrashFile moves an in-place file into the library root recycle bin.
func (s *Service) TrashFile(ctx context.Context, fileID int64, reason string, trigger map[string]any, note string) (string, error) {
	row, err := loadLibraryFileRow(ctx, s, fileID)
	if err != nil || row == nil {
		return "already_gone", err
	}
	now := time.Now().UTC()
	nowStr := settings.FormatDBTime(now)
	src := row.FilePath
	if row.LocalBytes {
		if _, err := os.Stat(src); err != nil {
			return "already_gone", nil
		}
	}
	ctxMap := map[string]any{"reason": reason, "trigger": trigger, "note": note}
	if !row.LocalBytes {
		if err := s.markTrashed(ctx, fileID, nil, nil, nowStr, now, ctxMap); err != nil {
			return "", err
		}
		return "kept_in_place", nil
	}
	if info, err := os.Stat(src); err == nil && info.IsDir() {
		if err := s.markTrashed(ctx, fileID, nil, nil, nowStr, now, ctxMap); err != nil {
			return "", err
		}
		return "kept_in_place", nil
	}
	var roots []string
	var rootsRaw string
	if err := s.DB.SQL.QueryRowContext(ctx, "SELECT root_paths FROM library WHERE id = ?", row.LibraryID).Scan(&rootsRaw); err == nil {
		_ = json.Unmarshal([]byte(rootsRaw), &roots)
	}
	trashDir := filepath.Join(filepath.Dir(src), trashDirName)
	for _, root := range roots {
		rc := strings.TrimRight(root, "/")
		if strings.HasPrefix(src, rc+"/") {
			trashDir = filepath.Join(rc, trashDirName)
			break
		}
	}
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		if err := s.markTrashed(ctx, fileID, nil, nil, nowStr, now, ctxMap); err != nil {
			return "", err
		}
		return "kept_in_place", nil
	}
	target := filepath.Join(trashDir, filepath.Base(src))
	if _, err := os.Stat(target); err == nil {
		target = filepath.Join(trashDir, now.Format("20060102150405")+"-"+filepath.Base(src))
	}
	if err := os.Rename(src, target); err != nil {
		if err := s.markTrashed(ctx, fileID, nil, nil, nowStr, now, ctxMap); err != nil {
			return "", err
		}
		return "kept_in_place", nil
	}
	moveSidecars(src, target)
	orig := src
	if err := s.markTrashed(ctx, fileID, &target, &orig, nowStr, now, ctxMap); err != nil {
		return "", err
	}
	return "moved_to_trash", nil
}

func (s *Service) markTrashed(ctx context.Context, fileID int64, newPath *string, origPath *string, nowStr string, now time.Time, tc map[string]any) error {
	raw, _ := json.Marshal(tc)
	purge := settings.FormatDBTime(now.Add(trashRetention))
	if newPath != nil {
		_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET file_path=?, state='trashed', trashed_at=?, trash_original_path=?, purge_after=?, trash_context=?, updated_at=? WHERE id=?`,
			*newPath, nowStr, *origPath, purge, string(raw), nowStr, fileID)
		return err
	}
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET state='trashed', trashed_at=?, trash_original_path=NULL, purge_after=?, trash_context=?, updated_at=? WHERE id=?`,
		nowStr, purge, string(raw), nowStr, fileID)
	return err
}

// CheckItemFileState validates item/file ownership and returns the row state
// and current path.
func (s *Service) CheckItemFileState(ctx context.Context, libraryID, itemID, fileID int64) (string, string, error) {
	_, _, row, err := loadSingleRow(ctx, s, libraryID, itemID, fileID)
	if err != nil {
		return "", "", err
	}
	return row.State, row.FilePath, nil
}

// ItemFileCount returns how many ledger rows an item has in a library.
func (s *Service) ItemFileCount(ctx context.Context, libraryID, itemID int64) int {
	var n int
	_ = s.DB.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM library_file WHERE library_id = ? AND media_item_id = ?", libraryID, itemID).Scan(&n)
	return n
}

// ItemTitle returns the media item title.
func (s *Service) ItemTitle(ctx context.Context, itemID int64) string {
	var title string
	_ = s.DB.SQL.QueryRowContext(ctx, "SELECT title FROM media_item WHERE id = ?", itemID).Scan(&title)
	return title
}

// FilePathOf returns the current path of one ledger row.
func (s *Service) FilePathOf(ctx context.Context, fileID int64) string {
	var p string
	_ = s.DB.SQL.QueryRowContext(ctx, "SELECT file_path FROM library_file WHERE id = ?", fileID).Scan(&p)
	return p
}
