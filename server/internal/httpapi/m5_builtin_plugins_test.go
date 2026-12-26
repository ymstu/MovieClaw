package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/pluginhost"
)

func m5WaitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func m5PluginView(t *testing.T, app *App, admin []*http.Cookie, id string) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/"+id, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("plugin %s status=%d body=%s", id, rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func m5SettingsValues(t *testing.T, app *App, admin []*http.Cookie, id string) (map[string]any, []any) {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/"+id+"/settings", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("settings %s status=%d body=%s", id, rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	fields, _ := data["fields"].([]any)
	values, _ := data["values"].(map[string]any)
	return values, fields
}

func TestM5BuiltinPluginsManagementAndDownloaderGating(t *testing.T) {
	key := newM5WasmKey(t)
	t.Setenv("UPDATE_MANIFEST_PUBKEY", key.pub)
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// Built-in plugins are listed by default, marked non-removable and active.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member list status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list status=%d body=%s", rec.Code, rec.Body.String())
	}
	byID := map[string]map[string]any{}
	for _, raw := range dataMap(t, rec)["items"].([]any) {
		item, _ := raw.(map[string]any)
		if id, _ := item["id"].(string); id != "" {
			byID[id] = item
		}
	}
	for _, id := range []string{pluginhost.BuiltinQBittorrent, pluginhost.BuiltinTransmission, pluginhost.BuiltinCloudDrive2, pluginhost.BuiltinStrmPrefetch} {
		item, ok := byID[id]
		if !ok {
			t.Fatalf("builtin %s missing from list: %v", id, byID)
		}
		if item["builtin"] != true || item["removable"] != false || item["enabled"] != true || item["state"] != "active" {
			t.Fatalf("builtin %s view = %v", id, item)
		}
	}
	// Permissions and settings schema are exposed through the unified model.
	view := m5PluginView(t, app, admin, pluginhost.BuiltinStrmPrefetch)
	if view["builtin"] != true || view["removable"] != false {
		t.Fatalf("strm view = %v", view)
	}
	perms := map[string]bool{}
	for _, raw := range view["permissions"].([]any) {
		p := raw.(map[string]any)
		perms[p["name"].(string)] = true
	}
	for _, name := range []string{"http", "settings", "schedule", "push"} {
		if !perms[name] {
			t.Fatalf("strm permissions missing %s: %v", name, view["permissions"])
		}
	}

	// Default settings + schema bounds.
	values, fields := m5SettingsValues(t, app, admin, pluginhost.BuiltinStrmPrefetch)
	if values["on_demand_only"] != false || values["interval_seconds"].(float64) != 3 || values["next_episodes"].(float64) != 1 ||
		values["on_view_limit"].(float64) != 1 {
		t.Fatalf("default strm settings = %v", values)
	}
	skip, _ := values["skip_containers"].([]any)
	if len(skip) != 3 || skip[0] != "ts" || skip[1] != "m2ts" || skip[2] != "iso" {
		t.Fatalf("default skip_containers = %v", values["skip_containers"])
	}
	fieldByKey := map[string]map[string]any{}
	for _, raw := range fields {
		f := raw.(map[string]any)
		fieldByKey[f["key"].(string)] = f
	}
	if fieldByKey["interval_seconds"]["minimum"].(float64) != 0.5 || fieldByKey["interval_seconds"]["maximum"].(float64) != 120 {
		t.Fatalf("interval schema = %v", fieldByKey["interval_seconds"])
	}
	if fieldByKey["next_episodes"]["integer"] != true || fieldByKey["skip_containers"]["type"] != "list" {
		t.Fatalf("schema fields = %v", fieldByKey)
	}

	// Validation: ranges, integer, list item type and unknown keys.
	for _, body := range []string{
		`{"values":{"interval_seconds":0.1}}`,
		`{"values":{"interval_seconds":121}}`,
		`{"values":{"next_episodes":0}}`,
		`{"values":{"next_episodes":6}}`,
		`{"values":{"next_episodes":1.5}}`,
		`{"values":{"skip_containers":["ts",1]}}`,
		`{"values":{"bogus":true}}`,
	} {
		rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/strm-prefetch/settings", body, nil, admin...)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("invalid settings %s status=%d body=%s", body, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "wasmPlugins.errors.invalidSettings" {
			t.Fatalf("invalid settings key=%s", key)
		}
	}

	// Save, then reset to defaults.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/strm-prefetch/settings",
		`{"values":{"on_demand_only":true,"interval_seconds":0.5,"next_episodes":3,"on_view_limit":4,"skip_containers":["ts","iso"]}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("save settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	saved := dataMap(t, rec)["values"].(map[string]any)
	if saved["on_demand_only"] != true || saved["interval_seconds"].(float64) != 0.5 || saved["next_episodes"].(float64) != 3 ||
		saved["on_view_limit"].(float64) != 4 || len(saved["skip_containers"].([]any)) != 2 {
		t.Fatalf("saved settings = %v", saved)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/wasm-plugins/strm-prefetch/settings/reset", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	reset := dataMap(t, rec)["values"].(map[string]any)
	if reset["on_demand_only"] != false || reset["interval_seconds"].(float64) != 3 || len(reset["skip_containers"].([]any)) != 3 {
		t.Fatalf("reset settings = %v", reset)
	}
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/wasm-plugins/strm-prefetch/settings", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reset settings alias status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/strm-prefetch/web", "", nil, admin...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("builtin web status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "wasmPlugins.errors.webDenied" {
		t.Fatalf("builtin web key=%s", key)
	}

	// Built-ins cannot be uninstalled, rolled back, approved or replaced by a package.
	for _, req := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodDelete, "/api/v1/wasm-plugins/strm-prefetch", ""},
		{http.MethodPost, "/api/v1/wasm-plugins/strm-prefetch/rollback", ""},
		{http.MethodPost, "/api/v1/wasm-plugins/packages/strm-prefetch/approve", ""},
	} {
		rec = doRequest(t, app, req.method, req.path, req.body, nil, admin...)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s %s status=%d body=%s", req.method, req.path, rec.Code, rec.Body.String())
		}
		if _, _, key := errorFields(t, rec); key != "wasmPlugins.errors.builtinManaged" {
			t.Fatalf("builtin guard key=%s", key)
		}
	}
	wasm := m5WasmFixture(t, "echo")
	manifest := m5WasmManifest("strm-prefetch", "9.9.9", wasm, nil)
	pkg := m5WasmPackage(t, key, manifest, wasm, nil)
	rec = m5WasmUpload(t, app, admin, "strm.mcwasm", pkg, "", "")
	if rec.Code != http.StatusConflict {
		t.Fatalf("reserved package upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "wasmPlugins.errors.builtinManaged" {
		t.Fatalf("reserved upload key=%s", key)
	}

	// Downloader built-ins gate available types and new configs, preserving existing rows.
	_, srv := newFakeQB(t)
	createBody := fmt.Sprintf(`{"name":"Existing qB","client_type":"qbittorrent","url":"%s","username":"admin","password":"s3cret"}`, srv.URL)
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders", createBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create qb status=%d body=%s", rec.Code, rec.Body.String())
	}
	existingID := int64(dataMap(t, rec)["id"].(float64))

	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/qbittorrent-downloader/enabled", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "disabled" {
		t.Fatalf("disable qb status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/downloaders/types", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("types status=%d", rec.Code)
	}
	// types endpoint returns a top-level data array; decode directly.
	body := decodeJSON(t, rec)
	typeList, _ := body["data"].([]any)
	if len(typeList) != 2 || typeList[0].(map[string]any)["type"] != "transmission" || typeList[1].(map[string]any)["type"] != "clouddrive2" {
		t.Fatalf("types after disable qb = %v", body["data"])
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders", fmt.Sprintf(`{"name":"Blocked qB","client_type":"qbittorrent","url":"%s"}`, srv.URL), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("disabled qb create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.downloaders.typeMissing" {
		t.Fatalf("disabled qb create key=%s", key)
	}
	// Existing config is still readable.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/downloaders/%d", existingID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["client_type"] != "qbittorrent" {
		t.Fatalf("existing downloader after disable status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Re-enable and create again.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/qbittorrent-downloader/enabled", `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "active" {
		t.Fatalf("enable qb status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/downloaders", fmt.Sprintf(`{"name":"Enabled qB","client_type":"qbittorrent","url":"%s"}`, srv.URL), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("re-enabled qb create status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Unified audit/log view for built-ins.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/strm-prefetch/logs", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("strm logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	actions := map[string]bool{}
	for _, raw := range dataMap(t, rec)["audit"].([]any) {
		actions[raw.(map[string]any)["action"].(string)] = true
	}
	for _, action := range []string{"settings.update", "settings.reset"} {
		if !actions[action] {
			t.Fatalf("strm audit missing %s: %v", action, actions)
		}
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/qbittorrent-downloader/logs", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("qb logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	actions = map[string]bool{}
	for _, raw := range dataMap(t, rec)["audit"].([]any) {
		actions[raw.(map[string]any)["action"].(string)] = true
	}
	if !actions["plugin.disable"] || !actions["plugin.enable"] {
		t.Fatalf("qb audit actions = %v", actions)
	}
}

func installM5FakeFFProbe(t *testing.T) string {
	t.Helper()
	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "ffprobe.log")
	script := `#!/bin/sh
echo "$@" >> "` + logPath + `"
cat <<'JSON'
{"streams":[{"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"avg_frame_rate":"24000/1001","pix_fmt":"yuv420p","color_primaries":"bt709","color_space":"bt709","color_transfer":"bt709","disposition":{"default":1}},{"codec_type":"audio","codec_name":"aac","channels":2,"channel_layout":"stereo","disposition":{"default":1},"tags":{"language":"eng","title":"English"}}],"format":{"format_name":"matroska,webm","duration":"1200","bit_rate":"8000000"},"chapters":[]}
JSON
`
	probePath := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(probePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logPath
}

func insertM5StrmFile(t *testing.T, app *App, libraryID int64, mediaItemID int64, path string, season, episode int) int64 {
	t.Helper()
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, source, state, local_bytes, external_subtitles)
VALUES (?, ?, ?, ?, ?, ?, ?, 64, 'strm', 'scanned', 'in_place', 1, '[]')`, now, now, libraryID, mediaItemID, season, episode, path)
	if err != nil {
		t.Fatalf("insert strm file: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestM5StrmPrefetchScanEventsAndScheduler(t *testing.T) {
	app := newAcceptanceTestAppRaw(t)
	admin := adminCookies(t, app)
	probeLog := installM5FakeFFProbe(t)
	readLog := func() string {
		raw, _ := os.ReadFile(probeLog)
		return string(raw)
	}
	waitCodec := func(fileID int64, want string, what string) {
		t.Helper()
		m5WaitFor(t, 12*time.Second, what, func() bool {
			var codec *string
			var raw *string
			if err := app.DB.SQL.QueryRow(`SELECT video_codec FROM library_file WHERE id = ?`, fileID).Scan(&raw); err != nil {
				return false
			}
			_ = codec
			return raw != nil && *raw == want
		})
	}

	// Scan ingestion emits library.files.added; the enabled built-in schedules a
	// backfill task, probes non-skipped formats and skips default slow containers.
	root := t.TempDir()
	mkvPath := filepath.Join(root, "Cloud.Movie.mkv.strm")
	tsPath := filepath.Join(root, "Cloud.Movie.ts.strm")
	if err := os.WriteFile(mkvPath, []byte("https://pan.example.com/movie.mkv\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(tsPath, []byte("https://pan.example.com/movie.ts\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", fmt.Sprintf(`{"name":"Cloud","kind":"video","root_paths":[%q]}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	m5WaitFor(t, 12*time.Second, "scan ingest", func() bool {
		var n int
		_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_file WHERE library_id = ? AND LOWER(file_path) LIKE '%.strm'`, libID).Scan(&n)
		return n == 2
	})
	var mkvID, tsID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE file_path = ?`, mkvPath).Scan(&mkvID); err != nil {
		t.Fatal(err)
	}
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE file_path = ?`, tsPath).Scan(&tsID); err != nil {
		t.Fatal(err)
	}
	waitCodec(mkvID, "h264", "first strm probe")
	time.Sleep(1200 * time.Millisecond)
	var tsCodec *string
	_ = app.DB.SQL.QueryRow(`SELECT video_codec FROM library_file WHERE id = ?`, tsID).Scan(&tsCodec)
	if tsCodec != nil {
		t.Fatalf("ts container should be skipped, got codec %q", *tsCodec)
	}
	if strings.Contains(readLog(), "movie.ts") {
		t.Fatalf("ts URL was probed: %s", readLog())
	}
	if !strings.Contains(readLog(), "movie.mkv") {
		t.Fatalf("mkv URL missing from probe log: %s", readLog())
	}
	var taskKey string
	if err := app.DB.SQL.QueryRow(`SELECT task_key FROM scheduled_task WHERE task_key = 'strm-prefetch:backfill'`).Scan(&taskKey); err != nil {
		t.Fatalf("scheduled_task missing: %v", err)
	}
	m5WaitFor(t, 5*time.Second, "backfill task run", func() bool {
		var status string
		err := app.DB.SQL.QueryRow(`SELECT status FROM task_run WHERE task_key = 'strm-prefetch:backfill' ORDER BY id DESC LIMIT 1`).Scan(&status)
		return err == nil && status == "succeeded"
	})
	var runsAfterIdle int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM task_run WHERE task_key = 'strm-prefetch:backfill'`).Scan(&runsAfterIdle); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2200 * time.Millisecond)
	var runsLater int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM task_run WHERE task_key = 'strm-prefetch:backfill'`).Scan(&runsLater); err != nil {
		t.Fatal(err)
	}
	if runsLater != runsAfterIdle {
		t.Fatalf("idle strm backfill kept running: runs before=%d after=%d", runsAfterIdle, runsLater)
	}

	// Disable stops the built-in; pending files are not probed until re-enabled.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/strm-prefetch/enabled", `{"enabled":false}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "disabled" {
		t.Fatalf("disable strm status=%d body=%s", rec.Code, rec.Body.String())
	}
	showID := insertTmdbItem(t, app, libID, "Prefetch Show", 2024)
	if _, err := app.DB.SQL.Exec(`UPDATE media_item SET kind = 'tv' WHERE id = ?`, showID); err != nil {
		t.Fatal(err)
	}
	mediaRoot := t.TempDir()
	episodePaths := map[int]string{}
	episodeIDs := map[int]int64{}
	for n := 1; n <= 5; n++ {
		p := filepath.Join(mediaRoot, fmt.Sprintf("S01E%02d.mkv.strm", n))
		if err := os.WriteFile(p, []byte(fmt.Sprintf("https://pan.example.com/e%d.mkv\n", n)), 0o644); err != nil {
			t.Fatal(err)
		}
		episodePaths[n] = p
		episodeIDs[n] = insertM5StrmFile(t, app, libID, showID, p, 1, n)
	}
	time.Sleep(1200 * time.Millisecond)
	for n, id := range episodeIDs {
		var codec *string
		_ = app.DB.SQL.QueryRow(`SELECT video_codec FROM library_file WHERE id = ?`, id).Scan(&codec)
		if codec != nil {
			t.Fatalf("disabled plugin probed episode %d", n)
		}
	}
	// Re-enabling schedules a full backfill for pending files.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/strm-prefetch/enabled", `{"enabled":true}`, nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["state"] != "active" {
		t.Fatalf("enable strm status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Use on-demand mode for the remaining event-driven jump assertions.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/wasm-plugins/strm-prefetch/settings",
		`{"values":{"on_demand_only":true,"interval_seconds":0.5,"next_episodes":2,"on_view_limit":1}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update strm settings status=%d body=%s", rec.Code, rec.Body.String())
	}
	time.Sleep(1200 * time.Millisecond)
	for n, id := range episodeIDs {
		var codec *string
		_ = app.DB.SQL.QueryRow(`SELECT video_codec FROM library_file WHERE id = ?`, id).Scan(&codec)
		if codec != nil {
			t.Fatalf("on-demand mode probed episode %d without a viewing signal", n)
		}
	}

	// playback.started queues the next episodes after the played one.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/progress",
		fmt.Sprintf(`{"media_item_id":%d,"season_number":1,"episode_number":3,"event":"start","position_ms":0}`, showID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("playback start status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitCodec(episodeIDs[4], "h264", "episode 4 probe")
	waitCodec(episodeIDs[5], "h264", "episode 5 probe")
	time.Sleep(800 * time.Millisecond)
	if strings.Contains(readLog(), "e1.mkv") || strings.Contains(readLog(), "e2.mkv") || strings.Contains(readLog(), "e3.mkv") {
		t.Fatalf("playback jump probed unexpected episodes: %s", readLog())
	}

	// library.item.viewed probes the first file of the item.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/items/%d", libID, showID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("item detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitCodec(episodeIDs[1], "h264", "episode 1 probe")
	time.Sleep(800 * time.Millisecond)
	var e2Codec *string
	_ = app.DB.SQL.QueryRow(`SELECT video_codec FROM library_file WHERE id = ?`, episodeIDs[2]).Scan(&e2Codec)
	if e2Codec != nil {
		t.Fatalf("view limit 1 probed episode 2 too")
	}

	// library.item.favorited probes the remaining file of the item.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/playback/marks",
		fmt.Sprintf(`{"media_item_id":%d,"favorite":true}`, showID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("favorite status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitCodec(episodeIDs[2], "h264", "episode 2 probe")
	_ = episodePaths

	// The four integration events are emitted with the catalog version and
	// payload shape consumed by webhooks and built-in media helpers.
	for _, name := range []string{"library.files.added", "playback.started", "library.item.viewed", "library.item.favorited"} {
		var version, rawPayload string
		if err := app.DB.SQL.QueryRow(`SELECT version, payload FROM domain_event WHERE name = ? ORDER BY seq DESC LIMIT 1`, name).Scan(&version, &rawPayload); err != nil {
			t.Fatalf("event %s missing: %v", name, err)
		}
		if version != "2.0" {
			t.Fatalf("event %s version = %s", name, version)
		}
		var payload map[string]any
		if err := json.Unmarshal([]byte(rawPayload), &payload); err != nil {
			t.Fatalf("event %s payload: %v", name, err)
		}
		if name == "library.files.added" {
			if !strings.Contains(rawPayload, `"strm":true`) {
				t.Fatalf("files.added payload missing strm flag: %s", rawPayload)
			}
			continue
		}
		media, _ := payload["media"].(map[string]any)
		if media == nil || media["title"] == nil || int64(media["id"].(float64)) != showID {
			t.Fatalf("event %s media payload = %s", name, rawPayload)
		}
	}

	// Logs/audit capture settings and runtime activity for the built-in.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/wasm-plugins/strm-prefetch/logs", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("strm logs status=%d body=%s", rec.Code, rec.Body.String())
	}
	logs := dataMap(t, rec)["logs"].([]any)
	if len(logs) == 0 {
		t.Fatal("expected strm-prefetch runtime log entries")
	}
}
