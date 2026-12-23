package httpapi

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

func sharePlaybackCapability() map[string]any {
	return map[string]any{"universal": true}
}

func TestSharePlaybackItemAndEpisodesScope(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// Item share for the movie.
	movie := shareCreateItem(t, app, admin, 1, 1, `{}`)
	slug := shareSlugOf(t, movie)
	base := "/api/v1/share/" + slug

	rec := doRequest(t, app, http.MethodGet, base+"/playback/items/1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("share playback item status=%d body=%s", rec.Code, rec.Body.String())
	}
	item := dataMap(t, rec)
	if item["media_item_id"] != float64(1) || item["library_id"] != float64(1) || item["title"] != "某电影" || item["kind"] != "movie" {
		t.Fatalf("share playback item=%s", jsonString(item))
	}
	if item["seasons"] != nil {
		t.Fatalf("share playback item seasons should be null: %s", jsonString(item))
	}
	poster, _ := item["poster_url"].(string)
	if !strings.HasPrefix(poster, "/share/"+slug+"/images/proxy?url=") {
		t.Fatalf("share playback poster_url=%q", poster)
	}
	if strings.Contains(rec.Body.String(), "/api/v1/") {
		t.Fatalf("share playback item leaked internal URL: %s", rec.Body.String())
	}

	// Another item is outside an item share.
	rec = doRequest(t, app, http.MethodGet, base+"/playback/items/2", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("other item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("other item key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, base+"/playback/items/999999", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status=%d body=%s", rec.Code, rec.Body.String())
	}

	// TV item share hides seasons but still lists episodes for the current season.
	tv := shareCreateItem(t, app, admin, 2, 2, `{}`)
	tvSlug := shareSlugOf(t, tv)
	tvBase := "/api/v1/share/" + tvSlug
	rec = doRequest(t, app, http.MethodGet, tvBase+"/playback/items/2", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv playback item status=%d body=%s", rec.Code, rec.Body.String())
	}
	tvItem := dataMap(t, rec)
	if tvItem["kind"] != "tv" || tvItem["library_id"] != float64(2) || tvItem["seasons"] != nil {
		t.Fatalf("tv playback item=%s", jsonString(tvItem))
	}
	rec = doRequest(t, app, http.MethodGet, tvBase+"/playback/items/2/episodes?season_number=1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tv playback episodes status=%d body=%s", rec.Code, rec.Body.String())
	}
	epResp := dataMap(t, rec)
	if epResp["season_number"] != float64(1) {
		t.Fatalf("tv episodes=%s", jsonString(epResp))
	}
	eps, _ := epResp["episodes"].([]any)
	if len(eps) != 1 {
		t.Fatalf("tv episodes list=%v", epResp["episodes"])
	}
	ep := eps[0].(map[string]any)
	if ep["episode_number"] != float64(1) || ep["name"] != "E1" || ep["owned"] != true {
		t.Fatalf("tv episode=%s", jsonString(ep))
	}
	for _, tc := range []struct {
		target string
		typ    string
	}{
		{tvBase + "/playback/items/2/episodes", "missing"},
		{tvBase + "/playback/items/2/episodes?season_number=abc", "int_parsing"},
		{tvBase + "/playback/items/2/episodes?season_number=-1", "greater_than_equal"},
	} {
		rec = doRequest(t, app, http.MethodGet, tc.target, "", nil)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("episodes %s status=%d body=%s", tc.target, rec.Code, rec.Body.String())
		}
		details := validationDetailList(t, rec)
		if len(details) != 1 || details[0]["type"] != tc.typ {
			t.Fatalf("episodes %s details=%v", tc.target, details)
		}
	}

	// Collection share covers its current members only.
	col := collectionCreate(t, app, admin, `{"name":"跨库合集","item_ids":[1,2]}`)
	colID := int64(col["id"].(float64))
	colShare := shareCreateCollection(t, app, admin, colID, `{}`)
	colSlug := shareSlugOf(t, colShare)
	colBase := "/api/v1/share/" + colSlug
	for _, tc := range []struct {
		itemID int64
		libID  float64
	}{
		{1, 1},
		{2, 2},
	} {
		rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("%s/playback/items/%d", colBase, tc.itemID), "", nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("collection playback item %d status=%d body=%s", tc.itemID, rec.Code, rec.Body.String())
		}
		if got := dataMap(t, rec); got["library_id"] != tc.libID {
			t.Fatalf("collection playback item %d data=%s", tc.itemID, jsonString(got))
		}
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/playback/items/999999", "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("collection outsider playback item status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, colBase+"/playback/items/2/episodes?season_number=1", "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("collection playback episodes status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestSharePlaybackDecideAndSessionLifecycle(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	dir := t.TempDir()
	media := writeMediaFile(t, dir, "movie.mkv", []byte(strings.Repeat("FAKE-MEDIA-BYTES", 64)))
	setFileRow(t, app, 1, media, "mkv")
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds = 60, video_codec = 'h264', resolution = '1080p', state = 'in_place',
    audio_streams = ?, subtitle_streams = ? WHERE id = 1`,
		`[{"codec":"aac","channels":2,"language":"eng","default":true}]`, `[]`); err != nil {
		t.Fatal(err)
	}

	share := shareCreateItem(t, app, admin, 1, 1, `{}`)
	slug := shareSlugOf(t, share)
	shareID := int64(share["id"].(float64))
	base := "/api/v1/share/" + slug

	// Direct decision by file or item.
	for _, body := range []map[string]any{
		{"file_id": 1, "capability": sharePlaybackCapability()},
		{"media_item_id": 1, "capability": sharePlaybackCapability()},
	} {
		rec := postJSON(t, app, base+"/playback/decide", body)
		if rec.Code != http.StatusOK {
			t.Fatalf("share decide %v status=%d body=%s", body, rec.Code, rec.Body.String())
		}
		plan := dataMap(t, rec)
		if plan["outcome"] != "plan" || plan["tier"] != float64(0) || plan["file_id"] != float64(1) {
			t.Fatalf("share decide plan=%s", jsonString(plan))
		}
	}

	// Scope errors: other item, other file, missing file, no target, cross-library file.
	otherItem := postJSON(t, app, base+"/playback/decide", map[string]any{
		"media_item_id": 2, "capability": sharePlaybackCapability(),
	})
	if otherItem.Code != http.StatusNotFound {
		t.Fatalf("other item decide status=%d body=%s", otherItem.Code, otherItem.Body.String())
	}
	if _, _, key := errorFields(t, otherItem); key != "errors.library.itemMissing" {
		t.Fatalf("other item decide key=%q", key)
	}
	otherFile := postJSON(t, app, base+"/playback/decide", map[string]any{
		"file_id": 2, "capability": sharePlaybackCapability(),
	})
	if otherFile.Code != http.StatusNotFound {
		t.Fatalf("other file decide status=%d body=%s", otherFile.Code, otherFile.Body.String())
	}
	if _, _, key := errorFields(t, otherFile); key != "errors.share.fileMissing" {
		t.Fatalf("other file decide key=%q", key)
	}
	missingFile := postJSON(t, app, base+"/playback/decide", map[string]any{
		"file_id": 999999, "capability": sharePlaybackCapability(),
	})
	if missingFile.Code != http.StatusNotFound {
		t.Fatalf("missing file decide status=%d body=%s", missingFile.Code, missingFile.Body.String())
	}
	if _, _, key := errorFields(t, missingFile); key != "errors.share.fileMissing" {
		t.Fatalf("missing file decide key=%q", key)
	}
	noTarget := postJSON(t, app, base+"/playback/decide", map[string]any{
		"capability": sharePlaybackCapability(),
	})
	if noTarget.Code != http.StatusNotFound {
		t.Fatalf("no target decide status=%d body=%s", noTarget.Code, noTarget.Body.String())
	}
	if _, _, key := errorFields(t, noTarget); key != "errors.share.noPlayableFile" {
		t.Fatalf("no target decide key=%q", key)
	}
	itemOne := int64(1)
	crossMedia := writeMediaFile(t, dir, "cross.mkv", []byte("cross-library"))
	crossFile := insertLibraryFile(t, app, 2, &itemOne, crossMedia, 100, "mkv", nil)
	cross := postJSON(t, app, base+"/playback/decide", map[string]any{
		"file_id": crossFile, "capability": sharePlaybackCapability(),
	})
	if cross.Code != http.StatusNotFound {
		t.Fatalf("cross-library file decide status=%d body=%s", cross.Code, cross.Body.String())
	}
	if _, _, key := errorFields(t, cross); key != "errors.share.fileMissing" {
		t.Fatalf("cross-library file decide key=%q", key)
	}

	// Direct play session issues a share-bound token and serves bytes.
	start := postJSON(t, app, base+"/playback/sessions", map[string]any{
		"file_id": 1, "capability": sharePlaybackCapability(),
	})
	if start.Code != http.StatusOK {
		t.Fatalf("share start direct status=%d body=%s", start.Code, start.Body.String())
	}
	started := dataMap(t, start)
	if started["decision"].(map[string]any)["tier"] != float64(0) || started["session_id"] != nil {
		t.Fatalf("share direct session=%s", jsonString(started))
	}
	streamURL, _ := started["stream_url"].(string)
	token := extractTokenFromURL(t, streamURL)
	payload := decodeTokenPayload(t, token)
	if payload["m"] != float64(-1) || payload["f"] != float64(1) || payload["sh"] != float64(shareID) {
		t.Fatalf("share token payload=%v", payload)
	}
	rec := doRequest(t, app, http.MethodGet, streamURL, "", nil)
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("share stream status=%d len=%d body=%s", rec.Code, rec.Body.Len(), rec.Body.String())
	}
	fonts := doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/fonts?token="+token, "", nil)
	if fonts.Code != http.StatusOK {
		t.Fatalf("share fonts status=%d body=%s", fonts.Code, fonts.Body.String())
	}

	// Revoking the share invalidates already-issued tokens immediately.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/1/items/1/share", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke share status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, streamURL, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked stream status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.urlExpired" {
		t.Fatalf("revoked stream key=%q", key)
	}
	fonts = doRequest(t, app, http.MethodGet, "/api/v1/playback/files/1/fonts?token="+token, "", nil)
	if fonts.Code != http.StatusNotFound {
		t.Fatalf("revoked fonts status=%d body=%s", fonts.Code, fonts.Body.String())
	}
	if _, _, key := errorFields(t, fonts); key != "errors.playback.fontUrlExpired" {
		t.Fatalf("revoked fonts key=%q", key)
	}
	rec = postJSON(t, app, base+"/playback/decide", map[string]any{
		"file_id": 1, "capability": sharePlaybackCapability(),
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked decide status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, _ := errorFields(t, rec); code != "SHARE_NOT_FOUND" {
		t.Fatalf("revoked decide code=%q", code)
	}

	// Transcode session: share visitor ownership, ping/stop/diagnostics isolation.
	fileID, _ := m4PrepareSessionFile(t, app)
	share2 := shareCreateItem(t, app, admin, 1, 1, `{}`)
	slug2 := shareSlugOf(t, share2)
	base2 := "/api/v1/share/" + slug2
	capability := map[string]any{
		"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
		"audio":      []any{map[string]any{"codec": "aac"}},
		"containers": []any{"mkv"},
	}
	start = postJSON(t, app, base2+"/playback/sessions", map[string]any{
		"file_id": fileID, "capability": capability,
	})
	if start.Code != http.StatusOK {
		t.Fatalf("share start transcode status=%d body=%s", start.Code, start.Body.String())
	}
	sessData := dataMap(t, start)
	sessionID, _ := sessData["session_id"].(string)
	if sessionID == "" {
		t.Fatalf("share transcode session=%s", jsonString(sessData))
	}
	sessionToken := extractTokenFromURL(t, sessData["stream_url"].(string))
	sessionPayload := decodeTokenPayload(t, sessionToken)
	if sessionPayload["m"] != float64(-1) || sessionPayload["sh"] != float64(share2["id"].(float64)) {
		t.Fatalf("share session token payload=%v", sessionPayload)
	}
	rec = postJSON(t, app, base2+"/playback/sessions/"+sessionID+"/ping", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("share ping status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["alive"] != true {
		t.Fatalf("share ping body=%s", rec.Body.String())
	}
	member := memberCookies(t, app)
	rec = postJSON(t, app, "/api/v1/playback/sessions/"+sessionID+"/ping", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member ping share session status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.sessionMissing" {
		t.Fatalf("member ping share session key=%q", key)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/playback/sessions/"+sessionID, "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("member stop share session status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base2+"/playback/sessions/"+sessionID+"/diagnostics?token="+sessionToken, "", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("share diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodDelete, base2+"/playback/sessions/"+sessionID, "", nil)
	if rec.Code != http.StatusOK || dataMap(t, rec)["stopped"] != true {
		t.Fatalf("share stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, base2+"/playback/sessions/"+sessionID+"/ping", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("share ping stopped session status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Diagnostics token dies when the share is revoked.
	start = postJSON(t, app, base2+"/playback/sessions", map[string]any{
		"file_id": fileID, "capability": capability,
	})
	if start.Code != http.StatusOK {
		t.Fatalf("share second transcode status=%d body=%s", start.Code, start.Body.String())
	}
	second := dataMap(t, start)
	secondID := second["session_id"].(string)
	secondToken := extractTokenFromURL(t, second["stream_url"].(string))
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/libraries/1/items/1/share", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke second share status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, base2+"/playback/sessions/"+secondID+"/diagnostics?token="+secondToken, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, _ := errorFields(t, rec); code != "SHARE_NOT_FOUND" {
		t.Fatalf("revoked diagnostics code=%q", code)
	}
}

func TestSharePlaybackProgressLiveOnly(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	col := collectionCreate(t, app, admin, `{"name":"访客合集","item_ids":[1,2]}`)
	colID := int64(col["id"].(float64))
	share := shareCreateCollection(t, app, admin, colID, `{}`)
	slug := shareSlugOf(t, share)
	base := "/api/v1/share/" + slug

	outsider := insertTmdbItem(t, app, 1, "圈外片", 2021)
	beforeState := scalarCount(t, app, `SELECT COUNT(*) FROM playback_state`)
	beforeLog := scalarCount(t, app, `SELECT COUNT(*) FROM playback_log`)

	body := map[string]any{
		"media_item_id": 1, "season_number": 0, "episode_number": 0,
		"event": "start", "device_id": "browser-a",
	}
	rec := postJSON(t, app, base+"/playback/progress", body)
	if rec.Code != http.StatusOK {
		t.Fatalf("share progress start status=%d body=%s", rec.Code, rec.Body.String())
	}
	state := dataMap(t, rec)
	if state["position_ms"] != float64(0) || state["played"] != false || state["play_count"] != float64(0) ||
		state["duration_ms"] != nil || state["ended_by_admin"] != false {
		t.Fatalf("share progress start=%s", jsonString(state))
	}
	beatBody := map[string]any{
		"media_item_id": 1, "season_number": 0, "episode_number": 0,
		"event": "progress", "position_ms": 30000, "device_id": "browser-a",
		"audio_track": "embedded:0", "subtitle_track": "off",
	}
	rec = postJSON(t, app, base+"/playback/progress", beatBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("share progress beat status=%d body=%s", rec.Code, rec.Body.String())
	}
	state = dataMap(t, rec)
	if state["position_ms"] != float64(30000) || state["ended_by_admin"] != false ||
		state["audio_track"] != "embedded:0" || state["subtitle_track"] != "off" {
		t.Fatalf("share progress beat=%s", jsonString(state))
	}
	// Collection share covers item 2 as well, but not outsiders.
	rec = postJSON(t, app, base+"/playback/progress", map[string]any{
		"media_item_id": 2, "season_number": 1, "episode_number": 1,
		"event": "progress", "position_ms": 1000, "device_id": "browser-a",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("share progress item2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, base+"/playback/progress", map[string]any{
		"media_item_id": outsider, "event": "progress",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("share progress outsider status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemMissing" {
		t.Fatalf("share progress outsider key=%q", key)
	}
	// Validation still applies.
	rec = postJSON(t, app, base+"/playback/progress", map[string]any{"event": "start"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("share progress validation status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Nothing persisted for the visitor.
	if got := scalarCount(t, app, `SELECT COUNT(*) FROM playback_state`); got != beforeState {
		t.Fatalf("playback_state rows changed: %d -> %d", beforeState, got)
	}
	if got := scalarCount(t, app, `SELECT COUNT(*) FROM playback_log`); got != beforeLog {
		t.Fatalf("playback_log rows changed: %d -> %d", beforeLog, got)
	}
	if got := scalarCount(t, app, `SELECT COUNT(*) FROM playback_state WHERE member_id = -1`); got != 0 {
		t.Fatalf("visitor playback_state rows=%d", got)
	}
	if got := scalarCount(t, app, `SELECT COUNT(*) FROM playback_log WHERE member_id = -1`); got != 0 {
		t.Fatalf("visitor playback_log rows=%d", got)
	}

	// Admin activity shows the share guest session.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("activity status=%d body=%s", rec.Code, rec.Body.String())
	}
	activity := dataMap(t, rec)
	if !strings.Contains(rec.Body.String(), "分享访客") || !strings.Contains(rec.Body.String(), "web--1-browser-a") {
		t.Fatalf("activity missing share guest: %s", rec.Body.String())
	}
	sessions, _ := activity["sessions"].([]any)
	found := false
	for _, raw := range sessions {
		row, _ := raw.(map[string]any)
		if row["device_id"] == "web--1-browser-a" && row["member_name"] == "分享访客" {
			found = true
		}
	}
	if !found {
		t.Fatalf("activity sessions=%v", activity["sessions"])
	}

	// Admin ends the guest session; the next heartbeat reports ended_by_admin.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/activity/sessions/web--1-browser-a/end", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("activity end status=%d body=%s", rec.Code, rec.Body.String())
	}
	beatBody["position_ms"] = 40000
	rec = postJSON(t, app, base+"/playback/progress", beatBody)
	if rec.Code != http.StatusOK {
		t.Fatalf("share progress after end status=%d body=%s", rec.Code, rec.Body.String())
	}
	state = dataMap(t, rec)
	if state["ended_by_admin"] != true || state["position_ms"] != float64(40000) {
		t.Fatalf("share progress after end=%s", jsonString(state))
	}
	// Stop ends the live session and does not report ended_by_admin.
	rec = postJSON(t, app, base+"/playback/progress", map[string]any{
		"media_item_id": 1, "season_number": 0, "episode_number": 0,
		"event": "stop", "device_id": "browser-a",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("share progress stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["ended_by_admin"] != false {
		t.Fatalf("share progress stop=%s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/activity", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("activity after stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), "web--1-browser-a") {
		t.Fatalf("share guest session still in activity: %s", rec.Body.String())
	}
}

func TestSharePlaybackAccessGatesAndTokenExpiry(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	dir := t.TempDir()
	media := writeMediaFile(t, dir, "movie.mkv", []byte(strings.Repeat("FAKE-MEDIA-BYTES", 64)))
	setFileRow(t, app, 1, media, "mkv")

	// Locked share rejects every playback endpoint before body validation.
	col := collectionCreate(t, app, admin, `{"name":"密码合集","item_ids":[1]}`)
	colID := int64(col["id"].(float64))
	lockedShare := shareCreateCollection(t, app, admin, colID, `{"password":"k7pw2m"}`)
	lockedSlug := shareSlugOf(t, lockedShare)
	lockedBase := "/api/v1/share/" + lockedSlug
	rec := postJSON(t, app, lockedBase+"/playback/decide", map[string]any{})
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("locked decide status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "SHARE_LOCKED" || key != "errors.share.passwordRequired" {
		t.Fatalf("locked decide code/key=%q/%q", code, key)
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/playback/progress"},
		{http.MethodPost, "/playback/sessions"},
		{http.MethodPost, "/playback/sessions/abc/ping"},
		{http.MethodDelete, "/playback/sessions/abc"},
		{http.MethodGet, "/playback/items/1"},
		{http.MethodGet, "/playback/items/1/episodes?season_number=1"},
		{http.MethodGet, "/playback/sessions/abc/diagnostics?token=x"},
	} {
		rec = doRequest(t, app, tc.method, lockedBase+tc.path, "", nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("locked %s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	rec = doRequest(t, app, http.MethodPost, lockedBase+"/unlock", `{"password":"k7pw2m"}`, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock status=%d body=%s", rec.Code, rec.Body.String())
	}
	cookie := shareCookieOf(t, rec)
	if cookie == nil {
		t.Fatal("unlock did not issue share cookie")
	}
	rec = postJSON(t, app, lockedBase+"/playback/decide", map[string]any{
		"file_id": 1, "capability": sharePlaybackCapability(),
	}, cookie)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlocked decide status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Expired share is 404 and its cookie no longer helps.
	past := time.Now().UTC().Add(-time.Minute).Format("2006-01-02 15:04:05.000000")
	if _, err := app.DB.SQL.Exec(`UPDATE media_share SET expires_at = ? WHERE slug = ?`, past, lockedSlug); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, lockedBase+"/playback/items/1", "", nil, cookie)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired playback item status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "SHARE_EXPIRED" || key != "errors.share.expired" {
		t.Fatalf("expired playback code/key=%q/%q", code, key)
	}

	// Revoked share is 404.
	activeShare := shareCreateCollection(t, app, admin, colID, `{}`)
	activeSlug := shareSlugOf(t, activeShare)
	activeID := int64(activeShare["id"].(float64))
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/shares/%d", activeID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("revoke share status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = postJSON(t, app, "/api/v1/share/"+activeSlug+"/playback/progress", map[string]any{
		"media_item_id": 1, "event": "start",
	})
	if rec.Code != http.StatusNotFound {
		t.Fatalf("revoked progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, _ := errorFields(t, rec); code != "SHARE_NOT_FOUND" {
		t.Fatalf("revoked progress code=%q", code)
	}

	// A share close to expiry caps the stream token lifetime.
	itemShare := shareCreateItem(t, app, admin, 1, 1, `{}`)
	itemSlug := shareSlugOf(t, itemShare)
	expires := time.Now().UTC().Add(90 * time.Second).Truncate(time.Second)
	if _, err := app.DB.SQL.Exec(`UPDATE media_share SET expires_at = ? WHERE slug = ?`,
		expires.Format("2006-01-02 15:04:05.000000"), itemSlug); err != nil {
		t.Fatal(err)
	}
	rec = postJSON(t, app, "/api/v1/share/"+itemSlug+"/playback/sessions", map[string]any{
		"file_id": 1, "capability": sharePlaybackCapability(),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("near-expiry start status=%d body=%s", rec.Code, rec.Body.String())
	}
	streamURL := dataMap(t, rec)["stream_url"].(string)
	token := extractTokenFromURL(t, streamURL)
	payload := decodeTokenPayload(t, token)
	exp, _ := payload["exp"].(float64)
	if int64(exp) > expires.Unix() || int64(exp) <= time.Now().Unix() {
		t.Fatalf("near-expiry token exp=%v share expires=%d", exp, expires.Unix())
	}
	// Once the share expires the token is rejected.
	if _, err := app.DB.SQL.Exec(`UPDATE media_share SET expires_at = ? WHERE slug = ?`, past, itemSlug); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, streamURL, "", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expired stream token status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playback.urlExpired" {
		t.Fatalf("expired stream token key=%q", key)
	}
}

func scalarCount(t *testing.T, app *App, query string) int {
	t.Helper()
	var n int
	if err := app.DB.SQL.QueryRow(query).Scan(&n); err != nil {
		t.Fatalf("count query %q: %v", query, err)
	}
	return n
}
