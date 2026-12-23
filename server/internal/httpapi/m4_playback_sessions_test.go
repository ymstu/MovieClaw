package httpapi

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func m4PrepareSessionFile(t *testing.T, app *App) (int64, string) {
	t.Helper()
	dir := t.TempDir()
	media := writeMediaFile(t, dir, "movie.mkv", []byte("not-a-real-video"))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE ignored_at IS NULL ORDER BY id LIMIT 1`).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	setFileRow(t, app, fileID, media, "mkv")
	if _, err := app.DB.SQL.Exec(`UPDATE library_file
SET duration_seconds = 60, video_codec = 'hevc', resolution = '1080p', state = 'in_place',
    audio_streams = ?, subtitle_streams = ?
WHERE id = ?`,
		`[{"codec":"aac","channels":2,"language":"eng","default":true}]`,
		`[{"codec":"ass","language":"jpn","default":false},{"codec":"subrip","language":"eng","default":true},{"codec":"srt","language":"eng","external":true,"file_name":"x.srt"}]`,
		fileID); err != nil {
		t.Fatal(err)
	}
	return fileID, media
}

func m4StartSession(t *testing.T, app *App, cookies []*http.Cookie, fileID int64, startMs int) map[string]any {
	t.Helper()
	rec := postJSON(t, app, "/api/v1/playback/sessions", map[string]any{
		"file_id": fileID, "start_ms": startMs,
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mkv"},
		},
	}, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("start session status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["session_id"] == nil || data["stream_url"] == nil || data["master_url"] == nil {
		t.Fatalf("session start data=%v", data)
	}
	return data
}

func TestM4PlaybackSessionLifecycleAndHLS(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)
	admin := adminCookies(t, app)
	fileID, _ := m4PrepareSessionFile(t, app)

	data := m4StartSession(t, app, member, fileID, 5000)
	decision := data["decision"].(map[string]any)
	if decision["tier"].(float64) != 3 || decision["outcome"] != "plan" {
		t.Fatalf("decision=%v", decision)
	}
	if data["timeline"] != "file" || data["start_ms"].(float64) != 5000 {
		t.Fatalf("timeline/start=%v", data)
	}
	sessionID := data["session_id"].(string)
	streamURL := data["stream_url"].(string)
	masterURL := data["master_url"].(string)
	token := extractTokenFromURL(t, streamURL)
	if !strings.Contains(streamURL, "/api/v1/playback/sessions/"+sessionID+"/index.m3u8?token=") {
		t.Fatalf("stream_url=%q", streamURL)
	}
	sessionDir := filepath.Join(app.Cfg.TranscodeDir, sessionID)
	if info, err := os.Stat(sessionDir); err != nil || !info.IsDir() {
		t.Fatalf("session dir missing: %v", err)
	}

	rec := doRequest(t, app, http.MethodGet, streamURL, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("index status=%d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/vnd.apple.mpegurl" {
		t.Fatalf("index content-type=%q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("index cache-control=%q", cc)
	}
	playlist := rec.Body.String()
	for _, want := range []string{
		"#EXTM3U", "#EXT-X-VERSION:7", "#EXT-X-TARGETDURATION:4",
		"#EXT-X-MEDIA-SEQUENCE:0", "#EXT-X-PLAYLIST-TYPE:VOD",
		"#EXT-X-INDEPENDENT-SEGMENTS", "#EXT-X-START:TIME-OFFSET=5.000,PRECISE=YES",
		`#EXT-X-MAP:URI="init.mp4?token=` + token + `"`,
		"#EXTINF:4.000000,", "seg00000.m4s?token=" + token,
		"seg00014.m4s?token=" + token, "#EXT-X-ENDLIST",
	} {
		if !strings.Contains(playlist, want) {
			t.Fatalf("index missing %q:\n%s", want, playlist)
		}
	}
	if strings.Contains(playlist, "seg00015.m4s") {
		t.Fatalf("unexpected extra segment:\n%s", playlist)
	}

	rec = doRequest(t, app, http.MethodGet, streamURL+"&from=start", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("from=start status=%d body=%s", rec.Code, rec.Body.String())
	}
	truncated := rec.Body.String()
	if !strings.Contains(truncated, "#EXT-X-MEDIA-SEQUENCE:1") ||
		strings.Contains(truncated, "EXT-X-START") ||
		strings.Contains(truncated, "seg00000.m4s") ||
		!strings.Contains(truncated, "seg00001.m4s?token="+token) {
		t.Fatalf("from=start playlist:\n%s", truncated)
	}

	rec = doRequest(t, app, http.MethodGet, masterURL, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("master status=%d body=%s", rec.Code, rec.Body.String())
	}
	master := rec.Body.String()
	if !strings.Contains(master, `#EXT-X-STREAM-INF:BANDWIDTH=80000000,SUBTITLES="subs"`) ||
		!strings.Contains(master, "index.m3u8?token="+token) {
		t.Fatalf("master playlist:\n%s", master)
	}
	if strings.Count(master, "#EXT-X-MEDIA:TYPE=SUBTITLES") != 2 ||
		!strings.Contains(master, `URI="sub0.m3u8?token=`+token+`"`) ||
		!strings.Contains(master, `URI="sub1.m3u8?token=`+token+`"`) {
		t.Fatalf("master subtitles:\n%s", master)
	}
	if strings.Contains(master, "CODECS=") {
		t.Fatalf("copy audio must not declare CODECS:\n%s", master)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+sessionID+"/sub0.m3u8?token="+token, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("sub playlist status=%d body=%s", rec.Code, rec.Body.String())
	}
	subPlaylist := rec.Body.String()
	if !strings.Contains(subPlaylist, "#EXT-X-TARGETDURATION:60") ||
		!strings.Contains(subPlaylist, "#EXTINF:60.000000,") ||
		!strings.Contains(subPlaylist, "/api/v1/playback/files/"+jsonNumber(fileID)+
			"/subtitles?track=embedded%3A0&format=vtt&token=") {
		t.Fatalf("sub playlist:\n%s", subPlaylist)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+sessionID+"/sub2.m3u8?token="+token, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("sub out of range status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.subtitleMissing" {
		t.Fatalf("sub out of range key=%s body=%s", key, rec.Body.String())
	}

	base := "/api/v1/playback/sessions/" + sessionID
	rec = doRequest(t, app, http.MethodGet, base+"/init.mp4?token="+token, "", nil)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("init status=%d len=%d body=%s", rec.Code, rec.Body.Len(), rec.Body.String())
	}
	if rec.Header().Get("Cache-Control") != "private, max-age=3600, immutable" ||
		rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("init headers=%v", rec.Header())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/seg00001.m4s?token="+token, "", nil)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Header().Get("Content-Type") != "video/mp4" {
		t.Fatalf("segment status=%d ct=%q body=%s", rec.Code, rec.Header().Get("Content-Type"), rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/seg00001.m4s?token="+token, "", map[string]string{"Range": "bytes=0-3"})
	if rec.Code != http.StatusPartialContent || rec.Body.Len() != 4 {
		t.Fatalf("segment range status=%d len=%d", rec.Code, rec.Body.Len())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/bogus.mp4?token="+token, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bogus segment status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.segmentMissing" {
		t.Fatalf("bogus segment key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, base+"/seg00000.m4s?token=bad.token", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad segment token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.urlExpired" {
		t.Fatalf("bad segment token key=%s", key)
	}
	fileToken := m4Token(t, app, fileID)
	rec = doRequest(t, app, http.MethodGet, base+"/index.m3u8?token="+fileToken, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("file token on session status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.urlExpired" {
		t.Fatalf("file token on session key=%s", key)
	}

	// Ping is member-scoped; missing login or another member cannot touch the session.
	rec = doRequest(t, app, http.MethodPost, base+"/ping", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ping status=%d body=%s", rec.Code, rec.Body.String())
	}
	ping := dataMap(t, rec)
	if ping["alive"] != true || ping["failed"] != false || ping["error"] != nil {
		t.Fatalf("ping=%v", ping)
	}
	rec = doRequest(t, app, http.MethodPost, base+"/ping", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other member ping status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, base+"/ping", "", nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("anonymous ping should fail: %s", rec.Body.String())
	}

	rec = doRequest(t, app, http.MethodGet, base+"/diagnostics?token="+token, "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	diag := dataMap(t, rec)
	if diag["session_state"] != "ready" || diag["processing_mode"] != "local-software" || diag["execution_location"] != "nas" {
		t.Fatalf("diagnostics=%v", diag)
	}
	if diag["total_segments"].(float64) != 15 || diag["head_segment"].(float64) != 1 {
		t.Fatalf("diagnostics segments=%v", diag)
	}
	if diag["requested_segment"].(float64) != 1 || diag["served_segment"].(float64) != 1 || diag["segment_status"].(float64) != 200 {
		t.Fatalf("diagnostics request state=%v", diag)
	}
	if diag["cache_bytes"].(float64) <= 0 {
		t.Fatalf("diagnostics cache_bytes=%v", diag["cache_bytes"])
	}
	if diag["encoder"] != "libx264" {
		t.Fatalf("diagnostics encoder=%v", diag["encoder"])
	}
	for _, field := range []string{"pending_segments", "failed_segments", "historical_failed_segments", "recent_uploads", "pause_reasons", "timeline"} {
		if _, ok := diag[field].([]any); !ok {
			t.Fatalf("diagnostics field %s is not array: %v", field, diag[field])
		}
	}
	if strings.Contains(rec.Body.String(), token) {
		t.Fatalf("diagnostics leaked token: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/diagnostics?token="+token, "", nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("anonymous diagnostics should fail: %s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base+"/diagnostics?token=bad.token", "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("bad diagnostics token status=%d", rec.Code)
	}

	rec = doRequest(t, app, http.MethodDelete, base, "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other member stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, base, "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["stopped"] != true {
		t.Fatalf("stop body=%s", rec.Body.String())
	}
	if _, err := os.Stat(sessionDir); !os.IsNotExist(err) {
		t.Fatalf("session dir still exists after stop: %v", err)
	}
	for _, req := range []struct {
		method, path string
	}{
		{http.MethodGet, base + "/index.m3u8?token=" + token},
		{http.MethodGet, base + "/seg00000.m4s?token=" + token},
		{http.MethodPost, base + "/ping"},
		{http.MethodDelete, base},
	} {
		rec = doRequest(t, app, req.method, req.path, "", nil, member...)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("%s %s after stop status=%d body=%s", req.method, req.path, rec.Code, rec.Body.String())
		}
		if req.method != http.MethodGet {
			if _, _, key := errorFields(t, rec); key != "errors.playback.sessionMissing" {
				t.Fatalf("%s %s after stop key=%s", req.method, req.path, key)
			}
		}
	}

	// A token is bound to its session id.
	second := m4StartSession(t, app, member, fileID, 0)
	secondID := second["session_id"].(string)
	secondToken := extractTokenFromURL(t, second["stream_url"].(string))
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+secondID+"/index.m3u8?token="+token, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("cross-session token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.urlExpired" {
		t.Fatalf("cross-session token key=%s", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+secondID+"/index.m3u8?token="+secondToken, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("second session index status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestM4DiagnosticsSanitizesSecrets(t *testing.T) {
	raw := "ffmpeg failed: https://nas/video?token=SECRET123&x=1 signature=abc\nAuthorization: Bearer xyz"
	got := sanitizeDiagnosticError(raw)
	if strings.Contains(got, "SECRET123") || strings.Contains(got, "signature=abc") {
		t.Fatalf("secret not redacted: %q", got)
	}
	if !strings.Contains(got, "token=<redacted>") {
		t.Fatalf("redaction marker missing: %q", got)
	}
	// Error text in ping/diagnostics is also sanitized when a session failed.
	app := newAcceptanceTestApp(t)
	fileID, _ := m4PrepareSessionFile(t, app)
	member := memberCookies(t, app)
	data := m4StartSession(t, app, member, fileID, 0)
	sessionID := data["session_id"].(string)
	app.sessionMu.Lock()
	sess := app.sessions[sessionID]
	sess.State = "failed"
	sess.Error = "boom token=LEAKME"
	app.sessionMu.Unlock()
	token := extractTokenFromURL(t, data["stream_url"].(string))
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sessions/"+sessionID+"/ping", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed ping status=%d body=%s", rec.Code, rec.Body.String())
	}
	ping := dataMap(t, rec)
	if ping["alive"] != true || ping["failed"] != true {
		t.Fatalf("failed ping=%v", ping)
	}
	if errText, _ := ping["error"].(string); errText == "" || strings.Contains(errText, "LEAKME") || !strings.Contains(errText, "<redacted>") {
		t.Fatalf("failed ping error=%q", errText)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+sessionID+"/diagnostics?token="+token, "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("failed diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	diag := dataMap(t, rec)
	if diag["session_state"] != "failed" {
		t.Fatalf("diag state=%v", diag)
	}
	if _, _ = json.Marshal(diag); strings.Contains(rec.Body.String(), "LEAKME") {
		t.Fatalf("diagnostics leaked secret: %s", rec.Body.String())
	}
}
