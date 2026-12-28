package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
)

func multipartUpload(t *testing.T, app *App, target, field, filename string, data []byte, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	fw, err := mw.CreateFormFile(field, filename)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, target, &buf)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	app.Router.ServeHTTP(rec, req)
	return rec
}

func testJPEG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(x % 256), G: uint8(y % 256), B: 128, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func waitJobDone(t *testing.T, app *App, jobID string) *jobs.Job {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		j, err := app.Jobs.Get(context.Background(), jobID)
		if err != nil {
			t.Fatal(err)
		}
		if j != nil && j.Status.Terminal() {
			return j
		}
		time.Sleep(20 * time.Millisecond)
	}
	j, _ := app.Jobs.Get(context.Background(), jobID)
	t.Fatalf("job %s did not finish: %+v", jobID, j)
	return nil
}

func TestLibraryWriteCRUDAndAuth(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	root2 := t.TempDir()

	createBody := fmt.Sprintf(`{"name":"New Movies","kind":"movie","root_paths":[%q],"access_mode":"everyone","auto_clear_missing":true}`, root)
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", createBody, nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member create status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", `{"name":"x"}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("missing kind status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", `{"name":"x","kind":"movie","root_paths":["relative/path"]}`, nil, admin...); rec.Code != http.StatusBadRequest {
		t.Fatalf("relative root status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", createBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	view := dataMap(t, rec)
	id := int64(view["id"].(float64))
	if view["name"] != "New Movies" || view["kind"] != "movie" || view["source"] != "tmdb" {
		t.Fatalf("view=%v", view)
	}
	if view["auto_clear_missing"] != true || view["access_mode"] != "everyone" {
		t.Fatalf("view flags=%v", view)
	}
	// Builtin favorites collection is created.
	var builtin string
	if err := app.DB.SQL.QueryRow("SELECT builtin FROM collection WHERE library_id = ?", id).Scan(&builtin); err != nil || builtin != fmt.Sprintf("favorites:%d", id) {
		t.Fatalf("builtin collection=%q err=%v", builtin, err)
	}

	dupBody := fmt.Sprintf(`{"name":"New Movies","kind":"movie","root_paths":[%q]}`, root2)
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", dupBody, nil, admin...); rec.Code != http.StatusConflict {
		t.Fatalf("dup name status=%d body=%s", rec.Code, rec.Body.String())
	}
	overlapBody := fmt.Sprintf(`{"name":"Overlap","kind":"movie","root_paths":[%q]}`, filepath.Join(root, "sub"))
	if rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", overlapBody, nil, admin...); rec.Code != http.StatusBadRequest {
		t.Fatalf("overlap status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Wait for the automatic scan to finish so subsequent mutations are not busy.
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if app.Library.ActiveScanJobID(context.Background(), id) == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Update name and roots; root change triggers a rescan.
	updBody := fmt.Sprintf(`{"name":"Renamed Movies","kind":"video","root_paths":[%q]}`, root2)
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/libraries/%d", id), updBody, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update status=%d body=%s", rec.Code, rec.Body.String())
	}
	upd := dataMap(t, rec)
	if upd["name"] != "Renamed Movies" || upd["kind"] != "movie" {
		t.Fatalf("update view=%v", upd)
	}
	if roots, _ := upd["root_paths"].([]any); len(roots) != 1 || roots[0] != root2 {
		t.Fatalf("roots=%v", upd["root_paths"])
	}
	body := decodeJSON(t, rec)
	if body["message"] != "已更新，正在按新的根路径重新扫描" {
		t.Fatalf("message=%v", body["message"])
	}

	// Reorder must include all libraries exactly once.
	var allIDs []int64
	rows, _ := app.DB.SQL.Query("SELECT id FROM library ORDER BY sort_order, id")
	for rows.Next() {
		var lid int64
		_ = rows.Scan(&lid)
		allIDs = append(allIDs, lid)
	}
	_ = rows.Close()
	order := make([]string, 0, len(allIDs))
	for i := len(allIDs) - 1; i >= 0; i-- {
		order = append(order, fmt.Sprintf("%d", allIDs[i]))
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/libraries/display-order", `{"ordered_ids":[`+strings.Join(order, ",")+`]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("reorder status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/libraries/display-order", `{"ordered_ids":[`+strings.Join(order[1:], ",")+`]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("partial reorder status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/default-selection", id), "", nil, admin...)
	if rec.Code != http.StatusOK || dataMap(t, rec)["is_default"] != true {
		t.Fatalf("set default status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Cover upload, get, conditional get, clear, missing.
	img := testJPEG(t, 200, 100)
	rec = multipartUpload(t, app, fmt.Sprintf("/api/v1/libraries/%d/cover", id), "file", "cover.jpg", img, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cover upload status=%d body=%s", rec.Code, rec.Body.String())
	}
	cov := dataMap(t, rec)
	if cov["bytes"].(float64) <= 0 || cov["version"] == "" {
		t.Fatalf("cover data=%v", cov)
	}
	if rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/cover", id), "", nil, member...); rec.Code != http.StatusOK {
		t.Fatalf("cover get status=%d body=%s", rec.Code, rec.Body.String())
	} else if ct := rec.Header().Get("Content-Type"); ct != "image/jpeg" {
		t.Fatalf("cover content-type=%q", ct)
	}
	if rec := multipartUpload(t, app, fmt.Sprintf("/api/v1/libraries/%d/cover", id), "file", "empty.jpg", nil, admin...); rec.Code != http.StatusBadRequest {
		t.Fatalf("empty cover status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/%d/cover", id), "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("cover clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/%d/cover", id), "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("cover clear again status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d/cover", id), "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("cover get missing status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Routing options and source providers.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/routing-options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("routing options status=%d", rec.Code)
	}
	opts := dataMap(t, rec)
	if len(opts["movie_genres"].([]any)) != 19 || len(opts["tv_genres"].([]any)) != 16 || len(opts["region_presets"].([]any)) != 6 {
		t.Fatalf("routing opts lengths=%v", opts)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/libraries/routing-options", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member routing status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/libraries/source-providers", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("source providers status=%d", rec.Code)
	}

	// Wait for rescan job then delete.
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if app.Library.ActiveScanJobID(context.Background(), id) == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec = doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/%d", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d", id), "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("deleted get status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/%d", id), "", nil, admin...); rec.Code != http.StatusNotFound {
		t.Fatalf("delete missing status=%d", rec.Code)
	}
}

func TestLibraryScanStartStopAndIngest(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	root := t.TempDir()
	movieDir := filepath.Join(root, "The Matrix (1999)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, movieDir, "The Matrix (1999) 1080p.mkv", []byte("fake movie bytes"))
	tvDir := filepath.Join(root, "Show")
	if err := os.MkdirAll(filepath.Join(tvDir, "Season 01"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeMediaFile(t, filepath.Join(tvDir, "Season 01"), "Show S01E01.mkv", []byte("ep1"))
	// Create a movie library and wait for automatic scan.
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", fmt.Sprintf(`{"name":"Scan Shows","kind":"tv","root_paths":[%q],"auto_clear_missing":true}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), id) != "" {
		time.Sleep(20 * time.Millisecond)
	}
	var files int
	if err := app.DB.SQL.QueryRow("SELECT COUNT(*) FROM library_file WHERE library_id = ? AND state='in_place'", id).Scan(&files); err != nil {
		t.Fatal(err)
	}
	if files != 2 {
		t.Fatalf("scanned files=%d", files)
	}
	var title string
	if err := app.DB.SQL.QueryRow(`SELECT i.title FROM media_item i JOIN library_file lf ON lf.media_item_id=i.id WHERE lf.library_id=? LIMIT 1`, id).Scan(&title); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(title, "Matrix") && title != "Show" {
		t.Fatalf("title=%q", title)
	}
	// Library view should expose last_scan and stats.
	rec = doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/libraries/%d?scope=all", id), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("get status=%d body=%s", rec.Code, rec.Body.String())
	}
	lv := dataMap(t, rec)
	stats := lv["stats"].(map[string]any)
	if stats["file_count"].(float64) != 2 || stats["unidentified_count"].(float64) != 2 {
		t.Fatalf("stats=%v", stats)
	}
	if lv["last_scan"] == nil {
		t.Fatalf("last_scan missing: %v", lv)
	}

	// Explicit scan endpoint returns 202 and reuses active job.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", id), `{}`, nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan start status=%d body=%s", rec.Code, rec.Body.String())
	}
	sr := dataMap(t, rec)
	if sr["started"] != true || sr["job_id"] == "" {
		t.Fatalf("scan data=%v", sr)
	}
	// scope outside roots is rejected.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", id), `{"paths":["/definitely/not/here"]}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("scan outside status=%d body=%s", rec.Code, rec.Body.String())
	}
	// stop: may be accepted or already finished; if active job exists it is accepted.
	_ = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan/stop", id), "", nil, admin...)
	deadline = time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), id) != "" {
		time.Sleep(20 * time.Millisecond)
	}
	// no active job now -> 409
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan/stop", id), "", nil, admin...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("stop idle status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", id), "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member scan status=%d", rec.Code)
	}
}

func TestLibraryScanMissingAndAutoClear(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	movieDir := filepath.Join(root, "Inception (2010)")
	if err := os.MkdirAll(movieDir, 0o755); err != nil {
		t.Fatal(err)
	}
	file := writeMediaFile(t, movieDir, "Inception (2010).mkv", []byte("data"))
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", fmt.Sprintf(`{"name":"Clear Movies","kind":"movie","root_paths":[%q],"auto_clear_missing":true}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), id) != "" {
		time.Sleep(20 * time.Millisecond)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan", id), "", nil, admin...)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("scan status=%d body=%s", rec.Code, rec.Body.String())
	}
	jobID := dataMap(t, rec)["job_id"].(string)
	if j := waitJobDone(t, app, jobID); j.Status != jobs.Succeeded {
		t.Fatalf("scan job=%+v", j)
	}
	var count int
	if err := app.DB.SQL.QueryRow("SELECT COUNT(*) FROM library_file WHERE library_id = ? AND file_path = ?", id, file).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("auto-clear left %d rows", count)
	}
	var orphan int
	_ = app.DB.SQL.QueryRow("SELECT COUNT(*) FROM media_item WHERE source='local' AND scrape_library_id=? AND id NOT IN (SELECT media_item_id FROM library_file WHERE media_item_id IS NOT NULL)", id).Scan(&orphan)
	if orphan != 0 {
		t.Fatalf("orphan local items=%d", orphan)
	}
}

func TestLibraryScanCancel(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	root := t.TempDir()
	// Create many files to give cancel a chance to land, though scan may finish quickly.
	for i := 0; i < 50; i++ {
		dir := filepath.Join(root, fmt.Sprintf("Movie %02d (2020)", i))
		_ = os.MkdirAll(dir, 0o755)
		writeMediaFile(t, dir, fmt.Sprintf("Movie %02d (2020).mkv", i), []byte("x"))
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", fmt.Sprintf(`{"name":"Cancel Movies","kind":"movie","root_paths":[%q]}`, root), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create status=%d body=%s", rec.Code, rec.Body.String())
	}
	id := int64(dataMap(t, rec)["id"].(float64))
	// Immediate stop request; either cancels or scan already finished.
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/scan/stop", id), "", nil, admin...)
	if rec.Code != http.StatusOK && rec.Code != http.StatusConflict {
		t.Fatalf("stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), id) != "" {
		time.Sleep(20 * time.Millisecond)
	}
	if app.Library.ActiveScanJobID(context.Background(), id) != "" {
		t.Fatal("scan did not stop")
	}
}

func TestScrapeConfigAndOptionsHTTP(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	t.Setenv("TMDB_API_KEY", "")
	t.Setenv("FANART_API_BASE_URL", "")

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/scrape/config", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member scrape config status=%d", rec.Code)
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/scrape/config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("config get status=%d body=%s", rec.Code, rec.Body.String())
	}
	cfg := dataMap(t, rec)
	setting := cfg["setting"].(map[string]any)
	if setting["poster_mode"] != "default" || setting["mirror_images"] != true {
		t.Fatalf("setting=%v", setting)
	}
	eff := cfg["effective"].(map[string]any)
	if eff["poster_size"] != "original" || eff["image_quality"] != "original" {
		t.Fatalf("effective=%v", eff)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/config", `{"poster_mode":"language","image_quality":"compact","language_priority":["ja","en"]}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("config set status=%d body=%s", rec.Code, rec.Body.String())
	}
	cfg = dataMap(t, rec)
	setting = cfg["setting"].(map[string]any)
	if setting["poster_mode"] != "language" || setting["image_quality"] != "compact" {
		t.Fatalf("updated setting=%v", setting)
	}
	if setting["cert_country_priority"].([]any)[0] != "CN" {
		t.Fatalf("partial update lost defaults: %v", setting)
	}
	eff = cfg["effective"].(map[string]any)
	if eff["poster_size"] != "w500" || eff["backdrop_size"] != "w1280" || eff["image_quality"] != "compact" {
		t.Fatalf("effective=%v", eff)
	}
	if langs := eff["language_priority"].([]any); len(langs) != 2 || langs[0] != "ja" {
		t.Fatalf("langs=%v", langs)
	}
	// Invalid update -> 422 and not saved.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/config", `{"poster_mode":"wat","language_priority":["zh","en","ja","de"]}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid config status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Template validation.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/config", `{"naming_movie_file":"{title} {bogus}"}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("bad template status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/config", `{"naming_movie_file":"{title} ({year})"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("template set status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Configurable secondary cloud categories.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/config",
		`{"category_rules":{"movie_fallback":"其他影片","rules":[{"name":"华语科幻","kinds":["movie"],"genre_ids":[878],"languages":["zh"],"countries":["CN"]}]}}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("category rules set status=%d body=%s", rec.Code, rec.Body.String())
	}
	setting = dataMap(t, rec)["setting"].(map[string]any)
	rules := setting["category_rules"].(map[string]any)
	if rules["movie_fallback"] != "其他影片" || rules["tv_fallback"] != "其他剧" {
		t.Fatalf("category fallbacks=%v", rules)
	}
	first := rules["rules"].([]any)[0].(map[string]any)
	if first["name"] != "华语科幻" || len(first["genre_ids"].([]any)) != 1 {
		t.Fatalf("category rule=%v", first)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/config",
		`{"category_rules":{"rules":[{"name":"无匹配条件","kinds":["movie"]}]}}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("invalid category rule status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scrape/config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("config get after category rules status=%d", rec.Code)
	}
	if got := dataMap(t, rec)["setting"].(map[string]any)["category_rules"].(map[string]any)["movie_fallback"]; got != "其他影片" {
		t.Fatalf("category rules not persisted: %v", got)
	}

	// Language/country fallback lists sorted.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scrape/language-options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("languages status=%d", rec.Code)
	}
	if langs := decodeJSON(t, rec)["data"].([]any); len(langs) != 12 {
		t.Fatalf("languages=%v", langs)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scrape/country-options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("countries status=%d", rec.Code)
	}
	if countries := decodeJSON(t, rec)["data"].([]any); len(countries) != 11 {
		t.Fatalf("countries=%v", countries)
	}

	// Storage estimate.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scrape/storage-estimate", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("estimate status=%d body=%s", rec.Code, rec.Body.String())
	}
	est := dataMap(t, rec)
	counts := est["counts"].(map[string]any)
	if counts["posters"].(float64) < 1 {
		t.Fatalf("counts=%v", counts)
	}
	presets := est["presets"].(map[string]any)
	if presets["original"].(float64) <= presets["compact"].(float64) {
		t.Fatalf("presets=%v", presets)
	}
	if est["current_quality"] != "compact" {
		t.Fatalf("current_quality=%v", est["current_quality"])
	}
}

func TestScrapeFanartVerifyAndSave(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	var gotKey, gotPath string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotKey = r.Header.Get("api-key")
		switch gotKey {
		case "good-key-1234":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"Fight Club"}`))
		case "bad":
			w.WriteHeader(http.StatusUnauthorized)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer upstream.Close()
	t.Setenv("FANART_API_BASE_URL", upstream.URL)

	rec := doRequest(t, app, http.MethodGet, "/api/v1/scrape/fanart", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("fanart get status=%d", rec.Code)
	}
	st := dataMap(t, rec)
	if st["configured"] != false || st["key_hint"] != "" {
		t.Fatalf("initial status=%v", st)
	}
	if rec := doRequest(t, app, http.MethodPut, "/api/v1/scrape/fanart", `{"api_key":""}`, nil, admin...); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty key status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/fanart", `{"api_key":"bad"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad key status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.scrape.fanartKeyInvalid" {
		t.Fatalf("bad key msg=%q", key)
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/fanart", `{"api_key":"good-key-1234"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("good key status=%d body=%s", rec.Code, rec.Body.String())
	}
	if gotPath != "/movies/550" || gotKey != "good-key-1234" {
		t.Fatalf("probe path=%q key=%q", gotPath, gotKey)
	}
	st = dataMap(t, rec)
	if st["configured"] != true || st["key_hint"] != "1234" || st["key_invalid"] != false {
		t.Fatalf("status=%v", st)
	}
	// Key is stored encrypted in app_setting.
	var raw string
	if err := app.DB.SQL.QueryRow("SELECT value_json FROM app_setting WHERE namespace = 'metadata.fanart'").Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "good-key-1234") {
		t.Fatalf("key stored in plaintext: %s", raw)
	}
	// A failed attempt keeps the existing key.
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/fanart", `{"api_key":"bad"}`, nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad retry status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scrape/fanart", "", nil, admin...)
	if dataMap(t, rec)["key_hint"] != "1234" {
		t.Fatalf("stored key lost: %s", rec.Body.String())
	}
	// Upstream network failure -> 502 UPSTREAM_UNREACHABLE.
	t.Setenv("FANART_API_BASE_URL", "http://127.0.0.1:1")
	rec = doRequest(t, app, http.MethodPut, "/api/v1/scrape/fanart", `{"api_key":"another-key"}`, nil, admin...)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("network status=%d body=%s", rec.Code, rec.Body.String())
	}
	if code, _, _ := errorFields(t, rec); code != "UPSTREAM_UNREACHABLE" {
		t.Fatalf("network code=%q", code)
	}
}

func TestScrapeOptionsFromFakeTMDB(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("api_key") != "test-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/configuration/languages":
			_, _ = w.Write([]byte(`[{"iso_639_1":"ja","name":"日本語","english_name":"Japanese"},{"iso_639_1":"en","name":"English","english_name":"English"}]`))
		case "/configuration/countries":
			_, _ = w.Write([]byte(`[{"iso_3166_1":"US","native_name":"美国","english_name":"United States"},{"iso_3166_1":"CN","native_name":"中国","english_name":"China"}]`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer upstream.Close()
	t.Setenv("TMDB_API_KEY", "test-key")
	t.Setenv("TMDB_API_BASE_URL", upstream.URL)
	rec := doRequest(t, app, http.MethodGet, "/api/v1/scrape/language-options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("lang status=%d", rec.Code)
	}
	langs := decodeJSON(t, rec)["data"].([]any)
	if len(langs) != 2 || langs[0].(map[string]any)["code"] != "en" {
		t.Fatalf("langs=%v", langs)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/scrape/country-options", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("country status=%d", rec.Code)
	}
	countries := decodeJSON(t, rec)["data"].([]any)
	if len(countries) != 2 || countries[0].(map[string]any)["code"] != "CN" {
		t.Fatalf("countries=%v", countries)
	}
	// Ensure response JSON decodes into generic map (shape sanity).
	var generic map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &generic); err != nil {
		t.Fatal(err)
	}
}
