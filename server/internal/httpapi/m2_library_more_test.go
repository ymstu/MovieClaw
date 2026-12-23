package httpapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

func testDBNow() string {
	return time.Now().UTC().Format("2006-01-02 15:04:05.000000")
}

func insertTmdbItem(t *testing.T, app *App, libraryID int64, title string, year int) int64 {
	t.Helper()
	now := testDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO media_item (created_at, updated_at, kind, tmdb_id, title, original_title, year, aliases, status, scrape_library_id, source, external_id)
VALUES (?, ?, 'movie', ?, ?, ?, ?, '[]', 'Released', ?, 'tmdb', ?)`, now, now, 900000+time.Now().UnixNano()%100000, title, title, year, libraryID, fmt.Sprintf("test-%d", time.Now().UnixNano()))
	if err != nil {
		t.Fatalf("insert media_item: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func insertLibraryFile(t *testing.T, app *App, libraryID int64, mediaItemID *int64, filePath string, size int64, container string, videoCodec *string) int64 {
	t.Helper()
	now := testDBNow()
	var codec any
	if videoCodec != nil {
		codec = *videoCodec
	}
	var mid any
	if mediaItemID != nil {
		mid = *mediaItemID
	}
	res, err := app.DB.SQL.Exec(`INSERT INTO library_file (created_at, updated_at, library_id, media_item_id, season_number, episode_number, file_path, size_bytes, container, video_codec, source, state, local_bytes, external_subtitles)
VALUES (?, ?, ?, ?, 0, 0, ?, ?, ?, ?, 'scanned', 'in_place', 1, '[]')`, now, now, libraryID, mid, filePath, size, container, codec)
	if err != nil {
		t.Fatalf("insert library_file: %v", err)
	}
	id, _ := res.LastInsertId()
	return id
}

func TestOrganizePreviewAndExecute(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	srcDir := filepath.Join(root, "Some.Movie.2020.1080p")
	if err := os.MkdirAll(srcDir, 0o755); err != nil {
		t.Fatal(err)
	}
	src := writeMediaFile(t, srcDir, "Some.Movie.2020.1080p.mkv", []byte("movie"))
	if err := os.WriteFile(filepath.Join(srcDir, "Some.Movie.2020.1080p.en.srt"), []byte("sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = 1", fmt.Sprintf(`[%q]`, root)); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec("UPDATE library_file SET file_path = ?, size_bytes = ? WHERE id = 1", src, 5); err != nil {
		t.Fatal(err)
	}

	if rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/file-organization-preview", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/file-organization-preview", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview status=%d body=%s", rec.Code, rec.Body.String())
	}
	plan := dataMap(t, rec)
	renames := plan["renames"].([]any)
	if len(renames) != 1 {
		t.Fatalf("plan=%v", plan)
	}
	rename := renames[0].(map[string]any)
	target := rename["target_path"].(string)
	if !strings.HasSuffix(target, "某电影 (2020).mkv") || !strings.HasPrefix(target, root) {
		t.Fatalf("target=%q", target)
	}
	sidecars := rename["sidecars"].([]any)
	if len(sidecars) != 1 {
		t.Fatalf("sidecars=%v", rename["sidecars"])
	}

	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/file-organizations", `{}`, nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("organize start status=%d body=%s", rec.Code, rec.Body.String())
	}
	start := dataMap(t, rec)
	if start["started"] != true || start["job_id"] == "" {
		t.Fatalf("start=%v", start)
	}
	job := waitJobDone(t, app, start["job_id"].(string))
	if job.Status != jobs.Succeeded {
		t.Fatalf("organize job=%+v", job)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("target not moved: %v", err)
	}
	if _, err := os.Stat(src); !os.IsNotExist(err) {
		t.Fatalf("source still exists: %v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(target), "某电影 (2020).en.srt")); err != nil {
		t.Fatalf("sidecar not renamed: %v", err)
	}
	var rowPath string
	if err := app.DB.SQL.QueryRow("SELECT file_path FROM library_file WHERE id = 1").Scan(&rowPath); err != nil || rowPath != target {
		t.Fatalf("ledger path=%q err=%v", rowPath, err)
	}
	// Second preview is idempotent.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/file-organization-preview", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("preview2 status=%d body=%s", rec.Code, rec.Body.String())
	}
	plan2 := dataMap(t, rec)
	if len(plan2["renames"].([]any)) != 0 || plan2["already_ok"].(float64) != 1 {
		t.Fatalf("plan2=%v", plan2)
	}

	// Local video library cannot be organized.
	videoRoot := t.TempDir()
	writeMediaFile(t, videoRoot, "clip.mp4", []byte("clip"))
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries", fmt.Sprintf(`{"name":"Home Clips","kind":"video","root_paths":[%q]}`, videoRoot), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create video lib status=%d body=%s", rec.Code, rec.Body.String())
	}
	videoID := int64(dataMap(t, rec)["id"].(float64))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if app.Library.ActiveScanJobID(context.Background(), videoID) == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/file-organization-preview", videoID), "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("local organize status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.localOrganizeUnsupported" {
		t.Fatalf("local organize key=%q body=%s", key, rec.Body.String())
	}
}

func TestLibraryDeleteItemAndFile(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = 1", fmt.Sprintf(`[%q]`, root)); err != nil {
		t.Fatal(err)
	}
	itemID := insertTmdbItem(t, app, 1, "Delete Me", 2021)
	dirA := filepath.Join(root, "Delete Me (2021)")
	dirB := filepath.Join(root, "Delete Me (2021) - copy")
	if err := os.MkdirAll(dirA, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dirB, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := writeMediaFile(t, dirA, "Delete Me (2021).mkv", []byte("0123456789"))
	if err := os.WriteFile(filepath.Join(dirA, "Delete Me (2021).srt"), []byte("s"), 0o644); err != nil {
		t.Fatal(err)
	}
	f2 := writeMediaFile(t, dirB, "Delete Me (2021) copy.mkv", []byte("abcde"))
	file1 := insertLibraryFile(t, app, 1, &itemID, f1, 10, "mkv", strPtr("h264"))
	file2 := insertLibraryFile(t, app, 1, &itemID, f2, 5, "mkv", strPtr("h264"))

	if rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/1/items/%d", itemID), "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/1/items/%d?dry_run=true", itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("dry delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	dry := dataMap(t, rec)
	if dry["dry_run"] != true || dry["rows_deleted"].(float64) != 2 || dry["freed_bytes"].(float64) != 15 {
		t.Fatalf("dry=%v", dry)
	}
	if _, err := os.Stat(f1); err != nil {
		t.Fatalf("dry run removed file: %v", err)
	}
	// Delete one of two files.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/1/items/%d/files/%d", itemID, file2), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("single file delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(f2); !os.IsNotExist(err) {
		t.Fatalf("f2 still exists: %v", err)
	}
	var count int
	_ = app.DB.SQL.QueryRow("SELECT COUNT(*) FROM library_file WHERE media_item_id = ?", itemID).Scan(&count)
	if count != 1 {
		t.Fatalf("remaining rows=%d", count)
	}
	// Deleting the last file upgrades to whole-item delete and removes entry dir + sidecar.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/1/items/%d/files/%d", itemID, file1), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("last file delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(dirA); !os.IsNotExist(err) {
		t.Fatalf("entry dir still exists: %v", err)
	}
	_ = app.DB.SQL.QueryRow("SELECT COUNT(*) FROM library_file WHERE media_item_id = ?", itemID).Scan(&count)
	if count != 0 {
		t.Fatalf("remaining rows=%d", count)
	}
	// Missing file id -> 404.
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/1/items/%d/files/999999", itemID), "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing file status=%d body=%s", rec.Code, rec.Body.String())
	}
}

func TestLibraryRecycleListRestorePurge(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = 1", fmt.Sprintf(`[%q]`, root)); err != nil {
		t.Fatal(err)
	}
	itemID := insertTmdbItem(t, app, 1, "Trashed Movie", 2019)
	trashDir := filepath.Join(root, ".movieclaw-trash")
	if err := os.MkdirAll(trashDir, 0o755); err != nil {
		t.Fatal(err)
	}
	trashPath := filepath.Join(trashDir, "Trashed Movie (2019).mkv")
	if err := os.WriteFile(trashPath, []byte("trashbytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	origPath := filepath.Join(root, "Trashed Movie (2019)", "Trashed Movie (2019).mkv")
	fileID := insertLibraryFile(t, app, 1, &itemID, trashPath, 10, "mkv", strPtr("h264"))
	now := testDBNow()
	purge := time.Now().UTC().Add(7 * 24 * time.Hour).Format("2006-01-02 15:04:05.000000")
	ctxJSON := `{"reason":"delete","trigger":{"label":"user"},"note":"manual"}`
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET file_path=?, state='trashed', trashed_at=?, trash_original_path=?, purge_after=?, trash_context=? WHERE id=?`, trashPath, now, origPath, purge, ctxJSON, fileID); err != nil {
		t.Fatal(err)
	}

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/trashed-files", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member trash list status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/trashed-files?q=Trashed&library_id=1&reason=delete", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("trash list status=%d body=%s", rec.Code, rec.Body.String())
	}
	list := dataMap(t, rec)
	if list["total_files"].(float64) != 1 || list["total_items"].(float64) != 1 || list["total_bytes"].(float64) != 10 {
		t.Fatalf("list=%v", list)
	}
	items := list["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items=%v", items)
	}
	group := items[0].(map[string]any)
	if group["file_count"].(float64) != 1 || group["media_item"].(map[string]any)["title"] != "Trashed Movie" {
		t.Fatalf("group=%v", group)
	}
	if len(list["by_library"].([]any)) != 1 || len(list["by_reason"].([]any)) != 1 {
		t.Fatalf("facets=%v", list)
	}

	// Batch restore validation.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/trashed-files/restore", `{"ids":[]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("empty restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.recycle.idsRequired" {
		t.Fatalf("empty restore key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/trashed-files/purge", `{"ids":[1],"filter":{"reason":"delete"}}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("purge conflict status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.recycle.selectionConflict" {
		t.Fatalf("purge conflict key=%q", key)
	}
	// Restore single file.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/files/%d/restore", itemID, fileID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("restore status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(origPath); err != nil {
		t.Fatalf("restored file missing: %v", err)
	}
	var state, path string
	_ = app.DB.SQL.QueryRow("SELECT state, file_path FROM library_file WHERE id=?", fileID).Scan(&state, &path)
	if state != "in_place" || path != origPath {
		t.Fatalf("state=%q path=%q", state, path)
	}
	// Restoring again -> 400 restoreNotNeeded.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/1/items/%d/files/%d/restore", itemID, fileID), "", nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("restore again status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Trash again, then batch purge by filter.
	if err := os.Rename(origPath, trashPath); err != nil {
		t.Fatal(err)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET file_path=?, state='trashed', trashed_at=?, trash_original_path=?, purge_after=?, trash_context=? WHERE id=?`, trashPath, now, origPath, purge, ctxJSON, fileID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/trashed-files/purge", `{"filter":{"reason":"delete"}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("purge filter status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["done"].(float64) != 1 {
		t.Fatalf("purge data=%s", rec.Body.String())
	}
	if _, err := os.Stat(trashPath); !os.IsNotExist(err) {
		t.Fatalf("trash file still exists: %v", err)
	}
	var n int
	_ = app.DB.SQL.QueryRow("SELECT COUNT(*) FROM library_file WHERE id=?", fileID).Scan(&n)
	if n != 0 {
		t.Fatalf("ledger row still exists")
	}
}

func strPtr(s string) *string { return &s }

func TestStrmPendingAndProbe(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	if _, err := app.DB.SQL.Exec("UPDATE library SET root_paths = ? WHERE id = 1", fmt.Sprintf(`[%q]`, root)); err != nil {
		t.Fatal(err)
	}
	itemID := insertTmdbItem(t, app, 1, "Cloud Movie", 2022)
	strmPath := filepath.Join(root, "Cloud Movie (2022)", "Cloud Movie (2022).strm")
	if err := os.MkdirAll(filepath.Dir(strmPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(strmPath, []byte("https://cdn.example.com/video/cloud-movie.mkv?sign=abc\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	strmID := insertLibraryFile(t, app, 1, &itemID, strmPath, 64, "strm", nil)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/library-strm/pending", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member pending status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/library-strm/pending?library_id=1&media_item_id="+fmt.Sprint(itemID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("pending status=%d body=%s", rec.Code, rec.Body.String())
	}
	pending := dataMap(t, rec)
	if pending["total"].(float64) != 1 || pending["next_cursor"] != nil {
		t.Fatalf("pending=%v", pending)
	}
	items := pending["items"].([]any)
	if len(items) != 1 {
		t.Fatalf("items=%v", items)
	}
	it := items[0].(map[string]any)
	if int64(it["file_id"].(float64)) != strmID || it["container"] != "mkv" {
		t.Fatalf("item=%v", it)
	}
	// Exclude container filter.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/library-strm/pending?exclude_containers=mkv", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("pending exclude status=%d", rec.Code)
	}
	if items := dataMap(t, rec)["items"].([]any); len(items) != 0 {
		t.Fatalf("excluded items=%v", items)
	}

	// Install fake ffprobe.
	binDir := t.TempDir()
	script := `#!/bin/sh
echo '{"streams":[{"codec_type":"video","codec_name":"h264","width":1920,"height":1080,"avg_frame_rate":"24000/1001","pix_fmt":"yuv420p","color_primaries":"bt709","color_space":"bt709","color_transfer":"bt709","disposition":{"default":1}},{"codec_type":"audio","codec_name":"aac","channels":2,"channel_layout":"stereo","disposition":{"default":1},"tags":{"language":"eng","title":"English"}}],"format":{"format_name":"matroska,webm","duration":"5400.123","bit_rate":"8000000"},"chapters":[]}'
`
	probePath := filepath.Join(binDir, "ffprobe")
	if err := os.WriteFile(probePath, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-strm/files/%d/probe", strmID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	res := dataMap(t, rec)
	if res["status"] != "probed" || res["video_codec"] != "h264" || res["resolution"] != "1080p" || res["container"] != "mkv" {
		t.Fatalf("probe result=%v", res)
	}
	if res["next_retry_at"] != nil || res["error"] != nil {
		t.Fatalf("probe unexpected error fields=%v", res)
	}
	var codec, container string
	var duration int
	var frameRate float64
	var audioRaw string
	if err := app.DB.SQL.QueryRow("SELECT video_codec, container, duration_seconds, frame_rate, audio_streams FROM library_file WHERE id=?", strmID).Scan(&codec, &container, &duration, &frameRate, &audioRaw); err != nil {
		t.Fatal(err)
	}
	if codec != "h264" || container != "mkv" || duration != 5400 || frameRate < 23.97 || frameRate > 23.98 {
		t.Fatalf("stored codec=%q container=%q duration=%d fps=%v", codec, container, duration, frameRate)
	}
	var audio []map[string]any
	if err := json.Unmarshal([]byte(audioRaw), &audio); err != nil || len(audio) != 1 || audio[0]["codec"] != "aac" {
		t.Fatalf("audio=%s err=%v", audioRaw, err)
	}
	// Ready when already probed.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-strm/files/%d/probe", strmID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "ready" {
		t.Fatalf("ready probe status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Failing remote probe: ffprobe exits non-zero.
	failScript := `#!/bin/sh
echo "boom" >&2
exit 1
`
	if err := os.WriteFile(probePath, []byte(failScript), 0o755); err != nil {
		t.Fatal(err)
	}
	failStrm := filepath.Join(root, "Fail", "Fail.strm")
	if err := os.MkdirAll(filepath.Dir(failStrm), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(failStrm, []byte("https://cdn.example.com/video/fail.mp4\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	failID := insertLibraryFile(t, app, 1, &itemID, failStrm, 20, "strm", nil)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-strm/files/%d/probe", failID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("fail probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	fres := dataMap(t, rec)
	if fres["status"] != "failed" || fres["error"] == nil || fres["next_retry_at"] == nil {
		t.Fatalf("fail result=%v", fres)
	}
	// Respect backoff -> backoff status, and pending hides it.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-strm/files/%d/probe?respect_backoff=true", failID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "backoff" {
		t.Fatalf("backoff status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/library-strm/pending", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("pending2 status=%d", rec.Code)
	}
	if items := dataMap(t, rec)["items"].([]any); len(items) != 0 {
		t.Fatalf("backoff item should be hidden: %v", items)
	}
	// respect_backoff=false retries and escalates failures/backoff.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-strm/files/%d/probe?respect_backoff=false", failID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "failed" {
		t.Fatalf("retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	var failures int
	var nextRetry string
	_ = app.DB.SQL.QueryRow("SELECT failures, next_retry_at FROM strm_probe_state WHERE file_id=?", failID).Scan(&failures, &nextRetry)
	if failures != 2 {
		t.Fatalf("failures=%d", failures)
	}
	nt, err := settings.ParseDBTime(nextRetry)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Until(nt); d < 5*time.Hour || d > 7*time.Hour {
		t.Fatalf("backoff duration=%v", d)
	}

	// Non-strm file -> not_strm; missing -> 404.
	plain := writeMediaFile(t, root, "plain.mkv", []byte("x"))
	plainID := insertLibraryFile(t, app, 1, &itemID, plain, 1, "mkv", nil)
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-strm/files/%d/probe", plainID), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["status"] != "not_strm" {
		t.Fatalf("not_strm status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/library-strm/files/999999/probe", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing probe status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.fileIdMissing" {
		t.Fatalf("missing probe key=%q", key)
	}
}
