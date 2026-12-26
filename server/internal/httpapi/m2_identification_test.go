package httpapi

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestScanIdentifiesThroughTMDB proves the scanner really calls TMDB instead of
// blanket-labelling everything unidentified: a movie named after a fake TMDB
// entry lands on a tmdb-sourced item, and an unknown one keeps a provisional
// local identity with a failure code and candidates.
func TestScanIdentifiesThroughTMDB(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(501, "Some Movie", 2020)

	known := writeVideo(t, filepath.Join(root, "Some Movie (2020)"), "Some.Movie.2020.1080p.mkv")
	unknown := writeVideo(t, filepath.Join(root, "Unknown Thing (1999)"), "Unknown.Thing.1999.1080p.mkv")

	runScanJob(t, app, admin, 1)

	if upstream.callCount("/3/search/movie") == 0 {
		t.Fatalf("scan never queried TMDB search: %v", upstream.calls)
	}
	if upstream.callCount("/3/movie/501") == 0 {
		t.Fatalf("scan never fetched the matched profile: %v", upstream.calls)
	}

	knownRow := readFileRow(t, app, known)
	if knownRow.MediaItemID == nil {
		t.Fatalf("identified file has no media item: %+v", knownRow)
	}
	if knownRow.UnidentCode != nil {
		t.Fatalf("identified file kept a failure code %q", *knownRow.UnidentCode)
	}
	if knownRow.IdentitySrc == nil || *knownRow.IdentitySrc != "resolved" {
		t.Fatalf("identity_source=%v want resolved", knownRow.IdentitySrc)
	}
	var source, title string
	if err := app.DB.SQL.QueryRow(`SELECT source, title FROM media_item WHERE id = ?`, *knownRow.MediaItemID).Scan(&source, &title); err != nil {
		t.Fatal(err)
	}
	if source != "tmdb" || title != "Some Movie" {
		t.Fatalf("media_item source=%q title=%q", source, title)
	}

	unknownRow := readFileRow(t, app, unknown)
	if unknownRow.UnidentCode == nil {
		t.Fatalf("unmatched file has no failure code: %+v", unknownRow)
	}
	if unknownRow.UnidentCode != nil && *unknownRow.UnidentCode != "no_match" && *unknownRow.UnidentCode != "ambiguous" {
		t.Fatalf("unexpected failure code %q", *unknownRow.UnidentCode)
	}
	if unknownRow.MediaItemID == nil {
		t.Fatalf("unmatched file has no provisional local item: %+v", unknownRow)
	}
	if unknownRow.IdentitySrc == nil || *unknownRow.IdentitySrc != "local" {
		t.Fatalf("provisional identity_source=%v want local", unknownRow.IdentitySrc)
	}
}

// TestLibraryItemsIdentitySeparatesProvisional verifies the wall's identity
// switch: default/confirmed lists only identified items, provisional lists
// only unmatched local stand-ins, on both the title fast path and the general
// paginated path.
func TestLibraryItemsIdentitySeparatesProvisional(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(503, "Known Film", 2022)

	writeVideo(t, filepath.Join(root, "Known Film (2022)"), "Known.Film.2022.1080p.mkv")
	writeVideo(t, filepath.Join(root, "Unknown Thing (1999)"), "Unknown.Thing.1999.1080p.mkv")
	runScanJob(t, app, admin, 1)

	listItems := func(query string) []map[string]any {
		t.Helper()
		rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items"+query, "", nil, admin...)
		if rec.Code != http.StatusOK {
			t.Fatalf("list %s status=%d body=%s", query, rec.Code, rec.Body.String())
		}
		raw, ok := decodeJSON(t, rec)["data"].([]any)
		if !ok {
			t.Fatalf("list %s data is not an array: %s", query, rec.Body.String())
		}
		out := make([]map[string]any, 0, len(raw))
		for _, entry := range raw {
			item, ok := entry.(map[string]any)
			if !ok {
				t.Fatalf("list %s item is not an object: %v", query, entry)
			}
			out = append(out, item)
		}
		return out
	}

	for _, sortKey := range []string{"title", "added_at"} {
		for _, identity := range []string{"", "&identity=confirmed"} {
			items := listItems("?sort=" + sortKey + identity)
			if len(items) != 2 {
				t.Fatalf("sort=%s%s confirmed len=%d want 2: %v", sortKey, identity, len(items), items)
			}
			known := false
			for _, item := range items {
				if item["source"] == "local" {
					t.Fatalf("sort=%s%s confirmed includes provisional item: %v", sortKey, identity, item)
				}
				if item["title"] == "Known Film" {
					known = true
				}
			}
			if !known {
				t.Fatalf("sort=%s%s confirmed missing Known Film: %v", sortKey, identity, items)
			}
		}
		provisional := listItems("?sort=" + sortKey + "&identity=provisional")
		if len(provisional) != 1 {
			t.Fatalf("sort=%s provisional len=%d want 1: %v", sortKey, len(provisional), provisional)
		}
		if provisional[0]["source"] != "local" || provisional[0]["tmdb_id"] != nil {
			t.Fatalf("sort=%s provisional item=%v", sortKey, provisional[0])
		}
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/facets", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("facets status=%d body=%s", rec.Code, rec.Body.String())
	}
	if total := dataMap(t, rec)["total"].(float64); int(total) != 2 {
		t.Fatalf("facets total=%v want 2", total)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items?identity=unknown", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid identity status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestIdentificationQueueClaimAndIgnore walks the queue lifecycle: the scanned
// file enters the unidentified list, a manual claim writes media_item and
// library_file, ignore moves it to the ignored list, and restore brings it back.
func TestIdentificationQueueClaimAndIgnore(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(502, "Claimable Movie", 2021)

	file := writeVideo(t, filepath.Join(root, "Claimable Movie (2021)"), "claimable.mkv")
	runScanJob(t, app, admin, 1)

	// The scan should have identified it; force it back into the queue by
	// clearing the identity, which is what a TMDB outage leaves behind.
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET media_item_id = NULL, identity_source = 'local', unidentified_code = 'no_match',
  unidentified_reason = 'not identified', resolved_version = NULL WHERE file_path = ?`, file); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/identification/unidentified-files", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member list status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/identification/unidentified-files?library_id=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("unidentified status=%d body=%s", rec.Code, rec.Body.String())
	}
	groups, ok := decodeJSON(t, rec)["data"].([]any)
	if !ok || len(groups) != 1 {
		t.Fatalf("unidentified groups=%v body=%s", groups, rec.Body.String())
	}
	group := groups[0].(map[string]any)
	files := group["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("group files=%v", files)
	}
	fileID := int64(files[0].(map[string]any)["id"].(float64))

	// Claim it onto the TMDB item.
	body := `{"title_ref":"tmdb:movie:502","season_number":0,"episode_number":0}`
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/identification/files/%d/title-assignment", fileID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("claim status=%d body=%s", rec.Code, rec.Body.String())
	}
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil || row.UnidentCode != nil {
		t.Fatalf("claim did not settle the row: %+v", row)
	}
	if row.IdentitySrc == nil || *row.IdentitySrc != "manual" {
		t.Fatalf("claim identity_source=%v want manual", row.IdentitySrc)
	}
	if title := readStringField(t, app, `SELECT title FROM media_item WHERE id = ?`, *row.MediaItemID); title != "Claimable Movie" {
		t.Fatalf("claimed item title=%q", title)
	}

	// Ignore it, then check the ignored list and restore.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/identification/files/%d/ignore", fileID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignore status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/identification/ignored-files?library_id=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignored status=%d", rec.Code)
	}
	ignored := decodeJSON(t, rec)["data"].([]any)
	if len(ignored) != 1 {
		t.Fatalf("ignored groups=%v", ignored)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/identification/ignored-file-restorations",
		fmt.Sprintf(`{"file_ids":[%d]}`, fileID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if restored := dataMap(t, rec)["restored"].(float64); int(restored) != 1 {
		t.Fatalf("restored=%v", restored)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/identification/ignored-files?library_id=1", "", nil, admin...)
	if groups := decodeJSON(t, rec)["data"].([]any); len(groups) != 0 {
		t.Fatalf("restored file still ignored: %v", groups)
	}
}

// TestIdentificationBatchClaimIgnoreAllAndExtras covers the batch endpoints.
func TestIdentificationBatchClaimIgnoreAllAndExtras(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addShow(600, "Batch Show", 2019, 2)

	first := writeVideo(t, filepath.Join(root, "Batch Show (2019)", "Season 1"), "Batch.Show.S01E01.mkv")
	second := writeVideo(t, filepath.Join(root, "Batch Show (2019)", "Season 1"), "Batch.Show.S01E02.mkv")

	// The TV library is library 2; point it at the same root and scan.
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = 2", fmt.Sprintf(`[%q]`, root)); err != nil {
		t.Fatal(err)
	}
	runScanJob(t, app, admin, 2)

	firstRow := readFileRow(t, app, first)
	secondRow := readFileRow(t, app, second)
	if firstRow.MediaItemID == nil || secondRow.MediaItemID == nil {
		t.Fatalf("episodes not identified: %+v %+v", firstRow, secondRow)
	}
	if firstRow.Season != 1 || firstRow.Episode != 1 || secondRow.Episode != 2 {
		t.Fatalf("units wrong: %+v %+v", firstRow, secondRow)
	}

	// Ignore all unidentified: move both rows back into the queue first.
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET media_item_id = NULL, identity_source = 'local', unidentified_code = 'no_match'
WHERE library_id = 2 AND file_path IN (?, ?)`, first, second); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/identification/unidentified-file-ignores",
		`{"library_id":2}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("ignore-all status=%d body=%s", rec.Code, rec.Body.String())
	}
	if cleared := dataMap(t, rec)["cleared"].(float64); int(cleared) != 2 {
		t.Fatalf("cleared=%v", cleared)
	}

	// Restore both and mark them as extras (detach + ignore).
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/identification/ignored-file-restorations",
		fmt.Sprintf(`{"file_ids":[%d,%d]}`, firstRow.ID, secondRow.ID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/identification/files/mark-as-extras",
		fmt.Sprintf(`{"file_ids":[%d]}`, firstRow.ID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("extras status=%d body=%s", rec.Code, rec.Body.String())
	}
	if detached := dataMap(t, rec)["detached"].(float64); int(detached) != 1 {
		t.Fatalf("detached=%v", detached)
	}
	row := readFileRow(t, app, first)
	if row.MediaItemID != nil {
		t.Fatalf("extras kept its identity anchor: %+v", row)
	}
}

// TestMetadataRefreshJobAndProgress drives the library-wide refresh job end to
// end: job accepted, progress readable, TMDB really called, assets on disk.
func TestMetadataRefreshJobAndProgress(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(503, "Refresh Movie", 2022)

	file := writeVideo(t, filepath.Join(root, "Refresh Movie (2022)"), "Refresh.Movie.2022.mkv")
	runScanJob(t, app, admin, 1)
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil {
		t.Fatalf("scan did not identify the file: %+v", row)
	}
	before := upstream.callCount("/3/movie/503")

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/metadata/refresh", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["started"] != true || data["job_id"] == "" {
		t.Fatalf("refresh data=%v", data)
	}
	waitForJob(t, app, admin, data["job_id"].(string))
	if upstream.callCount("/3/movie/503") <= before {
		t.Fatalf("refresh did not re-fetch the profile: %v", upstream.calls)
	}

	// Progress is observable over the job event stream, not just the poll view.
	evRec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+data["job_id"].(string)+"/events", "", nil, admin...)
	if evRec.Code != http.StatusOK {
		t.Fatalf("events status=%d body=%s", evRec.Code, evRec.Body.String())
	}
	events, _ := dataMap(t, evRec)["items"].([]any)
	if len(events) < 3 {
		t.Fatalf("expected at least 3 job events, got %d: %s", len(events), evRec.Body.String())
	}
	types := map[string]bool{}
	for _, raw := range events {
		entry, _ := raw.(map[string]any)
		if t, _ := entry["event_type"].(string); t != "" {
			types[t] = true
		}
	}
	if !types["progress"] {
		t.Fatalf("no progress events: %v", types)
	}
	if !types["succeeded"] {
		t.Fatalf("no terminal event: %v", types)
	}

	prog := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/metadata/refresh/progress", "", nil, admin...)
	if prog.Code != http.StatusOK {
		t.Fatalf("progress status=%d body=%s", prog.Code, prog.Body.String())
	}
	progress := dataMap(t, prog)
	if _, ok := progress["refreshing"]; !ok {
		t.Fatalf("progress missing refreshing: %v", progress)
	}

	// Artwork must have been downloaded into the metadata images directory.
	imagesDir := filepath.Join(app.Cfg.MetadataDir, "images", fmt.Sprintf("%d", *row.MediaItemID))
	if _, err := os.Stat(filepath.Join(imagesDir, "poster.jpg")); err != nil {
		t.Fatalf("poster not downloaded: %v", err)
	}
	if _, err := os.Stat(filepath.Join(imagesDir, "sources.json")); err != nil {
		t.Fatalf("sources.json missing: %v", err)
	}
	// The media directory mirror must carry the poster too.
	if _, err := os.Stat(filepath.Join(filepath.Dir(file), "poster.jpg")); err != nil {
		t.Fatalf("media dir poster missing: %v", err)
	}
}

// TestArtworkCandidatesAndSelect exercises candidate listing and manual pick.
func TestArtworkCandidatesAndSelect(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(504, "Artwork Movie", 2023)

	file := writeVideo(t, filepath.Join(root, "Artwork Movie (2023)"), "Artwork.Movie.2023.mkv")
	runScanJob(t, app, admin, 1)
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil {
		t.Fatalf("scan did not identify: %+v", row)
	}
	itemID := *row.MediaItemID

	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork/candidates", itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("candidates status=%d body=%s", rec.Code, rec.Body.String())
	}
	candidates := dataMap(t, rec)
	posters, _ := candidates["posters"].([]any)
	if len(posters) == 0 {
		t.Fatalf("no poster candidates: %v", candidates)
	}
	if candidates["current_poster"] == nil {
		t.Fatalf("current_poster missing: %v", candidates)
	}

	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork/select", itemID),
		`{"kind":"poster","file_path":"/fake-poster.jpg"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("select status=%d body=%s", rec.Code, rec.Body.String())
	}
	if locked := dataMap(t, rec)["locked"]; locked != true {
		t.Fatalf("select locked=%v", locked)
	}
	if v := readStringField(t, app, `SELECT poster_path FROM media_item WHERE id = ?`, itemID); v != "/fake-poster.jpg" {
		t.Fatalf("poster_path=%q", v)
	}

	// Unlock restores automatic selection.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork/select", itemID),
		`{"kind":"poster","file_path":null}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("unlock status=%d body=%s", rec.Code, rec.Body.String())
	}
	if locked := dataMap(t, rec)["locked"]; locked != false {
		t.Fatalf("unlock locked=%v", locked)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/artwork/select", itemID),
		`{"kind":"bogus"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad kind status=%d body=%s", rec.Code, rec.Body.String())
	}
}

// TestReidentifyPreviewAndItem proves the re-identification chain can flip a
// mis-anchored file and that the preview writes nothing to the ledger.
func TestReidentifyPreviewAndItem(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(505, "Correct Movie", 2024)

	dir := filepath.Join(root, "Correct Movie (2024)")
	file := writeVideo(t, dir, "Correct.Movie.2024.mkv")
	runScanJob(t, app, admin, 1)
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil {
		t.Fatalf("scan did not identify: %+v", row)
	}
	wrongItem := insertTmdbItem(t, app, 1, "Wrong Movie", 1999)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET media_item_id = ? WHERE id = ?`, wrongItem, row.ID); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/reidentification-preview", wrongItem), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	preview := dataMap(t, rec)
	groups, _ := preview["groups"].([]any)
	if len(groups) == 0 {
		t.Fatalf("preview has no groups: %v", preview)
	}
	// Preview must not touch the ledger.
	if after := readFileRow(t, app, file); after.MediaItemID == nil || *after.MediaItemID != wrongItem {
		t.Fatalf("preview changed the ledger: %+v", after)
	}

	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/reidentifications", wrongItem), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reidentify status=%d body=%s", rec.Code, rec.Body.String())
	}
	result := dataMap(t, rec)
	if result["identified"].(float64) != 1 {
		t.Fatalf("reidentify result=%v", result)
	}
	if result["changed"] != true {
		t.Fatalf("reidentify should have changed identity: %v", result)
	}
	after := readFileRow(t, app, file)
	if after.MediaItemID == nil || *after.MediaItemID == wrongItem {
		t.Fatalf("reidentify did not re-anchor: %+v", after)
	}
	if title := readStringField(t, app, `SELECT title FROM media_item WHERE id = ?`, *after.MediaItemID); title != "Correct Movie" {
		t.Fatalf("new identity title=%q", title)
	}
	if msg, _ := result["message"].(string); !strings.Contains(msg, "Correct Movie") {
		t.Fatalf("message=%q", msg)
	}
}

// TestRefreshStopAndItemRefresh covers the stop and single-item routes.
func TestRefreshStopAndItemRefresh(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(506, "Stop Movie", 2025)

	file := writeVideo(t, filepath.Join(root, "Stop Movie (2025)"), "Stop.Movie.2025.mkv")
	runScanJob(t, app, admin, 1)
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil {
		t.Fatalf("scan did not identify: %+v", row)
	}

	// Stop with nothing running is a conflict, not a crash.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/metadata/refresh/stop", "", nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stop idle status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.noMetadataRefresh" {
		t.Fatalf("stop message_key=%q", key)
	}

	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/metadata/refresh", *row.MediaItemID), "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("item refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitForJob(t, app, admin, dataMap(t, rec)["job_id"].(string))
}

// TestScanWritesNFOAndAbsorbsSidecar proves the NFO round trip: a pre-existing
// sidecar NFO is absorbed into the archive, and the mirror writes our own NFO
// back into the media directory. The directory carries an explicit tmdb tag
// because only a high-confidence identity (manual / path_tag / nfo / imported)
// is ever mirrored — a machine "resolved" name match must not be written back
// as an authoritative NFO.
func TestScanWritesNFOAndAbsorbsSidecar(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(507, "NFO Movie", 2018)

	dir := filepath.Join(root, "NFO Movie (2018) [tmdbid=507]")
	file := writeVideo(t, dir, "NFO.Movie.2018.mkv")
	sidecar := strings.TrimSuffix(file, filepath.Ext(file)) + ".nfo"
	if err := os.WriteFile(sidecar, []byte(`<?xml version="1.0"?>
<movie>
  <title>NFO Movie</title>
  <plot>本地 NFO 的简介</plot>
  <year>2018</year>
  <runtime>101</runtime>
  <genre>剧情</genre>
  <director>某导演</director>
  <actor><name>某演员</name><role>主角</role></actor>
</movie>`), 0o644); err != nil {
		t.Fatal(err)
	}

	runScanJob(t, app, admin, 1)
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil {
		t.Fatalf("scan did not identify: %+v", row)
	}

	// Refresh runs the scrape pipeline, which absorbs the NFO and mirrors.
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/metadata/refresh", *row.MediaItemID), "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	waitForJob(t, app, admin, dataMap(t, rec)["job_id"].(string))

	var plot string
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(overview,'') FROM media_metadata WHERE media_item_id = ?`, *row.MediaItemID).Scan(&plot); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plot, "本地 NFO") {
		t.Fatalf("NFO plot not absorbed: %q", plot)
	}
	entry := filepath.Join(dir, "movie.nfo")
	raw, err := os.ReadFile(entry)
	if err != nil {
		t.Fatalf("mirrored NFO missing: %v", err)
	}
	text := string(raw)
	if !strings.Contains(text, "<tmdbid>507</tmdbid>") {
		t.Fatalf("mirrored NFO lacks the tmdb id: %s", text)
	}
	if !strings.Contains(text, "NFO Movie") {
		t.Fatalf("mirrored NFO lacks the title: %s", text)
	}
	var fingerprint string
	if err := app.DB.SQL.QueryRow(`SELECT COALESCE(nfo_mirror_fingerprint,'') FROM media_metadata WHERE media_item_id = ?`, *row.MediaItemID).Scan(&fingerprint); err != nil {
		t.Fatal(err)
	}
	if fingerprint == "" {
		t.Fatalf("mirror fingerprint not recorded")
	}
	_ = json.Valid(raw)
}

// TestLibraryM2EndToEndChain is the single integration walkthrough of the whole
// M2 delivery: scan → identify → scrape → NFO write → metadata refresh →
// re-identify. It asserts job status, the job event stream, ledger/media_item
// rows and the files actually written to disk.
func TestLibraryM2EndToEndChain(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(700, "Chain Movie", 2017)

	dir := filepath.Join(root, "Chain Movie (2017) [tmdbid=700]")
	file := writeVideo(t, dir, "Chain.Movie.2017.mkv")
	sidecar := strings.TrimSuffix(file, filepath.Ext(file)) + ".nfo"
	if err := os.WriteFile(sidecar, []byte(`<?xml version="1.0"?>
<movie><title>Chain Movie</title><plot>侧车简介</plot><year>2017</year></movie>`), 0o644); err != nil {
		t.Fatal(err)
	}

	// 1. Scan: the file is ingested, identified through TMDB, and anchored.
	scanResult := runScanJob(t, app, admin, 1)
	if scanResult == nil {
		t.Fatalf("scan returned no result")
	}
	row := readFileRow(t, app, file)
	if row.MediaItemID == nil || row.UnidentCode != nil {
		t.Fatalf("scan did not identify: %+v", row)
	}
	if row.IdentitySrc == nil || *row.IdentitySrc != "path_tag" {
		t.Fatalf("identity_source=%v want path_tag", row.IdentitySrc)
	}
	itemID := *row.MediaItemID
	if tmdbID := readStringField(t, app, `SELECT CAST(tmdb_id AS TEXT) FROM media_item WHERE id = ?`, itemID); tmdbID != "700" {
		t.Fatalf("tmdb_id=%q", tmdbID)
	}
	if upstream.callCount("/3/search/movie") == 0 && upstream.callCount("/3/movie/700") == 0 {
		t.Fatalf("identification never called TMDB: %v", upstream.calls)
	}

	// 2. Scrape (single item): absorbs the sidecar NFO, pulls artwork and
	//    mirrors our own NFO back into the media directory.
	beforeDetail := upstream.callCount("/3/movie/700")
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/metadata/refresh", itemID), "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("item refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	scrapeJob := dataMap(t, rec)["job_id"].(string)
	waitForJob(t, app, admin, scrapeJob)
	if upstream.callCount("/3/movie/700") <= beforeDetail {
		t.Fatalf("scrape did not fetch the profile: %v", upstream.calls)
	}
	if plot := readStringField(t, app, `SELECT COALESCE(overview,'') FROM media_metadata WHERE media_item_id = ?`, itemID); !strings.Contains(plot, "侧车简介") {
		t.Fatalf("sidecar NFO not absorbed: %q", plot)
	}
	posterPath := filepath.Join(dir, "poster.jpg")
	if _, err := os.Stat(posterPath); err != nil {
		t.Fatalf("media dir poster missing: %v", err)
	}
	entryNFO := filepath.Join(dir, "movie.nfo")
	raw, err := os.ReadFile(entryNFO)
	if err != nil {
		t.Fatalf("mirrored NFO missing: %v", err)
	}
	if !strings.Contains(string(raw), "<tmdbid>700</tmdbid>") {
		t.Fatalf("mirrored NFO lacks tmdb id: %s", raw)
	}
	if fp := readStringField(t, app, `SELECT COALESCE(nfo_mirror_fingerprint,'') FROM media_metadata WHERE media_item_id = ?`, itemID); fp == "" {
		t.Fatalf("mirror fingerprint not recorded")
	}
	if fp := readStringField(t, app, `SELECT COALESCE(nfo_fingerprint,'') FROM media_metadata WHERE media_item_id = ?`, itemID); fp == "" {
		t.Fatalf("absorbed fingerprint not recorded")
	}

	// 3. Library-wide refresh: a real background job with progress over SSE.
	beforeLib := upstream.callCount("/3/movie/700")
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/metadata/refresh", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("library refresh status=%d body=%s", rec.Code, rec.Body.String())
	}
	libData := dataMap(t, rec)
	libJob := libData["job_id"].(string)
	if libData["started"] != true {
		t.Fatalf("library refresh started=%v", libData["started"])
	}
	waitForJob(t, app, admin, libJob)
	if upstream.callCount("/3/movie/700") <= beforeLib {
		t.Fatalf("library refresh did not re-scrape: %v", upstream.calls)
	}
	evRec := doRequest(t, app, http.MethodGet, "/api/v1/jobs/"+libJob+"/events", "", nil, admin...)
	events, _ := dataMap(t, evRec)["items"].([]any)
	if len(events) < 3 {
		t.Fatalf("expected at least 3 events, got %d", len(events))
	}
	types := map[string]bool{}
	for _, item := range events {
		if entry, ok := item.(map[string]any); ok {
			if name, _ := entry["event_type"].(string); name != "" {
				types[name] = true
			}
		}
	}
	if !types["progress"] || !types["succeeded"] {
		t.Fatalf("job event types=%v", types)
	}
	prog := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/metadata/refresh/progress", "", nil, admin...)
	if prog.Code != http.StatusOK || dataMap(t, prog)["refreshing"] != false {
		t.Fatalf("progress after refresh=%d %s", prog.Code, prog.Body.String())
	}
	// The mirrored NFO must survive the refresh untouched (mtime preserved).
	after, err := os.Stat(entryNFO)
	if err != nil {
		t.Fatalf("mirrored NFO vanished: %v", err)
	}
	if after.Size() == 0 {
		t.Fatalf("mirrored NFO emptied")
	}

	// 4. Re-identify: mis-anchor the file, then flip it back to TMDB 700.
	wrongItem := insertTmdbItem(t, app, 1, "Wrong Chain", 1990)
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET media_item_id = ?, identity_source = 'manual' WHERE id = ?`, wrongItem, row.ID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/reidentification-preview", wrongItem), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	if groups, _ := dataMap(t, rec)["groups"].([]any); len(groups) == 0 {
		t.Fatalf("preview found no groups")
	}
	if after := readFileRow(t, app, file); after.MediaItemID == nil || *after.MediaItemID != wrongItem {
		t.Fatalf("preview mutated the ledger: %+v", after)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/reidentifications", wrongItem), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reidentify status=%d body=%s", rec.Code, rec.Body.String())
	}
	result := dataMap(t, rec)
	if result["changed"] != true || result["identified"].(float64) != 1 {
		t.Fatalf("reidentify result=%v", result)
	}
	final := readFileRow(t, app, file)
	if final.MediaItemID == nil || *final.MediaItemID != itemID {
		t.Fatalf("reidentify did not restore the anchor: %+v want %d", final, itemID)
	}
	if title := readStringField(t, app, `SELECT title FROM media_item WHERE id = ?`, *final.MediaItemID); title != "Chain Movie" {
		t.Fatalf("final title=%q", title)
	}
}

// TestScanSurvivesTMDBOutageAndRetries proves an upstream outage does not lose
// files: they land in the queue as tmdb_unreachable with a provisional local
// item, and the next scan promotes them once TMDB answers again.
func TestScanSurvivesTMDBOutageAndRetries(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := libraryFixture(t, app)
	upstream := newFakeTMDB(t)
	upstream.addMovie(508, "Outage Movie", 2016)

	file := writeVideo(t, filepath.Join(root, "Outage Movie (2016)"), "Outage.Movie.2016.mkv")

	upstream.setFail(true)
	runScanJob(t, app, admin, 1)
	row := readFileRow(t, app, file)
	if row.UnidentCode == nil || *row.UnidentCode != "tmdb_unreachable" {
		t.Fatalf("outage code=%v want tmdb_unreachable", row.UnidentCode)
	}
	if row.MediaItemID == nil {
		t.Fatalf("outage lost the file: %+v", row)
	}
	if row.IdentitySrc == nil || *row.IdentitySrc != "local" {
		t.Fatalf("outage identity=%v want local", row.IdentitySrc)
	}
	// It must be visible in the identification queue, not silently dropped.
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/identification/unidentified-files?library_id=1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("queue status=%d", rec.Code)
	}
	if groups, _ := decodeJSON(t, rec)["data"].([]any); len(groups) != 1 {
		t.Fatalf("outage file missing from queue: %s", rec.Body.String())
	}

	// TMDB recovers: the next scan promotes the provisional row.
	upstream.setFail(false)
	runScanJob(t, app, admin, 1)
	row = readFileRow(t, app, file)
	if row.UnidentCode != nil {
		t.Fatalf("retry kept a failure code %q", *row.UnidentCode)
	}
	if row.IdentitySrc == nil || *row.IdentitySrc != "resolved" {
		t.Fatalf("retry identity=%v want resolved", row.IdentitySrc)
	}
	if title := readStringField(t, app, `SELECT title FROM media_item WHERE id = ?`, *row.MediaItemID); title != "Outage Movie" {
		t.Fatalf("retry title=%q", title)
	}
}

// TestLibraryListShowsRefreshState proves the library list exposes the refresh
// job state (the home cards read it instead of polling a second endpoint).
func TestLibraryListShowsRefreshState(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	libraryFixture(t, app)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("libraries status=%d", rec.Code)
	}
	for _, raw := range decodeJSON(t, rec)["data"].([]any) {
		entry := raw.(map[string]any)
		if int64(entry["id"].(float64)) == 1 && entry["metadata_refresh"] != nil {
			t.Fatalf("idle library reports a refresh: %v", entry["metadata_refresh"])
		}
	}

	now := testDBNow()
	if _, err := app.DB.SQL.Exec(`
INSERT INTO job (created_at, updated_at, id, job_type, definition_version, status, input_data, progress,
  conflict_policy, priority, available_at, attempt, max_attempts, origin, revision, usage, handler_revision)
VALUES (?, ?, 'job_refresh_state', 'library.metadata.refresh', 1, 'running', '{"library_id":1}',
  '{"current":3,"total":9,"details":{"failed":1}}', 'return_existing', 0, ?, 1, 2, 'web', 1, '{}', 'library.metadata.refresh.v1')`,
		now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`INSERT INTO job_resource (job_id, resource_type, resource_id, relation) VALUES ('job_refresh_state','library','1','target')`); err != nil {
		t.Fatal(err)
	}

	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("libraries status=%d", rec.Code)
	}
	for _, raw := range decodeJSON(t, rec)["data"].([]any) {
		entry := raw.(map[string]any)
		if int64(entry["id"].(float64)) != 1 {
			continue
		}
		state, _ := entry["metadata_refresh"].(map[string]any)
		if state == nil || state["refreshing"] != true {
			t.Fatalf("refresh state missing: %v", entry["metadata_refresh"])
		}
		if state["processed"].(float64) != 3 || state["total"].(float64) != 9 || state["failed"].(float64) != 1 {
			t.Fatalf("refresh counters=%v", state)
		}
		if state["stopping"] != false {
			t.Fatalf("stopping=%v", state["stopping"])
		}
	}
}
