package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Chapter image extraction mirrors src/movieclaw_api/services/library/chapters.py.
const (
	ChapterJobType     = "library.chapter_images"
	ItemChapterJobType = "media.chapter_images"

	chapterStillWidth      = 960
	chapterJPEGQuality     = "4"
	chapterFFmpegTimeout   = 60 * time.Second
	chapterFileBudget      = 300 * time.Second
	chapterMaxStills       = 48
	chapterMinAvgGapMs     = 1000
	chapterFirstOffsetSecs = 15.0
)

var (
	chapterSynthTable = []struct {
		limit int
		count int
	}{
		{90, 0},
		{10 * 60, 3},
		{40 * 60, 6},
		{90 * 60, 8},
		{180 * 60, 10},
	}
	chapterShowInfoPts = regexp.MustCompile(`pts_time:\s*([0-9]+(?:\.[0-9]+)?)`)
)

const chapterTonemapFilter = "tonemapx=tonemap=bt2390:desat=0:p=bt709:t=bt709:m=bt709:format=yuv420p"
const chapterTonemapFilterIgnoringDV = chapterTonemapFilter + ":apply_dovi=0"

// Chapter is one effective chapter for a file.
type Chapter struct {
	Index     int
	StartMs   int64
	EndMs     *int64
	Title     *string
	Synthetic bool
}

// ChapterImage is one chapter_images entry: either a generated still or a
// failure tombstone.
type ChapterImage struct {
	StartMs int64  `json:"start_ms"`
	FrameMs *int64 `json:"frame_ms,omitempty"`
	Image   string `json:"image,omitempty"`
	Failed  bool   `json:"failed,omitempty"`
}

// ChapterFileRow holds the ledger fields needed to plan and extract stills.
type ChapterFileRow struct {
	ID              int64
	LibraryID       int64
	MediaItemID     *int64
	FilePath        string
	State           string
	Container       *string
	DurationSeconds *int
	HDR             *string
	Chapters        *string
	ChapterImages   *string
}

// ChapterJobView is the library chapter job projection.
type ChapterJobView struct {
	JobID     string   `json:"job_id"`
	Status    string   `json:"status"`
	Processed int      `json:"processed"`
	Total     int      `json:"total"`
	Failed    int      `json:"failed"`
	Percent   *float64 `json:"percent"`
	Stopping  bool     `json:"stopping"`
}

// ChaptersPresent reports whether a raw chapters column was probed (JSON null
// is treated like SQL NULL).
func ChaptersPresent(raw *string) bool {
	if raw == nil {
		return false
	}
	text := strings.TrimSpace(*raw)
	return text != "" && text != "null"
}

func chapterImagesPresent(raw *string) bool {
	return ChaptersPresent(raw)
}

func chapterInt(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n, true
		}
		if f, err := x.Float64(); err == nil {
			return int64(f), true
		}
	case float64:
		return int64(x), true
	case int:
		return int64(x), true
	case int64:
		return x, true
	case string:
		s := strings.TrimSpace(x)
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}

func parseChapterRows(raw *string) []map[string]any {
	if !ChaptersPresent(raw) {
		return nil
	}
	var rows []map[string]any
	dec := json.NewDecoder(strings.NewReader(*raw))
	dec.UseNumber()
	if err := dec.Decode(&rows); err != nil {
		return nil
	}
	return rows
}

// SynthCount returns the number of synthetic chapters for a duration.
func SynthCount(durationSeconds *int) int {
	if durationSeconds == nil || *durationSeconds <= 0 {
		return 0
	}
	d := *durationSeconds
	for _, row := range chapterSynthTable {
		if d < row.limit {
			return row.count
		}
	}
	return 12
}

// SynthesizeChapters splits a duration into evenly spaced synthetic chapters.
func SynthesizeChapters(durationSeconds *int) []Chapter {
	count := SynthCount(durationSeconds)
	if count == 0 || durationSeconds == nil {
		return []Chapter{}
	}
	totalMs := int64(*durationSeconds) * 1000
	starts := make([]int64, count)
	for i := 0; i < count; i++ {
		starts[i] = int64(float64(totalMs) * (0.06 + 0.88*float64(i)/float64(count-1)))
	}
	out := make([]Chapter, 0, count)
	for i, start := range starts {
		var end int64
		if i+1 < count {
			end = starts[i+1]
		} else {
			end = totalMs
		}
		out = append(out, Chapter{Index: i, StartMs: start, EndMs: &end, Synthetic: true})
	}
	return out
}

// EffectiveChapters returns embedded chapters when at least two are usable,
// otherwise synthetic chapters based on the duration.
func EffectiveChapters(embeddedRaw *string, durationSeconds *int) []Chapter {
	type row struct {
		start int64
		raw   map[string]any
	}
	rows := make([]row, 0)
	for _, c := range parseChapterRows(embeddedRaw) {
		rawStart, ok := c["start_ms"]
		if !ok {
			continue
		}
		start, ok := chapterInt(rawStart)
		if !ok {
			continue
		}
		if durationSeconds != nil && *durationSeconds != 0 && start >= int64(*durationSeconds)*1000 {
			continue
		}
		rows = append(rows, row{start: start, raw: c})
	}
	if len(rows) < 2 {
		return SynthesizeChapters(durationSeconds)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].start < rows[j].start })
	var totalMs *int64
	if durationSeconds != nil && *durationSeconds != 0 {
		v := int64(*durationSeconds) * 1000
		totalMs = &v
	}
	out := make([]Chapter, 0, len(rows))
	for i, r := range rows {
		var end *int64
		if i+1 < len(rows) {
			e := rows[i+1].start
			end = &e
		} else {
			if v, ok := r.raw["end_ms"]; ok && v != nil {
				if e, ok := chapterInt(v); ok {
					end = &e
				}
			}
			if end == nil && totalMs != nil {
				v := *totalMs
				end = &v
			}
		}
		var title *string
		if s, ok := r.raw["title"].(string); ok && s != "" {
			title = &s
		}
		out = append(out, Chapter{
			Index: i, StartMs: r.start, EndMs: end, Title: title, Synthetic: false,
		})
	}
	return out
}

// ChapterImageMap returns only entries with a real image, keyed by start_ms.
func ChapterImageMap(raw *string) map[int64]ChapterImage {
	out := map[int64]ChapterImage{}
	for _, entry := range parseChapterImages(raw) {
		if entry.Image != "" {
			out[entry.StartMs] = entry
		}
	}
	return out
}

func parseChapterImages(raw *string) []ChapterImage {
	if !chapterImagesPresent(raw) {
		return nil
	}
	var arr []map[string]any
	dec := json.NewDecoder(strings.NewReader(*raw))
	dec.UseNumber()
	if err := dec.Decode(&arr); err != nil {
		return nil
	}
	out := make([]ChapterImage, 0, len(arr))
	for _, m := range arr {
		rawStart, ok := m["start_ms"]
		if !ok {
			continue
		}
		start, ok := chapterInt(rawStart)
		if !ok {
			continue
		}
		entry := ChapterImage{StartMs: start}
		if image, ok := m["image"].(string); ok {
			entry.Image = image
		}
		if frameRaw, ok := m["frame_ms"]; ok && frameRaw != nil {
			if frame, ok := chapterInt(frameRaw); ok {
				entry.FrameMs = &frame
			}
		}
		if failed, ok := m["failed"].(bool); ok {
			entry.Failed = failed
		}
		out = append(out, entry)
	}
	return out
}

func previousChapterImages(raw *string) map[int64]ChapterImage {
	out := map[int64]ChapterImage{}
	for _, entry := range parseChapterImages(raw) {
		out[entry.StartMs] = entry
	}
	return out
}

// ChapterImageRelPath is the path under data/metadata/images.
func ChapterImageRelPath(mediaItemID, fileID, startMs int64) string {
	return fmt.Sprintf("%d/chapters/%d/%010d.jpg", mediaItemID, fileID, startMs)
}

// StillsEligible reports whether a ledger row is a local playable file whose
// chapters can be captured.
func StillsEligible(row ChapterFileRow) bool {
	if row.State != "in_place" {
		return false
	}
	switch derefString(row.Container) {
	case "bluray", "dvd", "iso":
		return false
	}
	return !strings.HasSuffix(strings.ToLower(row.FilePath), ".strm")
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// StillPlan returns the chapters that should get stills and an optional skip
// reason shared by extraction and completeness checks.
func StillPlan(chapters []Chapter, durationSeconds *int) ([]Chapter, string) {
	if len(chapters) == 0 {
		return []Chapter{}, ""
	}
	if len(chapters) > chapterMaxStills {
		return []Chapter{}, fmt.Sprintf("有效章节 %d 个，超过 %d 张上限", len(chapters), chapterMaxStills)
	}
	if len(chapters) >= 2 {
		var sum int64
		for i := 0; i+1 < len(chapters); i++ {
			sum += chapters[i+1].StartMs - chapters[i].StartMs
		}
		if float64(sum)/float64(len(chapters)-1) < chapterMinAvgGapMs {
			return []Chapter{}, "章节平均间隔不足 1 秒"
		}
	}
	if durationSeconds == nil || *durationSeconds == 0 {
		out := make([]Chapter, len(chapters))
		copy(out, chapters)
		return out, ""
	}
	totalMs := int64(*durationSeconds) * 1000
	out := make([]Chapter, 0, len(chapters))
	for _, c := range chapters {
		if c.StartMs < totalMs {
			out = append(out, c)
		}
	}
	return out, ""
}

func imageDirNames(dir string) map[string]bool {
	out := map[string]bool{}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, entry := range entries {
		out[entry.Name()] = true
	}
	return out
}

// StillsComplete reports whether every planned chapter has a still on disk or
// a failure tombstone.
func StillsComplete(row ChapterFileRow, assetsRoot string) bool {
	if !ChaptersPresent(row.Chapters) || !chapterImagesPresent(row.ChapterImages) {
		return false
	}
	if row.ID == 0 || row.MediaItemID == nil {
		return true
	}
	planned, _ := StillPlan(EffectiveChapters(row.Chapters, row.DurationSeconds), row.DurationSeconds)
	if len(planned) == 0 {
		return true
	}
	images := ChapterImageMap(row.ChapterImages)
	failed := map[int64]bool{}
	for _, entry := range parseChapterImages(row.ChapterImages) {
		if entry.Failed {
			failed[entry.StartMs] = true
		}
	}
	for _, c := range planned {
		_, hasImage := images[c.StartMs]
		if !hasImage && !failed[c.StartMs] {
			return false
		}
	}
	names := imageDirNames(filepath.Join(assetsRoot, strconv.FormatInt(*row.MediaItemID, 10), "chapters", strconv.FormatInt(row.ID, 10)))
	for _, c := range planned {
		if failed[c.StartMs] {
			continue
		}
		entry := images[c.StartMs]
		if !names[filepath.Base(entry.Image)] {
			return false
		}
	}
	return true
}

// ItemNeedsStills reports whether any eligible file of an item is incomplete.
func ItemNeedsStills(rows []ChapterFileRow, assetsRoot string) bool {
	for _, row := range rows {
		if StillsEligible(row) && !StillsComplete(row, assetsRoot) {
			return true
		}
	}
	return false
}

// ItemNeedsStillsForItem is the database-backed form used by the item detail
// lazy trigger.
func (s *Service) ItemNeedsStillsForItem(ctx context.Context, mediaItemID int64) bool {
	rows, err := s.itemChapterRows(ctx, mediaItemID)
	if err != nil {
		return false
	}
	converted := make([]ChapterFileRow, 0, len(rows))
	for _, r := range rows {
		converted = append(converted, r.row)
	}
	return ItemNeedsStills(converted, s.AssetsRoot())
}

// --- probing and extraction ---

type videoColor struct {
	hdr              string
	dvProfile        *int
	dvBackwardCompat bool
}

func (c videoColor) dvIgnored() bool {
	return c.dvProfile != nil && c.hdr != "" && c.hdr != "Dolby Vision"
}

func (c videoColor) needsTonemap() bool {
	return c.hdr != ""
}

func (c videoColor) needsDVMetadata() bool {
	return c.dvProfile != nil && !c.dvBackwardCompat && !c.dvIgnored()
}

func probeChapters(ctx context.Context, path string) ([]map[string]any, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := procgroup.CommandContext(probeCtx, "ffprobe", "-v", "error", "-print_format", "json", "-show_chapters", path)
	out, err := procgroup.Output(cmd)
	if err != nil {
		return nil, false
	}
	var payload struct {
		Chapters []map[string]any `json:"chapters"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, false
	}
	return parseChapters(payload.Chapters), true
}

func probeVideoColor(ctx context.Context, path string) (videoColor, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := procgroup.CommandContext(probeCtx, "ffprobe", "-v", "error", "-print_format", "json",
		"-select_streams", "v:0", "-show_streams", path)
	out, err := procgroup.Output(cmd)
	if err != nil {
		return videoColor{}, false
	}
	var payload struct {
		Streams []map[string]any `json:"streams"`
	}
	if err := json.Unmarshal(out, &payload); err != nil || len(payload.Streams) == 0 {
		return videoColor{}, false
	}
	video := payload.Streams[0]
	color := videoColor{hdr: hdrLabel(video)}
	if profile, ok := dvInfo(video); ok {
		p := profile
		color.dvProfile = &p
		color.dvBackwardCompat = dvCompatible(video)
	}
	return color, true
}

func videoColorFor(ctx context.Context, path string, fallbackHDR *string) videoColor {
	if color, ok := probeVideoColor(ctx, path); ok {
		return color
	}
	return videoColor{hdr: derefString(fallbackHDR)}
}

func buildFilterChains(color videoColor, scale, thumbnail string, tail ...string) [][]string {
	base := []string{
		"bwdif=mode=send_frame:deint=interlaced",
		thumbnail,
		scale,
		"format=yuv420p",
	}
	base = append(base, tail...)
	if !color.needsTonemap() {
		return [][]string{base}
	}
	tonemap := chapterTonemapFilter
	if color.dvIgnored() {
		tonemap = chapterTonemapFilterIgnoringDV
	}
	tonemapped := []string{
		"bwdif=mode=send_frame:deint=interlaced",
		thumbnail,
		scale,
		tonemap,
	}
	tonemapped = append(tonemapped, tail...)
	if color.needsDVMetadata() {
		return [][]string{tonemapped}
	}
	return [][]string{tonemapped, base}
}

func chapterFilterChains(color videoColor) [][]string {
	return buildFilterChains(color, "scale='min(960,iw)':-2", "thumbnail=n=5", "showinfo")
}

// FilterChainsForVideo exposes the color-aware ffmpeg filter chains used by
// chapter stills so reels cover grabs share the same HDR / Dolby Vision rules.
func FilterChainsForVideo(ctx context.Context, path string, fallbackHDR *string, scale, thumbnail string, tail ...string) [][]string {
	return buildFilterChains(videoColorFor(ctx, path, fallbackHDR), scale, thumbnail, tail...)
}

// FilterChainsForHDR builds the same color-aware chains from a known HDR label
// without probing the source (used by disc clip generation).
func FilterChainsForHDR(hdr *string, scale, thumbnail string, tail ...string) [][]string {
	return buildFilterChains(videoColor{hdr: derefString(hdr)}, scale, thumbnail, tail...)
}

func grabChapterStill(ctx context.Context, video, dest string, seekSeconds float64, color videoColor) (int64, bool) {
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return 0, false
	}
	for _, chain := range chapterFilterChains(color) {
		runCtx, cancel := context.WithTimeout(ctx, chapterFFmpegTimeout)
		cmd := procgroup.CommandContext(runCtx, "ffmpeg", "-v", "info", "-y",
			"-skip_frame", "nokey", "-ss", fmt.Sprintf("%.3f", seekSeconds),
			"-i", video, "-an", "-sn", "-vf", strings.Join(chain, ","),
			"-frames:v", "1", "-q:v", chapterJPEGQuality, dest)
		var stderr strings.Builder
		cmd.Stderr = &stderr
		err := procgroup.Run(cmd)
		timedOut := runCtx.Err() == context.DeadlineExceeded
		cancel()
		if err != nil {
			_ = os.Remove(dest)
			if timedOut {
				return 0, false
			}
			continue
		}
		if info, statErr := os.Stat(dest); statErr != nil || info.IsDir() {
			continue
		}
		stderrText := stderr.String()
		offset := 0.0
		if matches := chapterShowInfoPts.FindAllStringSubmatch(stderrText, -1); len(matches) > 0 {
			if v, err := strconv.ParseFloat(matches[len(matches)-1][1], 64); err == nil && v > offset {
				offset = v
			}
		}
		return int64(math.Round((seekSeconds + offset) * 1000)), true
	}
	return 0, false
}

func deleteDeadChapterImages(imageDir string, keep map[string]bool) {
	entries, err := os.ReadDir(imageDir)
	if err != nil {
		return
	}
	remaining := 0
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasSuffix(strings.ToLower(name), ".jpg") && !keep[name] {
			_ = os.Remove(filepath.Join(imageDir, name))
			continue
		}
		remaining++
	}
	if remaining == 0 {
		_ = os.Remove(imageDir)
	}
}

// ExtractFileStills captures one still per planned chapter. The bool result is
// true when ffmpeg is unavailable and the caller should keep chapter_images NULL.
func ExtractFileStills(
	ctx context.Context,
	video string,
	mediaItemID, fileID int64,
	chapters []Chapter,
	durationSeconds *int,
	hdr *string,
	assetsRoot string,
	existing map[int64]ChapterImage,
	force bool,
) ([]ChapterImage, bool) {
	result := make([]ChapterImage, 0)
	imageDir := filepath.Join(assetsRoot, strconv.FormatInt(mediaItemID, 10), "chapters", strconv.FormatInt(fileID, 10))
	keep := map[string]bool{}
	planned, _ := StillPlan(chapters, durationSeconds)
	if len(planned) == 0 {
		deleteDeadChapterImages(imageDir, keep)
		return result, false
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return nil, true
	}
	color := videoColorFor(ctx, video, hdr)
	deadline := time.Now().Add(chapterFileBudget)
	for _, chapter := range planned {
		rel := ChapterImageRelPath(mediaItemID, fileID, chapter.StartMs)
		dest := filepath.Join(assetsRoot, filepath.FromSlash(rel))
		if previous, ok := existing[chapter.StartMs]; !force && ok {
			if previous.Failed {
				result = append(result, previous)
				continue
			}
			if previous.Image == rel {
				if info, err := os.Stat(dest); err == nil && !info.IsDir() {
					result = append(result, previous)
					keep[filepath.Base(dest)] = true
					continue
				}
			}
		}
		if time.Now().After(deadline) {
			break
		}
		seek := float64(chapter.StartMs) / 1000
		if chapter.StartMs == 0 {
			var d float64
			if durationSeconds != nil {
				d = float64(*durationSeconds)
			}
			seek = math.Min(chapterFirstOffsetSecs, d)
			if seek == 0 {
				if durationSeconds == nil {
					seek = chapterFirstOffsetSecs
				} else {
					seek = 0
				}
			}
		}
		frameMs, ok := grabChapterStill(ctx, video, dest, seek, color)
		if !ok {
			if info, err := os.Stat(video); err != nil || info.IsDir() {
				break
			}
			result = append(result, ChapterImage{StartMs: chapter.StartMs, Failed: true})
			continue
		}
		result = append(result, ChapterImage{StartMs: chapter.StartMs, FrameMs: &frameMs, Image: rel})
		keep[filepath.Base(dest)] = true
	}
	deleteDeadChapterImages(imageDir, keep)
	return result, false
}

// --- per-file and per-item refresh ---

// RefreshFileChapterImages probes missing chapters and writes chapter_images.
func (s *Service) RefreshFileChapterImages(ctx context.Context, row *ChapterFileRow, force bool) (bool, error) {
	if row == nil || row.ID == 0 || row.MediaItemID == nil || !StillsEligible(*row) {
		return false, nil
	}
	var enabled bool
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?`, row.LibraryID).Scan(&enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !enabled {
		return false, nil
	}
	assetsRoot := s.AssetsRoot()
	if !force && StillsComplete(*row, assetsRoot) {
		return false, nil
	}
	video := row.FilePath
	if info, err := os.Stat(video); err != nil || info.IsDir() {
		return false, nil
	}
	chaptersRaw := row.Chapters
	if !ChaptersPresent(chaptersRaw) {
		probed, ok := probeChapters(ctx, video)
		if !ok {
			return false, nil
		}
		raw, err := json.Marshal(probed)
		if err != nil {
			return false, err
		}
		text := string(raw)
		chaptersRaw = &text
	}
	chapters := EffectiveChapters(chaptersRaw, row.DurationSeconds)
	images, missingFFmpeg := ExtractFileStills(
		ctx, video, *row.MediaItemID, row.ID, chapters, row.DurationSeconds, row.HDR,
		assetsRoot, previousChapterImages(row.ChapterImages), force,
	)
	if missingFFmpeg {
		return false, nil
	}
	if images == nil {
		images = []ChapterImage{}
	}
	imagesRaw, err := json.Marshal(images)
	if err != nil {
		return false, err
	}
	now := settings.FormatDBTime(time.Now().UTC())
	if _, err := s.DB.SQL.ExecContext(ctx, `
UPDATE library_file SET chapters = ?, chapter_images = ?, updated_at = ? WHERE id = ?`,
		*chaptersRaw, string(imagesRaw), now, row.ID); err != nil {
		return false, err
	}
	row.Chapters = chaptersRaw
	imagesText := string(imagesRaw)
	row.ChapterImages = &imagesText
	return true, nil
}

type itemChapterRow struct {
	row     ChapterFileRow
	enabled bool
}

func (s *Service) itemChapterRows(ctx context.Context, mediaItemID int64) ([]itemChapterRow, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.id, lf.library_id, lf.media_item_id, lf.file_path, lf.state, lf.container,
       lf.duration_seconds, lf.hdr, lf.chapters, lf.chapter_images,
       COALESCE(l.extract_chapter_images, 0)
FROM library_file lf
JOIN library l ON l.id = lf.library_id
WHERE lf.media_item_id = ?
ORDER BY lf.season_number, lf.episode_number, lf.id`, mediaItemID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []itemChapterRow
	for rows.Next() {
		var r itemChapterRow
		var itemID, dur sql.NullInt64
		var container, hdr, chapters, chapterImages sql.NullString
		var enabled int
		if err := rows.Scan(&r.row.ID, &r.row.LibraryID, &itemID, &r.row.FilePath, &r.row.State,
			&container, &dur, &hdr, &chapters, &chapterImages, &enabled); err != nil {
			return nil, err
		}
		r.row.MediaItemID = nullInt64PtrLocal(itemID)
		r.row.Container = nullableStrPtrFromNull(container)
		r.row.DurationSeconds = nullIntPtrFromNull(dur)
		r.row.HDR = nullableStrPtrFromNull(hdr)
		r.row.Chapters = nullableStrPtrFromNull(chapters)
		r.row.ChapterImages = nullableStrPtrFromNull(chapterImages)
		r.enabled = enabled != 0
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Service) loadChapterRow(ctx context.Context, id int64) (*ChapterFileRow, error) {
	var r ChapterFileRow
	var itemID, dur sql.NullInt64
	var container, hdr, chapters, chapterImages sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id, library_id, media_item_id, file_path, state, container,
       duration_seconds, hdr, chapters, chapter_images
FROM library_file WHERE id = ?`, id).Scan(
		&r.ID, &r.LibraryID, &itemID, &r.FilePath, &r.State, &container,
		&dur, &hdr, &chapters, &chapterImages)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r.MediaItemID = nullInt64PtrLocal(itemID)
	r.Container = nullableStrPtrFromNull(container)
	r.DurationSeconds = nullIntPtrFromNull(dur)
	r.HDR = nullableStrPtrFromNull(hdr)
	r.Chapters = nullableStrPtrFromNull(chapters)
	r.ChapterImages = nullableStrPtrFromNull(chapterImages)
	return &r, nil
}

func nullInt64PtrLocal(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}

func nullableStrPtrFromNull(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}

func nullIntPtrFromNull(ni sql.NullInt64) *int {
	if !ni.Valid {
		return nil
	}
	v := int(ni.Int64)
	return &v
}

// RefreshChapterImagesForItem refreshes every eligible file of one item and
// cleans orphan chapter directories.
func (s *Service) RefreshChapterImagesForItem(ctx context.Context, mediaItemID int64, force bool) int {
	rows, err := s.itemChapterRows(ctx, mediaItemID)
	if err != nil {
		return 0
	}
	live := map[int64]bool{}
	for _, item := range rows {
		if item.row.ID != 0 {
			live[item.row.ID] = true
		}
	}
	done := 0
	for _, item := range rows {
		if !item.enabled {
			continue
		}
		row := item.row
		updated, err := s.RefreshFileChapterImages(ctx, &row, force)
		if err == nil && updated {
			done++
		}
	}
	s.CleanupItemOrphanDirs(mediaItemID, live, s.AssetsRoot())
	return done
}

// CleanupItemOrphanDirs removes chapter directories that no longer match any
// ledger row of the item.
func (s *Service) CleanupItemOrphanDirs(mediaItemID int64, liveFileIDs map[int64]bool, assetsRoot string) int {
	base := filepath.Join(assetsRoot, strconv.FormatInt(mediaItemID, 10), "chapters")
	entries, err := os.ReadDir(base)
	if err != nil {
		return 0
	}
	removed := 0
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		id, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil || liveFileIDs[id] {
			continue
		}
		if os.RemoveAll(filepath.Join(base, entry.Name())) == nil {
			removed++
		}
	}
	return removed
}

func (s *Service) cleanupLibraryOrphanDirs(ctx context.Context, libraryID int64) int {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT media_item_id, id FROM library_file
WHERE library_id = ? AND media_item_id IS NOT NULL`, libraryID)
	if err != nil {
		return 0
	}
	live := map[int64]map[int64]bool{}
	for rows.Next() {
		var itemID, fileID int64
		if err := rows.Scan(&itemID, &fileID); err != nil {
			continue
		}
		if live[itemID] == nil {
			live[itemID] = map[int64]bool{}
		}
		live[itemID][fileID] = true
	}
	_ = rows.Close()
	root := s.AssetsRoot()
	removed := 0
	for itemID, ids := range live {
		removed += s.CleanupItemOrphanDirs(itemID, ids, root)
	}
	return removed
}

// --- jobs ---

func chapterStoredFields(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{
		"message":        i18n.T("zh-Hans", key, params),
		"message_key":    key,
		"message_params": params,
	}
}

func progressToMap(p *jobs.Progress) map[string]any {
	if p == nil {
		p = jobs.DefaultProgress("activity.jobs.queued", nil)
	}
	raw, _ := json.Marshal(p)
	out := map[string]any{}
	_ = json.Unmarshal(raw, &out)
	return out
}

// EnqueueLibraryChapterImagesJob creates or returns the active library chapter job.
func (s *Service) EnqueueLibraryChapterImagesJob(ctx context.Context, libraryID int64, libraryName string, force bool, origin string) (*jobs.Job, bool, error) {
	input := map[string]any{"library_id": libraryID, "force": force}
	subject := libraryName
	dedupe := fmt.Sprintf("%s:%d", ChapterJobType, libraryID)
	progress := progressToMap(jobs.DefaultProgress("library.chapters.waiting", nil))
	return s.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         ChapterJobType,
		InputData:       input,
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "library", ResourceID: strconv.FormatInt(libraryID, 10), Relation: "context"}},
		DedupeKey:       &dedupe,
		ConflictPolicy:  "return_existing",
		HandlerRevision: ChapterJobType + ".v1",
		MaxAttempts:     2,
		Priority:        -10,
		Origin:          origin,
		Progress:        progress,
	})
}

// EnqueueItemChapterImagesJob creates or returns the active item chapter job.
func (s *Service) EnqueueItemChapterImagesJob(ctx context.Context, mediaItemID int64, title string, force bool, priority int, origin string) (*jobs.Job, bool, error) {
	input := map[string]any{"media_item_id": mediaItemID, "force": force}
	subject := title
	dedupe := fmt.Sprintf("%s:%d", ItemChapterJobType, mediaItemID)
	key := "library.chapters.waitingTitle"
	if force {
		key = "library.chapters.waitingRegenerate"
	}
	progress := progressToMap(jobs.DefaultProgress(key, map[string]any{"title": title}))
	return s.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         ItemChapterJobType,
		InputData:       input,
		Subject:         &subject,
		Resources:       []jobs.ResourceRef{{ResourceType: "media_item", ResourceID: strconv.FormatInt(mediaItemID, 10), Relation: "target"}},
		DedupeKey:       &dedupe,
		ConflictPolicy:  "return_existing",
		HandlerRevision: ItemChapterJobType + ".v1",
		MaxAttempts:     2,
		Priority:        priority,
		Origin:          origin,
		Progress:        progress,
	})
}

// ApplyLibrarySwitch cancels or enqueues chapter jobs after the library
// chapter-images switch changes.
func (s *Service) ApplyLibrarySwitch(ctx context.Context, libraryID int64, name, kind, source string, wasEnabled, nowEnabled, rescanQueued bool, origin string) error {
	if wasEnabled == nowEnabled || s.Jobs == nil {
		return nil
	}
	if !nowEnabled {
		rows, err := s.Jobs.List(ctx, jobs.ListQuery{
			ActiveOnly:   true,
			JobType:      ChapterJobType,
			ResourceType: "library",
			ResourceID:   strconv.FormatInt(libraryID, 10),
			Limit:        200,
		})
		if err != nil {
			return err
		}
		for _, job := range rows {
			if job.Status.Terminal() {
				continue
			}
			if _, _, err := s.Jobs.RequestCancelReason(ctx, job.ID, "媒体库配置变更", "", "library.chapters.cancelledDisabled", map[string]any{"name": name}); err != nil {
				return err
			}
		}
		return nil
	}
	if rescanQueued || !capabilitiesFor(kind, source).Playable {
		return nil
	}
	_, _, err := s.EnqueueLibraryChapterImagesJob(ctx, libraryID, name, false, origin)
	return err
}

func (s *Service) hasActivePathJob(ctx context.Context, libraryID int64) bool {
	var n int
	_ = s.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type = 'library' AND r.resource_id = ? AND r.relation = 'target'
  AND j.job_type IN ('library.organize','library.transfer')
  AND j.status IN ('queued','running','retry_wait','cancelling','waiting','blocked')`,
		strconv.FormatInt(libraryID, 10)).Scan(&n)
	return n > 0
}

// ItemChapterJobActive reports whether an item chapter job is still active.
func (s *Service) ItemChapterJobActive(ctx context.Context, mediaItemID int64) bool {
	var status string
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT j.status FROM job j JOIN job_resource r ON r.job_id = j.id
WHERE r.resource_type = 'media_item' AND r.resource_id = ? AND j.job_type = ?
ORDER BY j.created_at DESC, j.id DESC LIMIT 1`,
		strconv.FormatInt(mediaItemID, 10), ItemChapterJobType).Scan(&status)
	if err != nil {
		return false
	}
	return jobs.Status(status).Active()
}

func (s *Service) libraryChapterTargets(ctx context.Context, libraryID int64, force bool) ([]int64, error) {
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT id, library_id, media_item_id, file_path, state, container,
       duration_seconds, hdr, chapters, chapter_images
FROM library_file
WHERE library_id = ? AND media_item_id IS NOT NULL AND state = 'in_place'
ORDER BY created_at DESC, id DESC`, libraryID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	assetsRoot := s.AssetsRoot()
	targets := make([]int64, 0)
	for rows.Next() {
		var r ChapterFileRow
		var itemID, dur sql.NullInt64
		var container, hdr, chapters, chapterImages sql.NullString
		if err := rows.Scan(&r.ID, &r.LibraryID, &itemID, &r.FilePath, &r.State, &container,
			&dur, &hdr, &chapters, &chapterImages); err != nil {
			return nil, err
		}
		r.MediaItemID = nullInt64PtrLocal(itemID)
		r.Container = nullableStrPtrFromNull(container)
		r.DurationSeconds = nullIntPtrFromNull(dur)
		r.HDR = nullableStrPtrFromNull(hdr)
		r.Chapters = nullableStrPtrFromNull(chapters)
		r.ChapterImages = nullableStrPtrFromNull(chapterImages)
		if !StillsEligible(r) {
			continue
		}
		if force || !StillsComplete(r, assetsRoot) {
			targets = append(targets, r.ID)
		}
	}
	return targets, rows.Err()
}

func (s *Service) runChapterTargets(ctx context.Context, jctx *jobs.Context, targets []int64, force bool) (int, int, error) {
	processed, failed := 0, 0
	if jctx != nil {
		persisted := jctx.CurrentProgress(ctx)
		details, _ := persisted["details"].(map[string]any)
		if v, ok := chapterInt(persisted["current"]); ok && v > 0 {
			processed = int(v)
		}
		if v, ok := chapterInt(details["failed"]); ok && v > 0 {
			failed = int(v)
		}
		if force {
			position := 0
			if cursorRaw, ok := details["cursor"]; ok && cursorRaw != nil {
				if cursor, ok := chapterInt(cursorRaw); ok {
					for i, id := range targets {
						if id == cursor {
							position = i + 1
							break
						}
					}
				}
			}
			if position == 0 {
				processed, failed = 0, 0
			}
			if position < len(targets) {
				targets = targets[position:]
			} else {
				targets = nil
			}
		}
	}
	total := processed + len(targets)
	for _, fileID := range targets {
		if jctx != nil {
			if err := jctx.RaiseIfCancelled(ctx); err != nil {
				return processed, failed, err
			}
		}
		row, err := s.loadChapterRow(ctx, fileID)
		if err != nil {
			return processed, failed, err
		}
		if row != nil {
			if _, err := s.RefreshFileChapterImages(ctx, row, force); err != nil {
				failed++
			}
		}
		processed++
		if jctx != nil && (processed == total || jctx.ProgressDue(time.Second)) {
			current := processed
			totalCopy := total
			percent := 100.0
			if total > 0 {
				percent = math.Round(float64(processed)*1000/float64(total)) / 10
			}
			_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
				Mode:          "determinate",
				Phase:         "extracting",
				MessageKey:    "library.chapters.progress",
				MessageParams: map[string]any{"processed": processed, "total": total},
				Current:       &current,
				Total:         &totalCopy,
				Percent:       &percent,
				Details:       map[string]any{"failed": failed, "cursor": fileID},
			})
		}
	}
	return processed, failed, nil
}

// RunLibraryChapterImagesJob is the library-wide chapter image job body.
func (s *Service) RunLibraryChapterImagesJob(ctx context.Context, jctx *jobs.Context, libraryID int64, force bool) (map[string]any, error) {
	if s.hasActivePathJob(ctx, libraryID) {
		return nil, &jobs.ControlError{Kind: "retry", MessageKey: "library.chapters.pathsChanging", DelaySeconds: 30}
	}
	var name string
	var enabled bool
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT name, COALESCE(extract_chapter_images, 0) FROM library WHERE id = ?`, libraryID).Scan(&name, &enabled)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &jobs.ControlError{Kind: "failed", Code: "LIBRARY_NOT_FOUND", MessageKey: "library.chapters.libraryMissing"}
	}
	if err != nil {
		return nil, err
	}
	if !enabled {
		out := chapterStoredFields("library.chapters.disabled", map[string]any{"name": name})
		out["processed"] = 0
		return out, nil
	}
	targets, err := s.libraryChapterTargets(ctx, libraryID, force)
	if err != nil {
		return nil, err
	}
	processed, failed, err := s.runChapterTargets(ctx, jctx, targets, force)
	if err != nil {
		return nil, err
	}
	s.cleanupLibraryOrphanDirs(ctx, libraryID)
	var out map[string]any
	if failed > 0 {
		out = chapterStoredFields("library.chapters.doneLibraryFailures", map[string]any{"processed": processed, "failed": failed})
	} else {
		out = chapterStoredFields("library.chapters.done", map[string]any{"processed": processed})
	}
	out["processed"] = processed
	out["failed"] = failed
	return out, nil
}

// RunItemChapterImagesJob is the single-item chapter image job body.
func (s *Service) RunItemChapterImagesJob(ctx context.Context, jctx *jobs.Context, mediaItemID int64, force bool) (map[string]any, error) {
	rows, err := s.itemChapterRows(ctx, mediaItemID)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, &jobs.ControlError{Kind: "failed", Code: "MEDIA_ITEM_NOT_FOUND", MessageKey: "library.chapters.itemMissing"}
	}
	live := map[int64]bool{}
	targets := make([]int64, 0)
	for _, item := range rows {
		if item.row.ID != 0 {
			live[item.row.ID] = true
		}
		if item.enabled && item.row.ID != 0 && StillsEligible(item.row) {
			targets = append(targets, item.row.ID)
		}
	}
	processed, failed, err := s.runChapterTargets(ctx, jctx, targets, force)
	if err != nil {
		return nil, err
	}
	s.CleanupItemOrphanDirs(mediaItemID, live, s.AssetsRoot())
	var out map[string]any
	if failed > 0 {
		out = chapterStoredFields("library.chapters.doneItemFailures", map[string]any{"processed": processed, "failed": failed})
	} else {
		out = chapterStoredFields("library.chapters.done", map[string]any{"processed": processed})
	}
	out["processed"] = processed
	out["failed"] = failed
	return out, nil
}
