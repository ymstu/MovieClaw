package httpapi

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
)

var m4SubtitleExts = map[string]bool{".srt": true, ".ass": true, ".ssa": true, ".vtt": true}

var m4LanguageTokens = map[string]string{
	"chs": "chi", "cht": "chi", "zh": "chi", "zh-cn": "chi", "zh-tw": "chi",
	"zh-hans": "chi", "zh-hant": "chi", "chi": "chi", "zho": "chi",
	"简中": "chi", "简体": "chi", "繁中": "chi", "繁体": "chi",
	"中字": "chi", "中英": "chi", "双语": "chi", "简繁": "chi",
	"en": "eng", "eng": "eng", "english": "eng",
	"ja": "jpn", "jp": "jpn", "jpn": "jpn",
	"ko": "kor", "kor": "kor",
	"fr": "fre", "fre": "fre", "fra": "fre",
	"de": "ger", "ger": "ger", "deu": "ger",
	"es": "spa", "spa": "spa",
	"ru": "rus", "rus": "rus",
	"it": "ita", "ita": "ita",
	"pt": "por", "por": "por",
	"th": "tha", "tha": "tha",
	"hin": "hin", "hindi": "hin",
	"ar": "ara", "ara": "ara",
	"yue": "yue", "粤语": "yue", "粤": "yue",
}

var m4PreviewTextCodecs = map[string]bool{
	"srt": true, "subrip": true, "ass": true, "ssa": true,
	"vtt": true, "webvtt": true, "mov_text": true, "text": true,
}

type m4SubtitleEntry struct {
	Filename    string  `json:"filename"`
	Format      string  `json:"format"`
	Language    *string `json:"language"`
	Title       *string `json:"title"`
	Default     bool    `json:"default"`
	Forced      bool    `json:"forced"`
	SDH         bool    `json:"sdh"`
	SizeBytes   int64   `json:"size_bytes"`
	FileMtimeNS int64   `json:"file_mtime_ns"`
}

func m4ParseSubtitleTokens(extra string) (language, title *string, def, forced, sdh bool) {
	tokens := []string{}
	for _, t := range strings.Split(extra, ".") {
		if t != "" {
			tokens = append(tokens, t)
		}
	}
	var titleParts []string
	for i := len(tokens) - 1; i >= 0; i-- {
		token := tokens[i]
		lowered := strings.ToLower(token)
		switch lowered {
		case "default":
			def = true
			continue
		case "forced", "foreign":
			forced = true
			continue
		case "cc", "hi", "sdh":
			sdh = true
			continue
		}
		if lang, ok := m4LanguageTokens[lowered]; ok && language == nil {
			v := lang
			language = &v
			continue
		}
		titleParts = append(titleParts, token)
	}
	if len(titleParts) > 0 {
		for i, j := 0, len(titleParts)-1; i < j; i, j = i+1, j-1 {
			titleParts[i], titleParts[j] = titleParts[j], titleParts[i]
		}
		v := strings.Join(titleParts, ".")
		title = &v
	}
	return
}

func m4MatchSubtitleFilename(videoStem, filename string) (string, bool) {
	ext := strings.ToLower(filepath.Ext(filename))
	if !m4SubtitleExts[ext] {
		return "", false
	}
	stem := strings.TrimSuffix(filename, filepath.Ext(filename))
	lowerStem := strings.ToLower(stem)
	lowerVideo := strings.ToLower(videoStem)
	if len(lowerStem) < len(lowerVideo) || !strings.HasPrefix(lowerStem, lowerVideo) {
		return "", false
	}
	rest := stem[len(videoStem):]
	if rest == "" {
		return "", true
	}
	if !strings.HasPrefix(rest, ".") {
		return "", false
	}
	return rest[1:], true
}

func m4DiscoverExternalSubtitles(videoPath string) []m4SubtitleEntry {
	out := []m4SubtitleEntry{}
	dir := filepath.Dir(videoPath)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	names := make([]string, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		names = append(names, entry.Name())
	}
	sort.Strings(names)
	stem := strings.TrimSuffix(filepath.Base(videoPath), filepath.Ext(videoPath))
	for _, name := range names {
		extra, ok := m4MatchSubtitleFilename(stem, name)
		if !ok {
			continue
		}
		info, err := os.Stat(filepath.Join(dir, name))
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		language, title, def, forced, sdh := m4ParseSubtitleTokens(extra)
		out = append(out, m4SubtitleEntry{
			Filename:    name,
			Format:      strings.ToLower(strings.TrimPrefix(filepath.Ext(name), ".")),
			Language:    language,
			Title:       title,
			Default:     def,
			Forced:      forced,
			SDH:         sdh,
			SizeBytes:   info.Size(),
			FileMtimeNS: info.ModTime().UnixNano(),
		})
	}
	return out
}

func m4ExternalEntries(raw string) []m4SubtitleEntry {
	out := []m4SubtitleEntry{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	if err := json.Unmarshal([]byte(raw), &out); err != nil {
		return []m4SubtitleEntry{}
	}
	if out == nil {
		out = []m4SubtitleEntry{}
	}
	return out
}

func m4UpdateExternalSubtitles(ctx context.Context, a *App, fileID int64, entries []m4SubtitleEntry) error {
	if entries == nil {
		entries = []m4SubtitleEntry{}
	}
	raw, err := json.Marshal(entries)
	if err != nil {
		return err
	}
	_, err = a.DB.SQL.ExecContext(ctx, `UPDATE library_file SET external_subtitles = ?, updated_at = ? WHERE id = ?`,
		string(raw), formatDBNow(), fileID)
	return err
}

// --- subtitle parsing ---

type m4SubtitleEvent struct {
	StartMs int
	EndMs   int
	Text    string
}

type m4SubtitleCue struct {
	StartMs int    `json:"start_ms"`
	EndMs   int    `json:"end_ms"`
	Text    string `json:"text"`
}

func m4ParseTimestampMs(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, false
	}
	hours := 0
	var err error
	if len(parts) == 3 {
		hours, err = strconv.Atoi(parts[0])
		if err != nil || hours < 0 {
			return 0, false
		}
		parts = parts[1:]
	}
	minutes, err := strconv.Atoi(parts[0])
	if err != nil || minutes < 0 {
		return 0, false
	}
	secPart := parts[1]
	frac := ""
	if idx := strings.IndexAny(secPart, ".,"); idx >= 0 {
		frac = secPart[idx+1:]
		secPart = secPart[:idx]
	}
	seconds, err := strconv.Atoi(secPart)
	if err != nil || seconds < 0 {
		return 0, false
	}
	ms := 0
	if frac != "" {
		for _, r := range frac {
			if r < '0' || r > '9' {
				return 0, false
			}
		}
		for len(frac) < 3 {
			frac += "0"
		}
		ms, err = strconv.Atoi(frac[:3])
		if err != nil {
			return 0, false
		}
	}
	return ((hours*60+minutes)*60+seconds)*1000 + ms, true
}

var (
	m4SubTagRe   = regexp.MustCompile(`(?s)<[^>]*>`)
	m4AssTagRe   = regexp.MustCompile(`\{[^}]*\}`)
	m4AssNewRe   = regexp.MustCompile(`\\[Nn]`)
	m4AssSpaceRe = regexp.MustCompile(`\\h`)
)

func m4CleanEventText(text string, preserve bool) string {
	text = strings.TrimSpace(text)
	if !preserve {
		text = strings.ReplaceAll(text, "\n", " ")
	}
	return text
}

func m4ParseSRT(text string, preserve bool) ([]m4SubtitleEvent, error) {
	text = strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\ufeff")
	if strings.TrimSpace(text) == "" {
		return []m4SubtitleEvent{}, nil
	}
	lines := strings.Split(text, "\n")
	var blocks [][]string
	var cur []string
	for _, line := range lines {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	events := []m4SubtitleEvent{}
	timingCount := 0
	for _, block := range blocks {
		timingIdx := -1
		for i, line := range block {
			if strings.Contains(line, "-->") {
				timingIdx = i
				break
			}
		}
		if timingIdx < 0 {
			continue
		}
		timingCount++
		left, right, _ := strings.Cut(block[timingIdx], "-->")
		start, ok1 := m4ParseTimestampMs(left)
		rightFields := strings.Fields(strings.TrimSpace(right))
		if !ok1 || len(rightFields) == 0 {
			return nil, fmt.Errorf("invalid srt timing")
		}
		end, ok2 := m4ParseTimestampMs(rightFields[0])
		if !ok2 {
			return nil, fmt.Errorf("invalid srt timing")
		}
		rawText := strings.Join(block[timingIdx+1:], "\n")
		rawText = m4SubTagRe.ReplaceAllString(rawText, "")
		rawText = m4AssTagRe.ReplaceAllString(rawText, "")
		rawText = html.UnescapeString(rawText)
		plain := m4CleanEventText(rawText, preserve)
		if plain != "" {
			events = append(events, m4SubtitleEvent{StartMs: start, EndMs: end, Text: plain})
		}
	}
	if timingCount == 0 {
		return nil, fmt.Errorf("invalid srt")
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].StartMs < events[j].StartMs })
	return events, nil
}

func m4ParseVTT(text string, preserve bool) ([]m4SubtitleEvent, error) {
	text = strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\ufeff")
	if strings.TrimSpace(text) == "" {
		return []m4SubtitleEvent{}, nil
	}
	lines := strings.Split(text, "\n")
	start := 0
	if len(lines) > 0 && strings.HasPrefix(strings.TrimSpace(lines[0]), "WEBVTT") {
		start = 1
		for start < len(lines) && strings.TrimSpace(lines[start]) != "" {
			start++
		}
	}
	var blocks [][]string
	var cur []string
	for _, line := range lines[start:] {
		if strings.TrimSpace(line) == "" {
			if len(cur) > 0 {
				blocks = append(blocks, cur)
				cur = nil
			}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		blocks = append(blocks, cur)
	}
	events := []m4SubtitleEvent{}
	timingCount := 0
	for _, block := range blocks {
		first := strings.ToUpper(strings.TrimSpace(block[0]))
		if strings.HasPrefix(first, "NOTE") || strings.HasPrefix(first, "STYLE") || strings.HasPrefix(first, "REGION") {
			continue
		}
		timingIdx := -1
		for i, line := range block {
			if strings.Contains(line, "-->") {
				timingIdx = i
				break
			}
		}
		if timingIdx < 0 {
			continue
		}
		timingCount++
		left, right, _ := strings.Cut(block[timingIdx], "-->")
		s, ok1 := m4ParseTimestampMs(left)
		rightFields := strings.Fields(strings.TrimSpace(right))
		if !ok1 || len(rightFields) == 0 {
			return nil, fmt.Errorf("invalid vtt timing")
		}
		e, ok2 := m4ParseTimestampMs(rightFields[0])
		if !ok2 {
			return nil, fmt.Errorf("invalid vtt timing")
		}
		rawText := strings.Join(block[timingIdx+1:], "\n")
		rawText = m4SubTagRe.ReplaceAllString(rawText, "")
		rawText = m4AssTagRe.ReplaceAllString(rawText, "")
		rawText = html.UnescapeString(rawText)
		plain := m4CleanEventText(rawText, preserve)
		if plain != "" {
			events = append(events, m4SubtitleEvent{StartMs: s, EndMs: e, Text: plain})
		}
	}
	if timingCount == 0 {
		return nil, fmt.Errorf("invalid vtt")
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].StartMs < events[j].StartMs })
	return events, nil
}

func m4ParseASSTime(raw string) (int, bool) {
	raw = strings.TrimSpace(raw)
	parts := strings.Split(raw, ":")
	if len(parts) != 3 {
		return 0, false
	}
	h, err1 := strconv.Atoi(parts[0])
	m, err2 := strconv.Atoi(parts[1])
	if err1 != nil || err2 != nil || h < 0 || m < 0 {
		return 0, false
	}
	secParts := strings.SplitN(parts[2], ".", 2)
	sec, err3 := strconv.Atoi(secParts[0])
	if err3 != nil || sec < 0 {
		return 0, false
	}
	ms := 0
	if len(secParts) == 2 {
		frac := secParts[1]
		for _, r := range frac {
			if r < '0' || r > '9' {
				return 0, false
			}
		}
		switch len(frac) {
		case 1:
			frac += "00"
		case 2:
			frac += "0"
		}
		if len(frac) > 3 {
			frac = frac[:3]
		}
		ms, _ = strconv.Atoi(frac)
	}
	return ((h*60+m)*60+sec)*1000 + ms, true
}

func m4ParseASS(text string, preserve bool) ([]m4SubtitleEvent, error) {
	text = strings.TrimPrefix(strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n"), "\ufeff")
	if strings.TrimSpace(text) == "" {
		return []m4SubtitleEvent{}, nil
	}
	lines := strings.Split(text, "\n")
	fields := []string{"layer", "start", "end", "style", "name", "marginl", "marginr", "marginv", "effect", "text"}
	inEvents := false
	sawSection := false
	events := []m4SubtitleEvent{}
	for _, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			sawSection = true
			inEvents = strings.EqualFold(strings.Trim(line, "[]"), "Events")
			continue
		}
		if !inEvents {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "format:") {
			parts := strings.Split(line[len("format:"):], ",")
			for i := range parts {
				parts[i] = strings.ToLower(strings.TrimSpace(parts[i]))
			}
			fields = parts
			continue
		}
		if !strings.HasPrefix(lower, "dialogue:") {
			continue
		}
		body := line[len("dialogue:"):]
		body = strings.TrimLeft(body, " \t")
		parts := strings.SplitN(body, ",", len(fields))
		if len(parts) < len(fields) {
			continue
		}
		startIdx, endIdx, textIdx := -1, -1, -1
		for i, f := range fields {
			switch f {
			case "start":
				startIdx = i
			case "end":
				endIdx = i
			case "text":
				textIdx = i
			}
		}
		if startIdx < 0 || endIdx < 0 || textIdx < 0 {
			continue
		}
		s, ok1 := m4ParseASSTime(parts[startIdx])
		e, ok2 := m4ParseASSTime(parts[endIdx])
		if !ok1 || !ok2 {
			return nil, fmt.Errorf("invalid ass timing")
		}
		rawText := parts[textIdx]
		rawText = m4AssTagRe.ReplaceAllString(rawText, "")
		rawText = m4AssNewRe.ReplaceAllString(rawText, "\n")
		rawText = m4AssSpaceRe.ReplaceAllString(rawText, " ")
		plain := m4CleanEventText(rawText, preserve)
		if plain != "" {
			events = append(events, m4SubtitleEvent{StartMs: s, EndMs: e, Text: plain})
		}
	}
	if !sawSection {
		return nil, fmt.Errorf("invalid ass")
	}
	sort.SliceStable(events, func(i, j int) bool { return events[i].StartMs < events[j].StartMs })
	return events, nil
}

func m4ParseSubtitleText(text, format string, preserve bool) ([]m4SubtitleEvent, error) {
	fmtName := strings.ToLower(strings.TrimSpace(format))
	switch fmtName {
	case "subrip":
		fmtName = "srt"
	case "webvtt":
		fmtName = "vtt"
	case "ssa":
		fmtName = "ass"
	}
	if fmtName == "" {
		trimmed := strings.TrimSpace(strings.TrimPrefix(text, "\ufeff"))
		switch {
		case strings.Contains(trimmed, "[Events]") || strings.Contains(trimmed, "[Script Info]") || strings.Contains(trimmed, "Dialogue:"):
			fmtName = "ass"
		case strings.HasPrefix(strings.ToUpper(trimmed), "WEBVTT"):
			fmtName = "vtt"
		case strings.Contains(trimmed, "-->"):
			fmtName = "srt"
		case trimmed == "":
			return []m4SubtitleEvent{}, nil
		default:
			return nil, fmt.Errorf("unrecognized subtitle format")
		}
	}
	switch fmtName {
	case "srt":
		return m4ParseSRT(text, preserve)
	case "vtt":
		return m4ParseVTT(text, preserve)
	case "ass":
		return m4ParseASS(text, preserve)
	default:
		return nil, fmt.Errorf("unsupported subtitle format %q", format)
	}
}

// --- embedded extraction ---

func m4ExtractionFormat(codec string) string {
	switch strings.ToLower(codec) {
	case "ass", "ssa":
		return "ass"
	case "subrip", "srt", "mov_text", "text", "webvtt", "vtt":
		return "srt"
	case "hdmv_pgs_subtitle", "pgssub", "pgs":
		return "sup"
	}
	return ""
}

func m4ExtractionKey(video string, index int, outPath string) string {
	return fmt.Sprintf("%s|%d|%s", video, index, outPath)
}

func m4FileStampNS(path string) (int64, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	return info.ModTime().UnixNano(), true
}

func m4ProductFresh(outPath, video string) bool {
	stamp, ok := m4FileStampNS(video)
	if !ok {
		return false
	}
	info, err := os.Stat(outPath)
	if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
		return false
	}
	return info.ModTime().UnixNano() > stamp
}

func (a *App) m4KnownExtractionFailed(key string, stamp int64) bool {
	a.subExtractMu.Lock()
	defer a.subExtractMu.Unlock()
	old, ok := a.subExtractFailed[key]
	if !ok {
		return false
	}
	if old != stamp {
		delete(a.subExtractFailed, key)
		return false
	}
	return true
}

func (a *App) m4RememberExtractionFailure(key string, stamp int64) {
	if stamp == 0 {
		return
	}
	a.subExtractMu.Lock()
	a.subExtractFailed[key] = stamp
	a.subExtractMu.Unlock()
}

func (a *App) m4ClearExtractionFailure(key string) {
	a.subExtractMu.Lock()
	delete(a.subExtractFailed, key)
	a.subExtractMu.Unlock()
}

func m4ExtractTimeout(video string) time.Duration {
	size := int64(0)
	if info, err := os.Stat(video); err == nil {
		size = info.Size()
	}
	seconds := float64(size) / (20 * 1024 * 1024)
	if seconds < 120 {
		seconds = 120
	}
	if seconds > 3600 {
		seconds = 3600
	}
	return time.Duration(seconds * float64(time.Second))
}

func (a *App) m4ExtractEmbedded(ctx context.Context, video string, index int, codec, outPath string) bool {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return false
	}
	fmtName := m4ExtractionFormat(codec)
	if fmtName == "" {
		return false
	}
	if _, err := os.Stat(video); err != nil {
		return false
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return false
	}
	tmpPath := filepath.Join(filepath.Dir(outPath), fmt.Sprintf(".%s.%d.part.%s", strings.TrimSuffix(filepath.Base(outPath), filepath.Ext(outPath)), time.Now().UnixNano(), fmtName))
	codecArg := "srt"
	if fmtName == "ass" || fmtName == "sup" {
		codecArg = "copy"
	}
	runCtx, cancel := context.WithTimeout(ctx, m4ExtractTimeout(video))
	defer cancel()
	cmd := procgroup.CommandContext(runCtx, ffmpeg, "-nostdin", "-v", "error", "-y",
		"-i", video, "-map", fmt.Sprintf("0:s:%d", index), "-c:s", codecArg, tmpPath)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err = procgroup.Run(cmd)
	if err == nil {
		info, statErr := os.Stat(tmpPath)
		if statErr != nil || info.Size() <= 0 {
			err = fmt.Errorf("empty subtitle output")
		}
	}
	if err != nil {
		_ = os.Remove(tmpPath)
		log.Printf("embedded subtitle extraction failed: file=%s track=%d: %v %s", video, index, err, strings.TrimSpace(stderr.String()))
		return false
	}
	if err := os.Rename(tmpPath, outPath); err != nil {
		_ = os.Remove(tmpPath)
		return false
	}
	return true
}

func (a *App) m4ScheduleExtraction(video string, index int, codec, outPath string) bool {
	if m4ProductFresh(outPath, video) {
		return false
	}
	stamp, hasStamp := m4FileStampNS(video)
	key := m4ExtractionKey(video, index, outPath)
	if hasStamp && a.m4KnownExtractionFailed(key, stamp) {
		return false
	}
	a.subExtractMu.Lock()
	if a.subExtractInFlight[key] {
		a.subExtractMu.Unlock()
		return true
	}
	a.subExtractInFlight[key] = true
	a.subExtractMu.Unlock()
	a.bgWG.Add(1)
	go func() {
		defer a.bgWG.Done()
		defer func() {
			a.subExtractMu.Lock()
			delete(a.subExtractInFlight, key)
			a.subExtractMu.Unlock()
		}()
		ctx := a.closeCtx
		if ctx == nil {
			ctx = context.Background()
		}
		ok := a.m4ExtractEmbedded(ctx, video, index, codec, outPath)
		if ok {
			a.m4ClearExtractionFailure(key)
		} else if hasStamp {
			a.m4RememberExtractionFailure(key, stamp)
		}
	}()
	return true
}

func (a *App) m4EmbeddedOutPath(fileID int64, index int, fmtName string) string {
	return filepath.Join(a.Cfg.PlaybackSubsCacheDir, fmt.Sprintf("%d.s%d.%s", fileID, index, fmtName))
}

func m4ParseSubtitleStreams(raw string) []map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return nil
	}
	var out []map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&out); err != nil {
		return nil
	}
	return out
}

func m4MapString(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func m4MapBool(m map[string]any, key string) bool {
	if v, ok := m[key].(bool); ok {
		return v
	}
	return false
}

type m4SubtitleCandidate struct {
	Kind     string
	Key      string
	Format   string
	Language *string
	Forced   bool
	SDH      bool
}

func (a *App) m4CandidateForTrack(locale string, f *m4FileRow, track string) (*m4SubtitleCandidate, *apperr.Error) {
	if strings.HasPrefix(track, "embedded:") {
		rawIdx := strings.TrimPrefix(track, "embedded:")
		index, err := strconv.Atoi(rawIdx)
		if err != nil || index < 0 {
			return nil, apperr.NotFound("errors.subtitles.previewInvalidTrack", nil)
		}
		streams := m4ParseSubtitleStreams(f.SubtitleStreams)
		if index >= len(streams) {
			return nil, apperr.NotFound("errors.subtitles.previewEmbeddedMissing", nil)
		}
		raw := streams[index]
		codec := strings.ToLower(m4MapString(raw, "codec"))
		if !m4PreviewTextCodecs[codec] {
			label := strings.ToUpper(codec)
			if label == "" {
				label = i18n.T(locale, "errors.subtitles.previewUnknownFormat", nil)
			}
			return nil, apperr.BadRequest("errors.subtitles.previewGraphic", map[string]any{"format": label})
		}
		var lang *string
		if v, ok := raw["language"].(string); ok && v != "" {
			lang = &v
		}
		return &m4SubtitleCandidate{Kind: "embedded", Key: strconv.Itoa(index), Format: codec,
			Language: lang, Forced: m4MapBool(raw, "forced")}, nil
	}
	if strings.HasPrefix(track, "external:") {
		filename := strings.TrimPrefix(track, "external:")
		if filename == "" {
			return nil, apperr.NotFound("errors.subtitles.previewInvalidTrack", nil)
		}
		var entry *m4SubtitleEntry
		for _, e := range m4ExternalEntries(f.ExternalSubsRaw) {
			if e.Filename == filename {
				cp := e
				entry = &cp
				break
			}
		}
		if entry == nil {
			return nil, apperr.NotFound("errors.subtitles.previewExternalMissing", nil)
		}
		fmtName := strings.ToLower(entry.Format)
		if fmtName == "" {
			fmtName = strings.ToLower(strings.TrimPrefix(filepath.Ext(filename), "."))
		}
		return &m4SubtitleCandidate{Kind: "external", Key: filename, Format: fmtName,
			Language: entry.Language, Forced: entry.Forced, SDH: entry.SDH}, nil
	}
	return nil, apperr.NotFound("errors.subtitles.previewInvalidTrack", nil)
}

func (a *App) m4LoadCandidateEvents(ctx context.Context, f *m4FileRow, cand *m4SubtitleCandidate, preserve, wait bool) ([]m4SubtitleEvent, bool, error) {
	if cand.Kind == "external" {
		path := filepath.Join(filepath.Dir(f.FilePath), cand.Key)
		raw, err := os.ReadFile(path)
		if err != nil {
			return nil, false, err
		}
		text := jfDecodeSubtitleText(raw)
		events, err := m4ParseSubtitleText(text, "", preserve)
		return events, false, err
	}
	index, err := strconv.Atoi(cand.Key)
	if err != nil || index < 0 {
		return nil, false, fmt.Errorf("invalid track")
	}
	fmtName := m4ExtractionFormat(cand.Format)
	if fmtName == "" {
		return nil, false, fmt.Errorf("unsupported track")
	}
	outPath := a.m4EmbeddedOutPath(f.ID, index, fmtName)
	readArtifact := func() ([]m4SubtitleEvent, bool, error) {
		raw, err := os.ReadFile(outPath)
		if err != nil {
			return nil, false, err
		}
		text := jfDecodeSubtitleText(raw)
		events, err := m4ParseSubtitleText(text, fmtName, preserve)
		return events, false, err
	}
	if m4ProductFresh(outPath, f.FilePath) {
		return readArtifact()
	}
	stamp, hasStamp := m4FileStampNS(f.FilePath)
	key := m4ExtractionKey(f.FilePath, index, outPath)
	if hasStamp && a.m4KnownExtractionFailed(key, stamp) {
		return nil, false, fmt.Errorf("extraction previously failed")
	}
	if wait {
		if a.m4ExtractEmbedded(ctx, f.FilePath, index, cand.Format, outPath) {
			return readArtifact()
		}
		return nil, false, fmt.Errorf("extraction failed")
	}
	if a.m4ScheduleExtraction(f.FilePath, index, cand.Format, outPath) {
		return nil, true, nil
	}
	return nil, false, fmt.Errorf("extraction unavailable")
}

type m4SubtitlePreviewView struct {
	Track        string          `json:"track"`
	Format       *string         `json:"format"`
	EventCount   int             `json:"event_count"`
	Cues         []m4SubtitleCue `json:"cues"`
	Pending      *string         `json:"pending"`
	RetryAfterMs int             `json:"retry_after_ms"`
}

func (a *App) handleSubtitlePreview(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	q := r.URL.Query()
	if _, present := q["track"]; !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"query", "track"}, "Field required", nil),
		})
		return
	}
	track := q.Get("track")
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
		return
	}
	f, err := a.m4LoadFile(r.Context(), fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
		return
	}
	if !a.m4CheckFileVisibility(w, r, locale, p, f, "errors.library.configMissing") {
		return
	}
	cand, appErr := a.m4CandidateForTrack(locale, f, track)
	if appErr != nil {
		writeAppError(w, r, locale, appErr)
		return
	}
	events, pending, loadErr := a.m4LoadCandidateEvents(r.Context(), f, cand, true, false)
	if pending {
		msg := i18n.T(locale, "library.subtitlePreview.pending", nil)
		var formatPtr *string
		if cand.Format != "" {
			v := cand.Format
			formatPtr = &v
		}
		writeOK(w, m4SubtitlePreviewView{
			Track: track, Format: formatPtr, EventCount: 0, Cues: []m4SubtitleCue{},
			Pending: &msg, RetryAfterMs: 2500,
		}, "success")
		return
	}
	if loadErr != nil {
		log.Printf("subtitle preview failed: file_id=%d track=%s: %v", fileID, track, loadErr)
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.previewUnreadable", nil))
		return
	}
	cues := make([]m4SubtitleCue, 0, len(events))
	for _, ev := range events {
		cues = append(cues, m4SubtitleCue(ev))
	}
	var formatPtr *string
	if cand.Format != "" {
		v := cand.Format
		formatPtr = &v
	}
	writeOK(w, m4SubtitlePreviewView{
		Track: track, Format: formatPtr, EventCount: len(cues), Cues: cues,
		Pending: nil, RetryAfterMs: 2500,
	}, "success")
}

// --- subtitle delete ---

func pythonReprString(s string) string {
	var b strings.Builder
	b.WriteByte('\'')
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '\'':
			b.WriteString(`\'`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	b.WriteByte('\'')
	return b.String()
}

func m4FilenameInvalid(filename string) bool {
	return strings.Contains(filename, "/") || strings.Contains(filename, "\\") || strings.HasPrefix(filename, ".")
}

func (a *App) handleSubtitleDelete(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	q := r.URL.Query()
	if _, present := q["filename"]; !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"query", "filename"}, "Field required", nil),
		})
		return
	}
	filename := q.Get("filename")
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
		return
	}
	f, err := a.m4LoadFile(r.Context(), fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.fileMissing", nil))
		return
	}
	if m4FilenameInvalid(filename) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.filenameInvalid", map[string]any{"name": pythonReprString(filename)}))
		return
	}
	video := f.FilePath
	stem := strings.TrimSuffix(filepath.Base(video), filepath.Ext(video))
	if _, ok := m4MatchSubtitleFilename(stem, filename); !ok {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.deleteNotAttached", map[string]any{
			"subtitle": filename, "video": filepath.Base(video),
		}))
		return
	}
	path := filepath.Join(filepath.Dir(video), filename)
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			writeAppError(w, r, locale, apperr.NotFound("errors.subtitles.fileOffDisk", map[string]any{"path": path}))
			return
		}
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.deleteFailed", map[string]any{"path": path, "error": err.Error()}))
		return
	}
	if !info.Mode().IsRegular() {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.deleteFailed", map[string]any{"path": path, "error": "not a regular file"}))
		return
	}
	freed := info.Size()
	if err := os.Remove(path); err != nil {
		if os.IsNotExist(err) {
			writeAppError(w, r, locale, apperr.NotFound("errors.subtitles.fileOffDisk", map[string]any{"path": path}))
			return
		}
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.deleteFailed", map[string]any{"path": path, "error": err.Error()}))
		return
	}
	entries := m4DiscoverExternalSubtitles(video)
	if err := m4UpdateExternalSubtitles(r.Context(), a, fileID, entries); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{"path": path, "freed_bytes": freed},
		i18n.T(locale, "library.operations.subtitleDeleted", map[string]any{"filename": filename}))
}

// --- timing calibration ---

type m4CalibrationWindow struct {
	Start    float64
	Duration float64
}

func m4CalibrationWindows(runtime int) []m4CalibrationWindow {
	if runtime <= 0 {
		return nil
	}
	if runtime <= 6*120 {
		return []m4CalibrationWindow{{Start: 0, Duration: float64(runtime)}}
	}
	usable := float64(runtime) * 0.9
	step := usable / 6
	out := make([]m4CalibrationWindow, 0, 6)
	for i := 0; i < 6; i++ {
		out = append(out, m4CalibrationWindow{
			Start:    float64(runtime)*0.05 + float64(i)*step,
			Duration: 120,
		})
	}
	return out
}

func m4AudioIndex(raw string) int {
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return 0
	}
	var streams []map[string]any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&streams); err != nil || len(streams) == 0 {
		return 0
	}
	if m4MapString(streams[0], "codec") != "" {
		return 0
	}
	langPtr := func(m map[string]any, key string) *string {
		if v, ok := m[key].(string); ok {
			return &v
		}
		return nil
	}
	language := langPtr(streams[0], "language")
	for i := 1; i < len(streams); i++ {
		if m4MapString(streams[i], "codec") == "" {
			continue
		}
		other := langPtr(streams[i], "language")
		langUnknown := language == nil || *language == "und"
		otherOK := other == nil || *other == "und" || (language != nil && *other == *language)
		if langUnknown || otherOK {
			return i
		}
	}
	return 0
}

func m4ExtractPCM(ctx context.Context, video string, start, duration float64, audio int) []byte {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := procgroup.CommandContext(runCtx, ffmpeg, "-nostdin", "-v", "error",
		"-ss", strconv.FormatFloat(start, 'f', -1, 64),
		"-t", strconv.FormatFloat(duration, 'f', -1, 64),
		"-i", video, "-map", fmt.Sprintf("0:a:%d", audio),
		"-ac", "1", "-ar", "16000", "-f", "s16le", "-")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := procgroup.Run(cmd); err != nil {
		return nil
	}
	if stdout.Len() < 16000 {
		return nil
	}
	return stdout.Bytes()
}

func m4SpeechIntervals(pcm []byte) [][2]int {
	const frame = 512
	samples := len(pcm) / 2
	nFrames := samples / frame
	if nFrames == 0 {
		return nil
	}
	rms := make([]float64, nFrames)
	for i := 0; i < nFrames; i++ {
		sum := 0.0
		base := i * frame * 2
		for j := 0; j < frame; j++ {
			v := float64(int16(binary.LittleEndian.Uint16(pcm[base+j*2:]))) / 32768.0
			sum += v * v
		}
		rms[i] = math.Sqrt(sum / float64(frame))
	}
	sorted := make([]float64, nFrames)
	copy(sorted, rms)
	sort.Float64s(sorted)
	idx := 0.2 * float64(nFrames-1)
	lo := int(math.Floor(idx))
	hi := int(math.Ceil(idx))
	floorVal := sorted[lo] + (sorted[hi]-sorted[lo])*(idx-float64(lo))
	threshold := math.Max(floorVal*3.0, 0.01)
	const frameMs = 512.0 * 1000.0 / 16000.0
	var raw [][2]int
	start := -1
	for i := 0; i < nFrames; i++ {
		hit := rms[i] > threshold
		if hit && start < 0 {
			start = int(float64(i) * frameMs)
		} else if !hit && start >= 0 {
			raw = append(raw, [2]int{start, int(float64(i) * frameMs)})
			start = -1
		}
	}
	if start >= 0 {
		raw = append(raw, [2]int{start, int(float64(nFrames) * frameMs)})
	}
	merged := make([][2]int, 0, len(raw))
	for _, iv := range raw {
		if len(merged) > 0 && iv[0]-merged[len(merged)-1][1] <= 300 {
			merged[len(merged)-1][1] = iv[1]
		} else {
			merged = append(merged, iv)
		}
	}
	return merged
}

func m4AudioReferenceIntervals(ctx context.Context, f *m4FileRow, events []m4SubtitleEvent) [][2]int {
	runtime := 0
	if f.DurationSeconds != nil && *f.DurationSeconds != 0 {
		runtime = *f.DurationSeconds
	} else if len(events) > 0 {
		maxEnd := 0
		for _, ev := range events {
			if ev.EndMs > maxEnd {
				maxEnd = ev.EndMs
			}
		}
		runtime = maxEnd / 1000
	}
	windows := m4CalibrationWindows(runtime)
	if len(windows) == 0 {
		return nil
	}
	audio := m4AudioIndex(f.AudioStreamsRaw)
	var intervals [][2]int
	for _, win := range windows {
		pcm := m4ExtractPCM(ctx, f.FilePath, win.Start, win.Duration, audio)
		if pcm == nil {
			if len(intervals) > 0 {
				return intervals
			}
			return nil
		}
		speech := m4SpeechIntervals(pcm)
		base := int(win.Start * 1000)
		for _, iv := range speech {
			intervals = append(intervals, [2]int{iv[0] + base, iv[1] + base})
		}
	}
	if len(intervals) == 0 {
		return nil
	}
	return intervals
}

func m4CalibrationCoverage(runtime int) [][2]int {
	windows := m4CalibrationWindows(runtime)
	out := make([][2]int, 0, len(windows))
	for _, win := range windows {
		out = append(out, [2]int{int(win.Start * 1000), int((win.Start + win.Duration) * 1000)})
	}
	return out
}

func m4Rasterize(intervals [][2]int, totalMs int) []float64 {
	n := totalMs/10 + 1
	if n < 0 {
		n = 0
	}
	signal := make([]float64, n)
	for _, iv := range intervals {
		a := iv[0] / 10
		if iv[0] < 0 {
			a = 0
		}
		b := iv[1]/10 + 1
		if iv[1] < 0 {
			b = 0
		}
		if a < 0 {
			a = 0
		}
		if b > n {
			b = n
		}
		if b > a {
			for i := a; i < b; i++ {
				signal[i] = 1
			}
		}
	}
	return signal
}

func m4FFT(a []complex128, invert bool) {
	n := len(a)
	for i, j := 1, 0; i < n; i++ {
		bit := n >> 1
		for ; j&bit != 0; bit >>= 1 {
			j ^= bit
		}
		j ^= bit
		if i < j {
			a[i], a[j] = a[j], a[i]
		}
	}
	for length := 2; length <= n; length <<= 1 {
		ang := 2 * math.Pi / float64(length)
		if invert {
			ang = -ang
		}
		wlen := complex(math.Cos(ang), math.Sin(ang))
		half := length / 2
		for i := 0; i < n; i += length {
			w := complex(1, 0)
			for j := 0; j < half; j++ {
				u := a[i+j]
				v := a[i+j+half] * w
				a[i+j] = u + v
				a[i+j+half] = u - v
				w *= wlen
			}
		}
	}
	if invert {
		inv := complex(1/float64(n), 0)
		for i := range a {
			a[i] *= inv
		}
	}
}

func m4BestOffset(reference, candidate []float64, coverage [][2]int) (int, float64) {
	n := len(reference)
	if len(candidate) > n {
		n = len(candidate)
	}
	if n == 0 {
		return 0, 0
	}
	rawRef := make([]float64, n)
	rawCand := make([]float64, n)
	copy(rawRef, reference)
	copy(rawCand, candidate)
	ref := rawRef
	cand := rawCand
	var refActive []bool
	if len(coverage) > 0 {
		const padding = 120000
		sampled := make([][2]int, 0, len(coverage))
		for _, c := range coverage {
			s := c[0] - padding
			if s < 0 {
				s = 0
			}
			sampled = append(sampled, [2]int{s, c[1] + padding})
		}
		signalEnd := (n - 1) * 10
		if signalEnd < 0 {
			signalEnd = 0
		}
		refMask := m4Rasterize(coverage, signalEnd)
		candMask := m4Rasterize(sampled, signalEnd)
		active := make([]bool, n)
		anyRef, anyCand := false, false
		for i := 0; i < n; i++ {
			if i < len(refMask) && refMask[i] != 0 {
				active[i] = true
				anyRef = true
			}
			if i < len(candMask) && candMask[i] != 0 {
				anyCand = true
			}
		}
		if anyRef && anyCand {
			refActive = active
			refMean, refCount := 0.0, 0
			candMean, candCount := 0.0, 0
			for i := 0; i < n; i++ {
				if i < len(refMask) && refMask[i] != 0 {
					refMean += rawRef[i]
					refCount++
				}
				if i < len(candMask) && candMask[i] != 0 {
					candMean += rawCand[i]
					candCount++
				}
			}
			refMean /= float64(refCount)
			candMean /= float64(candCount)
			ref = make([]float64, n)
			cand = make([]float64, n)
			for i := 0; i < n; i++ {
				if i < len(refMask) {
					ref[i] = (rawRef[i] - refMean) * refMask[i]
				}
				if i < len(candMask) {
					cand[i] = (rawCand[i] - candMean) * candMask[i]
				}
			}
		}
	} else {
		refMean, candMean := 0.0, 0.0
		for i := 0; i < n; i++ {
			refMean += ref[i]
			candMean += cand[i]
		}
		refMean /= float64(n)
		candMean /= float64(n)
		ref = make([]float64, n)
		cand = make([]float64, n)
		for i := 0; i < n; i++ {
			ref[i] = rawRef[i] - refMean
			cand[i] = rawCand[i] - candMean
		}
	}
	needed := 2*n - 1
	size := 1
	for size < needed {
		size <<= 1
	}
	fr := make([]complex128, size)
	fc := make([]complex128, size)
	for i := 0; i < n; i++ {
		fr[i] = complex(ref[i], 0)
		fc[i] = complex(cand[i], 0)
	}
	m4FFT(fr, false)
	m4FFT(fc, false)
	for i := range fr {
		fr[i] *= complex(real(fc[i]), -imag(fc[i]))
	}
	m4FFT(fr, true)
	maxShift := 12000
	if len(reference)-1 < maxShift {
		maxShift = len(reference) - 1
	}
	if len(candidate)-1 < maxShift {
		maxShift = len(candidate) - 1
	}
	if maxShift <= 0 {
		return 0, 0
	}
	values := make([]float64, 0, 2*maxShift+1)
	for i := 0; i <= maxShift; i++ {
		values = append(values, real(fr[i]))
	}
	for i := size - maxShift; i < size; i++ {
		values = append(values, real(fr[i]))
	}
	peak := 0
	for i := 1; i < len(values); i++ {
		if values[i] > values[peak] {
			peak = i
		}
	}
	lag := peak
	if peak > maxShift {
		lag = peak - 2*maxShift - 1
	}
	if refActive != nil {
		shifted := make([]float64, n)
		if lag >= 0 {
			copy(shifted[lag:], rawCand[:n-lag])
		} else if n+lag > 0 {
			copy(shifted[:n+lag], rawCand[-lag:])
		}
		refVals := make([]float64, 0)
		candVals := make([]float64, 0)
		for i := 0; i < n; i++ {
			if refActive[i] {
				refVals = append(refVals, rawRef[i])
				candVals = append(candVals, shifted[i])
			}
		}
		refMean, candMean := 0.0, 0.0
		for i := range refVals {
			refMean += refVals[i]
			candMean += candVals[i]
		}
		refMean /= float64(len(refVals))
		candMean /= float64(len(candVals))
		sumRef, sumCand, sumProd := 0.0, 0.0, 0.0
		for i := range refVals {
			rv := refVals[i] - refMean
			cv := candVals[i] - candMean
			sumRef += rv * rv
			sumCand += cv * cv
			sumProd += rv * cv
		}
		denom := math.Sqrt(sumRef * sumCand)
		if denom == 0 {
			denom = 1
		}
		return lag * 10, sumProd / denom
	}
	sumRef, sumCand := 0.0, 0.0
	for i := 0; i < n; i++ {
		sumRef += ref[i] * ref[i]
		sumCand += cand[i] * cand[i]
	}
	denom := math.Sqrt(sumRef * sumCand)
	if denom == 0 {
		denom = 1
	}
	return lag * 10, values[peak] / denom
}

type m4Calibration struct {
	Scale    float64
	OffsetMs int
	Score    float64
}

func m4EstimateCalibration(reference, subtitle [][2]int, coverage [][2]int) *m4Calibration {
	if len(reference) == 0 || len(subtitle) == 0 {
		return nil
	}
	total := 0
	for _, iv := range reference {
		if iv[1] > total {
			total = iv[1]
		}
	}
	for _, iv := range subtitle {
		if iv[1] > total {
			total = iv[1]
		}
	}
	total += 1000
	refSignal := m4Rasterize(reference, total)
	scales := []float64{1.0, 25 / 23.976, 23.976 / 25, 24.0 / 25, 25 / 24, 24 / 23.976, 23.976 / 24}
	var best *m4Calibration
	for _, scale := range scales {
		scaled := make([][2]int, len(subtitle))
		for i, iv := range subtitle {
			scaled[i] = [2]int{int(float64(iv[0]) * scale), int(float64(iv[1]) * scale)}
		}
		offset, score := m4BestOffset(refSignal, m4Rasterize(scaled, total), coverage)
		if best == nil || score > best.Score {
			best = &m4Calibration{Scale: scale, OffsetMs: offset, Score: score}
		}
	}
	return best
}

func m4ApplyCalibration(events []m4SubtitleEvent, cal *m4Calibration) []m4SubtitleEvent {
	out := make([]m4SubtitleEvent, 0, len(events))
	for _, ev := range events {
		ns := int(float64(ev.StartMs)*cal.Scale) + cal.OffsetMs
		if ns < 0 {
			ns = 0
		}
		ne := int(float64(ev.EndMs)*cal.Scale) + cal.OffsetMs
		if ne < ns {
			ne = ns
		}
		out = append(out, m4SubtitleEvent{StartMs: ns, EndMs: ne, Text: ev.Text})
	}
	return out
}

// --- calibration reference candidates ---

type m4RefCandidate struct {
	Candidate  m4SubtitleCandidate
	Provenance string
	LangRank   int
	SDH        bool
	ProvRank   int
	Embedded   bool
	Forced     bool
	Order      int
}

func m4NormalizeLanguage(raw *string) *string {
	if raw == nil || *raw == "" {
		return nil
	}
	lower := strings.ToLower(*raw)
	if mapped, ok := m4LanguageTokens[lower]; ok {
		return &mapped
	}
	return &lower
}

func m4ExternalProvenance(entry m4SubtitleEntry) string {
	title := ""
	if entry.Title != nil {
		title = *entry.Title
	}
	marker := strings.ToLower(title + "." + entry.Filename)
	switch {
	case strings.Contains(marker, "ai-bilingual-"):
		return "ai_bilingual"
	case strings.Contains(marker, ".ai-") || strings.HasPrefix(marker, "ai-") || strings.Contains(marker, ".ai."):
		return "ai"
	case strings.Contains(marker, "pgs-ocr"):
		return "pgs_ocr"
	case strings.HasPrefix(marker, "asr.") || strings.Contains(marker, ".asr."):
		return "asr"
	}
	return "original"
}

func m4RefRankCandidates(f *m4FileRow) []m4RefCandidate {
	var out []m4RefCandidate
	order := 0
	for idx, raw := range m4ParseSubtitleStreams(f.SubtitleStreams) {
		codec := strings.ToLower(m4MapString(raw, "codec"))
		var lang *string
		if v, ok := raw["language"].(string); ok && v != "" {
			lang = &v
		}
		cand := m4SubtitleCandidate{Kind: "embedded", Key: strconv.Itoa(idx), Format: codec,
			Language: m4NormalizeLanguage(lang), Forced: m4MapBool(raw, "forced")}
		rank := 0
		if cand.Language != nil && *cand.Language == "eng" {
			rank = 1
		}
		out = append(out, m4RefCandidate{Candidate: cand, Provenance: "original", LangRank: rank,
			SDH: false, ProvRank: 5, Embedded: true, Forced: cand.Forced, Order: order})
		order++
	}
	for _, entry := range m4ExternalEntries(f.ExternalSubsRaw) {
		if entry.Filename == "" {
			continue
		}
		cand := m4SubtitleCandidate{Kind: "external", Key: entry.Filename, Format: strings.ToLower(entry.Format),
			Language: m4NormalizeLanguage(entry.Language), Forced: entry.Forced, SDH: entry.SDH}
		prov := m4ExternalProvenance(entry)
		provRank := map[string]int{"original": 4, "pgs_ocr": 3, "asr": 2, "ai": 1, "ai_bilingual": 0}[prov]
		if _, ok := map[string]int{"original": 4, "pgs_ocr": 3, "asr": 2, "ai": 1, "ai_bilingual": 0}[prov]; !ok {
			provRank = 1
		}
		rank := 0
		if cand.Language != nil && *cand.Language == "eng" {
			rank = 1
		}
		out = append(out, m4RefCandidate{Candidate: cand, Provenance: prov, LangRank: rank,
			SDH: cand.SDH, ProvRank: provRank, Embedded: false, Forced: cand.Forced, Order: order})
		order++
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.LangRank != b.LangRank {
			return a.LangRank > b.LangRank
		}
		an, bn := 0, 0
		if !a.SDH {
			an = 1
		}
		if !b.SDH {
			bn = 1
		}
		if an != bn {
			return an > bn
		}
		if a.ProvRank != b.ProvRank {
			return a.ProvRank > b.ProvRank
		}
		if a.Embedded != b.Embedded {
			return a.Embedded
		}
		return a.Order < b.Order
	})
	return out
}

func (a *App) m4SubtitleReferenceIntervals(ctx context.Context, f *m4FileRow, excludeFilename string) ([][2]int, map[string]any) {
	for _, rc := range m4RefRankCandidates(f) {
		if rc.Forced {
			continue
		}
		if rc.Candidate.Kind == "external" && rc.Candidate.Key == excludeFilename {
			continue
		}
		events, _, err := a.m4LoadCandidateEvents(ctx, f, &rc.Candidate, false, true)
		if err != nil || len(events) < 50 {
			continue
		}
		intervals := make([][2]int, 0, len(events))
		for _, ev := range events {
			intervals = append(intervals, [2]int{ev.StartMs, ev.EndMs})
		}
		identity := rc.Candidate.Key
		known := "no"
		language := ""
		if rc.Candidate.Language != nil && *rc.Candidate.Language != "" {
			known = "yes"
			language = *rc.Candidate.Language
		}
		desc := storedFieldsFor("library.subtitleCalibration.reference", map[string]any{
			"kind": rc.Candidate.Kind, "identity": identity, "known": known,
			"language": language, "format": rc.Candidate.Format,
		})
		return intervals, desc
	}
	return nil, nil
}

type m4CalibrateResult struct {
	OK         bool           `json:"ok"`
	Message    string         `json:"message"`
	Scale      *float64       `json:"scale"`
	OffsetMs   *int           `json:"offset_ms"`
	Score      *float64       `json:"score"`
	MessageKey *string        `json:"message_key"`
	Params     map[string]any `json:"params"`
}

func (a *App) m4CalibrationResponse(w http.ResponseWriter, r *http.Request, locale, key string, params map[string]any, ok bool,
	scale *float64, offsetMs *int, score *float64) {
	msg := i18n.T(locale, key, resolveStoredParams(locale, params))
	if params == nil {
		params = map[string]any{}
	}
	k := key
	writeOK(w, m4CalibrateResult{OK: ok, Message: msg, Scale: scale, OffsetMs: offsetMs, Score: score,
		MessageKey: &k, Params: params}, msg)
}

func m4FormatSRTTime(ms int) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d,%03d", h, m, s, ms)
}

func m4WriteFileAtomic(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".part"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, path)
}

func m4WriteSRT(events []m4SubtitleEvent, path string) error {
	var b strings.Builder
	for i, ev := range events {
		if i > 0 {
			b.WriteString("\n")
		}
		text := strings.ReplaceAll(ev.Text, "\n", `\N`)
		fmt.Fprintf(&b, "%d\n%s --> %s\n%s\n", i+1, m4FormatSRTTime(ev.StartMs), m4FormatSRTTime(ev.EndMs), text)
	}
	return m4WriteFileAtomic(path, []byte(b.String()))
}

func m4FormatVTTTime(ms int) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	ms %= 1000
	return fmt.Sprintf("%02d:%02d:%02d.%03d", h, m, s, ms)
}

func m4FormatASSTime(ms int) string {
	if ms < 0 {
		ms = 0
	}
	h := ms / 3600000
	ms %= 3600000
	m := ms / 60000
	ms %= 60000
	s := ms / 1000
	cs := (ms % 1000) / 10
	return fmt.Sprintf("%d:%02d:%02d.%02d", h, m, s, cs)
}

func m4ShiftVTT(text string, cal *m4Calibration) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if !strings.Contains(line, "-->") {
			continue
		}
		left, right, _ := strings.Cut(line, "-->")
		s, ok := m4ParseTimestampMs(left)
		if !ok {
			continue
		}
		fields := strings.Fields(strings.TrimSpace(right))
		if len(fields) == 0 {
			continue
		}
		e, ok := m4ParseTimestampMs(fields[0])
		if !ok {
			continue
		}
		ns := int(float64(s)*cal.Scale) + cal.OffsetMs
		if ns < 0 {
			ns = 0
		}
		ne := int(float64(e)*cal.Scale) + cal.OffsetMs
		if ne < ns {
			ne = ns
		}
		suffix := ""
		if len(fields) > 1 {
			suffix = " " + strings.Join(fields[1:], " ")
		}
		lines[i] = m4FormatVTTTime(ns) + " --> " + m4FormatVTTTime(ne) + suffix
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func m4ShiftASS(text string, cal *m4Calibration) string {
	text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\r", "\n")
	lines := strings.Split(text, "\n")
	fields := []string{"layer", "start", "end", "style", "name", "marginl", "marginr", "marginv", "effect", "text"}
	inEvents := false
	for li, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			inEvents = strings.EqualFold(strings.Trim(line, "[]"), "Events")
			continue
		}
		if !inEvents {
			continue
		}
		lower := strings.ToLower(line)
		if strings.HasPrefix(lower, "format:") {
			parts := strings.Split(line[len("format:"):], ",")
			for i := range parts {
				parts[i] = strings.ToLower(strings.TrimSpace(parts[i]))
			}
			fields = parts
			continue
		}
		if !strings.HasPrefix(lower, "dialogue:") {
			continue
		}
		colon := strings.Index(rawLine, ":")
		prefix := rawLine[:colon+1]
		body := strings.TrimLeft(rawLine[colon+1:], " \t")
		parts := strings.SplitN(body, ",", len(fields))
		if len(parts) < len(fields) {
			continue
		}
		startIdx, endIdx := -1, -1
		for i, f := range fields {
			switch f {
			case "start":
				startIdx = i
			case "end":
				endIdx = i
			}
		}
		if startIdx < 0 || endIdx < 0 {
			continue
		}
		s, ok1 := m4ParseASSTime(parts[startIdx])
		e, ok2 := m4ParseASSTime(parts[endIdx])
		if !ok1 || !ok2 {
			continue
		}
		ns := int(float64(s)*cal.Scale) + cal.OffsetMs
		if ns < 0 {
			ns = 0
		}
		ne := int(float64(e)*cal.Scale) + cal.OffsetMs
		if ne < ns {
			ne = ns
		}
		parts[startIdx] = m4FormatASSTime(ns)
		parts[endIdx] = m4FormatASSTime(ne)
		lines[li] = prefix + " " + strings.Join(parts, ",")
	}
	out := strings.Join(lines, "\n")
	if !strings.HasSuffix(out, "\n") {
		out += "\n"
	}
	return out
}

func (a *App) m4ShiftSubtitleFile(path string, cal *m4Calibration) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	text := jfDecodeSubtitleText(raw)
	suffix := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	var out string
	switch suffix {
	case "vtt":
		out = m4ShiftVTT(text, cal)
	case "ass", "ssa":
		out = m4ShiftASS(text, cal)
	default:
		return fmt.Errorf("unsupported subtitle format %s", suffix)
	}
	return m4WriteFileAtomic(path, []byte(out))
}

func (a *App) handleSubtitleCalibrate(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{
			detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{}),
		})
		return
	}
	filenameVal, present := obj["filename"]
	if !present {
		validationError(w, r, locale, []map[string]any{
			detail("missing", []string{"body", "filename"}, "Field required", nil),
		})
		return
	}
	filename, ok := filenameVal.(string)
	if !ok {
		validationError(w, r, locale, []map[string]any{
			detail("string_type", []string{"body", "filename"}, "Input should be a valid string", filenameVal),
		})
		return
	}
	if m4FilenameInvalid(filename) {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.filenameInvalid", map[string]any{"name": pythonReprString(filename)}))
		return
	}
	fileID, ok := int64Param(chi.URLParam(r, "file_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.subtitles.fileMissing", map[string]any{"id": chi.URLParam(r, "file_id")}))
		return
	}
	f, err := a.m4LoadFile(r.Context(), fileID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if f == nil || f.State != "in_place" {
		writeAppError(w, r, locale, apperr.NotFound("errors.subtitles.fileMissing", map[string]any{"id": fileID}))
		return
	}
	var entry *m4SubtitleEntry
	for _, e := range m4ExternalEntries(f.ExternalSubsRaw) {
		if e.Filename == filename {
			cp := e
			entry = &cp
			break
		}
	}
	if entry == nil {
		for _, e := range m4DiscoverExternalSubtitles(f.FilePath) {
			if e.Filename == filename {
				cp := e
				entry = &cp
				break
			}
		}
		if entry == nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.subtitles.externalMissing", map[string]any{"name": filename}))
			return
		}
	}
	cand := &m4SubtitleCandidate{Kind: "external", Key: filename, Format: strings.ToLower(entry.Format),
		Language: entry.Language, Forced: entry.Forced, SDH: entry.SDH}
	events, _, loadErr := a.m4LoadCandidateEvents(r.Context(), f, cand, false, true)
	if loadErr != nil {
		writeAppError(w, r, locale, apperr.BadRequest("errors.subtitles.previewUnreadable", nil))
		return
	}
	if len(events) < 20 {
		a.m4CalibrationResponse(w, r, locale, "library.subtitleCalibration.tooFew", map[string]any{}, false, nil, nil, nil)
		return
	}
	runtime := 0
	if f.DurationSeconds != nil && *f.DurationSeconds != 0 {
		runtime = *f.DurationSeconds
	} else if len(events) > 0 {
		maxEnd := 0
		for _, ev := range events {
			if ev.EndMs > maxEnd {
				maxEnd = ev.EndMs
			}
		}
		runtime = maxEnd / 1000
	}
	reference := m4AudioReferenceIntervals(r.Context(), f, events)
	var refDesc map[string]any
	var coverage [][2]int
	if len(reference) > 0 {
		refDesc = storedFieldsFor("library.subtitleCalibration.audioReference", map[string]any{})
		coverage = m4CalibrationCoverage(runtime)
	} else {
		reference, refDesc = a.m4SubtitleReferenceIntervals(r.Context(), f, filename)
		if len(reference) == 0 {
			a.m4CalibrationResponse(w, r, locale, "library.subtitleCalibration.noReference", map[string]any{}, false, nil, nil, nil)
			return
		}
	}
	subtitle := make([][2]int, 0, len(events))
	for _, ev := range events {
		subtitle = append(subtitle, [2]int{ev.StartMs, ev.EndMs})
	}
	cal := m4EstimateCalibration(reference, subtitle, coverage)
	if cal == nil || cal.Score < 0.15 {
		var score *float64
		if cal != nil {
			v := cal.Score
			score = &v
		}
		a.m4CalibrationResponse(w, r, locale, "library.subtitleCalibration.lowConfidence",
			map[string]any{"reference": refDesc}, false, nil, nil, score)
		return
	}
	if cal.Scale == 1.0 && cal.OffsetMs >= -200 && cal.OffsetMs <= 200 {
		scale := cal.Scale
		offset := cal.OffsetMs
		score := cal.Score
		a.m4CalibrationResponse(w, r, locale, "library.subtitleCalibration.alreadySynced",
			map[string]any{"reference": refDesc}, true, &scale, &offset, &score)
		return
	}
	corrected := m4ApplyCalibration(events, cal)
	path := filepath.Join(filepath.Dir(f.FilePath), filename)
	suffix := strings.ToLower(strings.TrimPrefix(filepath.Ext(path), "."))
	var writeErr error
	if suffix == "srt" {
		writeErr = m4WriteSRT(corrected, path)
	} else {
		writeErr = a.m4ShiftSubtitleFile(path, cal)
	}
	if writeErr != nil {
		a.m4CalibrationResponse(w, r, locale, "library.subtitleCalibration.writeFailed",
			map[string]any{"detail": writeErr.Error()}, false, nil, nil, nil)
		return
	}
	entries := m4DiscoverExternalSubtitles(f.FilePath)
	if err := m4UpdateExternalSubtitles(r.Context(), a, fileID, entries); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	scale := cal.Scale
	offset := cal.OffsetMs
	score := cal.Score
	a.m4CalibrationResponse(w, r, locale, "library.subtitleCalibration.completed", map[string]any{
		"reference": refDesc, "scale": cal.Scale, "offset": float64(cal.OffsetMs) / 1000.0,
	}, true, &scale, &offset, &score)
}
