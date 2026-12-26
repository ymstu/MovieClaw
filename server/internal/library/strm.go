package library

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

var strmVideoExts = map[string]bool{
	".mp4": true, ".m4v": true, ".mkv": true, ".mov": true, ".avi": true,
	".ts": true, ".m2ts": true, ".webm": true, ".wmv": true, ".flv": true,
	".mpg": true, ".mpeg": true, ".iso": true, ".rmvb": true, ".rm": true,
	".3gp": true, ".ogm": true, ".ogv": true, ".vob": true,
}

var (
	strmURLContainers = map[string]bool{
		"mkv": true, "mp4": true, "m4v": true, "mov": true, "webm": true, "ts": true,
		"m2ts": true, "avi": true, "wmv": true, "flv": true, "mpg": true, "mpeg": true,
	}
	strmKnownContainers = map[string]bool{
		"mkv": true, "mp4": true, "m4v": true, "mov": true, "webm": true, "ts": true,
		"m2ts": true, "avi": true, "wmv": true, "flv": true, "mpg": true, "mpeg": true, "iso": true,
	}
	strmFormatContainers = map[string]string{
		"matroska": "mkv", "mov": "mp4", "mpegts": "ts", "avi": "avi",
		"asf": "wmv", "flv": "flv", "mpeg": "mpg",
	}
	strmSchemeRe = regexp.MustCompile(`^([A-Za-z][A-Za-z0-9+.-]*)://`)
)

type StrmPendingItem struct {
	FileID      int64   `json:"file_id"`
	LibraryID   int64   `json:"library_id"`
	MediaItemID *int64  `json:"media_item_id"`
	Season      int     `json:"season"`
	Episode     int     `json:"episode"`
	Container   *string `json:"container"`
	CreatedAt   string  `json:"created_at"`
}

type StrmPendingView struct {
	Items      []StrmPendingItem `json:"items"`
	Total      int               `json:"total"`
	NextCursor *string           `json:"next_cursor"`
}

type StrmPendingFilter struct {
	LibraryID        *int64
	MediaItemID      *int64
	Season           *int
	ExcludeContainer []string
	Order            string
	Limit            int
	Cursor           string
}

type StrmProbeResult struct {
	Status      string
	Error       string
	ErrorKey    string
	ErrorParams map[string]any
	NextRetryAt *time.Time
	Container   *string
	VideoCodec  *string
	Resolution  *string
}

func strmIsStrm(path string) bool {
	return strings.HasSuffix(strings.ToLower(path), ".strm")
}

func strmIsVideoTarget(path string) bool {
	ext := strings.ToLower(filepath.Ext(path))
	return ext != "" && strmVideoExts[ext]
}

// strmParseSource reads a .strm file and returns either a remote URL or a
// resolved local video path. Mirrors movieclaw_playback.streaming.parse_strm
// for the location-relevant behavior.
func strmParseSource(filePath string) (string, bool, string) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", false, "strm 文件读取失败"
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 64*1024)
	n, _ := f.Read(buf)
	text := strings.TrimPrefix(string(buf[:n]), "\ufeff")
	for _, rawLine := range strings.Split(text, "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(line), "#EXTVLCOPT:") {
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		scheme := ""
		if m := strmSchemeRe.FindStringSubmatch(line); m != nil {
			scheme = strings.ToLower(m[1])
		}
		switch scheme {
		case "file":
			u, err := url.Parse(line)
			if err != nil || (u.Host != "" && u.Host != "localhost") {
				return "", false, "file:// 地址指向了别的主机"
			}
			return strmLocalTarget(u.Path, filePath)
		case "":
			return strmLocalTarget(line, filePath)
		case "http", "https", "rtsp", "rtp":
			target := line
			if i := strings.Index(target, "|"); i >= 0 {
				target = target[:i]
			}
			u, err := url.Parse(target)
			if err != nil || u.Host == "" {
				return "", false, "strm 里的地址格式不对"
			}
			return target, true, ""
		default:
			return "", false, "不支持 " + scheme + ":// 地址"
		}
	}
	return "", false, "strm 文件里没有播放地址"
}

func strmLocalTarget(written, strmPath string) (string, bool, string) {
	if len(written) >= 2 && written[1] == ':' {
		return "", false, "strm 里是 Windows 路径"
	}
	candidates := []string{written}
	if decoded, err := url.PathUnescape(written); err == nil && decoded != written {
		candidates = append(candidates, decoded)
	}
	for _, raw := range candidates {
		candidate := raw
		if !strings.HasPrefix(candidate, "/") {
			candidate = filepath.Join(filepath.Dir(strmPath), candidate)
		}
		info, err := os.Stat(candidate)
		if err != nil || info.IsDir() {
			continue
		}
		if !strmIsVideoTarget(candidate) {
			return "", false, "strm 指向的不是视频文件"
		}
		if resolved, err := filepath.EvalSymlinks(candidate); err == nil {
			candidate = resolved
		}
		return candidate, false, ""
	}
	if !strmIsVideoTarget(written) {
		return "", false, "strm 内容既不是地址，也不是视频文件路径"
	}
	return "", false, "找不到 strm 指向的本地文件"
}

func strmLocation(filePath string) (string, bool) {
	loc, _, errText := strmParseSource(filePath)
	if errText != "" {
		return "", false
	}
	return loc, true
}

func strmContainerOf(filePath string) *string {
	base := filepath.Base(filePath)
	inner := strings.TrimSuffix(base, filepath.Ext(base))
	if idx := strings.LastIndex(inner, "."); idx >= 0 {
		inner = inner[idx+1:]
	} else {
		inner = ""
	}
	inner = strings.ToLower(inner)
	if strmKnownContainers[inner] {
		return &inner
	}
	loc, ok := strmLocation(filePath)
	if !ok {
		return nil
	}
	path := loc
	if !strings.HasPrefix(loc, "/") {
		if u, err := url.Parse(loc); err == nil {
			path = u.Path
		}
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	if strmKnownContainers[ext] {
		return &ext
	}
	return nil
}

func strmTarget(urlStr string) string {
	if strings.HasPrefix(urlStr, "/") {
		return urlStr
	}
	u, err := url.Parse(urlStr)
	if err != nil {
		return urlStr
	}
	return strings.ToLower(u.Host) + u.Path
}

func strmContainerFor(urlStr, formatName string) *string {
	path := urlStr
	if !strings.HasPrefix(urlStr, "/") {
		if u, err := url.Parse(urlStr); err == nil {
			path = u.Path
		}
	}
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	if strmURLContainers[ext] {
		return &ext
	}
	first := strings.Split(formatName, ",")[0]
	if c, ok := strmFormatContainers[first]; ok {
		return &c
	}
	return nil
}

func strmBackoffAfter(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	backoffs := []time.Duration{time.Hour, 6 * time.Hour, 24 * time.Hour, 72 * time.Hour}
	if failures > len(backoffs) {
		failures = len(backoffs)
	}
	return backoffs[failures-1]
}

// ListStrmPending lists .strm ledger rows that still lack a video_codec and
// are not in failure backoff.
func (s *Service) ListStrmPending(ctx context.Context, f StrmPendingFilter) (*StrmPendingView, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 20
	}
	now := settings.FormatDBTime(time.Now().UTC())
	conds := []string{
		"LOWER(lf.file_path) LIKE '%.strm'",
		"lf.video_codec IS NULL",
		"lf.state = 'in_place'",
		"(s.next_retry_at IS NULL OR s.next_retry_at <= ?)",
	}
	args := []any{now}
	if f.LibraryID != nil {
		conds = append(conds, "lf.library_id = ?")
		args = append(args, *f.LibraryID)
	}
	if f.MediaItemID != nil {
		conds = append(conds, "lf.media_item_id = ?")
		args = append(args, *f.MediaItemID)
	}
	if f.Season != nil {
		conds = append(conds, "lf.season_number = ?")
		args = append(args, *f.Season)
	}
	where := strings.Join(conds, " AND ")
	view := &StrmPendingView{Items: []StrmPendingItem{}}
	if err := s.DB.SQL.QueryRowContext(ctx, `
SELECT COUNT(*) FROM library_file lf LEFT JOIN strm_probe_state s ON s.file_id = lf.id WHERE `+where, args...).Scan(&view.Total); err != nil {
		return nil, err
	}
	order := "lf.created_at DESC, lf.id DESC"
	if f.Order == "episode" {
		order = "lf.season_number, lf.episode_number, lf.id"
	}
	offset := 0
	if f.Cursor != "" {
		if n, err := strconv.Atoi(f.Cursor); err == nil && n >= 0 {
			offset = n
		}
	}
	rows, err := s.DB.SQL.QueryContext(ctx, `
SELECT lf.id, lf.library_id, lf.media_item_id, lf.season_number, lf.episode_number, lf.file_path, lf.created_at
FROM library_file lf LEFT JOIN strm_probe_state s ON s.file_id = lf.id
WHERE `+where+` ORDER BY `+order+` LIMIT 500 OFFSET ?`, append(args, offset)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	excluded := map[string]bool{}
	for _, c := range f.ExcludeContainer {
		excluded[strings.ToLower(strings.TrimPrefix(strings.TrimSpace(c), "."))] = true
	}
	consumed := 0
	rowCount := 0
	for rows.Next() {
		rowCount++
		if len(view.Items) >= f.Limit {
			// still count remaining rows for pagination decision
			continue
		}
		var it StrmPendingItem
		var mid sql.NullInt64
		var filePath, createdAt string
		if err := rows.Scan(&it.FileID, &it.LibraryID, &mid, &it.Season, &it.Episode, &filePath, &createdAt); err != nil {
			return nil, err
		}
		consumed++
		if mid.Valid {
			v := mid.Int64
			it.MediaItemID = &v
		}
		container := strmContainerOf(filePath)
		if container != nil && excluded[*container] {
			continue
		}
		it.Container = container
		it.CreatedAt = formatStoredAPITime(createdAt)
		view.Items = append(view.Items, it)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// consumed should count rows scanned up to the point where the limit was
	// reached, matching Python's loop.
	more := consumed < rowCount || rowCount == 500
	if more {
		next := strconv.Itoa(offset + consumed)
		view.NextCursor = &next
	}
	return view, nil
}

func formatStoredAPITime(raw string) string {
	t, err := settings.ParseDBTime(raw)
	if err != nil {
		return raw
	}
	return settings.FormatAPITime(t)
}

type strmFileRow struct {
	ID          int64
	FilePath    string
	Container   sql.NullString
	VideoCodec  sql.NullString
	Resolution  sql.NullString
	MediaItemID sql.NullInt64
}

func (s *Service) loadStrmFile(ctx context.Context, fileID int64) (*strmFileRow, error) {
	var r strmFileRow
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT id, file_path, container, video_codec, resolution, media_item_id FROM library_file WHERE id = ?`, fileID).
		Scan(&r.ID, &r.FilePath, &r.Container, &r.VideoCodec, &r.Resolution, &r.MediaItemID)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *strmFileRow) result(status string) *StrmProbeResult {
	res := &StrmProbeResult{Status: status}
	if r == nil {
		return res
	}
	if r.Container.Valid {
		v := r.Container.String
		res.Container = &v
	}
	if r.VideoCodec.Valid {
		v := r.VideoCodec.String
		res.VideoCodec = &v
	}
	if r.Resolution.Valid {
		v := r.Resolution.String
		res.Resolution = &v
	}
	return res
}

type strmProbeState struct {
	Target      sql.NullString
	Failures    int
	LastError   sql.NullString
	LastErrorRe sql.NullString
	NextRetry   sql.NullString
}

func (s *Service) loadStrmProbeState(ctx context.Context, fileID int64) (*strmProbeState, error) {
	var st strmProbeState
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT target, failures, last_error, last_error_ref, next_retry_at FROM strm_probe_state WHERE file_id = ?`, fileID).
		Scan(&st.Target, &st.Failures, &st.LastError, &st.LastErrorRe, &st.NextRetry)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &st, nil
}

// ProbeStrmFile probes one .strm ledger row with ffprobe and stores the
// resulting media spec plus failure backoff state.
func (s *Service) ProbeStrmFile(ctx context.Context, fileID int64, respectBackoff bool) (*StrmProbeResult, error) {
	row, err := s.loadStrmFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return &StrmProbeResult{Status: "missing"}, nil
	}
	if !strmIsStrm(row.FilePath) {
		return row.result("not_strm"), nil
	}
	if row.VideoCodec.Valid && row.VideoCodec.String != "" {
		return row.result("ready"), nil
	}
	state, err := s.loadStrmProbeState(ctx, fileID)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	if respectBackoff && state != nil && state.NextRetry.Valid {
		if t, err := settings.ParseDBTime(state.NextRetry.String); err == nil && t.After(now) {
			res := row.result("backoff")
			res.NextRetryAt = &t
			if state.LastErrorRe.Valid && state.LastErrorRe.String != "" {
				var ref struct {
					MessageKey string         `json:"message_key"`
					Params     map[string]any `json:"params"`
				}
				if json.Unmarshal([]byte(state.LastErrorRe.String), &ref) == nil && ref.MessageKey != "" {
					res.ErrorKey = ref.MessageKey
					res.ErrorParams = ref.Params
				}
			}
			if res.ErrorKey == "" && state.LastError.Valid {
				res.Error = state.LastError.String
			}
			return res, nil
		}
	}
	filePath := row.FilePath
	loc, isLocal, parseErr := strmParseSource(filePath)
	if parseErr != "" {
		return s.recordStrmFailure(ctx, fileID, filePath, "", "", nil, parseErr, "", nil, now)
	}
	var inputArgs []string
	target := loc
	if !isLocal {
		inputArgs = []string{
			"-protocol_whitelist", "http,https,httpproxy,tcp,tls,crypto,rtsp,rtp,udp",
			"-reconnect", "1", "-reconnect_on_network_error", "1", "-reconnect_delay_max", "10", "-rw_timeout", "30000000",
		}
	}
	spec, ok := runFFProbe(ctx, target, inputArgs)
	if !ok {
		var key string
		var params map[string]any
		if isLocal {
			key = "player.strm.mountUnreadable"
		} else if status := strmLinkStatus(ctx, loc); status == 401 || status == 403 || status == 404 || status == 410 {
			key = "player.strm.linkExpired"
			params = map[string]any{"status": status}
		} else {
			key = "player.strm.linkUnreadable"
		}
		return s.recordStrmFailure(ctx, fileID, filePath, target, loc, spec, "", key, params, now)
	}
	if spec.VideoCodec == "" {
		return s.recordStrmFailure(ctx, fileID, filePath, target, loc, spec, "", "player.strm.noVideo", nil, now)
	}
	container := strmContainerFor(loc, spec.FormatName)
	nowStr := settings.FormatDBTime(now)
	audioRaw, _ := json.Marshal(spec.AudioStreams)
	subRaw, _ := json.Marshal(spec.SubtitleStreams)
	chapterRaw, _ := json.Marshal(spec.Chapters)
	tx, err := s.DB.SQL.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	_, err = tx.ExecContext(ctx, `
UPDATE library_file SET container = ?, resolution = ?, video_codec = ?, hdr = ?, dv_profile = ?, dv_bl_compatible = ?,
  bit_depth = ?, duration_seconds = ?, bit_rate = ?, frame_rate = ?, color_space = ?,
  audio_streams = ?, subtitle_streams = ?, chapters = ?, probe_version = 2, updated_at = ?
WHERE id = ?`,
		nullableStrPtr(container), nullableStr(spec.Resolution), nullableStr(spec.VideoCodec), nullableStr(spec.HDR),
		nullableIntPtr(spec.DVProfile), nullableBoolPtr(spec.DVBLCompatible), nullableIntPtr(spec.BitDepth),
		nullableIntPtr(spec.DurationSeconds), nullableIntPtr(spec.BitRate), nullableFloatPtr(spec.FrameRate),
		nullableStr(spec.ColorSpace), string(audioRaw), string(subRaw), string(chapterRaw), nowStr, fileID)
	if err != nil {
		return nil, err
	}
	_, err = tx.ExecContext(ctx, `
INSERT INTO strm_probe_state (created_at, updated_at, file_id, target, failures, last_error, last_attempt_at, next_retry_at, last_error_ref)
VALUES (?,?,?,?,0,NULL,?,NULL,NULL)
ON CONFLICT(file_id) DO UPDATE SET updated_at=excluded.updated_at, target=excluded.target, failures=0,
  last_error=NULL, last_attempt_at=excluded.last_attempt_at, next_retry_at=NULL, last_error_ref=NULL`,
		nowStr, nowStr, fileID, strmTarget(loc), nowStr)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	updated, err := s.loadStrmFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	return updated.result("probed"), nil
}

func (s *Service) recordStrmFailure(ctx context.Context, fileID int64, filePath, target, loc string, spec *strmMediaSpec, plainErr, errKey string, errParams map[string]any, now time.Time) (*StrmProbeResult, error) {
	nowStr := settings.FormatDBTime(now)
	state, err := s.loadStrmProbeState(ctx, fileID)
	if err != nil {
		return nil, err
	}
	failures := 0
	if state != nil {
		targetIdentity := ""
		if loc != "" {
			targetIdentity = strmTarget(loc)
		}
		if state.Target.Valid && state.Target.String == targetIdentity {
			failures = state.Failures
		}
	}
	failures++
	nextRetry := now.Add(strmBackoffAfter(failures))
	nextRetryStr := settings.FormatDBTime(nextRetry)
	lastError := plainErr
	var refRaw any
	if errKey != "" {
		lastError = storedKeyText(errKey, errParams)
		raw, _ := json.Marshal(map[string]any{"message_key": errKey, "params": errParams})
		refRaw = string(raw)
	}
	var targetVal any
	if loc != "" {
		targetVal = strmTarget(loc)
	}
	_, err = s.DB.SQL.ExecContext(ctx, `
INSERT INTO strm_probe_state (created_at, updated_at, file_id, target, failures, last_error, last_attempt_at, next_retry_at, last_error_ref)
VALUES (?,?,?,?,?,?,?,?,?)
ON CONFLICT(file_id) DO UPDATE SET updated_at=excluded.updated_at, target=excluded.target, failures=excluded.failures,
  last_error=excluded.last_error, last_attempt_at=excluded.last_attempt_at, next_retry_at=excluded.next_retry_at,
  last_error_ref=excluded.last_error_ref`,
		nowStr, nowStr, fileID, targetVal, failures, lastError, nowStr, nextRetryStr, refRaw)
	if err != nil {
		return nil, err
	}
	row, err := s.loadStrmFile(ctx, fileID)
	if err != nil {
		return nil, err
	}
	res := row.result("failed")
	res.NextRetryAt = &nextRetry
	res.Error = plainErr
	res.ErrorKey = errKey
	res.ErrorParams = errParams
	if res.Error == "" && errKey != "" {
		res.Error = lastError
	}
	return res, nil
}

// storedKeyText renders a message key in source (zh-Hans) text for DB storage.
func storedKeyText(key string, params map[string]any) string {
	return i18n.T("zh-Hans", key, params)
}

func strmLinkStatus(ctx context.Context, rawURL string) int {
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
		return 0
	}
	reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return 0
	}
	req.Header.Set("Range", "bytes=0-0")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0
	}
	_ = resp.Body.Close()
	return resp.StatusCode
}

func nullableStrPtr(v *string) any {
	if v == nil {
		return nil
	}
	return *v
}
func nullableStr(v string) any {
	if v == "" {
		return nil
	}
	return v
}
func nullableIntPtr(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}
func nullableBoolPtr(v *bool) any {
	if v == nil {
		return nil
	}
	return *v
}
func nullableFloatPtr(v *float64) any {
	if v == nil {
		return nil
	}
	return *v
}

type strmMediaSpec struct {
	Resolution      string
	VideoCodec      string
	HDR             string
	DVProfile       *int
	DVBLCompatible  *bool
	BitDepth        *int
	DurationSeconds *int
	BitRate         *int
	FrameRate       *float64
	ColorSpace      string
	AudioStreams    []map[string]any
	SubtitleStreams []map[string]any
	Chapters        []map[string]any
	FormatName      string
	TagDate         string
	CreationTime    string
}

func runFFProbe(ctx context.Context, target string, inputArgs []string) (*strmMediaSpec, bool) {
	probeCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	args := []string{"-v", "error", "-print_format", "json", "-show_format", "-show_streams", "-show_chapters"}
	args = append(args, inputArgs...)
	args = append(args, target)
	cmd := procgroup.CommandContext(probeCtx, "ffprobe", args...)
	out, err := procgroup.Output(cmd)
	if err != nil {
		return nil, false
	}
	var payload struct {
		Streams  []map[string]any `json:"streams"`
		Format   map[string]any   `json:"format"`
		Chapters []map[string]any `json:"chapters"`
	}
	if err := json.Unmarshal(out, &payload); err != nil {
		return nil, false
	}
	spec := &strmMediaSpec{AudioStreams: []map[string]any{}, SubtitleStreams: []map[string]any{}, Chapters: []map[string]any{}}
	var video map[string]any
	for _, st := range payload.Streams {
		if asString(st["codec_type"]) == "video" {
			video = st
			break
		}
	}
	if video != nil {
		spec.VideoCodec = asString(video["codec_name"])
		w, _ := asInt(video["width"])
		h, _ := asInt(video["height"])
		spec.Resolution = resolutionLabel(w, h)
		spec.HDR = hdrLabel(video)
		spec.BitDepth = bitDepth(video)
		if p, ok := dvInfo(video); ok {
			spec.DVProfile = &p
			c := dvCompatible(video)
			spec.DVBLCompatible = &c
		}
		if fr, ok := frameRate(video["avg_frame_rate"]); ok {
			spec.FrameRate = &fr
		} else if fr, ok := frameRate(video["r_frame_rate"]); ok {
			spec.FrameRate = &fr
		}
		spec.ColorSpace = colorSpaceLabel(video)
	}
	fmtMap := payload.Format
	spec.FormatName = asString(fmtMap["format_name"])
	tags, _ := fmtMap["tags"].(map[string]any)
	spec.TagDate = firstFormatTag(tags, "date", "originaldate", "date_released")
	spec.CreationTime = firstFormatTag(tags, "creation_time", "com.apple.quicktime.creationdate")
	if v, ok := asInt(fmtMap["duration"]); ok {
		spec.DurationSeconds = &v
	}
	if v, ok := asInt(fmtMap["bit_rate"]); ok {
		spec.BitRate = &v
	}
	for _, st := range payload.Streams {
		switch asString(st["codec_type"]) {
		case "audio":
			spec.AudioStreams = append(spec.AudioStreams, audioStreamInfo(st))
		case "subtitle":
			spec.SubtitleStreams = append(spec.SubtitleStreams, subtitleStreamInfo(st, spec.DurationSeconds))
		}
	}
	spec.Chapters = parseChapters(payload.Chapters)
	return spec, true
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

// firstFormatTag reads a container format tag case-insensitively. The
// container date fallback follows media_probe.py: date / originaldate /
// date_released, then creation_time / com.apple.quicktime.creationdate.
func firstFormatTag(tags map[string]any, keys ...string) string {
	if len(tags) == 0 {
		return ""
	}
	lower := map[string]string{}
	for k, v := range tags {
		if s, ok := v.(string); ok {
			lower[strings.ToLower(strings.TrimSpace(k))] = strings.TrimSpace(s)
		}
	}
	for _, k := range keys {
		if v := lower[strings.ToLower(k)]; v != "" {
			return v
		}
	}
	return ""
}
func asFloat(v any) (float64, bool) {
	switch t := v.(type) {
	case float64:
		return t, true
	case int:
		return float64(t), true
	case string:
		f, err := strconv.ParseFloat(t, 64)
		return f, err == nil
	}
	return 0, false
}
func asInt(v any) (int, bool) {
	f, ok := asFloat(v)
	if !ok {
		return 0, false
	}
	return int(f), true
}

func resolutionLabel(w, h int) string {
	if w == 0 && h == 0 {
		return ""
	}
	if w >= 3200 || h >= 1900 {
		return "2160p"
	}
	if w >= 1800 || h >= 1000 {
		return "1080p"
	}
	if w >= 1200 || h >= 700 {
		return "720p"
	}
	if h > 0 {
		return fmt.Sprintf("%dp", h)
	}
	return ""
}

func hdrLabel(video map[string]any) string {
	sideTypes := map[string]bool{}
	if list, ok := video["side_data_list"].([]any); ok {
		for _, item := range list {
			if m, ok := item.(map[string]any); ok {
				sideTypes[strings.ToLower(asString(m["side_data_type"]))] = true
			}
		}
	}
	tag := strings.ToLower(asString(video["codec_tag_string"]))
	isDV := tag == "dvh1" || tag == "dvhe"
	for t := range sideTypes {
		if strings.Contains(t, "dovi") || strings.Contains(t, "dolby vision") {
			isDV = true
		}
	}
	if isDV && !dvContradicted(video) {
		return "Dolby Vision"
	}
	for t := range sideTypes {
		if strings.Contains(t, "hdr10+") || strings.Contains(t, "smpte2094-40") || strings.Contains(t, "smpte 2094-40") {
			return "HDR10+"
		}
	}
	transfer := strings.ToLower(asString(video["color_transfer"]))
	if transfer == "smpte2084" {
		return "HDR10"
	}
	if transfer == "arib-std-b67" {
		return "HLG"
	}
	return ""
}

func dvInfo(video map[string]any) (int, bool) {
	list, _ := video["side_data_list"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if !strings.Contains(strings.ToLower(asString(m["side_data_type"])), "dovi") {
			continue
		}
		p, ok := asInt(m["dv_profile"])
		return p, ok
	}
	return 0, false
}
func dvCompatible(video map[string]any) bool {
	list, _ := video["side_data_list"].([]any)
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok || !strings.Contains(strings.ToLower(asString(m["side_data_type"])), "dovi") {
			continue
		}
		v, _ := asInt(m["dv_bl_signal_compatibility_id"])
		return v != 0
	}
	return false
}
func dvContradicted(video map[string]any) bool {
	_, ok := dvInfo(video)
	if !ok || dvCompatible(video) {
		return false
	}
	matrix := strings.ToLower(asString(video["color_space"]))
	transfer := strings.ToLower(asString(video["color_transfer"]))
	return (matrix == "bt2020nc" || matrix == "bt2020c") && (transfer == "smpte2084" || transfer == "arib-std-b67")
}
func bitDepth(video map[string]any) *int {
	if raw, ok := asInt(video["bits_per_raw_sample"]); ok && raw != 0 {
		return &raw
	}
	pix := asString(video["pix_fmt"])
	if pix == "" {
		return nil
	}
	d := 8
	if strings.Contains(pix, "12le") || strings.Contains(pix, "12be") {
		d = 12
	} else if strings.Contains(pix, "10le") || strings.Contains(pix, "10be") {
		d = 10
	}
	return &d
}
func frameRate(v any) (float64, bool) {
	s, ok := v.(string)
	if !ok {
		f, ok := asFloat(v)
		if !ok || f <= 0 || f > 1000 {
			return 0, false
		}
		return math.Round(f*1000) / 1000, true
	}
	if strings.Contains(s, "/") {
		parts := strings.SplitN(s, "/", 2)
		num, err1 := strconv.ParseFloat(parts[0], 64)
		den, err2 := strconv.ParseFloat(parts[1], 64)
		if err1 != nil || err2 != nil || den == 0 {
			return 0, false
		}
		f := num / den
		if f <= 0 || f > 1000 {
			return 0, false
		}
		return math.Round(f*1000) / 1000, true
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f <= 0 || f > 1000 {
		return 0, false
	}
	return math.Round(f*1000) / 1000, true
}
func colorSpaceLabel(video map[string]any) string {
	for _, raw := range []string{strings.ToLower(asString(video["color_primaries"])), strings.ToLower(asString(video["color_space"]))} {
		if strings.HasPrefix(raw, "bt2020") {
			return "BT.2020"
		}
		switch raw {
		case "bt709":
			return "BT.709"
		case "smpte432":
			return "Display P3"
		case "smpte431":
			return "DCI-P3"
		case "bt470bg", "smpte170m", "smpte240m":
			return "BT.601"
		}
	}
	return ""
}

func streamTags(st map[string]any) map[string]any {
	if m, ok := st["tags"].(map[string]any); ok {
		return m
	}
	return map[string]any{}
}
func streamDisposition(st map[string]any) map[string]any {
	if m, ok := st["disposition"].(map[string]any); ok {
		return m
	}
	return map[string]any{}
}

func audioStreamInfo(st map[string]any) map[string]any {
	tags := streamTags(st)
	disp := streamDisposition(st)
	out := map[string]any{
		"codec":          nil,
		"profile":        nil,
		"channels":       nil,
		"channel_layout": nil,
		"language":       nil,
		"title":          nil,
		"default":        disp["default"] == float64(1) || disp["default"] == true,
	}
	if s := asString(st["codec_name"]); s != "" {
		out["codec"] = s
	}
	if s := asString(st["profile"]); s != "" {
		out["profile"] = s
	}
	if v, ok := asInt(st["channels"]); ok {
		out["channels"] = v
	}
	if s := asString(st["channel_layout"]); s != "" {
		out["channel_layout"] = s
	}
	if s := asString(tags["language"]); s != "" {
		out["language"] = s
	}
	if s := asString(tags["title"]); s != "" {
		out["title"] = s
	}
	return out
}

func subtitleStreamInfo(st map[string]any, durationSeconds *int) map[string]any {
	tags := streamTags(st)
	disp := streamDisposition(st)
	codec := asString(st["codec_name"])
	title := asString(tags["title"])
	forced := disp["forced"] == float64(1) || disp["forced"] == true
	def := disp["default"] == float64(1) || disp["default"] == true
	out := map[string]any{
		"codec":    nil,
		"language": nil,
		"title":    nil,
		"forced":   forced,
		"default":  def,
	}
	if codec != "" {
		out["codec"] = codec
	}
	if s := asString(tags["language"]); s != "" {
		out["language"] = s
	}
	if title != "" {
		out["title"] = title
	}
	frames, hasFrames := streamStatInt(tags, "number_of_frames")
	if !hasFrames {
		if nb, ok := asInt(st["nb_frames"]); ok && nb >= 0 {
			frames, hasFrames = nb, true
		}
	}
	if hasFrames {
		out["frames"] = frames
	}
	byteCount, hasBytes := streamStatInt(tags, "number_of_bytes")
	if isEmptySubtitle(codec, forced, title, frames, hasFrames, byteCount, hasBytes, durationSeconds) {
		out["empty"] = true
	}
	return out
}

func streamStatInt(tags map[string]any, prefix string) (int, bool) {
	for k, v := range tags {
		lower := strings.ToLower(k)
		if lower == prefix || strings.HasPrefix(lower, prefix+"-") {
			if n, ok := asInt(v); ok && n >= 0 {
				return n, true
			}
		}
	}
	return 0, false
}

func isEmptySubtitle(codec string, forced bool, title string, frames int, hasFrames bool, byteCount int, hasBytes bool, duration *int) bool {
	if !hasFrames && !hasBytes {
		return false
	}
	if (hasFrames && frames == 0) || (hasBytes && byteCount == 0) {
		return true
	}
	textCodecs := map[string]bool{"srt": true, "subrip": true, "ass": true, "ssa": true, "vtt": true, "webvtt": true, "mov_text": true, "text": true}
	if !textCodecs[strings.ToLower(codec)] {
		return false
	}
	lower := strings.ToLower(title)
	if forced || strings.Contains(lower, "forced") || strings.Contains(title, "强制") || strings.Contains(title, "強制") {
		return false
	}
	if duration == nil || *duration < 600 {
		return false
	}
	return (hasFrames && frames <= 5) || (hasBytes && byteCount <= 32)
}

func parseChapters(raw []map[string]any) []map[string]any {
	out := []map[string]any{}
	seen := map[int]bool{}
	for _, ch := range raw {
		start, ok := asFloat(ch["start_time"])
		if !ok || start < 0 {
			continue
		}
		startMs := int(math.Round(start * 1000))
		if seen[startMs] {
			continue
		}
		seen[startMs] = true
		item := map[string]any{"start_ms": startMs, "end_ms": nil, "title": nil}
		if end, ok := asFloat(ch["end_time"]); ok && end >= start {
			item["end_ms"] = int(math.Round(end * 1000))
		}
		if tags, ok := ch["tags"].(map[string]any); ok {
			if title := strings.TrimSpace(asString(tags["title"])); title != "" && !timestampTitleRe.MatchString(title) {
				item["title"] = title
			}
		}
		out = append(out, item)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i]["start_ms"].(int) < out[j]["start_ms"].(int) })
	return out
}

var timestampTitleRe = regexp.MustCompile(`^\s*\d{1,2}:\d{2}(:\d{2})?([.,]\d+)?\s*$`)
