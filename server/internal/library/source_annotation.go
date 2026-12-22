package library

import (
	"context"
	"database/sql"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// AnnotationCandidate is one library_file row eligible for a season-wide
// media source annotation: in place, and either unknown or previously
// annotated by hand.
type AnnotationCandidate struct {
	ID                int64
	FilePath          string
	EpisodeNumber     int
	SizeBytes         int64
	MediaSource       *string
	MediaSourceManual bool
}

// AnnotateMediaSourceResult mirrors the Python service payload
// {"files": n, "snapshots": m}.
type AnnotateMediaSourceResult struct {
	Files     int `json:"files"`
	Snapshots int `json:"snapshots"`
}

// ListAnnotationCandidates mirrors source_annotation.list_annotation_candidates.
func (s *Service) ListAnnotationCandidates(ctx context.Context, mediaItemID int64, seasonNumber int) ([]AnnotationCandidate, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, file_path, episode_number, size_bytes, media_source, media_source_manual
FROM library_file
WHERE media_item_id = ? AND season_number = ? AND state = 'in_place'
  AND (media_source IS NULL OR media_source_manual = 1)
ORDER BY episode_number, file_path`, mediaItemID, seasonNumber)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []AnnotationCandidate{}
	for rows.Next() {
		var c AnnotationCandidate
		var mediaSource sql.NullString
		var manual int64
		if err := rows.Scan(&c.ID, &c.FilePath, &c.EpisodeNumber, &c.SizeBytes, &mediaSource, &manual); err != nil {
			return nil, err
		}
		if mediaSource.Valid {
			value := mediaSource.String
			c.MediaSource = &value
		}
		c.MediaSourceManual = manual != 0
		out = append(out, c)
	}
	return out, rows.Err()
}

// AnnotateMediaSource mirrors source_annotation.annotate_media_source. Only
// in-place rows whose source is unknown or manually set are updated; known
// parsed sources are left untouched. Go has no subscription/wanted snapshot
// reconciliation, so snapshots is always 0.
func (s *Service) AnnotateMediaSource(ctx context.Context, mediaItemID int64, seasonNumber int, mediaSource string) (*AnnotateMediaSourceResult, error) {
	var exists int
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT 1 FROM media_item WHERE id = ?`, mediaItemID).Scan(&exists)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.library.itemIdMissing", map[string]any{"id": mediaItemID})
	}
	if err != nil {
		return nil, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
UPDATE library_file SET media_source = ?, media_source_manual = 1, updated_at = ?
WHERE media_item_id = ? AND season_number = ? AND state = 'in_place'
  AND (media_source IS NULL OR media_source_manual = 1)`,
		mediaSource, now, mediaItemID, seasonNumber)
	if err != nil {
		return nil, err
	}
	files, _ := res.RowsAffected()
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &AnnotateMediaSourceResult{Files: int(files), Snapshots: 0}, nil
}
