package httpapi

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/amby/amby/server/internal/apperr"
	"github.com/amby/amby/server/internal/i18n"
)

type sessionPlan struct {
	Tier            int
	Container       string
	VideoAction     string
	VideoCodec      string
	AudioAction     string
	AudioCodec      string
	AudioTrackRef   *string
	AudioChannels   *int
	AudioDownmix    bool
	Subtitles       []decideSubtitleView
	DurationSeconds float64
	Boundaries      []float64
	SegmentSeconds  float64

	SourceVideoCodec string
	SourceBitDepth   *int
	SourceColor      string
	DolbyVision      string
	ToneMap          bool
	Height           *int
	BitrateCapBps    *int64
	BurnSubtitle     *string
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
	if p == nil {
		return false
	}
	return strings.HasSuffix(p.Container, "-ts")
}

func (p *sessionPlan) hasSegmentPlan() bool {
	return p != nil && len(p.Boundaries) > 0
}

func (p *sessionPlan) seekPad(index int) float64 {
	if p == nil || index < 0 || index >= p.count() {
		return 0.5
	}
	return math.Min(0.5, p.durationOf(index)/2)
}

func (p *sessionPlan) segmentPattern() string {
	if p.isTS() {
		return "seg%05d.ts"
	}
	return "seg%05d.m4s"
}

type remoteUploadRecord struct {
	Name             string `json:"name"`
	Status           int    `json:"status"`
	ReceivedBytes    int    `json:"received_bytes"`
	ContentLength    *int   `json:"content_length"`
	TransferEncoding string `json:"transfer_encoding"`
	OccurredAtMs     int64  `json:"occurred_at_ms"`
}

type partialSegment struct {
	mu        sync.Mutex
	Index     int
	Path      string
	Job       string
	NextPart  int
	Size      int64
	Done      bool
	failed    bool
	changedMu sync.Mutex
	Changed   chan struct{}
}

func (p *partialSegment) notify() {
	p.changedMu.Lock()
	if p.Changed != nil {
		close(p.Changed)
	}
	p.Changed = make(chan struct{})
	p.changedMu.Unlock()
}

func (p *partialSegment) waitChannel() chan struct{} {
	p.changedMu.Lock()
	defer p.changedMu.Unlock()
	if p.Changed == nil {
		p.Changed = make(chan struct{})
	}
	return p.Changed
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
	ErrorRef  map[string]any

	Tier           int
	HWBackend      string
	SourcePath     string
	ConcatList     *string
	DisplayName    string
	DeviceID       string
	ExportID       string
	AttemptID      string
	PlaylistStart  int64
	Remote         bool
	RemoteWorkerID string
	RemoteJobID    string
	RemoteRestart  bool
	RemoteSrcURL   string
	RemoteArtBase  string
	RemoteArtSuf   string
	Progressive    bool
	Placeholder    bool
	StderrTail     []string
	PauseReasons   map[string]bool

	Process       *exec.Cmd
	ProcessDone   chan struct{}
	ProcessExited bool
	ProcessCode   int
	TerminatingID int
	StderrDone    chan struct{}

	CompletedSegments    map[int]bool
	RemoteUploads        []remoteUploadRecord
	RemoteFailedSegments map[int]bool
	RemoteSegmentRetries map[int]int
	Partials             map[int]*partialSegment
	PendingSegments      map[int]int
	PendingSince         map[int]time.Time
	RecentRequests       []recentRequest
	UnreachableSegments  map[int]bool
	EmptyRestarts        map[int]int
	SourceMarks          map[string]int
	Timeline             []map[string]any
	TimelineOffset       time.Time
	PauseAt              time.Time
	LastDisconnectAt     *time.Time

	RestartGeneration int
	RestartTarget     int
	CacheHit          bool
	CachedSegments    int
	Cache             bool
	manifest          *sessionManifest
	playlistSigMtime  int64
	playlistSigSize   int64
	remoteDirMtime    int64

	lastRequested     *int
	lastRequestedAtMs *int64
	lastServed        *int
	lastServedAtMs    *int64
	lastStatus        *int
	lastWaitMs        *int
	failed            map[int]bool

	mu         sync.Mutex
	restartMu  sync.Mutex
	timelineMu sync.Mutex
	uploadsMu  sync.Mutex
	failedMu   sync.Mutex
	partialsMu sync.Mutex
	changedMu  sync.Mutex
	changed    chan struct{}
}

type recentRequest struct {
	Index   int
	Arrived time.Time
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
	duration := 0.0
	if file.DurationSeconds != nil && *file.DurationSeconds > 0 {
		duration = float64(*file.DurationSeconds)
	}
	return buildSessionPlanWithDuration(decision, file, duration, nil)
}

func computeUniformPlan(duration float64, target float64) []float64 {
	count := int(math.Ceil(duration / target))
	if count < 1 {
		count = 1
	}
	boundaries := make([]float64, count)
	for i := range boundaries {
		boundaries[i] = float64(i) * target
	}
	return boundaries
}

func computeKeyframePlan(keyframes []float64, duration float64) []float64 {
	boundaries := []float64{0}
	sorted := append([]float64(nil), keyframes...)
	sort.Float64s(sorted)
	for _, t := range sorted {
		if t >= duration {
			break
		}
		if t < 0.5 || t <= boundaries[len(boundaries)-1] {
			continue
		}
		boundaries = append(boundaries, t)
	}
	return boundaries
}

func buildSessionPlanWithDuration(decision playbackDecisionView, file *streamFile, duration float64, keyframes []float64) *sessionPlan {
	const target = 4.0
	var boundaries []float64
	if duration > 0 {
		if decision.Video.Action == "transcode" {
			boundaries = computeUniformPlan(duration, target)
		} else if len(keyframes) > 0 {
			boundaries = computeKeyframePlan(keyframes, duration)
		}
	}
	sourceBitDepth := file.BitDepth
	dolbyVision := ""
	if file.DVProfile != nil && *file.DVProfile >= 5 {
		dolbyVision = "apply"
	} else if file.DVProfile != nil && *file.DVProfile > 0 {
		dolbyVision = "keep"
	}
	var burnSubtitle *string
	if ref, ok := decision.Video.BurnSubtitle.(string); ok && ref != "" {
		burnSubtitle = &ref
	}
	var bitrateCap *int64
	switch v := decision.Video.BitrateCapBps.(type) {
	case float64:
		n := int64(v)
		bitrateCap = &n
	case int64:
		n := v
		bitrateCap = &n
	case int:
		n := int64(v)
		bitrateCap = &n
	}
	p := &sessionPlan{
		Tier:             decision.Tier,
		Container:        decision.Container,
		VideoAction:      decision.Video.Action,
		VideoCodec:       derefStr(decision.Video.Codec),
		AudioAction:      decision.Audio.Action,
		AudioCodec:       derefStr(decision.Audio.Codec),
		AudioTrackRef:    decision.Audio.TrackRef,
		AudioChannels:    decision.Audio.Channels,
		AudioDownmix:     decision.Audio.Downmix,
		Subtitles:        decision.Subtitles,
		DurationSeconds:  duration,
		Boundaries:       boundaries,
		SegmentSeconds:   target,
		SourceVideoCodec: derefStr(file.VideoCodec),
		SourceBitDepth:   sourceBitDepth,
		SourceColor:      derefStr(file.ColorSpace),
		DolbyVision:      dolbyVision,
		ToneMap:          decision.Video.ToneMap,
		Height:           decision.Video.Height,
		BitrateCapBps:    bitrateCap,
		BurnSubtitle:     burnSubtitle,
	}
	if p.Container == "" {
		p.Container = "hls-fmp4"
	}
	return p
}

func (a *App) getSessionAny(sessionID string) *transcodeSession {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	return a.sessions[sessionID]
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

func (s *transcodeSession) notifyChanged() {
	s.changedMu.Lock()
	if s.changed != nil {
		close(s.changed)
	}
	s.changed = make(chan struct{})
	s.changedMu.Unlock()
}

func (s *transcodeSession) waitChanged() chan struct{} {
	s.changedMu.Lock()
	defer s.changedMu.Unlock()
	if s.changed == nil {
		s.changed = make(chan struct{})
	}
	return s.changed
}

// --- HLS builders (mirrors amby_playback.hls_vod) ---

func buildMediaPlaylist(plan *sessionPlan, initName string, query string, startS float64, fromIndex int) string {
	return buildMediaPlaylistNamed(plan, initName, plan.segmentPattern(), query, startS, fromIndex)
}

func buildMediaPlaylistNamed(plan *sessionPlan, initName, segmentFormat, query string, startS float64, fromIndex int) string {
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
	for i := fromIndex; i < plan.count(); i++ {
		lines = append(lines, fmt.Sprintf("#EXTINF:%.6f,", plan.durationOf(i)))
		lines = append(lines, fmt.Sprintf(segmentFormat, i)+query)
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
	failed := sess.getState() == "failed" && !sess.Remote
	var errText any
	if failed {
		if text := sanitizeDiagnosticError(sessionErrorText(locale, sess)); text != "" {
			errText = text
		}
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
	if sess.plan.hasSegmentPlan() {
		startS := float64(sess.PlaylistStart) / 1000
		consumesPartial := strings.Contains(r.Header.Get("User-Agent"), "AppleCoreMedia") || r.URL.Query().Get("partial") == "1"
		if sess.Progressive && consumesPartial {
			startS = sess.plan.Boundaries[sess.plan.segmentFor(startS)]
		}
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
		return
	}
	playlistPath := sess.planPlaylistPath()
	raw, err := os.ReadFile(playlistPath)
	if err != nil {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.sessionMissing", nil))
		return
	}
	body := playlistWithTokens(string(raw), token)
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
	if sess == nil || sess.plan == nil || !sess.plan.hasSegmentPlan() {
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
	target := filepath.Join(sess.Dir, name)
	if sess.plan.hasSegmentPlan() && strings.HasPrefix(name, "seg") {
		index, _ := strconv.Atoi(name[3:8])
		if index < 0 || index >= sess.plan.count() {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
		consumesPartial := strings.Contains(r.Header.Get("User-Agent"), "AppleCoreMedia") || r.URL.Query().Get("partial") == "1"
		allowPartial := sess.Progressive && consumesPartial
		result, errKey := a.ensureSegment(r.Context(), sess, index, allowPartial)
		if result == nil {
			if errKey == "" {
				errKey = "errors.playback.segmentPending"
			}
			writeAppError(w, r, locale, apperr.NotFound(errKey, nil))
			return
		}
		if result.partial != nil {
			a.servePartialSegment(w, r, sess, result.partial, target)
			return
		}
		if result.path != "" {
			target = result.path
		}
		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
	} else if name == initName {
		if sess.Placeholder {
			if err := materializeSessionSegment(sess, name); err != nil {
				writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
				return
			}
		} else if !waitForInitFile(r.Context(), sess, target) {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
		if info, err := os.Stat(target); err != nil || info.Size() == 0 {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
	} else {
		info, err := os.Stat(target)
		if err != nil || !info.Mode().IsRegular() {
			writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
			return
		}
	}
	info, err := os.Stat(target)
	if err != nil || info.Size() == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.playback.segmentPending", nil))
		return
	}
	mediaType := "video/mp4"
	if strings.HasSuffix(name, ".ts") {
		mediaType = "video/mp2t"
	}
	w.Header().Set("Cache-Control", "private, max-age=3600, immutable")
	cw := &trackingResponseWriter{ResponseWriter: w}
	serveFileWithRanges(cw, r, target, info.Size(), mediaType)
	if cw.failed {
		a.noteStreamDisconnect(sessionID)
	}
}

type trackingResponseWriter struct {
	http.ResponseWriter
	failed bool
}

func (t *trackingResponseWriter) Write(p []byte) (int, error) {
	n, err := t.ResponseWriter.Write(p)
	if err != nil {
		t.failed = true
	}
	return n, err
}

func (t *trackingResponseWriter) Flush() {
	if f, ok := t.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (a *App) servePartialSegment(w http.ResponseWriter, r *http.Request, sess *transcodeSession, partial *partialSegment, finalPath string) {
	handle, err := os.Open(partial.Path)
	if err != nil {
		if info, ferr := os.Stat(finalPath); ferr == nil && info.Mode().IsRegular() && info.Size() > 0 {
			w.Header().Set("Cache-Control", "private, max-age=3600, immutable")
			cw := &trackingResponseWriter{ResponseWriter: w}
			serveFileWithRanges(cw, r, finalPath, info.Size(), "video/mp4")
			if cw.failed {
				a.noteStreamDisconnect(sess.ID)
			}
			return
		}
		writeAppError(w, r, localeFrom(r), apperr.NotFound("errors.playback.segmentPending", nil))
		return
	}
	defer func() { _ = handle.Close() }()
	flusher, _ := w.(http.Flusher)
	abort := func() {
		if flusher != nil {
			flusher.Flush()
		}
		panic(http.ErrAbortHandler)
	}
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Amby-Partial-Segment", "1")
	w.Header().Set("X-MovieClaw-Partial-Segment", "1")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if flusher != nil {
		flusher.Flush()
	}
	sent := int64(0)
	buf := make([]byte, 64*1024)
	for {
		if r.Context().Err() != nil {
			a.noteStreamDisconnect(sess.ID)
			abort()
		}
		changed := partial.waitChannel()
		partial.mu.Lock()
		failed := partial.failed
		committed := partial.Size
		done := partial.Done
		partial.mu.Unlock()
		if failed {
			abort()
		}
		if committed > sent {
			toRead := committed - sent
			for toRead > 0 {
				n := int64(len(buf))
				if n > toRead {
					n = toRead
				}
				read, rerr := handle.ReadAt(buf[:n], sent)
				if read > 0 {
					nw, werr := w.Write(buf[:read])
					sent += int64(nw)
					toRead -= int64(read)
					if werr != nil || nw != read {
						a.noteStreamDisconnect(sess.ID)
						abort()
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
				if rerr != nil {
					break
				}
			}
			continue
		}
		if done {
			return
		}
		timer := time.NewTimer(partialIdleTimeout)
		select {
		case <-changed:
			timer.Stop()
		case <-r.Context().Done():
			timer.Stop()
			a.noteStreamDisconnect(sess.ID)
			return
		case <-timer.C:
			partial.mu.Lock()
			failedNow := partial.failed
			committedNow := partial.Size
			doneNow := partial.Done
			partial.mu.Unlock()
			if committedNow > sent {
				continue
			}
			if doneNow || failedNow {
				continue
			}
			abort()
		}
	}
}

func materializeSessionSegment(sess *transcodeSession, name string) error {
	if err := os.MkdirAll(sess.Dir, 0o755); err != nil {
		return err
	}
	data := []byte("amby-m4-" + sess.ID + "-" + name)
	if name == "init.mp4" {
		data = []byte("amby-m4-init-" + sess.ID)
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
	if sess == nil || sess.plan == nil || !sess.plan.hasSegmentPlan() {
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
	if payload.Sh != nil && payload.Exp < exp {
		exp = payload.Exp
	}
	fileToken, err := a.signStreamTokenGrant(r.Context(), sess.MemberID, payload.Sh, sess.FileID, exp)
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

func diagnosticErrorPtr(text string) *string {
	if text == "" {
		return nil
	}
	sanitized := sanitizeDiagnosticError(text)
	return &sanitized
}

func diagnosticProcessingMode(plan *sessionPlan, remote bool, hwBackend string) string {
	if remote {
		return "remote-hardware"
	}
	if plan != nil && plan.VideoAction == "transcode" {
		if hwBackend != "" {
			return "local-hardware"
		}
		return "local-software"
	}
	if plan != nil && plan.AudioAction == "transcode" {
		return "audio-transcode"
	}
	return "remux"
}

func diagnosticEncoder(plan *sessionPlan, remote bool, hwBackend string, locale string) *string {
	_ = remote
	_ = locale
	if plan == nil || plan.VideoAction != "transcode" {
		return nil
	}
	if hwBackend != "" {
		if def, ok := hwBackendDefs[hwBackend]; ok {
			encoder := def.Encoder
			return &encoder
		}
	}
	enc := "libx264"
	return &enc
}

func (a *App) diagnosticLeadSeconds(sess *transcodeSession) *float64 {
	sess.mu.Lock()
	plan := sess.plan
	if plan == nil || len(plan.Boundaries) == 0 {
		sess.mu.Unlock()
		return nil
	}
	head := sess.HeadSeg
	lastRequested := sess.lastRequested
	sess.mu.Unlock()
	produced := a.highestProduced(sess)
	var lead float64
	if produced < head {
		lead = 0
	} else {
		playhead := head
		if lastRequested != nil && *lastRequested >= head {
			playhead = *lastRequested
		}
		if playhead >= len(plan.Boundaries) {
			playhead = len(plan.Boundaries) - 1
		}
		end := plan.DurationSeconds
		if produced+1 < len(plan.Boundaries) {
			end = plan.Boundaries[produced+1]
		}
		lead = end - plan.Boundaries[playhead]
		if lead < 0 {
			lead = 0
		}
	}
	return &lead
}

func (a *App) diagnosticCacheBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			if info, ierr := d.Info(); ierr == nil && info.Mode().IsRegular() {
				total += info.Size()
			}
		}
		return nil
	})
	return total
}

func snapshotString(worker map[string]any, key string) *string {
	v, ok := worker[key]
	if !ok || v == nil {
		return nil
	}
	switch x := v.(type) {
	case string:
		if x == "" {
			return nil
		}
		return &x
	case *string:
		if x == nil || *x == "" {
			return nil
		}
		v := *x
		return &v
	}
	return nil
}

func (a *App) buildDiagnostics(sess *transcodeSession, locale string) playbackDiagnosticsView {
	plan := sess.plan
	sess.mu.Lock()
	state := sess.State
	remote := sess.Remote
	hwBackend := sess.HWBackend
	remoteWorkerID := sess.RemoteWorkerID
	remoteJobID := sess.RemoteJobID
	remoteRestarting := sess.RemoteRestart
	headSeg := sess.HeadSeg
	lastRequested := sess.lastRequested
	lastServed := sess.lastServed
	lastWaitMs := sess.lastWaitMs
	lastStatus := sess.lastStatus
	cacheHit := sess.CacheHit
	cachedSegments := sess.CachedSegments
	pending := map[int]int{}
	for k, v := range sess.PendingSegments {
		pending[k] = v
	}
	failedSegments := map[int]bool{}
	for k := range sess.RemoteFailedSegments {
		failedSegments[k] = true
	}
	pauseReasons := make([]string, 0, len(sess.PauseReasons))
	for k := range sess.PauseReasons {
		pauseReasons = append(pauseReasons, k)
	}
	timeline := append([]map[string]any(nil), sess.Timeline...)
	uploads := append([]remoteUploadRecord(nil), sess.RemoteUploads...)
	sess.mu.Unlock()

	view := playbackDiagnosticsView{
		SessionState:             state,
		ProcessingMode:           diagnosticProcessingMode(plan, remote, hwBackend),
		ExecutionLocation:        "nas",
		PendingSegments:          []int{},
		FailedSegments:           []int{},
		HistoricalFailedSegments: []int{},
		RecentUploads:            []any{},
		PauseReasons:             []string{},
		CacheHit:                 cacheHit,
		CachedSegments:           cachedSegments,
		Timeline:                 []map[string]any{},
	}
	if remote {
		view.ExecutionLocation = "remote_worker"
	}
	if hwBackend != "" {
		hb := hwBackend
		view.Backend = &hb
	}
	view.Encoder = diagnosticEncoder(plan, remote, hwBackend, locale)

	var worker map[string]any
	if remoteWorkerID != "" && a.workers != nil {
		for _, item := range a.workers.snapshot() {
			if wid, _ := item["worker_id"].(string); wid == remoteWorkerID {
				worker = item
				break
			}
		}
	}
	if remoteWorkerID != "" {
		view.WorkerID = &remoteWorkerID
	}
	if worker != nil {
		view.WorkerVersion = snapshotString(worker, "worker_version")
		view.WorkerPlatform = snapshotString(worker, "platform")
		view.WorkerArch = snapshotString(worker, "arch")
		view.FFmpegVersion = snapshotString(worker, "ffmpeg_version")
		online, _ := worker["online"].(bool)
		view.WorkerOnline = &online
		if v, ok := worker["last_seen_seconds"]; ok && v != nil {
			if f, ok := numberFloat(v); ok {
				view.WorkerLastSeenSeconds = &f
			}
		}
	} else if remoteRestarting {
		view.WorkerOnline = nil
	} else {
		offline := false
		view.WorkerOnline = &offline
	}

	var job map[string]any
	if remoteJobID != "" {
		view.JobID = &remoteJobID
		view.AttemptID = &remoteJobID
		if a.workers != nil {
			job = a.workers.jobState(remoteJobID)
		}
	}
	var jobError *string
	if job != nil {
		if s, ok := job["type"].(string); ok {
			view.JobState = &s
		}
		if n, ok := strictIntValue(job["out_time_ms"]); ok {
			view.JobOutTimeMs = &n
		}
		if s, ok := job["speed"].(string); ok {
			view.JobSpeed = &s
		}
		if s, ok := job["phase"].(string); ok {
			view.JobPhase = &s
		}
		if n, ok := strictIntValue(job["exit_code"]); ok {
			view.JobExitCode = &n
		}
		if s, ok := job["error"].(string); ok && s != "" {
			jobError = diagnosticErrorPtr(s)
			view.JobError = jobError
		}
		if s, ok := job["stderr_tail"].(string); ok && s != "" {
			view.JobStderrTail = diagnosticErrorPtr(s)
		}
	}
	errorText := sessionErrorText(locale, sess)
	if errorText != "" {
		view.SessionError = diagnosticErrorPtr(errorText)
	}
	if view.SessionError == nil {
		view.SessionError = jobError
	}

	if plan != nil && len(plan.Boundaries) > 0 {
		h := headSeg
		view.HeadSegment = &h
		total := len(plan.Boundaries)
		view.TotalSegments = &total
		highest := a.highestProduced(sess)
		view.HighestProducedSegment = &highest
		view.LeadSeconds = a.diagnosticLeadSeconds(sess)
	}
	if lastRequested != nil {
		v := *lastRequested
		view.RequestedSegment = &v
	}
	if lastServed != nil {
		v := *lastServed
		view.ServedSegment = &v
	}
	if lastWaitMs != nil {
		v := *lastWaitMs
		view.SegmentWaitMs = &v
	}
	if lastStatus != nil {
		v := *lastStatus
		view.SegmentStatus = &v
	}

	pendingList := make([]int, 0, len(pending))
	for idx := range pending {
		pendingList = append(pendingList, idx)
	}
	sort.Ints(pendingList)
	if len(pendingList) > 32 {
		pendingList = pendingList[:32]
	}
	view.PendingSegments = pendingList

	cursor := headSeg
	if lastRequested != nil {
		cursor = *lastRequested
	} else if lastServed != nil {
		cursor = *lastServed
	}
	failedList := make([]int, 0, len(failedSegments))
	for idx := range failedSegments {
		failedList = append(failedList, idx)
	}
	sort.Ints(failedList)
	for _, idx := range failedList {
		if idx >= cursor {
			if len(view.FailedSegments) < 32 {
				view.FailedSegments = append(view.FailedSegments, idx)
			}
		} else if len(view.HistoricalFailedSegments) < 32 {
			view.HistoricalFailedSegments = append(view.HistoricalFailedSegments, idx)
		}
	}

	for i := len(uploads) - 1; i >= 0 && len(view.RecentUploads) < 12; i-- {
		view.RecentUploads = append(view.RecentUploads, uploads[i])
	}
	view.CacheBytes = a.diagnosticCacheBytes(sess.Dir)
	sort.Strings(pauseReasons)
	if pauseReasons == nil {
		pauseReasons = []string{}
	}
	view.PauseReasons = pauseReasons
	sort.SliceStable(timeline, func(i, j int) bool {
		return timelineNumber(timeline[i]["t"]) < timelineNumber(timeline[j]["t"])
	})
	if timeline != nil {
		view.Timeline = timeline
	}
	return view
}

func timelineNumber(v any) float64 {
	if f, ok := numberFloat(v); ok {
		return f
	}
	if n, ok := strictIntValue(v); ok {
		return float64(n)
	}
	return 0
}

func numberFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	}
	return 0, false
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
	writeOK(w, a.buildDiagnostics(sess, locale), "success")
}
