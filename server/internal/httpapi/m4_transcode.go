package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Jellyfin transcode negotiation and URL contract (mirrors movieclaw_jellyfin.transcode).

const (
	jfDefaultAudioCodecs        = "aac,eac3,ac3,mp3,opus"
	jfReasonBitrateExceeded     = "ContainerBitrateExceedsLimit"
	jfCappedEAC3MaxChannels     = 6
	jfDefaultMaxTranscodeHeight = 1080
)

type jfNegotiation struct {
	MaxBitrateBps      *int64
	EnableDirectPlay   bool
	EnableDirectStream bool
	EnableTranscoding  bool
	AllowVideoCopy     bool
	AudioStreamIndex   *int
	StartMs            *int64
	SegmentContainer   string
	AudioCodecs        []string
	MaxAudioChannels   *int
}

func (n jfNegotiation) wantsTranscode() bool {
	return !n.EnableDirectPlay || !n.AllowVideoCopy
}

func jfQueryLookup(values url.Values, key string) (string, bool) {
	wanted := strings.ToLower(key)
	for k, v := range values {
		if strings.ToLower(k) == wanted {
			if len(v) == 0 {
				return "", true
			}
			return v[0], true
		}
	}
	return "", false
}

func jfMapLookup(m map[string]any, key string) (any, bool) {
	wanted := strings.ToLower(key)
	for k, v := range m {
		if strings.ToLower(k) == wanted {
			return v, true
		}
	}
	return nil, false
}

func jfAnyAsInt(raw any) (int64, bool) {
	if raw == nil {
		return 0, false
	}
	switch x := raw.(type) {
	case bool:
		return 0, false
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
		text := strings.TrimSpace(x)
		if text == "" {
			return 0, false
		}
		if n, err := strconv.ParseInt(text, 10, 64); err == nil {
			return n, true
		}
		if f, err := strconv.ParseFloat(text, 64); err == nil {
			return int64(f), true
		}
	}
	return 0, false
}

func jfAnyAsBool(raw any, def bool) bool {
	if raw == nil {
		return def
	}
	switch x := raw.(type) {
	case bool:
		return x
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "true", "1", "yes":
			return true
		case "false", "0", "no":
			return false
		}
	}
	return def
}

func jfCodecList(raw any) []string {
	text, ok := raw.(string)
	if !ok {
		return nil
	}
	out := []string{}
	for _, part := range strings.Split(text, ",") {
		part = strings.ToLower(strings.TrimSpace(part))
		if part != "" {
			out = append(out, part)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func jfHLSTranscodingProfile(profile any) (string, []string, *int) {
	m, ok := profile.(map[string]any)
	if !ok {
		return "mp4", nil, nil
	}
	raw, ok := jfMapLookup(m, "TranscodingProfiles")
	if !ok {
		return "mp4", nil, nil
	}
	entries, ok := raw.([]any)
	if !ok {
		return "mp4", nil, nil
	}
	for _, entry := range entries {
		em, ok := entry.(map[string]any)
		if !ok {
			continue
		}
		typ, _ := jfMapLookup(em, "Type")
		proto, _ := jfMapLookup(em, "Protocol")
		if strings.ToLower(fmt.Sprint(typ)) != "video" || strings.ToLower(fmt.Sprint(proto)) != "hls" {
			continue
		}
		container, _ := jfMapLookup(em, "Container")
		segmentContainer := "mp4"
		if strings.ToLower(fmt.Sprint(container)) == "ts" {
			segmentContainer = "ts"
		}
		var codecs []string
		if v, ok := jfMapLookup(em, "AudioCodec"); ok {
			codecs = jfCodecList(v)
		}
		var maxChannels *int
		if v, ok := jfMapLookup(em, "MaxAudioChannels"); ok {
			if n, ok := jfAnyAsInt(v); ok && n > 0 {
				c := int(n)
				maxChannels = &c
			}
		}
		return segmentContainer, codecs, maxChannels
	}
	return "mp4", nil, nil
}

func parseNegotiation(query url.Values, body map[string]any) jfNegotiation {
	if body == nil {
		body = map[string]any{}
	}
	pick := func(key string) (any, bool) {
		if v, ok := jfQueryLookup(query, key); ok {
			return v, true
		}
		return jfMapLookup(body, key)
	}
	pickInt := func(key string) (int64, bool) {
		v, ok := pick(key)
		if !ok {
			return 0, false
		}
		return jfAnyAsInt(v)
	}
	pickBool := func(key string) bool {
		v, ok := pick(key)
		if !ok {
			return true
		}
		return jfAnyAsBool(v, true)
	}
	var maxBitrate *int64
	if n, ok := pickInt("MaxStreamingBitrate"); ok {
		if n > 0 {
			maxBitrate = &n
		}
	} else if dp, ok := jfMapLookup(body, "DeviceProfile"); ok {
		if pm, ok := dp.(map[string]any); ok {
			if v, ok := jfMapLookup(pm, "MaxStreamingBitrate"); ok {
				if n, ok := jfAnyAsInt(v); ok && n > 0 {
					maxBitrate = &n
				}
			}
		}
	}
	var startMs *int64
	if n, ok := pickInt("StartTimeTicks"); ok {
		ms := n / jfTicksPerMS
		if ms < 0 {
			ms = 0
		}
		startMs = &ms
	}
	var audioIndex *int
	if n, ok := pickInt("AudioStreamIndex"); ok {
		v := int(n)
		audioIndex = &v
	}
	segmentContainer, codecs, maxChannels := "mp4", []string(nil), (*int)(nil)
	if dp, ok := jfMapLookup(body, "DeviceProfile"); ok {
		segmentContainer, codecs, maxChannels = jfHLSTranscodingProfile(dp)
	}
	return jfNegotiation{
		MaxBitrateBps: maxBitrate, EnableDirectPlay: pickBool("EnableDirectPlay"),
		EnableDirectStream: pickBool("EnableDirectStream"), EnableTranscoding: pickBool("EnableTranscoding"),
		AllowVideoCopy: pickBool("AllowVideoStreamCopy"), AudioStreamIndex: audioIndex,
		StartMs: startMs, SegmentContainer: segmentContainer, AudioCodecs: codecs,
		MaxAudioChannels: maxChannels,
	}
}

func jfDirectPlayAllowed(bitrate *int, neg jfNegotiation) bool {
	if neg.wantsTranscode() {
		return false
	}
	if neg.MaxBitrateBps == nil || bitrate == nil {
		return true
	}
	return int64(*bitrate) <= *neg.MaxBitrateBps
}

type jfTranscodeParams struct {
	MediaSourceID    string
	PlaySessionID    string
	VideoBitrateBps  *int64
	MaxHeight        *int
	AudioStreamIndex *int
	StartMs          int64
	SegmentContainer string
	AudioCodecs      []string
	MaxAudioChannels *int
}

func parseTranscodeParams(query url.Values) jfTranscodeParams {
	startTicks, _ := jfAnyAsInt(func() any {
		v, _ := jfQueryLookup(query, "StartTimeTicks")
		return v
	}())
	var videoBitrate *int64
	if v, ok := jfQueryLookup(query, "VideoBitrate"); ok {
		if n, ok := jfAnyAsInt(v); ok && n > 0 {
			videoBitrate = &n
		}
	}
	var maxHeight *int
	if v, ok := jfQueryLookup(query, "MaxHeight"); ok {
		if n, ok := jfAnyAsInt(v); ok && n > 0 {
			h := int(n)
			maxHeight = &h
		}
	}
	var audioIndex *int
	if v, ok := jfQueryLookup(query, "AudioStreamIndex"); ok {
		if n, ok := jfAnyAsInt(v); ok {
			i := int(n)
			audioIndex = &i
		}
	}
	var codecs []string
	if v, ok := jfQueryLookup(query, "AudioCodec"); ok {
		codecs = jfCodecList(v)
		if len(codecs) > 0 && strings.Join(codecs, ",") == jfDefaultAudioCodecs {
			codecs = nil
		}
	}
	var maxChannels *int
	if v, ok := jfQueryLookup(query, "MaxAudioChannels"); ok {
		if n, ok := jfAnyAsInt(v); ok && n > 0 {
			c := int(n)
			maxChannels = &c
		}
	}
	segmentContainer := "mp4"
	if v, ok := jfQueryLookup(query, "SegmentContainer"); ok && strings.ToLower(strings.TrimSpace(v)) == "ts" {
		segmentContainer = "ts"
	}
	msID, _ := jfQueryLookup(query, "MediaSourceId")
	psID, _ := jfQueryLookup(query, "PlaySessionId")
	startMs := startTicks / jfTicksPerMS
	if startMs < 0 {
		startMs = 0
	}
	return jfTranscodeParams{
		MediaSourceID: msID, PlaySessionID: psID, VideoBitrateBps: videoBitrate,
		MaxHeight: maxHeight, AudioStreamIndex: audioIndex, StartMs: startMs,
		SegmentContainer: segmentContainer, AudioCodecs: codecs, MaxAudioChannels: maxChannels,
	}
}

func buildTranscodingURL(itemGUID string, mediaSourceID, playSessionID, token string, videoBitrate *int64, maxHeight *int, audioIndex *int, startMs *int64, bitrateExceeded bool, segmentContainer string, audioCodecs []string, maxAudioChannels *int) string {
	q := url.Values{}
	q.Set("MediaSourceId", mediaSourceID)
	q.Set("PlaySessionId", playSessionID)
	q.Set("VideoCodec", "h264")
	codecList := jfDefaultAudioCodecs
	if len(audioCodecs) > 0 {
		codecList = strings.Join(audioCodecs, ",")
	}
	q.Set("AudioCodec", codecList)
	if segmentContainer == "ts" {
		q.Set("SegmentContainer", "ts")
	} else {
		q.Set("SegmentContainer", "mp4")
	}
	if maxAudioChannels != nil && *maxAudioChannels > 0 {
		q.Set("MaxAudioChannels", strconv.Itoa(*maxAudioChannels))
	}
	if videoBitrate != nil && *videoBitrate > 0 {
		q.Set("VideoBitrate", strconv.FormatInt(*videoBitrate, 10))
	}
	if maxHeight != nil && *maxHeight > 0 {
		q.Set("MaxHeight", strconv.Itoa(*maxHeight))
	}
	if audioIndex != nil {
		q.Set("AudioStreamIndex", strconv.Itoa(*audioIndex))
	}
	if startMs != nil && *startMs > 0 {
		q.Set("StartTimeTicks", strconv.FormatInt(*startMs*jfTicksPerMS, 10))
	}
	if bitrateExceeded {
		q.Set("TranscodeReasons", jfReasonBitrateExceeded)
	}
	q.Set("ApiKey", token)
	return "/Videos/" + itemGUID + "/master.m3u8?" + q.Encode()
}

type jfHardwareInfo struct {
	Local     []string
	Available []string
	Usable    bool
}

func (a *App) jfHardwareForSegment(segmentContainer string) jfHardwareInfo {
	statuses := a.probePlaybackHardware(false)
	local := hwAvailableNames(statuses)
	available := append([]string{}, local...)
	if a.workers != nil {
		segType := "fmp4"
		if segmentContainer == "ts" {
			segType = "mpegts"
		}
		remote := a.workers.remoteBackendsAvailable(segType, false, false)
		available = append(available, remote...)
	}
	return jfHardwareInfo{Local: local, Available: available, Usable: len(available) > 0}
}

func jfStreamFileFromRecord(f *fileRecord) *streamFile {
	return &streamFile{
		ID: f.ID, FilePath: f.FilePath, SizeBytes: f.SizeBytes, Container: f.Container,
		DurationSeconds: f.DurationSeconds, SeasonNumber: f.SeasonNumber, EpisodeNumber: f.EpisodeNumber,
		VideoCodec: f.VideoCodec, Resolution: f.Resolution, HDR: f.HDR, BitRate: f.BitRate,
		FrameRate: f.FrameRate, LocalBytes: f.LocalBytes, Missing: f.Missing, State: f.State,
		AudioRaw: f.AudioStreamsRaw, SubtitleRaw: f.SubtitleStreams, BitDepth: f.BitDepth,
		ColorSpace: f.ColorSpace,
	}
}

func jfRecordIsDisc(f *fileRecord) bool {
	c := strings.ToLower(strings.TrimSpace(derefStr(f.Container)))
	return c == "bluray" || c == "dvd" || c == "iso"
}

func jfDiscSourceFor(f *fileRecord, readDisc bool) *discSource {
	if !jfRecordIsDisc(f) || strings.EqualFold(derefStr(f.Container), "iso") {
		return nil
	}
	if !readDisc && f.DiscPlaylist == nil {
		return nil
	}
	return discSourceForFile(jfStreamFileFromRecord(f))
}

func jfApplyDiscSource(source map[string]any, f *fileRecord, readDisc bool) bool {
	if !jfRecordIsDisc(f) || strings.EqualFold(derefStr(f.Container), "iso") {
		return true
	}
	disc := jfDiscSourceFor(f, readDisc)
	if disc == nil {
		return false
	}
	if len(disc.Clips) == 1 {
		source["Path"] = disc.Clips[0].Path
		source["Container"] = "m2ts"
		return true
	}
	delete(source, "Container")
	source["SupportsDirectPlay"] = false
	source["SupportsDirectStream"] = false
	source["SupportsTranscoding"] = true
	source["TranscodingContainer"] = "mp4"
	source["TranscodingSubProtocol"] = "hls"
	return true
}

func jfCappedCopyAudioCodec(codec string) bool {
	switch strings.ToLower(codec) {
	case "aac", "ac3", "eac3", "mp3", "opus":
		return true
	}
	return false
}

func jfContainsString(list []string, value string) bool {
	for _, x := range list {
		if x == value {
			return true
		}
	}
	return false
}

func jfAudioPlanCapped(f *fileRecord, preferredRef string, audioCodecs []string, maxChannels *int) audioPlanView {
	streams := parseAudioStreams(f.AudioStreamsRaw)
	if len(streams) == 0 {
		return audioPlanView{Action: "copy"}
	}
	chosen := -1
	if k, ok := jfParseEmbeddedTrack(preferredRef); ok && k >= 0 && k < len(streams) {
		chosen = k
	}
	if chosen < 0 {
		chosen = 0
	}
	au := streams[chosen]
	trackRef := embeddedTrackRef(chosen)
	codec := strings.ToLower(au.Codec)
	channels := 2
	if au.Channels != nil && *au.Channels > 0 {
		channels = *au.Channels
	}
	channelCap := 0
	if maxChannels != nil && *maxChannels > 0 {
		channelCap = *maxChannels
	}
	fitsChannels := channelCap == 0 || channels <= channelCap
	codecAllowed := audioCodecs == nil || jfContainsString(audioCodecs, codec)
	if jfCappedCopyAudioCodec(codec) && codecAllowed && fitsChannels {
		return audioPlanView{Action: "copy", TrackRef: strPtrOrNil(trackRef), Codec: strPtrOrNil(codec), Channels: jfIntPtr(channels)}
	}
	target := channels
	if channelCap > 0 && channelCap < target {
		target = channelCap
	}
	if target > 2 && (audioCodecs == nil || jfContainsString(audioCodecs, "eac3")) {
		ch := target
		if ch > jfCappedEAC3MaxChannels {
			ch = jfCappedEAC3MaxChannels
		}
		return audioPlanView{Action: "transcode", TrackRef: strPtrOrNil(trackRef), Codec: strPtrOrNil("eac3"), Channels: jfIntPtr(ch)}
	}
	stereo := target
	if stereo > 2 {
		stereo = 2
	}
	return audioPlanView{
		Action: "transcode", TrackRef: strPtrOrNil(trackRef), Codec: strPtrOrNil("aac"),
		Channels: jfIntPtr(stereo), Downmix: channels > stereo,
	}
}

func jfIntPtr(n int) *int { return &n }

func jfCappedDecision(ctx context.Context, a *App, f *fileRecord, itemID int64, preferredAudio string, maxHeight *int, segmentContainer string, audioCodecs []string, maxChannels *int, policy playbackPolicySetting, hw jfHardwareInfo) (playbackDecisionView, bool) {
	if jfIsStrm(f.FilePath) && (derefStr(f.VideoCodec) == "" || f.BitRate == nil) {
		return playbackDecisionView{}, false
	}
	if jfRecordIsDisc(f) {
		return playbackDecisionView{}, false
	}
	if !hw.Usable && !policy.SoftwareTranscodeEnabled {
		return playbackDecisionView{}, false
	}
	if strings.TrimSpace(derefStr(f.HDR)) != "" && !hw.Usable {
		return playbackDecisionView{}, false
	}
	tier := 4
	if hw.Usable {
		tier = 3
	}
	if preferredAudio == "" {
		trackCtx := jfTrackContextFor(a, ctx, f, itemID)
		choice := jfDefaultAudio(f, trackCtx)
		if choice.Index != nil {
			preferredAudio = embeddedTrackRef(*choice.Index)
		}
	}
	audio := jfAudioPlanCapped(f, preferredAudio, audioCodecs, maxChannels)
	sourceHeight := fileHeight(f.Resolution)
	height := jfDefaultMaxTranscodeHeight
	if sourceHeight > 0 && sourceHeight < height {
		height = sourceHeight
	}
	if maxHeight != nil && *maxHeight > 0 && *maxHeight < height {
		height = *maxHeight
	}
	videoCodec := "h264"
	container := "hls-fmp4"
	if segmentContainer == "ts" {
		container = "hls-ts"
	}
	audioStreams := parseAudioStreams(f.AudioStreamsRaw)
	audioTracks := make([]decideAudioTrackView, 0, len(audioStreams))
	for i, au := range audioStreams {
		audioTracks = append(audioTracks, decideAudioTrackView{
			Ref: embeddedTrackRef(i), Codec: au.Codec, Channels: au.Channels,
			Language: au.Language, IsDefault: au.Default,
		})
	}
	return playbackDecisionView{
		Outcome: "plan", Tier: tier, FileID: f.ID, Container: container,
		Video: videoPlanView{
			Action: "transcode", Codec: &videoCodec, Height: &height,
			ToneMap: strings.TrimSpace(derefStr(f.HDR)) != "",
		},
		Audio: audio, AudioTracks: audioTracks,
		Reason: "按播放器码率上限转码",
	}, true
}

func jfAdaptCappedDownlink(decision playbackDecisionView, maxBitrate *int64) playbackDecisionView {
	if maxBitrate == nil || *maxBitrate <= 0 {
		return decision
	}
	return adaptToDownlink(decision, maxBitrate, "")
}

func jfFMP4CopyAudioTrack(f *fileRecord, requestedRef string) (string, string) {
	streams := parseAudioStreams(f.AudioStreamsRaw)
	if len(streams) == 0 {
		return requestedRef, ""
	}
	if k, ok := jfParseEmbeddedTrack(requestedRef); ok && k >= 0 && k < len(streams) {
		if jfCappedCopyAudioCodec(streams[k].Codec) {
			return requestedRef, strings.ToLower(streams[k].Codec)
		}
	}
	for i, au := range streams {
		if jfCappedCopyAudioCodec(au.Codec) {
			return embeddedTrackRef(i), strings.ToLower(au.Codec)
		}
	}
	return requestedRef, strings.ToLower(streams[0].Codec)
}

func jfApplyEmbeddedSubtitleDelivery(source map[string]any, f *fileRecord, itemGUID, token string) {
	streams, _ := source["MediaStreams"].([]any)
	msGUID := jfGUID(jfKindMediaSource, f.ID, 0, 0)
	kept := make([]any, 0, len(streams))
	remaining := map[int]bool{}
	for _, raw := range streams {
		m, _ := raw.(map[string]any)
		if m == nil {
			kept = append(kept, raw)
			continue
		}
		if t, _ := m["Type"].(string); t != "Subtitle" {
			kept = append(kept, raw)
			continue
		}
		if ext, _ := m["IsExternal"].(bool); ext {
			kept = append(kept, raw)
			if idx, ok := m["Index"].(int); ok {
				remaining[idx] = true
			}
			continue
		}
		codec, _ := m["Codec"].(string)
		fmtName := jfEmbeddedSubtitleFormat(codec)
		if fmtName != "srt" && fmtName != "ass" {
			continue
		}
		idx, _ := m["Index"].(int)
		m["DeliveryMethod"] = "External"
		m["IsExternalUrl"] = false
		m["SupportsExternalStream"] = true
		m["IsTextSubtitleStream"] = true
		m["DeliveryUrl"] = fmt.Sprintf("/Videos/%s/%s/Subtitles/%d/0/Stream.%s?ApiKey=%s",
			itemGUID, msGUID, idx, fmtName, token)
		kept = append(kept, m)
		remaining[idx] = true
	}
	source["MediaStreams"] = kept
	if def, ok := source["DefaultSubtitleStreamIndex"].(int); ok && def >= 0 && !remaining[def] {
		delete(source, "DefaultSubtitleStreamIndex")
	}
}

func jfAudioProtocolIndex(f *fileRecord, ref *string) *int {
	if ref == nil {
		return nil
	}
	if idx, ok := jfAudioIndexForRef(f, *ref); ok {
		return &idx
	}
	return nil
}

// jfParseRequestObject reads a JSON body as a map for negotiation.
func jfReadJSONObjectBody(r *http.Request) map[string]any {
	if r.Body == nil {
		return map[string]any{}
	}
	body, err := readBody(r)
	if err != nil || len(body) == 0 {
		return map[string]any{}
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		return map[string]any{}
	}
	return obj
}

func jfTrickplayManifest(a *App, files []fileRecord) map[string]any {
	manifest := map[string]any{}
	for i := range files {
		f := &files[i]
		idx := a.loadTrickplayIndex(f.ID)
		if idx == nil {
			continue
		}
		perTileS := float64(idx.Columns*idx.Rows*idx.IntervalMs) / 1000.0
		bandwidth := 0
		dir := a.trickplayDir(f.ID)
		for _, name := range idx.Sheets {
			info, err := os.Stat(filepath.Join(dir, name))
			if err != nil {
				continue
			}
			if perTileS > 0 {
				bw := int(math.Ceil(float64(info.Size()*8) / perTileS))
				if bw > bandwidth {
					bandwidth = bw
				}
			}
		}
		manifest[jfGUID(jfKindMediaSource, f.ID, 0, 0)] = map[string]any{
			strconv.Itoa(idx.TileWidth): map[string]any{
				"Width": idx.TileWidth, "Height": idx.TileHeight,
				"TileWidth": idx.Columns, "TileHeight": idx.Rows,
				"ThumbnailCount": idx.Count, "Interval": idx.IntervalMs, "Bandwidth": bandwidth,
			},
		}
	}
	return manifest
}

func jfDecisionBitrateCap(decision playbackDecisionView) *int64 {
	switch v := decision.Video.BitrateCapBps.(type) {
	case float64:
		n := int64(v)
		return &n
	case int64:
		n := v
		return &n
	case int:
		n := int64(v)
		return &n
	}
	return nil
}

func (a *App) jfApplyTranscodeNegotiation(ctx context.Context, source map[string]any, f *fileRecord, itemID int64, itemGUID, token, playSessionID string, neg jfNegotiation, policy playbackPolicySetting, hw jfHardwareInfo) {
	if !neg.EnableTranscoding {
		return
	}
	if strings.EqualFold(strings.TrimSpace(derefStr(f.Container)), "iso") {
		return
	}
	directOK := jfDirectPlayAllowed(f.BitRate, neg)
	audioRef := ""
	if neg.AudioStreamIndex != nil {
		audioRef = jfAudioTrackForIndex(f, *neg.AudioStreamIndex)
	}
	if audioRef == "" {
		if idx, ok := source["DefaultAudioStreamIndex"].(int); ok {
			audioRef = jfAudioTrackForIndex(f, idx)
		}
	}
	decision, ok := jfCappedDecision(ctx, a, f, itemID, audioRef, nil, neg.SegmentContainer, neg.AudioCodecs, neg.MaxAudioChannels, policy, hw)
	if !ok {
		return
	}
	source["SupportsTranscoding"] = true
	if directOK {
		return
	}
	decision = jfAdaptCappedDownlink(decision, neg.MaxBitrateBps)
	bitrateExceeded := neg.MaxBitrateBps != nil && f.BitRate != nil && int64(*f.BitRate) > *neg.MaxBitrateBps
	audioIndex := jfAudioProtocolIndex(f, decision.Audio.TrackRef)
	source["SupportsDirectPlay"] = false
	source["SupportsDirectStream"] = false
	source["TranscodingContainer"] = neg.SegmentContainer
	source["TranscodingSubProtocol"] = "hls"
	if audioIndex != nil {
		source["DefaultAudioStreamIndex"] = *audioIndex
	}
	source["TranscodingUrl"] = buildTranscodingURL(itemGUID, jfGUID(jfKindMediaSource, f.ID, 0, 0), playSessionID, token,
		jfDecisionBitrateCap(decision), decision.Video.Height, audioIndex, neg.StartMs, bitrateExceeded,
		neg.SegmentContainer, neg.AudioCodecs, neg.MaxAudioChannels)
	jfApplyEmbeddedSubtitleDelivery(source, f, itemGUID, token)
}

func jfApplyDiscTranscoding(source map[string]any, f *fileRecord, itemGUID, token, playSessionID string, audioIndex *int) {
	if !jfRecordIsDisc(f) {
		return
	}
	if ok, _ := source["SupportsTranscoding"].(bool); !ok {
		return
	}
	finalAudio := audioIndex
	if finalAudio == nil {
		if idx, ok := source["DefaultAudioStreamIndex"].(int); ok {
			finalAudio = &idx
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "/Videos/%s/master.m3u8?MediaSourceId=%s&PlaySessionId=%s&SegmentContainer=mp4&ApiKey=%s",
		itemGUID, jfGUID(jfKindMediaSource, f.ID, 0, 0), url.QueryEscape(playSessionID), url.QueryEscape(token))
	if finalAudio != nil {
		fmt.Fprintf(&b, "&AudioStreamIndex=%d", *finalAudio)
	}
	source["TranscodingUrl"] = b.String()
}
