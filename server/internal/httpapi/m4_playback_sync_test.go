package httpapi

import (
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func syncCatalogData(t *testing.T, app *App, query string, cookies ...*http.Cookie) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/sync/catalog"+query, "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync catalog %s status=%d body=%s", query, rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func syncCatalogIDs(t *testing.T, app *App, query string, cookies ...*http.Cookie) [][3]int64 {
	t.Helper()
	data := syncCatalogData(t, app, query, cookies...)
	raw := data["items"].([]any)
	out := make([][3]int64, 0, len(raw))
	for _, r := range raw {
		item := r.(map[string]any)
		media := item["media"].(map[string]any)
		out = append(out, [3]int64{
			int64(media["id"].(float64)), int64(item["season"].(float64)), int64(item["episode"].(float64)),
		})
	}
	return out
}

func syncCatalogItem(t *testing.T, app *App, member, item, season, episode int64, cookies ...*http.Cookie) map[string]any {
	t.Helper()
	data := syncCatalogData(t, app, fmt.Sprintf("?member_id=%d&kinds=movie&kinds=tv&kinds=video", member), cookies...)
	for _, r := range data["items"].([]any) {
		u := r.(map[string]any)
		media := u["media"].(map[string]any)
		if int64(media["id"].(float64)) == item && int64(u["season"].(float64)) == season && int64(u["episode"].(float64)) == episode {
			return u
		}
	}
	t.Fatalf("catalog unit (%d,%d,%d) missing", item, season, episode)
	return nil
}

func syncPostOutcomes(t *testing.T, app *App, path, body string, cookies ...*http.Cookie) []map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/"+path, body, nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("sync %s status=%d body=%s", path, rec.Code, rec.Body.String())
	}
	raw := dataMap(t, rec)["outcomes"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, r := range raw {
		out = append(out, r.(map[string]any))
	}
	return out
}

func syncUnitVersion(t *testing.T, app *App, member, item, season, episode int64) any {
	t.Helper()
	var raw string
	err := app.DB.SQL.QueryRow(`SELECT updated_at FROM playback_state
WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ?`,
		member, item, season, episode).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		t.Fatalf("read state version: %v", err)
	}
	parsed, err := settings.ParseDBTime(raw)
	if err != nil {
		t.Fatalf("parse state version: %v", err)
	}
	return settings.FormatAPITime(parsed)
}

func stateChange(item int64, kind string, tmdbID any, expected any, fields string) string {
	exp := "null"
	if s, ok := expected.(string); ok {
		exp = strconv.Quote(s)
	}
	return fmt.Sprintf(`{"media_item_id":%d,"kind":%q,"tmdb_id":%v,"expected_updated_at":%s%s}`,
		item, kind, tmdbID, exp, fields)
}

func statePayload(member int64, changes ...string) string {
	return fmt.Sprintf(`{"member_id":%d,"changes":[%s]}`, member, strings.Join(changes, ","))
}

func TestPlaybackSyncCatalogPagingWatchesAndVisibility(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/sync/catalog?member_id=1", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member catalog status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/sync/catalog?member_id=999", "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing member status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, doRequest(t, app, http.MethodGet, "/api/v1/playback/sync/catalog?member_id=999", "", nil, admin...)); key != "errors.playbackSync.memberInactive" {
		t.Fatalf("missing member key=%s", key)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/sync/catalog?cursor=bad", "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad cursor status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.playbackSync.cursorInvalid" {
		t.Fatalf("bad cursor key=%s", key)
	}
	for _, q := range []string{"?tmdb_id=0", "?kinds=photo", "?limit=0", "?limit=101", "?member_id=-1"} {
		if rec := doRequest(t, app, http.MethodGet, "/api/v1/playback/sync/catalog"+q, "", nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("catalog %s status=%d body=%s", q, rec.Code, rec.Body.String())
		}
	}

	now := formatDBNow()
	// Member 1 movie state: played without logs exports a synthetic state watch.
	res, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, favorited_at, continue_dismissed, continue_dismissed_at)
VALUES (?, '2020-01-02 12:00:00.000000', 1, 1, 0, 0, 1234, 1, 2, 1, '2020-01-01 12:00:00.000000', '2020-01-02 12:00:00.000000', 1, '2020-01-02 12:00:00.000000')`, now)
	if err != nil {
		t.Fatal(err)
	}
	stateID, _ := res.LastInsertId()

	// Member 1 TV series/season favorite sentinels.
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, favorited_at, continue_dismissed)
VALUES (?, '2020-03-01 12:00:00.000000', 1, 2, -1, -1, 0, 0, 0, 1, '2020-03-01 12:00:00.000000', 0),
       (?, '2020-03-02 12:00:00.000000', 1, 2, 1, -1, 0, 0, 0, 1, '2020-03-02 12:00:00.000000', 0)`, now, now); err != nil {
		t.Fatal(err)
	}

	// Two separate completed native viewings on TV S1E1.
	endA := time.Date(2020, 2, 1, 12, 10, 0, 0, time.UTC)
	endB := time.Date(2020, 2, 3, 12, 10, 0, 0, time.UTC)
	logA := insertPlaybackLog(t, app, 1, 2, "tv", "测试剧集", 1, 1, endA.Add(-10*time.Minute), endA, &endA, 2_700_000, 0, 2_700_000, true, "MovieClaw Web", "Chrome")
	logB := insertPlaybackLog(t, app, 1, 2, "tv", "测试剧集", 1, 1, endB.Add(-10*time.Minute), endB, &endB, 2_700_000, 0, 2_700_000, true, "MovieClaw Web", "Chrome")
	// Imported watch at the same instant as logA is suppressed; another is appended.
	res, err = app.DB.SQL.Exec(`INSERT INTO watch_record (created_at, updated_at, member_id, media_item_id, season_number, episode_number, watched_at, state_version, source, source_id)
VALUES (?, ?, 1, 2, 1, 1, '2020-02-01 12:10:00.000000', '2020-02-01 12:10:00.000000', 'api', 'imp-dup'),
       (?, ?, 1, 2, 1, 1, '2021-01-01 00:00:00.000000', '2021-01-01 00:00:00.000000', 'api', 'imp-2')`, now, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	impID, _ := res.LastInsertId()

	data := syncCatalogData(t, app, "?member_id=1", admin...)
	items := data["items"].([]any)
	if len(items) != 2 || data["next_cursor"] != nil {
		t.Fatalf("catalog=%v", data)
	}
	u1 := items[0].(map[string]any)
	m1 := u1["media"].(map[string]any)
	if m1["id"].(float64) != 1 || m1["kind"] != "movie" || m1["title"] != "某电影" ||
		m1["tmdb_id"].(float64) != 300 || m1["imdb_id"] != nil || m1["identity"] != "300" ||
		m1["favorite"] != nil || len(m1["season_favorites"].([]any)) != 0 {
		t.Fatalf("catalog movie media=%v", m1)
	}
	if u1["season"].(float64) != 0 || u1["episode"].(float64) != 0 || u1["played"] != true ||
		u1["position_ms"].(float64) != 1234 || u1["is_favorite"] != true ||
		u1["updated_at"] != "2020-01-02T12:00:00+00:00" || u1["last_played_at"] != "2020-01-01T12:00:00+00:00" ||
		u1["continue_dismissed"] != true {
		t.Fatalf("catalog movie unit=%v", u1)
	}
	w1 := u1["watches"].([]any)
	if len(w1) != 1 {
		t.Fatalf("catalog movie watches=%v", w1)
	}
	sw := w1[0].(map[string]any)
	if sw["id"] != fmt.Sprintf("state:%d", stateID) || sw["basis"] != "state" ||
		sw["watched_at"] != "2020-01-01T12:00:00+00:00" || len(sw["source_ids"].([]any)) != 0 {
		t.Fatalf("state watch=%v", sw)
	}

	u2 := items[1].(map[string]any)
	m2 := u2["media"].(map[string]any)
	fav := m2["favorite"].(map[string]any)
	sf := m2["season_favorites"].([]any)
	if m2["id"].(float64) != 2 || m2["kind"] != "tv" || m2["tmdb_id"].(float64) != 200 || m2["identity"] != "200" ||
		fav["is_favorite"] != true || fav["updated_at"] != "2020-03-01T12:00:00+00:00" ||
		len(sf) != 1 || sf[0].(map[string]any)["season"].(float64) != 1 || sf[0].(map[string]any)["is_favorite"] != true ||
		sf[0].(map[string]any)["updated_at"] != "2020-03-02T12:00:00+00:00" {
		t.Fatalf("catalog tv media=%v", m2)
	}
	if u2["season"].(float64) != 1 || u2["episode"].(float64) != 1 || u2["played"] != false ||
		u2["position_ms"].(float64) != 0 || u2["is_favorite"] != false || u2["updated_at"] != nil ||
		u2["last_played_at"] != nil || u2["continue_dismissed"] != false {
		t.Fatalf("catalog tv unit=%v", u2)
	}
	w2 := u2["watches"].([]any)
	if len(w2) != 3 {
		t.Fatalf("catalog tv watches=%v", w2)
	}
	watchA := w2[0].(map[string]any)
	watchB := w2[1].(map[string]any)
	watchImp := w2[2].(map[string]any)
	if watchA["id"] != fmt.Sprintf("playback:%d", logA) || watchA["basis"] != "playback" ||
		watchA["watched_at"] != settings.FormatAPITime(endA) ||
		len(watchA["source_ids"].([]any)) != 1 || watchA["source_ids"].([]any)[0] != fmt.Sprintf("playback:%d", logA) ||
		watchB["id"] != fmt.Sprintf("playback:%d", logB) || watchB["watched_at"] != settings.FormatAPITime(endB) ||
		watchImp["id"] != fmt.Sprintf("import:%d", impID) || watchImp["basis"] != "import" ||
		watchImp["watched_at"] != "2021-01-01T00:00:00+00:00" || len(watchImp["source_ids"].([]any)) != 0 {
		t.Fatalf("catalog tv watches=%v", w2)
	}

	// Cursor paging.
	page1 := syncCatalogData(t, app, "?member_id=1&limit=1", admin...)
	if len(page1["items"].([]any)) != 1 || page1["next_cursor"] != "1:0:0" {
		t.Fatalf("catalog page1=%v", page1)
	}
	page2 := syncCatalogData(t, app, fmt.Sprintf("?member_id=1&limit=1&cursor=%s", page1["next_cursor"]), admin...)
	if len(page2["items"].([]any)) != 1 || page2["next_cursor"] != nil ||
		page2["items"].([]any)[0].(map[string]any)["media"].(map[string]any)["id"].(float64) != 2 {
		t.Fatalf("catalog page2=%v", page2)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1&tmdb_id=200", admin...); len(ids) != 1 || ids[0] != [3]int64{2, 1, 1} {
		t.Fatalf("tmdb filter ids=%v", ids)
	}
	if data := syncCatalogData(t, app, "?member_id=1&tmdb_id=99999", admin...); len(data["items"].([]any)) != 0 || data["next_cursor"] != nil {
		t.Fatalf("tmdb empty=%v", data)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1&kinds=video", admin...); len(ids) != 0 {
		t.Fatalf("video filter ids=%v", ids)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1&kinds=tv", admin...); len(ids) != 1 || ids[0][0] != 2 {
		t.Fatalf("tv filter ids=%v", ids)
	}

	// Hidden library removes its units from the catalog.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 0 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1", admin...); len(ids) != 1 || ids[0][0] != 1 {
		t.Fatalf("hidden library ids=%v", ids)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 1 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}

	// Owner content rating ceiling narrows the catalog (unrated is disallowed here).
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = 12, allow_unrated = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET content_rating = 'R' WHERE media_item_id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET content_rating = 'G' WHERE media_item_id = 2`); err != nil {
		t.Fatal(err)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1", admin...); len(ids) != 1 || ids[0][0] != 2 {
		t.Fatalf("content limit ids=%v", ids)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = NULL, allow_unrated = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE media_metadata SET content_rating = NULL WHERE media_item_id IN (1, 2)`); err != nil {
		t.Fatal(err)
	}

	// Owner library access narrows visible libraries.
	if _, err := app.DB.SQL.Exec(`UPDATE member SET all_libraries = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1", admin...); len(ids) != 0 {
		t.Fatalf("no library access ids=%v", ids)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO member_library_access (created_at, updated_at, member_id, library_id) VALUES (?, ?, 1, 1)`, now, now); err != nil {
		t.Fatal(err)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1", admin...); len(ids) != 1 || ids[0][0] != 1 {
		t.Fatalf("movie-only access ids=%v", ids)
	}
}

func TestPlaybackSyncImportIdempotencyLimitsAndMemberGuard(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/import", `{"records":[]}`, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member import status=%d body=%s", rec.Code, rec.Body.String())
	}
	validRec := func(sourceID string, extra string) string {
		return fmt.Sprintf(`{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":%q,"watched_at":"2020-01-01T12:00:00Z","expected_updated_at":null%s}`, sourceID, extra)
	}
	badBodies := []string{
		`{"member_id":1,"records":[]}`,
		`{"member_id":1,"records":[` + validRec("", "") + `]}`,
		`{"member_id":1,"records":[` + validRec("ok", `,"extra":1`) + `]}`,
		`{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"ok","watched_at":"2020-01-01","expected_updated_at":null}]}`,
		`{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"ok","watched_at":"2099-01-01T12:00:00Z","expected_updated_at":null}]}`,
		`{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"ok","watched_at":"2020-01-01T12:00:00Z","expected_updated_at":"2099-01-01T12:00:00Z"}]}`,
		`{"member_id":1,"expected_member_created_at":"2020-01-01","records":[` + validRec("ok", "") + `]}`,
	}
	for i, body := range badBodies {
		if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/import", body, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("bad import[%d] status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/import", `{"member_id":999,"records":[`+validRec("ok", "")+`]}`, nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing member import status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/import", `{"member_id":1,"records":[`+validRec("ok", "")+`]}`, nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("precheck import status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Reset the accepted row so the main sequence starts clean.
	if _, err := app.DB.SQL.Exec(`DELETE FROM watch_record; DELETE FROM playback_state WHERE member_id = 1`); err != nil {
		t.Fatal(err)
	}

	// expected_member_created_at mismatch / missing member gives batch conflicts without writes.
	conflictPayload := fmt.Sprintf(`{"member_id":1,"expected_member_created_at":"2000-01-01T00:00:00Z","records":[%s]}`, validRec("created-conflict", ""))
	out := syncPostOutcomes(t, app, "import", conflictPayload, admin...)
	if out[0]["status"] != "conflict" || out[0]["state_version"] != nil {
		t.Fatalf("created conflict outcome=%v", out)
	}
	out = syncPostOutcomes(t, app, "import", fmt.Sprintf(`{"member_id":999,"expected_member_created_at":"2000-01-01T00:00:00Z","records":[%s]}`, validRec("missing-created", "")), admin...)
	if out[0]["status"] != "conflict" {
		t.Fatalf("missing member created conflict=%v", out)
	}
	var stateCount, watchCount int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM playback_state WHERE member_id = 1`).Scan(&stateCount); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM watch_record WHERE member_id = 1`).Scan(&watchCount); err != nil {
		t.Fatal(err)
	}
	if stateCount != 0 || watchCount != 0 {
		t.Fatalf("conflict wrote state=%d watch=%d", stateCount, watchCount)
	}

	// Inactive member is 404 without expected created_at, conflict with it.
	if _, err := app.DB.SQL.Exec(`UPDATE member SET status = 'disabled' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/import", `{"member_id":1,"records":[`+validRec("inactive", "")+`]}`, nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("inactive import status=%d body=%s", rec.Code, rec.Body.String())
	}
	out = syncPostOutcomes(t, app, "import", conflictPayload, admin...)
	if out[0]["status"] != "conflict" {
		t.Fatalf("inactive expected conflict=%v", out)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE member SET status = 'active' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	// First import: offset timestamp normalizes to UTC, creates state and watch record.
	body := `{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"src-1","watched_at":"2020-01-01T20:00:00+08:00","expected_updated_at":null}]}`
	out = syncPostOutcomes(t, app, "import", body, admin...)
	if out[0]["status"] != "applied" || out[0]["state_version"] == nil {
		t.Fatalf("first import outcome=%v", out)
	}
	v1 := out[0]["state_version"].(string)
	if v1 != syncUnitVersion(t, app, 1, 1, 0, 0) {
		t.Fatalf("import version=%s db=%v", v1, syncUnitVersion(t, app, 1, 1, 0, 0))
	}
	var played, fav, playCount, pos int
	var lastRaw, updatedRaw, audio, subtitle sql.NullString
	if err := app.DB.SQL.QueryRow(`SELECT played, is_favorite, play_count, position_ms, last_played_at, updated_at, audio_track, subtitle_track
FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).
		Scan(&played, &fav, &playCount, &pos, &lastRaw, &updatedRaw, &audio, &subtitle); err != nil {
		t.Fatalf("state after import: %v", err)
	}
	lastTime, _ := settings.ParseDBTime(lastRaw.String)
	if played != 1 || fav != 0 || playCount != 1 || pos != 0 || !lastTime.Equal(time.Date(2020, 1, 1, 12, 0, 0, 0, time.UTC)) ||
		audio.Valid || subtitle.Valid {
		t.Fatalf("state after import played=%d fav=%d count=%d pos=%d last=%v", played, fav, playCount, pos, lastRaw.String)
	}
	var wrItem, wrSeason, wrEpisode int64
	var wrWatched, wrVersion, wrSource, wrSourceID string
	if err := app.DB.SQL.QueryRow(`SELECT media_item_id, season_number, episode_number, watched_at, state_version, source, source_id FROM watch_record WHERE member_id = 1`).
		Scan(&wrItem, &wrSeason, &wrEpisode, &wrWatched, &wrVersion, &wrSource, &wrSourceID); err != nil {
		t.Fatalf("watch record: %v", err)
	}
	wrWatchedTime, _ := settings.ParseDBTime(wrWatched)
	if wrItem != 1 || wrSeason != 0 || wrEpisode != 0 || !wrWatchedTime.Equal(time.Date(2020, 1, 1, 12, 0, 0, 0, time.UTC)) ||
		wrSource != "api" || wrSourceID != "src-1" {
		t.Fatalf("watch record row=%d/%d/%d %s %s %s", wrItem, wrSeason, wrEpisode, wrWatched, wrSource, wrSourceID)
	}
	var logCount int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM playback_log`).Scan(&logCount); err != nil {
		t.Fatal(err)
	}
	if logCount != 0 {
		t.Fatalf("import must not create playback_log, got %d", logCount)
	}

	// Idempotent replay returns the original version; changed payload conflicts as mismatch.
	out = syncPostOutcomes(t, app, "import", body, admin...)
	if out[0]["status"] != "already" || out[0]["state_version"] != v1 {
		t.Fatalf("replay outcome=%v", out)
	}
	out = syncPostOutcomes(t, app, "import", `{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"src-1","watched_at":"2020-01-02T12:00:00Z","expected_updated_at":null}]}`, admin...)
	if out[0]["status"] != "mismatch" || out[0]["state_version"] != nil {
		t.Fatalf("same source different payload=%v", out)
	}

	// Identity / kind / unit shape / missing item mismatches.
	badRecords := strings.Join([]string{
		`{"media_item_id":1,"kind":"movie","tmdb_id":999,"source_id":"m1","watched_at":"2020-01-01T12:00:00Z","expected_updated_at":null}`,
		`{"media_item_id":1,"kind":"tv","tmdb_id":300,"season":1,"episode":1,"source_id":"m2","watched_at":"2020-01-01T12:00:00Z","expected_updated_at":null}`,
		`{"media_item_id":1,"kind":"movie","tmdb_id":300,"season":1,"episode":0,"source_id":"m3","watched_at":"2020-01-01T12:00:00Z","expected_updated_at":null}`,
		`{"media_item_id":2,"kind":"tv","tmdb_id":200,"season":1,"episode":0,"source_id":"m4","watched_at":"2020-01-01T12:00:00Z","expected_updated_at":null}`,
		`{"media_item_id":999,"kind":"movie","tmdb_id":123,"source_id":"m5","watched_at":"2020-01-01T12:00:00Z","expected_updated_at":null}`,
	}, ",")
	out = syncPostOutcomes(t, app, "import", `{"member_id":1,"records":[`+badRecords+`]}`, admin...)
	for i, o := range out {
		if o["status"] != "mismatch" || o["state_version"] != nil {
			t.Fatalf("mismatch[%d]=%v", i, o)
		}
	}

	// Stale optimistic lock conflicts; same-batch records validate against the scanned version.
	out = syncPostOutcomes(t, app, "import", `{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"conflict","watched_at":"2020-03-01T12:00:00Z","expected_updated_at":"2000-01-01T00:00:00Z"}]}`, admin...)
	if out[0]["status"] != "conflict" {
		t.Fatalf("stale expected outcome=%v", out)
	}
	batchBody := fmt.Sprintf(`{"member_id":1,"records":[
{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"batch-1","watched_at":"2020-02-01T12:00:00Z","expected_updated_at":%q},
{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"batch-2","watched_at":"2020-02-02T12:00:00Z","expected_updated_at":%q}
]}`, v1, v1)
	out = syncPostOutcomes(t, app, "import", batchBody, admin...)
	if out[0]["status"] != "applied" || out[1]["status"] != "applied" {
		t.Fatalf("same-batch outcomes=%v", out)
	}
	lastRaw = sql.NullString{}
	if err := app.DB.SQL.QueryRow(`SELECT last_played_at FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&lastRaw); err != nil {
		t.Fatal(err)
	}
	lastTime, _ = settings.ParseDBTime(lastRaw.String)
	if !lastTime.Equal(time.Date(2020, 2, 2, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("batch last_played=%v", lastTime)
	}

	// Import into existing TV state preserves tracks/favorite/count and only clears newer resume.
	if _, err := app.DB.SQL.Exec(`INSERT INTO playback_state
(created_at, updated_at, member_id, media_item_id, season_number, episode_number, position_ms, played, play_count, is_favorite, last_played_at, audio_track, subtitle_track, continue_dismissed)
VALUES ('2020-01-01 00:00:00.000000', '2020-01-01 00:00:00.000000', 1, 2, 1, 1, 120000, 0, 5, 1, '2019-12-31 12:00:00.000000', '1', 'off', 0)`); err != nil {
		t.Fatal(err)
	}
	tvInitial := "2020-01-01T00:00:00+00:00"
	out = syncPostOutcomes(t, app, "import", fmt.Sprintf(`{"member_id":1,"records":[{"media_item_id":2,"kind":"tv","tmdb_id":200,"season":1,"episode":1,"source_id":"tv-1","watched_at":"2020-01-03T12:00:00Z","expected_updated_at":%q}]}`, tvInitial), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("tv import outcome=%v", out)
	}
	tvVersion := out[0]["state_version"].(string)
	played, fav, playCount, pos = 0, 0, 0, 0
	audio, subtitle, lastRaw = sql.NullString{}, sql.NullString{}, sql.NullString{}
	if err := app.DB.SQL.QueryRow(`SELECT played, is_favorite, play_count, position_ms, last_played_at, audio_track, subtitle_track
FROM playback_state WHERE member_id = 1 AND media_item_id = 2 AND season_number = 1 AND episode_number = 1`).
		Scan(&played, &fav, &playCount, &pos, &lastRaw, &audio, &subtitle); err != nil {
		t.Fatal(err)
	}
	lastTime, _ = settings.ParseDBTime(lastRaw.String)
	if played != 1 || fav != 1 || playCount != 5 || pos != 0 || audio.String != "1" || subtitle.String != "off" ||
		!lastTime.Equal(time.Date(2020, 1, 3, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("tv state after import played=%d fav=%d count=%d pos=%d audio=%s subtitle=%s last=%v",
			played, fav, playCount, pos, audio.String, subtitle.String, lastTime)
	}

	// Local playback moved ahead; older import must keep resume position and later last_played.
	if _, err := app.DB.SQL.Exec(`UPDATE playback_state SET position_ms = 90000, last_played_at = '2022-01-01 00:00:00.000000', updated_at = '2022-01-02 00:00:00.000000'
WHERE member_id = 1 AND media_item_id = 2 AND season_number = 1 AND episode_number = 1`); err != nil {
		t.Fatal(err)
	}
	// Replay of the original import still reports the historical receipt version.
	out = syncPostOutcomes(t, app, "import", `{"member_id":1,"records":[{"media_item_id":2,"kind":"tv","tmdb_id":200,"season":1,"episode":1,"source_id":"tv-1","watched_at":"2020-01-03T12:00:00Z","expected_updated_at":null}]}`, admin...)
	if out[0]["status"] != "already" || out[0]["state_version"] != tvVersion {
		t.Fatalf("tv replay after local playback outcome=%v", out)
	}
	var posAfter int
	if err := app.DB.SQL.QueryRow(`SELECT position_ms FROM playback_state WHERE member_id = 1 AND media_item_id = 2 AND season_number = 1 AND episode_number = 1`).Scan(&posAfter); err != nil {
		t.Fatal(err)
	}
	if posAfter != 90000 {
		t.Fatalf("replay altered resume position=%d", posAfter)
	}
	out = syncPostOutcomes(t, app, "import", `{"member_id":1,"records":[{"media_item_id":2,"kind":"tv","tmdb_id":200,"season":1,"episode":1,"source_id":"tv-old","watched_at":"2021-01-01T12:00:00Z","expected_updated_at":"2022-01-02T00:00:00+00:00"}]}`, admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("older tv import outcome=%v", out)
	}
	olderVersion := out[0]["state_version"].(string)
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, last_played_at FROM playback_state WHERE member_id = 1 AND media_item_id = 2 AND season_number = 1 AND episode_number = 1`).Scan(&pos, &lastRaw); err != nil {
		t.Fatal(err)
	}
	lastTime, _ = settings.ParseDBTime(lastRaw.String)
	if pos != 90000 || !lastTime.Equal(time.Date(2022, 1, 1, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("older import pos=%d last=%v", pos, lastTime)
	}
	out = syncPostOutcomes(t, app, "import", fmt.Sprintf(`{"member_id":1,"records":[{"media_item_id":2,"kind":"tv","tmdb_id":200,"season":1,"episode":1,"source_id":"tv-new","watched_at":"2023-01-01T12:00:00Z","expected_updated_at":%q}]}`, olderVersion), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("newer tv import outcome=%v", out)
	}
	if err := app.DB.SQL.QueryRow(`SELECT position_ms, last_played_at FROM playback_state WHERE member_id = 1 AND media_item_id = 2 AND season_number = 1 AND episode_number = 1`).Scan(&pos, &lastRaw); err != nil {
		t.Fatal(err)
	}
	lastTime, _ = settings.ParseDBTime(lastRaw.String)
	if pos != 0 || !lastTime.Equal(time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("newer import pos=%d last=%v", pos, lastTime)
	}

	// Matching expected_member_created_at allows the write; a member id reused with a new creation time does not.
	var createdRaw string
	if err := app.DB.SQL.QueryRow(`SELECT created_at FROM member WHERE id = 1`).Scan(&createdRaw); err != nil {
		t.Fatal(err)
	}
	createdTime, err := settings.ParseDBTime(createdRaw)
	if err != nil {
		t.Fatal(err)
	}
	item1Version := syncUnitVersion(t, app, 1, 1, 0, 0)
	createdOK := fmt.Sprintf(`{"member_id":1,"expected_member_created_at":%q,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"created-ok","watched_at":"2020-06-01T00:00:00Z","expected_updated_at":%q}]}`,
		settings.FormatAPITime(createdTime), item1Version.(string))
	out = syncPostOutcomes(t, app, "import", createdOK, admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("created match outcome=%v", out)
	}

	// Content limit and hidden library make otherwise valid imports not_found.
	item1Version = syncUnitVersion(t, app, 1, 1, 0, 0)
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = 12, allow_unrated = 0 WHERE id = 1; UPDATE media_metadata SET content_rating = 'R' WHERE media_item_id = 1; UPDATE media_metadata SET content_rating = 'G' WHERE media_item_id = 2`); err != nil {
		t.Fatal(err)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1", admin...); len(ids) != 1 || ids[0][0] != 2 {
		t.Fatalf("content limit catalog ids=%v", ids)
	}
	out = syncPostOutcomes(t, app, "import", fmt.Sprintf(`{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"content-hidden","watched_at":"2020-07-01T00:00:00Z","expected_updated_at":%q}]}`, item1Version.(string)), admin...)
	if out[0]["status"] != "not_found" {
		t.Fatalf("content hidden import outcome=%v", out)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE member SET content_age_limit = NULL, allow_unrated = 1 WHERE id = 1; UPDATE media_metadata SET content_rating = NULL WHERE media_item_id IN (1, 2); UPDATE library SET admin_visible = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	out = syncPostOutcomes(t, app, "import", fmt.Sprintf(`{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"hidden-lib","watched_at":"2020-07-02T00:00:00Z","expected_updated_at":%q}]}`, item1Version.(string)), admin...)
	if out[0]["status"] != "not_found" {
		t.Fatalf("hidden lib import outcome=%v", out)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 1 WHERE id = 1; UPDATE member SET all_libraries = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	if ids := syncCatalogIDs(t, app, "?member_id=1", admin...); len(ids) != 0 {
		t.Fatalf("owner no access catalog ids=%v", ids)
	}
	out = syncPostOutcomes(t, app, "import", fmt.Sprintf(`{"member_id":1,"records":[{"media_item_id":1,"kind":"movie","tmdb_id":300,"source_id":"no-access","watched_at":"2020-07-03T00:00:00Z","expected_updated_at":%q}]}`, item1Version.(string)), admin...)
	if out[0]["status"] != "not_found" {
		t.Fatalf("owner no access import outcome=%v", out)
	}
}

func TestPlaybackSyncStateWritesFavoritesDismissAndValidation(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/state", statePayload(1, stateChange(1, "movie", 300, nil, `,"played":true`)), nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member state status=%d body=%s", rec.Code, rec.Body.String())
	}
	shapeCases := []struct {
		body string
		key  string
	}{
		{statePayload(1, stateChange(1, "movie", 300, nil, "")), "errors.playbackSync.nothingToWrite"},
		{statePayload(1, stateChange(1, "movie", 300, nil, `,"played":true,"position_ms":5`)), "errors.playbackSync.watchedNoPosition"},
		{statePayload(1, stateChange(1, "movie", 300, nil, `,"season":1,"episode":2,"played":true`)), "errors.playbackSync.movieUnits"},
		{statePayload(1, stateChange(1, "tv", 200, nil, `,"episode":1,"is_favorite":true`)), "errors.playbackSync.seasonRequired"},
		{statePayload(1, stateChange(1, "tv", 200, nil, `,"season":1,"played":true`)), "errors.playbackSync.favoriteOnly"},
		{statePayload(1, stateChange(1, "tv", 200, nil, `,"season":1,"episode":0,"is_favorite":true`)), "errors.playbackSync.episodeFromOne"},
	}
	for i, tc := range shapeCases {
		rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/state", tc.body, nil, admin...)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("shape[%d] status=%d body=%s", i, rec.Code, rec.Body.String())
		}
		body := decodeJSON(t, rec)
		details, _ := body["details"].([]any)
		if len(details) == 0 || details[0].(map[string]any)["message"] != i18n.T("zh-Hans", tc.key, nil) {
			t.Fatalf("shape[%d] details=%v want key=%s", i, body["details"], tc.key)
		}
	}
	badBodies := []string{
		`{"member_id":1,"changes":[]}`,
		`{"member_id":1,"changes":[` + stateChange(1, "movie", 300, nil, `,"played":true,"watched_at":"2020-01-01T00:00:00Z"`) + `]}`,
		`{"member_id":1,"changes":[` + stateChange(1, "movie", 300, nil, `,"played":true,"last_played_at":"2020-01-01T00:00:00"`) + `]}`,
		`{"member_id":1,"changes":[` + stateChange(1, "movie", 300, nil, `,"played":true,"last_played_at":"2999-01-01T00:00:00Z"`) + `]}`,
	}
	for i, body := range badBodies {
		if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/state", body, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("bad state[%d] status=%d body=%s", i, rec.Code, rec.Body.String())
		}
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/playback/sync/state", statePayload(9, stateChange(1, "movie", 300, nil, `,"played":true`)), nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("missing member state status=%d body=%s", rec.Code, rec.Body.String())
	}

	identityBatch := strings.Join([]string{
		stateChange(1, "movie", 999, nil, `,"played":true`),
		stateChange(1, "tv", 300, nil, `,"season":1,"episode":1,"played":true`),
		stateChange(9999, "movie", 123, nil, `,"played":true`),
	}, ",")
	out := syncPostOutcomes(t, app, "state", statePayload(1, identityBatch), admin...)
	for i, o := range out {
		if o["status"] != "mismatch" || o["state_version"] != nil {
			t.Fatalf("identity mismatch[%d]=%v", i, o)
		}
	}

	// Resume position without flipping played.
	first := stateChange(1, "movie", 300, nil, `,"position_ms":1520000,"last_played_at":"2024-05-01T08:00:00Z"`)
	out = syncPostOutcomes(t, app, "state", statePayload(1, first), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("resume state outcome=%v", out)
	}
	v1 := out[0]["state_version"].(string)
	if v1 != syncUnitVersion(t, app, 1, 1, 0, 0) {
		t.Fatalf("state version mismatch v1=%s db=%v", v1, syncUnitVersion(t, app, 1, 1, 0, 0))
	}
	u1 := syncCatalogItem(t, app, 1, 1, 0, 0, admin...)
	if u1["played"] != false || u1["position_ms"].(float64) != 1520000 ||
		u1["last_played_at"] != "2024-05-01T08:00:00+00:00" || u1["updated_at"] != v1 ||
		u1["is_favorite"] != false {
		t.Fatalf("resume catalog unit=%v", u1)
	}
	var logCount, watchCount int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM playback_log`).Scan(&logCount)
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM watch_record`).Scan(&watchCount)
	if logCount != 0 || watchCount != 0 {
		t.Fatalf("state wrote events logs=%d watch=%d", logCount, watchCount)
	}

	// Same value is unchanged and does not bump version.
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, v1, `,"position_ms":1520000,"last_played_at":"2024-05-01T08:00:00Z"`)), admin...)
	if out[0]["status"] != "unchanged" || out[0]["state_version"] != v1 {
		t.Fatalf("unchanged outcome=%v", out)
	}
	// Stale version conflicts.
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, nil, `,"played":true`)), admin...)
	if out[0]["status"] != "conflict" || out[0]["state_version"] != nil {
		t.Fatalf("stale state outcome=%v", out)
	}
	if got := syncCatalogItem(t, app, 1, 1, 0, 0, admin...); got["played"] != false || got["updated_at"] != v1 {
		t.Fatalf("stale state mutated=%v", got)
	}

	// Played clears position and bumps count; a batch shares the scanned version.
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, v1, `,"played":true`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("played state outcome=%v", out)
	}
	v2 := out[0]["state_version"].(string)
	u1 = syncCatalogItem(t, app, 1, 1, 0, 0, admin...)
	if u1["played"] != true || u1["position_ms"].(float64) != 0 {
		t.Fatalf("played catalog unit=%v", u1)
	}
	var dbPlayed, dbCount, dbPos int
	_ = app.DB.SQL.QueryRow(`SELECT played, play_count, position_ms FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&dbPlayed, &dbCount, &dbPos)
	if dbPlayed != 1 || dbCount != 1 || dbPos != 0 {
		t.Fatalf("played db=%d/%d/%d", dbPlayed, dbCount, dbPos)
	}
	batch := statePayload(1,
		stateChange(1, "movie", 300, v2, `,"played":false`),
		stateChange(1, "movie", 300, v2, `,"is_favorite":true`),
	)
	out = syncPostOutcomes(t, app, "state", batch, admin...)
	if out[0]["status"] != "applied" || out[1]["status"] != "applied" {
		t.Fatalf("batch state outcomes=%v", out)
	}
	var lastRaw, favAt sql.NullString
	var fav int
	_ = app.DB.SQL.QueryRow(`SELECT played, play_count, position_ms, last_played_at, is_favorite, favorited_at
FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).
		Scan(&dbPlayed, &dbCount, &dbPos, &lastRaw, &fav, &favAt)
	if dbPlayed != 0 || dbCount != 0 || dbPos != 0 || lastRaw.Valid || fav != 1 || !favAt.Valid {
		t.Fatalf("unwatch/favorite db played=%d count=%d pos=%d last=%v fav=%d favAt=%v", dbPlayed, dbCount, dbPos, lastRaw, fav, favAt)
	}
	// Other member (admin seed row) untouched.
	var otherPos, otherFav int
	_ = app.DB.SQL.QueryRow(`SELECT position_ms, is_favorite FROM playback_state WHERE member_id = 0 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&otherPos, &otherFav)
	if otherPos != 60000 || otherFav != 1 {
		t.Fatalf("other member mutated pos=%d fav=%d", otherPos, otherFav)
	}

	// last_played_at never moves backwards.
	v3 := syncUnitVersion(t, app, 1, 1, 0, 0).(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, v3, `,"position_ms":100,"last_played_at":"2024-05-01T08:00:00Z"`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("set last played outcome=%v", out)
	}
	v4 := out[0]["state_version"].(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, v4, `,"position_ms":200,"last_played_at":"2023-01-01T00:00:00Z"`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("older last played outcome=%v", out)
	}
	var lastTime time.Time
	_ = app.DB.SQL.QueryRow(`SELECT last_played_at FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&lastRaw)
	lastTime, _ = settings.ParseDBTime(lastRaw.String)
	if !lastTime.Equal(time.Date(2024, 5, 1, 8, 0, 0, 0, time.UTC)) {
		t.Fatalf("last_played moved backwards: %v", lastTime)
	}

	// TV series / season / episode favorites need matching files and sentinel versions.
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_file
(created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source, state)
VALUES (?, ?, 2, 2, 2, 1, '/media/acceptance/tv/s02e01.mkv', 1048576, 'scan', 'in_place')`, formatDBNow(), formatDBNow()); err != nil {
		t.Fatal(err)
	}
	tvChanges := strings.Join([]string{
		stateChange(2, "tv", 200, nil, `,"is_favorite":true`),
		stateChange(2, "tv", 200, nil, `,"season":2,"is_favorite":true`),
		stateChange(2, "tv", 200, nil, `,"season":3,"is_favorite":true`),
		stateChange(2, "tv", 200, nil, `,"season":1,"episode":1,"played":true`),
	}, ",")
	out = syncPostOutcomes(t, app, "state", statePayload(1, tvChanges), admin...)
	wantTV := []string{"applied", "applied", "not_found", "applied"}
	for i := range wantTV {
		if out[i]["status"] != wantTV[i] {
			t.Fatalf("tv favorites[%d]=%v", i, out[i])
		}
	}
	uTV := syncCatalogItem(t, app, 1, 2, 1, 1, admin...)
	mediaTV := uTV["media"].(map[string]any)
	favoriteTV := mediaTV["favorite"].(map[string]any)
	seasonFavs := mediaTV["season_favorites"].([]any)
	if favoriteTV["is_favorite"] != true || len(seasonFavs) != 1 ||
		seasonFavs[0].(map[string]any)["season"].(float64) != 2 || seasonFavs[0].(map[string]any)["is_favorite"] != true ||
		uTV["played"] != true || uTV["is_favorite"] != false {
		t.Fatalf("tv favorite catalog=%v", uTV)
	}
	var seriesVersion string
	seriesVersionRaw := syncUnitVersion(t, app, 1, 2, -1, -1)
	if seriesVersionRaw == nil {
		t.Fatal("series sentinel missing")
	}
	seriesVersion = seriesVersionRaw.(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(2, "tv", 200, nil, `,"is_favorite":false`)), admin...)
	if out[0]["status"] != "conflict" {
		t.Fatalf("unfavorite without version=%v", out)
	}
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(2, "tv", 200, seriesVersion, `,"is_favorite":false`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("unfavorite with version=%v", out)
	}
	if favObj := syncCatalogItem(t, app, 1, 2, 1, 1, admin...)["media"].(map[string]any)["favorite"].(map[string]any); favObj["is_favorite"] != false {
		t.Fatalf("unfavorite catalog=%v", favObj)
	}

	// Dismiss continue on the movie, unchanged replay keeps dismissed set, then restore.
	vMovie := syncUnitVersion(t, app, 1, 1, 0, 0).(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, vMovie, `,"dismiss_continue":true`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("dismiss movie outcome=%v", out)
	}
	vDismiss := out[0]["state_version"].(string)
	var dismissed, dismissedAtValid int
	_ = app.DB.SQL.QueryRow(`SELECT continue_dismissed, continue_dismissed_at IS NOT NULL FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&dismissed, &dismissedAtValid)
	if dismissed != 1 || dismissedAtValid != 1 {
		t.Fatalf("dismiss flags=%d/%d", dismissed, dismissedAtValid)
	}
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, vDismiss, `,"dismiss_continue":true`)), admin...)
	if out[0]["status"] != "unchanged" || out[0]["state_version"] != vDismiss {
		t.Fatalf("dismiss unchanged=%v", out)
	}

	// Anchor conflict: dismissing an older episode while a newer episode is the continue anchor conflicts.
	vS1E1 := syncUnitVersion(t, app, 1, 2, 1, 1).(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(2, "tv", 200, vS1E1, `,"season":1,"episode":1,"position_ms":100,"last_played_at":"2024-01-01T00:00:00Z"`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("tv anchor older outcome=%v", out)
	}
	vS1E1 = syncUnitVersion(t, app, 1, 2, 1, 1).(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(2, "tv", 200, nil, `,"season":2,"episode":1,"played":true,"last_played_at":"2024-06-01T00:00:00Z"`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("tv anchor newer outcome=%v", out)
	}
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(2, "tv", 200, vS1E1, `,"season":1,"episode":1,"dismiss_continue":true`)), admin...)
	if out[0]["status"] != "conflict" {
		t.Fatalf("older anchor dismiss should conflict: %v", out)
	}
	vS2E1 := syncUnitVersion(t, app, 1, 2, 2, 1).(string)
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(2, "tv", 200, vS2E1, `,"season":2,"episode":1,"dismiss_continue":true`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("anchor dismiss outcome=%v", out)
	}

	// Restore movie dismissed flag directly.
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, vDismiss, `,"dismiss_continue":false`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("restore movie outcome=%v", out)
	}
	_ = app.DB.SQL.QueryRow(`SELECT continue_dismissed, continue_dismissed_at IS NOT NULL FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&dismissed, &dismissedAtValid)
	if dismissed != 0 || dismissedAtValid != 0 {
		t.Fatalf("restored flags=%d/%d", dismissed, dismissedAtValid)
	}

	// Playback activity after an old dismissal clears it in the post-batch restore pass.
	vMovie = syncUnitVersion(t, app, 1, 1, 0, 0).(string)
	if _, err := app.DB.SQL.Exec(`UPDATE playback_state SET continue_dismissed = 1, continue_dismissed_at = '2020-01-01 00:00:00.000000'
WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`); err != nil {
		t.Fatal(err)
	}
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, vMovie, `,"position_ms":300000,"last_played_at":"2024-05-01T08:00:00Z"`)), admin...)
	if out[0]["status"] != "applied" {
		t.Fatalf("activity restore outcome=%v", out)
	}
	_ = app.DB.SQL.QueryRow(`SELECT continue_dismissed, continue_dismissed_at IS NOT NULL, position_ms FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&dismissed, &dismissedAtValid, &dbPos)
	if dismissed != 0 || dismissedAtValid != 0 || dbPos != 300000 {
		t.Fatalf("activity restore flags=%d/%d pos=%d", dismissed, dismissedAtValid, dbPos)
	}

	// Hidden library rejects state writes as not_found.
	vMovie = syncUnitVersion(t, app, 1, 1, 0, 0).(string)
	if _, err := app.DB.SQL.Exec(`UPDATE library SET admin_visible = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	out = syncPostOutcomes(t, app, "state", statePayload(1, stateChange(1, "movie", 300, vMovie, `,"position_ms":400000`)), admin...)
	if out[0]["status"] != "not_found" {
		t.Fatalf("hidden state outcome=%v", out)
	}
	_ = app.DB.SQL.QueryRow(`SELECT position_ms FROM playback_state WHERE member_id = 1 AND media_item_id = 1 AND season_number = 0 AND episode_number = 0`).Scan(&dbPos)
	if dbPos != 300000 {
		t.Fatalf("hidden state mutated pos=%d", dbPos)
	}
}
