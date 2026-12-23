package httpapi

import (
	"net/http"
	"testing"
)

func TestM4ItemSegmentsAndRelations(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	// --- segments ---
	if _, err := app.DB.SQL.Exec(`UPDATE library SET detect_media_segments = 1 WHERE id = 2`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO media_segment
(created_at, updated_at, library_file_id, fingerprint_status, source_size, algo_version, segments)
VALUES ('2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 2, 'ok', 1048576, 10,
        '[{"type":"intro","start_ms":1000,"end_ms":5000},{"type":"outro","start_ms":60000,"end_ms":65000,"to_end":true}]')`); err != nil {
		t.Fatal(err)
	}
	// Season 2 file has no segment state yet; trashed file must be skipped.
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_file
(created_at, updated_at, id, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source, state)
VALUES ('2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 3, 2, 2, 2, 1, '/media/acceptance/tv/S02E01.mkv', 100, 'scan', 'in_place')`); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO library_file
(created_at, updated_at, id, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source, state)
VALUES ('2026-01-01 00:00:00.000000', '2026-01-01 00:00:00.000000', 4, 2, 2, 1, 2, '/media/acceptance/tv/S01E02.mkv', 100, 'scan', 'trashed')`); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2/segments", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member segments status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2/segments", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("segments status=%d body=%s", rec.Code, rec.Body.String())
	}
	body := decodeJSON(t, rec)
	list := body["data"].([]any)
	if len(list) != 2 {
		t.Fatalf("segments list=%v", list)
	}
	first := list[0].(map[string]any)
	if first["file_id"] != float64(2) || first["season"] != float64(1) || first["episode"] != float64(1) || first["duration_seconds"] != float64(2700) {
		t.Fatalf("first file=%v", first)
	}
	segs := first["segments"].([]any)
	if len(segs) != 2 {
		t.Fatalf("segments=%v", segs)
	}
	intro := segs[0].(map[string]any)
	if intro["type"] != "intro" || intro["start_ms"] != float64(0) || intro["end_ms"] != float64(5000) || intro["to_end"] != false {
		t.Fatalf("head-snapped intro=%v", intro)
	}
	outro := segs[1].(map[string]any)
	if outro["type"] != "outro" || outro["to_end"] != true {
		t.Fatalf("outro=%v", outro)
	}
	second := list[1].(map[string]any)
	if second["file_id"] != float64(3) || second["season"] != float64(2) || len(second["segments"].([]any)) != 0 {
		t.Fatalf("second file=%v", second)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2/segments?season=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("season filter status=%d", rec.Code)
	}
	if got := decodeJSON(t, rec)["data"].([]any); len(got) != 1 || got[0].(map[string]any)["file_id"] != float64(2) {
		t.Fatalf("season filter data=%v", got)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2/segments?season=-1", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("negative season status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/999/segments", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemRemoved" {
		t.Fatalf("missing item key=%q", key)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/1/segments", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("item without files status=%d", rec.Code)
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemHasNoFiles" {
		t.Fatalf("item without files key=%q", key)
	}

	// --- relations ---
	ts := "2026-01-01 00:00:00.000000"
	stmts := []string{
		`INSERT INTO downloader_client
(created_at, updated_at, id, name, client_type, url, enabled, status, is_default)
VALUES ('` + ts + `', '` + ts + `', 1, 'qb-main', 'qbittorrent', 'http://127.0.0.1:8080', 1, 'ok', 1)`,
		`INSERT INTO subscription
(created_at, updated_at, id, media_item_id, kind, selected_seasons, follow_future, status, library_id, selection_mode, smart_policy)
VALUES ('` + ts + `', '` + ts + `', 1, 1, 'movie', '[]', 1, 'active', 1, 'smart', '{}')`,
		`INSERT INTO subscription_download_attempt
(created_at, updated_at, id, subscription_id, downloader_id, info_hash, site_id, torrent_id, torrent_title, units, quality, hit_and_run, owned_by_movieclaw, status, last_progress_at, missing_observations, search_attempts, download_name)
VALUES ('` + ts + `', '` + ts + `', 1, 1, 1, 'HASH-SUB', 'site-sub', 'tid-sub', 'Sub Torrent', '[[1,2],[1,1]]', '{}', 1, 1, 'downloading', '` + ts + `', 0, 0, 'Fallback Name')`,
		`INSERT INTO subscription_download_attempt
(created_at, updated_at, id, subscription_id, downloader_id, info_hash, site_id, torrent_id, torrent_title, units, quality, hit_and_run, owned_by_movieclaw, status, last_progress_at, missing_observations, search_attempts)
VALUES ('` + ts + `', '` + ts + `', 2, 1, 1, 'hash-sub', 'site-dup', 'tid-dup', 'Duplicate', '[[9,9]]', '{}', 0, 1, 'done', '` + ts + `', 0, 0)`,
		`INSERT INTO manual_download_intent
(created_at, updated_at, id, info_hash, media_item_id, library_id, site_id, torrent_id, downloader_id, download_name)
VALUES ('` + ts + `', '` + ts + `', 1, 'HASH-MAN', 1, 1, 'site-man', 'tid-man', 1, 'Manual DL')`,
		`INSERT INTO library_file
(created_at, updated_at, id, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source)
VALUES ('` + ts + `', '` + ts + `', 5, 1, NULL, 0, 0, '/media/acceptance/movies/unknown.mkv', 1, 'scan')`,
		`INSERT INTO library_file
(created_at, updated_at, id, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source)
VALUES ('` + ts + `', '` + ts + `', 6, 1, 1, 0, 0, '/media/acceptance/movies/manual.mkv', 1, 'scan')`,
		`INSERT INTO library_file
(created_at, updated_at, id, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, source)
VALUES ('` + ts + `', '` + ts + `', 7, 1, 1, 0, 0, '/media/acceptance/movies/file.mkv', 1, 'scan')`,
		`INSERT INTO download_file_source (created_at, updated_at, id, library_file_id, info_hash, downloader_id, site_id, torrent_id)
VALUES ('` + ts + `', '` + ts + `', 1, 1, 'hash-sub', 1, 'site-sub-file', 'tid-sub-file')`,
		`INSERT INTO download_file_source (created_at, updated_at, id, library_file_id, info_hash, downloader_id, site_id, torrent_id)
VALUES ('` + ts + `', '` + ts + `', 2, 6, 'HASH-MAN', 1, 'site-man-file', 'tid-man-file')`,
		`INSERT INTO download_file_source (created_at, updated_at, id, library_file_id, info_hash, downloader_id, site_id, torrent_id)
VALUES ('` + ts + `', '` + ts + `', 3, 7, 'HASH-FILE', 1, 'site-file', 'tid-file')`,
		`INSERT INTO download_file_source (created_at, updated_at, id, library_file_id, info_hash, downloader_id, site_id, torrent_id)
VALUES ('` + ts + `', '` + ts + `', 4, 2, 'hash-sub', 1, 'site-other', 'tid-other')`,
		`INSERT INTO download_file_source (created_at, updated_at, id, library_file_id, info_hash, downloader_id, site_id, torrent_id)
VALUES ('` + ts + `', '` + ts + `', 5, 5, 'hash-file', 1, 'site-unknown', 'tid-unknown')`,
		`INSERT INTO download_file_source (created_at, updated_at, id, library_file_id, info_hash, downloader_id, site_id, torrent_id)
VALUES ('` + ts + `', '` + ts + `', 6, 3, 'hash-file', 1, 'site-other2', 'tid-other2')`,
	}
	for _, stmt := range stmts {
		if _, err := app.DB.SQL.Exec(stmt); err != nil {
			t.Fatalf("seed relations: %v\n%s", err, stmt)
		}
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1/relations", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member relations status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1/relations", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("relations status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["media_item_id"] != float64(1) || data["subscription_id"] != float64(1) || data["subscription_status"] != "active" {
		t.Fatalf("relations header=%v", data)
	}
	torrents := data["torrents"].([]any)
	if len(torrents) != 3 {
		t.Fatalf("torrents=%v", torrents)
	}
	sub := torrents[0].(map[string]any)
	if sub["info_hash"] != "hash-sub" || sub["downloader_id"] != float64(1) || sub["downloader_name"] != "qb-main" ||
		sub["title"] != "Sub Torrent" || sub["source"] != "subscription" || sub["site_id"] != "site-sub" ||
		sub["torrent_id"] != "tid-sub" || sub["owned_by_movieclaw"] != true || sub["hit_and_run"] != true ||
		sub["status"] != "downloading" || len(sub["file_ids"].([]any)) != 1 ||
		sub["file_ids"].([]any)[0] != float64(1) || len(sub["other_file_ids"].([]any)) != 1 ||
		sub["other_file_ids"].([]any)[0] != float64(2) {
		t.Fatalf("subscription relation=%v", sub)
	}
	subUnits := sub["units"].([]any)
	if len(subUnits) != 2 || subUnits[0].([]any)[0] != float64(1) || subUnits[0].([]any)[1] != float64(2) || subUnits[1].([]any)[1] != float64(1) {
		t.Fatalf("subscription units=%v", subUnits)
	}
	manual := torrents[1].(map[string]any)
	if manual["info_hash"] != "hash-man" || manual["title"] != "Manual DL" || manual["source"] != "manual" ||
		manual["owned_by_movieclaw"] != true || manual["hit_and_run"] != nil || manual["status"] != nil ||
		len(manual["units"].([]any)) != 0 || len(manual["file_ids"].([]any)) != 1 ||
		manual["file_ids"].([]any)[0] != float64(6) || len(manual["other_file_ids"].([]any)) != 0 {
		t.Fatalf("manual relation=%v", manual)
	}
	fileRel := torrents[2].(map[string]any)
	if fileRel["info_hash"] != "hash-file" || fileRel["title"] != nil || fileRel["source"] != "file" ||
		fileRel["owned_by_movieclaw"] != nil || fileRel["hit_and_run"] != nil || fileRel["status"] != nil {
		t.Fatalf("file relation=%v", fileRel)
	}
	if fileRel["file_ids"].([]any)[0] != float64(7) {
		t.Fatalf("file ids=%v", fileRel["file_ids"])
	}
	fileUnits := fileRel["units"].([]any)
	if len(fileUnits) != 1 || fileUnits[0].([]any)[0] != float64(0) || fileUnits[0].([]any)[1] != float64(0) {
		t.Fatalf("file units=%v", fileUnits)
	}
	other := fileRel["other_file_ids"].([]any)
	if len(other) != 2 || other[0] != float64(3) || other[1] != float64(5) {
		t.Fatalf("file other ids=%v", other)
	}

	// Item 2 in library 2 has no subscription: file sources only.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/2/items/2/relations", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("item2 relations status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["subscription_id"] != nil || data["subscription_status"] != nil {
		t.Fatalf("item2 subscription=%v", data)
	}
	if len(data["torrents"].([]any)) != 2 {
		t.Fatalf("item2 torrents=%v", data["torrents"])
	}
	// Missing item / no file in library.
	for _, path := range []string{"/api/v1/libraries/1/items/999/relations", "/api/v1/libraries/2/items/1/relations"} {
		rec = doRequest(t, app, http.MethodGet, path, "", nil, admin...)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("missing relations %s status=%d", path, rec.Code)
		}
		if _, _, key := errorFields(t, rec); key != "errors.downloadSources.itemMissing" {
			t.Fatalf("missing relations key=%q", key)
		}
	}
}
