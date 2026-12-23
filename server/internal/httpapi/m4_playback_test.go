package httpapi

import (
	"net/http"
	"strconv"
	"testing"
)

func TestPlaybackPolicyGetSet(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/policy", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/policy", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("admin policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["software_transcode_enabled"] != false || data["played_threshold_percent"].(float64) != 90 {
		t.Fatalf("default policy=%v", data)
	}
	if _, ok := data["hw_backends"].([]any); !ok {
		t.Fatalf("hw_backends should be array: %v", data)
	}

	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/policy", `{"played_threshold_percent":79}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid threshold status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/policy",
		`{"software_transcode_enabled":true,"played_threshold_percent":85,"cloud_stream_mode":"relay"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("set policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["software_transcode_enabled"] != true || data["played_threshold_percent"].(float64) != 85 || data["cloud_stream_mode"] != "relay" {
		t.Fatalf("updated policy=%v", data)
	}
	// Partial update keeps other fields.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/policy", `{"trickplay_enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("partial policy status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["software_transcode_enabled"] != true || data["trickplay_enabled"] != false {
		t.Fatalf("partial policy=%v", data)
	}
}

func TestPlaybackAutoSkipPreferences(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)

	rec := doRequest(t, app, http.MethodPut, "/api/v1/playback/auto-skip", `{"enabled":false}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("auto-skip status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/auto-skip/intro/42", `{"enabled":true}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("intro enable status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/auto-skip/intro/43", `{"enabled":true}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("intro2 enable status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/auto-skip/intro/42", `{"enabled":false}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("intro disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	var enabled int
	var raw string
	if err := app.DB.SQL.QueryRow(`SELECT auto_skip, auto_skip_intro_item_ids FROM playback_preference WHERE member_id = 1`).Scan(&enabled, &raw); err != nil {
		t.Fatalf("preference row: %v", err)
	}
	if enabled != 0 || raw != "[43]" {
		t.Fatalf("preference enabled=%d raw=%q", enabled, raw)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/playback/auto-skip/intro/0", `{"enabled":true}`, nil, member...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("intro zero status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPlaybackMarksAndProgress(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)

	var itemID, fileID int64
	var season, episode int
	err := app.DB.SQL.QueryRow(`
SELECT lf.media_item_id, lf.id, lf.season_number, lf.episode_number
FROM library_file lf JOIN media_item mi ON mi.id = lf.media_item_id
WHERE lf.state = 'in_place' AND mi.kind = 'movie'
ORDER BY lf.id LIMIT 1`).Scan(&itemID, &fileID, &season, &episode)
	if err != nil {
		t.Fatalf("find movie file: %v", err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds = 600 WHERE id = ?`, fileID); err != nil {
		t.Fatal(err)
	}

	// Marks: favorite + played on a movie leaf.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/marks",
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"favorite":true}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("set favorite status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["is_favorite"] != true || data["played"] != false {
		t.Fatalf("favorite marks=%v", data)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/marks",
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"played":true}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("set played status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["played"] != true || data["is_favorite"] != true {
		t.Fatalf("played marks=%v", data)
	}
	// Mark unplayed resets play_count and last_played_at.
	doRequest(t, app, http.MethodPost, "/api/v1/playback/marks",
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"played":false}`, nil, member...)
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/marks?media_item_id="+strconv.FormatInt(itemID, 10), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get marks status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["played"] != false || data["is_favorite"] != true {
		t.Fatalf("after unplayed marks=%v", data)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/marks",
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"episode_number":1}`, nil, member...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("season required status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/marks",
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`}`, nil, member...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("mark required status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Progress: start, mid-progress, complete.
	progressURL := "/api/v1/playback/progress"
	rec = doRequest(t, app, http.MethodPost, progressURL,
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"season_number":`+strconv.Itoa(season)+`,"episode_number":`+strconv.Itoa(episode)+`,"event":"start","file_id":`+strconv.FormatInt(fileID, 10)+`}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("start status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["play_count"].(float64) != 1 {
		t.Fatalf("start state=%v", data)
	}
	rec = doRequest(t, app, http.MethodPost, progressURL,
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"season_number":`+strconv.Itoa(season)+`,"episode_number":`+strconv.Itoa(episode)+`,"position_ms":300000,"file_id":`+strconv.FormatInt(fileID, 10)+`}`, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("progress status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["position_ms"].(float64) != 300000 || data["played"] != false {
		t.Fatalf("mid progress state=%v", data)
	}
	// Below 5% resets resume point but keeps played false.
	rec = doRequest(t, app, http.MethodPost, progressURL,
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"season_number":`+strconv.Itoa(season)+`,"episode_number":`+strconv.Itoa(episode)+`,"position_ms":10000,"file_id":`+strconv.FormatInt(fileID, 10)+`}`, nil, member...)
	data = dataMap(t, rec)
	if data["position_ms"].(float64) != 0 || data["played"] != false {
		t.Fatalf("below threshold state=%v", data)
	}
	rec = doRequest(t, app, http.MethodPost, progressURL,
		`{"media_item_id":`+strconv.FormatInt(itemID, 10)+`,"season_number":`+strconv.Itoa(season)+`,"episode_number":`+strconv.Itoa(episode)+`,"position_ms":595000,"file_id":`+strconv.FormatInt(fileID, 10)+`}`, nil, member...)
	data = dataMap(t, rec)
	if data["position_ms"].(float64) != 0 || data["played"] != true {
		t.Fatalf("completed state=%v", data)
	}
	var logs int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM playback_log WHERE member_id = 1 AND media_item_id = ?`, itemID).Scan(&logs); err != nil || logs == 0 {
		t.Fatalf("playback logs=%d err=%v", logs, err)
	}

	// History clear by item.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/playback/history?scope=item&media_item_id="+strconv.FormatInt(itemID, 10), "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("clear history status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["deleted_states"].(float64) < 1 {
		t.Fatalf("clear history=%v", data)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/marks?media_item_id="+strconv.FormatInt(itemID, 10), "", nil, member...)
	data = dataMap(t, rec)
	if data["is_favorite"] != false || data["played"] != false {
		t.Fatalf("after clear marks=%v", data)
	}
}
