package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/settings"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// ImportWatchRule mirrors the frozen import_watch row: one source directory and
// its target (a library, a custom directory, or automatic routing).
type ImportWatchRule struct {
	ID              int64
	SourcePath      string
	Strategy        string
	LibraryID       *int64
	Kind            *string
	TargetPath      *string
	ProcessExisting bool
	BaselineDone    bool
	CreatedAt       string
	UpdatedAt       string
}

// ImportWatchInput is the create/update payload after DTO parsing.
type ImportWatchInput struct {
	SourcePath      string
	Strategy        string
	LibraryID       *int64
	Kind            *string
	TargetPath      *string
	ProcessExisting bool
}

// LedgerStats mirrors ingest.LedgerStats.
type LedgerStats struct {
	Counts        map[string]int
	ImportedFiles int
	ImportedWorks int
}

// IngestEntry is one ingest_entry ledger row.
type IngestEntry struct {
	ID                int64
	EntryPath         string
	Fingerprint       string
	Status            string
	Message           *string
	MessageRef        *string
	ImportedCount     int
	AttemptedAt       string
	ClaimedTMDBID     *int64
	ClaimedKind       *string
	MediaItemID       *int64
	UnresolvedFiles   []string
	ClaimedFiles      map[string]int64
	CollectionItemIDs []int64
	UpdatedAt         string
	CreatedAt         string
}

var importWatchKinds = map[string]bool{"movie": true, "tv": true, "video": true}

// kindReferenceKey mirrors profile.kind_reference.
func kindReferenceKey(kind string) string {
	switch kind {
	case "movie":
		return "media.kind.movie"
	case "tv":
		return "media.kind.tv"
	case "video":
		return "library.kind.video"
	case "photo":
		return "library.kind.photo"
	}
	return ""
}

func kindLabel(locale, kind string) string {
	if key := kindReferenceKey(kind); key != "" {
		return i18n.T(locale, key, nil)
	}
	if kind == "" {
		return "?"
	}
	return kind
}

// ListRules returns every rule ordered by id (import_watch.list_all).
func (s *Service) ListRules(ctx context.Context) ([]*ImportWatchRule, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, source_path, strategy, library_id, kind, target_path, process_existing, baseline_done, created_at, updated_at
FROM import_watch ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*ImportWatchRule
	for rows.Next() {
		rule, err := scanRule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rule)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanRule(row rowScanner) (*ImportWatchRule, error) {
	var r ImportWatchRule
	var libraryID, processExisting, baselineDone sql.NullInt64
	var kind, targetPath sql.NullString
	if err := row.Scan(&r.ID, &r.SourcePath, &r.Strategy, &libraryID, &kind, &targetPath,
		&processExisting, &baselineDone, &r.CreatedAt, &r.UpdatedAt); err != nil {
		return nil, err
	}
	if libraryID.Valid {
		v := libraryID.Int64
		r.LibraryID = &v
	}
	if kind.Valid {
		v := kind.String
		r.Kind = &v
	}
	if targetPath.Valid {
		v := targetPath.String
		r.TargetPath = &v
	}
	r.ProcessExisting = processExisting.Int64 != 0
	r.BaselineDone = baselineDone.Int64 != 0
	return &r, nil
}

// GetRule loads one rule or returns errors.importWatch.missing.
func (s *Service) GetRule(ctx context.Context, id int64) (*ImportWatchRule, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, source_path, strategy, library_id, kind, target_path, process_existing, baseline_done, created_at, updated_at
FROM import_watch WHERE id = ?`, id)
	rule, err := scanRule(row)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.importWatch.missing", map[string]any{"id": id})
	}
	if err != nil {
		return nil, err
	}
	return rule, nil
}

// CreateRule validates and inserts a rule (import_watch_config.create).
func (s *Service) CreateRule(ctx context.Context, locale string, in ImportWatchInput) (*ImportWatchRule, error) {
	source, kind, target, err := s.validateRule(ctx, locale, in, 0)
	if err != nil {
		return nil, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	res, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO import_watch (created_at, updated_at, source_path, strategy, library_id, kind, target_path, process_existing, baseline_done)
VALUES (?,?,?,?,?,?,?,?,0)`,
		now, now, source, in.Strategy, in.LibraryID, kind, target, boolInt(in.ProcessExisting))
	if err != nil {
		return nil, err
	}
	id, _ := res.LastInsertId()
	return s.GetRule(ctx, id)
}

// UpdateRule validates and rewrites a rule; a new source directory or a changed
// process_existing flag resets the baseline (import_watch_config.update).
func (s *Service) UpdateRule(ctx context.Context, locale string, id int64, in ImportWatchInput) (*ImportWatchRule, error) {
	row, err := s.GetRule(ctx, id)
	if err != nil {
		return nil, err
	}
	source, kind, target, err := s.validateRule(ctx, locale, in, id)
	if err != nil {
		return nil, err
	}
	baseline := row.BaselineDone
	if source != row.SourcePath || in.ProcessExisting != row.ProcessExisting {
		baseline = false
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE import_watch SET source_path = ?, strategy = ?, library_id = ?, kind = ?, target_path = ?,
  process_existing = ?, baseline_done = ?, updated_at = ? WHERE id = ?`,
		source, in.Strategy, in.LibraryID, kind, target, boolInt(in.ProcessExisting), boolInt(baseline), now, id); err != nil {
		return nil, err
	}
	return s.GetRule(ctx, id)
}

// DeleteRule removes a rule; the disk is untouched (import_watch_config.delete).
func (s *Service) DeleteRule(ctx context.Context, id int64) error {
	if _, err := s.GetRule(ctx, id); err != nil {
		return err
	}
	_, err := s.DB.SQL.ExecContext(ctx, `DELETE FROM import_watch WHERE id = ?`, id)
	return err
}

func boolInt(v bool) int {
	if v {
		return 1
	}
	return 0
}

type libraryRow struct {
	ID         int64
	Name       string
	Kind       string
	RootPaths  []string
	IsDefault  bool
	MatchRules string
}

func (l libraryRow) primaryRoot() string {
	if len(l.RootPaths) == 0 {
		return ""
	}
	return l.RootPaths[0]
}

func (l libraryRow) routable() bool {
	rules := strings.TrimSpace(l.MatchRules)
	hasRules := rules != "" && rules != "[]" && rules != "null"
	return (hasRules || l.IsDefault) && l.primaryRoot() != ""
}

func (s *Service) loadLibraryRows(ctx context.Context) ([]libraryRow, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `SELECT id, name, kind, root_paths, is_default, match_rules FROM library ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []libraryRow
	for rows.Next() {
		var l libraryRow
		var rootsRaw, matchRules sql.NullString
		var isDefault int
		if err := rows.Scan(&l.ID, &l.Name, &l.Kind, &rootsRaw, &isDefault, &matchRules); err != nil {
			return nil, err
		}
		if rootsRaw.Valid && rootsRaw.String != "" {
			_ = json.Unmarshal([]byte(rootsRaw.String), &l.RootPaths)
		}
		l.IsDefault = isDefault != 0
		l.MatchRules = matchRules.String
		out = append(out, l)
	}
	return out, rows.Err()
}

func overlapsPath(a, b string) bool {
	return a == b || strings.HasPrefix(a, b+"/") || strings.HasPrefix(b, a+"/")
}

// validateRule mirrors import_watch_config._validate: same checks, same order,
// same i18n keys.
func (s *Service) validateRule(ctx context.Context, locale string, in ImportWatchInput, excludeID int64) (string, *string, *string, error) {
	source := strings.TrimRight(strings.TrimSpace(in.SourcePath), "/")
	if source == "" || !strings.HasPrefix(source, "/") {
		return "", nil, nil, apperr.BadRequest("errors.importWatch.sourceAbsolute", nil)
	}
	if in.Strategy != "hardlink" && in.Strategy != "copy" {
		return "", nil, nil, apperr.BadRequest("errors.importWatch.strategyInvalid", nil)
	}
	hasTarget := in.TargetPath != nil && *in.TargetPath != ""
	if in.LibraryID != nil && hasTarget {
		return "", nil, nil, apperr.BadRequest("errors.importWatch.targetConflict", nil)
	}
	libraries, err := s.loadLibraryRows(ctx)
	if err != nil {
		return "", nil, nil, err
	}
	rules, err := s.ListRules(ctx)
	if err != nil {
		return "", nil, nil, err
	}

	var target *string
	var hardlinkTargets []libraryRow
	kind := in.Kind
	switch {
	case hasTarget:
		trimmed := strings.TrimRight(strings.TrimSpace(*in.TargetPath), "/")
		if trimmed == "" || !strings.HasPrefix(trimmed, "/") {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.targetAbsolute", nil)
		}
		target = &trimmed
		if kind == nil || !importWatchKinds[*kind] {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.targetKindRequired", nil)
		}
		for _, r := range rules {
			if r.ID != excludeID && r.TargetPath != nil && r.Kind != nil && *r.Kind == *kind {
				return "", nil, nil, apperr.BadRequest("errors.importWatch.customRuleExists", map[string]any{
					"kind": kindLabel(locale, *kind), "source": r.SourcePath,
				})
			}
		}
	case in.LibraryID != nil:
		var found *libraryRow
		for i := range libraries {
			if libraries[i].ID == *in.LibraryID {
				found = &libraries[i]
				break
			}
		}
		if found == nil {
			return "", nil, nil, apperr.NotFound("errors.importWatch.libraryMissing", map[string]any{"id": *in.LibraryID})
		}
		if found.primaryRoot() == "" {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.libraryRootMissing", map[string]any{"name": found.Name})
		}
		kind = nil
		hardlinkTargets = []libraryRow{*found}
	default:
		if kind == nil || !importWatchKinds[*kind] {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.routeKindRequired", nil)
		}
		for _, r := range rules {
			if r.ID != excludeID && r.LibraryID == nil && r.TargetPath == nil && r.Kind != nil && *r.Kind == *kind {
				return "", nil, nil, apperr.BadRequest("errors.importWatch.autoRuleExists", map[string]any{
					"kind": kindLabel(locale, *kind), "source": r.SourcePath,
				})
			}
		}
		var routable []libraryRow
		for _, l := range libraries {
			if l.Kind == *kind && l.routable() {
				routable = append(routable, l)
			}
		}
		if len(routable) == 0 {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.noRoutableLibrary", map[string]any{
				"kind": kindLabel(locale, *kind),
			})
		}
		hardlinkTargets = routable
	}

	for _, lib := range libraries {
		for _, root := range lib.RootPaths {
			trimmedRoot := strings.TrimRight(root, "/")
			if overlapsPath(source, trimmedRoot) {
				return "", nil, nil, apperr.BadRequest("errors.importWatch.sourceOverlapsLibrary", map[string]any{
					"name": lib.Name, "source": source, "root": root,
				})
			}
			if target != nil && overlapsPath(*target, trimmedRoot) {
				return "", nil, nil, apperr.BadRequest("errors.importWatch.targetOverlapsLibrary", map[string]any{
					"name": lib.Name, "target": *target, "root": root,
				})
			}
		}
	}

	var others []*ImportWatchRule
	for _, r := range rules {
		if r.ID != excludeID {
			others = append(others, r)
		}
	}
	if target != nil {
		candidates := append([]string{source}, ruleSources(others)...)
		for _, candidate := range candidates {
			if overlapsPath(*target, candidate) {
				return "", nil, nil, apperr.BadRequest("errors.importWatch.targetOverlapsSource", map[string]any{
					"target": *target, "source": candidate,
				})
			}
		}
	}
	for _, r := range others {
		if r.TargetPath != nil && overlapsPath(source, *r.TargetPath) {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.sourceOverlapsTarget", map[string]any{
				"source": source, "target": *r.TargetPath,
			})
		}
	}
	for _, r := range others {
		if r.SourcePath == source {
			return "", nil, nil, apperr.BadRequest("errors.importWatch.sourceDuplicate", map[string]any{"path": source})
		}
	}

	if in.Strategy == "hardlink" {
		sourceDev, sourceOK := statDevice(source)
		if sourceOK {
			var offenders []libraryRow
			for _, lib := range hardlinkTargets {
				rootDev, rootOK := statDevice(lib.primaryRoot())
				if !rootOK {
					continue
				}
				if rootDev != sourceDev {
					offenders = append(offenders, lib)
				}
			}
			if target != nil {
				if targetDev, ok := statDevice(*target); ok && targetDev != sourceDev {
					return "", nil, nil, apperr.BadRequest("errors.importWatch.targetFilesystemMismatch", map[string]any{
						"source": source, "target": *target,
					})
				}
			}
			if len(offenders) > 0 && in.LibraryID != nil {
				names := make([]string, 0, len(offenders))
				for _, lib := range offenders {
					names = append(names, lib.Name)
				}
				return "", nil, nil, apperr.BadRequest("errors.importWatch.libraryFilesystemMismatch", map[string]any{
					"names": strings.Join(names, "」「"),
				})
			}
			if len(offenders) > 0 {
				labels := make([]string, 0, len(offenders))
				for _, lib := range offenders {
					labels = append(labels, i18n.T(locale, "library.routing.candidateLabel", map[string]any{
						"name": lib.Name, "cause": routableCause(locale, lib),
					}))
				}
				return "", nil, nil, apperr.BadRequest("errors.importWatch.routedFilesystemMismatch", map[string]any{
					"libraries": strings.Join(labels, i18n.T(locale, "common.list.emptySeparator", nil)),
				})
			}
		}
	}
	return source, kind, target, nil
}

func ruleSources(rules []*ImportWatchRule) []string {
	out := make([]string, 0, len(rules))
	for _, r := range rules {
		out = append(out, r.SourcePath)
	}
	return out
}

// routableCause renders why a library is an automatic-routing candidate.
func routableCause(locale string, lib libraryRow) string {
	var causes []string
	if lib.IsDefault {
		causes = append(causes, i18n.T(locale, "library.routing.defaultCause", map[string]any{
			"kind": kindLabel(locale, lib.Kind),
		}))
	}
	if rules := strings.TrimSpace(lib.MatchRules); rules != "" && rules != "[]" && rules != "null" {
		causes = append(causes, i18n.T(locale, "library.routing.scopeCause", nil))
	}
	return strings.Join(causes, i18n.T(locale, "common.list.separator", nil))
}

// EntryStats aggregates the ledger for each rule (ingest.entry_stats).
func (s *Service) EntryStats(ctx context.Context, rules []*ImportWatchRule) (map[int64]*LedgerStats, error) {
	type ledgerRow struct {
		entryPath         string
		status            string
		importedCount     int
		mediaItemID       sql.NullInt64
		collectionItemIDs []int64
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT entry_path, status, imported_count, media_item_id, collection_item_ids FROM ingest_entry`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var all []ledgerRow
	for rows.Next() {
		var r ledgerRow
		var collection sql.NullString
		if err := rows.Scan(&r.entryPath, &r.status, &r.importedCount, &r.mediaItemID, &collection); err != nil {
			return nil, err
		}
		if collection.Valid && collection.String != "" {
			_ = json.Unmarshal([]byte(collection.String), &r.collectionItemIDs)
		}
		all = append(all, r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	stats := map[int64]*LedgerStats{}
	for _, rule := range rules {
		counts := map[string]int{"imported": 0, "pending": 0, "failed": 0, "skipped": 0, "ignored": 0}
		importedFiles := 0
		works := map[int64]bool{}
		legacy := 0
		for _, row := range all {
			if !isEntryOf(row.entryPath, rule.SourcePath) {
				continue
			}
			if _, known := counts[row.status]; !known {
				continue
			}
			counts[row.status]++
			if row.status != "imported" {
				continue
			}
			importedFiles += row.importedCount
			switch {
			case len(row.collectionItemIDs) > 0:
				for _, id := range row.collectionItemIDs {
					works[id] = true
				}
			case !row.mediaItemID.Valid:
				legacy++
			default:
				works[row.mediaItemID.Int64] = true
			}
		}
		stats[rule.ID] = &LedgerStats{Counts: counts, ImportedFiles: importedFiles, ImportedWorks: len(works) + legacy}
	}
	return stats, nil
}

// isEntryOf reports whether entryPath is a direct child of sourcePath, so a
// nested source directory cannot leak its entries into another rule's ledger.
func isEntryOf(entryPath, sourcePath string) bool {
	return path.Dir(entryPath) == strings.TrimRight(sourcePath, "/")
}

// ListEntries returns one rule's ledger rows, newest first, optionally filtered.
func (s *Service) ListEntries(ctx context.Context, rule *ImportWatchRule, status string) ([]*IngestEntry, error) {
	prefix := strings.TrimRight(rule.SourcePath, "/") + "/"
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, entry_path, fingerprint, status, message, message_ref, imported_count, attempted_at,
  claimed_tmdb_id, claimed_kind, media_item_id, unresolved_files, claimed_files, collection_item_ids,
  created_at, updated_at
FROM ingest_entry ORDER BY updated_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*IngestEntry
	for rows.Next() {
		entry, err := scanEntry(rows)
		if err != nil {
			return nil, err
		}
		if !strings.HasPrefix(entry.EntryPath, prefix) || !isEntryOf(entry.EntryPath, rule.SourcePath) {
			continue
		}
		if status != "" && entry.Status != status {
			continue
		}
		out = append(out, entry)
	}
	return out, rows.Err()
}

func scanEntry(row rowScanner) (*IngestEntry, error) {
	var e IngestEntry
	var message, messageRef, claimedKind sql.NullString
	var claimedTMDB, mediaItem sql.NullInt64
	var unresolved, claimedFiles, collection sql.NullString
	if err := row.Scan(&e.ID, &e.EntryPath, &e.Fingerprint, &e.Status, &message, &messageRef,
		&e.ImportedCount, &e.AttemptedAt, &claimedTMDB, &claimedKind, &mediaItem,
		&unresolved, &claimedFiles, &collection, &e.CreatedAt, &e.UpdatedAt); err != nil {
		return nil, err
	}
	if message.Valid {
		v := message.String
		e.Message = &v
	}
	if messageRef.Valid {
		v := messageRef.String
		e.MessageRef = &v
	}
	if claimedTMDB.Valid {
		v := claimedTMDB.Int64
		e.ClaimedTMDBID = &v
	}
	if claimedKind.Valid {
		v := claimedKind.String
		e.ClaimedKind = &v
	}
	if mediaItem.Valid {
		v := mediaItem.Int64
		e.MediaItemID = &v
	}
	e.UnresolvedFiles = []string{}
	if unresolved.Valid && unresolved.String != "" {
		_ = json.Unmarshal([]byte(unresolved.String), &e.UnresolvedFiles)
	}
	if e.UnresolvedFiles == nil {
		e.UnresolvedFiles = []string{}
	}
	if claimedFiles.Valid && claimedFiles.String != "" {
		_ = json.Unmarshal([]byte(claimedFiles.String), &e.ClaimedFiles)
	}
	if collection.Valid && collection.String != "" {
		_ = json.Unmarshal([]byte(collection.String), &e.CollectionItemIDs)
	}
	return &e, nil
}

func (s *Service) getEntry(ctx context.Context, id int64) (*IngestEntry, error) {
	row := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, entry_path, fingerprint, status, message, message_ref, imported_count, attempted_at,
  claimed_tmdb_id, claimed_kind, media_item_id, unresolved_files, claimed_files, collection_item_ids,
  created_at, updated_at
FROM ingest_entry WHERE id = ?`, id)
	entry, err := scanEntry(row)
	if err == sql.ErrNoRows {
		return nil, apperr.NotFound("errors.ingest.entryMissing", map[string]any{"id": id})
	}
	if err != nil {
		return nil, err
	}
	return entry, nil
}

// IgnoreEntry permanently skips an entry (ingest.ignore_entry) and cancels its
// active jobs; the ledger row stays restorable.
func (s *Service) IgnoreEntry(ctx context.Context, id int64) (*IngestEntry, error) {
	entry, err := s.getEntry(ctx, id)
	if err != nil {
		return nil, err
	}
	if entry.Status == "imported" {
		return nil, apperr.BadRequest("errors.ingest.importedIgnore", nil)
	}
	now := settings.FormatDBTime(time.Now().UTC())
	conclusion := storedFields("library.ingest.ignoredManually", nil)
	ref, _ := json.Marshal(conclusion)
	if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE ingest_entry SET status = 'ignored', message = ?, message_ref = ?, updated_at = ? WHERE id = ?`,
		conclusion["message"], string(ref), now, id); err != nil {
		return nil, err
	}
	if err := s.cancelActiveEntryJobs(ctx, id, "library.ingest.cancelIgnored"); err != nil {
		return nil, err
	}
	return s.getEntry(ctx, id)
}

// cancelActiveEntryJobs cancels every non-terminal job bound to one ledger
// entry (ingest._cancel_active_entry_jobs).
func (s *Service) cancelActiveEntryJobs(ctx context.Context, entryID int64, reasonKey string) error {
	if s.Jobs == nil {
		return nil
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT j.id FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type = 'ingest_entry' AND r.resource_id = ?
  AND j.status IN ('queued','running','retry_wait','waiting','blocked')`,
		strconv.FormatInt(entryID, 10))
	if err != nil {
		return err
	}
	var ids []string
	for rows.Next() {
		var jobID string
		if err := rows.Scan(&jobID); err == nil {
			ids = append(ids, jobID)
		}
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	requestedBy := i18n.T("zh-Hans", "library.ingest.listActor", nil)
	reason := i18n.T("zh-Hans", reasonKey, nil)
	for _, jobID := range ids {
		if _, _, err := s.Jobs.RequestCancel(ctx, jobID, requestedBy, reason); err != nil {
			return err
		}
	}
	return nil
}

// RestoreEntry puts an entry back in the queue with an empty fingerprint, so
// the next sweep must reprocess it (ingest.restore_entry).
func (s *Service) RestoreEntry(ctx context.Context, id int64) (*IngestEntry, error) {
	entry, err := s.getEntry(ctx, id)
	if err != nil {
		return nil, err
	}
	if entry.Status == "imported" {
		return nil, apperr.BadRequest("errors.ingest.importedRestore", nil)
	}
	now := settings.FormatDBTime(time.Now().UTC())
	conclusion := storedFields("library.ingest.restored", nil)
	ref, _ := json.Marshal(conclusion)
	if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE ingest_entry SET status = 'pending', fingerprint = '', message = ?, message_ref = ?, updated_at = ?
WHERE id = ?`, conclusion["message"], string(ref), now, id); err != nil {
		return nil, err
	}
	// A blocked ingest job resumes in place; otherwise the next sweep picks the
	// row up (Go has no watcher yet, so the periodic sweep is the trigger).
	job, err := s.latestEntryJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job != nil && job.Status == jobs.Blocked {
		if _, _, err := s.Jobs.Retry(ctx, job, "user", i18n.T("zh-Hans", "library.ingest.listActor", nil), "web"); err != nil {
			return nil, err
		}
	}
	return s.getEntry(ctx, id)
}

// latestEntryJob returns the newest job bound to an ingest entry, if any.
func (s *Service) latestEntryJob(ctx context.Context, entryID int64) (*jobs.Job, error) {
	if s.Jobs == nil {
		return nil, nil
	}
	rows, err := s.Jobs.List(ctx, jobs.ListQuery{
		ResourceType: "ingest_entry",
		ResourceID:   strconv.FormatInt(entryID, 10),
		Limit:        1,
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

// ClaimEntry pins an entry to a TMDB identity and resumes its blocked job
// (ingest.claim_entry). A collection entry claims one file at a time.
func (s *Service) ClaimEntry(ctx context.Context, id, tmdbID int64, file *string) (*IngestEntry, error) {
	entry, err := s.getEntry(ctx, id)
	if err != nil {
		return nil, err
	}
	if entry.Status == "imported" {
		return nil, apperr.BadRequest("errors.ingest.importedClaim", nil)
	}
	source := path.Dir(entry.EntryPath)
	var ruleID, libraryID sql.NullInt64
	var ruleKind sql.NullString
	err = s.DB.SQL.QueryRowContext(ctx, `
SELECT w.id, w.library_id, w.kind FROM import_watch w WHERE w.source_path = ? LIMIT 1`, source).
		Scan(&ruleID, &libraryID, &ruleKind)
	if err == sql.ErrNoRows {
		return nil, apperr.BadRequest("errors.ingest.ruleRemoved", map[string]any{"source": source})
	}
	if err != nil {
		return nil, err
	}
	if _, statErr := os.Lstat(entry.EntryPath); statErr != nil {
		return nil, apperr.BadRequest("errors.ingest.sourceMissing", nil)
	}
	if hasInProgressMarker(entry.EntryPath) {
		return nil, apperr.BadRequest("errors.ingest.stillDownloading", nil)
	}
	kind := ""
	if libraryID.Valid {
		var libKind string
		if err := s.DB.SQL.QueryRowContext(ctx, `SELECT kind FROM library WHERE id = ?`, libraryID.Int64).Scan(&libKind); err == nil {
			kind = libKind
		}
	}
	if kind == "" && ruleKind.Valid {
		kind = ruleKind.String
	}
	if kind == "" {
		kind = "movie"
	}
	unresolved := entry.UnresolvedFiles
	if file == nil && len(unresolved) > 1 {
		return nil, apperr.BadRequest("errors.ingest.collectionFileRequired", map[string]any{"count": len(unresolved)})
	}
	if file != nil && !containsString(unresolved, *file) {
		return nil, apperr.BadRequest("errors.ingest.fileNotUnclaimed", map[string]any{"file": *file})
	}
	title, err := s.ensureClaimItem(ctx, kind, tmdbID)
	if err != nil {
		return nil, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if len(unresolved) > 0 {
		claimed := ""
		if file != nil {
			claimed = *file
		}
		if claimed == "" {
			claimed = unresolved[0]
		}
		files := map[string]int64{}
		for k, v := range entry.ClaimedFiles {
			files[k] = v
		}
		files[claimed] = tmdbID
		raw, _ := json.Marshal(files)
		conclusion := storedFields("library.ingest.claimedFile", map[string]any{"file": claimed, "title": title})
		ref, _ := json.Marshal(conclusion)
		if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE ingest_entry SET status = 'pending', claimed_files = ?, message = ?, message_ref = ?, updated_at = ?
WHERE id = ?`, string(raw), conclusion["message"], string(ref), now, id); err != nil {
			return nil, err
		}
	} else {
		conclusion := storedFields("library.ingest.claimed", map[string]any{"title": title})
		ref, _ := json.Marshal(conclusion)
		if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE ingest_entry SET status = 'pending', claimed_tmdb_id = ?, claimed_kind = ?, message = ?,
  message_ref = ?, updated_at = ? WHERE id = ?`,
			tmdbID, kind, conclusion["message"], string(ref), now, id); err != nil {
			return nil, err
		}
	}
	// The identity is persisted before anything else: a blocked ingest job
	// resumes in place, keeping its id, timeline and copy checkpoint.
	job, err := s.latestEntryJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job != nil && job.Status == jobs.Blocked {
		if _, _, err := s.Jobs.Retry(ctx, job, "user", i18n.T("zh-Hans", "library.ingest.listActor", nil), "web"); err != nil {
			return nil, err
		}
	}
	return s.getEntry(ctx, id)
}

// ensureClaimItem creates or reuses the media_item anchor for a claimed TMDB id.
func (s *Service) ensureClaimItem(ctx context.Context, kind string, tmdbID int64) (string, error) {
	var title string
	var existingID int64
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, title FROM media_item WHERE source = 'tmdb' AND kind = ? AND external_id = ?`,
		kind, strconv.FormatInt(tmdbID, 10)).Scan(&existingID, &title)
	if err == nil {
		return title, nil
	}
	if err != sql.ErrNoRows {
		return "", err
	}
	if !tmdb.Configured() {
		return "", &apperr.Error{Status: 502, Code: "UPSTREAM_ERROR", Message: "尚未配置 TMDB API Key", MessageKey: "errors.tmdb.notConfiguredDiscover"}
	}
	setting, err := s.libraryScrapeSetting(ctx, nil)
	if err != nil {
		return "", err
	}
	profile, err := FetchProfile(ctx, s.tmdbClient(ctx), kind, tmdbID, profileFetchOptions(setting))
	if err != nil {
		return "", err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()
	itemID, _, err := ensureTMDBItem(ctx, tx, profile, 0, now)
	if err != nil {
		return "", err
	}
	if err := applyDisplayProfile(ctx, tx, itemID, profile, "", now); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return profile.Title, nil
}

func containsString(list []string, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}

// inProgressMarkers mirrors layout.IN_PROGRESS_MARKERS.
var inProgressMarkers = []string{
	".!qb", ".part", ".aria2", ".crdownload", ".download", ".downloading",
	".td", ".bc!", ".tmp", ".temp", ".unfinished",
}

// hasInProgressMarker reports whether the entry still holds a downloader
// marker file (the part of ingest._snapshot that gates claiming).
func hasInProgressMarker(entryPath string) bool {
	found := false
	visit := func(name string) bool {
		lower := strings.ToLower(name)
		for _, marker := range inProgressMarkers {
			if strings.HasSuffix(lower, marker) {
				found = true
				return false
			}
		}
		return true
	}
	info, err := os.Lstat(entryPath)
	if err != nil {
		return false
	}
	if !info.IsDir() {
		visit(filepath.Base(entryPath))
		return found
	}
	_ = filepath.Walk(entryPath, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		if p == entryPath {
			return nil
		}
		if info.IsDir() {
			// ingest._snapshot skips hidden directories but still walks hidden files.
			if strings.HasPrefix(info.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !visit(filepath.Base(p)) {
			return filepath.SkipAll
		}
		return nil
	})
	return found
}

// TargetLabel is the reader-locale display name of a rule's destination,
// mirroring ImportWatchView.from_model: the library name verbatim, or the
// localized automatic/custom target sentence.
func TargetLabel(locale string, rule *ImportWatchRule, libraryName string) string {
	if rule.LibraryID != nil {
		if libraryName == "" {
			return "?"
		}
		return libraryName
	}
	kind := ""
	if rule.Kind != nil {
		kind = *rule.Kind
	}
	label := kindLabel(locale, kind)
	if rule.TargetPath != nil && *rule.TargetPath != "" {
		return i18n.T(locale, "settings.importWatch.customTarget", map[string]any{"kind": label, "path": *rule.TargetPath})
	}
	return i18n.T(locale, "settings.importWatch.autoTarget", map[string]any{"kind": label})
}

// RenderEntryMessage mirrors IngestEntryView.from_model's message selection: a
// stored reference is rendered in the reader's locale, a legacy plain message
// is reverse-looked-up in the catalogs, and no message stays null.
func RenderEntryMessage(locale string, message, ref *string) *string {
	if ref != nil && strings.TrimSpace(*ref) != "" {
		var value any
		if err := json.Unmarshal([]byte(*ref), &value); err == nil {
			if rendered, ok := renderStoredValue(locale, value); ok {
				return &rendered
			}
		}
	}
	if message == nil || *message == "" {
		return nil
	}
	// Legacy rows only hold the Chinese source text: render it through the
	// catalog when a key matches exactly, otherwise keep the stored text.
	if key, ok := legacyMessageKey(*message); ok {
		rendered := i18n.T(locale, key, nil)
		return &rendered
	}
	return message
}

// renderStoredValue mirrors i18n.stored.render_value for a decoded reference.
func renderStoredValue(locale string, value any) (string, bool) {
	switch v := value.(type) {
	case string:
		return v, true
	case map[string]any:
		if list, ok := v["message_list"]; ok {
			items, ok := list.([]any)
			if !ok {
				return "", false
			}
			sep := ""
			if key, ok := v["separator_key"].(string); ok && key != "" {
				sep = i18n.T(locale, key, nil)
			}
			parts := make([]string, 0, len(items))
			for _, item := range items {
				rendered, ok := renderStoredValue(locale, item)
				if !ok {
					return "", false
				}
				parts = append(parts, rendered)
			}
			return strings.Join(parts, sep), true
		}
		key, _ := v["message_key"].(string)
		if key == "" {
			return "", false
		}
		params := map[string]any{}
		if raw, ok := v["params"].(map[string]any); ok {
			for name, param := range raw {
				if rendered, ok := renderStoredValue(locale, param); ok {
					params[name] = rendered
				} else {
					params[name] = param
				}
			}
		} else if raw, ok := v["message_params"].(map[string]any); ok {
			for name, param := range raw {
				if rendered, ok := renderStoredValue(locale, param); ok {
					params[name] = rendered
				} else {
					params[name] = param
				}
			}
		}
		return i18n.T(locale, key, params), true
	}
	return "", false
}

var legacyMessageKeysOnce sync.Once
var legacyMessageKeys map[string]string

// legacyMessageKey reverse-looks-up the Chinese source text of a catalog key,
// the Go port of i18n.stored.legacy_keys. A source text is only mapped back to
// a key when every candidate key sharing it renders identically in each other
// catalog, so the guess can never pick the wrong translation.
func legacyMessageKey(text string) (string, bool) {
	legacyMessageKeysOnce.Do(func() {
		legacyMessageKeys = map[string]string{}
		candidates := map[string][]string{}
		for key, source := range i18n.Messages("zh-Hans") {
			if strings.Contains(source, "{") {
				continue
			}
			candidates[source] = append(candidates[source], key)
		}
		for source, keys := range candidates {
			stable := true
			for _, locale := range []string{"en", "de", "es"} {
				catalog := i18n.Messages(locale)
				rendered := map[string]struct{}{}
				for _, key := range keys {
					value, ok := catalog[key]
					if !ok {
						value = source
					}
					rendered[value] = struct{}{}
				}
				if len(rendered) != 1 {
					stable = false
					break
				}
			}
			if stable {
				legacyMessageKeys[source] = keys[0]
			}
		}
	})
	key, ok := legacyMessageKeys[text]
	return key, ok
}
