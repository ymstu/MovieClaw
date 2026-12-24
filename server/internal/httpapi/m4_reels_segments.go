package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
)

// Reels segment cache, container index selection and cover grabbing mirror
// movieclaw_api.services.reels.segments.

const (
	reelAlgoVersion        = 1
	reelUnsupportedVersion = 2
	reelDarkLuma           = 16.0
	reelDarkRetries        = 3
	reelDarkStepS          = 2.0
	reelCoverScale         = "scale='min(960,iw)':-2"
	reelCoverFFmpegTimeout = 30 * time.Second
)

type reelByteRangeView struct {
	Offset  int64  `json:"offset"`
	Length  int64  `json:"length"`
	Purpose string `json:"purpose"`
}

type reelSegment struct {
	FileID   int64
	StartMS  int64
	EndMS    int64
	Method   string
	Score    float64
	Prefetch []reelByteRangeView
	Cover    *string
}

type reelFileRef struct {
	ID              int64
	MediaItemID     int64
	Path            string
	Kind            string
	SizeBytes       *int64
	MtimeNS         *int64
	DurationS       *float64
	HDR             *string
	SubtitleStreams []map[string]any
	Container       *string
	DiscPlaylist    map[string]any
	Chapters        []map[string]any
}

func (r *reelFileRef) localFile() bool {
	container := strings.ToLower(strings.TrimSpace(derefStr(r.Container)))
	if container == "bluray" || container == "dvd" || container == "iso" {
		return false
	}
	return !reelIsStrm(r.Path)
}

func reelIsStrm(path string) bool {
	return strings.HasSuffix(strings.ToLower(strings.TrimSpace(path)), ".strm")
}

func reelCoverRelPath(mediaItemID, fileID, startMS int64) string {
	return fmt.Sprintf("%d/reels/%d/%010d.jpg", mediaItemID, fileID, startMS)
}

// Overridable seams for tests, matching the Python monkeypatch points.
var (
	reelGrabFrame = grabReelFrame
	reelMeanLuma  = meanReelLuma
)

type reelSegmentCall struct {
	done chan struct{}
	seg  *reelSegment
}

func (a *App) reelCachePath(fileID int64) string {
	return filepath.Join(a.Cfg.ReelsCacheDir, fmt.Sprintf("%d.json", fileID))
}

func ptrInt64Equal(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func rawInt64Ptr(raw json.RawMessage) (*int64, bool) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil, true
	}
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return &n, true
	}
	var f float64
	if err := json.Unmarshal(raw, &f); err == nil && f == math.Trunc(f) {
		v := int64(f)
		return &v, true
	}
	return nil, false
}

// reelReadCache returns (segment, hit). hit=false means cache miss; hit=true
// with seg=nil means the cached "unsupported" marker.
func (a *App) reelReadCache(ref *reelFileRef) (*reelSegment, bool) {
	raw, err := os.ReadFile(a.reelCachePath(ref.ID))
	if err != nil {
		return nil, false
	}
	var record map[string]json.RawMessage
	if err := json.Unmarshal(raw, &record); err != nil {
		return nil, false
	}
	var version int
	if err := json.Unmarshal(record["v"], &version); err != nil || version != reelAlgoVersion {
		return nil, false
	}
	size, ok := rawInt64Ptr(record["size"])
	if !ok || !ptrInt64Equal(size, ref.SizeBytes) {
		return nil, false
	}
	mtime, ok := rawInt64Ptr(record["mtime_ns"])
	if !ok || !ptrInt64Equal(mtime, ref.MtimeNS) {
		return nil, false
	}
	if _, present := record["unsupported"]; present {
		if uvRaw, ok := record["uv"]; ok {
			var uv int
			if err := json.Unmarshal(uvRaw, &uv); err == nil && uv == reelUnsupportedVersion {
				return nil, true
			}
		}
		return nil, false
	}
	segRaw, ok := record["segment"]
	if !ok {
		return nil, false
	}
	seg, ok := parseReelCacheSegment(ref.ID, segRaw)
	if !ok {
		return nil, false
	}
	return seg, true
}

func parseReelCacheSegment(fileID int64, raw json.RawMessage) (*reelSegment, bool) {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return nil, false
	}
	var startMS, endMS int64
	if err := json.Unmarshal(obj["start_ms"], &startMS); err != nil {
		return nil, false
	}
	if err := json.Unmarshal(obj["end_ms"], &endMS); err != nil {
		return nil, false
	}
	var method string
	if err := json.Unmarshal(obj["method"], &method); err != nil {
		return nil, false
	}
	score := 0.0
	if scoreRaw, ok := obj["score"]; ok && strings.TrimSpace(string(scoreRaw)) != "null" {
		if err := json.Unmarshal(scoreRaw, &score); err != nil {
			return nil, false
		}
	}
	prefetch := []reelByteRangeView{}
	if pfRaw, ok := obj["prefetch"]; ok && strings.TrimSpace(string(pfRaw)) != "null" {
		var rows []any
		dec := json.NewDecoder(strings.NewReader(string(pfRaw)))
		dec.UseNumber()
		if err := dec.Decode(&rows); err != nil {
			return nil, false
		}
		for _, row := range rows {
			parts, ok := row.([]any)
			if !ok || len(parts) != 3 {
				return nil, false
			}
			offset, ok1 := jsonNumberInt64(parts[0])
			length, ok2 := jsonNumberInt64(parts[1])
			purpose, ok3 := parts[2].(string)
			if !ok1 || !ok2 || !ok3 {
				return nil, false
			}
			prefetch = append(prefetch, reelByteRangeView{Offset: offset, Length: length, Purpose: purpose})
		}
	}
	var cover *string
	if coverRaw, ok := obj["cover"]; ok && strings.TrimSpace(string(coverRaw)) != "null" {
		var s string
		if err := json.Unmarshal(coverRaw, &s); err != nil {
			return nil, false
		}
		cover = &s
	}
	return &reelSegment{
		FileID: fileID, StartMS: startMS, EndMS: endMS, Method: method,
		Score: score, Prefetch: prefetch, Cover: cover,
	}, true
}

func jsonNumberInt64(v any) (int64, bool) {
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
	case int64:
		return x, true
	case int:
		return int64(x), true
	}
	return 0, false
}

func (a *App) reelWriteCache(ref *reelFileRef, payload map[string]any) {
	record := map[string]any{
		"v":        reelAlgoVersion,
		"size":     ref.SizeBytes,
		"mtime_ns": ref.MtimeNS,
	}
	for k, v := range payload {
		record[k] = v
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return
	}
	path := a.reelCachePath(ref.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	tmp := filepath.Join(filepath.Dir(path), "."+filepath.Base(path)+".part")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
}

func (a *App) reelCachedSegment(ref *reelFileRef) (*reelSegment, bool) {
	return a.reelReadCache(ref)
}

// reelStartSegmentCall returns an in-flight or immediately completed call.
func (a *App) reelStartSegmentCall(ref *reelFileRef) *reelSegmentCall {
	if seg, hit := a.reelReadCache(ref); hit {
		ch := make(chan struct{})
		close(ch)
		return &reelSegmentCall{done: ch, seg: seg}
	}
	a.reelMu.Lock()
	if existing, ok := a.reelInFlight[ref.ID]; ok {
		a.reelMu.Unlock()
		return existing
	}
	if seg, hit := a.reelReadCache(ref); hit {
		a.reelMu.Unlock()
		ch := make(chan struct{})
		close(ch)
		return &reelSegmentCall{done: ch, seg: seg}
	}
	call := &reelSegmentCall{done: make(chan struct{})}
	a.reelInFlight[ref.ID] = call
	a.reelMu.Unlock()
	go func() {
		seg := a.computeReelSegment(ref)
		a.reelMu.Lock()
		call.seg = seg
		delete(a.reelInFlight, ref.ID)
		close(call.done)
		a.reelMu.Unlock()
	}()
	return call
}

func (a *App) computeReelSegment(ref *reelFileRef) *reelSegment {
	if a.reelComputeGate != nil {
		a.reelComputeGate <- struct{}{}
		defer func() { <-a.reelComputeGate }()
	}
	ctx := a.closeCtx
	if ctx == nil {
		ctx = context.Background()
	}
	index := reelIndexFor(ref)
	if index == nil {
		a.reelWriteCache(ref, map[string]any{"unsupported": "读不出索引，台账也没有片长", "uv": reelUnsupportedVersion})
		return nil
	}
	subtitleOrdinal := chooseReelSubtitle(ref.SubtitleStreams)
	speech := reelSpeechEvents(index, subtitleOrdinal)
	pick := pickReelSegment(index, ref.Kind, speech, ref.DurationS)
	if pick == nil {
		a.reelWriteCache(ref, map[string]any{"unsupported": "片子太短", "uv": reelUnsupportedVersion})
		return nil
	}
	var cover *string
	if ref.localFile() {
		pick, cover = a.reelCoverWithDarkGuard(ctx, ref, index, pick, speech)
	}
	startMS := int64(math.RoundToEven(pick.StartS * 1000))
	endMS := int64(math.RoundToEven(pick.EndS * 1000))
	prefetch := make([]any, 0, len(pick.Prefetch))
	for _, r := range pick.Prefetch {
		prefetch = append(prefetch, []any{r.Offset, r.Length, r.Purpose})
	}
	var coverValue any
	if cover != nil {
		coverValue = *cover
	}
	a.reelWriteCache(ref, map[string]any{"segment": map[string]any{
		"start_ms": startMS,
		"end_ms":   endMS,
		"method":   pick.Method,
		"score":    pick.Score,
		"prefetch": prefetch,
		"cover":    coverValue,
	}})
	seg := &reelSegment{
		FileID:   ref.ID,
		StartMS:  startMS,
		EndMS:    endMS,
		Method:   pick.Method,
		Score:    pick.Score,
		Prefetch: make([]reelByteRangeView, 0, len(pick.Prefetch)),
		Cover:    cover,
	}
	for _, r := range pick.Prefetch {
		seg.Prefetch = append(seg.Prefetch, reelByteRangeView(r))
	}
	return seg
}

func reelSpeechEvents(index *reelContainerIndex, subtitleOrdinal *int) []float64 {
	tracks := index.tracksOf("subtitle")
	if subtitleOrdinal != nil {
		for _, track := range tracks {
			if track.Order == *subtitleOrdinal {
				if events := index.SubtitleEvents[track.Number]; len(events) > 0 {
					return events
				}
			}
		}
	}
	for _, track := range tracks {
		if events := index.SubtitleEvents[track.Number]; len(events) > 0 {
			return events
		}
	}
	return nil
}

func reelLedgerChapters(chapters []map[string]any) []reelChapter {
	out := make([]reelChapter, 0, len(chapters))
	for _, chapter := range chapters {
		if chapter == nil {
			continue
		}
		start, ok := jsonNumberFloat64(chapter["start_ms"])
		if !ok || start < 0 {
			continue
		}
		var title *string
		if s, ok := chapter["title"].(string); ok {
			v := s
			title = &v
		}
		out = append(out, reelChapter{TimeS: start / 1000, Title: title})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].TimeS < out[j].TimeS })
	return out
}

func jsonNumberFloat64(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int64:
		return float64(x), true
	case int:
		return float64(x), true
	}
	return 0, false
}

func reelIndexFor(ref *reelFileRef) *reelContainerIndex {
	container := strings.ToLower(strings.TrimSpace(derefStr(ref.Container)))
	var index *reelContainerIndex
	switch container {
	case "bluray", "iso", "dvd":
		// Disc structure indexing is not ported yet; fall back to the ledger
		// duration (same result when the disc structure cannot be read).
		index = nil
	default:
		if ref.localFile() {
			index = reelReadContainerIndex(ref.Path)
		}
	}
	if index != nil && index.DurationS > 0 {
		if len(index.Chapters) > 0 || len(ref.Chapters) == 0 {
			return index
		}
		copied := *index
		copied.Chapters = reelLedgerChapters(ref.Chapters)
		return &copied
	}
	if ref.DurationS == nil || *ref.DurationS <= 0 {
		return nil
	}
	if container == "" {
		container = "unknown"
	}
	var fileSize int64
	if ref.SizeBytes != nil {
		fileSize = *ref.SizeBytes
	}
	return &reelContainerIndex{
		Container: container,
		FileSize:  fileSize,
		DurationS: *ref.DurationS,
		Chapters:  reelLedgerChapters(ref.Chapters),
	}
}

func (a *App) reelCoverWithDarkGuard(ctx context.Context, ref *reelFileRef, index *reelContainerIndex, pick *reelSegmentPick, speech []float64) (*reelSegmentPick, *string) {
	times := make([]float64, 0, len(index.Keyframes))
	for _, k := range index.Keyframes {
		times = append(times, k.TimeS)
	}
	for attempt := 0; attempt <= reelDarkRetries; attempt++ {
		startMS := int64(math.RoundToEven(pick.StartS * 1000))
		rel := reelCoverRelPath(ref.MediaItemID, ref.ID, startMS)
		dest := filepath.Join(a.Cfg.MetadataDir, "images", filepath.FromSlash(rel))
		if !reelGrabFrame(ctx, ref.Path, dest, pick.StartS, ref.HDR) {
			return pick, nil
		}
		luma, ok := reelMeanLuma(dest)
		if !ok || luma >= reelDarkLuma || attempt == reelDarkRetries {
			return pick, &rel
		}
		var later *float64
		for _, t := range times {
			if t >= pick.StartS+reelDarkStepS {
				v := t
				later = &v
				break
			}
		}
		if later == nil || *later > pick.StartS+10.0 {
			return pick, &rel
		}
		_ = os.Remove(dest)
		pick = reanchorReelPick(index, pick, *later, speech, ref.DurationS)
	}
	return pick, nil
}

func grabReelFrame(ctx context.Context, videoPath, destPath string, seconds float64, hdr *string) bool {
	if err := os.MkdirAll(filepath.Dir(destPath), 0o755); err != nil {
		return false
	}
	for _, chain := range library.FilterChainsForVideo(ctx, videoPath, hdr, reelCoverScale, "null") {
		runCtx, cancel := context.WithTimeout(ctx, reelCoverFFmpegTimeout)
		args := []string{
			"-v", "error", "-y",
			"-skip_frame", "nokey",
			"-noaccurate_seek",
			"-ss", fmt.Sprintf("%.3f", seconds+0.010),
			"-i", videoPath,
			"-an", "-sn",
			"-vf", strings.Join(chain, ","),
			"-frames:v", "1",
			"-q:v", "4",
			destPath,
		}
		cmd := procgroup.CommandContext(runCtx, "ffmpeg", args...)
		err := procgroup.Run(cmd)
		timedOut := runCtx.Err() == context.DeadlineExceeded
		cancel()
		if err != nil {
			_ = os.Remove(destPath)
			if timedOut {
				return false
			}
			var execErr *exec.Error
			if errors.Is(err, exec.ErrNotFound) || errors.As(err, &execErr) {
				return false
			}
			continue
		}
		if info, statErr := os.Stat(destPath); statErr == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func meanReelLuma(path string) (float64, bool) {
	f, err := os.Open(path)
	if err != nil {
		return 0, false
	}
	defer func() { _ = f.Close() }()
	img, err := jpeg.Decode(f)
	if err != nil {
		return 0, false
	}
	bounds := img.Bounds()
	if bounds.Empty() {
		return 0, false
	}
	var total float64
	var count int
	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, _ := img.At(x, y).RGBA()
			luma := (0.299*float64(r) + 0.587*float64(g) + 0.114*float64(b)) / 257.0
			total += luma
			count++
		}
	}
	if count == 0 {
		return 0, false
	}
	return total / float64(count), true
}
