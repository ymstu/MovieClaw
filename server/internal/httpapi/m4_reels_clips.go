package httpapi

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

// Reels clip pre-cutting mirrors movieclaw_api.services.reels.clips.

const (
	reelClipVersion        = 2
	reelClipMaxWidth       = 1920
	reelClipMaxFPS         = 30.0
	reelClipCRF            = 23
	reelClipMaxRateKbps    = 5000
	reelClipBufSizeKbps    = 10000
	reelClipPreset         = "faster"
	reelClipAudioKbps      = 128
	reelClipLoudnorm       = "loudnorm=I=-23:TP=-2:LRA=9"
	reelClipFadeInS        = 0.15
	reelClipFadeOutS       = 0.5
	reelClipGopSeconds     = 2
	reelClipFFmpegTimeout  = 15 * time.Minute
	reelClipNowKeep        = 3
	reelClipTierNow        = 0
	reelClipTierHome       = 1
	reelClipTierLibrary    = 2
	reelClipTierOther      = 3
	reelClipTierCount      = 4
	reelClipJobType        = "reels.clips"
	reelClipLoudnessTol    = 1.0
	reelClipLoudnessTarget = -23.0
	reelClipLimit          = 0.79
)

var (
	reelClipJobPoll       = 3 * time.Second
	reelClipYieldPoll     = 10 * time.Second
	reelClipRunPoll       = 5 * time.Second
	reelClipHomeRecentDay = 30
	reelClipHomeRecentAdd = 40
	reelClipReplanS       = time.Hour
	reelClipLoudRe        = regexp.MustCompile(`I:\s+(-?[\d.]+) LUFS`)
)

type reelClipInfo struct {
	MediaItemID int64
	FileID      int64
	StartMS     int64
	EndMS       int64
	SizeBytes   int64
	SrcSize     *int64
	SrcMtimeNS  *int64
}

func (c reelClipInfo) name() string {
	return fmt.Sprintf("%d-v%d.mp4", c.StartMS, reelClipVersion)
}

func (a *App) reelClipPath(info reelClipInfo) string {
	return filepath.Join(a.Cfg.ReelsClipsDir, strconv.FormatInt(info.FileID, 10), info.name())
}

func (c reelClipInfo) urlPath() string {
	return fmt.Sprintf("/api/v1/reels/clips/%d/%d.mp4", c.FileID, c.StartMS)
}

type reelClipSourceStamp struct {
	Size  *int64
	Mtime *int64
}

type reelClipRegistry struct {
	mu     sync.Mutex
	loaded bool
	byItem map[int64]reelClipInfo
	failed map[int64]reelClipSourceStamp
}

func newReelClipRegistry() *reelClipRegistry {
	return &reelClipRegistry{byItem: map[int64]reelClipInfo{}, failed: map[int64]reelClipSourceStamp{}}
}

func mapInt64Value(v any) (int64, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		return n, err == nil
	case float64:
		if x == math.Trunc(x) {
			return int64(x), true
		}
	case int64:
		return x, true
	case int:
		return int64(x), true
	case string:
		n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64)
		return n, err == nil
	}
	return 0, false
}

func mapOptInt64(v any) (*int64, bool) {
	if v == nil {
		return nil, true
	}
	n, ok := mapInt64Value(v)
	if !ok {
		return nil, false
	}
	return &n, true
}

func (r *reelClipRegistry) ensure(root string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.loaded {
		return
	}
	r.loaded = true
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		dir := filepath.Join(root, entry.Name())
		files, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, f := range files {
			if f.IsDir() || !strings.HasSuffix(f.Name(), ".json") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(dir, f.Name()))
			if err != nil {
				continue
			}
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.UseNumber()
			var record map[string]any
			if err := dec.Decode(&record); err != nil {
				continue
			}
			v, ok := mapInt64Value(record["v"])
			if !ok || v != reelClipVersion {
				continue
			}
			if failed, ok := record["failed"].(string); ok && failed != "" {
				fileID, ok := mapInt64Value(record["file_id"])
				if !ok {
					continue
				}
				size, ok1 := mapOptInt64(record["src_size"])
				mtime, ok2 := mapOptInt64(record["src_mtime_ns"])
				if !ok1 || !ok2 {
					continue
				}
				r.failed[fileID] = reelClipSourceStamp{Size: size, Mtime: mtime}
				continue
			}
			info, ok := infoFromRecord(record)
			if !ok {
				continue
			}
			if st, err := os.Stat(filepath.Join(root, strconv.FormatInt(info.FileID, 10), info.name())); err == nil && st.Mode().IsRegular() {
				r.byItem[info.MediaItemID] = info
			}
		}
	}
}

func infoFromRecord(record map[string]any) (reelClipInfo, bool) {
	itemID, ok1 := mapInt64Value(record["media_item_id"])
	fileID, ok2 := mapInt64Value(record["file_id"])
	startMS, ok3 := mapInt64Value(record["start_ms"])
	endMS, ok4 := mapInt64Value(record["end_ms"])
	size, ok5 := mapInt64Value(record["size"])
	if !ok1 || !ok2 || !ok3 || !ok4 || !ok5 {
		return reelClipInfo{}, false
	}
	srcSize, ok6 := mapOptInt64(record["src_size"])
	srcMtime, ok7 := mapOptInt64(record["src_mtime_ns"])
	if !ok6 || !ok7 {
		return reelClipInfo{}, false
	}
	return reelClipInfo{MediaItemID: itemID, FileID: fileID, StartMS: startMS, EndMS: endMS, SizeBytes: size, SrcSize: srcSize, SrcMtimeNS: srcMtime}, true
}

func (a *App) reelClipRegistryEnsure() {
	a.clips.reg.ensure(a.Cfg.ReelsClipsDir)
}

func (a *App) reelClipReadyClip(file *reelLibraryFile, seg *reelSegment) *reelClipInfo {
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	reg.mu.Lock()
	info, ok := reg.byItem[file.MediaItemID]
	reg.mu.Unlock()
	if !ok || info.FileID != file.ID || seg == nil || info.StartMS != seg.StartMS {
		return nil
	}
	if info.SrcSize == nil || *info.SrcSize != file.SizeBytes || !ptrInt64Equal(info.SrcMtimeNS, file.MtimeNS) {
		return nil
	}
	if st, err := os.Stat(a.reelClipPath(info)); err != nil || !st.Mode().IsRegular() {
		return nil
	}
	return &info
}

func (a *App) reelClipReadyItemIDs() map[int64]bool {
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for itemID, info := range reg.byItem {
		if st, err := os.Stat(a.reelClipPath(info)); err != nil || !st.Mode().IsRegular() {
			delete(reg.byItem, itemID)
		}
	}
	out := make(map[int64]bool, len(reg.byItem))
	for itemID := range reg.byItem {
		out[itemID] = true
	}
	return out
}

func (a *App) reelClipForFile(fileID, startMS int64) *reelClipInfo {
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	for _, info := range reg.byItem {
		if info.FileID == fileID && info.StartMS == startMS {
			if st, err := os.Stat(a.reelClipPath(info)); err == nil && st.Mode().IsRegular() {
				v := info
				return &v
			}
			return nil
		}
	}
	return nil
}

func (a *App) reelClipFailedBefore(file *reelLibraryFile) bool {
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	reg.mu.Lock()
	stamp, ok := reg.failed[file.ID]
	reg.mu.Unlock()
	if !ok {
		return false
	}
	return stamp.Size != nil && *stamp.Size == file.SizeBytes && ptrInt64Equal(stamp.Mtime, file.MtimeNS)
}

func (a *App) reelClipStats() map[string]any {
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	reg.mu.Lock()
	defer reg.mu.Unlock()
	var total int64
	for _, info := range reg.byItem {
		total += info.SizeBytes
	}
	return map[string]any{"count": len(reg.byItem), "bytes": total}
}

// --- command spec and generation -------------------------------------------------

func reelClipOutputFPS(frameRate *float64) *float64 {
	if frameRate != nil && *frameRate > reelClipMaxFPS+1 {
		v := math.RoundToEven(*frameRate/2*1000) / 1000
		return &v
	}
	return nil
}

func reelClipScaleFilter() string {
	return fmt.Sprintf("scale='min(%d,iw)':-2:flags=lanczos", reelClipMaxWidth)
}

func reelClipFormatFloatG(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func reelClipBuildCommand(inputArgs []string, durationS float64, chain []string, fps, sourceFPS *float64, audioMap *string, dest string) []string {
	vf := make([]string, 0, len(chain)+1)
	for _, f := range chain {
		if f != "null" {
			vf = append(vf, f)
		}
	}
	if fps != nil {
		vf = append(vf, "fps="+reelClipFormatFloatG(*fps))
	}
	gopFPS := 24.0
	if fps != nil && *fps > 0 {
		gopFPS = *fps
	} else if sourceFPS != nil && *sourceFPS > 0 {
		gopFPS = *sourceFPS
	}
	gop := int(math.Max(1, math.RoundToEven(gopFPS*reelClipGopSeconds)))
	gopStr := strconv.Itoa(gop)
	args := []string{
		"ffmpeg", "-nostdin", "-v", "error", "-y",
	}
	args = append(args, inputArgs...)
	args = append(args, "-t", fmt.Sprintf("%.3f", durationS), "-map", "0:v:0")
	if audioMap != nil && *audioMap != "" {
		args = append(args, "-map", *audioMap)
	}
	args = append(args,
		"-vf", strings.Join(vf, ","),
		"-c:v", "libx264",
		"-preset", reelClipPreset,
		"-crf", strconv.Itoa(reelClipCRF),
		"-maxrate", fmt.Sprintf("%dk", reelClipMaxRateKbps),
		"-bufsize", fmt.Sprintf("%dk", reelClipBufSizeKbps),
		"-profile:v", "high",
		"-pix_fmt", "yuv420p",
		"-g", gopStr,
		"-keyint_min", gopStr,
		"-color_primaries", "bt709",
		"-color_trc", "bt709",
		"-colorspace", "bt709",
	)
	if audioMap != nil && *audioMap != "" {
		fadeAt := math.Max(0, durationS-reelClipFadeOutS)
		args = append(args,
			"-af", fmt.Sprintf("%s,afade=t=in:d=%g,afade=t=out:st=%.3f:d=%g", reelClipLoudnorm, reelClipFadeInS, fadeAt, reelClipFadeOutS),
			"-c:a", "aac",
			"-b:a", fmt.Sprintf("%dk", reelClipAudioKbps),
			"-ac", "2",
			"-ar", "48000",
		)
	}
	args = append(args, "-sn", "-dn", "-map_metadata", "-1", "-movflags", "+faststart", "-f", "mp4", dest)
	return args
}

type reelClipError struct{ msg string }

func (e *reelClipError) Error() string { return e.msg }

var errReelClipStopped = errors.New("reel clip stopped")

func reelClipNiced(args []string) []string {
	if nice, err := exec.LookPath("nice"); err == nil {
		return append([]string{nice, "-n", "19"}, args...)
	}
	return args
}

func reelClipTail(s string, n int) string {
	s = strings.TrimSpace(s)
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[len(r)-n:])
}

func reelClipRun(ctx context.Context, args []string, shouldStop func() bool) (int, string, error) {
	if _, err := exec.LookPath(args[0]); err != nil {
		return -1, "", err
	}
	full := reelClipNiced(args)
	cmd := procgroup.Command(full[0], full[1:]...)
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return -1, "", err
	}
	done := make(chan error, 1)
	go func() { done <- procgroup.Wait(cmd) }()
	deadline := time.Now().Add(reelClipFFmpegTimeout)
	ticker := time.NewTicker(reelClipRunPoll)
	defer ticker.Stop()
	for {
		select {
		case waitErr := <-done:
			if waitErr == nil {
				return 0, stderr.String(), nil
			}
			if ee, ok := waitErr.(*exec.ExitError); ok {
				return ee.ExitCode(), stderr.String(), nil
			}
			return -1, stderr.String(), waitErr
		case <-ctx.Done():
			_ = procgroup.Kill(cmd)
			err := <-done
			_ = err
			return -1, stderr.String(), errReelClipStopped
		case <-ticker.C:
			if shouldStop != nil && shouldStop() {
				_ = procgroup.Kill(cmd)
				err := <-done
				_ = err
				return -1, stderr.String(), errReelClipStopped
			}
			if time.Now().After(deadline) {
				_ = procgroup.Kill(cmd)
				err := <-done
				_ = err
				return -1, stderr.String(), &reelClipError{msg: "ffmpeg 超时"}
			}
		}
	}
}

func reelClipWriteSidecar(folder, name string, record map[string]any) error {
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(record)
	if err != nil {
		return err
	}
	tmp := filepath.Join(folder, "."+name+".json.part")
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(folder, name+".json"))
}

func reelClipRecord(info reelClipInfo) map[string]any {
	var srcSize any
	if info.SrcSize != nil {
		srcSize = *info.SrcSize
	}
	var srcMtime any
	if info.SrcMtimeNS != nil {
		srcMtime = *info.SrcMtimeNS
	}
	return map[string]any{
		"v": reelClipVersion, "media_item_id": info.MediaItemID, "file_id": info.FileID,
		"start_ms": info.StartMS, "end_ms": info.EndMS, "size": info.SizeBytes,
		"src_size": srcSize, "src_mtime_ns": srcMtime,
	}
}

func reelClipDiscSource(file *reelLibraryFile) *discSource {
	if !isDiscContainer(derefStr(file.Container)) {
		return nil
	}
	return discSourceForFile(&streamFile{FilePath: file.FilePath, Container: file.Container})
}

func reelClipInputArgs(file *reelLibraryFile, startS float64) ([]string, string, error) {
	if isDiscContainer(derefStr(file.Container)) {
		disc := reelClipDiscSource(file)
		if disc == nil {
			return nil, "", &reelClipError{msg: "读不出光盘的主播放列表"}
		}
		tmp, err := os.CreateTemp("", "reel-clip-*.ffconcat")
		if err != nil {
			return nil, "", err
		}
		listing := tmp.Name()
		if _, err := tmp.WriteString(disc.concatList()); err != nil {
			_ = tmp.Close()
			_ = os.Remove(listing)
			return nil, "", err
		}
		_ = tmp.Close()
		args := []string{"-f", "concat", "-safe", "0", "-protocol_whitelist", "file,subfile,concat",
			"-ss", fmt.Sprintf("%.3f", startS), "-i", listing}
		return args, listing, nil
	}
	return []string{"-ss", fmt.Sprintf("%.3f", startS), "-i", file.FilePath}, "", nil
}

func reelClipAudioMap(file *reelLibraryFile) *string {
	if len(file.AudioStreams) == 0 {
		return nil
	}
	if isDiscContainer(derefStr(file.Container)) {
		s := "0:a:0?"
		return &s
	}
	ord := chooseReelAudio(file.AudioStreams)
	if ord == nil {
		return nil
	}
	s := fmt.Sprintf("0:a:%d?", *ord)
	return &s
}

func reelClipColorChains(ctx context.Context, file *reelLibraryFile) [][]string {
	if isDiscContainer(derefStr(file.Container)) {
		return library.FilterChainsForHDR(file.HDR, reelClipScaleFilter(), "null")
	}
	return library.FilterChainsForVideo(ctx, file.FilePath, file.HDR, reelClipScaleFilter(), "null")
}

func reelClipUUID8() string {
	var buf [4]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%08x", time.Now().UnixNano()&0xffffffff)
	}
	return hex.EncodeToString(buf[:])
}

// (generation methods are defined on *App below)

func reelClipReadLoudness(stderr string) (float64, bool) {
	matches := reelClipLoudRe.FindAllStringSubmatch(stderr, -1)
	if len(matches) == 0 {
		return 0, false
	}
	v, err := strconv.ParseFloat(matches[len(matches)-1][1], 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

func reelClipCorrectLoudness(ctx context.Context, part string) {
	probe := procgroup.CommandContext(ctx, "ffmpeg", "-nostdin", "-i", part, "-map", "0:a:0", "-af", "ebur128", "-f", "null", "-")
	var probeErr bytes.Buffer
	probe.Stdout = io.Discard
	probe.Stderr = &probeErr
	_ = procgroup.Run(probe)
	loudness, ok := reelClipReadLoudness(probeErr.String())
	if !ok {
		return
	}
	gain := reelClipLoudnessTarget - loudness
	if math.Abs(gain) <= reelClipLoudnessTol {
		return
	}
	fixed := part + ".loud"
	args := []string{
		"ffmpeg", "-nostdin", "-v", "error", "-y", "-i", part,
		"-map", "0:v:0", "-map", "0:a:0", "-c:v", "copy",
		"-af", fmt.Sprintf("volume=%.2fdB,alimiter=limit=%g:level=false", gain, reelClipLimit),
		"-c:a", "aac", "-b:a", fmt.Sprintf("%dk", reelClipAudioKbps), "-ar", "48000",
		"-movflags", "+faststart", "-f", "mp4", fixed,
	}
	cmd := procgroup.CommandContext(ctx, args[0], args[1:]...)
	var errBuf bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &errBuf
	err := procgroup.Run(cmd)
	if err == nil {
		if st, statErr := os.Stat(fixed); statErr == nil && st.Size() > 0 {
			if os.Rename(fixed, part) == nil {
				return
			}
		}
	}
	_ = os.Remove(fixed)
	_ = errBuf
}

func (a *App) reelClipMarkFailed(file *reelLibraryFile, reason string) {
	folder := filepath.Join(a.Cfg.ReelsClipsDir, strconv.FormatInt(file.ID, 10))
	if utf8.RuneCountInString(reason) > 500 {
		reason = string([]rune(reason)[:500])
	}
	record := map[string]any{
		"v": reelClipVersion, "failed": reason, "file_id": file.ID,
		"src_size": file.SizeBytes, "src_mtime_ns": nil,
	}
	if file.MtimeNS != nil {
		record["src_mtime_ns"] = *file.MtimeNS
	}
	_ = reelClipWriteSidecar(folder, fmt.Sprintf("failed-v%d", reelClipVersion), record)
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	reg.mu.Lock()
	size := file.SizeBytes
	stamp := reelClipSourceStamp{Size: &size}
	if file.MtimeNS != nil {
		v := *file.MtimeNS
		stamp.Mtime = &v
	}
	reg.failed[file.ID] = stamp
	reg.mu.Unlock()
}

func (a *App) reelClipInstall(file *reelLibraryFile, seg *reelSegment, part string) (reelClipInfo, error) {
	a.reelClipRegistryEnsure()
	reg := a.clips.reg
	folder := filepath.Join(a.Cfg.ReelsClipsDir, strconv.FormatInt(file.ID, 10))
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return reelClipInfo{}, err
	}
	name := fmt.Sprintf("%d-v%d.mp4", seg.StartMS, reelClipVersion)
	dest := filepath.Join(folder, name)
	if err := os.Rename(part, dest); err != nil {
		return reelClipInfo{}, err
	}
	st, err := os.Stat(dest)
	if err != nil {
		return reelClipInfo{}, err
	}
	size := file.SizeBytes
	var srcMtime *int64
	if file.MtimeNS != nil {
		v := *file.MtimeNS
		srcMtime = &v
	}
	info := reelClipInfo{
		MediaItemID: file.MediaItemID, FileID: file.ID, StartMS: seg.StartMS, EndMS: seg.EndMS,
		SizeBytes: st.Size(), SrcSize: &size, SrcMtimeNS: srcMtime,
	}
	if err := reelClipWriteSidecar(folder, name, reelClipRecord(info)); err != nil {
		return reelClipInfo{}, err
	}
	if entries, err := os.ReadDir(folder); err == nil {
		for _, entry := range entries {
			if entry.Name() != name && entry.Name() != name+".json" {
				_ = os.RemoveAll(filepath.Join(folder, entry.Name()))
			}
		}
	}
	reg.mu.Lock()
	previous, hasPrev := reg.byItem[info.MediaItemID]
	reg.mu.Unlock()
	if hasPrev && previous.FileID != info.FileID {
		_ = os.RemoveAll(filepath.Dir(a.reelClipPath(previous)))
	}
	reg.mu.Lock()
	reg.byItem[info.MediaItemID] = info
	delete(reg.failed, info.FileID)
	reg.mu.Unlock()
	return info, nil
}

func (a *App) reelClipGenerate(ctx context.Context, file *reelLibraryFile, seg *reelSegment, shouldStop func() bool) (reelClipInfo, error) {
	if reelIsStrm(file.FilePath) {
		return reelClipInfo{}, &reelClipError{msg: "网盘 strm 没有本机字节可读"}
	}
	chains := reelClipColorChains(ctx, file)
	folder := filepath.Join(a.Cfg.ReelsClipsDir, strconv.FormatInt(file.ID, 10))
	if err := os.MkdirAll(folder, 0o755); err != nil {
		return reelClipInfo{}, err
	}
	part := filepath.Join(folder, fmt.Sprintf(".%d-v%d.%s.mp4.part", seg.StartMS, reelClipVersion, reelClipUUID8()))
	inputArgs, listing, err := reelClipInputArgs(file, float64(seg.StartMS)/1000)
	if err != nil {
		return reelClipInfo{}, err
	}
	defer func() {
		if listing != "" {
			_ = os.Remove(listing)
		}
	}()
	audioMap := reelClipAudioMap(file)
	durationS := float64(seg.EndMS-seg.StartMS) / 1000
	var failures []string
	success := false
	for _, chain := range chains {
		cmdArgs := reelClipBuildCommand(inputArgs, durationS, chain, reelClipOutputFPS(file.FrameRate), file.FrameRate, audioMap, part)
		code, stderr, runErr := reelClipRun(ctx, cmdArgs, shouldStop)
		if runErr != nil {
			_ = os.Remove(part)
			if errors.Is(runErr, errReelClipStopped) || ctx.Err() != nil {
				return reelClipInfo{}, errReelClipStopped
			}
			if _, ok := runErr.(*reelClipError); ok {
				return reelClipInfo{}, runErr
			}
			return reelClipInfo{}, runErr
		}
		if code == 0 {
			if st, statErr := os.Stat(part); statErr == nil && st.Mode().IsRegular() && st.Size() > 0 {
				success = true
				break
			}
		}
		failures = append(failures, reelClipTail(stderr, 300))
	}
	if !success {
		_ = os.Remove(part)
		msg := strings.Join(failures, "；")
		if msg == "" {
			msg = "ffmpeg 没有产出"
		}
		return reelClipInfo{}, &reelClipError{msg: msg}
	}
	if audioMap != nil {
		reelClipCorrectLoudness(ctx, part)
		if ctx.Err() != nil {
			_ = os.Remove(part)
			return reelClipInfo{}, errReelClipStopped
		}
	}
	return a.reelClipInstall(file, seg, part)
}

// --- queue and worker -------------------------------------------------------------

type reelClipJob struct {
	itemID int64
	tier   int
}

type reelClipManager struct {
	app *App
	reg *reelClipRegistry

	planMu sync.Mutex

	mu            sync.Mutex
	tiers         [reelClipTierCount][]int64
	queued        map[int64]int
	current       *reelClipJob
	preempt       bool
	dropCurrent   bool
	paused        string
	plannedPools  map[string]time.Time
	planned       bool
	currentTitle  *string
	failed        int
	userCancelled map[string]bool
	settled       map[int64]bool
	wake          chan struct{}
	workerCancel  context.CancelFunc
	workerDone    chan struct{}
	workerRunning bool
	closed        bool
}

func newReelClipManager(app *App) *reelClipManager {
	return &reelClipManager{
		app: app, reg: newReelClipRegistry(),
		queued: map[int64]int{}, plannedPools: map[string]time.Time{},
		userCancelled: map[string]bool{}, settled: map[int64]bool{},
		wake: make(chan struct{}, 1),
	}
}

func reelSliceRemove(s []int64, v int64) []int64 {
	for i, x := range s {
		if x == v {
			return append(s[:i], s[i+1:]...)
		}
	}
	return s
}

func reelSlicePrepend(s []int64, v int64) []int64 {
	s = append(s, 0)
	copy(s[1:], s[:len(s)-1])
	s[0] = v
	return s
}

func (m *reelClipManager) signalWake() {
	select {
	case m.wake <- struct{}{}:
	default:
	}
}

func (m *reelClipManager) putLocked(itemID int64, tier int) {
	old, exists := m.queued[itemID]
	if exists && old <= tier && tier != reelClipTierNow {
		return
	}
	if m.current != nil && m.current.itemID == itemID {
		return
	}
	if exists {
		m.tiers[old] = reelSliceRemove(m.tiers[old], itemID)
	}
	if tier == reelClipTierNow {
		m.tiers[reelClipTierNow] = reelSlicePrepend(m.tiers[reelClipTierNow], itemID)
		for len(m.tiers[reelClipTierNow]) > reelClipNowKeep {
			last := len(m.tiers[reelClipTierNow]) - 1
			demoted := m.tiers[reelClipTierNow][last]
			m.tiers[reelClipTierNow] = m.tiers[reelClipTierNow][:last]
			m.tiers[reelClipTierHome] = reelSlicePrepend(m.tiers[reelClipTierHome], demoted)
			m.queued[demoted] = reelClipTierHome
		}
		if m.current != nil && m.current.tier > reelClipTierNow {
			m.preempt = true
		}
	} else {
		m.tiers[tier] = append(m.tiers[tier], itemID)
	}
	m.queued[itemID] = tier
	m.signalWake()
}

func (m *reelClipManager) put(itemID int64, tier int) {
	m.mu.Lock()
	m.putLocked(itemID, tier)
	m.mu.Unlock()
}

func (m *reelClipManager) popLocked(maxTier int) *reelClipJob {
	if maxTier >= reelClipTierCount {
		maxTier = reelClipTierCount - 1
	}
	for tier := 0; tier <= maxTier; tier++ {
		if len(m.tiers[tier]) > 0 {
			itemID := m.tiers[tier][0]
			m.tiers[tier] = m.tiers[tier][1:]
			delete(m.queued, itemID)
			return &reelClipJob{itemID: itemID, tier: tier}
		}
	}
	return nil
}

func (m *reelClipManager) pop(maxTier int) *reelClipJob {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.popLocked(maxTier)
}

func (m *reelClipManager) requeueFrontLocked(itemID int64, tier int) {
	if _, ok := m.queued[itemID]; ok {
		return
	}
	m.tiers[tier] = reelSlicePrepend(m.tiers[tier], itemID)
	m.queued[itemID] = tier
}

func (m *reelClipManager) pendingLocked() int {
	n := len(m.queued)
	if m.current != nil {
		n++
	}
	return n
}

func (m *reelClipManager) state() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.stateLocked()
}

func (m *reelClipManager) stateLocked() string {
	if m.paused != "" && m.pendingLocked() > 0 {
		return "paused"
	}
	if m.pendingLocked() > 0 || !m.planned {
		return "running"
	}
	return "done"
}

func (m *reelClipManager) clearLocked() {
	for i := range m.tiers {
		m.tiers[i] = nil
	}
	m.queued = map[int64]int{}
}

func (m *reelClipManager) clear() {
	m.mu.Lock()
	m.clearLocked()
	m.mu.Unlock()
}

func (m *reelClipManager) remainingLocked(tiers map[int]bool) int {
	left := 0
	for t := range tiers {
		if t >= 0 && t < reelClipTierCount {
			left += len(m.tiers[t])
		}
	}
	if m.current != nil && tiers[m.current.tier] {
		left++
	}
	return left
}

func (m *reelClipManager) dropLocked(tiers map[int]bool) {
	for t := range tiers {
		if t < 0 || t >= reelClipTierCount {
			continue
		}
		for _, itemID := range m.tiers[t] {
			delete(m.queued, itemID)
		}
		m.tiers[t] = nil
	}
	if m.current != nil && tiers[m.current.tier] {
		m.dropCurrent = true
		m.preempt = true
	}
}

func (m *reelClipManager) drop(tiers map[int]bool) {
	m.mu.Lock()
	m.dropLocked(tiers)
	m.mu.Unlock()
}

const (
	reelClipLoadTranscoding = "transcoding"
	reelClipLoadPlaying     = "playing"
	reelClipLoadIdle        = "idle"
)

func reelClipAllowedTier(load string) int {
	switch load {
	case reelClipLoadTranscoding:
		return -1
	case reelClipLoadPlaying:
		return reelClipTierNow
	default:
		return reelClipTierCount - 1
	}
}

func (a *App) reelClipPlaybackLoad() string {
	now := time.Now()
	fresh := false
	for _, s := range a.activeSessionsSnapshot() {
		s.mu.Lock()
		lastPing := s.LastPing
		tier := s.Tier
		remote := s.Remote
		exportID := s.ExportID
		s.mu.Unlock()
		if now.Sub(lastPing) > 45*time.Second {
			continue
		}
		if exportID != "" && remote {
			continue
		}
		fresh = true
		if tier >= 3 && !remote {
			return reelClipLoadTranscoding
		}
	}
	if fresh {
		return reelClipLoadPlaying
	}
	sessions, meters := a.playActivity.snapshot()
	for _, meter := range meters {
		if meter.Kind == streamKindPlay {
			return reelClipLoadPlaying
		}
	}
	for _, s := range sessions {
		if !s.Paused && now.Sub(s.LastActivity) <= 45*time.Second {
			return reelClipLoadPlaying
		}
	}
	return reelClipLoadIdle
}

func (m *reelClipManager) startWorker() {
	if m.app.reelClipNoWorker {
		return
	}
	m.mu.Lock()
	if m.closed || m.workerRunning {
		m.mu.Unlock()
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	m.workerRunning = true
	m.workerCancel = cancel
	m.workerDone = done
	m.mu.Unlock()
	go m.work(ctx, done)
}

func (m *reelClipManager) shutdown() {
	m.mu.Lock()
	m.closed = true
	cancel := m.workerCancel
	done := m.workerDone
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (m *reelClipManager) work(ctx context.Context, done chan struct{}) {
	defer func() {
		m.mu.Lock()
		if m.workerDone == done {
			m.workerDone = nil
			m.workerCancel = nil
		}
		m.workerRunning = false
		m.mu.Unlock()
		close(done)
	}()
	for {
		if ctx.Err() != nil {
			return
		}
		load := m.app.reelClipPlaybackLoad()
		maxTier := reelClipAllowedTier(load)
		m.mu.Lock()
		job := m.popLocked(maxTier)
		if job == nil {
			if len(m.queued) > 0 {
				if load == reelClipLoadTranscoding {
					m.paused = "library.reels.clips.pausedTranscoding"
				} else {
					m.paused = "library.reels.clips.pausedWatching"
				}
			}
			m.mu.Unlock()
			timer := time.NewTimer(reelClipYieldPoll)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-m.wake:
				timer.Stop()
			case <-timer.C:
			}
			continue
		}
		m.paused = ""
		m.current = job
		m.preempt = false
		m.dropCurrent = false
		runCtx, runCancel := context.WithCancel(ctx)
		m.mu.Unlock()

		err := m.app.reelClipProcess(runCtx, job.itemID, job.tier)
		runCancel()
		stopRequested := ctx.Err() != nil
		m.mu.Lock()
		if errors.Is(err, errReelClipStopped) && !stopRequested {
			if m.dropCurrent {
				m.dropCurrent = false
			} else {
				m.requeueFrontLocked(job.itemID, job.tier)
			}
		}
		m.current = nil
		m.currentTitle = nil
		m.mu.Unlock()
		if stopRequested {
			return
		}
	}
}

func (m *reelClipManager) shouldStop(tier int) func() bool {
	return func() bool {
		m.mu.Lock()
		preempt := m.preempt
		m.mu.Unlock()
		if preempt && tier > reelClipTierNow {
			return true
		}
		return m.app.reelClipPlaybackLoad() == reelClipLoadTranscoding
	}
}

func (a *App) reelClipLibraries(ctx context.Context) (map[int64]string, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, kind FROM library`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var kind string
		if err := rows.Scan(&id, &kind); err != nil {
			return nil, err
		}
		out[id] = kind
	}
	return out, rows.Err()
}

func (a *App) reelClipProcess(ctx context.Context, itemID int64, tier int) error {
	libraries, err := a.reelClipLibraries(ctx)
	if err != nil {
		return err
	}
	libIDs := sortedLibIDs(libraries)
	filesByItem, err := a.reelFilesOf(ctx, []int64{itemID}, libIDs)
	if err != nil {
		return err
	}
	files := filesByItem[itemID]
	if len(files) == 0 {
		a.clips.mu.Lock()
		a.clips.settled[itemID] = true
		a.clips.mu.Unlock()
		return nil
	}
	kind := reelUnitKind(libraries[files[0].LibraryID])
	chosen := reelChooseFile(files, kind)
	if chosen == nil || a.reelClipFailedBefore(chosen) || reelIsStrm(chosen.FilePath) {
		a.clips.mu.Lock()
		a.clips.settled[itemID] = true
		a.clips.mu.Unlock()
		return nil
	}
	ref := reelFileRefFromFile(chosen, kind)
	call := a.reelStartSegmentCall(ref)
	select {
	case <-call.done:
	case <-ctx.Done():
		return errReelClipStopped
	}
	seg := call.seg
	if seg == nil {
		a.clips.mu.Lock()
		a.clips.settled[itemID] = true
		a.clips.mu.Unlock()
		return nil
	}
	if a.reelClipReadyClip(chosen, seg) != nil {
		return nil
	}
	var title string
	err = a.DB.SQL.QueryRowContext(ctx, `SELECT title FROM media_item WHERE id = ?`, itemID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) || title == "" {
		title = i18n.T("zh-Hans", "library.scrape.itemFallback", map[string]any{"id": itemID})
	} else if err != nil {
		return err
	}
	a.clips.mu.Lock()
	a.clips.currentTitle = &title
	a.clips.mu.Unlock()
	_, err = a.reelClipGenerate(ctx, chosen, seg, a.clips.shouldStop(tier))
	if err != nil {
		var ce *reelClipError
		if errors.As(err, &ce) {
			a.reelClipMarkFailed(chosen, ce.Error())
			a.clips.mu.Lock()
			a.clips.failed++
			a.clips.settled[itemID] = true
			a.clips.mu.Unlock()
			return nil
		}
		if errors.Is(err, errReelClipStopped) {
			return err
		}
		return err
	}
	return nil
}

func reelClipPoolKey(video bool) string {
	if video {
		return "video"
	}
	return "film"
}

func (a *App) reelClipHomeItems(ctx context.Context) (map[int64]bool, error) {
	out := map[int64]bool{}
	since := settings.FormatDBTime(time.Now().UTC().Add(-time.Duration(reelClipHomeRecentDay) * 24 * time.Hour))
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT DISTINCT media_item_id FROM playback_state WHERE updated_at >= ?`, since)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		out[id] = true
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	rrows, err := a.DB.SQL.QueryContext(ctx, `SELECT id FROM media_item ORDER BY created_at DESC LIMIT ?`, reelClipHomeRecentAdd)
	if err != nil {
		return nil, err
	}
	for rrows.Next() {
		var id int64
		if err := rrows.Scan(&id); err != nil {
			_ = rrows.Close()
			return nil, err
		}
		out[id] = true
	}
	return out, rrows.Err()
}

func (a *App) reelClipPlanItems(ctx context.Context, video bool) ([]reelClipJob, []int64, error) {
	allLibs, err := a.reelClipLibraries(ctx)
	if err != nil {
		return nil, nil, err
	}
	libraries := map[int64]string{}
	for lid, kind := range allLibs {
		if (kind == "video") == video && (kind == "movie" || kind == "tv" || kind == "video") {
			libraries[lid] = kind
		}
	}
	if len(libraries) == 0 {
		return nil, nil, nil
	}
	pool, err := a.reelTitlePool(ctx, libraries, nil, nil, 0)
	if err != nil {
		return nil, nil, err
	}
	ids := make([]int64, 0, len(pool))
	for _, it := range pool {
		ids = append(ids, it.ItemID)
	}
	ratings, err := a.reelRatingsOf(ctx, ids)
	if err != nil {
		return nil, nil, err
	}
	ordered := weightedReelOrder(pool, ratings, 0)
	home := map[int64]bool{}
	if !video {
		home, err = a.reelClipHomeItems(ctx)
		if err != nil {
			return nil, nil, err
		}
	}
	ready := a.reelClipReadyItemIDs()
	a.clips.mu.Lock()
	settled := make(map[int64]bool, len(a.clips.settled))
	for id := range a.clips.settled {
		settled[id] = true
	}
	a.clips.mu.Unlock()
	tier := reelClipTierLibrary
	if video {
		tier = reelClipTierOther
	}
	todo := make([]reelClipJob, 0, len(ordered))
	for _, it := range ordered {
		if ready[it.ItemID] || settled[it.ItemID] {
			continue
		}
		t := tier
		if !video && home[it.ItemID] {
			t = reelClipTierHome
		}
		todo = append(todo, reelClipJob{itemID: it.ItemID, tier: t})
	}
	poolIDs := make([]int64, 0, len(pool))
	for _, it := range pool {
		poolIDs = append(poolIDs, it.ItemID)
	}
	return todo, poolIDs, nil
}

func (a *App) reelClipEnqueueJob(ctx context.Context, video bool, origin string) (*jobs.Job, bool, error) {
	key := reelClipPoolKey(video)
	subjectKey := "library.reels.clips.subject"
	if video {
		subjectKey = "library.reels.clips.subjectOther"
	}
	dedupe := reelClipJobType + ":" + key
	progress, _ := json.Marshal(jobs.DefaultProgress("library.reels.clips.queued", nil))
	var progressMap map[string]any
	_ = json.Unmarshal(progress, &progressMap)
	job, created, err := a.Jobs.Create(ctx, jobs.CreateArgs{
		JobType:         reelClipJobType,
		SubjectRef:      map[string]any{"message_key": subjectKey, "params": map[string]any{}},
		InputData:       map[string]any{"video": video},
		Resources:       []jobs.ResourceRef{{ResourceType: "reels_clips", ResourceID: key, Relation: "context"}},
		DedupeKey:       &dedupe,
		ConflictPolicy:  "return_existing",
		HandlerRevision: reelClipJobType + ".v1",
		MaxAttempts:     3,
		Priority:        -10,
		Origin:          origin,
		Progress:        progressMap,
	})
	if err != nil {
		return nil, false, err
	}
	a.Dispatcher.Wake()
	return job, created, nil
}

func (a *App) reelClipEnsurePlanned(ctx context.Context, video bool) {
	a.clips.planMu.Lock()
	defer a.clips.planMu.Unlock()
	key := reelClipPoolKey(video)
	a.clips.mu.Lock()
	last, hasLast := a.clips.plannedPools[key]
	userCancelled := a.clips.userCancelled[key]
	a.clips.mu.Unlock()
	if userCancelled || (hasLast && time.Since(last) < reelClipReplanS) {
		return
	}
	a.clips.mu.Lock()
	a.clips.plannedPools[key] = time.Now()
	a.clips.mu.Unlock()
	enabled, err := a.reelClipEnabled(ctx)
	if err != nil || !enabled {
		return
	}
	todo, _, err := a.reelClipPlanItems(ctx, video)
	if err != nil {
		return
	}
	if len(todo) > 0 {
		_, _, _ = a.reelClipEnqueueJob(ctx, video, "system")
	} else {
		a.clips.mu.Lock()
		a.clips.planned = true
		a.clips.mu.Unlock()
	}
}

func (a *App) reelClipRequestNow(ctx context.Context, itemID int64) {
	a.clips.put(itemID, reelClipTierNow)
	a.reelClipEnsurePlanned(ctx, false)
	a.clips.startWorker()
}

func (a *App) reelClipOnFileChanged(ctx context.Context, itemID int64) {
	a.clips.mu.Lock()
	delete(a.clips.settled, itemID)
	a.clips.mu.Unlock()
	a.clips.put(itemID, reelClipTierHome)
	a.clips.startWorker()
}

func (a *App) reelClipEnabled(ctx context.Context) (bool, error) {
	p, err := a.loadPlaybackPolicy(ctx)
	if err != nil {
		return false, err
	}
	return p.ReelClipsEnabled, nil
}

func (a *App) reelClipCancelJobs(ctx context.Context) {
	list, err := a.Jobs.List(ctx, jobs.ListQuery{ActiveOnly: true, JobType: reelClipJobType, Limit: 200})
	if err != nil {
		return
	}
	for _, j := range list {
		_, _, _ = a.Jobs.RequestCancelReason(ctx, j.ID, "system:reel-clips-disabled", "", "library.reels.clips.turnedOff", nil)
	}
}

func (a *App) reelClipStart(ctx context.Context) error {
	a.clips.mu.Lock()
	a.clips.userCancelled = map[string]bool{}
	a.clips.plannedPools["film"] = time.Now()
	a.clips.mu.Unlock()
	_, _, err := a.reelClipEnqueueJob(ctx, false, "user")
	return err
}

func (a *App) reelClipStop(ctx context.Context) {
	a.reelClipCancelJobs(ctx)
	m := a.clips
	m.mu.Lock()
	m.clearLocked()
	m.plannedPools = map[string]time.Time{}
	m.planned = false
	cancel := m.workerCancel
	done := m.workerDone
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (a *App) reelClipDeleteAll(ctx context.Context) map[string]any {
	before := a.reelClipStats()
	a.reelClipStop(ctx)
	_ = os.RemoveAll(a.Cfg.ReelsClipsDir)
	reg := a.clips.reg
	reg.mu.Lock()
	reg.byItem = map[int64]reelClipInfo{}
	reg.failed = map[int64]reelClipSourceStamp{}
	reg.mu.Unlock()
	return before
}

func (a *App) reelClipProgress(poolIDs []int64) map[string]any {
	ready := a.reelClipReadyItemIDs()
	done := 0
	for _, id := range poolIDs {
		if ready[id] {
			done++
		}
	}
	state := a.clips.state()
	if len(poolIDs) > 0 && done >= len(poolIDs) {
		state = "done"
	}
	return map[string]any{"ready": done, "total": len(poolIDs), "state": state}
}

func (a *App) reelClipLibraryProgress(ctx context.Context) (map[string]any, error) {
	allLibs, err := a.reelClipLibraries(ctx)
	if err != nil {
		return nil, err
	}
	libraries := map[int64]string{}
	for lid, kind := range allLibs {
		if kind == "movie" || kind == "tv" {
			libraries[lid] = kind
		}
	}
	var pool []reelPoolItem
	if len(libraries) > 0 {
		pool, err = a.reelTitlePool(ctx, libraries, nil, nil, 0)
		if err != nil {
			return nil, err
		}
	}
	ids := make([]int64, 0, len(pool))
	for _, it := range pool {
		ids = append(ids, it.ItemID)
	}
	return a.reelClipProgress(ids), nil
}

func (a *App) reelClipCleanupOrphans(ctx context.Context, video bool) {
	if video {
		return
	}
	rows, err := a.DB.SQL.QueryContext(ctx, `SELECT id FROM library_file`)
	if err != nil {
		return
	}
	ids := map[int64]bool{}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err == nil {
			ids[id] = true
		}
	}
	_ = rows.Close()
	entries, err := os.ReadDir(a.Cfg.ReelsClipsDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		fileID, err := strconv.ParseInt(entry.Name(), 10, 64)
		if err != nil || ids[fileID] {
			continue
		}
		_ = os.RemoveAll(filepath.Join(a.Cfg.ReelsClipsDir, entry.Name()))
		reg := a.clips.reg
		reg.mu.Lock()
		for itemID, info := range reg.byItem {
			if info.FileID == fileID {
				delete(reg.byItem, itemID)
			}
		}
		reg.mu.Unlock()
	}
}

func (a *App) reelClipRunJob(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
	ctx := jctx.Context()
	video, _ := input["video"].(bool)
	enabled, err := a.reelClipEnabled(ctx)
	if err != nil {
		return nil, err
	}
	if !enabled {
		return storedFieldsFor("library.reels.clips.disabled", nil), nil
	}
	m := a.clips
	key := reelClipPoolKey(video)
	m.mu.Lock()
	delete(m.userCancelled, key)
	m.mu.Unlock()
	todo, pool, err := a.reelClipPlanItems(ctx, video)
	if err != nil {
		return nil, err
	}
	for _, item := range todo {
		m.put(item.itemID, item.tier)
	}
	m.mu.Lock()
	m.planned = true
	m.mu.Unlock()
	m.startWorker()
	a.reelClipCleanupOrphans(ctx, video)
	tiers := map[int]bool{reelClipTierOther: true}
	if !video {
		tiers = map[int]bool{reelClipTierHome: true, reelClipTierLibrary: true}
	}
	members := map[int64]bool{}
	for _, id := range pool {
		members[id] = true
	}
	progress := jctx.CurrentProgress(ctx)
	details, _ := progress["details"].(map[string]any)
	var readyBefore int64
	if details != nil {
		if v, ok := jsonNumberInt64(details["ready_at_start"]); ok {
			readyBefore = v
		} else {
			readyBefore = -1
		}
	} else {
		readyBefore = -1
	}
	if readyBefore < 0 {
		readyNow := a.reelClipReadyItemIDs()
		var n int64
		for id := range members {
			if readyNow[id] {
				n++
			}
		}
		readyBefore = n
	}
	m.mu.Lock()
	failedBefore := m.failed
	m.mu.Unlock()
	lastReady, lastLeft, lastPaused, lastTitle := -1, -1, "", "\x00"
	lastSet := false
	for {
		if jctx.CancelRequested(ctx) {
			m.drop(tiers)
			if en, _ := a.reelClipEnabled(ctx); en {
				m.mu.Lock()
				m.userCancelled[key] = true
				m.mu.Unlock()
			}
			if err := jctx.RaiseIfCancelled(ctx); err != nil {
				return nil, err
			}
			return nil, jobs.ErrCancelled
		}
		readyNow := a.reelClipReadyItemIDs()
		ready := 0
		for id := range members {
			if readyNow[id] {
				ready++
			}
		}
		m.mu.Lock()
		left := m.remainingLocked(tiers)
		paused := ""
		if m.current == nil {
			paused = m.paused
		}
		title := ""
		if m.currentTitle != nil {
			title = *m.currentTitle
		}
		m.mu.Unlock()
		if left == 0 {
			break
		}
		if !lastSet || ready != lastReady || left != lastLeft || paused != lastPaused || title != lastTitle {
			lastSet = true
			lastReady, lastLeft, lastPaused, lastTitle = ready, left, paused, title
			phase := "cutting"
			messageKey := "library.reels.clips.progress"
			params := map[string]any{"ready": ready, "total": len(members)}
			if paused != "" {
				phase = "paused"
				messageKey = "library.reels.clips.paused"
				params = map[string]any{
					"reason": map[string]any{"message_key": paused, "params": map[string]any{}},
					"ready":  ready, "total": len(members),
				}
			}
			cur, tot := ready, len(members)
			message := i18n.T("zh-Hans", messageKey, resolveStoredParams("zh-Hans", params))
			var titleAny any
			if title != "" {
				titleAny = title
			}
			_ = jctx.UpdateProgress(ctx, jobs.ProgressUpdate{
				Mode: "determinate", Phase: phase, Message: message,
				MessageKey: messageKey, MessageParams: params,
				Current: &cur, Total: &tot,
				Details: map[string]any{"remaining": left, "current_title": titleAny, "ready_at_start": readyBefore},
			})
		}
		poll := reelClipJobPoll
		if a.reelClipPoll > 0 {
			poll = a.reelClipPoll
		}
		timer := time.NewTimer(poll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
	readyNow := a.reelClipReadyItemIDs()
	ready := 0
	for id := range members {
		if readyNow[id] {
			ready++
		}
	}
	m.mu.Lock()
	failed := m.failed - failedBefore
	m.mu.Unlock()
	cut := ready - int(readyBefore)
	if cut < 0 {
		cut = 0
	}
	params := map[string]any{"cut": cut, "ready": ready, "total": len(members), "failed": failed}
	fields := storedFieldsFor("library.reels.clips.finished", params)
	out := map[string]any{"ready": ready, "total": len(members), "failed": failed}
	for k, v := range fields {
		out[k] = v
	}
	return out, nil
}

func (a *App) registerReelClipJobHandler() {
	jobs.RegisterHandler(jobs.HandlerDef{
		JobType: reelClipJobType,
		Handler: func(jctx *jobs.Context, input map[string]any) (map[string]any, error) {
			return a.reelClipRunJob(jctx, input)
		},
	})
}

// --- UI preferences (reels.use_clips) ---------------------------------------------

var reelHomeRowIDRe = regexp.MustCompile(`^(up-next|favorites|libraries|genres:(movie|tv)|lib:\d+|kind:(movie|tv|video)|row:[A-Za-z0-9_-]{1,32})$`)

var reelHomeRowSorts = map[string]bool{
	"added_at": true, "release_date": true, "release_date_asc": true, "last_played": true,
	"rating": true, "random": true, "title": true,
}
var reelFavoritesSorts = map[string]bool{
	"unwatched_first": true, "favorited_at": true, "rating": true, "title": true,
}

func reelPrefBool(m map[string]any, key string) (bool, bool) {
	v, present := m[key]
	if !present || v == nil {
		return false, true
	}
	b, ok := v.(bool)
	return b, ok
}

func reelPrefString(m map[string]any, key string, maxLen int) (string, bool) {
	v, present := m[key]
	if !present || v == nil {
		return "", true
	}
	s, ok := v.(string)
	if !ok || (maxLen > 0 && utf8.RuneCountInString(s) > maxLen) {
		return "", false
	}
	return s, true
}

func reelPrefNumberInRange(v any, lo, hi float64) bool {
	var f float64
	switch x := v.(type) {
	case json.Number:
		n, err := x.Float64()
		if err != nil {
			return false
		}
		f = n
	case float64:
		f = x
	case int:
		f = float64(x)
	case int64:
		f = float64(x)
	default:
		return false
	}
	return f >= lo && f <= hi
}

func reelPrefValidateReels(raw any) (bool, bool) {
	if raw == nil {
		return false, true
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return false, false
	}
	use, ok := reelPrefBool(m, "use_clips")
	if !ok {
		return false, false
	}
	return use, true
}

func reelPrefValidateRow(raw any) (map[string]any, bool) {
	row, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	id, ok := row["id"].(string)
	if !ok || !reelHomeRowIDRe.MatchString(id) {
		return nil, false
	}
	if v, present := row["sort"]; present && v != nil {
		s, ok := v.(string)
		if !ok {
			return nil, false
		}
		custom := strings.HasPrefix(id, "row:")
		var allowed map[string]bool
		switch {
		case id == "favorites":
			allowed = reelFavoritesSorts
		case custom || strings.HasPrefix(id, "lib:") || strings.HasPrefix(id, "kind:"):
			allowed = reelHomeRowSorts
		default:
			allowed = map[string]bool{}
		}
		if !allowed[s] {
			return nil, false
		}
	}
	if v, present := row["order"]; present && v != nil {
		s, ok := v.(string)
		if !ok || (s != "asc" && s != "desc") {
			return nil, false
		}
	}
	if _, ok := reelPrefString(row, "name", 40); !ok {
		return nil, false
	}
	for _, key := range []string{"unwatched", "unfinished", "hidden"} {
		if _, ok := reelPrefBool(row, key); !ok {
			return nil, false
		}
	}
	sources := 0
	for _, key := range []string{"library_id", "collection_id"} {
		if v, present := row[key]; present && v != nil {
			n, ok := mapInt64Value(v)
			if !ok || n < 1 {
				return nil, false
			}
			sources++
		}
	}
	if v, present := row["media_kind"]; present && v != nil {
		s, ok := v.(string)
		if !ok || (s != "movie" && s != "tv" && s != "video") {
			return nil, false
		}
		sources++
	}
	custom := strings.HasPrefix(id, "row:")
	if custom && sources != 1 {
		return nil, false
	}
	if !custom && sources != 0 {
		return nil, false
	}
	return row, true
}

func reelPrefValidateFull(raw any) (bool, bool) {
	if raw == nil {
		return false, true
	}
	if !pyTruthy(raw) {
		return false, true
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return false, false
	}
	if v, present := m["language"]; present && v != nil {
		s, ok := v.(string)
		if !ok || (s != "auto" && s != "zh-Hans" && s != "en" && s != "de" && s != "es") {
			return false, false
		}
	}
	if _, ok := reelPrefString(m, "theme", 32); !ok {
		return false, false
	}
	for _, key := range []string{"theme_desktop", "theme_mobile"} {
		if _, ok := reelPrefString(m, key, 32); !ok {
			return false, false
		}
	}
	if v, present := m["sidebar"]; present && v != nil {
		sm, ok := v.(map[string]any)
		if !ok {
			return false, false
		}
		if x, present := sm["transparency"]; present && x != nil && !reelPrefNumberInRange(x, 0, 1) {
			return false, false
		}
		if x, present := sm["brightness"]; present && x != nil && !reelPrefNumberInRange(x, -1, 1) {
			return false, false
		}
		if x, present := sm["depth"]; present && x != nil && !reelPrefNumberInRange(x, 10, 90) {
			return false, false
		}
	}
	if v, present := m["scrim"]; present && v != nil {
		sm, ok := v.(map[string]any)
		if !ok {
			return false, false
		}
		if x, present := sm["blur"]; present && x != nil && !reelPrefNumberInRange(x, 0, 40) {
			return false, false
		}
		if x, present := sm["dark"]; present && x != nil && !reelPrefNumberInRange(x, 0, 1) {
			return false, false
		}
	}
	if v, present := m["nav"]; present && v != nil {
		nm, ok := v.(map[string]any)
		if !ok {
			return false, false
		}
		for _, key := range []string{"order", "hidden"} {
			x, present := nm[key]
			if !present || x == nil {
				continue
			}
			arr, ok := x.([]any)
			if !ok || len(arr) > 64 {
				return false, false
			}
			for _, item := range arr {
				if _, ok := item.(string); !ok {
					return false, false
				}
			}
		}
	}
	if v, present := m["home"]; present && v != nil {
		hm, ok := v.(map[string]any)
		if !ok {
			return false, false
		}
		if rowsRaw, present := hm["rows"]; present && rowsRaw != nil {
			rows, ok := rowsRaw.([]any)
			if !ok || len(rows) > 128 {
				return false, false
			}
			seen := map[string]bool{}
			for _, rowRaw := range rows {
				row, ok := reelPrefValidateRow(rowRaw)
				if !ok {
					return false, false
				}
				id := row["id"].(string)
				if seen[id] {
					return false, false
				}
				seen[id] = true
			}
		}
	}
	if v, present := m["poster_badges"]; present && v != nil {
		pm, ok := v.(map[string]any)
		if !ok {
			return false, false
		}
		for _, key := range []string{"rating", "year", "resolution", "format", "ended", "airing", "chinese_subtitle", "progress", "unwatched", "hover_only"} {
			if _, ok := reelPrefBool(pm, key); !ok {
				return false, false
			}
		}
		if x, present := pm["min_rating"]; present && x != nil && !reelPrefNumberInRange(x, 0, 10) {
			return false, false
		}
	}
	if v, present := m["reels"]; present {
		if _, ok := reelPrefValidateReels(v); !ok {
			return false, false
		}
	}
	use := false
	if v, present := m["reels"]; present && v != nil {
		use, _ = reelPrefValidateReels(v)
	}
	return use, true
}

func reelPrefParseStored(raw any) (bool, bool) {
	if !pyTruthy(raw) {
		return false, true
	}
	if use, ok := reelPrefValidateFull(raw); ok {
		return use, true
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return false, false
	}
	home, ok := m["home"].(map[string]any)
	if !ok {
		return false, false
	}
	rowsRaw, ok := home["rows"].([]any)
	if !ok {
		return false, false
	}
	filtered := make([]any, 0, len(rowsRaw))
	for _, rowRaw := range rowsRaw {
		if row, ok := rowRaw.(map[string]any); ok && row["id"] == "rated" {
			continue
		}
		filtered = append(filtered, rowRaw)
	}
	if len(filtered) == len(rowsRaw) {
		return false, false
	}
	clone := make(map[string]any, len(m))
	for k, v := range m {
		clone[k] = v
	}
	homeClone := make(map[string]any, len(home))
	for k, v := range home {
		homeClone[k] = v
	}
	homeClone["rows"] = filtered
	clone["home"] = homeClone
	return reelPrefValidateFull(clone)
}

func reelClipUseClipsFromRaw(raw any) bool {
	if !pyTruthy(raw) {
		return false
	}
	if use, ok := reelPrefParseStored(raw); ok {
		return use
	}
	if m, ok := raw.(map[string]any); ok {
		if reels, ok := m["reels"].(map[string]any); ok {
			use, valid := reelPrefValidateReels(reels)
			if valid {
				return use
			}
		}
	}
	return false
}

func decodeReelPrefsJSON(text string) (any, bool) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return nil, false
	}
	return raw, true
}

func (a *App) reelMemberPrefersClips(ctx context.Context, p *auth.Principal) (bool, error) {
	if p != nil && p.Kind == "member" {
		var raw sql.NullString
		err := a.DB.SQL.QueryRowContext(ctx, `SELECT ui_prefs FROM member WHERE id = ?`, p.MemberID).Scan(&raw)
		if errors.Is(err, sql.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if !raw.Valid || strings.TrimSpace(raw.String) == "" {
			return false, nil
		}
		parsed, ok := decodeReelPrefsJSON(raw.String)
		if !ok {
			return false, nil
		}
		return reelClipUseClipsFromRaw(parsed), nil
	}
	raw, ok, err := a.Store.GetRaw(ctx, "ui.preferences")
	if err != nil {
		return false, err
	}
	if !ok || strings.TrimSpace(raw) == "" {
		return false, nil
	}
	parsed, ok := decodeReelPrefsJSON(raw)
	if !ok {
		return false, nil
	}
	return reelClipUseClipsFromRaw(parsed), nil
}

type reelClipPolicy struct {
	Allowed   bool `json:"allowed"`
	Preferred bool `json:"preferred"`
	Effective bool `json:"effective"`
}

func (a *App) reelClipEffectivePolicy(ctx context.Context, p *auth.Principal) (reelClipPolicy, error) {
	allowed, err := a.reelClipEnabled(ctx)
	if err != nil {
		return reelClipPolicy{}, err
	}
	preferred, err := a.reelMemberPrefersClips(ctx, p)
	if err != nil {
		return reelClipPolicy{}, err
	}
	return reelClipPolicy{Allowed: allowed, Preferred: preferred, Effective: allowed && preferred}, nil
}

func (a *App) reelClipActiveFor(ctx context.Context, p *auth.Principal, modes map[string]bool) (bool, error) {
	if modes == nil || !modes["clip"] {
		return false, nil
	}
	policy, err := a.reelClipEffectivePolicy(ctx, p)
	if err != nil {
		return false, err
	}
	return policy.Effective, nil
}

// --- HTTP handlers ----------------------------------------------------------------

func (a *App) handleReelClipPolicy(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	policy, err := a.reelClipEffectivePolicy(r.Context(), p)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, policy, "success")
}

func (a *App) handleReelClipStats(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	writeOK(w, a.reelClipStats(), "success")
}

func (a *App) handleReelClipDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	writeOK(w, a.reelClipDeleteAll(r.Context()), "success")
}

func (a *App) handleReelClipStream(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	rawFileID := chi.URLParam(r, "file_id")
	fileID, ok := int64Param(rawFileID)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "file_id"},
			"Input should be a valid integer, unable to parse string as an integer", rawFileID)})
		return
	}
	rawStart := chi.URLParam(r, "start_ms")
	startMS, ok := int64Param(rawStart)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"path", "start_ms"},
			"Input should be a valid integer, unable to parse string as an integer", rawStart)})
		return
	}
	token := r.URL.Query().Get("token")
	if token == "" {
		validationError(w, r, locale, []map[string]any{detail("missing", []string{"query", "token"}, "Field required", nil)})
		return
	}
	payload, valid := a.verifyStreamToken(r.Context(), token)
	if !valid || payload == nil || payload.F != fileID {
		writeAppError(w, r, locale, apperr.NotFound("errors.reels.urlExpired", nil))
		return
	}
	info := a.reelClipForFile(fileID, startMS)
	if info == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.reels.clipExpired", nil))
		return
	}
	path := a.reelClipPath(*info)
	st, err := os.Stat(path)
	if err != nil || !st.Mode().IsRegular() {
		writeAppError(w, r, locale, apperr.NotFound("errors.reels.clipExpired", nil))
		return
	}
	serveFileWithRanges(w, r, path, st.Size(), "video/mp4")
}

// --- feed/preview clip branches ---------------------------------------------------

func (a *App) reelClipFeedPage(ctx context.Context, p *auth.Principal, pool *reelPool, ordered []reelPoolItem, offset, limit int64, seed int64, memberID int64, locale string) (reelFeedResponse, error) {
	a.reelClipEnsurePlanned(ctx, pool.Video)
	ids := make([]int64, 0, len(ordered))
	for _, it := range ordered {
		ids = append(ids, it.ItemID)
	}
	progress := a.reelClipProgress(ids)
	ready := a.reelClipReadyItemIDs()
	window := make([]reelPoolItem, 0, limit)
	index := offset
	for index < int64(len(ordered)) && int64(len(window)) < limit {
		if ready[ordered[index].ItemID] {
			window = append(window, ordered[index])
		}
		index++
	}
	candidates, err := a.reelChooseCandidates(ctx, window, sortedLibIDs(pool.Libraries))
	if err != nil {
		return reelFeedResponse{}, err
	}
	page := make([]reelCandidate, 0, len(candidates))
	infos := map[int64]reelClipInfo{}
	for _, c := range candidates {
		ref := reelFileRefFromFile(c.File, c.Kind)
		seg, hit := a.reelCachedSegment(ref)
		var info *reelClipInfo
		if hit && seg != nil {
			info = a.reelClipReadyClip(c.File, seg)
		}
		if info == nil {
			a.reelClipOnFileChanged(ctx, c.MediaItemID)
			continue
		}
		c.Segment = seg
		infos[info.FileID] = *info
		page = append(page, c)
	}
	hasMore := false
	for i := index; i < int64(len(ordered)); i++ {
		if ready[ordered[i].ItemID] {
			hasMore = true
			break
		}
	}
	items, err := a.reelAssemble(ctx, p, page, memberID, locale, infos)
	if err != nil {
		return reelFeedResponse{}, err
	}
	return reelFeedResponse{Seed: seed, NextOffset: index, HasMore: hasMore, Items: items, Clips: progress}, nil
}

func (a *App) reelClipPreview(ctx context.Context, p *auth.Principal, itemID int64, kind string, files []reelLibraryFile, memberID int64, locale string) (*reelItemView, error) {
	chosen := reelChooseFile(files, kind)
	if chosen == nil {
		return nil, nil
	}
	ref := reelFileRefFromFile(chosen, kind)
	seg, hit := a.reelCachedSegment(ref)
	var info *reelClipInfo
	if hit && seg != nil {
		info = a.reelClipReadyClip(chosen, seg)
	}
	if info == nil {
		if !hit || seg != nil {
			a.reelClipRequestNow(ctx, itemID)
		}
		return nil, nil
	}
	candidate := reelCandidate{MediaItemID: itemID, Kind: kind, File: chosen, Segment: seg}
	items, err := a.reelAssemble(ctx, p, []reelCandidate{candidate}, memberID, locale, map[int64]reelClipInfo{info.FileID: *info})
	if err != nil {
		return nil, err
	}
	if len(items) == 0 {
		return nil, nil
	}
	item := items[0]
	item.Play.Subtitle = nil
	return &item, nil
}
