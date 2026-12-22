package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Duplicate scan: classify detected units into the three tiers, rebuild the
// conclusion table, and read it back for the page. Ported from
// services/library/duplicate_scan.py.

// DuplicateJobType is the job type of one duplicate scan.
const DuplicateJobType = "library.duplicate-scan"

// DuplicateScanDedupeKey allows one duplicate scan at a time.
const DuplicateScanDedupeKey = DuplicateJobType

// Tiers, in the order the page shows them: easy first, thoughtful last.
var duplicateTierOrder = []string{"safe", "suggested", "review"}

// Review groups, biggest trade-off first.
var duplicateReviewKindOrder = []string{"resolution", "hdr", "same_tier", "unknown"}

// duplicateInsertChunk is how many conclusion rows go in per flush.
const duplicateInsertChunk = 500

// classify places one unit in a tier and, for review, names the trade-off.
// Only "identical" (physically proven) and a complete ladder win may suggest
// batch cleanup.
func classify(unit *DupUnit) (string, *string) {
	if unit.Bucket == BucketIdentical {
		return "safe", nil
	}
	best := unit.SuggestedFile()
	if best != nil && best.SuggestBasis == basisLadder && !best.SuggestPartial {
		return "suggested", nil
	}
	partial := best != nil && best.SuggestPartial
	kind := reviewKind(unit.Files, partial)
	return "review", &kind
}

// reviewKind names what the user is actually deciding between.
func reviewKind(files []*DupFile, partial bool) string {
	if partial || anyMissingResolution(files) {
		return "unknown"
	}
	if len(distinctResolution(files)) > 1 {
		return "resolution"
	}
	if len(distinctHDR(files)) > 1 {
		return "hdr"
	}
	return "same_tier"
}

func anyMissingResolution(files []*DupFile) bool {
	for _, f := range files {
		if strings.TrimSpace(f.Row.Resolution) == "" {
			return true
		}
	}
	return false
}

func distinctResolution(files []*DupFile) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		out[f.Row.Resolution] = true
	}
	return out
}

func distinctHDR(files []*DupFile) map[string]bool {
	out := map[string]bool{}
	for _, f := range files {
		out[f.Row.HDR] = true
	}
	return out
}

// DuplicateScanResult is one scan's output and the numbers stored on the job.
type DuplicateScanResult struct {
	Units          int
	Files          int
	Bytes          int64
	UpgradingUnits int
	KeepOldItems   int
	ScannedAt      string
}

// ScanDuplicates runs one pass over every library and rebuilds the conclusion
// table. A full rebuild beats an incremental index here: duplicates change on
// import, upgrade, scan and manual delete, and the cost is paid once per job.
func (s *Service) ScanDuplicates(ctx context.Context, progress DuplicateProgress) (*DuplicateScanResult, error) {
	report, err := s.DetectDuplicates(ctx, DuplicateDetectOptions{}, progress)
	if err != nil {
		return nil, err
	}
	tick(progress, "persist", "library.duplicateScan.persist", nil, 0, 0)
	now := settings.FormatDBTime(time.Now().UTC())
	result := &DuplicateScanResult{
		UpgradingUnits: report.UpgradingUnits,
		KeepOldItems:   report.KeepOldItems,
		ScannedAt:      now,
	}

	type row struct {
		libraryID   int64
		itemID      int64
		season      int
		episode     int
		bucket      string
		tier        string
		reviewKind  *string
		fileIDs     []int64
		suggestedID int64
		reason      *string
		extraFiles  int
		extraBytes  int64
	}
	rows := make([]row, 0, report.TotalItems)
	for _, item := range report.Items {
		for _, season := range item.Seasons {
			for _, unit := range season.Units {
				tier, kind := classify(unit)
				extras := unit.Extras()
				ids := make([]int64, 0, len(unit.Files))
				for _, f := range unit.Files {
					ids = append(ids, f.Row.ID)
				}
				sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
				var extraBytes int64
				for _, f := range extras {
					extraBytes += f.Row.SizeBytes
				}
				var suggestedID int64
				var reason *string
				if best := unit.SuggestedFile(); best != nil {
					suggestedID = best.Row.ID
					reason = best.SuggestReason
				}
				rows = append(rows, row{
					libraryID: item.Library.ID, itemID: item.Item.ID,
					season: unit.SeasonNumber, episode: unit.EpisodeNumber,
					bucket: string(unit.Bucket), tier: tier, reviewKind: kind,
					fileIDs: ids, suggestedID: suggestedID, reason: reason,
					extraFiles: len(extras), extraBytes: extraBytes,
				})
				result.Units++
				result.Files += len(extras)
				result.Bytes += extraBytes
			}
		}
	}

	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `DELETE FROM library_duplicate_unit`); err != nil {
		return nil, err
	}
	for start := 0; start < len(rows); start += duplicateInsertChunk {
		end := start + duplicateInsertChunk
		if end > len(rows) {
			end = len(rows)
		}
		var sb strings.Builder
		args := make([]any, 0, (end-start)*16)
		sb.WriteString(`INSERT INTO library_duplicate_unit (created_at, updated_at, library_id, media_item_id,
  season_number, episode_number, bucket, tier, review_kind, file_ids, suggested_file_id,
  suggest_reason, extra_files, extra_bytes, scanned_at) VALUES `)
		for i := start; i < end; i++ {
			r := rows[i]
			if i > start {
				sb.WriteString(",")
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			rawIDs, _ := json.Marshal(r.fileIDs)
			var kind any
			if r.reviewKind != nil {
				kind = *r.reviewKind
			}
			var reason any
			if r.reason != nil {
				reason = *r.reason
			}
			args = append(args, now, now, r.libraryID, r.itemID, r.season, r.episode, r.bucket, r.tier,
				kind, string(rawIDs), r.suggestedID, reason, r.extraFiles, r.extraBytes, now)
		}
		if _, err := tx.ExecContext(ctx, sb.String(), args...); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return result, nil
}

// DuplicateGroupStats is how much work one tier (or one review group) holds.
type DuplicateGroupStats struct {
	Key   string
	Units int
	Files int
	Bytes int64
}

// DuplicateSummary is the three tiers plus the review groups.
type DuplicateSummary struct {
	Tiers        []DuplicateGroupStats
	ReviewGroups []DuplicateGroupStats
	TotalUnits   int
	TotalFiles   int
	TotalBytes   int64
}

// SummarizeDuplicateUnits aggregates the conclusion table in one query.
func (s *Service) SummarizeDuplicateUnits(ctx context.Context, libraryID *int64) (*DuplicateSummary, error) {
	query := `
SELECT tier, review_kind, COUNT(id), COALESCE(SUM(extra_files), 0), COALESCE(SUM(extra_bytes), 0)
FROM library_duplicate_unit`
	args := []any{}
	if libraryID != nil {
		query += ` WHERE library_id = ?`
		args = append(args, *libraryID)
	}
	query += ` GROUP BY tier, review_kind`
	rows, err := s.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	summary := &DuplicateSummary{}
	tiers := map[string]*DuplicateGroupStats{}
	for _, key := range duplicateTierOrder {
		tiers[key] = &DuplicateGroupStats{Key: key}
	}
	groups := map[string]*DuplicateGroupStats{}
	for _, key := range duplicateReviewKindOrder {
		groups[key] = &DuplicateGroupStats{Key: key}
	}
	for rows.Next() {
		var tier string
		var reviewKind sql.NullString
		var units, files int
		var bytes int64
		if err := rows.Scan(&tier, &reviewKind, &units, &files, &bytes); err != nil {
			return nil, err
		}
		if bucket, ok := tiers[tier]; ok {
			bucket.Units += units
			bucket.Files += files
			bucket.Bytes += bytes
		}
		if group, ok := groups[reviewKind.String]; ok && reviewKind.Valid {
			group.Units += units
			group.Files += files
			group.Bytes += bytes
		}
		summary.TotalUnits += units
		summary.TotalFiles += files
		summary.TotalBytes += bytes
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for _, key := range duplicateTierOrder {
		summary.Tiers = append(summary.Tiers, *tiers[key])
	}
	for _, key := range duplicateReviewKindOrder {
		if groups[key].Units > 0 {
			summary.ReviewGroups = append(summary.ReviewGroups, *groups[key])
		}
	}
	return summary, nil
}

// DuplicateListFilter narrows the duplicate list.
type DuplicateListFilter struct {
	Tier        *string
	ReviewKind  *string
	LibraryID   *int64
	MediaItemID *int64
	Q           string
	Limit       int
	Offset      int
}

// duplicateUnitRow is one library_duplicate_unit row.
type duplicateUnitRow struct {
	ID            int64
	LibraryID     int64
	MediaItemID   int64
	SeasonNumber  int
	EpisodeNumber int
	Bucket        string
	FileIDs       []int64
	SuggestedID   int64
	SuggestReason *string
}

// ListDuplicateItems reads the conclusion table by item. limit=0 only counts.
func (s *Service) ListDuplicateItems(ctx context.Context, filter DuplicateListFilter) (int, []DupItem, error) {
	keyed := `
SELECT u.media_item_id, MIN(l.name) AS library_name, MIN(i.title) AS title
FROM library_duplicate_unit u
JOIN media_item i ON i.id = u.media_item_id
JOIN library l ON l.id = u.library_id`
	where, args := duplicateScope(filter)
	keyed += where
	if q := strings.TrimSpace(filter.Q); q != "" {
		keyed += ` AND (i.title LIKE ? OR i.original_title LIKE ?)`
		needle := "%" + q + "%"
		args = append(args, needle, needle)
	}
	keyed += ` GROUP BY u.media_item_id`

	var total int
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM (`+keyed+`)`, args...).Scan(&total); err != nil {
		return 0, nil, err
	}
	if filter.Limit <= 0 || total == 0 {
		return total, nil, nil
	}
	pageArgs := append(append([]any{}, args...), filter.Limit, filter.Offset)
	page, err := s.DB.SQL.QueryContext(ctx, keyed+
		` ORDER BY library_name, title, u.media_item_id LIMIT ? OFFSET ?`, pageArgs...)
	if err != nil {
		return 0, nil, err
	}
	var itemIDs []int64
	for page.Next() {
		var itemID int64
		var libraryName, title string
		if err := page.Scan(&itemID, &libraryName, &title); err != nil {
			_ = page.Close()
			return 0, nil, err
		}
		itemIDs = append(itemIDs, itemID)
	}
	_ = page.Close()
	if err := page.Err(); err != nil {
		return 0, nil, err
	}
	if len(itemIDs) == 0 {
		return total, nil, nil
	}

	placeholders := make([]string, 0, len(itemIDs))
	args = args[:0]
	for _, id := range itemIDs {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	where, scopedArgs := duplicateScope(filter)
	args = append(args, scopedArgs...)
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, library_id, media_item_id, season_number, episode_number, bucket, file_ids,
       suggested_file_id, suggest_reason
FROM library_duplicate_unit u
WHERE u.media_item_id IN (`+strings.Join(placeholders, ",")+`)`+strings.ReplaceAll(where, " WHERE ", " AND "), args...)
	if err != nil {
		return 0, nil, err
	}
	var unitRows []duplicateUnitRow
	for rows.Next() {
		var row duplicateUnitRow
		var fileIDsRaw string
		var suggested sql.NullInt64
		var reason sql.NullString
		if err := rows.Scan(&row.ID, &row.LibraryID, &row.MediaItemID, &row.SeasonNumber,
			&row.EpisodeNumber, &row.Bucket, &fileIDsRaw, &suggested, &reason); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		_ = json.Unmarshal([]byte(fileIDsRaw), &row.FileIDs)
		row.SuggestedID = suggested.Int64
		row.SuggestReason = nullStrPtr(reason)
		unitRows = append(unitRows, row)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, nil, err
	}

	units, libraryOf, err := s.hydrateDuplicateUnits(ctx, unitRows)
	if err != nil {
		return 0, nil, err
	}
	itemRefs, err := s.duplicateItemRefsByUnits(ctx, units)
	if err != nil {
		return 0, nil, err
	}
	libIDs := make([]int64, 0, len(libraryOf))
	seenLib := map[int64]bool{}
	for _, id := range libraryOf {
		if !seenLib[id] {
			seenLib[id] = true
			libIDs = append(libIDs, id)
		}
	}
	libs, err := s.duplicateLibraryRefs(ctx, libIDs)
	if err != nil {
		return 0, nil, err
	}
	out := make([]DupItem, 0, len(itemIDs))
	for _, itemID := range itemIDs {
		item, ok := itemRefs[itemID]
		library, ok2 := libs[libraryOf[itemID]]
		unitList := units[itemID]
		if !ok || !ok2 || len(unitList) == 0 {
			continue
		}
		out = append(out, DupItem{Library: library, Item: item, Seasons: foldSeasons(unitList, item.Kind == "tv")})
	}
	return total, out, nil
}

// duplicateScope renders the shared WHERE clause for the conclusion table.
func duplicateScope(filter DuplicateListFilter) (string, []any) {
	var conds []string
	var args []any
	if filter.Tier != nil {
		conds = append(conds, "u.tier = ?")
		args = append(args, *filter.Tier)
	}
	if filter.ReviewKind != nil {
		conds = append(conds, "u.review_kind = ?")
		args = append(args, *filter.ReviewKind)
	}
	if filter.LibraryID != nil {
		conds = append(conds, "u.library_id = ?")
		args = append(args, *filter.LibraryID)
	}
	if filter.MediaItemID != nil {
		conds = append(conds, "u.media_item_id = ?")
		args = append(args, *filter.MediaItemID)
	}
	if len(conds) == 0 {
		return "", args
	}
	return " WHERE " + strings.Join(conds, " AND "), args
}

// hydrateDuplicateUnits rebuilds the displayable units and drops the stale
// ones. A conclusion is stale when the set of live file ids differs from the
// stored file_ids (files removed or added), or when a show unit has episode 0.
// Stale units are neither shown nor deleted; the next scan corrects them.
func (s *Service) hydrateDuplicateUnits(ctx context.Context, rows []duplicateUnitRow) (map[int64][]*DupUnit, map[int64]int64, error) {
	units := map[int64][]*DupUnit{}
	libraryOf := map[int64]int64{}
	if len(rows) == 0 {
		return units, libraryOf, nil
	}
	itemIDs := make([]int64, 0, len(rows))
	seenItem := map[int64]bool{}
	kinds := map[int64]string{}
	for _, row := range rows {
		if !seenItem[row.MediaItemID] {
			seenItem[row.MediaItemID] = true
			itemIDs = append(itemIDs, row.MediaItemID)
		}
		libraryOf[row.MediaItemID] = row.LibraryID
	}
	placeholders := make([]string, len(itemIDs))
	args := make([]any, 0, len(itemIDs))
	for i, id := range itemIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	kindRows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT id, kind FROM media_item WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, nil, err
	}
	for kindRows.Next() {
		var id int64
		var kind string
		if err := kindRows.Scan(&id, &kind); err != nil {
			_ = kindRows.Close()
			return nil, nil, err
		}
		kinds[id] = kind
	}
	_ = kindRows.Close()
	if err := kindRows.Err(); err != nil {
		return nil, nil, err
	}

	live, err := s.duplicateCandidateRows(ctx, DuplicateDetectOptions{}, itemIDs)
	if err != nil {
		return nil, nil, err
	}
	type liveKey struct {
		itemID  int64
		season  int
		episode int
	}
	byKey := map[liveKey][]DupFileRow{}
	wanted := map[liveKey]bool{}
	for _, row := range rows {
		wanted[liveKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}] = true
	}
	for _, row := range live {
		key := liveKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		if wanted[key] {
			byKey[key] = append(byKey[key], row)
		}
	}
	for _, files := range byKey {
		sort.SliceStable(files, func(i, j int) bool { return files[i].ID < files[j].ID })
	}

	for _, row := range rows {
		if unparsedTVEpisode(kinds[row.MediaItemID], row.EpisodeNumber) {
			continue
		}
		files := byKey[liveKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}]
		if !sameIDList(files, row.FileIDs) {
			continue
		}
		dupFiles := make([]*DupFile, 0, len(files))
		for _, f := range files {
			origin := originOf(f)
			label := qualityLabelOf(f)
			originLabel, _ := origin["label"].(string)
			dup := &DupFile{
				Row:          f,
				QualityLabel: label,
				Origin:       origin,
				VersionKey:   label + "|" + originLabel,
				Suggested:    f.ID == row.SuggestedID,
			}
			if dup.Suggested {
				dup.SuggestReason = row.SuggestReason
			}
			dupFiles = append(dupFiles, dup)
		}
		units[row.MediaItemID] = append(units[row.MediaItemID], &DupUnit{
			SeasonNumber:  row.SeasonNumber,
			EpisodeNumber: row.EpisodeNumber,
			Bucket:        Bucket(row.Bucket),
			Files:         dupFiles,
		})
	}
	return units, libraryOf, nil
}

// sameIDList compares the live rows' ids with the stored file_ids.
func sameIDList(files []DupFileRow, stored []int64) bool {
	if len(files) != len(stored) {
		return false
	}
	for i := range files {
		if files[i].ID != stored[i] {
			return false
		}
	}
	return true
}

// duplicateItemRefsByUnits loads the items referenced by hydrated units.
func (s *Service) duplicateItemRefsByUnits(ctx context.Context, units map[int64][]*DupUnit) (map[int64]DupItemRef, error) {
	return s.duplicateItemRefs(ctx, units)
}

// DuplicateScanState is the header line: never scanned, running, or last run.
type DuplicateScanState struct {
	Status         *string
	JobID          *string
	Message        *string
	Percent        *float64
	ScannedAt      *string
	UpgradingUnits int
	KeepOldItems   int
}

// ScanState reports the latest scan. The job table is the source of truth; the
// conclusion rows only fill in the timestamp when job history expired.
func (s *Service) ScanState(ctx context.Context, locale string) (*DuplicateScanState, error) {
	recent, err := s.Jobs.List(ctx, jobs.ListQuery{JobType: DuplicateJobType, Limit: 10})
	if err != nil {
		return nil, err
	}
	state := &DuplicateScanState{}
	failure := ""
	for _, job := range recent {
		status := string(job.Status)
		switch {
		case job.Status.Active() && state.JobID == nil:
			state.Status = strPtrOf(status)
			state.JobID = strPtrOf(job.ID)
			state.Message = LocalizeStoredField(locale, job.Progress, "message")
			state.Percent = numberField(job.Progress, "percent")
		case (status == "failed" || status == "cancelled") && failure == "" && state.JobID == nil:
			failure = status
			state.Message = LocalizeStoredField(locale, job.Error, "message")
		}
		if status == "succeeded" && state.ScannedAt == nil {
			if job.FinishedAt != nil {
				state.ScannedAt = strPtrOf(formatAPI(*job.FinishedAt))
			}
			state.UpgradingUnits = intField(job.Result, "upgrading_units")
			state.KeepOldItems = intField(job.Result, "keep_old_items")
		}
	}
	if state.ScannedAt == nil {
		var maxScanned sql.NullString
		if err := s.DB.SQL.QueryRowContext(ctx,
			`SELECT MAX(scanned_at) FROM library_duplicate_unit`).Scan(&maxScanned); err != nil {
			return nil, err
		}
		state.ScannedAt = nullTimePtr(maxScanned)
	}
	if state.Status == nil {
		switch {
		case failure != "":
			state.Status = strPtrOf(failure)
		case state.ScannedAt != nil:
			state.Status = strPtrOf("succeeded")
		}
	}
	return state, nil
}

func numberField(value map[string]any, field string) *float64 {
	if value == nil {
		return nil
	}
	switch v := value[field].(type) {
	case float64:
		return &v
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return &f
		}
	case int:
		f := float64(v)
		return &f
	}
	return nil
}

func intField(value map[string]any, field string) int {
	if value == nil {
		return 0
	}
	switch v := value[field].(type) {
	case float64:
		return int(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n)
		}
	case int:
		return v
	case int64:
		return int(v)
	}
	return 0
}

// EnqueueDuplicateScan creates (or reuses) the single duplicate scan job.
// It holds no library resource: it spans every library and only reads the
// ledger, so taking a lease would block that library's scan or organize.
func (s *Service) EnqueueDuplicateScan(ctx context.Context, actorKind, actorName, actorID, origin string) (*jobs.Job, bool, error) {
	dedupe := DuplicateScanDedupeKey
	progress := jobs.DefaultProgress("library.duplicateScan.queued", nil)
	raw, _ := json.Marshal(progress)
	var progressMap map[string]any
	_ = json.Unmarshal(raw, &progressMap)
	var kind, name, id *string
	if actorKind != "" {
		kind = &actorKind
	}
	if actorName != "" {
		name = &actorName
	}
	if actorID != "" {
		id = &actorID
	}
	return s.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         DuplicateJobType,
		InputData:       map[string]any{},
		SubjectRef:      map[string]any{"message_key": "library.duplicateScan.subject", "params": map[string]any{}},
		DedupeKey:       &dedupe,
		ConflictPolicy:  "return_existing",
		HandlerRevision: DuplicateJobType + ".v1",
		MaxAttempts:     2,
		Priority:        -10,
		ActorKind:       kind,
		ActorName:       name,
		ActorID:         id,
		Origin:          origin,
		Progress:        progressMap,
	})
}

// RunDuplicateScanJob is the job body: one pass, four progress phases, and a
// cancel check after every progress write.
func (s *Service) RunDuplicateScanJob(ctx context.Context, jctx *jobs.Context) (map[string]any, error) {
	phases := []string{"units", "fingerprint", "suggest", "persist"}
	report := func(phase, messageKey string, params map[string]any, current, total int) {
		if jctx == nil {
			return
		}
		determinate := total > 0
		update := jobs.ProgressUpdate{
			Mode:          "indeterminate",
			Phase:         phase,
			MessageKey:    messageKey,
			MessageParams: params,
			PhaseIndex:    intPtr(indexOf(phases, phase) + 1),
			PhaseCount:    intPtr(len(phases)),
		}
		if determinate {
			update.Mode = "determinate"
			update.Current = intPtr(current)
			update.Total = intPtr(total)
			percent := float64(current) * 100 / float64(total)
			update.Percent = &percent
		}
		_ = jctx.UpdateProgress(ctx, update)
		// After the progress write: it already noticed a lost lease, so the
		// check costs no extra query, and a cancelled scan never rebuilds the
		// table underneath the run that took over.
		if jctx.CancelRequested(ctx) {
			return
		}
	}
	result, err := s.ScanDuplicates(ctx, report)
	if err != nil {
		return nil, err
	}
	if jctx != nil {
		if err := jctx.RaiseIfCancelled(ctx); err != nil {
			return nil, err
		}
	}
	out := map[string]any{}
	key := "library.duplicateScan.empty"
	params := map[string]any{}
	if result.Units > 0 {
		key = "library.duplicateScan.completed"
		params = map[string]any{"units": result.Units, "files": result.Files}
	}
	for k, v := range storedFieldsFor(key, params) {
		out[k] = v
	}
	out["units"] = result.Units
	out["files"] = result.Files
	out["bytes"] = result.Bytes
	out["upgrading_units"] = result.UpgradingUnits
	out["keep_old_items"] = result.KeepOldItems
	return out, nil
}

func intPtr(v int) *int { return &v }

func indexOf(values []string, target string) int {
	for i, value := range values {
		if value == target {
			return i
		}
	}
	return 0
}

// storedFieldsFor keeps a Chinese rollback value beside the reference.
func storedFieldsFor(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{
		"message":        i18n.T("zh-Hans", key, params),
		"message_key":    key,
		"message_params": params,
	}
}
