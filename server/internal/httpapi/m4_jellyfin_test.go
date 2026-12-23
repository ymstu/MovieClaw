package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/simplifiedchinese"
)

func jfTestAuth(t *testing.T, app *App, deviceID string) (string, map[string]string) {
	t.Helper()
	login := jfLogin(t, app, "admin", "s3cret-pass", deviceID)
	return login.Token, map[string]string{"X-Emby-Token": login.Token}
}

func jfTestNoHardware(t *testing.T, app *App) {
	t.Helper()
	app.hwProbeCache = nil
	app.hwProbeCached = true
}

func jfTestSetPolicy(t *testing.T, app *App, software bool) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"software_transcode_enabled": software,
		"played_threshold_percent":   90,
		"played_use_outro":           false,
		"trickplay_enabled":          true,
		"transcode_cache_enabled":    false,
		"reel_clips_enabled":         false,
		"cloud_stream_mode":          "auto",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := app.Store.SetRaw(context.Background(), playbackPolicyNamespace, string(raw)); err != nil {
		t.Fatal(err)
	}
}

func jfTestSDRMovie(t *testing.T, app *App) int64 {
	t.Helper()
	dir := t.TempDir()
	path := writeMediaFile(t, dir, "Heat.1995.1080p.mkv", bytes.Repeat([]byte("H"), 4096))
	setFileRow(t, app, 1, path, "mkv")
	if _, err := app.DB.SQL.Exec(`UPDATE library_file
SET duration_seconds = 10200, resolution = '1080p', video_codec = 'h264', bit_rate = 8000000,
    audio_streams = ?, subtitle_streams = ?, external_subtitles = '[]', local_bytes = 1
WHERE id = 1`,
		`[{"codec":"dts","channels":6,"language":"eng","default":true},{"codec":"aac","channels":2,"language":"chi","default":false}]`,
		`[{"codec":"subrip","language":"chi","default":false,"forced":false},{"codec":"hdmv_pgs_subtitle","language":"eng","default":false}]`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET original_language = NULL WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	return 1
}

func jfTestMasterMediaLine(t *testing.T, body string) string {
	t.Helper()
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if line != "" && !strings.HasPrefix(line, "#") {
			return line
		}
	}
	t.Fatalf("master has no media line: %q", body)
	return ""
}

func jfTestSessionIDFromMediaLine(line string) string {
	u, err := url.Parse(line)
	if err != nil {
		return ""
	}
	return u.Query().Get("session")
}

func TestM4JellyfinPlaybackInfoBitrateTranscodeAndHLS(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestNoHardware(t, app)
	jfTestSetPolicy(t, app, true)
	jfTestSDRMovie(t, app)
	token, auth := jfTestAuth(t, app, "jf-transcode-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	msGUID := jfGUID(jfKindMediaSource, 1, 0, 0)

	rec := doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token,
		`{"DeviceProfile":{"MaxStreamingBitrate":3000000},"StartTimeTicks":600000000}`, auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("playback info status=%d body=%s", rec.Code, rec.Body.String())
	}
	info := decodeJSON(t, rec)
	ms := info["MediaSources"].([]any)[0].(map[string]any)
	if ms["SupportsDirectPlay"] != false || ms["SupportsDirectStream"] != false || ms["SupportsTranscoding"] != true {
		t.Fatalf("source flags = %v", jsonString(ms))
	}
	if ms["TranscodingContainer"] != "mp4" || ms["TranscodingSubProtocol"] != "hls" {
		t.Fatalf("transcoding container/proto = %v/%v", ms["TranscodingContainer"], ms["TranscodingSubProtocol"])
	}
	trURL, _ := ms["TranscodingUrl"].(string)
	if !strings.HasPrefix(trURL, "/Videos/"+itemGUID+"/master.m3u8?") {
		t.Fatalf("TranscodingUrl = %q", trURL)
	}
	for _, want := range []string{
		"MediaSourceId=" + msGUID, "PlaySessionId=" + info["PlaySessionId"].(string),
		"VideoBitrate=1500000", "MaxHeight=480", "AudioStreamIndex=1",
		"StartTimeTicks=600000000", "TranscodeReasons=ContainerBitrateExceedsLimit",
	} {
		if !strings.Contains(trURL, want) {
			t.Errorf("TranscodingUrl missing %q: %s", want, trURL)
		}
	}
	if ms["DefaultAudioStreamIndex"] != float64(1) {
		t.Errorf("DefaultAudioStreamIndex=%v", ms["DefaultAudioStreamIndex"])
	}
	subs := []map[string]any{}
	for _, raw := range ms["MediaStreams"].([]any) {
		s := raw.(map[string]any)
		if s["Type"] == "Subtitle" {
			subs = append(subs, s)
		}
	}
	if len(subs) != 1 || subs[0]["Codec"] != "subrip" {
		t.Fatalf("transcoded subtitles = %s", jsonString(subs))
	}
	if subs[0]["DeliveryMethod"] != "External" || !strings.HasPrefix(subs[0]["DeliveryUrl"].(string), "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/3/0/Stream.srt") {
		t.Fatalf("subtitle delivery = %s", jsonString(subs[0]))
	}

	master := doRequest(t, app, http.MethodGet, trURL, "", auth)
	if master.Code != http.StatusOK || !strings.HasPrefix(master.Header().Get("Content-Type"), "application/vnd.apple.mpegurl") {
		t.Fatalf("master status=%d ct=%q body=%s", master.Code, master.Header().Get("Content-Type"), master.Body.String())
	}
	mediaLine := jfTestMasterMediaLine(t, master.Body.String())
	if !strings.HasPrefix(mediaLine, "main.m3u8?session=") || !strings.Contains(mediaLine, "&token=") || !strings.Contains(mediaLine, "&ApiKey=") {
		t.Fatalf("media line = %q", mediaLine)
	}
	sessionID := jfTestSessionIDFromMediaLine(mediaLine)
	sess := app.getSessionAny(sessionID)
	if sess == nil || sess.plan == nil {
		t.Fatalf("session %q not found", sessionID)
	}
	if sess.plan.Tier != 4 || sess.plan.Container != "hls-fmp4" {
		t.Errorf("plan tier/container = %d/%s", sess.plan.Tier, sess.plan.Container)
	}
	if sess.plan.VideoAction != "transcode" || sess.plan.VideoCodec != "h264" || derefInt(sess.plan.Height) != 480 || sess.plan.BitrateCapBps == nil || *sess.plan.BitrateCapBps != 1500000 {
		t.Errorf("video plan = %+v", sess.plan)
	}
	if sess.plan.AudioAction != "transcode" || sess.plan.AudioCodec != "eac3" || derefStr(sess.plan.AudioTrackRef) != "embedded:0" {
		t.Errorf("audio plan = %s/%s/%s", sess.plan.AudioAction, sess.plan.AudioCodec, derefStr(sess.plan.AudioTrackRef))
	}

	playlist := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+mediaLine, "", nil)
	if playlist.Code != http.StatusOK {
		t.Fatalf("playlist status=%d body=%s", playlist.Code, playlist.Body.String())
	}
	text := playlist.Body.String()
	if !strings.Contains(text, "#EXT-X-PLAYLIST-TYPE:VOD") {
		t.Errorf("playlist missing VOD: %s", text)
	}
	if !strings.Contains(text, `#EXT-X-MAP:URI="hls1/main/init.mp4?session=`) {
		t.Errorf("playlist missing relocated map: %s", text)
	}
	var segLine string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "hls1/main/seg") {
			segLine = line
			break
		}
	}
	if !strings.HasPrefix(segLine, "hls1/main/seg00000.m4s?session=") {
		t.Fatalf("segment line = %q", segLine)
	}
	segQuery := segLine[strings.Index(segLine, "?"):]
	init := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/hls1/main/init.mp4"+segQuery, "", nil)
	if init.Code != http.StatusOK || init.Body.Len() == 0 {
		t.Fatalf("init status=%d len=%d", init.Code, init.Body.Len())
	}
	seg := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/hls1/main/seg00000.m4s"+segQuery, "", map[string]string{"Range": "bytes=0-"})
	if seg.Code != http.StatusOK && seg.Code != http.StatusPartialContent {
		t.Fatalf("segment status=%d body=%s", seg.Code, seg.Body.String())
	}
	badName := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/hls1/main/..%2Fetc%2Fpasswd"+segQuery, "", nil)
	if badName.Code != http.StatusNotFound {
		t.Errorf("bad segment name status=%d", badName.Code)
	}
	badToken := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/main.m3u8?ApiKey="+token+"&session="+sessionID+"&token=nope", "", nil)
	if badToken.Code != http.StatusNotFound {
		t.Errorf("bad token status=%d", badToken.Code)
	}
	noDevice := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/main.m3u8?session="+sessionID+"&token=x", "", nil)
	if noDevice.Code != http.StatusUnauthorized {
		t.Errorf("no device status=%d", noDevice.Code)
	}

	stop := doRequest(t, app, http.MethodPost, "/Sessions/Playing/Stopped?ApiKey="+token,
		`{"ItemId":"`+itemGUID+`","PositionTicks":0,"PlaySessionId":"`+info["PlaySessionId"].(string)+`"}`, auth)
	if stop.Code != http.StatusNoContent {
		t.Fatalf("stopped status=%d body=%s", stop.Code, stop.Body.String())
	}
	if app.getSessionAny(sessionID) != nil {
		t.Errorf("session still alive after stopped")
	}
}

func TestM4JellyfinInfuseTSProfileAndAudioCopy(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestNoHardware(t, app)
	jfTestSetPolicy(t, app, true)
	jfTestSDRMovie(t, app)
	token, auth := jfTestAuth(t, app, "jf-infuse-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)

	profile := `{"DeviceProfile":{"MaxStreamingBitrate":3000000,"TranscodingProfiles":[{"Type":"Audio","Container":"aac","Protocol":"hls","AudioCodec":"aac","MaxAudioChannels":"2","Context":"Streaming"},{"Type":"Video","Container":"ts","Protocol":"hls","VideoCodec":"hevc,h264,av1","AudioCodec":"aac","MaxAudioChannels":"2","ManifestSubtitles":"vtt","Context":"Streaming"}]}}`
	rec := doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, profile, auth)
	info := decodeJSON(t, rec)
	ms := info["MediaSources"].([]any)[0].(map[string]any)
	if ms["SupportsDirectPlay"] != false || ms["SupportsTranscoding"] != true {
		t.Fatalf("flags = %v", jsonString(ms))
	}
	if ms["TranscodingContainer"] != "ts" || ms["TranscodingSubProtocol"] != "hls" {
		t.Fatalf("container/proto = %v/%v", ms["TranscodingContainer"], ms["TranscodingSubProtocol"])
	}
	trURL := ms["TranscodingUrl"].(string)
	for _, want := range []string{"SegmentContainer=ts", "AudioCodec=aac&", "MaxAudioChannels=2"} {
		if !strings.Contains(trURL, want) {
			t.Errorf("url missing %q: %s", want, trURL)
		}
	}
	master := doRequest(t, app, http.MethodGet, trURL, "", auth)
	if master.Code != http.StatusOK {
		t.Fatalf("master status=%d body=%s", master.Code, master.Body.String())
	}
	mediaLine := jfTestMasterMediaLine(t, master.Body.String())
	sess := app.getSessionAny(jfTestSessionIDFromMediaLine(mediaLine))
	if sess == nil || sess.plan == nil {
		t.Fatal("session missing")
	}
	if sess.plan.Container != "hls-ts" || sess.plan.AudioAction != "transcode" || sess.plan.AudioCodec != "aac" || derefInt(sess.plan.AudioChannels) != 2 || !sess.plan.AudioDownmix {
		t.Fatalf("plan = %+v", sess.plan)
	}
	playlist := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+mediaLine, "", nil)
	text := playlist.Body.String()
	if strings.Contains(text, "#EXT-X-MAP") {
		t.Errorf("TS playlist has EXT-X-MAP: %s", text)
	}
	var segLine string
	for _, line := range strings.Split(text, "\n") {
		if strings.HasPrefix(line, "hls1/main/seg") {
			segLine = line
			break
		}
	}
	if !strings.HasPrefix(segLine, "hls1/main/seg00000.ts?session=") {
		t.Fatalf("segment line = %q", segLine)
	}
	seg := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+segLine, "", map[string]string{"Range": "bytes=0-"})
	if seg.Code != http.StatusOK && seg.Code != http.StatusPartialContent {
		t.Fatalf("segment status=%d", seg.Code)
	}
	if !strings.HasPrefix(seg.Header().Get("Content-Type"), "video/mp2t") {
		t.Errorf("segment content-type=%q", seg.Header().Get("Content-Type"))
	}

	// EnableDirectPlay=false + AudioStreamIndex=2: 1080p, no bitrate cap, audio copy embedded:1.
	rec = doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token+"&EnableDirectPlay=false&AudioStreamIndex=2", ``, auth)
	ms = decodeJSON(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	trURL = ms["TranscodingUrl"].(string)
	if !strings.Contains(trURL, "MaxHeight=1080") || strings.Contains(trURL, "VideoBitrate") || strings.Contains(trURL, "TranscodeReasons") || !strings.Contains(trURL, "AudioStreamIndex=2") {
		t.Fatalf("forced transcode url = %s", trURL)
	}
	master = doRequest(t, app, http.MethodGet, trURL, "", auth)
	if master.Code != http.StatusOK {
		t.Fatalf("forced master status=%d", master.Code)
	}
	mediaLine = jfTestMasterMediaLine(t, master.Body.String())
	sess = app.getSessionAny(jfTestSessionIDFromMediaLine(mediaLine))
	if sess == nil || sess.plan == nil {
		t.Fatal("forced session missing")
	}
	if derefInt(sess.plan.Height) != 1080 || sess.plan.BitrateCapBps != nil || sess.plan.AudioAction != "copy" || derefStr(sess.plan.AudioTrackRef) != "embedded:1" {
		t.Fatalf("forced plan = %+v", sess.plan)
	}
}

func TestM4JellyfinTranscodeUnavailableFallsBackToDirect(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestNoHardware(t, app)
	jfTestSetPolicy(t, app, false)
	jfTestSDRMovie(t, app)
	token, auth := jfTestAuth(t, app, "jf-no-transcode-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)

	rec := doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token+"&MaxStreamingBitrate=3000000", ``, auth)
	ms := decodeJSON(t, rec)["MediaSources"].([]any)[0].(map[string]any)
	if ms["SupportsDirectPlay"] != true || ms["SupportsTranscoding"] != false {
		t.Fatalf("flags = %v", jsonString(ms))
	}
	if _, ok := ms["TranscodingUrl"]; ok {
		t.Fatalf("unexpected TranscodingUrl: %v", ms["TranscodingUrl"])
	}
	master := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/master.m3u8?ApiKey="+token, "", auth)
	if master.Code != http.StatusNotFound || master.Body.Len() != 0 {
		t.Fatalf("master status=%d body=%q", master.Code, master.Body.String())
	}
}

func TestM4JellyfinSubtitlesExternalStreamAndTrackMemory(t *testing.T) {
	app := newAcceptanceTestApp(t)
	dir := t.TempDir()
	content := bytes.Repeat([]byte("V"), 1024)
	path := writeMediaFile(t, dir, "Inception.2010.2160p.mkv", content)
	setFileRow(t, app, 1, path, "mkv")
	sidecarName := "Inception.2010.2160p.chs.default.srt"
	srtGBK := "1\n00:00:01,000 --> 00:00:02,500\n简体中文字幕测试\n\n2\n00:00:03,000 --> 00:00:04,000\n第二行\n\n"
	sidecar := filepath.Join(dir, sidecarName)
	if err := os.WriteFile(sidecar, encodeGBK(t, srtGBK), 0o644); err != nil {
		t.Fatal(err)
	}
	st, _ := os.Stat(sidecar)
	extRaw := `[{"filename":"` + sidecarName + `","format":"srt","language":"chi","title":null,"default":true,"forced":false,"sdh":false,"size_bytes":` + strconv.FormatInt(st.Size(), 10) + `,"file_mtime_ns":` + strconv.FormatInt(st.ModTime().UnixNano(), 10) + `}]`
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET container='mkv', resolution='2160p', video_codec='hevc',
duration_seconds=8880, audio_streams=?, subtitle_streams=?, external_subtitles=?, local_bytes=1 WHERE id=1`,
		`[{"codec":"aac","channels":2,"language":"eng","default":true}]`,
		`[{"codec":"subrip","language":"eng","default":false,"forced":false}]`, extRaw); err != nil {
		t.Fatal(err)
	}
	token, auth := jfTestAuth(t, app, "jf-sub-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)

	info := decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))
	source := info["MediaSources"].([]any)[0].(map[string]any)
	msGUID := source["Id"].(string)
	var subs []map[string]any
	for _, raw := range source["MediaStreams"].([]any) {
		s := raw.(map[string]any)
		if s["Type"] == "Subtitle" {
			subs = append(subs, s)
		}
	}
	if len(subs) != 2 {
		t.Fatalf("subtitle streams = %s", jsonString(subs))
	}
	ext := subs[0]
	if ext["Index"] != float64(0) || ext["IsExternal"] != true || ext["Codec"] != "subrip" || ext["Language"] != "chi" || ext["IsDefault"] != true {
		t.Fatalf("external stream = %s", jsonString(ext))
	}
	if ext["SupportsExternalStream"] != true || ext["IsTextSubtitleStream"] != true {
		t.Fatalf("external flags = %s", jsonString(ext))
	}
	if ext["Path"] != sidecar || ext["DisplayTitle"] != "Chinese - Default - SUBRIP - External" {
		t.Fatalf("external path/title = %v / %v", ext["Path"], ext["DisplayTitle"])
	}
	if ext["DeliveryMethod"] != "External" || ext["IsExternalUrl"] != false {
		t.Fatalf("delivery = %s", jsonString(ext))
	}
	wantURL := "/Videos/" + itemGUID + "/" + msGUID + "/Subtitles/0/0/Stream.srt?ApiKey=" + token
	if ext["DeliveryUrl"] != wantURL {
		t.Fatalf("DeliveryUrl=%v want %s", ext["DeliveryUrl"], wantURL)
	}
	if subs[1]["Index"] != float64(3) || subs[1]["IsExternal"] != false {
		t.Fatalf("embedded stream = %s", jsonString(subs[1]))
	}
	if _, ok := subs[1]["DeliveryMethod"]; ok {
		t.Fatalf("embedded stream has delivery method: %s", jsonString(subs[1]))
	}
	if source["DefaultSubtitleStreamIndex"] != float64(0) || source["DefaultAudioStreamIndex"] != float64(2) {
		t.Fatalf("default tracks audio=%v subtitle=%v", source["DefaultAudioStreamIndex"], source["DefaultSubtitleStreamIndex"])
	}

	got := doRequest(t, app, http.MethodGet, wantURL, "", nil)
	if got.Code != http.StatusOK || !strings.HasPrefix(got.Header().Get("Content-Type"), "application/x-subrip") || !strings.Contains(got.Body.String(), "简体中文字幕测试") {
		t.Fatalf("srt status=%d ct=%q body=%q", got.Code, got.Header().Get("Content-Type"), got.Body.String())
	}
	vtt := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/0/0/Stream.vtt?ApiKey="+token, "", nil)
	if vtt.Code != http.StatusOK || !strings.HasPrefix(vtt.Header().Get("Content-Type"), "text/vtt") || !strings.HasPrefix(vtt.Body.String(), "WEBVTT") || !strings.Contains(vtt.Body.String(), "00:00:01.000 --> 00:00:02.500") || !strings.Contains(vtt.Body.String(), "简体中文字幕测试") {
		t.Fatalf("vtt status=%d ct=%q body=%q", vtt.Code, vtt.Header().Get("Content-Type"), vtt.Body.String())
	}
	ticksless := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/0/Stream.srt?ApiKey="+token+"&format=vtt", "", nil)
	if ticksless.Code != http.StatusOK || !strings.HasPrefix(ticksless.Header().Get("Content-Type"), "text/vtt") {
		t.Fatalf("ticksless status=%d ct=%q", ticksless.Code, ticksless.Header().Get("Content-Type"))
	}
	for _, c := range []struct{ format, ctype, prefix string }{{"subrip", "application/x-subrip", "1\n"}, {"webvtt", "text/vtt", "WEBVTT"}} {
		rec := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/0/Stream."+c.format+"?ApiKey="+token, "", nil)
		if rec.Code != http.StatusOK || !strings.HasPrefix(rec.Header().Get("Content-Type"), c.ctype) || !strings.HasPrefix(rec.Body.String(), c.prefix) || !strings.Contains(rec.Body.String(), "简体中文字幕测试") {
			t.Fatalf("alias %s status=%d ct=%q body=%q", c.format, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
	embedded := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/3/0/Stream.srt?ApiKey="+token, "", nil)
	if embedded.Code != http.StatusNotFound || embedded.Body.Len() != 0 {
		t.Fatalf("embedded status=%d body=%q", embedded.Code, embedded.Body.String())
	}
	noToken := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/0/0/Stream.srt", "", nil)
	if noToken.Code != http.StatusUnauthorized {
		t.Fatalf("no token status=%d", noToken.Code)
	}

	// Track memory roundtrip (embedded subtitle + audio), then explicit off (-1).
	progress := func(body string) {
		rec := doRequest(t, app, http.MethodPost, "/Sessions/Playing/Progress?ApiKey="+token, body, auth)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("progress status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	progress(`{"ItemId":"` + itemGUID + `","MediaSourceId":"` + msGUID + `","PositionTicks":600000000,"AudioStreamIndex":2,"SubtitleStreamIndex":3}`)
	source = decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))["MediaSources"].([]any)[0].(map[string]any)
	if source["DefaultSubtitleStreamIndex"] != float64(3) || source["DefaultAudioStreamIndex"] != float64(2) {
		t.Fatalf("remembered defaults = %v/%v", source["DefaultAudioStreamIndex"], source["DefaultSubtitleStreamIndex"])
	}
	progress(`{"ItemId":"` + itemGUID + `","MediaSourceId":"` + msGUID + `","PositionTicks":1200000000,"SubtitleStreamIndex":-1}`)
	source = decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))["MediaSources"].([]any)[0].(map[string]any)
	if source["DefaultSubtitleStreamIndex"] != float64(-1) {
		t.Fatalf("off not remembered: %v", source["DefaultSubtitleStreamIndex"])
	}

	// Reporting the defaults is not a choice; dangling index is ignored.
	if _, err := app.DB.SQL.Exec(`UPDATE playback_state SET audio_track = NULL, subtitle_track = NULL WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	progress(`{"ItemId":"` + itemGUID + `","MediaSourceId":"` + msGUID + `","PositionTicks":600000000,"AudioStreamIndex":2,"SubtitleStreamIndex":0}`)
	var audioTrack, subTrack *string
	_ = app.DB.SQL.QueryRow(`SELECT audio_track, subtitle_track FROM playback_state WHERE media_item_id = 1`).Scan(&audioTrack, &subTrack)
	if audioTrack != nil || subTrack != nil {
		t.Fatalf("default tracks persisted: %v/%v", derefStr(audioTrack), derefStr(subTrack))
	}
	progress(`{"ItemId":"` + itemGUID + `","MediaSourceId":"` + msGUID + `","PositionTicks":600000000,"SubtitleStreamIndex":99}`)
	source = decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))["MediaSources"].([]any)[0].(map[string]any)
	if source["DefaultSubtitleStreamIndex"] != float64(0) {
		t.Fatalf("dangling index changed default: %v", source["DefaultSubtitleStreamIndex"])
	}

	// Member visibility: family member lacks access to movie library -> 404.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET access_mode = 'restricted' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	member := jfLogin(t, app, "family", "family-pass-1", "jf-sub-member")
	rec := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/0/0/Stream.srt?ApiKey="+member.Token, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member subtitle status=%d", rec.Code)
	}
	adminGet := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+msGUID+"/Subtitles/0/0/Stream.srt?ApiKey="+token, "", nil)
	if adminGet.Code != http.StatusOK {
		t.Fatalf("admin subtitle status=%d", adminGet.Code)
	}
}

func encodeGBK(t *testing.T, text string) []byte {
	t.Helper()
	out, err := simplifiedchinese.GBK.NewEncoder().Bytes([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

func TestM4JellyfinDefaultTracksPolicy(t *testing.T) {
	app := newAcceptanceTestApp(t)
	t.Setenv("TMDB_LANGUAGE", "zh-CN")
	dir := t.TempDir()
	path := writeMediaFile(t, dir, "Inception.2010.2160p.mkv", bytes.Repeat([]byte("V"), 1024))
	setFileRow(t, app, 1, path, "mkv")
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET container='mkv', resolution='2160p', video_codec='hevc',
duration_seconds=8880, audio_streams=?, subtitle_streams=?, external_subtitles='[]', local_bytes=1 WHERE id=1`,
		`[{"codec":"aac","channels":2,"language":"chi","default":true},{"codec":"aac","channels":6,"language":"eng","default":false}]`,
		`[{"codec":"subrip","language":"eng","default":true,"forced":false},{"codec":"subrip","language":"chi","default":false,"forced":false}]`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET original_language = 'en' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	token, auth := jfTestAuth(t, app, "jf-tracks-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	source := decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))["MediaSources"].([]any)[0].(map[string]any)
	if source["DefaultAudioStreamIndex"] != float64(2) || source["DefaultSubtitleStreamIndex"] != float64(4) {
		t.Fatalf("defaults audio=%v subtitle=%v", source["DefaultAudioStreamIndex"], source["DefaultSubtitleStreamIndex"])
	}
	progress := func(body string) {
		rec := doRequest(t, app, http.MethodPost, "/Sessions/Playing/Progress?ApiKey="+token, body, auth)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("progress status=%d body=%s", rec.Code, rec.Body.String())
		}
	}
	progress(`{"ItemId":"` + itemGUID + `","MediaSourceId":"` + source["Id"].(string) + `","PositionTicks":600000000,"AudioStreamIndex":2,"SubtitleStreamIndex":4}`)
	var audioTrack, subTrack *string
	_ = app.DB.SQL.QueryRow(`SELECT audio_track, subtitle_track FROM playback_state WHERE media_item_id = 1`).Scan(&audioTrack, &subTrack)
	if audioTrack != nil || subTrack != nil {
		t.Fatalf("policy defaults persisted: %v/%v", derefStr(audioTrack), derefStr(subTrack))
	}
	progress(`{"ItemId":"` + itemGUID + `","MediaSourceId":"` + source["Id"].(string) + `","PositionTicks":600000000,"AudioStreamIndex":1,"SubtitleStreamIndex":4}`)
	_ = app.DB.SQL.QueryRow(`SELECT audio_track, subtitle_track FROM playback_state WHERE media_item_id = 1`).Scan(&audioTrack, &subTrack)
	if derefStr(audioTrack) != "embedded:0" || subTrack != nil {
		t.Fatalf("dub persistence = %v/%v", derefStr(audioTrack), derefStr(subTrack))
	}
}

func TestM4JellyfinTrickplayFieldAndImageRoute(t *testing.T) {
	app := newAcceptanceTestApp(t)
	dir := t.TempDir()
	path := writeMediaFile(t, dir, "movie.mkv", bytes.Repeat([]byte("V"), 1024))
	setFileRow(t, app, 1, path, "mkv")
	token, auth := jfTestAuth(t, app, "jf-trickplay-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	msGUID := jfGUID(jfKindMediaSource, 1, 0, 0)

	empty := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"?ApiKey="+token, "", auth))
	if tp, ok := empty["Trickplay"].(map[string]any); !ok || len(tp) != 0 {
		t.Fatalf("trickplay before generation = %v", empty["Trickplay"])
	}

	tpDir := app.trickplayDir(1)
	if err := os.MkdirAll(tpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sheets := []string{"sprite_001.jpg", "sprite_002.jpg"}
	for i, name := range sheets {
		data := append([]byte{0xff, 0xd8}, bytes.Repeat([]byte{byte(i)}, 10000)...)
		data = append(data, 0xff, 0xd9)
		if err := os.WriteFile(filepath.Join(tpDir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	idx := map[string]any{"interval_ms": 10000, "tile_width": 320, "tile_height": 180, "columns": 10, "rows": 10, "sheets": sheets, "count": 150}
	raw, _ := json.Marshal(idx)
	if err := os.WriteFile(filepath.Join(tpDir, "index.json"), raw, 0o644); err != nil {
		t.Fatal(err)
	}

	single := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"?ApiKey="+token, "", auth))
	tp, _ := single["Trickplay"].(map[string]any)
	byWidth, _ := tp[msGUID].(map[string]any)
	info, _ := byWidth["320"].(map[string]any)
	if info == nil {
		t.Fatalf("Trickplay manifest = %s", jsonString(single["Trickplay"]))
	}
	if info["Width"] != float64(320) || info["Height"] != float64(180) || info["TileWidth"] != float64(10) || info["TileHeight"] != float64(10) || info["ThumbnailCount"] != float64(150) || info["Interval"] != float64(10000) {
		t.Fatalf("trickplay info = %s", jsonString(info))
	}
	if bw, _ := info["Bandwidth"].(float64); bw <= 0 {
		t.Fatalf("Bandwidth = %v", info["Bandwidth"])
	}
	if ms0, _ := single["MediaSources"].([]any)[0].(map[string]any); ms0 != nil {
		if _, ok := ms0["Trickplay"]; ok {
			t.Errorf("MediaSources has Trickplay")
		}
	}

	users := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Users/Me?ApiKey="+token, "", auth))
	listURL := "/Users/" + users["Id"].(string) + "/Items?ApiKey=" + token + "&IncludeItemTypes=Movie&Recursive=true"
	plain := decodeJSON(t, doRequest(t, app, http.MethodGet, listURL, "", nil))["Items"].([]any)
	if len(plain) == 0 || plain[0].(map[string]any)["Trickplay"] != nil {
		t.Fatalf("plain list unexpectedly has Trickplay: %s", jsonString(plain))
	}
	gated := decodeJSON(t, doRequest(t, app, http.MethodGet, listURL+"&Fields=Trickplay", "", nil))["Items"].([]any)
	found := false
	for _, raw := range gated {
		row := raw.(map[string]any)
		if row["Id"] == itemGUID {
			found = true
			if m, ok := row["Trickplay"].(map[string]any); !ok || len(m) != 1 {
				t.Errorf("gated Trickplay = %v", row["Trickplay"])
			}
		}
	}
	if !found {
		t.Fatalf("movie missing in gated list")
	}

	ok := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/Trickplay/320/1.jpg?ApiKey="+token+"&MediaSourceId="+msGUID, "", nil)
	if ok.Code != http.StatusOK || ok.Header().Get("Content-Type") != "image/jpeg" || ok.Body.Len() == 0 {
		t.Fatalf("tile status=%d ct=%q len=%d", ok.Code, ok.Header().Get("Content-Type"), ok.Body.Len())
	}
	lower := doRequest(t, app, http.MethodGet, "/videos/"+itemGUID+"/trickplay/320/1.jpg?api_key="+token+"&mediasourceid="+msGUID, "", nil)
	if lower.Code != http.StatusOK || !bytes.Equal(lower.Body.Bytes(), ok.Body.Bytes()) {
		t.Fatalf("lowercase tile status=%d", lower.Code)
	}
	defaultTile := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/Trickplay/320/0.jpg?ApiKey="+token, "", nil)
	if defaultTile.Code != http.StatusOK {
		t.Fatalf("default tile status=%d", defaultTile.Code)
	}
	for _, tail := range []string{"320/2.jpg", "480/0.jpg"} {
		rec := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/Trickplay/"+tail+"?ApiKey="+token, "", nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("tile %s status=%d", tail, rec.Code)
		}
	}
	anon := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/Trickplay/320/0.jpg", "", nil)
	if anon.Code != http.StatusUnauthorized {
		t.Errorf("anon tile status=%d", anon.Code)
	}
}

func jfTestActivitySessions(t *testing.T, app *App) []any {
	t.Helper()
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	sessions, _ := data["sessions"].([]any)
	return sessions
}

func TestM4JellyfinStreamActivityPrefetchRestoreAndEnd(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSDRMovie(t, app)
	episodeDir := t.TempDir()
	episodePath := writeMediaFile(t, episodeDir, "Test.Show.S01E01.mkv", bytes.Repeat([]byte("E"), 2048))
	setFileRow(t, app, 2, episodePath, "mkv")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	msGUID := jfGUID(jfKindMediaSource, 1, 0, 0)
	token, auth := jfTestAuth(t, app, "prefetch-device")
	streamURL := "/Videos/" + itemGUID + "/stream?static=true&ApiKey=" + token + "&MediaSourceId=" + msGUID

	// Detail prefetch never creates a playback session.
	head := doRequest(t, app, http.MethodHead, streamURL, "", nil)
	if head.Code != http.StatusOK {
		t.Fatalf("prefetch HEAD status=%d", head.Code)
	}
	prefetch := doRequest(t, app, http.MethodGet, streamURL, "", map[string]string{"Range": "bytes=0-4095"})
	if prefetch.Code != http.StatusPartialContent || prefetch.Body.Len() != 4096 {
		t.Fatalf("prefetch GET status=%d len=%d", prefetch.Code, prefetch.Body.Len())
	}
	if got := jfTestActivitySessions(t, app); len(got) != 0 {
		t.Fatalf("prefetch created sessions: %v", got)
	}
	detail := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"?ApiKey="+token, "", auth))
	if ud := detail["UserData"].(map[string]any); ud["PlayCount"] != float64(0) {
		t.Fatalf("prefetch changed UserData: %v", ud)
	}

	// Real playing start + stream GET shows bytes_sent.
	start := doRequest(t, app, http.MethodPost, "/Sessions/Playing?ApiKey="+token, `{"ItemId":"`+itemGUID+`"}`, auth)
	if start.Code != http.StatusNoContent {
		t.Fatalf("playing start status=%d body=%s", start.Code, start.Body.String())
	}
	playing := doRequest(t, app, http.MethodGet, streamURL, "", map[string]string{"Range": "bytes=0-4095"})
	if playing.Code != http.StatusPartialContent {
		t.Fatalf("playing GET status=%d", playing.Code)
	}
	sessions := jfTestActivitySessions(t, app)
	if len(sessions) != 1 {
		t.Fatalf("playing sessions=%v", sessions)
	}
	sess := sessions[0].(map[string]any)
	if sess["device_id"] != "prefetch-device" || sess["bytes_sent"] != float64(4096) {
		t.Fatalf("playing session=%v", sess)
	}

	// Stopped removes the session; later prefetch GET does not revive it.
	stopped := doRequest(t, app, http.MethodPost, "/Sessions/Playing/Stopped?ApiKey="+token,
		`{"ItemId":"`+itemGUID+`","PositionTicks":9000000000}`, auth)
	if stopped.Code != http.StatusNoContent {
		t.Fatalf("stopped status=%d body=%s", stopped.Code, stopped.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, streamURL, "", map[string]string{"Range": "bytes=0-4095"}); rec.Code != http.StatusPartialContent {
		t.Fatalf("post-stop prefetch status=%d", rec.Code)
	}
	if got := jfTestActivitySessions(t, app); len(got) != 0 {
		t.Fatalf("post-stop prefetch revived sessions: %v", got)
	}

	// Simulated process restart: only same-device same-item GET restores an open log <300s.
	restoreToken, restoreAuth := jfTestAuth(t, app, "restore-device")
	restoreURL := "/Videos/" + itemGUID + "/stream?static=true&ApiKey=" + restoreToken + "&MediaSourceId=" + msGUID
	if rec := doRequest(t, app, http.MethodPost, "/Sessions/Playing?ApiKey="+restoreToken, `{"ItemId":"`+itemGUID+`"}`, restoreAuth); rec.Code != http.StatusNoContent {
		t.Fatalf("restore start status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodPost, "/Sessions/Playing/Progress?ApiKey="+restoreToken,
		`{"ItemId":"`+itemGUID+`","PositionTicks":900000000,"IsPaused":false}`, restoreAuth); rec.Code != http.StatusNoContent {
		t.Fatalf("restore progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	before := jfTestActivitySessions(t, app)
	if len(before) != 1 {
		t.Fatalf("before restart sessions=%v", before)
	}
	startedAtBefore := before[0].(map[string]any)["started_at"].(string)
	app.playActivity.reset()
	if got := jfTestActivitySessions(t, app); len(got) != 0 {
		t.Fatalf("reset activity sessions=%v", got)
	}
	if rec := doRequest(t, app, http.MethodHead, restoreURL, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("restore HEAD status=%d", rec.Code)
	}
	if got := jfTestActivitySessions(t, app); len(got) != 0 {
		t.Fatalf("HEAD restored session: %v", got)
	}
	other := jfLogin(t, app, "admin", "s3cret-pass", "other-device")
	otherURL := "/Videos/" + itemGUID + "/stream?static=true&ApiKey=" + other.Token + "&MediaSourceId=" + msGUID
	if rec := doRequest(t, app, http.MethodGet, otherURL, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("other device GET status=%d", rec.Code)
	}
	episodeGUID := jfGUID(jfKindEpisode, 2, 1, 1)
	if rec := doRequest(t, app, http.MethodGet, "/Videos/"+episodeGUID+"/stream?static=true&ApiKey="+restoreToken, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("other item GET status=%d", rec.Code)
	}
	if got := jfTestActivitySessions(t, app); len(got) != 0 {
		t.Fatalf("other device/item restored session: %v", got)
	}
	if rec := doRequest(t, app, http.MethodGet, restoreURL, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("restore GET status=%d", rec.Code)
	}
	restored := jfTestActivitySessions(t, app)
	if len(restored) != 1 {
		t.Fatalf("restored sessions=%v", restored)
	}
	row := restored[0].(map[string]any)
	if row["device_id"] != "restore-device" || row["position_ms"] != float64(90000) || row["bytes_sent"] != float64(4096) {
		t.Fatalf("restored session=%v", row)
	}
	if delta := row["started_at"].(string); delta != startedAtBefore {
		t0, e0 := time.Parse(time.RFC3339Nano, startedAtBefore)
		t1, e1 := time.Parse(time.RFC3339Nano, delta)
		if e0 != nil || e1 != nil || t1.Sub(t0).Abs() > time.Second {
			t.Fatalf("restored started_at=%q want ~%q", delta, startedAtBefore)
		}
	}

	// A stale open log is not restored.
	old := time.Now().Add(-400 * time.Second).UTC().Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE playback_log SET last_seen_at = ? WHERE device_id = 'restore-device'`, old); err != nil {
		t.Fatal(err)
	}
	app.playActivity.reset()
	if rec := doRequest(t, app, http.MethodGet, restoreURL, "", nil); rec.Code != http.StatusOK {
		t.Fatalf("stale restore GET status=%d", rec.Code)
	}
	if got := jfTestActivitySessions(t, app); len(got) != 0 {
		t.Fatalf("stale log restored session: %v", got)
	}

	// Admin end refuses subsequent stream access with the documented text.
	endToken, endAuth := jfTestAuth(t, app, "ended-device")
	endURL := "/Videos/" + itemGUID + "/stream?static=true&ApiKey=" + endToken + "&MediaSourceId=" + msGUID
	if rec := doRequest(t, app, http.MethodPost, "/Sessions/Playing?ApiKey="+endToken, `{"ItemId":"`+itemGUID+`"}`, endAuth); rec.Code != http.StatusNoContent {
		t.Fatalf("ended start status=%d", rec.Code)
	}
	admin := adminCookies(t, app)
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/activity/sessions/ended-device/end", "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("end device status=%d body=%s", rec.Code, rec.Body.String())
	}
	ended := doRequest(t, app, http.MethodGet, endURL, "", nil)
	if ended.Code != http.StatusBadRequest || ended.Body.String() != "播放已被管理员结束" {
		t.Fatalf("ended stream status=%d body=%q", ended.Code, ended.Body.String())
	}
}

func TestM4JellyfinPlaystateMarksAndProgress(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSDRMovie(t, app)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds = 12000 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	token, auth := jfTestAuth(t, app, "playstate-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	progress := func(path, body string) *httptest.ResponseRecorder {
		return doRequest(t, app, http.MethodPost, path+"?ApiKey="+token, body, auth)
	}
	// 150 min of a 200 min file is 75%: keep resume point, not played.
	if rec := progress("/Sessions/Playing/Progress", `{"ItemId":"`+itemGUID+`","PositionTicks":90000000000}`); rec.Code != http.StatusNoContent {
		t.Fatalf("progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	var pos, played int64
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, played FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&pos, &played); err != nil {
		t.Fatal(err)
	}
	if pos != 9000000 || played != 0 {
		t.Fatalf("progress state pos=%d played=%d", pos, played)
	}
	// Unparsable stopped position keeps the resume point.
	if rec := progress("/Sessions/Playing/Stopped", `{"ItemId":"`+itemGUID+`","PositionTicks":"not-a-number"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("bad stopped status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, played FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&pos, &played); err != nil {
		t.Fatal(err)
	}
	if pos != 9000000 || played != 0 {
		t.Fatalf("bad stopped state pos=%d played=%d", pos, played)
	}
	// Float string ticks parse and persist.
	if rec := progress("/Sessions/Playing/Stopped", `{"ItemId":"`+itemGUID+`","PositionTicks":"15000000000.0"}`); rec.Code != http.StatusNoContent {
		t.Fatalf("float stopped status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, played FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&pos, &played); err != nil {
		t.Fatal(err)
	}
	if pos != 1500000 || played != 0 {
		t.Fatalf("float stopped state pos=%d played=%d", pos, played)
	}

	// Favorite / played mark endpoints share playback_state.
	if rec := progress("/UserFavoriteItems/"+itemGUID, ``); rec.Code != http.StatusOK {
		t.Fatalf("favorite POST status=%d body=%s", rec.Code, rec.Body.String())
	}
	var fav int64
	_ = app.DB.SQL.QueryRow(`SELECT is_favorite FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&fav)
	if fav != 1 {
		t.Fatalf("favorite not persisted: %d", fav)
	}
	item := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"?ApiKey="+token, "", auth))
	if item["UserData"].(map[string]any)["IsFavorite"] != true {
		t.Fatalf("UserData favorite = %v", item["UserData"])
	}
	if rec := doRequest(t, app, http.MethodDelete, "/UserFavoriteItems/"+itemGUID+"?ApiKey="+token, "", auth); rec.Code != http.StatusOK {
		t.Fatalf("favorite DELETE status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = app.DB.SQL.QueryRow(`SELECT is_favorite FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&fav)
	if fav != 0 {
		t.Fatalf("favorite not cleared: %d", fav)
	}
	if rec := progress("/UserPlayedItems/"+itemGUID, ``); rec.Code != http.StatusOK {
		t.Fatalf("played POST status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = app.DB.SQL.QueryRow(`SELECT played FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&played)
	if played != 1 {
		t.Fatalf("played not persisted: %d", played)
	}
	if rec := doRequest(t, app, http.MethodDelete, "/UserPlayedItems/"+itemGUID+"?ApiKey="+token, "", auth); rec.Code != http.StatusOK {
		t.Fatalf("played DELETE status=%d body=%s", rec.Code, rec.Body.String())
	}
	_ = app.DB.SQL.QueryRow(`SELECT played FROM playback_state WHERE media_item_id = 1 AND member_id = 0`).Scan(&played)
	if played != 0 {
		t.Fatalf("played not cleared: %d", played)
	}

	// Reports on invisible libraries are dropped without writing state.
	if _, err := app.DB.SQL.Exec(`DELETE FROM playback_state WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library SET access_mode = 'selected', admin_visible = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	progress("/Sessions/Playing", `{"ItemId":"`+itemGUID+`"}`)
	progress("/Sessions/Playing/Progress", `{"ItemId":"`+itemGUID+`","PositionTicks":600000000}`)
	progress("/Sessions/Playing/Stopped", `{"ItemId":"`+itemGUID+`"}`)
	progress("/PlayingItems/"+itemGUID, ``)
	if rec := doRequest(t, app, http.MethodDelete, "/PlayingItems/"+itemGUID+"?ApiKey="+token, "", auth); rec.Code != http.StatusNoContent {
		t.Fatalf("PlayingItems DELETE status=%d", rec.Code)
	}
	var count int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM playback_state WHERE media_item_id = 1`).Scan(&count)
	if count != 0 {
		t.Fatalf("invisible library wrote playback_state rows: %d", count)
	}
}

func jfTestSeedPersons(t *testing.T, app *App) {
	t.Helper()
	now := "2026-01-01 00:00:00.000000"
	stmts := []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO person (created_at, updated_at, id, tmdb_person_id, name, original_name, profile_path)
VALUES (?, ?, 1, 101, '莱昂纳多·迪卡普里奥', 'Leonardo DiCaprio', '/p1.jpg')`, []any{now, now}},
		{`INSERT INTO person (created_at, updated_at, id, tmdb_person_id, name, original_name, profile_path)
VALUES (?, ?, 2, 102, '克里斯托弗·诺兰', 'Christopher Nolan', '/p2.jpg')`, []any{now, now}},
		{`INSERT INTO person (created_at, updated_at, id, tmdb_person_id, name, original_name, profile_path)
VALUES (?, ?, 3, 103, '约瑟夫·高登-莱维特', 'Joseph Gordon-Levitt', '/p3.jpg')`, []any{now, now}},
		{`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 1, 1, 1, 'cast', 'Dom Cobb', 1)`, []any{now, now}},
		{`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 2, 1, 2, 'director', NULL, 0)`, []any{now, now}},
		{`INSERT INTO media_item_person (created_at, updated_at, id, media_item_id, person_id, department, character, credit_order)
VALUES (?, ?, 3, 1, 3, 'cast', 'Arthur', 2)`, []any{now, now}},
	}
	for _, st := range stmts {
		if _, err := app.DB.SQL.Exec(st.sql, st.args...); err != nil {
			t.Fatal(err)
		}
	}
}

func TestM4JellyfinPersonsAndSearchHints(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSeedPersons(t, app)
	token, _ := jfTestAuth(t, app, "persons-device")
	movieGUID := jfGUID(jfKindItem, 1, 0, 0)
	movieLibGUID := jfGUID(jfKindLibrary, 1, 0, 0)
	tvLibGUID := jfGUID(jfKindLibrary, 2, 0, 0)

	all := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token, "", nil))
	if all["TotalRecordCount"] != float64(3) {
		t.Fatalf("persons total=%v", all["TotalRecordCount"])
	}
	for _, raw := range all["Items"].([]any) {
		if raw.(map[string]any)["Type"] != "Person" {
			t.Fatalf("person type=%v", raw)
		}
	}
	leo := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&searchTerm="+url.QueryEscape("迪卡普里奥"), "", nil))
	if leo["TotalRecordCount"] != float64(1) {
		t.Fatalf("leo total=%v", leo["TotalRecordCount"])
	}
	dto := leo["Items"].([]any)[0].(map[string]any)
	if dto["Name"] != "莱昂纳多·迪卡普里奥" || dto["OriginalTitle"] != "Leonardo DiCaprio" || dto["MediaType"] != "Unknown" || dto["IsFolder"] != false {
		t.Fatalf("person dto=%s", jsonString(dto))
	}
	if len(dto["Id"].(string)) != 32 {
		t.Fatalf("person id=%v", dto["Id"])
	}
	if tags, _ := dto["ImageTags"].(map[string]any); tags["Primary"] == "" || tags["Primary"] == nil {
		t.Fatalf("person image tags=%v", dto["ImageTags"])
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&searchTerm=Nolan", "", nil)); got["TotalRecordCount"] != float64(0) {
		t.Fatalf("original name matched /Persons: %v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&personTypes=Director", "", nil)); got["TotalRecordCount"] != float64(1) {
		t.Fatalf("directors=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&personTypes=Actor", "", nil)); got["TotalRecordCount"] != float64(2) {
		t.Fatalf("actors=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&personTypes=Composer", "", nil)); got["TotalRecordCount"] != float64(3) {
		t.Fatalf("unknown person type filtered=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&excludePersonTypes=Director", "", nil)); got["TotalRecordCount"] != float64(2) {
		t.Fatalf("exclude director=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&appearsInItemId="+movieGUID, "", nil)); got["TotalRecordCount"] != float64(3) {
		t.Fatalf("appears in movie=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&parentId="+movieLibGUID, "", nil)); got["TotalRecordCount"] != float64(3) {
		t.Fatalf("movie lib persons=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&parentId="+tvLibGUID, "", nil)); got["TotalRecordCount"] != float64(0) {
		t.Fatalf("tv lib persons=%v", got)
	}
	page := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&startIndex=1&limit=1", "", nil))
	if page["TotalRecordCount"] != float64(3) || page["StartIndex"] != float64(1) || len(page["Items"].([]any)) != 1 {
		t.Fatalf("person paging=%v", page)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&nameStartsWith="+url.QueryEscape("克"), "", nil)); got["TotalRecordCount"] != float64(1) {
		t.Fatalf("name starts with=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&isFavorite=true", "", nil)); got["TotalRecordCount"] != float64(0) || len(got["Items"].([]any)) != 0 {
		t.Fatalf("favorite persons=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Persons?ApiKey="+token+"&SearchTerm="+url.QueryEscape("诺兰")+"&Limit=5", "", nil)); got["TotalRecordCount"] != float64(1) {
		t.Fatalf("pascal query persons=%v", got)
	}
	byName := doRequest(t, app, http.MethodGet, "/Persons/"+url.PathEscape("克里斯托弗·诺兰")+"?ApiKey="+token, "", nil)
	if byName.Code != http.StatusOK || decodeJSON(t, byName)["Name"] != "克里斯托弗·诺兰" {
		t.Fatalf("person by name status=%d body=%s", byName.Code, byName.Body.String())
	}
	for _, name := range []string{"诺兰", "查无此人"} {
		rec := doRequest(t, app, http.MethodGet, "/Persons/"+url.PathEscape(name)+"?ApiKey="+token, "", nil)
		if rec.Code != http.StatusNotFound || rec.Body.Len() != 0 {
			t.Errorf("person %q status=%d body=%q", name, rec.Code, rec.Body.String())
		}
	}
	if rec := doRequest(t, app, http.MethodGet, "/Persons", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous persons status=%d", rec.Code)
	}

	// Search hints.
	if rec := doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token, "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("missing hint term status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm=%20%20", "", nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("blank hint term status=%d", rec.Code)
	}
	movieHints := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("某电影"), "", nil))
	if movieHints["TotalRecordCount"] != float64(1) {
		t.Fatalf("movie hints=%v", movieHints)
	}
	hint := movieHints["SearchHints"].([]any)[0].(map[string]any)
	if hint["Name"] != "某电影" || hint["Type"] != "Movie" || hint["ItemId"] != hint["Id"] {
		t.Fatalf("movie hint=%s", jsonString(hint))
	}
	episodeHints := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm=E1", "", nil))
	if episodeHints["TotalRecordCount"] != float64(1) {
		t.Fatalf("episode hints=%v", episodeHints)
	}
	eh := episodeHints["SearchHints"].([]any)[0].(map[string]any)
	if eh["Type"] != "Episode" || eh["IndexNumber"] != float64(1) || eh["ParentIndexNumber"] != float64(1) || eh["Series"] != "测试剧集" {
		t.Fatalf("episode hint=%s", jsonString(eh))
	}
	peopleHints := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("诺兰"), "", nil))
	if peopleHints["TotalRecordCount"] != float64(1) || peopleHints["SearchHints"].([]any)[0].(map[string]any)["Type"] != "Person" {
		t.Fatalf("person hints=%v", peopleHints)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("诺兰")+"&includePeople=false", "", nil)); got["TotalRecordCount"] != float64(0) {
		t.Fatalf("includePeople=false=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("某电影")+"&includeMedia=false", "", nil)); got["TotalRecordCount"] != float64(0) {
		t.Fatalf("includeMedia=false=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("某电影")+"&includeItemTypes=Episode", "", nil)); got["TotalRecordCount"] != float64(0) {
		t.Fatalf("includeItemTypes narrowed wrong: %v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("某电影")+"&parentId="+movieLibGUID, "", nil)); got["TotalRecordCount"] != float64(1) {
		t.Fatalf("parent scoped hints=%v", got)
	}
	if got := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Search/Hints?ApiKey="+token+"&searchTerm="+url.QueryEscape("某电影")+"&parentId="+tvLibGUID, "", nil)); got["TotalRecordCount"] != float64(0) {
		t.Fatalf("parent tv hints=%v", got)
	}
	if rec := doRequest(t, app, http.MethodGet, "/Search/Hints?searchTerm=x", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous hints status=%d", rec.Code)
	}
	// /Items search includes episode names when Episode is requested.
	items := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&searchTerm=E1&recursive=true&includeItemTypes=Episode", "", nil))["Items"].([]any)
	foundEpisode := false
	for _, raw := range items {
		if raw.(map[string]any)["Type"] == "Episode" {
			foundEpisode = true
		}
	}
	if !foundEpisode {
		t.Fatalf("episode name not searchable in /Items: %v", items)
	}
}

func jfTestSeedCollections(t *testing.T, app *App) {
	t.Helper()
	now := "2026-01-01 00:00:00.000000"
	allRules := `[{"field":"genres","op":"any_of","values":[]}]`
	emptyRules := `[{"field":"genres","op":"any_of","values":[999999]}]`
	rows := []struct {
		id       int
		name     string
		library  int
		rules    string
		position int
	}{
		{1, "全部电影", 1, allRules, 0},
		{2, "乙", 1, allRules, 1},
		{3, "甲", 1, allRules, 2},
		{4, "剧集侧", 2, allRules, 3},
		{5, "空的", 1, emptyRules, 4},
	}
	for _, row := range rows {
		if _, err := app.DB.SQL.Exec(`INSERT INTO collection
(id, name, library_id, rules, sort, visibility, member_id, position, created_at, updated_at, hidden, created_by_member_id)
VALUES (?, ?, ?, ?, 'title', 'household', 0, ?, ?, ?, 0, 0)`,
			row.id, row.name, row.library, row.rules, row.position, now, now); err != nil {
			t.Fatal(err)
		}
	}
}

func TestM4JellyfinCollectionsVirtualLibrariesAndBoxsets(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestSeedCollections(t, app)
	token, auth := jfTestAuth(t, app, "collections-device")
	movieGUID := jfGUID(jfKindItem, 1, 0, 0)
	movieLibGUID := jfGUID(jfKindLibrary, 1, 0, 0)
	collectionViewGUID := jfGUID(jfKindCollectionView, 1, 0, 0)
	collectionGUID := jfGUID(jfKindCollection, 1, 0, 0)
	collectionsViewGUID := jfGUID(jfKindFixed, jfFixedCollectionsID, 0, 0)
	rootGUID := jfGUID(jfKindFixed, jfFixedRootID, 0, 0)

	viewIDs := func() map[string]map[string]any {
		views := decodeJSON(t, doRequest(t, app, http.MethodGet, "/UserViews?ApiKey="+token, "", nil))["Items"].([]any)
		out := map[string]map[string]any{}
		for _, raw := range views {
			v := raw.(map[string]any)
			out[v["Id"].(string)] = v
		}
		return out
	}
	if _, ok := viewIDs()[collectionViewGUID]; ok {
		t.Fatalf("unpinned collection appeared in UserViews")
	}
	if _, ok := viewIDs()[collectionsViewGUID]; !ok {
		t.Fatalf("collections view missing with non-empty collections")
	}
	prefs := `{"home":{"rows":[{"id":"row:c1","collection_id":1},{"id":"row:c5","collection_id":5},{"id":"row:c2","collection_id":2,"hidden":true}]}}`
	if err := app.Store.SetRaw(context.Background(), "ui.preferences", prefs); err != nil {
		t.Fatal(err)
	}
	views := viewIDs()
	view := views[collectionViewGUID]
	if view == nil {
		t.Fatalf("pinned collection missing from UserViews: %v", views)
	}
	if view["Type"] != "CollectionFolder" || view["IsFolder"] != true || view["Name"] != "全部电影" || view["ParentId"] != rootGUID || view["CollectionType"] != "movies" || view["ChildCount"] != float64(1) {
		t.Fatalf("virtual library view=%s", jsonString(view))
	}
	if tags, _ := view["ImageTags"].(map[string]any); tags["Primary"] == nil {
		t.Fatalf("virtual library cover tag missing: %v", view["ImageTags"])
	}
	if _, ok := views[jfGUID(jfKindCollectionView, 5, 0, 0)]; ok {
		t.Fatalf("empty pinned collection appeared in UserViews")
	}
	if _, ok := views[jfGUID(jfKindCollectionView, 2, 0, 0)]; ok {
		t.Fatalf("hidden pinned collection appeared in UserViews")
	}
	detail := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+collectionViewGUID+"?ApiKey="+token, "", auth))
	if detail["Type"] != "CollectionFolder" || detail["Name"] != "全部电影" || detail["ParentId"] != rootGUID {
		t.Fatalf("virtual library detail=%s", jsonString(detail))
	}
	virtualItems := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionViewGUID, "", auth))["Items"].([]any)
	boxsetItems := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionGUID, "", auth))["Items"].([]any)
	if len(virtualItems) != 1 || len(boxsetItems) != 1 || virtualItems[0].(map[string]any)["Id"] != movieGUID || boxsetItems[0].(map[string]any)["Id"] != movieGUID {
		t.Fatalf("virtual/boxset members virtual=%v boxset=%v", virtualItems, boxsetItems)
	}
	me := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Users/Me?ApiKey="+token, "", auth))
	folders := me["Policy"].(map[string]any)["EnabledFolders"].([]any)
	foundVirtual, foundLibrary := false, false
	for _, raw := range folders {
		if raw == collectionViewGUID {
			foundVirtual = true
		}
		if raw == movieLibGUID {
			foundLibrary = true
		}
	}
	if !foundVirtual || !foundLibrary {
		t.Fatalf("EnabledFolders=%v", folders)
	}
	vfRec := doRequest(t, app, http.MethodGet, "/Library/VirtualFolders?ApiKey="+token, "", auth)
	var vfList []map[string]any
	if err := json.Unmarshal(vfRec.Body.Bytes(), &vfList); err != nil {
		t.Fatalf("decode virtual folders: %v body=%s", err, vfRec.Body.String())
	}
	vf := map[string]map[string]any{}
	for _, row := range vfList {
		vf[row["ItemId"].(string)] = row
	}
	if info := vf[collectionViewGUID]; info == nil || len(info["Locations"].([]any)) != 0 || info["RefreshStatus"] != "Idle" {
		t.Fatalf("virtual folder info=%v", vf[collectionViewGUID])
	}
	groupingRec := doRequest(t, app, http.MethodGet, "/UserViews/GroupingOptions?ApiKey="+token, "", nil)
	var grouping []map[string]any
	if err := json.Unmarshal(groupingRec.Body.Bytes(), &grouping); err != nil {
		t.Fatalf("decode grouping options: %v body=%s", err, groupingRec.Body.String())
	}
	foundGroup := false
	for _, raw := range grouping {
		if raw["Id"] == collectionViewGUID {
			foundGroup = true
		}
	}
	if !foundGroup {
		t.Fatalf("virtual library missing from GroupingOptions: %v", grouping)
	}
	scopedRec := doRequest(t, app, http.MethodGet, "/Items/Latest?ApiKey="+token+"&parentId="+collectionViewGUID+"&limit=50", "", nil)
	var scopedLatest []map[string]any
	if err := json.Unmarshal(scopedRec.Body.Bytes(), &scopedLatest); err != nil {
		t.Fatalf("decode scoped latest: %v body=%s", err, scopedRec.Body.String())
	}
	scopedIDs := map[string]bool{}
	for _, raw := range scopedLatest {
		scopedIDs[raw["Id"].(string)] = true
	}
	if !scopedIDs[movieGUID] || len(scopedIDs) != 1 {
		t.Fatalf("scoped latest=%v", scopedIDs)
	}
	everythingRec := doRequest(t, app, http.MethodGet, "/Items/Latest?ApiKey="+token+"&limit=50", "", nil)
	var everythingLatest []map[string]any
	if err := json.Unmarshal(everythingRec.Body.Bytes(), &everythingLatest); err != nil {
		t.Fatalf("decode latest: %v body=%s", err, everythingRec.Body.String())
	}
	if len(everythingLatest) <= len(scopedLatest) {
		t.Fatalf("unscoped latest not larger: %v", everythingLatest)
	}

	// Boxset view and entries.
	listed := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionsViewGUID, "", auth))["Items"].([]any)
	byID := map[string]map[string]any{}
	names := []string{}
	for _, raw := range listed {
		row := raw.(map[string]any)
		byID[row["Id"].(string)] = row
		names = append(names, row["Name"].(string))
	}
	boxset := byID[collectionGUID]
	if boxset == nil || boxset["Type"] != "BoxSet" || boxset["IsFolder"] != true || boxset["ChildCount"] != float64(1) {
		t.Fatalf("boxset row=%v", boxset)
	}
	if _, ok := boxset["CollectionType"]; ok {
		t.Fatalf("boxset carries CollectionType: %v", boxset)
	}
	if len(listed) != 5 {
		t.Fatalf("collections view rows=%v", names)
	}
	favoritesGUID := jfGUID(jfKindCollection, jfBuiltinFavoritesID(1), 0, 0)
	favoritesRow := byID[favoritesGUID]
	if favoritesRow == nil || favoritesRow["Name"] != "我的收藏" || favoritesRow["Type"] != "BoxSet" || favoritesRow["ChildCount"] != float64(1) {
		t.Fatalf("builtin favorites row=%v", favoritesRow)
	}
	favoritesDetail := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+favoritesGUID+"?ApiKey="+token, "", auth))
	if favoritesDetail["Type"] != "BoxSet" || favoritesDetail["Name"] != "我的收藏" || favoritesDetail["ParentId"] != collectionsViewGUID {
		t.Fatalf("builtin favorites detail=%s", jsonString(favoritesDetail))
	}
	favoritesChildren := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+favoritesGUID, "", auth))["Items"].([]any)
	if len(favoritesChildren) != 1 || favoritesChildren[0].(map[string]any)["Id"] != movieGUID {
		t.Fatalf("builtin favorites children=%v", favoritesChildren)
	}
	for _, raw := range listed {
		if raw.(map[string]any)["Name"] == "空的" {
			t.Fatalf("empty collection listed")
		}
	}
	boxsetDetail := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+collectionGUID+"?ApiKey="+token, "", auth))
	if boxsetDetail["Type"] != "BoxSet" || boxsetDetail["Name"] != "全部电影" || boxsetDetail["ParentId"] != collectionsViewGUID {
		t.Fatalf("boxset detail=%s", jsonString(boxsetDetail))
	}
	rootBoxsets := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&IncludeItemTypes=BoxSet&Recursive=true", "", auth))["Items"].([]any)
	if len(rootBoxsets) != 5 {
		t.Fatalf("root BoxSet list=%v", rootBoxsets)
	}
	underMovie := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+movieLibGUID+"&IncludeItemTypes=BoxSet", "", auth))["Items"].([]any)
	movieBoxIDs := map[string]bool{}
	for _, raw := range underMovie {
		movieBoxIDs[raw.(map[string]any)["Id"].(string)] = true
	}
	if !movieBoxIDs[jfGUID(jfKindCollection, 2, 0, 0)] || movieBoxIDs[jfGUID(jfKindCollection, 4, 0, 0)] {
		t.Fatalf("library-scoped boxsets=%v", movieBoxIDs)
	}
	asc := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionsViewGUID+"&SortBy=SortName&SortOrder=Ascending", "", auth))["Items"].([]any)
	var ascNames []string
	for _, raw := range asc {
		ascNames = append(ascNames, raw.(map[string]any)["Name"].(string))
	}
	for i := 1; i < len(ascNames); i++ {
		if strings.ToLower(ascNames[i-1]) > strings.ToLower(ascNames[i]) {
			t.Fatalf("ascending sort broken: %v", ascNames)
		}
	}
	desc := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionsViewGUID+"&SortBy=SortName&SortOrder=Descending", "", auth))["Items"].([]any)
	if len(desc) != len(asc) || desc[0].(map[string]any)["Name"] != asc[len(asc)-1].(map[string]any)["Name"] {
		t.Fatalf("descending sort broken: %v", desc)
	}
	page := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionsViewGUID+"&Limit=2", "", auth))
	if len(page["Items"].([]any)) != 2 || page["TotalRecordCount"] != float64(5) {
		t.Fatalf("boxset paging=%v", page)
	}
	// Unpinning hides the view but keeps the stored deep link reachable.
	if err := app.Store.SetRaw(context.Background(), "ui.preferences", `{"home":{"rows":[]}}`); err != nil {
		t.Fatal(err)
	}
	if _, ok := viewIDs()[collectionViewGUID]; ok {
		t.Fatalf("unpinned collection still in UserViews")
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+collectionViewGUID+"?ApiKey="+token, "", auth); rec.Code != http.StatusOK {
		t.Fatalf("unpinned detail status=%d", rec.Code)
	}
}

func TestM4JellyfinMediaSegmentsDownloadAndActiveEncodings(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestNoHardware(t, app)
	jfTestSetPolicy(t, app, true)
	jfTestSDRMovie(t, app)
	token, auth := jfTestAuth(t, app, "segments-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	episodeGUID := jfGUID(jfKindEpisode, 2, 1, 1)

	if _, err := app.DB.SQL.Exec(`UPDATE library SET detect_media_segments = 1 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_segment
(created_at, updated_at, library_file_id, fingerprint_status, source_size, algo_version, segments)
VALUES ('2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 2, 'ok', 1048576, 10, ?)`,
		`[{"type":"intro","start_ms":1000,"end_ms":5000},{"type":"outro","start_ms":60000,"end_ms":65000}]`); err != nil {
		t.Fatal(err)
	}
	segs := decodeJSON(t, doRequest(t, app, http.MethodGet, "/MediaSegments/"+episodeGUID+"?ApiKey="+token, "", nil))
	if segs["TotalRecordCount"] != float64(2) {
		t.Fatalf("segments=%v", segs)
	}
	segItems := segs["Items"].([]any)
	if segItems[0].(map[string]any)["Type"] != "Intro" || segItems[0].(map[string]any)["StartTicks"] != float64(10000000) || segItems[1].(map[string]any)["Type"] != "Outro" {
		t.Fatalf("segment items=%v", segItems)
	}
	filtered := decodeJSON(t, doRequest(t, app, http.MethodGet, "/MediaSegments/"+episodeGUID+"?ApiKey="+token+"&includeSegmentTypes=Intro", "", nil))
	if filtered["TotalRecordCount"] != float64(1) {
		t.Fatalf("filtered segments=%v", filtered)
	}
	movieSegs := decodeJSON(t, doRequest(t, app, http.MethodGet, "/MediaSegments/"+itemGUID+"?ApiKey="+token, "", nil))
	if movieSegs["TotalRecordCount"] != float64(0) {
		t.Fatalf("movie segments=%v", movieSegs)
	}
	if rec := doRequest(t, app, http.MethodGet, "/MediaSegments/"+episodeGUID, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous segments status=%d", rec.Code)
	}

	// Download/File routes serve local bytes and reject anonymous/disc.
	dl := doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"/Download?ApiKey="+token, "", nil)
	if dl.Code != http.StatusOK || dl.Body.Len() != 4096 || !strings.HasPrefix(dl.Header().Get("Content-Disposition"), "attachment;") {
		t.Fatalf("download status=%d len=%d disp=%q", dl.Code, dl.Body.Len(), dl.Header().Get("Content-Disposition"))
	}
	part := doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"/File?ApiKey="+token, "", map[string]string{"Range": "bytes=0-3"})
	if part.Code != http.StatusPartialContent || part.Body.String() != "HHHH" {
		t.Fatalf("file range status=%d body=%q", part.Code, part.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"/Download", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous download status=%d", rec.Code)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET container = 'bluray' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"/Download?ApiKey="+token, "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("disc download status=%d", rec.Code)
	}
	jfTestSDRMovie(t, app)

	// ActiveEncodings with playSessionId stops only that transcode session.
	info := decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token,
		`{"DeviceProfile":{"MaxStreamingBitrate":3000000}}`, auth))
	ms := info["MediaSources"].([]any)[0].(map[string]any)
	trURL := ms["TranscodingUrl"].(string)
	master := doRequest(t, app, http.MethodGet, trURL, "", auth)
	if master.Code != http.StatusOK {
		t.Fatalf("master status=%d body=%s", master.Code, master.Body.String())
	}
	sessionID := jfTestSessionIDFromMediaLine(jfTestMasterMediaLine(t, master.Body.String()))
	if app.getSessionAny(sessionID) == nil {
		t.Fatal("transcode session missing")
	}
	stop := doRequest(t, app, http.MethodDelete, "/Videos/ActiveEncodings?ApiKey="+token+"&playSessionId="+info["PlaySessionId"].(string), "", auth)
	if stop.Code != http.StatusNoContent {
		t.Fatalf("active encodings status=%d body=%s", stop.Code, stop.Body.String())
	}
	if app.getSessionAny(sessionID) != nil {
		t.Fatal("ActiveEncodings did not stop session")
	}
}

func jfTestMakeDisc(t *testing.T, dir, name string, clips [][3]any) string {
	t.Helper()
	disc := filepath.Join(dir, name)
	for _, sub := range []string{"BDMV/PLAYLIST", "BDMV/STREAM"} {
		if err := os.MkdirAll(filepath.Join(disc, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, clip := range clips {
		clipID := clip[0].(string)
		if err := os.WriteFile(filepath.Join(disc, "BDMV", "STREAM", clipID+".m2ts"), bytes.Repeat([]byte("M2TS-BYTES"), 100), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	items := make([][3]any, len(clips))
	for i, clip := range clips {
		items[i] = [3]any{clip[0], clip[1], clip[2]}
	}
	if err := os.WriteFile(filepath.Join(disc, "BDMV", "PLAYLIST", "00001.mpls"), m4MPLS(items...), 0o644); err != nil {
		t.Fatal(err)
	}
	return disc
}

func TestM4JellyfinDiscSingleAndMultiClip(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestNoHardware(t, app)
	jfTestSetPolicy(t, app, true)
	dir := t.TempDir()
	token, auth := jfTestAuth(t, app, "disc-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)
	msGUID := jfGUID(jfKindMediaSource, 1, 0, 0)
	setDisc := func(path string) {
		setFileRow(t, app, 1, path, "bluray")
		if _, err := app.DB.SQL.Exec(`UPDATE library_file
SET resolution='2160p', video_codec='hevc', hdr='HDR10', bit_depth=10, duration_seconds=120,
    bit_rate=1500000000, audio_streams=?, subtitle_streams='[]', external_subtitles='[]', local_bytes=1,
    disc_playlist='{"playlist":"00001.mpls"}'
WHERE id=1`,
			`[{"codec":"truehd","channels":8,"language":"eng","default":true},{"codec":"ac3","channels":6,"language":"chi","default":false}]`); err != nil {
			t.Fatal(err)
		}
	}

	single := jfTestMakeDisc(t, dir, "Single (2021)", [][3]any{{"00001", uint32(45000 * 10), uint32(45000 * 130)}})
	setDisc(single)
	item := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"?ApiKey="+token, "", auth))
	if item["Container"] != "m2ts" || item["CanDownload"] != false {
		t.Fatalf("single disc item container=%v canDownload=%v", item["Container"], item["CanDownload"])
	}
	source := item["MediaSources"].([]any)[0].(map[string]any)
	if !strings.HasSuffix(source["Path"].(string), "/BDMV/STREAM/00001.m2ts") || source["Container"] != "m2ts" || source["SupportsDirectPlay"] != true {
		t.Fatalf("single disc source=%s", jsonString(source))
	}
	info := decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{}`, auth))
	ms := info["MediaSources"].([]any)[0].(map[string]any)
	if ms["Container"] != "m2ts" {
		t.Fatalf("single disc playback container=%v", ms["Container"])
	}
	if _, ok := ms["TranscodingUrl"]; ok {
		t.Fatalf("single disc unexpected TranscodingUrl: %v", ms["TranscodingUrl"])
	}
	for _, suffix := range []string{".m2ts", ""} {
		rec := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/stream"+suffix+"?static=true&ApiKey="+token, "", map[string]string{"Range": "bytes=0-9"})
		if rec.Code != http.StatusPartialContent || !strings.HasPrefix(rec.Header().Get("Content-Type"), "video/mp2t") || rec.Body.String() != "M2TS-BYTES" {
			t.Fatalf("single disc stream %q status=%d ct=%q body=%q", suffix, rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
		}
	}
	if rec := doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"/Download?ApiKey="+token, "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("single disc download status=%d", rec.Code)
	}

	multi := m4FixtureDisc(t, dir)
	setDisc(multi)
	item = decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+itemGUID+"?ApiKey="+token, "", auth))
	if _, ok := item["Container"]; ok {
		t.Fatalf("multi disc item unexpectedly has Container=%v", item["Container"])
	}
	source = item["MediaSources"].([]any)[0].(map[string]any)
	if source["SupportsDirectPlay"] != false {
		t.Fatalf("multi disc SupportsDirectPlay=%v", source["SupportsDirectPlay"])
	}
	info = decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token, `{"AudioStreamIndex":2}`, auth))
	ms = info["MediaSources"].([]any)[0].(map[string]any)
	if ms["SupportsDirectPlay"] != false || ms["SupportsDirectStream"] != false || ms["SupportsTranscoding"] != true || ms["TranscodingSubProtocol"] != "hls" || ms["TranscodingContainer"] != "mp4" {
		t.Fatalf("multi disc flags=%s", jsonString(ms))
	}
	trURL := ms["TranscodingUrl"].(string)
	if !strings.HasPrefix(trURL, "/Videos/"+itemGUID+"/master.m3u8?") {
		t.Fatalf("multi disc TranscodingUrl=%q", trURL)
	}
	for _, want := range []string{"MediaSourceId=" + msGUID, "PlaySessionId=" + info["PlaySessionId"].(string), "AudioStreamIndex=2", "ApiKey="} {
		if !strings.Contains(trURL, want) {
			t.Errorf("disc URL missing %q: %s", want, trURL)
		}
	}
	if rec := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/stream?static=true&ApiKey="+token, "", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("multi disc direct stream status=%d", rec.Code)
	}
	master := doRequest(t, app, http.MethodGet, trURL, "", auth)
	if master.Code != http.StatusOK {
		t.Fatalf("multi disc master status=%d body=%s", master.Code, master.Body.String())
	}
	mediaLine := jfTestMasterMediaLine(t, master.Body.String())
	sessionID := jfTestSessionIDFromMediaLine(mediaLine)
	sess := app.getSessionAny(sessionID)
	if sess == nil || sess.plan == nil {
		t.Fatalf("multi disc session missing")
	}
	if sess.plan.VideoAction != "copy" || sess.plan.AudioAction != "copy" || derefStr(sess.plan.AudioTrackRef) != "embedded:1" {
		t.Fatalf("multi disc plan video=%s audio=%s ref=%s", sess.plan.VideoAction, sess.plan.AudioAction, derefStr(sess.plan.AudioTrackRef))
	}
	if sess.ConcatList == nil {
		t.Fatalf("multi disc session missing concat source")
	}
	rawConcat, err := os.ReadFile(filepath.Join(sess.Dir, concatListName))
	if err != nil {
		t.Fatalf("read concat: %v", err)
	}
	if !strings.HasPrefix(string(rawConcat), "ffconcat version 1.0\n") || strings.Count(string(rawConcat), "\nfile '") != 2 {
		t.Fatalf("concat=%q", string(rawConcat))
	}
	playlist := doRequest(t, app, http.MethodGet, "/Videos/"+itemGUID+"/"+mediaLine, "", nil)
	if playlist.Code != http.StatusOK || !strings.Contains(playlist.Body.String(), "hls1/main/init.mp4?session=") {
		t.Fatalf("multi disc playlist status=%d body=%s", playlist.Code, playlist.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/Sessions/Playing/Stopped?ApiKey="+token,
		`{"ItemId":"`+itemGUID+`","PositionTicks":0}`, auth); rec.Code != http.StatusNoContent {
		t.Fatalf("multi disc stop status=%d", rec.Code)
	}
	if app.getSessionAny(sessionID) != nil {
		t.Fatalf("multi disc session alive after stop")
	}
}

func TestM4JellyfinBuiltinFavoritesBoxset(t *testing.T) {
	app := newAcceptanceTestApp(t)
	if _, err := app.DB.SQL.Exec(`DELETE FROM playback_state`); err != nil {
		t.Fatal(err)
	}
	token, _ := jfTestAuth(t, app, "favorites-device")
	movieGUID := jfGUID(jfKindItem, 1, 0, 0)
	collectionsViewGUID := jfGUID(jfKindFixed, jfFixedCollectionsID, 0, 0)
	hasCollectionsView := func() bool {
		views := decodeJSON(t, doRequest(t, app, http.MethodGet, "/UserViews?ApiKey="+token, "", nil))["Items"].([]any)
		for _, raw := range views {
			if raw.(map[string]any)["Id"] == collectionsViewGUID {
				return true
			}
		}
		return false
	}
	if hasCollectionsView() {
		t.Fatalf("collections view present without favorites")
	}
	admin := adminCookies(t, app)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/marks", `{"media_item_id":1,"favorite":true}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("mark favorite status=%d body=%s", rec.Code, rec.Body.String())
	}
	if !hasCollectionsView() {
		t.Fatalf("collections view missing after favorite")
	}
	listed := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+collectionsViewGUID, "", nil))["Items"].([]any)
	if len(listed) != 1 || listed[0].(map[string]any)["Name"] != "我的收藏" || listed[0].(map[string]any)["Type"] != "BoxSet" {
		t.Fatalf("favorites boxset list=%v", listed)
	}
	favGUID := listed[0].(map[string]any)["Id"].(string)
	children := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ApiKey="+token+"&ParentId="+favGUID, "", nil))["Items"].([]any)
	if len(children) != 1 || children[0].(map[string]any)["Id"] != movieGUID {
		t.Fatalf("favorites children=%v", children)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/marks", `{"media_item_id":1,"favorite":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("unmark favorite status=%d body=%s", rec.Code, rec.Body.String())
	}
	if hasCollectionsView() {
		t.Fatalf("collections view remained after clearing favorites")
	}
}

func TestM4JellyfinPlaybackInfoDirectFitAndISOBitrateRule(t *testing.T) {
	app := newAcceptanceTestApp(t)
	jfTestNoHardware(t, app)
	jfTestSetPolicy(t, app, true)
	jfTestSDRMovie(t, app)
	token, auth := jfTestAuth(t, app, "direct-fit-device")
	itemGUID := jfGUID(jfKindItem, 1, 0, 0)

	info := decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token+"&MaxStreamingBitrate=20000000", ``, auth))
	ms := info["MediaSources"].([]any)[0].(map[string]any)
	if ms["SupportsDirectPlay"] != true || ms["SupportsTranscoding"] != true {
		t.Fatalf("direct-fit flags=%v", jsonString(ms))
	}
	if _, ok := ms["TranscodingUrl"]; ok {
		t.Fatalf("direct-fit unexpectedly has TranscodingUrl: %v", ms["TranscodingUrl"])
	}
	hasPGS := false
	for _, raw := range ms["MediaStreams"].([]any) {
		s := raw.(map[string]any)
		if s["Type"] == "Subtitle" && s["Codec"] == "hdmv_pgs_subtitle" {
			hasPGS = true
		}
	}
	if !hasPGS {
		t.Fatalf("direct-fit dropped bitmap subtitle: %v", ms["MediaStreams"])
	}

	// ISO images are direct-play only and never transcoded for ledger bitrate.
	dir := t.TempDir()
	iso := writeMediaFile(t, dir, "Forrest.Gump.1994.iso", bytes.Repeat([]byte("I"), 4096))
	setFileRow(t, app, 1, iso, "iso")
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET resolution='2160p', video_codec='hevc', bit_rate=1500000000,
audio_streams='[{"codec":"truehd","channels":8,"default":true}]', subtitle_streams='[]' WHERE id=1`); err != nil {
		t.Fatal(err)
	}
	info = decodeJSON(t, doRequest(t, app, http.MethodPost, "/Items/"+itemGUID+"/PlaybackInfo?ApiKey="+token+"&MaxStreamingBitrate=3000000", ``, auth))
	ms = info["MediaSources"].([]any)[0].(map[string]any)
	if ms["SupportsDirectPlay"] != true {
		t.Fatalf("ISO SupportsDirectPlay=%v", ms["SupportsDirectPlay"])
	}
	if _, ok := ms["TranscodingUrl"]; ok {
		t.Fatalf("ISO unexpectedly transcoded for bitrate: %v", ms["TranscodingUrl"])
	}
}

// Keep unused import check stable for regexp when helper tests are added.
var _ = regexp.MustCompile
