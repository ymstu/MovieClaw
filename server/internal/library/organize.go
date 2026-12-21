package library

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// OrganizeSidecar is one sidecar move in a plan.
type OrganizeSidecar struct {
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
}

// OrganizeRename is one file rename action.
type OrganizeRename struct {
	FileID       int64             `json:"file_id"`
	MediaItemID  int64             `json:"media_item_id"`
	Title        string            `json:"title"`
	Year         *int              `json:"year"`
	SourcePath   string            `json:"source_path"`
	TargetPath   string            `json:"target_path"`
	SourceRel    string            `json:"source_rel"`
	TargetRel    string            `json:"target_rel"`
	SizeBytes    int64             `json:"size_bytes"`
	Resolution   *string           `json:"resolution,omitempty"`
	MediaSource  *string           `json:"media_source,omitempty"`
	ReleaseGroup *string           `json:"release_group,omitempty"`
	Sidecars     []OrganizeSidecar `json:"sidecars"`
}

// OrganizeSkip explains why one file is left untouched.
type OrganizeSkip struct {
	FilePath  string `json:"file_path"`
	Reason    string `json:"reason"`
	ReasonKey string `json:"reason_key,omitempty"`
}

// OrganizeEntryAsset is an entry-directory asset that follows a directory rename.
type OrganizeEntryAsset struct {
	SourcePath string `json:"source_path"`
	TargetPath string `json:"target_path"`
}

// OrganizePlan is the full computed organize plan.
type OrganizePlan struct {
	LibraryID   int64                `json:"library_id"`
	Total       int                  `json:"total"`
	AlreadyOK   int                  `json:"already_ok"`
	Renames     []OrganizeRename     `json:"renames"`
	Skips       []OrganizeSkip       `json:"skips"`
	EntryAssets []OrganizeEntryAsset `json:"entry_assets"`
}

// OrganizeSummary is the result of one organize execution.
type OrganizeSummary struct {
	LibraryID        int64            `json:"library_id"`
	Renamed          int              `json:"renamed"`
	SidecarsRenamed  int              `json:"sidecars_renamed"`
	EntryAssetsMoved int              `json:"entry_assets_moved"`
	AlreadyOK        int              `json:"already_ok"`
	Skipped          int              `json:"skipped"`
	RemovedDirs      int              `json:"removed_dirs"`
	Errors           []string         `json:"errors"`
	ErrorMessageList []map[string]any `json:"error_messages"`
}

var organizeVideoExts = map[string]bool{
	".mkv": true, ".mp4": true, ".avi": true, ".ts": true, ".m2ts": true, ".wmv": true,
	".mov": true, ".flv": true, ".rmvb": true, ".mpg": true, ".mpeg": true, ".m4v": true,
	".webm": true, ".strm": true, ".iso": true,
}
var entryAssetNames = map[string]bool{
	"poster.jpg": true, "fanart.jpg": true, "clearlogo.png": true, "movie.nfo": true, "tvshow.nfo": true,
}

func isEntryAsset(name string) bool {
	return entryAssetNames[name] || seasonPosterRe.MatchString(name)
}

type organizeRow struct {
	fileID        int64
	mediaItemID   sql.NullInt64
	state         string
	filePath      string
	localBytes    bool
	sizeBytes     int64
	resolution    sql.NullString
	mediaSource   sql.NullString
	releaseGroup  sql.NullString
	videoCodec    sql.NullString
	hdr           sql.NullString
	bitDepth      sql.NullInt64
	audioStreams  sql.NullString
	siteID        sql.NullString
	releaseName   sql.NullString
	seasonNumber  int
	episodeNumber int
	itemID        sql.NullInt64
	itemTitle     sql.NullString
	itemYear      sql.NullInt64
	itemSource    sql.NullString
	origTitle     sql.NullString
	englishTitle  sql.NullString
	tmdbID        sql.NullInt64
	imdbID        sql.NullString
	doubanID      sql.NullString
}

func nullStrPtr(v sql.NullString) *string {
	if !v.Valid || v.String == "" {
		return nil
	}
	s := v.String
	return &s
}

func organizeReason(key string, params map[string]any) OrganizeSkip {
	return OrganizeSkip{FilePath: "", Reason: i18n.T("zh-Hans", key, params), ReasonKey: key}
}

// OrganizePlan computes the canonical rename plan for a library.
func (s *Service) OrganizePlan(ctx context.Context, libID int64) (*OrganizePlan, error) {
	meta, err := s.Meta(ctx, libID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, nil
	}
	if !capabilitiesFor(meta.Kind, meta.Source).Naming {
		return nil, apperr.BadRequest("errors.library.localOrganizeUnsupported", map[string]any{"name": meta.Name})
	}
	tpl := s.EffectiveTemplates(ctx, libID)
	plan, err := s.buildOrganizePlan(ctx, meta, tpl)
	if err != nil {
		return nil, err
	}
	return plan, nil
}

func (s *Service) buildOrganizePlan(ctx context.Context, meta *LibraryRoots, tpl NamingTemplates) (*OrganizePlan, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.id, lf.media_item_id, lf.state, lf.file_path, lf.local_bytes, lf.size_bytes,
       lf.resolution, lf.media_source, lf.release_group, lf.video_codec, lf.hdr, lf.bit_depth,
       lf.audio_streams, lf.site_id, lf.release_name, lf.season_number, lf.episode_number,
       i.id, i.title, i.year, i.source, i.original_title, i.english_title, i.tmdb_id, i.imdb_id, i.douban_id
FROM library_file lf LEFT JOIN media_item i ON i.id = lf.media_item_id
WHERE lf.library_id = ? ORDER BY lf.file_path`, meta.ID)
	if err != nil {
		return nil, err
	}
	var allRows []organizeRow
	itemIDs := map[int64]bool{}
	for rows.Next() {
		var r organizeRow
		var localBytes int64
		if err := rows.Scan(&r.fileID, &r.mediaItemID, &r.state, &r.filePath, &localBytes, &r.sizeBytes,
			&r.resolution, &r.mediaSource, &r.releaseGroup, &r.videoCodec, &r.hdr, &r.bitDepth,
			&r.audioStreams, &r.siteID, &r.releaseName, &r.seasonNumber, &r.episodeNumber,
			&r.itemID, &r.itemTitle, &r.itemYear, &r.itemSource, &r.origTitle, &r.englishTitle,
			&r.tmdbID, &r.imdbID, &r.doubanID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		r.localBytes = localBytes != 0
		if r.itemID.Valid {
			itemIDs[r.itemID.Int64] = true
		}
		allRows = append(allRows, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()

	seasonNames := map[[2]int64]string{}
	episodeNames := map[[3]int64]string{}
	if len(itemIDs) > 0 && meta.Kind == "tv" {
		ids := make([]int64, 0, len(itemIDs))
		for id := range itemIDs {
			ids = append(ids, id)
		}
		placeholders := make([]string, len(ids))
		args := make([]any, len(ids))
		for i, id := range ids {
			placeholders[i] = "?"
			args[i] = id
		}
		in := strings.Join(placeholders, ",")
		if srows, err := s.DB.SQL.QueryContext(ctx, "SELECT media_item_id, season_number, name FROM media_season WHERE media_item_id IN ("+in+")", args...); err == nil {
			for srows.Next() {
				var mid int64
				var sn int
				var name string
				if err := srows.Scan(&mid, &sn, &name); err == nil && name != "" {
					seasonNames[[2]int64{mid, int64(sn)}] = name
				}
			}
			_ = srows.Close()
		}
		if erows, err := s.DB.SQL.QueryContext(ctx, "SELECT media_item_id, season_number, episode_number, name FROM media_episode WHERE media_item_id IN ("+in+")", args...); err == nil {
			for erows.Next() {
				var mid int64
				var sn, en int
				var name string
				if err := erows.Scan(&mid, &sn, &en, &name); err == nil && name != "" {
					episodeNames[[3]int64{mid, int64(sn), int64(en)}] = name
				}
			}
			_ = erows.Close()
		}
	}

	roots := make([]string, 0, len(meta.RootPaths))
	for _, r := range meta.RootPaths {
		roots = append(roots, strings.TrimRight(r, "/"))
	}
	plan := &OrganizePlan{LibraryID: meta.ID, Renames: []OrganizeRename{}, Skips: []OrganizeSkip{}, EntryAssets: []OrganizeEntryAsset{}}
	var candidates []*OrganizeRename
	inPlaceItem := map[string]int64{}

	for _, row := range allRows {
		if row.state != "in_place" {
			continue
		}
		plan.Total++
		if row.itemID.Valid && row.state == "in_place" {
			inPlaceItem[row.filePath] = row.itemID.Int64
		}
		if !row.localBytes {
			sk := organizeReason("library.organize.cloudOnly", nil)
			sk.FilePath = row.filePath
			plan.Skips = append(plan.Skips, sk)
			continue
		}
		if !row.itemID.Valid || !row.itemSource.Valid || row.itemSource.String != "tmdb" {
			sk := organizeReason("library.organize.unidentified", nil)
			sk.FilePath = row.filePath
			plan.Skips = append(plan.Skips, sk)
			continue
		}
		root := organizeRootOf(roots, row.filePath)
		if root == "" {
			sk := organizeReason("library.organize.outsideRoots", nil)
			sk.FilePath = row.filePath
			plan.Skips = append(plan.Skips, sk)
			continue
		}
		if info, err := os.Stat(row.filePath); err == nil && info.IsDir() {
			sk := organizeReason("library.organize.discDirectory", nil)
			sk.FilePath = row.filePath
			plan.Skips = append(plan.Skips, sk)
			continue
		}
		if meta.Kind == "tv" && row.episodeNumber == 0 {
			sk := organizeReason("library.organize.unknownEpisode", nil)
			sk.FilePath = row.filePath
			plan.Skips = append(plan.Skips, sk)
			continue
		}
		var yearPtr *int
		if row.itemYear.Valid {
			y := int(row.itemYear.Int64)
			yearPtr = &y
		}
		var tmdbID *int64
		if row.tmdbID.Valid {
			v := row.tmdbID.Int64
			tmdbID = &v
		}
		item := ItemContext{
			Title:         row.itemTitle.String,
			OriginalTitle: row.origTitle.String,
			EnglishTitle:  row.englishTitle.String,
			Year:          yearPtr,
			TMDBID:        tmdbID,
			IMDBID:        row.imdbID.String,
			DoubanID:      row.doubanID.String,
		}
		entryDir := entryDirName(item, tpl)
		ext := strings.ToLower(filepath.Ext(row.filePath))
		var bitDepth *int
		if row.bitDepth.Valid {
			bd := int(row.bitDepth.Int64)
			bitDepth = &bd
		}
		var streams []any
		if row.audioStreams.Valid && strings.TrimSpace(row.audioStreams.String) != "" {
			_ = json.Unmarshal([]byte(row.audioStreams.String), &streams)
		}
		releaseName := row.releaseName.String
		if releaseName == "" {
			base := filepath.Base(row.filePath)
			releaseName = strings.TrimSuffix(base, filepath.Ext(base))
		}
		attrs := FileAttrs{
			Resolution: nullStrPtr(row.resolution), MediaSource: nullStrPtr(row.mediaSource),
			ReleaseGroup: nullStrPtr(row.releaseGroup), VideoCodec: nullStrPtr(row.videoCodec),
			HDR: nullStrPtr(row.hdr), BitDepth: bitDepth, AudioStreams: streams,
			SiteID: nullStrPtr(row.siteID), ReleaseName: &releaseName,
		}
		if attrs.ReleaseName != nil && *attrs.ReleaseName == "" {
			attrs.ReleaseName = nil
		}
		var target string
		if meta.Kind == "movie" {
			stem := movieFileName(item, tpl, attrs)
			target = filepath.Join(root, entryDir, stem+ext)
		} else {
			season := row.seasonNumber
			seasonName := seasonNames[[2]int64{row.itemID.Int64, int64(season)}]
			epTitle := episodeNames[[3]int64{row.itemID.Int64, int64(season), int64(row.episodeNumber)}]
			stem := episodeFileName(item, season, row.episodeNumber, seasonName, epTitle, attrs, tpl)
			sdir := seasonDirName(season, item, seasonName, tpl)
			target = filepath.Join(root, entryDir, sdir, stem+ext)
		}
		if target == row.filePath {
			plan.AlreadyOK++
			continue
		}
		sourceRel := strings.TrimPrefix(row.filePath, root+"/")
		targetRel := strings.TrimPrefix(target, root+"/")
		candidates = append(candidates, &OrganizeRename{
			FileID: row.fileID, MediaItemID: row.itemID.Int64, Title: row.itemTitle.String,
			Year: yearPtr, SourcePath: row.filePath, TargetPath: target,
			SourceRel: sourceRel, TargetRel: targetRel, SizeBytes: row.sizeBytes,
			Resolution: nullStrPtr(row.resolution), MediaSource: nullStrPtr(row.mediaSource),
			ReleaseGroup: nullStrPtr(row.releaseGroup), Sidecars: []OrganizeSidecar{},
		})
	}

	byTarget := map[string][]*OrganizeRename{}
	for _, a := range candidates {
		byTarget[a.TargetPath] = append(byTarget[a.TargetPath], a)
	}
	targets := make([]string, 0, len(byTarget))
	for t := range byTarget {
		targets = append(targets, t)
	}
	sort.Strings(targets)
	taken := map[string]bool{}
	for _, target := range targets {
		actions := byTarget[target]
		if len(actions) > 1 {
			labels := versionLabels(actions)
			for i, a := range actions {
				applyVersionLabel(a, labels[i])
			}
		} else if inPlaceItem[target] == actions[0].MediaItemID {
			label := attrLabel(actions[0])
			if label == "" {
				label = "V2"
			}
			applyVersionLabel(actions[0], label)
		}
		for _, a := range actions {
			if a.TargetPath == a.SourcePath {
				plan.AlreadyOK++
				continue
			}
			if taken[a.TargetPath] {
				sk := organizeReason("library.organize.targetExists", nil)
				sk.FilePath = a.SourcePath
				plan.Skips = append(plan.Skips, sk)
				continue
			}
			if _, err := os.Stat(a.TargetPath); err == nil {
				sk := organizeReason("library.organize.targetExists", nil)
				sk.FilePath = a.SourcePath
				plan.Skips = append(plan.Skips, sk)
				continue
			}
			taken[a.TargetPath] = true
			for _, sc := range FindSidecars(a.SourcePath) {
				tail := SidecarTail(a.SourcePath, sc)
				dst := filepath.Join(filepath.Dir(a.TargetPath), strings.TrimSuffix(filepath.Base(a.TargetPath), filepath.Ext(a.TargetPath))+tail)
				a.Sidecars = append(a.Sidecars, OrganizeSidecar{SourcePath: sc, TargetPath: dst})
			}
			plan.Renames = append(plan.Renames, *a)
		}
	}
	sort.SliceStable(plan.Renames, func(i, j int) bool { return plan.Renames[i].TargetPath < plan.Renames[j].TargetPath })
	plan.EntryAssets = planEntryAssets(plan.Renames, roots)
	return plan, nil
}

func organizeRootOf(roots []string, filePath string) string {
	best := ""
	for _, root := range roots {
		if strings.HasPrefix(filePath, root+"/") && len(root) > len(best) {
			best = root
		}
	}
	return best
}

func applyVersionLabel(a *OrganizeRename, label string) {
	ext := filepath.Ext(a.TargetPath)
	stem := strings.TrimSuffix(a.TargetPath, ext)
	newPath := stem + " - " + label + ext
	rootLen := len(a.TargetPath) - len(a.TargetRel)
	if rootLen >= 0 && len(newPath) >= rootLen {
		a.TargetRel = newPath[rootLen:]
	}
	a.TargetPath = newPath
}

func attrLabel(a *OrganizeRename) string {
	raw := ""
	for _, p := range []*string{a.Resolution, a.MediaSource, a.ReleaseGroup} {
		if p != nil && *p != "" {
			raw = *p
			break
		}
	}
	if raw == "" {
		return ""
	}
	return SanitizeFolderName(raw)
}

func versionLabels(actions []*OrganizeRename) []string {
	picks := []func(*OrganizeRename) []string{
		func(a *OrganizeRename) []string { return []string{deref(a.Resolution)} },
		func(a *OrganizeRename) []string { return []string{deref(a.Resolution), deref(a.MediaSource)} },
		func(a *OrganizeRename) []string {
			return []string{deref(a.Resolution), deref(a.MediaSource), deref(a.ReleaseGroup)}
		},
	}
	for _, pick := range picks {
		raw := make([]string, len(actions))
		allOk := true
		seen := map[string]bool{}
		for i, a := range actions {
			parts := []string{}
			for _, p := range pick(a) {
				if p != "" {
					parts = append(parts, p)
				}
			}
			label := strings.Join(parts, " ")
			raw[i] = label
			if label == "" {
				allOk = false
			}
			seen[label] = true
		}
		if allOk && len(seen) == len(actions) {
			out := make([]string, len(actions))
			for i, l := range raw {
				out[i] = SanitizeFolderName(l)
			}
			return out
		}
	}
	order := make([]int, len(actions))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		x, y := actions[order[i]], actions[order[j]]
		if x.SizeBytes != y.SizeBytes {
			return x.SizeBytes > y.SizeBytes
		}
		return x.SourcePath < y.SourcePath
	})
	out := make([]string, len(actions))
	for rank, idx := range order {
		out[idx] = fmt.Sprintf("V%d", rank+1)
	}
	return out
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func entryDirOf(roots []string, filePath string) string {
	for _, root := range roots {
		if !strings.HasPrefix(filePath, root+"/") {
			continue
		}
		rel := strings.TrimPrefix(filePath, root+"/")
		parts := strings.Split(rel, "/")
		if len(parts) < 2 {
			return ""
		}
		dirs := parts[:len(parts)-1]
		for i := len(dirs) - 1; i >= 0; i-- {
			if scanSeasonDir.MatchString(dirs[i]) {
				continue
			}
			return filepath.Join(append([]string{root}, dirs[:i+1]...)...)
		}
		return ""
	}
	return ""
}

func planEntryAssets(renames []OrganizeRename, roots []string) []OrganizeEntryAsset {
	plannedSources := map[string]bool{}
	for _, a := range renames {
		plannedSources[a.SourcePath] = true
	}
	mapping := map[string]string{}
	ambiguous := map[string]bool{}
	for _, a := range renames {
		oldDir := entryDirOf(roots, a.SourcePath)
		newDir := entryDirOf(roots, a.TargetPath)
		if oldDir == "" || newDir == "" || oldDir == newDir {
			continue
		}
		if prev, ok := mapping[oldDir]; ok && prev != newDir {
			ambiguous[oldDir] = true
		} else {
			mapping[oldDir] = newDir
		}
	}
	oldDirs := make([]string, 0, len(mapping))
	for d := range mapping {
		oldDirs = append(oldDirs, d)
	}
	sort.Strings(oldDirs)
	var moves []OrganizeEntryAsset
	for _, oldDir := range oldDirs {
		if ambiguous[oldDir] {
			continue
		}
		newDir := mapping[oldDir]
		if hasUnplannedVideo(oldDir, plannedSources) {
			continue
		}
		entries, err := os.ReadDir(oldDir)
		if err != nil {
			continue
		}
		var names []string
		for _, e := range entries {
			if !e.IsDir() && isEntryAsset(e.Name()) {
				names = append(names, e.Name())
			}
		}
		sort.Strings(names)
		for _, name := range names {
			moves = append(moves, OrganizeEntryAsset{
				SourcePath: filepath.Join(oldDir, name),
				TargetPath: filepath.Join(newDir, name),
			})
		}
	}
	return moves
}

func hasUnplannedVideo(dir string, planned map[string]bool) bool {
	found := false
	err := filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			return nil
		}
		if organizeVideoExts[strings.ToLower(filepath.Ext(path))] && !planned[path] {
			found = true
			return filepath.SkipAll
		}
		return nil
	})
	if err != nil {
		return true
	}
	return found
}

func summarizeError(key string, params map[string]any) (string, map[string]any) {
	if params == nil {
		params = map[string]any{}
	}
	msg := i18n.T("zh-Hans", key, params)
	return msg, map[string]any{"message": msg, "message_key": key, "message_params": params}
}

func (sum *OrganizeSummary) addError(key string, params map[string]any) {
	msg, obj := summarizeError(key, params)
	sum.Errors = append(sum.Errors, msg)
	sum.ErrorMessageList = append(sum.ErrorMessageList, obj)
}

func moveNoClobber(src, dst string) error {
	info, err := os.Stat(src)
	if err != nil {
		return &organizeMoveError{key: "library.organize.sourceMissing", params: map[string]any{"path": src}}
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return &organizeMoveError{key: "library.organize.mkdirFailed", params: map[string]any{"detail": err.Error(), "path": filepath.Dir(dst)}}
	}
	if info.IsDir() {
		if _, err := os.Stat(dst); err == nil {
			return &organizeMoveError{key: "library.organize.targetOccupied", params: map[string]any{"path": dst}}
		}
		return os.Rename(src, dst)
	}
	// Hard link then remove source gives atomic no-clobber semantics on the
	// same filesystem.
	if err := os.Link(src, dst); err != nil {
		if _, statErr := os.Stat(dst); statErr == nil {
			return &organizeMoveError{key: "library.organize.targetOccupied", params: map[string]any{"path": dst}}
		}
		if isErrno(err, syscall.EXDEV) || (os.IsPermission(err)) {
			// Fall back to rename if hard links are unsupported.
			if _, statErr := os.Stat(dst); statErr == nil {
				return &organizeMoveError{key: "library.organize.targetOccupied", params: map[string]any{"path": dst}}
			}
			if rerr := os.Rename(src, dst); rerr != nil {
				if os.IsExist(rerr) || strings.Contains(strings.ToLower(rerr.Error()), "file exists") {
					return &organizeMoveError{key: "library.organize.targetOccupied", params: map[string]any{"path": dst}}
				}
				return &organizeMoveError{key: "library.organize.renameFailed", params: map[string]any{"detail": rerr.Error(), "source": src, "target": dst}}
			}
			return nil
		}
		if rerr := os.Rename(src, dst); rerr == nil {
			return nil
		}
		if os.IsExist(err) || strings.Contains(strings.ToLower(err.Error()), "file exists") {
			return &organizeMoveError{key: "library.organize.targetOccupied", params: map[string]any{"path": dst}}
		}
		return &organizeMoveError{key: "library.organize.renameFailed", params: map[string]any{"detail": err.Error(), "source": src, "target": dst}}
	}
	_ = os.Remove(src)
	return nil
}

func isErrno(err error, target syscall.Errno) bool {
	for err != nil {
		if e, ok := err.(syscall.Errno); ok && e == target {
			return true
		}
		unwrapper, ok := err.(interface{ Unwrap() error })
		if !ok {
			break
		}
		err = unwrapper.Unwrap()
	}
	return false
}

type organizeMoveError struct {
	key    string
	params map[string]any
}

func (e *organizeMoveError) Error() string {
	return i18n.T("zh-Hans", e.key, e.params)
}

func resolveAndMove(src, dst, missingKey string, missingParams map[string]any) error {
	_, srcErr := os.Stat(src)
	dstInfo, dstErr := os.Stat(dst)
	srcExists := srcErr == nil
	dstExists := dstErr == nil
	if srcExists && !dstExists {
		return moveNoClobber(src, dst)
	}
	if !srcExists && dstExists {
		_ = dstInfo
		return nil
	}
	if srcExists && dstExists {
		return &organizeMoveError{key: "library.organize.bothExist", params: map[string]any{"source": src, "target": dst}}
	}
	return &organizeMoveError{key: missingKey, params: missingParams}
}

// RunOrganize executes a precomputed organize plan (or rebuilds it when nil).
func (s *Service) RunOrganize(ctx context.Context, jctx *jobs.Context, libID int64, plan *OrganizePlan) (*OrganizeSummary, error) {
	summary := &OrganizeSummary{LibraryID: libID, Errors: []string{}, ErrorMessageList: []map[string]any{}}
	meta, err := s.Meta(ctx, libID)
	if err != nil {
		return summary, err
	}
	if meta == nil {
		summary.addError("library.organize.libraryMissing", nil)
		return summary, nil
	}
	if !capabilitiesFor(meta.Kind, meta.Source).Naming {
		summary.addError("library.organize.unexpected", nil)
		return summary, nil
	}
	if plan == nil {
		tpl := s.EffectiveTemplates(ctx, libID)
		plan, err = s.buildOrganizePlan(ctx, meta, tpl)
		if err != nil {
			return summary, err
		}
	}
	summary.AlreadyOK = plan.AlreadyOK
	summary.Skipped = len(plan.Skips)
	total := len(plan.Renames)
	roots := make([]string, 0, len(meta.RootPaths))
	for _, r := range meta.RootPaths {
		roots = append(roots, strings.TrimRight(r, "/"))
	}
	if jctx != nil {
		cur, tot, pct := 0, total, 0.0
		if total == 0 {
			pct = 100.0
		}
		_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{Mode: "determinate", Phase: "organizing", MessageKey: "library.organize.preparing",
			MessageParams: map[string]any{"count": total}, Current: &cur, Total: &tot, Percent: &pct, Details: map[string]any{"errors": 0}})
	}
	dirtyParents := map[string]bool{}
	for i, action := range plan.Renames {
		if jctx != nil {
			if err := jctx.RaiseIfCancelled(ctx); err != nil {
				return summary, err
			}
		}
		var rowPath string
		var releaseName sql.NullString
		err := s.DB.SQL.QueryRowContext(ctx, "SELECT file_path, release_name FROM library_file WHERE id = ?", action.FileID).Scan(&rowPath, &releaseName)
		if err == sql.ErrNoRows {
			summary.addError("library.organize.ledgerMissing", map[string]any{"path": action.SourcePath})
			continue
		}
		if err != nil {
			return summary, err
		}
		ledgerDone := rowPath == action.TargetPath
		src, dst := action.SourcePath, action.TargetPath
		moveErr := error(nil)
		if ledgerDone {
			if _, statErr := os.Stat(dst); statErr != nil {
				moveErr = &organizeMoveError{key: "library.organize.ledgerChanged", params: map[string]any{"path": rowPath}}
			}
		} else if rowPath != action.SourcePath {
			moveErr = &organizeMoveError{key: "library.organize.ledgerChanged", params: map[string]any{"path": rowPath}}
		} else {
			moveErr = resolveAndMove(src, dst, "library.organize.bothMissing", map[string]any{"path": src})
		}
		if moveErr != nil {
			var me *organizeMoveError
			if ok := asOrganizeMoveError(moveErr, &me); ok {
				summary.addError(me.key, me.params)
			} else {
				summary.addError("library.organize.renameFailed", map[string]any{"detail": moveErr.Error(), "source": src, "target": dst})
			}
			continue
		}
		if !ledgerDone {
			if !releaseName.Valid || releaseName.String == "" {
				base := filepath.Base(action.SourcePath)
				rel := strings.TrimSuffix(base, filepath.Ext(base))
				_, err = s.DB.SQL.ExecContext(ctx, "UPDATE library_file SET file_path = ?, container = ?, release_name = ?, updated_at = ? WHERE id = ?",
					action.TargetPath, containerOf(action.TargetPath), rel, settings.FormatDBTime(time.Now().UTC()), action.FileID)
			} else {
				_, err = s.DB.SQL.ExecContext(ctx, "UPDATE library_file SET file_path = ?, container = ?, updated_at = ? WHERE id = ?",
					action.TargetPath, containerOf(action.TargetPath), settings.FormatDBTime(time.Now().UTC()), action.FileID)
			}
			if err != nil {
				return summary, err
			}
		}
		summary.Renamed++
		dirtyParents[filepath.Dir(action.SourcePath)] = true
		for _, sc := range action.Sidecars {
			if err := resolveAndMove(sc.SourcePath, sc.TargetPath, "library.organize.sidecarMissing", map[string]any{"path": sc.SourcePath}); err != nil {
				var me *organizeMoveError
				detail := map[string]any{"message": err.Error()}
				if ok := asOrganizeMoveError(err, &me); ok {
					detail = summarizeErrorMap(me.key, me.params)
				}
				summary.addError("library.organize.sidecarFailed", map[string]any{"detail": detail})
			} else {
				summary.SidecarsRenamed++
			}
		}
		if jctx != nil && (i == total-1 || jctx.ProgressDue(time.Second)) {
			cur, tot := i+1, total
			pct := 100.0
			if total > 0 {
				pct = float64(cur) / float64(total) * 100
			}
			_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{Mode: "determinate", Phase: "organizing",
				MessageKey: "library.organize.filesProgress", MessageParams: map[string]any{"current": cur, "total": tot},
				Current: &cur, Total: &tot, Percent: &pct, Details: map[string]any{"errors": len(summary.Errors)}})
		}
	}
	moved, assetErrs := moveEntryAssets(plan.EntryAssets)
	summary.EntryAssetsMoved = moved
	for _, ae := range assetErrs {
		summary.Errors = append(summary.Errors, ae.message)
		summary.ErrorMessageList = append(summary.ErrorMessageList, ae.obj)
	}
	summary.RemovedDirs = pruneEmptiedDirs(dirtyParents, roots)
	return summary, nil
}

func containerOf(path string) any {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	if ext == "" {
		return nil
	}
	return ext
}

func summarizeErrorMap(key string, params map[string]any) map[string]any {
	msg := i18n.T("zh-Hans", key, params)
	out := map[string]any{"message": msg, "message_key": key}
	if params != nil {
		out["message_params"] = params
	}
	return out
}

func asOrganizeMoveError(err error, out **organizeMoveError) bool {
	if err == nil {
		return false
	}
	if e, ok := err.(*organizeMoveError); ok {
		*out = e
		return true
	}
	return false
}

type assetErr struct {
	message string
	obj     map[string]any
}

func moveEntryAssets(moves []OrganizeEntryAsset) (int, []assetErr) {
	moved := 0
	var errors []assetErr
	checked := map[string]bool{}
	for _, move := range moves {
		src, dst := move.SourcePath, move.TargetPath
		parent := filepath.Dir(src)
		movable, ok := checked[parent]
		if !ok {
			if info, err := os.Stat(parent); err != nil || !info.IsDir() {
				movable = false
			} else {
				movable = !hasUnplannedVideo(parent, map[string]bool{})
				if !movable {
					msg, obj := summarizeError("library.organize.assetsRemain", map[string]any{"path": parent})
					errors = append(errors, assetErr{message: msg, obj: obj})
				}
			}
			checked[parent] = movable
		}
		if !movable {
			continue
		}
		info, err := os.Stat(src)
		if err != nil || info.IsDir() {
			continue
		}
		if dstInfo, err := os.Stat(dst); err == nil && !dstInfo.IsDir() {
			same, _ := filesByteEqual(src, dst)
			if same {
				_ = os.Remove(src)
				moved++
			} else {
				msg, obj := summarizeError("library.organize.assetConflict", map[string]any{"source": src, "target": dst})
				errors = append(errors, assetErr{message: msg, obj: obj})
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			msg, obj := summarizeError("library.organize.assetFailed", map[string]any{"source": src, "target": dst, "detail": err.Error()})
			errors = append(errors, assetErr{message: msg, obj: obj})
			continue
		}
		if err := moveNoClobber(src, dst); err != nil {
			msg, obj := summarizeError("library.organize.assetFailed", map[string]any{"source": src, "target": dst, "detail": err.Error()})
			errors = append(errors, assetErr{message: msg, obj: obj})
			continue
		}
		moved++
	}
	return moved, errors
}

func filesByteEqual(a, b string) (bool, error) {
	fa, err := os.Open(a)
	if err != nil {
		return false, err
	}
	defer func() { _ = fa.Close() }()
	fb, err := os.Open(b)
	if err != nil {
		return false, err
	}
	defer func() { _ = fb.Close() }()
	sa, err := fa.Stat()
	if err != nil {
		return false, err
	}
	sb, err := fb.Stat()
	if err != nil {
		return false, err
	}
	if sa.Size() != sb.Size() {
		return false, nil
	}
	bufA := make([]byte, 32*1024)
	bufB := make([]byte, 32*1024)
	for {
		nA, errA := io.ReadFull(fa, bufA)
		nB, errB := io.ReadFull(fb, bufB)
		if nA != nB || !bytes.Equal(bufA[:nA], bufB[:nB]) {
			return false, nil
		}
		if errA != nil || errB != nil {
			if errA == io.EOF || errA == io.ErrUnexpectedEOF {
				return true, nil
			}
			if errA != nil {
				return false, errA
			}
			return false, errB
		}
	}
}

func pruneEmptiedDirs(dirtyParents map[string]bool, roots []string) int {
	rootSet := map[string]bool{}
	for _, r := range roots {
		rootSet[r] = true
	}
	removed := 0
	parents := make([]string, 0, len(dirtyParents))
	for p := range dirtyParents {
		parents = append(parents, p)
	}
	sort.Strings(parents)
	for _, parent := range parents {
		current := parent
		for !rootSet[current] && underAnyRoot(current, roots) {
			if err := os.Remove(current); err != nil {
				break
			}
			removed++
			next := filepath.Dir(current)
			if next == current {
				break
			}
			current = next
		}
	}
	return removed
}

func underAnyRoot(path string, roots []string) bool {
	for _, r := range roots {
		if path == r || strings.HasPrefix(path, r+"/") {
			return true
		}
	}
	return false
}

// PlanFromJobInput rebuilds an OrganizePlan from persisted job input.
func PlanFromJobInput(input map[string]any, libID int64) *OrganizePlan {
	raw, ok := input["plan"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var plan OrganizePlan
	if err := json.Unmarshal(b, &plan); err != nil {
		return nil
	}
	if plan.Renames == nil {
		plan.Renames = []OrganizeRename{}
	}
	if plan.Skips == nil {
		plan.Skips = []OrganizeSkip{}
	}
	if plan.EntryAssets == nil {
		plan.EntryAssets = []OrganizeEntryAsset{}
	}
	if plan.LibraryID == 0 {
		plan.LibraryID = libID
	}
	return &plan
}
