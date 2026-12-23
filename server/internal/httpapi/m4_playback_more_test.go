package httpapi

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func insertPlaybackLog(t *testing.T, app *App, memberID, itemID int64, kind, title string, season, episode int, started, lastSeen time.Time, ended *time.Time, watched, startPos, endPos int64, completed bool, client, deviceName string) int64 {
	t.Helper()
	var endedArg any
	if ended != nil {
		endedArg = settings.FormatDBTime(*ended)
	}
	res, err := app.DB.SQL.Exec(`
INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, season_number, episode_number,
 device_id, client, device_name, started_at, last_seen_at, ended_at,
 start_position_ms, end_position_ms, watched_ms, completed)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'dev', ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		formatDBNow(), formatDBNow(), memberID, itemID, kind, title, season, episode,
		client, deviceName, settings.FormatDBTime(started), settings.FormatDBTime(lastSeen), endedArg,
		startPos, endPos, watched, boolToInt(completed))
	if err != nil {
		t.Fatalf("insert playback_log: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestPlaybackHistoryListPaginationVisibilityAndFallback(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/history", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member history status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, q := range []string{"scope=bad", "limit=0", "limit=201", "before=abc"} {
		if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/history?"+q, "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("history %s status=%d body=%s", q, rec.Code, rec.Body.String())
		}
	}

	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < 5; i++ {
		started := now.Add(-time.Duration(i/2) * time.Hour)
		ended := started.Add(10 * time.Minute)
		insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0,
			started, ended, &ended, int64(1000*(i+1)), 0, 2_850_000, false, "Infuse", "Apple TV")
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/history?limit=2", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("history page1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	first := dataMap(t, rec)
	entries := first["entries"].([]any)
	if len(entries) != 2 {
		t.Fatalf("page1 entries=%v", entries)
	}
	e0 := entries[0].(map[string]any)
	e1 := entries[1].(map[string]any)
	if e0["watched_ms"].(float64) != 2000 || e1["watched_ms"].(float64) != 1000 {
		t.Fatalf("page1 watched=%v,%v", e0["watched_ms"], e1["watched_ms"])
	}
	if first["has_more"] != true || first["next_cursor"] == nil {
		t.Fatalf("page1 pagination=%v", first)
	}
	media := e0["media"].(map[string]any)
	if media["title"] != "某电影" || media["media_item_id"].(float64) != 1 || media["library_id"].(float64) != 1 ||
		media["browsable"] != true || media["kind"] != "movie" || media["year"].(float64) != 2020 ||
		media["poster_url"] == nil || media["duration_ms"] != nil {
		t.Fatalf("history media=%v", media)
	}
	if e0["member_name"] != "admin" || e0["client"] != "Infuse" || e0["device_name"] != "Apple TV" ||
		e0["duration_ms"].(float64) != 5_700_000 || e0["progress_percent"].(float64) != 50 || e0["completed"] != false {
		t.Fatalf("history entry=%v", e0)
	}
	if e0["started_at"] != settings.FormatAPITime(now) || e0["ended_at"] != settings.FormatAPITime(now.Add(10*time.Minute)) {
		t.Fatalf("history times=%v/%v", e0["started_at"], e0["ended_at"])
	}
	cursor := int64(first["next_cursor"].(float64))

	// A newer row appended between pages must not duplicate old rows.
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0,
		now.Add(time.Minute), now.Add(11*time.Minute), ptrTime(now.Add(11*time.Minute)), 99_000, 0, 1_000_000, false, "Infuse", "Apple TV")

	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/playback/history?limit=2&before=%d", cursor), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("history page2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	second := dataMap(t, rec)
	entries = second["entries"].([]any)
	e0 = entries[0].(map[string]any)
	e1 = entries[1].(map[string]any)
	if e0["watched_ms"].(float64) != 4000 || e1["watched_ms"].(float64) != 3000 {
		t.Fatalf("page2 watched=%v,%v", e0["watched_ms"], e1["watched_ms"])
	}
	cursor = int64(second["next_cursor"].(float64))
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/playback/history?limit=2&before=%d", cursor), "", nil, admin...)
	third := dataMap(t, rec)
	entries = third["entries"].([]any)
	if len(entries) != 1 || entries[0].(map[string]any)["watched_ms"].(float64) != 5000 || third["has_more"] != false || third["next_cursor"] != nil {
		t.Fatalf("page3=%v", third)
	}

	// Hidden library, deleted item, completed entry, effective-end fallback, member filter.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 0 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	hiddenStarted := now.Add(-3 * time.Hour)
	insertPlaybackLog(t, app, 0, 2, "tv", "测试剧集", 1, 1,
		hiddenStarted, now, ptrTime(now), 200_000, 0, 1_000_000, false, "Infuse", "TV")
	deletedStarted := now.Add(-2 * time.Hour)
	insertPlaybackLog(t, app, 0, 999, "movie", "已删片", 0, 0,
		deletedStarted, now, ptrTime(now), 50_000, 0, 50_000, false, "Infuse", "TV")
	completedStarted := now.Add(-90 * time.Minute)
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0,
		completedStarted, now, ptrTime(now), 3_000_000, 0, 5_500_000, false, "Infuse", "TV")
	staleStarted := now.Add(-80 * time.Minute)
	staleLastSeen := now.Add(-70 * time.Minute)
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0,
		staleStarted, staleLastSeen, nil, 111_111, 0, 1_000_000, false, "Infuse", "TV")
	activeStarted := now.Add(-2 * time.Minute)
	insertPlaybackLog(t, app, 0, 1, "movie", "某电影", 0, 0,
		activeStarted, now.Add(-10*time.Second), nil, 222_222, 0, 1_000_000, false, "Infuse", "TV")
	memberStarted := now.Add(-4 * time.Hour)
	insertPlaybackLog(t, app, 1, 1, "movie", "某电影", 0, 0,
		memberStarted, now, ptrTime(now), 333_333, 0, 1_000_000, false, "MovieClaw Web", "Safari")

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/history?limit=200", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("history visible status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["hidden_count"].(float64) != 1 {
		t.Fatalf("hidden_count=%v", data["hidden_count"])
	}
	visibleByMarker := map[float64]map[string]any{}
	for _, raw := range data["entries"].([]any) {
		e := raw.(map[string]any)
		visibleByMarker[e["watched_ms"].(float64)] = e
		if e["media"].(map[string]any)["media_item_id"].(float64) == 2 {
			t.Fatalf("visible scope leaked hidden item: %v", e)
		}
	}
	if _, ok := visibleByMarker[200_000]; ok {
		t.Fatalf("hidden item should be folded")
	}
	completed := visibleByMarker[3_000_000]
	if completed == nil || completed["progress_percent"].(float64) != 96 || completed["completed"] != true {
		t.Fatalf("completed entry=%v", completed)
	}
	stale := visibleByMarker[111_111]
	if stale == nil || stale["ended_at"] != settings.FormatAPITime(staleLastSeen) {
		t.Fatalf("effective_end stale=%v", stale)
	}
	active := visibleByMarker[222_222]
	if active == nil || active["ended_at"] != nil {
		t.Fatalf("effective_end active=%v", active)
	}
	deleted := visibleByMarker[50_000]
	if deleted == nil {
		t.Fatalf("fallback target missing")
	}
	dm := deleted["media"].(map[string]any)
	if dm["title"] != "已删片" || dm["library_id"] != nil || dm["browsable"] != false ||
		dm["poster_url"] != nil || dm["year"] != nil || deleted["duration_ms"] != nil || deleted["completed"] != false {
		t.Fatalf("fallback target=%v entry=%v", dm, deleted)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/history?limit=200&scope=all", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("history all status=%d body=%s", rec.Code, rec.Body.String())
	}
	all := dataMap(t, rec)
	if all["hidden_count"].(float64) != 0 {
		t.Fatalf("scope=all hidden_count=%v", all["hidden_count"])
	}
	foundHidden := false
	for _, raw := range all["entries"].([]any) {
		e := raw.(map[string]any)
		if e["watched_ms"].(float64) != 200_000 {
			continue
		}
		foundHidden = true
		hm := e["media"].(map[string]any)
		if hm["media_item_id"].(float64) != 2 || hm["title"] != "测试剧集" || hm["library_id"].(float64) != 2 ||
			hm["browsable"] != false || hm["episode_title"] != "E1" || hm["season_number"].(float64) != 1 ||
			hm["episode_number"].(float64) != 1 || e["duration_ms"].(float64) != 2_700_000 ||
			e["progress_percent"].(float64) != 37 {
			t.Fatalf("scope=all hidden entry=%v", e)
		}
	}
	if !foundHidden {
		t.Fatalf("scope=all should include hidden item")
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/history?member_id=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("history member filter status=%d body=%s", rec.Code, rec.Body.String())
	}
	filtered := dataMap(t, rec)
	fentries := filtered["entries"].([]any)
	if len(fentries) != 1 || fentries[0].(map[string]any)["member_name"] != "family" || fentries[0].(map[string]any)["watched_ms"].(float64) != 333_333 {
		t.Fatalf("history member filter=%v", filtered)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/history?days=1&limit=200", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("history days status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec); len(got["entries"].([]any)) == 0 {
		t.Fatalf("days=1 should include recent rows: %v", got)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

func TestPlaybackViewingsOfflineMerge(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)

	// Member may only browse library 1; library 2 must be rejected.
	if _, err := app.DB.SQL.Exec(`UPDATE member SET all_libraries = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO member_library_access (created_at, updated_at, member_id, library_id) VALUES (?, ?, 1, 1)`, formatDBNow(), formatDBNow()); err != nil {
		t.Fatal(err)
	}
	// Seed an old dismissal to prove a newer playback brings the title back.
	now := time.Now().UTC()
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(created_at, updated_at, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, member_id, continue_dismissed, continue_dismissed_at)
VALUES (?, ?, 1, 0, 0, 0, 0, 0, 0, NULL, 1, 1, ?)`, formatDBNow(), formatDBNow(), settings.FormatDBTime(now.Add(-24*time.Hour))); err != nil {
		t.Fatal(err)
	}

	// First batch: phone clock is 2 hours ahead; a valid, an invisible, and a missing record.
	phoneNow := now.Add(2 * time.Hour)
	phoneStarted := phoneNow.Add(-10 * time.Minute).Format(time.RFC3339Nano)
	phoneUpdated := phoneNow.Add(-1 * time.Minute).Format(time.RFC3339Nano)
	body := fmt.Sprintf(`{"sent_at":%q,"records":[
 {"viewing_id":"v-0000-0001","media_item_id":1,"started_at":%q,"updated_at":%q,"position_ms":1500000,"watched_ms":1500000},
 {"viewing_id":"v-0000-0002","media_item_id":2,"season_number":1,"episode_number":1,"started_at":%q,"updated_at":%q,"position_ms":600000},
 {"viewing_id":"v-0000-0003","media_item_id":999,"started_at":%q,"updated_at":%q,"position_ms":600000}
]}`, phoneNow.Format(time.RFC3339Nano), phoneStarted, phoneUpdated, phoneStarted, phoneUpdated, phoneStarted, phoneUpdated)
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", body, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewings batch1 status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	results := data["results"].([]any)
	wantStatus := []string{"applied", "rejected", "rejected"}
	ids := []string{"v-0000-0001", "v-0000-0002", "v-0000-0003"}
	for i, raw := range results {
		r := raw.(map[string]any)
		if r["viewing_id"] != ids[i] || r["status"] != wantStatus[i] {
			t.Fatalf("batch1 result[%d]=%v", i, r)
		}
	}

	var logID int64
	var startedRaw, lastSeenRaw, deviceID, client, deviceName string
	var endedRaw sql.NullString
	var endPos, watched, completed int64
	if err := app.DB.SQL.QueryRow(`SELECT id, started_at, last_seen_at, ended_at, device_id, client, device_name, end_position_ms, watched_ms, completed
FROM playback_log WHERE viewing_id = 'v-0000-0001' AND member_id = 1`).Scan(&logID, &startedRaw, &lastSeenRaw, &endedRaw, &deviceID, &client, &deviceName, &endPos, &watched, &completed); err != nil {
		t.Fatalf("viewing log query: %v", err)
	}
	startedAt, err := settings.ParseDBTime(startedRaw)
	if err != nil {
		t.Fatal(err)
	}
	lastSeenAt, err := settings.ParseDBTime(lastSeenRaw)
	if err != nil {
		t.Fatal(err)
	}
	if d := startedAt.Sub(now.Add(-10 * time.Minute)); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("clock-corrected started_at delta=%v", d)
	}
	if d := lastSeenAt.Sub(now.Add(-1 * time.Minute)); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("clock-corrected last_seen_at delta=%v", d)
	}
	if endPos != 1_500_000 || completed != 0 || deviceID == "" || client == "" || deviceName == "" {
		t.Fatalf("log fields endPos=%d completed=%d device=%q client=%q name=%q", endPos, completed, deviceID, client, deviceName)
	}
	if watched != 542_000 {
		t.Fatalf("watched should be capped by wall clock +2s, got %d", watched)
	}
	if endedRaw.Valid && strings.TrimSpace(endedRaw.String) != "" {
		t.Fatalf("ended_at should be null, got %q", endedRaw.String)
	}
	var statePos, played, playCount, dismissed int64
	var lastPlayedRaw string
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, played, play_count, last_played_at, continue_dismissed
FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&statePos, &played, &playCount, &lastPlayedRaw, &dismissed); err != nil {
		t.Fatalf("state query: %v", err)
	}
	if statePos != 1_500_000 || played != 0 || playCount != 1 || dismissed != 0 {
		t.Fatalf("state after viewings pos=%d played=%d count=%d dismissed=%d", statePos, played, playCount, dismissed)
	}
	lastPlayed, _ := settings.ParseDBTime(lastPlayedRaw)
	if d := lastPlayed.Sub(now.Add(-1 * time.Minute)); d < -2*time.Second || d > 2*time.Second {
		t.Fatalf("state last_played_at not corrected: delta=%v", d)
	}

	// Re-sending the same snapshot is idempotent.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", body, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewings resend status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["results"].([]any)[0].(map[string]any)["status"]; got != "applied" {
		t.Fatalf("resend status=%v", got)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*), COALESCE(SUM(play_count), 0) FROM playback_log JOIN playback_state ON playback_state.member_id = playback_log.member_id AND playback_state.media_item_id = playback_log.media_item_id WHERE playback_log.viewing_id = 'v-0000-0001'`).Scan(&endPos, &playCount); err != nil {
		t.Fatal(err)
	}
	if endPos != 1 || playCount != 1 {
		t.Fatalf("resend duplicated log/count rows=%d count=%d", endPos, playCount)
	}

	// Newer snapshot: completes ending, updates log and state; watched is max(old, new).
	now2 := time.Now().UTC()
	body = fmt.Sprintf(`{"sent_at":%q,"records":[{"viewing_id":"v-0000-0001","media_item_id":1,
"started_at":%q,"updated_at":%q,"position_ms":5650000,"watched_ms":300000,"ended":true}]}`,
		now2.Format(time.RFC3339Nano), now2.Add(-30*time.Minute).Format(time.RFC3339Nano), now2.Add(-5*time.Second).Format(time.RFC3339Nano))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", body, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewings update status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["results"].([]any)[0].(map[string]any)["status"]; got != "applied" {
		t.Fatalf("update status=%v", got)
	}
	if err := app.DB.SQL.QueryRow(`SELECT end_position_ms, watched_ms, completed, ended_at FROM playback_log WHERE viewing_id = 'v-0000-0001'`).Scan(&endPos, &watched, &completed, &endedRaw); err != nil {
		t.Fatal(err)
	}
	if endPos != 5_650_000 || watched != 542_000 || completed != 1 || !endedRaw.Valid || endedRaw.String == "" {
		t.Fatalf("updated log endPos=%d watched=%d completed=%d ended=%q", endPos, watched, completed, endedRaw.String)
	}
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, played FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&statePos, &played); err != nil {
		t.Fatal(err)
	}
	if statePos != 0 || played != 1 {
		t.Fatalf("completed state pos=%d played=%d", statePos, played)
	}

	// Older snapshot with a new viewing_id logs but is stale and must not move the state.
	body = fmt.Sprintf(`{"sent_at":%q,"records":[{"viewing_id":"v-0000-0004","media_item_id":1,
"started_at":%q,"updated_at":%q,"position_ms":1000000,"watched_ms":50000}]}`,
		now2.Format(time.RFC3339Nano), now2.Add(-2*time.Hour).Format(time.RFC3339Nano), now2.Add(-time.Hour).Format(time.RFC3339Nano))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", body, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewings stale status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["results"].([]any)[0].(map[string]any)["status"]; got != "stale" {
		t.Fatalf("stale status=%v", got)
	}
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, played, play_count FROM playback_state WHERE member_id = 1 AND media_item_id = 1`).Scan(&statePos, &played, &playCount); err != nil {
		t.Fatal(err)
	}
	if statePos != 0 || played != 1 || playCount != 2 {
		t.Fatalf("stale must not change progress, count=%d pos=%d played=%d", playCount, statePos, played)
	}

	// Untrusted phone clock (>7 days skew): whole batch shifts so the latest record is "just now".
	farPhone := time.Now().UTC().Add(30 * 24 * time.Hour)
	farUpdated := farPhone.Add(-10 * time.Minute)
	farStarted := farUpdated.Add(-5 * time.Minute)
	body = fmt.Sprintf(`{"sent_at":%q,"records":[{"viewing_id":"v-0000-0005","media_item_id":1,
"started_at":%q,"updated_at":%q,"position_ms":0,"watched_ms":0,"ended":true}]}`,
		farPhone.Format(time.RFC3339Nano), farStarted.Format(time.RFC3339Nano), farUpdated.Format(time.RFC3339Nano))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", body, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("viewings untrusted clock status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := dataMap(t, rec)["results"].([]any)[0].(map[string]any)["status"]; got != "applied" {
		t.Fatalf("untrusted clock status=%v", got)
	}
	var farRaw string
	if err := app.DB.SQL.QueryRow(`SELECT last_seen_at FROM playback_log WHERE viewing_id = 'v-0000-0005'`).Scan(&farRaw); err != nil {
		t.Fatal(err)
	}
	farSeen, _ := settings.ParseDBTime(farRaw)
	if d := time.Since(farSeen); d < -2*time.Second || d > 3*time.Second {
		t.Fatalf("untrusted clock should land at now, delta=%v", d)
	}

	// Validation.
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", `{"sent_at":"bad","records":[]}`, nil, member...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad sent_at status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", `{"sent_at":"2026-01-01T00:00:00Z","records":[{"viewing_id":"short","media_item_id":1,"started_at":"2026-01-01T00:00:00Z","updated_at":"2026-01-01T00:00:00Z","position_ms":0}]}`, nil, member...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("short viewing_id status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/viewings", `{"sent_at":"2026-01-01T00:00:00Z","records":[]}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous viewings status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPlaybackMetricsClientLogAndStats(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/stats", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("empty stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	empty := dataMap(t, rec)
	if empty["sessions"].(float64) != 0 || empty["direct_ratio"] != nil || empty["degraded_ratio"] != nil ||
		empty["ttff_p50_ms"] != nil || empty["ttff_p95_ms"] != nil || empty["rebuffer_ratio"] != nil ||
		empty["dropped_ratio"] != nil {
		t.Fatalf("empty stats=%v", empty)
	}
	if tc, ok := empty["tier_counts"].(map[string]any); !ok || len(tc) != 0 {
		t.Fatalf("empty tier_counts=%v", empty["tier_counts"])
	}

	// Legacy snapshot reports.
	for _, body := range []string{
		`{"tier":1,"ttff_ms":200,"watched_ms":90000,"rebuffer_ms":10000,"dropped_frames":5,"total_frames":1000}`,
		`{"tier":0,"ttff_ms":300,"watched_ms":30000,"degraded_from":1,"total_frames":2000}`,
		`{"tier":3,"ttff_ms":100,"watched_ms":60000}`,
	} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", body, nil, member...)
		if rec.Code != http.StatusOK {
			t.Fatalf("legacy metric status=%d body=%s", rec.Code, rec.Body.String())
		}
		data := dataMap(t, rec)
		if data["recorded"] != true {
			t.Fatalf("legacy metric data=%v", data)
		}
		if _, exists := data["undisturbed"]; exists {
			t.Fatalf("legacy metric should not return undisturbed: %v", data)
		}
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/stats", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stats status=%d body=%s", rec.Code, rec.Body.String())
	}
	stats := dataMap(t, rec)
	if stats["sessions"].(float64) != 3 {
		t.Fatalf("stats sessions=%v", stats["sessions"])
	}
	if math.Abs(stats["direct_ratio"].(float64)-2.0/3.0) > 1e-9 || math.Abs(stats["degraded_ratio"].(float64)-1.0/3.0) > 1e-9 {
		t.Fatalf("stats ratios direct=%v degraded=%v", stats["direct_ratio"], stats["degraded_ratio"])
	}
	if stats["ttff_p50_ms"].(float64) != 200 || stats["ttff_p95_ms"].(float64) != 300 {
		t.Fatalf("stats ttff p50=%v p95=%v", stats["ttff_p50_ms"], stats["ttff_p95_ms"])
	}
	if math.Abs(stats["rebuffer_ratio"].(float64)-10000.0/190000.0) > 1e-9 ||
		math.Abs(stats["dropped_ratio"].(float64)-0.005/3.0) > 1e-9 {
		t.Fatalf("stats ratios rebuffer=%v dropped=%v", stats["rebuffer_ratio"], stats["dropped_ratio"])
	}
	tc := stats["tier_counts"].(map[string]any)
	if tc["0"].(float64) != 1 || tc["1"].(float64) != 1 || tc["3"].(float64) != 1 {
		t.Fatalf("tier_counts=%v", tc)
	}

	// Seed a server-side "started" row to verify QoE finish merges into it.
	nowStr := formatDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_metric
(created_at, updated_at, member_id, tier, attempt_id, status, client, source_class, metric_version, detail)
VALUES (?, ?, 0, 1, 'att-1', 'started', 'web', 'unknown', 2, '{"server":{"sessions":[{"outcome":"plan"}]}}')`,
		nowStr, nowStr); err != nil {
		t.Fatalf("seed started attempt: %v", err)
	}
	attemptBody := `{
 "attempt_id":"att-1","tier":1,"outcome":"watched","client":"web",
 "library_file_id":1,"media_item_id":1,"season_number":0,"episode_number":0,
 "first_frame_ms":500,"playing_ms":10000,"watched_ms":120000,"rebuffer_ms":800,"rebuffer_count":2,
 "seek_count":2,"detail":{
   "seeks":[{"outcome":"landed","ms":400,"buffered":true},{"outcome":"landed","ms":2000,"buffered":false}],
   "interruptions":[{"kind":"rebuffer","ms":800},{"kind":"freeze","ms":1200},{"kind":"reconnect","ms":300}],
   "behaviors":[{"misguess":true}],
   "delivery":{"route":"direct","video":{"source_format":"hdr","output_format":"hdr"},"output":{"display_hdr":true},"audio":{},"subtitle":{}}
 }
}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", attemptBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("attempt metric status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["recorded"] != true || data["undisturbed"] != false {
		t.Fatalf("attempt metric data=%v", data)
	}
	var status, outcome, sourceClass, detailRaw, endedAt string
	var ttff, tier, seekInCount, seekInMax, seekOutCount, seekOutMax, freezeCount, freezeMs, reconnectCount, reconnectMs, interruptCount, misguessCount, undisturbed int64
	if err := app.DB.SQL.QueryRow(`SELECT status, outcome, source_class, detail, ended_at, ttff_ms, tier,
seek_in_count, seek_in_max_ms, seek_out_count, seek_out_max_ms,
freeze_count, freeze_ms, reconnect_count, reconnect_ms, interrupt_count, misguess_count, undisturbed
FROM playback_metric WHERE attempt_id = 'att-1'`).Scan(&status, &outcome, &sourceClass, &detailRaw, &endedAt, &ttff, &tier,
		&seekInCount, &seekInMax, &seekOutCount, &seekOutMax,
		&freezeCount, &freezeMs, &reconnectCount, &reconnectMs, &interruptCount, &misguessCount, &undisturbed); err != nil {
		t.Fatalf("attempt row query: %v", err)
	}
	if status != "finished" || outcome != "watched" || sourceClass != "1080p" || ttff != 500 || tier != 1 ||
		seekInCount != 1 || seekInMax != 400 || seekOutCount != 1 || seekOutMax != 2000 ||
		freezeCount != 1 || freezeMs != 1200 || reconnectCount != 1 || reconnectMs != 300 ||
		interruptCount != 2 || misguessCount != 1 || undisturbed != 0 || endedAt == "" {
		t.Fatalf("attempt derived status=%s outcome=%s source=%s ttff=%d tier=%d seeks=%d/%d/%d/%d freeze=%d/%d reconnect=%d/%d int=%d mis=%d und=%d ended=%q",
			status, outcome, sourceClass, ttff, tier, seekInCount, seekInMax, seekOutCount, seekOutMax,
			freezeCount, freezeMs, reconnectCount, reconnectMs, interruptCount, misguessCount, undisturbed, endedAt)
	}
	var detail map[string]any
	if err := json.Unmarshal([]byte(detailRaw), &detail); err != nil {
		t.Fatalf("decode detail: %v", err)
	}
	if _, ok := detail["server"].(map[string]any); !ok {
		t.Fatalf("detail should preserve server block: %v", detail)
	}
	judgement := detail["judgement"].(map[string]any)
	reasons := fmt.Sprint(judgement["reasons"])
	if !strings.Contains(reasons, "seek_slow") || !strings.Contains(reasons, "interrupted") || !strings.Contains(reasons, "misguess") {
		t.Fatalf("judgement reasons=%v", judgement["reasons"])
	}
	if losses, ok := judgement["losses"].([]any); !ok || len(losses) != 0 {
		t.Fatalf("judgement losses=%v", judgement["losses"])
	}

	// Second report on the same attempt merges fields while keeping server block and ttff.
	attemptBody2 := `{"attempt_id":"att-1","tier":1,"outcome":"watched","client":"web","first_frame_ms":700,"detail":{"seeks":[]}}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", attemptBody2, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("attempt metric merge status=%d body=%s", rec.Code, rec.Body.String())
	}
	var firstFrame int64
	if err := app.DB.SQL.QueryRow(`SELECT ttff_ms, first_frame_ms, detail FROM playback_metric WHERE attempt_id = 'att-1'`).Scan(&ttff, &firstFrame, &detailRaw); err != nil {
		t.Fatal(err)
	}
	if ttff != 500 || firstFrame != 700 {
		t.Fatalf("merge should preserve ttff and update first_frame: ttff=%d first=%d", ttff, firstFrame)
	}
	if err := json.Unmarshal([]byte(detailRaw), &detail); err != nil {
		t.Fatal(err)
	}
	if _, ok := detail["server"].(map[string]any); !ok {
		t.Fatalf("merge should preserve server detail: %v", detail)
	}

	// New QoE row with avoidable loss, slow startup, failed outcome.
	attemptBody3 := `{"attempt_id":"att-2","tier":3,"outcome":"failed","client":"ios","first_frame_ms":2500,
"library_file_id":2,"media_item_id":2,"season_number":1,"episode_number":1,
"detail":{"delivery":{"route":"server_transcode","video":{"source_format":"sdr","output_format":"sdr"},"output":{"display_hdr":false},"audio":{},"subtitle":{}}}}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", attemptBody3, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("attempt2 metric status=%d body=%s", rec.Code, rec.Body.String())
	}
	if data := dataMap(t, rec); data["undisturbed"] != false {
		t.Fatalf("attempt2 data=%v", data)
	}
	var status2, detail2 string
	if err := app.DB.SQL.QueryRow(`SELECT status, detail FROM playback_metric WHERE attempt_id = 'att-2'`).Scan(&status2, &detail2); err != nil {
		t.Fatal(err)
	}
	if status2 != "finished" || !strings.Contains(detail2, "server_transcode") || !strings.Contains(detail2, "startup_slow") || !strings.Contains(detail2, "failed") {
		t.Fatalf("attempt2 status=%s detail=%s", status2, detail2)
	}
	// Invalid outcome is sanitized to exited, abnormal_exit maps to abnormal.
	attemptBody4 := `{"attempt_id":"att-3","tier":0,"outcome":"bogus"}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", attemptBody4, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("attempt3 metric status=%d body=%s", rec.Code, rec.Body.String())
	}
	var outcome3 string
	if err := app.DB.SQL.QueryRow(`SELECT outcome, status, undisturbed FROM playback_metric WHERE attempt_id = 'att-3'`).Scan(&outcome3, &status2, &undisturbed); err != nil {
		t.Fatal(err)
	}
	if outcome3 != "exited" || status2 != "finished" || undisturbed != 1 {
		t.Fatalf("sanitized outcome=%s status=%s undisturbed=%d", outcome3, status2, undisturbed)
	}
	attemptBody5 := `{"attempt_id":"att-4","tier":0,"outcome":"abnormal_exit"}`
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", attemptBody5, nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("attempt4 metric status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := app.DB.SQL.QueryRow(`SELECT status FROM playback_metric WHERE attempt_id = 'att-4'`).Scan(&status2); err != nil {
		t.Fatal(err)
	}
	if status2 != "abnormal" {
		t.Fatalf("abnormal_exit status=%s", status2)
	}

	// Validation for metrics.
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", `{"ttff_ms":1}`, nil, member...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("metric missing tier status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/metrics", `{"tier":1,"attempt_id":"`+strings.Repeat("a", 65)+`"}`, nil, member...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("metric long attempt status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Client log endpoint.
	for _, body := range []string{
		`{"event":"hls-back-buffer","detail":{"buffered":5}}`,
		`{"event":"startup","detail":{"engine":"mpv","tier":0,"original":true,"start_ms":524000,"media_item_id":1,"file_id":1,"appeared":30,"first_frame":540,"attempt_id":"att-1"}}`,
	} {
		rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/client-log", body, nil, member...)
		if rec.Code != http.StatusOK {
			t.Fatalf("client-log status=%d body=%s", rec.Code, rec.Body.String())
		}
		if data := dataMap(t, rec); data["logged"] != true {
			t.Fatalf("client-log data=%v", data)
		}
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/client-log", `{}`, nil, member...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("client-log missing event status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/client-log", `{"event":"x","detail":[]}`, nil, member...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("client-log bad detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/client-log", `{"event":"x"}`, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("client-log anonymous status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestPlaybackDeviceRevoke(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodDelete, "/api/v1/playback/devices/dev-revoke", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	nowStr := formatDBNow()
	if _, err := app.DB.SQL.Exec(`INSERT INTO jellyfin_device
(created_at, updated_at, token, device_id, client, device_name, version, last_seen_at, member_id)
VALUES (?, ?, 'tok-revoke', 'dev-revoke', 'Infuse', '书房电视', '8.0', ?, 0)`, nowStr, nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_log
(created_at, updated_at, member_id, media_item_id, kind, title, started_at, last_seen_at, watched_ms)
VALUES (?, ?, 0, 1, 'movie', '某电影', ?, ?, 1000)`, nowStr, nowStr, nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodDelete, "/api/v1/playback/devices/dev-revoke", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("jellyfin revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "书房电视") {
		t.Fatalf("revoke message=%q", msg)
	}
	var count int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM jellyfin_device WHERE device_id = 'dev-revoke'`).Scan(&count); err != nil || count != 0 {
		t.Fatalf("jellyfin device count=%d err=%v", count, err)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM playback_log`).Scan(&count); err != nil || count != 1 {
		t.Fatalf("revoke must keep playback logs, count=%d err=%v", count, err)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/playback/devices/dev-revoke", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("second revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, key := errorFields(t, rec); code != "RESOURCE_NOT_FOUND" || key != "errors.playback.deviceMissing" {
		t.Fatalf("missing device code=%s key=%s", code, key)
	}

	// Login device revocation via ld-<id>, not touching our own admin session row.
	if _, err := app.DB.SQL.Exec(`INSERT INTO login_device
(created_at, updated_at, member_id, kind, name, token_hash, scope)
VALUES (?, ?, 0, 'web', '客厅浏览器', 'test-revoke-hash', 'full')`, nowStr, nowStr); err != nil {
		t.Fatal(err)
	}
	var deviceID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM login_device WHERE token_hash = 'test-revoke-hash'`).Scan(&deviceID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/playback/devices/ld-%d", deviceID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("login device revoke status=%d body=%s", rec.Code, rec.Body.String())
	}
	if msg := decodeJSON(t, rec)["message"].(string); !strings.Contains(msg, "客厅浏览器") {
		t.Fatalf("login device revoke message=%q", msg)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM login_device WHERE id = ?`, deviceID).Scan(&count); err != nil || count != 0 {
		t.Fatalf("login device count=%d err=%v", count, err)
	}
	if rec := doRequest(t, app, http.MethodDelete, "/api/v1/playback/devices/ld-999999", "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing ld device status=%d body=%s", rec.Code, rec.Body.String())
	}
}
