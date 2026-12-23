package httpapi

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
)

// Jellyfin HLS routes: master.m3u8, main.m3u8, hls1/main/{name}.

const jfHLSQueryPrefix = "hls1/main"

type jfHLSSpec struct {
	Decision     playbackDecisionView
	Plan         *sessionPlan
	StartMs      int64
	HWBackend    string
	UseRemote    bool
	RemoteURL    string
	DisplayName  string
	SourceConcat *string
}

func (a *App) jfHLSQuery(sessionID, token, apiKey string) string {
	return fmt.Sprintf("?session=%s&token=%s&ApiKey=%s",
		url.QueryEscape(sessionID), url.QueryEscape(token), url.QueryEscape(apiKey))
}

func jfHLSAPIKey(r *http.Request) string {
	if v, ok := jfQueryLookup(r.URL.Query(), "ApiKey"); ok && v != "" {
		return v
	}
	if ident := jfIdentityFromContext(r.Context()); ident != nil {
		return ident.Token
	}
	return ""
}

func (a *App) jfCappedHLSSpec(ctx context.Context, f *fileRecord, itemID int64, params jfTranscodeParams, memberID int64) (*jfHLSSpec, error) {
	policy, err := a.loadPlaybackPolicy(ctx)
	if err != nil {
		return nil, err
	}
	hw := a.jfHardwareForSegment(params.SegmentContainer)
	preferred := ""
	if params.AudioStreamIndex != nil {
		if ref := jfAudioTrackForIndex(f, *params.AudioStreamIndex); ref != "" {
			preferred = ref
		}
	}
	decision, ok := jfCappedDecision(ctx, a, f, itemID, preferred, params.MaxHeight, params.SegmentContainer, params.AudioCodecs, params.MaxAudioChannels, policy, hw)
	if !ok {
		return nil, errNotAvailable
	}
	if params.VideoBitrateBps != nil && decision.Video.Action == "transcode" {
		decision.Video.BitrateCapBps = float64(*params.VideoBitrateBps)
	}
	sf := jfStreamFileFromRecord(f)
	plan := buildSessionPlan(decision, sf)
	var hwBackend string
	useRemote := false
	if decision.Tier == 3 {
		sel := a.selectExecutionBackend(plan, hw.Local, hw.Available, true, false)
		if sel.Backend == "" {
			if !policy.SoftwareTranscodeEnabled || strings.TrimSpace(derefStr(f.HDR)) != "" {
				return nil, errNotAvailable
			}
			decision.Tier = 4
			plan.Tier = 4
		} else {
			hwBackend = sel.Backend
			useRemote = sel.UseRemote
		}
	}
	spec := &jfHLSSpec{
		Decision: decision, Plan: plan, StartMs: params.StartMs, HWBackend: hwBackend,
		UseRemote: useRemote, DisplayName: filepath.Base(f.FilePath),
	}
	return spec, nil
}

func (a *App) jfDiscHLSSpec(ctx context.Context, f *fileRecord, itemID int64, params jfTranscodeParams) (*jfHLSSpec, error) {
	sf := jfStreamFileFromRecord(f)
	disc := discSourceForFile(sf)
	if disc == nil {
		return nil, errNotAvailable
	}
	requested := ""
	if params.AudioStreamIndex != nil {
		if ref := jfAudioTrackForIndex(f, *params.AudioStreamIndex); ref != "" {
			requested = ref
		}
	}
	if requested == "" {
		trackCtx := jfTrackContextFor(a, ctx, f, itemID)
		if choice := jfDefaultAudio(f, trackCtx); choice.Index != nil {
			requested = embeddedTrackRef(*choice.Index)
		}
	}
	trackRef, codec := jfFMP4CopyAudioTrack(f, requested)
	audioStreams := parseAudioStreams(f.AudioStreamsRaw)
	audioTracks := make([]decideAudioTrackView, 0, len(audioStreams))
	for i, au := range audioStreams {
		audioTracks = append(audioTracks, decideAudioTrackView{
			Ref: embeddedTrackRef(i), Codec: au.Codec, Channels: au.Channels,
			Language: au.Language, IsDefault: au.Default,
		})
	}
	audioChannels := 2
	if k, ok := jfParseEmbeddedTrack(trackRef); ok && k >= 0 && k < len(audioStreams) && audioStreams[k].Channels != nil {
		audioChannels = *audioStreams[k].Channels
	}
	decision := playbackDecisionView{
		Outcome: "plan", Tier: 1, FileID: f.ID, Container: "hls-fmp4",
		Video:       videoPlanView{Action: "copy", Codec: f.VideoCodec},
		Audio:       audioPlanView{Action: "copy", TrackRef: strPtrOrNil(trackRef), Codec: strPtrOrNil(codec), Channels: jfIntPtr(audioChannels)},
		AudioTracks: audioTracks,
		Reason:      "原盘多剪辑拼接后原样封装为 HLS",
	}
	duration := 0.0
	if f.DurationSeconds != nil && *f.DurationSeconds > 0 {
		duration = float64(*f.DurationSeconds)
	} else {
		duration = disc.durationSeconds()
	}
	keyframes := []float64{}
	offset := 0.0
	for _, clip := range disc.Clips {
		if offset > 0 {
			keyframes = append(keyframes, offset)
		}
		offset += disc.clipDuration(clip)
	}
	if len(keyframes) == 0 && duration > 0 {
		keyframes = computeUniformPlan(duration, 4.0)
	}
	plan := buildSessionPlanWithDuration(decision, sf, duration, keyframes)
	concat := disc.concatList()
	title := filepath.Base(f.FilePath)
	if base := filepath.Base(strings.TrimSuffix(f.FilePath, string(filepath.Separator))); base != "" && base != "." {
		title = base
	}
	return &jfHLSSpec{
		Decision: decision, Plan: plan, DisplayName: title, SourceConcat: &concat,
	}, nil
}

var errNotAvailable = &jfNotAvailableError{}

type jfNotAvailableError struct{}

func (e *jfNotAvailableError) Error() string { return "not available" }

func (a *App) jfHLSMaster(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := jfIdentityFromContext(ctx)
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	if ident != nil && a.playActivity != nil && a.playActivity.deviceEnded(ident.DeviceID) {
		jfTextError(w, http.StatusBadRequest, "播放已被管理员结束")
		return
	}
	q := r.URL.Query()
	params := parseTranscodeParams(q)
	memberID := a.jfCurrentOwner(r)
	if ident != nil {
		memberID = ident.MemberID
	}
	cat, err := a.newJfCatalog(ctx, memberID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	selected := jfSelectSource(files, params.MediaSourceID, rawID)
	if len(selected) == 0 {
		jfEmpty(w, 404)
		return
	}
	f := &selected[0]
	var spec *jfHLSSpec
	var specErr error
	if jfRecordIsDisc(f) {
		spec, specErr = a.jfDiscHLSSpec(ctx, f, itemID, params)
	} else {
		spec, specErr = a.jfCappedHLSSpec(ctx, f, itemID, params, memberID)
	}
	if specErr != nil || spec == nil {
		jfEmpty(w, 404)
		return
	}
	policy, _ := a.loadPlaybackPolicy(ctx)
	a.stopForFile(f.ID, memberID)
	sf := jfStreamFileFromRecord(f)
	sess, err := a.startTranscodeSession(ctx, memberID, sf, spec.Decision, spec.StartMs, sessionStartOptions{
		SegmentPlan: spec.Plan, HWBackend: spec.HWBackend, UseRemote: spec.UseRemote,
		RemoteBaseURL: spec.RemoteURL, DisplayName: spec.DisplayName, DeviceID: identDeviceID(ident),
		SourceConcat: spec.SourceConcat, Cache: policy.TranscodeCacheEnabled,
	})
	if err != nil {
		jfEmpty(w, 404)
		return
	}
	if params.PlaySessionID != "" {
		a.registerPlaySession(params.PlaySessionID, sess.ID)
	}
	token, err := a.signJfSessionToken(ctx, memberID, f.ID, sess.ID, identDeviceID(ident), time.Now().Add(streamTokenTTL*time.Second).Unix())
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	query := a.jfHLSQuery(sess.ID, token, jfHLSAPIKey(r))
	body := buildMasterPlaylist("main.m3u8", nil, "", query)
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func identDeviceID(ident *jfIdentity) string {
	if ident == nil {
		return ""
	}
	return ident.DeviceID
}

func (a *App) jfVerifyHLSSession(r *http.Request, sessionID string) (*streamTokenPayload, *transcodeSession) {
	token, _ := jfQueryLookup(r.URL.Query(), "token")
	if token == "" {
		return nil, nil
	}
	payload, ok := a.verifyStreamToken(r.Context(), token)
	if !ok || payload.sessionID() != sessionID {
		return nil, nil
	}
	sess := a.getSession(sessionID, payload.M)
	if sess == nil {
		return nil, nil
	}
	return payload, sess
}

var jfPlaylistMapURIRe = regexp.MustCompile(`(#EXT-X-MAP:.*?URI=")([^"]+)(")`)

func jfRelocatePlaylist(playlist, prefix, query string) string {
	lines := strings.SplitAfter(playlist, "\n")
	var b strings.Builder
	for _, line := range lines {
		stripped := strings.TrimSpace(line)
		if stripped == "" {
			b.WriteString(line)
		} else if strings.HasPrefix(stripped, "#") {
			b.WriteString(jfPlaylistMapURIRe.ReplaceAllString(line, "${1}"+prefix+"/${2}"+query+"${3}"))
		} else {
			relocated := strings.Replace(line, stripped, prefix+"/"+stripped+query, 1)
			b.WriteString(relocated)
		}
	}
	return b.String()
}

func (a *App) jfHLSMain(w http.ResponseWriter, r *http.Request) {
	sessionID, _ := jfQueryLookup(r.URL.Query(), "session")
	if sessionID == "" {
		jfEmpty(w, 404)
		return
	}
	_, sess := a.jfVerifyHLSSession(r, sessionID)
	if sess == nil {
		jfEmpty(w, 404)
		return
	}
	sess.touch()
	token, _ := jfQueryLookup(r.URL.Query(), "token")
	query := a.jfHLSQuery(sessionID, token, jfHLSAPIKey(r))
	var body string
	if sess.plan != nil && sess.plan.hasSegmentPlan() {
		initName := ""
		if !sess.plan.isTS() {
			initName = jfHLSQueryPrefix + "/init.mp4"
		}
		body = buildMediaPlaylistNamed(sess.plan, initName, jfHLSQueryPrefix+"/"+sess.plan.segmentPattern(), query, 0, 0)
	} else {
		raw, err := os.ReadFile(sess.planPlaylistPath())
		if err != nil {
			jfEmpty(w, 404)
			return
		}
		body = jfRelocatePlaylist(string(raw), jfHLSQueryPrefix, query)
	}
	w.Header().Set("Content-Type", "application/vnd.apple.mpegurl")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte(body))
}

func (a *App) jfHLSSegment(w http.ResponseWriter, r *http.Request) {
	sessionID, _ := jfQueryLookup(r.URL.Query(), "session")
	if sessionID == "" {
		jfEmpty(w, 404)
		return
	}
	_, sess := a.jfVerifyHLSSession(r, sessionID)
	if sess == nil {
		jfEmpty(w, 404)
		return
	}
	name := chi.URLParam(r, "name")
	if !sessionStateRe.MatchString(name) {
		jfEmpty(w, 404)
		return
	}
	sess.touch()
	target := filepath.Join(sess.Dir, name)
	if sess.plan != nil && sess.plan.hasSegmentPlan() && strings.HasPrefix(name, "seg") {
		index, err := strconv.Atoi(name[3:8])
		if err != nil || index < 0 || index >= sess.plan.count() {
			jfEmpty(w, 404)
			return
		}
		result, _ := a.ensureSegment(r.Context(), sess, index, false)
		if result == nil {
			jfEmpty(w, 404)
			return
		}
		if result.path != "" {
			target = result.path
		}
	} else if name == initName {
		if sess.Placeholder {
			if err := materializeSessionSegment(sess, name); err != nil {
				jfEmpty(w, 404)
				return
			}
		} else if !waitForInitFile(r.Context(), sess, target) {
			jfEmpty(w, 404)
			return
		}
	}
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() || info.Size() == 0 {
		jfEmpty(w, 404)
		return
	}
	mediaType := "video/mp4"
	if strings.HasSuffix(name, ".ts") {
		mediaType = "video/mp2t"
	}
	cw := &trackingResponseWriter{ResponseWriter: w}
	serveFileWithRanges(cw, r, target, info.Size(), mediaType)
	if cw.failed {
		a.noteStreamDisconnect(sessionID)
	}
}
