package httpapi

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

type sessionPlan struct {
	Tier            int
	Container       string
	VideoAction     string
	VideoCodec      string
	AudioAction     string
	AudioCodec      string
	AudioTrackRef   *string
	Subtitles       []decideSubtitleView
	DurationSeconds float64
	Boundaries      []float64
	SegmentSeconds  float64
}

func (p *sessionPlan) count() int { return len(p.Boundaries) }

func (p *sessionPlan) durationOf(index int) float64 {
	if index < 0 || index >= len(p.Boundaries) {
		return 0
	}
	end := p.DurationSeconds
	if index+1 < len(p.Boundaries) {
		end = p.Boundaries[index+1]
	}
	if d := end - p.Boundaries[index]; d > 0 {
		return d
	}
	return 0
}

func (p *sessionPlan) segmentFor(position float64) int {
	if position <= 0 || len(p.Boundaries) == 0 {
		return 0
	}
	i := sort.SearchFloat64s(p.Boundaries, position)
	if i < len(p.Boundaries) && p.Boundaries[i] == position {
		return min(i, len(p.Boundaries)-1)
	}
	if i == 0 {
		return 0
	}
	return min(i-1, len(p.Boundaries)-1)
}

func (p *sessionPlan) startOffset(position float64) float64 {
	head := p.segmentFor(position)
	low := p.Boundaries[head] + 0.002
	high := p.Boundaries[head] + p.durationOf(head) - 0.002
	if high < low {
		high = low
	}
	return math.Min(math.Max(position, low), high)
}

func (p *sessionPlan) isTS() bool {
	return strings.HasSuffix(p.Container, "-ts")
}

func (p *sessionPlan) segmentPattern() string {
	if p.isTS() {
		return "seg%05d.ts"
	}
	return "seg%05d.m4s"
}

type transcodeSession struct {
	ID        string
	FileID    int64
	MemberID  int64
	State     string
	Dir       string
	plan      *sessionPlan
	StartMs   int64
	HeadSeg   int
	CreatedAt time.Time
	LastPing  time.Time
	Error     string

	lastRequested *int
	lastServed    *int
	lastStatus    *int
	lastWaitMs    *int
	failed        map[int]bool
}

var sessionStateRe = regexp.MustCompile(`^(init\.mp4|seg\d{5}\.(?:m4s|ts))$`)
var subPlaylistRe = regexp.MustCompile(`^sub(\d+)\.m3u8$`)

func randomSessionID() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf)
}

func buildSessionPlan(decision playbackDecisionView, file *streamFile) *sessionPlan {
	duration := 60.0
	if file.DurationSeconds != nil && *file.DurationSeconds > 0 {
		duration = float64(*file.DurationSeconds)
	}
	const target = 4.0
	count := int(math.Ceil(duration / target))
	if count < 1 {
		count = 1
	}
	boundaries := make([]float64, count)
	for i := range boundaries {
		boundaries[i] = float64(i) * target
	}
	p := &sessionPlan{
		Tier:            decision.Tier,
		Container:       decision.Container,
		VideoAction:     decision.Video.Action,
		VideoCodec:      derefStr(decision.Video.Codec),
		AudioAction:     decision.Audio.Action,
		AudioCodec:      derefStr(decision.Audio.Codec),
		AudioTrackRef:   decision.Audio.TrackRef,
		Subtitles:       decision.Subtitles,
		DurationSeconds: duration,
		Boundaries:      boundaries,
		SegmentSeconds:  target,
	}
	if p.Container == "" {
		p.Container = "hls-fmp4"
	}
	return p
}

func (a *App) startTranscodeSession(ctx context.Context, ownerID int64, file *streamFile, decision playbackDecisionView, startMs int64) (*transcodeSession, error) {
	_ = ctx
	id := randomSessionID()
	dir := filepath.Join(a.Cfg.TranscodeDir, id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	now := time.Now()
	sess := &transcodeSession{
		ID: id, FileID: file.ID, MemberID: ownerID, State: "ready", Dir: dir,
		plan: buildSessionPlan(decision, file), StartMs: startMs,
		CreatedAt: now, LastPing: now, failed: map[int]bool{},
	}
	if sess.plan != nil {
		sess.HeadSeg = sess.plan.segmentFor(float64(startMs) / 1000)
	}
	a.sessionMu.Lock()
	if a.sessions == nil {
		a.sessions = map[string]*transcodeSession{}
	}
	a.sessions[id] = sess
	a.sessionMu.Unlock()
	// Thumbnails are most expensive while startup is still competing for IO;
	// mirror the player's delayed background schedule when ffmpeg is present.
	if file.DurationSeconds != nil && *file.DurationSeconds > 0 {
		a.scheduleTrickplay(file.ID, file.FilePath, *file.DurationSeconds,
			strings.ToLower(derefStr(file.Container)), 90*time.Second)
	}
	return sess, nil
}

func (a *App) getSession(sessionID string, memberID int64) *transcodeSession {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	sess := a.sessions[sessionID]
	if sess == nil {
		return nil
	}
	if sess.MemberID != memberID {
		return nil
	}
	return sess
}

func (s *transcodeSession) touch() {
	s.LastPing = time.Now()
}

func (a *App) pingSession(sessionID string, memberID int64) (*transcodeSession, bool) {
	s := a.getSession(sessionID, memberID)
	if s == nil {
		return nil, false
	}
	s.touch()
	return s, true
}

func (a *App) stopSession(sessionID string, memberID int64) bool {
	a.sessionMu.Lock()
	sess := a.sessions[sessionID]
	if sess == nil || sess.MemberID != memberID {
		a.sessionMu.Unlock()
		return false
	}
	delete(a.sessions, sessionID)
	a.sessionMu.Unlock()
	sess.State = "stopped"
	if sess.Dir != "" {
		_ = os.RemoveAll(sess.Dir)
	}
	return true
}

// --- HLS builders (mirrors movieclaw_playback.hls_vod) ---

func buildMediaPlaylist(plan *sessionPlan, initName string, query string, startS float64, fromIndex int) string {
	if fromIndex < 0 {
		fromIndex = 0
	}
	if fromIndex > plan.count()-1 {
		fromIndex = plan.count() - 1
	}
	maxDuration := 1.0
	for i := 0; i < plan.count(); i++ {
		if d := plan.durationOf(i); d > maxDuration {
			maxDuration = d
		}
	}
	lines := []string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		fmt.Sprintf("#EXT-X-TARGETDURATION:%d", int(math.Ceil(maxDuration))),
		fmt.Sprintf("#EXT-X-MEDIA-SEQUENCE:%d", fromIndex),
		"#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-INDEPENDENT-SEGMENTS",
	}
	if fromIndex == 0 && startS > 0 {
		lines = append(lines, fmt.Sprintf("#EXT-X-START:TIME-OFFSET=%.3f,PRECISE=YES", plan.startOffset(startS)))
	}
	if initName != "" {
		lines = append(lines, fmt.Sprintf(`#EXT-X-MAP:URI="%s%s"`, initName, query))
	}
	pattern := plan.segmentPattern()
	for i := fromIndex; i < plan.count(); i++ {
		lines = append(lines, fmt.Sprintf("#EXTINF:%.6f,", plan.durationOf(i)))
		lines = append(lines, fmt.Sprintf(pattern, i)+query)
	}
	lines = append(lines, "#EXT-X-ENDLIST")
	return strings.Join(lines, "\n") + "\n"
}

func buildMasterPlaylist(mediaURI string, subtitles []struct{ name, uri string }, codecs string, query string) string {
	lines := []string{"#EXTM3U", "#EXT-X-VERSION:7"}
	subtitleAttr := ""
	for i, sub := range subtitles {
		def := "NO"
		if i == 0 {
			def = "YES"
		}
		lines = append(lines, fmt.Sprintf(
			`#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="subs",NAME="%s",DEFAULT=%s,AUTOSELECT=YES,URI="%s%s"`,
			sub.name, def, sub.uri, query))
		subtitleAttr = `,SUBTITLES="subs"`
	}
	codecsAttr := ""
	if codecs != "" {
		codecsAttr = fmt.Sprintf(`,CODECS="%s"`, codecs)
	}
	lines = append(lines, fmt.Sprintf("#EXT-X-STREAM-INF:BANDWIDTH=80000000%s%s", codecsAttr, subtitleAttr))
	lines = append(lines, mediaURI+query)
	return strings.Join(lines, "\n") + "\n"
}

func buildSubtitlePlaylist(vttURI string, durationS float64) string {
	target := int(math.Ceil(durationS))
	if target < 1 {
		target = 1
	}
	return strings.Join([]string{
		"#EXTM3U",
		"#EXT-X-VERSION:7",
		fmt.Sprintf("#EXT-X-TARGETDURATION:%d", target),
		"#EXT-X-MEDIA-SEQUENCE:0",
		"#EXT-X-PLAYLIST-TYPE:VOD",
		fmt.Sprintf("#EXTINF:%.6f,", durationS),
		vttURI,
		"#EXT-X-ENDLIST",
	}, "\n") + "\n"
}

func (a *App) registerM4PlaybackSessionRoutes(r chi.Router) {
	r.Delete("/api/v1/playback/sessions/{session_id}", a.handlePlaybackSessionStop)
	r.Post("/api/v1/playback/sessions/{session_id}/ping", a.handlePlaybackSessionPing)
	r.Get("/api/v1/playback/sessions/{session_id}/diagnostics", a.handlePlaybackSessionDiagnostics)
	r.Get("/api/v1/playback/sessions/{session_id}/index.m3u8", a.handlePlaybackSessionPlaylist)
	r.Get("/api/v1/playback/sessions/{session_id}/master.m3u8", a.handlePlaybackSessionMaster)
	r.Get("/api/v1/playback/sessions/{session_id}/{name}", a.handlePlaybackSessionAsset)
}

func (a *App) sessionTokenPayload(w http.ResponseWriter, r *http.Request, locale string, sessionID string, errKey string) (*streamTokenPayload, bool) {
	token, ok := a.requireQueryToken(w, r, locale)
	if !ok {
		return nil, false
	}
	payload, valid := a.verifyStreamToken(r.Context(), token)
	if !valid || payload.sessionID() != sessionID {
		writeAppError(w, r, locale, apperr.NotFound(errKey, nil))
		return nil, false
	}
	return payload, true
}

func (a *App) handlePlaybackSessionPing(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	sessionID := chi.URLParam(r, "session_id")
	sess, found := a.pingSession(sessionID, p.OwnerID())
	if !found {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	failed := sess.State == "failed"
	var errText any
	if failed && sess.Error != "" {
		errText = sanitizeDiagnosticError(sess.Error)
	}
	writeOK(w, map[string]any{
		"alive": true, "failed": failed, "error": errText,
	}, "success")
}

func (a *App) handlePlaybackSessionStop(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	sessionID := chi.URLParam(r, "session_id")
	if !a.stopSession(sessionID, p.OwnerID()) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	writeOK(w, map[string]any{"stopped": true}, "success")
}

func (a *App) handlePlaybackSessionPlaylist(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	payload, ok := a.sessionTokenPayload(w, r, locale, sessionID, "errors.playback.urlExpired")
	if !ok {
		return
	}
	sess := a.getSession(sessionID, payload.M)
	if sess == nil || sess.plan == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	sess.touch()
	token := r.URL.Query().Get("token")
	startS := float64(sess.StartMs) / 1000
	fromIndex := 0
	if r.URL.Query().Get("from") == "start" {
		fromIndex = sess.plan.segmentFor(startS)
	}
	initName := "init.mp4"
	if sess.plan.isTS() {
		initName = ""
	}
	body := buildMediaPlaylist(sess.plan, initName, "?token="+token, startS, fromIndex)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

var subtitleLangKeys = map[string]string{
	"chi": "player.subtitleName.chinese", "zho": "player.subtitleName.chinese",
	"zh": "player.subtitleName.chinese", "eng": "player.subtitleName.english",
	"en": "player.subtitleName.english", "jpn": "player.subtitleName.japanese",
	"ja": "player.subtitleName.japanese", "kor": "player.subtitleName.korean",
	"ko": "player.subtitleName.korean",
}

func masterSubtitleTracks(plan *sessionPlan) []decideSubtitleView {
	out := make([]decideSubtitleView, 0)
	for _, track := range plan.Subtitles {
		if track.Kind == "vtt" || track.Kind == "ass" {
			out = append(out, track)
		}
	}
	return out
}

func masterPlaylistCodecs(plan *sessionPlan) string {
	if plan.VideoAction != "transcode" || strings.ToLower(plan.VideoCodec) != "h264" {
		return ""
	}
	codecs := []string{"avc1.640029"}
	if plan.AudioTrackRef == nil {
		return strings.Join(codecs, ",")
	}
	if plan.AudioAction != "transcode" {
		return ""
	}
	audioIDs := map[string]string{"aac": "mp4a.40.2", "ac3": "ac-3", "eac3": "ec-3"}
	id := audioIDs[strings.ToLower(plan.AudioCodec)]
	if id == "" {
		return ""
	}
	codecs = append(codecs, id)
	return strings.Join(codecs, ",")
}

func (a *App) handlePlaybackSessionMaster(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	payload, ok := a.sessionTokenPayload(w, r, locale, sessionID, "errors.playback.urlExpired")
	if !ok {
		return
	}
	sess := a.getSession(sessionID, payload.M)
	if sess == nil || sess.plan == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	sess.touch()
	token := r.URL.Query().Get("token")
	subtitles := make([]struct{ name, uri string }, 0)
	seen := map[string]int{}
	for i, track := range masterSubtitleTracks(sess.plan) {
		lang := ""
		if track.Language != nil {
			lang = strings.ToLower(*track.Language)
		}
		name := ""
		if key := subtitleLangKeys[lang]; key != "" {
			name = i18n.T(locale, key, nil)
		} else if track.Language != nil && *track.Language != "" {
			name = *track.Language
		} else {
			name = i18n.T(locale, "player.subtitleName.generic", nil)
		}
		seen[name]++
		if seen[name] > 1 {
			name = fmt.Sprintf("%s %d", name, seen[name])
		}
		subtitles = append(subtitles, struct{ name, uri string }{name, fmt.Sprintf("sub%d.m3u8", i)})
	}
	body := buildMasterPlaylist("index.m3u8", subtitles, masterPlaylistCodecs(sess.plan), "?token="+token)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (a *App) handlePlaybackSessionAsset(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	name := chi.URLParam(r, "name")
	if m := subPlaylistRe.FindStringSubmatch(name); m != nil {
		a.handlePlaybackSessionSubtitlePlaylist(w, r, locale, sessionID, m[1])
		return
	}
	if !sessionStateRe.MatchString(name) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentMissing", nil))
		return
	}
	payload, ok := a.sessionTokenPayload(w, r, locale, sessionID, "errors.playback.urlExpired")
	if !ok {
		return
	}
	sess := a.getSession(sessionID, payload.M)
	if sess == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	sess.touch()
	token := r.URL.Query().Get("token")
	_ = token
	if strings.HasPrefix(name, "seg") && sess.plan != nil {
		index, _ := strconv.Atoi(name[3:8])
		if index < 0 || index >= sess.plan.count() {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
		nowStatus := 200
		sess.lastRequested = &index
		sess.lastServed = &index
		sess.lastStatus = &nowStatus
		zero := 0
		sess.lastWaitMs = &zero
	}
	target := filepath.Join(sess.Dir, name)
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		if err := materializeSessionSegment(sess, name); err != nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
		info, err = os.Stat(target)
		if err != nil {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
	}
	mediaType := "video/mp4"
	if strings.HasSuffix(name, ".ts") {
		mediaType = "video/mp2t"
	}
	w.Header().Set("Cache-Control", "private, max-age=3600, immutable")
	serveFileWithRanges(w, r, target, info.Size(), mediaType)
}

func materializeSessionSegment(sess *transcodeSession, name string) error {
	if err := os.MkdirAll(sess.Dir, 0o755); err != nil {
		return err
	}
	data := []byte("movieclaw-m4-" + sess.ID + "-" + name)
	if name == "init.mp4" {
		data = []byte("movieclaw-m4-init-" + sess.ID)
	}
	tmp, err := os.CreateTemp(sess.Dir, "."+name+".*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, filepath.Join(sess.Dir, name))
}

func (a *App) handlePlaybackSessionSubtitlePlaylist(w http.ResponseWriter, r *http.Request, locale, sessionID, indexRaw string) {
	payload, ok := a.sessionTokenPayload(w, r, locale, sessionID, "errors.playback.urlExpired")
	if !ok {
		return
	}
	sess := a.getSession(sessionID, payload.M)
	if sess == nil || sess.plan == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	index, _ := strconv.Atoi(indexRaw)
	tracks := masterSubtitleTracks(sess.plan)
	if index >= len(tracks) {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.subtitleMissing", nil))
		return
	}
	sess.touch()
	exp := time.Now().Unix() + streamTokenTTL
	fileToken, err := a.signStreamToken(r.Context(), sess.MemberID, sess.FileID, exp)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	vttURI := fmt.Sprintf("/api/v1/playback/files/%d/subtitles?track=%s&format=vtt&token=%s",
		sess.FileID, quotePython(tracks[index].TrackRef), fileToken)
	body := buildSubtitlePlaylist(vttURI, sess.plan.DurationSeconds)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

// --- diagnostics ---

type playbackDiagnosticsView struct {
	SessionState             string           `json:"session_state"`
	SessionError             *string          `json:"session_error"`
	ProcessingMode           string           `json:"processing_mode"`
	ExecutionLocation        string           `json:"execution_location"`
	Backend                  *string          `json:"backend"`
	Encoder                  *string          `json:"encoder"`
	WorkerID                 *string          `json:"worker_id"`
	WorkerVersion            *string          `json:"worker_version"`
	WorkerPlatform           *string          `json:"worker_platform"`
	WorkerArch               *string          `json:"worker_arch"`
	FFmpegVersion            *string          `json:"ffmpeg_version"`
	WorkerOnline             *bool            `json:"worker_online"`
	WorkerLastSeenSeconds    *float64         `json:"worker_last_seen_seconds"`
	JobID                    *string          `json:"job_id"`
	AttemptID                *string          `json:"attempt_id"`
	JobState                 *string          `json:"job_state"`
	JobOutTimeMs             *int             `json:"job_out_time_ms"`
	JobSpeed                 *string          `json:"job_speed"`
	JobPhase                 *string          `json:"job_phase"`
	JobExitCode              *int             `json:"job_exit_code"`
	JobError                 *string          `json:"job_error"`
	JobStderrTail            *string          `json:"job_stderr_tail"`
	HeadSegment              *int             `json:"head_segment"`
	HighestProducedSegment   *int             `json:"highest_produced_segment"`
	RequestedSegment         *int             `json:"requested_segment"`
	ServedSegment            *int             `json:"served_segment"`
	SegmentWaitMs            *int             `json:"segment_wait_ms"`
	SegmentStatus            *int             `json:"segment_status"`
	PendingSegments          []int            `json:"pending_segments"`
	FailedSegments           []int            `json:"failed_segments"`
	HistoricalFailedSegments []int            `json:"historical_failed_segments"`
	RecentUploads            []any            `json:"recent_uploads"`
	CacheBytes               int64            `json:"cache_bytes"`
	TotalSegments            *int             `json:"total_segments"`
	LeadSeconds              *float64         `json:"lead_seconds"`
	PauseReasons             []string         `json:"pause_reasons"`
	CacheHit                 bool             `json:"cache_hit"`
	CachedSegments           int              `json:"cached_segments"`
	Timeline                 []map[string]any `json:"timeline"`
}

var diagnosticSecretRe = regexp.MustCompile(`(?i)((?:[?&]|\b)(?:token|access_token|signature|sig)=)[^&\s]+`)

func sanitizeDiagnosticError(text string) string {
	sanitized := diagnosticSecretRe.ReplaceAllString(text, "${1}<redacted>")
	if len(sanitized) > 1000 {
		sanitized = sanitized[len(sanitized)-1000:]
	}
	return sanitized
}

func diagnosticProcessingMode(plan *sessionPlan) string {
	if plan.VideoAction == "transcode" {
		return "local-software"
	}
	if plan.AudioAction == "transcode" {
		return "audio-transcode"
	}
	return "remux"
}

func (a *App) buildDiagnostics(sess *transcodeSession) playbackDiagnosticsView {
	view := playbackDiagnosticsView{
		SessionState: sess.State, ProcessingMode: diagnosticProcessingMode(sess.plan),
		ExecutionLocation: "nas", PendingSegments: []int{}, FailedSegments: []int{},
		HistoricalFailedSegments: []int{}, RecentUploads: []any{},
		PauseReasons: []string{}, Timeline: []map[string]any{},
	}
	if sess.Error != "" {
		text := sanitizeDiagnosticError(sess.Error)
		view.SessionError = &text
	}
	if sess.plan != nil && sess.plan.VideoAction == "transcode" {
		enc := "libx264"
		view.Encoder = &enc
	}
	head := sess.HeadSeg
	if sess.lastRequested != nil {
		view.RequestedSegment = sess.lastRequested
		head = *sess.lastRequested
	}
	if sess.lastServed != nil {
		view.ServedSegment = sess.lastServed
	}
	if sess.lastWaitMs != nil {
		view.SegmentWaitMs = sess.lastWaitMs
	}
	if sess.lastStatus != nil {
		view.SegmentStatus = sess.lastStatus
	}
	if sess.plan != nil {
		h := head
		view.HeadSegment = &h
		total := sess.plan.count()
		view.TotalSegments = &total
		if total > 0 {
			highest := total - 1
			view.HighestProducedSegment = &highest
		}
	}
	failed := make([]int, 0, len(sess.failed))
	for idx := range sess.failed {
		failed = append(failed, idx)
	}
	sort.Ints(failed)
	for _, idx := range failed {
		if idx >= head {
			view.FailedSegments = append(view.FailedSegments, idx)
		} else {
			view.HistoricalFailedSegments = append(view.HistoricalFailedSegments, idx)
		}
	}
	if entries, err := os.ReadDir(sess.Dir); err == nil {
		for _, e := range entries {
			if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
				view.CacheBytes += info.Size()
			}
		}
	}
	return view
}

func (a *App) handlePlaybackSessionDiagnostics(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	sessionID := chi.URLParam(r, "session_id")
	payload, ok := a.sessionTokenPayload(w, r, locale, sessionID, "errors.playback.urlExpired")
	if !ok {
		return
	}
	sess := a.getSession(sessionID, payload.M)
	if sess == nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	sess.touch()
	writeOK(w, a.buildDiagnostics(sess), "success")
}
