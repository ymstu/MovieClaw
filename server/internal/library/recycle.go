package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

const trashDirName = ".movieclaw-trash"
const trashRetention = 7 * 24 * time.Hour

type libraryFileRow struct {
	ID                int64
	LibraryID         int64
	MediaItemID       sql.NullInt64
	SeasonNumber      int
	EpisodeNumber     int
	FilePath          string
	SizeBytes         int64
	Resolution        sql.NullString
	MediaSource       sql.NullString
	HDR               sql.NullString
	VideoCodec        sql.NullString
	BitDepth          sql.NullInt64
	AudioStreams      sql.NullString
	ReleaseGroup      sql.NullString
	State             string
	TrashedAt         sql.NullString
	TrashOriginalPath sql.NullString
	PurgeAfter        sql.NullString
	TrashContext      sql.NullString
	LocalBytes        bool
	Container         sql.NullString
}

func loadLibraryFileRow(ctx context.Context, s *Service, fileID int64) (*libraryFileRow, error) {
	var r libraryFileRow
	var local int64
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, library_id, media_item_id, season_number, episode_number, file_path, size_bytes,
       resolution, media_source, hdr, video_codec, bit_depth, audio_streams, release_group,
       state, trashed_at, trash_original_path, purge_after, trash_context, local_bytes, container
FROM library_file WHERE id = ?`, fileID).Scan(
		&r.ID, &r.LibraryID, &r.MediaItemID, &r.SeasonNumber, &r.EpisodeNumber, &r.FilePath, &r.SizeBytes,
		&r.Resolution, &r.MediaSource, &r.HDR, &r.VideoCodec, &r.BitDepth, &r.AudioStreams, &r.ReleaseGroup,
		&r.State, &r.TrashedAt, &r.TrashOriginalPath, &r.PurgeAfter, &r.TrashContext, &local, &r.Container)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.LocalBytes = local != 0
	return &r, nil
}

func nullStrPtr2(v sql.NullString) *string {
	if !v.Valid || v.String == "" {
		return nil
	}
	s := v.String
	return &s
}

func nullTimePtr(v sql.NullString) *string {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	s := formatAPI(v.String)
	return &s
}

func deleteSidecarExt(ext string) bool {
	switch strings.ToLower(ext) {
	case ".srt", ".ass", ".ssa", ".sub", ".sup", ".vtt", ".nfo", ".jpg", ".jpeg", ".png", ".webp":
		return true
	}
	return false
}

func isDeleteSidecar(entryName, stem string) bool {
	ext := filepath.Ext(entryName)
	if !deleteSidecarExt(ext) {
		return false
	}
	base := strings.ToLower(strings.TrimSuffix(entryName, ext))
	stem = strings.ToLower(stem)
	return base == stem || strings.HasPrefix(base, stem+".") || strings.HasPrefix(base, stem+"-")
}

func moveSidecars(src, target string) {
	for _, entry := range FindSidecars(src) {
		tail := SidecarTail(src, entry)
		dst := filepath.Join(filepath.Dir(target), strings.TrimSuffix(filepath.Base(target), filepath.Ext(target))+tail)
		if _, err := os.Stat(dst); err == nil {
			dst = filepath.Join(filepath.Dir(dst), time.Now().UTC().Format("20060102150405")+"-"+filepath.Base(dst))
		}
		_ = os.Rename(entry, dst)
	}
}

// RestoreTrashedFile moves a trashed file back to its original path.
func (s *Service) RestoreTrashedFile(ctx context.Context, fileID int64) (bool, error) {
	r, err := loadLibraryFileRow(ctx, s, fileID)
	if err != nil || r == nil {
		return false, err
	}
	if r.State != "trashed" {
		return false, nil
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if r.TrashOriginalPath.Valid && r.TrashOriginalPath.String != "" {
		src, target := r.FilePath, r.TrashOriginalPath.String
		if _, err := os.Stat(target); err == nil {
			return false, nil
		}
		if _, err := os.Stat(src); err != nil {
			return false, nil
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return false, err
		}
		if err := os.Rename(src, target); err != nil {
			return false, err
		}
		moveSidecars(src, target)
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET file_path = ?, state='in_place', trashed_at=NULL, trash_original_path=NULL, purge_after=NULL, trash_context=NULL, updated_at=? WHERE id=?`, target, now, fileID); err != nil {
			return false, err
		}
		return true, nil
	}
	if r.LocalBytes {
		if _, err := os.Stat(r.FilePath); err != nil {
			return false, nil
		}
	}
	if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET state='in_place', trashed_at=NULL, trash_original_path=NULL, purge_after=NULL, trash_context=NULL, updated_at=? WHERE id=?`, now, fileID); err != nil {
		return false, err
	}
	return true, nil
}

// PurgeTrashedFile deletes the physical file and its ledger row.
func (s *Service) PurgeTrashedFile(ctx context.Context, fileID int64) (bool, error) {
	r, err := loadLibraryFileRow(ctx, s, fileID)
	if err != nil || r == nil {
		return false, err
	}
	if r.State != "trashed" {
		return false, nil
	}
	path := r.FilePath
	if info, err := os.Stat(path); err == nil {
		if info.IsDir() {
			other, err := s.dirHoldsOtherRows(ctx, r.LibraryID, path, r.ID)
			if err != nil || other {
				return false, err
			}
			if err := os.RemoveAll(path); err != nil {
				return false, nil
			}
		} else {
			for _, sidecar := range FindSidecars(path) {
				_ = os.Remove(sidecar)
			}
			if err := os.Remove(path); err != nil {
				return false, nil
			}
		}
	}
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	strmPaths, err := s.cleanupCloudForLibraryFiles(ctx, tx, []int64{fileID})
	if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM library_file WHERE id = ?", fileID); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, err
	}
	removeCloudStrmPaths(strmPaths)
	return true, nil
}

func likeEscaped(prefix string) string {
	prefix = strings.ReplaceAll(prefix, "\\", "\\\\")
	prefix = strings.ReplaceAll(prefix, "%", "\\%")
	prefix = strings.ReplaceAll(prefix, "_", "\\_")
	return prefix
}

func (s *Service) dirHoldsOtherRows(ctx context.Context, libraryID int64, dir string, rowID int64) (bool, error) {
	prefix := likeEscaped(strings.TrimRight(dir, "/") + "/")
	var n int
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_file WHERE library_id=? AND id!=? AND (file_path = ? OR file_path LIKE ? ESCAPE '\') LIMIT 1`, libraryID, rowID, dir, prefix+"%").Scan(&n)
	return n > 0, err
}

func (s *Service) dirHoldsOtherItem(ctx context.Context, libraryID int64, dir string, mediaItemID int64) (bool, error) {
	prefix := likeEscaped(strings.TrimRight(dir, "/") + "/")
	var n int
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM library_file WHERE library_id=? AND (media_item_id IS NULL OR media_item_id != ?) AND (file_path = ? OR file_path LIKE ? ESCAPE '\') LIMIT 1`, libraryID, mediaItemID, dir, prefix+"%").Scan(&n)
	return n > 0, err
}

func safeInsideRoots(path string, roots []string) bool {
	cleaned := filepath.Clean(path)
	for _, root := range roots {
		rc := strings.TrimRight(filepath.Clean(root), "/")
		if strings.HasPrefix(cleaned, rc+"/") {
			return true
		}
	}
	return false
}

// DeleteResult mirrors ItemDeleteResultView.
type DeleteResult struct {
	RemovedPaths []string `json:"removed_paths"`
	RowsDeleted  int      `json:"rows_deleted"`
	FreedBytes   int64    `json:"freed_bytes"`
	DryRun       bool     `json:"dry_run"`
	Errors       []string `json:"errors"`
	FollowUps    []any    `json:"follow_ups"`
}

func trashContextReason(raw sql.NullString) string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return "unknown"
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(raw.String), &ctx); err != nil {
		return "unknown"
	}
	if r, ok := ctx["reason"].(string); ok && r != "" {
		return r
	}
	return "unknown"
}

func trashContextString(raw sql.NullString, field string) *string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(raw.String), &ctx); err != nil {
		return nil
	}
	if v, ok := ctx[field].(string); ok && v != "" {
		return &v
	}
	return nil
}

// TrashNoteForFile mirrors legacy _trash_note: audit note + trigger label for
// a trashed row; nil unless the row is trashed and has a non-empty context.
func TrashNoteForFile(state string, raw sql.NullString) *string {
	if state != "trashed" || !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(raw.String), &ctx); err != nil {
		return nil
	}
	note, _ := ctx["note"].(string)
	label := ""
	if trig, ok := ctx["trigger"].(map[string]any); ok {
		label, _ = trig["label"].(string)
	}
	var out string
	if note != "" && label != "" {
		out = fmt.Sprintf("%s（%s）", note, label)
	} else if note != "" {
		out = note
	} else {
		out = label
	}
	if out == "" {
		return nil
	}
	return &out
}

func trashTriggerLabel(raw sql.NullString) *string {
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return nil
	}
	var ctx map[string]any
	if err := json.Unmarshal([]byte(raw.String), &ctx); err != nil {
		return nil
	}
	if trig, ok := ctx["trigger"].(map[string]any); ok {
		if v, ok := trig["label"].(string); ok && v != "" {
			return &v
		}
	}
	return nil
}

// TrashedFileView mirrors the API schema.
type TrashedFileView struct {
	ID                int64   `json:"id"`
	FileName          string  `json:"file_name"`
	FilePath          string  `json:"file_path"`
	TrashOriginalPath *string `json:"trash_original_path"`
	KeptInPlace       bool    `json:"kept_in_place"`
	SizeBytes         int64   `json:"size_bytes"`
	Resolution        *string `json:"resolution"`
	MediaSource       *string `json:"media_source"`
	HDR               *string `json:"hdr"`
	VideoCodec        *string `json:"video_codec"`
	BitDepth          *int    `json:"bit_depth"`
	AudioLabel        *string `json:"audio_label"`
	ReleaseGroup      *string `json:"release_group"`
	SeasonNumber      int     `json:"season_number"`
	EpisodeNumber     int     `json:"episode_number"`
	EpisodeTitle      *string `json:"episode_title"`
	TrashedAt         *string `json:"trashed_at"`
	PurgeAfter        *string `json:"purge_after"`
	Reason            *string `json:"reason"`
	Note              *string `json:"note"`
	LastError         *string `json:"last_error"`
}

type TrashedLibraryRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

type TrashedItemRef struct {
	ID        int64   `json:"id"`
	Title     string  `json:"title"`
	Year      *int    `json:"year"`
	Kind      string  `json:"kind"`
	PosterURL *string `json:"poster_url"`
}

type TrashedQuality struct {
	Tiers         map[string]int    `json:"tiers"`
	TierLabels    map[string]string `json:"tier_labels"`
	HDR           []string          `json:"hdr"`
	VideoCodecs   []string          `json:"video_codecs"`
	AudioLabels   []string          `json:"audio_labels"`
	ReleaseGroups []string          `json:"release_groups"`
}

// TrashedItemView is one grouped row in the recycle list.
type TrashedItemView struct {
	Key                string            `json:"key"`
	Library            TrashedLibraryRef `json:"library"`
	MediaItem          *TrashedItemRef   `json:"media_item"`
	Seasons            []int             `json:"seasons"`
	FileCount          int               `json:"file_count"`
	TotalBytes         int64             `json:"total_bytes"`
	EarliestPurgeAfter *string           `json:"earliest_purge_after"`
	LatestPurgeAfter   *string           `json:"latest_purge_after"`
	Reasons            map[string]int    `json:"reasons"`
	Note               *string           `json:"note"`
	TriggerLabel       *string           `json:"trigger_label"`
	LatestTrashedAt    *string           `json:"latest_trashed_at"`
	Quality            TrashedQuality    `json:"quality"`
	Files              []TrashedFileView `json:"files"`
}

type TrashedLibraryCount struct {
	LibraryID int64  `json:"library_id"`
	Name      string `json:"name"`
	Count     int    `json:"count"`
}

type TrashedReasonCount struct {
	Reason string `json:"reason"`
	Count  int    `json:"count"`
}

type TrashedFilesData struct {
	TotalFiles   int                   `json:"total_files"`
	TotalItems   int                   `json:"total_items"`
	TotalBytes   int64                 `json:"total_bytes"`
	DueWithin24H int                   `json:"due_within_24h"`
	KeptInPlace  int                   `json:"kept_in_place"`
	ByLibrary    []TrashedLibraryCount `json:"by_library"`
	ByReason     []TrashedReasonCount  `json:"by_reason"`
	Items        []TrashedItemView     `json:"items"`
}

type TrashedBatchFailure struct {
	ID       int64  `json:"id"`
	FileName string `json:"file_name"`
	Error    string `json:"error"`
}

type TrashedBatchResult struct {
	Done      int                   `json:"done"`
	Failed    []TrashedBatchFailure `json:"failed"`
	Remaining int                   `json:"remaining"`
}

type TrashFilter struct {
	Q         string
	LibraryID *int64
	Reason    string
}

func trashConditions(f TrashFilter) (string, []any) {
	conds := []string{"lf.state = 'trashed'"}
	var args []any
	if strings.TrimSpace(f.Q) != "" {
		needle := "%" + strings.TrimSpace(f.Q) + "%"
		conds = append(conds, "(lf.file_path LIKE ? OR i.title LIKE ? OR i.original_title LIKE ?)")
		args = append(args, needle, needle, needle)
	}
	if f.LibraryID != nil {
		conds = append(conds, "lf.library_id = ?")
		args = append(args, *f.LibraryID)
	}
	if f.Reason != "" {
		conds = append(conds, "COALESCE(json_extract(lf.trash_context, '$.reason'), 'unknown') = ?")
		args = append(args, f.Reason)
	}
	return strings.Join(conds, " AND "), args
}

// ListTrashed returns the grouped recycle bin page.
func (s *Service) ListTrashed(ctx context.Context, f TrashFilter, limit, offset int) (*TrashedFilesData, error) {
	where, args := trashConditions(f)
	now := time.Now().UTC()
	dueBy := settings.FormatDBTime(now.Add(24 * time.Hour))
	out := &TrashedFilesData{ByLibrary: []TrashedLibraryCount{}, ByReason: []TrashedReasonCount{}, Items: []TrashedItemView{}}
	if err := s.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*), COUNT(DISTINCT COALESCE(lf.media_item_id, -lf.id)), COALESCE(SUM(lf.size_bytes), 0),
       COALESCE(SUM(CASE WHEN lf.purge_after IS NOT NULL AND lf.purge_after <= ? THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN lf.trash_original_path IS NULL THEN 1 ELSE 0 END), 0)
FROM library_file lf LEFT JOIN media_item i ON i.id = lf.media_item_id WHERE `+where,
		append([]any{dueBy}, args...)...).Scan(&out.TotalFiles, &out.TotalItems, &out.TotalBytes, &out.DueWithin24H, &out.KeptInPlace); err != nil {
		return nil, err
	}
	// by_library ignores the library filter.
	fNoLib := f
	fNoLib.LibraryID = nil
	whereNoLib, argsNoLib := trashConditions(fNoLib)
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT l.id, l.name, COUNT(lf.id) FROM library_file lf
LEFT JOIN media_item i ON i.id = lf.media_item_id
JOIN library l ON l.id = lf.library_id
WHERE `+whereNoLib+` GROUP BY l.id, l.name, l.sort_order ORDER BY l.sort_order, l.id`, argsNoLib...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c TrashedLibraryCount
		if err := rows.Scan(&c.LibraryID, &c.Name, &c.Count); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.ByLibrary = append(out.ByLibrary, c)
	}
	_ = rows.Close()
	// by_reason ignores the reason filter.
	fNoReason := f
	fNoReason.Reason = ""
	whereNoReason, argsNoReason := trashConditions(fNoReason)
	rows, err = s.DB.SQL.QueryContext(ctx, `
SELECT COALESCE(json_extract(lf.trash_context, '$.reason'), 'unknown') AS r, COUNT(lf.id)
FROM library_file lf LEFT JOIN media_item i ON i.id = lf.media_item_id
WHERE `+whereNoReason+` GROUP BY r ORDER BY COUNT(lf.id) DESC`, argsNoReason...)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c TrashedReasonCount
		if err := rows.Scan(&c.Reason, &c.Count); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out.ByReason = append(out.ByReason, c)
	}
	_ = rows.Close()

	keyExpr := "COALESCE(lf.media_item_id, -lf.id)"
	pageRows, err := s.DB.SQL.QueryContext(ctx, `
SELECT `+keyExpr+` AS k, MIN(lf.purge_after), MAX(lf.trashed_at)
FROM library_file lf LEFT JOIN media_item i ON i.id = lf.media_item_id
WHERE `+where+`
GROUP BY k
ORDER BY CASE WHEN MIN(lf.purge_after) IS NULL THEN 1 ELSE 0 END, MIN(lf.purge_after) ASC, MAX(lf.trashed_at) DESC, k ASC
LIMIT ? OFFSET ?`, append(args, limit, offset)...)
	if err != nil {
		return nil, err
	}
	var keys []int64
	for pageRows.Next() {
		var k int64
		var minPurge, maxTrashed sql.NullString
		if err := pageRows.Scan(&k, &minPurge, &maxTrashed); err != nil {
			_ = pageRows.Close()
			return nil, err
		}
		keys = append(keys, k)
	}
	_ = pageRows.Close()
	for _, k := range keys {
		item, err := s.trashedGroupView(ctx, k, f)
		if err != nil {
			return nil, err
		}
		if item != nil {
			out.Items = append(out.Items, *item)
		}
	}
	return out, nil
}

func (s *Service) trashedGroupView(ctx context.Context, key int64, f TrashFilter) (*TrashedItemView, error) {
	where, args := trashConditions(f)
	keyCond := "COALESCE(lf.media_item_id, -lf.id) = ?"
	args = append(args, key)
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.id, lf.library_id, lf.media_item_id, lf.season_number, lf.episode_number, lf.file_path,
       lf.size_bytes, lf.resolution, lf.media_source, lf.hdr, lf.video_codec, lf.bit_depth,
       lf.audio_streams, lf.release_group, lf.state, lf.trashed_at, lf.trash_original_path,
       lf.purge_after, lf.trash_context, lf.local_bytes, lf.container
FROM library_file lf LEFT JOIN media_item i ON i.id = lf.media_item_id
WHERE `+where+` AND `+keyCond, args...)
	if err != nil {
		return nil, err
	}
	var files []libraryFileRow
	for rows.Next() {
		var r libraryFileRow
		var local int64
		if err := rows.Scan(&r.ID, &r.LibraryID, &r.MediaItemID, &r.SeasonNumber, &r.EpisodeNumber, &r.FilePath,
			&r.SizeBytes, &r.Resolution, &r.MediaSource, &r.HDR, &r.VideoCodec, &r.BitDepth, &r.AudioStreams,
			&r.ReleaseGroup, &r.State, &r.TrashedAt, &r.TrashOriginalPath, &r.PurgeAfter, &r.TrashContext, &local, &r.Container); err != nil {
			_ = rows.Close()
			return nil, err
		}
		r.LocalBytes = local != 0
		files = append(files, r)
	}
	_ = rows.Close()
	if len(files) == 0 {
		return nil, nil
	}
	var libName string
	_ = s.DB.SQL.QueryRowContext(ctx, "SELECT name FROM library WHERE id = ?", files[0].LibraryID).Scan(&libName)
	itemKind := ""
	var itemTitle, itemOrig sql.NullString
	var itemYear sql.NullInt64
	var posterPath sql.NullString
	var itemRef *TrashedItemRef
	if key > 0 {
		var title string
		var year sql.NullInt64
		var kind string
		var posterFile sql.NullString
		if err := s.DB.SQL.QueryRowContext(ctx, `SELECT i.title, i.year, i.kind, i.poster_path, i.original_title, mm.poster_file
FROM media_item i LEFT JOIN media_metadata mm ON mm.media_item_id = i.id WHERE i.id = ?`, key).Scan(&title, &year, &kind, &posterPath, &itemOrig, &posterFile); err == nil {
			itemKind = kind
			itemTitle = sql.NullString{String: title, Valid: true}
			itemYear = year
			var yearPtr *int
			if year.Valid {
				y := int(year.Int64)
				yearPtr = &y
			}
			var posterURL *string
			if posterFile.Valid && strings.TrimSpace(posterFile.String) != "" {
				version := int64(0)
				if info, err := os.Stat(filepath.Join(s.MetadataDir, "images", posterFile.String)); err == nil {
					version = info.ModTime().Unix()
				}
				u := fmt.Sprintf("/images/assets/%s?v=%d", posterFile.String, version)
				posterURL = &u
			} else if posterPath.Valid && posterPath.String != "" {
				u := tmdb.RemoteImageURL(tmdb.ImageBaseURL(), "original", posterPath.String)
				posterURL = &u
			}
			itemRef = &TrashedItemRef{ID: key, Title: title, Year: yearPtr, Kind: kind, PosterURL: posterURL}
		}
	} else {
		if err := s.DB.SQL.QueryRowContext(ctx, "SELECT title, year, kind, poster_path, original_title FROM media_item WHERE id = ?", files[0].MediaItemID.Int64).Scan(&itemTitle.String, &itemYear, &itemKind, &posterPath, &itemOrig); err == nil {
			itemTitle.Valid = true
		}
	}
	if itemKind == "tv" {
		sort.SliceStable(files, func(i, j int) bool {
			if files[i].SeasonNumber != files[j].SeasonNumber {
				return files[i].SeasonNumber < files[j].SeasonNumber
			}
			if files[i].EpisodeNumber != files[j].EpisodeNumber {
				return files[i].EpisodeNumber < files[j].EpisodeNumber
			}
			return files[i].ID < files[j].ID
		})
	} else {
		sort.SliceStable(files, func(i, j int) bool {
			if files[i].SizeBytes != files[j].SizeBytes {
				return files[i].SizeBytes > files[j].SizeBytes
			}
			return files[i].ID < files[j].ID
		})
	}
	epTitles := map[[3]int64]string{}
	if itemKind == "tv" && key > 0 {
		if erows, err := s.DB.SQL.QueryContext(ctx, "SELECT season_number, episode_number, name FROM media_episode WHERE media_item_id = ?", key); err == nil {
			for erows.Next() {
				var sn, en int
				var name string
				if err := erows.Scan(&sn, &en, &name); err == nil && name != "" {
					epTitles[[3]int64{key, int64(sn), int64(en)}] = name
				}
			}
			_ = erows.Close()
		}
	}
	view := &TrashedItemView{
		Key: fmt.Sprintf("%d", key), Library: TrashedLibraryRef{ID: files[0].LibraryID, Name: libName},
		MediaItem: itemRef, Seasons: []int{}, FileCount: len(files),
		Reasons: map[string]int{},
		Quality: TrashedQuality{Tiers: map[string]int{}, TierLabels: map[string]string{}, HDR: []string{}, VideoCodecs: []string{}, AudioLabels: []string{}, ReleaseGroups: []string{}},
		Files:   make([]TrashedFileView, 0, len(files)),
	}
	reasons := map[string]int{}
	tiers := map[string]int{}
	tierLabels := map[string]string{}
	hdrSet, codecSet, audioSet, groupSet := map[string]bool{}, map[string]bool{}, map[string]bool{}, map[string]bool{}
	notes := map[string]bool{}
	seasonSet := map[int]bool{}
	var latestTrashed sql.NullString
	var triggerLabel *string
	var earliestPurge, latestPurge sql.NullString
	for _, r := range files {
		if r.SeasonNumber > 0 && itemKind == "tv" {
			seasonSet[r.SeasonNumber] = true
		}
		reason := trashContextReason(r.TrashContext)
		reasons[reason]++
		tier := strings.TrimSpace(strings.Join(nonEmpty(r.Resolution.String, r.MediaSource.String), " "))
		if tier == "" {
			tier = "未知规格"
			tierLabels[tier] = i18n.T("zh-Hans", "library.recycle.unknownSpec", nil)
		}
		tiers[tier]++
		if _, ok := tierLabels[tier]; !ok {
			tierLabels[tier] = tier
		}
		if note := trashContextString(r.TrashContext, "note"); note != nil {
			notes[*note] = true
		}
		if r.HDR.Valid && r.HDR.String != "" {
			hdrSet[r.HDR.String] = true
		}
		if r.VideoCodec.Valid && r.VideoCodec.String != "" {
			codecSet[r.VideoCodec.String] = true
		}
		if r.AudioStreams.Valid && r.AudioStreams.String != "" {
			var streams []any
			if json.Unmarshal([]byte(r.AudioStreams.String), &streams) == nil {
				if label := AudioLabel(streams); label != nil {
					audioSet[*label] = true
				}
			}
		}
		if r.ReleaseGroup.Valid && r.ReleaseGroup.String != "" {
			groupSet[r.ReleaseGroup.String] = true
		}
		if r.TrashedAt.Valid && (!latestTrashed.Valid || r.TrashedAt.String > latestTrashed.String) {
			latestTrashed = r.TrashedAt
			triggerLabel = trashTriggerLabel(r.TrashContext)
		}
		if r.PurgeAfter.Valid && r.PurgeAfter.String != "" {
			if !earliestPurge.Valid || r.PurgeAfter.String < earliestPurge.String {
				earliestPurge = r.PurgeAfter
			}
			if !latestPurge.Valid || r.PurgeAfter.String > latestPurge.String {
				latestPurge = r.PurgeAfter
			}
		}
		var bitDepth *int
		if r.BitDepth.Valid {
			b := int(r.BitDepth.Int64)
			bitDepth = &b
		}
		var audioLabel *string
		if r.AudioStreams.Valid && r.AudioStreams.String != "" {
			var streams []any
			if json.Unmarshal([]byte(r.AudioStreams.String), &streams) == nil {
				audioLabel = AudioLabel(streams)
			}
		}
		var epTitle *string
		if itemKind == "tv" && r.MediaItemID.Valid {
			if t, ok := epTitles[[3]int64{r.MediaItemID.Int64, int64(r.SeasonNumber), int64(r.EpisodeNumber)}]; ok {
				tt := t
				epTitle = &tt
			}
		}
		view.Files = append(view.Files, TrashedFileView{
			ID: r.ID, FileName: filepath.Base(r.FilePath), FilePath: r.FilePath,
			TrashOriginalPath: nullStrPtr2(r.TrashOriginalPath), KeptInPlace: !r.TrashOriginalPath.Valid,
			SizeBytes: r.SizeBytes, Resolution: nullStrPtr2(r.Resolution), MediaSource: nullStrPtr2(r.MediaSource),
			HDR: nullStrPtr2(r.HDR), VideoCodec: nullStrPtr2(r.VideoCodec), BitDepth: bitDepth,
			AudioLabel: audioLabel, ReleaseGroup: nullStrPtr2(r.ReleaseGroup),
			SeasonNumber: r.SeasonNumber, EpisodeNumber: r.EpisodeNumber, EpisodeTitle: epTitle,
			TrashedAt: nullTimePtr(r.TrashedAt), PurgeAfter: nullTimePtr(r.PurgeAfter),
			Reason: strPtrOf(reason), Note: trashContextString(r.TrashContext, "note"),
			LastError: trashContextString(r.TrashContext, "last_error"),
		})
		view.TotalBytes += r.SizeBytes
	}
	view.Reasons = reasons
	view.Quality.Tiers = tiers
	view.Quality.TierLabels = tierLabels
	view.Quality.HDR = sortedKeys(hdrSet)
	view.Quality.VideoCodecs = sortedKeys(codecSet)
	view.Quality.AudioLabels = sortedKeys(audioSet)
	view.Quality.ReleaseGroups = sortedKeys(groupSet)
	if len(notes) == 1 {
		for n := range notes {
			nn := n
			view.Note = &nn
		}
	}
	view.TriggerLabel = triggerLabel
	view.LatestTrashedAt = nullTimePtr(latestTrashed)
	view.EarliestPurgeAfter = nullTimePtr(earliestPurge)
	view.LatestPurgeAfter = nullTimePtr(latestPurge)
	seasons := make([]int, 0, len(seasonSet))
	for s := range seasonSet {
		seasons = append(seasons, s)
	}
	sort.Ints(seasons)
	view.Seasons = seasons
	return view, nil
}

func nonEmpty(a, b string) []string {
	var out []string
	if a != "" {
		out = append(out, a)
	}
	if b != "" {
		out = append(out, b)
	}
	return out
}

func strPtrOf(s string) *string { return &s }

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (s *Service) setTrashLastError(ctx context.Context, fileID int64, errKey string) {
	row, err := loadLibraryFileRow(ctx, s, fileID)
	if err != nil || row == nil {
		return
	}
	ctxMap := map[string]any{}
	if row.TrashContext.Valid && row.TrashContext.String != "" {
		_ = json.Unmarshal([]byte(row.TrashContext.String), &ctxMap)
	}
	ctxMap["last_error"] = i18n.T("zh-Hans", errKey, nil)
	raw, _ := json.Marshal(ctxMap)
	now := settings.FormatDBTime(time.Now().UTC())
	_, _ = s.DB.SQL.ExecContext(ctx, "UPDATE library_file SET trash_context = ?, updated_at = ? WHERE id = ?", string(raw), now, fileID)
}

// PurgeDueTrashed removes trashed ledger rows whose retention period has
// elapsed. Rows whose physical file is already gone are removed as well.
func (s *Service) PurgeDueTrashed(ctx context.Context, now time.Time) (int, error) {
	nowStr := settings.FormatDBTime(now.UTC())
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, file_path, purge_after, local_bytes FROM library_file WHERE state = 'trashed' ORDER BY id`)
	if err != nil {
		return 0, err
	}
	type dueRow struct {
		id         int64
		filePath   string
		purgeAfter sql.NullString
		localBytes int64
	}
	var due []dueRow
	var vanished []int64
	for rows.Next() {
		var r dueRow
		if err := rows.Scan(&r.id, &r.filePath, &r.purgeAfter, &r.localBytes); err != nil {
			_ = rows.Close()
			return 0, err
		}
		if r.localBytes != 0 {
			if _, statErr := os.Stat(r.filePath); os.IsNotExist(statErr) {
				vanished = append(vanished, r.id)
				continue
			}
		}
		if r.purgeAfter.Valid && r.purgeAfter.String <= nowStr {
			due = append(due, r)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return 0, err
	}
	_ = rows.Close()
	purged := 0
	if len(vanished) > 0 {
		tx, err := s.DB.SQL.BeginTx(ctx, nil)
		if err != nil {
			return purged, err
		}
		strmPaths, err := s.cleanupCloudForLibraryFiles(ctx, tx, vanished)
		if err != nil {
			_ = tx.Rollback()
			return purged, err
		}
		for _, id := range vanished {
			if _, err := tx.ExecContext(ctx, "DELETE FROM library_file WHERE id = ? AND state = 'trashed'", id); err != nil {
				_ = tx.Rollback()
				return purged, err
			}
			purged++
		}
		if err := tx.Commit(); err != nil {
			return purged, err
		}
		removeCloudStrmPaths(strmPaths)
	}
	for _, r := range due {
		ok, err := s.PurgeTrashedFile(ctx, r.id)
		if err != nil {
			return purged, err
		}
		if ok {
			purged++
		}
	}
	return purged, nil
}

// BatchTrashed restores or purges up to len(ids) trashed files.
func (s *Service) BatchTrashed(ctx context.Context, ids []int64, action string) (*TrashedBatchResult, error) {
	res := &TrashedBatchResult{Failed: []TrashedBatchFailure{}}
	for _, fileID := range ids {
		row, err := loadLibraryFileRow(ctx, s, fileID)
		if err != nil {
			return nil, err
		}
		if row == nil {
			res.Failed = append(res.Failed, TrashedBatchFailure{ID: fileID, FileName: fmt.Sprintf("#%d", fileID), Error: i18n.T("zh-Hans", "library.recycle.fileMissing", nil)})
			continue
		}
		fileName := filepath.Base(row.FilePath)
		if row.State != "trashed" {
			res.Failed = append(res.Failed, TrashedBatchFailure{ID: fileID, FileName: fileName, Error: i18n.T("zh-Hans", "library.recycle.notTrashed", nil)})
			continue
		}
		var ok bool
		var errKey string
		if action == "purge" {
			ok, err = s.PurgeTrashedFile(ctx, fileID)
			errKey = "library.recycle.purgeFailed"
		} else {
			ok, err = s.RestoreTrashedFile(ctx, fileID)
			errKey = "library.recycle.restoreFailed"
		}
		if err != nil {
			return nil, err
		}
		if ok {
			res.Done++
		} else {
			s.setTrashLastError(ctx, fileID, errKey)
			res.Failed = append(res.Failed, TrashedBatchFailure{ID: fileID, FileName: fileName, Error: i18n.T("zh-Hans", errKey, nil)})
		}
	}
	return res, nil
}

// PurgeTrashedFiltered purges up to limit matching rows and reports remaining.
func (s *Service) PurgeTrashedFiltered(ctx context.Context, f TrashFilter, limit int) (*TrashedBatchResult, error) {
	where, args := trashConditions(f)
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.id FROM library_file lf LEFT JOIN media_item i ON i.id = lf.media_item_id
WHERE `+where+` ORDER BY CASE WHEN lf.purge_after IS NULL THEN 1 ELSE 0 END, lf.purge_after ASC, lf.id ASC`, args...)
	if err != nil {
		return nil, err
	}
	var all []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		all = append(all, id)
	}
	_ = rows.Close()
	ids := all
	remaining := 0
	if len(all) > limit {
		ids = all[:limit]
		remaining = len(all) - limit
	}
	res, err := s.BatchTrashed(ctx, ids, "purge")
	if err != nil {
		return nil, err
	}
	res.Remaining = remaining
	return res, nil
}
