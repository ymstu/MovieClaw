package httpapi

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/library"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
)

const (
	sessionMinFreeBytes    = 2 * 1024 * 1024 * 1024
	sessionResumeFreeBytes = 4 * 1024 * 1024 * 1024
	sessionIdleTimeout     = 180 * time.Second
	streamDisconnectReap   = 20 * time.Second
	sessionReapInterval    = 5 * time.Second
	segmentWaitTimeout     = 30 * time.Second
	segmentPollInterval    = 50 * time.Millisecond
	vodFastFailWindow      = 300 * time.Millisecond
	acceptWaitTimeout      = 8 * time.Second
	restartAheadSegments   = 1
	probeGrace             = 3 * time.Second
	probeWindow            = 10 * time.Second
	largeSeekGapSegments   = 4
	maxEmptyRestarts       = 1
	maxSegmentRetries      = 2
	partialIdleTimeout     = 10 * time.Second
	leadHighSeconds        = 120.0
	leadLowSeconds         = 60.0
	timelineLimit          = 400
	recentRequestsKeep     = 32
	pauseDisk              = "disk"
	pauseLead              = "lead"
	concatListName         = "source.concat"
)

var playlistWaitTimeout = 30 * time.Second

type sessionStartOptions struct {
	SegmentPlan   *sessionPlan
	HWBackend     string
	UseRemote     bool
	RemoteBaseURL string
	DisplayName   string
	DeviceID      string
	AttemptID     string
	SourceConcat  *string
	MaxTranscode  int
	MaxRemux      int
	QuotaBytes    int64
	Cache         bool
}

// playbackRejectionError maps directly to a 503 with its own message_key.
type playbackRejectionError struct {
	key    string
	params map[string]any
}

func (e *playbackRejectionError) Error() string {
	return sourceRenderRef(map[string]any{"message_key": e.key, "params": e.params})
}

type sessionStartError struct {
	ref  map[string]any
	text string
}

func newSessionStartError(ref map[string]any) *sessionStartError {
	return &sessionStartError{ref: ref, text: sourceRenderRef(ref)}
}

func newSessionStartText(text string) *sessionStartError {
	return &sessionStartError{text: text}
}

func (e *sessionStartError) Error() string { return e.text }

func sessionErrorToAppError(err error) error {
	var rej *playbackRejectionError
	if errors.As(err, &rej) {
		return apperr.New(503, "SERVICE_UNAVAILABLE", rej.key, rej.params)
	}
	var start *sessionStartError
	if errors.As(err, &start) {
		reason := map[string]any{"message": start.text}
		if start.ref != nil {
			if key, _ := start.ref["message_key"].(string); key != "" {
				reason["message_key"] = key
			}
			if params, ok := start.ref["params"].(map[string]any); ok {
				reason["params"] = params
			}
		}
		return apperr.New(503, "SERVICE_UNAVAILABLE", "errors.playback.startFailed", map[string]any{
			"reason": reason,
		})
	}
	return err
}

func refMap(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"message_key": key, "params": params}
}

func (s *transcodeSession) setErrorRef(ref map[string]any) {
	s.mu.Lock()
	s.ErrorRef = ref
	s.Error = sourceRenderRef(ref)
	s.mu.Unlock()
}

func (s *transcodeSession) setErrorText(text string) {
	s.mu.Lock()
	s.ErrorRef = nil
	s.Error = text
	s.mu.Unlock()
}

func (s *transcodeSession) clearError() {
	s.mu.Lock()
	s.ErrorRef = nil
	s.Error = ""
	s.mu.Unlock()
}

func (s *transcodeSession) markFailed(ref map[string]any) {
	s.mu.Lock()
	changed := s.State != "failed"
	s.State = "failed"
	s.ErrorRef = ref
	if ref != nil {
		s.Error = sourceRenderRef(ref)
	}
	s.mu.Unlock()
	_ = changed
}

func (s *transcodeSession) planPlaylistPath() string {
	if s.plan != nil && s.plan.hasSegmentPlan() {
		return filepath.Join(s.Dir, livePlaylistName)
	}
	return filepath.Join(s.Dir, indexPlaylistName)
}

func newJobID() string {
	return strings.ToUpper(strings.ReplaceAll(randomSessionID(), "", ""))[:26]
}

func autoQuotaBytes(root string) int64 {
	const (
		floor    = 2 * 1024 * 1024 * 1024
		ceiling  = 100 * 1024 * 1024 * 1024
		fallback = 10 * 1024 * 1024 * 1024
	)
	free, err := diskFreeBytes(root)
	if err != nil {
		return fallback
	}
	q := free / 4
	if q < floor {
		q = floor
	}
	if q > ceiling {
		q = ceiling
	}
	return q
}

func diskFreeBytes(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	_ = info
	var st syscall.Statfs_t
	if err := syscall.Statfs(path, &st); err != nil {
		return 0, err
	}
	return int64(st.Bavail) * int64(st.Bsize), nil
}

func dirSizeBytes(dir string) int64 {
	var total int64
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if info, err := d.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
		return nil
	})
	return total
}

func usageBytes(root string) int64 {
	if _, err := os.Stat(root); err != nil {
		return 0
	}
	return dirSizeBytes(root)
}

func (a *App) activeSessionsSnapshot() []*transcodeSession {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	out := make([]*transcodeSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		out = append(out, s)
	}
	return out
}

func (a *App) checkSessionCapacity(transcoding bool, maxTranscode, maxRemux int) error {
	if maxTranscode <= 0 {
		maxTranscode = 2
	}
	if maxRemux <= 0 {
		maxRemux = 4
	}
	usedTrans := 0
	usedRemux := 0
	for _, s := range a.activeSessionsSnapshot() {
		s.mu.Lock()
		active := s.State == "spawning" || s.State == "ready"
		s.mu.Unlock()
		if !active {
			continue
		}
		if s.Tier >= 3 {
			usedTrans++
		} else {
			usedRemux++
		}
	}
	if transcoding && usedTrans >= maxTranscode {
		return &playbackRejectionError{key: "errors.playback.transcodeLimit", params: map[string]any{
			"used": usedTrans, "limit": maxTranscode,
		}}
	}
	if !transcoding && usedRemux >= maxRemux {
		return &playbackRejectionError{key: "errors.playback.remuxLimit", params: map[string]any{
			"used": usedRemux, "limit": maxRemux,
		}}
	}
	return nil
}

func (a *App) checkSessionDisk(quotaBytes int64) error {
	if err := os.MkdirAll(a.Cfg.TranscodeDir, 0o755); err != nil {
		return err
	}
	free, err := diskFreeBytes(a.Cfg.TranscodeDir)
	if err != nil {
		return err
	}
	if free < sessionMinFreeBytes {
		return &playbackRejectionError{key: "errors.playback.lowDisk", params: map[string]any{
			"free": fmt.Sprintf("%.1f", float64(free)/(1024*1024*1024)),
		}}
	}
	if quotaBytes > 0 {
		usage := usageBytes(a.Cfg.TranscodeDir)
		if usage >= quotaBytes {
			return &playbackRejectionError{key: "errors.playback.cacheQuota", params: map[string]any{
				"quota": fmt.Sprintf("%.1f", float64(quotaBytes)/(1024*1024*1024)),
			}}
		}
	}
	return nil
}

func (a *App) startTranscodeSession(ctx context.Context, ownerID int64, file *streamFile, decision playbackDecisionView, startMs int64, opts sessionStartOptions) (*transcodeSession, error) {
	if decision.Tier == 0 {
		return nil, errors.New("direct play does not need a session")
	}
	plan := opts.SegmentPlan
	if plan == nil {
		plan = buildSessionPlan(decision, file)
	}
	transcoding := decision.Tier >= 3
	// Reap stale sessions before checking capacity.
	_ = a.reapSessions()
	if err := a.checkSessionCapacity(transcoding, opts.MaxTranscode, opts.MaxRemux); err != nil {
		return nil, err
	}
	quota := opts.QuotaBytes
	if quota == 0 {
		quota = autoQuotaBytes(a.Cfg.TranscodeDir)
	}
	if opts.Cache {
		a.evictColdCache(quota)
	}
	if err := a.checkSessionDisk(quota); err != nil {
		return nil, err
	}
	sourcePath := file.FilePath
	cloudSource := false
	if rec, err := a.Library.CloudFileByLibraryFile(ctx, file.ID); err == nil && rec != nil &&
		rec.State == library.CloudStateReady && strings.TrimSpace(rec.PublicToken) != "" {
		sourcePath = a.cloudRelaySourceURL(rec.PublicToken)
		cloudSource = true
	}
	placeholder := !opts.UseRemote && !cloudSource && localShouldUsePlaceholder(file)
	cacheEnabled := opts.Cache && plan.hasSegmentPlan() && !placeholder
	id := randomSessionID()
	dir := filepath.Join(a.Cfg.TranscodeDir, id)
	playlistStartMs := int64(0)
	headSeg := 0
	if plan.hasSegmentPlan() {
		playlistStartMs = startMs
		headSeg = plan.segmentFor(float64(startMs) / 1000)
		startMs = int64(plan.Boundaries[headSeg] * 1000)
	}
	now := time.Now()
	sess := &transcodeSession{
		ID: id, FileID: file.ID, MemberID: ownerID, State: "spawning", Dir: dir,
		plan: plan, StartMs: startMs, HeadSeg: headSeg, PlaylistStart: playlistStartMs,
		CreatedAt: now, LastPing: now, LastDisconnectAt: nil,
		Tier: decision.Tier, HWBackend: opts.HWBackend, SourcePath: sourcePath,
		DisplayName: opts.DisplayName, DeviceID: opts.DeviceID, AttemptID: opts.AttemptID,
		Remote: opts.UseRemote, ConcatList: opts.SourceConcat, Progressive: false,
		Cache:             cacheEnabled,
		PauseReasons:      map[string]bool{},
		CompletedSegments: map[int]bool{}, RemoteFailedSegments: map[int]bool{},
		RemoteSegmentRetries: map[int]int{}, Partials: map[int]*partialSegment{},
		PendingSegments: map[int]int{}, PendingSince: map[int]time.Time{},
		UnreachableSegments: map[int]bool{}, EmptyRestarts: map[int]int{},
		SourceMarks: map[string]int{}, Timeline: []map[string]any{},
		failed: map[int]bool{},
	}
	if cacheEnabled {
		a.assignCacheDirectory(sess, file, opts)
		dir = sess.Dir
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if sess.DisplayName == "" {
		sess.DisplayName = filepath.Base(file.FilePath)
	}
	if opts.SourceConcat != nil {
		if err := os.WriteFile(filepath.Join(dir, concatListName), []byte(*opts.SourceConcat), 0o644); err != nil {
			_ = os.RemoveAll(dir)
			return nil, err
		}
	}
	a.sessionMu.Lock()
	if a.sessions == nil {
		a.sessions = map[string]*transcodeSession{}
	}
	a.sessions[id] = sess
	a.sessionMu.Unlock()
	if sess.manifest != nil {
		a.saveSessionManifest(sess)
	}
	sess.markEvent("prep", map[string]any{"hit": sess.CacheHit})
	var runErr error
	if sess.CacheHit && a.segmentReady(sess, headSeg) {
		sess.setState("ready")
		sess.touch()
	} else if opts.UseRemote {
		runErr = a.spawnRemote(ctx, sess, opts.RemoteBaseURL)
	} else if placeholder {
		sess.Placeholder = true
		sess.setState("ready")
		sess.touch()
	} else {
		runErr = a.spawnLocal(ctx, sess, startNumberForPlan(sess))
	}
	if runErr != nil {
		a.removeSessionFromMap(id)
		_ = a.stopSessionInternal(sess, false)
		return nil, runErr
	}
	if file.DurationSeconds != nil && *file.DurationSeconds > 0 {
		a.scheduleTrickplay(file.ID, file.FilePath, *file.DurationSeconds,
			strings.ToLower(derefStr(file.Container)), 90*time.Second)
	}
	return sess, nil
}

func startNumberForPlan(sess *transcodeSession) *int {
	if sess.plan != nil && sess.plan.hasSegmentPlan() {
		n := sess.HeadSeg
		return &n
	}
	return nil
}

func localShouldUsePlaceholder(file *streamFile) bool {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		return true
	}
	path := file.FilePath
	if strings.EqualFold(filepath.Ext(path), ".strm") {
		source, ok := parseStrmFile(path)
		if !ok {
			return false
		}
		if source.remote != "" {
			return false
		}
		path = source.local
	}
	if isDiscContainer(derefStr(file.Container)) {
		if disc := discSourceForFile(file); disc != nil && len(disc.Clips) > 0 {
			if len(disc.Clips[0].ByteRanges) > 0 {
				return false
			}
			path = disc.Clips[0].Path
		}
	}
	return !looksLikeMediaFile(path)
}

func looksLikeMediaFile(path string) bool {
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() { _ = f.Close() }()
	buf := make([]byte, 512)
	n, _ := f.Read(buf)
	if n < 12 {
		return false
	}
	b := buf[:n]
	switch {
	case b[0] == 0x1A && b[1] == 0x45 && b[2] == 0xDF && b[3] == 0xA3: // EBML/MKV/WebM
		return true
	case n >= 8 && string(b[4:8]) == "ftyp": // MP4/MOV
		return true
	case string(b[:4]) == "RIFF": // AVI/WAV
		return true
	case string(b[:3]) == "FLV":
		return true
	case string(b[:4]) == "OggS":
		return true
	case b[0] == 0x47 && (n < 189 || b[188] == 0x47): // MPEG-TS
		return true
	case n >= 4 && b[0] == 0x00 && b[1] == 0x00 && b[2] == 0x01 && (b[3] == 0xBA || b[3] == 0xB3): // MPEG PS
		return true
	case n >= 12 && string(b[:4]) == "\x00\x00\x00\x0c" && string(b[4:8]) == "JPEG":
		return false
	}
	return false
}

func (s *transcodeSession) setState(state string) {
	s.mu.Lock()
	s.State = state
	s.mu.Unlock()
}

func (s *transcodeSession) getState() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.State
}

func strmFFmpegInputOptions(rawURL string, headers map[string]string) []string {
	args := []string{"-protocol_whitelist", "http,https,httpproxy,tcp,tls,crypto,rtsp,rtp,udp"}
	scheme := urlScheme(rawURL)
	if scheme == "http" || scheme == "https" {
		args = append(args, "-reconnect", "1", "-reconnect_on_network_error", "1",
			"-reconnect_delay_max", "10", "-rw_timeout", "30000000")
		extra := map[string]string{}
		for k, v := range headers {
			extra[k] = v
		}
		if ua, ok := extra["User-Agent"]; ok {
			args = append(args, "-user_agent", ua)
			delete(extra, "User-Agent")
		}
		if len(extra) > 0 {
			keys := make([]string, 0, len(extra))
			for k := range extra {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			var hdr strings.Builder
			for _, k := range keys {
				hdr.WriteString(k)
				hdr.WriteString(": ")
				hdr.WriteString(extra[k])
				hdr.WriteString("\r\n")
			}
			args = append(args, "-headers", hdr.String())
		}
	}
	return args
}

func (a *App) localSourceOptions(sess *transcodeSession) (sourcePath string, inputFormat string, protocolWhitelist string, inputOptions []string, err error) {
	sourcePath = sess.SourcePath
	if strings.HasPrefix(sourcePath, "http://") || strings.HasPrefix(sourcePath, "https://") {
		inputOptions = strmFFmpegInputOptions(sourcePath, nil)
	} else if strings.EqualFold(filepath.Ext(sourcePath), ".strm") {
		source, ok := parseStrmFile(sourcePath)
		if !ok {
			ref := refMap("player.session.strmUnusable", map[string]any{"reason": source.reason})
			sess.setErrorRef(ref)
			return "", "", "", nil, newSessionStartError(ref)
		}
		if source.remote != "" {
			sourcePath = source.remote
			inputOptions = strmFFmpegInputOptions(source.remote, source.headers)
		} else {
			sourcePath = source.local
		}
	} else if sess.ConcatList != nil {
		sourcePath = filepath.Join(sess.Dir, concatListName)
		inputFormat = "concat"
		if strings.Contains(*sess.ConcatList, "'subfile,") || strings.Contains(*sess.ConcatList, "'concat:subfile,") {
			protocolWhitelist = "file,subfile,concat"
		}
	}
	return sourcePath, inputFormat, protocolWhitelist, inputOptions, nil
}

func (a *App) spawnLocal(ctx context.Context, sess *transcodeSession, startNumber *int) error {
	sourcePath, inputFormat, protocolWhitelist, inputOptions, err := a.localSourceOptions(sess)
	if err != nil {
		return err
	}
	seekPad := 0.5
	if sess.plan != nil && sess.plan.hasSegmentPlan() && startNumber != nil {
		seekPad = sess.plan.seekPad(*startNumber)
	}
	argv := buildHLSCommand(sess.plan, hlsCommandOptions{
		SourcePath: sourcePath, SessionDir: sess.Dir, StartMs: sess.StartMs,
		HWBackend: sess.HWBackend, StartNumber: startNumber,
		InputFormat: inputFormat, ProtocolWhitelist: protocolWhitelist,
		InputOptions: inputOptions, SeekPadS: seekPad,
	})
	if len(argv) == 0 {
		return newSessionStartText("empty ffmpeg command")
	}
	cmd := procgroup.Command(argv[0], argv[1:]...)
	cmd.Stdout = io.Discard
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		ref := refMap("errors.playback.processStart", map[string]any{"reason": err.Error()})
		sess.setErrorText(err.Error())
		return newSessionStartError(ref)
	}
	done := make(chan struct{})
	stderrDone := make(chan struct{})
	sess.mu.Lock()
	sess.Process = cmd
	sess.ProcessDone = done
	sess.ProcessExited = false
	sess.StderrDone = stderrDone
	sess.PauseReasons = map[string]bool{}
	sess.mu.Unlock()
	sess.markEvent("spawn", map[string]any{"seg": sess.HeadSeg})
	startProcessWaiter(sess, cmd, done)
	go a.drainLocalStderr(sess, stderrPipe, done, stderrDone)
	sess.touch()
	if err := a.waitForLocalPlaylist(ctx, sess); err != nil {
		return err
	}
	sess.setState("ready")
	sess.touch()
	return nil
}

func (a *App) drainLocalStderr(sess *transcodeSession, pipe io.ReadCloser, done chan struct{}, stderrDone chan struct{}) {
	defer close(stderrDone)
	scanner := bufio.NewScanner(pipe)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	own := []string{}
	for scanner.Scan() {
		line := strings.TrimRight(scanner.Text(), "\r")
		if line == "" {
			continue
		}
		own = append(own, line)
		if len(own) > 40 {
			own = own[len(own)-40:]
		}
		sess.mu.Lock()
		sess.StderrTail = append(sess.StderrTail, line)
		if len(sess.StderrTail) > 40 {
			sess.StderrTail = sess.StderrTail[len(sess.StderrTail)-40:]
		}
		sess.mu.Unlock()
	}
	<-done
	_ = own
}

// waitProcessStarted launches the waiter goroutine that records process exit.
func startProcessWaiter(sess *transcodeSession, cmd *exec.Cmd, done chan struct{}) {
	go func() {
		err := procgroup.Wait(cmd)
		code := 0
		if err != nil {
			if exitErr, ok := err.(*exec.ExitError); ok {
				code = exitErr.ExitCode()
				if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
					code = -int(ws.Signal())
				}
			} else {
				code = 1
			}
		}
		sess.mu.Lock()
		sess.ProcessExited = true
		sess.ProcessCode = code
		sess.mu.Unlock()
		close(done)
	}()
}

func (a *App) waitForLocalPlaylist(ctx context.Context, sess *transcodeSession) error {
	vod := sess.plan != nil && sess.plan.hasSegmentPlan()
	timeout := playlistWaitTimeout
	if vod {
		timeout = vodFastFailWindow
	}
	deadline := time.Now().Add(timeout)
	playlist := sess.planPlaylistPath()
	for time.Now().Before(deadline) {
		if _, err := os.Stat(playlist); err == nil {
			return nil
		}
		sess.mu.Lock()
		exited := sess.ProcessExited
		code := sess.ProcessCode
		tail := strings.Join(sess.StderrTail, " / ")
		sess.mu.Unlock()
		if exited {
			var ref map[string]any
			if strings.TrimSpace(tail) != "" {
				sess.setErrorText(tail)
			} else {
				ref = refMap("player.session.processExit", map[string]any{"code": code})
				sess.setErrorRef(ref)
			}
			reason := any(tail)
			if strings.TrimSpace(tail) == "" {
				reason = ref
			}
			startRef := refMap("errors.playback.processStart", map[string]any{"reason": reason})
			return newSessionStartError(startRef)
		}
		select {
		case <-ctx.Done():
			return newSessionStartText("request cancelled")
		case <-time.After(segmentPollInterval):
		}
	}
	if vod {
		return nil
	}
	ref := refMap("player.session.playlistTimeout", nil)
	sess.setErrorRef(ref)
	return newSessionStartError(ref)
}

func remoteSpeedProfile(sess *transcodeSession) string {
	if sess.plan == nil || !sess.plan.hasSegmentPlan() {
		return ""
	}
	p := sess.plan
	burn := ""
	if p.BurnSubtitle != nil {
		burn = *p.BurnSubtitle
	}
	return fmt.Sprintf("%d|%s|%d|%d|%t|%s|%s|%s|%s|%t|%s|%s",
		sess.FileID, p.SourceVideoCodec, p.derefBitDepth(), p.derefHeight(), p.ToneMap, burn,
		p.SourceColor, p.VideoCodec, p.VideoAction, p.BitrateCapBps != nil, p.DolbyVision, p.Container)
}

func (p *sessionPlan) derefBitDepth() int {
	if p.SourceBitDepth == nil {
		return 0
	}
	return *p.SourceBitDepth
}

func (p *sessionPlan) derefHeight() int {
	if p.Height == nil {
		return 0
	}
	return *p.Height
}

func (a *App) spawnRemote(ctx context.Context, sess *transcodeSession, baseOverride string) error {
	jobID := newJobID()
	sess.mu.Lock()
	sess.RemoteJobID = jobID
	sess.mu.Unlock()
	return a.dispatchRemoteJob(ctx, sess, jobID, baseOverride, startNumberForPlan(sess), false)
}

func (a *App) dispatchRemoteJob(ctx context.Context, sess *transcodeSession, jobID, baseOverride string, startNumber *int, seek bool) error {
	registry := a.workers
	attempt := jobID
	sess.mu.Lock()
	hwBackend := sess.HWBackend
	headSeg := sess.HeadSeg
	fileID := sess.FileID
	startMs := sess.StartMs
	displayName := sess.DisplayName
	disc := sess.ConcatList != nil
	sess.mu.Unlock()
	if registry == nil || hwBackend == "" {
		return newSessionStartError(refMap("errors.playback.remoteBackendMissing", nil))
	}
	profile := remoteSpeedProfile(sess)
	conn, uerr := registry.reserve(jobID, hwBackend, segmentTypeForPlan(sess.plan), &attempt, disc, false, profile)
	if uerr != nil {
		segr := uerr.refMap()
		sess.setErrorRef(segr)
		if seek {
			reason := sourceRenderRef(segr)
			return newSessionStartError(refMap("errors.playback.remoteSeekUnavailable", map[string]any{"reason": reason}))
		}
		return newSessionStartError(refMap("errors.playback.remoteUnavailable", map[string]any{"reason": segr}))
	}
	progressive := conn.Caps.ProgressiveSegments && sess.plan != nil && sess.plan.hasSegmentPlan() && segmentTypeForPlan(sess.plan) == "fmp4"
	sess.mu.Lock()
	sess.Progressive = progressive
	sess.mu.Unlock()

	base := normalizeRemoteBaseURL(baseOverride)
	if base == "" {
		base = strings.TrimRight(conn.ObservedBaseURL, "/")
	}
	if base == "" {
		registry.releaseJob(jobID)
		return newSessionStartError(refMap("errors.playback.remoteAddress", nil))
	}
	sourceToken, err := a.issueRemoteGrant(ctx, sess.ID, fileID, "source", nil, 0)
	if err != nil {
		registry.releaseJob(jobID)
		return newSessionStartText(err.Error())
	}
	artifactToken, err := a.issueRemoteGrant(ctx, sess.ID, fileID, "artifact", &jobID, 0)
	if err != nil {
		registry.releaseJob(jobID)
		return newSessionStartText(err.Error())
	}
	endpoint := base + "/api/v1/transcode-worker/sessions/" + sess.ID
	sourceName := "source"
	if disc {
		sourceName = "source.ffconcat"
	}
	sourceURL := endpoint + "/" + sourceName + "?token=" + url.QueryEscape(sourceToken)
	artifactBase := endpoint + "/artifacts"
	tokenSuffix := "?token=" + url.QueryEscape(artifactToken)
	posterURL := endpoint + "/poster?token=" + url.QueryEscape(sourceToken)
	sess.mu.Lock()
	sess.RemoteSrcURL = sourceURL
	sess.RemoteArtBase = artifactBase
	sess.RemoteArtSuf = tokenSuffix
	sess.mu.Unlock()

	inputFormat := ""
	if disc {
		inputFormat = "concat"
	}
	seekPad := 0.5
	if sess.plan != nil && sess.plan.hasSegmentPlan() && startNumber != nil {
		seekPad = sess.plan.seekPad(*startNumber)
	}
	argv := buildHLSCommand(sess.plan, hlsCommandOptions{
		SourcePath: sourceURL, SessionDir: sess.Dir, StartMs: startMs,
		HWBackend: hwBackend, StartNumber: startNumber,
		OutputBaseURL: artifactBase, OutputURLSuffix: tokenSuffix,
		InputFormat: inputFormat, Caps: videoCapsFromWorker(&conn.Caps),
		Progressive: progressive, SeekPadS: seekPad,
	})
	registry.createJobWaiter(jobID)
	defer registry.removeJobWaiter(jobID)
	short := jobID
	if len(short) > 6 {
		short = short[len(short)-6:]
	}
	sess.markEvent("dispatch", map[string]any{"seg": hopIndex(startNumber, headSeg), "job": short, "prog": progressive})
	payload := map[string]any{
		"file_id":      fileID,
		"attempt_id":   jobID,
		"start_ms":     startMs,
		"ffmpeg_args":  append([]string(nil), argv[1:]...),
		"display_name": displayName,
		"poster_url":   posterURL,
	}
	if progressive {
		payload["segment_seconds"] = segmentSecondsConst
		payload["start_segment"] = hopIndex(startNumber, headSeg)
	}
	if err := registry.startJob(conn, jobID, payload); err != nil {
		var ue *remoteUnavailableError
		if errors.As(err, &ue) {
			ref := ue.refMap()
			sess.setErrorRef(ref)
			if seek {
				return newSessionStartError(refMap("errors.playback.remoteSeekUnavailable", map[string]any{"reason": ref}))
			}
			return newSessionStartError(refMap("errors.playback.remoteUnavailable", map[string]any{"reason": ref}))
		}
		return newSessionStartError(refMap("errors.playback.remoteUnavailable", map[string]any{"reason": err.Error()}))
	}
	sess.mu.Lock()
	sess.RemoteWorkerID = conn.WorkerID
	sess.mu.Unlock()
	event, err := registry.waitJobEvent(ctx, jobID, acceptWaitTimeout)
	if err != nil {
		var ue *remoteUnavailableError
		if errors.As(err, &ue) {
			ref := ue.refMap()
			sess.setErrorRef(ref)
			if seek {
				return newSessionStartError(refMap("errors.playback.remoteSeekUnavailable", map[string]any{"reason": ref}))
			}
			return newSessionStartError(refMap("errors.playback.remoteUnavailable", map[string]any{"reason": ref}))
		}
		if seek {
			sess.mu.Lock()
			sess.State = "failed"
			sess.mu.Unlock()
			sess.setErrorText(err.Error())
			return newSessionStartError(refMap("errors.playback.remoteSeekStart", map[string]any{"reason": err.Error()}))
		}
		sess.setErrorText(err.Error())
		return newSessionStartText(err.Error())
	}
	if typ, _ := event["type"].(string); typ != "job.accepted" {
		var ref map[string]any
		if er, ok := event["error_ref"].(map[string]any); ok && len(er) > 0 {
			ref = er
		} else if text, _ := event["error"].(string); strings.TrimSpace(text) != "" {
			if seek {
				sess.mu.Lock()
				sess.State = "failed"
				sess.mu.Unlock()
			}
			sess.setErrorText(strings.TrimSpace(text))
			return newSessionStartText(strings.TrimSpace(text))
		} else {
			key := "player.session.remoteRejected"
			if seek {
				key = "player.session.remoteSeekRejected"
			}
			ref = refMap(key, nil)
		}
		if seek {
			sess.markFailed(ref)
		}
		return newSessionStartError(ref)
	}
	sess.markEvent("accepted", map[string]any{"job": short})
	if sess.plan == nil || !sess.plan.hasSegmentPlan() {
		if err := a.waitForRemotePlaylist(ctx, sess, jobID); err != nil {
			return err
		}
	}
	sess.setState("ready")
	sess.touch()
	return nil
}

func hopIndex(startNumber *int, head int) int {
	if startNumber != nil {
		return *startNumber
	}
	return head
}

func (a *App) waitForRemotePlaylist(ctx context.Context, sess *transcodeSession, jobID string) error {
	deadline := time.Now().Add(playlistWaitTimeout)
	playlist := filepath.Join(sess.Dir, indexPlaylistName)
	for time.Now().Before(deadline) {
		if sess.getState() == "stopped" {
			ref := refMap("errors.playback.remoteEnded", nil)
			return newSessionStartError(ref)
		}
		if _, err := os.Stat(playlist); err == nil {
			return nil
		}
		if a.workers != nil {
			if state := a.workers.jobState(jobID); state != nil {
				if typ, _ := state["type"].(string); typ == "job.failed" || typ == "job.finished" {
					ref := remoteJobFailureMessage(state)
					sess.setErrorRef(ref)
					return newSessionStartError(ref)
				}
			}
			sess.mu.Lock()
			workerID := sess.RemoteWorkerID
			sess.mu.Unlock()
			if !a.workers.workerOnline(workerID) {
				ref := refMap("player.session.remoteDisconnected", nil)
				sess.setErrorRef(ref)
				return newSessionStartError(ref)
			}
		}
		select {
		case <-ctx.Done():
			return newSessionStartText("request cancelled")
		case <-time.After(segmentPollInterval):
		}
	}
	ref := refMap("player.session.remotePlaylistTimeout", nil)
	sess.setErrorRef(ref)
	return newSessionStartError(ref)
}

func remoteJobFailureMessage(jobState map[string]any) map[string]any {
	workerText := ""
	if s, ok := jobState["error"].(string); ok && strings.TrimSpace(s) != "" {
		workerText = strings.TrimSpace(s)
	}
	parts := []any{}
	if er, ok := jobState["error_ref"].(map[string]any); ok && len(er) > 0 {
		parts = append(parts, er)
	} else if workerText != "" {
		parts = append(parts, workerText)
	} else {
		parts = append(parts, refMap("player.session.remoteNoSegment", nil))
	}
	if code, ok := strictIntValue(jobState["exit_code"]); ok && !strings.Contains(workerText, "退出码") {
		parts = append(parts, refMap("player.session.exitCode", map[string]any{"code": code}))
	}
	if tail, ok := jobState["stderr_tail"].(string); ok && strings.TrimSpace(tail) != "" {
		trimmed := strings.TrimSpace(tail)
		if utf8.RuneCountInString(trimmed) > 1000 {
			r := []rune(trimmed)
			trimmed = string(r[len(r)-1000:])
		}
		parts = append(parts, refMap("player.session.stderr", map[string]any{"tail": trimmed}))
	}
	return refMap("player.session.failure", map[string]any{
		"detail": map[string]any{"message_list": parts, "separator_key": "common.list.issueSeparator"},
	})
}

// --- session lifecycle ---

func (a *App) removeSessionFromMap(sessionID string) *transcodeSession {
	a.sessionMu.Lock()
	defer a.sessionMu.Unlock()
	sess := a.sessions[sessionID]
	delete(a.sessions, sessionID)
	return sess
}

func (a *App) stopAllSessions() {
	a.sessionMu.Lock()
	sessions := make([]*transcodeSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		sessions = append(sessions, s)
	}
	a.sessions = map[string]*transcodeSession{}
	a.sessionMu.Unlock()
	for _, sess := range sessions {
		_ = a.stopSessionInternal(sess, false)
	}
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
	if err := a.stopSessionInternal(sess, true); err != nil {
		return true
	}
	return true
}

func (a *App) stopSessionInternal(sess *transcodeSession, graceful bool) error {
	sess.setState("stopped")
	sess.restartMu.Lock()
	sess.setState("stopped")
	err := a.terminateSession(sess, graceful)
	sess.restartMu.Unlock()
	sess.partialsMu.Lock()
	partials := make([]*partialSegment, 0, len(sess.Partials))
	for _, p := range sess.Partials {
		partials = append(partials, p)
	}
	sess.Partials = map[int]*partialSegment{}
	sess.partialsMu.Unlock()
	for _, p := range partials {
		p.mu.Lock()
		p.failed = true
		p.mu.Unlock()
		p.notify()
	}
	if sess.Dir != "" {
		sess.mu.Lock()
		keep := sess.Cache && sess.Error == "" && sess.manifest != nil && !sess.Placeholder
		sess.mu.Unlock()
		if keep {
			a.saveSessionManifest(sess)
		} else {
			_ = os.RemoveAll(sess.Dir)
		}
	}
	return err
}

func (a *App) terminateSession(sess *transcodeSession, graceful bool) error {
	sess.mu.Lock()
	remote := sess.Remote
	jobID := sess.RemoteJobID
	proc := sess.Process
	exited := sess.ProcessExited
	sess.mu.Unlock()
	if remote {
		if jobID != "" && a.workers != nil {
			a.releaseSessionPause(sess)
			a.workers.cancel(jobID, false)
			a.workers.removeJob(jobID)
		}
		sess.mu.Lock()
		sess.RemoteWorkerID = ""
		sess.RemoteJobID = ""
		sess.mu.Unlock()
		return nil
	}
	if proc == nil || proc.Process == nil || exited {
		return nil
	}
	a.releaseSessionPause(sess)
	sess.mu.Lock()
	sess.TerminatingID = proc.Process.Pid
	done := sess.ProcessDone
	sess.mu.Unlock()
	pid := proc.Process.Pid
	first := syscall.SIGTERM
	waitDur := 3 * time.Second
	if !graceful {
		first = syscall.SIGKILL
		waitDur = 2 * time.Second
	}
	_ = procgroup.SignalGroup(pid, first)
	select {
	case <-done:
		return nil
	case <-time.After(waitDur):
	}
	_ = procgroup.SignalGroup(pid, syscall.SIGKILL)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
	}
	return nil
}

func (a *App) stopForFile(fileID int64, memberID int64) int {
	a.sessionMu.Lock()
	sessions := make([]*transcodeSession, 0)
	for id, s := range a.sessions {
		if s.FileID == fileID && s.MemberID == memberID {
			sessions = append(sessions, s)
			delete(a.sessions, id)
		}
	}
	a.sessionMu.Unlock()
	for _, s := range sessions {
		_ = a.stopSessionInternal(s, true)
	}
	return len(sessions)
}

func (a *App) stopStaleForDevice(deviceID string, keepFileID int64) int {
	if deviceID == "" {
		return 0
	}
	a.sessionMu.Lock()
	sessions := make([]*transcodeSession, 0)
	for id, s := range a.sessions {
		if s.DeviceID == deviceID && s.FileID != keepFileID {
			sessions = append(sessions, s)
			delete(a.sessions, id)
		}
	}
	a.sessionMu.Unlock()
	for _, s := range sessions {
		_ = a.stopSessionInternal(s, true)
	}
	return len(sessions)
}

func (a *App) noteStreamDisconnect(sessionID string) {
	sess := a.getSessionAny(sessionID)
	if sess == nil {
		return
	}
	now := time.Now()
	sess.mu.Lock()
	sess.LastDisconnectAt = &now
	sess.mu.Unlock()
}

func (a *App) registerPlaySession(playSessionID, sessionID string) {
	if playSessionID == "" || sessionID == "" {
		return
	}
	playSessionID = strings.ToLower(playSessionID)
	a.playSessionsMu.Lock()
	if a.playSessions == nil {
		a.playSessions = map[string]string{}
	}
	a.playSessions[playSessionID] = sessionID
	a.playSessionsMu.Unlock()
}

func (a *App) takePlaySession(playSessionID string) string {
	if playSessionID == "" {
		return ""
	}
	playSessionID = strings.ToLower(playSessionID)
	a.playSessionsMu.Lock()
	defer a.playSessionsMu.Unlock()
	sid := a.playSessions[playSessionID]
	delete(a.playSessions, playSessionID)
	return sid
}

func (a *App) touchForDevice(deviceID string) {
	if deviceID == "" {
		return
	}
	a.sessionMu.Lock()
	sessions := make([]*transcodeSession, 0)
	for _, s := range a.sessions {
		if s.DeviceID == deviceID {
			sessions = append(sessions, s)
		}
	}
	a.sessionMu.Unlock()
	for _, s := range sessions {
		s.touch()
	}
}

func (a *App) stopForDevice(deviceID, reason string) int {
	if deviceID == "" {
		return 0
	}
	a.sessionMu.Lock()
	sessions := make([]*transcodeSession, 0)
	for id, s := range a.sessions {
		if s.DeviceID == deviceID {
			sessions = append(sessions, s)
			delete(a.sessions, id)
		}
	}
	a.sessionMu.Unlock()
	for _, s := range sessions {
		_ = a.stopSessionInternal(s, true)
	}
	return len(sessions)
}

func (a *App) stopSessionInternalByID(sessionID, reason string) bool {
	sess := a.removeSessionFromMap(sessionID)
	if sess == nil {
		return false
	}
	_ = a.stopSessionInternal(sess, true)
	return true
}

func (a *App) reapSessions() int {
	a.enforceDiskWatermark()
	now := time.Now()
	a.sessionMu.Lock()
	var stale []*transcodeSession
	for id, s := range a.sessions {
		s.mu.Lock()
		idle := now.Sub(s.LastPing)
		disc := s.LastDisconnectAt
		s.mu.Unlock()
		if idle > sessionIdleTimeout {
			stale = append(stale, s)
			delete(a.sessions, id)
		} else if disc != nil && now.Sub(*disc) > streamDisconnectReap {
			stale = append(stale, s)
			delete(a.sessions, id)
		}
	}
	a.sessionMu.Unlock()
	for _, s := range stale {
		_ = a.stopSessionInternal(s, false)
	}
	return len(stale)
}

func (a *App) sessionReaperLoop() {
	defer a.bgWG.Done()
	ticker := time.NewTicker(sessionReapInterval)
	defer ticker.Stop()
	for {
		select {
		case <-a.reaperStop:
			return
		case <-ticker.C:
			_ = a.reapSessions()
			a.throttleSessions()
		}
	}
}

func (a *App) throttleSessions() {
	for _, s := range a.activeSessionsSnapshot() {
		a.throttleSession(s)
	}
}

func (a *App) throttleSession(sess *transcodeSession) {
	state := sess.getState()
	if state != "spawning" && state != "ready" {
		return
	}
	if !a.hasLiveWriter(sess) {
		return
	}
	lead := a.leadSeconds(sess)
	if lead == nil {
		return
	}
	if *lead >= leadHighSeconds && !a.sessionHasPause(sess, pauseLead) {
		a.pauseSession(sess, pauseLead)
	} else if *lead <= leadLowSeconds && a.sessionHasPause(sess, pauseLead) {
		a.resumeSession(sess, pauseLead)
	}
}

func (a *App) hasLiveWriter(sess *transcodeSession) bool {
	sess.mu.Lock()
	remote := sess.Remote
	jobID := sess.RemoteJobID
	proc := sess.Process
	exited := sess.ProcessExited
	sess.mu.Unlock()
	if remote {
		if jobID == "" {
			return false
		}
		if a.workers == nil {
			return false
		}
		state := a.workers.jobState(jobID)
		if state == nil {
			return true
		}
		typ, _ := state["type"].(string)
		return typ != "job.failed" && typ != "job.finished"
	}
	return proc != nil && !exited
}

func (a *App) leadSeconds(sess *transcodeSession) *float64 {
	if sess.plan == nil || !sess.plan.hasSegmentPlan() {
		return nil
	}
	produced := a.highestProduced(sess)
	sess.mu.Lock()
	head := sess.HeadSeg
	req := sess.lastRequested
	sess.mu.Unlock()
	if produced < head {
		zero := 0.0
		return &zero
	}
	playhead := head
	if req != nil && *req >= head {
		playhead = *req
	}
	plan := sess.plan
	end := plan.DurationSeconds
	if produced+1 < plan.count() {
		end = plan.Boundaries[produced+1]
	}
	pi := playhead
	if pi >= plan.count() {
		pi = plan.count() - 1
	}
	if pi < 0 {
		pi = 0
	}
	lead := end - plan.Boundaries[pi]
	if lead < 0 {
		lead = 0
	}
	return &lead
}

func (a *App) sessionHasPause(sess *transcodeSession, reason string) bool {
	sess.mu.Lock()
	defer sess.mu.Unlock()
	return sess.PauseReasons[reason]
}

func (a *App) pauseSession(sess *transcodeSession, reason string) bool {
	sess.mu.Lock()
	if sess.PauseReasons == nil {
		sess.PauseReasons = map[string]bool{}
	}
	if sess.PauseReasons[reason] {
		sess.mu.Unlock()
		return true
	}
	if len(sess.PauseReasons) > 0 {
		sess.PauseReasons[reason] = true
		sess.mu.Unlock()
		return true
	}
	remote := sess.Remote
	jobID := sess.RemoteJobID
	proc := sess.Process
	exited := sess.ProcessExited
	sess.mu.Unlock()
	ok := false
	if remote {
		if jobID != "" && a.workers != nil {
			ok = a.workers.pause(jobID)
		}
	} else if proc != nil && proc.Process != nil && !exited {
		ok = procgroup.SignalGroup(proc.Process.Pid, syscall.SIGSTOP) == nil
	}
	if ok {
		sess.mu.Lock()
		sess.PauseReasons[reason] = true
		sess.mu.Unlock()
	}
	return ok
}

func (a *App) resumeSession(sess *transcodeSession, reason string) bool {
	sess.mu.Lock()
	if !sess.PauseReasons[reason] {
		sess.mu.Unlock()
		return true
	}
	delete(sess.PauseReasons, reason)
	if len(sess.PauseReasons) > 0 {
		sess.mu.Unlock()
		return true
	}
	remote := sess.Remote
	jobID := sess.RemoteJobID
	proc := sess.Process
	exited := sess.ProcessExited
	sess.mu.Unlock()
	if remote {
		if jobID != "" && a.workers != nil {
			return a.workers.resume(jobID)
		}
		return false
	}
	if proc != nil && proc.Process != nil && !exited {
		return procgroup.SignalGroup(proc.Process.Pid, syscall.SIGCONT) == nil
	}
	return true
}

func (a *App) releaseSessionPause(sess *transcodeSession) {
	sess.mu.Lock()
	if len(sess.PauseReasons) == 0 {
		sess.mu.Unlock()
		return
	}
	sess.PauseReasons = map[string]bool{}
	remote := sess.Remote
	jobID := sess.RemoteJobID
	proc := sess.Process
	exited := sess.ProcessExited
	sess.mu.Unlock()
	if remote {
		if jobID != "" && a.workers != nil {
			a.workers.resume(jobID)
		}
		return
	}
	if proc != nil && proc.Process != nil && !exited {
		_ = procgroup.SignalGroup(proc.Process.Pid, syscall.SIGCONT)
	}
}

func (a *App) enforceDiskWatermark() {
	writing := []*transcodeSession{}
	for _, s := range a.activeSessionsSnapshot() {
		if a.hasLiveWriter(s) {
			writing = append(writing, s)
		}
	}
	if len(writing) == 0 {
		return
	}
	free, err := diskFreeBytes(a.Cfg.TranscodeDir)
	if err != nil {
		return
	}
	if free < sessionMinFreeBytes {
		for _, s := range writing {
			if !a.sessionHasPause(s, pauseDisk) {
				a.pauseSession(s, pauseDisk)
			}
		}
	} else if free >= sessionResumeFreeBytes {
		for _, s := range writing {
			if a.sessionHasPause(s, pauseDisk) {
				a.resumeSession(s, pauseDisk)
			}
		}
	}
}

// --- VOD segment supply ---

type segmentWaitResult struct {
	path    string
	partial *partialSegment
}

func (p *sessionPlan) segmentName(index int) string {
	return fmt.Sprintf(p.segmentPattern(), index)
}

func (a *App) ensureSegment(ctx context.Context, sess *transcodeSession, index int, allowPartial bool) (*segmentWaitResult, string) {
	plan := sess.plan
	if plan == nil || !plan.hasSegmentPlan() || index < 0 || index >= plan.count() {
		return nil, "errors.playback.segmentPending"
	}
	waitedFrom := time.Now()
	deadline := waitedFrom.Add(segmentWaitTimeout)
	target := filepath.Join(sess.Dir, plan.segmentName(index))
	sess.mu.Lock()
	headBefore := sess.HeadSeg
	generation := sess.RestartGeneration
	sess.PendingSegments[index]++
	if _, ok := sess.PendingSince[index]; !ok {
		sess.PendingSince[index] = waitedFrom
	}
	sess.RecentRequests = append(sess.RecentRequests, recentRequest{Index: index, Arrived: waitedFrom})
	if len(sess.RecentRequests) > recentRequestsKeep {
		sess.RecentRequests = sess.RecentRequests[len(sess.RecentRequests)-recentRequestsKeep:]
	}
	sess.lastRequested = &index
	nowMs := time.Now().UnixMilli()
	sess.lastRequestedAtMs = &nowMs
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		if sess.PendingSegments[index] <= 1 {
			delete(sess.PendingSegments, index)
			delete(sess.PendingSince, index)
		} else {
			sess.PendingSegments[index]--
		}
		sess.mu.Unlock()
	}()
	sess.markEvent("req", map[string]any{"seg": index})
	a.throttleSession(sess)
	result, served := a.awaitSegment(ctx, sess, index, target, waitedFrom, deadline, generation, allowPartial)
	waitMs := int(time.Since(waitedFrom).Milliseconds())
	sess.mu.Lock()
	sess.lastWaitMs = &waitMs
	if result != nil {
		status := 200
		sess.lastStatus = &status
		sess.lastServed = &index
		servedAt := time.Now().UnixMilli()
		sess.lastServedAtMs = &servedAt
	} else {
		status := 404
		sess.lastStatus = &status
	}
	sess.mu.Unlock()
	if ctx.Err() != nil && result == nil {
		sess.markEvent("gone", map[string]any{"seg": index, "wait": waitMs})
		return nil, "errors.playback.clientDisconnected"
	}
	if result != nil {
		partialFlag := false
		if result.partial != nil {
			partialFlag = true
		}
		sess.markEvent("served", map[string]any{"seg": index, "wait": waitMs, "partial": partialFlag})
		if served && headBefore != sess.HeadSeg {
			_ = headBefore
		}
		return result, ""
	}
	sess.markEvent("miss", map[string]any{"seg": index, "wait": waitMs})
	return nil, "errors.playback.segmentPending"
}

func (a *App) awaitSegment(ctx context.Context, sess *transcodeSession, index int, target string, waitedFrom, deadline time.Time, generation int, allowPartial bool) (*segmentWaitResult, bool) {
	for time.Now().Before(deadline) {
		changed := sess.waitChanged()
		if sess.getState() == "stopped" {
			return nil, false
		}
		sess.mu.Lock()
		gen := sess.RestartGeneration
		restartTarget := sess.RestartTarget
		placeholder := sess.Placeholder
		remote := sess.Remote
		restarting := sess.RemoteRestart
		jobID := sess.RemoteJobID
		workerID := sess.RemoteWorkerID
		unreachable := sess.UnreachableSegments[index]
		sess.mu.Unlock()
		if gen != generation {
			if a.segmentReady(sess, index) {
				return &segmentWaitResult{path: target}, true
			}
			if restartTarget != index {
				return nil, false
			}
			generation = gen
		}
		if a.segmentReady(sess, index) {
			return &segmentWaitResult{path: target}, true
		}
		if allowPartial {
			if p := a.streamablePartial(sess, index); p != nil {
				return &segmentWaitResult{partial: p}, true
			}
		}
		if unreachable {
			return nil, false
		}
		if placeholder {
			if err := materializeSessionSegment(sess, filepath.Base(target)); err != nil {
				return nil, false
			}
			return &segmentWaitResult{path: target}, true
		}
		if remote && !restarting && jobID != "" && a.workers != nil {
			state := a.workers.jobState(jobID)
			typ := ""
			if state != nil {
				typ, _ = state["type"].(string)
			}
			if typ == "job.failed" {
				sess.markFailed(remoteJobFailureMessage(state))
				return nil, false
			}
			if typ != "job.finished" && !a.workers.workerOnline(workerID) {
				sess.markFailed(refMap("player.session.remoteDisconnected", nil))
				return nil, false
			}
		}
		if err := a.maybeRestartFor(ctx, sess); err != nil {
			return nil, false
		}
		if sess.getState() == "failed" {
			return nil, false
		}
		select {
		case <-changed:
		case <-time.After(segmentPollInterval):
		case <-ctx.Done():
			return nil, false
		}
	}
	return nil, false
}

func (a *App) streamablePartial(sess *transcodeSession, index int) *partialSegment {
	sess.partialsMu.Lock()
	p := sess.Partials[index]
	sess.partialsMu.Unlock()
	if p == nil {
		return nil
	}
	sess.mu.Lock()
	job := sess.RemoteJobID
	sess.mu.Unlock()
	p.mu.Lock()
	ok := !p.failed && !p.Done && p.Size > 0 && p.Job == job
	p.mu.Unlock()
	if !ok {
		return nil
	}
	return p
}

func (a *App) segmentReady(sess *transcodeSession, index int) bool {
	if sess.plan == nil || !sess.plan.hasSegmentPlan() {
		return false
	}
	target := filepath.Join(sess.Dir, sess.plan.segmentName(index))
	info, err := os.Stat(target)
	if err != nil || info.IsDir() {
		return false
	}
	sess.mu.Lock()
	remote := sess.Remote
	placeholder := sess.Placeholder
	exited := sess.ProcessExited
	proc := sess.Process
	sess.mu.Unlock()
	if placeholder {
		return info.Size() > 0
	}
	if remote {
		if info.Size() <= 0 {
			return false
		}
		sess.mu.Lock()
		sess.CompletedSegments[index] = true
		sess.mu.Unlock()
		return true
	}
	a.syncCompleted(sess)
	sess.mu.Lock()
	done := sess.CompletedSegments[index]
	processExited := proc != nil && (exited || sess.ProcessExited)
	sess.mu.Unlock()
	if done {
		return true
	}
	return processExited
}

func (a *App) syncCompleted(sess *transcodeSession) {
	sess.mu.Lock()
	remote := sess.Remote
	dir := sess.Dir
	sess.mu.Unlock()
	if remote {
		info, err := os.Stat(dir)
		if err != nil {
			return
		}
		mtime := info.ModTime().UnixNano()
		sess.mu.Lock()
		if mtime == sess.remoteDirMtime {
			sess.mu.Unlock()
			return
		}
		sess.remoteDirMtime = mtime
		sess.mu.Unlock()
		entries, err := os.ReadDir(dir)
		if err != nil {
			return
		}
		sess.mu.Lock()
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			idx := segmentIndexFromName(e.Name())
			if idx == nil {
				continue
			}
			if info, err := e.Info(); err == nil && info.Size() > 0 {
				sess.CompletedSegments[*idx] = true
			}
		}
		sess.mu.Unlock()
		return
	}
	playlist := sess.planPlaylistPath()
	info, err := os.Stat(playlist)
	if err != nil {
		return
	}
	sigMtime := info.ModTime().UnixNano()
	sigSize := info.Size()
	sess.mu.Lock()
	if sigMtime == sess.playlistSigMtime && sigSize == sess.playlistSigSize {
		sess.mu.Unlock()
		return
	}
	sess.playlistSigMtime = sigMtime
	sess.playlistSigSize = sigSize
	sess.mu.Unlock()
	raw, err := os.ReadFile(playlist)
	if err != nil {
		return
	}
	sess.mu.Lock()
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if i := strings.IndexAny(line, "?#"); i >= 0 {
			line = line[:i]
		}
		if i := strings.LastIndex(line, "/"); i >= 0 {
			line = line[i+1:]
		}
		if idx := segmentIndexFromName(line); idx != nil {
			sess.CompletedSegments[*idx] = true
		}
	}
	sess.mu.Unlock()
}

func (a *App) highestProduced(sess *transcodeSession) int {
	a.syncCompleted(sess)
	sess.mu.Lock()
	defer sess.mu.Unlock()
	produced := sess.HeadSeg - 1
	for sess.CompletedSegments[produced+1] {
		produced++
	}
	return produced
}

func (a *App) maybeRestartFor(ctx context.Context, sess *transcodeSession) error {
	sess.restartMu.Lock()
	defer sess.restartMu.Unlock()
	if sess.getState() == "stopped" {
		return nil
	}
	if a.sessionHasPause(sess, pauseDisk) {
		return nil
	}
	produced := a.highestProduced(sess)
	now := time.Now()
	sess.mu.Lock()
	head := sess.HeadSeg
	remote := sess.Remote
	waiting := make([]int, 0, len(sess.PendingSegments))
	for i := range sess.PendingSegments {
		if !sess.CompletedSegments[i] && !sess.UnreachableSegments[i] {
			waiting = append(waiting, i)
		}
	}
	sort.Ints(waiting)
	failedUploads := []int{}
	if remote {
		for _, i := range waiting {
			if !sess.RemoteFailedSegments[i] {
				continue
			}
			if sess.RemoteSegmentRetries[i] < maxSegmentRetries {
				failedUploads = append(failedUploads, i)
			} else {
				delete(sess.RemoteFailedSegments, i)
			}
		}
	}
	retryFailed := len(failedUploads) > 0
	var wanted int
	if retryFailed {
		wanted = failedUploads[0]
	} else {
		inCoverage := []int{}
		for _, i := range waiting {
			if i >= head {
				inCoverage = append(inCoverage, i)
			}
		}
		if len(inCoverage) > 0 {
			far := []int{}
			for _, i := range inCoverage {
				if i > produced+restartAheadSegments {
					far = append(far, i)
				}
			}
			if len(far) > 0 && len(waiting) > 0 && far[len(far)-1]-waiting[0] >= largeSeekGapSegments {
				best := far[0]
				bestSince := sess.PendingSince[best]
				for _, i := range far[1:] {
					since := sess.PendingSince[i]
					if since.After(bestSince) {
						best = i
						bestSince = since
					}
				}
				wanted = best
			} else {
				wanted = inCoverage[0]
			}
		} else {
			aged := []int{}
			for _, i := range waiting {
				if behindRequestReadyLocked(sess, i, now) {
					aged = append(aged, i)
				}
			}
			if len(aged) == 0 {
				sess.mu.Unlock()
				return nil
			}
			wanted = aged[0]
		}
	}
	behind := wanted < head
	ahead := wanted > produced+restartAheadSegments
	var writerMissing bool
	if remote {
		sess.mu.Unlock()
		sess.mu.Lock()
		jobID := sess.RemoteJobID
		restarting := sess.RemoteRestart
		finished := false
		if !restarting && jobID != "" && a.workers != nil {
			if st := a.workers.jobState(jobID); st != nil {
				if typ, _ := st["type"].(string); typ == "job.finished" {
					finished = true
				}
			}
		}
		writerMissing = (jobID == "" && !restarting) || finished
	} else {
		proc := sess.Process
		exited := sess.ProcessExited
		writerMissing = proc == nil || exited
	}
	if !retryFailed && !behind && !ahead && (!writerMissing || a.segmentReady(sess, wanted)) {
		sess.mu.Unlock()
		return nil
	}
	index := wanted
	onlyWriterGone := !retryFailed && !behind && !ahead
	if onlyWriterGone && wanted == head {
		sess.EmptyRestarts[wanted]++
		empties := sess.EmptyRestarts[wanted]
		if empties > maxEmptyRestarts {
			sess.UnreachableSegments[wanted] = true
			if !remote && len(sess.CompletedSegments) == 0 {
				tails := strings.Join(uniqueStrings(sess.StderrTail), " / ")
				var detail any = refMap("player.session.noOutput", nil)
				if tails != "" {
					detail = tails
				}
				sess.mu.Unlock()
				sess.markFailed(refMap("player.session.startupExit", map[string]any{"detail": detail}))
				return nil
			}
			sess.mu.Unlock()
			return nil
		}
	}
	if retryFailed {
		sess.RemoteSegmentRetries[index]++
	}
	reason := "seek/追赶"
	if retryFailed {
		reason = "上传失败补片"
	} else if onlyWriterGone {
		if remote {
			reason = "远程任务已结束"
		} else {
			reason = "转码进程已退出"
		}
	}
	sess.RestartGeneration++
	sess.RestartTarget = index
	sess.mu.Unlock()
	sess.markEvent("restart", map[string]any{"seg": index, "why": reason, "head": head, "made": produced})
	if remote {
		return a.restartRemote(ctx, sess, index)
	}
	_ = a.terminateSession(sess, false)
	sess.mu.Lock()
	sess.HeadSeg = index
	sess.StartMs = int64(sess.plan.Boundaries[index] * 1000)
	sess.mu.Unlock()
	sess.setState("spawning")
	sess.clearError()
	_ = os.Remove(filepath.Join(sess.Dir, livePlaylistName))
	if err := a.spawnLocal(ctx, sess, &index); err != nil {
		return err
	}
	return nil
}

func behindRequestReadyLocked(sess *transcodeSession, index int, now time.Time) bool {
	since := sess.PendingSince[index]
	if since.IsZero() {
		since = now
	}
	if now.Sub(since) >= probeGrace {
		return true
	}
	if index == 0 && now.Sub(sess.CreatedAt) < probeWindow {
		return false
	}
	newerElsewhere := false
	for _, req := range sess.RecentRequests {
		if req.Arrived.After(since) && (req.Index < index || req.Index > index+largeSeekGapSegments) {
			newerElsewhere = true
			break
		}
	}
	return !newerElsewhere
}

func uniqueStrings(in []string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, s := range in {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

func (a *App) restartRemote(ctx context.Context, sess *transcodeSession, index int) error {
	registry := a.workers
	sess.mu.Lock()
	sess.RemoteRestart = true
	oldJob := sess.RemoteJobID
	sess.mu.Unlock()
	defer func() {
		sess.mu.Lock()
		sess.RemoteRestart = false
		sess.mu.Unlock()
	}()
	if oldJob != "" && registry != nil {
		a.releaseSessionPause(sess)
		registry.cancel(oldJob, true)
		registry.removeJob(oldJob)
	}
	sess.mu.Lock()
	sess.RemoteWorkerID = ""
	sess.RemoteJobID = ""
	stopped := sess.State == "stopped"
	sess.mu.Unlock()
	if stopped {
		return nil
	}
	sess.mu.Lock()
	sess.HeadSeg = index
	sess.StartMs = int64(sess.plan.Boundaries[index] * 1000)
	delete(sess.RemoteFailedSegments, index)
	sess.State = "spawning"
	sess.mu.Unlock()
	sess.clearError()
	a.syncCompleted(sess)
	_ = os.Remove(filepath.Join(sess.Dir, livePlaylistName))
	jobID := newJobID()
	sess.mu.Lock()
	sess.RemoteJobID = jobID
	sess.mu.Unlock()
	baseURL := ""
	if cfg, cerr := a.loadRemoteTranscodeConfig(ctx); cerr == nil {
		baseURL = cfg.baseURL
	}
	err := a.dispatchRemoteJob(ctx, sess, jobID, baseURL, &index, true)
	if err != nil {
		if registry != nil {
			registry.cancel(jobID, true)
			registry.removeJob(jobID)
		}
		sess.mu.Lock()
		if sess.RemoteJobID == jobID {
			sess.RemoteWorkerID = ""
			sess.RemoteJobID = ""
		}
		sess.State = "failed"
		sess.mu.Unlock()
		var start *sessionStartError
		if errors.As(err, &start) {
			sess.setErrorText(start.text)
			return start
		}
		sess.setErrorText(err.Error())
		return newSessionStartError(refMap("errors.playback.remoteSeekStart", map[string]any{"reason": err.Error()}))
	}
	return nil
}

// --- helpers used by handlers ---

func sessionErrorText(locale string, sess *transcodeSession) string {
	sess.mu.Lock()
	ref := sess.ErrorRef
	text := sess.Error
	sess.mu.Unlock()
	if ref != nil {
		return fmt.Sprint(resolveStoredParam(locale, ref))
	}
	return text
}

func waitForInitFile(ctx context.Context, sess *transcodeSession, target string) bool {
	sess.mu.Lock()
	remote := sess.Remote
	settled := len(sess.CompletedSegments) > 0 || remote
	sess.mu.Unlock()
	deadline := time.Now().Add(15 * time.Second)
	lastSize := int64(-1)
	for time.Now().Before(deadline) {
		state := sess.getState()
		if state == "stopped" || state == "failed" {
			break
		}
		if info, err := os.Stat(target); err == nil {
			size := info.Size()
			if size > 0 && (settled || size == lastSize) {
				return true
			}
			lastSize = size
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(segmentPollInterval):
		}
	}
	if info, err := os.Stat(target); err == nil && info.Size() > 0 {
		return true
	}
	return false
}

func playlistWithTokens(playlist, token string) string {
	if token == "" {
		return playlist
	}
	q := "?token=" + token
	lines := strings.SplitAfter(playlist, "\n")
	var b strings.Builder
	for _, line := range lines {
		stripped := strings.TrimSpace(line)
		if stripped == "" {
			b.WriteString(line)
		} else if strings.HasPrefix(stripped, "#") {
			if strings.HasPrefix(stripped, "#EXT-X-MAP:") {
				if i := strings.Index(line, `URI="`); i >= 0 {
					rest := line[i+len(`URI="`):]
					if j := strings.Index(rest, `"`); j >= 0 {
						uri := rest[:j]
						if !strings.Contains(uri, "token=") {
							line = line[:i+len(`URI="`)] + uri + q + rest[j:]
						}
					}
				}
			}
			b.WriteString(line)
		} else {
			b.WriteString(strings.Replace(line, stripped, stripped+q, 1))
		}
	}
	return b.String()
}

var _ = math.MaxInt
var _ = strconv.Itoa
var _ = json.Marshal
