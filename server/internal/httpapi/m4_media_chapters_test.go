package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

func installFakeChapterTools(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	ffprobe := `#!/bin/sh
case "$*" in
  *-show_chapters*)
    printf '%s' '{"chapters":[{"start_time":"1.000000","end_time":"5.000000","tags":{"title":"Chapter 1"}},{"start_time":"6.000000","end_time":"10.000000","tags":{"title":"Chapter 2"}}]}'
    ;;
  *-show_streams*)
    printf '%s' '{"streams":[{"codec_type":"video","codec_name":"h264","pix_fmt":"yuv420p","color_primaries":"bt709","color_transfer":"bt709","color_space":"bt709"}]}'
    ;;
  *)
    printf '%s' '{}'
    ;;
esac
`
	ffmpeg := `#!/bin/sh
for last; do :; done
case "$last" in
  -*) exit 0 ;;
esac
mkdir -p "$(dirname "$last")"
printf '%s' 'fake-jpeg' > "$last"
printf 'pts_time:0.250\n' >&2
exit 0
`
	for name, body := range map[string]string{"ffprobe": ffprobe, "ffmpeg": ffmpeg} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

func waitForChapterImages(t *testing.T, app *App, fileID int64) (string, string) {
	t.Helper()
	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		var chapters, images *string
		if err := app.DB.SQL.QueryRow(`SELECT chapters, chapter_images FROM library_file WHERE id = ?`, fileID).Scan(&chapters, &images); err != nil {
			t.Fatal(err)
		}
		if images != nil && strings.TrimSpace(*images) != "" && strings.TrimSpace(*images) != "null" {
			ch := ""
			if chapters != nil {
				ch = *chapters
			}
			return ch, *images
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for chapter_images on file %d", fileID)
	return "", ""
}

func waitJobStatus(t *testing.T, app *App, jobID, want string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var status string
		if err := app.DB.SQL.QueryRow(`SELECT status FROM job WHERE id = ?`, jobID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status == want {
			return
		}
		if status == "failed" || status == "cancelled" {
			var progress, result string
			_ = app.DB.SQL.QueryRow(`SELECT COALESCE(progress,''), COALESCE(result,'') FROM job WHERE id = ?`, jobID).Scan(&progress, &result)
			t.Fatalf("job %s ended %s progress=%s result=%s", jobID, status, progress, result)
		}
		time.Sleep(20 * time.Millisecond)
	}
	var status, progress, result string
	_ = app.DB.SQL.QueryRow(`SELECT status, COALESCE(progress,''), COALESCE(result,'') FROM job WHERE id = ?`, jobID).Scan(&status, &progress, &result)
	t.Fatalf("job %s status=%s, want %s progress=%s result=%s", jobID, status, want, progress, result)
}

func TestM4ChapterDetailProjectionAndLazyExtraction(t *testing.T) {
	installFakeChapterTools(t)
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	mediaDir := t.TempDir()
	videoPath := writeMediaFile(t, mediaDir, "movie.mkv", []byte("video-bytes"))
	embedded := `[{"start_ms":0,"end_ms":10000,"title":"Opening"},{"start_ms":20000,"end_ms":30000,"title":"Middle"},{"start_ms":600000,"end_ms":650000,"title":"Out of range"}]`
	images := `[{"start_ms":0,"frame_ms":15500,"image":"1/chapters/1/0000000000.jpg"},{"start_ms":20000,"failed":true}]`
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET file_path = ?, size_bytes = ?, container = 'mkv', state = 'in_place',
       duration_seconds = 600, chapters = ?, chapter_images = ? WHERE id = 1`,
		videoPath, len("video-bytes"), embedded, images); err != nil {
		t.Fatal(err)
	}
	assetPath := filepath.Join(app.Cfg.MetadataDir, "images", "1", "chapters", "1", "0000000000.jpg")
	if err := os.MkdirAll(filepath.Dir(assetPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(assetPath, []byte("still-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}

	rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail := dataMap(t, rec)
	if detail["chapters_pending"] != false {
		t.Fatalf("chapters_pending=%v detail=%v", detail["chapters_pending"], detail)
	}
	file := detail["files"].([]any)[0].(map[string]any)
	chapters := file["chapters"].([]any)
	if len(chapters) != 2 {
		t.Fatalf("chapters=%v", chapters)
	}
	first := chapters[0].(map[string]any)
	if first["index"] != float64(0) || first["start_ms"] != float64(0) || first["end_ms"] != float64(20000) ||
		first["frame_ms"] != float64(15500) || first["title"] != "Opening" || first["synthetic"] != false {
		t.Fatalf("first chapter=%v", first)
	}
	imageURL, _ := first["image_url"].(string)
	if !strings.HasPrefix(imageURL, "/images/assets/1/chapters/1/0000000000.jpg?v=") {
		t.Fatalf("image_url=%q", imageURL)
	}
	second := chapters[1].(map[string]any)
	if second["start_ms"] != float64(20000) || second["end_ms"] != float64(30000) ||
		second["title"] != "Middle" || second["image_url"] != nil || second["frame_ms"] != nil {
		t.Fatalf("second chapter=%v", second)
	}

	// Switch off hides chapters entirely and never reports pending.
	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail off status=%d", rec.Code)
	}
	detail = dataMap(t, rec)
	if detail["chapters_pending"] != false {
		t.Fatalf("pending off=%v", detail["chapters_pending"])
	}
	file = detail["files"].([]any)[0].(map[string]any)
	if file["chapters"] != nil {
		t.Fatalf("chapters off=%v", file["chapters"])
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}

	// Synthetic chapters from an empty embedded list.
	var tombstones []map[string]any
	for _, start := range []int64{36000, 141600, 247200, 352800, 458400, 564000} {
		tombstones = append(tombstones, map[string]any{"start_ms": start, "failed": true})
	}
	tombstoneRaw, _ := json.Marshal(tombstones)
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET duration_seconds = 600, chapters = '[]', chapter_images = ? WHERE id = 1`,
		string(tombstoneRaw)); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail synth status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail = dataMap(t, rec)
	if detail["chapters_pending"] != false {
		t.Fatalf("pending synth=%v", detail["chapters_pending"])
	}
	file = detail["files"].([]any)[0].(map[string]any)
	chapters = file["chapters"].([]any)
	if len(chapters) != 6 {
		t.Fatalf("synth chapters=%v", chapters)
	}
	synthFirst := chapters[0].(map[string]any)
	synthLast := chapters[5].(map[string]any)
	if synthFirst["synthetic"] != true || synthFirst["start_ms"] != float64(36000) ||
		synthFirst["end_ms"] != float64(141600) || synthFirst["title"] != nil {
		t.Fatalf("synth first=%v", synthFirst)
	}
	if synthLast["start_ms"] != float64(564000) || synthLast["end_ms"] != float64(600000) {
		t.Fatalf("synth last=%v", synthLast)
	}

	// Lazy trigger: unprobed row gets probed + extracted in the background.
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET chapters = NULL, chapter_images = NULL, duration_seconds = 600 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail lazy status=%d body=%s", rec.Code, rec.Body.String())
	}
	detail = dataMap(t, rec)
	if detail["chapters_pending"] != true {
		t.Fatalf("lazy pending=%v", detail["chapters_pending"])
	}
	if file = detail["files"].([]any)[0].(map[string]any); file["chapters"] != nil {
		t.Fatalf("lazy chapters before probe=%v", file["chapters"])
	}
	rawChapters, rawImages := waitForChapterImages(t, app, 1)
	if !strings.Contains(rawChapters, `"start_ms":1000`) || !strings.Contains(rawChapters, `"Chapter 1"`) {
		t.Fatalf("probed chapters=%s", rawChapters)
	}
	var imageEntries []map[string]any
	if err := json.Unmarshal([]byte(rawImages), &imageEntries); err != nil {
		t.Fatalf("decode chapter_images: %v (%s)", err, rawImages)
	}
	if len(imageEntries) != 2 {
		t.Fatalf("image entries=%v", imageEntries)
	}
	if imageEntries[0]["image"] != "1/chapters/1/0000001000.jpg" || imageEntries[0]["frame_ms"] != float64(1250) {
		t.Fatalf("first image entry=%v", imageEntries[0])
	}
	if imageEntries[1]["image"] != "1/chapters/1/0000006000.jpg" || imageEntries[1]["frame_ms"] != float64(6250) {
		t.Fatalf("second image entry=%v", imageEntries[1])
	}
	for _, rel := range []string{"1/chapters/1/0000001000.jpg", "1/chapters/1/0000006000.jpg"} {
		data, err := os.ReadFile(filepath.Join(app.Cfg.MetadataDir, "images", filepath.FromSlash(rel)))
		if err != nil || string(data) != "fake-jpeg" {
			t.Fatalf("still %s data=%q err=%v", rel, string(data), err)
		}
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail after lazy status=%d", rec.Code)
	}
	detail = dataMap(t, rec)
	if detail["chapters_pending"] != false {
		t.Fatalf("pending after lazy=%v", detail["chapters_pending"])
	}
	file = detail["files"].([]any)[0].(map[string]any)
	chapters = file["chapters"].([]any)
	if len(chapters) != 2 {
		t.Fatalf("chapters after lazy=%v", chapters)
	}
	ch0 := chapters[0].(map[string]any)
	if ch0["title"] != "Chapter 1" || ch0["start_ms"] != float64(1000) || ch0["end_ms"] != float64(6000) ||
		ch0["frame_ms"] != float64(1250) || ch0["synthetic"] != false {
		t.Fatalf("chapter after lazy=%v", ch0)
	}
	if u, _ := ch0["image_url"].(string); !strings.Contains(u, "/images/assets/1/chapters/1/0000001000.jpg?v=") {
		t.Fatalf("chapter image_url=%q", u)
	}

	// Item job route with force=true re-runs extraction (ignores tombstones).
	if _, err := app.DB.SQL.Exec(`
UPDATE library_file SET chapter_images = '[{"start_ms":1000,"failed":true},{"start_ms":6000,"failed":true}]' WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("item chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	itemJobID := dataMap(t, rec)["job_id"].(string)
	waitJobStatus(t, app, itemJobID, "succeeded")
	_, rawImages = waitForChapterImages(t, app, 1)
	if strings.Contains(rawImages, `"failed":true`) || !strings.Contains(rawImages, `0000001000.jpg`) {
		t.Fatalf("forced item images=%s", rawImages)
	}

	// Library job route also runs extraction end to end.
	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET chapters = NULL, chapter_images = NULL WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/chapter-images?force=true", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("library chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	libJobID := dataMap(t, rec)["job_id"].(string)
	waitJobStatus(t, app, libJobID, "succeeded")
	rawChapters, rawImages = waitForChapterImages(t, app, 1)
	if !strings.Contains(rawChapters, `"start_ms":1000`) || !strings.Contains(rawImages, `0000006000.jpg`) {
		t.Fatalf("library job result chapters=%s images=%s", rawChapters, rawImages)
	}
}

func TestM4ChapterJobsRoutesProjectionAndSwitch(t *testing.T) {
	app := newAcceptanceTestApp(t)
	app.Dispatcher.Close(context.Background())
	app.Dispatcher = nil
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	var libName, libKind, rootsRaw string
	if err := app.DB.SQL.QueryRow(`SELECT name, kind, root_paths FROM library WHERE id = 1`).Scan(&libName, &libKind, &rootsRaw); err != nil {
		t.Fatal(err)
	}
	var roots []string
	_ = json.Unmarshal([]byte(rootsRaw), &roots)

	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/chapter-images", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member library chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("disabled library chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.chaptersDisabled" {
		t.Fatalf("disabled key=%q", key)
	}
	if params, _ := decodeJSON(t, rec)["params"].(map[string]any); params["name"] != libName {
		t.Fatalf("disabled params=%v", params)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/chapter-images?force=maybe", "", nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid force status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/999/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing library chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.configMissing" {
		t.Fatalf("missing library key=%q", key)
	}

	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start library chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	started := dataMap(t, rec)
	libJobID, _ := started["job_id"].(string)
	if started["started"] != true || started["created"] != true || libJobID == "" {
		t.Fatalf("started=%v", started)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("dedupe library chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	dup := dataMap(t, rec)
	if dup["created"] != false || dup["job_id"] != libJobID {
		t.Fatalf("dedupe=%v want job_id=%s", dup, libJobID)
	}
	var jobType, inputRaw, progressRaw, handlerRev, dedupeKey, status, relation string
	var maxAttempts, priority int
	if err := app.DB.SQL.QueryRow(`
SELECT j.job_type, j.input_data, j.progress, j.handler_revision, j.dedupe_key, j.status,
       j.max_attempts, j.priority, r.relation
FROM job j JOIN job_resource r ON r.job_id = j.id WHERE j.id = ?`, libJobID).Scan(
		&jobType, &inputRaw, &progressRaw, &handlerRev, &dedupeKey, &status,
		&maxAttempts, &priority, &relation); err != nil {
		t.Fatal(err)
	}
	if jobType != "library.chapter_images" || handlerRev != "library.chapter_images.v1" ||
		dedupeKey != "library.chapter_images:1" || status != "queued" || maxAttempts != 2 ||
		priority != -10 || relation != "context" {
		t.Fatalf("library job row type=%s rev=%s dedupe=%s status=%s attempts=%d priority=%d relation=%s",
			jobType, handlerRev, dedupeKey, status, maxAttempts, priority, relation)
	}
	if !strings.Contains(inputRaw, `"force":false`) || !strings.Contains(progressRaw, `"library.chapters.waiting"`) {
		t.Fatalf("library job input=%s progress=%s", inputRaw, progressRaw)
	}

	// chapter_job projection on detail and list.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libView := dataMap(t, rec)
	jobView, _ := libView["chapter_job"].(map[string]any)
	if jobView == nil || jobView["job_id"] != libJobID || jobView["status"] != "queued" ||
		jobView["processed"] != float64(0) || jobView["total"] != float64(0) ||
		jobView["failed"] != float64(0) || jobView["percent"] != nil || jobView["stopping"] != false {
		t.Fatalf("chapter_job queued=%v", jobView)
	}
	if _, err := app.DB.SQL.Exec(`
UPDATE job SET status = 'running', cancel_requested_at = '2026-01-01 00:00:00.000000',
  progress = '{"mode":"determinate","phase":"extracting","current":3,"total":5,"percent":60.0,"details":{"failed":1}}'
WHERE id = ?`, libJobID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("list libraries status=%d body=%s", rec.Code, rec.Body.String())
	}
	var listView map[string]any
	for _, item := range decodeJSON(t, rec)["data"].([]any) {
		m := item.(map[string]any)
		if m["id"] == float64(1) {
			listView = m
		}
	}
	jobView, _ = listView["chapter_job"].(map[string]any)
	if jobView == nil || jobView["job_id"] != libJobID || jobView["status"] != "running" ||
		jobView["processed"] != float64(3) || jobView["total"] != float64(5) ||
		jobView["failed"] != float64(1) || jobView["percent"] != float64(60) || jobView["stopping"] != true {
		t.Fatalf("chapter_job running=%v", jobView)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE job SET status = 'blocked', cancel_requested_at = NULL WHERE id = ?`, libJobID); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1", "", nil, admin...)
	jobView, _ = dataMap(t, rec)["chapter_job"].(map[string]any)
	if jobView == nil || jobView["status"] != "blocked" || jobView["stopping"] != false {
		t.Fatalf("chapter_job blocked=%v", jobView)
	}

	// Item chapter route validation and dedupe.
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/1/chapter-images", "", nil, member...)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("member item chapter job status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/999/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing item chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemRemoved" {
		t.Fatalf("missing item key=%q", key)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/2/items/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("item not in library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.itemHasNoFiles" {
		t.Fatalf("item not in library key=%q", key)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 0 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("disabled item chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.library.chaptersDisabled" {
		t.Fatalf("disabled item key=%q", key)
	}
	if _, err := app.DB.SQL.Exec(`UPDATE library SET extract_chapter_images = 1 WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("start item chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	itemStarted := dataMap(t, rec)
	itemJobID, _ := itemStarted["job_id"].(string)
	if itemStarted["created"] != true || itemJobID == "" {
		t.Fatalf("item started=%v", itemStarted)
	}
	rec = doRequest(t, app, http.MethodPost, "/api/v1/libraries/1/items/1/chapter-images", "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("dedupe item chapter job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dup := dataMap(t, rec); dup["created"] != false || dup["job_id"] != itemJobID {
		t.Fatalf("item dedupe=%v", dup)
	}
	var itemTitle string
	_ = app.DB.SQL.QueryRow(`SELECT title FROM media_item WHERE id = 1`).Scan(&itemTitle)
	var resType, resID string
	if err := app.DB.SQL.QueryRow(`
SELECT j.job_type, j.input_data, j.progress, j.priority, j.handler_revision,
       j.max_attempts, r.resource_type, r.resource_id, r.relation
FROM job j JOIN job_resource r ON r.job_id = j.id WHERE j.id = ?`, itemJobID).Scan(
		&jobType, &inputRaw, &progressRaw, &priority, &handlerRev, &maxAttempts,
		&resType, &resID, &relation); err != nil {
		t.Fatal(err)
	}
	if jobType != "media.chapter_images" || handlerRev != "media.chapter_images.v1" ||
		priority != 0 || maxAttempts != 2 || resType != "media_item" || resID != "1" || relation != "target" {
		t.Fatalf("item job row type=%s rev=%s priority=%d attempts=%d resource=%s:%s/%s",
			jobType, handlerRev, priority, maxAttempts, resType, resID, relation)
	}
	if !strings.Contains(inputRaw, `"force":true`) || !strings.Contains(progressRaw, `"library.chapters.waitingRegenerate"`) ||
		!strings.Contains(progressRaw, itemTitle) {
		t.Fatalf("item job input=%s progress=%s title=%q", inputRaw, progressRaw, itemTitle)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/1/items/1", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("detail with active item job status=%d body=%s", rec.Code, rec.Body.String())
	}
	if pending := dataMap(t, rec)["chapters_pending"]; pending != true {
		t.Fatalf("active item job pending=%v", pending)
	}

	// Switching the library off cancels the library job but leaves item jobs alone.
	putBody, _ := json.Marshal(map[string]any{
		"name": libName, "kind": libKind, "root_paths": roots, "extract_chapter_images": false,
	})
	rec = doRequest(t, app, http.MethodPut, "/api/v1/libraries/1", string(putBody), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update off status=%d body=%s", rec.Code, rec.Body.String())
	}
	var cancelledStatus, cancelledProgress string
	if err := app.DB.SQL.QueryRow(`SELECT status, progress FROM job WHERE id = ?`, libJobID).Scan(&cancelledStatus, &cancelledProgress); err != nil {
		t.Fatal(err)
	}
	if cancelledStatus != "cancelled" || !strings.Contains(cancelledProgress, `"library.chapters.cancelledDisabled"`) ||
		!strings.Contains(cancelledProgress, libName) {
		t.Fatalf("cancelled library job status=%s progress=%s", cancelledStatus, cancelledProgress)
	}
	if err := app.DB.SQL.QueryRow(`SELECT status FROM job WHERE id = ?`, itemJobID).Scan(&status); err != nil || status != "queued" {
		t.Fatalf("item job after switch off status=%s err=%v", status, err)
	}
	disabledResult, err := app.Library.RunLibraryChapterImagesJob(context.Background(), nil, 1, false)
	if err != nil {
		t.Fatalf("disabled job run err=%v", err)
	}
	if disabledResult["message_key"] != "library.chapters.disabled" || disabledResult["processed"] != 0 {
		t.Fatalf("disabled result=%v", disabledResult)
	}

	// Switching back on queues a fresh fill-in job.
	putBody, _ = json.Marshal(map[string]any{
		"name": libName, "kind": libKind, "root_paths": roots, "extract_chapter_images": true,
	})
	rec = doRequest(t, app, http.MethodPut, "/api/v1/libraries/1", string(putBody), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update on status=%d body=%s", rec.Code, rec.Body.String())
	}
	var jobCount int
	if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM job WHERE job_type = 'library.chapter_images'`).Scan(&jobCount); err != nil || jobCount != 2 {
		t.Fatalf("library chapter job count=%d err=%v", jobCount, err)
	}
	var newJobID, newStatus, newProgress string
	if err := app.DB.SQL.QueryRow(`
SELECT id, status, progress FROM job WHERE job_type = 'library.chapter_images'
ORDER BY created_at DESC, id DESC LIMIT 1`).Scan(&newJobID, &newStatus, &newProgress); err != nil {
		t.Fatal(err)
	}
	if newJobID == libJobID || newStatus != "queued" || !strings.Contains(newProgress, `"library.chapters.waiting"`) {
		t.Fatalf("re-enabled job id=%s status=%s progress=%s", newJobID, newStatus, newProgress)
	}

	// Missing library/item job failures carry stable codes and keys.
	_, err = app.Library.RunLibraryChapterImagesJob(context.Background(), nil, 999, false)
	ce, ok := err.(*jobs.ControlError)
	if !ok || ce.Code != "LIBRARY_NOT_FOUND" || ce.MessageKey != "library.chapters.libraryMissing" {
		t.Fatalf("missing library run err=%#v", err)
	}
	_, err = app.Library.RunItemChapterImagesJob(context.Background(), nil, 999, true)
	ce, ok = err.(*jobs.ControlError)
	if !ok || ce.Code != "MEDIA_ITEM_NOT_FOUND" || ce.MessageKey != "library.chapters.itemMissing" {
		t.Fatalf("missing item run err=%#v", err)
	}
}
