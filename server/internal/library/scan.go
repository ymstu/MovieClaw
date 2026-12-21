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

	"github.com/movieclaw/movieclaw/server/internal/jobs"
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
	if params == nil {
		params = map[string]any{}
	}
	msg := map[string]any{"message": keyText(key, params), "message_key": key, "message_params": params}
	sum.Errors = append(sum.Errors, fmt.Sprint(msg["message"]))
	sum.ErrorMessageList = append(sum.ErrorMessageList, msg)
}

// keyText is a tiny indirection kept local so scan.go doesn't need to import
// i18n for error rendering in tests; job handler/local strings are rendered by
// the stored message fields.
func keyText(key string, _ map[string]any) string { return key }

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

// entryDirRel returns the library-relative entry directory for a file, or ""
// if the file is directly under the root (or only under a Season dir).
func entryDirRel(root, path, kind string) string {
	dir := filepath.Dir(path)
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == "." || rel == "" {
		return ""
	}
	rel = filepath.ToSlash(rel)
	if kind == "tv" {
		parts := strings.Split(rel, "/")
		if len(parts) > 0 {
			if m := scanSeasonDir.FindStringSubmatch(parts[len(parts)-1]); m != nil {
				parts = parts[:len(parts)-1]
			}
		}
		if len(parts) == 0 {
			return ""
		}
		rel = strings.Join(parts, "/")
	}
	return rel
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
	summary := &ScanSummary{LibraryID: libID, Errors: []string{}, ErrorMessageList: []any{}}
	var scopePaths []string
	if jctx != nil {
		if job, err := s.jobInput(ctx, jctx.JobID); err == nil && job != nil {
			if raw, ok := job["scope_paths"].([]any); ok {
				for _, item := range raw {
					if str, ok := item.(string); ok && strings.TrimSpace(str) != "" {
						scopePaths = append(scopePaths, filepath.Clean(str))
					}
				}
			}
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

	nowYear := time.Now().UTC().Year()
	var files []scanFile
	var existingRoots []string
	rootMissing := map[string]bool{}
	for _, root := range meta.RootPaths {
		if err := checkCancel(); err != nil {
			return s.finishScan(ctx, libID, summary, progress)
		}
		rootClean := filepath.Clean(root)
		fi, err := os.Stat(rootClean)
		if err != nil || !fi.IsDir() {
			rootMissing[rootClean] = true
			summary.addError("library.scan.rootMissing", map[string]any{"path": root})
			continue
		}
		existingRoots = append(existingRoots, rootClean)
		_ = filepath.WalkDir(rootClean, func(path string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return nil
			}
			if ctx.Err() != nil || (jctx != nil && jctx.CancelRequested(ctx)) {
				return filepath.SkipAll
			}
			if d.IsDir() {
				if path != rootClean && scanSkipDir(d.Name(), meta.Kind) {
					return filepath.SkipDir
				}
				summary.DirsListed++
				return nil
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
			name := d.Name()
			if strings.HasPrefix(name, ".") {
				return nil
			}
			lower := strings.ToLower(name)
			if meta.Kind == "movie" || meta.Kind == "tv" {
				if strings.Contains(lower, "sample") {
					return nil
				}
			}
			ext := strings.ToLower(filepath.Ext(name))
			if !scanExtAllowed(meta.Kind, ext) {
				return nil
			}
			cleanPath := filepath.Clean(path)
			if len(scopePaths) > 0 && !inScope(cleanPath, scopePaths) {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(rootClean, cleanPath)
			files = append(files, scanFile{path: cleanPath, root: rootClean, rel: filepath.ToSlash(rel), info: info})
			return nil
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].path < files[j].path })

	type existingRow struct {
		id          int64
		mediaItemID sql.NullInt64
		state       string
		ignoredAt   sql.NullString
		unidentCode sql.NullString
		season      int
		episode     int
	}
	existing := map[string]*existingRow{}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, media_item_id, state, file_path, ignored_at, unidentified_code, season_number, episode_number
FROM library_file WHERE library_id = ? AND state != 'trashed'`, libID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var r existingRow
		var path string
		if err := rows.Scan(&r.id, &r.mediaItemID, &r.state, &path, &r.ignoredAt, &r.unidentCode, &r.season, &r.episode); err != nil {
			_ = rows.Close()
			return nil, err
		}
		rr := r
		existing[filepath.Clean(path)] = &rr
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	seen := map[string]bool{}
	now := settings.FormatDBTime(time.Now().UTC())
	progress("ingesting", 0, len(files), "library.scan.progress", map[string]any{"phase": "ingesting", "processed": 0, "total": len(files)})
	for idx, f := range files {
		if err := checkCancel(); err != nil {
			return s.finishScan(ctx, libID, summary, progress)
		}
		seen[f.path] = true
		if row, ok := existing[f.path]; ok {
			if row.ignoredAt.Valid {
				summary.SkippedIgnored++
				continue
			}
			if row.state == "missing" {
				if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET state = 'in_place', missing_since = NULL, size_bytes = ?, file_mtime_ns = ?, updated_at = ?
WHERE id = ?`, f.info.Size(), f.info.ModTime().UnixNano(), now, row.id); err != nil {
					summary.addError("library.scan.fileFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
				} else {
					row.state = "in_place"
				}
				summary.SkippedKnown++
				continue
			}
			if row.unidentCode.Valid {
				summary.Retried++
			} else {
				summary.SkippedKnown++
			}
			_, _ = s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET size_bytes = ?, file_mtime_ns = ?, updated_at = ? WHERE id = ?`,
				f.info.Size(), f.info.ModTime().UnixNano(), now, row.id)
			continue
		}
		if err := s.ingestScannedFile(ctx, meta, f, now, nowYear, summary); err != nil {
			summary.addError("library.scan.fileFailed", map[string]any{"name": filepath.Base(f.path), "detail": err.Error()})
		}
		if jctx == nil || jctx.ProgressDue(150*time.Millisecond) || idx == len(files)-1 {
			progress("ingesting", idx+1, len(files), "library.scan.progress", map[string]any{"phase": "ingesting", "processed": idx + 1, "total": len(files)})
		}
	}

	// Reconcile missing rows: ledger paths not seen this run.
	existingRootSet := map[string]bool{}
	for _, r := range existingRoots {
		existingRootSet[r] = true
	}
	for path, row := range existing {
		if seen[filepath.Clean(path)] || row.state != "in_place" || row.ignoredAt.Valid {
			continue
		}
		ownerRoot := ""
		underAnyCurrent := false
		for _, r := range meta.RootPaths {
			rc := filepath.Clean(r)
			if pathUnderRoot(path, rc) {
				underAnyCurrent = true
				if existingRootSet[rc] {
					ownerRoot = rc
				}
				break
			}
		}
		if !underAnyCurrent {
			if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET state='missing', missing_since=COALESCE(missing_since, ?), updated_at=? WHERE id=? AND state='in_place'`, now, now, row.id); err == nil {
				summary.RemovedRootMarkedMiss++
			}
			continue
		}
		if ownerRoot == "" || rootMissing[ownerRoot] {
			continue
		}
		if len(scopePaths) > 0 && !inScope(path, scopePaths) {
			continue
		}
		if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_file SET state='missing', missing_since=COALESCE(missing_since, ?), updated_at=? WHERE id=? AND state='in_place'`, now, now, row.id); err == nil {
			summary.MarkedMissing++
		}
	}
	if meta.AutoClear && len(scopePaths) == 0 {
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
	progress("assets", len(files), len(files), "library.scan.progress", map[string]any{"phase": "assets", "processed": len(files), "total": len(files)})
	return s.finishScan(ctx, libID, summary, progress)
}

func (s *Service) finishScan(ctx context.Context, libID int64, summary *ScanSummary, progress func(string, int, int, string, map[string]any)) (map[string]any, error) {
	_ = s.RefreshStats(ctx, libID)
	progress("assets", len(summary.Errors)+summary.Scanned, summary.Scanned+summary.SkippedKnown, "library.scan.progress", map[string]any{"phase": "assets"})
	if summary.Cancelled {
		return summary.payload(), jobs.ErrCancelled
	}
	return summary.payload(), nil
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

func (s *Service) ingestScannedFile(ctx context.Context, meta *LibraryRoots, f scanFile, now string, nowYear int, sum *ScanSummary) error {
	ext := strings.ToLower(filepath.Ext(f.path))
	container := strings.TrimPrefix(ext, ".")
	scraped := meta.Kind == "movie" || meta.Kind == "tv"
	var title string
	var year *int
	var season, episode int
	var externalID string
	var releaseDate *string
	if scraped {
		parsed := parseMediaFilename(filepath.Base(f.path), nowYear)
		entryRel := entryDirRel(f.root, f.path, meta.Kind)
		season, episode = parsed.Season, parsed.Episode
		if season == 0 && episode > 0 {
			if sdir := seasonFromPath(filepath.ToSlash(filepath.Dir(f.rel))); sdir > 0 {
				season = sdir
			} else {
				season = 1
			}
		}
		if sdir := seasonFromPath(filepath.ToSlash(filepath.Dir(f.rel))); sdir > 0 && !parsed.HasUnit {
			season = sdir
		}
		year = parsed.Year
		if entryRel != "" {
			dirParsed := parseMediaText(filepath.Base(entryRel), nowYear)
			title = filepath.Base(entryRel)
			if dirParsed.Year != nil {
				year = dirParsed.Year
			}
			externalID = fmt.Sprintf("%d:dir:%s", meta.ID, sha1Short(entryRel))
		} else {
			title = parsed.Title
			if parsed.NormKey != "" {
				externalID = fmt.Sprintf("%d:title:%s", meta.ID, sha1Short(parsed.NormKey))
			} else {
				externalID = fmt.Sprintf("%d:path:%s", meta.ID, sha1Short(f.rel))
			}
		}
		if strings.TrimSpace(title) == "" {
			title = parsed.Title
		}
		// Provisional local identity: TMDB identification is not available in the
		// Go scanner, so the row carries unidentified_code while still rendering.
		seasonSet := season
		episodeSet := episode
		if meta.Kind == "movie" {
			seasonSet, episodeSet = 0, 0
		}
		if err := s.writeScannedFile(ctx, meta, f, container, title, year, releaseDate, externalID, seasonSet, episodeSet, true, now); err != nil {
			return err
		}
		sum.Scanned++
		sum.Unidentified++
		return nil
	}
	// Local content libraries: one item per file, title is the file stem.
	title = strings.TrimSuffix(filepath.Base(f.path), ext)
	title = strings.TrimSpace(title)
	if title == "" {
		title = filepath.Base(f.path)
	}
	y := f.info.ModTime().UTC().Year()
	if y > 0 {
		yy := y
		year = &yy
		rd := f.info.ModTime().UTC().Format("2006-01-02")
		releaseDate = &rd
	}
	externalID = fmt.Sprintf("%d:path:%s", meta.ID, sha1Short(f.rel))
	if err := s.writeScannedFile(ctx, meta, f, container, title, year, releaseDate, externalID, 0, 0, false, now); err != nil {
		return err
	}
	sum.Scanned++
	sum.Identified++
	return nil
}

func (s *Service) writeScannedFile(ctx context.Context, meta *LibraryRoots, f scanFile, container, title string, year *int, releaseDate *string, externalID string, season, episode int, provisional bool, now string) error {
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	itemID, _, err := ensureLocalItemTx(ctx, tx, meta, title, year, releaseDate, externalID, now)
	if err != nil {
		return err
	}
	if meta.Kind == "tv" && episode > 0 {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_season (created_at, updated_at, media_item_id, season_number, name) VALUES (?,?,?,?,?)`,
			now, now, itemID, season, fmt.Sprintf("Season %d", season)); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO media_episode (created_at, updated_at, media_item_id, season_number, episode_number, name) VALUES (?,?,?,?,?,?)`,
			now, now, itemID, season, episode, fmt.Sprintf("Episode %d", episode)); err != nil {
			return err
		}
	}
	var unidentCode any
	if provisional {
		unidentCode = "tmdb_unreachable"
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number,
  file_path, size_bytes, container, source, state, release_name, identity_source, local_bytes,
  file_mtime_ns, unidentified_code, external_subtitles)
VALUES (?,?,?,?,?,?,?,?,?,'scanned','in_place',?,'local',1,?,?,'[]')`,
		now, now, meta.ID, itemID, season, episode, f.path, f.info.Size(), container,
		strings.TrimSuffix(filepath.Base(f.path), filepath.Ext(f.path)), f.info.ModTime().UnixNano(), unidentCode); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return nil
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
