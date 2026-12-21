package httpapi

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"testing"
	"time"
)

func TestM1ExternalLinkAndStream(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	dir := t.TempDir()
	content := make([]byte, 256*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	path := writeMediaFile(t, dir, "Some.Movie.2020.1080p.mkv", content)
	setFileRow(t, app, 1, path, "mkv")

	linkRec := postJSON(t, app, "/api/v1/playback/external-link", map[string]any{
		"media_item_id": 1, "file_id": 1,
	}, admin...)
	if linkRec.Code != http.StatusOK {
		t.Fatalf("external-link status=%d body=%s", linkRec.Code, linkRec.Body.String())
	}
	link := dataMap(t, linkRec)
	if link["file_id"].(float64) != 1 || link["file_name"] != "Some.Movie.2020.1080p.mkv" {
		t.Errorf("link = %#v", link)
	}
	if link["title"] != "某电影 (2020)" || link["container"] != "mkv" || link["duration_ms"].(float64) != 5700000 {
		t.Errorf("link metadata = %#v", link)
	}
	streamURL := link["stream_url"].(string)
	token := extractTokenFromURL(t, streamURL)
	payload := decodeTokenPayload(t, token)
	if payload["m"].(float64) != 0 || payload["f"].(float64) != 1 || payload["x"].(float64) != 1 || payload["s"] != nil {
		t.Errorf("token payload = %#v", payload)
	}
	if payload["exp"].(float64) <= float64(time.Now().Unix()) {
		t.Errorf("token expiry not in future: %#v", payload)
	}

	base := "/api/v1/playback/files/1/stream?token=" + token
	full := doRequest(t, app, http.MethodGet, base, "", nil)
	if full.Code != http.StatusOK || !bytes.Equal(full.Body.Bytes(), content) {
		t.Fatalf("full stream status=%d len=%d", full.Code, full.Body.Len())
	}
	if ct := full.Header().Get("Content-Type"); ct != "video/x-matroska" {
		t.Errorf("Content-Type = %q", ct)
	}
	if ar := full.Header().Get("Accept-Ranges"); ar != "bytes" {
		t.Errorf("Accept-Ranges = %q", ar)
	}
	if cd := full.Header().Get("Content-Disposition"); cd != "" {
		t.Errorf("Content-Disposition = %q", cd)
	}
	if cl := full.Header().Get("Content-Length"); cl != strconv.Itoa(len(content)) {
		t.Errorf("Content-Length = %q", cl)
	}

	head := doRequest(t, app, http.MethodHead, base, "", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("HEAD status=%d len=%d", head.Code, head.Body.Len())
	}
	if cl := head.Header().Get("Content-Length"); cl != strconv.Itoa(len(content)) {
		t.Errorf("HEAD Content-Length = %q", cl)
	}

	part := doRequest(t, app, http.MethodGet, base, "", map[string]string{"Range": "bytes=10-29"})
	if part.Code != http.StatusPartialContent || !bytes.Equal(part.Body.Bytes(), content[10:30]) {
		t.Errorf("single range status=%d bodylen=%d", part.Code, part.Body.Len())
	}
	if cr := part.Header().Get("Content-Range"); cr != "bytes 10-29/"+strconv.Itoa(len(content)) {
		t.Errorf("Content-Range = %q", cr)
	}

	suffix := doRequest(t, app, http.MethodGet, base, "", map[string]string{"Range": "bytes=-16"})
	if suffix.Code != http.StatusPartialContent || !bytes.Equal(suffix.Body.Bytes(), content[len(content)-16:]) {
		t.Errorf("suffix range status=%d bodylen=%d", suffix.Code, suffix.Body.Len())
	}

	multi := doRequest(t, app, http.MethodGet, base, "", map[string]string{"Range": "bytes=0-3, 20-23"})
	if multi.Code != http.StatusPartialContent {
		t.Errorf("multi range status=%d body=%s", multi.Code, multi.Body.String())
	}
	if ct := multi.Header().Get("Content-Type"); ct == "" || ct[:20] != "multipart/byteranges" {
		t.Errorf("multi Content-Type = %q", ct)
	}
	if !bytes.Contains(multi.Body.Bytes(), content[0:4]) || !bytes.Contains(multi.Body.Bytes(), content[20:24]) {
		t.Errorf("multi body missing parts")
	}
	if !bytes.Contains(multi.Body.Bytes(), []byte("Content-Range: bytes 20-23/")) {
		t.Errorf("multi body missing second range header: %s", multi.Body.String())
	}
}

func TestM1StreamErrorsTokensAndSubtitles(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	dir := t.TempDir()
	content := make([]byte, 64*1024)
	path := writeMediaFile(t, dir, "Some.Movie.2020.1080p.mkv", content)
	setFileRow(t, app, 1, path, "mkv")

	link := dataMap(t, postJSON(t, app, "/api/v1/playback/external-link", map[string]any{"media_item_id": 1}, admin...))
	token := extractTokenFromURL(t, link["stream_url"].(string))

	noToken := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream", "", nil)
	if noToken.Code != http.StatusUnprocessableEntity {
		t.Errorf("no token status=%d body=%s", noToken.Code, noToken.Body.String())
	}
	badToken := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token=abc.def", "", nil)
	if badToken.Code != http.StatusNotFound {
		t.Errorf("bad token status=%d body=%s", badToken.Code, badToken.Body.String())
	}
	if _, _, key := errorFields(t, badToken); key != "errors.playback.urlExpired" {
		t.Errorf("bad token key=%q", key)
	}
	wrongFile := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/2/stream?token="+token, "", nil)
	if wrongFile.Code != http.StatusNotFound {
		t.Errorf("wrong file status=%d body=%s", wrongFile.Code, wrongFile.Body.String())
	}
	expiredToken, err := app.signStreamToken(context.Background(), 0, 1, time.Now().Unix()-10)
	if err != nil {
		t.Fatal(err)
	}
	expired := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+expiredToken, "", nil)
	if expired.Code != http.StatusNotFound {
		t.Errorf("expired token status=%d body=%s", expired.Code, expired.Body.String())
	}
	nobodyToken, err := app.signStreamToken(context.Background(), 9999, 1, time.Now().Unix()+3600)
	if err != nil {
		t.Fatal(err)
	}
	noOwner := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+nobodyToken, "", nil)
	if noOwner.Code != http.StatusNotFound {
		t.Errorf("unknown owner token status=%d body=%s", noOwner.Code, noOwner.Body.String())
	}

	named := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream/player-name.mkv?token="+token, "", nil)
	if named.Code != http.StatusOK || !bytes.Equal(named.Body.Bytes(), content) {
		t.Errorf("named stream status=%d len=%d", named.Code, named.Body.Len())
	}

	unsat := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", map[string]string{"Range": "bytes=999999-"})
	if unsat.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("unsatisfiable status=%d", unsat.Code)
	}
	if cr := unsat.Header().Get("Content-Range"); cr != "bytes */65536" {
		t.Errorf("unsatisfiable Content-Range = %q", cr)
	}
	invalidRange := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", map[string]string{"Range": "bytes=9-3"})
	if invalidRange.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Errorf("invalid range status=%d", invalidRange.Code)
	}

	sub := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/subtitles?track=embedded%3A0&format=srt&token="+token, "", nil)
	if sub.Code != http.StatusOK || sub.Body.Len() == 0 {
		t.Errorf("subtitles status=%d body=%q", sub.Code, sub.Body.String())
	}
	badTrack := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/subtitles?track=embedded%3A9&token="+token, "", nil)
	if badTrack.Code != http.StatusNotFound {
		t.Errorf("bad subtitle track status=%d body=%s", badTrack.Code, badTrack.Body.String())
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	missing := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", map[string]string{"Accept-Language": "en"})
	if missing.Code != http.StatusNotFound {
		t.Errorf("missing file status=%d body=%s", missing.Code, missing.Body.String())
	}
	code, msg, key := errorFields(t, missing)
	if code != "RESOURCE_NOT_FOUND" || key != "errors.playback.fileOffDisk" || msg != "This file is no longer on disk" {
		t.Errorf("missing file envelope code=%q msg=%q key=%q", code, msg, key)
	}

	if _, err := app.DB.SQL.Exec("UPDATE library SET access_mode = 'restricted' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	hidden := postJSON(t, app, "/api/v1/playback/external-link", map[string]any{"media_item_id": 2, "season_number": 1, "episode_number": 1}, member...)
	if hidden.Code != http.StatusNotFound {
		t.Errorf("member hidden external-link status=%d body=%s", hidden.Code, hidden.Body.String())
	}
}

type cancelWriter struct {
	rec    *httptest.ResponseRecorder
	cancel context.CancelFunc
	once   bool
}

func (c *cancelWriter) Header() http.Header  { return c.rec.Header() }
func (c *cancelWriter) WriteHeader(code int) { c.rec.WriteHeader(code) }
func (c *cancelWriter) Write(p []byte) (int, error) {
	if !c.once {
		c.once = true
		c.cancel()
	}
	return c.rec.Write(p)
}

func TestM1StreamStopsOnDisconnect(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	dir := t.TempDir()
	content := make([]byte, 1024*1024)
	path := writeMediaFile(t, dir, "Some.Movie.2020.1080p.mkv", content)
	setFileRow(t, app, 1, path, "mkv")
	link := dataMap(t, postJSON(t, app, "/api/v1/playback/external-link", map[string]any{"file_id": 1}, admin...))
	token := extractTokenFromURL(t, link["stream_url"].(string))

	ctx, cancel := context.WithCancel(context.Background())
	req := httptest.NewRequest(http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	w := &cancelWriter{rec: rec, cancel: cancel}
	app.Router.ServeHTTP(w, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("disconnect status=%d", rec.Code)
	}
	if rec.Body.Len() == 0 || rec.Body.Len() > 64*1024 {
		t.Errorf("disconnect body len=%d, want partial chunk", rec.Body.Len())
	}
}

func TestM1StrmRemoteLocalAndErrors(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	dir := t.TempDir()
	strm := writeMediaFile(t, dir, "cloud.strm", []byte("https://example.com/path/movie.mkv?sig=abc\n"))
	setFileRow(t, app, 1, strm, "strm")
	link := dataMap(t, postJSON(t, app, "/api/v1/playback/external-link", map[string]any{"file_id": 1}, admin...))
	token := extractTokenFromURL(t, link["stream_url"].(string))
	remote := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", nil)
	if remote.Code != http.StatusFound || remote.Header().Get("Location") != "https://example.com/path/movie.mkv?sig=abc" {
		t.Errorf("remote strm status=%d location=%q", remote.Code, remote.Header().Get("Location"))
	}

	localData := []byte("local strm video payload")
	localPath := writeMediaFile(t, dir, "target.mp4", localData)
	strmLocal := writeMediaFile(t, dir, "local.strm", []byte("# comment\n\ntarget.mp4\n"))
	setFileRow(t, app, 1, strmLocal, "strm")
	link = dataMap(t, postJSON(t, app, "/api/v1/playback/external-link", map[string]any{"file_id": 1}, admin...))
	token = extractTokenFromURL(t, link["stream_url"].(string))
	local := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", nil)
	if local.Code != http.StatusOK || !bytes.Equal(local.Body.Bytes(), localData) {
		t.Errorf("local strm status=%d body=%q", local.Code, local.Body.String())
	}
	if ct := local.Header().Get("Content-Type"); ct != "video/mp4" {
		t.Errorf("local strm Content-Type=%q", ct)
	}
	if cl := local.Header().Get("Content-Length"); cl != strconv.Itoa(len(localData)) {
		t.Errorf("local strm Content-Length=%q", cl)
	}

	fileURI := "file://" + localPath
	strmURI := writeMediaFile(t, dir, "uri.strm", []byte(fileURI))
	setFileRow(t, app, 1, strmURI, "strm")
	link = dataMap(t, postJSON(t, app, "/api/v1/playback/external-link", map[string]any{"file_id": 1}, admin...))
	token = extractTokenFromURL(t, link["stream_url"].(string))
	uri := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", nil)
	if uri.Code != http.StatusOK || !bytes.Equal(uri.Body.Bytes(), localData) {
		t.Errorf("file uri strm status=%d body=%q", uri.Code, uri.Body.String())
	}

	for i, body := range []string{"ftp://host/file.mkv\n", "missing-video.mp4\n", "not a video\n"} {
		bad := writeMediaFile(t, dir, "bad"+strconv.Itoa(i)+".strm", []byte(body))
		setFileRow(t, app, 1, bad, "strm")
		rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/stream?token="+token, "", nil)
		if rec.Code != http.StatusNotFound {
			t.Errorf("bad strm %d status=%d body=%s", i, rec.Code, rec.Body.String())
			continue
		}
		_, _, key := errorFields(t, rec)
		if key != "errors.playback.strmUnavailable" {
			t.Errorf("bad strm %d key=%q", i, key)
		}
	}
}
