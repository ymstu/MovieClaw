package httpapi

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func postJSON(t *testing.T, app *App, target string, body map[string]any, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	return doRequest(t, app, http.MethodPost, target, string(raw), nil, cookies...)
}

func TestM1PlaybackItemIncludesThumbURL(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET thumb_file = '1/thumb.jpg' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/items/1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("playback item status=%d body=%s", rec.Code, rec.Body.String())
	}
	item := dataMap(t, rec)
	thumb, _ := item["thumb_url"].(string)
	if !strings.HasPrefix(thumb, "/images/assets/1/thumb.jpg?v=") {
		t.Fatalf("playback item thumb_url=%q body=%s", thumb, rec.Body.String())
	}
}

func TestM1UpNextUsesEpisodeStill(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	now := formatDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(id, created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, favorited_at, continue_dismissed)
VALUES (2, ?, ?, 0, 2, 1, 1, 60000, 0, 0, 0, '2026-02-01 00:00:00.000000', NULL, 0)`, now, now); err != nil {
		t.Fatal(err)
	}
	upNextStill := func() string {
		t.Helper()
		rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/up-next", "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("up-next status=%d body=%s", rec.Code, rec.Body.String())
		}
		items, _ := dataMap(t, rec)["items"].([]any)
		for _, raw := range items {
			item := raw.(map[string]any)
			if int64(item["media_item_id"].(float64)) == 2 {
				still, _ := item["episode_still_url"].(string)
				return still
			}
		}
		t.Fatalf("up-next missing tv item: %s", rec.Body.String())
		return ""
	}

	if _, err := app.DB.SQL.Exec(`UPDATE media_episode SET still_file = 'stills/s01e01.jpg', still_path = '/tmdb-still.jpg'
WHERE media_item_id = 2 AND season_number = 1 AND episode_number = 1`); err != nil {
		t.Fatal(err)
	}
	if got := upNextStill(); !strings.HasPrefix(got, "/images/assets/stills/s01e01.jpg?v=") {
		t.Fatalf("local episode still=%q", got)
	}

	if _, err := app.DB.SQL.Exec(`UPDATE media_episode SET still_file = NULL, still_path = '/tmdb-still.jpg'
WHERE media_item_id = 2 AND season_number = 1 AND episode_number = 1`); err != nil {
		t.Fatal(err)
	}
	if got := upNextStill(); !strings.HasSuffix(got, "/tmdb-still.jpg") {
		t.Fatalf("tmdb episode still=%q", got)
	}
}

func TestM1PlaybackResumeUsesUnitQuery(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	// 电影 (0, 0) 沿用验收种子里的续播点与片长。
	movie := doRequest(t, app, http.MethodGet, "/api/v1/playback/resume?media_item_id=1", "", nil, admin...)
	if movie.Code != http.StatusOK {
		t.Fatalf("movie resume status=%d body=%s", movie.Code, movie.Body.String())
	}
	movieData := dataMap(t, movie)
	if movieData["position_ms"].(float64) != 60000 || movieData["duration_ms"].(float64) != 5700000 {
		t.Errorf("movie resume = %#v", movieData)
	}

	now := formatDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, favorited_at, continue_dismissed)
VALUES (?, ?, 0, 2, 1, 1, 888615, 0, 2, 0, ?, NULL, 0)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	episode := doRequest(t, app, http.MethodGet, "/api/v1/playback/resume?media_item_id=2&season_number=1&episode_number=1", "", nil, admin...)
	if episode.Code != http.StatusOK {
		t.Fatalf("episode resume status=%d body=%s", episode.Code, episode.Body.String())
	}
	episodeData := dataMap(t, episode)
	if episodeData["position_ms"].(float64) != 888615 || episodeData["duration_ms"].(float64) != 2700000 || episodeData["play_count"].(float64) != 2 {
		t.Errorf("episode resume = %#v", episodeData)
	}
	otherSeason := doRequest(t, app, http.MethodGet, "/api/v1/playback/resume?media_item_id=2&season_number=2&episode_number=1", "", nil, admin...)
	if otherSeason.Code != http.StatusOK {
		t.Fatalf("other season resume status=%d body=%s", otherSeason.Code, otherSeason.Body.String())
	}
	if otherData := dataMap(t, otherSeason); otherData["position_ms"].(float64) != 0 || otherData["play_count"].(float64) != 0 {
		t.Errorf("other season resume = %#v", otherData)
	}

	for _, tc := range []struct {
		target, field string
	}{
		{"/api/v1/playback/resume?media_item_id=2&season_number=abc", "season_number"},
		{"/api/v1/playback/resume?media_item_id=2&episode_number=abc", "episode_number"},
		{"/api/v1/playback/resume?media_item_id=2&season_number=", "season_number"},
	} {
		rec := doRequest(t, app, http.MethodGet, tc.target, "", nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s status=%d body=%s", tc.target, rec.Code, rec.Body.String())
			continue
		}
		body := decodeJSON(t, rec)
		if body["code"] != "VALIDATION_ERROR" {
			t.Errorf("%s code=%v body=%s", tc.target, body["code"], rec.Body.String())
			continue
		}
		details, _ := body["details"].([]any)
		if len(details) == 0 {
			t.Errorf("%s missing details: %s", tc.target, rec.Body.String())
			continue
		}
		first, _ := details[0].(map[string]any)
		if first["type"] != "int_parsing" {
			t.Errorf("%s type=%v", tc.target, first["type"])
		}
		loc, _ := first["location"].([]any)
		if len(loc) != 2 || loc[1] != tc.field {
			t.Errorf("%s location=%#v", tc.target, loc)
		}
	}
}

func TestM1PlaybackDecideContract(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	direct := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"media_item_id": 1, "file_id": 1,
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mkv"},
		},
	}, admin...)
	if direct.Code != http.StatusOK {
		t.Fatalf("direct decide status=%d body=%s", direct.Code, direct.Body.String())
	}
	plan := dataMap(t, direct)
	if plan["outcome"] != "plan" || plan["tier"].(float64) != 0 || plan["container"] != "mp4" || plan["file_id"].(float64) != 1 {
		t.Errorf("direct plan = %#v", plan)
	}

	universal := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id": 1, "capability": map[string]any{"universal": true},
	}, admin...)
	if universal.Code != http.StatusOK {
		t.Fatalf("universal decide status=%d body=%s", universal.Code, universal.Body.String())
	}
	if data := dataMap(t, universal); data["tier"].(float64) != 0 || data["container"] != "mp4" {
		t.Errorf("universal plan = %#v", data)
	}
}

func TestM1PlaybackDecideUnsupportedAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)

	cases := []map[string]any{
		{"video": []any{map[string]any{"codec": "hevc"}}, "audio": []any{map[string]any{"codec": "aac"}}, "containers": []any{"mkv"}},
		{"video": []any{map[string]any{"codec": "h264", "max_height": 1080}}, "audio": []any{map[string]any{"codec": "aac"}}, "containers": []any{}},
		{"video": []any{map[string]any{"codec": "h264", "max_height": 720}}, "audio": []any{map[string]any{"codec": "aac"}}, "containers": []any{"mkv"}},
		{"video": []any{map[string]any{"codec": "h264", "max_height": 1080}}, "audio": []any{map[string]any{"codec": "ac3"}}, "containers": []any{"mkv"}},
	}
	for i, capability := range cases {
		rec := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
			"media_item_id": 1, "file_id": 1, "capability": capability,
		}, admin...)
		if rec.Code != http.StatusOK {
			t.Errorf("case %d status=%d body=%s", i, rec.Code, rec.Body.String())
			continue
		}
		plan := dataMap(t, rec)
		if plan["outcome"] != "plan" || plan["tier"].(float64) != 3 || plan["container"] != "hls-fmp4" || plan["file_id"].(float64) != 1 {
			t.Errorf("case %d plan = %#v", i, plan)
		}
		if video, ok := plan["video"].(map[string]any); !ok || video["action"] != "transcode" || video["codec"] != "h264" || video["height"].(float64) != 1080 {
			t.Errorf("case %d video = %#v", i, plan["video"])
		}
		if audio, ok := plan["audio"].(map[string]any); !ok || audio["action"] != "copy" || audio["codec"] != "aac" {
			t.Errorf("case %d audio = %#v", i, plan["audio"])
		}
	}

	top := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id": 1, "max_height": 720,
		"capability": map[string]any{
			"video": []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio": []any{map[string]any{"codec": "aac"}},
		},
	}, admin...)
	if top.Code != http.StatusOK {
		t.Fatalf("top max_height status=%d body=%s", top.Code, top.Body.String())
	}
	topPlan := dataMap(t, top)
	if topPlan["tier"].(float64) != 3 || topPlan["container"] != "hls-fmp4" {
		t.Errorf("top max_height plan = %#v", topPlan)
	}
	if video, ok := topPlan["video"].(map[string]any); !ok || video["action"] != "transcode" || video["height"].(float64) != 720 {
		t.Errorf("top max_height video = %#v", topPlan["video"])
	}
}

func TestM1PlaybackValidationAndVisibility(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	missingCap := postJSON(t, app, "/api/v1/playback/decide", map[string]any{"file_id": 1}, admin...)
	if missingCap.Code != http.StatusUnprocessableEntity {
		t.Errorf("missing capability status=%d body=%s", missingCap.Code, missingCap.Body.String())
	}
	noTarget := postJSON(t, app, "/api/v1/playback/decide", map[string]any{"capability": map[string]any{"universal": true}}, admin...)
	if noTarget.Code != http.StatusBadRequest {
		t.Errorf("no target status=%d body=%s", noTarget.Code, noTarget.Body.String())
	}
	if _, err := app.DB.SQL.Exec("UPDATE library SET access_mode = 'restricted' WHERE id = 2"); err != nil {
		t.Fatal(err)
	}
	hidden := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id": 2, "capability": map[string]any{"universal": true},
	}, member...)
	if hidden.Code != http.StatusNotFound {
		t.Errorf("member hidden file status=%d body=%s", hidden.Code, hidden.Body.String())
	}
	visible := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id": 1, "capability": map[string]any{"universal": true},
	}, member...)
	if visible.Code != http.StatusOK {
		t.Errorf("member visible file status=%d body=%s", visible.Code, visible.Body.String())
	}
}
