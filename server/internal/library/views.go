package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

type jobRow struct {
	jobID             string
	status            string
	progress          map[string]any
	result            map[string]any
	finishedAt        sql.NullString
	cancelRequestedAt sql.NullString
}

func (s *Service) jobsForResource(ctx context.Context, libID int64, jobType string, limit int) ([]jobRow, error) {
	return s.jobsForResourceRelation(ctx, libID, jobType, "target", limit)
}

func (s *Service) jobsForResourceRelation(ctx context.Context, libID int64, jobType, relation string, limit int) ([]jobRow, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT j.id, j.status, j.progress, j.result, j.finished_at, j.cancel_requested_at
FROM job j
JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type = 'library' AND r.resource_id = ? AND r.relation = ? AND j.job_type = ?
ORDER BY j.created_at DESC, j.id DESC LIMIT ?`, strconv.FormatInt(libID, 10), relation, jobType, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []jobRow
	for rows.Next() {
		var jr jobRow
		var progress, result sql.NullString
		if err := rows.Scan(&jr.jobID, &jr.status, &progress, &result, &jr.finishedAt, &jr.cancelRequestedAt); err != nil {
			return nil, err
		}
		if progress.Valid {
			_ = json.Unmarshal([]byte(progress.String), &jr.progress)
		}
		if result.Valid && strings.TrimSpace(result.String) != "" && result.String != "null" {
			_ = json.Unmarshal([]byte(result.String), &jr.result)
		}
		out = append(out, jr)
	}
	return out, rows.Err()
}

func (s *Service) attachJobStates(ctx context.Context, v *View) {
	if rows, err := s.jobsForResource(ctx, v.ID, "library.scan", 10); err == nil {
		v.Scanning, v.ScanProgress, v.LastScan = scanStateFromJobs(rows)
	}
	if rows, err := s.jobsForResource(ctx, v.ID, "library.organize", 3); err == nil && len(rows) > 0 {
		latest := rows[0]
		if isActiveJobStatus(latest.status) {
			cur, total := progressNumbers(latest.progress)
			v.Organizing = true
			v.OrganizeProgress = map[string]any{"phase": "organizing", "processed": cur, "total": total}
		} else if latest.finishedAt.Valid && latest.result != nil {
			v.LastOrganize = map[string]any{
				"finished_at":        formatAPI(latest.finishedAt.String),
				"renamed":            intOf(latest.result["renamed"]),
				"sidecars_renamed":   intOf(latest.result["sidecars_renamed"]),
				"entry_assets_moved": intOf(latest.result["entry_assets_moved"]),
				"already_ok":         intOf(latest.result["already_ok"]),
				"skipped":            intOf(latest.result["skipped"]),
				"removed_dirs":       intOf(latest.result["removed_dirs"]),
				"errors":             stringListOf(latest.result["error_messages"]),
			}
		}
	}
	if rows, err := s.jobsForResourceRelation(ctx, v.ID, ChapterJobType, "context", 1); err == nil && len(rows) > 0 {
		latest := rows[0]
		if isActiveJobStatus(latest.status) {
			cur, total := progressNumbers(latest.progress)
			details, _ := latest.progress["details"].(map[string]any)
			v.ChapterJob = ChapterJobView{
				JobID:     latest.jobID,
				Status:    latest.status,
				Processed: cur,
				Total:     total,
				Failed:    intOf(details["failed"]),
				Percent:   floatPtrOf(latest.progress["percent"]),
				Stopping:  latest.cancelRequestedAt.Valid || latest.status == "cancelling",
			}
		}
	}
	// The library list carries the refresh state so the home cards can show
	// progress without a second request (Python: _persistent_metadata_refresh_view).
	if rows, err := s.jobsForResource(ctx, v.ID, "library.metadata.refresh", 1); err == nil && len(rows) > 0 {
		latest := rows[0]
		if isActiveJobStatus(latest.status) {
			cur, total := progressNumbers(latest.progress)
			details, _ := latest.progress["details"].(map[string]any)
			v.MetadataRefresh = map[string]any{
				"refreshing": true,
				"processed":  cur,
				"total":      total,
				"failed":     intOf(details["failed"]),
				"stopping":   latest.status == "cancelling",
				"active":     []any{},
			}
		}
	}
}

func isActiveJobStatus(status string) bool {
	switch status {
	case "queued", "running", "retry_wait", "cancelling", "waiting", "blocked":
		return true
	}
	return false
}

func scanStateFromJobs(rows []jobRow) (bool, any, any) {
	var active *jobRow
	for i := range rows {
		if isActiveJobStatus(rows[i].status) {
			active = &rows[i]
			break
		}
	}
	var last any
	for i := range rows {
		if active != nil && &rows[i] == active {
			continue
		}
		if view := jobLastScan(rows[i]); view != nil {
			last = view
			break
		}
	}
	if active != nil {
		phase, _ := active.progress["phase"].(string)
		switch phase {
		case "walking", "ingesting", "probing", "assets":
		default:
			phase = "walking"
		}
		cur, total := progressNumbers(active.progress)
		return true, map[string]any{"phase": phase, "processed": cur, "total": total}, last
	}
	return false, nil, last
}

func progressNumbers(progress map[string]any) (int, int) {
	if progress == nil {
		return 0, 0
	}
	return intOf(progress["current"]), intOf(progress["total"])
}

func floatPtrOf(v any) *float64 {
	switch n := v.(type) {
	case float64:
		return &n
	case int:
		f := float64(n)
		return &f
	case int64:
		f := float64(n)
		return &f
	case json.Number:
		if f, err := n.Float64(); err == nil {
			return &f
		}
	}
	return nil
}

func intOf(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func stringListOf(v any) []string {
	out := []string{}
	arr, ok := v.([]any)
	if !ok {
		return out
	}
	for _, item := range arr {
		switch v := item.(type) {
		case string:
			out = append(out, v)
		case map[string]any:
			if msg, ok := v["message"].(string); ok && msg != "" {
				out = append(out, msg)
			}
		}
	}
	return out
}

func jobLastScan(j jobRow) map[string]any {
	if !j.finishedAt.Valid {
		return nil
	}
	var payload map[string]any
	if j.result != nil {
		payload = j.result
	} else if j.status == "cancelled" {
		if details, ok := j.progress["details"].(map[string]any); ok {
			payload = details
		} else {
			return nil
		}
	} else {
		return nil
	}
	cancelled := j.status == "cancelled"
	if b, ok := payload["cancelled"].(bool); ok && b {
		cancelled = true
	}
	view := map[string]any{
		"finished_at":                 formatAPI(j.finishedAt.String),
		"scanned":                     intOf(payload["scanned"]),
		"identified":                  intOf(payload["identified"]),
		"unidentified":                intOf(payload["unidentified"]),
		"marked_missing":              intOf(payload["marked_missing"]),
		"cleared_missing":             intOf(payload["cleared_missing"]),
		"removed_root_marked_missing": intOf(payload["removed_root_marked_missing"]),
		"removed_root_cleared":        intOf(payload["removed_root_cleared"]),
		"removed_root_conflicts":      intOf(payload["removed_root_conflicts"]),
		"deferred":                    intOf(payload["deferred"]),
		"retried":                     intOf(payload["retried"]),
		"cancelled":                   cancelled,
		"errors":                      stringListOf(payload["error_messages"]),
	}
	return view
}

// ActiveScanJobID returns the id of the current active scan job, if any.
func (s *Service) ActiveScanJobID(ctx context.Context, libID int64) string {
	var id string
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT j.id FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type='library' AND r.resource_id=? AND r.relation='target'
  AND j.job_type='library.scan' AND j.status IN ('queued','running','retry_wait','cancelling','waiting')
ORDER BY j.created_at DESC LIMIT 1`, strconv.FormatInt(libID, 10)).Scan(&id)
	if err != nil {
		return ""
	}
	return id
}

// HasOtherActiveJob reports whether a non-scan active library job exists.
func (s *Service) HasOtherActiveJob(ctx context.Context, libID int64) bool {
	var n int
	_ = s.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type='library' AND r.resource_id=? AND r.relation='target'
  AND j.job_type IN ('library.organize','library.transfer','library.metadata.refresh')
  AND j.status IN ('queued','running','retry_wait','cancelling','waiting')`, strconv.FormatInt(libID, 10)).Scan(&n)
	return n > 0
}

// RefreshStats recomputes the library inventory statistics snapshot.
func (s *Service) RefreshStats(ctx context.Context, libID int64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library SET
  stats_item_count = (
    SELECT COUNT(DISTINCT lf.media_item_id) FROM library_file lf
    WHERE lf.library_id = library.id AND lf.state != 'trashed' AND lf.media_item_id IS NOT NULL AND lf.unidentified_code IS NULL),
  stats_episode_count = CASE WHEN kind = 'tv' THEN (
    SELECT COUNT(*) FROM (
      SELECT DISTINCT lf.media_item_id, lf.season_number, lf.episode_number FROM library_file lf
      WHERE lf.library_id = library.id AND lf.state = 'in_place' AND lf.media_item_id IS NOT NULL AND lf.unidentified_code IS NULL
    )) ELSE 0 END,
  stats_file_count = (SELECT COUNT(*) FROM library_file lf WHERE lf.library_id = library.id AND lf.state = 'in_place'),
  stats_total_size_bytes = (SELECT COALESCE(SUM(lf.size_bytes), 0) FROM library_file lf WHERE lf.library_id = library.id AND lf.state = 'in_place'),
  stats_unidentified_count = (SELECT COUNT(*) FROM library_file lf WHERE lf.library_id = library.id AND lf.state = 'in_place' AND lf.unidentified_code IS NOT NULL AND lf.ignored_at IS NULL),
  stats_missing_count = (SELECT COUNT(*) FROM library_file lf WHERE lf.library_id = library.id AND lf.state = 'missing'),
  stats_ignored_count = (SELECT COUNT(*) FROM library_file lf WHERE lf.library_id = library.id AND lf.state = 'in_place' AND lf.ignored_at IS NOT NULL),
  stats_refreshed_at = ?
WHERE id = ?`, now, libID)
	return err
}
