package httpapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/jobs"
	"github.com/movieclaw/movieclaw/server/internal/panquark"
	"github.com/movieclaw/movieclaw/server/internal/sites"
)

func newCloudTestApp(t *testing.T) (*App, *fakeQuarkCloud, *fakeTMDB) {
	t.Helper()
	app := newAcceptanceTestApp(t)
	tmdb := newFakeTMDB(t)
	fake, srv := newFakeQuarkCloud(t)
	app.PanQuark = panquark.NewClient(panquark.Config{PanBase: srv.URL, DriveBase: srv.URL, UOPBase: srv.URL})
	return app, fake, tmdb
}

func createCloudLibrary(t *testing.T, app *App, admin []*http.Cookie, kind string, virtual bool, root string) int64 {
	t.Helper()
	name := fmt.Sprintf("云端测试库-%s-%d", kind, time.Now().UnixNano())
	body := fmt.Sprintf(`{"name":%q,"kind":%q,"source":"tmdb","is_virtual":%t,"root_paths":[]}`, name, kind, virtual)
	if !virtual {
		body = fmt.Sprintf(`{"name":%q,"kind":%q,"source":"tmdb","root_paths":[%q]}`, name, kind, root)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/libraries", body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("create library status=%d body=%s", rec.Code, rec.Body.String())
	}
	libID := int64(dataMap(t, rec)["id"].(float64))
	if !virtual {
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) && app.Library.ActiveScanJobID(context.Background(), libID) != "" {
			time.Sleep(10 * time.Millisecond)
		}
	}
	return libID
}

func importCloudForTest(t *testing.T, app *App, admin []*http.Cookie, libID int64, body string) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud import status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func cloudStateFor(t *testing.T, app *App, cookies []*http.Cookie, fileID int64) map[string]any {
	t.Helper()
	rec := doRequest(t, app, http.MethodGet, fmt.Sprintf("/api/v1/library-files/%d/cloud", fileID), "", nil, cookies...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud state status=%d body=%s", rec.Code, rec.Body.String())
	}
	return dataMap(t, rec)
}

func prepareCloudForTest(t *testing.T, app *App, admin []*http.Cookie, fileID int64) (string, map[string]any) {
	t.Helper()
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/library-files/%d/cloud-prepare", fileID), `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cloud prepare status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	jobID, _ := data["job_id"].(string)
	return jobID, data
}

func waitCloudReady(t *testing.T, app *App, admin []*http.Cookie, fileID int64) map[string]any {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		view := cloudStateFor(t, app, admin, fileID)
		if view["state"] == "ready" {
			return view
		}
		if view["state"] == "failed" {
			t.Fatalf("cloud prepare failed: %v", view)
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("cloud file %d did not become ready: %v", fileID, cloudStateFor(t, app, admin, fileID))
	return nil
}

func TestCloudTVImportAutoSelectsLargestMatchingEpisode(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addShow(900, "测试剧集", 2024, 2)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.parseFiles = []fakeCloudFile{
		{FileNo: 11, FileName: "Show.S01E01.1080p.mkv", Size: 100, Path: "Show/S01E01/Show.S01E01.1080p.mkv", FID: "fid-11"},
		{FileNo: 12, FileName: "Show.S01E01.720p.mkv", Size: 50, Path: "Show/S01E01/Show.S01E01.720p.mkv", FID: "fid-12"},
		{FileNo: 13, FileName: "Show.S01E02.1080p.mkv", Size: 110, Path: "Show/S01E02/Show.S01E02.1080p.mkv", FID: "fid-13"},
	}
	libID := createCloudLibrary(t, app, admin, "tv", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF11&dn=Show"
	result := importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"测试剧集","tmdb_id":900,"year":2024,"season":1,"episodes":[1,2]}`, accountID, magnet))
	files, _ := result["files"].([]any)
	if len(files) != 2 {
		t.Fatalf("imported files=%v", result)
	}
	var e01FileID, e02FileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? AND file_path LIKE '%S01E01%'`, libID).Scan(&e01FileID); err != nil {
		t.Fatalf("e01 library_file: %v", err)
	}
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? AND file_path LIKE '%S01E02%'`, libID).Scan(&e02FileID); err != nil {
		t.Fatalf("e02 library_file: %v", err)
	}
	if fake.parseCalls != 0 || fake.submitCalls != 0 {
		t.Fatalf("import called Quark: parse=%d submit=%d", fake.parseCalls, fake.submitCalls)
	}

	// E01 has two matching qualities; pick the largest automatically.
	jobID, _ := prepareCloudForTest(t, app, admin, e01FileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("e01 job status=%s err=%v", job.Status, job.Error)
	}
	view := waitCloudReady(t, app, admin, e01FileID)
	if view["selected_file_name"] != "Show.S01E01.1080p.mkv" || view["remote_file_id"] != "fid-11" {
		t.Fatalf("e01 view=%v", view)
	}
	cloudFileID := int64(view["id"].(float64))
	var tvDir string
	if err := app.DB.SQL.QueryRow(`SELECT remote_dir_path FROM library_cloud_file WHERE id = ?`, cloudFileID).Scan(&tvDir); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(tvDir, "/Season 01") {
		t.Fatalf("tv remote dir=%q", tvDir)
	}

	// E02 has a single S01E02 match and auto-selects as well.
	jobID, _ = prepareCloudForTest(t, app, admin, e02FileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("e02 job status=%s err=%v", job.Status, job.Error)
	}
	view = waitCloudReady(t, app, admin, e02FileID)
	if view["selected_file_name"] != "Show.S01E02.1080p.mkv" || view["remote_file_id"] != "fid-13" {
		t.Fatalf("e02 view=%v", view)
	}
	// E01 stays ready and reused; no extra Quark submit.
	_, again := prepareCloudForTest(t, app, admin, e01FileID)
	if again["state"] != "ready" {
		t.Fatalf("e01 re-prepare=%v", again)
	}
	fake.mu.Lock()
	gotSelected := append([]int(nil), fake.selected...)
	submitCalls := fake.submitCalls
	parseCalls := fake.parseCalls
	fake.mu.Unlock()
	if submitCalls != 2 || parseCalls != 2 {
		t.Fatalf("after e02: submit=%d parse=%d", submitCalls, parseCalls)
	}
	if len(gotSelected) != 1 || gotSelected[0] != 13 {
		t.Fatalf("last submitted=%v", gotSelected)
	}
}

func TestCloudImportMovieAutoSelectsLargestVideoAmongMultipleFiles(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(551, "多文件电影", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.parseFiles = []fakeCloudFile{
		{FileNo: 21, FileName: "Movie.2024.sample.mkv", Size: 20, Path: "Movie/Movie.2024.sample.mkv", FID: "fid-21"},
		{FileNo: 22, FileName: "Movie.2024.720p.mkv", Size: 500, Path: "Movie/Movie.2024.720p.mkv", FID: "fid-22"},
		{FileNo: 23, FileName: "Movie.2024.1080p.mkv", Size: 1000, Path: "Movie/Movie.2024.1080p.mkv", FID: "fid-23"},
		{FileNo: 24, FileName: "Movie.2024.chs.srt", Size: 2, Path: "Movie/Movie.2024.chs.srt", FID: "fid-24"},
	}
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF16&dn=Movie"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"多文件电影","tmdb_id":551,"year":2024}`, accountID, magnet))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("movie job status=%s err=%v", job.Status, job.Error)
	}
	view := waitCloudReady(t, app, admin, fileID)
	if view["selected_file_name"] != "Movie.2024.1080p.mkv" || view["remote_file_id"] != "fid-23" {
		t.Fatalf("movie view=%v", view)
	}
	fake.mu.Lock()
	gotSelected := append([]int(nil), fake.selected...)
	submitCalls := fake.submitCalls
	fake.mu.Unlock()
	if submitCalls != 1 || len(gotSelected) != 1 || gotSelected[0] != 23 {
		t.Fatalf("submitted=%v calls=%d", gotSelected, submitCalls)
	}
}

func TestCloudTVImportFallsBackToPickerWhenEpisodeUnmatched(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addShow(901, "命名不同剧集", 2024, 1)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	fake.parseFiles = []fakeCloudFile{
		{FileNo: 31, FileName: "Show.Ep01.mkv", Size: 100, Path: "Show/Show.Ep01.mkv", FID: "fid-31"},
		{FileNo: 32, FileName: "Show.Ep01.720p.mkv", Size: 50, Path: "Show/Show.Ep01.720p.mkv", FID: "fid-32"},
	}
	libID := createCloudLibrary(t, app, admin, "tv", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF17&dn=Show"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"命名不同剧集","tmdb_id":901,"year":2024,"season":1,"episodes":[1]}`, accountID, magnet))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("unmatched job status=%s err=%v", job.Status, job.Error)
	}
	view := cloudStateFor(t, app, admin, fileID)
	if view["state"] != "needs_selection" {
		t.Fatalf("expected needs_selection, got %v", view)
	}
	candidates, _ := view["candidates"].([]any)
	if len(candidates) != 2 {
		t.Fatalf("candidates=%v", candidates)
	}
	if fake.submitCalls != 0 {
		t.Fatalf("ambiguous selection submitted offline task: %d", fake.submitCalls)
	}

	cloudFileID := int64(view["id"].(float64))
	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/cloud-files/%d/select-file", cloudFileID),
		`{"file_no":32,"file_name":"Show.Ep01.720p.mkv","size":50}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("select file status=%d body=%s", rec.Code, rec.Body.String())
	}
	selectJobID, _ := dataMap(t, rec)["job_id"].(string)
	if selectJobID == "" {
		t.Fatalf("select file missing job id: %s", rec.Body.String())
	}
	if job := waitJobDone(t, app, selectJobID); job.Status != jobs.Succeeded {
		t.Fatalf("select job status=%s err=%v", job.Status, job.Error)
	}
	view = waitCloudReady(t, app, admin, fileID)
	if view["selected_file_name"] != "Show.Ep01.720p.mkv" || view["remote_file_id"] != "fid-32" {
		t.Fatalf("selected view=%v", view)
	}
	fake.mu.Lock()
	gotSelected := append([]int(nil), fake.selected...)
	submitCalls := fake.submitCalls
	fake.mu.Unlock()
	if submitCalls != 1 || len(gotSelected) != 1 || gotSelected[0] != 32 {
		t.Fatalf("submitted=%v calls=%d", gotSelected, submitCalls)
	}
}

func TestCloudImportPrepareAdminOnlyAndSessionNotReady(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(550, "测试电影", 2024)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF12&dn=Movie"
	body := fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"测试电影","tmdb_id":550,"year":2024}`, accountID, magnet)
	result := importCloudForTest(t, app, admin, libID, body)
	cloudFileID := int64(result["files"].([]any)[0].(map[string]any)["id"].(float64))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID), body},
		{http.MethodPost, fmt.Sprintf("/api/v1/library-files/%d/cloud-prepare", fileID), `{}`},
		{http.MethodPost, fmt.Sprintf("/api/v1/cloud-files/%d/select-file", cloudFileID), `{"file_no":7,"file_name":"Movie.2024.1080p.mkv","size":12345}`},
	} {
		rec := doRequest(t, app, tc.method, tc.path, tc.body, nil, member...)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("member %s %s status=%d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
	}
	view := cloudStateFor(t, app, member, fileID)
	if view["state"] != "pending" {
		t.Fatalf("member cloud state=%v", view)
	}

	rec := postJSON(t, app, "/api/v1/playback/sessions", map[string]any{
		"file_id": fileID,
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mkv"},
		},
	}, member...)
	if rec.Code != http.StatusConflict {
		t.Fatalf("not-ready session status=%d body=%s", rec.Code, rec.Body.String())
	}
	payload := decodeJSON(t, rec)
	if payload["code"] != "CLOUD_NOT_READY" {
		t.Fatalf("session payload=%v", payload)
	}
	details, _ := payload["details"].(map[string]any)
	if int64(details["file_id"].(float64)) != fileID {
		t.Fatalf("session details=%v", details)
	}
	cloudFile, _ := details["cloud_file"].(map[string]any)
	if cloudFile["state"] != "pending" {
		t.Fatalf("session cloud_file=%v", cloudFile)
	}

	playPath, _ := view["playback_url"].(string)
	rec = doRequest(t, app, http.MethodGet, playPath, "", nil)
	if rec.Code != http.StatusConflict {
		t.Fatalf("anonymous not-ready relay status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	if fake.parseCalls != 0 || fake.submitCalls != 0 || fake.taskCalls != 0 {
		t.Fatalf("not-ready requests called Quark: parse=%d submit=%d task=%d", fake.parseCalls, fake.submitCalls, fake.taskCalls)
	}
	fake.mu.Unlock()
}

func TestCloudPrepareCancelAndRetry(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(552, "取消测试", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF13&dn=Cancel"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"取消测试","tmdb_id":552}`, accountID, magnet))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.taskStatus = 1
	fake.taskProgress = 500
	fake.mu.Unlock()

	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		fake.mu.Lock()
		calls := fake.taskCalls
		fake.mu.Unlock()
		if calls > 0 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+jobID+"/cancel", `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("cancel status=%d body=%s", rec.Code, rec.Body.String())
	}
	job := waitJobDone(t, app, jobID)
	if job.Status != jobs.Cancelled {
		t.Fatalf("cancel job status=%s err=%v", job.Status, job.Error)
	}
	view := cloudStateFor(t, app, admin, fileID)
	if view["state"] != "pending" {
		t.Fatalf("after cancel cloud state=%v", view)
	}
	fake.mu.Lock()
	if fake.cancelCalls == 0 {
		t.Fatal("Quark task was not cancelled")
	}
	fake.taskStatus = 2
	fake.taskProgress = 1000
	fake.mu.Unlock()

	nextJobID, _ := prepareCloudForTest(t, app, admin, fileID)
	if nextJobID == "" || nextJobID == jobID {
		t.Fatalf("retry prepare job id=%q old=%q", nextJobID, jobID)
	}
	if job := waitJobDone(t, app, nextJobID); job.Status != jobs.Succeeded {
		t.Fatalf("retry job status=%s err=%v", job.Status, job.Error)
	}
	if view := waitCloudReady(t, app, admin, fileID); view["remote_file_id"] != "fid-1" {
		t.Fatalf("ready view=%v", view)
	}
	fake.mu.Lock()
	if fake.submitCalls != 2 {
		t.Fatalf("submit calls=%d", fake.submitCalls)
	}
	fake.mu.Unlock()
}

func TestCloudPrepareAuthFailureAndTaskCenterRetry(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(553, "认证测试", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF14&dn=Auth"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"认证测试","tmdb_id":553}`, accountID, magnet))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.parseStatus = http.StatusUnauthorized
	fake.mu.Unlock()

	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	job := waitJobDone(t, app, jobID)
	if job.Status != jobs.Failed {
		t.Fatalf("auth failure job status=%s err=%v", job.Status, job.Error)
	}
	view := cloudStateFor(t, app, admin, fileID)
	if view["state"] != "failed" || view["error_message"] == nil {
		t.Fatalf("auth failure view=%v", view)
	}
	var accountStatus string
	if err := app.DB.SQL.QueryRow(`SELECT status FROM storage_account WHERE id = ?`, accountID).Scan(&accountStatus); err != nil {
		t.Fatal(err)
	}
	if accountStatus != "auth_expired" {
		t.Fatalf("account status=%q", accountStatus)
	}

	// Simulate re-login, then retry from the task center.
	fake.mu.Lock()
	fake.parseStatus = 0
	fake.mu.Unlock()
	if _, err := app.DB.SQL.Exec(`UPDATE storage_account SET status = 'ok' WHERE id = ?`, accountID); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodPost, "/api/v1/jobs/"+jobID+"/retry", `{}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("retry status=%d body=%s", rec.Code, rec.Body.String())
	}
	retryJob, _ := dataMap(t, rec)["job"].(map[string]any)
	retryID, _ := retryJob["id"].(string)
	if retryID == "" || retryID == jobID {
		t.Fatalf("retry job=%v", retryJob)
	}
	if job := waitJobDone(t, app, retryID); job.Status != jobs.Succeeded {
		t.Fatalf("retry job status=%s err=%v", job.Status, job.Error)
	}
	if view := waitCloudReady(t, app, admin, fileID); view["remote_file_id"] != "fid-1" {
		t.Fatalf("ready view=%v", view)
	}
	fake.mu.Lock()
	if fake.submitCalls != 1 {
		t.Fatalf("submit calls=%d", fake.submitCalls)
	}
	fake.mu.Unlock()
}

func TestCloudPrepareCustomRootYearAndCollisionRename(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(550, "测试电影", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	if _, err := app.DB.SQL.Exec(`UPDATE storage_account SET cloud_transfer_path = '/MyCloud/下载' WHERE id = ?`, accountID); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.collisionLastDir = "Movie.2024.1080p.mkv"
	fake.mu.Unlock()
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF15&dn=Movie"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"测试电影","tmdb_id":550,"year":2024}`, accountID, magnet))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("job status=%s err=%v", job.Status, job.Error)
	}
	view := waitCloudReady(t, app, admin, fileID)
	if view["remote_file_id"] != "fid-1" {
		t.Fatalf("view=%v", view)
	}
	sum := sha256.Sum256([]byte("fid-1:Movie.2024.1080p"))
	expectedName := "Movie.2024.1080p-" + hex.EncodeToString(sum[:4]) + ".mkv"
	fake.mu.Lock()
	mkdirs := append([]string(nil), fake.mkdirNames...)
	renames := append([]fakeCloudRename(nil), fake.renames...)
	moves := append([]fakeCloudMove(nil), fake.moves...)
	fake.mu.Unlock()
	if len(moves) != 0 {
		t.Fatalf("play-on-demand import should not organize files: moves=%v", moves)
	}
	wantMkdirs := []string{"MyCloud", "下载", "测试电影 (2024) [tmdb-550]"}
	if strings.Join(mkdirs, "/") != strings.Join(wantMkdirs, "/") {
		t.Fatalf("mkdirs=%v want=%v", mkdirs, wantMkdirs)
	}
	if len(renames) != 1 || renames[0].FID != "fid-1" || renames[0].Name != expectedName {
		t.Fatalf("renames=%v want=%s", renames, expectedName)
	}
	var remotePath, remoteDirPath string
	if err := app.DB.SQL.QueryRow(`SELECT remote_path, remote_dir_path FROM library_cloud_file WHERE library_file_id = ?`, fileID).Scan(&remotePath, &remoteDirPath); err != nil {
		t.Fatal(err)
	}
	wantDir := "/MyCloud/下载/测试电影 (2024) [tmdb-550]"
	if remoteDirPath != wantDir || remotePath != wantDir+"/"+expectedName {
		t.Fatalf("remoteDir=%q remotePath=%q", remoteDirPath, remotePath)
	}
}

func TestCloudImportSaveResourceDownloadsAndOrganizes(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(552, "日语电影", 2024)
	tmdb.mu.Lock()
	tmdb.movies[552]["original_language"] = "ja"
	tmdb.movies[552]["production_countries"] = []any{map[string]any{"iso_3166_1": "JP"}}
	tmdb.mu.Unlock()
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	rec := doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/storage/accounts/%d", accountID),
		`{"cloud_transfer_path":"/MyTransfer","cloud_organize_path":"/MyOrganize"}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("update storage status=%d body=%s", rec.Code, rec.Body.String())
	}
	updated := dataMap(t, rec)
	if updated["cloud_transfer_path"] != "/MyTransfer" || updated["cloud_organize_path"] != "/MyOrganize" {
		t.Fatalf("storage paths=%v", updated)
	}
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF15&dn=Movie"
	result := importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"日语电影","tmdb_id":552,"year":2024,"save_resource":true}`, accountID, magnet))
	files, _ := result["files"].([]any)
	if len(files) != 1 {
		t.Fatalf("imported files=%v", result)
	}
	first, _ := files[0].(map[string]any)
	cloudFileID := int64(first["id"].(float64))
	libraryFileID := int64(first["library_file_id"].(float64))
	view := waitCloudReady(t, app, admin, libraryFileID)
	if view["save_resource"] != true || view["remote_file_id"] != "fid-1" {
		t.Fatalf("ready view=%v", view)
	}
	fake.mu.Lock()
	mkdirs := append([]string(nil), fake.mkdirNames...)
	moves := append([]fakeCloudMove(nil), fake.moves...)
	fake.mu.Unlock()
	wantMkdirs := []string{"MyTransfer", "日语电影 (2024) [tmdb-552]", "MyOrganize", "日本电影", "日语电影 (2024) [tmdb-552]"}
	if strings.Join(mkdirs, "/") != strings.Join(wantMkdirs, "/") {
		t.Fatalf("mkdirs=%v want=%v", mkdirs, wantMkdirs)
	}
	if len(moves) != 1 || moves[0].FID != "fid-1" {
		t.Fatalf("moves=%v", moves)
	}
	wantDir := "/MyOrganize/日本电影/日语电影 (2024) [tmdb-552]"
	var remotePath, remoteDirPath string
	if err := app.DB.SQL.QueryRow(`SELECT remote_path, remote_dir_path FROM library_cloud_file WHERE id = ?`, cloudFileID).Scan(&remotePath, &remoteDirPath); err != nil {
		t.Fatal(err)
	}
	if remoteDirPath != wantDir || remotePath != wantDir+"/Movie.2024.1080p.mkv" {
		t.Fatalf("remoteDir=%q remotePath=%q", remoteDirPath, remotePath)
	}
	playPath, _ := view["playback_url"].(string)
	play := doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-3"})
	if play.Code != http.StatusPartialContent || play.Body.String() != "0123" {
		t.Fatalf("organized playback status=%d body=%q", play.Code, play.Body.String())
	}
}

func TestCloudJellyfinEmbyNotReadyThenReadyAndRelayRefresh(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(554, "外部播放", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF16&dn=External"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"外部播放","tmdb_id":554}`, accountID, magnet))
	var fileID, itemID int64
	if err := app.DB.SQL.QueryRow(`SELECT id, media_item_id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID, &itemID); err != nil {
		t.Fatal(err)
	}
	login := jfLogin(t, app, "admin", "s3cret-pass", "cloud-device")
	streamPath := "/Videos/" + jfGUID(jfKindItem, itemID, 0, 0) + "/stream?static=true&api_key=" + login.Token
	for _, prefix := range []string{"", "/emby"} {
		rec := doRequest(t, app, http.MethodGet, prefix+streamPath, "", nil)
		if rec.Code != http.StatusConflict {
			t.Fatalf("%s not-ready stream status=%d body=%s", prefix, rec.Code, rec.Body.String())
		}
	}
	fake.mu.Lock()
	if fake.parseCalls != 0 || fake.submitCalls != 0 || fake.taskCalls != 0 {
		t.Fatalf("not-ready external playback called Quark: parse=%d submit=%d task=%d", fake.parseCalls, fake.submitCalls, fake.taskCalls)
	}
	fake.mu.Unlock()

	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	if job := waitJobDone(t, app, jobID); job.Status != jobs.Succeeded {
		t.Fatalf("job status=%s err=%v", job.Status, job.Error)
	}
	view := waitCloudReady(t, app, admin, fileID)

	// CDN URL expired once: the relay refreshes the signed URL on 401.
	fake.mu.Lock()
	fake.cdnUnauthorizedLeft = 1
	fake.mu.Unlock()
	rec := doRequest(t, app, http.MethodGet, streamPath, "", map[string]string{"Range": "bytes=0-3"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "0123" {
		t.Fatalf("ready stream status=%d body=%q", rec.Code, rec.Body.String())
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Fatalf("external stream redirected: %q", loc)
	}
	head := doRequest(t, app, http.MethodHead, "/emby"+streamPath, "", nil)
	if head.Code != http.StatusOK || head.Body.Len() != 0 {
		t.Fatalf("ready HEAD status=%d len=%d", head.Code, head.Body.Len())
	}
	fake.mu.Lock()
	urlCalls := fake.downloadCallsURL
	cdnCalls := fake.cdnCalls
	fake.mu.Unlock()
	if urlCalls < 2 || cdnCalls < 3 {
		t.Fatalf("expected URL refresh: urlCalls=%d cdnCalls=%d", urlCalls, cdnCalls)
	}

	// Jellyfin/Emby PlaybackInfo advertises the server relay URL, never a
	// direct Quark link.
	infoPath := "/Items/" + jfGUID(jfKindItem, itemID, 0, 0) + "/PlaybackInfo?api_key=" + login.Token
	infoRec := doRequest(t, app, http.MethodGet, infoPath, "", nil)
	if infoRec.Code != http.StatusOK {
		t.Fatalf("playback info status=%d body=%s", infoRec.Code, infoRec.Body.String())
	}
	info := decodeJSON(t, infoRec)
	sources, _ := info["MediaSources"].([]any)
	if len(sources) != 1 {
		t.Fatalf("playback info sources=%v", info)
	}
	src, _ := sources[0].(map[string]any)
	wantRelay := "/api/v1/playback/cloud/" + view["public_token"].(string)
	path, _ := src["Path"].(string)
	if !strings.HasSuffix(path, wantRelay) || src["SupportsTranscoding"] != false {
		t.Fatalf("playback info source=%v want path suffix=%s", src, wantRelay)
	}

	playPath, _ := view["playback_url"].(string)
	rec = doRequest(t, app, http.MethodGet, playPath, "", map[string]string{"Range": "bytes=0-3"})
	if rec.Code != http.StatusPartialContent || rec.Body.String() != "0123" {
		t.Fatalf("relay direct status=%d body=%q", rec.Code, rec.Body.String())
	}
}

func TestCloudImportValidationAndSiteMagnetPaths(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(555, "校验测试", 2024)
	tmdb.addMovie(557, "夸克站点测试", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")

	rec := doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"title":"校验测试","tmdb_id":555}`, accountID), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing magnet status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"site_id":"does-not-exist","download_url":"https://example.com/x","title":"校验测试","tmdb_id":555}`, accountID), nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unknown site status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"site_id":"uhdc","download_url":"https://evil.example/x","title":"校验测试","tmdb_id":555}`, accountID), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("host mismatch status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A site download URL that is already a magnet is accepted as-is.
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF17&dn=Site"
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"site_id":"uhdc","download_url":%q,"title":"校验测试","tmdb_id":555}`, accountID, magnet), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("site magnet import status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A normal site page URL is resolved to its magnet or Quark share server-side.
	var resolvedID string
	quarkShare := "https://pan.quark.cn/s/uhdcshare"
	uhdcSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/download" {
			http.NotFound(w, r)
			return
		}
		id := r.URL.Query().Get("id")
		resolvedID = id
		link, extra := magnet, ""
		if id == "1-999" {
			link, extra = quarkShare, "QK01"
		}
		raw, _ := json.Marshal(map[string]any{
			"success": true, "code": 200,
			"data": map[string]any{"btn_type": 0, "down_link": link, "down_extra": extra},
		})
		_, _ = w.Write(raw)
	}))
	t.Cleanup(uhdcSrv.Close)
	oldSearch := siteSearchBaseURL
	siteSearchBaseURL = func(cfg sites.SiteConfig) string { return uhdcSrv.URL }
	t.Cleanup(func() { siteSearchBaseURL = oldSearch })
	fake.mu.Lock()
	fake.shareEntries = map[string][]map[string]any{
		"0": {
			{"fid": "sfid-uhdc", "file_name": "UHDC.Movie.2024.mkv", "size": 1000, "file": true, "share_fid_token": "tuhdc"},
		},
	}
	fake.mu.Unlock()
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"site_id":"uhdc","download_url":"https://www.uhdc.top/resource/123?id=1-517527","title":"校验测试","tmdb_id":555}`, accountID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("site page import status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resolvedID != "1-517527" {
		t.Fatalf("site magnet resolution id=%q", resolvedID)
	}
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", libID),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"site_id":"uhdc","download_url":"https://www.uhdc.top/resource/999?id=1-999","title":"夸克站点测试","tmdb_id":557}`, accountID), nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("site quark share import status=%d body=%s", rec.Code, rec.Body.String())
	}
	if resolvedID != "1-999" {
		t.Fatalf("site quark resolution id=%q", resolvedID)
	}
	var shareSourceType, shareURL, sharePassword string
	if err := app.DB.SQL.QueryRow(`SELECT source_type, share_url, share_password FROM library_cloud_source WHERE library_id = ? AND info_hash = ?`, libID, "quark-share:uhdcshare").
		Scan(&shareSourceType, &shareURL, &sharePassword); err != nil {
		t.Fatalf("uhdc quark share source: %v", err)
	}
	if shareSourceType != "quark_share" || shareURL != quarkShare || sharePassword != "QK01" {
		t.Fatalf("uhdc quark share source type=%q url=%q pass=%q", shareSourceType, shareURL, sharePassword)
	}
	// TV imports without episodes trigger magnet episode detection; no offline
	// submission or transfer is started.
	tvLib := createCloudLibrary(t, app, admin, "tv", true, "")
	rec = doRequest(t, app, http.MethodPost, fmt.Sprintf("/api/v1/libraries/%d/cloud-import", tvLib),
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"校验测试","tmdb_id":556,"season":1}`, accountID, magnet), nil, admin...)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("tv without episodes status=%d body=%s", rec.Code, rec.Body.String())
	}
	fake.mu.Lock()
	if fake.submitCalls != 0 || fake.taskCalls != 0 || fake.shareSaveCalls != 0 {
		t.Fatalf("import started transfer: submit=%d task=%d shareSave=%d",
			fake.submitCalls, fake.taskCalls, fake.shareSaveCalls)
	}
	fake.mu.Unlock()
}

func TestCloudDeletionCleansRecordsAndStrmWithoutDeletingQuarkFiles(t *testing.T) {
	app, fake, tmdb := newCloudTestApp(t)
	tmdb.addMovie(556, "删除测试", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	root := t.TempDir()
	libID := createCloudLibrary(t, app, admin, "movie", false, root)
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF18&dn=Delete"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"删除测试","tmdb_id":556}`, accountID, magnet))
	deadline := time.Now().Add(5 * time.Second)
	var strmPath string
	for time.Now().Before(deadline) {
		_ = app.DB.SQL.QueryRow(`SELECT file_path FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&strmPath)
		if strmPath != "" && app.Library.ActiveScanJobID(context.Background(), libID) == "" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if strmPath == "" {
		t.Fatal("strm file was not scanned")
	}
	if _, err := os.Stat(strmPath); err != nil {
		t.Fatalf("strm missing before delete: %v", err)
	}
	var cloudCount int
	_ = app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM library_cloud_file`).Scan(&cloudCount)
	if cloudCount == 0 {
		t.Fatal("cloud record not created")
	}

	rec := doRequest(t, app, http.MethodDelete, fmt.Sprintf("/api/v1/libraries/%d", libID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete library status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(strmPath); !os.IsNotExist(err) {
		t.Fatalf("strm still exists after delete: %v", err)
	}
	for _, table := range []string{"library_cloud_source", "library_cloud_file", "library_cloud_task"} {
		var count int
		if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rows after delete = %d", table, count)
		}
	}
	fake.mu.Lock()
	if fake.parseCalls != 0 || fake.submitCalls != 0 || fake.taskCalls != 0 {
		t.Fatalf("deletion called Quark: parse=%d submit=%d task=%d", fake.parseCalls, fake.submitCalls, fake.taskCalls)
	}
	fake.mu.Unlock()
}

func TestCloudFileEntryDeleteCleansRecords(t *testing.T) {
	app, _, tmdb := newCloudTestApp(t)
	tmdb.addMovie(557, "条目删除", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF19&dn=Entry"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"条目删除","tmdb_id":557}`, accountID, magnet))
	var fileID, itemID int64
	if err := app.DB.SQL.QueryRow(`SELECT id, media_item_id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID, &itemID); err != nil {
		t.Fatal(err)
	}
	rec := doRequest(t, app, http.MethodDelete,
		fmt.Sprintf("/api/v1/libraries/%d/items/%d/files/%d", libID, itemID, fileID), "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("delete file status=%d body=%s", rec.Code, rec.Body.String())
	}
	for _, table := range []string{"library_cloud_source", "library_cloud_file", "library_cloud_task"} {
		var count int
		if err := app.DB.SQL.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("%s rows after file delete = %d", table, count)
		}
	}
}

func TestCloudPlaybackDecisionCopiesVideoAndTranscodesUnsupportedAudio(t *testing.T) {
	app, _, tmdb := newCloudTestApp(t)
	tmdb.addMovie(558, "转码电影", 2024)
	admin := adminCookies(t, app)
	accountID := createTestQuarkAccount(t, app, "夸克账号")
	libID := createCloudLibrary(t, app, admin, "movie", true, "")
	magnet := "magnet:?xt=urn:btih:ABCDEF0123456789ABCDEF0123456789ABCDEF18&dn=Transcode"
	importCloudForTest(t, app, admin, libID,
		fmt.Sprintf(`{"provider":"quark","account_id":%d,"magnet_url":%q,"title":"转码电影","tmdb_id":558}`, accountID, magnet))
	var fileID int64
	if err := app.DB.SQL.QueryRow(`SELECT id FROM library_file WHERE library_id = ? LIMIT 1`, libID).Scan(&fileID); err != nil {
		t.Fatal(err)
	}
	jobID, _ := prepareCloudForTest(t, app, admin, fileID)
	waitJobDone(t, app, jobID)
	waitCloudReady(t, app, admin, fileID)

	if _, err := app.DB.SQL.Exec(`UPDATE library_file SET container = 'mkv', resolution = '1080p', video_codec = 'h264',
		duration_seconds = 120, audio_streams = '[{"codec":"truehd","channels":8}]' WHERE id = ?`, fileID); err != nil {
		t.Fatal(err)
	}
	// Cloud files play the original bytes through the relay by default: no
	// ffmpeg remux or audio transcode.
	rec := postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id": fileID,
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mp4"},
		},
	}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide status=%d body=%s", rec.Code, rec.Body.String())
	}
	plan := dataMap(t, rec)
	if plan["tier"].(float64) != 0 || plan["container"] != "mp4" {
		t.Fatalf("direct plan = %#v", plan)
	}
	video, _ := plan["video"].(map[string]any)
	if video["action"] != "copy" || video["codec"] != "h264" {
		t.Fatalf("direct video = %#v", video)
	}
	audio, _ := plan["audio"].(map[string]any)
	if audio["action"] != "copy" || audio["codec"] != "truehd" {
		t.Fatalf("direct audio = %#v", audio)
	}

	// After the client reports tier 0 failed, step down to a copy-mode HLS
	// remux that only transcodes unsupported audio.
	rec = postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id":      fileID,
		"failed_tiers": []any{0},
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mp4", "hls-fmp4"},
		},
	}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide status=%d body=%s", rec.Code, rec.Body.String())
	}
	plan = dataMap(t, rec)
	if plan["tier"].(float64) != 2 || plan["container"] != "hls-fmp4" {
		t.Fatalf("remux plan = %#v", plan)
	}
	video, _ = plan["video"].(map[string]any)
	if video["action"] != "copy" || video["codec"] != "h264" {
		t.Fatalf("remux video = %#v", video)
	}
	audio, _ = plan["audio"].(map[string]any)
	if audio["action"] != "transcode" || audio["codec"] != "aac" || audio["downmix"] != true {
		t.Fatalf("remux audio = %#v", audio)
	}

	// When the client cannot decode the source video codec, fall back to a
	// tier-3 video transcode.
	rec = postJSON(t, app, "/api/v1/playback/decide", map[string]any{
		"file_id":      fileID,
		"failed_tiers": []any{0},
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "hevc", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mp4", "hls-fmp4"},
		},
	}, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("decide status=%d body=%s", rec.Code, rec.Body.String())
	}
	plan = dataMap(t, rec)
	if plan["tier"].(float64) != 3 {
		t.Fatalf("unsupported video plan = %#v", plan)
	}
	video, _ = plan["video"].(map[string]any)
	if video["action"] != "transcode" {
		t.Fatalf("unsupported video = %#v", video)
	}

	sess := &transcodeSession{SourcePath: app.cloudRelaySourceURL("token-1")}
	path, _, _, inputOptions, err := app.localSourceOptions(sess)
	if err != nil || !strings.HasPrefix(path, "http://127.0.0.1:") || !strings.Contains(strings.Join(inputOptions, " "), "-protocol_whitelist") {
		t.Fatalf("cloud source path=%q options=%v err=%v", path, inputOptions, err)
	}
}

func TestParseKeyframePeriodOutput(t *testing.T) {
	out := []byte("0.000000\n4.004000\n8.008000\n12.012000\n16.016000\n")
	if got := parseKeyframePeriodOutput(out); math.Abs(got-4.004) > 1e-6 {
		t.Fatalf("period = %v", got)
	}
	if got := parseKeyframePeriodOutput([]byte("0.000000\n")); got != 0 {
		t.Fatalf("single keyframe period = %v", got)
	}
}
