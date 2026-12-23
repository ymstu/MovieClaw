package library

import (
	"context"
	"database/sql"
	"sort"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

// MissingFile is one missing library_file row of a missing item.
type MissingFile struct {
	ID            int64
	FilePath      string
	SeasonNumber  int
	EpisodeNumber int
	SizeBytes     int64
}

// MissingItem groups the missing files of one media item (missing.inventory).
type MissingItem struct {
	MediaItemID    int64
	Kind           string
	TMDBID         *int64
	Title          string
	Year           *int64
	PosterPath     string
	PosterFile     string
	SubscriptionID *int64
	Files          []MissingFile
}

// ListMissing returns the missing inventory of one library grouped by media
// item. Rows without a media item (unidentified) never enter the list.
func (s *Service) ListMissing(ctx context.Context, libID int64) ([]MissingItem, error) {
	meta, err := s.Meta(ctx, libID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID})
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, media_item_id, file_path, season_number, episode_number, size_bytes
FROM library_file
WHERE library_id = ? AND state = 'missing' AND media_item_id IS NOT NULL`, libID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	filesByItem := map[int64][]MissingFile{}
	var itemIDs []int64
	for rows.Next() {
		var f MissingFile
		var itemID int64
		if err := rows.Scan(&f.ID, &itemID, &f.FilePath, &f.SeasonNumber, &f.EpisodeNumber, &f.SizeBytes); err != nil {
			return nil, err
		}
		if _, seen := filesByItem[itemID]; !seen {
			itemIDs = append(itemIDs, itemID)
		}
		filesByItem[itemID] = append(filesByItem[itemID], f)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(itemIDs) == 0 {
		return []MissingItem{}, nil
	}

	items, err := s.loadMissingItems(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	subs, err := s.subscriptionsByItem(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	out := make([]MissingItem, 0, len(itemIDs))
	for _, id := range itemIDs {
		item, ok := items[id]
		if !ok {
			continue
		}
		files := filesByItem[id]
		sort.Slice(files, func(i, j int) bool {
			if files[i].SeasonNumber != files[j].SeasonNumber {
				return files[i].SeasonNumber < files[j].SeasonNumber
			}
			return files[i].EpisodeNumber < files[j].EpisodeNumber
		})
		item.Files = files
		if subID, ok := subs[id]; ok {
			item.SubscriptionID = &subID
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Title < out[j].Title })
	return out, nil
}

// loadMissingItems fetches the media item rows (with their local poster asset).
func (s *Service) loadMissingItems(ctx context.Context, ids []int64) (map[int64]MissingItem, error) {
	placeholders := make([]byte, 0, len(ids)*2)
	args := make([]any, 0, len(ids))
	for i, id := range ids {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT mi.id, mi.kind, mi.tmdb_id, mi.title, mi.year, mi.poster_path, COALESCE(mm.poster_file, '')
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id IN (`+string(placeholders)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]MissingItem{}
	for rows.Next() {
		var item MissingItem
		var tmdbID, year sql.NullInt64
		var posterPath, posterFile sql.NullString
		if err := rows.Scan(&item.MediaItemID, &item.Kind, &tmdbID, &item.Title, &year,
			&posterPath, &posterFile); err != nil {
			return nil, err
		}
		if tmdbID.Valid {
			v := tmdbID.Int64
			item.TMDBID = &v
		}
		if year.Valid {
			v := year.Int64
			item.Year = &v
		}
		item.PosterPath = posterPath.String
		item.PosterFile = posterFile.String
		out[item.MediaItemID] = item
	}
	return out, rows.Err()
}

// subscriptionsByItem maps media item id to the subscription that would bring
// the missing files back.
func (s *Service) subscriptionsByItem(ctx context.Context, ids []int64) (map[int64]int64, error) {
	placeholders := make([]byte, 0, len(ids)*2)
	args := make([]any, 0, len(ids))
	for i, id := range ids {
		if i > 0 {
			placeholders = append(placeholders, ',')
		}
		placeholders = append(placeholders, '?')
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT id, media_item_id FROM subscription WHERE media_item_id IN (`+string(placeholders)+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]int64{}
	for rows.Next() {
		var subID, itemID int64
		if err := rows.Scan(&subID, &itemID); err != nil {
			return nil, err
		}
		out[itemID] = subID
	}
	return out, rows.Err()
}

// ClearMissing deletes the missing ledger rows of one library (optionally one
// media item) and returns how many rows were removed. The disk is untouched.
func (s *Service) ClearMissing(ctx context.Context, libID int64, mediaItemID *int64) (int64, error) {
	meta, err := s.Meta(ctx, libID)
	if err != nil {
		return 0, err
	}
	if meta == nil {
		return 0, apperr.NotFound("errors.library.configMissing", map[string]any{"id": libID})
	}
	sqlText := `DELETE FROM library_file WHERE library_id = ? AND state = 'missing'`
	args := []any{libID}
	if mediaItemID != nil {
		sqlText += ` AND media_item_id = ?`
		args = append(args, *mediaItemID)
	}
	res, err := s.DB.SQL.ExecContext(ctx, sqlText, args...)
	if err != nil {
		return 0, err
	}
	cleared, _ := res.RowsAffected()
	if cleared > 0 {
		if err := s.RefreshStats(ctx, libID); err != nil {
			return cleared, err
		}
	}
	return cleared, nil
}
