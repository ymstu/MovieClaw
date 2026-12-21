package httpapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
)

type jfLoginResult struct {
	Token  string
	UserID string
}

func jfAuthHeader(deviceID string) string {
	return `MediaBrowser Client="test", Device="cli", DeviceId="` + deviceID + `", Version="1.0"`
}

func jfLogin(t *testing.T, app *App, username, password, deviceID string) jfLoginResult {
	t.Helper()
	body := `{"Username":"` + username + `","Pw":"` + password + `"}`
	rec := doRequest(t, app, http.MethodPost, "/Users/AuthenticateByName", body, map[string]string{
		"Authorization": jfAuthHeader(deviceID),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("jellyfin login status=%d body=%s", rec.Code, rec.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode login: %v", err)
	}
	token, _ := out["AccessToken"].(string)
	user, _ := out["User"].(map[string]any)
	id, _ := user["Id"].(string)
	if token == "" || id == "" {
		t.Fatalf("login response missing token/user: %s", rec.Body.String())
	}
	return jfLoginResult{Token: token, UserID: id}
}

func TestM1JellyfinAuthAndPublicGuard(t *testing.T) {
	app := newAcceptanceTestApp(t)

	for _, prefix := range []string{"", "/emby"} {
		pub := doRequest(t, app, http.MethodGet, prefix+"/System/Info/Public", "", nil)
		if pub.Code != http.StatusOK {
			t.Errorf("%s public info status=%d body=%s", prefix, pub.Code, pub.Body.String())
		}
		me := doRequest(t, app, http.MethodGet, prefix+"/Users/Me", "", nil)
		if me.Code != http.StatusUnauthorized || me.Body.Len() != 0 {
			t.Errorf("%s anon me status=%d body=%q", prefix, me.Code, me.Body.String())
		}
		items := doRequest(t, app, http.MethodGet, prefix+"/Items", "", nil)
		if items.Code != http.StatusUnauthorized || items.Body.Len() != 0 {
			t.Errorf("%s anon items status=%d body=%q", prefix, items.Code, items.Body.String())
		}
	}

	noIdentity := doRequest(t, app, http.MethodPost, "/Users/AuthenticateByName", `{"Username":"admin","Pw":"s3cret-pass"}`, nil)
	if noIdentity.Code != http.StatusBadRequest || noIdentity.Body.String() != "Error processing request." {
		t.Errorf("login without identity status=%d body=%q", noIdentity.Code, noIdentity.Body.String())
	}
	partial := doRequest(t, app, http.MethodPost, "/Users/AuthenticateByName", `{"Username":"admin","Pw":"s3cret-pass"}`, map[string]string{
		"Authorization": `MediaBrowser Client="test", Device="cli", DeviceId="dev-1"`,
	})
	if partial.Code != http.StatusBadRequest || partial.Body.String() != "Error processing request." {
		t.Errorf("login partial identity status=%d body=%q", partial.Code, partial.Body.String())
	}
	badPw := doRequest(t, app, http.MethodPost, "/Users/AuthenticateByName", `{"Username":"admin","Pw":"wrong"}`, map[string]string{
		"Authorization": jfAuthHeader("dev-bad"),
	})
	if badPw.Code != http.StatusUnauthorized || badPw.Body.String() != "Error processing request." {
		t.Errorf("login bad pw status=%d body=%q", badPw.Code, badPw.Body.String())
	}
	invalid := doRequest(t, app, http.MethodGet, "/Users/Me", "", map[string]string{"X-Emby-Token": "not-a-token"})
	if invalid.Code != http.StatusUnauthorized || invalid.Body.Len() != 0 {
		t.Errorf("invalid token status=%d body=%q", invalid.Code, invalid.Body.String())
	}

	login := jfLogin(t, app, "admin", "s3cret-pass", "dev-main")
	headerSets := []map[string]string{
		{"Authorization": `MediaBrowser Token="` + login.Token + `"`},
		{"X-Emby-Authorization": `MediaBrowser Token="` + login.Token + `"`},
		{"X-Emby-Token": login.Token},
		{"X-MediaBrowser-Token": login.Token},
	}
	for i, headers := range headerSets {
		rec := doRequest(t, app, http.MethodGet, "/Users/Me", "", headers)
		if rec.Code != http.StatusOK {
			t.Errorf("token header %d status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	for _, target := range []string{"/Users/Me?ApiKey=" + login.Token, "/Users/Me?api_key=" + login.Token} {
		rec := doRequest(t, app, http.MethodGet, target, "", nil)
		if rec.Code != http.StatusOK {
			t.Errorf("token query %s status=%d body=%s", target, rec.Code, rec.Body.String())
		}
	}

	again := jfLogin(t, app, "admin", "s3cret-pass", "dev-main")
	oldToken := doRequest(t, app, http.MethodGet, "/Users/Me", "", map[string]string{"X-Emby-Token": login.Token})
	if oldToken.Code != http.StatusUnauthorized {
		t.Errorf("old token after relogin status=%d body=%s", oldToken.Code, oldToken.Body.String())
	}
	newToken := doRequest(t, app, http.MethodGet, "/Users/Me", "", map[string]string{"X-Emby-Token": again.Token})
	if newToken.Code != http.StatusOK {
		t.Errorf("new token status=%d body=%s", newToken.Code, newToken.Body.String())
	}
}

func TestM1JellyfinAllRouteTemplates(t *testing.T) {
	app := newAcceptanceTestApp(t)
	raw, err := os.ReadFile("../../acceptance/matrices/jellyfin_matrix.json")
	if err != nil {
		t.Skipf("jellyfin matrix unavailable: %v", err)
	}
	var matrix struct {
		Routes []struct {
			Method string `json:"method"`
			Path   string `json:"path"`
			Auth   string `json:"auth"`
		} `json:"routes"`
	}
	if err := json.Unmarshal(raw, &matrix); err != nil {
		t.Fatalf("decode matrix: %v", err)
	}
	if len(matrix.Routes) != 85 {
		t.Fatalf("matrix routes = %d, want 85", len(matrix.Routes))
	}
	dummy := "0123456789abcdef0123456789abcdef"
	replacer := strings.NewReplacer(
		"{item_id}", dummy, "{user_id}", dummy, "{series_id}", dummy,
		"{media_source_id}", dummy, "{display_preferences_id}", "usersettings",
		"{image_type}", "Primary", "{image_index}", "0", "{width}", "100",
		"{index}", "0", "{start_ticks}", "0", "{container}", "mp4",
		"{fmt}", "srt", "{name}", "init.mp4",
	)
	login := jfLogin(t, app, "admin", "s3cret-pass", "matrix-device")
	auth := map[string]string{"X-Emby-Token": login.Token}
	for _, prefix := range []string{"", "/emby"} {
		for _, rt := range matrix.Routes {
			target := prefix + replacer.Replace(rt.Path)
			anon := doRequest(t, app, rt.Method, target, "", nil)
			if rt.Auth == "public" {
				if anon.Code == http.StatusUnauthorized {
					t.Errorf("public %s %s unexpectedly 401", rt.Method, target)
				}
				continue
			}
			if anon.Code != http.StatusUnauthorized || anon.Body.Len() != 0 {
				t.Errorf("protected anon %s %s status=%d body=%q", rt.Method, target, anon.Code, anon.Body.String())
			}
			authed := doRequest(t, app, rt.Method, target, "", auth)
			if authed.Code == http.StatusUnauthorized || authed.Code >= 500 {
				t.Errorf("protected authed %s %s status=%d body=%q", rt.Method, target, authed.Code, authed.Body.String())
			}
			if strings.HasPrefix(authed.Body.String(), "<!DOCTYPE") || strings.HasPrefix(authed.Body.String(), "<html") {
				t.Errorf("protected authed %s %s returned HTML", rt.Method, target)
			}
		}
	}
}

func TestM1JellyfinItemsAndStreaming(t *testing.T) {
	app := newAcceptanceTestApp(t)
	dir := t.TempDir()
	content := make([]byte, 64*1024)
	for i := range content {
		content[i] = byte(i % 251)
	}
	path := writeMediaFile(t, dir, "Some.Movie.2020.1080p.mkv", content)
	setFileRow(t, app, 1, path, "mkv")

	adminGUID := "4d430000000000000000000100000000"
	lib1GUID := "4d430100000000000000000100000000"
	item1GUID := "4d430200000000000000000100000000"
	item2GUID := "4d430200000000000000000200000000"
	login := jfLogin(t, app, "admin", "s3cret-pass", "items-device")
	auth := map[string]string{"X-Emby-Token": login.Token}

	me := doRequest(t, app, http.MethodGet, "/Users/Me", "", auth)
	if me.Code != http.StatusOK {
		t.Fatalf("me status=%d body=%s", me.Code, me.Body.String())
	}
	meBody := decodeJSON(t, me)
	if meBody["Name"] != "admin" || meBody["Id"] != adminGUID {
		t.Errorf("me = %s", me.Body.String())
	}

	views := decodeJSON(t, doRequest(t, app, http.MethodGet, "/UserViews", "", auth))
	if items, _ := views["Items"].([]any); len(items) < 2 {
		t.Errorf("UserViews Items len=%d: %s", len(items), jsonString(views))
	}
	// Acceptance seed has a favorite on media_item 1 (member 0 sentinel), so the
	// reference emits the virtual 合集 view (CollectionType=boxsets) even though
	// the seed carries no collection rows.
	checkCollectionsView(t, app, auth, "/UserViews")
	checkCollectionsView(t, app, auth, "/emby/UserViews")

	list := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items?ParentId="+lib1GUID, "", auth))
	items, _ := list["Items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["Name"] != "某电影" {
		t.Errorf("library items = %s", jsonString(list))
	}
	rootItems := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items", "", auth))
	if all, _ := rootItems["Items"].([]any); len(all) < 2 {
		t.Errorf("root items = %s", jsonString(rootItems))
	}

	counts := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/Counts", "", auth))
	if _, ok := counts["MovieCount"]; !ok {
		t.Errorf("counts = %s", jsonString(counts))
	}

	latestRaw := doRequest(t, app, http.MethodGet, "/Items/Latest?ParentId="+lib1GUID, "", auth)
	var latest []any
	if err := json.Unmarshal(latestRaw.Body.Bytes(), &latest); err != nil {
		t.Fatalf("latest decode: %v body=%s", err, latestRaw.Body.String())
	}
	if len(latest) != 1 || latest[0].(map[string]any)["Id"] != item1GUID {
		t.Errorf("latest = %s", latestRaw.Body.String())
	}

	seasons := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Shows/"+item2GUID+"/Seasons", "", auth))
	if sItems, _ := seasons["Items"].([]any); len(sItems) != 1 {
		t.Errorf("seasons = %s", jsonString(seasons))
	}
	episodes := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Shows/"+item2GUID+"/Episodes", "", auth))
	if eItems, _ := episodes["Items"].([]any); len(eItems) != 1 {
		t.Errorf("episodes = %s", jsonString(episodes))
	}

	detailRaw := doRequest(t, app, http.MethodGet, "/Items/"+item1GUID, "", auth)
	detail := decodeJSON(t, detailRaw)
	if detail["Name"] != "某电影" || detail["Id"] != item1GUID {
		t.Errorf("detail = %s", detailRaw.Body.String())
	}
	if studios, _ := detail["Studios"].([]any); len(studios) == 0 {
		t.Errorf("detail Studios = %s", detailRaw.Body.String())
	}
	if chapters, _ := detail["Chapters"].([]any); len(chapters) == 0 {
		t.Errorf("detail Chapters empty")
	}

	info := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Items/"+item1GUID+"/PlaybackInfo", "", auth))
	if sources, _ := info["MediaSources"].([]any); len(sources) != 1 || len(info["PlaySessionId"].(string)) != 32 {
		t.Errorf("PlaybackInfo = %s", jsonString(info))
	}
	videosInfo := doRequest(t, app, http.MethodGet, "/Videos/"+item1GUID+"/PlaybackInfo", "", auth)
	if videosInfo.Code != http.StatusNotFound || videosInfo.Body.Len() != 0 {
		t.Errorf("Videos PlaybackInfo status=%d body=%q", videosInfo.Code, videosInfo.Body.String())
	}

	resume := decodeJSON(t, doRequest(t, app, http.MethodGet, "/Users/"+adminGUID+"/Items/Resume", "", auth))
	if _, ok := resume["Items"]; !ok {
		t.Errorf("resume = %s", jsonString(resume))
	}

	prefsRaw := doRequest(t, app, http.MethodGet, "/DisplayPreferences/usersettings?userId="+adminGUID+"&client=web", "", auth)
	prefs := decodeJSON(t, prefsRaw)
	if prefs["Id"] != "3ce5b65d-e116-d731-65d1-efc4a30ec35c" {
		t.Errorf("DisplayPreferences = %s", prefsRaw.Body.String())
	}

	streamPath := "/Videos/" + item1GUID + "/stream?static=true&api_key=" + login.Token
	got := doRequest(t, app, http.MethodGet, streamPath, "", nil)
	if got.Code != http.StatusOK || !bytes.Equal(got.Body.Bytes(), content) {
		t.Errorf("jellyfin stream status=%d len=%d", got.Code, got.Body.Len())
	}
	if ct := got.Header().Get("Content-Type"); ct != "video/x-matroska" {
		t.Errorf("jellyfin stream Content-Type=%q", ct)
	}
	part := doRequest(t, app, http.MethodGet, streamPath, "", map[string]string{"Range": "bytes=4-13"})
	if part.Code != http.StatusPartialContent || !bytes.Equal(part.Body.Bytes(), content[4:14]) {
		t.Errorf("jellyfin range status=%d bodylen=%d", part.Code, part.Body.Len())
	}
	head := doRequest(t, app, http.MethodHead, "/emby"+streamPath, "", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Errorf("jellyfin emby HEAD status=%d len=%d", head.Code, head.Body.Len())
	}
	nonStatic := doRequest(t, app, http.MethodGet, "/Videos/"+item1GUID+"/stream?api_key="+login.Token, "", nil)
	if nonStatic.Code != http.StatusBadRequest || nonStatic.Body.String() != "Error processing request." {
		t.Errorf("non-static stream status=%d body=%q", nonStatic.Code, nonStatic.Body.String())
	}

	unknownAnon := doRequest(t, app, http.MethodGet, "/Items/"+item1GUID+"/NothingHere", "", nil)
	if unknownAnon.Code != http.StatusUnauthorized || unknownAnon.Body.Len() != 0 {
		t.Errorf("unknown anon status=%d body=%q", unknownAnon.Code, unknownAnon.Body.String())
	}
	unknownAuthed := doRequest(t, app, http.MethodGet, "/Items/"+item1GUID+"/NothingHere", "", auth)
	if unknownAuthed.Code != http.StatusNotFound || unknownAuthed.Body.Len() != 0 {
		t.Errorf("unknown authed status=%d body=%q", unknownAuthed.Code, unknownAuthed.Body.String())
	}

	if _, err := app.DB.SQL.Exec("UPDATE library SET access_mode = 'restricted' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	memberLogin := jfLogin(t, app, "family", "family-pass-1", "member-device")
	memberAuth := map[string]string{"X-Emby-Token": memberLogin.Token}
	hidden := doRequest(t, app, http.MethodGet, "/Items/"+item2GUID, "", memberAuth)
	if hidden.Code != http.StatusNotFound || hidden.Body.Len() != 0 {
		t.Errorf("member hidden item status=%d body=%q", hidden.Code, hidden.Body.String())
	}
	hiddenStream := doRequest(t, app, http.MethodGet, "/Videos/"+item2GUID+"/stream?static=true&api_key="+memberLogin.Token, "", nil)
	if hiddenStream.Code != http.StatusNotFound || hiddenStream.Body.Len() != 0 {
		t.Errorf("member hidden stream status=%d body=%q", hiddenStream.Code, hiddenStream.Body.String())
	}
}

func jsonString(v any) string {
	raw, _ := json.Marshal(v)
	return string(raw)
}

// TestM1JellyfinUserViewsCollectionsGate pins the reference gate: the virtual
// 「合集」 view appears only when the viewer actually has a non-empty collection.
// The acceptance seed's builtin 「我的收藏」 (favorite sentinel on media_item 1)
// makes it non-empty; clearing favorites must drop it again on both mounts.
func TestM1JellyfinUserViewsCollectionsGate(t *testing.T) {
	app := newAcceptanceTestApp(t)
	login := jfLogin(t, app, "admin", "s3cret-pass", "views-device")
	auth := map[string]string{"X-Emby-Token": login.Token}

	if _, err := app.DB.SQL.Exec("DELETE FROM playback_state"); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/UserViews", "/emby/UserViews"} {
		body := decodeJSON(t, doRequest(t, app, http.MethodGet, path, "", auth))
		items, _ := body["Items"].([]any)
		if len(items) != 2 {
			t.Errorf("%s Items len=%d want 2 without collections: %s", path, len(items), jsonString(body))
		}
		for _, raw := range items {
			if view, _ := raw.(map[string]any); view["CollectionType"] == "boxsets" {
				t.Errorf("%s listed 合集 view without any collection member", path)
			}
		}
	}

	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(id, created_at, updated_at, member_id, media_item_id, season_number, episode_number,
 position_ms, played, play_count, is_favorite, last_played_at, favorited_at)
VALUES (9001, '2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 0, 1, 0, 0, 0, 0, 0, 1,
        '2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000')`); err != nil {
		t.Fatal(err)
	}
	checkCollectionsView(t, app, auth, "/UserViews")
	checkCollectionsView(t, app, auth, "/emby/UserViews")
}

// checkCollectionsView asserts the virtual 「合集」 view (CollectionType=boxsets)
// is listed with the reference field shape, on either Jellyfin mount.
func checkCollectionsView(t *testing.T, app *App, auth map[string]string, path string) {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, path, "", auth)
	if rec.Code != http.StatusOK {
		t.Fatalf("%s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	items, _ := body["Items"].([]any)
	if len(items) != 3 {
		t.Fatalf("%s Items len=%d want 3: %s", path, len(items), rec.Body.String())
	}
	if total, _ := body["TotalRecordCount"].(float64); int(total) != len(items) {
		t.Errorf("%s TotalRecordCount=%v len=%d", path, body["TotalRecordCount"], len(items))
	}
	if start, _ := body["StartIndex"].(float64); int(start) != 0 {
		t.Errorf("%s StartIndex=%v want 0", path, body["StartIndex"])
	}
	var collections map[string]any
	for _, raw := range items {
		view, _ := raw.(map[string]any)
		if view["CollectionType"] == "boxsets" {
			collections = view
		}
	}
	if collections == nil {
		t.Fatalf("%s missing virtual 合集 view: %s", path, rec.Body.String())
	}
	if collections["Type"] != "CollectionFolder" || collections["IsFolder"] != true {
		t.Errorf("%s 合集 view type=%v isFolder=%v", path, collections["Type"], collections["IsFolder"])
	}
	if collections["Name"] != "合集" || collections["Id"] != "4d430000000000000000000300000000" {
		t.Errorf("%s 合集 view name=%v id=%v", path, collections["Name"], collections["Id"])
	}
	userData, _ := collections["UserData"].(map[string]any)
	if userData == nil || userData["Key"] != collections["Id"] || userData["ItemId"] != collections["Id"] {
		t.Errorf("%s 合集 UserData=%v", path, collections["UserData"])
	}
}
