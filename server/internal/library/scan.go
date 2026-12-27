package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/events"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// ScanSummary mirrors the Python scan summary payload persisted on the job.
type ScanSummary struct {
	LibraryID             int64    `json:"library_id"`
	Scanned               int      `json:"scanned"`
	Identified            int      `json:"identified"`
	Unidentified          int      `json:"unidentified"`
	KindMismatched        int      `json:"kind_mismatched"`
	Relinked              int      `json:"relinked"`
	RootRelinked          int      `json:"root_relinked"`
	RemovedRootMarkedMiss int      `json:"removed_root_marked_missing"`
	RemovedRootCleared    int      `json:"removed_root_cleared"`
	RemovedRootConflicts  int      `json:"removed_root_conflicts"`
	SkippedKnown          int      `json:"skipped_known"`
	SkippedIgnored        int      `json:"skipped_ignored"`
	MarkedMissing         int      `json:"marked_missing"`
	ClearedMissing        int      `json:"cleared_missing"`
	Deferred              int      `json:"deferred"`
	Retried               int      `json:"retried"`
	Reviewed              int      `json:"reviewed"`
	ReviewFlagged         int      `json:"review_flagged"`
	Probed                int      `json:"probed"`
	DirsListed            int      `json:"dirs_listed"`
	DirsSkipped           int      `json:"dirs_skipped"`
	YieldSeconds          float64  `json:"yield_seconds"`
	Cancelled             bool     `json:"cancelled"`
	Errors                []string `json:"errors"`
	ErrorMessageList      []any    `json:"error_messages"`

	addedFiles []scanAddedFile
}

type scanAddedFile struct {
	ID          int64
	MediaItemID int64
	Season      int
	Episode     int
	Strm        bool
}

var (
	scanVideoExts = map[string]bool{
		".mkv": true, ".mp4": true, ".avi": true, ".ts": true, ".m2ts": true, ".wmv": true,
		".mov": true, ".flv": true, ".rmvb": true, ".mpg": true, ".mpeg": true, ".m4v": true,
		".webm": true, ".strm": true,
	}
	scanImageExts = map[string]bool{
		".jpg": true, ".jpeg": true, ".png": true, ".webp": true, ".gif": true, ".bmp": true, ".avif": true,
	}
	scanSystemDirs = map[string]bool{
		"@eadir": true, ".deletedbytmm": true, ".movieclaw-trash": true, ".thumbnails": true,
		".picasaoriginals": true, "metadata": true, ".actors": true, "lost+found": true,
		"#recycle": true, "$recycle.bin": true, "system volume information": true,
	}
	scanExtraDirs = map[string]bool{
		"sample": true, "samples": true, "behind the scenes": true, "bonus": true,
		"bonus disc": true, "clips": true, "deleted scenes": true, "extra": true, "extras": true,
		"featurettes": true, "interviews": true, "scenes": true, "trailers": true,
		"花絮": true, "幕后花絮": true, "预告片": true, "制作特辑": true, "删减片段": true, "特典": true,
	}
	scanEpisodeSE = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])s(\d{1,2})[\s._-]*e(\d{1,3})(?:[^a-z0-9]|$)`)
	scanEpisodeX  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9])(\d{1,2})x(\d{2,3})(?:[^a-z0-9]|$)`)
	scanEpisodeCN = regexp.MustCompile(`第\s*(\d{1,2})\s*[季集合]`)
	scanYearRe    = regexp.MustCompile(`(?:^|[^\d])((?:19|20)\d{2})(?:[^\d]|$)`)
	scanQualityRe = regexp.MustCompile(`(?i)(?:^|[.\s_\-\[\(])(2160p|1080p|720p|480p|4k|uhd|web[-. ]?dl|webrip|web|bluray|blu-ray|brrip|bdrip|dvdrip|hdtv|remux|h\.?264|x264|h\.?265|x265|hevc|avc|aac|ac3|eac3|dts(?:-hd)?|truehd|atmos|10bit|8bit|hdr10\+?|hdr|dovi|proper|repack|extended|unrated|internal|limited|multi|dual|chs|cht)`)
	scanSeasonDir = regexp.MustCompile(`(?i)^(?:season[\s._-]*(\d+)|s(\d{1,2})|第\s*(\d{1,2})\s*季)$`)
)

func (sum *ScanSummary) addError(key string, params map[string]any) {
	msg := storedFields(key, params)
	sum.Errors = append(sum.Errors, fmt.Sprint(msg["message"]))
	sum.ErrorMessageList = append(sum.ErrorMessageList, msg)
}

func anyStringSlice(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
			out = append(out, str)
		}
	}
	return out
}

func (sum *ScanSummary) payload() map[string]any {
	if sum.Errors == nil {
		sum.Errors = []string{}
	}
	if sum.ErrorMessageList == nil {
		sum.ErrorMessageList = []any{}
	}
	raw, _ := json.Marshal(sum)
	var out map[string]any
	_ = json.Unmarshal(raw, &out)
	return out
}

func scanExtAllowed(kind, ext string) bool {
	if kind == "photo" {
		return scanImageExts[ext]
	}
	return scanVideoExts[ext]
}

func scanSkipDir(name, kind string) bool {
	lower := strings.ToLower(name)
	if scanSystemDirs[lower] {
		return true
	}
	if strings.HasPrefix(name, ".") {
		return true
	}
	if kind == "movie" || kind == "tv" {
		if scanExtraDirs[lower] {
			return true
		}
	}
	return false
}

type scanFile struct {
	path string
	root string
	rel  string
	info fs.FileInfo
}

type parsedName struct {
	Title   string
	Year    *int
	Season  int
	Episode int
	HasUnit bool
	NormKey string
}

func parseMediaFilename(name string, nowYear int) parsedName {
	ext := filepath.Ext(name)
	stem := strings.TrimSuffix(name, ext)
	return parseMediaText(stem, nowYear)
}

func parseMediaText(text string, nowYear int) parsedName {
	out := parsedName{Title: strings.TrimSpace(text)}
	// Season / episode markers.
	if m := scanEpisodeSE.FindStringSubmatchIndex(text); m != nil {
		s, _ := strconv.Atoi(text[m[2]:m[3]])
		e, _ := strconv.Atoi(text[m[4]:m[5]])
		out.Season, out.Episode, out.HasUnit = s, e, true
	} else if m := scanEpisodeX.FindStringSubmatchIndex(text); m != nil {
		s, _ := strconv.Atoi(text[m[2]:m[3]])
		e, _ := strconv.Atoi(text[m[4]:m[5]])
		out.Season, out.Episode, out.HasUnit = s, e, true
	} else if m := scanEpisodeCN.FindStringSubmatchIndex(text); m != nil {
		n, _ := strconv.Atoi(text[m[2]:m[3]])
		// 第N集 is handled below by scanEpisodeCN when followed by 集; here it's
		// a season marker, so fall through.
		_ = n
	}
	if ep := regexp.MustCompile(`第\s*(\d{1,3})\s*集`).FindStringSubmatch(text); ep != nil {
		if e, err := strconv.Atoi(ep[1]); err == nil {
			out.Episode, out.HasUnit = e, true
		}
	}
	// Year: prefer the last plausible year token.
	cutIdx := -1
	for _, m := range scanYearRe.FindAllStringSubmatchIndex(text, -1) {
		y, _ := strconv.Atoi(text[m[2]:m[3]])
		if y >= 1900 && y <= nowYear+1 {
			yy := y
			out.Year = &yy
			cutIdx = m[2]
		}
	}
	if m := scanEpisodeSE.FindStringIndex(text); m != nil && (cutIdx < 0 || m[0] < cutIdx) {
		cutIdx = m[0]
	}
	if m := scanEpisodeX.FindStringIndex(text); m != nil && (cutIdx < 0 || m[0] < cutIdx) {
		cutIdx = m[0]
	}
	if ep := regexp.MustCompile(`第\s*(\d{1,3})\s*集`).FindStringIndex(text); ep != nil && (cutIdx < 0 || ep[0] < cutIdx) {
		cutIdx = ep[0]
	}
	if m := scanQualityRe.FindStringIndex(text); m != nil && (cutIdx < 0 || m[0] < cutIdx) {
		cutIdx = m[0]
	}
	titlePart := text
	if cutIdx > 0 {
		titlePart = text[:cutIdx]
	}
	// Strip bracket groups (tags), but keep their content out of the title.
	bracketRe := regexp.MustCompile(`[\[【\(（][^\]】\)）]*[\]】\)）]`)
	titlePart = bracketRe.ReplaceAllString(titlePart, " ")
	titlePart = strings.NewReplacer(".", " ", "_", " ", "-", " ").Replace(titlePart)
	titlePart = strings.Join(strings.Fields(titlePart), " ")
	titlePart = strings.Trim(titlePart, " -–—_.:：")
	if titlePart != "" {
		out.Title = titlePart
	} else {
		out.Title = strings.TrimSpace(strings.NewReplacer(".", " ", "_", " ").Replace(text))
	}
	if out.Title == "" {
		out.Title = text
	}
	out.NormKey = strings.ToLower(out.Title) + "|" + func() string {
		if out.Year == nil {
			return ""
		}
		return strconv.Itoa(*out.Year)
	}()
	return out
}

func seasonFromPath(relDir string) int {
	parts := strings.Split(filepath.ToSlash(relDir), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if seg == "" || seg == "." {
			continue
		}
		if m := scanSeasonDir.FindStringSubmatch(seg); m != nil {
			for _, g := range m[1:] {
				if g != "" {
					if n, err := strconv.Atoi(g); err == nil {
						return n
					}
				}
			}
		}
	}
	return -1
}

func inScope(path string, scopes []string) bool {
	for _, root := range scopes {
		root = filepath.Clean(root)
		if path == root || strings.HasPrefix(path, root+string(os.PathSeparator)) {
			return true
		}
	}
	return false
}

func pathUnderRoot(path, root string) bool {
	root = filepath.Clean(root)
	path = filepath.Clean(path)
	return path == root || strings.HasPrefix(path, root+string(os.PathSeparator))
}

func sha1Short(s string) string {
	return shortDigest(s)
}

// RunScan executes a library scan job: walks configured roots, ingests new
// files into the ledger with local identities, marks missing rows and refreshes
// statistics. It never moves, renames or deletes user files.
func (s *Service) RunScan(ctx context.Context, jctx *jobs.Context, libID int64) (map[string]any, error) {
	meta, err := s.Meta(ctx, libID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.scan.libraryMissingJob"}
	}
	ctx, _ = withImportCache(ctx)
	summary := &ScanSummary{LibraryID: libID, Errors: []string{}, ErrorMessageList: []any{}}
	var scopePaths []string
	var reconcileRootChange bool
	var previousRootPaths, reconcileNewRootPaths []string
	if jctx != nil {
		if job, err := s.jobInput(ctx, jctx.JobID); err == nil && job != nil {
			if raw, ok := job["scope_paths"].([]any); ok {
				for _, item := range raw {
					if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
						scopePaths = append(scopePaths, filepath.Clean(str))
					}
				}
			}
			if v, ok := job["reconcile_root_change"].(bool); ok {
				reconcileRootChange = v
			}
			previousRootPaths = anyStringSlice(job["previous_root_paths"])
			reconcileNewRootPaths = anyStringSlice(job["reconcile_new_root_paths"])
		}
	}
	progress := func(phase string, current, total int, key string, params map[string]any) {
		if jctx == nil {
			return
		}
		c, t := current, total
		_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
			Mode:          "indeterminate",
			Phase:         phase,
			MessageKey:    key,
			MessageParams: params,
			Current:       &c,
			Total:         &t,
			Details:       summary.payload(),
		})
	}
	checkCancel := func() error {
		if ctx.Err() != nil {
			summary.Cancelled = true
			return jobs.ErrCancelled
		}
		if jctx != nil {
			if jctx.CancelRequested(ctx) {
				summary.Cancelled = true
				return jobs.ErrCancelled
			}
		}
		return nil
	}
	progress("walking", 0, 0, "library.scan.progressFound", map[string]any{"phase": "walking", "count": 0})

	if meta.IsVirtual {
		// Virtual libraries hold only share links; there is nothing on disk to
		// walk. Re-importing shares is driven by the share import job.
		if err := s.RefreshStats(ctx, libID); err != nil {
			return nil, err
		}
		return summary.payload(), nil
	}

	nowYear := time.Now().UTC().Year()
	var files []scanFile
	var existingRoots []string
	var unreadableDirs []string
	for _, root := range meta.RootPaths {
		if err := checkCancel(); err != nil {
			return s.finishScan(ctx, libID, summary, progress)
		}
		rootClean := filepath.Clean(root)
		fi, err := os.Stat(rootClean)
		if err != nil || !fi.IsDir() {
			summary.addError("library.scan.rootMissing", map[string]any{"path": root})
			continue
		}
		existingRoots = append(existingRoots, rootClean)
		var walkDir func(dir string)
		walkDir = func(dir string) {
			if ctx.Err() != nil || (jctx != nil && jctx.CancelRequested(ctx)) {
				return
			}
			entries, err := os.ReadDir(dir)
			if err != nil {
				unreadableDirs = append(unreadableDirs, dir)
				return
			}
			for _, d := range entries {
				if ctx.Err() != nil || (jctx != nil && jctx.CancelRequested(ctx)) {
					return
				}
				path := filepath.Join(dir, d.Name())
				if d.IsDir() {
					if path != rootClean && scanSkipDir(d.Name(), meta.Kind) {
						continue
					}
					summary.DirsListed++
					walkDir(path)
					continue
				}
				if d.Type()&os.ModeSymlink != 0 {
					continue
				}
				name := d.Name()
				if strings.HasPrefix(name, ".") {
					continue
				}
				lower := strings.ToLower(name)
				if meta.Kind == "movie" || meta.Kind == "tv" {
					if strings.Contains(lower, "sample") {
						continue
					}
				}
				ext := strings.ToLower(filepath.Ext(name))
				if !scanExtAllowed(meta.Kind, ext) {
					continue
				}
				cleanPath := filepath.Clean(path)
				if len(scopePaths) > 0 && !inScope(cleanPath, scopePaths) {
					continue
				}
				info, err := d.Info()
				if err != nil || info.IsDir() {
					continue
				}
				rel, _ := filepath.Rel(rootClean, cleanPath)
				files = append(files, scanFile{path: cleanPath, root: rootClean, rel: filepath.ToSlash(rel), info: info})
			}
		}
		walkDir(rootClean)
	}
	if err := checkCancel(); err != nil {
		return s.finishScan(ctx, libID, summary, progress)
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })

	ledgerRows, err := loadLedgerRows(ctx, s.DB.SQL, libID)
	if err != nil {
		return nil, err
	}
	existing := map[string]*ledgerRow{}
	for _, r := range ledgerRows {
		existing[filepath.Clean(r.FilePath)] = r
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if reconcileRootChange {
		if err := s.relinkLegacyRootPaths(ctx, meta, existing, files, summary, previousRootPaths, reconcileNewRootPaths, now); err != nil {
			return nil, err
		}
	}

	seen := map[string]bool{}
	progress("ingesting", 0, len(files), "library.scan.progress", map[string]any{"phase": "ingesting", "processed": 0, "total": len(files)})
	for idx, f := range files {
		if err := checkCancel(); err != nil {
			return s.finishScan(ctx, libID, summary, progress)
		}
		seen[f.path] = true
		if row, ok := existing[f.path]; ok {
			if row.IgnoredAt.Valid {
				summary.SkippedIgnored++
				continue
			}
			if row.State == "missing" {
				if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET state = 'in_place', missing_since = NULL, size_bytes = ?, file_mtime_ns = ?, updated_at = ?
WHERE id = ?`, f.info.Size(), f.info.ModTime().UnixNano(), now, row.ID); err != nil {
					summary.addError("library.scan.fileFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
				} else {
					row.State = "in_place"
					row.MissingSince = sql.NullString{}
				}
				summary.SkippedKnown++
				continue
			}
			// Already identified and in place: skip the chain. Rows carrying a
			// provisional local identity are retried instead — "scan again" is
			// the natural retry entry point after a TMDB outage.
			if !row.UnidentifiedCode.Valid {
				if meta.Kind == "video" && (!row.IdentitySource.Valid || row.IdentitySource.String == identityLocal) {
					if err := s.refreshLocalNFOOnScan(ctx, meta, f, row, now); err != nil {
						summary.addError("library.scan.fileFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
					}
				}
				if reviewDue(row.IdentitySource, row.ResolvedVersion) {
					if err := s.reviewIdentity(ctx, meta, f, row.ID, row.MediaItemID, now, nowYear, summary); err != nil {
						summary.addError("library.scan.verifyFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
					}
				} else {
					summary.SkippedKnown++
				}
				_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET size_bytes = ?, file_mtime_ns = ?, updated_at = ? WHERE id = ?`,
					f.info.Size(), f.info.ModTime().UnixNano(), now, row.ID)
				continue
			}
			if err := s.retryIdentified(ctx, meta, f, row.ID, now, nowYear, summary); err != nil {
				summary.addError("library.scan.fileFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
			}
			summary.Retried++
			if jctx == nil || jctx.ProgressDue(150*time.Millisecond) || idx == len(files)-1 {
				progress("ingesting", idx+1, len(files), "library.scan.progress", map[string]any{"phase": "ingesting", "processed": idx + 1, "total": len(files)})
			}
			continue
		}
		if err := s.ingestScannedFile(ctx, meta, f, now, nowYear, summary); err != nil {
			summary.addError("library.scan.fileFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
		}
		if jctx == nil || jctx.ProgressDue(150*time.Millisecond) || idx == len(files)-1 {
			progress("ingesting", idx+1, len(files), "library.scan.progress", map[string]any{"phase": "ingesting", "processed": idx + 1, "total": len(files)})
		}
	}

	// Reload the live ledger after ingestion so root reconciliation and missing
	// detection see newly inserted rows and merged paths.
	liveRows, err := loadLedgerRows(ctx, s.DB.SQL, libID)
	if err != nil {
		return nil, err
	}
	live := map[string]*ledgerRow{}
	for _, r := range liveRows {
		live[filepath.Clean(r.FilePath)] = r
	}
	rootsWithFiles := map[string]bool{}
	for _, f := range files {
		rootsWithFiles[f.root] = true
	}
	var removedRootClearable []int64
	if reconcileRootChange && !summary.Cancelled {
		effectiveNewRoots := reconcileNewRootPaths
		if len(effectiveNewRoots) == 0 {
			effectiveNewRoots = meta.RootPaths
		}
		clearable, err := s.reconcileRemovedRootLedgerRows(ctx, meta, live, summary, previousRootPaths, effectiveNewRoots, seen, rootsWithFiles, now)
		if err != nil {
			return nil, err
		}
		removedRootClearable = clearable
	}

	// Reconcile missing rows: ledger paths under an accessible configured root
	// that were not seen this run. Rows outside current roots are handled only
	// by the explicit root-change reconciliation above.
	existingRootSet := map[string]bool{}
	for _, r := range existingRoots {
		existingRootSet[r] = true
	}
	for path, row := range live {
		if seen[filepath.Clean(path)] || row.State != "in_place" || row.IgnoredAt.Valid || !row.LocalBytes {
			continue
		}
		ownerRoot := ""
		for _, r := range meta.RootPaths {
			rc := filepath.Clean(r)
			if pathUnderRoot(path, rc) {
				if existingRootSet[rc] {
					ownerRoot = rc
				}
				break
			}
		}
		if ownerRoot == "" {
			continue
		}
		if len(scopePaths) > 0 && !inScope(path, scopePaths) {
			continue
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET state='missing', missing_since=COALESCE(missing_since, ?), updated_at=? WHERE id=? AND state='in_place'`, now, now, row.ID); err == nil {
			row.State = "missing"
			row.MissingSince = sql.NullString{String: now, Valid: true}
			summary.MarkedMissing++
		}
	}
	if meta.AutoClear && len(scopePaths) == 0 && !summary.Cancelled && len(unreadableDirs) == 0 {
		var paths []string
		q, err := s.DB.SQL.QueryContext(ctx, `SELECT id, file_path FROM library_file WHERE library_id=? AND state='missing'`, libID)
		if err == nil {
			type idPath struct {
				id   int64
				path string
			}
			var candidates []idPath
			for q.Next() {
				var ip idPath
				if q.Scan(&ip.id, &ip.path) == nil {
					candidates = append(candidates, ip)
				}
			}
			_ = q.Close()
			for _, c := range candidates {
				trusted := false
				for _, r := range existingRoots {
					if pathUnderRoot(c.path, r) {
						trusted = true
						break
					}
				}
				if !trusted {
					continue
				}
				if res, err := s.DB.SQL.ExecContext(ctx, `DELETE FROM library_file WHERE id=? AND state='missing'`, c.id); err == nil {
					if n, _ := res.RowsAffected(); n > 0 {
						summary.ClearedMissing++
						paths = append(paths, c.path)
					}
				}
			}
		}
		if len(paths) > 0 {
			_, _ = s.DB.SQL.ExecContext(ctx, `
DELETE FROM media_item WHERE source='local' AND scrape_library_id=?
  AND NOT EXISTS (SELECT 1 FROM library_file lf WHERE lf.media_item_id = media_item.id)`, libID)
		}
	}
	if len(removedRootClearable) > 0 {
		if _, err := autoClearRemovedRootLedger(ctx, s.DB.SQL, meta, summary, removedRootClearable, unreadableDirs); err != nil {
			return nil, err
		}
	}
	progress("assets", 0, 0, "library.scan.progress", map[string]any{"phase": "assets"})
	if meta.Source == "local" {
		s.ensureLocalAssetsForLibrary(ctx, libID)
	}
	progress("assets", len(files), len(files), "library.scan.progress", map[string]any{"phase": "assets", "processed": len(files), "total": len(files)})
	return s.finishScan(ctx, libID, summary, progress)
}

func (s *Service) finishScan(ctx context.Context, libID int64, summary *ScanSummary, progress func(string, int, int, string, map[string]any)) (map[string]any, error) {
	_ = s.RefreshStats(ctx, libID)
	progress("assets", len(summary.Errors)+summary.Scanned, summary.Scanned+summary.SkippedKnown, "library.scan.progress", map[string]any{"phase": "assets"})
	if summary.Cancelled {
		return summary.payload(), jobs.ErrCancelled
	}
	s.emitFilesAdded(ctx, libID, summary.addedFiles)
	return summary.payload(), nil
}

func (s *Service) emitFilesAdded(ctx context.Context, libID int64, added []scanAddedFile) {
	if s.Events == nil || len(added) == 0 {
		return
	}
	files := make([]map[string]any, 0, len(added))
	for _, af := range added {
		var mediaItemID, season, episode any
		if af.MediaItemID > 0 {
			mediaItemID = af.MediaItemID
		}
		if af.Season > 0 || af.Episode > 0 {
			season, episode = af.Season, af.Episode
		}
		files = append(files, map[string]any{
			"id": af.ID, "media_item_id": mediaItemID,
			"season": season, "episode": episode, "strm": af.Strm,
		})
	}
	_, _ = s.Events.Emit(ctx, events.EmitArg{
		Name: "library.files.added", Version: "2.0",
		Payload:    map[string]any{"library_id": libID, "files": files},
		OriginKind: "library",
	})
}

func (s *Service) jobInput(ctx context.Context, jobID string) (map[string]any, error) {
	var raw string
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT input_data FROM job WHERE id = ?`, jobID).Scan(&raw); err != nil {
		return nil, err
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return nil, err
	}
	return out, nil
}

// scanIdentified is the identity verdict a scan writes for one file.
type scanIdentified struct {
	ItemID        int64
	Provisional   bool
	Code          string
	Reason        string
	ReasonMessage map[string]any
	Candidates    []ResolveCandidate
	IdentitySrc   string
	Season        int
	Episode       int
}

// ingestScannedFile identifies one new file and writes its ledger row. A
// scraped library runs the full TMDB chain; when that cannot settle an
// identity the file still becomes visible through a provisional local item,
// with the failure code/reason/candidates kept for the unidentified list and
// retried on every scan.
func (s *Service) ingestScannedFile(ctx context.Context, meta *LibraryRoots, f scanFile, now string, nowYear int, sum *ScanSummary) error {
	ext := strings.ToLower(filepath.Ext(f.path))
	container := strings.TrimPrefix(ext, ".")
	if meta.Kind == "movie" || meta.Kind == "tv" {
		return s.ingestScrapedFile(ctx, meta, f, container, now, nowYear, sum)
	}
	// Local content libraries: one item per file. Emby-compatible sidecar NFO
	// metadata is read when present; otherwise the title falls back to the file
	// stem and the date to container tags / file mtime.
	title := strings.TrimSpace(strings.TrimSuffix(filepath.Base(f.path), ext))
	if title == "" {
		title = filepath.Base(f.path)
	}
	var nfoPath string
	var nfo *LocalNFO
	if meta.Kind == "video" {
		nfoPath = LocalNFOPath(f.path, meta.RootPaths, container)
		if nfoPath != "" {
			nfo = ReadLocalNFO(nfoPath)
		}
	}
	spec, probed := localProbeSpec(ctx, f.path)
	lm := buildLocalScanMetadata(nfo, title, spec, f.info.ModTime())
	externalID := fmt.Sprintf("%d:path:%s", meta.ID, sha1Short(f.rel))
	fileID, itemID, err := s.writeLocalFile(ctx, meta, f, container, lm.Title, lm.Year, lm.ReleaseDate, externalID, scanIdentified{IdentitySrc: lm.IdentitySource}, now)
	if err != nil {
		return err
	}
	sum.addedFiles = append(sum.addedFiles, scanAddedFile{ID: fileID, MediaItemID: itemID, Strm: container == "strm"})
	if probed && s.storeProbedSpec(ctx, fileID, spec, now) {
		sum.Probed++
	}
	if err := s.applyLocalScanMetadata(ctx, itemID, lm, nfoPath, now); err != nil {
		return err
	}
	if lm.SeriesName != nil && strings.TrimSpace(*lm.SeriesName) != "" {
		s.ensureLocalSeriesCollection(ctx, itemID, *lm.SeriesName, now)
	}
	sum.Scanned++
	sum.Identified++
	return nil
}

// ingestScrapedFile runs the identification chain for a movie/tv library file.
func (s *Service) ingestScrapedFile(ctx context.Context, meta *LibraryRoots, f scanFile, container, now string, nowYear int, sum *ScanSummary) error {
	identified, result, err := s.identifyScanned(ctx, meta, f, container, nowYear)
	if err != nil {
		return err
	}
	if result != nil && result.TMDBID > 0 && !identified.Provisional {
		itemID, err := s.storeIdentifiedItem(ctx, meta, *result)
		if err != nil {
			return err
		}
		identified.ItemID = itemID
		fileID, err := s.writeScannedFile(ctx, meta, f, container, identified, now)
		if err != nil {
			return err
		}
		sum.addedFiles = append(sum.addedFiles, scanAddedFile{ID: fileID, MediaItemID: itemID, Season: identified.Season, Episode: identified.Episode, Strm: container == "strm"})
		if !meta.IsVirtual && s.probeScannedFile(ctx, fileID, f.path, now) {
			sum.Probed++
		}
		sum.Scanned++
		sum.Identified++
		return nil
	}

	// Provisional local identity: the file is visible and playable, but stays
	// in the unidentified queue until TMDB recognises it.
	evidence := (*LocalEvidence)(nil)
	if result != nil {
		evidence = result.Evidence
	}
	identity := localIdentityFor(meta, f, evidence)
	identified.Provisional = true
	identified.IdentitySrc = identity.IdentitySource
	fileID, itemID, err := s.writeLocalFile(ctx, meta, f, container, identity.Title, identity.Year, identity.ReleaseDate, identity.ExternalID, identified, now)
	if err != nil {
		return err
	}
	sum.addedFiles = append(sum.addedFiles, scanAddedFile{ID: fileID, MediaItemID: itemID, Season: identified.Season, Episode: identified.Episode, Strm: container == "strm"})
	if !meta.IsVirtual && s.probeScannedFile(ctx, fileID, f.path, now) {
		sum.Probed++
	}
	sum.Scanned++
	sum.Unidentified++
	if identified.Code == codeKindMismatch {
		sum.KindMismatched++
	}
	return nil
}

// ingestPinnedScrapedFile ingests a file under an explicitly chosen TMDB id
// (the user added it from that TMDB detail page), skipping name resolution.
// Season/episode still come from the path; if a show's season cannot be
// resolved the regular chain gets a chance to place the file.
func (s *Service) ingestPinnedScrapedFile(ctx context.Context, meta *LibraryRoots, f scanFile, container, now string, nowYear int, tmdbID int64, sum *ScanSummary) error {
	isDisc := container == "bluray" || container == "dvd"
	evidence := guessEvidence(meta.Kind, f.root, f.path, isDisc, nowYear)
	knownSeasons, _ := s.knownSeasons(ctx, meta.Kind, tmdbID)
	season, episode, ok := resolveUnit(meta.Kind, f.path, isDisc, evidence, knownSeasons)
	if !ok {
		return s.ingestScrapedFile(ctx, meta, f, container, now, nowYear, sum)
	}
	itemID, err := s.storeIdentifiedItem(ctx, meta, chainResult{TMDBID: tmdbID, Source: identityResolved, Evidence: evidence})
	if err != nil {
		return err
	}
	identified := scanIdentified{ItemID: itemID, IdentitySrc: identityResolved, Season: season, Episode: episode}
	fileID, err := s.writeScannedFile(ctx, meta, f, container, identified, now)
	if err != nil {
		return err
	}
	sum.addedFiles = append(sum.addedFiles, scanAddedFile{ID: fileID, MediaItemID: itemID, Season: season, Episode: episode, Strm: container == "strm"})
	sum.Scanned++
	sum.Identified++
	return nil
}

// identifyScanned runs the identification chain and decides the ledger unit.
func (s *Service) identifyScanned(ctx context.Context, meta *LibraryRoots, f scanFile, container string, nowYear int) (scanIdentified, *chainResult, error) {
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return scanIdentified{}, nil, err
	}
	isDisc := container == "bluray" || container == "dvd"
	result := identifyFile(ctx, s.tmdbClient(ctx), meta.Kind, f.root, f.path, isDisc, setting, nowYear, nil)
	identified := scanIdentified{
		Code: result.Code, Reason: result.Reason, ReasonMessage: result.ReasonMessage,
		Candidates: result.Candidates, IdentitySrc: result.Source,
	}
	evidence := result.Evidence
	if evidence == nil {
		evidence = guessEvidence(meta.Kind, f.root, f.path, isDisc, nowYear)
	}
	if result.TMDBID == 0 {
		return identified, &result, nil
	}
	knownSeasons, _ := s.knownSeasons(ctx, meta.Kind, result.TMDBID)
	season, episode, ok := resolveUnit(meta.Kind, f.path, isDisc, evidence, knownSeasons)
	if ok {
		identified.Season, identified.Episode = season, episode
		return identified, &result, nil
	}
	// Recognized the show but the season is undecidable: filing it under season
	// 0 would silently turn regular episodes into specials.
	recognized := storedFields("library.identification.recognized", nil)
	regular := 0
	for _, number := range knownSeasons {
		if number > 0 {
			regular++
		}
	}
	title := ""
	var year *int
	if result.Profile != nil {
		title, year = result.Profile.Title, result.Profile.Year
	}
	message := storedFields("library.identification.unknownSeason", map[string]any{
		"title": title, "known": yesNo(regular > 0), "count": regular,
	})
	identified.Code = codeUnitUnresolved
	identified.Reason = textOf(message)
	identified.ReasonMessage = message
	identified.Candidates = []ResolveCandidate{{
		TMDBID: result.TMDBID, Title: title, Year: year, Reasons: []string{textOf(recognized)},
	}}
	identified.Provisional = true
	identified.IdentitySrc = identityLocal
	identified.Season, identified.Episode = 0, episode
	return identified, &result, nil
}

// localIdentity is the provisional identity of a file TMDB could not place.
type localIdentity struct {
	ExternalID     string
	Title          string
	Year           *int
	ReleaseDate    *string
	IdentitySource string
}

// localIdentityFor mirrors library/local_identity.build_local_identity for the
// scraped case: group by entry directory, else by parsed (title, year), and use
// the entry directory name as the display title.
func localIdentityFor(meta *LibraryRoots, f scanFile, evidence *LocalEvidence) localIdentity {
	out := localIdentity{IdentitySource: identityLocal}
	if entry := entryDir(f.root, f.path); entry != "" {
		rel, err := filepath.Rel(f.root, entry)
		if err != nil {
			rel = entry
		}
		out.ExternalID = fmt.Sprintf("%d:dir:%s", meta.ID, sha1Short(filepath.ToSlash(rel)))
		out.Title = filepath.Base(entry)
	}
	if out.ExternalID == "" && evidence != nil && strings.TrimSpace(evidence.Title) != "" {
		group := normalizeTitle(evidence.Title) + "|" + strconv.Itoa(intOrZero(evidence.Year))
		out.ExternalID = fmt.Sprintf("%d:title:%s", meta.ID, sha1Short(group))
		out.Title = evidence.Title
	}
	if out.ExternalID == "" {
		out.ExternalID = fmt.Sprintf("%d:path:%s", meta.ID, sha1Short(f.rel))
		out.Title = strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path))
	}
	if evidence != nil && evidence.Year != nil {
		year := *evidence.Year
		out.Year = &year
	}
	return out
}

// knownSeasons lists the season numbers TMDB holds for a show.
func (s *Service) knownSeasons(ctx context.Context, kind string, tmdbID int64) ([]int, error) {
	if kind != "tv" {
		return nil, nil
	}
	cache := importCacheFrom(ctx)
	cacheKey := importProfileKey{kind: kind, tmdbID: tmdbID}
	if cache != nil {
		if seasons, ok := cache.seasons[cacheKey]; ok {
			return seasons, nil
		}
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT season_number FROM media_season WHERE media_item_id IN
  (SELECT id FROM media_item WHERE source='tmdb' AND kind='tv' AND external_id = ?)
ORDER BY season_number`, strconv.FormatInt(tmdbID, 10))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []int
	for rows.Next() {
		var number int
		if err := rows.Scan(&number); err == nil {
			out = append(out, number)
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}
	if cache != nil && len(out) > 0 {
		cache.seasons[cacheKey] = out
	}
	return out, nil
}

// storeIdentifiedItem persists a TMDB identity and its display tables.
func (s *Service) storeIdentifiedItem(ctx context.Context, meta *LibraryRoots, result chainResult) (int64, error) {
	cache := importCacheFrom(ctx)
	cacheKey := importProfileKey{kind: meta.Kind, tmdbID: result.TMDBID}
	if cache != nil {
		if itemID, ok := cache.stored[cacheKey]; ok {
			return itemID, nil
		}
	}
	profile := result.Profile
	if profile == nil {
		setting, err := s.libraryScrapeSetting(ctx, meta)
		if err != nil {
			return 0, err
		}
		profile, err = fetchProfileCached(ctx, s.tmdbClient(ctx), meta.Kind, result.TMDBID, profileFetchOptions(setting))
		if err != nil {
			return 0, err
		}
	}
	setting, err := s.libraryScrapeSetting(ctx, meta)
	if err != nil {
		return 0, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	itemID, _, err := ensureTMDBItem(ctx, tx, profile, meta.ID, now)
	if err != nil {
		return 0, err
	}
	if err := applyDisplayProfile(ctx, tx, itemID, profile, scrapeconf.EffectiveLanguage(setting), now); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	if cache != nil {
		cache.stored[cacheKey] = itemID
	}
	importCacheSetSeasons(ctx, meta.Kind, result.TMDBID, profile)
	return itemID, nil
}

// writeScannedFile writes one ledger row for an already identified file.
func (s *Service) writeScannedFile(ctx context.Context, meta *LibraryRoots, f scanFile, container string, in scanIdentified, now string) (int64, error) {
	localBytes := 1
	if meta.IsVirtual {
		localBytes = 0
	}
	res, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number,
  file_path, size_bytes, container, source, state, release_name, identity_source, local_bytes,
  file_mtime_ns, external_subtitles, resolved_version)
VALUES (?,?,?,?,?,?,?,?,?,'scanned','in_place',?,?,?,?,'[]',?)`,
		now, now, meta.ID, in.ItemID, in.Season, in.Episode, f.path, f.info.Size(), container,
		strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path)), in.IdentitySrc, localBytes,
		f.info.ModTime().UnixNano(), resolverVersion)
	if err != nil {
		return 0, err
	}
	id, _ := res.LastInsertId()
	return id, nil
}

// writeLocalFile writes a provisional (or local-library) ledger row together
// with its local media_item anchor.
func (s *Service) writeLocalFile(ctx context.Context, meta *LibraryRoots, f scanFile, container, title string, year *int, releaseDate *string, externalID string, in scanIdentified, now string) (int64, int64, error) {
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, err
	}
	defer func() { _ = tx.Rollback() }()
	itemID, _, err := ensureLocalItemTx(ctx, tx, meta, title, year, releaseDate, externalID, now)
	if err != nil {
		return 0, 0, err
	}
	if meta.Kind == "tv" && in.Episode > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_season (created_at, updated_at, media_item_id, season_number, name) VALUES (?,?,?,?,?)`,
			now, now, itemID, in.Season, fmt.Sprintf("Season %d", in.Season)); err != nil {
			return 0, 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_episode (created_at, updated_at, media_item_id, season_number, episode_number, name) VALUES (?,?,?,?,?,?)`,
			now, now, itemID, in.Season, in.Episode, fmt.Sprintf("Episode %d", in.Episode)); err != nil {
			return 0, 0, err
		}
	}
	var code, reason, message, candidates any
	if in.Provisional {
		if in.Code != "" {
			code = in.Code
		}
		if in.Reason != "" {
			reason = in.Reason
		}
		if in.ReasonMessage != nil {
			message = jsonText(in.ReasonMessage)
		}
		if len(in.Candidates) > 0 {
			candidates = jsonText(in.Candidates)
		}
	}
	var identitySource any
	if in.IdentitySrc != "" {
		identitySource = in.IdentitySrc
	}
	var resolved any
	if in.Provisional {
		resolved = nil
	} else if in.ItemID > 0 || in.IdentitySrc != "" {
		resolved = resolverVersion
	}
	localBytes := 1
	if meta.IsVirtual {
		localBytes = 0
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number,
  file_path, size_bytes, container, source, state, release_name, identity_source, local_bytes,
  file_mtime_ns, unidentified_code, unidentified_reason, unidentified_message,
  unidentified_candidates, resolved_version, external_subtitles)
VALUES (?,?,?,?,?,?,?,?,?,'scanned','in_place',?,?,?,?,?,?,?,?,?,'[]')`,
		now, now, meta.ID, itemID, in.Season, in.Episode, f.path, f.info.Size(), container,
		strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path)), identitySource,
		localBytes, f.info.ModTime().UnixNano(), code, reason, message, candidates, resolved)
	if err != nil {
		return 0, 0, err
	}
	id, _ := res.LastInsertId()
	if err := tx.Commit(); err != nil {
		return 0, 0, err
	}
	return id, itemID, nil
}

func localProbeSpec(ctx context.Context, path string) (*strmMediaSpec, bool) {
	ext := strings.ToLower(filepath.Ext(path))
	if ext == ".strm" || !scanVideoExts[ext] {
		return nil, false
	}
	spec, ok := runFFProbe(ctx, path, nil)
	if !ok || spec == nil || spec.VideoCodec == "" {
		return nil, false
	}
	return spec, true
}

func (s *Service) storeProbedSpec(ctx context.Context, fileID int64, spec *strmMediaSpec, now string) bool {
	if spec == nil {
		return false
	}
	audioRaw, _ := json.Marshal(spec.AudioStreams)
	subRaw, _ := json.Marshal(spec.SubtitleStreams)
	chapterRaw, _ := json.Marshal(spec.Chapters)
	_, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET resolution = ?, video_codec = ?, hdr = ?, dv_profile = ?, dv_bl_compatible = ?,
  bit_depth = ?, duration_seconds = ?, bit_rate = ?, frame_rate = ?, color_space = ?,
  audio_streams = ?, subtitle_streams = ?, chapters = ?, probe_version = 2, updated_at = ?
WHERE id = ?`,
		nullableStr(spec.Resolution), nullableStr(spec.VideoCodec), nullableStr(spec.HDR),
		nullableIntPtr(spec.DVProfile), nullableBoolPtr(spec.DVBLCompatible), nullableIntPtr(spec.BitDepth),
		nullableIntPtr(spec.DurationSeconds), nullableIntPtr(spec.BitRate), nullableFloatPtr(spec.FrameRate),
		nullableStr(spec.ColorSpace), string(audioRaw), string(subRaw), string(chapterRaw), now, fileID)
	return err == nil
}

// probeScannedFile runs ffprobe on a freshly ingested local video and stores
// the media specs on its ledger row. .strm placeholders are probed through the
// dedicated STRM probe path instead; failures leave the spec columns NULL.
func (s *Service) probeScannedFile(ctx context.Context, fileID int64, path, now string) bool {
	spec, ok := localProbeSpec(ctx, path)
	if !ok {
		return false
	}
	return s.storeProbedSpec(ctx, fileID, spec, now)
}

// refreshLocalNFOOnScan absorbs a sidecar NFO that appeared after the file was
// first scanned. Only local-identity rows are revisited; TMDB rows keep their
// own absorb path.
func (s *Service) refreshLocalNFOOnScan(ctx context.Context, meta *LibraryRoots, f scanFile, row *ledgerRow, now string) error {
	if !row.MediaItemID.Valid {
		return nil
	}
	itemID := row.MediaItemID.Int64
	container := strings.TrimPrefix(strings.ToLower(filepath.Ext(f.path)), ".")
	if container == "bluray" || container == "dvd" || container == "iso" {
		return nil
	}
	nfoPath := LocalNFOPath(f.path, meta.RootPaths, container)
	if nfoPath == "" {
		return nil
	}
	fp := NFOFingerprint(nfoPath)
	if fp == nil {
		return nil
	}
	var existingFP sql.NullString
	if err := s.DB.SQL.QueryRowContext(ctx, `SELECT nfo_fingerprint FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&existingFP); err == nil {
		if existingFP.Valid && existingFP.String == *fp {
			return nil
		}
	}
	nfo := ReadLocalNFO(nfoPath)
	if nfo == nil {
		return nil
	}
	return s.applyLocalNFOUpdate(ctx, itemID, nfo, nfoPath, now)
}

func ensureLocalItemTx(ctx context.Context, tx *sql.Tx, meta *LibraryRoots, title string, year *int, releaseDate *string, externalID, now string) (int64, bool, error) {
	var id int64
	err := tx.QueryRowContext(ctx, `SELECT id FROM media_item WHERE source='local' AND kind=? AND external_id=?`, meta.Kind, externalID).Scan(&id)
	if err == nil {
		return id, false, nil
	}
	if err != sql.ErrNoRows {
		return 0, false, err
	}
	var yearVal any
	if year != nil {
		yearVal = *year
	}
	var relVal any
	if releaseDate != nil && *releaseDate != "" {
		relVal = *releaseDate
	}
	res, err := tx.ExecContext(ctx, `
INSERT INTO media_item (created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status,
  metadata_refreshed_at, scrape_library_id, source, external_id)
VALUES (?,?,?,NULL,?,?,?,'[]',NULL,?,?,'local',?)`,
		now, now, meta.Kind, title, title, yearVal, now, meta.ID, externalID)
	if err != nil {
		return 0, false, err
	}
	id, _ = res.LastInsertId()
	if _, err := tx.ExecContext(ctx, `
INSERT INTO media_metadata (created_at, updated_at, media_item_id, overview, tagline, genres, runtime_minutes,
  release_date, content_rating, original_language, origin_countries, studios, vote_average, vote_count,
  directors, "cast", poster_file, backdrop_file, scraped_at, scrape_language, poster_locked,
  backdrop_locked, genre_ids, logo_locked)
VALUES (?,?,?,NULL,NULL,'[]',NULL,?,NULL,NULL,'[]','[]',NULL,NULL,'[]','[]',NULL,NULL,?,'',0,0,'[]',0)`,
		now, now, id, relVal, now); err != nil {
		return 0, false, err
	}
	return id, true, nil
}
