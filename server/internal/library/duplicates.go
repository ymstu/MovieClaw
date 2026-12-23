package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

// Duplicate detection: find multi-file units, decide whether the copies are the
// same bytes ("identical") or different versions, and pick the copy to keep.
// Ported from services/library/duplicates.py (detect_duplicates and friends).

// Bucket is one of the two duplicate shapes.
type Bucket string

const (
	// BucketIdentical means every pair in the unit was proven identical.
	BucketIdentical Bucket = "identical"
	// BucketVersions means at least one pair differs.
	BucketVersions Bucket = "versions"
)

// durationTolerance is the duration slack used by the scan's rename merge too.
const durationTolerance = 2

// versionSuffix matches the organizer's "yield" names, e.g. "Movie (2020) - 1080p".
var versionSuffix = regexp.MustCompile(`(?i) - (?:\d{3,4}p|V\d+|WEB-?DL|WEBRip|Blu-?ray|BluRay|HDTV|Remux|Disc)$`)

// copySuffix matches "copy" leftovers: 副本 / 拷贝 / copy / (1).
var copySuffix = regexp.MustCompile(`(?i)[.\s_-]?(?:副本|拷贝|copy|\(\d+\))$`)

// originPriorities ranks how traceable a file's origin is.
var originPriorities = map[string]int{
	"subscription": 3, "manual_download": 3, "watch_import": 2, "scan": 1,
}

// suggestReasons are the machine codes behind a "keep this one" verdict.
const (
	basisLadder   = "ladder"
	basisBitrate  = "bitrate"
	basisOrigin   = "origin"
	basisNaming   = "naming"
	basisFallback = "fallback"
)

// DupFile is one file of a duplicate unit.
type DupFile struct {
	Row           DupFileRow
	QualityLabel  string
	Origin        map[string]any
	VersionKey    string
	Suggested     bool
	SuggestReason *string
	// SuggestBasis is the machine code of the verdict. Classification uses it
	// instead of the text: only a real ladder win may suggest cleanup.
	SuggestBasis string
	// SuggestPartial records that a ladder rung was only detected on one side.
	SuggestPartial bool
}

// Kept reports whether the user already chose "keep all" for this file.
func (f DupFile) Kept() bool { return f.Row.KeptAt != nil }

// FileName is the base name shown in the UI.
func (f DupFile) FileName() string { return filepath.Base(f.Row.FilePath) }

// DupFileRow is the ledger projection the engine works on.
type DupFileRow struct {
	ID              int64
	LibraryID       int64
	MediaItemID     int64
	SeasonNumber    int
	EpisodeNumber   int
	FilePath        string
	SizeBytes       int64
	DurationSeconds *int64
	BitRate         *int64
	Resolution      string
	MediaSource     string
	HDR             string
	VideoCodec      string
	AudioStreams    []any
	Origin          map[string]any
	Source          string
	SiteID          string
	TorrentID       string
	KeptAt          *string
}

// DupUnit is one multi-file unit: a movie, or one episode of a show.
type DupUnit struct {
	SeasonNumber  int
	EpisodeNumber int
	Bucket        Bucket
	Files         []*DupFile
}

// SuggestedFile returns the copy the machine recommends keeping.
func (u *DupUnit) SuggestedFile() *DupFile {
	for _, f := range u.Files {
		if f.Suggested {
			return f
		}
	}
	return nil
}

// Extras returns the files cleanup would remove: neither the suggestion nor
// something the user marked "keep".
func (u *DupUnit) Extras() []*DupFile {
	out := make([]*DupFile, 0, len(u.Files))
	for _, f := range u.Files {
		if !f.Suggested && !f.Kept() {
			out = append(out, f)
		}
	}
	return out
}

// DupVersion is one version row of a uniform season.
type DupVersion struct {
	Key          string
	QualityLabel string
	Resolution   string
	MediaSource  string
	HDR          string
	OriginLabel  string
	Episodes     []int
	Bytes        int64
	Suggested    bool
}

// DupSeason groups the units of one season in one bucket.
type DupSeason struct {
	SeasonNumber int
	Bucket       Bucket
	Uniform      bool
	Versions     []DupVersion
	Units        []*DupUnit
}

// Extras flattens the removable files of every unit in the season.
func (s *DupSeason) Extras() []*DupFile {
	var out []*DupFile
	for _, u := range s.Units {
		out = append(out, u.Extras()...)
	}
	return out
}

// DupItem is one media item with its duplicate seasons.
type DupItem struct {
	Library DupLibraryRef
	Item    DupItemRef
	Seasons []*DupSeason
}

// DupLibraryRef is the library a duplicate item belongs to.
type DupLibraryRef struct {
	ID   int64
	Name string
}

// DupItemRef is the media item a duplicate item points at.
type DupItemRef struct {
	ID         int64
	Kind       string
	Title      string
	Year       *int64
	PosterPath string
	PosterFile string
}

// BucketStats is the count for one bucket.
type BucketStats struct {
	Units int
	Files int
	Bytes int64
}

// DuplicateReport is one detection pass.
type DuplicateReport struct {
	Identical      BucketStats
	Versions       BucketStats
	UpgradingUnits int
	KeepOldItems   int
	TotalItems     int
	Items          []DupItem
}

// DuplicateDetectOptions narrows one detection pass.
type DuplicateDetectOptions struct {
	LibraryID     *int64
	MediaItemID   *int64
	SeasonNumber  *int
	EpisodeNumber *int
}

// DuplicateProgress reports one detection phase.
type DuplicateProgress func(phase, messageKey string, params map[string]any, current, total int)

// lesserName reports whether the file name is the one that yields the standard
// name: an organizer "version suffix" or a copy suffix. Only the spelling
// counts, never whether the name mentions a source.
func lesserName(path string) bool {
	stem := strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	return versionSuffix.MatchString(stem) || copySuffix.MatchString(stem)
}

// qualityLabelOf is the version signature's quality part: "resolution source",
// with HDR appended because HDR and SDR are different versions.
func qualityLabelOf(row DupFileRow) string {
	parts := make([]string, 0, 2)
	for _, part := range []string{row.Resolution, row.MediaSource} {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	label := strings.Join(parts, " ")
	if label == "" {
		label = i18n.T("zh-Hans", "library.recycle.unknownSpec", nil)
	}
	if strings.TrimSpace(row.HDR) != "" {
		return label + " " + row.HDR
	}
	return label
}

// originOf prefers the stored origin snapshot and falls back to a coarse label
// derived from the ledger's source column.
func originOf(row DupFileRow) map[string]any {
	if len(row.Origin) > 0 {
		return row.Origin
	}
	kind := "watch_import"
	labelKey := "library.origin.legacyWatch"
	detail := any(nil)
	switch {
	case row.Source == "scanned":
		kind = "scan"
		labelKey = "library.origin.scan"
	case row.SiteID != "" || row.TorrentID != "":
		labelKey = "library.origin.manualOrWatch"
		detail = row.SiteID
	}
	label := i18n.T("zh-Hans", labelKey, nil)
	return map[string]any{
		"kind": kind, "label": label, "label_key": labelKey, "label_params": map[string]any{}, "detail": detail,
	}
}

// originPriority reads the kind out of the origin snapshot.
func originPriority(origin map[string]any) int {
	kind, _ := origin["kind"].(string)
	return originPriorities[kind]
}

// sameContent decides whether two ledger rows hold the same bytes: the same
// inode, or the same non-zero size with both durations present and within the
// tolerance.
func sameContent(a, b DupFileRow, inodes map[int64]*inodeKey) bool {
	if ia, ib := inodes[a.ID], inodes[b.ID]; ia != nil && ib != nil && *ia == *ib {
		return true
	}
	if a.SizeBytes != b.SizeBytes || a.SizeBytes == 0 {
		return false
	}
	if a.DurationSeconds == nil || b.DurationSeconds == nil {
		return false
	}
	diff := *a.DurationSeconds - *b.DurationSeconds
	if diff < 0 {
		diff = -diff
	}
	return diff <= durationTolerance
}

// inodeKey is a (device, inode) pair.
type inodeKey struct {
	Dev uint64
	Ino uint64
}

// bucketOf classifies a unit: every pair identical means "identical".
func bucketOf(rows []DupFileRow, inodes map[int64]*inodeKey) Bucket {
	for i := range rows {
		for j := i + 1; j < len(rows); j++ {
			if !sameContent(rows[i], rows[j], inodes) {
				return BucketVersions
			}
		}
	}
	return BucketIdentical
}

// statMany stats each path once and keeps its device/inode pair.
func statMany(paths []string) map[string]*inodeKey {
	out := make(map[string]*inodeKey, len(paths))
	for _, path := range paths {
		out[path] = statInode(path)
	}
	return out
}

// rankFiles orders the files of a unit, best first: ladder vector, measured
// bit rate, origin traceability, standard name, then id.
func rankFiles(files []*DupFile, vectors map[int64][]int) []*DupFile {
	ordered := append([]*DupFile{}, files...)
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i], ordered[j]
		if cmp := compareIntVectors(vectors[a.Row.ID], vectors[b.Row.ID]); cmp != 0 {
			return cmp > 0
		}
		abit, bbit := int64(0), int64(0)
		if a.Row.BitRate != nil {
			abit = *a.Row.BitRate
		}
		if b.Row.BitRate != nil {
			bbit = *b.Row.BitRate
		}
		if abit != bbit {
			return abit > bbit
		}
		if ap, bp := originPriority(a.Origin), originPriority(b.Origin); ap != bp {
			return ap > bp
		}
		if an, bn := !lesserName(a.Row.FilePath), !lesserName(b.Row.FilePath); an != bn {
			return an
		}
		return a.Row.ID > b.Row.ID
	})
	return ordered
}

// suggest marks the copy to keep and explains why.
func suggest(files []*DupFile, spec RuleSpec) {
	raw := make(map[int64][]*int, len(files))
	for _, f := range files {
		raw[f.Row.ID] = ladderVector(ladderInput{
			Resolution:  f.Row.Resolution,
			MediaSource: f.Row.MediaSource,
			HDR:         f.Row.HDR,
			VideoCodec:  f.Row.VideoCodec,
		}, spec)
	}
	vectors, partial := usableVectors(raw)
	ordered := rankFiles(files, vectors)
	best := ordered[0]
	bestVector := vectors[best.Row.ID]

	verdicts := make([]int, 0, len(ordered)-1)
	tied := make([]*DupFile, 0, len(ordered)-1)
	for _, other := range ordered[1:] {
		verdict := compareIntVectors(bestVector, vectors[other.Row.ID])
		verdicts = append(verdicts, verdict)
		if verdict == 0 {
			tied = append(tied, other)
		}
	}
	basis := basisFallback
	switch {
	case allOne(verdicts):
		basis = basisLadder
	case allBitRateAbove(best, tied):
		basis = basisBitrate
	case allOriginAbove(best, tied):
		basis = basisOrigin
	case !lesserName(best.Row.FilePath) && allLesserNamed(tied):
		basis = basisNaming
	}

	key := "library.duplicates.reason." + basis
	if partial {
		key = "library.duplicates.reasonPartial." + basis
	}
	reason := i18n.T("zh-Hans", key, nil)
	for _, f := range files {
		if f == best {
			f.Suggested = true
			f.SuggestReason = &reason
			f.SuggestBasis = basis
			f.SuggestPartial = partial
			continue
		}
		f.Suggested = false
		f.SuggestReason = nil
		f.SuggestBasis = ""
		f.SuggestPartial = false
	}
}

func allOne(verdicts []int) bool {
	for _, v := range verdicts {
		if v != 1 {
			return false
		}
	}
	return true
}

func bitRateOf(f *DupFile) int64 {
	if f.Row.BitRate == nil {
		return 0
	}
	return *f.Row.BitRate
}

func allBitRateAbove(best *DupFile, others []*DupFile) bool {
	for _, o := range others {
		if bitRateOf(best) <= bitRateOf(o) {
			return false
		}
	}
	return true
}

func allOriginAbove(best *DupFile, others []*DupFile) bool {
	for _, o := range others {
		if originPriority(best.Origin) <= originPriority(o.Origin) {
			return false
		}
	}
	return true
}

func allLesserNamed(others []*DupFile) bool {
	for _, o := range others {
		if !lesserName(o.Row.FilePath) {
			return false
		}
	}
	return true
}

// foldSeasons folds units into season blocks. A season whose episodes share the
// same set of version signatures (each covering at least half of the repeated
// episodes) is "uniform" and gets version rows; movies never are.
func foldSeasons(units []*DupUnit, isTV bool) []*DupSeason {
	type seasonKey struct {
		season int
		bucket Bucket
	}
	byKey := map[seasonKey][]*DupUnit{}
	order := make([]seasonKey, 0, len(units))
	for _, u := range units {
		key := seasonKey{u.SeasonNumber, u.Bucket}
		if _, seen := byKey[key]; !seen {
			order = append(order, key)
		}
		byKey[key] = append(byKey[key], u)
	}
	sort.SliceStable(order, func(i, j int) bool {
		if order[i].season != order[j].season {
			return order[i].season < order[j].season
		}
		return order[i].bucket < order[j].bucket
	})
	seasons := make([]*DupSeason, 0, len(order))
	for _, key := range order {
		members := byKey[key]
		sort.SliceStable(members, func(i, j int) bool {
			return members[i].EpisodeNumber < members[j].EpisodeNumber
		})
		season := &DupSeason{SeasonNumber: key.season, Bucket: key.bucket, Units: members}
		if isTV && len(members) >= 2 {
			type pair struct {
				unit *DupUnit
				file *DupFile
			}
			groups := map[string][]pair{}
			groupOrder := make([]string, 0, len(members))
			for _, u := range members {
				for _, f := range u.Files {
					if f.Kept() {
						continue
					}
					if _, seen := groups[f.VersionKey]; !seen {
						groupOrder = append(groupOrder, f.VersionKey)
					}
					groups[f.VersionKey] = append(groups[f.VersionKey], pair{u, f})
				}
			}
			uniform := len(groups) >= 2
			if uniform {
				for _, pairs := range groups {
					episodes := map[int]bool{}
					for _, p := range pairs {
						episodes[p.unit.EpisodeNumber] = true
					}
					if len(episodes)*2 < len(members) {
						uniform = false
						break
					}
				}
			}
			if uniform {
				season.Uniform = true
				bestKey := groupOrder[0]
				bestCount := -1
				for _, k := range groupOrder {
					count := 0
					for _, p := range groups[k] {
						if p.file.Suggested {
							count++
						}
					}
					if count > bestCount {
						bestCount = count
						bestKey = k
					}
				}
				for _, k := range groupOrder {
					pairs := groups[k]
					sample := pairs[0].file
					episodes := map[int]bool{}
					var total int64
					for _, p := range pairs {
						episodes[p.unit.EpisodeNumber] = true
						total += p.file.Row.SizeBytes
					}
					episodeList := make([]int, 0, len(episodes))
					for ep := range episodes {
						episodeList = append(episodeList, ep)
					}
					sort.Ints(episodeList)
					originLabel, _ := sample.Origin["label"].(string)
					season.Versions = append(season.Versions, DupVersion{
						Key:          k,
						QualityLabel: sample.QualityLabel,
						Resolution:   sample.Row.Resolution,
						MediaSource:  sample.Row.MediaSource,
						HDR:          sample.Row.HDR,
						OriginLabel:  originLabel,
						Episodes:     episodeList,
						Bytes:        total,
						Suggested:    k == bestKey,
					})
				}
				sort.SliceStable(season.Versions, func(i, j int) bool {
					a, b := season.Versions[i], season.Versions[j]
					if a.Suggested != b.Suggested {
						return a.Suggested
					}
					return a.QualityLabel < b.QualityLabel
				})
			}
		}
		seasons = append(seasons, season)
	}
	return seasons
}

// unparsedTVEpisode reports a show row whose episode number was never parsed.
// episode 0 means "no episode number", not "episode zero", so grouping by it
// would treat a whole season as versions of one episode.
func unparsedTVEpisode(kind string, episodeNumber int) bool {
	return kind == "tv" && episodeNumber == 0
}

// DetectDuplicates runs one detection pass over the narrowed scope.
func (s *Service) DetectDuplicates(ctx context.Context, opts DuplicateDetectOptions, progress DuplicateProgress) (*DuplicateReport, error) {
	unitKeys, err := s.duplicateUnitKeys(ctx, opts)
	if err != nil {
		return nil, err
	}
	report := &DuplicateReport{}
	if len(unitKeys) == 0 {
		return report, nil
	}
	itemIDs := make([]int64, 0, len(unitKeys))
	seenItem := map[int64]bool{}
	for key := range unitKeys {
		if !seenItem[key.itemID] {
			seenItem[key.itemID] = true
			itemIDs = append(itemIDs, key.itemID)
		}
	}
	tick(progress, "units", "library.duplicateScan.units", map[string]any{"count": len(unitKeys)}, 0, 0)

	rows, err := s.duplicateCandidateRows(ctx, opts, itemIDs)
	if err != nil {
		return nil, err
	}
	byUnit := map[unitKey][]DupFileRow{}
	for _, row := range rows {
		key := unitKey{row.MediaItemID, row.SeasonNumber, row.EpisodeNumber}
		if _, wanted := unitKeys[key]; wanted {
			byUnit[key] = append(byUnit[key], row)
		}
	}

	specs, err := s.duplicateRuleSpecs(ctx, itemIDs)
	if err != nil {
		return nil, err
	}
	keepOldItems := map[int64]bool{}
	for itemID, spec := range specs {
		if spec.KeepOld {
			keepOldItems[itemID] = true
		}
	}
	report.KeepOldItems = len(keepOldItems)
	inFlight := s.duplicateInFlightUnits(ctx, itemIDs)

	listed := map[unitKey][]DupFileRow{}
	for key, unitRows := range byUnit {
		if keepOldItems[key.itemID] {
			continue
		}
		if inFlight[key] || (key.season == 0 && key.episode == 0 && inFlight[unitKey{key.itemID, 0, 0}]) {
			report.UpgradingUnits++
			continue
		}
		if allKept(unitRows) {
			continue
		}
		sort.SliceStable(unitRows, func(i, j int) bool { return unitRows[i].ID < unitRows[j].ID })
		listed[key] = unitRows
	}
	if len(listed) == 0 {
		return report, nil
	}

	flat := make([]DupFileRow, 0, len(listed)*2)
	for _, unitRows := range listed {
		flat = append(flat, unitRows...)
	}
	paths := make([]string, 0, len(flat))
	for _, row := range flat {
		paths = append(paths, row.FilePath)
	}
	stats := map[string]*inodeKey{}
	for start := 0; start < len(paths); start += 200 {
		end := start + 200
		if end > len(paths) {
			end = len(paths)
		}
		for path, key := range statMany(paths[start:end]) {
			stats[path] = key
		}
		tick(progress, "fingerprint", "library.duplicateScan.fingerprint", nil, len(stats), len(paths))
	}
	inodes := make(map[int64]*inodeKey, len(flat))
	for _, row := range flat {
		inodes[row.ID] = stats[row.FilePath]
	}

	unitsByItem := map[int64][]*DupUnit{}
	for key, unitRows := range listed {
		files := make([]*DupFile, 0, len(unitRows))
		for _, row := range unitRows {
			origin := originOf(row)
			label := qualityLabelOf(row)
			originLabel, _ := origin["label"].(string)
			files = append(files, &DupFile{
				Row:          row,
				QualityLabel: label,
				Origin:       origin,
				VersionKey:   label + "|" + originLabel,
			})
		}
		spec := specs[key.itemID]
		suggest(files, spec)
		unitsByItem[key.itemID] = append(unitsByItem[key.itemID], &DupUnit{
			SeasonNumber:  key.season,
			EpisodeNumber: key.episode,
			Bucket:        bucketOf(unitRows, inodes),
			Files:         files,
		})
	}
	tick(progress, "suggest", "library.duplicateScan.suggest", nil, len(unitsByItem), len(listed))

	itemRefs, err := s.duplicateItemRefs(ctx, unitsByItem)
	if err != nil {
		return nil, err
	}
	libIDs := make([]int64, 0, len(flat))
	seenLib := map[int64]bool{}
	for _, row := range flat {
		if !seenLib[row.LibraryID] {
			seenLib[row.LibraryID] = true
			libIDs = append(libIDs, row.LibraryID)
		}
	}
	libs, err := s.duplicateLibraryRefs(ctx, libIDs)
	if err != nil {
		return nil, err
	}
	for itemID, units := range unitsByItem {
		item, ok := itemRefs[itemID]
		if !ok {
			continue
		}
		seasons := foldSeasons(units, item.Kind == "tv")
		library, ok := libs[units[0].Files[0].Row.LibraryID]
		if !ok {
			continue
		}
		report.Items = append(report.Items, DupItem{Library: library, Item: item, Seasons: seasons})
		for _, season := range seasons {
			stats := &report.Versions
			if season.Bucket == BucketIdentical {
				stats = &report.Identical
			}
			stats.Units += len(season.Units)
			extras := season.Extras()
			stats.Files += len(extras)
			for _, f := range extras {
				stats.Bytes += f.Row.SizeBytes
			}
		}
	}
	sort.SliceStable(report.Items, func(i, j int) bool {
		a, b := report.Items[i], report.Items[j]
		if a.Library.Name != b.Library.Name {
			return a.Library.Name < b.Library.Name
		}
		if a.Item.Title != b.Item.Title {
			return a.Item.Title < b.Item.Title
		}
		return a.Item.ID < b.Item.ID
	})
	report.TotalItems = len(report.Items)
	return report, nil
}

// unitKey identifies one multi-file unit.
type unitKey struct {
	itemID  int64
	season  int
	episode int
}

func allKept(rows []DupFileRow) bool {
	for _, row := range rows {
		if row.KeptAt == nil {
			return false
		}
	}
	return true
}

func tick(progress DuplicateProgress, phase, messageKey string, params map[string]any, current, total int) {
	if progress == nil {
		return
	}
	progress(phase, messageKey, params, current, total)
}

// duplicateUnitKeys finds the multi-file units in scope: in-place rows with an
// identity, at least two per (item, season, episode), excluding show rows whose
// episode number never parsed.
func (s *Service) duplicateUnitKeys(ctx context.Context, opts DuplicateDetectOptions) (map[unitKey]bool, error) {
	query := `
SELECT f.media_item_id, f.season_number, f.episode_number
FROM library_file f
JOIN media_item i ON i.id = f.media_item_id
WHERE f.state = 'in_place' AND f.media_item_id IS NOT NULL
  AND f.unidentified_code IS NULL AND f.ignored_at IS NULL
  AND (i.kind <> 'tv' OR f.episode_number <> 0)`
	args := []any{}
	query, args = narrowDuplicateScope(query, args, opts)
	query += ` GROUP BY f.media_item_id, f.season_number, f.episode_number HAVING COUNT(f.id) >= 2`
	rows, err := s.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[unitKey]bool{}
	for rows.Next() {
		var key unitKey
		if err := rows.Scan(&key.itemID, &key.season, &key.episode); err != nil {
			return nil, err
		}
		out[key] = true
	}
	return out, rows.Err()
}

func narrowDuplicateScope(query string, args []any, opts DuplicateDetectOptions) (string, []any) {
	if opts.LibraryID != nil {
		query += ` AND f.library_id = ?`
		args = append(args, *opts.LibraryID)
	}
	if opts.MediaItemID != nil {
		query += ` AND f.media_item_id = ?`
		args = append(args, *opts.MediaItemID)
	}
	if opts.SeasonNumber != nil {
		query += ` AND f.season_number = ?`
		args = append(args, *opts.SeasonNumber)
	}
	if opts.EpisodeNumber != nil {
		query += ` AND f.episode_number = ?`
		args = append(args, *opts.EpisodeNumber)
	}
	return query, args
}

// duplicateCandidateRows loads every candidate row of the given items.
func (s *Service) duplicateCandidateRows(ctx context.Context, opts DuplicateDetectOptions, itemIDs []int64) ([]DupFileRow, error) {
	placeholders := make([]string, len(itemIDs))
	args := make([]any, 0, len(itemIDs))
	for i, id := range itemIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	query := `
SELECT f.id, f.library_id, f.media_item_id, f.season_number, f.episode_number, f.file_path,
       f.size_bytes, f.duration_seconds, f.bit_rate, f.resolution, f.media_source, f.hdr,
       f.video_codec, f.audio_streams, f.origin, f.source, f.site_id, f.torrent_id, f.kept_at
FROM library_file f
WHERE f.state = 'in_place' AND f.media_item_id IN (` + strings.Join(placeholders, ",") + `)
  AND f.unidentified_code IS NULL AND f.ignored_at IS NULL`
	if opts.LibraryID != nil {
		query += ` AND f.library_id = ?`
		args = append(args, *opts.LibraryID)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []DupFileRow
	for rows.Next() {
		var row DupFileRow
		var duration, bitRate sql.NullInt64
		var resolution, mediaSource, hdr, videoCodec, originRaw, source, siteID, torrentID, keptAt sql.NullString
		var audioRaw sql.NullString
		if err := rows.Scan(&row.ID, &row.LibraryID, &row.MediaItemID, &row.SeasonNumber, &row.EpisodeNumber,
			&row.FilePath, &row.SizeBytes, &duration, &bitRate, &resolution, &mediaSource, &hdr,
			&videoCodec, &audioRaw, &originRaw, &source, &siteID, &torrentID, &keptAt); err != nil {
			return nil, err
		}
		if duration.Valid {
			v := duration.Int64
			row.DurationSeconds = &v
		}
		if bitRate.Valid {
			v := bitRate.Int64
			row.BitRate = &v
		}
		row.Resolution = resolution.String
		row.MediaSource = mediaSource.String
		row.HDR = hdr.String
		row.VideoCodec = videoCodec.String
		row.Source = source.String
		row.SiteID = siteID.String
		row.TorrentID = torrentID.String
		row.KeptAt = nullStrPtr(keptAt)
		if audioRaw.Valid && strings.TrimSpace(audioRaw.String) != "" {
			var streams []any
			if json.Unmarshal([]byte(audioRaw.String), &streams) == nil {
				row.AudioStreams = streams
			}
		}
		if originRaw.Valid && strings.TrimSpace(originRaw.String) != "" && originRaw.String != "null" {
			var origin map[string]any
			if json.Unmarshal([]byte(originRaw.String), &origin) == nil {
				row.Origin = origin
			}
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// duplicateRuleSpecs loads the rule set of every subscribed item.
func (s *Service) duplicateRuleSpecs(ctx context.Context, itemIDs []int64) (map[int64]RuleSpec, error) {
	out := map[int64]RuleSpec{}
	if len(itemIDs) == 0 {
		return out, nil
	}
	placeholders := make([]string, len(itemIDs))
	args := make([]any, 0, len(itemIDs))
	for i, id := range itemIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT s.media_item_id, r.spec
FROM subscription s
JOIN rule_set r ON r.id = s.rule_set_id
WHERE s.media_item_id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var itemID int64
		var spec string
		if err := rows.Scan(&itemID, &spec); err != nil {
			return nil, err
		}
		out[itemID] = parseRuleSpec(spec)
	}
	return out, rows.Err()
}

// duplicateInFlightUnits returns the units with an upgrade download in flight.
// Go has no download pipeline yet, so there are never any: no unit is held back
// for an upgrade. Documented as a divergence from Python.
func (s *Service) duplicateInFlightUnits(_ context.Context, _ []int64) map[unitKey]bool {
	return map[unitKey]bool{}
}

// duplicateItemRefs loads the media item rows (with their local poster asset).
func (s *Service) duplicateItemRefs(ctx context.Context, unitsByItem map[int64][]*DupUnit) (map[int64]DupItemRef, error) {
	out := map[int64]DupItemRef{}
	if len(unitsByItem) == 0 {
		return out, nil
	}
	placeholders := make([]string, 0, len(unitsByItem))
	args := make([]any, 0, len(unitsByItem))
	for id := range unitsByItem {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT mi.id, mi.kind, mi.title, mi.year, mi.poster_path, COALESCE(mm.poster_file, '')
FROM media_item mi
LEFT JOIN media_metadata mm ON mm.media_item_id = mi.id
WHERE mi.id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ref DupItemRef
		var year sql.NullInt64
		var posterPath, posterFile sql.NullString
		if err := rows.Scan(&ref.ID, &ref.Kind, &ref.Title, &year, &posterPath, &posterFile); err != nil {
			return nil, err
		}
		if year.Valid {
			v := year.Int64
			ref.Year = &v
		}
		ref.PosterPath = posterPath.String
		ref.PosterFile = posterFile.String
		out[ref.ID] = ref
	}
	return out, rows.Err()
}

// duplicateLibraryRefs loads library names by id.
func (s *Service) duplicateLibraryRefs(ctx context.Context, ids []int64) (map[int64]DupLibraryRef, error) {
	out := map[int64]DupLibraryRef{}
	if len(ids) == 0 {
		return out, nil
	}
	placeholders := make([]string, 0, len(ids))
	args := make([]any, 0, len(ids))
	for _, id := range ids {
		placeholders = append(placeholders, "?")
		args = append(args, id)
	}
	rows, err := s.DB.SQL.QueryContext(ctx,
		`SELECT id, name FROM library WHERE id IN (`+strings.Join(placeholders, ",")+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var ref DupLibraryRef
		if err := rows.Scan(&ref.ID, &ref.Name); err != nil {
			return nil, err
		}
		out[ref.ID] = ref
	}
	return out, rows.Err()
}

// statInode stats one path and returns its device/inode pair, nil when the
// stat fails (a missing file simply has no fingerprint).
func statInode(path string) *inodeKey {
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	return inodeOf(info)
}
